import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "../../App";
import { clearStoredToken } from "../../api";
import { navigate } from "../../router";
import {
  type AuthStatusResponse,
  type ConnectTargetsResponse,
  ErrCodeConflict,
  ErrCodeForbidden,
  ErrCodeLocalServerUnreachable,
  ErrCodeModelNotFound,
  ErrCodeServiceUnavailable,
  ErrCodeTooManyRequests,
  ErrCodeUnauthorized,
  type LocalDiscoverResponse,
  type ProvidersResponse,
} from "../../types.generated";

let dispose: (() => void) | undefined;

const sampleTargets: ConnectTargetsResponse = {
  targets: [
    {
      name: "monarch",
      display_name: "Monarch Money",
      supports_accounts: false,
      supports_paste: false,
      status: { connected: false },
    },
    {
      name: "walmart",
      display_name: "Walmart",
      supports_accounts: true,
      supports_paste: false,
      status: {
        connected: true,
        accounts: ["primary", "partner"],
        source: "keyring",
        expires_at: "2027-01-15T12:00:00Z",
      },
    },
    {
      name: "costco",
      display_name: "Costco",
      supports_accounts: true,
      supports_paste: true,
      status: { connected: false },
    },
  ],
};

const sampleProviders: ProvidersResponse = {
  providers: [
    {
      provider: "walmart",
      account: "primary",
      target: "walmart:primary",
      display_name: "Walmart (primary)",
      supports_accounts: true,
      enabled: true,
      configured: true,
      status: "configured",
      lookback_days: 30,
      max_orders: 20,
    },
    {
      provider: "target",
      target: "target",
      display_name: "Target",
      supports_accounts: false,
      enabled: true,
      configured: false,
      status: "not_configured",
      lookback_days: 30,
      max_orders: 20,
      detail: "Missing session cookie",
      fix_hint: "itemize target login",
    },
    {
      provider: "homedepot",
      target: "homedepot",
      display_name: "Home Depot",
      supports_accounts: false,
      enabled: false,
      configured: false,
      status: "disabled",
      lookback_days: 30,
      max_orders: 20,
      detail: "disabled",
      fix_hint: "Enable homedepot in config.yaml and run itemize homedepot login",
    },
  ],
  count: 3,
};

const sampleAuthStatus: AuthStatusResponse = {
  storage: "keyring",
  registered_providers: ["chatgpt", "openrouter"],
  credentials: [
    {
      provider: "openrouter",
      kind: "oauth_pkce",
      has_secret: true,
      expires_at: "2027-02-01T00:00:00Z",
      expired: false,
    },
  ],
  effective_backend: {
    provider: "openrouter",
    model: "openai/gpt-4.1-mini",
    endpoint: "https://openrouter.ai/api/v1",
    configured: true,
    precedence_source: "auth_store",
    warnings: ["Using fallback pricing table"],
    fix_hint: "Run itemize auth status to inspect details",
  },
};

const sampleDiscover: LocalDiscoverResponse = {
  servers: [
    {
      kind: "ollama",
      name: "Ollama",
      base_url: "http://127.0.0.1:11434",
      reachable: true,
      models: ["llama3.2:latest", "qwen2.5:7b"],
      recommended_model: "qwen2.5:7b",
    },
    {
      kind: "lmstudio",
      name: "LM Studio",
      base_url: "http://127.0.0.1:1234/v1",
      reachable: false,
      models: [],
      error: "connection refused",
    },
  ],
};

function jsonResponse(body: unknown, status = 200, statusText = "OK"): Response {
  return new Response(JSON.stringify(body), {
    status,
    statusText,
    headers: { "Content-Type": "application/json" },
  });
}

function mountConnect(): HTMLDivElement {
  navigate("/connect", { replace: true });
  const container = document.createElement("div");
  document.body.append(container);
  dispose = render(() => <App />, container);
  flush();
  return container;
}

function findButton(root: ParentNode, text: string): HTMLButtonElement | undefined {
  return Array.from(root.querySelectorAll("button")).find((b) => b.textContent?.trim() === text);
}

function findCard(container: HTMLElement, heading: string): HTMLElement {
  const card = Array.from(container.querySelectorAll("article")).find(
    (el) => el.querySelector("h3, h4")?.textContent?.trim() === heading,
  );
  if (!card) {
    throw new Error(`card not found: ${heading}`);
  }
  return card;
}

function mockDefaultFetch(
  override?: (url: string, init?: RequestInit) => Promise<Response> | undefined,
) {
  return vi.fn((url: string, init?: RequestInit) => {
    const custom = override?.(url, init);
    if (custom) {
      return custom;
    }
    if (url === "/api/connect/targets") {
      return Promise.resolve(jsonResponse(sampleTargets));
    }
    if (url === "/api/auth/status") {
      return Promise.resolve(jsonResponse(sampleAuthStatus));
    }
    if (url === "/api/providers") {
      return Promise.resolve(jsonResponse(sampleProviders));
    }
    throw new Error(`unexpected fetch URL: ${url}`);
  });
}

afterEach(() => {
  dispose?.();
  dispose = undefined;
  document.body.replaceChildren();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  clearStoredToken();
  window.sessionStorage.clear();
  navigate("/", { replace: true });
  flush();
});

describe("ConnectView", () => {
  it("renders target cards, CLI-only hints without connect buttons, effective backend, and never probes local LLMs on mount", async () => {
    const localSetItem = vi.fn();
    vi.stubGlobal("localStorage", { setItem: localSetItem });
    const fetchMock = mockDefaultFetch();
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).not.toContain("Loading…");
      expect(container.textContent).toContain("Monarch Money");
      expect(container.textContent).toContain("Walmart");
      expect(container.textContent).toContain("Costco");
      expect(container.textContent).toContain("Target");
      expect(container.textContent).toContain("Home Depot");
    });

    // Route registration marks Connect nav link active.
    const connectLink = Array.from(container.querySelectorAll("nav a")).find(
      (a) => a.textContent?.trim() === "Connect",
    );
    expect(connectLink?.getAttribute("aria-current")).toBe("page");

    // Account selector appears only for supports_accounts targets.
    const monarchCard = findCard(container, "Monarch Money");
    const walmartCard = findCard(container, "Walmart");
    const costcoCard = findCard(container, "Costco");
    expect(monarchCard.querySelector("select")).toBeNull();
    expect(monarchCard.querySelector("textarea")).toBeNull();
    expect(walmartCard.querySelector("select")).not.toBeNull();
    expect(walmartCard.textContent).toContain("primary, partner");
    expect(costcoCard.querySelector("textarea")).not.toBeNull();

    // CLI-only providers render fix_hint and no Connect button.
    const targetCard = findCard(container, "Target");
    expect(targetCard.textContent).toContain("CLI only");
    expect(targetCard.textContent).toContain("itemize target login");
    expect(targetCard.querySelector("button")).toBeNull();

    const hdCard = findCard(container, "Home Depot");
    expect(hdCard.textContent).toContain("itemize homedepot login");
    expect(hdCard.querySelector("button")).toBeNull();

    // Effective AI backend fields render cleanly.
    expect(container.textContent).toContain("openai/gpt-4.1-mini");
    expect(container.textContent).toContain("https://openrouter.ai/api/v1");
    expect(container.textContent).toContain("auth_store");
    expect(container.textContent).toContain("keyring");
    expect(container.textContent).toContain("Using fallback pricing table");
    expect(container.textContent).toContain("Run itemize auth status to inspect details");

    // Never auto-probe local LLMs or touch localStorage/sessionStorage on mount.
    expect(fetchMock.mock.calls.some(([u]) => String(u).includes("/api/auth/local/discover"))).toBe(
      false,
    );
    expect(localSetItem).not.toHaveBeenCalled();
    expect(window.sessionStorage.length).toBe(0);
  });

  it("polls browser connect flow through starting -> waiting_for_login -> validating -> committing -> completed", async () => {
    vi.useFakeTimers();
    const states = [
      { state: "waiting_for_login", message: "Sign in in the browser window" },
      { state: "validating", message: "Validating session" },
      { state: "committing", message: "Saving credentials" },
      {
        state: "completed",
        message: "Connected",
        connection: {
          target: "monarch",
          storage_backend: "keyring",
          shadow_warning: "Env var overrides saved session",
        },
      },
    ];
    let pollIdx = 0;
    let targetCalls = 0;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/connect/targets") {
        targetCalls++;
        if (targetCalls >= 2) {
          return Promise.resolve(
            jsonResponse({
              targets: sampleTargets.targets.map((t) =>
                t.name === "monarch" ? { ...t, status: { connected: true, source: "keyring" } } : t,
              ),
            }),
          );
        }
        return Promise.resolve(jsonResponse(sampleTargets));
      }
      if (url === "/api/connect/monarch/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            {
              flow_id: "cf-1",
              target: "monarch",
              state: "starting",
              message: "Launching browser",
            },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/connect/flows/cf-1") {
        const next = states[pollIdx++] ?? states[states.length - 1];
        return Promise.resolve(
          jsonResponse({
            flow_id: "cf-1",
            target: "monarch",
            ...next,
          }),
        );
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Monarch Money");
    });

    const monarchCard = findCard(container, "Monarch Money");
    findButton(monarchCard, "Connect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(monarchCard.textContent).toContain("Starting…");
      expect(monarchCard.textContent).toContain("Launching browser");
      expect(findButton(monarchCard, "Cancel")?.disabled).toBe(false);
    });

    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      flush();
      expect(monarchCard.textContent).toContain("Waiting for login…");
    });

    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      flush();
      expect(monarchCard.textContent).toContain("Validating…");
    });

    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      flush();
      expect(monarchCard.textContent).toContain("Saving credentials…");
      expect(findButton(monarchCard, "Cancel")?.disabled).toBe(true);
    });

    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      flush();
      const updatedCard = findCard(container, "Monarch Money");
      expect(updatedCard.textContent).toContain("Completed");
      expect(updatedCard.textContent).toContain("Stored in keyring");
      expect(updatedCard.textContent).toContain("Env var overrides saved session");
      expect(updatedCard.querySelector(".connect-card-head .badge-ok")?.textContent).toBe(
        "Connected",
      );
      expect(targetCalls).toBe(2);
    });

    // Polling must stop after terminal state.
    const pollCallsBefore = fetchMock.mock.calls.filter(
      ([u]) => u === "/api/connect/flows/cf-1",
    ).length;
    await vi.advanceTimersByTimeAsync(3000);
    expect(fetchMock.mock.calls.filter(([u]) => u === "/api/connect/flows/cf-1").length).toBe(
      pollCallsBefore,
    );
  });

  it("validates paste input, submits with custom account, clears textarea immediately, and never persists cookies", async () => {
    const localSetItem = vi.fn();
    vi.stubGlobal("localStorage", { setItem: localSetItem });
    const secretPayload = "sessionid=super-secret-cookie-value";
    let sentBody: string | undefined;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/connect/costco/start" && init?.method === "POST") {
        sentBody = typeof init.body === "string" ? init.body : undefined;
        return Promise.resolve(
          jsonResponse(
            {
              flow_id: "cf-paste",
              target: "costco",
              account: "partner",
              state: "completed",
              connection: { target: "costco", account: "partner", storage_backend: "keyring" },
            },
            202,
            "Accepted",
          ),
        );
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Costco");
    });

    const costcoCard = findCard(container, "Costco");

    // Empty paste fails validation client-side without calling fetch.
    findButton(costcoCard, "Submit paste")?.click();
    flush();
    expect(costcoCard.querySelector('[role="alert"]')?.textContent).toContain(
      "Paste credentials before submitting.",
    );
    expect(sentBody).toBeUndefined();

    // Select custom account.
    const select = costcoCard.querySelector("select");
    expect(select).not.toBeNull();
    if (select) {
      select.value = "__custom__";
      select.dispatchEvent(new Event("change", { bubbles: true }));
      flush();
    }
    const customInput = costcoCard.querySelector<HTMLInputElement>('input[type="text"]');
    expect(customInput).not.toBeNull();
    if (customInput) {
      customInput.value = "partner";
      customInput.dispatchEvent(new Event("input", { bubbles: true }));
      flush();
    }

    // Enter secret payload, test Clear paste works, then re-enter and submit.
    const textarea = costcoCard.querySelector("textarea");
    expect(textarea).not.toBeNull();
    if (!textarea) return;
    textarea.value = "temp-draft";
    textarea.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    findButton(costcoCard, "Clear paste")?.click();
    flush();
    expect(textarea.value).toBe("");

    textarea.value = secretPayload;
    textarea.dispatchEvent(new Event("input", { bubbles: true }));
    flush();

    findButton(costcoCard, "Submit paste")?.click();
    flush();

    // Cleared synchronously before request settles.
    expect(textarea.value).toBe("");

    await vi.waitFor(() => {
      flush();
      expect(costcoCard.textContent).toContain("Stored in keyring");
    });

    expect(sentBody).toBe(JSON.stringify({ account: "partner", paste: secretPayload }));
    expect(container.textContent).not.toContain(secretPayload);
    expect(localSetItem).not.toHaveBeenCalled();
    expect(window.sessionStorage.length).toBe(0);
  });

  it("cancels active connect flow and handles inline-confirmed disconnect with account query", async () => {
    vi.useFakeTimers();
    let disconnectUrl: string | undefined;
    let walmartDisconnected = false;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/connect/targets" && walmartDisconnected) {
        return Promise.resolve(
          jsonResponse({
            targets: sampleTargets.targets.map((t) =>
              t.name === "walmart" ? { ...t, status: { connected: false } } : t,
            ),
          }),
        );
      }
      if (url === "/api/connect/monarch/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            { flow_id: "cf-cancel", target: "monarch", state: "waiting_for_login" },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/connect/flows/cf-cancel" && init?.method === "DELETE") {
        return Promise.resolve(
          jsonResponse({
            flow_id: "cf-cancel",
            state: "canceled",
            message: "Connect flow cancelled successfully",
          }),
        );
      }
      if (url === "/api/connect/flows/cf-cancel") {
        return Promise.resolve(
          jsonResponse({ flow_id: "cf-cancel", target: "monarch", state: "waiting_for_login" }),
        );
      }
      if (url.startsWith("/api/connect/walmart") && init?.method === "DELETE") {
        disconnectUrl = url;
        walmartDisconnected = true;
        return Promise.resolve(
          jsonResponse({
            target: "walmart",
            account: "partner",
            message: "Disconnected walmart (partner)",
          }),
        );
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Monarch Money");
    });

    // Cancel flow stops polling.
    const monarchCard = findCard(container, "Monarch Money");
    findButton(monarchCard, "Connect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(monarchCard, "Cancel")).toBeDefined();
    });
    findButton(monarchCard, "Cancel")?.click();
    await vi.waitFor(() => {
      flush();
      expect(monarchCard.textContent).toContain("Canceled");
    });
    await vi.advanceTimersByTimeAsync(3000);
    expect(
      fetchMock.mock.calls.filter(
        ([u, init]) =>
          u === "/api/connect/flows/cf-cancel" && (!init?.method || init.method === "GET"),
      ),
    ).toHaveLength(0);

    // Inline-confirmed disconnect cancels cleanly on Keep connected, then deletes selected account.
    const walmartCard = findCard(container, "Walmart");
    const select = walmartCard.querySelector("select");
    if (select) {
      select.value = "partner";
      select.dispatchEvent(new Event("change", { bubbles: true }));
      flush();
    }
    findButton(walmartCard, "Disconnect")?.click();
    flush();
    expect(walmartCard.textContent).toContain("Disconnect Walmart (partner)?");
    findButton(walmartCard, "Keep connected")?.click();
    flush();
    expect(disconnectUrl).toBeUndefined();
    expect(walmartCard.querySelector(".inline-confirm")).toBeNull();

    findButton(walmartCard, "Disconnect")?.click();
    flush();
    findButton(walmartCard, "Confirm disconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(disconnectUrl).toBe("/api/connect/walmart?account=partner");
      const updatedWalmart = findCard(container, "Walmart");
      expect(updatedWalmart.querySelector(".inline-confirm")).toBeNull();
      expect(updatedWalmart.querySelector(".connect-card-head .badge-muted")?.textContent).toBe(
        "Not connected",
      );
    });
  });

  it("handles OAuth PKCE flow with https URL, rejects javascript: URL, cancels OAuth, and disconnects saved credentials", async () => {
    vi.useFakeTimers();
    let deletedAuthProvider: string | undefined;
    let authFlowCalls = 0;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/auth/status" && deletedAuthProvider) {
        return Promise.resolve(
          jsonResponse({
            ...sampleAuthStatus,
            credentials: [],
            effective_backend: {
              configured: false,
              precedence_source: "none",
            },
          }),
        );
      }
      if (url === "/api/auth/chatgpt/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            {
              flow_id: "af-gpt",
              provider: "chatgpt",
              status: "pending",
              auth_url: "https://auth.example.com/authorize?state=xyz",
              redirect_uri: "http://127.0.0.1:4123/callback",
              expires_at: "2026-12-26T21:00:00Z",
              browser_opened: false,
            },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/auth/flows/af-gpt") {
        authFlowCalls++;
        return Promise.resolve(
          jsonResponse({
            flow_id: "af-gpt",
            provider: "chatgpt",
            status: "completed",
            credential: { provider: "chatgpt", kind: "oauth_pkce", has_secret: true },
          }),
        );
      }
      if (url === "/api/auth/openrouter/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            {
              flow_id: "af-bad",
              provider: "openrouter",
              status: "pending",
              auth_url: "javascript:alert(1)",
              redirect_uri: "http://127.0.0.1:4123/callback",
              expires_at: "2026-12-26T21:00:00Z",
              browser_opened: false,
            },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/auth/flows/af-bad" && init?.method === "DELETE") {
        return Promise.resolve(
          jsonResponse({
            flow_id: "af-bad",
            status: "cancelled",
            message: "Auth flow cancelled successfully",
          }),
        );
      }
      if (url === "/api/auth/openrouter" && init?.method === "DELETE") {
        deletedAuthProvider = "openrouter";
        return Promise.resolve(
          jsonResponse({
            provider: "openrouter",
            message: "Removed saved credentials for openrouter",
          }),
        );
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("ChatGPT");
      expect(container.textContent).toContain("OpenRouter");
    });

    // Valid https: auth_url renders safe external link and completes via polling.
    const chatgptCard = findCard(container, "ChatGPT");
    findButton(chatgptCard, "Connect ChatGPT")?.click();
    await vi.waitFor(() => {
      flush();
      const link = chatgptCard.querySelector("a");
      expect(link?.getAttribute("href")).toBe("https://auth.example.com/authorize?state=xyz");
      expect(link?.getAttribute("target")).toBe("_blank");
      expect(link?.getAttribute("rel")).toBe("noopener noreferrer");
    });

    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      flush();
      expect(authFlowCalls).toBe(1);
      expect(chatgptCard.textContent).toContain("Completed");
      expect(chatgptCard.querySelector("a")).toBeNull();
    });

    // javascript: auth_url is strictly rejected and never rendered as an anchor.
    const openRouterCard = findCard(container, "OpenRouter");
    findButton(openRouterCard, "Connect OpenRouter")?.click();
    await vi.waitFor(() => {
      flush();
      expect(openRouterCard.querySelector("a")).toBeNull();
      expect(openRouterCard.textContent).toContain(
        "Refused unsafe authorization URL (must use https:).",
      );
    });
    expect(container.querySelector('a[href^="javascript:"]')).toBeNull();

    // Cancel pending OAuth flow.
    findButton(openRouterCard, "Cancel")?.click();
    await vi.waitFor(() => {
      flush();
      expect(openRouterCard.textContent).toContain("Canceled");
    });

    // Inline-confirmed disconnect on saved credential unmounts confirm and refreshes auth status.
    const credRow = container.querySelector(".connect-cred-row");
    expect(credRow).not.toBeNull();
    if (!credRow) return;
    findButton(credRow, "Disconnect")?.click();
    flush();
    findButton(credRow, "Confirm disconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(deletedAuthProvider).toBe("openrouter");
      expect(container.querySelector(".inline-confirm")).toBeNull();
      expect(container.querySelector(".connect-cred-row")).toBeNull();
      expect(container.textContent).toContain("No saved AI credentials.");
      expect(findCard(container, "OpenRouter").textContent).toContain("Not connected");
    });
  });

  it("discovers local LLMs only on click and selects a model", async () => {
    let discoverCalls = 0;
    let selectBody: string | undefined;
    let selectedOllama = false;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/auth/status" && selectedOllama) {
        return Promise.resolve(
          jsonResponse({
            ...sampleAuthStatus,
            credentials: [
              ...sampleAuthStatus.credentials,
              {
                provider: "ollama",
                kind: "local",
                has_secret: false,
                model: "llama3.2:latest",
                base_url: "http://127.0.0.1:11434",
              },
            ],
            effective_backend: {
              provider: "ollama",
              model: "llama3.2:latest",
              endpoint: "http://127.0.0.1:11434/v1",
              configured: true,
              precedence_source: "auth_store",
            },
          }),
        );
      }
      if (url === "/api/auth/local/discover") {
        discoverCalls++;
        return Promise.resolve(jsonResponse(sampleDiscover));
      }
      if (url === "/api/auth/local/select" && init?.method === "POST") {
        selectedOllama = true;
        selectBody = typeof init.body === "string" ? init.body : undefined;
        return Promise.resolve(
          jsonResponse({
            credential: {
              provider: "ollama",
              kind: "local",
              has_secret: false,
              model: "llama3.2:latest",
              base_url: "http://127.0.0.1:11434",
            },
            effective_backend: {
              provider: "ollama",
              model: "llama3.2:latest",
              endpoint: "http://127.0.0.1:11434/v1",
              configured: true,
              precedence_source: "auth_store",
            },
          }),
        );
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(findButton(container, "Discover local LLMs")).toBeDefined();
    });
    expect(discoverCalls).toBe(0);

    findButton(container, "Discover local LLMs")?.click();
    await vi.waitFor(() => {
      flush();
      expect(discoverCalls).toBe(1);
      expect(container.textContent).toContain("Ollama");
      expect(container.textContent).toContain("Reachable");
      expect(container.textContent).toContain("LM Studio");
      expect(container.textContent).toContain("connection refused");
    });

    const ollamaCard = findCard(container, "Ollama");
    const select = ollamaCard.querySelector("select");
    expect(select?.value).toBe("qwen2.5:7b");
    if (select) {
      select.value = "llama3.2:latest";
      select.dispatchEvent(new Event("change", { bubbles: true }));
      flush();
    }

    findButton(ollamaCard, "Use model")?.click();
    await vi.waitFor(() => {
      flush();
      expect(selectBody).toBe(
        JSON.stringify({
          provider: "ollama",
          base_url: "http://127.0.0.1:11434",
          model: "llama3.2:latest",
        }),
      );
      expect(container.textContent).toContain("http://127.0.0.1:11434/v1");
      expect(container.textContent).toContain("llama3.2:latest");
    });
  });

  it("renders graceful 403 loopback notice without crashing or clearing API token", async () => {
    const token = "loopback-kept-token-0123456789ab";
    window.sessionStorage.setItem("itemize.apiToken", token);

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/connect/targets" || url === "/api/auth/status") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeForbidden, message: "loopback access required" },
              403,
              "Forbidden",
            ),
          );
        }
        if (url === "/api/providers") {
          return Promise.resolve(jsonResponse(sampleProviders));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      const alert = container.querySelector('[role="alert"]');
      expect(alert?.textContent).toContain("Local loopback access required for credential setup");
      expect(container.textContent).toContain("itemize target login");
      expect(container.querySelector("form")).toBeNull();
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(token);
      expect(findButton(container, "Clear token")).toBeDefined();
    });
  });

  it("surfaces 429, 409, 422 (unreachable/model_not_found), and 503 errors cleanly", async () => {
    let selectAttempt = 0;
    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/connect/monarch/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            { code: ErrCodeTooManyRequests, message: "maximum active flows reached" },
            429,
            "Too Many Requests",
          ),
        );
      }
      if (url === "/api/connect/costco/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            { flow_id: "cf-409", target: "costco", state: "waiting_for_login" },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/connect/flows/cf-409" && init?.method === "DELETE") {
        return Promise.resolve(
          jsonResponse(
            { code: ErrCodeConflict, message: "connect flow cannot be cancelled" },
            409,
            "Conflict",
          ),
        );
      }
      if (url === "/api/connect/flows/cf-409") {
        return Promise.resolve(
          jsonResponse({
            flow_id: "cf-409",
            target: "costco",
            state: "completed",
            message: "Connected",
          }),
        );
      }
      if (url === "/api/auth/chatgpt/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            { code: ErrCodeServiceUnavailable, message: "server is shutting down" },
            503,
            "Service Unavailable",
          ),
        );
      }
      if (url === "/api/auth/local/discover") {
        return Promise.resolve(jsonResponse(sampleDiscover));
      }
      if (url === "/api/auth/local/select" && init?.method === "POST") {
        selectAttempt++;
        if (selectAttempt === 1) {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeLocalServerUnreachable, message: "local server is unreachable" },
              422,
              "Unprocessable Entity",
            ),
          );
        }
        return Promise.resolve(
          jsonResponse(
            { code: ErrCodeModelNotFound, message: 'model "qwen2.5:7b" was not found' },
            422,
            "Unprocessable Entity",
          ),
        );
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Monarch Money");
    });

    // 429 too_many_requests
    const monarchCard = findCard(container, "Monarch Money");
    findButton(monarchCard, "Connect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(monarchCard.textContent).toContain(
        "Too many active flows: maximum active flows reached",
      );
    });

    // 409 conflict
    const costcoCard = findCard(container, "Costco");
    findButton(costcoCard, "Connect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(costcoCard, "Cancel")).toBeDefined();
    });
    findButton(costcoCard, "Cancel")?.click();
    await vi.waitFor(() => {
      flush();
      expect(costcoCard.textContent).toContain("Conflict: connect flow cannot be cancelled");
      expect(costcoCard.textContent).toContain("Completed");
    });

    // 503 service_unavailable
    const chatgptCard = findCard(container, "ChatGPT");
    findButton(chatgptCard, "Connect ChatGPT")?.click();
    await vi.waitFor(() => {
      flush();
      expect(chatgptCard.querySelector('[role="status"]')?.textContent).toContain(
        "Service unavailable: server is shutting down",
      );
    });

    // 422 local_server_unreachable then 422 model_not_found
    findButton(container, "Discover local LLMs")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findCard(container, "Ollama").textContent).toContain("Reachable");
    });
    const ollamaCard = findCard(container, "Ollama");
    findButton(ollamaCard, "Use model")?.click();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain(
        "Local server unreachable: local server is unreachable",
      );
    });
    findButton(ollamaCard, "Use model")?.click();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain('Model not found: model "qwen2.5:7b" was not found');
    });
  });

  it("propagates mount-time 401 unauthorized to <Errored> and clears rejected token", async () => {
    const staleToken = "stale-mount-token-0123456789abc";
    window.sessionStorage.setItem("itemize.apiToken", staleToken);

    vi.stubGlobal(
      "fetch",
      vi.fn(() =>
        Promise.resolve(
          jsonResponse(
            { code: ErrCodeUnauthorized, message: "authentication required" },
            401,
            "Unauthorized",
          ),
        ),
      ),
    );

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("Invalid API token");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
    });
  });

  it("propagates 401 unauthorized from polling to <Errored> and stops polling", async () => {
    vi.useFakeTimers();
    const token = "expired-poll-token-0123456789abc";
    window.sessionStorage.setItem("itemize.apiToken", token);
    let pollCount = 0;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/connect/monarch/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            { flow_id: "cf-401", target: "monarch", state: "waiting_for_login" },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/connect/flows/cf-401") {
        pollCount++;
        return Promise.resolve(
          jsonResponse(
            { code: ErrCodeUnauthorized, message: "authentication required" },
            401,
            "Unauthorized",
          ),
        );
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Monarch Money");
    });

    const monarchCard = findCard(container, "Monarch Money");
    findButton(monarchCard, "Connect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(monarchCard, "Cancel")).toBeDefined();
    });

    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("Invalid API token");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
    });

    await vi.advanceTimersByTimeAsync(3000);
    expect(pollCount).toBe(1);
  });

  it("clears polling timers and aborts in-flight poll requests on unmount", async () => {
    vi.useFakeTimers();
    let connectPollSignal: AbortSignal | undefined;
    let connectPollCalls = 0;
    let authPollCalls = 0;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/connect/monarch/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            { flow_id: "cf-unmount", target: "monarch", state: "waiting_for_login" },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/connect/flows/cf-unmount") {
        connectPollCalls++;
        connectPollSignal = init?.signal ?? undefined;
        return new Promise<Response>(() => {});
      }
      if (url === "/api/auth/chatgpt/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            {
              flow_id: "af-unmount",
              provider: "chatgpt",
              status: "pending",
              auth_url: "https://auth.example.com/start",
              redirect_uri: "http://127.0.0.1:4123/callback",
              expires_at: "2026-12-26T21:00:00Z",
              browser_opened: false,
            },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/auth/flows/af-unmount") {
        authPollCalls++;
        return Promise.resolve(
          jsonResponse({ flow_id: "af-unmount", provider: "chatgpt", status: "pending" }),
        );
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Monarch Money");
    });

    findButton(findCard(container, "Monarch Money"), "Connect")?.click();
    findButton(findCard(container, "ChatGPT"), "Connect ChatGPT")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(findCard(container, "Monarch Money"), "Cancel")).toBeDefined();
      expect(findButton(findCard(container, "ChatGPT"), "Cancel")).toBeDefined();
    });

    // Advance one tick so connect poll is actively in flight.
    await vi.advanceTimersByTimeAsync(1000);
    expect(connectPollCalls).toBe(1);
    expect(authPollCalls).toBe(1);
    expect(connectPollSignal?.aborted).toBe(false);

    dispose?.();
    dispose = undefined;

    expect(connectPollSignal?.aborted).toBe(true);

    // Further timer advances must not trigger any more poll requests.
    await vi.advanceTimersByTimeAsync(5000);
    expect(connectPollCalls).toBe(1);
    expect(authPollCalls).toBe(1);
  });

  it("recovers from poll 500 via Retry status/Dismiss and clears flow on poll/cancel 404", async () => {
    vi.useFakeTimers();
    let monarchPollCalls = 0;
    let targetRefreshCalls = 0;
    let costcoPollCalls = 0;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/connect/targets") {
        targetRefreshCalls++;
        return Promise.resolve(jsonResponse(sampleTargets));
      }
      if (url === "/api/connect/monarch/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            { flow_id: "cf-err", target: "monarch", state: "waiting_for_login" },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/connect/flows/cf-err") {
        monarchPollCalls++;
        if (monarchPollCalls === 1 || monarchPollCalls === 3) {
          return Promise.resolve(
            jsonResponse({ code: "internal_error", message: "poll backend error" }, 500, "Error"),
          );
        }
        return Promise.resolve(
          jsonResponse({ flow_id: "cf-err", target: "monarch", state: "waiting_for_login" }),
        );
      }
      if (url === "/api/connect/costco/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            { flow_id: "cf-404", target: "costco", state: "waiting_for_login" },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/connect/flows/cf-404" && init?.method === "DELETE") {
        return Promise.resolve(
          jsonResponse({ code: "not_found", message: "connect flow not found" }, 404, "Not Found"),
        );
      }
      if (url === "/api/connect/flows/cf-404") {
        costcoPollCalls++;
        return Promise.resolve(
          jsonResponse({ code: "not_found", message: "connect flow not found" }, 404, "Not Found"),
        );
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Monarch Money");
    });

    // Transient poll 500 stops polling, re-enables Connect, and offers Retry status + Dismiss.
    const monarchCard = findCard(container, "Monarch Money");
    findButton(monarchCard, "Connect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(monarchCard, "Cancel")).toBeDefined();
    });
    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      flush();
      expect(monarchCard.textContent).toContain("poll backend error");
      expect(findButton(monarchCard, "Connect")?.disabled).toBe(false);
      expect(findButton(monarchCard, "Retry status")).toBeDefined();
      expect(findButton(monarchCard, "Dismiss")).toBeDefined();
    });

    // Retry status resumes polling immediately and clears Dismiss; a later 500 lets Dismiss clear the flow.
    findButton(monarchCard, "Retry status")?.click();
    await vi.waitFor(() => {
      flush();
      expect(monarchPollCalls).toBe(2);
      expect(findButton(monarchCard, "Connect")?.disabled).toBe(true);
      expect(findButton(monarchCard, "Dismiss")).toBeUndefined();
    });
    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      flush();
      expect(monarchPollCalls).toBe(3);
      expect(findButton(monarchCard, "Dismiss")).toBeDefined();
    });
    findButton(monarchCard, "Dismiss")?.click();
    flush();
    expect(findButton(monarchCard, "Cancel")).toBeUndefined();
    expect(findButton(monarchCard, "Connect")?.disabled).toBe(false);

    // Cancel 404 clears flow and triggers refreshTargets().
    const costcoCard = findCard(container, "Costco");
    findButton(costcoCard, "Connect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(costcoCard, "Cancel")).toBeDefined();
    });
    const refreshesBefore404 = targetRefreshCalls;
    findButton(costcoCard, "Cancel")?.click();
    await vi.waitFor(() => {
      flush();
      expect(costcoCard.textContent).toContain("Connect flow is no longer active");
      expect(findButton(costcoCard, "Cancel")).toBeUndefined();
      expect(targetRefreshCalls).toBe(refreshesBefore404 + 1);
    });

    // Poll 404 also clears flow and refreshes status (re-query card after refreshTargets).
    const freshCostcoCard = findCard(container, "Costco");
    findButton(freshCostcoCard, "Connect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(findCard(container, "Costco"), "Cancel")).toBeDefined();
    });
    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      flush();
      expect(costcoPollCalls).toBe(1);
      const updated = findCard(container, "Costco");
      expect(findButton(updated, "Cancel")).toBeUndefined();
      expect(findButton(updated, "Connect")?.disabled).toBe(false);
      expect(targetRefreshCalls).toBe(refreshesBefore404 + 2);
    });
  });

  it("filters display-only and unconfirmed legacy account labels and locks account switching during active flows", async () => {
    let costcoStartBody: string | undefined;
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (url === "/api/connect/targets") {
        return Promise.resolve(
          jsonResponse({
            targets: [
              {
                name: "costco",
                display_name: "Costco",
                supports_accounts: true,
                supports_paste: false,
                status: { connected: true, accounts: ["~/.costco", "default"] },
              },
              {
                name: "amazon",
                display_name: "Amazon",
                supports_accounts: true,
                supports_paste: false,
                status: { connected: true, accounts: ["default"] },
              },
            ],
          } satisfies ConnectTargetsResponse),
        );
      }
      if (url === "/api/providers") {
        return Promise.resolve(
          jsonResponse({
            providers: [
              {
                provider: "amazon",
                account: "",
                target: "amazon",
                display_name: "Amazon",
                supports_accounts: true,
                enabled: true,
                configured: true,
                status: "configured",
                lookback_days: 30,
                max_orders: 20,
              },
            ],
            count: 1,
          } satisfies ProvidersResponse),
        );
      }
      if (url === "/api/auth/status") {
        return Promise.resolve(jsonResponse(sampleAuthStatus));
      }
      if (url === "/api/connect/costco/start" && init?.method === "POST") {
        costcoStartBody = typeof init.body === "string" ? init.body : undefined;
        return Promise.resolve(
          jsonResponse(
            {
              flow_id: "cf-acct",
              target: "costco",
              account: "default",
              state: "waiting_for_login",
            },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/connect/amazon/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            { flow_id: "cf-amz", target: "amazon", state: "waiting_for_login" },
            202,
            "Accepted",
          ),
        );
      }
      throw new Error(`unexpected fetch URL: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Costco");
      expect(container.textContent).toContain("Amazon");
    });

    // Costco emits "~/.costco" and "default": "~/.costco" stays out of <select>, named "default" stays selectable.
    const costcoCard = findCard(container, "Costco");
    expect(costcoCard.textContent).toContain("~/.costco, default");
    const costcoSelect = costcoCard.querySelector("select");
    const costcoOptions = Array.from(costcoSelect?.querySelectorAll("option") ?? []).map(
      (o) => o.value,
    );
    expect(costcoOptions).not.toContain("~/.costco");
    expect(costcoOptions).toContain("default");

    // Amazon legacy-only emits "default" with provider account "": omit "default" so "" routes to legacy.
    const amazonCard = findCard(container, "Amazon");
    const amazonOptions = Array.from(amazonCard.querySelectorAll("select option")).map(
      (o) => (o as HTMLOptionElement).value,
    );
    expect(amazonOptions).not.toContain("default");

    // Active Costco flow locks account selector and displays f().account inside the flow box.
    if (costcoSelect) {
      costcoSelect.value = "default";
      costcoSelect.dispatchEvent(new Event("change", { bubbles: true }));
      flush();
    }
    findButton(costcoCard, "Connect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(costcoStartBody).toBe(JSON.stringify({ account: "default" }));
      expect(costcoCard.querySelector("select")?.disabled).toBe(true);
      expect(costcoCard.textContent).toContain("Account: default");
    });
  });

  it("keeps rendered cards and active sibling flows visible when background refresh fails", async () => {
    vi.useFakeTimers();
    let targetCalls = 0;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/connect/targets") {
        targetCalls++;
        if (targetCalls >= 2) {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeServiceUnavailable, message: "refresh failed" },
              503,
              "Service Unavailable",
            ),
          );
        }
        return Promise.resolve(jsonResponse(sampleTargets));
      }
      if (url === "/api/connect/monarch/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            { flow_id: "cf-done", target: "monarch", state: "completed", message: "Done" },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/connect/costco/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            { flow_id: "cf-sibling", target: "costco", state: "waiting_for_login" },
            202,
            "Accepted",
          ),
        );
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Monarch Money");
      expect(container.textContent).toContain("Costco");
    });

    // Start sibling Costco flow, then trigger Monarch completion whose refresh fails with 503.
    findButton(findCard(container, "Costco"), "Connect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(findCard(container, "Costco"), "Cancel")).toBeDefined();
    });

    findButton(findCard(container, "Monarch Money"), "Connect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain(
        "Could not refresh connect targets: Service unavailable: refresh failed",
      );
      expect(findCard(container, "Monarch Money").textContent).toContain("Completed");
      expect(findButton(findCard(container, "Costco"), "Cancel")).toBeDefined();
    });
  });

  it("blocks Disconnect while start request is in flight and handles mount 503/500, failed/expired flows, and mid-session 401/403", async () => {
    // 1. Mount-time 503 banners across all three endpoints.
    vi.stubGlobal(
      "fetch",
      vi.fn(() =>
        Promise.resolve(
          jsonResponse(
            { code: ErrCodeServiceUnavailable, message: "service offline" },
            503,
            "Service Unavailable",
          ),
        ),
      ),
    );
    const unmount = () => {
      dispose?.();
      dispose = undefined;
      document.body.replaceChildren();
    };
    let container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Guided connections unavailable: service offline");
      expect(container.textContent).toContain("Provider list unavailable: service offline");
      expect(container.textContent).toContain("AI auth status unavailable: service offline");
    });
    unmount();

    // 2. Mount-time 500 error banners across all three endpoints.
    vi.stubGlobal(
      "fetch",
      vi.fn(() =>
        Promise.resolve(
          jsonResponse({ code: "internal_error", message: "boom" }, 500, "Internal Server Error"),
        ),
      ),
    );
    container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Could not load connect targets: boom");
      expect(container.textContent).toContain("Could not load providers: boom");
      expect(container.textContent).toContain("Could not load AI auth status: boom");
    });
    unmount();

    // 3. In-flight start disables Disconnect, terminal failed/expired flows render cleanly,
    // and mid-session 403 preserves token while 401 propagates to <TokenPrompt>.
    const token = "mid-session-token-0123456789abc";
    window.sessionStorage.setItem("itemize.apiToken", token);
    let resolveStart!: (res: Response) => void;
    const pendingStart = new Promise<Response>((resolve) => {
      resolveStart = resolve;
    });
    vi.stubGlobal(
      "fetch",
      mockDefaultFetch((url, init) => {
        if (url === "/api/connect/walmart/start" && init?.method === "POST") {
          return pendingStart;
        }
        if (url === "/api/connect/costco/start" && init?.method === "POST") {
          return Promise.resolve(
            jsonResponse(
              { flow_id: "cf-exp", target: "costco", state: "expired", error: "login timed out" },
              202,
              "Accepted",
            ),
          );
        }
        if (url === "/api/auth/chatgpt/start" && init?.method === "POST") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeForbidden, message: "loopback required" },
              403,
              "Forbidden",
            ),
          );
        }
        if (url === "/api/connect/monarch/start" && init?.method === "POST") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeUnauthorized, message: "authentication required" },
              401,
              "Unauthorized",
            ),
          );
        }
        return undefined;
      }),
    );

    container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Walmart");
    });

    const walmartCard = findCard(container, "Walmart");
    findButton(walmartCard, "Disconnect")?.click();
    flush();
    expect(findButton(walmartCard, "Confirm disconnect")).toBeDefined();
    findButton(walmartCard, "Connect")?.click();
    flush();
    expect(walmartCard.querySelector(".inline-confirm")).toBeNull();
    expect(findButton(walmartCard, "Disconnect")?.disabled).toBe(true);
    resolveStart(
      jsonResponse(
        { flow_id: "cf-fail", target: "walmart", state: "failed", error: "invalid login" },
        202,
        "Accepted",
      ),
    );
    await vi.waitFor(() => {
      flush();
      expect(walmartCard.textContent).toContain("Failed");
      expect(walmartCard.textContent).toContain("invalid login");
      expect(findButton(walmartCard, "Cancel")).toBeUndefined();
      expect(findButton(walmartCard, "Connect")?.disabled).toBe(false);
    });

    const costcoCard = findCard(container, "Costco");
    findButton(costcoCard, "Connect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(costcoCard.textContent).toContain("Expired");
      expect(costcoCard.textContent).toContain("login timed out");
      expect(findButton(costcoCard, "Cancel")).toBeUndefined();
      expect(findButton(costcoCard, "Connect")?.disabled).toBe(false);
    });

    findButton(findCard(container, "ChatGPT"), "Connect ChatGPT")?.click();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain(
        "Local loopback access required for credential setup",
      );
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(token);
    });

    findButton(findCard(container, "Monarch Money"), "Connect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
    });
  });
});
