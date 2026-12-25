import { render } from "@solidjs/web";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";

let dispose: (() => void) | undefined;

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

    const payload = { days: 30, subsystems: { storage_ok: true } };
    resolveFetch(
      new Response(JSON.stringify(payload), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    );

    await vi.waitFor(() => {
      flush();
      const pre = container.querySelector("pre");
      expect(pre?.textContent).toBe(JSON.stringify(payload, null, 2));
    });
  });

  it("renders error alert on failure and retries when clicking Retry", async () => {
    const recovered = { days: 30, subsystems: { storage_ok: true } };
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        new Response("boom", { status: 500, statusText: "Internal Server Error" }),
      )
      .mockResolvedValueOnce(
        new Response(JSON.stringify(recovered), {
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
      expect(alert?.textContent).toContain("/api/status: 500 Internal Server Error");
    });

    const retry = container.querySelector("button");
    expect(retry?.textContent).toBe("Retry");
    retry?.click();
    flush();

    await vi.waitFor(() => {
      flush();
      expect(fetchMock).toHaveBeenCalledTimes(2);
      expect(container.querySelector("pre")?.textContent).toBe(JSON.stringify(recovered, null, 2));
      expect(container.querySelector('[role="alert"]')).toBeNull();
    });
  });
});
