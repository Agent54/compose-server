# Compose Server

[![GitHub release](https://img.shields.io/github/v/release/Agent54/compose-server.svg?style=flat-square)](https://github.com/Agent54/compose-server/releases)
[![Build Status](https://img.shields.io/github/actions/workflow/status/Agent54/compose-server/ci.yml?label=ci&logo=github&style=flat-square)](https://github.com/Agent54/compose-server/actions?query=workflow%3Aci)

**Compose Server** ([`Agent54/compose-server`](https://github.com/Agent54/compose-server))
is a fork of [Docker Compose](https://github.com/docker/compose) that runs
Compose as a stateful-in-Docker, daemon-style HTTP server (`compose serve`)
with:

- A **versioned HTTP & SSE API** over Unix sockets or TCP (no CLI subprocess
  wrapper)
- An **embedded, sidebar-friendly Web UI** served directly from the binary at
  `/webui/`
- A **domain-first HTTP application gateway** (`*.localhost` /
  `*.app.localhost`) with on-demand wake-up for stopped containers and WebSocket
  support
- A lightweight **guest `CONNECT` relay** (`compose-relay`) for dialing
  container IPs inside a Linux VM without host port bindings
- **First-class file watching, multi-workspace/worktree isolation, and
  `uncreated` project management** built for local development and AI agent
  workflows

The binary remains a drop-in Docker Compose implementation: existing
`compose.yaml` files work unchanged, and symlinking it as a Docker CLI plugin
gives you the exact same `docker compose` CLI alongside `compose serve`.

## Table of Contents

- [Install](#install)
  - [mise](#mise)
  - [Homebrew](#homebrew)
  - [Xe Computer (all-in-one on macOS)](#xe-computer-all-in-one-on-macos)
  - [Direct binaries & building from source](#direct-binaries--building-from-source)
- [Quick Start with SmolVM](#quick-start-with-smolvm)
  - [1. Start a SmolVM Docker engine](#1-start-a-smolvm-docker-engine)
  - [2. Start Compose Server on top of the VM socket](#2-start-compose-server-on-top-of-the-vm-socket)
  - [3. Standalone usage on a local Docker socket](#3-standalone-usage-on-a-local-docker-socket)
  - [4. Multiple trust groups (one VM per boundary)](#4-multiple-trust-groups-one-vm-per-boundary)
- [Design Philosophy & Key Capabilities](#design-philosophy--key-capabilities)
- [How It Compares (vs. Docker Compose CLI, doco-cd, and Portainer)](#how-it-compares-vs-docker-compose-cli-doco-cd-and-portainer)
- [API & CLI Reference](#api--cli-reference)
- [Contributing](#contributing)

---

## Install

### mise

Prebuilt release archives (`compose-server-<os>-<arch>.tar.gz` / `.zip`,
containing `bin/compose`) are published on GitHub Releases and install directly
with [mise](https://mise.jdx.dev/):

```sh
mise use -g github:Agent54/compose-server
```

Or pin it in a project `mise.toml`, then trust the config (required in
non-interactive shells, CI, or paranoid mode; add `--worktrees` to share trust
across linked git worktrees) and install:

```toml
[tools]
"github:Agent54/compose-server" = "latest"
```

```sh
mise trust
mise install
```

### Homebrew

Install from the [`Agent54/homebrew-tap`](https://github.com/Agent54/homebrew-tap)
tap on macOS (`arm64`, `x86_64`) and Linux (`arm64`, `x86_64`). On Homebrew
6.0+, third-party tap formulae must be trusted before Homebrew will load them:

```sh
brew tap Agent54/tap
brew trust --formula Agent54/tap/compose-server
brew install Agent54/tap/compose-server
```

Or trust the entire tap once and install by short name:

```sh
brew tap Agent54/tap
brew trust --tap Agent54/tap
brew install compose-server
```

To also use the installed binary as the `docker compose` CLI plugin:

```sh
mkdir -p ~/.docker/cli-plugins
ln -sfn "$(command -v compose)" ~/.docker/cli-plugins/docker-compose
```

### Xe Computer (all-in-one on macOS)

If you want the complete local environment without wiring up a VM, TLS
certificates, or a local reverse proxy by hand, install
**[Xe Computer](https://github.com/Agent54/xe-computer-launcher)**
([latest release](https://github.com/Agent54/xe-computer-launcher/releases/latest)).

Xe Computer is a next-generation development environment and browser crossover
built around Compose Server. On macOS (Apple Silicon), it bundles and
supervises the full local stack out of the box:

- **SmolVM** running Docker (containerd image store + lazy BuildKit builder)
  and `compose-relay`
- **Compose Server** (`compose serve`) with the embedded Web UI integrated into
  its sidepanel browser workflow
- **Workerd** as the local HTTP/HTTPS front door (`compose-ui.localhost`,
  `*.localhost`, and `*.app.localhost` on ports `80/443` or `5196/5194` with a
  per-user local CA)

### Direct binaries & building from source

Raw binaries (`docker-compose-<os>-<arch>`,
`compose-server-<os>-<arch>.tar.gz`, and Linux guest
`compose-relay-linux-<arch>`) are attached to every
[GitHub Release](https://github.com/Agent54/compose-server/releases).

To build locally with the embedded Web UI (requires Go and Deno 2) and the
guest relay:

```sh
make build-with-webui   # outputs ./bin/build/docker-compose
make build-relay        # outputs ./bin/build/compose-relay
```

---

## Quick Start with SmolVM

On macOS (or anywhere you want clean VM-level isolation around a Docker
engine), we recommend running our temporary SmolVM fork,
**[`Agent54/smol-compose`](https://github.com/Agent54/smol-compose)**, which
packages our Docker Compose runtime changes while they are in the process of
being merged back upstream into SmolVM.

Each release of `Agent54/smol-compose` ships:

- `smolvm-<version>-darwin-arm64.tar.gz` — the host SmolVM runtime
  (`smolvm-bin`)
- `smolvm-<version>-docker-compose-darwin-arm64.smolmachine` — a ready-to-boot
  Linux VM image with `dockerd` (using the containerd image store) and BuildKit
  prepackaged

### 1. Start a SmolVM Docker engine

Download the runtime and base image from
[`Agent54/smol-compose/releases`](https://github.com/Agent54/smol-compose/releases).
The gateway example below requires an image that installs and starts
`compose-relay` inside the guest. Exposing a socket alone cannot start the
relay. Xe Computer's
[`launcher-runtime` build](https://github.com/Agent54/xe-computer-launcher/blob/main/macos/Makefile)
packages the relay into a derived `docker-compose.smolmachine` image.
From that repository, `make -C macos launcher-runtime` stages the image
at `macos/.build/smol-runtime/SmolRuntime/docker-compose.smolmachine`.
Run the example from that directory or adjust `--from` to point to the image.

For the API and Web UI alone, use the downloaded base image with `--from`,
omit the relay socket mapping and health check, and omit both gateway and
relay flags from the server commands.

```sh
mkdir -p "$HOME/stacks" "$HOME/.local/run"

smolvm-bin machine create \
  --name dev \
  --from ./docker-compose.smolmachine \
  --mem 4096 \
  --cpus 4 \
  --storage 40 \
  --net-backend virtio-net \
  --volume "$HOME/stacks:/stacks:rw" \
  --expose-socket "/var/run/docker.sock:$HOME/.local/run/dev-docker.sock" \
  --expose-socket "/run/xe/compose-relay.sock:$HOME/.local/run/dev-relay.sock"

smolvm-bin machine start --name dev
curl --fail --unix-socket "$HOME/.local/run/dev-relay.sock" http://localhost/health
```

Wait for the guest to boot and the relay health check to return `ready`
before using the gateway.

### 2. Start Compose Server on top of the VM socket

Point `DOCKER_HOST` at the VM's exposed Docker socket and launch
`compose serve` over your stacks folder:

```sh
DOCKER_HOST="unix://$HOME/.local/run/dev-docker.sock" \
  compose --no-classic-builder serve \
    --port 8094 \
    --gateway-port 5196 \
    --relay-socket "$HOME/.local/run/dev-relay.sock" \
    --guest-stacks-path /stacks \
    "$HOME/stacks"
```

What this gives you immediately:

- **Compose HTTP API:** `http://127.0.0.1:8094/v1.24/` (live self-describing
  JSON schema at `/`)
- **Embedded Web UI:** `http://127.0.0.1:8094/webui/`
- **Domain-first app gateway:** `http://<service>.localhost:5196/` (or
  `http://<service>_<project>.localhost:5196/` when two projects share a
  service name) — requests automatically wake already-created stopped
  containers on demand and proxy HTTP & WebSockets straight to the container IP
  via `compose-relay`. Create new services with `up`, `watch`, or **Start**
  in the Web UI first.

To run over private Unix sockets instead of loopback TCP (the recommended
pattern behind a host reverse proxy like Workerd, Caddy, or nginx):

```sh
DOCKER_HOST="unix://$HOME/.local/run/dev-docker.sock" \
  compose --no-classic-builder serve \
    --socket "$HOME/.local/run/dev-compose.sock" \
    --gateway-socket "$HOME/.local/run/dev-gateway.sock" \
    --relay-socket "$HOME/.local/run/dev-relay.sock" \
    --guest-stacks-path /stacks \
    "$HOME/stacks"
```

### 3. Standalone usage on a local Docker socket

On Linux (or against any local Docker daemon where host paths match container
paths and container IPs are directly reachable), no VM path translation or
relay is required:

```sh
compose serve --port 8094 --gateway-port 5196 "$HOME/stacks"
```

### 4. Multiple trust groups (one VM per boundary)

Rather than paying the memory/boot overhead of one micro-VM per container *or*
throwing every untrusted tool and personal database into one giant Docker
daemon, run **one SmolVM + one `compose serve` per trust group** (for example
`personal`, `work`, and `agent-sandbox`):

```sh
# Trust group A: persistent personal / core services
DOCKER_HOST="unix://$HOME/.local/run/personal-docker.sock" \
  compose serve --socket "$HOME/.local/run/personal-compose.sock" \
    --guest-stacks-path /stacks "$HOME/stacks/personal"

# Trust group B: ephemeral agent workspaces with a bounded blast radius
DOCKER_HOST="unix://$HOME/.local/run/agents-docker.sock" \
  compose serve --socket "$HOME/.local/run/agents-compose.sock" \
    --guest-stacks-path /stacks "$HOME/stacks/agents"
```

Each VM has its own kernel, Docker daemon, network namespace, and disk —
scaling easily to dozens or hundreds of services per machine while keeping
compromise blast radius strictly scoped to the trust group.

---

## Design Philosophy & Key Capabilities

Compose Server was designed around a specific set of invariants for modern
local development and AI agent environments:

### Zero external state or database sync

There is **no SQLite/Postgres database, state file, or catalog sync layer**.
The filesystem (`compose.yaml` directories) and the Docker engine (containers,
labels, networks, volumes) are the entire source of truth. You can restart
`compose serve`, inspect or stop containers with plain `docker` CLI, or edit
files in your editor — nothing drifts out of sync and there is no state store
to corrupt or migrate.

### As few new concepts on top of Compose as possible — and no fewer

Standard Compose files stay standard Compose files. Compose Server **never
rewrites your project, container, volume, or network names behind your back**.
Everything you write in `compose.yaml` is what Docker runs. Where plain Compose
has a real gap (parallel checkout isolation, server-side watches, on-demand
routing), the surface is kept minimal and opt-in.

### Daemon & socket-first, like `dockerd` itself

Instead of wrapping the `docker compose` CLI in shell commands and scraping
stdout, `compose serve` embeds the Compose Go backend directly inside a
long-lived HTTP server with versioned routes (`/v1.24/...`) and SSE streaming
(`/logs`, `/builds/stream`, `/watch`, `/stats`, `/events`).

- **Unix sockets (`0600`) and loopback TCP:** Run on private Unix sockets or
  `127.0.0.1` ports, with a dedicated listener for the application gateway
  (`--gateway-socket` / `--gateway-port`) so untrusted app traffic and `Host`
  headers never touch the Compose control plane.
- **Self-describing API:** `GET /v1.24/` returns a machine-readable JSON schema
  generated directly from the registered routes, query parameters, and body
  fields.
- **Detached mutations & concurrent builds:** Mutating HTTP requests detach
  from client cancellation so closing a browser tab never leaves an `up` or
  `down` half-applied; `/up` supports `async: true` with live multiplexed build
  output over `/builds/stream` and per-build replay at `/builds/{id}/stream`.

### Built for agents, workspaces, and parallel identical Compose files

Agent workflows mix long-running persistent infrastructure (databases, proxies,
shared tools) with many short-lived worktrees/workspaces cloned from the same
repositories.

- **Checkout identity without name-rewriting magic:** Any directory inside a
  [Jujutsu (`.jj`)](https://github.com/jj-vcs/jj) checkout below the serve root
  gets a stable ID persisted in `.jj/xe-project-id` (recorded on containers as
  `dev.xe.project-id`) and exposed for standard Compose interpolation as
  `XE_PROJECT_ID` and `XE_PROJECT_SUFFIX`. Use the same expression in every
  copy of the Compose file.

  ```yaml
  name: shop${XE_PROJECT_SUFFIX--local}
  ```

  The main checkout runs as `shop`. Linked workspaces and clones whose Git
  `origin` is a local path or a local `file://` URL each get a
  suffix such as `-4f2a91c7`. Manual CLI invocations use `shop-local`.
  If several checkouts are peers (for example, both clone the same remote),
  use `name: shop-${XE_PROJECT_ID:-local}` in every copy, including linked
  workspaces. Outside jj, give each copy a distinct name.

  The sidebar groups projects by the literal part of an interpolated name.
  Each project retains its own containers, actions and watches. After a name
  change, the old row manages existing containers only. Use the new row to
  build, create or watch services.
- **Strict ownership enforcement:** Starting, modifying, exec'ing, committing,
  or removing containers from a rival directory that shares a project name,
  explicit `container_name`, non-external volume, or non-external network fails
  cleanly with `409 Conflict` before touching any resources.
- **Single-service operations & hierarchical locking:** `up`, `start`, `stop`,
  `rm`, and `watch` all support targeting individual services. Shared locks on
  already-running dependencies and exclusive locks on targeted/stopped services
  let parallel agents operate on independent services in the same stack without
  stepping on each other.
- **Moved and deleted folder resilience:** Containers are selected by project
  name, not brittle absolute paths. Moving a checkout keeps its containers
  manageable; deleting a folder surfaces `MissingConfigFiles` in `/ls` while
  keeping `ps`, `logs`, `stop`, `start`, `down`, and `rm` working by name.

### First-class `uncreated` state

Plain Docker only knows about containers after `compose up` has created them.
Compose Server crawls the served root (bounded by `--max-depth` and
`--exclude`) so every Compose folder is discoverable and manageable **simply by
existing on disk**:

- Uncreated projects and services appear immediately in `/ls` and `/ps` with
  state `uncreated`.
- Broken Compose files appear with status `error` and their exact load error as
  `Reason` instead of silently vanishing, while any already-running containers
  of that project remain manageable.
- Uncreated services stay visible and ready to launch from the UI or API, while
  HTTP route requests never auto-create them. Use `up`, `watch`, or **Start**
  in the Web UI to create them. The CLI `start` command and
  `POST /start/{project}` only start existing containers.

### Domain-first routing — stop thinking about host ports

98% of local development services are HTTP/WebSocket apps. Host port collisions
(`8080 already in use`) are an artifact of exposing everything on
`localhost:<port>`.

- **Zero host bindings required:** Any service with `ports:` *or* `expose:` is
  routable immediately at `<service>.localhost`,
  `<service>_<project>.localhost`, `<service>.<port-name>.localhost`, or
  `<service>.app.localhost` (for HTTPS behind a local front door). Parallel
  copies of the same Compose file never fight over host ports.
- **On-demand wake-up for stopped containers:** Hitting an already-created
  stopped container starts it on demand (with crash-loop protection) and serves
  an auto-retrying `503` HTML starting page for browsers (or JSON `503` for API
  clients), plus a waiting page while the container is up but not yet listening
  on its target port. Uncreated services return `503` (`app_service_not_created`)
  until explicitly created via `up`, `watch`, or **Start** in the Web UI.
- **VM-transparent networking:** With `--relay-socket`, the gateway dials
  container IPs inside a VM through the stateless `compose-relay` `CONNECT`
  tunnel — no per-container port forwarding rules needed.

### First-class real-time `watch` for instant feedback

Humans and agents need sub-second feedback when editing code in a folder — not
a `git commit -> push -> CI -> redeploy` loop.

- Watches run server-side as independent whole-project or per-service resources
  (`/watch/{project}`), streaming sync/rebuild status over SSE.
- Multiple services in the same project can be watched independently without
  blocking sibling services; stopping a watch never tears down containers.
- Explicit watch scopes (`watches` in `/ls`) prevent accidental silent
  cancellation of broader watches during service actions.

### Integrated, sidebar-native Web UI (not another desktop wrapper)

Compose Server embeds a static Svelte Web UI directly inside the single binary
at `/webui/` — no Electron shell, no separate frontend server, no version skew
between UI and daemon.

- **Scales down to sidebar width:** Designed to live cleanly in a narrow pane
  inside an IDE, an agent harness, or a browser sidepanel (such as Xe
  Computer's sidebrowser), as well as a full browser tab.
- **Full operational surface:** Live project/service tree, build output
  streaming, container logs + `/exec` output, `/top` process list with
  signal/kill, CPU/memory resource monitor, interactive browser shell support,
  and direct/gateway service links.

### Additional deliberate choices

- **BuildKit-only (`--no-classic-builder`):** Keeps builds fast, reproducible,
  and compatible with modern `additional_contexts` — including referencing
  profile-disabled build-only base services (`base: service:base`) without
  creating containers for them.
- **Bounded host-path containment for VMs:** `--guest-stacks-path` translates
  host bind mounts into the VM share and rejects path/symlink escapes outside
  the served folder; repeatable `--guest-allow-path` explicitly permits
  VM-local directories (such as `/storage/workspaces`) without host
  translation. *(Note: Compose files themselves remain trusted host input for
  `env_file`, `include`, and build contexts.)*
- **Bounded daemon memory:** In-memory build logs and exec histories
  automatically evict old finished records so a long-running local daemon stays
  lean all day.

---

## How It Compares (vs. Docker Compose CLI, doco-cd, and Portainer)

| Dimension | Compose Server | `docker compose` CLI | [doco-cd](https://github.com/kimdre/doco-cd) | [Portainer](https://www.portainer.io/) |
| --- | --- | --- | --- | --- |
| **Primary target** | Local dev, agent workspaces, sidebar-integrated control plane | Ad-hoc terminal commands & scripts | GitOps continuous delivery on remote servers | Multi-host / team web management UI (Docker, Swarm, K8s) |
| **Source of truth** | Local folders + Docker labels (zero external DB) | Local folder + Docker labels | Remote Git repo + webhook/poll state | Persistent internal DB + Docker/K8s APIs |
| **Feedback loop** | Instant local folder edits + server-side `watch` | Manual CLI invocation / foreground `watch` | Commit -> push -> webhook/poll -> deploy | Manual UI deploy or Git poll/webhook |
| **Interface** | Versioned HTTP/SSE API on Unix socket or TCP + embedded sidebar Web UI | CLI only (no daemon API or UI) | Webhook/daemon reconciler (no interactive UI) | Full web app + agent architecture |
| **Uncreated projects** | Visible in `/ls`, `/ps`, and UI. Use `up`, `watch`, or UI **Start** to create | Invisible until `up` creates containers | Deployed automatically from Git config | Requires creating/importing a stack in Portainer |
| **Parallel copies / workspaces** | First-class (`XE_PROJECT_ID` / `XE_PROJECT_SUFFIX`, strict ownership checks, per-service locks & watches) | Manual `-p` / env management; easy to overwrite sibling stacks | One deployment target per configured stack | Manual stack duplication in UI |
| **Routing & ports** | Built-in domain-first HTTP gateway (`*.localhost`) + `compose-relay`, no host ports required | Manual `ports:` mapping (frequent port conflicts) | External reverse proxy (Traefik/Caddy/etc.) | External reverse proxy or manual published ports |
| **Trust isolation** | Trust groups via separate VMs (e.g. SmolVM per group), one `compose serve` per VM socket | Single Docker daemon | Single host/daemon | RBAC & environments inside one control plane |

### Explicit Tradeoffs

Compose Server is intentionally **not** trying to replace every tool above:

- **Not a production GitOps reconciler (like `doco-cd`):** Compose Server does
  not pull Git branches, manage remote webhook deployments, or reconcile
  production servers on push. It operates directly on live local folders for
  instant edit-and-watch loops.
- **Not a multi-tenant team/cluster platform (like Portainer):** There is no
  user/RBAC database, Kubernetes/Swarm cluster federation, or remote agent
  fleet. Security comes from OS-level socket permissions (`0600` Unix sockets /
  loopback listeners) and VM boundaries per trust group.
- **Not a sandbox for untrusted Compose files:** While `--guest-stacks-path`
  constrains VM bind sources, Compose files still have normal host access
  during YAML loading (`env_file`, `include`, build contexts). Untrusted
  workloads belong inside their own VM boundary.
- **HTTP-first gateway:** Built-in domain routing targets HTTP and WebSockets
  (covering ~98% of local app traffic). Raw TCP/UDP protocols (databases,
  Redis, gRPC without HTTP) continue to work over Docker networks or explicit
  `ports:`.

---

## API & CLI Reference

- Full `compose serve` flags, checkout identity rules, moved-project semantics,
  and gateway routing syntax:
  **[`docs/reference/compose_serve.md`](docs/reference/compose_serve.md)**
- Live API route schema: start `compose serve` and fetch `GET /v1.24/`
- Embedded Web UI development & testing:
  **[`web-ui/README.md`](web-ui/README.md)**

---

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) and [AGENTS.md](AGENTS.md) for build,
test, linting, and DCO sign-off (`git commit -s`) guidelines.

Compose Server tracks upstream [docker/compose](https://github.com/docker/compose)
while keeping server, gateway, relay, and embedded UI additions cleanly
isolated under `server/`, `cmd/compose-relay/`, and `web-ui/`.
