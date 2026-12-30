import { createMemo, createSignal, For, Loading, onSettled, Show } from "solid-js";
import { ApiError, isUnauthorizedError } from "../../api";
import { ConfidencePill } from "../../components/ConfidencePill";
import { LoadingSkeleton } from "../../components/LoadingSkeleton";
import { ProviderMark } from "../../components/ProviderMark";
import { ScrollRegion } from "../../components/ScrollRegion";
import { SplitBar, type SplitBarSegment } from "../../components/SplitBar";
import { badgeClassToTone, StatusBadge } from "../../components/StatusBadge";
import { formatCurrency, formatTimestamp } from "../../format";
import { onEscapeKey } from "../../keyboard";
import { Link } from "../../router";
import {
  type CategoryItemResponse,
  ErrCodeMonarchAuthFailed,
  ErrCodeOrderAlreadyReverted,
  ErrCodeOrderNotRevertible,
  ErrCodeUndoConflict,
  type ItemResponse,
  type LedgerListResponse,
  type OrderDetailResponse,
  type UndoPlanResponse,
  type UndoResponse,
  type UndoSnapshotsResponse,
} from "../../types.generated";
import { listEligibleCategories, upsertCacheOverride } from "../cache/api";
import {
  applyUndo,
  getOrder,
  getOrderLedgers,
  getUndoPlan,
  getUndoSnapshots,
  orderHref,
  orderStatusClass,
} from "./api";
import "./order-detail.css";

type LoadResult<T> =
  | { kind: "ok"; data: T }
  | { kind: "not_found"; message: string }
  | { kind: "unavailable"; message: string }
  | { kind: "error"; message: string };

interface UndoErrorState {
  message: string;
  clearPlan: boolean;
  refreshState: boolean;
}

async function fetchSafe<T>(fn: () => Promise<T>): Promise<LoadResult<T>> {
  try {
    return { kind: "ok", data: await fn() };
  } catch (err) {
    if (isUnauthorizedError(err)) {
      throw err;
    }
    if (err instanceof ApiError) {
      if (err.status === 404) {
        return { kind: "not_found", message: err.message };
      }
      if (err.status === 503) {
        return { kind: "unavailable", message: err.message };
      }
      if (err.status === 502) {
        return { kind: "error", message: `${err.message} (local API token preserved)` };
      }
      return { kind: "error", message: err.message };
    }
    return { kind: "error", message: err instanceof Error ? err.message : String(err) };
  }
}

function mapUndoError(err: unknown): UndoErrorState {
  if (err instanceof ApiError) {
    if (err.status === 404) {
      return {
        message: `Order or undo snapshot not found: ${err.message}`,
        clearPlan: true,
        refreshState: false,
      };
    }
    if (err.status === 409) {
      switch (err.code) {
        case ErrCodeUndoConflict:
          return {
            message: `Undo conflict: ${err.message}`,
            clearPlan: false,
            refreshState: false,
          };
        case ErrCodeOrderAlreadyReverted:
          return {
            message: `Order already reverted: ${err.message}`,
            clearPlan: true,
            refreshState: true,
          };
        case ErrCodeOrderNotRevertible:
          return {
            message: `Order not revertible: ${err.message}`,
            clearPlan: true,
            refreshState: true,
          };
        default:
          return {
            message: `Conflict: ${err.message}`,
            clearPlan: false,
            refreshState: false,
          };
      }
    }
    if (err.status === 502) {
      const prefix =
        err.code === ErrCodeMonarchAuthFailed ? "Monarch authentication failed" : "Monarch error";
      return {
        message: `${prefix}: ${err.message}. Local API token preserved.`,
        clearPlan: false,
        refreshState: false,
      };
    }
    if (err.status === 503) {
      return {
        message: `Undo service unavailable: ${err.message}`,
        clearPlan: false,
        refreshState: false,
      };
    }
    return { message: err.message, clearPlan: false, refreshState: false };
  }
  return {
    message: err instanceof Error ? err.message : String(err),
    clearPlan: false,
    refreshState: false,
  };
}

export function computeReceiptBalance(
  orderTotal: number,
  transactionAmount: number,
): { balanced: boolean; delta: number } {
  const delta = Math.abs(orderTotal - Math.abs(transactionAmount));
  return {
    balanced: Math.round(delta * 100) <= 1,
    delta,
  };
}

function formatActionKind(kind: string): string {
  return kind.replace(/_/g, " ");
}

function actionBadgeClass(kind: string): string {
  switch (kind) {
    case "restore":
      return "badge-ok";
    case "legacy_unsplit_only":
    case "legacy_no_snapshot":
    case "missing_in_monarch":
      return "badge-warn";
    case "cannot_restore_deleted":
    case "owned_by_other_order":
      return "badge-fail";
    default:
      return "badge-muted";
  }
}

type AuditTabId = "txns" | "ledgers" | "attempts";

const AUDIT_TABS: readonly AuditTabId[] = ["txns", "ledgers", "attempts"];

function normalizeCategoryKey(raw: string | undefined): string {
  return (raw ?? "").trim().toLowerCase();
}

export function OrderDetailView(props: { params: Record<string, string> }) {
  const orderId = () => props.params.id ?? "";
  const [auditTab, setAuditTab] = createSignal<AuditTabId>("txns");
  const [selectedCategory, setSelectedCategory] = createSignal<string | null>(null);
  const normalizedSelectedCategory = createMemo(() => {
    const cat = selectedCategory();
    return cat === null ? "" : normalizeCategoryKey(cat);
  });
  const auditTabRefs = new Map<AuditTabId, HTMLButtonElement>();

  function toggleCategoryFilter(categoryName: string) {
    setSelectedCategory((cur) => (cur === categoryName ? null : categoryName));
  }

  function handleAuditTabKeyDown(e: KeyboardEvent, currentIndex: number) {
    let nextIndex = -1;
    switch (e.key) {
      case "ArrowRight":
        nextIndex = (currentIndex + 1) % AUDIT_TABS.length;
        break;
      case "ArrowLeft":
        nextIndex = (currentIndex - 1 + AUDIT_TABS.length) % AUDIT_TABS.length;
        break;
      case "Home":
        nextIndex = 0;
        break;
      case "End":
        nextIndex = AUDIT_TABS.length - 1;
        break;
      default:
        return;
    }
    const target = AUDIT_TABS[nextIndex];
    if (!target) {
      return;
    }
    e.preventDefault();
    setAuditTab(target);
    auditTabRefs.get(target)?.focus();
  }

  // Initial loads are strictly offline (order detail, ledger history, undo snapshots).
  // Live Monarch calls (GET /api/undo/plan, POST /api/undo) only fire on explicit clicks.
  const initialOrder = createMemo(() => fetchSafe(() => getOrder(orderId())));
  const initialLedgers = createMemo(() => fetchSafe(() => getOrderLedgers(orderId())));
  const initialSnapshots = createMemo(() => fetchSafe(() => getUndoSnapshots(orderId())));

  const [refreshedOrder, setRefreshedOrder] = createSignal<LoadResult<OrderDetailResponse> | null>(
    null,
  );
  const [refreshedLedgers, setRefreshedLedgers] =
    createSignal<LoadResult<LedgerListResponse> | null>(null);
  const [refreshedSnapshots, setRefreshedSnapshots] =
    createSignal<LoadResult<UndoSnapshotsResponse> | null>(null);

  const [undoPlan, setUndoPlan] = createSignal<UndoPlanResponse | null>(null);
  const [confirmingUndo, setConfirmingUndo] = createSignal(false);
  const [undoBusy, setUndoBusy] = createSignal<"preview" | "apply" | null>(null);
  const [undoError, setUndoError] = createSignal<string | null>(null);
  const [undoResult, setUndoResult] = createSignal<UndoResponse | null>(null);
  const [orderRefreshError, setOrderRefreshError] = createSignal<{
    kind: "not_found" | "unavailable" | "error";
    message: string;
  } | null>(null);
  const [authError, setAuthError] = createSignal<ApiError | null>(null);
  const [eligibleCategories, setEligibleCategories] = createSignal<CategoryItemResponse[] | null>(
    null,
  );
  const [categoriesLoading, setCategoriesLoading] = createSignal(false);
  const [categoriesError, setCategoriesError] = createSignal<string | null>(null);
  const [editingItemIdx, setEditingItemIdx] = createSignal<number | null>(null);
  const [overrideCategoryId, setOverrideCategoryId] = createSignal("");
  const [savingOverride, setSavingOverride] = createSignal(false);
  const [overrideNotice, setOverrideNotice] = createSignal<string | null>(null);
  const [overrideError, setOverrideError] = createSignal<string | null>(null);

  let disposed = false;
  let undoSeq = 0;
  let refreshSeq = 0;
  let categoriesSeq = 0;
  let categoriesController: AbortController | undefined;

  onSettled(() => {
    const offEscape = onEscapeKey(() => {
      if (editingItemIdx() !== null) {
        if (!savingOverride()) {
          setEditingItemIdx(null);
        }
        return true;
      }
      if (confirmingUndo()) {
        if (undoBusy() === null) {
          setConfirmingUndo(false);
        }
        return true;
      }
      if (selectedCategory() !== null) {
        setSelectedCategory(null);
        return true;
      }
      return false;
    });
    return () => {
      disposed = true;
      categoriesController?.abort();
      offEscape();
    };
  });

  async function ensureEligibleCategories() {
    if (eligibleCategories() !== null || categoriesLoading()) {
      return;
    }
    categoriesController?.abort();
    const controller = new AbortController();
    categoriesController = controller;
    const seq = ++categoriesSeq;
    setCategoriesLoading(true);
    setCategoriesError(null);
    try {
      const res = await listEligibleCategories(controller.signal);
      if (disposed || seq !== categoriesSeq) {
        return;
      }
      setEligibleCategories(res.categories);
    } catch (err) {
      if (
        disposed ||
        seq !== categoriesSeq ||
        (err instanceof DOMException && err.name === "AbortError")
      ) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 502 && err.code === ErrCodeMonarchAuthFailed) {
        setCategoriesError(
          `Monarch authentication failed: ${err.message}. Local API token preserved.`,
        );
        return;
      }
      setCategoriesError(err instanceof Error ? err.message : String(err));
    } finally {
      if (!disposed && seq === categoriesSeq) {
        setCategoriesLoading(false);
      }
    }
  }

  const eligibleCategoryMap = createMemo(() => {
    const map = new Map<string, CategoryItemResponse>();
    for (const cat of eligibleCategories() ?? []) {
      map.set(cat.id, cat);
    }
    return map;
  });

  function handleStartItemOverride(idx: number, item: ItemResponse) {
    setEditingItemIdx(idx);
    setOverrideCategoryId(item.category_id ?? "");
    setOverrideError(null);
    setOverrideNotice(null);
    void ensureEligibleCategories();
  }

  async function handleSaveItemOverride(item: ItemResponse) {
    if (savingOverride()) {
      return;
    }
    const catId = overrideCategoryId().trim();
    const selected = eligibleCategoryMap().get(catId);
    if (!catId || !selected) {
      setOverrideError("Select a Monarch category before saving.");
      return;
    }
    setSavingOverride(true);
    setOverrideError(null);
    setOverrideNotice(null);
    try {
      const res = await upsertCacheOverride({
        item_name: item.name,
        category_id: selected.id,
        category_name: selected.name,
      });
      if (disposed) {
        return;
      }
      setEditingItemIdx(null);
      setOverrideNotice(
        `Saved user cache override for "${res.entry.item_name}" → ${res.entry.category_name}.`,
      );
    } catch (err) {
      if (disposed) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      setOverrideError(err instanceof Error ? err.message : String(err));
    } finally {
      if (!disposed) {
        setSavingOverride(false);
      }
    }
  }

  // Propagate 401 unauthorized from imperative undo/refresh actions to App's <Errored>.
  const authGuard = createMemo(() => {
    const err = authError();
    if (err) {
      throw err;
    }
    return null;
  });

  const orderResult = () => refreshedOrder() ?? initialOrder();
  const ledgerResult = () => refreshedLedgers() ?? initialLedgers();
  const snapshotResult = () => refreshedSnapshots() ?? initialSnapshots();

  const orderData = createMemo(() => {
    const res = orderResult();
    return res.kind === "ok" ? res.data : undefined;
  });
  const orderSplitSegments = createMemo<SplitBarSegment[]>(() =>
    (orderData()?.splits ?? []).map((s) => ({
      label: s.category_name || s.category_id,
      amount: s.amount,
      count: s.items?.length,
    })),
  );
  const receiptBalance = createMemo(() => {
    const o = orderData();
    return o ? computeReceiptBalance(o.order_total, o.transaction_amount) : undefined;
  });
  const orderNotFound = createMemo(() => {
    const res = orderResult();
    return res.kind === "not_found" ? res.message : undefined;
  });
  const orderUnavailable = createMemo(() => {
    const res = orderResult();
    return res.kind === "unavailable" ? res.message : undefined;
  });
  const orderError = createMemo(() => {
    const res = orderResult();
    return res.kind === "error" ? res.message : undefined;
  });

  const ledgerData = createMemo(() => {
    const res = ledgerResult();
    return res.kind === "ok" ? res.data : undefined;
  });
  const ledgerUnavailable = createMemo(() => {
    const res = ledgerResult();
    return res.kind === "unavailable" ? res.message : undefined;
  });
  const ledgerError = createMemo(() => {
    const res = ledgerResult();
    return res.kind === "error" || res.kind === "not_found" ? res.message : undefined;
  });

  const snapshotData = createMemo(() => {
    const res = snapshotResult();
    return res.kind === "ok" ? res.data : undefined;
  });
  const snapshotNotFound = createMemo(() => {
    const res = snapshotResult();
    return res.kind === "not_found" ? res.message : undefined;
  });
  const snapshotUnavailable = createMemo(() => {
    const res = snapshotResult();
    return res.kind === "unavailable" ? res.message : undefined;
  });
  const snapshotError = createMemo(() => {
    const res = snapshotResult();
    return res.kind === "error" ? res.message : undefined;
  });

  async function refreshAfterUndo(targetOrderId: string) {
    const seq = ++refreshSeq;
    const [nextOrder, nextLedgers, nextSnapshots] = await Promise.allSettled([
      fetchSafe(() => getOrder(targetOrderId)),
      fetchSafe(() => getOrderLedgers(targetOrderId)),
      fetchSafe(() => getUndoSnapshots(targetOrderId)),
    ]);
    if (disposed || seq !== refreshSeq) {
      return;
    }
    for (const outcome of [nextOrder, nextLedgers, nextSnapshots]) {
      if (outcome.status === "rejected" && isUnauthorizedError(outcome.reason)) {
        setAuthError(outcome.reason);
        return;
      }
    }
    if (nextOrder.status === "fulfilled") {
      if (nextOrder.value.kind === "ok" || !orderData()) {
        setRefreshedOrder(nextOrder.value);
        setOrderRefreshError(null);
      } else {
        setOrderRefreshError(nextOrder.value);
      }
    }
    if (nextLedgers.status === "fulfilled") {
      setRefreshedLedgers(nextLedgers.value);
    }
    if (nextSnapshots.status === "fulfilled") {
      setRefreshedSnapshots(nextSnapshots.value);
    }
  }

  async function handlePreviewUndo() {
    if (undoBusy() !== null) {
      return;
    }
    const targetOrderId = orderId();
    const seq = ++undoSeq;
    setUndoBusy("preview");
    setUndoError(null);
    setConfirmingUndo(false);
    setUndoResult(null);
    try {
      const plan = await getUndoPlan(targetOrderId);
      if (disposed || seq !== undoSeq) {
        return;
      }
      setUndoPlan(plan);
    } catch (err) {
      if (disposed || seq !== undoSeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      const mapped = mapUndoError(err);
      setUndoError(mapped.message);
      if (mapped.clearPlan) {
        setUndoPlan(null);
      }
      if (mapped.refreshState) {
        void refreshAfterUndo(targetOrderId);
      }
    } finally {
      if (!disposed && seq === undoSeq) {
        setUndoBusy(null);
      }
    }
  }

  async function handleConfirmUndo() {
    if (undoBusy() !== null || undoPlan() === null) {
      return;
    }
    const targetOrderId = orderId();
    const seq = ++undoSeq;
    setUndoBusy("apply");
    setUndoError(null);
    try {
      const res = await applyUndo(targetOrderId, false);
      if (disposed || seq !== undoSeq) {
        return;
      }
      setUndoResult(res);
      setUndoPlan(null);
      setConfirmingUndo(false);
      void refreshAfterUndo(targetOrderId);
    } catch (err) {
      if (disposed || seq !== undoSeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      const mapped = mapUndoError(err);
      setUndoError(mapped.message);
      setConfirmingUndo(false);
      if (mapped.clearPlan) {
        setUndoPlan(null);
      }
      if (mapped.refreshState) {
        void refreshAfterUndo(targetOrderId);
      }
    } finally {
      if (!disposed && seq === undoSeq) {
        setUndoBusy(null);
      }
    }
  }

  return (
    <div class="orders-stack">
      {authGuard()}

      <Link href="/orders" class="back-link">
        ← Back to Orders
      </Link>

      <Show when={orderNotFound()}>
        {(msg) => (
          <section class="not-found" aria-labelledby="order-missing-heading">
            <h2 id="order-missing-heading">Order not found</h2>
            <p class="empty-state">
              Could not find order <code class="mono">{orderId()}</code> ({msg()}).
            </p>
            <Link href="/orders" class="btn-secondary">
              Back to Orders
            </Link>
          </section>
        )}
      </Show>

      <Show when={orderUnavailable()}>
        {(msg) => (
          <p role="status" class="notice-banner">
            Order details unavailable: {msg()}
          </p>
        )}
      </Show>

      <Show when={orderError()}>
        {(msg) => (
          <p role="alert" class="error-banner">
            Could not load order: {msg()}
          </p>
        )}
      </Show>

      <Show when={orderRefreshError()}>
        {(err) => (
          <p
            role={err().kind === "unavailable" ? "status" : "alert"}
            class={err().kind === "unavailable" ? "notice-banner" : "error-banner"}
          >
            Could not refresh order details: {err().message}
          </p>
        )}
      </Show>

      <Show when={orderData()}>
        {(o) => (
          <>
            <header class="page-masthead detail-masthead">
              <div class="page-masthead-copy">
                <p class="page-kicker">Receipt Folio</p>
                <div class="page-title-row detail-title-row">
                  <ProviderMark provider={o().provider} size="lg" />
                  <h2 class="mono">{o().order_id}</h2>
                  <StatusBadge tone="muted" variant="inline" showIcon={false}>
                    {o().provider}
                  </StatusBadge>
                  <StatusBadge tone={badgeClassToTone(orderStatusClass(o().status))}>
                    {o().status}
                  </StatusBadge>
                  <Show when={o().dry_run}>
                    <StatusBadge tone="muted" variant="inline">
                      dry-run
                    </StatusBadge>
                  </Show>
                </div>
              </div>
            </header>

            <Show when={o().error_message}>
              {(msg) => (
                <p role="alert" class="error-banner">
                  {msg()}
                </p>
              )}
            </Show>

            <section class="receipt-hero-folio" aria-labelledby="order-meta-heading">
              <div class="receipt-tally">
                <div class="receipt-equation">
                  <div class="receipt-term">
                    <span class="receipt-term-label">Subtotal</span>
                    <span class="receipt-term-value tabular">
                      {formatCurrency(o().order_subtotal)}
                    </span>
                  </div>
                  <span class="receipt-op" aria-hidden="true">
                    +
                  </span>
                  <div class="receipt-term">
                    <span class="receipt-term-label">Tax</span>
                    <span class="receipt-term-value tabular">{formatCurrency(o().order_tax)}</span>
                  </div>
                  <Show when={(o().order_tip ?? 0) > 0}>
                    <span class="receipt-op" aria-hidden="true">
                      +
                    </span>
                    <div class="receipt-term">
                      <span class="receipt-term-label">Tip</span>
                      <span class="receipt-term-value tabular">
                        {formatCurrency(o().order_tip ?? 0)}
                      </span>
                    </div>
                  </Show>
                  <span class="receipt-op" aria-hidden="true">
                    =
                  </span>
                  <div class="receipt-term">
                    <span class="receipt-term-label">Order total</span>
                    <span class="receipt-total-value tabular">
                      {formatCurrency(o().order_total)}
                    </span>
                  </div>
                </div>

                <div class="receipt-monarch-tally">
                  <div class="receipt-term">
                    <span class="receipt-term-label">Monarch transaction</span>
                    <span class="receipt-term-value tabular">
                      {formatCurrency(o().transaction_amount)}
                    </span>
                  </div>
                  <Show when={receiptBalance()}>
                    {(bal) => (
                      <StatusBadge
                        tone={bal().balanced ? "ok" : "warn"}
                        variant={bal().balanced ? "inline" : "pill"}
                      >
                        {bal().balanced ? "Balanced" : `Delta ${formatCurrency(bal().delta)}`}
                      </StatusBadge>
                    )}
                  </Show>
                </div>
              </div>

              <Show when={(o().splits?.length ?? 0) > 0}>
                <div class="receipt-hero-allocation">
                  <div class="receipt-allocation-head">
                    <h3 id="receipt-allocation-heading">Category allocation</h3>
                    <span class="meta-label tabular">
                      {o().splits?.length ?? 0}{" "}
                      {(o().splits?.length ?? 0) === 1 ? "split" : "splits"} ·{" "}
                      {formatCurrency(o().order_total)}
                    </span>
                  </div>
                  <SplitBar
                    segments={orderSplitSegments()}
                    selectedCategory={selectedCategory()}
                    onSelectCategory={(cat) => setSelectedCategory(cat)}
                    label={`Category split allocation for ${o().order_id}`}
                  />
                </div>
              </Show>
            </section>

            <div class="order-folio-grid">
              <div class="order-folio-main">
                <section class="detail-section" aria-labelledby="order-items-heading">
                  <div class="order-items-head">
                    <h3 id="order-items-heading">Items ({o().items?.length ?? 0})</h3>
                    <Show when={selectedCategory()}>
                      {(cat) => (
                        <div class="order-category-filter-chip" role="status">
                          <span>
                            Showing: <strong>{cat()}</strong>
                          </span>
                          <span aria-hidden="true">·</span>
                          <button
                            type="button"
                            class="order-filter-clear-btn"
                            onClick={() => setSelectedCategory(null)}
                          >
                            Clear
                          </button>
                        </div>
                      )}
                    </Show>
                  </div>
                  <Show when={overrideNotice()}>
                    {(msg) => (
                      <p role="status" class="ok-banner">
                        {msg()}
                      </p>
                    )}
                  </Show>
                  <Show when={overrideError()}>
                    {(msg) => (
                      <p role="alert" class="error-banner">
                        {msg()}
                      </p>
                    )}
                  </Show>
                  <Show when={categoriesError()}>
                    {(msg) => (
                      <div role="alert" class="error-banner error-panel">
                        <p>Could not load Monarch categories: {msg()}</p>
                        <button
                          type="button"
                          class="btn-secondary orders-btn-compact"
                          disabled={categoriesLoading()}
                          onClick={() => void ensureEligibleCategories()}
                        >
                          Retry categories
                        </button>
                      </div>
                    )}
                  </Show>
                  <Show
                    when={(o().items?.length ?? 0) > 0}
                    fallback={<p class="empty-state">No items recorded.</p>}
                  >
                    <ScrollRegion label="Order items table">
                      <table class="runs-table order-items-table">
                        <thead>
                          <tr>
                            <th scope="col">Item</th>
                            <th scope="col" class="num">
                              Qty
                            </th>
                            <th scope="col" class="num">
                              Unit price
                            </th>
                            <th scope="col" class="num">
                              Total
                            </th>
                            <th scope="col">Category</th>
                            <th scope="col">Source</th>
                            <th scope="col" class="num">
                              Confidence
                            </th>
                            <th scope="col">Flags</th>
                            <Show when={o().dry_run}>
                              <th scope="col">Cache override</th>
                            </Show>
                          </tr>
                        </thead>
                        <tbody>
                          <For each={o().items ?? []}>
                            {(item, idx) => {
                              const itemCatKey = normalizeCategoryKey(item.category);
                              const itemCatIdKey = normalizeCategoryKey(item.category_id);
                              const isEditing = createMemo(() => editingItemIdx() === idx());
                              const rowMatchState = createMemo<"none" | "highlighted" | "dimmed">(
                                () => {
                                  const target = normalizedSelectedCategory();
                                  if (!target) {
                                    return "none";
                                  }
                                  return itemCatKey === target || itemCatIdKey === target
                                    ? "highlighted"
                                    : "dimmed";
                                },
                              );
                              return (
                                <tr
                                  class={{
                                    "order-item-row-highlighted": rowMatchState() === "highlighted",
                                    "order-item-row-dimmed": rowMatchState() === "dimmed",
                                  }}
                                >
                                  <td class="order-item-cell">
                                    <span class="order-item-name">{item.name}</span>
                                    <Show when={item.sku}>
                                      {(sku) => <code class="order-item-sku">{sku()}</code>}
                                    </Show>
                                  </td>
                                  <td class="num tabular">{item.quantity}</td>
                                  <td class="num tabular">{formatCurrency(item.unit_price)}</td>
                                  <td class="num tabular">{formatCurrency(item.total_price)}</td>
                                  <td>{item.category || item.category_id || "—"}</td>
                                  <td>
                                    {item.source || "—"}
                                    <Show when={item.cache_source}>
                                      {(cs) => <span class="cell-subtext">cache: {cs()}</span>}
                                    </Show>
                                  </td>
                                  <td class="num tabular">
                                    <ConfidencePill
                                      value={item.confidence}
                                      needsReview={item.needs_review}
                                    />
                                  </td>
                                  <td class="orders-cell-nowrap">
                                    <span class="cell-badges">
                                      <Show when={item.needs_review}>
                                        <StatusBadge tone="warn" variant="pill">
                                          Needs review
                                        </StatusBadge>
                                      </Show>
                                      <Show when={item.unmapped}>
                                        <StatusBadge tone="fail" variant="pill">
                                          Unmapped
                                        </StatusBadge>
                                      </Show>
                                      <Show when={!item.needs_review && !item.unmapped}>
                                        <span class="meta-label">—</span>
                                      </Show>
                                    </span>
                                  </td>
                                  <Show when={o().dry_run}>
                                    <td>
                                      <Show
                                        when={isEditing()}
                                        fallback={
                                          <button
                                            type="button"
                                            class="btn-secondary orders-btn-compact"
                                            aria-label={`Override category for ${item.name}`}
                                            disabled={savingOverride()}
                                            onClick={() => handleStartItemOverride(idx(), item)}
                                          >
                                            Override
                                          </button>
                                        }
                                      >
                                        <div class="orders-inline-override">
                                          <Show
                                            when={!categoriesLoading()}
                                            fallback={<span class="meta-label">Loading…</span>}
                                          >
                                            <select
                                              class="select"
                                              aria-label={`New category for ${item.name}`}
                                              value={overrideCategoryId()}
                                              disabled={savingOverride()}
                                              onChange={(e) =>
                                                setOverrideCategoryId(e.currentTarget.value)
                                              }
                                            >
                                              <option value="">Select category…</option>
                                              <For each={eligibleCategories() ?? []}>
                                                {(cat) => (
                                                  <option value={cat.id}>{cat.name}</option>
                                                )}
                                              </For>
                                            </select>
                                            <button
                                              type="button"
                                              class="btn-primary orders-btn-compact"
                                              disabled={
                                                savingOverride() ||
                                                !eligibleCategoryMap().has(
                                                  overrideCategoryId().trim(),
                                                )
                                              }
                                              onClick={() => void handleSaveItemOverride(item)}
                                            >
                                              {savingOverride() ? "Saving…" : "Save"}
                                            </button>
                                          </Show>
                                          <button
                                            type="button"
                                            class="btn-secondary orders-btn-compact"
                                            disabled={savingOverride()}
                                            onClick={() => setEditingItemIdx(null)}
                                          >
                                            Cancel
                                          </button>
                                        </div>
                                      </Show>
                                    </td>
                                  </Show>
                                </tr>
                              );
                            }}
                          </For>
                        </tbody>
                      </table>
                    </ScrollRegion>
                  </Show>
                </section>

                <Show when={o().multi_delivery_data?.is_multi_delivery}>
                  <section class="card md-card" aria-label="Multi-delivery consolidation">
                    <div class="cell-badges">
                      <strong>Multi-delivery consolidation</strong>
                      <StatusBadge tone="muted" variant="inline">
                        {o().multi_delivery_data?.charge_count ?? 0} charges
                      </StatusBadge>
                      <Show when={o().multi_delivery_data?.unfinished_merge}>
                        <StatusBadge tone="warn" variant="pill">
                          Unfinished merge
                        </StatusBadge>
                      </Show>
                    </div>
                    <Show
                      when={
                        (o().multi_delivery_data?.original_transaction_ids?.length ?? 0) > 0 ||
                        Boolean(o().multi_delivery_data?.consolidated_transaction_id)
                      }
                    >
                      <section class="md-flow-strip" aria-label="Multi-delivery transaction flow">
                        <For each={o().multi_delivery_data?.original_transaction_ids ?? []}>
                          {(origId, idx) => {
                            const amt = () => o().multi_delivery_data?.charge_amounts?.[idx()];
                            return (
                              <>
                                <Show when={idx() > 0}>
                                  <span class="md-flow-op" aria-hidden="true">
                                    +
                                  </span>
                                </Show>
                                <span class="md-flow-node">
                                  <code class="mono">{origId}</code>
                                  <Show when={amt() !== undefined}>
                                    <span class="md-flow-amt tabular">
                                      ({formatCurrency(amt() ?? 0)})
                                    </span>
                                  </Show>
                                </span>
                              </>
                            );
                          }}
                        </For>
                        <Show when={o().multi_delivery_data?.consolidated_transaction_id}>
                          {(txnId) => (
                            <>
                              <Show
                                when={
                                  (o().multi_delivery_data?.original_transaction_ids?.length ?? 0) >
                                  0
                                }
                              >
                                <span class="md-flow-arrow" aria-hidden="true">
                                  →
                                </span>
                              </Show>
                              <span class="md-flow-node-merged">
                                <span>Merged</span>
                                <code class="mono">{txnId()}</code>
                                <Show when={o().multi_delivery_data?.merged_total !== undefined}>
                                  <span class="tabular">
                                    ({formatCurrency(o().multi_delivery_data?.merged_total ?? 0)})
                                  </span>
                                </Show>
                              </span>
                            </>
                          )}
                        </Show>
                      </section>
                    </Show>
                  </section>
                </Show>

                <section class="detail-section order-audit-section" aria-label="Order audit trail">
                  <div class="tabs" role="tablist" aria-label="Audit trail tabs">
                    <button
                      ref={(el) => {
                        auditTabRefs.set("txns", el);
                      }}
                      id="audit-tab-txns"
                      type="button"
                      role="tab"
                      class="tab"
                      aria-selected={auditTab() === "txns" ? "true" : "false"}
                      aria-controls="audit-panel-txns"
                      tabindex={auditTab() === "txns" ? 0 : -1}
                      onClick={() => setAuditTab("txns")}
                      onKeyDown={(e) => handleAuditTabKeyDown(e, 0)}
                    >
                      Monarch transactions ({o().transactions.length})
                    </button>
                    <button
                      ref={(el) => {
                        auditTabRefs.set("ledgers", el);
                      }}
                      id="audit-tab-ledgers"
                      type="button"
                      role="tab"
                      class="tab"
                      aria-selected={auditTab() === "ledgers" ? "true" : "false"}
                      aria-controls="audit-panel-ledgers"
                      tabindex={auditTab() === "ledgers" ? 0 : -1}
                      onClick={() => setAuditTab("ledgers")}
                      onKeyDown={(e) => handleAuditTabKeyDown(e, 1)}
                    >
                      <Loading fallback={<>Payment ledgers</>}>
                        Payment ledgers ({ledgerData()?.ledgers.length ?? 0})
                      </Loading>
                    </button>
                    <button
                      ref={(el) => {
                        auditTabRefs.set("attempts", el);
                      }}
                      id="audit-tab-attempts"
                      type="button"
                      role="tab"
                      class="tab"
                      aria-selected={auditTab() === "attempts" ? "true" : "false"}
                      aria-controls="audit-panel-attempts"
                      tabindex={auditTab() === "attempts" ? 0 : -1}
                      onClick={() => setAuditTab("attempts")}
                      onKeyDown={(e) => handleAuditTabKeyDown(e, 2)}
                    >
                      Attempts ({o().attempts.length})
                    </button>
                  </div>

                  <div
                    id="audit-panel-txns"
                    role="tabpanel"
                    aria-labelledby="audit-tab-txns"
                    class="audit-tabpanel"
                    hidden={auditTab() !== "txns"}
                  >
                    <Show
                      when={o().transactions.length > 0}
                      fallback={<p class="empty-state">No Monarch transaction links recorded.</p>}
                    >
                      <ScrollRegion label="Monarch transactions table">
                        <table class="runs-table order-txns-table">
                          <thead>
                            <tr>
                              <th scope="col">Transaction ID</th>
                              <th scope="col">Role</th>
                              <th scope="col" class="num">
                                Amount
                              </th>
                              <th scope="col">Category</th>
                              <th scope="col">Observed</th>
                              <th scope="col">State</th>
                            </tr>
                          </thead>
                          <tbody>
                            <For each={o().transactions}>
                              {(txn) => (
                                <tr>
                                  <td class="mono order-txn-id-cell">
                                    {txn.transaction_id}
                                    <Show when={txn.notes}>
                                      {(notes) => <span class="cell-subtext">{notes()}</span>}
                                    </Show>
                                  </td>
                                  <td class="orders-cell-nowrap">{txn.role}</td>
                                  <td class="num tabular">{formatCurrency(txn.amount)}</td>
                                  <td>{txn.category_name || txn.category_id || "—"}</td>
                                  <td class="tabular order-ts-cell">
                                    {txn.observed_at ? formatTimestamp(txn.observed_at) : "—"}
                                  </td>
                                  <td class="order-state-cell">
                                    <Show
                                      when={txn.superseded_at}
                                      fallback={<StatusBadge tone="ok">Active</StatusBadge>}
                                    >
                                      {(ts) => (
                                        <>
                                          <StatusBadge tone="muted">Superseded</StatusBadge>
                                          <span class="cell-subtext tabular">
                                            {formatTimestamp(ts())}
                                          </span>
                                        </>
                                      )}
                                    </Show>
                                  </td>
                                </tr>
                              )}
                            </For>
                          </tbody>
                        </table>
                      </ScrollRegion>
                    </Show>
                  </div>

                  <div
                    id="audit-panel-ledgers"
                    role="tabpanel"
                    aria-labelledby="audit-tab-ledgers"
                    class="audit-tabpanel"
                    hidden={auditTab() !== "ledgers"}
                  >
                    <Loading
                      fallback={<LoadingSkeleton compact label="Loading ledgers…" rows={2} />}
                    >
                      <Show when={ledgerUnavailable()}>
                        {(msg) => (
                          <p role="status" class="notice-banner">
                            Ledger history unavailable: {msg()}
                          </p>
                        )}
                      </Show>
                      <Show when={ledgerError()}>
                        {(msg) => (
                          <p role="alert" class="error-banner">
                            Could not load ledger history: {msg()}
                          </p>
                        )}
                      </Show>
                      <Show when={ledgerData()}>
                        {(data) => (
                          <Show
                            when={data().ledgers.length > 0}
                            fallback={
                              <p class="empty-state">No payment ledgers recorded for this order.</p>
                            }
                          >
                            <div class="ledger-list">
                              <For each={data().ledgers}>
                                {(ledger) => (
                                  <div class="card ledger-card">
                                    <div class="ledger-card-body">
                                      <div class="ledger-card-head">
                                        <span class="cell-badges">
                                          <strong>Version {ledger.ledger_version}</strong>
                                          <StatusBadge tone="muted">
                                            {ledger.ledger_state}
                                          </StatusBadge>
                                          <StatusBadge tone={ledger.is_valid ? "ok" : "fail"}>
                                            {ledger.is_valid ? "Valid" : "Invalid"}
                                          </StatusBadge>
                                          <Show when={ledger.has_refunds}>
                                            <StatusBadge tone="warn">Has refunds</StatusBadge>
                                          </Show>
                                        </span>
                                        <span class="tabular">
                                          {formatCurrency(ledger.total_charged)}
                                        </span>
                                      </div>
                                      <div class="ledger-meta">
                                        <span>Fetched: {formatTimestamp(ledger.fetched_at)}</span>
                                        <span class="tabular">
                                          {ledger.charge_count} charge
                                          {ledger.charge_count === 1 ? "" : "s"}
                                        </span>
                                        <Show when={ledger.payment_method_types}>
                                          {(pm) => <span>Methods: {pm()}</span>}
                                        </Show>
                                        <Show when={ledger.sync_run_id !== undefined}>
                                          <span>Run #{ledger.sync_run_id}</span>
                                        </Show>
                                      </div>
                                      <Show when={ledger.validation_notes}>
                                        {(notes) => <p class="cell-subtext">{notes()}</p>}
                                      </Show>
                                    </div>
                                    <Show when={(ledger.charges?.length ?? 0) > 0}>
                                      <ScrollRegion
                                        label={`Payment charges version ${ledger.ledger_version}`}
                                      >
                                        <table class="runs-table">
                                          <thead>
                                            <tr>
                                              <th scope="col" class="num">
                                                Seq
                                              </th>
                                              <th scope="col">Charged at</th>
                                              <th scope="col">Type</th>
                                              <th scope="col" class="num">
                                                Amount
                                              </th>
                                              <th scope="col">Payment method</th>
                                              <th scope="col">Card</th>
                                            </tr>
                                          </thead>
                                          <tbody>
                                            <For each={ledger.charges ?? []}>
                                              {(charge) => (
                                                <tr>
                                                  <td class="num tabular">
                                                    {charge.charge_sequence}
                                                  </td>
                                                  <td class="tabular order-ts-cell">
                                                    {charge.charged_at
                                                      ? formatTimestamp(charge.charged_at)
                                                      : "—"}
                                                  </td>
                                                  <td class="orders-cell-nowrap">
                                                    {charge.charge_type}
                                                  </td>
                                                  <td class="num tabular">
                                                    {formatCurrency(charge.charge_amount)}
                                                  </td>
                                                  <td>{charge.payment_method || "—"}</td>
                                                  <td class="orders-cell-nowrap">
                                                    {charge.card_type || charge.card_last_four
                                                      ? `${charge.card_type ?? "Card"}${charge.card_last_four ? ` •••• ${charge.card_last_four}` : ""}`
                                                      : "—"}
                                                  </td>
                                                </tr>
                                              )}
                                            </For>
                                          </tbody>
                                        </table>
                                      </ScrollRegion>
                                    </Show>
                                  </div>
                                )}
                              </For>
                            </div>
                          </Show>
                        )}
                      </Show>
                    </Loading>
                  </div>

                  <div
                    id="audit-panel-attempts"
                    role="tabpanel"
                    aria-labelledby="audit-tab-attempts"
                    class="audit-tabpanel"
                    hidden={auditTab() !== "attempts"}
                  >
                    <Show
                      when={o().attempts.length > 0}
                      fallback={<p class="empty-state">No processing attempts recorded.</p>}
                    >
                      <ScrollRegion label="Processing attempts table">
                        <table class="runs-table">
                          <thead>
                            <tr>
                              <th scope="col">Attempt</th>
                              <th scope="col">Run</th>
                              <th scope="col">Timestamp</th>
                              <th scope="col">Status</th>
                              <th scope="col" class="num">
                                Total
                              </th>
                              <th scope="col">Transaction</th>
                              <th scope="col">Error</th>
                            </tr>
                          </thead>
                          <tbody>
                            <For each={o().attempts}>
                              {(attempt) => (
                                <tr>
                                  <td class="tabular orders-cell-nowrap">#{attempt.id}</td>
                                  <td class="tabular orders-cell-nowrap">
                                    {attempt.run_id ?? "—"}
                                  </td>
                                  <td class="tabular order-ts-cell">
                                    {formatTimestamp(attempt.created_at || attempt.processed_at)}
                                  </td>
                                  <td class="orders-cell-nowrap">
                                    <span class="cell-badges">
                                      <StatusBadge
                                        tone={badgeClassToTone(orderStatusClass(attempt.status))}
                                      >
                                        {attempt.status}
                                      </StatusBadge>
                                      <Show when={attempt.dry_run}>
                                        <StatusBadge tone="muted">dry-run</StatusBadge>
                                      </Show>
                                    </span>
                                  </td>
                                  <td class="num tabular">{formatCurrency(attempt.order_total)}</td>
                                  <td class="mono order-txn-id-cell">
                                    {attempt.transaction_id || "—"}
                                  </td>
                                  <td>{attempt.error_message || "—"}</td>
                                </tr>
                              )}
                            </For>
                          </tbody>
                        </table>
                      </ScrollRegion>
                    </Show>
                  </div>
                </section>
              </div>

              <aside class="order-folio-rail" aria-label="Order metadata and undo workbench">
                <section class="card order-rail-card" aria-labelledby="order-meta-heading">
                  <h3 id="order-meta-heading">Order summary</h3>
                  <dl class="meta-grid-compact">
                    <div class="meta-item">
                      <dt>Order date</dt>
                      <dd class="tabular">{o().order_date}</dd>
                    </div>
                    <div class="meta-item">
                      <dt>Processed at</dt>
                      <dd class="tabular">
                        <time datetime={o().processed_at}>{formatTimestamp(o().processed_at)}</time>
                      </dd>
                    </div>
                    <div class="meta-item">
                      <dt>Items / Splits</dt>
                      <dd class="tabular">
                        {o().item_count} / {o().split_count}
                      </dd>
                    </div>
                    <div class="meta-item">
                      <dt>Category</dt>
                      <dd>{o().category_name || o().category_id || "—"}</dd>
                    </div>
                    <div class="meta-item meta-span-full">
                      <dt>Primary transaction</dt>
                      <dd class="mono">{o().transaction_id || "—"}</dd>
                    </div>
                    <Show when={o().monarch_notes}>
                      {(notes) => (
                        <div class="meta-item meta-span-full">
                          <dt>Monarch notes</dt>
                          <dd>{notes()}</dd>
                        </div>
                      )}
                    </Show>
                  </dl>
                </section>

                <section class="card order-rail-card" aria-labelledby="order-splits-heading">
                  <h3 id="order-splits-heading">Splits ({o().splits?.length ?? 0})</h3>
                  <Show
                    when={(o().splits?.length ?? 0) > 0}
                    fallback={<p class="empty-state">No splits recorded.</p>}
                  >
                    <ul class="order-splits-list">
                      <For each={o().splits ?? []}>
                        {(split) => {
                          const label = () => split.category_name || split.category_id;
                          const isSelected = createMemo(() => selectedCategory() === label());
                          return (
                            <li class="order-split-row">
                              <button
                                type="button"
                                class={[
                                  "order-split-btn",
                                  { "order-split-btn-active": isSelected() },
                                ]}
                                aria-pressed={isSelected() ? "true" : "false"}
                                onClick={() => toggleCategoryFilter(label())}
                              >
                                <div class="order-split-row-main">
                                  <span class="order-split-cat">{label()}</span>
                                  <span class="order-split-amt tabular">
                                    {formatCurrency(split.amount)}
                                  </span>
                                </div>
                                <div class="order-split-row-sub">
                                  <span class="meta-label tabular">
                                    {split.items?.length ?? 0}{" "}
                                    {(split.items?.length ?? 0) === 1 ? "item" : "items"}
                                  </span>
                                  <Show when={split.notes}>
                                    {(notes) => <span class="meta-label">{notes()}</span>}
                                  </Show>
                                </div>
                              </button>
                            </li>
                          );
                        }}
                      </For>
                    </ul>
                  </Show>
                </section>

                <section class="card undo-workbench" aria-labelledby="undo-workbench-heading">
                  <div class="undo-head">
                    <div>
                      <h3 id="undo-workbench-heading">Two-step Undo Workbench</h3>
                      <span class="meta-label">
                        Offline snapshots load on mount. Live Monarch access only runs when you
                        click Preview Undo or Confirm Undo.
                      </span>
                    </div>
                  </div>

                  <Show when={undoResult()}>
                    {(res) => (
                      <div role="status" class="ok-banner">
                        <p>
                          Undo applied for <code class="mono">{res().order_id}</code>: restored{" "}
                          {res().transactions_restored} transaction
                          {res().transactions_restored === 1 ? "" : "s"}, unsplit{" "}
                          {res().transactions_unsplit}
                          {res().local_state_reset ? ", local state reset." : "."}
                        </p>
                        <Show when={(res().warnings?.length ?? 0) > 0}>
                          <ul class="warning-list">
                            <For each={res().warnings ?? []}>{(w) => <li>{w}</li>}</For>
                          </ul>
                        </Show>
                      </div>
                    )}
                  </Show>

                  <Show when={undoError()}>
                    {(msg) => (
                      <p role="alert" class="error-banner">
                        {msg()}
                      </p>
                    )}
                  </Show>

                  <Loading
                    fallback={
                      <LoadingSkeleton compact label="Loading offline snapshots…" rows={2} />
                    }
                  >
                    <Show when={snapshotUnavailable()}>
                      {(msg) => (
                        <p role="status" class="notice-banner">
                          Undo snapshots unavailable: {msg()}
                        </p>
                      )}
                    </Show>
                    <Show when={snapshotNotFound()}>
                      {(msg) => (
                        <p role="status" class="notice-banner">
                          No undo snapshot record found: {msg()}
                        </p>
                      )}
                    </Show>
                    <Show when={snapshotError()}>
                      {(msg) => (
                        <p role="alert" class="error-banner">
                          Could not load undo snapshots: {msg()}
                        </p>
                      )}
                    </Show>
                    <Show when={snapshotData()}>
                      {(s) => (
                        <>
                          <div class="cell-badges">
                            <StatusBadge
                              tone={s().revertible ? "ok" : "muted"}
                              variant={s().revertible ? "inline" : "pill"}
                            >
                              {s().revertible ? "Revertible" : "Not revertible"}
                            </StatusBadge>
                            <StatusBadge tone={s().has_snapshots ? "ok" : "warn"}>
                              {s().has_snapshots
                                ? `${s().snapshots.length} snapshot${s().snapshots.length === 1 ? "" : "s"}`
                                : "No snapshots"}
                            </StatusBadge>
                            <span class="meta-label">Status: {s().status}</span>
                            <Show
                              when={s().snapshot_order_id && s().snapshot_order_id !== s().order_id}
                            >
                              <span class="meta-label">
                                Snapshot owner: <code class="mono">{s().snapshot_order_id}</code>
                              </span>
                            </Show>
                          </div>

                          <Show when={(s().related_order_ids?.length ?? 0) > 0}>
                            <div class="related-links">
                              <span class="meta-label">Related orders:</span>
                              <For each={s().related_order_ids ?? []}>
                                {(relId) => (
                                  <Link href={orderHref(relId)} class="order-link mono">
                                    {relId}
                                  </Link>
                                )}
                              </For>
                            </div>
                          </Show>

                          <Show when={s().snapshots.length > 0}>
                            <ul class="undo-snapshot-list" aria-label="Undo snapshots">
                              <For each={s().snapshots}>
                                {(item) => (
                                  <li class="undo-snapshot-item">
                                    <div class="undo-snapshot-top">
                                      <code class="mono">{item.transaction_id}</code>
                                      <span class="tabular undo-snapshot-amt">
                                        {formatCurrency(item.original_amount)}
                                      </span>
                                    </div>
                                    <dl class="undo-snapshot-meta">
                                      <div>
                                        <dt>Role</dt>
                                        <dd>{item.role}</dd>
                                      </div>
                                      <div>
                                        <dt>Date</dt>
                                        <dd class="tabular">{item.original_date || "—"}</dd>
                                      </div>
                                      <div>
                                        <dt>Merchant</dt>
                                        <dd>{item.original_merchant_name || "—"}</dd>
                                      </div>
                                      <div>
                                        <dt>Category</dt>
                                        <dd>
                                          {item.original_category_name ||
                                            item.original_category_id ||
                                            "—"}
                                        </dd>
                                      </div>
                                      <div class="meta-span-full">
                                        <dt>Captured</dt>
                                        <dd class="tabular">{formatTimestamp(item.captured_at)}</dd>
                                      </div>
                                    </dl>
                                    <Show
                                      when={
                                        item.was_split ||
                                        item.was_consolidated ||
                                        item.owner_modified ||
                                        item.original_needs_review
                                      }
                                    >
                                      <div class="cell-badges">
                                        <Show when={item.was_split}>
                                          <StatusBadge tone="muted">was split</StatusBadge>
                                        </Show>
                                        <Show when={item.was_consolidated}>
                                          <StatusBadge tone="warn">consolidated</StatusBadge>
                                        </Show>
                                        <Show when={item.owner_modified}>
                                          <StatusBadge tone="muted">owner modified</StatusBadge>
                                        </Show>
                                        <Show when={item.original_needs_review}>
                                          <StatusBadge tone="warn">needs review</StatusBadge>
                                        </Show>
                                      </div>
                                    </Show>
                                  </li>
                                )}
                              </For>
                            </ul>
                          </Show>

                          <Show when={!s().revertible && !undoResult()}>
                            <p class="meta-label">
                              This order cannot be reverted (status: {s().status}).
                            </p>
                          </Show>

                          <div class="undo-actions">
                            <button
                              type="button"
                              class="btn-primary"
                              disabled={
                                !s().revertible || undoBusy() !== null || undoResult() !== null
                              }
                              onClick={() => void handlePreviewUndo()}
                            >
                              {undoBusy() === "preview" ? "Previewing…" : "Preview Undo"}
                            </button>
                            <Show when={undoPlan() !== null && !confirmingUndo()}>
                              <button
                                type="button"
                                class="btn-danger"
                                disabled={undoBusy() !== null}
                                onClick={() => setConfirmingUndo(true)}
                              >
                                Apply Undo
                              </button>
                            </Show>
                          </div>
                        </>
                      )}
                    </Show>
                  </Loading>

                  <Show when={undoPlan()}>
                    {(plan) => (
                      <div class="undo-plan">
                        <div class="cell-badges">
                          <strong>Undo preview</strong>
                          <span class="meta-label tabular">
                            {plan().actions.length} action
                            {plan().actions.length === 1 ? "" : "s"}
                          </span>
                        </div>

                        <Show when={(plan().warnings?.length ?? 0) > 0}>
                          <div role="status" class="warn-banner">
                            <ul class="warning-list">
                              <For each={plan().warnings ?? []}>{(w) => <li>{w}</li>}</For>
                            </ul>
                          </div>
                        </Show>

                        <Show
                          when={plan().actions.length > 0}
                          fallback={
                            <p class="empty-state">No Monarch transaction changes are planned.</p>
                          }
                        >
                          <For each={plan().actions}>
                            {(action) => (
                              <div class="undo-action-card">
                                <div class="undo-action-body">
                                  <div class="undo-action-head">
                                    <span class="cell-badges">
                                      <StatusBadge
                                        tone={badgeClassToTone(actionBadgeClass(action.kind))}
                                      >
                                        {formatActionKind(action.kind)}
                                      </StatusBadge>
                                      <span class="mono">{action.transaction_id}</span>
                                      <span class="meta-label">{action.role}</span>
                                    </span>
                                    <span class="tabular">
                                      {formatCurrency(action.amount)}
                                      {action.date ? ` · ${action.date}` : ""}
                                    </span>
                                  </div>
                                  <Show when={action.merchant_name}>
                                    {(name) => <span class="meta-label">Merchant: {name()}</span>}
                                  </Show>
                                  <Show when={action.target_transaction_id}>
                                    {(target) => (
                                      <span class="meta-label">
                                        Target txn: <code class="mono">{target()}</code>
                                      </span>
                                    )}
                                  </Show>
                                  <Show when={action.need_unsplit}>
                                    <span class="meta-label">
                                      Will unsplit ({action.current_split_count} current splits)
                                    </span>
                                  </Show>
                                  <Show when={(action.warnings?.length ?? 0) > 0}>
                                    <div role="status" class="warn-banner">
                                      <ul class="warning-list">
                                        <For each={action.warnings ?? []}>
                                          {(w) => <li>{w}</li>}
                                        </For>
                                      </ul>
                                    </div>
                                  </Show>
                                </div>
                                <Show when={action.changes.length > 0}>
                                  <ScrollRegion
                                    label={`Undo field changes for ${action.transaction_id}`}
                                  >
                                    <table class="runs-table">
                                      <thead>
                                        <tr>
                                          <th scope="col">Field</th>
                                          <th scope="col">Before</th>
                                          <th scope="col">After</th>
                                        </tr>
                                      </thead>
                                      <tbody>
                                        <For each={action.changes}>
                                          {(change) => (
                                            <tr>
                                              <td class="mono">{change.field}</td>
                                              <td>
                                                <span
                                                  class={[
                                                    "diff-before",
                                                    {
                                                      "diff-empty": change.before === "",
                                                    },
                                                  ]}
                                                >
                                                  {change.before === "" ? "(empty)" : change.before}
                                                </span>
                                              </td>
                                              <td>
                                                <span
                                                  class={[
                                                    "diff-after",
                                                    {
                                                      "diff-empty": change.after === "",
                                                    },
                                                  ]}
                                                >
                                                  {change.after === "" ? "(empty)" : change.after}
                                                </span>
                                              </td>
                                            </tr>
                                          )}
                                        </For>
                                      </tbody>
                                    </table>
                                  </ScrollRegion>
                                </Show>
                              </div>
                            )}
                          </For>
                        </Show>

                        <Show when={confirmingUndo()}>
                          <div class="inline-confirm" role="alertdialog" aria-label="Confirm undo">
                            <span>
                              Restore Monarch transaction(s) for{" "}
                              <code class="mono">{orderId()}</code> and reset local order state to{" "}
                              <strong>reverted</strong>?
                            </span>
                            <div class="inline-confirm-actions">
                              <button
                                type="button"
                                class="btn-danger"
                                disabled={undoBusy() !== null}
                                onClick={() => void handleConfirmUndo()}
                              >
                                {undoBusy() === "apply" ? "Applying…" : "Confirm Undo"}
                              </button>
                              <button
                                type="button"
                                class="btn-secondary"
                                disabled={undoBusy() !== null}
                                onClick={() => setConfirmingUndo(false)}
                              >
                                Cancel
                              </button>
                            </div>
                          </div>
                        </Show>
                      </div>
                    )}
                  </Show>
                </section>
              </aside>
            </div>
          </>
        )}
      </Show>
    </div>
  );
}
