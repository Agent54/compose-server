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
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	containertypes "github.com/moby/moby/api/types/container"
	mobyclient "github.com/moby/moby/client"
	"go.uber.org/mock/gomock"
	"gotest.tools/v3/assert"

	composeapi "github.com/docker/compose/v5/pkg/api"
	composepkg "github.com/docker/compose/v5/pkg/compose"
	"github.com/docker/compose/v5/pkg/mocks"
	"github.com/docker/compose/v5/server/errdefs"
)

func TestStartUncreatedServiceCreatesAndStartsOnlyOneContainer(t *testing.T) {
	ctrl := gomock.NewController(t)
	backend := mocks.NewMockCompose(ctrl)
	client := mocks.NewMockAPIClient(ctrl)
	directory := t.TempDir()
	file := filepath.Join(directory, "compose.yaml")
	replicas := 3
	project := &types.Project{
		Name: "demo", WorkingDir: directory, ComposeFiles: []string{file},
		Services: types.Services{
			"web": {
				Name:      "web",
				Image:     "web",
				Build:     &types.BuildConfig{Context: directory},
				Scale:     &replicas,
				Deploy:    &types.DeployConfig{Replicas: &replicas},
				DependsOn: types.DependsOnConfig{"db": {Condition: "service_started", Required: true}},
			},
			"db": {Name: "db", Image: "db", Build: &types.BuildConfig{Context: filepath.Join(directory, "db")}},
		},
	}
	container := containertypes.Summary{ID: "web-1", Labels: map[string]string{
		composeapi.ServiceLabel: "web", composeapi.ContainerNumberLabel: "1", composeapi.ConfigFilesLabel: file,
	}}
	backend.EXPECT().LoadProject(gomock.Any(), gomock.Any()).Return(project, nil)
	gomock.InOrder(
		client.EXPECT().ContainerList(gomock.Any(), gomock.Any()).Return(mobyclient.ContainerListResult{}, nil).Times(2),
		backend.EXPECT().Create(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, selected *types.Project, options composeapi.CreateOptions) error {
				assert.Equal(t, len(selected.Services), 1)
				web := selected.Services["web"]
				assert.Equal(t, web.GetScale(), 1)
				assert.Equal(t, len(selected.Services["web"].DependsOn), 0)
				assert.DeepEqual(t, options.Services, []string{"web"})
				assert.Equal(t, options.RemoveOrphans, false)
				assert.Equal(t, options.Recreate, composeapi.RecreateNever)
				assert.Equal(t, options.Additive, true)
				assert.Assert(t, options.Build != nil, "missing service images must be built before container creation")
				assert.DeepEqual(t, options.Build.Services, []string{"web"})
				assert.Equal(t, options.Build.Deps, false)
				assert.Equal(t, options.Build.Progress, "plain")
				return nil
			}),
		client.EXPECT().ContainerList(gomock.Any(), gomock.Any()).Return(mobyclient.ContainerListResult{Items: []containertypes.Summary{container}}, nil),
		backend.EXPECT().Start(gomock.Any(), "demo", gomock.Any()).DoAndReturn(func(_ context.Context, _ string, options composeapi.StartOptions) error {
			assert.Equal(t, options.ContainerID, "web-1")
			assert.Equal(t, len(options.Project.Services), 1)
			assert.Equal(t, len(options.Project.Services["web"].DependsOn), 0)
			return nil
		}),
	)
	app := newServerApp(serveConfig{rootDir: directory}, func(...composepkg.Option) (composeapi.Compose, error) {
		return backend, nil
	}, func() (statsRuntime, error) { return statsRuntime{client: client}, nil })
	response, err := app.startContainer(t.Context(), "demo", containerActionRequest{Path: directory, Service: "web"})
	assert.NilError(t, err)
	assert.Equal(t, response.OK, true)
	assert.Equal(t, response.BuildID, "1")
	assert.Equal(t, response.BuildURL, buildURL("1"))
	activity := app.listBuilds()
	assert.Equal(t, len(activity), 1)
	assert.Equal(t, activity[0].Status, "succeeded")
	assert.Equal(t, len(project.Services), 2)
	web := project.Services["web"]
	assert.Equal(t, web.GetScale(), 3)
}

func TestServiceContainerFailureIsRecordedInActivity(t *testing.T) {
	app, client, directory := realContainerApp(t, "name: demo\nservices:\n  web:\n    image: test-image\n    network_mode: none\n")
	failure := "cannot inspect service containers"
	client.EXPECT().ContainerList(gomock.Any(), gomock.Any()).Return(mobyclient.ContainerListResult{}, fmt.Errorf("%s", failure))
	_, err := app.startContainer(t.Context(), "demo", containerActionRequest{Path: directory, Service: "web"})
	assert.ErrorContains(t, err, failure)
	activity := app.listBuilds()
	assert.Equal(t, len(activity), 1)
	assert.Equal(t, activity[0].Project, "demo")
	assert.Equal(t, activity[0].Status, "failed")
	stream := httptest.NewRecorder()
	assert.NilError(t, app.streamBuild(t.Context(), activity[0].ID, stream))
	assert.Assert(t, strings.Contains(stream.Body.String(), failure), stream.Body.String())
}

func TestEnsureSingleServiceContainerPreservesExistingReplicas(t *testing.T) {
	for _, firstExists := range []bool{true, false} {
		t.Run(fmt.Sprintf("first-exists-%t", firstExists), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			backend := mocks.NewMockCompose(ctrl)
			client := mocks.NewMockAPIClient(ctrl)
			dir := t.TempDir()
			file := filepath.Join(dir, "compose.yaml")
			assert.NilError(t, os.WriteFile(file, []byte("name: demo\nservices:\n  web:\n    image: test-image\n"), 0o644))
			project := &types.Project{Name: "demo", WorkingDir: dir, ComposeFiles: []string{file}, Services: types.Services{"web": {Name: "web"}}}
			containers := []containertypes.Summary{{ID: "web-2", Labels: map[string]string{
				composeapi.ProjectLabel: "demo", composeapi.ServiceLabel: "web", composeapi.ContainerNumberLabel: "2", composeapi.ConfigFilesLabel: file,
			}}}
			if firstExists {
				containers = append(containers, containertypes.Summary{ID: "web-1", Labels: map[string]string{
					composeapi.ProjectLabel: "demo", composeapi.ServiceLabel: "web", composeapi.ContainerNumberLabel: "1", composeapi.ConfigFilesLabel: file,
				}})
				backend.EXPECT().Start(gomock.Any(), "demo", gomock.Any()).DoAndReturn(func(_ context.Context, _ string, options composeapi.StartOptions) error {
					assert.Equal(t, options.ContainerID, "web-1")
					return nil
				})
			}
			backend.EXPECT().LoadProject(gomock.Any(), gomock.Any()).Return(project, nil)
			client.EXPECT().ContainerList(gomock.Any(), gomock.Any()).Return(mobyclient.ContainerListResult{Items: containers}, nil)
			app := newServerApp(serveConfig{rootDir: dir}, func(...composepkg.Option) (composeapi.Compose, error) {
				return backend, nil
			}, func() (statsRuntime, error) { return statsRuntime{client: client}, nil })
			response, err := app.startContainer(t.Context(), "demo", containerActionRequest{Path: dir, Service: "web"})
			if firstExists {
				assert.NilError(t, err)
				assert.Equal(t, response.OK, true)
			} else {
				assert.Assert(t, errdefs.IsNotFound(err))
			}
		})
	}
}

func TestStartServiceContainerRejectsUnscopedRequests(t *testing.T) {
	app := newServerApp(serveConfig{}, nil, nil)
	for _, request := range []containerActionRequest{
		{Service: "web"},
		{Path: "/demo", Service: "web", Container: "web-1"},
	} {
		_, err := app.startContainer(t.Context(), "demo", request)
		assert.Assert(t, errdefs.IsInvalidParameter(err))
	}
}
