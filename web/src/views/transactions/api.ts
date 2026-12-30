import { getJSON } from "../../api";
import type {
  CategoryListResponse,
  TransactionDetailResponse,
  TransactionListResponse,
} from "../../types.generated";

export interface ListTransactionsParams {
  search?: string;
  days_back?: number;
  pending?: boolean;
  limit?: number;
  offset?: number;
}

export function listTransactions(
  params: ListTransactionsParams = {},
): Promise<TransactionListResponse> {
  const qs = new URLSearchParams();
  if (params.search !== undefined && params.search.trim() !== "") {
    qs.set("search", params.search.trim());
  }
  if (params.days_back !== undefined) {
    qs.set("days_back", String(params.days_back));
  }
  if (params.pending) {
    qs.set("pending", "true");
  }
  if (params.limit !== undefined) {
    qs.set("limit", String(params.limit));
  }
  if (params.offset !== undefined) {
    qs.set("offset", String(params.offset));
  }
  const query = qs.toString();
  return getJSON<TransactionListResponse>(
    query ? `/api/transactions?${query}` : "/api/transactions",
  );
}

export function getTransaction(
  id: string,
  signal?: AbortSignal,
): Promise<TransactionDetailResponse> {
  return getJSON<TransactionDetailResponse>(
    `/api/transactions/${encodeURIComponent(id)}`,
    signal ? { signal } : undefined,
  );
}

export function listCategories(opts?: {
  includeDisabled?: boolean;
}): Promise<CategoryListResponse> {
  const path = opts?.includeDisabled ? "/api/categories?include_disabled=true" : "/api/categories";
  return getJSON<CategoryListResponse>(path);
}
