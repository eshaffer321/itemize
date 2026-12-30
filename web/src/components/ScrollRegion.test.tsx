import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { measureHorizontalOverflow, ScrollRegion } from "./ScrollRegion";

let dispose: (() => void) | undefined;

afterEach(() => {
  dispose?.();
  dispose = undefined;
  document.body.replaceChildren();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("ScrollRegion", () => {
  it("computes horizontal overflow directions accurately across start, middle, end, and fit states", () => {
    const el = document.createElement("div");
    let scrollWidth = 500;
    let clientWidth = 500;
    let scrollLeft = 0;
    Object.defineProperties(el, {
      scrollWidth: { get: () => scrollWidth, configurable: true },
      clientWidth: { get: () => clientWidth, configurable: true },
      scrollLeft: { get: () => scrollLeft, configurable: true },
    });

    expect(measureHorizontalOverflow(el)).toEqual({
      canScrollLeft: false,
      canScrollRight: false,
    });

    scrollWidth = 720;
    clientWidth = 500;
    scrollLeft = 0;
    expect(measureHorizontalOverflow(el)).toEqual({
      canScrollLeft: false,
      canScrollRight: true,
    });

    scrollLeft = 80;
    expect(measureHorizontalOverflow(el)).toEqual({
      canScrollLeft: true,
      canScrollRight: true,
    });

    scrollLeft = 220;
    expect(measureHorizontalOverflow(el)).toEqual({
      canScrollLeft: true,
      canScrollRight: false,
    });
  });

  it("coalesces rapid ResizeObserver notifications into one rAF, toggles overflow classes, and cleans up on unmount", () => {
    let roCallback: ResizeObserverCallback | undefined;
    const observed: Element[] = [];
    const disconnect = vi.fn();
    class MockResizeObserver {
      constructor(cb: ResizeObserverCallback) {
        roCallback = cb;
      }
      observe(target: Element) {
        observed.push(target);
      }
      unobserve() {}
      disconnect() {
        disconnect();
      }
    }

    const rafQueue = new Map<number, FrameRequestCallback>();
    let nextRafId = 1;
    const requestAnimationFrameMock = vi.fn((cb: FrameRequestCallback) => {
      const id = nextRafId++;
      rafQueue.set(id, cb);
      return id;
    });
    const cancelAnimationFrameMock = vi.fn((id: number) => {
      rafQueue.delete(id);
    });

    vi.stubGlobal("ResizeObserver", MockResizeObserver);
    vi.stubGlobal("requestAnimationFrame", requestAnimationFrameMock);
    vi.stubGlobal("cancelAnimationFrame", cancelAnimationFrameMock);

    const container = document.createElement("div");
    document.body.append(container);

    dispose = render(
      () => (
        <ScrollRegion label="Wide test table">
          <table>
            <tbody>
              <tr>
                <td>Cell</td>
              </tr>
            </tbody>
          </table>
        </ScrollRegion>
      ),
      container,
    );
    flush();

    const section = container.querySelector<HTMLElement>('section[aria-label="Wide test table"]');
    expect(section).not.toBeNull();
    expect(section?.getAttribute("tabindex")).toBe("0");
    expect(container.querySelectorAll("[style]")).toHaveLength(0);
    expect(observed).toHaveLength(2);

    // Mount schedules 1 coalesced rAF.
    expect(requestAnimationFrameMock).toHaveBeenCalledTimes(1);

    let scrollWidth = 900;
    const clientWidth = 600;
    let scrollLeft = 0;
    if (section) {
      Object.defineProperties(section, {
        scrollWidth: { get: () => scrollWidth, configurable: true },
        clientWidth: { get: () => clientWidth, configurable: true },
        scrollLeft: { get: () => scrollLeft, configurable: true },
      });
    }

    // Multiple rapid ResizeObserver callbacks before the frame flushes coalesce into the pending rAF.
    roCallback?.([], {} as ResizeObserver);
    roCallback?.([], {} as ResizeObserver);
    roCallback?.([], {} as ResizeObserver);
    expect(requestAnimationFrameMock).toHaveBeenCalledTimes(1);

    // Flush the single coalesced rAF -> applies .scroll-region-can-right.
    const pending = Array.from(rafQueue.values());
    rafQueue.clear();
    for (const cb of pending) {
      cb(16);
    }
    flush();
    expect(section?.classList.contains("scroll-region-can-right")).toBe(true);
    expect(section?.classList.contains("scroll-region-can-left")).toBe(false);

    // Scroll halfway -> schedules one new rAF and shows both edge cues.
    scrollLeft = 120;
    section?.dispatchEvent(new Event("scroll"));
    section?.dispatchEvent(new Event("scroll"));
    expect(requestAnimationFrameMock).toHaveBeenCalledTimes(2);
    for (const cb of Array.from(rafQueue.values())) {
      rafQueue.clear();
      cb(32);
    }
    flush();
    expect(section?.classList.contains("scroll-region-can-left")).toBe(true);
    expect(section?.classList.contains("scroll-region-can-right")).toBe(true);

    // Resize to fit, trigger a pending rAF, then unmount before frame fires -> cancels rAF & disconnects observer.
    scrollWidth = 600;
    roCallback?.([], {} as ResizeObserver);
    expect(requestAnimationFrameMock).toHaveBeenCalledTimes(3);
    expect(rafQueue.size).toBe(1);

    dispose?.();
    dispose = undefined;
    expect(disconnect).toHaveBeenCalledTimes(1);
    expect(cancelAnimationFrameMock).toHaveBeenCalledTimes(1);
    expect(rafQueue.size).toBe(0);
  });

  it("shares one ResizeObserver and one read-then-write rAF batch across multiple ScrollRegions without forced reflow interleaving", () => {
    let observerCreations = 0;
    let roCallback: ResizeObserverCallback | undefined;
    const disconnect = vi.fn();
    const unobserved: Element[] = [];
    class MockResizeObserver {
      constructor(cb: ResizeObserverCallback) {
        observerCreations++;
        roCallback = cb;
      }
      observe() {}
      unobserve(target: Element) {
        unobserved.push(target);
      }
      disconnect() {
        disconnect();
      }
    }

    const rafQueue = new Map<number, FrameRequestCallback>();
    let nextRafId = 1;
    const requestAnimationFrameMock = vi.fn((cb: FrameRequestCallback) => {
      const id = nextRafId++;
      rafQueue.set(id, cb);
      return id;
    });
    const cancelAnimationFrameMock = vi.fn((id: number) => {
      rafQueue.delete(id);
    });

    vi.stubGlobal("ResizeObserver", MockResizeObserver);
    vi.stubGlobal("requestAnimationFrame", requestAnimationFrameMock);
    vi.stubGlobal("cancelAnimationFrame", cancelAnimationFrameMock);

    const container = document.createElement("div");
    document.body.append(container);

    const disposers: Array<() => void> = [];
    for (const label of ["Region A", "Region B", "Region C"]) {
      const host = document.createElement("div");
      container.append(host);
      disposers.push(
        render(
          () => (
            <ScrollRegion label={label}>
              <table>
                <tbody>
                  <tr>
                    <td>{label}</td>
                  </tr>
                </tbody>
              </table>
            </ScrollRegion>
          ),
          host,
        ),
      );
    }
    flush();

    // All three ScrollRegions share one ResizeObserver and coalesce into one rAF.
    expect(observerCreations).toBe(1);
    expect(requestAnimationFrameMock).toHaveBeenCalledTimes(1);

    const events: string[] = [];
    const sections = ["Region A", "Region B", "Region C"].map((label) => {
      const el = container.querySelector<HTMLElement>(`section[aria-label="${label}"]`);
      if (!el) {
        throw new Error(`missing ${label}`);
      }
      Object.defineProperties(el, {
        scrollWidth: {
          get: () => {
            events.push(`read:${label}`);
            return 900;
          },
          configurable: true,
        },
        clientWidth: { get: () => 500, configurable: true },
        scrollLeft: { get: () => 40, configurable: true },
      });
      const origToggle = el.classList.toggle.bind(el.classList);
      const origAdd = el.classList.add.bind(el.classList);
      vi.spyOn(el.classList, "toggle").mockImplementation((token, force) => {
        events.push(`write:${label}`);
        return origToggle(token, force);
      });
      vi.spyOn(el.classList, "add").mockImplementation((...tokens) => {
        events.push(`write:${label}`);
        return origAdd(...tokens);
      });
      return el;
    });

    // Flush the single shared rAF and flush Solid effects: every read must precede every DOM write.
    const callbacks = Array.from(rafQueue.values());
    rafQueue.clear();
    for (const cb of callbacks) {
      cb(16);
    }
    flush();

    const lastReadIdx = Math.max(...events.map((e, i) => (e.startsWith("read:") ? i : -1)));
    const firstWriteIdx = events.findIndex((e) => e.startsWith("write:"));
    expect(lastReadIdx).toBeGreaterThanOrEqual(2);
    expect(firstWriteIdx).toBeGreaterThan(lastReadIdx);
    for (const el of sections) {
      expect(el.classList.contains("scroll-region-can-left")).toBe(true);
      expect(el.classList.contains("scroll-region-can-right")).toBe(true);
    }

    // Triggering resize across all three targets schedules only one shared rAF.
    roCallback?.(
      sections.map((target) => ({ target }) as unknown as ResizeObserverEntry),
      {} as ResizeObserver,
    );
    expect(requestAnimationFrameMock).toHaveBeenCalledTimes(2);

    // Unmounting two regions keeps the shared observer active; unmounting the last disconnects it.
    disposers[0]?.();
    disposers[1]?.();
    expect(disconnect).not.toHaveBeenCalled();
    expect(rafQueue.size).toBe(1);

    disposers[2]?.();
    expect(disconnect).toHaveBeenCalledTimes(1);
    expect(cancelAnimationFrameMock).toHaveBeenCalledTimes(1);
    expect(unobserved.length).toBeGreaterThanOrEqual(6);
  });
});
