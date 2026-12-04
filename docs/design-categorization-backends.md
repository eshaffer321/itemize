# Design Plan: Provider-Agnostic Categorization Backend Architecture

**Related Issue:** [#147](https://github.com/eshaffer321/itemize/issues/147)  
**Evaluation Basis:** [decisions-api-evaluation.md](decisions-api-evaluation.md)  
**Status:** Proposed design (reviewed by two independent architecture passes prior to implementation)

---

## 1. Goal & Architectural Principle

Itemize currently couples its pure domain categorizer (`internal/domain/categorizer`) to OpenAI's chat-completions vocabulary (`ChatCompletionRequest`, `Messages`, `Temperature`, `ReasoningEffort`, `ResponseFormat`, `isReasoningModel`, and hardcoded `DefaultMaxBatchSize = 25`), while `internal/cli/doctor.go` and `internal/application/doctor/doctor.go` switch on concrete client types and provider names.

This design introduces a narrow, backend-agnostic domain contract (`categorizer.Backend`) and an adapter-layer operational spec table (`clients.BackendSpec`) so that:

- **`internal/domain/categorizer`** owns only pure categorization orchestration: deterministic rules, cache lookup/provenance/stale healing, category validation, buffered cache writes (persisted after classification succeeds), and review-flag evaluation. It knows nothing about HTTP, JSON schemas, prompts, OpenAI/Anthropic/Jev/Clef wire formats, or vendor model quirks.
- **Adding a new categorization provider** (OpenAI Decisions now; TypeSafe Jev, Cloudflare/Ollama Clef Flash, or a zero-LLM `rules-only` mode later) requires **one adapter package under `internal/adapters/clients/<provider>/` and one entry in the static ordered `backendSpecs` table in `internal/adapters/clients/backends.go`** — with zero edits to `domain/categorizer`, `doctor.go`, `cli/doctor.go`, `splitter`, or `sync` handlers.

---

## 2. Pure Domain Contract (`internal/domain/categorizer/`)

### 2.1 New Port & Value Types (`internal/domain/categorizer/backend.go`)

```go
package categorizer

import "context"

// Categorization source labels describing how an item was categorized.
const (
	SourceRule    = "rule"
	SourceCache   = "cache"
	SourceLLM     = "llm"
	SourceUser    = "user"
	SourceLearned = "learned"
	// SourceNone marks an item left unassigned by a zero-LLM (rules-and-review) backend.
	SourceNone = "none"
)

// BackendInfo describes static capabilities and provenance of a categorization backend.
type BackendInfo struct {
	Provider               string  // e.g. "openai", "openai-decisions", "anthropic", "claude-cli", "jev", "clef", "rules-only"
	Model                  string  // concrete model ID for cache provenance & display ("" for rules-only)
	DefaultReviewThreshold float64 // 0 => fall back to LowConfidenceThreshold (0.75)
	UsesExamples           bool    // false => Categorizer skips loading confirmed examples from cache
	DefaultExplicitReview  bool    // true => backend enables an explicit abstain/review option by default
}

// ClassifyRequest carries pure domain inputs for uncached, non-rule items.
type ClassifyRequest struct {
	Items               []Item
	Categories          []Category
	PromptHints         []string
	ExampleCandidates   []Example // validated confirmed user/learned pool; chunking adapters rank via SelectFewShotExamples
	MaxFewShotExamples  int       // 0 => disabled
	AllowExplicitReview bool      // true => backend may return NeedsReview=true via explicit abstain/review choice
	MaxBatchSize        int       // 0 => backend chooses its own optimal chunk size
}

// ItemDecision is a single backend classification aligned 1:1 with ClassifyRequest.Items.
type ItemDecision struct {
	CategoryID   string  // "" when abstained or unassigned
	CategoryName string
	Confidence   float64 // [0, 1]
	NeedsReview  bool    // explicit abstain (Decisions/Chat) or unassigned (rules-only)
	Source       string  // optional override (e.g. SourceNone); empty defaults to SourceLLM
}

// Usage captures provider token/call telemetry across all adapter chunks.
type Usage struct {
	InputTokens       int
	CachedInputTokens int
	OutputTokens      int
	APICalls          int
}

// ClassifyResponse holds 1:1 aligned decisions for ClassifyRequest.Items.
type ClassifyResponse struct {
	Decisions []ItemDecision
	Usage     Usage
	Model     string // optional concrete model reported by backend response
}

// Backend is the single pure domain port implemented by all categorization providers.
type Backend interface {
	Info() BackendInfo
	Classify(ctx context.Context, req ClassifyRequest) (*ClassifyResponse, error)
}
```

### 2.2 Pure Domain Helpers

1. **Export `SelectFewShotExamples(batch []Item, categories []Category, candidates []Example, limit int) []Example`** in `internal/domain/categorizer/examples.go`:
   - Keeps example selection in the domain layer while allowing chunking or per-item adapters (25-item Chat, 400-item Decisions, 1-item local models) to rank against the full validated `ExampleCandidates` pool *for each chunk or item*, avoiding dilution on 50+ item orders.
   - `Categorizer` only loads `ExampleCandidates` from `exampleProvider` / `cache.(ExampleProvider)` when `backend.Info().UsesExamples` is `true` and `maxFewShotExamples > 0`.
2. **Export `RetailerName(items []Item) string`**:
   - Extracts the first non-empty `Item.Provider` from `req.Items` without introducing redundant `OrderContext` structs.
3. **Export `ShortlistCategories(item Item, categories []Category, examples []Example, maxChoices int) (shortlisted []Category, truncated bool)`**:
   - Pure lexical + group-name + confirmed-example scoring for choice-capped backends (e.g., when a user has `>255` Monarch categories on OpenAI Decisions / Jev / Clef, or tight token budgets on small local models).
   - Operates strictly on real Monarch categories and enforces a floor of `min(len(categories), 2)` choices when `maxChoices > 0`; callers pinning an explicit-review sentinel pass `maxChoices - 1` (yielding `>= 1` real slot when `maxChoices >= 2`) and append the sentinel afterward so it can never be evicted. Strict two-choice backends cannot reserve a sentinel on top of that two-real-category floor and must handle a one-real-category plus sentinel budget separately.

### 2.3 `Categorizer` & `ChatBackend` (`categorizer.go` + `chat_backend.go`)

- **No import cycles**: Keep `ChatClient`, `ChatCompletionRequest`, `ChatCompletionResponse`, and `ChatBackend` inside `internal/domain/categorizer/chat_backend.go` (domain never imports `internal/adapters/...`).
- **Move OpenAI model sniffing out of domain**: Move `isReasoningModel` out of `internal/domain/categorizer/` into `internal/adapters/clients/openai/client.go`. `openai.Client.CreateChatCompletion` inspects `request.Model` internally (setting `reasoning_effort: "low"` and clearing custom `temperature` for GPT-5+ models, preserving `temperature: 0.1` for non-reasoning OpenAI-compatible servers).
- **Backward-compatible constructors**:
  - `NewCategorizerWithBackend(backend Backend, cache Cache) *Categorizer`: nil-safe on construction (returns an error in `CategorizeItems` only when `len(uncachedItems) > 0` and `backend == nil` or `backend.Classify` returns `(nil, nil)`). Preserves `c.Model = backend.Info().Model` **verbatim** (never overwrites `""` with `DefaultModel` for `rules-only`).
  - `NewCategorizer(client ChatClient, cache Cache, model string) *Categorizer`: wraps `client` in `NewChatBackend(client, model)` (also nil-safe on construction, preserving existing tests such as `reconciliation_test.go:863`).
- **Per-backend batch size**:
  - `c.maxBatchSize` defaults to `0` ("let backend pick optimal batch size": `ChatBackend` defaults `0 -> 25`, `openai.DecisionsClient` defaults `0 -> 400`, Workers AI Clef `-> 64`, Jev token-budgeted + `422` split).
  - `SetMaxBatchSize(n int)` sets `c.maxBatchSize = n` when `n > 0` and resets to `0` when `n <= 0`.
  - `ChatBackend.Classify` pre-allocates `decisions := make([]ItemDecision, len(req.Items))`, chunks at `batchSize`, checks `ctx.Err()` before each chunk, maps `decisions[start+j]` positionally, ignores extra hallucinated entries, and leaves missing entries unassigned (`CategoryID: ""`, `NeedsReview: true`).
  - `ChatBackend.buildPrompt` includes `RetailerName(chunk)` when non-empty and adds optional `"needs_review": bool` guidance **only** when `req.AllowExplicitReview` is `true` (preserving all existing non-explicit-review prompt tests).
- **Review threshold & explicit review configuration on `Categorizer`**:
  - `Categorizer.SetReviewThreshold(t float64)` + `Categorizer.ReviewThreshold() float64`: precedence is `override (> 0)` > `backend.Info().DefaultReviewThreshold (> 0)` > `LowConfidenceThreshold (0.75)`.
  - `Categorizer.SetAllowExplicitReview(bool)`: overrides `backend.Info().DefaultExplicitReview` (in production wiring, `BackendSpec.Build` also passes `cfg.Categorizer.ExplicitReview` into backends whose default threshold depends on explicit-review mode so `Info().DefaultReviewThreshold` matches).
- **Strict cache write policy in `Categorizer.CategorizeItems`**:
  - **Never write to cache** when `cat.CategoryID == ""`, `cat.NeedsReview == true`, or `cat.Source == SourceNone`. Caching an explicit-review fallback would silently drop the `NeedsReview` flag on the next run because `item_category_cache` stores category mappings, not abstention state. When the user later edits or approves the item in interactive review or `itemize learn`, `SourceUser`/`SourceLearned` persists it cleanly.
  - For cached valid guesses, record model provenance from `resp.Model` if non-empty, otherwise `backend.Info().Model`.
- **Safe `IsLowConfidence(cat ItemCategorization, threshold float64) bool`**:
  ```go
  if threshold <= 0 {
      threshold = LowConfidenceThreshold
  }
  switch cat.Source {
  case SourceRule, SourceUser, SourceLearned:
      return false
  case SourceCache:
      if cat.CacheSource != SourceLLM {
          return false // user, learned, or legacy untyped cache entry
      }
  case SourceNone:
      return true
  case SourceLLM:
      // evaluate below
  default:
      return false
  }
  return cat.NeedsReview || cat.Confidence < threshold || strings.TrimSpace(cat.CategoryID) == ""
  ```
  Rules, user overrides, learned entries, and confirmed cache hits are unconditionally immune (even if a stale `NeedsReview` bit were present), while `SourceNone` is always flagged and `SourceLLM` / unconfirmed `cache:llm` entries respect `NeedsReview`, `Confidence < threshold`, and missing `CategoryID`.

---

## 3. Adapter Operational Contract, Retries & Static Spec Table (`internal/adapters/clients/`)

### 3.1 Leaf Retry Package (`internal/adapters/clients/llmretry/retry.go`)

- **Why a leaf package:** `internal/adapters/clients` imports concrete adapter subpackages (`openai`, `anthropic`, `claudecli`, future `jev`), so adapter subpackages cannot import `clients`. `llmretry` imports only `llmerr` and stdlib.
- **Per-HTTP-chunk granularity:** Expose generic `Do[T any](ctx context.Context, logger *slog.Logger, fn func(context.Context) (T, error)) (T, error)` called **inside each HTTP adapter around individual HTTP requests**, never wrapping an entire multi-chunk `Backend.Classify` call (so a transient `429` on chunk 3 of a 75-item order never discards chunks 1–2, and Jev `422` adaptive splitting stays intact).
- `clients/retry.go` (`RetryingChatClient`) delegates directly to `llmretry.Do` so retry logic is not duplicated.
- **Terminal `429` handling (`internal/adapters/clients/llmerr/error.go`)**: Update `APIError.IsRetryable()` to return `false` for HTTP `429` when `Code` or `Type` indicates quota/billing/daily exhaustion (`insufficient_quota`, `credit_balance_exhausted`, `daily_limit_exceeded`). Every HTTP adapter must return `*llmerr.APIError` on non-2xx responses so string-fallback heuristics never misclassify terminal 429s as retryable.

### 3.2 Adapter Diagnostic Contract & Static `backendSpecs` (`internal/adapters/clients/backends.go`)

```go
// DiagnosticBackend extends categorizer.Backend with operational status & zero-token health checks.
// Concrete adapter subpackages implement these methods structurally without importing clients.
type DiagnosticBackend interface {
	categorizer.Backend
	Endpoint() string                         // sanitized custom URL, or "" for default hosted endpoints
	CheckOffline() (detail string, err error) // honest offline status (e.g. "key configured (offline)", "CLI found (offline)", "no model required")
	HealthCheck(ctx context.Context) error    // zero-token check (1-item sample probe uses Backend.Classify directly)
}

type BackendSpec struct {
	Name         string
	AutoDetect   bool
	IsConfigured func(cfg *config.Config) bool
	Build        func(cfg *config.Config, logger *slog.Logger) (DiagnosticBackend, []string, error)
	FixHint      func(cfg *config.Config) string // callable even when Build() fails!
}
```

- Ordered slice `backendSpecs []BackendSpec` (no mutable global `init()` registry, no `Priority` integers):
  1. `"openai"` (`AutoDetect: true`) — `IsConfigured` returns `true` whenever `OPENAI_API_KEY` is set **or** `OPENAI_BASE_URL` is non-empty (`isCustom || err != nil`) so invalid `OPENAI_BASE_URL` values surface their exact validation error + `FixHint` instead of falling through to `"no LLM API key configured"`.
  2. `"anthropic"` (`AutoDetect: true`) — preserves exact `bothKeysWarningMsg` / `baseURLAndAnthropicWarningMsg` when colliding with `openai`, and emits a generic multi-provider warning for any other auto-detect collision.
  3. `"openai-decisions"` (`AutoDetect: false`) — explicit opt-in via `CATEGORIZER_PROVIDER=openai-decisions`.
  4. `"claude-cli"` (`AutoDetect: false`) — explicit opt-in via `CATEGORIZER_PROVIDER=claude-cli`.
- **Selection API**:
  - `SelectBackend(cfg *config.Config, logger *slog.Logger) (backend DiagnosticBackend, warnings []string, fixHint string, err error)` resolves `cfg.Categorizer.Provider` / `CATEGORIZER_PROVIDER`, always returning an actionable `fixHint` even when `Build()` fails, and preserving `"no LLM API key configured"` and `"unknown categorizer provider"` phrases for `telemetry.ClassifyErrorKind`.
  - Export `CategorizerFixHint(cfg *config.Config) string` backed by `backendSpecs` so `doctor.go` never carries a hardcoded `switch provider` and existing stubbed `doctor_test.go` tests continue passing.
  - Keep `SelectLLM(cfg)` as a thin compatibility wrapper where possible; migrate `internal/cli/doctor.go` and `internal/cli/router.go` (`buildSyncTelemetryMeta`) to `SelectBackend`.
  - Keep `Endpoint()` returning `""` for default hosted endpoints (`https://api.openai.com/v1`, `https://api.anthropic.com/v1`) so existing `doctor` output assertions remain unchanged.

---

## 4. Concrete Adapters & Upgrade Blueprints

### 4.1 OpenAI Decisions Adapter (`internal/adapters/clients/openai/decisions.go`)

- **Transport & Wire Sharing**:
  - Dedicated `http.Client{Timeout: 60 * time.Second}` (400-question baskets can exceed Chat's 30s timeout).
  - Reuses `Client.endpointURL("/decisions")`, Bearer auth, redirect guard, `sanitizeTransportError`, and `parseAPIError`.
  - Exposes low-level `CreateDecisions(ctx, DecisionsRequest) (*DecisionsResponse, error)` and `ParseDecisionsResponse` (retaining raw `Probabilities` and `Margin`) so any future benchmark harness can reuse wire parsing without duplicating JSON logic.
- **Model Resolution**:
  - Reads `cfg.OpenAI.DecisionsModel` / `OPENAI_DECISIONS_MODEL` (default `"gpt-6-luna"`), independent of `cfg.OpenAI.Model` so existing users with `openai.model: gpt-4o-mini` in `config.yaml` do not break when trying `CATEGORIZER_PROVIDER=openai-decisions`.
  - Validates `gpt-6-luna` on the default `api.openai.com` endpoint while allowing arbitrary model strings on custom `OPENAI_BASE_URL` proxies/tests.
- **Capabilities & Defaults**:
  - `Info()` reports `{Provider: "openai-decisions", Model: model, UsesExamples: true, DefaultExplicitReview: true}` with a mode-matched `DefaultReviewThreshold` from [#147 eval](decisions-api-evaluation.md):
    - **`0.46`** when explicit review is enabled (`DefaultExplicitReview: true`, matching the `0.455` calibration for `full+explicit_review`).
    - **`0.70`** when explicit review is explicitly disabled (`categorizer.explicit_review: false`, matching the `0.695` calibration for `full`).
  - Chunks `req.Items` at `400` (or `req.MaxBatchSize` when `0 < req.MaxBatchSize < 400`), calling `llmretry.Do` per chunk.
  - **2–255 choice bounds & `len(req.Categories) < 2` policy**:
    - OpenAI Decisions requires **2–255 choices** per `choice` question; the adapter must **never** send `< 2` choices to `/v1/decisions`.
    - When `len(req.Categories) == 0`: return an error (`no active Monarch categories`).
    - When `len(req.Categories) == 1` and `req.AllowExplicitReview == true`: pairing `[cat_0, "__itemize_needs_review__"]` yields 2 valid choices so the request succeeds and can still flag an off-category item.
    - When `len(req.Categories) == 1` and `req.AllowExplicitReview == false`: policy choice to finalize before Phase 3 implementation — either **(a) local short-circuit** assigning the sole eligible category with `Confidence: 1.0` and `APICalls: 0` (matching Chat's single-choice outcome at zero token cost), or **(b) reject with a clear error** requiring `>= 2` active categories when explicit review is disabled. (Default preference: **(a)**, applied consistently across 2–255 choice backends.)
    - When `len(req.Categories) > maxRealChoices` (`255`, or `254` if `req.AllowExplicitReview` is `true`): applies `categorizer.ShortlistCategories` per item (`maxRealChoices >= 1`), then appends `"__itemize_needs_review__"` when enabled so total choices stay in `[2, 255]`.
  - Uses compact choice definitions (`value: cat.ID`, `description: cat.Name`) to minimize input-token choice-repetition cost.
- **Explicit Review Sentinel (`"__itemize_needs_review__"`)**:
  - Collision-safe sentinel value added when `req.AllowExplicitReview` is `true`.
  - When `"__itemize_needs_review__"` wins, scans `probabilities[]` for the highest-probability valid Monarch category so Monarch still receives a sensible split candidate **and** sets `NeedsReview: true` (if `probabilities[]` has no valid category, returns `CategoryID: "", Confidence: 0, NeedsReview: true`).
- **Diagnostics**: `Endpoint()` returns sanitized custom URL (or `""` for default); `CheckOffline()` checks key/baseURL status; `HealthCheck(ctx)` runs zero-token `GET /models` (and `itemize doctor` can optionally support `-probe` calling `backend.Classify` on a 1-item sample).

### 4.2 Anthropic Claude 5+ Readiness (`internal/adapters/clients/anthropic/client.go`)

- Parse Claude major version accurately after optional model family prefix (`claude-haiku-5-5` -> major `5`, `claude-haiku-4-5` -> major `4`, never matching `"5"` in `4-5` or `3-5`).
- For Claude 5+ (`major >= 5`): omit `temperature` (locked on Haiku 5.5) and omit the trailing `"{"` assistant prefill (rejected with HTTP 400).
- In `parseMessagesResponse`, when assistant prefill was omitted (`!prefilled`) and `ResponseFormat.Type == "json_object"`, strip optional markdown code fences / prose around the JSON object before returning content to `ChatBackend`.

### 4.3 Future Extension Blueprints (1 Package + 1 `BackendSpec` Each)

1. **TypeSafe Jev (`internal/adapters/clients/jev/`)**:
   - Config: `JevConfig{APIKey, Model, BaseURL}` (`TYPESAFE_API_KEY`, `JEV_MODEL` default `"jev-latest"`).
   - `Classify`: calls `POST /v1/systemone` with shared `state` + `questions` map (`type: "choice"`, `criteria`, `<= 255` choices via `ShortlistCategories` when needed). Estimates token budget (`<= 64k` / `<= 32k` per question) and catches HTTP `422 max_tokens_exceeded` inside the adapter to dynamically halve the sub-batch and retry cleanly; derives confidence from `probabilities` (`P_max` or calibrated threshold).
2. **Cloudflare / Ollama Clef Flash (`internal/adapters/clients/clef/`)**:
   - Supports either local Ollama `POST /v1/systemone` (`clef-flash`, 16K ctx) or Cloudflare Workers AI (`ACCOUNT_ID` + Bearer token, `64` questions/call max, envelope unwrapping, terminal `429` daily-neuron cap).
3. **Zero-LLM Rules-and-Review (`internal/adapters/clients/rulesonly/`)**:
   - `AutoDetect: false`, `Model: ""`, `UsesExamples: false`, `DefaultExplicitReview: true`.
   - `Classify` returns `ItemDecision{CategoryID: "", Confidence: 0, NeedsReview: true, Source: categorizer.SourceNone}` for every uncached item with zero network calls.
   - `CheckOffline()` returns `"rules-only mode (no model required)"`; `HealthCheck` returns `nil`.

---

## 5. Configuration & Downstream Wiring Checklist

### 5.1 Configuration (`internal/infrastructure/config/config.go`)

- `CategorizerConfig`:
  - `ReviewThreshold *float64` (`yaml:"review_threshold"`, env `CATEGORIZER_REVIEW_THRESHOLD`) — validated in `(0, 1]` (`NaN`, `Inf`, `<= 0`, `> 1` rejected with an explicit config error; invalid env float appends a warning to `LoadWarning` without clobbering prior warnings).
  - `ExplicitReview *bool` (`yaml:"explicit_review"`, env `CATEGORIZER_EXPLICIT_REVIEW`).
- `OpenAIConfig`:
  - `DecisionsModel string` (`yaml:"decisions_model"`, env `OPENAI_DECISIONS_MODEL`).
- Wire all new env vars consistently in **both** `LoadFromEnv()` and `LoadOrEnv_WithPath()`.

### 5.2 Downstream Propagation & Edge-Case Fixes

1. **`ReviewThreshold` propagation** (eliminating hardcoded `0.75` assumptions):
   - Expose `Categorizer.ReviewThreshold() float64` and `Clients.ReviewThreshold float64`.
   - Thread `ReviewThreshold float64` into `handlers.SyncMetadataConfig` (`ShouldReviewOrder`), `handlers.ReviewPolicy` (`-review-low`), `handlers.ReviewRequest`, `sync.OrderReport`, `sync.Result`, `sync.MultiRunResult`, `cli/output.go` (`formatItemLine`, `FprintSyncSummary`), and `cli/sync_all.go` (`fprintCombinedSyncSummaryAt`). Default `<= 0` to `categorizer.LowConfidenceThreshold` (`0.75`) so all existing callers/tests remain compatible.
2. **`NeedsReview`, `CacheSource`, and `SourceNone` persistence & display**:
   - Add `NeedsReview bool` and `CacheSource string` to `storage.OrderItem` (stored inside existing `items_json` column — no SQLite migration needed).
   - Update `internal/application/sync/recording.go`: persist `NeedsReview` & `CacheSource`; set `Unmapped = cats[i].CategoryID == "" && cats[i].Source != ""` so `SourceNone` items are never misread by `reconciliation.go` as having a category ID equal to their retailer category.
   - Update `internal/application/sync/reconciliation.go` (`recordCategorizations`) and `internal/application/sync/amazon_returns.go` (`:242`) to preserve `NeedsReview`, `CacheSource`, and `CategoryID`.
   - Update `internal/application/sync/handlers/review.go` (`applyReviewEdits`) and `internal/cli/review.go` (`edit`) to explicitly clear `NeedsReview = false` on user confirmation/edit.
   - Add `Unassigned int` to `sync.SourceCounts`; tally `SourceNone` in `tallyReportSources` and `sync/multi.go`; render `[unassigned]` in `formatItemLine`, `formatSplitMeta`, `FprintSyncSummary`, and `fprintCombinedSyncSummaryAt`.
3. **Empty-`CategoryID` safety on mixed or unassigned orders (`splitter.go`, `handlers`, `cli/review.go`)**:
   - In `splitter.BuildSplitResult` and `CreateSplits` / `GetSingleCategoryInfo`: never emit a `*monarch.TransactionSplit` with `CategoryID == ""`. When all items are unassigned, format notes under `"Unassigned:\n..."` (not `":\n..."`); on mixed mapped + unassigned items, return `Splits = nil, CategoryID = "", CategoryName = ""` with clean grouped notes (and let non-interactive sync fall back to notes-only + `NeedsReview = true` rather than sending an invalid split to Monarch).
   - In `internal/cli/review.go`: fix `proposalSplits` to preserve `CacheSource` + `NeedsReview`, label `""` as `"(unassigned)"`, compute per-category preview totals proportionally when `len(res.Splits) == 0 && len(byCat) > 1`, display `"(unassigned)"` in `edit`, and block `[a]pprove` while any item still has `CategoryID == ""` (requiring `[e]dit`, `[s]kip`, or `[q]uit`).
4. **`doctor` formatting (`internal/application/doctor/doctor.go`)**:
   - Render `llmStatus.Provider` without trailing `()` when `llmStatus.Model == ""` (`rules-only`).
   - Use `llmStatus.OfflineDetail` directly without assuming `"key configured (offline)"`.
   - Add `FixHint string` to `doctor.LLMStatus` (populated from `SelectBackend`), falling back to `clients.CategorizerFixHint(cfg)` when empty so existing stubbed `doctor_test.go` cases remain green.

---

## 6. Phased Implementation Plan

- **Phase 1 — Domain Contract, Retry Leaf, & Downstream Safety:**
  - Add `backend.go`, `chat_backend.go`, `SourceNone`, `SelectFewShotExamples`, `RetailerName`, `ShortlistCategories` in `internal/domain/categorizer/`.
  - Move `isReasoningModel` to `internal/adapters/clients/openai/client.go`; prep `anthropic/client.go` for Claude 5+.
  - Extract `internal/adapters/clients/llmretry/retry.go` and terminal-429 `llmerr.APIError.IsRetryable()`.
  - Propagate `ReviewThreshold`, `NeedsReview`, `CacheSource`, `SourceNone`, and empty-`CategoryID` guards across `storage.OrderItem`, `splitter`, `sync`, `handlers`, `cli/review.go`, and `cli/output.go`.
- **Phase 2 — Static `[]BackendSpec`, `DiagnosticBackend`, & `doctor` Migration:**
  - Implement `internal/adapters/clients/backends.go` (`DiagnosticBackend`, `backendSpecs`, `SelectBackend`, `CategorizerFixHint`).
  - Migrate `internal/cli/doctor.go`, `internal/application/doctor/doctor.go`, and `internal/cli/router.go` off concrete type switches.
- **Phase 3 — `openai-decisions` Adapter & Config:**
  - Implement `internal/adapters/clients/openai/decisions.go` (`CATEGORIZER_PROVIDER=openai-decisions`, `OPENAI_DECISIONS_MODEL`, explicit review fallback).
  - Expose low-level `CreateDecisions` / `ParseDecisionsResponse` wire helpers.
  - Wire new config keys/env vars and update `docs/configuration.md` + `AGENTS.md`.
- **Phase 4 — Follow-Up Extensions (Separate PRs as Needed):**
  - `rules-only`, `jev`, and `clef` adapters drop straight into `internal/adapters/clients/<provider>/` + `backendSpecs`.

### Verification Strategy per Phase
- Mandatory TDD for any behavior fix (`NeedsReview` reconciliation, empty-`CategoryID` mixed splits, terminal-429 non-retry).
- Unit tests (`httptest.Server`) for `ChatBackend`, `DecisionsClient` (chunking at 400, shortlist >254, `"__itemize_needs_review__"` fallback, array `probabilities`, retries), `SelectBackend`, `doctor`, `splitter`, `cli/review`, and `config` precedence.
- Run `go test -race ./...`, `go test -cover ./...` (80%+ target), `go vet ./...`, and safe `./itemize doctor -offline` / `-dry-run` checks.
