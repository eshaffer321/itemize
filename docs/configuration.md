# Configuration & CLI Reference

[Back to README](../README.md) · [Retailer Setup](providers.md) · [Categorization Feedback](categorization-feedback.md) · [Troubleshooting](troubleshooting.md)

**Jump to:** [Precedence & working directory](#precedence-and-working-directory) · [`config.yaml` reference](#configyaml-reference) · [Categorization rules & LLM backends](#categorization-rules-and-llm-backends) · [CLI reference](#cli-reference) · [Environment variables](#environment-variables) · [Transaction owners](#transaction-owners) · [API server](#api-server) · [Telemetry](#telemetry)

---

## Precedence and working directory

`itemize` loads configuration using `config.LoadOrEnv()` from `./config.yaml` in the **current working directory** (`$PWD`) when present, otherwise `~/.itemize/config.yaml` when present, enforcing strict **`env > config.yaml > credential store`** precedence for both Monarch (`MONARCH_COOKIE` > `monarch.cookie` > `itemize connect monarch`) and AI backends:

1. **When `./config.yaml` or `~/.itemize/config.yaml` exists:** `itemize` parses the YAML file and expands `${VAR}` / `$VAR` placeholders inside YAML scalar values from the environment. When loaded from `~/.itemize/config.yaml`, a relative `storage.database_path` resolves relative to `~/.itemize/` (never `$PWD`). If `storage.database_path` is omitted or empty, it falls back to the default database path below. In this mode, `MONARCH_COOKIE`, `OPENAI_API_KEY` (`OPENAI_APIKEY`), `OPENROUTER_API_KEY`, `ANTHROPIC_API_KEY` (`CLAUDE_API_KEY`), `GEMINI_API_KEY`, `LOG_LEVEL`, `LOG_FORMAT`, `OPENAI_MODEL`, `OPENAI_DECISIONS_MODEL`, `OPENAI_BASE_URL`, `CHATGPT_MODEL`, `OPENROUTER_MODEL`, `ANTHROPIC_MODEL`, `GEMINI_MODEL`, `CLAUDE_CLI_BINARY`, `CLAUDE_CLI_MODEL`, `AGY_CLI_BINARY`, `AGY_CLI_MODEL`, `CATEGORIZER_PROVIDER`, `CATEGORIZER_REVIEW_THRESHOLD`, `CATEGORIZER_EXPLICIT_REVIEW`, `MONARCH_SYNC_TAG`, `MONARCH_SYNC_TAG_COLOR`, `MONARCH_REVIEW_LOW_CONFIDENCE`, and `MONARCH_INCLUDE_ORDER_LINKS` override `config.yaml` directly; other environment variables (such as `COSTCO_EMAIL`, `COSTCO_WAREHOUSE`, `COSTCO_ACCOUNT_NAME`, `AMAZON_ACCOUNT_NAME`, `AMAZON_COOKIE_FILE`, `TARGET_ACCOUNT_NAME`, and `HOMEDEPOT_COOKIE_FILE`) are read via `${VAR}` placeholders in `config.yaml` or fallback lookups.
2. **When neither config file exists:** `itemize` falls back to environment variables with built-in defaults (`~/.itemize/monarch_sync.db`, 14-day lookback, all configured providers enabled).
3. **Database path precedence:** `storage.database_path` in `config.yaml` > `MONARCH_DB_PATH` > `~/.itemize/monarch_sync.db` (if present) > legacy `./monarch_sync.db` (if present in `$PWD`, for backward compatibility) > `~/.itemize/monarch_sync.db` (created automatically on fresh installs).
4. **Local AI credential store fallback:** When neither environment variables nor `config.yaml` configures an LLM backend, `itemize` checks credentials saved in the local AI credential store (`itemize auth status`).
5. **Owners overlay:** Saved household owner mappings in `~/.itemize/owners.yaml` (managed by `itemize owners`) are merged on top of both modes.

> [!IMPORTANT]
> - **Running from anywhere (Homebrew):** On fresh installs, `itemize` stores its SQLite deduplication database at `~/.itemize/monarch_sync.db`, so running `itemize sync` from any directory shares the same ledger.
> - **Legacy `./config.yaml` and `./monarch_sync.db`:** If you keep a project-local `./config.yaml`, its `storage.database_path` takes precedence over `MONARCH_DB_PATH` and `~/.itemize/monarch_sync.db`. For `cron` or `launchd` jobs using a local `config.yaml`, either `cd` into that directory first or set `storage.database_path` to the **absolute path** of your existing database before moving `config.yaml` to `~/.itemize/config.yaml` (so moving the config never splits your deduplication history).

---

## `config.yaml` reference

`config.yaml` is optional. Create one when you want deterministic categorization rules, prompt hints, excluded Monarch categories, custom per-provider lookback windows, or a `sync_tag`:

```yaml
providers:
  walmart:
    enabled: true
    lookback_days: 14
    max_orders: 0               # 0 = all orders in window

  costco:
    enabled: true
    lookback_days: 14
    max_orders: 0
    account_name: "${COSTCO_ACCOUNT_NAME}"
    # Sign in to create ~/.costco/tokens.json or ~/.costco/accounts/<name>/tokens.json
    # (see docs/providers.md#costco). email and warehouse_number apply to the unnamed default only:
    # email: "${COSTCO_EMAIL}"
    # warehouse_number: "${COSTCO_WAREHOUSE}"
    # Optional explicit account list for `itemize sync` and `itemize doctor`
    # (defaults to auto-discovering ~/.costco/ and ~/.costco/accounts/*):
    # accounts:
    #   - default
    #   - partner

  amazon:
    enabled: true
    lookback_days: 14
    max_orders: 0
    account_name: "${AMAZON_ACCOUNT_NAME}"
    cookie_file: "${AMAZON_COOKIE_FILE}"
    # Optional explicit account list for `itemize sync` and `itemize doctor`
    # (defaults to auto-discovering saved accounts under ~/.amazon-go):
    # accounts:
    #   - default
    #   - wife

  target:
    enabled: true
    lookback_days: 14
    max_orders: 0
    account_name: "${TARGET_ACCOUNT_NAME}"
    # Optional explicit account list (defaults to ~/.itemize/target/session-*.json):
    # accounts:
    #   - default

  homedepot:
    enabled: true
    rate_limit: 1s              # pause between order-detail requests
    lookback_days: 14
    max_orders: 0
    cookie_file: "${HOMEDEPOT_COOKIE_FILE}"

monarch:
  cookie: "${MONARCH_COOKIE}"
  sync_tag: "${MONARCH_SYNC_TAG}"       # optional tag applied to synced transactions (e.g. "itemized")
  sync_tag_color: "#4A90D9"             # hex color used if sync_tag is created in Monarch
  review_low_confidence: true           # set NeedsReview=true when any item falls below the backend/configured review threshold (default 0.75 chat, 0.46/0.70 openai-decisions)
  include_order_links: true             # append clickable retailer order URL (or Receipt/Order reference) footer to Monarch notes (MONARCH_INCLUDE_ORDER_LINKS)

openai:
  api_key: "${OPENAI_API_KEY}"
  model: "gpt-6-luna"
  decisions_model: "gpt-6-luna"        # optional model override when provider is "openai-decisions"
  base_url: "${OPENAI_BASE_URL}"        # optional custom endpoint (e.g. http://localhost:11434/v1)

chatgpt:
  model: "${CHATGPT_MODEL}"             # optional model override when provider is "chatgpt"

openrouter:
  api_key: "${OPENROUTER_API_KEY}"      # optional if logged in via `itemize auth login openrouter`
  model: "openrouter/free"              # default free router; paid models require OpenRouter credits

anthropic:
  api_key: "${ANTHROPIC_API_KEY}"
  model: "claude-haiku-4-5"

gemini:
  api_key: "${GEMINI_API_KEY}"          # Google AI Studio key (free tier available, no credit card)
  model: "gemini-3.5-flash-lite"        # default Gemini model

claude_cli:
  binary: "${CLAUDE_CLI_BINARY}"        # optional path to `claude` binary (default: "claude")
  model: "${CLAUDE_CLI_MODEL}"          # optional model override (default: "claude-haiku-4-5")

agy_cli:
  binary: "${AGY_CLI_BINARY}"           # optional path to `agy` binary (default: "agy")
  model: "${AGY_CLI_MODEL}"             # optional model override (default: "default", omitting --model)

categorizer:
  provider: "${CATEGORIZER_PROVIDER}"   # "openai" | "openai-decisions" | "chatgpt" | "openrouter" | "anthropic" | "gemini" | "claude-cli" | "agy-cli" | "ollama" | "lmstudio" | "" (auto-detect)
  review_threshold: 0.75                # optional override in (0, 1]; defaults: 0.46 (openai-decisions w/ explicit review), 0.70 (without), 0.75 (chat)
  explicit_review: true                 # optional override allowing backend explicit abstain/needs-review choices
  cache_enabled: true                   # persist item -> category mappings in SQLite
  max_few_shot_examples: 15             # confirmed user/learned examples injected per LLM prompt (0 disables, max 50)
  exclude_categories:
    - "[TEMP] Amazon"
  prompt_hints:
    - "Use Groceries only for food; put paper goods and cleaning supplies in Household."
    - "Put protein powder and supplements in Health & Wellness, not Groceries."
  rules:
    - contains: "dog food"
      category: "Pets"
    - exact: "KS BATH TISSUE"
      provider: "costco"                # optional retailer filter: walmart | costco | amazon | target | homedepot
      category: "Household"
    - regex: "(?i)cat litter"
      category: "Pets"

storage:
  database_path: "monarch_sync.db"

observability:
  logging:
    level: "info"                       # debug | info | warn | error
    format: "text"                      # text | json
    file_path: ""                       # optional log file path (writes to both stderr and file)

server:                                 # `itemize serve` settings (CLI flags override)
  host: "127.0.0.1"                     # bind address; non-loopback requires api_token (or -allow-insecure-remote)
  port: 8080
  allowed_origins:                      # CORS origins; replaces the localhost:3000/5173 defaults, [] disables
    - "tauri://localhost"
    - "https://ui.tailnet.ts.net"
  api_token: "${ITEMIZE_API_TOKEN}"     # static bearer token for /api/* (>= 16 chars, no whitespace)
```

---

## Categorization rules and LLM backends

### Evaluation order

For each line item on an order, `itemize` resolves a Monarch category in this order:

1. **Deterministic `categorizer.rules`:** Evaluated in order before the cache or LLM. Each rule sets one matcher (`exact`, `contains`, or `regex`, matched against item names; `exact` and `contains` are case-insensitive), an optional `provider` filter, and the exact Monarch `category` name. Run `itemize doctor` to validate regex syntax and verify every referenced category exists in your Monarch account.
2. **SQLite item cache (`monarch_sync.db`):** Reuses previously resolved item-to-category mappings (`user > learned > llm` precedence). Pass `-no-cache` to bypass for a single run, or set `categorizer.cache_enabled: false`. See [Categorization Feedback](categorization-feedback.md).
3. **LLM backend:** Called only for items not covered by rules or cache. Categories listed in `categorizer.exclude_categories` (plus income, transfer, and disabled Monarch categories) are excluded from the prompt, and up to `categorizer.max_few_shot_examples` (`15` by default) active `user`/`learned` cache entries are injected as few-shot examples.

### LLM backend selection

- **`itemize init` (recommended interactive setup):** Auto-detects locally running Ollama/LM Studio servers, supports 1-click ChatGPT (SIWC) and OpenRouter OAuth login, and validates Anthropic, OpenAI, or Google AI Studio API keys before saving to the OS keyring or `0600` file credential store (pass `-no-browser` on headless hosts).
- Only `OPENAI_API_KEY` (or `OPENAI_APIKEY`) or custom `OPENAI_BASE_URL` (`openai.base_url`) set -> uses OpenAI / OpenAI-compatible endpoint (default model `gpt-6-luna`). When targeting a custom `OPENAI_BASE_URL` (such as Ollama at `http://localhost:11434/v1`, LM Studio, or llama.cpp), `OPENAI_API_KEY` is optional; set `OPENAI_MODEL` to the local model name.
- Only `ANTHROPIC_API_KEY` (or `CLAUDE_API_KEY`) set -> uses Anthropic Claude (default model `claude-haiku-4-5`).
- Both OpenAI and Anthropic configured -> defaults to OpenAI unless `CATEGORIZER_PROVIDER=anthropic` (or `categorizer.provider: "anthropic"`) is set.
- `itemize auth login chatgpt` (or `CATEGORIZER_PROVIDER=chatgpt`) -> uses **Sign in with ChatGPT (SIWC)** against your ChatGPT **Go, Plus, Pro, or Business** subscription (zero developer API key required; tokens refresh silently and discover eligible models via `GET /v1/models`, overridable via `CHATGPT_MODEL`, `chatgpt.model`, or `-model`). If your plan/workspace is ineligible (such as ChatGPT Free) or hits a usage cap, use `OPENAI_API_KEY` or `itemize auth login openrouter`.
- `itemize auth login openrouter` (or `OPENROUTER_API_KEY` / `CATEGORIZER_PROVIDER=openrouter`) -> uses **OpenRouter** via zero-registration OAuth 2.0 PKCE or an `sk-or-v1-...` API key against `https://openrouter.ai/api/v1` (precedence: `OPENROUTER_API_KEY` > `openrouter.api_key` in `config.yaml` > saved auth-store credential; model precedence: `OPENROUTER_MODEL` > `openrouter.model` > stored login model > `openrouter/free`).
  - **Free tier (`openrouter/free`, default):** No credit card required; 20 RPM and 50 RPD for accounts with `< $10` lifetime credit purchases (1,000 RPD once `>= $10` lifetime credits are purchased).
  - **Paid models (e.g. `anthropic/claude-haiku-4.5`, `openai/gpt-...`, `google/gemini-...`):** Require purchased OpenRouter credits (`https://openrouter.ai/settings/credits`); OAuth PKCE login provisions an API key and does not grant free credits for paid models. `itemize doctor` validates key status via OpenRouter's zero-token `GET /api/v1/key` endpoint and warns when a paid model is configured on a free-tier account.
- `GEMINI_API_KEY` (or `gemini.api_key` in `config.yaml` / `CATEGORIZER_PROVIDER=gemini`) -> uses **Google AI Studio (Gemini)** via Google's OpenAI-compatible endpoint (`https://generativelanguage.googleapis.com/v1beta/openai/`, default model `gemini-3.5-flash-lite`, 120s HTTP timeout; precedence: `GEMINI_API_KEY` > `gemini.api_key` in `config.yaml` > saved auth-store credential; model precedence: `GEMINI_MODEL` > `gemini.model` > stored model > `gemini-3.5-flash-lite`).
  - **Free tier (no credit card required):** Create an API key in [Google AI Studio](https://aistudio.google.com/apikey) without attaching billing.
  - **Data-use note:** On the Google AI Studio free tier, prompts and responses (receipt item names) may be used by Google to improve its products. Enable paid billing in Google AI Studio if you want Google's paid-tier data-handling terms (prompts not used for training).
  - **Google AI Pro / Ultra subscribers:** Eligible subscribers receive monthly Google Cloud / AI developer credits that can offset paid-tier Gemini API usage if you opt out of the free tier.
- `CATEGORIZER_PROVIDER=openai-decisions` (or `categorizer.provider: "openai-decisions"`) -> uses OpenAI's Decisions API (`POST /v1/decisions`, default model `gpt-6-luna`, overridable via `OPENAI_DECISIONS_MODEL` / `openai.decisions_model`) with per-item choice probabilities and explicit review support. Review threshold defaults to `0.46` when explicit review is enabled (`0.70` when `categorizer.explicit_review: false`, vs `0.75` on chat backends); override with `categorizer.review_threshold` or `CATEGORIZER_REVIEW_THRESHOLD`.
- `CATEGORIZER_PROVIDER=claude-cli` (or `categorizer.provider: "claude-cli"`) -> invokes your locally installed `claude` CLI (`claude -p --output-format json`) with zero API keys required (uses your local Claude Code sign-in; override model with `CLAUDE_CLI_MODEL` or binary with `CLAUDE_CLI_BINARY`). Note: this advanced/explicit-opt-in mode relies on your local `claude` CLI login and is subject to Anthropic's Claude Code Terms of Service (use `ANTHROPIC_API_KEY` for standard API billing).
- `CATEGORIZER_PROVIDER=agy-cli` (or `categorizer.provider: "agy-cli"`, or an active `KindCLI` record in the credential store) -> invokes your locally installed Google Antigravity CLI (`agy --output-format json ...`, requires **`agy` v1.5.28+** for `agy login --status` preflight; upgrade older installs first) with zero developer API keys required (uses your local `agy login` session). `itemize` itself never reads or modifies `~/.gemini/` — OAuth credentials and user settings remain owned by the unmodified `agy` binary and are overridden per session via `--settings`. Prompts are piped over `stdin` (without `-p`), `agy login --status` runs as a fast fail-closed auth preflight, and every call applies CWE-1427 prompt-injection hardening (session-only `--settings` lockbox with `"toolPermission": "strict"` and wildcard `permissions.deny` rules, `--disable-slash-commands`, `--sandbox`, isolated empty temp working directory, and stripped LLM API key env vars). Model precedence: `AGY_CLI_MODEL` > `agy_cli.model` > stored `Record.Model` > `"default"` (omitting `--model`); override binary with `AGY_CLI_BINARY` / `agy_cli.binary`.
- Override models per run with `OPENAI_MODEL`, `OPENAI_DECISIONS_MODEL`, `CHATGPT_MODEL`, `OPENROUTER_MODEL`, `ANTHROPIC_MODEL`, `GEMINI_MODEL`, `CLAUDE_CLI_MODEL`, or `AGY_CLI_MODEL`.

> [!NOTE]
> `OPENAI_API_KEY` ([platform.openai.com](https://platform.openai.com)) and `ANTHROPIC_API_KEY` ([console.anthropic.com](https://console.anthropic.com)) use pay-as-you-go developer API billing. For consumer ChatGPT subscriptions (Go, Plus, Pro, Business), run `itemize auth login chatgpt` for 1-click Sign in with ChatGPT auth; for local Claude Code CLI, use `CATEGORIZER_PROVIDER=claude-cli`; or set `OPENAI_BASE_URL` to a local OpenAI-compatible server. Because `itemize` evaluates rules and `monarch_sync.db` cache hits before calling the LLM and defaults to fast, low-cost models (`gpt-6-luna` / `claude-haiku-4-5`), typical household syncing on developer APIs costs only a few cents per month.

### Local AI Credential Store (`itemize auth`)

- **OS keyring first:** AI credentials saved by `itemize` use the OS keyring (`github.com/zalando/go-keyring` — macOS Keychain, Linux Secret Service, and Windows Credential Manager) under service name `"itemize"`. On macOS, `zalando/go-keyring` invokes `/usr/bin/security` under the hood so release binaries remain `CGO_ENABLED=0` cross-compilable.
- **macOS & Linux file fallback:** If the OS keyring returns an error (such as a headless Linux box, container, CI job, or SSH session without D-Bus/Secret Service), or when `ITEMIZE_DISABLE_KEYCHAIN=1` or `ITEMIZE_CREDENTIALS_FILE` is set, `itemize` falls back on macOS and Linux to `$ITEMIZE_CREDENTIALS_FILE` when set, or `~/.itemize/credentials.json` by default (directory `0700`, file `0600`), and prints a one-time warning when writing secrets that names the exact file path.
- **Windows scope:** Keyring storage via `zalando/go-keyring` works on Windows, but the file-based fallback is **not supported on Windows yet** because POSIX `0600` permission bits do not apply to Windows ACLs.
- **Status & diagnostics:** `itemize auth status` (and `-json`) reports whether `"keyring"` or `"file"` is in use (including `store_path` when `"file"`), with all secrets redacted. `itemize doctor` also notes the file store path when the file store is in use.

---

## CLI reference

### Subcommands

| Command | Description |
| :--- | :--- |
| `itemize sync [flags]` | Sync all enabled and configured providers and discovered accounts |
| `itemize <walmart\|costco\|amazon\|target\|homedepot> [flags]` | Sync a single retailer (`amazon <acct>` is shorthand for `amazon -account <acct>`) |
| `itemize doctor [flags]` | Validate SQLite, Monarch session, LLM backend, rules, and retailer sessions |
| `itemize connect <target> [flags]` | Guided browser sign-in (`monarch`, `amazon`, `walmart`, `costco`) via pure-Go `--remote-debugging-pipe` CDP (zero Playwright); supports `-account`, `-browser`, `-paste` (`monarch`, `walmart`, `costco`), `-timeout`, `-json` |
| `itemize disconnect <target> [flags]` | Remove saved credentials for `monarch`, `walmart`, or an `amazon` / `costco` account (`-account`, `-json`) |
| `itemize amazon setup -account <name>` | Transitional alias for `itemize connect amazon -account <name>` |
| `itemize amazon returns -account <name>` | Print Amazon's return/refund ledger as JSON (does not write to Monarch) |
| `itemize target set-session -account <name>` | Save a `target.com` session from a DevTools `Copy as cURL` piped on `stdin` |
| `itemize target refresh -account <name>` | Force-renew a saved Target login now (syncs renew automatically) |
| `itemize target orders -account <name> [-days N \| -order-id ID]` | Print Target orders as JSON without touching Monarch |
| `itemize cache list [-limit N] [filter]` | List cached item-to-category mappings (default limit `200`) |
| `itemize cache delete <pattern>` | Delete cached mappings matching `<pattern>` |
| `itemize cache clear` | Clear all cached item-to-category mappings |
| `itemize cache suggest-rules [-min-hits N] [-limit N]` | Suggest deterministic `config.yaml` rules from `user`/`learned` cache entries |
| `itemize status [flags] [order-id]` | Show recent sync runs, pending/provisional/failed orders, or order details (`-json` supported) |
| `itemize history [flags] [order-id]` | List stored orders or inspect one order ID (`-json` supported) |
| `itemize unmatched [list\|dismiss\|clear] [-json]` | Inspect, dismiss, or clear unmatched orders awaiting Monarch charges |
| `itemize learn [flags]` | Import manual category corrections from Monarch into the local cache (`-json` supported) |
| `itemize undo <order-id> [-dry-run] [-yes] [-verbose]` | Revert Monarch changes for a previously synced order and reset local deduplication state |
| `itemize undo -last [-provider <name>] [-dry-run] [-yes] [-verbose]` | Revert the most recently processed non-dry-run order (optionally filtered by provider) |
| `itemize owners [list\|set\|clear]` | List or assign Monarch household transaction owners per provider/account |
| `itemize init [-no-browser]` | Interactively verify and save an AI provider credential (`ollama`, `lmstudio`, `chatgpt`, `openrouter`, `anthropic`, `openai`, `gemini`) |
| `itemize auth [status\|login\|logout]` | Inspect, log in to, or remove local AI provider credentials (`-json` supported) |
| `itemize serve [-host 127.0.0.1] [-port 8080] [-open] [-allowed-origins list] [-allow-insecure-remote] [-verbose]` | Run the local HTTP sync API server and embedded Web UI (see [API server](#api-server)) |
| `itemize ui [-host 127.0.0.1] [-port 8080] [-open=true] [-allowed-origins list] [-allow-insecure-remote] [-verbose]` | Start the local server and open the Web UI in your default browser (same flags as `serve`, with `-open` enabled by default) |
| `itemize help` (or `-h`, `-help`, `--help`) | Print CLI usage, commands, flags, environment variables, and exit codes |
| `itemize version` (or `-version`, `--version`) | Print build version, commit, and timestamp (populated on release binaries) |

### Sync flags

| Flag | Default | Applies to | Description |
| :--- | :--- | :--- | :--- |
| `-dry-run` | `false` | `sync`, single provider | Run categorization and matching without modifying Monarch or marking orders as synced (still records the dry-run run/record and item category cache in local SQLite) |
| `-days int` | `14` | `sync`, single provider | Lookback window in days (`itemize sync` uses each provider's `lookback_days` unless `-days` is passed) |
| `-max int` | `0` | `sync`, single provider | Maximum orders to process (`0` = no limit) |
| `-force` | `false` | `sync`, single provider | Reprocess orders already recorded in `monarch_sync.db` |
| `-no-cache` | `false` | `sync`, single provider | Skip reading the persistent item categorization cache for this run |
| `-interactive` | `false` | `sync`, single provider | Prompt (`[a]pprove / [e]dit / [s]kip / [q]uit`) before writing each order |
| `-review-low` | `false` | `sync`, single provider | Prompt interactively only when an order has an item below the review threshold or flagged for review |
| `-json` | `false` | `sync`, single provider, `status`, `history`, `unmatched`, `learn`, `doctor` | Emit structured JSON on `stdout` (logs remain on `stderr`; cannot combine with `-interactive`/`-review-low`) |
| `-verbose` | `false` | `sync`, single provider, `serve` | Enable debug-level logs and print skipped already-processed orders |
| `-providers list` | all | `sync`, `doctor` | Comma-separated filter (e.g. `costco,amazon:wife`; `doctor` also accepts `monarch`) |
| `-exclude list` | none | `sync`, `doctor` | Comma-separated targets to skip (e.g. `walmart,amazon:old`) |
| `-fail-fast` | `false` | `sync` | Abort multi-target `itemize sync` on the first target failure |
| `-order-id string` | `""` | `amazon`, `target`, `costco`, `homedepot` | Process a single order ID (`costco` supports warehouse receipt barcodes only; not supported on `walmart`) |
| `-account string` | `""` | `amazon`, `target`, `costco` | Select named account (`target` defaults to `default`; `costco` defaults to `~/.costco` or `COSTCO_ACCOUNT_NAME`) |
| `-cookie-file string` | `""` | `amazon`, `homedepot` | Use an explicit cookie file path |
| `-list-accounts` | `false` | `amazon`, `costco` | List saved Amazon or Costco accounts and exit |

### `doctor` flags

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-offline` | `false` | Skip network calls; check config, SQLite, rule syntax, and local credential files/TTLs |
| `-json` | `false` | Emit structured JSON report on `stdout` |
| `-timeout dur` | `15s` | Per-check network timeout |
| `-providers list` | all | Check only listed targets (e.g. `monarch,target:default`) |
| `-exclude list` | none | Skip listed targets |

### JSON output & exit codes

Pass `-json` to `itemize sync`, `itemize <provider>`, `itemize status`, `itemize history`, `itemize unmatched`, `itemize learn`, or `itemize doctor` for machine-readable JSON on `stdout` while structured `slog` logs stay on `stderr`:

- `sync -json` / `<provider> -json` emit `summary` counts (`fetched`, `matched`, `split`, `processed`, `pending`, `skipped`, `unmatched`, `failed`), `categorization` source counts, per-order `splits` and items, and `action_required` (`auth_errors`, `review_items`, `unmatched`, `stale_unmatched`).
- `status -json` emits `last_runs`, `pending_orders`, `provisional_orders`, `failed_orders`, and `counts`.
- `history -json` emits `limit`, `total_count`, and `orders` (plus optional filter fields `provider`, `status`, `days`, `search`).
- `status <order-id> -json` / `history <order-id> -json` emit `order`, `transactions`, and `attempts`.
- `unmatched [list|dismiss|clear] -json` emits `summary` (`total`, `open`, `pending`, `stale`, `dismissed`, `resolved`), `orders` (with parsed `diagnostics` and `retry_command`), and `suggested_retry_commands`.
- `learn -json` requires `-dry-run` or `-yes` (refusing interactive prompts) and emits `summary`, `proposals`, and `skips`.

| Exit Code | Meaning |
| :--- | :--- |
| `0` | Clean success (zero target failures and zero order errors) |
| `1` | General, config, storage, partial target/order failure, or any failed `doctor` check |
| `2` | Invalid CLI flag or usage error |
| `3` | Authentication failure (`monarch_auth` or `provider_auth`) on `sync`, `<provider>`, `learn`, `undo`, or `owners` (`doctor` returns `1` for any failed check) |

---

## Environment variables

| Variable | Description |
| :--- | :--- |
| `MONARCH_COOKIE` | Optional Monarch session cookie override (`session_id=...; csrftoken=...`); overrides `config.yaml` and saved `itemize connect monarch` keyring credentials |
| `OPENAI_API_KEY` (`OPENAI_APIKEY`) | OpenAI API key (optional when targeting a custom local `OPENAI_BASE_URL`) |
| `OPENAI_BASE_URL` | Custom OpenAI-compatible endpoint (e.g. `http://localhost:11434/v1` for Ollama, LM Studio, or OpenRouter; overrides `config.yaml`) |
| `OPENAI_MODEL` | OpenAI model override (default `gpt-6-luna`; overrides `config.yaml`) |
| `OPENAI_DECISIONS_MODEL` | OpenAI Decisions model override when `CATEGORIZER_PROVIDER=openai-decisions` (default `gpt-6-luna`; overrides `config.yaml`) |
| `CHATGPT_MODEL` | ChatGPT subscription (SIWC) model override when `CATEGORIZER_PROVIDER=chatgpt` (overrides `config.yaml` and stored login model) |
| `OPENROUTER_API_KEY` | OpenRouter API key (`sk-or-v1-...`); overrides `config.yaml` and saved `itemize auth login openrouter` credentials |
| `OPENROUTER_MODEL` | OpenRouter model override (default `openrouter/free`; overrides `config.yaml` and stored login model) |
| `ANTHROPIC_API_KEY` (`CLAUDE_API_KEY`) | Anthropic Claude API key |
| `ANTHROPIC_MODEL` | Anthropic model override (default `claude-haiku-4-5`; overrides `config.yaml`) |
| `GEMINI_API_KEY` | Google AI Studio (Gemini) API key; overrides `config.yaml` and saved auth-store credentials |
| `GEMINI_MODEL` | Gemini model override (default `gemini-3.5-flash-lite`; overrides `config.yaml` and stored model) |
| `CATEGORIZER_PROVIDER` | Force `openai`, `openai-decisions`, `chatgpt`, `openrouter`, `anthropic`, `gemini`, `claude-cli`, `agy-cli`, `ollama`, or `lmstudio` (overrides `config.yaml`) |
| `CATEGORIZER_REVIEW_THRESHOLD` | Override low-confidence review threshold in `(0, 1]` (defaults: `0.46` / `0.70` for `openai-decisions`, `0.75` for chat; overrides `config.yaml`) |
| `CATEGORIZER_EXPLICIT_REVIEW` | `true`/`false` to enable or disable explicit backend abstain/review choices (overrides `config.yaml`) |
| `CLAUDE_CLI_MODEL` | Model override for `claude-cli` backend (default `claude-haiku-4-5`, or `default` to omit `--model`; overrides `config.yaml`) |
| `CLAUDE_CLI_BINARY` | Custom path or executable name for `claude-cli` backend (default `claude`; overrides `config.yaml`) |
| `AGY_CLI_MODEL` | Model override for `agy-cli` backend (default `default`, omitting `--model`; overrides `config.yaml` and stored model) |
| `AGY_CLI_BINARY` | Custom path or executable name for `agy-cli` backend (default `agy`; overrides `config.yaml`) |
| `MONARCH_DB_PATH` | SQLite database path when `config.yaml` omits `storage.database_path` (default `~/.itemize/monarch_sync.db`, falling back to legacy `./monarch_sync.db` if present) |
| `MONARCH_SYNC_TAG` | Optional Monarch tag applied to synced transactions (overrides `config.yaml`) |
| `MONARCH_SYNC_TAG_COLOR` | Hex color when creating `MONARCH_SYNC_TAG` (default `#4A90D9`; overrides `config.yaml`) |
| `MONARCH_REVIEW_LOW_CONFIDENCE` | `true`/`false` to toggle `NeedsReview` on low-confidence or flagged items (default `true`; overrides `config.yaml`) |
| `MONARCH_INCLUDE_ORDER_LINKS` | `true`/`false` to append retailer order URLs or receipt/order references to Monarch notes (default `true`; overrides `config.yaml`) |
| `WALMART_LOOKBACK_DAYS`, `WALMART_MAX_ORDERS` | Default lookback/max when unset in `config.yaml` (or env-only) |
| `COSTCO_LOOKBACK_DAYS`, `COSTCO_MAX_ORDERS` | Default lookback/max when unset in `config.yaml` (or env-only) |
| `COSTCO_ACCOUNT_NAME` | Default Costco account name when `-account` is omitted |
| `COSTCO_EMAIL` | Optional fallback email persisted to `~/.costco/config.json` during `itemize connect costco` when neither the token nor existing config provides one (unnamed default account only; does not configure Costco by itself) |
| `COSTCO_WAREHOUSE` | Optional warehouse number override for the unnamed default Costco account (`~/.costco/`; named accounts use their own `config.json`) |
| `AMAZON_LOOKBACK_DAYS`, `AMAZON_MAX_ORDERS` | Default lookback/max when unset in `config.yaml` (or env-only) |
| `AMAZON_ACCOUNT_NAME` | Default Amazon account name when `-account` is omitted |
| `AMAZON_COOKIE_FILE` | Explicit `amazon-go` cookie file path |
| `TARGET_LOOKBACK_DAYS`, `TARGET_MAX_ORDERS` | Default lookback/max when unset in `config.yaml` (or env-only) |
| `TARGET_ACCOUNT_NAME` | Default Target account name when `-account` is omitted (default `default`) |
| `ITEMIZE_TARGET_DIR` | Directory for Target session files (default `~/.itemize/target`) |
| `ITEMIZE_TARGET_DUMP_DIR` | Write raw Target API responses to this directory for debugging |
| `HOMEDEPOT_LOOKBACK_DAYS`, `HOMEDEPOT_MAX_ORDERS` | Default lookback/max when unset in `config.yaml` (or env-only) |
| `HOMEDEPOT_COOKIE_FILE` | Explicit Home Depot cookie file path (default `~/.homedepot-api/cookies.json`; applies when `providers.homedepot.cookie_file` is empty) |
| `ITEMIZE_OWNERS_FILE` | Override path for household owner mappings (default `~/.itemize/owners.yaml`) |
| `ITEMIZE_DISABLE_KEYCHAIN` | Set to `1` to skip the OS keyring and use the `0600` JSON file credential store (macOS/Linux) |
| `ITEMIZE_CREDENTIALS_FILE` | Override fallback AI credentials file path (default `~/.itemize/credentials.json`) |
| `ITEMIZE_AUTH_DIR` | Override local auth metadata directory (default `~/.itemize/auth`) |
| `ITEMIZE_API_TOKEN` | Static bearer token required on `itemize serve` `/api/*` routes (>= 16 printable characters, no whitespace; overrides `server.api_token`). Required for non-loopback `-host` binds |
| `ITEMIZE_API_ALLOWED_ORIGINS` | Comma-separated CORS origins for `itemize serve` (replaces defaults; overrides `server.allowed_origins`; `-allowed-origins` overrides it). Blank is treated as unset |
| `LOG_LEVEL` | `debug`, `info`, `warn`, or `error` (overrides `config.yaml`) |
| `LOG_FORMAT` | `text` or `json` (overrides `config.yaml`) |
| `NO_COLOR` | Set to any non-empty value to disable ANSI colors in CLI output |
| `ITEMIZE_NO_TELEMETRY` | Set to `1` (or any non-empty value) to disable anonymous telemetry |
| `DO_NOT_TRACK` | Set to `1` to disable anonymous telemetry |
| `ITEMIZE_TELEMETRY_DEV` | Set to `1` to opt local `dev` builds into telemetry (disabled by default on `dev` builds) |
| `ITEMIZE_TELEMETRY_ID_FILE` | Override anonymous install ID file path (default `~/.itemize/telemetry_id`) |

---

## Transaction owners

In multi-person Monarch households, `itemize owners` maps retailer accounts (`walmart`, `homedepot`, `costco:<account>`, `amazon:<account>`, `target:<account>`, or provider-level fallbacks `costco` / `amazon` / `target`) to Monarch household members or `Shared`. Only `MONARCH_COOKIE` is required (no LLM key).

```bash
itemize owners                             # list discovered targets and current owner mappings
itemize owners set                         # interactive menu using live Monarch household members
itemize owners set amazon:wife "Jane"      # assign a specific account directly
itemize owners set costco:partner "Jane"   # assign a named Costco account
itemize owners set costco Shared           # mark Costco transactions as Shared (fallback)
itemize owners clear amazon:wife           # remove a saved mapping
```

Mappings are persisted to `~/.itemize/owners.yaml` (override with `-file <path>` or `ITEMIZE_OWNERS_FILE`).

---

## API server

`itemize serve` exposes the sync service and history store over HTTP. It binds `127.0.0.1:8080` by default. `itemize ui` is a shorthand for `itemize serve -open`:

```bash
itemize ui                       # start on 127.0.0.1:8080 and open the Web UI in your browser
itemize serve                    # loopback only, no token needed
itemize serve -open -port 8085   # open browser once listening on port 8085
```

Browser launch uses the OS default opener directly (no shell) after the TCP listener binds, and is automatically skipped on non-loopback binds, in `CI`, on non-TTY sessions, or on headless Linux without `DISPLAY`/`WAYLAND_DISPLAY`. Launch errors are non-fatal and print the URL to open manually.

**Web UI.** The UI is whatever was in `web/dist` when the binary was compiled. Official release binaries (GoReleaser, including Homebrew) and `make build` build it first (`make web`) and embed it. A plain `go build` in a checkout does not, unless `make web` ran beforehand. `go install github.com/eshaffer321/itemize/cmd/itemize@<version>` compiles the downloaded module, so it never includes the UI. It is served at `/` by the same listener (any extensionless path falls back to `index.html`; `/api/*` is unchanged and unknown `/api` paths still return JSON 404). It loads nothing from other origins (`Content-Security-Policy: default-src 'self'; frame-ancestors 'none'`), and the loopback `Host` guard applies to it. The page itself is public even with `ITEMIZE_API_TOKEN` set; when `/api/*` returns a structured `401 {"code":"unauthorized"}` response, the UI prompts for the bearer token (other `401` responses show the Retry error view), stores it in tab-scoped `sessionStorage` only (never `localStorage`, URLs, or logs; cleared when the tab closes or via **Clear token**), and sends `Authorization: Bearer <token>` on `/api/*` requests. `/api/auth/*`, `/api/connect/*`, and `/api/rules` remain strictly loopback-only even with a valid token. A binary compiled without UI assets shows a "not built" page (HTTP 503) at `/`, and the API keeps working.

Settings resolve as CLI flag > environment variable > `config.yaml` `server:` > built-in default.

**Loopback binds (default).** Every request must carry a loopback `Host` header (`localhost`, `127.0.0.1`, `[::1]`, with an optional port). Anything else, such as `Host: evil.example:8080`, gets `403 {"code":"forbidden"}`. This blocks DNS-rebinding attacks, where a web page points its own hostname at `127.0.0.1` to read local data. `X-Forwarded-Host` is never trusted.

**CORS origins.** Browser UIs are allowed only from listed origins. The defaults are `http://localhost:3000` and `http://localhost:5173`. Setting `-allowed-origins`, `ITEMIZE_API_ALLOWED_ORIGINS`, or `server.allowed_origins` **replaces** the defaults, and `-allowed-origins=""` or `allowed_origins: []` disables cross-origin access entirely. Origins must be `scheme://host[:port]`. Custom desktop and mobile schemes are accepted. `*`, `null`, paths, queries, and userinfo are rejected at startup.

```bash
itemize serve -allowed-origins "tauri://localhost,wails://wails.localhost"   # desktop shells
itemize serve -allowed-origins "http://localhost:5173,https://ui.tailnet.ts.net"
```

**Remote binds (Tailscale/LAN) need a bearer token.** A non-loopback `-host` (for example a Tailscale IP or `0.0.0.0`) refuses to start unless `ITEMIZE_API_TOKEN` (or `server.api_token`) is set. With a token, every `/api/*` request needs `Authorization: Bearer <token>`. Tokens in query strings are never accepted, and `GET /health` stays open. There is no `-token` flag, so the token never shows up in `ps` output. `-allow-insecure-remote` overrides the check and logs a loud warning. TLS is out of scope: put the server behind Tailscale or a reverse proxy.

```bash
export ITEMIZE_API_TOKEN="$(openssl rand -hex 32)"
itemize serve -host 100.101.102.103 -allowed-origins "https://ui.tailnet.ts.net"
# Pass the Authorization header via stdin so the token never appears in process arguments:
printf 'header = "Authorization: Bearer %s"\n' "$ITEMIZE_API_TOKEN" | curl -K - http://100.101.102.103:8080/api/orders
```

A token set on a loopback bind is enforced there too. Browser preflights (`OPTIONS`) succeed without a token, and `401` responses carry CORS headers so a UI can read them. `/api/auth/*`, `/api/connect/*`, and `/api/rules` routes stay strictly loopback-only even with a valid bearer token.

**Timeouts and streaming.** The server sets `ReadHeaderTimeout: 10s` and `IdleTimeout: 60s` with no server-wide read or write timeout. Global middleware applies a 15s body-read deadline (cleared at EOF so it never cancels slow handlers) and a 30s default write deadline across all responses, including early `401`/`403`/`404` rejections. `/api/transactions` extends the write deadline to 60s for slow Monarch queries, and both `GET /api/transactions` and `GET /api/transactions/{id}` require the same `Origin` / `Sec-Fetch-Site` admission as state-changing routes so cross-site web pages cannot query live Monarch transactions. `GET /api/doctor?offline=false`, `GET /api/undo/plan`, `POST /api/undo` (30s timeout), and `POST /api/learn` (60s timeout) extend their per-request write deadlines via `http.ResponseController`, and future streaming (SSE) routes clear the write deadline via `http.ResponseController.SetWriteDeadline(time.Time{})` so they can flush indefinitely.

**Sync endpoints.** Always mounted under `/api/*` by `itemize serve`. Each job resolves Monarch and LLM clients dynamically via a per-job client factory using the shared credential store, so logins, switches, or disconnects through `/api/auth/*` (or CLI `itemize auth`) take effect on the next sync without restarting (unless overridden by higher-precedence environment or `config.yaml` settings). If Monarch or LLM credentials are missing, `POST /api/sync` and `POST /api/sync/all` return `503 {"code":"not_configured"}` and `GET /api/status` reports `subsystems.sync_available: false` until both are configured. `POST` routes require `Content-Type: application/json` (`415` otherwise), cap bodies at 64 KiB (`413` if exceeded), and enforce strict JSON decoding (`DisallowUnknownFields` and trailing-token rejection -> `400`). Live (`dry_run: false`) jobs also acquire the cross-process `procguard` database lock so concurrent CLI/cron runs, `itemize undo`, and overlapping API jobs cannot mutate Monarch or SQLite simultaneously:

- `POST /api/sync` (JSON body `{"provider": "costco", "account": "...", "dry_run": false, "lookback_days": 14, "max_orders": 0, "force": false, "no_cache": false, "verbose": false, "order_id": "..."}`) — starts an asynchronous single-provider sync job (`202 Accepted` with `{job_id, provider, account?, status: "pending"}`). `order_id` is trimmed for non-`walmart` providers, rejected early with `400` on `walmart` (including whitespace-only values), and rejected with `400` when whitespace-only on any provider so it cannot widen into a full sync. Locks the target provider in-process and acquires `procguard` (`"serve:<provider>"` or `"serve:<provider>:<account>"`) when `dry_run: false`, returning `409 {"code":"sync_conflict"}` if locked.
- `POST /api/sync/all` (optional JSON body `{"providers": ["costco", "amazon:wife"], "exclude": ["walmart"], "dry_run": false, "lookback_days": 14, "max_orders": 0, "force": false, "no_cache": false, "fail_fast": false, "verbose": false}`) — discovers enabled/configured targets (reusing `itemize sync` resolution), validates filters and bounds (`lookback_days` `1..365` and `max_orders` `0..1000` when set; omitted/`null` preserves each provider's config default; zero runnable targets -> `400`), atomically locks all deduplicated configured runnable providers in canonical order (rolling back on conflict -> `409 {"code":"sync_conflict"}`) plus one `procguard` lock (`"serve:sync"`) when `dry_run: false`, runs Monarch preflight once, and executes targets sequentially with shared per-provider transaction claims (`202 Accepted` with `{job_id: "all-<nanos>", provider: "all", status: "pending"}`). When `fail_fast: true`, execution stops only after a target returns a target-level error (setup, auth, or fatal fetch/runtime error); `error_count > 0` alone (including per-order errors and partial fetch errors from `FetchResult.PartialErrors`) does not trip `fail_fast`. Returns `503` if target discovery is unconfigured or the server is shutting down.
- `GET /api/sync`, `GET /api/sync/active`, `GET /api/sync/{jobId}`, `POST /api/sync/{jobId}/apply`, and `DELETE /api/sync/{jobId}` — list, poll, apply staged dry-run proposals, or cancel both single-provider and multi-provider jobs uniformly (all jobs share the 30-minute progress-staleness and 2-hour max-duration safeguards). Completed dry-run jobs with actionable orders populate `staged_proposal` (`proposal_hash`, `status`, `applicable_orders`, `staged_at`, `expires_at`, optional `applied_job_id`/`applied_at`; 30-minute TTL). `POST /api/sync/{jobId}/apply` (JSON body `{"proposal_hash": "...", "confirm": true, "save_overrides": true, "overrides": [{"order_id": "...", "item_name": "...", "item_index": 0, "category_id": "...", "category_name": "..."}]}`) validates the hash, TTL, explicit confirmation, overrides, and upfront Layer 1 dedup before launching a live sync job (`202 Accepted` with `{job_id, source_job_id, provider, account?, status, proposal_hash}`) that replays only the staged orders through `Orchestrator` without re-scraping retailers or re-calling the LLM while enforcing `TransactionClaims`, `skipIfAlreadySplit`, drift verification, pre-mutation snapshots (`RequireSnapshot`), and `user`-provenance cache persistence. Rejects unconfirmed or malformed requests with `400`, missing jobs with `404`, and non-staged/expired/stale/already-applied/locked proposals with `409` (`proposal_not_staged`, `proposal_expired`, `proposal_stale`, `proposal_already_applied`, `sync_conflict`). Multi-provider jobs populate optional progress fields (`targets_total`, `targets_completed`, `current_target`) and `multi_result` (`preflight`, aggregate counts, `sources`, `review_threshold`, per-target `targets[]` with `run_id`/`duration_ms`/`ok`/`result`/`error`/`fix_hint`, and `skipped_targets[]`). Monarch preflight failure ends the job as `failed`; partial target failures finish as `completed` with `multi_result.failed_targets > 0`; cancellation ends as `cancelled`.

**Diagnostics, status, provider, and category endpoints.** These read-only routes are always mounted under `/api/*` and return structured JSON errors when optional dependencies are unconfigured rather than `404`:

- `GET /api/status` (`?provider=<name>&days=<0..3650>`, default `days=30`, `0`=all time) — offline SQLite status summary (`last_runs`, `pending_orders`, `provisional_orders`, `failed_orders`, `counts` including `unmatched_open` / `unmatched_stale`, and offline `subsystems`: `storage_ok`, `monarch_configured`, `llm_configured`, `sync_available`). Returns `400` on negative or non-integer `days`.
- `GET /api/doctor` (`?offline=true|false&providers=<csv>&exclude=<csv>&timeout=<duration-or-seconds>`) — runs `itemize doctor` diagnostics in-process (reusing the server's open SQLite repository). Defaults to `offline=true` and `timeout=10s` (clamped `1s..15s`) so routine dashboard loads never trigger live external probes. Online probes (`offline=false`) require the same `Origin` / `Sec-Fetch-Site` admission as state-changing routes so cross-site web pages cannot trigger live probes or OAuth token refreshes. Always returns HTTP `200` (with `healthy: false` when checks fail) so UIs can render diagnostics; returns `400` on invalid filters/timeout and `503` if diagnostics are unconfigured. Secrets and local user home-directory paths are redacted from diagnostic messages.
- `GET /api/providers` — returns configured, disabled, and unconfigured retail targets (`costco`, `walmart`, `amazon`, `target`, `homedepot` in canonical order, including multi-account Costco/Amazon/Target entries, limits, owners, and setup hints with home paths redacted). Returns `503` if discovery/config are unconfigured.
- `GET /api/categories` (`?eligible=true|false&include_disabled=true|false`, both default `false`) — fetches Monarch categories on demand via a lazy Monarch resolver (works without an LLM key and picks up newly connected Monarch credentials without restarting `itemize serve`; requires the same `Origin` / `Sec-Fetch-Site` admission as state-changing routes). Returns `categories` (with `is_disabled` and `eligible` flags), `total_count` (all Monarch categories), `eligible_count`, and `excluded_categories`.

**Unmatched order queue endpoints.** Always mounted under `/api/*` (returning `503` if storage is unavailable). All `POST` routes require `Content-Type: application/json` (`415` otherwise), cap request bodies at 64 KiB (`413` if exceeded), and never trigger live retailer syncs:

- `GET /api/unmatched` (`?stale=true|false&all=true|false&state=open|dismissed|resolved|all&provider=<target>&limit=<1..500>`, default `limit=200`) — lists unmatched orders awaiting Monarch charges alongside `summary` counts (`total`, `open`, `pending`, `stale`, `dismissed`, `resolved`) and structured `suggested_retries` (`provider`, optional `account`, `lookback_days`, `command`). `provider` accepts a single provider or `provider:account` spec (e.g. `walmart`, `amazon:wife`). Returns `400` on invalid `stale`, `all`, `state`, `provider`, `limit`, or combining `stale=true` with a non-open state (`all=true` or `state=dismissed|resolved|all`).
- `POST /api/unmatched/{orderId}/dismiss` (optional JSON body `{"reason": "..."}`) — dismisses an open unmatched order (`200` with `{order_id, reason?, dismissed: true}`). Returns `404` when `orderId` does not exist and `409 {"code":"unmatched_not_open"}` when the order is already dismissed or resolved.
- `POST /api/unmatched/clear` (optional JSON body `{"older_than_days": 5, "provider": "amazon:wife", "reason": "..."}`) — bulk-dismisses open unmatched orders (`200` with `{older_than_days, provider?, reason, dismissed_count}`). Omitted `older_than_days` defaults to `5` (preserving pending orders `<=5` days old), explicit `0` clears all matching open orders, and values outside `0..36500` return `400`. `reason` defaults to `"cleared via API"`.

**Undo and learn endpoints.** Always mounted under `/api/*`. All `POST` routes require `Content-Type: application/json` (`415` otherwise) and cap request bodies at 64 KiB (`413` if exceeded). Operations run synchronously with bounded context timeouts (`30s` undo, `60s` learn) and extended per-request `http.ResponseController` write deadlines:

- `GET /api/undo/snapshots/{orderId}` — offline SQLite inspection of an order's recorded pre-mutation snapshots (`200` with `order_id`, `snapshot_order_id`, optional `related_order_ids`, `provider`, `status`, `revertible`, `has_snapshots`, and `snapshots`). Works without Monarch credentials and transparently resolves Amazon refund-group snapshots stored under `refund_group_id`. Returns `404` when the order does not exist and `503` if storage is unavailable.
- `GET /api/undo/plan` (`?order_id=<id>` OR `?last=true[&provider=<name>]`) — read-only live Monarch rollback preview (no lock; requires the same `Origin` / `Sec-Fetch-Site` admission as state-changing routes). Returns `200` with planned actions and field changes (never exposing internal SDK `UpdateParams`). Returns `400` on invalid options, `404` when no matching order exists, `409` (`order_not_revertible` / `order_already_reverted`) on non-revertible orders, `503` when Monarch is unconfigured, and `502` on Monarch auth or upstream errors.
- `POST /api/undo` (JSON body `{"order_id": "...", "last": false, "provider": "...", "dry_run": false}`) — when `dry_run: true`, previews the rollback without acquiring any lock (`200` with `dry_run: true` and `plan`). When `dry_run: false` (default), acquires both an in-process mutex and the cross-process `procguard` database lock (`"serve:undo"`), returning `409 {"code":"undo_conflict"}` naming the lock holder if another sync or undo is active; otherwise restores Monarch transactions and resets local deduplication state (`200` with `dry_run: false`, `order_id`, `transactions_restored`, `transactions_unsplit`, `local_state_reset`, optional `warnings`, and `plan`).
- `POST /api/learn` (optional JSON body `{"days": 30, "provider": "...", "include_multi_item": false, "dry_run": false}`) — scans recent processed orders against Monarch for manual category corrections and (unless `dry_run: true`) writes learned entries into the item cache while preserving higher-ranked `user` overrides (`200` with `dry_run`, `days`, optional `provider`, `include_multi_item`, `summary`, `proposals`, and `skips`). `days` defaults to `30` (valid `1..365`; `< 0` or `> 365` returns `400`), and non-empty `provider` must be a valid provider name (`costco`, `walmart`, `amazon`, `target`, `homedepot`). Returns `503` when Monarch is unconfigured and `502` on Monarch auth rejections (including mid-scan session expiry) or top-level upstream errors; per-order non-auth lookup errors are reported as sanitized `fetch_failed` skips.

**Category cache endpoints.** Always mounted under `/api/*` (offline SQLite; returns `503` if storage is unavailable). Mutation routes (`PUT /api/cache`, `DELETE /api/cache`, `POST /api/cache/clear`) enforce CORS/CSRF admission, and `PUT /api/cache` / `POST /api/cache/clear` require `Content-Type: application/json` (`415` otherwise) with a bounded 64 KiB body (`413` if exceeded):

- `GET /api/cache` (`?q=<substring>&source=user|learned|llm&needs_review=true|false&limit=<positive int>`, default `200`, values above `1000` are clamped to `1000` and return `200`) — lists cached item-to-category mappings (`200` with `entries` containing `cache_key`, `item_name`, `category_id`, `category_name`, `source`, optional `confidence`, `needs_review`, optional `model`, `hit_count`, `created_at`, `updated_at`, `last_used_at`; plus `count` and optional `query`, `source`, `needs_review`). Evaluates `needs_review` using the configured review threshold (or backend default) and applies `limit` after filtering. Returns `400` on invalid `source`, `needs_review`, `limit`, or malformed query string.
- `PUT /api/cache` (JSON body `{"item_name": "...", "cache_key": "...", "category_id": "...", "category_name": "..."}`) — persists a manual category override with `user` provenance (`confidence: 1.0`, honoring `user > learned > llm` precedence and preserving `hit_count`/`created_at`; `200` with `{entry}`). Derives normalized `cache_key` from `item_name` when omitted, and preserves existing `item_name` when updating by `cache_key` alone. Returns `400` on missing/blank required fields or unknown JSON keys.
- `DELETE /api/cache` (`?key=<exact_cache_key>` OR `?pattern=<substring>` — strictly mutually exclusive) — `key` performs an exact `WHERE cache_key = ?` delete (safe for `/` and SQL `%`/`_` characters; returns `200` with `{deleted: 1, key}` or `404` if absent). `pattern` performs a case-insensitive literal substring delete (`200` with `{deleted: N, pattern}`). Missing, combined, repeated, blank, or malformed parameters return `400`.
- `POST /api/cache/clear` (optional `{}` JSON body) — removes all cached entries (`200` with `{cleared: N}`).
- `GET /api/cache/suggest-rules` (`?min_hits=<int >= 1>&limit=<positive int>`, defaults `min_hits=2`, `limit=25`, `limit` values above `200` are clamped to `200` and return `200`) — read-only deterministic rule suggestions derived from confirmed (`user`/`learned`) cache entries while skipping items already covered by `categorizer.rules` (`200` with `suggestions`, `count`, `min_hits`, `limit`). Returns `400` on non-integer or `< 1` `min_hits`/`limit` or malformed query string.

**Categorization rules endpoints.** Always mounted under `/api/rules` by `itemize serve`, protected by the same strict loopback-only bind, loopback client `RemoteAddr`, loopback `Host`, `Origin` / `Sec-Fetch-Site` (all non-`OPTIONS` methods), and `Referer` fallback (unsafe methods) guards as `/api/auth/*` (`403` otherwise, after `401` if a configured bearer token is invalid). Edits target the active `config.yaml` loaded at startup (or create `~/.itemize/config.yaml` at mode `0600` on env-only setups, never `./config.yaml` in cwd and never a client-supplied path), preserve YAML comments and `${ENV}` placeholders via `yaml.Node` AST mutation under a cross-process advisory file lock, validate the encoded YAML with env-expanded decoding and rule compilation before atomic rename, and immediately refresh the live in-memory immutable snapshot across `GET /api/cache/suggest-rules`, `POST /api/sync`, `POST /api/sync/all`, `GET /api/doctor`, `GET /api/status`, and `POST /api/learn` without restarting `itemize serve`. Host filesystem paths are omitted from responses, and `serve_api` telemetry records `"rules"` as the route group:

- `GET /api/rules` — returns active categorization rules in 1-based evaluation order (`200` with `rules: [{index, match_type: "exact"|"contains"|"regex", pattern, provider?, category}]`, `counts: {total, exact, contains, regex}`, `valid`, and optional sanitized `error` if existing rules fail compilation — never `500` on user config syntax errors). Returns `503` if the rules service is unconfigured.
- `POST /api/rules` (JSON body `{"exact"?: "...", "contains"?: "...", "provider"?: "...", "category": "..."}`) — requires `Content-Type: application/json` (`415`), caps bodies at 64 KiB (`413`), and enforces strict JSON decoding (`DisallowUnknownFields` -> `400`). Validates that exactly one of `exact` or `contains` is non-empty, `category` is non-empty, fields contain no control/newline characters or `$VAR`/`${VAR}` env-var placeholders, optional `provider` is a valid retailer (`costco`, `walmart`, `amazon`, `target`, `homedepot`), and the rule compiles cleanly (`400` otherwise). Rejects normalized case-insensitive `(match_type, pattern, provider)` duplicates with `409 {"code":"conflict"}` without modifying disk (refreshing the in-memory snapshot if `config.yaml` was edited externally), rejects malformed/invalid existing `config.yaml` files, YAML merge-key (`<<`) rule structures, or non-list `categorizer.rules` nodes with `422 {"code":"validation_error"}` (sanitized message, file untouched), and appends valid rules atomically (`201 Created` with `{rule, counts}`).

**Orders endpoints.** `GET /api/orders` supports `?provider=`, `?status=`, `?search=`, `?days_back=`, `?run_id=<positive int>`, `?needs_review=true|false`, `?limit=`, `?offset=`, `?order_by=`, and `?order_desc=`. Passing `run_id` queries historical `processing_attempts` deduplicated to the latest attempt per `order_id` within that run; `needs_review` evaluates low-confidence/unassigned item provenance against the configured review threshold. Returns `400` on invalid `run_id` or `needs_review`.

**Household owners endpoints.** Always mounted under `/api/*` (edits strictly persist to `~/.itemize/owners.yaml` or `ITEMIZE_OWNERS_FILE`, never `config.yaml`, and never accept client-supplied YAML file paths). `PUT`/`DELETE` mutations refresh the thread-safe in-memory `owners.Service` overlay immediately so subsequent `POST /api/sync`, `POST /api/sync/all`, `GET /api/providers`, and `GET /api/doctor` requests see updated owners without restarting `itemize serve`, and are rejected with `403 Forbidden` whenever the server is bound to a non-loopback host (`!IsLoopbackHost(host)`):

- `GET /api/owners` — fetches live Monarch household members alongside discovered/configured targets and their resolved ownership status (`200` with `household: {id, name, members: [{id, name, display_name, email, label, config_value}], shared_value: "Shared"}` and `mappings: [{provider, account?, target, display_name, configured_owner?, resolved_label?, resolved_user_id?, is_shared, status, error?}]`). Requires the same `Origin` / `Sec-Fetch-Site` admission as state-changing routes. Returns `503` when Monarch or the owners service is unconfigured, and `502` (`monarch_auth_failed` / `bad_gateway`) on Monarch errors.
- `PUT /api/owners/{target}` (JSON body `{"owner": "..."}`, e.g. `PUT /api/owners/amazon:wife`, `PUT /api/owners/costco:partner`, or `PUT /api/owners/costco`) — requires `Content-Type: application/json` (`415`), caps bodies at 64 KiB (`413`), rejects non-loopback server binds (`403`), validates `{target}` (`walmart`, `homedepot`, `costco:<account>`, `amazon:<account>`, `target:<account>`, or provider fallbacks `costco` / `amazon` / `target`), resolves `owner` against the live Monarch household (or `"Shared"` offline without Monarch), and saves the canonical value to `owners.yaml` (`200` with `{target, provider, account?, configured_owner, resolved_label, resolved_user_id?, is_shared}`). Returns `400` on invalid target or empty/unknown/ambiguous owner, `503` if Monarch is unconfigured for a non-`Shared` owner, and `502` on Monarch errors.
- `DELETE /api/owners/{target}` — rejects non-loopback server binds (`403`) and clears the target entry from `owners.yaml` offline without Monarch (`200` with `{target, provider, account?, cleared: true, effective_owner?}`, reporting `effective_owner` if `config.yaml` still provides a base fallback). Returns `400` on invalid target.

**AI auth and local discovery endpoints.** Always mounted under `/api/auth/*` by `itemize serve` (independent of Monarch or LLM setup), strictly restricted to loopback server binds, loopback client peer addresses (`RemoteAddr`), and loopback `Host` headers (`403` otherwise, even with a valid `ITEMIZE_API_TOKEN`). All non-`OPTIONS` methods (including `GET` and `HEAD`) enforce the same `Origin` / `Sec-Fetch-Site` admission as state-changing routes (pinned strictly to `allowed_origins` and the single canonical bound origin, never auto-trusting unbound loopback aliases), and unsafe methods (`POST`/`PUT`/`DELETE`) also reject mismatched/malformed `Referer` headers when `Origin` is absent. `POST` and `PUT` routes require `Content-Type: application/json` (`415`), cap bodies at 64 KiB (`413`), and enforce strict JSON decoding (`400`). Secrets, raw tokens, API keys, `MONARCH_COOKIE`, `code_verifier`, standalone `state`, and host `store_path` are never returned in DTOs or logged in `slog`. `serve_api` telemetry records `"auth"` as the route group without capturing provider names or flow IDs. Shutting down `itemize serve` immediately cancels all pending OAuth flows and closes their ephemeral `127.0.0.1` callback listeners:

- `GET /api/auth/status` — returns `{storage, active_provider?, registered_providers, credentials, effective_backend}` where `storage` is `"keyring" | "file" | "unsupported"`, `credentials` is a non-nil redacted list (excluding non-AI entries such as Monarch), and `effective_backend` reports `{provider?, model?, endpoint?, configured, precedence_source, fix_hint?, warnings?, error?}` with an origin-only `endpoint` (stripping any URL path, matching `itemize auth status`) and `precedence_source` in `"env" | "config" | "auth_store" | "none"`.
- `POST /api/auth/api-key` (JSON body `{"provider": "openai"|"anthropic"|"gemini"|"openrouter", "api_key": "...", "model"?: "..."}`) — validates a cloud AI API key live via a bounded zero-token health check (15s timeout; `400` on unsupported/non-AI provider or blank/control-char `api_key`/`model`, `409` if an OAuth flow for that provider is currently committing, `422 {"code":"validation_error"}` with a sanitized message and fix hint on invalid key / auth rejection, `502 {"code":"bad_gateway"}` on upstream connectivity failure), cancels any pending OAuth flow for that provider, atomically saves and activates a `api_key` record in the credential store without modifying env or `config.yaml`, and returns `200` with `{credential, effective_backend, shadow_warning?}` (surfacing any env/`config.yaml` shadow warning inline and any keyring fallback-file cleanup warning in `effective_backend.warnings`).
- `PUT /api/auth/active` (JSON body `{"provider": "<stored AI provider>", "model"?: "..."}`) — atomically switches the active stored AI provider (and optionally updates its default model: omitted `model` preserves the stored model, non-empty `model` updates it, and empty `""` resets non-local providers to their provider default while `ollama`/`lmstudio` reject clearing to `""`) under the credential store lock without re-authenticating or clobbering concurrent token refreshes. Returns `400` on empty/non-AI/unsupported provider, control-char `model`, or empty `model` on `ollama`/`lmstudio`; `404` if no saved credential exists for `provider`; `409` if an auth flow for `provider` is committing; `422 {"code":"validation_error"}` if a non-local credential has no secret or is expired (`re-authenticate first`); and `200` with `{active_provider, credential, effective_backend, shadow_warning?}`.
- `POST /api/auth/{provider}/start` (optional JSON body `{"open_browser": false, "model": "..."}`) — starts an OAuth PKCE loopback flow for a registered provider (`chatgpt` or `openrouter`; `400` otherwise), returning `202 Accepted` with `{flow_id, provider, status: "pending", auth_url, redirect_uri, expires_at, browser_opened}`. Automatically cancels any prior pending flow for the same provider and enforces a global cap of 4 concurrent pending flows (`429 {"code":"too_many_requests"}`). Uses a server-scoped 5-minute flow timeout (not the HTTP request context) so the callback listener stays alive after `202` is sent; `open_browser` defaults to `false` and failures are non-fatal (`browser_opened: false`).
- `GET /api/auth/flows/{flowId}` — polls flow status (`200` or `404`), returning `{flow_id, provider, status, auth_url?, redirect_uri?, expires_at?, credential?, error?}` where `status` is `"pending"` (including while committing, with `auth_url`/`redirect_uri` cleared), `"completed"` (with redacted `credential`), `"failed"` (with sanitized `error`), `"cancelled"`, or `"expired"`.
- `DELETE /api/auth/flows/{flowId}` — cancels a pending flow and closes its loopback listener (`200` with `{flow_id, status: "cancelled", message}`); returns `404` if unknown and `409 {"code":"conflict"}` if already committing or terminal.
- `DELETE /api/auth/{provider}` — first rejects with `409 {"code":"conflict"}` if a matching OAuth flow is currently committing and cancels any pending flow for the provider (even before a credential has been saved), then removes stored credentials for a reserved AI provider (`chatgpt`, `openrouter`, `ollama`, `lmstudio`, `openai`, `anthropic`, `gemini`; `400` otherwise, `404` if no credential is stored), preserving `~/.itemize/auth/chatgpt-host.json`.
- `GET /api/auth/local/discover` — runs parallel loopback discovery against Ollama (`:11434`) and LM Studio (`:1234`), returning `200` with `{servers: [{kind, name, base_url, reachable, models, recommended_model?, error?}]}` (filtering out models explicitly advertised as non-completion when capabilities are reported).
- `POST /api/auth/local/select` (JSON body `{"provider": "ollama"|"lmstudio", "base_url": "...", "model": "..."}`) — validates a loopback OpenAI-compatible `base_url` (e.g. `http://localhost:11434/v1` for Ollama or `http://localhost:1234/v1` for LM Studio) and non-empty `model` (`400`), probes both the server's native model list and `<base_url>/models` (`422 {"code":"local_server_unreachable"}`, `422 {"code":"model_not_found"}`, or `422 {"code":"validation_error"}` for known non-completion models, checking Ollama `/api/show` per model whenever that model's capabilities are omitted), atomically saves and activates a `local` record in the credential store without modifying env/config, and returns `200` with `{credential, effective_backend}` (showing `precedence_source: "env"` or `"config"` if shadowed). At runtime, loopback Ollama/LM Studio clients also refuse HTTP redirects and pin dialing to loopback addresses.

**Guided browser/paste connect endpoints.** Always mounted under `/api/connect/*` by `itemize serve`, protected by the same strict loopback-only bind, loopback client `RemoteAddr`, loopback `Host`, `Origin` / `Sec-Fetch-Site` (all non-`OPTIONS` methods), and `Referer` fallback (unsafe methods) guards as `/api/auth/*` (`403` otherwise, even with a valid `ITEMIZE_API_TOKEN`). `POST` routes require `Content-Type: application/json` (`415`), cap bodies at 64 KiB (`413`), and enforce strict JSON decoding (`DisallowUnknownFields` -> `400`). CLI-only fields (`browser_path`, `profile_dir`, `cookie_file`, `headless`, `skip_validation`) are rejected with `400`, and host paths (`storage_location`, `profile_dir`, `cookie_file`, `path`) are stripped from responses. `serve_api` telemetry records `"connect"` as the route group without target names or flow IDs. Shutting down `itemize serve` cancels active non-committing connect flows and waits for any in-progress credential commit to finish. Because `/api/transactions` resolves Monarch lazily (alongside `/api/categories`, `/api/undo/*`, `/api/learn`, and `/api/owners`), connecting Monarch via `/api/connect/monarch/start` takes effect immediately with no server restart:

- `GET /api/connect/targets` — returns `{targets: [{name, display_name, supports_accounts, supports_paste, status?: {connected, accounts?, source?, expires_at?}}]}`.
- `POST /api/connect/{target}/start` (optional JSON body `{"account": "...", "paste": "..."}`) — starts a guided browser or paste flow (`202 Accepted` with `{flow_id, target, account?, state, message?, expires_at?, connection?, error?}`). Returns `400` on unknown target, unsupported paste/account, missing/invalid account, blank/whitespace `paste`, or CLI-only fields; `409` if a flow for that `(target, account)` is already committing, still stopping, or was cancelled before starting; `429 {"code":"too_many_requests"}` if 4 concurrent flows are already active; and `503` during shutdown.
- `GET /api/connect/flows/{flowId}` — polls flow state (`starting`, `waiting_for_login`, `validating`, `committing`, `completed`, `failed`, `canceled`, `expired`) with redacted connection details (`200` or `404`).
- `DELETE /api/connect/flows/{flowId}` — cancels an active non-committing flow (`200` with `{flow_id, state: "canceled", message}`, `404` if unknown, `409` if committing or terminal).
- `DELETE /api/connect/{target}` (optional `?account=<name>`) — disconnects saved credentials (`200` with `{target, account?, message}` omitting `storage_location`, `400` on invalid target/account/query, `404` if not connected, `409` if a flow for that target is committing or another process holds its credential lock).

**Upstream vs. local error status codes:**
- `401 {"code":"unauthorized"}` — reserved for local API bearer-token (`ITEMIZE_API_TOKEN`) failures.
- `409 {"code":"conflict"}` — `DELETE /api/auth/flows/{flowId}` targeted a committing or terminal flow, `DELETE /api/auth/{provider}`, `POST /api/auth/api-key`, or `PUT /api/auth/active` ran while a flow for that provider was committing, `POST /api/auth/{provider}/start` was cancelled before registration (e.g. by a concurrent disconnect), or `POST /api/rules` attempted to add a duplicate `(match_type, pattern, provider)` rule.
- `409 {"code":"sync_conflict"}` — `POST /api/sync` or `POST /api/sync/all` could not acquire the required provider mutex(es) or live `procguard` database lock.
- `409 {"code":"unmatched_not_open"}` — attempted to dismiss an unmatched order that is already dismissed or resolved.
- `409 {"code":"undo_conflict"}` — live `POST /api/undo` could not acquire the exclusive database lock because another sync or undo operation is running.
- `409 {"code":"order_not_revertible"}` / `409 {"code":"order_already_reverted"}` — target order cannot be undone (e.g. dry-run, failed, pending, or already reverted).
- `422 {"code":"local_server_unreachable"}` / `422 {"code":"model_not_found"}` / `422 {"code":"validation_error"}` — `POST /api/auth/local/select` could not reach the loopback Ollama/LM Studio server (or its OpenAI-compatible `<base_url>/models` endpoint), did not find the requested model, or rejected a known non-completion model; `POST /api/auth/api-key` failed live API-key verification; `PUT /api/auth/active` targeted an expired or secretless stored credential; or `POST /api/rules` encountered malformed YAML or invalid `categorizer.rules` structure on disk.
- `429 {"code":"too_many_requests"}` — `POST /api/auth/{provider}/start` exceeded the global cap of 4 concurrent pending OAuth flows.
- `502 {"code":"monarch_auth_failed"}` — Monarch rejected an expired or invalid session cookie (intentionally `502` instead of `401` so UI interceptors prompt Monarch reconnect rather than logging out of the local API).
- `502 {"code":"bad_gateway"}` — other upstream Monarch request failures or upstream connectivity failures during `POST /api/auth/api-key` verification (sanitized message).
- `503 {"code":"not_configured"}` — `POST /api/sync` or `POST /api/sync/all` was called before both Monarch and LLM credentials were configured.
- `503 {"code":"service_unavailable"}` — required subsystem (such as Monarch credentials or provider discovery) is not yet configured.

---

## Telemetry

On tagged release builds, `itemize` splits telemetry cleanly into two channels:

- **PostHog (anonymous usage & DAU):** Tracks feature/provider adoption and daily active installs using a random UUIDv4 generated once and stored at `~/.itemize/telemetry_id` (`0600`). Events are processed anonymously (`$process_person_profile: false`) with raw client IPs discarded server-side while keeping coarse country-level GeoIP.
- **Sentry (unexpected errors only):** Receives redacted exceptions strictly when `error_kind == "unexpected"` (expected user-side `monarch_auth`, `provider_auth`, `provider_blocked`, `config`, and `canceled` failures are never sent to Sentry). Before transmission, `BeforeSend` drops any event not explicitly emitted by `itemize` (blocking direct library captures such as `monarch-go` GraphQL contexts) and strips hostnames (`server_name`), IP capture (`SendDefaultPII: false`), request bodies, breadcrumb `Data` (preserving breadcrumb messages), `graphql` context, stacktrace home-directory and absolute path prefixes, emails, HTTP auth headers, order IDs, quoted user values, and token/cookie substrings.

Local `dev` builds disable telemetry by default (set `ITEMIZE_TELEMETRY_DEV=1` to opt in while testing).

**Sent to PostHog (usage):**
- Random anonymous install ID (`~/.itemize/telemetry_id`, never derived from user/machine/account info), release version, build environment, OS, architecture, and coarse GeoIP country (raw IPs discarded in PostHog project settings)
- Commands run (`init` with allowlisted `provider` and `outcome` tags only — never Sentry errors; `sync`; single-provider sync; `serve`; first `/api/*` route group per server process via `serve_api` using the fixed allowlist including `auth` and `connect`; online `doctor` with `-json` and `ok`/`warn`/`failed`/`skipped` counts; and `learn` with `-dry-run`/`-yes`/`-include-multi-item` and allowlisted provider filter)
- Provider (`walmart`, `costco`, `amazon`, `target`, `homedepot`), invocation mode (`sync` vs `single`), and LLM backend (`openai` / `openai-decisions` / `chatgpt` / `openrouter` / `anthropic` / `gemini` / `claude-cli` / `agy-cli` / `ollama` / `lmstudio`)
- Sync feature/config flags: `dry_run`, `force`, `interactive`, `review_low`, `quit`, `cache_enabled`, `has_rules`, `has_sync_tag`, `has_owner`, and numeric `lookback_days` / `max_orders`
- Outcome and categorization-source counts: `processed`, `pending`, `skipped`, `refunds_processed`, `refunds_skipped`, `errors`, `source_llm`, `source_cache`, `source_rules`, `source_user`, `source_low_confidence`
- Low-cardinality `command_error` counts (`provider`, `stage`, `error_kind` only — never error message text)

**Sent to Sentry (unexpected errors only):**
- Random anonymous install ID (for `Users Impacted` counts only), release version, environment, OS/Go runtime version, provider, stage, and scrubbed unexpected exception/stacktrace

**Never sent:**
- `MONARCH_COOKIE`, `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `GEMINI_API_KEY`, `OPENROUTER_API_KEY`, or retailer tokens/cookies
- Machine hostnames (`server_name`), email addresses, or Costco login credentials
- Account names, owner names, tag names, rule patterns, item names, categories, or local/cookie file paths
- Order IDs, transaction IDs, GraphQL query variables, HTTP request payloads, or dollar amounts
- Offline/local utility and credential commands (`auth`, `connect`, `disconnect`, `doctor -offline`, `cache`, `owners`, `undo`, `amazon setup`, `target set-session`, `target refresh`, `-h`/`version`) never send telemetry

**Opt out:**

```bash
export ITEMIZE_NO_TELEMETRY=1
# or
export DO_NOT_TRACK=1
```
