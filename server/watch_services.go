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
	"maps"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"

	composeapi "github.com/docker/compose/v5/pkg/api"
)

// watchTargetFor decides what a watch covers: the whole project when no
// services are requested, or the requested services and their namespace parents.
func (a *serverApp) watchTargetFor(project *types.Project, requested []string) watchTarget {
	target := watchTarget{project: project.Name}
	if len(requested) == 0 {
		target.covered = append(project.ServiceNames(), project.DisabledServiceNames()...)
		return target
	}
	target.services = requested
	target.covered = withNamespaceParents(project, requested)
	return target
}

// watchServices brings services up, then watches only those. Other services of
// the project can be watched or modified at the same time. Unlike an attached up,
// ending the watch never stops the containers.
func (a *serverApp) watchServices(
	ctx context.Context,
	backend composeapi.Compose,
	project *types.Project,
	services []string,
	build bool,
	consumer composeapi.LogConsumer,
) error {
	if err := a.upWatchedServices(ctx, backend, project, services, build); err != nil {
		return err
	}
	watched, err := onlyWatchedServices(project, services)
	if err != nil {
		return err
	}
	buildOptions := a.newBuildOptionsForServices(watched, services)
	return backend.Watch(ctx, watched, composeapi.WatchOptions{Build: &buildOptions, LogTo: consumer, Services: services})
}

func (a *serverApp) upWatchedServices(ctx context.Context, backend composeapi.Compose, project *types.Project, services []string, build bool) error {
	// Namespace parents are primary services for locking, since the watch
	// may recreate them along with the requested services.
	primary := withNamespaceParents(project, services)
	reqs, err := a.serviceDependencyLockRequests(ctx, project, primary, true)
	if err != nil {
		return err
	}
	unlock, err := a.lockProjectForCreate(ctx, project, reqs, serviceKeys(project.Name, primary...)...)
	if err != nil {
		return err
	}
	defer unlock()
	err = a.upServices(ctx, backend, project, services, build, false)
	if err == nil {
		a.invalidateRouteCache()
	}
	return err
}

// upServices brings single services up. Their dependencies are created and started
// when needed but never replaced or scaled down, and nothing else in the project
// is touched. When additive is true (e.g. gateway autostart), creation is further
// constrained so no existing resource may be removed or recreated.
// Callers must hold the primary service and dependency locks.
func (a *serverApp) upServices(ctx context.Context, backend composeapi.Compose, project *types.Project, services []string, build, additive bool) error {
	selected, err := project.WithSelectedServices(services)
	if err != nil {
		return err
	}
	recreate := composeapi.RecreateDiverged
	if additive {
		recreate = composeapi.RecreateNever
	}
	options := composeapi.UpOptions{
		Create: composeapi.CreateOptions{
			Services:      services,
			IgnoreOrphans: true,
			Recreate:      recreate,
			// Dependencies may be in use by another request or watch.
			RecreateDependencies: composeapi.RecreateNever,
			Additive:             additive,
			Inherit:              true,
		},
		Start: composeapi.StartOptions{Project: selected, Services: services},
	}
	if build {
		prepareProjectForBuild(selected)
		buildOptions := a.newBuildOptionsForServices(selected, services)
		options.Create.Build = &buildOptions
	}
	return backend.Up(ctx, selected, options)
}

// onlyWatchedServices leaves dependencies out of the project, as Compose would
// watch and update them too. Services sharing a namespace or volumes with another
// container still need that one to be recreated.
func onlyWatchedServices(project *types.Project, services []string) (*types.Project, error) {
	watched, err := project.WithSelectedServices(services)
	if err != nil {
		return nil, err
	}
	keep := withNamespaceParents(project, services)
	for name, service := range watched.Services {
		service.DependsOn = maps.Clone(service.DependsOn)
		maps.DeleteFunc(service.DependsOn, func(dependency string, _ types.ServiceDependency) bool {
			return !slices.Contains(keep, dependency)
		})
		watched.Services[name] = service
	}
	return watched.WithSelectedServices(keep, types.IgnoreDependencies)
}

// withNamespaceParents adds the services whose containers are referenced by the
// given ones, directly or through each other.
func withNamespaceParents(project *types.Project, services []string) []string {
	all := slices.Clone(services)
	for i := 0; i < len(all); i++ {
		service := project.Services[all[i]]
		for _, mode := range []string{service.NetworkMode, service.Ipc, service.Pid} {
			if parent, ok := strings.CutPrefix(mode, types.ServicePrefix); ok && !slices.Contains(all, parent) {
				all = append(all, parent)
			}
		}
		for _, source := range service.VolumesFrom {
			parent, _, _ := strings.Cut(source, ":")
			if !strings.HasPrefix(source, types.ContainerPrefix) && !slices.Contains(all, parent) {
				all = append(all, parent)
			}
		}
	}
	return all
}
