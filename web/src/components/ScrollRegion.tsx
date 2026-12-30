import type { JSX } from "@solidjs/web";
import { createSignal, onSettled, Show } from "solid-js";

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

    let rafId: number | undefined;
    const applyMeasurement = () => {
      rafId = undefined;
      const state = measureHorizontalOverflow(el);
      setCanScrollLeft(state.canScrollLeft);
      setCanScrollRight(state.canScrollRight);
    };

    const scheduleMeasure = () => {
      if (rafId !== undefined) {
        return;
      }
      if (typeof requestAnimationFrame === "function") {
        rafId = requestAnimationFrame(applyMeasurement);
      } else {
        applyMeasurement();
      }
    };

    let ro: ResizeObserver | undefined;
    if (typeof ResizeObserver !== "undefined") {
      ro = new ResizeObserver(() => {
        scheduleMeasure();
      });
      ro.observe(el);
      if (el.firstElementChild) {
        ro.observe(el.firstElementChild);
      }
    }

    el.addEventListener("scroll", scheduleMeasure, { passive: true });
    scheduleMeasure();

    return () => {
      el.removeEventListener("scroll", scheduleMeasure);
      ro?.disconnect();
      if (rafId !== undefined && typeof cancelAnimationFrame === "function") {
        cancelAnimationFrame(rafId);
        rafId = undefined;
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
