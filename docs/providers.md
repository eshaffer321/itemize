# Retailer Setup

[Back to README](../README.md) · [Configuration & CLI Reference](configuration.md) · [Troubleshooting](troubleshooting.md)

**Jump to:** [Amazon](#amazon) · [Target](#target) · [Costco](#costco) · [Walmart](#walmart) · [AI login (OpenRouter & ChatGPT)](#ai-login-openrouter-and-chatgpt) · [Verify all logins](#verify-all-logins)

None of the four supported retailers offer a public personal-finance OAuth API, so `itemize` reads order history through local browser sessions or saved OAuth tokens stored under your home directory. You only need to configure the retailers you actually use; `itemize sync` and `itemize doctor` automatically discover saved accounts and skip unconfigured providers.

| Retailer | Credential path | Multi-account (`-account`) | Purchases synced | Refunds & multi-charge behavior |
| :--- | :--- | :--- | :--- | :--- |
| [Amazon](#amazon) | `~/.amazon-go/` (browser profile in `~/.itemize/amazon/<account>`) | Yes | Online orders | Consolidates multi-shipment card charges; matches returns and refunds |
| [Target](#target) | `~/.itemize/target/session-<account>.json` | Yes | Online orders + Target Circle in-store receipts | Matches multi-shipment online charges per invoice (`<order>`, `<order>-2`); skips returns |
| [Costco](#costco) | `~/.costco/config.json` + `~/.costco/tokens.json` | No | Warehouse in-store receipts (incl. fuel and instant rebates) + online orders | Single receipt/order match; no refund sync |
| [Walmart](#walmart) | `~/.walmart-api/cookies.json` | No | Online, pickup/delivery (incl. driver tips), and linked in-store purchases | Consolidates multi-delivery charges; matches inline and standalone refunds |

---

## Amazon

`itemize` uses [amazon-go](https://github.com/eshaffer321/amazon-go) as a library to fetch orders and return records. First-time login opens a persistent Chromium profile via Playwright so you can sign in normally (including passkeys or 2FA) and saves the resulting cookies to `~/.amazon-go/`.

### 1. Install Playwright and Chromium (once)

If Playwright is not already installed locally or globally, install both the package and its Chromium browser binary:

```bash
npm install playwright
npx playwright install chromium
```

If Playwright lives in another directory, pass `-playwright-root <dir>` (where `<dir>` contains `node_modules/playwright`) to `itemize amazon setup`.

### 2. Sign in to an Amazon account

```bash
itemize amazon setup -account default
```

`itemize` creates `~/.itemize/amazon/default`, opens Chromium to Amazon's order history page, waits for you to sign in, and imports the session cookies. Verify the login with a single-order dry run:

```bash
itemize amazon -account default -dry-run -days 14 -max 1
```

### Multiple Amazon accounts

Households with separate Amazon logins can save as many named accounts as needed (letters, numbers, dashes, and underscores):

```bash
itemize amazon setup -account wife
itemize amazon -list-accounts            # list saved amazon-go cookie accounts
itemize amazon -account wife -dry-run    # sync one account explicitly
itemize amazon wife -dry-run             # positional shorthand for -account wife
```

`itemize sync` discovers all saved `~/.amazon-go` accounts automatically (or uses the explicit `providers.amazon.accounts` list in `config.yaml`). For single-account runs or cron jobs, `AMAZON_ACCOUNT_NAME` sets the default when `-account` is omitted. To assign different Monarch household transaction owners per account, see [Transaction owners](configuration.md#transaction-owners).

### Returns and advanced cookie import

- Inspect Amazon's raw return/refund ledger as JSON without touching Monarch:
  ```bash
  itemize amazon returns -account default
  ```
- Import cookies from an existing Chromium/Playwright profile directory instead of creating `~/.itemize/amazon/<account>`:
  ```bash
  itemize amazon -account default -import-browser-profile /path/to/profile
  ```
  Optional flags: `-playwright-root <dir>`, `-cookie-file <path>`, `-headless`, `-skip-auth-check`.

---

## Target

`itemize` reads both online orders and in-store receipts linked to your Target Circle account via the JSON APIs used by `target.com/orders` ([target-go](https://github.com/daslicious/target-go); see its [PROTOCOL.md](https://github.com/daslicious/target-go/blob/main/PROTOCOL.md)).

Because Target rotates its refresh token on every renewal, **save the session from an Incognito window** so an open browser tab does not renew the same login and invalidate `itemize`'s token:

1. Open a **Chrome Incognito window** and sign in at `https://www.target.com`.
2. Navigate to `https://www.target.com/orders`, open **DevTools -> Network**, filter by `history`, and reload the page.
3. Right-click the `history` request (not the `OPTIONS` preflight) -> **Copy -> Copy as cURL (bash)**.
4. Pipe the clipboard into `itemize target set-session`, which replays the request and saves the session only if Target accepts it:
   ```bash
   # macOS
   pbpaste | itemize target set-session -account default

   # Linux (X11)
   xclip -o -selection clipboard | itemize target set-session -account default
   ```
5. **Close the Incognito window without signing out.** Clicking "Sign out" revokes the refresh token on Target's servers.

Sessions are stored at `~/.itemize/target/session-<account>.json` (override the directory with `ITEMIZE_TARGET_DIR`). Each sync renews the 24-hour access token automatically using a refresh token valid for 180 days.

### Useful Target commands and behavior

```bash
itemize target -account default -dry-run -days 14    # preview Monarch splits
itemize target orders -account default -days 30      # dump parsed Target orders as JSON (no Monarch)
itemize target refresh -account default              # force-renew the saved token now
```

- **Multiple accounts and shared Target Circle receipts:** Pass `-account <name>` to store multiple Target logins (`itemize sync` discovers every `session-<account>.json` file). Receipts on a shared Target Circle account appear under each login and are deduplicated so Monarch only splits them once.
- **Multi-shipment online orders:** Target charges your card once per shipment. `itemize` splits multi-invoice online orders into `<order>`, `<order>-2`, etc., matching each card charge independently. Gift cards, manufacturer coupons, and reusable-bag discounts are excluded from the matched charge total.
- **Rate limits and errors:** Requests are paced 3–5 seconds apart. `target auth check failed` means the 180-day session expired or was signed out (repeat `set-session`); `target blocked the request` means Target's bot protection triggered (wait at least an hour before retrying).

---

## Costco

`itemize` reads Costco warehouse receipts (including gas station transactions and instant manufacturer rebates) and online orders using credentials managed by [costco-go](https://github.com/eshaffer321/costco-go) in `~/.costco/config.json` and `~/.costco/tokens.json`.

### 1. Install `costco-cli` and initialize config

```bash
go install github.com/eshaffer321/costco-go/cmd/costco-cli@latest
costco-cli -cmd setup
```

### 2. Import an OAuth token from `costco.com`

Costco's login uses browser bot protection, so you bootstrap a refresh token (~90-day lifetime) once from browser DevTools:

1. Sign in at `https://www.costco.com` with **DevTools -> Network** open.
2. Filter requests for `token` on `signin.costco.com`, click the `POST .../oauth2/v2.0/token` request, and copy the **Response** JSON body.
3. Import the token response with `costco-cli`:
   ```bash
   costco-cli -cmd import-token
   ```
   (See the [costco-go README](https://github.com/eshaffer321/costco-go) for full flag details.)

Verify with a dry run:

```bash
itemize costco -dry-run -days 14
```

> [!NOTE]
> Do not set `COSTCO_EMAIL` or `providers.costco.email` unless `~/.costco/tokens.json` is already present. Setting an email without saved OAuth tokens marks Costco as configured during target discovery and causes syncs to fail on authentication.

---

## Walmart

`itemize` fetches Walmart online, pickup/delivery (including separate driver tip adjustments), and linked in-store purchases using cookies saved at `~/.walmart-api/cookies.json` via [walmart-client-go](https://github.com/eshaffer321/walmart-client-go).

### 1. Install the Walmart helper CLI

```bash
go install github.com/eshaffer321/walmart-client-go/v2/cmd/walmart@latest
```

### 2. Export cookies from a browser `getOrder` request

1. Sign in at `https://www.walmart.com/orders` and open a recent order with **DevTools -> Network** open.
2. Find the `getOrder` GraphQL request, right-click -> **Copy -> Copy as cURL (bash)**, and save it to `curl.txt`.
3. Initialize `~/.walmart-api/cookies.json`:
   ```bash
   walmart -init curl.txt
   rm curl.txt
   ```
   (See the [walmart-client-go README](https://github.com/eshaffer321/walmart-client-go) for troubleshooting cookie refreshes.)

Verify with a dry run:

```bash
itemize walmart -dry-run -days 14
```

When Walmart splits a single order across multiple deliveries or card charges, `itemize` consolidates the matching Monarch transactions before applying category splits and reconciles inline or standalone refunds.

---

## Home Depot

Home Depot uses browser cookie replay: export your logged-in homedepot.com cookies to `~/.homedepot-api/cookies.json` (or set `HOMEDEPOT_COOKIE_FILE`). Online orders, in-store receipts, and refunds are synced. Full walkthrough, config, and troubleshooting: [docs/homedepot-specifics.md](homedepot-specifics.md).

---

## AI login (OpenRouter and ChatGPT)

For 1-click browser sign-in without provisioning a developer API key manually, `itemize` supports OAuth PKCE logins stored in your OS keyring (with a `0600` JSON file fallback on macOS and Linux; Windows requires the OS keyring):

### OpenRouter (free tier or paid models)

```bash
itemize auth login openrouter
```

- **Zero-cost free tier (`openrouter/free`, default):** Requires no credit card and allows 20 RPM / 50 RPD for accounts with `< $10` lifetime credit purchases (1,000 RPD once `>= $10` lifetime credits are purchased).
- **Paid models (`-model <id>`, `OPENROUTER_MODEL`, or `openrouter.model` in `config.yaml`):** Models such as `anthropic/claude-haiku-4.5` require purchased OpenRouter credits (`https://openrouter.ai/settings/credits`); OAuth login only provisions an API key and does not grant free credits for paid models.
- **API key override:** Set `OPENROUTER_API_KEY` (or `openrouter.api_key` in `config.yaml`) to override a saved OAuth login (`env > config.yaml > auth store`). See [Configuration & CLI Reference](configuration.md#llm-backend-selection).

### ChatGPT (Go / Plus / Pro / Business)

```bash
itemize auth login chatgpt
```

See [Configuration & CLI Reference](configuration.md#llm-backend-selection) for model overrides (`CHATGPT_MODEL`), precedence, and keyring details.

---

## Verify all logins

Run `itemize doctor` at any time to validate SQLite storage, `MONARCH_COOKIE`, your LLM API key, categorization rules, and every discovered retailer session in parallel:

```bash
itemize doctor
itemize doctor -offline    # check local files, config, and token TTLs without network calls
```
