import { createEffect, createMemo, createSignal, For, Loading, onSettled, Show } from "solid-js";
import { ApiError, isUnauthorizedError } from "../../api";
import { EmptyLedgerState } from "../../components/EmptyLedgerState";
import { LoadingSkeleton } from "../../components/LoadingSkeleton";
import { ProviderMark } from "../../components/ProviderMark";
import { ScrollRegion } from "../../components/ScrollRegion";
import { badgeClassToTone, StatusBadge } from "../../components/StatusBadge";
import { formatCurrency, formatTimestamp } from "../../format";
import { Link, locationSearch, navigate } from "../../router";
import type { ItemSearchResponse, OrderListResponse, StatsResponse } from "../../types.generated";
import {
  getStats,
  listOrders,
  type OrderSortField,
  orderHref,
  orderStatusClass,
  searchItems,
} from "./api";
import "./orders.css";

type ViewMode = "orders" | "items";

type StatsLoadResult =
  | { kind: "ok"; stats: StatsResponse }
  | { kind: "unavailable"; message: string }
  | { kind: "error"; message: string };

const PROVIDER_OPTIONS = [
  { value: "", label: "All providers" },
  { value: "walmart", label: "Walmart" },
  { value: "costco", label: "Costco" },
  { value: "amazon", label: "Amazon" },
  { value: "target", label: "Target" },
  { value: "homedepot", label: "Home Depot" },
] as const;

const STATUS_OPTIONS = [
  { value: "", label: "All statuses" },
  { value: "success", label: "Success" },
  { value: "provisional", label: "Provisional" },
  { value: "pending", label: "Pending" },
  { value: "failed", label: "Failed" },
  { value: "reverted", label: "Reverted" },
  { value: "skipped", label: "Skipped" },
  { value: "dry-run", label: "Dry run" },
] as const;

const DAYS_OPTIONS = [
  { value: 0, label: "All time" },
  { value: 7, label: "Last 7 days" },
  { value: 30, label: "Last 30 days" },
  { value: 90, label: "Last 90 days" },
] as const;

const SORT_OPTIONS: readonly { value: OrderSortField; label: string }[] = [
  { value: "processed_at", label: "Processed at" },
  { value: "date", label: "Order date" },
  { value: "total", label: "Order total" },
];

const LIMIT_OPTIONS = [25, 50, 100] as const;

interface OrdersFilterState {
  provider: string;
  status: string;
  search: string;
  run_id?: number;
  needs_review: boolean;
  days_back: number;
  order_by: OrderSortField;
  order_desc: boolean;
  limit: number;
  offset: number;
}

const DEFAULT_FILTERS: OrdersFilterState = {
  provider: "",
  status: "",
  search: "",
  run_id: undefined,
  needs_review: false,
  days_back: 0,
  order_by: "processed_at",
  order_desc: true,
  limit: 25,
  offset: 0,
};

function parseOrdersInitialSearch(search: string): Partial<OrdersFilterState> {
  const qs = new URLSearchParams(search);
  const patch: Partial<OrdersFilterState> = {};

  const rawRunId = qs.get("run_id")?.trim() ?? "";
  if (/^\d+$/.test(rawRunId)) {
    const parsed = Number.parseInt(rawRunId, 10);
    if (Number.isSafeInteger(parsed) && parsed > 0) {
      patch.run_id = parsed;
    }
  }

  const rawNeedsReview = qs.get("needs_review")?.trim().toLowerCase();
  if (rawNeedsReview === "true" || rawNeedsReview === "1") {
    patch.needs_review = true;
  }

  const rawProvider = qs.get("provider")?.trim().toLowerCase() ?? "";
  if (PROVIDER_OPTIONS.some((opt) => opt.value === rawProvider && opt.value !== "")) {
    patch.provider = rawProvider;
  }

  const rawStatus = qs.get("status")?.trim().toLowerCase() ?? "";
  if (STATUS_OPTIONS.some((opt) => opt.value === rawStatus && opt.value !== "")) {
    patch.status = rawStatus;
  }

  const rawSearch = qs.get("search")?.trim() ?? "";
  if (rawSearch) {
    patch.search = rawSearch;
  }

  return patch;
}

async function fetchStatsSafe(): Promise<StatsLoadResult> {
  try {
    return { kind: "ok", stats: await getStats() };
  } catch (err) {
    if (isUnauthorizedError(err)) {
      throw err;
    }
    if (err instanceof ApiError && err.status === 503) {
      return { kind: "unavailable", message: err.message };
    }
    return {
      kind: "error",
      message: err instanceof Error ? err.message : String(err),
    };
  }
}

function formatErrorMessage(err: unknown): { kind: "unavailable" | "error"; message: string } {
  if (err instanceof ApiError) {
    if (err.status === 503) {
      return { kind: "unavailable", message: err.message };
    }
    if (err.status === 502) {
      return {
        kind: "error",
        message: `${err.message} (local API token preserved)`,
      };
    }
    return { kind: "error", message: err.message };
  }
  return { kind: "error", message: err instanceof Error ? err.message : String(err) };
}

function parseLimit(raw: string): number {
  const parsed = Number.parseInt(raw, 10);
  return Number.isFinite(parsed) && parsed > 0 ? parsed : 25;
}

function parseDays(raw: string): number {
  const parsed = Number.parseInt(raw, 10);
  return Number.isFinite(parsed) && parsed >= 0 ? parsed : 0;
}

export function OrdersView() {
  const statsResult = createMemo(() => fetchStatsSafe());
  const initialSearch = window.location.search;
  const initialPatch = parseOrdersInitialSearch(initialSearch);
  const initialFilters: OrdersFilterState = { ...DEFAULT_FILTERS, ...initialPatch };

  const [mode, setMode] = createSignal<ViewMode>("orders");
  const [authError, setAuthError] = createSignal<ApiError | null>(null);

  const [filters, setFilters] = createSignal<OrdersFilterState>(initialFilters);
  const [searchDraft, setSearchDraft] = createSignal(initialFilters.search);

  const [ordersData, setOrdersData] = createSignal<OrderListResponse | null>(null);
  const [ordersLoading, setOrdersLoading] = createSignal(false);
  const [ordersError, setOrdersError] = createSignal<{
    kind: "unavailable" | "error";
    message: string;
  } | null>(null);

  const [itemQueryDraft, setItemQueryDraft] = createSignal("");
  const [itemLimit, setItemLimit] = createSignal(50);
  const [itemData, setItemData] = createSignal<ItemSearchResponse | null>(null);
  const [itemLoading, setItemLoading] = createSignal(false);
  const [itemValidation, setItemValidation] = createSignal<string | null>(null);
  const [itemError, setItemError] = createSignal<{
    kind: "unavailable" | "error";
    message: string;
  } | null>(null);

  let disposed = false;
  let ordersMounted = false;
  let ordersSeq = 0;
  let itemSeq = 0;
  // Track the latest filter snapshot synchronously because Solid 2.0 batches
  // signal writes until flush/microtask.
  let latestFilters: OrdersFilterState = { ...initialFilters };
  let lastObservedSearch = initialSearch;

  // Propagate 401 unauthorized from imperative fetches to App's <Errored>.
  const authGuard = createMemo(() => {
    const err = authError();
    if (err) {
      throw err;
    }
    return null;
  });

  async function loadOrders(snapshot: OrdersFilterState = latestFilters) {
    const seq = ++ordersSeq;
    setOrdersLoading(true);
    setOrdersError(null);
    try {
      const res = await listOrders({
        provider: snapshot.provider,
        status: snapshot.status,
        search: snapshot.search,
        run_id: snapshot.run_id,
        needs_review: snapshot.needs_review ? true : undefined,
        days_back: snapshot.days_back,
        limit: snapshot.limit,
        offset: snapshot.offset,
        order_by: snapshot.order_by,
        order_desc: snapshot.order_desc,
      });
      if (disposed || seq !== ordersSeq) {
        return;
      }
      setOrdersData(res);
    } catch (err) {
      if (disposed || seq !== ordersSeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      setOrdersData(null);
      setOrdersError(formatErrorMessage(err));
    } finally {
      if (!disposed && seq === ordersSeq) {
        setOrdersLoading(false);
      }
    }
  }

  function syncURLFromFilters(f: OrdersFilterState) {
    const next = new URLSearchParams();
    if (f.run_id !== undefined) {
      next.set("run_id", String(f.run_id));
    }
    if (f.needs_review) {
      next.set("needs_review", "true");
    }
    if (f.provider) {
      next.set("provider", f.provider);
    }
    if (f.status) {
      next.set("status", f.status);
    }
    if (f.search) {
      next.set("search", f.search);
    }
    const qs = next.toString();
    const nextSearch = qs ? `?${qs}` : "";
    if (nextSearch !== window.location.search) {
      lastObservedSearch = nextSearch;
      navigate(qs ? `/orders?${qs}` : "/orders", { replace: true });
    }
  }

  function applyFilterChange(patch: Partial<OrdersFilterState>) {
    latestFilters = { ...latestFilters, search: searchDraft().trim(), ...patch };
    setFilters(latestFilters);
    syncURLFromFilters(latestFilters);
    void loadOrders(latestFilters);
  }

  function changePage(offset: number) {
    latestFilters = { ...latestFilters, offset };
    setFilters(latestFilters);
    void loadOrders(latestFilters);
  }

  async function runItemSearch() {
    const trimmed = itemQueryDraft().trim();
    if (!trimmed) {
      ++itemSeq;
      setItemError(null);
      setItemLoading(false);
      setItemValidation("Enter an item name or SKU to search.");
      return;
    }
    const seq = ++itemSeq;
    setItemValidation(null);
    setItemError(null);
    setItemLoading(true);
    try {
      const res = await searchItems(trimmed, itemLimit());
      if (disposed || seq !== itemSeq) {
        return;
      }
      setItemData(res);
    } catch (err) {
      if (disposed || seq !== itemSeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      setItemData(null);
      setItemError(formatErrorMessage(err));
    } finally {
      if (!disposed && seq === itemSeq) {
        setItemLoading(false);
      }
    }
  }

  createEffect(
    () => locationSearch(),
    (current) => {
      if (!ordersMounted) {
        ordersMounted = true;
        lastObservedSearch = current;
        void loadOrders(latestFilters);
        return;
      }
      if (current !== lastObservedSearch) {
        lastObservedSearch = current;
        const patch = parseOrdersInitialSearch(current);
        latestFilters = { ...DEFAULT_FILTERS, ...patch };
        setSearchDraft(latestFilters.search);
        setFilters(latestFilters);
        void loadOrders(latestFilters);
      }
    },
  );

  onSettled(() => {
    return () => {
      disposed = true;
    };
  });

  function handleFilterSubmit(e: SubmitEvent) {
    e.preventDefault();
    applyFilterChange({ offset: 0 });
  }

  function handleResetFilters() {
    setSearchDraft("");
    latestFilters = { ...DEFAULT_FILTERS };
    setFilters(latestFilters);
    if (window.location.search) {
      lastObservedSearch = "";
      navigate("/orders", { replace: true });
    }
    void loadOrders(latestFilters);
  }

  function handleClearRunFilter() {
    applyFilterChange({ run_id: undefined, offset: 0 });
  }

  function handleNeedsReviewToggle(checked: boolean) {
    applyFilterChange({ needs_review: checked, offset: 0 });
  }

  function handleItemSubmit(e: SubmitEvent) {
    e.preventDefault();
    void runItemSearch();
  }

  const statsOk = createMemo(() => {
    const res = statsResult();
    return res.kind === "ok" ? res.stats : undefined;
  });
  const statsUnavailable = createMemo(() => {
    const res = statsResult();
    return res.kind === "unavailable" ? res.message : undefined;
  });
  const statsError = createMemo(() => {
    const res = statsResult();
    return res.kind === "error" ? res.message : undefined;
  });

  const hasActiveFilters = () => {
    const f = filters();
    return (
      f.provider !== "" ||
      f.status !== "" ||
      f.search !== "" ||
      f.run_id !== undefined ||
      f.needs_review ||
      f.days_back !== 0 ||
      f.order_by !== "processed_at" ||
      !f.order_desc
    );
  };

  const pageRange = () => {
    const data = ordersData();
    if (!data || data.total_count === 0 || data.orders.length === 0) {
      return "0 orders";
    }
    const start = data.offset + 1;
    const end = data.offset + data.orders.length;
    return `Showing ${start}–${end} of ${data.total_count} orders`;
  };

  const hasPrevPage = () => {
    const data = ordersData();
    return data !== null && data.offset > 0;
  };

  const hasNextPage = () => {
    const data = ordersData();
    return data !== null && data.offset + data.limit < data.total_count;
  };

  return (
    <div class="orders-stack">
      {authGuard()}

      <header class="page-masthead">
        <div class="page-masthead-copy">
          <p class="page-kicker">Ledger</p>
          <h2>Orders</h2>
          <p class="page-subtitle">
            Browse processed orders, search items, and inspect reconciliation history.
          </p>
        </div>
      </header>

      <Loading fallback={<LoadingSkeleton compact label="Loading summary…" rows={1} />}>
        <Show when={statsUnavailable()}>
          {(msg) => (
            <p role="status" class="notice-banner">
              Stats unavailable: {msg()}
            </p>
          )}
        </Show>
        <Show when={statsError()}>
          {(msg) => (
            <p role="alert" class="error-banner">
              Could not load stats: {msg()}
            </p>
          )}
        </Show>
        <Show when={statsOk()}>
          {(stats) => (
            <section aria-label="Order summary">
              <dl class="telemetry-strip stats-strip">
                <div class="telemetry-cell stats-strip-item">
                  <dt>{stats().window_days === 0 ? "All time" : `Last ${stats().window_days}d`}</dt>
                  <dd>{stats().total_processed}</dd>
                </div>
                <div class="telemetry-cell stats-strip-item">
                  <dt>Success</dt>
                  <dd>{stats().success_count}</dd>
                </div>
                <div class="telemetry-cell stats-strip-item">
                  <dt>Provisional</dt>
                  <dd class={{ "count-warn": stats().provisional_count > 0 }}>
                    {stats().provisional_count}
                  </dd>
                </div>
                <div class="telemetry-cell stats-strip-item">
                  <dt>Failed</dt>
                  <dd class={{ "count-fail": stats().failed_count > 0 }}>{stats().failed_count}</dd>
                </div>
                <div class="telemetry-cell stats-strip-item">
                  <dt>Reverted</dt>
                  <dd>{stats().reverted_count}</dd>
                </div>
                <div class="telemetry-cell stats-strip-item">
                  <dt>Total amount</dt>
                  <dd>{formatCurrency(stats().total_amount)}</dd>
                </div>
                <div class="telemetry-cell stats-strip-item">
                  <dt>Total splits</dt>
                  <dd>{stats().total_splits}</dd>
                </div>
              </dl>
            </section>
          )}
        </Show>
      </Loading>

      <div class="tabs" role="tablist" aria-label="Orders view mode">
        <button
          id="orders-tab"
          type="button"
          role="tab"
          class="tab"
          aria-selected={mode() === "orders" ? "true" : "false"}
          aria-controls="orders-panel"
          onClick={() => setMode("orders")}
        >
          Orders
        </button>
        <button
          id="item-search-tab"
          type="button"
          role="tab"
          class="tab"
          aria-selected={mode() === "items" ? "true" : "false"}
          aria-controls="item-search-panel"
          onClick={() => setMode("items")}
        >
          Item search
        </button>
      </div>

      <Show when={mode() === "orders"}>
        <section
          id="orders-panel"
          role="tabpanel"
          aria-labelledby="orders-tab"
          class="orders-stack"
        >
          <form class="filter-bar orders-filter-bar" onSubmit={handleFilterSubmit}>
            <div class="field">
              <label for="orders-provider">Provider</label>
              <select
                id="orders-provider"
                class="select"
                value={filters().provider}
                onChange={(e) => applyFilterChange({ provider: e.currentTarget.value, offset: 0 })}
              >
                <For each={PROVIDER_OPTIONS}>
                  {(opt) => <option value={opt.value}>{opt.label}</option>}
                </For>
              </select>
            </div>

            <div class="field">
              <label for="orders-status">Status</label>
              <select
                id="orders-status"
                class="select"
                value={filters().status}
                onChange={(e) => applyFilterChange({ status: e.currentTarget.value, offset: 0 })}
              >
                <For each={STATUS_OPTIONS}>
                  {(opt) => <option value={opt.value}>{opt.label}</option>}
                </For>
              </select>
            </div>

            <div class="field field-grow">
              <label for="orders-search">Order ID</label>
              <div class="search-input-wrap">
                <input
                  id="orders-search"
                  type="search"
                  class="input"
                  data-shortcut-search=""
                  placeholder="Search order ID…"
                  value={searchDraft()}
                  onInput={(e) => setSearchDraft(e.currentTarget.value)}
                />
                <kbd class="kbd-hint kbd-inline" title="Press / to focus search">
                  /
                </kbd>
              </div>
            </div>

            <div class="field">
              <label for="orders-days">Window</label>
              <select
                id="orders-days"
                class="select"
                value={String(filters().days_back)}
                onChange={(e) =>
                  applyFilterChange({ days_back: parseDays(e.currentTarget.value), offset: 0 })
                }
              >
                <For each={DAYS_OPTIONS}>
                  {(opt) => <option value={String(opt.value)}>{opt.label}</option>}
                </For>
              </select>
            </div>

            <div class="field">
              <label for="orders-sort">Sort by</label>
              <select
                id="orders-sort"
                class="select"
                value={filters().order_by}
                onChange={(e) =>
                  applyFilterChange({
                    order_by: e.currentTarget.value as OrderSortField,
                    offset: 0,
                  })
                }
              >
                <For each={SORT_OPTIONS}>
                  {(opt) => <option value={opt.value}>{opt.label}</option>}
                </For>
              </select>
            </div>

            <div class="field">
              <label for="orders-dir">Direction</label>
              <select
                id="orders-dir"
                class="select"
                value={filters().order_desc ? "desc" : "asc"}
                onChange={(e) =>
                  applyFilterChange({ order_desc: e.currentTarget.value === "desc", offset: 0 })
                }
              >
                <option value="desc">Descending</option>
                <option value="asc">Ascending</option>
              </select>
            </div>

            <div class="field">
              <label for="orders-limit">Per page</label>
              <select
                id="orders-limit"
                class="select"
                value={String(filters().limit)}
                onChange={(e) =>
                  applyFilterChange({ limit: parseLimit(e.currentTarget.value), offset: 0 })
                }
              >
                <For each={LIMIT_OPTIONS}>{(n) => <option value={String(n)}>{n}</option>}</For>
              </select>
            </div>

            <label class="orders-checkbox" for="orders-needs-review">
              <input
                id="orders-needs-review"
                type="checkbox"
                checked={filters().needs_review}
                onChange={(e) => handleNeedsReviewToggle(e.currentTarget.checked)}
              />
              Needs review only
            </label>

            <div class="orders-filter-actions">
              <button type="submit" class="btn-primary" disabled={ordersLoading()}>
                Apply
              </button>
              <button
                type="button"
                class="btn-secondary"
                disabled={ordersLoading()}
                onClick={handleResetFilters}
              >
                Reset
              </button>
            </div>
          </form>

          <Show when={filters().run_id}>
            {(runId) => (
              <div role="status" class="orders-run-banner">
                <span class="tabular">
                  Showing orders from sync run <strong>#{runId()}</strong>
                </span>
                <button
                  type="button"
                  class="btn-secondary"
                  disabled={ordersLoading()}
                  onClick={handleClearRunFilter}
                >
                  Clear run filter
                </button>
              </div>
            )}
          </Show>

          <Show when={ordersError()}>
            {(err) => (
              <div
                role={err().kind === "unavailable" ? "status" : "alert"}
                class={[
                  "error-panel",
                  {
                    "notice-banner": err().kind === "unavailable",
                    "error-banner": err().kind === "error",
                  },
                ]}
              >
                <p>
                  {err().kind === "unavailable"
                    ? "Orders unavailable: "
                    : "Could not load orders: "}
                  {err().message}
                </p>
                <button
                  type="button"
                  class="btn-secondary"
                  disabled={ordersLoading()}
                  onClick={() => void loadOrders(latestFilters)}
                >
                  Retry
                </button>
              </div>
            )}
          </Show>

          <Show when={ordersLoading() && ordersData() === null}>
            <LoadingSkeleton label="Loading orders…" rows={4} />
          </Show>

          <Show when={ordersData()}>
            {(data) => (
              <Show
                when={data().orders.length > 0}
                fallback={
                  <EmptyLedgerState
                    variant={hasActiveFilters() ? "search" : "balanced"}
                    message={
                      hasActiveFilters()
                        ? "No orders match the current filters."
                        : "No orders have been processed yet."
                    }
                  />
                }
              >
                <ScrollRegion label="Processed orders table" busy={ordersLoading()}>
                  <table class="runs-table orders-list-table">
                    <thead>
                      <tr>
                        <th scope="col">Order ID</th>
                        <th scope="col">Provider</th>
                        <th scope="col">Order date</th>
                        <th scope="col">Processed</th>
                        <th scope="col">Status</th>
                        <th scope="col" class="num">
                          Total
                        </th>
                        <th scope="col" class="num">
                          Items
                        </th>
                        <th scope="col" class="num">
                          Splits
                        </th>
                      </tr>
                    </thead>
                    <tbody>
                      <For each={data().orders}>
                        {(order) => (
                          <tr>
                            <td class="orders-cell-nowrap">
                              <Link href={orderHref(order.order_id)} class="order-link mono">
                                {order.order_id}
                              </Link>
                            </td>
                            <td class="orders-cell-nowrap">
                              <span class="cell-badges">
                                <span class="provider-cell">
                                  <ProviderMark provider={order.provider} size="sm" />
                                  <span>{order.provider}</span>
                                </span>
                                <Show when={order.dry_run}>
                                  <StatusBadge tone="muted">dry-run</StatusBadge>
                                </Show>
                              </span>
                            </td>
                            <td class="tabular orders-cell-nowrap">{order.order_date}</td>
                            <td class="tabular orders-processed-cell">
                              <time datetime={order.processed_at}>
                                {formatTimestamp(order.processed_at)}
                              </time>
                            </td>
                            <td class="orders-cell-nowrap">
                              <span class="cell-badges">
                                <StatusBadge
                                  tone={badgeClassToTone(orderStatusClass(order.status))}
                                >
                                  {order.status}
                                </StatusBadge>
                                <Show when={order.needs_review}>
                                  <StatusBadge tone="warn">Needs review</StatusBadge>
                                </Show>
                              </span>
                            </td>
                            <td class="num tabular">{formatCurrency(order.order_total)}</td>
                            <td class="num tabular">{order.item_count}</td>
                            <td class="num tabular">{order.split_count}</td>
                          </tr>
                        )}
                      </For>
                    </tbody>
                  </table>
                </ScrollRegion>

                <div class="pagination orders-table-footer">
                  <span class="tabular">{pageRange()}</span>
                  <div class="pagination-controls">
                    <button
                      type="button"
                      class="btn-secondary"
                      disabled={!hasPrevPage() || ordersLoading()}
                      onClick={() => changePage(Math.max(0, data().offset - data().limit))}
                    >
                      Previous
                    </button>
                    <button
                      type="button"
                      class="btn-secondary"
                      disabled={!hasNextPage() || ordersLoading()}
                      onClick={() => changePage(data().offset + data().limit)}
                    >
                      Next
                    </button>
                  </div>
                </div>
              </Show>
            )}
          </Show>
        </section>
      </Show>

      <Show when={mode() === "items"}>
        <section
          id="item-search-panel"
          role="tabpanel"
          aria-labelledby="item-search-tab"
          class="orders-stack"
        >
          <form class="filter-bar" onSubmit={handleItemSubmit}>
            <div class="field field-grow">
              <label for="item-search-input">Item name or SKU</label>
              <div class="search-input-wrap">
                <input
                  id="item-search-input"
                  type="search"
                  class="input"
                  data-shortcut-search=""
                  placeholder="e.g. paper towels or SKU…"
                  value={itemQueryDraft()}
                  onInput={(e) => {
                    setItemQueryDraft(e.currentTarget.value);
                    setItemValidation(null);
                  }}
                />
                <kbd class="kbd-hint kbd-inline" title="Press / to focus search">
                  /
                </kbd>
              </div>
            </div>

            <div class="field">
              <label for="item-search-limit">Max results</label>
              <select
                id="item-search-limit"
                class="select"
                value={String(itemLimit())}
                onChange={(e) => setItemLimit(parseLimit(e.currentTarget.value))}
              >
                <For each={LIMIT_OPTIONS}>{(n) => <option value={String(n)}>{n}</option>}</For>
              </select>
            </div>

            <div class="orders-filter-actions">
              <button type="submit" class="btn-primary" disabled={itemLoading()}>
                {itemLoading() ? "Searching…" : "Search items"}
              </button>
            </div>
          </form>

          <Show when={itemValidation()}>
            {(msg) => (
              <p role="alert" class="error-banner">
                {msg()}
              </p>
            )}
          </Show>

          <Show when={itemError()}>
            {(err) => (
              <div
                role={err().kind === "unavailable" ? "status" : "alert"}
                class={[
                  "error-panel",
                  {
                    "notice-banner": err().kind === "unavailable",
                    "error-banner": err().kind === "error",
                  },
                ]}
              >
                <p>
                  {err().kind === "unavailable"
                    ? "Item search unavailable: "
                    : "Could not search items: "}
                  {err().message}
                </p>
                <button
                  type="button"
                  class="btn-secondary"
                  disabled={itemLoading()}
                  onClick={() => void runItemSearch()}
                >
                  Retry
                </button>
              </div>
            )}
          </Show>

          <Show when={itemLoading() && itemData() === null}>
            <LoadingSkeleton compact label="Searching items…" rows={3} />
          </Show>

          <Show when={itemData()}>
            {(data) => (
              <Show
                when={data().items.length > 0}
                fallback={
                  <EmptyLedgerState
                    variant="search"
                    compact
                    message={`No items matched “${data().query}”.`}
                  />
                }
              >
                <p class="meta-label tabular">
                  {data().count} result{data().count === 1 ? "" : "s"} for “{data().query}”
                </p>
                <ScrollRegion label="Item search results table" busy={itemLoading()}>
                  <table class="runs-table">
                    <thead>
                      <tr>
                        <th scope="col">Item</th>
                        <th scope="col">SKU</th>
                        <th scope="col" class="num">
                          Price
                        </th>
                        <th scope="col">Category</th>
                        <th scope="col">Provider</th>
                        <th scope="col">Order date</th>
                        <th scope="col">Order</th>
                      </tr>
                    </thead>
                    <tbody>
                      <For each={data().items}>
                        {(item) => (
                          <tr>
                            <td>{item.item_name}</td>
                            <td class="mono orders-cell-nowrap">{item.sku || "—"}</td>
                            <td class="num tabular">{formatCurrency(item.item_price)}</td>
                            <td>{item.category || "—"}</td>
                            <td class="orders-cell-nowrap">
                              <span class="provider-cell">
                                <ProviderMark provider={item.provider} size="sm" />
                                <span>{item.provider}</span>
                              </span>
                            </td>
                            <td class="tabular orders-cell-nowrap">{item.order_date}</td>
                            <td class="orders-cell-nowrap">
                              <Link href={orderHref(item.order_id)} class="order-link mono">
                                {item.order_id}
                              </Link>
                            </td>
                          </tr>
                        )}
                      </For>
                    </tbody>
                  </table>
                </ScrollRegion>
              </Show>
            )}
          </Show>
        </section>
      </Show>
    </div>
  );
}
