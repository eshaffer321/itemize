import { describe, expect, it } from "vitest";
import { formatCurrency, formatDuration, formatTimestamp } from "./format";

describe("format helpers", () => {
  it("formats durations across sub-millisecond, millisecond, and second ranges", () => {
    expect(formatDuration(0)).toBe("<1 ms");
    expect(formatDuration(0.4)).toBe("<1 ms");
    expect(formatDuration(14)).toBe("14 ms");
    expect(formatDuration(1250)).toBe("1.25 s");
  });

  it("formats timestamps to UTC and preserves empty/invalid fallbacks across cached calls", () => {
    expect(formatTimestamp("")).toBe("—");
    expect(formatTimestamp("not-a-date")).toBe("not-a-date");
    expect(formatTimestamp("not-a-date")).toBe("not-a-date");
    expect(formatTimestamp("2026-12-24T12:00:08Z")).toBe("2026-12-24 12:00:08 UTC");
    expect(formatTimestamp("2026-12-24T12:00:08Z")).toBe("2026-12-24 12:00:08 UTC");
    expect(formatTimestamp("2026-12-24T12:00:08.123Z")).toBe("2026-12-24 12:00:08 UTC");
    expect(formatTimestamp("2026-12-24T07:00:08-05:00")).toBe("2026-12-24 12:00:08 UTC");
  });

  it("formats USD currency and guards non-finite and negative-zero values across cached calls", () => {
    expect(formatCurrency(0)).toBe("$0.00");
    expect(formatCurrency(-0)).toBe("$0.00");
    expect(formatCurrency(-0.001)).toBe("$0.00");
    expect(formatCurrency(42.5)).toBe("$42.50");
    expect(formatCurrency(42.5)).toBe("$42.50");
    expect(formatCurrency(-19.99)).toBe("-$19.99");
    expect(formatCurrency(-19.99)).toBe("-$19.99");
    expect(formatCurrency(1234.56)).toBe("$1,234.56");
    expect(formatCurrency(Number.NaN)).toBe("—");
    expect(formatCurrency(Number.POSITIVE_INFINITY)).toBe("—");
  });
});
