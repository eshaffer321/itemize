import type { JSX } from "@solidjs/web";
import { Show } from "solid-js";
import spotBalanced from "../assets/spot-balanced.webp";
import spotEmptySearch from "../assets/spot-empty-search.webp";
import spotSyncReady from "../assets/spot-sync-ready.webp";

export type EmptyLedgerVariant = "balanced" | "sync" | "search";

interface SpotArtSpec {
  src: string;
  width: number;
  height: number;
  compactWidth: number;
  compactHeight: number;
}

const SPOT_ART: Record<EmptyLedgerVariant, SpotArtSpec> = {
  balanced: {
    src: spotBalanced,
    width: 224,
    height: 140,
    compactWidth: 168,
    compactHeight: 105,
  },
  sync: {
    src: spotSyncReady,
    width: 224,
    height: 140,
    compactWidth: 168,
    compactHeight: 105,
  },
  search: {
    src: spotEmptySearch,
    width: 192,
    height: 120,
    compactWidth: 152,
    compactHeight: 95,
  },
};

export function resolveEmptySpotAsset(variant: EmptyLedgerVariant): string {
  return SPOT_ART[variant].src;
}

export function EmptyLedgerState(props: {
  variant?: EmptyLedgerVariant;
  title?: string;
  message: string;
  compact?: boolean;
  action?: JSX.Element;
}) {
  const art = () => SPOT_ART[props.variant ?? "balanced"];

  return (
    <div class={["empty-ledger", { "empty-ledger-compact": Boolean(props.compact) }]}>
      <img
        class="empty-ledger-art"
        src={art().src}
        alt=""
        width={props.compact ? art().compactWidth : art().width}
        height={props.compact ? art().compactHeight : art().height}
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
