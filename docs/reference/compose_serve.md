# docker compose serve

<!---MARKER_GEN_START-->
Serve a Compose HTTP API over a unix socket or TCP port

### Options

| Name                  | Type          | Default                            | Description                                                                                             |
|:----------------------|:--------------|:-----------------------------------|:--------------------------------------------------------------------------------------------------------|
| `--allowed-origins`   | `stringArray` |                                    | Allowed CORS origins; repeat the flag to allow multiple origins                                         |
| `--dry-run`           | `bool`        |                                    | Execute command in dry run mode                                                                         |
| `--exclude`           | `stringArray` | `[.gocache,node_modules,.jj,.git]` | Directory names to exclude while crawling                                                               |
| `--gateway-port`      | `int`         | `0`                                | TCP port on 127.0.0.1 for the HTTP application gateway                                                  |
| `--gateway-socket`    | `string`      |                                    | Unix socket path for the HTTP application gateway                                                       |
| `--guest-allow-path`  | `stringArray` |                                    | Guest-local bind source directory allowed without host path translation; repeat to allow multiple paths |
| `--guest-stacks-path` | `string`      |                                    | Translate stack bind sources to this guest directory                                                    |
| `--max-depth`         | `int`         | `4`                                | Maximum directory depth to crawl for Compose files                                                      |
| `-p`, `--port`        | `int`         | `0`                                | Listen on the given TCP port instead of a unix socket                                                   |
| `--relay-socket`      | `string`      |                                    | Unix socket path of the guest CONNECT relay (dials containers directly when omitted)                    |
| `--socket`            | `string`      |                                    | Unix socket path (defaults to DIR/compose.sock)                                                         |


<!---MARKER_GEN_END-->

With `--guest-stacks-path`, project paths must resolve inside the served folder,
including absolute paths and symlink targets. Default Compose files are selected
only from the requested directory; the server does not search its parents.
Existing containers whose configuration labels use an alias of the same files
retain their ownership.

### Project names and copies

The server never renames anything: project, container, volume and network names
are exactly what the Compose file produces, and one project name belongs to one
directory. Containers are always selected by project name, never by path, so a
moved directory keeps managing its containers.

A directory inside a jj checkout below the served folder gets a project ID. The
checkout is the nearest parent with a `.jj` directory; the served folder itself
and anything above it are never inspected. The ID is created on first load in
`.jj/xe-project-id` and recorded on created containers as the
`dev.xe.project-id` label. Directories outside a checkout run as plain Compose,
with a warning.

Two variables are available for interpolation in Compose files:

| Variable            | Main checkout | Workspace or local fork | Outside a checkout | `docker compose` CLI |
|:--------------------|:--------------|:------------------------|:-------------------|:---------------------|
| `XE_PROJECT_ID`     | `9d3e07aa`    | `4f2a91c7`              | empty              | unset                |
| `XE_PROJECT_SUFFIX` | empty         | `-4f2a91c7`             | empty              | unset                |

Use the same expression in every copy of the Compose file.
With `name: shop${XE_PROJECT_SUFFIX--local}`, only the main checkout keeps
`shop`. Linked workspaces and local forks each get a name like `shop-4f2a91c7`.
A local fork has a Git `origin` that is a filesystem path or local `file://`
URL. The source can be a bare repository or a checkout anywhere, including
inside the VM. Moving or deleting the source leaves the suffix unchanged.
Changing the origin from local to remote clears the suffix.

If several checkouts are peers, for example two clones of the same remote,
use `name: shop-${XE_PROJECT_ID:-local}` everywhere, including workspaces.
Both examples produce `shop-local` when the CLI is run by hand.
Explicit `container_name` and volume or network names should include
`${COMPOSE_PROJECT_NAME}`.

`up`, `watch` and starting a single service return 409 and change nothing when:

- a container of that project name carries a different project ID;
- a container of that project name was created from a different directory that
  still exists;
- an explicitly named volume was created for a different project.

When several directories declare one project name, `/ls` lists it once with the
conflict as `Reason`, and `up` by name returns 409 until the copies have their
own names. A directory that only shares the name cannot stop or remove the
owner's containers by its path either; the owner's path and the project name
alone still reach them.

The optional `group` field in `/ls` is a display hint derived from an
interpolated name. When a name changes, existing containers retain the old
name. The old row has `containersOnly: true`. Use
`/ps/{project}?containersOnly=true` to list its containers directly.
Use the new project for builds and watches.

When a project's Compose files no longer exist anywhere, `/ls` reports them as
`MissingConfigFiles`. `stop`, `down`, `rm`, `ps`, `logs` and starting the
existing containers keep working by project name; `up --build` and `watch`
need the files and return 404.

### Application gateway

Pass `--gateway-socket` (Unix socket, for use behind a host front door) or
`--gateway-port` (TCP port on `127.0.0.1`, for standalone use) to serve HTTP
application routing and autostart on a listener separate from the Compose API.
Requests addressed to `<service>[_<project>][_<n>][.<port>].localhost` (or
`<service>[--p<port>|--n<name>].app.localhost`) resolve to the matching service
and first TCP port in Compose file order (including `expose` entries without a
host binding). Stopped containers are started on demand and return a `503`
starting page until ready. Uncreated services return `503` until explicitly
created via `up`, `watch`, or **Start** in the Web UI. The CLI `start`
command only starts existing containers. Pass `--relay-socket` to tunnel container
connections through `compose-relay` inside a VM; when omitted, container IPs
are dialed directly.

### Web UI

`make webui` copies the static build of `web-ui` into the server, and the next
build embeds it. It is served at `/webui/` and uses the API on the same origin.

Discovered folders whose Compose configuration fails to load are listed with
status `error` and the load error as `Reason`. Actions that need the
configuration, such as `up`, return that error. Actions on existing containers,
such as `ps`, `stop` and `down`, still work by project name.

A build context can reference a service that is disabled by a profile, such as
a shared base image built only through `additional_contexts: {base: service:base}`.
The base service is built when needed, but no container is created for it.

Compose configurations remain trusted host input. Their env files, includes and
build contexts use Compose's normal host access; restricting the initial project
path and guest bind sources does not sandbox those resource reads.
