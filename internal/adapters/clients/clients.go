package clients

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	openaiclient "github.com/eshaffer321/itemize/internal/adapters/clients/openai"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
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
	providerOllama                = "ollama"
	providerLMStudio              = "lmstudio"
	defaultAnthropicModel         = "claude-haiku-4-5"
	defaultClaudeCLIModel         = defaultAnthropicModel
	defaultGeminiModel            = "gemini-3.5-flash-lite"
	defaultGeminiBaseURL          = "https://generativelanguage.googleapis.com/v1beta/openai"
	geminiChatTimeout             = 120 * time.Second
	bothKeysWarningMsg            = "both OPENAI_API_KEY and ANTHROPIC_API_KEY are set; defaulting to openai. Set CATEGORIZER_PROVIDER=anthropic to pick Claude."
	baseURLAndAnthropicWarningMsg = "both OPENAI_BASE_URL and ANTHROPIC_API_KEY are set; defaulting to openai. Set CATEGORIZER_PROVIDER=anthropic to pick Claude."

	// MonarchCookieFixHint is the actionable instruction shown when Monarch rejects MONARCH_COOKIE.
	MonarchCookieFixHint = "copy a fresh Cookie header from app.monarch.com GraphQL requests into MONARCH_COOKIE"
	// MonarchCookieSetHint is shown when MONARCH_COOKIE is unset.
	MonarchCookieSetHint = `export MONARCH_COOKIE="sessionid=...; csrftoken=..."`
)

// ErrMonarchAuth indicates that Monarch rejected the configured session cookie
// (HTTP 401/403 or expired session) or that MONARCH_COOKIE is missing.
var ErrMonarchAuth = errors.New("monarch session expired or rejected (MONARCH_COOKIE)")

// WrapMonarchError wraps an error returned by a Monarch API call so auth failures
// carry ErrMonarchAuth (naming MONARCH_COOKIE explicitly) and non-auth failures
// name the Monarch operation that failed.
func WrapMonarchError(action string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrMonarchAuth) {
		return err
	}
	if IsRawMonarchAuthError(err) {
		return fmt.Errorf("%w: %w", ErrMonarchAuth, err)
	}
	return fmt.Errorf("failed to %s: %w", action, err)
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

// ClientOptions configures optional dependencies when constructing Clients.
type ClientOptions struct {
	Cache  categorizer.Cache
	Logger *slog.Logger
}

func NewClients(cfg *config.Config) (*Clients, error) {
	return NewClientsWithOptions(cfg, ClientOptions{})
}

// NewClientsWithCache builds Monarch and categorizer clients, using cache when
// non-nil (falling back to an in-memory cache otherwise).
func NewClientsWithCache(cfg *config.Config, cache categorizer.Cache) (*Clients, error) {
	return NewClientsWithOptions(cfg, ClientOptions{Cache: cache})
}

// NewClientsWithOptions builds Monarch and categorizer clients with optional
// persistent cache and structured logger injection.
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

	mClient, err := NewMonarchClient(cfg, opts.Logger)
	if err != nil {
		return nil, err
	}

	backend, warnings, _, err := SelectBackend(cfg, logger)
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

// NewMonarchClient authenticates with a browser-copied session cookie. Monarch
// no longer accepts the legacy bearer token (MONARCH_TOKEN), so a cookie is
// required. See README for how to copy MONARCH_COOKIE.
func NewMonarchClient(cfg *config.Config, baseLogger *slog.Logger) (*monarch.Client, error) {
	cookie := cfg.GetAPIKey(cfg.Monarch.Cookie, "MONARCH_COOKIE")
	if cookie == "" {
		return nil, fmt.Errorf("monarch cookie not set: set MONARCH_COOKIE (or monarch.cookie in config.yaml) to your browser session cookie; MONARCH_TOKEN is no longer supported")
	}
	if baseLogger != nil {
		return monarch.NewClient(&monarch.ClientOptions{
			Cookie: cookie,
			Logger: baseLogger.With("system", "monarch"),
		})
	}
	return monarch.NewClientWithCookie(cookie)
}

// SelectLLM resolves the configured LLM provider, model, concrete client, and any
// non-fatal selection warnings without making network calls.
//
// Selection is delegated to SelectBackend and unwrapped for legacy ChatClient/LLMClient callers.
func SelectLLM(cfg *config.Config) (provider, model string, client LLMClient, warnings []string, err error) {
	backend, warnings, _, err := SelectBackend(cfg, nil)
	if err != nil {
		return "", "", nil, warnings, err
	}
	info := backend.Info()
	type llmUnwrapper interface {
		unwrapLLMClient() LLMClient
	}
	u, ok := backend.(llmUnwrapper)
	if !ok || u.unwrapLLMClient() == nil {
		return info.Provider, info.Model, nil, warnings, fmt.Errorf("provider %q does not implement legacy LLMClient (use SelectBackend)", info.Provider)
	}
	return info.Provider, info.Model, u.unwrapLLMClient(), warnings, nil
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

// FormatEndpointForDisplay returns a sanitized URL string (without embedded
// userinfo, query parameters, or fragments) suitable for diagnostic output.
func FormatEndpointForDisplay(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<invalid endpoint>"
	}
	cleaned := url.URL{
		Scheme: strings.ToLower(u.Scheme),
		Host:   u.Host,
		Path:   strings.TrimRight(u.Path, "/"),
	}
	return cleaned.String()
}

func resolveOpenAIBaseURL(raw string, hasAPIKey bool) (normalized string, isCustom bool, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, nil
	}
	u, parseErr := url.Parse(trimmed)
	if parseErr != nil || (strings.ToLower(u.Scheme) != "http" && strings.ToLower(u.Scheme) != "https") || u.Host == "" {
		return "", false, errors.New("invalid OPENAI_BASE_URL: must be an http:// or https:// URL with a host")
	}
	if strings.EqualFold(u.Scheme, "http") && !openaiclient.IsLoopbackHost(u.Hostname()) {
		if hasAPIKey {
			return "", false, errors.New("invalid OPENAI_BASE_URL: refusing to send OPENAI_API_KEY over unencrypted http:// — use https:// or unset OPENAI_API_KEY for keyless local endpoints")
		}
		if u.User != nil || u.RawQuery != "" {
			return "", false, errors.New("invalid OPENAI_BASE_URL: refusing to send credentials or query parameters over unencrypted http:// — use https:// for remote endpoints")
		}
	}
	cleaned := *u
	cleaned.Scheme = strings.ToLower(cleaned.Scheme)
	cleaned.Path = strings.TrimRight(cleaned.Path, "/")
	cleaned.Fragment = ""
	normalized = cleaned.String()
	isDefault := strings.EqualFold(u.Scheme, "https") &&
		strings.EqualFold(u.Host, "api.openai.com") &&
		strings.TrimRight(u.Path, "/") == "/v1" &&
		u.RawQuery == "" &&
		u.Fragment == ""
	return normalized, !isDefault, nil
}

// HealthCheckLLM resolves the configured LLM backend and performs a zero-token
// API health check to confirm key validity.
func HealthCheckLLM(ctx context.Context, cfg *config.Config) (provider, model string, warnings []string, err error) {
	backend, warnings, _, err := SelectBackend(cfg, nil)
	if err != nil {
		return "", "", warnings, err
	}
	info := backend.Info()
	if err := backend.HealthCheck(ctx); err != nil {
		return info.Provider, info.Model, warnings, err
	}
	return info.Provider, info.Model, warnings, nil
}

func errMissingKey(provider string) error {
	switch provider {
	case providerOpenAI:
		return fmt.Errorf("CATEGORIZER_PROVIDER=openai but OPENAI_API_KEY is not set")
	case providerOpenAIDecisions:
		return fmt.Errorf("CATEGORIZER_PROVIDER=openai-decisions but OPENAI_API_KEY is not set")
	case providerAnthropic:
		return fmt.Errorf("CATEGORIZER_PROVIDER=anthropic but ANTHROPIC_API_KEY (or CLAUDE_API_KEY) is not set")
	case providerChatGPT:
		return fmt.Errorf("CATEGORIZER_PROVIDER=chatgpt but ChatGPT session is not set — run 'itemize auth login chatgpt'")
	case providerOpenRouter:
		return fmt.Errorf("CATEGORIZER_PROVIDER=openrouter but OpenRouter API key is not set — run 'itemize auth login openrouter' or set OPENROUTER_API_KEY")
	case providerGemini:
		return fmt.Errorf("CATEGORIZER_PROVIDER=gemini but GEMINI_API_KEY is not set")
	default:
		return fmt.Errorf("missing API key for provider %q", provider)
	}
}

// ErrNoLLMConfigured indicates that no LLM provider API key, endpoint, or session is configured.
var ErrNoLLMConfigured = errors.New("no LLM API key configured")

func errNoLLMKeyConfigured() error {
	return fmt.Errorf("%w — set OPENAI_API_KEY, ANTHROPIC_API_KEY, GEMINI_API_KEY, OPENAI_BASE_URL, or CATEGORIZER_PROVIDER=claude-cli", ErrNoLLMConfigured)
}

func modelOrDefault(model, fallback string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return fallback
	}
	return trimmed
}
