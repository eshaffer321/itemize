# Retailer Setup

[Back to README](../README.md) · [Configuration & CLI Reference](configuration.md) · [Troubleshooting](troubleshooting.md)

**Jump to:** [Monarch (`itemize connect`)](#monarch) · [Amazon](#amazon) · [Target](#target) · [Costco](#costco) · [Walmart](#walmart) · [Home Depot](#home-depot) · [AI login (OpenRouter & ChatGPT)](#ai-login-openrouter-and-chatgpt) · [Verify all logins](#verify-all-logins)

None of the five supported retailers offer a public personal-finance OAuth API, so `itemize` reads order history through local browser sessions or saved OAuth tokens stored under your home directory. You only need to configure the retailers you actually use; `itemize sync` and `itemize doctor` automatically discover saved accounts and skip unconfigured providers.

| Retailer | Credential path | Multi-account (`-account`) | Purchases synced | Refunds & multi-charge behavior |
| :--- | :--- | :--- | :--- | :--- |
| [Amazon](#amazon) | `~/.amazon-go/` (browser profile in `~/.itemize/amazon/<account>`) | Yes | Online orders | Consolidates multi-shipment card charges; matches returns and refunds |
| [Target](#target) | `~/.itemize/target/session-<account>.json` | Yes | Online orders + Target Circle in-store receipts | Matches multi-shipment online charges per invoice (`<order>`, `<order>-2`); skips returns |
| [Costco](#costco) | `~/.costco/` (default) and `~/.costco/accounts/<name>/` | Yes | Warehouse in-store receipts (incl. fuel and instant rebates) + online orders | Single receipt/order match; no refund sync |
| [Walmart](#walmart) | `~/.walmart-api/cookies.json` | No | Online, pickup/delivery (incl. driver tips), and linked in-store purchases | Consolidates multi-delivery charges; matches inline and standalone refunds |
| [Home Depot](#home-depot) | `~/.homedepot-api/cookies.json` (or `HOMEDEPOT_COOKIE_FILE`) | No | Online orders and in-store receipts | Single order/receipt match; matches refunds |

---

## Monarch

Connect Monarch directly from your locally installed Chrome, Brave, Edge, Chromium, Arc, or Vivaldi browser without copying cookies out of DevTools:

```bash
itemize connect monarch
```

`itemize` opens an isolated ephemeral browser profile over a pure-Go `--remote-debugging-pipe` (zero TCP debug ports, zero Playwright/Node dependencies), waits while you complete normal sign-in (including passkeys, 2FA, or Google Sign-In), validates the session live against Monarch's categories API, stores it in your OS keyring (with `0600` `~/.itemize/credentials.json` fallback on macOS/Linux), and closes the browser automatically.

- **Headless / Windows / paste fallback:** Pipe a raw `Cookie` header or DevTools **Copy as cURL** request on `stdin`:
  ```bash
  # macOS
  pbpaste | itemize connect monarch -paste

  # Windows (PowerShell)
  Get-Clipboard | itemize connect monarch -paste
  ```
- **Disconnect:** Remove the saved Monarch credential from the credential store with `itemize disconnect monarch`.
- **Precedence:** `MONARCH_COOKIE` env var > `monarch.cookie` in `config.yaml` > saved credential store (`itemize doctor` warns if an env var or config entry shadows a saved keyring session).

---

## Amazon

`itemize` uses [amazon-go](https://github.com/eshaffer321/amazon-go) as a library to fetch orders and return records. On **macOS and Linux**, guided sign-in launches your locally installed Chromium-family browser (Chrome, Brave, Edge, Chromium, Arc, or Vivaldi) with a persistent isolated profile — **no Node.js or Playwright installation is required** — waits while you sign in normally (including passkeys or 2FA), validates the session live, and saves the resulting cookies atomically (`0600`) to `~/.amazon-go/`.

> **Platform note:** Guided Chromium launch is currently supported on macOS and Linux only; on Windows, `itemize connect amazon` returns an unsupported-OS error, and Amazon does not support the Monarch `-paste` fallback.

### 1. Sign in to an Amazon account

```bash
itemize connect amazon -account default
```

(`itemize amazon setup -account default` remains available as a transitional alias.)

`itemize` creates `~/.itemize/amazon/default` (`0700`), opens your installed Chromium browser to Amazon's order history page, waits for you to sign in, validates the session, and saves `~/.amazon-go/cookies-default.json`. Pass `-browser <path>` if your browser lives in a non-standard location. Verify the login with a single-order dry run:

```bash
itemize amazon -account default -dry-run -days 14 -max 1
```

To remove a saved Amazon cookie file while preserving the persistent browser profile (`~/.itemize/amazon/<account>`) for faster re-login:

```bash
itemize disconnect amazon -account default
```

### Multiple Amazon accounts

Households with separate Amazon logins can save as many named accounts as needed (letters, numbers, dashes, and underscores):

```bash
itemize connect amazon -account wife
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
- Import cookies from an existing Chromium profile directory instead of creating `~/.itemize/amazon/<account>`:
  ```bash
  itemize amazon -account default -import-browser-profile /path/to/profile
  ```
  Optional flags: `-cookie-file <path>`, `-headless`, `-skip-auth-check` (`-playwright-root` is retained as a deprecated no-op).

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

`itemize` reads Costco warehouse receipts (including gas station transactions and instant manufacturer rebates) and online orders using OAuth tokens saved at `~/.costco/` (unnamed default) or `~/.costco/accounts/<name>/` (named accounts) via [costco-go](https://github.com/eshaffer321/costco-go).

### 1. Connect your Costco account

On **macOS and Linux**, guided sign-in opens your locally installed Chromium-family browser (Chrome, Brave, Edge, Chromium, Arc, or Vivaldi) in an isolated ephemeral profile — **no external `costco-cli`, Node.js, or Playwright installation is required**:

```bash
itemize connect costco
```

`itemize` opens `https://www.costco.com/myaccount/#/app/all/orderhistory` with zero page-level CDP attached during sign-in, waits while you sign in normally on `signin.costco.com`, reads the resulting MSAL `IdToken` and `RefreshToken` (~90-day lifetime) from `www.costco.com` `DOMStorage`, validates the session live against Costco's orders GraphQL API, atomically saves `~/.costco/tokens.json` and `~/.costco/config.json` (`0600`) — or `~/.costco/accounts/<name>/{tokens.json,config.json}` when `-account <name>` is passed — and closes the ephemeral browser automatically. Pass `-browser <path>` if your browser lives in a non-standard location.

- **Headless / Windows / paste fallback:** Sign in at `https://www.costco.com` with **DevTools -> Network** open, filter by `token` on `signin.costco.com`, copy the **Response** JSON body of `POST .../oauth2/v2.0/token`, and pipe it on `stdin` (append `-account <name>` for a named account):
  ```bash
  # macOS
  pbpaste | itemize connect costco -paste

  # Linux (X11)
  xclip -o -selection clipboard | itemize connect costco -paste

  # Windows (PowerShell)
  Get-Clipboard | itemize connect costco -paste
  ```
- **Disconnect:** Remove saved Costco OAuth tokens with `itemize disconnect costco` (or `itemize disconnect costco -account <name>`; preserves any custom `warehouse_number` in that account's `config.json`).

### 2. Verify with a dry run

```bash
itemize costco -dry-run -days 14 -max 1
```

### Multiple Costco accounts

Households sharing a Costco membership have separate `costco.com` logins for each cardholder, and each login only sees purchases made with that card. You can connect as many named accounts as needed (letters, numbers, dashes, and underscores):

```bash
itemize connect costco -account partner          # saves to ~/.costco/accounts/partner/
itemize costco -list-accounts                    # list saved Costco accounts and owners
itemize costco -account partner -dry-run         # sync one named account explicitly
itemize sync -providers costco:partner -dry-run  # filter multi-sync to one account
```

- **Directory layout & `costco-cli` compatibility:** The unnamed legacy default stays in `~/.costco/{config.json,tokens.json}`, while named accounts live in `~/.costco/accounts/<name>/{config.json,tokens.json}` — matching `costco-cli -account <name>`.
- **Auto-discovery & defaults:** `itemize sync` and `itemize doctor` automatically discover both `~/.costco/` (if configured) and every directory under `~/.costco/accounts/` (or use an explicit `providers.costco.accounts` list in `config.yaml`). For single-account runs or cron jobs, `COSTCO_ACCOUNT_NAME` (or `providers.costco.account_name`) sets the default account when `-account` is omitted.
- **Per-account isolation:** Global `COSTCO_EMAIL`, `COSTCO_WAREHOUSE`, `providers.costco.email`, and `providers.costco.warehouse_number` apply only to the unnamed default (`~/.costco/`); named accounts read exclusively from their own `~/.costco/accounts/<name>/config.json` and `tokens.json`.
- **Shared claims & owners:** `itemize sync` shares transaction claims across Costco accounts so two logins cannot double-split the same Monarch transaction. Assign per-account household owners with `itemize owners set costco:<name> <owner>` (see [Transaction owners](configuration.md#transaction-owners)).
- **Online orders:** Single-category Costco.com online orders are auto-categorized with item notes. Because Costco's online orders query does not expose per-item prices yet (tracked in [costco-go#44](https://github.com/eshaffer321/costco-go/issues/44)), multi-category online orders write grouped item notes and flag the Monarch transaction for review instead of fabricating splits.

> [!NOTE]
> Costco authentication requires saved OAuth tokens in `tokens.json` (`~/.costco/tokens.json` or `~/.costco/accounts/<name>/tokens.json`). An email address alone does not connect an account.

---

## Walmart

`itemize` fetches Walmart online, pickup/delivery (including separate driver tip adjustments), and linked in-store purchases using cookies saved at `~/.walmart-api/cookies.json` via [walmart-client-go](https://github.com/eshaffer321/walmart-client-go).

### 1. Connect your Walmart account

On **macOS and Linux**, guided sign-in opens your locally installed Chromium-family browser (Chrome, Brave, Edge, Chromium, Arc, or Vivaldi) in an isolated ephemeral profile — **no external `walmart` CLI, Node.js, or Playwright installation is required**:

```bash
itemize connect walmart
```

`itemize` opens `https://www.walmart.com/orders`, waits while you sign in normally (including OTP/2FA verification), validates the harvested session live against Walmart's order history API, atomically saves `~/.walmart-api/cookies.json` (`0600`), and closes the ephemeral browser automatically. Pass `-browser <path>` if your browser lives in a non-standard location.

- **Headless / Windows / paste fallback:** Copy a `getOrder` or `PurchaseHistoryV2` request from DevTools (**Network -> Copy -> Copy as cURL (bash)**) or a raw `Cookie` header containing `CID`, `SPID`, and `auth`, and pipe it on `stdin`:
  ```bash
  # macOS
  pbpaste | itemize connect walmart -paste

  # Linux (X11)
  xclip -o -selection clipboard | itemize connect walmart -paste

  # Windows (PowerShell)
  Get-Clipboard | itemize connect walmart -paste
  ```
- **Disconnect:** Remove the saved Walmart cookie snapshot with `itemize disconnect walmart`.

### 2. Verify with a dry run

```bash
itemize walmart -dry-run -days 14 -max 1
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
