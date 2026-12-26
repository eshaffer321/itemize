import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import { clearStoredToken } from "./api";
import {
  ErrCodeMonarchAuthFailed,
  ErrCodeUnauthorized,
  type StatusResponse,
} from "./types.generated";

let dispose: (() => void) | undefined;

const sampleStatus: StatusResponse = {
  days: 30,
  last_runs: [],
  pending_orders: [],
  provisional_orders: [],
  failed_orders: [],
  counts: {
    pending: 0,
    provisional: 0,
    failed: 0,
    unmatched_open: 0,
    unmatched_stale: 0,
  },
  subsystems: {
    storage_ok: true,
    monarch_configured: true,
    llm_configured: true,
    sync_available: true,
  },
};

function jsonResponse(body: unknown, status = 200, statusText = "OK"): Response {
  return new Response(JSON.stringify(body), {
    status,
    statusText,
    headers: { "Content-Type": "application/json" },
  });
}

function mountApp(): HTMLDivElement {
  const container = document.createElement("div");
  document.body.append(container);
  dispose = render(() => <App />, container);
  flush();
  return container;
}

function submitToken(container: HTMLElement, value: string): void {
  const input = container.querySelector<HTMLInputElement>('input[name="api_token"]');
  const form = container.querySelector<HTMLFormElement>("form");
  expect(input).not.toBeNull();
  expect(form).not.toBeNull();
  if (!input || !form) return;
  input.value = value;
  input.dispatchEvent(new Event("input", { bubbles: true }));
  flush();
  form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
  flush();
}

function findButton(container: HTMLElement, text: string): HTMLButtonElement | undefined {
  return Array.from(container.querySelectorAll("button")).find((b) => b.textContent === text);
}

afterEach(() => {
  dispose?.();
  dispose = undefined;
  document.body.replaceChildren();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  clearStoredToken();
  window.sessionStorage.clear();
});

describe("App", () => {
  it("shows loading fallback and then renders the status JSON payload without Authorization", async () => {
    let resolveFetch!: (res: Response) => void;
    const pending = new Promise<Response>((resolve) => {
      resolveFetch = resolve;
    });
    const fetchMock = vi.fn().mockReturnValue(pending);
    vi.stubGlobal("fetch", fetchMock);

    const container = mountApp();
    expect(container.textContent).toContain("Loading…");
    expect(findButton(container, "Clear token")).toBeUndefined();

    resolveFetch(jsonResponse(sampleStatus));

    await vi.waitFor(() => {
      flush();
      const pre = container.querySelector("pre");
      expect(pre?.textContent).toBe(JSON.stringify(sampleStatus, null, 2));
      expect(findButton(container, "Clear token")).toBeUndefined();
    });
    expect(fetchMock).toHaveBeenCalledExactlyOnceWith("/api/status", {
      headers: { Accept: "application/json" },
    });
  });

  it("renders error alert on failure and retries when clicking Retry", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        jsonResponse(
          { code: "internal_error", message: "storage failed" },
          500,
          "Internal Server Error",
        ),
      )
      .mockResolvedValueOnce(jsonResponse(sampleStatus));
    vi.stubGlobal("fetch", fetchMock);

    const container = mountApp();

    await vi.waitFor(() => {
      flush();
      const alert = container.querySelector('[role="alert"]');
      expect(alert?.textContent).toContain("storage failed");
    });

    const retry = findButton(container, "Retry");
    expect(retry).toBeDefined();
    retry?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(fetchMock).toHaveBeenCalledTimes(2);
      expect(container.querySelector("pre")?.textContent).toBe(
        JSON.stringify(sampleStatus, null, 2),
      );
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.textContent).not.toContain("Loading…");
    });
  });

  it("handles 401 prompt, client validation, wrong token rejection, valid token unlock, and Clear token", async () => {
    const localSetItem = vi.fn();
    vi.stubGlobal("localStorage", { setItem: localSetItem });
    const validToken = "valid-token-0123456789abcdef0123";
    const fetchMock = vi.fn((_url: string, init?: RequestInit) => {
      const headers = init?.headers as Record<string, string> | undefined;
      if (headers?.Authorization === `Bearer ${validToken}`) {
        return Promise.resolve(jsonResponse(sampleStatus));
      }
      return Promise.resolve(
        jsonResponse(
          { code: ErrCodeUnauthorized, message: "authentication required" },
          401,
          "Unauthorized",
        ),
      );
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountApp();

    // 1. Initial 401 renders neutral token prompt (no rejected-token error banner).
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.querySelector("pre")).toBeNull();
      expect(findButton(container, "Clear token")).toBeUndefined();
    });
    expect(fetchMock).toHaveBeenCalledTimes(1);

    // 2. Empty and embedded-whitespace inputs are rejected client-side without calling fetch.
    submitToken(container, "   ");
    expect(container.querySelector('[role="alert"]')?.textContent).toContain("Enter an API token.");
    expect(fetchMock).toHaveBeenCalledTimes(1);

    submitToken(container, "has space");
    expect(container.querySelector('[role="alert"]')?.textContent).toContain(
      "API token cannot contain whitespace.",
    );
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(sessionStorage.length).toBe(0);

    // 3. Wrong token submits, gets 401, clears sessionStorage, and shows invalid-token alert.
    submitToken(container, "wrong-token");
    await vi.waitFor(() => {
      flush();
      expect(fetchMock).toHaveBeenCalledTimes(2);
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("Invalid API token");
      expect(sessionStorage.getItem("itemize.apiToken")).toBeNull();
      expect(findButton(container, "Clear token")).toBeUndefined();
    });

    // 4. Valid token (with outer whitespace) trims, persists to sessionStorage only, and unlocks view.
    submitToken(container, `  ${validToken}  `);
    await vi.waitFor(() => {
      flush();
      expect(fetchMock).toHaveBeenCalledTimes(3);
      expect(container.querySelector("pre")?.textContent).toBe(
        JSON.stringify(sampleStatus, null, 2),
      );
      expect(container.querySelector("form")).toBeNull();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.textContent).not.toContain("Loading…");
      expect(findButton(container, "Clear token")).toBeDefined();
    });
    expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(validToken);
    expect(localSetItem).not.toHaveBeenCalled();

    // 5. Clicking Clear token clears sessionStorage and returns to neutral token prompt.
    findButton(container, "Clear token")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(fetchMock).toHaveBeenCalledTimes(4);
      expect(sessionStorage.getItem("itemize.apiToken")).toBeNull();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.querySelector("pre")).toBeNull();
      expect(findButton(container, "Clear token")).toBeUndefined();
    });
  });

  it("preserves access on reload when a valid token is already in sessionStorage", async () => {
    const savedToken = "persisted-tab-token-0123456789ab";
    sessionStorage.setItem("itemize.apiToken", savedToken);
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse(sampleStatus));
    vi.stubGlobal("fetch", fetchMock);

    const container = mountApp();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("pre")?.textContent).toBe(
        JSON.stringify(sampleStatus, null, 2),
      );
      expect(container.querySelector("form")).toBeNull();
      expect(findButton(container, "Clear token")).toBeDefined();
    });
    expect(fetchMock).toHaveBeenCalledExactlyOnceWith("/api/status", {
      headers: {
        Accept: "application/json",
        Authorization: `Bearer ${savedToken}`,
      },
    });
  });

  it("does not prompt for API token or clear sessionStorage on 502 monarch_auth_failed", async () => {
    const savedToken = "persisted-tab-token-0123456789ab";
    sessionStorage.setItem("itemize.apiToken", savedToken);
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        jsonResponse(
          { code: ErrCodeMonarchAuthFailed, message: "Monarch session expired" },
          502,
          "Bad Gateway",
        ),
      )
      .mockResolvedValueOnce(
        jsonResponse(
          { code: ErrCodeUnauthorized, message: "authentication required" },
          401,
          "Unauthorized",
        ),
      );
    vi.stubGlobal("fetch", fetchMock);

    const container = mountApp();

    await vi.waitFor(() => {
      flush();
      const alert = container.querySelector('[role="alert"]');
      expect(alert?.textContent).toContain("Monarch session expired");
      expect(container.querySelector("form")).toBeNull();
      expect(findButton(container, "Retry")).toBeDefined();
      expect(findButton(container, "Clear token")).toBeDefined();
    });
    expect(sessionStorage.getItem("itemize.apiToken")).toBe(savedToken);

    // Clearing token even while on an error alert resets the boundary and re-checks auth.
    findButton(container, "Clear token")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(fetchMock).toHaveBeenCalledTimes(2);
      expect(sessionStorage.getItem("itemize.apiToken")).toBeNull();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(findButton(container, "Clear token")).toBeUndefined();
    });
  });
});
