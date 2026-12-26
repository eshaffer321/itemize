import { afterEach, describe, expect, it, vi } from "vitest";
import {
  ApiError,
  clearStoredToken,
  deleteJSON,
  getDoctor,
  getJSON,
  getStatus,
  getStoredToken,
  isUnauthorizedError,
  postJSON,
  putJSON,
  requestJSON,
  setStoredToken,
  subscribeTokenChange,
  validateApiToken,
} from "./api";
import {
  type DoctorCheckGroup,
  type DoctorCheckStatus,
  type DoctorResponse,
  ErrCodeConflict,
  ErrCodeForbidden,
  ErrCodeMonarchAuthFailed,
  ErrCodeServiceUnavailable,
  ErrCodeUnauthorized,
  type StatusResponse,
} from "./types.generated";

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  clearStoredToken();
  window.sessionStorage.clear();
});

function jsonResponse(body: unknown, init?: ResponseInit): Response {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { "Content-Type": "application/json" },
    ...init,
  });
}

describe("token storage and validation", () => {
  it("trims whitespace, stores in sessionStorage only, and notifies subscribers", () => {
    const localSetItem = vi.fn();
    vi.stubGlobal("localStorage", { setItem: localSetItem });
    const onChange = vi.fn();
    const unsubscribe = subscribeTokenChange(onChange);

    const result = setStoredToken("  secret-token-123  ");
    expect(result).toEqual({ ok: true, token: "secret-token-123" });
    expect(getStoredToken()).toBe("secret-token-123");
    expect(window.sessionStorage.getItem("itemize.apiToken")).toBe("secret-token-123");
    expect(localSetItem).not.toHaveBeenCalled();
    expect(onChange).toHaveBeenCalledTimes(1);

    clearStoredToken();
    expect(getStoredToken()).toBeNull();
    expect(sessionStorage.getItem("itemize.apiToken")).toBeNull();
    expect(onChange).toHaveBeenCalledTimes(2);

    unsubscribe();
    setStoredToken("after-unsub");
    expect(onChange).toHaveBeenCalledTimes(2);
  });

  it("rejects empty, embedded-whitespace, and non-printable-ASCII tokens without writing storage", () => {
    const localSetItem = vi.fn();
    vi.stubGlobal("localStorage", { setItem: localSetItem });
    for (const bad of ["", "   ", "\t\n"]) {
      expect(validateApiToken(bad)).toEqual({ ok: false, error: "Enter an API token." });
      expect(setStoredToken(bad).ok).toBe(false);
    }
    for (const bad of ["tok en", "tok\ten", "tok\nen", "tok\ren"]) {
      expect(validateApiToken(bad)).toEqual({
        ok: false,
        error: "API token cannot contain whitespace.",
      });
      expect(setStoredToken(bad).ok).toBe(false);
    }
    for (const bad of ["tok\u0000en", "tok\u007fen", "toké"]) {
      expect(validateApiToken(bad)).toEqual({
        ok: false,
        error: "API token must contain only printable ASCII characters.",
      });
      expect(setStoredToken(bad).ok).toBe(false);
    }

    expect(getStoredToken()).toBeNull();
    expect(window.sessionStorage.length).toBe(0);
    expect(localSetItem).not.toHaveBeenCalled();
  });

  it("ignores corrupted or whitespace-padded sessionStorage entries", () => {
    sessionStorage.setItem("itemize.apiToken", " padded ");
    expect(getStoredToken()).toBeNull();

    sessionStorage.setItem("itemize.apiToken", "bad token");
    expect(getStoredToken()).toBeNull();

    sessionStorage.setItem("itemize.apiToken", "tok\u0000en");
    expect(getStoredToken()).toBeNull();
  });

  it("falls back to in-memory token when sessionStorage throws", () => {
    const brokenStorage = {
      getItem: () => {
        throw new DOMException("blocked", "SecurityError");
      },
      setItem: () => {
        throw new DOMException("blocked", "SecurityError");
      },
      removeItem: () => {
        throw new DOMException("blocked", "SecurityError");
      },
    };
    vi.stubGlobal("sessionStorage", brokenStorage);

    expect(setStoredToken("fallback-token")).toEqual({ ok: true, token: "fallback-token" });
    expect(getStoredToken()).toBe("fallback-token");

    clearStoredToken();
    expect(getStoredToken()).toBeNull();
  });

  it("uses in-memory fallback when setItem throws QuotaExceededError while getItem still succeeds", async () => {
    const quotaStorage = {
      getItem: vi.fn().mockReturnValue(null),
      setItem: vi.fn(() => {
        throw new DOMException("quota exceeded", "QuotaExceededError");
      }),
      removeItem: vi.fn(),
    };
    vi.stubGlobal("sessionStorage", quotaStorage);
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({ ok: true }));
    vi.stubGlobal("fetch", fetchMock);

    expect(setStoredToken("quota-fallback-token")).toEqual({
      ok: true,
      token: "quota-fallback-token",
    });
    expect(getStoredToken()).toBe("quota-fallback-token");

    await getJSON("/api/status");
    expect(fetchMock).toHaveBeenCalledExactlyOnceWith("/api/status", {
      headers: {
        Accept: "application/json",
        Authorization: "Bearer quota-fallback-token",
      },
    });

    clearStoredToken();
    expect(getStoredToken()).toBeNull();
    expect(quotaStorage.removeItem).toHaveBeenCalledWith("itemize.apiToken");
  });

  it("retains submitted token in memory if sessionStorage later becomes unreadable", async () => {
    let readable = true;
    const flakyStorage = {
      getItem: vi.fn(() => {
        if (!readable) {
          throw new DOMException("blocked", "SecurityError");
        }
        return "saved-before-lock";
      }),
      setItem: vi.fn(),
      removeItem: vi.fn(),
    };
    vi.stubGlobal("sessionStorage", flakyStorage);
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({ ok: true }));
    vi.stubGlobal("fetch", fetchMock);

    expect(setStoredToken("saved-before-lock").ok).toBe(true);
    readable = false;

    expect(getStoredToken()).toBe("saved-before-lock");
    await getJSON("/api/status");
    expect(fetchMock).toHaveBeenCalledExactlyOnceWith("/api/status", {
      headers: {
        Accept: "application/json",
        Authorization: "Bearer saved-before-lock",
      },
    });
  });

  it("suppresses stale sessionStorage reads after clearStoredToken when removeItem throws", async () => {
    let persisted: string | null = "stale-persisted-token";
    const stubbornStorage = {
      getItem: vi.fn(() => persisted),
      setItem: vi.fn((_k: string, v: string) => {
        persisted = v;
      }),
      removeItem: vi.fn(() => {
        throw new DOMException("blocked", "SecurityError");
      }),
    };
    vi.stubGlobal("sessionStorage", stubbornStorage);
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({ ok: true }));
    vi.stubGlobal("fetch", fetchMock);

    expect(getStoredToken()).toBe("stale-persisted-token");
    clearStoredToken();

    expect(getStoredToken()).toBeNull();
    await getJSON("/api/status");
    expect(fetchMock).toHaveBeenCalledExactlyOnceWith("/api/status", {
      headers: { Accept: "application/json" },
    });

    // Submitting a fresh token clears the suppressed state.
    expect(setStoredToken("fresh-after-clear").ok).toBe(true);
    expect(getStoredToken()).toBe("fresh-after-clear");
  });
});

describe("api", () => {
  it("getJSON omits Authorization header when no token is stored", async () => {
    const payload = { ok: true, count: 3 };
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse(payload));
    vi.stubGlobal("fetch", fetchMock);

    const result = await getJSON<typeof payload>("/api/example");

    expect(result).toEqual(payload);
    expect(fetchMock).toHaveBeenCalledExactlyOnceWith("/api/example", {
      headers: { Accept: "application/json" },
    });
  });

  it("getJSON attaches Authorization: Bearer when a token is stored", async () => {
    setStoredToken("my-secret-token");
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({ ok: true }));
    vi.stubGlobal("fetch", fetchMock);

    await getJSON("/api/example");

    expect(fetchMock).toHaveBeenCalledExactlyOnceWith("/api/example", {
      headers: {
        Accept: "application/json",
        Authorization: "Bearer my-secret-token",
      },
    });
  });

  it("getJSON parses 401 unauthorized without stored token as tokenRejected: false", async () => {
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
    expect(isUnauthorizedError(err)).toBe(true);
    const apiErr = err as ApiError;
    expect(apiErr.name).toBe("ApiError");
    expect(apiErr.status).toBe(401);
    expect(apiErr.code).toBe(ErrCodeUnauthorized);
    expect(apiErr.message).toBe("authentication required");
    expect(apiErr.tokenRejected).toBe(false);
  });

  it("getJSON clears stored token and flags tokenRejected when 401 unauthorized rejects a sent token", async () => {
    setStoredToken("stale-token");
    const onChange = vi.fn();
    const unsubscribe = subscribeTokenChange(onChange);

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

    const err = (await getJSON("/api/status").catch((e: unknown) => e)) as ApiError;
    unsubscribe();

    expect(isUnauthorizedError(err)).toBe(true);
    expect(err.tokenRejected).toBe(true);
    expect(getStoredToken()).toBeNull();
    expect(sessionStorage.getItem("itemize.apiToken")).toBeNull();
    expect(onChange).toHaveBeenCalledTimes(1);
  });

  it("getJSON does not wipe a newer token when an older in-flight request returns 401", async () => {
    setStoredToken("old-token");
    let rejectOldFetch!: (res: Response) => void;
    const oldPending = new Promise<Response>((resolve) => {
      rejectOldFetch = resolve;
    });
    vi.stubGlobal("fetch", vi.fn().mockReturnValue(oldPending));

    const reqPromise = getJSON("/api/status").catch((e: unknown) => e);
    setStoredToken("fresh-token");

    rejectOldFetch(
      jsonResponse(
        { code: ErrCodeUnauthorized, message: "authentication required" },
        { status: 401, statusText: "Unauthorized" },
      ),
    );

    const err = (await reqPromise) as ApiError;
    expect(err.tokenRejected).toBe(true);
    expect(getStoredToken()).toBe("fresh-token");
    expect(sessionStorage.getItem("itemize.apiToken")).toBe("fresh-token");
  });

  it("getJSON distinguishes 502 monarch_auth_failed and 503 service_unavailable without clearing stored token", async () => {
    setStoredToken("valid-api-token");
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
    expect(isUnauthorizedError(err502)).toBe(false);
    expect(err502.tokenRejected).toBe(false);
    expect(err502.status).toBe(502);
    expect(err502.code).toBe(ErrCodeMonarchAuthFailed);
    expect(err502.message).toBe("Monarch session expired");
    expect(getStoredToken()).toBe("valid-api-token");

    const err503 = (await getJSON("/api/doctor").catch((e: unknown) => e)) as ApiError;
    expect(err503).toBeInstanceOf(ApiError);
    expect(isUnauthorizedError(err503)).toBe(false);
    expect(err503.tokenRejected).toBe(false);
    expect(err503.status).toBe(503);
    expect(err503.code).toBe(ErrCodeServiceUnavailable);
    expect(err503.message).toBe("doctor diagnostics are not configured");
    expect(getStoredToken()).toBe("valid-api-token");
  });

  it("getJSON does not treat non-JSON 401 without code=unauthorized as token rejection", async () => {
    setStoredToken("valid-api-token");
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(new Response("Proxy auth required", { status: 401 })),
    );

    const err = (await getJSON("/api/status").catch((e: unknown) => e)) as ApiError;
    expect(err).toBeInstanceOf(ApiError);
    expect(isUnauthorizedError(err)).toBe(false);
    expect(err.tokenRejected).toBe(false);
    expect(getStoredToken()).toBe("valid-api-token");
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

  it("postJSON and putJSON always send Content-Type: application/json including empty bodies", async () => {
    setStoredToken("mut-token");
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(jsonResponse({ ok: true }))
      .mockResolvedValueOnce(jsonResponse({ started: true }))
      .mockResolvedValueOnce(jsonResponse({ updated: true }))
      .mockResolvedValueOnce(jsonResponse({ cleared: true }));
    vi.stubGlobal("fetch", fetchMock);

    await expect(postJSON("/api/learn")).resolves.toEqual({ ok: true });
    await expect(postJSON("/api/sync", { provider: "costco", dry_run: true })).resolves.toEqual({
      started: true,
    });
    await expect(putJSON("/api/owners/costco", { owner: "Shared" })).resolves.toEqual({
      updated: true,
    });
    await expect(putJSON("/api/owners/costco")).resolves.toEqual({ cleared: true });

    expect(fetchMock).toHaveBeenNthCalledWith(1, "/api/learn", {
      method: "POST",
      headers: {
        Accept: "application/json",
        Authorization: "Bearer mut-token",
        "Content-Type": "application/json",
      },
      body: "{}",
    });
    expect(fetchMock).toHaveBeenNthCalledWith(2, "/api/sync", {
      method: "POST",
      headers: {
        Accept: "application/json",
        Authorization: "Bearer mut-token",
        "Content-Type": "application/json",
      },
      body: JSON.stringify({ provider: "costco", dry_run: true }),
    });
    expect(fetchMock).toHaveBeenNthCalledWith(3, "/api/owners/costco", {
      method: "PUT",
      headers: {
        Accept: "application/json",
        Authorization: "Bearer mut-token",
        "Content-Type": "application/json",
      },
      body: JSON.stringify({ owner: "Shared" }),
    });
    expect(fetchMock).toHaveBeenNthCalledWith(4, "/api/owners/costco", {
      method: "PUT",
      headers: {
        Accept: "application/json",
        Authorization: "Bearer mut-token",
        "Content-Type": "application/json",
      },
      body: "{}",
    });
  });

  it("deleteJSON omits Content-Type by default and includes JSON when a body is supplied", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(jsonResponse({ deleted: 1 }))
      .mockResolvedValueOnce(jsonResponse({ deleted: 2 }));
    vi.stubGlobal("fetch", fetchMock);

    await expect(deleteJSON("/api/cache?key=milk")).resolves.toEqual({ deleted: 1 });
    await expect(deleteJSON("/api/cache", { body: { key: "eggs" } })).resolves.toEqual({
      deleted: 2,
    });

    expect(fetchMock).toHaveBeenNthCalledWith(1, "/api/cache?key=milk", {
      method: "DELETE",
      headers: { Accept: "application/json" },
    });
    expect(fetchMock).toHaveBeenNthCalledWith(2, "/api/cache", {
      method: "DELETE",
      headers: {
        Accept: "application/json",
        "Content-Type": "application/json",
      },
      body: JSON.stringify({ key: "eggs" }),
    });
  });

  it("forwards AbortSignal and propagates abort errors untouched", async () => {
    const controller = new AbortController();
    const abortErr = new DOMException("aborted", "AbortError");
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(jsonResponse({ ok: true }))
      .mockRejectedValueOnce(abortErr);
    vi.stubGlobal("fetch", fetchMock);

    await expect(
      postJSON("/api/learn", { dry_run: true }, { signal: controller.signal }),
    ).resolves.toEqual({
      ok: true,
    });
    expect(fetchMock).toHaveBeenNthCalledWith(1, "/api/learn", {
      method: "POST",
      headers: {
        Accept: "application/json",
        "Content-Type": "application/json",
      },
      body: JSON.stringify({ dry_run: true }),
      signal: controller.signal,
    });

    const err = await requestJSON("/api/status", { signal: controller.signal }).catch(
      (e: unknown) => e,
    );
    expect(err).toBe(abortErr);
    expect(err).not.toBeInstanceOf(ApiError);
  });

  it("handles 204 No Content and empty 200 responses when allowEmpty is enabled", async () => {
    const noContent = new Response(null, { status: 204 });
    const jsonSpy = vi.spyOn(noContent, "json");
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(noContent)
      .mockResolvedValueOnce(new Response("", { status: 200 }))
      .mockResolvedValueOnce(jsonResponse({ ok: true }));
    vi.stubGlobal("fetch", fetchMock);

    await expect(deleteJSON<void>("/api/sync/job-1")).resolves.toBeUndefined();
    expect(jsonSpy).not.toHaveBeenCalled();
    await expect(
      postJSON<void>("/api/cache/clear", {}, { allowEmpty: true }),
    ).resolves.toBeUndefined();
    await expect(
      postJSON<{ ok: boolean }>("/api/cache/clear", {}, { allowEmpty: true }),
    ).resolves.toEqual({ ok: true });
  });

  it("clears token on mutation 401 unauthorized while preserving it on 403, 409, 502, and 503", async () => {
    setStoredToken("active-token");
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        jsonResponse(
          { code: ErrCodeForbidden, message: "loopback required" },
          { status: 403, statusText: "Forbidden" },
        ),
      )
      .mockResolvedValueOnce(
        jsonResponse(
          { code: ErrCodeConflict, message: "sync already running" },
          { status: 409, statusText: "Conflict" },
        ),
      )
      .mockResolvedValueOnce(
        jsonResponse(
          { code: ErrCodeMonarchAuthFailed, message: "Monarch expired" },
          { status: 502, statusText: "Bad Gateway" },
        ),
      )
      .mockResolvedValueOnce(
        jsonResponse(
          { code: ErrCodeServiceUnavailable, message: "unavailable" },
          { status: 503, statusText: "Service Unavailable" },
        ),
      )
      .mockResolvedValueOnce(
        jsonResponse(
          { code: ErrCodeUnauthorized, message: "authentication required" },
          { status: 401, statusText: "Unauthorized" },
        ),
      );
    vi.stubGlobal("fetch", fetchMock);

    const err403 = (await postJSON("/api/auth/openai/start").catch((e: unknown) => e)) as ApiError;
    expect(err403.status).toBe(403);
    expect(err403.code).toBe(ErrCodeForbidden);
    expect(err403.tokenRejected).toBe(false);
    expect(getStoredToken()).toBe("active-token");

    const err409 = (await postJSON("/api/sync").catch((e: unknown) => e)) as ApiError;
    expect(err409.status).toBe(409);
    expect(err409.code).toBe(ErrCodeConflict);
    expect(err409.tokenRejected).toBe(false);
    expect(getStoredToken()).toBe("active-token");

    const err502 = (await putJSON("/api/owners/costco", { owner: "Shared" }).catch(
      (e: unknown) => e,
    )) as ApiError;
    expect(err502.status).toBe(502);
    expect(err502.code).toBe(ErrCodeMonarchAuthFailed);
    expect(isUnauthorizedError(err502)).toBe(false);
    expect(getStoredToken()).toBe("active-token");

    const err503 = (await deleteJSON("/api/cache").catch((e: unknown) => e)) as ApiError;
    expect(err503.status).toBe(503);
    expect(err503.code).toBe(ErrCodeServiceUnavailable);
    expect(getStoredToken()).toBe("active-token");

    const err401 = (await postJSON("/api/learn").catch((e: unknown) => e)) as ApiError;
    expect(err401.status).toBe(401);
    expect(err401.tokenRejected).toBe(true);
    expect(getStoredToken()).toBeNull();
  });
});
