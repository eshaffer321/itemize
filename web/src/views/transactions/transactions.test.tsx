import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "../../App";
import { clearStoredToken } from "../../api";
import { navigate } from "../../router";
import {
  type CategoryListResponse,
  ErrCodeMonarchAuthFailed,
  ErrCodeServiceUnavailable,
  ErrCodeUnauthorized,
  type TransactionDetailResponse,
  type TransactionListResponse,
  type TransactionResponse,
} from "../../types.generated";

let dispose: (() => void) | undefined;

const sampleTxn1: TransactionResponse = {
  id: "txn/1:a",
  date: "2026-12-20",
  amount: -84.25,
  pending: false,
  hide_from_reports: false,
  plaid_name: "COSTCO WHSE #100",
  merchant: { id: "m-1", name: "Costco" },
  notes: "Weekly run",
  has_splits: true,
  is_recurring: false,
  needs_review: true,
  created_at: "2026-12-20T10:00:00Z",
  updated_at: "2026-12-20T12:00:00Z",
  account: {
    id: "acc-1",
    display_name: "Checking",
    mask: "1234",
    logo_url: "https://cdn.example.invalid/logo.png",
  },
  category: { id: "cat-1", name: "Groceries", is_system_category: false },
  tags: [{ id: "t-1", name: "Household", color: "#3366ff" }],
};

const sampleTxn2: TransactionResponse = {
  id: "txn-2",
  date: "2026-12-19",
  amount: 12.5,
  pending: true,
  hide_from_reports: false,
  plaid_name: "STORE REFUND",
  has_splits: false,
  is_recurring: false,
  needs_review: false,
  created_at: "2026-12-19T09:00:00Z",
  updated_at: "2026-12-19T09:00:00Z",
};

const page1Response: TransactionListResponse = {
  transactions: [sampleTxn1, sampleTxn2],
  total_count: 4,
  limit: 2,
  offset: 0,
  has_more: true,
};

const page2Response: TransactionListResponse = {
  transactions: [
    {
      id: "txn-3",
      date: "2026-12-18",
      amount: -19.99,
      pending: false,
      hide_from_reports: false,
      merchant: { id: "m-3", name: "Target" },
      has_splits: false,
      is_recurring: true,
      needs_review: false,
      created_at: "2026-12-18T08:00:00Z",
      updated_at: "2026-12-18T08:00:00Z",
    },
  ],
  total_count: 4,
  limit: 2,
  offset: 2,
  has_more: false,
};

const detailTxn1: TransactionDetailResponse = {
  ...sampleTxn1,
  original_merchant: "COSTCO WHSE ORIGINAL",
  original_category: { id: "cat-0", name: "Shopping", is_system_category: false },
  splits: [
    {
      id: "sp-1",
      amount: -60,
      category: { id: "cat-1", name: "Groceries", is_system_category: false },
      merchant: { id: "m-1", name: "Costco" },
      notes: "Produce",
    },
    {
      id: "sp-2",
      amount: -24.25,
      category: { id: "cat-2", name: "Household", is_system_category: false },
      notes: "Paper towels",
    },
  ],
};

const detailTxn2: TransactionDetailResponse = {
  ...sampleTxn2,
  notes: "Refund note",
  splits: [],
};

const activeCategories: CategoryListResponse = {
  categories: [
    {
      id: "cat-1",
      name: "Groceries",
      icon: "G",
      is_system_category: false,
      is_disabled: false,
      eligible: true,
      group: { id: "g-1", name: "Food", type: "expense" },
    },
    {
      id: "cat-9",
      name: "Transfers",
      is_system_category: true,
      is_disabled: false,
      eligible: false,
      group: { id: "g-2", name: "Transfers", type: "transfer" },
    },
  ],
  total_count: 3,
  eligible_count: 1,
  excluded_categories: ["Transfers"],
};

const allCategories: CategoryListResponse = {
  ...activeCategories,
  categories: [
    ...activeCategories.categories,
    {
      id: "cat-10",
      name: "Old Pets",
      is_system_category: false,
      is_disabled: true,
      eligible: false,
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
      // Zero-delay macrotask boundary (not a sleep) so the full microtask chain
      // (mock wrapper -> requestJSON -> view handler) drains before bodyParsed resolves.
      const channel = new MessageChannel();
      channel.port1.onmessage = () => {
        channel.port1.close();
        channel.port2.close();
        resolveParsed();
      };
      channel.port2.postMessage(null);
    }
  });
  return { response, bodyParsed };
}

function mountTransactions(): HTMLDivElement {
  navigate("/transactions", { replace: true });
  flush();
  const container = document.createElement("div");
  document.body.append(container);
  dispose = render(() => <App />, container);
  flush();
  return container;
}

function findButton(container: ParentNode, text: string): HTMLButtonElement | undefined {
  return Array.from(container.querySelectorAll("button")).find((b) => b.textContent === text);
}

function mustFindButton(container: ParentNode, text: string): HTMLButtonElement {
  const btn = findButton(container, text);
  if (!btn) {
    throw new Error(`button not found: ${text}`);
  }
  return btn;
}

function mustQuery<T extends Element>(container: ParentNode, selector: string): T {
  const el = container.querySelector<T>(selector);
  if (!el) {
    throw new Error(`element not found: ${selector}`);
  }
  return el;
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

describe("TransactionsView", () => {
  it("loads default transactions without fetching categories on mount and marks nav active", async () => {
    let resolveTxns!: (res: Response) => void;
    const txnsPending = new Promise<Response>((resolve) => {
      resolveTxns = resolve;
    });
    const fetchMock = vi.fn((url: string) => {
      if (url === "/api/transactions?days_back=30&limit=50&offset=0") {
        return txnsPending;
      }
      throw new Error(`unexpected fetch URL: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountTransactions();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Loading transactions…");
    });

    resolveTxns(jsonResponse(page1Response));

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).not.toContain("Loading transactions…");
      expect(container.textContent).toContain("Costco");
      expect(container.textContent).toContain("Checking (••1234)");
      expect(container.textContent).toContain("-$84.25");
      expect(container.textContent).toContain("STORE REFUND");
      expect(container.textContent).toContain("$12.50");
      expect(container.textContent).toContain("Showing 1–2 of 4");
    });

    const nav = container.querySelector('nav[aria-label="Primary"] a[href="/transactions"]');
    expect(nav?.getAttribute("aria-current")).toBe("page");
    expect(container.textContent).toContain("Split");
    expect(container.textContent).toContain("Review");
    expect(container.textContent).toContain("Pending");
    // Must never embed external account logo URLs or data: URIs (CSP).
    expect(container.querySelector(".txn-table img")).toBeNull();
    for (const img of Array.from(container.querySelectorAll("img"))) {
      const src = img.getAttribute("src") ?? "";
      expect(src).not.toMatch(/^(?:https?:|\/\/|data:)/i);
      expect(src).not.toContain("cdn.example.invalid");
    }
    // Must never fetch categories until the Categories tab is selected.
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock).toHaveBeenCalledWith("/api/transactions?days_back=30&limit=50&offset=0", {
      headers: { Accept: "application/json" },
    });
  });

  it("validates filter form, submits query params, and preserves committed offset/rows when pagination or filter fails", async () => {
    let page2Attempts = 0;
    let failFilter = false;
    const requestedUrls: string[] = [];

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        requestedUrls.push(url);
        if (url === "/api/transactions?days_back=30&limit=50&offset=0") {
          return Promise.resolve(jsonResponse(page1Response));
        }
        if (url === "/api/transactions?days_back=30&limit=2&offset=2") {
          page2Attempts++;
          if (page2Attempts === 1) {
            return Promise.resolve(
              jsonResponse({ code: "bad_gateway", message: "Monarch timeout" }, 502, "Bad Gateway"),
            );
          }
          return Promise.resolve(jsonResponse(page2Response));
        }
        if (url === "/api/transactions?search=coffee&days_back=7&pending=true&limit=25&offset=0") {
          if (failFilter) {
            return Promise.resolve(
              jsonResponse(
                { code: ErrCodeServiceUnavailable, message: "Monarch is not configured" },
                503,
                "Service Unavailable",
              ),
            );
          }
          return Promise.resolve(
            jsonResponse({
              transactions: [],
              total_count: 20,
              limit: 25,
              offset: 0,
              has_more: true,
            } satisfies TransactionListResponse),
          );
        }
        if (url === "/api/transactions?search=coffee&days_back=7&pending=true&limit=25&offset=25") {
          return Promise.resolve(
            jsonResponse({
              transactions: [sampleTxn2],
              total_count: 40,
              limit: 25,
              offset: 25,
              has_more: false,
            } satisfies TransactionListResponse),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountTransactions();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Showing 1–2 of 4");
    });

    // Failed Next does NOT clear page 1 rows or advance offset.
    mustFindButton(container, "Next").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("Monarch timeout");
      expect(container.textContent).toContain("Costco");
      expect(container.textContent).toContain("Showing 1–2 of 4");
    });

    // Clicking the error banner Retry button re-sends the failed offset=2 request (not offset=0) and clears the error.
    mustFindButton(container, "Retry").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.textContent).toContain("Target");
      expect(container.textContent).toContain("Showing 3–3 of 4");
      expect(mustFindButton(container, "Next").disabled).toBe(true);
      expect(mustFindButton(container, "Previous").disabled).toBe(false);
    });

    expect(requestedUrls.filter((u) => u.includes("offset=2"))).toHaveLength(2);
    expect(requestedUrls.some((u) => u.includes("offset=4"))).toBe(false);

    // Invalid days_back is rejected client-side without calling fetch.
    const countBeforeInvalid = requestedUrls.length;
    const daysInput = mustQuery<HTMLInputElement>(container, "#txn-days-back");
    daysInput.value = "0";
    daysInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    mustQuery<HTMLFormElement>(container, "form").dispatchEvent(
      new Event("submit", { bubbles: true, cancelable: true }),
    );
    flush();

    expect(container.querySelector('[role="alert"]')?.textContent).toContain(
      "Days back must be a positive whole number.",
    );
    expect(requestedUrls).toHaveLength(countBeforeInvalid);

    // Valid filter submit that fails with 503 preserves existing page rows.
    const searchInput = mustQuery<HTMLInputElement>(container, "#txn-search");
    searchInput.value = "coffee";
    searchInput.dispatchEvent(new Event("input", { bubbles: true }));
    daysInput.value = "7";
    daysInput.dispatchEvent(new Event("input", { bubbles: true }));
    const limitSelect = mustQuery<HTMLSelectElement>(container, "#txn-limit");
    limitSelect.value = "25";
    limitSelect.dispatchEvent(new Event("change", { bubbles: true }));
    const pendingBox = mustQuery<HTMLInputElement>(container, "#txn-pending");
    pendingBox.checked = true;
    pendingBox.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    failFilter = true;
    mustQuery<HTMLFormElement>(container, "form").dispatchEvent(
      new Event("submit", { bubbles: true, cancelable: true }),
    );
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="status"]')?.textContent).toContain(
        "Transactions unavailable: Monarch is not configured",
      );
      expect(container.textContent).toContain("Target");
    });

    // Clicking Retry on the 503 banner re-sends the failed filter query (not the old unfiltered query).
    failFilter = false;
    mustFindButton(container, "Retry").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="status"]')).toBeNull();
      expect(container.textContent).toContain("No pending transactions on this page.");
      expect(container.textContent).toContain("0 pending on this page (20 total transactions)");
    });
    expect(
      requestedUrls.filter(
        (u) => u === "/api/transactions?search=coffee&days_back=7&pending=true&limit=25&offset=0",
      ),
    ).toHaveLength(2);

    // Non-empty pending page shows page-scoped wording instead of misleading global range.
    mustFindButton(container, "Next").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain(
        "1 pending on this page (offset 25, 40 total transactions)",
      );
      expect(container.textContent).not.toContain("Showing 26–");
    });
  });

  it("opens expandable detail panel with encoded ID, renders splits/tags/notes, and guards stale responses", async () => {
    const token = "txn-detail-token-0123456789abcd";
    window.sessionStorage.setItem("itemize.apiToken", token);

    let resolveFirstDetail!: (res: Response) => void;
    const firstDetailPending = new Promise<Response>((resolve) => {
      resolveFirstDetail = resolve;
    });
    let detailCalls = 0;

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/transactions?days_back=30&limit=50&offset=0") {
          return Promise.resolve(jsonResponse(page1Response));
        }
        if (url === "/api/transactions/txn%2F1%3Aa") {
          detailCalls++;
          if (detailCalls === 1) return firstDetailPending;
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeMonarchAuthFailed, message: "Monarch auth expired on detail" },
              502,
              "Bad Gateway",
            ),
          );
        }
        if (url === "/api/transactions/txn-2") {
          return Promise.resolve(jsonResponse(detailTxn2));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountTransactions();
    await vi.waitFor(() => {
      flush();
      expect(findButton(container, "Costco")).toBeDefined();
    });

    // Start slow fetch for txn/1:a, then immediately click txn-2.
    mustFindButton(container, "Costco").click();
    flush();
    mustFindButton(container, "STORE REFUND").click();
    flush();

    await vi.waitFor(() => {
      flush();
      const drawer = container.querySelector("#transaction-detail-panel");
      expect(drawer?.textContent).toContain("Refund note");
      expect(drawer?.textContent).toContain("Not split.");
    });

    // Late resolution for txn/1:a must NOT overwrite txn-2's drawer.
    const lateDetail = trackedJsonResponse(detailTxn1);
    resolveFirstDetail(lateDetail.response);
    await lateDetail.bodyParsed;
    flush();

    const drawerAfterStale = container.querySelector("#transaction-detail-panel");
    expect(drawerAfterStale?.textContent).toContain("Refund note");
    expect(drawerAfterStale?.textContent).not.toContain("COSTCO WHSE ORIGINAL");

    // Re-open txn/1:a and verify 502 monarch_auth_failed keeps local API token.
    mustFindButton(container, "Costco").click();
    flush();
    await vi.waitFor(() => {
      flush();
      const drawer = container.querySelector("#transaction-detail-panel");
      expect(drawer?.querySelector('[role="alert"]')?.textContent).toContain(
        "Monarch auth expired on detail",
      );
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(token);
      expect(container.querySelector("form")).not.toBeNull();
    });

    mustFindButton(container, "Close").click();
    flush();
    expect(container.querySelector("#transaction-detail-panel")).toBeNull();
  });

  it("switches to Categories tab via keyboard, loads lazily, toggles include_disabled, and handles stale/failed toggles", async () => {
    let resolveSlowDisabled!: (res: Response) => void;
    const slowDisabledPending = new Promise<Response>((resolve) => {
      resolveSlowDisabled = resolve;
    });
    let disabledCalls = 0;

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/transactions?days_back=30&limit=50&offset=0") {
          return Promise.resolve(jsonResponse(page1Response));
        }
        if (url === "/api/categories") {
          return Promise.resolve(jsonResponse(activeCategories));
        }
        if (url === "/api/categories?include_disabled=true") {
          disabledCalls++;
          if (disabledCalls === 1) return slowDisabledPending;
          if (disabledCalls === 2) {
            return Promise.resolve(
              jsonResponse(
                { code: "bad_gateway", message: "categories failed" },
                502,
                "Bad Gateway",
              ),
            );
          }
          return Promise.resolve(jsonResponse(allCategories));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountTransactions();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Costco");
    });

    // Keyboard ArrowRight switches to Categories tab and triggers lazy fetch.
    const txnTab = mustQuery<HTMLButtonElement>(container, "#tab-transactions");
    txnTab.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowRight", bubbles: true }));
    flush();

    const catTab = mustQuery<HTMLButtonElement>(container, "#tab-categories");
    expect(catTab.getAttribute("aria-selected")).toBe("true");

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("1 eligible of 3 total");
      expect(container.textContent).toContain("G Groceries");
      expect(container.textContent).toContain("Eligible");
      expect(container.textContent).toContain("Excluded");
      expect(container.textContent).toContain("Transfers");
      expect(container.textContent).not.toContain("Old Pets");
    });

    // Toggle include_disabled ON (slow), then immediately OFF before it settles -> stale guard discards slow ON.
    const toggle = mustQuery<HTMLInputElement>(container, "#cat-include-disabled");
    toggle.checked = true;
    toggle.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    toggle.checked = false;
    toggle.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Groceries");
      expect(toggle.checked).toBe(false);
    });

    const staleAll = trackedJsonResponse(allCategories);
    resolveSlowDisabled(staleAll.response);
    await staleAll.bodyParsed;
    flush();
    expect(container.textContent).not.toContain("Old Pets");

    // Failed include_disabled toggle resets checkbox back to false and preserves existing rows.
    toggle.checked = true;
    toggle.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("categories failed");
      expect(toggle.checked).toBe(false);
      expect(container.textContent).toContain("Groceries");
    });

    // Succeeding toggle loads disabled category and unmounts alert.
    toggle.checked = true;
    toggle.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.textContent).toContain("Old Pets");
      expect(container.textContent).toContain("Disabled");
    });
  });

  it("retries the failed include_disabled toggle request on Categories banner Retry", async () => {
    const requestedUrls: string[] = [];
    let activeCalls = 0;
    let disabledCalls = 0;

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        requestedUrls.push(url);
        if (url === "/api/transactions?days_back=30&limit=50&offset=0") {
          return Promise.resolve(jsonResponse(page1Response));
        }
        if (url === "/api/categories") {
          activeCalls++;
          if (activeCalls === 2) {
            return Promise.resolve(
              jsonResponse(
                { code: "bad_gateway", message: "active categories failed" },
                502,
                "Bad Gateway",
              ),
            );
          }
          return Promise.resolve(jsonResponse(activeCategories));
        }
        if (url === "/api/categories?include_disabled=true") {
          disabledCalls++;
          if (disabledCalls === 1) {
            return Promise.resolve(
              jsonResponse(
                { code: "bad_gateway", message: "disabled categories failed" },
                502,
                "Bad Gateway",
              ),
            );
          }
          return Promise.resolve(jsonResponse(allCategories));
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountTransactions();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Costco");
    });

    mustQuery<HTMLButtonElement>(container, "#tab-categories").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Groceries");
      expect(container.textContent).not.toContain("Old Pets");
    });

    // Fail toggling include_disabled ON.
    const toggle = mustQuery<HTMLInputElement>(container, "#cat-include-disabled");
    toggle.checked = true;
    toggle.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "disabled categories failed",
      );
      expect(toggle.checked).toBe(false);
    });

    // Retry must re-send include_disabled=true, clear the alert, render disabled categories, and sync the checkbox.
    mustFindButton(container, "Retry").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.textContent).toContain("Old Pets");
      expect(container.textContent).toContain("Disabled");
      expect(toggle.checked).toBe(true);
    });

    expect(requestedUrls.filter((u) => u === "/api/categories")).toHaveLength(1);
    expect(requestedUrls.filter((u) => u === "/api/categories?include_disabled=true")).toHaveLength(
      2,
    );

    // Symmetrically, fail toggling include_disabled OFF and verify Retry re-sends /api/categories without include_disabled=true.
    toggle.checked = false;
    toggle.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "active categories failed",
      );
      expect(toggle.checked).toBe(true);
      expect(container.textContent).toContain("Old Pets");
    });

    mustFindButton(container, "Retry").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(container.textContent).toContain("Groceries");
      expect(container.textContent).not.toContain("Old Pets");
      expect(toggle.checked).toBe(false);
    });

    expect(requestedUrls.filter((u) => u === "/api/categories")).toHaveLength(3);
    expect(requestedUrls.filter((u) => u === "/api/categories?include_disabled=true")).toHaveLength(
      2,
    );
  });

  it("renders splits in detail panel for successful detail fetch and handles 502/401 token flows", async () => {
    const oldToken = "old-txn-token-0123456789abcdef0";
    const newToken = "new-txn-token-0123456789abcdef0";
    window.sessionStorage.setItem("itemize.apiToken", oldToken);
    let rejectWith401 = false;

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        const auth = (init?.headers as Record<string, string> | undefined)?.Authorization;
        if (rejectWith401 && auth === `Bearer ${oldToken}`) {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeUnauthorized, message: "authentication required" },
              401,
              "Unauthorized",
            ),
          );
        }
        if (url === "/api/transactions?days_back=30&limit=50&offset=0") {
          return Promise.resolve(jsonResponse(page1Response));
        }
        if (url === "/api/transactions/txn%2F1%3Aa") {
          return Promise.resolve(jsonResponse(detailTxn1));
        }
        if (url === "/api/categories") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeMonarchAuthFailed, message: "Monarch auth expired on categories" },
              502,
              "Bad Gateway",
            ),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountTransactions();
    await vi.waitFor(() => {
      flush();
      expect(findButton(container, "Costco")).toBeDefined();
    });

    // Open txn/1:a and verify full detail metadata and split rows.
    mustFindButton(container, "Costco").click();
    flush();

    await vi.waitFor(() => {
      flush();
      const drawer = mustQuery(container, "#transaction-detail-panel");
      expect(drawer.textContent).toContain("COSTCO WHSE ORIGINAL");
      expect(drawer.textContent).toContain("Shopping");
      expect(drawer.textContent).toContain("Weekly run");
      expect(drawer.textContent).toContain("Household");
      expect(drawer.textContent).toContain("Produce");
      expect(drawer.textContent).toContain("-$60.00");
      expect(drawer.textContent).toContain("Paper towels");
      expect(drawer.textContent).toContain("-$24.25");
    });

    // 502 monarch_auth_failed on Categories tab keeps local API token.
    mustQuery<HTMLButtonElement>(container, "#tab-categories").click();
    flush();
    await vi.waitFor(() => {
      flush();
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "Monarch auth expired on categories",
      );
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(oldToken);
    });

    // Switch back, trigger 401 on refresh -> opens TokenPrompt, clears old token, recovers with new token.
    mustQuery<HTMLButtonElement>(container, "#tab-transactions").click();
    flush();
    rejectWith401 = true;
    mustQuery<HTMLFormElement>(container, "form").dispatchEvent(
      new Event("submit", { bubbles: true, cancelable: true }),
    );
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
    });

    submitToken(container, newToken);

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Costco");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(newToken);
    });
  });

  it("propagates 401 unauthorized from transaction detail and categories to TokenPrompt", async () => {
    const token1 = "txn-detail-401-token-0123456789";
    const token2 = "txn-cats-401-token-0123456789ab";
    const token3 = "txn-recovered-token-0123456789a";
    window.sessionStorage.setItem("itemize.apiToken", token1);

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        const auth = (init?.headers as Record<string, string> | undefined)?.Authorization;
        if (url === "/api/transactions?days_back=30&limit=50&offset=0") {
          return Promise.resolve(jsonResponse(page1Response));
        }
        if (url === "/api/transactions/txn%2F1%3Aa" && auth === `Bearer ${token1}`) {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeUnauthorized, message: "authentication required" },
              401,
              "Unauthorized",
            ),
          );
        }
        if (url === "/api/categories" && auth === `Bearer ${token2}`) {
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

    const container = mountTransactions();
    await vi.waitFor(() => {
      flush();
      expect(findButton(container, "Costco")).toBeDefined();
    });

    // 401 on GET /api/transactions/{id} clears token and transitions to TokenPrompt.
    mustFindButton(container, "Costco").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
    });

    submitToken(container, token2);

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Costco");
      expect(container.querySelector("h2")?.textContent).not.toBe("API token required");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(token2);
    });

    // 401 on GET /api/categories clears token and transitions to TokenPrompt.
    mustQuery<HTMLButtonElement>(container, "#tab-categories").click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector("h2")?.textContent).toBe("API token required");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBeNull();
    });

    submitToken(container, token3);

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Costco");
      expect(container.querySelector("h2")?.textContent).not.toBe("API token required");
      expect(window.sessionStorage.getItem("itemize.apiToken")).toBe(token3);
    });
  });

  it("ignores stale list responses and handles empty categories and transactions", async () => {
    let resolveSlowList!: (res: Response) => void;
    const slowListPending = new Promise<Response>((resolve) => {
      resolveSlowList = resolve;
    });

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/transactions?days_back=30&limit=50&offset=0") {
          return Promise.resolve(jsonResponse(page1Response));
        }
        if (url === "/api/transactions?search=slow&days_back=30&limit=50&offset=0") {
          return slowListPending;
        }
        if (url === "/api/transactions?search=fast&days_back=30&limit=50&offset=0") {
          return Promise.resolve(
            jsonResponse({
              transactions: [],
              total_count: 0,
              limit: 50,
              offset: 0,
              has_more: false,
            } satisfies TransactionListResponse),
          );
        }
        if (url === "/api/categories") {
          return Promise.resolve(
            jsonResponse({
              categories: [],
              total_count: 0,
              eligible_count: 0,
              excluded_categories: [],
            } satisfies CategoryListResponse),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountTransactions();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Costco");
    });

    const searchInput = mustQuery<HTMLInputElement>(container, "#txn-search");
    const form = mustQuery<HTMLFormElement>(container, "form");

    searchInput.value = "slow";
    searchInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    searchInput.value = "fast";
    searchInput.dispatchEvent(new Event("input", { bubbles: true }));
    flush();
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("No transactions match the current filters.");
    });

    const lateSlow = trackedJsonResponse(page1Response);
    resolveSlowList(lateSlow.response);
    await lateSlow.bodyParsed;
    flush();

    // Stale slow response must NOT bring back Costco.
    expect(container.textContent).toContain("No transactions match the current filters.");
    expect(container.textContent).not.toContain("Costco");

    mustQuery<HTMLButtonElement>(container, "#tab-categories").click();
    flush();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("No categories returned.");
      expect(container.textContent).toContain("No excluded categories configured.");
    });
  });

  it("opens split workspace with SVG SplitBar, closes on Escape restoring trigger focus, and focuses search on '/'", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        if (url === "/api/transactions?days_back=30&limit=50&offset=0") {
          return Promise.resolve(jsonResponse(page1Response));
        }
        if (url === "/api/transactions/txn%2F1%3Aa") {
          return Promise.resolve(
            jsonResponse({
              ...sampleTxn1,
              splits: [
                {
                  id: "sp-1",
                  amount: -50.25,
                  category: { id: "c-1", name: "Groceries", is_system_category: false },
                },
                {
                  id: "sp-2",
                  amount: -34.0,
                  category: { id: "c-2", name: "Household", is_system_category: false },
                },
              ],
            } satisfies TransactionDetailResponse),
          );
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountTransactions();
    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Costco");
    });

    // '/' focuses #txn-search.
    const searchInput = mustQuery<HTMLInputElement>(container, "#txn-search");
    window.dispatchEvent(
      new KeyboardEvent("keydown", { key: "/", bubbles: true, cancelable: true }),
    );
    expect(document.activeElement).toBe(searchInput);

    // Clicking the transaction row activates split workspace and renders SVG SplitBar with zero inline styles.
    const rowBtn = mustFindButton(container, "Costco");
    rowBtn.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.querySelector(".txn-workspace-split")).not.toBeNull();
      const drawer = mustQuery(container, "#transaction-detail-panel");
      expect(drawer.getAttribute("tabindex")).toBe("0");
      expect(drawer.querySelectorAll('svg[role="img"] rect')).toHaveLength(2);
      expect(drawer.querySelectorAll(".txn-splits-list .txn-split-row")).toHaveLength(2);
      expect(drawer.querySelector(".txn-splits table")).toBeNull();
      expect(drawer.querySelectorAll("[style]")).toHaveLength(0);
      const splitsEl = mustQuery(drawer, ".txn-splits-top");
      const metaGrid = mustQuery(drawer, ".txn-detail-grid");
      expect(
        splitsEl.compareDocumentPosition(metaGrid) & Node.DOCUMENT_POSITION_FOLLOWING,
      ).not.toBe(0);
    });

    // Pressing Escape dismisses the inspector and restores focus to the originating row button.
    const esc = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
    window.dispatchEvent(esc);
    flush();
    expect(esc.defaultPrevented).toBe(true);
    expect(container.querySelector("#transaction-detail-panel")).toBeNull();
    expect(container.querySelector(".txn-workspace-split")).toBeNull();
    expect(document.activeElement).toBe(rowBtn);
  });

  it("keeps the inspector mounted across rapid row switches while aborting superseded detail fetches", async () => {
    let resolveSecond!: (res: Response) => void;
    const secondPending = new Promise<Response>((resolve) => {
      resolveSecond = resolve;
    });
    const detailSignals: Array<AbortSignal | undefined> = [];

    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => {
        if (url === "/api/transactions?days_back=30&limit=50&offset=0") {
          return Promise.resolve(jsonResponse(page1Response));
        }
        if (url === "/api/transactions/txn%2F1%3Aa") {
          detailSignals.push(init?.signal ?? undefined);
          return Promise.resolve(jsonResponse(detailTxn1));
        }
        if (url === "/api/transactions/txn-2") {
          detailSignals.push(init?.signal ?? undefined);
          return secondPending;
        }
        throw new Error(`unexpected fetch URL: ${url}`);
      }),
    );

    const container = mountTransactions();
    await vi.waitFor(() => {
      flush();
      expect(findButton(container, "Costco")).toBeDefined();
    });

    // Load first row cleanly.
    mustFindButton(container, "Costco").click();
    flush();
    await vi.waitFor(() => {
      flush();
      const drawer = mustQuery(container, "#transaction-detail-panel");
      expect(drawer.textContent).toContain("COSTCO WHSE ORIGINAL");
      expect(drawer.getAttribute("aria-busy")).toBe("false");
    });

    // Switching to second row keeps existing inspector DOM mounted (no skeleton flash) and marks aria-busy.
    mustFindButton(container, "STORE REFUND").click();
    flush();
    const switchingDrawer = mustQuery(container, "#transaction-detail-panel");
    expect(switchingDrawer.getAttribute("aria-busy")).toBe("true");
    expect(switchingDrawer.classList.contains("txn-inspector-loading")).toBe(true);
    expect(switchingDrawer.textContent).not.toContain("Loading transaction details…");
    expect(switchingDrawer.textContent).toContain("COSTCO WHSE ORIGINAL");

    // Switching back before txn-2 resolves aborts txn-2's AbortSignal cleanly.
    mustFindButton(container, "Costco").click();
    flush();
    expect(detailSignals[1]?.aborted).toBe(true);

    // Resolve the aborted second response; inspector remains on Costco cleanly.
    resolveSecond(jsonResponse(detailTxn2));
    await vi.waitFor(() => {
      flush();
      const drawer = mustQuery(container, "#transaction-detail-panel");
      expect(drawer.getAttribute("aria-busy")).toBe("false");
      expect(drawer.textContent).toContain("COSTCO WHSE ORIGINAL");
    });
  });
});
