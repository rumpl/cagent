#!/usr/bin/env node
// Host-free MCP Apps check: spawn each stdio server, advertise the UI
// extension, and confirm tools link to readable `ui://` MCP App HTML.
//
//   node scripts/verify.js            # all servers below
//   node scripts/verify.js todo       # just one
import { Client } from "@modelcontextprotocol/client";
import { StdioClientTransport } from "@modelcontextprotocol/client/stdio";

const MIME = "text/html;profile=mcp-app";
const SERVERS = {
  todo: { command: "node", args: ["todo-server/server.js", "--stdio"] },
  "budget-allocator": { command: "npx", args: ["-y", "@modelcontextprotocol/server-budget-allocator@2.1.0", "--stdio"] },
  "system-monitor": { command: "npx", args: ["-y", "@modelcontextprotocol/server-system-monitor@2.1.0", "--stdio"] },
  map: { command: "npx", args: ["-y", "@modelcontextprotocol/server-map@2.1.0", "--stdio"] },
};

async function verify(name, { command, args }) {
  const client = new Client(
    { name: "mcp-apps-verify", version: "1.0.0" },
    { capabilities: { extensions: { "io.modelcontextprotocol/ui": { mimeTypes: [MIME] } } } },
  );
  await client.connect(new StdioClientTransport({ command, args, stderr: "ignore" }));
  try {
    const { tools } = await client.listTools();
    const uris = new Set();
    console.log(`\n== ${name}: ${tools.length} tools`);
    for (const tool of tools) {
      const ui = tool._meta?.ui ?? {};
      const uri = ui.resourceUri ?? tool._meta?.["ui/resourceUri"];
      if (uri) uris.add(uri);
      const visibility = (ui.visibility ?? ["model", "app"]).join("+");
      console.log(`  ${tool.name.padEnd(28)} [${visibility}] ${uri ?? "(no UI resource)"}`);
    }
    if (uris.size === 0) throw new Error("no tool declares _meta.ui.resourceUri");

    for (const uri of uris) {
      if (!uri.startsWith("ui://")) throw new Error(`${uri}: not a ui:// URI`);
      const { contents } = await client.readResource({ uri });
      const [content] = contents;
      const html = content.text ?? Buffer.from(content.blob ?? "", "base64").toString("utf8");
      if (content.mimeType !== MIME) throw new Error(`${uri}: mimeType ${content.mimeType}`);
      if (!/^\s*<!doctype html/i.test(html)) throw new Error(`${uri}: not an HTML document`);
      if (!html.includes("ui/initialize")) throw new Error(`${uri}: HTML never sends ui/initialize`);
      const meta = JSON.stringify(content._meta?.ui ?? {});
      console.log(`  read ${uri}: ${content.mimeType}, ${html.length} bytes, _meta.ui=${meta}`);
    }
  } finally {
    await client.close();
  }
}

const selected = process.argv.slice(2);
let failed = false;
for (const [name, server] of Object.entries(SERVERS)) {
  if (selected.length && !selected.includes(name)) continue;
  try {
    await verify(name, server);
    console.log(`  OK`);
  } catch (err) {
    failed = true;
    console.log(`  FAIL: ${err.message}`);
  }
}
process.exit(failed ? 1 : 0);
