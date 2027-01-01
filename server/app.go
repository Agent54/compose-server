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
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	composecli "github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/opts"
	"github.com/docker/docker/api/server/httputils"
	containertypes "github.com/moby/moby/api/types/container"
	mobyclient "github.com/moby/moby/client"

	composeapi "github.com/docker/compose/v5/pkg/api"
	composepkg "github.com/docker/compose/v5/pkg/compose"
	"github.com/docker/compose/v5/server/errdefs"
)

type (
	backendFactory      func(...composepkg.Option) (composeapi.Compose, error)
	statsRuntimeFactory func() (statsRuntime, error)
)

type statsRuntime struct {
	client mobyclient.APIClient
	osType string
}

type serverApp struct {
	mutations    projectMutationLocks
	config       serveConfig
	backend      backendFactory
	stats        statsRuntimeFactory
	watches      *watchRegistry
	logs         *logRegistry
	execs        *execRegistry
	builds       *buildRegistry
	routes       routeCatalog
	warnf        func(string, ...any)
	warnedMu     sync.Mutex
	warned       map[string]struct{}
	listOverride func(context.Context, composeapi.ListOptions) ([]composeapi.Stack, error)
}

type upRequest struct {
	Project       string   `json:"project,omitempty"`
	Path          string   `json:"path,omitempty"`
	Services      []string `json:"services,omitempty"`
	Build         bool     `json:"build,omitempty"`
	Watch         bool     `json:"watch,omitempty"`
	RemoveOrphans bool     `json:"removeOrphans,omitempty"`
	Async         bool     `json:"async,omitempty"`
}

type watchRequest struct {
	Path     string   `json:"path,omitempty"`
	Services []string `json:"services,omitempty"`
	Build    *bool    `json:"build,omitempty"`
}

type projectActionRequest struct {
	Path            string   `json:"path,omitempty"`
	Services        []string `json:"services,omitempty"`
	TimeoutSeconds  *int     `json:"timeoutSeconds,omitempty"`
	Wait            bool     `json:"wait,omitempty"`
	WaitTimeoutSecs *int     `json:"waitTimeoutSeconds,omitempty"`
	NoDeps          bool     `json:"noDeps,omitempty"`
	RemoveOrphans   bool     `json:"removeOrphans,omitempty"`
	Images          string   `json:"images,omitempty"`
	Volumes         bool     `json:"volumes,omitempty"`
	Signal          string   `json:"signal,omitempty"`
}

type containerActionRequest struct {
	Path      string `json:"path,omitempty"`
	Container string `json:"container,omitempty"`
	Service   string `json:"service,omitempty"`
}

type rmRequest struct {
	Path     string   `json:"path,omitempty"`
	Services []string `json:"services,omitempty"`
	Force    bool     `json:"force,omitempty"`
	Stop     bool     `json:"stop,omitempty"`
}

type commitRequest struct {
	Path      string   `json:"path,omitempty"`
	Service   string   `json:"service"`
	Reference string   `json:"reference,omitempty"`
	Pause     *bool    `json:"pause,omitempty"`
	Comment   string   `json:"comment,omitempty"`
	Author    string   `json:"author,omitempty"`
	Changes   []string `json:"changes,omitempty"`
	Index     int      `json:"index,omitempty"`
}

type actionResponse struct {
	OK          bool   `json:"ok"`
	Project     string `json:"project"`
	ConfigFiles string `json:"configFiles,omitempty"`
	Watching    bool   `json:"watching,omitempty"`
	WatchURL    string `json:"watchUrl,omitempty"`
	BuildID     string `json:"buildId,omitempty"`
	BuildURL    string `json:"buildUrl,omitempty"`
	Message     string `json:"message,omitempty"`
	// Moved is set when containers refer to Compose files that no longer exist.
	Moved *movedProject `json:"moved,omitempty"`
}

type projectLoadRef struct {
	workingDir  string
	configPaths []string
}

func newServerApp(config serveConfig, backend backendFactory, stats statsRuntimeFactory) *serverApp {
	return &serverApp{
		config:  config,
		backend: backend,
		stats:   stats,
		watches: newWatchRegistry(),
		logs:    newLogRegistry(),
		execs:   newExecRegistry(),
		builds:  newBuildRegistry(),
	}
}

func (a *serverApp) setWatchMirror(mirror func(sseMessage)) {
	a.watches.setMirror(mirror)
}

func (a *serverApp) shutdown(statusf func(string, ...any)) {
	if statusf != nil {
		count := len(a.watches.snapshot())
		if count == 0 {
			statusf("No active watch resources to stop.\n")
		} else {
			statusf("Stopping %d active watch resource(s)...\n", count)
		}
	}
	a.watches.stopAll()
}

func (a *serverApp) listStacks(ctx context.Context, options composeapi.ListOptions) ([]composeapi.Stack, error) {
	if a.listOverride != nil {
		return a.listOverride(ctx, options)
	}
	backend, err := a.backend()
	if err != nil {
		return nil, err
	}
	existing, err := backend.List(ctx, options)
	if err != nil {
		return nil, err
	}
	display := make(map[*types.Project]projectDisplay)
	projects, failures, err := a.discoverProjects(ctx, backend, display)
	if err != nil {
		return nil, err
	}
	owners := a.indexExistingStacks(existing)
	a.markRenamedStacks(existing, projects)
	discovered := make([]composeapi.Stack, 0, len(projects)+len(failures))
	for _, copies := range projectsByName(projects, owners) {
		if owner, ok := owners.byName[copies[0].Name]; ok && owner.present && canonicalPath(projectDir(copies[0])) != owner.dir {
			// The running owner's files still exist on disk (e.g. temporarily invalid YAML),
			// so other discovered checkouts must report a duplicate diagnostic without
			// taking over the stack's ConfigFiles.
			discovered = append(discovered, composeapi.Stack{
				Name:   copies[0].Name,
				Status: "error",
				Reason: a.duplicateProjectReason(copies, owner.dir),
			})
			continue
		}
		stack := composepkg.StackForLoadedProject(copies[0], "uncreated")
		info := display[copies[0]]
		stack.Group = info.group
		stack.CheckoutKind = info.checkoutKind
		if len(copies) > 1 {
			stack.Reason = a.duplicateProjectReason(copies, "")
		}
		discovered = append(discovered, stack)
	}
	// Failures come last so a loadable directory of the same name keeps its status.
	// When a broken directory already owns an existing stack (e.g. its explicit
	// `name:` could not be parsed), attribute the failure to that owner stack.
	for _, failure := range failures {
		stack := failure.stack()
		if ownerName, ok := owners.byDir[canonicalPath(failure.dir)]; ok {
			stack.ID = ownerName
			stack.Name = ownerName
		}
		discovered = append(discovered, stack)
	}
	a.markMovedStacks(existing, discovered)
	stacks := mergeStacks(existing, discovered)
	watches := a.watches.projectStates()
	for i := range stacks {
		state := watches[stacks[i].Name]
		stacks[i].Watching = len(state.scopes) > 0
		stacks[i].WatchingServices = state.services
		stacks[i].Watches = state.scopes
	}
	return stacks, nil
}

// The primary file identifies the stack even when overrides change. A custom
// -f stack can share a directory or an override with the default stack.
func (a *serverApp) markRenamedStacks(existing []composeapi.Stack, projects []*types.Project) {
	declared := make(map[string]string, len(projects))
	for _, project := range projects {
		if len(project.ComposeFiles) > 0 {
			declared[canonicalPath(project.ComposeFiles[0])] = project.Name
		}
	}
	for i, stack := range existing {
		primary, _, _ := strings.Cut(stack.ConfigFiles, ",")
		host, ok := a.hostComposePath(strings.TrimSpace(primary))
		if !ok {
			continue
		}
		if name := declared[canonicalPath(host)]; name != "" && name != stack.Name {
			existing[i].ContainersOnly = true
			existing[i].Reason = fmt.Sprintf("The Compose configuration now declares project %q. Only existing containers belong to %q.", name, stack.Name)
		}
	}
}

type existingOwner struct {
	name    string
	dir     string
	present bool
}

// existingOwnerIndex is a request-local lookup of existing stacks by project
// name and canonical directory so /ls resolves ownership once per request.
type existingOwnerIndex struct {
	byName map[string]existingOwner
	byDir  map[string]string
}

func (a *serverApp) indexExistingStacks(existing []composeapi.Stack) existingOwnerIndex {
	idx := existingOwnerIndex{
		byName: make(map[string]existingOwner, len(existing)),
		byDir:  make(map[string]string, len(existing)),
	}
	for _, stack := range existing {
		if stack.ConfigFiles == "" {
			continue
		}
		labels := map[string]string{composeapi.ConfigFilesLabel: stack.ConfigFiles}
		dir := a.containerProjectDir(labels)
		present := len(a.missingComposeFiles(labels)) == 0
		idx.byName[stack.Name] = existingOwner{name: stack.Name, dir: dir, present: present}
		if dir != "" {
			idx.byDir[dir] = stack.Name
		}
	}
	return idx
}

// projectsByName groups discovered projects by name. A name belongs to one
// directory; when several declare it, the directory that created the existing
// containers comes first, otherwise the first one found.
func projectsByName(projects []*types.Project, owners existingOwnerIndex) [][]*types.Project {
	var names []string
	byName := map[string][]*types.Project{}
	for _, project := range projects {
		if _, ok := byName[project.Name]; !ok {
			names = append(names, project.Name)
		}
		byName[project.Name] = append(byName[project.Name], project)
	}
	grouped := make([][]*types.Project, 0, len(names))
	for _, name := range names {
		copies := byName[name]
		if len(copies) > 1 {
			if owner, ok := owners.byName[name]; ok && owner.dir != "" {
				slices.SortStableFunc(copies, func(left, right *types.Project) int {
					owns := func(project *types.Project) int {
						if canonicalPath(projectDir(project)) == owner.dir {
							return 0
						}
						return 1
					}
					return owns(left) - owns(right)
				})
			}
		}
		grouped = append(grouped, copies)
	}
	return grouped
}

// Suggest one expression for the shared Compose file. Suffixes keep the
// main name only when at most one checkout expands the suffix to empty.
func (a *serverApp) duplicateProjectReason(copies []*types.Project, ownerDir string) string {
	name := copies[0].Name
	var dirs []string
	ids := make(map[string]bool)
	mains := 0
	add := func(dir, id, suffix string) {
		dirs = append(dirs, dir)
		ids[id] = true
		if suffix == "" {
			mains++
		}
	}
	if ownerDir != "" {
		owner := a.identityForDir(ownerDir)
		add(ownerDir, owner.id, owner.suffix(a.checkoutKind(owner)))
	}
	for _, project := range copies {
		add(projectDir(project), project.Environment[projectIDEnv], project.Environment[projectSuffixEnv])
	}
	reason := fmt.Sprintf("project name %q is declared by more than one directory: %s. ", name, strings.Join(dirs, ", "))
	if ids[""] || len(ids) != len(dirs) {
		return reason + "Use distinct project names in these directories."
	}
	if mains > 1 {
		return reason + fmt.Sprintf("Use `name: %s-${%s:-local}` in every copy.", name, projectIDEnv)
	}
	return reason + fmt.Sprintf("Use `name: %s${%s--local}` in every copy.", name, projectSuffixEnv)
}

func (a *serverApp) upProject(ctx context.Context, req upRequest) (actionResponse, error) {
	if req.Watch {
		return a.upWatchProject(ctx, req)
	}

	scope, err := a.resolveUp(ctx, req.Project, req.Path, req.Services)
	if err != nil {
		return actionResponse{}, err
	}
	if scope.project == nil {
		if req.Build {
			return actionResponse{}, errComposeFilesMissing(scope.moved)
		}
		return a.startMovedContainers(ctx, scope)
	}
	project, backend := scope.project, scope.backend

	var serviceReqs []lockRequest
	if len(req.Services) > 0 {
		serviceReqs, err = a.serviceDependencyLockRequests(ctx, project, req.Services, true)
		if err != nil {
			return actionResponse{}, err
		}
	}
	unlock, err := a.lockProjectForCreate(ctx, project, serviceReqs)
	if err != nil {
		return actionResponse{}, err
	}
	releaseLock := true
	defer func() {
		if releaseLock {
			unlock()
		}
	}()

	var buildID string
	if req.Build {
		buildID, backend, err = a.prepareUpBuild(req, project)
		if err != nil {
			return actionResponse{}, err
		}
	}

	resp := actionResponse{
		OK:          true,
		Project:     project.Name,
		ConfigFiles: strings.Join(project.ComposeFiles, ","),
		BuildID:     buildID,
		BuildURL:    buildURL(buildID),
	}

	if req.Async && buildID != "" {
		releaseLock = false
		runCtx := context.WithoutCancel(ctx)
		go func() {
			defer unlock()
			_ = a.executeUp(runCtx, backend, project, buildID, req)
		}()
		return resp, nil
	}

	if upErr := a.executeUp(ctx, backend, project, buildID, req); upErr != nil {
		return actionResponse{}, upErr
	}

	return resp, nil
}

func (a *serverApp) upWatchProject(ctx context.Context, req upRequest) (actionResponse, error) {
	scope, err := a.resolveUp(ctx, req.Project, req.Path, req.Services)
	if err != nil {
		return actionResponse{}, err
	}
	return a.watchScope(ctx, scope, req.Build, req.RemoveOrphans)
}

func (a *serverApp) watchScope(ctx context.Context, scope *upScope, build, removeOrphans bool) (actionResponse, error) {
	project := scope.project
	if project == nil {
		return actionResponse{}, errComposeFilesMissing(scope.moved)
	}
	if err := a.ensureProjectOwnership(ctx, project); err != nil {
		return actionResponse{}, err
	}
	prepareProjectForWatch(project)
	if err := a.startWatch(project, scope.services, build, removeOrphans); err != nil {
		return actionResponse{}, err
	}
	return actionResponse{
		OK:          true,
		Project:     project.Name,
		ConfigFiles: strings.Join(project.ComposeFiles, ","),
		Watching:    true,
		WatchURL:    watchURL(a.watchTargetFor(project, scope.services).key(), true),
	}, nil
}

func (a *serverApp) prepareUpBuild(req upRequest, project *types.Project) (string, composeapi.Compose, error) {
	buildID := a.builds.start(project.Name, serviceSelection(project, req.Services)...)
	backend, err := a.instrumentedBuildBackend(buildID, project.Name)
	if err != nil {
		a.builds.finish(buildID, false)
		return "", nil, err
	}
	return buildID, backend, nil
}

func (a *serverApp) executeUp(ctx context.Context, backend composeapi.Compose, project *types.Project, buildID string, req upRequest) error {
	var upErr error
	if len(req.Services) > 0 {
		upErr = a.upServices(ctx, backend, project, req.Services, req.Build)
	} else {
		upErr = a.upWholeProject(ctx, backend, project, req.Build, req.RemoveOrphans)
	}
	if buildID != "" {
		if upErr != nil {
			_, _ = fmt.Fprintf(a.builds.writer(buildID, project.Name, "stderr"), "%v\n", upErr)
		}
		a.builds.finish(buildID, upErr == nil)
	}
	a.invalidateRouteCache()
	return upErr
}

func (a *serverApp) upWholeProject(ctx context.Context, backend composeapi.Compose, project *types.Project, build, removeOrphans bool) error {
	options := composeapi.UpOptions{
		Create: composeapi.CreateOptions{
			RemoveOrphans:        removeOrphans,
			Recreate:             composeapi.RecreateDiverged,
			RecreateDependencies: composeapi.RecreateDiverged,
			Inherit:              true,
		},
		Start: composeapi.StartOptions{Project: project},
	}
	if build {
		prepareProjectForBuild(project)
		buildOptions := a.newBuildOptionsForServices(project, nil)
		options.Create.Build = &buildOptions
	}
	return backend.Up(ctx, project, options)
}

func (a *serverApp) instrumentedBuildBackend(buildID, projectName string) (composeapi.Compose, error) {
	return a.backend(
		composepkg.WithEventProcessor(a.builds.processor(buildID, projectName)),
		composepkg.WithOutputStream(a.builds.writer(buildID, projectName, "stdout")),
		composepkg.WithErrorStream(a.builds.writer(buildID, projectName, "stderr")),
	)
}

func (a *serverApp) listBuilds() []buildSummary {
	return a.builds.list()
}

func (a *serverApp) streamBuild(ctx context.Context, buildID string, w http.ResponseWriter) error {
	return a.builds.stream(ctx, buildID, w)
}

func (a *serverApp) streamAllBuilds(ctx context.Context, w http.ResponseWriter) error {
	return a.builds.streamAll(ctx, w)
}

func (a *serverApp) renderProjectConfig(ctx context.Context, projectName, requestPath, format string) ([]byte, string, error) {
	project, _, err := a.resolveProject(ctx, projectName, requestPath)
	if err != nil {
		return nil, "", err
	}

	switch format {
	case "", "yaml":
		content, err := project.MarshalYAML()
		if err != nil {
			return nil, "", err
		}
		return content, "application/yaml", nil
	case "json":
		content, err := project.MarshalJSON()
		if err != nil {
			return nil, "", err
		}
		return content, "application/json", nil
	default:
		return nil, "", errdefs.InvalidParameter(fmt.Errorf("unsupported format %q", format))
	}
}

func (a *serverApp) restartWatch(ctx context.Context, projectName string, req watchRequest) (actionResponse, error) {
	scope, err := a.resolveUp(ctx, projectName, req.Path, req.Services)
	if err != nil {
		return actionResponse{}, err
	}
	return a.watchScope(ctx, scope, watchRequestBuild(req), false)
}

func (a *serverApp) startProject(ctx context.Context, projectName string, req projectActionRequest) (actionResponse, error) {
	scope, err := a.resolveActionScope(ctx, projectName, req.Path, req.Services)
	if err != nil {
		return actionResponse{}, err
	}
	waitTimeout, err := durationFromSeconds(req.WaitTimeoutSecs)
	if err != nil {
		return actionResponse{}, err
	}
	unlock, err := a.lockForStart(ctx, scope, req.Path)
	if err != nil {
		return actionResponse{}, err
	}
	defer unlock()
	for _, target := range scope.targets {
		project := target.project
		if project != nil && len(target.services) > 0 {
			// Compose starts everything in the project it is given.
			if project, err = project.WithSelectedServices(target.services); err != nil {
				return actionResponse{}, err
			}
		}
		if err := scope.backend.Start(ctx, scope.name, composeapi.StartOptions{
			Project:     project,
			AttachTo:    target.services,
			Services:    target.services,
			Wait:        req.Wait,
			WaitTimeout: waitTimeout,
		}); err != nil {
			return actionResponse{}, withMovedProject(err, scope.moved)
		}
	}
	a.invalidateRouteCache()
	return scope.result(""), nil
}

func (a *serverApp) startContainer(ctx context.Context, projectName string, req containerActionRequest) (actionResponse, error) {
	if projectName == "" {
		return actionResponse{}, errdefs.InvalidParameter(fmt.Errorf("project is required"))
	}
	if req.Service != "" {
		return a.startServiceContainer(ctx, projectName, req)
	}
	if req.Container == "" {
		return actionResponse{}, errdefs.InvalidParameter(fmt.Errorf("container is required"))
	}

	runtime, err := a.dockerRuntime()
	if err != nil {
		return actionResponse{}, err
	}

	name := projectName
	var project *types.Project
	if req.Path != "" {
		project, _, name, err = a.resolvePSProject(ctx, projectName, req.Path)
		if err != nil {
			return actionResponse{}, err
		}
	}

	ctr, err := a.resolveTargetContainer(ctx, runtime.client, name, req.Container, "", 0)
	if err != nil {
		return actionResponse{}, err
	}
	unlock, err := a.lockContainerMutation(ctx, name, project, req.Path, ctr)
	if err != nil {
		return actionResponse{}, err
	}
	defer unlock()
	var moved *movedProject
	if project == nil {
		moved = a.movedContainers([]containertypes.Summary{ctr})
	}
	if _, err := runtime.client.ContainerStart(ctx, ctr.ID, mobyclient.ContainerStartOptions{}); err != nil {
		return actionResponse{}, withMovedProject(err, moved)
	}
	a.invalidateRouteCache()

	resp := a.actionResult(project, name, fmt.Sprintf("started container %s", containerDisplayName(ctr)))
	resp.Moved = moved
	return resp, nil
}

func (a *serverApp) stopProject(ctx context.Context, projectName string, req projectActionRequest) (actionResponse, error) {
	scope, err := a.resolveActionScope(ctx, projectName, req.Path, req.Services)
	if err != nil {
		return actionResponse{}, err
	}
	timeout, err := durationPointerFromSeconds(req.TimeoutSeconds)
	if err != nil {
		return actionResponse{}, err
	}
	// Stop only watches covering the requested services; unrelated service watches keep running.
	a.watches.stop(scope.name, req.Services)
	unlock, err := a.lockProjectMutation(ctx, scope.name, scope.keys...)
	if err != nil {
		return actionResponse{}, err
	}
	defer unlock()
	if err := a.verifyActionScopeOwnership(ctx, scope, req.Path); err != nil {
		return actionResponse{}, err
	}
	for _, target := range scope.targets {
		if err := scope.backend.Stop(ctx, scope.name, composeapi.StopOptions{
			Project:  target.project,
			Services: target.services,
			Timeout:  timeout,
		}); err != nil {
			return actionResponse{}, withMovedProject(err, scope.moved)
		}
	}
	a.invalidateRouteCache()
	return scope.result(""), nil
}

func (a *serverApp) restartProject(ctx context.Context, projectName string, req projectActionRequest) (actionResponse, error) {
	scope, err := a.resolveActionScope(ctx, projectName, req.Path, req.Services)
	if err != nil {
		return actionResponse{}, err
	}
	timeout, err := durationPointerFromSeconds(req.TimeoutSeconds)
	if err != nil {
		return actionResponse{}, err
	}
	unlock, err := a.lockProjectMutation(ctx, scope.name, scope.keys...)
	if err != nil {
		return actionResponse{}, err
	}
	defer unlock()
	if err := a.verifyActionScopeOwnership(ctx, scope, req.Path); err != nil {
		return actionResponse{}, err
	}
	for _, target := range scope.targets {
		if err := scope.backend.Restart(ctx, scope.name, composeapi.RestartOptions{
			Project:  target.project,
			Services: target.services,
			Timeout:  timeout,
			NoDeps:   req.NoDeps,
		}); err != nil {
			return actionResponse{}, withMovedProject(err, scope.moved)
		}
	}
	a.invalidateRouteCache()
	return scope.result(""), nil
}

func (a *serverApp) downProject(ctx context.Context, projectName string, req projectActionRequest) (actionResponse, error) {
	scope, err := a.resolveActionScope(ctx, projectName, req.Path, req.Services)
	if err != nil {
		return actionResponse{}, err
	}
	timeout, err := durationPointerFromSeconds(req.TimeoutSeconds)
	if err != nil {
		return actionResponse{}, err
	}
	a.watches.stop(scope.name, req.Services)
	unlock, err := a.lockProjectMutation(ctx, scope.name, scope.keys...)
	if err != nil {
		return actionResponse{}, err
	}
	defer unlock()
	if err := a.verifyActionScopeOwnership(ctx, scope, req.Path); err != nil {
		return actionResponse{}, err
	}
	for _, target := range scope.targets {
		if err := scope.backend.Down(ctx, scope.name, composeapi.DownOptions{
			RemoveOrphans: req.RemoveOrphans,
			Project:       target.project,
			Timeout:       timeout,
			Images:        req.Images,
			Volumes:       req.Volumes,
			Services:      target.services,
		}); err != nil {
			return actionResponse{}, withMovedProject(err, scope.moved)
		}
	}
	a.invalidateRouteCache()
	return scope.result(""), nil
}

func (a *serverApp) rmProject(ctx context.Context, projectName string, req rmRequest) (actionResponse, error) {
	return a.removeProjectContainers(ctx, projectName, req)
}

func (a *serverApp) pauseProject(ctx context.Context, projectName string, req projectActionRequest) (actionResponse, error) {
	scope, err := a.resolveContainerScope(ctx, projectName, req.Path, req.Services)
	if err != nil {
		return actionResponse{}, err
	}
	unlock, err := a.lockProjectMutation(ctx, scope.name, scope.keys...)
	if err != nil {
		return actionResponse{}, err
	}
	defer unlock()
	if err := a.verifyActionScopeOwnership(ctx, scope, req.Path); err != nil {
		return actionResponse{}, err
	}
	for _, target := range scope.targets {
		if err := scope.backend.Pause(ctx, scope.name, composeapi.PauseOptions{
			Project:        target.project,
			Services:       target.services,
			SkipIneligible: true,
		}); err != nil {
			return actionResponse{}, withMovedProject(err, scope.moved)
		}
	}
	a.invalidateRouteCache()
	return scope.result("pause freezes container processes in place; stop asks them to exit and leaves the containers stopped"), nil
}

func (a *serverApp) unpauseProject(ctx context.Context, projectName string, req projectActionRequest) (actionResponse, error) {
	scope, err := a.resolveContainerScope(ctx, projectName, req.Path, req.Services)
	if err != nil {
		return actionResponse{}, err
	}
	unlock, err := a.lockProjectMutation(ctx, scope.name, scope.keys...)
	if err != nil {
		return actionResponse{}, err
	}
	defer unlock()
	if err := a.verifyActionScopeOwnership(ctx, scope, req.Path); err != nil {
		return actionResponse{}, err
	}
	for _, target := range scope.targets {
		if err := scope.backend.UnPause(ctx, scope.name, composeapi.PauseOptions{
			Project:        target.project,
			Services:       target.services,
			SkipIneligible: true,
		}); err != nil {
			return actionResponse{}, withMovedProject(err, scope.moved)
		}
	}
	a.invalidateRouteCache()
	return scope.result(""), nil
}

func (a *serverApp) killProject(ctx context.Context, projectName string, req projectActionRequest) (actionResponse, error) {
	scope, err := a.resolveContainerScope(ctx, projectName, req.Path, req.Services)
	if err != nil {
		return actionResponse{}, err
	}
	unlock, err := a.lockProjectMutation(ctx, scope.name, scope.keys...)
	if err != nil {
		return actionResponse{}, err
	}
	defer unlock()
	if err := a.verifyActionScopeOwnership(ctx, scope, req.Path); err != nil {
		return actionResponse{}, err
	}
	idle := 0
	for _, target := range scope.targets {
		err := scope.backend.Kill(ctx, scope.name, composeapi.KillOptions{
			RemoveOrphans: req.RemoveOrphans,
			Project:       target.project,
			Services:      target.services,
			Signal:        req.Signal,
		})
		if errors.Is(err, composeapi.ErrNoResources) {
			// Only fail when no part of the project has running containers.
			idle++
			if idle < len(scope.targets) {
				continue
			}
		}
		if err != nil {
			return actionResponse{}, withMovedProject(err, scope.moved)
		}
	}
	a.invalidateRouteCache()
	return scope.result(""), nil
}

func (a *serverApp) commitProject(ctx context.Context, projectName string, req commitRequest) (actionResponse, error) {
	if req.Service == "" {
		return actionResponse{}, errdefs.InvalidParameter(fmt.Errorf("service is required"))
	}
	scope, err := a.resolveContainerScope(ctx, projectName, req.Path, []string{req.Service})
	if err != nil {
		return actionResponse{}, err
	}
	name, backend := scope.name, scope.backend
	unlock, err := a.lockProjectMutation(ctx, name, scope.keys...)
	if err != nil {
		return actionResponse{}, err
	}
	defer unlock()
	if err := a.verifyActionScopeOwnership(ctx, scope, req.Path); err != nil {
		return actionResponse{}, err
	}
	pause := true
	if req.Pause != nil {
		pause = *req.Pause
	}
	changes := opts.NewListOpts(nil)
	for _, change := range req.Changes {
		if err := changes.Set(change); err != nil {
			return actionResponse{}, errdefs.InvalidParameter(err)
		}
	}
	if err := backend.Commit(ctx, name, composeapi.CommitOptions{
		Service:   req.Service,
		Reference: req.Reference,
		Pause:     pause,
		Comment:   req.Comment,
		Author:    req.Author,
		Changes:   changes,
		Index:     req.Index,
	}); err != nil {
		return actionResponse{}, err
	}
	return actionResponse{
		OK:      true,
		Project: name,
		Message: "commit created an image from the selected service container",
	}, nil
}

type psRequest struct {
	path           string
	services       []string
	all            bool
	statuses       []string
	containersOnly bool
}

func (a *serverApp) psProject(ctx context.Context, name string, req psRequest) ([]composeapi.ContainerSummary, error) {
	var project *types.Project
	var backend composeapi.Compose
	var err error
	if req.containersOnly {
		if err := a.validateRequestPaths(req.path); err != nil {
			return nil, err
		}
		backend, err = a.backend()
	} else {
		project, backend, name, err = a.resolvePSProject(ctx, name, req.path)
	}
	if err != nil {
		return nil, err
	}
	includeAll := req.all || len(req.statuses) > 0
	containers, err := backend.Ps(ctx, name, composeapi.PsOptions{
		Project:  project,
		All:      includeAll,
		Services: req.services,
	})
	if err != nil {
		if project == nil || !errdefs.IsNotFound(err) {
			return nil, err
		}
		containers = nil
	}
	if project != nil && (includeAll || len(containers) == 0) {
		containers = mergeProjectContainers(containers, parsedProjectContainers(project, req.services))
	}
	if project != nil {
		for i := range containers {
			ctr := &containers[i]
			// Exposed ports are reachable through the gateway without a host binding.
			for _, port := range project.Services[ctr.Service].Ports {
				if port.Protocol == "" || port.Protocol == "tcp" {
					ctr.ConfiguredTargetPort = int(port.Target)
					ctr.AppProtocol = strings.ToLower(strings.TrimSpace(port.AppProtocol))
					break
				}
			}
		}
	}
	if len(req.statuses) > 0 {
		containers = filterByStatus(containers, req.statuses)
	}
	slices.SortFunc(containers, func(a, b composeapi.ContainerSummary) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
	return containers, nil
}

func mergeProjectContainers(containers, defined []composeapi.ContainerSummary) []composeapi.ContainerSummary {
	presentServices := make(map[string]struct{}, len(containers))
	for _, container := range containers {
		presentServices[container.Service] = struct{}{}
	}

	merged := slices.Clone(containers)
	for _, container := range defined {
		if _, ok := presentServices[container.Service]; ok {
			continue
		}
		merged = append(merged, container)
		presentServices[container.Service] = struct{}{}
	}
	return merged
}

type logsRequest struct {
	Path       string
	Services   []string
	Follow     bool
	Index      int
	Tail       string
	Since      string
	Until      string
	Timestamps bool
}

func (a *serverApp) streamLogs(ctx context.Context, projectName string, req logsRequest, w http.ResponseWriter) error {
	if req.Index > 0 && len(req.Services) != 1 {
		return errdefs.InvalidParameter(fmt.Errorf("index requires exactly one service"))
	}
	project, backend, name, err := a.resolvePSProject(ctx, projectName, req.Path)
	if err != nil {
		return err
	}

	services := slices.Clone(req.Services)
	if project != nil && len(services) == 0 {
		for serviceName, service := range project.Services {
			if service.Attach == nil || *service.Attach {
				services = append(services, serviceName)
			}
		}
	}

	stream, err := newTextSSEStream(w)
	if err != nil {
		return err
	}
	consumer := &sseLogConsumer{
		project: name,
		stream:  stream,
	}
	ch, unsubscribe := a.logs.subscribe(name)
	defer unsubscribe()
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				consumer.sendMessage(msg)
			}
		}
	}()
	tail := req.Tail
	if tail == "" {
		tail = "all"
	}
	return backend.Logs(ctx, name, consumer, composeapi.LogOptions{
		Project:    project,
		Services:   services,
		Follow:     req.Follow,
		Index:      req.Index,
		Tail:       tail,
		Since:      req.Since,
		Until:      req.Until,
		Timestamps: req.Timestamps,
	})
}

// resolvePSProject resolves a project for requests that only read or address
// existing containers. Docker still has the containers after the Compose files
// are deleted, broken, renamed or duplicated, so they stay addressable by project name.
func (a *serverApp) resolvePSProject(ctx context.Context, projectName, requestPath string) (*types.Project, composeapi.Compose, string, error) {
	backend, err := a.backend()
	if err != nil {
		return nil, nil, "", err
	}
	if err := a.validateRequestPaths(requestPath); err != nil {
		return nil, nil, "", err
	}
	project, err := a.resolveLoadedProject(ctx, backend, projectName, requestPath)
	if err != nil {
		if projectName != "" && (isComposeUnavailable(err) || errdefs.IsConflict(err)) {
			return nil, backend, projectName, nil
		}
		return nil, nil, "", err
	}
	return project, backend, project.Name, nil
}

func (a *serverApp) topProject(ctx context.Context, projectName, path string, services []string) ([]composeapi.ContainerProcSummary, error) {
	backend, name, err := a.resolveProjectName(ctx, projectName, path)
	if err != nil {
		return nil, err
	}
	containers, err := backend.Top(ctx, name, services)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(containers, func(a, b composeapi.ContainerProcSummary) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
	return containers, nil
}

func (a *serverApp) volumesProject(ctx context.Context, projectName, path string, services []string) ([]composeapi.VolumesSummary, error) {
	backend, name, err := a.resolveProjectName(ctx, projectName, path)
	if err != nil {
		return nil, err
	}
	return backend.Volumes(ctx, name, composeapi.VolumesOptions{Services: services})
}

func (a *serverApp) streamEvents(ctx context.Context, projectName, path string, services []string, since, until string, asJSON bool, w http.ResponseWriter) error {
	backend, name, err := a.resolveProjectName(ctx, projectName, path)
	if err != nil {
		return err
	}
	stream, err := newTextSSEStream(w)
	if err != nil {
		return err
	}
	return backend.Events(ctx, name, composeapi.EventsOptions{
		Services: services,
		Since:    since,
		Until:    until,
		Consumer: func(event composeapi.Event) error {
			return stream.Send("message", renderComposeEvent(event, asJSON))
		},
	})
}

// stopWatch returns the services that were watched, and whether there was a watch.
func (a *serverApp) stopWatch(projectName string, services ...string) ([]string, bool) {
	return a.watches.stop(projectName, services)
}

func (a *serverApp) streamWatch(ctx context.Context, projectName string, services []string, w http.ResponseWriter) error {
	return a.watches.stream(ctx, projectName, services, w)
}

func (a *serverApp) startWatch(project *types.Project, requestedServices []string, build bool, removeOrphans bool) error {
	target := a.watchTargetFor(project, requestedServices)
	return a.watches.start(target, func(ctx context.Context, consumer composeapi.LogConsumer) error {
		backend, err := a.backend(
			composepkg.WithOutputStream(newLogConsumerWriter(consumer, "stdout")),
			composepkg.WithErrorStream(newLogConsumerWriter(consumer, "stderr")),
		)
		if err != nil {
			return err
		}
		consumer.Status(composeapi.WatchLogger, "compose-server-watch-debug command="+analogUpCommand(project, requestedServices, build, true, removeOrphans))
		if len(requestedServices) > 0 {
			return a.watchServices(ctx, backend, project, requestedServices, build, consumer)
		}
		return a.watchWholeProject(ctx, backend, project, build, removeOrphans, consumer)
	})
}

func (a *serverApp) watchWholeProject(
	ctx context.Context,
	backend composeapi.Compose,
	project *types.Project,
	build, removeOrphans bool,
	consumer composeapi.LogConsumer,
) error {
	// Hold the exclusive project lock while establishing ownership and bringing
	// the project up, then release it before entering passive watch mode.
	unlock, err := a.mutations.lock(ctx, project.Name)
	if err != nil {
		return err
	}
	err = a.ensureProjectOwnership(ctx, project)
	if err == nil {
		err = a.upWholeProject(ctx, backend, project, build, removeOrphans)
	}
	unlock()
	if err != nil {
		return err
	}
	a.invalidateRouteCache()
	buildOptions := a.newBuildOptionsForServices(project, nil)
	return backend.Watch(ctx, project, composeapi.WatchOptions{Build: &buildOptions, LogTo: consumer})
}

// loadConfiguredProject is the single Compose loading pipeline used across all
// endpoints: it loads the YAML with the checkout identity available for
// interpolation, optionally selects specific services before env resolution,
// resolves runtime env, and labels the services with the checkout's project ID.
// Names are never rewritten: the Compose files own them.
func (a *serverApp) loadConfiguredProject(ctx context.Context, backend composeapi.Compose, options composeapi.ProjectLoadOptions, selectedServices ...string) (*types.Project, error) {
	options, identity, _ := a.withIdentity(options)
	return loadIdentifiedProject(ctx, backend, options, identity, selectedServices...)
}

func loadIdentifiedProject(ctx context.Context, backend composeapi.Compose, options composeapi.ProjectLoadOptions, identity projectIdentity, selectedServices ...string) (*types.Project, error) {
	project, err := loadComposeProject(ctx, backend, options)
	if err != nil {
		return nil, newProjectLoadError(err)
	}
	if len(selectedServices) > 0 {
		project, err = project.WithSelectedServices(selectedServices, types.IgnoreDependencies)
		if err != nil {
			return nil, errdefs.InvalidParameter(err)
		}
		project = project.WithoutUnnecessaryResources()
	}
	project, err = runtimeProject(project)
	if err != nil {
		return nil, newProjectLoadError(err)
	}
	labelProjectIdentity(project, identity)
	return project, nil
}

func (a *serverApp) loadProjectWithBackend(ctx context.Context, backend composeapi.Compose, requestPath string) (*types.Project, error) {
	ref, err := a.resolveProjectLoadRef(requestPath)
	if err != nil {
		return nil, err
	}
	return a.loadConfiguredProject(ctx, backend, composeapi.ProjectLoadOptions{
		WorkingDir:        ref.workingDir,
		ConfigPaths:       ref.configPaths,
		Offline:           true,
		ProjectOptionsFns: runtimeProjectLoadOptions(),
	})
}

// resolveLoadedProject is the single place a request is turned into a loaded
// project. A path names the Compose files to load; a project name alone is
// looked up among the discovered directories. When a named project's path no
// longer exists, the project is looked up by name, so clients holding the path
// of a moved directory keep working.
func (a *serverApp) resolveLoadedProject(ctx context.Context, backend composeapi.Compose, projectName, requestPath string) (*types.Project, error) {
	if requestPath == "" {
		if projectName == "" {
			return nil, errdefs.InvalidParameter(fmt.Errorf("project or path is required"))
		}
		return a.findProjectByName(ctx, backend, projectName)
	}
	project, err := a.loadProjectWithBackend(ctx, backend, requestPath)
	if err != nil {
		if projectName != "" && errors.Is(err, fs.ErrNotExist) {
			if located, findErr := a.findProjectByName(ctx, backend, projectName); findErr == nil || !errdefs.IsNotFound(findErr) {
				return located, findErr
			}
		}
		return nil, err
	}
	if projectName != "" && project.Name != projectName {
		mismatch := fmt.Errorf("project %q does not match requested project %q", project.Name, projectName)
		// A name change leaves the old containers in this directory without a
		// matching model. Only existing-container operations can still use them.
		containers, err := a.serviceContainers(ctx, projectName)
		if err != nil {
			return nil, err
		}
		for _, ctr := range containers {
			if a.sameProjectDir(ctr.Labels, project) {
				return nil, newProjectLoadError(mismatch)
			}
		}
		return nil, errdefs.InvalidParameter(mismatch)
	}
	return project, nil
}

func (a *serverApp) resolveProject(ctx context.Context, projectName, requestPath string) (*types.Project, composeapi.Compose, error) {
	backend, err := a.backend()
	if err != nil {
		return nil, nil, err
	}
	project, err := a.resolveLoadedProject(ctx, backend, projectName, requestPath)
	if err != nil {
		return nil, nil, err
	}
	return project, backend, nil
}

// findProjectByName finds the one discovered directory that declares a project
// name. Several directories declaring it is a conflict the user has to resolve.
func (a *serverApp) findProjectByName(ctx context.Context, backend composeapi.Compose, projectName string) (*types.Project, error) {
	discovered, failures, err := a.discoverProjects(ctx, backend, nil)
	if err != nil {
		return nil, err
	}
	if err := projectLoadFailuresError(projectName, failures); err != nil {
		return nil, err
	}
	copies := slices.DeleteFunc(discovered, func(project *types.Project) bool { return project.Name != projectName })
	switch len(copies) {
	case 0:
		return nil, errdefs.NotFound(fmt.Errorf("project %q not found", projectName))
	case 1:
		return copies[0], nil
	default:
		return nil, errdefs.Conflict(errors.New(a.duplicateProjectReason(copies, "")))
	}
}

type projectDisplay struct {
	group        string
	checkoutKind string
}

// discoverProjects loads the default Compose project of every discovered
// directory beneath the serve root. Only /ls requests display metadata, keyed
// by project so duplicate names use the owning checkout's information.
func (a *serverApp) discoverProjects(ctx context.Context, backend composeapi.Compose, display map[*types.Project]projectDisplay) ([]*types.Project, []projectLoadFailure, error) {
	dirs, err := findComposeDirectories(newDiscoveryOptions(a.config))
	if err != nil {
		return nil, nil, err
	}

	var projects []*types.Project
	var failures []projectLoadFailure
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		options := composeapi.ProjectLoadOptions{
			WorkingDir:        dir,
			Offline:           true,
			ProjectOptionsFns: runtimeProjectLoadOptions(),
		}
		var explicitName bool
		if display != nil {
			// Read the effective environment (including .env) before Compose
			// populates COMPOSE_PROJECT_NAME with its inferred value.
			options = withLoadOptions(options, func(o *loader.Options) {
				if o.Interpolate != nil {
					name, _ := o.Interpolate.LookupValue("COMPOSE_PROJECT_NAME")
					explicitName = name != ""
				}
			})
		}
		identified, identity, kind := a.withIdentity(options)
		project, err := loadIdentifiedProject(ctx, backend, identified, identity)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, nil, ctxErr
			}
			failures = append(failures, projectLoadFailure{dir: dir, name: failedProjectName(ctx, backend, identified), err: err})
			continue
		}
		if display != nil {
			info := projectDisplay{checkoutKind: kind}
			if !explicitName {
				info.group = groupFromComposeFiles(project.ComposeFiles)
			}
			display[project] = info
		}
		projects = append(projects, project)
	}
	return projects, failures, nil
}

// definedServices splits requested services into those the project defines and
// those it does not.
func definedServices(project *types.Project, requested []string) (defined, undefined []string) {
	for _, service := range requested {
		if _, err := project.GetService(service); err == nil {
			defined = append(defined, service)
		} else {
			undefined = append(undefined, service)
		}
	}
	return defined, undefined
}

func splitPathList(requestPath string) []string {
	raw := strings.Split(requestPath, ",")
	parts := make([]string, 0, len(raw))
	for _, part := range raw {
		part = strings.TrimSpace(part)
		if part != "" {
			parts = append(parts, part)
		}
	}
	return parts
}

func (a *serverApp) resolveProjectLoadRef(requestPath string) (projectLoadRef, error) {
	root := a.config.rootDir
	if requestPath == "" {
		if a.config.guestStacksPath != "" {
			files, err := a.mappedDefaultConfigFiles(root)
			return projectLoadRef{workingDir: root, configPaths: files}, err
		}
		return projectLoadRef{workingDir: root}, nil
	}

	parts := strings.Split(requestPath, ",")
	resolved := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		path, err := a.resolvePathValue(root, part)
		if err != nil {
			return projectLoadRef{}, err
		}
		resolved = append(resolved, path)
	}

	if len(resolved) == 0 {
		return projectLoadRef{}, errdefs.InvalidParameter(fmt.Errorf("path is required"))
	}

	if len(resolved) > 1 {
		return projectLoadRef{
			workingDir:  filepath.Dir(resolved[0]),
			configPaths: resolved,
		}, nil
	}

	info, err := os.Stat(resolved[0])
	if err == nil && info.IsDir() {
		if a.config.guestStacksPath != "" {
			files, err := a.mappedDefaultConfigFiles(resolved[0])
			if err != nil {
				return projectLoadRef{}, err
			}
			return projectLoadRef{workingDir: resolved[0], configPaths: files}, nil
		}
		return projectLoadRef{workingDir: resolved[0]}, nil
	}

	return projectLoadRef{
		workingDir:  filepath.Dir(resolved[0]),
		configPaths: resolved,
	}, nil
}

func (a *serverApp) resolvePathValue(root, requestPath string) (string, error) {
	candidate := filepath.Clean(requestPath)
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Clean(filepath.Join(root, candidate))
	} else if a.config.guestStacksPath == "" {
		// Standalone serve retains its trusted-local absolute-path behavior.
		return candidate, nil
	}
	if a.config.guestStacksPath != "" {
		return resolveMappedProjectPath(root, candidate)
	}
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errdefs.InvalidParameter(fmt.Errorf("path escapes serve root: %s", requestPath))
	}
	return candidate, nil
}

// Match the CLI's --build policy: an existing local image must not skip the build.
func prepareProjectForBuild(project *types.Project) {
	for name, service := range project.Services {
		if service.Build != nil {
			service.PullPolicy = types.PullPolicyBuild
			project.Services[name] = service
		}
	}
}

func (a *serverApp) newBuildOptionsForServices(project *types.Project, services []string) composeapi.BuildOptions {
	return composeapi.BuildOptions{
		Progress: "plain",
		Services: serviceSelection(project, services),
		Deps:     true,
	}
}

func serviceSelection(project *types.Project, services []string) []string {
	if len(services) == 0 {
		return project.ServiceNames()
	}
	return services
}

func analogUpCommand(project *types.Project, services []string, build bool, watch bool, removeOrphans bool) string {
	args := []string{"docker", "compose"}
	if project != nil {
		for _, file := range project.ComposeFiles {
			args = append(args, "-f", file)
		}
	}
	args = append(args, "up")
	if watch {
		args = append(args, "--watch")
	}
	if build {
		args = append(args, "--build")
	}
	if removeOrphans {
		args = append(args, "--remove-orphans")
	}
	args = append(args, services...)
	return strings.Join(args, " ")
}

func prepareProjectForWatch(project *types.Project) {
	for index, service := range project.Services {
		if service.Build != nil && service.Develop != nil {
			service.PullPolicy = types.PullPolicyBuild
		}
		project.Services[index] = service
	}
}

func runtimeProject(project *types.Project) (*types.Project, error) {
	return project.WithServicesEnvironmentResolved(true)
}

func runtimeProjectLoadOptions() []composecli.ProjectOptionsFn {
	return []composecli.ProjectOptionsFn{composecli.WithoutEnvironmentResolution}
}

func watchRequestBuild(req watchRequest) bool {
	if req.Build == nil {
		return true
	}
	return *req.Build
}

type logConsumerWriter struct {
	consumer composeapi.LogConsumer
	stream   string
	mu       sync.Mutex
	pending  string
}

type sseLogConsumer struct {
	project string
	stream  *textSSEStream
	mu      sync.Mutex
}

func (c *sseLogConsumer) Log(containerName, message string) {
	c.send("stdout", containerName, message)
}

func (c *sseLogConsumer) Err(containerName, message string) {
	c.send("stderr", containerName, message)
}

func (c *sseLogConsumer) Status(containerName, message string) {
	c.send("status", containerName, message)
}

func (c *sseLogConsumer) send(stream, source, message string) {
	c.sendMessage(sseMessage{
		Project: c.project,
		Stream:  stream,
		Source:  source,
		Message: message,
		Time:    time.Now().UTC(),
	})
}

func (c *sseLogConsumer) sendMessage(msg sseMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.stream.Send("message", string(mustMarshalSSE(msg)))
}

func newLogConsumerWriter(consumer composeapi.LogConsumer, stream string) *logConsumerWriter {
	return &logConsumerWriter{
		consumer: consumer,
		stream:   stream,
	}
}

func (w *logConsumerWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.pending += strings.ReplaceAll(strings.ReplaceAll(string(p), "\r\n", "\n"), "\r", "\n")
	for {
		line, rest, ok := strings.Cut(w.pending, "\n")
		if !ok {
			break
		}
		w.pending = rest
		if strings.TrimSpace(line) == "" {
			continue
		}
		if w.stream == "stderr" {
			w.consumer.Err(composeapi.ResourceCompose, line)
		} else {
			w.consumer.Log(composeapi.ResourceCompose, line)
		}
	}
	return len(p), nil
}

func decodeJSONBody(r *http.Request, out any) error {
	if r.Body == nil || r.ContentLength == 0 {
		return nil
	}
	return httputils.ReadJSON(r, out)
}

func writeJSON(w http.ResponseWriter, code int, v any) error {
	return httputils.WriteJSON(w, code, v)
}

func writeContent(w http.ResponseWriter, code int, contentType string, content []byte) error {
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(code)
	_, err := w.Write(content)
	return err
}

func parsedProjectContainers(project *types.Project, selectedServices []string) []composeapi.ContainerSummary {
	summaries := []composeapi.ContainerSummary{}
	for _, serviceName := range project.ServiceNames() {
		if len(selectedServices) > 0 && !slices.Contains(selectedServices, serviceName) {
			continue
		}

		service := project.Services[serviceName]
		name := parsedProjectContainerName(project.Name, service, 1)
		summaries = append(summaries, composeapi.ContainerSummary{
			Name:       name,
			Names:      []string{name},
			Image:      composeapi.GetImageNameOrDefault(service, project.Name),
			Command:    parsedProjectCommand(service),
			Project:    project.Name,
			Service:    service.Name,
			State:      containertypes.ContainerState("uncreated"),
			Status:     "uncreated",
			Publishers: parsedProjectPublishers(service),
			Labels:     service.CustomLabels,
		})
	}
	return summaries
}

func parsedProjectContainerName(projectName string, service types.ServiceConfig, index int) string {
	if service.ContainerName != "" {
		return service.ContainerName
	}
	return strings.Join([]string{projectName, service.Name, strconv.Itoa(index)}, composeapi.Separator)
}

func parsedProjectCommand(service types.ServiceConfig) string {
	if len(service.Command) == 0 {
		return ""
	}
	return strings.Join([]string(service.Command), " ")
}

func parsedProjectPublishers(service types.ServiceConfig) composeapi.PortPublishers {
	publishers := composeapi.PortPublishers{}
	for _, port := range service.Ports {
		published := 0
		if port.Published != "" {
			if value, err := strconv.Atoi(port.Published); err == nil {
				published = value
			}
		}

		publishers = append(publishers, composeapi.PortPublisher{
			URL:           port.HostIP,
			TargetPort:    int(port.Target),
			PublishedPort: published,
			Protocol:      port.Protocol,
		})
	}
	sort.Sort(publishers)
	return publishers
}

func (a *serverApp) actionResult(project *types.Project, name string, message string) actionResponse {
	resp := actionResponse{
		OK:       true,
		Project:  name,
		Watching: false,
		WatchURL: "",
		Message:  message,
	}
	if project != nil {
		resp.ConfigFiles = strings.Join(project.ComposeFiles, ",")
	}
	return resp
}

func durationPointerFromSeconds(seconds *int) (*time.Duration, error) {
	if seconds == nil {
		return nil, nil
	}
	if *seconds < 0 {
		return nil, errdefs.InvalidParameter(fmt.Errorf("timeoutSeconds must be >= 0"))
	}
	value := time.Duration(*seconds) * time.Second
	return &value, nil
}

func durationFromSeconds(seconds *int) (time.Duration, error) {
	if seconds == nil {
		return 0, nil
	}
	if *seconds < 0 {
		return 0, errdefs.InvalidParameter(fmt.Errorf("waitTimeoutSeconds must be >= 0"))
	}
	return time.Duration(*seconds) * time.Second, nil
}

func renderComposeEvent(event composeapi.Event, asJSON bool) string {
	if asJSON {
		payload, err := json.Marshal(map[string]any{
			"time":       event.Timestamp,
			"type":       "container",
			"service":    event.Service,
			"id":         event.Container,
			"action":     event.Status,
			"attributes": event.Attributes,
		})
		if err == nil {
			return string(payload)
		}
	}
	return event.String()
}

func watchURL(project string, enabled bool) string {
	if !enabled {
		return ""
	}
	return "/watch/" + project
}

func buildURL(buildID string) string {
	if buildID == "" {
		return ""
	}
	return "/builds/" + buildID + "/stream"
}

type sseMessage struct {
	BuildID string    `json:"buildId,omitempty"`
	Project string    `json:"project"`
	Stream  string    `json:"stream"`
	Source  string    `json:"source"`
	Message string    `json:"message"`
	Time    time.Time `json:"time"`
}

func marshalSSE(msg sseMessage) ([]byte, error) {
	return json.Marshal(msg)
}
