import { Match, Switch } from "solid-js";
import type { ThemePreference } from "../theme";

export type BadgeTone = "ok" | "warn" | "fail" | "muted";

export function BrandSealIcon(props: { class?: string }) {
  return (
    <svg class={props.class} viewBox="0 0 32 32" fill="none" aria-hidden="true">
      <rect class="brand-seal-bg" x="2" y="2" width="28" height="28" rx="8" />
      <rect
        class="brand-seal-rim"
        x="2.75"
        y="2.75"
        width="26.5"
        height="26.5"
        rx="7.25"
        stroke-width="1.5"
      />
      <path
        class="brand-seal-paper"
        d="M9.5 7.5H22.5V24.2L20.33 22.8L18.16 24.2L16 22.8L13.84 24.2L11.67 22.8L9.5 24.2V7.5Z"
      />
      <rect class="brand-seal-bar-primary" x="12" y="11" width="8" height="2" rx="1" />
      <rect class="brand-seal-bar-accent" x="12" y="14.75" width="5.5" height="2" rx="1" />
      <rect class="brand-seal-bar-secondary" x="12" y="18.5" width="7" height="2" rx="1" />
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
      <Switch
        fallback={
          <>
            <circle cx="8" cy="8" r="5.5" />
            <path d="M8 5.5V8L9.5 9.5" />
          </>
        }
      >
        <Match when={props.path === "/"}>
          <path d="M2 8.5H4.5L6.2 4.2L9.2 11.8L11 8.5H14" />
        </Match>
        <Match when={props.path === "/sync"}>
          <path d="M13 6.2A5.2 5.2 0 0 0 3.7 4.8" />
          <path d="M3.2 2.6V5.1H5.7" />
          <path d="M3 9.8A5.2 5.2 0 0 0 12.3 11.2" />
          <path d="M12.8 13.4V10.9H10.3" />
        </Match>
        <Match when={props.path === "/unmatched"}>
          <path d="M6.4 9.6L4.9 11.1A2.2 2.2 0 0 1 1.8 8L3.3 6.5" />
          <path d="M9.6 6.4L11.1 4.9A2.2 2.2 0 0 1 14.2 8L12.7 9.5" />
          <path d="M5.5 3.5V5.2" />
          <path d="M10.5 10.8V12.5" />
          <path d="M3.5 5.5H5.2" />
          <path d="M10.8 10.5H12.5" />
        </Match>
        <Match when={props.path === "/orders"}>
          <path d="M3.5 2.25H12.5V13.75L10.7 12.55L8.9 13.75L7.1 12.55L5.3 13.75L3.5 12.55V2.25Z" />
          <path d="M6 5.5H10" />
          <path d="M6 8H10" />
          <path d="M6 10.25H8.5" />
        </Match>
        <Match when={props.path === "/transactions"}>
          <rect x="2" y="2.5" width="12" height="11" rx="1.75" />
          <path d="M2 6H14" />
          <path d="M6 6V13.5" />
          <path d="M8.5 8.5H11.5" />
          <path d="M8.5 11H11.5" />
        </Match>
        <Match when={props.path === "/cache"}>
          <path d="M2.5 8.2V3.5A1 1 0 0 1 3.5 2.5H8.2L13.5 7.8L8.2 13.1L2.5 8.2Z" />
          <circle cx="5.75" cy="5.75" r="0.85" fill="currentColor" stroke="none" />
        </Match>
        <Match when={props.path === "/connect"}>
          <path d="M6 2.5V5.5" />
          <path d="M10 2.5V5.5" />
          <path d="M4.5 5.5H11.5V8A3.5 3.5 0 0 1 8 11.5A3.5 3.5 0 0 1 4.5 8V5.5Z" />
          <path d="M8 11.5V14" />
        </Match>
        <Match when={props.path === "/owners"}>
          <circle cx="6" cy="5.25" r="2.25" />
          <path d="M2 13.25C2 10.9 3.8 9.5 6 9.5C8.2 9.5 10 10.9 10 13.25" />
          <circle cx="11.2" cy="5.75" r="1.75" />
          <path d="M10.5 9.75C12.3 9.95 14 11.1 14 13.25" />
        </Match>
      </Switch>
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
      <Switch>
        <Match when={props.mode === "system"}>
          <rect x="2" y="2.5" width="12" height="8.5" rx="1.5" />
          <path d="M5.5 13.5H10.5" />
          <path d="M8 11V13.5" />
        </Match>
        <Match when={props.mode === "light"}>
          <circle cx="8" cy="8" r="2.75" />
          <path d="M8 1.75V3.1" />
          <path d="M8 12.9V14.25" />
          <path d="M1.75 8H3.1" />
          <path d="M12.9 8H14.25" />
          <path d="M3.6 3.6L4.55 4.55" />
          <path d="M11.45 11.45L12.4 12.4" />
          <path d="M12.4 3.6L11.45 4.55" />
          <path d="M4.55 11.45L3.6 12.4" />
        </Match>
        <Match when={props.mode === "dark"}>
          <path d="M12.8 9.6A5.25 5.25 0 0 1 6.4 3.2A5.4 5.4 0 1 0 12.8 9.6Z" />
        </Match>
      </Switch>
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
      <Switch>
        <Match when={props.tone === "ok"}>
          <circle cx="6" cy="6" r="4.6" />
          <path d="M4.1 6.1L5.4 7.4L8.1 4.6" />
        </Match>
        <Match when={props.tone === "warn"}>
          <path d="M6 1.8L10.6 9.8H1.4L6 1.8Z" />
          <path d="M6 4.7V6.8" />
          <circle cx="6" cy="8.45" r="0.6" fill="currentColor" stroke="none" />
        </Match>
        <Match when={props.tone === "fail"}>
          <circle cx="6" cy="6" r="4.6" />
          <path d="M4.3 4.3L7.7 7.7" />
          <path d="M7.7 4.3L4.3 7.7" />
        </Match>
        <Match when={props.tone === "muted"}>
          <circle cx="6" cy="6" r="3.4" />
        </Match>
      </Switch>
    </svg>
  );
}
