import { Show } from "solid-js";
import { StatusIcon } from "./Icons";
import "./ConfidencePill.css";

export type ConfidenceTier = "high" | "medium" | "low" | "unknown";

export function classifyConfidence(
  value: number | undefined,
  opts?: { unknown?: boolean; needsReview?: boolean },
): ConfidenceTier {
  if (opts?.unknown) {
    return "unknown";
  }
  if (value === undefined || !Number.isFinite(value)) {
    return "unknown";
  }
  if (opts?.needsReview || value < 0.8) {
    return "low";
  }
  if (value >= 0.9) {
    return "high";
  }
  return "medium";
}

function formatConfidenceText(
  value: number | undefined,
  unknown: boolean | undefined,
  format: "percent" | "decimal",
): string {
  if (unknown) {
    return "unknown";
  }
  if (value === undefined || !Number.isFinite(value)) {
    return "—";
  }
  if (format === "decimal") {
    return value.toFixed(2);
  }
  return `${Math.round(value * 100)}%`;
}

export function ConfidencePill(props: {
  value: number | undefined;
  unknown?: boolean;
  needsReview?: boolean;
  format?: "percent" | "decimal";
  class?: string;
}) {
  const hasValue = () =>
    Boolean(props.unknown) || (props.value !== undefined && Number.isFinite(props.value));
  const tier = () =>
    classifyConfidence(props.value, {
      unknown: props.unknown,
      needsReview: props.needsReview,
    });
  const text = () => formatConfidenceText(props.value, props.unknown, props.format ?? "percent");

  return (
    <Show when={hasValue()} fallback={<span class="meta-label">—</span>}>
      <span class={["confidence-pill", `confidence-pill-${tier()}`, props.class]}>
        <span class="confidence-meter" aria-hidden="true">
          <span class="confidence-bar" />
          <span class="confidence-bar" />
          <span class="confidence-bar" />
          <span class="confidence-bar" />
        </span>
        <Show when={tier() === "low"}>
          <StatusIcon tone="warn" class="confidence-warn-icon" />
        </Show>
        <span class="tabular">{text()}</span>
      </span>
    </Show>
  );
}
