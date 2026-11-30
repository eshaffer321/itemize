package clients

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	anthropicclient "github.com/eshaffer321/itemize/internal/adapters/clients/anthropic"
	openaiclient "github.com/eshaffer321/itemize/internal/adapters/clients/openai"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

const (
	providerOpenAI        = "openai"
	providerAnthropic     = "anthropic"
	defaultAnthropicModel = "claude-haiku-4-5"
	bothKeysWarningMsg    = "both OPENAI_API_KEY and ANTHROPIC_API_KEY are set; defaulting to openai. Set CATEGORIZER_PROVIDER=anthropic to pick Claude."
)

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
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	mClient, err := NewMonarchClient(cfg, opts.Logger)
	if err != nil {
		return nil, err
	}

	chatClient, model, err := newChatClient(cfg, logger)
	if err != nil {
		return nil, err
	}
	cache := opts.Cache
	if cache == nil {
		cache = categorizer.NewMemoryCache()
	}

	rules, err := CompileCategorizerRules(cfg.Categorizer.Rules)
	if err != nil {
		return nil, fmt.Errorf("invalid categorizer rules: %w", err)
	}

	cat := categorizer.NewCategorizer(chatClient, cache, model)
	cat.SetPromptHints(cfg.Categorizer.PromptHints)
	cat.SetRules(rules)

	syncTag := strings.TrimSpace(cfg.GetAPIKey(cfg.Monarch.SyncTag, "MONARCH_SYNC_TAG"))
	syncTagColor := modelOrDefault(
		strings.TrimSpace(cfg.GetAPIKey(cfg.Monarch.SyncTagColor, "MONARCH_SYNC_TAG_COLOR")),
		config.DefaultSyncTagColor,
	)
	reviewLowConf := cfg.Monarch.IsReviewLowConfidenceEnabled()

	return &Clients{
		Monarch:             mClient,
		Categorizer:         cat,
		ExcludeCategories:   append([]string(nil), cfg.Categorizer.ExcludeCategories...),
		SyncTag:             syncTag,
		SyncTagColor:        syncTagColor,
		ReviewLowConfidence: &reviewLowConf,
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
// Selection rules:
//  1. cfg.Categorizer.Provider == "openai" or "anthropic" — explicit wins; key
//     for that provider must be set.
//  2. Otherwise auto-detect from which API key is set. If both keys are set,
//     OpenAI is preferred (keeps existing behavior) and a warning is returned
//     suggesting CATEGORIZER_PROVIDER for explicitness.
//  3. If no key is set, return an error.
func SelectLLM(cfg *config.Config) (provider, model string, client LLMClient, warnings []string, err error) {
	openKey := cfg.GetAPIKey(cfg.OpenAI.APIKey, "OPENAI_API_KEY", "OPENAI_APIKEY")
	anthKey := cfg.GetAPIKey(cfg.Anthropic.APIKey, "ANTHROPIC_API_KEY", "CLAUDE_API_KEY")
	configured := strings.ToLower(strings.TrimSpace(cfg.Categorizer.Provider))

	switch configured {
	case providerOpenAI:
		if openKey == "" {
			return providerOpenAI, "", nil, nil, errMissingKey(providerOpenAI)
		}
		return providerOpenAI, modelOrDefault(cfg.OpenAI.Model, categorizer.DefaultModel), openaiclient.NewClient(openKey), nil, nil
	case providerAnthropic:
		if anthKey == "" {
			return providerAnthropic, "", nil, nil, errMissingKey(providerAnthropic)
		}
		return providerAnthropic, modelOrDefault(cfg.Anthropic.Model, defaultAnthropicModel), anthropicclient.NewClient(anthKey), nil, nil
	case "":
		// auto-detect
	default:
		return configured, "", nil, nil, fmt.Errorf("unknown categorizer provider %q (valid: openai, anthropic)", configured)
	}

	hasOpen := openKey != ""
	hasAnth := anthKey != ""
	switch {
	case hasOpen && !hasAnth:
		return providerOpenAI, modelOrDefault(cfg.OpenAI.Model, categorizer.DefaultModel), openaiclient.NewClient(openKey), nil, nil
	case hasAnth && !hasOpen:
		return providerAnthropic, modelOrDefault(cfg.Anthropic.Model, defaultAnthropicModel), anthropicclient.NewClient(anthKey), nil, nil
	case hasOpen && hasAnth:
		return providerOpenAI, modelOrDefault(cfg.OpenAI.Model, categorizer.DefaultModel), openaiclient.NewClient(openKey), []string{bothKeysWarningMsg}, nil
	default:
		return "", "", nil, nil, errNoLLMKeyConfigured()
	}
}

// HealthCheckLLM resolves the configured LLM backend and performs a zero-token
// API health check to confirm key validity.
func HealthCheckLLM(ctx context.Context, cfg *config.Config) (provider, model string, warnings []string, err error) {
	provider, model, client, warnings, err := SelectLLM(cfg)
	if err != nil {
		return provider, model, warnings, err
	}
	if err := client.HealthCheck(ctx); err != nil {
		return provider, model, warnings, err
	}
	return provider, model, warnings, nil
}

func newChatClient(cfg *config.Config, logger *slog.Logger) (categorizer.ChatClient, string, error) {
	_, model, client, warnings, err := SelectLLM(cfg)
	if err != nil {
		return nil, "", err
	}
	for _, w := range warnings {
		logger.Warn(w)
	}
	return client, model, nil
}

func errMissingKey(provider string) error {
	switch provider {
	case providerOpenAI:
		return fmt.Errorf("CATEGORIZER_PROVIDER=openai but OPENAI_API_KEY is not set")
	case providerAnthropic:
		return fmt.Errorf("CATEGORIZER_PROVIDER=anthropic but ANTHROPIC_API_KEY (or CLAUDE_API_KEY) is not set")
	default:
		return fmt.Errorf("missing API key for provider %q", provider)
	}
}

func errNoLLMKeyConfigured() error {
	return fmt.Errorf("no LLM API key configured — set OPENAI_API_KEY or ANTHROPIC_API_KEY")
}

func modelOrDefault(model, fallback string) string {
	if strings.TrimSpace(model) == "" {
		return fallback
	}
	return model
}
