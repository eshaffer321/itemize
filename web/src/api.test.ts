import { afterEach, describe, expect, it, vi } from "vitest";
import { getJSON, getStatus } from "./api";

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("api", () => {
  it("getJSON sends Accept: application/json and parses JSON responses", async () => {
    const payload = { ok: true, count: 3 };
    const fetchMock = vi.fn().mockResolvedValue(
      new Response(JSON.stringify(payload), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    );
    vi.stubGlobal("fetch", fetchMock);

    const result = await getJSON<typeof payload>("/api/example");

    expect(result).toEqual(payload);
    expect(fetchMock).toHaveBeenCalledExactlyOnceWith("/api/example", {
      headers: { Accept: "application/json" },
    });
  });

  it("getJSON throws with path, status, and statusText on HTTP errors", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response("unauthorized", {
          status: 401,
          statusText: "Unauthorized",
        }),
      ),
    );

    await expect(getJSON("/api/status")).rejects.toThrow("/api/status: 401 Unauthorized");
  });

  it("getJSON propagates network failures", async () => {
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new TypeError("Failed to fetch")));

    await expect(getJSON("/api/status")).rejects.toThrow("Failed to fetch");
  });

  it("getStatus requests /api/status", async () => {
    const status = { days: 30, subsystems: { storage_ok: true } };
    const fetchMock = vi.fn().mockResolvedValue(
      new Response(JSON.stringify(status), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    );
    vi.stubGlobal("fetch", fetchMock);

    const result = await getStatus();

    expect(result).toEqual(status);
    expect(fetchMock).toHaveBeenCalledExactlyOnceWith("/api/status", {
      headers: { Accept: "application/json" },
    });
  });
});
