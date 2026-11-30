package clients

import (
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
)

type Clients struct {
	Monarch           *monarch.Client
	Categorizer       *categorizer.Categorizer
	ExcludeCategories []string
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

	mClient, err := newMonarchClient(cfg, opts.Logger)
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

	rules, err := compileRules(cfg.Categorizer.Rules)
	if err != nil {
		return nil, fmt.Errorf("invalid categorizer rules: %w", err)
	}

	cat := categorizer.NewCategorizer(chatClient, cache, model)
	cat.SetPromptHints(cfg.Categorizer.PromptHints)
	cat.SetRules(rules)

	return &Clients{
		Monarch:           mClient,
		Categorizer:       cat,
		ExcludeCategories: append([]string(nil), cfg.Categorizer.ExcludeCategories...),
	}, nil
}

func compileRules(cfgRules []config.CategorizationRule) ([]categorizer.Rule, error) {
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

// newMonarchClient authenticates with a browser-copied session cookie. Monarch
// no longer accepts the legacy bearer token (MONARCH_TOKEN), so a cookie is
// required. See README for how to copy MONARCH_COOKIE.
func newMonarchClient(cfg *config.Config, baseLogger *slog.Logger) (*monarch.Client, error) {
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

// newChatClient picks the configured LLM backend and returns a ChatClient plus
// the model string to hand to the categorizer.
//
// Selection rules:
//  1. cfg.Categorizer.Provider == "openai" or "anthropic" — explicit wins; key
//     for that provider must be set.
//  2. Otherwise auto-detect from which API key is set. If both keys are set,
//     OpenAI is preferred (keeps existing behavior) and a warning is logged
//     suggesting CATEGORIZER_PROVIDER for explicitness.
//  3. If no key is set, return an error.
func newChatClient(cfg *config.Config, logger *slog.Logger) (categorizer.ChatClient, string, error) {
	openKey := cfg.GetAPIKey(cfg.OpenAI.APIKey, "OPENAI_API_KEY", "OPENAI_APIKEY")
	anthKey := cfg.GetAPIKey(cfg.Anthropic.APIKey, "ANTHROPIC_API_KEY", "CLAUDE_API_KEY")
	provider := strings.ToLower(strings.TrimSpace(cfg.Categorizer.Provider))

	switch provider {
	case providerOpenAI:
		if openKey == "" {
			return nil, "", errMissingKey(providerOpenAI)
		}
		return openaiclient.NewClient(openKey), modelOrDefault(cfg.OpenAI.Model, categorizer.DefaultModel), nil
	case providerAnthropic:
		if anthKey == "" {
			return nil, "", errMissingKey(providerAnthropic)
		}
		return anthropicclient.NewClient(anthKey), modelOrDefault(cfg.Anthropic.Model, defaultAnthropicModel), nil
	case "":
		// auto-detect
	default:
		return nil, "", fmt.Errorf("unknown categorizer provider %q (valid: openai, anthropic)", provider)
	}

	hasOpen := openKey != ""
	hasAnth := anthKey != ""
	switch {
	case hasOpen && !hasAnth:
		return openaiclient.NewClient(openKey), modelOrDefault(cfg.OpenAI.Model, categorizer.DefaultModel), nil
	case hasAnth && !hasOpen:
		return anthropicclient.NewClient(anthKey), modelOrDefault(cfg.Anthropic.Model, defaultAnthropicModel), nil
	case hasOpen && hasAnth:
		logger.Warn("both OPENAI_API_KEY and ANTHROPIC_API_KEY are set; defaulting to openai. Set CATEGORIZER_PROVIDER=anthropic to pick Claude.")
		return openaiclient.NewClient(openKey), modelOrDefault(cfg.OpenAI.Model, categorizer.DefaultModel), nil
	default:
		return nil, "", errNoLLMKeyConfigured()
	}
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
