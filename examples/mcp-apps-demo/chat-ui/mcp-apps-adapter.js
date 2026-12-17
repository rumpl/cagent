// Everything that depends on the experimental MCP Apps API of `serve api`
// (docker/docker-agent#5242). The contract is still a proposal, so keep all
// of it here. Nothing in this module is ever passed into an app iframe.
import { HttpError, readEvents } from "./api.js";

// Single switch for the opt-in. The API server also needs
// `settings.experimental.mcp_apps: true` in its user config.
export const MCP_APPS_ENABLED = true;

export function chatRunHeaders() {
  return MCP_APPS_ENABLED ? { "X-MCP-Apps": "1" } : {};
}

// The one place that decides whether a stream event carries an app. Today
// that's an `mcp_app` event after the matching `tool_call_response`; if the
// app info moves onto the existing tool events, only this function changes.
// Returns null for events without an app.
export function parseAppEvent(event) {
  if (!MCP_APPS_ENABLED || event.type !== "mcp_app") return null;
  return {
    toolCallId: event.tool_call_id,
    appId: event.app_id,
    resourceUri: event.resource_uri,
    tool: event.tool, // MCP wire Tool, incl. _meta
    arguments: event.arguments ?? {},
    result: event.result, // MCP wire CallToolResult, incl. structuredContent
  };
}

// Whether a running tool call will show an app, if the stream says so up
// front. Today's events don't carry tool _meta, so this is usually false and
// the card shows the normal running state until the app event arrives.
export function toolCallHasApp(event) {
  return MCP_APPS_ENABLED && Boolean(event.tool_definition?._meta?.ui?.resourceUri);
}

// The app handle expired or was replaced (HTTP 404).
export class AppGoneError extends Error {}
export class SessionBusyError extends Error {}

const base = (sessionId, appId) => `/api/sessions/${sessionId}/mcp-apps/${encodeURIComponent(appId)}`;

// Returns { html, csp, permissions, prefersBorder } from the app's ui:// resource.
export async function fetchAppResource(sessionId, appId) {
  const res = await fetch(`${base(sessionId, appId)}/resource`);
  if (res.status === 404) throw new AppGoneError("app view expired");
  if (!res.ok) throw new HttpError(res.status, await res.text());
  const { contents } = await res.json();
  const content = contents?.[0];
  if (!content || content.mimeType !== "text/html;profile=mcp-app") {
    throw new Error(`unexpected app resource: ${content?.mimeType ?? "no contents"}`);
  }
  const html = content.text ?? new TextDecoder().decode(Uint8Array.from(atob(content.blob ?? ""), (c) => c.charCodeAt(0)));
  const ui = content._meta?.ui ?? {};
  return { html, csp: ui.csp, permissions: ui.permissions, prefersBorder: ui.prefersBorder };
}

// App → server tool call. Streams events: `tool_call_confirmation` goes to
// onConfirmation (answer with /resume), `mcp_app_result` resolves, `error` rejects.
export async function callAppTool(sessionId, appId, name, args, { onConfirmation, signal } = {}) {
  const res = await fetch(`${base(sessionId, appId)}/tools/call`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify({ name, arguments: args ?? {} }),
    signal,
  });
  if (res.status === 409) throw new SessionBusyError("session busy");
  if (res.status === 404) throw new AppGoneError("app view expired");
  let result;
  let failure;
  await readEvents(res, (event) => {
    if (event.type === "tool_call_confirmation") onConfirmation?.(event);
    else if (event.type === "mcp_app_result") result = event.result;
    else if (event.type === "error") failure = new Error(event.error);
  });
  if (failure) throw failure;
  if (!result) throw new Error("tool call stream ended without a result");
  return result;
}
