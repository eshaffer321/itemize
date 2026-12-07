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

### Monarch (`MONARCH_COOKIE`)
- Monarch no longer accepts the legacy `MONARCH_TOKEN` bearer header. Sign in at `https://app.monarch.com`, open **DevTools -> Network**, select any request to `api.monarch.com/graphql`, and copy the full `Cookie` request header (`sessionid=...; csrftoken=...`) into `MONARCH_COOKIE`.

### OpenAI / Anthropic
- Verify `OPENAI_API_KEY` or `ANTHROPIC_API_KEY` is exported in the current shell and has active billing/credits.
- If both keys are set in your environment, `itemize` defaults to OpenAI unless `CATEGORIZER_PROVIDER=anthropic` is set.

### Retailer sessions
- **Amazon** (`playwright is required` or expired cookies): Ensure both `npm install playwright` and `npx playwright install chromium` have been run, then re-run `itemize amazon setup -account <name>`. See [Retailer Setup — Amazon](providers.md#amazon).
- **Target** (`target auth check failed` or `target blocked the request`): `auth check failed` means the 180-day refresh token expired or was invalidated by signing in/out in a non-Incognito browser — repeat `itemize target set-session`. `blocked the request` means Target's bot protection triggered — wait at least an hour before retrying. See [Retailer Setup — Target](providers.md#target).
- **Costco** (`~/.costco/tokens.json not found` or expired token): Refresh tokens last ~90 days; re-import via `costco-cli -cmd import-token`. Do not set `COSTCO_EMAIL` without a valid `~/.costco/tokens.json`. See [Retailer Setup — Costco](providers.md#costco).
- **Walmart** (cookie expiry): Re-export a fresh `getOrder` cURL request and run `walmart -init curl.txt`. See [Retailer Setup — Walmart](providers.md#walmart).

---

## Cron and duplicate splits

`config.yaml` and the default `monarch_sync.db` path resolve relative to the current working directory (`$PWD`). If you test `itemize` manually in `~/itemize` and later schedule a cron job whose `$PWD` is `$HOME`, `itemize` will create a second empty `~/monarch_sync.db` and re-process recent orders.

Always `cd` into your working directory inside the cron command or set an explicit `MONARCH_DB_PATH`:

```cron
0 8 * * * cd /Users/you/itemize && /usr/local/bin/itemize sync >> /Users/you/itemize/cron.log 2>&1
```

---

## Resetting the local database

`monarch_sync.db` holds processed order history (deduplication) and the `item_category_cache` table. If you ever need a clean database, back up the file first and remove it — schema migrations (goose) run automatically on startup:

```bash
cp monarch_sync.db monarch_sync.db.bak
rm monarch_sync.db
```
