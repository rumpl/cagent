#!/usr/bin/env node
// Simulated home automation MCP server with made-up rooms and devices from
// sample-home.json. It mirrors the read/write tools of the real home server
// (list_areas, list_entities, call_service) so the dashboard and its actions
// can be tested without touching a real home.
//
//   PORT=8124 node ha-server/mock-ha.js     # http://127.0.0.1:8124/mcp
//   MOCK_HA_DROP=light ...                  # same home without any lights
//
// light.bedroom_bedside accepts commands but never changes, to show the
// dashboard rendering what really happened. GET /calls lists service calls.
import { readFileSync } from "node:fs";
import { createServer as createHttpServer } from "node:http";
import { NodeStreamableHTTPServerTransport } from "@modelcontextprotocol/node";
import { McpServer } from "@modelcontextprotocol/server";
import { z } from "zod";

const PORT = Number(process.env.PORT ?? 8124);
const UNRESPONSIVE = new Set(["light.bedroom_bedside"]);
const home = JSON.parse(readFileSync(new URL("./sample-home.json", import.meta.url), "utf8"));
// MOCK_HA_DROP=light (comma-separated domains) simulates a home without those devices.
const drop = new Set((process.env.MOCK_HA_DROP ?? "").split(",").filter(Boolean));
home.entities = home.entities.filter((e) => !drop.has(e.domain));
const now = () => new Date().toISOString();
for (const e of home.entities) Object.assign(e, { hidden: false, last_changed: now(), last_updated: now() });
const calls = [];

function drift() {
  for (const e of home.entities) {
    const jitter = (Math.random() - 0.5) * 0.4;
    if (e.domain === "sensor" && e.attributes.device_class === "temperature") e.state = (Number(e.state) + jitter).toFixed(1);
    if (e.domain === "sensor" && e.attributes.device_class === "power") e.state = String(Math.max(0, Math.round(Number(e.state) + jitter * 20)));
    if (e.domain === "climate") e.attributes.current_temperature = Number((e.attributes.current_temperature + jitter / 2).toFixed(1));
  }
}

const SERVICES = {
  "light.turn_on": (e, d) => { e.state = "on"; e.attributes.brightness = d.brightness ?? (e.attributes.brightness || 100); },
  "light.turn_off": (e) => { e.state = "off"; e.attributes.brightness = 0; },
  "switch.turn_on": (e) => { e.state = "on"; },
  "switch.turn_off": (e) => { e.state = "off"; },
  "climate.set_temperature": (e, d) => { e.attributes.target_temperature = d.temperature; },
  "climate.set_hvac_mode": (e, d) => { e.state = d.hvac_mode; },
  "media_player.media_play_pause": (e) => { e.state = e.state === "playing" ? "paused" : "playing"; },
};

const json = (value) => ({ content: [{ type: "text", text: JSON.stringify(value, null, 2) }], isError: false });
const fail = (text) => ({ content: [{ type: "text", text }], isError: true });

function createServer() {
  const server = new McpServer({ name: "mock-home", version: "0.1.0" });
  server.registerTool("list_areas", { description: "List all rooms/areas.", inputSchema: z.object({}) }, async () => json(home.areas));
  server.registerTool("list_entities", {
    description: "List all entities and their live states/attributes, optionally filtered by domain or area_id.",
    inputSchema: z.object({ domain: z.string().optional(), area_id: z.string().optional(), include_hidden: z.boolean().optional() }),
  }, async ({ domain, area_id }) => {
    drift();
    return json(home.entities.filter((e) => (!domain || e.domain === domain) && (!area_id || e.area_id === area_id)));
  });
  server.registerTool("call_service", {
    description: "Control a device by calling a domain service.",
    inputSchema: z.object({ domain: z.string(), service: z.string(), entity_id: z.string().optional(), data: z.record(z.string(), z.any()).optional() }),
  }, async ({ domain, service, entity_id, data = {} }) => {
    calls.push({ at: now(), domain, service, entity_id, data });
    console.error(`call_service ${domain}.${service} ${entity_id} ${JSON.stringify(data)}`);
    const entity = home.entities.find((e) => e.entity_id === entity_id);
    const apply = SERVICES[`${domain}.${service}`];
    if (!entity || !apply) return fail(`unknown entity or service: ${domain}.${service} ${entity_id}`);
    if (!UNRESPONSIVE.has(entity_id)) {
      apply(entity, data);
      entity.last_changed = entity.last_updated = now();
    }
    return json({ ok: true });
  });
  return server;
}

createHttpServer(async (req, res) => {
  const { pathname } = new URL(req.url, "http://localhost");
  if (pathname === "/calls") return res.writeHead(200, { "content-type": "application/json" }).end(JSON.stringify(calls));
  if (pathname !== "/mcp") return res.writeHead(404).end();
  const server = createServer();
  const transport = new NodeStreamableHTTPServerTransport({ sessionIdGenerator: undefined });
  res.on("close", () => {
    transport.close().catch(() => {});
    server.close().catch(() => {});
  });
  await server.connect(transport);
  await transport.handleRequest(req, res);
}).listen(PORT, "127.0.0.1", () => console.error(`mock home MCP server on http://127.0.0.1:${PORT}/mcp`));
