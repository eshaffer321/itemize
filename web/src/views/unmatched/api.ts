import { getJSON, postJSON } from "../../api";
import type {
  ClearUnmatchedRequest,
  ClearUnmatchedResponse,
  DismissUnmatchedRequest,
  DismissUnmatchedResponse,
  UnmatchedListResponse,
} from "../../types.generated";

export type UnmatchedStateFilter = "open" | "dismissed" | "resolved" | "all";

export interface ListUnmatchedParams {
  state?: UnmatchedStateFilter;
  provider?: string;
  stale?: boolean;
  all?: boolean;
  limit?: number;
}

export function listUnmatched(
  params: ListUnmatchedParams = {},
  signal?: AbortSignal,
): Promise<UnmatchedListResponse> {
  const search = new URLSearchParams();
  if (params.state) {
    search.set("state", params.state);
  }
  const provider = params.provider?.trim();
  if (provider) {
    search.set("provider", provider);
  }
  if (params.stale) {
    search.set("stale", "true");
  }
  if (params.all) {
    search.set("all", "true");
  }
  if (params.limit !== undefined) {
    search.set("limit", String(params.limit));
  }
  const query = search.toString();
  const path = query ? `/api/unmatched?${query}` : "/api/unmatched";
  return getJSON<UnmatchedListResponse>(path, signal ? { signal } : undefined);
}

export function dismissUnmatched(
  orderId: string,
  reason?: string,
): Promise<DismissUnmatchedResponse> {
  const trimmed = reason?.trim();
  const body: DismissUnmatchedRequest = trimmed ? { reason: trimmed } : {};
  return postJSON<DismissUnmatchedResponse>(
    `/api/unmatched/${encodeURIComponent(orderId)}/dismiss`,
    body,
  );
}

export function clearUnmatched(req: ClearUnmatchedRequest = {}): Promise<ClearUnmatchedResponse> {
  const body: ClearUnmatchedRequest = {};
  if (req.older_than_days !== undefined) {
    body.older_than_days = req.older_than_days;
  }
  const provider = req.provider?.trim();
  if (provider) {
    body.provider = provider;
  }
  const reason = req.reason?.trim();
  if (reason) {
    body.reason = reason;
  }
  return postJSON<ClearUnmatchedResponse>("/api/unmatched/clear", body);
}
