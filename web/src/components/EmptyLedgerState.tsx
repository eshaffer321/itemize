import type { JSX } from "@solidjs/web";
import { Show } from "solid-js";
import spotLedgerBalanced from "../assets/spot-ledger-balanced.webp";

export function EmptyLedgerState(props: {
  title?: string;
  message: string;
  compact?: boolean;
  action?: JSX.Element;
}) {
  return (
    <div class={["empty-ledger", { "empty-ledger-compact": Boolean(props.compact) }]}>
      <img
        class="empty-ledger-art"
        src={spotLedgerBalanced}
        alt=""
        width={props.compact ? 168 : 224}
        height={props.compact ? 105 : 140}
        decoding="async"
      />
      <div class="empty-ledger-copy">
        <Show when={props.title}>{(title) => <p class="empty-ledger-title">{title()}</p>}</Show>
        <p class="empty-state">{props.message}</p>
        <Show when={props.action}>
          {(action) => <div class="empty-ledger-action">{action()}</div>}
        </Show>
      </div>
    </div>
  );
}
