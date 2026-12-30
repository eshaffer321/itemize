import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import {
  EmptyLedgerState,
  type EmptyLedgerVariant,
  resolveEmptySpotAsset,
} from "./EmptyLedgerState";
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

  it("renders decorative WebP squircle marks for all 6 known providers without data URIs", () => {
    const cases = [
      "walmart",
      "costco:primary",
      "amazon:alex",
      "target:household",
      "homedepot",
      "monarch",
    ];
    const seenUrls = new Set<string>();
    for (const provider of cases) {
      const url = resolveProviderAsset(provider);
      expect(url).toBeDefined();
      expect(url).not.toMatch(/^data:/);
      if (url) {
        seenUrls.add(url);
      }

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
    expect(seenUrls.size).toBe(6);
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
    expect(img?.getAttribute("src")).toBe(resolveEmptySpotAsset("balanced"));
    expect(img?.getAttribute("width")).toBe("224");
    expect(img?.getAttribute("height")).toBe("140");
    expect(img?.getAttribute("decoding")).toBe("async");
    expect(container.querySelector(".empty-ledger-title")?.textContent).toBe("All balanced");
    expect(container.querySelector(".empty-state")?.textContent).toBe(
      "No unmatched orders match the current filters.",
    );
    expect(container.querySelector("button")?.textContent).toBe("Reset");
  });

  it("resolves distinct non-data WebP spot art and explicit 16:10 dimensions for balanced, sync, and search variants", () => {
    const variants: Array<{
      variant: EmptyLedgerVariant;
      width: string;
      height: string;
      compactWidth: string;
      compactHeight: string;
    }> = [
      {
        variant: "balanced",
        width: "224",
        height: "140",
        compactWidth: "168",
        compactHeight: "105",
      },
      { variant: "sync", width: "224", height: "140", compactWidth: "168", compactHeight: "105" },
      { variant: "search", width: "192", height: "120", compactWidth: "152", compactHeight: "95" },
    ];
    const seenUrls = new Set<string>();

    for (const spec of variants) {
      const url = resolveEmptySpotAsset(spec.variant);
      expect(url).not.toMatch(/^data:/);
      seenUrls.add(url);

      const container = document.createElement("div");
      document.body.append(container);
      dispose = render(
        () => <EmptyLedgerState variant={spec.variant} message={`Empty ${spec.variant}`} />,
        container,
      );
      flush();

      const img = container.querySelector("img.empty-ledger-art");
      expect(img?.getAttribute("src")).toBe(url);
      expect(img?.getAttribute("width")).toBe(spec.width);
      expect(img?.getAttribute("height")).toBe(spec.height);
      expect(container.querySelectorAll("[style]")).toHaveLength(0);

      dispose();
      dispose = undefined;
      container.remove();

      const compactContainer = document.createElement("div");
      document.body.append(compactContainer);
      dispose = render(
        () => (
          <EmptyLedgerState variant={spec.variant} compact message={`Compact ${spec.variant}`} />
        ),
        compactContainer,
      );
      flush();

      const compactImg = compactContainer.querySelector("img.empty-ledger-art");
      expect(compactContainer.querySelector(".empty-ledger-compact")).not.toBeNull();
      expect(compactImg?.getAttribute("width")).toBe(spec.compactWidth);
      expect(compactImg?.getAttribute("height")).toBe(spec.compactHeight);

      dispose();
      dispose = undefined;
      compactContainer.remove();
    }

    expect(seenUrls.size).toBe(3);
  });
});
