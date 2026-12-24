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
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	mobyclient "github.com/moby/moby/client"
	"go.uber.org/mock/gomock"
	"gotest.tools/v3/assert"

	composeapi "github.com/docker/compose/v5/pkg/api"
	composepkg "github.com/docker/compose/v5/pkg/compose"
	"github.com/docker/compose/v5/pkg/mocks"
	"github.com/docker/compose/v5/server/errdefs"
)

func TestProjectMutationLocksAllowIndependentProjectsAndCancellation(t *testing.T) {
	var locks projectMutationLocks
	unlock, err := locks.lock(t.Context(), "demo")
	assert.NilError(t, err)
	otherUnlock, err := locks.lock(t.Context(), "other")
	assert.NilError(t, err)
	otherUnlock()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err = locks.lock(ctx, "DEMO")
	assert.Assert(t, errors.Is(err, context.DeadlineExceeded))
	unlock()
	assert.Equal(t, len(locks.entries), 0)
	unlock, err = locks.lock(t.Context(), "demo")
	assert.NilError(t, err)
	unlock()
}

func TestUpCoordinatesWithSingleContainerStart(t *testing.T) {
	ctrl := gomock.NewController(t)
	backend := mocks.NewMockCompose(ctrl)
	app := newServerApp(serveConfig{rootDir: t.TempDir()}, func(...composepkg.Option) (composeapi.Compose, error) { return backend, nil }, nil)
	project := &types.Project{Name: "demo", Services: types.Services{"web": {Name: "web", Image: "web"}}}
	backend.EXPECT().LoadProject(gomock.Any(), gomock.Any()).Return(project, nil)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	t.Cleanup(finish)
	backend.EXPECT().Up(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, *types.Project, composeapi.UpOptions) error {
		close(entered)
		<-release
		return nil
	})
	done := make(chan error, 1)
	go func() {
		_, err := app.upProject(t.Context(), upRequest{Project: "demo", Path: app.config.rootDir})
		done <- err
	}()
	awaitMutationSignal(t, entered)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err := app.startContainer(ctx, "demo", containerActionRequest{Path: app.config.rootDir, Service: "web"})
	assert.Assert(t, errors.Is(err, context.DeadlineExceeded))
	// An unrelated project's HTTP mutation can acquire its token during /up.
	unlock, err := app.lockProjectMutation(t.Context(), "other")
	assert.NilError(t, err)
	unlock()
	finish()
	assert.NilError(t, <-done)
}

func TestWatchCoordinatesUntilCanceledMutationFinishes(t *testing.T) {
	ctrl := gomock.NewController(t)
	backend := mocks.NewMockCompose(ctrl)
	app := newServerApp(serveConfig{}, func(...composepkg.Option) (composeapi.Compose, error) { return backend, nil }, nil)
	entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	t.Cleanup(func() { finish(); app.stopWatch("demo") })
	backend.EXPECT().Up(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	backend.EXPECT().Watch(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, _ *types.Project, _ composeapi.WatchOptions) error {
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-release
		return ctx.Err()
	})
	project := &types.Project{Name: "demo", Services: types.Services{"web": {Name: "web"}}}
	assert.NilError(t, app.startWatch(project, nil, false, false))
	awaitMutationSignal(t, entered)
	_, err := app.startContainer(t.Context(), "demo", containerActionRequest{Path: "/demo", Service: "web"})
	assert.Assert(t, errdefs.IsConflict(err))
	unlock, err := app.lockProjectMutation(t.Context(), "other")
	assert.NilError(t, err)
	unlock()

	// Stopping the watch waits until the canceled runner exits, and mutations
	// on the project remain blocked with 409 Conflict until shutdown completes.
	stopDone := make(chan bool, 1)
	go func() {
		_, stopped := app.stopWatch("demo")
		stopDone <- stopped
	}()
	awaitMutationSignal(t, canceled)
	select {
	case <-stopDone:
		t.Fatal("stopWatch returned before canceled watch runner finished")
	case <-time.After(20 * time.Millisecond):
	}
	_, err = app.lockProjectMutation(t.Context(), "demo")
	assert.Assert(t, errdefs.IsConflict(err))
	finish()
	assert.Assert(t, <-stopDone)
	unlock, err = app.lockProjectMutation(t.Context(), "demo")
	assert.NilError(t, err)
	unlock()
}

// awaitMutationSignal bounds synchronization failures without timing-based sleeps.
func awaitMutationSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("project mutation did not reach the synchronization point")
	}
}

func TestWholeProjectMutationSerializesWithSingleServiceUp(t *testing.T) {
	f := newMovedFixture(t)
	dir := filepath.Join(f.root, "demo")
	writeComposeFile(t, dir, movedModel)

	entered, release := make(chan struct{}), make(chan struct{})
	f.client.EXPECT().ContainerRemove(gomock.Any(), gomock.Any(), gomock.Any()).Return(mobyclient.ContainerRemoveResult{}, nil).AnyTimes()
	f.backend.EXPECT().Up(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, *types.Project, composeapi.UpOptions) error {
		close(entered)
		<-release
		return nil
	})
	upDone := make(chan error, 1)
	go func() {
		_, err := f.app.upProject(context.WithoutCancel(t.Context()), upRequest{Path: dir, Services: []string{"web"}})
		upDone <- err
	}()
	awaitMutationSignal(t, entered)

	// Whole-project rm (no services) must wait while single-service up web runs.
	rmDone := make(chan error, 1)
	go func() {
		_, err := f.app.rmProject(context.WithoutCancel(t.Context()), "demo", rmRequest{Force: true})
		rmDone <- err
	}()
	select {
	case err := <-rmDone:
		t.Fatalf("whole-project rm completed while single-service up was running: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	// Whole-project pause (no services) must also wait until up web finishes.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, err := f.app.pauseProject(ctx, "demo", projectActionRequest{})
	assert.Assert(t, errors.Is(err, context.DeadlineExceeded))

	close(release)
	assert.NilError(t, <-upDone)
	assert.NilError(t, <-rmDone)
}
