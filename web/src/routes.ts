import { type Component, lazy } from "solid-js";
import { HealthView } from "./HealthView";
import { matchRoute, registerRoutePrefetcher } from "./router";

export type NavGroupId = "reconcile" | "ledger" | "setup";

export interface RouteEntry {
  path: string;
  label: string;
  nav?: boolean;
  group?: NavGroupId;
  component: Component<{ params: Record<string, string> }>;
  preload?: () => Promise<unknown>;
}

const SyncView = lazy(() => import("./views/sync/SyncView"), { export: "SyncView" });
const UnmatchedView = lazy(() => import("./views/unmatched/UnmatchedView"), {
  export: "UnmatchedView",
});
const OrdersView = lazy(() => import("./views/orders/OrdersView"), { export: "OrdersView" });
const OrderDetailView = lazy(() => import("./views/orders/OrderDetailView"), {
  export: "OrderDetailView",
});
const TransactionsView = lazy(() => import("./views/transactions/TransactionsView"), {
  export: "TransactionsView",
});
const CacheView = lazy(() => import("./views/cache/CacheView"), { export: "CacheView" });
const ConnectView = lazy(() => import("./views/connect/ConnectView"), { export: "ConnectView" });
const OwnersView = lazy(() => import("./views/owners/OwnersView"), { export: "OwnersView" });

// Each feature slice adds only its route entry here.
// HealthView stays eager for instant initial `/` FCP; secondary views load in
// per-route chunks and warm on <Link> hover/focus via prefetchRoute().
export const routes: readonly RouteEntry[] = [
  {
    path: "/",
    label: "Health",
    nav: true,
    group: "reconcile",
    component: HealthView,
  },
  {
    path: "/sync",
    label: "Sync",
    nav: true,
    group: "reconcile",
    component: SyncView,
    preload: SyncView.preload,
  },
  {
    path: "/unmatched",
    label: "Unmatched",
    nav: true,
    group: "reconcile",
    component: UnmatchedView,
    preload: UnmatchedView.preload,
  },
  {
    path: "/orders",
    label: "Orders",
    nav: true,
    group: "ledger",
    component: OrdersView,
    preload: OrdersView.preload,
  },
  {
    path: "/orders/:id",
    label: "Order detail",
    nav: false,
    component: OrderDetailView,
    preload: OrderDetailView.preload,
  },
  {
    path: "/transactions",
    label: "Transactions",
    nav: true,
    group: "ledger",
    component: TransactionsView,
    preload: TransactionsView.preload,
  },
  {
    path: "/cache",
    label: "Cache",
    nav: true,
    group: "ledger",
    component: CacheView,
    preload: CacheView.preload,
  },
  {
    path: "/connect",
    label: "Connect",
    nav: true,
    group: "setup",
    component: ConnectView,
    preload: ConnectView.preload,
  },
  {
    path: "/owners",
    label: "Owners",
    nav: true,
    group: "setup",
    component: OwnersView,
    preload: OwnersView.preload,
  },
];

const STATIC_PRELOADERS = new Map<string, () => Promise<unknown>>();
const DYNAMIC_PRELOADERS: Array<{ path: string; preload: () => Promise<unknown> }> = [];

for (const route of routes) {
  if (!route.preload) {
    continue;
  }
  if (route.path.includes(":")) {
    DYNAMIC_PRELOADERS.push({ path: route.path, preload: route.preload });
  } else {
    STATIC_PRELOADERS.set(route.path, route.preload);
  }
}

export function prefetchRoute(normalizedPathname: string): void {
  const staticPreload = STATIC_PRELOADERS.get(normalizedPathname);
  if (staticPreload) {
    void staticPreload().catch(() => {
      // Speculative hover/focus prefetch ignores transient failures; real navigation retries.
    });
    return;
  }
  for (const entry of DYNAMIC_PRELOADERS) {
    if (matchRoute(entry.path, normalizedPathname) !== null) {
      void entry.preload().catch(() => {
        // Speculative hover/focus prefetch ignores transient failures; real navigation retries.
      });
      return;
    }
  }
}

registerRoutePrefetcher(prefetchRoute);
