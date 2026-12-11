# Design: Frictionless AI Onboarding, Unified Guided Login, and Local UI Architecture

**Status:** Proposed  
**Last Updated:** December 2026  
**Related Issues:** [#167](https://github.com/eshaffer321/itemize/issues/167) (Zero-API-key AI onboarding), [#148](https://github.com/eshaffer321/itemize/issues/148) (Local web UI + guided browser auth), [#156](https://github.com/eshaffer321/itemize/issues/156) (macOS Developer ID signing & notarization), [#147](https://github.com/eshaffer321/itemize/issues/147) (Decisions / local classifier benchmark), [#165](https://github.com/eshaffer321/itemize/issues/165) (Cache low-confidence bug)

---

## Problem Statement

Community feedback surfaced two primary onboarding bottlenecks for `itemize`:

1. **AI billing/API-key friction:** Users with existing ChatGPT Plus/Pro, Claude Pro/Max, or Google AI subscriptions hesitate to create a separate developer billing account and copy/paste API keys, even though household API usage is pennies per month.
2. **Retailer & Monarch cookie/cURL friction:** Copying `MONARCH_COOKIE` and per-retailer DevTools cookies/cURLs (`walmart -init curl.txt`, `costco-cli -cmd import-token`, `pbpaste | itemize target set-session`) is intimidating for non-CLI users and slows down CLI setup.

This document defines a three-phase architecture that solves AI setup first (1–2 commands from the CLI), unifies Monarch + retailer guided login next, and reuses the exact same Go backend and auth handlers across the local Web UI (`itemize serve`), a signed Desktop App, and an optional thin Chrome Extension.

---

## Architecture Principles

1. **Keep the domain layer pure (`internal/domain/`):** `categorizer.Categorizer` remains dependency-free over `categorizer.ChatClient`. All OAuth/PKCE, HTTP streaming, OS keychain, subprocess invocation, and localhost probing stay strictly under `internal/adapters/clients/` and `internal/infrastructure/`.
2. **One core engine across all surfaces:** Retailer fetching, Monarch transaction matching, proportional tax splitting, rules/cache, and SQLite deduplication remain in Go (`itemize` / `itemize serve`), never duplicated in browser-extension JavaScript.
3. **100% ToS-compliant authentication:** Never extract, scrape, or reuse first-party consumer OAuth tokens or session cookies (`claude.ai`, `codex`, `agy`, `gemini-cli`) outside their sanctioned protocols.
4. **Secure local-only operation:** `itemize serve` binds strictly to `127.0.0.1` by default, credentials live in the OS keychain (or `0600` local files) and are never logged or sent to telemetry.

---

## Phase 1: 1–2 Command CLI & Zero-API-Key AI Auth (`#167`)

### Target CLI Experience

```bash
# 1. Guided AI setup: auto-detects local servers / tools, or opens browser for 1-click OAuth
itemize init
# or directly:
itemize auth login chatgpt
itemize auth login openrouter

# 2. Verify & preview (assumes MONARCH_COOKIE and at least one retailer login
#    are already configured until Phase 2's `itemize connect` lands)
itemize sync -dry-run
```

### Provider Strategy (Verified Dec 2026)

| Backend | Auth Mechanism | Manual API Key? | ToS Status | Where It Fits |
| :--- | :--- | :--- | :--- | :--- |
| **OpenAI / ChatGPT** (Go, Plus, Pro, Business) | **Sign in with ChatGPT (SIWC)** OSS token sharing (`client_id=dynamic_agent_client`) | **No** (1-click browser OAuth) | Official self-serve OSS program | Primary path for ChatGPT subscribers |
| **OpenRouter** (Claude, GPT, Gemini, `:free`) | **OpenRouter OAuth PKCE** (`POST /api/v1/auth/keys`) | **No** (1-click browser OAuth) | Official zero-registration PKCE | Universal cloud fallback (50 RPD free, no card; 1-click Claude Haiku 4.5) |
| **Ollama / LM Studio** | Localhost HTTP probe (`:11434`, `:1234`) | **No** | Official | Zero-config default when already running locally |
| **Anthropic / Claude** (Max, Ultra, Team, Pro) | Monthly Console API credits (Max/Ultra/Team) or OpenRouter PKCE / guided key | Guided (`platform.claude.com`) | Official Messages API | Consumer OAuth & third-party `claude -p` wrapping restricted; `.mcpb` MCP extension planned for Phase 3 |
| **Google / Gemini** | `agy -p` headless subprocess (if installed) or AI Studio free key | No (`agy`) / ~20s copy (AI Studio) | `agy -p` permitted per ToS §6; AI Studio free tier official | Legacy `gemini-cli` consumer login retired June 2026; `createPerUserQuota` allowlisted |

### Detailed Adapter Designs

#### 1. OpenAI Sign in with ChatGPT (SIWC)
- **Spec:** `https://developers.openai.com/siwc/token-sharing-open-source`
- **OAuth Flow (`internal/adapters/clients/siwc/` or `openai/`):**
  1. Generate and persist a stable `ext_agent_host_id` in SIWC's required `urn:uuid:<uuid>` format — not a bare UUID (e.g., `"urn:uuid:..."` in `~/.itemize/auth/chatgpt-host.json`, `0600`).
  2. Bind an ephemeral loopback listener strictly on `127.0.0.1:<port>/auth/callback` (SIWC requires `127.0.0.1`, not `localhost`, and exact `redirect_uri` match on both `/authorize` and `/oauth/token`).
  3. Open system browser to `https://auth.openai.com/api/accounts/authorize` with:
     - `response_type=code`
     - `client_id=dynamic_agent_client` (first sign-in only)
     - `redirect_uri=http://127.0.0.1:<port>/auth/callback`
     - `agent_name_hint=itemize`
     - `ext_agent_host_id=urn:uuid:<uuid>`
     - `resource=https://api.openai.com/v1`
     - `scope=openid profile email offline_access resource.invoke chatgpt.tokens.use.direct`
     - PKCE `S256` (`code_challenge` + `state`).
  4. On callback (`?code=...&state=...&client_id=oaiapp_...`), validate `state`, retain the dynamically issued `client_id` (`oaiapp_...`), and exchange `code` + `code_verifier` + `client_id` + `redirect_uri` + `resource` at `POST https://auth.openai.com/api/accounts/oauth/token` (no client secret). From the token response, persist `access_token` (`~1h` TTL), `refresh_token`, and granted `scope` alongside the issued `client_id` (`oaiapp_...`). Always reuse that issued `client_id` (never `dynamic_agent_client`) on token exchange, refresh, and future logins **for that registered ChatGPT account/workspace**, whereas registering a **new** ChatGPT account or workspace starts with `dynamic_agent_client`.
  5. Verify `chatgpt.tokens.use.direct` is present in the granted scopes; if the user granted identity-only or is on ChatGPT Free, explain cleanly and offer OpenRouter PKCE / API key fallback.
- **API Client Changes (`internal/adapters/clients/openai/`):**
  - Current `openai.Client` calls non-streaming `POST /v1/chat/completions`. SIWC requires the **Responses API**: `POST https://api.openai.com/v1/responses` with `"store": false` and `"stream": true` (SSE stream parser).
  - Query `GET https://api.openai.com/v1/models` with the SIWC Bearer token and filter `visibility == "list"` instead of hardcoding model slugs across ChatGPT Go/Plus/Pro tiers.
  - Handle non-standard pre-stream `{"detail":"..."}` errors as well as `401`/`403`/`429` (weekly user cap or workspace policy block) cleanly via `llmerr`.

#### 2. OpenRouter OAuth PKCE
- **Spec:** `https://openrouter.ai/docs/guides/overview/auth/oauth-pkce`
- **Flow:**
  1. Generate 32 random bytes, base64url-encode them without padding (43 characters) as the `code_verifier`, and derive the `S256` `code_challenge` from it.
  2. Open `https://openrouter.ai/auth?callback_url=http://127.0.0.1:<port>/callback&code_challenge=<c>&code_challenge_method=S256`.
  3. Exchange `code` + `code_verifier` at `POST https://openrouter.ai/api/v1/auth/keys` for `{ "key": "sk-or-v1-..." }`.
  4. Persist key and route via existing `openai.NewClientWithBaseURL(key, "https://openrouter.ai/api/v1")` with default `openrouter/free` (20 RPM / 50 RPD free, no credit card). Note: PKCE handles key provisioning only and does not grant free credits for paid models — selecting paid models such as Claude Haiku 4.5, GPT, or Gemini requires OpenRouter credits.

#### 3. Local Auto-Detection & Optional `agy` / `claude-cli` Boundaries
- **Ollama / LM Studio probe (`itemize init` & `itemize doctor`):** Parallel HTTP `GET` with 150ms timeout against `http://localhost:11434/api/tags` (Ollama) and `http://localhost:1234/v1/models` (LM Studio). Never silently hijack an explicit `CATEGORIZER_PROVIDER`, but surface as Option 1 in `itemize init` when detected.
- **Anthropic / Claude (`code.claude.com/docs/en/legal-and-compliance`):**
  - Consumer OAuth tokens are prohibited in third-party apps / Agent SDK, and `claude -p` consumer wrapping carries ToS + `--bare` breakage risk.
  - Keep existing `claude-cli` adapter explicitly documented as user-initiated/BYO local binary only; **do not** market or embed `claude -p` as the non-technical subscription path.
  - In `itemize init`, detect if the user wants Claude: highlight **Claude Max ($100/mo), Ultra ($200/mo), and Team monthly Platform API credits** (`claude.ai -> Settings -> Billing -> Link organization`, no Console credit card needed), or offer **1-click OpenRouter PKCE** — clearly distinguishing the free `:free` router (`openrouter/free`) from paid models like Claude Haiku 4.5, which require OpenRouter credits (PKCE provisions auth/key access only, not credits).
- **Google / Gemini:**
  - Because legacy `gemini-cli` consumer login retired on June 18, 2026 and direct GCP OAuth bills a GCP project (while `createPerUserQuota` is partner-allowlisted), `itemize init` offers:
    1. Auto-detected `agy` binary (`agy -p --output-format json`, permitted in headless mode by `antigravity.google/terms` §6; never read `agy` OAuth tokens). **Security requirement (CWE-1427):** because untrusted retailer item descriptions flow into the prompt, this invocation must explicitly pin a restrictive permission mode (e.g., `--mode`), disable/deny all agent tools (`run_command`, file read/write, MCP tools) via the supported control rather than relying on default `auto` mode, and never configure `permissions.allow` rules for file reads or shell commands on this path.
    2. Guided **Google AI Studio Free Key** (`https://aistudio.google.com/apikey` -> `https://generativelanguage.googleapis.com/v1beta/openai/`), explicitly disclosing free-tier prompt training (unless linked to AI Pro/Ultra credits or billing).

#### 4. Credential Storage & `SelectLLM` Precedence
- Introduce a small `internal/infrastructure/credentials/` store supporting OS Keychain (macOS Keychain / Windows Credential Manager / Linux Secret Service) with automatic `0600` JSON file fallback (`~/.itemize/credentials.json`) for headless/Docker environments.
- Precedence in `clients.SelectLLM`:
  1. Explicit env vars (`OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `OPENAI_BASE_URL`, `CATEGORIZER_PROVIDER`) — preserves existing CLI/cron/Docker determinism.
  2. Explicit `config.yaml` values.
  3. Saved OAuth/PKCE credentials from `credentials` store (SIWC ChatGPT, OpenRouter, etc.).
- `itemize doctor` validates saved OAuth tokens (refreshing if expired, zero-token `/v1/models` or `/api/v1/key` check) without spending inference quota.

---

## Phase 2: Unified Guided Auth for Monarch & Retailers (`#148`, `#270`, `#271`)

Replace manual DevTools cookie/cURL extraction and Playwright/Node dependencies with a unified `itemize connect <target>` backed by a pure-Go `--remote-debugging-pipe` CDP engine (`internal/adapters/browserauth/`, zero TCP sockets, zero Playwright; full specification in [docs/design-guided-browser-connect.md](design-guided-browser-connect.md)):

| Target | Current Friction | Guided Replacement | Special Constraints |
| :--- | :--- | :--- | :--- |
| **Monarch** (Wave 1, `#270`) | Copy `MONARCH_COOKIE` from DevTools GraphQL | Ephemeral pure-Go pipe CDP login to `app.monarch.com` -> extract `session_id` + `csrftoken` -> validate via `Categories.List` (plus `-paste` fallback) | Handle 2FA/passkeys interactively in visible browser; store in `credentials.Store` (`KindSessionCookie`) |
| **Amazon** (Wave 1, `#270`) | Required Node + Playwright (~150 MB Chromium) | Persistent pure-Go pipe CDP login (`itemize connect amazon -account <name>`, keeping `amazon setup` as transitional alias) | Keep multi-account `~/.itemize/amazon/<account>` profiles and atomic `0600` `~/.amazon-go/` cookies |
| **Target** (Wave 2, `#271`) | Open Incognito -> copy `history` as cURL -> `pbpaste \| itemize target set-session` | Launch **ephemeral** pure-Go pipe CDP context to `target.com/orders`, capture the `history` request headers/tokens via `Network.enable` (no `Runtime.enable`), close without signing out | **Critical:** Target rotates refresh tokens on every use; must never persist a reusable browser profile that stays open or auto-refreshes |
| **Walmart** (Wave 2, `#271`) | Install `walmart` CLI -> copy `getOrder` cURL -> `walmart -init` | Capture cookies in pure-Go pipe CDP and write `~/.walmart-api/cookies.json` directly from `itemize` | Guard against bot challenges; expose status in `itemize doctor` |
| **Costco** (Wave 2, `#271`) | Install `costco-cli` -> copy `oauth2/v2.0/token` JSON response | Capture `signin.costco.com` token response in pure-Go pipe CDP and save `~/.costco/tokens.json` | Respect existing `costco-go` token schema (~90d refresh token) |

---

## Phase 3: Local Web UI -> Signed Desktop App -> Chrome Extension (`#148`, `#156`)

```
+-------------------------------------------------------------------+
| Surfaces                                                          |
|  1. CLI (`itemize`)                                               |
|  2. Embedded Web UI (`itemize serve` on 127.0.0.1, embed.FS)      |
|  3. Signed Desktop App (Wails / menu-bar wrapper, #156 notarized) |
|  4. Thin Chrome Extension (triggers local API + Built-in AI)      |
+---------------------------------+---------------------------------+
                                  | HTTP/JSON on 127.0.0.1 (+ CORS/token)
+---------------------------------v---------------------------------+
| Shared Go Core (`itemize`)                                        |
|  - Auth flows (SIWC, OpenRouter PKCE, pure-Go CDP `connect`)      |
|  - Sync Orchestrator, Providers (Walmart/Costco/Amazon/Target)    |
|  - Pure Domain (`matcher`, `allocator`, `splitter`, `rules`)      |
|  - SQLite (`monarch_sync.db`: dedup, snapshots/undo, item cache)  |
+-------------------------------------------------------------------+
```

### Surface-Specific Capabilities

1. **Embedded Local Web UI (`itemize serve` + `embed.FS`):**
   - Zero Node runtime required at execution time; `itemize ui` launches `itemize serve` on `127.0.0.1` and opens the browser.
   - **Chrome Built-in AI (`LanguageModel` / Gemini Nano) & Browser Categorization Handoff:** Stable on `http://localhost` since Chrome 148! The Web UI can feature-detect `window.LanguageModel?.availability()` and offer **"Use Built-in Chrome AI (Free & On-Device)"** with zero accounts, zero API keys, and zero network egress of receipt data. Because `POST /api/sync` (`internal/api/handlers/sync.go`, `dto.StartSyncRequest`) currently accepts job options only and runs asynchronously via `SyncService`, browser-side categorization uses a three-step handoff backed by a per-job `BrowserBridgeChatClient` implementing `categorizer.ChatClient` (keeping `internal/domain/categorizer` pure and running local rules + SQLite cache server-side first):
     1. **Start (`POST /api/sync`):** Extend `dto.StartSyncRequest` with `categorizer_mode` (`"server"` default | `"browser_builtin"`).
     2. **Pause & Expose Pending Batch (`GET /api/sync/{jobId}`):** When uncached items require classification under `"browser_builtin"`, the bridge generates a unique `batch_id`, transitions `SyncJobResponse.Status` to `"awaiting_categorization"`, populates `pending_categorization: { batch_id, order_id, items: [{ index, name, price, quantity, retailer_category, provider }], categories: [{ id, name, group_name }], prompt_hints }`, and blocks on a context-aware channel with a job timeout (plus cancellation via `DELETE /api/sync/{jobId}`) so closed browser tabs never leak goroutines.
     3. **Submit & Resume (`POST /api/sync/{jobId}/categorizations`):** The Web UI creates a session via `const session = await window.LanguageModel.create()` (inside a user gesture when `availability() === "downloadable"`), runs `await session.prompt(..., { responseConstraint: categorySchema })` locally, and submits `{ batch_id, categorizations: [{ item_name, category_id, category_name, confidence }] }`. The server validates `jobId` + `batch_id` (returning `409 Conflict` on stale/duplicate batches) and resumes `Categorizer`, which validates category IDs against active Monarch categories, applies cache/review rules (`#165`), runs `Splitter`, and persists SQLite dedup normally.
   - **API hardening needed (`internal/api/server.go`):** Replace static `AllowedOrigins` (`:3000`, `:5173`) with dynamic same-origin serving + per-session CSRF/origin check when exposing mutation/auth endpoints (`/api/auth/*`, `/api/connect/*`, `/api/sync`).
2. **Signed Desktop App (`#156`):**
   - Package `itemize serve` UI inside a lightweight native wrapper (e.g., Wails or macOS menu-bar app) signed & notarized with Apple Developer ID (`#156`) so non-CLI users never see Gatekeeper blocks or touch a terminal.
   - **macOS Apple `FoundationModels` (macOS 26/27 Apple Silicon):** Evaluate a tiny Swift helper (`itemize-afm`) or `blacktop/go-foundationmodels` for zero-download on-device categorization (respecting the 4K–8K context window by chunking to 10–15 items/call).
   - **Claude Desktop `.mcpb` Extension:** Optional `itemize mcp` mode packaged as a 1-click `.mcpb` bundle so Claude Pro/Max/Ultra users can trigger interactive Monarch syncs inside Claude Desktop with zero API key.
3. **Thin Chrome Extension:**
   - Avoid duplicating four complex retailer scrapers/normalizers and transaction matching in extension JS.
   - Instead, use **Chrome Built-in AI (`LanguageModel`, stable since Chrome 138)** + **OpenRouter PKCE** (`chrome.identity.launchWebAuthFlow`) + Native Messaging / `127.0.0.1` handoff to the local `itemize` engine (with optional browser-tab cookie handoff for Monarch/retailers).

---

## Testing, Verification, and Open Risks

1. **Benchmark small/local models before making them defaults (`#147`):** Test Gemini Nano (~3B), Apple `FoundationModels` (~3B), and `openrouter/free` models on the 100–200 item Walmart/Costco/Amazon/Target dataset alongside `#147`, paying special attention to terse Costco receipt abbreviations (`KS BATH TISSUE`, `KS ORG EGGS`).
2. **Verify SIWC Responses API structured output:** Confirm `text.format` JSON schema enforcement and SSE error formats against live `https://api.openai.com/v1/responses` with a `dynamic_agent_client` token.
3. **Keychain vs. headless Linux / Docker:** Ensure credential lookup degrades cleanly to `0600` files and env vars without blocking or prompting on headless servers/cron.
4. **Zero-Playwright browser footprint (resolved in `#270`):** `itemize connect` drives the user's already-installed Chromium-family browser (Chrome, Brave, Edge, Chromium, Arc, Vivaldi) via stdlib `--remote-debugging-pipe` CDP (zero Node.js, zero ~150 MB Chromium download, zero TCP sockets), with `-browser <path>` and `-paste` fallbacks.
5. **Security & Privacy:** Never write OAuth tokens, refresh tokens, `MONARCH_COOKIE`, or `sk-or-v1-...` keys to logs (`slog`), `config.yaml` examples, SQLite `api_calls`, or Sentry telemetry.
6. **Subprocess Prompt-Injection Hardening (`agy -p`):** Add a test with a crafted item description instructing the model to read or edit a local file, verifying that the restrictive mode + tool-disablement flags prevent any tool execution.
