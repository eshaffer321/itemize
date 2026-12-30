package clients

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strings"

	agycliclient "github.com/eshaffer321/itemize/internal/adapters/clients/agycli"
	anthropicclient "github.com/eshaffer321/itemize/internal/adapters/clients/anthropic"
	claudecliclient "github.com/eshaffer321/itemize/internal/adapters/clients/claudecli"
	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/adapters/clients/localprobe"
	openaiclient "github.com/eshaffer321/itemize/internal/adapters/clients/openai"
	openrouterclient "github.com/eshaffer321/itemize/internal/adapters/clients/openrouter"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
)

// Credential precedence sources reported by ResolveBackendWithStore.
const (
	CredentialSourceEnv       = "env"
	CredentialSourceConfig    = "config"
	CredentialSourceAuthStore = "auth_store"

	// Provider API key setup URLs shared across backend hints and interactive setup.
	AnthropicKeysURL = "https://platform.claude.com/settings/keys"
	OpenAIKeysURL    = "https://platform.openai.com/api-keys"
	GeminiKeysURL    = "https://aistudio.google.com/apikey"

	openAIRecordFixHint     = "verify your OpenAI API key at " + OpenAIKeysURL
	anthropicRecordFixHint  = "verify your Anthropic API key at " + AnthropicKeysURL
	openRouterRecordFixHint = "verify your OpenRouter key or run 'itemize auth login openrouter'"
	geminiRecordFixHint     = "verify your Google AI Studio API key at " + GeminiKeysURL
)

var (
	errMissingOpenAIAPIKey = errors.New("missing OpenAI API key")

	openAIKeyEnvVars     = []string{"OPENAI_API_KEY", "OPENAI_APIKEY"}
	anthropicKeyEnvVars  = []string{"ANTHROPIC_API_KEY", "CLAUDE_API_KEY"}
	openRouterKeyEnvVars = []string{"OPENROUTER_API_KEY"}
	geminiKeyEnvVars     = []string{"GEMINI_API_KEY"}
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

// BackendResolution describes a resolved categorization backend together with
// its diagnostic metadata, unredacted connection URL, and effective credential source.
type BackendResolution struct {
	Backend       DiagnosticBackend
	ConnectionURL string
	Warnings      []string
	FixHint       string
	Source        string
}

// BackendSpec describes how to detect, build, and troubleshoot a categorization backend.
type BackendSpec struct {
	Name                  string
	AutoDetect            bool
	DefaultModel          string
	RecordFixHint         string
	APIKeyEnvVars         []string
	ModelEnvVar           string
	APIKeyYAMLKey         string
	ModelYAMLKey          string
	CfgAPIKey             func(cfg *config.Config) string
	CfgModel              func(cfg *config.Config) string
	IsConfigured          func(cfg *config.Config) bool
	IsConfiguredWithStore func(cfg *config.Config, store credentials.Store) bool
	Build                 func(cfg *config.Config, store credentials.Store, logger *slog.Logger) (DiagnosticBackend, []string, string, error)
	BuildFromRecord       func(rec credentials.Record, logger *slog.Logger) (DiagnosticBackend, string, error)
	FixHint               func(cfg *config.Config) string
}

// backendSpecs is the static, priority-ordered table of categorization backends.
// During auto-detection (empty CATEGORIZER_PROVIDER), candidates are ranked by
// credential source (env > config.yaml > auth store) and then table order.
var backendSpecs = []BackendSpec{
	{
		Name:          providerOpenAI,
		AutoDetect:    true,
		DefaultModel:  categorizer.DefaultModel,
		RecordFixHint: openAIRecordFixHint,
		APIKeyEnvVars: openAIKeyEnvVars,
		ModelEnvVar:   "OPENAI_MODEL",
		APIKeyYAMLKey: "openai.api_key",
		ModelYAMLKey:  "openai.model",
		CfgAPIKey:     func(cfg *config.Config) string { return cfg.OpenAI.APIKey },
		CfgModel:      func(cfg *config.Config) string { return cfg.OpenAI.Model },
		IsConfigured: func(cfg *config.Config) bool {
			return hasOpenAIConfigOrEnv(cfg)
		},
		IsConfiguredWithStore: func(cfg *config.Config, store credentials.Store) bool {
			openKey, _, openBaseURLRaw, _, _ := openAIConfigWithStore(cfg, store)
			if openKey != "" {
				return true
			}
			if openBaseURLRaw == "" {
				return false
			}
			_, isCustom, err := resolveOpenAIBaseURL(openBaseURLRaw, false)
			return isCustom || err != nil
		},
		Build:           buildOpenAIBackendWithSource,
		BuildFromRecord: buildOpenAIBackendFromRecord,
		FixHint:         openAIFixHint,
	},
	{
		Name:          providerAnthropic,
		AutoDetect:    true,
		DefaultModel:  defaultAnthropicModel,
		RecordFixHint: anthropicRecordFixHint,
		APIKeyEnvVars: anthropicKeyEnvVars,
		ModelEnvVar:   "ANTHROPIC_MODEL",
		APIKeyYAMLKey: "anthropic.api_key",
		ModelYAMLKey:  "anthropic.model",
		CfgAPIKey:     func(cfg *config.Config) string { return cfg.Anthropic.APIKey },
		CfgModel:      func(cfg *config.Config) string { return cfg.Anthropic.Model },
		IsConfigured: func(cfg *config.Config) bool {
			return anthropicAPIKey(cfg) != ""
		},
		IsConfiguredWithStore: func(cfg *config.Config, store credentials.Store) bool {
			anthKey, _, _, _ := anthropicConfigWithStore(cfg, store)
			return anthKey != ""
		},
		Build:           buildAnthropicBackendWithSource,
		BuildFromRecord: buildAnthropicBackendFromRecord,
		FixHint: func(*config.Config) string {
			return `export ANTHROPIC_API_KEY="sk-ant-..."`
		},
	},
	{
		Name:         providerChatGPT,
		AutoDetect:   true,
		DefaultModel: categorizer.DefaultModel,
		ModelEnvVar:  "CHATGPT_MODEL",
		ModelYAMLKey: "chatgpt.model",
		CfgModel:     func(cfg *config.Config) string { return cfg.ChatGPT.Model },
		IsConfigured: func(*config.Config) bool {
			return false
		},
		IsConfiguredWithStore: func(_ *config.Config, store credentials.Store) bool {
			rec := lookupStoreRecord(store, credentials.ProviderChatGPT)
			return rec != nil && rec.HasSecret()
		},
		Build: buildChatGPTBackendWithSource,
		FixHint: func(*config.Config) string {
			return "run 'itemize auth login chatgpt' (or set OPENAI_API_KEY with CATEGORIZER_PROVIDER=openai or unset)"
		},
	},
	{
		Name:          providerOpenRouter,
		AutoDetect:    true,
		DefaultModel:  openrouterclient.DefaultModel,
		RecordFixHint: openRouterRecordFixHint,
		APIKeyEnvVars: openRouterKeyEnvVars,
		ModelEnvVar:   "OPENROUTER_MODEL",
		APIKeyYAMLKey: "openrouter.api_key",
		ModelYAMLKey:  "openrouter.model",
		CfgAPIKey:     func(cfg *config.Config) string { return cfg.OpenRouter.APIKey },
		CfgModel:      func(cfg *config.Config) string { return cfg.OpenRouter.Model },
		IsConfigured: func(cfg *config.Config) bool {
			return openRouterAPIKey(cfg) != ""
		},
		IsConfiguredWithStore: func(cfg *config.Config, store credentials.Store) bool {
			key, _, _, rec := openRouterConfigWithStore(cfg, store)
			return key != "" || (rec != nil && rec.HasSecret())
		},
		Build:           buildOpenRouterBackendWithSource,
		BuildFromRecord: buildOpenRouterBackendFromRecord,
		FixHint: func(*config.Config) string {
			return "run 'itemize auth login openrouter' or set OPENROUTER_API_KEY"
		},
	},
	{
		Name:          providerGemini,
		AutoDetect:    true,
		DefaultModel:  defaultGeminiModel,
		RecordFixHint: geminiRecordFixHint,
		APIKeyEnvVars: geminiKeyEnvVars,
		ModelEnvVar:   "GEMINI_MODEL",
		APIKeyYAMLKey: "gemini.api_key",
		ModelYAMLKey:  "gemini.model",
		CfgAPIKey:     func(cfg *config.Config) string { return cfg.Gemini.APIKey },
		CfgModel:      func(cfg *config.Config) string { return cfg.Gemini.Model },
		IsConfigured: func(cfg *config.Config) bool {
			return geminiAPIKey(cfg) != ""
		},
		IsConfiguredWithStore: func(cfg *config.Config, store credentials.Store) bool {
			key, _, _, _ := geminiConfigWithStore(cfg, store)
			return key != ""
		},
		Build:           buildGeminiBackendWithSource,
		BuildFromRecord: buildGeminiBackendFromRecord,
		FixHint: func(*config.Config) string {
			return fmt.Sprintf(`export GEMINI_API_KEY="AIza..." (create a free key at %s)`, GeminiKeysURL)
		},
	},
	// "openai-decisions" is explicit opt-in via CATEGORIZER_PROVIDER=openai-decisions.
	{
		Name:       providerOpenAIDecisions,
		AutoDetect: false,
		IsConfigured: func(*config.Config) bool {
			return false
		},
		Build:   buildOpenAIDecisionsBackendWithSource,
		FixHint: openAIFixHint,
	},
	{
		Name:         providerClaudeCLI,
		AutoDetect:   false,
		DefaultModel: defaultClaudeCLIModel,
		IsConfigured: func(*config.Config) bool {
			return false
		},
		Build: func(cfg *config.Config, store credentials.Store, logger *slog.Logger) (DiagnosticBackend, []string, string, error) {
			if cfg == nil {
				cfg = &config.Config{}
			}
			binary, _ := firstEnvOrConfig(cfg.ClaudeCLI.Binary, "CLAUDE_CLI_BINARY")
			cliModelVal, _ := firstEnvOrConfig(cfg.ClaudeCLI.Model, "CLAUDE_CLI_MODEL")
			cliModel := modelOrDefault(cliModelVal, defaultClaudeCLIModel)
			raw := claudecliclient.NewClient(strings.TrimSpace(binary))
			source := effectiveCredentialSource(providerClaudeCLI, cfg, store)
			return newChatDiagnosticBackend(providerClaudeCLI, cliModel, raw, logger, false), nil, source, nil
		},
		FixHint: func(*config.Config) string {
			return `install Claude Code CLI and run 'claude auth login' (or set CLAUDE_CLI_BINARY)`
		},
	},
	{
		Name:         providerAgyCLI,
		AutoDetect:   false,
		DefaultModel: defaultAgyCLIModel,
		IsConfigured: func(*config.Config) bool {
			return false
		},
		IsConfiguredWithStore: func(_ *config.Config, store credentials.Store) bool {
			return isCLIStoreRecord(lookupStoreRecord(store, credentials.ProviderAgyCLI))
		},
		Build: buildAgyCLIBackendWithSource,
		FixHint: func(*config.Config) string {
			return `install Google Antigravity CLI ('agy') and run 'agy login' (or set AGY_CLI_BINARY)`
		},
	},
	{
		Name:         providerOllama,
		AutoDetect:   false,
		ModelEnvVar:  "OPENAI_MODEL",
		ModelYAMLKey: "openai.model",
		CfgModel:     func(cfg *config.Config) string { return cfg.OpenAI.Model },
		IsConfigured: func(*config.Config) bool {
			return false
		},
		IsConfiguredWithStore: func(_ *config.Config, store credentials.Store) bool {
			return isLocalStoreRecordConfigured(lookupStoreRecord(store, credentials.ProviderOllama))
		},
		Build: func(cfg *config.Config, store credentials.Store, logger *slog.Logger) (DiagnosticBackend, []string, string, error) {
			return buildLocalBackendWithSource(providerOllama, localprobe.DefaultOllamaBaseURL, cfg, store, logger)
		},
		BuildFromRecord: func(rec credentials.Record, logger *slog.Logger) (DiagnosticBackend, string, error) {
			return buildLocalBackendFromRecord(providerOllama, localprobe.DefaultOllamaBaseURL, rec, logger)
		},
		FixHint: func(*config.Config) string {
			return localBackendFixHint
		},
	},
	{
		Name:         providerLMStudio,
		AutoDetect:   false,
		ModelEnvVar:  "OPENAI_MODEL",
		ModelYAMLKey: "openai.model",
		CfgModel:     func(cfg *config.Config) string { return cfg.OpenAI.Model },
		IsConfigured: func(*config.Config) bool {
			return false
		},
		IsConfiguredWithStore: func(_ *config.Config, store credentials.Store) bool {
			return isLocalStoreRecordConfigured(lookupStoreRecord(store, credentials.ProviderLMStudio))
		},
		Build: func(cfg *config.Config, store credentials.Store, logger *slog.Logger) (DiagnosticBackend, []string, string, error) {
			return buildLocalBackendWithSource(providerLMStudio, localprobe.DefaultLMStudioBaseURL, cfg, store, logger)
		},
		BuildFromRecord: func(rec credentials.Record, logger *slog.Logger) (DiagnosticBackend, string, error) {
			return buildLocalBackendFromRecord(providerLMStudio, localprobe.DefaultLMStudioBaseURL, rec, logger)
		},
		FixHint: func(*config.Config) string {
			return localBackendFixHint
		},
	},
}

// storeSnapshot caches store reads within a single SelectBackendWithStore call
// so detection, construction, and multi-provider warnings use the exact same
// records without TOCTOU races, and non-NotFound read errors are preserved.
type storeSnapshot struct {
	inner       credentials.Store
	records     map[string]*credentials.Record
	infos       map[string]credentials.StoreInfo
	active      string
	activeRead  bool
	firstErr    error
	siwcRefresh *openaiclient.SIWCRefreshState
}

func newStoreSnapshot(inner credentials.Store) *storeSnapshot {
	if inner == nil {
		return nil
	}
	return &storeSnapshot{
		inner:   inner,
		records: make(map[string]*credentials.Record),
		infos:   make(map[string]credentials.StoreInfo),
	}
}

func (s *storeSnapshot) recordErr(err error) {
	if err != nil && !errors.Is(err, credentials.ErrNotFound) && s.firstErr == nil {
		s.firstErr = err
	}
}

func (s *storeSnapshot) Get(ctx context.Context, provider string) (*credentials.Record, error) {
	rec, _, err := s.GetWithInfo(ctx, provider)
	return rec, err
}

func (s *storeSnapshot) GetWithInfo(ctx context.Context, provider string) (*credentials.Record, credentials.StoreInfo, error) {
	if s == nil || s.inner == nil {
		return nil, credentials.StoreInfo{}, credentials.ErrNotFound
	}
	key := strings.ToLower(strings.TrimSpace(provider))
	if rec, seen := s.records[key]; seen {
		if rec == nil {
			return nil, credentials.StoreInfo{}, credentials.ErrNotFound
		}
		return rec, s.infos[key], nil
	}
	rec, info, err := s.inner.GetWithInfo(ctx, key)
	if err != nil {
		s.recordErr(err)
		s.records[key] = nil
		return nil, credentials.StoreInfo{}, err
	}
	s.records[key] = rec
	s.infos[key] = info
	return rec, info, nil
}

func (s *storeSnapshot) Set(ctx context.Context, rec credentials.Record) error {
	return s.inner.Set(ctx, rec)
}

func (s *storeSnapshot) Delete(ctx context.Context, provider string) error {
	return s.inner.Delete(ctx, provider)
}

func (s *storeSnapshot) List(ctx context.Context) ([]credentials.RedactedStatus, error) {
	return s.inner.List(ctx)
}

func (s *storeSnapshot) GetActive(ctx context.Context) (string, error) {
	if s == nil || s.inner == nil {
		return "", nil
	}
	if s.activeRead {
		return s.active, nil
	}
	active, err := s.inner.GetActive(ctx)
	s.activeRead = true
	if err != nil {
		s.recordErr(err)
		return "", err
	}
	s.active = active
	return active, nil
}

func (s *storeSnapshot) SetActiveRecord(ctx context.Context, rec credentials.Record) error {
	if s == nil || s.inner == nil {
		return errors.New("credential store unavailable")
	}
	return s.inner.SetActiveRecord(ctx, rec)
}

func (s *storeSnapshot) ActivateExisting(ctx context.Context, provider string, model *string) (credentials.Record, error) {
	if s == nil || s.inner == nil {
		return credentials.Record{}, errors.New("credential store unavailable")
	}
	return s.inner.ActivateExisting(ctx, provider, model)
}

func (s *storeSnapshot) UpdateExisting(ctx context.Context, provider string, update func(current credentials.Record) (credentials.Record, error)) (credentials.Record, error) {
	if s == nil || s.inner == nil {
		return credentials.Record{}, errors.New("credential store unavailable")
	}
	return s.inner.UpdateExisting(ctx, provider, update)
}

func (s *storeSnapshot) StatusSnapshot(ctx context.Context) (credentials.StoreInfo, []credentials.RedactedStatus, string, error) {
	if s == nil || s.inner == nil {
		return credentials.StoreInfo{}, nil, "", nil
	}
	return s.inner.StatusSnapshot(ctx)
}

func (s *storeSnapshot) BackendName() string {
	return s.inner.BackendName()
}

func (s *storeSnapshot) Info(ctx context.Context) credentials.StoreInfo {
	return s.inner.Info(ctx)
}

func (s *storeSnapshot) ConfiguredFilePath() string {
	return s.inner.ConfiguredFilePath()
}

func hasOpenAIConfigOrEnv(cfg *config.Config) bool {
	openKey, openBaseURLRaw := openAIConfigInputs(cfg)
	if openKey != "" {
		return true
	}
	if openBaseURLRaw == "" {
		return false
	}
	_, isCustom, err := resolveOpenAIBaseURL(openBaseURLRaw, false)
	return isCustom || err != nil
}

func openAIConfigWithStore(cfg *config.Config, store credentials.Store) (apiKey, keySource, baseURLRaw, baseURLSource string, rec *credentials.Record) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	apiKey, keySource = firstEnvOrConfig(cfg.OpenAI.APIKey, openAIKeyEnvVars...)
	baseURLRaw, baseURLSource = firstEnvOrConfig(cfg.OpenAI.BaseURL, "OPENAI_BASE_URL")
	if store != nil {
		rec = lookupStoreRecord(store, credentials.ProviderOpenAI)
		// Only adopt stored BaseURL when no direct env/config API key is in use,
		// so a saved endpoint cannot redirect a direct OPENAI_API_KEY.
		if baseURLRaw == "" && apiKey == "" && rec != nil && strings.TrimSpace(rec.BaseURL) != "" {
			baseURLRaw = strings.TrimSpace(rec.BaseURL)
			baseURLSource = CredentialSourceAuthStore
		}
		if apiKey == "" && rec != nil && strings.TrimSpace(rec.APIKey) != "" && savedOpenAIKeyMatchesEndpoint(baseURLRaw, rec.BaseURL) {
			apiKey = strings.TrimSpace(rec.APIKey)
			keySource = CredentialSourceAuthStore
		}
	}
	return apiKey, keySource, baseURLRaw, baseURLSource, rec
}

func normalizedEndpointsMatch(a, b string) bool {
	u1, err1 := url.Parse(strings.TrimSpace(a))
	u2, err2 := url.Parse(strings.TrimSpace(b))
	if err1 != nil || err2 != nil || u1.Scheme == "" || u2.Scheme == "" || u1.Host == "" || u2.Host == "" {
		return false
	}
	return strings.EqualFold(u1.Scheme, u2.Scheme) &&
		strings.EqualFold(u1.Host, u2.Host) &&
		strings.TrimRight(u1.EscapedPath(), "/") == strings.TrimRight(u2.EscapedPath(), "/") &&
		u1.RawQuery == u2.RawQuery
}

func savedOpenAIKeyMatchesEndpoint(effectiveBaseURLRaw, savedBaseURLRaw string) bool {
	effNorm, effCustom, effErr := resolveOpenAIBaseURL(effectiveBaseURLRaw, false)
	if effErr != nil {
		return false
	}
	savedNorm, savedCustom, savedErr := resolveOpenAIBaseURL(savedBaseURLRaw, false)
	if savedErr != nil {
		return false
	}
	if !effCustom && !savedCustom {
		return true
	}
	if !effCustom || !savedCustom {
		return false
	}
	return normalizedEndpointsMatch(effNorm, savedNorm)
}

func anthropicConfigWithStore(cfg *config.Config, store credentials.Store) (apiKey, keySource, baseURL string, rec *credentials.Record) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	apiKey, keySource = firstEnvOrConfig(cfg.Anthropic.APIKey, anthropicKeyEnvVars...)
	if store != nil {
		rec = lookupStoreRecord(store, credentials.ProviderAnthropic)
		if apiKey == "" && rec != nil && strings.TrimSpace(rec.APIKey) != "" {
			apiKey = strings.TrimSpace(rec.APIKey)
			keySource = CredentialSourceAuthStore
			if strings.TrimSpace(rec.BaseURL) != "" {
				baseURL = strings.TrimSpace(rec.BaseURL)
			}
		}
	}
	return apiKey, keySource, baseURL, rec
}

func newOpenAIBackend(apiKey, baseURLRaw, model string, logger *slog.Logger) (DiagnosticBackend, string, error) {
	baseURL, isCustomBaseURL, urlErr := resolveOpenAIBaseURL(baseURLRaw, apiKey != "")
	if urlErr != nil {
		return nil, "verify the OpenAI base URL is a valid http:// or https:// URL", urlErr
	}
	if apiKey == "" && !isCustomBaseURL {
		return nil, "enter a valid OpenAI API key from " + OpenAIKeysURL, errMissingOpenAIAPIKey
	}
	raw := openaiclient.NewClientWithBaseURL(apiKey, baseURL)
	return newChatDiagnosticBackend(providerOpenAI, modelOrDefault(model, categorizer.DefaultModel), raw, logger, apiKey != ""),
		openAIRecordFixHint, nil
}

func buildOpenAIBackendWithSource(cfg *config.Config, store credentials.Store, logger *slog.Logger) (DiagnosticBackend, []string, string, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	openKey, keySource, openBaseURLRaw, baseURLSource, rec := openAIConfigWithStore(cfg, store)

	storeModel := ""
	if rec != nil {
		storeModel = rec.Model
	}
	model := resolveModelPrecedence(cfg, "OPENAI_MODEL", cfg.OpenAI.Model, storeModel, categorizer.DefaultModel)
	b, _, err := newOpenAIBackend(openKey, openBaseURLRaw, model, logger)
	if err != nil {
		if openKey == "" && errors.Is(err, errMissingOpenAIAPIKey) {
			return nil, nil, "", errMissingKey(providerOpenAI)
		}
		return nil, nil, "", err
	}
	source := keySource
	if openKey == "" {
		source = baseURLSource
	}
	return b, nil, source, nil
}

func buildOpenAIBackendFromRecord(rec credentials.Record, logger *slog.Logger) (DiagnosticBackend, string, error) {
	return newOpenAIBackend(strings.TrimSpace(rec.APIKey), strings.TrimSpace(rec.BaseURL), rec.Model, logger)
}

func buildOpenAIDecisionsBackendWithSource(cfg *config.Config, store credentials.Store, logger *slog.Logger) (DiagnosticBackend, []string, string, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	openKey, keySource, openBaseURLRaw, baseURLSource, _ := openAIConfigWithStore(cfg, store)

	baseURL, isCustomBaseURL, urlErr := resolveOpenAIBaseURL(openBaseURLRaw, openKey != "")
	if urlErr != nil {
		return nil, nil, "", urlErr
	}
	if openKey == "" && !isCustomBaseURL {
		return nil, nil, "", errMissingKey(providerOpenAIDecisions)
	}
	source := keySource
	if openKey == "" {
		source = baseURLSource
	}
	decisionsModel, _ := firstEnvOrConfig(cfg.OpenAI.DecisionsModel, "OPENAI_DECISIONS_MODEL")
	client, err := openaiclient.NewDecisionsClient(openKey, baseURL, strings.TrimSpace(decisionsModel), cfg.Categorizer.ExplicitReview, logger)
	if err != nil {
		return nil, nil, "", err
	}
	return client, nil, source, nil
}

func newAnthropicBackend(apiKey, baseURLRaw, model string, logger *slog.Logger) (DiagnosticBackend, string, error) {
	if apiKey == "" {
		return nil, "enter a valid Anthropic API key from " + AnthropicKeysURL, errors.New("missing Anthropic API key")
	}
	if baseURLRaw != "" {
		if _, urlErr := httpsec.SecureEndpointURL(baseURLRaw, "", httpsec.EndpointOptions{
			Label:              "Anthropic base URL",
			SecretLabel:        "Anthropic API key",
			HasSecret:          true,
			DisallowRemoteHTTP: true,
		}); urlErr != nil {
			return nil, "verify the saved Anthropic base URL", urlErr
		}
	}
	raw := anthropicclient.NewClientWithBaseURL(apiKey, baseURLRaw)
	return newChatDiagnosticBackend(providerAnthropic, modelOrDefault(model, defaultAnthropicModel), raw, logger, true),
		anthropicRecordFixHint, nil
}

func buildAnthropicBackendWithSource(cfg *config.Config, store credentials.Store, logger *slog.Logger) (DiagnosticBackend, []string, string, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	anthKey, keySource, baseURLRaw, rec := anthropicConfigWithStore(cfg, store)
	if anthKey == "" {
		return nil, nil, "", errMissingKey(providerAnthropic)
	}
	storeModel := ""
	if rec != nil {
		storeModel = rec.Model
	}
	model := resolveModelPrecedence(cfg, "ANTHROPIC_MODEL", cfg.Anthropic.Model, storeModel, defaultAnthropicModel)
	b, _, err := newAnthropicBackend(anthKey, baseURLRaw, model, logger)
	if err != nil {
		return nil, nil, "", err
	}
	return b, nil, keySource, nil
}

func buildAnthropicBackendFromRecord(rec credentials.Record, logger *slog.Logger) (DiagnosticBackend, string, error) {
	return newAnthropicBackend(strings.TrimSpace(rec.APIKey), strings.TrimSpace(rec.BaseURL), rec.Model, logger)
}

func buildChatGPTBackendWithSource(cfg *config.Config, store credentials.Store, logger *slog.Logger) (DiagnosticBackend, []string, string, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	rec := lookupStoreRecord(store, credentials.ProviderChatGPT)
	if rec == nil || !rec.HasSecret() {
		return nil, nil, "", errMissingKey(providerChatGPT)
	}
	model := resolveModelPrecedence(cfg, "CHATGPT_MODEL", cfg.ChatGPT.Model, rec.Model, categorizer.DefaultModel)
	var refreshState *openaiclient.SIWCRefreshState
	if snap, ok := store.(*storeSnapshot); ok {
		refreshState = snap.siwcRefresh
	}
	raw := openaiclient.NewSIWCClient(openaiclient.SIWCOptions{
		Store:        unwrapStore(store),
		RefreshState: refreshState,
		Model:        model,
		Logger:       logger,
	})
	return newChatDiagnosticBackend(providerChatGPT, model, raw, logger, true), nil, CredentialSourceAuthStore, nil
}

func openRouterConfigWithStore(cfg *config.Config, store credentials.Store) (apiKey, keySource, baseURL string, rec *credentials.Record) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	apiKey, keySource = firstEnvOrConfig(cfg.OpenRouter.APIKey, openRouterKeyEnvVars...)
	if store != nil {
		rec = lookupStoreRecord(store, credentials.ProviderOpenRouter)
		if apiKey == "" && rec != nil {
			if k := strings.TrimSpace(rec.APIKey); k != "" {
				apiKey = k
				keySource = CredentialSourceAuthStore
			} else if k := strings.TrimSpace(rec.AccessToken); k != "" {
				apiKey = k
				keySource = CredentialSourceAuthStore
			}
			if keySource == CredentialSourceAuthStore && strings.TrimSpace(rec.BaseURL) != "" {
				baseURL = strings.TrimSpace(rec.BaseURL)
			}
		}
	}
	return apiKey, keySource, baseURL, rec
}

func newOpenRouterBackend(apiKey, baseURLRaw, model string, logger *slog.Logger) (DiagnosticBackend, string, error) {
	if apiKey == "" {
		return nil, "run 'itemize auth login openrouter' or enter a valid OpenRouter API key", errors.New("missing OpenRouter API key")
	}
	if baseURLRaw != "" {
		if _, urlErr := httpsec.SecureEndpointURL(baseURLRaw, "", httpsec.EndpointOptions{
			Label:              "OpenRouter base URL",
			SecretLabel:        "OpenRouter API key",
			HasSecret:          true,
			DisallowRemoteHTTP: true,
		}); urlErr != nil {
			return nil, "verify the saved OpenRouter base URL", urlErr
		}
	}
	resolvedModel := modelOrDefault(model, openrouterclient.DefaultModel)
	raw := openrouterclient.NewClientWithOptions(apiKey, openrouterclient.ClientOptions{
		BaseURL: baseURLRaw,
		Model:   resolvedModel,
		Logger:  logger,
	})
	return newChatDiagnosticBackend(providerOpenRouter, resolvedModel, raw, logger, true),
		openRouterRecordFixHint, nil
}

func buildOpenRouterBackendWithSource(cfg *config.Config, store credentials.Store, logger *slog.Logger) (DiagnosticBackend, []string, string, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	apiKey, keySource, baseURL, rec := openRouterConfigWithStore(cfg, store)
	if apiKey == "" {
		return nil, nil, "", errMissingKey(providerOpenRouter)
	}
	storeModel := ""
	if rec != nil {
		storeModel = rec.Model
	}
	model := resolveModelPrecedence(cfg, "OPENROUTER_MODEL", cfg.OpenRouter.Model, storeModel, openrouterclient.DefaultModel)
	b, _, err := newOpenRouterBackend(apiKey, baseURL, model, logger)
	if err != nil {
		return nil, nil, "", err
	}
	return b, nil, keySource, nil
}

func buildOpenRouterBackendFromRecord(rec credentials.Record, logger *slog.Logger) (DiagnosticBackend, string, error) {
	apiKey := strings.TrimSpace(rec.APIKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(rec.AccessToken)
	}
	return newOpenRouterBackend(apiKey, strings.TrimSpace(rec.BaseURL), rec.Model, logger)
}

func geminiConfigWithStore(cfg *config.Config, store credentials.Store) (apiKey, keySource, baseURL string, rec *credentials.Record) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	apiKey, keySource = firstEnvOrConfig(cfg.Gemini.APIKey, geminiKeyEnvVars...)
	if store != nil {
		rec = lookupStoreRecord(store, credentials.ProviderGemini)
		if apiKey == "" && rec != nil {
			if k := strings.TrimSpace(rec.APIKey); k != "" {
				apiKey = k
				keySource = CredentialSourceAuthStore
			}
			if keySource == CredentialSourceAuthStore && strings.TrimSpace(rec.BaseURL) != "" {
				baseURL = strings.TrimSpace(rec.BaseURL)
			}
		}
	}
	return apiKey, keySource, baseURL, rec
}

func resolveGeminiBaseURL(baseURLRaw string) (string, error) {
	trimmed := strings.TrimSpace(baseURLRaw)
	if trimmed == "" {
		return defaultGeminiBaseURL, nil
	}
	return httpsec.SecureEndpointURL(trimmed, "", httpsec.EndpointOptions{
		Label:       fmt.Sprintf("saved %s base URL (Record.BaseURL)", providerGemini),
		SecretLabel: "GEMINI_API_KEY",
		HasSecret:   true,
	})
}

func newGeminiBackend(apiKey, baseURLRaw, model string, logger *slog.Logger) (DiagnosticBackend, string, error) {
	if apiKey == "" {
		return nil, "enter a valid Google AI Studio API key from " + GeminiKeysURL, errors.New("missing Gemini API key")
	}
	baseURL, urlErr := resolveGeminiBaseURL(baseURLRaw)
	if urlErr != nil {
		return nil, "verify the saved Gemini base URL", urlErr
	}
	raw := openaiclient.NewClientWithBaseURL(apiKey, baseURL).
		WithTimeout(geminiChatTimeout).
		WithProvider("Gemini")
	return newChatDiagnosticBackend(providerGemini, modelOrDefault(model, defaultGeminiModel), raw, logger, true),
		geminiRecordFixHint, nil
}

func buildGeminiBackendWithSource(cfg *config.Config, store credentials.Store, logger *slog.Logger) (DiagnosticBackend, []string, string, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	apiKey, keySource, baseURLRaw, rec := geminiConfigWithStore(cfg, store)
	if apiKey == "" {
		return nil, nil, "", errMissingKey(providerGemini)
	}
	storeModel := ""
	if rec != nil {
		storeModel = rec.Model
	}
	model := resolveModelPrecedence(cfg, "GEMINI_MODEL", cfg.Gemini.Model, storeModel, defaultGeminiModel)
	b, _, err := newGeminiBackend(apiKey, baseURLRaw, model, logger)
	if err != nil {
		return nil, nil, "", err
	}
	return b, nil, keySource, nil
}

func buildGeminiBackendFromRecord(rec credentials.Record, logger *slog.Logger) (DiagnosticBackend, string, error) {
	return newGeminiBackend(strings.TrimSpace(rec.APIKey), strings.TrimSpace(rec.BaseURL), rec.Model, logger)
}

const localBackendFixHint = "set OPENAI_MODEL=<local-model> (or openai.model in config.yaml)"

func getStoreRecordStrict(store credentials.Store, provider string) (*credentials.Record, error) {
	if store == nil {
		return nil, nil
	}
	rec, err := store.Get(context.Background(), provider)
	if err != nil {
		if errors.Is(err, credentials.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s credential store: %w", provider, err)
	}
	return rec, nil
}

func isCLIStoreRecord(rec *credentials.Record) bool {
	return rec != nil && rec.Kind == credentials.KindCLI
}

func buildAgyCLIBackendWithSource(cfg *config.Config, store credentials.Store, logger *slog.Logger) (DiagnosticBackend, []string, string, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	rec, err := getStoreRecordStrict(store, credentials.ProviderAgyCLI)
	if err != nil {
		return nil, nil, "", err
	}

	binary, _ := firstEnvOrConfig(cfg.AgyCLI.Binary, "AGY_CLI_BINARY")
	storeModel := ""
	if isCLIStoreRecord(rec) {
		storeModel = rec.Model
	}
	model := resolveModelPrecedence(cfg, "AGY_CLI_MODEL", cfg.AgyCLI.Model, storeModel, defaultAgyCLIModel)
	source := effectiveCredentialSource(providerAgyCLI, cfg, store)
	raw := agycliclient.NewClient(strings.TrimSpace(binary))
	return newChatDiagnosticBackend(providerAgyCLI, model, raw, logger, false), nil, source, nil
}

func isLocalStoreRecordConfigured(rec *credentials.Record) bool {
	if rec == nil {
		return false
	}
	return rec.Kind == credentials.KindLocal ||
		strings.TrimSpace(rec.Model) != "" ||
		strings.TrimSpace(rec.BaseURL) != ""
}

func newLocalBackend(provider, defaultBaseURL, baseURLRaw, baseURLLabel, model string, logger *slog.Logger) (DiagnosticBackend, string, error) {
	if baseURLRaw == "" {
		baseURLRaw = defaultBaseURL
	}
	baseURL, urlErr := httpsec.SecureEndpointURL(baseURLRaw, "", httpsec.EndpointOptions{
		Label: baseURLLabel,
	})
	if urlErr != nil {
		return nil, fmt.Sprintf("enter a valid local %s URL", provider), urlErr
	}
	trimmedModel := strings.TrimSpace(model)
	if trimmedModel == "" {
		return nil, fmt.Sprintf("enter a local model name for %s", provider), fmt.Errorf("%s requires a local model name", provider)
	}
	raw := openaiclient.NewClientWithBaseURL("", baseURL)
	if parsed, err := url.Parse(baseURL); err == nil && httpsec.IsLoopbackHost(parsed.Hostname()) {
		// Preserve the loopback and no-redirect boundary enforced during local
		// discovery/selection so a keyless local server cannot redirect order
		// categorization payloads off-host.
		raw.SetHTTPClient(localprobe.NewLoopbackHTTPClient(raw.HTTPTimeout()))
	}
	return newChatDiagnosticBackend(provider, trimmedModel, raw, logger, false),
		fmt.Sprintf("verify %s is running and serving model %q", baseURL, trimmedModel), nil
}

// buildLocalBackendWithSource constructs a keyless OpenAI-compatible client for
// Ollama or LM Studio without probing the network. Passing "" as the API key
// ensures an unrelated OPENAI_API_KEY in the shell is never forwarded to local
// endpoints (unlike custom OPENAI_BASE_URL under providerOpenAI).
func buildLocalBackendWithSource(provider, defaultBaseURL string, cfg *config.Config, store credentials.Store, logger *slog.Logger) (DiagnosticBackend, []string, string, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	rec, err := getStoreRecordStrict(store, provider)
	if err != nil {
		return nil, nil, "", err
	}

	baseURLRaw, baseURLSource := firstEnvOrConfig(cfg.OpenAI.BaseURL, "OPENAI_BASE_URL")
	if baseURLRaw == "" && rec != nil && strings.TrimSpace(rec.BaseURL) != "" {
		baseURLRaw = strings.TrimSpace(rec.BaseURL)
		baseURLSource = CredentialSourceAuthStore
	}
	label := "OPENAI_BASE_URL"
	if baseURLSource == CredentialSourceAuthStore {
		label = fmt.Sprintf("saved %s base URL (Record.BaseURL)", provider)
	}

	storeModel := ""
	if rec != nil {
		storeModel = rec.Model
	}
	model := resolveLocalModelPrecedence(cfg, storeModel)
	if model == "" {
		return nil, nil, "", missingLLMKeyError{msg: fmt.Sprintf("CATEGORIZER_PROVIDER=%s requires a local model name — %s", provider, localBackendFixHint)}
	}

	b, _, err := newLocalBackend(provider, defaultBaseURL, baseURLRaw, label, model, logger)
	if err != nil {
		return nil, nil, "", err
	}
	return b, nil, effectiveCredentialSource(provider, cfg, store), nil
}

func buildLocalBackendFromRecord(provider, defaultBaseURL string, rec credentials.Record, logger *slog.Logger) (DiagnosticBackend, string, error) {
	return newLocalBackend(
		provider,
		defaultBaseURL,
		strings.TrimSpace(rec.BaseURL),
		fmt.Sprintf("saved %s base URL (Record.BaseURL)", provider),
		rec.Model,
		logger,
	)
}

func resolveLocalModelPrecedence(cfg *config.Config, storeModel string) string {
	if envVal := strings.TrimSpace(os.Getenv("OPENAI_MODEL")); envVal != "" {
		return envVal
	}
	if cfg != nil {
		trimmedCfg := strings.TrimSpace(cfg.OpenAI.Model)
		// Ignore the default OpenAI cloud model ("gpt-6-luna") even when
		// present in config.yaml so checked-in defaults never shadow a saved
		// local Record.Model or satisfy CATEGORIZER_PROVIDER=ollama|lmstudio.
		if trimmedCfg != "" && trimmedCfg != categorizer.DefaultModel {
			return trimmedCfg
		}
	}
	return strings.TrimSpace(storeModel)
}

func unwrapStore(store credentials.Store) credentials.Store {
	if snap, ok := store.(*storeSnapshot); ok {
		return snap.inner
	}
	return store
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
		ep := r.Endpoint()
		if b.Info().Provider == providerGemini && strings.EqualFold(ep, defaultGeminiBaseURL) {
			return ""
		}
		return ep
	}
	type baseURLReporter interface {
		BaseURL() string
	}
	if r, ok := b.raw.(baseURLReporter); ok {
		if baseURL := r.BaseURL(); IsCustomOpenAIBaseURL(baseURL) {
			return httpsec.FormatEndpoint(baseURL)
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

func (b *chatDiagnosticBackend) OnlineDetail() string {
	if b == nil || b.raw == nil {
		return ""
	}
	type onlineDetailReporter interface {
		OnlineDetail() string
	}
	if r, ok := b.raw.(onlineDetailReporter); ok {
		return r.OnlineDetail()
	}
	return ""
}

func (b *chatDiagnosticBackend) OnlineWarnings() []string {
	if b == nil || b.raw == nil {
		return nil
	}
	type onlineWarningsReporter interface {
		OnlineWarnings() []string
	}
	if r, ok := b.raw.(onlineWarningsReporter); ok {
		return r.OnlineWarnings()
	}
	return nil
}

func (b *chatDiagnosticBackend) OnlineModels() ([]string, bool) {
	if b == nil || b.raw == nil {
		return nil, false
	}
	type onlineModelsReporter interface {
		OnlineModels() ([]string, bool)
	}
	if r, ok := b.raw.(onlineModelsReporter); ok {
		return r.OnlineModels()
	}
	return nil, false
}

func backendConnectionURL(b DiagnosticBackend) string {
	if b == nil {
		return ""
	}
	endpoint := b.Endpoint()
	if endpoint == "" {
		return ""
	}
	if cb, ok := b.(*chatDiagnosticBackend); ok && cb.raw != nil {
		type baseURLReporter interface {
			BaseURL() string
		}
		if r, ok := cb.raw.(baseURLReporter); ok {
			if rawURL := strings.TrimSpace(r.BaseURL()); rawURL != "" {
				return rawURL
			}
		}
	}
	return endpoint
}

// SelectBackend resolves the configured categorization backend, any non-fatal
// selection warnings, and an actionable fix hint (populated even on error)
// without making network calls.
func SelectBackend(cfg *config.Config, logger *slog.Logger) (backend DiagnosticBackend, warnings []string, fixHint string, err error) {
	return SelectBackendWithStore(cfg, credentials.DefaultStore(logger), logger)
}

// SelectBackendWithStore resolves the categorization backend using an explicit
// credential store, enforcing env > config.yaml > auth store precedence.
func SelectBackendWithStore(cfg *config.Config, store credentials.Store, logger *slog.Logger) (backend DiagnosticBackend, warnings []string, fixHint string, err error) {
	res, err := resolveBackendFromSpecsWithStore(backendSpecs, cfg, store, logger)
	return res.Backend, res.Warnings, res.FixHint, err
}

// ResolveBackendWithStore resolves the categorization backend together with the
// effective credential precedence source ("env", "config", or "auth_store").
func ResolveBackendWithStore(cfg *config.Config, store credentials.Store, logger *slog.Logger) (BackendResolution, error) {
	return resolveBackendFromSpecsWithStore(backendSpecs, cfg, store, logger)
}

// EffectiveBackendSummary describes the resolved categorization backend and its
// precedence source using an origin-only endpoint (no path, userinfo, query, or
// fragment) so CLI and HTTP status surfaces share one mapping and never leak
// path-embedded proxy tokens.
type EffectiveBackendSummary struct {
	Provider         string
	Model            string
	Endpoint         string
	Configured       bool
	PrecedenceSource string
	FixHint          string
	Warnings         []string
	Err              error
}

// DescribeEffectiveBackend resolves the active backend via resolve (defaulting
// to ResolveBackendWithStore when nil) and projects it into EffectiveBackendSummary.
func DescribeEffectiveBackend(
	cfg *config.Config,
	store credentials.Store,
	logger *slog.Logger,
	resolve func(cfg *config.Config, store credentials.Store, logger *slog.Logger) (BackendResolution, error),
) EffectiveBackendSummary {
	if cfg == nil {
		cfg = &config.Config{}
	}
	if resolve == nil {
		resolve = ResolveBackendWithStore
	}
	res, err := resolve(cfg, store, logger)
	summary := EffectiveBackendSummary{
		FixHint:  res.FixHint,
		Warnings: append([]string(nil), res.Warnings...),
		Err:      err,
	}
	if err != nil || res.Backend == nil {
		return summary
	}
	info := res.Backend.Info()
	summary.Provider = info.Provider
	summary.Model = info.Model
	summary.Endpoint = httpsec.FormatEndpointOrigin(res.Backend.Endpoint())
	summary.Configured = true
	summary.PrecedenceSource = res.Source
	return summary
}

// ResolveRecordBackend constructs a DiagnosticBackend strictly from rec without
// reading process environment variables or config.yaml, routing through
// backendSpecs so client construction, URL validation, and defaults share one source.
func ResolveRecordBackend(rec credentials.Record, logger *slog.Logger) (BackendResolution, error) {
	provider := strings.ToLower(strings.TrimSpace(rec.Provider))
	spec, ok := findBackendSpec(backendSpecs, provider)
	if !ok || spec.BuildFromRecord == nil {
		return BackendResolution{}, fmt.Errorf("unsupported credential provider %q for direct validation", strings.TrimSpace(rec.Provider))
	}
	b, fixHint, err := spec.BuildFromRecord(rec, logger)
	if strings.TrimSpace(fixHint) == "" {
		fixHint = spec.RecordFixHint
	}
	if err != nil {
		return BackendResolution{FixHint: fixHint}, err
	}
	return BackendResolution{
		Backend:       b,
		ConnectionURL: backendConnectionURL(b),
		FixHint:       fixHint,
		Source:        CredentialSourceAuthStore,
	}, nil
}

// DefaultModelForProvider returns the default model configured for provider in
// backendSpecs, or "" when provider requires an explicit model (e.g. local LLMs).
func DefaultModelForProvider(provider string) string {
	spec, ok := findBackendSpec(backendSpecs, strings.ToLower(strings.TrimSpace(provider)))
	if !ok {
		return ""
	}
	return spec.DefaultModel
}

// RecordFixHint returns the canonical direct-validation troubleshooting hint
// configured for provider in backendSpecs.
func RecordFixHint(provider string) string {
	spec, ok := findBackendSpec(backendSpecs, strings.ToLower(strings.TrimSpace(provider)))
	if !ok {
		return ""
	}
	return spec.RecordFixHint
}

// BackendNames returns every valid CATEGORIZER_PROVIDER value in priority order.
func BackendNames() []string {
	return backendSpecNames(backendSpecs)
}

// CategorizerFixHint returns an actionable troubleshooting hint for the
// configured or auto-detected categorization backend.
func CategorizerFixHint(cfg *config.Config) string {
	return categorizerFixHintFromSpecs(backendSpecs, cfg)
}

func resolveBackendFromSpecsWithStore(specs []BackendSpec, cfg *config.Config, store credentials.Store, logger *slog.Logger) (BackendResolution, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	if valErr := config.ValidateReviewThreshold(cfg.Categorizer.ReviewThreshold); valErr != nil {
		return BackendResolution{
			FixHint: "set categorizer.review_threshold (or CATEGORIZER_REVIEW_THRESHOLD) to a value in (0, 1]",
		}, valErr
	}

	var snap *storeSnapshot
	if existing, ok := store.(*storeSnapshot); ok {
		snap = existing
	} else {
		snap = newStoreSnapshot(store)
	}
	var snapStore credentials.Store
	if snap != nil {
		snapStore = snap
	}

	configuredRaw, _ := firstEnvOrConfig(cfg.Categorizer.Provider, "CATEGORIZER_PROVIDER")
	configured := strings.ToLower(strings.TrimSpace(configuredRaw))
	if configured != "" {
		spec, ok := findBackendSpec(specs, configured)
		if !ok {
			return BackendResolution{
				FixHint: unknownProviderFixHint(specs),
			}, fmt.Errorf("unknown categorizer provider %q (valid: %s)", configured, strings.Join(backendSpecNames(specs), ", "))
		}
		hint := callFixHint(spec, cfg)
		b, buildWarnings, source, buildErr := spec.Build(cfg, snapStore, logger)
		if buildErr != nil {
			if snap != nil && snap.firstErr != nil && strings.Contains(buildErr.Error(), "is not set") {
				return BackendResolution{
					Warnings: buildWarnings,
					FixHint:  hint,
				}, fmt.Errorf("read credential store: %w", snap.firstErr)
			}
			return BackendResolution{
				Warnings: buildWarnings,
				FixHint:  hint,
			}, buildErr
		}
		return BackendResolution{
			Backend:       b,
			ConnectionURL: backendConnectionURL(b),
			Warnings:      buildWarnings,
			FixHint:       hint,
			Source:        source,
		}, nil
	}

	var envMatched, cfgMatched []BackendSpec
	for _, spec := range specs {
		if spec.AutoDetect && spec.IsConfigured != nil && spec.IsConfigured(cfg) {
			switch effectiveCredentialSource(spec.Name, cfg, snapStore) {
			case CredentialSourceEnv:
				envMatched = append(envMatched, spec)
			case CredentialSourceConfig:
				cfgMatched = append(cfgMatched, spec)
			}
		}
	}
	ranked := append(envMatched, cfgMatched...)
	if len(ranked) > 0 {
		selected := ranked[0]
		warnings := multiProviderWarnings(ranked, cfg, nil)
		hint := callFixHint(selected, cfg)
		b, buildWarnings, source, buildErr := selected.Build(cfg, snapStore, logger)
		warnings = append(warnings, buildWarnings...)
		if buildErr != nil {
			return BackendResolution{
				Warnings: warnings,
				FixHint:  hint,
			}, buildErr
		}
		return BackendResolution{
			Backend:       b,
			ConnectionURL: backendConnectionURL(b),
			Warnings:      warnings,
			FixHint:       hint,
			Source:        source,
		}, nil
	}

	if snap != nil {
		if active, err := snap.GetActive(context.Background()); err == nil && active != "" {
			if spec, ok := findBackendSpec(specs, active); ok && specIsConfiguredWithStore(spec, cfg, snap) {
				hint := callFixHint(spec, cfg)
				b, buildWarnings, source, buildErr := spec.Build(cfg, snap, logger)
				if buildErr != nil {
					return BackendResolution{
						Warnings: buildWarnings,
						FixHint:  hint,
					}, buildErr
				}
				return BackendResolution{
					Backend:       b,
					ConnectionURL: backendConnectionURL(b),
					Warnings:      buildWarnings,
					FixHint:       hint,
					Source:        source,
				}, nil
			}
		}

		var storeMatched []BackendSpec
		for _, spec := range specs {
			if spec.AutoDetect && specIsConfiguredWithStore(spec, cfg, snap) {
				storeMatched = append(storeMatched, spec)
			}
		}
		if len(storeMatched) > 0 {
			selected := storeMatched[0]
			warnings := multiProviderWarnings(storeMatched, cfg, snap)
			hint := callFixHint(selected, cfg)
			b, buildWarnings, source, buildErr := selected.Build(cfg, snap, logger)
			warnings = append(warnings, buildWarnings...)
			if buildErr != nil {
				return BackendResolution{
					Warnings: warnings,
					FixHint:  hint,
				}, buildErr
			}
			return BackendResolution{
				Backend:       b,
				ConnectionURL: backendConnectionURL(b),
				Warnings:      warnings,
				FixHint:       hint,
				Source:        source,
			}, nil
		}

		if snap.firstErr != nil {
			return BackendResolution{
				FixHint: defaultAutoDetectFixHint(),
			}, fmt.Errorf("read credential store: %w", snap.firstErr)
		}
	}

	return BackendResolution{
		FixHint: defaultAutoDetectFixHint(),
	}, errNoLLMKeyConfigured()
}

func specIsConfiguredWithStore(spec BackendSpec, cfg *config.Config, store credentials.Store) bool {
	if spec.IsConfiguredWithStore != nil && store != nil {
		return spec.IsConfiguredWithStore(cfg, store)
	}
	if spec.IsConfigured != nil {
		return spec.IsConfigured(cfg)
	}
	return false
}

func effectiveCredentialSource(provider string, cfg *config.Config, store credentials.Store) string {
	switch provider {
	case providerOpenAI, providerOpenAIDecisions:
		openKey, keySource, _, baseURLSource, _ := openAIConfigWithStore(cfg, store)
		if openKey != "" {
			return keySource
		}
		if baseURLSource != "" {
			return baseURLSource
		}
		return CredentialSourceConfig
	case providerAnthropic:
		_, keySource, _, _ := anthropicConfigWithStore(cfg, store)
		if keySource != "" {
			return keySource
		}
		return CredentialSourceConfig
	case providerChatGPT:
		return CredentialSourceAuthStore
	case providerOpenRouter:
		_, keySource, _, _ := openRouterConfigWithStore(cfg, store)
		if keySource != "" {
			return keySource
		}
		return CredentialSourceConfig
	case providerGemini:
		_, keySource, _, _ := geminiConfigWithStore(cfg, store)
		if keySource != "" {
			return keySource
		}
		return CredentialSourceConfig
	case providerClaudeCLI:
		if _, src := firstEnvOrConfig("", "CATEGORIZER_PROVIDER", "CLAUDE_CLI_BINARY", "CLAUDE_CLI_MODEL"); src == CredentialSourceEnv {
			return CredentialSourceEnv
		}
		return CredentialSourceConfig
	case providerAgyCLI:
		if _, src := firstEnvOrConfig("", "CATEGORIZER_PROVIDER", "AGY_CLI_BINARY", "AGY_CLI_MODEL"); src == CredentialSourceEnv {
			return CredentialSourceEnv
		}
		if cfg == nil || (strings.TrimSpace(cfg.Categorizer.Provider) == "" &&
			strings.TrimSpace(cfg.AgyCLI.Binary) == "" &&
			strings.TrimSpace(cfg.AgyCLI.Model) == "") {
			if isCLIStoreRecord(lookupStoreRecord(store, credentials.ProviderAgyCLI)) {
				return CredentialSourceAuthStore
			}
		}
		return CredentialSourceConfig
	case providerOllama, providerLMStudio:
		if _, envSrc := firstEnvOrConfig("", "OPENAI_BASE_URL"); envSrc == CredentialSourceEnv {
			return CredentialSourceEnv
		}
		if isLocalStoreRecordConfigured(lookupStoreRecord(store, provider)) {
			return CredentialSourceAuthStore
		}
		if _, src := firstEnvOrConfig("", "CATEGORIZER_PROVIDER", "OPENAI_BASE_URL", "OPENAI_MODEL"); src == CredentialSourceEnv {
			return CredentialSourceEnv
		}
		return CredentialSourceConfig
	default:
		return CredentialSourceConfig
	}
}

func lookupStoreRecord(store credentials.Store, provider string) *credentials.Record {
	rec, err := getStoreRecordStrict(store, provider)
	if err != nil {
		return nil
	}
	return rec
}

func categorizerFixHintFromSpecs(specs []BackendSpec, cfg *config.Config) string {
	if cfg == nil {
		cfg = &config.Config{}
	}
	configuredRaw, _ := firstEnvOrConfig(cfg.Categorizer.Provider, "CATEGORIZER_PROVIDER")
	configured := strings.ToLower(strings.TrimSpace(configuredRaw))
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

func multiProviderWarnings(matched []BackendSpec, cfg *config.Config, store credentials.Store) []string {
	if len(matched) <= 1 {
		return nil
	}
	if len(matched) == 2 && matched[0].Name == providerOpenAI && matched[1].Name == providerAnthropic {
		openKey, _, openBaseURLRaw, _, _ := openAIConfigWithStore(cfg, store)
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

func firstEnvOrConfig(cfgVal string, envNames ...string) (string, string) {
	for _, envVar := range envNames {
		if val := strings.TrimSpace(os.Getenv(envVar)); val != "" {
			return val, CredentialSourceEnv
		}
	}
	if trimmed := strings.TrimSpace(cfgVal); trimmed != "" {
		return trimmed, CredentialSourceConfig
	}
	return "", ""
}

func resolveModelPrecedence(cfg *config.Config, envVar, cfgModel, storeModel, defaultModel string) string {
	if envVal := strings.TrimSpace(os.Getenv(envVar)); envVal != "" {
		return envVal
	}
	trimmedCfg := strings.TrimSpace(cfgModel)
	trimmedStore := strings.TrimSpace(storeModel)
	if trimmedCfg != "" && ((cfg != nil && cfg.FromConfigFile) || trimmedCfg != defaultModel || trimmedStore == "") {
		return trimmedCfg
	}
	if trimmedStore != "" {
		return trimmedStore
	}
	return modelOrDefault(trimmedCfg, defaultModel)
}

func openAIConfigInputs(cfg *config.Config) (apiKey, baseURLRaw string) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	apiKey, _ = firstEnvOrConfig(cfg.OpenAI.APIKey, openAIKeyEnvVars...)
	baseURLRaw, _ = firstEnvOrConfig(cfg.OpenAI.BaseURL, "OPENAI_BASE_URL")
	return apiKey, baseURLRaw
}

func anthropicAPIKey(cfg *config.Config) string {
	if cfg == nil {
		cfg = &config.Config{}
	}
	key, _ := firstEnvOrConfig(cfg.Anthropic.APIKey, anthropicKeyEnvVars...)
	return key
}

func openRouterAPIKey(cfg *config.Config) string {
	if cfg == nil {
		cfg = &config.Config{}
	}
	key, _ := firstEnvOrConfig(cfg.OpenRouter.APIKey, openRouterKeyEnvVars...)
	return key
}

func geminiAPIKey(cfg *config.Config) string {
	if cfg == nil {
		cfg = &config.Config{}
	}
	key, _ := firstEnvOrConfig(cfg.Gemini.APIKey, geminiKeyEnvVars...)
	return key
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
	return `run 'itemize init' (or 'itemize auth login chatgpt' / 'itemize auth login openrouter', or set OPENAI_API_KEY, ANTHROPIC_API_KEY, GEMINI_API_KEY, or OPENAI_BASE_URL)`
}

// ShadowStatus describes whether active env/config settings override a saved credential record.
type ShadowStatus struct {
	Shadowed          bool
	EffectiveProvider string
	EffectiveModel    string
	EffectiveEndpoint string
	EffectiveSource   string
	ResolveErr        error
	EnvVars           []string
	YAMLKeys          []string
}

// InspectRecordShadow resolves the active backend using cfg and store and checks
// whether env vars or config.yaml settings shadow saved (and expectedModel).
func InspectRecordShadow(
	cfg *config.Config,
	store credentials.Store,
	saved credentials.Record,
	expectedModel string,
	lookupEnv func(string) (string, bool),
) ShadowStatus {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	isLocalSaved := saved.Provider == credentials.ProviderOllama || saved.Provider == credentials.ProviderLMStudio
	trimmedExpectedModel := resolveExpectedShadowModel(saved, expectedModel)

	res, rErr := ResolveBackendWithStore(cfg, store, nil)
	var out ShadowStatus
	out.ResolveErr = rErr
	out.EffectiveSource = res.Source

	var endpointShadowed bool
	if res.Backend != nil {
		info := res.Backend.Info()
		out.EffectiveProvider = info.Provider
		out.EffectiveModel = info.Model
		out.EffectiveEndpoint = res.Backend.Endpoint()
	}

	if isLocalSaved && strings.TrimSpace(saved.BaseURL) != "" && res.Backend != nil {
		effURL := strings.TrimSpace(res.ConnectionURL)
		if effURL == "" {
			effURL = out.EffectiveEndpoint
		}
		if effURL != "" {
			endpointShadowed = !normalizedEndpointsMatch(saved.BaseURL, effURL)
		}
	}

	shadowed := rErr != nil ||
		res.Backend == nil ||
		out.EffectiveProvider != saved.Provider ||
		(trimmedExpectedModel != "" && strings.TrimSpace(out.EffectiveModel) != trimmedExpectedModel) ||
		endpointShadowed
	if !shadowed && !isLocalSaved && res.Source != CredentialSourceAuthStore {
		shadowed = true
	}
	if !shadowed {
		return out
	}

	out.Shadowed = true
	out.EnvVars, out.YAMLKeys = collectShadowOverrides(cfg, saved, trimmedExpectedModel, lookupEnv)
	return out
}

func resolveExpectedShadowModel(saved credentials.Record, expectedModel string) string {
	if trimmed := strings.TrimSpace(expectedModel); trimmed != "" {
		return trimmed
	}
	if trimmed := strings.TrimSpace(saved.Model); trimmed != "" {
		return trimmed
	}
	return DefaultModelForProvider(saved.Provider)
}

// Summary formats the primary human-readable shadow description for saved,
// sanitizing error text, endpoints, and model identifiers consistently across
// CLI and HTTP API surfaces. Returns "" when s.Shadowed is false.
func (s ShadowStatus) Summary(saved credentials.Record, expectedModel string) string {
	if !s.Shadowed {
		return ""
	}
	trimmedExpected := resolveExpectedShadowModel(saved, expectedModel)
	switch {
	case s.ResolveErr != nil:
		return fmt.Sprintf("Active configuration overrides saved %s (%s)",
			saved.Provider, strings.TrimSpace(httpsec.SanitizeControlChars(httpsec.SanitizeDiagnosticText(s.ResolveErr.Error()))))
	case s.EffectiveProvider != "":
		isLocalSaved := saved.Provider == credentials.ProviderOllama || saved.Provider == credentials.ProviderLMStudio
		if isLocalSaved && strings.TrimSpace(saved.BaseURL) != "" &&
			s.EffectiveProvider == saved.Provider &&
			strings.TrimSpace(s.EffectiveModel) == trimmedExpected {
			return fmt.Sprintf("Saved %s endpoint (%s) is shadowed by %s [source: %s]",
				saved.Provider, httpsec.FormatEndpoint(saved.BaseURL), httpsec.FormatEndpoint(s.EffectiveEndpoint), s.EffectiveSource)
		}
		if s.EffectiveModel != "" {
			return fmt.Sprintf("Saved %s is currently shadowed by %s (%s) [source: %s]",
				saved.Provider, s.EffectiveProvider, httpsec.FormatTerminalSafe(s.EffectiveModel), s.EffectiveSource)
		}
		return fmt.Sprintf("Saved %s is currently shadowed by %s [source: %s]",
			saved.Provider, s.EffectiveProvider, s.EffectiveSource)
	default:
		return fmt.Sprintf("Saved %s is currently shadowed by active configuration", saved.Provider)
	}
}

// WarningMessage formats a single-line shadow warning including remediation
// hints (unset env vars / update config.yaml), suitable for HTTP API responses.
func (s ShadowStatus) WarningMessage(saved credentials.Record, expectedModel string) string {
	summary := s.Summary(saved, expectedModel)
	if summary == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString(summary)
	if len(s.EnvVars) > 0 {
		fmt.Fprintf(&b, "; unset %s", strings.Join(s.EnvVars, " "))
	}
	if len(s.YAMLKeys) > 0 {
		fmt.Fprintf(&b, "; update or remove in config.yaml: %s", strings.Join(s.YAMLKeys, ", "))
	}
	return b.String()
}

func collectShadowOverrides(cfg *config.Config, saved credentials.Record, expectedModel string, lookupEnv func(string) (string, bool)) (envVars, yamlKeys []string) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	envVal := func(name string) (string, bool) {
		v, ok := lookupEnv(name)
		if !ok {
			return "", false
		}
		trimmed := strings.TrimSpace(v)
		return trimmed, trimmed != ""
	}
	envSet := func(names ...string) bool {
		for _, n := range names {
			if _, ok := envVal(n); ok {
				return true
			}
		}
		return false
	}
	addEnv := func(name string) {
		if !slices.Contains(envVars, name) {
			envVars = append(envVars, name)
		}
	}
	addYAML := func(key string) {
		if !slices.Contains(yamlKeys, key) {
			yamlKeys = append(yamlKeys, key)
		}
	}

	isLocalSaved := saved.Provider == credentials.ProviderOllama || saved.Provider == credentials.ProviderLMStudio
	targetModel := resolveExpectedShadowModel(saved, expectedModel)

	explicitProvider := ""
	if v, ok := envVal("CATEGORIZER_PROVIDER"); ok {
		explicitProvider = v
		if !strings.EqualFold(v, saved.Provider) {
			addEnv("CATEGORIZER_PROVIDER")
		}
	} else if cfg != nil && cfg.FromConfigFile && strings.TrimSpace(cfg.Categorizer.Provider) != "" {
		explicitProvider = strings.TrimSpace(cfg.Categorizer.Provider)
	}
	explicitMatchesSaved := strings.EqualFold(explicitProvider, saved.Provider)

	// 1. Env overrides derived from backendSpecs single source of truth.
	for _, spec := range backendSpecs {
		if !explicitMatchesSaved || spec.Name == saved.Provider {
			for _, envName := range spec.APIKeyEnvVars {
				if envSet(envName) {
					addEnv(envName)
				}
			}
		}
		if spec.Name == saved.Provider && spec.ModelEnvVar != "" {
			if v, ok := envVal(spec.ModelEnvVar); ok && targetModel != "" && v != targetModel {
				addEnv(spec.ModelEnvVar)
			}
		}
	}

	// OpenAI base URL affects both providerOpenAI and local backends (Ollama/LM Studio).
	// When explicitMatchesSaved is false, any custom/local base URL triggers OpenAI
	// auto-detection ahead of the auth store even if the URL equals saved.BaseURL.
	if v, ok := envVal("OPENAI_BASE_URL"); ok {
		if !explicitMatchesSaved {
			if isLocalSaved || ValidateOpenAIBaseURL(v) != nil || IsCustomOpenAIBaseURL(v) {
				addEnv("OPENAI_BASE_URL")
			}
		} else if isLocalSaved && !normalizedEndpointsMatch(saved.BaseURL, v) {
			addEnv("OPENAI_BASE_URL")
		} else if saved.Provider == providerOpenAI && (ValidateOpenAIBaseURL(v) != nil || IsCustomOpenAIBaseURL(v)) {
			addEnv("OPENAI_BASE_URL")
		}
	}

	// 2. config.yaml overrides derived from backendSpecs (only when env does not already mask the field).
	if cfg != nil && cfg.FromConfigFile {
		if p := strings.TrimSpace(cfg.Categorizer.Provider); p != "" && !strings.EqualFold(p, saved.Provider) && !envSet("CATEGORIZER_PROVIDER") {
			addYAML("categorizer.provider")
		}
		if (!explicitMatchesSaved || saved.Provider == providerOpenAI || isLocalSaved) &&
			strings.TrimSpace(cfg.OpenAI.BaseURL) != "" && !envSet("OPENAI_BASE_URL") {
			bu := strings.TrimSpace(cfg.OpenAI.BaseURL)
			if !explicitMatchesSaved {
				if isLocalSaved || ValidateOpenAIBaseURL(bu) != nil || IsCustomOpenAIBaseURL(bu) {
					addYAML("openai.base_url")
				}
			} else if isLocalSaved {
				if !normalizedEndpointsMatch(saved.BaseURL, bu) {
					addYAML("openai.base_url")
				}
			} else if ValidateOpenAIBaseURL(bu) != nil || IsCustomOpenAIBaseURL(bu) {
				addYAML("openai.base_url")
			}
		}
		for _, spec := range backendSpecs {
			if spec.APIKeyYAMLKey != "" && spec.CfgAPIKey != nil && (!explicitMatchesSaved || spec.Name == saved.Provider) &&
				strings.TrimSpace(spec.CfgAPIKey(cfg)) != "" && !envSet(spec.APIKeyEnvVars...) {
				addYAML(spec.APIKeyYAMLKey)
			}
			if spec.Name == saved.Provider && spec.ModelYAMLKey != "" && spec.CfgModel != nil && spec.ModelEnvVar != "" && !envSet(spec.ModelEnvVar) {
				m := strings.TrimSpace(spec.CfgModel(cfg))
				ignoreDefaultOpenAIForLocal := isLocalSaved && m == categorizer.DefaultModel
				if m != "" && !ignoreDefaultOpenAIForLocal && targetModel != "" && m != targetModel {
					addYAML(spec.ModelYAMLKey)
				}
			}
		}
	}

	return envVars, yamlKeys
}
