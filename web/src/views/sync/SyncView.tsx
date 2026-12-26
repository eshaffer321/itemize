import { createMemo, createSignal, For, onSettled, Show } from "solid-js";
import { ApiError, isUnauthorizedError } from "../../api";
import { formatCurrency, formatDuration, formatTimestamp } from "../../format";
import type {
  FormattedItemReport,
  FormattedOrderReport,
  MultiSyncResultResponse,
  ProviderTargetResponse,
  SkippedTarget,
  SourceCounts,
  StartMultiSyncRequest,
  StartSyncRequest,
  SyncJobResponse,
  SyncResultResponse,
  SyncRunListResponse,
} from "../../types.generated";
import {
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
const POLL_INTERVAL_MS = 1000;
const RUNS_PAGE_SIZE = 20;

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
  if (rawOrderId && !/[\r\n]/.test(rawOrderId)) {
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

function formatConfidence(item: FormattedItemReport): string {
  if (item.confidence_unknown) {
    return "unknown";
  }
  if (item.confidence === undefined || !Number.isFinite(item.confidence)) {
    return "";
  }
  return `${Math.round(item.confidence * 100)}%`;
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
  return [...jobs].sort((a, b) => {
    const tA = Date.parse(a.started_at);
    const tB = Date.parse(b.started_at);
    if (Number.isFinite(tA) && Number.isFinite(tB) && tA !== tB) {
      return tB - tA;
    }
    return b.job_id.localeCompare(a.job_id);
  });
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
      <span class="badge badge-muted">rules {props.sources.rules}</span>
      <span class="badge badge-muted">cache {props.sources.cache}</span>
      <span class="badge badge-muted">user {props.sources.user}</span>
      <span class="badge badge-muted">llm {props.sources.llm}</span>
      <Show when={props.sources.unassigned > 0}>
        <span class="badge badge-warn">unassigned {props.sources.unassigned}</span>
      </Show>
      <Show when={props.sources.low_confidence > 0}>
        <span class="badge badge-warn">low confidence {props.sources.low_confidence}</span>
      </Show>
      <Show when={props.reviewThreshold !== undefined}>
        <span>review threshold {Math.round((props.reviewThreshold ?? 0) * 100)}%</span>
      </Show>
    </div>
  );
}

function OrderReportCard(props: { report: FormattedOrderReport }) {
  return (
    <article class="sync-order-card">
      <div class="sync-order-head">
        <div class="sync-order-title">
          <span class={["badge", outcomeBadgeClass(props.report.outcome)]}>
            {props.report.outcome}
          </span>
          <span class="tabular">{props.report.order_id}</span>
          <Show when={props.report.group_size && props.report.group_size > 1}>
            <span class="badge badge-muted">{props.report.group_size} grouped</span>
          </Show>
        </div>
        <span class="tabular">{formatCurrency(props.report.order_total)}</span>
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
                      {(item) => (
                        <li class="sync-item-row">
                          <div class="sync-item-main">
                            <span>
                              {item.quantity > 1 ? `${item.quantity}x ` : ""}
                              {item.name}
                            </span>
                            <div class="sync-item-badges">
                              <Show when={item.source}>
                                {(source) => (
                                  <span class="badge badge-muted">
                                    {source()}
                                    <Show when={item.cache_source}>
                                      <span> ({item.cache_source})</span>
                                    </Show>
                                  </span>
                                )}
                              </Show>
                              <Show when={formatConfidence(item)}>
                                {(conf) => (
                                  <span
                                    class={[
                                      "badge",
                                      {
                                        "badge-warn": Boolean(item.confidence_unknown),
                                        "badge-muted": !item.confidence_unknown,
                                      },
                                    ]}
                                  >
                                    {conf()}
                                  </span>
                                )}
                              </Show>
                              <Show when={item.needs_review}>
                                <span class="badge badge-warn">needs review</span>
                              </Show>
                            </div>
                          </div>
                          <span class="tabular">{formatCurrency(item.price)}</span>
                        </li>
                      )}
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
            {(refund) => <OrderReportCard report={refund} />}
          </For>
        </div>
      </Show>
    </article>
  );
}

function SingleResultReport(props: { result: SyncResultResponse }) {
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
            <Show when={props.result.run_id !== undefined}>
              <span> · run #{props.result.run_id}</span>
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
        fallback={<p class="empty-state">No order reports recorded for this target.</p>}
      >
        <div class="sync-order-list">
          <For each={props.result.order_reports}>
            {(report) => <OrderReportCard report={report} />}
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
                <span class="badge badge-muted">{target.reason}</span>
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

function MultiResultReport(props: { result: MultiSyncResultResponse }) {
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
                    <span
                      class={[
                        "badge",
                        {
                          "badge-ok": target.ok,
                          "badge-fail": !target.ok,
                        },
                      ]}
                    >
                      {target.ok ? "OK" : "Failed"}
                    </span>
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
                  <Show when={target.result}>{(res) => <SingleResultReport result={res()} />}</Show>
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

  let disposed = false;
  let pollGeneration = 0;
  let pollTimer: ReturnType<typeof setTimeout> | undefined;
  let pollAbort: AbortController | undefined;
  let jobsAbort: AbortController | undefined;
  let jobsSeq = 0;
  let runsAbort: AbortController | undefined;
  let runsSeq = 0;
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

  async function loadRuns(
    overrides?: {
      provider?: string;
      dryRun?: RunDryFilter;
      offset?: number;
    },
    trackRequest = true,
  ) {
    runsAbort?.abort();
    const controller = new AbortController();
    runsAbort = controller;
    const seq = ++runsSeq;

    setRunsLoading(true);
    setRunsError(null);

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
        stopPolling();
        setAuthError(err);
        return;
      }
      setRunsError(err instanceof Error ? err.message : String(err));
    } finally {
      if (!disposed && seq === runsSeq) {
        setRunsLoading(false);
      }
    }
  }

  onSettled(() => {
    void refreshJobs();
    void loadRuns();

    return () => {
      disposed = true;
      stopPolling();
      invalidateJobsRefresh();
      runsAbort?.abort();
      runsAbort = undefined;
    };
  });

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
      setValidationError(maxOrdersParsed);
      return;
    }

    const currentMode = mode();
    if (currentMode === "single") {
      const provider = effectiveProvider();
      const trimmedOrderId = orderId().trim();
      if (provider === "walmart" && trimmedOrderId !== "") {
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

      setLaunching(true);
      try {
        const started = await startSync(req);
        if (disposed) {
          return;
        }
        if (!isDryRun) {
          setLiveConfirmed(false);
        }
        const placeholder: SyncJobResponse = {
          job_id: started.job_id,
          provider: started.provider,
          account: started.account,
          status: started.status,
          dry_run: isDryRun,
          started_at: new Date().toISOString(),
          progress: {
            current_phase: "pending",
            total_orders: 0,
            processed_orders: 0,
            skipped_orders: 0,
            errored_orders: 0,
            last_update: new Date().toISOString(),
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

    setLaunching(true);
    try {
      const started = await startMultiSync(req);
      if (disposed) {
        return;
      }
      if (!isDryRun) {
        setLiveConfirmed(false);
      }
      const placeholder: SyncJobResponse = {
        job_id: started.job_id,
        provider: started.provider,
        status: started.status,
        dry_run: isDryRun,
        started_at: new Date().toISOString(),
        progress: {
          current_phase: "pending",
          total_orders: 0,
          processed_orders: 0,
          skipped_orders: 0,
          errored_orders: 0,
          last_update: new Date().toISOString(),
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

  return (
    <div class="sync-stack">
      {authGuard()}

      <section class="sync-section" aria-labelledby="sync-launcher-heading">
        <div class="section-head">
          <h2 id="sync-launcher-heading">Launch sync</h2>
          <div class="tabs" role="tablist" aria-label="Sync mode">
            <button
              type="button"
              role="tab"
              class="tab"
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
              class="tab"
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
                          <span>{target.display_name}</span>
                          <span class={["badge", providerStatusClass(target.status)]}>
                            {target.status}
                          </span>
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
                          <span>{target.display_name}</span>
                          <span class="meta-label">({target.target})</span>
                        </label>
                      )}
                    </For>
                  </div>
                </fieldset>
              </Show>
            }
          >
            <div class="sync-field-grid">
              <div class="field">
                <label for="sync-provider">Provider</label>
                <select
                  id="sync-provider"
                  class="select"
                  value={effectiveProvider()}
                  onChange={(e) => handleProviderChange(e.currentTarget.value)}
                >
                  <For each={providerNames()}>{(name) => <option value={name}>{name}</option>}</For>
                </select>
              </div>

              <Show when={selectedProviderSupportsAccounts()}>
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
            </div>

            <Show when={activeProviderTarget()}>
              {(target) => (
                <div class="sync-provider-meta">
                  <span class={["badge", providerStatusClass(target().status)]}>
                    {target().status}
                  </span>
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
              <div class="sync-provider-meta">
                <span>
                  Select an account to view account-specific status; leaving Account blank uses the
                  server default.
                </span>
              </div>
            </Show>
          </Show>

          <div class="sync-field-grid">
            <div class="field">
              <label for="sync-lookback-days">Lookback days</label>
              <input
                id="sync-lookback-days"
                class="input tabular"
                type="text"
                inputmode="numeric"
                placeholder={mode() === "single" ? "14 (default)" : "Provider default"}
                value={lookbackDays()}
                onInput={(e) => {
                  setLookbackDays(e.currentTarget.value);
                  setLiveConfirmed(false);
                  setValidationError(null);
                }}
              />
            </div>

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
                id="sync-dry-run"
                type="checkbox"
                checked={dryRun()}
                onChange={(e) => handleDryRunToggle(e.currentTarget.checked)}
              />
              <span>Dry run (no Monarch writes)</span>
            </label>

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

      <section class="sync-section" aria-labelledby="active-jobs-heading">
        <div class="section-head">
          <h2 id="active-jobs-heading">Active jobs</h2>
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

        <Show
          when={activeJobs().length > 0}
          fallback={<p class="empty-state">No active sync jobs.</p>}
        >
          <div class="sync-job-list">
            <For each={activeJobs()}>
              {(job) => (
                <article class="card sync-job-card">
                  <div class="sync-job-header">
                    <div class="sync-job-title">
                      <span class={["badge", jobStatusClass(job.status)]}>{job.status}</span>
                      <span>{formatTargetLabel(job.provider, job.account)}</span>
                      <Show when={job.dry_run}>
                        <span class="badge badge-muted">dry-run</span>
                      </Show>
                      <Show when={!job.dry_run}>
                        <span class="badge badge-warn">live</span>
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
                        Targets: {job.progress.targets_completed ?? 0}/{job.progress.targets_total}
                      </span>
                    </Show>
                    <span>
                      Orders: {job.progress.processed_orders} processed ·{" "}
                      {job.progress.skipped_orders} skipped · {job.progress.errored_orders} errored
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

      <section class="sync-section" aria-labelledby="job-reports-heading">
        <div class="section-head">
          <h2 id="job-reports-heading">Job reports</h2>
        </div>

        <Show
          when={recentJobs().length > 0}
          fallback={<p class="empty-state">No completed sync jobs in this session.</p>}
        >
          <Show when={recentJobs().length > 1}>
            <div class="sync-job-tabs" role="tablist" aria-label="Completed jobs">
              <For each={recentJobs()}>
                {(job) => (
                  <button
                    type="button"
                    role="tab"
                    class={[
                      "sync-job-chip",
                      { "sync-job-chip-active": selectedJob()?.job_id === job.job_id },
                    ]}
                    aria-selected={selectedJob()?.job_id === job.job_id ? "true" : "false"}
                    onClick={() => commitSelectedJobId(job.job_id)}
                  >
                    <span class={["badge", jobStatusClass(job.status)]}>{job.status}</span>
                    <span>{formatTargetLabel(job.provider, job.account)}</span>
                    <Show when={job.dry_run}>
                      <span class="meta-label">dry-run</span>
                    </Show>
                  </button>
                )}
              </For>
            </div>
          </Show>

          <Show when={selectedJob()}>
            {(job) => (
              <article class="card sync-job-card">
                <div class="sync-job-header">
                  <div class="sync-job-title">
                    <span class={["badge", jobStatusClass(job().status)]}>{job().status}</span>
                    <span>{formatTargetLabel(job().provider, job().account)}</span>
                    <Show when={job().dry_run}>
                      <span class="badge badge-muted">dry-run</span>
                    </Show>
                    <Show when={!job().dry_run}>
                      <span class="badge badge-warn">live</span>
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

                <Show when={job().result}>{(res) => <SingleResultReport result={res()} />}</Show>

                <Show when={job().multi_result}>
                  {(res) => <MultiResultReport result={res()} />}
                </Show>
              </article>
            )}
          </Show>
        </Show>
      </section>

      <section class="sync-section" aria-labelledby="run-history-heading">
        <div class="section-head">
          <h2 id="run-history-heading">Run history</h2>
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
          <p class="loading-state">Loading runs…</p>
        </Show>

        <Show when={runsData()}>
          {(data) => (
            <>
              <Show
                when={data().runs.length > 0}
                fallback={<p class="empty-state">No sync runs match the current filters.</p>}
              >
                <div class="table-wrap">
                  <table class="runs-table">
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
                            <td class="tabular">#{run.id}</td>
                            <td>
                              <span class="provider-cell">
                                {run.provider}
                                <Show when={run.dry_run}>
                                  <span class="badge badge-muted">dry-run</span>
                                </Show>
                              </span>
                            </td>
                            <td>
                              <span class={["badge", jobStatusClass(run.status)]}>
                                {run.status}
                              </span>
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
                </div>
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
                      void loadRuns({ offset: nextOffset });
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
                      void loadRuns({ offset: nextOffset });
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
