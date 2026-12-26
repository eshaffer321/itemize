import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "../../App";
import { clearStoredToken } from "../../api";
import { navigate } from "../../router";
import {
  type ClearUnmatchedResponse,
  type DismissUnmatchedResponse,
  ErrCodeMonarchAuthFailed,
  ErrCodeServiceUnavailable,
  ErrCodeUnauthorized,
  ErrCodeUnmatchedNotOpen,
  type UnmatchedListResponse,
} from "../../types.generated";
import { clearUnmatched, dismissUnmatched, listUnmatched } from "./api";

let dispose: (() => void) | undefined;

const sampleOpenResponse: UnmatchedListResponse = {
  stale_only: false,
  include_all: false,
  summary: {
    total: 2,
    open: 2,
    pending: 1,
    stale: 1,
    dismissed: 3,
    resolved: 4,
  },
  orders: [
    {
      order_id: "homedepot-refund:WN123456",
      provider: "homedepot",
      target: "Home Depot",
      state: "open",
      status: "stale",
      stale: true,
      age_days: 9,
      order_date: "2026-12-17",
      order_total: 42.5,
      expected_amount: 42.5,
      item_count: 2,
      items_summary: "Paint brush, roller",
      attempt_count: 3,
      first_seen_at: "2026-12-18T12:00:00Z",
      last_seen_at: "2026-12-25T15:00:00Z",
      reason: "no matching transaction found",
      detail: "closest txn -$45.00 (+2d) · [Paint brush, roller]",
      diagnostics: { closest_amount: -45, candidates: 1 },
      retry_command: "itemize homedepot -days 11",
    },
    {
      order_id: "AMZ-WIFE-2",
      provider: "amazon",
      account: "wife",
      target: "Amazon (wife)",
      state: "open",
      status: "pending",
      stale: false,
      age_days: 2,
      order_date: "2026-12-24",
      order_total: 19.99,
      expected_amount: 21.49,
      item_count: 1,
      attempt_count: 1,
      reason: "payment pending",
    },
  ],
  suggested_retries: [
    {
      provider: "walmart",
      lookback_days: 12,
      command: "itemize walmart -days 12",
    },
    {
      provider: "amazon",
      account: "wife",
      lookback_days: 10,
      command: "itemize amazon -account wife -days 10",
    },
  ],
};

const sampleDismissedResponse: UnmatchedListResponse = {
  stale_only: false,
  include_all: false,
  summary: {
    total: 1,
    open: 0,
    pending: 0,
    stale: 0,
    dismissed: 1,
    resolved: 0,
  },
  orders: [
    {
      order_id: "CST-DISM-1",
      provider: "costco",
      target: "Costco",
      state: "dismissed",
      status: "dismissed",
      stale: false,
      age_days: 14,
      order_date: "2026-12-12",
      order_total: 88.0,
      expected_amount: 88.0,
      item_count: 1,
      attempt_count: 2,
      dismissed_reason: "paid on unlinked card",
    },
  ],
  suggested_retries: [],
};

const sampleEmptyResponse: UnmatchedListResponse = {
  stale_only: false,
  include_all: false,
  summary: {
    total: 0,
    open: 0,
    pending: 0,
    stale: 0,
    dismissed: 0,
    resolved: 0,
  },
  orders: [],
  suggested_retries: [],
};

function jsonResponse(body: unknown, status = 200, statusText = "OK"): Response {
  return new Response(JSON.stringify(body), {
    status,
    statusText,
    headers: { "Content-Type": "application/json" },
  });
}

function mountUnmatched(): HTMLDivElement {
  navigate("/unmatched", { replace: true });
  flush();
  const container = document.createElement("div");
  document.body.append(container);
  dispose = render(() => <App />, container);
  flush();
  return container;
}

function findButton(container: ParentNode, text: string): HTMLButtonElement | undefined {
  return Array.from(container.querySelectorAll("button")).find(
    (b) => b.textContent?.trim() === text,
  );
}

function setInputValue(el: HTMLInputElement | HTMLTextAreaElement, value: string): void {
  el.value = value;
  el.dispatchEvent(new Event("input", { bubbles: true }));
  flush();
}

function submitToken(container: HTMLElement, value: string): void {
  const input = container.querySelector<HTMLInputElement>('input[name="api_token"]');
  const form = container.querySelector<HTMLFormElement>("form");
  expect(input).not.toBeNull();
  expect(form).not.toBeNull();
  if (!input || !form) return;
  setInputValue(input, value);
  form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
  flush();
}

afterEach(() => {
  dispose?.();
  dispose = undefined;
  document.body.replaceChildren();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  clearStoredToken();
  window.sessionStorage.clear();
  navigate("/", { replace: true });
  flush();
});

describe("unmatched api helpers", () => {
  it("encodes query params, percent-encodes order IDs, and distinguishes older_than_days 0 vs omitted", async () => {
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (url.startsWith("/api/unmatched?")) {
        return Promise.resolve(jsonResponse(sampleEmptyResponse));
      }
      if (url.endsWith("/dismiss")) {
        return Promise.resolve(
          jsonResponse({
            order_id: "homedepot-refund:WN123456",
            reason: "store credit",
            dismissed: true,
          } satisfies DismissUnmatchedResponse),
        );
      }
      if (url === "/api/unmatched/clear") {
        const parsed = JSON.parse(String(init?.body ?? "{}")) as {
          older_than_days?: number;
          provider?: string;
          reason?: string;
        };
        return Promise.resolve(
          jsonResponse({
            older_than_days: parsed.older_than_days ?? 5,
            provider: parsed.provider,
            reason: parsed.reason ?? "cleared via API",
            dismissed_count: 1,
          } satisfies ClearUnmatchedResponse),
        );
      }
      throw new Error(`unexpected fetch URL: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const controller = new AbortController();
    await listUnmatched(
      { state: "open", provider: " amazon:wife ", stale: true, limit: 50 },
      controller.signal,
    );
    expect(fetchMock).toHaveBeenNthCalledWith(
      1,
      "/api/unmatched?state=open&provider=amazon%3Awife&stale=true&limit=50",
      {
        headers: { Accept: "application/json" },
        signal: controller.signal,
      },
    );

    await dismissUnmatched("homedepot-refund:WN123456", "  store credit  ");
    expect(fetchMock).toHaveBeenNthCalledWith(
      2,
      "/api/unmatched/homedepot-refund%3AWN123456/dismiss",
      {
        method: "POST",
        headers: { Accept: "application/json", "Content-Type": "application/json" },
        body: JSON.stringify({ reason: "store credit" }),
      },
    );

    await clearUnmatched({ older_than_days: 0, provider: " ", reason: "   " });
    expect(fetchMock).toHaveBeenNthCalledWith(3, "/api/unmatched/clear", {
      method: "POST",
      headers: { Accept: "application/json", "Content-Type": "application/json" },
      body: '{"older_than_days":0}',
    });

    await clearUnmatched({});
    expect(fetchMock).toHaveBeenNthCalledWith(4, "/api/unmatched/clear", {
      method: "POST",
      headers: { Accept: "application/json", "Content-Type": "application/json" },
      body: "{}",
    });
  });
});

describe("UnmatchedView", () => {
  it("renders nav link, summary pills, suggested retry links, diagnostics, and empty state", async () => {
    let resolveInitial!: (res: Response) => void;
    const initialPending = new Promise<Response>((resolve) => {
      resolveInitial = resolve;
    });
    const fetchMock = vi.fn((url: string) => {
      if (url === "/api/unmatched") return initialPending;
      if (url === "/api/unmatched?state=resolved") {
        return Promise.resolve(jsonResponse(sampleEmptyResponse));
      }
      throw new Error(`unexpected fetch URL: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountUnmatched();
    expect(container.textContent).toContain("Loading…");
    const unmatchedNav = container.querySelector('nav[aria-label="Primary"] a[href="/unmatched"]');
    expect(unmatchedNav?.textContent).toBe("Unmatched");
    expect(unmatchedNav?.getAttribute("aria-current")).toBe("page");

    resolveInitial(jsonResponse(sampleOpenResponse));

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).not.toContain("Loading…");
      expect(container.textContent).toContain("Unmatched Orders");
      expect(container.textContent).toContain("homedepot-refund:WN123456");
      expect(container.textContent).toContain("AMZ-WIFE-2");
      expect(container.textContent).toContain("$42.50");
      expect(container.textContent).toContain("Expected $21.49");
    });

    // Verify all 5 summary pills.
    const pillPairs = Array.from(container.querySelectorAll(".unmatched-pill")).map((pill) => [
      pill.querySelector("dt")?.textContent,
      pill.querySelector("dd")?.textContent,
    ]);
    expect(pillPairs).toEqual([
      ["Open", "2"],
      ["Pending <=5d", "1"],
      ["Stale >5d", "1"],
      ["Dismissed", "3"],
      ["Resolved", "4"],
    ]);

    // Verify suggested retries deep-link to /sync?provider=...&days=...
    const retryLinks = Array.from(container.querySelectorAll(".unmatched-retries a"));
    expect(retryLinks).toHaveLength(2);
    expect(retryLinks[0]?.getAttribute("href")).toBe("/sync?provider=walmart&days=12");
    expect(retryLinks[1]?.getAttribute("href")).toBe("/sync?provider=amazon&account=wife&days=10");
    expect(container.textContent).toContain("itemize walmart -days 12");
    expect(container.textContent).toContain("itemize amazon -account wife -days 10");

    // Expand row details to verify diagnostics JSON renders safely as text.
    const firstRow = container.querySelector(".unmatched-row");
    expect(firstRow).not.toBeNull();
    findButton(firstRow as HTMLElement, "Details")?.click();
    flush();
    expect(firstRow?.querySelector("pre")?.textContent).toContain('"closest_amount": -45');
    expect(firstRow?.textContent).toContain("itemize homedepot -days 11");

    // Switching to resolved with empty response renders the empty state cleanly.
    const stateSelect = container.querySelector<HTMLSelectElement>("#unmatched-state");
    expect(stateSelect).not.toBeNull();
    if (stateSelect) {
      stateSelect.value = "resolved";
      stateSelect.dispatchEvent(new Event("change", { bubbles: true }));
      flush();
    }

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("No unmatched orders match the current filters.");
    });
  });

  it("applies state, provider, stale, and all filters coherently without invalid stale combinations", async () => {
    const fetchMock = vi.fn((url: string) => {
      if (url === "/api/unmatched?state=dismissed") {
        return Promise.resolve(jsonResponse(sampleDismissedResponse));
      }
      return Promise.resolve(jsonResponse(sampleOpenResponse));
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountUnmatched();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("#unmatched-state")).not.toBeNull();
    });

    // Apply provider:account filter on submit.
    const providerInput = container.querySelector<HTMLInputElement>("#unmatched-provider");
    const filterForm = container.querySelector<HTMLFormElement>("form.unmatched-filters");
    expect(providerInput).not.toBeNull();
    expect(filterForm).not.toBeNull();
    if (providerInput && filterForm) {
      setInputValue(providerInput, "amazon:wife");
      filterForm.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
      flush();
    }

    await vi.waitFor(() => {
      flush();
      expect(fetchMock).toHaveBeenCalledWith(
        "/api/unmatched?provider=amazon%3Awife",
        expect.objectContaining({ headers: { Accept: "application/json" } }),
      );
    });

    // Toggle All states -> sends all=true&provider=amazon%3Awife.
    const allToggle = container.querySelector<HTMLInputElement>("#unmatched-all");
    expect(allToggle).not.toBeNull();
    if (allToggle) {
      allToggle.checked = true;
      allToggle.dispatchEvent(new Event("change", { bubbles: true }));
      flush();
    }

    await vi.waitFor(() => {
      flush();
      expect(fetchMock).toHaveBeenCalledWith(
        "/api/unmatched?provider=amazon%3Awife&all=true",
        expect.objectContaining({ headers: { Accept: "application/json" } }),
      );
    });

    // Checking Stale only while All states is checked clears All and sends stale=true without all=true.
    const staleCheckbox = container.querySelector<HTMLInputElement>("#unmatched-stale");
    expect(staleCheckbox).not.toBeNull();
    if (staleCheckbox) {
      staleCheckbox.checked = true;
      staleCheckbox.dispatchEvent(new Event("change", { bubbles: true }));
      flush();
    }

    await vi.waitFor(() => {
      flush();
      expect(allToggle?.checked).toBe(false);
      expect(fetchMock).toHaveBeenCalledWith(
        "/api/unmatched?provider=amazon%3Awife&stale=true",
        expect.objectContaining({ headers: { Accept: "application/json" } }),
      );
      expect(findButton(container, "Clear provider")?.disabled).toBe(false);
    });

    // Clear provider resets filter and keeps stale=true.
    findButton(container, "Clear provider")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(fetchMock).toHaveBeenCalledWith(
        "/api/unmatched?stale=true",
        expect.objectContaining({ headers: { Accept: "application/json" } }),
      );
    });

    // Switching state to dismissed clears stale and renders dismissed row metadata.
    const stateSelect = container.querySelector<HTMLSelectElement>("#unmatched-state");
    if (stateSelect) {
      stateSelect.value = "dismissed";
      stateSelect.dispatchEvent(new Event("change", { bubbles: true }));
      flush();
    }

    await vi.waitFor(() => {
      flush();
      expect(staleCheckbox?.checked).toBe(false);
      expect(container.textContent).toContain("CST-DISM-1");
      expect(container.textContent).toContain("Dismissed reason: paid on unlinked card");
    });
  });

  it("aborts superseded filter requests and discards stale responses arriving out of order", async () => {
    const signals: Array<{ url: string; signal: AbortSignal }> = [];
    let resolveSlow!: (res: Response) => void;
    let resolveFast!: (res: Response) => void;
    const slowPromise = new Promise<Response>((resolve) => {
      resolveSlow = resolve;
    });
    const fastPromise = new Promise<Response>((resolve) => {
      resolveFast = resolve;
    });

    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (init?.signal) {
        signals.push({ url, signal: init.signal });
      }
      if (url === "/api/unmatched") {
        return Promise.resolve(jsonResponse(sampleOpenResponse));
      }
      if (url === "/api/unmatched?state=dismissed") {
        return slowPromise;
      }
      if (url === "/api/unmatched?state=resolved") {
        return fastPromise;
      }
      throw new Error(`unexpected fetch URL: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountUnmatched();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("#unmatched-state")).not.toBeNull();
    });

    const stateSelect = container.querySelector<HTMLSelectElement>("#unmatched-state");
    expect(stateSelect).not.toBeNull();
    if (!stateSelect) return;

    // Request A (slow): dismissed.
    stateSelect.value = "dismissed";
    stateSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    // Request B (fast): resolved — supersedes Request A.
    stateSelect.value = "resolved";
    stateSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    const slowSignal = signals.find((s) => s.url === "/api/unmatched?state=dismissed")?.signal;
    const fastSignal = signals.find((s) => s.url === "/api/unmatched?state=resolved")?.signal;
    expect(slowSignal?.aborted).toBe(true);
    expect(fastSignal?.aborted).toBe(false);

    // Resolve B first.
    resolveFast(
      jsonResponse({
        ...sampleEmptyResponse,
        orders: [
          {
            order_id: "RESOLVED-FAST",
            provider: "target",
            target: "Target",
            state: "resolved",
            status: "resolved",
            stale: false,
            age_days: 3,
            order_total: 15,
            expected_amount: 15,
            item_count: 1,
            attempt_count: 1,
            resolved_transaction_id: "txn-99",
          },
        ],
        summary: { total: 1, open: 0, pending: 0, stale: 0, dismissed: 0, resolved: 1 },
      } satisfies UnmatchedListResponse),
    );

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("RESOLVED-FAST");
      expect(container.textContent).toContain("Matched transaction: txn-99");
    });

    // Now resolve superseded A (ignoring abort) — must NOT overwrite B's DOM.
    resolveSlow(jsonResponse(sampleDismissedResponse));

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("RESOLVED-FAST");
      expect(container.textContent).not.toContain("CST-DISM-1");
    });
  });

  it("percent-encodes order IDs on inline dismiss and refreshes list on success", async () => {
    let listCalls = 0;
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (url === "/api/unmatched") {
        listCalls++;
        if (listCalls === 1) return Promise.resolve(jsonResponse(sampleOpenResponse));
        return Promise.resolve(
          jsonResponse({
            ...sampleOpenResponse,
            orders: sampleOpenResponse.orders.slice(1),
            summary: { ...sampleOpenResponse.summary, total: 1, open: 1, stale: 0, dismissed: 4 },
            suggested_retries: [],
          } satisfies UnmatchedListResponse),
        );
      }
      if (url === "/api/unmatched/homedepot-refund%3AWN123456/dismiss") {
        expect(init?.method).toBe("POST");
        expect(init?.body).toBe(JSON.stringify({ reason: "store credit refund" }));
        return Promise.resolve(
          jsonResponse({
            order_id: "homedepot-refund:WN123456",
            reason: "store credit refund",
            dismissed: true,
          } satisfies DismissUnmatchedResponse),
        );
      }
      throw new Error(`unexpected fetch URL: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountUnmatched();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("homedepot-refund:WN123456");
    });

    const firstRow = container.querySelector(".unmatched-row");
    expect(firstRow).not.toBeNull();
    findButton(firstRow as HTMLElement, "Dismiss")?.click();
    flush();

    const reasonInput = firstRow?.querySelector<HTMLTextAreaElement>("textarea");
    expect(reasonInput).not.toBeNull();
    if (reasonInput) {
      setInputValue(reasonInput, "  store credit refund  ");
    }

    const dismissForm = firstRow?.querySelector<HTMLFormElement>("form.unmatched-dismiss-form");
    dismissForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(listCalls).toBe(2);
      expect(container.querySelector('[role="status"]')?.textContent).toContain(
        "Dismissed order homedepot-refund:WN123456.",
      );
      const listText = container.querySelector(".unmatched-list")?.textContent ?? "";
      expect(listText).not.toContain("homedepot-refund:WN123456");
      expect(listText).toContain("AMZ-WIFE-2");
    });
  });

  it("refreshes state and keeps error visible on 409 unmatched_not_open during dismiss", async () => {
    let listCalls = 0;
    const fetchMock = vi.fn((url: string) => {
      if (url === "/api/unmatched") {
        listCalls++;
        if (listCalls === 1) return Promise.resolve(jsonResponse(sampleOpenResponse));
        return Promise.resolve(
          jsonResponse({
            ...sampleOpenResponse,
            orders: sampleOpenResponse.orders.slice(1),
            summary: { ...sampleOpenResponse.summary, total: 1, open: 1, stale: 0, resolved: 5 },
            suggested_retries: [],
          } satisfies UnmatchedListResponse),
        );
      }
      if (url === "/api/unmatched/homedepot-refund%3AWN123456/dismiss") {
        return Promise.resolve(
          jsonResponse(
            {
              code: ErrCodeUnmatchedNotOpen,
              message:
                'unmatched order is not open: order "homedepot-refund:WN123456" is already resolved',
            },
            409,
            "Conflict",
          ),
        );
      }
      throw new Error(`unexpected fetch URL: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountUnmatched();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("homedepot-refund:WN123456");
    });

    const firstRow = container.querySelector(".unmatched-row");
    findButton(firstRow as HTMLElement, "Dismiss")?.click();
    flush();

    const dismissForm = firstRow?.querySelector<HTMLFormElement>("form.unmatched-dismiss-form");
    dismissForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(listCalls).toBe(2);
      const listText = container.querySelector(".unmatched-list")?.textContent ?? "";
      expect(listText).not.toContain("homedepot-refund:WN123456");
      expect(listText).toContain("AMZ-WIFE-2");
      const alert = container.querySelector('[role="alert"]');
      expect(alert?.textContent).toContain("already resolved");
    });
  });

  it("sends explicit older_than_days 5 for Clear Stale and explicit 0 for Clear All with inline confirm", async () => {
    const clearBodies: Array<Record<string, unknown>> = [];
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (url === "/api/unmatched") {
        return Promise.resolve(jsonResponse(sampleOpenResponse));
      }
      if (url === "/api/unmatched/clear") {
        const parsed = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
        clearBodies.push(parsed);
        return Promise.resolve(
          jsonResponse({
            older_than_days: Number(parsed.older_than_days),
            reason: String(parsed.reason ?? "cleared via API"),
            dismissed_count: parsed.older_than_days === 0 ? 2 : 1,
          } satisfies ClearUnmatchedResponse),
        );
      }
      throw new Error(`unexpected fetch URL: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountUnmatched();

    await vi.waitFor(() => {
      flush();
      expect(findButton(container, "Clear Stale (>5d)")).toBeDefined();
    });

    // Open Clear Stale confirm, cancel first — no POST sent.
    findButton(container, "Clear Stale (>5d)")?.click();
    flush();
    expect(container.textContent).toContain("older than 5 days");
    findButton(container, "Cancel")?.click();
    flush();
    expect(clearBodies).toHaveLength(0);

    // Confirm Clear Stale -> sends {"older_than_days":5}.
    findButton(container, "Clear Stale (>5d)")?.click();
    flush();
    findButton(container, "Confirm Clear Stale")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(clearBodies).toHaveLength(1);
      expect(clearBodies[0]).toEqual({ older_than_days: 5 });
      expect(container.querySelector('[role="status"]')?.textContent).toContain(
        "Dismissed 1 unmatched order (older than 5d).",
      );
    });

    // Confirm Clear All with optional reason -> sends explicit {"older_than_days":0,"reason":"bulk cleanup"}.
    findButton(container, "Clear All")?.click();
    flush();
    expect(container.textContent).toContain("Dismiss all open unmatched orders");
    const reasonInput = container.querySelector<HTMLInputElement>("#unmatched-clear-reason");
    expect(reasonInput).not.toBeNull();
    if (reasonInput) {
      setInputValue(reasonInput, "bulk cleanup");
    }
    findButton(container, "Confirm Clear All")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(clearBodies).toHaveLength(2);
      expect(Object.hasOwn(clearBodies[1] ?? {}, "older_than_days")).toBe(true);
      expect(clearBodies[1]).toEqual({ older_than_days: 0, reason: "bulk cleanup" });
      expect(container.querySelector('[role="status"]')?.textContent).toContain(
        "Dismissed 2 unmatched orders (all open).",
      );
    });
  });

  it("renders unavailable notice on 503 and recovers on Retry", async () => {
    let attempts = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/unmatched") {
          attempts++;
          if (attempts === 1) {
            return Promise.resolve(
              jsonResponse(
                { code: ErrCodeServiceUnavailable, message: "storage is not configured" },
                503,
                "Service Unavailable",
              ),
            );
          }
          return Promise.resolve(jsonResponse(sampleOpenResponse));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountUnmatched();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.querySelector('[role="status"]')?.textContent).toContain(
        "Unmatched queue unavailable: storage is not configured",
      );
    });

    findButton(container, "Retry")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="status"]')).toBeNull();
      expect(container.textContent).toContain("homedepot-refund:WN123456");
    });
  });

  it("propagates 401 unauthorized to TokenPrompt on initial load and after filter action", async () => {
    const validToken = "valid-unmatched-token-0123456789";
    let failDismissedWith401 = true;
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        const headers = init?.headers as Record<string, string> | undefined;
        if (headers?.Authorization === `Bearer ${validToken}`) {
          if (url === "/api/unmatched") {
            return Promise.resolve(jsonResponse(sampleOpenResponse));
          }
          if (url === "/api/unmatched?state=dismissed" && !failDismissedWith401) {
            return Promise.resolve(jsonResponse(sampleDismissedResponse));
          }
        }
        return Promise.resolve(
          jsonResponse(
            { code: ErrCodeUnauthorized, message: "authentication required" },
            401,
            "Unauthorized",
          ),
        );
      }),
    );

    const container = mountUnmatched();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(container.querySelector('[role="alert"]')).toBeNull();
    });

    submitToken(container, validToken);

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("homedepot-refund:WN123456");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(validToken);
    });

    // Subsequent 401 on filter fetch clears token and propagates to <Errored> TokenPrompt.
    const stateSelect = container.querySelector<HTMLSelectElement>("#unmatched-state");
    if (stateSelect) {
      stateSelect.value = "dismissed";
      stateSelect.dispatchEvent(new Event("change", { bubbles: true }));
      flush();
    }

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("Invalid API token");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
    });

    failDismissedWith401 = false;
    submitToken(container, validToken);

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("homedepot-refund:WN123456");
      expect(container.querySelector('[role="alert"]')).toBeNull();
    });
  });

  it("does not clear sessionStorage token or wipe rows on 502 monarch_auth_failed", async () => {
    const savedToken = "keep-this-token-0123456789abcdef";
    window.sessionStorage.setItem("itemize.apiToken", savedToken);
    let failWith502 = true;
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/unmatched") {
          return Promise.resolve(jsonResponse(sampleOpenResponse));
        }
        if (url === "/api/unmatched?state=dismissed" && failWith502) {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeMonarchAuthFailed, message: "Monarch session expired" },
              502,
              "Bad Gateway",
            ),
          );
        }
        return Promise.resolve(jsonResponse(sampleDismissedResponse));
      }),
    );

    const container = mountUnmatched();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("homedepot-refund:WN123456");
    });

    const stateSelect = container.querySelector<HTMLSelectElement>("#unmatched-state");
    if (stateSelect) {
      stateSelect.value = "dismissed";
      stateSelect.dispatchEvent(new Event("change", { bubbles: true }));
      flush();
    }

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "Monarch session expired",
      );
      expect(container.querySelector("form input[name='api_token']")).toBeNull();
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(savedToken);
      expect(container.textContent).toContain("homedepot-refund:WN123456");
      expect(findButton(container, "Clear token")).toBeDefined();
    });

    failWith502 = false;
    findButton(container, "Refresh")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.textContent).toContain("CST-DISM-1");
    });
  });
});
