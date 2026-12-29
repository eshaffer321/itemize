import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import { EmptyLedgerState } from "./EmptyLedgerState";
import { normalizeProviderKey, ProviderMark, resolveProviderAsset } from "./ProviderMark";

let dispose: (() => void) | undefined;

afterEach(() => {
  dispose?.();
  dispose = undefined;
  document.body.replaceChildren();
});

describe("ProviderMark", () => {
  it("normalizes provider names including account suffixes and separators", () => {
    expect(normalizeProviderKey("walmart")).toBe("walmart");
    expect(normalizeProviderKey("amazon:alex")).toBe("amazon");
    expect(normalizeProviderKey("Costco:Primary")).toBe("costco");
    expect(normalizeProviderKey("target:household")).toBe("target");
    expect(normalizeProviderKey("home-depot")).toBe("homedepot");
    expect(normalizeProviderKey("Home Depot")).toBe("homedepot");
    expect(normalizeProviderKey("Monarch")).toBe("monarch");
    expect(normalizeProviderKey(undefined)).toBe("");
  });

  it("renders decorative WebP medallions for all 6 known providers without data URIs", () => {
    const cases = [
      "walmart",
      "costco:primary",
      "amazon:alex",
      "target:household",
      "homedepot",
      "monarch",
    ];
    for (const provider of cases) {
      const url = resolveProviderAsset(provider);
      expect(url).toBeDefined();
      expect(url).not.toMatch(/^data:/);

      const container = document.createElement("div");
      document.body.append(container);
      dispose = render(() => <ProviderMark provider={provider} size="md" />, container);
      flush();

      const img = container.querySelector("img");
      expect(img).not.toBeNull();
      expect(img?.getAttribute("alt")).toBe("");
      expect(img?.getAttribute("width")).toBe("24");
      expect(img?.getAttribute("height")).toBe("24");
      expect(img?.getAttribute("decoding")).toBe("async");
      expect(img?.getAttribute("src")).toBe(url);
      expect(container.querySelector("svg")).toBeNull();
      expect(container.textContent).toBe("");

      dispose();
      dispose = undefined;
      container.remove();
    }
  });

  it("renders an accessible aria-hidden SVG fallback for unknown or future providers", () => {
    const container = document.createElement("div");
    document.body.append(container);
    dispose = render(() => <ProviderMark provider="acme:main" size="lg" />, container);
    flush();

    expect(container.querySelector("img")).toBeNull();
    const svg = container.querySelector("svg.provider-mark-fallback");
    expect(svg).not.toBeNull();
    expect(svg?.getAttribute("aria-hidden")).toBe("true");
    expect(container.textContent).toBe("");
  });
});

describe("EmptyLedgerState", () => {
  it("renders spot art with decorative alt text, message, optional title, and action slot", () => {
    const container = document.createElement("div");
    document.body.append(container);
    dispose = render(
      () => (
        <EmptyLedgerState
          title="All balanced"
          message="No unmatched orders match the current filters."
          action={<button type="button">Reset</button>}
        />
      ),
      container,
    );
    flush();

    const img = container.querySelector("img.empty-ledger-art");
    expect(img).not.toBeNull();
    expect(img?.getAttribute("alt")).toBe("");
    expect(img?.getAttribute("src")).not.toMatch(/^data:/);
    expect(img?.getAttribute("width")).toBe("224");
    expect(img?.getAttribute("height")).toBe("140");
    expect(container.querySelector(".empty-ledger-title")?.textContent).toBe("All balanced");
    expect(container.querySelector(".empty-state")?.textContent).toBe(
      "No unmatched orders match the current filters.",
    );
    expect(container.querySelector("button")?.textContent).toBe("Reset");
  });

  it("supports compact layout sizing for inline empty sections", () => {
    const container = document.createElement("div");
    document.body.append(container);
    dispose = render(
      () => <EmptyLedgerState compact message="No sync runs recorded yet." />,
      container,
    );
    flush();

    expect(container.querySelector(".empty-ledger-compact")).not.toBeNull();
    const img = container.querySelector("img.empty-ledger-art");
    expect(img?.getAttribute("width")).toBe("168");
    expect(img?.getAttribute("height")).toBe("105");
    expect(container.querySelector(".empty-ledger-title")).toBeNull();
    expect(container.querySelector(".empty-state")?.textContent).toBe("No sync runs recorded yet.");
  });
});
