#!/usr/bin/env node
// MCP Apps (SEP-1865) demo server: a todo list whose UI calls back into the
// same tools the model uses. Runs over stdio (`--stdio`) or Streamable HTTP.
import { readFile } from "node:fs/promises";
import { createServer as createHttpServer } from "node:http";
import { NodeStreamableHTTPServerTransport } from "@modelcontextprotocol/node";
import { McpServer } from "@modelcontextprotocol/server";
import { StdioServerTransport } from "@modelcontextprotocol/server/stdio";
import { RESOURCE_MIME_TYPE, registerAppResource, registerAppTool } from "@modelcontextprotocol/ext-apps/server";
import { z } from "zod";

const RESOURCE_URI = "ui://todo/board.html";
const APP_HTML = new URL("./app.html", import.meta.url);

// Shared across HTTP requests, which each get a fresh McpServer.
const todos = [
  { id: 1, title: "Try the todo board", done: false },
  { id: 2, title: "Click a checkbox in the UI", done: false },
];
let nextId = 3;

function board(summary) {
  const open = todos.filter((t) => !t.done).length;
  const lines = todos.map((t) => `${t.done ? "[x]" : "[ ]"} #${t.id} ${t.title}`);
  return {
    content: [{ type: "text", text: [summary, `${open} open, ${todos.length - open} done.`, ...lines].join("\n") }],
    structuredContent: { todos },
  };
}

function findTodo(id) {
  const todo = todos.find((t) => t.id === id);
  if (!todo) throw new Error(`No todo with id ${id}`);
  return todo;
}

function createServer() {
  const server = new McpServer({ name: "mcp-apps-todo", version: "1.0.0" });
  const ui = (visibility) => ({ ui: { resourceUri: RESOURCE_URI, visibility } });

  registerAppTool(server, "show_todos", {
    title: "Show todos",
    description: "Show the interactive todo board. The user can add, check off and clear todos directly in it.",
    inputSchema: z.object({}),
    _meta: ui(["model", "app"]),
  }, async () => board("Todo board:"));

  registerAppTool(server, "add_todo", {
    title: "Add todo",
    description: "Add a todo item and show the updated todo board.",
    inputSchema: z.object({ title: z.string().min(1).describe("What needs doing") }),
    _meta: ui(["model", "app"]),
  }, async ({ title }) => {
    const todo = { id: nextId++, title, done: false };
    todos.push(todo);
    return board(`Added #${todo.id} "${title}".`);
  });

  registerAppTool(server, "set_todo_done", {
    title: "Set todo done",
    description: "Mark a todo item as done or not done.",
    inputSchema: z.object({ id: z.number().int(), done: z.boolean() }),
    _meta: ui(["model", "app"]),
  }, async ({ id, done }) => {
    const todo = findTodo(id);
    todo.done = done;
    return board(`Marked #${id} as ${done ? "done" : "not done"}.`);
  });

  // App-only: hidden from the model, callable from the board's "Clear done" button.
  registerAppTool(server, "clear_done_todos", {
    title: "Clear done todos",
    description: "Remove all completed todos.",
    inputSchema: z.object({}),
    _meta: ui(["app"]),
  }, async () => {
    const before = todos.length;
    todos.splice(0, todos.length, ...todos.filter((t) => !t.done));
    return board(`Cleared ${before - todos.length} done todo(s).`);
  });

  registerAppResource(server, "Todo board", RESOURCE_URI, {
    description: "Interactive todo board",
    mimeType: RESOURCE_MIME_TYPE,
  }, async () => ({
    contents: [{
      uri: RESOURCE_URI,
      mimeType: RESOURCE_MIME_TYPE,
      text: await readFile(APP_HTML, "utf8"),
      // Self-contained HTML: no external origins needed, so no csp domains.
      _meta: { ui: { prefersBorder: true } },
    }],
  }));

  return server;
}

async function serveHttp(port) {
  const cors = {
    "Access-Control-Allow-Origin": "*",
    "Access-Control-Allow-Methods": "GET, POST, DELETE, OPTIONS",
    "Access-Control-Allow-Headers": "*",
    "Access-Control-Expose-Headers": "mcp-session-id, mcp-protocol-version",
  };
  createHttpServer(async (req, res) => {
    for (const [k, v] of Object.entries(cors)) res.setHeader(k, v);
    if (req.method === "OPTIONS") return res.writeHead(204).end();
    if (new URL(req.url, "http://localhost").pathname !== "/mcp") return res.writeHead(404).end();

    const server = createServer();
    const transport = new NodeStreamableHTTPServerTransport({ sessionIdGenerator: undefined });
    res.on("close", () => {
      transport.close().catch(() => {});
      server.close().catch(() => {});
    });
    await server.connect(transport);
    await transport.handleRequest(req, res);
  }).listen(port, () => console.error(`todo MCP server on http://localhost:${port}/mcp`));
}

if (process.argv.includes("--stdio")) {
  await createServer().connect(new StdioServerTransport());
} else {
  await serveHttp(Number(process.env.PORT ?? 3101));
}
