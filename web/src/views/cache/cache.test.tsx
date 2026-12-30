import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "../../App";
import { clearStoredToken, getStoredToken, setStoredToken } from "../../api";
import { navigate } from "../../router";
import {
  type CacheListResponse,
  type CacheSuggestRulesResponse,
  ErrCodeConflict,
  ErrCodeForbidden,
  ErrCodeMonarchAuthFailed,
  ErrCodeNotFound,
  ErrCodeServiceUnavailable,
  ErrCodeUnauthorized,
  ErrCodeValidation,
  type LearnResponse,
  type RulesListResponse,
} from "../../types.generated";
import { formatSuggestedRulesYaml, yamlDoubleQuote } from "./yaml";

let dispose: (() => void) | undefined;
const originalClipboardDescriptor = Object.getOwnPropertyDescriptor(
  Navigator.prototype,
  "clipboard",
);

const sampleCacheList: CacheListResponse = {
  count: 3,
  query: "",
  entries: [
    {
      cache_key: "2% milk 1/2 gal",
      item_name: "2% Milk 1/2 Gal",
      category_id: "cat-groc",
      category_name: "Groceries",
      source: "user",
      confidence: 1,
      needs_review: false,
      hit_count: 5,
      created_at: "2026-12-01T10:00:00Z",
      updated_at: "2026-12-20T10:00:00Z",
      last_used_at: "2026-12-25T10:00:00Z",
    },
    {
      cache_key: "dog food 30lb",
      item_name: "Dog Food 30lb",
      category_id: "cat-pets",
      category_name: "Pets",
      source: "learned",
      confidence: 0.92,
      needs_review: false,
      model: "gpt-4o-mini",
      hit_count: 3,
      created_at: "2026-12-02T10:00:00Z",
      updated_at: "2026-12-21T10:00:00Z",
      last_used_at: "2026-12-25T11:00:00Z",
    },
    {
      cache_key: "mystery gadget",
      item_name: "Mystery Gadget",
      category_id: "cat-misc",
      category_name: "Shopping",
      source: "llm",
      confidence: 0.42,
      needs_review: true,
      model: "gemini-2.5-flash",
      hit_count: 1,
      created_at: "2026-12-03T10:00:00Z",
      updated_at: "2026-12-22T10:00:00Z",
      last_used_at: "2026-12-25T12:00:00Z",
    },
  ],
};

const samplePreviewLearn: LearnResponse = {
  dry_run: true,
  days: 30,
  provider: "walmart",
  include_multi_item: false,
  summary: {
    records_scanned: 12,
    proposals: 1,
    skipped: 2,
    applied: 0,
    preserved: 0,
    skip_counts: {
      multi_item: 1,
      unchanged: 1,
    },
  },
  proposals: [
    {
      item_name: "Sparkling Water",
      cache_key: "sparkling water",
      old_category_id: "cat-misc",
      old_category_name: "Shopping",
      new_category_id: "cat-groc",
      new_category_name: "Groceries",
      order_id: "ORD-1001",
      provider: "walmart",
      processed_at: "2026-12-20T15:30:00Z",
    },
  ],
  skips: [
    {
      order_id: "ORD-1002",
      provider: "walmart",
      reason: "multi_item",
      detail: "Order contains multiple items",
    },
    {
      order_id: "ORD-1003",
      provider: "walmart",
      item_name: "Bananas",
      reason: "unchanged",
    },
  ],
};

const sampleSuggestions: CacheSuggestRulesResponse = {
  count: 2,
  min_hits: 2,
  limit: 25,
  suggestions: [
    {
      exact: 'joe\'s "best": milk',
      category: "Groceries: Dairy",
      total_hits: 6,
      match_count: 1,
      sources: ["user"],
      examples: ['Joe\'s "Best": Milk'],
    },
    {
      contains: "sparkling water",
      category: "Beverages",
      total_hits: 9,
      match_count: 4,
      sources: ["user", "learned"],
      examples: [
        "Lime Sparkling Water",
        "Lemon Sparkling Water",
        "Berry Sparkling Water",
        "Plain Sparkling Water",
      ],
    },
  ],
};

const sampleActiveRules: RulesListResponse = {
  valid: true,
  counts: {
    total: 2,
    exact: 1,
    contains: 0,
    regex: 1,
  },
  rules: [
    {
      index: 1,
      match_type: "exact",
      pattern: "rotisserie chicken",
      category: "Groceries",
    },
    {
      index: 2,
      match_type: "regex",
      pattern: "(?i)cat\\s+litter",
      provider: "costco",
      category: "Pets",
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
      resolveParsed();
    }
  });
  return { response, bodyParsed };
}

function createDeferred<T>(): {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (err: unknown) => void;
} {
  let resolve!: (value: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function mountCacheApp(): HTMLDivElement {
  navigate("/cache", { replace: true });
  flush();
  const container = document.createElement("div");
  document.body.append(container);
  dispose = render(() => <App />, container);
  flush();
  return container;
}

function findButton(container: HTMLElement, text: string): HTMLButtonElement | undefined {
  return Array.from(container.querySelectorAll("button")).find(
    (b) => b.textContent?.trim() === text,
  );
}

function setInputValue(input: HTMLInputElement, value: string): void {
  input.value = value;
  input.dispatchEvent(new Event("input", { bubbles: true }));
  flush();
}

function openTab(container: HTMLElement, label: string): HTMLButtonElement {
  const tab = Array.from(container.querySelectorAll<HTMLButtonElement>('[role="tab"]')).find(
    (el) => el.textContent?.trim() === label,
  );
  expect(tab).toBeDefined();
  tab?.click();
  flush();
  return tab as HTMLButtonElement;
}

function setClipboardMock(impl: { writeText: (text: string) => Promise<void> } | undefined): void {
  Object.defineProperty(window.navigator, "clipboard", {
    configurable: true,
    value: impl,
  });
}

afterEach(() => {
  dispose?.();
  dispose = undefined;
  document.body.replaceChildren();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  clearStoredToken();
  window.sessionStorage.clear();
  if (originalClipboardDescriptor) {
    Object.defineProperty(Navigator.prototype, "clipboard", originalClipboardDescriptor);
  }
  Reflect.deleteProperty(window.navigator, "clipboard");
  navigate("/", { replace: true });
  flush();
});

describe("CacheView", () => {
  it("loads and renders cache entries, supports search, validates limit, and never calls learn or suggest-rules on mount", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
      }
      if (url === "/api/cache?q=2%25+milk&limit=50") {
        return jsonResponse({
          count: 1,
          query: "2% milk",
          entries: [sampleCacheList.entries[0]],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    expect(container.textContent).toContain("2% milk 1/2 gal");
    expect(container.textContent).toContain("Groceries");
    expect(container.textContent).toContain("user");
    expect(container.textContent).toContain("learned");
    expect(container.textContent).toContain("llm");
    expect(container.textContent).toContain("0.92");
    expect(container.textContent).toContain("0.42");
    expect(container.textContent).toContain("Needs review");
    expect(container.textContent).toContain("gpt-4o-mini");
    expect(container.textContent).toContain("gemini-2.5-flash");
    expect(container.querySelector('a[href="/cache"]')?.getAttribute("aria-current")).toBe("page");

    const calledUrls = fetchMock.mock.calls.map(([url]) => String(url));
    expect(calledUrls).toEqual(["/api/cache?limit=200"]);

    const searchInput = container.querySelector<HTMLInputElement>("#cache-search-input");
    const limitInput = container.querySelector<HTMLInputElement>("#cache-limit-input");
    const searchForm = searchInput?.closest("form");
    expect(searchInput && limitInput && searchForm).toBeTruthy();

    setInputValue(searchInput as HTMLInputElement, "2% milk");
    setInputValue(limitInput as HTMLInputElement, "0");
    searchForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();
    expect(container.querySelector('[role="alert"]')?.textContent).toContain(
      "Limit must be a whole number between 1 and 1000",
    );
    expect(fetchMock).toHaveBeenCalledTimes(1);

    setInputValue(limitInput as HTMLInputElement, "50");
    searchForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await vi.waitFor(() => {
      expect(container.textContent).toContain("1 entry matching 2% milk");
    });
    expect(container.querySelector('[role="alert"]')).toBeNull();
    expect(container.textContent).not.toContain("Mystery Gadget");
  });

  it("renders 503 unavailable and generic error states on cache list and recovers cleanly", async () => {
    let attempt = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === "/api/cache?limit=200") {
        attempt += 1;
        if (attempt === 1) {
          return jsonResponse(
            { code: ErrCodeServiceUnavailable, message: "storage is not configured" },
            503,
          );
        }
        if (attempt === 2) {
          return jsonResponse({ code: "internal_error", message: "database locked" }, 500);
        }
        return jsonResponse(sampleCacheList);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Cache unavailable: storage is not configured");
    });
    expect(container.querySelector('[role="alert"]')).toBeNull();

    findButton(container, "Search")?.click();
    await vi.waitFor(() => {
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("database locked");
    });

    findButton(container, "Search")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });
    expect(container.querySelector('[role="alert"]')).toBeNull();
    expect(container.textContent).not.toContain("Cache unavailable:");
  });

  it("deletes a single key (200 OK), refreshes cache and invalidates rule suggestions", async () => {
    let listCount = 0;
    let suggestCount = 0;
    let deleted = false;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        listCount += 1;
        return jsonResponse(
          deleted
            ? { count: 2, query: "", entries: sampleCacheList.entries.slice(1) }
            : sampleCacheList,
        );
      }
      if (method === "DELETE" && url === "/api/cache?key=2%25%20milk%201%2F2%20gal") {
        deleted = true;
        return jsonResponse({ deleted: 1, key: "2% milk 1/2 gal" });
      }
      if (method === "GET" && url === "/api/rules") {
        return jsonResponse(sampleActiveRules);
      }
      if (method === "GET" && url === "/api/cache/suggest-rules?min_hits=2&limit=25") {
        suggestCount += 1;
        return jsonResponse(
          suggestCount === 1
            ? sampleSuggestions
            : {
                count: 1,
                min_hits: 2,
                limit: 25,
                suggestions: [sampleSuggestions.suggestions[1]],
              },
        );
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    // Load Rule Suggestions first so we can verify cache delete marks it dirty.
    openTab(container, "Rule Suggestions");
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Groceries: Dairy");
    });
    expect(suggestCount).toBe(1);

    openTab(container, "Cache Explorer");
    container
      .querySelector<HTMLButtonElement>('button[aria-label="Delete 2% milk 1/2 gal"]')
      ?.click();

    await vi.waitFor(() => {
      expect(container.textContent).toContain('Deleted cache entry "2% milk 1/2 gal".');
      expect(container.textContent).not.toContain("2% Milk 1/2 Gal");
    });
    expect(listCount).toBe(2);

    openTab(container, "Rule Suggestions");
    await vi.waitFor(() => {
      expect(suggestCount).toBe(2);
      expect(container.textContent).not.toContain("Groceries: Dairy");
    });
  });

  it("refreshes cache on single-key delete 404", async () => {
    let listCount = 0;
    let deleteCount = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        listCount += 1;
        return jsonResponse(
          listCount === 1 ? sampleCacheList : { count: 0, query: "", entries: [] },
        );
      }
      if (method === "DELETE" && url === "/api/cache?key=2%25%20milk%201%2F2%20gal") {
        deleteCount += 1;
        return jsonResponse({ code: ErrCodeNotFound, message: "cache entry not found" }, 404);
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    container
      .querySelector<HTMLButtonElement>('button[aria-label="Delete 2% milk 1/2 gal"]')
      ?.click();

    await vi.waitFor(() => {
      expect(container.textContent).toContain("was already removed; refreshing list.");
      expect(container.textContent).toContain("No cached entries found.");
    });
    expect(deleteCount).toBe(1);
    expect(listCount).toBe(2);
  });

  it("confirms pattern delete inline, disables input while deleting, cancels cleanly, and clears confirmation on edit", async () => {
    const deleteDeferred = createDeferred<Response>();
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
      }
      if (method === "DELETE" && url === "/api/cache?pattern=2%25%20milk") {
        return deleteDeferred.promise;
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Dog Food 30lb");
    });

    const patternInput = container.querySelector<HTMLInputElement>("#cache-pattern-input");
    const patternForm = patternInput?.closest("form");
    expect(patternInput && patternForm).toBeTruthy();

    setInputValue(patternInput as HTMLInputElement, "milk");
    patternForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();
    expect(container.textContent).toContain("Delete all cache entries containing milk?");

    // Editing the pattern before confirming invalidates the pending confirmation.
    setInputValue(patternInput as HTMLInputElement, "2% milk");
    expect(container.textContent).not.toContain("Confirm delete pattern");

    patternForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();
    findButton(container, "Cancel")?.click();
    flush();
    expect(container.textContent).not.toContain("Confirm delete pattern");
    expect(fetchMock.mock.calls.filter(([, init]) => init?.method === "DELETE")).toHaveLength(0);

    patternForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();
    findButton(container, "Confirm delete pattern")?.click();
    flush();

    await vi.waitFor(() => {
      expect(patternInput?.disabled).toBe(true);
      expect(container.textContent).toContain("Deleting…");
    });

    deleteDeferred.resolve(jsonResponse({ deleted: 2, pattern: "2% milk" }));
    await vi.waitFor(() => {
      expect(container.textContent).toContain('Deleted 2 cache entries matching "2% milk".');
    });
    expect(patternInput?.disabled).toBe(false);
    expect(patternInput?.value).toBe("");
    expect(
      fetchMock.mock.calls.some(([u, init]) => {
        return init?.method === "DELETE" && String(u) === "/api/cache?pattern=2%25%20milk";
      }),
    ).toBe(true);
  });

  it("clears all cache entries with inline confirm and Content-Type: application/json", async () => {
    let clearHeaders: Record<string, string> = {};
    let clearBody: string | undefined;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        return jsonResponse({ count: 0, query: "", entries: [] });
      }
      if (method === "POST" && url === "/api/cache/clear") {
        clearHeaders = (init?.headers ?? {}) as Record<string, string>;
        clearBody = typeof init?.body === "string" ? init.body : undefined;
        return jsonResponse({ cleared: 3 });
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("No cached entries found.");
    });

    findButton(container, "Clear all")?.click();
    flush();
    expect(container.textContent).toContain("Clear every cached item-to-category mapping?");
    findButton(container, "Confirm clear all")?.click();

    await vi.waitFor(() => {
      expect(container.textContent).toContain("Cleared 3 cache entries.");
    });
    expect(clearHeaders["Content-Type"]).toBe("application/json");
    expect(clearBody).toBe("{}");
  });

  it("clears stale cache rows on 503 across delete, pattern delete, and clear mutations and surfaces 500 errors", async () => {
    let mode: "500" | "503" = "500";
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
      }
      if (method === "DELETE" || method === "POST") {
        return mode === "503"
          ? jsonResponse({ code: ErrCodeServiceUnavailable, message: "storage unavailable" }, 503)
          : jsonResponse({ code: "internal_error", message: "write failed" }, 500);
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    // 500 on single-key delete keeps rows and shows alert.
    container
      .querySelector<HTMLButtonElement>('button[aria-label="Delete 2% milk 1/2 gal"]')
      ?.click();
    await vi.waitFor(() => {
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("write failed");
    });
    expect(container.textContent).toContain("2% Milk 1/2 Gal");

    // 503 on single-key delete clears stale rows under unavailable banner.
    mode = "503";
    container
      .querySelector<HTMLButtonElement>('button[aria-label="Delete 2% milk 1/2 gal"]')
      ?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Cache unavailable: storage unavailable");
    });
    expect(container.textContent).not.toContain("2% Milk 1/2 Gal");

    // Reload rows, then verify 503 on pattern delete clears stale rows.
    findButton(container, "Search")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });
    const patternInput = container.querySelector<HTMLInputElement>("#cache-pattern-input");
    setInputValue(patternInput as HTMLInputElement, "milk");
    patternInput
      ?.closest("form")
      ?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();
    findButton(container, "Confirm delete pattern")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Cache unavailable: storage unavailable");
    });
    expect(container.textContent).not.toContain("2% Milk 1/2 Gal");

    // Reload rows, then verify 503 on clear all clears stale rows.
    findButton(container, "Search")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });
    findButton(container, "Clear all")?.click();
    flush();
    findButton(container, "Confirm clear all")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Cache unavailable: storage unavailable");
    });
    expect(container.textContent).not.toContain("2% Milk 1/2 Gal");
  });

  it("guards against stale cache list responses and aborts superseded requests", async () => {
    const first = createDeferred<Response>();
    const second = createDeferred<Response>();
    const signals: Array<AbortSignal | undefined> = [];

    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      signals.push(init?.signal ?? undefined);
      if (url === "/api/cache?limit=200") {
        return first.promise;
      }
      if (url === "/api/cache?q=fresh&limit=200") {
        return second.promise;
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(1);
    });

    const searchInput = container.querySelector<HTMLInputElement>("#cache-search-input");
    const searchForm = searchInput?.closest("form");
    setInputValue(searchInput as HTMLInputElement, "fresh");
    searchForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));

    await vi.waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(2);
    });
    expect(signals[0]?.aborted).toBe(true);

    second.resolve(
      jsonResponse({
        count: 1,
        query: "fresh",
        entries: [
          {
            ...sampleCacheList.entries[0],
            item_name: "Fresh Berries",
            cache_key: "fresh berries",
          },
        ],
      }),
    );
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Fresh Berries");
    });

    // Resolve the stale response and wait until its JSON body finishes parsing and settles.
    const stale = trackedJsonResponse(sampleCacheList);
    first.resolve(stale.response);
    await stale.bodyParsed;
    await new Promise<void>((resolve) => setImmediate(resolve));
    flush();

    expect(container.textContent).toContain("Fresh Berries");
    expect(container.textContent).not.toContain("Mystery Gadget");
  });

  it("enforces two-step Learn flow, locks inputs during apply, invalidates preview on change, and refreshes cache and rules", async () => {
    const learnCalls: Array<{ body: string; signal?: AbortSignal }> = [];
    const applyDeferred = createDeferred<Response>();
    let cacheListCalls = 0;
    let suggestCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        cacheListCalls += 1;
        return jsonResponse(sampleCacheList);
      }
      if (method === "GET" && url === "/api/rules") {
        return jsonResponse(sampleActiveRules);
      }
      if (method === "GET" && url === "/api/cache/suggest-rules?min_hits=2&limit=25") {
        suggestCalls += 1;
        return jsonResponse(sampleSuggestions);
      }
      if (method === "POST" && url === "/api/learn") {
        const body = typeof init?.body === "string" ? init.body : "";
        learnCalls.push({ body, signal: init?.signal ?? undefined });
        const parsed = JSON.parse(body) as {
          days?: number;
          provider?: string;
          include_multi_item?: boolean;
          dry_run?: boolean;
        };
        const base: LearnResponse = {
          ...samplePreviewLearn,
          days: parsed.days ?? samplePreviewLearn.days,
          provider: parsed.provider ?? "",
          include_multi_item: parsed.include_multi_item ?? false,
        };
        if (parsed.dry_run) {
          return jsonResponse(base);
        }
        return applyDeferred.promise;
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    openTab(container, "Rule Suggestions");
    await vi.waitFor(() => {
      expect(suggestCalls).toBe(1);
    });

    openTab(container, "Learn from Monarch");
    expect(learnCalls).toHaveLength(0);

    const applyBtn = findButton(container, "Step 2: Apply to Cache");
    expect(applyBtn?.disabled).toBe(true);

    const daysInput = container.querySelector<HTMLInputElement>("#learn-days-input");
    const providerSelect = container.querySelector<HTMLSelectElement>("#learn-provider-select");
    const multiCheckbox = container.querySelector<HTMLInputElement>("#learn-multi-item-checkbox");
    const learnForm = daysInput?.closest("form");
    expect(daysInput && providerSelect && multiCheckbox && learnForm).toBeTruthy();

    // Invalid days rejected client-side without calling POST /api/learn.
    setInputValue(daysInput as HTMLInputElement, "366");
    learnForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();
    expect(container.querySelector('[role="alert"]')?.textContent).toContain(
      "Days must be a whole number between 1 and 365",
    );
    expect(learnCalls).toHaveLength(0);

    setInputValue(daysInput as HTMLInputElement, "30");
    (providerSelect as HTMLSelectElement).value = "walmart";
    providerSelect?.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    learnForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Sparkling Water");
      expect(container.textContent).toContain("Shopping");
      expect(container.textContent).toContain("Groceries");
      expect(container.textContent).toContain("multi_item: 1");
      expect(container.textContent).toContain("unchanged: 1");
    });
    expect(container.querySelector('[role="alert"]')).toBeNull();
    expect(JSON.parse(learnCalls[0]?.body ?? "{}")).toEqual({
      days: 30,
      provider: "walmart",
      include_multi_item: false,
      dry_run: true,
    });
    expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(false);

    // Changing days invalidates preview and disables Step 2.
    setInputValue(daysInput as HTMLInputElement, "14");
    expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(true);
    expect(container.textContent).not.toContain("Sparkling Water");

    // Re-preview and test provider change invalidation.
    learnForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await vi.waitFor(() => {
      expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(false);
    });
    (providerSelect as HTMLSelectElement).value = "costco";
    providerSelect?.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(true);

    // Re-preview and test include_multi_item invalidation.
    learnForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await vi.waitFor(() => {
      expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(false);
    });
    (multiCheckbox as HTMLInputElement).checked = true;
    multiCheckbox?.dispatchEvent(new Event("change", { bubbles: true }));
    flush();
    expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(true);

    // Preview again and start live Apply.
    learnForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await vi.waitFor(() => {
      expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(false);
    });
    findButton(container, "Step 2: Apply to Cache")?.click();
    flush();

    // Controls must lock and invalidateLearnState must not abort an in-flight apply.
    const applyCall = learnCalls.at(-1);
    expect(JSON.parse(applyCall?.body ?? "{}")).toEqual({
      days: 14,
      provider: "costco",
      include_multi_item: true,
      dry_run: false,
    });
    expect(daysInput?.disabled).toBe(true);
    expect(providerSelect?.disabled).toBe(true);
    expect(multiCheckbox?.disabled).toBe(true);
    expect(container.textContent).toContain("Applying…");

    // Even a synthetic input event must not abort the live apply request.
    setInputValue(daysInput as HTMLInputElement, "7");
    expect(applyCall?.signal?.aborted).toBe(false);
    expect(container.textContent).toContain("Applying…");

    applyDeferred.resolve(
      jsonResponse({
        ...samplePreviewLearn,
        dry_run: false,
        days: 14,
        provider: "costco",
        include_multi_item: true,
        summary: {
          ...samplePreviewLearn.summary,
          applied: 1,
          preserved: 0,
        },
      }),
    );

    await vi.waitFor(() => {
      expect(container.textContent).toContain("Applied 1 proposal(s) to the cache (0 preserved).");
    });
    expect(daysInput?.disabled).toBe(false);
    expect(providerSelect?.disabled).toBe(false);
    expect(multiCheckbox?.disabled).toBe(false);
    expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(true);

    // Returning to Cache Explorer and Rule Suggestions refreshes both after apply.
    openTab(container, "Cache Explorer");
    await vi.waitFor(() => {
      expect(cacheListCalls).toBe(2);
    });
    openTab(container, "Rule Suggestions");
    await vi.waitFor(() => {
      expect(suggestCalls).toBe(2);
    });
  });

  it("keeps Step 2 disabled when a Learn preview returns zero proposals", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
      }
      if (url === "/api/learn" && init?.method === "POST") {
        return jsonResponse({
          dry_run: true,
          days: 30,
          provider: "",
          include_multi_item: false,
          summary: {
            records_scanned: 5,
            proposals: 0,
            skipped: 0,
            applied: 0,
            preserved: 0,
            skip_counts: {},
          },
          proposals: [],
          skips: [],
        } satisfies LearnResponse);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    openTab(container, "Learn from Monarch");
    findButton(container, "Step 1: Preview")?.click();

    await vi.waitFor(() => {
      expect(container.textContent).toContain("No category updates proposed.");
    });
    expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(true);
  });

  it("handles 502 monarch_auth_failed and 503 on Learn preview and apply without clearing the local API token", async () => {
    setStoredToken("local-secret-token");
    let learnAttempt = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
      }
      if (url === "/api/learn" && init?.method === "POST") {
        learnAttempt += 1;
        if (learnAttempt === 1) {
          return jsonResponse(
            { code: ErrCodeMonarchAuthFailed, message: "Monarch session expired" },
            502,
          );
        }
        if (learnAttempt === 2) {
          return jsonResponse(
            { code: ErrCodeServiceUnavailable, message: "Monarch client not configured" },
            503,
          );
        }
        if (learnAttempt === 3) {
          return jsonResponse(samplePreviewLearn);
        }
        if (learnAttempt === 4) {
          return jsonResponse(
            { code: ErrCodeMonarchAuthFailed, message: "Monarch expired during apply" },
            502,
          );
        }
        return jsonResponse({
          ...samplePreviewLearn,
          dry_run: false,
          summary: { ...samplePreviewLearn.summary, applied: 1, preserved: 0 },
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    openTab(container, "Learn from Monarch");
    findButton(container, "Step 1: Preview")?.click();
    await vi.waitFor(() => {
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "Monarch authentication failed: Monarch session expired",
      );
    });
    expect(getStoredToken()).toBe("local-secret-token");
    expect(container.textContent).not.toContain("API token required");

    // 503 clears the prior alert and renders unavailable notice.
    findButton(container, "Step 1: Preview")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Learn unavailable: Monarch client not configured");
    });
    expect(container.querySelector('[role="alert"]')).toBeNull();
    expect(getStoredToken()).toBe("local-secret-token");

    // Successful preview enables apply.
    findButton(container, "Step 1: Preview")?.click();
    await vi.waitFor(() => {
      expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(false);
    });

    // 502 during apply preserves token AND preview so retry works.
    findButton(container, "Step 2: Apply to Cache")?.click();
    await vi.waitFor(() => {
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "Monarch expired during apply",
      );
    });
    expect(getStoredToken()).toBe("local-secret-token");
    expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(false);

    // Retry clears alert and applies cleanly.
    findButton(container, "Step 2: Apply to Cache")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Applied 1 proposal(s) to the cache (0 preserved).");
    });
    expect(container.querySelector('[role="alert"]')).toBeNull();
  });

  it("propagates 401 unauthorized from cache load and mutation to the TokenPrompt", async () => {
    setStoredToken("stale-token");
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === "/api/cache?limit=200") {
        return jsonResponse({ code: ErrCodeUnauthorized, message: "unauthorized" }, 401);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("API token required");
    });
    expect(getStoredToken()).toBeNull();
    expect(container.querySelector('[role="alert"]')?.textContent).toContain("Invalid API token");
  });

  it("propagates 401 unauthorized from cache deletion to the TokenPrompt", async () => {
    setStoredToken("valid-then-expired");
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
      }
      if (init?.method === "DELETE") {
        return jsonResponse({ code: ErrCodeUnauthorized, message: "unauthorized" }, 401);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });
    container
      .querySelector<HTMLButtonElement>('button[aria-label="Delete 2% milk 1/2 gal"]')
      ?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("API token required");
    });
    expect(getStoredToken()).toBeNull();
  });

  it("lazy-loads rule suggestions, handles 503/500 recovery, guards stale responses, and handles clipboard fallback", async () => {
    const first = createDeferred<Response>();
    const second = createDeferred<Response>();
    const suggestSignals: Array<AbortSignal | undefined> = [];
    let suggestCall = 0;

    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
      }
      if (url === "/api/rules") {
        return jsonResponse(sampleActiveRules);
      }
      if (url === "/api/cache/suggest-rules?min_hits=2&limit=25") {
        suggestCall += 1;
        suggestSignals.push(init?.signal ?? undefined);
        return first.promise;
      }
      if (url === "/api/cache/suggest-rules?min_hits=3&limit=10") {
        suggestCall += 1;
        suggestSignals.push(init?.signal ?? undefined);
        if (suggestCall === 2) {
          return second.promise;
        }
        if (suggestCall === 3) {
          return jsonResponse(
            { code: ErrCodeServiceUnavailable, message: "storage unavailable" },
            503,
          );
        }
        if (suggestCall === 4) {
          return jsonResponse({ code: "internal_error", message: "suggest boom" }, 500);
        }
        return jsonResponse(sampleSuggestions);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const writeText = vi.fn(async () => undefined);
    setClipboardMock({ writeText });

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });
    expect(suggestCall).toBe(0);

    openTab(container, "Rule Suggestions");
    await vi.waitFor(() => {
      expect(suggestCall).toBe(1);
    });

    const minHitsInput = container.querySelector<HTMLInputElement>("#rules-min-hits-input");
    const limitInput = container.querySelector<HTMLInputElement>("#rules-limit-input");
    const rulesForm = minHitsInput?.closest("form");
    setInputValue(minHitsInput as HTMLInputElement, "3");
    setInputValue(limitInput as HTMLInputElement, "10");
    rulesForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));

    await vi.waitFor(() => {
      expect(suggestCall).toBe(2);
    });
    expect(suggestSignals[0]?.aborted).toBe(true);

    second.resolve(jsonResponse(sampleSuggestions));
    await vi.waitFor(() => {
      expect(container.textContent).toContain("sparkling water");
      expect(container.textContent).toContain("(+1 more)");
    });

    // Resolve the stale suggestion response and wait for its JSON body to parse and settle.
    const stale = trackedJsonResponse({
      count: 1,
      min_hits: 2,
      limit: 25,
      suggestions: [
        {
          exact: "stale item",
          category: "Stale",
          total_hits: 2,
          match_count: 1,
          sources: ["user"],
          examples: ["Stale Item"],
        },
      ],
    });
    first.resolve(stale.response);
    await stale.bodyParsed;
    await new Promise<void>((resolve) => setImmediate(resolve));
    flush();

    expect(container.textContent).not.toContain("stale item");
    expect(container.textContent).toContain("sparkling water");

    const yamlText = container.querySelector("pre code")?.textContent ?? "";
    expect(yamlText).toContain('- exact: "joe\'s \\"best\\": milk"');
    expect(yamlText).toContain('category: "Groceries: Dairy"');
    expect(yamlText).toContain('- contains: "sparkling water"');

    // Successful clipboard write
    const copyYamlBtn = () =>
      container.querySelector<HTMLButtonElement>('button[aria-label="Copy YAML"]');
    copyYamlBtn()?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Copied YAML snippet to clipboard.");
      expect(copyYamlBtn()?.textContent).toContain("Copied!");
    });
    expect(writeText).toHaveBeenCalledWith(yamlText);

    // Rejected clipboard write degrades gracefully without throwing.
    setClipboardMock({
      writeText: vi.fn(async () => {
        throw new Error("clipboard denied");
      }),
    });
    copyYamlBtn()?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Could not copy automatically.");
      expect(copyYamlBtn()?.textContent).toBe("Copy YAML");
    });

    // Reset to success status so the undefined-clipboard assertion proves that branch executes.
    setClipboardMock({ writeText });
    copyYamlBtn()?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Copied YAML snippet to clipboard.");
    });

    // Missing clipboard API degrades gracefully too.
    setClipboardMock(undefined);
    copyYamlBtn()?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Could not copy automatically.");
      expect(container.textContent).not.toContain("Copied YAML snippet to clipboard.");
    });

    // 503 unavailable and 500 error recovery on rule suggestions.
    rulesForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Rule suggestions unavailable: storage unavailable");
    });

    rulesForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await vi.waitFor(() => {
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("suggest boom");
    });
    expect(container.textContent).not.toContain("Rule suggestions unavailable:");

    rulesForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await vi.waitFor(() => {
      expect(container.textContent).toContain("sparkling water");
    });
    expect(container.querySelector('[role="alert"]')).toBeNull();
    expect(container.textContent).not.toContain("Rule suggestions unavailable:");
  });

  it("warns about possible partial commits on Learn apply 500, marks cache and rules dirty, and clears warning on re-preview or success", async () => {
    let cacheListCalls = 0;
    let suggestCalls = 0;
    let learnAttempt = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        cacheListCalls += 1;
        return jsonResponse(sampleCacheList);
      }
      if (method === "GET" && url === "/api/rules") {
        return jsonResponse(sampleActiveRules);
      }
      if (method === "GET" && url === "/api/cache/suggest-rules?min_hits=2&limit=25") {
        suggestCalls += 1;
        return jsonResponse(sampleSuggestions);
      }
      if (method === "POST" && url === "/api/learn") {
        learnAttempt += 1;
        const parsed = JSON.parse(String(init?.body ?? "{}")) as { dry_run?: boolean };
        if (parsed.dry_run) {
          return jsonResponse(samplePreviewLearn);
        }
        if (learnAttempt === 2) {
          return jsonResponse({ code: "internal_error", message: "apply failed midway" }, 500);
        }
        return jsonResponse({
          ...samplePreviewLearn,
          dry_run: false,
          summary: { ...samplePreviewLearn.summary, applied: 1, preserved: 0 },
        });
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    openTab(container, "Rule Suggestions");
    await vi.waitFor(() => {
      expect(suggestCalls).toBe(1);
    });

    openTab(container, "Learn from Monarch");
    findButton(container, "Step 1: Preview")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("No cache changes written yet.");
    });

    findButton(container, "Step 2: Apply to Cache")?.click();
    await vi.waitFor(() => {
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "apply failed midway",
      );
    });
    expect(container.textContent).not.toContain("No cache changes written yet.");
    expect(container.textContent).toContain("partial cache updates may already have been written");
    expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(false);

    // Switching back to Cache Explorer and Rule Suggestions refreshes both after apply 500.
    openTab(container, "Cache Explorer");
    await vi.waitFor(() => {
      expect(cacheListCalls).toBe(2);
    });
    openTab(container, "Rule Suggestions");
    await vi.waitFor(() => {
      expect(suggestCalls).toBe(2);
    });

    // Re-running Step 1: Preview clears the partial-commit warning.
    openTab(container, "Learn from Monarch");
    findButton(container, "Step 1: Preview")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("No cache changes written yet.");
    });
    expect(container.querySelector('[role="alert"]')).toBeNull();
    expect(container.textContent).not.toContain(
      "partial cache updates may already have been written",
    );

    // Retrying Step 2: Apply succeeds and clears all warnings.
    findButton(container, "Step 2: Apply to Cache")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Applied 1 proposal(s) to the cache (0 preserved).");
    });
    expect(container.textContent).not.toContain(
      "partial cache updates may already have been written",
    );
  });

  it("refreshes the active tab when switching to Rule Suggestions or Cache Explorer during an in-flight Learn apply", async () => {
    const firstSuggest = createDeferred<Response>();
    const secondSuggest = createDeferred<Response>();
    const applyFirst = createDeferred<Response>();
    const applySecond = createDeferred<Response>();
    const suggestSignals: Array<AbortSignal | undefined> = [];
    let cacheListCalls = 0;
    let suggestCalls = 0;
    let applyCalls = 0;

    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        cacheListCalls += 1;
        return Promise.resolve(
          jsonResponse(
            cacheListCalls === 1
              ? sampleCacheList
              : {
                  count: 1,
                  query: "",
                  entries: [
                    {
                      ...sampleCacheList.entries[0],
                      item_name: "Post-Apply Milk",
                      cache_key: "post-apply milk",
                    },
                  ],
                },
          ),
        );
      }
      if (method === "GET" && url === "/api/rules") {
        return Promise.resolve(jsonResponse(sampleActiveRules));
      }
      if (method === "GET" && url === "/api/cache/suggest-rules?min_hits=2&limit=25") {
        suggestCalls += 1;
        suggestSignals.push(init?.signal ?? undefined);
        return suggestCalls === 1 ? firstSuggest.promise : secondSuggest.promise;
      }
      if (method === "POST" && url === "/api/learn") {
        const parsed = JSON.parse(String(init?.body ?? "{}")) as { dry_run?: boolean };
        if (parsed.dry_run) {
          return Promise.resolve(jsonResponse(samplePreviewLearn));
        }
        applyCalls += 1;
        return applyCalls === 1 ? applyFirst.promise : applySecond.promise;
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    // Apply 1: switch to Rule Suggestions while apply is in flight.
    openTab(container, "Learn from Monarch");
    findButton(container, "Step 1: Preview")?.click();
    await vi.waitFor(() => {
      expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(false);
    });
    findButton(container, "Step 2: Apply to Cache")?.click();
    flush();

    openTab(container, "Rule Suggestions");
    await vi.waitFor(() => {
      expect(suggestCalls).toBe(1);
      expect(container.textContent).toContain("Loading rule suggestions…");
    });

    applyFirst.resolve(
      jsonResponse({
        ...samplePreviewLearn,
        dry_run: false,
        summary: { ...samplePreviewLearn.summary, applied: 1, preserved: 0 },
      }),
    );

    await vi.waitFor(() => {
      expect(suggestSignals[0]?.aborted).toBe(true);
      expect(suggestCalls).toBe(2);
      expect(container.textContent).toContain("Loading rule suggestions…");
    });

    secondSuggest.resolve(jsonResponse(sampleSuggestions));
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Groceries: Dairy");
    });

    // Late resolution of the aborted suggestion fetch must not overwrite refreshed data.
    const staleSuggest = trackedJsonResponse({
      count: 1,
      min_hits: 2,
      limit: 25,
      suggestions: [
        {
          exact: "aborted rule",
          category: "Aborted",
          total_hits: 2,
          match_count: 1,
          sources: ["user"],
          examples: ["Aborted Rule"],
        },
      ],
    });
    firstSuggest.resolve(staleSuggest.response);
    await staleSuggest.bodyParsed;
    await new Promise<void>((resolve) => setImmediate(resolve));
    flush();
    expect(container.textContent).toContain("Groceries: Dairy");
    expect(container.textContent).not.toContain("aborted rule");

    // Apply 2: switch to Cache Explorer while apply is in flight, then fail apply with 500.
    openTab(container, "Learn from Monarch");
    findButton(container, "Step 1: Preview")?.click();
    await vi.waitFor(() => {
      expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(false);
    });
    findButton(container, "Step 2: Apply to Cache")?.click();
    flush();

    openTab(container, "Cache Explorer");
    expect(cacheListCalls).toBe(2);

    applySecond.resolve(jsonResponse({ code: "internal_error", message: "partial boom" }, 500));
    await vi.waitFor(() => {
      expect(cacheListCalls).toBe(3);
      expect(container.textContent).toContain("Post-Apply Milk");
    });

    openTab(container, "Learn from Monarch");
    expect(container.querySelector('[role="alert"]')?.textContent).toContain("partial boom");
    expect(container.textContent).toContain("partial cache updates may already have been written");
  });

  it("aborts pending listCache GET on mutation 503 so a late 200 cannot repopulate rows under the unavailable banner", async () => {
    const mutations: Array<"single" | "pattern" | "clear"> = ["single", "pattern", "clear"];
    for (const kind of mutations) {
      let listCalls = 0;
      const pendingGet = createDeferred<Response>();
      const getSignals: Array<AbortSignal | undefined> = [];

      const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? "GET";
        if (method === "GET" && url === "/api/cache?limit=200") {
          listCalls += 1;
          getSignals.push(init?.signal ?? undefined);
          if (listCalls === 1) {
            return Promise.resolve(jsonResponse(sampleCacheList));
          }
          if (listCalls === 2) {
            return pendingGet.promise;
          }
          return Promise.resolve(jsonResponse(sampleCacheList));
        }
        if (method === "DELETE" || method === "POST") {
          return Promise.resolve(
            jsonResponse(
              { code: ErrCodeServiceUnavailable, message: `${kind} storage unavailable` },
              503,
            ),
          );
        }
        throw new Error(`unexpected fetch: ${method} ${url}`);
      });
      vi.stubGlobal("fetch", fetchMock);

      const container = mountCacheApp();
      await vi.waitFor(() => {
        expect(container.textContent).toContain("2% Milk 1/2 Gal");
      });

      // Start a slow listCache GET.
      findButton(container, "Search")?.click();
      await vi.waitFor(() => {
        expect(listCalls).toBe(2);
      });
      expect(findButton(container, "Loading…")?.disabled).toBe(true);

      if (kind === "single") {
        container
          .querySelector<HTMLButtonElement>('button[aria-label="Delete 2% milk 1/2 gal"]')
          ?.click();
      } else if (kind === "pattern") {
        const patternInput = container.querySelector<HTMLInputElement>("#cache-pattern-input");
        setInputValue(patternInput as HTMLInputElement, "milk");
        patternInput
          ?.closest("form")
          ?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
        flush();
        findButton(container, "Confirm delete pattern")?.click();
      } else {
        findButton(container, "Clear all")?.click();
        flush();
        findButton(container, "Confirm clear all")?.click();
      }

      await vi.waitFor(() => {
        expect(container.textContent).toContain(`Cache unavailable: ${kind} storage unavailable`);
      });
      expect(getSignals[1]?.aborted).toBe(true);
      expect(findButton(container, "Search")?.disabled).toBe(false);
      expect(container.textContent).not.toContain("2% Milk 1/2 Gal");

      // Late 200 resolution for the aborted GET must not repopulate rows.
      const stale = trackedJsonResponse(sampleCacheList);
      pendingGet.resolve(stale.response);
      await stale.bodyParsed;
      await new Promise<void>((resolve) => setImmediate(resolve));
      flush();

      expect(container.textContent).toContain(`Cache unavailable: ${kind} storage unavailable`);
      expect(container.textContent).not.toContain("2% Milk 1/2 Gal");

      // Clean up between iterations of the loop.
      dispose?.();
      dispose = undefined;
      document.body.replaceChildren();
    }
  });

  it("validates Rule Suggestions drafts and clears stale rules/YAML after cache mutations when drafts are invalid or refresh fails", async () => {
    let suggestCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
      }
      if (method === "DELETE" && url === "/api/cache?key=2%25%20milk%201%2F2%20gal") {
        return jsonResponse({ deleted: 1, key: "2% milk 1/2 gal" });
      }
      if (method === "GET" && url === "/api/rules") {
        return jsonResponse(sampleActiveRules);
      }
      if (method === "GET" && url === "/api/cache/suggest-rules?min_hits=2&limit=25") {
        suggestCalls += 1;
        if (suggestCalls === 3) {
          return jsonResponse({ code: "internal_error", message: "refresh failed" }, 500);
        }
        return jsonResponse(sampleSuggestions);
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    openTab(container, "Rule Suggestions");
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Groceries: Dairy");
      expect(container.textContent).toContain("config.yaml snippet");
    });
    expect(suggestCalls).toBe(1);

    const minHitsInput = container.querySelector<HTMLInputElement>("#rules-min-hits-input");
    const limitInput = container.querySelector<HTMLInputElement>("#rules-limit-input");
    const rulesForm = minHitsInput?.closest("form");
    expect(minHitsInput && limitInput && rulesForm).toBeTruthy();

    // Client-side validation rejects invalid min_hits and limit on submit.
    setInputValue(minHitsInput as HTMLInputElement, "0");
    rulesForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();
    expect(container.querySelector('[role="alert"]')?.textContent).toContain(
      "Minimum hits must be a whole number of at least 1.",
    );
    expect(suggestCalls).toBe(1);

    setInputValue(minHitsInput as HTMLInputElement, "2");
    setInputValue(limitInput as HTMLInputElement, "201");
    rulesForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    flush();
    expect(container.querySelector('[role="alert"]')?.textContent).toContain(
      "Limit must be a whole number between 1 and 200.",
    );
    expect(suggestCalls).toBe(1);

    // Submit valid drafts to clear the alert, then leave min_hits invalid without submitting.
    setInputValue(limitInput as HTMLInputElement, "25");
    rulesForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await vi.waitFor(() => {
      expect(suggestCalls).toBe(2);
      expect(container.querySelector('[role="alert"]')).toBeNull();
    });

    setInputValue(minHitsInput as HTMLInputElement, "0");
    openTab(container, "Cache Explorer");
    container
      .querySelector<HTMLButtonElement>('button[aria-label="Delete 2% milk 1/2 gal"]')
      ?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain('Deleted cache entry "2% milk 1/2 gal".');
    });

    openTab(container, "Rule Suggestions");
    expect(suggestCalls).toBe(2);
    expect(container.textContent).not.toContain("Groceries: Dairy");
    expect(container.textContent).not.toContain("config.yaml snippet");
    expect(container.querySelector('[role="alert"]')?.textContent).toContain(
      "Minimum hits must be a whole number of at least 1.",
    );

    // Fix draft to valid value; post-mutation refresh returns 500 and must NOT show stale rules/YAML.
    setInputValue(
      container.querySelector<HTMLInputElement>("#rules-min-hits-input") as HTMLInputElement,
      "2",
    );
    container
      .querySelector<HTMLInputElement>("#rules-min-hits-input")
      ?.closest("form")
      ?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await vi.waitFor(() => {
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("refresh failed");
    });
    expect(container.textContent).not.toContain("Groceries: Dairy");
    expect(container.textContent).not.toContain("config.yaml snippet");

    // Retry succeeds cleanly.
    findButton(container, "Refresh suggestions")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Groceries: Dairy");
    });
    expect(container.querySelector('[role="alert"]')).toBeNull();
  });

  it("supports keyboard tab navigation across all three tabs", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
      }
      if (url === "/api/rules") {
        return jsonResponse(sampleActiveRules);
      }
      if (url === "/api/cache/suggest-rules?min_hits=2&limit=25") {
        return jsonResponse(sampleSuggestions);
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    const explorerTab = container.querySelector<HTMLButtonElement>("#cache-tab-explorer");
    explorerTab?.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowRight", bubbles: true }));
    flush();
    expect(container.querySelector("#cache-tab-learn")?.getAttribute("aria-selected")).toBe("true");

    container
      .querySelector("#cache-tab-learn")
      ?.dispatchEvent(new KeyboardEvent("keydown", { key: "End", bubbles: true }));
    flush();
    expect(container.querySelector("#cache-tab-rules")?.getAttribute("aria-selected")).toBe("true");

    container
      .querySelector("#cache-tab-rules")
      ?.dispatchEvent(new KeyboardEvent("keydown", { key: "Home", bubbles: true }));
    flush();
    expect(container.querySelector("#cache-tab-explorer")?.getAttribute("aria-selected")).toBe(
      "true",
    );
  });

  it("filters cache explorer by source and needs_review without calling categories on mount", async () => {
    const requestedUrls: string[] = [];
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      requestedUrls.push(url);
      if (url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
      }
      if (url === "/api/cache?source=llm&limit=200") {
        return jsonResponse({
          count: 1,
          query: "",
          entries: [sampleCacheList.entries[2]],
        });
      }
      if (url === "/api/cache?source=llm&needs_review=true&limit=200") {
        return jsonResponse({
          count: 1,
          query: "",
          entries: [sampleCacheList.entries[2]],
        });
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });
    expect(requestedUrls).toEqual(["/api/cache?limit=200"]);

    const sourceSelect = container.querySelector<HTMLSelectElement>("#cache-source-select");
    expect(sourceSelect).not.toBeNull();
    (sourceSelect as HTMLSelectElement).value = "llm";
    sourceSelect?.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    await vi.waitFor(() => {
      expect(container.textContent).toContain("Mystery Gadget");
      expect(container.textContent).not.toContain("2% Milk 1/2 Gal");
    });

    const reviewCheckbox = container.querySelector<HTMLInputElement>(
      "#cache-needs-review-checkbox",
    );
    expect(reviewCheckbox).not.toBeNull();
    (reviewCheckbox as HTMLInputElement).checked = true;
    reviewCheckbox?.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    await vi.waitFor(() => {
      expect(requestedUrls).toContain("/api/cache?source=llm&needs_review=true&limit=200");
    });
    expect(requestedUrls.some((u) => u.startsWith("/api/categories"))).toBe(false);
  });

  it("lazily fetches eligible categories on Edit, saves PUT /api/cache override, refreshes list, and invalidates suggestions", async () => {
    let categoriesCalls = 0;
    let suggestCalls = 0;
    let overridden = false;
    let putPayload: unknown;

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        if (!overridden) {
          return jsonResponse(sampleCacheList);
        }
        return jsonResponse({
          ...sampleCacheList,
          entries: sampleCacheList.entries.map((entry) =>
            entry.cache_key === "mystery gadget"
              ? {
                  ...entry,
                  category_id: "cat-groc",
                  category_name: "Groceries",
                  source: "user",
                  confidence: 1,
                  needs_review: false,
                }
              : entry,
          ),
        });
      }
      if (method === "GET" && url === "/api/rules") {
        return jsonResponse(sampleActiveRules);
      }
      if (method === "GET" && url === "/api/cache/suggest-rules?min_hits=2&limit=25") {
        suggestCalls += 1;
        return jsonResponse(sampleSuggestions);
      }
      if (method === "GET" && url === "/api/categories?eligible=true") {
        categoriesCalls += 1;
        return jsonResponse({
          count: 2,
          categories: [
            { id: "cat-groc", name: "Groceries", eligible: true },
            { id: "cat-misc", name: "Shopping", eligible: true },
          ],
        });
      }
      if (method === "PUT" && url === "/api/cache") {
        overridden = true;
        putPayload = JSON.parse(String(init?.body ?? "{}"));
        return jsonResponse({
          entry: {
            ...sampleCacheList.entries[2],
            category_id: "cat-groc",
            category_name: "Groceries",
            source: "user",
            confidence: 1,
            needs_review: false,
          },
        });
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Mystery Gadget");
    });
    expect(categoriesCalls).toBe(0);

    openTab(container, "Rule Suggestions");
    await vi.waitFor(() => {
      expect(suggestCalls).toBe(1);
    });
    openTab(container, "Cache Explorer");

    container.querySelector<HTMLButtonElement>('button[aria-label="Edit mystery gadget"]')?.click();
    flush();

    await vi.waitFor(() => {
      expect(categoriesCalls).toBe(1);
      expect(
        container.querySelector<HTMLSelectElement>(
          'select[aria-label="Category for mystery gadget"]',
        ),
      ).not.toBeNull();
    });

    const catSelect = container.querySelector<HTMLSelectElement>(
      'select[aria-label="Category for mystery gadget"]',
    ) as HTMLSelectElement;
    catSelect.value = "cat-groc";
    catSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    container.querySelector<HTMLButtonElement>('button[aria-label="Save mystery gadget"]')?.click();
    flush();

    await vi.waitFor(() => {
      expect(container.textContent).toContain(
        'Saved user override for "Mystery Gadget" → Groceries.',
      );
      const tbodyText = container.querySelector("tbody")?.textContent ?? "";
      expect(tbodyText).not.toContain("Needs review");
      expect(tbodyText).toContain("Mystery Gadget");
      expect(tbodyText).toContain("Groceries");
    });
    expect(putPayload).toEqual({
      cache_key: "mystery gadget",
      item_name: "Mystery Gadget",
      category_id: "cat-groc",
      category_name: "Groceries",
    });

    // Opening Rule Suggestions again refetches because PUT /api/cache invalidated it.
    openTab(container, "Rule Suggestions");
    await vi.waitFor(() => {
      expect(suggestCalls).toBe(2);
    });
  });

  it("handles 502 category auth failure with retry, 503 storage unavailable, and 401 on PUT /api/cache", async () => {
    setStoredToken("cache-override-token");
    let catAttempt = 0;
    let putMode: "503" | "401" = "503";

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
      }
      if (method === "GET" && url === "/api/categories?eligible=true") {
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
            { id: "cat-groc", name: "Groceries", eligible: true },
            { id: "cat-misc", name: "Shopping", eligible: true },
          ],
        });
      }
      if (method === "PUT" && url === "/api/cache") {
        if (putMode === "503") {
          return jsonResponse(
            { code: ErrCodeServiceUnavailable, message: "storage unavailable" },
            503,
          );
        }
        return jsonResponse({ code: ErrCodeUnauthorized, message: "token expired" }, 401);
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Mystery Gadget");
    });

    container.querySelector<HTMLButtonElement>('button[aria-label="Edit mystery gadget"]')?.click();
    flush();

    await vi.waitFor(() => {
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "Monarch authentication failed: Monarch login expired. Local API token preserved.",
      );
    });
    expect(getStoredToken()).toBe("cache-override-token");

    findButton(container, "Retry categories")?.click();
    flush();

    await vi.waitFor(() => {
      expect(container.querySelector('[role="alert"]')).toBeNull();
      expect(
        container.querySelector<HTMLSelectElement>(
          'select[aria-label="Category for mystery gadget"]',
        ),
      ).not.toBeNull();
    });

    const catSelect = container.querySelector<HTMLSelectElement>(
      'select[aria-label="Category for mystery gadget"]',
    ) as HTMLSelectElement;
    catSelect.value = "cat-groc";
    catSelect.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    // 503 clears stale cache rows and preserves local API token.
    container.querySelector<HTMLButtonElement>('button[aria-label="Save mystery gadget"]')?.click();
    flush();

    await vi.waitFor(() => {
      expect(container.textContent).toContain("Cache unavailable: storage unavailable");
    });
    expect(container.textContent).not.toContain("Mystery Gadget");
    expect(getStoredToken()).toBe("cache-override-token");

    // Reload rows, edit again, and verify 401 clears stored token and opens TokenPrompt.
    putMode = "401";
    findButton(container, "Search")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Mystery Gadget");
    });

    container.querySelector<HTMLButtonElement>('button[aria-label="Edit mystery gadget"]')?.click();
    flush();
    const catSelect2 = container.querySelector<HTMLSelectElement>(
      'select[aria-label="Category for mystery gadget"]',
    ) as HTMLSelectElement;
    catSelect2.value = "cat-groc";
    catSelect2.dispatchEvent(new Event("change", { bubbles: true }));
    flush();

    container.querySelector<HTMLButtonElement>('button[aria-label="Save mystery gadget"]')?.click();
    flush();

    await vi.waitFor(() => {
      expect(container.querySelector("#token-prompt-heading")?.textContent).toBe(
        "API token required",
      );
    });
    expect(getStoredToken()).toBeNull();
  });

  it("cancels inline category editing and open bulk confirmation on Escape", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/api/cache?limit=200") {
          return jsonResponse(sampleCacheList);
        }
        if (url === "/api/categories?eligible=true") {
          return jsonResponse({
            categories: [
              {
                id: "cat-g",
                name: "Groceries",
                eligible: true,
                is_disabled: false,
                is_system_category: false,
              },
            ],
            eligible_count: 1,
            total_count: 1,
            excluded_categories: [],
          });
        }
        throw new Error(`unexpected fetch: ${url}`);
      }),
    );

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    // Open inline edit -> hides Delete on the actively-edited row to avoid column crush, then Escape cancels and restores Delete.
    container
      .querySelector<HTMLButtonElement>('button[aria-label="Edit 2% milk 1/2 gal"]')
      ?.click();
    flush();
    await vi.waitFor(() => {
      expect(
        container.querySelector<HTMLSelectElement>(
          'select[aria-label="Category for 2% milk 1/2 gal"]',
        ),
      ).not.toBeNull();
      expect(
        container.querySelector<HTMLButtonElement>('button[aria-label="Delete 2% milk 1/2 gal"]'),
      ).toBeNull();
    });
    window.dispatchEvent(
      new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }),
    );
    flush();
    expect(container.querySelector('select[aria-label="Category for 2% milk 1/2 gal"]')).toBeNull();
    expect(
      container.querySelector<HTMLButtonElement>('button[aria-label="Delete 2% milk 1/2 gal"]'),
    ).not.toBeNull();

    // Open Clear all inline confirmation, then press Escape to close it.
    findButton(container, "Clear all")?.click();
    flush();
    expect(container.querySelector('section[aria-label="Confirm clearing cache"]')).not.toBeNull();
    window.dispatchEvent(
      new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }),
    );
    flush();
    expect(container.querySelector('section[aria-label="Confirm clearing cache"]')).toBeNull();
  });

  it("exposes keyboard-focusable scroll regions on cache tables and suggested YAML blocks", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/api/cache?limit=200") {
          return jsonResponse(sampleCacheList);
        }
        if (url === "/api/rules") {
          return jsonResponse(sampleActiveRules);
        }
        if (url === "/api/cache/suggest-rules?min_hits=2&limit=25") {
          return jsonResponse(sampleSuggestions);
        }
        throw new Error(`unexpected fetch: ${url}`);
      }),
    );

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    const explorerRegion = container.querySelector<HTMLElement>(
      'section.table-wrap[aria-label="Cached item categories table"]',
    );
    expect(explorerRegion?.getAttribute("tabindex")).toBe("0");

    openTab(container, "Rule Suggestions");
    await vi.waitFor(() => {
      expect(container.querySelector("pre code")?.textContent).toContain("sparkling water");
    });

    const rulesRegion = container.querySelector<HTMLElement>(
      'section.table-wrap[aria-label="Suggested rules table"]',
    );
    expect(rulesRegion?.getAttribute("tabindex")).toBe("0");

    const activeRulesRegion = container.querySelector<HTMLElement>(
      'section.table-wrap[aria-label="Active categorization rules table"]',
    );
    expect(activeRulesRegion?.getAttribute("tabindex")).toBe("0");

    const yamlRegion = container.querySelector<HTMLElement>(
      'section.cache-yaml-pre[aria-label="Suggested config.yaml rules"]',
    );
    expect(yamlRegion?.getAttribute("tabindex")).toBe("0");
    expect(yamlRegion?.querySelector("pre code")?.textContent).toContain("categorizer:");
  });

  it("flips Copy YAML button to Copied! with check icon and reverts after 2.5s without leaking timers on unmount", async () => {
    vi.useFakeTimers();
    const writeText = vi.fn(async () => {});
    setClipboardMock({ writeText });

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/api/cache?limit=200") {
          return jsonResponse(sampleCacheList);
        }
        if (url === "/api/rules") {
          return jsonResponse(sampleActiveRules);
        }
        if (url === "/api/cache/suggest-rules?min_hits=2&limit=25") {
          return jsonResponse(sampleSuggestions);
        }
        throw new Error(`unexpected fetch: ${url}`);
      }),
    );

    try {
      const container = mountCacheApp();
      await vi.waitFor(() => {
        expect(container.textContent).toContain("2% Milk 1/2 Gal");
      });

      openTab(container, "Rule Suggestions");
      await vi.waitFor(() => {
        expect(container.querySelector("pre code")?.textContent).toContain("sparkling water");
      });

      const copyBtn = container.querySelector<HTMLButtonElement>('button[aria-label="Copy YAML"]');
      expect(copyBtn?.textContent).toBe("Copy YAML");

      copyBtn?.click();
      await vi.waitFor(() => {
        expect(copyBtn?.textContent).toContain("Copied!");
        expect(copyBtn?.classList.contains("cache-copy-btn-copied")).toBe(true);
        expect(copyBtn?.querySelector(".cache-copy-icon")).not.toBeNull();
      });

      // Reverts cleanly after 2500ms.
      await vi.advanceTimersByTimeAsync(2500);
      flush();
      expect(copyBtn?.textContent).toBe("Copy YAML");
      expect(copyBtn?.classList.contains("cache-copy-btn-copied")).toBe(false);

      // Clicking again and unmounting clears pending timer immediately.
      copyBtn?.click();
      await vi.waitFor(() => {
        expect(copyBtn?.textContent).toContain("Copied!");
      });
      expect(vi.getTimerCount()).toBe(1);
      dispose?.();
      dispose = undefined;
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      vi.useRealTimers();
    }
  });

  it("lazy-loads active rules on Rules tab open, accepts a rule with in-flight disable, and refreshes both tables", async () => {
    let rulesCalls = 0;
    let suggestCalls = 0;
    let accepted = false;
    let acceptBody: unknown;
    const acceptDeferred = createDeferred<Response>();

    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        return Promise.resolve(jsonResponse(sampleCacheList));
      }
      if (method === "GET" && url === "/api/rules") {
        rulesCalls += 1;
        if (!accepted) {
          return Promise.resolve(jsonResponse(sampleActiveRules));
        }
        return Promise.resolve(
          jsonResponse({
            valid: true,
            counts: { total: 3, exact: 1, contains: 1, regex: 1 },
            rules: [
              ...sampleActiveRules.rules,
              {
                index: 3,
                match_type: "contains",
                pattern: "sparkling water",
                category: "Beverages",
              },
            ],
          } satisfies RulesListResponse),
        );
      }
      if (method === "GET" && url === "/api/cache/suggest-rules?min_hits=2&limit=25") {
        suggestCalls += 1;
        if (!accepted) {
          return Promise.resolve(jsonResponse(sampleSuggestions));
        }
        return Promise.resolve(
          jsonResponse({
            count: 1,
            min_hits: 2,
            limit: 25,
            suggestions: sampleSuggestions.suggestions.slice(0, 1),
          } satisfies CacheSuggestRulesResponse),
        );
      }
      if (method === "POST" && url === "/api/rules") {
        acceptBody = JSON.parse(String(init?.body ?? "{}"));
        return acceptDeferred.promise;
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });
    // Never fetch /api/rules eagerly on initial /cache mount.
    expect(rulesCalls).toBe(0);
    expect(suggestCalls).toBe(0);

    openTab(container, "Rule Suggestions");
    await vi.waitFor(() => {
      expect(rulesCalls).toBe(1);
      expect(suggestCalls).toBe(1);
      expect(container.textContent).toContain("rotisserie chicken");
      expect(container.textContent).toContain("Total: 2");
      expect(container.textContent).toContain("Exact: 1");
      expect(container.textContent).toContain("Regex: 1");
    });

    const acceptBtn = container.querySelector<HTMLButtonElement>(
      'button[aria-label="Accept rule sparkling water"]',
    );
    expect(acceptBtn).not.toBeNull();
    acceptBtn?.click();
    flush();

    // Button disables while in flight and switches label to "Adding…".
    expect(acceptBtn?.disabled).toBe(true);
    expect(acceptBtn?.textContent?.trim()).toBe("Adding…");
    expect(acceptBody).toEqual({
      contains: "sparkling water",
      category: "Beverages",
    });

    accepted = true;
    acceptDeferred.resolve(
      jsonResponse(
        {
          rule: {
            index: 3,
            match_type: "contains",
            pattern: "sparkling water",
            category: "Beverages",
          },
          counts: { total: 3, exact: 1, contains: 1, regex: 1 },
        },
        201,
        "Created",
      ),
    );

    await vi.waitFor(() => {
      expect(rulesCalls).toBe(2);
      expect(suggestCalls).toBe(2);
      expect(container.textContent).toContain(
        'Added contains rule "sparkling water" → Beverages (#3).',
      );
      expect(container.textContent).toContain("Total: 3");
      expect(container.textContent).toContain("Contains: 1");
    });
    // Accepted suggestion dropped out of Suggested rules table while remaining in Active rules.
    const suggestedTable = container.querySelector(
      'section[aria-label="Suggested rules table"] tbody',
    );
    expect(suggestedTable?.textContent).not.toContain("sparkling water");
    const activeTable = container.querySelector(
      'section[aria-label="Active categorization rules table"] tbody',
    );
    expect(activeTable?.textContent).toContain("sparkling water");
  });

  it("handles 409 conflict refresh, 422 validation error, invalid active config diagnostics, 403 loopback notice with Copy YAML, and 401 token prompt", async () => {
    setStoredToken("rules-local-token");
    let rulesMode: "invalid_config" | "ok" | "403" | "401" = "invalid_config";
    let postMode: "409" | "422" | "403" | "401" = "409";
    let rulesCalls = 0;
    let suggestCalls = 0;

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
      }
      if (method === "GET" && url === "/api/cache/suggest-rules?min_hits=2&limit=25") {
        suggestCalls += 1;
        return jsonResponse(sampleSuggestions);
      }
      if (method === "GET" && url === "/api/rules") {
        rulesCalls += 1;
        if (rulesMode === "invalid_config") {
          return jsonResponse({
            valid: false,
            error: "rule 1: invalid regex",
            counts: { total: 1, exact: 0, contains: 0, regex: 1 },
            rules: [{ index: 1, match_type: "regex", pattern: "[bad", category: "Pets" }],
          } satisfies RulesListResponse);
        }
        if (rulesMode === "403") {
          return jsonResponse(
            {
              code: ErrCodeForbidden,
              message: "auth endpoints are only available on loopback binds",
            },
            403,
          );
        }
        if (rulesMode === "401") {
          return jsonResponse({ code: ErrCodeUnauthorized, message: "unauthorized" }, 401);
        }
        return jsonResponse(sampleActiveRules);
      }
      if (method === "POST" && url === "/api/rules") {
        if (postMode === "409") {
          return jsonResponse({ code: ErrCodeConflict, message: "rule already exists" }, 409);
        }
        if (postMode === "422") {
          return jsonResponse(
            { code: ErrCodeValidation, message: "YAML key categorizer.rules is not a list" },
            422,
          );
        }
        if (postMode === "403") {
          return jsonResponse(
            {
              code: ErrCodeForbidden,
              message: "auth endpoints are only available on loopback binds",
            },
            403,
          );
        }
        return jsonResponse({ code: ErrCodeUnauthorized, message: "unauthorized" }, 401);
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const writeText = vi.fn(async () => undefined);
    setClipboardMock({ writeText });

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    openTab(container, "Rule Suggestions");
    // 1. Invalid active config syntax surfaces diagnostic banner cleanly (200 with valid=false).
    await vi.waitFor(() => {
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "rule 1: invalid regex",
      );
    });

    // 2. 409 Conflict shows inline notice and refreshes active rules + suggestions.
    rulesMode = "ok";
    container
      .querySelector<HTMLButtonElement>('button[aria-label="Accept rule sparkling water"]')
      ?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain(
        "Rule already exists in active rules; refreshing suggestions.",
      );
      expect(rulesCalls).toBe(2);
      expect(suggestCalls).toBe(2);
    });

    // 3. 422 Validation Error renders alert without losing suggestions.
    postMode = "422";
    container
      .querySelector<HTMLButtonElement>('button[aria-label="Accept rule sparkling water"]')
      ?.click();
    await vi.waitFor(() => {
      expect(container.querySelector('[role="alert"]')?.textContent).toContain(
        "YAML key categorizer.rules is not a list",
      );
    });

    // 4. 403 Forbidden (non-loopback bind) preserves token, disables Accept buttons,
    // shows loopback-only notice, and keeps Copy YAML working.
    rulesMode = "403";
    postMode = "403";
    findButton(container, "Refresh suggestions")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("only available on loopback binds");
    });
    expect(getStoredToken()).toBe("rules-local-token");
    expect(
      container.querySelector<HTMLButtonElement>('button[aria-label="Accept rule sparkling water"]')
        ?.disabled,
    ).toBe(true);
    const copyBtn = findButton(container, "Copy YAML");
    expect(copyBtn?.disabled).toBe(false);
    copyBtn?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Copied YAML snippet to clipboard.");
    });
    expect(writeText).toHaveBeenCalledTimes(1);

    // 5. 401 Unauthorized on GET /api/rules propagates to TokenPrompt and clears token.
    rulesMode = "401";
    findButton(container, "Refresh suggestions")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("API token required");
    });
    expect(getStoredToken()).toBeNull();
  });

  it("handles 503 unavailable and 500 error on GET /api/rules, plus 401 on POST /api/rules", async () => {
    setStoredToken("rules-post-401-token");
    let rulesMode: "503" | "500" | "ok" = "503";

    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
      }
      if (method === "GET" && url === "/api/cache/suggest-rules?min_hits=2&limit=25") {
        return jsonResponse(sampleSuggestions);
      }
      if (method === "GET" && url === "/api/rules") {
        if (rulesMode === "503") {
          return jsonResponse(
            { code: ErrCodeServiceUnavailable, message: "rules service is not configured" },
            503,
          );
        }
        if (rulesMode === "500") {
          return jsonResponse({ code: "internal_error", message: "rules read boom" }, 500);
        }
        return jsonResponse({
          valid: true,
          counts: { total: 0, exact: 0, contains: 0, regex: 0 },
          rules: [],
        } satisfies RulesListResponse);
      }
      if (method === "POST" && url === "/api/rules") {
        return jsonResponse({ code: ErrCodeUnauthorized, message: "unauthorized" }, 401);
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    openTab(container, "Rule Suggestions");
    await vi.waitFor(() => {
      expect(container.textContent).toContain(
        "Active rules unavailable: rules service is not configured",
      );
    });

    rulesMode = "500";
    findButton(container, "Refresh suggestions")?.click();
    await vi.waitFor(() => {
      expect(container.querySelector('[role="alert"]')?.textContent).toContain("rules read boom");
    });
    expect(container.textContent).not.toContain("Active rules unavailable:");

    rulesMode = "ok";
    findButton(container, "Refresh suggestions")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("No categorization rules configured in config.yaml");
    });
    expect(container.querySelector('[role="alert"]')).toBeNull();

    // POST /api/rules 401 propagates to TokenPrompt and clears token.
    container
      .querySelector<HTMLButtonElement>('button[aria-label="Accept rule sparkling water"]')
      ?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("API token required");
    });
    expect(getStoredToken()).toBeNull();
  });

  it("keeps 403 loopback forbidden state and disabled Accept buttons while a refresh is pending", async () => {
    const pendingRefresh = createDeferred<Response>();
    let rulesCall = 0;

    const fetchMock = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        return Promise.resolve(jsonResponse(sampleCacheList));
      }
      if (method === "GET" && url === "/api/cache/suggest-rules?min_hits=2&limit=25") {
        return Promise.resolve(jsonResponse(sampleSuggestions));
      }
      if (method === "GET" && url === "/api/rules") {
        rulesCall += 1;
        if (rulesCall === 1) {
          return Promise.resolve(
            jsonResponse(
              {
                code: ErrCodeForbidden,
                message: "auth endpoints are only available on loopback binds",
              },
              403,
            ),
          );
        }
        return pendingRefresh.promise;
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    openTab(container, "Rule Suggestions");
    await vi.waitFor(() => {
      expect(container.textContent).toContain("only available on loopback binds");
    });

    // Trigger refresh while keeping GET /api/rules pending.
    findButton(container, "Refresh suggestions")?.click();
    flush();

    await vi.waitFor(() => {
      expect(rulesCall).toBe(2);
    });
    // Loopback notice remains visible and Accept buttons stay disabled while pending.
    expect(container.textContent).toContain("only available on loopback binds");
    expect(
      container.querySelector<HTMLButtonElement>('button[aria-label="Accept rule sparkling water"]')
        ?.disabled,
    ).toBe(true);

    // Resolving with 200 clears the forbidden notice and re-enables Accept buttons.
    pendingRefresh.resolve(jsonResponse(sampleActiveRules));
    await vi.waitFor(() => {
      expect(container.textContent).not.toContain("only available on loopback binds");
      expect(container.textContent).toContain("rotisserie chicken");
    });
    expect(
      container.querySelector<HTMLButtonElement>('button[aria-label="Accept rule sparkling water"]')
        ?.disabled,
    ).toBe(false);
  });
});

describe("yaml escaping", () => {
  it("double-quotes and escapes YAML-special, control, and unicode separator characters", () => {
    expect(yamlDoubleQuote('a\\b"c\nd\re\tf\u0000\u0007\u001b\u0085\u00a0\u2028\u2029')).toBe(
      '"a\\\\b\\"c\\nd\\re\\tf\\0\\a\\e\\N\\_\\L\\P"',
    );
    expect(yamlDoubleQuote("plain: true # comment")).toBe('"plain: true # comment"');

    const snippet = formatSuggestedRulesYaml([
      {
        contains: "milk\n  - exact: injected",
        category: "Groceries",
        total_hits: 3,
        match_count: 2,
        sources: ["user\n- regex: evil"],
        examples: ["Whole\nMilk\u2028- injected: true"],
      },
    ]);
    expect(snippet).toContain('- contains: "milk\\n  - exact: injected"');
    expect(snippet).toContain(
      "# 2 item(s), 3 hit(s) [user - regex: evil] (e.g., Whole Milk - injected: true)",
    );
    expect(snippet).not.toContain("\n- regex:");
    expect(snippet).not.toContain("\n  - exact: injected");
  });
});
