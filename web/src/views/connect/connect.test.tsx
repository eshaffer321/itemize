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
  ErrCodeValidation,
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

    // Paste disclosure starts collapsed and opens through its summary control.
    const disclosure = costcoCard.querySelector<HTMLDetailsElement>(
      "details.connect-paste-disclosure",
    );
    expect(disclosure).not.toBeNull();
    expect(disclosure?.open).toBe(false);
    const summary = disclosure?.querySelector("summary");
    expect(summary).not.toBeNull();
    summary?.click();
    flush();
    expect(disclosure?.open).toBe(true);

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
    findButton(openRouterCard, "Reconnect OpenRouter")?.click();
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

    // Retry status resumes polling immediately and clears alert + Dismiss; a later 500 lets Dismiss clear the flow.
    findButton(monarchCard, "Retry status")?.click();
    await vi.waitFor(() => {
      flush();
      expect(monarchPollCalls).toBe(2);
      expect(monarchCard.querySelector('[role="alert"]')).toBeNull();
      expect(monarchCard.textContent).not.toContain("poll backend error");
      expect(findButton(monarchCard, "Connect")?.disabled).toBe(true);
      expect(findButton(monarchCard, "Dismiss")).toBeUndefined();
    });
    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      flush();
      expect(monarchPollCalls).toBe(3);
      expect(monarchCard.querySelector('[role="alert"]')?.textContent).toContain(
        "poll backend error",
      );
      expect(findButton(monarchCard, "Dismiss")).toBeDefined();
    });
    findButton(monarchCard, "Dismiss")?.click();
    flush();
    expect(monarchCard.querySelector('[role="alert"]')).toBeNull();
    expect(monarchCard.textContent).not.toContain("poll backend error");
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
    findButton(costcoCard, "Reconnect")?.click();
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
    findButton(walmartCard, "Reconnect")?.click();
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
      expect(findButton(walmartCard, "Reconnect")?.disabled).toBe(false);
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

  it("blocks Connect, Submit paste, and Disconnect when Other account is blank or whitespace", async () => {
    const fetchMock = mockDefaultFetch((url) => {
      if (url === "/api/connect/targets") {
        return Promise.resolve(
          jsonResponse({
            targets: sampleTargets.targets.map((t) =>
              t.name === "costco" ? { ...t, status: { connected: true, source: "keyring" } } : t,
            ),
          }),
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

    const initialCallCount = fetchMock.mock.calls.length;
    const costcoCard = findCard(container, "Costco");
    const select = costcoCard.querySelector("select");
    expect(select).not.toBeNull();
    if (!select) return;
    select.value = "__custom__";
    select.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    const customInput = costcoCard.querySelector<HTMLInputElement>('input[type="text"]');
    const textarea = costcoCard.querySelector("textarea");
    expect(customInput).not.toBeNull();
    expect(textarea).not.toBeNull();
    if (!customInput || !textarea) return;
    textarea.value = "cookie=keep-me";
    textarea.dispatchEvent(new Event("input", { bubbles: true }));
    flush();

    for (const rawValue of ["", "   "]) {
      customInput.value = rawValue;
      customInput.dispatchEvent(new Event("input", { bubbles: true }));
      flush();

      findButton(costcoCard, "Reconnect")?.click();
      flush();
      expect(costcoCard.querySelector('[role="alert"]')?.textContent).toContain(
        "Enter an account name or choose Default account.",
      );

      findButton(costcoCard, "Submit paste")?.click();
      flush();
      expect(costcoCard.querySelector('[role="alert"]')?.textContent).toContain(
        "Enter an account name or choose Default account.",
      );
      expect(textarea.value).toBe("cookie=keep-me");

      findButton(costcoCard, "Disconnect")?.click();
      flush();
      expect(costcoCard.querySelector(".inline-confirm")).toBeNull();
      expect(costcoCard.querySelector('[role="alert"]')?.textContent).toContain(
        "Enter an account name or choose Default account.",
      );
    }

    expect(fetchMock.mock.calls).toHaveLength(initialCallCount);
  });

  it("resets selected account to Default after disconnecting one of multiple accounts", async () => {
    let partnerRemoved = false;
    let followupConnectBody: string | undefined;
    let followupDeleteUrl: string | undefined;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/connect/targets") {
        if (partnerRemoved) {
          return Promise.resolve(
            jsonResponse({
              targets: sampleTargets.targets.map((t) =>
                t.name === "walmart"
                  ? { ...t, status: { connected: true, accounts: ["primary"], source: "keyring" } }
                  : t,
              ),
            }),
          );
        }
        return Promise.resolve(jsonResponse(sampleTargets));
      }
      if (url === "/api/providers" && partnerRemoved) {
        return Promise.resolve(jsonResponse(sampleProviders));
      }
      if (url === "/api/connect/walmart" && init?.method === "DELETE") {
        followupDeleteUrl = url;
        return Promise.resolve(
          jsonResponse({ target: "walmart", message: "Disconnected walmart" }),
        );
      }
      if (url === "/api/connect/walmart?account=partner" && init?.method === "DELETE") {
        partnerRemoved = true;
        return Promise.resolve(
          jsonResponse({
            target: "walmart",
            account: "partner",
            message: "Disconnected walmart (partner)",
          }),
        );
      }
      if (url === "/api/connect/walmart/start" && init?.method === "POST") {
        followupConnectBody = typeof init.body === "string" ? init.body : undefined;
        return Promise.resolve(
          jsonResponse(
            { flow_id: "cf-after-del", target: "walmart", state: "completed" },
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
      expect(container.textContent).toContain("Walmart");
    });

    const walmartCard = findCard(container, "Walmart");
    const select = walmartCard.querySelector("select");
    expect(select).not.toBeNull();
    if (!select) return;
    select.value = "partner";
    select.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    findButton(walmartCard, "Disconnect")?.click();
    flush();
    findButton(walmartCard, "Confirm disconnect")?.click();

    await vi.waitFor(() => {
      flush();
      expect(partnerRemoved).toBe(true);
      const refreshedWalmart = findCard(container, "Walmart");
      const refreshedSelect = refreshedWalmart.querySelector("select");
      expect(refreshedSelect?.value).toBe("");
      const options = Array.from(refreshedSelect?.querySelectorAll("option") ?? []).map(
        (o) => o.value,
      );
      expect(options).not.toContain("partner");
    });

    const refreshedWalmart = findCard(container, "Walmart");
    findButton(refreshedWalmart, "Reconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(followupConnectBody).toBe(JSON.stringify({}));
      expect(findCard(container, "Walmart").textContent).toContain("Completed");
      expect(findButton(findCard(container, "Walmart"), "Disconnect")?.disabled).toBe(false);
    });

    const postConnectWalmart = findCard(container, "Walmart");
    findButton(postConnectWalmart, "Disconnect")?.click();
    flush();
    expect(postConnectWalmart.textContent).toContain("Disconnect Walmart?");
    findButton(postConnectWalmart, "Confirm disconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(followupDeleteUrl).toBe("/api/connect/walmart");
    });
  });

  it("locks card controls during in-flight disconnect and tracks concurrent disconnects independently", async () => {
    let resolveWalmartDelete!: (res: Response) => void;
    let resolveCostcoDelete!: (res: Response) => void;
    let resolveAuthDelete!: (res: Response) => void;
    let walmartDone = false;
    let costcoDone = false;
    let authDone = false;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/connect/targets") {
        return Promise.resolve(
          jsonResponse({
            targets: sampleTargets.targets.map((t) => {
              if (t.name === "walmart") {
                return {
                  ...t,
                  status: walmartDone ? { connected: false } : t.status,
                };
              }
              if (t.name === "costco") {
                return {
                  ...t,
                  status: costcoDone
                    ? { connected: false }
                    : { connected: true, source: "keyring" },
                };
              }
              return t;
            }),
          }),
        );
      }
      if (url === "/api/auth/status") {
        return Promise.resolve(
          jsonResponse({
            ...sampleAuthStatus,
            credentials: authDone ? [] : sampleAuthStatus.credentials,
          }),
        );
      }
      if (url === "/api/connect/walmart" && init?.method === "DELETE") {
        return new Promise<Response>((resolve) => {
          resolveWalmartDelete = resolve;
        });
      }
      if (url === "/api/connect/costco" && init?.method === "DELETE") {
        return new Promise<Response>((resolve) => {
          resolveCostcoDelete = resolve;
        });
      }
      if (url === "/api/auth/openrouter" && init?.method === "DELETE") {
        return new Promise<Response>((resolve) => {
          resolveAuthDelete = resolve;
        });
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Walmart");
      expect(container.textContent).toContain("Costco");
    });

    const walmartCard = findCard(container, "Walmart");
    const costcoCard = findCard(container, "Costco");

    // Start disconnect on Walmart.
    findButton(walmartCard, "Disconnect")?.click();
    flush();
    findButton(walmartCard, "Confirm disconnect")?.click();
    flush();
    expect(findButton(walmartCard, "Reconnect")?.disabled).toBe(true);
    expect(walmartCard.querySelector("select")?.disabled).toBe(true);
    expect(findButton(walmartCard, "Confirm disconnect")?.disabled).toBe(true);
    expect(findButton(walmartCard, "Keep connected")?.disabled).toBe(true);

    // Start a second disconnect on Costco; both cards must stay independently locked.
    findButton(costcoCard, "Disconnect")?.click();
    flush();
    findButton(costcoCard, "Confirm disconnect")?.click();
    flush();
    expect(findButton(costcoCard, "Reconnect")?.disabled).toBe(true);
    expect(findButton(costcoCard, "Submit paste")?.disabled).toBe(true);
    expect(costcoCard.querySelector("select")?.disabled).toBe(true);
    expect(findButton(costcoCard, "Confirm disconnect")?.disabled).toBe(true);
    // Walmart's Disconnect button re-renders when confirm moves to Costco, and stays disabled.
    expect(findButton(walmartCard, "Disconnect")?.disabled).toBe(true);
    expect(findButton(walmartCard, "Reconnect")?.disabled).toBe(true);
    expect(walmartCard.querySelector("select")?.disabled).toBe(true);

    // Resolving Costco unlocks Costco without unlocking Walmart.
    costcoDone = true;
    resolveCostcoDelete(jsonResponse({ target: "costco", message: "Disconnected costco" }));
    await vi.waitFor(() => {
      flush();
      const updatedCostco = findCard(container, "Costco");
      const updatedWalmart = findCard(container, "Walmart");
      expect(findButton(updatedCostco, "Connect")?.disabled).toBe(false);
      expect(findButton(updatedCostco, "Submit paste")?.disabled).toBe(false);
      expect(findButton(updatedWalmart, "Reconnect")?.disabled).toBe(true);
      expect(findButton(updatedWalmart, "Disconnect")?.disabled).toBe(true);
    });

    // Open saved credential disconnect confirm while Walmart is still in flight;
    // resolving Walmart must not close the credential confirm.
    const credRow = container.querySelector(".connect-cred-row");
    expect(credRow).not.toBeNull();
    if (!credRow) return;
    findButton(credRow, "Disconnect")?.click();
    flush();
    expect(findButton(credRow, "Confirm disconnect")).toBeDefined();

    walmartDone = true;
    resolveWalmartDelete(jsonResponse({ target: "walmart", message: "Disconnected walmart" }));
    await vi.waitFor(() => {
      flush();
      const updatedWalmart = findCard(container, "Walmart");
      expect(findButton(updatedWalmart, "Connect")?.disabled).toBe(false);
      expect(updatedWalmart.querySelector(".connect-card-head .badge-muted")?.textContent).toBe(
        "Not connected",
      );
      expect(findButton(credRow, "Confirm disconnect")).toBeDefined();
    });

    // While DELETE /api/auth/openrouter is in flight, OAuth Reconnect OpenRouter stays disabled.
    const openRouterCard = findCard(container, "OpenRouter");
    findButton(credRow, "Confirm disconnect")?.click();
    flush();
    expect(findButton(openRouterCard, "Reconnect OpenRouter")?.disabled).toBe(true);
    expect(findButton(credRow, "Confirm disconnect")?.disabled).toBe(true);

    authDone = true;
    resolveAuthDelete(jsonResponse({ provider: "openrouter", message: "Removed" }));
    await vi.waitFor(() => {
      flush();
      expect(findButton(openRouterCard, "Connect OpenRouter")?.disabled).toBe(false);
      expect(container.querySelector(".connect-cred-row")).toBeNull();
    });
  });

  it("preserves transient local-select fallback cleanup warnings after follow-up auth status refresh", async () => {
    const cleanupWarning = "Saved to keyring, but could not remove stale fallback file";
    const persistentWarning = "Using local endpoint without TLS";
    let selectCount = 0;
    let statusAfterSelect = false;
    let resolveFollowupStatus!: (res: Response) => void;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/auth/status" && statusAfterSelect) {
        return new Promise<Response>((resolve) => {
          resolveFollowupStatus = resolve;
        });
      }
      if (url === "/api/auth/local/discover") {
        return Promise.resolve(jsonResponse(sampleDiscover));
      }
      if (url === "/api/auth/local/select" && init?.method === "POST") {
        selectCount++;
        statusAfterSelect = true;
        return Promise.resolve(
          jsonResponse({
            credential: {
              provider: "ollama",
              kind: "local",
              has_secret: false,
              model: "qwen2.5:7b",
              base_url: "http://127.0.0.1:11434",
            },
            effective_backend: {
              provider: "ollama",
              model: "qwen2.5:7b",
              endpoint: "http://127.0.0.1:11434/v1",
              configured: true,
              precedence_source: "auth_store",
              warnings: selectCount === 1 ? [persistentWarning, cleanupWarning] : [],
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
    findButton(container, "Discover local LLMs")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findCard(container, "Ollama").textContent).toContain("Reachable");
    });

    const ollamaCard = findCard(container, "Ollama");
    findButton(ollamaCard, "Use model")?.click();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain(cleanupWarning);
      expect(container.textContent).toContain(persistentWarning);
    });

    // Follow-up GET /api/auth/status rebuilds effective_backend without cleanupWarning.
    resolveFollowupStatus(
      jsonResponse({
        ...sampleAuthStatus,
        effective_backend: {
          provider: "ollama",
          model: "qwen2.5:7b",
          endpoint: "http://127.0.0.1:11434/v1",
          configured: true,
          precedence_source: "auth_store",
          warnings: [persistentWarning],
        },
      }),
    );
    await vi.waitFor(() => {
      flush();
      const items = Array.from(container.querySelectorAll(".connect-warnings li")).map(
        (li) => li.textContent,
      );
      expect(items).toEqual([persistentWarning, cleanupWarning]);
    });

    // A later successful local selection with no warnings clears the transient warning.
    findButton(ollamaCard, "Use model")?.click();
    await vi.waitFor(() => {
      flush();
      expect(selectCount).toBe(2);
    });
    resolveFollowupStatus(
      jsonResponse({
        ...sampleAuthStatus,
        effective_backend: {
          provider: "ollama",
          model: "qwen2.5:7b",
          endpoint: "http://127.0.0.1:11434/v1",
          configured: true,
          precedence_source: "auth_store",
          warnings: [],
        },
      }),
    );
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector(".connect-warnings")).toBeNull();
      expect(container.textContent).not.toContain(cleanupWarning);
    });
  });

  it("handles AI auth poll, cancel, and disconnect error paths", async () => {
    vi.useFakeTimers();
    const token = "auth-err-token-0123456789abcdef";
    window.sessionStorage.setItem("itemize.apiToken", token);

    let authStatusCalls = 0;
    let gptPollCalls = 0;
    let gptCancelCalls = 0;
    let routerPollCalls = 0;
    let routerCancelCalls = 0;
    let disconnectCalls = 0;
    let currentFlowScenario: "gpt" | "router" = "gpt";

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/auth/status") {
        authStatusCalls++;
        return Promise.resolve(jsonResponse(sampleAuthStatus));
      }
      if (url === "/api/auth/chatgpt/start" && init?.method === "POST") {
        currentFlowScenario = "gpt";
        return Promise.resolve(
          jsonResponse(
            {
              flow_id: "af-gpt-err",
              provider: "chatgpt",
              status: "pending",
              auth_url: "https://auth.example.com/gpt",
              redirect_uri: "http://127.0.0.1:4123/callback",
              browser_opened: false,
            },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/auth/flows/af-gpt-err" && init?.method === "DELETE") {
        gptCancelCalls++;
        if (gptCancelCalls === 1) {
          return Promise.resolve(
            jsonResponse({ code: "internal_error", message: "cancel boom" }, 500, "Error"),
          );
        }
        if (gptCancelCalls === 2) {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeForbidden, message: "loopback required" },
              403,
              "Forbidden",
            ),
          );
        }
        if (gptCancelCalls === 3) {
          return Promise.resolve(
            jsonResponse({ code: "not_found", message: "flow gone" }, 404, "Not Found"),
          );
        }
        return Promise.resolve(
          jsonResponse({ code: ErrCodeConflict, message: "already finished" }, 409, "Conflict"),
        );
      }
      if (url === "/api/auth/flows/af-gpt-err") {
        gptPollCalls++;
        if (gptPollCalls === 1 || gptPollCalls === 3) {
          return Promise.resolve(
            jsonResponse({ code: "internal_error", message: "auth poll boom" }, 500, "Error"),
          );
        }
        if (gptPollCalls === 2) {
          return Promise.resolve(
            jsonResponse({ flow_id: "af-gpt-err", provider: "chatgpt", status: "pending" }),
          );
        }
        if (gptPollCalls === 4) {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeForbidden, message: "loopback required" },
              403,
              "Forbidden",
            ),
          );
        }
        if (gptPollCalls === 5) {
          return Promise.resolve(
            jsonResponse({ code: "not_found", message: "flow missing" }, 404, "Not Found"),
          );
        }
        // Poll synced after 409 conflict.
        return Promise.resolve(
          jsonResponse({ flow_id: "af-gpt-err", provider: "chatgpt", status: "completed" }),
        );
      }
      if (url === "/api/auth/openrouter/start" && init?.method === "POST") {
        currentFlowScenario = "router";
        return Promise.resolve(
          jsonResponse(
            {
              flow_id: "af-rtr-err",
              provider: "openrouter",
              status: "pending",
              auth_url: "https://auth.example.com/or",
              redirect_uri: "http://127.0.0.1:4123/callback",
              browser_opened: false,
            },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/auth/flows/af-rtr-err" && init?.method === "DELETE") {
        routerCancelCalls++;
        if (routerCancelCalls === 1) {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeUnauthorized, message: "authentication required" },
              401,
              "Unauthorized",
            ),
          );
        }
        return Promise.resolve(jsonResponse({ flow_id: "af-rtr-err", status: "cancelled" }));
      }
      if (url === "/api/auth/flows/af-rtr-err") {
        routerPollCalls++;
        if (routerPollCalls === 1 && currentFlowScenario === "router") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeUnauthorized, message: "authentication required" },
              401,
              "Unauthorized",
            ),
          );
        }
        return Promise.resolve(
          jsonResponse({ flow_id: "af-rtr-err", provider: "openrouter", status: "pending" }),
        );
      }
      if (url === "/api/auth/openrouter" && init?.method === "DELETE") {
        disconnectCalls++;
        if (disconnectCalls === 1) {
          return Promise.resolve(
            jsonResponse({ code: "internal_error", message: "delete failed" }, 500, "Error"),
          );
        }
        if (disconnectCalls === 2) {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeForbidden, message: "loopback required" },
              403,
              "Forbidden",
            ),
          );
        }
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
      expect(container.textContent).toContain("ChatGPT");
    });

    const gptCard = findCard(container, "ChatGPT");

    // 1. pollAuthOnce 500 -> Retry status clears alert -> next 500 -> Dismiss clears flow and alert.
    findButton(gptCard, "Connect ChatGPT")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(gptCard, "Cancel")).toBeDefined();
    });
    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      flush();
      expect(gptCard.querySelector('[role="alert"]')?.textContent).toContain("auth poll boom");
      expect(findButton(gptCard, "Connect ChatGPT")?.disabled).toBe(false);
      expect(findButton(gptCard, "Retry status")).toBeDefined();
      expect(findButton(gptCard, "Dismiss")).toBeDefined();
    });
    findButton(gptCard, "Retry status")?.click();
    await vi.waitFor(() => {
      flush();
      expect(gptPollCalls).toBe(2);
      expect(gptCard.querySelector('[role="alert"]')).toBeNull();
      expect(gptCard.textContent).not.toContain("auth poll boom");
      expect(findButton(gptCard, "Connect ChatGPT")?.disabled).toBe(true);
      expect(findButton(gptCard, "Dismiss")).toBeUndefined();
    });
    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      flush();
      expect(gptPollCalls).toBe(3);
      expect(findButton(gptCard, "Dismiss")).toBeDefined();
    });
    findButton(gptCard, "Dismiss")?.click();
    flush();
    expect(gptCard.querySelector('[role="alert"]')).toBeNull();
    expect(findButton(gptCard, "Cancel")).toBeUndefined();

    // 2. pollAuthOnce 403 preserves token and shows loopback banner; Dismiss clears.
    findButton(gptCard, "Connect ChatGPT")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(gptCard, "Cancel")).toBeDefined();
    });
    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      flush();
      expect(gptPollCalls).toBe(4);
      expect(container.textContent).toContain(
        "Local loopback access required for credential setup",
      );
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(token);
      expect(findButton(gptCard, "Retry status")).toBeDefined();
    });
    findButton(gptCard, "Dismiss")?.click();
    flush();

    // 3. pollAuthOnce 404 clears flow and refreshes auth status.
    const refreshesBeforePoll404 = authStatusCalls;
    findButton(gptCard, "Connect ChatGPT")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(gptCard, "Cancel")).toBeDefined();
    });
    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      flush();
      expect(gptPollCalls).toBe(5);
      expect(gptCard.textContent).toContain("Auth flow is no longer active");
      expect(findButton(gptCard, "Cancel")).toBeUndefined();
      expect(authStatusCalls).toBe(refreshesBeforePoll404 + 1);
    });

    // 4. cancelAuthFlow 500, 403, 404, and 409.
    findButton(gptCard, "Connect ChatGPT")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(gptCard, "Cancel")).toBeDefined();
    });
    findButton(gptCard, "Cancel")?.click();
    await vi.waitFor(() => {
      flush();
      expect(gptCancelCalls).toBe(1);
      expect(gptCard.querySelector('[role="alert"]')?.textContent).toContain("cancel boom");
      expect(findButton(gptCard, "Retry status")).toBeDefined();
      expect(findButton(gptCard, "Dismiss")).toBeDefined();
      expect(findButton(gptCard, "Connect ChatGPT")?.disabled).toBe(false);
    });
    const pollsAfterCancel500 = gptPollCalls;
    await vi.advanceTimersByTimeAsync(2000);
    expect(gptPollCalls).toBe(pollsAfterCancel500);

    findButton(gptCard, "Cancel")?.click();
    await vi.waitFor(() => {
      flush();
      expect(gptCancelCalls).toBe(2);
      expect(container.textContent).toContain(
        "Local loopback access required for credential setup",
      );
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(token);
      expect(findButton(gptCard, "Retry status")).toBeDefined();
      expect(findButton(gptCard, "Cancel")?.disabled).toBe(false);
    });

    const refreshesBeforeCancel404 = authStatusCalls;
    findButton(gptCard, "Cancel")?.click();
    await vi.waitFor(() => {
      flush();
      expect(gptCancelCalls).toBe(3);
      expect(gptCard.textContent).toContain("Auth flow is no longer active");
      expect(authStatusCalls).toBe(refreshesBeforeCancel404 + 1);
    });

    const refreshesBeforeCancel409 = authStatusCalls;
    findButton(gptCard, "Connect ChatGPT")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(gptCard, "Cancel")).toBeDefined();
    });
    findButton(gptCard, "Cancel")?.click();
    await vi.waitFor(() => {
      flush();
      expect(gptCancelCalls).toBe(4);
      expect(gptCard.textContent).toContain("Conflict: already finished");
      expect(gptCard.textContent).toContain("Completed");
      expect(authStatusCalls).toBe(refreshesBeforeCancel409 + 1);
    });

    // 5. handleDisconnectAuth 500 and 403.
    const credRow = container.querySelector(".connect-cred-row");
    expect(credRow).not.toBeNull();
    if (!credRow) return;
    findButton(credRow, "Disconnect")?.click();
    flush();
    findButton(credRow, "Confirm disconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(disconnectCalls).toBe(1);
      expect(container.textContent).toContain("delete failed");
      expect(container.querySelector(".connect-cred-row")).not.toBeNull();
    });
    findButton(credRow, "Confirm disconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(disconnectCalls).toBe(2);
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(token);
      expect(findButton(findCard(container, "OpenRouter"), "Reconnect OpenRouter")?.disabled).toBe(
        false,
      );
    });

    // 6. pollAuthOnce 401 -> propagates to TokenPrompt and clears token.
    const routerCard = findCard(container, "OpenRouter");
    findButton(routerCard, "Reconnect OpenRouter")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(routerCard, "Cancel")).toBeDefined();
    });
    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      flush();
      expect(routerPollCalls).toBe(1);
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
    });

    const unmount = () => {
      dispose?.();
      dispose = undefined;
      document.body.replaceChildren();
    };

    // 7. Remount with fresh token and verify cancelAuthFlow 401.
    unmount();
    window.sessionStorage.setItem("itemize.apiToken", token);
    const container2 = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container2.textContent).toContain("OpenRouter");
    });
    findButton(findCard(container2, "OpenRouter"), "Reconnect OpenRouter")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(findCard(container2, "OpenRouter"), "Cancel")).toBeDefined();
    });
    findButton(findCard(container2, "OpenRouter"), "Cancel")?.click();
    await vi.waitFor(() => {
      flush();
      expect(routerCancelCalls).toBe(1);
      expect(container2.querySelector("h2")?.textContent).toBe("API token required");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
    });

    // 8. Remount with fresh token and verify handleDisconnectAuth 401.
    unmount();
    window.sessionStorage.setItem("itemize.apiToken", token);
    const container3 = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container3.querySelector(".connect-cred-row")).not.toBeNull();
    });
    const credRow3 = container3.querySelector(".connect-cred-row");
    if (!credRow3) return;
    findButton(credRow3, "Disconnect")?.click();
    flush();
    findButton(credRow3, "Confirm disconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(disconnectCalls).toBe(3);
      expect(container3.querySelector("h2")?.textContent).toBe("API token required");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
    });
  });

  it("handles Cancel/Disconnect errors on live flows and start failures after stopped polling without freezing controls", async () => {
    vi.useFakeTimers();
    const token = "recovery-token-0123456789abcdef";
    window.sessionStorage.setItem("itemize.apiToken", token);

    let costcoCancelCalls = 0;
    let costcoPollCalls = 0;
    let costcoDisconnectCalls = 0;
    let costcoStartCalls = 0;
    let walmartPollCalls = 0;
    let authStartCalls = 0;
    let authPollCalls = 0;
    let authDisconnectCalls = 0;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/connect/targets") {
        return Promise.resolve(
          jsonResponse({
            targets: sampleTargets.targets.map((t) =>
              t.name === "costco" ? { ...t, status: { connected: true, source: "keyring" } } : t,
            ),
          }),
        );
      }
      if (url === "/api/connect/costco/start" && init?.method === "POST") {
        costcoStartCalls++;
        if (costcoStartCalls === 3) {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeTooManyRequests, message: "active flow cap reached" },
              429,
              "Too Many Requests",
            ),
          );
        }
        return Promise.resolve(
          jsonResponse(
            {
              flow_id: `cf-costco-${costcoStartCalls}`,
              target: "costco",
              state: "waiting_for_login",
            },
            202,
            "Accepted",
          ),
        );
      }
      if (url.startsWith("/api/connect/flows/cf-costco-") && init?.method === "DELETE") {
        costcoCancelCalls++;
        if (costcoCancelCalls === 1) {
          return Promise.resolve(
            jsonResponse({ code: "internal_error", message: "cancel failed" }, 500, "Error"),
          );
        }
        return Promise.resolve(
          jsonResponse({ code: ErrCodeForbidden, message: "loopback required" }, 403, "Forbidden"),
        );
      }
      if (url.startsWith("/api/connect/flows/cf-costco-")) {
        costcoPollCalls++;
        return Promise.resolve(
          jsonResponse({ code: "internal_error", message: "costco poll failed" }, 500, "Error"),
        );
      }
      if (url === "/api/connect/costco" && init?.method === "DELETE") {
        costcoDisconnectCalls++;
        return Promise.resolve(
          jsonResponse({ code: "internal_error", message: "costco delete failed" }, 500, "Error"),
        );
      }
      if (url === "/api/connect/walmart/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            { flow_id: "cf-walmart-409", target: "walmart", state: "waiting_for_login" },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/connect/walmart" && init?.method === "DELETE") {
        return Promise.resolve(
          jsonResponse({ code: ErrCodeConflict, message: "flow is committing" }, 409, "Conflict"),
        );
      }
      if (url === "/api/connect/flows/cf-walmart-409") {
        walmartPollCalls++;
        return Promise.resolve(
          jsonResponse({ flow_id: "cf-walmart-409", target: "walmart", state: "completed" }),
        );
      }
      if (url === "/api/auth/openrouter/start" && init?.method === "POST") {
        authStartCalls++;
        if (authStartCalls === 3) {
          return Promise.resolve(
            jsonResponse({ code: "internal_error", message: "auth start failed" }, 500, "Error"),
          );
        }
        return Promise.resolve(
          jsonResponse(
            {
              flow_id: `af-or-${authStartCalls}`,
              provider: "openrouter",
              status: "pending",
              auth_url: "https://auth.example.com/or",
              redirect_uri: "http://127.0.0.1:4123/callback",
              browser_opened: false,
            },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/auth/openrouter" && init?.method === "DELETE") {
        authDisconnectCalls++;
        if (authDisconnectCalls === 1) {
          return Promise.resolve(
            jsonResponse({ code: ErrCodeConflict, message: "oauth committing" }, 409, "Conflict"),
          );
        }
        return Promise.resolve(
          jsonResponse({ code: "internal_error", message: "oauth delete failed" }, 500, "Error"),
        );
      }
      if (url.startsWith("/api/auth/flows/af-or-")) {
        authPollCalls++;
        if (authPollCalls === 1) {
          return Promise.resolve(
            jsonResponse({ flow_id: "af-or-1", provider: "openrouter", status: "completed" }),
          );
        }
        return Promise.resolve(
          jsonResponse({ code: "internal_error", message: "auth poll failed" }, 500, "Error"),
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

    // (a) handleCancelConnect 500 stops polling and unlocks controls; 403 preserves token.
    const costcoCard = findCard(container, "Costco");
    findButton(costcoCard, "Reconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(costcoCard, "Cancel")).toBeDefined();
    });
    findButton(costcoCard, "Cancel")?.click();
    await vi.waitFor(() => {
      flush();
      expect(costcoCancelCalls).toBe(1);
      expect(costcoCard.querySelector('[role="alert"]')?.textContent).toContain("cancel failed");
      expect(findButton(costcoCard, "Retry status")).toBeDefined();
      expect(findButton(costcoCard, "Dismiss")).toBeDefined();
      expect(findButton(costcoCard, "Reconnect")?.disabled).toBe(false);
      expect(findButton(costcoCard, "Submit paste")?.disabled).toBe(false);
    });
    await vi.advanceTimersByTimeAsync(2000);
    expect(costcoPollCalls).toBe(0);

    findButton(costcoCard, "Cancel")?.click();
    await vi.waitFor(() => {
      flush();
      expect(costcoCancelCalls).toBe(2);
      expect(container.textContent).toContain(
        "Local loopback access required for credential setup",
      );
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(token);
      expect(findButton(costcoCard, "Retry status")).toBeDefined();
    });
    findButton(costcoCard, "Dismiss")?.click();
    flush();

    // (b1) handleDisconnectTarget 500 on live flow stops polling and unlocks controls.
    findButton(costcoCard, "Reconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(costcoStartCalls).toBe(2);
      expect(findButton(costcoCard, "Cancel")).toBeDefined();
    });
    findButton(costcoCard, "Disconnect")?.click();
    flush();
    findButton(costcoCard, "Confirm disconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(costcoDisconnectCalls).toBe(1);
      expect(costcoCard.querySelector('[role="alert"]')?.textContent).toContain(
        "costco delete failed",
      );
      expect(findButton(costcoCard, "Retry status")).toBeDefined();
      expect(findButton(costcoCard, "Dismiss")).toBeDefined();
      expect(findButton(costcoCard, "Reconnect")?.disabled).toBe(false);
    });
    await vi.advanceTimersByTimeAsync(2000);
    expect(costcoPollCalls).toBe(0);

    // (c1) Clicking Reconnect after poll-stopped non-terminal flow when start returns 429 keeps Retry status/Dismiss.
    findButton(costcoCard, "Reconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(costcoStartCalls).toBe(3);
      expect(costcoCard.querySelector('[role="alert"]')?.textContent).toContain(
        "active flow cap reached",
      );
      expect(findButton(costcoCard, "Retry status")).toBeDefined();
      expect(findButton(costcoCard, "Dismiss")).toBeDefined();
      expect(findButton(costcoCard, "Reconnect")?.disabled).toBe(false);
      expect(findButton(costcoCard, "Submit paste")?.disabled).toBe(false);
    });

    // (b2) handleDisconnectTarget 409 Conflict on live flow restarts poll immediately and completes.
    const walmartCard = findCard(container, "Walmart");
    findButton(walmartCard, "Reconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(walmartCard, "Cancel")).toBeDefined();
    });
    findButton(walmartCard, "Disconnect")?.click();
    flush();
    findButton(walmartCard, "Confirm disconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(walmartPollCalls).toBe(1);
      const updatedWalmart = findCard(container, "Walmart");
      expect(updatedWalmart.textContent).toContain("Conflict: flow is committing");
      expect(updatedWalmart.textContent).toContain("Completed");
    });

    // (b3) handleDisconnectAuth 409 Conflict on live OAuth flow restarts poll immediately and completes.
    const openRouterCard = findCard(container, "OpenRouter");
    findButton(openRouterCard, "Reconnect OpenRouter")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(openRouterCard, "Cancel")).toBeDefined();
    });
    const credRow = container.querySelector(".connect-cred-row");
    expect(credRow).not.toBeNull();
    if (!credRow) return;
    findButton(credRow, "Disconnect")?.click();
    flush();
    findButton(credRow, "Confirm disconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(authDisconnectCalls).toBe(1);
      expect(authPollCalls).toBe(1);
      expect(container.textContent).toContain("Conflict: oauth committing");
      expect(findCard(container, "OpenRouter").textContent).toContain("Completed");
    });

    // (b4) handleDisconnectAuth 500 on live OAuth flow stops polling and exposes Retry status/Dismiss.
    const orCard2 = findCard(container, "OpenRouter");
    findButton(orCard2, "Reconnect OpenRouter")?.click();
    await vi.waitFor(() => {
      flush();
      expect(authStartCalls).toBe(2);
      expect(findButton(orCard2, "Cancel")).toBeDefined();
    });
    const credRow2 = container.querySelector(".connect-cred-row");
    expect(credRow2).not.toBeNull();
    if (!credRow2) return;
    findButton(credRow2, "Disconnect")?.click();
    flush();
    findButton(credRow2, "Confirm disconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(authDisconnectCalls).toBe(2);
      expect(container.textContent).toContain("oauth delete failed");
      expect(findButton(orCard2, "Retry status")).toBeDefined();
      expect(findButton(orCard2, "Dismiss")).toBeDefined();
      expect(findButton(orCard2, "Reconnect OpenRouter")?.disabled).toBe(false);
    });
    await vi.advanceTimersByTimeAsync(2000);
    expect(authPollCalls).toBe(1);

    // (c2) Clicking Reconnect OpenRouter after poll-stopped flow when start fails keeps Retry status/Dismiss.
    findButton(orCard2, "Reconnect OpenRouter")?.click();
    await vi.waitFor(() => {
      flush();
      expect(authStartCalls).toBe(3);
      expect(orCard2.querySelector('[role="alert"]')?.textContent).toContain("auth start failed");
      expect(findButton(orCard2, "Retry status")).toBeDefined();
      expect(findButton(orCard2, "Dismiss")).toBeDefined();
      expect(findButton(orCard2, "Reconnect OpenRouter")?.disabled).toBe(false);
    });
  });

  it("preserves active AbortController when a superseded poll rejects with AbortError", async () => {
    vi.useFakeTimers();
    const connectSignals: AbortSignal[] = [];
    const authSignals: AbortSignal[] = [];

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/connect/monarch/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            { flow_id: "cf-abort", target: "monarch", state: "waiting_for_login" },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/connect/flows/cf-abort") {
        const signal = init?.signal as AbortSignal;
        connectSignals.push(signal);
        return new Promise<Response>((_, reject) => {
          signal.addEventListener("abort", () => {
            reject(new DOMException("Aborted", "AbortError"));
          });
        });
      }
      if (url === "/api/auth/chatgpt/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            {
              flow_id: "af-abort",
              provider: "chatgpt",
              status: "pending",
              auth_url: "https://auth.example.com/gpt",
              redirect_uri: "http://127.0.0.1:4123/callback",
              browser_opened: false,
            },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/auth/flows/af-abort") {
        const signal = init?.signal as AbortSignal;
        authSignals.push(signal);
        return new Promise<Response>((_, reject) => {
          signal.addEventListener("abort", () => {
            reject(new DOMException("Aborted", "AbortError"));
          });
        });
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Monarch Money");
    });

    // Start both flows and trigger Poll #1.
    const monarchCard = findCard(container, "Monarch Money");
    const chatgptCard = findCard(container, "ChatGPT");
    findButton(monarchCard, "Connect")?.click();
    findButton(chatgptCard, "Connect ChatGPT")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(monarchCard, "Cancel")).toBeDefined();
      expect(findButton(chatgptCard, "Cancel")).toBeDefined();
    });
    await vi.advanceTimersByTimeAsync(1000);
    expect(connectSignals).toHaveLength(1);
    expect(authSignals).toHaveLength(1);

    // Cancel returns 409, aborting Poll #1 and immediately starting Poll #2.
    fetchMock.mockImplementation((url: string, init?: RequestInit) => {
      if (url === "/api/connect/flows/cf-abort" && init?.method === "DELETE") {
        return Promise.resolve(
          jsonResponse({ code: ErrCodeConflict, message: "still running" }, 409, "Conflict"),
        );
      }
      if (url === "/api/connect/flows/cf-abort") {
        const signal = init?.signal as AbortSignal;
        connectSignals.push(signal);
        return new Promise<Response>((_, reject) => {
          signal.addEventListener("abort", () => {
            reject(new DOMException("Aborted", "AbortError"));
          });
        });
      }
      if (url === "/api/auth/flows/af-abort" && init?.method === "DELETE") {
        return Promise.resolve(
          jsonResponse({ code: ErrCodeConflict, message: "still running" }, 409, "Conflict"),
        );
      }
      if (url === "/api/auth/flows/af-abort") {
        const signal = init?.signal as AbortSignal;
        authSignals.push(signal);
        return new Promise<Response>((_, reject) => {
          signal.addEventListener("abort", () => {
            reject(new DOMException("Aborted", "AbortError"));
          });
        });
      }
      return Promise.reject(new Error(`unexpected fetch URL: ${url}`));
    });

    findButton(monarchCard, "Cancel")?.click();
    findButton(chatgptCard, "Cancel")?.click();
    await vi.waitFor(() => {
      flush();
      expect(connectSignals).toHaveLength(2);
      expect(authSignals).toHaveLength(2);
    });
    expect(connectSignals[0]?.aborted).toBe(true);
    expect(authSignals[0]?.aborted).toBe(true);
    expect(connectSignals[1]?.aborted).toBe(false);
    expect(authSignals[1]?.aborted).toBe(false);

    // Drain Poll #1's AbortError catch microtasks before unmounting and asserting Poll #2 is aborted.
    await vi.advanceTimersByTimeAsync(0);
    dispose?.();
    dispose = undefined;
    expect(connectSignals[1]?.aborted).toBe(true);
    expect(authSignals[1]?.aborted).toBe(true);
  });

  it("scopes local selection warnings, clears them on disconnect or OAuth completion, and guards concurrent local model selections", async () => {
    const cleanupWarning = "Could not delete stale fallback file";
    const resolvedWarning = "Temporary build warning";
    let resolveOllamaSelect!: (res: Response) => void;
    let resolveLmSelect!: (res: Response) => void;
    let lmSelected = false;
    let ollamaDisconnected = false;
    let statusWarnings: string[] = [resolvedWarning];

    const twoReachableServers: LocalDiscoverResponse = {
      servers: [
        {
          kind: "ollama",
          name: "Ollama",
          base_url: "http://127.0.0.1:11434",
          reachable: true,
          models: ["qwen2.5:7b"],
          recommended_model: "qwen2.5:7b",
        },
        {
          kind: "lmstudio",
          name: "LM Studio",
          base_url: "http://127.0.0.1:1234/v1",
          reachable: true,
          models: ["local-model"],
          recommended_model: "local-model",
        },
      ],
    };

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/auth/status") {
        if (ollamaDisconnected) {
          return Promise.resolve(
            jsonResponse({
              ...sampleAuthStatus,
              credentials: [],
              effective_backend: { configured: false, precedence_source: "none" },
            }),
          );
        }
        if (lmSelected) {
          return Promise.resolve(
            jsonResponse({
              ...sampleAuthStatus,
              credentials: [
                {
                  provider: "lmstudio",
                  kind: "local",
                  has_secret: false,
                  model: "local-model",
                  base_url: "http://127.0.0.1:1234/v1",
                },
              ],
              effective_backend: {
                provider: "lmstudio",
                model: "local-model",
                endpoint: "http://127.0.0.1:1234/v1",
                configured: true,
                precedence_source: "auth_store",
                warnings: statusWarnings,
              },
            }),
          );
        }
        return Promise.resolve(jsonResponse(sampleAuthStatus));
      }
      if (url === "/api/auth/local/discover") {
        return Promise.resolve(jsonResponse(twoReachableServers));
      }
      if (url === "/api/auth/local/select" && init?.method === "POST") {
        const body = JSON.parse(String(init.body)) as { provider: string };
        if (body.provider === "ollama") {
          return new Promise<Response>((resolve) => {
            resolveOllamaSelect = resolve;
          });
        }
        lmSelected = true;
        return new Promise<Response>((resolve) => {
          resolveLmSelect = resolve;
        });
      }
      if (url === "/api/auth/lmstudio" && init?.method === "DELETE") {
        ollamaDisconnected = true;
        return Promise.resolve(
          jsonResponse({ provider: "lmstudio", message: "Removed lmstudio credentials" }),
        );
      }
      if (url === "/api/auth/chatgpt/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            {
              flow_id: "af-clear-warn",
              provider: "chatgpt",
              status: "completed",
              credential: { provider: "chatgpt", kind: "oauth_pkce", has_secret: true },
            },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/auth/openrouter/start" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            {
              flow_id: "af-refresh-only",
              provider: "openrouter",
              status: "pending",
              auth_url: "https://auth.example.com/or",
              redirect_uri: "http://127.0.0.1:4123/callback",
              browser_opened: false,
            },
            202,
            "Accepted",
          ),
        );
      }
      if (url === "/api/auth/flows/af-refresh-only" && init?.method === "DELETE") {
        return Promise.resolve(
          jsonResponse({ code: "not_found", message: "flow gone" }, 404, "Not Found"),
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
    findButton(container, "Discover local LLMs")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findCard(container, "Ollama").textContent).toContain("Reachable");
      expect(findCard(container, "LM Studio").textContent).toContain("Reachable");
    });

    // Click Use model on Ollama, then LM Studio while Ollama is still in flight.
    const ollamaCard = findCard(container, "Ollama");
    const lmCard = findCard(container, "LM Studio");
    findButton(ollamaCard, "Use model")?.click();
    flush();
    expect(findButton(ollamaCard, "Saving…")?.disabled).toBe(true);

    findButton(lmCard, "Use model")?.click();
    flush();
    // Both servers stay independently locked while in flight.
    expect(findButton(ollamaCard, "Saving…")?.disabled).toBe(true);
    expect(findButton(lmCard, "Saving…")?.disabled).toBe(true);

    // LM Studio resolves first with resolvedWarning + cleanupWarning; follow-up GET /api/auth/status keeps resolvedWarning.
    resolveLmSelect(
      jsonResponse({
        credential: {
          provider: "lmstudio",
          kind: "local",
          has_secret: false,
          model: "local-model",
          base_url: "http://127.0.0.1:1234/v1",
        },
        effective_backend: {
          provider: "lmstudio",
          model: "local-model",
          endpoint: "http://127.0.0.1:1234/v1",
          configured: true,
          precedence_source: "auth_store",
          warnings: [resolvedWarning, cleanupWarning],
        },
      }),
    );
    await vi.waitFor(() => {
      flush();
      expect(findButton(lmCard, "Use model")?.disabled).toBe(false);
      expect(findButton(ollamaCard, "Saving…")?.disabled).toBe(true);
      expect(container.textContent).toContain("local-model");
      expect(container.textContent).toContain(cleanupWarning);
      expect(container.textContent).toContain(resolvedWarning);
    });

    // Ollama resolves late — stale response must not overwrite LM Studio or its warnings, and Ollama unlocks.
    resolveOllamaSelect(
      jsonResponse({
        credential: {
          provider: "ollama",
          kind: "local",
          has_secret: false,
          model: "qwen2.5:7b",
          base_url: "http://127.0.0.1:11434",
        },
        effective_backend: {
          provider: "ollama",
          model: "qwen2.5:7b",
          endpoint: "http://127.0.0.1:11434/v1",
          configured: true,
          precedence_source: "auth_store",
          warnings: ["Stale ollama warning"],
        },
      }),
    );
    await vi.waitFor(() => {
      flush();
      expect(findButton(ollamaCard, "Use model")?.disabled).toBe(false);
      expect(container.textContent).not.toContain("Stale ollama warning");
      expect(container.textContent).toContain("local-model");
      expect(container.textContent).toContain(cleanupWarning);
    });

    // Once GET /api/auth/status stops emitting resolvedWarning (via an unrelated 404 cancel refresh),
    // resolvedWarning drops while cleanupWarning remains until OAuth completion or disconnect.
    statusWarnings = [];
    const orCard = findCard(container, "OpenRouter");
    findButton(orCard, "Connect OpenRouter")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(orCard, "Cancel")).toBeDefined();
    });
    findButton(orCard, "Cancel")?.click();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).not.toContain(resolvedWarning);
      expect(container.textContent).toContain(cleanupWarning);
    });
    findButton(findCard(container, "ChatGPT"), "Connect ChatGPT")?.click();
    // Completing OAuth clears cleanupWarning too.
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).not.toContain(resolvedWarning);
      expect(container.textContent).not.toContain(cleanupWarning);
    });

    // Verify disconnecting the local provider clears its transient cleanup warning.
    statusWarnings = [resolvedWarning];
    findButton(lmCard, "Use model")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(lmCard, "Saving…")?.disabled).toBe(true);
    });
    resolveLmSelect(
      jsonResponse({
        credential: {
          provider: "lmstudio",
          kind: "local",
          has_secret: false,
          model: "local-model",
          base_url: "http://127.0.0.1:1234/v1",
        },
        effective_backend: {
          provider: "lmstudio",
          model: "local-model",
          endpoint: "http://127.0.0.1:1234/v1",
          configured: true,
          precedence_source: "auth_store",
          warnings: [resolvedWarning, cleanupWarning],
        },
      }),
    );
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain(cleanupWarning);
    });
    const credRow = container.querySelector(".connect-cred-row");
    expect(credRow).not.toBeNull();
    if (!credRow) return;
    findButton(credRow, "Disconnect")?.click();
    flush();
    findButton(credRow, "Confirm disconnect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(ollamaDisconnected).toBe(true);
      expect(container.textContent).not.toContain(cleanupWarning);
      expect(container.textContent).not.toContain(resolvedWarning);
    });
  });

  it("applies a committed earlier local selection when a newer concurrent sibling request fails with 422", async () => {
    const cleanupWarning = "Could not delete stale fallback file";
    const lmErrorMessage = 'model "local-model" was not found';
    let resolveOllamaSelect!: (res: Response) => void;
    let resolveLmSelect!: (res: Response) => void;
    let ollamaSelected = false;
    let statusFetchesAfterSelect = 0;

    const twoReachableServers: LocalDiscoverResponse = {
      servers: [
        {
          kind: "ollama",
          name: "Ollama",
          base_url: "http://127.0.0.1:11434",
          reachable: true,
          models: ["qwen2.5:7b"],
          recommended_model: "qwen2.5:7b",
        },
        {
          kind: "lmstudio",
          name: "LM Studio",
          base_url: "http://127.0.0.1:1234/v1",
          reachable: true,
          models: ["local-model"],
          recommended_model: "local-model",
        },
      ],
    };

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/auth/status") {
        if (ollamaSelected) {
          statusFetchesAfterSelect += 1;
          return Promise.resolve(
            jsonResponse({
              ...sampleAuthStatus,
              credentials: [
                {
                  provider: "ollama",
                  kind: "local",
                  has_secret: false,
                  model: "qwen2.5:7b",
                  base_url: "http://127.0.0.1:11434",
                },
              ],
              effective_backend: {
                provider: "ollama",
                model: "qwen2.5:7b",
                endpoint: "http://127.0.0.1:11434/v1",
                configured: true,
                precedence_source: "auth_store",
              },
            }),
          );
        }
        return Promise.resolve(jsonResponse(sampleAuthStatus));
      }
      if (url === "/api/auth/local/discover") {
        return Promise.resolve(jsonResponse(twoReachableServers));
      }
      if (url === "/api/auth/local/select" && init?.method === "POST") {
        const body = JSON.parse(String(init.body)) as { provider: string };
        if (body.provider === "ollama") {
          ollamaSelected = true;
          return new Promise<Response>((resolve) => {
            resolveOllamaSelect = resolve;
          });
        }
        return new Promise<Response>((resolve) => {
          resolveLmSelect = resolve;
        });
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(findButton(container, "Discover local LLMs")).toBeDefined();
    });
    findButton(container, "Discover local LLMs")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findCard(container, "Ollama").textContent).toContain("Reachable");
      expect(findCard(container, "LM Studio").textContent).toContain("Reachable");
    });

    const ollamaCard = findCard(container, "Ollama");
    const lmCard = findCard(container, "LM Studio");
    findButton(ollamaCard, "Use model")?.click();
    flush();
    findButton(lmCard, "Use model")?.click();
    flush();
    expect(findButton(ollamaCard, "Saving…")?.disabled).toBe(true);
    expect(findButton(lmCard, "Saving…")?.disabled).toBe(true);

    // Newer sibling request (LM Studio, seq=2) fails with 422 without committing anything.
    resolveLmSelect(
      jsonResponse(
        { code: ErrCodeModelNotFound, message: lmErrorMessage },
        422,
        "Unprocessable Entity",
      ),
    );
    await vi.waitFor(() => {
      flush();
      expect(findButton(lmCard, "Use model")?.disabled).toBe(false);
      expect(findButton(ollamaCard, "Saving…")?.disabled).toBe(true);
      expect(container.textContent).toContain(lmErrorMessage);
    });

    // Earlier request (Ollama, seq=1) commits with 200 OK and returns a transient cleanup warning.
    resolveOllamaSelect(
      jsonResponse({
        credential: {
          provider: "ollama",
          kind: "local",
          has_secret: false,
          model: "qwen2.5:7b",
          base_url: "http://127.0.0.1:11434",
        },
        effective_backend: {
          provider: "ollama",
          model: "qwen2.5:7b",
          endpoint: "http://127.0.0.1:11434/v1",
          configured: true,
          precedence_source: "auth_store",
          warnings: [cleanupWarning],
        },
      }),
    );
    await vi.waitFor(() => {
      flush();
      expect(findButton(ollamaCard, "Use model")?.disabled).toBe(false);
      expect(statusFetchesAfterSelect).toBeGreaterThanOrEqual(1);
      const effectiveDetails = container.querySelector(".connect-dl")?.textContent ?? "";
      expect(effectiveDetails).toContain("ollama");
      expect(effectiveDetails).toContain("qwen2.5:7b");
      expect(effectiveDetails).toContain("http://127.0.0.1:11434/v1");
      const credRows = Array.from(container.querySelectorAll(".connect-cred-row")).map(
        (el) => el.textContent ?? "",
      );
      expect(credRows.some((text) => text.includes("Ollama") && text.includes("qwen2.5:7b"))).toBe(
        true,
      );
      const warnings = container.querySelector(".connect-warnings")?.textContent ?? "";
      expect(warnings).toContain(cleanupWarning);
      expect(container.textContent).toContain(lmErrorMessage);
    });
  });

  it("saves cloud AI API keys via POST /api/auth/api-key, clears secret input, updates portal link, and surfaces shadow & cleanup warnings", async () => {
    let savedAnthropic = false;
    let statusRefreshesAfterSave = 0;
    let capturedBody: Record<string, unknown> | undefined;
    const shadowMsg =
      "Saved anthropic is currently shadowed by openai [source: env]; unset OPENAI_API_KEY";
    const cleanupMsg = "saved credential in keyring, but failed to retire fallback file";

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/auth/status") {
        if (savedAnthropic) {
          statusRefreshesAfterSave += 1;
          return Promise.resolve(
            jsonResponse({
              ...sampleAuthStatus,
              active_provider: "anthropic",
              credentials: [
                ...sampleAuthStatus.credentials,
                {
                  provider: "anthropic",
                  kind: "api_key",
                  has_secret: true,
                  model: "claude-sonnet-4-5",
                },
              ],
              effective_backend: {
                provider: "openai",
                model: "gpt-4.1-mini",
                endpoint: "https://api.openai.com",
                configured: true,
                precedence_source: "env",
              },
            }),
          );
        }
        return Promise.resolve(jsonResponse(sampleAuthStatus));
      }
      if (url === "/api/auth/api-key" && init?.method === "POST") {
        savedAnthropic = true;
        capturedBody = JSON.parse(String(init.body)) as Record<string, unknown>;
        return Promise.resolve(
          jsonResponse({
            credential: {
              provider: "anthropic",
              kind: "api_key",
              has_secret: true,
              model: "claude-sonnet-4-5",
            },
            effective_backend: {
              provider: "openai",
              model: "gpt-4.1-mini",
              endpoint: "https://api.openai.com",
              configured: true,
              precedence_source: "env",
              warnings: [cleanupMsg],
            },
            shadow_warning: shadowMsg,
          }),
        );
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("#api-key-provider")).not.toBeNull();
    });

    const providerSelect = container.querySelector<HTMLSelectElement>("#api-key-provider");
    const keyInput = container.querySelector<HTMLInputElement>("#api-key-secret");
    const modelInput = container.querySelector<HTMLInputElement>("#api-key-model");
    expect(providerSelect).not.toBeNull();
    expect(keyInput?.type).toBe("password");
    expect(modelInput).not.toBeNull();

    // Portal link starts on OpenAI and updates when switching to Anthropic.
    const portalLink = container.querySelector<HTMLAnchorElement>(".connect-portal-link");
    expect(portalLink?.href).toBe("https://platform.openai.com/api-keys");

    if (providerSelect) {
      providerSelect.value = "anthropic";
      providerSelect.dispatchEvent(new Event("change", { bubbles: true }));
    }
    flush();
    expect(container.querySelector<HTMLAnchorElement>(".connect-portal-link")?.href).toBe(
      "https://platform.claude.com/settings/keys",
    );

    if (keyInput) {
      keyInput.value = "sk-ant-ui-test-secret-999";
      keyInput.dispatchEvent(new Event("input", { bubbles: true }));
    }
    if (modelInput) {
      modelInput.value = "claude-sonnet-4-5";
      modelInput.dispatchEvent(new Event("input", { bubbles: true }));
    }
    flush();

    findButton(container, "Save & verify key")?.click();
    await vi.waitFor(() => {
      flush();
      expect(statusRefreshesAfterSave).toBeGreaterThanOrEqual(1);
      expect(capturedBody).toEqual({
        provider: "anthropic",
        api_key: "sk-ant-ui-test-secret-999",
        model: "claude-sonnet-4-5",
      });
      // Password-masked key input and model input cleared immediately on success.
      expect(container.querySelector<HTMLInputElement>("#api-key-secret")?.value).toBe("");
      expect(container.querySelector<HTMLInputElement>("#api-key-model")?.value).toBe("");
      expect(container.textContent).toContain("Saved and activated Anthropic.");
      expect(container.textContent).toContain(shadowMsg);
      expect(container.querySelector(".connect-warnings")?.textContent ?? "").toContain(cleanupMsg);
      const anthRow = Array.from(container.querySelectorAll(".connect-cred-row")).find((el) =>
        el.textContent?.includes("Anthropic"),
      );
      expect(anthRow?.textContent).toContain("Active");
    });
  });

  it("handles blank input, 422 validation_error, 409 conflict, and 403 loopback errors on POST /api/auth/api-key", async () => {
    let nextResponse: Response = jsonResponse(
      { code: ErrCodeValidation, message: "OpenAI API error (status 401): invalid key" },
      422,
      "Unprocessable Entity",
    );
    let postCalls = 0;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/auth/api-key" && init?.method === "POST") {
        postCalls += 1;
        return Promise.resolve(nextResponse);
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("#api-key-secret")).not.toBeNull();
    });

    // Blank key shows inline error without hitting network.
    findButton(container, "Save & verify key")?.click();
    flush();
    expect(postCalls).toBe(0);
    expect(container.textContent).toContain("Enter an API key before saving.");

    // 422 validation error.
    const keyInput = container.querySelector<HTMLInputElement>("#api-key-secret");
    if (keyInput) {
      keyInput.value = "sk-bad-key";
      keyInput.dispatchEvent(new Event("input", { bubbles: true }));
    }
    flush();
    findButton(container, "Save & verify key")?.click();
    await vi.waitFor(() => {
      flush();
      expect(postCalls).toBe(1);
      expect(container.textContent).toContain(
        "Validation error: OpenAI API error (status 401): invalid key",
      );
    });

    // 409 conflict error.
    nextResponse = jsonResponse(
      { code: ErrCodeConflict, message: "an auth flow for this provider is currently completing" },
      409,
      "Conflict",
    );
    findButton(container, "Save & verify key")?.click();
    await vi.waitFor(() => {
      flush();
      expect(postCalls).toBe(2);
      expect(container.textContent).toContain(
        "Conflict: an auth flow for this provider is currently completing",
      );
    });

    // 403 forbidden shows local loopback banner without clearing token.
    nextResponse = jsonResponse(
      { code: ErrCodeForbidden, message: "auth endpoints are only available on loopback binds" },
      403,
      "Forbidden",
    );
    findButton(container, "Save & verify key")?.click();
    await vi.waitFor(() => {
      flush();
      expect(postCalls).toBe(3);
      expect(container.textContent).toContain(
        "Local loopback access required for credential setup",
      );
    });
  });

  it("switches active provider, disables expired credentials, and edits/resets models via PUT /api/auth/active", async () => {
    let activeProvider = "openai";
    let anthropicModel: string | undefined = "claude-sonnet-4-5";
    let ollamaModel = "llama3.2";
    const putPayloads: Array<Record<string, unknown>> = [];

    const buildStatus = (): AuthStatusResponse => ({
      storage: "keyring",
      active_provider: activeProvider,
      registered_providers: ["chatgpt", "openrouter"],
      credentials: [
        {
          provider: "anthropic",
          kind: "api_key",
          has_secret: true,
          ...(anthropicModel ? { model: anthropicModel } : {}),
        },
        {
          provider: "chatgpt",
          kind: "oauth_pkce",
          has_secret: true,
          expired: true,
        },
        {
          provider: "ollama",
          kind: "local",
          has_secret: false,
          model: ollamaModel,
          base_url: "http://127.0.0.1:11434",
        },
        {
          provider: "openai",
          kind: "api_key",
          has_secret: true,
          model: "gpt-4.1-mini",
        },
      ],
      effective_backend: {
        provider: activeProvider,
        model:
          activeProvider === "anthropic"
            ? (anthropicModel ?? "claude-sonnet-4-5")
            : activeProvider === "ollama"
              ? ollamaModel
              : "gpt-4.1-mini",
        endpoint: "https://api.example.com",
        configured: true,
        precedence_source: "auth_store",
      },
    });

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/auth/status") {
        return Promise.resolve(jsonResponse(buildStatus()));
      }
      if (url === "/api/auth/active" && init?.method === "PUT") {
        const body = JSON.parse(String(init.body)) as { provider: string; model?: string };
        putPayloads.push(body);
        activeProvider = body.provider;
        if (body.provider === "anthropic" && body.model !== undefined) {
          anthropicModel = body.model || undefined;
        }
        if (body.provider === "ollama" && body.model !== undefined) {
          ollamaModel = body.model;
        }
        const st = buildStatus();
        const cred = st.credentials.find((c) => c.provider === body.provider);
        return Promise.resolve(
          jsonResponse({
            active_provider: activeProvider,
            credential: cred,
            effective_backend: st.effective_backend,
          }),
        );
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    const credRowFor = (label: string): HTMLElement => {
      const row = Array.from(container.querySelectorAll<HTMLElement>(".connect-cred-row")).find(
        (el) => el.querySelector("strong")?.textContent?.trim() === label,
      );
      if (!row) {
        throw new Error(`credential row not found: ${label}`);
      }
      return row;
    };

    await vi.waitFor(() => {
      flush();
      expect(credRowFor("OpenAI").textContent).toContain("Active");
    });

    // OpenAI is active (no Set active button); ChatGPT is expired (Set active and Edit model disabled).
    expect(findButton(credRowFor("OpenAI"), "Set active")).toBeUndefined();
    expect(findButton(credRowFor("ChatGPT"), "Set active")?.disabled).toBe(true);
    expect(findButton(credRowFor("ChatGPT"), "Edit model")?.disabled).toBe(true);

    // 1. Click "Set active" on Anthropic -> PUT omits model to preserve existing model.
    findButton(credRowFor("Anthropic"), "Set active")?.click();
    await vi.waitFor(() => {
      flush();
      expect(putPayloads).toHaveLength(1);
      expect(putPayloads[0]).toEqual({ provider: "anthropic" });
      expect(credRowFor("Anthropic").textContent).toContain("Active");
    });

    // 2. Edit model on Anthropic -> Save sends explicit model.
    findButton(credRowFor("Anthropic"), "Edit model")?.click();
    flush();
    const anthInput = container.querySelector<HTMLInputElement>("#cred-model-anthropic");
    expect(anthInput?.value).toBe("claude-sonnet-4-5");
    if (anthInput) {
      anthInput.value = "claude-haiku-4-5";
      anthInput.dispatchEvent(new Event("input", { bubbles: true }));
    }
    flush();
    findButton(credRowFor("Anthropic"), "Save")?.click();
    await vi.waitFor(() => {
      flush();
      expect(putPayloads).toHaveLength(2);
      expect(putPayloads[1]).toEqual({ provider: "anthropic", model: "claude-haiku-4-5" });
      expect(credRowFor("Anthropic").textContent).toContain("claude-haiku-4-5");
    });

    // 3. Reset to default on Anthropic -> sends empty model string "".
    findButton(credRowFor("Anthropic"), "Edit model")?.click();
    flush();
    findButton(credRowFor("Anthropic"), "Reset to default")?.click();
    await vi.waitFor(() => {
      flush();
      expect(putPayloads).toHaveLength(3);
      expect(putPayloads[2]).toEqual({ provider: "anthropic", model: "" });
      expect(credRowFor("Anthropic").textContent).not.toContain("claude-haiku-4-5");
    });

    // 4. Local provider (Ollama): no "Reset to default" button, rejects blank model client-side, allows valid update.
    findButton(credRowFor("Ollama"), "Edit model")?.click();
    flush();
    expect(findButton(credRowFor("Ollama"), "Reset to default")).toBeUndefined();
    const ollamaInput = container.querySelector<HTMLInputElement>("#cred-model-ollama");
    if (ollamaInput) {
      ollamaInput.value = "   ";
      ollamaInput.dispatchEvent(new Event("input", { bubbles: true }));
    }
    flush();
    findButton(credRowFor("Ollama"), "Save")?.click();
    flush();
    expect(putPayloads).toHaveLength(3);
    expect(container.querySelector('[role="alert"]')?.textContent).toContain(
      "Enter a non-empty model name for Ollama.",
    );

    if (ollamaInput) {
      ollamaInput.value = "qwen2.5:7b";
      ollamaInput.dispatchEvent(new Event("input", { bubbles: true }));
    }
    flush();
    findButton(credRowFor("Ollama"), "Save")?.click();
    await vi.waitFor(() => {
      flush();
      expect(putPayloads).toHaveLength(4);
      expect(putPayloads[3]).toEqual({ provider: "ollama", model: "qwen2.5:7b" });
      expect(credRowFor("Ollama").textContent).toContain("Active");
      expect(credRowFor("Ollama").textContent).toContain("qwen2.5:7b");
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.textContent).not.toContain("Enter a non-empty model name for Ollama.");
    });
  });

  it("handles 409, 422, 403, and 401 errors on PUT /api/auth/active cleanly", async () => {
    let nextResp: Response = jsonResponse(
      { code: ErrCodeConflict, message: "an auth flow for this provider is currently completing" },
      409,
      "Conflict",
    );
    let putCalls = 0;

    const statusWithTwo: AuthStatusResponse = {
      ...sampleAuthStatus,
      active_provider: "openrouter",
      credentials: [
        ...sampleAuthStatus.credentials,
        {
          provider: "openai",
          kind: "api_key",
          has_secret: true,
          model: "gpt-4.1-mini",
        },
      ],
    };

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/auth/status") {
        return Promise.resolve(jsonResponse(statusWithTwo));
      }
      if (url === "/api/auth/active" && init?.method === "PUT") {
        putCalls += 1;
        return Promise.resolve(nextResp);
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    const openAIRow = (): HTMLElement => {
      const row = Array.from(container.querySelectorAll<HTMLElement>(".connect-cred-row")).find(
        (el) => el.querySelector("strong")?.textContent?.trim() === "OpenAI",
      );
      if (!row) {
        throw new Error("OpenAI credential row not found");
      }
      return row;
    };

    await vi.waitFor(() => {
      flush();
      expect(findButton(openAIRow(), "Set active")).toBeDefined();
    });

    // 409 conflict renders alert.
    findButton(openAIRow(), "Set active")?.click();
    await vi.waitFor(() => {
      flush();
      expect(putCalls).toBe(1);
      expect(container.textContent).toContain(
        "Conflict: an auth flow for this provider is currently completing",
      );
    });

    // 422 validation error renders alert.
    nextResp = jsonResponse(
      {
        code: ErrCodeValidation,
        message: "saved openai credential has expired; re-authenticate first",
      },
      422,
      "Unprocessable Entity",
    );
    findButton(openAIRow(), "Set active")?.click();
    await vi.waitFor(() => {
      flush();
      expect(putCalls).toBe(2);
      expect(container.textContent).toContain(
        "Validation error: saved openai credential has expired; re-authenticate first",
      );
    });

    // 403 loopback forbidden renders loopback banner.
    nextResp = jsonResponse(
      { code: ErrCodeForbidden, message: "auth endpoints are only available on loopback binds" },
      403,
      "Forbidden",
    );
    findButton(openAIRow(), "Set active")?.click();
    await vi.waitFor(() => {
      flush();
      expect(putCalls).toBe(3);
      expect(container.textContent).toContain(
        "Local loopback access required for credential setup",
      );
    });

    // 401 unauthorized propagates to App's token gate.
    nextResp = jsonResponse(
      { code: ErrCodeUnauthorized, message: "unauthorized" },
      401,
      "Unauthorized",
    );
    findButton(openAIRow(), "Set active")?.click();
    await vi.waitFor(() => {
      flush();
      expect(putCalls).toBe(4);
      expect(container.textContent).toContain("API token required");
    });
  });

  it("keeps pending OpenRouter OAuth polling alive after a failed API-key save and disables API-key submit while OAuth start is in flight", async () => {
    vi.useFakeTimers();

    let resolveStart!: (resp: Response) => void;
    let flowPollCount = 0;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/auth/openrouter/start" && init?.method === "POST") {
        return new Promise<Response>((resolve) => {
          resolveStart = resolve;
        });
      }
      if (url === "/api/auth/flows/or-flow-1") {
        flowPollCount += 1;
        if (flowPollCount === 1) {
          return Promise.resolve(
            jsonResponse({
              flow_id: "or-flow-1",
              provider: "openrouter",
              status: "pending",
              auth_url: "https://openrouter.ai/auth",
            }),
          );
        }
        return Promise.resolve(
          jsonResponse({
            flow_id: "or-flow-1",
            provider: "openrouter",
            status: "completed",
            credential: {
              provider: "openrouter",
              kind: "oauth_pkce",
              has_secret: true,
            },
          }),
        );
      }
      if (url === "/api/auth/api-key" && init?.method === "POST") {
        return Promise.resolve(
          jsonResponse(
            { code: ErrCodeValidation, message: "invalid OpenRouter API key" },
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
      expect(container.querySelector("#api-key-provider")).not.toBeNull();
    });

    // Select OpenRouter in the API-key form.
    const providerSelect = container.querySelector<HTMLSelectElement>("#api-key-provider");
    if (providerSelect) {
      providerSelect.value = "openrouter";
      providerSelect.dispatchEvent(new Event("change", { bubbles: true }));
    }
    const keyInput = container.querySelector<HTMLInputElement>("#api-key-secret");
    if (keyInput) {
      keyInput.value = "sk-or-invalid-key";
      keyInput.dispatchEvent(new Event("input", { bubbles: true }));
    }
    flush();

    // Start OpenRouter OAuth flow -> while start is in flight, API-key submit must be disabled.
    const orCard = findCard(container, "OpenRouter");
    findButton(orCard, "Reconnect OpenRouter")?.click();
    flush();
    expect(findButton(container, "Save & verify key")?.disabled).toBe(true);

    // Resolve OAuth start as pending -> API-key submit re-enables.
    resolveStart(
      jsonResponse(
        {
          flow_id: "or-flow-1",
          provider: "openrouter",
          status: "pending",
          auth_url: "https://openrouter.ai/auth",
          redirect_uri: "http://127.0.0.1:43210/cb",
          expires_at: "2027-02-01T00:05:00Z",
          browser_opened: false,
        },
        202,
        "Accepted",
      ),
    );
    await vi.waitFor(() => {
      flush();
      expect(orCard.textContent).toContain("Waiting for authorization…");
      expect(findButton(container, "Save & verify key")?.disabled).toBe(false);
    });

    // Submit an invalid OpenRouter API key (422) while OAuth is pending.
    findButton(container, "Save & verify key")?.click();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Validation error: invalid OpenRouter API key");
    });

    // Advance poll timer: OAuth polling must NOT have been killed by the failed API-key save.
    await vi.advanceTimersByTimeAsync(1100);
    flush();
    await vi.advanceTimersByTimeAsync(1100);
    await vi.waitFor(() => {
      flush();
      expect(flowPollCount).toBeGreaterThanOrEqual(2);
      expect(orCard.textContent).toContain("Completed");
    });
  });

  it("disables inline model editor Save and Reset buttons while provider has an in-flight OAuth start", async () => {
    let resolveStart!: (resp: Response) => void;
    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/auth/openrouter/start" && init?.method === "POST") {
        return new Promise<Response>((resolve) => {
          resolveStart = resolve;
        });
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector(".connect-cred-row")).not.toBeNull();
    });

    const credRow = container.querySelector<HTMLElement>(".connect-cred-row");
    expect(credRow).not.toBeNull();
    findButton(credRow ?? container, "Edit model")?.click();
    flush();
    expect(findButton(credRow ?? container, "Save")?.disabled).toBe(false);
    expect(findButton(credRow ?? container, "Reset to default")?.disabled).toBe(false);

    // Start OpenRouter OAuth -> Save and Reset to default must disable while OAuth start is busy.
    const orCard = findCard(container, "OpenRouter");
    findButton(orCard, "Reconnect OpenRouter")?.click();
    flush();
    expect(findButton(credRow ?? container, "Save")?.disabled).toBe(true);
    expect(findButton(credRow ?? container, "Reset to default")?.disabled).toBe(true);

    resolveStart(
      jsonResponse(
        {
          flow_id: "or-flow-2",
          provider: "openrouter",
          status: "completed",
        },
        202,
        "Accepted",
      ),
    );
    await vi.waitFor(() => {
      flush();
      expect(findButton(credRow ?? container, "Save")?.disabled).toBe(false);
    });
  });

  it("blocks pending disconnect confirmation while API-key verification is in flight", async () => {
    let resolveSave!: (resp: Response) => void;
    let deleteCalls = 0;

    const statusWithOpenAI: AuthStatusResponse = {
      ...sampleAuthStatus,
      active_provider: "openai",
      credentials: [
        {
          provider: "openai",
          kind: "api_key",
          has_secret: true,
          model: "gpt-4.1-mini",
        },
      ],
    };

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/auth/status" && (!init?.method || init.method === "GET")) {
        return Promise.resolve(jsonResponse(statusWithOpenAI));
      }
      if (url === "/api/auth/api-key" && init?.method === "POST") {
        return new Promise<Response>((resolve) => {
          resolveSave = resolve;
        });
      }
      if (url === "/api/auth/openai" && init?.method === "DELETE") {
        deleteCalls += 1;
        return Promise.resolve(jsonResponse({ provider: "openai", deleted: true }));
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector(".connect-cred-row")).not.toBeNull();
    });

    const credRow = container.querySelector<HTMLElement>(".connect-cred-row") ?? container;
    findButton(credRow, "Disconnect")?.click();
    flush();
    const confirmBtn = findButton(credRow, "Confirm disconnect");
    expect(confirmBtn).toBeDefined();
    expect(confirmBtn?.disabled).toBe(false);

    // Submit an API key while the disconnect confirmation is open.
    const keyInput = container.querySelector<HTMLInputElement>("#api-key-secret");
    if (keyInput) {
      keyInput.value = "sk-live-in-flight-1234";
      keyInput.dispatchEvent(new Event("input", { bubbles: true }));
    }
    flush();
    findButton(container, "Save & verify key")?.click();
    flush();

    expect(findButton(credRow, "Confirm disconnect")?.disabled).toBe(true);
    findButton(credRow, "Confirm disconnect")?.click();
    flush();
    expect(deleteCalls).toBe(0);

    resolveSave(
      jsonResponse({
        credential: { provider: "openai", kind: "api_key", has_secret: true },
        effective_backend: {
          provider: "openai",
          model: "gpt-5-mini",
          configured: true,
          precedence_source: "auth_store",
        },
      }),
    );
    await vi.waitFor(() => {
      flush();
      expect(findButton(container, "Confirm disconnect")).toBeUndefined();
      expect(deleteCalls).toBe(0);
    });
  });

  it("refreshes auth status when an earlier mutation commits after a later mutation", async () => {
    let resolveApiKey!: (resp: Response) => void;
    let currentStatus: AuthStatusResponse = {
      ...sampleAuthStatus,
      active_provider: "openrouter",
      credentials: [
        {
          provider: "openrouter",
          kind: "oauth_pkce",
          has_secret: true,
          model: "openai/gpt-5-mini",
        },
      ],
    };
    let statusCalls = 0;

    const fetchMock = mockDefaultFetch((url, init) => {
      if (url === "/api/auth/status" && (!init?.method || init.method === "GET")) {
        statusCalls += 1;
        return Promise.resolve(jsonResponse(currentStatus));
      }
      if (url === "/api/auth/local/discover") {
        return Promise.resolve(
          jsonResponse({
            servers: [
              {
                kind: "ollama",
                name: "Ollama",
                base_url: "http://127.0.0.1:11434/v1",
                models: ["llama3.2:latest"],
                recommended_model: "llama3.2:latest",
                reachable: true,
              },
            ],
          }),
        );
      }
      if (url === "/api/auth/api-key" && init?.method === "POST") {
        return new Promise<Response>((resolve) => {
          resolveApiKey = resolve;
        });
      }
      if (url === "/api/auth/local/select" && init?.method === "POST") {
        currentStatus = {
          ...currentStatus,
          active_provider: "ollama",
          credentials: [
            ...currentStatus.credentials,
            { provider: "ollama", kind: "local", has_secret: false, model: "llama3.2:latest" },
          ],
          effective_backend: {
            provider: "ollama",
            model: "llama3.2:latest",
            configured: true,
            precedence_source: "auth_store",
          },
        };
        return Promise.resolve(
          jsonResponse({
            credential: {
              provider: "ollama",
              kind: "local",
              has_secret: false,
              model: "llama3.2:latest",
            },
            effective_backend: currentStatus.effective_backend,
          }),
        );
      }
      return undefined;
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector(".connect-cred-row")).not.toBeNull();
    });

    // Discover Ollama so we can trigger selectLocal while API-key save is in flight.
    findButton(container, "Discover local LLMs")?.click();
    await vi.waitFor(() => {
      flush();
      expect(findButton(container, "Use model")).toBeDefined();
    });

    // 1) Start API-key save (mutationSeq = 1).
    const keyInput = container.querySelector<HTMLInputElement>("#api-key-secret");
    if (keyInput) {
      keyInput.value = "sk-late-commit-1234";
      keyInput.dispatchEvent(new Event("input", { bubbles: true }));
    }
    flush();
    findButton(container, "Save & verify key")?.click();
    flush();

    // 2) While API-key verification waits, select Ollama (mutationSeq = 2) and let it commit & refresh first.
    findButton(container, "Use model")?.click();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Ollama");
      expect(container.textContent).toContain("llama3.2:latest");
    });
    const statusCallsBeforeLateCommit = statusCalls;

    // 3) Server now commits the earlier API-key request last -> OpenAI is actually active on server.
    currentStatus = {
      ...currentStatus,
      active_provider: "openai",
      credentials: [
        ...currentStatus.credentials,
        { provider: "openai", kind: "api_key", has_secret: true, model: "gpt-5-mini" },
      ],
      effective_backend: {
        provider: "openai",
        model: "gpt-5-mini",
        configured: true,
        precedence_source: "auth_store",
      },
    };
    resolveApiKey(
      jsonResponse({
        credential: { provider: "openai", kind: "api_key", has_secret: true, model: "gpt-5-mini" },
        effective_backend: currentStatus.effective_backend,
      }),
    );

    // Discarded mutationSeq still triggers a status refresh so UI converges to OpenAI.
    await vi.waitFor(() => {
      flush();
      expect(statusCalls).toBeGreaterThan(statusCallsBeforeLateCommit);
      const rows = Array.from(container.querySelectorAll<HTMLElement>(".connect-cred-row"));
      const openaiRow = rows.find((r) => r.textContent?.includes("OpenAI"));
      expect(openaiRow?.textContent).toContain("Active");
    });
  });

  it("enforces CTA hierarchy (primary Connect on disconnected, secondary Reconnect + ghost Disconnect on connected) and hides empty CLI-only section", async () => {
    vi.stubGlobal(
      "fetch",
      mockDefaultFetch((url) => {
        if (url === "/api/providers") {
          return Promise.resolve(
            jsonResponse({
              providers: sampleProviders.providers.filter((p) => p.provider === "walmart"),
            }),
          );
        }
        return undefined;
      }),
    );

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Monarch Money");
      expect(container.textContent).toContain("Walmart");
    });

    // Disconnected target -> primary Connect CTA + pill Not connected.
    const monarchCard = findCard(container, "Monarch Money");
    const monarchBtn = findButton(monarchCard, "Connect");
    expect(monarchBtn?.classList.contains("btn-primary")).toBe(true);
    expect(monarchCard.querySelector(".badge-pill")?.textContent).toBe("Not connected");

    // Connected target -> secondary Reconnect CTA + ghost-danger Disconnect + inline Connected.
    const walmartCard = findCard(container, "Walmart");
    const walmartReconnect = findButton(walmartCard, "Reconnect");
    const walmartDisconnect = findButton(walmartCard, "Disconnect");
    expect(walmartReconnect?.classList.contains("btn-secondary")).toBe(true);
    expect(walmartReconnect?.classList.contains("btn-primary")).toBe(false);
    expect(walmartDisconnect?.classList.contains("btn-ghost-danger")).toBe(true);
    expect(walmartCard.querySelector(".badge-inline")?.textContent).toBe("Connected");

    // OAuth CTA hierarchy: disconnected ChatGPT -> primary; connected OpenRouter -> secondary Reconnect.
    const chatgptBtn = findButton(findCard(container, "ChatGPT"), "Connect ChatGPT");
    expect(chatgptBtn?.classList.contains("btn-primary")).toBe(true);
    const openRouterBtn = findButton(findCard(container, "OpenRouter"), "Reconnect OpenRouter");
    expect(openRouterBtn?.classList.contains("btn-secondary")).toBe(true);

    // Empty CLI-only providers subsection is completely omitted (no filler copy).
    expect(container.textContent).not.toContain("CLI-only providers");
    expect(container.textContent).not.toContain("No additional CLI-only providers.");
  });

  it("keeps provider refresh 503 feedback visible when no CLI-only providers exist and marks expired OAuth with primary Reconnect", async () => {
    let providerCalls = 0;
    vi.stubGlobal(
      "fetch",
      mockDefaultFetch((url, init) => {
        if (url === "/api/providers") {
          providerCalls += 1;
          if (providerCalls === 1) {
            return Promise.resolve(
              jsonResponse({
                providers: sampleProviders.providers.filter((p) => p.provider === "walmart"),
                count: 1,
              }),
            );
          }
          return Promise.resolve(
            jsonResponse(
              { code: "service_unavailable", message: "provider registry unavailable" },
              503,
              "Service Unavailable",
            ),
          );
        }
        if (url === "/api/auth/status") {
          return Promise.resolve(
            jsonResponse({
              ...sampleAuthStatus,
              credentials: [
                {
                  ...sampleAuthStatus.credentials[0],
                  expired: true,
                },
              ],
            }),
          );
        }
        if (url === "/api/connect/monarch/start" && init?.method === "POST") {
          return Promise.resolve(
            jsonResponse({
              flow_id: "monarch-done-1",
              target: "monarch",
              state: "completed",
              message: "Connected.",
              connection: { target: "monarch", storage_backend: "keyring" },
            }),
          );
        }
        return undefined;
      }),
    );

    const container = mountConnect();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("OpenRouter");
    });

    // Expired OAuth credential renders Expired pill + primary Reconnect CTA + no inline Connected badge.
    const orCard = findCard(container, "OpenRouter");
    expect(orCard.querySelector(".badge-pill")?.textContent).toBe("Expired");
    expect(orCard.querySelector(".badge-inline")).toBeNull();
    expect(findButton(orCard, "Reconnect OpenRouter")?.classList.contains("btn-primary")).toBe(
      true,
    );

    // Complete a connection when provider refresh returns 503 -> CLI-only subsection reveals refresh alert.
    findButton(findCard(container, "Monarch Money"), "Connect")?.click();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Could not refresh providers");
    });
  });
});
