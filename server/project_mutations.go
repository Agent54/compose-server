/*
   Copyright 2026 Docker Compose CLI authors

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package serve

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/compose-spec/compose-go/v2/types"
	containertypes "github.com/moby/moby/api/types/container"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/server/errdefs"
)

// projectMutationLocks serializes short-lived HTTP mutations per project and
// service. Waiters cancel independently, and idle entries are cleaned up.
// Passive watches never hold these locks; watch conflicts are enforced via
// watchRegistry, which waits for stopped watch goroutines to exit.
type projectMutationLocks struct {
	mu      sync.Mutex
	entries map[string]*projectMutationLock
}

// lockRequest describes a single lock key to acquire in shared or exclusive mode.
type lockRequest struct {
	key    string
	shared bool
}

type lockWaiter struct {
	shared bool
	ready  chan struct{}
}

// projectMutationLock coordinates shared and exclusive holders in FIFO order.
type projectMutationLock struct {
	writers int
	readers int
	waiters []*lockWaiter
	users   int
}

// lock acquires an exclusive project token, returning a release function on success.
func (l *projectMutationLocks) lock(ctx context.Context, name string) (func(), error) {
	return l.acquire(ctx, name, false)
}

func (l *projectMutationLocks) acquire(ctx context.Context, name string, shared bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name = strings.ToLower(name)
	l.mu.Lock()
	if l.entries == nil {
		l.entries = map[string]*projectMutationLock{}
	}
	entry := l.entries[name]
	if entry == nil {
		entry = &projectMutationLock{}
		l.entries[name] = entry
	}
	entry.users++
	if len(entry.waiters) == 0 && entry.writers == 0 && (shared || entry.readers == 0) {
		if shared {
			entry.readers++
		} else {
			entry.writers++
		}
		l.mu.Unlock()
		return func() { l.unlock(name, entry, shared) }, nil
	}
	waiter := &lockWaiter{shared: shared, ready: make(chan struct{})}
	entry.waiters = append(entry.waiters, waiter)
	l.mu.Unlock()

	select {
	case <-waiter.ready:
		if err := ctx.Err(); err != nil {
			l.unlock(name, entry, shared)
			return nil, err
		}
		return func() { l.unlock(name, entry, shared) }, nil
	case <-ctx.Done():
		l.cancelWaiter(name, entry, waiter, shared)
		return nil, ctx.Err()
	}
}

func (l *projectMutationLocks) cancelWaiter(name string, entry *projectMutationLock, waiter *lockWaiter, shared bool) {
	l.mu.Lock()
	if idx := slices.Index(entry.waiters, waiter); idx >= 0 {
		entry.waiters = slices.Delete(entry.waiters, idx, idx+1)
		entry.users--
		l.wakeLocked(name, entry)
		l.mu.Unlock()
		return
	}
	l.mu.Unlock()
	// Woken concurrently before we locked l.mu; release the granted token.
	l.unlock(name, entry, shared)
}

func (l *projectMutationLocks) unlock(name string, entry *projectMutationLock, shared bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if shared {
		entry.readers--
	} else {
		entry.writers--
	}
	entry.users--
	l.wakeLocked(name, entry)
}

func (l *projectMutationLocks) wakeLocked(name string, entry *projectMutationLock) {
	for len(entry.waiters) > 0 {
		next := entry.waiters[0]
		if next.shared {
			if entry.writers > 0 {
				break
			}
			entry.waiters = entry.waiters[1:]
			entry.readers++
			close(next.ready)
			continue
		}
		if entry.writers > 0 || entry.readers > 0 {
			break
		}
		entry.waiters = entry.waiters[1:]
		entry.writers++
		close(next.ready)
		break
	}
	if entry.users == 0 {
		delete(l.entries, name)
	}
}

// lockAllRequests acquires mixed shared/exclusive tokens in sorted key order.
// If the same key is requested both shared and exclusive, exclusive wins.
func (l *projectMutationLocks) lockAllRequests(ctx context.Context, reqs []lockRequest) (func(), error) {
	merged := map[string]bool{}
	for _, req := range reqs {
		key := strings.ToLower(req.key)
		if prev, ok := merged[key]; !ok || !req.shared {
			merged[key] = req.shared && (!ok || prev)
		}
	}
	keys := slices.Sorted(maps.Keys(merged))
	var unlocks []func()
	release := func() {
		for _, unlock := range slices.Backward(unlocks) {
			unlock()
		}
	}
	for _, key := range keys {
		unlock, err := l.acquire(ctx, key, merged[key])
		if err != nil {
			release()
			return nil, err
		}
		unlocks = append(unlocks, unlock)
	}
	return release, nil
}

// serviceKeys identify single services within a Compose project.
func serviceKeys(projectName string, services ...string) []string {
	keys := make([]string, 0, len(services))
	for _, service := range services {
		keys = append(keys, strings.ToLower(projectName)+"/"+service)
	}
	return keys
}

// lockProjectMutation coordinates HTTP mutations with active watches. An active
// watch must be stopped before a competing HTTP mutation can proceed.
func (a *serverApp) lockProjectMutation(ctx context.Context, name string, keys ...string) (func(), error) {
	reqs := make([]lockRequest, 0, len(keys))
	for _, key := range keys {
		reqs = append(reqs, lockRequest{key: key})
	}
	return a.lockProjectMutationRequests(ctx, name, reqs)
}

func (a *serverApp) lockProjectMutationRequests(ctx context.Context, name string, reqs []lockRequest, watchOwned ...string) (func(), error) {
	name = strings.ToLower(name)
	whole := len(reqs) == 0
	var exclusive []string
	for _, req := range reqs {
		if !req.shared && !slices.Contains(watchOwned, req.key) {
			exclusive = append(exclusive, strings.TrimPrefix(req.key, name+"/"))
		}
	}
	conflicts := func() bool {
		return (whole || len(exclusive) > 0) && a.watches.covers(name, exclusive)
	}
	if conflicts() {
		return nil, errdefs.Conflict(fmt.Errorf("project %q is being watched; stop watch before modifying it", name))
	}
	// Take the project key in shared mode on service-scoped requests so whole-project
	// mutations (which take it exclusively) serialize cleanly against single-service
	// operations even when Compose files are unavailable (e.g. rm, pause, kill).
	lockReqs := append(slices.Clone(reqs), lockRequest{key: name, shared: !whole})
	unlock, err := a.mutations.lockAllRequests(ctx, lockReqs)
	if err != nil {
		return nil, err
	}
	if conflicts() {
		unlock()
		return nil, errdefs.Conflict(fmt.Errorf("project %q is being watched; stop watch before modifying it", name))
	}
	return unlock, nil
}

// serviceAllRunning reports whether service has at least one regular container
// and every replica of it is already running. Dependencies only take shared
// locks when all replicas are running; stopped or missing dependencies take
// exclusive locks so concurrent starts cannot run pre_start hooks or create
// containers simultaneously.
func serviceAllRunning(containers []containertypes.Summary, service string) bool {
	found := false
	for _, ctr := range containers {
		if ctr.Labels[composeapi.ServiceLabel] != service {
			continue
		}
		found = true
		if ctr.State != containertypes.StateRunning {
			return false
		}
	}
	return found
}

// serviceDependencyLockRequests builds lock requests for requested services and
// their dependencies. Primary services and missing or stopped dependencies take
// exclusive locks; already-running dependencies take shared locks so independent
// services can start concurrently while stop/recreate on a shared dependency waits.
func (a *serverApp) serviceDependencyLockRequests(ctx context.Context, project *types.Project, requested []string, includePrimary bool) ([]lockRequest, error) {
	projectName := project.Name
	var reqs []lockRequest
	var deps []string
	services, _ := definedServices(project, requested)
	if len(services) == 0 {
		return nil, nil
	}
	if includePrimary {
		for _, key := range serviceKeys(projectName, services...) {
			reqs = append(reqs, lockRequest{key: key})
		}
	}
	selected, err := project.WithSelectedServices(services)
	if err != nil {
		return nil, err
	}
	for _, svc := range selected.ServiceNames() {
		if !slices.Contains(services, svc) {
			deps = append(deps, svc)
		}
	}
	if len(deps) == 0 {
		return reqs, nil
	}
	containers, err := a.serviceContainers(ctx, projectName)
	if err != nil {
		return nil, err
	}
	for _, dep := range deps {
		key := serviceKeys(projectName, dep)[0]
		if serviceAllRunning(containers, dep) {
			reqs = append(reqs, lockRequest{key: key, shared: true})
		} else {
			reqs = append(reqs, lockRequest{key: key})
		}
	}
	return reqs, nil
}

// lockStableServices takes a fresh snapshot under the locks. A dependency
// that stopped while we waited must be started exclusively. Release the whole
// set before retrying in key order. Each retry promotes at least one lock.
func (a *serverApp) lockStableServices(ctx context.Context, name string, reqs []lockRequest, watchOwned ...string) (func(), []containertypes.Summary, error) {
	for {
		unlock, err := a.lockProjectMutationRequests(ctx, name, reqs, watchOwned...)
		if err != nil {
			return nil, nil, err
		}
		containers, err := a.serviceContainers(ctx, name)
		if err != nil {
			unlock()
			return nil, nil, err
		}
		if !promoteNonRunningSharedDeps(name, reqs, containers) {
			return unlock, containers, nil
		}
		unlock()
	}
}

func promoteNonRunningSharedDeps(projectName string, reqs []lockRequest, containers []containertypes.Summary) bool {
	prefix := strings.ToLower(projectName) + "/"
	promoted := false
	for i := range reqs {
		if !reqs[i].shared {
			continue
		}
		if service, ok := strings.CutPrefix(reqs[i].key, prefix); ok && !serviceAllRunning(containers, service) {
			reqs[i].shared = false
			promoted = true
		}
	}
	return promoted
}

// The first create establishes checkout ownership. Serialize that decision
// across the project, even for requests targeting different services.
func (a *serverApp) lockProjectForCreate(ctx context.Context, project *types.Project, reqs []lockRequest, watchOwned ...string) (func(), error) {
	unlock, containers, err := a.lockStableServices(ctx, project.Name, reqs, watchOwned...)
	if err != nil {
		return nil, err
	}
	if len(reqs) > 0 {
		unlock, _, err = a.establishCreateOwnership(ctx, project, unlock, containers, len(watchOwned) > 0)
		return unlock, err
	}
	if err := a.checkProjectOwnership(ctx, project, containers); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// Takes ownership of the scoped lock, releasing it on error or replacing it
// with the project lock when the first container is about to be created.
func (a *serverApp) establishCreateOwnership(
	ctx context.Context, project *types.Project, unlock func(), containers []containertypes.Summary, watching bool,
) (func(), []containertypes.Summary, error) {
	if len(containers) == 0 {
		var err error
		unlock()
		if watching {
			// The watch is already registered, so it cannot take a normal
			// whole-project mutation lock without conflicting with itself.
			unlock, err = a.mutations.lock(ctx, project.Name)
		} else {
			unlock, err = a.lockProjectMutation(ctx, project.Name)
		}
		if err != nil {
			return nil, nil, err
		}
		containers, err = a.serviceContainers(ctx, project.Name)
		if err != nil {
			unlock()
			return nil, nil, err
		}
	}
	if err := a.checkProjectOwnership(ctx, project, containers); err != nil {
		unlock()
		return nil, nil, err
	}
	return unlock, containers, nil
}

func (a *serverApp) lockForStart(ctx context.Context, scope *actionScope, path string) (func(), error) {
	reqs := make([]lockRequest, 0, len(scope.keys))
	for _, key := range scope.keys {
		reqs = append(reqs, lockRequest{key: key})
	}
	for _, target := range scope.targets {
		if target.project != nil && len(target.services) > 0 {
			deps, err := a.serviceDependencyLockRequests(ctx, target.project, target.services, false)
			if err != nil {
				return nil, err
			}
			reqs = append(reqs, deps...)
		}
	}
	unlock, containers, err := a.lockStableServices(ctx, scope.name, reqs)
	if err != nil {
		return nil, err
	}
	if err := a.checkActionScopeOwnership(scope, path, containers); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}
