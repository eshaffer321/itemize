import type { Component } from "solid-js";
import { HealthView } from "./HealthView";
import { ConnectView } from "./views/connect/ConnectView";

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
  { path: "/connect", label: "Connect", nav: true, component: ConnectView },
];
