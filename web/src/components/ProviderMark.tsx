import { Show } from "solid-js";
import emblemMonarch from "../assets/emblem-monarch.webp";
import retailerAmazon from "../assets/retailer-amazon.webp";
import retailerCostco from "../assets/retailer-costco.webp";
import retailerHomedepot from "../assets/retailer-homedepot.webp";
import retailerTarget from "../assets/retailer-target.webp";
import retailerWalmart from "../assets/retailer-walmart.webp";

export type ProviderMarkSize = "sm" | "md" | "lg";

const PROVIDER_ASSETS: Record<string, string> = {
  walmart: retailerWalmart,
  costco: retailerCostco,
  amazon: retailerAmazon,
  target: retailerTarget,
  homedepot: retailerHomedepot,
  monarch: emblemMonarch,
};

const SIZE_PX: Record<ProviderMarkSize, number> = {
  sm: 20,
  md: 24,
  lg: 28,
};

export function normalizeProviderKey(raw: string | undefined): string {
  if (!raw) {
    return "";
  }
  const head = raw.trim().split(":")[0] ?? "";
  return head.toLowerCase().replace(/[\s_-]+/g, "");
}

export function resolveProviderAsset(raw: string | undefined): string | undefined {
  return PROVIDER_ASSETS[normalizeProviderKey(raw)];
}

export function ProviderMark(props: {
  provider: string | undefined;
  size?: ProviderMarkSize;
  class?: string;
}) {
  const size = () => props.size ?? "sm";
  const px = () => SIZE_PX[size()];
  const src = () => resolveProviderAsset(props.provider);

  return (
    <Show
      when={src()}
      fallback={
        <svg
          class={[
            "provider-mark",
            "provider-mark-fallback",
            `provider-mark-${size()}`,
            props.class,
          ]}
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          stroke-width="1.65"
          stroke-linecap="round"
          stroke-linejoin="round"
          aria-hidden="true"
        >
          <circle cx="12" cy="12" r="9.25" />
          <path d="M8.5 8.5H15.5V16L13.75 14.8L12 16L10.25 14.8L8.5 16V8.5Z" />
        </svg>
      }
    >
      {(assetUrl) => (
        <img
          class={["provider-mark", `provider-mark-${size()}`, props.class]}
          src={assetUrl()}
          alt=""
          width={px()}
          height={px()}
          decoding="async"
        />
      )}
    </Show>
  );
}
