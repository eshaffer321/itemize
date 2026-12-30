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
