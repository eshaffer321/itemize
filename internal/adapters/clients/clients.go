package clients

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	openaiclient "github.com/eshaffer321/itemize/internal/adapters/clients/openai"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/logging"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

const (
	providerOpenAI                = "openai"
	providerOpenAIDecisions       = "openai-decisions"
	providerChatGPT               = "chatgpt"
	providerOpenRouter            = "openrouter"
	providerAnthropic             = "anthropic"
	providerGemini                = "gemini"
	providerClaudeCLI             = "claude-cli"
	providerAgyCLI                = credentials.ProviderAgyCLI
	providerOllama                = "ollama"
	providerLMStudio              = "lmstudio"
	defaultAnthropicModel         = "claude-haiku-4-5"
	defaultClaudeCLIModel         = defaultAnthropicModel
	defaultAgyCLIModel            = "default"
	defaultGeminiModel            = "gemini-3.5-flash-lite"
	defaultGeminiBaseURL          = "https://generativelanguage.googleapis.com/v1beta/openai"
	geminiChatTimeout             = 120 * time.Second
	bothKeysWarningMsg            = "both OPENAI_API_KEY and ANTHROPIC_API_KEY are set; defaulting to openai. Set CATEGORIZER_PROVIDER=anthropic to pick Claude."
	baseURLAndAnthropicWarningMsg = "both OPENAI_BASE_URL and ANTHROPIC_API_KEY are set; defaulting to openai. Set CATEGORIZER_PROVIDER=anthropic to pick Claude."

	// MonarchCookieFixHint is the actionable instruction shown when Monarch rejects the active session cookie.
	MonarchCookieFixHint = "run 'itemize connect monarch' (or copy a fresh Cookie header from app.monarch.com GraphQL requests into MONARCH_COOKIE)"
	// MonarchCookieSetHint is shown when no Monarch session cookie is configured.
	MonarchCookieSetHint = `run 'itemize connect monarch' (or set MONARCH_COOKIE="session_id=...; csrftoken=...")`
	// MonarchSavedSessionFixHint is shown when a credential-store Monarch session is expired or rejected.
	MonarchSavedSessionFixHint = "run 'itemize connect monarch' to refresh your saved Monarch session"
)

// ErrMonarchNotConfigured indicates that no Monarch session cookie is configured
// in the environment, config.yaml, or credential store.
var ErrMonarchNotConfigured = errors.New("monarch cookie not set")

// ErrMonarchAuth indicates that Monarch rejected the configured session cookie
// (HTTP 401/403 or expired session) or that MONARCH_COOKIE is missing.
var ErrMonarchAuth = errors.New("monarch session expired or rejected (MONARCH_COOKIE)")

// ErrMonarchUpstream indicates a non-authentication Monarch API request failure.
var ErrMonarchUpstream = errors.New("monarch API request failed")

type monarchUpstreamError struct {
	action string
	err    error
}

func (e *monarchUpstreamError) Error() string {
	return fmt.Sprintf("failed to %s: %v", e.action, e.err)
}

func (e *monarchUpstreamError) Unwrap() []error {
	return []error{ErrMonarchUpstream, e.err}
}

// WrapRawMonarchAuth wraps raw Monarch auth errors with ErrMonarchAuth while
// leaving already-wrapped auth errors and non-auth errors untouched.
func WrapRawMonarchAuth(err error) (error, bool) {
	if err == nil {
		return nil, false
	}
	if errors.Is(err, ErrMonarchAuth) {
		return err, true
	}
	if IsRawMonarchAuthError(err) {
		return fmt.Errorf("%w: %w", ErrMonarchAuth, err), true
	}
	return err, false
}

// WrapMonarchError wraps an error returned by a Monarch API call so auth failures
// carry ErrMonarchAuth (naming MONARCH_COOKIE explicitly) and non-auth failures
// carry ErrMonarchUpstream while naming the Monarch operation that failed.
func WrapMonarchError(action string, err error) error {
	if err == nil {
		return nil
	}
	if wrapped, ok := WrapRawMonarchAuth(err); ok {
		return wrapped
	}
	return &monarchUpstreamError{action: action, err: err}
}

// IsRawMonarchAuthError reports whether an error returned directly by monarch-go
// indicates an unauthenticated or expired Monarch session. Note that monarch-go's
// internal transport returns its own "not authenticated" / "session expired"
// error values distinct from pkg/monarch sentinels, so both are checked.
func IsRawMonarchAuthError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrMonarchAuth) || monarch.IsAuthError(err) {
		return true
	}
	var apiErr *monarch.Error
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "not authenticated") ||
		strings.Contains(lower, "session expired") ||
		strings.Contains(lower, "multi-factor authentication required") ||
		strings.Contains(lower, "login failed")
}

// IsMonarchAuthError reports whether err is a Monarch authentication/cookie error
// (as opposed to a retail provider authentication error).
func IsMonarchAuthError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrMonarchAuth) {
		return true
	}
	lower := strings.ToLower(err.Error())
	if !strings.Contains(lower, "monarch") {
		return false
	}
	return strings.Contains(lower, "not authenticated") ||
		strings.Contains(lower, "session expired") ||
		strings.Contains(lower, "cookie not set") ||
		strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "401") ||
		strings.Contains(lower, "403")
}

// LLMClient combines ChatClient with a zero-token HealthCheck for diagnostics.
type LLMClient interface {
	categorizer.ChatClient
	HealthCheck(ctx context.Context) error
}

type Clients struct {
	Monarch             *monarch.Client
	Categorizer         *categorizer.Categorizer
	ExcludeCategories   []string
	SyncTag             string
	SyncTagColor        string
	ReviewLowConfidence *bool
	IncludeOrderLinks   *bool
	ReviewThreshold     float64
}

// WithoutPersistentCache returns a shallow copy of c whose Categorizer uses a
// fresh in-memory cache instead of a shared persistent cache, avoiding both
// SQLite cache reads/writes and mutations to shared Clients across jobs.
func (c *Clients) WithoutPersistentCache() *Clients {
	if c == nil {
		return nil
	}
	cp := *c
	cp.ExcludeCategories = slices.Clone(c.ExcludeCategories)
	if c.ReviewLowConfidence != nil {
		v := *c.ReviewLowConfidence
		cp.ReviewLowConfidence = &v
	}
	if c.IncludeOrderLinks != nil {
		v := *c.IncludeOrderLinks
		cp.IncludeOrderLinks = &v
	}
	if c.Categorizer != nil {
		cp.Categorizer = c.Categorizer.WithCache(categorizer.NewMemoryCache())
	}
	return &cp
}

// ClientOptions configures optional dependencies when constructing Clients.
type ClientOptions struct {
	Cache  categorizer.Cache
	Logger *slog.Logger
	Store  credentials.Store
	// SIWCRefresh is optionally shared across per-job calls using the same Store
	// so ChatGPT SIWC refresh serialization and unpersisted rotated-token recovery
	// survive across sync-job boundaries.
	SIWCRefresh *openaiclient.SIWCRefreshState
}

// NewClientsWithOptions builds Monarch and categorizer clients with optional
// persistent cache, credential store, and structured logger injection.
func NewClientsWithOptions(cfg *config.Config, opts ClientOptions) (*Clients, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	if err := config.ValidateReviewThreshold(cfg.Categorizer.ReviewThreshold); err != nil {
		return nil, err
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	store := opts.Store
	if store == nil {
		store = credentials.DefaultStore(logger)
	}

	mClient, err := NewMonarchClientWithStore(cfg, store, opts.Logger)
	if err != nil {
		return nil, err
	}

	resolveStore := store
	if opts.SIWCRefresh != nil {
		snap := newStoreSnapshot(store)
		snap.siwcRefresh = opts.SIWCRefresh
		resolveStore = snap
	}
	backend, warnings, _, err := SelectBackendWithStore(cfg, resolveStore, logger)
	if err != nil {
		return nil, err
	}
	for _, w := range warnings {
		logger.Warn(w)
	}

	cache := opts.Cache
	if cache == nil {
		cache = categorizer.NewMemoryCache()
	}

	rules, err := CompileCategorizerRules(cfg.Categorizer.Rules)
	if err != nil {
		return nil, fmt.Errorf("invalid categorizer rules: %w", err)
	}

	cat := categorizer.NewCategorizerWithBackend(backend, cache)
	cat.SetPromptHints(cfg.Categorizer.PromptHints)
	cat.SetRules(rules)
	if cfg.Categorizer.MaxFewShotExamples != nil {
		cat.SetMaxFewShotExamples(*cfg.Categorizer.MaxFewShotExamples)
	}
	if cfg.Categorizer.ReviewThreshold != nil {
		cat.SetReviewThreshold(*cfg.Categorizer.ReviewThreshold)
	}
	if cfg.Categorizer.ExplicitReview != nil {
		cat.SetAllowExplicitReview(*cfg.Categorizer.ExplicitReview)
	}

	syncTag := strings.TrimSpace(cfg.GetAPIKey(cfg.Monarch.SyncTag, "MONARCH_SYNC_TAG"))
	syncTagColor := modelOrDefault(
		strings.TrimSpace(cfg.GetAPIKey(cfg.Monarch.SyncTagColor, "MONARCH_SYNC_TAG_COLOR")),
		config.DefaultSyncTagColor,
	)
	reviewLowConf := cfg.Monarch.IsReviewLowConfidenceEnabled()
	includeOrderLinks := cfg.Monarch.IsIncludeOrderLinksEnabled()

	return &Clients{
		Monarch:             mClient,
		Categorizer:         cat,
		ExcludeCategories:   append([]string(nil), cfg.Categorizer.ExcludeCategories...),
		SyncTag:             syncTag,
		SyncTagColor:        syncTagColor,
		ReviewLowConfidence: &reviewLowConf,
		IncludeOrderLinks:   &includeOrderLinks,
		ReviewThreshold:     cat.ReviewThreshold(),
	}, nil
}

// CompileCategorizerRules validates and compiles config-level categorization rules.
func CompileCategorizerRules(cfgRules []config.CategorizationRule) ([]categorizer.Rule, error) {
	if len(cfgRules) == 0 {
		return nil, nil
	}
	specs := make([]categorizer.RuleSpec, len(cfgRules))
	for i, r := range cfgRules {
		specs[i] = categorizer.RuleSpec{
			Exact:    r.Exact,
			Contains: r.Contains,
			Regex:    r.Regex,
			Provider: r.Provider,
			Category: r.Category,
		}
	}
	return categorizer.CompileRules(specs)
}

// EligibleCategories filters Monarch categories down to active, non-excluded
// expense categories (dropping income/transfer groups) suitable for retail item
// categorization. Same rules the sync orchestrator applies.
func EligibleCategories(categories []*monarch.TransactionCategory, excluded []string) []categorizer.Category {
	excludeSet := make(map[string]struct{}, len(excluded))
	for _, name := range excluded {
		if key := strings.ToLower(strings.TrimSpace(name)); key != "" {
			excludeSet[key] = struct{}{}
		}
	}

	result := make([]categorizer.Category, 0, len(categories))
	for _, cat := range categories {
		if cat == nil || cat.IsDisabled {
			continue
		}
		var groupName string
		if cat.Group != nil {
			groupType := strings.ToLower(strings.TrimSpace(cat.Group.Type))
			if groupType == "income" || groupType == "transfer" {
				continue
			}
			groupName = strings.TrimSpace(cat.Group.Name)
		}
		if _, isExcluded := excludeSet[strings.ToLower(strings.TrimSpace(cat.Name))]; isExcluded {
			continue
		}
		result = append(result, categorizer.Category{ID: cat.ID, Name: cat.Name, GroupName: groupName})
	}
	return result
}

// MonarchCookieResolution describes a resolved Monarch session cookie and its precedence source.
type MonarchCookieResolution struct {
	Cookie            string
	Source            string    // CredentialSourceEnv | CredentialSourceConfig | CredentialSourceAuthStore | ""
	ExpiresAt         time.Time // populated when Source == CredentialSourceAuthStore and recorded
	StoreInfo         credentials.StoreInfo
	HasConfigOverride bool // true when cfg.Monarch.Cookie is also set (relevant when Source == env)
}

// ResolveMonarchCookieWithStore resolves the Monarch session cookie following
// env (MONARCH_COOKIE) > config.yaml (monarch.cookie) > credentials.Store precedence.
// Non-NotFound store errors fail closed rather than looking like a missing cookie.
func ResolveMonarchCookieWithStore(cfg *config.Config, store credentials.Store) (MonarchCookieResolution, error) {
	cfgCookie := ""
	if cfg != nil {
		cfgCookie = strings.TrimSpace(cfg.Monarch.Cookie)
	}
	if envCookie := strings.TrimSpace(os.Getenv("MONARCH_COOKIE")); envCookie != "" {
		return MonarchCookieResolution{
			Cookie:            envCookie,
			Source:            CredentialSourceEnv,
			HasConfigOverride: cfgCookie != "",
		}, nil
	}
	if cfgCookie != "" {
		return MonarchCookieResolution{
			Cookie:            cfgCookie,
			Source:            CredentialSourceConfig,
			HasConfigOverride: true,
		}, nil
	}
	if store == nil {
		return MonarchCookieResolution{}, nil
	}
	rec, info, err := store.GetWithInfo(context.Background(), credentials.ProviderMonarch)
	if err != nil {
		if errors.Is(err, credentials.ErrNotFound) {
			return MonarchCookieResolution{}, nil
		}
		return MonarchCookieResolution{}, fmt.Errorf("read Monarch credential from store: %w", err)
	}
	if rec == nil || strings.TrimSpace(rec.SessionCookie) == "" {
		return MonarchCookieResolution{}, nil
	}
	return MonarchCookieResolution{
		Cookie:    strings.TrimSpace(rec.SessionCookie),
		Source:    CredentialSourceAuthStore,
		ExpiresAt: rec.ExpiresAt,
		StoreInfo: info,
	}, nil
}

// MonarchShadowWarningForResolution formats the actionable warning when res's
// env or config source shadows a saved credential-store Monarch session.
func MonarchShadowWarningForResolution(res MonarchCookieResolution) string {
	switch res.Source {
	case CredentialSourceEnv:
		if res.HasConfigOverride {
			return "MONARCH_COOKIE env var and monarch.cookie in config.yaml override the saved credential store session; run 'unset MONARCH_COOKIE' and remove monarch.cookie from config.yaml to use the saved session"
		}
		return "MONARCH_COOKIE env var overrides the saved credential store session; run 'unset MONARCH_COOKIE' to use the saved session"
	case CredentialSourceConfig:
		return "monarch.cookie in config.yaml overrides the saved credential store session; remove monarch.cookie from config.yaml to use the saved session"
	default:
		return ""
	}
}

// MonarchShadowFixHint returns the actionable fix hint when a valid env or
// config Monarch cookie shadows a saved credential-store session.
func MonarchShadowFixHint(res MonarchCookieResolution, shadowWarning string) string {
	if shadowWarning == "" {
		return ""
	}
	switch res.Source {
	case CredentialSourceEnv:
		if res.HasConfigOverride {
			return "run 'unset MONARCH_COOKIE' and remove monarch.cookie from config.yaml to use the saved Monarch session"
		}
		return "run 'unset MONARCH_COOKIE' to use the saved Monarch session"
	case CredentialSourceConfig:
		return "remove monarch.cookie from config.yaml to use the saved Monarch session"
	default:
		return ""
	}
}

// MonarchAuthFailHint returns the actionable recovery hint when Monarch
// rejects the active cookie, accounting for env/config shadowing.
func MonarchAuthFailHint(res MonarchCookieResolution, shadowWarning string) string {
	if shadowHint := MonarchShadowFixHint(res, shadowWarning); shadowHint != "" {
		return shadowHint + ", or run 'itemize connect monarch'"
	}
	if res.Source == CredentialSourceAuthStore {
		return MonarchSavedSessionFixHint
	}
	return MonarchCookieFixHint
}

// MonarchShadowWarning returns an actionable warning when an env var or config.yaml
// Monarch cookie overrides a saved Monarch session in store, or "" if no shadowing exists.
func MonarchShadowWarning(ctx context.Context, res MonarchCookieResolution, store credentials.Store) string {
	if store == nil || (res.Source != CredentialSourceEnv && res.Source != CredentialSourceConfig) {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rec, _, err := store.GetWithInfo(ctx, credentials.ProviderMonarch)
	if err != nil || rec == nil || strings.TrimSpace(rec.SessionCookie) == "" {
		return ""
	}
	return MonarchShadowWarningForResolution(res)
}

// NewMonarchClientFromCookie constructs a monarch-go client from an already-resolved cookie.
func NewMonarchClientFromCookie(cookie string, baseLogger *slog.Logger) (*monarch.Client, error) {
	cookie = strings.TrimSpace(cookie)
	if cookie == "" {
		return nil, ErrMissingMonarchCookie()
	}
	if baseLogger != nil {
		return monarch.NewClient(&monarch.ClientOptions{
			Cookie: cookie,
			Logger: logging.WithSystem(baseLogger, "monarch"),
		})
	}
	return monarch.NewClientWithCookie(cookie)
}

// ErrMissingMonarchCookie returns the standard missing-cookie error wrapping
// ErrMonarchNotConfigured and reusing MonarchCookieSetHint.
func ErrMissingMonarchCookie() error {
	return fmt.Errorf("%w: %s (or set monarch.cookie in config.yaml); MONARCH_TOKEN is no longer supported", ErrMonarchNotConfigured, MonarchCookieSetHint)
}

// NewMonarchClientWithStore authenticates with a Monarch session cookie resolved
// from MONARCH_COOKIE env > config.yaml > store.
func NewMonarchClientWithStore(cfg *config.Config, store credentials.Store, baseLogger *slog.Logger) (*monarch.Client, error) {
	res, err := ResolveMonarchCookieWithStore(cfg, store)
	if err != nil {
		return nil, err
	}
	if res.Cookie == "" {
		return nil, ErrMissingMonarchCookie()
	}
	return NewMonarchClientFromCookie(res.Cookie, baseLogger)
}

// NewMonarchClient authenticates with a Monarch session cookie resolved from
// MONARCH_COOKIE env > config.yaml > default credential store. Monarch no longer
// accepts the legacy bearer token (MONARCH_TOKEN).
func NewMonarchClient(cfg *config.Config, baseLogger *slog.Logger) (*monarch.Client, error) {
	return NewMonarchClientWithStore(cfg, credentials.DefaultStore(baseLogger), baseLogger)
}

// ValidateOpenAIBaseURL validates an optional OPENAI_BASE_URL value without
// echoing raw credential-bearing inputs in errors.
func ValidateOpenAIBaseURL(raw string) error {
	_, _, err := resolveOpenAIBaseURL(raw, false)
	return err
}

// IsCustomOpenAIBaseURL reports whether raw is a valid non-default OpenAI-compatible base URL.
func IsCustomOpenAIBaseURL(raw string) bool {
	_, isCustom, err := resolveOpenAIBaseURL(raw, false)
	return err == nil && isCustom
}

func resolveOpenAIBaseURL(raw string, hasAPIKey bool) (normalized string, isCustom bool, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, nil
	}
	normalized, err = httpsec.SecureEndpointURL(trimmed, "", httpsec.EndpointOptions{
		Label:       "OPENAI_BASE_URL",
		SecretLabel: "OPENAI_API_KEY",
		HasSecret:   hasAPIKey,
	})
	if err != nil {
		return "", false, err
	}
	u, parseErr := url.Parse(normalized)
	if parseErr != nil {
		return "", false, errors.New("invalid OPENAI_BASE_URL: must be an http:// or https:// URL with a host")
	}
	isDefault := strings.EqualFold(u.Scheme, "https") &&
		strings.EqualFold(u.Host, "api.openai.com") &&
		strings.TrimRight(u.Path, "/") == "/v1" &&
		u.User == nil &&
		u.RawQuery == "" &&
		u.Fragment == ""
	return normalized, !isDefault, nil
}

// ErrMissingLLMKey indicates an explicitly selected LLM provider is missing its
// required credential or local model name.
var ErrMissingLLMKey = errors.New("LLM provider credential or model not configured")

type missingLLMKeyError struct {
	msg string
}

func (e missingLLMKeyError) Error() string { return e.msg }
func (e missingLLMKeyError) Is(target error) bool {
	return target == ErrMissingLLMKey
}

// IsNotConfiguredError reports whether err indicates missing Monarch or LLM
// configuration (distinct from invalid config or transient store failures).
func IsNotConfiguredError(err error) bool {
	return errors.Is(err, ErrMonarchNotConfigured) ||
		errors.Is(err, ErrNoLLMConfigured) ||
		errors.Is(err, ErrMissingLLMKey)
}

func errMissingKey(provider string) error {
	switch provider {
	case providerOpenAI:
		return missingLLMKeyError{msg: "CATEGORIZER_PROVIDER=openai but OPENAI_API_KEY is not set"}
	case providerOpenAIDecisions:
		return missingLLMKeyError{msg: "CATEGORIZER_PROVIDER=openai-decisions but OPENAI_API_KEY is not set"}
	case providerAnthropic:
		return missingLLMKeyError{msg: "CATEGORIZER_PROVIDER=anthropic but ANTHROPIC_API_KEY (or CLAUDE_API_KEY) is not set"}
	case providerChatGPT:
		return missingLLMKeyError{msg: "CATEGORIZER_PROVIDER=chatgpt but ChatGPT session is not set — run 'itemize auth login chatgpt'"}
	case providerOpenRouter:
		return missingLLMKeyError{msg: "CATEGORIZER_PROVIDER=openrouter but OpenRouter API key is not set — run 'itemize auth login openrouter' or set OPENROUTER_API_KEY"}
	case providerGemini:
		return missingLLMKeyError{msg: "CATEGORIZER_PROVIDER=gemini but GEMINI_API_KEY is not set"}
	default:
		return missingLLMKeyError{msg: fmt.Sprintf("missing API key for provider %q", provider)}
	}
}

// ErrNoLLMConfigured indicates that no LLM provider API key, endpoint, or session is configured.
var ErrNoLLMConfigured = errors.New("no LLM API key configured")

func errNoLLMKeyConfigured() error {
	return fmt.Errorf("%w — %s", ErrNoLLMConfigured, defaultAutoDetectFixHint())
}

func modelOrDefault(model, fallback string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return fallback
	}
	return trimmed
}
