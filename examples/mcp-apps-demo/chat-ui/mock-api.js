#!/usr/bin/env node
// Test double for `docker-agent serve api` implementing the PROPOSED MCP Apps
// contract (docker/docker-agent#5242), so the chat UI can be exercised before
// the real API lands. It serves the todo app from ../todo-server/app.html and
// keeps todo state in memory. It is not Docker Agent and talks to no MCP server.
//
//   node chat-ui/mock-api.js     # listens on 127.0.0.1:8080, like serve api
//
// Scripted replies: "todo"/"board" opens the board, "add <title>" asks for
// approval and then adds, "slow" streams slowly (try Stop), anything else echoes.
// Like the real API, every app tool call needs approval (unless always-allowed),
// a busy session answers 409, and only the newest app handle stays live (404).
import { readFile } from "node:fs/promises";
import { createServer } from "node:http";

const PORT = Number(process.env.PORT ?? 8080);
const APP_HTML = new URL("../todo-server/app.html", import.meta.url);
const URI = "ui://todo/board.html";
const ui = (visibility) => ({ ui: { resourceUri: URI, visibility }, "ui/resourceUri": URI });
const TOOLS = {
  show_todos: { name: "show_todos", title: "Show todos", inputSchema: { type: "object" }, _meta: ui(["model", "app"]) },
  add_todo: { name: "add_todo", title: "Add todo", inputSchema: { type: "object", properties: { title: { type: "string" } } }, _meta: ui(["model", "app"]) },
  set_todo_done: { name: "set_todo_done", title: "Set todo done", inputSchema: { type: "object" }, _meta: ui(["model", "app"]) },
  clear_done_todos: { name: "clear_done_todos", title: "Clear done todos", inputSchema: { type: "object" }, _meta: ui(["app"]) },
};

const todos = [{ id: 1, title: "Try the todo board", done: false }, { id: 2, title: "Click a checkbox in the UI", done: false }];
let nextId = 3;
function runTool(name, args) {
  if (name === "add_todo") todos.push({ id: nextId++, title: args.title, done: false });
  if (name === "set_todo_done") {
    const t = todos.find((x) => x.id === args.id);
    if (!t) return { content: [{ type: "text", text: `No todo with id ${args.id}` }], isError: true };
    t.done = args.done;
  }
  if (name === "clear_done_todos") todos.splice(0, todos.length, ...todos.filter((t) => !t.done));
  const text = todos.map((t) => `${t.done ? "[x]" : "[ ]"} #${t.id} ${t.title}`).join("\n");
  return { content: [{ type: "text", text: `${name} ok\n${text}` }], structuredContent: { todos: structuredClone(todos) } };
}

const sessions = new Map(); // id → { busy, pending: resolve fn for a confirmation }
let seq = 0;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

function sse(res) {
  res.writeHead(200, { "content-type": "text/event-stream", "cache-control": "no-cache" });
  return (event) => res.write(`data: ${JSON.stringify({ timestamp: new Date().toISOString(), ...event })}\n\n`);
}

async function confirm(session, send, call) {
  if (session.allowed.has(call.function.name)) return "approve";
  send({ type: "tool_call_confirmation", tool_call: call, tool_definition: { name: call.function.name } });
  return new Promise((resolve) => (session.pending = resolve));
}

async function runTurn(session, req, res, text) {
  const send = sse(res);
  let closed = false;
  res.on("close", () => (closed = true));
  const apps = req.headers["x-mcp-apps"] === "1";
  send({ type: "stream_started", session_id: session.id });

  const context = text.match(/\[Context from the (.+?) app\]\n([\s\S]*?)(\n\n|$)/);
  if (context) send({ type: "agent_choice", content: `(mock) I received context from the ${context[1]} app:\n${context[2]}\n\n` });

  const add = text.match(/add (.+)/i);
  const tool = add ? "add_todo" : /todo|board/i.test(text) ? "show_todos" : null;
  if (tool) {
    const args = add ? { title: add[1].trim() } : {};
    const call = { id: `call_${++seq}`, type: "function", function: { name: tool, arguments: JSON.stringify(args) } };
    send({ type: "agent_choice", content: "(mock) Calling the todo tool.\n" });
    send({ type: "tool_call", tool_call: call, tool_definition: { name: tool } });
    const decision = tool === "add_todo" ? await confirm(session, send, call) : "approve";
    if (decision === "reject") {
      send({ type: "tool_call_response", tool_call_id: call.id, response: "The user rejected the tool call.", result: { output: "rejected", isError: true } });
    } else {
      const result = runTool(tool, args);
      send({ type: "tool_call_response", tool_call_id: call.id, response: result.content[0].text, result: { output: result.content[0].text, structuredContent: result.structuredContent } });
      if (apps) send({ type: "mcp_app", tool_call_id: call.id, app_id: `app_${seq}`, resource_uri: URI, tool: TOOLS[tool], arguments: args, result });
      session.app = `app_${seq}`;
    }
    send({ type: "agent_choice", content: "(mock) Done. The board is above." });
  } else {
    const words = `(mock) You said: ${text}`.split(/(?=\s)/);
    for (const w of words) {
      if (closed) break;
      send({ type: "agent_choice", content: w });
      await sleep(/slow/i.test(text) ? 300 : 20);
    }
  }
  send({ type: "stream_stopped", session_id: session.id });
  res.end();
}

async function body(req) {
  let data = "";
  for await (const chunk of req) data += chunk;
  return data ? JSON.parse(data) : {};
}

createServer(async (req, res) => {
  const url = new URL(req.url, "http://localhost");
  const json = (status, value) => res.writeHead(status, { "content-type": "application/json" }).end(JSON.stringify(value));
  const parts = url.pathname.split("/").filter(Boolean); // api sessions :id ...
  const session = sessions.get(parts[2]);

  if (req.method === "GET" && url.pathname === "/api/agents") return json(200, [{ name: "mcp-apps.yaml", description: "mock", multi: false }]);
  if (req.method === "POST" && url.pathname === "/api/sessions") {
    const id = `mock-${++seq}`;
    sessions.set(id, { id, busy: false, pending: null, app: null, allowed: new Set() });
    return json(200, { id });
  }
  if (!session) return json(404, { message: "session not found" });

  if (req.method === "POST" && parts[3] === "resume") {
    const { confirmation, tool_name } = await body(req);
    if (confirmation === "approve-tool" && tool_name) session.allowed.add(tool_name);
    session.pending?.(confirmation === "reject" ? "reject" : "approve");
    session.pending = null;
    return json(200, { message: "session resumed" });
  }
  if (req.method === "POST" && parts[3] === "agent") {
    if (session.busy) return json(409, { message: "session is busy" });
    const { messages } = await body(req);
    session.busy = true;
    try {
      await runTurn(session, req, res, messages?.at(-1)?.content ?? "");
    } finally {
      session.busy = false;
    }
    return;
  }
  if (parts[3] === "mcp-apps") {
    if (parts[4] !== session.app) return json(404, { message: "app not found" });
    if (req.method === "GET" && parts[5] === "resource") {
      return json(200, { contents: [{ uri: URI, mimeType: "text/html;profile=mcp-app", text: await readFile(APP_HTML, "utf8"), _meta: { ui: { prefersBorder: true } } }] });
    }
    if (req.method === "POST" && parts[5] === "tools" && parts[6] === "call") {
      if (session.busy) return json(409, { message: "session is busy" });
      const { name, arguments: args = {} } = await body(req);
      session.busy = true;
      const send = sse(res);
      try {
        const call = { id: `call_${++seq}`, type: "function", function: { name, arguments: JSON.stringify(args) } };
        if (!TOOLS[name]?._meta.ui.visibility.includes("app")) {
          send({ type: "error", error: `tool ${name} is not available to apps` });
        } else if ((await confirm(session, send, call)) === "reject") {
          send({ type: "error", error: "The user rejected the tool call." });
        } else {
          send({ type: "mcp_app_result", tool_call_id: call.id, result: runTool(name, args) });
        }
      } finally {
        session.busy = false;
        res.end();
      }
      return;
    }
  }
  json(404, { message: "not found" });
}).listen(PORT, "127.0.0.1", () => console.error(`mock serve api (MCP Apps contract) on http://127.0.0.1:${PORT}`));
