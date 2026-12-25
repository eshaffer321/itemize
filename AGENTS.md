# AGENTS.md

`CLAUDE.md` is a symlink to this file: edit this one. CodeRabbit reviews every PR against it
(`.coderabbit.yaml`), so each rule here is one the reviewer enforces.

**itemize** is a local, single-user Go CLI, plus a local HTTP API (`itemize serve`). It syncs Walmart,
Costco, Amazon, Target and Home Depot orders into Monarch Money: it matches each order to its Monarch
transaction, categorizes the items with an LLM, and splits the transaction by category.

## Commands

```bash
go build -o itemize ./cmd/itemize/
go test ./...                                       # ~25 s uncached; needs no logins
go test ./internal/domain/matcher/ -run TestMatcher_ExactMatch -v
go test -race ./...                                 # what CI runs
make check-fmt lint                                 # CI gates; lint runs the version pinned in Makefile
go mod tidy && git diff --exit-code go.mod go.sum   # CI fails on an untidy module
./itemize -h                                        # commands, flags, exit codes (every env var: docs/configuration.md)
```

`make install-hooks` makes git run fmt, lint, vet and tests before each commit.

## Running itemize touches real data

The repo root holds the maintainer's live state: `monarch_sync.db` (the dedup ledger), `monarch_sync.log`
and `.env`. Every command that opens the database first applies pending migrations, which can rewrite
rows (for example `00016`), so even the safe commands below can change it. Saved logins are in the OS keyring, `~/.itemize/`, `~/.amazon-go/`, `~/.walmart-api/`, and `~/.costco/`.

- **Safe:** `./itemize doctor -offline`, `status`, `history`, `unmatched list`, and any sync with `-dry-run`
  (real retailer and LLM calls, no Monarch writes). It still writes SQLite: the run, the category cache,
  and each order's current record, so a failed order's status and error become `dry-run` (history keeps
  the old attempt).
- **Ask first:** a sync without `-dry-run` (with or without `-force`), `undo`, `learn`, `connect`,
  `disconnect`, `auth login|logout`, `owners set|clear`, `cache delete|clear`, `unmatched dismiss|clear`.
- **Never** delete or reset `monarch_sync.db` or its `.lock`. Without the ledger, the next sync splits
  already-processed orders again.
- Missing or expired logins (exit code 3): tell the user; don't work around sign-in.

## Where things live

Flow: `cmd/itemize` → `internal/cli` (which also starts the `internal/api` server for `serve`) →
`internal/application` → `internal/domain`. Under them: `internal/adapters` (retailers, Monarch, LLMs, browser sign-in) and
`internal/infrastructure` (config, SQLite, keyring, logging, telemetry, process lock).
Annotated tree: `docs/architecture.md`.

| To change | Start in |
|---|---|
| Commands, flags, help text | `internal/cli/`: `router.go`, `flags.go`, `usage.go` |
| The sync loop: fetch → match → categorize → split → write | `internal/application/sync/orchestrator.go` |
| Per-retailer sync | `internal/application/sync/handlers/`: `walmart.go`, `amazon.go`, `simple.go` (Costco, Target, Home Depot) |
| Which order owns which Monarch transaction | `internal/application/sync/claims.go` (`TransactionClaims`) |
| Matching (±$0.01, ±5 days) | `internal/domain/matcher/` |
| Categorizing (rules → cache → LLM) | `internal/domain/categorizer/` |
| Category cache & rule suggestions | `internal/application/cache/`, `internal/api/handlers/cache.go` |
| Household owners | `internal/application/owners/`, `internal/api/handlers/owners.go` |
| Splits and proportional tax | `internal/domain/splitter/`, `internal/domain/allocator/` |
| LLM backends, and where their credentials come from (env > `config.yaml` > keyring) | `internal/adapters/clients/backends.go` (`backendSpecs`, `ResolveBackendWithStore`), one package per backend beside it |
| Fetching retailer orders | `internal/adapters/providers/<retailer>/`; interfaces in `providers/types.go` |
| Monarch API calls | `internal/adapters/clients/monarch.go` |
| `itemize connect` browser sign-in | `internal/adapters/browserauth/`, `internal/adapters/connect/` |
| `config.yaml` loading (tracked; secrets come in through `${ENV}` placeholders) | `internal/infrastructure/config/config.go` |
| SQLite schema, dedup records | `internal/infrastructure/storage/` (goose migrations in `migrations/`) |
| Undo | `internal/application/undo/` |
| AI provider auth & local discovery | `internal/application/auth/service.go` (shared by `itemize auth` and `/api/auth/*`), `internal/api/handlers/auth.go`, `internal/api/dto/auth.go` |
| Web UI (Solid + Vite, embedded in the binary) | `web/` (source; only `web/src/api.ts` calls `fetch`; `web/src/types*.generated.ts` generated from Go DTOs via `make web-types`), `web/embed.go`, `internal/webui/`. `web/dist` is built by `make web` and not committed; `make build` runs `make web` first, while plain `go build` embeds existing `web/dist` without rebuilding it (or shows a "not built" page if unbuilt). Checks: `npm --prefix web run lint`, `format:check`, `typecheck`, `test` (Node 22.12+) |
| HTTP API (`itemize serve`) | `internal/api/server.go` (`ServerOption` wiring, graceful auth/connect-flow shutdown); `handlers/connect.go` + `dto/connect.go` (`/api/connect/*`, lazy Monarch in `handlers/transactions.go`); `middleware/`: loopback `Host` guard + `/api/auth/*` and `/api/connect/*` `AuthLoopback` (`security.go`), bearer auth, CORS. Non-loopback binds need `ITEMIZE_API_TOKEN` (unless `-allow-insecure-remote` is passed) and cannot use `/api/auth/*` or `/api/connect/*` (`401` if a configured token is missing/invalid; `403` once admitted to the loopback guard): `docs/configuration.md#api-server` |

The retailer and Monarch clients are separate Go modules. `eshaffer321/monarch-go`, `walmart-client-go`,
`costco-go` and `amazon-go` share this repo's maintainer: fix API bugs there, release, then bump `go.mod`.
`daslicious/target-go` and `keithah/homedepot-go` are third-party. To try a local checkout, use a `go.work`
(gitignored); a local `replace` in `go.mod` breaks CI.

## Rules

Path-scoped detail is in `.coderabbit/instructions/`. Read the file for the area you are changing:
`sync-safety.md`, `domain-purity.md`, `storage-and-migrations.md`, `go-idioms.md`, `test-integrity.md`, `web-frontend.md`, `web-tests.md`.

- **TDD for bug fixes.** Write a test that reproduces the bug and watch it fail. Then fix it, watch it
  pass, run the full suite, and add an entry to `docs/bug-fixes.md`. That file is over 200 KB, so don't
  read it whole: entries go newest first under `## Bug Fixes`; copy the shape of the top one
  (`awk '/^### /{n++} n<2' docs/bug-fixes.md` prints the format notes and that entry).
- **The domain stays pure.** `internal/domain/` does no HTTP, database, file, logging or clock access
  (take `time.Time` as a parameter). It imports only other domain packages, the interfaces in
  `internal/adapters/providers`, and the `monarch-go` `pkg/monarch` value types.
- **Sync safety** (the why: `docs/deduplication-safety.md`):
  - A handler skips every transaction ID in `usedTxnIDs` and adds each one it claims.
  - Call `skipIfAlreadySplit` after matching and before any review, consolidation or write.
  - Write to Monarch only through `ApplySingleTransaction` / `ApplySplitTransaction`
    (`handlers/monarch_sync.go`). They save the snapshot that `itemize undo` restores only when the config's
    `RecordSnapshot` is set; the orchestrator sets it whenever it has a store. Set `RequireSnapshot` where
    nothing has been written for the order yet, so a failed snapshot stops the write.
  - `-dry-run` never writes to Monarch, saves snapshots, marks an order `success`, or changes `unmatched_orders`
    (startup migrations aside).
  - `-force` is the only way past dedup.
- **Fail loudly.** A failed fetch, sign-in or write is an error, never "no orders" or "not charged yet".
  A provider that gets only some orders returns them with `FetchResult.PartialErrors`, so the run exits non-zero.
- **Errors:** sentinel errors with `errors.Is` / `errors.As`; never branch on `err.Error()` text.
- **Log by level, not `if verbose`.** `-verbose` only lowers the level to Debug. Debug = diagnostics,
  Info = normal operation, Warn = recovered, Error = needs attention. Never log cookies, tokens or keys.
- **Change interfaces you own in place.** Update every implementation and test fake; don't add an optional
  extension interface with a type-assertion fallback.
- **Tests never touch the developer's real logins or data.** Call `testenv.Isolate(t)`
  (`internal/testutil/testenv`) first in any test that loads config, credentials or the database, then set
  the env the test needs. CI's fake env values catch only some tests that skip it (not one that reads a
  local `config.yaml`), so don't rely on CI. Details: `docs/testing.md` ("Test Integrity & Isolation").
- **Fakes** live in each package's `_test.go` files. The shared one is `storage.MockRepository`
  (`internal/infrastructure/storage/mock.go`): update it when `storage.Repository` changes.
- **Keep help text in step.** Flags are documented in `internal/cli/usage.go` (`itemize -h`) and
  `internal/cli/flags.go` (provider `-h`). Env vars have one copy, `envHelp` in `usage.go`, which both
  print. `itemize amazon -h` is the exception: `PrintAmazonUsage` in `flags.go` is a hand-written copy of
  the flags, with no env vars. `docs/configuration.md` lists all of them. Update each one that lists what you change; don't copy
  them into this file.

## Commits and PRs

`type: summary` or `type(scope): summary`, with `feat|fix|refactor|test|docs|chore`. Before committing:
`make check-fmt lint` and `go test -race ./...`. Codecov wants 80% coverage on changed lines. For a
behavior change, put a `-dry-run` trace or reproduction output in the PR (`CONTRIBUTING.md`). The repo is
public, so post no real purchase data: replace account names, order IDs, dates, amounts and item names
with placeholders first.

## Adding a provider

Follow `docs/adding-providers.md`, with Home Depot as the reference. Most retailers need no handler of their
own: the orchestrator sends every order that isn't Walmart or Amazon to `SimpleHandler`.

## Gotchas

- **"No matching transaction found"**: orders up to 5 days old wait as `pending` in `unmatched_orders` while
  the bank feed catches up; older ones show as stale in sync summaries and `itemize doctor`
  (`./itemize unmatched`). `-verbose` shows match scoring.
- **"Order already processed"**: dedup working; `-force` reprocesses.
- **Target logins** are renewed before each run and the refresh token rotates, so a login saved for itemize
  must not stay in use in a browser.
- **Searching:** use `rg` or `git grep`. The repo root holds a multi-MB log, the SQLite DB, a built binary,
  `dist/`, and local agent checkouts under `.claude/worktrees/`, which plain `grep -r` reads through.

## Docs: open one only when the task needs it

- `docs/architecture.md`: annotated package tree and layer boundaries
- `docs/deduplication-safety.md`: dedup layers, transaction claims, `-force`
- `docs/configuration.md`: every config key and env var
- `docs/providers.md`: retailer sign-in, and where each login is saved
- `docs/testing.md`, `docs/logging.md`, `docs/troubleshooting.md`
- Retailer quirks: `docs/walmart-multi-delivery.md`, `docs/homedepot-specifics.md`
- Historical design notes, skip unless asked: `docs/design-*.md`, `docs/decisions-api-evaluation.md`
