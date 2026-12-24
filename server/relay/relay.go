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

// Package relay provides a stateless HTTP CONNECT byte relay over a Unix
// domain socket so a host-side gateway can dial container IPs inside a VM.
package relay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"syscall"
	"time"
)

const (
	// HealthPath is the GET endpoint checked by the launcher to confirm the
	// guest relay is listening on the exposed Unix socket.
	HealthPath = "/health"

	errorHeader = "X-Relay-Error"

	errorCodeRefused     = "connection_refused"
	errorCodeTimeout     = "timeout"
	errorCodeUnreachable = "unreachable"

	defaultDialTimeout      = 5 * time.Second
	defaultHandshakeTimeout = 10 * time.Second
	defaultHalfCloseDrain   = 5 * time.Second
)

var (
	// ErrConnectionRefused indicates the target IP was reachable inside the VM,
	// but nothing was listening on the target port yet.
	ErrConnectionRefused = errors.New("connection refused")
	// ErrTimeout indicates dialing the target timed out.
	ErrTimeout = errors.New("dial timed out")
	// ErrUnreachable indicates the target could not be reached.
	ErrUnreachable = errors.New("target unreachable")
)

// IsConnectionRefused reports whether err represents a TCP connection refusal,
// either from a direct dial or forwarded through the relay.
func IsConnectionRefused(err error) bool {
	return errors.Is(err, ErrConnectionRefused) || errors.Is(err, syscall.ECONNREFUSED)
}

// Handler returns an http.Handler that serves HealthPath and tunnels HTTP
// CONNECT <ip>:<port> requests to TCP addresses reachable from this process.
func Handler(dialTimeout time.Duration) http.Handler {
	return newHandler(dialTimeout, defaultHalfCloseDrain)
}

func newHandler(dialTimeout, drainTimeout time.Duration) http.Handler {
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}
	if drainTimeout <= 0 {
		drainTimeout = defaultHalfCloseDrain
	}
	dialer := &net.Dialer{Timeout: dialTimeout}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && req.URL.Path == HealthPath {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, "ready")
			return
		}
		if req.Method != http.MethodConnect {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		handleConnect(w, req, dialer, drainTimeout)
	})
}

func handleConnect(w http.ResponseWriter, req *http.Request, dialer *net.Dialer, drainTimeout time.Duration) {
	addrPort, err := netip.ParseAddrPort(req.Host)
	if err != nil || !addrPort.Addr().IsValid() || addrPort.Port() == 0 {
		http.Error(w, "invalid target address", http.StatusBadRequest)
		return
	}
	upstream, err := dialer.DialContext(req.Context(), "tcp", addrPort.String())
	if err != nil {
		writeDialError(w, err)
		return
	}
	defer func() { _ = upstream.Close() }()

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	client, bufRW, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer func() { _ = client.Close() }()

	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	pipe(client, bufRW.Reader, upstream, drainTimeout)
}

func writeDialError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		w.Header().Set(errorHeader, errorCodeRefused)
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	case isTimeout(err):
		w.Header().Set(errorHeader, errorCodeTimeout)
		http.Error(w, err.Error(), http.StatusGatewayTimeout)
	default:
		w.Header().Set(errorHeader, errorCodeUnreachable)
		http.Error(w, err.Error(), http.StatusBadGateway)
	}
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

type closeWriter interface {
	CloseWrite() error
}

func pipe(client net.Conn, clientReader *bufio.Reader, upstream net.Conn, drainTimeout time.Duration) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		var src io.Reader = client
		if clientReader.Buffered() > 0 {
			src = io.MultiReader(io.LimitReader(clientReader, int64(clientReader.Buffered())), client)
		}
		_, err := io.Copy(upstream, src)
		finishDirection(upstream, err, drainTimeout)
	}()
	go func() {
		defer wg.Done()
		_, err := io.Copy(client, upstream)
		finishDirection(client, err, drainTimeout)
	}()
	wg.Wait()
}

func finishDirection(peer net.Conn, copyErr error, drainTimeout time.Duration) {
	if copyErr != nil {
		_ = peer.Close()
		return
	}
	if cw, ok := peer.(closeWriter); ok {
		_ = cw.CloseWrite()
	}
	// Bound how long an idle peer (such as an SSE upstream that never reads
	// EOF) can hold the reverse copy open after this side has closed.
	_ = peer.SetReadDeadline(time.Now().Add(drainTimeout))
}

// DialContext opens a raw TCP tunnel to target (<ip>:<port>) through the relay
// listening at socketPath.
func DialContext(ctx context.Context, socketPath, target string) (net.Conn, error) {
	addrPort, err := netip.ParseAddrPort(target)
	if err != nil || !addrPort.Addr().IsValid() || addrPort.Port() == 0 {
		return nil, fmt.Errorf("invalid relay target %q", target)
	}
	dialer := net.Dialer{Timeout: defaultDialTimeout}
	conn, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("dial relay %s: %w", socketPath, err)
	}

	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	deadline := time.Now().Add(defaultHandshakeTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)

	established, err := handshake(conn, addrPort.String())
	if !stopCancel() {
		// Context was cancelled concurrently; close and report context error.
		_ = conn.Close()
		return nil, ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return established, nil
}

func handshake(conn net.Conn, target string) (net.Conn, error) {
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		return nil, fmt.Errorf("send relay CONNECT: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return nil, fmt.Errorf("read relay response: %w", err)
	}
	if resp.StatusCode == http.StatusOK {
		if br.Buffered() == 0 {
			return conn, nil
		}
		return &bufferedConn{Conn: conn, reader: br}, nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	_ = resp.Body.Close()
	return nil, classifyResponseError(resp.Header.Get(errorHeader), resp.StatusCode, string(body))
}

func classifyResponseError(code string, status int, detail string) error {
	switch code {
	case errorCodeRefused:
		return fmt.Errorf("relay target refused connection: %w", ErrConnectionRefused)
	case errorCodeTimeout:
		return fmt.Errorf("relay target timed out: %w", ErrTimeout)
	default:
		if detail != "" {
			return fmt.Errorf("relay returned %d (%s): %w", status, detail, ErrUnreachable)
		}
		return fmt.Errorf("relay returned %d: %w", status, ErrUnreachable)
	}
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	if c.reader.Buffered() > 0 {
		return c.reader.Read(p)
	}
	return c.Conn.Read(p)
}

func (c *bufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(closeWriter); ok {
		return cw.CloseWrite()
	}
	return nil
}
