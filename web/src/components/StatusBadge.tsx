import type { JSX } from "@solidjs/web";
import { Show } from "solid-js";
import { type BadgeTone, StatusIcon } from "./Icons";

export type { BadgeTone };
export type BadgeVariant = "inline" | "pill";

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

export function defaultBadgeVariant(tone: BadgeTone): BadgeVariant {
  return tone === "warn" || tone === "fail" ? "pill" : "inline";
}

export function StatusBadge(props: {
  tone: BadgeTone;
  variant?: BadgeVariant;
  class?: string;
  showIcon?: boolean;
  children?: JSX.Element;
}) {
  const variant = () => props.variant ?? defaultBadgeVariant(props.tone);

  return (
    <span class={["badge", `badge-${props.tone}`, `badge-${variant()}`, props.class]}>
      <Show when={props.showIcon ?? true}>
        <StatusIcon tone={props.tone} class="badge-icon" />
      </Show>
      {props.children}
    </span>
  );
}
