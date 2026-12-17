#!/usr/bin/env node
// MCP Apps home dashboard. It's an MCP client of a home automation MCP server
// (HA_MCP_URL) and exposes its own fixed tools: a dashboard, an app-only
// refresh, and a few validated device actions. Nothing else is forwarded.
//
//   HA_MCP_URL  upstream MCP endpoint (default http://127.0.0.1:8123/mcp)
//   HA_TOKEN    optional bearer token for the upstream
//   HA_READ_ONLY=1  refuse every device action
import { readFile } from "node:fs/promises";
import { Client, StreamableHTTPClientTransport } from "@modelcontextprotocol/client";
import { McpServer } from "@modelcontextprotocol/server";
import { StdioServerTransport } from "@modelcontextprotocol/server/stdio";
import { RESOURCE_MIME_TYPE, registerAppResource, registerAppTool } from "@modelcontextprotocol/ext-apps/server";
import { z } from "zod";

const HA_URL = new URL(process.env.HA_MCP_URL ?? "http://127.0.0.1:8123/mcp");
const HA_TOKEN = process.env.HA_TOKEN ?? "";
const READ_ONLY = process.env.HA_READ_ONLY === "1";
const RESOURCE_URI = "ui://home/dashboard.html";
const APP_HTML = new URL("./app.html", import.meta.url);

// The only upstream calls this server makes.
const SERVICES = new Set([
  "light.turn_on", "light.turn_off", "switch.turn_on", "switch.turn_off",
  "climate.set_temperature", "climate.set_hvac_mode", "media_player.media_play_pause",
]);
const TYPES = {
  light: "lights", switch: "switches", climate: "climate", sensor: "sensors", binary_sensor: "sensors",
  media_player: "media", weather: "weather", device_tracker: "devices",
};

// --- upstream -------------------------------------------------------------

let upstream;
async function haCall(name, args) {
  if (!upstream) {
    const client = new Client({ name: "mcp-apps-home-dashboard", version: "1.0.0" });
    const headers = HA_TOKEN ? { Authorization: `Bearer ${HA_TOKEN}` } : {};
    await client.connect(new StreamableHTTPClientTransport(HA_URL, { requestInit: { headers } }));
    upstream = client;
  }
  try {
    const result = await upstream.callTool({ name, arguments: args });
    const text = result.content?.find((c) => c.type === "text")?.text ?? "";
    if (result.isError) throw new Error(text || `${name} failed`);
    return text ? JSON.parse(text) : null;
  } catch (err) {
    upstream = null; // reconnect next time
    throw err;
  }
}

async function readHome() {
  const [areas, entities] = await Promise.all([haCall("list_areas", {}), haCall("list_entities", {})]);
  return { areas, entities: entities.filter((e) => !e.hidden && TYPES[e.domain]) };
}

const KEEP = ["brightness", "current_temperature", "target_temperature", "humidity", "hvac_modes", "hvac_action",
  "min_temp", "max_temp", "unit_of_measurement", "device_class", "media_title", "media_artist", "volume_level",
  "temperature", "temperature_unit", "wind_speed"];

function snapshot({ areas, entities }) {
  const pick = (attrs = {}) => Object.fromEntries(KEEP.filter((k) => attrs[k] !== undefined).map((k) => [k, attrs[k]]));
  return {
    generatedAt: new Date().toISOString(),
    areas: areas.map(({ id, name }) => ({ id, name })),
    entities: entities.map((e) => ({
      id: e.entity_id, name: e.friendly_name ?? e.entity_id, domain: e.domain, type: TYPES[e.domain],
      area: e.area_id ?? null, state: e.state, attributes: pick(e.attributes), updated: e.last_updated,
    })),
  };
}

function matches(snap, { areas, types }) {
  const wanted = (list, value, label) => !list?.length || list.some((x) => [value, label].map((v) => String(v ?? "").toLowerCase()).includes(x.toLowerCase()));
  const areaName = Object.fromEntries(snap.areas.map((a) => [a.id, a.name]));
  return snap.entities.filter((e) => wanted(areas, e.area, areaName[e.area]) && wanted(types, e.type, e.domain));
}

function describe(e) {
  const a = e.attributes;
  switch (e.domain) {
    case "light": return `${e.state}${e.state === "on" && a.brightness ? ` ${a.brightness}%` : ""}`;
    case "climate": return `${a.current_temperature ?? "?"}${a.unit_of_measurement ?? "°"} (target ${a.target_temperature ?? "?"}, ${e.state})`;
    case "sensor": return `${e.state}${a.unit_of_measurement ? ` ${a.unit_of_measurement}` : ""}`;
    case "media_player": return `${e.state}${a.media_title ? `: ${a.media_title}` : ""}`;
    case "weather": return `${e.state}, ${a.temperature ?? "?"}${a.temperature_unit ?? ""}`;
    default: return e.state;
  }
}

// Resolve the agent's filter against what exists. A filter that matches
// nothing falls back to everything, with a note, instead of an empty view.
function applyFilter(snap, filter = {}) {
  const asked = Boolean(filter.areas?.length || filter.types?.length);
  if (!asked || matches(snap, filter).length) return { ...snap, filter: asked ? filter : {} };
  const wanted = [...(filter.areas ?? []), ...(filter.types ?? [])].join(", ");
  return { ...snap, filter: {}, filterNote: `Nothing matches "${wanted}", so all devices are shown.` };
}

function counts(entities) {
  const by = {};
  for (const e of entities) by[e.type] = (by[e.type] ?? 0) + 1;
  return Object.entries(by).map(([type, n]) => `${n} ${type}`).join(", ");
}

// The model sees this text (not the structured content), so it lists every
// shown device with its ID, type, state and key readings.
function summary(snap, heading) {
  const areaName = Object.fromEntries(snap.areas.map((a) => [a.id, a.name]));
  const shown = matches(snap, snap.filter ?? {});
  const byArea = new Map();
  for (const e of shown) {
    const key = areaName[e.area] ?? "Other";
    byArea.set(key, [...(byArea.get(key) ?? []), `${e.name} [${e.id}, ${e.domain}]: ${describe(e)}`]);
  }
  const lines = [...byArea].map(([area, items]) => `${area}:\n  ${items.join("\n  ")}`);
  return [
    heading,
    `${snap.entities.length} devices in ${snap.areas.length} areas (${counts(snap.entities)}).`,
    snap.filterNote,
    shown.length < snap.entities.length ? `Showing ${shown.length} of them:` : null,
    ...lines,
  ].filter(Boolean).join("\n");
}

const result = (snap, text) => ({ content: [{ type: "text", text }], structuredContent: snap });

// --- actions --------------------------------------------------------------

// Acts on the validated entity ID only; `name` is display text for approvals.
async function act(entityId, domain, service, data, check) {
  if (READ_ONLY) throw new Error("Device actions are disabled (HA_READ_ONLY=1)");
  if (!SERVICES.has(`${domain}.${service}`)) throw new Error(`${domain}.${service} is not allowed`);
  const before = await readHome();
  const entity = before.entities.find((e) => e.entity_id === entityId);
  if (!entity) throw new Error(`Unknown or hidden entity: ${entityId}`);
  if (entity.domain !== domain) throw new Error(`${entityId} is not a ${domain}`);
  check?.(entity);
  let outcome = "Requested";
  try {
    await haCall("call_service", { domain, service, entity_id: entityId, ...(data ? { data } : {}) });
  } catch (err) {
    outcome = `Failed (${err.message})`;
  }
  // Render what the home reports now, not what was requested.
  const snap = snapshot(await readHome());
  const now = snap.entities.find((e) => e.id === entityId);
  return result(snap, `${outcome}: ${domain}.${service} on ${entity.friendly_name ?? entityId}. Now: ${now ? describe(now) : "unknown"}.`);
}

const target = { entity_id: z.string().describe("Entity ID to act on"), name: z.string().describe("Device name, shown in the approval prompt") };

// --- server ---------------------------------------------------------------

function createServer() {
  const server = new McpServer({ name: "mcp-apps-home", version: "1.0.0" });
  const ui = (visibility) => ({ ui: { resourceUri: RESOURCE_URI, visibility } });
  const filterSchema = {
    areas: z.array(z.string()).optional().describe("Room/area IDs or names to show; all when omitted"),
    types: z.array(z.string()).optional().describe("Device types: lights, switches, climate, sensors, media, weather, devices"),
  };

  registerAppTool(server, "show_home", {
    title: "Home dashboard",
    description: "Show the live home dashboard: rooms with lights, switches, climate, sensors and media. Also returns a text summary of current states.",
    inputSchema: z.object(filterSchema),
    _meta: ui(["model", "app"]),
  }, async (filter) => {
    const snap = applyFilter(snapshot(await readHome()), filter);
    return result(snap, summary(snap, "Home dashboard (current states):"));
  });

  registerAppTool(server, "render_home_view", {
    title: "Render custom home view",
    description: [
      "Render a custom home dashboard you design, with live data and working controls. Call show_home first and only use devices it returned.",
      "`html` is the body of a sandboxed page (no network, no external assets). A design kit is preloaded:",
      "- CSS classes: hk-hero, hk-stats/hk-stat, hk-chips/hk-chip, hk-section, hk-grid (.large), hk-card (.on/.playing/.alert), hk-top, hk-name, hk-sub, hk-value, hk-row, hk-icon (.warm/.cool), hk-toggle, hk-slider, hk-ring, hk-btn (.round), hk-select, hk-bar, hk-empty, hk-status.",
      "- CSS variables: --hk-bg, --hk-card, --hk-card-2, --hk-text, --hk-muted, --hk-border, --hk-accent, --hk-warm, --hk-cool, --hk-ok, --hk-alert, --hk-radius, --hk-shadow (light/dark aware).",
      "- JS: Home.onUpdate(fn) gives live data {areas:[{id,name}], entities:[{id,name,domain,type,area,state,attributes}]} on load and after every refresh/action;",
      "Home.refresh(), Home.setLight(id,on,brightness?), Home.setSwitch(id,on), Home.setClimate(id,{temperature}|{hvac_mode}), Home.mediaPlayPause(id) (all return promises).",
      "HK.deviceCard(entity,{large}) returns a complete working card; HK.el(tag,props,...children), HK.icon(name) (light, switch, climate, sensor, door, media_player, weather, home, refresh, play, pause, plus, minus, drop, bolt), HK.tempColor(t), HK.pretty(s).",
      "Build the layout in a <script> inside `html` using Home.onUpdate, so it stays live.",
    ].join("\n"),
    inputSchema: z.object({
      title: z.string().max(120),
      html: z.string().max(100_000).describe("Body markup and <script> for the view"),
      css: z.string().max(50_000).optional().describe("Extra CSS"),
    }),
    _meta: ui(["model", "app"]),
  }, async ({ title, html, css }) => {
    const snap = snapshot(await readHome());
    return result({ ...snap, view: { title, html, css } }, `Rendered "${title}" with live data for ${snap.entities.length} devices.`);
  });

  registerAppTool(server, "refresh_home", {
    title: "Refresh home",
    description: "Re-read all device states for the dashboard.",
    inputSchema: z.object({}),
    _meta: ui(["app"]),
  }, async () => {
    const snap = snapshot(await readHome());
    return result(snap, summary(snap, "Refreshed home (current states):"));
  });

  registerAppTool(server, "set_light", {
    title: "Set light",
    description: "Turn a light on or off, optionally with a brightness in percent.",
    inputSchema: z.object({ ...target, on: z.boolean(), brightness: z.number().int().min(1).max(100).optional() }),
    _meta: ui(["app"]),
  }, async ({ entity_id, on, brightness }) =>
    act(entity_id, "light", on ? "turn_on" : "turn_off", on && brightness ? { brightness } : undefined));

  registerAppTool(server, "set_switch", {
    title: "Set switch",
    description: "Turn a switch on or off.",
    inputSchema: z.object({ ...target, on: z.boolean() }),
    _meta: ui(["app"]),
  }, async ({ entity_id, on }) => act(entity_id, "switch", on ? "turn_on" : "turn_off"));

  registerAppTool(server, "set_climate", {
    title: "Set climate",
    description: "Set a thermostat's target temperature or HVAC mode.",
    inputSchema: z.object({ ...target, temperature: z.number().min(5).max(30).optional(), hvac_mode: z.string().optional() }),
    _meta: ui(["app"]),
  }, async ({ entity_id, temperature, hvac_mode }) => {
    if (temperature === undefined && !hvac_mode) throw new Error("Give a temperature or an hvac_mode");
    if (temperature !== undefined) {
      return act(entity_id, "climate", "set_temperature", { temperature }, (e) => {
        const { min_temp: min = 5, max_temp: max = 30 } = e.attributes ?? {};
        if (temperature < min || temperature > max) throw new Error(`Temperature must be between ${min} and ${max}`);
      });
    }
    return act(entity_id, "climate", "set_hvac_mode", { hvac_mode }, (e) => {
      if (!(e.attributes?.hvac_modes ?? []).includes(hvac_mode)) throw new Error(`Unsupported mode: ${hvac_mode}`);
    });
  });

  registerAppTool(server, "media_play_pause", {
    title: "Play/pause media",
    description: "Toggle play/pause on a media player.",
    inputSchema: z.object(target),
    _meta: ui(["app"]),
  }, async ({ entity_id }) => act(entity_id, "media_player", "media_play_pause"));

  // Model-visible: one clean, approval-gated bulk action.
  server.registerTool("turn_off_room_lights", {
    title: "Turn off room lights",
    description: "Turn off every light that is on in one room/area.",
    inputSchema: z.object({ area: z.string().describe("Room/area ID or name") }),
    _meta: { ui: { visibility: ["model"] } },
  }, async ({ area }) => {
    const home = await readHome();
    const room = home.areas.find((a) => [a.id, a.name].map((v) => v.toLowerCase()).includes(area.toLowerCase()));
    if (!room) throw new Error(`Unknown room: ${area}`);
    const lights = home.entities.filter((e) => e.area_id === room.id && e.domain === "light" && e.state === "on");
    const lines = [];
    for (const light of lights) lines.push((await act(light.entity_id, "light", "turn_off")).content[0].text);
    return { content: [{ type: "text", text: lines.length ? lines.join("\n") : `No lights are on in ${room.name}.` }] };
  });

  registerAppResource(server, "Home dashboard", RESOURCE_URI, { mimeType: RESOURCE_MIME_TYPE }, async () => ({
    contents: [{ uri: RESOURCE_URI, mimeType: RESOURCE_MIME_TYPE, text: await readFile(APP_HTML, "utf8"), _meta: { ui: { prefersBorder: true } } }],
  }));
  return server;
}

await createServer().connect(new StdioServerTransport());
