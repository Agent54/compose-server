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
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	containertypes "github.com/moby/moby/api/types/container"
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

const suffixModel = `name: shop${XE_PROJECT_SUFFIX--local}
services:
  web:
    image: test-image
    container_name: ${COMPOSE_PROJECT_NAME}-web
    volumes: [data:/data]
volumes:
  data: {}
`

// jjCheckout marks dir as a jj checkout: the main one of a repository, or an
// additional workspace whose .jj/repo is a pointer file.
func jjCheckout(t *testing.T, dir string, workspace bool) {
	t.Helper()
	repo := filepath.Join(dir, ".jj", "repo")
	if workspace {
		assert.NilError(t, os.MkdirAll(filepath.Dir(repo), 0o755))
		assert.NilError(t, os.WriteFile(repo, []byte("../../main/.jj/repo"), 0o644))
		return
	}
	assert.NilError(t, os.MkdirAll(repo, 0o755))
}

func writeGitOrigin(t *testing.T, gitDir, origin string) {
	t.Helper()
	assert.NilError(t, os.MkdirAll(gitDir, 0o755))
	config := fmt.Sprintf("[remote \"upstream\"]\n\turl = ../other\n[remote \"origin\"]\n\turl = %s\n", origin)
	assert.NilError(t, os.WriteFile(filepath.Join(gitDir, "config"), []byte(config), 0o644))
}

func TestLocalForkSuffixTracksOrigin(t *testing.T) {
	f := newMovedFixture(t)
	main, fork := filepath.Join(t.TempDir(), "main repo"), filepath.Join(f.root, "fork")
	f.app.config.guestStacksPath = "/stacks"
	jjCheckout(t, fork, false)
	gitDir := filepath.Join(fork, ".jj", "repo", "store", "git")
	identity := f.app.identityForDir(fork)
	id := identity.id
	for _, tc := range []struct{ origin, suffix string }{
		{filepath.Join(main, ".git"), "-" + id},
		{(&url.URL{Scheme: "file", Path: filepath.ToSlash(main)}).String(), "-" + id},
		{"../main repo", "-" + id},
		{fork, "-" + id},
		{"/storage/workspaces/main", "-" + id},
		{"/repos/shop.git", "-" + id},
		{"./local:repo", "-" + id},
		{"file://localhost/repos/shop.git", "-" + id},
		{"file://other-host/repos/shop.git", ""},
		{"", ""},
		{"ssh://git@example.org/org/shop.git", ""},
		{"git@example.org:org/shop.git", ""},
		{"https://example.org/org/shop.git", ""},
	} {
		writeGitOrigin(t, gitDir, tc.origin)
		assert.Equal(t, identity.suffix(f.app.checkoutKind(identity)), tc.suffix, tc.origin)
	}
}

func TestProjectIdentityComesFromTheNearestCheckoutBelowTheRoot(t *testing.T) {
	root := t.TempDir()
	main := filepath.Join(root, "shop")
	workspace := filepath.Join(root, "workspaces", "agent-1")
	scratch := filepath.Join(root, "scratch")
	jjCheckout(t, root, false)
	jjCheckout(t, main, false)
	jjCheckout(t, workspace, true)
	for _, dir := range []string{filepath.Join(main, "docker"), filepath.Join(workspace, "docker"), scratch} {
		assert.NilError(t, os.MkdirAll(dir, 0o755))
	}
	var warnings []string
	app := &serverApp{config: serveConfig{rootDir: root}, warnf: func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	}}

	mainIdentity := app.identityForDir(filepath.Join(main, "docker"))
	assert.Assert(t, validProjectID.MatchString(mainIdentity.id), mainIdentity.id)
	assert.Equal(t, mainIdentity.dir, canonicalPath(main))
	assert.Equal(t, app.checkoutKind(mainIdentity), "")
	assert.DeepEqual(t, mainIdentity.env(app.checkoutKind(mainIdentity)), []string{"XE_PROJECT_ID=" + mainIdentity.id, "XE_PROJECT_SUFFIX="})
	// The ID is created once, directly in .jj and never in the shared .jj/repo.
	content, err := os.ReadFile(filepath.Join(main, ".jj", "xe-project-id"))
	assert.NilError(t, err)
	assert.Equal(t, strings.TrimSpace(string(content)), mainIdentity.id)
	_, err = os.Stat(filepath.Join(main, ".jj", "repo", "xe-project-id"))
	assert.Assert(t, os.IsNotExist(err))
	assert.Equal(t, app.identityForDir(main), mainIdentity)

	workspaceIdentity := app.identityForDir(filepath.Join(workspace, "docker"))
	assert.Assert(t, workspaceIdentity.id != "" && workspaceIdentity.id != mainIdentity.id)
	assert.Equal(t, app.checkoutKind(workspaceIdentity), "workspace")
	assert.Equal(t, workspaceIdentity.suffix(app.checkoutKind(workspaceIdentity)), "-"+workspaceIdentity.id)

	// Outside a checkout, and in the serve root itself, projects are plain Compose.
	assert.Equal(t, len(warnings), 0)
	for range 2 {
		assert.Equal(t, app.identityForDir(scratch), projectIdentity{})
	}
	assert.Equal(t, len(warnings), 1)
	assert.Assert(t, strings.Contains(warnings[0], scratch), warnings[0])
	assert.Equal(t, app.identityForDir(root), projectIdentity{})
	_, err = os.Stat(filepath.Join(root, ".jj", "xe-project-id"))
	assert.Assert(t, os.IsNotExist(err))

	// A file the server cannot trust is not replaced.
	assert.NilError(t, os.WriteFile(filepath.Join(main, ".jj", "xe-project-id"), []byte("Not An ID\n"), 0o644))
	assert.Equal(t, app.identityForDir(main), projectIdentity{})
}

func TestComposeFilesOwnTheirNames(t *testing.T) {
	f := newMovedFixture(t)
	main := filepath.Join(f.root, "shop")
	workspace := filepath.Join(f.root, "workspaces", "agent-1")
	scratch := filepath.Join(f.root, "scratch")
	jjCheckout(t, main, false)
	jjCheckout(t, workspace, true)
	for _, dir := range []string{main, workspace, scratch} {
		writeComposeFile(t, dir, suffixModel)
	}
	workspaceID := f.app.identityForDir(workspace).id
	for _, tc := range []struct{ dir, name, id string }{
		{main, "shop", f.app.identityForDir(main).id},
		{workspace, "shop-" + workspaceID, workspaceID},
		{scratch, "shop", ""},
	} {
		project, err := f.app.loadProjectWithBackend(t.Context(), f.backend, tc.dir)
		assert.NilError(t, err)
		assert.Equal(t, project.Name, tc.name)
		assert.Equal(t, project.Services["web"].ContainerName, tc.name+"-web")
		assert.Equal(t, project.Volumes["data"].Name, tc.name+"_data")
		assert.Equal(t, project.Services["web"].CustomLabels[projectIDLabel], tc.id)
		assert.Equal(t, project.Services["web"].CustomLabels[composeapi.ProjectLabel], tc.name)
	}
}

func TestProjectNameBelongsToOneCheckoutAndDirectory(t *testing.T) {
	const otherID = "0ther1d0"
	for _, tc := range []struct {
		name string
		// container describes the existing container relative to the project.
		container func(f *movedFixture, projectDir, projectID string) containertypes.Summary
		conflict  string
	}{
		{"unlabelled in same directory", func(_ *movedFixture, dir, _ string) containertypes.Summary {
			return serviceSummary(dir, "web", "1")
		}, ""},
		{"unlabelled with directory gone", func(f *movedFixture, _, _ string) containertypes.Summary {
			return serviceSummary(filepath.Join(f.root, "old"), "web", "1")
		}, ""},
		{"unlabelled in another existing directory", func(f *movedFixture, _, _ string) containertypes.Summary {
			return serviceSummary(filepath.Join(f.root, "copy"), "web", "1")
		}, "another directory"},
		{"same ID with directory gone", func(f *movedFixture, _, id string) containertypes.Summary {
			ctr := serviceSummary(filepath.Join(f.root, "old"), "web", "1")
			ctr.Labels[projectIDLabel] = id
			return ctr
		}, ""},
		{"same ID in copied directory", func(f *movedFixture, _, id string) containertypes.Summary {
			ctr := serviceSummary(filepath.Join(f.root, "copy"), "web", "1")
			ctr.Labels[projectIDLabel] = id
			return ctr
		}, "another directory"},
		{"other ID in another directory", func(f *movedFixture, _, _ string) containertypes.Summary {
			ctr := serviceSummary(filepath.Join(f.root, "copy"), "web", "1")
			ctr.Labels[projectIDLabel] = otherID
			return ctr
		}, "another checkout"},
		{"other ID with directory gone", func(f *movedFixture, _, _ string) containertypes.Summary {
			ctr := serviceSummary(filepath.Join(f.root, "old"), "web", "1")
			ctr.Labels[projectIDLabel] = otherID
			return ctr
		}, "another checkout"},
		{"other ID in same directory", func(_ *movedFixture, dir, _ string) containertypes.Summary {
			ctr := serviceSummary(dir, "web", "1")
			ctr.Labels[projectIDLabel] = otherID
			return ctr
		}, "write the old ID back"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMovedFixture(t)
			dir := filepath.Join(f.root, "demo")
			jjCheckout(t, dir, false)
			writeComposeFile(t, dir, movedModel)
			writeComposeFile(t, filepath.Join(f.root, "copy"), "name: copy\nservices: {}\n")
			f.containers = []containertypes.Summary{tc.container(f, dir, f.app.identityForDir(dir).id)}
			if tc.conflict == "" {
				f.backend.EXPECT().Up(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			}
			// Nothing runs on a conflict: an unexpected Up call fails the test.
			_, err := f.app.upProject(t.Context(), upRequest{Path: dir})
			if tc.conflict == "" {
				assert.NilError(t, err)
				return
			}
			assert.Assert(t, errdefs.IsConflict(err), "%v", err)
			assert.ErrorContains(t, err, tc.conflict)
			if strings.Contains(tc.conflict, "old ID") {
				assert.ErrorContains(t, err, otherID)
				assert.ErrorContains(t, err, filepath.Join(".jj", "xe-project-id"))
			}
		})
	}

	// A directory without a project ID cannot take over labelled containers.
	f := newMovedFixture(t)
	dir := filepath.Join(f.root, "demo")
	writeComposeFile(t, dir, movedModel)
	labelled := serviceSummary(filepath.Join(f.root, "old"), "web", "1")
	labelled.Labels[projectIDLabel] = otherID
	f.containers = []containertypes.Summary{labelled}
	_, err := f.app.upProject(t.Context(), upRequest{Path: dir, Watch: true})
	assert.Assert(t, errdefs.IsConflict(err), "%v", err)
}

func TestNamedVolumeOfAnotherProjectIsRefused(t *testing.T) {
	const model = "name: demo\nservices:\n  web:\n    image: test-image\n    volumes: [data:/data, cache:/cache]\nvolumes:\n  data:\n    name: pgdata\n  cache: {}\n"
	for _, tc := range []struct {
		name     string
		inspect  func() (mobyclient.VolumeInspectResult, error)
		conflict bool
	}{
		{"not created yet", func() (mobyclient.VolumeInspectResult, error) {
			return mobyclient.VolumeInspectResult{}, errdefs.NotFound(fmt.Errorf("no such volume"))
		}, false},
		{"created by this project", func() (mobyclient.VolumeInspectResult, error) {
			return mobyclient.VolumeInspectResult{Volume: volumetypes.Volume{Name: "pgdata", Labels: map[string]string{composeapi.ProjectLabel: "demo"}}}, nil
		}, false},
		{"created outside Compose", func() (mobyclient.VolumeInspectResult, error) {
			return mobyclient.VolumeInspectResult{Volume: volumetypes.Volume{Name: "pgdata"}}, nil
		}, false},
		{"created by another project", func() (mobyclient.VolumeInspectResult, error) {
			return mobyclient.VolumeInspectResult{Volume: volumetypes.Volume{Name: "pgdata", Labels: map[string]string{composeapi.ProjectLabel: "demo-4f2a91c7"}}}, nil
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMovedFixture(t)
			dir := filepath.Join(f.root, "demo")
			writeComposeFile(t, dir, model)
			f.containers = []containertypes.Summary{serviceSummary(dir, "web", "1")}
			// Only the explicitly named volume is looked up.
			f.client.EXPECT().VolumeInspect(gomock.Any(), "pgdata", gomock.Any()).DoAndReturn(func(context.Context, string, mobyclient.VolumeInspectOptions) (mobyclient.VolumeInspectResult, error) {
				return tc.inspect()
			})
			if !tc.conflict {
				f.backend.EXPECT().Up(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			}
			_, err := f.app.upProject(t.Context(), upRequest{Path: dir})
			if !tc.conflict {
				assert.NilError(t, err)
				return
			}
			assert.Assert(t, errdefs.IsConflict(err), "%v", err)
			assert.ErrorContains(t, err, `"demo-4f2a91c7"`)
		})
	}
}

func TestListShowsDuplicateProjectNamesOnce(t *testing.T) {
	f := newMovedFixture(t)
	first, second := filepath.Join(f.root, "a"), filepath.Join(f.root, "b")
	for _, dir := range []string{first, second} {
		jjCheckout(t, dir, false)
		writeComposeFile(t, dir, movedModel)
	}
	// The directory that created the containers is the one listed.
	f.backend.EXPECT().List(gomock.Any(), gomock.Any()).Return([]composeapi.Stack{
		{Name: "demo", Status: "running(1)", ConfigFiles: filepath.Join(second, "compose.yaml")},
	}, nil)
	stacks, err := f.app.listStacks(t.Context(), composeapi.ListOptions{})
	assert.NilError(t, err)
	assert.Equal(t, len(stacks), 1)
	assert.Equal(t, stacks[0].ConfigFiles, filepath.Join(second, "compose.yaml"))
	assert.Assert(t, strings.Contains(stacks[0].Reason, first) && strings.Contains(stacks[0].Reason, second), stacks[0].Reason)
	assert.Assert(t, strings.Contains(stacks[0].Reason, "name: demo-${XE_PROJECT_ID:-local}"), stacks[0].Reason)
}

func TestSharedNameRecommendation(t *testing.T) {
	for _, tc := range []struct {
		name, origin, expression string
		keepMain                 bool
	}{
		{"local fork", "../main", "demo${XE_PROJECT_SUFFIX--local}", true},
		{"peer clones", "https://example.org/org/shop.git", "demo-${XE_PROJECT_ID:-local}", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMovedFixture(t)
			main, fork, workspace := filepath.Join(f.root, "main"), filepath.Join(f.root, "fork"), filepath.Join(f.root, "workspace")
			dirs := []string{main, fork, workspace}
			for _, dir := range dirs {
				jjCheckout(t, dir, dir == workspace)
				writeComposeFile(t, dir, movedModel)
			}
			writeGitOrigin(t, filepath.Join(main, ".git"), "https://example.org/org/shop.git")
			writeGitOrigin(t, filepath.Join(fork, ".git"), tc.origin)
			f.backend.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil).Times(2)
			stacks, err := f.app.listStacks(t.Context(), composeapi.ListOptions{})
			assert.NilError(t, err)
			assert.Equal(t, len(stacks), 1)
			want := "name: " + tc.expression
			assert.Assert(t, strings.Contains(stacks[0].Reason, want), stacks[0].Reason)
			_, err = f.app.findProjectByName(t.Context(), f.backend, "demo")
			assert.ErrorContains(t, err, want)

			// Apply exactly the same edit to every copy, as a merge would.
			for _, dir := range dirs {
				writeComposeFile(t, dir, strings.Replace(movedModel, "name: demo", want, 1))
			}
			stacks, err = f.app.listStacks(t.Context(), composeapi.ListOptions{})
			assert.NilError(t, err)
			assert.Equal(t, len(stacks), len(dirs))
			for _, dir := range dirs {
				name := "demo-" + f.app.identityForDir(dir).id
				if dir == main && tc.keepMain {
					name = "demo"
				}
				project, err := f.app.loadProjectWithBackend(t.Context(), f.backend, dir)
				assert.NilError(t, err)
				assert.Equal(t, project.Name, name)
			}
		})
	}
}

func TestCopyCannotStopTheOwnersContainers(t *testing.T) {
	f := newMovedFixture(t)
	owner, duplicate := filepath.Join(f.root, "a"), filepath.Join(f.root, "b")
	for _, dir := range []string{owner, duplicate} {
		writeComposeFile(t, dir, movedModel)
	}
	f.containers = []containertypes.Summary{serviceSummary(owner, "web", "1")}
	for _, action := range []func(context.Context, string, projectActionRequest) (actionResponse, error){f.app.stopProject, f.app.downProject, f.app.restartProject} {
		_, err := action(t.Context(), "demo", projectActionRequest{Path: duplicate})
		assert.Assert(t, errdefs.IsConflict(err), "%v", err)
	}
	// The owner's path and the project name both still reach the containers.
	f.backend.EXPECT().Stop(gomock.Any(), "demo", gomock.Any()).Return(nil).Times(2)
	for _, path := range []string{owner, ""} {
		_, err := f.app.stopProject(t.Context(), "demo", projectActionRequest{Path: path})
		assert.NilError(t, err)
	}
}

func TestListProjectGroups(t *testing.T) {
	f := newMovedFixture(t)
	main := filepath.Join(f.root, "shop")
	workspace := filepath.Join(f.root, "workspaces", "agent-1")
	jjCheckout(t, main, false)
	jjCheckout(t, workspace, true)
	writeComposeFile(t, main, suffixModel)
	writeComposeFile(t, workspace, suffixModel)
	fork := filepath.Join(f.root, "fork")
	jjCheckout(t, fork, false)
	writeGitOrigin(t, filepath.Join(fork, ".git"), main)
	writeComposeFile(t, fork, movedModel)
	plain := filepath.Join(f.root, "plain")
	writeComposeFile(t, plain, "services:\n  web:\n    image: app-${XE_PROJECT_ID}\n")
	override := filepath.Join(f.root, "override")
	writeComposeFile(t, override, suffixModel)
	assert.NilError(t, os.WriteFile(filepath.Join(override, "compose.override.yaml"), []byte("name: other-${BRANCH:-local}\n"), 0o644))
	t.Setenv("BRANCH", "test")
	f.backend.EXPECT().List(gomock.Any(), gomock.Any()).Return([]composeapi.Stack{
		{ID: "shop", Name: "shop", ConfigFiles: filepath.Join(main, "compose.yaml"), Status: "running(1)"},
		{ID: "demo", Name: "demo", ConfigFiles: filepath.Join(fork, "compose.yaml"), Status: "running(1)"},
	}, nil)
	stacks, err := f.app.listStacks(t.Context(), composeapi.ListOptions{All: true})
	assert.NilError(t, err)
	groups := map[string]string{}
	kinds := map[string]string{}
	for _, stack := range stacks {
		groups[stack.Name] = stack.Group
		if stack.CheckoutKind != "" {
			kinds[stack.Name] = stack.CheckoutKind
		}
	}
	workspaceName := "shop-" + f.app.identityForDir(workspace).id
	assert.DeepEqual(t, kinds, map[string]string{"demo": "fork", workspaceName: "workspace"})
	assert.DeepEqual(t, groups, map[string]string{
		"plain": "", "other-test": "other", "shop": "shop", workspaceName: "shop", "demo": "",
	})
}

func TestExplicitProjectNameDoesNotInheritTemplateGroup(t *testing.T) {
	t.Setenv("COMPOSE_PROJECT_NAME", "pinned")
	f := newMovedFixture(t)
	writeComposeFile(t, filepath.Join(f.root, "shop"), suffixModel)
	f.backend.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil)
	stacks, err := f.app.listStacks(t.Context(), composeapi.ListOptions{All: true})
	assert.NilError(t, err)
	assert.Equal(t, len(stacks), 1)
	assert.Equal(t, stacks[0].Name, "pinned")
	assert.Equal(t, stacks[0].Group, "")
}

func TestDotEnvProjectNameDoesNotInheritTemplateGroup(t *testing.T) {
	f := newMovedFixture(t)
	dir := filepath.Join(f.root, "shop")
	writeComposeFile(t, dir, suffixModel)
	assert.NilError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("COMPOSE_PROJECT_NAME=pinned\n"), 0o644))
	f.backend.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil)
	stacks, err := f.app.listStacks(t.Context(), composeapi.ListOptions{All: true})
	assert.NilError(t, err)
	assert.Equal(t, len(stacks), 1)
	assert.Equal(t, stacks[0].Name, "pinned")
	assert.Equal(t, stacks[0].Group, "")
}

func TestGroupUsesLastDeclaredNameAcrossFilesAndDocuments(t *testing.T) {
	dir := t.TempDir()
	writeComposeFile(t, dir, suffixModel)
	override := filepath.Join(dir, "compose.override.yaml")
	files := []string{filepath.Join(dir, "compose.yaml"), override}
	assert.NilError(t, os.WriteFile(override, []byte("services:\n  web:\n    image: app:${TAG}\n"), 0o644))
	assert.Equal(t, groupFromComposeFiles(files), "shop")
	assert.NilError(t, os.WriteFile(override, []byte("name: prefix-${ID}\n---\nname: fixed\n"), 0o644))
	assert.Equal(t, groupFromComposeFiles(files), "")
}

func TestProjectGroupUsesOnlyLiteralNameParts(t *testing.T) {
	for name, want := range map[string]string{
		"darc${XE_PROJECT_ID}": "darc", "darc-${BRANCH:-${DEFAULT:-local}}": "darc",
		"api_$BRANCH": "api", "demo-${ENV}-web": "demo--web", "svc${A:-a}-api${B:-b}": "svc-api",
		"plain": "", "demo$$BRANCH": "", "${NAME}": "", "darc3219cedb": "",
	} {
		assert.Equal(t, projectGroup(name), want, name)
	}
}

func TestWorkspaceCopiesRunSideBySide(t *testing.T) {
	f := newMovedFixture(t)
	main := filepath.Join(f.root, "shop")
	workspace := filepath.Join(f.root, "workspaces", "agent-1")
	jjCheckout(t, main, false)
	jjCheckout(t, workspace, true)
	for _, dir := range []string{main, workspace} {
		writeComposeFile(t, dir, suffixModel)
	}
	f.containers = nil
	f.client.EXPECT().ContainerInspect(gomock.Any(), gomock.Any(), gomock.Any()).Return(
		mobyclient.ContainerInspectResult{}, errdefs.NotFound(fmt.Errorf("no such container")),
	).AnyTimes()
	var started []string
	f.backend.EXPECT().Up(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, project *types.Project, _ composeapi.UpOptions) error {
		started = append(started, project.Name)
		return nil
	}).Times(2)
	for _, dir := range []string{main, workspace} {
		_, err := f.app.upProject(t.Context(), upRequest{Path: dir})
		assert.NilError(t, err)
	}
	assert.DeepEqual(t, started, []string{"shop", "shop-" + f.app.identityForDir(workspace).id})

	// The ID label is not part of the service configuration, so adding it to an
	// existing project does not recreate its containers.
	project, err := f.app.loadProjectWithBackend(t.Context(), f.backend, main)
	assert.NilError(t, err)
	labelled := project.Services["web"]
	assert.Assert(t, labelled.CustomLabels[projectIDLabel] != "")
	got, err := composepkg.ServiceHash(labelled)
	assert.NilError(t, err)
	unlabelled := labelled
	unlabelled.CustomLabels = maps.Clone(labelled.CustomLabels)
	delete(unlabelled.CustomLabels, projectIDLabel)
	want, err := composepkg.ServiceHash(unlabelled)
	assert.NilError(t, err)
	assert.Equal(t, got, want)
}

func TestCopyCannotRemoveOwnersContainersOrStopWatches(t *testing.T) {
	f := newMovedFixture(t)
	owner, duplicate := filepath.Join(f.root, "owner"), filepath.Join(f.root, "duplicate")
	for _, dir := range []string{owner, duplicate} {
		writeComposeFile(t, dir, movedModel)
	}
	f.containers = []containertypes.Summary{serviceSummary(owner, "web", "1")}

	watchCtx, cancelWatch := context.WithCancel(t.Context())
	defer cancelWatch()
	assert.NilError(t, f.app.watches.start(watchTarget{
		project: "demo", services: []string{"web"}, covered: []string{"web"},
	}, func(ctx context.Context, _ composeapi.LogConsumer) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-watchCtx.Done():
			return watchCtx.Err()
		}
	}))
	defer f.app.watches.stopAll()

	// Project-wide ownership must reject both full removal and removal of a
	// service that has no container yet, without stopping the owner's watch.
	for _, services := range [][]string{nil, {"worker"}} {
		_, err := f.app.removeProjectContainers(t.Context(), "demo", rmRequest{Path: duplicate, Services: services, Stop: true, Force: true})
		assert.Assert(t, errdefs.IsConflict(err), "services=%v err=%v", services, err)
		assert.DeepEqual(t, f.app.watches.projectStates()["demo"].services, []string{"web"})
	}
}

func TestContainerMutationsRejectAnotherCheckout(t *testing.T) {
	f := newMovedFixture(t)
	owner, duplicate := filepath.Join(f.root, "owner"), filepath.Join(f.root, "duplicate")
	writeComposeFile(t, owner, movedModel)
	writeComposeFile(t, duplicate, movedModel)
	f.containers = []containertypes.Summary{serviceSummary(owner, "web", "1")}

	_, err := f.app.execInContainer(t.Context(), "demo", containerExecRequest{Path: duplicate, Service: "web", Command: []string{"true"}})
	assert.Assert(t, errdefs.IsConflict(err), "exec: %v", err)
	_, err = f.app.killContainerProcess(t.Context(), "demo", processKillRequest{Path: duplicate, Service: "web", PID: 42})
	assert.Assert(t, errdefs.IsConflict(err), "kill: %v", err)
	_, err = f.app.commitProject(t.Context(), "demo", commitRequest{Path: duplicate, Service: "web"})
	assert.Assert(t, errdefs.IsConflict(err), "commit: %v", err)
}

func TestMovedOrDeletedJJProjectRemainsManageableByOldDirPath(t *testing.T) {
	f := newMovedFixture(t)
	f.app.config.guestStacksPath = "/stacks"
	oldDir := filepath.Join(f.root, "my-app")
	writeComposeFile(t, oldDir, movedModel)
	assert.NilError(t, os.MkdirAll(filepath.Join(oldDir, ".jj"), 0o755))
	id := f.app.identityForDir(oldDir).id
	assert.Assert(t, id != "")

	ctr := serviceSummary(oldDir, "web", "1")
	ctr.Labels[projectIDLabel] = id
	f.containers = []containertypes.Summary{ctr}

	// Deleting compose.yaml while the owner directory still exists must not 404
	// under guestStacksPath.
	assert.NilError(t, os.Remove(filepath.Join(oldDir, "compose.yaml")))
	assert.NilError(t, f.app.checkPathOwnership("demo", oldDir, f.containers))

	// Removing the whole directory must not fall back to checking the parent
	// stacks folder and falsely report a 409 conflict.
	assert.NilError(t, os.RemoveAll(oldDir))
	assert.NilError(t, f.app.checkPathOwnership("demo", oldDir, f.containers))
}

func TestBrokenYAMLInDuplicateDirCannotBypassOwnership(t *testing.T) {
	f := newMovedFixture(t)
	owner, duplicate := filepath.Join(f.root, "owner"), filepath.Join(f.root, "duplicate")
	writeComposeFile(t, owner, movedModel)
	writeComposeFile(t, duplicate, "name: demo\nservices: [broken yaml\n")
	f.containers = []containertypes.Summary{serviceSummary(owner, "web", "1")}

	for _, action := range []func(context.Context, string, projectActionRequest) (actionResponse, error){
		f.app.stopProject, f.app.downProject,
	} {
		_, err := action(t.Context(), "demo", projectActionRequest{Path: duplicate})
		assert.Assert(t, errdefs.IsConflict(err), "%v", err)
	}
}

func TestReadOrCreateProjectIDConcurrentAtomic(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".jj")
	assert.NilError(t, os.MkdirAll(dir, 0o755))
	idPath := filepath.Join(dir, projectIDFile)

	const workers = 16
	results := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = readOrCreateProjectID(idPath)
		}(i)
	}
	close(start)
	wg.Wait()

	for i := range workers {
		assert.NilError(t, errs[i], "worker %d", i)
		assert.Assert(t, validProjectID.MatchString(results[i]), "worker %d: %q", i, results[i])
		assert.Equal(t, results[i], results[0])
	}
}

func TestExplicitNetworkAndContainerNameOfAnotherProjectAreRefused(t *testing.T) {
	f := newMovedFixture(t)
	dir := filepath.Join(f.root, "demo")
	writeComposeFile(t, dir, `name: demo
services:
  web:
    image: test-image
    container_name: shared-web
    networks: [backend]
networks:
  backend:
    name: shared-net
`)
	f.containers = nil

	// Network owned by another project is refused.
	f.client.EXPECT().NetworkInspect(gomock.Any(), "shared-net", gomock.Any()).Return(
		mobyclient.NetworkInspectResult{
			Network: networktypes.Inspect{
				Network: networktypes.Network{Name: "shared-net", Labels: map[string]string{composeapi.ProjectLabel: "other"}},
			},
		}, nil,
	)
	_, err := f.app.upProject(t.Context(), upRequest{Path: dir})
	assert.Assert(t, errdefs.IsConflict(err), "%v", err)
	assert.ErrorContains(t, err, `network "shared-net"`)

	// Network free, container_name owned by another project is refused.
	f.client.EXPECT().NetworkInspect(gomock.Any(), "shared-net", gomock.Any()).Return(
		mobyclient.NetworkInspectResult{}, errdefs.NotFound(fmt.Errorf("no such network")),
	)
	f.client.EXPECT().ContainerInspect(gomock.Any(), "shared-web", gomock.Any()).Return(
		mobyclient.ContainerInspectResult{
			Container: containertypes.InspectResponse{
				Config: &containertypes.Config{Labels: map[string]string{composeapi.ProjectLabel: "other"}},
			},
		}, nil,
	)
	_, err = f.app.upProject(t.Context(), upRequest{Path: dir})
	assert.Assert(t, errdefs.IsConflict(err), "%v", err)
	assert.ErrorContains(t, err, `container_name "shared-web"`)
}

func TestConcurrentInitialServiceUpEstablishesOwnershipAtomically(t *testing.T) {
	f := newMovedFixture(t)
	copyA := filepath.Join(f.root, "copy-a")
	copyB := filepath.Join(f.root, "copy-b")
	model := "name: shop\nservices:\n  web:\n    image: test-image\n  db:\n    image: test-image\n"
	writeComposeFile(t, copyA, model)
	writeComposeFile(t, copyB, model)

	ctrl := gomock.NewController(t)
	client := mocks.NewMockAPIClient(ctrl)
	var (
		mu         sync.Mutex
		containers []containertypes.Summary
		arrived    int
	)
	bothShared := make(chan struct{})
	client.EXPECT().ContainerList(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, options mobyclient.ContainerListOptions) (mobyclient.ContainerListResult, error) {
			mu.Lock()
			arrived++
			if arrived == 2 {
				close(bothShared)
			}
			snapshot := append([]containertypes.Summary(nil), containers...)
			waitForBoth := arrived <= 2
			mu.Unlock()
			if waitForBoth {
				// Synchronize both callers inside their initial shared-lock check so
				// both observe zero containers and must contend for the exclusive lock.
				<-bothShared
			}
			return mobyclient.ContainerListResult{Items: filterContainersByLabels(snapshot, options.Filters)}, nil
		},
	).AnyTimes()
	f.app.stats = func() (statsRuntime, error) { return statsRuntime{client: client}, nil }

	f.backend.EXPECT().Up(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, project *types.Project, options composeapi.UpOptions) error {
			mu.Lock()
			for _, svc := range options.Create.Services {
				ctr := serviceSummary(project.WorkingDir, svc, "1")
				ctr.Labels[composeapi.ProjectLabel] = project.Name
				containers = append(containers, ctr)
			}
			mu.Unlock()
			return nil
		},
	).Times(1)

	errA := make(chan error, 1)
	errB := make(chan error, 1)
	go func() {
		_, err := f.app.upProject(context.WithoutCancel(t.Context()), upRequest{Path: copyA, Services: []string{"web"}})
		errA <- err
	}()
	go func() {
		_, err := f.app.upProject(context.WithoutCancel(t.Context()), upRequest{Path: copyB, Services: []string{"db"}})
		errB <- err
	}()

	results := []error{<-errA, <-errB}
	var succeeded, conflicted int
	for _, err := range results {
		switch {
		case err == nil:
			succeeded++
		case errdefs.IsConflict(err):
			conflicted++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	assert.Equal(t, succeeded, 1)
	assert.Equal(t, conflicted, 1)
}

func TestListStacksPreservesOwnerDirectoryWhenOwnerHasInvalidYAML(t *testing.T) {
	f := newMovedFixture(t)
	ownerDir := filepath.Join(f.root, "checkout-a")
	otherDir := filepath.Join(f.root, "checkout-b")
	// Owner has temporarily invalid Compose YAML while still owning running containers.
	writeComposeFile(t, ownerDir, "name: shop\nservices: [invalid\n")
	writeComposeFile(t, otherDir, "name: shop\nservices:\n  web:\n    image: alpine\n")

	ownerFile := filepath.Join(ownerDir, "compose.yaml")
	f.backend.EXPECT().List(gomock.Any(), gomock.Any()).Return([]composeapi.Stack{{
		Name:        "shop",
		Status:      "running(1)",
		ConfigFiles: ownerFile,
	}}, nil)

	stacks, err := f.app.listStacks(t.Context(), composeapi.ListOptions{All: true})
	assert.NilError(t, err)
	assert.Equal(t, len(stacks), 1)
	assert.Equal(t, stacks[0].Name, "shop")
	assert.Equal(t, stacks[0].Status, "running(1)")
	assert.Equal(t, stacks[0].ConfigFiles, ownerFile)
	assert.Assert(t, strings.Contains(stacks[0].Reason, "declared by more than one directory"))
	assert.Assert(t, strings.Contains(stacks[0].Reason, otherDir))
	assert.Assert(t, strings.Contains(stacks[0].Reason, "yaml"), "expected owner YAML error in Reason: %q", stacks[0].Reason)
}

func TestStartContainerByIDEnforcesCheckoutOwnership(t *testing.T) {
	f := newMovedFixture(t)
	ownerDir := filepath.Join(f.root, "owner")
	otherDir := filepath.Join(f.root, "other")
	writeComposeFile(t, ownerDir, movedModel)
	writeComposeFile(t, otherDir, movedModel)

	jjCheckout(t, ownerDir, false)
	jjCheckout(t, otherDir, true)
	ctr := serviceSummary(ownerDir, "web", "1")
	ctr.ID = "web-1-id"
	ctr.Labels[projectIDLabel] = f.app.identityForDir(ownerDir).id

	ctrl := gomock.NewController(t)
	client := mocks.NewMockAPIClient(ctrl)
	client.EXPECT().ContainerList(gomock.Any(), gomock.Any()).Return(
		mobyclient.ContainerListResult{Items: []containertypes.Summary{ctr}}, nil,
	).AnyTimes()
	f.app.stats = func() (statsRuntime, error) { return statsRuntime{client: client}, nil }

	// A different checkout declaring the same project name must not start the owner's container.
	_, err := f.app.startContainer(t.Context(), "demo", containerActionRequest{
		Path:      filepath.Join(otherDir, "compose.yaml"),
		Container: ctr.ID,
	})
	assert.Assert(t, errdefs.IsConflict(err), "expected conflict from non-owning checkout, got %v", err)

	// The owning checkout can start its own container by ID.
	client.EXPECT().ContainerStart(gomock.Any(), ctr.ID, gomock.Any()).Return(mobyclient.ContainerStartResult{}, nil).Times(2)
	_, err = f.app.startContainer(t.Context(), "demo", containerActionRequest{
		Path:      filepath.Join(ownerDir, "compose.yaml"),
		Container: ctr.ID,
	})
	assert.NilError(t, err)

	// When the project's Compose files are genuinely missing, the container remains startable.
	assert.NilError(t, os.RemoveAll(ownerDir))
	assert.NilError(t, os.RemoveAll(otherDir))
	resp, err := f.app.startContainer(t.Context(), "demo", containerActionRequest{
		Path:      filepath.Join(ownerDir, "compose.yaml"),
		Container: ctr.ID,
	})
	assert.NilError(t, err)
	assert.Assert(t, resp.Moved != nil)
}

func TestStoppedDependencyTakesExclusiveLock(t *testing.T) {
	f := newMovedFixture(t)
	dir := filepath.Join(f.root, "demo")
	project := &types.Project{
		Name:       "demo",
		WorkingDir: dir,
		Services: types.Services{
			"web": {Name: "web", Image: "alpine", DependsOn: types.DependsOnConfig{"db": {Condition: types.ServiceConditionStarted}}},
			"db":  {Name: "db", Image: "alpine"},
		},
	}

	db1 := serviceSummary(dir, "db", "1")
	db1.State = containertypes.StateRunning
	db2 := serviceSummary(dir, "db", "2")
	db2.State = containertypes.StateExited

	for _, tc := range []struct {
		name       string
		containers []containertypes.Summary
		wantShared bool
	}{
		{name: "missing", containers: nil, wantShared: false},
		{name: "exited", containers: []containertypes.Summary{db2}, wantShared: false},
		{name: "mixed running and exited", containers: []containertypes.Summary{db1, db2}, wantShared: false},
		{name: "all running", containers: []containertypes.Summary{db1}, wantShared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := mocks.NewMockAPIClient(ctrl)
			client.EXPECT().ContainerList(gomock.Any(), gomock.Any()).Return(
				mobyclient.ContainerListResult{Items: tc.containers}, nil,
			)
			f.app.stats = func() (statsRuntime, error) { return statsRuntime{client: client}, nil }

			reqs, err := f.app.serviceDependencyLockRequests(t.Context(), project, []string{"web"}, true)
			assert.NilError(t, err)
			idx := slices.IndexFunc(reqs, func(req lockRequest) bool { return req.key == "demo/db" })
			assert.Assert(t, idx >= 0, "expected demo/db lock request, got %v", reqs)
			assert.Equal(t, reqs[idx].shared, tc.wantShared)
		})
	}
}

func TestStartRechecksRunningDependencyUnderLock(t *testing.T) {
	f := newMovedFixture(t)
	dir := filepath.Join(f.root, "demo")
	writeComposeFile(t, dir, watchModel)
	db := serviceSummary(dir, "db", "1")
	db.State = containertypes.StateRunning
	stopped := db
	stopped.State = containertypes.StateExited

	client := mocks.NewMockAPIClient(gomock.NewController(t))
	f.app.stats = func() (statsRuntime, error) { return statsRuntime{client: client}, nil }
	// Resolution and lock selection see a running db. A concurrent stop
	// finishes before the server acquires the shared dependency lock.
	before := client.EXPECT().ContainerList(gomock.Any(), gomock.Any()).Return(
		mobyclient.ContainerListResult{Items: []containertypes.Summary{db}}, nil,
	).Times(2)
	client.EXPECT().ContainerList(gomock.Any(), gomock.Any()).Return(
		mobyclient.ContainerListResult{Items: []containertypes.Summary{stopped}}, nil,
	).After(before).AnyTimes()

	f.backend.EXPECT().Start(gomock.Any(), "demo", gomock.Any()).DoAndReturn(
		func(context.Context, string, composeapi.StartOptions) error {
			locks := &f.app.mutations
			locks.mu.Lock()
			defer locks.mu.Unlock()
			entry := locks.entries["demo/db"]
			assert.Assert(t, entry != nil && entry.writers == 1, "starting db requires its exclusive lock")
			return nil
		},
	)
	_, err := f.app.startProject(t.Context(), "demo", projectActionRequest{Path: dir, Services: []string{"web"}})
	assert.NilError(t, err)
}

func waitForExclusiveLockWaiter(t *testing.T, locks *projectMutationLocks, key string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		locks.mu.Lock()
		entry := locks.entries[key]
		waiting := entry != nil && entry.writers == 1 && slices.ContainsFunc(entry.waiters, func(w *lockWaiter) bool { return !w.shared })
		locks.mu.Unlock()
		if waiting {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("timed out waiting for exclusive contention on lock %q", key)
}

func TestStaleSharedDependencyLockReacquiresExclusivelyWhenDependencyRemoved(t *testing.T) {
	f := newMovedFixture(t)
	dir := filepath.Join(f.root, "demo")
	writeComposeFile(t, dir, `name: demo
services:
  web:
    image: alpine
    depends_on: [db]
  api:
    image: alpine
    depends_on: [db]
  db:
    image: alpine
  other:
    image: alpine
`)
	ownerID := f.app.identityForDir(dir).id
	otherCtr := serviceSummary(dir, "other", "1")
	otherCtr.State = containertypes.StateRunning
	otherCtr.Labels[projectIDLabel] = ownerID
	dbCtr := serviceSummary(dir, "db", "1")
	dbCtr.State = containertypes.StateRunning
	dbCtr.Labels[projectIDLabel] = ownerID

	var (
		mu         sync.Mutex
		containers = []containertypes.Summary{otherCtr, dbCtr}
		preLookups int
	)
	bothSawDB := make(chan struct{})

	// Hold an exclusive lock on demo/db to simulate a concurrent `rm db`.
	releaseRM, err := f.app.mutations.lock(t.Context(), "demo/db")
	assert.NilError(t, err)

	ctrl := gomock.NewController(t)
	client := mocks.NewMockAPIClient(ctrl)
	client.EXPECT().ContainerList(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, options mobyclient.ContainerListOptions) (mobyclient.ContainerListResult, error) {
			mu.Lock()
			snapshot := slices.Clone(containers)
			// The first two lookups come from serviceDependencyLockRequests of web and api
			// before acquiring locks; both see running db and classify demo/db as shared.
			if preLookups < 2 {
				preLookups++
				if preLookups == 2 {
					close(bothSawDB)
				}
			}
			mu.Unlock()
			return mobyclient.ContainerListResult{Items: filterContainersByLabels(snapshot, options.Filters)}, nil
		},
	).AnyTimes()
	f.app.stats = func() (statsRuntime, error) { return statsRuntime{client: client}, nil }

	var (
		activeUp   int
		maxOverlap int
		upMu       sync.Mutex
	)
	firstInUp := make(chan struct{})
	releaseFirstUp := make(chan struct{})
	f.backend.EXPECT().Up(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ *types.Project, options composeapi.UpOptions) error {
			upMu.Lock()
			activeUp++
			if activeUp > maxOverlap {
				maxOverlap = activeUp
			}
			mu.Lock()
			first := activeUp == 1 && len(containers) == 1
			mu.Unlock()
			upMu.Unlock()

			if first {
				close(firstInUp)
				<-releaseFirstUp
				// First up creates and starts db so subsequent callers see it running.
				mu.Lock()
				containers = append(containers, dbCtr)
				mu.Unlock()
			}

			upMu.Lock()
			activeUp--
			upMu.Unlock()
			return nil
		},
	).Times(2)

	errWeb := make(chan error, 1)
	errAPI := make(chan error, 1)
	go func() {
		_, err := f.app.upProject(context.WithoutCancel(t.Context()), upRequest{Path: dir, Services: []string{"web"}})
		errWeb <- err
	}()
	go func() {
		_, err := f.app.upProject(context.WithoutCancel(t.Context()), upRequest{Path: dir, Services: []string{"api"}})
		errAPI <- err
	}()

	// Wait until both web and api have classified demo/db as shared, then remove db
	// and release the simulated rm lock.
	<-bothSawDB
	mu.Lock()
	containers = []containertypes.Summary{otherCtr}
	mu.Unlock()
	releaseRM()

	// Wait until the first caller is inside Up holding demo/db exclusively AND the
	// second caller is deterministically blocked waiting for an exclusive lock on demo/db.
	<-firstInUp
	waitForExclusiveLockWaiter(t, &f.app.mutations, "demo/db")
	close(releaseFirstUp)

	assert.NilError(t, <-errWeb)
	assert.NilError(t, <-errAPI)
	assert.Equal(t, maxOverlap, 1, "up web and up api must serialize on demo/db once db disappeared")
}
