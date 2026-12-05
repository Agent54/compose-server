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
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	containertypes "github.com/moby/moby/api/types/container"
	"gotest.tools/v3/assert"

	composeapi "github.com/docker/compose/v5/pkg/api"
	composepkg "github.com/docker/compose/v5/pkg/compose"
	"github.com/docker/compose/v5/server/errdefs"
)

func TestFindComposeDirectoriesHonorsDepthAndExclusions(t *testing.T) {
	root := t.TempDir()

	assert.NilError(t, os.MkdirAll(filepath.Join(root, "a"), 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(root, "a", "compose.yaml"), []byte("services: {}\n"), 0o644))

	assert.NilError(t, os.MkdirAll(filepath.Join(root, ".git", "nested"), 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(root, ".git", "nested", "compose.yaml"), []byte("services: {}\n"), 0o644))

	assert.NilError(t, os.MkdirAll(filepath.Join(root, "deep", "b", "c", "d", "e"), 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(root, "deep", "b", "c", "d", "e", "compose.yaml"), []byte("services: {}\n"), 0o644))

	dirs, err := findComposeDirectories(discoveryOptions{
		rootDir:     root,
		maxDepth:    4,
		excludedDir: []string{".git"},
	})
	assert.NilError(t, err)
	assert.Equal(t, len(dirs), 1)
	assert.Equal(t, dirs[0], filepath.Join(root, "a"))
}

func TestDiscoveryDoesNotReadDirectoriesAtDepthLimit(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read permission-restricted directories")
	}
	root := t.TempDir()
	boundary := filepath.Join(root, "boundary")
	assert.NilError(t, os.Mkdir(boundary, 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(boundary, "compose.yaml"), []byte("services: {}"), 0o644))
	assert.NilError(t, os.Chmod(boundary, 0o111))
	t.Cleanup(func() { _ = os.Chmod(boundary, 0o755) })
	dirs, err := findComposeDirectories(discoveryOptions{rootDir: root, maxDepth: 1})
	assert.NilError(t, err)
	assert.DeepEqual(t, dirs, []string{boundary})
}

func TestDiscoverComposeProjectsUsesParsedServiceCountForStatus(t *testing.T) {
	root := t.TempDir()
	projectDir := filepath.Join(root, "demo")
	assert.NilError(t, os.MkdirAll(projectDir, 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(projectDir, "compose.yaml"), []byte(`
services:
  web:
    image: nginx:latest
  db:
    image: postgres:latest
`), 0o644))

	app, backend := discoveryApp(t, root)
	projects, failures, err := app.discoverProjects(t.Context(), backend)
	assert.NilError(t, err)
	assert.Equal(t, len(failures), 0)
	assert.Equal(t, len(projects), 1)
	stack := composepkg.StackForLoadedProject(projects[0], "uncreated")
	assert.Equal(t, stack.Name, "demo")
	assert.Equal(t, stack.Status, "uncreated(2)")
	assert.Equal(t, stack.ConfigFiles, filepath.Join(projectDir, "compose.yaml"))
}

func TestDiscoverProjectsReportsLoadFailures(t *testing.T) {
	root := t.TempDir()
	writeComposeFile(t, filepath.Join(root, "ok"), "services:\n  web:\n    image: nginx\n")
	broken := filepath.Join(root, "broken")
	writeComposeFile(t, broken, "name: broken-stack\nservices:\n  web:\n    image: nginx\n    depends_on: [missing]\n")
	writeComposeFile(t, filepath.Join(root, "secret"), "name: needs-secret\nservices:\n  web:\n    image: nginx\n    environment:\n      TOKEN: ${XE_TEST_UNSET_TOKEN:?set it}\n")
	unparsable := filepath.Join(root, "zz_Unparsable")
	writeComposeFile(t, unparsable, "services: [\n")

	app, backend := discoveryApp(t, root)
	projects, failures, err := app.discoverProjects(t.Context(), backend)
	assert.NilError(t, err)
	assert.Equal(t, len(projects), 1)
	assert.Equal(t, projects[0].Name, "ok")
	assert.Equal(t, len(failures), 3)

	stack := failures[0].stack()
	assert.Equal(t, stack.Name, "broken-stack")
	assert.Equal(t, stack.Status, "error")
	assert.Equal(t, stack.ConfigFiles, filepath.Join(broken, "compose.yaml"))
	assert.ErrorContains(t, failures[0].err, `undefined service "missing"`)
	assert.Equal(t, stack.Reason, failures[0].err.Error())
	assert.Equal(t, failures[1].name, "needs-secret")
	assert.ErrorContains(t, failures[1].err, "set it")
	assert.Equal(t, failures[2].name, "zz_unparsable")

	_, err = app.findProjectVariantsByName(t.Context(), backend, "broken-stack")
	assert.Assert(t, isProjectLoadError(err))
	assert.Assert(t, errdefs.IsInvalidParameter(err))
	assert.ErrorContains(t, err, broken)
	_, err = app.findMergedProjectByName(t.Context(), backend, "broken-stack")
	assert.Assert(t, isProjectLoadError(err))
	_, err = app.findMergedProjectByName(t.Context(), backend, "absent")
	assert.Assert(t, errdefs.IsNotFound(err))

	_, err = app.loadProjectWithBackend(t.Context(), backend, filepath.Join(broken, "compose.yaml"))
	assert.Assert(t, isProjectLoadError(err))
	assert.ErrorContains(t, err, `undefined service "missing"`)
	_, err = app.loadProjectWithBackend(t.Context(), backend, filepath.Join(root, "deleted", "compose.yaml"))
	assert.Assert(t, err != nil && !isProjectLoadError(err))
}

func TestLoadComposeProjectAcceptsProfiledBuildContextService(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "app")
	writeComposeFile(t, dir, `
name: harness
services:
  base:
    profiles: [base]
    image: shared-base
    build: .
  app:
    build:
      context: .
      additional_contexts:
        base: service:base
`)
	app, backend := discoveryApp(t, root)
	project, err := loadComposeProject(t.Context(), backend, composeapi.ProjectLoadOptions{WorkingDir: dir, Offline: true})
	assert.NilError(t, err)
	assert.DeepEqual(t, project.ServiceNames(), []string{"app"})
	assert.Equal(t, project.DisabledServices["base"].Image, "shared-base")
	assert.Assert(t, !slices.Contains(project.Profiles, "base"))

	projects, failures, err := app.discoverProjects(t.Context(), backend)
	assert.NilError(t, err)
	assert.Equal(t, len(failures), 0)
	assert.Equal(t, len(projects), 1)
}

func TestLoadComposeProjectRejectsUnknownBuildContextService(t *testing.T) {
	dir := t.TempDir()
	writeComposeFile(t, dir, `
services:
  base:
    profiles: [base]
    image: shared-base
  app:
    build:
      context: .
      additional_contexts:
        base: service:base
`)
	_, backend := discoveryApp(t, dir)
	_, err := loadComposeProject(t.Context(), backend, composeapi.ProjectLoadOptions{WorkingDir: dir, Offline: true})
	assert.ErrorContains(t, err, `non-buildable service "base"`)
}

func discoveryApp(t *testing.T, root string) (*serverApp, composeapi.Compose) {
	t.Helper()
	backend, err := composepkg.NewComposeService(nil)
	assert.NilError(t, err)
	app := newServerApp(serveConfig{rootDir: root, maxDepth: 2, excludedDir: defaultExcludedDirs}, func(...composepkg.Option) (composeapi.Compose, error) {
		return backend, nil
	}, nil)
	return app, backend
}

func writeComposeFile(t *testing.T, dir, content string) {
	t.Helper()
	assert.NilError(t, os.MkdirAll(dir, 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(content), 0o644))
}

func TestParsedProjectContainersUseProjectMetadata(t *testing.T) {
	project := &types.Project{
		Name: "demo",
		Services: types.Services{
			"web": {
				Name:          "web",
				Image:         "nginx:latest",
				ContainerName: "",
				CustomLabels: map[string]string{
					composeapi.ProjectLabel: "demo",
					composeapi.ServiceLabel: "web",
				},
			},
			"db": {
				Name:  "db",
				Image: "postgres:latest",
			},
		},
	}

	containers := parsedProjectContainers(project, []string{"web"})

	assert.Equal(t, len(containers), 1)
	assert.Equal(t, containers[0].Name, "demo-web-1")
	assert.Equal(t, containers[0].Project, "demo")
	assert.Equal(t, containers[0].Service, "web")
	assert.Equal(t, containers[0].Image, "nginx:latest")
	assert.Equal(t, containers[0].Status, "uncreated")
	assert.Equal(t, string(containers[0].State), "uncreated")
	assert.DeepEqual(t, containers[0].Labels, map[string]string{
		composeapi.ProjectLabel: "demo",
		composeapi.ServiceLabel: "web",
	})
}

func TestMergeProjectContainersAddsMissingDiscoveredServices(t *testing.T) {
	project := &types.Project{
		Name: "darc",
		Services: types.Services{
			"darc": {
				Name: "darc",
				CustomLabels: map[string]string{
					composeapi.ConfigFilesLabel: "/work/darc/compose.yaml",
				},
			},
			"vscode": {
				Name: "vscode",
				CustomLabels: map[string]string{
					composeapi.ConfigFilesLabel: "/work/darc-code/compose.yaml",
				},
			},
		},
	}
	running := composeapi.ContainerSummary{
		ID:      "running-darc",
		Name:    "darc-darc-1",
		Project: "darc",
		Service: "darc",
		State:   containertypes.StateRunning,
		Status:  "Up",
	}

	containers := mergeProjectContainers(
		[]composeapi.ContainerSummary{running},
		parsedProjectContainers(project, nil),
	)

	assert.Equal(t, len(containers), 2)
	assert.DeepEqual(t, containers[0], running)
	assert.Equal(t, containers[1].Name, "darc-vscode-1")
	assert.Equal(t, containers[1].Service, "vscode")
	assert.Equal(t, string(containers[1].State), "uncreated")
	assert.Equal(t, containers[1].Labels[composeapi.ConfigFilesLabel], "/work/darc-code/compose.yaml")
}

func TestMergeLoadedProjectsCombinesServicesAndComposeFiles(t *testing.T) {
	first := &types.Project{
		Name:         "darc",
		ComposeFiles: []string{"/tmp/first/compose.yaml"},
		Services: types.Services{
			"vscode": {Name: "vscode"},
		},
	}
	second := &types.Project{
		Name:         "darc",
		ComposeFiles: []string{"/tmp/second/compose.yaml"},
		Services: types.Services{
			"darc": {Name: "darc"},
		},
	}

	merged := mergeLoadedProjects(first, second)

	assert.Equal(t, merged.Name, "darc")
	assert.DeepEqual(t, merged.ComposeFiles, []string{"/tmp/first/compose.yaml", "/tmp/second/compose.yaml"})
	assert.Assert(t, merged.Services["vscode"].Name == "vscode")
	assert.Assert(t, merged.Services["darc"].Name == "darc")
}
