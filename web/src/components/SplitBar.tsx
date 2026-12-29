import { createMemo, createSignal, For, Show } from "solid-js";
import { formatCurrency } from "../format";

export interface SplitBarSegment {
  label: string;
  amount: number;
  count?: number;
}

export interface ComputedSplitSegment {
  index: number;
  label: string;
  amount: number;
  absAmount: number;
  percent: number;
  x: number;
  width: number;
  colorIndex: number;
  count?: number;
}

const PALETTE_SIZE = 6;
const VIEW_WIDTH = 1000;

function round2(n: number): number {
  return Math.round(n * 100) / 100;
}

export function computeSplitSegments(
  segments: readonly SplitBarSegment[],
  viewWidth = VIEW_WIDTH,
  gap = 4,
  minWidth = 14,
): ComputedSplitSegment[] {
  const n = segments.length;
  if (n === 0) {
    return [];
  }

  const absAmounts = segments.map((s) => (Number.isFinite(s.amount) ? Math.abs(s.amount) : 0));
  const total = absAmounts.reduce((sum, v) => sum + v, 0);

  if (n === 1) {
    const s = segments[0];
    if (!s) {
      return [];
    }
    return [
      {
        index: 0,
        label: s.label,
        amount: s.amount,
        absAmount: absAmounts[0] ?? 0,
        percent: total > 0 ? 100 : 0,
        x: 0,
        width: viewWidth,
        colorIndex: 0,
        count: s.count,
      },
    ];
  }

  const effectiveGap = Math.min(gap, (viewWidth * 0.25) / (n - 1));
  const usableWidth = viewWidth - effectiveGap * (n - 1);

  let widths: number[];
  if (total <= 0) {
    const equal = usableWidth / n;
    widths = segments.map(() => equal);
  } else {
    const effMin = Math.min(minWidth, usableWidth / n);
    const raw = absAmounts.map((a) => (a / total) * usableWidth);
    const clamped: boolean[] = raw.map((w, i) => (absAmounts[i] ?? 0) > 0 && w < effMin);
    const fixedSum = raw.reduce((acc, _w, i) => acc + (clamped[i] ? effMin : 0), 0);
    const flexRawSum = raw.reduce((acc, w, i) => acc + (clamped[i] ? 0 : w), 0);
    const remaining = Math.max(0, usableWidth - fixedSum);

    widths = raw.map((w, i) => {
      if (clamped[i]) {
        return effMin;
      }
      return flexRawSum > 0 ? (w / flexRawSum) * remaining : remaining / n;
    });
  }

  const result: ComputedSplitSegment[] = [];
  let cursor = 0;
  for (let i = 0; i < n; i++) {
    const s = segments[i];
    if (!s) {
      continue;
    }
    const isLast = i === n - 1;
    const x = round2(cursor);
    const width = isLast ? round2(Math.max(0, viewWidth - x)) : round2(widths[i] ?? 0);
    const absAmount = absAmounts[i] ?? 0;
    result.push({
      index: i,
      label: s.label,
      amount: s.amount,
      absAmount,
      percent: total > 0 ? (absAmount / total) * 100 : 0,
      x,
      width,
      colorIndex: i % PALETTE_SIZE,
      count: s.count,
    });
    cursor += (widths[i] ?? 0) + effectiveGap;
  }

  return result;
}

export function SplitBar(props: {
  segments: readonly SplitBarSegment[];
  compact?: boolean;
  label?: string;
  class?: string;
}) {
  const [hoveredIndex, setHoveredIndex] = createSignal<number | null>(null);
  const [pinnedIndex, setPinnedIndex] = createSignal<number | null>(null);
  const activeIndex = () => hoveredIndex() ?? pinnedIndex();

  const computed = createMemo(() => computeSplitSegments(props.segments));
  const barHeight = () => (props.compact ? 8 : 14);
  const barRadius = () => (props.compact ? 4 : 5);

  const ariaLabel = createMemo(() => {
    const prefix = props.label ?? "Split allocation";
    const parts = computed().map(
      (seg) => `${seg.label} ${formatCurrency(seg.amount)} (${seg.percent.toFixed(1)}%)`,
    );
    return parts.length > 0 ? `${prefix}: ${parts.join(", ")}` : prefix;
  });

  function handleTogglePin(index: number) {
    if (pinnedIndex() === index) {
      setPinnedIndex(null);
      setHoveredIndex((cur) => (cur === index ? null : cur));
    } else {
      setPinnedIndex(index);
    }
  }

  return (
    <Show when={computed().length > 0}>
      <div class={["split-bar", { "split-bar-compact": Boolean(props.compact) }, props.class]}>
        <svg
          class={["split-bar-svg", { "split-bar-svg-compact": Boolean(props.compact) }]}
          viewBox={`0 0 ${VIEW_WIDTH} ${barHeight()}`}
          preserveAspectRatio="none"
          role="img"
          aria-label={ariaLabel()}
        >
          <For each={computed()}>
            {(seg) => (
              <rect
                x={seg.x}
                y={0}
                width={seg.width}
                height={barHeight()}
                rx={barRadius()}
                class={[
                  "split-seg",
                  `split-seg-${seg.colorIndex}`,
                  {
                    "split-seg-active": activeIndex() === seg.index,
                    "split-seg-dimmed": activeIndex() !== null && activeIndex() !== seg.index,
                  },
                ]}
              />
            )}
          </For>
        </svg>

        <ul class="split-legend" aria-label="Split categories">
          <For each={computed()}>
            {(seg) => (
              <li>
                <button
                  type="button"
                  class={[
                    "split-legend-item",
                    {
                      "split-legend-active": activeIndex() === seg.index,
                      "split-legend-dimmed": activeIndex() !== null && activeIndex() !== seg.index,
                    },
                  ]}
                  aria-pressed={pinnedIndex() === seg.index ? "true" : "false"}
                  onMouseEnter={() => setHoveredIndex(seg.index)}
                  onMouseLeave={() => setHoveredIndex((cur) => (cur === seg.index ? null : cur))}
                  onFocus={() => setHoveredIndex(seg.index)}
                  onBlur={() => setHoveredIndex((cur) => (cur === seg.index ? null : cur))}
                  onClick={() => handleTogglePin(seg.index)}
                >
                  <span
                    class={["split-swatch", `split-swatch-${seg.colorIndex}`]}
                    aria-hidden="true"
                  />
                  <span class="split-legend-name">{seg.label}</span>
                  <span class="split-legend-amount tabular">{formatCurrency(seg.amount)}</span>
                  <span class="split-legend-pct tabular">{seg.percent.toFixed(1)}%</span>
                </button>
              </li>
            )}
          </For>
        </ul>
      </div>
    </Show>
  );
}
