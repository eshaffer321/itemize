---
id: go-idioms
name: Go 1.26 Idiomatic Fit
paths:
  - "**/*.go"
exclude:
  - "**/*_test.go"
  - "examples/**"
---

Check production Go code for concrete runtime bugs and unidiomatic AI translations. Skip diagnostics already caught by `gofmt -s`, `go vet`, or `golangci-lint` (`errcheck`, `ineffassign`, `misspell`, `staticcheck`, `unused`).

- **Error chains & matching**: Flag string-matching on `err.Error()` (`strings.Contains(err.Error(), ...)`) where `errors.Is` or `errors.As` should be used, `%v` formatting that drops wrapped errors callers inspect (use `%w`), silent error swallowing without an explicit reason, and `panic`/`recover` used for normal control flow.
- **Context propagation**: Flag substituting `context.Background()`/`context.TODO()` when a caller `ctx` is already in scope on HTTP, DB, or subprocess calls; flag blocking waits (`time.Sleep`) in retry/polling loops that ignore `ctx.Done()` instead of `select` or `llmretry.SleepWithContext`.
- **Resource & concurrency safety**: Flag unclosed `http.Response.Body` (including non-2xx paths), unclosed `*sql.Rows` or missing `rows.Err()` checks after iteration, goroutines launched without bounded lifetime/cancellation, and unsynchronized shared map/slice mutations across goroutines.
- **Monetary & rounding math**: In financial calculations (`allocator`, `splitter`, `matcher`, `validator`, sync handlers), flag exact `float64` equality without cent rounding or explicit tolerance, or rounding bugs where split sums can drift from the Monarch transaction amount.
- **Non-Go translation slop**: Flag Java/Python/TypeScript-style boilerplate — trivial getter/setter methods on plain internal structs, `any`/`map[string]any` where a typed struct is cleaner, premature generics over a single concrete type, or `init()` side effects outside goose Go migration registration (`internal/infrastructure/storage/migrations/*.go`).
- **Secret & PII hygiene**: Flag logging or interpolating raw Monarch cookies, OAuth/refresh tokens, API keys, or credential headers into `slog` records, wrapped errors, CLI/JSON output, or Sentry telemetry (`credentials.Record` must rely on `LogValue()` / `Redacted()`).
