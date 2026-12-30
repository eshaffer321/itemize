import { createMemo, createSignal, For, onSettled, Show } from "solid-js";
import { ApiError, isUnauthorizedError } from "../../api";
import { ConfidencePill } from "../../components/ConfidencePill";
import { EmptyLedgerState } from "../../components/EmptyLedgerState";
import { StatusIcon } from "../../components/Icons";
import { LoadingSkeleton } from "../../components/LoadingSkeleton";
import { ScrollRegion } from "../../components/ScrollRegion";
import { badgeClassToTone, StatusBadge } from "../../components/StatusBadge";
import { formatTimestamp } from "../../format";
import { onEscapeKey } from "../../keyboard";
import {
  type AcceptRuleRequest,
  type CacheEntryResponse,
  type CacheListResponse,
  type CacheSuggestRulesResponse,
  type CategoryItemResponse,
  ErrCodeForbidden,
  ErrCodeMonarchAuthFailed,
  type LearnRequest,
  type LearnResponse,
  type RuleMatchType,
  type RulesListResponse,
  type SuggestedRuleResponse,
} from "../../types.generated";
import {
  acceptRule,
  clearCache,
  deleteCacheKey,
  deleteCachePattern,
  listCache,
  listEligibleCategories,
  listRules,
  runLearn,
  suggestRules,
  upsertCacheOverride,
} from "./api";
import "./cache.css";
import { formatSuggestedRulesYaml } from "./yaml";

type CacheTabId = "explorer" | "learn" | "rules";

const TABS: readonly { id: CacheTabId; label: string }[] = [
  { id: "explorer", label: "Cache Explorer" },
  { id: "learn", label: "Learn from Monarch" },
  { id: "rules", label: "Rule Suggestions" },
];

const PROVIDERS: readonly { value: string; label: string }[] = [
  { value: "", label: "All providers" },
  { value: "costco", label: "Costco" },
  { value: "walmart", label: "Walmart" },
  { value: "amazon", label: "Amazon" },
  { value: "target", label: "Target" },
  { value: "homedepot", label: "Home Depot" },
];

const SOURCE_OPTIONS: readonly { value: string; label: string }[] = [
  { value: "", label: "All sources" },
  { value: "user", label: "User" },
  { value: "learned", label: "Learned" },
  { value: "llm", label: "LLM" },
];

const DEFAULT_CACHE_LIMIT = 200;
const MAX_CACHE_LIMIT = 1000;
const DEFAULT_LEARN_DAYS = 30;
const MAX_LEARN_DAYS = 365;
const DEFAULT_SUGGEST_MIN_HITS = 2;
const DEFAULT_SUGGEST_LIMIT = 25;
const MAX_SUGGEST_LIMIT = 200;
const COPY_FEEDBACK_MS = 2500;

function parseBoundedInt(
  raw: string,
  min: number,
  max: number | undefined,
  label: string,
): { ok: true; value: number } | { ok: false; error: string } {
  const trimmed = raw.trim();
  if (!/^\d+$/.test(trimmed)) {
    return {
      ok: false,
      error:
        max !== undefined
          ? `${label} must be a whole number between ${min} and ${max}.`
          : `${label} must be a whole number of at least ${min}.`,
    };
  }
  const value = Number.parseInt(trimmed, 10);
  if (!Number.isSafeInteger(value) || value < min || (max !== undefined && value > max)) {
    return {
      ok: false,
      error:
        max !== undefined
          ? `${label} must be a whole number between ${min} and ${max}.`
          : `${label} must be a whole number of at least ${min}.`,
    };
  }
  return { ok: true, value };
}

function sourceBadgeClass(entry: CacheEntryResponse): string {
  switch (entry.source.toLowerCase()) {
    case "user":
      return "badge-ok";
    case "learned":
      return "badge-muted";
    default:
      return entry.needs_review ? "badge-warn" : "badge-muted";
  }
}

function isAbortError(err: unknown): boolean {
  return err instanceof DOMException && err.name === "AbortError";
}

function formatErrorMessage(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

function formatExamplesCell(examples: readonly string[]): string {
  if (examples.length === 0) {
    return "—";
  }
  const shown = examples.slice(0, 3).join(", ");
  return examples.length > 3 ? `${shown} (+${examples.length - 3} more)` : shown;
}

function suggestionRowKey(rule: SuggestedRuleResponse): string {
  const matchType = rule.contains ? "contains" : "exact";
  const pattern = rule.contains ?? rule.exact ?? "";
  return `${matchType}:${pattern}:${rule.category}`;
}

function ruleMatchTone(matchType: RuleMatchType | string): "ok" | "muted" | "warn" {
  switch (matchType) {
    case "exact":
      return "ok";
    case "contains":
      return "muted";
    default:
      return "warn";
  }
}

const RULES_LOOPBACK_NOTICE =
  "Active categorization rules and one-click accept are only available on loopback binds. Use Copy YAML below to update config.yaml manually.";

export function CacheView() {
  const [activeTab, setActiveTab] = createSignal<CacheTabId>("explorer");
  const [authError, setAuthError] = createSignal<ApiError | null>(null);

  // Cache Explorer state
  const [searchDraft, setSearchDraft] = createSignal("");
  const [sourceFilter, setSourceFilter] = createSignal("");
  const [needsReviewOnly, setNeedsReviewOnly] = createSignal(false);
  const [limitDraft, setLimitDraft] = createSignal(String(DEFAULT_CACHE_LIMIT));
  const [appliedQuery, setAppliedQuery] = createSignal("");
  const [appliedSource, setAppliedSource] = createSignal("");
  const [appliedNeedsReview, setAppliedNeedsReview] = createSignal(false);
  const [appliedLimit, setAppliedLimit] = createSignal(DEFAULT_CACHE_LIMIT);
  const [cacheData, setCacheData] = createSignal<CacheListResponse | null>(null);
  const [cacheLoading, setCacheLoading] = createSignal(false);
  const [cacheError, setCacheError] = createSignal<string | null>(null);
  const [cacheUnavailable, setCacheUnavailable] = createSignal<string | null>(null);
  const [cacheNotice, setCacheNotice] = createSignal<string | null>(null);
  const [cacheNoticeOk, setCacheNoticeOk] = createSignal(false);
  const [deletingKey, setDeletingKey] = createSignal<string | null>(null);
  const [editingKey, setEditingKey] = createSignal<string | null>(null);
  const [editCategoryId, setEditCategoryId] = createSignal("");
  const [savingKey, setSavingKey] = createSignal<string | null>(null);
  const [eligibleCategories, setEligibleCategories] = createSignal<CategoryItemResponse[] | null>(
    null,
  );
  const [categoriesLoading, setCategoriesLoading] = createSignal(false);
  const [categoriesError, setCategoriesError] = createSignal<string | null>(null);
  const [patternDraft, setPatternDraft] = createSignal("");
  const [confirmMode, setConfirmMode] = createSignal<
    { kind: "none" } | { kind: "pattern"; pattern: string } | { kind: "clear" }
  >({ kind: "none" });
  const [bulkBusy, setBulkBusy] = createSignal(false);

  // Learn from Monarch state
  const [learnDaysDraft, setLearnDaysDraft] = createSignal(String(DEFAULT_LEARN_DAYS));
  const [learnProvider, setLearnProvider] = createSignal("");
  const [learnIncludeMulti, setLearnIncludeMulti] = createSignal(false);
  const [learnLoading, setLearnLoading] = createSignal<"preview" | "apply" | null>(null);
  const [learnError, setLearnError] = createSignal<string | null>(null);
  const [learnMonarchAuthError, setLearnMonarchAuthError] = createSignal<string | null>(null);
  const [learnUnavailable, setLearnUnavailable] = createSignal<string | null>(null);
  const [learnPreview, setLearnPreview] = createSignal<LearnResponse | null>(null);
  const [learnApplied, setLearnApplied] = createSignal<LearnResponse | null>(null);
  const [learnApplyMaybePartial, setLearnApplyMaybePartial] = createSignal(false);

  // Rule Suggestions & Active Rules state
  const [minHitsDraft, setMinHitsDraft] = createSignal(String(DEFAULT_SUGGEST_MIN_HITS));
  const [suggestLimitDraft, setSuggestLimitDraft] = createSignal(String(DEFAULT_SUGGEST_LIMIT));
  const [appliedSuggestMinHits, setAppliedSuggestMinHits] = createSignal(DEFAULT_SUGGEST_MIN_HITS);
  const [appliedSuggestLimit, setAppliedSuggestLimit] = createSignal(DEFAULT_SUGGEST_LIMIT);
  const [suggestData, setSuggestData] = createSignal<CacheSuggestRulesResponse | null>(null);
  const [suggestLoading, setSuggestLoading] = createSignal(false);
  const [suggestError, setSuggestError] = createSignal<string | null>(null);
  const [suggestUnavailable, setSuggestUnavailable] = createSignal<string | null>(null);
  const [copyStatus, setCopyStatus] = createSignal<{ ok: boolean; message: string } | null>(null);
  const [copiedFeedback, setCopiedFeedback] = createSignal(false);
  const [rulesData, setRulesData] = createSignal<RulesListResponse | null>(null);
  const [rulesLoading, setRulesLoading] = createSignal(false);
  const [rulesError, setRulesError] = createSignal<string | null>(null);
  const [rulesForbidden, setRulesForbidden] = createSignal<string | null>(null);
  const [rulesUnavailable, setRulesUnavailable] = createSignal<string | null>(null);
  const [acceptingRuleKey, setAcceptingRuleKey] = createSignal<string | null>(null);
  const [acceptNotice, setAcceptNotice] = createSignal<{ ok: boolean; message: string } | null>(
    null,
  );
  const [acceptError, setAcceptError] = createSignal<string | null>(null);

  let disposed = false;
  let cacheDirty = false;
  let suggestDirty = true;
  let rulesDirty = true;
  let listSeq = 0;
  let listController: AbortController | undefined;
  let categoriesSeq = 0;
  let categoriesController: AbortController | undefined;
  let learnSeq = 0;
  let learnController: AbortController | undefined;
  let suggestSeq = 0;
  let suggestController: AbortController | undefined;
  let copyResetTimer: ReturnType<typeof setTimeout> | undefined;
  let rulesSeq = 0;
  let rulesController: AbortController | undefined;
  const tabRefs = new Map<CacheTabId, HTMLButtonElement>();

  function clearCopyFeedbackTimer() {
    if (copyResetTimer !== undefined) {
      clearTimeout(copyResetTimer);
      copyResetTimer = undefined;
    }
  }

  // Propagate 401 unauthorized from any action to App's enclosing <Errored>.
  const authGuard = createMemo(() => {
    const err = authError();
    if (err) {
      throw err;
    }
    return null;
  });

  const yamlSnippet = createMemo(() => {
    const data = suggestData();
    return data ? formatSuggestedRulesYaml(data.suggestions) : "";
  });

  const activeLearnResult = createMemo(() => learnApplied() ?? learnPreview());

  const skipCountEntries = createMemo(() => {
    const result = activeLearnResult();
    if (!result) {
      return [] as Array<[string, number]>;
    }
    return Object.entries(result.summary.skip_counts ?? {}).sort(([a], [b]) => a.localeCompare(b));
  });

  const confirmPattern = createMemo(() => {
    const mode = confirmMode();
    return mode.kind === "pattern" ? mode.pattern : null;
  });

  const eligibleCategoryMap = createMemo(() => {
    const map = new Map<string, CategoryItemResponse>();
    for (const cat of eligibleCategories() ?? []) {
      map.set(cat.id, cat);
    }
    return map;
  });

  const rowActionsDisabled = createMemo(
    () => deletingKey() !== null || bulkBusy() || savingKey() !== null,
  );

  const canApplyLearn = createMemo(() => {
    const preview = learnPreview();
    return preview !== null && preview.proposals.length > 0 && learnLoading() === null;
  });

  function setNotice(message: string, ok: boolean) {
    setCacheNotice(message);
    setCacheNoticeOk(ok);
  }

  function setCacheUnavailableState(message: string) {
    listController?.abort();
    listController = undefined;
    listSeq += 1;
    setCacheLoading(false);
    setCacheData(null);
    setCacheUnavailable(message);
  }

  async function fetchCache(
    query: string,
    limit: number,
    source = appliedSource(),
    needsReview = appliedNeedsReview(),
  ) {
    listController?.abort();
    const controller = new AbortController();
    listController = controller;
    const seq = ++listSeq;
    setCacheLoading(true);
    setCacheError(null);
    setCacheUnavailable(null);
    try {
      const res = await listCache(
        {
          q: query,
          source: source || undefined,
          needs_review: needsReview ? true : undefined,
          limit,
        },
        controller.signal,
      );
      if (disposed || seq !== listSeq) {
        return;
      }
      setCacheData(res);
      cacheDirty = false;
    } catch (err) {
      if (disposed || seq !== listSeq || isAbortError(err)) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 503) {
        setCacheUnavailableState(err.message);
        return;
      }
      setCacheError(formatErrorMessage(err));
    } finally {
      if (!disposed && seq === listSeq) {
        setCacheLoading(false);
      }
    }
  }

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
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 502 && err.code === ErrCodeMonarchAuthFailed) {
        setCategoriesError(
          `Monarch authentication failed: ${err.message}. Local API token preserved.`,
        );
        return;
      }
      setCategoriesError(formatErrorMessage(err));
    } finally {
      if (!disposed && seq === categoriesSeq) {
        setCategoriesLoading(false);
      }
    }
  }

  function handleStartEdit(entry: CacheEntryResponse) {
    setEditingKey(entry.cache_key);
    setEditCategoryId(entry.category_id);
    setCacheError(null);
    setCacheNotice(null);
    void ensureEligibleCategories();
  }

  async function handleSaveOverride(entry: CacheEntryResponse) {
    if (savingKey() !== null || bulkBusy() || deletingKey() !== null) {
      return;
    }
    const catId = editCategoryId().trim();
    const selected = eligibleCategoryMap().get(catId);
    if (!catId || !selected) {
      setCacheError("Select a Monarch category before saving.");
      return;
    }
    setSavingKey(entry.cache_key);
    setCacheError(null);
    setCacheNotice(null);
    try {
      const res = await upsertCacheOverride({
        cache_key: entry.cache_key,
        item_name: entry.item_name,
        category_id: selected.id,
        category_name: selected.name,
      });
      if (disposed) {
        return;
      }
      setEditingKey(null);
      markSuggestionsDirty();
      setNotice(
        `Saved user override for "${res.entry.item_name}" → ${res.entry.category_name}.`,
        true,
      );
      void fetchCache(appliedQuery(), appliedLimit(), appliedSource(), appliedNeedsReview());
    } catch (err) {
      if (disposed) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 503) {
        setEditingKey(null);
        setCacheUnavailableState(err.message);
        return;
      }
      setCacheError(formatErrorMessage(err));
    } finally {
      if (!disposed) {
        setSavingKey(null);
      }
    }
  }

  async function fetchSuggestions(minHits: number, limit: number) {
    suggestController?.abort();
    const controller = new AbortController();
    suggestController = controller;
    const seq = ++suggestSeq;
    setAppliedSuggestMinHits(minHits);
    setAppliedSuggestLimit(limit);
    setSuggestLoading(true);
    setSuggestError(null);
    setSuggestUnavailable(null);
    clearCopyFeedbackTimer();
    setCopiedFeedback(false);
    setCopyStatus(null);
    try {
      const res = await suggestRules({ min_hits: minHits, limit }, controller.signal);
      if (disposed || seq !== suggestSeq) {
        return;
      }
      suggestDirty = false;
      setSuggestData(res);
    } catch (err) {
      if (disposed || seq !== suggestSeq || isAbortError(err)) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 503) {
        setSuggestData(null);
        setSuggestUnavailable(err.message);
        return;
      }
      setSuggestError(formatErrorMessage(err));
    } finally {
      if (!disposed && seq === suggestSeq) {
        setSuggestLoading(false);
      }
    }
  }

  async function fetchActiveRules() {
    rulesController?.abort();
    const controller = new AbortController();
    rulesController = controller;
    const seq = ++rulesSeq;
    setRulesLoading(true);
    setRulesError(null);
    setRulesUnavailable(null);
    try {
      const res = await listRules(controller.signal);
      if (disposed || seq !== rulesSeq) {
        return;
      }
      rulesDirty = false;
      setRulesForbidden(null);
      setRulesData(res);
    } catch (err) {
      if (disposed || seq !== rulesSeq || isAbortError(err)) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && (err.status === 403 || err.code === ErrCodeForbidden)) {
        rulesDirty = false;
        setRulesData(null);
        setRulesForbidden(RULES_LOOPBACK_NOTICE);
        return;
      }
      if (err instanceof ApiError && err.status === 503) {
        setRulesData(null);
        setRulesUnavailable(err.message);
        return;
      }
      setRulesError(formatErrorMessage(err));
    } finally {
      if (!disposed && seq === rulesSeq) {
        setRulesLoading(false);
      }
    }
  }

  async function handleAcceptRule(rule: SuggestedRuleResponse) {
    if (acceptingRuleKey() !== null || rulesForbidden() !== null) {
      return;
    }
    const req: AcceptRuleRequest = rule.contains
      ? { contains: rule.contains, category: rule.category }
      : { exact: rule.exact ?? "", category: rule.category };
    if (!req.contains && !req.exact) {
      return;
    }

    const rowKey = suggestionRowKey(rule);
    setAcceptingRuleKey(rowKey);
    setAcceptError(null);
    setAcceptNotice(null);
    try {
      const res = await acceptRule(req);
      if (disposed) {
        return;
      }
      setAcceptNotice({
        ok: true,
        message: `Added ${res.rule.match_type} rule "${res.rule.pattern}" → ${res.rule.category} (#${res.rule.index}).`,
      });
      void fetchActiveRules();
      void fetchSuggestions(appliedSuggestMinHits(), appliedSuggestLimit());
    } catch (err) {
      if (disposed) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 409) {
        setAcceptNotice({
          ok: false,
          message: "Rule already exists in active rules; refreshing suggestions.",
        });
        void fetchActiveRules();
        void fetchSuggestions(appliedSuggestMinHits(), appliedSuggestLimit());
        return;
      }
      if (err instanceof ApiError && (err.status === 403 || err.code === ErrCodeForbidden)) {
        setRulesData(null);
        setRulesForbidden(RULES_LOOPBACK_NOTICE);
        return;
      }
      if (err instanceof ApiError && err.status === 503) {
        setRulesUnavailable(err.message);
        return;
      }
      setAcceptError(formatErrorMessage(err));
    } finally {
      if (!disposed) {
        setAcceptingRuleKey(null);
      }
    }
  }

  function parseSuggestDrafts():
    | { ok: true; minHits: number; limit: number }
    | { ok: false; error: string } {
    const parsedMin = parseBoundedInt(minHitsDraft(), 1, undefined, "Minimum hits");
    if (!parsedMin.ok) {
      return parsedMin;
    }
    const parsedLimit = parseBoundedInt(suggestLimitDraft(), 1, MAX_SUGGEST_LIMIT, "Limit");
    if (!parsedLimit.ok) {
      return parsedLimit;
    }
    return { ok: true, minHits: parsedMin.value, limit: parsedLimit.value };
  }

  function markSuggestionsDirty() {
    suggestDirty = true;
    suggestController?.abort();
    suggestController = undefined;
    suggestSeq += 1;
    setSuggestLoading(false);
    setSuggestData(null);
    clearCopyFeedbackTimer();
    setCopiedFeedback(false);
    setCopyStatus(null);
    if (activeTab() === "rules") {
      const parsed = parseSuggestDrafts();
      if (parsed.ok) {
        void fetchSuggestions(parsed.minHits, parsed.limit);
      } else {
        setSuggestUnavailable(null);
        setSuggestError(parsed.error);
      }
    }
  }

  function invalidateLearnState() {
    // Do not abort or discard an in-flight live apply: the server writes proposals
    // sequentially without a wrapping transaction, so partial commits may already exist.
    if (learnLoading() === "apply") {
      return;
    }
    learnController?.abort();
    learnController = undefined;
    learnSeq += 1;
    setLearnLoading(null);
    setLearnPreview(null);
    setLearnApplied(null);
    setLearnApplyMaybePartial(false);
    setLearnError(null);
    setLearnMonarchAuthError(null);
    setLearnUnavailable(null);
  }

  onSettled(() => {
    void fetchCache("", DEFAULT_CACHE_LIMIT, "", false);
    const offEscape = onEscapeKey(() => {
      if (editingKey() !== null) {
        if (savingKey() === null) {
          setEditingKey(null);
        }
        return true;
      }
      if (confirmMode().kind !== "none") {
        if (!bulkBusy()) {
          setConfirmMode({ kind: "none" });
        }
        return true;
      }
      return false;
    });
    return () => {
      disposed = true;
      listController?.abort();
      categoriesController?.abort();
      // Aborting an in-flight apply on unmount cannot roll back proposals already committed.
      learnController?.abort();
      suggestController?.abort();
      rulesController?.abort();
      clearCopyFeedbackTimer();
      offEscape();
    };
  });

  function selectTab(tab: CacheTabId) {
    setActiveTab(tab);
    if (tab === "explorer" && cacheDirty) {
      void fetchCache(appliedQuery(), appliedLimit(), appliedSource(), appliedNeedsReview());
    }
    if (tab === "rules") {
      if (suggestDirty && !suggestLoading()) {
        const parsed = parseSuggestDrafts();
        if (parsed.ok) {
          void fetchSuggestions(parsed.minHits, parsed.limit);
        } else {
          setSuggestUnavailable(null);
          setSuggestError(parsed.error);
        }
      }
      if (rulesDirty && !rulesLoading()) {
        void fetchActiveRules();
      }
    }
  }

  function handleTabKeyDown(e: KeyboardEvent, currentIndex: number) {
    let nextIndex = -1;
    switch (e.key) {
      case "ArrowRight":
        nextIndex = (currentIndex + 1) % TABS.length;
        break;
      case "ArrowLeft":
        nextIndex = (currentIndex - 1 + TABS.length) % TABS.length;
        break;
      case "Home":
        nextIndex = 0;
        break;
      case "End":
        nextIndex = TABS.length - 1;
        break;
      default:
        return;
    }
    const target = TABS[nextIndex];
    if (!target) {
      return;
    }
    e.preventDefault();
    selectTab(target.id);
    tabRefs.get(target.id)?.focus();
  }

  function handleCacheSearch(e: SubmitEvent) {
    e.preventDefault();
    const parsedLimit = parseBoundedInt(limitDraft(), 1, MAX_CACHE_LIMIT, "Limit");
    if (!parsedLimit.ok) {
      setCacheError(parsedLimit.error);
      return;
    }
    const query = searchDraft().trim();
    const src = sourceFilter();
    const review = needsReviewOnly();
    setAppliedQuery(query);
    setAppliedSource(src);
    setAppliedNeedsReview(review);
    setAppliedLimit(parsedLimit.value);
    setCacheNotice(null);
    void fetchCache(query, parsedLimit.value, src, review);
  }

  function handleExplorerFilterChange(nextSource: string, nextNeedsReview: boolean) {
    setSourceFilter(nextSource);
    setNeedsReviewOnly(nextNeedsReview);
    const parsedLimit = parseBoundedInt(limitDraft(), 1, MAX_CACHE_LIMIT, "Limit");
    const limit = parsedLimit.ok ? parsedLimit.value : appliedLimit();
    const query = searchDraft().trim();
    setAppliedQuery(query);
    setAppliedSource(nextSource);
    setAppliedNeedsReview(nextNeedsReview);
    setAppliedLimit(limit);
    setCacheNotice(null);
    void fetchCache(query, limit, nextSource, nextNeedsReview);
  }

  async function handleDeleteKey(key: string) {
    if (deletingKey() !== null || bulkBusy() || savingKey() !== null) {
      return;
    }
    setDeletingKey(key);
    setCacheError(null);
    setCacheNotice(null);
    setConfirmMode({ kind: "none" });
    try {
      await deleteCacheKey(key);
      if (disposed) {
        return;
      }
      markSuggestionsDirty();
      setNotice(`Deleted cache entry "${key}".`, true);
      void fetchCache(appliedQuery(), appliedLimit());
    } catch (err) {
      if (disposed) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 404) {
        markSuggestionsDirty();
        setNotice(`Cache entry "${key}" was already removed; refreshing list.`, false);
        void fetchCache(appliedQuery(), appliedLimit());
        return;
      }
      if (err instanceof ApiError && err.status === 503) {
        setCacheUnavailableState(err.message);
        return;
      }
      setCacheError(formatErrorMessage(err));
    } finally {
      if (!disposed) {
        setDeletingKey(null);
      }
    }
  }

  function handleRequestPatternDelete(e: SubmitEvent) {
    e.preventDefault();
    const pattern = patternDraft().trim();
    if (!pattern) {
      setCacheError("Enter a substring pattern to delete.");
      return;
    }
    setCacheError(null);
    setConfirmMode({ kind: "pattern", pattern });
  }

  async function handleConfirmPatternDelete(pattern: string) {
    if (bulkBusy() || deletingKey() !== null || savingKey() !== null) {
      return;
    }
    setBulkBusy(true);
    setCacheError(null);
    setCacheNotice(null);
    try {
      const res = await deleteCachePattern(pattern);
      if (disposed) {
        return;
      }
      markSuggestionsDirty();
      setConfirmMode({ kind: "none" });
      setPatternDraft("");
      setNotice(`Deleted ${res.deleted} cache entries matching "${pattern}".`, true);
      void fetchCache(appliedQuery(), appliedLimit());
    } catch (err) {
      if (disposed) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 503) {
        setConfirmMode({ kind: "none" });
        setCacheUnavailableState(err.message);
        return;
      }
      setCacheError(formatErrorMessage(err));
    } finally {
      if (!disposed) {
        setBulkBusy(false);
      }
    }
  }

  async function handleConfirmClearAll() {
    if (bulkBusy() || deletingKey() !== null || savingKey() !== null) {
      return;
    }
    setBulkBusy(true);
    setCacheError(null);
    setCacheNotice(null);
    try {
      const res = await clearCache();
      if (disposed) {
        return;
      }
      markSuggestionsDirty();
      setConfirmMode({ kind: "none" });
      setNotice(`Cleared ${res.cleared} cache entries.`, true);
      void fetchCache(appliedQuery(), appliedLimit());
    } catch (err) {
      if (disposed) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 503) {
        setConfirmMode({ kind: "none" });
        setCacheUnavailableState(err.message);
        return;
      }
      setCacheError(formatErrorMessage(err));
    } finally {
      if (!disposed) {
        setBulkBusy(false);
      }
    }
  }

  async function handleLearnPreview(e: SubmitEvent) {
    e.preventDefault();
    if (learnLoading() !== null) {
      return;
    }
    const parsedDays = parseBoundedInt(learnDaysDraft(), 1, MAX_LEARN_DAYS, "Days");
    if (!parsedDays.ok) {
      setLearnError(parsedDays.error);
      return;
    }
    learnController?.abort();
    const controller = new AbortController();
    learnController = controller;
    const seq = ++learnSeq;
    setLearnLoading("preview");
    setLearnPreview(null);
    setLearnApplied(null);
    setLearnApplyMaybePartial(false);
    setLearnError(null);
    setLearnMonarchAuthError(null);
    setLearnUnavailable(null);

    const req: LearnRequest = {
      days: parsedDays.value,
      include_multi_item: learnIncludeMulti(),
      dry_run: true,
    };
    const provider = learnProvider();
    if (provider) {
      req.provider = provider;
    }

    try {
      const res = await runLearn(req, { signal: controller.signal });
      if (disposed || seq !== learnSeq) {
        return;
      }
      setLearnPreview(res);
    } catch (err) {
      if (disposed || seq !== learnSeq || isAbortError(err)) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 502 && err.code === ErrCodeMonarchAuthFailed) {
        setLearnMonarchAuthError(err.message);
        return;
      }
      if (err instanceof ApiError && err.status === 503) {
        setLearnUnavailable(err.message);
        return;
      }
      setLearnError(formatErrorMessage(err));
    } finally {
      if (!disposed && seq === learnSeq) {
        setLearnLoading(null);
      }
    }
  }

  async function handleLearnApply() {
    const preview = learnPreview();
    if (!preview || preview.proposals.length === 0 || learnLoading() !== null) {
      return;
    }
    learnController?.abort();
    const controller = new AbortController();
    learnController = controller;
    const seq = ++learnSeq;
    setLearnLoading("apply");
    setLearnError(null);
    setLearnMonarchAuthError(null);
    setLearnUnavailable(null);

    const req: LearnRequest = {
      days: preview.days,
      include_multi_item: preview.include_multi_item,
      dry_run: false,
    };
    if (preview.provider) {
      req.provider = preview.provider;
    }

    try {
      const res = await runLearn(req, { signal: controller.signal });
      if (disposed || seq !== learnSeq) {
        return;
      }
      setLearnPreview(null);
      setLearnApplied(res);
      setLearnApplyMaybePartial(false);
      cacheDirty = true;
      if (activeTab() === "explorer") {
        void fetchCache(appliedQuery(), appliedLimit());
      }
      markSuggestionsDirty();
    } catch (err) {
      if (disposed || seq !== learnSeq || isAbortError(err)) {
        return;
      }
      if (isUnauthorizedError(err)) {
        setAuthError(err);
        return;
      }
      if (err instanceof ApiError && err.status === 502 && err.code === ErrCodeMonarchAuthFailed) {
        setLearnMonarchAuthError(err.message);
        return;
      }
      if (err instanceof ApiError && err.status === 503) {
        setLearnUnavailable(err.message);
        return;
      }
      // Partial commits may already be saved on non-auth/non-503 apply failures.
      setLearnApplyMaybePartial(true);
      cacheDirty = true;
      if (activeTab() === "explorer") {
        void fetchCache(appliedQuery(), appliedLimit());
      }
      markSuggestionsDirty();
      setLearnError(formatErrorMessage(err));
    } finally {
      if (!disposed && seq === learnSeq) {
        setLearnLoading(null);
      }
    }
  }

  function handleSuggestSubmit(e: SubmitEvent) {
    e.preventDefault();
    const parsed = parseSuggestDrafts();
    if (!parsed.ok) {
      setSuggestError(parsed.error);
      return;
    }
    void fetchSuggestions(parsed.minHits, parsed.limit);
    void fetchActiveRules();
  }

  async function handleCopyYaml() {
    const snippet = yamlSnippet();
    if (!snippet) {
      return;
    }
    try {
      const clipboard = navigator.clipboard;
      if (!clipboard || typeof clipboard.writeText !== "function") {
        throw new Error("Clipboard API unavailable");
      }
      await clipboard.writeText(snippet);
      if (disposed) {
        return;
      }
      setCopyStatus({ ok: true, message: "Copied YAML snippet to clipboard." });
      setCopiedFeedback(true);
      clearCopyFeedbackTimer();
      copyResetTimer = setTimeout(() => {
        copyResetTimer = undefined;
        if (!disposed) {
          setCopiedFeedback(false);
        }
      }, COPY_FEEDBACK_MS);
    } catch {
      if (disposed) {
        return;
      }
      clearCopyFeedbackTimer();
      setCopiedFeedback(false);
      setCopyStatus({
        ok: false,
        message: "Could not copy automatically. Select the YAML snippet and copy it manually.",
      });
    }
  }

  return (
    <div class="cache-view">
      {authGuard()}

      <header class="page-masthead">
        <div class="page-masthead-copy">
          <p class="page-kicker">Ledger</p>
          <h2>Cache &amp; Rules</h2>
          <p class="page-subtitle">
            Inspect cached categorizations, learn overrides from Monarch, and generate deterministic
            rules for <code>config.yaml</code>.
          </p>
        </div>
      </header>

      <div class="tabs" role="tablist" aria-label="Cache tools">
        <For each={TABS}>
          {(tab, index) => (
            <button
              ref={(el) => {
                tabRefs.set(tab.id, el);
              }}
              id={`cache-tab-${tab.id}`}
              type="button"
              role="tab"
              class="tab"
              aria-selected={activeTab() === tab.id ? "true" : "false"}
              aria-controls={`cache-panel-${tab.id}`}
              tabindex={activeTab() === tab.id ? 0 : -1}
              onClick={() => selectTab(tab.id)}
              onKeyDown={(e) => handleTabKeyDown(e, index())}
            >
              {tab.label}
            </button>
          )}
        </For>
      </div>

      <Show when={activeTab() === "explorer"}>
        <section
          id="cache-panel-explorer"
          role="tabpanel"
          aria-labelledby="cache-tab-explorer"
          class="cache-panel"
        >
          <div class="cache-controls-panel">
            <form class="filter-bar" onSubmit={handleCacheSearch} novalidate>
              <div class="field cache-field-grow">
                <label for="cache-search-input">Search</label>
                <div class="search-input-wrap">
                  <input
                    id="cache-search-input"
                    type="search"
                    class="input"
                    data-shortcut-search=""
                    placeholder="Filter by item name or key"
                    value={searchDraft()}
                    onInput={(e) => setSearchDraft(e.currentTarget.value)}
                  />
                  <kbd class="kbd-hint kbd-inline" title="Press / to focus search">
                    /
                  </kbd>
                </div>
              </div>
              <div class="field">
                <label for="cache-source-select">Source</label>
                <select
                  id="cache-source-select"
                  class="select"
                  value={sourceFilter()}
                  onChange={(e) =>
                    handleExplorerFilterChange(e.currentTarget.value, needsReviewOnly())
                  }
                >
                  <For each={SOURCE_OPTIONS}>
                    {(opt) => <option value={opt.value}>{opt.label}</option>}
                  </For>
                </select>
              </div>
              <label class="cache-checkbox" for="cache-needs-review-checkbox">
                <input
                  id="cache-needs-review-checkbox"
                  type="checkbox"
                  checked={needsReviewOnly()}
                  onChange={(e) =>
                    handleExplorerFilterChange(sourceFilter(), e.currentTarget.checked)
                  }
                />
                Needs review only
              </label>
              <div class="field cache-field-narrow">
                <label for="cache-limit-input">Limit</label>
                <input
                  id="cache-limit-input"
                  type="number"
                  class="input tabular"
                  min={1}
                  max={MAX_CACHE_LIMIT}
                  value={limitDraft()}
                  onInput={(e) => setLimitDraft(e.currentTarget.value)}
                />
              </div>
              <button type="submit" class="btn-primary" disabled={cacheLoading()}>
                {cacheLoading() ? "Loading…" : "Search"}
              </button>
            </form>

            <div class="cache-toolbar">
              <form class="cache-pattern-form" onSubmit={handleRequestPatternDelete} novalidate>
                <div class="field cache-field-grow">
                  <label for="cache-pattern-input">Delete by pattern</label>
                  <input
                    id="cache-pattern-input"
                    type="text"
                    class="input"
                    placeholder="Substring match (literal, case-insensitive)"
                    disabled={bulkBusy()}
                    value={patternDraft()}
                    onInput={(e) => {
                      setPatternDraft(e.currentTarget.value);
                      if (confirmMode().kind === "pattern") {
                        setConfirmMode({ kind: "none" });
                      }
                    }}
                  />
                </div>
                <button
                  type="submit"
                  class="btn-secondary"
                  disabled={
                    bulkBusy() ||
                    deletingKey() !== null ||
                    savingKey() !== null ||
                    !patternDraft().trim()
                  }
                >
                  Delete by pattern
                </button>
              </form>
              <button
                type="button"
                class="btn-danger"
                disabled={bulkBusy() || deletingKey() !== null || savingKey() !== null}
                onClick={() => {
                  setCacheError(null);
                  setConfirmMode({ kind: "clear" });
                }}
              >
                Clear all
              </button>
            </div>
          </div>

          <Show when={confirmPattern()}>
            {(pattern) => (
              <section aria-label="Confirm pattern deletion" class="inline-confirm">
                <span>
                  Delete all cache entries containing <code>{pattern()}</code>?
                </span>
                <div class="cache-confirm-actions">
                  <button
                    type="button"
                    class="btn-danger"
                    disabled={bulkBusy() || savingKey() !== null}
                    onClick={() => void handleConfirmPatternDelete(pattern())}
                  >
                    {bulkBusy() ? "Deleting…" : "Confirm delete pattern"}
                  </button>
                  <button
                    type="button"
                    class="btn-secondary"
                    disabled={bulkBusy()}
                    onClick={() => setConfirmMode({ kind: "none" })}
                  >
                    Cancel
                  </button>
                </div>
              </section>
            )}
          </Show>

          <Show when={confirmMode().kind === "clear"}>
            <section aria-label="Confirm clearing cache" class="inline-confirm">
              <span>Clear every cached item-to-category mapping? This cannot be undone.</span>
              <div class="cache-confirm-actions">
                <button
                  type="button"
                  class="btn-danger"
                  disabled={bulkBusy() || savingKey() !== null}
                  onClick={() => void handleConfirmClearAll()}
                >
                  {bulkBusy() ? "Clearing…" : "Confirm clear all"}
                </button>
                <button
                  type="button"
                  class="btn-secondary"
                  disabled={bulkBusy()}
                  onClick={() => setConfirmMode({ kind: "none" })}
                >
                  Cancel
                </button>
              </div>
            </section>
          </Show>

          <Show when={cacheNotice()}>
            {(msg) => (
              <p role="status" class={cacheNoticeOk() ? "cache-status-ok" : "notice-banner"}>
                {msg()}
              </p>
            )}
          </Show>

          <Show when={cacheUnavailable()}>
            {(msg) => (
              <p role="status" class="notice-banner">
                Cache unavailable: {msg()}
              </p>
            )}
          </Show>

          <Show when={cacheError()}>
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
                  class="btn-secondary cache-btn-compact"
                  disabled={categoriesLoading()}
                  onClick={() => void ensureEligibleCategories()}
                >
                  Retry categories
                </button>
              </div>
            )}
          </Show>

          <Show when={cacheLoading() && !cacheData()}>
            <LoadingSkeleton label="Loading cache entries…" rows={4} />
          </Show>

          <Show when={cacheData()}>
            {(data) => (
              <>
                <div class="cache-count-bar">
                  <span class="tabular">
                    {data().count} {data().count === 1 ? "entry" : "entries"}
                    <Show when={data().query}>
                      {(q) => (
                        <>
                          {" "}
                          matching <code>{q()}</code>
                        </>
                      )}
                    </Show>
                  </span>
                </div>
                <Show
                  when={data().entries.length > 0}
                  fallback={
                    <EmptyLedgerState variant="search" compact message="No cached entries found." />
                  }
                >
                  <ScrollRegion label="Cached item categories table">
                    <table class="runs-table cache-explorer-table">
                      <thead>
                        <tr>
                          <th scope="col">Key / Item</th>
                          <th scope="col">Category</th>
                          <th scope="col">Source</th>
                          <th scope="col" class="num">
                            Confidence
                          </th>
                          <th scope="col">Review</th>
                          <th scope="col" class="num">
                            Hits
                          </th>
                          <th scope="col">Model</th>
                          <th scope="col">Actions</th>
                        </tr>
                      </thead>
                      <tbody>
                        <For each={data().entries}>
                          {(entry) => {
                            const isEditing = createMemo(() => editingKey() === entry.cache_key);
                            const isSaving = createMemo(() => savingKey() === entry.cache_key);
                            const isDeleting = createMemo(() => deletingKey() === entry.cache_key);
                            return (
                              <tr>
                                <td>
                                  <div class="cache-item-cell">
                                    <span class="cache-item-name">{entry.item_name}</span>
                                    <code class="cache-key-code">{entry.cache_key}</code>
                                  </div>
                                </td>
                                <td>
                                  <Show
                                    when={isEditing()}
                                    fallback={entry.category_name || entry.category_id || "—"}
                                  >
                                    <Show
                                      when={!categoriesLoading()}
                                      fallback={<span class="meta-label">Loading categories…</span>}
                                    >
                                      <Show
                                        when={(eligibleCategories()?.length ?? 0) > 0}
                                        fallback={
                                          <span class="meta-label">Categories unavailable</span>
                                        }
                                      >
                                        <select
                                          class="select cache-edit-select"
                                          aria-label={`Category for ${entry.cache_key}`}
                                          value={editCategoryId()}
                                          disabled={isSaving()}
                                          onChange={(e) => setEditCategoryId(e.currentTarget.value)}
                                        >
                                          <option value="">Select category…</option>
                                          <For each={eligibleCategories() ?? []}>
                                            {(cat) => <option value={cat.id}>{cat.name}</option>}
                                          </For>
                                        </select>
                                      </Show>
                                    </Show>
                                  </Show>
                                </td>
                                <td>
                                  <StatusBadge
                                    tone={badgeClassToTone(sourceBadgeClass(entry))}
                                    variant="inline"
                                    class="cache-source-badge"
                                  >
                                    {entry.source}
                                  </StatusBadge>
                                </td>
                                <td class="num tabular">
                                  <ConfidencePill
                                    value={entry.confidence}
                                    needsReview={entry.needs_review}
                                    format="decimal"
                                  />
                                </td>
                                <td>
                                  <Show
                                    when={entry.needs_review}
                                    fallback={
                                      <StatusBadge tone="muted" variant="inline">
                                        OK
                                      </StatusBadge>
                                    }
                                  >
                                    <StatusBadge tone="warn" variant="pill">
                                      Needs review
                                    </StatusBadge>
                                  </Show>
                                </td>
                                <td class="num tabular">{entry.hit_count}</td>
                                <td class="cache-model-cell">{entry.model || "—"}</td>
                                <td class="cache-actions-cell">
                                  <div
                                    class={[
                                      "cache-row-actions",
                                      { "cache-row-actions-editing": isEditing() },
                                    ]}
                                  >
                                    <Show
                                      when={isEditing()}
                                      fallback={
                                        <>
                                          <button
                                            type="button"
                                            class="btn-secondary cache-btn-compact"
                                            aria-label={`Edit ${entry.cache_key}`}
                                            disabled={rowActionsDisabled()}
                                            onClick={() => handleStartEdit(entry)}
                                          >
                                            Edit
                                          </button>
                                          <button
                                            type="button"
                                            class="btn-danger cache-btn-compact"
                                            aria-label={`Delete ${entry.cache_key}`}
                                            disabled={rowActionsDisabled()}
                                            onClick={() => void handleDeleteKey(entry.cache_key)}
                                          >
                                            {isDeleting() ? "Deleting…" : "Delete"}
                                          </button>
                                        </>
                                      }
                                    >
                                      <button
                                        type="button"
                                        class="btn-primary cache-btn-compact"
                                        aria-label={`Save ${entry.cache_key}`}
                                        disabled={
                                          savingKey() !== null ||
                                          categoriesLoading() ||
                                          !editCategoryId().trim() ||
                                          !eligibleCategoryMap().has(editCategoryId().trim())
                                        }
                                        onClick={() => void handleSaveOverride(entry)}
                                      >
                                        {isSaving() ? "Saving…" : "Save"}
                                      </button>
                                      <button
                                        type="button"
                                        class="btn-secondary cache-btn-compact"
                                        disabled={isSaving()}
                                        onClick={() => setEditingKey(null)}
                                      >
                                        Cancel
                                      </button>
                                    </Show>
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
      </Show>

      <Show when={activeTab() === "learn"}>
        <section
          id="cache-panel-learn"
          role="tabpanel"
          aria-labelledby="cache-tab-learn"
          class="cache-panel"
        >
          <p class="cache-subtitle">
            Scan recent Monarch transactions for manual category changes. Preview first, then apply
            approved proposals to the cache.
          </p>

          <form class="filter-bar" onSubmit={handleLearnPreview} novalidate>
            <div class="field cache-field-narrow">
              <label for="learn-days-input">Days</label>
              <input
                id="learn-days-input"
                type="number"
                class="input tabular"
                min={1}
                max={MAX_LEARN_DAYS}
                disabled={learnLoading() === "apply"}
                value={learnDaysDraft()}
                onInput={(e) => {
                  if (learnLoading() === "apply") {
                    e.currentTarget.value = learnDaysDraft();
                    return;
                  }
                  setLearnDaysDraft(e.currentTarget.value);
                  invalidateLearnState();
                }}
              />
            </div>
            <div class="field">
              <label for="learn-provider-select">Provider</label>
              <select
                id="learn-provider-select"
                class="select"
                disabled={learnLoading() === "apply"}
                value={learnProvider()}
                onChange={(e) => {
                  if (learnLoading() === "apply") {
                    e.currentTarget.value = learnProvider();
                    return;
                  }
                  setLearnProvider(e.currentTarget.value);
                  invalidateLearnState();
                }}
              >
                <For each={PROVIDERS}>
                  {(opt) => <option value={opt.value}>{opt.label}</option>}
                </For>
              </select>
            </div>
            <label class="cache-checkbox" for="learn-multi-item-checkbox">
              <input
                id="learn-multi-item-checkbox"
                type="checkbox"
                disabled={learnLoading() === "apply"}
                checked={learnIncludeMulti()}
                onChange={(e) => {
                  if (learnLoading() === "apply") {
                    e.currentTarget.checked = learnIncludeMulti();
                    return;
                  }
                  setLearnIncludeMulti(e.currentTarget.checked);
                  invalidateLearnState();
                }}
              />
              Include multi-item orders
            </label>
            <div class="cache-actions-row">
              <button type="submit" class="btn-primary" disabled={learnLoading() !== null}>
                {learnLoading() === "preview" ? "Previewing…" : "Step 1: Preview"}
              </button>
              <button
                type="button"
                class="btn-secondary"
                disabled={!canApplyLearn()}
                onClick={() => void handleLearnApply()}
              >
                {learnLoading() === "apply" ? "Applying…" : "Step 2: Apply to Cache"}
              </button>
            </div>
          </form>

          <Show when={learnMonarchAuthError()}>
            {(msg) => (
              <p role="alert" class="error-banner">
                Monarch authentication failed: {msg()} Your local API token was kept; reconnect
                Monarch and try again.
              </p>
            )}
          </Show>

          <Show when={learnUnavailable()}>
            {(msg) => (
              <p role="status" class="notice-banner">
                Learn unavailable: {msg()}
              </p>
            )}
          </Show>

          <Show when={learnError()}>
            {(msg) => (
              <p role="alert" class="error-banner">
                {msg()}
              </p>
            )}
          </Show>

          <Show
            when={activeLearnResult()}
            fallback={
              <p class="empty-state">
                Run Step 1: Preview to inspect proposed updates before writing to the cache.
              </p>
            }
          >
            {(result) => (
              <div class="cache-panel">
                <p role="status" class={result().dry_run ? "notice-banner" : "cache-status-ok"}>
                  {result().dry_run
                    ? learnApplyMaybePartial()
                      ? `Preview for the last ${result().days} days${result().provider ? ` (${result().provider})` : ""}. The previous apply failed; partial cache updates may already have been written. Retry Step 2 or re-run Step 1 to refresh.`
                      : `Preview ready for the last ${result().days} days${result().provider ? ` (${result().provider})` : ""}. No cache changes written yet.`
                    : `Applied ${result().summary.applied} proposal(s) to the cache (${result().summary.preserved} preserved).`}
                </p>

                <dl class="counts-grid">
                  <div class="count-item">
                    <dt>Scanned</dt>
                    <dd class="count-value">{result().summary.records_scanned}</dd>
                  </div>
                  <div class="count-item">
                    <dt>Proposals</dt>
                    <dd class="count-value">{result().summary.proposals}</dd>
                  </div>
                  <div class="count-item">
                    <dt>Skipped</dt>
                    <dd class={["count-value", { "count-warn": result().summary.skipped > 0 }]}>
                      {result().summary.skipped}
                    </dd>
                  </div>
                  <Show when={!result().dry_run}>
                    <div class="count-item">
                      <dt>Applied</dt>
                      <dd class="count-value">{result().summary.applied}</dd>
                    </div>
                    <div class="count-item">
                      <dt>Preserved</dt>
                      <dd class="count-value">{result().summary.preserved}</dd>
                    </div>
                  </Show>
                </dl>

                <div class="cache-learn-section">
                  <h3>Proposals</h3>
                  <Show
                    when={result().proposals.length > 0}
                    fallback={<p class="empty-state">No category updates proposed.</p>}
                  >
                    <ScrollRegion label="Learn proposals table">
                      <table class="runs-table">
                        <thead>
                          <tr>
                            <th scope="col">Item</th>
                            <th scope="col">Category change</th>
                            <th scope="col">Provider</th>
                            <th scope="col">Order</th>
                            <th scope="col">Processed</th>
                          </tr>
                        </thead>
                        <tbody>
                          <For each={result().proposals}>
                            {(proposal) => (
                              <tr>
                                <td>
                                  <div class="cache-item-cell">
                                    <span class="cache-item-name">{proposal.item_name}</span>
                                    <code class="cache-key-code">{proposal.cache_key}</code>
                                  </div>
                                </td>
                                <td>
                                  <span>
                                    {proposal.old_category_name ||
                                      proposal.old_category_id ||
                                      "(uncached)"}
                                  </span>
                                  <span class="cache-arrow" aria-hidden="true">
                                    →
                                  </span>
                                  <strong>
                                    {proposal.new_category_name || proposal.new_category_id || "—"}
                                  </strong>
                                </td>
                                <td>{proposal.provider}</td>
                                <td class="cache-mono">{proposal.order_id}</td>
                                <td class="tabular">
                                  {proposal.processed_at
                                    ? formatTimestamp(proposal.processed_at)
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

                <div class="cache-learn-section">
                  <h3>Skips</h3>
                  <Show when={skipCountEntries().length > 0}>
                    <div class="cache-skip-badges">
                      <For each={skipCountEntries()}>
                        {([reason, count]) => (
                          <StatusBadge tone="muted" class="tabular">
                            {reason}: {count}
                          </StatusBadge>
                        )}
                      </For>
                    </div>
                  </Show>
                  <Show
                    when={result().skips.length > 0}
                    fallback={<p class="empty-state">No skipped records.</p>}
                  >
                    <ScrollRegion label="Learn skips table">
                      <table class="runs-table">
                        <thead>
                          <tr>
                            <th scope="col">Order</th>
                            <th scope="col">Provider</th>
                            <th scope="col">Item</th>
                            <th scope="col">Reason</th>
                            <th scope="col">Detail</th>
                          </tr>
                        </thead>
                        <tbody>
                          <For each={result().skips}>
                            {(skip) => (
                              <tr>
                                <td class="cache-mono">{skip.order_id}</td>
                                <td>{skip.provider || "—"}</td>
                                <td>{skip.item_name || "—"}</td>
                                <td>
                                  <StatusBadge tone="warn">{skip.reason}</StatusBadge>
                                </td>
                                <td>{skip.detail || "—"}</td>
                              </tr>
                            )}
                          </For>
                        </tbody>
                      </table>
                    </ScrollRegion>
                  </Show>
                </div>
              </div>
            )}
          </Show>
        </section>
      </Show>

      <Show when={activeTab() === "rules"}>
        <section
          id="cache-panel-rules"
          role="tabpanel"
          aria-labelledby="cache-tab-rules"
          class="cache-panel"
        >
          <form class="filter-bar" onSubmit={handleSuggestSubmit} novalidate>
            <div class="field cache-field-narrow">
              <label for="rules-min-hits-input">Min hits</label>
              <input
                id="rules-min-hits-input"
                type="number"
                class="input tabular"
                min={1}
                value={minHitsDraft()}
                onInput={(e) => setMinHitsDraft(e.currentTarget.value)}
              />
            </div>
            <div class="field cache-field-narrow">
              <label for="rules-limit-input">Limit</label>
              <input
                id="rules-limit-input"
                type="number"
                class="input tabular"
                min={1}
                max={MAX_SUGGEST_LIMIT}
                value={suggestLimitDraft()}
                onInput={(e) => setSuggestLimitDraft(e.currentTarget.value)}
              />
            </div>
            <button type="submit" class="btn-primary" disabled={suggestLoading()}>
              {suggestLoading() ? "Loading…" : "Refresh suggestions"}
            </button>
          </form>

          <Show when={acceptNotice()}>
            {(notice) => (
              <p role="status" class={notice().ok ? "cache-status-ok" : "notice-banner"}>
                {notice().message}
              </p>
            )}
          </Show>

          <Show when={acceptError()}>
            {(msg) => (
              <p role="alert" class="error-banner">
                {msg()}
              </p>
            )}
          </Show>

          <Show when={suggestUnavailable()}>
            {(msg) => (
              <p role="status" class="notice-banner">
                Rule suggestions unavailable: {msg()}
              </p>
            )}
          </Show>

          <Show when={suggestError()}>
            {(msg) => (
              <p role="alert" class="error-banner">
                {msg()}
              </p>
            )}
          </Show>

          <Show when={suggestLoading() && !suggestData()}>
            <LoadingSkeleton label="Loading rule suggestions…" rows={4} />
          </Show>

          <Show when={suggestData()}>
            {(data) => (
              <Show
                when={data().suggestions.length > 0}
                fallback={
                  <EmptyLedgerState
                    variant="search"
                    compact
                    message="No new rule suggestions found from user or learned cache entries."
                  />
                }
              >
                <ScrollRegion label="Suggested rules table">
                  <table class="runs-table">
                    <thead>
                      <tr>
                        <th scope="col">Type</th>
                        <th scope="col">Pattern</th>
                        <th scope="col">Category</th>
                        <th scope="col" class="num">
                          Hits
                        </th>
                        <th scope="col" class="num">
                          Matches
                        </th>
                        <th scope="col">Sources</th>
                        <th scope="col">Examples</th>
                        <th scope="col">Action</th>
                      </tr>
                    </thead>
                    <tbody>
                      <For each={data().suggestions}>
                        {(rule) => {
                          const rowKey = suggestionRowKey(rule);
                          const patternLabel = rule.contains ?? rule.exact ?? "";
                          const isAccepting = () => acceptingRuleKey() === rowKey;
                          return (
                            <tr>
                              <td>
                                <StatusBadge tone={rule.contains ? "muted" : "ok"}>
                                  {rule.contains ? "contains" : "exact"}
                                </StatusBadge>
                              </td>
                              <td>
                                <code class="cache-mono">{patternLabel}</code>
                              </td>
                              <td>{rule.category}</td>
                              <td class="num tabular">{rule.total_hits}</td>
                              <td class="num tabular">{rule.match_count}</td>
                              <td>{rule.sources.join(", ") || "—"}</td>
                              <td>{formatExamplesCell(rule.examples)}</td>
                              <td class="cache-actions-cell">
                                <button
                                  type="button"
                                  class="btn-secondary cache-btn-compact"
                                  disabled={
                                    acceptingRuleKey() !== null || rulesForbidden() !== null
                                  }
                                  aria-label={`Accept rule ${patternLabel}`}
                                  onClick={() => void handleAcceptRule(rule)}
                                >
                                  {isAccepting() ? "Adding…" : "Accept rule"}
                                </button>
                              </td>
                            </tr>
                          );
                        }}
                      </For>
                    </tbody>
                  </table>
                </ScrollRegion>
              </Show>
            )}
          </Show>

          <div class="card cache-rules-card">
            <div class="cache-rules-head">
              <h3>Active rules</h3>
              <Show when={rulesData()}>
                {(data) => (
                  <div class="cache-rules-counts">
                    <StatusBadge tone="muted" class="tabular">
                      Total: {data().counts.total}
                    </StatusBadge>
                    <StatusBadge tone="ok" class="tabular">
                      Exact: {data().counts.exact}
                    </StatusBadge>
                    <StatusBadge tone="muted" class="tabular">
                      Contains: {data().counts.contains}
                    </StatusBadge>
                    <StatusBadge tone="warn" class="tabular">
                      Regex: {data().counts.regex}
                    </StatusBadge>
                  </div>
                )}
              </Show>
            </div>

            <Show when={rulesForbidden()}>
              {(msg) => (
                <p role="status" class="notice-banner">
                  {msg()}
                </p>
              )}
            </Show>

            <Show when={rulesUnavailable()}>
              {(msg) => (
                <p role="status" class="notice-banner">
                  Active rules unavailable: {msg()}
                </p>
              )}
            </Show>

            <Show when={rulesError()}>
              {(msg) => (
                <p role="alert" class="error-banner">
                  {msg()}
                </p>
              )}
            </Show>

            <Show when={rulesLoading() && !rulesData()}>
              <LoadingSkeleton label="Loading active rules…" rows={3} />
            </Show>

            <Show when={rulesData()}>
              {(data) => (
                <>
                  <Show when={!data().valid}>
                    <p role="alert" class="error-banner">
                      Invalid categorization rules in <code>config.yaml</code>:{" "}
                      {data().error || "check rule syntax"}
                    </p>
                  </Show>
                  <Show
                    when={data().rules.length > 0}
                    fallback={
                      <p class="empty-state">
                        No categorization rules configured in <code>config.yaml</code> yet.
                      </p>
                    }
                  >
                    <ScrollRegion label="Active categorization rules table">
                      <table class="runs-table">
                        <thead>
                          <tr>
                            <th scope="col" class="num">
                              #
                            </th>
                            <th scope="col">Type</th>
                            <th scope="col">Pattern</th>
                            <th scope="col">Provider</th>
                            <th scope="col">Category</th>
                          </tr>
                        </thead>
                        <tbody>
                          <For each={data().rules}>
                            {(rule) => (
                              <tr>
                                <td class="num tabular">{rule.index}</td>
                                <td>
                                  <StatusBadge tone={ruleMatchTone(rule.match_type)}>
                                    {rule.match_type || "invalid"}
                                  </StatusBadge>
                                </td>
                                <td>
                                  <code class="cache-mono">{rule.pattern || "—"}</code>
                                </td>
                                <td>{rule.provider || "All"}</td>
                                <td>{rule.category || "—"}</td>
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

          <Show when={(suggestData()?.suggestions.length ?? 0) > 0}>
            <div class="card cache-yaml-card">
              <div class="cache-yaml-head">
                <h3>
                  <code>config.yaml</code> snippet
                </h3>
                <button
                  type="button"
                  class={[
                    "btn-secondary",
                    "cache-copy-btn",
                    { "cache-copy-btn-copied": copiedFeedback() },
                  ]}
                  aria-label="Copy YAML"
                  onClick={() => void handleCopyYaml()}
                >
                  <Show when={copiedFeedback()} fallback="Copy YAML">
                    <StatusIcon tone="ok" class="cache-copy-icon" />
                    <span>Copied!</span>
                  </Show>
                </button>
              </div>
              <Show when={copyStatus()}>
                {(status) => (
                  <p role="status" class={status().ok ? "cache-status-ok" : "notice-banner"}>
                    {status().message}
                  </p>
                )}
              </Show>
              <ScrollRegion as="pre" class="cache-yaml-pre" label="Suggested config.yaml rules">
                <code>{yamlSnippet()}</code>
              </ScrollRegion>
            </div>
          </Show>
        </section>
      </Show>
    </div>
  );
}
