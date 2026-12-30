import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "../../App";
import { clearStoredToken, getStoredToken, setStoredToken } from "../../api";
import { navigate } from "../../router";
import {
  ErrCodeMonarchAuthFailed,
  ErrCodeNotConfigured,
  ErrCodeProposalAlreadyApplied,
  ErrCodeProposalExpired,
  ErrCodeProposalStale,
  ErrCodeServiceUnavailable,
  ErrCodeUnauthorized,
  type ProvidersResponse,
  type SyncJobResponse,
  type SyncRunListResponse,
} from "../../types.generated";

let dispose: (() => void) | undefined;

const sampleProviders: ProvidersResponse = {
  count: 4,
  providers: [
    {
      provider: "walmart",
      target: "walmart",
      display_name: "Walmart",
      supports_accounts: false,
      enabled: true,
      configured: true,
      status: "configured",
      lookback_days: 14,
      max_orders: 0,
    },
    {
      provider: "costco",
      account: "personal",
      target: "costco:personal",
      display_name: "Costco (personal)",
      supports_accounts: true,
      enabled: true,
      configured: true,
      status: "configured",
      lookback_days: 30,
      max_orders: 50,
      owner: "Alice",
    },
    {
      provider: "amazon",
      account: "wife",
      target: "amazon:wife",
      display_name: "Amazon (wife)",
      supports_accounts: true,
      enabled: true,
      configured: false,
      status: "not_configured",
      lookback_days: 14,
      max_orders: 0,
      detail: "missing cookies",
      fix_hint: "Run itemize connect amazon --account wife",
    },
    {
      provider: "target",
      target: "target",
      display_name: "Target",
      supports_accounts: true,
      enabled: false,
      configured: false,
      status: "disabled",
      lookback_days: 14,
      max_orders: 0,
      detail: "disabled in config",
    },
  ],
};

function makeRunList(
  runs: SyncRunListResponse["runs"],
  totalCount: number,
  offset = 0,
  limit = 20,
): SyncRunListResponse {
  return {
    runs,
    count: runs.length,
    total_count: totalCount,
    limit,
    offset,
  };
}

const sampleRuns: SyncRunListResponse = makeRunList(
  [
    {
      id: 41,
      provider: "costco",
      started_at: "2026-12-25T10:00:00Z",
      completed_at: "2026-12-25T10:00:12Z",
      lookback_days: 30,
      dry_run: true,
      orders_found: 5,
      orders_processed: 4,
      orders_skipped: 1,
      orders_errored: 0,
      status: "completed",
    },
    {
      id: 40,
      provider: "walmart",
      started_at: "2026-12-24T09:00:00Z",
      completed_at: "2026-12-24T09:00:25Z",
      lookback_days: 14,
      dry_run: false,
      orders_found: 3,
      orders_processed: 2,
      orders_skipped: 0,
      orders_errored: 1,
      status: "completed_with_errors",
    },
  ],
  2,
);

const singleCompletedJob: SyncJobResponse = {
  job_id: "costco-1",
  provider: "costco",
  account: "personal",
  status: "completed",
  dry_run: true,
  started_at: "2026-12-26T12:00:00Z",
  completed_at: "2026-12-26T12:00:10Z",
  progress: {
    current_phase: "completed",
    total_orders: 2,
    processed_orders: 1,
    skipped_orders: 1,
    errored_orders: 0,
    last_update: "2026-12-26T12:00:10Z",
  },
  result: {
    run_id: 99,
    processed_count: 1,
    skipped_count: 1,
    pending_count: 0,
    unmatched_count: 0,
    refund_processed_count: 1,
    refund_skipped_count: 0,
    error_count: 0,
    fetch_summary: {
      orders_fetched: 2,
      transactions_count: 12,
      total_categories: 40,
      eligible_categories: 32,
      owner: "Alice",
    },
    sources: {
      rules: 1,
      cache: 1,
      user: 0,
      llm: 1,
      unassigned: 0,
      low_confidence: 1,
    },
    review_threshold: 0.75,
    non_order_errors: ["Partial fetch warning on receipt 2"],
    order_reports: [
      {
        order_id: "ORD-100",
        order_date: "2026-12-22",
        order_total: 84.5,
        outcome: "processed",
        transaction_id: "txn-100",
        transaction_amount: -84.5,
        matched_transaction_count: 1,
        splits: [
          {
            category_id: "cat-groceries",
            category_name: "Groceries",
            amount: 54.5,
            items: [
              {
                name: "Coffee Beans",
                price: 24.5,
                quantity: 1,
                source: "cache",
                cache_source: "user",
                confidence: 0.92,
                needs_review: false,
              },
              {
                name: "Sparkling Water",
                price: 30,
                quantity: 2,
                source: "llm",
                confidence_unknown: true,
                needs_review: true,
              },
            ],
          },
        ],
        refunds: [
          {
            order_id: "ORD-100-REF",
            order_total: -12,
            outcome: "refund",
            reason: "returned item",
            splits: [],
          },
        ],
      },
    ],
  },
};

const multiCompletedJob: SyncJobResponse = {
  job_id: "all-1",
  provider: "all",
  status: "completed",
  dry_run: true,
  started_at: "2026-12-26T12:05:00Z",
  completed_at: "2026-12-26T12:05:20Z",
  progress: {
    current_phase: "completed",
    total_orders: 1,
    processed_orders: 1,
    skipped_orders: 0,
    errored_orders: 0,
    targets_total: 2,
    targets_completed: 2,
    last_update: "2026-12-26T12:05:20Z",
  },
  multi_result: {
    preflight: {
      total_categories: 40,
      eligible_categories: 32,
    },
    total_processed: 1,
    total_pending: 0,
    total_unmatched: 0,
    total_skipped: 0,
    total_order_errors: 0,
    failed_targets: 1,
    sources: {
      rules: 1,
      cache: 0,
      user: 0,
      llm: 0,
      unassigned: 0,
      low_confidence: 0,
    },
    targets: [
      {
        provider: "costco",
        account: "personal",
        display_name: "Costco (personal)",
        run_id: 101,
        duration_ms: 1400,
        ok: true,
        result: {
          run_id: 101,
          processed_count: 1,
          skipped_count: 0,
          pending_count: 0,
          unmatched_count: 0,
          error_count: 0,
          sources: {
            rules: 1,
            cache: 0,
            user: 0,
            llm: 0,
            unassigned: 0,
            low_confidence: 0,
          },
          order_reports: [
            {
              order_id: "COSTCO-1",
              order_total: 20,
              outcome: "processed",
              splits: [],
            },
          ],
        },
      },
      {
        provider: "amazon",
        account: "wife",
        display_name: "Amazon (wife)",
        duration_ms: 300,
        ok: false,
        error: "session expired",
        fix_hint: "Run itemize connect amazon --account wife",
      },
    ],
    skipped_targets: [
      {
        provider: "target",
        display_name: "Target",
        reason: "disabled in config",
        detail: "enabled: false",
      },
    ],
  },
};

function jsonResponse(body: unknown, status = 200, statusText = "OK"): Response {
  return new Response(JSON.stringify(body), {
    status,
    statusText,
    headers: { "Content-Type": "application/json" },
  });
}

function requestPath(input: RequestInfo | URL): string {
  if (typeof input === "string") {
    return input;
  }
  if (input instanceof URL) {
    return input.pathname + input.search;
  }
  return input.url;
}

function mountAt(path: string) {
  navigate(path, { replace: true });
  dispose = render(() => <App />, document.body);
}

function unmount() {
  dispose?.();
  dispose = undefined;
  document.body.innerHTML = "";
}

function setInputValue(el: HTMLInputElement | HTMLSelectElement, value: string) {
  el.value = value;
  el.dispatchEvent(
    new Event(el instanceof HTMLSelectElement ? "change" : "input", { bubbles: true }),
  );
}

function setCheckbox(el: HTMLInputElement, checked: boolean) {
  el.checked = checked;
  el.dispatchEvent(new Event("change", { bubbles: true }));
}

function findButton(label: string): HTMLButtonElement {
  const buttons = [...document.body.querySelectorAll("button")];
  const match = buttons.find((btn) => btn.textContent?.trim() === label);
  if (!match) {
    throw new Error(`Button "${label}" not found`);
  }
  return match;
}

async function waitForLauncher() {
  flush();
  await vi.waitFor(() => {
    expect(document.body.textContent).toContain("Launch sync");
    expect(document.body.textContent).not.toContain("Loading…");
  });
}

function createBaseFetch(overrides?: {
  providers?: () => Promise<Response>;
  activeJobs?: () => Promise<Response>;
  allJobs?: () => Promise<Response>;
  runs?: (url: URL, init?: RequestInit) => Promise<Response>;
  startSync?: (init?: RequestInit) => Promise<Response>;
  startMultiSync?: (init?: RequestInit) => Promise<Response>;
  applyProposal?: (jobId: string, init?: RequestInit) => Promise<Response>;
  getJob?: (jobId: string, init?: RequestInit) => Promise<Response>;
  cancelJob?: (jobId: string, init?: RequestInit) => Promise<Response>;
  categories?: (url: URL, init?: RequestInit) => Promise<Response>;
  putCache?: (init?: RequestInit) => Promise<Response>;
}) {
  return vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const raw = requestPath(input);
    const url = new URL(raw, window.location.origin);
    const method = (init?.method ?? "GET").toUpperCase();

    if (method === "GET" && url.pathname === "/api/providers") {
      return overrides?.providers ? overrides.providers() : jsonResponse(sampleProviders);
    }
    if (method === "GET" && url.pathname === "/api/categories") {
      return overrides?.categories
        ? overrides.categories(url, init)
        : jsonResponse({
            count: 2,
            categories: [
              { id: "cat-groceries", name: "Groceries", eligible: true },
              { id: "cat-home", name: "Home Improvement", eligible: true },
            ],
          });
    }
    if (method === "PUT" && url.pathname === "/api/cache") {
      return overrides?.putCache
        ? overrides.putCache(init)
        : jsonResponse({
            entry: {
              cache_key: "sparkling water",
              item_name: "Sparkling Water",
              category_id: "cat-home",
              category_name: "Home Improvement",
              source: "user",
              confidence: 1,
              needs_review: false,
              hit_count: 1,
              created_at: "2026-12-26T12:00:00Z",
              updated_at: "2026-12-26T12:00:00Z",
              last_used_at: "2026-12-26T12:00:00Z",
            },
          });
    }
    if (method === "GET" && url.pathname === "/api/sync/active") {
      return overrides?.activeJobs ? overrides.activeJobs() : jsonResponse({ jobs: [], count: 0 });
    }
    if (method === "GET" && url.pathname === "/api/sync") {
      return overrides?.allJobs ? overrides.allJobs() : jsonResponse({ jobs: [], count: 0 });
    }
    if (method === "POST" && url.pathname === "/api/sync") {
      return overrides?.startSync
        ? overrides.startSync(init)
        : jsonResponse({ job_id: "job-1", provider: "walmart", status: "pending" }, 202);
    }
    if (method === "POST" && url.pathname === "/api/sync/all") {
      return overrides?.startMultiSync
        ? overrides.startMultiSync(init)
        : jsonResponse({ job_id: "all-job-1", provider: "all", status: "pending" }, 202);
    }
    if (
      method === "POST" &&
      url.pathname.startsWith("/api/sync/") &&
      url.pathname.endsWith("/apply")
    ) {
      const jobId = decodeURIComponent(url.pathname.slice("/api/sync/".length, -"/apply".length));
      if (overrides?.applyProposal) {
        return overrides.applyProposal(jobId, init);
      }
      return jsonResponse(
        {
          job_id: "apply-1",
          source_job_id: jobId,
          provider: "costco",
          account: "personal",
          status: "pending",
        },
        202,
      );
    }
    if (method === "GET" && url.pathname.startsWith("/api/sync/")) {
      const jobId = decodeURIComponent(url.pathname.slice("/api/sync/".length));
      if (overrides?.getJob) {
        return overrides.getJob(jobId, init);
      }
      return jsonResponse({ ...singleCompletedJob, job_id: jobId });
    }
    if (method === "DELETE" && url.pathname.startsWith("/api/sync/")) {
      const jobId = decodeURIComponent(url.pathname.slice("/api/sync/".length));
      if (overrides?.cancelJob) {
        return overrides.cancelJob(jobId, init);
      }
      return jsonResponse({ message: "Sync job cancelled successfully" });
    }
    if (method === "GET" && url.pathname === "/api/runs") {
      return overrides?.runs ? overrides.runs(url, init) : jsonResponse(sampleRuns);
    }
    return jsonResponse({ code: "not_found", message: `unexpected ${method} ${raw}` }, 404);
  });
}

afterEach(() => {
  dispose?.();
  dispose = undefined;
  document.body.innerHTML = "";
  clearStoredToken();
  globalThis.sessionStorage?.clear();
  navigate("/", { replace: true });
  flush();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("SyncView", () => {
  it("registers the /sync nav link and defaults dry_run to true", async () => {
    const fetchMock = createBaseFetch();
    vi.stubGlobal("fetch", fetchMock);

    mountAt("/sync");
    await waitForLauncher();

    const navLink = [...document.body.querySelectorAll("nav a")].find(
      (a) => a.getAttribute("href") === "/sync",
    );
    expect(navLink?.textContent).toBe("Sync");
    expect(navLink?.getAttribute("aria-current")).toBe("page");

    const dryRunBox = document.body.querySelector("#sync-dry-run") as HTMLInputElement;
    expect(dryRunBox.checked).toBe(true);
    expect(document.body.querySelector(".inline-confirm")).toBeNull();
    expect(findButton("Run dry-run sync").disabled).toBe(false);
  });

  it("requires inline confirmation before launching a live Monarch write", async () => {
    let submittedBody: unknown;
    const fetchMock = createBaseFetch({
      startSync: async (init) => {
        submittedBody = JSON.parse(String(init?.body));
        return jsonResponse({ job_id: "live-1", provider: "walmart", status: "pending" }, 202);
      },
      getJob: async (jobId) =>
        jsonResponse({ ...singleCompletedJob, job_id: jobId, dry_run: false }),
    });
    vi.stubGlobal("fetch", fetchMock);

    mountAt("/sync");
    await waitForLauncher();

    const dryRunBox = document.body.querySelector("#sync-dry-run") as HTMLInputElement;
    setCheckbox(dryRunBox, false);
    flush();

    const confirmRegion = document.body.querySelector('[aria-label="Live sync confirmation"]');
    expect(confirmRegion).not.toBeNull();
    expect(findButton("Start live sync").disabled).toBe(true);

    // Submitting before confirmation must never call POST /api/sync.
    const form = document.body.querySelector(".sync-form") as HTMLFormElement;
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();
    expect(submittedBody).toBeUndefined();
    expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
      "Confirm live Monarch writes",
    );

    // Reverting to dry-run hides confirmation banner, clears alert, and re-enables dry-run submit.
    findButton("Keep dry-run").click();
    flush();
    expect(dryRunBox.checked).toBe(true);
    expect(document.body.querySelector('[aria-label="Live sync confirmation"]')).toBeNull();
    expect(document.body.querySelector('[role="alert"]')).toBeNull();

    // Unchecking again and confirming clears alert and allows the live launch, resetting confirmation afterwards.
    setCheckbox(dryRunBox, false);
    flush();
    findButton("Confirm live sync").click();
    flush();
    expect(document.body.querySelector('[role="alert"]')).toBeNull();
    expect(findButton("Start live sync").disabled).toBe(false);

    findButton("Start live sync").click();
    await vi.waitFor(() => {
      expect(submittedBody).toMatchObject({ provider: "walmart", dry_run: false });
    });
    flush();
    await vi.waitFor(() => {
      expect(findButton("Start live sync").disabled).toBe(true);
    });
  });

  it("submits single-target and multi-target sync requests with expected payloads", async () => {
    const bodies: Array<{ path: string; body: unknown }> = [];
    const fetchMock = createBaseFetch({
      startSync: async (init) => {
        bodies.push({ path: "/api/sync", body: JSON.parse(String(init?.body)) });
        return jsonResponse(
          { job_id: "costco-j1", provider: "costco", account: "biz", status: "pending" },
          202,
        );
      },
      startMultiSync: async (init) => {
        bodies.push({ path: "/api/sync/all", body: JSON.parse(String(init?.body)) });
        return jsonResponse({ job_id: "all-j1", provider: "all", status: "pending" }, 202);
      },
      getJob: async (jobId) =>
        jsonResponse(
          jobId === "all-j1"
            ? { ...multiCompletedJob, job_id: jobId }
            : { ...singleCompletedJob, job_id: jobId },
        ),
    });
    vi.stubGlobal("fetch", fetchMock);

    mountAt("/sync");
    await waitForLauncher();

    // Single target: costco + account + order_id + lookback/max/force/no_cache
    setInputValue(document.body.querySelector("#sync-provider") as HTMLSelectElement, "costco");
    flush();
    setInputValue(document.body.querySelector("#sync-account") as HTMLInputElement, "biz");
    setInputValue(document.body.querySelector("#sync-order-id") as HTMLInputElement, "ORD-42");
    setInputValue(document.body.querySelector("#sync-lookback-days") as HTMLInputElement, "21");
    setInputValue(document.body.querySelector("#sync-max-orders") as HTMLInputElement, "10");
    setCheckbox(document.body.querySelector("#sync-force") as HTMLInputElement, true);
    setCheckbox(document.body.querySelector("#sync-no-cache") as HTMLInputElement, true);
    flush();

    findButton("Run dry-run sync").click();
    await vi.waitFor(() => {
      expect(bodies.length).toBe(1);
    });
    expect(bodies[0]).toEqual({
      path: "/api/sync",
      body: {
        provider: "costco",
        account: "biz",
        dry_run: true,
        lookback_days: 21,
        max_orders: 10,
        force: true,
        no_cache: true,
        verbose: false,
        order_id: "ORD-42",
      },
    });

    // Multi-target: switch tab, wait for previous launch to settle, clear lookback/max, check include/exclude/fail_fast
    findButton("Multi-target").click();
    flush();
    await vi.waitFor(() => {
      expect(findButton("Run multi dry-run sync").disabled).toBe(false);
    });
    setInputValue(document.body.querySelector("#sync-lookback-days") as HTMLInputElement, "");
    setInputValue(document.body.querySelector("#sync-max-orders") as HTMLInputElement, "");
    const fieldsets = document.body.querySelectorAll(".sync-fieldset");
    const includeCostco = fieldsets[0]?.querySelectorAll(
      'input[type="checkbox"]',
    )[1] as HTMLInputElement;
    const excludeTarget = fieldsets[1]?.querySelectorAll(
      'input[type="checkbox"]',
    )[3] as HTMLInputElement;
    setCheckbox(includeCostco, true);
    setCheckbox(excludeTarget, true);
    setCheckbox(document.body.querySelector("#sync-fail-fast") as HTMLInputElement, true);
    flush();

    findButton("Run multi dry-run sync").click();
    await vi.waitFor(() => {
      expect(bodies.length).toBe(2);
    });
    expect(bodies[1]).toEqual({
      path: "/api/sync/all",
      body: {
        providers: ["costco:personal"],
        exclude: ["target"],
        dry_run: true,
        force: true,
        no_cache: true,
        fail_fast: true,
        verbose: false,
      },
    });
  });

  it("disables order_id for walmart and blocks prefilled walmart order_id until cleared", async () => {
    const startSyncMock = vi.fn(async () =>
      jsonResponse({ job_id: "wm-1", provider: "walmart", status: "pending" }, 202),
    );
    vi.stubGlobal("fetch", createBaseFetch({ startSync: startSyncMock }));

    mountAt("/sync?provider=walmart&order_id=W-999");
    await waitForLauncher();

    const orderInput = document.body.querySelector("#sync-order-id") as HTMLInputElement;
    expect(orderInput.disabled).toBe(true);
    expect(document.body.textContent).toContain(
      "Order ID is not supported for the walmart provider.",
    );

    findButton("Run dry-run sync").click();
    flush();
    expect(startSyncMock).not.toHaveBeenCalled();
    expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
      "Order ID is not supported for the walmart provider.",
    );

    findButton("Clear Order ID").click();
    flush();
    expect(orderInput.value).toBe("");
    expect(document.body.querySelector('[role="alert"]')).toBeNull();
    findButton("Run dry-run sync").click();
    await vi.waitFor(() => {
      expect(startSyncMock).toHaveBeenCalledTimes(1);
    });
    expect(document.body.querySelector('[role="alert"]')).toBeNull();
  });

  it("prefills valid query params and safely ignores invalid ones", async () => {
    vi.stubGlobal("fetch", createBaseFetch());

    mountAt("/sync?provider=costco&account=personal&days=30");
    await waitForLauncher();

    expect((document.body.querySelector("#sync-provider") as HTMLSelectElement).value).toBe(
      "costco",
    );
    expect((document.body.querySelector("#sync-account") as HTMLInputElement).value).toBe(
      "personal",
    );
    expect((document.body.querySelector("#sync-lookback-days") as HTMLInputElement).value).toBe(
      "30",
    );

    dispose?.();
    dispose = undefined;
    document.body.innerHTML = "";

    mountAt("/sync?provider=unknown_shop&days=999");
    await waitForLauncher();

    expect((document.body.querySelector("#sync-provider") as HTMLSelectElement).value).toBe(
      "walmart",
    );
    expect((document.body.querySelector("#sync-lookback-days") as HTMLInputElement).value).toBe("");
  });

  it("polls active jobs via setTimeout chain, stops at terminal state, and refreshes runs", async () => {
    vi.useFakeTimers();
    let pollCount = 0;
    let runsCount = 0;

    const activeJob: SyncJobResponse = {
      job_id: "job-poll",
      provider: "costco",
      account: "personal",
      status: "running",
      dry_run: true,
      started_at: "2026-12-26T12:00:00Z",
      progress: {
        current_phase: "fetching_orders",
        total_orders: 4,
        processed_orders: 1,
        skipped_orders: 0,
        errored_orders: 0,
        last_update: "2026-12-26T12:00:01Z",
      },
    };

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => jsonResponse({ jobs: [activeJob], count: 1 }),
        runs: async () => {
          runsCount++;
          return jsonResponse(sampleRuns);
        },
        getJob: async () => {
          pollCount++;
          if (pollCount === 1) {
            return jsonResponse({
              ...activeJob,
              progress: {
                ...activeJob.progress,
                current_phase: "processing_orders",
                processed_orders: 3,
              },
            });
          }
          return jsonResponse({ ...singleCompletedJob, job_id: "job-poll" });
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();

    await vi.waitFor(() => {
      expect(pollCount).toBe(1);
      expect(document.body.textContent).toContain("processing_orders");
      expect(document.body.textContent).toContain("3 processed");
    });

    expect(vi.getTimerCount()).toBe(1);
    const runsBeforeFinish = runsCount;

    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      expect(pollCount).toBe(2);
      expect(document.body.querySelector("#active-jobs-heading")).toBeNull();
      expect(document.body.textContent).toContain("ORD-100");
    });

    // Polling stopped cleanly and runs refreshed after terminal transition.
    expect(vi.getTimerCount()).toBe(0);
    await vi.waitFor(() => {
      expect(runsCount).toBeGreaterThan(runsBeforeFinish);
    });
  });

  it("clears poll timer and aborts in-flight poll request on unmount", async () => {
    vi.useFakeTimers();
    let capturedSignal: AbortSignal | undefined;

    const activeJob: SyncJobResponse = {
      job_id: "job-abort",
      provider: "walmart",
      status: "running",
      dry_run: true,
      started_at: "2026-12-26T12:00:00Z",
      progress: {
        current_phase: "fetching_orders",
        total_orders: 0,
        processed_orders: 0,
        skipped_orders: 0,
        errored_orders: 0,
        last_update: "2026-12-26T12:00:01Z",
      },
    };

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => jsonResponse({ jobs: [activeJob], count: 1 }),
        getJob: async (_jobId, init) => {
          capturedSignal = init?.signal ?? undefined;
          return new Promise<Response>((_resolve, reject) => {
            init?.signal?.addEventListener("abort", () => {
              reject(new DOMException("aborted", "AbortError"));
            });
          });
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();

    await vi.waitFor(() => {
      expect(capturedSignal).toBeDefined();
    });
    expect(capturedSignal?.aborted).toBe(false);

    dispose?.();
    dispose = undefined;

    expect(capturedSignal?.aborted).toBe(true);
    expect(vi.getTimerCount()).toBe(0);
  });

  it("cancels an active job and handles 409 cancel_failed inline", async () => {
    let cancelCalls = 0;
    let jobStatus: SyncJobResponse["status"] = "running";

    const makeJob = (): SyncJobResponse => ({
      job_id: "job-cancel",
      provider: "walmart",
      status: jobStatus,
      dry_run: true,
      started_at: "2026-12-26T12:00:00Z",
      progress: {
        current_phase: jobStatus === "cancelled" ? "cancelled" : "fetching_orders",
        total_orders: 2,
        processed_orders: 0,
        skipped_orders: 0,
        errored_orders: 0,
        last_update: "2026-12-26T12:00:01Z",
      },
    });

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => jsonResponse({ jobs: [makeJob()], count: 1 }),
        getJob: async () => jsonResponse(makeJob()),
        cancelJob: async () => {
          cancelCalls++;
          if (cancelCalls === 1) {
            return jsonResponse(
              { code: "cancel_failed", message: "job already finishing" },
              409,
              "Conflict",
            );
          }
          jobStatus = "cancelled";
          return jsonResponse({ message: "Sync job cancelled successfully" });
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Cancel");
    });

    findButton("Cancel").click();
    await vi.waitFor(() => {
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "Cancel rejected: job already finishing",
      );
    });

    findButton("Cancel").click();
    await vi.waitFor(() => {
      expect(document.body.querySelector("#active-jobs-heading")).toBeNull();
      expect(document.body.textContent).toContain("cancelled");
      expect(document.body.querySelector('[role="alert"]')).toBeNull();
    });
  });

  it("handles 409 sync_conflict and 503 not_configured without clearing API token", async () => {
    setStoredToken("secret-token-123");
    let mode: "conflict" | "unavailable" = "conflict";

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        providers: async () =>
          jsonResponse(
            { code: ErrCodeServiceUnavailable, message: "provider discovery offline" },
            503,
            "Service Unavailable",
          ),
        startSync: async () => {
          if (mode === "conflict") {
            return jsonResponse(
              { code: "sync_conflict", message: "sync already running for provider: walmart" },
              409,
              "Conflict",
            );
          }
          return jsonResponse(
            { code: ErrCodeNotConfigured, message: "LLM API key not configured" },
            503,
            "Service Unavailable",
          );
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();

    expect(document.body.textContent).toContain(
      "Provider discovery unavailable: provider discovery offline",
    );
    expect(getStoredToken()).toBe("secret-token-123");

    findButton("Run dry-run sync").click();
    await vi.waitFor(() => {
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "Another sync is already running: sync already running for provider: walmart",
      );
    });
    expect(getStoredToken()).toBe("secret-token-123");

    mode = "unavailable";
    findButton("Run dry-run sync").click();
    await vi.waitFor(() => {
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "Sync is currently unavailable: LLM API key not configured",
      );
    });
    expect(getStoredToken()).toBe("secret-token-123");
  });

  it("propagates 401 unauthorized from initial load and imperative launch to TokenPrompt", async () => {
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        providers: async () =>
          jsonResponse({ code: ErrCodeUnauthorized, message: "missing token" }, 401),
      }),
    );

    mountAt("/sync");
    flush();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("API token required");
    });

    dispose?.();
    dispose = undefined;
    document.body.innerHTML = "";

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        startSync: async () =>
          jsonResponse({ code: ErrCodeUnauthorized, message: "expired token" }, 401),
      }),
    );
    setStoredToken("stale-token");

    mountAt("/sync");
    await waitForLauncher();

    findButton("Run dry-run sync").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("API token required");
      expect(document.body.textContent).toContain("Invalid API token");
    });
    expect(getStoredToken()).toBeNull();
  });

  it("renders completed single-target and multi-target job reports", async () => {
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        allJobs: async () =>
          jsonResponse({ jobs: [multiCompletedJob, singleCompletedJob], count: 2 }),
      }),
    );

    mountAt("/sync");
    await waitForLauncher();

    // Multi-target job is newer so selected first.
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Preflight: 32/40 eligible Monarch categories");
      expect(document.body.textContent).toContain("run #101");
      expect(document.body.textContent).toContain("session expired");
      expect(document.body.textContent).toContain("Run itemize connect amazon --account wife");
      expect(document.body.textContent).toContain("disabled in config");
      expect(document.body.textContent).toContain("COSTCO-1");
    });

    // Switch to single-target job tab.
    const tabs = [...document.body.querySelectorAll('[aria-label="Completed jobs"] button')];
    const singleTab = tabs.find((t) => t.textContent?.includes("costco:personal"));
    expect(singleTab).toBeDefined();
    singleTab?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    flush();

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("run #99");
      expect(document.body.textContent).toContain("review threshold 75%");
      expect(document.body.textContent).toContain("ORD-100");
      expect(document.body.textContent).toContain("Groceries");
      expect(document.body.textContent).toContain("Coffee Beans");
      expect(document.body.textContent).toContain("cache (user)");
      expect(document.body.textContent).toContain("92%");
      expect(document.body.textContent).toContain("Sparkling Water");
      expect(document.body.textContent).toContain("unknown");
      expect(document.body.textContent).toContain("needs review");
      expect(document.body.textContent).toContain("ORD-100-REF");
      expect(document.body.textContent).toContain("Partial fetch warning on receipt 2");
    });
  });

  it("filters and paginates historical runs cleanly", async () => {
    const requestedUrls: string[] = [];
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        runs: async (url) => {
          requestedUrls.push(url.pathname + url.search);
          const provider = url.searchParams.get("provider");
          const dryRun = url.searchParams.get("dry_run");
          const offset = Number(url.searchParams.get("offset") ?? "0");
          if (provider === "costco" && dryRun === "true") {
            return jsonResponse(
              makeRunList(
                [
                  {
                    id: 201,
                    provider: "costco",
                    started_at: "2026-12-26T08:00:00Z",
                    completed_at: "2026-12-26T08:00:05Z",
                    lookback_days: 30,
                    dry_run: true,
                    orders_found: 4,
                    orders_processed: 4,
                    orders_skipped: 0,
                    orders_errored: 0,
                    status: "completed",
                  },
                ],
                1,
                0,
                20,
              ),
            );
          }
          if (offset === 0) {
            return jsonResponse(
              makeRunList(
                Array.from({ length: 20 }, (_, i) => ({
                  id: 100 - i,
                  provider: "costco",
                  started_at: "2026-12-25T10:00:00Z",
                  completed_at: "2026-12-25T10:00:05Z",
                  lookback_days: 30,
                  dry_run: true,
                  orders_found: 2,
                  orders_processed: 2,
                  orders_skipped: 0,
                  orders_errored: 0,
                  status: "completed",
                })),
                21,
                0,
                20,
              ),
            );
          }
          return jsonResponse(
            makeRunList(
              [
                {
                  id: 80,
                  provider: "costco",
                  started_at: "2026-12-20T10:00:00Z",
                  completed_at: "2026-12-20T10:00:05Z",
                  lookback_days: 30,
                  dry_run: false,
                  orders_found: 1,
                  orders_processed: 1,
                  orders_skipped: 0,
                  orders_errored: 0,
                  status: "completed",
                },
              ],
              21,
              20,
              20,
            ),
          );
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Showing 1–20 of 21");
    });

    expect(findButton("Previous").disabled).toBe(true);
    expect(findButton("Next").disabled).toBe(false);

    findButton("Next").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Showing 21–21 of 21");
      expect(document.body.textContent).toContain("#80");
    });

    expect(findButton("Previous").disabled).toBe(false);
    expect(findButton("Next").disabled).toBe(true);

    setInputValue(
      document.body.querySelector("#runs-filter-provider") as HTMLSelectElement,
      "costco",
    );
    setInputValue(document.body.querySelector("#runs-filter-dry-run") as HTMLSelectElement, "true");

    await vi.waitFor(() => {
      expect(
        requestedUrls.some(
          (u) =>
            u.includes("provider=costco") && u.includes("dry_run=true") && u.includes("offset=0"),
        ),
      ).toBe(true);
      expect(document.body.textContent).toContain("Showing 1–1 of 1");
      expect(document.body.textContent).toContain("#201");
      expect(document.body.textContent).not.toContain("#80");
    });
  });

  it("handles 400 validation errors and 502 upstream errors without clearing API token", async () => {
    setStoredToken("keep-me-token");
    const startSyncMock = vi.fn(async () =>
      jsonResponse({ code: "bad_request", message: "invalid account" }, 400, "Bad Request"),
    );
    vi.stubGlobal("fetch", createBaseFetch({ startSync: startSyncMock }));

    mountAt("/sync");
    await waitForLauncher();

    setInputValue(document.body.querySelector("#sync-lookback-days") as HTMLInputElement, "400");
    flush();
    findButton("Run dry-run sync").click();
    flush();
    expect(startSyncMock).not.toHaveBeenCalled();
    expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
      "Lookback days must be between 1 and 365.",
    );

    setInputValue(document.body.querySelector("#sync-lookback-days") as HTMLInputElement, "14");
    flush();
    findButton("Run dry-run sync").click();
    await vi.waitFor(() => {
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "Invalid sync request: invalid account",
      );
    });

    startSyncMock.mockResolvedValueOnce(
      jsonResponse(
        { code: "monarch_auth_failed", message: "Monarch rejected credentials" },
        502,
        "Bad Gateway",
      ),
    );
    findButton("Run dry-run sync").click();
    await vi.waitFor(() => {
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "Monarch rejected credentials",
      );
    });
    expect(getStoredToken()).toBe("keep-me-token");
  });

  it("ignores delayed mount refreshJobs that settles after launching a new job", async () => {
    vi.useFakeTimers();
    let resolveDelayedActive!: (res: Response) => void;
    let delayedSignal: AbortSignal | undefined;
    let polledNewJob = 0;

    const delayedPromise = new Promise<Response>((resolve) => {
      resolveDelayedActive = resolve;
    });

    const otherActiveJob: SyncJobResponse = {
      job_id: "stale-other-job",
      provider: "costco",
      status: "running",
      dry_run: true,
      started_at: "2026-12-26T11:00:00Z",
      progress: {
        current_phase: "fetching_orders",
        total_orders: 0,
        processed_orders: 0,
        skipped_orders: 0,
        errored_orders: 0,
        last_update: "2026-12-26T11:00:00Z",
      },
    };

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => delayedPromise,
        allJobs: async () => jsonResponse({ jobs: [], count: 0 }),
        startSync: async () =>
          jsonResponse({ job_id: "new-job-1", provider: "walmart", status: "pending" }, 202),
        getJob: async (jobId) => {
          if (jobId === "new-job-1") {
            polledNewJob++;
            return jsonResponse({
              job_id: "new-job-1",
              provider: "walmart",
              status: "running",
              dry_run: true,
              started_at: "2026-12-26T12:00:00Z",
              progress: {
                current_phase: "processing_orders",
                total_orders: 3,
                processed_orders: 1,
                skipped_orders: 0,
                errored_orders: 0,
                last_update: "2026-12-26T12:00:01Z",
              },
            });
          }
          return jsonResponse({ ...otherActiveJob, job_id: jobId });
        },
      }),
    );

    const origFetch = globalThis.fetch;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        if (requestPath(input) === "/api/sync/active") {
          delayedSignal = init?.signal ?? undefined;
        }
        return origFetch(input, init);
      }),
    );

    mountAt("/sync");
    await waitForLauncher();

    findButton("Run dry-run sync").click();
    await vi.waitFor(() => {
      expect(polledNewJob).toBe(1);
      expect(document.body.textContent).toContain("new-job-1");
    });

    // Launching invalidated the mount refreshJobs request.
    expect(delayedSignal?.aborted).toBe(true);

    // Even when the stale response resolves afterwards with another job, new-job-1 stays active and keeps polling.
    resolveDelayedActive(jsonResponse({ jobs: [otherActiveJob], count: 1 }));
    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      expect(polledNewJob).toBe(2);
      expect(document.body.textContent).toContain("new-job-1");
      expect(document.body.textContent).not.toContain("stale-other-job");
    });
  });

  it("handles refreshJobs 500/503/404/network errors, preserves active jobs, and deduplicates terminal jobs", async () => {
    setStoredToken("jobs-token");
    const runningJob: SyncJobResponse = {
      job_id: "dup-job",
      provider: "costco",
      status: "running",
      dry_run: true,
      started_at: "2026-12-26T12:00:00Z",
      progress: {
        current_phase: "fetching_orders",
        total_orders: 0,
        processed_orders: 0,
        skipped_orders: 0,
        errored_orders: 0,
        last_update: "2026-12-26T12:00:00Z",
      },
    };
    const completedDup: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "dup-job",
    };

    // Case 1: activeRes says running while allRes already has completed -> appears only in Job reports.
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => jsonResponse({ jobs: [runningJob], count: 1 }),
        allJobs: async () => jsonResponse({ jobs: [completedDup], count: 1 }),
      }),
    );

    mountAt("/sync");
    await waitForLauncher();

    await vi.waitFor(() => {
      expect(document.body.querySelector("#active-jobs-heading")).toBeNull();
      expect(document.body.textContent).toContain("ORD-100");
    });

    // Case 2: 500 and network error preserve existing active job and surface alert.
    unmount();
    let refreshAttempt = 0;
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => {
          refreshAttempt++;
          if (refreshAttempt === 1) {
            return jsonResponse({ jobs: [runningJob], count: 1 });
          }
          if (refreshAttempt === 2) {
            return jsonResponse({ code: "internal_error", message: "db boom" }, 500);
          }
          throw new TypeError("network down");
        },
        allJobs: async () => {
          if (refreshAttempt === 1) {
            return jsonResponse({ jobs: [runningJob], count: 1 });
          }
          if (refreshAttempt === 2) {
            return jsonResponse({ code: "internal_error", message: "db boom" }, 500);
          }
          return jsonResponse({ code: "service_unavailable", message: "sync paused" }, 503);
        },
        startSync: async () =>
          jsonResponse({ code: "sync_conflict", message: "already running" }, 409),
        getJob: async () => jsonResponse(runningJob),
      }),
    );

    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("dup-job");
    });

    // Trigger 409 sync_conflict -> calls refreshJobs() (attempt 2: 500).
    findButton("Run dry-run sync").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Could not load jobs: db boom");
      expect(document.body.textContent).toContain("dup-job");
    });

    // Trigger manual Refresh active jobs -> calls refreshJobs() (attempt 3: network + 503).
    findButton("Refresh active jobs").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Could not load jobs: network down");
      expect(document.body.textContent).toContain("Sync status unavailable: sync paused");
      expect(document.body.textContent).toContain("dup-job");
    });
    expect(getStoredToken()).toBe("jobs-token");

    // Case 3: 404 unmounted /api/sync endpoints notice.
    unmount();
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => jsonResponse({ code: "not_found", message: "not found" }, 404),
        allJobs: async () => jsonResponse({ code: "not_found", message: "not found" }, 404),
      }),
    );

    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Sync endpoints are not mounted on this server.");
    });
  });

  it("handles pollOnce 500 transient errors and 404 job disappearance", async () => {
    vi.useFakeTimers();
    let getAttempts = 0;
    const activeJob: SyncJobResponse = {
      job_id: "job-transient",
      provider: "walmart",
      status: "running",
      dry_run: true,
      started_at: "2026-12-26T12:00:00Z",
      progress: {
        current_phase: "fetching_orders",
        total_orders: 0,
        processed_orders: 0,
        skipped_orders: 0,
        errored_orders: 0,
        last_update: "2026-12-26T12:00:00Z",
      },
    };

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => jsonResponse({ jobs: [activeJob], count: 1 }),
        getJob: async () => {
          getAttempts++;
          if (getAttempts === 1) {
            return jsonResponse({ code: "internal_error", message: "temporary failure" }, 500);
          }
          return jsonResponse({ code: "not_found", message: "missing" }, 404);
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(getAttempts).toBe(1);
      expect(document.body.textContent).toContain("Polling error: temporary failure");
      expect(document.body.textContent).toContain("job-transient");
    });

    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      expect(getAttempts).toBe(2);
      expect(document.body.textContent).toContain(
        "Polling error: Job job-transient is no longer available.",
      );
      expect(document.body.querySelector(".sync-job-list")).toBeNull();
    });
    expect(vi.getTimerCount()).toBe(0);
  });

  it("handles loadRuns 500, empty total, and past-end empty pagination without inverted ranges", async () => {
    let scenario: "error" | "zero" | "past_end" = "error";
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        runs: async () => {
          if (scenario === "error") {
            return jsonResponse({ code: "internal_error", message: "runs query failed" }, 500);
          }
          if (scenario === "zero") {
            return jsonResponse(makeRunList([], 0, 0, 20));
          }
          return jsonResponse(makeRunList([], 20, 20, 20));
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Could not load runs: runs query failed");
    });

    scenario = "zero";
    findButton("Refresh runs").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("0 runs");
      expect(document.body.textContent).toContain("No sync runs match the current filters.");
      expect(document.body.querySelector('[role="alert"]')).toBeNull();
    });

    scenario = "past_end";
    findButton("Refresh runs").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Showing 0 of 20");
      expect(document.body.textContent).not.toContain("21–20");
    });
  });

  it("handles listProviders 500 and cancelSyncJob 500 without clearing API token", async () => {
    setStoredToken("stay-token");
    const activeJob: SyncJobResponse = {
      job_id: "job-cancel-500",
      provider: "walmart",
      status: "running",
      dry_run: true,
      started_at: "2026-12-26T12:00:00Z",
      progress: {
        current_phase: "fetching_orders",
        total_orders: 0,
        processed_orders: 0,
        skipped_orders: 0,
        errored_orders: 0,
        last_update: "2026-12-26T12:00:00Z",
      },
    };

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        providers: async () =>
          jsonResponse({ code: "internal_error", message: "provider lookup broke" }, 500),
        activeJobs: async () => jsonResponse({ jobs: [activeJob], count: 1 }),
        getJob: async () => jsonResponse(activeJob),
        cancelJob: async () =>
          jsonResponse({ code: "internal_error", message: "cancel exploded" }, 500),
      }),
    );

    mountAt("/sync");
    await waitForLauncher();

    expect(document.body.textContent).toContain("Could not load providers: provider lookup broke");
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Cancel");
    });

    findButton("Cancel").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("cancel exploded");
    });
    expect(getStoredToken()).toBe("stay-token");
  });

  it("propagates 401 from refreshJobs, pollOnce, loadRuns, and cancelSyncJob and recovers on unlock", async () => {
    const activeJob: SyncJobResponse = {
      job_id: "job-auth",
      provider: "walmart",
      status: "running",
      dry_run: true,
      started_at: "2026-12-26T12:00:00Z",
      progress: {
        current_phase: "fetching_orders",
        total_orders: 0,
        processed_orders: 0,
        skipped_orders: 0,
        errored_orders: 0,
        last_update: "2026-12-26T12:00:00Z",
      },
    };

    // 1. refreshJobs 401 -> TokenPrompt -> unlock recovery unmounts alert and loads launcher.
    let unlocked = false;
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () =>
          unlocked
            ? jsonResponse({ jobs: [], count: 0 })
            : jsonResponse({ code: ErrCodeUnauthorized, message: "auth needed" }, 401),
      }),
    );

    mountAt("/sync");
    flush();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("API token required");
    });

    unlocked = true;
    setInputValue(
      document.body.querySelector("#api-token-input") as HTMLInputElement,
      "valid-new-token",
    );
    flush();
    findButton("Unlock").click();
    await waitForLauncher();
    expect(document.body.textContent).not.toContain("API token required");
    expect(document.body.querySelector('[role="alert"]')).toBeNull();

    // 2. pollOnce 401
    unmount();
    setStoredToken("expired");
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => jsonResponse({ jobs: [activeJob], count: 1 }),
        getJob: async () =>
          jsonResponse({ code: ErrCodeUnauthorized, message: "poll denied" }, 401),
      }),
    );
    mountAt("/sync");
    flush();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("API token required");
    });
    expect(getStoredToken()).toBeNull();

    // 3. loadRuns 401
    unmount();
    setStoredToken("expired-runs");
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        runs: async () => jsonResponse({ code: ErrCodeUnauthorized, message: "runs denied" }, 401),
      }),
    );
    mountAt("/sync");
    flush();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("API token required");
    });
    expect(getStoredToken()).toBeNull();

    // 4. cancelSyncJob 401
    unmount();
    setStoredToken("expired-cancel");
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => jsonResponse({ jobs: [activeJob], count: 1 }),
        getJob: async () => jsonResponse(activeJob),
        cancelJob: async () =>
          jsonResponse({ code: ErrCodeUnauthorized, message: "cancel denied" }, 401),
      }),
    );
    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Cancel");
    });
    findButton("Cancel").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("API token required");
    });
    expect(getStoredToken()).toBeNull();
  });

  it("falls back to comma-separated multi-target inputs when providerTargets is empty", async () => {
    let submittedBody: unknown;
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        providers: async () => jsonResponse({ providers: [], count: 0 }),
        startMultiSync: async (init) => {
          submittedBody = JSON.parse(String(init?.body));
          return jsonResponse(
            { job_id: "multi-fallback", provider: "all", status: "pending" },
            202,
          );
        },
        getJob: async (jobId) => jsonResponse({ ...multiCompletedJob, job_id: jobId }),
      }),
    );

    mountAt("/sync");
    await waitForLauncher();

    findButton("Multi-target").click();
    flush();
    setInputValue(
      document.body.querySelector("#sync-multi-providers") as HTMLInputElement,
      "costco, amazon:MyAcct",
    );
    setInputValue(
      document.body.querySelector("#sync-multi-exclude") as HTMLInputElement,
      "walmart, target",
    );
    flush();

    findButton("Run multi dry-run sync").click();
    await vi.waitFor(() => {
      expect(submittedBody).toEqual({
        providers: ["costco", "amazon:MyAcct"],
        exclude: ["walmart", "target"],
        dry_run: true,
        force: false,
        no_cache: false,
        fail_fast: false,
        verbose: false,
      });
    });
  });

  it("resets liveConfirmed when changing mode, provider, account, or enabling force", async () => {
    vi.stubGlobal("fetch", createBaseFetch());

    mountAt("/sync");
    await waitForLauncher();

    const dryRunBox = document.body.querySelector("#sync-dry-run") as HTMLInputElement;
    setCheckbox(dryRunBox, false);
    flush();

    // Switching mode clears live confirmation.
    findButton("Confirm live sync").click();
    flush();
    expect(findButton("Start live sync").disabled).toBe(false);
    findButton("Multi-target").click();
    flush();
    expect(findButton("Start multi live sync").disabled).toBe(true);

    // Switching back to Single target clears live confirmation too.
    findButton("Confirm live sync").click();
    flush();
    expect(findButton("Start multi live sync").disabled).toBe(false);
    findButton("Single target").click();
    flush();
    expect(findButton("Start live sync").disabled).toBe(true);

    // Changing provider clears live confirmation.
    findButton("Confirm live sync").click();
    flush();
    setInputValue(document.body.querySelector("#sync-provider") as HTMLSelectElement, "costco");
    flush();
    expect(findButton("Start live sync").disabled).toBe(true);

    // Changing account clears live confirmation and hides borrowed metadata for unmatched accounts.
    findButton("Confirm live sync").click();
    flush();
    expect(document.body.textContent).toContain("owner: Alice");
    setInputValue(document.body.querySelector("#sync-account") as HTMLInputElement, "business");
    flush();
    expect(findButton("Start live sync").disabled).toBe(true);
    expect(document.body.textContent).not.toContain("owner: Alice");

    // Enabling force clears live confirmation.
    findButton("Confirm live sync").click();
    flush();
    expect(findButton("Start live sync").disabled).toBe(false);
    setCheckbox(document.body.querySelector("#sync-force") as HTMLInputElement, true);
    flush();
    expect(findButton("Start live sync").disabled).toBe(true);
  });

  it("preserves mixed-case account prefill and ignores account when provider is missing or unknown", async () => {
    vi.stubGlobal("fetch", createBaseFetch());

    mountAt("/sync?provider=amazon:MyAccount");
    await waitForLauncher();
    expect((document.body.querySelector("#sync-provider") as HTMLSelectElement).value).toBe(
      "amazon",
    );
    expect((document.body.querySelector("#sync-account") as HTMLInputElement).value).toBe(
      "MyAccount",
    );

    // Fallback to costco (supports_accounts: true) so #sync-account renders and proves no leak.
    const costcoOnly: ProvidersResponse = {
      count: 1,
      providers: sampleProviders.providers.filter((p) => p.provider === "costco"),
    };
    unmount();
    vi.stubGlobal("fetch", createBaseFetch({ providers: async () => jsonResponse(costcoOnly) }));
    mountAt("/sync?provider=unknown_shop&account=wife");
    await waitForLauncher();
    expect((document.body.querySelector("#sync-provider") as HTMLSelectElement).value).toBe(
      "costco",
    );
    expect((document.body.querySelector("#sync-account") as HTMLInputElement).value).toBe("");

    unmount();
    mountAt("/sync?account=wife");
    await waitForLauncher();
    expect((document.body.querySelector("#sync-provider") as HTMLSelectElement).value).toBe(
      "costco",
    );
    expect((document.body.querySelector("#sync-account") as HTMLInputElement).value).toBe("");
  });

  it("ignores order_id prefill when provider is missing or unknown", async () => {
    const costcoOnly: ProvidersResponse = {
      count: 1,
      providers: sampleProviders.providers.filter((p) => p.provider === "costco"),
    };
    vi.stubGlobal("fetch", createBaseFetch({ providers: async () => jsonResponse(costcoOnly) }));

    mountAt("/sync?order_id=ORD-999");
    await waitForLauncher();
    expect((document.body.querySelector("#sync-provider") as HTMLSelectElement).value).toBe(
      "costco",
    );
    expect((document.body.querySelector("#sync-order-id") as HTMLInputElement).value).toBe("");

    unmount();
    mountAt("/sync?provider=unknown_shop&order_id=ORD-999");
    await waitForLauncher();
    expect((document.body.querySelector("#sync-provider") as HTMLSelectElement).value).toBe(
      "costco",
    );
    expect((document.body.querySelector("#sync-order-id") as HTMLInputElement).value).toBe("");

    unmount();
    mountAt("/sync?provider=costco&order_id=ORD-999");
    await waitForLauncher();
    expect((document.body.querySelector("#sync-provider") as HTMLSelectElement).value).toBe(
      "costco",
    );
    expect((document.body.querySelector("#sync-order-id") as HTMLInputElement).value).toBe(
      "ORD-999",
    );
  });

  it("resets liveConfirmed when editing orderId, Clear Order ID, lookbackDays, maxOrders, or multi-target selectors", async () => {
    vi.stubGlobal("fetch", createBaseFetch());

    // 1. Single-target scope inputs: orderId, lookbackDays, maxOrders.
    mountAt("/sync?provider=costco");
    await waitForLauncher();
    setCheckbox(document.body.querySelector("#sync-dry-run") as HTMLInputElement, false);
    flush();

    const confirmAndEditSingle = (edit: () => void) => {
      findButton("Confirm live sync").click();
      flush();
      expect(findButton("Start live sync").disabled).toBe(false);
      edit();
      flush();
      expect(findButton("Start live sync").disabled).toBe(true);
    };

    confirmAndEditSingle(() => {
      setInputValue(document.body.querySelector("#sync-order-id") as HTMLInputElement, "ORD-42");
    });
    confirmAndEditSingle(() => {
      setInputValue(document.body.querySelector("#sync-order-id") as HTMLInputElement, "");
    });
    confirmAndEditSingle(() => {
      setInputValue(document.body.querySelector("#sync-lookback-days") as HTMLInputElement, "90");
    });
    confirmAndEditSingle(() => {
      setInputValue(document.body.querySelector("#sync-max-orders") as HTMLInputElement, "5");
    });

    // 2. Walmart Clear Order ID button clears liveConfirmed.
    unmount();
    mountAt("/sync?provider=walmart&order_id=ORD-W1");
    await waitForLauncher();
    setCheckbox(document.body.querySelector("#sync-dry-run") as HTMLInputElement, false);
    flush();
    findButton("Confirm live sync").click();
    flush();
    expect(findButton("Start live sync").disabled).toBe(false);
    findButton("Clear Order ID").click();
    flush();
    expect((document.body.querySelector("#sync-order-id") as HTMLInputElement).value).toBe("");
    expect(findButton("Start live sync").disabled).toBe(true);

    // 3. Multi-target include/exclude checkboxes clear liveConfirmed.
    findButton("Multi-target").click();
    flush();
    const confirmAndEditMulti = (edit: () => void) => {
      findButton("Confirm live sync").click();
      flush();
      expect(findButton("Start multi live sync").disabled).toBe(false);
      edit();
      flush();
      expect(findButton("Start multi live sync").disabled).toBe(true);
    };

    const fieldsets = [...document.body.querySelectorAll("fieldset")];
    const includeCheckbox = fieldsets[0]?.querySelector(
      'input[type="checkbox"]',
    ) as HTMLInputElement;
    const excludeCheckbox = fieldsets[1]?.querySelector(
      'input[type="checkbox"]',
    ) as HTMLInputElement;
    confirmAndEditMulti(() => setCheckbox(includeCheckbox, true));
    confirmAndEditMulti(() => setCheckbox(excludeCheckbox, true));

    // 4. Multi-target fallback text inputs clear liveConfirmed.
    unmount();
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        providers: async () => jsonResponse({ providers: [], count: 0 }),
      }),
    );
    mountAt("/sync");
    await waitForLauncher();
    findButton("Multi-target").click();
    setCheckbox(document.body.querySelector("#sync-dry-run") as HTMLInputElement, false);
    flush();

    confirmAndEditMulti(() => {
      setInputValue(
        document.body.querySelector("#sync-multi-providers") as HTMLInputElement,
        "costco",
      );
    });
    confirmAndEditMulti(() => {
      setInputValue(
        document.body.querySelector("#sync-multi-exclude") as HTMLInputElement,
        "walmart",
      );
    });
  });

  it("stops polling and ignores stale running poll response after refreshJobs observes job terminal", async () => {
    vi.useFakeTimers();
    const runningJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "job-race",
      status: "running",
      completed_at: undefined,
      result: undefined,
      progress: {
        current_phase: "fetching_orders",
        total_orders: 2,
        processed_orders: 0,
        skipped_orders: 0,
        errored_orders: 0,
        last_update: "2026-12-26T12:00:01Z",
      },
    };
    const terminalJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "job-race",
      status: "completed",
    };

    let activeCall = 0;
    let getCalls = 0;
    let capturedSignal: AbortSignal | undefined;
    let resolveLatePoll!: (res: Response) => void;
    let latePollPromise!: Promise<Response>;

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => {
          activeCall++;
          if (activeCall === 1) {
            return jsonResponse({ jobs: [runningJob], count: 1 });
          }
          return jsonResponse({ jobs: [], count: 0 });
        },
        allJobs: async () => {
          if (activeCall === 1) {
            return jsonResponse({ jobs: [runningJob], count: 1 });
          }
          return jsonResponse({ jobs: [terminalJob], count: 1 });
        },
        startSync: async () =>
          jsonResponse({ code: "sync_conflict", message: "already running" }, 409),
        getJob: async (_jobId, init) => {
          getCalls++;
          capturedSignal = init?.signal as AbortSignal | undefined;
          latePollPromise = new Promise<Response>((resolve) => {
            resolveLatePoll = resolve;
          });
          return latePollPromise;
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(getCalls).toBe(1);
      expect(document.body.textContent).toContain("job-race");
    });

    // Trigger refreshJobs() via 409 sync_conflict while the first pollOnce GET is still in flight.
    findButton("Run dry-run sync").click();
    await vi.waitFor(() => {
      expect(activeCall).toBe(2);
      expect(document.body.querySelector("#active-jobs-heading")).toBeNull();
      expect(document.body.textContent).toContain("ORD-100");
    });

    expect(capturedSignal?.aborted).toBe(true);

    // Even if the stale poll ignores AbortSignal and resolves late with "running", it must not resurrect.
    resolveLatePoll(jsonResponse(runningJob));
    await latePollPromise;
    await vi.advanceTimersByTimeAsync(1000);
    flush();

    expect(document.body.querySelector("#active-jobs-heading")).toBeNull();
    expect(document.body.querySelector(".sync-job-list")).toBeNull();
    expect(getCalls).toBe(1);
    expect(vi.getTimerCount()).toBe(0);
  });

  it("keeps displayed runs page and retries the same offset when Next or Previous fails with 500", async () => {
    const requestedOffsets: number[] = [];
    const requestedProviders: (string | null)[] = [];
    let failNext = false;
    let failPrev = false;
    let failFilter = false;

    const page1Runs = Array.from({ length: 20 }, (_, i) => ({
      id: 100 - i,
      provider: "costco",
      started_at: "2026-12-25T10:00:00Z",
      completed_at: "2026-12-25T10:00:05Z",
      lookback_days: 30,
      dry_run: true,
      orders_found: 2,
      orders_processed: 2,
      orders_skipped: 0,
      orders_errored: 0,
      status: "completed",
    }));
    const page2Runs = [
      {
        id: 80,
        provider: "costco",
        started_at: "2026-12-20T10:00:00Z",
        completed_at: "2026-12-20T10:00:05Z",
        lookback_days: 30,
        dry_run: false,
        orders_found: 1,
        orders_processed: 1,
        orders_skipped: 0,
        orders_errored: 0,
        status: "completed",
      },
    ];

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        runs: async (url) => {
          const offset = Number(url.searchParams.get("offset") ?? "0");
          const provider = url.searchParams.get("provider");
          requestedOffsets.push(offset);
          requestedProviders.push(provider);

          if (failFilter && provider === "walmart") {
            return jsonResponse({ code: "internal_error", message: "filter boom" }, 500);
          }
          if (failNext && offset === 20) {
            return jsonResponse({ code: "internal_error", message: "page 2 boom" }, 500);
          }
          if (failPrev && offset === 0) {
            return jsonResponse({ code: "internal_error", message: "page 1 boom" }, 500);
          }
          if (offset === 0) {
            return jsonResponse(makeRunList(page1Runs, 21, 0, 20));
          }
          return jsonResponse(makeRunList(page2Runs, 21, 20, 20));
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Showing 1–20 of 21");
    });

    // Fail Next (offset=20); page 1 stays displayed, Previous stays disabled, retry still requests offset=20.
    failNext = true;
    findButton("Next").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Could not load runs: page 2 boom");
    });
    expect(document.body.textContent).toContain("Showing 1–20 of 21");
    expect(findButton("Previous").disabled).toBe(true);
    expect(findButton("Next").disabled).toBe(false);

    failNext = false;
    findButton("Next").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Showing 21–21 of 21");
      expect(document.body.textContent).toContain("#80");
      expect(document.body.querySelector('[role="alert"]')).toBeNull();
    });
    expect(requestedOffsets).toEqual([0, 20, 20]);
    expect(findButton("Previous").disabled).toBe(false);
    expect(findButton("Next").disabled).toBe(true);

    // Fail Previous (offset=0); page 2 stays displayed and retrying Previous still requests offset=0.
    failPrev = true;
    findButton("Previous").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Could not load runs: page 1 boom");
    });
    expect(document.body.textContent).toContain("Showing 21–21 of 21");
    expect(findButton("Previous").disabled).toBe(false);

    // Fail filter change from page 2; Refresh runs retries the failed filter and offset=0.
    failPrev = false;
    failFilter = true;
    setInputValue(
      document.body.querySelector("#runs-filter-provider") as HTMLSelectElement,
      "walmart",
    );
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Could not load runs: filter boom");
    });
    failFilter = false;
    findButton("Refresh runs").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Showing 1–20 of 21");
      expect(document.body.querySelector('[role="alert"]')).toBeNull();
    });
    expect(requestedOffsets.slice(-2)).toEqual([0, 0]);
    expect(requestedProviders.slice(-2)).toEqual(["walmart", "walmart"]);
  });

  it("resets liveConfirmed when toggling force, no_cache, or fail_fast", async () => {
    vi.stubGlobal("fetch", createBaseFetch());

    mountAt("/sync?provider=costco");
    await waitForLauncher();
    setCheckbox(document.body.querySelector("#sync-dry-run") as HTMLInputElement, false);
    flush();

    // Toggling no_cache clears confirmation.
    findButton("Confirm live sync").click();
    flush();
    expect(findButton("Start live sync").disabled).toBe(false);
    setCheckbox(document.body.querySelector("#sync-no-cache") as HTMLInputElement, true);
    flush();
    expect(findButton("Start live sync").disabled).toBe(true);

    // Toggling force on and off both clear confirmation.
    findButton("Confirm live sync").click();
    flush();
    setCheckbox(document.body.querySelector("#sync-force") as HTMLInputElement, true);
    flush();
    expect(findButton("Start live sync").disabled).toBe(true);
    findButton("Confirm live sync").click();
    flush();
    setCheckbox(document.body.querySelector("#sync-force") as HTMLInputElement, false);
    flush();
    expect(findButton("Start live sync").disabled).toBe(true);

    // Toggling fail_fast clears multi-target confirmation.
    findButton("Multi-target").click();
    flush();
    findButton("Confirm live sync").click();
    flush();
    expect(findButton("Start multi live sync").disabled).toBe(false);
    setCheckbox(document.body.querySelector("#sync-fail-fast") as HTMLInputElement, true);
    flush();
    expect(findButton("Start multi live sync").disabled).toBe(true);
  });

  it("keeps pollOnce refreshing the committed page after a failed filter change from page 2", async () => {
    vi.useFakeTimers();
    const runningJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "job-filter-race",
      status: "running",
      completed_at: undefined,
      result: undefined,
      progress: {
        current_phase: "fetching_orders",
        total_orders: 1,
        processed_orders: 0,
        skipped_orders: 0,
        errored_orders: 0,
        last_update: "2026-12-26T12:00:01Z",
      },
    };
    const doneJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "job-filter-race",
      status: "completed",
    };

    let pollCount = 0;
    const runQueries: Array<{ provider: string | null; offset: number }> = [];
    let failWalmart = true;

    const page1Runs = Array.from({ length: 20 }, (_, i) => ({
      id: 100 - i,
      provider: "costco",
      started_at: "2026-12-25T10:00:00Z",
      completed_at: "2026-12-25T10:00:05Z",
      lookback_days: 30,
      dry_run: true,
      orders_found: 1,
      orders_processed: 1,
      orders_skipped: 0,
      orders_errored: 0,
      status: "completed",
    }));
    const page2Runs = [
      {
        id: 80,
        provider: "costco",
        started_at: "2026-12-20T10:00:00Z",
        completed_at: "2026-12-20T10:00:05Z",
        lookback_days: 30,
        dry_run: false,
        orders_found: 1,
        orders_processed: 1,
        orders_skipped: 0,
        orders_errored: 0,
        status: "completed",
      },
    ];

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => jsonResponse({ jobs: [runningJob], count: 1 }),
        getJob: async () => {
          pollCount++;
          return jsonResponse(pollCount === 1 ? runningJob : doneJob);
        },
        runs: async (url) => {
          const provider = url.searchParams.get("provider");
          const offset = Number(url.searchParams.get("offset") ?? "0");
          runQueries.push({ provider, offset });
          if (failWalmart && provider === "walmart") {
            return jsonResponse({ code: "internal_error", message: "walmart failed" }, 500);
          }
          if (provider === "walmart") {
            return jsonResponse(makeRunList([], 0, 0, 20));
          }
          return jsonResponse(
            offset === 0 ? makeRunList(page1Runs, 21, 0, 20) : makeRunList(page2Runs, 21, 20, 20),
          );
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Showing 1–20 of 21");
      expect(pollCount).toBe(1);
    });

    // Advance to page 2, then fail a provider filter change to walmart (offset=0).
    findButton("Next").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Showing 21–21 of 21");
    });

    setInputValue(
      document.body.querySelector("#runs-filter-provider") as HTMLSelectElement,
      "walmart",
    );
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Could not load runs: walmart failed");
    });

    // Job completes via pollOnce: must refresh committed (provider=null, offset=20), NOT walmart+offset=20,
    // and must keep the failed-filter alert visible while the dropdown still reads "walmart".
    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      expect(pollCount).toBe(2);
      expect(runQueries.length).toBe(4);
      expect(document.body.textContent).toContain("Showing 21–21 of 21");
      const runsSection = document.body.querySelector("#run-history-heading")?.closest("section");
      expect(runsSection?.querySelector('[role="alert"]')?.textContent).toContain(
        "Could not load runs: walmart failed",
      );
      expect(
        (document.body.querySelector("#runs-filter-provider") as HTMLSelectElement).value,
      ).toBe("walmart");
    });
    expect(runQueries[3]).toEqual({ provider: null, offset: 20 });

    // Refresh runs must still retry the failed manual filter request (walmart, offset=0).
    failWalmart = false;
    findButton("Refresh runs").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("0 runs");
      const runsSection = document.body.querySelector("#run-history-heading")?.closest("section");
      expect(runsSection?.querySelector('[role="alert"]')).toBeNull();
      expect(
        (document.body.querySelector("#runs-filter-provider") as HTMLSelectElement).value,
      ).toBe("walmart");
    });
    expect(runQueries[4]).toEqual({ provider: "walmart", offset: 0 });
  });

  it("does not abort an in-flight user filter request when pollOnce sees a job complete", async () => {
    vi.useFakeTimers();
    const runningJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "job-inflight-filter",
      status: "running",
      completed_at: undefined,
      result: undefined,
      progress: {
        current_phase: "fetching_orders",
        total_orders: 1,
        processed_orders: 0,
        skipped_orders: 0,
        errored_orders: 0,
        last_update: "2026-12-26T12:00:01Z",
      },
    };
    const doneJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "job-inflight-filter",
      status: "completed",
    };

    let pollCount = 0;
    let walmartCalls = 0;
    let walmartSignal: AbortSignal | undefined;
    let resolveWalmart: ((res: Response) => void) | undefined;
    const runQueries: Array<{ provider: string | null; offset: number }> = [];

    const initialRun = {
      id: 200,
      provider: "costco",
      started_at: "2026-12-25T10:00:00Z",
      completed_at: "2026-12-25T10:00:05Z",
      lookback_days: 30,
      dry_run: true,
      orders_found: 1,
      orders_processed: 1,
      orders_skipped: 0,
      orders_errored: 0,
      status: "completed",
    };
    const completedWalmartRun = {
      id: 201,
      provider: "walmart",
      started_at: "2026-12-26T12:00:00Z",
      completed_at: "2026-12-26T12:00:05Z",
      lookback_days: 14,
      dry_run: true,
      orders_found: 1,
      orders_processed: 1,
      orders_skipped: 0,
      orders_errored: 0,
      status: "completed",
    };

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => jsonResponse({ jobs: [runningJob], count: 1 }),
        getJob: async () => {
          pollCount++;
          return jsonResponse(pollCount === 1 ? runningJob : doneJob);
        },
        runs: async (url, init) => {
          const provider = url.searchParams.get("provider");
          const offset = Number(url.searchParams.get("offset") ?? "0");
          runQueries.push({ provider, offset });
          if (provider === "walmart") {
            walmartCalls++;
            if (walmartCalls === 1) {
              walmartSignal = init?.signal ?? undefined;
              return new Promise<Response>((resolve) => {
                resolveWalmart = resolve;
              });
            }
            return jsonResponse(makeRunList([completedWalmartRun], 1, 0, 20));
          }
          return jsonResponse(makeRunList([initialRun], 1, 0, 20));
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("#200");
      expect(pollCount).toBe(1);
    });

    // Start a manual filter change and keep it in flight.
    setInputValue(
      document.body.querySelector("#runs-filter-provider") as HTMLSelectElement,
      "walmart",
    );
    await vi.waitFor(() => {
      expect(runQueries.length).toBe(2);
      expect(resolveWalmart).toBeDefined();
    });

    // Job completes while the user's filter request is still in flight.
    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      expect(pollCount).toBe(2);
      expect(document.body.querySelector("#active-jobs-heading")).toBeNull();
    });

    expect(walmartSignal?.aborted).toBe(false);
    expect(runQueries).toEqual([
      { provider: null, offset: 0 },
      { provider: "walmart", offset: 0 },
    ]);

    // Once the user's filter request settles, the deferred terminal-job refresh runs.
    resolveWalmart?.(jsonResponse(makeRunList([], 0, 0, 20)));
    await vi.waitFor(() => {
      expect(runQueries.length).toBe(3);
      expect(document.body.textContent).toContain("#201");
      expect(
        (document.body.querySelector("#runs-filter-provider") as HTMLSelectElement).value,
      ).toBe("walmart");
      const runsSection = document.body.querySelector("#run-history-heading")?.closest("section");
      expect(runsSection?.querySelector('[role="alert"]')).toBeNull();
    });
    expect(runQueries[2]).toEqual({ provider: "walmart", offset: 0 });
  });

  it("keeps failed pagination error and Refresh runs target consistent after pollOnce completes", async () => {
    vi.useFakeTimers();
    const runningJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "job-page-race",
      status: "running",
      completed_at: undefined,
      result: undefined,
      progress: {
        current_phase: "fetching_orders",
        total_orders: 1,
        processed_orders: 0,
        skipped_orders: 0,
        errored_orders: 0,
        last_update: "2026-12-26T12:00:01Z",
      },
    };
    const doneJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "job-page-race",
      status: "completed",
    };

    const page1Runs = Array.from({ length: 20 }, (_, i) => ({
      id: 100 - i,
      provider: "costco",
      started_at: "2026-12-25T10:00:00Z",
      completed_at: "2026-12-25T10:00:05Z",
      lookback_days: 30,
      dry_run: true,
      orders_found: 1,
      orders_processed: 1,
      orders_skipped: 0,
      orders_errored: 0,
      status: "completed",
    }));
    const page2Runs = [
      {
        id: 80,
        provider: "costco",
        started_at: "2026-12-20T10:00:00Z",
        completed_at: "2026-12-20T10:00:05Z",
        lookback_days: 30,
        dry_run: false,
        orders_found: 1,
        orders_processed: 1,
        orders_skipped: 0,
        orders_errored: 0,
        status: "completed",
      },
    ];

    let pollCount = 0;
    let failPage2 = true;
    const runQueries: Array<{ provider: string | null; offset: number }> = [];

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => jsonResponse({ jobs: [runningJob], count: 1 }),
        getJob: async () => {
          pollCount++;
          return jsonResponse(pollCount === 1 ? runningJob : doneJob);
        },
        runs: async (url) => {
          const provider = url.searchParams.get("provider");
          const offset = Number(url.searchParams.get("offset") ?? "0");
          runQueries.push({ provider, offset });
          if (failPage2 && offset === 20) {
            return jsonResponse({ code: "internal_error", message: "page 2 failed" }, 500);
          }
          return jsonResponse(
            offset === 0 ? makeRunList(page1Runs, 21, 0, 20) : makeRunList(page2Runs, 21, 20, 20),
          );
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Showing 1–20 of 21");
      expect(pollCount).toBe(1);
    });

    // Fail Next pagination request (offset=20) while staying on page 1.
    findButton("Next").click();
    flush();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Could not load runs: page 2 failed");
      expect(findButton("Refresh runs").disabled).toBe(false);
    });

    // Job completes via pollOnce: refreshes committed page 1 while keeping the failed-page alert.
    await vi.advanceTimersByTimeAsync(1000);
    await vi.waitFor(() => {
      expect(pollCount).toBe(2);
      expect(runQueries.length).toBe(3);
      expect(document.body.textContent).toContain("Showing 1–20 of 21");
      const runsSection = document.body.querySelector("#run-history-heading")?.closest("section");
      expect(runsSection?.querySelector('[role="alert"]')?.textContent).toContain(
        "Could not load runs: page 2 failed",
      );
      expect(findButton("Refresh runs").disabled).toBe(false);
    });
    expect(runQueries[2]).toEqual({ provider: null, offset: 0 });

    // Refresh runs retries the failed page 2 request and clears the alert.
    failPage2 = false;
    findButton("Refresh runs").click();
    flush();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Showing 21–21 of 21");
      expect(document.body.textContent).toContain("#80");
      const runsSection = document.body.querySelector("#run-history-heading")?.closest("section");
      expect(runsSection?.querySelector('[role="alert"]')).toBeNull();
    });
    expect(runQueries[3]).toEqual({ provider: null, offset: 20 });
  });

  it("uses visible filter values with offset 0 when paginating after a failed filter change", async () => {
    const page1Runs = Array.from({ length: 20 }, (_, i) => ({
      id: 100 - i,
      provider: "costco",
      started_at: "2026-12-25T10:00:00Z",
      completed_at: "2026-12-25T10:00:05Z",
      lookback_days: 30,
      dry_run: true,
      orders_found: 1,
      orders_processed: 1,
      orders_skipped: 0,
      orders_errored: 0,
      status: "completed",
    }));
    const page2Runs = [
      {
        id: 80,
        provider: "costco",
        started_at: "2026-12-20T10:00:00Z",
        completed_at: "2026-12-20T10:00:05Z",
        lookback_days: 30,
        dry_run: false,
        orders_found: 1,
        orders_processed: 1,
        orders_skipped: 0,
        orders_errored: 0,
        status: "completed",
      },
    ];

    let failWalmart = true;
    const runQueries: Array<{ provider: string | null; dryRun: string | null; offset: number }> =
      [];

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        runs: async (url) => {
          const provider = url.searchParams.get("provider");
          const dryRun = url.searchParams.get("dry_run");
          const offset = Number(url.searchParams.get("offset") ?? "0");
          runQueries.push({ provider, dryRun, offset });
          if (failWalmart && provider === "walmart") {
            return jsonResponse({ code: "internal_error", message: "walmart failed" }, 500);
          }
          if (provider === "walmart") {
            return jsonResponse(makeRunList([], 0, 0, 20));
          }
          return jsonResponse(
            offset === 0 ? makeRunList(page1Runs, 21, 0, 20) : makeRunList(page2Runs, 21, 20, 20),
          );
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Showing 1–20 of 21");
    });

    // From page 1: fail filter change to walmart, then click Next -> must stay on walmart with offset 0.
    setInputValue(
      document.body.querySelector("#runs-filter-provider") as HTMLSelectElement,
      "walmart",
    );
    flush();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Could not load runs: walmart failed");
      expect(findButton("Next").disabled).toBe(false);
    });

    findButton("Next").click();
    flush();
    await vi.waitFor(() => {
      expect(runQueries.length).toBe(3);
      expect(document.body.textContent).toContain("Could not load runs: walmart failed");
      expect(findButton("Refresh runs").disabled).toBe(false);
    });
    expect(runQueries[2]).toEqual({ provider: "walmart", dryRun: null, offset: 0 });
    expect((document.body.querySelector("#runs-filter-provider") as HTMLSelectElement).value).toBe(
      "walmart",
    );

    // Reset filter to All providers, go to page 2, fail walmart + dry_run=true, then click Previous.
    setInputValue(document.body.querySelector("#runs-filter-provider") as HTMLSelectElement, "");
    flush();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Showing 1–20 of 21");
      const runsSection = document.body.querySelector("#run-history-heading")?.closest("section");
      expect(runsSection?.querySelector('[role="alert"]')).toBeNull();
      expect(findButton("Next").disabled).toBe(false);
    });

    findButton("Next").click();
    flush();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Showing 21–21 of 21");
      expect(findButton("Previous").disabled).toBe(false);
    });

    setInputValue(
      document.body.querySelector("#runs-filter-provider") as HTMLSelectElement,
      "walmart",
    );
    flush();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Could not load runs: walmart failed");
      expect(findButton("Previous").disabled).toBe(false);
    });

    setInputValue(document.body.querySelector("#runs-filter-dry-run") as HTMLSelectElement, "true");
    flush();
    await vi.waitFor(() => {
      expect(runQueries.length).toBe(7);
      expect(document.body.textContent).toContain("Could not load runs: walmart failed");
      expect(findButton("Previous").disabled).toBe(false);
    });

    findButton("Previous").click();
    flush();
    await vi.waitFor(() => {
      expect(runQueries.length).toBe(8);
      expect(document.body.textContent).toContain("Could not load runs: walmart failed");
      expect(findButton("Refresh runs").disabled).toBe(false);
    });
    expect(runQueries[7]).toEqual({ provider: "walmart", dryRun: "true", offset: 0 });
    expect((document.body.querySelector("#runs-filter-provider") as HTMLSelectElement).value).toBe(
      "walmart",
    );
    expect((document.body.querySelector("#runs-filter-dry-run") as HTMLSelectElement).value).toBe(
      "true",
    );

    // Refresh runs must still target walmart + dry_run=true + offset 0.
    failWalmart = false;
    findButton("Refresh runs").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("0 runs");
      const runsSection = document.body.querySelector("#run-history-heading")?.closest("section");
      expect(runsSection?.querySelector('[role="alert"]')).toBeNull();
    });
    expect(runQueries[8]).toEqual({ provider: "walmart", dryRun: "true", offset: 0 });
  });

  it("clears pollError and refreshes runs when refreshJobs sees an active job become terminal", async () => {
    vi.useFakeTimers();
    const runningJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "job-refresh-term",
      status: "running",
      completed_at: undefined,
      result: undefined,
      progress: {
        current_phase: "fetching_orders",
        total_orders: 1,
        processed_orders: 0,
        skipped_orders: 0,
        errored_orders: 0,
        last_update: "2026-12-26T12:00:01Z",
      },
    };
    const doneJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "job-refresh-term",
      status: "completed",
    };

    let activeCall = 0;
    let runsCall = 0;
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => {
          activeCall++;
          return activeCall === 1
            ? jsonResponse({ jobs: [runningJob], count: 1 })
            : jsonResponse({ jobs: [], count: 0 });
        },
        allJobs: async () =>
          activeCall === 1
            ? jsonResponse({ jobs: [runningJob], count: 1 })
            : jsonResponse({ jobs: [doneJob], count: 1 }),
        getJob: async () =>
          jsonResponse({ code: "internal_error", message: "transient blip" }, 500),
        startSync: async () =>
          jsonResponse({ code: "sync_conflict", message: "already running" }, 409),
        runs: async () => {
          runsCall++;
          if (runsCall === 1) {
            return jsonResponse(makeRunList([], 0, 0, 20));
          }
          return jsonResponse(
            makeRunList(
              [
                {
                  id: 300,
                  provider: "costco",
                  started_at: "2026-12-26T12:00:00Z",
                  completed_at: "2026-12-26T12:00:10Z",
                  lookback_days: 30,
                  dry_run: true,
                  orders_found: 1,
                  orders_processed: 1,
                  orders_skipped: 0,
                  orders_errored: 0,
                  status: "completed",
                },
              ],
              1,
              0,
              20,
            ),
          );
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Polling error: transient blip");
      expect(document.body.textContent).toContain("0 runs");
    });

    // Trigger refreshJobs() via 409 sync_conflict; job is now terminal.
    findButton("Run dry-run sync").click();
    await vi.waitFor(() => {
      expect(document.body.querySelector("#active-jobs-heading")).toBeNull();
      expect(document.body.textContent).not.toContain("Polling error: transient blip");
      expect(document.body.textContent).toContain("#300");
      expect(runsCall).toBe(2);
    });
  });

  it("rejects malformed numeric lookback and max_orders inputs instead of defaulting", async () => {
    const startSyncMock = vi.fn(async () =>
      jsonResponse({ job_id: "should-not-run", provider: "walmart", status: "pending" }, 202),
    );
    vi.stubGlobal("fetch", createBaseFetch({ startSync: startSyncMock }));

    mountAt("/sync");
    await waitForLauncher();

    const lookbackInput = document.body.querySelector("#sync-lookback-days") as HTMLInputElement;
    const maxOrdersInput = document.body.querySelector("#sync-max-orders") as HTMLInputElement;

    for (const bad of ["1e", "--5", "1.2.3"]) {
      setInputValue(lookbackInput, bad);
      flush();
      findButton("Run dry-run sync").click();
      flush();
      expect(startSyncMock).not.toHaveBeenCalled();
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "Lookback days must be a whole number between 1 and 365.",
      );
    }

    setInputValue(lookbackInput, "14");
    setInputValue(maxOrdersInput, "1e");
    flush();
    findButton("Run dry-run sync").click();
    flush();
    expect(startSyncMock).not.toHaveBeenCalled();
    expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
      "Max orders must be a whole number between 0 and 1000.",
    );
  });

  it("hides account-specific metadata when blank account matches multiple targets", async () => {
    const multiAmazon: ProvidersResponse = {
      count: 2,
      providers: [
        {
          provider: "amazon",
          account: "husband",
          target: "amazon:husband",
          display_name: "Amazon (husband)",
          supports_accounts: true,
          enabled: true,
          configured: true,
          status: "configured",
          lookback_days: 14,
          max_orders: 0,
          owner: "Bob",
        },
        {
          provider: "amazon",
          account: "wife",
          target: "amazon:wife",
          display_name: "Amazon (wife)",
          supports_accounts: true,
          enabled: true,
          configured: false,
          status: "not_configured",
          lookback_days: 30,
          max_orders: 0,
          owner: "Alice",
          detail: "missing cookies",
          fix_hint: "Run itemize connect amazon --account wife",
        },
      ],
    };

    vi.stubGlobal("fetch", createBaseFetch({ providers: async () => jsonResponse(multiAmazon) }));

    mountAt("/sync?provider=amazon");
    await waitForLauncher();

    expect(document.body.textContent).toContain(
      "Select an account to view account-specific status",
    );
    expect(document.body.textContent).not.toContain("owner: Bob");
    expect(document.body.textContent).not.toContain("owner: Alice");

    setInputValue(document.body.querySelector("#sync-account") as HTMLInputElement, "wife");
    flush();
    expect(document.body.textContent).toContain("owner: Alice");
    expect(document.body.textContent).toContain("missing cookies");
    expect(document.body.textContent).toContain("Run itemize connect amazon --account wife");
  });

  it("distinguishes provider config lookback days from the 14d single-target default", async () => {
    vi.stubGlobal("fetch", createBaseFetch());

    mountAt("/sync?provider=costco");
    await waitForLauncher();

    expect(document.body.textContent).not.toContain("default lookback 30d");
    expect(document.body.textContent).toContain(
      "config lookback 30d; blank single-target runs use 14d",
    );
    expect(
      (document.body.querySelector("#sync-lookback-days") as HTMLInputElement).placeholder,
    ).toBe("14 (default)");
  });

  it("resets liveConfirmed and handles 409, 503, 400, 502, and 401 errors on multi-target sync", async () => {
    setStoredToken("multi-token-123");
    let mode: "ok" | "conflict" | "unavailable" | "bad_request" | "monarch_502" | "unauth" = "ok";
    let submittedBody: unknown;
    let activeJobsCalls = 0;

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        activeJobs: async () => {
          activeJobsCalls++;
          return jsonResponse({ jobs: [], count: 0 });
        },
        startMultiSync: async (init) => {
          submittedBody = JSON.parse(String(init?.body));
          switch (mode) {
            case "ok":
              return jsonResponse(
                { job_id: "multi-live-1", provider: "all", status: "pending" },
                202,
              );
            case "conflict":
              return jsonResponse(
                { code: "sync_conflict", message: "sync already running" },
                409,
                "Conflict",
              );
            case "unavailable":
              return jsonResponse(
                { code: ErrCodeNotConfigured, message: "LLM API key not configured" },
                503,
                "Service Unavailable",
              );
            case "bad_request":
              return jsonResponse(
                { code: "bad_request", message: "invalid provider target" },
                400,
                "Bad Request",
              );
            case "monarch_502":
              return jsonResponse(
                { code: "monarch_auth_failed", message: "Monarch session expired" },
                502,
                "Bad Gateway",
              );
            case "unauth":
              return jsonResponse(
                { code: ErrCodeUnauthorized, message: "token rejected" },
                401,
                "Unauthorized",
              );
          }
        },
        getJob: async (jobId) => jsonResponse({ ...multiCompletedJob, job_id: jobId }),
      }),
    );

    mountAt("/sync");
    await waitForLauncher();

    findButton("Multi-target").click();
    flush();
    setCheckbox(document.body.querySelector("#sync-dry-run") as HTMLInputElement, false);
    flush();
    expect(findButton("Start multi live sync").disabled).toBe(true);

    findButton("Confirm live sync").click();
    flush();
    expect(findButton("Start multi live sync").disabled).toBe(false);

    // 1. Live launch succeeds and resets liveConfirmed.
    findButton("Start multi live sync").click();
    await vi.waitFor(() => {
      expect(submittedBody).toMatchObject({ dry_run: false });
      expect(findButton("Start multi live sync").disabled).toBe(true);
      expect(document.body.textContent).toContain("multi-live-1");
    });

    const waitForIdleLaunch = async () => {
      const confirmBtn = Array.from(document.body.querySelectorAll("button")).find(
        (btn) => btn.textContent?.trim() === "Confirm live sync",
      );
      if (confirmBtn) {
        confirmBtn.click();
        flush();
      }
      await vi.waitFor(() => {
        expect(findButton("Start multi live sync").disabled).toBe(false);
      });
    };

    // 2. 409 sync_conflict triggers refreshJobs() and preserves token.
    const activeBeforeConflict = activeJobsCalls;
    mode = "conflict";
    await waitForIdleLaunch();
    findButton("Start multi live sync").click();
    await vi.waitFor(() => {
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "Another sync is already running: sync already running",
      );
      expect(activeJobsCalls).toBeGreaterThan(activeBeforeConflict);
    });
    expect(getStoredToken()).toBe("multi-token-123");

    // 3. 503 not_configured preserves token.
    mode = "unavailable";
    await waitForIdleLaunch();
    findButton("Start multi live sync").click();
    await vi.waitFor(() => {
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "Sync is currently unavailable: LLM API key not configured",
      );
    });
    expect(getStoredToken()).toBe("multi-token-123");

    // 4. 400 bad_request preserves token.
    mode = "bad_request";
    await waitForIdleLaunch();
    findButton("Start multi live sync").click();
    await vi.waitFor(() => {
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "Invalid sync request: invalid provider target",
      );
    });
    expect(getStoredToken()).toBe("multi-token-123");

    // 5. 502 monarch_auth_failed must NOT be treated as 401 or clear token.
    mode = "monarch_502";
    await waitForIdleLaunch();
    findButton("Start multi live sync").click();
    await vi.waitFor(() => {
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "Monarch session expired",
      );
    });
    expect(document.body.textContent).not.toContain("API token required");
    expect(getStoredToken()).toBe("multi-token-123");

    // 6. 401 unauthorized propagates to TokenPrompt and clears stored token.
    mode = "unauth";
    await waitForIdleLaunch();
    findButton("Start multi live sync").click();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("API token required");
    });
    expect(getStoredToken()).toBeNull();
  });

  it("links run history IDs and completed report run IDs to /orders?run_id=", async () => {
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        allJobs: async () => jsonResponse({ jobs: [singleCompletedJob], count: 1 }),
      }),
    );

    mountAt("/sync");
    await waitForLauncher();

    await vi.waitFor(() => {
      expect(document.body.querySelector('a[href="/orders?run_id=41"]')?.textContent).toBe("#41");
      expect(document.body.querySelector('a[href="/orders?run_id=40"]')?.textContent).toBe("#40");
      expect(document.body.querySelector('a[href="/orders?run_id=99"]')?.textContent).toBe(
        "run #99",
      );
      expect(document.body.querySelector('a[href="/orders?needs_review=true"]')?.textContent).toBe(
        "Review queue",
      );
    });
  });

  it("supports inline dry-run item overrides, save-to-cache, and two-step staged proposal apply with live polling", async () => {
    let categoriesCalls = 0;
    let putCacheBody: unknown;
    let applyBody: unknown;
    let applyFinished = false;

    const baseResult = singleCompletedJob.result;
    const baseOrderReport = baseResult?.order_reports[0];
    if (!baseResult || !baseOrderReport) {
      throw new Error("missing base fixture");
    }

    const baseProposal = {
      status: "ready",
      proposal_hash: "sha256-deadbeef",
      staged_at: "2026-12-26T12:00:10Z",
      expires_at: "2026-12-26T12:30:00Z",
      applicable_orders: 1,
    };

    const stagedDryRunJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "dry-staged-1",
      staged_proposal: baseProposal,
      result: {
        ...baseResult,
        order_reports: [
          {
            ...baseOrderReport,
            splits: [
              {
                category_id: "cat-groceries",
                category_name: "Groceries",
                amount: 54.5,
                items: [
                  {
                    item_index: 0,
                    name: "Coffee Beans",
                    price: 24.5,
                    quantity: 1,
                    source: "cache",
                    cache_source: "user",
                    confidence: 0.92,
                    needs_review: false,
                  },
                  {
                    item_index: 1,
                    name: "Sparkling Water",
                    price: 30,
                    quantity: 2,
                    source: "llm",
                    confidence_unknown: true,
                    needs_review: true,
                  },
                ],
              },
            ],
          },
        ],
      },
    };

    const appliedLiveJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "apply-live-1",
      source_job_id: "dry-staged-1",
      dry_run: false,
      status: "completed",
    };

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        allJobs: async () => jsonResponse({ jobs: [stagedDryRunJob], count: 1 }),
        categories: async () => {
          categoriesCalls += 1;
          return jsonResponse({
            count: 2,
            categories: [
              { id: "cat-groceries", name: "Groceries", eligible: true },
              { id: "cat-home", name: "Home Improvement", eligible: true },
            ],
          });
        },
        putCache: async (init) => {
          putCacheBody = JSON.parse(String(init?.body ?? "{}"));
          return jsonResponse({
            entry: {
              cache_key: "sparkling water",
              item_name: "Sparkling Water",
              category_id: "cat-home",
              category_name: "Home Improvement",
              source: "user",
              confidence: 1,
              needs_review: false,
              hit_count: 1,
              created_at: "2026-12-26T12:00:00Z",
              updated_at: "2026-12-26T12:00:00Z",
              last_used_at: "2026-12-26T12:00:00Z",
            },
          });
        },
        applyProposal: async (jobId, init) => {
          expect(jobId).toBe("dry-staged-1");
          applyBody = JSON.parse(String(init?.body ?? "{}"));
          return jsonResponse(
            {
              job_id: "apply-live-1",
              source_job_id: "dry-staged-1",
              provider: "costco",
              account: "personal",
              status: "pending",
            },
            202,
          );
        },
        getJob: async (jobId) => {
          if (jobId === "apply-live-1") {
            applyFinished = true;
            return jsonResponse(appliedLiveJob);
          }
          if (jobId === "dry-staged-1") {
            return jsonResponse({
              ...stagedDryRunJob,
              staged_proposal: {
                ...baseProposal,
                status: applyFinished ? "applied" : "ready",
                applied_job_id: applyFinished ? "apply-live-1" : undefined,
                applied_at: applyFinished ? "2026-12-26T12:01:00Z" : undefined,
              },
            });
          }
          throw new Error(`unexpected jobId: ${jobId}`);
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Ready to apply");
      expect(document.body.textContent).toContain("1 applicable order");
    });
    // Eligible categories are lazily fetched only on Edit click, never on mount.
    expect(categoriesCalls).toBe(0);

    // 1. Edit Sparkling Water -> Save to cache (PUT /api/cache).
    document.body
      .querySelector<HTMLButtonElement>('button[aria-label="Edit category for Sparkling Water"]')
      ?.click();
    flush();

    await vi.waitFor(() => {
      expect(categoriesCalls).toBe(1);
      expect(
        document.body.querySelector<HTMLSelectElement>(
          'select[aria-label="Override category for Sparkling Water"]',
        ),
      ).not.toBeNull();
    });

    setInputValue(
      document.body.querySelector<HTMLSelectElement>(
        'select[aria-label="Override category for Sparkling Water"]',
      ) as HTMLSelectElement,
      "cat-home",
    );
    flush();
    findButton("Save to cache").click();
    flush();

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain(
        'Saved user cache override for "Sparkling Water" → Home Improvement.',
      );
    });
    expect(putCacheBody).toEqual({
      item_name: "Sparkling Water",
      category_id: "cat-home",
      category_name: "Home Improvement",
    });

    // 2. Stage override for apply, reset it, then re-stage it.
    document.body
      .querySelector<HTMLButtonElement>('button[aria-label="Edit category for Sparkling Water"]')
      ?.click();
    flush();
    setInputValue(
      document.body.querySelector<HTMLSelectElement>(
        'select[aria-label="Override category for Sparkling Water"]',
      ) as HTMLSelectElement,
      "cat-home",
    );
    flush();
    findButton("Set override").click();
    flush();

    expect(document.body.textContent).toContain("override → Home Improvement");
    expect(document.body.textContent).toContain("1 override staged");

    document.body
      .querySelector<HTMLButtonElement>('button[aria-label="Reset override for Sparkling Water"]')
      ?.click();
    flush();
    expect(document.body.textContent).not.toContain("1 override staged");

    document.body
      .querySelector<HTMLButtonElement>('button[aria-label="Edit category for Sparkling Water"]')
      ?.click();
    flush();
    setInputValue(
      document.body.querySelector<HTMLSelectElement>(
        'select[aria-label="Override category for Sparkling Water"]',
      ) as HTMLSelectElement,
      "cat-home",
    );
    flush();
    findButton("Set override").click();
    flush();

    // 3. Two-step confirm-apply flow -> POST /api/sync/dry-staged-1/apply -> polls live job & refreshes dry-run job.
    findButton("Review & apply to Monarch…").click();
    flush();
    expect(document.body.querySelector('[aria-label="Confirm apply"]')?.textContent).toContain(
      "Apply 1 staged order with 1 category override directly to Monarch Money?",
    );

    findButton("Confirm apply to Monarch").click();
    flush();

    await vi.waitFor(() => {
      expect(applyBody).toEqual({
        proposal_hash: "sha256-deadbeef",
        confirm: true,
        save_overrides: true,
        overrides: [
          {
            order_id: "ORD-100",
            provider: "costco",
            account: "personal",
            kind: "order",
            item_name: "Sparkling Water",
            item_index: 1,
            category_id: "cat-home",
            category_name: "Home Improvement",
          },
        ],
      });
      expect(document.body.textContent).toContain("apply-live-1");
    });

    // Switch back to the dry-run job tab and verify it refreshed to Applied to Monarch.
    await vi.waitFor(() => {
      const dryTab = Array.from(
        document.body.querySelectorAll<HTMLButtonElement>(
          '[aria-label="Completed jobs"] [role="tab"]',
        ),
      ).find((el) => el.textContent?.includes("dry-run"));
      expect(dryTab).toBeDefined();
      dryTab?.click();
      flush();
      expect(document.body.textContent).toContain("Applied to Monarch");
      expect(document.body.textContent).toContain("View live apply report");
    });
  });

  it("handles 409 proposal conflict codes, 502 monarch_auth_failed, and 401 on staged apply", async () => {
    setStoredToken("staged-apply-token");
    const stagedDryRunJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "dry-err-1",
      staged_proposal: {
        status: "ready",
        proposal_hash: "sha256-err",
        staged_at: "2026-12-26T12:00:10Z",
        expires_at: "2026-12-26T12:30:00Z",
        applicable_orders: 1,
      },
    };

    type ApplyErrMode = "expired" | "stale" | "already_applied" | "monarch_502" | "unauth";
    let allJobsCalls = 0;
    let mode: ApplyErrMode = "expired";

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        allJobs: async () => {
          allJobsCalls += 1;
          return jsonResponse({ jobs: [stagedDryRunJob], count: 1 });
        },
        applyProposal: async () => {
          switch (mode) {
            case "expired":
              return jsonResponse(
                { code: ErrCodeProposalExpired, message: "proposal TTL elapsed" },
                409,
              );
            case "stale":
              return jsonResponse(
                { code: ErrCodeProposalStale, message: "proposal hash mismatch" },
                409,
              );
            case "already_applied":
              return jsonResponse(
                { code: ErrCodeProposalAlreadyApplied, message: "already applied by apply-0" },
                409,
              );
            case "monarch_502":
              return jsonResponse(
                { code: ErrCodeMonarchAuthFailed, message: "Monarch session expired" },
                502,
              );
            case "unauth":
              return jsonResponse({ code: ErrCodeUnauthorized, message: "bad token" }, 401);
          }
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Review & apply to Monarch…");
    });

    const triggerApply = () => {
      findButton("Review & apply to Monarch…").click();
      flush();
      findButton("Confirm apply to Monarch").click();
      flush();
    };

    const cases: Array<{
      nextMode: ApplyErrMode;
      expectedText: string;
      expectsRefresh: boolean;
    }> = [
      {
        nextMode: "expired",
        expectedText: "Staged dry-run expired: proposal TTL elapsed",
        expectsRefresh: true,
      },
      {
        nextMode: "stale",
        expectedText: "Staged dry-run is stale: proposal hash mismatch",
        expectsRefresh: true,
      },
      {
        nextMode: "already_applied",
        expectedText: "Proposal already applied: already applied by apply-0",
        expectsRefresh: true,
      },
      {
        nextMode: "monarch_502",
        expectedText:
          "Monarch authentication failed: Monarch session expired. Local API token preserved.",
        expectsRefresh: false,
      },
    ];

    for (const tc of cases) {
      const callsBefore = allJobsCalls;
      mode = tc.nextMode;
      triggerApply();
      await vi.waitFor(() => {
        expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
          tc.expectedText,
        );
      });
      if (tc.expectsRefresh) {
        await vi.waitFor(() => {
          expect(allJobsCalls).toBeGreaterThan(callsBefore);
        });
      }
      expect(document.body.querySelector('[aria-label="Confirm apply"]')).toBeNull();
      expect(getStoredToken()).toBe("staged-apply-token");
    }

    // 401 clears stored token and triggers TokenPrompt.
    mode = "unauth";
    triggerApply();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("API token required");
    });
    expect(getStoredToken()).toBeNull();
  });

  it("keeps 409 apply alert visible after status transitions to expired, reflects applying immediately on 202, and disables sibling cache saves while one is in flight", async () => {
    let proposalStatus: "ready" | "expired" = "ready";
    let putCount = 0;
    let resolvePut!: (res: Response) => void;
    const putDeferred = new Promise<Response>((r) => {
      resolvePut = r;
    });
    let resolveApply!: (res: Response) => void;
    const applyDeferred = new Promise<Response>((r) => {
      resolveApply = r;
    });

    const baseResult = singleCompletedJob.result;
    const baseOrderReport = baseResult?.order_reports[0];
    if (!baseResult || !baseOrderReport) {
      throw new Error("missing base fixture");
    }

    const makeDryJob = (): SyncJobResponse => ({
      ...singleCompletedJob,
      job_id: "dry-race-1",
      staged_proposal: {
        status: proposalStatus,
        proposal_hash: "sha256-race",
        staged_at: "2026-12-26T12:00:10Z",
        expires_at: "2026-12-26T12:30:00Z",
        applicable_orders: 1,
      },
      result: baseResult,
    });

    let applyMode: "expired_transition" | "in_flight_202" = "in_flight_202";
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        allJobs: async () => jsonResponse({ jobs: [makeDryJob()], count: 1 }),
        putCache: async () => {
          putCount += 1;
          return putDeferred;
        },
        applyProposal: async () => {
          if (applyMode === "expired_transition") {
            proposalStatus = "expired";
            return jsonResponse(
              { code: ErrCodeProposalExpired, message: "proposal TTL elapsed" },
              409,
            );
          }
          return applyDeferred;
        },
        getJob: async (jobId) =>
          jsonResponse({
            ...singleCompletedJob,
            job_id: jobId,
            source_job_id: "dry-race-1",
            dry_run: false,
            status: "running",
          }),
      }),
    );

    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Ready to apply");
    });

    // 1. Open editors for two items and start Save to cache on Item A -> Item B's Save to cache must disable.
    document.body
      .querySelector<HTMLButtonElement>('button[aria-label="Edit category for Coffee Beans"]')
      ?.click();
    flush();
    await vi.waitFor(() => {
      expect(
        document.body.querySelector<HTMLSelectElement>(
          'select[aria-label="Override category for Coffee Beans"]',
        ),
      ).not.toBeNull();
    });
    setInputValue(
      document.body.querySelector<HTMLSelectElement>(
        'select[aria-label="Override category for Coffee Beans"]',
      ) as HTMLSelectElement,
      "cat-home",
    );
    flush();

    findButton("Save to cache").click();
    flush();
    expect(document.body.textContent).toContain("Saving…");

    // While Item A's PUT is still in flight, open Item B (Sparkling Water) and assert its Save to cache is disabled.
    document.body
      .querySelector<HTMLButtonElement>('button[aria-label="Edit category for Sparkling Water"]')
      ?.click();
    flush();
    setInputValue(
      document.body.querySelector<HTMLSelectElement>(
        'select[aria-label="Override category for Sparkling Water"]',
      ) as HTMLSelectElement,
      "cat-home",
    );
    flush();
    const siblingSaveBtn = findButton("Save to cache");
    expect(siblingSaveBtn.disabled).toBe(true);
    siblingSaveBtn.click();
    flush();
    expect(putCount).toBe(1);

    // Resolve Item A's in-flight cache save -> notice appears and Item B's Save to cache re-enables.
    resolvePut(
      jsonResponse({
        entry: {
          cache_key: "coffee beans",
          item_name: "Coffee Beans",
          category_id: "cat-home",
          category_name: "Home Improvement",
          source: "user",
          confidence: 1,
          needs_review: false,
          hit_count: 1,
          created_at: "2026-12-26T12:00:00Z",
          updated_at: "2026-12-26T12:00:00Z",
          last_used_at: "2026-12-26T12:00:00Z",
        },
      }),
    );
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain(
        'Saved user cache override for "Coffee Beans" → Home Improvement.',
      );
      expect(findButton("Save to cache").disabled).toBe(false);
    });
    findButton("Cancel").click();
    flush();

    // 2. While apply submission is in flight, Edit buttons are disabled; on 202 Accepted, dry-run transitions immediately to Applying.
    findButton("Review & apply to Monarch…").click();
    flush();
    findButton("Confirm apply to Monarch").click();
    flush();

    const editBtnWhileApplying = document.body.querySelector<HTMLButtonElement>(
      'button[aria-label="Edit category for Coffee Beans"]',
    );
    expect(editBtnWhileApplying?.disabled).toBe(true);

    resolveApply(
      jsonResponse(
        {
          job_id: "apply-running-1",
          source_job_id: "dry-race-1",
          provider: "costco",
          account: "personal",
          status: "pending",
          proposal_hash: "sha256-race",
        },
        202,
      ),
    );
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Applying staged proposal to Monarch");
      expect(document.body.textContent).not.toContain("Ready to apply");
    });

    // 3. Remount and verify 409 transitioning proposal status to expired keeps alert visible.
    unmount();
    proposalStatus = "ready";
    applyMode = "expired_transition";
    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Review & apply to Monarch…");
    });
    findButton("Review & apply to Monarch…").click();
    flush();
    findButton("Confirm apply to Monarch").click();
    flush();

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Staged proposal is expired.");
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "Staged dry-run expired: proposal TTL elapsed",
      );
    });
  });

  it("recovers from dry-run editor category 502 and cache PUT 500 errors, and clears token on 401", async () => {
    setStoredToken("editor-token-1");
    let catAttempt = 0;
    let putAttempt = 0;
    const baseRes = singleCompletedJob.result;
    if (!baseRes) {
      throw new Error("missing base fixture");
    }
    const cleanDryJob: SyncJobResponse = {
      ...singleCompletedJob,
      result: { ...baseRes, non_order_errors: [] },
    };

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        allJobs: async () => jsonResponse({ jobs: [cleanDryJob], count: 1 }),
        categories: async () => {
          catAttempt += 1;
          if (catAttempt === 1) {
            return jsonResponse(
              { code: ErrCodeMonarchAuthFailed, message: "Monarch login expired" },
              502,
            );
          }
          return jsonResponse({
            count: 2,
            categories: [
              { id: "cat-groceries", name: "Groceries", eligible: true },
              { id: "cat-home", name: "Home Improvement", eligible: true },
            ],
          });
        },
        putCache: async () => {
          putAttempt += 1;
          if (putAttempt === 1) {
            return jsonResponse({ code: "internal_error", message: "sqlite write failed" }, 500);
          }
          if (putAttempt === 2) {
            return jsonResponse({
              entry: {
                cache_key: "sparkling water",
                item_name: "Sparkling Water",
                category_id: "cat-home",
                category_name: "Home Improvement",
                source: "user",
                confidence: 1,
                needs_review: false,
                hit_count: 1,
                created_at: "2026-12-26T12:00:00Z",
                updated_at: "2026-12-26T12:00:00Z",
                last_used_at: "2026-12-26T12:00:00Z",
              },
            });
          }
          return jsonResponse({ code: ErrCodeUnauthorized, message: "token rejected" }, 401);
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Sparkling Water");
    });

    // 1. Category load fails with 502 -> token preserved, Retry categories recovers cleanly.
    document.body
      .querySelector<HTMLButtonElement>('button[aria-label="Edit category for Sparkling Water"]')
      ?.click();
    flush();
    await vi.waitFor(() => {
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "Monarch authentication failed: Monarch login expired. Local API token preserved.",
      );
    });
    expect(getStoredToken()).toBe("editor-token-1");

    findButton("Retry categories").click();
    flush();
    await vi.waitFor(() => {
      expect(document.body.querySelector('[role="alert"]')).toBeNull();
      expect(
        document.body.querySelector<HTMLSelectElement>(
          'select[aria-label="Override category for Sparkling Water"]',
        ),
      ).not.toBeNull();
    });

    // 2. PUT /api/cache fails with 500 -> editor stays open, retry succeeds and unmounts alert.
    setInputValue(
      document.body.querySelector<HTMLSelectElement>(
        'select[aria-label="Override category for Sparkling Water"]',
      ) as HTMLSelectElement,
      "cat-home",
    );
    flush();
    findButton("Save to cache").click();
    flush();

    await vi.waitFor(() => {
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "sqlite write failed",
      );
    });
    expect(
      document.body.querySelector<HTMLSelectElement>(
        'select[aria-label="Override category for Sparkling Water"]',
      ),
    ).not.toBeNull();
    expect(getStoredToken()).toBe("editor-token-1");

    findButton("Save to cache").click();
    flush();
    await vi.waitFor(() => {
      expect(document.body.querySelector('[role="alert"]')).toBeNull();
      expect(document.body.textContent).toContain(
        'Saved user cache override for "Sparkling Water" → Home Improvement.',
      );
    });

    // 3. Subsequent 401 on PUT /api/cache clears stored token and opens TokenPrompt.
    document.body
      .querySelector<HTMLButtonElement>('button[aria-label="Edit category for Coffee Beans"]')
      ?.click();
    flush();
    setInputValue(
      document.body.querySelector<HTMLSelectElement>(
        'select[aria-label="Override category for Coffee Beans"]',
      ) as HTMLSelectElement,
      "cat-home",
    );
    flush();
    findButton("Save to cache").click();
    flush();

    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("API token required");
    });
    expect(getStoredToken()).toBeNull();
  });

  it("surfaces failed source-proposal refresh after apply completes and recovers via Retry status refresh", async () => {
    let sourceGetCount = 0;
    const baseProposal = {
      status: "ready",
      proposal_hash: "sha256-src-err",
      staged_at: "2026-12-26T12:00:10Z",
      expires_at: "2026-12-26T12:30:00Z",
      applicable_orders: 1,
    };
    const baseRes = singleCompletedJob.result;
    if (!baseRes) {
      throw new Error("missing base fixture");
    }
    const cleanRes = { ...baseRes, non_order_errors: [] };
    const dryJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "dry-src-1",
      staged_proposal: baseProposal,
      result: cleanRes,
    };
    const liveDone: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "apply-src-1",
      source_job_id: "dry-src-1",
      dry_run: false,
      status: "completed",
      result: cleanRes,
    };

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        allJobs: async () => jsonResponse({ jobs: [dryJob], count: 1 }),
        applyProposal: async () =>
          jsonResponse(
            {
              job_id: "apply-src-1",
              source_job_id: "dry-src-1",
              provider: "costco",
              account: "personal",
              status: "pending",
              proposal_hash: "sha256-src-err",
            },
            202,
          ),
        getJob: async (jobId) => {
          if (jobId === "apply-src-1") {
            return jsonResponse(liveDone);
          }
          if (jobId === "dry-src-1") {
            sourceGetCount += 1;
            if (sourceGetCount === 1) {
              return jsonResponse(
                { code: "internal_error", message: "temporary backend hiccup" },
                500,
              );
            }
            return jsonResponse({
              ...dryJob,
              staged_proposal: {
                ...baseProposal,
                status: "applied",
                applied_job_id: "apply-src-1",
                applied_at: "2026-12-26T12:01:00Z",
              },
            });
          }
          throw new Error(`unexpected jobId: ${jobId}`);
        },
      }),
    );

    mountAt("/sync");
    await waitForLauncher();
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("Review & apply to Monarch…");
    });

    findButton("Review & apply to Monarch…").click();
    flush();
    findButton("Confirm apply to Monarch").click();
    flush();

    // Wait for live apply job to finish and source refresh attempt #1 to fail.
    await vi.waitFor(() => {
      expect(sourceGetCount).toBe(1);
    });

    // Switch back to the dry-run job tab -> shows Applying + recoverable refresh error alert.
    const dryTab = Array.from(
      document.body.querySelectorAll<HTMLButtonElement>(
        '[aria-label="Completed jobs"] [role="tab"]',
      ),
    ).find((el) => el.textContent?.includes("dry-run"));
    expect(dryTab).toBeDefined();
    dryTab?.click();
    flush();

    await vi.waitFor(() => {
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain(
        "Could not refresh proposal status: temporary backend hiccup",
      );
    });

    // Clicking Retry status refresh recovers to Applied to Monarch and unmounts the error alert.
    findButton("Retry status refresh").click();
    flush();

    await vi.waitFor(() => {
      expect(document.body.querySelector('[role="alert"]')).toBeNull();
      expect(document.body.textContent).toContain("Applied to Monarch");
    });
  });

  it("suppresses empty staged proposal panels for unknown statuses, supports staged status, hides empty Active jobs, and auto-opens Advanced disclosure on prefill", async () => {
    const unknownProposalJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "dry-unknown-status",
      staged_proposal: {
        status: "not_applicable",
        proposal_hash: "sha256-none",
        staged_at: "2026-12-26T12:00:10Z",
        expires_at: "2026-12-26T12:30:00Z",
        applicable_orders: 0,
      },
    };
    const stagedProposalJob: SyncJobResponse = {
      ...singleCompletedJob,
      job_id: "dry-staged-status",
      staged_proposal: {
        status: "staged",
        proposal_hash: "sha256-staged",
        staged_at: "2026-12-26T12:00:10Z",
        expires_at: "2026-12-26T12:30:00Z",
        applicable_orders: 2,
      },
    };

    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        allJobs: async () =>
          jsonResponse({ jobs: [unknownProposalJob, stagedProposalJob], count: 2 }),
      }),
    );

    mountAt("/sync");
    await waitForLauncher();

    // Zero active jobs -> Active jobs section is hidden.
    expect(document.body.querySelector("#active-jobs-heading")).toBeNull();

    // No advanced URL prefills -> <details class="sync-advanced"> starts closed.
    const advDetails = document.body.querySelector<HTMLDetailsElement>("details.sync-advanced");
    expect(advDetails).not.toBeNull();
    expect(advDetails?.open).toBe(false);

    // Unknown proposal status must NOT render an empty .sync-staged-panel container.
    await vi.waitFor(() => {
      expect(document.body.textContent).toContain("dry-unknown-status");
    });
    expect(document.body.querySelector(".sync-staged-panel")).toBeNull();

    // Switching to the "staged" job renders the ready proposal action panel cleanly.
    const jobTabs = Array.from(
      document.body.querySelectorAll<HTMLButtonElement>(
        '[aria-label="Completed jobs"] [role="tab"]',
      ),
    );
    expect(jobTabs.length).toBe(2);
    jobTabs[1]?.click();
    flush();

    await vi.waitFor(() => {
      const panel = document.body.querySelector(".sync-staged-panel");
      expect(panel).not.toBeNull();
      expect(panel?.textContent).toContain("Ready to apply");
      expect(panel?.textContent).toContain("2 applicable orders");
    });

    // Remount with URL query params prefilling an advanced field -> disclosure auto-opens.
    dispose?.();
    dispose = undefined;
    document.body.replaceChildren();

    mountAt("/sync?provider=costco&account=biz&max_orders=5");
    await waitForLauncher();

    const prefilledDetails =
      document.body.querySelector<HTMLDetailsElement>("details.sync-advanced");
    expect(prefilledDetails?.open).toBe(true);
    expect((document.body.querySelector("#sync-account") as HTMLInputElement).value).toBe("biz");
    expect((document.body.querySelector("#sync-max-orders") as HTMLInputElement).value).toBe("5");

    // Validation failure on an advanced field reopens a closed disclosure; fixing it succeeds cleanly.
    let startCalls = 0;
    vi.stubGlobal(
      "fetch",
      createBaseFetch({
        startSync: async () => {
          startCalls += 1;
          return jsonResponse(
            { job_id: "job-fixed-1", provider: "costco", status: "running" },
            202,
            "Accepted",
          );
        },
        getJob: async () => jsonResponse(singleCompletedJob),
      }),
    );

    const maxInput = document.body.querySelector<HTMLInputElement>("#sync-max-orders");
    if (maxInput) {
      maxInput.value = "abc";
      maxInput.dispatchEvent(new Event("input", { bubbles: true }));
    }
    if (prefilledDetails) {
      prefilledDetails.open = false;
      prefilledDetails.dispatchEvent(new Event("toggle"));
    }
    flush();
    expect(prefilledDetails?.open).toBe(false);

    const submitBtn = document.body.querySelector<HTMLButtonElement>('form button[type="submit"]');
    submitBtn?.click();
    await vi.waitFor(() => {
      flush();
      expect(prefilledDetails?.open).toBe(true);
      expect(document.body.querySelector('[role="alert"]')?.textContent).toContain("Max orders");
    });
    expect(startCalls).toBe(0);

    if (maxInput) {
      maxInput.value = "5";
      maxInput.dispatchEvent(new Event("input", { bubbles: true }));
    }
    flush();
    submitBtn?.click();
    await vi.waitFor(() => {
      flush();
      expect(startCalls).toBe(1);
      expect(document.body.querySelector('form [role="alert"]')).toBeNull();
    });
  });

  it("syncs visual retailer quick-picker chips with the provider select, displays readiness strip, and reflects Dry-run vs Live mode banner states", async () => {
    vi.stubGlobal("fetch", createBaseFetch());

    mountAt("/sync");
    await waitForLauncher();

    const picker = document.body.querySelector(".sync-retailer-picker");
    expect(picker).not.toBeNull();
    const walmartChip = document.body.querySelector<HTMLButtonElement>(
      '.sync-retailer-chip[data-provider-chip="walmart"]',
    );
    const costcoChip = document.body.querySelector<HTMLButtonElement>(
      '.sync-retailer-chip[data-provider-chip="costco"]',
    );
    const providerSelect = document.body.querySelector<HTMLSelectElement>("#sync-provider");
    expect(walmartChip?.getAttribute("aria-pressed")).toBe("true");
    expect(costcoChip?.getAttribute("aria-pressed")).toBe("false");
    expect(providerSelect?.value).toBe("walmart");

    // Clicking Costco chip updates select, aria-pressed, and readiness strip.
    costcoChip?.click();
    flush();
    expect(providerSelect?.value).toBe("costco");
    expect(costcoChip?.getAttribute("aria-pressed")).toBe("true");
    expect(walmartChip?.getAttribute("aria-pressed")).toBe("false");
    expect(document.body.querySelector(".sync-readiness-strip")?.textContent).toContain(
      "owner: Alice",
    );

    // Changing select back to walmart syncs active chip bidirectionally.
    if (providerSelect) {
      setInputValue(providerSelect, "walmart");
      flush();
    }
    expect(walmartChip?.getAttribute("aria-pressed")).toBe("true");
    expect(costcoChip?.getAttribute("aria-pressed")).toBe("false");

    // Mode status banner reflects Dry-run -> Live confirmation required -> Live confirmed.
    const modeBanner = () => document.body.querySelector(".sync-mode-banner")?.textContent ?? "";
    expect(modeBanner()).toContain("Dry-run preview · No Monarch writes");

    setCheckbox(document.body.querySelector("#sync-dry-run") as HTMLInputElement, false);
    flush();
    expect(modeBanner()).toContain("Live write mode · Confirmation required");

    findButton("Confirm live sync").click();
    flush();
    expect(modeBanner()).toContain("Live write mode · Confirmed");
  });
});
