import { deleteJSON, getJSON, postJSON, putJSON } from "../../api";
import type {
  AcceptRuleRequest,
  AcceptRuleResponse,
  CacheClearResponse,
  CacheDeleteResponse,
  CacheListResponse,
  CacheSuggestRulesResponse,
  CacheUpsertRequest,
  CacheUpsertResponse,
  CategoryListResponse,
  LearnRequest,
  LearnResponse,
  RulesListResponse,
} from "../../types.generated";

export interface CacheListParams {
  q?: string;
  source?: string;
  needs_review?: boolean;
  limit?: number;
}

export interface SuggestRulesParams {
  min_hits?: number;
  limit?: number;
}

export function listCache(
  params: CacheListParams = {},
  signal?: AbortSignal,
): Promise<CacheListResponse> {
  const search = new URLSearchParams();
  const query = params.q?.trim();
  if (query) {
    search.set("q", query);
  }
  const source = params.source?.trim();
  if (source) {
    search.set("source", source);
  }
  if (params.needs_review !== undefined) {
    search.set("needs_review", String(params.needs_review));
  }
  if (params.limit !== undefined) {
    search.set("limit", String(params.limit));
  }
  const qs = search.toString();
  const path = qs ? `/api/cache?${qs}` : "/api/cache";
  return getJSON<CacheListResponse>(path, signal ? { signal } : undefined);
}

export function upsertCacheOverride(
  req: CacheUpsertRequest,
  opts?: { signal?: AbortSignal },
): Promise<CacheUpsertResponse> {
  return putJSON<CacheUpsertResponse>("/api/cache", req, opts);
}

export function listEligibleCategories(signal?: AbortSignal): Promise<CategoryListResponse> {
  return getJSON<CategoryListResponse>(
    "/api/categories?eligible=true",
    signal ? { signal } : undefined,
  );
}

export function deleteCacheKey(key: string): Promise<CacheDeleteResponse> {
  return deleteJSON<CacheDeleteResponse>(`/api/cache?key=${encodeURIComponent(key)}`);
}

export function deleteCachePattern(pattern: string): Promise<CacheDeleteResponse> {
  return deleteJSON<CacheDeleteResponse>(`/api/cache?pattern=${encodeURIComponent(pattern)}`);
}

export function clearCache(): Promise<CacheClearResponse> {
  return postJSON<CacheClearResponse>("/api/cache/clear", {});
}

export function suggestRules(
  params: SuggestRulesParams = {},
  signal?: AbortSignal,
): Promise<CacheSuggestRulesResponse> {
  const search = new URLSearchParams();
  if (params.min_hits !== undefined) {
    search.set("min_hits", String(params.min_hits));
  }
  if (params.limit !== undefined) {
    search.set("limit", String(params.limit));
  }
  const qs = search.toString();
  const path = qs ? `/api/cache/suggest-rules?${qs}` : "/api/cache/suggest-rules";
  return getJSON<CacheSuggestRulesResponse>(path, signal ? { signal } : undefined);
}

export function runLearn(
  req: LearnRequest,
  opts?: { signal?: AbortSignal },
): Promise<LearnResponse> {
  return postJSON<LearnResponse>("/api/learn", req, opts);
}

export function listRules(signal?: AbortSignal): Promise<RulesListResponse> {
  return getJSON<RulesListResponse>("/api/rules", signal ? { signal } : undefined);
}

export function acceptRule(
  req: AcceptRuleRequest,
  opts?: { signal?: AbortSignal },
): Promise<AcceptRuleResponse> {
  return postJSON<AcceptRuleResponse>("/api/rules", req, opts);
}
