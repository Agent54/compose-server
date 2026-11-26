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

package compose

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type bindPathMapping struct {
	hostRoot        string
	guestRoot       string
	guestAllowPaths []string
}

// WithBindPathMapping translates host-side stack files into paths visible to a
// Docker daemon running in a VM. Project loading and builds still use host paths.
// Optional guestAllowPaths list VM-local absolute directories (outside hostRoot)
// that may be bind-mounted directly into containers without host path translation.
func WithBindPathMapping(hostRoot, guestRoot string, guestAllowPaths ...string) Option {
	return func(service *composeService) error {
		if !filepath.IsAbs(hostRoot) || !filepath.IsAbs(guestRoot) {
			return fmt.Errorf("stack bind mapping requires absolute host and guest roots")
		}
		resolved, err := filepath.EvalSymlinks(hostRoot)
		if err != nil {
			return fmt.Errorf("resolve stacks folder %q: %w", hostRoot, err)
		}
		cleanedAllow := make([]string, 0, len(guestAllowPaths))
		for _, raw := range guestAllowPaths {
			if !filepath.IsAbs(raw) {
				return fmt.Errorf("guest allow path %q must be an absolute path", raw)
			}
			clean := filepath.Clean(raw)
			if clean == "/" {
				return fmt.Errorf("guest allow path cannot be the filesystem root %q", raw)
			}
			cleanedAllow = append(cleanedAllow, clean)
		}
		service.bindPathMapping = &bindPathMapping{
			hostRoot:        resolved,
			guestRoot:       filepath.Clean(guestRoot),
			guestAllowPaths: cleanedAllow,
		}
		return nil
	}
}

func (m *bindPathMapping) isAllowedGuestPath(source string) bool {
	for _, allowed := range m.guestAllowPaths {
		if source == allowed || strings.HasPrefix(source, allowed+"/") {
			return true
		}
	}
	return false
}

func (m *bindPathMapping) guestSource(source string) (string, error) {
	if m == nil {
		return source, nil
	}
	if !filepath.IsAbs(source) {
		return "", fmt.Errorf("bind source %q is not an absolute host path", source)
	}
	source = filepath.Clean(source)
	// Docker control/storage, timezone files, and explicitly allowed guest-local
	// directories are supplied directly by the Linux guest.
	if source == "/etc/localtime" || source == "/etc/timezone" || source == "/var/run/docker.sock" || source == "/run/docker.sock" ||
		source == "/var/lib/docker" || strings.HasPrefix(source, "/var/lib/docker/") ||
		m.isAllowedGuestPath(source) {
		return source, nil
	}
	resolved, err := resolveBindSource(source)
	if err != nil {
		return "", fmt.Errorf("resolve bind source %q: %w", source, err)
	}
	relative, err := filepath.Rel(m.hostRoot, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("bind source %q is outside the stacks folder %q; move it under the stacks folder before starting this service", source, m.hostRoot)
	}
	return filepath.Join(m.guestRoot, relative), nil
}

// Resolve the existing prefix so a not-yet-created bind path cannot escape
// through a symlink in one of its parent directories.
func resolveBindSource(source string) (string, error) {
	path := filepath.Clean(source)
	var missing []string
	for {
		_, err := os.Lstat(path)
		if err == nil {
			resolved, resolveErr := filepath.EvalSymlinks(path)
			if resolveErr != nil {
				return "", resolveErr
			}
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return resolved, nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", err
		}
		missing = append(missing, filepath.Base(path))
		path = parent
	}
}
