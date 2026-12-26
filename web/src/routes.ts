import type { Component } from "solid-js";
import { HealthView } from "./HealthView";
import { OrderDetailView } from "./views/orders/OrderDetailView";
import { OrdersView } from "./views/orders/OrdersView";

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
    path: "/orders",
    label: "Orders",
    nav: true,
    component: OrdersView,
  },
  {
    path: "/orders/:id",
    label: "Order detail",
    nav: false,
    component: OrderDetailView,
  },
];
