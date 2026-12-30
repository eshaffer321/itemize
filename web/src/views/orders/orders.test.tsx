import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "../../App";
import { clearStoredToken, getStoredToken, setStoredToken } from "../../api";
import { navigate } from "../../router";
import {
  type DoctorResponse,
  ErrCodeMonarchAuthFailed,
  ErrCodeNotFound,
  ErrCodeOrderAlreadyReverted,
  ErrCodeOrderNotRevertible,
  ErrCodeServiceUnavailable,
  ErrCodeUnauthorized,
  ErrCodeUndoConflict,
  type ItemSearchResponse,
  type ItemSearchResultResponse,
  type LedgerListResponse,
  type OrderDetailResponse,
  type OrderListResponse,
  type OrderResponse,
  type StatsResponse,
  type StatusResponse,
  type UndoPlanResponse,
  type UndoResponse,
  type UndoSnapshotsResponse,
} from "../../types.generated";

let dispose: (() => void) | undefined;

const ENCODED_SAMPLE_ORDER_ID = "homedepot-refund:WN123456";
const ENCODED_SAMPLE_ORDER_PATH = "homedepot-refund%3AWN123456";

const sampleStats: StatsResponse = {
  window_days: 30,
  total_processed: 12,
  success_count: 9,
  provisional_count: 1,
  failed_count: 1,
  pending_count: 0,
  reverted_count: 1,
  skipped_count: 0,
  other_count: 0,
  dry_run_count: 0,
  total_amount: 420.5,
  average_order_amount: 35.04,
  total_splits: 18,
  provider_stats: [
    {
      provider: "homedepot",
      count: 2,
      success_count: 2,
      provisional_count: 0,
      total_amount: 120.0,
    },
  ],
};

const sampleWalmartOrder: OrderResponse = {
  order_id: "WM-1001",
  provider: "walmart",
  order_date: "2026-12-18",
  processed_at: "2026-12-18T14:30:00Z",
  order_total: 64.12,
  order_subtotal: 60.0,
  order_tax: 4.12,
  transaction_amount: 64.12,
  status: "provisional",
  item_count: 5,
  split_count: 2,
  dry_run: true,
};

const sampleCostcoOrder: OrderResponse = {
  order_id: "COSTCO-2002",
  provider: "costco",
  order_date: "2026-12-01",
  processed_at: "2026-12-02T09:15:00Z",
  order_total: 150.0,
  order_subtotal: 140.0,
  order_tax: 10.0,
  transaction_amount: 150.0,
  status: "reverted",
  item_count: 3,
  split_count: 2,
  dry_run: false,
};

const sampleOrdersPage1: OrderListResponse = {
  orders: [
    {
      order_id: ENCODED_SAMPLE_ORDER_ID,
      provider: "homedepot",
      transaction_id: "txn-hd-1",
      order_date: "2026-12-20",
      processed_at: "2026-12-21T10:00:00Z",
      order_total: -45.67,
      order_subtotal: -42.0,
      order_tax: -3.67,
      transaction_amount: -45.67,
      status: "success",
      item_count: 2,
      split_count: 1,
      dry_run: false,
      category_name: "Home Improvement",
    },
    sampleWalmartOrder,
  ],
  total_count: 30,
  limit: 25,
  offset: 0,
};

const sampleOrdersPage2: OrderListResponse = {
  orders: [sampleCostcoOrder],
  total_count: 30,
  limit: 25,
  offset: 25,
};

const sampleDrillItem: ItemSearchResultResponse = {
  order_id: ENCODED_SAMPLE_ORDER_ID,
  provider: "homedepot",
  order_date: "2026-12-20",
  item_name: "Cordless Drill Bit Set",
  item_price: 29.99,
  sku: "HD-9988",
  category: "Tools",
};

const sampleItemSearch: ItemSearchResponse = {
  query: "drill",
  count: 1,
  items: [sampleDrillItem],
};

const sampleOrderDetail: OrderDetailResponse = {
  order_id: ENCODED_SAMPLE_ORDER_ID,
  provider: "homedepot",
  transaction_id: "txn-hd-1",
  order_date: "2026-12-20",
  processed_at: "2026-12-21T10:00:00Z",
  order_total: 108.5,
  order_subtotal: 100.0,
  order_tax: 8.5,
  order_tip: 0,
  transaction_amount: 108.5,
  status: "success",
  item_count: 2,
  split_count: 2,
  dry_run: false,
  category_id: "cat-home",
  category_name: "Home Improvement",
  monarch_notes: "Synced by itemize",
  multi_delivery_data: {
    is_multi_delivery: true,
    charge_count: 2,
    original_transaction_ids: ["txn-a", "txn-b"],
    consolidated_transaction_id: "txn-hd-1",
    unfinished_merge: false,
    merged_total: 108.5,
  },
  items: [
    {
      name: "Cordless Drill Bit Set",
      quantity: 1,
      unit_price: 40.0,
      total_price: 40.0,
      sku: "HD-9988",
      category: "Tools",
      category_id: "cat-tools",
      source: "llm",
      confidence: 0.86,
      needs_review: true,
      cache_source: "miss",
    },
    {
      name: "LED Bulbs",
      quantity: 2,
      unit_price: 30.0,
      total_price: 60.0,
      category: "Home Improvement",
      source: "cache",
      confidence: 0.99,
      needs_review: false,
    },
  ],
  splits: [
    {
      category_id: "cat-tools",
      category_name: "Tools",
      amount: 43.4,
      notes: "Drill bits",
      items: [{ name: "Cordless Drill Bit Set", quantity: 1, unit_price: 40, total_price: 40 }],
    },
    {
      category_id: "cat-home",
      category_name: "Home Improvement",
      amount: 65.1,
      notes: "Lighting",
    },
  ],
  transactions: [
    {
      id: 1,
      run_id: 7,
      order_id: ENCODED_SAMPLE_ORDER_ID,
      transaction_id: "txn-hd-1",
      role: "primary",
      amount: 108.5,
      category_name: "Home Improvement",
      notes: "Current split parent",
      observed_at: "2026-12-21T10:00:00Z",
    },
    {
      id: 2,
      run_id: 5,
      order_id: ENCODED_SAMPLE_ORDER_ID,
      transaction_id: "txn-old",
      role: "original",
      amount: 108.5,
      superseded_at: "2026-12-21T09:59:00Z",
    },
  ],
  attempts: [
    {
      id: 11,
      run_id: 7,
      created_at: "2026-12-21T10:00:00Z",
      order_id: ENCODED_SAMPLE_ORDER_ID,
      provider: "homedepot",
      order_date: "2026-12-20",
      processed_at: "2026-12-21T10:00:00Z",
      order_total: 108.5,
      order_subtotal: 100.0,
      order_tax: 8.5,
      transaction_amount: 108.5,
      status: "success",
      item_count: 2,
      split_count: 2,
      dry_run: false,
      transaction_id: "txn-hd-1",
    },
    {
      id: 10,
      run_id: 6,
      created_at: "2026-12-20T18:00:00Z",
      order_id: ENCODED_SAMPLE_ORDER_ID,
      provider: "homedepot",
      order_date: "2026-12-20",
      processed_at: "2026-12-20T18:00:00Z",
      order_total: 108.5,
      order_subtotal: 100.0,
      order_tax: 8.5,
      transaction_amount: 108.5,
      status: "failed",
      error_message: "temporary timeout",
      item_count: 2,
      split_count: 0,
      dry_run: false,
    },
  ],
};

const sampleLedgers: LedgerListResponse = {
  ledgers: [
    {
      id: 55,
      order_id: ENCODED_SAMPLE_ORDER_ID,
      sync_run_id: 7,
      provider: "homedepot",
      fetched_at: "2026-12-21T09:58:00Z",
      ledger_state: "charged",
      ledger_version: 2,
      total_charged: 108.5,
      charge_count: 1,
      payment_method_types: "credit_card",
      has_refunds: true,
      is_valid: true,
      validation_notes: "Matched order total",
      charges: [
        {
          id: 91,
          charge_sequence: 1,
          charge_amount: 108.5,
          charge_type: "sale",
          charged_at: "2026-12-20T12:00:00Z",
          payment_method: "credit_card",
          card_type: "Visa",
          card_last_four: "4242",
        },
      ],
    },
  ],
  total_count: 1,
  limit: 1,
  offset: 0,
};

const sampleSnapshots: UndoSnapshotsResponse = {
  order_id: ENCODED_SAMPLE_ORDER_ID,
  snapshot_order_id: ENCODED_SAMPLE_ORDER_ID,
  related_order_ids: ["homedepot-related-1"],
  provider: "homedepot",
  status: "success",
  revertible: true,
  has_snapshots: true,
  snapshots: [
    {
      id: 1,
      transaction_id: "txn-hd-1",
      role: "primary",
      was_split: false,
      was_consolidated: true,
      original_amount: -108.5,
      original_date: "2026-12-20",
      original_merchant_name: "Home Depot",
      original_category_name: "Shopping",
      original_notes: "",
      original_needs_review: true,
      original_tag_ids: ["tag-1"],
      owner_modified: false,
      captured_at: "2026-12-21T09:59:30Z",
    },
  ],
};

const sampleUndoPlan: UndoPlanResponse = {
  order_id: ENCODED_SAMPLE_ORDER_ID,
  snapshot_order_id: ENCODED_SAMPLE_ORDER_ID,
  provider: "homedepot",
  status: "success",
  order_date: "2026-12-20",
  processed_at: "2026-12-21T10:00:00Z",
  order_total: 108.5,
  has_snapshots: true,
  warnings: ["Review consolidated charge manually"],
  actions: [
    {
      kind: "restore",
      role: "primary",
      transaction_id: "txn-hd-1",
      merchant_name: "Home Depot",
      amount: -108.5,
      date: "2026-12-20",
      need_unsplit: true,
      current_split_count: 2,
      changes: [
        { field: "category", before: "Split", after: "Shopping" },
        { field: "notes", before: "Synced by itemize", after: "" },
      ],
      warnings: ["Unsplit removes 2 child splits"],
    },
  ],
};

const sampleUndoApplied: UndoResponse = {
  dry_run: false,
  order_id: ENCODED_SAMPLE_ORDER_ID,
  transactions_restored: 1,
  transactions_unsplit: 1,
  local_state_reset: true,
  warnings: ["Completed with note"],
  plan: sampleUndoPlan,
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

async function waitForResponseSettled(bodyParsed: Promise<void>): Promise<void> {
  await bodyParsed;
  // Drain microtasks queued by res.json() -> requestJSON -> caller guard before flushing Solid.
  await new Promise<void>((resolve) => {
    setImmediate(resolve);
  });
  flush();
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function mountApp(initialPath: string): HTMLDivElement {
  navigate(initialPath, { replace: true });
  flush();
  const container = document.createElement("div");
  document.body.append(container);
  dispose = render(() => <App />, container);
  flush();
  return container;
}

afterEach(() => {
  dispose?.();
  dispose = undefined;
  document.body.replaceChildren();
  clearStoredToken();
  globalThis.sessionStorage?.clear();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  navigate("/", { replace: true });
  flush();
});

describe("OrdersView", () => {
  it("renders stats strip, filtered paginated orders, and encoded detail links", async () => {
    const requestedUrls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        requestedUrls.push(url);
        if (url === "/api/stats") {
          return Promise.resolve(jsonResponse(sampleStats));
        }
        if (url.includes("offset=25")) {
          return Promise.resolve(jsonResponse(sampleOrdersPage2));
        }
        if (url.includes("provider=walmart") && url.includes("search=WM-1001")) {
          return Promise.resolve(
            jsonResponse({
              orders: [sampleWalmartOrder],
              total_count: 1,
              limit: 25,
              offset: 0,
            } satisfies OrderListResponse),
          );
        }
        if (url.startsWith("/api/orders?")) {
          return Promise.resolve(jsonResponse(sampleOrdersPage1));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp("/orders");

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Last 30d");
      expect(container.textContent).toContain("$420.50");
      expect(container.textContent).toContain(ENCODED_SAMPLE_ORDER_ID);
      expect(container.textContent).toContain("Showing 1–2 of 30 orders");
    });

    const ordersNav = container.querySelector('nav[aria-label="Primary"] a[href="/orders"]');
    expect(ordersNav?.getAttribute("aria-current")).toBe("page");

    const encodedLink = container.querySelector(`a[href="/orders/${ENCODED_SAMPLE_ORDER_PATH}"]`);
    expect(encodedLink?.textContent).toBe(ENCODED_SAMPLE_ORDER_ID);

    // Pagination forward -> offset 25.
    const nextBtn = Array.from(container.querySelectorAll("button")).find(
      (b) => b.textContent === "Next",
    );
    expect(nextBtn).toBeDefined();
    nextBtn?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("COSTCO-2002");
      expect(container.textContent).toContain("Showing 26–26 of 30 orders");
    });

    // Apply provider filter + search -> resets offset to 0.
    const providerSelect = container.querySelector("#orders-provider") as HTMLSelectElement;
    providerSelect.value = "walmart";
    providerSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    const searchInput = container.querySelector("#orders-search") as HTMLInputElement;
    searchInput.value = "WM-1001";
    searchInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    const form = searchInput.closest("form") as HTMLFormElement;
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Showing 1–1 of 1 orders");
      expect(container.textContent).toContain("WM-1001");
      expect(container.textContent).not.toContain("COSTCO-2002");
    });

    const matchingUrl = requestedUrls.find(
      (u) => u.includes("provider=walmart") && u.includes("search=WM-1001"),
    );
    expect(matchingUrl).toContain("offset=0");

    // Reset restores defaults.
    const resetBtn = Array.from(container.querySelectorAll("button")).find(
      (b) => b.textContent === "Reset",
    );
    resetBtn?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain(ENCODED_SAMPLE_ORDER_ID);
      expect(container.textContent).toContain("Showing 1–2 of 30 orders");
    });
  });

  it("syncs visible Order ID input on dropdown changes and preserves applied search on pagination", async () => {
    const requestedUrls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        requestedUrls.push(url);
        if (url === "/api/stats") return Promise.resolve(jsonResponse(sampleStats));
        if (url.startsWith("/api/orders?")) {
          const qs = new URLSearchParams(url.slice("/api/orders?".length));
          if (qs.get("search") === "WM-1001") {
            return Promise.resolve(
              jsonResponse({
                orders: [sampleWalmartOrder],
                total_count: 1,
                limit: 25,
                offset: 0,
              } satisfies OrderListResponse),
            );
          }
          if (qs.get("status") === "success" && qs.get("search") === "NEW-9") {
            return Promise.resolve(
              jsonResponse({
                orders: [sampleCostcoOrder],
                total_count: 30,
                limit: 25,
                offset: Number(qs.get("offset") ?? "0"),
              } satisfies OrderListResponse),
            );
          }
          return Promise.resolve(jsonResponse(sampleOrdersPage1));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp("/orders");

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain(ENCODED_SAMPLE_ORDER_ID);
    });

    // Apply search WM-1001 via submit.
    const searchInput = container.querySelector("#orders-search") as HTMLInputElement;
    searchInput.value = "WM-1001";
    searchInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    (searchInput.closest("form") as HTMLFormElement).dispatchEvent(
      new Event("submit", { bubbles: true, cancelable: true }),
    );
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Showing 1–1 of 1 orders");
    });

    // Clearing Order ID and changing provider must drop search=WM-1001.
    requestedUrls.length = 0;
    searchInput.value = "";
    searchInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    const providerSelect = container.querySelector("#orders-provider") as HTMLSelectElement;
    providerSelect.value = "walmart";
    providerSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain(ENCODED_SAMPLE_ORDER_ID);
    });
    const clearedUrl = requestedUrls.find((u) => u.startsWith("/api/orders?"));
    expect(clearedUrl).toContain("provider=walmart");
    expect(clearedUrl).not.toContain("search=");

    // Typing a new Order ID and changing status must include the visible search term.
    requestedUrls.length = 0;
    searchInput.value = "NEW-9";
    searchInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    const statusSelect = container.querySelector("#orders-status") as HTMLSelectElement;
    statusSelect.value = "success";
    statusSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("COSTCO-2002");
    });
    const statusUrl = requestedUrls.find((u) => u.startsWith("/api/orders?"));
    expect(statusUrl).toContain("status=success");
    expect(statusUrl).toContain("search=NEW-9");

    // Typing an unsubmitted search term and paginating must keep the last applied search.
    requestedUrls.length = 0;
    searchInput.value = "UNSUBMITTED";
    searchInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    const nextBtn = Array.from(container.querySelectorAll("button")).find(
      (b) => b.textContent === "Next",
    );
    nextBtn?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Showing 26–26 of 30 orders");
    });
    const pageUrl = requestedUrls.find((u) => u.startsWith("/api/orders?"));
    expect(pageUrl).toContain("offset=25");
    expect(pageUrl).toContain("search=NEW-9");
  });

  it("toggles Item Search mode, validates blank queries, and links matched items", async () => {
    const fetchMock = vi.fn((url: string) => {
      if (url === "/api/stats") return Promise.resolve(jsonResponse(sampleStats));
      if (url.startsWith("/api/orders?")) return Promise.resolve(jsonResponse(sampleOrdersPage1));
      if (url === "/api/items/search?q=drill&limit=50") {
        return Promise.resolve(jsonResponse(sampleItemSearch));
      }
      if (url === "/api/items/search?q=missing&limit=50") {
        return Promise.resolve(
          jsonResponse({ items: [], query: "missing", count: 0 } satisfies ItemSearchResponse),
        );
      }
      throw new Error(`unexpected fetch URL: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountApp("/orders");

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain(ENCODED_SAMPLE_ORDER_ID);
    });

    const itemTab = container.querySelector("#item-search-tab") as HTMLButtonElement;
    itemTab.click();
    flush();

    const searchInput = container.querySelector("#item-search-input") as HTMLInputElement;
    const form = searchInput.closest("form") as HTMLFormElement;

    // Blank submit must validate client-side without hitting fetch.
    const callsBeforeBlank = fetchMock.mock.calls.length;
    searchInput.value = "   ";
    searchInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    expect(container.querySelector('[role="alert"]')?.textContent).toContain(
      "Enter an item name or SKU to search.",
    );
    expect(fetchMock).toHaveBeenCalledTimes(callsBeforeBlank);

    // Valid search renders item row linking straight to percent-encoded order URL.
    searchInput.value = "drill";
    searchInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.textContent).toContain("Cordless Drill Bit Set");
      expect(container.textContent).toContain("HD-9988");
      expect(container.textContent).toContain("$29.99");
      const link = container.querySelector(`a[href="/orders/${ENCODED_SAMPLE_ORDER_PATH}"]`);
      expect(link?.textContent).toBe(ENCODED_SAMPLE_ORDER_ID);
    });

    // Empty result renders clear empty state.
    searchInput.value = "missing";
    searchInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("No items matched “missing”.");
    });
  });

  it("preserves stored API token on 502 and 503, retries cleanly, and opens TokenPrompt on 401", async () => {
    setStoredToken("valid-tab-token");
    let ordersCall = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/stats") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeServiceUnavailable, message: "stats offline" },
              503,
              "Service Unavailable",
            ),
          );
        }
        if (url.startsWith("/api/orders?")) {
          ordersCall += 1;
          if (ordersCall === 1) {
            return Promise.resolve(
              jsonResponse(
                { code: ErrCodeMonarchAuthFailed, message: "upstream expired" },
                502,
                "Bad Gateway",
              ),
            );
          }
          if (ordersCall === 2) {
            return Promise.resolve(jsonResponse(sampleOrdersPage1));
          }
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeUnauthorized, message: "invalid token" },
              401,
              "Unauthorized",
            ),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp("/orders");

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Stats unavailable: stats offline");
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("upstream expired");
    });
    expect(getStoredToken()).toBe("valid-tab-token");

    // Retry recovers and unmounts alert banner.
    const retryBtn = Array.from(container.querySelectorAll("button")).find(
      (b) => b.textContent === "Retry",
    );
    retryBtn?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.textContent).toContain(ENCODED_SAMPLE_ORDER_ID);
    });

    // 401 unauthorized clears token and opens TokenPrompt.
    const providerSelect = container.querySelector("#orders-provider") as HTMLSelectElement;
    providerSelect.value = "costco";
    providerSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("#token-prompt-heading")?.textContent).toBe(
        "API token required",
      );
    });
    expect(getStoredToken()).toBeNull();
  });

  it("discards stale filter and item-search responses resolved out of order", async () => {
    const walmartRes = deferred<Response>();
    const costcoRes = deferred<Response>();
    const alphaRes = deferred<Response>();
    const betaRes = deferred<Response>();

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/stats") return Promise.resolve(jsonResponse(sampleStats));
        if (url.includes("provider=walmart")) return walmartRes.promise;
        if (url.includes("provider=costco")) return costcoRes.promise;
        if (url.startsWith("/api/orders?")) {
          return Promise.resolve(
            jsonResponse({ orders: [], total_count: 0, limit: 25, offset: 0 }),
          );
        }
        if (url.includes("q=alpha")) return alphaRes.promise;
        if (url.includes("q=beta")) return betaRes.promise;
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp("/orders");

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("No orders have been processed yet.");
    });

    const providerSelect = container.querySelector("#orders-provider") as HTMLSelectElement;
    providerSelect.value = "walmart";
    providerSelect.dispatchEvent(new Event("change", { bubbles: true }));
    providerSelect.value = "costco";
    providerSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    costcoRes.resolve(
      jsonResponse({
        orders: [sampleCostcoOrder],
        total_count: 1,
        limit: 25,
        offset: 0,
      } satisfies OrderListResponse),
    );
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("COSTCO-2002");
    });

    const walmartTracked = trackedJsonResponse({
      orders: [sampleWalmartOrder],
      total_count: 1,
      limit: 25,
      offset: 0,
    } satisfies OrderListResponse);
    walmartRes.resolve(walmartTracked.response);
    await waitForResponseSettled(walmartTracked.bodyParsed);
    expect(container.textContent).toContain("COSTCO-2002");
    expect(container.textContent).not.toContain("WM-1001");

    // Item search stale guard.
    (container.querySelector("#item-search-tab") as HTMLButtonElement).click();
    flush();

    const input = container.querySelector("#item-search-input") as HTMLInputElement;
    const form = input.closest("form") as HTMLFormElement;
    input.value = "alpha";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    input.value = "beta";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    betaRes.resolve(
      jsonResponse({
        query: "beta",
        count: 1,
        items: [{ ...sampleDrillItem, item_name: "Beta Wrench", order_id: "BETA-1" }],
      }),
    );
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Beta Wrench");
    });

    const alphaTracked = trackedJsonResponse({
      query: "alpha",
      count: 1,
      items: [{ ...sampleDrillItem, item_name: "Alpha Hammer", order_id: "ALPHA-1" }],
    });
    alphaRes.resolve(alphaTracked.response);
    await waitForResponseSettled(alphaTracked.bodyParsed);
    expect(container.textContent).toContain("Beta Wrench");
    expect(container.textContent).not.toContain("Alpha Hammer");
  });

  it("handles stats 500 without blocking orders and stats 401 by opening TokenPrompt", async () => {
    setStoredToken("stats-token");
    let statsCall = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/stats") {
          statsCall += 1;
          if (statsCall === 1) {
            return Promise.resolve(
              jsonResponse(
                { code: "internal_error", message: "stats query failed" },
                500,
                "Internal Server Error",
              ),
            );
          }
          return Promise.resolve(
            jsonResponse({ code: ErrCodeUnauthorized, message: "bad token" }, 401, "Unauthorized"),
          );
        }
        if (url.startsWith("/api/orders?")) {
          return Promise.resolve(jsonResponse(sampleOrdersPage1));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp("/orders");

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "Could not load stats: stats query failed",
      );
      expect(container.textContent).toContain(ENCODED_SAMPLE_ORDER_ID);
    });
    expect(getStoredToken()).toBe("stats-token");

    dispose?.();
    document.body.replaceChildren();

    const container401 = mountApp("/orders");
    await vi.waitFor(() => {
      flush();
      expect(container401.querySelector("#token-prompt-heading")?.textContent).toBe(
        "API token required",
      );
    });
    expect(getStoredToken()).toBeNull();
  });

  it("handles item search 502/503/Retry/401 and invalidates errors and in-flight results on blank submit", async () => {
    setStoredToken("item-token");
    const slowSearch = deferred<Response>();
    let searchCall = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/stats") return Promise.resolve(jsonResponse(sampleStats));
        if (url.startsWith("/api/orders?")) return Promise.resolve(jsonResponse(sampleOrdersPage1));
        if (url.startsWith("/api/items/search?")) {
          searchCall += 1;
          if (searchCall === 1) {
            return Promise.resolve(
              jsonResponse(
                { code: ErrCodeServiceUnavailable, message: "search offline" },
                503,
                "Service Unavailable",
              ),
            );
          }
          if (searchCall === 2) {
            return Promise.resolve(
              jsonResponse(
                { code: ErrCodeMonarchAuthFailed, message: "upstream boom" },
                502,
                "Bad Gateway",
              ),
            );
          }
          if (searchCall === 3) {
            return Promise.resolve(jsonResponse(sampleItemSearch));
          }
          if (searchCall === 4) {
            return slowSearch.promise;
          }
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeUnauthorized, message: "token rejected" },
              401,
              "Unauthorized",
            ),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp("/orders");

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain(ENCODED_SAMPLE_ORDER_ID);
    });

    (container.querySelector("#item-search-tab") as HTMLButtonElement).click();
    flush();

    const input = container.querySelector("#item-search-input") as HTMLInputElement;
    const form = input.closest("form") as HTMLFormElement;
    input.value = "drill";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    // 503 shows notice banner and preserves token.
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="status"]')?.textContent).toContain(
        "Item search unavailable: search offline",
      );
    });
    expect(getStoredToken()).toBe("item-token");

    // Retry hits 502, shows alert banner, preserves token.
    Array.from(container.querySelectorAll("button"))
      .find((b) => b.textContent === "Retry")
      ?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "Could not search items: upstream boom (local API token preserved)",
      );
    });
    expect(getStoredToken()).toBe("item-token");

    // Blank submit after error clears the stale itemError and shows only validation alert.
    input.value = "   ";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    Array.from(container.querySelectorAll("button"))
      .find((b) => b.textContent === "Retry")
      ?.click();
    flush();

    expect(container.querySelectorAll('[role="alert"]')).toHaveLength(1);
    expect(container.querySelector('[role="alert"]')?.textContent).toContain(
      "Enter an item name or SKU to search.",
    );

    // Retry with valid query recovers and unmounts alert banner.
    input.value = "drill";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.textContent).toContain("Cordless Drill Bit Set");
    });

    // Start in-flight search, then submit blank -> stale response must be ignored.
    input.value = "stale";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    input.value = "";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    const staleTracked = trackedJsonResponse({
      query: "stale",
      count: 1,
      items: [{ ...sampleDrillItem, item_name: "Ghost Stale Item", order_id: "STALE-1" }],
    });
    slowSearch.resolve(staleTracked.response);
    await waitForResponseSettled(staleTracked.bodyParsed);
    expect(container.querySelector('[role="alert"]')?.textContent).toContain(
      "Enter an item name or SKU to search.",
    );
    expect(container.textContent).not.toContain("Ghost Stale Item");

    // 401 clears stored token and opens TokenPrompt.
    input.value = "drill";
    input.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("#token-prompt-heading")?.textContent).toBe(
        "API token required",
      );
    });
    expect(getStoredToken()).toBeNull();
  });
});

describe("HealthView attention order links", () => {
  it("renders clickable percent-encoded links for pending, provisional, and failed orders", async () => {
    const statusWithOrders: StatusResponse = {
      days: 30,
      last_runs: [],
      pending_orders: [
        {
          order_id: ENCODED_SAMPLE_ORDER_ID,
          provider: "homedepot",
          order_date: "2026-12-20",
          processed_at: "2026-12-21T10:00:00Z",
          order_total: 12.34,
          status: "pending",
          reason: "awaiting bank feed",
        },
      ],
      provisional_orders: [
        {
          order_id: "AMZ-PROV-1",
          provider: "amazon",
          order_date: "2026-12-20",
          processed_at: "2026-12-21T08:00:00Z",
          order_total: 42.0,
          status: "provisional",
          reason: "pending shipment confirmation",
        },
      ],
      failed_orders: [
        {
          order_id: "WM-FAIL-1",
          provider: "walmart",
          order_date: "2026-12-19",
          processed_at: "2026-12-20T10:00:00Z",
          order_total: 25.0,
          status: "failed",
          reason: "split mismatch",
        },
      ],
      counts: {
        pending: 1,
        provisional: 1,
        failed: 1,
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
    const doctor: DoctorResponse = {
      offline: true,
      timeout: "10s",
      healthy: true,
      checks: [],
      summary: { ok: 0, warn: 0, failed: 0, skipped: 0 },
    };

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/status") return Promise.resolve(jsonResponse(statusWithOrders));
        if (url === "/api/doctor") return Promise.resolve(jsonResponse(doctor));
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp("/");

    await vi.waitFor(() => {
      flush();
      const hdLink = container.querySelector(`a[href="/orders/${ENCODED_SAMPLE_ORDER_PATH}"]`);
      const provLink = container.querySelector('a[href="/orders/AMZ-PROV-1"]');
      const wmLink = container.querySelector('a[href="/orders/WM-FAIL-1"]');
      expect(hdLink?.textContent).toBe(ENCODED_SAMPLE_ORDER_ID);
      expect(provLink?.textContent).toBe("AMZ-PROV-1");
      expect(wmLink?.textContent).toBe("WM-FAIL-1");
      const provBadge = provLink?.closest("tr")?.querySelector(".badge");
      expect(provBadge?.textContent).toBe("provisional");
      expect(provBadge?.classList.contains("badge-warn")).toBe(true);
      expect(container.textContent).toContain("awaiting bank feed");
      expect(container.textContent).toContain("pending shipment confirmation");
      expect(container.textContent).toContain("split mismatch");
    });
  });
});

describe("OrderDetailView and Two-Step Undo Workbench", () => {
  it("loads percent-encoded order detail, ledgers, and offline-only snapshots on mount", async () => {
    const requestedUrls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        requestedUrls.push(url);
        if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(jsonResponse(sampleOrderDetail));
        }
        if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}/ledgers`) {
          return Promise.resolve(jsonResponse(sampleLedgers));
        }
        if (url === `/api/undo/snapshots/${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(jsonResponse(sampleSnapshots));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp(`/orders/${ENCODED_SAMPLE_ORDER_PATH}`);

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe(ENCODED_SAMPLE_ORDER_ID);
      expect(container.textContent).toContain("Multi-delivery consolidation");
      expect(container.textContent).toContain("Cordless Drill Bit Set");
      expect(container.textContent).toContain("86%");
      expect(container.textContent).toContain("Needs review");
      expect(container.textContent).toContain("Tools");
      expect(container.textContent).toContain("txn-hd-1");
      expect(container.textContent).toContain("Superseded");
      expect(container.textContent).toContain("temporary timeout");
      expect(container.textContent).toContain("Version 2");
      expect(container.textContent).toContain("Visa •••• 4242");
      expect(container.textContent).toContain("Has refunds");
      expect(container.textContent).toContain("Revertible");
      expect(container.textContent).toContain("homedepot-related-1");
    });

    expect(requestedUrls).toEqual([
      `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}`,
      `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}/ledgers`,
      `/api/undo/snapshots/${ENCODED_SAMPLE_ORDER_PATH}`,
    ]);
    expect(requestedUrls.some((u) => u.includes("/api/undo/plan") || u === "/api/undo")).toBe(
      false,
    );

    // Apply Undo must NOT be shown before Preview Undo succeeds.
    expect(
      Array.from(container.querySelectorAll("button")).find((b) => b.textContent === "Apply Undo"),
    ).toBeUndefined();
  });

  it("executes safe two-step Preview -> Cancel -> Preview -> Confirm Undo flow", async () => {
    let snapshotsCalls = 0;
    const undoCalls: Array<{ url: string; method?: string; body?: string }> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(
            jsonResponse({
              ...sampleOrderDetail,
              status: snapshotsCalls > 0 ? "reverted" : "success",
            }),
          );
        }
        if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}/ledgers`) {
          return Promise.resolve(jsonResponse(sampleLedgers));
        }
        if (url === `/api/undo/snapshots/${ENCODED_SAMPLE_ORDER_PATH}`) {
          snapshotsCalls += 1;
          return Promise.resolve(
            jsonResponse(
              snapshotsCalls === 1
                ? sampleSnapshots
                : { ...sampleSnapshots, status: "reverted", revertible: false },
            ),
          );
        }
        if (url === `/api/undo/plan?order_id=${ENCODED_SAMPLE_ORDER_PATH}`) {
          undoCalls.push({ url, method: init?.method });
          return Promise.resolve(jsonResponse(sampleUndoPlan));
        }
        if (url === "/api/undo") {
          undoCalls.push({ url, method: init?.method, body: String(init?.body ?? "") });
          return Promise.resolve(jsonResponse(sampleUndoApplied));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp(`/orders/${ENCODED_SAMPLE_ORDER_PATH}`);

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Two-step Undo Workbench");
      expect(container.textContent).toContain("Revertible");
    });

    // Step 1: Preview Undo.
    const previewBtn = Array.from(container.querySelectorAll("button")).find(
      (b) => b.textContent === "Preview Undo",
    );
    previewBtn?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Undo preview");
      expect(container.textContent).toContain("Review consolidated charge manually");
      expect(container.textContent).toContain("Unsplit removes 2 child splits");
      expect(container.textContent).toContain("Shopping");
      expect(container.textContent).toContain("(empty)");
    });

    // Open inline confirm, then cancel.
    const applyBtn = Array.from(container.querySelectorAll("button")).find(
      (b) => b.textContent === "Apply Undo",
    );
    expect(applyBtn).toBeDefined();
    applyBtn?.click();
    flush();

    expect(container.querySelector('[role="alertdialog"]')).not.toBeNull();
    const cancelBtn = Array.from(container.querySelectorAll("button")).find(
      (b) => b.textContent === "Cancel",
    );
    cancelBtn?.click();
    flush();

    expect(container.querySelector('[role="alertdialog"]')).toBeNull();
    expect(undoCalls.some((c) => c.url === "/api/undo")).toBe(false);

    // Step 2: Apply -> Confirm Undo.
    Array.from(container.querySelectorAll("button"))
      .find((b) => b.textContent === "Apply Undo")
      ?.click();
    flush();
    Array.from(container.querySelectorAll("button"))
      .find((b) => b.textContent === "Confirm Undo")
      ?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Undo applied for");
      expect(container.textContent).toContain("restored 1 transaction, unsplit 1");
      expect(container.textContent).toContain("Completed with note");
      expect(container.textContent).toContain("Not revertible");
    });

    const postCall = undoCalls.find((c) => c.url === "/api/undo");
    expect(postCall?.method).toBe("POST");
    expect(JSON.parse(postCall?.body ?? "{}")).toEqual({
      order_id: ENCODED_SAMPLE_ORDER_ID,
      dry_run: false,
    });
  });

  it("handles order 404 and disables preview when order is not revertible", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/orders/MISSING-1") {
          return Promise.resolve(
            jsonResponse({ code: ErrCodeNotFound, message: "order not found" }, 404, "Not Found"),
          );
        }
        if (url === "/api/orders/MISSING-1/ledgers") {
          return Promise.resolve(
            jsonResponse({ ledgers: [], total_count: 0, limit: 0, offset: 0 }),
          );
        }
        if (url === "/api/undo/snapshots/MISSING-1") {
          return Promise.resolve(
            jsonResponse({ code: ErrCodeNotFound, message: "order not found" }, 404, "Not Found"),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp("/orders/MISSING-1");

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("#order-missing-heading")?.textContent).toBe(
        "Order not found",
      );
    });

    dispose?.();
    document.body.replaceChildren();

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/orders/REV-1") {
          return Promise.resolve(
            jsonResponse({ ...sampleOrderDetail, order_id: "REV-1", status: "reverted" }),
          );
        }
        if (url === "/api/orders/REV-1/ledgers") {
          return Promise.resolve(
            jsonResponse({ ledgers: [], total_count: 0, limit: 0, offset: 0 }),
          );
        }
        if (url === "/api/undo/snapshots/REV-1") {
          return Promise.resolve(
            jsonResponse({
              ...sampleSnapshots,
              order_id: "REV-1",
              status: "reverted",
              revertible: false,
              has_snapshots: false,
              snapshots: [],
            }),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const revContainer = mountApp("/orders/REV-1");

    await vi.waitFor(() => {
      flush();
      expect(revContainer.textContent).toContain("Not revertible");
      expect(revContainer.textContent).toContain(
        "This order cannot be reverted (status: reverted).",
      );
      const previewBtn = Array.from(revContainer.querySelectorAll("button")).find(
        (b) => b.textContent === "Preview Undo",
      ) as HTMLButtonElement;
      expect(previewBtn.disabled).toBe(true);
    });
  });

  it.each([
    {
      name: "409 undo_conflict preserves plan and token",
      status: 409,
      code: ErrCodeUndoConflict,
      message: "another undo in progress",
      wantText: "Undo conflict: another undo in progress",
      wantPlanCleared: false,
    },
    {
      name: "409 order_not_revertible clears plan",
      status: 409,
      code: ErrCodeOrderNotRevertible,
      message: "status dry-run is not revertible",
      wantText: "Order not revertible: status dry-run is not revertible",
      wantPlanCleared: true,
    },
    {
      name: "409 order_already_reverted clears plan",
      status: 409,
      code: ErrCodeOrderAlreadyReverted,
      message: "already reverted",
      wantText: "Order already reverted: already reverted",
      wantPlanCleared: true,
    },
    {
      name: "404 clears plan",
      status: 404,
      code: ErrCodeNotFound,
      message: "order vanished",
      wantText: "Order or undo snapshot not found: order vanished",
      wantPlanCleared: true,
    },
    {
      name: "502 monarch_auth_failed preserves token and plan",
      status: 502,
      code: ErrCodeMonarchAuthFailed,
      message: "cookie expired",
      wantText: "Monarch authentication failed: cookie expired. Local API token preserved.",
      wantPlanCleared: false,
    },
    {
      name: "503 preserves token and plan",
      status: 503,
      code: ErrCodeServiceUnavailable,
      message: "monarch unconfigured",
      wantText: "Undo service unavailable: monarch unconfigured",
      wantPlanCleared: false,
    },
  ])(
    "handles Apply Undo error: $name",
    async ({ status, code, message, wantText, wantPlanCleared }) => {
      setStoredToken("keep-this-token");
      vi.stubGlobal(
        "fetch",
        vi.fn((url: string) => {
          if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}`) {
            return Promise.resolve(jsonResponse(sampleOrderDetail));
          }
          if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}/ledgers`) {
            return Promise.resolve(jsonResponse(sampleLedgers));
          }
          if (url === `/api/undo/snapshots/${ENCODED_SAMPLE_ORDER_PATH}`) {
            return Promise.resolve(jsonResponse(sampleSnapshots));
          }
          if (url === `/api/undo/plan?order_id=${ENCODED_SAMPLE_ORDER_PATH}`) {
            return Promise.resolve(jsonResponse(sampleUndoPlan));
          }
          if (url === "/api/undo") {
            return Promise.resolve(jsonResponse({ code, message }, status, "Error"));
          }
          throw new Error(`unexpected fetch URL: ${url}`);
        }),
      );

      const container = mountApp(`/orders/${ENCODED_SAMPLE_ORDER_PATH}`);

      await vi.waitFor(() => {
        flush();
        expect(container.textContent).toContain("Revertible");
      });

      Array.from(container.querySelectorAll("button"))
        .find((b) => b.textContent === "Preview Undo")
        ?.click();
      flush();

      await vi.waitFor(() => {
        flush();
        expect(container.textContent).toContain("Undo preview");
      });

      Array.from(container.querySelectorAll("button"))
        .find((b) => b.textContent === "Apply Undo")
        ?.click();
      flush();
      Array.from(container.querySelectorAll("button"))
        .find((b) => b.textContent === "Confirm Undo")
        ?.click();
      flush();

      await vi.waitFor(() => {
        flush();
        expect(container.querySelector('[role="alert"]')?.textContent).toContain(wantText);
      });
      expect(getStoredToken()).toBe("keep-this-token");
      if (wantPlanCleared) {
        expect(container.textContent).not.toContain("Undo preview");
      } else {
        expect(container.textContent).toContain("Undo preview");
      }
    },
  );

  it("ignores in-flight undo preview resolution after navigating away", async () => {
    const planDeferred = deferred<Response>();
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(jsonResponse(sampleOrderDetail));
        }
        if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}/ledgers`) {
          return Promise.resolve(jsonResponse(sampleLedgers));
        }
        if (url === `/api/undo/snapshots/${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(jsonResponse(sampleSnapshots));
        }
        if (url === `/api/undo/plan?order_id=${ENCODED_SAMPLE_ORDER_PATH}`) {
          return planDeferred.promise;
        }
        if (url === "/api/stats") return Promise.resolve(jsonResponse(sampleStats));
        if (url.startsWith("/api/orders?")) return Promise.resolve(jsonResponse(sampleOrdersPage1));
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp(`/orders/${ENCODED_SAMPLE_ORDER_PATH}`);

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Revertible");
    });

    Array.from(container.querySelectorAll("button"))
      .find((b) => b.textContent === "Preview Undo")
      ?.click();
    flush();

    navigate("/orders");
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("Orders");
    });

    const trackedPlan = trackedJsonResponse(sampleUndoPlan);
    planDeferred.resolve(trackedPlan.response);
    await waitForResponseSettled(trackedPlan.bodyParsed);

    expect(container.textContent).not.toContain("Undo preview");
    expect(container.querySelector('[role="alert"]')).toBeNull();
  });

  it("renders synthetic snapshot_order_id as plain code while keeping related order links", async () => {
    const groupKey = "amazon-refund-group:111-A+111-B";
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/orders/111-A") {
          return Promise.resolve(jsonResponse({ ...sampleOrderDetail, order_id: "111-A" }));
        }
        if (url === "/api/orders/111-A/ledgers") {
          return Promise.resolve(
            jsonResponse({ ledgers: [], total_count: 0, limit: 0, offset: 0 }),
          );
        }
        if (url === "/api/undo/snapshots/111-A") {
          return Promise.resolve(
            jsonResponse({
              ...sampleSnapshots,
              order_id: "111-A",
              snapshot_order_id: groupKey,
              related_order_ids: ["111-A", "111-B"],
            }),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp("/orders/111-A");

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Snapshot owner:");
      expect(container.textContent).toContain(groupKey);
      expect(container.textContent).toContain("No payment ledgers recorded for this order.");
    });

    const codeOwner = Array.from(container.querySelectorAll("code")).find(
      (c) => c.textContent === groupKey,
    );
    expect(codeOwner).toBeDefined();
    expect(codeOwner?.closest("a")).toBeNull();
    expect(container.querySelector(`a[href="/orders/${encodeURIComponent(groupKey)}"]`)).toBeNull();
    expect(container.querySelector('a[href="/orders/111-B"]')?.textContent).toBe("111-B");
  });

  it("handles initial load degraded/error/401 branches on order detail, ledgers, and snapshots", async () => {
    setStoredToken("detail-token");
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/orders/ORD-DEG") {
          return Promise.resolve(jsonResponse({ ...sampleOrderDetail, order_id: "ORD-DEG" }));
        }
        if (url === "/api/orders/ORD-DEG/ledgers") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeServiceUnavailable, message: "ledgers offline" },
              503,
              "Service Unavailable",
            ),
          );
        }
        if (url === "/api/undo/snapshots/ORD-DEG") {
          return Promise.resolve(
            jsonResponse({ code: ErrCodeNotFound, message: "no snapshot row" }, 404, "Not Found"),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const degContainer = mountApp("/orders/ORD-DEG");
    await vi.waitFor(() => {
      flush();
      expect(degContainer.textContent).toContain("Ledger history unavailable: ledgers offline");
      expect(degContainer.textContent).toContain("No undo snapshot record found: no snapshot row");
    });
    expect(getStoredToken()).toBe("detail-token");

    dispose?.();
    document.body.replaceChildren();

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/orders/ORD-503") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeServiceUnavailable, message: "storage down" },
              503,
              "Service Unavailable",
            ),
          );
        }
        return Promise.resolve(jsonResponse({ ledgers: [], total_count: 0, limit: 0, offset: 0 }));
      }),
    );

    const c503 = mountApp("/orders/ORD-503");
    await vi.waitFor(() => {
      flush();
      expect(c503.querySelector('[role="status"]')?.textContent).toContain(
        "Order details unavailable: storage down",
      );
    });
    expect(getStoredToken()).toBe("detail-token");

    dispose?.();
    document.body.replaceChildren();

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/orders/ORD-500") {
          return Promise.resolve(
            jsonResponse(
              { code: "internal_error", message: "db exploded" },
              500,
              "Internal Server Error",
            ),
          );
        }
        return Promise.resolve(jsonResponse({ ledgers: [], total_count: 0, limit: 0, offset: 0 }));
      }),
    );

    const c500 = mountApp("/orders/ORD-500");
    await vi.waitFor(() => {
      flush();
      expect(c500.querySelector('[role="alert"]')?.textContent).toContain(
        "Could not load order: db exploded",
      );
    });
    expect(getStoredToken()).toBe("detail-token");

    dispose?.();
    document.body.replaceChildren();

    vi.stubGlobal(
      "fetch",
      vi.fn(() =>
        Promise.resolve(
          jsonResponse(
            { code: ErrCodeUnauthorized, message: "expired api token" },
            401,
            "Unauthorized",
          ),
        ),
      ),
    );

    const c401 = mountApp("/orders/ORD-401");
    await vi.waitFor(() => {
      flush();
      expect(c401.querySelector("#token-prompt-heading")?.textContent).toBe("API token required");
    });
    expect(getStoredToken()).toBeNull();
  });

  it("handles snapshots 503 and Preview Undo 409/502/503/401 plus Apply Undo 401", async () => {
    setStoredToken("preview-token");
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/orders/SNAP-503") {
          return Promise.resolve(jsonResponse({ ...sampleOrderDetail, order_id: "SNAP-503" }));
        }
        if (url === "/api/orders/SNAP-503/ledgers") {
          return Promise.resolve(
            jsonResponse({ ledgers: [], total_count: 0, limit: 0, offset: 0 }),
          );
        }
        if (url === "/api/undo/snapshots/SNAP-503") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeServiceUnavailable, message: "snapshots offline" },
              503,
              "Service Unavailable",
            ),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const snapContainer = mountApp("/orders/SNAP-503");
    await vi.waitFor(() => {
      flush();
      expect(snapContainer.textContent).toContain("Undo snapshots unavailable: snapshots offline");
    });
    expect(getStoredToken()).toBe("preview-token");

    for (const tc of [
      {
        status: 409,
        code: ErrCodeUndoConflict,
        message: "busy",
        want: "Undo conflict: busy",
      },
      {
        status: 502,
        code: ErrCodeMonarchAuthFailed,
        message: "monarch expired",
        want: "Monarch authentication failed: monarch expired. Local API token preserved.",
      },
      {
        status: 503,
        code: ErrCodeServiceUnavailable,
        message: "undo offline",
        want: "Undo service unavailable: undo offline",
      },
    ]) {
      dispose?.();
      document.body.replaceChildren();
      setStoredToken("preview-token");

      vi.stubGlobal(
        "fetch",
        vi.fn((url: string) => {
          if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}`) {
            return Promise.resolve(jsonResponse(sampleOrderDetail));
          }
          if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}/ledgers`) {
            return Promise.resolve(jsonResponse(sampleLedgers));
          }
          if (url === `/api/undo/snapshots/${ENCODED_SAMPLE_ORDER_PATH}`) {
            return Promise.resolve(jsonResponse(sampleSnapshots));
          }
          if (url === `/api/undo/plan?order_id=${ENCODED_SAMPLE_ORDER_PATH}`) {
            return Promise.resolve(
              jsonResponse({ code: tc.code, message: tc.message }, tc.status, "Error"),
            );
          }
          throw new Error(`unexpected fetch URL: ${url}`);
        }),
      );

      const c = mountApp(`/orders/${ENCODED_SAMPLE_ORDER_PATH}`);
      await vi.waitFor(() => {
        flush();
        expect(c.textContent).toContain("Revertible");
      });
      Array.from(c.querySelectorAll("button"))
        .find((b) => b.textContent === "Preview Undo")
        ?.click();
      flush();

      await vi.waitFor(() => {
        flush();
        expect(c.querySelector('[role="alert"]')?.textContent).toContain(tc.want);
      });
      expect(getStoredToken()).toBe("preview-token");
    }

    // Preview Undo 401 opens TokenPrompt and clears token.
    dispose?.();
    document.body.replaceChildren();
    setStoredToken("preview-401-token");
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(jsonResponse(sampleOrderDetail));
        }
        if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}/ledgers`) {
          return Promise.resolve(jsonResponse(sampleLedgers));
        }
        if (url === `/api/undo/snapshots/${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(jsonResponse(sampleSnapshots));
        }
        if (url === `/api/undo/plan?order_id=${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(
            jsonResponse({ code: ErrCodeUnauthorized, message: "bad token" }, 401, "Unauthorized"),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const p401 = mountApp(`/orders/${ENCODED_SAMPLE_ORDER_PATH}`);
    await vi.waitFor(() => {
      flush();
      expect(p401.textContent).toContain("Revertible");
    });
    Array.from(p401.querySelectorAll("button"))
      .find((b) => b.textContent === "Preview Undo")
      ?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(p401.querySelector("#token-prompt-heading")?.textContent).toBe("API token required");
    });
    expect(getStoredToken()).toBeNull();

    // Apply Undo 401 opens TokenPrompt and clears token.
    dispose?.();
    document.body.replaceChildren();
    setStoredToken("apply-401-token");
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(jsonResponse(sampleOrderDetail));
        }
        if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}/ledgers`) {
          return Promise.resolve(jsonResponse(sampleLedgers));
        }
        if (url === `/api/undo/snapshots/${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(jsonResponse(sampleSnapshots));
        }
        if (url === `/api/undo/plan?order_id=${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(jsonResponse(sampleUndoPlan));
        }
        if (url === "/api/undo") {
          return Promise.resolve(
            jsonResponse({ code: ErrCodeUnauthorized, message: "bad token" }, 401, "Unauthorized"),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const a401 = mountApp(`/orders/${ENCODED_SAMPLE_ORDER_PATH}`);
    await vi.waitFor(() => {
      flush();
      expect(a401.textContent).toContain("Revertible");
    });
    Array.from(a401.querySelectorAll("button"))
      .find((b) => b.textContent === "Preview Undo")
      ?.click();
    flush();
    await vi.waitFor(() => {
      flush();
      expect(a401.textContent).toContain("Undo preview");
    });
    Array.from(a401.querySelectorAll("button"))
      .find((b) => b.textContent === "Apply Undo")
      ?.click();
    flush();
    Array.from(a401.querySelectorAll("button"))
      .find((b) => b.textContent === "Confirm Undo")
      ?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(a401.querySelector("#token-prompt-heading")?.textContent).toBe("API token required");
    });
    expect(getStoredToken()).toBeNull();
  });

  it.each([
    {
      action: "preview",
      code: ErrCodeOrderAlreadyReverted,
      message: "already reverted",
      wantAlert: "Order already reverted: already reverted",
      nextStatus: "reverted",
    },
    {
      action: "preview",
      code: ErrCodeOrderNotRevertible,
      message: "status dry-run is not revertible",
      wantAlert: "Order not revertible: status dry-run is not revertible",
      nextStatus: "dry-run",
    },
    {
      action: "apply",
      code: ErrCodeOrderAlreadyReverted,
      message: "already reverted",
      wantAlert: "Order already reverted: already reverted",
      nextStatus: "reverted",
    },
    {
      action: "apply",
      code: ErrCodeOrderNotRevertible,
      message: "status dry-run is not revertible",
      wantAlert: "Order not revertible: status dry-run is not revertible",
      nextStatus: "dry-run",
    },
  ])(
    "refreshes order and snapshot state on 409 $code during $action",
    async ({ action, code, message, wantAlert, nextStatus }) => {
      let staleServerState = false;
      vi.stubGlobal(
        "fetch",
        vi.fn((url: string) => {
          if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}`) {
            return Promise.resolve(
              jsonResponse({
                ...sampleOrderDetail,
                status: staleServerState ? nextStatus : "success",
              }),
            );
          }
          if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}/ledgers`) {
            return Promise.resolve(jsonResponse(sampleLedgers));
          }
          if (url === `/api/undo/snapshots/${ENCODED_SAMPLE_ORDER_PATH}`) {
            return Promise.resolve(
              jsonResponse(
                staleServerState
                  ? { ...sampleSnapshots, status: nextStatus, revertible: false }
                  : sampleSnapshots,
              ),
            );
          }
          if (url === `/api/undo/plan?order_id=${ENCODED_SAMPLE_ORDER_PATH}`) {
            if (action === "preview") {
              staleServerState = true;
              return Promise.resolve(jsonResponse({ code, message }, 409, "Conflict"));
            }
            return Promise.resolve(jsonResponse(sampleUndoPlan));
          }
          if (url === "/api/undo") {
            staleServerState = true;
            return Promise.resolve(jsonResponse({ code, message }, 409, "Conflict"));
          }
          throw new Error(`unexpected fetch URL: ${url}`);
        }),
      );

      const container = mountApp(`/orders/${ENCODED_SAMPLE_ORDER_PATH}`);
      await vi.waitFor(() => {
        flush();
        expect(container.textContent).toContain("Revertible");
      });

      Array.from(container.querySelectorAll("button"))
        .find((b) => b.textContent === "Preview Undo")
        ?.click();
      flush();

      if (action === "apply") {
        await vi.waitFor(() => {
          flush();
          expect(container.textContent).toContain("Undo preview");
        });
        Array.from(container.querySelectorAll("button"))
          .find((b) => b.textContent === "Apply Undo")
          ?.click();
        flush();
        Array.from(container.querySelectorAll("button"))
          .find((b) => b.textContent === "Confirm Undo")
          ?.click();
        flush();
      }

      await vi.waitFor(() => {
        flush();
        expect(container.querySelector('[role="alert"]')?.textContent).toContain(wantAlert);
        expect(container.textContent).not.toContain("Undo preview");
        expect(container.textContent).toContain("Not revertible");
        expect(container.querySelector(".detail-title-row")?.textContent).toContain(nextStatus);
        const previewBtn = Array.from(container.querySelectorAll("button")).find(
          (b) => b.textContent === "Preview Undo",
        ) as HTMLButtonElement;
        expect(previewBtn.disabled).toBe(true);
      });
    },
  );

  it.each([
    {
      name: "500 internal error",
      status: 500,
      code: "internal_error",
      message: "order reload failed",
      wantRole: "alert",
    },
    {
      name: "503 unavailable",
      status: 503,
      code: ErrCodeServiceUnavailable,
      message: "storage busy",
      wantRole: "status",
    },
    {
      name: "404 not found",
      status: 404,
      code: ErrCodeNotFound,
      message: "order missing after undo",
      wantRole: "alert",
    },
  ])(
    "keeps Undo applied banner visible when post-undo order refresh returns $name",
    async ({ status, code, message, wantRole }) => {
      let undoApplied = false;
      vi.stubGlobal(
        "fetch",
        vi.fn((url: string) => {
          if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}`) {
            if (undoApplied) {
              return Promise.resolve(jsonResponse({ code, message }, status, "Error"));
            }
            return Promise.resolve(jsonResponse(sampleOrderDetail));
          }
          if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}/ledgers`) {
            return Promise.resolve(jsonResponse(sampleLedgers));
          }
          if (url === `/api/undo/snapshots/${ENCODED_SAMPLE_ORDER_PATH}`) {
            return Promise.resolve(
              jsonResponse(
                undoApplied
                  ? { ...sampleSnapshots, status: "reverted", revertible: false }
                  : sampleSnapshots,
              ),
            );
          }
          if (url === `/api/undo/plan?order_id=${ENCODED_SAMPLE_ORDER_PATH}`) {
            return Promise.resolve(jsonResponse(sampleUndoPlan));
          }
          if (url === "/api/undo") {
            undoApplied = true;
            return Promise.resolve(jsonResponse(sampleUndoApplied));
          }
          throw new Error(`unexpected fetch URL: ${url}`);
        }),
      );

      const container = mountApp(`/orders/${ENCODED_SAMPLE_ORDER_PATH}`);
      await vi.waitFor(() => {
        flush();
        expect(container.textContent).toContain("Revertible");
      });

      Array.from(container.querySelectorAll("button"))
        .find((b) => b.textContent === "Preview Undo")
        ?.click();
      flush();
      await vi.waitFor(() => {
        flush();
        expect(container.textContent).toContain("Undo preview");
      });

      Array.from(container.querySelectorAll("button"))
        .find((b) => b.textContent === "Apply Undo")
        ?.click();
      flush();
      Array.from(container.querySelectorAll("button"))
        .find((b) => b.textContent === "Confirm Undo")
        ?.click();
      flush();

      await vi.waitFor(() => {
        flush();
        expect(container.querySelector("h2")?.textContent).toBe(ENCODED_SAMPLE_ORDER_ID);
        expect(container.querySelector(".ok-banner")?.textContent).toContain("Undo applied for");
        expect(container.textContent).toContain("Not revertible");
        const refreshNotice = Array.from(container.querySelectorAll(`[role="${wantRole}"]`)).find(
          (el) => el.textContent?.includes("Could not refresh order details:"),
        );
        expect(refreshNotice?.textContent).toContain(message);
      });
    },
  );

  it("hydrates run_id and needs_review from URL, clears run filter, renders review badge, and reacts to navigation", async () => {
    const requestedUrls: string[] = [];
    const reviewOrder: OrderResponse = {
      ...sampleWalmartOrder,
      order_id: "WM-REV-1",
      needs_review: true,
    };

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        requestedUrls.push(url);
        if (url === "/api/stats") {
          return Promise.resolve(jsonResponse(sampleStats));
        }
        if (url.startsWith("/api/orders?")) {
          const qs = new URLSearchParams(url.slice("/api/orders?".length));
          if (qs.get("run_id") === "42" && qs.get("needs_review") === "true") {
            return Promise.resolve(
              jsonResponse({
                orders: [reviewOrder],
                total_count: 1,
                limit: 25,
                offset: 0,
              } satisfies OrderListResponse),
            );
          }
          if (qs.get("run_id") === "99") {
            return Promise.resolve(
              jsonResponse({
                orders: [sampleCostcoOrder],
                total_count: 1,
                limit: 25,
                offset: 0,
              } satisfies OrderListResponse),
            );
          }
          return Promise.resolve(jsonResponse(sampleOrdersPage1));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp("/orders?run_id=42&needs_review=true");

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Showing orders from sync run #42");
      expect(container.textContent).toContain("WM-REV-1");
      const row = Array.from(container.querySelectorAll("tbody tr")).find((tr) =>
        tr.textContent?.includes("WM-REV-1"),
      );
      const warnBadges = Array.from(row?.querySelectorAll(".badge-warn") ?? []).map((el) =>
        el.textContent?.trim(),
      );
      expect(warnBadges).toContain("Needs review");
    });

    const reviewBox = container.querySelector("#orders-needs-review") as HTMLInputElement;
    expect(reviewBox.checked).toBe(true);
    expect(
      requestedUrls.some((u) => u.includes("run_id=42") && u.includes("needs_review=true")),
    ).toBe(true);

    // Changing provider keeps URL synchronized with active filters (not stale initial URL params).
    const providerSelect = container.querySelector("#orders-provider") as HTMLSelectElement;
    providerSelect.value = "costco";
    providerSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    expect(window.location.search).toBe("?run_id=42&needs_review=true&provider=costco");

    // Reset provider back before checking Clear run filter URL behavior.
    providerSelect.value = "";
    providerSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    expect(window.location.search).toBe("?run_id=42&needs_review=true");
    await vi.waitFor(() => {
      flush();
      const btn = Array.from(container.querySelectorAll("button")).find(
        (b) => b.textContent?.trim() === "Clear run filter",
      );
      expect(btn?.disabled).toBe(false);
    });

    // Clear run filter keeps needs_review=true while removing run_id from URL and query.
    requestedUrls.length = 0;
    const clearRunBtn = Array.from(container.querySelectorAll("button")).find(
      (b) => b.textContent?.trim() === "Clear run filter",
    );
    clearRunBtn?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).not.toContain("Showing orders from sync run");
      expect(container.textContent).toContain(ENCODED_SAMPLE_ORDER_ID);
    });
    expect(window.location.search).toBe("?needs_review=true");
    const afterClearUrl = requestedUrls.find((u) => u.startsWith("/api/orders?"));
    expect(afterClearUrl).toContain("needs_review=true");
    expect(afterClearUrl).not.toContain("run_id=");

    // Uncheck Needs review only -> drops needs_review param from both request and URL.
    requestedUrls.length = 0;
    reviewBox.checked = false;
    reviewBox.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(
        requestedUrls.some((u) => u.startsWith("/api/orders?") && !u.includes("needs_review")),
      ).toBe(true);
    });
    expect(window.location.search).toBe("");

    // Re-checking Needs review only writes needs_review=true back to the URL.
    reviewBox.checked = true;
    reviewBox.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    expect(window.location.search).toBe("?needs_review=true");

    // Navigating to another run query while mounted updates filters and refetches.
    navigate("/orders?run_id=99");
    flush();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Showing orders from sync run #99");
      expect(container.textContent).toContain("COSTCO-2002");
    });
  });

  it("supports lazy dry-run inline category override on OrderDetailView with 502 retry and 401 handling", async () => {
    setStoredToken("detail-override-token");
    const dryRunDetail: OrderDetailResponse = {
      ...sampleOrderDetail,
      status: "dry-run",
      dry_run: true,
    };
    let catCalls = 0;
    let putCalls = 0;
    let putPayload: unknown;

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        const method = init?.method ?? "GET";
        if (method === "GET" && url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(jsonResponse(dryRunDetail));
        }
        if (method === "GET" && url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}/ledgers`) {
          return Promise.resolve(jsonResponse(sampleLedgers));
        }
        if (method === "GET" && url === `/api/undo/snapshots/${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(jsonResponse({ ...sampleSnapshots, revertible: false }));
        }
        if (method === "GET" && url === "/api/categories?eligible=true") {
          catCalls += 1;
          if (catCalls === 1) {
            return Promise.resolve(
              jsonResponse(
                { code: ErrCodeMonarchAuthFailed, message: "Monarch session expired" },
                502,
                "Bad Gateway",
              ),
            );
          }
          return Promise.resolve(
            jsonResponse({
              count: 2,
              categories: [
                { id: "cat-tools", name: "Tools", eligible: true },
                { id: "cat-home", name: "Home Improvement", eligible: true },
              ],
            }),
          );
        }
        if (method === "PUT" && url === "/api/cache") {
          putCalls += 1;
          putPayload = JSON.parse(String(init?.body ?? "{}"));
          if (putCalls === 1) {
            return Promise.resolve(
              jsonResponse({
                entry: {
                  cache_key: "cordless drill bit set",
                  item_name: "Cordless Drill Bit Set",
                  category_id: "cat-home",
                  category_name: "Home Improvement",
                  source: "user",
                  confidence: 1,
                  needs_review: false,
                  hit_count: 1,
                  created_at: "2026-12-21T10:00:00Z",
                  updated_at: "2026-12-21T10:00:00Z",
                  last_used_at: "2026-12-21T10:00:00Z",
                },
              }),
            );
          }
          return Promise.resolve(
            jsonResponse({ code: ErrCodeUnauthorized, message: "invalid token" }, 401),
          );
        }
        throw new Error(`unexpected fetch: ${method} ${url}`);
      }),
    );

    const container = mountApp(`/orders/${ENCODED_SAMPLE_ORDER_PATH}`);
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Cordless Drill Bit Set");
    });
    expect(catCalls).toBe(0);

    // Click Override -> first categories fetch fails with 502, preserving token.
    container
      .querySelector<HTMLButtonElement>(
        'button[aria-label="Override category for Cordless Drill Bit Set"]',
      )
      ?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "Monarch authentication failed: Monarch session expired. Local API token preserved.",
      );
    });
    expect(getStoredToken()).toBe("detail-override-token");

    // Retry categories succeeds and unmounts alert.
    Array.from(container.querySelectorAll("button"))
      .find((b) => b.textContent?.trim() === "Retry categories")
      ?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(
        container.querySelector<HTMLSelectElement>(
          'select[aria-label="New category for Cordless Drill Bit Set"]',
        ),
      ).not.toBeNull();
    });

    const catSelect = container.querySelector<HTMLSelectElement>(
      'select[aria-label="New category for Cordless Drill Bit Set"]',
    ) as HTMLSelectElement;
    catSelect.value = "cat-home";
    catSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    Array.from(container.querySelectorAll("button"))
      .find((b) => b.textContent?.trim() === "Save")
      ?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector(".ok-banner")?.textContent).toContain(
        'Saved user cache override for "Cordless Drill Bit Set" → Home Improvement.',
      );
    });
    expect(putPayload).toEqual({
      item_name: "Cordless Drill Bit Set",
      category_id: "cat-home",
      category_name: "Home Improvement",
    });

    // 401 on subsequent override clears token and opens TokenPrompt.
    container
      .querySelector<HTMLButtonElement>('button[aria-label="Override category for LED Bulbs"]')
      ?.click();
    flush();
    const ledSelect = container.querySelector<HTMLSelectElement>(
      'select[aria-label="New category for LED Bulbs"]',
    ) as HTMLSelectElement;
    ledSelect.value = "cat-tools";
    ledSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    Array.from(container.querySelectorAll("button"))
      .find((b) => b.textContent?.trim() === "Save")
      ?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("#token-prompt-heading")?.textContent).toBe(
        "API token required",
      );
    });
    expect(getStoredToken()).toBeNull();
  });

  it("renders tabbed Audit Trail (Monarch transactions, Payment ledgers, Attempts) with keyboard navigation and stacked Undo snapshots", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(jsonResponse(sampleOrderDetail));
        }
        if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}/ledgers`) {
          return Promise.resolve(jsonResponse(sampleLedgers));
        }
        if (url === `/api/undo/snapshots/${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(jsonResponse(sampleSnapshots));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp(`/orders/${ENCODED_SAMPLE_ORDER_PATH}`);
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("#audit-tab-txns")).not.toBeNull();
      expect(container.querySelector(".undo-snapshot-list")).not.toBeNull();
    });

    const txnsTab = container.querySelector<HTMLButtonElement>("#audit-tab-txns");
    const ledgersTab = container.querySelector<HTMLButtonElement>("#audit-tab-ledgers");
    const attemptsTab = container.querySelector<HTMLButtonElement>("#audit-tab-attempts");
    const txnsPanel = container.querySelector<HTMLElement>("#audit-panel-txns");
    const ledgersPanel = container.querySelector<HTMLElement>("#audit-panel-ledgers");
    const attemptsPanel = container.querySelector<HTMLElement>("#audit-panel-attempts");

    // Initially Monarch transactions tab is active; ledgers and attempts panels are hidden.
    expect(txnsTab?.getAttribute("aria-selected")).toBe("true");
    expect(txnsPanel?.hidden).toBe(false);
    expect(ledgersPanel?.hidden).toBe(true);
    expect(attemptsPanel?.hidden).toBe(true);

    // Click Payment ledgers tab -> reveals ledgers panel, hides transactions panel.
    ledgersTab?.click();
    flush();
    expect(ledgersTab?.getAttribute("aria-selected")).toBe("true");
    expect(txnsPanel?.hidden).toBe(true);
    expect(ledgersPanel?.hidden).toBe(false);
    expect(ledgersPanel?.textContent).toContain("Visa •••• 4242");

    // Focus Payment ledgers tab and verify ArrowRight -> Attempts (focus + selection + tabindex).
    ledgersTab?.focus();
    ledgersTab?.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowRight", bubbles: true }));
    flush();
    expect(document.activeElement).toBe(attemptsTab);
    expect(attemptsTab?.getAttribute("aria-selected")).toBe("true");
    expect(attemptsTab?.getAttribute("tabindex")).toBe("0");
    expect(ledgersTab?.getAttribute("tabindex")).toBe("-1");
    expect(attemptsPanel?.hidden).toBe(false);
    expect(ledgersPanel?.hidden).toBe(true);
    expect(attemptsPanel?.textContent).toContain("temporary timeout");

    // ArrowRight wraps from Attempts -> Monarch transactions; ArrowLeft wraps back -> Attempts; Home/End jump to ends.
    attemptsTab?.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowRight", bubbles: true }));
    flush();
    expect(document.activeElement).toBe(txnsTab);
    expect(txnsTab?.getAttribute("aria-selected")).toBe("true");

    txnsTab?.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowLeft", bubbles: true }));
    flush();
    expect(document.activeElement).toBe(attemptsTab);
    expect(attemptsTab?.getAttribute("aria-selected")).toBe("true");

    attemptsTab?.dispatchEvent(new KeyboardEvent("keydown", { key: "Home", bubbles: true }));
    flush();
    expect(document.activeElement).toBe(txnsTab);
    expect(txnsTab?.getAttribute("aria-selected")).toBe("true");

    txnsTab?.dispatchEvent(new KeyboardEvent("keydown", { key: "End", bubbles: true }));
    flush();
    expect(document.activeElement).toBe(attemptsTab);
    expect(attemptsTab?.getAttribute("aria-selected")).toBe("true");

    // Undo snapshots render as compact stacked cards inside the right rail (no 8-col table clipping).
    expect(container.querySelectorAll(".undo-snapshot-list .undo-snapshot-item")).toHaveLength(1);
    expect(container.querySelector(".undo-workbench table")).toBeNull();

    // Items table merges SKU cleanly inside the Item cell (no separate SKU column).
    const itemHeaders = Array.from(container.querySelectorAll(".order-items-table thead th")).map(
      (th) => th.textContent?.trim(),
    );
    expect(itemHeaders).not.toContain("SKU");
    expect(container.querySelector(".order-item-cell .order-item-sku")?.textContent).toBe(
      "HD-9988",
    );
  });

  it("cross-highlights Line Items when pinning SplitBar segments or right-rail Splits and clears via Clear or Escape", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(jsonResponse(sampleOrderDetail));
        }
        if (url === `/api/orders/${ENCODED_SAMPLE_ORDER_PATH}/ledgers`) {
          return Promise.resolve(jsonResponse(sampleLedgers));
        }
        if (url === `/api/undo/snapshots/${ENCODED_SAMPLE_ORDER_PATH}`) {
          return Promise.resolve(jsonResponse(sampleSnapshots));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountApp(`/orders/${ENCODED_SAMPLE_ORDER_PATH}`);
    await vi.waitFor(() => {
      flush();
      expect(container.querySelectorAll(".order-items-table tbody tr")).toHaveLength(2);
      expect(container.querySelectorAll("svg rect[data-segment-label]")).toHaveLength(2);
    });

    const itemRows = () =>
      Array.from(container.querySelectorAll<HTMLTableRowElement>(".order-items-table tbody tr"));
    const toolsRect = container.querySelector<SVGRectElement>(
      'svg rect[data-segment-label="Tools"]',
    );
    expect(toolsRect).not.toBeNull();

    // 1. Clicking SplitBar SVG rect pins "Tools" -> highlights Tools row, dims Home Improvement row, shows filter chip.
    toolsRect?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    flush();

    expect(itemRows()[0]?.classList.contains("order-item-row-highlighted")).toBe(true);
    expect(itemRows()[1]?.classList.contains("order-item-row-dimmed")).toBe(true);
    expect(container.querySelector(".order-category-filter-chip")?.textContent).toContain(
      "Showing: Tools",
    );
    const splitButtons = Array.from(
      container.querySelectorAll<HTMLButtonElement>(".order-split-btn"),
    );
    expect(splitButtons[0]?.getAttribute("aria-pressed")).toBe("true");
    expect(splitButtons[1]?.getAttribute("aria-pressed")).toBe("false");

    // 2. Clicking right-rail "Home Improvement" split switches selection cleanly.
    splitButtons[1]?.click();
    flush();
    expect(itemRows()[0]?.classList.contains("order-item-row-dimmed")).toBe(true);
    expect(itemRows()[1]?.classList.contains("order-item-row-highlighted")).toBe(true);
    expect(container.querySelector(".order-category-filter-chip")?.textContent).toContain(
      "Showing: Home Improvement",
    );
    expect(splitButtons[1]?.getAttribute("aria-pressed")).toBe("true");

    // 3. Pressing Escape resets selection and removes row highlighting and filter chip.
    window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    flush();
    expect(container.querySelector(".order-category-filter-chip")).toBeNull();
    expect(itemRows()[0]?.classList.contains("order-item-row-dimmed")).toBe(false);
    expect(itemRows()[1]?.classList.contains("order-item-row-highlighted")).toBe(false);

    // 4. Pinning again and clicking the inline "Clear" button clears selection.
    splitButtons[0]?.click();
    flush();
    expect(container.querySelector(".order-category-filter-chip")).not.toBeNull();
    container.querySelector<HTMLButtonElement>(".order-filter-clear-btn")?.click();
    flush();
    expect(container.querySelector(".order-category-filter-chip")).toBeNull();
    expect(splitButtons[0]?.getAttribute("aria-pressed")).toBe("false");
  });
});
