import { createMemo, createSignal, For, onSettled, Show } from "solid-js";
import { ApiError, isUnauthorizedError } from "../../api";
import { LoadingSkeleton } from "../../components/LoadingSkeleton";
import { ProviderMark } from "../../components/ProviderMark";
import { ScrollRegion } from "../../components/ScrollRegion";
import { badgeClassToTone, StatusBadge } from "../../components/StatusBadge";
import {
  ErrCodeMonarchAuthFailed,
  type HouseholdResponse,
  type OwnerMappingResponse,
  type OwnersListResponse,
} from "../../types.generated";
import { clearOwner, listOwners, setOwner } from "./api";
import "./owners.css";

type OwnersBanner =
  | { kind: "monarch_auth_failed"; message: string }
  | { kind: "unavailable"; message: string }
  | { kind: "error"; message: string };

interface OwnerOption {
  value: string;
  label: string;
}

function classifyError(err: unknown): OwnersBanner {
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

function buildOptions(household: HouseholdResponse): OwnerOption[] {
  const sharedValue = household.shared_value || "Shared";
  const options: OwnerOption[] = [];
  for (const member of household.members) {
    options.push({ value: member.config_value, label: member.label });
  }
  options.push({ value: sharedValue, label: "Shared" });
  return options;
}

function matchedOptionValue(row: OwnerMappingResponse, household: HouseholdResponse): string {
  const sharedValue = household.shared_value || "Shared";
  if (row.status === "unset") {
    return "";
  }
  if (row.is_shared || row.configured_owner?.toLowerCase() === sharedValue.toLowerCase()) {
    return sharedValue;
  }
  if (row.resolved_user_id) {
    const byId = household.members.find((m) => m.id === row.resolved_user_id);
    if (byId) {
      return byId.config_value;
    }
  }
  if (row.configured_owner) {
    const byConfig = household.members.find((m) => m.config_value === row.configured_owner);
    if (byConfig) {
      return byConfig.config_value;
    }
  }
  return "";
}

function statusBadge(row: OwnerMappingResponse): { label: string; cls: string } {
  if (row.status === "ok") {
    return row.is_shared
      ? { label: "Shared", cls: "badge-ok" }
      : { label: "Mapped", cls: "badge-ok" };
  }
  if (row.status === "invalid") {
    return { label: "Invalid", cls: "badge-fail" };
  }
  if (row.status === "fallback") {
    return { label: "Fallback", cls: "badge-muted" };
  }
  return { label: "Unset", cls: "badge-muted" };
}

function buildDraftMap(data: OwnersListResponse): Record<string, string> {
  const next: Record<string, string> = {};
  for (const row of data.mappings) {
    next[row.target] = matchedOptionValue(row, data.household);
  }
  return next;
}

export function OwnersView() {
  const [data, setData] = createSignal<OwnersListResponse | null>(null);
  const [loading, setLoading] = createSignal(true);
  const [loadBanner, setLoadBanner] = createSignal<OwnersBanner | null>(null);
  const [actionBanner, setActionBanner] = createSignal<OwnersBanner | null>(null);
  const [successMessage, setSuccessMessage] = createSignal<string | null>(null);
  const [readOnlyMessage, setReadOnlyMessage] = createSignal<string | null>(null);
  const [drafts, setDrafts] = createSignal<Record<string, string>>({});
  const [busyTargets, setBusyTargets] = createSignal<Record<string, boolean>>({});
  const [authError, setAuthError] = createSignal<ApiError | null>(null);

  let disposed = false;
  let listSeq = 0;
  let needsFallbackReload = false;
  const mutationSeq = new Map<string, number>();

  // Propagate local API 401 unauthorized to the enclosing <Errored> token prompt.
  const authGuard = createMemo(() => {
    const err = authError();
    if (err) {
      throw err;
    }
    return null;
  });

  const ownerOptions = createMemo(() => {
    const current = data();
    return current ? buildOptions(current.household) : [];
  });

  function setTargetBusy(target: string, busy: boolean) {
    setBusyTargets((prev) => {
      if (busy) {
        return { ...prev, [target]: true };
      }
      const next = { ...prev };
      delete next[target];
      return next;
    });
  }

  function updateDraft(target: string, value: string) {
    setDrafts((prev) => ({ ...prev, [target]: value }));
  }

  async function loadOwners(opts?: { keepSuccess?: boolean }) {
    const seq = ++listSeq;
    setLoading(true);
    setLoadBanner(null);
    if (!opts?.keepSuccess) {
      setActionBanner(null);
      setSuccessMessage(null);
    }
    try {
      const res = await listOwners();
      if (disposed || seq !== listSeq) {
        return;
      }
      needsFallbackReload = false;
      setData(res);
      setDrafts(buildDraftMap(res));
    } catch (err) {
      if (disposed || seq !== listSeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      setLoadBanner(classifyError(err));
    } finally {
      if (!disposed && seq === listSeq) {
        setLoading(false);
      }
    }
  }

  onSettled(() => {
    void loadOwners();
    return () => {
      disposed = true;
    };
  });

  async function handleSave(row: OwnerMappingResponse) {
    if (readOnlyMessage() !== null || busyTargets()[row.target]) {
      return;
    }
    const selected = (drafts()[row.target] ?? "").trim();
    if (!selected) {
      return;
    }
    const mSeq = (mutationSeq.get(row.target) ?? 0) + 1;
    mutationSeq.set(row.target, mSeq);
    setTargetBusy(row.target, true);
    setActionBanner(null);
    setSuccessMessage(null);
    try {
      const res = await setOwner(row.target, selected);
      if (disposed || mutationSeq.get(row.target) !== mSeq) {
        return;
      }
      // Invalidate any earlier in-flight listOwners() so it cannot overwrite the saved row.
      listSeq++;
      setLoading(false);
      let nextDraft: string | undefined;
      setData((prev) => {
        if (!prev) {
          return prev;
        }
        const mappings = prev.mappings.map((item) =>
          item.target === res.target
            ? {
                ...item,
                configured_owner: res.configured_owner,
                resolved_label: res.resolved_label,
                resolved_user_id: res.resolved_user_id,
                is_shared: res.is_shared,
                status: "ok",
                error: undefined,
              }
            : item,
        );
        const updatedRow = mappings.find((m) => m.target === res.target);
        if (updatedRow) {
          nextDraft = matchedOptionValue(updatedRow, prev.household);
        }
        return { ...prev, mappings };
      });
      if (nextDraft !== undefined) {
        updateDraft(res.target, nextDraft);
      }
      setSuccessMessage(`Saved owner for ${row.display_name}: ${res.resolved_label}.`);
      if (needsFallbackReload) {
        void loadOwners({ keepSuccess: true });
      }
    } catch (err) {
      if (disposed || mutationSeq.get(row.target) !== mSeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 403) {
        setReadOnlyMessage(err.message || "Owner mutations are only allowed on loopback binds.");
        return;
      }
      setActionBanner(classifyError(err));
    } finally {
      if (!disposed && mutationSeq.get(row.target) === mSeq) {
        setTargetBusy(row.target, false);
      }
    }
  }

  async function handleClear(row: OwnerMappingResponse) {
    if (readOnlyMessage() !== null || busyTargets()[row.target] || !row.configured_owner) {
      return;
    }
    const mSeq = (mutationSeq.get(row.target) ?? 0) + 1;
    mutationSeq.set(row.target, mSeq);
    setTargetBusy(row.target, true);
    setActionBanner(null);
    setSuccessMessage(null);
    try {
      const res = await clearOwner(row.target);
      if (disposed || mutationSeq.get(row.target) !== mSeq) {
        return;
      }
      listSeq++;
      setLoading(false);
      if (res.effective_owner) {
        const effectiveOwner = res.effective_owner;
        let nextDraft: string | undefined;
        setData((prev) => {
          if (!prev) {
            return prev;
          }
          const mappings = prev.mappings.map((item) =>
            item.target === res.target
              ? {
                  ...item,
                  configured_owner: effectiveOwner,
                  resolved_label: undefined,
                  resolved_user_id: undefined,
                  is_shared: false,
                  status: "fallback",
                  error: undefined,
                }
              : item,
          );
          const updatedRow = mappings.find((m) => m.target === res.target);
          if (updatedRow) {
            nextDraft = matchedOptionValue(updatedRow, prev.household);
          }
          return { ...prev, mappings };
        });
        if (nextDraft !== undefined) {
          updateDraft(res.target, nextDraft);
        }
        needsFallbackReload = true;
        setSuccessMessage(
          `Cleared owners.yaml override for ${row.display_name}; base fallback "${effectiveOwner}" is active.`,
        );
        await loadOwners({ keepSuccess: true });
      } else {
        setData((prev) => {
          if (!prev) {
            return prev;
          }
          const mappings = prev.mappings.map((item) =>
            item.target === res.target
              ? {
                  ...item,
                  configured_owner: undefined,
                  resolved_label: undefined,
                  resolved_user_id: undefined,
                  is_shared: false,
                  status: "unset",
                  error: undefined,
                }
              : item,
          );
          return { ...prev, mappings };
        });
        updateDraft(res.target, "");
        setSuccessMessage(`Cleared owner for ${row.display_name}.`);
        if (needsFallbackReload) {
          void loadOwners({ keepSuccess: true });
        }
      }
    } catch (err) {
      if (disposed || mutationSeq.get(row.target) !== mSeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 403) {
        setReadOnlyMessage(err.message || "Owner mutations are only allowed on loopback binds.");
        return;
      }
      setActionBanner(classifyError(err));
    } finally {
      if (!disposed && mutationSeq.get(row.target) === mSeq) {
        setTargetBusy(row.target, false);
      }
    }
  }

  function renderBanner(banner: () => OwnersBanner, errorPrefix: string, showRetry: boolean) {
    return (
      <div
        role={banner().kind === "unavailable" ? "status" : "alert"}
        class={["error-panel", banner().kind === "unavailable" ? "notice-banner" : "error-banner"]}
      >
        <p>
          {banner().kind === "unavailable"
            ? `Owners unavailable: ${banner().message}`
            : banner().kind === "monarch_auth_failed"
              ? `Monarch authentication failed: ${banner().message} Reconnect Monarch to continue; your local API token was kept.`
              : `${errorPrefix}: ${banner().message}`}
        </p>
        {showRetry ? (
          <button type="button" class="btn-secondary" onClick={() => void loadOwners()}>
            Retry
          </button>
        ) : null}
      </div>
    );
  }

  return (
    <section class="owners-stack" aria-labelledby="owners-heading">
      {authGuard()}

      <header class="page-masthead">
        <div class="page-masthead-copy">
          <p class="page-kicker">Setup</p>
          <h2 id="owners-heading">Household owners</h2>
          <p class="page-subtitle">
            Map each retail target to a Monarch household member or Shared ownership.
          </p>
        </div>
        <div class="page-masthead-actions">
          <button
            type="button"
            class="btn-secondary"
            disabled={loading()}
            aria-busy={loading() ? "true" : "false"}
            onClick={() => void loadOwners()}
          >
            {loading() ? "Refreshing…" : "Refresh"}
          </button>
        </div>
      </header>

      <Show when={readOnlyMessage()}>
        {(msg) => (
          <p role="status" class="owners-notice-warn">
            Read-only mode: {msg()} Existing mappings remain visible.
          </p>
        )}
      </Show>

      <Show when={loadBanner()}>
        {(banner) => renderBanner(banner, "Could not load household owners", true)}
      </Show>

      <Show when={actionBanner()}>
        {(banner) => renderBanner(banner, "Could not update household owner", false)}
      </Show>

      <Show when={successMessage()}>
        {(msg) => (
          <p role="status" class="owners-notice-success">
            {msg()}
          </p>
        )}
      </Show>

      <Show when={loading() && !data()}>
        <LoadingSkeleton label="Loading household owners…" rows={4} />
      </Show>

      <Show when={data()}>
        {(loaded) => (
          <>
            <div class="card owners-household-strip">
              <div class="section-head">
                <div class="owners-household-meta">
                  <strong>{loaded().household.name || "Monarch household"}</strong>
                  <span class="meta-label tabular">
                    · {loaded().household.members.length}{" "}
                    {loaded().household.members.length === 1 ? "member" : "members"}
                  </span>
                </div>
                <div class="household-members">
                  <For each={loaded().household.members}>
                    {(member) => <span class="household-member-chip">{member.label}</span>}
                  </For>
                  <StatusBadge tone="ok" variant="inline">
                    {loaded().household.shared_value || "Shared"}
                  </StatusBadge>
                </div>
              </div>
            </div>

            <Show
              when={loaded().mappings.length > 0}
              fallback={<p class="empty-state">No retail targets configured yet.</p>}
            >
              <ScrollRegion label="Household owner mappings table">
                <table class="owners-table">
                  <thead>
                    <tr>
                      <th scope="col">Target</th>
                      <th scope="col">Status</th>
                      <th scope="col">Current owner</th>
                      <th scope="col">Assign</th>
                    </tr>
                  </thead>
                  <tbody>
                    <For each={loaded().mappings}>
                      {(row) => {
                        const badge = () => statusBadge(row);
                        const isBusy = () => Boolean(busyTargets()[row.target]);
                        const isReadOnly = () => readOnlyMessage() !== null;
                        const currentMatch = () => matchedOptionValue(row, loaded().household);
                        const draftValue = () => drafts()[row.target] ?? "";
                        const isDirty = () =>
                          draftValue().trim() !== "" &&
                          (row.status !== "ok" || draftValue() !== currentMatch());
                        const saveDisabled = () => isReadOnly() || isBusy() || !isDirty();
                        return (
                          <tr class={{ "owner-row-dirty": isDirty() && !isReadOnly() }}>
                            <td>
                              <div class="owner-target-row">
                                <ProviderMark provider={row.target} size="md" />
                                <div class="owner-target-cell">
                                  <span class="owner-display-name">{row.display_name}</span>
                                  <code class="owner-target-key">{row.target}</code>
                                </div>
                              </div>
                            </td>
                            <td>
                              <div class="owner-status-cell">
                                <StatusBadge
                                  tone={badgeClassToTone(badge().cls)}
                                  variant={
                                    row.status === "invalid" || row.status === "unset"
                                      ? "pill"
                                      : "inline"
                                  }
                                >
                                  {badge().label}
                                </StatusBadge>
                                <Show when={row.error}>
                                  {(errMsg) => <p class="owner-error-text">{errMsg()}</p>}
                                </Show>
                              </div>
                            </td>
                            <td>
                              <span>{row.resolved_label || row.configured_owner || "—"}</span>
                              <Show
                                when={
                                  row.configured_owner &&
                                  row.resolved_label &&
                                  row.configured_owner !== row.resolved_label
                                }
                              >
                                <span class="owner-resolved-meta">
                                  Configured: <code>{row.configured_owner}</code>
                                </span>
                              </Show>
                            </td>
                            <td class="owner-controls-cell">
                              <div class="owner-controls">
                                <select
                                  class="select owner-select"
                                  aria-label={`Owner for ${row.display_name}`}
                                  value={draftValue()}
                                  disabled={isReadOnly() || isBusy()}
                                  onChange={(e) => updateDraft(row.target, e.currentTarget.value)}
                                >
                                  <option value="">— Select owner —</option>
                                  <For each={ownerOptions()}>
                                    {(opt) => <option value={opt.value}>{opt.label}</option>}
                                  </For>
                                </select>
                                <button
                                  type="button"
                                  class={
                                    saveDisabled() ? "btn-secondary owner-save-idle" : "btn-primary"
                                  }
                                  disabled={saveDisabled()}
                                  onClick={() => void handleSave(row)}
                                >
                                  {isBusy() ? "Saving…" : "Save"}
                                </button>
                                <button
                                  type="button"
                                  class="btn-secondary"
                                  disabled={isReadOnly() || isBusy() || !row.configured_owner}
                                  onClick={() => void handleClear(row)}
                                >
                                  Clear
                                </button>
                              </div>
                            </td>
                          </tr>
                        );
                      }}
                    </For>
                  </tbody>
                </table>
              </ScrollRegion>
            </Show>
          </>
        )}
      </Show>
    </section>
  );
}
