import { createMemo, createSignal, For, onSettled, Show } from "solid-js";
import { ApiError, isUnauthorizedError } from "../../api";
import { ChevronRightIcon } from "../../components/Icons";
import { ProviderMark } from "../../components/ProviderMark";
import { badgeClassToTone, StatusBadge } from "../../components/StatusBadge";
import { formatTimestamp } from "../../format";
import {
  type AuthStatusResponse,
  type ConnectFlowResponse,
  type ConnectTargetResponse,
  type ConnectTargetsResponse,
  type EffectiveBackendResponse,
  ErrCodeConflict,
  ErrCodeForbidden,
  ErrCodeLocalServerUnreachable,
  ErrCodeModelNotFound,
  ErrCodeServiceUnavailable,
  ErrCodeTooManyRequests,
  type LocalServerResponse,
  type ProvidersResponse,
  type ProviderTargetResponse,
  type RedactedStatus,
} from "../../types.generated";
import {
  cancelAuthFlow,
  cancelConnectFlow,
  disconnectAuth,
  disconnectTarget,
  discoverLocalLLMs,
  getAuthFlow,
  getAuthStatus,
  getConnectFlow,
  listConnectTargets,
  listProviders,
  saveAPIKey,
  selectLocalLLM,
  setActiveAuth,
  startAuth,
  startConnect,
} from "./api";
import "./connect.css";

const POLL_INTERVAL_MS = 1000;
const CUSTOM_ACCOUNT_OPTION = "__custom__";
const ACCOUNT_NAME_PATTERN = /^[a-zA-Z0-9_-]+$/;

type LoadResult<T> =
  | { kind: "ok"; data: T }
  | { kind: "forbidden"; message: string }
  | { kind: "unavailable"; message: string }
  | { kind: "error"; message: string };

interface ActionFeedback {
  kind: "error" | "unavailable";
  message: string;
}

interface AuthFlowState {
  flow_id: string;
  provider: string;
  status: string;
  auth_url?: string;
  redirect_uri?: string;
  expires_at?: string;
  browser_opened?: boolean;
  credential?: RedactedStatus;
  error?: string;
}

const AI_PROVIDER_LABELS: Record<string, string> = {
  chatgpt: "ChatGPT",
  openrouter: "OpenRouter",
  ollama: "Ollama",
  lmstudio: "LM Studio",
  openai: "OpenAI",
  anthropic: "Anthropic",
  gemini: "Gemini",
};

interface APIKeyProviderOption {
  value: "openai" | "anthropic" | "gemini" | "openrouter";
  label: string;
  portalUrl: string;
  portalLabel: string;
  modelPlaceholder: string;
}

const DEFAULT_API_KEY_PROVIDER: APIKeyProviderOption = {
  value: "openai",
  label: "OpenAI",
  portalUrl: "https://platform.openai.com/api-keys",
  portalLabel: "OpenAI API keys",
  modelPlaceholder: "Provider default (e.g. gpt-4.1-mini)",
};

const API_KEY_PROVIDERS: readonly APIKeyProviderOption[] = [
  DEFAULT_API_KEY_PROVIDER,
  {
    value: "anthropic",
    label: "Anthropic",
    portalUrl: "https://platform.claude.com/settings/keys",
    portalLabel: "Anthropic Console keys",
    modelPlaceholder: "Provider default (e.g. claude-sonnet-4-5)",
  },
  {
    value: "gemini",
    label: "Gemini",
    portalUrl: "https://aistudio.google.com/apikey",
    portalLabel: "Google AI Studio keys",
    modelPlaceholder: "Provider default (e.g. gemini-2.5-flash)",
  },
  {
    value: "openrouter",
    label: "OpenRouter",
    portalUrl: "https://openrouter.ai/keys",
    portalLabel: "OpenRouter keys",
    modelPlaceholder: "Provider default (e.g. openrouter/free)",
  },
];

function providerLabel(name: string): string {
  return AI_PROVIDER_LABELS[name.toLowerCase()] ?? name;
}

function isLocalProvider(cred: RedactedStatus): boolean {
  const lower = cred.provider.toLowerCase();
  return cred.kind === "local" || lower === "ollama" || lower === "lmstudio";
}

function canActivateCredential(cred: RedactedStatus): boolean {
  if (cred.expired) {
    return false;
  }
  return isLocalProvider(cred) || cred.has_secret;
}

function isAbortError(err: unknown): boolean {
  return err instanceof DOMException && err.name === "AbortError";
}

function isForbiddenError(err: unknown): boolean {
  return err instanceof ApiError && (err.status === 403 || err.code === ErrCodeForbidden);
}

function validateHttpsAuthUrl(raw?: string): string | null {
  if (!raw) {
    return null;
  }
  const trimmed = raw.trim();
  if (trimmed.length === 0) {
    return null;
  }
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== "https:" || parsed.hostname.length === 0) {
      return null;
    }
    return parsed.href;
  } catch {
    return null;
  }
}

function isConnectTerminal(state: string): boolean {
  return (
    state === "completed" ||
    state === "failed" ||
    state === "canceled" ||
    state === "cancelled" ||
    state === "expired"
  );
}

function isAuthTerminal(status: string): boolean {
  return (
    status === "completed" ||
    status === "failed" ||
    status === "cancelled" ||
    status === "canceled" ||
    status === "expired"
  );
}

function flowStateLabel(state: string): string {
  switch (state) {
    case "starting":
      return "Starting…";
    case "waiting_for_login":
      return "Waiting for login…";
    case "validating":
      return "Validating…";
    case "committing":
      return "Saving credentials…";
    case "pending":
      return "Waiting for authorization…";
    case "completed":
      return "Completed";
    case "failed":
      return "Failed";
    case "canceled":
    case "cancelled":
      return "Canceled";
    case "expired":
      return "Expired";
    default:
      return state;
  }
}

function flowBadgeClass(state: string): string {
  switch (state) {
    case "completed":
      return "badge-ok";
    case "starting":
    case "waiting_for_login":
    case "validating":
    case "committing":
    case "pending":
      return "badge-warn";
    case "failed":
    case "expired":
      return "badge-fail";
    default:
      return "badge-muted";
  }
}

function providerStatusBadgeClass(status: string): string {
  switch (status) {
    case "configured":
      return "badge-ok";
    case "not_configured":
      return "badge-warn";
    case "disabled":
    case "excluded":
      return "badge-muted";
    default:
      return "badge-muted";
  }
}

function describeActionError(err: unknown): {
  kind: "forbidden" | "unavailable" | "error";
  message: string;
} {
  if (err instanceof ApiError) {
    if (err.status === 403 || err.code === ErrCodeForbidden) {
      return {
        kind: "forbidden",
        message: "Local loopback access required for credential setup.",
      };
    }
    if (err.status === 429 || err.code === ErrCodeTooManyRequests) {
      return {
        kind: "error",
        message: `Too many active flows: ${err.message}`,
      };
    }
    if (err.status === 409 || err.code === ErrCodeConflict) {
      return {
        kind: "error",
        message: `Conflict: ${err.message}`,
      };
    }
    if (err.status === 422 && err.code === ErrCodeLocalServerUnreachable) {
      return {
        kind: "error",
        message: `Local server unreachable: ${err.message}`,
      };
    }
    if (err.status === 422 && err.code === ErrCodeModelNotFound) {
      return {
        kind: "error",
        message: `Model not found: ${err.message}`,
      };
    }
    if (err.status === 422) {
      return {
        kind: "error",
        message: `Validation error: ${err.message}`,
      };
    }
    if (err.status === 503 || err.code === ErrCodeServiceUnavailable) {
      return {
        kind: "unavailable",
        message: `Service unavailable: ${err.message}`,
      };
    }
    return { kind: "error", message: err.message };
  }
  return {
    kind: "error",
    message: err instanceof Error ? err.message : String(err),
  };
}

async function loadSafe<T>(fn: () => Promise<T>): Promise<LoadResult<T>> {
  try {
    return { kind: "ok", data: await fn() };
  } catch (err) {
    if (isUnauthorizedError(err)) {
      throw err;
    }
    if (isForbiddenError(err)) {
      return {
        kind: "forbidden",
        message: "Local loopback access required for credential setup.",
      };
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

function isNotFoundError(err: unknown): boolean {
  return err instanceof ApiError && err.status === 404;
}

function isConflictError(err: unknown): boolean {
  return err instanceof ApiError && (err.status === 409 || err.code === ErrCodeConflict);
}

function collectKnownAccounts(
  target: ConnectTargetResponse,
  providers: readonly ProviderTargetResponse[],
): string[] {
  const seen = new Set<string>();
  const accounts: string[] = [];
  const targetName = target.name.toLowerCase();
  const statusAccounts = target.status?.accounts ?? [];
  const hasLegacyAlias = statusAccounts.some((acct) => {
    const trimmed = acct.trim();
    return trimmed.length > 0 && !ACCOUNT_NAME_PATTERN.test(trimmed);
  });
  const providerAccounts = new Set<string>();

  for (const p of providers) {
    if (p.provider.toLowerCase() === targetName && p.account) {
      const trimmed = p.account.trim();
      if (ACCOUNT_NAME_PATTERN.test(trimmed)) {
        providerAccounts.add(trimmed);
      }
    }
  }

  for (const acct of statusAccounts) {
    const trimmed = acct.trim();
    if (!trimmed || !ACCOUNT_NAME_PATTERN.test(trimmed)) {
      continue;
    }
    // Costco/Amazon Status() map legacy "" credentials to "default" unless both
    // legacy ("~/.costco") and named "default" coexist. Omit unconfirmed
    // "default" so the built-in "Default account" ("") option routes safely.
    if (trimmed === "default" && !hasLegacyAlias && !providerAccounts.has("default")) {
      continue;
    }
    if (!seen.has(trimmed)) {
      seen.add(trimmed);
      accounts.push(trimmed);
    }
  }

  for (const acct of providerAccounts) {
    if (!seen.has(acct)) {
      seen.add(acct);
      accounts.push(acct);
    }
  }

  return accounts;
}

function unavailableMessage<T>(res: LoadResult<T>): string | undefined {
  return res.kind === "unavailable" ? res.message : undefined;
}

function errorMessage<T>(res: LoadResult<T>): string | undefined {
  return res.kind === "error" ? res.message : undefined;
}

function defaultModelForServer(server: LocalServerResponse): string {
  if (server.recommended_model && server.models.includes(server.recommended_model)) {
    return server.recommended_model;
  }
  return server.models[0] ?? "";
}

export function ConnectView() {
  // Initial loads live inside ConnectView so App's boundaryKey remount resets
  // them cleanly on Retry, Unlock, Clear token, and navigation.
  // Never call discoverLocalLLMs() on mount; local servers are probed only on explicit click.
  const initialTargets = createMemo(() => loadSafe<ConnectTargetsResponse>(listConnectTargets));
  const initialAuthStatus = createMemo(() => loadSafe<AuthStatusResponse>(getAuthStatus));
  const initialProviders = createMemo(() => loadSafe<ProvidersResponse>(listProviders));

  const [targetsOverride, setTargetsOverride] = createSignal<LoadResult<ConnectTargetsResponse>>();
  const [authStatusOverride, setAuthStatusOverride] =
    createSignal<LoadResult<AuthStatusResponse>>();
  const [providersOverride, setProvidersOverride] = createSignal<LoadResult<ProvidersResponse>>();
  const [targetsRefreshFeedback, setTargetsRefreshFeedback] = createSignal<ActionFeedback | null>(
    null,
  );
  const [authRefreshFeedback, setAuthRefreshFeedback] = createSignal<ActionFeedback | null>(null);
  const [providersRefreshFeedback, setProvidersRefreshFeedback] =
    createSignal<ActionFeedback | null>(null);
  const [authError, setAuthError] = createSignal<ApiError | null>(null);
  const [loopbackForbidden, setLoopbackForbidden] = createSignal(false);

  // Per-target connect state
  const [accountChoices, setAccountChoices] = createSignal<Record<string, string>>({});
  const [customAccounts, setCustomAccounts] = createSignal<Record<string, string>>({});
  const [pasteDrafts, setPasteDrafts] = createSignal<Record<string, string>>({});
  const [connectFlows, setConnectFlows] = createSignal<Record<string, ConnectFlowResponse>>({});
  const [connectPollStopped, setConnectPollStopped] = createSignal<Record<string, boolean>>({});
  const [connectBusy, setConnectBusy] = createSignal<Record<string, boolean>>({});
  const [connectFeedback, setConnectFeedback] = createSignal<Record<string, ActionFeedback>>({});

  // Per-provider AI OAuth state
  const [authFlows, setAuthFlows] = createSignal<Record<string, AuthFlowState>>({});
  const [authPollStopped, setAuthPollStopped] = createSignal<Record<string, boolean>>({});
  const [authBusy, setAuthBusy] = createSignal<Record<string, boolean>>({});
  const [authFeedback, setAuthFeedback] = createSignal<Record<string, ActionFeedback>>({});

  // Shared inline disconnect confirm key: "target:<name>" or "cred:<provider>"
  const [confirmDisconnectKey, setConfirmDisconnectKey] = createSignal<string | null>(null);
  const [disconnectBusy, setDisconnectBusy] = createSignal<Record<string, boolean>>({});
  const [credFeedback, setCredFeedback] = createSignal<ActionFeedback | null>(null);

  // Cloud AI API-key form state (key input is cleared on success and unmount)
  const [apiKeyProvider, setApiKeyProvider] = createSignal<APIKeyProviderOption["value"]>("openai");
  const [apiKeyInput, setApiKeyInput] = createSignal("");
  const [apiKeyModel, setApiKeyModel] = createSignal("");
  const [savingApiKey, setSavingApiKey] = createSignal(false);
  const [apiKeyFeedback, setApiKeyFeedback] = createSignal<ActionFeedback | null>(null);
  const [apiKeyNotice, setApiKeyNotice] = createSignal<string | null>(null);
  const [authShadowWarning, setAuthShadowWarning] = createSignal<{
    provider: string;
    message: string;
  } | null>(null);

  // Active-provider switching and inline model editor
  const [switchingProvider, setSwitchingProvider] = createSignal<string | null>(null);
  const [editingModelProvider, setEditingModelProvider] = createSignal<string | null>(null);
  const [modelDraft, setModelDraft] = createSignal("");

  // Local LLM discovery & selection (explicit user action only)
  const [localServers, setLocalServers] = createSignal<LocalServerResponse[] | null>(null);
  const [discovering, setDiscovering] = createSignal(false);
  const [localFeedback, setLocalFeedback] = createSignal<ActionFeedback | null>(null);
  const [localSelectionWarnings, setLocalSelectionWarnings] = createSignal<{
    provider: string;
    effectiveProvider: string;
    warnings: string[];
  } | null>(null);
  const [selectedLocalModels, setSelectedLocalModels] = createSignal<Record<string, string>>({});
  const [selectingLocal, setSelectingLocal] = createSignal<Record<string, boolean>>({});

  let disposed = false;
  let targetsSeq = 0;
  let authStatusSeq = 0;
  let providersSeq = 0;
  let discoverSeq = 0;
  let selectLocalSeq = 0;
  let authMutationSeq = 0;
  let lastAppliedAuthMutationSeq = 0;
  let saveApiKeySeq = 0;
  let switchActiveSeq = 0;

  const connectPollTimers = new Map<string, ReturnType<typeof setTimeout>>();
  const connectPollControllers = new Map<string, AbortController>();
  const connectPollSeq = new Map<string, number>();
  const connectActionSeq = new Map<string, number>();

  const authPollTimers = new Map<string, ReturnType<typeof setTimeout>>();
  const authPollControllers = new Map<string, AbortController>();
  const authPollSeq = new Map<string, number>();
  const authActionSeq = new Map<string, number>();

  function nextConnectActionSeq(target: string): number {
    const next = (connectActionSeq.get(target) ?? 0) + 1;
    connectActionSeq.set(target, next);
    return next;
  }

  function nextAuthActionSeq(provider: string): number {
    const next = (authActionSeq.get(provider) ?? 0) + 1;
    authActionSeq.set(provider, next);
    return next;
  }

  function stopConnectPoll(target: string) {
    connectPollSeq.set(target, (connectPollSeq.get(target) ?? 0) + 1);
    const timer = connectPollTimers.get(target);
    if (timer !== undefined) {
      clearTimeout(timer);
      connectPollTimers.delete(target);
    }
    const controller = connectPollControllers.get(target);
    if (controller) {
      controller.abort();
      connectPollControllers.delete(target);
    }
  }

  function stopAuthPoll(provider: string) {
    authPollSeq.set(provider, (authPollSeq.get(provider) ?? 0) + 1);
    const timer = authPollTimers.get(provider);
    if (timer !== undefined) {
      clearTimeout(timer);
      authPollTimers.delete(provider);
    }
    const controller = authPollControllers.get(provider);
    if (controller) {
      controller.abort();
      authPollControllers.delete(provider);
    }
  }

  onSettled(() => {
    return () => {
      disposed = true;
      setApiKeyInput("");
      setApiKeyModel("");
      setModelDraft("");
      for (const timer of connectPollTimers.values()) {
        clearTimeout(timer);
      }
      connectPollTimers.clear();
      for (const controller of connectPollControllers.values()) {
        controller.abort();
      }
      connectPollControllers.clear();

      for (const timer of authPollTimers.values()) {
        clearTimeout(timer);
      }
      authPollTimers.clear();
      for (const controller of authPollControllers.values()) {
        controller.abort();
      }
      authPollControllers.clear();
    };
  });

  // Propagate 401 unauthorized from mutations/polls into App's <Errored>.
  const authGuard = createMemo(() => {
    const err = authError();
    if (err) {
      throw err;
    }
    return null;
  });

  const targetsResult = () => targetsOverride() ?? initialTargets();
  const authStatusResult = () => authStatusOverride() ?? initialAuthStatus();
  const providersResult = () => providersOverride() ?? initialProviders();

  const showLoopbackBanner = createMemo(
    () =>
      loopbackForbidden() ||
      targetsResult().kind === "forbidden" ||
      authStatusResult().kind === "forbidden",
  );

  const guidedTargets = createMemo<ConnectTargetResponse[]>(() => {
    const res = targetsResult();
    return res.kind === "ok" ? res.data.targets : [];
  });

  const providerList = createMemo<ProviderTargetResponse[]>(() => {
    const res = providersResult();
    return res.kind === "ok" ? res.data.providers : [];
  });

  const cliOnlyProviders = createMemo<ProviderTargetResponse[]>(() => {
    const all = providerList();
    const res = targetsResult();
    if (res.kind !== "ok") {
      return all;
    }
    const guidedNames = new Set(res.data.targets.map((t) => t.name.toLowerCase()));
    return all.filter((p) => !guidedNames.has(p.provider.toLowerCase()));
  });

  const authStatus = createMemo<AuthStatusResponse | undefined>(() => {
    const res = authStatusResult();
    return res.kind === "ok" ? res.data : undefined;
  });

  const oauthProviders = createMemo<string[]>(() => {
    const st = authStatus();
    if (!st) {
      return [];
    }
    return st.registered_providers.filter((p) => {
      const lower = p.toLowerCase();
      return lower !== "ollama" && lower !== "lmstudio";
    });
  });

  function savedCredentialFor(provider: string): RedactedStatus | undefined {
    const st = authStatus();
    if (!st) {
      return undefined;
    }
    const lower = provider.toLowerCase();
    return st.credentials.find((c) => c.provider.toLowerCase() === lower);
  }

  const selectedApiKeyOption = createMemo<APIKeyProviderOption>(
    () => API_KEY_PROVIDERS.find((p) => p.value === apiKeyProvider()) ?? DEFAULT_API_KEY_PROVIDER,
  );

  const effectiveWarnings = createMemo<string[]>(() => {
    const st = authStatus();
    const base = st?.effective_backend.warnings ?? [];
    const transient = localSelectionWarnings();
    if (
      !transient ||
      transient.warnings.length === 0 ||
      (st?.effective_backend.provider ?? "").toLowerCase() !== transient.effectiveProvider
    ) {
      return base;
    }
    const seen = new Set(base);
    return [...base, ...transient.warnings.filter((w) => !seen.has(w))];
  });

  function resolveAccountChoice(target: ConnectTargetResponse): string {
    if (!target.supports_accounts) {
      return "";
    }
    const choice = (accountChoices()[target.name] ?? "").trim();
    if (!choice || choice === CUSTOM_ACCOUNT_OPTION) {
      return choice;
    }
    return collectKnownAccounts(target, providerList()).includes(choice) ? choice : "";
  }

  function resolveSelectedAccount(target: ConnectTargetResponse): string {
    const choice = resolveAccountChoice(target);
    if (choice === CUSTOM_ACCOUNT_OPTION) {
      return (customAccounts()[target.name] ?? "").trim();
    }
    return choice;
  }

  function validateSelectedAccount(
    target: ConnectTargetResponse,
  ): { ok: true; account: string } | { ok: false; message: string } {
    const choice = resolveAccountChoice(target);
    if (choice === CUSTOM_ACCOUNT_OPTION) {
      const custom = (customAccounts()[target.name] ?? "").trim();
      if (!custom) {
        return { ok: false, message: "Enter an account name or choose Default account." };
      }
      return { ok: true, account: custom };
    }
    return { ok: true, account: choice };
  }

  function setDisconnectBusyFlag(key: string, busy: boolean) {
    setDisconnectBusy((prev) => {
      if (busy) {
        return prev[key] ? prev : { ...prev, [key]: true };
      }
      if (!(key in prev)) {
        return prev;
      }
      const next = { ...prev };
      delete next[key];
      return next;
    });
  }

  function setSelectingLocalFlag(key: string, busy: boolean) {
    setSelectingLocal((prev) => {
      if (busy) {
        return prev[key] ? prev : { ...prev, [key]: true };
      }
      if (!(key in prev)) {
        return prev;
      }
      const next = { ...prev };
      delete next[key];
      return next;
    });
  }

  function setConnectBusyFlag(target: string, busy: boolean) {
    setConnectBusy((prev) => ({ ...prev, [target]: busy }));
  }

  function setConnectTargetFeedback(target: string, feedback: ActionFeedback | undefined) {
    setConnectFeedback((prev) => {
      const next = { ...prev };
      if (feedback) {
        next[target] = feedback;
      } else {
        delete next[target];
      }
      return next;
    });
  }

  function setAuthBusyFlag(provider: string, busy: boolean) {
    setAuthBusy((prev) => ({ ...prev, [provider]: busy }));
  }

  function setAuthProviderFeedback(provider: string, feedback: ActionFeedback | undefined) {
    setAuthFeedback((prev) => {
      const next = { ...prev };
      if (feedback) {
        next[provider] = feedback;
      } else {
        delete next[provider];
      }
      return next;
    });
  }

  function clearPasteDraft(target: string) {
    setPasteDrafts((prev) => {
      if (!(target in prev) || prev[target] === "") {
        return prev;
      }
      return { ...prev, [target]: "" };
    });
  }

  function setConnectPollStoppedFlag(target: string, stopped: boolean) {
    setConnectPollStopped((prev) => {
      if (stopped) {
        return prev[target] ? prev : { ...prev, [target]: true };
      }
      if (!(target in prev)) {
        return prev;
      }
      const next = { ...prev };
      delete next[target];
      return next;
    });
  }

  function setAuthPollStoppedFlag(provider: string, stopped: boolean) {
    setAuthPollStopped((prev) => {
      if (stopped) {
        return prev[provider] ? prev : { ...prev, [provider]: true };
      }
      if (!(provider in prev)) {
        return prev;
      }
      const next = { ...prev };
      delete next[provider];
      return next;
    });
  }

  function removeConnectFlow(target: string) {
    setConnectPollStoppedFlag(target, false);
    setConnectFlows((prev) => {
      if (!(target in prev)) {
        return prev;
      }
      const next = { ...prev };
      delete next[target];
      return next;
    });
  }

  function removeAuthFlow(provider: string) {
    setAuthPollStoppedFlag(provider, false);
    setAuthFlows((prev) => {
      if (!(provider in prev)) {
        return prev;
      }
      const next = { ...prev };
      delete next[provider];
      return next;
    });
  }

  async function refreshTargets() {
    const seq = ++targetsSeq;
    try {
      const data = await listConnectTargets();
      if (disposed || seq !== targetsSeq) {
        return;
      }
      setTargetsRefreshFeedback(null);
      setTargetsOverride({ kind: "ok", data });
    } catch (err) {
      if (disposed || seq !== targetsSeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      const desc = describeActionError(err);
      if (desc.kind === "forbidden") {
        setLoopbackForbidden(true);
        if (targetsResult().kind !== "ok") {
          setTargetsOverride({ kind: "forbidden", message: desc.message });
        }
        return;
      }
      if (targetsResult().kind === "ok") {
        setTargetsRefreshFeedback({ kind: desc.kind, message: desc.message });
        return;
      }
      if (desc.kind === "unavailable") {
        setTargetsOverride({ kind: "unavailable", message: desc.message });
      } else {
        setTargetsOverride({ kind: "error", message: desc.message });
      }
    }
  }

  async function refreshProviders() {
    const seq = ++providersSeq;
    try {
      const data = await listProviders();
      if (disposed || seq !== providersSeq) {
        return;
      }
      setProvidersRefreshFeedback(null);
      setProvidersOverride({ kind: "ok", data });
    } catch (err) {
      if (disposed || seq !== providersSeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      const desc = describeActionError(err);
      if (providersResult().kind === "ok") {
        setProvidersRefreshFeedback({
          kind: desc.kind === "unavailable" ? "unavailable" : "error",
          message: desc.message,
        });
        return;
      }
      if (desc.kind === "forbidden") {
        setProvidersOverride({ kind: "forbidden", message: desc.message });
      } else if (desc.kind === "unavailable") {
        setProvidersOverride({ kind: "unavailable", message: desc.message });
      } else {
        setProvidersOverride({ kind: "error", message: desc.message });
      }
    }
  }

  async function refreshAuthStatus() {
    const seq = ++authStatusSeq;
    try {
      const data = await getAuthStatus();
      if (disposed || seq !== authStatusSeq) {
        return;
      }
      setAuthRefreshFeedback(null);
      setAuthShadowWarning((prev) => {
        if (!prev) {
          return null;
        }
        return (data.active_provider ?? "").toLowerCase() === prev.provider ? prev : null;
      });
      setLocalSelectionWarnings((prev) => {
        if (!prev) {
          return null;
        }
        const activeProvider = (data.effective_backend.provider ?? "").toLowerCase();
        if (activeProvider !== prev.effectiveProvider) {
          return null;
        }
        // Drop warnings already emitted by /api/auth/status so only genuinely transient warnings remain.
        const statusWarnings = new Set(data.effective_backend.warnings ?? []);
        const transientOnly = prev.warnings.filter((w) => !statusWarnings.has(w));
        if (transientOnly.length === 0) {
          return null;
        }
        return transientOnly.length === prev.warnings.length
          ? prev
          : { ...prev, warnings: transientOnly };
      });
      setAuthStatusOverride({ kind: "ok", data });
    } catch (err) {
      if (disposed || seq !== authStatusSeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      const desc = describeActionError(err);
      if (desc.kind === "forbidden") {
        setLoopbackForbidden(true);
        if (authStatusResult().kind !== "ok") {
          setAuthStatusOverride({ kind: "forbidden", message: desc.message });
        }
        return;
      }
      if (authStatusResult().kind === "ok") {
        setAuthRefreshFeedback({ kind: desc.kind, message: desc.message });
        return;
      }
      if (desc.kind === "unavailable") {
        setAuthStatusOverride({ kind: "unavailable", message: desc.message });
      } else {
        setAuthStatusOverride({ kind: "error", message: desc.message });
      }
    }
  }

  async function pollConnectOnce(
    target: string,
    flowId: string,
    seq: number,
    actionSeq?: number,
  ): Promise<void> {
    if (
      disposed ||
      seq !== connectPollSeq.get(target) ||
      (actionSeq !== undefined && actionSeq !== connectActionSeq.get(target))
    ) {
      return;
    }
    const controller = new AbortController();
    connectPollControllers.set(target, controller);
    try {
      const snap = await getConnectFlow(flowId, controller.signal);
      if (
        disposed ||
        seq !== connectPollSeq.get(target) ||
        (actionSeq !== undefined && actionSeq !== connectActionSeq.get(target))
      ) {
        return;
      }
      if (connectPollControllers.get(target) === controller) {
        connectPollControllers.delete(target);
      }
      setConnectPollStoppedFlag(target, false);
      setConnectFlows((prev) => ({ ...prev, [target]: snap }));
      if (isConnectTerminal(snap.state)) {
        if (snap.state === "completed") {
          void refreshTargets();
          void refreshProviders();
        }
        return;
      }
      scheduleConnectPoll(target, flowId, seq, actionSeq);
    } catch (err) {
      if (connectPollControllers.get(target) === controller) {
        connectPollControllers.delete(target);
      }
      if (
        isAbortError(err) ||
        disposed ||
        seq !== connectPollSeq.get(target) ||
        (actionSeq !== undefined && actionSeq !== connectActionSeq.get(target))
      ) {
        return;
      }
      if (isUnauthorizedError(err)) {
        stopConnectPoll(target);
        setAuthError(err);
        return;
      }
      stopConnectPoll(target);
      if (isNotFoundError(err)) {
        removeConnectFlow(target);
        setConnectTargetFeedback(target, {
          kind: "unavailable",
          message: "Connect flow is no longer active. Status refreshed.",
        });
        void refreshTargets();
        void refreshProviders();
        return;
      }
      const desc = describeActionError(err);
      if (desc.kind === "forbidden") {
        setConnectPollStoppedFlag(target, true);
        setLoopbackForbidden(true);
      } else {
        setConnectPollStoppedFlag(target, true);
        setConnectTargetFeedback(target, { kind: desc.kind, message: desc.message });
      }
    }
  }

  function scheduleConnectPoll(target: string, flowId: string, seq: number, actionSeq?: number) {
    if (
      disposed ||
      seq !== connectPollSeq.get(target) ||
      (actionSeq !== undefined && actionSeq !== connectActionSeq.get(target))
    ) {
      return;
    }
    const timer = setTimeout(() => {
      connectPollTimers.delete(target);
      void pollConnectOnce(target, flowId, seq, actionSeq);
    }, POLL_INTERVAL_MS);
    connectPollTimers.set(target, timer);
  }

  async function pollAuthOnce(
    provider: string,
    flowId: string,
    seq: number,
    actionSeq?: number,
  ): Promise<void> {
    if (
      disposed ||
      seq !== authPollSeq.get(provider) ||
      (actionSeq !== undefined && actionSeq !== authActionSeq.get(provider))
    ) {
      return;
    }
    const controller = new AbortController();
    authPollControllers.set(provider, controller);
    try {
      const snap = await getAuthFlow(flowId, controller.signal);
      if (
        disposed ||
        seq !== authPollSeq.get(provider) ||
        (actionSeq !== undefined && actionSeq !== authActionSeq.get(provider))
      ) {
        return;
      }
      if (authPollControllers.get(provider) === controller) {
        authPollControllers.delete(provider);
      }
      setAuthPollStoppedFlag(provider, false);
      setAuthFlows((prev) => ({ ...prev, [provider]: snap }));
      if (isAuthTerminal(snap.status)) {
        if (snap.status === "completed") {
          setLocalSelectionWarnings(null);
          void refreshAuthStatus();
        }
        return;
      }
      scheduleAuthPoll(provider, flowId, seq, actionSeq);
    } catch (err) {
      if (authPollControllers.get(provider) === controller) {
        authPollControllers.delete(provider);
      }
      if (
        isAbortError(err) ||
        disposed ||
        seq !== authPollSeq.get(provider) ||
        (actionSeq !== undefined && actionSeq !== authActionSeq.get(provider))
      ) {
        return;
      }
      if (isUnauthorizedError(err)) {
        stopAuthPoll(provider);
        setAuthError(err);
        return;
      }
      stopAuthPoll(provider);
      if (isNotFoundError(err)) {
        removeAuthFlow(provider);
        setAuthProviderFeedback(provider, {
          kind: "unavailable",
          message: "Auth flow is no longer active. Status refreshed.",
        });
        void refreshAuthStatus();
        return;
      }
      const desc = describeActionError(err);
      if (desc.kind === "forbidden") {
        setAuthPollStoppedFlag(provider, true);
        setLoopbackForbidden(true);
      } else {
        setAuthPollStoppedFlag(provider, true);
        setAuthProviderFeedback(provider, { kind: desc.kind, message: desc.message });
      }
    }
  }

  function scheduleAuthPoll(provider: string, flowId: string, seq: number, actionSeq?: number) {
    if (
      disposed ||
      seq !== authPollSeq.get(provider) ||
      (actionSeq !== undefined && actionSeq !== authActionSeq.get(provider))
    ) {
      return;
    }
    const timer = setTimeout(() => {
      authPollTimers.delete(provider);
      void pollAuthOnce(provider, flowId, seq, actionSeq);
    }, POLL_INTERVAL_MS);
    authPollTimers.set(provider, timer);
  }

  function handleRetryConnectPoll(targetName: string, flowId: string) {
    stopConnectPoll(targetName);
    setConnectPollStoppedFlag(targetName, false);
    setConnectTargetFeedback(targetName, undefined);
    const seq = (connectPollSeq.get(targetName) ?? 0) + 1;
    connectPollSeq.set(targetName, seq);
    void pollConnectOnce(targetName, flowId, seq, connectActionSeq.get(targetName));
  }

  function handleDismissConnectFlow(targetName: string) {
    nextConnectActionSeq(targetName);
    stopConnectPoll(targetName);
    removeConnectFlow(targetName);
    setConnectTargetFeedback(targetName, undefined);
  }

  function handleRetryAuthPoll(provider: string, flowId: string) {
    stopAuthPoll(provider);
    setAuthPollStoppedFlag(provider, false);
    setAuthProviderFeedback(provider, undefined);
    const seq = (authPollSeq.get(provider) ?? 0) + 1;
    authPollSeq.set(provider, seq);
    void pollAuthOnce(provider, flowId, seq, authActionSeq.get(provider));
  }

  function handleDismissAuthFlow(provider: string) {
    nextAuthActionSeq(provider);
    stopAuthPoll(provider);
    removeAuthFlow(provider);
    setAuthProviderFeedback(provider, undefined);
  }

  async function handleStartConnect(target: ConnectTargetResponse, mode: "browser" | "paste") {
    if (connectBusy()[target.name] || disconnectBusy()[`target:${target.name}`]) {
      return;
    }
    const acctCheck = validateSelectedAccount(target);
    if (!acctCheck.ok) {
      setConnectTargetFeedback(target.name, { kind: "error", message: acctCheck.message });
      return;
    }
    const account = acctCheck.account;
    let paste: string | undefined;
    if (mode === "paste") {
      const raw = (pasteDrafts()[target.name] ?? "").trim();
      if (!raw) {
        setConnectTargetFeedback(target.name, {
          kind: "error",
          message: "Paste credentials before submitting.",
        });
        return;
      }
      paste = raw;
      clearPasteDraft(target.name);
    }

    const actionSeq = nextConnectActionSeq(target.name);
    stopConnectPoll(target.name);
    setConfirmDisconnectKey((cur) => (cur === `target:${target.name}` ? null : cur));
    setConnectTargetFeedback(target.name, undefined);
    setConnectBusyFlag(target.name, true);

    const payload: { account?: string; paste?: string } = {};
    if (account) {
      payload.account = account;
    }
    if (paste !== undefined) {
      payload.paste = paste;
    }

    try {
      const snap = await startConnect(target.name, payload);
      if (disposed || actionSeq !== connectActionSeq.get(target.name)) {
        return;
      }
      setConnectPollStoppedFlag(target.name, false);
      setConnectFlows((prev) => ({ ...prev, [target.name]: snap }));
      if (isConnectTerminal(snap.state)) {
        if (snap.state === "completed") {
          void refreshTargets();
          void refreshProviders();
        }
        return;
      }
      const seq = (connectPollSeq.get(target.name) ?? 0) + 1;
      connectPollSeq.set(target.name, seq);
      scheduleConnectPoll(target.name, snap.flow_id, seq, actionSeq);
    } catch (err) {
      if (disposed || actionSeq !== connectActionSeq.get(target.name)) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      const desc = describeActionError(err);
      if (desc.kind === "forbidden") {
        setLoopbackForbidden(true);
      } else {
        setConnectTargetFeedback(target.name, { kind: desc.kind, message: desc.message });
      }
    } finally {
      if (!disposed && actionSeq === connectActionSeq.get(target.name)) {
        setConnectBusyFlag(target.name, false);
      }
    }
  }

  async function handleCancelConnect(targetName: string, flowId: string) {
    if (connectBusy()[targetName] || disconnectBusy()[`target:${targetName}`]) {
      return;
    }
    const actionSeq = nextConnectActionSeq(targetName);
    clearPasteDraft(targetName);
    setConnectTargetFeedback(targetName, undefined);
    setConnectBusyFlag(targetName, true);
    try {
      const res = await cancelConnectFlow(flowId);
      if (disposed || actionSeq !== connectActionSeq.get(targetName)) {
        return;
      }
      stopConnectPoll(targetName);
      setConnectPollStoppedFlag(targetName, false);
      setConnectFlows((prev) => {
        const current = prev[targetName];
        return {
          ...prev,
          [targetName]: {
            flow_id: res.flow_id,
            target: current?.target ?? targetName,
            account: current?.account,
            state: res.state,
            message: res.message,
          },
        };
      });
    } catch (err) {
      if (disposed || actionSeq !== connectActionSeq.get(targetName)) {
        return;
      }
      if (isUnauthorizedError(err)) {
        stopConnectPoll(targetName);
        setAuthError(err);
        return;
      }
      if (isNotFoundError(err)) {
        stopConnectPoll(targetName);
        removeConnectFlow(targetName);
        setConnectTargetFeedback(targetName, {
          kind: "unavailable",
          message: "Connect flow is no longer active. Status refreshed.",
        });
        void refreshTargets();
        void refreshProviders();
        return;
      }
      const desc = describeActionError(err);
      if (desc.kind === "forbidden") {
        stopConnectPoll(targetName);
        setConnectPollStoppedFlag(targetName, true);
        setLoopbackForbidden(true);
        return;
      }
      setConnectTargetFeedback(targetName, { kind: desc.kind, message: desc.message });
      if (isConflictError(err)) {
        stopConnectPoll(targetName);
        const seq = (connectPollSeq.get(targetName) ?? 0) + 1;
        connectPollSeq.set(targetName, seq);
        await pollConnectOnce(targetName, flowId, seq, actionSeq);
        return;
      }
      const current = connectFlows()[targetName];
      if (current && !isConnectTerminal(current.state)) {
        stopConnectPoll(targetName);
        setConnectPollStoppedFlag(targetName, true);
      }
    } finally {
      if (!disposed && actionSeq === connectActionSeq.get(targetName)) {
        setConnectBusyFlag(targetName, false);
      }
    }
  }

  async function handleDisconnectTarget(target: ConnectTargetResponse) {
    const key = `target:${target.name}`;
    if (disconnectBusy()[key] || connectBusy()[target.name]) {
      return;
    }
    const acctCheck = validateSelectedAccount(target);
    if (!acctCheck.ok) {
      setConfirmDisconnectKey((cur) => (cur === key ? null : cur));
      setConnectTargetFeedback(target.name, { kind: "error", message: acctCheck.message });
      return;
    }
    const account = acctCheck.account;
    const activeFlow = connectFlows()[target.name];
    const hasLiveFlow =
      activeFlow !== undefined &&
      !isConnectTerminal(activeFlow.state) &&
      !connectPollStopped()[target.name];
    if (hasLiveFlow && account !== (activeFlow.account ?? "")) {
      setConnectTargetFeedback(target.name, {
        kind: "error",
        message: "Finish or cancel the active flow before disconnecting a different account.",
      });
      return;
    }

    const actionSeq = nextConnectActionSeq(target.name);
    setConnectTargetFeedback(target.name, undefined);
    setDisconnectBusyFlag(key, true);
    try {
      await disconnectTarget(target.name, account || undefined);
      if (disposed || actionSeq !== connectActionSeq.get(target.name)) {
        return;
      }
      setConfirmDisconnectKey((cur) => (cur === key ? null : cur));
      setAccountChoices((prev) => {
        if (!(target.name in prev) || prev[target.name] === "") {
          return prev;
        }
        return { ...prev, [target.name]: "" };
      });
      if (!activeFlow || account === (activeFlow.account ?? "")) {
        stopConnectPoll(target.name);
        removeConnectFlow(target.name);
      }
      await Promise.all([refreshTargets(), refreshProviders()]);
    } catch (err) {
      if (disposed || actionSeq !== connectActionSeq.get(target.name)) {
        return;
      }
      if (isUnauthorizedError(err)) {
        stopConnectPoll(target.name);
        setAuthError(err);
        return;
      }
      const desc = describeActionError(err);
      const latestFlow = connectFlows()[target.name];
      const stillLive =
        hasLiveFlow && latestFlow !== undefined && !isConnectTerminal(latestFlow.state);
      if (isConflictError(err) && stillLive && latestFlow) {
        setConnectTargetFeedback(target.name, { kind: "error", message: desc.message });
        stopConnectPoll(target.name);
        const seq = (connectPollSeq.get(target.name) ?? 0) + 1;
        connectPollSeq.set(target.name, seq);
        void pollConnectOnce(target.name, latestFlow.flow_id, seq, actionSeq);
        return;
      }
      if (stillLive) {
        stopConnectPoll(target.name);
        setConnectPollStoppedFlag(target.name, true);
      }
      if (desc.kind === "forbidden") {
        setLoopbackForbidden(true);
      } else {
        setConnectTargetFeedback(target.name, { kind: desc.kind, message: desc.message });
      }
    } finally {
      if (!disposed) {
        setDisconnectBusyFlag(key, false);
      }
    }
  }

  async function handleStartAuth(provider: string) {
    if (authBusy()[provider] || disconnectBusy()[`cred:${provider}`]) {
      return;
    }
    const actionSeq = nextAuthActionSeq(provider);
    stopAuthPoll(provider);
    setAuthProviderFeedback(provider, undefined);
    setCredFeedback(null);
    setConfirmDisconnectKey((cur) => (cur === `cred:${provider}` ? null : cur));
    setAuthBusyFlag(provider, true);
    try {
      const res = await startAuth(provider, { open_browser: false });
      if (disposed || actionSeq !== authActionSeq.get(provider)) {
        return;
      }
      setAuthPollStoppedFlag(provider, false);
      setAuthFlows((prev) => ({
        ...prev,
        [provider]: {
          flow_id: res.flow_id,
          provider: res.provider,
          status: res.status,
          auth_url: res.auth_url,
          redirect_uri: res.redirect_uri,
          expires_at: res.expires_at,
          browser_opened: res.browser_opened,
        },
      }));
      if (isAuthTerminal(res.status)) {
        if (res.status === "completed") {
          setLocalSelectionWarnings(null);
          void refreshAuthStatus();
        }
        return;
      }
      const seq = (authPollSeq.get(provider) ?? 0) + 1;
      authPollSeq.set(provider, seq);
      scheduleAuthPoll(provider, res.flow_id, seq, actionSeq);
    } catch (err) {
      if (disposed || actionSeq !== authActionSeq.get(provider)) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      const desc = describeActionError(err);
      if (desc.kind === "forbidden") {
        setLoopbackForbidden(true);
      } else {
        setAuthProviderFeedback(provider, { kind: desc.kind, message: desc.message });
      }
    } finally {
      if (!disposed && actionSeq === authActionSeq.get(provider)) {
        setAuthBusyFlag(provider, false);
      }
    }
  }

  async function handleCancelAuth(provider: string, flowId: string) {
    if (authBusy()[provider] || disconnectBusy()[`cred:${provider}`]) {
      return;
    }
    const actionSeq = nextAuthActionSeq(provider);
    setAuthProviderFeedback(provider, undefined);
    setAuthBusyFlag(provider, true);
    try {
      const res = await cancelAuthFlow(flowId);
      if (disposed || actionSeq !== authActionSeq.get(provider)) {
        return;
      }
      stopAuthPoll(provider);
      setAuthPollStoppedFlag(provider, false);
      setAuthFlows((prev) => ({
        ...prev,
        [provider]: {
          flow_id: res.flow_id,
          provider,
          status: res.status,
        },
      }));
    } catch (err) {
      if (disposed || actionSeq !== authActionSeq.get(provider)) {
        return;
      }
      if (isUnauthorizedError(err)) {
        stopAuthPoll(provider);
        setAuthError(err);
        return;
      }
      if (isNotFoundError(err)) {
        stopAuthPoll(provider);
        removeAuthFlow(provider);
        setAuthProviderFeedback(provider, {
          kind: "unavailable",
          message: "Auth flow is no longer active. Status refreshed.",
        });
        void refreshAuthStatus();
        return;
      }
      const desc = describeActionError(err);
      if (desc.kind === "forbidden") {
        stopAuthPoll(provider);
        setAuthPollStoppedFlag(provider, true);
        setLoopbackForbidden(true);
        return;
      }
      setAuthProviderFeedback(provider, { kind: desc.kind, message: desc.message });
      if (isConflictError(err)) {
        stopAuthPoll(provider);
        const seq = (authPollSeq.get(provider) ?? 0) + 1;
        authPollSeq.set(provider, seq);
        await pollAuthOnce(provider, flowId, seq, actionSeq);
        return;
      }
      const current = authFlows()[provider];
      if (current && !isAuthTerminal(current.status)) {
        stopAuthPoll(provider);
        setAuthPollStoppedFlag(provider, true);
      }
    } finally {
      if (!disposed && actionSeq === authActionSeq.get(provider)) {
        setAuthBusyFlag(provider, false);
      }
    }
  }

  async function handleDisconnectAuth(provider: string) {
    const key = `cred:${provider}`;
    if (
      disconnectBusy()[key] ||
      authBusy()[provider] ||
      savingApiKey() ||
      switchingProvider() !== null
    ) {
      return;
    }
    const activeFlow = authFlows()[provider];
    const hasLiveFlow =
      activeFlow !== undefined &&
      !isAuthTerminal(activeFlow.status) &&
      !authPollStopped()[provider];
    const actionSeq = nextAuthActionSeq(provider);
    setCredFeedback(null);
    setAuthProviderFeedback(provider, undefined);
    setDisconnectBusyFlag(key, true);
    try {
      await disconnectAuth(provider);
      if (disposed || actionSeq !== authActionSeq.get(provider)) {
        return;
      }
      stopAuthPoll(provider);
      setConfirmDisconnectKey((cur) => (cur === key ? null : cur));
      removeAuthFlow(provider);
      const lower = provider.toLowerCase();
      setLocalSelectionWarnings((prev) =>
        prev && (prev.provider === lower || prev.effectiveProvider === lower) ? null : prev,
      );
      setAuthShadowWarning((prev) => (prev && prev.provider === lower ? null : prev));
      setEditingModelProvider((cur) => (cur?.toLowerCase() === lower ? null : cur));
      await refreshAuthStatus();
    } catch (err) {
      if (disposed || actionSeq !== authActionSeq.get(provider)) {
        return;
      }
      if (isUnauthorizedError(err)) {
        stopAuthPoll(provider);
        setAuthError(err);
        return;
      }
      const desc = describeActionError(err);
      const latestFlow = authFlows()[provider];
      const stillLive =
        hasLiveFlow && latestFlow !== undefined && !isAuthTerminal(latestFlow.status);
      if (isConflictError(err) && stillLive && latestFlow) {
        setCredFeedback({ kind: "error", message: desc.message });
        stopAuthPoll(provider);
        const seq = (authPollSeq.get(provider) ?? 0) + 1;
        authPollSeq.set(provider, seq);
        void pollAuthOnce(provider, latestFlow.flow_id, seq, actionSeq);
        return;
      }
      if (stillLive) {
        stopAuthPoll(provider);
        setAuthPollStoppedFlag(provider, true);
      }
      if (desc.kind === "forbidden") {
        setLoopbackForbidden(true);
      } else {
        setCredFeedback({ kind: desc.kind, message: desc.message });
      }
    } finally {
      if (!disposed) {
        setDisconnectBusyFlag(key, false);
      }
    }
  }

  async function handleDiscoverLocal() {
    if (discovering()) {
      return;
    }
    const seq = ++discoverSeq;
    setDiscovering(true);
    setLocalFeedback(null);
    try {
      const res = await discoverLocalLLMs();
      if (disposed || seq !== discoverSeq) {
        return;
      }
      setLocalServers(res.servers);
      setSelectedLocalModels((prev) => {
        const next: Record<string, string> = {};
        for (const srv of res.servers) {
          const key = `${srv.kind}:${srv.base_url}`;
          const existing = prev[key];
          if (existing && srv.models.includes(existing)) {
            next[key] = existing;
          } else {
            const model = defaultModelForServer(srv);
            if (model) {
              next[key] = model;
            }
          }
        }
        return next;
      });
    } catch (err) {
      if (disposed || seq !== discoverSeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      const desc = describeActionError(err);
      if (desc.kind === "forbidden") {
        setLoopbackForbidden(true);
      } else {
        setLocalFeedback({ kind: desc.kind, message: desc.message });
      }
    } finally {
      if (!disposed && seq === discoverSeq) {
        setDiscovering(false);
      }
    }
  }

  async function handleSelectLocal(server: LocalServerResponse) {
    const key = `${server.kind}:${server.base_url}`;
    if (selectingLocal()[key]) {
      return;
    }
    const model = (selectedLocalModels()[key] ?? defaultModelForServer(server)).trim();
    if (!model) {
      setLocalFeedback({ kind: "error", message: "Select a model before saving." });
      return;
    }
    const seq = ++selectLocalSeq;
    const mutationSeq = ++authMutationSeq;
    setLocalFeedback(null);
    setSelectingLocalFlag(key, true);
    try {
      const res = await selectLocalLLM({
        provider: server.kind,
        base_url: server.base_url,
        model,
      });
      if (disposed) {
        return;
      }
      applyAuthMutationResult(mutationSeq, res.credential, res.effective_backend);
    } catch (err) {
      if (disposed || seq !== selectLocalSeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      const desc = describeActionError(err);
      if (desc.kind === "forbidden") {
        setLoopbackForbidden(true);
      } else {
        setLocalFeedback({ kind: desc.kind, message: desc.message });
      }
    } finally {
      if (!disposed) {
        setSelectingLocalFlag(key, false);
      }
    }
  }

  function applyAuthMutationResult(
    mutationSeq: number,
    cred: RedactedStatus,
    effectiveBackend: EffectiveBackendResponse,
    shadowWarning?: string,
  ): boolean {
    if (mutationSeq < lastAppliedAuthMutationSeq) {
      // Request order does not establish server commit order; skip the stale
      // optimistic patch but refresh status so the UI converges on stored state.
      if (!disposed) {
        void refreshAuthStatus();
      }
      return false;
    }
    lastAppliedAuthMutationSeq = mutationSeq;
    // Preserve transient warnings (such as fallback-file cleanup errors) across the follow-up status refresh.
    const warnings = effectiveBackend.warnings ?? [];
    setLocalSelectionWarnings(
      warnings.length > 0
        ? {
            provider: cred.provider.toLowerCase(),
            effectiveProvider: (effectiveBackend.provider ?? "").toLowerCase(),
            warnings,
          }
        : null,
    );
    const trimmedShadow = shadowWarning?.trim() ?? "";
    setAuthShadowWarning(
      trimmedShadow.length > 0
        ? { provider: cred.provider.toLowerCase(), message: trimmedShadow }
        : null,
    );
    setAuthStatusOverride((prev) => {
      const base = prev ?? initialAuthStatus();
      if (base.kind !== "ok") {
        return prev;
      }
      const remaining = base.data.credentials.filter(
        (c) => c.provider.toLowerCase() !== cred.provider.toLowerCase(),
      );
      const nextCreds = [...remaining, cred].sort((a, b) => a.provider.localeCompare(b.provider));
      return {
        kind: "ok",
        data: {
          ...base.data,
          active_provider: cred.provider,
          credentials: nextCreds,
          effective_backend: effectiveBackend,
        },
      };
    });
    void refreshAuthStatus();
    return true;
  }

  async function handleSaveAPIKey(e: SubmitEvent) {
    e.preventDefault();
    const provider = apiKeyProvider();
    if (
      savingApiKey() ||
      switchingProvider() !== null ||
      authBusy()[provider] ||
      disconnectBusy()[`cred:${provider}`]
    ) {
      return;
    }
    const trimmedKey = apiKeyInput().trim();
    if (!trimmedKey) {
      setApiKeyFeedback({ kind: "error", message: "Enter an API key before saving." });
      return;
    }
    const trimmedModel = apiKeyModel().trim();
    const seq = ++saveApiKeySeq;
    const mutationSeq = ++authMutationSeq;
    const startActionSeq = authActionSeq.get(provider);
    setApiKeyFeedback(null);
    setApiKeyNotice(null);
    setCredFeedback(null);
    setSavingApiKey(true);
    try {
      const res = await saveAPIKey({
        provider,
        api_key: trimmedKey,
        ...(trimmedModel ? { model: trimmedModel } : {}),
      });
      if (disposed || seq !== saveApiKeySeq) {
        return;
      }
      // Clear secret input immediately once saved.
      setApiKeyInput("");
      setApiKeyModel("");
      // Only invalidate pending OAuth polling once the server confirms the save
      // succeeded (and only if no newer OAuth action took ownership in between).
      if (authActionSeq.get(provider) === startActionSeq && !authBusy()[provider]) {
        nextAuthActionSeq(provider);
        stopAuthPoll(provider);
        removeAuthFlow(provider);
      }
      setConfirmDisconnectKey((cur) => (cur === `cred:${provider}` ? null : cur));
      setEditingModelProvider((cur) => (cur?.toLowerCase() === provider ? null : cur));
      if (
        applyAuthMutationResult(
          mutationSeq,
          res.credential,
          res.effective_backend,
          res.shadow_warning,
        )
      ) {
        setApiKeyNotice(`Saved and activated ${providerLabel(res.credential.provider)}.`);
      }
    } catch (err) {
      if (disposed || seq !== saveApiKeySeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      const desc = describeActionError(err);
      if (desc.kind === "forbidden") {
        setLoopbackForbidden(true);
      } else {
        setApiKeyFeedback({ kind: desc.kind, message: desc.message });
      }
    } finally {
      if (!disposed && seq === saveApiKeySeq) {
        setSavingApiKey(false);
      }
    }
  }

  async function handleSwitchActive(provider: string, model?: string) {
    if (
      savingApiKey() ||
      switchingProvider() !== null ||
      authBusy()[provider] ||
      disconnectBusy()[`cred:${provider}`]
    ) {
      return;
    }
    const seq = ++switchActiveSeq;
    const mutationSeq = ++authMutationSeq;
    setCredFeedback(null);
    setApiKeyNotice(null);
    setConfirmDisconnectKey((cur) => (cur === `cred:${provider}` ? null : cur));
    setSwitchingProvider(provider);
    try {
      const res = await setActiveAuth(model === undefined ? { provider } : { provider, model });
      if (disposed || seq !== switchActiveSeq) {
        return;
      }
      if (editingModelProvider()?.toLowerCase() === provider.toLowerCase()) {
        setEditingModelProvider(null);
        setModelDraft("");
      }
      applyAuthMutationResult(
        mutationSeq,
        res.credential,
        res.effective_backend,
        res.shadow_warning,
      );
    } catch (err) {
      if (disposed || seq !== switchActiveSeq) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      const desc = describeActionError(err);
      if (desc.kind === "forbidden") {
        setLoopbackForbidden(true);
      } else {
        setCredFeedback({ kind: desc.kind, message: desc.message });
      }
    } finally {
      if (!disposed && seq === switchActiveSeq) {
        setSwitchingProvider(null);
      }
    }
  }

  function openModelEditor(cred: RedactedStatus) {
    setCredFeedback(null);
    setConfirmDisconnectKey(null);
    setEditingModelProvider(cred.provider);
    setModelDraft(cred.model ?? "");
  }

  function closeModelEditor() {
    setEditingModelProvider(null);
    setModelDraft("");
  }

  function handleSaveModelEdit(e: SubmitEvent, cred: RedactedStatus) {
    e.preventDefault();
    const trimmed = modelDraft().trim();
    if (isLocalProvider(cred) && trimmed.length === 0) {
      setCredFeedback({
        kind: "error",
        message: `Enter a non-empty model name for ${providerLabel(cred.provider)}.`,
      });
      return;
    }
    void handleSwitchActive(cred.provider, trimmed);
  }

  const showCliOnlySection = createMemo(
    () =>
      targetsResult().kind !== "ok" ||
      providersResult().kind !== "ok" ||
      cliOnlyProviders().length > 0 ||
      Boolean(providersRefreshFeedback()),
  );

  return (
    <div class="connect-stack">
      {authGuard()}

      <header class="page-masthead">
        <div class="page-masthead-copy">
          <p class="page-kicker">Setup</p>
          <h2>Connect &amp; Credentials</h2>
          <p class="page-subtitle">
            Manage Monarch and retailer sessions, AI provider sign-in, and local LLM endpoints.
          </p>
        </div>
      </header>

      <Show when={showLoopbackBanner()}>
        <div role="alert" class="error-banner connect-loopback-banner">
          <strong>Local loopback access required for credential setup</strong>
          <span>
            Open itemize from the local loopback address (for example{" "}
            <code class="connect-code">127.0.0.1</code>) to connect retailers or configure AI
            credentials. Your API token was not cleared.
          </span>
        </div>
      </Show>

      <section class="connect-section" aria-labelledby="connect-retailers-heading">
        <div class="section-head">
          <h3 id="connect-retailers-heading">Monarch &amp; Retailers</h3>
        </div>

        <Show when={unavailableMessage(targetsResult())}>
          {(msg) => (
            <p role="status" class="notice-banner">
              Guided connections unavailable: {msg()}
            </p>
          )}
        </Show>

        <Show when={errorMessage(targetsResult())}>
          {(msg) => (
            <p role="alert" class="error-banner">
              Could not load connect targets: {msg()}
            </p>
          )}
        </Show>

        <Show when={targetsRefreshFeedback()}>
          {(fb) => (
            <p
              role={fb().kind === "unavailable" ? "status" : "alert"}
              class={fb().kind === "unavailable" ? "notice-banner" : "error-banner"}
            >
              Could not refresh connect targets: {fb().message}
            </p>
          )}
        </Show>

        <Show
          when={targetsResult().kind !== "ok" || guidedTargets().length > 0}
          fallback={<p class="empty-state">No guided connect targets registered.</p>}
        >
          <div class="connect-grid">
            <For each={guidedTargets()}>
              {(target) => {
                const knownAccounts = () => collectKnownAccounts(target, providerList());
                const flow = () => connectFlows()[target.name];
                const pollStopped = () => Boolean(connectPollStopped()[target.name]);
                const flowActive = () => {
                  const f = flow();
                  return f !== undefined && !isConnectTerminal(f.state) && !pollStopped();
                };
                const busy = () => Boolean(connectBusy()[target.name]);
                const feedback = () => connectFeedback()[target.name];
                const confirmKey = () => `target:${target.name}`;
                const disconnecting = () => Boolean(disconnectBusy()[confirmKey()]);
                const selectedAcct = () => resolveSelectedAccount(target);
                const pasteValue = () => pasteDrafts()[target.name] ?? "";
                const accountChoice = () => resolveAccountChoice(target);
                const crossAccountLocked = () =>
                  flowActive() && selectedAcct() !== (flow()?.account ?? "");

                const isConnected = () => Boolean(target.status?.connected);

                return (
                  <article class="card connect-card" aria-labelledby={`connect-${target.name}`}>
                    <div class="connect-card-body">
                      <div class="connect-card-head">
                        <div class="connect-card-title-row">
                          <ProviderMark provider={target.name} size="lg" />
                          <h4 id={`connect-${target.name}`} class="connect-card-title">
                            {target.display_name}
                          </h4>
                        </div>
                        <StatusBadge
                          tone={isConnected() ? "ok" : "muted"}
                          variant={isConnected() ? "inline" : "pill"}
                        >
                          {isConnected() ? "Connected" : "Not connected"}
                        </StatusBadge>
                      </div>

                      <Show when={isConnected()}>
                        <div class="connect-meta">
                          <Show when={target.status?.source}>
                            {(source) => (
                              <span class="connect-meta-row">
                                <span class="connect-meta-key">Source:</span> {source()}
                              </span>
                            )}
                          </Show>
                          <Show when={target.status?.expires_at}>
                            {(expiresAt) => (
                              <span class="connect-meta-row">
                                <span class="connect-meta-key">Expires:</span>{" "}
                                <time datetime={expiresAt()}>{formatTimestamp(expiresAt())}</time>
                              </span>
                            )}
                          </Show>
                          <Show when={target.status?.accounts && target.status.accounts.length > 0}>
                            <span class="connect-meta-row">
                              <span class="connect-meta-key">Accounts:</span>{" "}
                              {target.status?.accounts?.join(", ")}
                            </span>
                          </Show>
                        </div>
                      </Show>

                      <Show when={target.supports_accounts}>
                        <div class="field">
                          <label for={`connect-account-${target.name}`}>Account</label>
                          <select
                            id={`connect-account-${target.name}`}
                            class="select"
                            disabled={busy() || disconnecting() || flowActive()}
                            value={accountChoice()}
                            onChange={(e) => {
                              const val = e.currentTarget.value;
                              setConfirmDisconnectKey((cur) => (cur === confirmKey() ? null : cur));
                              setAccountChoices((prev) => ({ ...prev, [target.name]: val }));
                            }}
                          >
                            <option value="">Default account</option>
                            <For each={knownAccounts()}>
                              {(acct) => <option value={acct}>{acct}</option>}
                            </For>
                            <option value={CUSTOM_ACCOUNT_OPTION}>Other account…</option>
                          </select>
                          <Show when={accountChoice() === CUSTOM_ACCOUNT_OPTION}>
                            <input
                              type="text"
                              class="input"
                              aria-label={`${target.display_name} custom account`}
                              placeholder="e.g. partner"
                              autocomplete="off"
                              disabled={busy() || disconnecting() || flowActive()}
                              value={customAccounts()[target.name] ?? ""}
                              onInput={(e) => {
                                const val = e.currentTarget.value;
                                setCustomAccounts((prev) => ({ ...prev, [target.name]: val }));
                              }}
                            />
                          </Show>
                        </div>
                      </Show>
                    </div>

                    <div class="connect-card-footer">
                      <div class="connect-actions">
                        <button
                          type="button"
                          class={isConnected() ? "btn-secondary" : "btn-primary"}
                          disabled={busy() || disconnecting() || flowActive()}
                          onClick={() => void handleStartConnect(target, "browser")}
                        >
                          {isConnected() ? "Reconnect" : "Connect"}
                        </button>
                        <Show when={isConnected() && confirmDisconnectKey() !== confirmKey()}>
                          <button
                            type="button"
                            class="btn-ghost-danger"
                            disabled={busy() || disconnecting() || crossAccountLocked()}
                            onClick={() => {
                              const acctCheck = validateSelectedAccount(target);
                              if (!acctCheck.ok) {
                                setConnectTargetFeedback(target.name, {
                                  kind: "error",
                                  message: acctCheck.message,
                                });
                                return;
                              }
                              setConnectTargetFeedback(target.name, undefined);
                              setConfirmDisconnectKey(confirmKey());
                            }}
                          >
                            Disconnect
                          </button>
                        </Show>
                      </div>

                      <Show when={confirmDisconnectKey() === confirmKey()}>
                        <section class="inline-confirm" aria-label="Confirm disconnect">
                          <span>
                            Disconnect {target.display_name}
                            {selectedAcct() ? ` (${selectedAcct()})` : ""}?
                          </span>
                          <div class="connect-actions">
                            <button
                              type="button"
                              class="btn-danger"
                              disabled={busy() || disconnecting() || crossAccountLocked()}
                              onClick={() => void handleDisconnectTarget(target)}
                            >
                              Confirm disconnect
                            </button>
                            <button
                              type="button"
                              class="btn-secondary"
                              disabled={disconnecting()}
                              onClick={() => setConfirmDisconnectKey(null)}
                            >
                              Keep connected
                            </button>
                          </div>
                        </section>
                      </Show>

                      <Show when={target.supports_paste}>
                        <details class="connect-paste-disclosure">
                          <summary class="connect-paste-summary">
                            <ChevronRightIcon class="connect-paste-chevron" />
                            <span>Paste session token / cookies</span>
                          </summary>
                          <div class="connect-paste">
                            <div class="field">
                              <label for={`connect-paste-${target.name}`}>Paste credentials</label>
                              <textarea
                                id={`connect-paste-${target.name}`}
                                class="textarea"
                                autocomplete="off"
                                spellcheck={false}
                                placeholder="Paste session data or cookie payload"
                                value={pasteValue()}
                                onInput={(e) => {
                                  const val = e.currentTarget.value;
                                  setPasteDrafts((prev) => ({ ...prev, [target.name]: val }));
                                }}
                              />
                            </div>
                            <div class="connect-actions">
                              <button
                                type="button"
                                class="btn-secondary"
                                disabled={busy() || disconnecting() || flowActive()}
                                onClick={() => void handleStartConnect(target, "paste")}
                              >
                                Submit paste
                              </button>
                              <Show when={pasteValue().length > 0}>
                                <button
                                  type="button"
                                  class="btn-secondary"
                                  onClick={() => clearPasteDraft(target.name)}
                                >
                                  Clear paste
                                </button>
                              </Show>
                            </div>
                          </div>
                        </details>
                      </Show>

                      <Show when={flow()}>
                        {(f) => (
                          <div class="connect-flow-box" role="status">
                            <div class="connect-flow-head">
                              <StatusBadge tone={badgeClassToTone(flowBadgeClass(f().state))}>
                                {flowStateLabel(f().state)}
                              </StatusBadge>
                              <div class="connect-actions">
                                <Show when={!isConnectTerminal(f().state) && pollStopped()}>
                                  <button
                                    type="button"
                                    class="btn-secondary"
                                    disabled={busy() || disconnecting()}
                                    onClick={() => handleRetryConnectPoll(target.name, f().flow_id)}
                                  >
                                    Retry status
                                  </button>
                                  <button
                                    type="button"
                                    class="btn-secondary"
                                    disabled={busy() || disconnecting()}
                                    onClick={() => handleDismissConnectFlow(target.name)}
                                  >
                                    Dismiss
                                  </button>
                                </Show>
                                <Show when={!isConnectTerminal(f().state)}>
                                  <button
                                    type="button"
                                    class="btn-secondary"
                                    disabled={
                                      busy() || disconnecting() || f().state === "committing"
                                    }
                                    onClick={() =>
                                      void handleCancelConnect(target.name, f().flow_id)
                                    }
                                  >
                                    Cancel
                                  </button>
                                </Show>
                              </div>
                            </div>
                            <Show when={target.supports_accounts}>
                              <p class="meta-label">Account: {f().account || "Default account"}</p>
                            </Show>
                            <Show when={f().message}>
                              {(msg) => <p class="connect-flow-message">{msg()}</p>}
                            </Show>
                            <Show when={f().connection?.storage_backend}>
                              {(backend) => <p class="meta-label">Stored in {backend()}</p>}
                            </Show>
                            <Show when={f().connection?.shadow_warning}>
                              {(warn) => <p class="connect-flow-warning">{warn()}</p>}
                            </Show>
                            <Show when={f().error}>
                              {(errMsg) => <p class="connect-flow-error">{errMsg()}</p>}
                            </Show>
                          </div>
                        )}
                      </Show>

                      <Show when={feedback()}>
                        {(fb) => (
                          <p
                            role={fb().kind === "unavailable" ? "status" : "alert"}
                            class={fb().kind === "unavailable" ? "notice-banner" : "error-banner"}
                          >
                            {fb().message}
                          </p>
                        )}
                      </Show>
                    </div>
                  </article>
                );
              }}
            </For>
          </div>
        </Show>

        <Show when={showCliOnlySection()}>
          <div class="connect-subsection">
            <h4>
              {targetsResult().kind === "ok" ? "CLI-only providers" : "Provider status (CLI hints)"}
            </h4>
            <Show when={unavailableMessage(providersResult())}>
              {(msg) => (
                <p role="status" class="notice-banner">
                  Provider list unavailable: {msg()}
                </p>
              )}
            </Show>
            <Show when={errorMessage(providersResult())}>
              {(msg) => (
                <p role="alert" class="error-banner">
                  Could not load providers: {msg()}
                </p>
              )}
            </Show>
            <Show when={providersRefreshFeedback()}>
              {(fb) => (
                <p
                  role={fb().kind === "unavailable" ? "status" : "alert"}
                  class={fb().kind === "unavailable" ? "notice-banner" : "error-banner"}
                >
                  Could not refresh providers: {fb().message}
                </p>
              )}
            </Show>
            <Show when={cliOnlyProviders().length > 0}>
              <div class="connect-grid">
                <For each={cliOnlyProviders()}>
                  {(provider) => (
                    <article class="card connect-card">
                      <div class="connect-card-head">
                        <div class="connect-card-title-row">
                          <ProviderMark provider={provider.provider} size="md" />
                          <h4 class="connect-card-title">{provider.display_name}</h4>
                        </div>
                        <div class="connect-badges">
                          <StatusBadge
                            tone={badgeClassToTone(providerStatusBadgeClass(provider.status))}
                          >
                            {provider.status}
                          </StatusBadge>
                          <StatusBadge tone="muted">CLI only</StatusBadge>
                        </div>
                      </div>
                      <Show when={provider.detail}>
                        {(detail) => <p class="meta-label">{detail()}</p>}
                      </Show>
                      <Show when={provider.fix_hint}>
                        {(hint) => (
                          <p class="connect-hint">
                            <span class="fix-label">CLI setup:</span>{" "}
                            <code class="connect-code">{hint()}</code>
                          </p>
                        )}
                      </Show>
                    </article>
                  )}
                </For>
              </div>
            </Show>
          </div>
        </Show>
      </section>

      <section class="connect-section" aria-labelledby="connect-ai-heading">
        <div class="section-head">
          <h3 id="connect-ai-heading">AI Categorizer</h3>
        </div>

        <Show when={unavailableMessage(authStatusResult())}>
          {(msg) => (
            <p role="status" class="notice-banner">
              AI auth status unavailable: {msg()}
            </p>
          )}
        </Show>

        <Show when={errorMessage(authStatusResult())}>
          {(msg) => (
            <p role="alert" class="error-banner">
              Could not load AI auth status: {msg()}
            </p>
          )}
        </Show>

        <Show when={authRefreshFeedback()}>
          {(fb) => (
            <p
              role={fb().kind === "unavailable" ? "status" : "alert"}
              class={fb().kind === "unavailable" ? "notice-banner" : "error-banner"}
            >
              Could not refresh AI auth status: {fb().message}
            </p>
          )}
        </Show>

        <Show when={authStatus()}>
          {(st) => (
            <>
              <div class="card connect-card">
                <div class="connect-card-head">
                  <h3 class="connect-card-title">Effective backend</h3>
                  <StatusBadge tone={st().effective_backend.configured ? "ok" : "warn"}>
                    {st().effective_backend.configured ? "Configured" : "Not configured"}
                  </StatusBadge>
                </div>
                <dl class="connect-dl">
                  <div class="connect-dl-item">
                    <dt>Provider</dt>
                    <dd>{st().effective_backend.provider || "—"}</dd>
                  </div>
                  <div class="connect-dl-item">
                    <dt>Model</dt>
                    <dd>{st().effective_backend.model || "—"}</dd>
                  </div>
                  <div class="connect-dl-item connect-dl-item-wide">
                    <dt>Endpoint</dt>
                    <dd class="mono">{st().effective_backend.endpoint || "—"}</dd>
                  </div>
                  <div class="connect-dl-item">
                    <dt>Precedence source</dt>
                    <dd>{st().effective_backend.precedence_source || "none"}</dd>
                  </div>
                  <div class="connect-dl-item">
                    <dt>Credential storage</dt>
                    <dd>{st().storage}</dd>
                  </div>
                </dl>
                <Show when={authShadowWarning()}>
                  {(shadow) => (
                    <p role="status" class="notice-banner">
                      {shadow().message}
                    </p>
                  )}
                </Show>
                <Show when={effectiveWarnings().length > 0}>
                  <ul class="connect-warnings">
                    <For each={effectiveWarnings()}>{(warning) => <li>{warning}</li>}</For>
                  </ul>
                </Show>
                <Show when={st().effective_backend.error}>
                  {(errMsg) => (
                    <p role="alert" class="error-banner">
                      {errMsg()}
                    </p>
                  )}
                </Show>
                <Show when={st().effective_backend.fix_hint}>
                  {(hint) => (
                    <p class="connect-hint">
                      <span class="fix-label">Fix:</span> {hint()}
                    </p>
                  )}
                </Show>
              </div>

              <div class="connect-subsection">
                <h3>OAuth providers</h3>
                <Show
                  when={oauthProviders().length > 0}
                  fallback={<p class="empty-state">No OAuth providers registered.</p>}
                >
                  <div class="connect-grid">
                    <For each={oauthProviders()}>
                      {(provider) => {
                        const saved = () => savedCredentialFor(provider);
                        const flow = () => authFlows()[provider];
                        const pollStopped = () => Boolean(authPollStopped()[provider]);
                        const safeAuthUrl = () => validateHttpsAuthUrl(flow()?.auth_url);
                        const hasUnsafeAuthUrl = () =>
                          Boolean(flow()?.auth_url) && safeAuthUrl() === null;
                        const flowActive = () => {
                          const f = flow();
                          return f !== undefined && !isAuthTerminal(f.status) && !pollStopped();
                        };
                        const busy = () => Boolean(authBusy()[provider]);
                        const disconnecting = () => Boolean(disconnectBusy()[`cred:${provider}`]);
                        const feedback = () => authFeedback()[provider];

                        const isHealthyConnected = () => Boolean(saved() && !saved()?.expired);

                        return (
                          <article class="card connect-card">
                            <div class="connect-card-body">
                              <div class="connect-card-head">
                                <h4 class="connect-card-title">{providerLabel(provider)}</h4>
                                <StatusBadge
                                  tone={saved() ? (saved()?.expired ? "fail" : "ok") : "muted"}
                                  variant={isHealthyConnected() ? "inline" : "pill"}
                                >
                                  {saved()
                                    ? saved()?.expired
                                      ? "Expired"
                                      : "Connected"
                                    : "Not connected"}
                                </StatusBadge>
                              </div>
                            </div>

                            <div class="connect-card-footer">
                              <div class="connect-actions">
                                <button
                                  type="button"
                                  class={isHealthyConnected() ? "btn-secondary" : "btn-primary"}
                                  disabled={busy() || disconnecting() || flowActive()}
                                  onClick={() => void handleStartAuth(provider)}
                                >
                                  {saved() ? "Reconnect" : "Connect"} {providerLabel(provider)}
                                </button>
                              </div>

                              <Show when={flow()}>
                                {(f) => (
                                  <div class="connect-flow-box" role="status">
                                    <div class="connect-flow-head">
                                      <StatusBadge
                                        tone={badgeClassToTone(flowBadgeClass(f().status))}
                                      >
                                        {flowStateLabel(f().status)}
                                      </StatusBadge>
                                      <div class="connect-actions">
                                        <Show when={!isAuthTerminal(f().status) && pollStopped()}>
                                          <button
                                            type="button"
                                            class="btn-secondary"
                                            disabled={busy() || disconnecting()}
                                            onClick={() =>
                                              handleRetryAuthPoll(provider, f().flow_id)
                                            }
                                          >
                                            Retry status
                                          </button>
                                          <button
                                            type="button"
                                            class="btn-secondary"
                                            disabled={busy() || disconnecting()}
                                            onClick={() => handleDismissAuthFlow(provider)}
                                          >
                                            Dismiss
                                          </button>
                                        </Show>
                                        <Show when={!isAuthTerminal(f().status)}>
                                          <button
                                            type="button"
                                            class="btn-secondary"
                                            disabled={busy() || disconnecting()}
                                            onClick={() =>
                                              void handleCancelAuth(provider, f().flow_id)
                                            }
                                          >
                                            Cancel
                                          </button>
                                        </Show>
                                      </div>
                                    </div>
                                    <Show when={!isAuthTerminal(f().status) ? safeAuthUrl() : null}>
                                      {(url) => (
                                        <a
                                          href={url()}
                                          target="_blank"
                                          rel="noopener noreferrer"
                                          class="btn-secondary connect-auth-link"
                                        >
                                          Open authorization page
                                        </a>
                                      )}
                                    </Show>
                                    <Show when={hasUnsafeAuthUrl() && !isAuthTerminal(f().status)}>
                                      <p role="alert" class="connect-flow-error">
                                        Refused unsafe authorization URL (must use https:).
                                      </p>
                                    </Show>
                                    <Show when={f().expires_at}>
                                      {(expiresAt) => (
                                        <p class="meta-label">
                                          Expires{" "}
                                          <time datetime={expiresAt()}>
                                            {formatTimestamp(expiresAt())}
                                          </time>
                                        </p>
                                      )}
                                    </Show>
                                    <Show when={f().error}>
                                      {(errMsg) => <p class="connect-flow-error">{errMsg()}</p>}
                                    </Show>
                                  </div>
                                )}
                              </Show>

                              <Show when={feedback()}>
                                {(fb) => (
                                  <p
                                    role={fb().kind === "unavailable" ? "status" : "alert"}
                                    class={
                                      fb().kind === "unavailable" ? "notice-banner" : "error-banner"
                                    }
                                  >
                                    {fb().message}
                                  </p>
                                )}
                              </Show>
                            </div>
                          </article>
                        );
                      }}
                    </For>
                  </div>
                </Show>
              </div>

              <div class="connect-subsection">
                <h3>API keys</h3>
                <article class="card connect-card">
                  <div class="connect-card-head">
                    <h4 class="connect-card-title">Enter an AI provider API key</h4>
                    <a
                      href={selectedApiKeyOption().portalUrl}
                      target="_blank"
                      rel="noopener noreferrer"
                      class="connect-portal-link"
                    >
                      Get key ({selectedApiKeyOption().portalLabel})
                    </a>
                  </div>
                  <form class="connect-apikey-form" onSubmit={(e) => void handleSaveAPIKey(e)}>
                    <div class="connect-apikey-fields">
                      <div class="field">
                        <label for="api-key-provider">Provider</label>
                        <select
                          id="api-key-provider"
                          class="select"
                          value={apiKeyProvider()}
                          disabled={savingApiKey()}
                          onChange={(e) => {
                            const val = e.currentTarget.value as APIKeyProviderOption["value"];
                            setApiKeyProvider(val);
                            setApiKeyFeedback(null);
                            setApiKeyNotice(null);
                          }}
                        >
                          <For each={API_KEY_PROVIDERS}>
                            {(opt) => <option value={opt.value}>{opt.label}</option>}
                          </For>
                        </select>
                      </div>
                      <div class="field connect-apikey-secret-field">
                        <label for="api-key-secret">API key</label>
                        <input
                          id="api-key-secret"
                          type="password"
                          class="input"
                          autocomplete="off"
                          spellcheck={false}
                          placeholder="Paste API key"
                          value={apiKeyInput()}
                          disabled={savingApiKey()}
                          onInput={(e) => setApiKeyInput(e.currentTarget.value)}
                        />
                      </div>
                      <div class="field">
                        <label for="api-key-model">Default model (optional)</label>
                        <input
                          id="api-key-model"
                          type="text"
                          class="input"
                          autocomplete="off"
                          spellcheck={false}
                          placeholder={selectedApiKeyOption().modelPlaceholder}
                          value={apiKeyModel()}
                          disabled={savingApiKey()}
                          onInput={(e) => setApiKeyModel(e.currentTarget.value)}
                        />
                      </div>
                    </div>
                    <div class="connect-actions">
                      <button
                        type="submit"
                        class="btn-primary"
                        disabled={Boolean(
                          savingApiKey() ||
                            switchingProvider() !== null ||
                            authBusy()[apiKeyProvider()] ||
                            disconnectBusy()[`cred:${apiKeyProvider()}`],
                        )}
                        aria-busy={savingApiKey() ? "true" : "false"}
                      >
                        {savingApiKey() ? "Verifying…" : "Save & verify key"}
                      </button>
                    </div>
                  </form>
                  <Show when={apiKeyNotice()}>
                    {(msg) => (
                      <p role="status" class="notice-banner">
                        {msg()}
                      </p>
                    )}
                  </Show>
                  <Show when={apiKeyFeedback()}>
                    {(fb) => (
                      <p
                        role={fb().kind === "unavailable" ? "status" : "alert"}
                        class={fb().kind === "unavailable" ? "notice-banner" : "error-banner"}
                      >
                        {fb().message}
                      </p>
                    )}
                  </Show>
                </article>
              </div>

              <div class="connect-subsection">
                <h3>Saved credentials</h3>
                <Show when={credFeedback()}>
                  {(fb) => (
                    <p
                      role={fb().kind === "unavailable" ? "status" : "alert"}
                      class={fb().kind === "unavailable" ? "notice-banner" : "error-banner"}
                    >
                      {fb().message}
                    </p>
                  )}
                </Show>
                <Show
                  when={st().credentials.length > 0}
                  fallback={<p class="empty-state">No saved AI credentials.</p>}
                >
                  <ul class="connect-cred-list">
                    <For each={st().credentials}>
                      {(cred) => {
                        const confirmKey = () => `cred:${cred.provider}`;
                        const disconnecting = () => Boolean(disconnectBusy()[confirmKey()]);
                        const isActive = () =>
                          (st().active_provider ?? "").toLowerCase() ===
                          cred.provider.toLowerCase();
                        const canActivate = () => canActivateCredential(cred);
                        const isEditingModel = () =>
                          editingModelProvider()?.toLowerCase() === cred.provider.toLowerCase();
                        const isSwitching = () => switchingProvider() !== null;
                        const isBusy = () =>
                          Boolean(authBusy()[cred.provider]) ||
                          disconnecting() ||
                          isSwitching() ||
                          savingApiKey();
                        const modelInputId = () => `cred-model-${cred.provider.toLowerCase()}`;
                        return (
                          <li class="connect-cred-row">
                            <div class="connect-cred-main">
                              <div class="connect-cred-info">
                                <strong>{providerLabel(cred.provider)}</strong>
                                <Show when={isActive()}>
                                  <StatusBadge tone="ok">Active</StatusBadge>
                                </Show>
                                <StatusBadge tone="muted">{cred.kind}</StatusBadge>
                                <Show when={cred.expired}>
                                  <StatusBadge tone="fail">Expired</StatusBadge>
                                </Show>
                                <Show when={cred.model}>
                                  {(model) => <span class="meta-label">{model()}</span>}
                                </Show>
                                <Show when={cred.base_url}>
                                  {(url) => <span class="meta-label">{url()}</span>}
                                </Show>
                                <Show when={cred.expires_at}>
                                  {(expiresAt) => (
                                    <span class="meta-label">
                                      Expires{" "}
                                      <time datetime={expiresAt()}>
                                        {formatTimestamp(expiresAt())}
                                      </time>
                                    </span>
                                  )}
                                </Show>
                              </div>
                              <Show when={confirmDisconnectKey() !== confirmKey()}>
                                <div class="connect-actions">
                                  <Show when={!isActive()}>
                                    <button
                                      type="button"
                                      class="btn-secondary"
                                      disabled={!canActivate() || isBusy()}
                                      onClick={() => void handleSwitchActive(cred.provider)}
                                    >
                                      {switchingProvider() === cred.provider
                                        ? "Switching…"
                                        : "Set active"}
                                    </button>
                                  </Show>
                                  <Show when={!isEditingModel()}>
                                    <button
                                      type="button"
                                      class="btn-secondary"
                                      disabled={!canActivate() || isBusy()}
                                      onClick={() => openModelEditor(cred)}
                                    >
                                      Edit model
                                    </button>
                                  </Show>
                                  <button
                                    type="button"
                                    class="btn-secondary"
                                    disabled={isBusy()}
                                    onClick={() => setConfirmDisconnectKey(confirmKey())}
                                  >
                                    Disconnect
                                  </button>
                                </div>
                              </Show>
                            </div>
                            <Show when={isEditingModel()}>
                              <form
                                class="connect-model-editor"
                                onSubmit={(e) => handleSaveModelEdit(e, cred)}
                              >
                                <div class="field">
                                  <label for={modelInputId()}>
                                    Model for {providerLabel(cred.provider)}
                                  </label>
                                  <input
                                    id={modelInputId()}
                                    type="text"
                                    class="input"
                                    autocomplete="off"
                                    spellcheck={false}
                                    placeholder={
                                      isLocalProvider(cred)
                                        ? "Required local model"
                                        : "Provider default"
                                    }
                                    value={modelDraft()}
                                    disabled={isBusy()}
                                    onInput={(e) => setModelDraft(e.currentTarget.value)}
                                  />
                                </div>
                                <div class="connect-actions">
                                  <button type="submit" class="btn-primary" disabled={isBusy()}>
                                    {switchingProvider() === cred.provider ? "Saving…" : "Save"}
                                  </button>
                                  <Show when={!isLocalProvider(cred)}>
                                    <button
                                      type="button"
                                      class="btn-secondary"
                                      disabled={isBusy()}
                                      onClick={() => void handleSwitchActive(cred.provider, "")}
                                    >
                                      Reset to default
                                    </button>
                                  </Show>
                                  <button
                                    type="button"
                                    class="btn-secondary"
                                    disabled={isSwitching()}
                                    onClick={closeModelEditor}
                                  >
                                    Cancel
                                  </button>
                                </div>
                              </form>
                            </Show>
                            <Show when={confirmDisconnectKey() === confirmKey()}>
                              <section
                                class="inline-confirm"
                                aria-label={`Confirm disconnect ${cred.provider}`}
                              >
                                <span>
                                  Remove saved credentials for {providerLabel(cred.provider)}?
                                </span>
                                <div class="connect-actions">
                                  <button
                                    type="button"
                                    class="btn-danger"
                                    disabled={
                                      Boolean(authBusy()[cred.provider]) ||
                                      disconnecting() ||
                                      savingApiKey() ||
                                      switchingProvider() !== null
                                    }
                                    onClick={() => void handleDisconnectAuth(cred.provider)}
                                  >
                                    Confirm disconnect
                                  </button>
                                  <button
                                    type="button"
                                    class="btn-secondary"
                                    disabled={disconnecting()}
                                    onClick={() => setConfirmDisconnectKey(null)}
                                  >
                                    Keep credentials
                                  </button>
                                </div>
                              </section>
                            </Show>
                          </li>
                        );
                      }}
                    </For>
                  </ul>
                </Show>
              </div>
            </>
          )}
        </Show>

        <div class="connect-subsection">
          <div class="section-head">
            <h3>Local LLMs</h3>
            <button
              type="button"
              class="btn-secondary"
              disabled={discovering()}
              aria-busy={discovering() ? "true" : "false"}
              onClick={() => void handleDiscoverLocal()}
            >
              {discovering() ? "Discovering…" : "Discover local LLMs"}
            </button>
          </div>
          <Show when={localServers() === null}>
            <p class="empty-state">
              Local LLM servers (Ollama, LM Studio) are only checked when you click Discover.
            </p>
          </Show>
          <Show when={localFeedback()}>
            {(fb) => (
              <p
                role={fb().kind === "unavailable" ? "status" : "alert"}
                class={fb().kind === "unavailable" ? "notice-banner" : "error-banner"}
              >
                {fb().message}
              </p>
            )}
          </Show>
          <Show when={localServers()}>
            {(servers) => (
              <Show
                when={servers().length > 0}
                fallback={<p class="empty-state">No local LLM servers found.</p>}
              >
                <div class="connect-grid">
                  <For each={servers()}>
                    {(server) => {
                      const key = () => `${server.kind}:${server.base_url}`;
                      const selectId = () =>
                        `local-model-${server.kind}-${server.base_url.replace(/[^a-zA-Z0-9_-]/g, "-")}`;
                      const selectedModel = () =>
                        selectedLocalModels()[key()] ?? defaultModelForServer(server);
                      return (
                        <article class="card connect-card">
                          <div class="connect-card-head">
                            <h4 class="connect-card-title">{server.name}</h4>
                            <StatusBadge tone={server.reachable ? "ok" : "fail"}>
                              {server.reachable ? "Reachable" : "Unreachable"}
                            </StatusBadge>
                          </div>
                          <p class="meta-label">{server.base_url}</p>
                          <Show when={server.error}>
                            {(errMsg) => <p class="connect-flow-error">{errMsg()}</p>}
                          </Show>
                          <Show when={server.reachable}>
                            <Show
                              when={server.models.length > 0}
                              fallback={
                                <p class="empty-state">
                                  No selectable models found on this server.
                                </p>
                              }
                            >
                              <div class="connect-local-row">
                                <div class="field">
                                  <label for={selectId()}>Model</label>
                                  <select
                                    id={selectId()}
                                    class="select"
                                    value={selectedModel()}
                                    onChange={(e) => {
                                      const val = e.currentTarget.value;
                                      setSelectedLocalModels((prev) => ({ ...prev, [key()]: val }));
                                    }}
                                  >
                                    <For each={server.models}>
                                      {(model) => (
                                        <option value={model}>
                                          {model}
                                          {model === server.recommended_model
                                            ? " (recommended)"
                                            : ""}
                                        </option>
                                      )}
                                    </For>
                                  </select>
                                </div>
                                <button
                                  type="button"
                                  class="btn-primary"
                                  disabled={Boolean(selectingLocal()[key()])}
                                  onClick={() => void handleSelectLocal(server)}
                                >
                                  {selectingLocal()[key()] ? "Saving…" : "Use model"}
                                </button>
                              </div>
                            </Show>
                          </Show>
                        </article>
                      );
                    }}
                  </For>
                </div>
              </Show>
            )}
          </Show>
        </div>
      </section>
    </div>
  );
}
