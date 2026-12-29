import type { JSX } from "@solidjs/web";
import { Show } from "solid-js";
import { type BadgeTone, StatusIcon } from "./Icons";

export type { BadgeTone };

export function badgeClassToTone(cls: string): BadgeTone {
  switch (cls) {
    case "badge-ok":
      return "ok";
    case "badge-warn":
      return "warn";
    case "badge-fail":
      return "fail";
    default:
      return "muted";
  }
}

export function StatusBadge(props: {
  tone: BadgeTone;
  class?: string;
  showIcon?: boolean;
  children?: JSX.Element;
}) {
  return (
    <span class={["badge", `badge-${props.tone}`, props.class]}>
      <Show when={props.showIcon ?? true}>
        <StatusIcon tone={props.tone} class="badge-icon" />
      </Show>
      {props.children}
    </span>
  );
}
