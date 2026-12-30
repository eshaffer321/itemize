import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import { ConfidencePill } from "./ConfidencePill";
import { StatusBadge } from "./StatusBadge";

let dispose: (() => void) | undefined;

afterEach(() => {
  dispose?.();
  dispose = undefined;
  document.body.replaceChildren();
});

function mount(fn: () => ReturnType<typeof StatusBadge> | ReturnType<typeof ConfidencePill>) {
  const container = document.createElement("div");
  document.body.appendChild(container);
  dispose = render(fn, container);
  flush();
  return container;
}

describe("StatusBadge", () => {
  it("defaults healthy/baseline tones (ok, muted) to inline and alert tones (warn, fail) to pill", () => {
    const okEl = mount(() => <StatusBadge tone="ok">Connected</StatusBadge>);
    const okBadge = okEl.querySelector(".badge");
    expect(okBadge?.classList.contains("badge-ok")).toBe(true);
    expect(okBadge?.classList.contains("badge-inline")).toBe(true);
    expect(okBadge?.classList.contains("badge-pill")).toBe(false);
    expect(okBadge?.querySelector("svg.badge-icon")?.getAttribute("aria-hidden")).toBe("true");
    expect(okBadge?.textContent).toBe("Connected");

    dispose?.();
    document.body.replaceChildren();

    const mutedEl = mount(() => <StatusBadge tone="muted">dry-run</StatusBadge>);
    const mutedBadge = mutedEl.querySelector(".badge");
    expect(mutedBadge?.classList.contains("badge-muted")).toBe(true);
    expect(mutedBadge?.classList.contains("badge-inline")).toBe(true);

    dispose?.();
    document.body.replaceChildren();

    const warnEl = mount(() => <StatusBadge tone="warn">Needs review</StatusBadge>);
    const warnBadge = warnEl.querySelector(".badge");
    expect(warnBadge?.classList.contains("badge-warn")).toBe(true);
    expect(warnBadge?.classList.contains("badge-pill")).toBe(true);

    dispose?.();
    document.body.replaceChildren();

    const failEl = mount(() => <StatusBadge tone="fail">Failed</StatusBadge>);
    const failBadge = failEl.querySelector(".badge");
    expect(failBadge?.classList.contains("badge-fail")).toBe(true);
    expect(failBadge?.classList.contains("badge-pill")).toBe(true);
  });

  it("honors explicit variant and showIcon overrides with zero inline styles", () => {
    const pillOk = mount(() => (
      <StatusBadge tone="ok" variant="pill">
        Split
      </StatusBadge>
    ));
    const badge = pillOk.querySelector(".badge");
    expect(badge?.classList.contains("badge-ok")).toBe(true);
    expect(badge?.classList.contains("badge-pill")).toBe(true);
    expect(pillOk.querySelectorAll("[style]")).toHaveLength(0);

    dispose?.();
    document.body.replaceChildren();

    const inlineWarn = mount(() => (
      <StatusBadge tone="warn" variant="inline" showIcon={false}>
        Notice
      </StatusBadge>
    ));
    const warnBadge = inlineWarn.querySelector(".badge");
    expect(warnBadge?.classList.contains("badge-inline")).toBe(true);
    expect(warnBadge?.querySelector("svg.badge-icon")).toBeNull();
  });
});

describe("ConfidencePill", () => {
  it("renders a pure-CSS 4-bar micro-meter across high, medium, low, and unknown tiers without inline styles", () => {
    const highEl = mount(() => <ConfidencePill value={0.96} />);
    const highPill = highEl.querySelector(".confidence-pill");
    expect(highPill?.classList.contains("confidence-pill-high")).toBe(true);
    expect(highPill?.querySelectorAll(".confidence-meter .confidence-bar")).toHaveLength(4);
    expect(highPill?.querySelector(".confidence-warn-icon")).toBeNull();
    expect(highPill?.textContent).toBe("96%");
    expect(highEl.querySelectorAll("[style]")).toHaveLength(0);

    dispose?.();
    document.body.replaceChildren();

    const medEl = mount(() => <ConfidencePill value={0.85} format="decimal" />);
    const medPill = medEl.querySelector(".confidence-pill");
    expect(medPill?.classList.contains("confidence-pill-medium")).toBe(true);
    expect(medPill?.querySelectorAll(".confidence-meter .confidence-bar")).toHaveLength(4);
    expect(medPill?.querySelector(".confidence-warn-icon")).toBeNull();
    expect(medPill?.textContent).toBe("0.85");

    dispose?.();
    document.body.replaceChildren();

    const lowEl = mount(() => <ConfidencePill value={0.58} needsReview format="decimal" />);
    const lowPill = lowEl.querySelector(".confidence-pill");
    expect(lowPill?.classList.contains("confidence-pill-low")).toBe(true);
    expect(lowPill?.querySelectorAll(".confidence-meter .confidence-bar")).toHaveLength(4);
    expect(lowPill?.querySelector(".confidence-warn-icon")).not.toBeNull();
    expect(lowPill?.textContent).toBe("0.58");
    expect(lowEl.querySelectorAll("[style]")).toHaveLength(0);

    dispose?.();
    document.body.replaceChildren();

    const unknownEl = mount(() => <ConfidencePill value={undefined} unknown />);
    const unknownPill = unknownEl.querySelector(".confidence-pill");
    expect(unknownPill?.classList.contains("confidence-pill-unknown")).toBe(true);
    expect(unknownPill?.querySelectorAll(".confidence-meter .confidence-bar")).toHaveLength(4);
    expect(unknownPill?.textContent).toBe("unknown");
  });

  it("renders a quiet em-dash fallback when value is missing and not marked unknown", () => {
    const emptyEl = mount(() => <ConfidencePill value={undefined} />);
    expect(emptyEl.querySelector(".confidence-pill")).toBeNull();
    expect(emptyEl.textContent).toBe("—");
  });
});
