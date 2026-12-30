import { render } from "@solidjs/web";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { computeReceiptBalance } from "../views/orders/OrderDetailView";
import { classifyConfidence, ConfidencePill } from "./ConfidencePill";
import { computeSplitSegments, SplitBar, type SplitBarSegment } from "./SplitBar";

let dispose: (() => void) | undefined;

afterEach(() => {
  dispose?.();
  dispose = undefined;
  document.body.replaceChildren();
});

describe("SplitBar", () => {
  it("computes proportional SVG geometry, handles tiny segments, single splits, refunds, and zero totals", () => {
    const multi = computeSplitSegments([
      { label: "Groceries", amount: 100 },
      { label: "Household", amount: 50 },
      { label: "Pets", amount: 50 },
    ]);
    expect(multi).toHaveLength(3);
    expect(multi[0]?.percent).toBeCloseTo(50, 1);
    expect(multi[1]?.percent).toBeCloseTo(25, 1);
    expect(multi[2]?.percent).toBeCloseTo(25, 1);
    expect(multi[0]?.x).toBe(0);
    const last = multi[2];
    expect((last?.x ?? 0) + (last?.width ?? 0)).toBeCloseTo(1000, 1);

    // Tiny positive segment gets minimum visible width without overflowing 1000.
    const skewed = computeSplitSegments([
      { label: "Main", amount: 999 },
      { label: "Tiny", amount: 0.5 },
    ]);
    expect(skewed[1]?.width).toBeGreaterThanOrEqual(14);
    expect((skewed[1]?.x ?? 0) + (skewed[1]?.width ?? 0)).toBeCloseTo(1000, 1);

    // Single split fills entire 1000 width with zero gap.
    const single = computeSplitSegments([{ label: "Groceries", amount: 42.15 }]);
    expect(single).toHaveLength(1);
    expect(single[0]?.x).toBe(0);
    expect(single[0]?.width).toBe(1000);
    expect(single[0]?.percent).toBe(100);

    // Negative refund split amounts use absolute values cleanly.
    const refund = computeSplitSegments([
      { label: "Electronics", amount: -80 },
      { label: "Groceries", amount: -20 },
    ]);
    expect(refund[0]?.percent).toBeCloseTo(80, 1);
    expect(refund[1]?.percent).toBeCloseTo(20, 1);

    // Zero total avoids NaN and renders equal widths.
    const zero = computeSplitSegments([
      { label: "A", amount: 0 },
      { label: "B", amount: 0 },
    ]);
    expect(zero[0]?.percent).toBe(0);
    expect(zero[0]?.width).toBeGreaterThan(0);
    expect(Number.isFinite(zero[1]?.width)).toBe(true);
  });

  it("renders SVG rects without inline style attributes and toggles active/dimmed classes on legend hover/focus", () => {
    const segments: SplitBarSegment[] = [
      { label: "Groceries", amount: 92.31 },
      { label: "Household Supplies", amount: 55.39 },
      { label: "Pets", amount: 36.92 },
    ];
    const container = document.createElement("div");
    document.body.append(container);
    dispose = render(() => <SplitBar segments={segments} label="Receipt splits" />, container);
    flush();

    const svg = container.querySelector('svg[role="img"]');
    expect(svg).not.toBeNull();
    expect(svg?.getAttribute("aria-label")).toContain("Receipt splits");
    expect(svg?.getAttribute("aria-label")).toContain("Groceries $92.31 (50.0%)");

    const rects = Array.from(container.querySelectorAll("svg rect"));
    expect(rects).toHaveLength(3);
    expect(rects[0]?.getAttribute("height")).toBe("14");
    expect(rects[0]?.classList.contains("split-seg-0")).toBe(true);
    expect(rects[1]?.classList.contains("split-seg-1")).toBe(true);
    expect(rects[2]?.classList.contains("split-seg-2")).toBe(true);

    // Strict CSP invariant: zero inline style="..." attributes anywhere.
    expect(container.querySelectorAll("[style]")).toHaveLength(0);

    const legendButtons = Array.from(container.querySelectorAll<HTMLButtonElement>("button"));
    expect(legendButtons).toHaveLength(3);
    expect(legendButtons[0]?.textContent).toContain("Groceries");
    expect(legendButtons[0]?.textContent).toContain("50.0%");

    // Hover highlights matching rect and dims siblings without setting aria-pressed.
    legendButtons[1]?.dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    flush();
    expect(rects[1]?.classList.contains("split-seg-active")).toBe(true);
    expect(rects[0]?.classList.contains("split-seg-dimmed")).toBe(true);
    expect(rects[2]?.classList.contains("split-seg-dimmed")).toBe(true);
    expect(legendButtons[1]?.getAttribute("aria-pressed")).toBe("false");

    // Clicking while hovered pins the selection so it stays active after mouseleave.
    legendButtons[1]?.click();
    flush();
    expect(legendButtons[1]?.getAttribute("aria-pressed")).toBe("true");
    expect(rects[1]?.classList.contains("split-seg-active")).toBe(true);

    legendButtons[1]?.dispatchEvent(new MouseEvent("mouseleave", { bubbles: true }));
    flush();
    expect(legendButtons[1]?.getAttribute("aria-pressed")).toBe("true");
    expect(rects[1]?.classList.contains("split-seg-active")).toBe(true);
    expect(rects[0]?.classList.contains("split-seg-dimmed")).toBe(true);

    // Clicking the pinned button again unpins and immediately clears the highlight.
    legendButtons[1]?.dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    legendButtons[1]?.click();
    flush();
    expect(legendButtons[1]?.getAttribute("aria-pressed")).toBe("false");
    expect(rects[1]?.classList.contains("split-seg-active")).toBe(false);
    expect(rects[0]?.classList.contains("split-seg-dimmed")).toBe(false);

    // Focus/blur also drives keyboard highlighting cleanly.
    legendButtons[2]?.dispatchEvent(new FocusEvent("focus", { bubbles: true }));
    flush();
    expect(rects[2]?.classList.contains("split-seg-active")).toBe(true);
    expect(rects[0]?.classList.contains("split-seg-dimmed")).toBe(true);
    legendButtons[2]?.dispatchEvent(new FocusEvent("blur", { bubbles: true }));
    flush();
    expect(rects[2]?.classList.contains("split-seg-active")).toBe(false);
  });

  it("supports compact height mode", () => {
    const container = document.createElement("div");
    document.body.append(container);
    dispose = render(
      () => (
        <SplitBar
          compact
          segments={[
            { label: "A", amount: 10 },
            { label: "B", amount: 20 },
          ]}
        />
      ),
      container,
    );
    flush();

    expect(container.querySelector(".split-bar-compact")).not.toBeNull();
    const compactRect = container.querySelector("svg rect");
    expect(compactRect?.getAttribute("height")).toBe("8");
    expect(compactRect?.getAttribute("rx")).toBe("3");
    expect(container.querySelectorAll("[style]")).toHaveLength(0);
  });

  it("supports direct SVG rect hover/click and controlled selectedCategory callbacks", () => {
    const segments: SplitBarSegment[] = [
      { label: "Groceries", amount: 60 },
      { label: "Household", amount: 40 },
    ];
    const [selected, setSelected] = createSignal<string | null>(null);
    const onSelect = vi.fn((category: string | null) => setSelected(category));

    const container = document.createElement("div");
    document.body.append(container);
    dispose = render(
      () => (
        <SplitBar
          segments={segments}
          label="Controlled receipt splits"
          selectedCategory={selected()}
          onSelectCategory={onSelect}
        />
      ),
      container,
    );
    flush();

    const rects = Array.from(container.querySelectorAll<SVGRectElement>("svg rect"));
    expect(rects).toHaveLength(2);
    expect(rects[0]?.getAttribute("rx")).toBe("4");
    expect(rects[0]?.getAttribute("data-segment-label")).toBe("Groceries");
    expect(rects[1]?.getAttribute("data-segment-label")).toBe("Household");
    expect(rects[0]?.classList.contains("split-seg-interactive")).toBe(true);

    // Hovering an SVG rect directly highlights it and dims sibling.
    rects[1]?.dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    flush();
    expect(rects[1]?.classList.contains("split-seg-active")).toBe(true);
    expect(rects[0]?.classList.contains("split-seg-dimmed")).toBe(true);

    // Clicking the SVG rect invokes onSelectCategory("Household") and pins controlled selection.
    rects[1]?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    flush();
    expect(onSelect).toHaveBeenCalledWith("Household");
    expect(selected()).toBe("Household");

    rects[1]?.dispatchEvent(new MouseEvent("mouseleave", { bubbles: true }));
    flush();
    const legendButtons = Array.from(container.querySelectorAll<HTMLButtonElement>("button"));
    expect(legendButtons[1]?.getAttribute("aria-pressed")).toBe("true");
    expect(rects[1]?.classList.contains("split-seg-active")).toBe(true);
    expect(rects[0]?.classList.contains("split-seg-dimmed")).toBe(true);

    // Clicking the pinned SVG rect again clears selection via onSelectCategory(null).
    rects[1]?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    flush();
    expect(onSelect).toHaveBeenLastCalledWith(null);
    expect(selected()).toBeNull();
    expect(legendButtons[1]?.getAttribute("aria-pressed")).toBe("false");
    expect(rects[1]?.classList.contains("split-seg-active")).toBe(false);
    expect(rects[0]?.classList.contains("split-seg-dimmed")).toBe(false);
  });

  it("avoids null-hover flicker when moving pointer directly between sibling segments", () => {
    const segments: SplitBarSegment[] = [
      { label: "Groceries", amount: 70 },
      { label: "Pets", amount: 30 },
    ];
    const container = document.createElement("div");
    document.body.append(container);
    dispose = render(() => <SplitBar segments={segments} label="Adjacent hover" />, container);
    flush();

    const rects = Array.from(container.querySelectorAll<SVGRectElement>("svg rect"));
    rects[0]?.dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    flush();
    expect(rects[0]?.classList.contains("split-seg-active")).toBe(true);
    expect(rects[1]?.classList.contains("split-seg-dimmed")).toBe(true);

    // Moving straight into sibling rect keeps hover state intact until sibling mouseenter fires.
    rects[0]?.dispatchEvent(
      new MouseEvent("mouseleave", { bubbles: true, relatedTarget: rects[1] }),
    );
    flush();
    expect(rects[0]?.classList.contains("split-seg-active")).toBe(true);
    expect(rects[1]?.classList.contains("split-seg-dimmed")).toBe(true);

    rects[1]?.dispatchEvent(new MouseEvent("mouseenter", { bubbles: true }));
    flush();
    expect(rects[1]?.classList.contains("split-seg-active")).toBe(true);
    expect(rects[0]?.classList.contains("split-seg-dimmed")).toBe(true);

    // Moving outside the SplitBar clears hover immediately.
    rects[1]?.dispatchEvent(
      new MouseEvent("mouseleave", { bubbles: true, relatedTarget: document.body }),
    );
    flush();
    expect(rects[1]?.classList.contains("split-seg-active")).toBe(false);
    expect(rects[0]?.classList.contains("split-seg-dimmed")).toBe(false);
  });
});

describe("ConfidencePill", () => {
  it("classifies high, medium, low, needsReview, and unknown confidence tiers accurately", () => {
    expect(classifyConfidence(0.95)).toBe("high");
    expect(classifyConfidence(0.9)).toBe("high");
    expect(classifyConfidence(0.85)).toBe("medium");
    expect(classifyConfidence(0.8)).toBe("medium");
    expect(classifyConfidence(0.79)).toBe("low");
    expect(classifyConfidence(0.96, { needsReview: true })).toBe("low");
    expect(classifyConfidence(undefined, { unknown: true })).toBe("unknown");
    expect(classifyConfidence(undefined)).toBe("unknown");
  });

  it("renders percent, decimal, unknown, and empty fallback states cleanly", () => {
    const container = document.createElement("div");
    document.body.append(container);
    dispose = render(
      () => (
        <div>
          <ConfidencePill value={0.94} />
          <ConfidencePill value={0.86} />
          <ConfidencePill value={0.62} needsReview />
          <ConfidencePill value={undefined} unknown />
          <ConfidencePill value={0.91} format="decimal" />
          <ConfidencePill value={undefined} />
        </div>
      ),
      container,
    );
    flush();

    expect(container.querySelector(".confidence-pill-high")?.textContent).toBe("94%");
    expect(container.querySelector(".confidence-pill-medium")?.textContent).toBe("86%");
    expect(container.querySelector(".confidence-pill-low")?.textContent).toBe("62%");
    expect(container.querySelector(".confidence-pill-unknown")?.textContent).toBe("unknown");
    expect(container.textContent).toContain("0.91");
    expect(container.querySelector(".meta-label")?.textContent).toBe("—");
  });
});

describe("computeReceiptBalance", () => {
  it("identifies balanced totals within one cent and flags larger deltas", () => {
    expect(computeReceiptBalance(184.62, -184.62).balanced).toBe(true);
    expect(computeReceiptBalance(184.62, -184.61).balanced).toBe(true);
    const mismatched = computeReceiptBalance(184.62, -180.0);
    expect(mismatched.balanced).toBe(false);
    expect(mismatched.delta).toBeCloseTo(4.62, 2);
  });
});
