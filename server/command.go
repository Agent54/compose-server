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
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/docker/cli/cli/command"
	dopts "github.com/docker/cli/opts"
	"github.com/docker/docker/api"
	engineserver "github.com/docker/docker/api/server"
	"github.com/docker/docker/api/server/middleware"
	"github.com/docker/docker/client"
	"github.com/spf13/cobra"

	"github.com/docker/compose/v5/internal"
	composeapi "github.com/docker/compose/v5/pkg/api"
	composepkg "github.com/docker/compose/v5/pkg/compose"
)

const defaultMaxDepth = 4

type serveConfig struct {
	rootDir         string
	socketPath      string
	gatewaySocket   string
	gatewayPort     int
	relaySocket     string
	guestStacksPath string
	guestAllowPaths []string
	maxDepth        int
	excludedDir     []string
	allowedOrigins  []string
}

// NewCommand creates the compose daemon command.
func NewCommand(dockerCli command.Cli, backendOptions func() []composepkg.Option) *cobra.Command {
	var (
		port            int
		socketPath      string
		gatewaySocket   string
		gatewayPort     int
		relaySocket     string
		guestStacksPath string
		guestAllowPaths []string
		maxDepth        int
		exclusions      []string
		allowedOrigins  []string
	)

	cmd := &cobra.Command{
		Use:   "serve [DIR]",
		Short: "Serve a Compose HTTP API over a unix socket or TCP port",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			backendOpts := backendOptions()
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			cfg := serveConfig{
				rootDir:         ".",
				socketPath:      socketPath,
				gatewaySocket:   gatewaySocket,
				gatewayPort:     gatewayPort,
				relaySocket:     relaySocket,
				guestStacksPath: guestStacksPath,
				guestAllowPaths: slices.Clone(guestAllowPaths),
				maxDepth:        maxDepth,
				excludedDir:     slices.Clone(exclusions),
				allowedOrigins:  slices.Clone(allowedOrigins),
			}
			if len(args) > 0 {
				cfg.rootDir = args[0]
			}
			if err := prepareServeEnvironment(&cfg); err != nil {
				return err
			}
			if cfg.guestStacksPath != "" {
				backendOpts = append(slices.Clone(backendOpts), composepkg.WithBindPathMapping(cfg.rootDir, cfg.guestStacksPath, cfg.guestAllowPaths...))
			}

			target, err := serveTargetForConfig(cfg, port)
			if err != nil {
				return err
			}
			gatewayTarget, err := gatewayTargetForConfig(cfg)
			if err != nil {
				return err
			}

			srv, err := newHTTPServer(target, gatewayTarget, cfg, func(extraOpts ...composepkg.Option) (composeapi.Compose, error) {
				opts := append(slices.Clone(backendOpts), composepkg.WithEventProcessor(noopEventProcessor{}))
				opts = append(opts, extraOpts...)
				return composepkg.NewComposeService(dockerCli, opts...)
			}, func() (statsRuntime, error) {
				return statsRuntime{
					client: dockerCli.Client(),
					osType: dockerCli.ServerInfo().OSType,
				}, nil
			}, func(format string, args ...any) {
				_, _ = fmt.Fprintf(dockerCli.Out(), format, args...)
			})
			if err != nil {
				return err
			}

			_, _ = fmt.Fprintf(dockerCli.Out(), "Compose API listening on %s\n", target.display())
			if gatewayTarget.network != "" {
				_, _ = fmt.Fprintf(dockerCli.Out(), "Application gateway listening on %s\n", gatewayTarget.display())
			}
			_, _ = fmt.Fprintf(dockerCli.Out(), "Serve root: %s\n", cfg.rootDir)
			_, _ = fmt.Fprintf(dockerCli.Out(), "Max depth: %d\n", cfg.maxDepth)
			_, _ = fmt.Fprintf(dockerCli.Out(), "Excluded dirs: %s\n", strings.Join(cfg.excludedDir, ", "))
			_, _ = fmt.Fprintf(dockerCli.Out(), "Allowed origins: %s\n", formatAllowedOrigins(cfg.allowedOrigins))
			_, _ = fmt.Fprintf(dockerCli.Out(), "Compose env: STACKS_PATH=%s HOST_UID=%s HOST_GID=%s\n", os.Getenv("STACKS_PATH"), os.Getenv("HOST_UID"), os.Getenv("HOST_GID"))
			return srv.run(ctx)
		},
	}
	cmd.Flags().IntVarP(&port, "port", "p", 0, "Listen on the given TCP port instead of a unix socket")
	cmd.Flags().StringVar(&socketPath, "socket", "", "Unix socket path (defaults to DIR/compose.sock)")
	cmd.Flags().StringVar(&gatewaySocket, "gateway-socket", "", "Unix socket path for the HTTP application gateway")
	cmd.Flags().IntVar(&gatewayPort, "gateway-port", 0, "TCP port on 127.0.0.1 for the HTTP application gateway")
	cmd.Flags().StringVar(&relaySocket, "relay-socket", "", "Unix socket path of the guest CONNECT relay (dials containers directly when omitted)")
	cmd.Flags().StringVar(&guestStacksPath, "guest-stacks-path", "", "Translate stack bind sources to this guest directory")
	cmd.Flags().StringArrayVar(&guestAllowPaths, "guest-allow-path", nil, "Guest-local bind source directory allowed without host path translation; repeat to allow multiple paths")
	cmd.Flags().IntVar(&maxDepth, "max-depth", defaultMaxDepth, "Maximum directory depth to crawl for Compose files")
	cmd.Flags().StringArrayVar(&exclusions, "exclude", slices.Clone(defaultExcludedDirs), "Directory names to exclude while crawling")
	cmd.Flags().StringArrayVar(&allowedOrigins, "allowed-origins", nil, "Allowed CORS origins; repeat the flag to allow multiple origins")
	return cmd
}

func newHTTPServer(target, gatewayTarget serveTarget, cfg serveConfig, backend backendFactory, stats statsRuntimeFactory, statusf func(string, ...any)) (*httpServer, error) {
	versionMiddleware, err := middleware.NewVersionMiddleware(internal.Version, api.DefaultVersion, api.MinSupportedAPIVersion)
	if err != nil {
		return nil, err
	}

	server := &engineserver.Server{}
	server.UseMiddleware(*versionMiddleware)

	app := newServerApp(cfg, backend, stats)
	if statusf != nil {
		app.warnf = statusf
		app.setWatchMirror(func(msg sseMessage) {
			statusf("%s\n", formatWatchMirrorMessage(msg))
		})
	}
	mux := server.CreateMux(context.Background(), newRouter(app))
	srv := &httpServer{
		target:  target,
		server:  &http.Server{Handler: wrapCORS(mux, cfg.allowedOrigins)},
		app:     app,
		statusf: statusf,
	}
	if gatewayTarget.network != "" {
		gateway := newAppGateway(app, cfg.relaySocket, gatewayTarget.network == "unix")
		srv.gateway = gateway
		srv.gatewayTarget = gatewayTarget
		srv.gatewayServer = &http.Server{Handler: gateway}
	}
	return srv, nil
}

func formatWatchMirrorMessage(msg sseMessage) string {
	if msg.Source != "" && msg.Source != composeapi.WatchLogger && msg.Source != composeapi.ResourceCompose {
		return fmt.Sprintf("watch[%s][%s][%s] %s", msg.Project, msg.Stream, msg.Source, msg.Message)
	}
	return fmt.Sprintf("watch[%s][%s] %s", msg.Project, msg.Stream, msg.Message)
}

func formatAllowedOrigins(origins []string) string {
	if len(origins) == 0 {
		return "(disabled)"
	}
	return strings.Join(origins, ", ")
}

func prepareServeEnvironment(cfg *serveConfig) error {
	root, err := filepath.Abs(cfg.rootDir)
	if err != nil {
		return fmt.Errorf("resolve serve root: %w", err)
	}
	cfg.rootDir = filepath.Clean(root)

	setDefaultEnv("STACKS_PATH", cfg.rootDir)
	setDefaultEnv("HOST_UID", strconv.Itoa(os.Getuid()))
	setDefaultEnv("HOST_GID", strconv.Itoa(os.Getgid()))
	return nil
}

func setDefaultEnv(key string, value string) {
	if _, ok := os.LookupEnv(key); ok {
		return
	}
	_ = os.Setenv(key, value)
}

type serveTarget struct {
	network string
	address string
}

func (t serveTarget) display() string {
	if t.network == "unix" {
		return "unix://" + t.address
	}
	return "http://" + t.address
}

func serveTargetForConfig(cfg serveConfig, port int) (serveTarget, error) {
	if port < 0 || port > 65535 {
		return serveTarget{}, fmt.Errorf("invalid port %d", port)
	}
	if port != 0 {
		return serveTarget{network: "tcp", address: fmt.Sprintf("127.0.0.1:%d", port)}, nil
	}

	if cfg.socketPath != "" {
		return serveTarget{network: "unix", address: cfg.socketPath}, nil
	}
	socketPath, err := socketPathForDir(cfg.rootDir)
	if err != nil {
		return serveTarget{}, err
	}
	return serveTarget{network: "unix", address: socketPath}, nil
}

func gatewayTargetForConfig(cfg serveConfig) (serveTarget, error) {
	if cfg.gatewayPort < 0 || cfg.gatewayPort > 65535 {
		return serveTarget{}, fmt.Errorf("invalid gateway port %d", cfg.gatewayPort)
	}
	if cfg.gatewaySocket != "" && cfg.gatewayPort != 0 {
		return serveTarget{}, fmt.Errorf("--gateway-socket and --gateway-port cannot both be set")
	}
	if cfg.gatewayPort != 0 {
		return serveTarget{network: "tcp", address: fmt.Sprintf("127.0.0.1:%d", cfg.gatewayPort)}, nil
	}
	if cfg.gatewaySocket != "" {
		return serveTarget{network: "unix", address: cfg.gatewaySocket}, nil
	}
	return serveTarget{}, nil
}

func socketPathForDir(dir string) (string, error) {
	if dir != "" {
		return filepath.Join(dir, "compose.sock"), nil
	}

	host, err := dopts.ParseHost(false, os.Getenv(client.EnvOverrideHost))
	if err != nil {
		return "", err
	}
	if host == "" {
		host = client.DefaultDockerHost
	}
	if path, ok := strings.CutPrefix(host, "unix://"); ok {
		return filepath.Join(filepath.Dir(path), "compose.sock"), nil
	}
	return filepath.Join(filepath.Dir("/var/run/docker.sock"), "compose.sock"), nil
}

func ensureSocketDir(socketPath string) error {
	return os.MkdirAll(filepath.Dir(socketPath), 0o755)
}

func mergeStacks(existing []composeapi.Stack, discovered []composeapi.Stack) []composeapi.Stack {
	indices := map[string]int{}
	hasDiscoveredConfig := map[string]bool{}
	merged := make([]composeapi.Stack, 0, len(existing)+len(discovered))
	for _, stack := range existing {
		merged = append(merged, stack)
		indices[stack.Name] = len(merged) - 1
	}
	for _, stack := range discovered {
		if index, ok := indices[stack.Name]; ok {
			// A discovered project owns one ordered config file list. Runtime state
			// supplies container status; failed loads and duplicates supply diagnostics
			// only and must never transfer ownership or concatenate files across
			// unrelated directories.
			if stack.Status != "error" && stack.ConfigFiles != "" && !hasDiscoveredConfig[stack.Name] {
				merged[index].ConfigFiles = stack.ConfigFiles
				merged[index].Group = stack.Group
				merged[index].CheckoutKind = stack.CheckoutKind
				hasDiscoveredConfig[stack.Name] = true
			}
			if stack.Reason != "" {
				merged[index].Reason = strings.TrimPrefix(merged[index].Reason+"\n"+stack.Reason, "\n")
			}
			continue
		}
		merged = append(merged, stack)
		indices[stack.Name] = len(merged) - 1
		if stack.Status != "error" && stack.ConfigFiles != "" {
			hasDiscoveredConfig[stack.Name] = true
		}
	}
	slices.SortFunc(merged, func(a, b composeapi.Stack) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
	return merged
}

func newDiscoveryOptions(cfg serveConfig) discoveryOptions {
	return discoveryOptions{
		rootDir:     cfg.rootDir,
		maxDepth:    cfg.maxDepth,
		excludedDir: slices.Clone(cfg.excludedDir),
	}
}
