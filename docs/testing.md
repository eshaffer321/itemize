# Testing Strategy and Guidelines

## Running Tests

### Unit and Integration Suite

```bash
# Run all tests
go test ./...

# Run with the race detector (required before committing)
go test ./... -race

# Same race-enabled run via Makefile (with -v and 30s timeout)
make test

# Run a single package
go test ./internal/domain/categorizer/... -v
go test ./internal/domain/matcher/... -v
go test ./internal/application/sync/... -v -race
go test ./internal/infrastructure/storage/... -v -race

# Run a single test by name
go test ./internal/domain/splitter/... -run TestSplitter_TwoCategories -v
go test ./internal/application/sync/handlers/... -run TestSimpleHandler_ProcessOrder_TransactionAlreadyHasSplits_Skipped -v
```

### Coverage

```bash
# Quick per-package coverage summary
go test ./... -cover

# Full race-enabled coverage profile + HTML report (coverage.out / coverage.html)
make coverage
```

Codecov targets are defined in [`codecov.yml`](../codecov.yml): **60%** project coverage and **80%** patch coverage (5% threshold). Aim for **80%+** coverage across `internal/domain/` and `internal/application/`.

### Formatting, Linting, and Pre-Commit Checks

```bash
# Verify Go formatting (same check CI runs)
make check-fmt

# Run pinned golangci-lint version from Makefile (matches CI)
make lint

# Run go vet
make vet

# Run the full local pre-commit bar (format, lint, vet, race tests)
make pre-commit
```

Install the versioned git pre-commit hook (`.githooks/pre-commit` -> [`scripts/pre-commit.sh`](../scripts/pre-commit.sh)) once per clone:

```bash
make install-hooks
```

### Safe Live Smoke Checks (No Monarch Writes)

Before committing behavioral changes, build the binary and verify against live credentials with `-dry-run` (performs real provider/LLM calls without mutating Monarch):

```bash
go build -o itemize ./cmd/itemize/
./itemize doctor -offline
./itemize doctor
./itemize sync -dry-run
./itemize costco -dry-run -days 7 -verbose
./itemize walmart -dry-run -days 14 -verbose
```

## TDD for Bug Fixes (Mandatory)

Every bug fix follows strict red-green TDD:

1. **Write a failing test first** that reproduces the bug.
2. **Run it and confirm it fails** for the expected reason.
3. **Implement the minimal fix.**
4. **Confirm the regression test and full race suite pass** (`go test ./... -race`).
5. **Document the root cause and regression test** in [bug-fixes.md](bug-fixes.md).

## Testing Conventions by Layer

| Layer | Approach |
| --- | --- |
| [`internal/domain/`](../internal/domain/) | Pure unit tests over interfaces and value structs — no mocks, HTTP, SQLite, filesystem I/O, or wall-clock calls. |
| [`internal/application/`](../internal/application/) | Orchestrator, handler, undo, learn, doctor, and target tests using narrow consumer-side fakes and real SQLite (`:memory:` or `t.TempDir()`). |
| [`internal/adapters/`](../internal/adapters/) | Unit tests against narrow client interfaces (for example, `hdClient` in [`internal/adapters/providers/homedepot/provider.go`](../internal/adapters/providers/homedepot/provider.go)) or `httptest.Server` for HTTP/LLM adapters. |
| [`internal/infrastructure/`](../internal/infrastructure/) | SQLite and goose migration tests ([`internal/infrastructure/storage/migrations_test.go`](../internal/infrastructure/storage/migrations_test.go)) covering both fresh and historical schemas; config and credential tests isolated with `t.TempDir()` and `t.Setenv`. |
| [`internal/cli/`](../internal/cli/) & [`internal/api/`](../internal/api/) | Router, flag parsing, exit-code, JSON output, and `httptest` handler tests. |

### Test Integrity & Isolation

- **Never touch live state:** Call `testenv.Isolate(t)` ([`internal/testutil/testenv`](../internal/testutil/testenv/testenv.go)) first in any test that loads config, credentials, or the database, or that runs through the CLI router (`newTestRouter` already does). It moves `HOME` and the working directory to empty temp dirs (so no `./config.yaml` is loaded), points `MONARCH_DB_PATH` at a temp file, disables the OS keychain, and unsets every credential, path override, and backend or account selector. Set the env the test needs after it, and build any relative `testdata` path before it. `TestIsolate_ClassifiesEveryEnvVarInSource` fails when non-test code names an env var that `Isolate` does not classify, and CI runs the suite with canary values for all of them.
- **Never read live state:** Env vars beat a temp `HOME`, so in any test that loads config, credentials, or the database: set `HOME` (and `USERPROFILE`, which `os.UserHomeDir` reads on Windows) to `t.TempDir()` and `ITEMIZE_DISABLE_KEYCHAIN` to `1`; clear inherited credentials and selectors (`MONARCH_COOKIE`, LLM API keys, `CATEGORIZER_PROVIDER`); point file overrides (`ITEMIZE_CREDENTIALS_FILE`, `ITEMIZE_OWNERS_FILE`, `AMAZON_COOKIE_FILE`, `HOMEDEPOT_COOKIE_FILE`) at a file inside `t.TempDir()` (the credential store rejects a directory) and directory overrides (`ITEMIZE_AUTH_DIR`, `ITEMIZE_TARGET_DIR`) at the directory itself; set `MONARCH_DB_PATH` to a temp file. `LoadOrEnv()` reads `config.yaml` from the working directory, and a loaded config brings values those steps don't remove: its `storage.database_path` and Home Depot `cookie_file` beat `MONARCH_DB_PATH` and `HOMEDEPOT_COOKIE_FILE`, and its Monarch `cookie` is used once `MONARCH_COOKIE` is cleared (a nonempty `MONARCH_COOKIE` still wins). So run `t.Chdir(t.TempDir())` first and give a test that needs config a temp fixture. In `internal/cli`, `clearCLIAuthLLMEnv` covers the LLM keys, the keychain, and the credentials file.
- **Keep tests isolated and race-safe:** Avoid shared mutable package state, isolate env vars with `t.Setenv`, use `t.TempDir()` or `:memory:` for SQLite/files, close `httptest.Server` and `Storage` handles via `t.Cleanup`/`defer`, and inject clocks or channels instead of `time.Sleep`.
- **Assert real behavior:** Verify concrete return values, persisted state, specific sentinel errors (`errors.Is` / `errors.As`), or Monarch write payloads — not just `err == nil` or mock call counts.
- **Avoid masked fixtures:** Ensure test setup does not short-circuit on an earlier guard (such as `DryRun: true`, nil storage, or empty items) before exercising the target branch.
- **Preserve critical safety coverage:** Changes touching Monarch writes, `TransactionClaims`, `-force`, `HasSplits`, `undo` snapshots, `item_category_cache` precedence (`user > learned > llm`), or goose migrations must include targeted tests for the affected invariant.

## CI Pipeline

GitHub Actions ([`.github/workflows/ci.yml`](../.github/workflows/ci.yml)) runs automatically on pushes and pull requests to `main` and `develop`:

- **Lint:** `make check-fmt` and `make lint` (pinned `golangci-lint` from [`Makefile`](../Makefile)).
- **govulncheck:** Scans Go dependencies for known vulnerabilities.
- **Module Integrity:** Verifies `go mod verify` and checks that `go.mod` / `go.sum` are tidy.
- **Test:** Runs `go test -v -race -coverprofile=coverage.txt -covermode=atomic ./...` and uploads coverage to Codecov.
- **Build:** Cross-compiles `./cmd/itemize/` for `linux`, `macos`, and `windows` (`amd64` / `arm64`, excluding `windows/arm64`).
- **Security Scan:** Runs Gosec and Trivy and uploads SARIF reports.

Tagged releases ([`.github/workflows/release.yml`](../.github/workflows/release.yml)) also run `go test -v -race ./...` before GoReleaser builds and signs release artifacts.
