# Troubleshooting

[Back to README](../README.md) · [Retailer Setup](providers.md) · [Configuration & CLI Reference](configuration.md) · [Categorization Feedback](categorization-feedback.md)

**Jump to:** [Run `itemize doctor` first](#run-itemize-doctor-first) · [No matching transaction found](#no-matching-transaction-found) · [Order already processed](#order-already-processed) · [Authentication & API errors](#authentication-and-api-errors) · [Cron & duplicate splits](#cron-and-duplicate-splits) · [Resetting the local database](#resetting-the-local-database)

---

## Run `itemize doctor` first

`itemize doctor` checks SQLite storage, your `MONARCH_COOKIE`, your LLM API key (using a zero-token `/v1/models` check), `categorizer.rules` regexes and Monarch category names, and every configured or discovered retailer login in parallel:

```bash
itemize doctor                                   # live check across all configured targets
itemize doctor -offline                          # check config, SQLite, rules, and local token files only
itemize doctor -providers monarch,target:default # check specific targets
itemize doctor -json                             # machine-readable JSON report on stdout
```

> [!NOTE]
> `itemize doctor` is read-only for Target sessions: it never rotates Target's refresh token or waits out expiring access tokens. If `doctor` warns that a Target access token has expired, run `itemize target refresh -account <name>` (or run a normal Target sync, which renews it automatically).

---

## No matching transaction found

Orders whose bank charge hasn't posted in Monarch yet (`≤5` days old) are recorded as `pending` in the `unmatched_orders` queue (`monarch_sync.db`) and retried automatically on subsequent syncs without counting as errors.

Once an unmatched order is `>5` days old — or ages past your `-days` lookback window — `itemize doctor` and sync summaries surface a warning with the exact `-days N` retry command:

```bash
itemize unmatched                                         # list pending & stale unmatched orders with closest candidates
itemize unmatched list -stale                             # only stale (>5d old) unmatched orders
itemize unmatched list -provider amazon:wife              # filter by provider or account
itemize unmatched dismiss 114-3920192 -reason "Apple Card" # dismiss orders on unlinked cards
itemize unmatched clear -older-than 30d                   # bulk-dismiss old unmatched entries
```

When an order remains unmatched past 5 days, check the three matching constraints:

1. **Transaction has not posted in Monarch yet:** Card charges typically take 1–5 business days after shipment (not order placement) to post in Monarch.
2. **Amount differs by more than `±$0.01`:** Gift card balances, store credit, or points applied at checkout reduce the actual card charge below the retail order total. (Target gift cards, manufacturer coupons, and bag discounts are already subtracted automatically; Walmart and Amazon multi-shipment charges are consolidated when all shipment charges have posted.)
3. **Date differs by more than `±5 days`:** Pre-orders or backordered items billed more than 5 days after the order date fall outside the match window.

Pass `-verbose` on a dry run to inspect candidate transactions and match scoring:

```bash
itemize walmart -dry-run -days 14 -verbose
```

---

## Order already processed

`itemize` records every successfully split order ID in `monarch_sync.db` so repeated runs and cron jobs are safe no-ops. Already-processed skips stay quiet during normal runs and appear only with `-verbose`.

To intentionally re-split an order (for example, after changing `categorizer.rules` or manually reverting splits in Monarch), pass `-force` — ideally scoped to a narrow window or single `-order-id` where supported:

```bash
itemize amazon -account default -order-id 112-1234567-8901234 -force
itemize walmart -days 7 -force
```

See [deduplication-safety.md](deduplication-safety.md) before running broad `-force` syncs. It also explains the messages about a transaction that [belongs to another order](deduplication-safety.md#transaction-ownership).

---

## Authentication and API errors

### Monarch (`itemize connect monarch` / `MONARCH_COOKIE`)
- Monarch no longer accepts the legacy `MONARCH_TOKEN` bearer header. Run `itemize connect monarch` to sign in via your local browser and save the session to your OS keyring (or pipe a DevTools Cookie / `Copy as cURL` via `pbpaste | itemize connect monarch -paste`).
- If you previously exported `MONARCH_COOKIE="session_id=...; csrftoken=..."` in your shell or set `monarch.cookie` in `config.yaml`, those override the credential store — run `unset MONARCH_COOKIE` (or remove `monarch.cookie`) so `itemize` uses the refreshed keyring session. `itemize doctor` explicitly warns when shadowing is detected.

### OpenAI / Anthropic
- Verify `OPENAI_API_KEY` or `ANTHROPIC_API_KEY` is exported in the current shell and has active billing/credits.
- If both keys are set in your environment, `itemize` defaults to OpenAI unless `CATEGORIZER_PROVIDER=anthropic` is set.

### Retailer sessions
- **Amazon** (expired cookies or missing browser): Re-run `itemize connect amazon -account <name>` (or the transitional alias `itemize amazon setup -account <name>`). Playwright/Node is no longer required; pass `-browser /path/to/chrome` to `itemize connect amazon` if your Chromium browser is in a non-standard location. See [Retailer Setup — Amazon](providers.md#amazon).
- **Target** (`target auth check failed` or `target blocked the request`): `auth check failed` means the 180-day refresh token expired or was invalidated by signing in/out in a non-Incognito browser — repeat `itemize target set-session`. `blocked the request` means Target's bot protection triggered — wait at least an hour before retrying. See [Retailer Setup — Target](providers.md#target).
- **Costco** (`~/.costco/tokens.json not found` or expired token): Refresh tokens last ~90 days; re-run `itemize connect costco` (or pipe a fresh DevTools `POST signin.costco.com/.../oauth2/v2.0/token` JSON response via `pbpaste | itemize connect costco -paste`). An email address alone cannot authenticate. See [Retailer Setup — Costco](providers.md#costco).
- **Walmart** (cookie expiry or HTTP 456 bot challenge): Re-run `itemize connect walmart` (or pipe a fresh DevTools `Copy as cURL (bash)` request via `pbpaste | itemize connect walmart -paste`). See [Retailer Setup — Walmart](providers.md#walmart).

---

## Cron and duplicate splits

By default, `itemize` stores its SQLite database at `~/.itemize/monarch_sync.db` and falls back to `~/.itemize/config.yaml` when `./config.yaml` is absent (relative `storage.database_path` values in `~/.itemize/config.yaml` resolve under `~/.itemize/`, never `$PWD`). With default `~/.itemize/` paths — including fresh Homebrew installs — `cron` or `launchd` jobs can invoke `itemize sync` from any working directory and share the same ledger:

```cron
0 8 * * * /usr/local/bin/itemize sync >> /Users/you/itemize-cron.log 2>&1
```

Split databases can still happen with **legacy project-local setups** (a `./config.yaml` or legacy `./monarch_sync.db` in a directory such as `~/itemize`):

- If you test manually in `~/itemize` with a project-local `./config.yaml` or legacy `./monarch_sync.db` and schedule a cron job whose `$PWD` is `$HOME`, cron will miss those local files and create a separate empty `~/.itemize/monarch_sync.db` (which then also takes precedence over legacy `./monarch_sync.db` on subsequent runs when no `config.yaml` sets `storage.database_path`).
- **Recommended fix (migrate to `~/.itemize/`):** Back up both databases, copy your original database to `~/.itemize/monarch_sync.db` (or set `storage.database_path` in `~/.itemize/config.yaml` to its **absolute path** before moving `config.yaml`), and remove any leftover duplicate so all runs share one ledger.
- **Keeping a project-local `./config.yaml` that sets `storage.database_path`:** `cd` into that directory inside the cron command so `itemize` loads `./config.yaml` and its configured database:

```cron
0 8 * * * cd /Users/you/itemize && /usr/local/bin/itemize sync >> /Users/you/itemize/cron.log 2>&1
```

- **Legacy `./monarch_sync.db` without a `config.yaml` pinning `storage.database_path`:** Changing directories (`cd`) does **not** restore the legacy database if `~/.itemize/monarch_sync.db` already exists, because `~/.itemize/monarch_sync.db` takes precedence over `./monarch_sync.db`. Either migrate the legacy database to `~/.itemize/monarch_sync.db` (replacing the unwanted empty file) or pin its **absolute path** via `MONARCH_DB_PATH` or `storage.database_path`.

> [!NOTE]
> `MONARCH_DB_PATH` only applies when `config.yaml` is absent or omits `storage.database_path`. An explicit `storage.database_path` in `./config.yaml` or `~/.itemize/config.yaml` takes precedence over `MONARCH_DB_PATH`. See [Precedence and working directory](configuration.md#precedence-and-working-directory).

---

## Resetting the local database

`monarch_sync.db` holds processed order history (deduplication), `itemize undo` snapshots, and the `item_category_cache` table. By default it lives at `~/.itemize/monarch_sync.db` (or legacy `./monarch_sync.db` / your configured `storage.database_path` or `MONARCH_DB_PATH`; run `itemize doctor -offline` to confirm the active path). If you ever need a clean database, back up the active file first and remove it — schema migrations (goose) run automatically on startup:

```bash
# Confirm the active database path first
itemize doctor -offline

# Default path (adjust if doctor reports a different path)
cp ~/.itemize/monarch_sync.db ~/.itemize/monarch_sync.db.bak
rm ~/.itemize/monarch_sync.db
```

> [!WARNING]
> If you do not pin the database path via `storage.database_path` or `MONARCH_DB_PATH` and a legacy `./monarch_sync.db` still exists in your working directory, deleting `~/.itemize/monarch_sync.db` causes the next run from that directory to silently fall back to `./monarch_sync.db` instead of creating a fresh database. Remove or move aside any legacy `./monarch_sync.db` — or set an explicit absolute path in `storage.database_path` / `MONARCH_DB_PATH` — before resetting.
