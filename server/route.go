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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	containertypes "github.com/moby/moby/api/types/container"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/server/errdefs"
)

// routeCatalogLifetime bounds how often application routing rebuilds its
// indexed snapshot of Compose projects and Docker containers. Mutations
// invalidate the snapshot immediately; this short TTL catches external Docker
// changes without listing containers on every HTTP request.
const (
	routeCatalogLifetime = 250 * time.Millisecond
	routeRefreshTimeout  = 5 * time.Second
)

type routeRefresh struct {
	done     chan struct{}
	snapshot *routeSnapshot
	err      error
}

type routeSnapshot struct {
	byName map[string][]routeEntry
}

type routeCatalog struct {
	mu       sync.Mutex
	expires  time.Time
	snapshot *routeSnapshot
	flight   *routeRefresh
}

// routeResponse tells the in-process application gateway which container and
// target port serve a service. Container is empty while uncreated.
type routeResponse struct {
	Project     string
	Service     string
	Number      int
	Container   string
	Address     string
	State       string
	Target      int
	Protocol    string
	ConfigFiles string
}

type routeEntry struct {
	project   string
	service   string
	number    int
	config    *types.Project
	container *containertypes.Summary
	address   string
	conflict  error
}

func (e routeEntry) names() (short, qualified string) {
	suffix := ""
	if e.number > 1 {
		suffix = "_" + strconv.Itoa(e.number)
	}
	return e.service + suffix, e.service + "_" + e.project + suffix
}

type routePort struct {
	name      string
	target    int
	published int
	protocol  string
}

// resolveRoute finds the one service instance addressed by name, which is
// either "<service>" or "<service>_<project>", followed by "_<n>" for replicas
// after the first. port selects a published port number or a port name; the
// first port in Compose file order is used when it is empty.
func (a *serverApp) resolveRoute(ctx context.Context, name, port string) (routeResponse, error) {
	if name == "" {
		return routeResponse{}, errdefs.InvalidParameter(fmt.Errorf("name is required"))
	}
	snapshot, err := a.routeSnapshot(ctx)
	if err != nil {
		return routeResponse{}, err
	}
	matches := snapshot.byName[strings.ToLower(name)]
	switch len(matches) {
	case 0:
		return routeResponse{}, errdefs.NotFound(fmt.Errorf("service %q not found", name))
	case 1:
	default:
		candidates := make([]string, 0, len(matches))
		for _, entry := range matches {
			_, qualified := entry.names()
			candidates = append(candidates, qualified)
		}
		slices.Sort(candidates)
		return routeResponse{}, errdefs.Conflict(fmt.Errorf("service %q is ambiguous; use one of: %s", name, strings.Join(candidates, ", ")))
	}
	entry := matches[0]
	if entry.conflict != nil {
		return routeResponse{}, entry.conflict
	}
	target, protocol, err := selectRoutePort(entry, port)
	if err != nil {
		return routeResponse{}, err
	}
	response := routeResponse{
		Project:  entry.project,
		Service:  entry.service,
		Number:   entry.number,
		State:    "uncreated",
		Target:   target,
		Protocol: protocol,
	}
	if entry.config != nil {
		response.ConfigFiles = strings.Join(entry.config.ComposeFiles, ",")
	}
	if entry.container != nil {
		response.Container = entry.container.ID
		response.Address = entry.address
		response.State = string(entry.container.State)
	}
	return response, nil
}

func containerAddress(ctr *containertypes.Summary, all []containertypes.Summary) string {
	return containerAddressDepth(ctr, all, 0)
}

func containerAddressDepth(ctr *containertypes.Summary, all []containertypes.Summary, depth int) string {
	if ctr == nil || depth > 4 {
		return ""
	}
	if ctr.NetworkSettings != nil && len(ctr.NetworkSettings.Networks) > 0 {
		names := make([]string, 0, len(ctr.NetworkSettings.Networks))
		for name := range ctr.NetworkSettings.Networks {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			endpoint := ctr.NetworkSettings.Networks[name]
			if endpoint != nil && endpoint.IPAddress.IsValid() {
				return endpoint.IPAddress.String()
			}
		}
		for _, name := range names {
			endpoint := ctr.NetworkSettings.Networks[name]
			if endpoint != nil && endpoint.GlobalIPv6Address.IsValid() {
				return endpoint.GlobalIPv6Address.String()
			}
		}
	}
	if ctr.HostConfig.NetworkMode == "host" {
		return "127.0.0.1"
	}
	if targetID, ok := strings.CutPrefix(ctr.HostConfig.NetworkMode, "container:"); ok && targetID != "" {
		for i := range all {
			if all[i].ID == targetID || strings.HasPrefix(all[i].ID, targetID) {
				return containerAddressDepth(&all[i], all, depth+1)
			}
		}
	}
	return ""
}

func (a *serverApp) invalidateRouteCache() {
	a.routes.mu.Lock()
	a.routes.expires = time.Time{}
	a.routes.flight = nil
	a.routes.mu.Unlock()
}

func (a *serverApp) routeSnapshot(ctx context.Context) (*routeSnapshot, error) {
	a.routes.mu.Lock()
	if a.routes.snapshot != nil && time.Now().Before(a.routes.expires) {
		snapshot := a.routes.snapshot
		a.routes.mu.Unlock()
		return snapshot, nil
	}
	if flight := a.routes.flight; flight != nil {
		a.routes.mu.Unlock()
		select {
		case <-flight.done:
			return flight.snapshot, flight.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	flight := &routeRefresh{done: make(chan struct{})}
	a.routes.flight = flight
	a.routes.mu.Unlock()

	refreshCtx, cancel := context.WithTimeout(context.Background(), routeRefreshTimeout)
	defer cancel()
	snapshot, err := a.buildRouteSnapshot(refreshCtx)
	flight.snapshot = snapshot
	flight.err = err

	a.routes.mu.Lock()
	if a.routes.flight == flight {
		if err == nil {
			a.routes.snapshot = snapshot
			a.routes.expires = time.Now().Add(routeCatalogLifetime)
		}
		a.routes.flight = nil
	}
	close(flight.done)
	a.routes.mu.Unlock()
	return snapshot, err
}

// buildRouteSnapshot builds an immutable, indexed snapshot of every routable
// service instance: containers Docker knows, plus uncreated services of
// discovered projects.
func (a *serverApp) buildRouteSnapshot(ctx context.Context) (*routeSnapshot, error) {
	backend, err := a.backend()
	if err != nil {
		return nil, err
	}
	projects, _, err := a.discoverProjects(ctx, backend, nil)
	if err != nil {
		return nil, err
	}
	runtime, err := a.dockerRuntime()
	if err != nil {
		return nil, err
	}
	containers, err := listProjectContainers(ctx, runtime.client, "", true, nil)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	projectsByName := map[string][]*types.Project{}
	for _, project := range projects {
		projectsByName[project.Name] = append(projectsByName[project.Name], project)
	}

	byName := map[string][]routeEntry{}
	hasReplicaOne := map[string]bool{}
	addEntry := func(entry routeEntry) {
		short, qualified := entry.names()
		shortKey := strings.ToLower(short)
		qualKey := strings.ToLower(qualified)
		byName[shortKey] = append(byName[shortKey], entry)
		if qualKey != shortKey {
			byName[qualKey] = append(byName[qualKey], entry)
		}
		if entry.number == 1 {
			hasReplicaOne[entry.project+"\x00"+entry.service] = true
		}
	}

	for i := range containers {
		ctr := &containers[i]
		service := ctr.Labels[composeapi.ServiceLabel]
		if service == "" || strings.EqualFold(ctr.Labels[composeapi.OneoffLabel], "true") || ctr.Labels[composeapi.HookLabel] != "" {
			continue
		}
		number, err := strconv.Atoi(ctr.Labels[composeapi.ContainerNumberLabel])
		if err != nil || number < 1 {
			number = 1
		}
		project := ctr.Labels[composeapi.ProjectLabel]
		addEntry(routeEntry{
			project:   project,
			service:   service,
			number:    number,
			container: ctr,
			address:   containerAddress(ctr, containers),
			config:    a.matchContainerProjectConfig(ctr, projectsByName[project]),
		})
	}

	for _, project := range projects {
		var duplicateErr error
		if len(projectsByName[project.Name]) > 1 {
			duplicateErr = errdefs.Conflict(fmt.Errorf("project %q is declared by multiple directories; give each copy its own name before routing", project.Name))
		}
		for _, service := range project.ServiceNames() {
			if hasReplicaOne[project.Name+"\x00"+service] {
				continue
			}
			addEntry(routeEntry{project: project.Name, service: service, number: 1, config: project, conflict: duplicateErr})
		}
	}
	return &routeSnapshot{byName: byName}, nil
}

// matchContainerProjectConfig finds the discovered project that describes ctr's
// ports: the owning directory first, falling back by name only when a single
// directory declares that project name without a conflicting checkout ID.
func (a *serverApp) matchContainerProjectConfig(ctr *containertypes.Summary, candidates []*types.Project) *types.Project {
	for _, candidate := range candidates {
		if a.sameProjectDir(ctr.Labels, candidate) {
			return candidate
		}
	}
	if len(candidates) != 1 || len(a.missingComposeFiles(ctr.Labels)) == 0 {
		return nil
	}
	owner := ctr.Labels[projectIDLabel]
	if owner == "" || a.identityForDir(projectDir(candidates[0])).id == owner {
		return candidates[0]
	}
	return nil
}

func selectRoutePort(entry routeEntry, selector string) (target int, protocol string, err error) {
	var ports []routePort
	if entry.config != nil {
		if service, ok := entry.config.Services[entry.service]; ok {
			ports = configuredRoutePorts(service)
		}
	}
	bindings := containerRouteBindings(entry.container)
	var selected []routePort
	switch number, parseErr := strconv.Atoi(selector); {
	case selector == "":
		if len(ports) > 0 {
			selected = ports[:1]
		} else if entry.config == nil {
			// Without Compose files there is no port order to pick a default from.
			selected = distinctTargets(bindings)
		}
	case parseErr == nil:
		// A number always means a published host port, so 0 selects nothing: it
		// is how ports without a host binding are recorded.
		if number < 1 {
			break
		}
		selected = slices.DeleteFunc(slices.Clone(bindings), func(port routePort) bool { return port.published != number })
		if len(selected) == 0 && len(bindings) == 0 {
			selected = slices.DeleteFunc(slices.Clone(ports), func(port routePort) bool { return port.published != number })
		}
		selected = distinctTargets(selected)
	default:
		selected = slices.DeleteFunc(slices.Clone(ports), func(port routePort) bool { return !strings.EqualFold(port.name, selector) })
	}
	switch len(selected) {
	case 0:
		return 0, "", errdefs.NotFound(fmt.Errorf("service %q has no port %q to route to", entry.service, selector))
	case 1:
	default:
		return 0, "", errdefs.Conflict(fmt.Errorf("port %q of service %q is ambiguous", selector, entry.service))
	}
	port := selected[0]
	protocol = port.protocol
	if protocol == "" {
		if idx := slices.IndexFunc(ports, func(candidate routePort) bool {
			return candidate.target == port.target && (port.published == 0 || candidate.published == port.published)
		}); idx >= 0 {
			protocol = ports[idx].protocol
		} else if idx := slices.IndexFunc(ports, func(candidate routePort) bool { return candidate.target == port.target }); idx >= 0 {
			protocol = ports[idx].protocol
		}
	}
	if protocol == "" {
		protocol = "http"
	}
	return port.target, protocol, nil
}

// configuredRoutePorts lists a service's TCP ports in Compose file order,
// followed by exposed ports that have no host binding.
func configuredRoutePorts(service types.ServiceConfig) []routePort {
	var ports []routePort
	for _, port := range service.Ports {
		if port.Protocol != "" && port.Protocol != "tcp" {
			continue
		}
		published, _ := strconv.Atoi(port.Published)
		ports = append(ports, routePort{
			name:      port.Name,
			target:    int(port.Target),
			published: published,
			protocol:  strings.ToLower(strings.TrimSpace(port.AppProtocol)),
		})
	}
	for _, exposed := range service.Expose {
		value, protocol, _ := strings.Cut(exposed, "/")
		target, err := strconv.Atoi(value)
		if err != nil || protocol != "" && protocol != "tcp" {
			continue
		}
		if !slices.ContainsFunc(ports, func(port routePort) bool { return port.target == target }) {
			ports = append(ports, routePort{target: target})
		}
	}
	return ports
}

func containerRouteBindings(ctr *containertypes.Summary) []routePort {
	if ctr == nil {
		return nil
	}
	var bindings []routePort
	for _, port := range ctr.Ports {
		if port.Type != "tcp" {
			continue
		}
		binding := routePort{target: int(port.PrivatePort), published: int(port.PublicPort)}
		if !slices.Contains(bindings, binding) {
			bindings = append(bindings, binding)
		}
	}
	return bindings
}

func distinctTargets(ports []routePort) []routePort {
	var distinct []routePort
	for _, port := range ports {
		if !slices.ContainsFunc(distinct, func(known routePort) bool { return known.target == port.target }) {
			distinct = append(distinct, port)
		}
	}
	return distinct
}
