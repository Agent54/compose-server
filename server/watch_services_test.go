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
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	engineserver "github.com/docker/docker/api/server"
	containertypes "github.com/moby/moby/api/types/container"
	"go.uber.org/mock/gomock"
	"gotest.tools/v3/assert"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/server/errdefs"
)

const watchModel = `name: demo
services:
  web:
    image: test-image
    depends_on: [db]
    develop: {watch: [{action: sync, path: ./web, target: /web}]}
  api:
    image: test-image
    depends_on: [db]
    develop: {watch: [{action: sync, path: ./api, target: /api}]}
  db:
    image: test-image
    develop: {watch: [{action: restart, path: ./db}]}
`

// newServiceWatchFixture reports the project of every service watch it starts.
func newServiceWatchFixture(t *testing.T) (*movedFixture, string, chan *types.Project) {
	t.Helper()
	f := newMovedFixture(t)
	dir := filepath.Join(f.root, "demo")
	writeComposeFile(t, dir, watchModel)
	watched := make(chan *types.Project, 4)
	f.backend.EXPECT().Up(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, project *types.Project, options composeapi.UpOptions) error {
		assert.Check(t, !options.Start.Watch)
		assert.Check(t, options.Start.Attach == nil)
		assert.Check(t, projectDefinesService(project, "db"))
		if len(options.Create.Services) > 0 {
			// Single-service up starts dependencies without replacing them.
			assert.Check(t, options.Create.RecreateDependencies == composeapi.RecreateNever)
		}
		return nil
	}).AnyTimes()
	f.backend.EXPECT().Watch(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, project *types.Project, options composeapi.WatchOptions) error {
		assert.Check(t, options.Build != nil && options.LogTo != nil)
		watched <- project
		<-ctx.Done()
		return ctx.Err()
	}).AnyTimes()
	t.Cleanup(func() { f.app.stopWatch("demo") })
	return f, dir, watched
}

func TestServicesAreWatchedIndependently(t *testing.T) {
	f, dir, watched := newServiceWatchFixture(t)
	for _, service := range []string{"web", "api"} {
		response, err := f.app.restartWatch(t.Context(), "demo", watchRequest{Path: dir, Services: []string{service}})
		assert.NilError(t, err)
		assert.Equal(t, response.WatchURL, "/watch/demo?service="+service)
		assert.DeepEqual(t, (<-watched).ServiceNames(), []string{service})
	}
	state := f.app.watches.projectStates()["demo"]
	assert.DeepEqual(t, state.services, []string{"api", "web"})
	assert.DeepEqual(t, state.scopes, []composeapi.WatchScope{
		{Services: []string{"api"}},
		{Services: []string{"web"}},
	})

	// Unwatched services stop without disturbing independent watches; stopping a
	// watched service stops only its watch while other service watches stay active.
	f.backend.EXPECT().Stop(gomock.Any(), "demo", gomock.Any()).Return(nil).Times(2)
	_, err := f.app.stopProject(t.Context(), "demo", projectActionRequest{Path: dir, Services: []string{"db"}})
	assert.NilError(t, err)
	state = f.app.watches.projectStates()["demo"]
	assert.DeepEqual(t, state.services, []string{"api", "web"})
	assert.DeepEqual(t, state.scopes, []composeapi.WatchScope{
		{Services: []string{"api"}},
		{Services: []string{"web"}},
	})

	_, err = f.app.stopProject(t.Context(), "demo", projectActionRequest{Path: dir, Services: []string{"web"}})
	assert.NilError(t, err)
	assert.DeepEqual(t, f.app.watches.projectStates()["demo"].services, []string{"api"})

	// Non-destructive mutations like up still reject conflicting active watches.
	_, err = f.app.upProject(t.Context(), upRequest{Path: dir, Services: []string{"api"}})
	assert.Assert(t, errdefs.IsConflict(err))
	_, err = f.app.upProject(t.Context(), upRequest{Path: dir})
	assert.Assert(t, errdefs.IsConflict(err))

	for _, expected := range []bool{true, false} {
		_, stopped := f.app.stopWatch("demo", "api")
		assert.Equal(t, stopped, expected)
	}
	assert.Equal(t, len(f.app.watches.projectStates()["demo"].services), 0)
}

func TestProjectAndServiceWatches(t *testing.T) {
	f, dir, watched := newServiceWatchFixture(t)
	_, err := f.app.restartWatch(t.Context(), "demo", watchRequest{Path: dir, Services: []string{"web"}})
	assert.NilError(t, err)
	<-watched

	// Watching the project includes the service.
	response, err := f.app.restartWatch(t.Context(), "demo", watchRequest{Path: dir})
	assert.NilError(t, err)
	assert.Equal(t, response.WatchURL, "/watch/demo")
	assert.DeepEqual(t, (<-watched).ServiceNames(), []string{"api", "db", "web"})
	assert.Equal(t, len(f.app.watches.resources), 1)
	assert.DeepEqual(t, f.app.watches.projectStates()["demo"].scopes, []composeapi.WatchScope{{}})

	// A leftover container may no longer appear in the Compose file.
	_, err = f.app.lockProjectMutation(t.Context(), "demo", serviceKeys("demo", "removed")...)
	assert.Assert(t, errdefs.IsConflict(err))

	// A service watch does not silently end the one of the project.
	_, err = f.app.restartWatch(t.Context(), "demo", watchRequest{Path: dir, Services: []string{"web"}})
	assert.Assert(t, errdefs.IsConflict(err))
	assert.DeepEqual(t, f.app.watches.projectStates()["demo"].services, []string{"api", "db", "web"})

	// Restarting the same watch replaces it.
	_, err = f.app.restartWatch(t.Context(), "demo", watchRequest{Path: dir})
	assert.NilError(t, err)
	<-watched
	assert.Equal(t, len(f.app.watches.resources), 1)
	assert.DeepEqual(t, f.app.watches.projectStates()["demo"].scopes, []composeapi.WatchScope{{}})
}

func TestWatchedServicesKeepTheirNamespaceParents(t *testing.T) {
	project := &types.Project{Name: "demo", Services: types.Services{
		"sidecar": {
			Name: "sidecar", NetworkMode: "service:web",
			DependsOn: types.DependsOnConfig{"web": {Required: true}, "db": {Required: true}},
		},
		"web": {Name: "web", DependsOn: types.DependsOnConfig{"db": {Required: true}}},
		"db":  {Name: "db"},
	}}
	watched, err := onlyWatchedServices(project, []string{"sidecar"})
	assert.NilError(t, err)
	assert.DeepEqual(t, watched.ServiceNames(), []string{"sidecar", "web"})
	assert.Equal(t, len(project.Services["sidecar"].DependsOn), 2)

	// Watch scopes reported to /ls include namespace parents so clients see both
	// sidecar and web as covered by one grouped watch.
	app := newServerApp(serveConfig{}, nil, nil)
	target := app.watchTargetFor(project, []string{"sidecar"})
	assert.NilError(t, app.watches.start(target, func(ctx context.Context, _ composeapi.LogConsumer) error {
		<-ctx.Done()
		return ctx.Err()
	}))
	defer app.watches.stopAll()
	state := app.watches.projectStates()["demo"]
	assert.DeepEqual(t, state.services, []string{"sidecar", "web"})
	assert.DeepEqual(t, state.scopes, []composeapi.WatchScope{{Services: []string{"sidecar", "web"}}})
}

func TestWatchStreamsSelectServices(t *testing.T) {
	registry := newWatchRegistry()
	consumers := make(chan composeapi.LogConsumer, 2)
	for _, service := range []string{"web", "api"} {
		assert.NilError(t, registry.start(watchTarget{project: "demo", services: []string{service}, covered: []string{service}},
			func(ctx context.Context, consumer composeapi.LogConsumer) error {
				consumers <- consumer
				<-ctx.Done()
				return ctx.Err()
			}))
	}
	project, unsubscribe := registry.subscribe("demo", nil)
	web, _ := registry.subscribe("demo", []string{"web"})
	missing, _ := registry.subscribe("demo", []string{"db"})
	assert.Assert(t, missing == nil)
	for range 2 {
		(<-consumers).Log("container", "hello")
	}
	assert.Equal(t, (<-project).Message, "hello")
	assert.Equal(t, (<-project).Message, "hello")
	assert.Equal(t, (<-web).Message, "hello")

	// A service stream ends with its watch, a project stream with the last one.
	_, stopped := registry.stop("demo", []string{"web"})
	assert.Assert(t, stopped)
	_, open := <-web
	assert.Assert(t, !open)
	select {
	case _, open := <-project:
		assert.Assert(t, open)
	default:
	}
	unsubscribe()
	registry.stopAll()
}

func TestDeleteWatchRouteSelectsServices(t *testing.T) {
	f, dir, watched := newServiceWatchFixture(t)
	for _, service := range []string{"web", "api"} {
		_, err := f.app.restartWatch(t.Context(), "demo", watchRequest{Path: dir, Services: []string{service}})
		assert.NilError(t, err)
		<-watched
	}
	server := &engineserver.Server{}
	mux := server.CreateMux(t.Context(), newRouter(f.app))
	for _, step := range []struct {
		query    string
		services []any
		watching bool
	}{{"?service=web", []any{"web"}, true}, {"", []any{"api"}, false}} {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodDelete, "/watch/demo"+step.query, http.NoBody))
		assert.Equal(t, recorder.Code, http.StatusOK, recorder.Body.String())
		var body map[string]any
		assert.NilError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
		assert.DeepEqual(t, body["services"], step.services)
		assert.Equal(t, body["watching"], step.watching)
	}
}

func TestUpWorksOnSingleServices(t *testing.T) {
	f := newMovedFixture(t)
	// Shared dependencies only take shared locks when already running.
	for i := range f.containers {
		if f.containers[i].Labels[composeapi.ServiceLabel] == "db" {
			f.containers[i].State = containertypes.StateRunning
		}
	}
	dir := filepath.Join(f.root, "demo")
	writeComposeFile(t, dir, watchModel)
	started, release := make(chan struct{}), make(chan struct{})
	f.backend.EXPECT().Up(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, project *types.Project, options composeapi.UpOptions) error {
		assert.Check(t, !projectsDefineEnabled(project, "api"))
		assert.DeepEqual(t, options.Create.Services, []string{"web"})
		assert.Equal(t, options.Create.RecreateDependencies, composeapi.RecreateNever)
		close(started)
		<-release
		return nil
	})
	done := make(chan error, 1)
	go func() {
		_, err := f.app.upProject(context.WithoutCancel(t.Context()), upRequest{Path: dir, Services: []string{"web"}})
		done <- err
	}()
	awaitMutationSignal(t, started)

	// Another service comes up at the same time.
	f.backend.EXPECT().Up(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, project *types.Project, _ composeapi.UpOptions) error {
		assert.DeepEqual(t, project.ServiceNames(), []string{"api", "db"})
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := f.app.upProject(ctx, upRequest{Path: dir, Services: []string{"api"}})
	assert.NilError(t, err)
	close(release)
	assert.NilError(t, <-done)
}

func TestUpOfOneServiceWhileAnotherIsWatched(t *testing.T) {
	f, dir, watched := newServiceWatchFixture(t)
	_, err := f.app.restartWatch(t.Context(), "demo", watchRequest{Path: dir, Services: []string{"web"}})
	assert.NilError(t, err)
	<-watched
	_, err = f.app.upProject(t.Context(), upRequest{Path: dir, Services: []string{"api"}, Build: true})
	assert.NilError(t, err)
	for _, services := range [][]string{{"web"}, nil} {
		_, err = f.app.upProject(t.Context(), upRequest{Path: dir, Services: services})
		assert.Assert(t, errdefs.IsConflict(err))
	}
	assert.DeepEqual(t, f.app.watches.projectStates()["demo"].services, []string{"web"})
}

func projectsDefineEnabled(project *types.Project, service string) bool {
	_, enabled := project.Services[service]
	return enabled
}

func TestStartOnlyStartsRequestedServices(t *testing.T) {
	f, dir, _ := newServiceWatchFixture(t)
	f.backend.EXPECT().Start(gomock.Any(), "demo", gomock.Any()).DoAndReturn(func(_ context.Context, _ string, options composeapi.StartOptions) error {
		assert.DeepEqual(t, options.Project.ServiceNames(), []string{"db", "web"})
		return nil
	})
	_, err := f.app.startProject(t.Context(), "demo", projectActionRequest{Path: dir, Services: []string{"web"}})
	assert.NilError(t, err)
}

func TestUpSingleServiceLocksDependencyAgainstStop(t *testing.T) {
	f := newMovedFixture(t)
	dir := filepath.Join(f.root, "demo")
	writeComposeFile(t, dir, watchModel)
	started, release := make(chan struct{}), make(chan struct{})
	f.backend.EXPECT().Up(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ *types.Project, _ composeapi.UpOptions) error {
		close(started)
		<-release
		return nil
	})
	upDone := make(chan error, 1)
	go func() {
		_, err := f.app.upProject(context.WithoutCancel(t.Context()), upRequest{Path: dir, Services: []string{"web"}})
		upDone <- err
	}()
	awaitMutationSignal(t, started)

	// Stopping db must wait while up web holds a shared lock on its dependency db.
	stopEntered := make(chan struct{})
	f.backend.EXPECT().Stop(gomock.Any(), "demo", gomock.Any()).DoAndReturn(func(_ context.Context, _ string, _ composeapi.StopOptions) error {
		close(stopEntered)
		return nil
	})
	stopDone := make(chan error, 1)
	go func() {
		_, err := f.app.stopProject(context.WithoutCancel(t.Context()), "demo", projectActionRequest{Path: dir, Services: []string{"db"}})
		stopDone <- err
	}()
	select {
	case <-stopEntered:
		t.Fatal("stop db proceeded while up web was still using db")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	assert.NilError(t, <-upDone)
	awaitMutationSignal(t, stopEntered)
	assert.NilError(t, <-stopDone)
}

func TestLockWaiterDoesNotHangWhenWatchStartsConcurrently(t *testing.T) {
	f, dir, watched := newServiceWatchFixture(t)

	// Start an active watch on db. Because passive watches do not hold
	// projectMutationLocks, a shared dependency lock on db succeeds immediately
	// while an exclusive mutation on db fails fast with 409 Conflict.
	_, err := f.app.restartWatch(t.Context(), "demo", watchRequest{Path: dir, Services: []string{"db"}})
	assert.NilError(t, err)
	<-watched

	sharedDone := make(chan error, 1)
	go func() {
		unlock, lockErr := f.app.lockProjectMutationRequests(t.Context(), "demo", []lockRequest{
			{key: "demo/web", shared: false},
			{key: "demo/db", shared: true},
		})
		if unlock != nil {
			unlock()
		}
		sharedDone <- lockErr
	}()

	exclusiveDone := make(chan error, 1)
	go func() {
		unlock, lockErr := f.app.lockProjectMutationRequests(t.Context(), "demo", []lockRequest{
			{key: "demo/db", shared: false},
		})
		if unlock != nil {
			unlock()
		}
		exclusiveDone <- lockErr
	}()

	select {
	case err := <-sharedDone:
		assert.NilError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("shared dependency waiter hung while db was watched")
	}

	select {
	case err := <-exclusiveDone:
		assert.Assert(t, errdefs.IsConflict(err))
	case <-time.After(2 * time.Second):
		t.Fatal("exclusive waiter hung while db was watched")
	}
}
