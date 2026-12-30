import type { JSX } from "@solidjs/web";
import { createSignal, onSettled, Show } from "solid-js";
import { cancelLayoutTask, type LayoutTask, scheduleLayoutTask } from "../layoutScheduler";

export function measureHorizontalOverflow(el: HTMLElement): {
  canScrollLeft: boolean;
  canScrollRight: boolean;
} {
  const maxScrollLeft = el.scrollWidth - el.clientWidth;
  if (maxScrollLeft <= 1) {
    return { canScrollLeft: false, canScrollRight: false };
  }
  return {
    canScrollLeft: el.scrollLeft > 1,
    canScrollRight: el.scrollLeft < maxScrollLeft - 1,
  };
}

// Shared module-level ResizeObserver so N mounted ScrollRegions reuse one
// observer instance instead of allocating N observers. Automatically recreates
// if globalThis.ResizeObserver is stubbed/restored across tests and disconnects
// cleanly when the last observed target unmounts.
let sharedObserver: ResizeObserver | undefined;
let sharedObserverCtor: typeof ResizeObserver | undefined;
const observedCallbacks = new Map<Element, () => void>();

function acquireSharedObserver(): ResizeObserver | undefined {
  if (typeof ResizeObserver === "undefined") {
    return undefined;
  }
  if (!sharedObserver || sharedObserverCtor !== ResizeObserver) {
    sharedObserverCtor = ResizeObserver;
    sharedObserver = new ResizeObserver((entries) => {
      if (entries.length === 0) {
        // Synthetic test callbacks may pass an empty entries list.
        for (const notify of new Set(observedCallbacks.values())) {
          notify();
        }
        return;
      }
      const notified = new Set<() => void>();
      for (const entry of entries) {
        const notify = observedCallbacks.get(entry.target);
        if (notify && !notified.has(notify)) {
          notified.add(notify);
          notify();
        }
      }
    });
  }
  return sharedObserver;
}

function observeResizeTarget(target: Element, onResize: () => void): void {
  const ro = acquireSharedObserver();
  if (!ro) {
    return;
  }
  observedCallbacks.set(target, onResize);
  ro.observe(target);
}

function unobserveResizeTarget(target: Element): void {
  observedCallbacks.delete(target);
  if (!sharedObserver) {
    return;
  }
  sharedObserver.unobserve(target);
  if (observedCallbacks.size === 0) {
    sharedObserver.disconnect();
    sharedObserver = undefined;
    sharedObserverCtor = undefined;
  }
}

export function ScrollRegion(props: {
  label: string;
  as?: "section" | "pre";
  class?: string;
  busy?: boolean;
  children?: JSX.Element;
}) {
  const [canScrollLeft, setCanScrollLeft] = createSignal(false);
  const [canScrollRight, setCanScrollRight] = createSignal(false);
  let containerEl: HTMLElement | undefined;

  onSettled(() => {
    const el = containerEl;
    if (!el) {
      return;
    }

    let lastLeft = false;
    let lastRight = false;

    const measureTask: LayoutTask = () => {
      const state = measureHorizontalOverflow(el);
      if (state.canScrollLeft === lastLeft && state.canScrollRight === lastRight) {
        return undefined;
      }
      return () => {
        if (state.canScrollLeft !== lastLeft) {
          lastLeft = state.canScrollLeft;
          setCanScrollLeft(state.canScrollLeft);
        }
        if (state.canScrollRight !== lastRight) {
          lastRight = state.canScrollRight;
          setCanScrollRight(state.canScrollRight);
        }
      };
    };

    const scheduleMeasure = () => {
      scheduleLayoutTask(measureTask);
    };

    const trackedTargets: Element[] = [el];
    if (el.firstElementChild) {
      trackedTargets.push(el.firstElementChild);
    }
    for (const target of trackedTargets) {
      observeResizeTarget(target, scheduleMeasure);
    }

    el.addEventListener("scroll", scheduleMeasure, { passive: true });
    scheduleMeasure();

    return () => {
      el.removeEventListener("scroll", scheduleMeasure);
      cancelLayoutTask(measureTask);
      for (const target of trackedTargets) {
        unobserveResizeTarget(target);
      }
    };
  });

  return (
    <Show
      when={props.as === "pre"}
      fallback={
        <section
          ref={(el) => {
            containerEl = el;
          }}
          class={[
            "table-wrap",
            props.class,
            {
              "scroll-region-can-left": canScrollLeft(),
              "scroll-region-can-right": canScrollRight(),
            },
          ]}
          aria-label={props.label}
          aria-busy={props.busy === undefined ? undefined : props.busy ? "true" : "false"}
          // biome-ignore lint/a11y/noNoninteractiveTabindex: scrollable table regions require keyboard focusability (WCAG 2.1 SC 2.1.1)
          tabindex={0}
        >
          {props.children}
        </section>
      }
    >
      <section
        ref={(el) => {
          containerEl = el;
        }}
        class={[
          props.class,
          {
            "scroll-region-can-left": canScrollLeft(),
            "scroll-region-can-right": canScrollRight(),
          },
        ]}
        aria-label={props.label}
        // biome-ignore lint/a11y/noNoninteractiveTabindex: scrollable code blocks require keyboard focusability (WCAG 2.1 SC 2.1.1)
        tabindex={0}
      >
        <pre class="scroll-region-pre">{props.children}</pre>
      </section>
    </Show>
  );
}
