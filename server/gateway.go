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

package serve

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/http/httputil"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/compose/v5/server/relay"
)

const (
	gatewayStateHeader = "X-Compose-Gateway"

	autostartContainerTimeout = 60 * time.Second
	autostartBuildTimeout     = 10 * time.Minute
	autostartErrorTTL         = 10 * time.Second
	autostartCrashWindow      = 30 * time.Second
	autostartMaxRapidStarts   = 3
	autostartEntryTTL         = 2 * time.Minute
)

var (
	gatewayHostPattern   = regexp.MustCompile(`^(?:[a-z0-9][a-z0-9_-]*(?:\.[a-z0-9][a-z0-9_-]*)?\.localhost|[a-z0-9][a-z0-9_-]*\.app\.localhost)$`)
	appAliasPortPattern  = regexp.MustCompile(`^(.*)--p([1-9]\d{0,4})$`)
	appAliasNamedPattern = regexp.MustCompile(`^(.*)--n([a-z0-9][a-z0-9_-]*)$`)
)

type appGateway struct {
	app            *serverApp
	relaySocket    string
	trustForwarded bool
	dialFn         func(ctx context.Context, addr string) (net.Conn, error)
	transport      *http.Transport
	autostart      *serviceAutostart
	ctx            context.Context
	cancel         context.CancelFunc
}

func newAppGateway(app *serverApp, relaySocket string, trustForwarded bool) *appGateway {
	ctx, cancel := context.WithCancel(context.Background())
	g := &appGateway{
		app:            app,
		relaySocket:    relaySocket,
		trustForwarded: trustForwarded,
		autostart:      newServiceAutostart(),
		ctx:            ctx,
		cancel:         cancel,
	}
	g.transport = &http.Transport{
		DialContext: func(dialCtx context.Context, _, addr string) (net.Conn, error) {
			return g.dialContainer(dialCtx, addr)
		},
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 0,
	}
	return g
}

func (g *appGateway) close() {
	g.cancel()
	g.transport.CloseIdleConnections()
}

func (g *appGateway) dialContainer(ctx context.Context, addr string) (net.Conn, error) {
	if g.dialFn != nil {
		return g.dialFn(ctx, addr)
	}
	if g.relaySocket != "" {
		return relay.DialContext(ctx, g.relaySocket, addr)
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return dialer.DialContext(ctx, "tcp", addr)
}

func (g *appGateway) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	name, port, hostname, ok := parseGatewayHost(req.Host)
	if !ok {
		writeGatewayError(w, req, http.StatusForbidden, "invalid_app_host",
			"Unrecognized app host. Open the app from Compose to use its current local address.")
		return
	}

	route, err := g.app.resolveRoute(req.Context(), name, port)
	if err != nil {
		status := statusCodeForError(err)
		writeGatewayError(w, req, status, gatewayErrorCodeForStatus(status), err.Error())
		return
	}
	if route.Protocol != "" && route.Protocol != "http" {
		writeGatewayError(w, req, http.StatusNotFound, "app_route_unavailable",
			fmt.Sprintf("Unsupported Compose application protocol: %s", route.Protocol))
		return
	}

	switch route.State {
	case "uncreated", "created", "exited", "stopped":
		g.handleAutostart(w, req, route)
		return
	case "restarting":
		writeGatewayStarting(w, req, route.Service, "restarting", "Restarting…")
		return
	case "running":
	default:
		writeGatewayError(w, req, http.StatusServiceUnavailable, "app_route_unavailable",
			"Container is not available for application routing.")
		return
	}

	if route.Address == "" {
		writeGatewayError(w, req, http.StatusServiceUnavailable, "container_network_unavailable",
			"Container network address is unavailable.")
		return
	}
	g.proxyToContainer(w, req, route, hostname)
}

func (g *appGateway) handleAutostart(w http.ResponseWriter, req *http.Request, route routeResponse) {
	startErr := g.autostart.ensureStarted(route, func() {
		timeout := autostartBuildTimeout
		if route.Container != "" {
			timeout = autostartContainerTimeout
		}
		startCtx, cancel := context.WithTimeout(g.ctx, timeout)
		defer cancel()

		var err error
		if route.Container != "" {
			_, err = g.app.startContainer(startCtx, route.Project, containerActionRequest{
				Path:      route.ConfigFiles,
				Container: route.Container,
			})
		} else {
			// Opening an uncreated service uses additive scoped up so missing
			// dependencies are created and started without removing or recreating
			// any existing resources.
			_, err = g.app.upProject(startCtx, upRequest{
				Project:  route.Project,
				Path:     route.ConfigFiles,
				Services: []string{route.Service},
				additive: true,
			})
		}
		g.autostart.finish(route, err)
	})
	if startErr != nil {
		writeGatewayError(w, req, http.StatusServiceUnavailable, "app_start_failed", startErr.Error())
		return
	}
	writeGatewayStarting(w, req, route.Service, "starting", "Starting…")
}

func (g *appGateway) proxyToContainer(w http.ResponseWriter, req *http.Request, route routeResponse, hostname string) {
	targetAddr := net.JoinHostPort(route.Address, strconv.Itoa(route.Target))
	forwardedHost := g.forwardedHost(req, hostname)
	forwardedProto := g.forwardedProto(req)

	proxy := &httputil.ReverseProxy{
		Transport:     g.transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = targetAddr
			pr.Out.Host = forwardedHost
			pr.Out.Header.Del("Forwarded")
			pr.Out.Header.Del("X-Forwarded-For")
			pr.Out.Header.Set("X-Forwarded-Host", forwardedHost)
			pr.Out.Header.Set("X-Forwarded-Proto", forwardedProto)
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del(gatewayStateHeader)
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				return
			}
			if relay.IsConnectionRefused(err) {
				writeGatewayStarting(rw, r, route.Service, "starting",
					fmt.Sprintf("Waiting for %s to listen on port %d…", route.Service, route.Target))
				return
			}
			g.app.invalidateRouteCache()
			writeGatewayError(rw, r, http.StatusServiceUnavailable, "container_connection_failed",
				"Could not connect to the app container. Check that the app is running and listening on its Compose target port.")
		},
	}
	proxy.ServeHTTP(w, req)
}

func (g *appGateway) forwardedHost(req *http.Request, hostname string) string {
	if g.trustForwarded {
		if candidate := strings.TrimSpace(req.Header.Get("X-Forwarded-Host")); isMatchingHost(candidate, hostname) {
			return candidate
		}
	}
	return req.Host
}

func (g *appGateway) forwardedProto(req *http.Request) string {
	if g.trustForwarded && strings.EqualFold(req.Header.Get("X-Forwarded-Proto"), "https") {
		return "https"
	}
	return "http"
}

func isMatchingHost(candidate, hostname string) bool {
	if strings.EqualFold(candidate, hostname) {
		return true
	}
	host, port, err := net.SplitHostPort(candidate)
	if err != nil || !strings.EqualFold(host, hostname) {
		return false
	}
	p, err := strconv.Atoi(port)
	return err == nil && p >= 1 && p <= 65535
}

// parseGatewayHost extracts the Compose service selector and optional port
// selector from a request Host header.
func parseGatewayHost(rawHost string) (name, port, hostname string, ok bool) {
	hostname = strings.ToLower(stripHostPort(strings.TrimSpace(rawHost)))
	if hostname == "" || hostname == "api.moby.localhost" || !gatewayHostPattern.MatchString(hostname) {
		return "", "", "", false
	}
	if alias, isAlias := strings.CutSuffix(hostname, ".app.localhost"); isAlias {
		if match := appAliasPortPattern.FindStringSubmatch(alias); match != nil {
			return match[1], match[2], hostname, true
		}
		if match := appAliasNamedPattern.FindStringSubmatch(alias); match != nil {
			return match[1], match[2], hostname, true
		}
		return alias, "", hostname, true
	}
	labels := strings.Split(hostname, ".")
	if len(labels) == 3 {
		return labels[0], labels[1], hostname, true
	}
	return labels[0], "", hostname, true
}

func stripHostPort(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

type autostartEntry struct {
	running      bool
	err          error
	doneAt       time.Time
	recentStarts []time.Time
}

type serviceAutostart struct {
	mu      sync.Mutex
	entries map[string]*autostartEntry
}

func newServiceAutostart() *serviceAutostart {
	return &serviceAutostart{entries: map[string]*autostartEntry{}}
}

func autostartKey(route routeResponse) string {
	return route.Project + "\x00" + route.Service + "\x00" + strconv.Itoa(route.Number)
}

func (s *serviceAutostart) ensureStarted(route routeResponse, run func()) error {
	now := time.Now()
	key := autostartKey(route)
	s.mu.Lock()
	for k, existing := range s.entries {
		if !existing.running && now.Sub(existing.doneAt) > autostartEntryTTL {
			delete(s.entries, k)
		}
	}
	entry, ok := s.entries[key]
	if ok {
		if entry.running {
			s.mu.Unlock()
			return nil
		}
		if entry.err != nil && now.Sub(entry.doneAt) < autostartErrorTTL {
			err := entry.err
			s.mu.Unlock()
			return err
		}
		entry.recentStarts = pruneTimestamps(entry.recentStarts, now.Add(-autostartCrashWindow))
		if len(entry.recentStarts) >= autostartMaxRapidStarts {
			s.mu.Unlock()
			return fmt.Errorf("service %q exited repeatedly after starting; check its logs in Compose", route.Service)
		}
	} else {
		entry = &autostartEntry{}
		s.entries[key] = entry
	}
	entry.running = true
	entry.err = nil
	entry.recentStarts = append(entry.recentStarts, now)
	s.mu.Unlock()

	go run()
	return nil
}

func (s *serviceAutostart) finish(route routeResponse, err error) {
	key := autostartKey(route)
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entries[key]
	entry.running = false
	entry.err = err
	entry.doneAt = time.Now()
}

func pruneTimestamps(times []time.Time, cutoff time.Time) []time.Time {
	kept := times[:0]
	for _, ts := range times {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	return kept
}

func gatewayErrorCodeForStatus(status int) string {
	switch status {
	case http.StatusServiceUnavailable:
		return "docker_unavailable"
	case http.StatusConflict:
		return "app_route_ambiguous"
	case http.StatusBadRequest:
		return "invalid_app_host"
	default:
		return "app_service_not_found"
	}
}

func wantsHTMLResponse(req *http.Request) bool {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return false
	}
	if req.Header.Get("Upgrade") != "" {
		return false
	}
	accept := req.Header.Get("Accept")
	if accept == "" {
		return true
	}
	return strings.Contains(accept, "text/html") || strings.Contains(accept, "*/*")
}

func writeGatewayStarting(w http.ResponseWriter, req *http.Request, service, state, message string) {
	w.Header().Set(gatewayStateHeader, "starting")
	w.Header().Set("Retry-After", "2")
	payload := map[string]any{
		"app":     service,
		"state":   state,
		"message": message,
	}
	title := service + " · Starting"
	if state == "restarting" {
		title = service + " · Restarting"
	}
	writeGatewayResponse(w, req, http.StatusServiceUnavailable, service, title, message, "", false, payload)
}

func writeGatewayError(w http.ResponseWriter, req *http.Request, status int, code, message string) {
	payload := map[string]any{
		"ok":      false,
		"error":   code,
		"host":    req.Host,
		"message": message,
	}
	detail := fmt.Sprintf("Compose gateway\n%s\n%d · %s", req.Host, status, code)
	writeGatewayResponse(w, req, status, "Unable to open app", "Unable to open app · Compose", message, detail, true, payload)
}

func writeGatewayResponse(w http.ResponseWriter, req *http.Request, status int, heading, title, message, detail string, failed bool, payload map[string]any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")

	if !wantsHTMLResponse(req) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if req.Method != http.MethodHead {
			_ = json.NewEncoder(w).Encode(payload)
		}
		return
	}

	nonce := randomNonce()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy",
		fmt.Sprintf("default-src 'none'; script-src 'nonce-%s'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'", nonce))
	w.WriteHeader(status)
	if req.Method == http.MethodHead {
		return
	}

	spinnerHTML := `<div id="startup-spinner" class="loader" aria-hidden="true"></div>`
	actionHTML := `<button id="startup-cancel" type="button">Cancel</button>`
	scriptHTML := fmt.Sprintf(`<script nonce=%q>%s</script>`, nonce, gatewayRetryScript)
	busy := "true"
	if failed {
		spinnerHTML = ""
		actionHTML = `<a href="">Try again</a>`
		scriptHTML = ""
		busy = "false"
	}
	detailHTML := ""
	if detail != "" {
		detailHTML = `<p>` + html.EscapeString(detail) + `</p>`
	}

	_, _ = fmt.Fprintf(w, gatewayPageTemplate,
		html.EscapeString(title),
		busy,
		spinnerHTML,
		html.EscapeString(heading),
		html.EscapeString(message),
		detailHTML,
		actionHTML,
		scriptHTML,
	)
}

func randomNonce() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

const gatewayRetryScript = `
let cancelled = false;
const timer = setTimeout(() => { if (!cancelled) window.location.reload(); }, 2000);
document.getElementById('startup-cancel').addEventListener('click', () => {
  cancelled = true;
  clearTimeout(timer);
  document.getElementById('startup-main').setAttribute('aria-busy', 'false');
  document.getElementById('startup-spinner').hidden = true;
  document.getElementById('startup-status').textContent = 'Automatic retry cancelled. Reload this page to try again.';
  const button = document.getElementById('startup-cancel');
  button.disabled = true;
  button.textContent = 'Cancelled';
});
`

const gatewayPageTemplate = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>%s</title>
  <style>
    :root { color-scheme: dark; --background: #000000; --text: #f5f5f5; --muted: #a3a3a3; --track: #262626; }
    * { box-sizing: border-box; }
    body {
      margin: 0; min-height: 100vh; min-height: 100svh; display: grid; place-items: center; padding: 32px;
      background: var(--background); color: var(--text); font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
    }
    main { width: min(100%%, 400px); text-align: center; }
    .loader { width: 28px; height: 28px; margin: 0 auto 28px; border: 2px solid var(--track); border-top-color: var(--text); border-radius: 50%%; animation: spin 1s linear infinite; }
    h1 { margin: 0; font-size: clamp(24px, 5vw, 32px); font-weight: 500; letter-spacing: -.03em; overflow-wrap: anywhere; }
    p { margin: 12px 0 0; color: var(--muted); font-size: 14px; line-height: 1.6; white-space: pre-wrap; overflow-wrap: anywhere; }
    a { display: inline-block; margin-top: 24px; color: var(--text); text-underline-offset: 4px; }
    button { margin-top: 24px; padding: 8px 18px; border: 1px solid var(--track); border-radius: 6px; background: transparent; color: var(--text); font: inherit; font-size: 14px; cursor: pointer; }
    button:hover:not(:disabled) { background: var(--track); }
    button:disabled { color: var(--muted); cursor: default; }
    a:focus-visible, button:focus-visible { outline: 2px solid var(--text); outline-offset: 6px; }
    @keyframes spin { to { transform: rotate(360deg); } }
    @media (prefers-reduced-motion: reduce) { .loader { animation: none; } }
  </style>
</head>
<body>
  <main id="startup-main" aria-busy="%s" aria-live="polite">
    %s
    <h1>%s</h1>
    <p id="startup-status" role="status">%s</p>
    %s
    %s
  </main>
  %s
</body>
</html>`
