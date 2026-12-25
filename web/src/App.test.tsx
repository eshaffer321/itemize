import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import type { StatusResponse } from "./types.generated";

let dispose: (() => void) | undefined;

const sampleStatus: StatusResponse = {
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

afterEach(() => {
  dispose?.();
  dispose = undefined;
  document.body.replaceChildren();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("App", () => {
  it("shows loading fallback and then renders the status JSON payload", async () => {
    let resolveFetch!: (res: Response) => void;
    const pending = new Promise<Response>((resolve) => {
      resolveFetch = resolve;
    });
    vi.stubGlobal("fetch", vi.fn().mockReturnValue(pending));

    const container = document.createElement("div");
    document.body.append(container);
    dispose = render(() => <App />, container);
    flush();

    expect(container.textContent).toContain("Loading…");

    resolveFetch(
      new Response(JSON.stringify(sampleStatus), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    );

    await vi.waitFor(() => {
      flush();
      const pre = container.querySelector("pre");
      expect(pre?.textContent).toBe(JSON.stringify(sampleStatus, null, 2));
    });
  });

  it("renders error alert on failure and retries when clicking Retry", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ code: "internal_error", message: "storage failed" }), {
          status: 500,
          statusText: "Internal Server Error",
          headers: { "Content-Type": "application/json" },
        }),
      )
      .mockResolvedValueOnce(
        new Response(JSON.stringify(sampleStatus), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        }),
      );
    vi.stubGlobal("fetch", fetchMock);

    const container = document.createElement("div");
    document.body.append(container);
    dispose = render(() => <App />, container);

    await vi.waitFor(() => {
      flush();
      const alert = container.querySelector('[role="alert"]');
      expect(alert?.textContent).toContain("storage failed");
    });

    const retry = container.querySelector("button");
    expect(retry?.textContent).toBe("Retry");
    retry?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(fetchMock).toHaveBeenCalledTimes(2);
      expect(container.querySelector("pre")?.textContent).toBe(
        JSON.stringify(sampleStatus, null, 2),
      );
      expect(container.querySelector('[role="alert"]')).toBeNull();
    });
  });
});
