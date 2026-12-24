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
	"errors"
	"fmt"
	"io/fs"
	"slices"

	"github.com/compose-spec/compose-go/v2/types"
	containertypes "github.com/moby/moby/api/types/container"
	mobyclient "github.com/moby/moby/client"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/server/errdefs"
)

// startServiceContainer creates at most one service replica, then starts it through Compose.
// Dependencies and other replicas are never started by this operation.
func (a *serverApp) startServiceContainer(ctx context.Context, projectName string, req containerActionRequest) (result actionResponse, startErr error) {
	if req.Container != "" || req.Path == "" {
		return actionResponse{}, errdefs.InvalidParameter(fmt.Errorf("service start requires path and cannot include container"))
	}
	unlock, err := a.lockProjectMutation(ctx, projectName, serviceKeys(projectName, req.Service)...)
	if err != nil {
		return actionResponse{}, err
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	buildID := a.builds.start(projectName, req.Service)
	defer func() {
		if startErr != nil {
			_, _ = fmt.Fprintf(a.builds.writer(buildID, projectName, "stderr"), "%v\n", startErr)
		}
		a.builds.finish(buildID, startErr == nil)
	}()
	backend, err := a.instrumentedBuildBackend(buildID, projectName)
	if err != nil {
		return actionResponse{}, err
	}
	runtime, err := a.dockerRuntime()
	if err != nil {
		return actionResponse{}, err
	}
	project, err := a.loadServiceProject(ctx, projectName, req.Path, req.Service, backend)
	if errors.Is(err, fs.ErrNotExist) || errdefs.IsNotFound(err) {
		result, err = a.startExistingServiceContainer(ctx, projectName, req.Service, runtime.client, err)
		if err != nil {
			return actionResponse{}, err
		}
		a.invalidateRouteCache()
		result.BuildID, result.BuildURL = buildID, buildURL(buildID)
		return result, nil
	}
	if err != nil {
		return actionResponse{}, err
	}
	existing, err := a.serviceContainers(ctx, projectName)
	if err != nil {
		return actionResponse{}, err
	}
	unlock, existing, err = a.establishCreateOwnership(ctx, project, unlock, existing, false)
	if err != nil {
		return actionResponse{}, err
	}
	ctr, err := a.ensureSingleServiceContainer(ctx, backend, project, req.Service, existing)
	if err != nil {
		return actionResponse{}, err
	}
	if err := backend.Start(ctx, project.Name, composeapi.StartOptions{Project: project, ContainerID: ctr.ID}); err != nil {
		return actionResponse{}, err
	}
	a.invalidateRouteCache()
	result = a.actionResult(project, project.Name, fmt.Sprintf("started container %s", containerDisplayName(ctr)))
	result.BuildID, result.BuildURL = buildID, buildURL(buildID)
	return result, nil
}

// startExistingServiceContainer handles a project whose Compose files no longer
// exist anywhere. It starts the existing container as-is and reports the
// missing files.
func (a *serverApp) startExistingServiceContainer(ctx context.Context, name, service string, client mobyclient.APIClient, cause error) (actionResponse, error) {
	containers, err := a.serviceContainers(ctx, name)
	if err != nil {
		return actionResponse{}, err
	}
	containers = slices.DeleteFunc(containers, func(ctr containertypes.Summary) bool {
		return ctr.Labels[composeapi.ServiceLabel] != service
	})
	moved := a.movedContainers(containers)
	if moved == nil {
		return actionResponse{}, errdefs.NotFound(cause)
	}
	ctr, err := firstServiceContainer(containers)
	if err != nil {
		return actionResponse{}, withMovedProject(err, moved)
	}
	if _, err := client.ContainerStart(ctx, ctr.ID, mobyclient.ContainerStartOptions{}); err != nil {
		return actionResponse{}, withMovedProject(err, moved)
	}
	result := a.actionResult(nil, name, fmt.Sprintf("started container %s", containerDisplayName(ctr)))
	result.Moved = moved
	return result, nil
}

// loadServiceProject activates the named service's profiles during loading, then
// excludes dependencies before resolving env files or other runtime resources.
func (a *serverApp) loadServiceProject(ctx context.Context, name, path, service string, backend composeapi.Compose) (*types.Project, error) {
	ref, err := a.resolveProjectLoadRef(path)
	if err != nil {
		return nil, err
	}
	options := composeapi.ProjectLoadOptions{
		WorkingDir: ref.workingDir, ConfigPaths: ref.configPaths, Services: []string{service},
		Offline: true, ProjectOptionsFns: runtimeProjectLoadOptions(),
	}
	project, err := a.loadConfiguredProject(ctx, backend, options, service)
	if errors.Is(err, fs.ErrNotExist) {
		// The directory was moved: find the project again by its name.
		located, findErr := a.findProjectByName(ctx, backend, name)
		if findErr != nil {
			if errdefs.IsNotFound(findErr) {
				return nil, err
			}
			return nil, findErr
		}
		options.WorkingDir, options.ConfigPaths = located.WorkingDir, located.ComposeFiles
		project, err = a.loadConfiguredProject(ctx, backend, options, service)
	}
	if err != nil {
		return nil, err
	}
	if project.Name != name {
		return nil, errdefs.InvalidParameter(fmt.Errorf("project %q does not match requested project %q", project.Name, name))
	}
	return project, nil
}

// ensureSingleServiceContainer reuses replica one or creates it additively when
// the entire project/service identity is absent. Other replicas are preserved.
func (a *serverApp) ensureSingleServiceContainer(
	ctx context.Context,
	backend composeapi.Compose,
	project *types.Project,
	service string,
	existing []containertypes.Summary,
) (containertypes.Summary, error) {
	selected, err := project.WithSelectedServices([]string{service}, types.IgnoreDependencies)
	if err != nil {
		return containertypes.Summary{}, errdefs.InvalidParameter(err)
	}
	containers := filterServiceContainers(existing, []string{service})
	if len(containers) > 0 {
		return firstServiceContainer(containers)
	}
	config := selected.Services[service]
	config.SetScale(1)
	selected.Services[service] = config
	selected = selected.WithoutUnnecessaryResources()
	options := composeapi.CreateOptions{
		Build:    &composeapi.BuildOptions{Services: []string{service}, Progress: "plain"},
		Services: []string{service}, Recreate: composeapi.RecreateNever,
		RecreateDependencies: composeapi.RecreateNever, IgnoreOrphans: true, Additive: true,
	}
	if err := backend.Create(ctx, selected, options); err != nil {
		return containertypes.Summary{}, err
	}
	containers, err = a.serviceContainers(ctx, project.Name)
	if err != nil {
		return containertypes.Summary{}, err
	}
	return firstServiceContainer(filterServiceContainers(containers, []string{service}))
}

// firstServiceContainer selects replica one without converging the service scale.
func firstServiceContainer(containers []containertypes.Summary) (containertypes.Summary, error) {
	for _, ctr := range containers {
		if ctr.Labels[composeapi.ContainerNumberLabel] == "1" {
			return ctr, nil
		}
	}
	// Do not scale down an existing service just because its first replica is missing.
	return containertypes.Summary{}, errdefs.NotFound(fmt.Errorf("first service container is missing; select an existing container by ID or name"))
}
