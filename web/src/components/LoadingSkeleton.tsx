import { For } from "solid-js";

export function LoadingSkeleton(props: { label?: string; rows?: number; compact?: boolean }) {
  const indices = () => Array.from({ length: props.rows ?? (props.compact ? 2 : 4) }, (_, i) => i);

  return (
    <div
      role="status"
      class={["loading-skeleton", { "loading-skeleton-compact": Boolean(props.compact) }]}
    >
      <span class="loading-skeleton-label">{props.label ?? "Loading…"}</span>
      <div class="skeleton-bars" aria-hidden="true">
        <div class="skeleton-line skeleton-line-title" />
        <For each={indices()}>
          {(i) => (
            <div
              class={[
                "skeleton-line",
                i % 3 === 0
                  ? "skeleton-line-long"
                  : i % 3 === 1
                    ? "skeleton-line-mid"
                    : "skeleton-line-short",
              ]}
            />
          )}
        </For>
      </div>
    </div>
  );
}
