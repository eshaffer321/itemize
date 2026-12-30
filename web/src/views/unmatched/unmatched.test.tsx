import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "../../App";
import { clearStoredToken } from "../../api";
import { navigate } from "../../router";
import { routes } from "../../routes";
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

function trackedJsonResponse(
  body: unknown,
  status = 200,
  statusText = "OK",
): { response: Response; bodyParsed: Promise<void> } {
  const response = jsonResponse(body, status, statusText);
  const readJson = response.json.bind(response);
  let resolveParsed!: () => void;
  const bodyParsed = new Promise<void>((resolve) => {
    resolveParsed = resolve;
  });
  vi.spyOn(response, "json").mockImplementation(async () => {
    try {
      return await readJson();
    } finally {
      resolveParsed();
    }
  });
  return { response, bodyParsed };
}

function drainMacrotask(): Promise<void> {
  return new Promise<void>((resolve) => {
    const channel = new MessageChannel();
    channel.port1.onmessage = () => resolve();
    channel.port2.postMessage(null);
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

    // Verify all 5 summary queue bar segments.
    const pillPairs = Array.from(container.querySelectorAll(".unmatched-pill")).map((pill) => [
      pill.querySelector(".unmatched-seg-label")?.textContent,
      pill.querySelector(".unmatched-seg-value")?.textContent,
    ]);
    expect(pillPairs).toEqual([
      ["Open", "2"],
      ["Pending <=5d", "1"],
      ["Stale >5d", "1"],
      ["Dismissed", "3"],
      ["Resolved", "4"],
    ]);

    // Verify suggested retries link to the registered /sync route.
    const retryLinks = Array.from(container.querySelectorAll(".unmatched-retries a"));
    expect(retryLinks).toHaveLength(2);
    expect(retryLinks[0]?.getAttribute("href")).toBe("/sync?provider=walmart&days=12");
    expect(retryLinks[0]?.textContent).toContain("Retry sync (12d)");
    expect(retryLinks[1]?.getAttribute("href")).toBe("/sync?provider=amazon&account=wife&days=10");
    expect(retryLinks[1]?.textContent).toContain("Retry sync (10d)");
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

  it("omits suggested retry links when /sync route is not registered", async () => {
    vi.spyOn(routes, "some").mockReturnValue(false);
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/unmatched") {
          return Promise.resolve(jsonResponse(sampleOpenResponse));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountUnmatched();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelectorAll(".unmatched-retries a")).toHaveLength(0);
      expect(container.textContent).toContain("Retry lookback: 12d");
      expect(container.textContent).toContain("Retry lookback: 10d");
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
      expect(findButton(container, "Refresh")?.disabled).toBe(false);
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
      expect(findButton(container, "Refresh")?.disabled).toBe(false);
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
      expect(findButton(container, "Refresh")?.disabled).toBe(false);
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

    // During a GET refresh without an active mutation, filter inputs stay enabled
    // so rapid filter changes can supersede and abort the slow request.
    expect(stateSelect.disabled).toBe(false);
    expect(container.querySelector<HTMLInputElement>("#unmatched-provider")?.disabled).toBe(false);
    expect(container.querySelector<HTMLInputElement>("#unmatched-stale")?.disabled).toBe(false);
    expect(container.querySelector<HTMLInputElement>("#unmatched-all")?.disabled).toBe(false);
    expect(findButton(container, "Apply")?.disabled).toBe(true);
    expect(findButton(container, "Refresh")?.disabled).toBe(true);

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

    // Now resolve superseded A (ignoring abort) and wait until its body parsing
    // and continuation fully drain — must NOT overwrite B's DOM.
    const slowResp = trackedJsonResponse(sampleDismissedResponse);
    resolveSlow(slowResp.response);
    await slowResp.bodyParsed;
    await drainMacrotask();
    flush();

    const listText = container.querySelector(".unmatched-list")?.textContent ?? "";
    expect(listText).toContain("RESOLVED-FAST");
    expect(listText).not.toContain("CST-DISM-1");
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
      expect(stateSelect?.value).toBe("open");
    });

    failWith502 = false;
    findButton(container, "Refresh")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.textContent).toContain("homedepot-refund:WN123456");
      expect(findButton(container, "Refresh")?.disabled).toBe(false);
    });

    if (stateSelect) {
      stateSelect.value = "dismissed";
      stateSelect.dispatchEvent(new Event("change", { bubbles: true }));
      flush();
    }

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.textContent).toContain("CST-DISM-1");
    });
  });

  it("scopes bulk clear to canonical loaded provider and invalidates open forms on filter, refresh, or switch", async () => {
    const clearBodies: Array<Record<string, unknown>> = [];
    let wifeListCalls = 0;
    const baseWifeOrder = sampleOpenResponse.orders[1] as UnmatchedListResponse["orders"][number];
    const wifeResponse: UnmatchedListResponse = {
      ...sampleOpenResponse,
      provider: "amazon:wife",
      orders: [baseWifeOrder],
      summary: { total: 1, open: 1, pending: 1, stale: 0, dismissed: 0, resolved: 0 },
      suggested_retries: [],
    };
    const wifePostClearResponse: UnmatchedListResponse = {
      ...wifeResponse,
      orders: [{ ...baseWifeOrder, order_id: "AMZ-WIFE-POST-CLEAR" }],
    };
    const wifePostRefreshResponse: UnmatchedListResponse = {
      ...wifeResponse,
      orders: [{ ...baseWifeOrder, order_id: "AMZ-WIFE-POST-REFRESH" }],
    };
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (url === "/api/unmatched") {
        return Promise.resolve(jsonResponse(sampleOpenResponse));
      }
      if (url === "/api/unmatched?provider=amazon%3Awife") {
        wifeListCalls++;
        if (wifeListCalls <= 2) {
          return Promise.resolve(jsonResponse(wifeResponse));
        }
        if (wifeListCalls === 3) {
          return Promise.resolve(jsonResponse(wifePostClearResponse));
        }
        return Promise.resolve(jsonResponse(wifePostRefreshResponse));
      }
      if (url === "/api/unmatched?provider=walmart") {
        return Promise.resolve(
          jsonResponse(
            { code: "bad_request", message: "provider filter failed" },
            400,
            "Bad Request",
          ),
        );
      }
      if (url === "/api/unmatched/clear") {
        const parsed = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
        clearBodies.push(parsed);
        return Promise.resolve(
          jsonResponse({
            older_than_days: Number(parsed.older_than_days),
            provider: typeof parsed.provider === "string" ? parsed.provider : undefined,
            reason: "cleared via API",
            dismissed_count: 1,
          } satisfies ClearUnmatchedResponse),
        );
      }
      throw new Error(`unexpected fetch URL: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountUnmatched();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("#unmatched-provider")).not.toBeNull();
    });

    // Apply amazon:wife filter.
    const providerInput = container.querySelector<HTMLInputElement>("#unmatched-provider");
    const filterForm = container.querySelector<HTMLFormElement>("form.unmatched-filters");
    if (providerInput && filterForm) {
      setInputValue(providerInput, "amazon:wife");
      filterForm.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
      flush();
    }

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector(".unmatched-list")?.textContent).toContain("AMZ-WIFE-2");
      expect(container.querySelector(".unmatched-list")?.textContent).not.toContain(
        "homedepot-refund:WN123456",
      );
    });

    // Opening Clear All shows canonical provider; clicking Clear provider closes confirmation.
    findButton(container, "Clear All")?.click();
    flush();
    expect(container.querySelector('section[aria-label="Confirm clear"]')?.textContent).toContain(
      "for amazon:wife?",
    );
    findButton(container, "Clear provider")?.click();
    flush();
    expect(container.querySelector('section[aria-label="Confirm clear"]')).toBeNull();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector(".unmatched-list")?.textContent).toContain(
        "homedepot-refund:WN123456",
      );
    });

    // Re-filter to amazon:wife, open Clear All, then submit failing walmart filter.
    if (providerInput && filterForm) {
      setInputValue(providerInput, "amazon:wife");
      filterForm.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
      flush();
    }
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector(".unmatched-list")?.textContent).not.toContain(
        "homedepot-refund:WN123456",
      );
    });

    findButton(container, "Clear All")?.click();
    flush();
    expect(container.querySelector('section[aria-label="Confirm clear"]')?.textContent).toContain(
      "for amazon:wife?",
    );

    if (providerInput && filterForm) {
      setInputValue(providerInput, "walmart");
      filterForm.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
      flush();
    }

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('section[aria-label="Confirm clear"]')).toBeNull();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "provider filter failed",
      );
      expect(container.querySelector(".unmatched-list")?.textContent).toContain("AMZ-WIFE-2");
    });

    // Re-opening Clear Stale still scopes to canonical loadedData().provider ("amazon:wife"), not failed "walmart".
    findButton(container, "Clear Stale (>5d)")?.click();
    flush();
    expect(container.querySelector('section[aria-label="Confirm clear"]')?.textContent).toContain(
      "for amazon:wife?",
    );
    findButton(container, "Confirm Clear Stale")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(clearBodies).toEqual([{ older_than_days: 5, provider: "amazon:wife" }]);
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.querySelector('[role="status"]')?.textContent).toContain(
        "Dismissed 1 unmatched order (older than 5d for amazon:wife).",
      );
      expect(wifeListCalls).toBe(3);
      expect(container.querySelector(".unmatched-list")?.textContent).toContain(
        "AMZ-WIFE-POST-CLEAR",
      );
      expect(container.querySelector(".unmatched-list")?.textContent).not.toContain("AMZ-WIFE-2");
    });

    // Opening Dismiss closes Clear confirmation, and Refresh closes Dismiss form with cleared draft.
    findButton(container, "Clear All")?.click();
    flush();
    expect(container.querySelector('section[aria-label="Confirm clear"]')).not.toBeNull();
    const row = container.querySelector(".unmatched-row");
    findButton(row as HTMLElement, "Dismiss")?.click();
    flush();
    expect(container.querySelector('section[aria-label="Confirm clear"]')).toBeNull();
    const reasonBox = row?.querySelector<HTMLTextAreaElement>("textarea");
    if (reasonBox) setInputValue(reasonBox, "draft reason");
    findButton(container, "Refresh")?.click();
    flush();
    expect(container.querySelector("form.unmatched-dismiss-form")).toBeNull();

    await vi.waitFor(() => {
      flush();
      expect(findButton(container, "Refresh")?.disabled).toBe(false);
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(wifeListCalls).toBe(4);
      expect(container.querySelector(".unmatched-list")?.textContent).toContain(
        "AMZ-WIFE-POST-REFRESH",
      );
      expect(container.querySelector(".unmatched-list")?.textContent).not.toContain(
        "AMZ-WIFE-POST-CLEAR",
      );
    });
  });

  it("keeps committed filters and resyncs controls when filter fetches fail, including before dismiss", async () => {
    let openCalls = 0;
    const requestedUrls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        requestedUrls.push(url);
        if (url === "/api/unmatched") {
          openCalls++;
          if (openCalls === 1) {
            return Promise.resolve(jsonResponse(sampleOpenResponse));
          }
          return Promise.resolve(
            jsonResponse({
              ...sampleOpenResponse,
              orders: sampleOpenResponse.orders.slice(1),
              summary: { ...sampleOpenResponse.summary, total: 1, open: 1, stale: 0, dismissed: 4 },
              suggested_retries: [],
            } satisfies UnmatchedListResponse),
          );
        }
        if (
          url === "/api/unmatched?state=dismissed" ||
          url === "/api/unmatched?stale=true" ||
          url === "/api/unmatched?all=true"
        ) {
          return Promise.resolve(
            jsonResponse({ code: "bad_request", message: "filter request failed" }, 400),
          );
        }
        if (url === "/api/unmatched/homedepot-refund%3AWN123456/dismiss") {
          return Promise.resolve(
            jsonResponse({
              order_id: "homedepot-refund:WN123456",
              reason: "",
              dismissed: true,
            } satisfies DismissUnmatchedResponse),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountUnmatched();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("homedepot-refund:WN123456");
    });

    const stateSelect = container.querySelector<HTMLSelectElement>("#unmatched-state");
    const staleCheckbox = container.querySelector<HTMLInputElement>("#unmatched-stale");
    const allCheckbox = container.querySelector<HTMLInputElement>("#unmatched-all");
    expect(stateSelect).not.toBeNull();
    expect(staleCheckbox).not.toBeNull();
    expect(allCheckbox).not.toBeNull();
    if (!stateSelect || !staleCheckbox || !allCheckbox) return;

    // Failed state change resyncs select back to committed "open".
    stateSelect.value = "dismissed";
    stateSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "filter request failed",
      );
      expect(stateSelect.value).toBe("open");
    });

    // Failed stale toggle resyncs checkbox back to false.
    staleCheckbox.checked = true;
    staleCheckbox.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    await vi.waitFor(() => {
      flush();
      expect(staleCheckbox.checked).toBe(false);
      expect(stateSelect.value).toBe("open");
    });

    // Failed all toggle resyncs checkbox back to false and state select back to "open".
    allCheckbox.checked = true;
    allCheckbox.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    await vi.waitFor(() => {
      flush();
      expect(allCheckbox.checked).toBe(false);
      expect(stateSelect.value).toBe("open");
    });

    // Dismiss after failed filter changes refreshes using committed /api/unmatched (not failed filter).
    const firstRow = container.querySelector(".unmatched-row");
    findButton(firstRow as HTMLElement, "Dismiss")?.click();
    flush();
    firstRow
      ?.querySelector<HTMLFormElement>("form.unmatched-dismiss-form")
      ?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(openCalls).toBe(2);
      expect(requestedUrls.at(-1)).toBe("/api/unmatched");
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.querySelector('[role="status"]')?.textContent).toContain(
        "Dismissed order homedepot-refund:WN123456.",
      );
      const listText = container.querySelector(".unmatched-list")?.textContent ?? "";
      expect(listText).not.toContain("homedepot-refund:WN123456");
      expect(listText).toContain("AMZ-WIFE-2");
    });
  });

  it("replaces initial error panel cleanly on failed Retry without duplicate alerts and recovers on 200", async () => {
    let attempt = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/unmatched") {
          attempt++;
          if (attempt === 1) {
            return Promise.resolve(
              jsonResponse(
                { code: "internal_error", message: "db down" },
                500,
                "Internal Server Error",
              ),
            );
          }
          if (attempt === 2) {
            return Promise.resolve(
              jsonResponse(
                { code: ErrCodeMonarchAuthFailed, message: "Monarch session expired" },
                502,
                "Bad Gateway",
              ),
            );
          }
          if (attempt === 3) {
            return Promise.resolve(
              jsonResponse(
                { code: ErrCodeServiceUnavailable, message: "storage offline" },
                503,
                "Service Unavailable",
              ),
            );
          }
          if (attempt === 4) {
            return Promise.resolve(
              jsonResponse(
                { code: "internal_error", message: "still failing" },
                500,
                "Internal Server Error",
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
      const alerts = container.querySelectorAll('[role="alert"]');
      expect(alerts).toHaveLength(1);
      expect(alerts[0]?.textContent).toContain("db down");
    });

    findButton(container, "Retry")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      const alerts = container.querySelectorAll('[role="alert"]');
      expect(alerts).toHaveLength(1);
      expect(alerts[0]?.textContent).toContain("Monarch session expired");
      expect(container.textContent).not.toContain("db down");
    });

    findButton(container, "Retry")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelectorAll('[role="alert"]')).toHaveLength(0);
      const notices = container.querySelectorAll('[role="status"]');
      expect(notices).toHaveLength(1);
      expect(notices[0]?.textContent).toContain("storage offline");
    });

    findButton(container, "Retry")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelectorAll('[role="status"]')).toHaveLength(0);
      const alerts = container.querySelectorAll('[role="alert"]');
      expect(alerts).toHaveLength(1);
      expect(alerts[0]?.textContent).toContain("still failing");
    });

    findButton(container, "Retry")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelectorAll('[role="alert"]')).toHaveLength(0);
      expect(container.querySelectorAll('[role="status"]')).toHaveLength(0);
      expect(container.textContent).toContain("homedepot-refund:WN123456");
    });
  });

  it("handles 503 during filter fetch, dismiss, and clear by closing forms and showing unavailable notice", async () => {
    let mode: "ok" | "filter503" | "dismiss503" | "clear503" = "ok";
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/unmatched") {
          return Promise.resolve(jsonResponse(sampleOpenResponse));
        }
        if (url === "/api/unmatched?state=dismissed" && mode === "filter503") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeServiceUnavailable, message: "queue down for filter" },
              503,
              "Service Unavailable",
            ),
          );
        }
        if (url.endsWith("/dismiss") && mode === "dismiss503") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeServiceUnavailable, message: "queue down for dismiss" },
              503,
              "Service Unavailable",
            ),
          );
        }
        if (url === "/api/unmatched/clear" && mode === "clear503") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeServiceUnavailable, message: "queue down for clear" },
              503,
              "Service Unavailable",
            ),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountUnmatched();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("homedepot-refund:WN123456");
    });

    // 503 on filter fetch closes open forms and unmounts the list and bulk buttons.
    findButton(container, "Clear All")?.click();
    flush();
    expect(container.querySelector('section[aria-label="Confirm clear"]')).not.toBeNull();
    mode = "filter503";
    const stateSelect = container.querySelector<HTMLSelectElement>("#unmatched-state");
    if (stateSelect) {
      stateSelect.value = "dismissed";
      stateSelect.dispatchEvent(new Event("change", { bubbles: true }));
      flush();
    }
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('section[aria-label="Confirm clear"]')).toBeNull();
      expect(container.querySelector(".unmatched-list")).toBeNull();
      expect(findButton(container, "Clear Stale (>5d)")).toBeUndefined();
      expect(findButton(container, "Clear All")).toBeUndefined();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.querySelector('[role="status"]')?.textContent).toContain(
        "queue down for filter",
      );
    });

    // Recover, then 503 on dismiss.
    mode = "ok";
    navigate("/missing");
    flush();
    navigate("/unmatched");
    flush();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("homedepot-refund:WN123456");
    });
    mode = "dismiss503";
    const firstRow = container.querySelector(".unmatched-row");
    findButton(firstRow as HTMLElement, "Dismiss")?.click();
    flush();
    firstRow
      ?.querySelector<HTMLFormElement>("form.unmatched-dismiss-form")
      ?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("form.unmatched-dismiss-form")).toBeNull();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.querySelector('[role="status"]')?.textContent).toContain(
        "queue down for dismiss",
      );
    });

    // Recover, then 503 on clear.
    mode = "ok";
    findButton(container, "Retry")?.click();
    flush();
    await vi.waitFor(() => {
      flush();
      expect(findButton(container, "Clear All")).toBeDefined();
    });
    mode = "clear503";
    findButton(container, "Clear All")?.click();
    flush();
    findButton(container, "Confirm Clear All")?.click();
    flush();
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('section[aria-label="Confirm clear"]')).toBeNull();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.querySelector('[role="status"]')?.textContent).toContain(
        "queue down for clear",
      );
    });
  });

  it("propagates 401 unauthorized on dismiss and clear, clearing sessionStorage token", async () => {
    const token = "mutation-auth-token-0123456789ab";
    window.sessionStorage.setItem("itemize.apiToken", token);
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        const headers = init?.headers as Record<string, string> | undefined;
        if (url === "/api/unmatched" && headers?.Authorization === `Bearer ${token}`) {
          return Promise.resolve(jsonResponse(sampleOpenResponse));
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
      expect(container.textContent).toContain("homedepot-refund:WN123456");
    });

    // 401 on dismiss.
    const firstRow = container.querySelector(".unmatched-row");
    findButton(firstRow as HTMLElement, "Dismiss")?.click();
    flush();
    firstRow
      ?.querySelector<HTMLFormElement>("form.unmatched-dismiss-form")
      ?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("Invalid API token");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
    });

    // Unlock again, then 401 on clear.
    submitToken(container, token);
    await vi.waitFor(() => {
      flush();
      expect(findButton(container, "Clear All")).toBeDefined();
    });
    findButton(container, "Clear All")?.click();
    flush();
    findButton(container, "Confirm Clear All")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("Invalid API token");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
    });
  });

  it("shows error banner and preserves rows and token on non-409/401/503 dismiss and clear failures", async () => {
    const token = "keep-on-502-500-token-0123456789";
    window.sessionStorage.setItem("itemize.apiToken", token);
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/unmatched") {
          return Promise.resolve(jsonResponse(sampleOpenResponse));
        }
        if (url.endsWith("/dismiss")) {
          return Promise.resolve(
            jsonResponse({ code: "not_found", message: "unmatched order not found" }, 404),
          );
        }
        if (url === "/api/unmatched/clear") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeMonarchAuthFailed, message: "Monarch auth expired on clear" },
              502,
              "Bad Gateway",
            ),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountUnmatched();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("homedepot-refund:WN123456");
    });

    const firstRow = container.querySelector(".unmatched-row");
    findButton(firstRow as HTMLElement, "Dismiss")?.click();
    flush();
    firstRow
      ?.querySelector<HTMLFormElement>("form.unmatched-dismiss-form")
      ?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "unmatched order not found",
      );
      expect(container.querySelector(".unmatched-list")?.textContent).toContain(
        "homedepot-refund:WN123456",
      );
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(token);
    });

    findButton(container, "Clear All")?.click();
    flush();
    findButton(container, "Confirm Clear All")?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "Monarch auth expired on clear",
      );
      expect(container.querySelector(".unmatched-list")?.textContent).toContain(
        "homedepot-refund:WN123456",
      );
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(token);
    });
  });

  it("disables cross-mutation controls while dismiss or clear is submitting and ignores in-flight results on Clear token", async () => {
    const token = "inflight-unmount-token-012345678";
    window.sessionStorage.setItem("itemize.apiToken", token);
    let resolveDismiss!: (res: Response) => void;
    let resolveClear!: (res: Response) => void;
    let resolveFilter!: (res: Response) => void;
    let filterSignal: AbortSignal | undefined;
    let dismissCalls = 0;
    let clearCalls = 0;
    let filterCalls = 0;

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        const headers = init?.headers as Record<string, string> | undefined;
        if (headers?.Authorization !== `Bearer ${token}`) {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeUnauthorized, message: "authentication required" },
              401,
              "Unauthorized",
            ),
          );
        }
        if (url === "/api/unmatched") {
          return Promise.resolve(jsonResponse(sampleOpenResponse));
        }
        if (url === "/api/unmatched?state=dismissed") {
          filterCalls++;
          filterSignal = init?.signal ?? undefined;
          return new Promise<Response>((resolve) => {
            resolveFilter = resolve;
          });
        }
        if (url.endsWith("/dismiss")) {
          dismissCalls++;
          return new Promise<Response>((resolve) => {
            resolveDismiss = resolve;
          });
        }
        if (url === "/api/unmatched/clear") {
          clearCalls++;
          return new Promise<Response>((resolve) => {
            resolveClear = resolve;
          });
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountUnmatched();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("homedepot-refund:WN123456");
    });

    // While dismiss is in flight, bulk clear and confirm/row dismiss controls are disabled.
    const firstRow = container.querySelector(".unmatched-row");
    findButton(firstRow as HTMLElement, "Dismiss")?.click();
    flush();
    firstRow
      ?.querySelector<HTMLFormElement>("form.unmatched-dismiss-form")
      ?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    expect(findButton(container, "Clear Stale (>5d)")?.disabled).toBe(true);
    expect(findButton(container, "Clear All")?.disabled).toBe(true);
    expect(findButton(container, "Dismissing…")?.disabled).toBe(true);
    expect(findButton(container, "Cancel")?.disabled).toBe(true);
    expect(container.querySelector<HTMLSelectElement>("#unmatched-state")?.disabled).toBe(true);
    expect(container.querySelector<HTMLInputElement>("#unmatched-provider")?.disabled).toBe(true);
    expect(container.querySelector<HTMLInputElement>("#unmatched-stale")?.disabled).toBe(true);
    expect(container.querySelector<HTMLInputElement>("#unmatched-all")?.disabled).toBe(true);
    expect(findButton(container, "Apply")?.disabled).toBe(true);
    expect(findButton(container, "Refresh")?.disabled).toBe(true);

    // Forced filter/refresh events during dismiss submission must not start a fetch or unmount the form.
    const stateDuringDismiss = container.querySelector<HTMLSelectElement>("#unmatched-state");
    if (stateDuringDismiss) {
      stateDuringDismiss.value = "dismissed";
      stateDuringDismiss.dispatchEvent(new Event("change", { bubbles: true }));
      flush();
      expect(stateDuringDismiss.value).toBe("open");
    }
    container
      .querySelector<HTMLFormElement>("form.unmatched-filters")
      ?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    findButton(container, "Refresh")?.click();
    findButton(container, "Dismissing…")?.click();
    flush();
    expect(filterCalls).toBe(0);
    expect(dismissCalls).toBe(1);
    expect(findButton(container, "Dismissing…")).toBeDefined();

    // Clear token unmounts while dismiss is in flight; late 500 must be ignored.
    findButton(container, "Clear token")?.click();
    flush();
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
    });
    const lateDismiss = trackedJsonResponse(
      { code: "internal_error", message: "late dismiss error" },
      500,
      "Internal Server Error",
    );
    resolveDismiss(lateDismiss.response);
    await lateDismiss.bodyParsed;
    await drainMacrotask();
    flush();

    submitToken(container, token);
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(findButton(container, "Clear All")?.disabled).toBe(false);
    });

    // Enter a provider draft (unsubmitted) so Clear provider is visible while clear submits.
    const providerDuringClear = container.querySelector<HTMLInputElement>("#unmatched-provider");
    if (providerDuringClear) {
      setInputValue(providerDuringClear, "walmart");
    }

    // While clear is in flight, confirm/cancel/row Dismiss/bulk actions and filter/refresh controls are disabled.
    findButton(container, "Clear All")?.click();
    flush();
    findButton(container, "Confirm Clear All")?.click();
    flush();
    expect(findButton(container, "Clear Stale (>5d)")?.disabled).toBe(true);
    expect(findButton(container, "Clear All")?.disabled).toBe(true);
    expect(findButton(container, "Clearing…")?.disabled).toBe(true);
    expect(findButton(container, "Cancel")?.disabled).toBe(true);
    expect(findButton(container, "Dismiss")?.disabled).toBe(true);
    expect(container.querySelector<HTMLSelectElement>("#unmatched-state")?.disabled).toBe(true);
    expect(container.querySelector<HTMLInputElement>("#unmatched-provider")?.disabled).toBe(true);
    expect(container.querySelector<HTMLInputElement>("#unmatched-stale")?.disabled).toBe(true);
    expect(container.querySelector<HTMLInputElement>("#unmatched-all")?.disabled).toBe(true);
    expect(findButton(container, "Apply")?.disabled).toBe(true);
    expect(findButton(container, "Clear provider")?.disabled).toBe(true);
    expect(findButton(container, "Refresh")?.disabled).toBe(true);

    findButton(container, "Clear provider")?.click();
    findButton(container, "Refresh")?.click();
    findButton(container, "Clearing…")?.click();
    flush();
    expect(clearCalls).toBe(1);
    expect(filterCalls).toBe(0);
    expect(findButton(container, "Clearing…")).toBeDefined();

    resolveClear(
      jsonResponse({
        older_than_days: 0,
        reason: "cleared via API",
        dismissed_count: 2,
      } satisfies ClearUnmatchedResponse),
    );
    await vi.waitFor(() => {
      flush();
      expect(findButton(container, "Clear All")?.disabled).toBe(false);
    });

    // Clear token during in-flight filter fetch aborts signal and ignores late 500.
    const stateSelect = container.querySelector<HTMLSelectElement>("#unmatched-state");
    if (stateSelect) {
      stateSelect.value = "dismissed";
      stateSelect.dispatchEvent(new Event("change", { bubbles: true }));
      flush();
    }
    expect(filterSignal?.aborted).toBe(false);
    findButton(container, "Clear token")?.click();
    flush();
    expect(filterSignal?.aborted).toBe(true);

    const lateFilter = trackedJsonResponse(
      { code: "internal_error", message: "late filter error" },
      500,
      "Internal Server Error",
    );
    resolveFilter(lateFilter.response);
    await lateFilter.bodyParsed;
    await drainMacrotask();
    flush();

    submitToken(container, token);
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.textContent).toContain("homedepot-refund:WN123456");
    });
  });

  it("toggles All states with keyed rows without Solid reactivity warnings and exposes focusable diagnostics", async () => {
    const warnSpy = vi.spyOn(console, "warn").mockImplementation(() => {});
    const allStatesResponse: UnmatchedListResponse = {
      ...sampleOpenResponse,
      include_all: true,
      orders: [
        ...sampleOpenResponse.orders.map((order) => ({ ...order })),
        {
          order_id: "WMT-RESOLVED-9",
          provider: "walmart",
          target: "Walmart",
          state: "resolved",
          status: "resolved",
          stale: false,
          age_days: 12,
          order_date: "2026-12-16",
          order_total: 64.12,
          expected_amount: 64.12,
          item_count: 3,
          attempt_count: 2,
          resolved_transaction_id: "txn-resolved-9",
          resolved_at: "2026-12-17T18:30:00Z",
        },
      ],
      suggested_retries: sampleOpenResponse.suggested_retries.map((retry) => ({ ...retry })),
    };

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/unmatched") {
          return Promise.resolve(jsonResponse(sampleOpenResponse));
        }
        if (url === "/api/unmatched?all=true") {
          return Promise.resolve(jsonResponse(allStatesResponse));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    try {
      const container = mountUnmatched();

      await vi.waitFor(() => {
        flush();
        expect(container.textContent).toContain("homedepot-refund:WN123456");
      });

      // Expand diagnostics on the first row and assert keyboard-focusable ScrollRegion.
      const firstRow = container.querySelector(".unmatched-row");
      findButton(firstRow ?? container, "Details")?.click();
      flush();
      const diagRegion = firstRow?.querySelector<HTMLElement>(
        'section.unmatched-diagnostics-pre[aria-label="Match diagnostics"]',
      );
      expect(diagRegion?.getAttribute("tabindex")).toBe("0");
      expect(diagRegion?.querySelector("pre")?.textContent).toContain('"closest_amount": -45');

      // Toggle All states on and off (fresh JSON objects for existing order_ids + resolved_at).
      const allCheckbox = container.querySelector<HTMLInputElement>("#unmatched-all");
      expect(allCheckbox).not.toBeNull();
      if (allCheckbox) {
        allCheckbox.checked = true;
        allCheckbox.dispatchEvent(new Event("change", { bubbles: true }));
        flush();
      }

      await vi.waitFor(() => {
        flush();
        expect(container.textContent).toContain("WMT-RESOLVED-9");
        expect(container.textContent).toContain("txn-resolved-9");
        expect(container.textContent).toContain("2026-12-17 18:30:00 UTC");
      });

      if (allCheckbox) {
        allCheckbox.checked = false;
        allCheckbox.dispatchEvent(new Event("change", { bubbles: true }));
        flush();
      }

      await vi.waitFor(() => {
        flush();
        expect(container.textContent).not.toContain("WMT-RESOLVED-9");
        expect(container.textContent).toContain("homedepot-refund:WN123456");
      });

      const reactivityWarnings = warnSpy.mock.calls
        .map((args) => args.map(String).join(" "))
        .filter(
          (msg) => msg.includes("UNSTABLE_LIST_IDENTITY") || msg.includes("STRICT_READ_UNTRACKED"),
        );
      expect(reactivityWarnings).toEqual([]);
    } finally {
      warnSpy.mockRestore();
    }
  });

  it("filters unmatched queue when clicking interactive queue bar items, keeps Pending read-only, and rolls back on failure", async () => {
    const requestedUrls: string[] = [];
    const staleOnlyResponse: UnmatchedListResponse = {
      ...sampleOpenResponse,
      stale_only: true,
      orders: sampleOpenResponse.orders.filter((o) => o.stale),
    };
    let failDismissedOnce = true;

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        requestedUrls.push(url);
        if (url === "/api/unmatched?stale=true") {
          return Promise.resolve(jsonResponse(staleOnlyResponse));
        }
        if (url === "/api/unmatched?state=dismissed") {
          if (failDismissedOnce) {
            failDismissedOnce = false;
            return Promise.resolve(
              jsonResponse({ code: "internal_error", message: "db busy" }, 500, "Server Error"),
            );
          }
          return Promise.resolve(jsonResponse(sampleDismissedResponse));
        }
        return Promise.resolve(jsonResponse(sampleOpenResponse));
      }),
    );

    const container = mountUnmatched();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Unmatched Orders");
      expect(container.textContent).toContain("AMZ-WIFE-2");
    });

    // 4 interactive filter buttons (Open, Stale >5d, Dismissed, Resolved) + 1 non-interactive Pending cell.
    const segments = Array.from(
      container.querySelectorAll<HTMLButtonElement>(".unmatched-summary button.unmatched-pill"),
    );
    expect(segments).toHaveLength(4);
    expect(
      container.querySelector(".unmatched-summary .unmatched-pill-static")?.textContent,
    ).toContain("Pending <=5d");
    expect(segments[0]?.getAttribute("aria-pressed")).toBe("true");

    // Clicking "Stale >5d" requests stale=true, updates rows, and marks Stale active.
    segments[1]?.click();
    flush();
    await vi.waitFor(() => {
      flush();
      expect(requestedUrls).toContain("/api/unmatched?stale=true");
      expect(segments[1]?.getAttribute("aria-pressed")).toBe("true");
      expect(segments[1]?.classList.contains("telemetry-cell-active")).toBe(true);
      expect(segments[0]?.getAttribute("aria-pressed")).toBe("false");
      expect(container.textContent).toContain("homedepot-refund:WN123456");
      expect(container.textContent).not.toContain("AMZ-WIFE-2");
    });

    // Rejected "Dismissed" segment rolls back active selection to Stale and shows an alert.
    segments[2]?.click();
    flush();
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("db busy");
      expect(segments[1]?.getAttribute("aria-pressed")).toBe("true");
      expect(segments[2]?.getAttribute("aria-pressed")).toBe("false");
    });

    // Retrying "Dismissed" succeeds, clears the error banner, and renders dismissed rows.
    segments[2]?.click();
    flush();
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(segments[2]?.getAttribute("aria-pressed")).toBe("true");
      expect(container.textContent).toContain("CST-DISM-1");
      expect(container.textContent).not.toContain("homedepot-refund:WN123456");
    });
  });
});
