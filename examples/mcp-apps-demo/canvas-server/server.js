#!/usr/bin/env node
// MCP Apps canvas: one fixed `ui://` shell that renders HTML the model writes.
// Deliberately standalone: no home access, no other tools, no network.
import { readFile } from "node:fs/promises";
import { McpServer } from "@modelcontextprotocol/server";
import { StdioServerTransport } from "@modelcontextprotocol/server/stdio";
import { RESOURCE_MIME_TYPE, registerAppResource, registerAppTool } from "@modelcontextprotocol/ext-apps/server";
import { z } from "zod";

const RESOURCE_URI = "ui://canvas/shell.html";
const MAX_HTML = 200_000;

const server = new McpServer({ name: "mcp-apps-canvas", version: "1.0.0" });

registerAppTool(server, "render_canvas", {
  title: "Render canvas",
  description:
    "Render a one-off widget from self-contained HTML (inline CSS and JS only; no network, external scripts, fonts or images). " +
    "Use it for small visualizations, calculators, timers or mockups.",
  inputSchema: z.object({
    title: z.string().max(120),
    html: z.string().max(MAX_HTML).describe("Complete, self-contained HTML document or fragment"),
    height: z.number().int().min(80).max(1200).optional().describe("Canvas height in pixels (default 360)"),
  }),
  _meta: { ui: { resourceUri: RESOURCE_URI } },
}, async ({ title, html, height = 360 }) => ({
  content: [{ type: "text", text: `Rendered canvas "${title}" (${html.length} characters of HTML).` }],
  structuredContent: { title, html, height },
}));

registerAppResource(server, "Canvas", RESOURCE_URI, { mimeType: RESOURCE_MIME_TYPE }, async () => ({
  contents: [{
    uri: RESOURCE_URI,
    mimeType: RESOURCE_MIME_TYPE,
    text: await readFile(new URL("./app.html", import.meta.url), "utf8"),
    _meta: { ui: { prefersBorder: true } }, // no csp: the spec's no-network default applies
  }],
}));

await server.connect(new StdioServerTransport());
