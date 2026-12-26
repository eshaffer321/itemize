# itemize

[![CI](https://github.com/eshaffer321/itemize/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/eshaffer321/itemize/actions/workflows/ci.yml)
[![codecov](https://codecov.io/gh/eshaffer321/itemize/branch/main/graph/badge.svg)](https://codecov.io/gh/eshaffer321/itemize)
[![Release](https://img.shields.io/github/v/release/eshaffer321/itemize)](https://github.com/eshaffer321/itemize/releases)
[![Go Version](https://img.shields.io/github/go-mod/go-version/eshaffer321/itemize)](https://github.com/eshaffer321/itemize/blob/main/go.mod)
[![License: MIT](https://img.shields.io/github/license/eshaffer321/itemize)](LICENSE)

`itemize` is a local CLI tool that fetches **Walmart, Costco, Amazon, Target, and Home Depot** orders, categorizes line items into your [Monarch](https://www.monarch.com) (formerly Monarch Money) budget categories using local rules, a SQLite cache, and OpenAI or Anthropic Claude, and splits matching transactions with proportional tax. Unlike Monarch's Retail Sync browser extension (which covers Amazon and Target inside an open browser), `itemize` runs from a terminal or cron job across all five retailers, including Costco warehouse and Target Circle in-store receipts.

```text
$ itemize costco -dry-run
itemize: Costco (DRY-RUN) · 14d lookback
Fetched 2 orders · 38/41 Monarch categories eligible

2026-11-28 · Order 21104839201948372610492 ($150.31) → matched -$150.31
  Groceries                   -$104.57  (4 items: 1 llm, 3 cache)
    - Kirkland Organic Eggs (x2) $15.98 [cache]
    - Kerrygold Butter $14.49 [cache]
    - Wild Sockeye Salmon $38.27 [cache]
    - Prime NY Strip Steak $28.99 [llm]
  Household                    -$28.42  (1 item: 1 rule)
    - KS Bath Tissue $26.56 [rule]
  Pets                         -$17.32  (1 item: 1 cache)
    - Kirkland Dental Chews $16.19 [cache]
```

## Supported retailers

| Retailer | Purchases synced | Multi-charge & refunds | Multi-account (`-account`) | Setup |
| :--- | :--- | :--- | :--- | :--- |
| **Walmart** | Online, pickup/delivery (incl. driver tips), and linked in-store purchases | Consolidates multi-delivery charges; matches refunds | Single login | [Setup guide](docs/providers.md#walmart) |
| **Costco** | Warehouse in-store receipts (incl. fuel and instant rebates) and online orders | Single receipt/order match | Multiple named accounts | [Setup guide](docs/providers.md#costco) |
| **Amazon** | Online orders | Consolidates multi-shipment charges; matches returns and refunds | Multiple named accounts | [Setup guide](docs/providers.md#amazon) |
| **Target** | Online orders and Target Circle in-store receipts | Matches multi-shipment charges per invoice (`<order>`, `<order>-2`) | Multiple named accounts | [Setup guide](docs/providers.md#target) |
| **Home Depot** | Online orders and in-store receipts | Single order/receipt match; matches refunds | Single login | [Setup guide](docs/providers.md#home-depot) |

All five providers also support assigning Monarch household transaction owners per provider or per account via [`itemize owners`](docs/configuration.md#transaction-owners).

## How it works

- Matches retail orders to posted Monarch transactions within `±$0.01` and `±5 days`.
- Distributes tax proportionally across categories (`category_subtotal / total_subtotal * total_tax`) so splits add up to the exact posted bank charge, and attaches itemized line notes to each split.
- Evaluates deterministic `categorizer.rules` in `config.yaml` first, then checks the local SQLite item cache (`monarch_sync.db`), calling OpenAI or Anthropic Claude only for unseen items.
- Lets you inspect, edit, or skip splits inline before Monarch is modified (`-interactive`, `-review-low`), or run `itemize learn` to import category edits you make later in Monarch.
- Records processed order IDs in SQLite so repeated runs and scheduled cron jobs skip already-split orders unless `-force` is passed.

## Install

### Homebrew (macOS and Linux)

```bash
brew install eshaffer321/tap/itemize
```

### Prebuilt binaries

Download the latest `darwin` or `linux` (`amd64` / `arm64`) archive from [GitHub Releases](https://github.com/eshaffer321/itemize/releases), extract the `itemize` binary onto your `PATH`, and verify with `itemize version`. No Go toolchain is required.

### With Go

```bash
go install github.com/eshaffer321/itemize/cmd/itemize@latest
```

`go install` builds the CLI without the web UI (the UI is built with Node, so `itemize serve` shows a "not built" page at `/`; the API still works). Release archives and Homebrew include the UI. Go 1.21+ downloads the Go toolchain version pinned in `go.mod` automatically when `GOTOOLCHAIN=auto` (the default). To build from a local checkout or contribute changes, see [CONTRIBUTING.md](CONTRIBUTING.md).

### Verifying releases

Every [GitHub Release](https://github.com/eshaffer321/itemize/releases) includes SHA-256 checksums (`checksums.txt`), a keyless Sigstore Cosign bundle (`checksums.txt.sigstore.json`), SLSA build provenance attestations, and per-archive SPDX SBOMs (`*.tar.gz.sbom.json`).

1. **Verify SLSA build provenance** (with [GitHub CLI](https://cli.github.com/)):

   ```bash
   gh attestation verify itemize_0.17.0_darwin_arm64.tar.gz -R eshaffer321/itemize
   ```

2. **Verify the keyless Cosign signature** on `checksums.txt` (replace `v0.17.0` with the release tag you downloaded):

   ```bash
   cosign verify-blob \
     --certificate-identity "https://github.com/eshaffer321/itemize/.github/workflows/release.yml@refs/tags/v0.17.0" \
     --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
     --bundle checksums.txt.sigstore.json \
     checksums.txt
   ```

3. **Verify SHA-256 checksums** for your downloaded archive:

   ```bash
   shasum -a 256 --check --ignore-missing checksums.txt
   ```

4. **Inspect dependencies:** Each release tarball has a matching `<archive>.tar.gz.sbom.json` SPDX file listing all compiled Go modules.

5. **Verify macOS code signature and notarization** (macOS only):

   ```bash
   codesign --verify --deep --strict -v "$(command -v itemize)"
   codesign --verify --strict -R="notarized" --check-notarization -v "$(command -v itemize)"
   ```

> If any check above fails or a release is missing its provenance attestation, signature, or checksums, treat verification as failed and do not run the downloaded binary.

## Quickstart

### 1. Connect Monarch and set up an LLM backend

Sign in to Monarch in your local Chrome, Brave, Edge, or Chromium browser (no manual DevTools copying or Playwright required) — `itemize` validates the session live and stores it in your OS keyring (or `0600` file fallback on headless Linux):

```bash
# Guided Monarch browser sign-in (or pipe a DevTools Cookie/cURL via `pbpaste | itemize connect monarch -paste`):
itemize connect monarch

# Guided AI setup (local Ollama / LM Studio, ChatGPT sign-in, OpenRouter free tier, or API keys):
itemize init
```

Prefer env vars or non-interactive setup? Export `MONARCH_COOKIE="session_id=...; csrftoken=..."` (precedence: `MONARCH_COOKIE` env > `monarch.cookie` in `config.yaml` > credential store), and run `itemize auth login chatgpt`, `itemize auth login openrouter`, or export an API key / local endpoint directly (`OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `GEMINI_API_KEY`, `OPENROUTER_API_KEY`, or `OPENAI_BASE_URL` + `OPENAI_MODEL`).

> **Note:** `OPENAI_API_KEY` ([platform.openai.com](https://platform.openai.com)) and `ANTHROPIC_API_KEY` ([console.anthropic.com](https://console.anthropic.com)) use pay-as-you-go developer API billing, which is separate from consumer ChatGPT Plus or Claude Pro web subscriptions. If you prefer not to configure a paid developer API key, run `itemize init` to connect a local Ollama / LM Studio model, sign in with ChatGPT (`itemize auth login chatgpt`), use OpenRouter's free tier (`itemize auth login openrouter`), or use a Google AI Studio key (`GEMINI_API_KEY`). Because `itemize` evaluates local rules first and caches recurring items in `monarch_sync.db`, typical household usage on paid APIs costs only a few cents per month.

### 2. Connect at least one retailer

Configure whichever stores you shop at (full walkthroughs in [docs/providers.md](docs/providers.md)):

- **Amazon, Walmart & Costco** (zero Playwright/Node or external CLIs required; uses your installed Chrome/Brave/Edge/Chromium): run `itemize connect amazon -account default`, `itemize connect walmart`, or `itemize connect costco` (Walmart and Costco also support `-paste` on `stdin`; [Amazon setup](docs/providers.md#amazon) · [Walmart setup](docs/providers.md#walmart) · [Costco setup](docs/providers.md#costco)).
- **Target** (no extra dependencies): sign in inside an Incognito window, copy the `history` request on `target.com/orders` as cURL, and run `pbpaste | itemize target set-session -account default` ([details](docs/providers.md#target)).
- **Home Depot** (no extra dependencies): sign in and export cookies to `~/.homedepot-api/cookies.json` (or set `HOMEDEPOT_COOKIE_FILE` / `providers.homedepot.cookie_file`; [details](docs/providers.md#home-depot)).

### 3. Verify, preview, and sync

```bash
# Check SQLite, MONARCH_COOKIE, LLM key, rules, and discovered retailer logins
itemize doctor

# Preview splits across all configured providers & accounts (no Monarch writes)
itemize sync -dry-run

# Apply splits to Monarch
itemize sync
```

## Common commands

```bash
# Sync a single retailer or specific saved account
itemize walmart -days 14
itemize costco -days 7
itemize amazon -account wife -dry-run
itemize target -account default -days 14

# Filter or exclude targets on multi-provider runs
itemize sync -providers costco,amazon:wife -dry-run
itemize sync -exclude walmart

# Review splits interactively before writing (or only when flagged/low-confidence)
itemize costco -interactive -days 7
itemize walmart -review-low -days 14

# Learn from manual category corrections you made in Monarch (needs MONARCH_COOKIE only)
itemize learn -dry-run
itemize learn -days 14

# Inspect or prune the local SQLite item -> category cache, or promote corrections to rules
itemize cache list
itemize cache list milk
itemize cache delete "dog food"
itemize cache suggest-rules

# Assign Monarch household transaction owners per provider or account
itemize owners
itemize owners set amazon:wife "Jane"

# Inspect or dismiss unmatched orders awaiting Monarch charges
itemize unmatched
itemize unmatched list -stale
itemize unmatched dismiss 114-3920192 -reason "Apple Card"

# Machine-readable JSON output for cron jobs and AI agents (exit 0=ok, 1=error, 2=usage, 3=auth)
itemize sync -json
itemize status -json
itemize unmatched -json
itemize learn -yes -json
```

Create an optional `~/.itemize/config.yaml` (or `./config.yaml` in your working directory) to add deterministic item rules (`exact`, `contains`, `regex`), LLM prompt hints, excluded categories, or a Monarch `sync_tag` — see [Configuration & CLI Reference](docs/configuration.md).

## Documentation

| Guide | Contents |
| :--- | :--- |
| [Retailer Setup](docs/providers.md) | Step-by-step login setup for Amazon, Target, Costco, Walmart, and Home Depot, multi-account usage, and credential paths |
| [Configuration & CLI Reference](docs/configuration.md) | `config.yaml` schema, [CLI flags](docs/configuration.md#cli-reference), [environment variables](docs/configuration.md#environment-variables), [transaction owners](docs/configuration.md#transaction-owners), and [API server](docs/configuration.md#api-server) |
| [Categorization Feedback & Cache](docs/categorization-feedback.md) | Managing `itemize cache`, interactive review (`-interactive` / `-review-low`), and `itemize learn` |
| [Troubleshooting](docs/troubleshooting.md) | `itemize doctor`, `itemize unmatched` queue & retry commands, matching tolerances (`±$0.01` / `±5 days`), `-force` deduplication, and cron setup |
| [Docs Index](docs/README.md) & [Contributing](CONTRIBUTING.md) | Architecture overview, adding providers, local hooks, and test suite |

## Telemetry

On tagged release builds, `itemize` collects anonymous usage analytics via PostHog (random install ID in `~/.itemize/telemetry_id` for DAU/WAU, release version, commands run including `init` with allowlisted `provider` and `outcome` only, provider, LLM backend, boolean feature flags, outcome/categorization-source counts, low-cardinality error kinds, OS/arch, and coarse country-level GeoIP with raw IPs discarded) and unexpected crash/error reports via Sentry (redacted unexpected errors only — expected auth/config/cancellation failures and `init` errors are never sent to Sentry). Credentials, machine hostnames, email addresses, account/owner/tag/rule/item names, local file paths, order/transaction IDs, GraphQL payloads, and dollar amounts are never sent, local `dev` builds are disabled by default (`ITEMIZE_TELEMETRY_DEV=1` to opt in), and offline/local utility and credential commands (`auth`, `doctor -offline`, `cache`, `owners`, `undo`) emit nothing. See [full telemetry details](docs/configuration.md#telemetry).

Opt out at any time:

```bash
export ITEMIZE_NO_TELEMETRY=1
# or
export DO_NOT_TRACK=1
```

## License

[MIT](LICENSE)
