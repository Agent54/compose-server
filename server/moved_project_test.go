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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	engineserver "github.com/docker/docker/api/server"
	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	networktypes "github.com/moby/moby/api/types/network"
	volumetypes "github.com/moby/moby/api/types/volume"
	mobyclient "github.com/moby/moby/client"
	"go.uber.org/mock/gomock"
	"gotest.tools/v3/assert"

	composeapi "github.com/docker/compose/v5/pkg/api"
	composepkg "github.com/docker/compose/v5/pkg/compose"
	"github.com/docker/compose/v5/pkg/mocks"
	"github.com/docker/compose/v5/server/errdefs"
)

const movedModel = "name: demo\nservices:\n  web:\n    image: test-image\n  db:\n    image: test-image\n"

// movedFixture has containers created from root/old, which does not exist. Real
// Compose files are loaded; actions on the backend are mocked.
type movedFixture struct {
	app        *serverApp
	backend    *mocks.MockCompose
	client     *mocks.MockAPIClient
	root       string
	oldPath    string
	containers []containertypes.Summary
}

func newMovedFixture(t *testing.T, containers ...containertypes.Summary) *movedFixture {
	t.Helper()
	root := t.TempDir()
	loader, err := composepkg.NewComposeService(nil)
	assert.NilError(t, err)
	ctrl := gomock.NewController(t)
	fixture := &movedFixture{
		backend: mocks.NewMockCompose(ctrl), client: mocks.NewMockAPIClient(ctrl),
		root: root, oldPath: filepath.Join(root, "old", "compose.yaml"), containers: containers,
	}
	fixture.backend.EXPECT().LoadProject(gomock.Any(), gomock.Any()).DoAndReturn(loader.LoadProject).AnyTimes()
	if len(containers) == 0 {
		fixture.containers = []containertypes.Summary{
			serviceSummary(filepath.Join(root, "old"), "web", "1"),
			serviceSummary(filepath.Join(root, "old"), "db", "1"),
		}
	}
	fixture.client.EXPECT().NetworkList(gomock.Any(), gomock.Any()).Return(mobyclient.NetworkListResult{}, nil).AnyTimes()
	fixture.client.EXPECT().ContainerList(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, options mobyclient.ContainerListOptions) (mobyclient.ContainerListResult, error) {
		return mobyclient.ContainerListResult{Items: filterContainersByLabels(fixture.containers, options.Filters)}, nil
	}).AnyTimes()
	fixture.app = newServerApp(serveConfig{rootDir: root, maxDepth: 3, excludedDir: defaultExcludedDirs}, func(...composepkg.Option) (composeapi.Compose, error) {
		return fixture.backend, nil
	}, func() (statsRuntime, error) { return statsRuntime{client: fixture.client}, nil })
	return fixture
}

func assertMoved(t *testing.T, moved *movedProject, missing string) {
	t.Helper()
	assert.Assert(t, moved != nil)
	assert.DeepEqual(t, moved.MissingFiles, []string{missing})
	assert.Assert(t, strings.Contains(moved.Message, missing), moved.Message)
}

func TestActionsWorkOnContainersOfMovedProject(t *testing.T) {
	for _, byPath := range []bool{true, false} {
		t.Run(fmt.Sprintf("by-path-%t", byPath), func(t *testing.T) {
			f := newMovedFixture(t)
			request := projectActionRequest{Services: []string{"web"}}
			if byPath {
				request.Path = f.oldPath
			}
			f.backend.EXPECT().Start(gomock.Any(), "demo", composeapi.StartOptions{AttachTo: []string{"web"}, Services: []string{"web"}}).Return(nil)
			f.backend.EXPECT().Stop(gomock.Any(), "demo", composeapi.StopOptions{Services: []string{"web"}}).Return(nil)
			f.backend.EXPECT().Restart(gomock.Any(), "demo", composeapi.RestartOptions{Services: []string{"web"}}).Return(nil)
			f.backend.EXPECT().Down(gomock.Any(), "demo", composeapi.DownOptions{Services: []string{"web"}}).Return(nil)
			pauseOptions := composeapi.PauseOptions{Services: []string{"web"}, SkipIneligible: true}
			f.backend.EXPECT().Pause(gomock.Any(), "demo", pauseOptions).Return(nil)
			f.backend.EXPECT().UnPause(gomock.Any(), "demo", pauseOptions).Return(nil)
			f.backend.EXPECT().Kill(gomock.Any(), "demo", composeapi.KillOptions{Services: []string{"web"}}).Return(nil)
			for name, action := range map[string]func(context.Context, string, projectActionRequest) (actionResponse, error){
				"start": f.app.startProject, "stop": f.app.stopProject, "restart": f.app.restartProject, "down": f.app.downProject,
				"pause": f.app.pauseProject, "unpause": f.app.unpauseProject, "kill": f.app.killProject,
			} {
				response, err := action(t.Context(), "demo", request)
				assert.NilError(t, err, name)
				assert.Equal(t, response.OK, true, name)
				assertMoved(t, response.Moved, f.oldPath)
			}
		})
	}
}

func TestActionsOnUnknownProjectReportNotFound(t *testing.T) {
	f := newMovedFixture(t)
	missing := filepath.Join(f.root, "never", "compose.yaml")
	_, err := f.app.stopProject(t.Context(), "absent", projectActionRequest{Path: missing})
	assert.Equal(t, statusCodeForError(err), http.StatusNotFound)
	_, err = f.app.upProject(t.Context(), upRequest{Project: "absent", Path: missing})
	assert.Equal(t, statusCodeForError(err), http.StatusNotFound)
	// A missing path alone does not say which project is meant.
	_, err = f.app.upProject(t.Context(), upRequest{Path: f.oldPath})
	assert.Equal(t, statusCodeForError(err), http.StatusNotFound)
}

// A moved directory keeps its project name, so Compose finds the containers on
// its own. Nothing is recreated only to refresh the recorded path.
func TestUpAfterMoveUsesTheNewLocation(t *testing.T) {
	for _, tc := range []struct{ name, project, path string }{
		{"old path", "demo", "old/compose.yaml"},
		{"new path", "demo", "moved/demo"},
		{"new path without project", "", "moved/demo"},
		{"project name", "demo", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMovedFixture(t)
			newDir := filepath.Join(f.root, "moved", "demo")
			writeComposeFile(t, newDir, movedModel)
			f.backend.EXPECT().Up(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, project *types.Project, options composeapi.UpOptions) error {
				assert.Equal(t, project.Name, "demo")
				assert.Equal(t, project.WorkingDir, newDir)
				assert.Equal(t, options.Create.Recreate, composeapi.RecreateDiverged)
				return nil
			})
			response, err := f.app.upProject(t.Context(), upRequest{Project: tc.project, Path: tc.path})
			assert.NilError(t, err)
			assert.Equal(t, response.ConfigFiles, filepath.Join(newDir, "compose.yaml"))
			assert.Assert(t, response.Moved == nil)
		})
	}
}

func TestRenamedStackMatchesCanonicalPrimaryFile(t *testing.T) {
	f := newMovedFixture(t)
	f.app.config.guestStacksPath = "/stacks"
	dir := filepath.Dir(f.oldPath)
	writeComposeFile(t, dir, movedModel)
	alias := filepath.Join(f.root, "alias")
	assert.NilError(t, os.Symlink(dir, alias))
	override := filepath.Join(dir, "compose.override.yaml")
	project := &types.Project{Name: "renamed", ComposeFiles: []string{f.oldPath, override}}
	existing := []composeapi.Stack{
		{Name: "demo", ConfigFiles: "/stacks/alias/compose.yaml"},
		{Name: "custom", ConfigFiles: filepath.Join(dir, "custom.yaml") + "," + override},
	}
	f.app.markRenamedStacks(existing, []*types.Project{project})
	assert.Assert(t, existing[0].ContainersOnly)
	assert.Assert(t, !existing[1].ContainersOnly)

	project.ComposeFiles = []string{f.oldPath}
	existing = []composeapi.Stack{{Name: "demo", ConfigFiles: f.oldPath + "," + override}}
	f.app.markRenamedStacks(existing, []*types.Project{project})
	assert.Assert(t, existing[0].ContainersOnly)
}

func TestProjectNameChangedAfterCreation(t *testing.T) {
	f := newMovedFixture(t)
	writeComposeFile(t, filepath.Dir(f.oldPath), "name: renamed\nservices:\n  api:\n    image: test-image\n")
	f.backend.EXPECT().List(gomock.Any(), gomock.Any()).Return([]composeapi.Stack{
		{ID: "demo", Name: "demo", ConfigFiles: f.oldPath, Status: "exited(2)"},
	}, nil)
	stacks, err := f.app.listStacks(t.Context(), composeapi.ListOptions{All: true})
	assert.NilError(t, err)
	assert.Equal(t, len(stacks), 2)
	assert.Equal(t, stacks[0].Name, "demo")
	assert.Equal(t, stacks[1].Name, "renamed")
	assert.Assert(t, stacks[0].ContainersOnly)
	assert.Assert(t, strings.Contains(stacks[0].Reason, "renamed"))
	assert.Assert(t, !stacks[1].ContainersOnly)

	existing := []composeapi.ContainerSummary{{Service: "web"}, {Service: "db"}}
	f.backend.EXPECT().Ps(gomock.Any(), "demo", composeapi.PsOptions{All: true}).Return(existing, nil).Times(2)
	rows, err := f.app.psProject(t.Context(), "demo", psRequest{containersOnly: true, all: true})
	assert.NilError(t, err)
	assert.DeepEqual(t, rows, existing)
	rows, err = f.app.psProject(t.Context(), "demo", psRequest{path: stacks[0].ConfigFiles, all: true})
	assert.NilError(t, err)
	assert.DeepEqual(t, rows, existing)

	f.backend.EXPECT().Ps(gomock.Any(), "renamed", gomock.Any()).Return(nil, nil)
	rows, err = f.app.psProject(t.Context(), "renamed", psRequest{path: stacks[1].ConfigFiles, all: true})
	assert.NilError(t, err)
	assert.Equal(t, len(rows), 1)
	assert.Equal(t, rows[0].Service, "api")

	f.backend.EXPECT().Stop(gomock.Any(), "demo", composeapi.StopOptions{}).Return(nil)
	_, err = f.app.stopProject(t.Context(), "demo", projectActionRequest{Path: f.oldPath})
	assert.NilError(t, err)
	_, err = f.app.upProject(t.Context(), upRequest{Project: "demo", Path: f.oldPath})
	assert.Assert(t, errdefs.IsInvalidParameter(err), "%v", err)
	_, err = f.app.psProject(t.Context(), "unknown", psRequest{path: f.oldPath, all: true})
	assert.Assert(t, errdefs.IsInvalidParameter(err), "%v", err)
}

// A folder without `name:` is named after itself, as in plain Compose: renaming
// it starts a new project and the old containers are not adopted.
func TestRenamedNamelessFolderIsANewProject(t *testing.T) {
	f := newMovedFixture(t)
	newDir := filepath.Join(f.root, "renamed")
	writeComposeFile(t, newDir, "services:\n  web:\n    image: test-image\n")
	f.backend.EXPECT().Up(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, project *types.Project, _ composeapi.UpOptions) error {
		assert.Equal(t, project.Name, "renamed")
		return nil
	})
	response, err := f.app.upProject(t.Context(), upRequest{Path: newDir})
	assert.NilError(t, err)
	assert.Equal(t, response.Project, "renamed")

	_, err = f.app.upProject(t.Context(), upRequest{Project: "demo", Path: newDir})
	assert.Assert(t, errdefs.IsInvalidParameter(err), "%v", err)
	_, err = f.app.stopProject(t.Context(), "demo", projectActionRequest{Path: newDir})
	assert.Assert(t, errdefs.IsInvalidParameter(err), "%v", err)
}

func TestUpWithoutComposeFilesStartsExistingContainers(t *testing.T) {
	f := newMovedFixture(t)
	f.backend.EXPECT().Start(gomock.Any(), "demo", composeapi.StartOptions{}).Return(nil)
	response, err := f.app.upProject(t.Context(), upRequest{Project: "demo", Path: f.oldPath})
	assert.NilError(t, err)
	assertMoved(t, response.Moved, f.oldPath)

	// A build cannot run without the files; the response explains why.
	server := &engineserver.Server{}
	mux := server.CreateMux(t.Context(), newRouter(f.app))
	request := httptest.NewRequest(http.MethodPost, "/up", strings.NewReader(fmt.Sprintf(`{"project":"demo","path":%q,"build":true}`, f.oldPath)))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, request)
	assert.Equal(t, recorder.Code, http.StatusNotFound)
	var failure errorResponse
	assert.NilError(t, json.Unmarshal(recorder.Body.Bytes(), &failure))
	assertMoved(t, failure.Moved, f.oldPath)
}

// Two directories declaring one project name are never started together, and
// neither silently wins.
func TestUpByNameRefusesDuplicateDirectories(t *testing.T) {
	f := newMovedFixture(t)
	for _, dir := range []string{"a", "b"} {
		writeComposeFile(t, filepath.Join(f.root, dir), movedModel)
	}
	for _, request := range []upRequest{{Project: "demo"}, {Project: "demo", Path: f.oldPath}} {
		_, err := f.app.upProject(t.Context(), request)
		assert.Assert(t, errdefs.IsConflict(err), "%v", err)
		assert.Assert(t, strings.Contains(err.Error(), filepath.Join(f.root, "a")) && strings.Contains(err.Error(), filepath.Join(f.root, "b")), "%v", err)
	}
	// Existing containers can still be stopped by name.
	f.backend.EXPECT().Stop(gomock.Any(), "demo", composeapi.StopOptions{}).Return(nil)
	_, err := f.app.stopProject(t.Context(), "demo", projectActionRequest{})
	assert.NilError(t, err)
}

func TestStartAndRestartAfterMoveUseTheNewLocation(t *testing.T) {
	f := newMovedFixture(t)
	newDir := filepath.Join(f.root, "new")
	writeComposeFile(t, newDir, movedModel)
	// Clients may still hold the old path; the project is found by its name.
	f.backend.EXPECT().Start(gomock.Any(), "demo", gomock.Any()).DoAndReturn(func(_ context.Context, _ string, options composeapi.StartOptions) error {
		assert.Equal(t, options.Project.WorkingDir, newDir)
		return nil
	})
	f.backend.EXPECT().Restart(gomock.Any(), "demo", gomock.Any()).Return(nil)
	for _, action := range []func(context.Context, string, projectActionRequest) (actionResponse, error){f.app.startProject, f.app.restartProject} {
		response, err := action(t.Context(), "demo", projectActionRequest{Path: f.oldPath})
		assert.NilError(t, err)
		assert.Equal(t, response.ConfigFiles, filepath.Join(newDir, "compose.yaml"))
		assert.Assert(t, response.Moved == nil)
	}
}

func TestStartServiceContainerAfterMoveOrDeletion(t *testing.T) {
	// Deleted: the existing container is started as-is and the missing file reported.
	f := newMovedFixture(t)
	f.client.EXPECT().ContainerStart(gomock.Any(), "web-1", gomock.Any()).Return(mobyclient.ContainerStartResult{}, nil)
	response, err := f.app.startContainer(t.Context(), "demo", containerActionRequest{Path: f.oldPath, Service: "web"})
	assert.NilError(t, err)
	assertMoved(t, response.Moved, f.oldPath)

	// Moved: both the old and the new path start the existing container through
	// Compose, without creating another one.
	newDir := filepath.Join(f.root, "new")
	writeComposeFile(t, newDir, movedModel)
	for _, path := range []string{f.oldPath, newDir} {
		f.backend.EXPECT().Start(gomock.Any(), "demo", gomock.Any()).DoAndReturn(func(_ context.Context, _ string, options composeapi.StartOptions) error {
			assert.Equal(t, options.ContainerID, "web-1")
			return nil
		})
		response, err = f.app.startContainer(t.Context(), "demo", containerActionRequest{Path: path, Service: "web"})
		assert.NilError(t, err)
		assert.Assert(t, response.Moved == nil)
		assert.Equal(t, response.ConfigFiles, filepath.Join(newDir, "compose.yaml"))
	}
}

// Containers are selected by project name alone, so polling never loads Compose files.
func TestResourceContainersAreSelectedByProjectName(t *testing.T) {
	f := newMovedFixture(t)
	writeComposeFile(t, filepath.Join(f.root, "new"), "name: demo\nservices:\n  web:\n    image: test-image\n")
	f.backend = mocks.NewMockCompose(gomock.NewController(t))
	for _, path := range []string{"", f.oldPath, filepath.Join(f.root, "new")} {
		containers, err := f.app.listResourceContainers(t.Context(), f.client, "demo", path, true, nil)
		assert.NilError(t, err)
		assert.Equal(t, len(containers), 2, path)
	}
	containers, err := f.app.listResourceContainers(t.Context(), f.client, "other", "", true, nil)
	assert.NilError(t, err)
	assert.Equal(t, len(containers), 0)
}

func TestRemoveByNameRemovesContainersOfMovedProject(t *testing.T) {
	f := newMovedFixture(t)
	writeComposeFile(t, filepath.Join(f.root, "new"), "name: demo\nservices:\n  web:\n    image: test-image\n")
	f.client.EXPECT().ContainerRemove(gomock.Any(), "web-1", gomock.Any()).Return(mobyclient.ContainerRemoveResult{}, nil)
	f.client.EXPECT().ContainerRemove(gomock.Any(), "db-1", gomock.Any()).Return(mobyclient.ContainerRemoveResult{}, nil)
	response, err := f.app.rmProject(t.Context(), "demo", rmRequest{Path: filepath.Join(f.root, "new")})
	assert.NilError(t, err)
	assert.Equal(t, response.OK, true)
}

func TestListReportsMissingComposeFilesOnlyWhenProjectIsGone(t *testing.T) {
	f := newMovedFixture(t)
	f.backend.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, composeapi.ListOptions) ([]composeapi.Stack, error) {
		return []composeapi.Stack{{Name: "demo", Status: "running(2)", ConfigFiles: f.oldPath}}, nil
	}).Times(2)

	stacks, err := f.app.listStacks(t.Context(), composeapi.ListOptions{})
	assert.NilError(t, err)
	assert.Equal(t, stacks[0].ConfigFiles, f.oldPath)
	assert.DeepEqual(t, stacks[0].MissingConfigFiles, []string{f.oldPath})
	assert.Assert(t, strings.Contains(stacks[0].Reason, "moved or deleted"))

	// Once a directory declares the project again it was only moved.
	newDir := filepath.Join(f.root, "new")
	writeComposeFile(t, newDir, movedModel)
	stacks, err = f.app.listStacks(t.Context(), composeapi.ListOptions{})
	assert.NilError(t, err)
	assert.Equal(t, len(stacks), 1)
	assert.Equal(t, stacks[0].ConfigFiles, filepath.Join(newDir, "compose.yaml"))
	assert.Equal(t, len(stacks[0].MissingConfigFiles), 0)
	assert.Equal(t, stacks[0].Reason, "")
	assert.Equal(t, stacks[0].Status, "running(2)")
}

func TestMissingComposeFilesIgnoresUnknownGuestPaths(t *testing.T) {
	root := t.TempDir()
	writeComposeFile(t, filepath.Join(root, "demo"), movedModel)
	app := &serverApp{config: serveConfig{rootDir: root, guestStacksPath: "/stacks"}}
	for path, missing := range map[string]bool{
		"/stacks/demo/compose.yaml":                    false,
		"/stacks/gone/compose.yaml":                    true,
		filepath.Join(root, "gone", "compose.yaml"):    true,
		"/storage/other/demo/compose.yaml":             false,
		"https://example.com/remote/repo/compose.yaml": false,
	} {
		assert.Equal(t, len(app.missingComposeFiles(map[string]string{composeapi.ConfigFilesLabel: path})) > 0, missing, path)
	}
}

func TestDiscoveryStillFailsWhenServeRootIsMissing(t *testing.T) {
	_, err := findComposeDirectories(discoveryOptions{rootDir: filepath.Join(t.TempDir(), "missing"), maxDepth: 1})
	assert.Assert(t, os.IsNotExist(err))
}

func TestDownOnDeletedOrBrokenCopyPreservesPrimaryProject(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt func(t *testing.T, copyDir string)
	}{
		{"deleted folder", func(t *testing.T, copyDir string) {
			t.Helper()
			assert.NilError(t, os.RemoveAll(copyDir))
		}},
		{"broken yaml", func(t *testing.T, copyDir string) {
			t.Helper()
			assert.NilError(t, os.WriteFile(filepath.Join(copyDir, "compose.yaml"), []byte("services: ["), 0o600))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const model = "name: demo\nservices:\n  web:\n    image: test-image\n    volumes: [data:/data]\nvolumes:\n  data: {}\n"
			const copyName = "demo-4f2a91c7"
			app, client, mainDir := realContainerApp(t, model)
			root := filepath.Dir(mainDir)
			app.config.rootDir = root
			copyDir := filepath.Join(root, "copies", "copy-1")
			writeComposeFile(t, copyDir, strings.Replace(model, "name: demo", "name: "+copyName, 1))
			tc.corrupt(t, copyDir)

			copyCtr := containertypes.Summary{
				ID:    "copy-web-1",
				Names: []string{"/" + copyName + "-web-1"},
				State: containertypes.StateRunning,
				Labels: map[string]string{
					composeapi.ProjectLabel:         copyName,
					composeapi.ServiceLabel:         "web",
					composeapi.ContainerNumberLabel: "1",
					composeapi.ConfigFilesLabel:     filepath.Join(copyDir, "compose.yaml"),
					composeapi.WorkingDirLabel:      copyDir,
					composeapi.OneoffLabel:          "False",
				},
				Mounts: []containertypes.MountPoint{{Type: mounttypes.TypeVolume, Name: copyName + "_data"}},
				NetworkSettings: &containertypes.NetworkSettingsSummary{
					Networks: map[string]*networktypes.EndpointSettings{copyName + "_default": {NetworkID: "net-copy"}},
				},
			}

			client.EXPECT().ContainerList(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, opts mobyclient.ContainerListOptions) (mobyclient.ContainerListResult, error) {
				if opts.Filters != nil {
					for label := range opts.Filters["label"] {
						if strings.HasPrefix(label, composeapi.HookLabel+"=") {
							return mobyclient.ContainerListResult{}, nil
						}
					}
				}
				return mobyclient.ContainerListResult{Items: []containertypes.Summary{copyCtr}}, nil
			}).AnyTimes()

			copyNet := networktypes.Summary{
				Network: networktypes.Network{
					ID: "net-copy", Name: copyName + "_default",
					Labels: map[string]string{composeapi.ProjectLabel: copyName, composeapi.NetworkLabel: "default"},
				},
			}
			mainNet := networktypes.Summary{
				Network: networktypes.Network{
					ID: "net-main", Name: "demo_default",
					Labels: map[string]string{composeapi.ProjectLabel: "demo", composeapi.NetworkLabel: "default"},
				},
			}
			client.EXPECT().NetworkList(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, opts mobyclient.NetworkListOptions) (mobyclient.NetworkListResult, error) {
				return mobyclient.NetworkListResult{
					Items: filterNetworksByLabels([]networktypes.Summary{copyNet, mainNet}, opts.Filters),
				}, nil
			}).AnyTimes()

			copyVol := volumetypes.Volume{
				Name:   copyName + "_data",
				Labels: map[string]string{composeapi.ProjectLabel: copyName, composeapi.VolumeLabel: "data"},
			}
			mainVol := volumetypes.Volume{
				Name:   "demo_data",
				Labels: map[string]string{composeapi.ProjectLabel: "demo", composeapi.VolumeLabel: "data"},
			}
			client.EXPECT().VolumeList(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, opts mobyclient.VolumeListOptions) (mobyclient.VolumeListResult, error) {
				return mobyclient.VolumeListResult{
					Items: filterVolumesByLabels([]volumetypes.Volume{copyVol, mainVol}, opts.Filters),
				}, nil
			}).AnyTimes()

			// Only the copy's container, network, and volume are removed; demo's are untouched.
			client.EXPECT().ContainerStop(gomock.Any(), copyCtr.ID, gomock.Any()).Return(mobyclient.ContainerStopResult{}, nil)
			client.EXPECT().ContainerRemove(gomock.Any(), copyCtr.ID, gomock.Any()).Return(mobyclient.ContainerRemoveResult{}, nil)
			client.EXPECT().NetworkInspect(gomock.Any(), "net-copy", gomock.Any()).Return(mobyclient.NetworkInspectResult{
				Network: networktypes.Inspect{Network: networktypes.Network{ID: "net-copy", Name: copyName + "_default"}},
			}, nil)
			client.EXPECT().NetworkRemove(gomock.Any(), "net-copy", gomock.Any()).Return(mobyclient.NetworkRemoveResult{}, nil)
			client.EXPECT().VolumeInspect(gomock.Any(), copyName+"_data", gomock.Any()).Return(mobyclient.VolumeInspectResult{Volume: copyVol}, nil)
			client.EXPECT().VolumeRemove(gomock.Any(), copyName+"_data", gomock.Any()).Return(mobyclient.VolumeRemoveResult{}, nil)

			response, err := app.downProject(t.Context(), copyName, projectActionRequest{Path: copyDir, Volumes: true})
			assert.NilError(t, err)
			assert.Equal(t, response.OK, true)
		})
	}
}

func filterContainersByLabels(all []containertypes.Summary, filters mobyclient.Filters) []containertypes.Summary {
	var filtered []containertypes.Summary
	for _, ctr := range all {
		keep := true
		for label := range filters["label"] {
			k, v, hasVal := strings.Cut(label, "=")
			if hasVal && ctr.Labels[k] != v {
				keep = false
			}
		}
		if keep {
			filtered = append(filtered, ctr)
		}
	}
	return filtered
}

func filterVolumesByLabels(all []volumetypes.Volume, filters mobyclient.Filters) []volumetypes.Volume {
	var filtered []volumetypes.Volume
	for _, vol := range all {
		keep := true
		for label := range filters["label"] {
			k, v, hasVal := strings.Cut(label, "=")
			if hasVal && vol.Labels[k] != v {
				keep = false
			}
		}
		if keep {
			filtered = append(filtered, vol)
		}
	}
	return filtered
}

func filterNetworksByLabels(all []networktypes.Summary, filters mobyclient.Filters) []networktypes.Summary {
	var filtered []networktypes.Summary
	for _, net := range all {
		keep := true
		for label := range filters["label"] {
			k, v, hasVal := strings.Cut(label, "=")
			if hasVal && net.Labels[k] != v {
				keep = false
			}
		}
		if keep {
			filtered = append(filtered, net)
		}
	}
	return filtered
}
