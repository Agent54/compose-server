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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	composecli "github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	containertypes "github.com/moby/moby/api/types/container"
	mobyclient "github.com/moby/moby/client"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/server/errdefs"
)

const (
	// projectIDFile lives directly in a checkout's own .jj directory. .jj/repo
	// is shared by every workspace of a repository and must not hold it.
	projectIDFile = "xe-project-id"
	// projectIDLabel records the checkout that created a container.
	projectIDLabel = "dev.xe.project-id"
	// projectIDEnv and projectSuffixEnv are available for interpolation in
	// Compose files. Linked workspaces and local forks get "-<id>".
	projectIDEnv     = "XE_PROJECT_ID"
	projectSuffixEnv = "XE_PROJECT_SUFFIX"
)

var validProjectID = regexp.MustCompile(`^[a-z0-9]{4,32}$`)

// projectIdentity identifies the checkout a Compose directory belongs to.
type projectIdentity struct {
	// id is empty for directories outside a jj checkout.
	id string
	// dir is the checkout root holding the .jj directory.
	dir string
}

func (i projectIdentity) suffix(kind string) string {
	if kind == "" {
		return ""
	}
	return "-" + i.id
}

func (i projectIdentity) env(kind string) []string {
	return []string{projectIDEnv + "=" + i.id, projectSuffixEnv + "=" + i.suffix(kind)}
}

func (i projectIdentity) file() string {
	return filepath.Join(i.dir, ".jj", projectIDFile)
}

// identityForDir finds the checkout of a Compose directory: the nearest parent
// below the serve root that has a .jj directory. The serve root and anything
// above it are never inspected. The ID is created on first use.
func (a *serverApp) identityForDir(dir string) projectIdentity {
	checkout, ok := a.checkoutDir(dir)
	if !ok {
		a.warnOnce("Compose directory %s is not inside a jj checkout below the serve root; it runs as plain Compose without a project ID", dir)
		return projectIdentity{}
	}
	identity := projectIdentity{dir: checkout}
	id, err := readOrCreateProjectID(identity.file())
	if err != nil {
		a.warnOnce("project ID of %s is unavailable (%v); its Compose projects run as plain Compose", checkout, err)
		return projectIdentity{}
	}
	identity.id = id
	return identity
}

// A checkout's suffix must stay the same whether loaded alone or during /ls.
// Linked workspaces share a repository. Local clones are identified by the
// syntax of origin alone, since the source may be guest-only or gone.
func (a *serverApp) checkoutKind(identity projectIdentity) string {
	checkout := identity.dir
	if checkout == "" {
		return ""
	}
	repo := filepath.Join(checkout, ".jj", "repo")
	if info, err := os.Lstat(repo); err == nil && info.Mode().IsRegular() {
		return "workspace"
	}
	config := filepath.Join(checkout, ".git", "config")
	if _, err := os.Stat(filepath.Join(repo, "store", "git")); err == nil {
		config = filepath.Join(repo, "store", "git", "config")
	}
	if isLocalGitOrigin(gitOrigin(config)) {
		return "fork"
	}
	return ""
}

func isLocalGitOrigin(origin string) bool {
	if strings.HasPrefix(origin, "file://") {
		u, err := url.Parse(origin)
		return err == nil && (u.Host == "" || u.Host == "localhost") && u.Path != ""
	}
	// Git treats a colon before the first slash as a remote (including scp syntax).
	first, _, _ := strings.Cut(origin, "/")
	return origin != "" && (filepath.IsAbs(origin) || !strings.Contains(first, ":"))
}

// Read the origin written by Git or jj without spawning Git on every load
// or following includes from a checkout's config.
func gitOrigin(config string) string {
	data, err := os.ReadFile(config)
	if err != nil {
		return ""
	}
	inOrigin := false
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			inOrigin = line == `[remote "origin"]`
		} else if inOrigin {
			key, value, ok := strings.Cut(line, "=")
			if ok && strings.EqualFold(strings.TrimSpace(key), "url") {
				return strings.Trim(strings.TrimSpace(value), `"`)
			}
		}
	}
	return ""
}

func (a *serverApp) checkoutDir(dir string) (string, bool) {
	if dir == "" || a.config.rootDir == "" {
		return "", false
	}
	root := canonicalPath(a.config.rootDir)
	current := canonicalPath(dir)
	for {
		rel, err := filepath.Rel(root, current)
		if err != nil || rel == "." || !filepath.IsLocal(rel) {
			return "", false
		}
		if info, err := os.Stat(filepath.Join(current, ".jj")); err == nil && info.IsDir() {
			return current, true
		}
		current = filepath.Dir(current)
	}
}

func readProjectID(path string) (string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(content))
	if !validProjectID.MatchString(id) {
		return "", fmt.Errorf("%s does not contain a valid ID", path)
	}
	return id, nil
}

func readOrCreateProjectID(path string) (string, error) {
	id, err := readProjectID(path)
	if err == nil || !errors.Is(err, fs.ErrNotExist) {
		return id, err
	}
	raw := make([]byte, 4)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	id = hex.EncodeToString(raw)
	// Write to a sibling temp file and hard-link it into place so concurrent
	// readers never observe an empty or partially written ID file.
	err = writeProjectIDAtomic(path, id)
	if errors.Is(err, fs.ErrExist) {
		return readProjectID(path)
	}
	if err != nil {
		return "", err
	}
	return id, nil
}

func writeProjectIDAtomic(path, id string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".xe-project-id-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err := tmp.WriteString(id + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Link(tmpPath, path)
}

const maxWarnedMessages = 256

func (a *serverApp) warnOnce(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	a.warnedMu.Lock()
	defer a.warnedMu.Unlock()
	if _, seen := a.warned[msg]; seen {
		return
	}
	if a.warned == nil || len(a.warned) >= maxWarnedMessages {
		a.warned = map[string]struct{}{}
	}
	a.warned[msg] = struct{}{}
	if a.warnf != nil {
		a.warnf("WARNING: %s\n", msg)
	}
}

// withIdentity makes the checkout identity available to the Compose files loaded
// from options.WorkingDir.
func (a *serverApp) withIdentity(options composeapi.ProjectLoadOptions) (composeapi.ProjectLoadOptions, projectIdentity, string) {
	identity := a.identityForDir(options.WorkingDir)
	kind := a.checkoutKind(identity)
	options.ProjectOptionsFns = append(slices.Clone(options.ProjectOptionsFns), composecli.WithEnv(identity.env(kind)))
	return options, identity, kind
}

// labelProjectIdentity records the checkout on every container created from the
// project. Custom labels are not part of the service configuration hash, so
// existing containers are not recreated because of it.
func labelProjectIdentity(project *types.Project, identity projectIdentity) {
	if identity.id == "" {
		return
	}
	for name, service := range project.Services {
		service.CustomLabels = service.CustomLabels.Add(projectIDLabel, identity.id)
		project.Services[name] = service
	}
	for name, service := range project.DisabledServices {
		service.CustomLabels = service.CustomLabels.Add(projectIDLabel, identity.id)
		project.DisabledServices[name] = service
	}
}

func projectDir(project *types.Project) string {
	if project.WorkingDir != "" {
		return project.WorkingDir
	}
	if len(project.ComposeFiles) > 0 {
		return filepath.Dir(project.ComposeFiles[0])
	}
	return ""
}

// ensureProjectOwnership refuses to run a project whose name is already used by
// another checkout or directory. A project name belongs to one directory: its
// containers must carry the same project ID or none, and must not have been
// created from a different directory that still exists. Nothing is modified
// when it fails.
func (a *serverApp) ensureProjectOwnership(ctx context.Context, project *types.Project) error {
	containers, err := a.serviceContainers(ctx, project.Name)
	if err != nil {
		return err
	}
	return a.checkProjectOwnership(ctx, project, containers)
}

// checkProjectOwnership is ensureProjectOwnership for callers that already
// listed the project's regular containers.
func (a *serverApp) checkProjectOwnership(ctx context.Context, project *types.Project, containers []containertypes.Summary) error {
	identity := a.identityForDir(projectDir(project))
	for _, ctr := range containers {
		if err := a.containerOwnershipConflict(ctr, project, identity); err != nil {
			return err
		}
	}
	if err := a.ensureVolumeOwnership(ctx, project); err != nil {
		return err
	}
	if err := a.ensureNetworkOwnership(ctx, project); err != nil {
		return err
	}
	return a.ensureContainerNameOwnership(ctx, project)
}

func (a *serverApp) containerOwnershipConflict(ctr containertypes.Summary, project *types.Project, identity projectIdentity) error {
	return a.containerDirOwnershipConflict(ctr, project.Name, projectDir(project), strings.Join(project.ComposeFiles, ","), identity)
}

func (a *serverApp) containerDirOwnershipConflict(ctr containertypes.Summary, projectName, dir, target string, identity projectIdentity) error {
	source := strings.Join(splitPathList(ctr.Labels[composeapi.ConfigFilesLabel]), ",")
	if source == "" {
		source = ctr.Labels[composeapi.WorkingDirLabel]
	}
	recordedDir := a.containerProjectDir(ctr.Labels)
	sameDir := recordedDir != "" && dir != "" && recordedDir == canonicalPath(dir)
	if owner := ctr.Labels[projectIDLabel]; owner != "" && owner != identity.id {
		if sameDir && identity.id != "" {
			return errdefs.Conflict(fmt.Errorf(
				"container %s of project %q was created with project ID %s but %s now contains %s; write the old ID back to that file or remove the container",
				containerDisplayName(ctr), projectName, owner, identity.file(), identity.id,
			))
		}
		return errdefs.Conflict(fmt.Errorf(
			"project %q already belongs to another checkout: container %s was created from %s (project ID %s); "+
				"resolve the name conflict shown in /ls before starting it from %s",
			projectName, containerDisplayName(ctr), source, owner, target,
		))
	}
	if sameDir || source == "" || len(a.missingComposeFiles(ctr.Labels)) > 0 {
		return nil
	}
	return errdefs.Conflict(fmt.Errorf(
		"project %q already belongs to another directory: container %s was created from %s, which still exists; "+
			"resolve the name conflict shown in /ls or remove the container before starting it from %s",
		projectName, containerDisplayName(ctr), source, target,
	))
}

// checkPathOwnership verifies that an existing directory named by requestPath
// is allowed to act on containers of projectName. Missing directories or files
// (moved or deleted projects) remain manageable by project name.
func (a *serverApp) checkPathOwnership(projectName, requestPath string, containers []containertypes.Summary) error {
	if requestPath == "" || len(containers) == 0 {
		return nil
	}
	parts := splitPathList(requestPath)
	if len(parts) == 0 {
		return nil
	}
	resolved, err := a.resolvePathValue(a.config.rootDir, parts[0])
	if err != nil {
		return err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	dir := resolved
	if !info.IsDir() {
		dir = filepath.Dir(resolved)
	}
	identity := a.identityForDir(dir)
	canonDir := canonicalPath(dir)
	for _, ctr := range containers {
		if a.containerProjectDir(ctr.Labels) == canonDir {
			continue
		}
		if conflict := a.containerDirOwnershipConflict(ctr, projectName, dir, requestPath, identity); conflict != nil {
			return conflict
		}
	}
	return nil
}

// ensureVolumeOwnership refuses explicitly named volumes that another project
// created: Compose would only warn and let both projects share the data.
func (a *serverApp) ensureVolumeOwnership(ctx context.Context, project *types.Project) error {
	if a.stats == nil {
		return nil
	}
	var client mobyclient.APIClient
	for key, volume := range project.Volumes {
		if bool(volume.External) || volume.Name == "" || volume.Name == project.Name+"_"+key {
			continue
		}
		if client == nil {
			runtime, err := a.dockerRuntime()
			if err != nil {
				return err
			}
			client = runtime.client
		}
		inspected, err := client.VolumeInspect(ctx, volume.Name, mobyclient.VolumeInspectOptions{})
		if errdefs.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if owner := inspected.Volume.Labels[composeapi.ProjectLabel]; owner != "" && owner != project.Name {
			return errdefs.Conflict(fmt.Errorf(
				"volume %q of project %q was created for project %q; use a name that includes ${COMPOSE_PROJECT_NAME} or set `external: true` to share it",
				volume.Name, project.Name, owner,
			))
		}
	}
	return nil
}

// ensureNetworkOwnership refuses explicitly named non-external networks created
// by another project so sibling copies cannot silently share service DNS.
func (a *serverApp) ensureNetworkOwnership(ctx context.Context, project *types.Project) error {
	if a.stats == nil {
		return nil
	}
	var client mobyclient.APIClient
	for key, network := range project.Networks {
		if bool(network.External) || network.Name == "" || network.Name == project.Name+"_"+key {
			continue
		}
		if client == nil {
			runtime, err := a.dockerRuntime()
			if err != nil {
				return err
			}
			client = runtime.client
		}
		inspected, err := client.NetworkInspect(ctx, network.Name, mobyclient.NetworkInspectOptions{})
		if errdefs.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if owner := inspected.Network.Labels[composeapi.ProjectLabel]; owner != "" && owner != project.Name {
			return errdefs.Conflict(fmt.Errorf(
				"network %q of project %q was created for project %q; use a name that includes ${COMPOSE_PROJECT_NAME} or set `external: true` to share it",
				network.Name, project.Name, owner,
			))
		}
	}
	return nil
}

// ensureContainerNameOwnership refuses explicit container_name values that
// already belong to another Compose project before mutating any resources.
func (a *serverApp) ensureContainerNameOwnership(ctx context.Context, project *types.Project) error {
	if a.stats == nil {
		return nil
	}
	var client mobyclient.APIClient
	for _, service := range project.Services {
		if service.ContainerName == "" {
			continue
		}
		if client == nil {
			runtime, err := a.dockerRuntime()
			if err != nil {
				return err
			}
			client = runtime.client
		}
		inspected, err := client.ContainerInspect(ctx, service.ContainerName, mobyclient.ContainerInspectOptions{})
		if errdefs.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if inspected.Container.Config != nil {
			if owner := inspected.Container.Config.Labels[composeapi.ProjectLabel]; owner != "" && owner != project.Name {
				return errdefs.Conflict(fmt.Errorf(
					"container_name %q of project %q is already owned by project %q; include ${COMPOSE_PROJECT_NAME} in container_name",
					service.ContainerName, project.Name, owner,
				))
			}
		}
	}
	return nil
}
