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
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	containertypes "github.com/moby/moby/api/types/container"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/server/errdefs"
)

// actionTarget selects services of a loaded project, or of existing containers
// when project is nil (e.g. when Compose files are missing or broken).
type actionTarget struct {
	project  *types.Project
	services []string
}

// actionScope is what a request on an existing project applies to. Containers
// are always selected by project name, never by path.
type actionScope struct {
	name    string
	backend composeapi.Compose
	project *types.Project
	targets []actionTarget
	moved   *movedProject
	// keys are the project or service keys to lock; empty means the whole project.
	keys []string
}

func (s *actionScope) result(message string) actionResponse {
	resp := actionResponse{OK: true, Project: s.name, Message: message, Moved: s.moved}
	if s.project != nil {
		resp.ConfigFiles = strings.Join(s.project.ComposeFiles, ",")
	}
	return resp
}

// resolveActionScope selects what to act on. Compose files are used when they
// load; otherwise the project's existing containers are managed by name.
func (a *serverApp) resolveActionScope(ctx context.Context, projectName, requestPath string, services []string) (*actionScope, error) {
	backend, err := a.backend()
	if err != nil {
		return nil, err
	}
	project, loadErr := a.resolveLoadedProject(ctx, backend, projectName, requestPath)
	if loadErr != nil {
		if projectName == "" || !isComposeUnavailable(loadErr) && !errdefs.IsConflict(loadErr) {
			return nil, loadErr
		}
		return a.containerActionScope(ctx, backend, projectName, requestPath, services, loadErr)
	}
	containers, err := a.serviceContainers(ctx, project.Name)
	if err != nil {
		return nil, err
	}
	// A directory that only shares the project name must not stop or remove the
	// containers of the directory that owns it. Containers created from this
	// directory stay manageable even when its project ID file was replaced.
	if err := a.checkProjectActionOwnership(project, containers); err != nil {
		return nil, err
	}
	scope := &actionScope{name: project.Name, backend: backend, project: project}
	defined, _ := definedServices(project, services)
	if len(services) == 0 || len(defined) > 0 {
		scope.targets = append(scope.targets, actionTarget{project: project, services: defined})
	}
	// Existing containers of services the Compose files do not define are managed
	// when explicitly requested, or when their own Compose files are gone.
	leftover := slices.DeleteFunc(containers, func(ctr containertypes.Summary) bool {
		service := ctr.Labels[composeapi.ServiceLabel]
		if projectDefinesService(project, service) {
			return true
		}
		if len(services) > 0 {
			return !slices.Contains(services, service)
		}
		return len(a.missingComposeFiles(ctr.Labels)) == 0
	})
	if len(leftover) > 0 {
		scope.targets = append(scope.targets, actionTarget{services: containerServices(leftover)})
	}
	if len(scope.targets) == 0 {
		return nil, errdefs.InvalidParameter(fmt.Errorf("service not found: %s", strings.Join(services, ",")))
	}
	if len(services) > 0 {
		for _, target := range scope.targets {
			scope.keys = append(scope.keys, serviceKeys(project.Name, target.services...)...)
		}
	}
	return scope, nil
}

// containerActionScope selects existing containers by project name. loadErr is
// the reason the Compose files are unavailable, if they were requested.
func (a *serverApp) containerActionScope(ctx context.Context, backend composeapi.Compose, projectName, requestPath string, services []string, loadErr error) (*actionScope, error) {
	containers, err := a.serviceContainers(ctx, projectName)
	if err != nil {
		return nil, err
	}
	if err := a.checkPathOwnership(projectName, requestPath, containers); err != nil {
		return nil, err
	}
	if loadErr != nil {
		if len(containers) == 0 {
			return nil, loadErr
		}
		if len(services) > 0 && len(selectServices(containers, services)) == 0 {
			return nil, errdefs.NotFound(fmt.Errorf("no containers found for service: %s", strings.Join(services, ",")))
		}
	}
	return &actionScope{
		name:    projectName,
		backend: backend,
		targets: []actionTarget{{services: services}},
		keys:    serviceKeys(projectName, services...),
		moved: a.movedContainers(slices.DeleteFunc(containers, func(ctr containertypes.Summary) bool {
			return len(services) > 0 && !slices.Contains(services, ctr.Labels[composeapi.ServiceLabel])
		})),
	}, nil
}

// resolveContainerScope is resolveActionScope for label-only actions:
// without a path they apply directly to all containers of the project.
func (a *serverApp) resolveContainerScope(ctx context.Context, projectName, requestPath string, services []string) (*actionScope, error) {
	if requestPath != "" {
		return a.resolveActionScope(ctx, projectName, requestPath, services)
	}
	if projectName == "" {
		return nil, errdefs.InvalidParameter(fmt.Errorf("project is required"))
	}
	backend, err := a.backend()
	if err != nil {
		return nil, err
	}
	return a.containerActionScope(ctx, backend, projectName, "", services, nil)
}

func (a *serverApp) checkProjectActionOwnership(project *types.Project, containers []containertypes.Summary) error {
	identity := a.identityForDir(projectDir(project))
	for _, ctr := range containers {
		if conflict := a.containerOwnershipConflict(ctr, project, identity); conflict != nil && !a.sameProjectDir(ctr.Labels, project) {
			return conflict
		}
	}
	return nil
}

// verifyActionScopeOwnership re-validates container ownership under the caller's
// mutation lock so concurrent container creation cannot bypass pre-lock checks.
func (a *serverApp) verifyActionScopeOwnership(ctx context.Context, scope *actionScope, requestPath string) error {
	if scope.project == nil && requestPath == "" {
		return nil
	}
	containers, err := a.serviceContainers(ctx, scope.name)
	if err != nil {
		return err
	}
	return a.checkActionScopeOwnership(scope, requestPath, containers)
}

func (a *serverApp) checkActionScopeOwnership(scope *actionScope, requestPath string, containers []containertypes.Summary) error {
	if scope.project == nil {
		return a.checkPathOwnership(scope.name, requestPath, containers)
	}
	return a.checkProjectActionOwnership(scope.project, containers)
}

// Keep container mutations on the same ownership and watch checks as service actions.
func (a *serverApp) lockContainerMutation(ctx context.Context, name string, project *types.Project, path string, ctr containertypes.Summary) (func(), error) {
	unlock, err := a.lockProjectMutation(ctx, name, serviceKeys(name, ctr.Labels[composeapi.ServiceLabel])...)
	if err != nil {
		return nil, err
	}
	scope := &actionScope{name: name, project: project}
	if err := a.verifyActionScopeOwnership(ctx, scope, path); err != nil {
		unlock()
		return nil, err
	}
	// One-off containers are absent from the regular project snapshot.
	if err := a.checkActionScopeOwnership(scope, path, []containertypes.Summary{ctr}); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// resolveProjectName validates a read request that addresses a project by name or path.
func (a *serverApp) resolveProjectName(ctx context.Context, projectName, requestPath string) (composeapi.Compose, string, error) {
	backend, err := a.backend()
	if err != nil {
		return nil, "", err
	}
	if requestPath == "" {
		if projectName == "" {
			return nil, "", errdefs.InvalidParameter(fmt.Errorf("project is required"))
		}
		return backend, projectName, nil
	}
	project, err := a.resolveLoadedProject(ctx, backend, projectName, requestPath)
	if err != nil {
		if projectName == "" || !isComposeUnavailable(err) && !errdefs.IsConflict(err) {
			return nil, "", err
		}
		return backend, projectName, nil
	}
	return backend, project.Name, nil
}
