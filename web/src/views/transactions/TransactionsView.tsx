import { createMemo, createSignal, For, onSettled, Show } from "solid-js";
import { ApiError, isUnauthorizedError } from "../../api";
import { EmptyLedgerState } from "../../components/EmptyLedgerState";
import { LoadingSkeleton } from "../../components/LoadingSkeleton";
import { ProviderMark } from "../../components/ProviderMark";
import { ScrollRegion } from "../../components/ScrollRegion";
import { SplitBar, type SplitBarSegment } from "../../components/SplitBar";
import { StatusBadge } from "../../components/StatusBadge";
import { formatCurrency } from "../../format";
import { onEscapeKey } from "../../keyboard";
import {
  type CategoryListResponse,
  ErrCodeMonarchAuthFailed,
  type TransactionDetailResponse,
  type TransactionListResponse,
  type TransactionResponse,
} from "../../types.generated";
import {
  getTransaction,
  type ListTransactionsParams,
  listCategories,
  listTransactions,
} from "./api";
import "./transactions.css";

type ActiveTab = "transactions" | "categories";

type ExplorerBanner =
  | { kind: "monarch_auth_failed"; message: string }
  | { kind: "unavailable"; message: string }
  | { kind: "error"; message: string };

interface CommittedQuery {
  search: string;
  days_back: number | undefined;
  pending: boolean;
  limit: number;
  offset: number;
}

const DEFAULT_DAYS_BACK = 30;
const DEFAULT_LIMIT = 50;
const LIMIT_OPTIONS = [25, 50, 100] as const;

const INITIAL_QUERY: CommittedQuery = {
  search: "",
  days_back: DEFAULT_DAYS_BACK,
  pending: false,
  limit: DEFAULT_LIMIT,
  offset: 0,
};

function classifyError(err: unknown): ExplorerBanner {
  if (err instanceof ApiError) {
    if (err.status === 502 && err.code === ErrCodeMonarchAuthFailed) {
      return { kind: "monarch_auth_failed", message: err.message };
    }
    if (err.status === 503) {
      return { kind: "unavailable", message: err.message };
    }
    return { kind: "error", message: err.message };
  }
  return { kind: "error", message: err instanceof Error ? err.message : String(err) };
}

function transactionLabel(txn: TransactionResponse): string {
  return txn.merchant?.name || txn.plaid_name || txn.id;
}

function formatAccount(txn: TransactionResponse): string {
  if (!txn.account) {
    return "—";
  }
  return txn.account.mask
    ? `${txn.account.display_name} (••${txn.account.mask})`
    : txn.account.display_name;
}

function rangeSummary(list: TransactionListResponse, pendingOnly: boolean): string {
  if (pendingOnly) {
    if (list.transactions.length === 0) {
      return `0 pending on this page (${list.total_count} total transactions)`;
    }
    return `${list.transactions.length} pending on this page (offset ${list.offset}, ${list.total_count} total transactions)`;
  }
  if (list.transactions.length === 0) {
    return `0 of ${list.total_count} total`;
  }
  const start = list.offset + 1;
  const end = list.offset + list.transactions.length;
  return `Showing ${start}–${end} of ${list.total_count}`;
}

export function TransactionsView() {
  const [activeTab, setActiveTab] = createSignal<ActiveTab>("transactions");
  const [authError, setAuthError] = createSignal<ApiError | null>(null);

  // Transactions filter draft vs. committed state (committed only after fetch succeeds).
  const [draftSearch, setDraftSearch] = createSignal("");
  const [draftDaysBack, setDraftDaysBack] = createSignal(String(DEFAULT_DAYS_BACK));
  const [draftPending, setDraftPending] = createSignal(false);
  const [draftLimit, setDraftLimit] = createSignal(DEFAULT_LIMIT);
  const [filterValidationError, setFilterValidationError] = createSignal<string | null>(null);

  const [committedQuery, setCommittedQuery] = createSignal<CommittedQuery>(INITIAL_QUERY);
  let lastRequestedQuery: CommittedQuery = INITIAL_QUERY;
  const [txnList, setTxnList] = createSignal<TransactionListResponse | null>(null);
  const [txnLoading, setTxnLoading] = createSignal(true);
  const [txnBanner, setTxnBanner] = createSignal<ExplorerBanner | null>(null);

  // Transaction detail drawer state.
  const [selectedId, setSelectedId] = createSignal<string | null>(null);
  const [detail, setDetail] = createSignal<TransactionDetailResponse | null>(null);
  const [detailLoading, setDetailLoading] = createSignal(false);
  const [detailBanner, setDetailBanner] = createSignal<ExplorerBanner | null>(null);

  // Categories tab state (lazy loaded when tab is first selected).
  const [categoriesData, setCategoriesData] = createSignal<CategoryListResponse | null>(null);
  const [categoriesLoading, setCategoriesLoading] = createSignal(false);
  const [categoriesBanner, setCategoriesBanner] = createSignal<ExplorerBanner | null>(null);
  const [includeDisabled, setIncludeDisabled] = createSignal(false);
  const [draftIncludeDisabled, setDraftIncludeDisabled] = createSignal(false);
  let lastRequestedIncludeDisabled = false;
  let categoriesRequested = false;

  let disposed = false;
  let txnSeq = 0;
  let detailSeq = 0;
  let detailController: AbortController | undefined;
  let categoriesSeq = 0;

  let transactionsTabRef: HTMLButtonElement | undefined;
  let categoriesTabRef: HTMLButtonElement | undefined;
  let lastTriggerButton: HTMLButtonElement | null = null;

  // Propagate local API 401 unauthorized to the enclosing <Errored> token prompt.
  const authGuard = createMemo(() => {
    const err = authError();
    if (err) {
      throw err;
    }
    return null;
  });

  function clearDetail() {
    detailSeq++;
    detailController?.abort();
    detailController = undefined;
    setSelectedId(null);
    setDetail(null);
    setDetailLoading(false);
    setDetailBanner(null);
  }

  function closeDetailAndRestoreFocus() {
    const trigger = lastTriggerButton;
    lastTriggerButton = null;
    clearDetail();
    if (trigger?.isConnected) {
      trigger.focus();
    }
  }

  const detailSplitSegments = createMemo<SplitBarSegment[]>(() => {
    const splits = detail()?.splits ?? [];
    return splits.map((s) => ({
      label: s.category?.name || s.merchant?.name || "Uncategorized",
      amount: s.amount,
    }));
  });

  async function fetchTransactions(candidate: CommittedQuery) {
    lastRequestedQuery = candidate;
    const seq = ++txnSeq;
    setTxnLoading(true);
    setTxnBanner(null);
    const params: ListTransactionsParams = {
      search: candidate.search || undefined,
      days_back: candidate.days_back,
      pending: candidate.pending,
      limit: candidate.limit,
      offset: candidate.offset,
    };
    try {
      const res = await listTransactions(params);
      if (disposed || seq !== txnSeq) {
        return;
      }
      setTxnList(res);
      setCommittedQuery({
        search: candidate.search,
        days_back: candidate.days_back,
        pending: candidate.pending,
        limit: res.limit,
        offset: res.offset,
      });
      clearDetail();
    } catch (err) {
      if (disposed || seq !== txnSeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      setTxnBanner(classifyError(err));
    } finally {
      if (!disposed && seq === txnSeq) {
        setTxnLoading(false);
      }
    }
  }

  async function loadDetail(id: string) {
    const seq = ++detailSeq;
    detailController?.abort();
    const controller = new AbortController();
    detailController = controller;
    setSelectedId(id);
    setDetailLoading(true);
    setDetailBanner(null);
    try {
      const res = await getTransaction(id, controller.signal);
      if (disposed || seq !== detailSeq || controller.signal.aborted) {
        return;
      }
      setDetail(res);
    } catch (err) {
      if (
        disposed ||
        seq !== detailSeq ||
        controller.signal.aborted ||
        (err instanceof DOMException && err.name === "AbortError")
      ) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      setDetail(null);
      setDetailBanner(classifyError(err));
    } finally {
      if (!disposed && seq === detailSeq) {
        setDetailLoading(false);
      }
    }
  }

  async function fetchCategories(nextIncludeDisabled: boolean) {
    categoriesRequested = true;
    lastRequestedIncludeDisabled = nextIncludeDisabled;
    const seq = ++categoriesSeq;
    setCategoriesLoading(true);
    setCategoriesBanner(null);
    try {
      const res = await listCategories({ includeDisabled: nextIncludeDisabled });
      if (disposed || seq !== categoriesSeq) {
        return;
      }
      setCategoriesData(res);
      setIncludeDisabled(nextIncludeDisabled);
      setDraftIncludeDisabled(nextIncludeDisabled);
    } catch (err) {
      if (disposed || seq !== categoriesSeq) {
        return;
      }
      setDraftIncludeDisabled(includeDisabled());
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      setCategoriesBanner(classifyError(err));
    } finally {
      if (!disposed && seq === categoriesSeq) {
        setCategoriesLoading(false);
      }
    }
  }

  onSettled(() => {
    void fetchTransactions(committedQuery());
    const offEscape = onEscapeKey(() => {
      if (selectedId() === null) {
        return false;
      }
      closeDetailAndRestoreFocus();
      return true;
    });
    return () => {
      disposed = true;
      detailController?.abort();
      detailController = undefined;
      offEscape();
    };
  });

  function selectTab(next: ActiveTab, moveFocus = false) {
    setActiveTab(next);
    if (next === "categories" && !categoriesRequested) {
      void fetchCategories(includeDisabled());
    }
    if (moveFocus) {
      if (next === "transactions") {
        transactionsTabRef?.focus();
      } else {
        categoriesTabRef?.focus();
      }
    }
  }

  function handleTabKeyDown(e: KeyboardEvent) {
    if (e.key === "ArrowRight" || e.key === "ArrowLeft") {
      e.preventDefault();
      selectTab(activeTab() === "transactions" ? "categories" : "transactions", true);
    } else if (e.key === "Home") {
      e.preventDefault();
      selectTab("transactions", true);
    } else if (e.key === "End") {
      e.preventDefault();
      selectTab("categories", true);
    }
  }

  function handleFilterSubmit(e: SubmitEvent) {
    e.preventDefault();
    const rawDays = draftDaysBack().trim();
    let daysBack: number | undefined;
    if (rawDays !== "") {
      const parsed = Number(rawDays);
      if (!Number.isInteger(parsed) || parsed < 1) {
        setFilterValidationError("Days back must be a positive whole number.");
        return;
      }
      daysBack = parsed;
    }
    setFilterValidationError(null);
    void fetchTransactions({
      search: draftSearch().trim(),
      days_back: daysBack,
      pending: draftPending(),
      limit: draftLimit(),
      offset: 0,
    });
  }

  function handlePreviousPage() {
    const list = txnList();
    if (!list || list.offset <= 0 || txnLoading()) {
      return;
    }
    const prevOffset = Math.max(0, list.offset - list.limit);
    void fetchTransactions({ ...committedQuery(), offset: prevOffset });
  }

  function handleNextPage() {
    const list = txnList();
    if (!list?.has_more || txnLoading()) {
      return;
    }
    const nextOffset = list.offset + list.limit;
    void fetchTransactions({ ...committedQuery(), offset: nextOffset });
  }

  function handleToggleDetail(id: string, trigger?: HTMLButtonElement) {
    if (selectedId() === id) {
      lastTriggerButton = trigger ?? lastTriggerButton;
      closeDetailAndRestoreFocus();
      return;
    }
    lastTriggerButton = trigger ?? null;
    void loadDetail(id);
  }

  function renderBanner(banner: () => ExplorerBanner, contextLabel: string, onRetry?: () => void) {
    return (
      <div
        role={banner().kind === "unavailable" ? "status" : "alert"}
        class={["error-panel", banner().kind === "unavailable" ? "notice-banner" : "error-banner"]}
      >
        <p>
          {banner().kind === "unavailable"
            ? `${contextLabel} unavailable: ${banner().message}`
            : banner().kind === "monarch_auth_failed"
              ? `Monarch authentication failed: ${banner().message} Reconnect Monarch to continue; your local API token was kept.`
              : `Could not load ${contextLabel.toLowerCase()}: ${banner().message}`}
        </p>
        {onRetry ? (
          <button type="button" class="btn-secondary" onClick={onRetry}>
            Retry
          </button>
        ) : null}
      </div>
    );
  }

  return (
    <section class="transactions-stack" aria-labelledby="transactions-heading">
      {authGuard()}

      <header class="page-masthead">
        <div class="page-masthead-copy">
          <p class="page-kicker">Ledger</p>
          <div class="page-title-row">
            <ProviderMark provider="monarch" size="lg" />
            <h2 id="transactions-heading">Monarch explorer</h2>
          </div>
          <p class="page-subtitle">
            Inspect transactions, splits, and eligible categorization categories.
          </p>
        </div>
      </header>

      <div class="tabs" role="tablist" aria-label="Monarch explorer">
        <button
          ref={transactionsTabRef}
          id="tab-transactions"
          type="button"
          role="tab"
          class="tab"
          aria-selected={activeTab() === "transactions" ? "true" : "false"}
          aria-controls="panel-transactions"
          tabindex={activeTab() === "transactions" ? 0 : -1}
          onClick={() => selectTab("transactions")}
          onKeyDown={handleTabKeyDown}
        >
          Transactions
        </button>
        <button
          ref={categoriesTabRef}
          id="tab-categories"
          type="button"
          role="tab"
          class="tab"
          aria-selected={activeTab() === "categories" ? "true" : "false"}
          aria-controls="panel-categories"
          tabindex={activeTab() === "categories" ? 0 : -1}
          onClick={() => selectTab("categories")}
          onKeyDown={handleTabKeyDown}
        >
          Categories
        </button>
      </div>

      <Show when={activeTab() === "transactions"}>
        <div
          id="panel-transactions"
          role="tabpanel"
          aria-labelledby="tab-transactions"
          class="txn-panel"
        >
          <form class="filter-bar txn-filter-bar" onSubmit={handleFilterSubmit} novalidate>
            <div class="field txn-search-field">
              <label for="txn-search">Search</label>
              <div class="search-input-wrap">
                <input
                  id="txn-search"
                  type="search"
                  class="input"
                  data-shortcut-search=""
                  placeholder="Merchant or text"
                  value={draftSearch()}
                  onInput={(e) => setDraftSearch(e.currentTarget.value)}
                />
                <kbd class="kbd-hint kbd-inline" title="Press / to focus search">
                  /
                </kbd>
              </div>
            </div>

            <div class="field">
              <label for="txn-days-back">Days back</label>
              <input
                id="txn-days-back"
                type="number"
                class="input txn-number-input tabular"
                min="1"
                value={draftDaysBack()}
                onInput={(e) => {
                  setDraftDaysBack(e.currentTarget.value);
                  setFilterValidationError(null);
                }}
              />
            </div>

            <div class="field">
              <label for="txn-limit">Per page</label>
              <select
                id="txn-limit"
                class="select tabular"
                value={String(draftLimit())}
                onChange={(e) => setDraftLimit(Number(e.currentTarget.value))}
              >
                <For each={LIMIT_OPTIONS}>
                  {(size) => <option value={String(size)}>{size}</option>}
                </For>
              </select>
            </div>

            <label class="txn-checkbox-label" for="txn-pending">
              <input
                id="txn-pending"
                type="checkbox"
                checked={draftPending()}
                onChange={(e) => setDraftPending(e.currentTarget.checked)}
              />
              Pending only
            </label>

            <button
              type="submit"
              class="btn-primary txn-filter-submit"
              disabled={txnLoading()}
              aria-busy={txnLoading() ? "true" : "false"}
            >
              {txnLoading() ? "Loading…" : "Apply filters"}
            </button>
          </form>

          <Show when={filterValidationError()}>
            {(msg) => (
              <p role="alert" class="error-banner">
                {msg()}
              </p>
            )}
          </Show>

          <Show when={txnBanner()}>
            {(banner) =>
              renderBanner(banner, "Transactions", () => void fetchTransactions(lastRequestedQuery))
            }
          </Show>

          <Show when={txnLoading() && !txnList()}>
            <LoadingSkeleton label="Loading transactions…" rows={5} />
          </Show>

          <div class={["txn-workspace", { "txn-workspace-split": selectedId() !== null }]}>
            <div class="txn-master">
              <Show when={txnList()}>
                {(list) => (
                  <>
                    <Show
                      when={list().transactions.length > 0}
                      fallback={
                        <EmptyLedgerState
                          variant="search"
                          compact
                          message={
                            committedQuery().pending
                              ? "No pending transactions on this page."
                              : "No transactions match the current filters."
                          }
                        />
                      }
                    >
                      <ScrollRegion label="Monarch transactions table">
                        <table class="txn-table">
                          <thead>
                            <tr>
                              <th scope="col">Date</th>
                              <th scope="col">Merchant</th>
                              <th scope="col">Account</th>
                              <th scope="col">Category</th>
                              <th scope="col">Flags</th>
                              <th scope="col" class="num">
                                Amount
                              </th>
                            </tr>
                          </thead>
                          <tbody>
                            <For each={list().transactions}>
                              {(txn) => {
                                const isSelected = createMemo(() => selectedId() === txn.id);
                                return (
                                  <tr class={{ "txn-row-selected": isSelected() }}>
                                    <td class="tabular">{txn.date}</td>
                                    <td>
                                      <button
                                        type="button"
                                        class="txn-row-btn"
                                        aria-expanded={isSelected() ? "true" : "false"}
                                        aria-controls="transaction-detail-panel"
                                        onClick={(e) => handleToggleDetail(txn.id, e.currentTarget)}
                                      >
                                        {transactionLabel(txn)}
                                      </button>
                                    </td>
                                    <td>{formatAccount(txn)}</td>
                                    <td>{txn.category?.name || "—"}</td>
                                    <td>
                                      <div class="txn-flags">
                                        <Show when={txn.pending}>
                                          <StatusBadge tone="warn" variant="pill">
                                            Pending
                                          </StatusBadge>
                                        </Show>
                                        <Show when={txn.has_splits}>
                                          <StatusBadge tone="ok" variant="pill">
                                            Split
                                          </StatusBadge>
                                        </Show>
                                        <Show when={txn.needs_review}>
                                          <StatusBadge tone="warn" variant="pill">
                                            Review
                                          </StatusBadge>
                                        </Show>
                                      </div>
                                    </td>
                                    <td
                                      class={[
                                        "num",
                                        "tabular",
                                        {
                                          "amount-negative": txn.amount < 0,
                                          "amount-positive": txn.amount > 0,
                                        },
                                      ]}
                                    >
                                      {formatCurrency(txn.amount)}
                                    </td>
                                  </tr>
                                );
                              }}
                            </For>
                          </tbody>
                        </table>
                      </ScrollRegion>
                    </Show>

                    <div class="pagination">
                      <span class="tabular">{rangeSummary(list(), committedQuery().pending)}</span>
                      <div class="txn-pagination-actions">
                        <button
                          type="button"
                          class="btn-secondary"
                          disabled={list().offset <= 0 || txnLoading()}
                          onClick={handlePreviousPage}
                        >
                          Previous
                        </button>
                        <button
                          type="button"
                          class="btn-secondary"
                          disabled={!list().has_more || txnLoading()}
                          onClick={handleNextPage}
                        >
                          Next
                        </button>
                      </div>
                    </div>
                  </>
                )}
              </Show>
            </div>

            <Show when={selectedId()}>
              {(activeId) => (
                <>
                  <button
                    type="button"
                    class="txn-drawer-backdrop"
                    aria-label="Close transaction details"
                    tabindex={-1}
                    onClick={closeDetailAndRestoreFocus}
                  />
                  <aside
                    id="transaction-detail-panel"
                    class={[
                      "drawer",
                      "txn-inspector",
                      { "txn-inspector-loading": detailLoading() },
                    ]}
                    aria-label="Transaction details"
                    aria-busy={detailLoading() ? "true" : "false"}
                    // biome-ignore lint/a11y/noNoninteractiveTabindex: scrollable split inspector requires keyboard focusability (WCAG 2.1 SC 2.1.1)
                    tabindex={0}
                  >
                    <div class="txn-detail-head">
                      <div>
                        <h3>
                          <Show when={detail()} fallback="Transaction details">
                            {(d) => <>{transactionLabel(d())}</>}
                          </Show>
                        </h3>
                        <span class="meta-label tabular">{detail()?.date || activeId()}</span>
                      </div>
                      <div class="txn-pagination-actions">
                        <Show when={detail()}>
                          {(d) => (
                            <span
                              class={[
                                "txn-detail-amount",
                                "tabular",
                                {
                                  "amount-negative": d().amount < 0,
                                  "amount-positive": d().amount > 0,
                                },
                              ]}
                            >
                              {formatCurrency(d().amount)}
                            </span>
                          )}
                        </Show>
                        <button
                          type="button"
                          class="btn-secondary"
                          onClick={closeDetailAndRestoreFocus}
                        >
                          Close
                        </button>
                      </div>
                    </div>

                    <Show when={detailLoading() && detail() === null}>
                      <LoadingSkeleton compact label="Loading transaction details…" rows={3} />
                    </Show>

                    <Show when={detailBanner()}>
                      {(banner) =>
                        renderBanner(
                          banner,
                          "Transaction details",
                          () => void loadDetail(activeId()),
                        )
                      }
                    </Show>

                    <Show when={detail()}>
                      {(d) => (
                        <>
                          <Show when={(d().splits?.length ?? 0) > 0}>
                            <div class="txn-splits txn-splits-top">
                              <h4>Splits</h4>
                              <SplitBar
                                compact
                                segments={detailSplitSegments()}
                                label="Transaction split allocation"
                              />
                              <ul class="txn-splits-list" aria-label="Transaction splits breakdown">
                                <For each={d().splits ?? []}>
                                  {(split) => (
                                    <li class="txn-split-row">
                                      <div class="txn-split-row-main">
                                        <span class="txn-split-cat">
                                          {split.category?.name || "—"}
                                        </span>
                                        <span class="txn-split-amt tabular">
                                          {formatCurrency(split.amount)}
                                        </span>
                                      </div>
                                      <Show when={split.notes || split.merchant?.name}>
                                        <div class="txn-split-row-sub">
                                          <Show when={split.notes}>
                                            {(notes) => (
                                              <span class="txn-split-note">{notes()}</span>
                                            )}
                                          </Show>
                                          <Show
                                            when={
                                              split.merchant?.name &&
                                              split.merchant.name !== d().merchant?.name
                                            }
                                          >
                                            <span class="meta-label">{split.merchant?.name}</span>
                                          </Show>
                                        </div>
                                      </Show>
                                    </li>
                                  )}
                                </For>
                              </ul>
                            </div>
                          </Show>

                          <dl class="txn-detail-grid">
                            <div class="txn-detail-item">
                              <dt>Merchant</dt>
                              <dd>{d().merchant?.name || "—"}</dd>
                            </div>
                            <div class="txn-detail-item">
                              <dt>Original merchant</dt>
                              <dd>{d().original_merchant || "—"}</dd>
                            </div>
                            <div class="txn-detail-item">
                              <dt>Account</dt>
                              <dd>{formatAccount(d())}</dd>
                            </div>
                            <div class="txn-detail-item">
                              <dt>Category</dt>
                              <dd>{d().category?.name || "—"}</dd>
                            </div>
                            <Show when={d().original_category}>
                              {(origCat) => (
                                <div class="txn-detail-item">
                                  <dt>Original category</dt>
                                  <dd>{origCat().name}</dd>
                                </div>
                              )}
                            </Show>
                            <div class="txn-detail-item">
                              <dt>Plaid description</dt>
                              <dd>{d().plaid_name || "—"}</dd>
                            </div>
                            <div class="txn-detail-item">
                              <dt>Status</dt>
                              <dd>
                                <div class="txn-flags">
                                  <StatusBadge tone={d().pending ? "warn" : "ok"}>
                                    {d().pending ? "Pending" : "Posted"}
                                  </StatusBadge>
                                  <Show when={d().is_recurring}>
                                    <StatusBadge tone="muted">Recurring</StatusBadge>
                                  </Show>
                                  <Show when={d().hide_from_reports}>
                                    <StatusBadge tone="muted">Hidden</StatusBadge>
                                  </Show>
                                </div>
                              </dd>
                            </div>
                            <div class="txn-detail-item txn-detail-wide">
                              <dt>Notes</dt>
                              <dd>{d().notes || "—"}</dd>
                            </div>
                            <div class="txn-detail-item txn-detail-wide">
                              <dt>Tags</dt>
                              <dd>
                                <Show when={(d().tags?.length ?? 0) > 0} fallback="—">
                                  <div class="txn-tags">
                                    <For each={d().tags ?? []}>
                                      {(tag) => (
                                        <StatusBadge tone="muted" showIcon={false}>
                                          {tag.name}
                                        </StatusBadge>
                                      )}
                                    </For>
                                  </div>
                                </Show>
                              </dd>
                            </div>
                          </dl>

                          <Show when={(d().splits?.length ?? 0) === 0}>
                            <div class="txn-splits">
                              <h4>Splits</h4>
                              <p class="empty-state">Not split.</p>
                            </div>
                          </Show>
                        </>
                      )}
                    </Show>
                  </aside>
                </>
              )}
            </Show>
          </div>
        </div>
      </Show>

      <Show when={activeTab() === "categories"}>
        <div
          id="panel-categories"
          role="tabpanel"
          aria-labelledby="tab-categories"
          class="txn-panel"
        >
          <div class="category-toolbar">
            <label class="txn-checkbox-label" for="cat-include-disabled">
              <input
                id="cat-include-disabled"
                type="checkbox"
                checked={draftIncludeDisabled()}
                onChange={(e) => {
                  const next = e.currentTarget.checked;
                  setDraftIncludeDisabled(next);
                  void fetchCategories(next);
                }}
              />
              Include disabled categories
            </label>
            <button
              type="button"
              class="btn-secondary"
              disabled={categoriesLoading()}
              onClick={() => void fetchCategories(includeDisabled())}
            >
              {categoriesLoading() ? "Refreshing…" : "Refresh"}
            </button>
          </div>

          <Show when={categoriesBanner()}>
            {(banner) =>
              renderBanner(banner, "Categories", () => {
                setDraftIncludeDisabled(lastRequestedIncludeDisabled);
                void fetchCategories(lastRequestedIncludeDisabled);
              })
            }
          </Show>

          <Show when={categoriesLoading() && !categoriesData()}>
            <LoadingSkeleton label="Loading categories…" rows={4} />
          </Show>

          <Show when={categoriesData()}>
            {(cats) => (
              <>
                <div class="card">
                  <div class="category-summary">
                    <span class="tabular">
                      <strong>{cats().eligible_count}</strong> eligible of{" "}
                      <strong>{cats().total_count}</strong> total
                    </span>
                    <Show
                      when={cats().excluded_categories.length > 0}
                      fallback={<span class="meta-label">No excluded categories configured.</span>}
                    >
                      <div class="excluded-list">
                        <span class="meta-label">Excluded:</span>
                        <For each={cats().excluded_categories}>
                          {(name) => <StatusBadge tone="warn">{name}</StatusBadge>}
                        </For>
                      </div>
                    </Show>
                  </div>
                </div>

                <Show
                  when={cats().categories.length > 0}
                  fallback={<p class="empty-state">No categories returned.</p>}
                >
                  <ScrollRegion label="Monarch categories table">
                    <table class="txn-table">
                      <thead>
                        <tr>
                          <th scope="col">Category</th>
                          <th scope="col">Group</th>
                          <th scope="col">Type</th>
                          <th scope="col">Status</th>
                        </tr>
                      </thead>
                      <tbody>
                        <For each={cats().categories}>
                          {(cat) => (
                            <tr>
                              <td>{cat.icon ? `${cat.icon} ${cat.name}` : cat.name}</td>
                              <td>
                                {cat.group?.name || "—"}
                                <Show when={cat.group?.type}>
                                  {(gType) => <span class="meta-label"> ({gType()})</span>}
                                </Show>
                              </td>
                              <td>{cat.is_system_category ? "System" : "Custom"}</td>
                              <td>
                                <div class="txn-flags">
                                  <StatusBadge
                                    tone={cat.eligible ? "ok" : "warn"}
                                    variant={cat.eligible ? "inline" : "pill"}
                                  >
                                    {cat.eligible ? "Eligible" : "Excluded"}
                                  </StatusBadge>
                                  <Show when={cat.is_disabled}>
                                    <StatusBadge tone="muted" variant="inline">
                                      Disabled
                                    </StatusBadge>
                                  </Show>
                                </div>
                              </td>
                            </tr>
                          )}
                        </For>
                      </tbody>
                    </table>
                  </ScrollRegion>
                </Show>
              </>
            )}
          </Show>
        </div>
      </Show>
    </section>
  );
}
