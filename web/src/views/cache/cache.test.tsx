import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "../../App";
import { clearStoredToken, getStoredToken, setStoredToken } from "../../api";
import { navigate } from "../../router";
import {
  type CacheListResponse,
  type CacheSuggestRulesResponse,
  ErrCodeMonarchAuthFailed,
  ErrCodeNotFound,
  ErrCodeServiceUnavailable,
  ErrCodeUnauthorized,
  type LearnResponse,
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

function jsonResponse(body: unknown, status = 200, statusText = "OK"): Response {
  return new Response(JSON.stringify(body), {
    status,
    statusText,
    headers: { "Content-Type": "application/json" },
  });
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
  it("loads and renders cache entries, supports search, and never calls learn or suggest-rules on mount", async () => {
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
    expect(container.textContent).not.toContain("Mystery Gadget");
  });

  it("deletes a single key with URI encoding and refreshes on 404", async () => {
    let deleteCount = 0;
    let listCount = 0;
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
        if (deleteCount === 1) {
          return jsonResponse({ code: ErrCodeNotFound, message: "cache entry not found" }, 404);
        }
        return jsonResponse({ deleted: 1, key: "2% milk 1/2 gal" });
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
    });

    const deleteBtn = container.querySelector<HTMLButtonElement>(
      'button[aria-label="Delete 2% milk 1/2 gal"]',
    );
    expect(deleteBtn).not.toBeNull();
    deleteBtn?.click();

    await vi.waitFor(() => {
      expect(container.textContent).toContain("was already removed; refreshing list.");
      expect(container.textContent).toContain("No cached entries found.");
    });
    expect(deleteCount).toBe(1);
    expect(listCount).toBe(2);
  });

  it("confirms pattern delete inline, cancels cleanly, and clears confirmation when pattern changes", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
      }
      if (method === "DELETE" && url === "/api/cache?pattern=2%25%20milk") {
        return jsonResponse({ deleted: 2, pattern: "2% milk" });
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

    // Editing the pattern must invalidate the pending confirmation.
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

    await vi.waitFor(() => {
      expect(container.textContent).toContain('Deleted 2 cache entries matching "2% milk".');
    });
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
          { ...sampleCacheList.entries[0], item_name: "Fresh Berries", cache_key: "fresh berries" },
        ],
      }),
    );
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Fresh Berries");
    });

    // Resolve the stale request after the newer one finished; DOM must stay fresh.
    first.resolve(jsonResponse(sampleCacheList));
    await flush();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Fresh Berries");
    });
    expect(container.textContent).not.toContain("Mystery Gadget");
  });

  it("enforces two-step Learn flow, never calls learn on mount/tab open, and invalidates preview when inputs change", async () => {
    const learnCalls: Array<{ body: string }> = [];
    let cacheListCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? "GET";
      if (method === "GET" && url === "/api/cache?limit=200") {
        cacheListCalls += 1;
        return jsonResponse(sampleCacheList);
      }
      if (method === "POST" && url === "/api/learn") {
        const body = typeof init?.body === "string" ? init.body : "";
        learnCalls.push({ body });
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
        return jsonResponse({
          ...base,
          dry_run: false,
          summary: {
            ...samplePreviewLearn.summary,
            applied: 1,
            preserved: 0,
          },
        });
      }
      throw new Error(`unexpected fetch: ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = mountCacheApp();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("2% Milk 1/2 Gal");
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

    // Preview again and apply to cache.
    learnForm?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await vi.waitFor(() => {
      expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(false);
    });
    findButton(container, "Step 2: Apply to Cache")?.click();

    await vi.waitFor(() => {
      expect(container.textContent).toContain("Applied 1 proposal(s) to the cache (0 preserved).");
    });
    expect(JSON.parse(learnCalls.at(-1)?.body ?? "{}")).toEqual({
      days: 14,
      provider: "costco",
      include_multi_item: true,
      dry_run: false,
    });
    expect(findButton(container, "Step 2: Apply to Cache")?.disabled).toBe(true);

    // Returning to Cache Explorer refreshes cache entries after apply.
    openTab(container, "Cache Explorer");
    await vi.waitFor(() => {
      expect(cacheListCalls).toBe(2);
    });
  });

  it("handles 502 monarch_auth_failed without clearing the local API token, and handles 503", async () => {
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
        return jsonResponse(
          { code: ErrCodeServiceUnavailable, message: "Monarch client not configured" },
          503,
        );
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

    findButton(container, "Step 1: Preview")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Learn unavailable: Monarch client not configured");
    });
    expect(getStoredToken()).toBe("local-secret-token");
  });

  it("propagates 401 unauthorized from cache actions to the TokenPrompt", async () => {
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

  it("lazy-loads rule suggestions, renders safe escaped YAML, guards stale responses, and handles clipboard fallback", async () => {
    const first = createDeferred<Response>();
    const second = createDeferred<Response>();
    let suggestCall = 0;

    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = String(input);
      if (url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
      }
      if (url === "/api/cache/suggest-rules?min_hits=2&limit=25") {
        suggestCall += 1;
        return first.promise;
      }
      if (url === "/api/cache/suggest-rules?min_hits=3&limit=10") {
        suggestCall += 1;
        return second.promise;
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

    second.resolve(jsonResponse(sampleSuggestions));
    await vi.waitFor(() => {
      expect(container.textContent).toContain("sparkling water");
      expect(container.textContent).toContain("(+1 more)");
    });

    // Stale earlier response must not overwrite newer suggestions.
    first.resolve(
      jsonResponse({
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
      }),
    );
    await flush();
    expect(container.textContent).not.toContain("stale item");

    const yamlText = container.querySelector("pre code")?.textContent ?? "";
    expect(yamlText).toContain('- exact: "joe\'s \\"best\\": milk"');
    expect(yamlText).toContain('category: "Groceries: Dairy"');
    expect(yamlText).toContain('- contains: "sparkling water"');

    // Successful clipboard write
    findButton(container, "Copy YAML")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Copied YAML snippet to clipboard.");
    });
    expect(writeText).toHaveBeenCalledWith(yamlText);

    // Rejected clipboard write degrades gracefully without throwing.
    setClipboardMock({
      writeText: vi.fn(async () => {
        throw new Error("clipboard denied");
      }),
    });
    findButton(container, "Copy YAML")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Could not copy automatically.");
    });

    // Missing clipboard API degrades gracefully too.
    setClipboardMock(undefined);
    findButton(container, "Copy YAML")?.click();
    await vi.waitFor(() => {
      expect(container.textContent).toContain("Could not copy automatically.");
    });
  });

  it("supports keyboard tab navigation across all three tabs", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === "/api/cache?limit=200") {
        return jsonResponse(sampleCacheList);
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
