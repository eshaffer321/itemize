import { createMemo, createSignal, For, onSettled, Show } from "solid-js";
import { ApiError, isUnauthorizedError } from "../../api";
import { EmptyLedgerState } from "../../components/EmptyLedgerState";
import { ProviderMark } from "../../components/ProviderMark";
import { ScrollRegion } from "../../components/ScrollRegion";
import { badgeClassToTone, StatusBadge } from "../../components/StatusBadge";
import { formatCurrency, formatTimestamp } from "../../format";
import { onEscapeKey } from "../../keyboard";
import { Link } from "../../router";
import { routes } from "../../routes";
import {
  ErrCodeUnmatchedNotOpen,
  type SuggestedRetryResponse,
  type UnmatchedListResponse,
  type UnmatchedOrderResponse,
} from "../../types.generated";
import {
  clearUnmatched,
  dismissUnmatched,
  type ListUnmatchedParams,
  listUnmatched,
  type UnmatchedStateFilter,
} from "./api";
import "./unmatched.css";

const KNOWN_PROVIDERS = ["walmart", "costco", "amazon", "target", "homedepot"] as const;
const STALE_CLEAR_DAYS = 5;

type LoadResult =
  | { kind: "ok"; data: UnmatchedListResponse }
  | { kind: "unavailable"; message: string }
  | { kind: "error"; message: string };

type ClearMode = "stale" | "all";

interface FilterSnapshot {
  state: UnmatchedStateFilter;
  provider: string;
  stale: boolean;
  all: boolean;
}

const DEFAULT_FILTERS: FilterSnapshot = {
  state: "open",
  provider: "",
  stale: false,
  all: false,
};

function isAbortError(err: unknown): boolean {
  return (
    (err instanceof DOMException && err.name === "AbortError") ||
    (err instanceof Error && err.name === "AbortError")
  );
}

function toListParams(filters: FilterSnapshot): ListUnmatchedParams {
  const params: ListUnmatchedParams = {};
  const provider = filters.provider.trim();
  if (provider) {
    params.provider = provider;
  }
  if (filters.all) {
    params.all = true;
    return params;
  }
  if (filters.state !== "open") {
    params.state = filters.state;
    return params;
  }
  if (filters.stale) {
    params.stale = true;
  }
  return params;
}

function orderStatusClass(status: string): string {
  switch (status) {
    case "stale":
      return "badge-fail";
    case "pending":
      return "badge-warn";
    case "resolved":
      return "badge-ok";
    default:
      return "badge-muted";
  }
}

function orderStatusLabel(status: string): string {
  switch (status) {
    case "stale":
      return "Stale";
    case "pending":
      return "Pending";
    case "dismissed":
      return "Dismissed";
    case "resolved":
      return "Resolved";
    default:
      return status;
  }
}

function retryTargetLabel(retry: SuggestedRetryResponse): string {
  return retry.account ? `${retry.provider}:${retry.account}` : retry.provider;
}

function syncRetryHref(retry: SuggestedRetryResponse): string {
  const params = new URLSearchParams();
  params.set("provider", retry.provider);
  if (retry.account) {
    params.set("account", retry.account);
  }
  params.set("days", String(retry.lookback_days));
  return `/sync?${params.toString()}`;
}

function formatDiagnostics(diagnostics: unknown): string {
  try {
    return JSON.stringify(diagnostics, null, 2);
  } catch {
    return String(diagnostics);
  }
}

export function UnmatchedView() {
  const [committedFilters, setCommittedFilters] = createSignal<FilterSnapshot>(DEFAULT_FILTERS);
  const [controlFilters, setControlFilters] = createSignal<FilterSnapshot>(DEFAULT_FILTERS);
  const [providerDraft, setProviderDraft] = createSignal("");

  const [overrideResult, setOverrideResult] = createSignal<LoadResult | null>(null);
  const [refreshing, setRefreshing] = createSignal(false);
  const [actionError, setActionError] = createSignal<string | null>(null);
  const [actionNotice, setActionNotice] = createSignal<string | null>(null);
  const [authError, setAuthError] = createSignal<ApiError | null>(null);

  const [expandedIds, setExpandedIds] = createSignal<ReadonlySet<string>>(new Set());
  const [dismissingOrderId, setDismissingOrderId] = createSignal<string | null>(null);
  const [dismissReason, setDismissReason] = createSignal("");
  const [dismissSubmitting, setDismissSubmitting] = createSignal(false);

  const [clearMode, setClearMode] = createSignal<ClearMode | null>(null);
  const [clearProvider, setClearProvider] = createSignal<string | undefined>(undefined);
  const [clearReason, setClearReason] = createSignal("");
  const [clearSubmitting, setClearSubmitting] = createSignal(false);

  let disposed = false;
  let requestSeq = 0;
  let activeController: AbortController | undefined;

  // Evaluated lazily inside UnmatchedView to avoid reading routes before routes.ts finishes initializing.
  const hasSyncRoute = () => routes.some((r) => r.path === "/sync");
  const submitting = () => clearSubmitting() || dismissSubmitting();
  const mutationBlocked = () => refreshing() || submitting();

  async function loadInitial(): Promise<LoadResult> {
    const seq = ++requestSeq;
    const controller = new AbortController();
    activeController = controller;
    try {
      const data = await listUnmatched({}, controller.signal);
      return { kind: "ok", data };
    } catch (err) {
      if (isUnauthorizedError(err)) {
        throw err;
      }
      if (disposed || seq !== requestSeq || controller.signal.aborted || isAbortError(err)) {
        return { kind: "error", message: "Request cancelled." };
      }
      if (err instanceof ApiError && err.status === 503) {
        return { kind: "unavailable", message: err.message };
      }
      return {
        kind: "error",
        message: err instanceof Error ? err.message : String(err),
      };
    } finally {
      if (activeController === controller) {
        activeController = undefined;
      }
    }
  }

  // Initial load lives inside UnmatchedView so App's boundaryKey remounts cleanly
  // on Retry, Unlock, Clear token, and navigation.
  const initialResult = createMemo(() => loadInitial());

  onSettled(() => {
    const offEscape = onEscapeKey(() => {
      if (clearMode() !== null) {
        if (!mutationBlocked()) {
          closeClearConfirm();
        }
        return true;
      }
      if (dismissingOrderId() !== null) {
        if (!mutationBlocked()) {
          closeDismissForm();
        }
        return true;
      }
      return false;
    });
    return () => {
      disposed = true;
      activeController?.abort();
      activeController = undefined;
      offEscape();
    };
  });

  // Propagate 401 unauthorized from filter/action calls to the enclosing <Errored>.
  const authGuard = createMemo(() => {
    const err = authError();
    if (err) {
      throw err;
    }
    return null;
  });

  const effectiveResult = () => overrideResult() ?? initialResult();
  const loadedData = createMemo(() => {
    const res = effectiveResult();
    return res.kind === "ok" ? res.data : undefined;
  });
  const unavailableMessage = createMemo(() => {
    const res = effectiveResult();
    return res.kind === "unavailable" ? res.message : undefined;
  });
  const initialErrorMessage = createMemo(() => {
    const res = effectiveResult();
    return res.kind === "error" ? res.message : undefined;
  });

  async function fetchFiltered(
    filters: FilterSnapshot,
    opts?: { preserveError?: boolean; preserveNotice?: boolean },
  ) {
    activeController?.abort();
    const controller = new AbortController();
    activeController = controller;
    const seq = ++requestSeq;

    setRefreshing(true);
    if (!opts?.preserveError) {
      setActionError(null);
    }
    if (!opts?.preserveNotice) {
      setActionNotice(null);
    }

    try {
      const data = await listUnmatched(toListParams(filters), controller.signal);
      if (disposed || seq !== requestSeq || controller.signal.aborted) {
        return;
      }
      setCommittedFilters(filters);
      setControlFilters(filters);
      setOverrideResult({ kind: "ok", data });
    } catch (err) {
      if (disposed || seq !== requestSeq || controller.signal.aborted || isAbortError(err)) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 503) {
        setControlFilters(committedFilters());
        setOverrideResult({ kind: "unavailable", message: err.message });
        setActionError(null);
        invalidateOpenForms();
        return;
      }
      // Keep committed filters, loaded data, and token intact on 502 and other non-401/503 failures.
      setControlFilters(committedFilters());
      const message = err instanceof Error ? err.message : String(err);
      if (!loadedData()) {
        setOverrideResult({ kind: "error", message });
        setActionError(null);
        return;
      }
      setActionError(message);
    } finally {
      if (activeController === controller) {
        activeController = undefined;
      }
      if (!disposed && seq === requestSeq) {
        setRefreshing(false);
      }
    }
  }

  function handleStateChange(el: HTMLSelectElement) {
    const committed = committedFilters();
    if (submitting()) {
      el.value = committed.all ? "all" : committed.state;
      return;
    }
    invalidateOpenForms();
    const nextState = el.value as UnmatchedStateFilter;
    const next: FilterSnapshot =
      nextState === "all"
        ? { state: "all", provider: committed.provider, stale: false, all: true }
        : {
            state: nextState,
            provider: committed.provider,
            stale: nextState === "open" ? committed.stale : false,
            all: false,
          };
    setControlFilters(next);
    void fetchFiltered(next);
  }

  function handleStaleToggle(el: HTMLInputElement) {
    const committed = committedFilters();
    if (submitting()) {
      el.checked = committed.stale;
      return;
    }
    invalidateOpenForms();
    const next: FilterSnapshot = el.checked
      ? { state: "open", provider: committed.provider, stale: true, all: false }
      : { state: committed.state, provider: committed.provider, stale: false, all: committed.all };
    setControlFilters(next);
    void fetchFiltered(next);
  }

  function handleAllToggle(el: HTMLInputElement) {
    const committed = committedFilters();
    if (submitting()) {
      el.checked = committed.all;
      return;
    }
    invalidateOpenForms();
    const next: FilterSnapshot = el.checked
      ? { state: "all", provider: committed.provider, stale: false, all: true }
      : { state: "open", provider: committed.provider, stale: false, all: false };
    setControlFilters(next);
    void fetchFiltered(next);
  }

  function handleProviderSubmit(e: SubmitEvent) {
    e.preventDefault();
    if (submitting()) {
      return;
    }
    invalidateOpenForms();
    const trimmed = providerDraft().trim();
    setProviderDraft(trimmed);
    void fetchFiltered({ ...committedFilters(), provider: trimmed });
  }

  function handleClearProvider() {
    if (submitting()) {
      return;
    }
    invalidateOpenForms();
    setProviderDraft("");
    void fetchFiltered({ ...committedFilters(), provider: "" });
  }

  function handleRefresh() {
    if (submitting()) {
      return;
    }
    invalidateOpenForms();
    void fetchFiltered(committedFilters());
  }

  function toggleExpanded(orderId: string) {
    setExpandedIds((prev) => {
      const next = new Set(prev);
      if (next.has(orderId)) {
        next.delete(orderId);
      } else {
        next.add(orderId);
      }
      return next;
    });
  }

  function openDismissForm(orderId: string) {
    if (mutationBlocked()) {
      return;
    }
    closeClearConfirm();
    setDismissingOrderId(orderId);
    setDismissReason("");
    setActionError(null);
    setActionNotice(null);
  }

  function closeDismissForm() {
    setDismissingOrderId(null);
    setDismissReason("");
  }

  function invalidateOpenForms() {
    closeClearConfirm();
    closeDismissForm();
  }

  async function handleDismissSubmit(e: SubmitEvent, order: UnmatchedOrderResponse) {
    e.preventDefault();
    if (mutationBlocked()) {
      return;
    }
    setDismissSubmitting(true);
    setActionError(null);
    setActionNotice(null);
    try {
      const res = await dismissUnmatched(order.order_id, dismissReason());
      if (disposed) {
        return;
      }
      closeDismissForm();
      setActionNotice(`Dismissed order ${res.order_id}.`);
      await fetchFiltered(committedFilters(), { preserveNotice: true });
    } catch (err) {
      if (disposed) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 503) {
        setOverrideResult({ kind: "unavailable", message: err.message });
        setActionError(null);
        invalidateOpenForms();
        return;
      }
      if (err instanceof ApiError && err.status === 409 && err.code === ErrCodeUnmatchedNotOpen) {
        closeDismissForm();
        setActionError(err.message || "This unmatched order is no longer open.");
        await fetchFiltered(committedFilters(), { preserveError: true });
        return;
      }
      setActionError(err instanceof Error ? err.message : String(err));
    } finally {
      if (!disposed) {
        setDismissSubmitting(false);
      }
    }
  }

  function openClearConfirm(mode: ClearMode) {
    if (mutationBlocked()) {
      return;
    }
    closeDismissForm();
    // Snapshot canonical provider from the currently rendered response so an
    // unverified/failed filter input never retargets a destructive bulk clear.
    setClearProvider(loadedData()?.provider || undefined);
    setClearMode(mode);
    setClearReason("");
    setActionError(null);
    setActionNotice(null);
  }

  function closeClearConfirm() {
    setClearMode(null);
    setClearProvider(undefined);
    setClearReason("");
  }

  async function handleConfirmClear() {
    const mode = clearMode();
    if (!mode || mutationBlocked()) {
      return;
    }
    const olderThanDays = mode === "all" ? 0 : STALE_CLEAR_DAYS;
    const provider = clearProvider();
    setClearSubmitting(true);
    setActionError(null);
    setActionNotice(null);
    try {
      const res = await clearUnmatched({
        older_than_days: olderThanDays,
        provider,
        reason: clearReason() || undefined,
      });
      if (disposed) {
        return;
      }
      closeClearConfirm();
      const scope = res.older_than_days === 0 ? "all open" : `older than ${res.older_than_days}d`;
      const providerSuffix = res.provider ? ` for ${res.provider}` : "";
      setActionNotice(
        `Dismissed ${res.dismissed_count} unmatched order${res.dismissed_count === 1 ? "" : "s"} (${scope}${providerSuffix}).`,
      );
      await fetchFiltered(committedFilters(), { preserveNotice: true });
    } catch (err) {
      if (disposed) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 503) {
        setOverrideResult({ kind: "unavailable", message: err.message });
        setActionError(null);
        invalidateOpenForms();
        return;
      }
      setActionError(err instanceof Error ? err.message : String(err));
    } finally {
      if (!disposed) {
        setClearSubmitting(false);
      }
    }
  }

  function handleQueueSegment(segment: "open" | "pending" | "stale" | "dismissed" | "resolved") {
    if (submitting()) {
      return;
    }
    const committed = committedFilters();
    invalidateOpenForms();
    let next: FilterSnapshot;
    switch (segment) {
      case "stale":
        next = { state: "open", provider: committed.provider, stale: true, all: false };
        break;
      case "dismissed":
        next = { state: "dismissed", provider: committed.provider, stale: false, all: false };
        break;
      case "resolved":
        next = { state: "resolved", provider: committed.provider, stale: false, all: false };
        break;
      default:
        next = { state: "open", provider: committed.provider, stale: false, all: false };
        break;
    }
    setControlFilters(next);
    void fetchFiltered(next);
  }

  const activeSegment = createMemo<"open" | "stale" | "dismissed" | "resolved" | "all">(() => {
    const f = controlFilters();
    if (f.all) {
      return "all";
    }
    if (f.state === "dismissed" || f.state === "resolved") {
      return f.state;
    }
    return f.stale ? "stale" : "open";
  });

  const bulkDisabled = () => mutationBlocked() || Boolean(unavailableMessage());

  return (
    <div class="unmatched-stack">
      {authGuard()}

      <header class="page-masthead">
        <div class="page-masthead-copy">
          <p class="page-kicker">Reconcile</p>
          <h2>Unmatched Orders</h2>
          <Show when={loadedData()}>
            {(data) => (
              <p class="page-subtitle tabular">
                {data().orders.length} order{data().orders.length === 1 ? "" : "s"} in view
                {refreshing() ? " · Refreshing…" : ""}
              </p>
            )}
          </Show>
        </div>
        <Show when={loadedData()}>
          <div class="page-masthead-actions">
            <button
              type="button"
              class="btn-secondary"
              disabled={bulkDisabled()}
              onClick={() => openClearConfirm("stale")}
            >
              Clear Stale (&gt;5d)
            </button>
            <button
              type="button"
              class="btn-danger"
              disabled={bulkDisabled()}
              onClick={() => openClearConfirm("all")}
            >
              Clear All
            </button>
          </div>
        </Show>
      </header>

      <Show when={actionError()}>
        {(msg) => (
          <p role="alert" class="error-banner">
            {msg()}
          </p>
        )}
      </Show>

      <Show when={actionNotice()}>
        {(msg) => (
          <p role="status" class="notice-banner">
            {msg()}
          </p>
        )}
      </Show>

      <Show when={clearMode()}>
        {(mode) => (
          <section class="inline-confirm unmatched-confirm" aria-label="Confirm clear">
            <div class="unmatched-confirm-head">
              <p>
                {mode() === "all"
                  ? "Dismiss all open unmatched orders (including pending orders <=5 days old)"
                  : `Dismiss open unmatched orders older than ${STALE_CLEAR_DAYS} days`}
                {clearProvider() ? ` for ${clearProvider()}` : ""}?
              </p>
            </div>
            <div class="unmatched-confirm-controls">
              <div class="field">
                <label for="unmatched-clear-reason">Reason (optional)</label>
                <input
                  id="unmatched-clear-reason"
                  type="text"
                  class="input"
                  value={clearReason()}
                  placeholder='Defaults to "cleared via API"'
                  disabled={mutationBlocked()}
                  onInput={(e) => setClearReason(e.currentTarget.value)}
                />
              </div>
              <div class="unmatched-confirm-buttons">
                <button
                  type="button"
                  class="btn-danger"
                  disabled={mutationBlocked()}
                  onClick={() => void handleConfirmClear()}
                >
                  {clearSubmitting()
                    ? "Clearing…"
                    : mode() === "all"
                      ? "Confirm Clear All"
                      : "Confirm Clear Stale"}
                </button>
                <button
                  type="button"
                  class="btn-secondary"
                  disabled={mutationBlocked()}
                  onClick={closeClearConfirm}
                >
                  Cancel
                </button>
              </div>
            </div>
          </section>
        )}
      </Show>

      <Show when={unavailableMessage()}>
        {(msg) => (
          <div class="unmatched-unavailable-panel">
            <p role="status" class="notice-banner">
              Unmatched queue unavailable: {msg()}
            </p>
            <button
              type="button"
              class="btn-secondary"
              disabled={refreshing()}
              onClick={handleRefresh}
            >
              Retry
            </button>
          </div>
        )}
      </Show>

      <Show when={initialErrorMessage()}>
        {(msg) => (
          <div role="alert" class="error-banner error-panel">
            <p>Could not load unmatched orders: {msg()}</p>
            <button
              type="button"
              class="btn-secondary"
              disabled={refreshing()}
              onClick={handleRefresh}
            >
              Retry
            </button>
          </div>
        )}
      </Show>

      <Show when={loadedData()}>
        {(data) => (
          <>
            <section class="telemetry-strip unmatched-summary" aria-label="Unmatched order summary">
              <button
                type="button"
                class={[
                  "telemetry-cell-btn",
                  "unmatched-pill",
                  { "telemetry-cell-active": activeSegment() === "open" },
                ]}
                aria-pressed={activeSegment() === "open" ? "true" : "false"}
                disabled={submitting()}
                onClick={() => handleQueueSegment("open")}
              >
                <span class="telemetry-label unmatched-seg-label">Open</span>
                <span class="telemetry-value unmatched-seg-value tabular">
                  {data().summary.open}
                </span>
              </button>
              <button
                type="button"
                class={[
                  "telemetry-cell-btn",
                  "unmatched-pill",
                  { "unmatched-pill-warn": data().summary.pending > 0 },
                ]}
                aria-pressed="false"
                disabled={submitting()}
                onClick={() => handleQueueSegment("pending")}
              >
                <span class="telemetry-label unmatched-seg-label">Pending &lt;=5d</span>
                <span
                  class={[
                    "telemetry-value",
                    "unmatched-seg-value",
                    "tabular",
                    { "count-warn": data().summary.pending > 0 },
                  ]}
                >
                  {data().summary.pending}
                </span>
              </button>
              <button
                type="button"
                class={[
                  "telemetry-cell-btn",
                  "unmatched-pill",
                  {
                    "unmatched-pill-fail": data().summary.stale > 0,
                    "telemetry-cell-active": activeSegment() === "stale",
                  },
                ]}
                aria-pressed={activeSegment() === "stale" ? "true" : "false"}
                disabled={submitting()}
                onClick={() => handleQueueSegment("stale")}
              >
                <span class="telemetry-label unmatched-seg-label">Stale &gt;5d</span>
                <span
                  class={[
                    "telemetry-value",
                    "unmatched-seg-value",
                    "tabular",
                    { "count-fail": data().summary.stale > 0 },
                  ]}
                >
                  {data().summary.stale}
                </span>
              </button>
              <button
                type="button"
                class={[
                  "telemetry-cell-btn",
                  "unmatched-pill",
                  { "telemetry-cell-active": activeSegment() === "dismissed" },
                ]}
                aria-pressed={activeSegment() === "dismissed" ? "true" : "false"}
                disabled={submitting()}
                onClick={() => handleQueueSegment("dismissed")}
              >
                <span class="telemetry-label unmatched-seg-label">Dismissed</span>
                <span class="telemetry-value unmatched-seg-value tabular">
                  {data().summary.dismissed}
                </span>
              </button>
              <button
                type="button"
                class={[
                  "telemetry-cell-btn",
                  "unmatched-pill",
                  {
                    "unmatched-pill-ok": data().summary.resolved > 0,
                    "telemetry-cell-active": activeSegment() === "resolved",
                  },
                ]}
                aria-pressed={activeSegment() === "resolved" ? "true" : "false"}
                disabled={submitting()}
                onClick={() => handleQueueSegment("resolved")}
              >
                <span class="telemetry-label unmatched-seg-label">Resolved</span>
                <span
                  class={[
                    "telemetry-value",
                    "unmatched-seg-value",
                    "tabular",
                    { "count-ok": data().summary.resolved > 0 },
                  ]}
                >
                  {data().summary.resolved}
                </span>
              </button>
            </section>

            <Show when={data().suggested_retries.length > 0}>
              <section
                class="unmatched-retries"
                aria-labelledby="unmatched-suggested-retries-heading"
              >
                <h3 id="unmatched-suggested-retries-heading" class="unmatched-retries-heading">
                  Suggested Retries
                </h3>
                <ul class="unmatched-retries-list">
                  <For
                    each={data().suggested_retries}
                    keyed={(retry) => `${retry.provider}:${retry.account ?? ""}:${retry.command}`}
                  >
                    {(retry) => (
                      <li class="unmatched-retry-item">
                        <span class="provider-cell unmatched-retry-target">
                          <ProviderMark provider={retry().provider} size="sm" />
                          <span>{retryTargetLabel(retry())}</span>
                        </span>
                        <Show
                          when={hasSyncRoute()}
                          fallback={
                            <span class="meta-label">Retry lookback: {retry().lookback_days}d</span>
                          }
                        >
                          <Link href={syncRetryHref(retry())} class="btn-secondary">
                            Retry sync ({retry().lookback_days}d)
                          </Link>
                        </Show>
                        <code class="unmatched-retry-command">{retry().command}</code>
                      </li>
                    )}
                  </For>
                </ul>
              </section>
            </Show>

            <form
              class="filter-bar unmatched-filters"
              aria-label="Filter unmatched orders"
              onSubmit={handleProviderSubmit}
            >
              <div class="field">
                <label for="unmatched-state">State</label>
                <select
                  id="unmatched-state"
                  class="select"
                  value={controlFilters().all ? "all" : controlFilters().state}
                  disabled={submitting()}
                  onChange={(e) => handleStateChange(e.currentTarget)}
                >
                  <option value="open">Open</option>
                  <option value="dismissed">Dismissed</option>
                  <option value="resolved">Resolved</option>
                  <option value="all">All</option>
                </select>
              </div>

              <div class="field field-provider">
                <label for="unmatched-provider">Provider</label>
                <div class="search-input-wrap">
                  <input
                    id="unmatched-provider"
                    type="text"
                    class="input"
                    data-shortcut-search=""
                    list="unmatched-provider-options"
                    placeholder="walmart or amazon:wife"
                    value={providerDraft()}
                    disabled={submitting()}
                    onInput={(e) => setProviderDraft(e.currentTarget.value)}
                  />
                  <kbd class="kbd-hint kbd-inline" title="Press / to focus provider filter">
                    /
                  </kbd>
                </div>
                <datalist id="unmatched-provider-options">
                  <For each={KNOWN_PROVIDERS}>{(provider) => <option value={provider} />}</For>
                </datalist>
              </div>

              <label class="unmatched-checkbox-label" for="unmatched-stale">
                <input
                  id="unmatched-stale"
                  type="checkbox"
                  checked={controlFilters().stale}
                  disabled={submitting()}
                  onChange={(e) => handleStaleToggle(e.currentTarget)}
                />
                Stale only
              </label>

              <label class="unmatched-checkbox-label" for="unmatched-all">
                <input
                  id="unmatched-all"
                  type="checkbox"
                  checked={controlFilters().all}
                  disabled={submitting()}
                  onChange={(e) => handleAllToggle(e.currentTarget)}
                />
                All states
              </label>

              <div class="unmatched-filter-actions">
                <button type="submit" class="btn-secondary" disabled={mutationBlocked()}>
                  Apply
                </button>
                <Show when={providerDraft().trim() !== "" || committedFilters().provider !== ""}>
                  <button
                    type="button"
                    class="btn-secondary"
                    disabled={mutationBlocked()}
                    onClick={handleClearProvider}
                  >
                    Clear provider
                  </button>
                </Show>
                <button
                  type="button"
                  class="btn-secondary"
                  disabled={mutationBlocked()}
                  onClick={handleRefresh}
                >
                  Refresh
                </button>
              </div>
            </form>

            <Show
              when={data().orders.length > 0}
              fallback={
                <EmptyLedgerState
                  title="All orders matched"
                  message="No unmatched orders match the current filters."
                />
              }
            >
              <ul
                class={["unmatched-list", { "unmatched-list-refreshing": refreshing() }]}
                aria-busy={refreshing() ? "true" : "false"}
              >
                <For each={data().orders} keyed={(order) => order.order_id}>
                  {(order, index) => {
                    const isExpanded = () => expandedIds().has(order().order_id);
                    const isDismissing = () => dismissingOrderId() === order().order_id;
                    const dismissInputId = () => `unmatched-dismiss-reason-${index()}`;
                    const showExpected = () =>
                      order().expected_amount !== 0 &&
                      Math.abs(order().expected_amount - order().order_total) >= 0.01;
                    return (
                      <li
                        class={[
                          "unmatched-row",
                          {
                            "unmatched-row-stale": order().status === "stale",
                            "unmatched-row-pending": order().status === "pending",
                          },
                        ]}
                      >
                        <div class="unmatched-row-top">
                          <StatusBadge tone={badgeClassToTone(orderStatusClass(order().status))}>
                            {orderStatusLabel(order().status)}
                          </StatusBadge>
                          <code class="unmatched-order-id">{order().order_id}</code>
                          <span class="provider-cell unmatched-target">
                            <ProviderMark provider={order().target || order().provider} size="sm" />
                            <span>{order().target || order().provider}</span>
                          </span>
                          <span class="unmatched-amount tabular">
                            {formatCurrency(order().order_total)}
                          </span>
                        </div>

                        <div class="unmatched-meta tabular">
                          <Show when={order().order_date}>
                            {(orderDate) => <time datetime={orderDate()}>{orderDate()}</time>}
                          </Show>
                          <span class={{ "unmatched-age-stale": order().status === "stale" }}>
                            {order().age_days}d old
                          </span>
                          <span>
                            {order().item_count} item{order().item_count === 1 ? "" : "s"}
                          </span>
                          <span>
                            {order().attempt_count} attempt{order().attempt_count === 1 ? "" : "s"}
                          </span>
                          <Show when={showExpected()}>
                            <span>Expected {formatCurrency(order().expected_amount)}</span>
                          </Show>
                        </div>

                        <Show when={order().detail || order().reason}>
                          <p class="unmatched-detail">{order().detail || order().reason}</p>
                        </Show>

                        <Show when={order().state === "dismissed" && order().dismissed_reason}>
                          {(reason) => (
                            <p class="unmatched-resolution">Dismissed reason: {reason()}</p>
                          )}
                        </Show>

                        <Show
                          when={order().state === "resolved" && order().resolved_transaction_id}
                        >
                          {(txnId) => (
                            <p class="unmatched-resolution">
                              Matched transaction: <code>{txnId()}</code>
                              <Show when={order().resolved_at}>
                                {(resolvedAt) => <> · {formatTimestamp(resolvedAt())}</>}
                              </Show>
                            </p>
                          )}
                        </Show>

                        <div class="unmatched-row-actions">
                          <button
                            type="button"
                            class="btn-secondary"
                            aria-expanded={isExpanded() ? "true" : "false"}
                            onClick={() => toggleExpanded(order().order_id)}
                          >
                            {isExpanded() ? "Hide details" : "Details"}
                          </button>
                          <Show when={order().state === "open" && !isDismissing()}>
                            <button
                              type="button"
                              class="btn-secondary"
                              disabled={mutationBlocked()}
                              onClick={() => openDismissForm(order().order_id)}
                            >
                              Dismiss
                            </button>
                          </Show>
                        </div>

                        <Show when={isExpanded()}>
                          <div class="unmatched-details-panel">
                            <dl class="unmatched-details-grid">
                              <Show when={order().first_seen_at}>
                                {(firstSeen) => (
                                  <div>
                                    <dt>First seen</dt>
                                    <dd class="tabular">{formatTimestamp(firstSeen())}</dd>
                                  </div>
                                )}
                              </Show>
                              <Show when={order().last_seen_at}>
                                {(lastSeen) => (
                                  <div>
                                    <dt>Last seen</dt>
                                    <dd class="tabular">{formatTimestamp(lastSeen())}</dd>
                                  </div>
                                )}
                              </Show>
                              <Show when={order().reason}>
                                {(reason) => (
                                  <div>
                                    <dt>Reason</dt>
                                    <dd>{reason()}</dd>
                                  </div>
                                )}
                              </Show>
                              <Show when={order().items_summary}>
                                {(summary) => (
                                  <div>
                                    <dt>Items</dt>
                                    <dd>{summary()}</dd>
                                  </div>
                                )}
                              </Show>
                              <Show when={order().retry_command}>
                                {(cmd) => (
                                  <div>
                                    <dt>CLI retry</dt>
                                    <dd>
                                      <code>{cmd()}</code>
                                    </dd>
                                  </div>
                                )}
                              </Show>
                            </dl>
                            <Show when={order().diagnostics !== undefined}>
                              <ScrollRegion
                                as="pre"
                                class="unmatched-diagnostics-pre"
                                label="Match diagnostics"
                              >
                                {formatDiagnostics(order().diagnostics)}
                              </ScrollRegion>
                            </Show>
                          </div>
                        </Show>

                        <Show when={isDismissing()}>
                          <form
                            class="unmatched-dismiss-form"
                            onSubmit={(e) => void handleDismissSubmit(e, order())}
                          >
                            <div class="field">
                              <label for={dismissInputId()}>Dismiss reason (optional)</label>
                              <textarea
                                id={dismissInputId()}
                                class="textarea"
                                placeholder="e.g. Paid on unlinked card"
                                value={dismissReason()}
                                disabled={mutationBlocked()}
                                onInput={(e) => setDismissReason(e.currentTarget.value)}
                              />
                            </div>
                            <div class="unmatched-dismiss-actions">
                              <button type="submit" class="btn-danger" disabled={mutationBlocked()}>
                                {dismissSubmitting() ? "Dismissing…" : "Confirm Dismiss"}
                              </button>
                              <button
                                type="button"
                                class="btn-secondary"
                                disabled={mutationBlocked()}
                                onClick={closeDismissForm}
                              >
                                Cancel
                              </button>
                            </div>
                          </form>
                        </Show>
                      </li>
                    );
                  }}
                </For>
              </ul>
            </Show>
          </>
        )}
      </Show>
    </div>
  );
}
