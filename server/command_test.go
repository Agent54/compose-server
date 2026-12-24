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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/docker/docker/client"
	"gotest.tools/v3/assert"

	composeapi "github.com/docker/compose/v5/pkg/api"
)

func TestServeTargetForArgsUsesPortWhenSet(t *testing.T) {
	target, err := serveTargetForConfig(serveConfig{rootDir: "/ignored"}, 8080)
	assert.NilError(t, err)
	assert.Equal(t, target.network, "tcp")
	assert.Equal(t, target.address, "127.0.0.1:8080")
}

func TestServeSocketIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket permissions")
	}
	t.Chdir(t.TempDir())
	target := serveTarget{network: "unix", address: "serve.sock"}
	_, cleanup, err := openServeListener(target)
	assert.NilError(t, err)
	defer cleanup()
	info, err := os.Stat(target.address)
	assert.NilError(t, err)
	assert.Equal(t, info.Mode().Perm(), os.FileMode(0o600))
}

func TestServeTargetUsesExplicitSocketOutsideStacks(t *testing.T) {
	target, err := serveTargetForConfig(serveConfig{rootDir: "/stacks", socketPath: "/control/compose.sock"}, 0)
	assert.NilError(t, err)
	assert.Equal(t, target.network, "unix")
	assert.Equal(t, target.address, "/control/compose.sock")
}

func TestSocketPathForDirUsesDockerDefaultResolution(t *testing.T) {
	prev, hadPrev := os.LookupEnv(client.EnvOverrideHost)
	t.Cleanup(func() {
		if hadPrev {
			_ = os.Setenv(client.EnvOverrideHost, prev)
		} else {
			_ = os.Unsetenv(client.EnvOverrideHost)
		}
	})
	_ = os.Unsetenv(client.EnvOverrideHost)

	path, err := socketPathForDir("")
	assert.NilError(t, err)
	assert.Equal(t, path, "/var/run/compose.sock")
}

func TestSocketPathForDirUsesProvidedDirectoryVerbatim(t *testing.T) {
	path, err := socketPathForDir("./tmp")
	assert.NilError(t, err)
	assert.Equal(t, path, "tmp/compose.sock")
}

func TestMergeStacksKeepsExistingAndAddsUncreated(t *testing.T) {
	merged := mergeStacks(
		[]composeapi.Stack{{Name: "running", Status: "running(1)", ConfigFiles: "/work/first/compose.yaml"}},
		[]composeapi.Stack{
			{Name: "running", Status: "uncreated", ConfigFiles: "/work/first/compose.yaml,/work/first/compose.override.yaml"},
			{Name: "fresh", Status: "uncreated"},
		},
	)
	assert.Equal(t, len(merged), 2)
	assert.Equal(t, merged[0].Name, "fresh")
	assert.Equal(t, merged[0].Status, "uncreated")
	assert.Equal(t, merged[1].Name, "running")
	assert.Equal(t, merged[1].Status, "running(1)")
	assert.Equal(t, merged[1].ConfigFiles, "/work/first/compose.yaml,/work/first/compose.override.yaml")
}

func TestMergeStacksKeepsLoadErrorsWithoutCombiningConfigFiles(t *testing.T) {
	merged := mergeStacks(
		[]composeapi.Stack{{Name: "running", Status: "running(1)", ConfigFiles: "/work/running/compose.yaml"}},
		[]composeapi.Stack{
			{Name: "running", Status: "uncreated", ConfigFiles: "/work/running/compose.yaml,/work/running/compose.override.yaml"},
			{Name: "broken", Status: "error", ConfigFiles: "/work/broken/compose.yaml", Reason: "invalid"},
			{Name: "running", Status: "error", ConfigFiles: "/work/other/compose.yaml", Reason: "second"},
		},
	)
	assert.Equal(t, len(merged), 2)
	assert.DeepEqual(t, merged[0], composeapi.Stack{Name: "broken", Status: "error", ConfigFiles: "/work/broken/compose.yaml", Reason: "invalid"})
	assert.Equal(t, merged[1].Status, "running(1)")
	assert.Equal(t, merged[1].ConfigFiles, "/work/running/compose.yaml,/work/running/compose.override.yaml")
	assert.Equal(t, merged[1].Reason, "second")

	// A valid uncreated stack never absorbs config files from a broken duplicate checkout.
	uncreated := mergeStacks(
		nil,
		[]composeapi.Stack{
			{Name: "shop", Status: "uncreated", ConfigFiles: "/work/valid/compose.yaml"},
			{Name: "shop", Status: "error", ConfigFiles: "/work/broken/compose.yaml", Reason: "syntax error"},
		},
	)
	assert.Equal(t, len(uncreated), 1)
	assert.Equal(t, uncreated[0].ConfigFiles, "/work/valid/compose.yaml")
	assert.Equal(t, uncreated[0].Reason, "syntax error")
}

func TestWrapCORSAllowsConfiguredOrigin(t *testing.T) {
	handler := wrapCORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), []string{"http://localhost:3000"})

	req := httptest.NewRequest(http.MethodGet, "/ls", http.NoBody)
	req.Header.Set("Origin", "http://localhost:3000")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	assert.Equal(t, resp.Code, http.StatusOK)
	assert.Equal(t, resp.Header().Get("Access-Control-Allow-Origin"), "http://localhost:3000")
	assert.Assert(t, resp.Header().Get("Access-Control-Allow-Methods") != "")
}

func TestWrapCORSRejectsDisallowedPreflight(t *testing.T) {
	handler := wrapCORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler should not be reached for rejected preflight")
	}), []string{"http://localhost:3000"})

	req := httptest.NewRequest(http.MethodOptions, "/up", http.NoBody)
	req.Header.Set("Origin", "http://evil.example")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)

	assert.Equal(t, resp.Code, http.StatusForbidden)
}

func TestFormatAllowedOriginsDisabled(t *testing.T) {
	assert.Equal(t, formatAllowedOrigins(nil), "(disabled)")
}

func TestResolveProjectLoadRefAllowsAbsoluteComposeFile(t *testing.T) {
	root := t.TempDir()
	configFile := filepath.Join(root, "demo", "compose.yaml")
	assert.NilError(t, os.MkdirAll(filepath.Dir(configFile), 0o755))
	assert.NilError(t, os.WriteFile(configFile, []byte("services: {}\n"), 0o644))

	app := newServerApp(serveConfig{rootDir: root}, nil, nil)
	ref, err := app.resolveProjectLoadRef(configFile)
	assert.NilError(t, err)
	assert.Equal(t, ref.workingDir, filepath.Dir(configFile))
	assert.DeepEqual(t, ref.configPaths, []string{configFile})
}

func TestResolveProjectLoadRefAllowsAbsoluteComposeFileList(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "one", "compose.yaml")
	second := filepath.Join(root, "two", "compose.yaml")
	assert.NilError(t, os.MkdirAll(filepath.Dir(first), 0o755))
	assert.NilError(t, os.MkdirAll(filepath.Dir(second), 0o755))
	assert.NilError(t, os.WriteFile(first, []byte("services: {}\n"), 0o644))
	assert.NilError(t, os.WriteFile(second, []byte("services: {}\n"), 0o644))

	app := newServerApp(serveConfig{rootDir: root}, nil, nil)
	ref, err := app.resolveProjectLoadRef(first + "," + second)
	assert.NilError(t, err)
	assert.Equal(t, ref.workingDir, filepath.Dir(first))
	assert.DeepEqual(t, ref.configPaths, []string{first, second})
}

func TestResolveProjectLoadRefRejectsRelativeEscape(t *testing.T) {
	root := t.TempDir()
	app := newServerApp(serveConfig{rootDir: root}, nil, nil)

	_, err := app.resolveProjectLoadRef("../outside")
	assert.ErrorContains(t, err, "path escapes serve root")
}

func TestNewCommandHasNoPrefixPathFlag(t *testing.T) {
	assert.Assert(t, NewCommand(nil, nil).Flags().Lookup("prefix-path") == nil)
}
