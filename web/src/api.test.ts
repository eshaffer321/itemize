import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError, getDoctor, getJSON, getStatus } from "./api";
import {
  type DoctorCheckGroup,
  type DoctorCheckStatus,
  type DoctorResponse,
  ErrCodeMonarchAuthFailed,
  ErrCodeServiceUnavailable,
  ErrCodeUnauthorized,
  type StatusResponse,
} from "./types.generated";

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function jsonResponse(body: unknown, init?: ResponseInit): Response {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { "Content-Type": "application/json" },
    ...init,
  });
}

describe("api", () => {
  it("getJSON sends Accept: application/json and parses JSON responses", async () => {
    const payload = { ok: true, count: 3 };
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse(payload));
    vi.stubGlobal("fetch", fetchMock);

    const result = await getJSON<typeof payload>("/api/example");

    expect(result).toEqual(payload);
    expect(fetchMock).toHaveBeenCalledExactlyOnceWith("/api/example", {
      headers: { Accept: "application/json" },
    });
  });

  it("getJSON parses structured APIError JSON into ApiError", async () => {
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockResolvedValue(
          jsonResponse(
            { code: ErrCodeUnauthorized, message: "authentication required" },
            { status: 401, statusText: "Unauthorized" },
          ),
        ),
    );

    const err = await getJSON("/api/status").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect(err).toBeInstanceOf(Error);
    const apiErr = err as ApiError;
    expect(apiErr.name).toBe("ApiError");
    expect(apiErr.status).toBe(401);
    expect(apiErr.code).toBe(ErrCodeUnauthorized);
    expect(apiErr.message).toBe("authentication required");
  });

  it("getJSON distinguishes 502 monarch_auth_failed and 503 service_unavailable", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        jsonResponse(
          { code: ErrCodeMonarchAuthFailed, message: "Monarch session expired" },
          { status: 502, statusText: "Bad Gateway" },
        ),
      )
      .mockResolvedValueOnce(
        jsonResponse(
          { code: ErrCodeServiceUnavailable, message: "doctor diagnostics are not configured" },
          { status: 503, statusText: "Service Unavailable" },
        ),
      );
    vi.stubGlobal("fetch", fetchMock);

    const err502 = (await getJSON("/api/categories").catch((e: unknown) => e)) as ApiError;
    expect(err502).toBeInstanceOf(ApiError);
    expect(err502.status).toBe(502);
    expect(err502.code).toBe(ErrCodeMonarchAuthFailed);
    expect(err502.message).toBe("Monarch session expired");

    const err503 = (await getJSON("/api/doctor").catch((e: unknown) => e)) as ApiError;
    expect(err503).toBeInstanceOf(ApiError);
    expect(err503.status).toBe(503);
    expect(err503.code).toBe(ErrCodeServiceUnavailable);
    expect(err503.message).toBe("doctor diagnostics are not configured");
  });

  it("getJSON falls back to HTTP status text when error body is not JSON", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response("<html>502 Bad Gateway</html>", {
          status: 502,
          statusText: "Bad Gateway",
          headers: { "Content-Type": "text/html" },
        }),
      ),
    );

    const err = (await getJSON("/api/status").catch((e: unknown) => e)) as ApiError;
    expect(err).toBeInstanceOf(ApiError);
    expect(err.status).toBe(502);
    expect(err.code).toBe("");
    expect(err.message).toBe("502 Bad Gateway");
  });

  it("getJSON falls back to HTTP status code when statusText is empty and body is partial", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(new Response("", { status: 503, statusText: "" }))
      .mockResolvedValueOnce(jsonResponse({ code: "bad_request" }, { status: 400, statusText: "" }))
      .mockResolvedValueOnce(
        jsonResponse({ error: "unexpected shape" }, { status: 500, statusText: "Server Error" }),
      );
    vi.stubGlobal("fetch", fetchMock);

    const errEmpty = (await getJSON("/api/doctor").catch((e: unknown) => e)) as ApiError;
    expect(errEmpty.status).toBe(503);
    expect(errEmpty.code).toBe("");
    expect(errEmpty.message).toBe("HTTP 503");

    const errPartial = (await getJSON("/api/status").catch((e: unknown) => e)) as ApiError;
    expect(errPartial.status).toBe(400);
    expect(errPartial.code).toBe("bad_request");
    expect(errPartial.message).toBe("HTTP 400");

    const errOther = (await getJSON("/api/status").catch((e: unknown) => e)) as ApiError;
    expect(errOther.status).toBe(500);
    expect(errOther.code).toBe("");
    expect(errOther.message).toBe("500 Server Error");
  });

  it("getJSON propagates network failures without wrapping as ApiError", async () => {
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new TypeError("Failed to fetch")));

    const err = await getJSON("/api/status").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(TypeError);
    expect(err).not.toBeInstanceOf(ApiError);
    expect((err as Error).message).toBe("Failed to fetch");
  });

  it("getStatus requests /api/status and returns a typed StatusResponse", async () => {
    const status: StatusResponse = {
      days: 30,
      last_runs: [
        {
          provider: "costco",
          run_id: 42,
          started_at: "2026-12-24T12:00:00Z",
          completed_at: "2026-12-24T12:00:05Z",
          status: "completed",
          dry_run: false,
          orders_found: 3,
          orders_processed: 2,
          orders_skipped: 1,
          orders_errored: 0,
        },
      ],
      pending_orders: [],
      provisional_orders: [],
      failed_orders: [],
      counts: {
        pending: 0,
        provisional: 0,
        failed: 0,
        unmatched_open: 1,
        unmatched_stale: 0,
      },
      subsystems: {
        storage_ok: true,
        monarch_configured: true,
        llm_configured: true,
        sync_available: true,
      },
    };
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse(status));
    vi.stubGlobal("fetch", fetchMock);

    const result = await getStatus();

    expect(result).toEqual(status);
    expect(result.last_runs[0]?.provider).toBe("costco");
    expect(fetchMock).toHaveBeenCalledExactlyOnceWith("/api/status", {
      headers: { Accept: "application/json" },
    });
  });

  it("getDoctor omits offline=false by default and passes it only when offline is false", async () => {
    const doctor: DoctorResponse = {
      offline: true,
      timeout: "10s",
      healthy: true,
      checks: [
        {
          group: "core",
          key: "storage",
          name: "Storage",
          status: "ok",
          detail: "SQLite OK",
          duration_ms: 4,
        },
        {
          group: "providers",
          key: "costco",
          name: "Costco",
          status: "warn",
          detail: "Token expiring soon",
          fix: "Run itemize connect costco",
          duration_ms: 12,
        },
      ],
      summary: { ok: 1, warn: 1, failed: 0, skipped: 0 },
    };
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(jsonResponse(doctor))
      .mockResolvedValueOnce(jsonResponse(doctor))
      .mockResolvedValueOnce(jsonResponse({ ...doctor, offline: false }));
    vi.stubGlobal("fetch", fetchMock);

    const defaultRes = await getDoctor();
    const explicitOfflineRes = await getDoctor({ offline: true });
    const liveRes = await getDoctor({ offline: false });

    expect(defaultRes).toEqual(doctor);
    expect(explicitOfflineRes.offline).toBe(true);
    expect(liveRes.offline).toBe(false);
    expect(fetchMock).toHaveBeenNthCalledWith(1, "/api/doctor", {
      headers: { Accept: "application/json" },
    });
    expect(fetchMock).toHaveBeenNthCalledWith(2, "/api/doctor", {
      headers: { Accept: "application/json" },
    });
    expect(fetchMock).toHaveBeenNthCalledWith(3, "/api/doctor?offline=false", {
      headers: { Accept: "application/json" },
    });

    // Compile-time exhaustiveness proof for DoctorCheckStatus and DoctorCheckGroup unions.
    const statusLabel = (s: DoctorCheckStatus): string => {
      switch (s) {
        case "ok":
          return "OK";
        case "warn":
          return "Warn";
        case "skip":
          return "Skip";
        case "fail":
          return "Fail";
      }
    };
    const groupLabel = (g: DoctorCheckGroup): string => {
      switch (g) {
        case "core":
          return "Core";
        case "providers":
          return "Providers";
      }
    };
    expect(defaultRes.checks.map((c) => `${groupLabel(c.group)}:${statusLabel(c.status)}`)).toEqual(
      ["Core:OK", "Providers:Warn"],
    );
  });

  it("getDoctor resolves degraded 200 responses with healthy: false instead of throwing", async () => {
    const degraded: DoctorResponse = {
      offline: true,
      timeout: "10s",
      healthy: false,
      checks: [
        {
          group: "core",
          key: "storage",
          name: "Storage",
          status: "ok",
          detail: "SQLite OK",
          duration_ms: 3,
        },
        {
          group: "core",
          key: "monarch",
          name: "Monarch",
          status: "fail",
          detail: "Monarch credentials not configured",
          fix: "Run itemize connect monarch",
          duration_ms: 1,
        },
      ],
      summary: { ok: 1, warn: 0, failed: 1, skipped: 0 },
    };
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(jsonResponse(degraded)));

    const result = await getDoctor();

    expect(result).toEqual(degraded);
    expect(result.healthy).toBe(false);
    expect(result.summary.failed).toBe(1);
    expect(result.checks[1]?.status).toBe("fail");
    expect(result.checks[1]?.fix).toBe("Run itemize connect monarch");
  });
});
