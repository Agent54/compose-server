# sv

Everything you need to build a Svelte project, powered by [`sv`](https://github.com/sveltejs/cli).

## Creating a project

If you're seeing this, you've probably already done this step. Congrats!

```sh
# create a new project
npx sv create my-app
```

To recreate this project with the same configuration:

```sh
# recreate this project
deno run npm:sv@0.14.1 create --template minimal --types ts --add prettier eslint tailwindcss="plugins:typography,forms" sveltekit-adapter="adapter:static" devtools-json mcp="ide:opencode" --install deno .
```

## Developing

Install dependencies and start a local development server with Deno:

```sh
deno install --allow-scripts=npm:esbuild
deno task dev

# or start the server and open the app in a new browser tab
deno task dev -- --open
```

## Docker Compose

Run the UI in Docker:

```sh
docker compose up
```

For Docker Compose Watch:

```sh
docker compose watch
```

## Interactive shells

Container Shell actions and the header's VM Shell action open `/shell/index.html` in a new
browser tab. The terminal uses xterm.js with resize, Unicode, and screen reader support
enabled by default. Cmd/Ctrl+F opens Find; Escape dismisses it and restores focus. Header
actions and help use tooltips, with a neutral graphite palette shared by the command editor
and session menus. Stopped containers request a start before opening Bash, with
`sh` as a fallback for images without Bash. Normal clicks attach to the last persistent dtach
session; Cmd-click or New session creates another. The header dropdown shows each session's
name/number, command and cwd. Closing a tab only detaches; Close session explicitly deletes it.
The server determines the current container state.

When the live shell backend is unavailable, the UI uses a clearly marked browser-local demo
backend with saved simulated sessions. Demo commands never run on the container or VM.
The demo console handles arrow-key command history and cursor editing, with history saved
per session. This is separate from the command editor's History picker below the console.

Below xterm, a native command textarea supports browser selection, caret movement, undo,
paste, shell syntax highlighting, and multiline editing. Enter sends to the attached PTY;
Shift+Enter adds a line. Use ↑/↓ or the History picker to recall commands without executing
them. Repeated arrow presses open the picker and highlight the current command. Pin commands
to save them in localStorage and keep them above recent history. Pins are additional shortcuts;
every original history entry stays in its chronological position, including duplicates. Pins survive reloads and
sync between tabs for the same target. The editor keeps its own IndexedDB history across reloads, shared across sessions for
the same target and separated between demo/live backends. There is no entry cap or automatic
pruning; available browser storage still applies. This history is separate from Bash history
and terminal scrollback. Tab completions and folder selection are planned in the handover.

Real shell access requires the session/PTY backend described in
[the shell agent handover](docs/shell-handover.md), which includes the engine comparison,
HTTP/WebSocket contract, and work for the Compose, launcher, smolvm, and worker agents.

## Building

To create the production static assets:

```sh
deno install --frozen --allow-scripts=npm:esbuild
deno task check
deno task test
deno task build
```

The static adapter writes the complete site to `build/`, including `index.html` and
`_app/`. You can preview it with `deno task preview`. No Deno or Node server is needed
to serve the production files.

## CI and releases

The [Compose CI workflow](../.github/workflows/ci.yml) runs `deno task check`
and `deno task test` in the same Deno environment used to build the UI.
Run `make validate-webui` from the repository root to reproduce these checks.

Compose releases embed the static site in the binary. To build it locally,
run `make build-with-webui` from the repository root. The resulting
`compose serve` command serves the UI at `/webui/`.
