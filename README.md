# Itemize

CLI tool that syncs purchases from Walmart, Costco, Amazon, and Target with Monarch. Automatically splits transactions by category using AI.

## What it does

1. Fetches orders from retailers with item details
2. Matches them to transactions in Monarch
3. Categorizes items using an LLM (OpenAI or Anthropic Claude)
4. Splits the transaction by category with proportional tax

**Example**: A $150 Walmart transaction becomes:
- $104.57 Groceries (milk, bread, eggs...)
- $28.42 Household (paper towels, cleaning supplies)
- $17.32 Personal Care (shampoo, toothpaste)

## Setup

### Prerequisites

- Go 1.24+
- Monarch account
- An LLM API key — OpenAI or Anthropic (Claude)
- Retailer account(s)

### Install

```bash
go install github.com/eshaffer321/itemize/cmd/itemize@latest
```

Prebuilt binaries for macOS (amd64/arm64) and Linux (amd64/arm64) are also published on the
[GitHub Releases page](https://github.com/eshaffer321/itemize/releases) whenever a version tag
(`vX.Y.Z`) is pushed. Download the archive for your platform and extract the `itemize` binary.

Run `itemize -version` (or `itemize version`) at any time to confirm exactly which build you're
running — useful for checking whether a locally built binary is stale.

#### Build from source

For contributors, or to build against an unreleased commit:

```bash
git clone https://github.com/eshaffer321/itemize
cd itemize
go build -o itemize ./cmd/itemize/
```

#### Contributor checks

Install local tools and hooks before committing:

```bash
make install-tools
make install-hooks
```

The pre-commit hook runs formatting checks, `golangci-lint`, `go vet`, and `go test ./...`. CI runs the same `make check-fmt` and `make lint` targets, and the golangci-lint version is pinned once in the `Makefile` (`GOLANGCI_LINT_VERSION`).
To bypass once in an emergency, run `ITEMIZE_SKIP_PRECOMMIT=1 git commit ...`.

### Configure

Set environment variables:
```bash
# Required — Monarch no longer accepts the old MONARCH_TOKEN bearer token. Log in at
# app.monarch.com, open DevTools → Network, find a request to api.monarch.com/graphql,
# and copy its full Cookie request header ("sessionid=...; csrftoken=...").
export MONARCH_COOKIE="sessionid=...; csrftoken=..."

# Pick one LLM backend:
export OPENAI_API_KEY="your_openai_key"
# or
export ANTHROPIC_API_KEY="your_anthropic_key"
```

Or create `config.yaml`:
```yaml
monarch:
  cookie: "${MONARCH_COOKIE}"
  sync_tag: ""                  # optional Monarch tag applied to synced transactions (e.g. "itemized" or MONARCH_SYNC_TAG)
  sync_tag_color: "#4A90D9"     # hex color used if sync_tag needs to be created (or MONARCH_SYNC_TAG_COLOR)
  review_low_confidence: true   # mark transactions NeedsReview=true when any LLM item has confidence < 0.75 (or MONARCH_REVIEW_LOW_CONFIDENCE)

openai:
  api_key: "${OPENAI_API_KEY}"
  model: "gpt-6-luna"

anthropic:
  api_key: "${ANTHROPIC_API_KEY}"
  model: "claude-haiku-4-5"

# Optional: categorizer settings, deterministic rules, and prompt hints.
categorizer:
  provider: ""          # "openai" | "anthropic" | "" (auto-detect)
  cache_enabled: true   # persists item -> category mappings in SQLite
  exclude_categories:
    - "[TEMP] Amazon"
  prompt_hints:
    - "Put protein powder and supplements in Health & Wellness, not Groceries."
  rules:
    - contains: "dog food"
      category: "Pets"
    - exact: "KS BATH TISSUE"
      provider: "costco"  # optional retailer filter
      category: "Home & Garden"
    - regex: "(?i)cat litter"
      category: "Pets"

storage:
  database_path: "monarch_sync.db"
```

#### Choosing an LLM backend

itemize picks the LLM backend based on which API key is configured:

- Only `OPENAI_API_KEY` set → OpenAI is used.
- Only `ANTHROPIC_API_KEY` (or `CLAUDE_API_KEY`) set → Claude is used.
- Both set → defaults to OpenAI; set `CATEGORIZER_PROVIDER=anthropic` to force Claude.

Override the model with `OPENAI_MODEL` or `ANTHROPIC_MODEL` per run.

## Usage

```bash
# Check Monarch, LLM, rules, SQLite, and every configured/saved provider login
./itemize doctor
./itemize doctor -offline

# Sync all enabled & configured providers and saved accounts at once
./itemize sync -dry-run
./itemize sync -days 14
./itemize sync -providers costco,amazon:wife -dry-run

# Or sync a single provider
./itemize walmart -dry-run -days 14
./itemize costco -dry-run -days 7
./itemize amazon -dry-run -days 7
./itemize target -dry-run -days 14
```

### Flags

| Flag | Default | Description |
|------|---------|-------------|
| `-dry-run` | false | Preview without applying changes |
| `-days` | 14 | Days to look back for orders (`itemize sync` uses per-provider config unless `-days` is passed) |
| `-max` | 0 | Max orders to process (0 = all) |
| `-verbose` | false | Show detailed logs |
| `-force` | false | Reprocess already-processed orders |
| `-no-cache` | false | Bypass persistent item categorization cache for this run |
| `-interactive` | false | Review each categorization interactively (`[a]pprove / [e]dit / [s]kip / [q]uit`) |
| `-review-low` | false | Like `-interactive`, but only prompt when an LLM item is below 0.75 confidence |
| `-providers` | all | Filter targets on `itemize sync` / `itemize doctor` (e.g. `costco,amazon:wife`) |
| `-exclude` | none | Skip targets on `itemize sync` / `itemize doctor` (e.g. `walmart,amazon:old`) |
| `-fail-fast` | false | Stop `itemize sync` on the first target error |

### Diagnostics (`itemize doctor`)

Run `itemize doctor` to verify SQLite storage, your `MONARCH_COOKIE`, LLM API key (zero-token `/v1/models` check), `categorizer.rules` syntax and Monarch category names, and every configured/discovered retailer session in parallel:

```bash
./itemize doctor                                  # live check across all configured targets
./itemize doctor -offline                         # local files, SQLite, config, and token TTLs only
./itemize doctor -providers monarch,target:default
./itemize doctor -json                            # machine-readable JSON report on stdout
```

> **Note:** `itemize doctor` is strictly read-only for Target sessions — it never rotates Target's refresh token or waits on expiring access tokens. If a Target access token has expired, `doctor` reports a warning and suggests `itemize target refresh -account <name>`.

### Categorization Cache

Itemize persists LLM item→category decisions in `monarch_sync.db` so recurring items skip repeat LLM calls. User `categorizer.rules` in `config.yaml` always take precedence over the cache and LLM.

```bash
./itemize cache list                 # show cached item -> category mappings
./itemize cache list milk            # filter cached items
./itemize cache delete "dog food"    # remove matching cached items
./itemize cache clear                # wipe all cached items
```

#### Interactive review during sync

Pass `-interactive` (or `-review-low` to pause only on low-confidence LLM guesses) to inspect, edit, skip, or quit orders inline before Monarch is updated. Overrides can be saved to `monarch_sync.db` (`source = "user"`):

```bash
./itemize costco -interactive -days 7
./itemize walmart -review-low -days 14
./itemize amazon -dry-run -interactive   # preview & optionally save cache overrides without Monarch writes
```

#### Learning from your Monarch corrections

If you recategorize an itemize-written transaction in Monarch, `itemize learn` saves the fix to the cache (source `learned`) so future orders of the same item use it. It needs only `MONARCH_COOKIE` (no LLM key).

```bash
./itemize learn -dry-run             # preview, writes nothing
./itemize learn -days 14 -provider walmart
./itemize learn -yes                 # apply without the y/N prompt (required when stdin is not a terminal)
```

Flags: `-days` (30), `-dry-run`, `-provider`, `-yes`, `-include-multi-item`. See [docs/categorization-feedback.md](docs/categorization-feedback.md).

## Provider Setup

### Walmart
Requires cookies in `~/.walmart-api/cookies.json`. See [walmart-client-go](https://github.com/eshaffer321/walmart-client-go).

### Costco
Uses credentials saved by [costco-go](https://github.com/eshaffer321/costco-go).

### Amazon
Set up an account with Itemize's guided login command:

```bash
./itemize amazon setup -account erick
```

Itemize creates a persistent browser profile under `~/.itemize/amazon/`, opens Chromium, and waits
for you to sign into Amazon. After setup, verify the account with a small dry run:

```bash
./itemize amazon -account erick -dry-run -days 14 -max 1
```

Itemize uses [amazon-go](https://github.com/eshaffer321/amazon-go) as a library. The login flow uses
Playwright to open Chromium. If Playwright is not already installed globally or in this repo,
install it once:

```bash
npm install playwright
```

If Playwright lives elsewhere, add `-playwright-root <dir>` to `amazon setup`, where `<dir>`
contains `node_modules/playwright`. The lower-level `-import-browser-profile` flag remains
available for importing a specific existing Chromium/Playwright profile.

#### Multiple Amazon accounts

If you sync more than one Amazon account, use `-account` to pick a cookie account per run instead of
setting `AMAZON_ACCOUNT_NAME` (useful for one-off manual runs where you don't want to remember
an env var, or for cron jobs where the account name should be visible right in the crontab line):

```bash
./itemize amazon -list-accounts        # see saved amazon-go cookie accounts
./itemize amazon -account amazon-wife  # sync a specific account
./itemize amazon amazon-wife           # shorthand for the same account
```

`AMAZON_ACCOUNT_NAME` still works and is used as the default when `-account` is omitted — cron
jobs relying on the env var need no changes.

### Target
Reads in-store receipts linked to your Target Circle account and online orders, through the JSON
APIs target.com's own order pages use ([target-go](https://github.com/daslicious/target-go); its
[PROTOCOL.md](https://github.com/daslicious/target-go/blob/main/PROTOCOL.md) documents them).
Target has no API login, so you save a browser login once and Itemize renews it before every run:

1. In Chrome, open an **Incognito window** and sign in at target.com. Target replaces the refresh
   token on every renewal, so the login must not stay in use in a browser that would renew it too.
2. Open target.com/orders, then DevTools → Network, filter `history`, and reload.
3. Right-click the `history` request marked `{}` (not the preflight) → Copy → **Copy as cURL (bash)**.
4. Save it; Itemize replays the request and saves it only if Target accepts it:

   ```bash
   pbpaste | ./itemize target set-session -account default    # or: xclip -o -selection clipboard | ...
   ```

5. Close the Incognito window **without signing out** (signing out ends the login).

Logins are saved to `~/.itemize/target/session-<account>.json` (`ITEMIZE_TARGET_DIR` to change).
Each run renews the 24-hour access token with a refresh token that lasts 180 days. Use
`-account` for more than one login; receipts on a shared Target Circle account show up in each
and are synced once.

```bash
./itemize target orders -account default -days 30   # orders as Itemize reads them (JSON), no Monarch
./itemize target refresh -account default           # renew the login now
```

An online order shipped in parts is charged once per shipment; each charge is matched and split on
its own, as `<order>`, `<order>-2`, …  Gift cards, manufacturer coupons and the reusable-bag
discount are left out of the amount to match. An expired login fails with
`target auth check failed`; Target's bot protection with `target blocked the request` (wait an hour
or more). Requests are paced 3-5 seconds apart.

## Troubleshooting

**"No matching transaction found"**
- Transaction hasn't posted to Monarch yet (wait 1–3 days)
- Amount differs by more than $0.01
- Date differs by more than 5 days

**"Order already processed"**
- Use `-force` to reprocess

**OpenAI errors**
- Check `OPENAI_API_KEY` is set and has credits

## Telemetry

itemize collects anonymous usage data to help understand how the tool is being used and what errors occur in the wild. No personal information or credentials are ever sent.

**What is collected:**
- Which provider was run (`walmart`, `costco`, `amazon`, `target`)
- Sync flags used (`dry-run`, `lookback_days`, `force`, etc. — flag names only, no values that could contain secrets)
- Outcome counts (processed, skipped, errors)
- Error type and message when a sync fails
- OS and Go version (added automatically by the Sentry SDK)

**What is never collected:**
- API tokens, keys, or cookies (`MONARCH_COOKIE`, `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, etc.)
- Costco email or password
- Amazon account names or cookie file paths
- Order IDs, transaction IDs, or any financial data

**Opt out:**
```bash
export ITEMIZE_NO_TELEMETRY=1
# or the standard
export DO_NOT_TRACK=1
```

## Development

```bash
# Run tests
go test ./...

# With coverage
go test ./... -cover
```

See [CLAUDE.md](CLAUDE.md) for architecture details and development guide.

## License

MIT
