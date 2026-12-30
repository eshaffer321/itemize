import { createMemo, createSignal, For, onSettled, Show } from "solid-js";
import { ApiError, isUnauthorizedError } from "../../api";
import { ConfidencePill } from "../../components/ConfidencePill";
import { EmptyLedgerState } from "../../components/EmptyLedgerState";
import { ChevronRightIcon, StatusIcon } from "../../components/Icons";
import { LoadingSkeleton } from "../../components/LoadingSkeleton";
import { ProviderMark } from "../../components/ProviderMark";
import { ScrollRegion } from "../../components/ScrollRegion";
import { SplitBar, type SplitBarSegment } from "../../components/SplitBar";
import { badgeClassToTone, StatusBadge } from "../../components/StatusBadge";
import { formatCurrency, formatDuration, formatTimestamp } from "../../format";
import { onEscapeKey } from "../../keyboard";
import { Link } from "../../router";
import {
  type CategoryItemResponse,
  ErrCodeMonarchAuthFailed,
  ErrCodeProposalAlreadyApplied,
  ErrCodeProposalExpired,
  ErrCodeProposalNotStaged,
  ErrCodeProposalStale,
  type FormattedItemReport,
  type FormattedOrderReport,
  type MultiSyncResultResponse,
  type ProviderTargetResponse,
  type SkippedTarget,
  type SourceCounts,
  type StagedProposalResponse,
  type StartMultiSyncRequest,
  type StartSyncRequest,
  type StartSyncResponse,
  type SyncItemOverrideRequest,
  type SyncJobResponse,
  type SyncResultResponse,
  type SyncRunListResponse,
} from "../../types.generated";
import { listEligibleCategories, upsertCacheOverride } from "../cache/api";
import { ordersNeedsReviewHref, ordersRunHref } from "../orders/links";
import {
  applySyncProposal,
  cancelSyncJob,
  getSyncJob,
  listActiveSyncJobs,
  listProviders,
  listRuns,
  listSyncJobs,
  startMultiSync,
  startSync,
} from "./api";
import "./sync.css";

const KNOWN_PROVIDERS = ["walmart", "costco", "amazon", "target", "homedepot"] as const;
const PROVIDER_DISPLAY_LABELS: Record<string, string> = {
  walmart: "Walmart",
  costco: "Costco",
  amazon: "Amazon",
  target: "Target",
  homedepot: "Home Depot",
};
const POLL_INTERVAL_MS = 1000;
const RUNS_PAGE_SIZE = 20;

function providerDisplayLabel(provider: string): string {
  return PROVIDER_DISPLAY_LABELS[provider.toLowerCase()] ?? provider;
}

type SyncMode = "single" | "multi";
type RunDryFilter = "all" | "true" | "false";

type ProvidersLoadResult =
  | { kind: "ok"; targets: ProviderTargetResponse[] }
  | { kind: "unavailable"; message: string }
  | { kind: "error"; message: string };

interface InitialPrefill {
  provider?: string;
  account?: string;
  days?: string;
  maxOrders?: string;
  orderId?: string;
}

function formatTargetLabel(provider: string, account?: string): string {
  return account ? `${provider}:${account}` : provider;
}

function isAbortError(err: unknown): boolean {
  return (
    (err instanceof DOMException && err.name === "AbortError") ||
    (err instanceof Error && err.name === "AbortError")
  );
}

function isProposalReady(status: string | undefined): boolean {
  return status === "ready" || status === "staged";
}

function isProposalRenderable(
  proposal: StagedProposalResponse | undefined,
  hasApplyError: boolean,
): boolean {
  if (!proposal) {
    return false;
  }
  if (hasApplyError) {
    return true;
  }
  return (
    isProposalReady(proposal.status) ||
    proposal.status === "applying" ||
    proposal.status === "applied" ||
    proposal.status === "expired" ||
    proposal.status === "failed"
  );
}

function isTerminalStatus(status: string): boolean {
  const norm = status.toLowerCase();
  return norm === "completed" || norm === "failed" || norm === "cancelled";
}

function jobStatusClass(status: string): string {
  switch (status.toLowerCase()) {
    case "completed":
    case "success":
      return "badge-ok";
    case "running":
    case "pending":
      return "badge-warn";
    case "completed_with_errors":
    case "failed":
    case "error":
      return "badge-fail";
    default:
      return "badge-muted";
  }
}

function outcomeBadgeClass(outcome: string): string {
  switch (outcome.toLowerCase()) {
    case "processed":
    case "reconciled":
    case "refund":
    case "refund_group":
      return "badge-ok";
    case "pending":
    case "unmatched":
      return "badge-warn";
    case "error":
      return "badge-fail";
    default:
      return "badge-muted";
  }
}

function providerStatusClass(status: string): string {
  switch (status) {
    case "configured":
      return "badge-ok";
    case "not_configured":
      return "badge-warn";
    default:
      return "badge-muted";
  }
}

function parseInitialPrefill(search: string): InitialPrefill {
  const params = new URLSearchParams(search);
  const prefill: InitialPrefill = {};

  const rawProvider = params.get("provider")?.trim() ?? "";
  let rawAccount = params.get("account")?.trim() ?? "";
  if (rawProvider) {
    const colon = rawProvider.indexOf(":");
    const base = (colon >= 0 ? rawProvider.slice(0, colon) : rawProvider).trim().toLowerCase();
    const fromProvider = colon >= 0 ? rawProvider.slice(colon + 1).trim() : "";
    if ((KNOWN_PROVIDERS as readonly string[]).includes(base)) {
      prefill.provider = base;
      if (!rawAccount && fromProvider) {
        rawAccount = fromProvider;
      }
    }
  }
  if (prefill.provider && rawAccount && !/[\r\n]/.test(rawAccount)) {
    prefill.account = rawAccount;
  }

  const rawDays = (params.get("days") ?? params.get("lookback_days") ?? "").trim();
  if (/^\d+$/.test(rawDays)) {
    const parsedDays = Number(rawDays);
    if (parsedDays >= 1 && parsedDays <= 365) {
      prefill.days = String(parsedDays);
    }
  }

  const rawMax = (params.get("max_orders") ?? "").trim();
  if (/^\d+$/.test(rawMax)) {
    const parsedMax = Number(rawMax);
    if (parsedMax >= 0 && parsedMax <= 1000) {
      prefill.maxOrders = String(parsedMax);
    }
  }

  const rawOrderId = params.get("order_id")?.trim() ?? "";
  if (prefill.provider && rawOrderId && !/[\r\n]/.test(rawOrderId)) {
    prefill.orderId = rawOrderId;
  }

  return prefill;
}

function parseIntField(raw: string, min: number, max: number, label: string): number | string {
  const trimmed = raw.trim();
  if (trimmed === "") {
    return 0;
  }
  if (!/^\d+$/.test(trimmed)) {
    return `${label} must be a whole number between ${min} and ${max}.`;
  }
  const value = Number(trimmed);
  if (!Number.isSafeInteger(value) || value < min || value > max) {
    return `${label} must be between ${min} and ${max}.`;
  }
  return value;
}

function parseTargetList(raw: string): string[] {
  return raw
    .split(",")
    .map((part) => part.trim())
    .filter((part) => part.length > 0);
}

function formatLaunchError(err: unknown): { message: string; isConflict: boolean } {
  if (err instanceof ApiError) {
    if (err.status === 409 && err.code === "sync_conflict") {
      return {
        message: `Another sync is already running: ${err.message}`,
        isConflict: true,
      };
    }
    if (err.status === 503) {
      return {
        message: `Sync is currently unavailable: ${err.message}`,
        isConflict: false,
      };
    }
    if (err.status === 400) {
      return {
        message: `Invalid sync request: ${err.message}`,
        isConflict: false,
      };
    }
    return {
      message: err.message,
      isConflict: false,
    };
  }
  return {
    message: err instanceof Error ? err.message : String(err),
    isConflict: false,
  };
}

function sortJobsNewestFirst(jobs: readonly SyncJobResponse[]): SyncJobResponse[] {
  if (jobs.length <= 1) {
    return [...jobs];
  }
  const keyed = jobs.map((job) => ({ job, ts: Date.parse(job.started_at) }));
  keyed.sort((a, b) => {
    if (Number.isFinite(a.ts) && Number.isFinite(b.ts) && a.ts !== b.ts) {
      return b.ts - a.ts;
    }
    return b.job.job_id.localeCompare(a.job.job_id);
  });
  return keyed.map((entry) => entry.job);
}

function upsertJob(list: readonly SyncJobResponse[], job: SyncJobResponse): SyncJobResponse[] {
  const next = list.filter((entry) => entry.job_id !== job.job_id);
  next.push(job);
  return sortJobsNewestFirst(next);
}

async function fetchProvidersSafe(): Promise<ProvidersLoadResult> {
  try {
    const res = await listProviders();
    return { kind: "ok", targets: res.providers };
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

function SourceCountsBar(props: { sources: SourceCounts; reviewThreshold?: number }) {
  return (
    <div class="sync-source-bar tabular">
      <span>Sources:</span>
      <StatusBadge tone="muted">rules {props.sources.rules}</StatusBadge>
      <StatusBadge tone="muted">cache {props.sources.cache}</StatusBadge>
      <StatusBadge tone="muted">user {props.sources.user}</StatusBadge>
      <StatusBadge tone="muted">llm {props.sources.llm}</StatusBadge>
      <Show when={props.sources.unassigned > 0}>
        <StatusBadge tone="warn">unassigned {props.sources.unassigned}</StatusBadge>
      </Show>
      <Show when={props.sources.low_confidence > 0}>
        <StatusBadge tone="warn">low confidence {props.sources.low_confidence}</StatusBadge>
        <Link href={ordersNeedsReviewHref()} class="order-link">
          Review queue
        </Link>
      </Show>
      <Show when={props.reviewThreshold !== undefined}>
        <span>review threshold {Math.round((props.reviewThreshold ?? 0) * 100)}%</span>
      </Show>
    </div>
  );
}

interface StagedOverrideEntry {
  order_id: string;
  provider?: string;
  account?: string;
  kind: "order" | "refund";
  item_name: string;
  item_index?: number;
  category_id: string;
  category_name: string;
}

const EMPTY_OVERRIDES: Record<string, StagedOverrideEntry> = {};

interface DryRunOverrideContext {
  canStage: boolean;
  isApplying: () => boolean;
  categories: () => CategoryItemResponse[] | null;
  categoryMap: () => ReadonlyMap<string, CategoryItemResponse>;
  categoriesLoading: () => boolean;
  overrides: () => Record<string, StagedOverrideEntry>;
  savingCacheKey: () => string | null;
  onEnsureCategories: () => void;
  onStageOverride: (key: string, entry: StagedOverrideEntry) => void;
  onClearOverride: (key: string) => void;
  onSaveToCache: (
    key: string,
    itemName: string,
    categoryId: string,
    categoryName: string,
  ) => Promise<boolean>;
}

function reportOverrideKind(outcome: string): "order" | "refund" {
  const norm = outcome.toLowerCase();
  return norm === "refund" || norm === "refund_group" ? "refund" : "order";
}

function itemOverrideKey(
  targetProvider: string | undefined,
  targetAccount: string | undefined,
  kind: "order" | "refund",
  orderId: string,
  item: FormattedItemReport,
  fallbackIdx: number,
): string {
  const idx = item.item_index ?? fallbackIdx;
  const target = `${targetProvider ?? ""}:${targetAccount ?? ""}`;
  return `${target}::${kind}::${orderId}::${idx}::${item.name}`;
}

function isActionableOutcome(outcome: string): boolean {
  const norm = outcome.toLowerCase();
  return norm === "processed" || norm === "refund" || norm === "refund_group";
}

function formatApplyError(err: unknown): { message: string; shouldRefresh: boolean } {
  if (err instanceof ApiError) {
    if (err.status === 409) {
      switch (err.code) {
        case ErrCodeProposalExpired:
          return {
            message: `Staged dry-run expired: ${err.message}`,
            shouldRefresh: true,
          };
        case ErrCodeProposalAlreadyApplied:
          return {
            message: `Proposal already applied: ${err.message}`,
            shouldRefresh: true,
          };
        case ErrCodeProposalStale:
          return {
            message: `Staged dry-run is stale: ${err.message}`,
            shouldRefresh: true,
          };
        case ErrCodeProposalNotStaged:
          return {
            message: `Not applicable: ${err.message}`,
            shouldRefresh: true,
          };
        case "sync_conflict":
          return {
            message: `Another sync is currently running: ${err.message}`,
            shouldRefresh: true,
          };
      }
    }
    if (err.status === 502 && err.code === ErrCodeMonarchAuthFailed) {
      return {
        message: `Monarch authentication failed: ${err.message}. Local API token preserved.`,
        shouldRefresh: false,
      };
    }
    return { message: err.message, shouldRefresh: false };
  }
  return {
    message: err instanceof Error ? err.message : String(err),
    shouldRefresh: false,
  };
}

function OrderReportCard(props: {
  report: FormattedOrderReport;
  overrideCtx?: DryRunOverrideContext;
  targetProvider?: string;
  targetAccount?: string;
}) {
  const [editingKey, setEditingKey] = createSignal<string | null>(null);
  const [draftCategoryId, setDraftCategoryId] = createSignal("");

  const allowItemEdit = () =>
    props.overrideCtx !== undefined && isActionableOutcome(props.report.outcome);
  const overrideKind = () => reportOverrideKind(props.report.outcome);
  const overrideOrderId = () => props.report.staged_order_id || props.report.order_id;
  const splitSegments = createMemo<SplitBarSegment[]>(() =>
    props.report.splits.map((s) => ({
      label: s.category_name,
      amount: s.amount,
      count: s.items.length,
    })),
  );

  onSettled(() =>
    onEscapeKey(() => {
      const activeKey = editingKey();
      if (activeKey === null) {
        return false;
      }
      if (props.overrideCtx?.savingCacheKey() !== activeKey) {
        setEditingKey(null);
      }
      return true;
    }),
  );

  function startEdit(key: string, currentCategoryId: string) {
    if (props.overrideCtx?.isApplying()) {
      return;
    }
    setEditingKey(key);
    setDraftCategoryId(currentCategoryId);
    props.overrideCtx?.onEnsureCategories();
  }

  return (
    <article class="sync-order-card">
      <div class="sync-order-head">
        <div class="sync-order-title">
          <StatusBadge tone={badgeClassToTone(outcomeBadgeClass(props.report.outcome))}>
            {props.report.outcome}
          </StatusBadge>
          <span class="mono nowrap">{props.report.order_id}</span>
          <Show when={props.report.group_size && props.report.group_size > 1}>
            <StatusBadge tone="muted">{props.report.group_size} grouped</StatusBadge>
          </Show>
        </div>
        <span class="tabular nowrap">{formatCurrency(props.report.order_total)}</span>
      </div>

      <div class="sync-order-meta tabular">
        <Show when={props.report.order_date}>{(date) => <span>Order date: {date()}</span>}</Show>
        <Show when={props.report.transaction_id}>
          {(txnId) => (
            <span>
              Txn: <code>{txnId()}</code>
              <Show when={props.report.transaction_amount !== undefined}>
                {" "}
                ({formatCurrency(props.report.transaction_amount ?? 0)})
              </Show>
            </span>
          )}
        </Show>
        <Show
          when={
            props.report.matched_transaction_count && props.report.matched_transaction_count > 1
          }
        >
          <span>{props.report.matched_transaction_count} matched txns</span>
        </Show>
        <Show when={props.report.reason}>{(reason) => <span>Reason: {reason()}</span>}</Show>
      </div>

      <Show when={props.report.group_items && props.report.group_items.length > 0}>
        <p class="sync-field-hint">Grouped items: {props.report.group_items?.join(", ")}</p>
      </Show>

      <Show when={props.report.splits.length > 0}>
        <Show when={props.report.splits.length > 1}>
          <SplitBar
            compact
            segments={splitSegments()}
            label={`Split allocation for ${props.report.order_id}`}
          />
        </Show>
        <div class="sync-split-list">
          <For each={props.report.splits}>
            {(split) => (
              <div class="sync-split-group">
                <div class="sync-split-head">
                  <span>{split.category_name}</span>
                  <span class="tabular">{formatCurrency(split.amount)}</span>
                </div>
                <Show when={split.items.length > 0}>
                  <ul class="sync-item-list">
                    <For each={split.items}>
                      {(item, itemIdx) => {
                        const key = createMemo(() =>
                          itemOverrideKey(
                            props.targetProvider,
                            props.targetAccount,
                            overrideKind(),
                            overrideOrderId(),
                            item,
                            itemIdx(),
                          ),
                        );
                        const isEditing = createMemo(() => editingKey() === key());
                        const isSavingThis = createMemo(
                          () => props.overrideCtx?.savingCacheKey() === key(),
                        );
                        const stagedOverride = createMemo(
                          () => props.overrideCtx?.overrides()[key()],
                        );
                        return (
                          <li class="sync-item-row">
                            <div class="sync-item-main">
                              <span>
                                {item.quantity > 1 ? `${item.quantity}x ` : ""}
                                {item.name}
                              </span>
                              <div class="sync-item-badges">
                                <Show when={item.source}>
                                  {(source) => (
                                    <StatusBadge tone="muted">
                                      {source()}
                                      <Show when={item.cache_source}>
                                        <span> ({item.cache_source})</span>
                                      </Show>
                                    </StatusBadge>
                                  )}
                                </Show>
                                <Show
                                  when={
                                    Boolean(item.confidence_unknown) ||
                                    (item.confidence !== undefined &&
                                      Number.isFinite(item.confidence))
                                  }
                                >
                                  <ConfidencePill
                                    value={item.confidence}
                                    unknown={item.confidence_unknown}
                                    needsReview={Boolean(item.needs_review) && !stagedOverride()}
                                  />
                                </Show>
                                <Show when={item.needs_review && !stagedOverride()}>
                                  <StatusBadge tone="warn">needs review</StatusBadge>
                                </Show>
                                <Show when={stagedOverride()}>
                                  {(ov) => (
                                    <StatusBadge tone="ok" variant="pill">
                                      override → {ov().category_name}
                                    </StatusBadge>
                                  )}
                                </Show>
                              </div>
                            </div>
                            <div class="sync-item-right">
                              <span class="tabular">{formatCurrency(item.price)}</span>
                              <Show when={allowItemEdit()}>
                                <Show
                                  when={isEditing()}
                                  fallback={
                                    <div class="sync-item-actions">
                                      <button
                                        type="button"
                                        class="btn-secondary sync-btn-compact"
                                        aria-label={`Edit category for ${item.name}`}
                                        disabled={props.overrideCtx?.isApplying()}
                                        onClick={() =>
                                          startEdit(
                                            key(),
                                            stagedOverride()?.category_id ??
                                              split.category_id ??
                                              "",
                                          )
                                        }
                                      >
                                        Edit
                                      </button>
                                      <Show when={stagedOverride()}>
                                        <button
                                          type="button"
                                          class="btn-secondary sync-btn-compact"
                                          aria-label={`Reset override for ${item.name}`}
                                          disabled={props.overrideCtx?.isApplying()}
                                          onClick={() => props.overrideCtx?.onClearOverride(key())}
                                        >
                                          Reset
                                        </button>
                                      </Show>
                                    </div>
                                  }
                                >
                                  <div class="sync-item-editor">
                                    <Show
                                      when={!props.overrideCtx?.categoriesLoading()}
                                      fallback={<span class="meta-label">Loading…</span>}
                                    >
                                      <select
                                        class="select sync-override-select"
                                        aria-label={`Override category for ${item.name}`}
                                        value={draftCategoryId()}
                                        disabled={props.overrideCtx?.isApplying() || isSavingThis()}
                                        onChange={(e) => setDraftCategoryId(e.currentTarget.value)}
                                      >
                                        <option value="">Select category…</option>
                                        <For each={props.overrideCtx?.categories() ?? []}>
                                          {(cat) => <option value={cat.id}>{cat.name}</option>}
                                        </For>
                                      </select>
                                      <Show when={props.overrideCtx?.canStage}>
                                        <button
                                          type="button"
                                          class="btn-primary sync-btn-compact"
                                          disabled={
                                            props.overrideCtx?.isApplying() ||
                                            !props.overrideCtx?.categoryMap().has(draftCategoryId())
                                          }
                                          onClick={() => {
                                            if (props.overrideCtx?.isApplying()) {
                                              return;
                                            }
                                            const cat = props.overrideCtx
                                              ?.categoryMap()
                                              .get(draftCategoryId());
                                            if (!cat) {
                                              return;
                                            }
                                            props.overrideCtx?.onStageOverride(key(), {
                                              order_id: overrideOrderId(),
                                              ...(props.targetProvider
                                                ? {
                                                    provider: props.targetProvider,
                                                    account: props.targetAccount ?? "",
                                                  }
                                                : {}),
                                              kind: overrideKind(),
                                              item_name: item.name,
                                              ...(item.item_index !== undefined
                                                ? { item_index: item.item_index }
                                                : {}),
                                              category_id: cat.id,
                                              category_name: cat.name,
                                            });
                                            setEditingKey(null);
                                          }}
                                        >
                                          Set override
                                        </button>
                                      </Show>
                                      <button
                                        type="button"
                                        class="btn-secondary sync-btn-compact"
                                        disabled={
                                          props.overrideCtx?.savingCacheKey() !== null ||
                                          !props.overrideCtx?.categoryMap().has(draftCategoryId())
                                        }
                                        onClick={() => {
                                          const cat = props.overrideCtx
                                            ?.categoryMap()
                                            .get(draftCategoryId());
                                          if (!cat || !props.overrideCtx) {
                                            return;
                                          }
                                          const editKey = key();
                                          void props.overrideCtx
                                            .onSaveToCache(editKey, item.name, cat.id, cat.name)
                                            .then((saved) => {
                                              if (saved && editingKey() === editKey) {
                                                setEditingKey(null);
                                              }
                                            });
                                        }}
                                      >
                                        {isSavingThis() ? "Saving…" : "Save to cache"}
                                      </button>
                                    </Show>
                                    <button
                                      type="button"
                                      class="btn-secondary sync-btn-compact"
                                      disabled={isSavingThis()}
                                      onClick={() => setEditingKey(null)}
                                    >
                                      Cancel
                                    </button>
                                  </div>
                                </Show>
                              </Show>
                            </div>
                          </li>
                        );
                      }}
                    </For>
                  </ul>
                </Show>
              </div>
            )}
          </For>
        </div>
      </Show>

      <Show when={props.report.refunds && props.report.refunds.length > 0}>
        <div class="sync-order-list">
          <For each={props.report.refunds ?? []}>
            {(refund) => (
              <OrderReportCard
                report={refund}
                overrideCtx={props.overrideCtx}
                targetProvider={props.targetProvider}
                targetAccount={props.targetAccount}
              />
            )}
          </For>
        </div>
      </Show>
    </article>
  );
}

function SingleResultReport(props: {
  result: SyncResultResponse;
  overrideCtx?: DryRunOverrideContext;
  targetProvider?: string;
  targetAccount?: string;
}) {
  return (
    <div class="sync-report">
      <dl class="counts-grid">
        <div class="count-item">
          <dt>Processed</dt>
          <dd class="count-value">{props.result.processed_count}</dd>
        </div>
        <div class="count-item">
          <dt>Skipped</dt>
          <dd class="count-value">{props.result.skipped_count}</dd>
        </div>
        <div class="count-item">
          <dt>Pending</dt>
          <dd class={["count-value", { "count-warn": props.result.pending_count > 0 }]}>
            {props.result.pending_count}
          </dd>
        </div>
        <div class="count-item">
          <dt>Unmatched</dt>
          <dd class={["count-value", { "count-warn": props.result.unmatched_count > 0 }]}>
            {props.result.unmatched_count}
          </dd>
        </div>
        <div class="count-item">
          <dt>Errors</dt>
          <dd class={["count-value", { "count-fail": props.result.error_count > 0 }]}>
            {props.result.error_count}
          </dd>
        </div>
        <Show
          when={
            (props.result.refund_processed_count ?? 0) > 0 ||
            (props.result.refund_skipped_count ?? 0) > 0
          }
        >
          <div class="count-item">
            <dt>Refunds</dt>
            <dd class="count-value">
              {props.result.refund_processed_count ?? 0}/{props.result.refund_skipped_count ?? 0}
            </dd>
          </div>
        </Show>
      </dl>

      <Show when={props.result.fetch_summary}>
        {(summary) => (
          <p class="sync-field-hint tabular">
            Fetched {summary().orders_fetched} orders · {summary().transactions_count} transactions
            · {summary().eligible_categories}/{summary().total_categories} eligible categories
            <Show when={summary().owner}>
              <span> · owner: {summary().owner}</span>
            </Show>
            <Show when={props.result.run_id !== undefined && props.result.run_id > 0}>
              <span>
                {" "}
                ·{" "}
                <Link href={ordersRunHref(props.result.run_id ?? 0)} class="order-link">
                  run #{props.result.run_id}
                </Link>
              </span>
            </Show>
          </p>
        )}
      </Show>

      <SourceCountsBar
        sources={props.result.sources}
        reviewThreshold={props.result.review_threshold}
      />

      <Show when={props.result.non_order_errors && props.result.non_order_errors.length > 0}>
        <div role="alert" class="error-banner">
          <strong>Non-order errors:</strong>
          <ul class="sync-error-list">
            <For each={props.result.non_order_errors ?? []}>{(msg) => <li>{msg}</li>}</For>
          </ul>
        </div>
      </Show>

      <Show
        when={props.result.order_reports.length > 0}
        fallback={
          <EmptyLedgerState
            variant="sync"
            compact
            message="No order reports recorded for this target."
          />
        }
      >
        <div class="sync-order-list">
          <For each={props.result.order_reports}>
            {(report) => (
              <OrderReportCard
                report={report}
                overrideCtx={props.overrideCtx}
                targetProvider={props.targetProvider}
                targetAccount={props.targetAccount}
              />
            )}
          </For>
        </div>
      </Show>
    </div>
  );
}

function SkippedTargetsList(props: { skipped: SkippedTarget[] }) {
  return (
    <Show when={props.skipped.length > 0}>
      <div>
        <h4 class="group-heading">Skipped targets</h4>
        <ul class="sync-skipped-list">
          <For each={props.skipped}>
            {(target) => (
              <li class="sync-skipped-row">
                <StatusBadge tone="muted">{target.reason}</StatusBadge>
                <ProviderMark provider={target.provider} size="sm" />
                <strong>{target.display_name}</strong>
                <span class="meta-label">
                  ({formatTargetLabel(target.provider, target.account)})
                </span>
                <Show when={target.detail}>
                  {(detail) => <span class="sync-field-hint">{detail()}</span>}
                </Show>
              </li>
            )}
          </For>
        </ul>
      </div>
    </Show>
  );
}

function MultiResultReport(props: {
  result: MultiSyncResultResponse;
  overrideCtx?: DryRunOverrideContext;
}) {
  return (
    <div class="sync-report">
      <Show when={props.result.preflight}>
        {(pf) => (
          <p class="sync-field-hint tabular">
            Preflight: {pf().eligible_categories}/{pf().total_categories} eligible Monarch
            categories
          </p>
        )}
      </Show>

      <dl class="counts-grid">
        <div class="count-item">
          <dt>Processed</dt>
          <dd class="count-value">{props.result.total_processed}</dd>
        </div>
        <div class="count-item">
          <dt>Skipped</dt>
          <dd class="count-value">{props.result.total_skipped}</dd>
        </div>
        <div class="count-item">
          <dt>Pending</dt>
          <dd class={["count-value", { "count-warn": props.result.total_pending > 0 }]}>
            {props.result.total_pending}
          </dd>
        </div>
        <div class="count-item">
          <dt>Unmatched</dt>
          <dd class={["count-value", { "count-warn": props.result.total_unmatched > 0 }]}>
            {props.result.total_unmatched}
          </dd>
        </div>
        <div class="count-item">
          <dt>Order errors</dt>
          <dd class={["count-value", { "count-fail": props.result.total_order_errors > 0 }]}>
            {props.result.total_order_errors}
          </dd>
        </div>
        <div class="count-item">
          <dt>Failed targets</dt>
          <dd class={["count-value", { "count-fail": props.result.failed_targets > 0 }]}>
            {props.result.failed_targets}
          </dd>
        </div>
        <Show
          when={
            (props.result.total_refund_processed ?? 0) > 0 ||
            (props.result.total_refund_skipped ?? 0) > 0
          }
        >
          <div class="count-item">
            <dt>Refunds</dt>
            <dd class="count-value">
              {props.result.total_refund_processed ?? 0}/{props.result.total_refund_skipped ?? 0}
            </dd>
          </div>
        </Show>
      </dl>

      <SourceCountsBar
        sources={props.result.sources}
        reviewThreshold={props.result.review_threshold}
      />

      <Show when={props.result.targets.length > 0}>
        <div class="sync-order-list">
          <For each={props.result.targets}>
            {(target) => (
              <details
                class="sync-target-report"
                open={
                  !target.ok ||
                  (target.result !== undefined &&
                    (target.result.error_count > 0 || target.result.order_reports.length > 0))
                }
              >
                <summary>
                  <span class="sync-target-summary">
                    <StatusBadge tone={target.ok ? "ok" : "fail"}>
                      {target.ok ? "OK" : "Failed"}
                    </StatusBadge>
                    <ProviderMark provider={target.provider} size="sm" />
                    <span>{target.display_name}</span>
                    <span class="meta-label">
                      ({formatTargetLabel(target.provider, target.account)})
                    </span>
                    <span class="meta-label tabular">{formatDuration(target.duration_ms)}</span>
                    <Show when={target.run_id !== undefined}>
                      <span class="meta-label tabular">run #{target.run_id}</span>
                    </Show>
                  </span>
                </summary>
                <div class="sync-target-body">
                  <Show when={target.error}>
                    {(msg) => (
                      <p role="alert" class="error-banner">
                        {msg()}
                      </p>
                    )}
                  </Show>
                  <Show when={target.fix_hint}>
                    {(hint) => (
                      <p class="check-fix">
                        <span class="fix-label">Fix:</span> {hint()}
                      </p>
                    )}
                  </Show>
                  <Show when={target.result}>
                    {(res) => (
                      <SingleResultReport
                        result={res()}
                        overrideCtx={props.overrideCtx}
                        targetProvider={target.provider}
                        targetAccount={target.account}
                      />
                    )}
                  </Show>
                </div>
              </details>
            )}
          </For>
        </div>
      </Show>

      <SkippedTargetsList skipped={props.result.skipped_targets} />
    </div>
  );
}

export function SyncView() {
  const prefill = parseInitialPrefill(window.location.search);
  const providersResult = createMemo(() => fetchProvidersSafe());

  const [mode, setMode] = createSignal<SyncMode>("single");
  const [selectedProvider, setSelectedProvider] = createSignal(prefill.provider ?? "");
  const [account, setAccount] = createSignal(prefill.account ?? "");
  const [orderId, setOrderId] = createSignal(prefill.orderId ?? "");
  const [selectedMultiTargets, setSelectedMultiTargets] = createSignal<string[]>([]);
  const [excludedMultiTargets, setExcludedMultiTargets] = createSignal<string[]>([]);
  const [multiProvidersRaw, setMultiProvidersRaw] = createSignal("");
  const [multiExcludeRaw, setMultiExcludeRaw] = createSignal("");
  const [failFast, setFailFast] = createSignal(false);

  const [dryRun, setDryRun] = createSignal(true);
  const [liveConfirmed, setLiveConfirmed] = createSignal(false);
  const [lookbackDays, setLookbackDays] = createSignal(prefill.days ?? "");
  const [maxOrders, setMaxOrders] = createSignal(prefill.maxOrders ?? "");
  const [force, setForce] = createSignal(false);
  const [noCache, setNoCache] = createSignal(false);
  const initialAdvancedOpen = Boolean(prefill.account || prefill.orderId || prefill.maxOrders);
  const [advancedOpen, setAdvancedOpen] = createSignal(initialAdvancedOpen);
  let advancedOpenSnapshot = initialAdvancedOpen;

  function setAdvancedDisclosure(open: boolean) {
    advancedOpenSnapshot = open;
    setAdvancedOpen(open);
  }

  const [launching, setLaunching] = createSignal(false);
  const [launchError, setLaunchError] = createSignal<string | null>(null);
  const [launchConflict, setLaunchConflict] = createSignal(false);
  const [validationError, setValidationError] = createSignal<string | null>(null);

  const [activeJobs, setActiveJobs] = createSignal<SyncJobResponse[]>([]);
  const [recentJobs, setRecentJobs] = createSignal<SyncJobResponse[]>([]);
  const [selectedJobId, setSelectedJobId] = createSignal<string | null>(null);
  const [jobsUnavailable, setJobsUnavailable] = createSignal<string | null>(null);
  const [jobsError, setJobsError] = createSignal<string | null>(null);
  const [pollError, setPollError] = createSignal<string | null>(null);
  const [cancellingJobIds, setCancellingJobIds] = createSignal<Record<string, boolean>>({});
  const [cancelErrors, setCancelErrors] = createSignal<Record<string, string>>({});

  const [runsFilterProvider, setRunsFilterProvider] = createSignal("");
  const [runsFilterDryRun, setRunsFilterDryRun] = createSignal<RunDryFilter>("all");
  const [runsData, setRunsData] = createSignal<SyncRunListResponse | null>(null);
  const [runsLoading, setRunsLoading] = createSignal(true);
  const [runsError, setRunsError] = createSignal<string | null>(null);

  const [authError, setAuthError] = createSignal<ApiError | null>(null);

  // Staged dry-run category overrides & confirm-apply state (keyed by dry-run job_id)
  const [eligibleCategories, setEligibleCategories] = createSignal<CategoryItemResponse[] | null>(
    null,
  );
  const [categoriesLoading, setCategoriesLoading] = createSignal(false);
  const [categoriesError, setCategoriesError] = createSignal<string | null>(null);
  const [stagedOverridesByJob, setStagedOverridesByJob] = createSignal<
    Record<string, Record<string, StagedOverrideEntry>>
  >({});
  const [saveOverridesToCache, setSaveOverridesToCache] = createSignal(true);
  const [confirmApplyJobId, setConfirmApplyJobId] = createSignal<string | null>(null);
  const [applyingJobId, setApplyingJobId] = createSignal<string | null>(null);
  const [applyError, setApplyError] = createSignal<{ jobId: string; message: string } | null>(null);
  const [sourceRefreshErrors, setSourceRefreshErrors] = createSignal<Record<string, string>>({});
  const [refreshingSourceId, setRefreshingSourceId] = createSignal<string | null>(null);
  const [cacheOverrideNotice, setCacheOverrideNotice] = createSignal<string | null>(null);
  const [cacheOverrideError, setCacheOverrideError] = createSignal<string | null>(null);
  const [savingCacheKey, setSavingCacheKey] = createSignal<string | null>(null);

  let disposed = false;
  let pollGeneration = 0;
  let pollTimer: ReturnType<typeof setTimeout> | undefined;
  let pollAbort: AbortController | undefined;
  let jobsAbort: AbortController | undefined;
  let jobsSeq = 0;
  let runsAbort: AbortController | undefined;
  let runsSeq = 0;
  let categoriesSeq = 0;
  let categoriesController: AbortController | undefined;
  let runsUserInFlight = false;
  let runsRefreshPending = false;
  let activeJobsSnapshot: SyncJobResponse[] = [];
  let recentJobsSnapshot: SyncJobResponse[] = [];
  let selectedJobIdSnapshot: string | null = null;
  let runsProviderSnapshot = "";
  let runsDryRunSnapshot: RunDryFilter = "all";
  let runsOffsetSnapshot = 0;
  let runsFilterProviderDraft = "";
  let runsFilterDryRunDraft: RunDryFilter = "all";
  let lastRunsRequest: { provider: string; dryRun: RunDryFilter; offset: number } = {
    provider: "",
    dryRun: "all",
    offset: 0,
  };

  function commitActiveJobs(next: SyncJobResponse[]) {
    activeJobsSnapshot = next;
    setActiveJobs(next);
  }

  function commitRecentJobs(next: SyncJobResponse[]) {
    recentJobsSnapshot = next;
    setRecentJobs(next);
  }

  function commitSelectedJobId(id: string | null) {
    selectedJobIdSnapshot = id;
    setSelectedJobId(id);
  }

  // Propagate 401 unauthorized from imperative requests to App's <Errored>.
  const authGuard = createMemo(() => {
    const err = authError();
    if (err) {
      throw err;
    }
    return null;
  });

  const providerTargets = createMemo(() => {
    const res = providersResult();
    return res.kind === "ok" ? res.targets : [];
  });

  const providersUnavailable = createMemo(() => {
    const res = providersResult();
    return res.kind === "unavailable" ? res.message : undefined;
  });

  const providersLoadError = createMemo(() => {
    const res = providersResult();
    return res.kind === "error" ? res.message : undefined;
  });

  const providerNames = createMemo(() => {
    const targets = providerTargets();
    if (targets.length === 0) {
      return [...KNOWN_PROVIDERS];
    }
    const seen = new Set<string>();
    const names: string[] = [];
    for (const t of targets) {
      if (!seen.has(t.provider)) {
        seen.add(t.provider);
        names.push(t.provider);
      }
    }
    return names;
  });

  const effectiveProvider = createMemo(() => {
    const current = selectedProvider();
    const names = providerNames();
    if (current && names.includes(current)) {
      return current;
    }
    const configured = providerTargets().find((t) => t.enabled && t.configured);
    if (configured) {
      return configured.provider;
    }
    return names[0] ?? "walmart";
  });

  const selectedProviderTargets = createMemo(() =>
    providerTargets().filter((t) => t.provider === effectiveProvider()),
  );

  const selectedProviderSupportsAccounts = createMemo(() => {
    const matches = selectedProviderTargets();
    if (matches.length > 0) {
      return matches.some((t) => t.supports_accounts);
    }
    const name = effectiveProvider();
    return name === "costco" || name === "amazon" || name === "target";
  });

  const discoveredAccounts = createMemo(() => {
    const seen = new Set<string>();
    const list: string[] = [];
    for (const target of selectedProviderTargets()) {
      const acct = target.account?.trim();
      if (acct && !seen.has(acct)) {
        seen.add(acct);
        list.push(acct);
      }
    }
    return list;
  });

  const isWalmart = createMemo(() => effectiveProvider() === "walmart");

  const providerStatusByName = createMemo(() => {
    const map = new Map<string, "ok" | "warn" | "muted">();
    for (const target of providerTargets()) {
      const prev = map.get(target.provider);
      if (target.status === "configured") {
        map.set(target.provider, "ok");
      } else if (target.status === "not_configured" && prev !== "ok") {
        map.set(target.provider, "warn");
      } else if (!prev) {
        map.set(target.provider, "muted");
      }
    }
    return map;
  });

  const activeProviderTarget = createMemo(() => {
    const matches = selectedProviderTargets();
    if (matches.length === 0) {
      return undefined;
    }
    const acct = account().trim();
    if (acct) {
      return matches.find((t) => (t.account ?? "") === acct);
    }
    return matches.length === 1 ? matches[0] : undefined;
  });

  const hasAmbiguousDefaultAccount = createMemo(
    () => account().trim() === "" && selectedProviderTargets().length > 1,
  );

  const selectedJob = createMemo(() => {
    const id = selectedJobId();
    const recent = recentJobs();
    if (id) {
      const found = recent.find((job) => job.job_id === id);
      if (found) {
        return found;
      }
    }
    return recent[0];
  });

  function clearPollTimer() {
    if (pollTimer !== undefined) {
      clearTimeout(pollTimer);
      pollTimer = undefined;
    }
  }

  function invalidateJobsRefresh() {
    jobsSeq++;
    jobsAbort?.abort();
    jobsAbort = undefined;
  }

  function stopPolling() {
    pollGeneration++;
    clearPollTimer();
    pollAbort?.abort();
    pollAbort = undefined;
  }

  function handleTerminalJob(job: SyncJobResponse) {
    commitActiveJobs(activeJobsSnapshot.filter((item) => item.job_id !== job.job_id));
    commitRecentJobs(upsertJob(recentJobsSnapshot, job));
    setCancelErrors((prev) => {
      if (!(job.job_id in prev)) {
        return prev;
      }
      const next = { ...prev };
      delete next[job.job_id];
      return next;
    });
    if (!selectedJobIdSnapshot || selectedJobIdSnapshot === job.job_id) {
      commitSelectedJobId(job.job_id);
    }
  }

  async function refreshSourceProposal(sourceId: string) {
    setRefreshingSourceId(sourceId);
    setSourceRefreshErrors((prev) => {
      if (!(sourceId in prev)) {
        return prev;
      }
      const next = { ...prev };
      delete next[sourceId];
      return next;
    });
    try {
      const refreshed = await getSyncJob(sourceId);
      if (disposed) {
        return;
      }
      commitRecentJobs(upsertJob(recentJobsSnapshot, refreshed));
    } catch (err) {
      if (disposed || isAbortError(err)) {
        return;
      }
      if (isUnauthorizedError(err)) {
        stopPolling();
        setAuthError(err);
        return;
      }
      setSourceRefreshErrors((prev) => ({
        ...prev,
        [sourceId]: err instanceof Error ? err.message : String(err),
      }));
    } finally {
      if (!disposed) {
        setRefreshingSourceId((cur) => (cur === sourceId ? null : cur));
      }
    }
  }

  async function pollOnce(gen: number) {
    if (disposed || gen !== pollGeneration) {
      return;
    }
    const jobsToPoll = activeJobsSnapshot;
    if (jobsToPoll.length === 0) {
      return;
    }

    const controller = new AbortController();
    pollAbort = controller;

    let anyFinished = false;
    const finishedSourceJobIds: string[] = [];
    let shouldContinue = true;

    const outcomes = await Promise.allSettled(
      jobsToPoll.map((job) => getSyncJob(job.job_id, controller.signal)),
    );

    if (disposed || gen !== pollGeneration || controller.signal.aborted) {
      return;
    }

    let transientError: string | null = null;
    for (let i = 0; i < outcomes.length; i++) {
      const outcome = outcomes[i];
      const job = jobsToPoll[i];
      if (!outcome || !job) {
        continue;
      }
      if (outcome.status === "fulfilled") {
        const updated = outcome.value;
        if (isTerminalStatus(updated.status)) {
          anyFinished = true;
          if (updated.source_job_id) {
            finishedSourceJobIds.push(updated.source_job_id);
          }
          handleTerminalJob(updated);
        } else if (!recentJobsSnapshot.some((entry) => entry.job_id === updated.job_id)) {
          commitActiveJobs(upsertJob(activeJobsSnapshot, updated));
        }
        continue;
      }

      const err = outcome.reason;
      if (isAbortError(err)) {
        continue;
      }
      if (isUnauthorizedError(err)) {
        stopPolling();
        setAuthError(err);
        shouldContinue = false;
        return;
      }
      if (err instanceof ApiError && err.status === 404) {
        commitActiveJobs(activeJobsSnapshot.filter((entry) => entry.job_id !== job.job_id));
        transientError = `Job ${job.job_id} is no longer available.`;
        continue;
      }
      transientError = err instanceof Error ? err.message : String(err);
    }

    setPollError(transientError);

    if (anyFinished) {
      void loadRuns(undefined, false);
      for (const sourceId of finishedSourceJobIds) {
        void refreshSourceProposal(sourceId);
      }
    }

    if (shouldContinue && !disposed && gen === pollGeneration && activeJobsSnapshot.length > 0) {
      clearPollTimer();
      pollTimer = setTimeout(() => {
        pollTimer = undefined;
        void pollOnce(gen);
      }, POLL_INTERVAL_MS);
    }
  }

  function startPollingNow() {
    stopPolling();
    const gen = pollGeneration;
    if (disposed || activeJobsSnapshot.length === 0) {
      return;
    }
    void pollOnce(gen);
  }

  async function refreshJobs() {
    invalidateJobsRefresh();
    const controller = new AbortController();
    jobsAbort = controller;
    const seq = jobsSeq;

    const [activeRes, allRes] = await Promise.allSettled([
      listActiveSyncJobs(controller.signal),
      listSyncJobs(controller.signal),
    ]);
    if (disposed || seq !== jobsSeq || controller.signal.aborted) {
      return;
    }

    if (
      (activeRes.status === "rejected" && isUnauthorizedError(activeRes.reason)) ||
      (allRes.status === "rejected" && isUnauthorizedError(allRes.reason))
    ) {
      const err =
        activeRes.status === "rejected" && isUnauthorizedError(activeRes.reason)
          ? activeRes.reason
          : allRes.status === "rejected"
            ? (allRes.reason as ApiError)
            : null;
      if (err) {
        stopPolling();
        setAuthError(err);
      }
      return;
    }

    let unavailableMsg: string | null = null;
    let loadErrorMsg: string | null = null;
    const recordFailure = (reason: unknown) => {
      if (isAbortError(reason)) {
        return;
      }
      if (reason instanceof ApiError && reason.status === 503) {
        unavailableMsg = reason.message;
      } else if (reason instanceof ApiError && reason.status === 404) {
        unavailableMsg = "Sync endpoints are not mounted on this server.";
      } else {
        loadErrorMsg = reason instanceof Error ? reason.message : String(reason);
      }
    };

    const anyFailed = allRes.status === "rejected" || activeRes.status === "rejected";
    const nextActive = new Map<string, SyncJobResponse>();
    const nextRecent = new Map<string, SyncJobResponse>();

    for (const existing of recentJobsSnapshot) {
      nextRecent.set(existing.job_id, existing);
    }
    if (anyFailed) {
      for (const existing of activeJobsSnapshot) {
        nextActive.set(existing.job_id, existing);
      }
    }

    if (allRes.status === "fulfilled") {
      for (const job of allRes.value.jobs) {
        if (isTerminalStatus(job.status)) {
          nextRecent.set(job.job_id, job);
        } else {
          nextActive.set(job.job_id, job);
        }
      }
    } else {
      recordFailure(allRes.reason);
    }

    if (activeRes.status === "fulfilled") {
      for (const job of activeRes.value.jobs) {
        if (isTerminalStatus(job.status)) {
          nextRecent.set(job.job_id, job);
        } else {
          nextActive.set(job.job_id, job);
        }
      }
    } else {
      recordFailure(activeRes.reason);
    }

    for (const id of nextRecent.keys()) {
      nextActive.delete(id);
    }

    const anyBecameTerminal = activeJobsSnapshot.some((job) => nextRecent.has(job.job_id));

    setJobsUnavailable(unavailableMsg);
    setJobsError(loadErrorMsg);

    const activeList = sortJobsNewestFirst([...nextActive.values()]);
    const recentList = sortJobsNewestFirst([...nextRecent.values()]);
    commitActiveJobs(activeList);
    commitRecentJobs(recentList);

    if (!selectedJobIdSnapshot && recentList[0]) {
      commitSelectedJobId(recentList[0].job_id);
    }

    if (anyBecameTerminal) {
      void loadRuns(undefined, false);
    }

    if (activeList.length > 0) {
      startPollingNow();
    } else {
      stopPolling();
      if (!anyFailed) {
        setPollError(null);
      }
    }
  }

  function hasUnappliedRunsFilter(): boolean {
    return (
      runsFilterProviderDraft !== runsProviderSnapshot ||
      runsFilterDryRunDraft !== runsDryRunSnapshot
    );
  }

  function paginateRuns(targetOffset: number) {
    const offset = hasUnappliedRunsFilter() ? 0 : targetOffset;
    void loadRuns({
      provider: runsFilterProviderDraft,
      dryRun: runsFilterDryRunDraft,
      offset,
    });
  }

  async function loadRuns(
    overrides?: {
      provider?: string;
      dryRun?: RunDryFilter;
      offset?: number;
    },
    trackRequest = true,
  ) {
    if (!trackRequest && runsUserInFlight) {
      runsRefreshPending = true;
      return;
    }

    runsAbort?.abort();
    const controller = new AbortController();
    runsAbort = controller;
    const seq = ++runsSeq;
    runsUserInFlight = trackRequest;

    const preserveError =
      !trackRequest &&
      (hasUnappliedRunsFilter() || lastRunsRequest.offset !== runsOffsetSnapshot) &&
      runsError() !== null;
    setRunsLoading(true);
    if (!preserveError) {
      setRunsError(null);
    }

    const provider = overrides?.provider ?? runsProviderSnapshot;
    const dryFilter = overrides?.dryRun ?? runsDryRunSnapshot;
    const offset = overrides?.offset ?? runsOffsetSnapshot;
    if (trackRequest) {
      lastRunsRequest = { provider, dryRun: dryFilter, offset };
    }
    try {
      const data = await listRuns(
        {
          provider: provider || undefined,
          dry_run: dryFilter === "all" ? undefined : dryFilter === "true",
          limit: RUNS_PAGE_SIZE,
          offset,
        },
        controller.signal,
      );
      if (disposed || seq !== runsSeq || controller.signal.aborted) {
        return;
      }
      runsProviderSnapshot = provider;
      runsDryRunSnapshot = dryFilter;
      runsOffsetSnapshot = data.offset;
      setRunsData(data);
    } catch (err) {
      if (disposed || seq !== runsSeq || isAbortError(err) || controller.signal.aborted) {
        return;
      }
      if (isUnauthorizedError(err)) {
        runsRefreshPending = false;
        stopPolling();
        setAuthError(err);
        return;
      }
      if (!preserveError) {
        setRunsError(err instanceof Error ? err.message : String(err));
      }
    } finally {
      if (!disposed && seq === runsSeq) {
        runsUserInFlight = false;
        if (runsRefreshPending) {
          runsRefreshPending = false;
          void loadRuns(undefined, false);
        } else {
          setRunsLoading(false);
        }
      }
    }
  }

  onSettled(() => {
    void refreshJobs();
    void loadRuns();
    const offEscape = onEscapeKey(() => {
      if (confirmApplyJobId() !== null) {
        if (applyingJobId() === null) {
          setConfirmApplyJobId(null);
        }
        return true;
      }
      return false;
    });

    return () => {
      disposed = true;
      stopPolling();
      invalidateJobsRefresh();
      runsAbort?.abort();
      offEscape();
      runsAbort = undefined;
      categoriesController?.abort();
      categoriesController = undefined;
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
      if (disposed || seq !== categoriesSeq || isAbortError(err)) {
        return;
      }
      if (isUnauthorizedError(err)) {
        stopPolling();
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

  function makeDryRunOverrideCtx(job: SyncJobResponse): DryRunOverrideContext | undefined {
    if (!job.dry_run || job.status !== "completed") {
      return undefined;
    }
    const jobId = job.job_id;
    return {
      canStage: isProposalReady(job.staged_proposal?.status),
      isApplying: () => applyingJobId() === jobId,
      categories: eligibleCategories,
      categoryMap: eligibleCategoryMap,
      categoriesLoading,
      overrides: () => stagedOverridesByJob()[jobId] ?? EMPTY_OVERRIDES,
      savingCacheKey,
      onEnsureCategories: () => {
        void ensureEligibleCategories();
      },
      onStageOverride: (key, entry) => {
        if (applyingJobId() === jobId) {
          return;
        }
        setApplyError(null);
        setConfirmApplyJobId(null);
        setStagedOverridesByJob((prev) => ({
          ...prev,
          [jobId]: {
            ...(prev[jobId] ?? {}),
            [key]: entry,
          },
        }));
      },
      onClearOverride: (key) => {
        if (applyingJobId() === jobId) {
          return;
        }
        setConfirmApplyJobId(null);
        setStagedOverridesByJob((prev) => {
          const current = prev[jobId];
          if (!current || !(key in current)) {
            return prev;
          }
          const nextJob = { ...current };
          delete nextJob[key];
          return { ...prev, [jobId]: nextJob };
        });
      },
      onSaveToCache: (key, itemName, categoryId, categoryName) =>
        handleSaveDryRunCacheOverride(key, itemName, categoryId, categoryName),
    };
  }

  const selectedJobOverrideCtx = createMemo(() => {
    const job = selectedJob();
    return job ? makeDryRunOverrideCtx(job) : undefined;
  });

  async function handleSaveDryRunCacheOverride(
    key: string,
    itemName: string,
    categoryId: string,
    categoryName: string,
  ): Promise<boolean> {
    if (savingCacheKey() !== null) {
      return false;
    }
    setSavingCacheKey(key);
    setCacheOverrideError(null);
    setCacheOverrideNotice(null);
    try {
      const res = await upsertCacheOverride({
        item_name: itemName,
        category_id: categoryId,
        category_name: categoryName,
      });
      if (disposed) {
        return false;
      }
      setCacheOverrideNotice(
        `Saved user cache override for "${res.entry.item_name}" → ${res.entry.category_name}.`,
      );
      return true;
    } catch (err) {
      if (disposed) {
        return false;
      }
      if (isUnauthorizedError(err)) {
        stopPolling();
        setAuthError(err);
        return false;
      }
      setCacheOverrideError(err instanceof Error ? err.message : String(err));
      return false;
    } finally {
      if (!disposed) {
        setSavingCacheKey(null);
      }
    }
  }

  async function handleConfirmApplyStaged(job: SyncJobResponse, proposal: StagedProposalResponse) {
    if (applyingJobId() !== null) {
      return;
    }
    setApplyingJobId(job.job_id);
    setApplyError(null);
    try {
      const overrideMap = stagedOverridesByJob()[job.job_id] ?? {};
      const overrides: SyncItemOverrideRequest[] = Object.values(overrideMap).map((ov) => ({
        order_id: ov.order_id,
        ...(ov.provider ? { provider: ov.provider } : {}),
        ...(ov.account !== undefined ? { account: ov.account } : {}),
        kind: ov.kind,
        item_name: ov.item_name,
        ...(ov.item_index !== undefined ? { item_index: ov.item_index } : {}),
        category_id: ov.category_id,
        category_name: ov.category_name,
      }));
      const res = await applySyncProposal(job.job_id, {
        proposal_hash: proposal.proposal_hash,
        confirm: true,
        save_overrides: saveOverridesToCache(),
        ...(overrides.length > 0 ? { overrides } : {}),
      });
      if (disposed) {
        return;
      }
      setConfirmApplyJobId(null);
      setStagedOverridesByJob((prev) => {
        if (!(job.job_id in prev)) {
          return prev;
        }
        const next = { ...prev };
        delete next[job.job_id];
        return next;
      });

      const now = new Date().toISOString();
      const placeholder: SyncJobResponse = {
        job_id: res.job_id,
        source_job_id: res.source_job_id,
        provider: res.provider,
        ...(res.account !== undefined ? { account: res.account } : {}),
        status: res.status,
        dry_run: false,
        started_at: now,
        progress: {
          current_phase: "pending",
          total_orders: 0,
          processed_orders: 0,
          skipped_orders: 0,
          errored_orders: 0,
          last_update: now,
        },
      };
      invalidateJobsRefresh();
      // Immediately reflect server-side applying state on the source dry-run
      // job so the UI does not keep showing an enabled "Ready to apply" panel
      // while the live apply job is running.
      const updatedSource: SyncJobResponse = {
        ...job,
        staged_proposal: {
          ...proposal,
          status: "applying",
          applied_job_id: res.job_id,
        },
      };
      commitRecentJobs(upsertJob(recentJobsSnapshot, updatedSource));
      commitActiveJobs(upsertJob(activeJobsSnapshot, placeholder));
      commitSelectedJobId(res.job_id);
      setJobsUnavailable(null);
      setJobsError(null);
      setPollError(null);
      startPollingNow();
    } catch (err) {
      if (disposed) {
        return;
      }
      if (isUnauthorizedError(err)) {
        stopPolling();
        setAuthError(err);
        return;
      }
      const mapped = formatApplyError(err);
      setApplyError({ jobId: job.job_id, message: mapped.message });
      setConfirmApplyJobId(null);
      if (mapped.shouldRefresh) {
        void refreshJobs();
      }
    } finally {
      if (!disposed) {
        setApplyingJobId(null);
      }
    }
  }

  function handleDryRunToggle(checked: boolean) {
    setDryRun(checked);
    setLiveConfirmed(false);
    setValidationError(null);
  }

  function handleProviderChange(nextProvider: string) {
    setSelectedProvider(nextProvider);
    setAccount("");
    setLiveConfirmed(false);
    setValidationError(null);
    if (nextProvider === "walmart") {
      setOrderId("");
    }
  }

  function toggleTargetSelection(
    targetKey: string,
    checked: boolean,
    setter: (fn: (prev: string[]) => string[]) => void,
  ) {
    setLiveConfirmed(false);
    setter((prev) => {
      if (checked) {
        return prev.includes(targetKey) ? prev : [...prev, targetKey];
      }
      return prev.filter((item) => item !== targetKey);
    });
  }

  async function launchJob(
    run: () => Promise<StartSyncResponse>,
    isDryRun: boolean,
    includeAccount: boolean,
  ) {
    setLaunching(true);
    try {
      const started = await run();
      if (disposed) {
        return;
      }
      if (!isDryRun) {
        setLiveConfirmed(false);
      }
      const now = new Date().toISOString();
      const placeholder: SyncJobResponse = {
        job_id: started.job_id,
        provider: started.provider,
        ...(includeAccount && started.account !== undefined ? { account: started.account } : {}),
        status: started.status,
        dry_run: isDryRun,
        started_at: now,
        progress: {
          current_phase: "pending",
          total_orders: 0,
          processed_orders: 0,
          skipped_orders: 0,
          errored_orders: 0,
          last_update: now,
        },
      };
      invalidateJobsRefresh();
      commitActiveJobs(upsertJob(activeJobsSnapshot, placeholder));
      commitSelectedJobId(started.job_id);
      setJobsUnavailable(null);
      setJobsError(null);
      setPollError(null);
      startPollingNow();
    } catch (err) {
      if (disposed) {
        return;
      }
      if (isUnauthorizedError(err)) {
        stopPolling();
        setAuthError(err);
        return;
      }
      const formatted = formatLaunchError(err);
      setLaunchError(formatted.message);
      setLaunchConflict(formatted.isConflict);
      if (formatted.isConflict) {
        void refreshJobs();
      }
    } finally {
      if (!disposed) {
        setLaunching(false);
      }
    }
  }

  async function handleSubmit(e: SubmitEvent) {
    e.preventDefault();
    if (launching()) {
      return;
    }

    setLaunchError(null);
    setLaunchConflict(false);
    setValidationError(null);

    const isDryRun = dryRun();
    if (!isDryRun && !liveConfirmed()) {
      setValidationError("Confirm live Monarch writes before launching a non-dry-run sync.");
      return;
    }

    const lookbackParsed = parseIntField(lookbackDays(), 1, 365, "Lookback days");
    if (typeof lookbackParsed === "string") {
      setValidationError(lookbackParsed);
      return;
    }

    const maxOrdersParsed = parseIntField(maxOrders(), 0, 1000, "Max orders");
    if (typeof maxOrdersParsed === "string") {
      setAdvancedDisclosure(true);
      setValidationError(maxOrdersParsed);
      return;
    }

    const currentMode = mode();
    if (currentMode === "single") {
      const provider = effectiveProvider();
      const trimmedOrderId = orderId().trim();
      if (provider === "walmart" && trimmedOrderId !== "") {
        setAdvancedDisclosure(true);
        setValidationError("Order ID is not supported for the walmart provider.");
        return;
      }

      const req: StartSyncRequest = {
        provider,
        dry_run: isDryRun,
        lookback_days: lookbackParsed,
        max_orders: maxOrdersParsed,
        force: force(),
        no_cache: noCache(),
        verbose: false,
        order_id: trimmedOrderId,
      };
      const trimmedAccount = account().trim();
      if (selectedProviderSupportsAccounts() && trimmedAccount) {
        req.account = trimmedAccount;
      }

      await launchJob(() => startSync(req), isDryRun, true);
      return;
    }

    const targetsList = providerTargets();
    const providers =
      targetsList.length > 0 ? selectedMultiTargets() : parseTargetList(multiProvidersRaw());
    const exclude =
      targetsList.length > 0 ? excludedMultiTargets() : parseTargetList(multiExcludeRaw());

    const req: StartMultiSyncRequest = {
      dry_run: isDryRun,
      force: force(),
      no_cache: noCache(),
      fail_fast: failFast(),
      verbose: false,
    };
    if (providers.length > 0) {
      req.providers = providers;
    }
    if (exclude.length > 0) {
      req.exclude = exclude;
    }
    if (lookbackDays().trim() !== "") {
      req.lookback_days = lookbackParsed;
    }
    if (maxOrders().trim() !== "") {
      req.max_orders = maxOrdersParsed;
    }

    await launchJob(() => startMultiSync(req), isDryRun, false);
  }

  async function handleCancelJob(jobId: string) {
    if (cancellingJobIds()[jobId]) {
      return;
    }
    setCancellingJobIds((prev) => ({ ...prev, [jobId]: true }));
    setCancelErrors((prev) => {
      if (!(jobId in prev)) {
        return prev;
      }
      const next = { ...prev };
      delete next[jobId];
      return next;
    });

    try {
      await cancelSyncJob(jobId);
      if (disposed) {
        return;
      }
      startPollingNow();
    } catch (err) {
      if (disposed) {
        return;
      }
      if (isUnauthorizedError(err)) {
        stopPolling();
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 409 && err.code === "cancel_failed") {
        setCancelErrors((prev) => ({
          ...prev,
          [jobId]: `Cancel rejected: ${err.message}`,
        }));
        startPollingNow();
        return;
      }
      setCancelErrors((prev) => ({
        ...prev,
        [jobId]: err instanceof Error ? err.message : String(err),
      }));
    } finally {
      if (!disposed) {
        setCancellingJobIds((prev) => {
          const next = { ...prev };
          delete next[jobId];
          return next;
        });
      }
    }
  }

  function runsRangeLabel(data: SyncRunListResponse): string {
    if (data.total_count === 0) {
      return "0 runs";
    }
    if (data.runs.length === 0) {
      return `Showing 0 of ${data.total_count}`;
    }
    const start = data.offset + 1;
    const end = Math.min(data.offset + data.runs.length, data.total_count);
    return `Showing ${start}–${end} of ${data.total_count}`;
  }

  const canGoPrev = () => (runsData()?.offset ?? 0) > 0;
  const canGoNext = () => {
    const data = runsData();
    if (!data) {
      return false;
    }
    return data.offset + data.runs.length < data.total_count;
  };

  const advancedActiveCount = createMemo(() => {
    let count = 0;
    if (mode() === "single" && account().trim() !== "") {
      count += 1;
    }
    if (mode() === "single" && orderId().trim() !== "") {
      count += 1;
    }
    if (maxOrders().trim() !== "") {
      count += 1;
    }
    if (force()) {
      count += 1;
    }
    if (noCache()) {
      count += 1;
    }
    if (mode() === "multi" && failFast()) {
      count += 1;
    }
    return count;
  });

  const showActiveJobsSection = createMemo(
    () => activeJobs().length > 0 || Boolean(jobsError()) || Boolean(pollError()),
  );

  return (
    <div class="sync-stack">
      {authGuard()}

      <header class="page-masthead">
        <div class="page-masthead-copy">
          <p class="page-kicker">Reconcile</p>
          <h2 id="sync-launcher-heading">Launch sync</h2>
          <p class="page-subtitle">
            Preview retailer categorizations safely with dry-run, or write reconciled splits to
            Monarch.
          </p>
        </div>
        <div class="page-masthead-actions">
          <div class="segmented-control" role="tablist" aria-label="Sync mode">
            <button
              type="button"
              role="tab"
              class="segmented-tab"
              aria-selected={mode() === "single" ? "true" : "false"}
              onClick={() => {
                setMode("single");
                setLiveConfirmed(false);
                setValidationError(null);
                setLaunchError(null);
                setLaunchConflict(false);
              }}
            >
              Single target
            </button>
            <button
              type="button"
              role="tab"
              class="segmented-tab"
              aria-selected={mode() === "multi" ? "true" : "false"}
              onClick={() => {
                setMode("multi");
                setLiveConfirmed(false);
                setValidationError(null);
                setLaunchError(null);
                setLaunchConflict(false);
              }}
            >
              Multi-target
            </button>
          </div>
        </div>
      </header>

      <section class="sync-section" aria-labelledby="sync-launcher-heading">
        <Show when={providersUnavailable()}>
          {(msg) => (
            <p role="status" class="notice-banner">
              Provider discovery unavailable: {msg()}
            </p>
          )}
        </Show>

        <Show when={providersLoadError()}>
          {(msg) => (
            <p role="alert" class="error-banner">
              Could not load providers: {msg()}
            </p>
          )}
        </Show>

        <Show when={jobsUnavailable()}>
          {(msg) => (
            <p role="status" class="notice-banner">
              Sync status unavailable: {msg()}
            </p>
          )}
        </Show>

        <form class="card sync-form" onSubmit={handleSubmit} novalidate>
          <Show
            when={mode() === "single"}
            fallback={
              <>
                <Show
                  when={providerTargets().length > 0}
                  fallback={
                    <div class="sync-field-grid">
                      <div class="field">
                        <label for="sync-multi-providers">Include targets (optional)</label>
                        <input
                          id="sync-multi-providers"
                          class="input"
                          type="text"
                          placeholder="e.g. costco, amazon:wife"
                          value={multiProvidersRaw()}
                          onInput={(e) => {
                            setMultiProvidersRaw(e.currentTarget.value);
                            setLiveConfirmed(false);
                          }}
                        />
                        <p class="sync-field-hint">Comma-separated; leave empty for all enabled.</p>
                      </div>
                      <div class="field">
                        <label for="sync-multi-exclude">Exclude targets (optional)</label>
                        <input
                          id="sync-multi-exclude"
                          class="input"
                          type="text"
                          placeholder="e.g. walmart"
                          value={multiExcludeRaw()}
                          onInput={(e) => {
                            setMultiExcludeRaw(e.currentTarget.value);
                            setLiveConfirmed(false);
                          }}
                        />
                      </div>
                    </div>
                  }
                >
                  <fieldset class="sync-fieldset">
                    <legend>Include targets (leave unchecked for all runnable)</legend>
                    <div class="sync-target-grid">
                      <For each={providerTargets()}>
                        {(target) => (
                          <label class="sync-target-option">
                            <input
                              type="checkbox"
                              checked={selectedMultiTargets().includes(target.target)}
                              onChange={(e) =>
                                toggleTargetSelection(
                                  target.target,
                                  e.currentTarget.checked,
                                  setSelectedMultiTargets,
                                )
                              }
                            />
                            <ProviderMark provider={target.provider} size="sm" />
                            <span>{target.display_name}</span>
                            <StatusBadge
                              tone={badgeClassToTone(providerStatusClass(target.status))}
                            >
                              {target.status}
                            </StatusBadge>
                          </label>
                        )}
                      </For>
                    </div>
                  </fieldset>
                  <fieldset class="sync-fieldset">
                    <legend>Exclude targets (optional)</legend>
                    <div class="sync-target-grid">
                      <For each={providerTargets()}>
                        {(target) => (
                          <label class="sync-target-option">
                            <input
                              type="checkbox"
                              checked={excludedMultiTargets().includes(target.target)}
                              onChange={(e) =>
                                toggleTargetSelection(
                                  target.target,
                                  e.currentTarget.checked,
                                  setExcludedMultiTargets,
                                )
                              }
                            />
                            <ProviderMark provider={target.provider} size="sm" />
                            <span>{target.display_name}</span>
                            <span class="meta-label">({target.target})</span>
                          </label>
                        )}
                      </For>
                    </div>
                  </fieldset>
                </Show>

                <div class="sync-primary-row">
                  <div class="field sync-lookback-field">
                    <label for="sync-lookback-days">Lookback days</label>
                    <input
                      id="sync-lookback-days"
                      class="input tabular"
                      type="text"
                      inputmode="numeric"
                      placeholder="Provider default"
                      value={lookbackDays()}
                      onInput={(e) => {
                        setLookbackDays(e.currentTarget.value);
                        setLiveConfirmed(false);
                        setValidationError(null);
                      }}
                    />
                  </div>
                </div>
              </>
            }
          >
            <div class="sync-retailer-picker-block">
              <span class="sync-picker-label">Retailer</span>
              <div class="sync-retailer-picker">
                <For each={providerNames()}>
                  {(name) => {
                    const isSelected = createMemo(() => effectiveProvider() === name);
                    const dotTone = createMemo(() => providerStatusByName().get(name) ?? "muted");
                    return (
                      <button
                        type="button"
                        class={[
                          "sync-retailer-chip",
                          { "sync-retailer-chip-active": isSelected() },
                        ]}
                        aria-pressed={isSelected() ? "true" : "false"}
                        data-provider-chip={name}
                        onClick={() => handleProviderChange(name)}
                      >
                        <ProviderMark provider={name} size="sm" />
                        <span>{providerDisplayLabel(name)}</span>
                        <span
                          class={["sync-status-dot", `sync-status-dot-${dotTone()}`]}
                          aria-hidden="true"
                        />
                      </button>
                    );
                  }}
                </For>
              </div>
            </div>

            <div class="sync-primary-row">
              <div class="field sync-provider-field">
                <label for="sync-provider">Provider</label>
                <div class="sync-provider-select-wrap">
                  <ProviderMark provider={effectiveProvider()} size="sm" />
                  <select
                    id="sync-provider"
                    class="select"
                    value={effectiveProvider()}
                    onChange={(e) => handleProviderChange(e.currentTarget.value)}
                  >
                    <For each={providerNames()}>
                      {(name) => <option value={name}>{name}</option>}
                    </For>
                  </select>
                </div>
              </div>

              <div class="field sync-lookback-field">
                <label for="sync-lookback-days">Lookback days</label>
                <input
                  id="sync-lookback-days"
                  class="input tabular"
                  type="text"
                  inputmode="numeric"
                  placeholder="14 (default)"
                  value={lookbackDays()}
                  onInput={(e) => {
                    setLookbackDays(e.currentTarget.value);
                    setLiveConfirmed(false);
                    setValidationError(null);
                  }}
                />
              </div>
            </div>

            <Show when={activeProviderTarget()}>
              {(target) => (
                <div class="sync-provider-meta sync-readiness-strip">
                  <StatusBadge tone={badgeClassToTone(providerStatusClass(target().status))}>
                    {target().status}
                  </StatusBadge>
                  <span class="tabular">
                    config lookback {target().lookback_days}d; blank single-target runs use 14d
                  </span>
                  <Show when={target().owner}>{(owner) => <span>owner: {owner()}</span>}</Show>
                  <Show when={target().detail}>{(detail) => <span>{detail()}</span>}</Show>
                  <Show when={target().fix_hint}>
                    {(hint) => (
                      <span class="check-fix">
                        <span class="fix-label">Fix:</span> {hint()}
                      </span>
                    )}
                  </Show>
                </div>
              )}
            </Show>
            <Show when={hasAmbiguousDefaultAccount()}>
              <div class="sync-provider-meta sync-readiness-strip">
                <span>
                  Select an account to view account-specific status; leaving Account blank uses the
                  server default.
                </span>
              </div>
            </Show>
          </Show>

          <div class={["sync-mode-banner", { "sync-mode-banner-live": !dryRun() }]}>
            <label class="sync-checkbox-label">
              <input
                id="sync-dry-run"
                type="checkbox"
                checked={dryRun()}
                onChange={(e) => handleDryRunToggle(e.currentTarget.checked)}
              />
              <span>Dry run (no Monarch writes)</span>
            </label>
            <Show
              when={dryRun()}
              fallback={
                <span class="sync-mode-hint sync-mode-hint-live">
                  <StatusIcon tone="warn" class="sync-mode-icon" />
                  <span>
                    {liveConfirmed()
                      ? "Live write mode · Confirmed"
                      : "Live write mode · Confirmation required"}
                  </span>
                </span>
              }
            >
              <span class="sync-mode-hint">
                <StatusIcon tone="ok" class="sync-mode-icon" />
                <span>Dry-run preview · No Monarch writes</span>
              </span>
            </Show>
          </div>

          <details
            class="sync-advanced"
            open={advancedOpen()}
            onToggle={(e) => {
              const isOpen = e.currentTarget.open;
              if (isOpen !== advancedOpenSnapshot) {
                setAdvancedDisclosure(isOpen);
              }
            }}
          >
            <summary class="sync-advanced-summary">
              <ChevronRightIcon class="sync-advanced-chevron" />
              <span>Advanced options</span>
              <Show when={advancedActiveCount() > 0}>
                <StatusBadge tone="muted" variant="pill" showIcon={false}>
                  {advancedActiveCount()} active
                </StatusBadge>
              </Show>
              <span class="sync-advanced-caption">
                Account, order ID, max orders, force &amp; cache flags
              </span>
            </summary>
            <div class="sync-advanced-body">
              <div class="sync-field-grid">
                <Show when={mode() === "single" && selectedProviderSupportsAccounts()}>
                  <div class="field">
                    <label for="sync-account">Account (optional)</label>
                    <input
                      id="sync-account"
                      class="input"
                      type="text"
                      list="sync-account-options"
                      placeholder="Default account"
                      value={account()}
                      onInput={(e) => {
                        setAccount(e.currentTarget.value);
                        setLiveConfirmed(false);
                      }}
                    />
                    <datalist id="sync-account-options">
                      <For each={discoveredAccounts()}>{(acct) => <option value={acct} />}</For>
                    </datalist>
                    <Show when={discoveredAccounts().length > 0}>
                      <p class="sync-field-hint">Available: {discoveredAccounts().join(", ")}</p>
                    </Show>
                  </div>
                </Show>

                <Show when={mode() === "single"}>
                  <div class="field">
                    <label for="sync-order-id">Order ID (optional)</label>
                    <input
                      id="sync-order-id"
                      class="input"
                      type="text"
                      disabled={isWalmart()}
                      placeholder={isWalmart() ? "Unavailable for walmart" : "Sync a single order"}
                      value={orderId()}
                      onInput={(e) => {
                        setOrderId(e.currentTarget.value);
                        setLiveConfirmed(false);
                        setValidationError(null);
                      }}
                    />
                    <Show when={isWalmart()}>
                      <p class="sync-field-hint sync-field-hint-warn">
                        Order ID is not supported for the walmart provider.
                      </p>
                      <Show when={orderId().trim() !== ""}>
                        <button
                          type="button"
                          class="btn-secondary"
                          onClick={() => {
                            setOrderId("");
                            setLiveConfirmed(false);
                            setValidationError(null);
                          }}
                        >
                          Clear Order ID
                        </button>
                      </Show>
                    </Show>
                  </div>
                </Show>

                <div class="field">
                  <label for="sync-max-orders">Max orders</label>
                  <input
                    id="sync-max-orders"
                    class="input tabular"
                    type="text"
                    inputmode="numeric"
                    placeholder={mode() === "single" ? "0 (all)" : "Provider default"}
                    value={maxOrders()}
                    onInput={(e) => {
                      setMaxOrders(e.currentTarget.value);
                      setLiveConfirmed(false);
                      setValidationError(null);
                    }}
                  />
                </div>
              </div>

              <div class="sync-checkbox-row">
                <label class="sync-checkbox-label">
                  <input
                    id="sync-force"
                    type="checkbox"
                    checked={force()}
                    onChange={(e) => {
                      setForce(e.currentTarget.checked);
                      setLiveConfirmed(false);
                    }}
                  />
                  <span>Force reprocess</span>
                </label>

                <label class="sync-checkbox-label">
                  <input
                    id="sync-no-cache"
                    type="checkbox"
                    checked={noCache()}
                    onChange={(e) => {
                      setNoCache(e.currentTarget.checked);
                      setLiveConfirmed(false);
                    }}
                  />
                  <span>No cache</span>
                </label>

                <Show when={mode() === "multi"}>
                  <label class="sync-checkbox-label">
                    <input
                      id="sync-fail-fast"
                      type="checkbox"
                      checked={failFast()}
                      onChange={(e) => {
                        setFailFast(e.currentTarget.checked);
                        setLiveConfirmed(false);
                      }}
                    />
                    <span>Fail fast</span>
                  </label>
                </Show>
              </div>
            </div>
          </details>

          <Show when={!dryRun()}>
            <section class="inline-confirm" aria-label="Live sync confirmation">
              <span>
                Dry-run is off. Launching will write changes directly to Monarch Money.
                {liveConfirmed() ? " Live write confirmed." : ""}
              </span>
              <div class="sync-confirm-actions">
                <Show when={!liveConfirmed()}>
                  <button
                    type="button"
                    class="btn-danger"
                    onClick={() => {
                      setLiveConfirmed(true);
                      setValidationError(null);
                    }}
                  >
                    Confirm live sync
                  </button>
                </Show>
                <button
                  type="button"
                  class="btn-secondary"
                  onClick={() => {
                    setDryRun(true);
                    setLiveConfirmed(false);
                    setValidationError(null);
                  }}
                >
                  Keep dry-run
                </button>
              </div>
            </section>
          </Show>

          <Show when={validationError()}>
            {(msg) => (
              <p role="alert" class="error-banner">
                {msg()}
              </p>
            )}
          </Show>

          <Show when={launchError()}>
            {(msg) => (
              <div role="alert" class="error-banner error-panel">
                <p>{msg()}</p>
                <Show when={launchConflict()}>
                  <button type="button" class="btn-secondary" onClick={() => void refreshJobs()}>
                    Refresh active jobs
                  </button>
                </Show>
              </div>
            )}
          </Show>

          <div class="sync-actions">
            <button
              type="submit"
              class={dryRun() ? "btn-primary" : "btn-danger"}
              disabled={launching() || (!dryRun() && !liveConfirmed())}
              aria-busy={launching() ? "true" : "false"}
            >
              {launching()
                ? "Starting…"
                : dryRun()
                  ? mode() === "single"
                    ? "Run dry-run sync"
                    : "Run multi dry-run sync"
                  : mode() === "single"
                    ? "Start live sync"
                    : "Start multi live sync"}
            </button>
          </div>
        </form>
      </section>

      <Show when={showActiveJobsSection()}>
        <section class="sync-section" aria-labelledby="active-jobs-heading">
          <div class="section-head">
            <h3 id="active-jobs-heading">Active jobs</h3>
            <Show when={activeJobs().length > 0}>
              <span class="meta-label tabular">{activeJobs().length} running</span>
            </Show>
          </div>

          <Show when={jobsError()}>
            {(msg) => (
              <p role="alert" class="error-banner">
                Could not load jobs: {msg()}
              </p>
            )}
          </Show>

          <Show when={pollError()}>
            {(msg) => (
              <p role="alert" class="error-banner">
                Polling error: {msg()}
              </p>
            )}
          </Show>

          <Show when={activeJobs().length > 0}>
            <div class="sync-job-list">
              <For each={activeJobs()}>
                {(job) => (
                  <article class="card sync-job-card">
                    <div class="sync-job-header">
                      <div class="sync-job-title">
                        <StatusBadge tone={badgeClassToTone(jobStatusClass(job.status))}>
                          {job.status}
                        </StatusBadge>
                        <ProviderMark provider={job.provider} size="sm" />
                        <span>{formatTargetLabel(job.provider, job.account)}</span>
                        <Show when={job.dry_run}>
                          <StatusBadge tone="muted">dry-run</StatusBadge>
                        </Show>
                        <Show when={!job.dry_run}>
                          <StatusBadge tone="warn">live</StatusBadge>
                        </Show>
                        <span class="sync-job-id">{job.job_id}</span>
                      </div>
                      <button
                        type="button"
                        class="btn-danger"
                        disabled={Boolean(cancellingJobIds()[job.job_id])}
                        aria-busy={cancellingJobIds()[job.job_id] ? "true" : "false"}
                        onClick={() => void handleCancelJob(job.job_id)}
                      >
                        {cancellingJobIds()[job.job_id] ? "Cancelling…" : "Cancel"}
                      </button>
                    </div>

                    <div class="sync-progress-row tabular">
                      <span>
                        Phase: <strong>{job.progress.current_phase}</strong>
                      </span>
                      <Show when={job.progress.current_target}>
                        {(target) => <span>Target: {target()}</span>}
                      </Show>
                      <Show when={(job.progress.targets_total ?? 0) > 0}>
                        <span>
                          Targets: {job.progress.targets_completed ?? 0}/
                          {job.progress.targets_total}
                        </span>
                      </Show>
                      <span>
                        Orders: {job.progress.processed_orders} processed ·{" "}
                        {job.progress.skipped_orders} skipped · {job.progress.errored_orders}{" "}
                        errored
                        <Show when={job.progress.total_orders > 0}>
                          {` / ${job.progress.total_orders}`}
                        </Show>
                      </span>
                    </div>

                    <Show when={job.progress.total_orders > 0}>
                      <progress
                        class="sync-progress-bar"
                        aria-label={`Progress for ${job.job_id}`}
                        max={job.progress.total_orders}
                        value={
                          job.progress.processed_orders +
                          job.progress.skipped_orders +
                          job.progress.errored_orders
                        }
                      />
                    </Show>

                    <Show when={cancelErrors()[job.job_id]}>
                      {(msg) => (
                        <p role="alert" class="error-banner">
                          {msg()}
                        </p>
                      )}
                    </Show>
                  </article>
                )}
              </For>
            </div>
          </Show>
        </section>
      </Show>

      <section class="sync-section" aria-labelledby="job-reports-heading">
        <div class="section-head">
          <h3 id="job-reports-heading">Job reports</h3>
        </div>

        <Show
          when={recentJobs().length > 0}
          fallback={
            <EmptyLedgerState
              variant="sync"
              compact
              message="No completed sync jobs in this session."
            />
          }
        >
          <Show when={recentJobs().length > 1}>
            <div class="sync-job-tabs" role="tablist" aria-label="Completed jobs">
              <For each={recentJobs()}>
                {(job) => {
                  const isSelected = createMemo(() => selectedJob()?.job_id === job.job_id);
                  return (
                    <button
                      type="button"
                      role="tab"
                      class={["sync-job-chip", { "sync-job-chip-active": isSelected() }]}
                      aria-selected={isSelected() ? "true" : "false"}
                      onClick={() => commitSelectedJobId(job.job_id)}
                    >
                      <StatusBadge tone={badgeClassToTone(jobStatusClass(job.status))}>
                        {job.status}
                      </StatusBadge>
                      <ProviderMark provider={job.provider} size="sm" />
                      <span>{formatTargetLabel(job.provider, job.account)}</span>
                      <Show when={job.dry_run}>
                        <span class="meta-label">dry-run</span>
                      </Show>
                    </button>
                  );
                }}
              </For>
            </div>
          </Show>

          <Show when={selectedJob()}>
            {(job) => (
              <article class="card sync-job-card">
                <div class="sync-job-header">
                  <div class="sync-job-title">
                    <StatusBadge tone={badgeClassToTone(jobStatusClass(job().status))}>
                      {job().status}
                    </StatusBadge>
                    <ProviderMark provider={job().provider} size="sm" />
                    <span>{formatTargetLabel(job().provider, job().account)}</span>
                    <Show when={job().dry_run}>
                      <StatusBadge tone="muted">dry-run</StatusBadge>
                    </Show>
                    <Show when={!job().dry_run}>
                      <StatusBadge tone="warn">live</StatusBadge>
                    </Show>
                    <span class="sync-job-id">{job().job_id}</span>
                  </div>
                  <span class="meta-label tabular">
                    {formatTimestamp(job().started_at)}
                    <Show when={job().completed_at}>
                      {(done) => <span> → {formatTimestamp(done())}</span>}
                    </Show>
                  </span>
                </div>

                <Show when={job().error}>
                  {(errMsg) => (
                    <p role="alert" class="error-banner">
                      {errMsg()}
                    </p>
                  )}
                </Show>

                <Show when={categoriesError()}>
                  {(msg) => (
                    <div role="alert" class="error-banner error-panel">
                      <p>Could not load Monarch categories: {msg()}</p>
                      <button
                        type="button"
                        class="btn-secondary sync-btn-compact"
                        disabled={categoriesLoading()}
                        onClick={() => void ensureEligibleCategories()}
                      >
                        Retry categories
                      </button>
                    </div>
                  )}
                </Show>

                <Show when={cacheOverrideNotice()}>
                  {(msg) => (
                    <p role="status" class="sync-status-ok">
                      {msg()}
                    </p>
                  )}
                </Show>

                <Show when={cacheOverrideError()}>
                  {(msg) => (
                    <p role="alert" class="error-banner">
                      {msg()}
                    </p>
                  )}
                </Show>

                <Show
                  when={
                    isProposalRenderable(
                      job().staged_proposal,
                      applyError()?.jobId === job().job_id,
                    )
                      ? job().staged_proposal
                      : undefined
                  }
                >
                  {(proposal) => {
                    const pendingCount = () =>
                      Object.keys(stagedOverridesByJob()[job().job_id] ?? {}).length;
                    return (
                      <section class="sync-staged-panel" aria-label="Staged dry-run proposal">
                        <Show
                          when={
                            applyError()?.jobId === job().job_id ? applyError()?.message : undefined
                          }
                        >
                          {(msg) => (
                            <p role="alert" class="error-banner">
                              {msg()}
                            </p>
                          )}
                        </Show>

                        <Show when={isProposalReady(proposal().status)}>
                          <div class="sync-staged-head">
                            <div class="sync-staged-meta">
                              <StatusBadge tone="ok" variant="pill">
                                Ready to apply
                              </StatusBadge>
                              <span class="tabular">
                                {proposal().applicable_orders} applicable{" "}
                                {proposal().applicable_orders === 1 ? "order" : "orders"}
                              </span>
                              <Show when={pendingCount() > 0}>
                                <StatusBadge tone="warn" variant="pill" class="tabular">
                                  {pendingCount()} {pendingCount() === 1 ? "override" : "overrides"}{" "}
                                  staged
                                </StatusBadge>
                              </Show>
                              <span class="meta-label tabular">
                                Expires {formatTimestamp(proposal().expires_at)}
                              </span>
                            </div>
                            <label class="sync-checkbox-label">
                              <input
                                type="checkbox"
                                checked={saveOverridesToCache()}
                                onChange={(e) => setSaveOverridesToCache(e.currentTarget.checked)}
                              />
                              <span>Save overridden categories to cache (user)</span>
                            </label>
                          </div>

                          <Show
                            when={confirmApplyJobId() === job().job_id}
                            fallback={
                              <div class="sync-actions">
                                <button
                                  type="button"
                                  class="btn-primary"
                                  disabled={applyingJobId() !== null}
                                  onClick={() => {
                                    setApplyError(null);
                                    setConfirmApplyJobId(job().job_id);
                                  }}
                                >
                                  Review &amp; apply to Monarch…
                                </button>
                              </div>
                            }
                          >
                            <section class="inline-confirm" aria-label="Confirm apply">
                              <span>
                                Apply {proposal().applicable_orders} staged{" "}
                                {proposal().applicable_orders === 1 ? "order" : "orders"}
                                {pendingCount() > 0
                                  ? ` with ${pendingCount()} category ${pendingCount() === 1 ? "override" : "overrides"}`
                                  : ""}{" "}
                                directly to Monarch Money? Snapshots and dedup safety checks remain
                                active.
                              </span>
                              <div class="sync-confirm-actions">
                                <button
                                  type="button"
                                  class="btn-danger"
                                  disabled={applyingJobId() !== null}
                                  onClick={() => void handleConfirmApplyStaged(job(), proposal())}
                                >
                                  {applyingJobId() === job().job_id
                                    ? "Applying…"
                                    : "Confirm apply to Monarch"}
                                </button>
                                <button
                                  type="button"
                                  class="btn-secondary"
                                  disabled={applyingJobId() !== null}
                                  onClick={() => setConfirmApplyJobId(null)}
                                >
                                  Cancel
                                </button>
                              </div>
                            </section>
                          </Show>
                        </Show>

                        <Show when={proposal().status === "applying"}>
                          <p role="status" class="notice-banner">
                            Applying staged proposal to Monarch
                            <Show when={proposal().applied_job_id}>
                              {(id) => (
                                <>
                                  {" "}
                                  (<code>{id()}</code>)
                                </>
                              )}
                            </Show>
                            …
                          </p>
                          <Show when={sourceRefreshErrors()[job().job_id]}>
                            {(msg) => (
                              <div role="alert" class="error-banner error-panel">
                                <p>Could not refresh proposal status: {msg()}</p>
                                <button
                                  type="button"
                                  class="btn-secondary sync-btn-compact"
                                  disabled={refreshingSourceId() === job().job_id}
                                  onClick={() => void refreshSourceProposal(job().job_id)}
                                >
                                  {refreshingSourceId() === job().job_id
                                    ? "Refreshing…"
                                    : "Retry status refresh"}
                                </button>
                              </div>
                            )}
                          </Show>
                        </Show>

                        <Show when={proposal().status === "applied"}>
                          <div class="sync-staged-head">
                            <span class="sync-status-ok">
                              Applied to Monarch
                              <Show when={proposal().applied_at}>
                                {(ts) => <> at {formatTimestamp(ts())}</>}
                              </Show>
                              .
                            </span>
                            <Show when={proposal().applied_job_id}>
                              {(appliedId) => (
                                <button
                                  type="button"
                                  class="btn-secondary sync-btn-compact"
                                  onClick={() => commitSelectedJobId(appliedId())}
                                >
                                  View live apply report
                                </button>
                              )}
                            </Show>
                          </div>
                        </Show>

                        <Show
                          when={proposal().status === "expired" || proposal().status === "failed"}
                        >
                          <p role="status" class="notice-banner">
                            Staged proposal is {proposal().status}. Run a fresh dry-run sync to
                            stage a new proposal.
                          </p>
                        </Show>
                      </section>
                    );
                  }}
                </Show>

                <Show when={job().result}>
                  {(res) => (
                    <SingleResultReport
                      result={res()}
                      overrideCtx={selectedJobOverrideCtx()}
                      targetProvider={job().provider}
                      targetAccount={job().account}
                    />
                  )}
                </Show>

                <Show when={job().multi_result}>
                  {(res) => (
                    <MultiResultReport result={res()} overrideCtx={selectedJobOverrideCtx()} />
                  )}
                </Show>
              </article>
            )}
          </Show>
        </Show>
      </section>

      <section class="sync-section" aria-labelledby="run-history-heading">
        <div class="section-head">
          <h3 id="run-history-heading">Run history</h3>
        </div>

        <div class="filter-bar">
          <div class="field">
            <label for="runs-filter-provider">Provider</label>
            <select
              id="runs-filter-provider"
              class="select"
              value={runsFilterProvider()}
              onChange={(e) => {
                const nextProvider = e.currentTarget.value;
                runsFilterProviderDraft = nextProvider;
                setRunsFilterProvider(nextProvider);
                void loadRuns({
                  provider: nextProvider,
                  dryRun: runsFilterDryRunDraft,
                  offset: 0,
                });
              }}
            >
              <option value="">All providers</option>
              <For each={providerNames()}>{(name) => <option value={name}>{name}</option>}</For>
            </select>
          </div>

          <div class="field">
            <label for="runs-filter-dry-run">Mode</label>
            <select
              id="runs-filter-dry-run"
              class="select"
              value={runsFilterDryRun()}
              onChange={(e) => {
                const nextDryRun = e.currentTarget.value as RunDryFilter;
                runsFilterDryRunDraft = nextDryRun;
                setRunsFilterDryRun(nextDryRun);
                void loadRuns({
                  provider: runsFilterProviderDraft,
                  dryRun: nextDryRun,
                  offset: 0,
                });
              }}
            >
              <option value="all">All runs</option>
              <option value="true">Dry-run only</option>
              <option value="false">Live only</option>
            </select>
          </div>

          <button
            type="button"
            class="btn-secondary"
            disabled={runsLoading()}
            onClick={() => void loadRuns(lastRunsRequest)}
          >
            Refresh runs
          </button>
        </div>

        <Show when={runsError()}>
          {(msg) => (
            <p role="alert" class="error-banner">
              Could not load runs: {msg()}
            </p>
          )}
        </Show>

        <Show when={runsLoading() && !runsData()}>
          <LoadingSkeleton compact label="Loading runs…" rows={3} />
        </Show>

        <Show when={runsData()}>
          {(data) => (
            <>
              <Show
                when={data().runs.length > 0}
                fallback={
                  <EmptyLedgerState
                    variant="search"
                    compact
                    message="No sync runs match the current filters."
                  />
                }
              >
                <ScrollRegion label="Sync run history table">
                  <table class="runs-table sync-runs-table">
                    <thead>
                      <tr>
                        <th scope="col">ID</th>
                        <th scope="col">Provider</th>
                        <th scope="col">Status</th>
                        <th scope="col" class="num">
                          Lookback
                        </th>
                        <th scope="col" class="num">
                          Found
                        </th>
                        <th scope="col" class="num">
                          Processed
                        </th>
                        <th scope="col" class="num">
                          Skipped
                        </th>
                        <th scope="col" class="num">
                          Errored
                        </th>
                        <th scope="col">Finished</th>
                      </tr>
                    </thead>
                    <tbody>
                      <For each={data().runs}>
                        {(run) => (
                          <tr>
                            <td class="tabular nowrap">
                              <Link href={ordersRunHref(run.id)} class="order-link">
                                #{run.id}
                              </Link>
                            </td>
                            <td class="nowrap">
                              <span class="provider-cell">
                                <ProviderMark provider={run.provider} size="sm" />
                                <span>{run.provider}</span>
                                <Show when={run.dry_run}>
                                  <StatusBadge tone="muted">dry-run</StatusBadge>
                                </Show>
                              </span>
                            </td>
                            <td class="nowrap">
                              <StatusBadge tone={badgeClassToTone(jobStatusClass(run.status))}>
                                {run.status}
                              </StatusBadge>
                            </td>
                            <td class="num tabular">{run.lookback_days}d</td>
                            <td class="num tabular">{run.orders_found}</td>
                            <td class="num tabular">{run.orders_processed}</td>
                            <td class="num tabular">{run.orders_skipped}</td>
                            <td
                              class={["num", "tabular", { "count-fail": run.orders_errored > 0 }]}
                            >
                              {run.orders_errored}
                            </td>
                            <td class="tabular">
                              <Show when={run.completed_at} fallback="—">
                                {(completedAt) => (
                                  <time datetime={completedAt()}>
                                    {formatTimestamp(completedAt())}
                                  </time>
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

              <div class="pagination">
                <span class="tabular">{runsRangeLabel(data())}</span>
                <div class="sync-pagination-actions">
                  <button
                    type="button"
                    class="btn-secondary"
                    disabled={runsLoading() || !canGoPrev()}
                    onClick={() => {
                      const nextOffset = Math.max(0, data().offset - RUNS_PAGE_SIZE);
                      paginateRuns(nextOffset);
                    }}
                  >
                    Previous
                  </button>
                  <button
                    type="button"
                    class="btn-secondary"
                    disabled={runsLoading() || !canGoNext()}
                    onClick={() => {
                      const nextOffset = data().offset + RUNS_PAGE_SIZE;
                      paginateRuns(nextOffset);
                    }}
                  >
                    Next
                  </button>
                </div>
              </div>
            </>
          )}
        </Show>
      </section>
    </div>
  );
}
