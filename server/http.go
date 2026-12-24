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
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

type httpServer struct {
	target        serveTarget
	server        *http.Server
	gatewayTarget serveTarget
	gatewayServer *http.Server
	gateway       *appGateway
	app           *serverApp
	statusf       func(string, ...any)
}

func openServeListener(target serveTarget) (net.Listener, func(), error) {
	if target.network == "unix" {
		if err := ensureSocketDir(target.address); err != nil {
			return nil, nil, err
		}
		if err := removeStaleSocket(target.address); err != nil {
			return nil, nil, err
		}
	}
	listener, err := net.Listen(target.network, target.address)
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		_ = listener.Close()
		if target.network == "unix" {
			_ = os.Remove(target.address)
		}
	}
	if target.network == "unix" {
		if err := os.Chmod(target.address, 0o600); err != nil {
			cleanup()
			return nil, nil, err
		}
	}
	return listener, cleanup, nil
}

func (s *httpServer) run(ctx context.Context) error {
	listener, cleanupAPI, err := openServeListener(s.target)
	if err != nil {
		return err
	}
	defer cleanupAPI()

	var gatewayListener net.Listener
	if s.gatewayServer != nil {
		var cleanupGateway func()
		gatewayListener, cleanupGateway, err = openServeListener(s.gatewayTarget)
		if err != nil {
			return err
		}
		defer cleanupGateway()
	}

	errCh := make(chan error, 2)
	activeServers := 1
	go func() {
		errCh <- s.server.Serve(listener)
	}()
	if s.gatewayServer != nil {
		activeServers++
		go func() {
			errCh <- s.gatewayServer.Serve(gatewayListener)
		}()
	}

	select {
	case <-ctx.Done():
		return s.shutdownServers(errCh, activeServers)
	case err := <-errCh:
		_ = s.shutdownServers(errCh, activeServers-1)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func (s *httpServer) shutdownServers(errCh <-chan error, remaining int) error {
	if s.statusf != nil {
		s.statusf("Shutdown requested, stopping active resources...\n")
	}
	if s.gateway != nil {
		s.gateway.close()
	}
	if s.app != nil {
		s.app.shutdown(s.statusf)
	}
	if s.statusf != nil {
		s.statusf("Waiting for HTTP server to shut down...\n")
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var (
		wg          sync.WaitGroup
		mu          sync.Mutex
		shutdownErr error
	)
	shutdown := func(srv *http.Server) {
		defer wg.Done()
		if err := shutdownOne(shutdownCtx, srv, s.statusf); err != nil {
			mu.Lock()
			shutdownErr = errors.Join(shutdownErr, err)
			mu.Unlock()
		}
	}
	wg.Add(1)
	go shutdown(s.server)
	if s.gatewayServer != nil {
		wg.Add(1)
		go shutdown(s.gatewayServer)
	}
	wg.Wait()

	var serveErr error
	for range remaining {
		if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr = errors.Join(serveErr, err)
		}
	}
	if shutdownErr != nil {
		return shutdownErr
	}
	if serveErr != nil {
		return serveErr
	}
	if s.statusf != nil {
		s.statusf("Compose API stopped.\n")
	}
	return nil
}

func shutdownOne(ctx context.Context, srv *http.Server, statusf func(string, ...any)) error {
	err := srv.Shutdown(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		if statusf != nil {
			statusf("Graceful shutdown timed out, forcing remaining connections closed...\n")
		}
		_ = srv.Close()
		return nil
	}
	return err
}

func removeStaleSocket(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return errors.New("refusing to replace non-socket file at " + path)
	}
	return os.Remove(path)
}

func wrapCORS(next http.Handler, allowedOrigins []string) http.Handler {
	if len(allowedOrigins) == 0 {
		return next
	}

	origins := slices.Clone(allowedOrigins)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}

		allowedOrigin, ok := matchAllowedOrigin(origins, origin)
		if !ok {
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		headers := w.Header()
		headers.Set("Access-Control-Allow-Origin", allowedOrigin)
		headers.Add("Vary", "Origin")
		headers.Set("Access-Control-Allow-Methods", strings.Join([]string{
			http.MethodGet,
			http.MethodHead,
			http.MethodPost,
			http.MethodDelete,
			http.MethodOptions,
		}, ", "))

		requestHeaders := r.Header.Get("Access-Control-Request-Headers")
		if requestHeaders != "" {
			headers.Set("Access-Control-Allow-Headers", requestHeaders)
			headers.Add("Vary", "Access-Control-Request-Headers")
		} else {
			headers.Set("Access-Control-Allow-Headers", "Content-Type")
		}

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func matchAllowedOrigin(allowedOrigins []string, origin string) (string, bool) {
	for _, allowed := range allowedOrigins {
		if allowed == "*" || allowed == origin {
			return allowed, true
		}
	}
	return "", false
}
