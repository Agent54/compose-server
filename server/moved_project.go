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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	containertypes "github.com/moby/moby/api/types/container"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/server/errdefs"
)

// movedProject tells API clients that a project's Compose files are not
// available, so requests only apply to its existing containers.
type movedProject struct {
	MissingFiles []string `json:"missingFiles"`
	Message      string   `json:"message"`
}

func newMovedProject(files []string) *movedProject {
	return &movedProject{
		MissingFiles: files,
		Message: fmt.Sprintf(
			"Compose file %s is not available, the project was moved or deleted; existing containers keep their original configuration",
			strings.Join(files, ", "),
		),
	}
}

// movedProjectError adds the missing Compose file details to a failed request.
type movedProjectError struct {
	err   error
	moved *movedProject
}

func (e *movedProjectError) Error() string { return e.err.Error() }

func (e *movedProjectError) Unwrap() error { return e.err }

func withMovedProject(err error, moved *movedProject) error {
	if err == nil || moved == nil {
		return err
	}
	return &movedProjectError{err: err, moved: moved}
}

func errComposeFilesMissing(moved *movedProject) error {
	return withMovedProject(errdefs.NotFound(errors.New(moved.Message)), moved)
}

// isComposeUnavailable reports errors caused by missing or broken Compose files,
// as opposed to invalid requests.
func isComposeUnavailable(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errdefs.IsNotFound(err) || isProjectLoadError(err)
}

// hostComposePath maps a path recorded on a container to this host. Containers
// created inside the Docker VM record guest paths, which only resolve beneath
// the stacks folder.
func (a *serverApp) hostComposePath(path string) (string, bool) {
	if !filepath.IsAbs(path) {
		return "", false
	}
	if a.config.guestStacksPath == "" {
		return path, true
	}
	for _, root := range []string{a.config.rootDir, canonicalPath(a.config.rootDir), a.config.guestStacksPath} {
		if relative, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(relative) {
			return filepath.Join(a.config.rootDir, relative), true
		}
	}
	return "", false
}

// missingComposeFiles lists the recorded Compose files when none of them exists
// anymore. Paths that cannot be checked from this host count as existing.
func (a *serverApp) missingComposeFiles(labels map[string]string) []string {
	files := splitPathList(labels[composeapi.ConfigFilesLabel])
	for _, file := range files {
		path, ok := a.hostComposePath(file)
		if !ok {
			return nil
		}
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			return nil
		}
	}
	return files
}

// movedContainers describes the missing Compose files of the given containers,
// or returns nil when all of their files still exist.
func (a *serverApp) movedContainers(containers []containertypes.Summary) *movedProject {
	var files []string
	for _, ctr := range containers {
		for _, file := range a.missingComposeFiles(ctr.Labels) {
			if !slices.Contains(files, file) {
				files = append(files, file)
			}
		}
	}
	if len(files) == 0 {
		return nil
	}
	return newMovedProject(files)
}

// serviceContainers lists regular (non-oneoff, non-hook) containers of a project.
func (a *serverApp) serviceContainers(ctx context.Context, projectName string) ([]containertypes.Summary, error) {
	if a.stats == nil {
		return nil, nil
	}
	runtime, err := a.dockerRuntime()
	if err != nil {
		return nil, err
	}
	containers, err := listProjectContainers(ctx, runtime.client, projectName, true, nil)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(containers), func(ctr containertypes.Summary) bool {
		return strings.EqualFold(ctr.Labels[composeapi.OneoffLabel], "true") || ctr.Labels[composeapi.HookLabel] != ""
	}), nil
}

func containerServices(containers []containertypes.Summary) []string {
	var services []string
	for _, ctr := range containers {
		if service := ctr.Labels[composeapi.ServiceLabel]; service != "" && !slices.Contains(services, service) {
			services = append(services, service)
		}
	}
	slices.Sort(services)
	return services
}

func selectServices(containers []containertypes.Summary, requested []string) []string {
	return containerServices(slices.DeleteFunc(slices.Clone(containers), func(ctr containertypes.Summary) bool {
		return len(requested) > 0 && !slices.Contains(requested, ctr.Labels[composeapi.ServiceLabel])
	}))
}

func projectDefinesService(project *types.Project, service string) bool {
	if project == nil {
		return false
	}
	_, enabled := project.Services[service]
	_, disabled := project.DisabledServices[service]
	return enabled || disabled
}

// containerProjectDir returns the canonical host working directory recorded on
// a container, falling back to the directory of its first recorded Compose file.
func (a *serverApp) containerProjectDir(labels map[string]string) string {
	dir := labels[composeapi.WorkingDirLabel]
	if dir == "" {
		if files := splitPathList(labels[composeapi.ConfigFilesLabel]); len(files) > 0 {
			dir = filepath.Dir(files[0])
		}
	}
	if dir == "" {
		return ""
	}
	if hostDir, ok := a.hostComposePath(dir); ok {
		return canonicalPath(hostDir)
	}
	return canonicalPath(dir)
}

func (a *serverApp) sameProjectDir(labels map[string]string, project *types.Project) bool {
	recordedDir := a.containerProjectDir(labels)
	if recordedDir == "" || project == nil {
		return false
	}
	dir := projectDir(project)
	return dir != "" && recordedDir == canonicalPath(dir)
}

// upScope is what an up request applies to. Without a project, only the
// existing containers of a project whose Compose files are gone are left to start.
type upScope struct {
	name     string
	backend  composeapi.Compose
	project  *types.Project
	services []string
	moved    *movedProject
}

func (a *serverApp) resolveUp(ctx context.Context, projectName, requestPath string, services []string) (*upScope, error) {
	backend, err := a.backend()
	if err != nil {
		return nil, err
	}
	project, err := a.resolveLoadedProject(ctx, backend, projectName, requestPath)
	if err != nil {
		if projectName != "" && (errors.Is(err, fs.ErrNotExist) || errdefs.IsNotFound(err)) {
			return a.resolveContainersUp(ctx, backend, projectName, services, err)
		}
		return nil, err
	}
	if _, undefined := definedServices(project, services); len(undefined) > 0 {
		return nil, errdefs.InvalidParameter(fmt.Errorf("service not found: %s", strings.Join(undefined, ",")))
	}
	return &upScope{name: project.Name, backend: backend, project: project, services: services}, nil
}

// resolveContainersUp handles up requests for a project whose Compose files no
// longer exist anywhere: its existing containers can still be started.
func (a *serverApp) resolveContainersUp(ctx context.Context, backend composeapi.Compose, projectName string, services []string, cause error) (*upScope, error) {
	containers, err := a.serviceContainers(ctx, projectName)
	if err != nil {
		return nil, err
	}
	moved := a.movedContainers(containers)
	if moved == nil {
		return nil, errdefs.NotFound(cause)
	}
	if len(selectServices(containers, services)) == 0 {
		return nil, withMovedProject(errdefs.NotFound(fmt.Errorf("no containers found for service: %s", strings.Join(services, ","))), moved)
	}
	return &upScope{name: projectName, backend: backend, services: services, moved: moved}, nil
}

// startMovedContainers starts what is left of a project without Compose files.
func (a *serverApp) startMovedContainers(ctx context.Context, scope *upScope) (actionResponse, error) {
	unlock, err := a.lockProjectMutation(ctx, scope.name, serviceKeys(scope.name, scope.services...)...)
	if err != nil {
		return actionResponse{}, err
	}
	defer unlock()
	if err := scope.backend.Start(ctx, scope.name, composeapi.StartOptions{AttachTo: scope.services, Services: scope.services}); err != nil {
		return actionResponse{}, withMovedProject(err, scope.moved)
	}
	a.invalidateRouteCache()
	return actionResponse{OK: true, Project: scope.name, Message: "started existing containers", Moved: scope.moved}, nil
}

// markMovedStacks reports stacks whose containers refer to Compose files that
// no longer exist. A stack that discovery found elsewhere was only moved: its
// containers keep the old path until they are recreated, and nothing is missing.
func (a *serverApp) markMovedStacks(existing, discovered []composeapi.Stack) {
	for i, stack := range existing {
		var present, missing []string
		for _, file := range splitPathList(stack.ConfigFiles) {
			if len(a.missingComposeFiles(map[string]string{composeapi.ConfigFilesLabel: file})) > 0 {
				missing = append(missing, file)
			} else {
				present = append(present, file)
			}
		}
		if len(missing) == 0 {
			continue
		}
		if slices.ContainsFunc(discovered, func(other composeapi.Stack) bool {
			return other.Name == stack.Name && other.Status != "error" && other.ConfigFiles != ""
		}) {
			existing[i].ConfigFiles = strings.Join(present, ",")
			continue
		}
		// Keep the old path of a stack that has no other location: clients use it
		// to address the stack.
		if len(present) > 0 {
			existing[i].ConfigFiles = strings.Join(present, ",")
		} else {
			existing[i].ContainersOnly = true
		}
		existing[i].MissingConfigFiles = missing
		existing[i].Reason = newMovedProject(missing).Message
	}
}

func canonicalPath(path string) string {
	cleaned := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return resolved
	}
	// Resolve symlinks on the longest existing ancestor so deleted or not-yet-created
	// paths still match canonical paths on systems like macOS (/var -> /private/var).
	var tail []string
	cur := cleaned
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			slices.Reverse(tail)
			return filepath.Join(append([]string{resolved}, tail...)...)
		}
	}
}
