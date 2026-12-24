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

package relay

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

func startTestRelay(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "relay-*")
	assert.NilError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "r.sock")
	ln, err := net.Listen("unix", socketPath)
	assert.NilError(t, err)
	srv := &http.Server{Handler: Handler(2 * time.Second)}
	go func() {
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
	})
	return socketPath
}

func TestRelayHealthEndpoint(t *testing.T) {
	socketPath := startTestRelay(t)
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socketPath)
			},
		},
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost"+HealthPath, http.NoBody)
	assert.NilError(t, err)
	resp, err := client.Do(req)
	assert.NilError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	assert.NilError(t, err)
	assert.Equal(t, resp.StatusCode, http.StatusOK)
	assert.Equal(t, string(body), "ready")
}

func TestRelayConnectTunnelsTrafficAndHalfClose(t *testing.T) {
	socketPath := startTestRelay(t)

	// Echo server that replies only after reading client EOF (verifies half-close).
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NilError(t, err)
	defer func() { _ = echoLn.Close() }()
	go func() {
		conn, acceptErr := echoLn.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		data, _ := io.ReadAll(conn)
		_, _ = conn.Write(append([]byte("echo:"), data...))
	}()

	conn, err := DialContext(t.Context(), socketPath, echoLn.Addr().String())
	assert.NilError(t, err)
	defer func() { _ = conn.Close() }()

	_, err = io.WriteString(conn, "hello world")
	assert.NilError(t, err)
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		assert.NilError(t, cw.CloseWrite())
	}
	reply, err := io.ReadAll(conn)
	assert.NilError(t, err)
	assert.Equal(t, string(reply), "echo:hello world")
}

func TestRelayDistinguishesConnectionRefused(t *testing.T) {
	socketPath := startTestRelay(t)

	// Reserve and immediately close a local port so dialing it yields ECONNREFUSED.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NilError(t, err)
	closedAddr := ln.Addr().String()
	assert.NilError(t, ln.Close())

	_, err = DialContext(t.Context(), socketPath, closedAddr)
	assert.Assert(t, err != nil)
	assert.Assert(t, IsConnectionRefused(err), "expected connection refused, got: %v", err)
	assert.Assert(t, errors.Is(err, ErrConnectionRefused))
}

func TestRelayRejectsInvalidTarget(t *testing.T) {
	socketPath := startTestRelay(t)
	_, err := DialContext(t.Context(), socketPath, "example.com:80")
	assert.ErrorContains(t, err, "invalid relay target")
}

func TestRelayClosesIdleUpstreamWhenClientDisconnects(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "relay-*")
	assert.NilError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "r.sock")
	ln, err := net.Listen("unix", socketPath)
	assert.NilError(t, err)

	handlerDone := make(chan struct{}, 1)
	inner := newHandler(2*time.Second, 100*time.Millisecond)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { handlerDone <- struct{}{} }()
		inner.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	// Upstream accepts and stays completely idle (never reads or closes), like an idle SSE handler.
	idleLn, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NilError(t, err)
	defer func() { _ = idleLn.Close() }()
	releaseIdle := make(chan struct{})
	defer close(releaseIdle)
	go func() {
		conn, acceptErr := idleLn.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		<-releaseIdle
	}()

	conn, err := DialContext(t.Context(), socketPath, idleLn.Addr().String())
	assert.NilError(t, err)
	assert.NilError(t, conn.Close())

	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("relay handler leaked on idle upstream after client disconnect")
	}
}
