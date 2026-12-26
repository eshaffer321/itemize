const currencyFormatter = new Intl.NumberFormat("en-US", {
  style: "currency",
  currency: "USD",
});

export function formatDuration(ms: number): string {
  if (ms < 1) {
    return "<1 ms";
  }
  if (ms >= 1000) {
    return `${(ms / 1000).toFixed(2)} s`;
  }
  return `${ms} ms`;
}

export function formatTimestamp(raw: string): string {
  if (!raw) {
    return "—";
  }
  const date = new Date(raw);
  if (Number.isNaN(date.getTime())) {
    return raw;
  }
  return date
    .toISOString()
    .replace("T", " ")
    .replace(/\.\d+Z$/, " UTC")
    .replace("Z", " UTC");
}

export function formatCurrency(amount: number): string {
  if (!Number.isFinite(amount)) {
    return "—";
  }
  return currencyFormatter.format(Math.abs(amount) < 0.005 ? 0 : amount);
}
