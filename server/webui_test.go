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
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	engineserver "github.com/docker/docker/api/server"
	"github.com/docker/docker/api/server/router"
	"gotest.tools/v3/assert"
)

type webUITestRouter struct{ files fs.FS }

func (r webUITestRouter) Routes() []router.Route {
	return []router.Route{
		router.NewGetRoute(webUIPath, withJSONError(redirectToWebUI)),
		router.NewGetRoute(webUIPath+"/{path:.*}", withJSONError(webUIHandler(r.files))),
	}
}

func TestWebUIServesAStaticBuild(t *testing.T) {
	files := fstest.MapFS{
		"index.html":                  {Data: []byte("<html>projects</html>")},
		"shell/index.html":            {Data: []byte("<html>shell</html>")},
		"about.html":                  {Data: []byte("<html>about</html>")},
		"robots.txt":                  {Data: []byte("User-agent: *")},
		"_app/immutable/entry/a.js":   {Data: []byte("export default 1")},
		"_app/immutable/assets/a.css": {Data: []byte("body{}")},
	}
	server := &engineserver.Server{}
	mux := server.CreateMux(t.Context(), webUITestRouter{files: files})
	get := func(target string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, target, http.NoBody))
		return recorder
	}

	for _, tc := range []struct{ target, body, contentType, cache string }{
		{"/webui/", "projects", "text/html", "no-cache"},
		{"/webui/shell/", "shell", "text/html", "no-cache"},
		{"/webui/about", "about", "text/html", "no-cache"},
		{"/webui/robots.txt", "User-agent", "text/plain", "no-cache"},
		{"/webui/_app/immutable/entry/a.js", "export default", "javascript", "immutable"},
		{"/webui/_app/immutable/assets/a.css", "body", "text/css", "immutable"},
		{"/v1.24/webui/", "projects", "text/html", "no-cache"},
	} {
		response := get(tc.target)
		assert.Equal(t, response.Code, http.StatusOK, tc.target)
		assert.Assert(t, strings.Contains(response.Body.String(), tc.body), tc.target)
		assert.Assert(t, strings.Contains(response.Header().Get("Content-Type"), tc.contentType), "%s: %s", tc.target, response.Header().Get("Content-Type"))
		assert.Assert(t, strings.Contains(response.Header().Get("Cache-Control"), tc.cache), tc.target)
	}

	// Relative links in a page only resolve below a trailing slash, preserving queries.
	for target, location := range map[string]string{
		"/webui":              "/webui/",
		"/webui?project=shop": "/webui/?project=shop",
		"/webui/shell":        "/webui/shell/",
		"/webui/shell?id=1":   "/webui/shell/?id=1",
	} {
		response := get(target)
		assert.Equal(t, response.Code, http.StatusMovedPermanently, target)
		assert.Equal(t, response.Header().Get("Location"), location)
	}

	for _, target := range []string{"/webui/missing", "/webui/missing/", "/webui/.gitkeep", "/webui/sub/.env"} {
		assert.Equal(t, get(target).Code, http.StatusNotFound, target)
	}
	// Paths never leave the build, whatever reaches the handler.
	escaped := httptest.NewRecorder()
	err := webUIHandler(files)(t.Context(), escaped, httptest.NewRequest(http.MethodGet, "/webui/x", http.NoBody), map[string]string{"path": "../../etc/passwd"})
	assert.Equal(t, statusCodeForError(err), http.StatusNotFound)

	// A binary built without `make webui` explains what is missing.
	mux = server.CreateMux(t.Context(), webUITestRouter{files: fstest.MapFS{".gitkeep": {}}})
	response := get("/webui/")
	assert.Equal(t, response.Code, http.StatusNotFound)
	assert.Assert(t, strings.Contains(response.Body.String(), "make webui"), response.Body.String())
}

func TestWebUIRoutesAreRegistered(t *testing.T) {
	server := &engineserver.Server{}
	mux := server.CreateMux(t.Context(), newRouter(newServerApp(serveConfig{}, nil, nil)))
	for target, status := range map[string]int{"/webui": http.StatusMovedPermanently} {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, target, http.NoBody))
		assert.Equal(t, recorder.Code, status, target)
	}
	_, err := fs.Stat(embeddedWebUIFiles(), ".gitkeep")
	assert.NilError(t, err)
}
