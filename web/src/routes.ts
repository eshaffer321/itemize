import type { Component } from "solid-js";
import { HealthView } from "./HealthView";
import { OwnersView } from "./views/owners/OwnersView";
import { TransactionsView } from "./views/transactions/TransactionsView";

export interface RouteEntry {
  path: string;
  label: string;
  nav?: boolean;
  component: Component<{ params: Record<string, string> }>;
}

// Each feature slice adds only its route entry here.
export const routes: readonly RouteEntry[] = [
  {
    path: "/",
    label: "Health",
    nav: true,
    component: HealthView,
  },
  {
    path: "/owners",
    label: "Owners",
    nav: true,
    component: OwnersView,
  },
  {
    path: "/transactions",
    label: "Transactions",
    nav: true,
    component: TransactionsView,
  },
];
