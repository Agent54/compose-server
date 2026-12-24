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
	"slices"
	"strings"

	containertypes "github.com/moby/moby/api/types/container"
	mobyclient "github.com/moby/moby/client"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/server/errdefs"
)

// Remove existing containers by their recorded identity. Their Compose files
// and service definitions may already have been deleted from the stacks tree.
func (a *serverApp) removeProjectContainers(ctx context.Context, projectName string, req rmRequest) (actionResponse, error) {
	if projectName == "" {
		return actionResponse{}, errdefs.InvalidParameter(fmt.Errorf("project is required"))
	}
	if err := a.validateRequestPaths(req.Path); err != nil {
		return actionResponse{}, err
	}
	runtime, err := a.dockerRuntime()
	if err != nil {
		return actionResponse{}, err
	}
	name := strings.ToLower(projectName)
	services := req.Services
	if a.watches.covers(name, services) {
		if req.Path != "" || !req.Stop {
			all, err := a.listOwnedProjectContainers(ctx, runtime.client, name, req.Path)
			if err != nil {
				return actionResponse{}, err
			}
			if !req.Stop {
				selected := filterServiceContainers(all, services)
				moved := a.movedContainers(selected)
				services = containerServices(removableContainers(selected, false))
				if len(services) == 0 {
					return actionResponse{OK: true, Project: name, Moved: moved}, nil
				}
			}
		}
		a.watches.stop(name, services)
	}
	unlock, err := a.lockProjectMutation(ctx, name, serviceKeys(name, services...)...)
	if err != nil {
		return actionResponse{}, err
	}
	defer unlock()
	allContainers, err := a.listOwnedProjectContainers(ctx, runtime.client, name, req.Path)
	if err != nil {
		return actionResponse{}, err
	}
	containers := filterServiceContainers(allContainers, services)
	moved := a.movedContainers(containers)
	for _, ctr := range removableContainers(containers, req.Stop) {
		if req.Stop {
			if _, err := runtime.client.ContainerStop(ctx, ctr.ID, mobyclient.ContainerStopOptions{}); err != nil && !errdefs.IsNotFound(err) {
				return actionResponse{}, err
			}
		}
		if _, err := runtime.client.ContainerRemove(ctx, ctr.ID, mobyclient.ContainerRemoveOptions{Force: req.Force}); err != nil && !errdefs.IsNotFound(err) {
			return actionResponse{}, err
		}
	}
	a.invalidateRouteCache()
	return actionResponse{OK: true, Project: name, Moved: moved}, nil
}

func removableContainers(containers []containertypes.Summary, stop bool) []containertypes.Summary {
	return slices.DeleteFunc(containers, func(ctr containertypes.Summary) bool {
		return strings.EqualFold(ctr.Labels[composeapi.OneoffLabel], "true") ||
			!stop && (ctr.State == containertypes.StateRunning || ctr.State == containertypes.StateRestarting || ctr.State == containertypes.StatePaused)
	})
}

func (a *serverApp) listOwnedProjectContainers(ctx context.Context, client mobyclient.APIClient, name, requestPath string) ([]containertypes.Summary, error) {
	containers, err := a.listResourceContainers(ctx, client, name, requestPath, true, nil)
	if err != nil {
		return nil, err
	}
	if err := a.checkPathOwnership(name, requestPath, containers); err != nil {
		return nil, err
	}
	return containers, nil
}

func filterServiceContainers(containers []containertypes.Summary, services []string) []containertypes.Summary {
	if len(services) == 0 {
		return containers
	}
	filtered := make([]containertypes.Summary, 0, len(containers))
	for _, ctr := range containers {
		if slices.Contains(services, ctr.Labels[composeapi.ServiceLabel]) {
			filtered = append(filtered, ctr)
		}
	}
	return filtered
}
