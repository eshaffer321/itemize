package clients

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	anthropicclient "github.com/eshaffer321/itemize/internal/adapters/clients/anthropic"
	claudecliclient "github.com/eshaffer321/itemize/internal/adapters/clients/claudecli"
	openaiclient "github.com/eshaffer321/itemize/internal/adapters/clients/openai"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

// DiagnosticBackend extends categorizer.Backend with operational status and
// zero-token health checks. Concrete adapter subpackages implement these
// methods structurally without importing clients.
type DiagnosticBackend interface {
	categorizer.Backend
	Endpoint() string
	CheckOffline() (detail string, err error)
	HealthCheck(ctx context.Context) error
}

// BackendSpec describes how to detect, build, and troubleshoot a categorization backend.
type BackendSpec struct {
	Name         string
	AutoDetect   bool
	IsConfigured func(cfg *config.Config) bool
	Build        func(cfg *config.Config, logger *slog.Logger) (DiagnosticBackend, []string, error)
	FixHint      func(cfg *config.Config) string
}

// backendSpecs is the static, priority-ordered table of categorization backends.
// During auto-detection (empty CATEGORIZER_PROVIDER), the first AutoDetect spec
// whose IsConfigured predicate returns true is selected.
var backendSpecs = []BackendSpec{
	{
		Name:       providerOpenAI,
		AutoDetect: true,
		IsConfigured: func(cfg *config.Config) bool {
			openKey, openBaseURLRaw := openAIConfigInputs(cfg)
			if openKey != "" {
				return true
			}
			if openBaseURLRaw == "" {
				return false
			}
			_, isCustom, err := resolveOpenAIBaseURL(openBaseURLRaw, false)
			return isCustom || err != nil
		},
		Build: func(cfg *config.Config, logger *slog.Logger) (DiagnosticBackend, []string, error) {
			if cfg == nil {
				cfg = &config.Config{}
			}
			openKey, openBaseURLRaw := openAIConfigInputs(cfg)
			baseURL, isCustomBaseURL, urlErr := resolveOpenAIBaseURL(openBaseURLRaw, openKey != "")
			if urlErr != nil {
				return nil, nil, urlErr
			}
			if openKey == "" && !isCustomBaseURL {
				return nil, nil, errMissingKey(providerOpenAI)
			}
			model := modelOrDefault(cfg.OpenAI.Model, categorizer.DefaultModel)
			raw := openaiclient.NewClientWithBaseURL(openKey, baseURL)
			return newChatDiagnosticBackend(providerOpenAI, model, raw, logger, openKey != ""), nil, nil
		},
		FixHint: openAIFixHint,
	},
	{
		Name:       providerAnthropic,
		AutoDetect: true,
		IsConfigured: func(cfg *config.Config) bool {
			return anthropicAPIKey(cfg) != ""
		},
		Build: func(cfg *config.Config, logger *slog.Logger) (DiagnosticBackend, []string, error) {
			if cfg == nil {
				cfg = &config.Config{}
			}
			anthKey := anthropicAPIKey(cfg)
			if anthKey == "" {
				return nil, nil, errMissingKey(providerAnthropic)
			}
			model := modelOrDefault(cfg.Anthropic.Model, defaultAnthropicModel)
			raw := anthropicclient.NewClient(anthKey)
			return newChatDiagnosticBackend(providerAnthropic, model, raw, logger, true), nil, nil
		},
		FixHint: func(*config.Config) string {
			return `export ANTHROPIC_API_KEY="sk-ant-..."`
		},
	},
	// "openai-decisions" is explicit opt-in via CATEGORIZER_PROVIDER=openai-decisions.
	{
		Name:       providerOpenAIDecisions,
		AutoDetect: false,
		IsConfigured: func(*config.Config) bool {
			return false
		},
		Build: func(cfg *config.Config, logger *slog.Logger) (DiagnosticBackend, []string, error) {
			if cfg == nil {
				cfg = &config.Config{}
			}
			openKey, openBaseURLRaw := openAIConfigInputs(cfg)
			baseURL, isCustomBaseURL, urlErr := resolveOpenAIBaseURL(openBaseURLRaw, openKey != "")
			if urlErr != nil {
				return nil, nil, urlErr
			}
			if openKey == "" && !isCustomBaseURL {
				return nil, nil, errMissingKey(providerOpenAIDecisions)
			}
			decisionsModel := strings.TrimSpace(cfg.GetAPIKey(cfg.OpenAI.DecisionsModel, "OPENAI_DECISIONS_MODEL"))
			client, err := openaiclient.NewDecisionsClient(openKey, baseURL, decisionsModel, cfg.Categorizer.ExplicitReview, logger)
			if err != nil {
				return nil, nil, err
			}
			return client, nil, nil
		},
		FixHint: openAIFixHint,
	},
	{
		Name:       providerClaudeCLI,
		AutoDetect: false,
		IsConfigured: func(*config.Config) bool {
			return false
		},
		Build: func(cfg *config.Config, logger *slog.Logger) (DiagnosticBackend, []string, error) {
			if cfg == nil {
				cfg = &config.Config{}
			}
			binary := strings.TrimSpace(cfg.GetAPIKey(cfg.ClaudeCLI.Binary, "CLAUDE_CLI_BINARY"))
			cliModel := modelOrDefault(cfg.GetAPIKey(cfg.ClaudeCLI.Model, "CLAUDE_CLI_MODEL"), defaultClaudeCLIModel)
			raw := claudecliclient.NewClient(binary)
			return newChatDiagnosticBackend(providerClaudeCLI, cliModel, raw, logger, false), nil, nil
		},
		FixHint: func(*config.Config) string {
			return `install Claude Code CLI and run 'claude auth login' (or set CLAUDE_CLI_BINARY)`
		},
	},
}

type chatDiagnosticBackend struct {
	*categorizer.ChatBackend
	raw       LLMClient
	hasAPIKey bool
}

func newChatDiagnosticBackend(provider, model string, raw LLMClient, logger *slog.Logger, hasAPIKey bool) *chatDiagnosticBackend {
	retrying := NewRetryingChatClient(raw, logger)
	return &chatDiagnosticBackend{
		ChatBackend: categorizer.NewChatBackendWithProvider(retrying, provider, model),
		raw:         raw,
		hasAPIKey:   hasAPIKey,
	}
}

func (b *chatDiagnosticBackend) Endpoint() string {
	if b == nil || b.raw == nil {
		return ""
	}
	type endpointReporter interface {
		Endpoint() string
	}
	if r, ok := b.raw.(endpointReporter); ok {
		return r.Endpoint()
	}
	type baseURLReporter interface {
		BaseURL() string
	}
	if r, ok := b.raw.(baseURLReporter); ok {
		if baseURL := r.BaseURL(); IsCustomOpenAIBaseURL(baseURL) {
			return FormatEndpointForDisplay(baseURL)
		}
	}
	return ""
}

func (b *chatDiagnosticBackend) CheckOffline() (string, error) {
	if b == nil || b.raw == nil {
		return "", errors.New("backend client is nil")
	}
	type offlineChecker interface {
		CheckOffline() (string, error)
	}
	if c, ok := b.raw.(offlineChecker); ok {
		return c.CheckOffline()
	}
	type installedChecker interface {
		CheckInstalled() error
	}
	if c, ok := b.raw.(installedChecker); ok {
		if err := c.CheckInstalled(); err != nil {
			return "", err
		}
		return "CLI found (offline)", nil
	}
	if b.Endpoint() != "" && !b.hasAPIKey {
		return "custom endpoint configured (offline)", nil
	}
	if b.hasAPIKey {
		return "key configured (offline)", nil
	}
	return "", errMissingKey(b.Info().Provider)
}

func (b *chatDiagnosticBackend) HealthCheck(ctx context.Context) error {
	if b == nil || b.raw == nil {
		return errors.New("backend client is nil")
	}
	return b.raw.HealthCheck(ctx)
}

func (b *chatDiagnosticBackend) unwrapLLMClient() LLMClient {
	if b == nil {
		return nil
	}
	return b.raw
}

// SelectBackend resolves the configured categorization backend, any non-fatal
// selection warnings, and an actionable fix hint (populated even on error)
// without making network calls.
func SelectBackend(cfg *config.Config, logger *slog.Logger) (backend DiagnosticBackend, warnings []string, fixHint string, err error) {
	return selectBackendFromSpecs(backendSpecs, cfg, logger)
}

// CategorizerFixHint returns an actionable troubleshooting hint for the
// configured or auto-detected categorization backend.
func CategorizerFixHint(cfg *config.Config) string {
	return categorizerFixHintFromSpecs(backendSpecs, cfg)
}

func selectBackendFromSpecs(specs []BackendSpec, cfg *config.Config, logger *slog.Logger) (backend DiagnosticBackend, warnings []string, fixHint string, err error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	if valErr := config.ValidateReviewThreshold(cfg.Categorizer.ReviewThreshold); valErr != nil {
		return nil, nil, "set categorizer.review_threshold (or CATEGORIZER_REVIEW_THRESHOLD) to a value in (0, 1]", valErr
	}
	configured := strings.ToLower(strings.TrimSpace(cfg.GetAPIKey(cfg.Categorizer.Provider, "CATEGORIZER_PROVIDER")))
	if configured != "" {
		spec, ok := findBackendSpec(specs, configured)
		if !ok {
			return nil, nil, unknownProviderFixHint(specs), fmt.Errorf("unknown categorizer provider %q (valid: %s)", configured, strings.Join(backendSpecNames(specs), ", "))
		}
		hint := callFixHint(spec, cfg)
		b, buildWarnings, buildErr := spec.Build(cfg, logger)
		if buildErr != nil {
			return nil, buildWarnings, hint, buildErr
		}
		return b, buildWarnings, hint, nil
	}

	var matched []BackendSpec
	for _, spec := range specs {
		if spec.AutoDetect && spec.IsConfigured != nil && spec.IsConfigured(cfg) {
			matched = append(matched, spec)
		}
	}
	if len(matched) == 0 {
		return nil, nil, defaultAutoDetectFixHint(), errNoLLMKeyConfigured()
	}

	selected := matched[0]
	warnings = multiProviderWarnings(matched, cfg)
	hint := callFixHint(selected, cfg)
	b, buildWarnings, buildErr := selected.Build(cfg, logger)
	warnings = append(warnings, buildWarnings...)
	if buildErr != nil {
		return nil, warnings, hint, buildErr
	}
	return b, warnings, hint, nil
}

func categorizerFixHintFromSpecs(specs []BackendSpec, cfg *config.Config) string {
	if cfg == nil {
		cfg = &config.Config{}
	}
	configured := strings.ToLower(strings.TrimSpace(cfg.GetAPIKey(cfg.Categorizer.Provider, "CATEGORIZER_PROVIDER")))
	if configured != "" {
		if spec, ok := findBackendSpec(specs, configured); ok {
			if hint := callFixHint(spec, cfg); hint != "" {
				return hint
			}
		}
		return unknownProviderFixHint(specs)
	}
	for _, spec := range specs {
		if spec.AutoDetect && spec.IsConfigured != nil && spec.IsConfigured(cfg) {
			if hint := callFixHint(spec, cfg); hint != "" {
				return hint
			}
		}
	}
	return defaultAutoDetectFixHint()
}

func findBackendSpec(specs []BackendSpec, name string) (BackendSpec, bool) {
	for _, spec := range specs {
		if spec.Name == name {
			return spec, true
		}
	}
	return BackendSpec{}, false
}

func backendSpecNames(specs []BackendSpec) []string {
	names := make([]string, len(specs))
	for i, spec := range specs {
		names[i] = spec.Name
	}
	return names
}

func callFixHint(spec BackendSpec, cfg *config.Config) string {
	if spec.FixHint == nil {
		return ""
	}
	return spec.FixHint(cfg)
}

func multiProviderWarnings(matched []BackendSpec, cfg *config.Config) []string {
	if len(matched) <= 1 {
		return nil
	}
	if len(matched) == 2 && matched[0].Name == providerOpenAI && matched[1].Name == providerAnthropic {
		openKey, openBaseURLRaw := openAIConfigInputs(cfg)
		_, isCustomBaseURL, _ := resolveOpenAIBaseURL(openBaseURLRaw, openKey != "")
		if openKey == "" && isCustomBaseURL {
			return []string{baseURLAndAnthropicWarningMsg}
		}
		return []string{bothKeysWarningMsg}
	}
	names := make([]string, len(matched))
	for i, spec := range matched {
		names[i] = spec.Name
	}
	return []string{
		fmt.Sprintf("multiple LLM providers configured (%s); defaulting to %s. Set CATEGORIZER_PROVIDER to pick explicitly.", strings.Join(names, ", "), matched[0].Name),
	}
}

func openAIConfigInputs(cfg *config.Config) (apiKey, baseURLRaw string) {
	if cfg == nil {
		return "", ""
	}
	apiKey = strings.TrimSpace(cfg.GetAPIKey(cfg.OpenAI.APIKey, "OPENAI_API_KEY", "OPENAI_APIKEY"))
	baseURLRaw = strings.TrimSpace(cfg.GetAPIKey(cfg.OpenAI.BaseURL, "OPENAI_BASE_URL"))
	return apiKey, baseURLRaw
}

func anthropicAPIKey(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return strings.TrimSpace(cfg.GetAPIKey(cfg.Anthropic.APIKey, "ANTHROPIC_API_KEY", "CLAUDE_API_KEY"))
}

func openAIFixHint(cfg *config.Config) string {
	openKey, openBaseURLRaw := openAIConfigInputs(cfg)
	if openBaseURLRaw != "" {
		_, isCustom, urlErr := resolveOpenAIBaseURL(openBaseURLRaw, openKey != "")
		if urlErr != nil {
			return `set OPENAI_BASE_URL to a valid http:// or https:// URL (or unset it)`
		}
		if isCustom {
			return `verify OPENAI_BASE_URL is reachable (and set OPENAI_API_KEY if required by your endpoint)`
		}
	}
	return `export OPENAI_API_KEY="sk-..."`
}

func unknownProviderFixHint(specs []BackendSpec) string {
	return fmt.Sprintf("set CATEGORIZER_PROVIDER to one of: %s (or unset it for auto-detection)", strings.Join(backendSpecNames(specs), ", "))
}

func defaultAutoDetectFixHint() string {
	return `set OPENAI_API_KEY, ANTHROPIC_API_KEY, OPENAI_BASE_URL, or CATEGORIZER_PROVIDER=claude-cli`
}
