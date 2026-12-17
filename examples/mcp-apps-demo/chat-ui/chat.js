import { createSession, listAgents, resume, runAgent } from "./api.js";
import { AppHost } from "./app-host.js";
import { AppGoneError, MCP_APPS_ENABLED, SessionBusyError, callAppTool, fetchAppResource, parseAppEvent, toolCallHasApp } from "./mcp-apps-adapter.js";

const $ = (id) => document.getElementById(id);
function el(tag, props = {}, ...children) {
  const node = Object.assign(document.createElement(tag), props);
  node.append(...children);
  return node;
}
const log = $("log");
const scroll = () => (log.scrollTop = log.scrollHeight);
const say = (cls, text) => { log.append(el("div", { className: `msg ${cls}`, textContent: text })); scroll(); };

const { sandboxOrigin } = await (await fetch("/config.json")).json();
$("apps-note").textContent = MCP_APPS_ENABLED
  ? "MCP Apps: on (experimental, docker/docker-agent#5242). The API server needs settings.experimental.mcp_apps: true in its user config."
  : "MCP Apps: off. Tool calls render as text only.";

let agent;
let sessionId;
let controller; // current chat run
const toolCards = new Map(); // tool_call_id → card
const apps = new Set();
const contexts = new Map(); // app key → { label, text } allowed for the next user message

// One session operation at a time (the API returns 409 when busy). Chat runs
// wait for the lock; app calls only take it when it's free.
const session = {
  held: false,
  waiters: [],
  async run(fn) {
    if (this.held) await new Promise((resolve) => this.waiters.push(resolve));
    else this.held = true;
    try {
      return await fn();
    } finally {
      const next = this.waiters.shift();
      if (next) next();
      else this.held = false;
    }
  },
  tryRun(fn) {
    return this.held ? null : this.run(fn);
  },
};

const retryable = (message) => Object.assign(new Error(message), { code: -32000, data: { retryable: true } });

async function startSession() {
  for (const app of apps) app.destroy();
  apps.clear();
  toolCards.clear();
  contexts.clear();
  renderContexts();
  log.replaceChildren();
  const agents = await listAgents();
  agent = agents[0]?.name;
  if (!agent) throw new Error("serve api has no agents");
  sessionId = (await createSession()).id;
  $("session").textContent = `agent ${agent} · session ${sessionId}`;
}

// --- confirmations --------------------------------------------------------

// onDone(label, box, confirmation) runs after the answer is accepted; by
// default the card collapses to a one-line note.
const collapsePrompt = (label, box, confirmation) =>
  box.replaceWith(el("div", { className: `prompt-note ${confirmation === "reject" ? "rejected" : "approved"}`, textContent: label }));

// One-line summaries for the home dashboard's device actions. The device name
// comes from the arguments (display only); the entity ID is what's acted on.
const SUMMARIES = {
  set_light: (a) => a.on ? `Turn on ${a.name}${a.brightness ? ` at ${a.brightness}%` : ""}` : `Turn off ${a.name}`,
  set_switch: (a) => `Turn ${a.on ? "on" : "off"} ${a.name}`,
  set_climate: (a) => a.temperature !== undefined ? `Set ${a.name} to ${a.temperature}°` : `Set ${a.name} to ${a.hvac_mode} mode`,
  media_play_pause: (a) => `Play/pause ${a.name}`,
  turn_off_room_lights: (a) => `Turn off all lights in ${a.area}`,
};

function describeCall(name, rawArgs) {
  let args = {};
  try { args = JSON.parse(rawArgs || "{}"); } catch {}
  const summary = SUMMARIES[name]?.(args);
  return { args, summary, entity: summary ? args.entity_id : undefined };
}

function confirmationPrompt(parent, event, onDone = collapsePrompt) {
  const name = event.tool_call?.function?.name ?? event.tool_definition?.name;
  const { args, summary, entity } = describeCall(name, event.tool_call?.function?.arguments);
  const box = el("div", { className: "prompt" },
    summary
      ? el("span", { className: "summary" }, el("strong", { textContent: summary }), entity ? el("code", { className: "entity", textContent: entity }) : "")
      : el("span", {}, "Approve ", el("code", { textContent: name }), "?"));
  if (summary) box.append(el("details", {}, el("summary", { textContent: `${name} arguments` }), el("pre", { textContent: JSON.stringify(args, null, 2) })));
  const actions = el("div", { className: "actions" });
  const answer = async (confirmation, label) => {
    for (const b of actions.querySelectorAll("button")) b.disabled = true;
    try {
      await resume(sessionId, confirmation, confirmation === "approve-tool" ? name : undefined);
      onDone(summary ? `${confirmation === "reject" ? "Rejected" : "Approved"}${confirmation === "approve-tool" ? " (always allowed)" : ""}: ${summary}` : label, box, confirmation);
    } catch (err) {
      for (const b of actions.querySelectorAll("button")) b.disabled = false;
      actions.after(el("span", { className: "error", textContent: `resume failed: ${err.message}` }));
    }
  };
  actions.append(el("button", { type: "button", className: "primary", textContent: "Approve", onclick: () => answer("approve", `Approved ${name}`) }));
  actions.append(el("button", { type: "button", className: "secondary", textContent: `Always allow ${name}`, onclick: () => answer("approve-tool", `Approved ${name} (always allowed)`) }));
  actions.append(el("button", { type: "button", className: "danger", textContent: "Reject", onclick: () => answer("reject", `Rejected ${name}`) }));
  box.append(actions);
  parent.append(box);
  scroll();
}

// --- chat turns -----------------------------------------------------------

function toolCard(call) {
  let card = toolCards.get(call.id);
  if (card) return card;
  let args = call.function?.arguments ?? "";
  try { args = JSON.stringify(JSON.parse(args || "{}"), null, 2); } catch {}
  card = el("section", { className: "tool" },
    el("header", {},
      el("span", { className: "tool-icon", textContent: "⚙" }),
      el("code", { className: "tool-name", textContent: call.function?.name ?? "tool" }),
      el("span", { className: "pill", textContent: "running" })),
    el("details", {}, el("summary", { textContent: "Arguments" }), el("pre", { textContent: args })));
  card.querySelector(".pill").dataset.state = "running";
  toolCards.set(call.id, card);
  log.append(card);
  scroll();
  return card;
}

function renderTurn() {
  let text = null;
  let reasoning = null;
  return (event) => {
    switch (event.type) {
      case "agent_choice":
        if (!text) log.append((text = el("div", { className: "msg assistant" })));
        text.textContent += event.content;
        break;
      case "agent_choice_reasoning":
        if (!reasoning) log.append((reasoning = el("details", { className: "reasoning" }, el("summary", { textContent: "Thinking" }), el("pre"))));
        reasoning.querySelector("pre").textContent += event.content;
        break;
      case "tool_call":
        text = reasoning = null;
        if (toolCallHasApp(event)) toolCard(event.tool_call).append(el("div", { className: "app-placeholder", textContent: "app will open when the tool finishes…" }));
        else toolCard(event.tool_call);
        break;
      case "tool_call_confirmation":
        text = reasoning = null;
        confirmationPrompt(toolCard(event.tool_call), event);
        break;
      case "tool_call_response": {
        const card = toolCards.get(event.tool_call_id);
        if (!card) break;
        const pill = card.querySelector(".pill");
        pill.textContent = pill.dataset.state = event.result?.isError ? "error" : "done";
        card.append(el("details", {}, el("summary", { textContent: "Result" }), el("pre", { textContent: event.response })));
        break;
      }
      case "error":
        say("error", event.error);
        break;
      case "session_title":
        document.title = `${event.title} · MCP Apps chat`;
        break;
    }
    // After the switch so a tool call's card exists before its app mounts under it.
    const app = parseAppEvent(event);
    if (app) mountApp(app).catch((err) => say("error", `app ${app.resourceUri}: ${err.message}`));
    scroll();
  };
}

function sendChat(userText) {
  const attached = [...contexts.values()];
  contexts.clear();
  renderContexts();
  const content = [...attached.map((c) => `[Context from the ${c.label} app]\n${c.text}`), userText].join("\n\n");
  say("user", userText);
  if (attached.length) say("info", `attached context from: ${attached.map((c) => c.label).join(", ")}`);
  return session.run(async () => {
    controller = new AbortController();
    $("stop").disabled = false;
    try {
      await runAgent(sessionId, agent, content, { signal: controller.signal, onEvent: renderTurn() });
    } catch (err) {
      say(err.name === "AbortError" ? "info" : "error", err.name === "AbortError" ? "stopped" : err.message);
    } finally {
      controller = null;
      $("stop").disabled = true;
      for (const b of log.querySelectorAll(".prompt button")) if (!b.closest(".app")) b.disabled = true;
    }
  });
}

// --- apps -----------------------------------------------------------------

const blocksToText = (params) =>
  (params.content ?? []).filter((b) => b.type === "text").map((b) => b.text).join("\n") ||
  (params.structuredContent ? JSON.stringify(params.structuredContent) : "");

async function mountApp(app) {
  const card = toolCards.get(app.toolCallId) ?? log;
  card.querySelector(".app-placeholder")?.remove();
  const label = app.tool?.title ?? app.tool?.name ?? app.resourceUri;
  const key = `${app.toolCallId}`;
  const box = el("div", { className: "app" });
  const activity = el("div", { className: "activity" });
  card.append(box);
  let host;
  let calls = 0;
  let inFlight = false; // one outstanding app call per app: a pending approval blocks further polls
  let contextPrompt = null;

  // The handle expired or was replaced: keep the view, grey it out, offer to rerun the tool.
  const expire = () => {
    if (box.classList.contains("expired")) return;
    box.classList.add("expired");
    const name = app.tool?.name ?? "the tool";
    box.append(el("div", { className: "expired-note" },
      el("span", { textContent: "This app view is no longer available." }),
      el("button", { type: "button", className: "secondary", textContent: "Rerun", onclick: () => sendChat(`Please run the ${name} tool again with these arguments: ${JSON.stringify(app.arguments)}`) })));
  };

  let resource;
  try {
    resource = await fetchAppResource(sessionId, app.appId);
  } catch (err) {
    if (err instanceof AppGoneError) return expire();
    throw err;
  }

  // app_id and sessionId stay in these closures; the iframe never sees them.
  host = new AppHost({
    container: box,
    sandboxOrigin,
    resource,
    tool: app.tool,
    handlers: {
      callTool: async (name, args) => {
        if (box.classList.contains("expired")) throw new Error("This app view is no longer available");
        if (inFlight) throw retryable("Previous call still pending, retry later");
        // Chat runs wait for the session; app calls skip the tick instead of queueing.
        const run = session.tryRun(async () => {
          inFlight = true;
          activity.textContent = `app → ${name}…`;
          try {
            const result = await callAppTool(sessionId, app.appId, name, args, {
              onConfirmation: (event) => confirmationPrompt(box, event, (_label, prompt) => prompt.remove()),
            });
            activity.textContent = `app tool calls: ${++calls} (last: ${name} ${result.isError ? "error" : "ok"})`;
            return result;
          } catch (err) {
            if (err instanceof SessionBusyError) throw retryable("Session is busy, retry later");
            if (err instanceof AppGoneError) expire();
            activity.textContent = `app → ${name} failed: ${err.message}`;
            throw err;
          } finally {
            inFlight = false;
          }
        });
        if (!run) throw retryable("Session is busy, retry later");
        return run;
      },
      message: (params) =>
        new Promise((resolve) => {
          const text = blocksToText(params);
          const prompt = el("div", { className: "prompt" },
            el("span", { textContent: `${label} wants to send this message:` }),
            el("blockquote", { textContent: text }));
          const done = (sent) => { prompt.remove(); resolve(sent ? {} : { isError: true }); if (sent) sendChat(text); };
          prompt.append(el("div", { className: "actions" },
            el("button", { type: "button", className: "primary", textContent: "Send", onclick: () => done(true) }),
            el("button", { type: "button", textContent: "Discard", onclick: () => done(false) })));
          box.append(prompt);
          scroll();
        }),
      updateContext: (params) =>
        new Promise((resolve, reject) => {
          contextPrompt?.supersede();
          const text = blocksToText(params);
          const prompt = el("div", { className: "prompt" },
            el("span", { textContent: `${label} wants to update the agent's context:` }),
            el("blockquote", { textContent: text.length > 400 ? `${text.slice(0, 400)}…` : text }));
          const finish = (allowed) => {
            prompt.remove();
            contextPrompt = null;
            if (!allowed) return reject(new Error("Context update denied by user"));
            contexts.set(key, { label, text });
            renderContexts();
            resolve({});
          };
          prompt.append(el("div", { className: "actions" },
            el("button", { type: "button", className: "primary", textContent: "Allow", onclick: () => finish(true) }),
            el("button", { type: "button", textContent: "Deny", onclick: () => finish(false) })));
          contextPrompt = { supersede: () => { prompt.remove(); reject(new Error("Superseded by a newer update")); } };
          box.append(prompt);
          scroll();
        }),
      log: (params) => console.info(`[${label}]`, params?.data ?? params),
    },
  });
  apps.add(host);
  box.append(activity);
  host.sendToolInput(app.arguments);
  if (app.result) host.sendToolResult(app.result);
  else host.sendToolCancelled("tool call produced no result");
}

function renderContexts() {
  $("contexts").replaceChildren(...[...contexts].map(([key, c]) =>
    el("span", { className: "chip", textContent: `${c.label} context · attached to your next message` },
      el("button", { type: "button", title: "Remove", textContent: "×", onclick: () => { contexts.delete(key); renderContexts(); } }))));
}

// --- wiring ---------------------------------------------------------------

$("composer").onsubmit = (e) => {
  e.preventDefault();
  const text = $("input").value.trim();
  if (!text) return;
  $("input").value = "";
  fitInput();
  sendChat(text);
};
const fitInput = () => {
  const input = $("input");
  input.style.height = "auto";
  input.style.height = `${input.scrollHeight}px`;
};
$("input").oninput = fitInput;
$("input").onkeydown = (e) => {
  if (e.key === "Enter" && !e.shiftKey) {
    e.preventDefault();
    $("composer").requestSubmit();
  }
};
$("stop").onclick = () => controller?.abort();
$("new-session").onclick = () => session.run(startSession).catch((err) => say("error", err.message));

await session.run(startSession).catch((err) => say("error", `could not start a session: ${err.message}`));
