# Contributing

Thanks for your interest in contributing to `itemize`.

## Before opening a pull request

`itemize` is a local, single-user CLI maintained by one person. Review bandwidth is the main constraint, so please follow these guidelines before submitting a PR:

- **Discuss first:** For anything beyond a small typo or doc fix, open an issue or comment on an existing one before writing code so we can confirm scope and whether the change fits. Unsolicited pull requests—including PRs targeting existing issues without prior discussion—may be closed without review.
- **Actually use the tool and own the diff:** Contributions should come from people who run `itemize` and understand every line they submit. You should be able to explain your changes and respond directly to review feedback.
- **AI assistance vs. automated PRs:** Using AI coding tools is fine (see [AGENTS.md](AGENTS.md)) as long as a human who uses the tool reviews, verifies, and takes full responsibility for the entire diff. Please note in the PR description if AI tools were used. Unsolicited, fully automated, or batch-generated PRs (autonomous agent submissions / "PR farming") will be closed without review.
- **Verify locally and show your work:** Run `make check-fmt`, `make lint`, and `go test ./... -race` before opening a PR, and describe what you actually ran (including a `-dry-run` trace or reproduction output for behavioral changes).

## Build from source

`go.mod` targets Go `1.26.12` (Go 1.21+ downloads the required toolchain automatically when `GOTOOLCHAIN=auto`, the default).

```bash
git clone https://github.com/eshaffer321/itemize
cd itemize
go build -o itemize ./cmd/itemize/
```

The web UI (`web/`, Solid + Vite) is embedded from `web/dist`, which is not committed. A plain `go build` works without Node and embeds whatever `web/dist` contains without rebuilding it (showing a "not built" page if unbuilt). To build or refresh the UI, install Node 22.12+ and run `make build` (or `make web` to build only the UI). For UI work, run `npm --prefix web ci` once, then `./itemize serve` and `npm --prefix web run dev`; Vite proxies `/api` to `127.0.0.1:8080`. After changing Go API DTOs, regenerate TypeScript models with `make web-types`. Before opening a UI PR, run `npm --prefix web run lint`, `npm --prefix web run format:check`, `npm --prefix web run typecheck`, and `npm --prefix web test`.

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
