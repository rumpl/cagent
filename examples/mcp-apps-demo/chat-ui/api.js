// Existing `docker-agent serve api` endpoints (pkg/server/server.go).
import { chatRunHeaders } from "./mcp-apps-adapter.js";

export class HttpError extends Error {
  constructor(status, body) {
    super(`HTTP ${status}: ${body}`);
    this.status = status;
  }
}

async function json(method, path, body) {
  const res = await fetch(path, {
    method,
    headers: body === undefined ? {} : { "content-type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (!res.ok) throw new HttpError(res.status, await res.text());
  return res.json();
}

// Reads a `data: {json}\n\n` event stream, calling onEvent per event.
export async function readEvents(res, onEvent) {
  if (!res.ok) throw new HttpError(res.status, await res.text());
  const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
  let buf = "";
  for (;;) {
    const { value, done } = await reader.read();
    if (done) return;
    buf += value;
    let end;
    while ((end = buf.indexOf("\n\n")) >= 0) {
      const chunk = buf.slice(0, end);
      buf = buf.slice(end + 2);
      const data = chunk.split("\n").filter((l) => l.startsWith("data:")).map((l) => l.slice(5).trimStart()).join("\n");
      if (data) onEvent(JSON.parse(data));
    }
  }
}

export const listAgents = () => json("GET", "/api/agents");
export const createSession = () => json("POST", "/api/sessions", {});

// confirmation: "approve" | "approve-tool" (with toolName) | "reject"
export const resume = (sessionId, confirmation, toolName) =>
  json("POST", `/api/sessions/${sessionId}/resume`, { confirmation, ...(toolName ? { tool_name: toolName } : {}) });

// Streams one agent turn. Aborting `signal` closes the stream, which cancels the run.
export async function runAgent(sessionId, agent, content, { signal, onEvent }) {
  const res = await fetch(`/api/sessions/${sessionId}/agent/${encodeURIComponent(agent)}`, {
    method: "POST",
    headers: { "content-type": "application/json", ...chatRunHeaders() },
    body: JSON.stringify({ messages: [{ role: "user", content }] }),
    signal,
  });
  await readEvents(res, onEvent);
}
