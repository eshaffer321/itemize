import type { Component } from "solid-js";
import { HealthView } from "./HealthView";
import { CacheView } from "./views/cache/CacheView";
import { ConnectView } from "./views/connect/ConnectView";
import { OrderDetailView } from "./views/orders/OrderDetailView";
import { OrdersView } from "./views/orders/OrdersView";
import { OwnersView } from "./views/owners/OwnersView";
import { SyncView } from "./views/sync/SyncView";
import { TransactionsView } from "./views/transactions/TransactionsView";
import { UnmatchedView } from "./views/unmatched/UnmatchedView";

export type NavGroupId = "reconcile" | "ledger" | "setup";

export interface RouteEntry {
  path: string;
  label: string;
  nav?: boolean;
  group?: NavGroupId;
  component: Component<{ params: Record<string, string> }>;
}

// Each feature slice adds only its route entry here.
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
  },
  {
    path: "/unmatched",
    label: "Unmatched",
    nav: true,
    group: "reconcile",
    component: UnmatchedView,
  },
  {
    path: "/orders",
    label: "Orders",
    nav: true,
    group: "ledger",
    component: OrdersView,
  },
  {
    path: "/orders/:id",
    label: "Order detail",
    nav: false,
    component: OrderDetailView,
  },
  {
    path: "/transactions",
    label: "Transactions",
    nav: true,
    group: "ledger",
    component: TransactionsView,
  },
  {
    path: "/cache",
    label: "Cache",
    nav: true,
    group: "ledger",
    component: CacheView,
  },
  {
    path: "/connect",
    label: "Connect",
    nav: true,
    group: "setup",
    component: ConnectView,
  },
  {
    path: "/owners",
    label: "Owners",
    nav: true,
    group: "setup",
    component: OwnersView,
  },
];
