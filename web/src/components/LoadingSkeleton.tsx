import { For } from "solid-js";

const CACHED_INDICES: readonly (readonly number[])[] = [
  [],
  [0],
  [0, 1],
  [0, 1, 2],
  [0, 1, 2, 3],
  [0, 1, 2, 3, 4],
  [0, 1, 2, 3, 4, 5],
];

function rowIndices(count: number): readonly number[] {
  const cached = CACHED_INDICES[count];
  if (cached) {
    return cached;
  }
  return Array.from({ length: Math.max(0, count) }, (_, i) => i);
}

export function LoadingSkeleton(props: { label?: string; rows?: number; compact?: boolean }) {
  const indices = () => rowIndices(props.rows ?? (props.compact ? 2 : 4));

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
