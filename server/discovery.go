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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	composecli "github.com/compose-spec/compose-go/v2/cli"

	composeapi "github.com/docker/compose/v5/pkg/api"
)

var defaultExcludedDirs = []string{".gocache", "node_modules", ".jj", ".git"}

type discoveryOptions struct {
	rootDir     string
	maxDepth    int
	excludedDir []string
}

// projectLoadFailure is a discovered directory whose Compose configuration could
// not be loaded. It is reported instead of hiding the project.
type projectLoadFailure struct {
	dir  string
	name string
	err  error
}

func (f projectLoadFailure) stack() composeapi.Stack {
	return composeapi.Stack{
		ID:          f.name,
		Name:        f.name,
		Status:      "error",
		ConfigFiles: strings.Join(defaultComposeFiles(f.dir), ","),
		Reason:      f.err.Error(),
	}
}

// projectLoadError reports that Compose files exist for a project but cannot be
// loaded. The API maps it to an invalid-parameter error.
type projectLoadError struct {
	err error
}

func (e *projectLoadError) Error() string { return e.err.Error() }

func (e *projectLoadError) Unwrap() error { return e.err }

func (*projectLoadError) InvalidParameter() {}

// newProjectLoadError marks a failed load of existing Compose files. Missing
// files keep their not-exist error.
func newProjectLoadError(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return &projectLoadError{err: err}
}

func isProjectLoadError(err error) bool {
	var target *projectLoadError
	return errors.As(err, &target)
}

// projectLoadFailuresError returns the load failures of the named project, or nil
// when all of its discovered configurations loaded.
func projectLoadFailuresError(projectName string, failures []projectLoadFailure) error {
	var errs []error
	for _, failure := range failures {
		if failure.name == projectName {
			errs = append(errs, fmt.Errorf("project %q in %s failed to load: %w", projectName, failure.dir, failure.err))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return &projectLoadError{err: errors.Join(errs...)}
}

func findComposeDirectories(options discoveryOptions) ([]string, error) {
	maxDepth := max(options.maxDepth, 0)
	excluded := slices.Clone(options.excludedDir)
	if len(excluded) == 0 {
		excluded = slices.Clone(defaultExcludedDirs)
	}

	root := options.rootDir
	if root == "" {
		root = "."
	}
	found := map[string]struct{}{}
	if err := walkComposeRoot(root, maxDepth, excluded, found); err != nil {
		return nil, err
	}

	dirs := make([]string, 0, len(found))
	for dir := range found {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	return dirs, nil
}

func walkComposeRoot(walkRoot string, maxDepth int, excluded []string, found map[string]struct{}) error {
	return filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// Folders can be moved away while they are being crawled.
			if path != walkRoot && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(walkRoot, path)
		if relErr != nil {
			return relErr
		}
		depth := 0
		if rel != "." {
			if slices.Contains(excluded, d.Name()) {
				return filepath.SkipDir
			}
			depth = strings.Count(filepath.ToSlash(rel), "/") + 1
		}
		if depth > maxDepth {
			return filepath.SkipDir
		}
		if hasDefaultComposeFile(path) {
			found[path] = struct{}{}
		}
		// WalkDir reads contents after this callback. At the depth limit those
		// children cannot be selected, so avoid listing them entirely.
		if depth == maxDepth {
			return filepath.SkipDir
		}
		return nil
	})
}

func hasDefaultComposeFile(dir string) bool {
	return len(defaultComposeFiles(dir)) > 0
}

// defaultComposeFiles lists the first default Compose file and override file
// found in dir.
func defaultComposeFiles(dir string) []string {
	var files []string
	for _, names := range [][]string{composecli.DefaultFileNames, composecli.DefaultOverrideFileNames} {
		for _, name := range names {
			path := filepath.Join(dir, name)
			if _, err := os.Stat(path); err == nil {
				files = append(files, path)
				break
			}
		}
	}
	return files
}
