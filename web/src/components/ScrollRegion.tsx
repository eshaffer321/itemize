import type { JSX } from "@solidjs/web";
import { Show } from "solid-js";

export function ScrollRegion(props: {
  label: string;
  as?: "section" | "pre";
  class?: string;
  busy?: boolean;
  children?: JSX.Element;
}) {
  return (
    <Show
      when={props.as === "pre"}
      fallback={
        <section
          class={["table-wrap", props.class]}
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
        class={props.class}
        aria-label={props.label}
        // biome-ignore lint/a11y/noNoninteractiveTabindex: scrollable code blocks require keyboard focusability (WCAG 2.1 SC 2.1.1)
        tabindex={0}
      >
        <pre class="scroll-region-pre">{props.children}</pre>
      </section>
    </Show>
  );
}
