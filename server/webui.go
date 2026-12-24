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
	"embed"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"

	"github.com/docker/docker/api/server/httputils"

	"github.com/docker/compose/v5/server/errdefs"
)

// webUIPath is where the embedded web UI is served. Its pages locate their
// assets and the API relative to their own URL, so the same build also works
// when another server hosts it at its root.
const webUIPath = "/webui"

// The directory only holds a placeholder until `make webui` copies the static
// build of ../web-ui into it.
//
//go:embed all:webui
var embeddedWebUI embed.FS

func embeddedWebUIFiles() fs.FS {
	files, err := fs.Sub(embeddedWebUI, "webui")
	if err != nil {
		panic(err)
	}
	return files
}

// webUIHandler serves a static site: exact files, prerendered pages as
// <page>.html, and directories through their index.html.
func webUIHandler(files fs.FS) httputils.APIFunc {
	return func(_ context.Context, w http.ResponseWriter, req *http.Request, vars map[string]string) error {
		name := strings.TrimPrefix(path.Clean("/"+vars["path"]), "/")
		if hasDotPathSegment(name) {
			return errdefs.NotFound(fmt.Errorf("web UI file %q not found", name))
		}
		directory := name == "" || strings.HasSuffix(req.URL.Path, "/")
		var candidates []string
		switch {
		case name == "":
			candidates = []string{"index.html"}
		case directory:
			candidates = []string{name + "/index.html"}
		default:
			candidates = []string{name, name + ".html"}
		}
		for _, candidate := range candidates {
			if served, err := serveWebUIFile(w, req, files, candidate); served || err != nil {
				return err
			}
		}
		// Relative asset links only resolve when a page directory ends in a slash.
		if !directory && webUIFileExists(files, name+"/index.html") {
			http.Redirect(w, req, webUIRedirectTarget(req), http.StatusMovedPermanently)
			return nil
		}
		if !webUIFileExists(files, "index.html") {
			return errdefs.NotFound(fmt.Errorf("the web UI is not embedded in this build; run `make webui` and rebuild"))
		}
		return errdefs.NotFound(fmt.Errorf("web UI file %q not found", name))
	}
}

// redirectToWebUI adds the trailing slash the UI's relative links depend on.
func redirectToWebUI(_ context.Context, w http.ResponseWriter, req *http.Request, _ map[string]string) error {
	http.Redirect(w, req, webUIRedirectTarget(req), http.StatusMovedPermanently)
	return nil
}

func webUIRedirectTarget(req *http.Request) string {
	target := req.URL.Path + "/"
	if req.URL.RawQuery != "" {
		target += "?" + req.URL.RawQuery
	}
	return target
}

func hasDotPathSegment(name string) bool {
	if name == "" {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") {
			return true
		}
	}
	return false
}

func webUIFileExists(files fs.FS, name string) bool {
	info, err := fs.Stat(files, name)
	return err == nil && info.Mode().IsRegular()
}

func serveWebUIFile(w http.ResponseWriter, req *http.Request, files fs.FS, name string) (bool, error) {
	if !webUIFileExists(files, name) {
		return false, nil
	}
	file, err := files.Open(name)
	if err != nil {
		return false, err
	}
	defer func() { _ = file.Close() }()
	content, ok := file.(io.ReadSeeker)
	if !ok {
		return false, fmt.Errorf("web UI file %q is not seekable", name)
	}
	// Build output under _app/immutable is content-addressed; pages are not.
	if strings.HasPrefix(name, "_app/immutable/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	info, err := file.Stat()
	if err != nil {
		return false, err
	}
	http.ServeContent(w, req, name, info.ModTime(), content)
	return true, nil
}
