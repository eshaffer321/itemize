# Architecture

**Last Updated:** December 2026
**Status:** Current implementation

## Overview

`itemize` follows a **layered architecture** with a dependency-free domain core. Entry points (`internal/cli/` and `internal/api/`) call application services (`internal/application/`), which coordinate pure domain logic (`internal/domain/`), external integrations (`internal/adapters/`), and technical foundations (`internal/infrastructure/`).

## Directory Structure

```
internal/
├── api/                         # Local HTTP server (`itemize serve`)
│   ├── dto/                     # Request/response/error DTOs
│   ├── handlers/                # Health, status, doctor, providers, categories, unmatched, undo, learn, cache, owners, auth, connect, sync, orders, transactions, runs, items, ledgers, stats
│   ├── middleware/              # DNS-rebinding Host guard, /api/auth/* & /api/connect/* loopback+Referer guard & per-route deadlines (security.go), bearer auth (auth.go), configurable CORS/CSRF (cors.go), request logging, JSON panic recovery
│   └── server.go                # HTTP router and server lifecycle
├── application/                 # Workflow orchestration & use-case services
│   ├── auth/                    # AI provider OAuth / credential login & status flows
│   ├── cache/                   # Shared category-cache confidence evaluation, review threshold resolution, and rule-suggestion orchestration
│   ├── connect/                 # Guided browser and paste login flow orchestration (`service.go`)
│   ├── doctor/                  # Offline and online diagnostics across Monarch, LLM, rules, storage, providers
│   ├── learn/                   # Feedback loop importing manual Monarch category edits into cache
│   ├── owners/                  # Household transaction-owner resolution, validation, and thread-safe owners.yaml overlay service (`service.go`)
│   ├── service/                 # Background sync job manager used by the HTTP API
│   ├── status/                  # Offline SQLite status summary (latest runs, attention orders, unmatched counts)
│   ├── sync/                    # Sync orchestrator, transaction claims, consolidation, reconciliation, unmatched queue
│   │   └── handlers/            # Per-provider handlers (walmart, amazon, simple for costco/target/homedepot)
│   ├── targets/                 # Multi-provider/account target discovery and filtering
│   ├── undo/                    # Snapshot-based Monarch transaction rollback
│   └── unmatched/               # Shared unmatched queue projection, retry metadata, dismiss, and clear service
├── domain/                      # Pure business logic (no I/O, DB, HTTP, logging, or wall-clock calls)
│   ├── allocator/               # Pro-rata cost/tax allocation math
│   ├── categorizer/             # Categorizer orchestration, rules, cache, few-shot examples, Backend/ChatBackend ports
│   ├── learn/                   # Pure diff detection between recorded & current Monarch categories
│   ├── matcher/                 # Single-, multi-, and subset-sum fuzzy transaction matching
│   ├── splitter/                # Category grouping, proportional tax splitting, and Monarch note formatting
│   └── validator/               # Charge-sum validation
├── adapters/                    # External system integrations
│   ├── providers/               # Retailer order providers
│   │   ├── types.go             # Common OrderProvider, Order, and OrderItem interfaces
│   │   ├── walmart/             # Walmart provider (orders, ledgers, multi-delivery, refunds)
│   │   ├── costco/              # Costco provider (online orders & warehouse receipts)
│   │   ├── amazon/              # Amazon provider (multi-account orders & returns)
│   │   ├── target/              # Target provider (multi-account sessions & partial charges)
│   │   └── homedepot/           # Home Depot provider (cookie-replay order history)
│   └── clients/                 # Monarch and pluggable LLM backends
│       ├── clients.go           # Monarch client builder, category filtering, client bundle wiring
│       ├── backends.go          # Registry (`backendSpecs`) & resolver for all 10 LLM backends
│       ├── cache.go             # SQLite-backed categorizer.Cache adapter
│       ├── retry.go             # RetryingChatClient wrapper
│       ├── cliutil/             # Shared subprocess, env, timeout, and JSON-extraction helpers (CLI backends + anthropic)
│       ├── httpsec/             # Shared loopback checks, safe redirect policy, URL/home-path redaction, diagnostic/error sanitization
│       ├── llmerr/              # Normalized LLM API errors, retryability, Retry-After parsing
│       ├── llmretry/            # Context-aware exponential backoff helper
│       ├── localprobe/          # Loopback discovery for local Ollama and LM Studio servers
│       ├── oauth/               # PKCE and loopback OAuth browser helpers
│       ├── openai/              # OpenAI Chat, Decisions API, ChatGPT SIWC Responses, and OpenAI-compatible clients
│       ├── openrouter/          # OpenRouter OAuth PKCE & chat client
│       ├── anthropic/           # Anthropic Claude Messages API client
│       ├── claudecli/           # Local `claude -p` CLI subprocess client
│       └── agycli/              # Local Antigravity `agy` CLI subprocess client (CWE-1427 sandboxed)
├── infrastructure/              # Technical foundations
│   ├── config/                  # YAML + env configuration loading and owners-file overlay/editing
│   ├── credentials/             # OS keyring + 0600 JSON file fallback store for AI credentials
│   ├── logging/                 # Structured `slog` loggers (stderr + optional uncolored file sink)
│   ├── storage/                 # SQLite persistence, deduplication, snapshots, cache, unmatched queue
│   │   └── migrations/          # Embedded SQL and Go goose schema migrations
│   └── telemetry/               # Anonymous PostHog usage events and scrubbed Sentry error reporting
├── cli/                         # CLI command router, flag parsing, provider wiring, human & JSON output
├── testutil/
│   └── testenv/                 # Test-only: Isolate(t) shields tests from live logins, keychain, config, and the sync DB
└── version/                     # Build version/commit/date metadata
```

## Layers

### 1. Entry Points (`internal/cli/`, `internal/api/`, `web/`)

- **`internal/cli/`** — Command router (`router.go`), flag parsing (`flags.go`, `usage.go`), provider construction (`providers.go`), interactive review prompts (`review.go`), and human/JSON output (`output.go`, `json_output.go`).
- **`internal/api/`** — Local HTTP API server (`itemize serve`) backed by `application/service.SyncService` (with per-job lazy client resolution), `application/{auth,cache,doctor,learn,owners,status,undo,unmatched}`, and `infrastructure/storage`, with a loopback `Host` guard against DNS rebinding, a route-scoped `/api/auth/*` loopback + `RemoteAddr` + `Referer` guard (`AuthLoopback`), and per-route `ResponseController` deadlines (`middleware/security.go`), static bearer-token auth required for non-loopback binds (`middleware/auth.go`), configurable-origin CORS/CSRF enforcement with route-aware preflights (`middleware/cors.go`), structured request logging (`middleware/logging.go`), and JSON panic recovery (`middleware/recoverer.go`). Global order: Logging → Recoverer → global body-read & default write deadlines → LoopbackHost (loopback binds only) → CORS (enforcing `Origin` / `Sec-Fetch-Site` on all non-`OPTIONS` `/api/auth/*` methods alongside state-changing routes and live-upstream `GET`s) → `/api` BearerAuth → telemetry hook (`apiRouteGroup`, including `"auth"`) → `/api/auth` `AuthLoopback` → `/api/transactions` 60s write deadline override (and per-request `ResponseController` write deadlines on online `/api/doctor`, `/api/undo/plan`, `POST /api/undo`, and `POST /api/learn`). The router's `NotFound` fallback serves the embedded web UI (`internal/webui`, assets from `web/dist` via `web/embed.go`): extensionless paths get `index.html` so client routes survive reloads, while `/api` paths, non-GET/HEAD requests and missing asset files keep the JSON 404. `web/` is a Solid 2 + Vite 8 SPA whose only network access is `web/src/api.ts` (relative `/api` calls, so it works unchanged behind a desktop webview pointed at `itemize serve`); `web/dist` is built by `make web`, ignored by git except a `.gitkeep` placeholder that keeps `//go:embed` compiling without Node. `Server.Shutdown` cancels the handler-scoped auth flow context, calls `auth.Service.CancelAllFlows()` to close ephemeral OAuth callback listeners immediately, shuts down HTTP intake, and drains active auth wait goroutines.

### 2. Application Layer (`internal/application/`)

Orchestrates workflows by coordinating domain logic, adapters, and infrastructure:

- **`sync/`** — `Orchestrator` (`orchestrator.go`), multi-target runner (`multi.go`), Monarch preflight fetching (`fetch.go`), one-transaction-per-order ownership (`claims.go`), multi-delivery consolidation (`consolidator.go`), pending-to-posted reconciliation (`reconciliation.go`), unmatched order queue (`unmatched.go`), and per-provider handlers (`handlers/walmart.go`, `handlers/amazon.go`, `handlers/simple.go`).
- **`service/`** — In-process async sync job coordinator (`sync_service.go`) for `itemize serve`.
- **`status/`** — Offline status report aggregation (`status.go`) shared by `itemize status` and `GET /api/status`.
- **`auth/`** — Shared interactive and HTTP AI credential login/logout/status/local-selection orchestration (`service.go`, backed by `flowtrack.Registry`), including deterministic flow deadlines, same-provider pending-flow replacement, a global 4-flow cap, commit-boundary cancellation guards, and `CancelAllFlows` for server shutdown.
- **`cache/`** — Shared category-cache confidence evaluation, review threshold resolution, and deterministic rule-suggestion orchestration (`cache.go`) used by both `itemize cache` and `/api/cache*`.
- **`doctor/`** — Parallel offline/online diagnostics (`doctor.go`) across SQLite, Monarch, LLM backend, rules, and all discovered retail accounts.
- **`learn/`** — Scans processed orders in Monarch for manual category corrections and persists them into `item_category_cache` as `learned`.
- **`owners/`** — Household owner lookup, validation, and thread-safe `owners.yaml` overlay service (`owners.go`, `service.go`) shared by `itemize owners`, `/api/owners*`, `/api/providers`, and `SyncService`.
- **`targets/`** — Resolves enabled retail providers/accounts and applies `-providers` / `-exclude` filters.
- **`undo/`** — Restores pre-mutation Monarch transaction snapshots (`service.go`) without overwriting transactions owned by other orders.
- **`unmatched/`** — Shared unmatched order queue list, state summary, retry-window metadata, dismiss, and bulk-clear orchestration (`unmatched.go`) used by both `itemize unmatched` and `/api/unmatched*`.

**Dependencies:** Domain, Adapters, Infrastructure.

### 3. Domain Layer (`internal/domain/`)

Contains pure business logic with **no external dependencies** (no HTTP, SQL, filesystem I/O, logging, or wall-clock calls). Only `internal/adapters/providers` interfaces, sibling `internal/domain/*` packages, and `monarch-go/v2` value structs are imported.

- **`allocator/`** — Pro-rata cent-exact allocation math (`prorata.go`).
- **`categorizer/`** — `Categorizer` (`categorizer.go`), narrow `Backend` port (`backend.go`), `ChatBackend` adapter (`chat_backend.go`), deterministic rules (`rules.go`), in-memory cache (`cache.go`), few-shot example selection (`examples.go`), and rule suggestions (`suggest.go`). Precedence: deterministic rules → persistent cache (`user > learned > llm`) → LLM backend.
- **`learn/`** — Pure diffing between recorded splits/categories and current Monarch state (`learn.go`).
- **`matcher/`** — Fuzzy transaction matching by amount (±$0.01) and date (±5 days), multi-charge matching, and subset-sum matching (`matcher.go`, `multi.go`, `subset.go`).
- **`splitter/`** — Groups categorized items, distributes tax proportionally with cent-exact rounding, skips synthetic splits for single-category orders, and formats Monarch notes/order links (`splitter.go`).
- **`validator/`** — Charge-sum validation against order totals (`charges.go`).

### 4. Adapters Layer (`internal/adapters/`)

Integrates with external retail and AI APIs behind domain/application interfaces:

- **`providers/`** — Implements `OrderProvider` (`types.go`) for all 5 retailers: `walmart`, `costco`, `amazon`, `target`, and `homedepot`.
- **`clients/`** — Builds the Monarch client (`clients.go`, `monarch-go/v2`) and registers all **10 LLM categorization backends** in `backendSpecs` (`backends.go`), resolved with `env > config.yaml > auth store` precedence:
  1. `openai` — OpenAI Chat Completions (`openai/client.go`) or custom `OPENAI_BASE_URL`
  2. `openai-decisions` — OpenAI Decisions API (`openai/decisions.go`)
  3. `chatgpt` — Sign in with ChatGPT subscription OAuth + Responses API (`openai/siwc.go`, `openai/responses.go`)
  4. `openrouter` — OpenRouter API key or OAuth PKCE (`openrouter/`)
  5. `anthropic` — Anthropic Claude Messages API (`anthropic/`)
  6. `gemini` — Google AI Studio via OpenAI-compatible endpoint (`openai/client.go`)
  7. `claude-cli` — Local `claude -p` CLI subprocess (`claudecli/`)
  8. `agy-cli` — Local Antigravity `agy` CLI subprocess with CWE-1427 tool-denial sandboxing (`agycli/`)
  9. `ollama` — Local Ollama server (`localprobe/` + `openai/client.go`, default `http://localhost:11434/v1`)
  10. `lmstudio` — Local LM Studio server (`localprobe/` + `openai/client.go`, default `http://localhost:1234/v1`)

  Shared HTTP redirect/cleartext/redaction guards live in `httpsec/`, CLI subprocess and shared JSON-extraction helpers in `cliutil/` (reused by `anthropic/`, `claudecli/`, and `agycli/`), LLM error classification in `llmerr/`, retries in `llmretry/` and `retry.go`, and OAuth/PKCE helpers in `oauth/`.

**Dependencies:** Domain, Infrastructure.

### 5. Infrastructure Layer (`internal/infrastructure/`)

Technical foundations at the bottom of the dependency graph:

- **`config/`** — Loads `config.yaml` and environment overrides (`config.go`), plus comment-preserving `~/.itemize/owners.yaml` overlay/editing (`owner_edit.go`).
- **`credentials/`** — OS keyring storage (`zalando/go-keyring`) with a locked `0600` JSON file fallback and secret redaction (`Record.LogValue()` / `Record.Redacted()`).
- **`logging/`** — `slog`-based Maven and JSON handlers writing to `stderr` plus an optional uncolored log file (`logger.go`, `maven_handler.go`).
- **`storage/`** — SQLite persistence (`modernc.org/sqlite`) with embedded SQL and Go goose migrations (`migrations/`), deduplication (`processing_records`, `order_transactions`), `item_category_cache`, `unmatched_orders`, and `transaction_snapshots`.
- **`telemetry/`** — Anonymous PostHog usage telemetry (`posthog.go`, `install_id.go`) and scrubbed Sentry unexpected-error capture (`telemetry.go`).

## Dependency Flow

```
┌───────────────────────────┐   ┌───────────────────────────┐
│        CLI Layer          │   │        API Layer          │
│     (internal/cli/)       │   │     (internal/api/)       │
└─────────────┬─────────────┘   └─────────────┬─────────────┘
              └───────────────┬───────────────┘
                              ▼
┌───────────────────────────────────────────────────────────┐
│                    Application Layer                      │
│  (internal/application/{sync,service,auth,doctor,...})    │
└──────────────┬──────────────┬──────────────┬──────────────┘
               ▼              ▼              ▼
        ┌────────────┐ ┌────────────┐ ┌────────────────┐
        │   Domain   │ │  Adapters  │ │ Infrastructure │
        │   (pure)   │ │            │ │                │
        └────────────┘ └─────┬──────┘ └────────────────┘
                             │                 ▲
                             └─────────────────┘
                       (config, credentials, logging)
```

### Key Principles

1. **Domain stays pure** — Pure business logic with no HTTP, DB, file I/O, logging, or clock calls.
2. **Application coordinates** — Orchestrates sync, undo, learn, doctor, auth, and HTTP jobs.
3. **Adapters isolate external systems** — Retail providers, Monarch SDK, and all 10 LLM backends sit behind narrow consumer interfaces.
4. **Infrastructure is foundational** — Config, credentials, logging, SQLite/goose storage, and telemetry have no upward dependencies.
5. **CLI and API are thin entry points** — Flag/HTTP parsing and response formatting delegate to `internal/application/`.

## Data Flow

### Example: Syncing a Retail Order

```
1. CLI routes command and parses flags
   └─> internal/cli/router.go, internal/cli/flags.go

2. CLI builds provider and clients
   └─> internal/cli/providers.go -> internal/adapters/providers/<retailer>/
   └─> internal/adapters/clients/clients.go, backends.go

3. CLI invokes sync orchestrator
   └─> internal/application/sync/orchestrator.go

4. Orchestrator prefetches Monarch categories/transactions and checks claims
   └─> internal/application/sync/fetch.go, claims.go
       └─> monarch-go/v2 SDK

5. Orchestrator fetches orders from retailer provider
   └─> internal/adapters/providers/<retailer>/provider.go

6. Handler matches order to Monarch transaction(s)
   └─> internal/domain/matcher/matcher.go

7. Handler categorizes items (rules -> SQLite cache -> configured LLM backend)
   └─> internal/domain/categorizer/categorizer.go
       └─> internal/adapters/clients/backends.go -> concrete LLM adapter

8. Handler builds category splits and proportional tax allocation
   └─> internal/domain/splitter/splitter.go

9. Handler records pre-mutation snapshot and updates Monarch
   └─> internal/infrastructure/storage/snapshots.go
   └─> internal/adapters/clients/clients.go -> monarch-go/v2 SDK

10. Orchestrator persists processing record and order-transaction claims
   └─> internal/infrastructure/storage/sqlite.go
```

## Adding a New Provider

See [adding-providers.md](adding-providers.md) for the full walkthrough. Quick steps:
1. Implement `providers.OrderProvider` in `internal/adapters/providers/<name>/`
2. Add a config struct in `internal/infrastructure/config/config.go`
3. Register wiring in `internal/cli/providers.go` and `internal/application/targets/`
4. Route to `SimpleHandler` or add a specialized handler in `internal/application/sync/handlers/`

## Migration History

**October 2024:** Refactored from the original flat package layout to the current layered architecture (`internal/domain/`, `internal/application/`, `internal/adapters/`, `internal/infrastructure/`, `internal/cli/`). Subsequent milestones added Amazon, Target, and Home Depot providers, the local HTTP API (`internal/api/`), goose migrations, snapshot undo, manual-correction learning, household owners, OS keyring credentials, and the 10-backend pluggable LLM registry.

## Testing Strategy

See [testing.md](testing.md) for detailed guidelines:
- **Domain layer:** Pure unit tests without mocks or external I/O.
- **Application layer:** Integration and handler tests with fakes/in-memory SQLite.
- **Adapters & infrastructure:** Unit tests with `httptest.Server`, `t.TempDir()`, and isolated env via `t.Setenv`.
- **Bug fixes:** Mandatory TDD — write a failing regression test first, fix, run `go test ./... -race`, and log in `docs/bug-fixes.md`.

## Further Reading

- [AGENTS.md](../AGENTS.md) — Condensed codebase map and agent engineering conventions
- [configuration.md](configuration.md) — Configuration, CLI flags, environment variables, and LLM backends
- [adding-providers.md](adding-providers.md) — Guide to adding new retailers
- [testing.md](testing.md) — Testing strategy and guidelines
- [deduplication-safety.md](deduplication-safety.md) — Two-layer deduplication and claim ownership invariants
