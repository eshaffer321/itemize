# Contributing

Thanks for your interest in contributing to `itemize`.

## Build from source

`go.mod` targets Go `1.26.11` (Go 1.21+ downloads the required toolchain automatically when `GOTOOLCHAIN=auto`, the default).

```bash
git clone https://github.com/eshaffer321/itemize
cd itemize
go build -o itemize ./cmd/itemize/
```

## Local tools and pre-commit hooks

Install the pinned linter/formatter tools and wire up the repository's `.githooks` directory before committing:

```bash
make install-tools
make install-hooks
```

The pre-commit hook runs `make check-fmt-staged`, `golangci-lint` (version pinned in `Makefile` under `GOLANGCI_LINT_VERSION`, matching CI), `go vet`, and `go test ./...`. To bypass the hook once in an emergency:

```bash
ITEMIZE_SKIP_PRECOMMIT=1 git commit -m "..."
```

## Running tests

```bash
# Run all unit tests
go test ./...

# Run with race detector (required before committing)
go test ./... -race

# Generate HTML coverage report (keep domain/application coverage 80%+)
make coverage

# Safe end-to-end smoke test against live APIs (no Monarch writes)
./itemize doctor
./itemize costco -dry-run -days 7 -verbose
```

## Conventions

- **Keep `internal/domain/` pure:** No HTTP clients, SQLite calls, filesystem I/O, or wall-clock calls inside `internal/domain/`. Domain packages (`categorizer`, `matcher`, `splitter`, `learn`) operate strictly on pure Go types and interfaces so they stay fast and mock-free to test.
- **TDD for bug fixes:** Reproduce the bug with a failing test first, verify it fails, implement the fix, run `go test ./... -race`, and record the root cause in [docs/bug-fixes.md](docs/bug-fixes.md).
- **Structured logging:** Log by level (`logger.Debug`, `logger.Info`, `logger.Warn`, `logger.Error`) rather than `if verbose` conditionals; `-verbose` sets the handler level to `debug`. See [docs/logging.md](docs/logging.md).
- **Commit messages:** Use conventional prefixes (`feat:`, `fix:`, `refactor:`, `test:`, `docs:`, `chore:`).

## Deeper architecture docs

- [AGENTS.md](AGENTS.md) — Condensed codebase map and engineering rules
- [docs/architecture.md](docs/architecture.md) — Layered architecture overview
- [docs/adding-providers.md](docs/adding-providers.md) — Implementing a new retailer provider
- [docs/deduplication-safety.md](docs/deduplication-safety.md) — Deduplication invariants
- [docs/testing.md](docs/testing.md) — Testing guide
