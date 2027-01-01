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
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	composecli "github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/types"
	"go.yaml.in/yaml/v4"

	composeapi "github.com/docker/compose/v5/pkg/api"
)

// loadComposeProject loads a project like backend.LoadProject, but also accepts
// build contexts that reference a profile-disabled service, such as a shared base
// image declared as:
//
//	base:
//	  profiles: [base]
//	  build: ...
//	app:
//	  build:
//	    additional_contexts:
//	      base: service:base
//
// The build pipeline already enables such services for the build only, but
// compose-go releases before v2.16.0 reject them during the consistency check.
// TODO: drop this fallback once the pinned compose-go is v2.16.0 or newer.
func loadComposeProject(ctx context.Context, backend composeapi.Compose, options composeapi.ProjectLoadOptions) (*types.Project, error) {
	project, err := backend.LoadProject(ctx, options)
	if err == nil {
		return project, nil
	}

	unchecked, uncheckedErr := backend.LoadProject(ctx, withoutConsistencyCheck(options))
	if uncheckedErr != nil {
		return nil, err
	}
	buildOnly := disabledBuildContextServices(unchecked)
	if len(buildOnly) == 0 {
		return nil, err
	}

	// Validate with the build-only services enabled, then disable them again so
	// the result matches a regular load with the requested profiles.
	enabled, enableErr := unchecked.WithServicesEnabled(buildOnly...)
	if enableErr != nil {
		return nil, err
	}
	validationOptions := options
	validationOptions.Profiles = enabled.Profiles
	project, err = backend.LoadProject(ctx, validationOptions)
	if err != nil {
		return nil, err
	}
	if project.DisabledServices == nil {
		project.DisabledServices = types.Services{}
	}
	for _, name := range buildOnly {
		if service, ok := project.Services[name]; ok {
			project.DisabledServices[name] = service
			delete(project.Services, name)
		}
	}
	project.Profiles = unchecked.Profiles
	return project, nil
}

// failedProjectName names a project whose configuration failed to load. The
// project name is resolved independently of the model, so a lenient load usually
// still finds it; otherwise it falls back to the directory name like Compose.
func failedProjectName(ctx context.Context, backend composeapi.Compose, options composeapi.ProjectLoadOptions) string {
	// Names may interpolate variables, so interpolation is only skipped when it
	// is the reason the load failed.
	for _, skipInterpolation := range []bool{false, true} {
		lenient := withLoadOptions(options, func(o *loader.Options) {
			o.SkipValidation = true
			o.SkipInterpolation = skipInterpolation
			o.SkipConsistencyCheck = true
		})
		if project, err := backend.LoadProject(ctx, lenient); err == nil && project.Name == loader.NormalizeProjectName(project.Name) {
			return project.Name
		}
	}
	return loader.NormalizeProjectName(filepath.Base(options.WorkingDir))
}

// Compose takes the last nonempty top-level name across files and YAML
// documents. A concurrent edit can invalidate the display hint, never the model.
func groupFromComposeFiles(files []string) string {
	for i := len(files) - 1; i >= 0; i-- {
		name, err := composeFileNameTemplate(files[i])
		if err != nil {
			return ""
		}
		if name != "" {
			return projectGroup(name)
		}
	}
	return ""
}

func composeFileNameTemplate(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	decoder := yaml.NewDecoder(file)
	var name string
	for {
		var doc struct {
			Name string `yaml:"name"`
		}
		if err := decoder.Decode(&doc); errors.Is(err, io.EOF) {
			return name, nil
		} else if err != nil {
			return "", err
		}
		if doc.Name != "" {
			name = doc.Name
		}
	}
}

var nameVariable = regexp.MustCompile(`\$\{[^{}]*\}|\$[a-zA-Z_]\w*`)

// Keep the literal part of the name, removing nested defaults inside out.
// Escaped dollars are literal and disappear during project name normalization.
func projectGroup(name string) string {
	name = strings.ReplaceAll(name, "$$", "")
	literal := nameVariable.ReplaceAllString(name, "")
	if literal == name {
		return ""
	}
	for nameVariable.MatchString(literal) {
		literal = nameVariable.ReplaceAllString(literal, "")
	}
	return strings.TrimRight(loader.NormalizeProjectName(literal), "-_")
}

func withoutConsistencyCheck(options composeapi.ProjectLoadOptions) composeapi.ProjectLoadOptions {
	return withLoadOptions(options, func(o *loader.Options) {
		o.SkipConsistencyCheck = true
	})
}

func withLoadOptions(options composeapi.ProjectLoadOptions, fn func(*loader.Options)) composeapi.ProjectLoadOptions {
	options.ProjectOptionsFns = append(slices.Clone(options.ProjectOptionsFns), composecli.WithLoadOptions(fn))
	return options
}

// disabledBuildContextServices lists the disabled services that enabled services
// use as build contexts, directly or through other build-only services.
func disabledBuildContextServices(project *types.Project) []string {
	var names []string
	seen := map[string]bool{}
	var visit func(types.ServiceConfig)
	visit = func(service types.ServiceConfig) {
		if service.Build == nil {
			return
		}
		for _, value := range service.Build.AdditionalContexts {
			name, ok := strings.CutPrefix(value, types.ServicePrefix)
			if !ok || seen[name] {
				continue
			}
			seen[name] = true
			if dependency, disabled := project.DisabledServices[name]; disabled {
				names = append(names, name)
				visit(dependency)
			}
		}
	}
	for _, service := range project.Services {
		visit(service)
	}
	slices.Sort(names)
	return names
}
