import { createMemo, createSignal, For, onSettled, Show } from "solid-js";
import { ApiError, getDoctor, getStatus, isUnauthorizedError } from "./api";
import spotBalanced from "./assets/spot-balanced.webp";
import { EmptyLedgerState } from "./components/EmptyLedgerState";
import { ProviderMark } from "./components/ProviderMark";
import { ScrollRegion } from "./components/ScrollRegion";
import { badgeClassToTone, StatusBadge } from "./components/StatusBadge";
import { formatCurrency, formatDuration, formatTimestamp } from "./format";
import { Link } from "./router";
import type {
  DoctorCheckGroup,
  DoctorCheckResponse,
  DoctorCheckStatus,
  DoctorResponse,
  StatusResponse,
} from "./types.generated";
import { orderHref, orderStatusClass } from "./views/orders/links";

type DoctorLoadResult =
  | { kind: "ok"; report: DoctorResponse }
  | { kind: "unavailable"; message: string }
  | { kind: "error"; message: string };

const GROUP_ORDER: readonly DoctorCheckGroup[] = ["core", "providers"];

function groupLabel(group: DoctorCheckGroup): string {
  switch (group) {
    case "core":
      return "Core";
    case "providers":
      return "Providers";
  }
}

function checkStatusLabel(status: DoctorCheckStatus): string {
  switch (status) {
    case "ok":
      return "OK";
    case "warn":
      return "Warn";
    case "skip":
      return "Skip";
    case "fail":
      return "Fail";
  }
}

function checkStatusClass(status: DoctorCheckStatus): string {
  switch (status) {
    case "ok":
      return "badge-ok";
    case "warn":
      return "badge-warn";
    case "skip":
      return "badge-muted";
    case "fail":
      return "badge-fail";
  }
}

function runStatusClass(status: string): string {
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

function formatWindow(status: StatusResponse): string {
  const windowText =
    status.days === 0 ? "All time" : `Orders: last ${status.days} days · Unmatched: all time`;
  return status.provider ? `${status.provider} · ${windowText}` : windowText;
}

function groupChecks(
  checks: readonly DoctorCheckResponse[],
): Array<{ group: DoctorCheckGroup; checks: DoctorCheckResponse[] }> {
  const byGroup = new Map<DoctorCheckGroup, DoctorCheckResponse[]>();
  for (const check of checks) {
    const existing = byGroup.get(check.group);
    if (existing) {
      existing.push(check);
    } else {
      byGroup.set(check.group, [check]);
    }
  }
  const sections: Array<{ group: DoctorCheckGroup; checks: DoctorCheckResponse[] }> = [];
  for (const group of GROUP_ORDER) {
    const items = byGroup.get(group);
    if (items && items.length > 0) {
      sections.push({ group, checks: items });
    }
  }
  return sections;
}

async function fetchDoctorSafe(opts?: { offline?: boolean }): Promise<DoctorLoadResult> {
  try {
    return { kind: "ok", report: await getDoctor(opts) };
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

export function HealthView() {
  // Async memos live inside HealthView so bumping App's sessionEpoch remounts
  // them cleanly on Retry, Unlock, and Clear token.
  // Initial load always calls GET /api/doctor offline (never offline=false on mount).
  const status = createMemo(() => getStatus());
  const initialDoctor = createMemo(() => fetchDoctorSafe());

  const [liveDoctor, setLiveDoctor] = createSignal<DoctorLoadResult | null>(null);
  const [liveChecking, setLiveChecking] = createSignal(false);
  const [liveError, setLiveError] = createSignal<string | null>(null);
  const [liveAuthError, setLiveAuthError] = createSignal<ApiError | null>(null);

  let disposed = false;
  let liveRequestSeq = 0;

  onSettled(() => {
    return () => {
      disposed = true;
    };
  });

  // Propagate 401 unauthorized from an explicit live check to the enclosing <Errored>.
  const authGuard = createMemo(() => {
    const err = liveAuthError();
    if (err) {
      throw err;
    }
    return null;
  });

  const doctorResult = () => liveDoctor() ?? initialDoctor();
  const doctorReport = createMemo(() => {
    const res = doctorResult();
    return res.kind === "ok" ? res.report : undefined;
  });
  const doctorUnavailable = createMemo(() => {
    const res = doctorResult();
    return res.kind === "unavailable" ? res.message : undefined;
  });
  const doctorLoadError = createMemo(() => {
    const res = doctorResult();
    return res.kind === "error" ? res.message : undefined;
  });

  const attentionOrders = createMemo(() => {
    const s = status();
    return [...s.failed_orders, ...s.pending_orders, ...s.provisional_orders];
  });
  const groupedChecks = createMemo(() => {
    const report = doctorReport();
    return report ? groupChecks(report.checks) : [];
  });

  const allClear = createMemo(() => {
    const c = status().counts;
    return (
      c.pending === 0 &&
      c.provisional === 0 &&
      c.failed === 0 &&
      c.unmatched_open === 0 &&
      c.unmatched_stale === 0
    );
  });

  async function handleRunLiveCheck() {
    if (liveChecking()) {
      return;
    }
    const seq = ++liveRequestSeq;
    setLiveChecking(true);
    setLiveError(null);
    try {
      const report = await getDoctor({ offline: false });
      if (disposed || seq !== liveRequestSeq) {
        return;
      }
      setLiveDoctor({ kind: "ok", report });
    } catch (err) {
      if (disposed || seq !== liveRequestSeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setLiveAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 503) {
        setLiveDoctor({ kind: "unavailable", message: err.message });
        return;
      }
      setLiveError(err instanceof Error ? err.message : String(err));
    } finally {
      if (!disposed && seq === liveRequestSeq) {
        setLiveChecking(false);
      }
    }
  }

  return (
    <div class="health-stack">
      {authGuard()}

      <header class="page-masthead">
        <div class="page-masthead-copy">
          <p class="page-kicker">Reconcile</p>
          <h2>System Health</h2>
          <p class="page-subtitle">
            Local subsystem readiness, queue counts, and offline diagnostics.
          </p>
        </div>
        <div class="page-masthead-actions">
          <button
            type="button"
            class="btn-primary"
            disabled={liveChecking()}
            aria-busy={liveChecking() ? "true" : "false"}
            onClick={handleRunLiveCheck}
          >
            {liveChecking() ? "Running live check…" : "Run live check"}
          </button>
        </div>
      </header>

      <section class="health-band" aria-labelledby="subsystems-heading">
        <div class="health-band-head">
          <h3 id="subsystems-heading">Subsystems</h3>
        </div>
        <dl class="telemetry-strip health-subsystems-strip">
          <div class="telemetry-cell">
            <dt>Storage</dt>
            <dd>
              <StatusBadge
                tone={status().subsystems.storage_ok ? "ok" : "fail"}
                variant={status().subsystems.storage_ok ? "inline" : "pill"}
              >
                {status().subsystems.storage_ok ? "Ready" : "Unavailable"}
              </StatusBadge>
            </dd>
          </div>
          <div class="telemetry-cell">
            <dt class="readiness-label">
              <ProviderMark provider="monarch" size="sm" />
              <span>Monarch</span>
            </dt>
            <dd>
              <StatusBadge
                tone={status().subsystems.monarch_configured ? "ok" : "warn"}
                variant={status().subsystems.monarch_configured ? "inline" : "pill"}
              >
                {status().subsystems.monarch_configured ? "Configured" : "Not configured"}
              </StatusBadge>
            </dd>
          </div>
          <div class="telemetry-cell">
            <dt>LLM</dt>
            <dd>
              <StatusBadge
                tone={status().subsystems.llm_configured ? "ok" : "warn"}
                variant={status().subsystems.llm_configured ? "inline" : "pill"}
              >
                {status().subsystems.llm_configured ? "Configured" : "Not configured"}
              </StatusBadge>
            </dd>
          </div>
          <div class="telemetry-cell">
            <dt>Sync</dt>
            <dd>
              <StatusBadge
                tone={status().subsystems.sync_available ? "ok" : "muted"}
                variant={status().subsystems.sync_available ? "inline" : "pill"}
              >
                {status().subsystems.sync_available ? "Available" : "Unavailable"}
              </StatusBadge>
            </dd>
          </div>
        </dl>
      </section>

      <section class="health-band" aria-labelledby="attention-heading">
        <div class="health-band-head">
          <h3 id="attention-heading">Attention</h3>
          <span class="meta-label">{formatWindow(status())}</span>
        </div>
        <nav class="telemetry-strip health-attention-strip" aria-label="Attention queue counts">
          <Link href="/orders?status=pending" class="telemetry-cell-link">
            <span class="telemetry-label">Pending</span>
            <span class={["telemetry-value", { "count-warn": status().counts.pending > 0 }]}>
              {status().counts.pending}
            </span>
          </Link>
          <Link href="/orders?status=provisional" class="telemetry-cell-link">
            <span class="telemetry-label">Provisional</span>
            <span class={["telemetry-value", { "count-warn": status().counts.provisional > 0 }]}>
              {status().counts.provisional}
            </span>
          </Link>
          <Link href="/orders?status=failed" class="telemetry-cell-link">
            <span class="telemetry-label">Failed</span>
            <span class={["telemetry-value", { "count-fail": status().counts.failed > 0 }]}>
              {status().counts.failed}
            </span>
          </Link>
          <Link href="/unmatched" class="telemetry-cell-link">
            <span class="telemetry-label">Unmatched open</span>
            <span class={["telemetry-value", { "count-warn": status().counts.unmatched_open > 0 }]}>
              {status().counts.unmatched_open}
            </span>
          </Link>
          <Link href="/unmatched" class="telemetry-cell-link">
            <span class="telemetry-label">Unmatched stale</span>
            <span
              class={["telemetry-value", { "count-fail": status().counts.unmatched_stale > 0 }]}
            >
              {status().counts.unmatched_stale}
            </span>
          </Link>
        </nav>

        <Show when={allClear()}>
          <div class="health-all-clear">
            <img
              class="health-all-clear-art"
              src={spotBalanced}
              alt=""
              width={88}
              height={55}
              decoding="async"
            />
            <p class="health-all-clear-text">
              Ledger balanced — zero pending, failed, or unmatched orders.
            </p>
          </div>
        </Show>
      </section>

      <Show when={attentionOrders().length > 0}>
        <section class="health-section" aria-label="Orders needing attention">
          <ScrollRegion label="Orders needing attention table">
            <table class="runs-table">
              <thead>
                <tr>
                  <th scope="col">Order ID</th>
                  <th scope="col">Provider</th>
                  <th scope="col">Status</th>
                  <th scope="col" class="num">
                    Total
                  </th>
                  <th scope="col">Reason</th>
                </tr>
              </thead>
              <tbody>
                <For each={attentionOrders()}>
                  {(order) => (
                    <tr>
                      <td class="nowrap">
                        <Link href={orderHref(order.order_id)} class="order-link mono">
                          {order.order_id}
                        </Link>
                      </td>
                      <td class="nowrap">
                        <span class="provider-cell">
                          <ProviderMark provider={order.provider} size="sm" />
                          <span>{order.provider}</span>
                        </span>
                      </td>
                      <td class="nowrap">
                        <StatusBadge tone={badgeClassToTone(orderStatusClass(order.status))}>
                          {order.status}
                        </StatusBadge>
                      </td>
                      <td class="num tabular">{formatCurrency(order.order_total)}</td>
                      <td>{order.reason || "—"}</td>
                    </tr>
                  )}
                </For>
              </tbody>
            </table>
          </ScrollRegion>
        </section>
      </Show>

      <section class="health-section" aria-labelledby="diagnostics-heading">
        <div class="section-head">
          <div class="section-title-group">
            <h3 id="diagnostics-heading">Diagnostics</h3>
            <Show when={doctorReport()}>
              {(report) => (
                <div class="doctor-meta">
                  <StatusBadge
                    tone={report().healthy ? "ok" : "fail"}
                    variant={report().healthy ? "inline" : "pill"}
                  >
                    {report().healthy ? "Healthy" : "Issues detected"}
                  </StatusBadge>
                  <span class="meta-label">
                    {report().offline ? "Offline" : "Live"} · {report().timeout}
                  </span>
                  <span class="meta-label tabular">
                    {report().summary.ok} ok · {report().summary.warn} warn ·{" "}
                    {report().summary.failed} fail · {report().summary.skipped} skip
                  </span>
                </div>
              )}
            </Show>
          </div>
        </div>

        <Show when={liveError()}>
          {(msg) => (
            <p role="alert" class="error-banner">
              Live check failed: {msg()}
            </p>
          )}
        </Show>

        <Show when={doctorUnavailable()}>
          {(msg) => (
            <p role="status" class="notice-banner">
              Diagnostics unavailable: {msg()}
            </p>
          )}
        </Show>

        <Show when={doctorLoadError()}>
          {(msg) => (
            <p role="alert" class="error-banner">
              Could not load diagnostics: {msg()}
            </p>
          )}
        </Show>

        <Show when={doctorReport()}>
          {(report) => (
            <Show
              when={report().checks.length > 0}
              fallback={<p class="empty-state">No diagnostic checks reported.</p>}
            >
              <div class="check-groups">
                <For each={groupedChecks()}>
                  {(section) => (
                    <div class="check-group">
                      <h4 class="group-heading">{groupLabel(section.group)}</h4>
                      <ul class="check-list">
                        <For each={section.checks}>
                          {(check) => (
                            <li class="check-row">
                              <div class="check-main">
                                <StatusBadge
                                  tone={badgeClassToTone(checkStatusClass(check.status))}
                                >
                                  {checkStatusLabel(check.status)}
                                </StatusBadge>
                                <span class="check-name">{check.name}</span>
                                <span class="check-duration tabular">
                                  {formatDuration(check.duration_ms)}
                                </span>
                              </div>
                              <p class="check-detail">{check.detail}</p>
                              <Show when={check.fix}>
                                {(fix) => (
                                  <p class="check-fix">
                                    <span class="fix-label">Fix:</span> {fix()}
                                  </p>
                                )}
                              </Show>
                            </li>
                          )}
                        </For>
                      </ul>
                    </div>
                  )}
                </For>
              </div>
            </Show>
          )}
        </Show>
      </section>

      <section class="health-section" aria-labelledby="runs-heading">
        <div class="section-head">
          <h3 id="runs-heading">Recent runs</h3>
        </div>
        <Show
          when={status().last_runs.length > 0}
          fallback={
            <EmptyLedgerState variant="sync" compact message="No sync runs recorded yet." />
          }
        >
          <ScrollRegion label="Recent sync runs table">
            <table class="runs-table">
              <thead>
                <tr>
                  <th scope="col">Provider</th>
                  <th scope="col">Status</th>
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
                <For each={status().last_runs}>
                  {(run) => (
                    <tr>
                      <td class="nowrap">
                        <span class="provider-cell">
                          <ProviderMark provider={run.provider} size="sm" />
                          <span>{run.provider}</span>
                          <Show when={run.dry_run}>
                            <StatusBadge tone="muted" variant="inline">
                              dry-run
                            </StatusBadge>
                          </Show>
                        </span>
                      </td>
                      <td class="nowrap">
                        <StatusBadge tone={badgeClassToTone(runStatusClass(run.status))}>
                          {run.status}
                        </StatusBadge>
                      </td>
                      <td class="num tabular">{run.orders_found}</td>
                      <td class="num tabular">{run.orders_processed}</td>
                      <td class="num tabular">{run.orders_skipped}</td>
                      <td class={["num", "tabular", { "count-fail": run.orders_errored > 0 }]}>
                        {run.orders_errored}
                      </td>
                      <td class="tabular nowrap">
                        <Show when={run.completed_at} fallback="—">
                          {(completedAt) => (
                            <time datetime={completedAt()}>{formatTimestamp(completedAt())}</time>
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
      </section>
    </div>
  );
}
