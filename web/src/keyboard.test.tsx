import { afterEach, describe, expect, it, vi } from "vitest";
import { installSearchShortcut, isEditableTarget, onEscapeKey } from "./keyboard";

let cleanup: (() => void) | undefined;

afterEach(() => {
  cleanup?.();
  cleanup = undefined;
  document.body.replaceChildren();
});

describe("keyboard shortcuts", () => {
  it("focuses the active view search input on '/' and ignores '/' inside editable controls or modified presses", () => {
    const searchInput = document.createElement("input");
    searchInput.id = "orders-search";
    searchInput.setAttribute("data-shortcut-search", "");
    const otherInput = document.createElement("input");
    const textarea = document.createElement("textarea");
    document.body.append(searchInput, otherInput, textarea);

    cleanup = installSearchShortcut();

    // Bare '/' outside inputs focuses search input and prevents default.
    const slashEv = new KeyboardEvent("keydown", { key: "/", bubbles: true, cancelable: true });
    window.dispatchEvent(slashEv);
    expect(slashEv.defaultPrevented).toBe(true);
    expect(document.activeElement).toBe(searchInput);

    // '/' dispatched from inside an input or textarea must pass through untouched.
    otherInput.focus();
    const inInputEv = new KeyboardEvent("keydown", { key: "/", bubbles: true, cancelable: true });
    otherInput.dispatchEvent(inInputEv);
    expect(inInputEv.defaultPrevented).toBe(false);
    expect(document.activeElement).toBe(otherInput);

    textarea.focus();
    const inTextareaEv = new KeyboardEvent("keydown", {
      key: "/",
      bubbles: true,
      cancelable: true,
    });
    textarea.dispatchEvent(inTextareaEv);
    expect(inTextareaEv.defaultPrevented).toBe(false);
    expect(document.activeElement).toBe(textarea);

    // Modified '/' (Ctrl/Meta/Alt) is ignored.
    otherInput.blur();
    const metaEv = new KeyboardEvent("keydown", {
      key: "/",
      metaKey: true,
      bubbles: true,
      cancelable: true,
    });
    window.dispatchEvent(metaEv);
    expect(metaEv.defaultPrevented).toBe(false);
    expect(isEditableTarget(otherInput)).toBe(true);
    expect(isEditableTarget(document.body)).toBe(false);
  });

  it("invokes Escape handlers when unhandled and cleans up listener on disposal", () => {
    const handler = vi.fn(() => true);
    cleanup = onEscapeKey(handler);

    const esc = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
    window.dispatchEvent(esc);
    expect(handler).toHaveBeenCalledTimes(1);
    expect(esc.defaultPrevented).toBe(true);

    cleanup();
    cleanup = undefined;

    const escAfter = new KeyboardEvent("keydown", {
      key: "Escape",
      bubbles: true,
      cancelable: true,
    });
    window.dispatchEvent(escAfter);
    expect(handler).toHaveBeenCalledTimes(1);
    expect(escAfter.defaultPrevented).toBe(false);
  });
});
