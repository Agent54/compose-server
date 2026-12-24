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
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	containertypes "github.com/moby/moby/api/types/container"
	networktypes "github.com/moby/moby/api/types/network"
	mobyclient "github.com/moby/moby/client"
	"go.uber.org/mock/gomock"
	"gotest.tools/v3/assert"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/server/relay"
)

func TestParseGatewayHost(t *testing.T) {
	for _, tc := range []struct {
		host     string
		wantName string
		wantPort string
		wantOK   bool
	}{
		{"web.localhost", "web", "", true},
		{"web.localhost:8080", "web", "", true},
		{"web_shop.localhost", "web_shop", "", true},
		{"web_shop.8080.localhost", "web_shop", "8080", true},
		{"web_shop.admin.localhost:5196", "web_shop", "admin", true},
		{"web_shop.admin_ui.localhost", "web_shop", "admin_ui", true},
		{"web_shop.grpc_v1.localhost", "web_shop", "grpc_v1", true},
		{"web.http_api.localhost", "web", "http_api", true},
		{"web_demo.my_port.localhost", "web_demo", "my_port", true},
		{"web.app.localhost", "web", "", true},
		{"web--p8080.app.localhost", "web", "8080", true},
		{"web--nadmin.app.localhost", "web", "admin", true},
		{"web--ngrpc_v1.app.localhost", "web", "grpc_v1", true},
		{"web--nhttp_api.app.localhost", "web", "http_api", true},
		{"api.moby.localhost", "", "", false},
		{"_bad.localhost", "", "", false},
		{"web._bad.localhost", "", "", false},
		{"example.com", "", "", false},
		{"a.b.c.localhost", "", "", false},
		{"", "", "", false},
	} {
		name, port, _, ok := parseGatewayHost(tc.host)
		assert.Equal(t, ok, tc.wantOK, "host=%q", tc.host)
		assert.Equal(t, name, tc.wantName, "host=%q", tc.host)
		assert.Equal(t, port, tc.wantPort, "host=%q", tc.host)
	}
}

func TestGatewayProxiesThroughRelayAndSanitizesHeaders(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-Compose-Gateway", "spoofed")
		w.Header().Set("X-Seen-Host", req.Host)
		w.Header().Set("X-Seen-Forwarded-Host", req.Header.Get("X-Forwarded-Host"))
		w.Header().Set("X-Seen-Forwarded-Proto", req.Header.Get("X-Forwarded-Proto"))
		w.Header().Set("X-Seen-Forwarded", req.Header.Get("Forwarded"))
		w.Header().Set("X-Seen-Forwarded-For", req.Header.Get("X-Forwarded-For"))
		_, _ = fmt.Fprintf(w, "hello %s", req.URL.Path)
	}))
	defer upstream.Close()
	addrPort, err := netip.ParseAddrPort(strings.TrimPrefix(upstream.URL, "http://"))
	assert.NilError(t, err)

	relayDir, err := os.MkdirTemp("/tmp", "gw-relay-*")
	assert.NilError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(relayDir) })
	relaySock := filepath.Join(relayDir, "r.sock")
	relayLn, err := net.Listen("unix", relaySock)
	assert.NilError(t, err)
	relaySrv := &http.Server{Handler: relay.Handler(2 * time.Second)}
	go func() { _ = relaySrv.Serve(relayLn) }()
	t.Cleanup(func() { _ = relaySrv.Close() })

	f := newMovedFixture(t)
	shop := filepath.Join(f.root, "shop")
	writeComposeFile(t, shop, fmt.Sprintf("name: shop\nservices:\n  web:\n    image: test-image\n    ports: [\"%d\"]\n", addrPort.Port()))
	ctr := routeContainer("shop", "web", "1", shop, containertypes.StateRunning, tcpPort(addrPort.Port(), 0))
	ctr.NetworkSettings = &containertypes.NetworkSettingsSummary{
		Networks: map[string]*networktypes.EndpointSettings{
			"shop_default": {IPAddress: addrPort.Addr()},
		},
	}
	f.containers = []containertypes.Summary{ctr}

	gw := newAppGateway(f.app, relaySock, false)
	t.Cleanup(gw.close)

	req := httptest.NewRequest(http.MethodGet, "http://web.localhost:8080/hello", http.NoBody)
	req.Header.Set("Forwarded", "for=evil")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "evil.example")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	assert.Equal(t, rec.Code, http.StatusOK, rec.Body.String())
	assert.Equal(t, rec.Body.String(), "hello /hello")
	assert.Equal(t, rec.Header().Get("X-Compose-Gateway"), "")
	assert.Equal(t, rec.Header().Get("X-Seen-Host"), "web.localhost:8080")
	assert.Equal(t, rec.Header().Get("X-Seen-Forwarded-Host"), "web.localhost:8080")
	assert.Equal(t, rec.Header().Get("X-Seen-Forwarded-Proto"), "http")
	assert.Equal(t, rec.Header().Get("X-Seen-Forwarded"), "")
	assert.Equal(t, rec.Header().Get("X-Seen-Forwarded-For"), "")
}

func TestGatewayReturnsStartingPageOnConnectionRefused(t *testing.T) {
	f := newMovedFixture(t)
	shop := filepath.Join(f.root, "shop")
	writeComposeFile(t, shop, "name: shop\nservices:\n  web:\n    image: test-image\n    ports: [\"3000\"]\n")
	ctr := routeContainer("shop", "web", "1", shop, containertypes.StateRunning, tcpPort(3000, 0))
	ctr.NetworkSettings = &containertypes.NetworkSettingsSummary{
		Networks: map[string]*networktypes.EndpointSettings{
			"shop_default": {IPAddress: netip.MustParseAddr("172.18.0.2")},
		},
	}
	f.containers = []containertypes.Summary{ctr}

	gw := newAppGateway(f.app, "", false)
	t.Cleanup(gw.close)
	gw.dialFn = func(context.Context, string) (net.Conn, error) {
		return nil, fmt.Errorf("booting: %w", relay.ErrConnectionRefused)
	}

	// Browser GET receives HTML starting page.
	req := httptest.NewRequest(http.MethodGet, "http://web.localhost/", http.NoBody)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	assert.Equal(t, rec.Code, http.StatusServiceUnavailable)
	assert.Equal(t, rec.Header().Get(gatewayStateHeader), "starting")
	assert.Equal(t, rec.Header().Get("Retry-After"), "2")
	assert.Assert(t, strings.Contains(rec.Header().Get("Content-Type"), "text/html"))
	assert.Assert(t, strings.Contains(rec.Body.String(), "Waiting for web to listen on port 3000"))

	// POST/API request receives JSON 503.
	apiReq := httptest.NewRequest(http.MethodPost, "http://web.localhost/api", http.NoBody)
	apiRec := httptest.NewRecorder()
	gw.ServeHTTP(apiRec, apiReq)
	assert.Equal(t, apiRec.Code, http.StatusServiceUnavailable)
	assert.Equal(t, apiRec.Header().Get("Content-Type"), "application/json")
	var payload map[string]any
	assert.NilError(t, json.Unmarshal(apiRec.Body.Bytes(), &payload))
	assert.Equal(t, payload["state"], "starting")
}

func TestGatewayAutostartsStoppedContainerOnce(t *testing.T) {
	f := newMovedFixture(t)
	shop := filepath.Join(f.root, "shop")
	writeComposeFile(t, shop, "name: shop\nservices:\n  web:\n    image: test-image\n    ports: [\"3000\"]\n")
	ctr := routeContainer("shop", "web", "1", shop, containertypes.StateExited, tcpPort(3000, 0))
	f.containers = []containertypes.Summary{ctr}

	startedCh := make(chan struct{}, 1)
	var starts atomic.Int32
	f.client.EXPECT().ContainerStart(gomock.Any(), "shop-web-1", gomock.Any()).DoAndReturn(
		func(context.Context, string, mobyclient.ContainerStartOptions) (mobyclient.ContainerStartResult, error) {
			starts.Add(1)
			select {
			case startedCh <- struct{}{}:
			default:
			}
			return mobyclient.ContainerStartResult{}, nil
		},
	).Times(1)

	gw := newAppGateway(f.app, "", false)
	t.Cleanup(gw.close)

	for range 3 {
		req := httptest.NewRequest(http.MethodGet, "http://web.localhost/", http.NoBody)
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		assert.Equal(t, rec.Code, http.StatusServiceUnavailable)
		assert.Equal(t, rec.Header().Get(gatewayStateHeader), "starting")
	}

	select {
	case <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected autostart to start container")
	}
	assert.Equal(t, starts.Load(), int32(1))
}

func TestGatewayTrustsMatchingForwardedHeadersOnUnixSocket(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-Seen-Host", req.Host)
		w.Header().Set("X-Seen-Forwarded-Host", req.Header.Get("X-Forwarded-Host"))
		w.Header().Set("X-Seen-Forwarded-Proto", req.Header.Get("X-Forwarded-Proto"))
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	addrPort, err := netip.ParseAddrPort(strings.TrimPrefix(upstream.URL, "http://"))
	assert.NilError(t, err)

	f := newMovedFixture(t)
	shop := filepath.Join(f.root, "shop")
	writeComposeFile(t, shop, fmt.Sprintf("name: shop\nservices:\n  web:\n    image: test-image\n    ports: [\"%d\"]\n", addrPort.Port()))
	ctr := routeContainer("shop", "web", "1", shop, containertypes.StateRunning, tcpPort(addrPort.Port(), 0))
	ctr.NetworkSettings = &containertypes.NetworkSettingsSummary{
		Networks: map[string]*networktypes.EndpointSettings{
			"shop_default": {IPAddress: addrPort.Addr()},
		},
	}
	f.containers = []containertypes.Summary{ctr}

	gw := newAppGateway(f.app, "", true)
	t.Cleanup(gw.close)

	req := httptest.NewRequest(http.MethodGet, "http://web.app.localhost/", http.NoBody)
	req.Header.Set("X-Forwarded-Host", "web.app.localhost:5194")
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	assert.Equal(t, rec.Code, http.StatusOK)
	assert.Equal(t, rec.Header().Get("X-Seen-Host"), "web.app.localhost:5194")
	assert.Equal(t, rec.Header().Get("X-Seen-Forwarded-Host"), "web.app.localhost:5194")
	assert.Equal(t, rec.Header().Get("X-Seen-Forwarded-Proto"), "https")

	// A mismatched X-Forwarded-Host is still rejected even when trustForwarded is true.
	spoof := httptest.NewRequest(http.MethodGet, "http://web.app.localhost/", http.NoBody)
	spoof.Header.Set("X-Forwarded-Host", "other.localhost")
	spoofRec := httptest.NewRecorder()
	gw.ServeHTTP(spoofRec, spoof)
	assert.Equal(t, spoofRec.Code, http.StatusOK)
	assert.Equal(t, spoofRec.Header().Get("X-Seen-Forwarded-Host"), "web.app.localhost")
}

func TestGatewayTargetValidation(t *testing.T) {
	target, err := gatewayTargetForConfig(serveConfig{})
	assert.NilError(t, err)
	assert.Equal(t, target.network, "")

	target, err = gatewayTargetForConfig(serveConfig{gatewayPort: 8080})
	assert.NilError(t, err)
	assert.Equal(t, target.network, "tcp")
	assert.Equal(t, target.address, "127.0.0.1:8080")

	target, err = gatewayTargetForConfig(serveConfig{gatewaySocket: "/tmp/gw.sock"})
	assert.NilError(t, err)
	assert.Equal(t, target.network, "unix")
	assert.Equal(t, target.address, "/tmp/gw.sock")

	_, err = gatewayTargetForConfig(serveConfig{gatewaySocket: "/tmp/gw.sock", gatewayPort: 8080})
	assert.ErrorContains(t, err, "cannot both be set")
}

func TestStatusCodeForMissingDockerSocketIsServiceUnavailable(t *testing.T) {
	_, err := net.Dial("unix", filepath.Join(t.TempDir(), "absent.sock"))
	assert.Assert(t, err != nil)
	assert.Equal(t, statusCodeForError(err), http.StatusServiceUnavailable)
}

func TestGatewayStopsCrashLoopAfterRapidRestarts(t *testing.T) {
	f := newMovedFixture(t)
	shop := filepath.Join(f.root, "shop")
	writeComposeFile(t, shop, "name: shop\nservices:\n  web:\n    image: test-image\n    ports: [\"3000\"]\n")
	ctr := routeContainer("shop", "web", "1", shop, containertypes.StateExited, tcpPort(3000, 0))
	f.containers = []containertypes.Summary{ctr}

	doneCh := make(chan struct{}, autostartMaxRapidStarts)
	f.client.EXPECT().ContainerStart(gomock.Any(), "shop-web-1", gomock.Any()).DoAndReturn(
		func(context.Context, string, mobyclient.ContainerStartOptions) (mobyclient.ContainerStartResult, error) {
			doneCh <- struct{}{}
			return mobyclient.ContainerStartResult{}, nil
		},
	).Times(autostartMaxRapidStarts)

	gw := newAppGateway(f.app, "", false)
	t.Cleanup(gw.close)

	for range autostartMaxRapidStarts {
		req := httptest.NewRequest(http.MethodGet, "http://web.localhost/", http.NoBody)
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		assert.Equal(t, rec.Code, http.StatusServiceUnavailable)
		assert.Equal(t, rec.Header().Get(gatewayStateHeader), "starting")
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("expected start attempt to complete")
		}
		// Wait briefly for autostart.finish to mark running=false.
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			gw.autostart.mu.Lock()
			stillRunning := gw.autostart.entries[autostartKey(routeResponse{Project: "shop", Service: "web", Number: 1})].running
			gw.autostart.mu.Unlock()
			if !stillRunning {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	// Next request must surface an error rather than restarting again.
	req := httptest.NewRequest(http.MethodGet, "http://web.localhost/", http.NoBody)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	assert.Equal(t, rec.Code, http.StatusServiceUnavailable)
	assert.Equal(t, rec.Header().Get(gatewayStateHeader), "")
	assert.Assert(t, strings.Contains(rec.Body.String(), "exited repeatedly"))
}

func TestRouteRejectsDuplicateUncreatedProjectNames(t *testing.T) {
	f := newMovedFixture(t)
	writeComposeFile(t, filepath.Join(f.root, "copy-a"), "name: dup\nservices:\n  web:\n    image: test-image\n    ports: [\"3000\"]\n")
	writeComposeFile(t, filepath.Join(f.root, "copy-b"), "name: dup\nservices:\n  web:\n    image: test-image\n    ports: [\"3000\"]\n  worker:\n    image: test-image\n    ports: [\"3001\"]\n")
	f.containers = nil

	for _, name := range []string{"web_dup", "worker_dup"} {
		_, err := f.app.resolveRoute(t.Context(), name, "")
		assert.Equal(t, statusCodeForError(err), http.StatusConflict, name)
		assert.ErrorContains(t, err, "declared by multiple directories")
	}
}

func TestRoutePreservesPortMetadataForSharedTargetAndSharedNetNS(t *testing.T) {
	f := newMovedFixture(t)
	shop := filepath.Join(f.root, "shop")
	writeComposeFile(t, shop, `name: shop
services:
  sidecar:
    image: test-image
    ports:
      - name: http
        target: 80
        published: "8080"
      - name: admin
        target: 80
        published: "8081"
        app_protocol: https
`)
	netOwner := routeContainer("shop", "main", "1", shop, containertypes.StateRunning)
	netOwner.NetworkSettings = &containertypes.NetworkSettingsSummary{
		Networks: map[string]*networktypes.EndpointSettings{
			"shop_default": {IPAddress: netip.MustParseAddr("172.18.0.9")},
		},
	}
	sidecar := routeContainer("shop", "sidecar", "1", shop, containertypes.StateRunning, tcpPort(80, 8080), tcpPort(80, 8081))
	sidecar.HostConfig.NetworkMode = "container:" + netOwner.ID
	f.containers = []containertypes.Summary{netOwner, sidecar}

	for _, selector := range []string{"admin", "8081"} {
		route, err := f.app.resolveRoute(t.Context(), "sidecar_shop", selector)
		assert.NilError(t, err, selector)
		assert.Equal(t, route.Target, 80, selector)
		assert.Equal(t, route.Protocol, "https", selector)
		assert.Equal(t, route.Address, "172.18.0.9", selector)
	}
}

func TestGatewayAutostartsUncreatedServiceWithDependenciesViaScopedUp(t *testing.T) {
	f := newMovedFixture(t)
	shop := filepath.Join(f.root, "shop")
	writeComposeFile(t, shop, `name: shop
services:
  web:
    image: test-image
    depends_on: [db]
    ports: ["3000"]
  db:
    image: test-image
`)
	f.containers = nil

	startedCh := make(chan []string, 1)
	f.backend.EXPECT().Up(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, project *types.Project, options composeapi.UpOptions) error {
			assert.DeepEqual(t, options.Create.Services, []string{"web"})
			assert.Equal(t, options.Create.Additive, true)
			assert.Equal(t, options.Create.Recreate, composeapi.RecreateNever)
			assert.Equal(t, options.Create.RecreateDependencies, composeapi.RecreateNever)
			startedCh <- project.ServiceNames()
			return nil
		},
	).Times(1)

	gw := newAppGateway(f.app, "", false)
	t.Cleanup(gw.close)

	req := httptest.NewRequest(http.MethodGet, "http://web.localhost/", http.NoBody)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	assert.Equal(t, rec.Code, http.StatusServiceUnavailable)
	assert.Equal(t, rec.Header().Get(gatewayStateHeader), "starting")

	select {
	case services := <-startedCh:
		assert.DeepEqual(t, services, []string{"db", "web"})
	case <-time.After(2 * time.Second):
		t.Fatal("expected uncreated service autostart to run scoped up with dependencies")
	}
}
