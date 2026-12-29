import { getJSON, postJSON } from "../../api";
import type {
  ItemSearchResponse,
  LedgerListResponse,
  OrderDetailResponse,
  OrderListResponse,
  StatsResponse,
  UndoPlanResponse,
  UndoResponse,
  UndoSnapshotsResponse,
} from "../../types.generated";

export type OrderSortField = "processed_at" | "date" | "total";

export interface ListOrdersParams {
  provider?: string;
  status?: string;
  search?: string;
  run_id?: number;
  needs_review?: boolean;
  days_back?: number;
  limit?: number;
  offset?: number;
  order_by?: OrderSortField;
  order_desc?: boolean;
}

export function listOrders(params: ListOrdersParams = {}): Promise<OrderListResponse> {
  const qs = new URLSearchParams();
  const provider = params.provider?.trim();
  const status = params.status?.trim();
  const search = params.search?.trim();
  if (provider) {
    qs.set("provider", provider);
  }
  if (status) {
    qs.set("status", status);
  }
  if (search) {
    qs.set("search", search);
  }
  if (params.run_id !== undefined && params.run_id > 0) {
    qs.set("run_id", String(params.run_id));
  }
  if (params.needs_review !== undefined) {
    qs.set("needs_review", String(params.needs_review));
  }
  if (params.days_back !== undefined && params.days_back > 0) {
    qs.set("days_back", String(params.days_back));
  }
  if (params.limit !== undefined) {
    qs.set("limit", String(params.limit));
  }
  if (params.offset !== undefined && params.offset >= 0) {
    qs.set("offset", String(params.offset));
  }
  if (params.order_by) {
    qs.set("order_by", params.order_by);
  }
  if (params.order_desc !== undefined) {
    qs.set("order_desc", String(params.order_desc));
  }
  const query = qs.toString();
  return getJSON<OrderListResponse>(query ? `/api/orders?${query}` : "/api/orders");
}

export function getOrder(id: string): Promise<OrderDetailResponse> {
  return getJSON<OrderDetailResponse>(`/api/orders/${encodeURIComponent(id)}`);
}

export function searchItems(q: string, limit?: number): Promise<ItemSearchResponse> {
  const qs = new URLSearchParams({ q: q.trim() });
  if (limit !== undefined) {
    qs.set("limit", String(limit));
  }
  return getJSON<ItemSearchResponse>(`/api/items/search?${qs.toString()}`);
}

export function getOrderLedgers(orderId: string): Promise<LedgerListResponse> {
  return getJSON<LedgerListResponse>(`/api/orders/${encodeURIComponent(orderId)}/ledgers`);
}

export function getUndoSnapshots(orderId: string): Promise<UndoSnapshotsResponse> {
  return getJSON<UndoSnapshotsResponse>(`/api/undo/snapshots/${encodeURIComponent(orderId)}`);
}

export function getUndoPlan(orderId: string): Promise<UndoPlanResponse> {
  return getJSON<UndoPlanResponse>(`/api/undo/plan?order_id=${encodeURIComponent(orderId)}`);
}

export function applyUndo(orderId: string, dryRun: boolean): Promise<UndoResponse> {
  return postJSON<UndoResponse>("/api/undo", {
    order_id: orderId,
    dry_run: dryRun,
  });
}

export function getStats(daysBack?: number): Promise<StatsResponse> {
  if (daysBack !== undefined) {
    return getJSON<StatsResponse>(`/api/stats?days_back=${encodeURIComponent(String(daysBack))}`);
  }
  return getJSON<StatsResponse>("/api/stats");
}

export function orderHref(orderId: string): string {
  return `/orders/${encodeURIComponent(orderId)}`;
}

export function ordersRunHref(runId: number): string {
  return `/orders?run_id=${encodeURIComponent(String(runId))}`;
}

export function ordersNeedsReviewHref(): string {
  return "/orders?needs_review=true";
}

export function orderStatusClass(status: string): string {
  switch (status.toLowerCase()) {
    case "success":
    case "completed":
      return "badge-ok";
    case "provisional":
    case "pending":
    case "running":
      return "badge-warn";
    case "failed":
    case "error":
      return "badge-fail";
    case "reverted":
    case "skipped":
    case "dry-run":
      return "badge-muted";
    default:
      return "badge-muted";
  }
}
