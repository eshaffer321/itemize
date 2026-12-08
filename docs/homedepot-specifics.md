# Home Depot provider

Syncs purchases from homedepot.com into Monarch, splitting each transaction by category. Wraps [`github.com/keithah/homedepot-go`](https://github.com/keithah/homedepot-go), which talks to the internal `/oms/customer/order/v1` endpoints homedepot.com itself uses.

**Unofficial API.** Home Depot doesn't publish this. Endpoint drift is possible; failures usually mean either the cookies expired or the schema changed.

## One-time setup: export cookies

You need a JSON file at `~/.homedepot-api/cookies.json` containing your logged-in browser cookies. Override with `HOMEDEPOT_COOKIE_FILE=/path/to/cookies.json` if you'd rather put it somewhere else.

1. Log in at [homedepot.com](https://www.homedepot.com).
2. Open DevTools (`Cmd+Option+I` on Mac, `F12` on Windows/Linux), pick the **Console** tab.
3. Create a private folder for the cookie file. Do this before copying the cookies, because copying anything else replaces them on the clipboard:
   ```bash
   mkdir -p ~/.homedepot-api && chmod 700 ~/.homedepot-api
   ```
   On Windows, use PowerShell:
   ```powershell
   New-Item -ItemType Directory -Force "$HOME\.homedepot-api"
   icacls "$HOME\.homedepot-api" /inheritance:r /grant:r "${env:USERNAME}:(OI)(CI)F"
   ```
4. In the Console, paste and run:
   ```js
   copy(JSON.stringify(document.cookie.split('; ').map(c => {
     const i = c.indexOf('=');
     return { name: c.slice(0, i), value: c.slice(i + 1) };
   }), null, 2));
   console.log('Cookies copied to clipboard.');
   ```
5. Save the clipboard to `~/.homedepot-api/cookies.json`. Type the command instead of copying it. On macOS:
   ```bash
   (umask 077; pbpaste > ~/.homedepot-api/cookies.json; chmod 600 ~/.homedepot-api/cookies.json)
   ```
   On Linux, replace `pbpaste` with `wl-paste` or `xclip -o -selection clipboard`. On Windows, in PowerShell:
   ```powershell
   [IO.File]::WriteAllText("$HOME\.homedepot-api\cookies.json", (Get-Clipboard -Raw))
   ```

The file must include a `THD_CUSTOMER` entry — that's the cookie the client decodes for the API auth token.

If the DevTools snippet doesn't grab enough (some anti-bot cookies are HTTP-only and won't appear in `document.cookie`), fall back to a browser extension like [EditThisCookie](https://www.editthiscookie.com/) to export cookies for `.homedepot.com`. See homedepot-go's README for the accepted JSON shapes.

## Usage

```bash
itemize homedepot -dry-run -days 14 -verbose    # preview
itemize homedepot -days 14                      # apply
itemize homedepot -days 14 -max 5               # cap at 5 orders
itemize homedepot -days 14 -force               # reprocess already-processed orders
itemize homedepot -dry-run -order-id WD00000000 # one order (online number or hd-instore-... ID)
itemize sync -dry-run -providers homedepot      # via the multi-provider runner
itemize doctor -providers homedepot             # check the cookie file and session
```

Home Depot also works with `POST /api/sync` (`"provider": "homedepot"`) under `itemize serve`, and with `itemize owners set homedepot <owner>`.

`-order-id` searches the last ~24 months of purchase history for a matching online order number, in-store ID, or refund ID (as shown in sync output), then fetches only that order. Monarch transactions are still limited by `-days` (default 14), so raise it for older orders.

Config via `config.yaml`:

```yaml
providers:
  homedepot:
    enabled: true        # include in `itemize sync`
    rate_limit: 1s       # pause between order-detail requests
    lookback_days: 14    # `itemize sync` default; `itemize homedepot` uses -days
    max_orders: 0        # `itemize sync` default; 0 = no cap
    cookie_file: ""      # empty = ~/.homedepot-api/cookies.json
    owner: ""            # optional Monarch transaction owner
```

Or env vars: `HOMEDEPOT_COOKIE_FILE` (used when `cookie_file` is empty), and, when there is no `config.yaml`, `HOMEDEPOT_LOOKBACK_DAYS` and `HOMEDEPOT_MAX_ORDERS`. As with the other providers, `lookback_days` and `max_orders` set the defaults for `itemize sync`; a single-provider run uses its `-days` and `-max` flags.

## Both online and in-store orders are supported

Home Depot's API returns two response shapes:

- **Online** — `orderOrigin: "online"`, keyed by `orderNumber` (e.g. `WD00000000`).
- **In-store** — `orderOrigin: "instore"`, no `orderNumber`; itemize uses the full receipt identity `hd-instore-{storeNumber}-{registerNumber}-{YYYY-MM-DD}-{transactionId}` for dedup. Transaction IDs repeat across registers and days, so all four parts are required; a receipt missing any of them is skipped with a warning rather than stored under an ambiguous ID.

Both flow through the same categorizer + splitter downstream.

**Pro (B2B) accounts** work too. They label in-store receipts with the store name (e.g. `"#0100, Sample Store"`) instead of `"instore"` and return store/register/transaction numbers as JSON numbers; homedepot-go handles both.

## Refunds

Order history lists each return as its own entry with a negative total. itemize syncs it as a separate order: it matches the return to a Monarch credit (±$0.01, ±5 days of the return date) and categorizes or splits the credit by the returned items. Like a purchase, this replaces the category and notes already on the credit; `itemize undo` restores them.

Refund IDs start with `homedepot-refund:`, followed by the order number (online) or the receipt ID (in-store). Use that ID with `-order-id` to process one refund; the plain order number selects the purchase. Refunds count toward `-max`.

Online returns reuse the purchase's order number, and their details describe the original order. A fully returned order reports a $0 grand total and $0 line prices, so itemize matches the purchase by its order-history total and prices returned lines from `returnedTotalPrice`. Home Depot can list one return twice, under the store and under the online store; itemize processes it once.

itemize skips a refund with a warning, and leaves the credit for you to categorize, when it cannot tell which items the refund covers:

- The online order has several returns. Home Depot reports returned items for the whole order, not for each refund. If the first refund had not been matched before the second return, categorize both by hand.
- The returned items and their tax do not add up to the refund, for example because the receipt is missing a line. Shipping counts only when all of it was refunded, and the tax must fit the returned items' share of the order's tax.
- The in-store receipt is an exchange.

A credit that posts more than 5 days from the return date stays unmatched. If two refunds of the same amount are within 5 days of each other and only one credit has posted, the newer refund can take the older one's credit; check both in Monarch.

## Merchant matching

itemize matches orders to Monarch transactions by substring on the merchant name. The Home Depot provider's `DisplayName()` is `"Home Depot"`, which case-insensitively substring-matches Monarch's canonical `"The Home Depot"` (verified against a live account). A merchant left as a raw bank string without the space (e.g. `"HOMEDEPOT.COM"`) will not match; rename it to "The Home Depot" in Monarch.

The provider key used in rules (`provider: homedepot`), `-provider` filters, and stored orders is `homedepot`. Sync runs are stored under the display name, `Home Depot`; `itemize status` and `itemize history` accept either spelling for `-provider`.

If your bank labels Home Depot differently in Monarch (e.g. `"HD SUPPLY"`), file an issue and we'll add an alias mechanism.

## Known limitations

- **24-month history cap.** Home Depot's API only returns roughly the last 24 months regardless of `-days`. Older orders are unreachable.
- **No programmatic login.** homedepot.com is Akamai-protected and blocks headless browsers. Cookie replay works; automated login does not.
- **MFA step-up invalidates the cookie.** Any MFA event on your account (new-device flag, quarterly re-verify, etc.) invalidates the exported cookies. Symptom: `home depot auth failed (status 401)`; the sync stops on the first auth failure. Fix: re-export cookies from a fresh logged-in session.
- **Some refunds are skipped** with a warning; see [Refunds](#refunds).
- **In-store exchanges are skipped** with a warning when the receipt has both purchased and returned items. Split these by hand.
- **Cancelled orders are skipped** (whole-order statuses such as "Canceled"); they were never charged. Pro accounts leave the order-history status empty and report a $0 total, so itemize also checks the order detail's status and skips any order with nothing charged. Fully cancelled lines inside an otherwise charged order are dropped before categorization.
- **Partially returned orders are skipped** with a warning. Their details list only the kept items, so a split would not add up to the original charge. Split these by hand. Fully returned orders keep their original items and are processed.
- **Ship-date charges.** Home Depot may charge an online order when it ships. The matcher looks within ±5 days of the order date, so a backordered or scheduled-delivery order can stay unmatched.
- **Error messages are deliberately terse.** Cookie paths and API response bodies are stripped so they cannot reach crash reporting. Run `itemize doctor -providers homedepot` to check the cookie file and session.
- **`orginalOrderedQuantity` typo.** The upstream JSON key really is spelled that way (missing the "i"). Exposed via `LineItem.OriginalOrderedQty`.

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| `home depot cookie file has no THD_CUSTOMER cookie` | Cookies exported while logged out. | Log in, re-export. |
| `home depot auth failed (status 401 or 403)` | Cookies expired or MFA event invalidated the session. | Re-export from a fresh logged-in session. |
| `home depot API rate-limited the request` | Throttling outlasted itemize's retries (3 attempts with backoff). | Wait a few minutes, or raise `providers.homedepot.rate_limit`. |
| `home depot API returned status 5xx` | Home Depot backend issue or schema change. The sync stops instead of skipping every order. | Retry; if persistent, file an issue with a scrubbed reproduction. |
| `failed to fetch any home depot order details (N skipped)` | Every order in the window failed individually (4xx or malformed response). | Each skipped order is listed in a warning; likely a schema change. |
| `home depot order details have no items` | Home Depot sent an empty response. The order is skipped, not marked processed. | Run the sync again. |
| Orders older than 24 months not returned | API's own cap. | Expected — cannot be worked around. |

## Attribution

The homedepot-go client is a maintained fork of [fnziman/homedepot-go](https://github.com/fnziman/homedepot-go) by Frankie Ziman (MIT).

Schema mapping and endpoint discovery in the underlying homedepot-go client were reverse-engineered by [joshellissh/homedepot-history](https://github.com/joshellissh/homedepot-history) (MIT).
