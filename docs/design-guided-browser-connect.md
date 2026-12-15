# Design: Guided Browser Login (`itemize connect`) & Pure-Go CDP Engine

**Status:** Approved (reviewed via independent adversarial codebase audit + two CodeRabbit CLI deep review passes)  
**Last Updated:** December 2026  
**Related Issues:** [#148](https://github.com/eshaffer321/itemize/issues/148) (Parent epic: Local web UI + guided browser auth), [#270](https://github.com/eshaffer321/itemize/issues/270) (Wave 1: engine + Monarch + Amazon), [#271](https://github.com/eshaffer321/itemize/issues/271) (Wave 2: Target, Home Depot, Walmart, Costco), [#167](https://github.com/eshaffer321/itemize/issues/167) (Frictionless AI onboarding), [#181](https://github.com/eshaffer321/itemize/issues/181) (`itemize init`), [#182](https://github.com/eshaffer321/itemize/issues/182) (`/api/auth/*` in `itemize serve`)  
**Empirical Validation Basis:** Standalone pure-Go CDP spike verified live on macOS Chrome 152 (zero `--enable-automation`, zero `Runtime.enable`, zero Node/Playwright):
- **Monarch (`PASS`):** Google Sign-In + passkey succeeded cleanly; harvested `session_id` (`.api.monarch.com`, `HttpOnly`), `csrftoken` (`.monarch.com`), and Cloudflare clearance cookies (`cf_clearance`, `__cf_bm`); validated live via `monarch-go` `Categories.List` (46 categories).
- **Amazon (`PASS`):** Sign-in + passkey nudge cleared; harvested 18 `.amazon.com` cookies (4 `HttpOnly`) + derived `BrowserFingerprint`; validated live via `amazon-go` `HealthCheck`.
- **Walmart (`PASS` — Wave 2a, `#271`):** Live `--remote-debugging-pipe` ephemeral Chrome 152 spike (`www.walmart.com/orders` → `identity.walmart.com` OTP/verify → `www.walmart.com/orders`) avoided PerimeterX/Akamai bot loops; passive `Storage.getCookies` captured 62 matching Walmart cookies (19 `HttpOnly`, 34 `Secure`), including `CID`, `SPID`, `auth`, `customer`, `hasCID`, `type`, and 8 PerimeterX/Akamai cookies (`_px3`, `_pxde`, `_pxhd`, `_pxvid`, `pxcts`, `ak_bmsc`, `bm_mi`, `bm_sv`); validated live via `walmart-client-go/v2` `GetPurchaseHistory` (6 order groups) and `GetOrderWithGroup` (3 items, zero HTTP 456 challenges) with `Browser.getVersion`-derived `request_profile` headers.
- **Costco (`PASS` — Wave 2b, `#271`):** Live `--remote-debugging-pipe` ephemeral Chrome 152 spike (`www.costco.com/myaccount/` → `signin.costco.com/.../B2C_1A_SSO_WCS_signup_signin_221/oauth2/v2.0/authorize` → `www.costco.com/myaccount/`) with zero page CDP during sign-in avoided Akamai bot loops; post-login `DOMStorage.getDOMStorageItems` on `localStorage @ https://www.costco.com` captured MSAL `IdToken` and `RefreshToken` (`clientId=a3a5186b-7c89-4b4c-93a8-dd604e930757`, `env=signin.costco.com`), JWT `email` claim, and `preferredWarehouse`; validated live pre-close and post-close via `costco-go` `GetOnlineOrders` (0 orders) and `GetReceipts` (36 receipts: 24 warehouse, 12 gas).
- **Target / Home Depot:** Pending empirical spike run; plugged in as Wave 2 connectors behind the same `Connector` interface once verified.
- **Transport hardening note (post-review):** Production `browserauth` replaces the spike's `--remote-debugging-port=0` TCP socket with `--remote-debugging-pipe` (inherited kernel pipes on FD 3/4, zero TCP sockets) to eliminate multi-user loopback exposure (CWE-306); verify `--remote-debugging-pipe` live on Chrome 152 during Slice 2.

---

## 1. Problem & Intent

The single biggest adoption drop-off for `itemize` is manual credential extraction:
1. **Monarch:** Copying `Cookie` headers from DevTools GraphQL requests into `MONARCH_COOKIE` in `.zshrc` or `config.yaml` (plaintext).
2. **Amazon:** Installing Node.js + `npm install playwright` + `npx playwright install chromium` (~150 MB extra browser download) just to run `itemize amazon setup`.
3. **Other retailers (Wave 2):** Copying Incognito `Copy as cURL` requests for Target, installing external Go binaries (`costco-cli`, `walmart`), or pasting DevTools JS snippets / browser extensions for Home Depot.

This design establishes a **human-in-the-loop browser login and session harvesting engine** (`itemize connect <target>`) with one shared Go core across both the CLI and the future local Web UI (`itemize serve` / `#148`):
- **The human** signs in inside a real, visible Chrome/Brave/Edge/Chromium window (handling passwords, 2FA, passkeys, and any CAPTCHA normally).
- **`itemize`** automates launching the isolated browser profile, passively harvesting the resulting session, validating it live against the target's Go SDK before saving, persisting it securely, and closing the window automatically.

---

## 2. Non-Goals

- **No automated form-filling, credential replay, or CAPTCHA solving:** Humans always complete authentication interactively in a visible browser.
- **No attaching to or reading the user's default Chrome profile:** Chrome 136+ blocks `--remote-debugging-pipe` and `--remote-debugging-port` on the default user-data directory, and isolated profiles protect both user privacy and Target's rotating refresh tokens.
- **No bundling or auto-downloading a 150 MB Chromium binary in Wave 1:** Auto-detect installed Chromium-family browsers (Chrome, Brave, Edge, Chromium, Arc, Vivaldi); if none is found, return a clear hint (`-browser <path>` or built-in `-paste` fallback).
- **No rewriting retailer SDK disk storage into OS Keychain in Wave 1:** Monarch moves into `credentials.Store` (OS Keychain with `0600` file fallback) immediately because `monarch-go` accepts cookies in memory. Retailers continue writing their SDK-expected paths (`0700` dirs, atomic `0600` files) so SDK auto-refresh/rotation (`amazon-go`, `target-go`, `costco-go`, `walmart-client-go`) keeps working without breaking existing users.
- **No `/api/connect/*` HTTP handlers or embedded Web UI assets in Wave 1:** Those ship on top of `internal/application/connect.Service` in `#148` Phase 3, using the exact lifecycle contract defined in Section 5.7 so Wave 1 requires zero rework.
- **No Wave 2 retailer connectors (`target`, `homedepot`, `walmart`, `costco`) in Wave 1:** Those land in Wave 2 immediately after empirical spike validation confirms each site's capture mode.
- **No `internal/domain/` changes:** The domain layer remains 100% pure (zero HTTP, browser, I/O, or credential imports).

---

## 3. Reuse & Refactor Targets

- `internal/infrastructure/credentials/store.go:22-129,320-359,554-645,840` & `file_store.go:484,543-561` — Reuse `credentials.Store` (OS Keychain + `0600` `FileStore` fallback + cross-process flock). Extend `Record` with `SessionCookie`, `KindSessionCookie`, `ProviderMonarch`, and `IsNonAIProvider`; reject non-AI records in `SetActive`/`SetActiveRecord`; add `GetWithInfo` (or equivalent) so fallback-file reads report accurate storage backend metadata.
- `internal/application/auth/service.go` & `internal/application/flowtrack/registry.go` — Share the bounded tracked-flow registry and synchronized flow handle (`flowtrack.Registry` / `flowtrack.Flow`) across `internal/application/auth/` and `internal/application/connect/`, while keeping AI active-provider orchestration (`auth`) separate from per-(target, account) disconnect-serialized browser sessions (`connect`); filter non-AI credentials (`IsNonAIRecord` / `RedactedStatus.IsNonAI`) out of `auth.Service.Status` and guard `auth.Service.Logout` for `IsNonAIProvider(key)` without breaking registered synthetic test providers (`"fakeoauth"`).
- `internal/adapters/clients/clients.go:36-40,82-99,248-260` & `backends.go:24-28` — Refactor `NewMonarchClient` (the single choke point already used by `sync`, `doctor`, `learn_wire.go:24`, `undo_wire.go:48`, `owners.go:51`, and `serve.go:72`) to resolve Monarch cookies via `env > config.yaml > credentials.Store`, reusing existing untyped `CredentialSource*` string constants while preserving `IsMonarchAuthError` / `ExitCodeAuth` matching.
- `internal/application/doctor/doctor.go:84-89,352-411` & `internal/cli/doctor.go:161-187,210-219` — Extend `doctor.MonarchStatus` (mirroring `LLMStatus` at `lines 91-103`) so `runMonarchCheck` surfaces `CredentialSource`, `CredentialStoreBackend`, `CredentialStorePath`, `ExpiresAt`, `ShadowWarning`, and `FixHint` even when `CheckMonarch` returns an error (replacing `cfg.GetAPIKey` at `doctor.go:367`); filter non-AI records out of `CheckLLM`'s `store.List` fallback check (`cli/doctor.go:212`).
- `internal/cli/amazon_auth.go:38-273,354-395,607-610` — Extract and reuse `PrepareAmazonSetup`, `amazonCookieDestination`, `domainMatchesAmazon`, `validateAndRefreshImportedAmazonCookies` (hardened against CWE-377 `/tmp` TOCTOU), `replaceAmazonCookieSnapshot` (hardened with `0700` dir `Chmod` + `os.Lstat` symlink check), and `cleanStaleChromiumSingletons` (fixing `errors.Is(err, syscall.EINVAL)` and Windows no-op). Delete the Playwright/Node subprocess code (`lines 291-350, 397-578`).
- `internal/cli/router.go:54,56,728-774` & `internal/cli/flags.go:182-185` — Thread `ctx` into `RunAmazonSetup` / `RunAmazonImport`; delegate `itemize amazon setup` and `-import-browser-profile` to `connect.Service` preserving `-cookie-file`, `-headless`, and `-skip-auth-check`.
- `internal/application/targets/targets.go` — Reuse `targets.IsValidAccountName` for `-account` validation on `itemize connect` / `disconnect`.
- `internal/cli/serve.go:67-154` & `internal/api/server.go:241-242,277-289` — Ensure `connect.Service.Start` returns immediately (`<1ms`, well inside `Server.WriteTimeout: 15s`) and `CancelAllFlows(ctx)` blocks until cleanup completes during `Server.Shutdown`, coordinating with `#182`'s lazy per-job client resolution.

---

## 4. Architecture & Shared CLI + Web UI Flow

Both CLI commands (`itemize connect amazon -account wife`) and future local Web UI buttons ("Setup Amazon" / "Connect Monarch" in `#148`) execute the **exact same Go application service, connector, validator, and browser launcher**:

```text
CLI (`itemize connect <target>`)                    Future Web UI (`POST /api/connect/{target}/start`)
  │                                                   │
  │ 1. Start(signalCtx, req) -> FlowSnapshot          │ 1. Start(serverFlowCtx, req) -> 202 { flow_id }
  │ 2. OnStatus streams progress (stderr in -json)    │ 2. Service owns worker goroutine internally
  │ 3. Block on Wait(signalCtx, flowID)               │ 3. UI polls GET /api/connect/flows/{flow_id}
  │ 4. Ctrl-C -> CancelAllFlows(cleanupCtx)           │ 4. UI Cancel -> DELETE /api/connect/flows/{flow_id}
  └────────────────────────┬──────────────────────────┘
                           ▼
           internal/application/connect.Service
             • Normalizes account via Connector.NormalizeAccount(req) BEFORE flow-key dedup & cap
             • Tracked flow state machine:
               starting -> waiting_for_login -> validating -> committing -> completed | failed | canceled | expired
             • Same (target, normalizedAccount) restart: rejects if committing; else cancels prior
               and waits (bounded) for browser exit before spawning replacement
             • Global cap of 4 concurrent active flows (checked AFTER replacing same-key flow)
             • Owns atomic commit barrier serialized with CancelFlow & Disconnect
             • Disconnect serializes per (target, normalizedAccount) against Start/commit and
               cancels+awaits any matching active flow before deleting credentials
             • CancelAllFlows(ctx) waits (bounded) on sync.WaitGroup for clean Chrome + temp-dir teardown
                           │
                           ▼
                   connect.Connector
             ┌─────────────┴─────────────┐
             ▼                           ▼
     MonarchConnector             AmazonConnector          (Wave 2: Target, HomeDepot, Walmart, Costco)
             │                           │
             └─────────────┬─────────────┘
                           ▼
             internal/adapters/browserauth/
               • System Chromium discovery (Chrome / Brave / Edge / Chromium / Arc / Vivaldi)
               • Isolated --user-data-dir launcher (NO --enable-automation, NO TCP debug port, NO Runtime.enable)
               • Pure-Go stdlib --remote-debugging-pipe CDP client (FD 3/4 kernel pipes, \x00-delimited JSON-RPC; zero TCP exposure, zero new deps)
               • Cross-platform close: CDP Browser.close -> 2s grace -> OS process-group kill -> owned temp-dir delete
```

### Why This Plugs Cleanly Into the Future Web UI
When `#148` Phase 3 adds the embedded Web UI served from `127.0.0.1`:
1. The UI fetches `GET /api/connect/targets` (backed by `connect.Service.Targets(ctx)`) to render available connection buttons, multi-account support, and current connection status.
2. Clicking **"Setup Amazon"** sends `POST /api/connect/amazon/start` (`{ "account": "default" }`).
3. `itemize serve` calls `connectService.Start(serverFlowCtx, req)` — returning `202 Accepted` **immediately** (`state: "starting"`, well under `Server.WriteTimeout: 15s`) while `connect.Service`'s internal goroutine launches Chrome and transitions state to `"waiting_for_login"`.
4. The UI polls `GET /api/connect/flows/{flow_id}` every ~1s to display live step progress (`starting` → `waiting_for_login` → `validating` → `committing` → `completed`) and a **Cancel** button (`DELETE /api/connect/flows/{flow_id}`).
5. Because browser launch, cookie harvesting, live SDK validation, commit-serialized atomic persistence, and cleanup all live beneath `connect.Service`, the HTTP layer stays a ~150 LOC JSON/CSRF adapter with zero duplicated auth logic.

---

## 5. Contracts & Executable Intent

### 5.1 Monarch Credential Storage (`internal/infrastructure/credentials/` & `internal/adapters/clients/`)

1. **Record Extension (`internal/infrastructure/credentials/store.go`):**
   - Add `KindSessionCookie AuthKind = "session_cookie"` and `ProviderMonarch = "monarch"`.
   - Add `SessionCookie string \`json:"session_cookie,omitempty"\`` to `Record`.
   - Add `IsNonAIProvider(provider string) bool` (returns `true` for `ProviderMonarch`, `false` for AI providers and arbitrary test providers such as `"fakeoauth"`).
   - **Invariants (must be test-enforced):**
     - `Record.HasSecret()` returns `true` when `strings.TrimSpace(r.SessionCookie) != ""`.
     - `Record.LogValue()`, `Record.String()`, and `Record.Redacted()` **never** emit `SessionCookie`.
     - `SetActive` and `SetActiveRecord` reject records/providers where `Kind == KindSessionCookie || IsNonAIProvider(provider)` so Monarch can never become the active AI backend.
     - Add `GetWithInfo(ctx context.Context, provider string) (*Record, StoreInfo, error)` (or update `fallbackStore` lookup metadata) so callers know whether a Monarch record was actually read from OS Keychain vs. the `0600` fallback file even when keyring is healthy.
2. **AI Auth Isolation:**
   - `connect` writes Monarch strictly via `store.Set(ctx, rec)` — **never** `SetActive` or `SetActiveRecord`.
   - `internal/application/auth/service.go` (`Status`) excludes records where `c.Kind == credentials.KindSessionCookie || credentials.IsNonAIProvider(c.Provider)` (and blanks `ActiveProvider` if non-AI), preserving existing `"fakeoauth"` tests (`internal/application/auth/service_test.go:75-131`, `internal/cli/auth_test.go:157-197`).
   - `internal/application/auth/service.go` (`Logout`) specifically checks `credentials.IsNonAIProvider(key)` and returns an actionable error pointing to `itemize disconnect monarch` (leaving mistyped AI provider names and test providers on their normal code path).
   - `internal/cli/doctor.go:212` filters `store.List(ctx)` with `!credentials.IsNonAIProvider(c.Provider) && c.Kind != credentials.KindSessionCookie` when checking LLM fallback-file presence.
   - `fallbackStore.infoFromKeyringHealthLocked` (`store.go:349-357`) must not flip AI `auth status` to `BackendFile` solely because a non-AI record exists in the fallback file.
3. **Monarch Resolution Precedence & Doctor Wiring (`internal/adapters/clients/clients.go`, `internal/application/doctor/doctor.go`):**
   ```go
   type MonarchCookieResolution struct {
       Cookie    string
       Source    string    // clients.CredentialSourceEnv | CredentialSourceConfig | CredentialSourceAuthStore | ""
       ExpiresAt time.Time // populated when Source == CredentialSourceAuthStore and recorded
       StoreInfo credentials.StoreInfo
   }

   func ResolveMonarchCookieWithStore(cfg *config.Config, store credentials.Store) (MonarchCookieResolution, error)
   func NewMonarchClientWithStore(cfg *config.Config, store credentials.Store, baseLogger *slog.Logger) (*monarch.Client, error)
   ```
   - Precedence: `MONARCH_COOKIE` env > `config.yaml` `monarch.cookie` > `store.GetWithInfo(ctx, credentials.ProviderMonarch)`.
   - **Fail-closed on corrupt/unreadable store:** Return `ErrNotFound`/missing-cookie only when the record is genuinely absent (or `store == nil`); propagate corrupt-file, symlink, or Windows fallback errors instead of silently hiding them (matching `ResolveBackendWithStore` at `backends.go:925-929`).
   - Existing `NewMonarchClient(cfg, baseLogger)` delegates to `NewMonarchClientWithStore(cfg, credentials.DefaultStore(baseLogger), baseLogger)` (and `ClientOptions` may accept an optional `Store credentials.Store` so callers/tests can inject isolated stores).
   - **Preserve `IsMonarchAuthError` / `ExitCodeAuth` contracts:** Keep `"monarch cookie not set"`, `"MONARCH_COOKIE"`, and `"MONARCH_TOKEN is no longer supported"` in the missing-cookie error message (`clients.go:82-99, 251`), and phrase hints as `run 'itemize connect monarch' (or set MONARCH_COOKIE="session_id=...; csrftoken=...")` so both `itemize connect monarch` is primary and existing auth classification stays intact.
   - **Doctor integration (`internal/application/doctor/doctor.go:84-89,352-411`):** Extend `doctor.MonarchStatus` with `CredentialSource`, `CredentialStoreBackend`, `CredentialStorePath`, `ExpiresAt`, `ShadowWarning`, and `FixHint`. Have `runMonarchCheck` inspect `st.FixHint` and `st.ShadowWarning` even when `CheckMonarch` returns an error (replacing raw `cfg.GetAPIKey` at `doctor.go:367`) so an expired Keychain session shows the reconnect hint and an expired `MONARCH_COOKIE` env var shadowing a saved Keychain session explicitly warns `unset MONARCH_COOKIE` (or remove `monarch.cookie` in `config.yaml`).

### 5.2 Pure-Go Pipe-Based CDP Browser Engine (`internal/adapters/browserauth/`)

Zero third-party dependencies (stdlib `bufio`, `bytes`, `encoding/json`, `os`, `os/exec`) — preserves `CGO_ENABLED=0` cross-compilation and opens **zero TCP ports**, eliminating multi-user local loopback exposure (CWE-306) and Cross-Site WebSocket Hijacking completely.

```go
var (
    ErrBrowserNotFound    = errors.New("no supported Chromium browser found")
    ErrBrowserClosed      = errors.New("browser closed before sign-in completed")
    ErrBrowserUnsupported = errors.New("guided browser connect is not supported on this OS; use -paste")
)

type LaunchOptions struct {
    BinaryPath string        // optional explicit path; auto-detected if empty
    StartURL   string        // initial URL opened in the browser window
    ProfileDir string        // required if !Ephemeral; MUST be empty if Ephemeral == true
    Ephemeral  bool          // true => Launch creates 0700 temp profile and owns deletion on Close()
    Headless   bool          // true => pass --headless=new (for legacy amazon -import-browser-profile -headless)
    WindowSize string        // default "1280,860"
    ReadyWait  time.Duration // default 20s waiting for initial Browser.getVersion handshake on pipe
}

func FindChromium(explicit string) (string, error)
func Launch(ctx context.Context, opts LaunchOptions) (*Session, error)
```

- **Browser discovery order (macOS & Linux):**
  - macOS: Google Chrome, Brave Browser, Microsoft Edge, Chromium, Arc, Vivaldi.
  - Linux: `google-chrome`, `google-chrome-stable`, `chromium`, `chromium-browser`, `brave-browser`, `microsoft-edge`.
  - Windows (`launch_windows.go`): Returns `ErrBrowserUnsupported` (directing users to `-paste`) rather than opening an unauthenticated loopback TCP port (CWE-306) or relying on undocumented Win32 CRT `lpReserved2` fd-table injection. Keeps `GOOS=windows` CI builds clean while macOS/Linux (all published releases) get full pipe-isolated browser login.
- **Profile & process-lifecycle invariants:**
  - Reject `opts.Ephemeral && opts.ProfileDir != ""` with a usage/argument error so `Session.Close()` **only** ever deletes temp directories that `Launch` itself created (`ownsProfileDir == true`).
  - Always pass an isolated non-default `--user-data-dir=<dir>` (`0700`; required by Chrome 136+, never touches default user profile).
  - For persistent profiles (`!Ephemeral`), run `cleanStaleChromiumSingletons` before launch — fixed to use `errors.Is(err, syscall.EINVAL)` (not `err == syscall.EINVAL`) and implemented via OS build tags (`process_unix.go` / `process_windows.go`).
  - Continuously drain Chrome's stderr pipe until EOF into a small bounded ring buffer (preventing pipe-buffer deadlock during long logins) while watching `cmd.Wait()` concurrently during `ReadyWait` (failing immediately instead of hanging 20s if Chrome exits early).
  - Close the child-owned ends of both `os.Pipe()` pairs in the parent process immediately after `cmd.Start()` so Chrome exit delivers an immediate EOF on the read pipe.
  - **`Session.Close()` (idempotent & leak-free):**
    1. Send CDP `Browser.close` over the debugging pipe (gracefully exits Chrome + all renderer/GPU children).
    2. Wait up to 2s on `Done()`.
    3. On timeout, terminate the process group (`SysProcAttr{Setpgid: true}` → `syscall.Kill(-pid, SIGTERM)` → brief grace → `SIGKILL`) and wait for `cmd.Wait()` so child processes release file handles.
    4. Close parent pipe ends and remove `ProfileDir` iff `ownsProfileDir == true`.
- **Anti-bot, OS-user isolation & pipe CDP protocol invariants:**
  - **Zero TCP sockets (CWE-306 mitigation):** Launches Chrome with `--remote-debugging-pipe` and `cmd.ExtraFiles = []*os.File{chromeInRead, chromeOutWrite}` (mapping to FD 3 = Chrome reads, FD 4 = Chrome writes). Because communication stays strictly inside private kernel pipes inherited solely by the spawned child process, no other local OS user (and no webpage in the user's browser) can discover a debug port, read `/json/version`, or invoke `Storage.getCookies`.
  - **Never** passes `--remote-debugging-port`, `--enable-automation`, or `--remote-allow-origins`; passes `--no-first-run`, `--no-default-browser-check`, `--disable-blink-features=AutomationControlled`.
  - **Pipe framing (`CDPClient`):** Writes JSON-RPC messages terminated by a single NUL byte (`0x00`) under `writeMu`; reads `0x00`-delimited messages via a bounded reader (capped at 64 MiB per message to bound memory) and dispatches responses by `id` and events to a **non-blocking** `Events()` channel (`4096` buffer, dropping/counting overflow rather than ever deadlocking the read loop or pending `Call` responses).
  - **Never calls `Runtime.enable`** — passive cookie targets use only browser-level `Target.getTargets` (replacing HTTP `/json/list`), `Storage.getCookies` (with flattened `Target.attachToTarget` + `Network.getAllCookies` fallback if needed), and `Browser.getVersion`. Wave 2 connectors reuse the exact same pipe via `Target.attachToTarget(flatten: true)` + `CallSession(sessionID, "Network.enable" | "DOMStorage.getDOMStorageItems", ...)` without enabling `Runtime`.

### 5.3 Connect Orchestration Service (`internal/application/connect/`)

```go
const (
    StateStarting        = "starting"
    StateWaitingForLogin = "waiting_for_login"
    StateValidating      = "validating"
    StateCommitting      = "committing"
    StateCompleted       = "completed"
    StateFailed          = "failed"
    StateCanceled        = "canceled"
    StateExpired         = "expired"
)

var (
    ErrUnknownTarget      = errors.New("unknown connect target")
    ErrFlowNotFound       = errors.New("connect flow not found")
    ErrFlowNotCancellable = errors.New("connect flow is not cancellable")
    ErrFlowCommitting     = errors.New("connect flow for this target is already committing")
    ErrTooManyFlows       = errors.New("too many concurrent connect flows")
    ErrPasteUnsupported   = errors.New("target does not support -paste")
    ErrAccountUnsupported = errors.New("target does not support -account")
    ErrAccountRequired    = errors.New("target requires -account")
    ErrNotConnected       = errors.New("target is not connected")
)

type Request struct {
    Target         string
    Account        string        // normalized via Connector.NormalizeAccount; validated via targets.IsValidAccountName
    BrowserPath    string        // CLI-only; NEVER exposed in HTTP DTOs
    ProfileDir     string        // CLI-only (amazon -import-browser-profile); NEVER exposed in HTTP DTOs
    CookieFile     string        // CLI-only (amazon -cookie-file); NEVER exposed in HTTP DTOs
    Headless       bool          // CLI-only (amazon -import-browser-profile -headless)
    PasteInput     string        // non-empty => skip browser and parse pasted Cookie/cURL/JSON
    SkipValidation bool          // CLI-only (legacy amazon -skip-auth-check)
    Timeout        time.Duration // default 5m
    OnStatus       func(StatusEvent)
}

type StatusEvent struct {
    State   string
    Message string
}

type ConnectionSummary struct {
    Target          string         `json:"target"`
    Account         string         `json:"account,omitempty"`
    StorageBackend  string         `json:"storage_backend"`            // keyring | file
    StorageLocation string         `json:"storage_location,omitempty"` // omitted in HTTP DTOs
    ExpiresAt       time.Time      `json:"expires_at,omitzero"`
    ShadowWarning   string         `json:"shadow_warning,omitempty"`
    Details         map[string]any `json:"details,omitempty"`          // secret-free counts only
}

type TargetStatus struct {
    Connected bool      `json:"connected"`
    Accounts  []string  `json:"accounts,omitempty"`
    Source    string    `json:"source,omitempty"`
    ExpiresAt time.Time `json:"expires_at,omitzero"`
}

type TargetDescriptor struct {
    Name             string        `json:"name"`
    DisplayName      string        `json:"display_name"`
    SupportsAccounts bool          `json:"supports_accounts"`
    SupportsPaste    bool          `json:"supports_paste"`
    Status           *TargetStatus `json:"status,omitempty"`
}

type FlowSnapshot struct {
    ID         string             `json:"flow_id"`
    Target     string             `json:"target"`
    Account    string             `json:"account,omitempty"`
    State      string             `json:"state"`
    Message    string             `json:"message,omitempty"`
    ExpiresAt  time.Time          `json:"expires_at,omitzero"`
    Connection *ConnectionSummary `json:"connection,omitempty"`
    Error      string             `json:"error,omitempty"`
}

// CommitFunc serializes credential persistence with CancelFlow. The service
// acquires the flow mutex, aborts without invoking fn if the flow is already
// canceled/expired, atomically transitions state to StateCommitting (making
// subsequent CancelFlow calls return ErrFlowNotCancellable), and invokes fn
// with a detached bounded write context (30s).
type CommitFunc func(fn func(writeCtx context.Context) error) error

type Connector interface {
    Descriptor() TargetDescriptor
    NormalizeAccount(req Request) (string, error)
    Status(ctx context.Context) (TargetStatus, error)
    Connect(ctx context.Context, req Request, emit func(state, msg string), commit CommitFunc) (*ConnectionSummary, error)
    Disconnect(ctx context.Context, account string) error
}
```

- **Explicit `Service` API:**
  ```go
  func NewService(logger *slog.Logger) *Service
  func (s *Service) Register(c Connector)
  func (s *Service) Targets(ctx context.Context) []TargetDescriptor
  func (s *Service) Start(ctx context.Context, req Request) (FlowSnapshot, error)
  func (s *Service) Wait(ctx context.Context, flowID string) (*ConnectionSummary, error)
  func (s *Service) FlowStatus(flowID string) (FlowSnapshot, error)
  func (s *Service) CancelFlow(flowID string) error
  func (s *Service) CancelAllFlows(ctx context.Context) error
  func (s *Service) Disconnect(ctx context.Context, target, account string) error
  ```
- **Exact concurrency & lifecycle invariants:**
  1. **Normalize BEFORE dedup & concurrency cap:** `Start(ctx, req)` validates target, calls `Connector.NormalizeAccount(req)` (which receives `Account`, `ProfileDir`, and `CookieFile` so Amazon `""` and `"default"` map to the identical flow key `("amazon", "default")` while legacy empty-account `-import-browser-profile` / `-cookie-file` paths stay distinct), validates `PasteInput` support, and acquires a per-`(target, normalizedAccount)` serialization lock so concurrent `Start` / `Disconnect` calls on the same key cannot race.
  2. **Clean replacement before cap check:** Under the per-key lock, `Start` rejects if a matching active flow is in `StateCommitting` (`ErrFlowCommitting`). Otherwise, if an existing non-terminal flow shares `(target, normalizedAccount)`, `Start` cancels it and waits (bounded, e.g., up to 3s) for its browser teardown before checking the `4`-flow active cap and launching the replacement — avoiding both false `ErrTooManyFlows` on restart and `SingletonLock` collisions on persistent Amazon profiles.
  3. **Non-blocking `Start`:** Once replacement cleanup completes, `Start` spawns the worker goroutine internally (tracked via `sync.WaitGroup`) and returns `FlowSnapshot{ID, State: StateStarting, ExpiresAt}` immediately (`<1ms`, safe under `Server.WriteTimeout: 15s`). CLI callers immediately follow with `Wait(ctx, snap.ID)`.
  4. **Serialized commit boundary:** Inside `Connector.Connect`, all persistent writes (`store.Set`, `replaceAmazonCookieSnapshot`) MUST execute inside the `commit` callback. Even if a blocking SDK call without `ctx` (such as `amazon-go`'s `HealthCheck()`) finishes after `CancelFlow` or `Disconnect`, `commit` sees the flow is already `StateCanceled`/`StateExpired`, skips `fn`, and returns `context.Canceled`/`context.DeadlineExceeded`. Conversely, once `commit` transitions to `StateCommitting`, `CancelFlow` returns `ErrFlowNotCancellable`.
  5. **Serialized `Disconnect`:** `Disconnect(ctx, target, account)` normalizes `(target, account)` via `Connector.NormalizeAccount(Request{Target: target, Account: account})`, acquires the per-key serialization lock (blocking new `Start` calls on that key while disconnecting), rejects with `ErrFlowCommitting` if a matching flow is currently committing (or waits until commit settles before deleting), cancels and awaits any matching non-committing active flow until its worker exits (so that flow can never subsequently commit a new credential), and ONLY THEN invokes `Connector.Disconnect(ctx, normalizedAccount)`.
  6. **Clean shutdown:** `CancelAllFlows(ctx)` cancels every active flow and waits (bounded by `ctx`) for all worker goroutines and their `Session.Close()` cleanups to finish before returning.
  7. **Bounded memory:** Prunes oldest terminal flows beyond `64` entries.

### 5.4 Wave 1 Connectors (`internal/adapters/connect/`)

#### 1. `MonarchConnector` (`target: "monarch"`)
Accepts `*config.Config` + `credentials.Store` (injected so tests stay isolated).
- **`NormalizeAccount`:** Rejects non-empty account (`ErrAccountUnsupported`).
- **Browser mode (`PasteInput == ""`):**
  1. Launches ephemeral Chrome to `https://app.monarch.com` (`Ephemeral: true`). Zero page CDP attached during sign-in.
  2. Polls browser-level `Target.getTargets` + `Storage.getCookies` over the debugging pipe every 1s (`StateWaitingForLogin`).
  3. Checks that the active tab is back on an authenticated `app.monarch.com` route (explicitly verifying host == `app.monarch.com` — **not** third-party OAuth hosts like `accounts.google.com` — and path not `/login`, `/signin`, `/signup`).
  4. Filters cookies strictly to `.api.monarch.com`, `api.monarch.com`, and `.monarch.com` (capturing `session_id`, `csrftoken`, `cf_clearance`, `__cf_bm` while dropping `app.monarch.com`-only Stripe/Datadog/analytics cookies), drops already-expired cookies, and applies deterministic RFC 6265 specificity precedence (`.api.monarch.com` / `api.monarch.com` before `.monarch.com`) when deduplicating cookie names.
  5. Once `session_id` is non-empty, emits `StateValidating` and validates live via `monarch.NewClientWithCookie(cookie)` → `Transactions.Categories().List(ctx)`, retrying transient pre-settle errors briefly while the user finishes MFA/redirects instead of aborting on the first poll.
  6. Persists via `commit(func(writeCtx) { return store.Set(writeCtx, Record{Provider: ProviderMonarch, Kind: KindSessionCookie, SessionCookie: cookie, ExpiresAt: sessionIDExpiry}) })`.
  7. Re-resolves via `clients.ResolveMonarchCookieWithStore(cfg, store)` to set `ShadowWarning` distinguishing `CredentialSourceEnv` (`unset MONARCH_COOKIE`) vs. `CredentialSourceConfig` (remove `monarch.cookie` from `config.yaml`).
- **Paste mode (`PasteInput != ""`):**
  - Rejects combining `-paste` with `-browser`.
  - Reads up to 1 MiB from `stdin` (matching `internal/cli/target.go:195`), rejects CR/LF control characters (`\r`, `\n`) inside the final cookie value, accepts either a raw `Cookie` header or DevTools `Copy as cURL` (handling single-quoted, double-quoted, and bash `$'...'` ANSI-C escaping for values like `g_state={"i_l":0}`), validates live via `Categories().List(ctx)`, and persists via `commit`.
- **`Disconnect`:** Checks `store.Get(ctx, ProviderMonarch)` first (returning `ErrNotConnected` on `credentials.ErrNotFound` so CLI and future HTTP `404` behave consistently across connectors), then calls `store.Delete(ctx, ProviderMonarch)`.

#### 2. `AmazonConnector` (`target: "amazon"`)
- **`NormalizeAccount(req Request)`:**
  - When `req.Account == ""` and `req.ProfileDir == ""` and `req.CookieFile == ""` (normal `itemize connect amazon`), resolves to `"default"` (if legacy `~/.amazon-go/cookies.json` exists alongside no `cookies-default.json`, warns clearly and points to `itemize doctor` rather than silently creating a duplicate default).
  - When `req.CookieFile != ""` or legacy `-import-browser-profile` (`req.ProfileDir != ""`) omits `-account`, preserves `amazonCookieDestination(req.CookieFile, req.Account)` semantics (`amazon_auth.go:179-195`), using the resolved destination path as the dedup key when `req.Account == ""`.
  - Validates non-empty accounts with `targets.IsValidAccountName`.
- **Browser mode:**
  1. Uses persistent profile `~/.itemize/amazon/<account>` (`0700`, `Ephemeral: false`) or CLI-supplied `req.ProfileDir`, launching to `https://www.amazon.com/gp/css/order-history?disableCsd=no-js` (passing `Headless: req.Headless`).
  2. Polls `Target.getTargets` + `Storage.getCookies` over the debugging pipe. If `req.Headless` is `true` and the page redirects to `/ap/signin`, `/ap/mfa`, or `/ap/cvf`, fails fast instead of waiting 5 minutes.
  3. Filters cookies with `domainMatchesAmazon` (`amazon_auth.go:607-610`) and waits until on `/order-history` or `/your-orders` with `session-id` plus `at-main` or `x-main`.
  4. Derives `amazon.BrowserFingerprint` from `Browser.getVersion` (normalizing `"HeadlessChrome/"` → `"Chrome/"` and setting OS-aware `Sec-CH-UA-Platform`), with zero `Runtime.enable`.
  5. Unless `req.SkipValidation`, validates and refreshes via hardened `validateAndRefreshImportedAmazonCookies` using `os.MkdirTemp("", "itemize-amazon-auth-*")` (`0700` dir, `defer os.RemoveAll(tmpDir)` — eliminating the CWE-377 `/tmp` file-remove race in `amazon_auth.go:236-248`).
  6. Persists inside `commit` via hardened `replaceAmazonCookieSnapshot` (`0700` dir `Chmod`, `os.Lstat` symlink refusal on destination, temp file created inside target dir without pre-removing, `0600` atomic `os.Rename`).
- **`Disconnect`:** Resolves cookie path via `amazonCookieDestination`, returns `ErrNotConnected` if absent, otherwise removes **only** the cookie file (`~/.amazon-go/cookies-<account>.json`), preserving the persistent Chrome profile (`~/.itemize/amazon/<account>`) for faster re-login.
- **Retires Node/Playwright:** Deletes `exportAmazonCookiesWithPlaywright`, `writeAmazonCookieExportScript`, `resolvePlaywrightRoot`, and `npmRoot` (`amazon_auth.go:291-350, 397-578`).

### 5.5 Wave 2 Connector Plug-In Plan

Each Wave 2 retailer lands as one `connect.Connector` implementation with zero changes to `connect.Service` or `browserauth`:
- **`WalmartConnector` (Wave 2a — Verified & Shipped):**
  - `Ephemeral: true`, single-login (`SupportsAccounts: false`, `SupportsPaste: true`).
  - Launches to `https://www.walmart.com/orders`; waits until a `www.walmart.com` / `walmart.com` page target settles off auth/blocked routes (`/account/login`, `/account/signin`, `/account/verify*`, `/blocked`, etc.) while `identity.walmart.com` OTP flows complete undisturbed.
  - Passive `Storage.getCookies` filtered by RFC 6265 specificity (`www.walmart.com` > `.www.walmart.com` > `.walmart.com`, excluding host-only apex `walmart.com`, path-matched against both `/orchestra/cph/graphql/PurchaseHistoryV2` and `/orchestra/orders/graphql/getOrder` so history-only `/orchestra/cph` cookies cannot shadow root `/` cookies), dropping expired cookies and requiring `CID`, `SPID`, and `auth`.
  - Derives `request_profile.headers` (`user-agent`, `sec-ch-ua`, `sec-ch-ua-mobile`, `sec-ch-ua-platform`) from `Browser.getVersion`; validates live via `walmart-client-go/v2` `GetPurchaseHistory` inside an isolated `0700` temp directory (rejecting HTTP 200 GraphQL error payloads where `orderHistoryV2.orderGroups == nil` while accepting valid empty `[]` accounts, retrying up to 3 attempts while session/PX cookies settle), closes Chrome, then writes `~/.walmart-api/cookies.json` atomically (`0600`, symlink-refusing `credentials.WriteFileAtomic`) inside `commit` under a cross-process `AcquireWalmartCookieLease` (also used by `walmart.Provider` to copy `~/.walmart-api/cookies.json` into a per-call `0700` temp snapshot so `walmart-client-go`'s unconditional `Store.Save()` never clobbers a connect or resurrects a disconnected file).
  - `-paste` fallback accepts DevTools `Copy as cURL (bash)` (single/double/`$'...'` ANSI-C strings and `curl.exe`; rejecting Windows cmd `^"` syntax with an actionable `Copy as cURL (bash)` hint — capturing cookies, allowlisted `request_profile` headers, and optional `getOrder` GraphQL hash from `www.walmart.com`) or a raw `Cookie:` header, validates live via `GetPurchaseHistory`, and commits atomically (retiring external `walmart` CLI + `curl.txt`).
  - `Disconnect` checks parent directory existence, acquires the cross-process lease, refuses symlinks/non-regular files, and removes `~/.walmart-api/cookies.json` (`ErrNotConnected` if absent).
- **`TargetConnector` (Pending Spike):** Strictly `Ephemeral: true`; late-attach `Network.enable` (no `Runtime.enable`) after login to capture `api.target.com/.../history` → `targetgo.ParseSession` → `client.Check` → `targetgo.SaveSession`; `-paste` reuses `RunTargetSetSession`.
- **`HomeDepotConnector` (Pending Spike):** `Ephemeral: true`; passive `Storage.getCookies` until `THD_CUSTOMER` + Akamai `HttpOnly` cookies settle → `hdgo.DecodeCustomerCookie` + `HealthCheck` → atomic `0600` `~/.homedepot-api/cookies.json`.
- **`CostcoConnector` (Wave 2b — Verified & Shipped):**
  - `Ephemeral: true`, single-login (`SupportsAccounts: false`, `SupportsPaste: true`).
  - Launches to `https://www.costco.com/myaccount/#/app/all/orderhistory` with **zero page-level CDP attached during sign-in** while the user authenticates on `signin.costco.com` (Azure AD B2C + Akamai).
  - Once Chrome returns from sign-in to `www.costco.com`, attaches briefly via flattened `Target.attachToTarget` + `DOMStorage.getDOMStorageItems` (zero `Runtime.enable`, zero `Network.enable`, always detaching before returning) on `localStorage` (with `sessionStorage` fallback), harvesting MSAL `IdToken` + `RefreshToken` matching `costco-go`'s `ClientID` (`a3a5186b-7c89-4b4c-93a8-dd604e930757`) / `signin.costco.com` and active account, plus JWT `email` claim and optional numeric `preferredWarehouse`. Leaves `RefreshTokenExpiresAt` zero when MSAL omits `expiresOn` so `tokens.json` never records a bogus already-expired timestamp before `costco-go`'s first automatic refresh.
  - Validates live in memory against `costcogo.GraphQLEndpoint` (`OnlineOrdersQuery` via `httpsec.NewSafeClient`, zero global `COSTCO_TEST_CONFIG_PATH` mutation, retrying up to 3 attempts per token hash while MSAL settles), closes Chrome, then writes `~/.costco/tokens.json` and `~/.costco/config.json` atomically (`0600`, symlink-refusing `writeAtomicNoSymlink`, preserving any existing `warehouse_number`) inside `commit` under a cross-process `AcquireCostcoTokenLease` (also held by `costco.Provider` across `FetchOrders`/`GetOrderDetails`/`HealthCheck`, re-validating `LoadCostcoTokens` on the canonical `DefaultCostcoTokenPath()` under the lease before constructing `costco-go`'s client so `costco-go`'s token auto-save cannot resurrect a disconnected file or clobber a concurrent `connect`).
  - `-paste` fallback parses the DevTools `POST signin.costco.com/.../oauth2/v2.0/token` JSON response via `costcogo.ImportTokenResponse`, validates live, and commits atomically (retiring external `costco-cli`).
  - `Disconnect` checks parent directory existence, acquires the cross-process lease, refuses symlinks/non-regular files, removes `~/.costco/tokens.json` (`ErrNotConnected` if absent), and clears saved `email` in `~/.costco/config.json` (removing default-only configs while preserving any custom `warehouse_number`) so discovery/doctor cleanly see Costco as disconnected.

### 5.6 CLI Surface (`internal/cli/connect.go`)

```text
itemize connect <target> [-account <name>] [-browser <path>] [-paste] [-timeout 5m] [-json]
itemize disconnect <target> [-account <name>] [-json]
```

- **Signal handling:** Install `signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)` around `connect` / `amazon setup` / `-import-browser-profile` and invoke `connectSvc.CancelAllFlows(cleanupCtx)` on exit so `Ctrl-C` cleanly shuts down Chrome and deletes ephemeral cookie directories.
- **JSON output & stdout purity:**
  - In `-json` mode, route all `OnStatus` progress lines to `stderr` (or suppress) so `stdout` emits exactly one valid JSON document.
  - Errors use Itemize's existing `CommandErrorJSONOutput{Error: &StructuredError{Kind: ...}}` (`internal/cli/json_output.go:28-36, 253-258`) where cancellation maps to `Kind: "canceled"` (no bespoke `code` field).
- **Exit codes:** `0` success, `1` runtime/validation/browser error, `2` usage/flag error (`ExitCodeUsage`). User cancellation (closing Chrome mid-login or `Ctrl-C`) exits `0` in interactive human mode (matching `#181` `itemize init`) and exits `1` with `StructuredError.Kind: "canceled"` in `-json` or non-interactive mode.
- **Backwards compatibility:**
  - `itemize amazon setup -account <name>` delegates to `connect.Service` (`amazon`, requiring explicit `-account` as today and forwarding `-cookie-file`, `-skip-auth-check`) as a transitional alias to be removed in a future release.
  - `itemize amazon -import-browser-profile <dir>` delegates to `connect.Service` forwarding `ProfileDir`, `Account`, `CookieFile`, `Headless`, and `SkipValidation`.
  - `-playwright-root` remains parsed as a deprecated no-op printing a stderr notice (to be removed in a future release).
- **Telemetry hygiene:** Zero telemetry on `connect` / `disconnect` (matching `case "auth":` in `internal/cli/router.go:435-459` — no `InitTelemetry`, no Sentry `CaptureError`, zero risk of credential/browser-path leakage).

### 5.7 Future Web UI / `itemize serve` Contract (Out of Scope for Wave 1 PR; Zero-Rework Target)

When `#148` Phase 3 wires `connect.Service` into `internal/api/server.go`, it mounts under `/api/connect/*` behind `#182`'s planned loopback + DNS-rebinding + cross-site/CSRF security middleware (`internal/api/middleware/security.go`, planned in `#182`):
- `GET /api/connect/targets` → `200 OK` (`[]TargetDescriptor` with connection status, omitting host filesystem paths).
- `POST /api/connect/{target}/start` (`{ "account": string, "paste": string }`) → `202 Accepted` (`FlowSnapshot{State: "starting"}`). **Security boundary:** HTTP DTOs MUST NOT accept `BrowserPath`, `ProfileDir`, `CookieFile`, `Headless`, or `SkipValidation` (preventing local binary execution or arbitrary file read/overwrite over HTTP), and MUST strip `StorageLocation` from responses.
- `GET /api/connect/flows/{flowId}` → `200 OK` (`FlowSnapshot`, omitting `StorageLocation`).
- `DELETE /api/connect/flows/{flowId}` → `200 OK` | `404` (`ErrFlowNotFound`) | `409` (`ErrFlowNotCancellable`).
- `DELETE /api/connect/{target}` (`?account=<name>`) → `200 OK` | `404` (`ErrNotConnected`).
- `Server.Shutdown(ctx)` cancels the server-scoped flow context and awaits `connectService.CancelAllFlows(ctx)`.
- Paired with `#182`'s per-job client factory in `SyncService` (and lazy Monarch client resolution in `TransactionsHandler`), connecting Monarch from the Web UI takes effect on the very next sync with zero server restart.

---

## 6. 3-Sentence ADRs

1. **Pure-Go stdlib `--remote-debugging-pipe` CDP (`internal/adapters/browserauth/`) over TCP loopback CDP, Playwright, or `chromedp`/`go-rod`:** We will drive the user's already-installed Chromium browser via Chrome's `--remote-debugging-pipe` (inherited kernel pipes on FD 3/4 speaking `\x00`-delimited JSON-RPC) without `--remote-debugging-port`, `--enable-automation`, or `Runtime.enable`. This preserves `CGO_ENABLED=0` single-binary distribution, eliminates Node.js + 150 MB Chromium downloads, closes multi-user local loopback exposure (CWE-306) with zero listening TCP sockets, and cuts the CDP transport down to ~100 LOC of stdlib pipe framing. We rejected Playwright (forces Node + 150 MB download), loopback TCP `--remote-debugging-port` (exposes `/json/version` and `Storage.getCookies` to other local OS accounts without auth), and stock `chromedp`/`go-rod` (large dependency tree and default `--enable-automation` / `Runtime.enable` flags that trigger anti-bot loops).
2. **Separate `internal/application/connect.Service` from `internal/application/auth.Service` while sharing `credentials.Store`:** We will orchestrate Monarch and retailer connections in `connect.Service` (owning internal worker goroutines, normalized flow keys, and a mutex-serialized `StateCommitting` barrier for Web UI parity) while storing Monarch's cookie in `credentials.Store` under `KindSessionCookie` (`ProviderMonarch`) excluded from AI queries via `IsNonAIProvider`. This keeps AI `active_provider` selection and synthetic `"fakeoauth"` tests untouched while giving Monarch OS Keychain security immediately without rewriting retailer SDK file formats. We rejected merging retailers into `auth.Service` because AI auth assumes a single active model backend whereas retailers are multi-target, multi-account, and write SDK-owned files.
3. **Ship Wave 1 (Engine + Monarch + Amazon) before Wave 2 (`target`, `homedepot`, `walmart`, `costco`):** Wave 1 ships the shared CDP engine, Monarch Keychain storage, `connect.Service`, and the two empirically validated connectors (`monarch`, `amazon`), exposing `connect.Connector` for Wave 2 once live spike testing verifies the remaining four retailers. This immediately removes the two highest-friction onboarding hurdles (`MONARCH_COOKIE` DevTools copying and Amazon's Node/Playwright dependency) without blocking on unverified Akamai/PerimeterX edge cases. We rejected a monolithic 6-target PR because any capture quirk (such as Costco `Network.enable` vs `DOMStorage`) would churn the core review.

---

## 7. Atomic Slice Plan (Wave 1)

1. **Slice 1 — Monarch Keychain Storage, Resolution & Doctor Integration (~180 LOC core):**
   - `internal/infrastructure/credentials/store.go`: `KindSessionCookie`, `ProviderMonarch`, `Record.SessionCookie`, `HasSecret`/redaction updates, `IsNonAIProvider`, `SetActive`/`SetActiveRecord` guard, `GetWithInfo`, and fallback-file backend check isolation.
   - `internal/application/auth/service.go`: exclude `KindSessionCookie` / `IsNonAIProvider` from `Status` and guard `Logout` for `IsNonAIProvider`.
   - `internal/adapters/clients/clients.go`: `ResolveMonarchCookieWithStore`, `NewMonarchClientWithStore`, `NewMonarchClient` delegation, updated hints (`itemize connect monarch`, `session_id` — preserving `MONARCH_COOKIE` / `IsMonarchAuthError` invariants).
   - `internal/application/doctor/doctor.go` & `internal/cli/doctor.go`: extend `doctor.MonarchStatus` (source/store/expiry/shadow/fix-hint even on error) and filter non-AI records from `CheckLLM` fallback detection.
   - Isolate existing tests (`clients_test.go:246`, `lock_contention_test.go:99`) from host Keychain and update exact-hint assertions (`router_test.go`, `output_test.go`).
2. **Slice 2 — Pure-Go `browserauth` Pipe CDP Engine (~200 LOC core):**
   - `internal/adapters/browserauth/`: Chromium discovery, isolated `--user-data-dir` launcher (`launch_unix.go` using `--remote-debugging-pipe` + `cmd.ExtraFiles` FD 3/4 + `Setpgid`, `launch_windows.go` returning `ErrBrowserUnsupported`, fixed `cleanStaleChromiumSingletons`, stderr ring drain, concurrent `cmd.Wait()` during `ReadyWait`, `Browser.close` + process-group teardown, `ownsProfileDir` guard).
   - Pure-stdlib `\x00`-delimited pipe `CDPClient` (`Target.getTargets`, `Storage.getCookies`, `Browser.getVersion`, `Browser.close`, plus `Target.attachToTarget` / `CallSession` for `Network`/`DOMStorage` hooks in Wave 2, non-blocking `Events()`, `writeMu`, 64 MiB frame cap).
   - Unit tests against an in-process `os.Pipe()` mock CDP peer.
3. **Slice 3 — `connect.Service`, Monarch & Amazon Connectors, CLI & Docs (~340 LOC core):**
   - `internal/application/connect/`: normalized flow keys, non-blocking `Start`, `Wait`, mutex-serialized `StateCommitting` barrier, `CancelFlow`, bounded-wait `CancelAllFlows(ctx)`.
   - `internal/adapters/connect/`: `MonarchConnector` (browser + bounded `-paste` with cURL `$'...'` unescaping + CRLF rejection) and `AmazonConnector` (hardened CWE-377 temp dir + symlink check + `HeadlessChrome/` normalization, retiring Node/Playwright).
   - `internal/cli/connect.go`, `signal.NotifyContext` wiring, router wiring (`connect` / `disconnect`), `amazon setup` & `-import-browser-profile` delegation, and living docs.

---

## 8. Concrete Proof & Edge Cases Not to Miss

- **Automated proof (`go test ./... -race -cover`, ≥80% on new packages):**
  - Mock `os.Pipe()` CDP peer tests: `\x00`-delimited multi-megabyte payloads (>64 KiB) + 64 MiB cap enforcement, multiplexed `Call` / `CallSession` / `Events()`, unread `Events()` overflow never deadlocking `Call`, zero `Runtime.enable` calls sent, stderr pipe saturation never deadlocking, and `ownsProfileDir` guard preventing deletion of caller-supplied dirs.
  - `credentials.Store` tests: Monarch `Set`/`Get`/`GetWithInfo`/`Delete` never mutates AI `ActiveProvider`, is rejected by `SetActive`/`SetActiveRecord`, never appears in `auth.Service.Status` (while `"fakeoauth"` tests still pass), is cleanly rejected by `auth.Service.Logout` without misrouting unknown AI providers, and never leaks `SessionCookie` in `slog`, `String()`, or `RedactedStatus`.
  - `connect.Service` `-race` tests: `("amazon", "")` and `("amazon", "default")` normalize via `NormalizeAccount(req)` to the same flow key while legacy `-cookie-file`/`-import-browser-profile` remain distinct; 5th distinct flow returns `ErrTooManyFlows`; concurrent `CancelFlow` vs. `commit` barrier guarantees either zero write + canceled OR write completes + `CancelFlow` returns `ErrFlowNotCancellable`; concurrent `Disconnect` vs. active/committing flow cancels & awaits the flow before deleting so a disconnected target never gets overwritten afterward; `CancelAllFlows(ctx)` blocks until cleanup finishes.
  - `MonarchConnector` tests: verifies authenticated `app.monarch.com` host check (ignores `accounts.google.com`), RFC 6265 `.api.monarch.com` > `.monarch.com` dedup dropping expired & `app.monarch.com` Stripe/Datadog cookies, transient validation retry, failed validation leaving prior stored cookie untouched, `-paste` raw Cookie + `$'...'` cURL + CRLF rejection, and distinct `env` vs `config` `ShadowWarning` messages.
  - `AmazonConnector` tests: `HeadlessChrome/` normalization, fail-fast on `/ap/signin` under `-headless`, `domainMatchesAmazon` filtering, CWE-377 `0700` temp dir validation, symlink refusal on destination, and `amazon setup` / `-import-browser-profile` / `-cookie-file` parity.
  - `doctor` tests: expired Keychain Monarch session prints reconnect hint; expired `MONARCH_COOKIE` env var shadowing valid Keychain cookie surfaces `unset MONARCH_COOKIE` even on failure.
- **Live manual proof (built binary):**
  - `./itemize connect monarch` (confirm via `lsof -iTCP -sTCP:LISTEN -p <chrome-pid>` that Chrome opens **zero** listening TCP debug sockets, validating CWE-306 mitigation) → `./itemize doctor` (shows `source: keyring` + category count, zero `MONARCH_COOKIE` env var) → `./itemize connect amazon -account default` → `./itemize amazon -account default -dry-run -days 14 -max 1`.
- **3 edge cases a naive unit test would miss:**
  1. **Real Chrome 136+ with an already-running default Chrome window:** Launching with a distinct `--user-data-dir` + `--remote-debugging-pipe` must spawn an independent process answering `Browser.getVersion` on FD 3/4 (and opening zero TCP sockets) instead of delegating a tab to the running browser and exiting `0`.
  2. **Monarch Keychain shadowed by an expired `MONARCH_COOKIE` shell export:** `itemize connect monarch` and `itemize doctor` must explicitly warn and print `unset MONARCH_COOKIE` even when `CheckMonarch` fails on the expired env var.
  3. **Commit-boundary cancel race with non-context-aware SDK calls:** Calling `CancelFlow` (or `Ctrl-C`) while `amazon-go`'s context-free `HealthCheck()` is in flight must be serialized against `StateCommitting` so a canceled flow never writes credentials after `CancelFlow` returns success.

---

## 9. Living Docs & Help Text to Update (in Slice 3)

- `README.md` — Update Quickstart to lead with `itemize connect monarch` and zero-Playwright `itemize connect amazon` (removing `npm install playwright`).
- `docs/providers.md` — Replace Amazon Playwright install instructions with `itemize connect amazon`; document `itemize connect` / `disconnect`.
- `docs/configuration.md` — Document `itemize connect` / `disconnect` CLI flags, Monarch `env > config.yaml > keyring` precedence, and zero-telemetry boundary.
- `docs/troubleshooting.md:71` — Update Monarch expired-cookie recovery to `itemize connect monarch` (and fix `sessionid` → `session_id`).
- `docs/design-frictionless-onboarding.md:113-118,134,165` — Update Phase 2 notes from Playwright + `sessionid` to pure-Go CDP + `session_id` linking to this design.
- `AGENTS.md:47` — Add `itemize connect` / `disconnect`, fix `sessionid` → `session_id`, and add `internal/adapters/browserauth/`, `internal/adapters/connect/`, and `internal/application/connect/` to Architecture.
- `internal/cli/usage.go:106` & `internal/cli/flags.go:198` — Add `connect` / `disconnect` usage and update Amazon/Monarch hints.

---

## 10. Locked Product Decisions

1. **CLI command naming:** Unified `itemize connect <target>` + `itemize disconnect <target>`, keeping `itemize amazon setup` as a transitional alias (to be removed in a future release).
2. **Amazon `disconnect` profile cleanup:** Deletes only `~/.amazon-go/cookies-<account>.json`, preserving `~/.itemize/amazon/<account>` Chrome profile for faster re-login.
3. **Browser-closed / `Ctrl-C` exit code in CLI:** Exit `0` in interactive human mode (matching `#181` `itemize init`), exit `1` in `-json` or non-interactive mode (with `StructuredError.Kind: "canceled"`).
4. **Deprecated `-playwright-root` flag on `itemize amazon`:** Keep as a deprecated no-op with a stderr notice for now; remove in a future version.
