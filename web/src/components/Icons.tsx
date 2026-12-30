import { Show } from "solid-js";
import type { ThemePreference } from "../theme";

export type BadgeTone = "ok" | "warn" | "fail" | "muted";

const DEFAULT_NAV_PATH = "M2.5 8A5.5 5.5 0 1 0 13.5 8A5.5 5.5 0 1 0 2.5 8M8 5.5V8L9.5 9.5";

const NAV_PATHS: Record<string, string> = {
  "/": "M2 8.5H4.5L6.2 4.2L9.2 11.8L11 8.5H14",
  "/sync":
    "M13 6.2A5.2 5.2 0 0 0 3.7 4.8M3.2 2.6V5.1H5.7M3 9.8A5.2 5.2 0 0 0 12.3 11.2M12.8 13.4V10.9H10.3",
  "/unmatched":
    "M6.4 9.6L4.9 11.1A2.2 2.2 0 0 1 1.8 8L3.3 6.5M9.6 6.4L11.1 4.9A2.2 2.2 0 0 1 14.2 8L12.7 9.5M5.5 3.5V5.2M10.5 10.8V12.5M3.5 5.5H5.2M10.8 10.5H12.5",
  "/orders":
    "M3.5 2.25H12.5V13.75L10.7 12.55L8.9 13.75L7.1 12.55L5.3 13.75L3.5 12.55V2.25ZM6 5.5H10M6 8H10M6 10.25H8.5",
  "/transactions":
    "M3.75 2.5H12.25A1.75 1.75 0 0 1 14 4.25V11.75A1.75 1.75 0 0 1 12.25 13.5H3.75A1.75 1.75 0 0 1 2 11.75V4.25A1.75 1.75 0 0 1 3.75 2.5ZM2 6H14M6 6V13.5M8.5 8.5H11.5M8.5 11H11.5",
  "/cache": "M2.5 8.2V3.5A1 1 0 0 1 3.5 2.5H8.2L13.5 7.8L8.2 13.1L2.5 8.2Z",
  "/connect":
    "M6 2.5V5.5M10 2.5V5.5M8 11.5V14M4.5 5.5H11.5V8A3.5 3.5 0 0 1 8 11.5A3.5 3.5 0 0 1 4.5 8V5.5Z",
  "/owners":
    "M3.75 5.25A2.25 2.25 0 1 0 8.25 5.25A2.25 2.25 0 1 0 3.75 5.25M9.45 5.75A1.75 1.75 0 1 0 12.95 5.75A1.75 1.75 0 1 0 9.45 5.75M2 13.25C2 10.9 3.8 9.5 6 9.5C8.2 9.5 10 10.9 10 13.25M10.5 9.75C12.3 9.95 14 11.1 14 13.25",
};

const THEME_PATHS: Record<ThemePreference, string> = {
  system:
    "M3.5 2.5H12.5A1.5 1.5 0 0 1 14 4V9.5A1.5 1.5 0 0 1 12.5 11H3.5A1.5 1.5 0 0 1 2 9.5V4A1.5 1.5 0 0 1 3.5 2.5ZM5.5 13.5H10.5M8 11V13.5",
  light:
    "M5.25 8A2.75 2.75 0 1 0 10.75 8A2.75 2.75 0 1 0 5.25 8M8 1.75V3.1M8 12.9V14.25M1.75 8H3.1M12.9 8H14.25M3.6 3.6L4.55 4.55M11.45 11.45L12.4 12.4M12.4 3.6L11.45 4.55M4.55 11.45L3.6 12.4",
  dark: "M12.8 9.6A5.25 5.25 0 0 1 6.4 3.2A5.4 5.4 0 1 0 12.8 9.6Z",
};

const STATUS_PATHS: Record<BadgeTone, string> = {
  ok: "M1.4 6A4.6 4.6 0 1 0 10.6 6A4.6 4.6 0 1 0 1.4 6M4.1 6.1L5.4 7.4L8.1 4.6",
  warn: "M6 1.8L10.6 9.8H1.4L6 1.8ZM6 4.7V6.8",
  fail: "M1.4 6A4.6 4.6 0 1 0 10.6 6A4.6 4.6 0 1 0 1.4 6M4.3 4.3L7.7 7.7M7.7 4.3L4.3 7.7",
  muted: "M2.6 6A3.4 3.4 0 1 0 9.4 6A3.4 3.4 0 1 0 2.6 6",
};

export function ChevronRightIcon(props: { class?: string }) {
  return (
    <svg
      class={props.class}
      viewBox="0 0 16 16"
      fill="none"
      stroke="currentColor"
      stroke-width="1.65"
      stroke-linecap="round"
      stroke-linejoin="round"
      aria-hidden="true"
    >
      <path d="M6 3.5L10.5 8L6 12.5" />
    </svg>
  );
}

export function NavIcon(props: { path: string; class?: string }) {
  return (
    <svg
      class={props.class}
      viewBox="0 0 16 16"
      fill="none"
      stroke="currentColor"
      stroke-width="1.5"
      stroke-linecap="round"
      stroke-linejoin="round"
      aria-hidden="true"
    >
      <path d={NAV_PATHS[props.path] ?? DEFAULT_NAV_PATH} />
      <Show when={props.path === "/cache"}>
        <circle cx="5.75" cy="5.75" r="0.85" fill="currentColor" stroke="none" />
      </Show>
    </svg>
  );
}

export function ThemeIcon(props: { mode: ThemePreference; class?: string }) {
  return (
    <svg
      class={props.class}
      viewBox="0 0 16 16"
      fill="none"
      stroke="currentColor"
      stroke-width="1.5"
      stroke-linecap="round"
      stroke-linejoin="round"
      aria-hidden="true"
    >
      <path d={THEME_PATHS[props.mode]} />
    </svg>
  );
}

export function StatusIcon(props: { tone: BadgeTone; class?: string }) {
  return (
    <svg
      class={props.class}
      viewBox="0 0 12 12"
      fill="none"
      stroke="currentColor"
      stroke-width="1.5"
      stroke-linecap="round"
      stroke-linejoin="round"
      aria-hidden="true"
    >
      <path d={STATUS_PATHS[props.tone]} />
      <Show when={props.tone === "warn"}>
        <circle cx="6" cy="8.45" r="0.6" fill="currentColor" stroke="none" />
      </Show>
    </svg>
  );
}
