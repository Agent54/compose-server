/*
   Copyright 2020 Docker Compose CLI authors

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
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/server/errdefs"
)

type watchRegistry struct {
	mu        sync.Mutex
	resources map[string]*watchResource
	mirror    func(sseMessage)
}

type watchResource struct {
	watchTarget
	cancel      context.CancelFunc
	done        chan struct{}
	stopping    bool
	subscribers map[int]chan sseMessage
	nextID      int
}

type watchConsumer struct {
	project string
	send    func(sseMessage)
}

func newWatchRegistry() *watchRegistry {
	return &watchRegistry{resources: map[string]*watchResource{}}
}

func (r *watchRegistry) setMirror(mirror func(sseMessage)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mirror = mirror
}

// watchTarget is what a watch covers: a project, or some of its services.
type watchTarget struct {
	project  string
	services []string // Requested services. Empty means the entire project.
	covered  []string // Includes namespace parents. For project watches this is only a display snapshot.
}

func (t watchTarget) scope() []string {
	if len(t.services) == 0 {
		return nil
	}
	return t.covered
}

func (t watchTarget) covers(project string, services []string) bool {
	return t.project == project && (len(t.services) == 0 || len(services) == 0 ||
		slices.ContainsFunc(services, func(service string) bool { return slices.Contains(t.covered, service) }))
}

func (t watchTarget) within(other watchTarget) bool {
	if len(other.services) == 0 {
		return true
	}
	if len(t.services) == 0 {
		return false
	}
	for _, service := range t.covered {
		if !slices.Contains(other.covered, service) {
			return false
		}
	}
	return true
}

// key is also the address of the watch, relative to /watch/.
func (t watchTarget) key() string {
	if len(t.services) == 0 {
		return t.project
	}
	services := slices.Clone(t.services)
	slices.Sort(services)
	return t.project + "?" + url.Values{"service": services}.Encode()
}

// start replaces watches of the same services or fewer. It fails when another
// watch covers some of them together with others, which would silently end too.
func (r *watchRegistry) start(target watchTarget, run func(context.Context, composeapi.LogConsumer) error) error {
	key, project := target.key(), target.project
	var (
		ctx      context.Context
		cancel   context.CancelFunc
		resource *watchResource
	)
	for {
		r.mu.Lock()
		for _, existing := range r.resources {
			if existing.covers(project, target.scope()) && !existing.within(target) {
				r.mu.Unlock()
				return errdefs.Conflict(fmt.Errorf("%s is already being watched; stop that watch first", existing.describe()))
			}
		}
		previous, _ := r.beginStopLocked(func(existing *watchResource) bool { return existing.covers(project, target.scope()) })
		if len(previous) == 0 {
			ctx, cancel = context.WithCancel(context.Background())
			resource = &watchResource{
				watchTarget: target,
				cancel:      cancel,
				done:        make(chan struct{}),
				subscribers: map[int]chan sseMessage{},
			}
			r.resources[key] = resource
			r.mu.Unlock()
			break
		}
		r.mu.Unlock()
		cancelAndWait(previous)
	}

	consumer := watchConsumer{
		project: project,
		send: func(msg sseMessage) {
			r.broadcast(key, msg)
		},
	}
	r.broadcast(key, sseMessage{Project: project, Stream: "status", Source: composeapi.WatchLogger, Message: "Watch enabled", Time: time.Now().UTC()})
	go func() {
		defer func() {
			r.mu.Lock()
			if r.resources[key] == resource {
				delete(r.resources, key)
				resource.closeSubscribers()
			}
			r.mu.Unlock()
			close(resource.done)
		}()
		err := run(ctx, consumer)
		if err != nil && ctx.Err() == nil {
			r.broadcast(key, sseMessage{Project: project, Stream: "stderr", Source: composeapi.WatchLogger, Message: err.Error(), Time: time.Now().UTC()})
		}
		r.broadcast(key, sseMessage{Project: project, Stream: "status", Source: composeapi.WatchLogger, Message: "Watch disabled", Time: time.Now().UTC()})
	}()
	return nil
}

// beginStopLocked marks matching watches as stopping and closes their streams,
// while leaving them registered in r.resources until their goroutines exit so
// concurrent mutations continue to see them as active until shutdown completes.
// Returns all matching watches to wait on, and the subset newly marked stopping.
func (r *watchRegistry) beginStopLocked(match func(*watchResource) bool) (all []*watchResource, newlyStopped []*watchResource) {
	for _, resource := range r.resources {
		if !match(resource) {
			continue
		}
		all = append(all, resource)
		if !resource.stopping {
			resource.stopping = true
			resource.closeSubscribers()
			newlyStopped = append(newlyStopped, resource)
		}
	}
	return all, newlyStopped
}

func cancelAndWait(resources []*watchResource) {
	for _, resource := range resources {
		resource.cancel()
	}
	for _, resource := range resources {
		<-resource.done
	}
}

// stop ends the selected watches, waits for them to exit, and returns their services.
func (r *watchRegistry) stop(project string, services []string) ([]string, bool) {
	r.mu.Lock()
	all, newlyStopped := r.beginStopLocked(func(resource *watchResource) bool { return resource.covers(project, services) })
	r.mu.Unlock()
	cancelAndWait(all)
	var watched []string
	for _, resource := range newlyStopped {
		watched = append(watched, resource.covered...)
	}
	slices.Sort(watched)
	return watched, len(newlyStopped) > 0
}

func (r *watchResource) describe() string {
	if len(r.services) == 0 {
		return fmt.Sprintf("project %q", r.project)
	}
	return fmt.Sprintf("service %s of project %q", strings.Join(r.services, ", "), r.project)
}

type projectWatchState struct {
	scopes   []composeapi.WatchScope
	services []string
}

// projectStates snapshots every project's active watch scopes and covered
// services under a single lock acquisition so /ls derives watching,
// watchingServices, and watches from one consistent view.
func (r *watchRegistry) projectStates() map[string]projectWatchState {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]projectWatchState)
	for _, resource := range r.resources {
		state := out[resource.project]
		services := slices.Clone(resource.scope())
		slices.Sort(services)
		state.scopes = append(state.scopes, composeapi.WatchScope{Services: services})
		state.services = append(state.services, resource.covered...)
		out[resource.project] = state
	}
	for project, state := range out {
		slices.Sort(state.services)
		state.services = slices.Compact(state.services)
		slices.SortFunc(state.scopes, func(a, b composeapi.WatchScope) int {
			if len(a.Services) != len(b.Services) {
				return len(a.Services) - len(b.Services)
			}
			return strings.Compare(strings.Join(a.Services, ","), strings.Join(b.Services, ","))
		})
		out[project] = state
	}
	return out
}

func (r *watchRegistry) covers(project string, services []string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, resource := range r.resources {
		if resource.covers(project, services) {
			return true
		}
	}
	return false
}

func (r *watchRegistry) stopAll() {
	r.mu.Lock()
	resources, _ := r.beginStopLocked(func(*watchResource) bool { return true })
	r.mu.Unlock()
	cancelAndWait(resources)
}

// snapshot lists the projects with at least one watch.
func (r *watchRegistry) snapshot() map[string]struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]struct{}, len(r.resources))
	for _, resource := range r.resources {
		out[resource.project] = struct{}{}
	}
	return out
}

// stream follows the watches of a project, or only those of the given services,
// until all of them end.
func (r *watchRegistry) stream(ctx context.Context, project string, services []string, w http.ResponseWriter) error {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return fmt.Errorf("streaming unsupported")
	}

	ch, unsubscribe := r.subscribe(project, services)
	if ch == nil {
		return errWatchNotFound(project)
	}
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-ch:
			if !ok {
				return nil
			}
			payload, err := marshalSSE(msg)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload); err != nil {
				return nil
			}
			flusher.Flush()
		}
	}
}

// subscribe merges the selected watches. The channel is nil when there are none,
// and closed once all of them have ended.
func (r *watchRegistry) subscribe(project string, services []string) (<-chan sseMessage, func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	merged := make(chan sseMessage, 128)
	done := make(chan struct{})
	var forwarders sync.WaitGroup
	var unsubscribes []func()
	for _, resource := range r.resources {
		if resource.stopping || !resource.covers(project, services) {
			continue
		}
		id := resource.nextID
		resource.nextID++
		ch := make(chan sseMessage, 128)
		resource.subscribers[id] = ch
		unsubscribes = append(unsubscribes, func() {
			if subscriber, ok := resource.subscribers[id]; ok {
				delete(resource.subscribers, id)
				close(subscriber)
			}
		})
		forwarders.Go(func() {
			for msg := range ch {
				select {
				case merged <- msg:
				case <-done:
				}
			}
		})
	}
	if len(unsubscribes) == 0 {
		return nil, func() {}
	}
	go func() {
		forwarders.Wait()
		close(merged)
	}()
	return merged, func() {
		close(done)
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, unsubscribe := range unsubscribes {
			unsubscribe()
		}
	}
}

// broadcast sends while holding the lock, so no subscriber is closed meanwhile.
// Slow subscribers miss messages instead of blocking.
func (r *watchRegistry) broadcast(key string, msg sseMessage) {
	r.mu.Lock()
	mirror := r.mirror
	if resource := r.resources[key]; resource != nil {
		for _, ch := range resource.subscribers {
			select {
			case ch <- msg:
			default:
			}
		}
	}
	r.mu.Unlock()
	if mirror != nil {
		mirror(msg)
	}
}

// closeSubscribers ends all streams of a watch. The caller holds the registry lock.
func (r *watchResource) closeSubscribers() {
	for id, ch := range r.subscribers {
		delete(r.subscribers, id)
		close(ch)
	}
}

func (c watchConsumer) Log(containerName, message string) {
	c.send(sseMessage{Project: c.project, Stream: "stdout", Source: containerName, Message: message, Time: time.Now().UTC()})
}

func (c watchConsumer) Err(containerName, message string) {
	c.send(sseMessage{Project: c.project, Stream: "stderr", Source: containerName, Message: message, Time: time.Now().UTC()})
}

func (c watchConsumer) Status(containerName, message string) {
	c.send(sseMessage{Project: c.project, Stream: "status", Source: containerName, Message: message, Time: time.Now().UTC()})
}
