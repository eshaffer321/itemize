import { deleteJSON, getJSON, postJSON } from "../../api";
import type {
  CacheClearResponse,
  CacheDeleteResponse,
  CacheListResponse,
  CacheSuggestRulesResponse,
  LearnRequest,
  LearnResponse,
} from "../../types.generated";

export interface CacheListParams {
  q?: string;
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
  if (params.limit !== undefined) {
    search.set("limit", String(params.limit));
  }
  const qs = search.toString();
  const path = qs ? `/api/cache?${qs}` : "/api/cache";
  return getJSON<CacheListResponse>(path, signal ? { signal } : undefined);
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
