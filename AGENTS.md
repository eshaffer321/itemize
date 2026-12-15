# AGENTS.md

**Last Updated:** December 2026

CLI + API server that syncs Walmart, Costco, Amazon, Target, and Home Depot purchases into Monarch:
matches each order to its Monarch transaction, categorizes items with a pluggable LLM backend, and splits
the transaction by category. Local single-user tool — not a SaaS, extension, or real-time service.

> This file is the single source of truth for agent guidance. `CLAUDE.md` is a symlink to it.

## Commands

```bash
# Build
go build -o itemize ./cmd/itemize/

# Interactive AI setup wizard
./itemize init

# Guided browser sign-in for Monarch, Amazon, Walmart, and Costco (pure-Go CDP pipe, zero Playwright)
./itemize connect monarch
./itemize connect amazon -account default
./itemize connect walmart
./itemize connect costco
./itemize disconnect monarch

# Check Monarch, LLM, rules, SQLite, and all configured/saved provider logins
./itemize doctor
./itemize doctor -offline

# Inspect or dismiss unmatched orders awaiting Monarch charges
./itemize unmatched
./itemize unmatched list -stale

# Preview or run all enabled & configured providers/accounts at once
./itemize sync -dry-run
./itemize sync -days 14

# Preview a single provider sync — real LLM calls, NO Monarch writes. Use this to test safely.
./itemize walmart -dry-run -days 14 -verbose
./itemize costco  -dry-run -days 7

# Apply
./itemize walmart -days 14
./itemize costco  -days 7 -max 10
./itemize walmart -force          # reprocess already-processed orders

# Serve
./itemize serve -port 8085

# Test
go test ./...              # all
go test ./... -race        # race detector (run before committing)
go test ./... -cover       # coverage (keep 80%+)
go test ./internal/domain/categorizer/... -v   # single package
```

## Configuration

Reads `config.yaml` or env vars (`env > config.yaml > credential store` precedence for Monarch and LLM backends; explicit env vars such as `MONARCH_COOKIE` override `config.yaml`):
- Monarch session — configure via `./itemize connect monarch` (saved in `credentials.Store` under `KindSessionCookie` / `ProviderMonarch`, isolated from AI `active_provider`), `monarch.cookie` in `config.yaml`, or `MONARCH_COOKIE` env (`session_id=...; csrftoken=...`). The old `MONARCH_TOKEN` bearer token no longer works and is not read.
- LLM categorizer — supports **10 backends** (`internal/adapters/clients/backends.go`); configure one via `itemize init`, env, `config.yaml`, or `itemize auth login`:
  - `openai` — `OPENAI_API_KEY` (also `OPENAI_APIKEY`), optional `OPENAI_MODEL` (default `gpt-6-luna`), and optional `OPENAI_BASE_URL` (for OpenAI-compatible endpoints; `OPENAI_API_KEY` is optional when a custom `OPENAI_BASE_URL` is set)
  - `openai-decisions` — explicit `CATEGORIZER_PROVIDER=openai-decisions` using OpenAI Decisions API, optional `OPENAI_DECISIONS_MODEL` (default `gpt-6-luna`)
  - `chatgpt` — Sign in with ChatGPT subscription OAuth (`itemize auth login chatgpt`), optional `CHATGPT_MODEL`
  - `openrouter` — `OPENROUTER_API_KEY` or `itemize auth login openrouter` (OAuth PKCE), optional `OPENROUTER_MODEL` (default `openrouter/free`)
  - `anthropic` — `ANTHROPIC_API_KEY` (also `CLAUDE_API_KEY`), optional `ANTHROPIC_MODEL` (default `claude-haiku-4-5`)
  - `gemini` — `GEMINI_API_KEY` (Google AI Studio), optional `GEMINI_MODEL` (default `gemini-3.5-flash-lite`)
  - `claude-cli` — explicit `CATEGORIZER_PROVIDER=claude-cli` (zero API key; invokes local `claude` CLI with optional `CLAUDE_CLI_MODEL` and `CLAUDE_CLI_BINARY`)
  - `agy-cli` — explicit `CATEGORIZER_PROVIDER=agy-cli` or active `KindCLI` auth-store record (zero API key; invokes local Antigravity `agy` CLI over `stdin` with CWE-1427 session-only `--settings` tool-denial sandboxing, `agy login --status` preflight, optional `AGY_CLI_MODEL` defaulting to `"default"`, and `AGY_CLI_BINARY`)
  - `ollama` — explicit `CATEGORIZER_PROVIDER=ollama` or saved local auth-store record (default `http://localhost:11434/v1`; set model via `OPENAI_MODEL` or auth store)
  - `lmstudio` — explicit `CATEGORIZER_PROVIDER=lmstudio` or saved local auth-store record (default `http://localhost:1234/v1`; set model via `OPENAI_MODEL` or auth store)
- `CATEGORIZER_PROVIDER` — `openai`, `openai-decisions`, `chatgpt`, `openrouter`, `anthropic`, `gemini`, `claude-cli`, `agy-cli`, `ollama`, or `lmstudio` to force a backend (auto-detected from env/config/auth store otherwise)
- `CATEGORIZER_REVIEW_THRESHOLD` — optional `(0, 1]` confidence threshold override (`categorizer.review_threshold`; defaults: `0.46` for `openai-decisions` with explicit review, `0.70` without, `0.75` for chat backends)
- `CATEGORIZER_EXPLICIT_REVIEW` — optional `true`/`false` override (`categorizer.explicit_review`) controlling explicit abstain/review choices on supporting backends
- API server (`itemize serve`) — `server:` block in `config.yaml` (`host`, `port`, `allowed_origins`, `api_token`). `ITEMIZE_API_TOKEN` (env > `server.api_token`) is a static bearer token for `/api/*` and is **required** for non-loopback `-host` binds (fail-closed; `-allow-insecure-remote` overrides). `ITEMIZE_API_ALLOWED_ORIGINS` / `-allowed-origins` / `server.allowed_origins` **replace** the `localhost:3000`/`5173` CORS defaults. Loopback binds reject non-loopback `Host` headers (DNS-rebinding guard).
- SQLite DB auto-created at `monarch_sync.db`

## Architecture

Layered, with the domain core kept dependency-free. Flow: **CLI / API → application → domain ← adapters → infrastructure.**

```
internal/
  api/                local HTTP server (server.go, handlers/, middleware/, dto/)
  application/        sync/ (orchestrator + handlers: walmart, amazon, simple), service/ (HTTP sync jobs),
                      auth/, connect/, doctor/, flowtrack/, learn/, owners/, status/, targets/, undo/, unmatched/
  domain/             pure logic: allocator/, categorizer/ (pluggable LLM backend), learn/, matcher/, splitter/, validator/
  adapters/           browserauth/ (pure-Go --remote-debugging-pipe CDP engine), connect/ (Monarch, Amazon, Walmart, & Costco connectors),
                      providers/ (walmart, costco, amazon, target, homedepot), and
                      clients/ (Monarch, backends.go, cliutil/, httpsec/, llmerr/, llmretry/, localprobe/, oauth/, openai/, openrouter/, anthropic/, claudecli/, agycli/)
  infrastructure/     config/, credentials/ (OS keyring + file fallback), logging/ (slog), storage/ (SQLite + goose migrations), telemetry/
  cli/                command router, flag parsing, provider wiring, output
  version/            build metadata
```

The categorizer depends on a narrow `categorizer.Backend` port (with `ChatBackend` wrapping `ChatClient` for chat-completions backends); concrete LLM backends live under `internal/adapters/clients/{openai,openrouter,anthropic,claudecli,agycli}` (with `openai/` covering chat, Decisions, and ChatGPT SIWC Responses, `openai` + `localprobe/` covering `ollama`/`lmstudio`, `openai` covering Google AI Studio `gemini`, and `cliutil/` providing shared subprocess helpers for `claudecli`/`agycli` plus shared JSON object extraction reused by `anthropic`, `claudecli`, and `agycli`; `DecisionsClient` uses `llmretry.Do` per HTTP chunk while chat/CLI clients wrap retries via `RetryingChatClient`). Shared HTTP transport security lives in `internal/adapters/clients/httpsec`, OAuth/PKCE helpers in `internal/adapters/clients/oauth`, and backend selection/diagnostics in `internal/adapters/clients/backends.go` (`SelectBackend` / `ResolveBackendWithStore` / `backendSpecs`).

Key entry points:
- Orchestrator — `internal/application/sync/orchestrator.go`
- Matcher (amount ±$0.01, date ±5 days) — `internal/domain/matcher/matcher.go`
- Categorizer (rules, cache, backend orchestration) — `internal/domain/categorizer/categorizer.go`
- Splitter (tax is proportional: `category_subtotal/total_subtotal * total_tax`) — `internal/domain/splitter/splitter.go`
- Storage / dedup — `internal/infrastructure/storage/sqlite.go`

## Conventions agents must follow

**TDD, and it's mandatory for bug fixes.** Before fixing a bug: write a failing test that
reproduces it, confirm it fails, then fix, then confirm green, then run the full suite, then log
it in `docs/bug-fixes.md`. Don't fix-first.

**Keep the domain layer pure.** No HTTP, DB, file I/O, or clock access in `internal/domain/` —
only pure functions over interfaces (`providers.OrderProvider`, `Order`, `OrderItem`). This is
what makes it testable without mocks.

**Log by level, not by `if verbose`.** `-verbose` sets the logger to debug; let the handler filter.

```go
// don't
if opts.Verbose { logger.Info("Processing order", "id", order.ID) }
// do
logger.Debug("Processing order", "id", order.ID)
```
Debug = diagnostics, Info = normal ops, Warn = recoverable, Error = needs attention.

**Change interfaces you own in place.** When you own every implementation of an interface,
change the interface and update every implementation and test fake. Don't add an optional
extension interface with a type-assertion fallback.

**Don't branch on `err.Error()` text.** Use sentinel errors and `errors.Is`.

**Never bypass dedup casually.** SQLite tracks processed orders to prevent duplicate splits.
`-force` is the only override and only when intentional — see `docs/deduplication-safety.md`.

**Commits:** `type: brief description` (`feat|fix|refactor|test|docs|chore`). Run `go test ./...`
and a `-dry-run` before committing.

## Adding a provider

Implement `providers.OrderProvider` in `internal/adapters/providers/<name>/`, add a config struct
in `config.go`, register in `internal/cli/providers.go`, add a handler in
`internal/application/sync/handlers/`, and test. Full walkthrough: `docs/adding-providers.md`.

## Gotchas

- **"No matching transaction found"** — orders ≤5 days old queue as `pending` in `unmatched_orders` while bank feeds lag; orders >5 days old surface as stale warnings in sync summaries and `itemize doctor` (inspect/dismiss via `./itemize unmatched`). Use `-verbose` to see match scoring.
- **"Order already processed"** — expected; dedup working. `-force` to reprocess.
- **One transaction, one order** — `TransactionClaims` (`internal/application/sync/claims.go`) resolves what synced orders own before matching new ones. Handlers must skip IDs in `usedTxnIDs` and add the ones they match. See `docs/deduplication-safety.md`.
- **Provider auth** — Walmart cookies saved via `./itemize connect walmart` (or `-paste`) in `~/.walmart-api/cookies.json`; Costco OAuth tokens saved via `./itemize connect costco` (or `-paste`) in `~/.costco/tokens.json` (plus `~/.costco/config.json`); Target logins in `~/.itemize/target/session-<account>.json` (renewed before each run; the refresh token rotates, so a saved login must not stay in use in a browser).
- **DB reset** — back up and delete `monarch_sync.db`; migrations (goose) re-run on startup.

## Deeper docs

`docs/architecture.md` · `docs/testing.md` · `docs/adding-providers.md` ·
`docs/deduplication-safety.md` · `docs/bug-fixes.md` · `docs/logging.md`
