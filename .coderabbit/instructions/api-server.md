---
id: api-server
name: Single-User Local API Trust Model
paths:
  - "internal/api/**"
exclude:
  - "**/*_test.go"
---

`itemize serve` is a single-user local HTTP API (`127.0.0.1` default; non-loopback binds fail closed unless `ITEMIZE_API_TOKEN` is set or `-allow-insecure-remote` is passed). The HTTP admission layer (`middleware.LoopbackHost`, `middleware.CORS` with `SameOrigin` / `RequireSameSiteOrigin` CSRF and Fetch Metadata guards, and optional `middleware.BearerAuth`) is the security boundary; once admitted, the caller acts as the local operator.

## Must Flag
- **Admission & transport guard regressions**: Weakening `middleware.LoopbackHost` (DNS-rebinding protection), `middleware.CORS` (`Origin` / `Sec-Fetch-Site` admission on state-changing routes or `requiresSameSiteAdmission` live-upstream `GET` routes), `middleware.BearerAuth`, `middleware.Deadlines`, or fail-closed non-loopback bind checks in `Config.Validate` (`internal/api/server.go`).
- **Request-parsing & contract drift**: Bypassing `handlers.Base.DecodeJSONBody` (`Content-Type: application/json`, `http.MaxBytesReader`, `DisallowUnknownFields`, trailing-token rejection) or `handlers.Base` response/param helpers (`internal/api/handlers/base.go`), leaving request bodies unbounded, or diverging from `dto.APIError` (`internal/api/dto/errors.go`).
- **Secret & telemetry leaks**: Returning or logging raw Monarch cookies, API keys, OAuth tokens, or `ITEMIZE_API_TOKEN`, or recording raw URL paths, IDs, or query strings in telemetry outside the `apiRouteGroup` allowlist (`internal/api/server.go`).

## Explicitly Do NOT Flag
- Do NOT demand multi-tenant RBAC, per-user/per-provider authorization, or account-level ACL checks on admitted local operator reads or mutations (e.g., `/api/unmatched` list/dismiss/clear, `/api/orders`, `/api/sync`).
- Do NOT flag offline local-SQLite endpoints (e.g., `/api/orders`, `/api/items/search`, `/api/runs`, `/api/stats`, `/api/ledgers`, `/api/status`, `/api/unmatched`) for reading or mutating local SQLite state independently of live Monarch credentials or connectivity.
- Do NOT flag local `stderr` HTTP request logging (`middleware.Logging` logging `r.URL.Path` locally) as a remote telemetry leak; remote telemetry is governed separately by `apiRouteGroup`.
