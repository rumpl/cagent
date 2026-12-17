#!/usr/bin/env node
// Static server for the chat UI, plus a sandbox origin for MCP App iframes.
//
//   :8090  chat UI; /api/* is proxied to `docker-agent serve api`, so the
//          browser stays same-origin and never sees the auth token
//   :8091  sandbox proxy page, with the app's CSP as an HTTP header
import { readFile } from "node:fs/promises";
import { createServer, request } from "node:http";
import { extname, join } from "node:path";

const PORT = Number(process.env.PORT ?? 8090);
const SANDBOX_PORT = Number(process.env.SANDBOX_PORT ?? 8091);
const API_URL = new URL(process.env.DOCKER_AGENT_API ?? "http://127.0.0.1:8080");
const AUTH_TOKEN = process.env.DOCKER_AGENT_AUTH_TOKEN ?? "";
const HOST_ORIGIN = `http://127.0.0.1:${PORT}`;
const SANDBOX_ORIGIN = `http://127.0.0.1:${SANDBOX_PORT}`;
const ROOT = new URL(".", import.meta.url).pathname;
const STATIC = new Set(["/index.html", "/chat.js", "/api.js", "/mcp-apps-adapter.js", "/app-host.js", "/style.css"]);
const TYPES = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css" };

function proxy(req, res) {
  const headers = { ...req.headers, host: API_URL.host };
  if (AUTH_TOKEN) headers.authorization = `Bearer ${AUTH_TOKEN}`;
  const upstream = request(new URL(req.url, API_URL), { method: req.method, headers }, (up) => {
    res.writeHead(up.statusCode, up.headers);
    up.pipe(res);
  });
  upstream.on("error", (err) => {
    if (!res.headersSent) res.writeHead(502, { "content-type": "text/plain" });
    res.end(`docker-agent API unreachable at ${API_URL.origin}: ${err.message}`);
  });
  // Closing the browser stream (Stop) must close the upstream SSE request too.
  res.on("close", () => upstream.destroy());
  req.pipe(upstream);
}

createServer(async (req, res) => {
  const { pathname } = new URL(req.url, HOST_ORIGIN);
  if (pathname.startsWith("/api/")) return proxy(req, res);
  if (pathname === "/config.json") {
    res.writeHead(200, { "content-type": "application/json" });
    return res.end(JSON.stringify({ sandboxOrigin: SANDBOX_ORIGIN }));
  }
  if (pathname === "/favicon.ico") return res.writeHead(204).end();
  const file = pathname === "/" ? "/index.html" : pathname;
  if (!STATIC.has(file)) return res.writeHead(404).end();
  res.writeHead(200, { "content-type": TYPES[extname(file)], "cache-control": "no-store" });
  res.end(await readFile(join(ROOT, file)));
}).listen(PORT, "127.0.0.1", () => console.error(`chat UI on ${HOST_ORIGIN} (API ${API_URL.origin})`));

// CSP per SEP-1865: the spec's restrictive default, widened only by the
// domains the app's resource declares.
function buildCsp(csp = {}) {
  const list = (v) => (Array.isArray(v) ? v.filter((d) => typeof d === "string" && /^[\w.*:/-]+$/.test(d)) : []);
  const res = list(csp.resourceDomains).join(" ");
  const connect = list(csp.connectDomains).join(" ");
  const frames = list(csp.frameDomains).join(" ");
  const base = list(csp.baseUriDomains).join(" ");
  return [
    "default-src 'none'",
    `script-src 'self' 'unsafe-inline' ${res}`,
    `style-src 'self' 'unsafe-inline' ${res}`,
    `img-src 'self' data: ${res}`,
    `media-src 'self' data: ${res}`,
    res && `font-src ${res}`,
    `connect-src ${connect || "'none'"}`,
    `frame-src ${frames || "'none'"}`,
    `base-uri ${base || "'self'"}`,
    "object-src 'none'",
    `frame-ancestors ${HOST_ORIGIN}`,
  ].filter(Boolean).map((d) => d.trim()).join("; ");
}

createServer(async (req, res) => {
  const url = new URL(req.url, SANDBOX_ORIGIN);
  if (url.pathname !== "/sandbox.html") return res.writeHead(404).end();
  let csp;
  try {
    csp = JSON.parse(url.searchParams.get("csp") ?? "null") ?? undefined;
  } catch {
    return res.writeHead(400).end("bad csp");
  }
  const html = (await readFile(join(ROOT, "sandbox.html"), "utf8")).replaceAll("__HOST_ORIGIN__", HOST_ORIGIN);
  res.writeHead(200, { "content-type": "text/html", "content-security-policy": buildCsp(csp), "cache-control": "no-store" });
  res.end(html);
}).listen(SANDBOX_PORT, "127.0.0.1", () => console.error(`app sandbox on ${SANDBOX_ORIGIN}`));
