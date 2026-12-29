const currencyFormatter = new Intl.NumberFormat("en-US", {
  style: "currency",
  currency: "USD",
});

const MAX_TIMESTAMP_CACHE = 512;
const MAX_CURRENCY_CACHE = 1024;
const timestampCache = new Map<string, string>();
const currencyCache = new Map<number, string>();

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
  const cached = timestampCache.get(raw);
  if (cached !== undefined) {
    return cached;
  }
  const date = new Date(raw);
  const formatted = Number.isNaN(date.getTime())
    ? raw
    : date
        .toISOString()
        .replace("T", " ")
        .replace(/\.\d+Z$/, " UTC")
        .replace("Z", " UTC");
  if (timestampCache.size >= MAX_TIMESTAMP_CACHE) {
    timestampCache.clear();
  }
  timestampCache.set(raw, formatted);
  return formatted;
}

export function formatCurrency(amount: number): string {
  if (!Number.isFinite(amount)) {
    return "—";
  }
  const normalized = Math.abs(amount) < 0.005 ? 0 : amount;
  const cached = currencyCache.get(normalized);
  if (cached !== undefined) {
    return cached;
  }
  const formatted = currencyFormatter.format(normalized);
  if (currencyCache.size >= MAX_CURRENCY_CACHE) {
    currencyCache.clear();
  }
  currencyCache.set(normalized, formatted);
  return formatted;
}
