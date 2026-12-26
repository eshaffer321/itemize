import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import { clearStoredToken } from "./api";
import {
  type DoctorResponse,
  ErrCodeMonarchAuthFailed,
  ErrCodeServiceUnavailable,
  ErrCodeUnauthorized,
  type StatusResponse,
} from "./types.generated";

let dispose: (() => void) | undefined;

const sampleStatus: StatusResponse = {
  days: 30,
  last_runs: [
    {
      provider: "costco",
      run_id: 12,
      started_at: "2026-12-24T12:00:00Z",
      completed_at: "2026-12-24T12:00:08Z",
      status: "completed",
      dry_run: false,
      orders_found: 4,
      orders_processed: 3,
      orders_skipped: 1,
      orders_errored: 0,
    },
    {
      provider: "walmart",
      run_id: 13,
      started_at: "2026-12-24T13:00:00Z",
      status: "failed",
      dry_run: true,
      orders_found: 2,
      orders_processed: 0,
      orders_skipped: 1,
      orders_errored: 1,
    },
  ],
  pending_orders: [],
  provisional_orders: [],
  failed_orders: [],
  counts: {
    pending: 1,
    provisional: 2,
    failed: 3,
    unmatched_open: 4,
    unmatched_stale: 5,
  },
  subsystems: {
    storage_ok: true,
    monarch_configured: true,
    llm_configured: false,
    sync_available: false,
  },
};

const sampleDoctor: DoctorResponse = {
  offline: true,
  timeout: "10s",
  healthy: true,
  checks: [
    {
      group: "core",
      key: "storage",
      name: "Storage",
      status: "ok",
      detail: "SQLite OK (12 cached items)",
      duration_ms: 0,
    },
    {
      group: "providers",
      key: "costco",
      name: "Costco",
      status: "warn",
      detail: "Session expires soon",
      fix: "Run itemize connect costco",
      duration_ms: 14,
    },
    {
      group: "providers",
      key: "target",
      name: "Target",
      status: "skip",
      detail: "Not configured",
      duration_ms: 1250,
    },
  ],
  summary: { ok: 1, warn: 1, failed: 0, skipped: 1 },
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

describe("App Health view", () => {
  it("loads /api/status and offline /api/doctor on mount without Authorization and renders dashboard", async () => {
    let resolveStatus!: (res: Response) => void;
    let resolveDoctor!: (res: Response) => void;
    const statusPending = new Promise<Response>((resolve) => {
      resolveStatus = resolve;
    });
    const doctorPending = new Promise<Response>((resolve) => {
      resolveDoctor = resolve;
    });
    const fetchMock = vi.fn((url: string) => {
      if (url === "/api/status") return statusPending;
      if (url === "/api/doctor") return doctorPending;
      throw new Error(`unexpected fetch URL: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountApp();
    expect(container.textContent).toContain("Loading…");
    expect(findButton(container, "Clear token")).toBeUndefined();

    resolveStatus(jsonResponse(sampleStatus));
    resolveDoctor(jsonResponse(sampleDoctor));

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).not.toContain("Loading…");
      expect(container.querySelector("pre")).toBeNull();
      expect(container.textContent).toContain("Subsystems");
      expect(container.textContent).toContain("Storage");
      expect(container.textContent).toContain("Ready");
      expect(container.textContent).toContain("Not configured");
      expect(container.textContent).toContain("Last 30 days");
      expect(container.textContent).toContain("Healthy");
      expect(container.textContent).toContain("Offline · 10s");
      expect(container.textContent).toContain("Core");
      expect(container.textContent).toContain("Providers");
      expect(container.textContent).toContain("SQLite OK (12 cached items)");
      expect(container.textContent).toContain("<1 ms");
      expect(container.textContent).toContain("14 ms");
      expect(container.textContent).toContain("1.25 s");
      expect(container.textContent).toContain("Fix: Run itemize connect costco");
      expect(container.textContent).toContain("costco");
      expect(container.textContent).toContain("walmart");
      expect(container.textContent).toContain("dry-run");
    });

    // Never sends offline=false on mount, and never sends Authorization on default loopback.
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(fetchMock).toHaveBeenCalledWith("/api/status", {
      headers: { Accept: "application/json" },
    });
    expect(fetchMock).toHaveBeenCalledWith("/api/doctor", {
      headers: { Accept: "application/json" },
    });
  });

  it("renders degraded HTTP 200 with healthy: false and fix hints without crashing", async () => {
    const unhealthyDoctor: DoctorResponse = {
      offline: true,
      timeout: "10s",
      healthy: false,
      checks: [
        {
          group: "core",
          key: "monarch",
          name: "Monarch",
          status: "fail",
          detail: "Monarch credentials missing",
          fix: "Run itemize connect monarch",
          duration_ms: 2,
        },
      ],
      summary: { ok: 0, warn: 0, failed: 1, skipped: 0 },
    };
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/status") return Promise.resolve(jsonResponse(sampleStatus));
        if (url === "/api/doctor") return Promise.resolve(jsonResponse(unhealthyDoctor));
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Issues detected");
      expect(container.textContent).toContain("Fail");
      expect(container.textContent).toContain("Monarch credentials missing");
      expect(container.textContent).toContain("Fix: Run itemize connect monarch");
      expect(container.querySelector('[role="alert"]')).toBeNull();
    });
  });

  it("degrades gracefully on HTTP 503 from /api/doctor while keeping /api/status visible", async () => {
    const emptyStatus: StatusResponse = {
      ...sampleStatus,
      days: 0,
      last_runs: [],
      counts: { pending: 0, provisional: 0, failed: 0, unmatched_open: 0, unmatched_stale: 0 },
    };
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/status") return Promise.resolve(jsonResponse(emptyStatus));
        if (url === "/api/doctor") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeServiceUnavailable, message: "doctor diagnostics are not configured" },
              503,
              "Service Unavailable",
            ),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Subsystems");
      expect(container.textContent).toContain("All time");
      expect(container.textContent).toContain("No sync runs recorded yet.");
      const notice = container.querySelector('[role="status"]');
      expect(notice?.textContent).toContain(
        "Diagnostics unavailable: doctor diagnostics are not configured",
      );
      expect(container.querySelector('[role="alert"]')).toBeNull();
    });
  });

  it("runs GET /api/doctor?offline=false when clicking Run live check, handles loading and errors", async () => {
    let resolveLive!: (res: Response) => void;
    const livePending = new Promise<Response>((resolve) => {
      resolveLive = resolve;
    });
    let liveCalls = 0;
    const fetchMock = vi.fn((url: string) => {
      if (url === "/api/status") return Promise.resolve(jsonResponse(sampleStatus));
      if (url === "/api/doctor") return Promise.resolve(jsonResponse(sampleDoctor));
      if (url === "/api/doctor?offline=false") {
        liveCalls++;
        if (liveCalls === 1) return livePending;
        return Promise.resolve(
          jsonResponse(
            { code: "internal_error", message: "upstream probe failed" },
            500,
            "Internal Server Error",
          ),
        );
      }
      throw new Error(`unexpected fetch URL: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountApp();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Offline · 10s");
      expect(findButton(container, "Run live check")).toBeDefined();
    });

    const liveBtn = findButton(container, "Run live check");
    liveBtn?.click();
    flush();

    // Button disables and enters loading state while live probe is in flight.
    const busyBtn = findButton(container, "Running live check…");
    expect(busyBtn?.disabled).toBe(true);
    expect(busyBtn?.getAttribute("aria-busy")).toBe("true");
    busyBtn?.click();
    expect(liveCalls).toBe(1);

    resolveLive(
      jsonResponse({
        ...sampleDoctor,
        offline: false,
        checks: [
          {
            group: "core",
            key: "storage",
            name: "Storage",
            status: "ok",
            detail: "Live SQLite check OK",
            duration_ms: 8,
          },
        ],
        summary: { ok: 1, warn: 0, failed: 0, skipped: 0 },
      } satisfies DoctorResponse),
    );

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Live · 10s");
      expect(container.textContent).toContain("Live SQLite check OK");
      expect(findButton(container, "Run live check")?.disabled).toBe(false);
    });

    // Subsequent failed live check reports inline error without hiding status or prior checks.
    findButton(container, "Run live check")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      const alert = container.querySelector('[role="alert"]');
      expect(alert?.textContent).toContain("Live check failed: upstream probe failed");
      expect(container.textContent).toContain("Subsystems");
      expect(container.textContent).toContain("Live SQLite check OK");
      expect(findButton(container, "Run live check")?.disabled).toBe(false);
    });
  });

  it("transitions to token prompt if Run live check receives 401 unauthorized", async () => {
    const savedToken = "rotated-token-0123456789abcdef01";
    window.sessionStorage.setItem("itemize.apiToken", savedToken);
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/status") return Promise.resolve(jsonResponse(sampleStatus));
        if (url === "/api/doctor") return Promise.resolve(jsonResponse(sampleDoctor));
        if (url === "/api/doctor?offline=false") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeUnauthorized, message: "authentication required" },
              401,
              "Unauthorized",
            ),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp();

    await vi.waitFor(() => {
      flush();
      expect(findButton(container, "Run live check")).toBeDefined();
    });

    findButton(container, "Run live check")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("Invalid API token");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
      expect(findButton(container, "Clear token")).toBeUndefined();
    });
  });

  it("renders error alert on /api/status failure and retries when clicking Retry", async () => {
    let statusAttempts = 0;
    const fetchMock = vi.fn((url: string) => {
      if (url === "/api/status") {
        statusAttempts++;
        if (statusAttempts === 1) {
          return Promise.resolve(
            jsonResponse(
              { code: "internal_error", message: "storage failed" },
              500,
              "Internal Server Error",
            ),
          );
        }
        return Promise.resolve(jsonResponse(sampleStatus));
      }
      if (url === "/api/doctor") return Promise.resolve(jsonResponse(sampleDoctor));
      throw new Error(`unexpected fetch URL: ${url}`);
    });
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
      expect(statusAttempts).toBe(2);
      expect(container.textContent).toContain("Subsystems");
      expect(container.textContent).toContain("Diagnostics");
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.textContent).not.toContain("Loading…");
    });
  });

  it("handles 401 prompt, client validation, wrong token rejection, valid token unlock, and Clear token", async () => {
    const localSetItem = vi.fn();
    vi.stubGlobal("localStorage", { setItem: localSetItem });
    const validToken = "valid-token-0123456789abcdef0123";
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      const headers = init?.headers as Record<string, string> | undefined;
      if (headers?.Authorization === `Bearer ${validToken}`) {
        if (url === "/api/status") return Promise.resolve(jsonResponse(sampleStatus));
        if (url === "/api/doctor") return Promise.resolve(jsonResponse(sampleDoctor));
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
      expect(findButton(container, "Clear token")).toBeUndefined();
    });
    const callsAfterInitial401 = fetchMock.mock.calls.length;

    // 2. Empty and embedded-whitespace inputs are rejected client-side without calling fetch.
    submitToken(container, "   ");
    expect(container.querySelector('[role="alert"]')?.textContent).toContain("Enter an API token.");
    expect(fetchMock.mock.calls.length).toBe(callsAfterInitial401);

    submitToken(container, "has space");
    expect(container.querySelector('[role="alert"]')?.textContent).toContain(
      "API token cannot contain whitespace.",
    );
    expect(fetchMock.mock.calls.length).toBe(callsAfterInitial401);
    expect(window.sessionStorage.length).toBe(0);

    // 3. Wrong token submits, gets 401, clears sessionStorage, and shows invalid-token alert.
    submitToken(container, "wrong-token");
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("Invalid API token");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
      expect(findButton(container, "Clear token")).toBeUndefined();
    });

    // 4. Valid token (with outer whitespace) trims, persists to sessionStorage only, and unlocks Health view.
    submitToken(container, `  ${validToken}  `);
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Subsystems");
      expect(container.textContent).toContain("Diagnostics");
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
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(findButton(container, "Clear token")).toBeUndefined();
    });
  });

  it("preserves access on reload when a valid token is already in sessionStorage", async () => {
    const savedToken = "persisted-tab-token-0123456789ab";
    window.sessionStorage.setItem("itemize.apiToken", savedToken);
    const fetchMock = vi.fn((url: string) => {
      if (url === "/api/status") return Promise.resolve(jsonResponse(sampleStatus));
      if (url === "/api/doctor") return Promise.resolve(jsonResponse(sampleDoctor));
      throw new Error(`unexpected fetch URL: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountApp();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Subsystems");
      expect(container.textContent).toContain("Diagnostics");
      expect(container.querySelector("form")).toBeNull();
      expect(findButton(container, "Clear token")).toBeDefined();
    });
    expect(fetchMock).toHaveBeenCalledWith("/api/status", {
      headers: {
        Accept: "application/json",
        Authorization: `Bearer ${savedToken}`,
      },
    });
    expect(fetchMock).toHaveBeenCalledWith("/api/doctor", {
      headers: {
        Accept: "application/json",
        Authorization: `Bearer ${savedToken}`,
      },
    });
  });

  it("does not prompt for API token or clear sessionStorage on 502 monarch_auth_failed", async () => {
    const savedToken = "persisted-tab-token-0123456789ab";
    window.sessionStorage.setItem("itemize.apiToken", savedToken);
    let cleared = false;
    const fetchMock = vi.fn((url: string) => {
      if (cleared) {
        return Promise.resolve(
          jsonResponse(
            { code: ErrCodeUnauthorized, message: "authentication required" },
            401,
            "Unauthorized",
          ),
        );
      }
      if (url === "/api/status") {
        return Promise.resolve(
          jsonResponse(
            { code: ErrCodeMonarchAuthFailed, message: "Monarch session expired" },
            502,
            "Bad Gateway",
          ),
        );
      }
      return Promise.resolve(jsonResponse(sampleDoctor));
    });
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
    expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(savedToken);

    cleared = true;
    findButton(container, "Clear token")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(findButton(container, "Clear token")).toBeUndefined();
    });
  });
});
