---
id: anti-slop
name: Anti-AI-Slop & Repo Coherence
paths:
  - "**/*.go"
  - "scripts/**/*.sh"
exclude:
  - "**/*_test.go"
  - "internal/infrastructure/storage/mock.go"
  - "examples/**"
---

Audit changes as a skeptical Staff Engineer. Flag only concrete failure modes, architectural drift, or measurable maintenance costs.

## 1. Global Coherence & Pattern Drift
Flag code that solves an already-solved problem in a divergent way instead of reusing the repository's existing mechanism. Every pattern-drift finding MUST cite the existing counterpart path in this repo:
- **Structured logging**: Use `*slog.Logger` built via `internal/infrastructure/logging` (`WithSystem`, `CLIOptions`, `ServeOptions`). Log by level (`Debug`/`Info`/`Warn`/`Error`), never `if opts.Verbose { logger.Info(...) }`, never `log.Print*` or `fmt.Print*` for diagnostics, and keep logs on `stderr` so `stdout` stays clean for CLI/JSON reports.
- **LLM errors, retries & backend wiring**: Reuse `internal/adapters/clients/llmerr` (`APIError`, `IsRetryable`, `ParseRetryAfter`) and `internal/adapters/clients/llmretry` (`Do`, `DoWithOptions`), and register/resolve backends through `backendSpecs` / `ResolveBackendWithStore` in `internal/adapters/clients/backends.go`. Flag ad-hoc HTTP retry loops, duplicate `Retry-After` parsers, or parallel provider switch statements.
- **HTTP transport & URL security**: Reuse `internal/adapters/clients/httpsec` (`IsLoopbackHost`, `NewSafeClient`, `WrapSafeClient`, `CheckSafeRedirect`, `SecureEndpointURL`, `FormatEndpoint`, `SanitizeTransportError`). Flag bare `&http.Client{}` on credential-bearing adapters or ad-hoc redirect guards, loopback checks, endpoint redactors, or `*url.Error` sanitizers, except redactors/sanitizers that enforce a stricter contract (e.g. stripping URL paths or free-form error text in `internal/infrastructure/credentials`, `internal/cli/auth.go`, or `internal/adapters/providers/homedepot/errors.go`).
- **Monarch adapter, retries & error wrapping**: Reuse `clients.MonarchAdapter` and `clients.IsRetryableMonarchError` (`internal/adapters/clients/monarch.go`) alongside `clients.WrapMonarchError` (`internal/adapters/clients/clients.go`). Flag new per-package Monarch SDK wrapper structs or duplicate retry loops for overlapping operations (`GetTransaction`, `GetSplits`, `UpdateTransaction`, `UpdateSplits`, `SetTransactionTags`, `ListTags`, `CreateTag`, `GetHousehold`, `QueryTransactions`, `ListCategories`), while keeping narrow consumer-side interfaces (`undo.MonarchAPI`, `learn.MonarchAPI`, `handlers.MonarchClient`) and explicit per-operation retry opt-in (never blanket retries on `UpdateSplits` or silent retry expansion on `undo`).
- **Config & credential handling**: Load settings through `internal/infrastructure/config` (`LoadOrEnv`, `*bool` with `IsXxxEnabled()` for default-true flags) and persist/redact AI credentials through `internal/infrastructure/credentials` (`Record.LogValue()`, `Record.Redacted()`). Flag scattered `os.Getenv` reads in domain/application code or unredacted secrets/cookies/tokens in logs, errors, or `internal/infrastructure/telemetry`.
- **Cross-process file locking**: Reuse `internal/infrastructure/procguard` (`LockFile`, `TryLockFile`, `UnlockFile`, `TryAcquire`, `ErrLocked`) for advisory file locks and live database mutation exclusion. Flag duplicate `syscall.Flock` / Windows `LockFileEx` wrappers or ad-hoc PID/lockfile implementations.
- **HTTP API & CLI contracts**: Reuse `handlers.Base` (`WriteJSON`, `WriteError`, `DecodeJSONBody`, `ParseIntParam`, `ParseBoolParam`, `ParseStrictBoolParam` in `internal/api/handlers/base.go`) and `dto.APIError` (`internal/api/dto/errors.go`); wire CLI commands through `cli.RouterDeps` (`internal/cli/router.go`) and exit codes in `internal/cli/json_output.go` (`ExitCodeOK`, `ExitCodeError`, `ExitCodeUsage`, `ExitCodeAuth`).
- **Dead code & partial-refactor leftovers**: Flag orphaned helpers, unused compatibility shims, superseded flags/fields, or half-migrated call sites left behind after a refactor.

## 2. Hollow Abstractions & Over-Engineering
- Flag producer-side single-implementation interfaces over internal/pure structs that have neither multiple concrete implementations nor an external I/O test seam. Narrow consumer-side interfaces around external SDKs/storage (e.g., `undo.MonarchAPI`, `learn.Store`, `hdClient`, `categorizer.Backend`) are idiomatic and MUST NOT be flagged.
- Flag pass-through wrapper structs, factory layers, or option-forwarding helpers that add indirection without isolating an I/O boundary, translating errors, or enforcing an invariant.
- When you own every implementation of an interface, change the interface and update every implementation and test fake. Don't add an optional extension interface with a type-assertion fallback. Flag `if x, ok := impl.(richerInterface); ok { ... }` branches with a fallback path when every implementation, test fakes included, lives in this repo (e.g. `handlers.CategorySplitter`); external SDK or stdlib capability checks are fine.
- Flag defensive boilerplate for states already impossible by Go types or upstream invariants, or multi-tenant/enterprise concurrency machinery unnecessary for a single-user local CLI and API server backed by local SQLite.

## 3. Signal-to-Noise ("AI Voice")
- Flag comments that restate what the next line plainly does (e.g., `// Increment counter`, `// Return error if err != nil`, or `// Step 1:` narration inside short functions).
- Flag bloated docblocks that narrate implementation mechanics (*what*) instead of explaining non-obvious invariants, edge cases, or trade-offs (*why*).
- Flag stale or inaccurate comments that contradict the implementation or reference removed symbols/behavior.

## 4. Evidence Gate
- Verify callers, types, and existing helpers across the codebase before commenting. Omit speculative findings ("might be nil", "could race") unless you can trace a reachable call path.
- Do NOT flag anything CI already enforces: `gofmt -s` (`make check-fmt`), `golangci-lint` (`errcheck`, `govet`, `ineffassign`, `misspell`, `staticcheck`, `unused`), `go mod tidy`/`verify`, `go build`, `govulncheck`, `gosec`, or `trivy`.
- Ignore pure naming, import-grouping, or style preferences.
