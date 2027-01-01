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
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"

	containertypes "github.com/moby/moby/api/types/container"
	mobyclient "github.com/moby/moby/client"
	"go.uber.org/mock/gomock"
	"gotest.tools/v3/assert"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/pkg/mocks"
)

const routeShopModel = `name: shop
services:
  web:
    image: test-image
    ports:
      - "80"
      - name: admin
        target: 9000
        app_protocol: https
  db:
    image: test-image
    expose: ["5432"]
`

func routeContainer(project, service, number, dir string, state containertypes.ContainerState, ports ...containertypes.PortSummary) containertypes.Summary {
	ctr := serviceSummary(dir, service, number)
	ctr.ID = project + "-" + service + "-" + number
	ctr.State = state
	ctr.Labels[composeapi.ProjectLabel] = project
	ctr.Ports = ports
	return ctr
}

func tcpPort(private, public uint16) containertypes.PortSummary {
	return containertypes.PortSummary{PrivatePort: private, PublicPort: public, Type: "tcp"}
}

func TestRouteResolvesServiceNamesToContainersAndPorts(t *testing.T) {
	f := newMovedFixture(t)
	shop, blog := filepath.Join(f.root, "shop"), filepath.Join(f.root, "blog")
	writeComposeFile(t, shop, routeShopModel)
	writeComposeFile(t, blog, "services:\n  web:\n    image: test-image\n    ports: [\"8080:80\"]\n")
	f.containers = []containertypes.Summary{
		routeContainer("shop", "web", "1", shop, containertypes.StateRunning, tcpPort(80, 49153), tcpPort(9000, 49154), containertypes.PortSummary{PrivatePort: 53, PublicPort: 5353, Type: "udp"}),
		routeContainer("shop", "web", "2", shop, containertypes.StateRunning, tcpPort(80, 49155), tcpPort(9000, 49156)),
		// Exposed without a host binding: still routable.
		routeContainer("shop", "db", "1", shop, containertypes.StateRunning, tcpPort(5432, 0)),
		// Compose files are gone; only Docker knows these.
		routeContainer("gone", "app", "1", filepath.Join(f.root, "gone"), containertypes.StateRunning, tcpPort(3000, 0)),
		routeContainer("gone", "multi", "1", filepath.Join(f.root, "gone"), containertypes.StateExited, tcpPort(3000, 0), tcpPort(4000, 4001)),
	}
	shopFiles, blogFiles := filepath.Join(shop, "compose.yaml"), filepath.Join(blog, "compose.yaml")
	web := routeResponse{
		Project: "shop", Service: "web", Number: 1, Container: "shop-web-1", State: "running",
		Target: 80, Protocol: "http", ConfigFiles: shopFiles,
	}
	admin := web
	admin.Target, admin.Protocol = 9000, "https"
	replica := web
	replica.Number, replica.Container = 2, "shop-web-2"
	uncreated := routeResponse{
		Project: "blog", Service: "web", Number: 1, State: "uncreated",
		Target: 80, Protocol: "http", ConfigFiles: blogFiles,
	}

	for _, tc := range []struct {
		name, port string
		want       routeResponse
	}{
		{"web_shop", "", web},
		{"WEB_SHOP", "admin", admin},
		{"web_shop", "49154", admin},
		{"web_shop_2", "", replica},
		{"db", "", routeResponse{Project: "shop", Service: "db", Number: 1, Container: "shop-db-1", State: "running", Target: 5432, Protocol: "http", ConfigFiles: shopFiles}},
		// Not created yet: the configured host port is all that is known.
		{"web_blog", "", uncreated},
		{"web_blog", "8080", uncreated},
		{"app", "", routeResponse{Project: "gone", Service: "app", Number: 1, Container: "gone-app-1", State: "running", Target: 3000, Protocol: "http"}},
		{"multi_gone", "4001", routeResponse{Project: "gone", Service: "multi", Number: 1, Container: "gone-multi-1", State: "exited", Target: 4000, Protocol: "http"}},
	} {
		route, err := f.app.resolveRoute(t.Context(), tc.name, tc.port)
		assert.NilError(t, err, "%s %s", tc.name, tc.port)
		assert.DeepEqual(t, route, tc.want)
	}

	for _, tc := range []struct {
		name, port string
		status     int
		message    string
	}{
		{"", "", http.StatusBadRequest, "name is required"},
		{"web", "", http.StatusConflict, "use one of: web_blog, web_shop"},
		{"nope", "", http.StatusNotFound, `service "nope" not found`},
		{"web_shop", "metrics", http.StatusNotFound, `no port "metrics"`},
		{"web_shop", "8080", http.StatusNotFound, `no port "8080"`},
		// 0 must not select the ports that have no host binding.
		{"db", "0", http.StatusNotFound, `no port "0"`},
		// Without Compose files there is no first port to fall back to.
		{"multi", "", http.StatusConflict, "ambiguous"},
	} {
		_, err := f.app.resolveRoute(t.Context(), tc.name, tc.port)
		assert.Equal(t, statusCodeForError(err), tc.status, "%s %s: %v", tc.name, tc.port, err)
		assert.ErrorContains(t, err, tc.message)
	}
}

func TestRouteSnapshotReusesIndexedLookupAndRefreshesOnInvalidation(t *testing.T) {
	f := newMovedFixture(t)
	shop := filepath.Join(f.root, "shop")
	writeComposeFile(t, shop, "name: shop\nservices:\n  web:\n    image: test-image\n    ports: [\"3000\"]\n")
	f.containers = []containertypes.Summary{
		routeContainer("shop", "web", "1", shop, containertypes.StateRunning, tcpPort(3000, 0)),
	}

	ctrl := gomock.NewController(t)
	countingClient := mocks.NewMockAPIClient(ctrl)
	var listCalls atomic.Int32
	countingClient.EXPECT().ContainerList(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, options mobyclient.ContainerListOptions) (mobyclient.ContainerListResult, error) {
		listCalls.Add(1)
		return mobyclient.ContainerListResult{Items: filterContainersByLabels(f.containers, options.Filters)}, nil
	}).AnyTimes()
	f.app.stats = func() (statsRuntime, error) { return statsRuntime{client: countingClient}, nil }

	f.app.invalidateRouteCache()
	for range 5 {
		route, err := f.app.resolveRoute(t.Context(), "web_shop", "")
		assert.NilError(t, err)
		assert.Equal(t, route.Target, 3000)
	}
	assert.Equal(t, listCalls.Load(), int32(1))

	f.app.invalidateRouteCache()
	_, err := f.app.resolveRoute(t.Context(), "web_shop", "")
	assert.NilError(t, err)
	assert.Equal(t, listCalls.Load(), int32(2))
}

func TestDiscoverProjectsAbortsOnCanceledContext(t *testing.T) {
	f := newMovedFixture(t)
	writeComposeFile(t, filepath.Join(f.root, "a"), "name: a\nservices:\n  web:\n    image: test-image\n")
	writeComposeFile(t, filepath.Join(f.root, "b"), "name: b\nservices:\n  web:\n    image: test-image\n")

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := f.app.discoverProjects(canceled, f.backend, nil)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestRouteCacheInvalidationPreventsStaleInFlightRefreshPublication(t *testing.T) {
	f := newMovedFixture(t)
	shop := filepath.Join(f.root, "shop")
	writeComposeFile(t, shop, "name: shop\nservices:\n  web:\n    image: test-image\n    ports: [\"3000\"]\n")

	ctrl := gomock.NewController(t)
	client := mocks.NewMockAPIClient(ctrl)
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var calls atomic.Int32
	client.EXPECT().ContainerList(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ mobyclient.ContainerListOptions) (mobyclient.ContainerListResult, error) {
			if calls.Add(1) == 1 {
				close(firstEntered)
				<-releaseFirst
				return mobyclient.ContainerListResult{Items: []containertypes.Summary{
					routeContainer("shop", "web", "1", shop, containertypes.StateExited, tcpPort(3000, 0)),
				}}, nil
			}
			return mobyclient.ContainerListResult{Items: []containertypes.Summary{
				routeContainer("shop", "web", "1", shop, containertypes.StateRunning, tcpPort(3000, 0)),
			}}, nil
		},
	).Times(2)
	f.app.stats = func() (statsRuntime, error) { return statsRuntime{client: client}, nil }

	firstDone := make(chan routeResponse, 1)
	go func() {
		route, err := f.app.resolveRoute(t.Context(), "web_shop", "")
		assert.NilError(t, err)
		firstDone <- route
	}()
	<-firstEntered

	// Invalidate while the first refresh is mid-flight, then let the stale refresh finish.
	f.app.invalidateRouteCache()
	close(releaseFirst)
	assert.Equal(t, (<-firstDone).State, "exited")

	// The stale refresh must not have been cached; the next lookup refreshes and sees "running".
	fresh, err := f.app.resolveRoute(t.Context(), "web_shop", "")
	assert.NilError(t, err)
	assert.Equal(t, fresh.State, "running")
}
