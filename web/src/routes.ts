import type { Component } from "solid-js";
import { HealthView } from "./HealthView";
import { CacheView } from "./views/cache/CacheView";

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
  { path: "/cache", label: "Cache", nav: true, component: CacheView },
];
