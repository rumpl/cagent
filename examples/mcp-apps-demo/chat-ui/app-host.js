// Host side of the MCP Apps bridge (SEP-1865, ext-apps 2.1.0): one instance per
// rendered app. The iframe only sees bridge messages; anything that needs the
// API goes through the `handlers` callbacks, which run in the parent page.
const PROTOCOL_VERSION = "2026-01-26";
// Standardized SEP-1865 style variables, matching chat-ui/style.css. light-dark()
// resolves against the theme the app applies from hostContext.theme.
const STYLE_VARIABLES = {
  "--color-background-primary": "light-dark(#ffffff, #171a21)",
  "--color-background-secondary": "light-dark(#f4f5f7, #1f232c)",
  "--color-text-primary": "light-dark(#111827, #e6e8ec)",
  "--color-text-secondary": "light-dark(#6b7280, #9aa1ad)",
  "--color-text-inverse": "light-dark(#ffffff, #0f1115)",
  "--color-text-info": "light-dark(#4f46e5, #818cf8)",
  "--color-border-primary": "light-dark(#e5e7eb, #2c313c)",
  "--font-sans": 'system-ui, -apple-system, "Segoe UI", Roboto, sans-serif',
  "--font-mono": 'ui-monospace, SFMono-Regular, Menlo, monospace',
  "--border-radius-md": "8px",
};
const theme = () => (matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light");

export class AppHost {
  // handlers: { callTool(name, args), message(params), updateContext(params), log(params) }
  constructor({ container, sandboxOrigin, resource, tool, handlers }) {
    this.sandboxOrigin = sandboxOrigin;
    this.handlers = handlers;
    this.tool = tool;
    this.resource = resource;
    this.initialized = false;
    this.outbox = [];

    const url = new URL("/sandbox.html", sandboxOrigin);
    if (resource.csp) url.searchParams.set("csp", JSON.stringify(resource.csp));
    this.iframe = document.createElement("iframe");
    this.iframe.className = `app-frame${resource.prefersBorder === false ? "" : " bordered"}`;
    this.iframe.title = tool?.title ?? tool?.name ?? "MCP App";
    // The proxy needs its own origin to receive the HTML; the app itself runs opaque inside it.
    this.iframe.setAttribute("sandbox", "allow-scripts allow-same-origin allow-forms");
    this.iframe.setAttribute("scrolling", "no");
    const allow = { camera: "camera", microphone: "microphone", geolocation: "geolocation", clipboardWrite: "clipboard-write" };
    const granted = Object.keys(resource.permissions ?? {}).map((p) => allow[p]).filter(Boolean);
    if (granted.length) this.iframe.setAttribute("allow", granted.join("; "));
    this.iframe.src = url.href;

    this.onMessage = (event) => {
      if (event.source !== this.iframe.contentWindow || event.origin !== this.sandboxOrigin) return;
      if (event.data?.jsonrpc === "2.0") this.receive(event.data);
    };
    addEventListener("message", this.onMessage);
    this.themeQuery = matchMedia("(prefers-color-scheme: dark)");
    this.onTheme = () => this.notify("ui/notifications/host-context-changed", { theme: theme() });
    this.themeQuery.addEventListener("change", this.onTheme);
    container.append(this.iframe);
  }

  post(msg) {
    this.iframe.contentWindow?.postMessage({ jsonrpc: "2.0", ...msg }, this.sandboxOrigin);
  }

  // Nothing but the handshake reply goes out before `ui/notifications/initialized`.
  notify(method, params) {
    if (this.initialized) this.post({ method, params });
    else this.outbox.push({ method, params });
  }

  sendToolInput(args) { this.notify("ui/notifications/tool-input", { arguments: args ?? {} }); }
  sendToolResult(result) { this.notify("ui/notifications/tool-result", result); }
  sendToolCancelled(reason) { this.notify("ui/notifications/tool-cancelled", { reason }); }

  async receive(msg) {
    const { resource } = this;
    if (msg.method === "ui/notifications/sandbox-proxy-ready") {
      this.post({ method: "ui/notifications/sandbox-resource-ready", params: { html: resource.html, csp: resource.csp, permissions: resource.permissions } });
      return;
    }
    if (msg.method === "ui/notifications/initialized") {
      this.initialized = true;
      for (const m of this.outbox.splice(0)) this.post(m);
      return;
    }
    if (msg.method === "ui/notifications/size-changed") {
      const { height } = msg.params ?? {};
      if (Number.isFinite(height)) this.iframe.style.height = `${Math.min(Math.max(height, 40), 8000)}px`;
      return;
    }
    if (msg.method === "notifications/message") return this.handlers.log?.(msg.params);
    if (msg.id === undefined || !msg.method) return;

    try {
      this.post({ id: msg.id, result: await this.handle(msg.method, msg.params ?? {}) });
    } catch (err) {
      this.post({ id: msg.id, error: { code: err.code ?? -32000, message: err.message, ...(err.data ? { data: err.data } : {}) } });
    }
  }

  async handle(method, params) {
    switch (method) {
      case "ui/initialize":
        return {
          protocolVersion: PROTOCOL_VERSION,
          hostInfo: { name: "mcp-apps-demo-chat", version: "0.1.0" },
          hostCapabilities: {
            openLinks: {},
            serverTools: {},
            logging: {},
            updateModelContext: { text: {} },
            message: { text: {} },
            sandbox: { csp: this.resource.csp ?? {}, permissions: this.resource.permissions ?? {} },
          },
          hostContext: {
            ...(this.tool ? { toolInfo: { tool: this.tool } } : {}),
            theme: theme(),
            styles: { variables: STYLE_VARIABLES },
            displayMode: "inline",
            availableDisplayModes: ["inline"],
            containerDimensions: { maxHeight: 8000 },
            platform: "web",
            locale: navigator.language,
            timeZone: Intl.DateTimeFormat().resolvedOptions().timeZone,
          },
        };
      case "ping":
        return {};
      case "tools/call":
        return this.handlers.callTool(params.name, params.arguments ?? {});
      case "ui/message":
        return this.handlers.message(params);
      case "ui/update-model-context":
        return this.handlers.updateContext(params);
      case "ui/open-link": {
        const url = new URL(params.url);
        if (!["http:", "https:"].includes(url.protocol)) throw new Error("Only http(s) links can be opened");
        if (!confirm(`The app wants to open:\n${url.href}`)) throw new Error("Link opening denied by user");
        open(url.href, "_blank", "noopener,noreferrer");
        return {};
      }
      case "ui/request-display-mode":
        return { mode: "inline" };
      case "resources/read":
      case "resources/list":
        // Not advertised (no serverResources): the API only serves the app's own page.
        throw Object.assign(new Error("Resource reads are not supported by this host"), { code: -32601 });
      default:
        throw Object.assign(new Error(`Method not supported: ${method}`), { code: -32601 });
    }
  }

  destroy() {
    removeEventListener("message", this.onMessage);
    this.themeQuery.removeEventListener("change", this.onTheme);
    this.iframe.remove();
  }
}
