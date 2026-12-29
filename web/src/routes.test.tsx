import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import { clearStoredToken } from "./api";
import { navigate, prefetchPath, registerRoutePrefetcher } from "./router";
import { prefetchRoute, routes } from "./routes";
import type { DoctorResponse, OwnersListResponse, StatusResponse } from "./types.generated";

let dispose: (() => void) | undefined;

const minimalStatus: StatusResponse = {
  days: 30,
  last_runs: [],
  pending_orders: [],
  provisional_orders: [],
  failed_orders: [],
  counts: {
    pending: 0,
    provisional: 0,
    failed: 0,
    unmatched_open: 0,
    unmatched_stale: 0,
  },
  subsystems: {
    storage_ok: true,
    monarch_configured: true,
    llm_configured: true,
    sync_available: true,
  },
};

const minimalDoctor: DoctorResponse = {
  offline: true,
  timeout: "10s",
  healthy: true,
  checks: [],
  summary: { ok: 0, warn: 0, failed: 0, skipped: 0 },
};

const minimalOwners: OwnersListResponse = {
  household: {
    id: "hh-1",
    name: "Household",
    shared_value: "Shared",
    members: [
      {
        id: "u1",
        name: "Alex",
        display_name: "Alex",
        email: "alex@example.com",
        label: "Alex (alex@example.com)",
        config_value: "Alex",
      },
    ],
  },
  mappings: [],
};

function jsonResponse(body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });
}

afterEach(() => {
  dispose?.();
  dispose = undefined;
  document.body.replaceChildren();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  clearStoredToken();
  window.sessionStorage.clear();
  registerRoutePrefetcher(prefetchRoute);
  navigate("/", { replace: true });
  flush();
});

describe("lazy routes and prefetch", () => {
  it("keeps HealthView eager on / and code-splits all secondary routes with preloaders", () => {
    const health = routes.find((r) => r.path === "/");
    expect(health).toBeDefined();
    expect(health?.preload).toBeUndefined();

    const secondary = routes.filter((r) => r.path !== "/");
    expect(secondary).toHaveLength(8);
    for (const route of secondary) {
      expect(typeof route.preload).toBe("function");
    }
  });

  it("prefetches static and parameterized routes safely and ignores unknown paths", async () => {
    expect(() => prefetchRoute("/")).not.toThrow();
    expect(() => prefetchRoute("/does-not-exist")).not.toThrow();
    expect(() => prefetchPath("/orders/WMT-2026-88412")).not.toThrow();
    expect(() => prefetchPath("/orders/homedepot-refund%3AWN123")).not.toThrow();
    expect(() => prefetchPath("/owners")).not.toThrow();

    const ownersRoute = routes.find((r) => r.path === "/owners");
    const mod = await ownersRoute?.preload?.();
    expect(mod).toBeDefined();
  });

  it("warms lazy route chunks on nav hover and renders the destination view cleanly", async () => {
    const fetchMock = vi.fn((url: string) => {
      if (url === "/api/status") return Promise.resolve(jsonResponse(minimalStatus));
      if (url === "/api/doctor") return Promise.resolve(jsonResponse(minimalDoctor));
      if (url === "/api/owners") return Promise.resolve(jsonResponse(minimalOwners));
      throw new Error(`unexpected fetch URL: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const container = document.createElement("div");
    document.body.append(container);
    dispose = render(() => <App />, container);
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).toContain("Subsystems");
    });

    const ownersLink = container.querySelector<HTMLAnchorElement>(
      'nav[aria-label="Primary"] a[href="/owners"]',
    );
    expect(ownersLink).not.toBeNull();
    ownersLink?.dispatchEvent(new Event("pointerenter", { bubbles: true }));
    ownersLink?.dispatchEvent(
      new MouseEvent("click", { bubbles: true, cancelable: true, button: 0 }),
    );
    flush();

    await vi.waitFor(() => {
      flush();
      expect(container.textContent).not.toContain("Loading…");
      expect(container.textContent).not.toContain("Loading household owners…");
      expect(container.textContent).toContain("Household owners");
      expect(container.textContent).toContain("No retail targets configured yet.");
    });
    expect(ownersLink?.getAttribute("aria-current")).toBe("page");
  });
});
