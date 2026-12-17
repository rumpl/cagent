# MCP Apps test setup

A test bed for [MCP Apps](https://github.com/modelcontextprotocol/ext-apps)
([SEP-1865](https://github.com/modelcontextprotocol/ext-apps/blob/main/specification/2026-01-26/apps.mdx),
extension id `io.modelcontextprotocol/ui`) in Docker Agent: an agent wired to
one custom MCP Apps server and two published ones.

MCP Apps support is experimental, off by default, and implemented in
[docker/docker-agent#5242](https://github.com/docker/docker-agent/pull/5242)
for `docker-agent serve api`. This directory's [chat UI](chat-ui) talks to that
API and shows each app inline under its tool call. Without MCP Apps, the tools
work as plain text tools.

| Server | Source | App | Exercises |
|---|---|---|---|
| **todo** | [`todo-server/`](todo-server) (this directory) | Todo board | tool input/result, app → server `tools/call`, an app-only tool, `ui/update-model-context`, `ui/message`, size changes, theme |
| **budget-allocator** | [`@modelcontextprotocol/server-budget-allocator@2.1.0`](https://www.npmjs.com/package/@modelcontextprotocol/server-budget-allocator) | Budget sliders and Chart.js charts | rendering a large bundled app (~470 KB); tools the *app* exposes to the host |
| **system-monitor** | [`@modelcontextprotocol/server-system-monitor@2.1.0`](https://www.npmjs.com/package/@modelcontextprotocol/server-system-monitor) | Live CPU/memory dashboard | app polling an app-only tool (`poll-system-stats`) every ~2s |
| map (optional) | [`@modelcontextprotocol/server-map@2.1.0`](https://www.npmjs.com/package/@modelcontextprotocol/server-map) | CesiumJS globe | CSP: declares `connectDomains`/`resourceDomains`; needs internet |

All run locally over stdio, with no API keys. The published servers are pinned
to 2.1.0, matching the `@modelcontextprotocol/ext-apps` version used here.

## Prerequisites

- Node.js 20+ and npm (`npx` fetches the published servers on first use)
- A Docker Agent binary built with `task build` from the branch of
  [docker/docker-agent#5242](https://github.com/docker/docker-agent/pull/5242)
  (not this demo branch); it lands in that checkout's `bin/docker-agent`
- A model key for the agent (the config uses `anthropic/claude-sonnet-5-5`;
  change `model:` in [`mcp-apps.yaml`](mcp-apps.yaml) to use a different one)

## Run it

1. Enable MCP Apps in the **user** config of the account that runs the API,
   `~/.config/cagent/config.yaml` (or pass `--config-dir`), not the agent file:

   ```yaml
   settings:
     experimental:
       mcp_apps: true
   ```

2. From this directory, start the API and the chat UI in two terminals:

   ```sh
   cd examples/mcp-apps-demo
   npm install                                                        # todo server + verify script deps
   /path/to/implementation/bin/docker-agent serve api mcp-apps.yaml   # API on 127.0.0.1:8080
   node chat-ui/serve.js                                              # UI on 127.0.0.1:8090
   ```

3. Open http://127.0.0.1:8090 and try the [sample prompts](#sample-prompts).

Run `serve api` from this directory: the todo server path in `mcp-apps.yaml`
is relative. The API starts all three servers itself.

`chat-ui/serve.js` serves the page and proxies `/api/*` to the API, so the
browser stays same-origin (`serve api` rejects cross-origin requests). If the
API runs with `--auth-token`, set `DOCKER_AGENT_AUTH_TOKEN` for `serve.js`.
The proxy adds the header itself, so the token never reaches the browser. Set
`DOCKER_AGENT_API` if the API isn't on `http://127.0.0.1:8080`. The app
sandbox is served on a second origin, `127.0.0.1:8091`.

Fallback without the implementation build: run `node chat-ui/mock-api.js`
in place of `serve api`. It's a test double for the agreed API contract that
serves only the todo board and scripts a few replies: "todo", "add <title>"
(asks for approval), "slow …" (try Stop), and anything else is echoed.

### Limits

- Only the 64 most recently used app views stay live. An older view greys out
  with a **Rerun** button that asks the agent to run its tool again.
- Every app tool call goes through the normal approvals, including polling.
  "Always allow *tool*" stops the prompts for that tool. App-only tools are
  hidden from the model, not exempt from approval.
- One session operation runs at a time. Your chat messages wait for an
  in-flight app call. An app call made while the agent is running is skipped
  with a "busy, retry" error, so a click during a reply may need repeating.
- The UI applies each app's declared CSP, or the spec's restrictive default.
  The optional map server declares its tile domains, but CesiumJS also needs
  `eval` and blob workers, which that CSP doesn't allow, so it fails to start.
- Apps render only in `serve api` clients such as this chat UI. `--exec`
  stays text-only.

To run a server on its own (for an MCP inspector or the reference host):

```sh
node todo-server/server.js --stdio                    # stdio
PORT=3101 node todo-server/server.js                  # Streamable HTTP on http://localhost:3101/mcp
PORT=3102 npx -y @modelcontextprotocol/server-budget-allocator@2.1.0   # HTTP on :3102/mcp
PORT=3103 npx -y @modelcontextprotocol/server-system-monitor@2.1.0     # HTTP on :3103/mcp
```

Each chat session gets its own stdio todo server, and the board's clicks go
through that session's connection, so state is consistent within a session.
To share one todo list across sessions (and with the reference host), run
`PORT=3101 node todo-server/server.js` and add `--flavor shared-todo` to
`serve api`. On macOS the first connection to it may ask for keychain access,
because Docker Agent checks its OAuth token store for remote servers.

## Chat UI

[`chat-ui/`](chat-ui) has no build step and no dependencies. Everything
app-related goes through the API: the UI never connects to an MCP server.

### What it does

- **Chat:** creates a session (`POST /api/sessions`) and streams each turn
  from `POST /api/sessions/:id/agent/:agent`. Text, reasoning, tool calls and
  results are shown as they arrive. **Stop** closes the stream, which cancels
  the run.
- **Approvals:** a `tool_call_confirmation` shows Approve, Always allow
  *tool*, and Reject, answered with `POST /api/sessions/:id/resume`.
- **Apps:** an app event renders the app in a sandboxed iframe under its tool
  call. Older apps stay on the page. The app gets the tool input, then the
  tool result. Its tool calls go through the API, one at a time per app, and
  any approval shows under the app. They never appear in the chat transcript
  and never open another app view.
- **App messages and context:** `ui/message` shows the proposed message with
  Send / Discard. Send posts it as a normal chat message. A model-context
  update asks Allow / Deny. Allowed context is attached to your next message,
  and a chip above the input shows it is pending.

### Layout

| File | Role |
|---|---|
| `chat-ui/mcp-apps-adapter.js` | Everything that depends on the experimental MCP Apps API: the `X-MCP-Apps: 1` opt-in sent on every chat run, the one function that spots an app on the event stream, fetching the app page, and app tool calls |
| `chat-ui/api.js` | The existing `serve api` endpoints and the event-stream reader |
| `chat-ui/app-host.js` | Host side of the MCP Apps bridge (handshake, tool input/result, size, theme, tool calls, messages, context, links) |
| `chat-ui/sandbox.html` | Sandbox proxy on its own origin. It loads the app into an opaque-origin iframe under the app's CSP, or the spec's restrictive default |
| `chat-ui/chat.js`, `index.html`, `style.css` | The chat page |
| `chat-ui/serve.js` | Static server, API proxy, and sandbox origin |
| `chat-ui/mock-api.js` | Fallback test double for the agreed contract |

The API session ID, the app ID, and any auth token stay in the parent page.
The app iframe only exchanges bridge messages, and the page checks each
message's source window and origin. Resource reads beyond the app's own page
aren't part of the API, so the UI doesn't advertise them and answers such
requests with a "not supported" error.

## Home demo

[`home.yaml`](home.yaml) wires two more MCP Apps servers:

- [`ha-server/`](ha-server) is a live home dashboard. It is an MCP *client* of
  your home automation MCP server and exposes only its own fixed tools:
  `show_home` (the dashboard, filterable by room and type), the app-only
  `refresh_home`, and the app-only actions `set_light`, `set_switch`,
  `set_climate` and `media_play_pause`. There's also one model-visible
  action, `turn_off_room_lights`. Each action maps to one allowed upstream
  service call (for example `light.turn_off`). Arbitrary tool names or
  arguments are never forwarded.
- [`canvas-server/`](canvas-server) renders HTML the agent writes
  (`render_canvas`). It has no home access.

**Actions are real and approval-gated.** Every action goes through Docker
Agent's approval prompt, which reads like "Turn off Kitchen ceiling light",
with the raw arguments collapsed underneath. The device name in that line is
display text from the arguments. The server acts only on the entity ID,
after checking it against the current state (it must exist, have the right
type, and be in range). After each action the dashboard re-reads the home and
shows what actually happened, which includes devices that didn't respond.
"Always allow" applies to the whole tool, so allowing `set_light` allows
every light. `HA_READ_ONLY=1` turns all actions off.

The dashboard refreshes when you click **Refresh**. Once you've approved one
refresh, it also refreshes every 30 s.

### Run it

```sh
cd examples/mcp-apps-demo && npm install
# Sample home with made-up devices (safe to click around):
PORT=8124 node ha-server/mock-ha.js
HA_MCP_URL=http://127.0.0.1:8124/mcp /path/to/implementation/bin/docker-agent serve api home.yaml
# Or your own home server (default http://127.0.0.1:8123/mcp; HA_TOKEN if it needs a bearer token):
/path/to/implementation/bin/docker-agent serve api home.yaml
node chat-ui/serve.js   # http://127.0.0.1:8090
```

`HA_MCP_URL`, `HA_TOKEN` and `HA_READ_ONLY` are read from the environment of
`serve api`, which passes them on to the server. The upstream must offer
`list_areas`, `list_entities` and `call_service` with Home Assistant-style
entities. Brightness is sent as a percentage (`data: {brightness: 0-100}`).

### Sample prompts

1. "Show my home."
2. "Which lights are on?"
3. "Show me just the climate in the bedroom."
4. "Turn off all the lights in the living room." (approval prompt)
5. "Make me a widget that counts down to Friday 18:00."
6. "Make me a widget with a tip calculator."

### Canvas security notes

The canvas runs model-written HTML and JavaScript. The `ui://` shell is
fixed, and the content changes per call. The HTML runs in a nested iframe
with `sandbox="allow-scripts"`, so it gets an opaque origin, inside the app
sandbox. It also inherits the spec's no-network CSP: no fetch, no external
scripts, images or fonts. It can't reach the home server, the API, or the
chat page. It can still show misleading content, and prompt injection could
shape what the agent draws. Treat it as untrusted, and don't paste secrets
into it.

## Sample prompts

**Todo board**

1. "Show my todo board."
2. "Add 'book flights' and 'renew passport' to my todos."
3. "Mark 'Try the todo board' as done."
4. *(after checking items off in the UI)* "What's still open on my list?"
5. *(click **Ask the agent to prioritize** in the board)*

**Budget allocator**

1. "Open the budget allocator."
2. "Show me how a Series A company should split a $250K budget."
3. "How does my engineering allocation compare with industry benchmarks?"

**System monitor**

1. "Show me a live system monitor."
2. "How much memory does this machine have?"
3. "Open the system dashboard so I can watch CPU usage."

## What to expect

Each app renders in the chat under the tool call that opened it. Clicks in
the app reach the MCP server through `serve api`, after any approval prompt
shown under the app.

**Todo board** (`show_todos`, `add_todo`, `set_todo_done`, all linked to `ui://todo/board.html`)

- Each of those calls renders the board. It shows "Tool called with {…}" once
  the host delivers the tool input, then the list once the tool result arrives.
- Ticking a checkbox, adding an item, or clicking **Clear done** makes the app
  send `tools/call` through the host to the server. The board re-renders from
  the response, and the status line shows the server's reply.
- **Clear done** calls `clear_done_todos`, an app-only tool
  (`visibility: ["app"]`). The host must hide it from the model but allow the
  app to call it.
- After each UI change the app sends `ui/update-model-context` with the new
  list. Allow it, then ask "what's still open?": the context is attached to
  that message, so the model knows about the UI edits without calling a tool.
- **Ask the agent to prioritize** sends `ui/message`. The chat shows the
  proposed message with Send / Discard; Send posts it as your message.
- The iframe should resize to fit its content (`ui/notifications/size-changed`)
  and follow the host's light or dark theme (`hostContext.theme`).

**Budget allocator** (`get-budget-data`)

- A budget app with preset budgets, per-category sliders, and a 24-month
  history chart. Slider changes stay inside the app.
- The app also registers tools of its own (`get-allocations`,
  `set-allocation`, …) that a host *may* call on the view. That's optional for
  a first host implementation.

**System monitor** (`get-system-info`)

- A dashboard with hostname, platform, uptime, memory, and a live per-core CPU
  chart. The chart updates because the app calls the app-only tool
  `poll-system-stats` through the host every ~2s. The first poll asks for
  approval; pick **Always allow poll-system-stats**. **Stop** pauses polling.

## Verify without the host

`node scripts/verify.js [todo|budget-allocator|system-monitor|map]` spawns
each server over stdio, the way Docker Agent does. It advertises the UI
extension in `initialize`:

```json
{ "capabilities": { "extensions": { "io.modelcontextprotocol/ui": { "mimeTypes": ["text/html;profile=mcp-app"] } } } }
```

It then checks that:

1. `tools/list` has tools with `_meta.ui.resourceUri` (and prints each tool's
   `visibility`).
2. Every linked URI is `ui://…`, and `resources/read` returns one content item
   with `mimeType: "text/html;profile=mcp-app"`.
3. The content is an HTML document that sends `ui/initialize`. It also prints
   the content's `_meta.ui` (CSP, `prefersBorder`).

Expected output (abridged):

```
== todo: 4 tools
  show_todos         [model+app] ui://todo/board.html
  add_todo           [model+app] ui://todo/board.html
  set_todo_done      [model+app] ui://todo/board.html
  clear_done_todos   [app] ui://todo/board.html
  read ui://todo/board.html: text/html;profile=mcp-app, 6369 bytes, _meta.ui={"prefersBorder":true}
== budget-allocator: 1 tools
  get-budget-data    [model+app] ui://budget-allocator/mcp-app.html
== system-monitor: 2 tools
  get-system-info    [model+app] ui://system-monitor/mcp-app.html
  poll-system-stats  [app] (no UI resource)
== map: 2 tools
  show-map           [model+app] ui://cesium-map/mcp-app.html   (_meta.ui.csp declares OSM + Cesium domains)
```

Any `docker-agent` build can also list and call the tools without a model.
`debug toolsets` needs a model key to be set, but any value works:

```sh
ANTHROPIC_API_KEY=dummy /path/to/docker-agent debug toolsets mcp-apps.yaml
ANTHROPIC_API_KEY=dummy /path/to/docker-agent debug tool mcp-apps.yaml add_todo '{"title":"hello"}'
```

On a build without MCP Apps support, the app-only tools (`clear_done_todos`,
`poll-system-stats`) still appear in that list. With MCP Apps enabled they
should be hidden from the model.

### Render the apps in the reference host

The ext-apps repo ships a reference web host, `basic-host`, that renders apps
in a double-iframe sandbox. It only speaks Streamable HTTP, so run the servers
in HTTP mode (see [Run it](#run-it)) and then:

```sh
git clone --depth 1 --branch v2.1.0 https://github.com/modelcontextprotocol/ext-apps.git
# Copy it out of the npm workspace so ext-apps installs prebuilt from npm
cp -R ext-apps/examples/basic-host basic-host && cd basic-host
npm install
NODE_ENV=development INPUT=index.html npx vite build
NODE_ENV=development INPUT=sandbox.html npx vite build
SERVERS='["http://localhost:3101/mcp","http://localhost:3102/mcp","http://localhost:3103/mcp"]' bun serve.ts
# open http://localhost:8080, then pick a server and tool and click "Call Tool"
```

`serve.ts` needs [Bun](https://bun.sh).

Checked in that host with headless Chrome:

- **todo**: the board renders, and `clear_done_todos` is hidden from the
  tool picker. Ticking a checkbox, adding an item, and **Clear done** each
  round-trip `tools/call` and re-render the board. The host logs a
  model-context update after each change and receives the `ui/message` from
  **Ask the agent to prioritize**. The host resizes the iframe from the app's
  size notifications.
- **budget-allocator**: the full allocator UI renders (presets, five
  categories, benchmarks, stage picker).
- **system-monitor**: the dashboard renders, and the app keeps calling
  `poll-system-stats` through the host.
- **map**: the globe loads under the declared CSP (OpenStreetMap attribution
  visible).
