// Package config provides centralized configuration management.
//
// Configuration can be loaded from:
//  1. YAML file (config.yaml)
//  2. Environment variables (fallback)
//
// Example usage:
//
//	cfg := config.LoadOrEnv()
//	dbPath := cfg.Storage.DatabasePath
//	monarchCookie := cfg.Monarch.Cookie
package config

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config represents the entire application configuration
type Config struct {
	Providers      ProvidersConfig     `yaml:"providers"`
	Monarch        MonarchConfig       `yaml:"monarch"`
	OpenAI         OpenAIConfig        `yaml:"openai"`
	ChatGPT        ChatGPTConfig       `yaml:"chatgpt"`
	OpenRouter     OpenRouterConfig    `yaml:"openrouter"`
	Anthropic      AnthropicConfig     `yaml:"anthropic"`
	Gemini         GeminiConfig        `yaml:"gemini"`
	ClaudeCLI      ClaudeCLIConfig     `yaml:"claude_cli"`
	AgyCLI         AgyCLIConfig        `yaml:"agy_cli"`
	Categorizer    CategorizerConfig   `yaml:"categorizer"`
	Storage        StorageConfig       `yaml:"storage"`
	Observability  ObservabilityConfig `yaml:"observability"`
	Server         ServerConfig        `yaml:"server"`
	LoadWarning    string              `yaml:"-"` // Populated if config.yaml existed on disk but failed to parse or had non-fatal warnings
	LoadError      error               `yaml:"-"` // Populated when config.yaml existed on disk but failed to read or parse
	FromConfigFile bool                `yaml:"-"` // True when loaded from a YAML file on disk
	ConfigPath     string              `yaml:"-"` // Resolved path of the loaded config YAML file (empty when env-only)
	baseOwners     *Config             // Pre-overlay config snapshot captured before MergeOwnersFromFile in LoadOrEnv
}

// StorageConfig holds database configuration
type StorageConfig struct {
	DatabasePath string `yaml:"database_path"`
}

// DefaultSyncTagColor is the hex color used when creating a new Monarch sync tag.
const DefaultSyncTagColor = "#4A90D9"

// MonarchConfig holds Monarch API configuration
type MonarchConfig struct {
	// Cookie is a browser-copied Monarch session cookie ("sessionid=...; csrftoken=...").
	// Required — Monarch no longer accepts the legacy bearer token.
	Cookie string `yaml:"cookie"`
	// SyncTag is an optional Monarch tag name applied to synced transactions
	// (e.g. "itemized"). Empty disables tagging.
	SyncTag string `yaml:"sync_tag"`
	// SyncTagColor is the hex color used when creating SyncTag in Monarch if absent.
	SyncTagColor string `yaml:"sync_tag_color"`
	// ReviewLowConfidence marks synced transactions NeedsReview=true when any
	// LLM-categorized item falls below LowConfidenceThreshold (default: true).
	ReviewLowConfidence *bool `yaml:"review_low_confidence"`
	// IncludeOrderLinks appends a clickable retailer order URL or receipt/order
	// reference footer to generated Monarch transaction and split notes (default: true).
	IncludeOrderLinks *bool `yaml:"include_order_links"`
}

// IsReviewLowConfidenceEnabled reports whether low-confidence LLM categorizations
// should set NeedsReview=true in Monarch. Defaults to true when omitted.
func (m MonarchConfig) IsReviewLowConfidenceEnabled() bool {
	if m.ReviewLowConfidence == nil {
		return true
	}
	return *m.ReviewLowConfidence
}

// IsIncludeOrderLinksEnabled reports whether retailer order URLs/references
// should be appended to Monarch notes. Defaults to true when omitted.
func (m MonarchConfig) IsIncludeOrderLinksEnabled() bool {
	if m.IncludeOrderLinks == nil {
		return true
	}
	return *m.IncludeOrderLinks
}

// OpenAIConfig holds OpenAI (or OpenAI-compatible) API configuration.
type OpenAIConfig struct {
	APIKey         string `yaml:"api_key"`
	Model          string `yaml:"model"`
	DecisionsModel string `yaml:"decisions_model"`
	BaseURL        string `yaml:"base_url"`
}

// ChatGPTConfig holds Sign in with ChatGPT (SIWC) configuration.
type ChatGPTConfig struct {
	Model string `yaml:"model"`
}

// OpenRouterConfig holds OpenRouter API and OAuth PKCE configuration.
type OpenRouterConfig struct {
	APIKey string `yaml:"api_key"`
	Model  string `yaml:"model"`
}

// AnthropicConfig holds Anthropic (Claude) API configuration.
type AnthropicConfig struct {
	APIKey string `yaml:"api_key"`
	Model  string `yaml:"model"`
}

// GeminiConfig holds Google AI Studio (Gemini) API configuration.
type GeminiConfig struct {
	APIKey string `yaml:"api_key"`
	Model  string `yaml:"model"`
}

// ClaudeCLIConfig holds local Claude CLI subprocess configuration.
type ClaudeCLIConfig struct {
	Binary string `yaml:"binary"`
	Model  string `yaml:"model"`
}

// AgyCLIConfig holds local Antigravity CLI subprocess configuration.
type AgyCLIConfig struct {
	Binary string `yaml:"binary"`
	Model  string `yaml:"model"`
}

// CategorizerConfig selects which LLM backend the categorizer uses and how
// items are categorized. Provider may be "openai", "openai-decisions",
// "chatgpt", "openrouter", "anthropic", "gemini", "claude-cli", "agy-cli",
// "ollama", "lmstudio", or "" (auto-detect from configured API keys, custom
// OpenAI base_url, or saved auth-store credentials).
type CategorizerConfig struct {
	Provider           string               `yaml:"provider"`
	CacheEnabled       *bool                `yaml:"cache_enabled"`
	MaxFewShotExamples *int                 `yaml:"max_few_shot_examples"`
	ReviewThreshold    *float64             `yaml:"review_threshold"`
	ExplicitReview     *bool                `yaml:"explicit_review"`
	ExcludeCategories  []string             `yaml:"exclude_categories"`
	PromptHints        []string             `yaml:"prompt_hints"`
	Rules              []CategorizationRule `yaml:"rules"`
}

// ValidateReviewThreshold checks that an optional review threshold lies in (0, 1].
func ValidateReviewThreshold(v *float64) error {
	if v == nil {
		return nil
	}
	if math.IsNaN(*v) || math.IsInf(*v, 0) || *v <= 0 || *v > 1 {
		return fmt.Errorf("categorizer.review_threshold must be in (0, 1] (got %v)", *v)
	}
	return nil
}

// IsCacheEnabled reports whether persistent item categorization caching is enabled.
// It defaults to true when CacheEnabled is omitted.
func (c CategorizerConfig) IsCacheEnabled() bool {
	if c.CacheEnabled == nil {
		return true
	}
	return *c.CacheEnabled
}

// CategorizationRule defines a deterministic item-to-category mapping evaluated
// before the cache and LLM. Exactly one of Exact, Contains, or Regex should be set.
type CategorizationRule struct {
	Exact    string `yaml:"exact"`
	Contains string `yaml:"contains"`
	Regex    string `yaml:"regex"`
	Provider string `yaml:"provider"`
	Category string `yaml:"category"`
}

// ProvidersConfig holds provider-specific configuration
type ProvidersConfig struct {
	Walmart   WalmartConfig   `yaml:"walmart"`
	Costco    CostcoConfig    `yaml:"costco"`
	Amazon    AmazonConfig    `yaml:"amazon"`
	Target    TargetConfig    `yaml:"target"`
	HomeDepot HomeDepotConfig `yaml:"homedepot"`
}

// WalmartConfig holds Walmart-specific settings
type WalmartConfig struct {
	Enabled      *bool  `yaml:"enabled"`
	LookbackDays int    `yaml:"lookback_days"`
	MaxOrders    int    `yaml:"max_orders"`
	Owner        string `yaml:"owner,omitempty"`
}

// IsEnabled reports whether Walmart is enabled, defaulting to true when omitted.
func (c WalmartConfig) IsEnabled() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// CostcoConfig holds Costco-specific settings
type CostcoConfig struct {
	Enabled         *bool             `yaml:"enabled"`
	LookbackDays    int               `yaml:"lookback_days"`
	MaxOrders       int               `yaml:"max_orders"`
	Email           string            `yaml:"email"`
	WarehouseNumber string            `yaml:"warehouse_number"`
	AccountName     string            `yaml:"account_name"`             // Single-account default (optional)
	Accounts        []string          `yaml:"accounts"`                 // Explicit multi-account list for itemize sync / doctor (optional)
	Owner           string            `yaml:"owner,omitempty"`          // Optional default Monarch owner for Costco orders
	AccountOwners   map[string]string `yaml:"account_owners,omitempty"` // Optional per-account Monarch owner mapping
}

// IsEnabled reports whether Costco is enabled, defaulting to true when omitted.
func (c CostcoConfig) IsEnabled() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// AmazonConfig holds Amazon-specific settings
type AmazonConfig struct {
	Enabled       *bool             `yaml:"enabled"`
	LookbackDays  int               `yaml:"lookback_days"`
	MaxOrders     int               `yaml:"max_orders"`
	AccountName   string            `yaml:"account_name"`             // Single-account default (optional)
	Accounts      []string          `yaml:"accounts"`                 // Explicit multi-account list for itemize sync / doctor (optional)
	CookieFile    string            `yaml:"cookie_file"`              // Optional amazon-go cookie file
	Owner         string            `yaml:"owner,omitempty"`          // Optional default Monarch owner for Amazon orders
	AccountOwners map[string]string `yaml:"account_owners,omitempty"` // Optional per-account Monarch owner mapping
}

// IsEnabled reports whether Amazon is enabled, defaulting to true when omitted.
func (c AmazonConfig) IsEnabled() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// TargetConfig holds Target-specific settings
type TargetConfig struct {
	Enabled       *bool             `yaml:"enabled"`
	LookbackDays  int               `yaml:"lookback_days"`
	MaxOrders     int               `yaml:"max_orders"`
	AccountName   string            `yaml:"account_name"`             // Single-account default (optional)
	Accounts      []string          `yaml:"accounts"`                 // Explicit multi-account list for itemize sync / doctor (optional)
	Owner         string            `yaml:"owner,omitempty"`          // Optional default Monarch owner for Target orders
	AccountOwners map[string]string `yaml:"account_owners,omitempty"` // Optional per-account Monarch owner mapping
}

// IsEnabled reports whether Target is enabled, defaulting to true when omitted.
func (c TargetConfig) IsEnabled() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// HomeDepotConfig holds Home Depot-specific settings. Auth is cookie replay
// from ~/.homedepot-api/cookies.json (override with CookieFile /
// HOMEDEPOT_COOKIE_FILE). Enabled, LookbackDays, and MaxOrders apply to
// `itemize sync`, like the other providers; RateLimit is the pause between
// order-detail requests.
type HomeDepotConfig struct {
	Enabled      *bool  `yaml:"enabled"`
	RateLimit    string `yaml:"rate_limit"`
	LookbackDays int    `yaml:"lookback_days"`
	MaxOrders    int    `yaml:"max_orders"`
	CookieFile   string `yaml:"cookie_file"`     // Optional cookie jar path override
	Owner        string `yaml:"owner,omitempty"` // Optional Monarch owner for Home Depot orders
}

// IsEnabled reports whether Home Depot is enabled, defaulting to true when omitted.
func (c HomeDepotConfig) IsEnabled() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// RateLimitDuration parses RateLimit. Empty returns 0, meaning the provider
// default.
func (c HomeDepotConfig) RateLimitDuration() (time.Duration, error) {
	raw := strings.TrimSpace(c.RateLimit)
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid providers.homedepot.rate_limit %q: use a duration such as 1s or 500ms", raw)
	}
	return d, nil
}

// ServerConfig holds `itemize serve` API server settings.
type ServerConfig struct {
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
	// AllowedOrigins replaces the built-in localhost dev origins when non-nil;
	// an explicit empty list (allowed_origins: []) disables cross-origin access.
	AllowedOrigins []string `yaml:"allowed_origins"`
	// APIToken is the static bearer token for /api/* (ITEMIZE_API_TOKEN overrides).
	APIToken string `yaml:"api_token"`
}

// ObservabilityConfig holds observability settings
type ObservabilityConfig struct {
	Logging LoggingConfig `yaml:"logging"`
}

// LoggingConfig holds logging configuration
type LoggingConfig struct {
	Level    string `yaml:"level"`
	Format   string `yaml:"format"`
	FilePath string `yaml:"file_path"` // Optional: path to log file (logs to both stderr and file)
}

type providerFieldPresence struct {
	walmartLookback   bool
	walmartMax        bool
	costcoLookback    bool
	costcoMax         bool
	amazonLookback    bool
	amazonMax         bool
	targetLookback    bool
	targetMax         bool
	homedepotLookback bool
	homedepotMax      bool
}

func loadRawWithPresence(path string) (*Config, providerFieldPresence, error) {
	rootDir, configPath, err := validateConfigPath(path)
	if err != nil {
		return nil, providerFieldPresence{}, err
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, providerFieldPresence{}, err
	}
	defer func() {
		_ = root.Close()
	}()

	data, err := root.ReadFile(configPath)
	if err != nil {
		return nil, providerFieldPresence{}, err
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, providerFieldPresence{}, err
	}
	presence := detectProviderFieldPresence(&doc)
	expandYAMLNodeEnv(&doc)

	var cfg Config
	if err := doc.Decode(&cfg); err != nil {
		return nil, providerFieldPresence{}, err
	}
	cfg.FromConfigFile = true
	cfg.ConfigPath = resolveAbsConfigPath(path)

	return &cfg, presence, nil
}

func detectProviderFieldPresence(doc *yaml.Node) providerFieldPresence {
	if doc == nil || doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return providerFieldPresence{}
	}
	providersMap := findMappingChild(doc.Content[0], "providers")
	if providersMap == nil {
		return providerFieldPresence{}
	}
	hasField := func(provider, field string) bool {
		provMap := findMappingChild(providersMap, provider)
		if provMap == nil {
			return false
		}
		for i := 0; i+1 < len(provMap.Content); i += 2 {
			if provMap.Content[i].Value == field {
				v := provMap.Content[i+1]
				return v.Kind != yaml.ScalarNode || v.Tag != "!!null"
			}
		}
		return false
	}
	return providerFieldPresence{
		walmartLookback:   hasField("walmart", "lookback_days"),
		walmartMax:        hasField("walmart", "max_orders"),
		costcoLookback:    hasField("costco", "lookback_days"),
		costcoMax:         hasField("costco", "max_orders"),
		amazonLookback:    hasField("amazon", "lookback_days"),
		amazonMax:         hasField("amazon", "max_orders"),
		targetLookback:    hasField("target", "lookback_days"),
		targetMax:         hasField("target", "max_orders"),
		homedepotLookback: hasField("homedepot", "lookback_days"),
		homedepotMax:      hasField("homedepot", "max_orders"),
	}
}

func resolveAbsConfigPath(path string) string {
	cleanPath := filepath.Clean(path)
	if absPath, absErr := filepath.Abs(cleanPath); absErr == nil {
		return absPath
	}
	return cleanPath
}

var envPlaceholderPattern = regexp.MustCompile(`\$\{[^}]+\}|\$[A-Za-z_][A-Za-z0-9_]*`)

// ContainsEnvPlaceholder reports whether s contains ${VAR} or $VAR placeholder
// syntax that expandYAMLNodeEnv would expand from process environment variables.
func ContainsEnvPlaceholder(s string) bool {
	return envPlaceholderPattern.MatchString(s)
}

// expandYAMLNodeEnv expands ${VAR} / $VAR inside YAML scalar nodes after YAML
// lexing so special characters (quotes, backslashes, hashes) in secret env vars
// like MONARCH_COOKIE never corrupt YAML structure.
func expandYAMLNodeEnv(node *yaml.Node) {
	if node == nil {
		return
	}
	if node.Kind == yaml.ScalarNode && envPlaceholderPattern.MatchString(node.Value) {
		node.Value = os.ExpandEnv(node.Value)
	}
	for _, child := range node.Content {
		expandYAMLNodeEnv(child)
	}
}

func validateConfigPath(path string) (string, string, error) {
	if strings.TrimSpace(path) == "" {
		return "", "", fmt.Errorf("config path cannot be empty")
	}

	cleanPath := filepath.Clean(path)
	ext := strings.ToLower(filepath.Ext(cleanPath))
	if ext != ".yaml" && ext != ".yml" {
		return "", "", fmt.Errorf("config path must point to a YAML file")
	}

	rootDir := "."
	rootPath := cleanPath
	if !filepath.IsAbs(cleanPath) {
		if strings.HasPrefix(cleanPath, ".."+string(filepath.Separator)) || cleanPath == ".." {
			return "", "", fmt.Errorf("relative config path must stay within the working directory")
		}
	} else {
		rootDir = filepath.Dir(cleanPath)
		rootPath = filepath.Base(cleanPath)
	}

	info, err := os.Stat(cleanPath)
	if err != nil {
		return "", "", err
	}
	if info.IsDir() {
		return "", "", fmt.Errorf("config path must be a file")
	}

	return rootDir, rootPath, nil
}

// DefaultConfigPath returns the global default config path (~/.itemize/config.yaml).
func DefaultConfigPath() (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home directory: %w", err)
	}
	return filepath.Join(homeDir, ".itemize", "config.yaml"), nil
}

// DefaultDatabasePath resolves the SQLite database path when config.yaml does
// not specify storage.database_path. Precedence:
//  1. MONARCH_DB_PATH environment variable (with ~/ expansion)
//  2. ~/.itemize/monarch_sync.db if it exists (or if stat fails with a non-NotExist error)
//  3. ./monarch_sync.db if it exists in the working directory (legacy compatibility)
//  4. ~/.itemize/monarch_sync.db for fresh installs
func DefaultDatabasePath() string {
	if env := strings.TrimSpace(os.Getenv("MONARCH_DB_PATH")); env != "" {
		return expandHomePath(env)
	}
	homeDir, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(homeDir) == "" {
		return "monarch_sync.db"
	}
	homeDB := filepath.Join(homeDir, ".itemize", "monarch_sync.db")
	if _, err := os.Stat(homeDB); err == nil || !errors.Is(err, os.ErrNotExist) {
		return homeDB
	}
	if _, err := os.Stat("monarch_sync.db"); err == nil || !errors.Is(err, os.ErrNotExist) {
		return "monarch_sync.db"
	}
	return homeDB
}

func expandHomePath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if homeDir, err := os.UserHomeDir(); err == nil && strings.TrimSpace(homeDir) != "" {
			if p == "~" {
				return homeDir
			}
			return filepath.Join(homeDir, p[2:])
		}
	}
	return p
}

// LoadFromEnv loads configuration from environment variables only
func LoadFromEnv() *Config {
	cfg := &Config{
		Storage: StorageConfig{
			DatabasePath: DefaultDatabasePath(),
		},
		Monarch: MonarchConfig{
			Cookie:              strings.TrimSpace(os.Getenv("MONARCH_COOKIE")),
			SyncTag:             strings.TrimSpace(os.Getenv("MONARCH_SYNC_TAG")),
			SyncTagColor:        strings.TrimSpace(os.Getenv("MONARCH_SYNC_TAG_COLOR")),
			ReviewLowConfidence: getEnvBoolPtr("MONARCH_REVIEW_LOW_CONFIDENCE"),
			IncludeOrderLinks:   getEnvBoolPtr("MONARCH_INCLUDE_ORDER_LINKS"),
		},
		OpenAI: OpenAIConfig{
			APIKey:         firstNonEmpty(os.Getenv("OPENAI_API_KEY"), os.Getenv("OPENAI_APIKEY")),
			Model:          getEnv("OPENAI_MODEL", "gpt-6-luna"),
			DecisionsModel: strings.TrimSpace(os.Getenv("OPENAI_DECISIONS_MODEL")),
			BaseURL:        strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")),
		},
		ChatGPT: ChatGPTConfig{
			Model: strings.TrimSpace(os.Getenv("CHATGPT_MODEL")),
		},
		OpenRouter: OpenRouterConfig{
			APIKey: strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")),
			Model:  strings.TrimSpace(os.Getenv("OPENROUTER_MODEL")),
		},
		Anthropic: AnthropicConfig{
			APIKey: firstNonEmpty(os.Getenv("ANTHROPIC_API_KEY"), os.Getenv("CLAUDE_API_KEY")),
			Model:  getEnv("ANTHROPIC_MODEL", "claude-haiku-4-5"),
		},
		Gemini: GeminiConfig{
			APIKey: strings.TrimSpace(os.Getenv("GEMINI_API_KEY")),
			Model:  strings.TrimSpace(os.Getenv("GEMINI_MODEL")),
		},
		ClaudeCLI: ClaudeCLIConfig{
			Binary: strings.TrimSpace(os.Getenv("CLAUDE_CLI_BINARY")),
			Model:  strings.TrimSpace(os.Getenv("CLAUDE_CLI_MODEL")),
		},
		AgyCLI: AgyCLIConfig{
			Binary: strings.TrimSpace(os.Getenv("AGY_CLI_BINARY")),
			Model:  strings.TrimSpace(os.Getenv("AGY_CLI_MODEL")),
		},
		Categorizer: CategorizerConfig{
			Provider: strings.TrimSpace(os.Getenv("CATEGORIZER_PROVIDER")),
		},
		Providers: ProvidersConfig{
			Walmart: WalmartConfig{
				Enabled:      boolPtr(true),
				LookbackDays: getEnvInt("WALMART_LOOKBACK_DAYS", 14),
				MaxOrders:    getEnvInt("WALMART_MAX_ORDERS", 0),
			},
			Costco: CostcoConfig{
				Enabled:      boolPtr(true),
				LookbackDays: getEnvInt("COSTCO_LOOKBACK_DAYS", 14),
				MaxOrders:    getEnvInt("COSTCO_MAX_ORDERS", 0),
				AccountName:  getEnv("COSTCO_ACCOUNT_NAME", ""),
			},
			Amazon: AmazonConfig{
				Enabled:      boolPtr(true),
				LookbackDays: getEnvInt("AMAZON_LOOKBACK_DAYS", 14),
				MaxOrders:    getEnvInt("AMAZON_MAX_ORDERS", 0),
				AccountName:  getEnv("AMAZON_ACCOUNT_NAME", ""),
				CookieFile:   getEnv("AMAZON_COOKIE_FILE", ""),
			},
			Target: TargetConfig{
				Enabled:      boolPtr(true),
				LookbackDays: getEnvInt("TARGET_LOOKBACK_DAYS", 14),
				MaxOrders:    getEnvInt("TARGET_MAX_ORDERS", 0),
				AccountName:  getEnv("TARGET_ACCOUNT_NAME", ""),
			},
			HomeDepot: HomeDepotConfig{
				Enabled:      boolPtr(true),
				LookbackDays: getEnvInt("HOMEDEPOT_LOOKBACK_DAYS", 14),
				MaxOrders:    getEnvInt("HOMEDEPOT_MAX_ORDERS", 0),
				CookieFile:   getEnv("HOMEDEPOT_COOKIE_FILE", ""),
			},
		},
		Observability: ObservabilityConfig{
			Logging: LoggingConfig{
				Level:  getEnv("LOG_LEVEL", "info"),
				Format: getEnv("LOG_FORMAT", "text"),
			},
		},
	}
	applyCategorizerEnvOverrides(cfg)
	applyServerEnvOverrides(cfg)
	return cfg
}

// LoadOrEnv loads configuration from ./config.yaml when present, otherwise
// ~/.itemize/config.yaml when present (resolving a relative storage.database_path
// against ~/.itemize/), and finally falls back to environment variables and
// built-in defaults.
func LoadOrEnv() *Config {
	if _, err := os.Stat("config.yaml"); err == nil || !errors.Is(err, os.ErrNotExist) {
		return LoadOrEnv_WithPath("config.yaml")
	}
	if homeCfg, err := DefaultConfigPath(); err == nil {
		if _, statErr := os.Stat(homeCfg); statErr == nil || !errors.Is(statErr, os.ErrNotExist) {
			return loadOrEnvWithPath(homeCfg, true)
		}
	}
	return LoadOrEnv_WithPath("config.yaml")
}

func resolveRelativeStoragePath(dbPath, baseDir string) string {
	if dbPath == "" || baseDir == "" || dbPath == ":memory:" || filepath.IsAbs(dbPath) {
		return dbPath
	}
	if len(dbPath) >= len("file:") && strings.EqualFold(dbPath[:len("file:")], "file:") {
		prefix := dbPath[:len("file:")]
		rest := dbPath[len("file:"):]
		pathPart, suffix := rest, ""
		if idx := strings.IndexAny(rest, "?#"); idx >= 0 {
			pathPart, suffix = rest[:idx], rest[idx:]
		}
		if pathPart == "" || pathPart == ":memory:" || strings.HasPrefix(pathPart, "//") || filepath.IsAbs(pathPart) {
			return dbPath
		}
		if query, _, _ := strings.Cut(strings.TrimPrefix(suffix, "?"), "#"); strings.HasPrefix(suffix, "?") {
			if vals, err := url.ParseQuery(query); err == nil && strings.EqualFold(vals.Get("mode"), "memory") {
				return dbPath
			}
		}
		escapedBase := strings.TrimRight(escapeFileURIPath(baseDir), "/")
		return prefix + escapedBase + "/" + pathPart + suffix
	}
	return filepath.Join(baseDir, dbPath)
}

func escapeFileURIPath(p string) string {
	parts := strings.Split(filepath.ToSlash(p), "/")
	for i, part := range parts {
		if i == 0 && len(part) == 2 && part[1] == ':' &&
			((part[0] >= 'a' && part[0] <= 'z') || (part[0] >= 'A' && part[0] <= 'Z')) {
			continue
		}
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// LoadOrEnv_WithPath tries to load from specified path, falls back to environment variables.
// Explicit LOG_LEVEL, LOG_FORMAT, OPENAI_API_KEY (OPENAI_APIKEY), OPENAI_MODEL,
// OPENAI_DECISIONS_MODEL, OPENAI_BASE_URL, CHATGPT_MODEL, OPENROUTER_API_KEY,
// OPENROUTER_MODEL, ANTHROPIC_API_KEY (CLAUDE_API_KEY), ANTHROPIC_MODEL,
// GEMINI_API_KEY, GEMINI_MODEL, CLAUDE_CLI_BINARY, CLAUDE_CLI_MODEL,
// AGY_CLI_BINARY, AGY_CLI_MODEL, CATEGORIZER_PROVIDER,
// CATEGORIZER_REVIEW_THRESHOLD, CATEGORIZER_EXPLICIT_REVIEW,
// MONARCH_COOKIE, MONARCH_SYNC_TAG, MONARCH_SYNC_TAG_COLOR,
// MONARCH_REVIEW_LOW_CONFIDENCE, MONARCH_INCLUDE_ORDER_LINKS, ITEMIZE_API_TOKEN,
// and ITEMIZE_API_ALLOWED_ORIGINS environment variables override config.yaml values.
// Provider lookback/max/account/cookie-file environment variables apply when
// unset in config.yaml so creating a minimal rules-only config.yaml preserves
// env-configured provider defaults across restarts.
// If path exists on disk but fails to parse, LoadWarning and LoadError are
// recorded on the returned Config (alongside ConfigPath) instead of silently
// hiding the broken file.
func LoadOrEnv_WithPath(path string) *Config {
	return loadOrEnvWithPath(path, false)
}

func loadOrEnvWithPath(path string, resolveRelativeDB bool) *Config {
	cfg, presence, err := loadRawWithPresence(path)
	if err == nil {
		if dbPath := strings.TrimSpace(cfg.Storage.DatabasePath); dbPath == "" {
			cfg.Storage.DatabasePath = DefaultDatabasePath()
		} else {
			expanded := expandHomePath(dbPath)
			if resolveRelativeDB {
				expanded = resolveRelativeStoragePath(expanded, filepath.Dir(path))
			}
			cfg.Storage.DatabasePath = expanded
		}
		if val, ok := os.LookupEnv("LOG_LEVEL"); ok && strings.TrimSpace(val) != "" {
			cfg.Observability.Logging.Level = strings.TrimSpace(val)
		}
		if val, ok := os.LookupEnv("LOG_FORMAT"); ok && strings.TrimSpace(val) != "" {
			cfg.Observability.Logging.Format = strings.TrimSpace(val)
		}
		if val := firstNonEmpty(strings.TrimSpace(os.Getenv("OPENAI_API_KEY")), strings.TrimSpace(os.Getenv("OPENAI_APIKEY"))); val != "" {
			cfg.OpenAI.APIKey = val
		}
		if val, ok := os.LookupEnv("OPENAI_MODEL"); ok && strings.TrimSpace(val) != "" {
			cfg.OpenAI.Model = strings.TrimSpace(val)
		}
		if val, ok := os.LookupEnv("OPENAI_DECISIONS_MODEL"); ok && strings.TrimSpace(val) != "" {
			cfg.OpenAI.DecisionsModel = strings.TrimSpace(val)
		}
		if val, ok := os.LookupEnv("OPENAI_BASE_URL"); ok && strings.TrimSpace(val) != "" {
			cfg.OpenAI.BaseURL = strings.TrimSpace(val)
		}
		if val, ok := os.LookupEnv("CHATGPT_MODEL"); ok && strings.TrimSpace(val) != "" {
			cfg.ChatGPT.Model = strings.TrimSpace(val)
		}
		if val, ok := os.LookupEnv("OPENROUTER_API_KEY"); ok && strings.TrimSpace(val) != "" {
			cfg.OpenRouter.APIKey = strings.TrimSpace(val)
		}
		if val, ok := os.LookupEnv("OPENROUTER_MODEL"); ok && strings.TrimSpace(val) != "" {
			cfg.OpenRouter.Model = strings.TrimSpace(val)
		}
		if val := firstNonEmpty(strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")), strings.TrimSpace(os.Getenv("CLAUDE_API_KEY"))); val != "" {
			cfg.Anthropic.APIKey = val
		}
		if val, ok := os.LookupEnv("ANTHROPIC_MODEL"); ok && strings.TrimSpace(val) != "" {
			cfg.Anthropic.Model = strings.TrimSpace(val)
		}
		if val, ok := os.LookupEnv("GEMINI_API_KEY"); ok && strings.TrimSpace(val) != "" {
			cfg.Gemini.APIKey = strings.TrimSpace(val)
		}
		if val, ok := os.LookupEnv("GEMINI_MODEL"); ok && strings.TrimSpace(val) != "" {
			cfg.Gemini.Model = strings.TrimSpace(val)
		}
		if val, ok := os.LookupEnv("CLAUDE_CLI_BINARY"); ok && strings.TrimSpace(val) != "" {
			cfg.ClaudeCLI.Binary = strings.TrimSpace(val)
		}
		if val, ok := os.LookupEnv("CLAUDE_CLI_MODEL"); ok && strings.TrimSpace(val) != "" {
			cfg.ClaudeCLI.Model = strings.TrimSpace(val)
		}
		if val, ok := os.LookupEnv("AGY_CLI_BINARY"); ok && strings.TrimSpace(val) != "" {
			cfg.AgyCLI.Binary = strings.TrimSpace(val)
		}
		if val, ok := os.LookupEnv("AGY_CLI_MODEL"); ok && strings.TrimSpace(val) != "" {
			cfg.AgyCLI.Model = strings.TrimSpace(val)
		}
		if val, ok := os.LookupEnv("CATEGORIZER_PROVIDER"); ok && strings.TrimSpace(val) != "" {
			cfg.Categorizer.Provider = strings.TrimSpace(val)
		}
		applyCategorizerEnvOverrides(cfg)
		if valErr := ValidateReviewThreshold(cfg.Categorizer.ReviewThreshold); valErr != nil {
			cfg.Categorizer.ReviewThreshold = nil
			appendLoadWarning(cfg, fmt.Sprintf("invalid %s: %v", path, valErr))
			_, _ = fmt.Fprintf(os.Stderr, "Warning: %v (ignoring invalid review_threshold)\n", valErr)
		}
		if val, ok := os.LookupEnv("MONARCH_COOKIE"); ok && strings.TrimSpace(val) != "" {
			cfg.Monarch.Cookie = strings.TrimSpace(val)
		}
		if val, ok := os.LookupEnv("MONARCH_SYNC_TAG"); ok && strings.TrimSpace(val) != "" {
			cfg.Monarch.SyncTag = strings.TrimSpace(val)
		}
		if val, ok := os.LookupEnv("MONARCH_SYNC_TAG_COLOR"); ok && strings.TrimSpace(val) != "" {
			cfg.Monarch.SyncTagColor = strings.TrimSpace(val)
		}
		if b := getEnvBoolPtr("MONARCH_REVIEW_LOW_CONFIDENCE"); b != nil {
			cfg.Monarch.ReviewLowConfidence = b
		}
		if b := getEnvBoolPtr("MONARCH_INCLUDE_ORDER_LINKS"); b != nil {
			cfg.Monarch.IncludeOrderLinks = b
		}
		applyProviderEnvFallbacks(cfg, presence)
		mergeDefaultOwnersOverlay(cfg)
		applyServerEnvOverrides(cfg)
		return cfg
	}

	fallback := LoadFromEnv()
	if !errors.Is(err, os.ErrNotExist) {
		fallback.ConfigPath = resolveAbsConfigPath(path)
		fallback.LoadError = fmt.Errorf("failed to parse %s: %w", path, err)
		prependLoadWarning(fallback, fallback.LoadError.Error())
		_, _ = fmt.Fprintf(os.Stderr, "Warning: %s (falling back to environment variables)\n", fallback.LoadError)
	}
	mergeDefaultOwnersOverlay(fallback)
	return fallback
}

// applyProviderEnvFallbacks fills unset provider settings from environment
// variables so creating a minimal rules-only ~/.itemize/config.yaml never drops
// env-configured provider defaults across restarts, while explicit YAML values
// (including explicit max_orders: 0) continue to take precedence.
func applyProviderEnvFallbacks(cfg *Config, present providerFieldPresence) {
	if cfg == nil {
		return
	}
	if !present.walmartLookback && cfg.Providers.Walmart.LookbackDays == 0 {
		cfg.Providers.Walmart.LookbackDays = getEnvInt("WALMART_LOOKBACK_DAYS", 0)
	}
	if !present.walmartMax && cfg.Providers.Walmart.MaxOrders == 0 {
		cfg.Providers.Walmart.MaxOrders = getEnvInt("WALMART_MAX_ORDERS", 0)
	}
	if !present.costcoLookback && cfg.Providers.Costco.LookbackDays == 0 {
		cfg.Providers.Costco.LookbackDays = getEnvInt("COSTCO_LOOKBACK_DAYS", 0)
	}
	if !present.costcoMax && cfg.Providers.Costco.MaxOrders == 0 {
		cfg.Providers.Costco.MaxOrders = getEnvInt("COSTCO_MAX_ORDERS", 0)
	}
	if strings.TrimSpace(cfg.Providers.Costco.AccountName) == "" {
		cfg.Providers.Costco.AccountName = strings.TrimSpace(os.Getenv("COSTCO_ACCOUNT_NAME"))
	}
	if !present.amazonLookback && cfg.Providers.Amazon.LookbackDays == 0 {
		cfg.Providers.Amazon.LookbackDays = getEnvInt("AMAZON_LOOKBACK_DAYS", 0)
	}
	if !present.amazonMax && cfg.Providers.Amazon.MaxOrders == 0 {
		cfg.Providers.Amazon.MaxOrders = getEnvInt("AMAZON_MAX_ORDERS", 0)
	}
	if strings.TrimSpace(cfg.Providers.Amazon.AccountName) == "" {
		cfg.Providers.Amazon.AccountName = strings.TrimSpace(os.Getenv("AMAZON_ACCOUNT_NAME"))
	}
	if strings.TrimSpace(cfg.Providers.Amazon.CookieFile) == "" {
		cfg.Providers.Amazon.CookieFile = strings.TrimSpace(os.Getenv("AMAZON_COOKIE_FILE"))
	}
	if !present.targetLookback && cfg.Providers.Target.LookbackDays == 0 {
		cfg.Providers.Target.LookbackDays = getEnvInt("TARGET_LOOKBACK_DAYS", 0)
	}
	if !present.targetMax && cfg.Providers.Target.MaxOrders == 0 {
		cfg.Providers.Target.MaxOrders = getEnvInt("TARGET_MAX_ORDERS", 0)
	}
	if strings.TrimSpace(cfg.Providers.Target.AccountName) == "" {
		cfg.Providers.Target.AccountName = strings.TrimSpace(os.Getenv("TARGET_ACCOUNT_NAME"))
	}
	if !present.homedepotLookback && cfg.Providers.HomeDepot.LookbackDays == 0 {
		cfg.Providers.HomeDepot.LookbackDays = getEnvInt("HOMEDEPOT_LOOKBACK_DAYS", 0)
	}
	if !present.homedepotMax && cfg.Providers.HomeDepot.MaxOrders == 0 {
		cfg.Providers.HomeDepot.MaxOrders = getEnvInt("HOMEDEPOT_MAX_ORDERS", 0)
	}
	if strings.TrimSpace(cfg.Providers.HomeDepot.CookieFile) == "" {
		cfg.Providers.HomeDepot.CookieFile = strings.TrimSpace(os.Getenv("HOMEDEPOT_COOKIE_FILE"))
	}
}

// applyServerEnvOverrides applies ITEMIZE_API_TOKEN and
// ITEMIZE_API_ALLOWED_ORIGINS (comma-separated) over config.yaml server values.
// Blank values are treated as unset, matching every other env override.
func applyServerEnvOverrides(cfg *Config) {
	if cfg == nil {
		return
	}
	if val := strings.TrimSpace(os.Getenv("ITEMIZE_API_TOKEN")); val != "" {
		cfg.Server.APIToken = val
	}
	if val := strings.TrimSpace(os.Getenv("ITEMIZE_API_ALLOWED_ORIGINS")); val != "" {
		cfg.Server.AllowedOrigins = SplitCommaList(val)
	}
}

// SplitCommaList splits a comma-separated list, trimming whitespace and
// dropping blank entries. It always returns a non-nil slice.
func SplitCommaList(s string) []string {
	out := []string{}
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func applyCategorizerEnvOverrides(cfg *Config) {
	if cfg == nil {
		return
	}
	if raw, ok := os.LookupEnv("CATEGORIZER_REVIEW_THRESHOLD"); ok && strings.TrimSpace(raw) != "" {
		trimmed := strings.TrimSpace(raw)
		parsed, err := strconv.ParseFloat(trimmed, 64)
		if err != nil {
			appendLoadWarning(cfg, fmt.Sprintf("invalid CATEGORIZER_REVIEW_THRESHOLD %q: %v", trimmed, err))
		} else if valErr := ValidateReviewThreshold(&parsed); valErr != nil {
			appendLoadWarning(cfg, fmt.Sprintf("invalid CATEGORIZER_REVIEW_THRESHOLD %q: %v", trimmed, valErr))
		} else {
			cfg.Categorizer.ReviewThreshold = &parsed
		}
	}
	if raw, ok := os.LookupEnv("CATEGORIZER_EXPLICIT_REVIEW"); ok && strings.TrimSpace(raw) != "" {
		if b := getEnvBoolPtr("CATEGORIZER_EXPLICIT_REVIEW"); b != nil {
			cfg.Categorizer.ExplicitReview = b
		} else {
			appendLoadWarning(cfg, fmt.Sprintf("invalid CATEGORIZER_EXPLICIT_REVIEW %q: expected true/false", strings.TrimSpace(raw)))
		}
	}
}

func appendLoadWarning(cfg *Config, warn string) {
	if cfg == nil || strings.TrimSpace(warn) == "" {
		return
	}
	if cfg.LoadWarning == "" {
		cfg.LoadWarning = warn
	} else {
		cfg.LoadWarning += "; " + warn
	}
}

func prependLoadWarning(cfg *Config, warn string) {
	if cfg == nil || strings.TrimSpace(warn) == "" {
		return
	}
	if cfg.LoadWarning == "" {
		cfg.LoadWarning = warn
	} else {
		cfg.LoadWarning = warn + "; " + cfg.LoadWarning
	}
}

func mergeDefaultOwnersOverlay(cfg *Config) {
	if cfg == nil {
		return
	}
	cfg.baseOwners = cloneConfig(cfg)
	ownersPath, err := DefaultOwnersPath()
	if err != nil || ownersPath == "" {
		return
	}
	if err := MergeOwnersFromFile(cfg, ownersPath); err != nil {
		warn := err.Error()
		appendLoadWarning(cfg, warn)
		_, _ = fmt.Fprintf(os.Stderr, "Warning: %s\n", warn)
	}
}

func boolPtr(v bool) *bool {
	return &v
}

func getEnvBoolPtr(key string) *bool {
	val, ok := os.LookupEnv(key)
	if !ok {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "1", "true", "yes", "on":
		b := true
		return &b
	case "0", "false", "no", "off":
		b := false
		return &b
	default:
		return nil
	}
}

// firstNonEmpty returns the first non-empty string from its arguments.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// getEnv retrieves an environment variable with a fallback default
func getEnv(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}

// getEnvInt retrieves an integer environment variable with a fallback default
func getEnvInt(key string, fallback int) int {
	if val := os.Getenv(key); val != "" {
		var result int
		if _, err := fmt.Sscanf(val, "%d", &result); err == nil {
			return result
		}
	}
	return fallback
}

// GetAPIKey retrieves an API key from config first, then tries multiple environment variable names
// Usage: GetAPIKey(cfg.Monarch.Cookie, "MONARCH_COOKIE")
//
//	GetAPIKey(cfg.OpenAI.APIKey, "OPENAI_API_KEY", "OPENAI_APIKEY")
func (c *Config) GetAPIKey(configValue string, envVarNames ...string) string {
	// First, try the config value
	if configValue != "" {
		return configValue
	}

	// Then try each environment variable in order
	for _, envVar := range envVarNames {
		if val := os.Getenv(envVar); val != "" {
			return val
		}
	}

	return ""
}

// OwnerConfigEntry describes a configured provider or account owner mapping.
type OwnerConfigEntry struct {
	Provider string
	Account  string
	Owner    string
}

// ConfiguredAccountName returns the trimmed default account_name configured for
// provider ("amazon", "target", or "costco"), or "" when unset.
func ConfiguredAccountName(cfg *Config, provider string) string {
	if cfg == nil {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "amazon":
		return strings.TrimSpace(cfg.Providers.Amazon.AccountName)
	case "target":
		return strings.TrimSpace(cfg.Providers.Target.AccountName)
	case "costco":
		return strings.TrimSpace(cfg.Providers.Costco.AccountName)
	default:
		return ""
	}
}

// ResolveDefaultAccount resolves the effective account name for a single-provider
// operation without performing disk discovery.
//
// For amazon, empty account falls back to cfg.Providers.Amazon.AccountName, or ""
// (preserving ~/.amazon-go/cookies.json / CookieFile distinct from "default").
// For costco, empty account falls back to cfg.Providers.Costco.AccountName, or ""
// (preserving legacy ~/.costco/{config,tokens}.json distinct from "default").
// For target, empty account falls back to cfg.Providers.Target.AccountName, or "default".
// Other providers return strings.TrimSpace(account) verbatim.
func ResolveDefaultAccount(cfg *Config, provider, account string) string {
	acct := strings.TrimSpace(account)
	if acct != "" {
		return acct
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "amazon":
		return ConfiguredAccountName(cfg, "amazon")
	case "costco":
		return ConfiguredAccountName(cfg, "costco")
	case "target":
		if cfgAcct := ConfiguredAccountName(cfg, "target"); cfgAcct != "" {
			return cfgAcct
		}
		return "default"
	default:
		return ""
	}
}

// ResolveTargetOwner resolves the configured household owner for an already-
// resolved target. It never substitutes AccountName when account is empty, and
// when distinctLegacy is true (provider-level target or legacy ~/.costco/
// coexisting with named ~/.costco/accounts/default/) it returns only the
// provider-level fallback owner so legacy orders stay distinct from per-account
// mappings (including "default").
func (c *Config) ResolveTargetOwner(provider, account string, distinctLegacy bool) string {
	if c == nil {
		return ""
	}
	acct := strings.TrimSpace(account)
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "amazon":
		return resolveTargetAccountOwner(c.Providers.Amazon.AccountOwners, c.Providers.Amazon.Owner, acct, distinctLegacy, true)
	case "target":
		return resolveTargetAccountOwner(c.Providers.Target.AccountOwners, c.Providers.Target.Owner, acct, distinctLegacy, true)
	case "costco":
		return resolveTargetAccountOwner(c.Providers.Costco.AccountOwners, c.Providers.Costco.Owner, acct, distinctLegacy, false)
	case "walmart":
		return strings.TrimSpace(c.Providers.Walmart.Owner)
	case "homedepot":
		return strings.TrimSpace(c.Providers.HomeDepot.Owner)
	default:
		return ""
	}
}

func resolveTargetAccountOwner(accountOwners map[string]string, fallbackOwner, acct string, distinctLegacy, allowBlankAlias bool) string {
	if distinctLegacy && acct == "" {
		return strings.TrimSpace(fallbackOwner)
	}
	return resolveAccountOwner(accountOwners, fallbackOwner, acct, allowBlankAlias)
}

func resolveAccountOwner(accountOwners map[string]string, fallbackOwner, lookupAcct string, allowBlankAlias bool) string {
	if lookupAcct == "" {
		lookupAcct = "default"
	}
	if v := strings.TrimSpace(accountOwners[lookupAcct]); v != "" {
		return v
	}
	if allowBlankAlias && lookupAcct == "default" {
		if v := strings.TrimSpace(accountOwners[""]); v != "" {
			return v
		}
	}
	return strings.TrimSpace(fallbackOwner)
}

// ConfiguredOwners returns all non-empty provider and per-account owner mappings
// in deterministic order.
func (c *Config) ConfiguredOwners() []OwnerConfigEntry {
	if c == nil {
		return nil
	}
	var entries []OwnerConfigEntry
	if owner := strings.TrimSpace(c.Providers.Costco.Owner); owner != "" {
		entries = append(entries, OwnerConfigEntry{Provider: "costco", Owner: owner})
	}
	entries = appendSortedAccountOwners(entries, "costco", c.Providers.Costco.AccountOwners, false)
	if owner := strings.TrimSpace(c.Providers.Walmart.Owner); owner != "" {
		entries = append(entries, OwnerConfigEntry{Provider: "walmart", Owner: owner})
	}
	if owner := strings.TrimSpace(c.Providers.Amazon.Owner); owner != "" {
		entries = append(entries, OwnerConfigEntry{Provider: "amazon", Owner: owner})
	}
	entries = appendSortedAccountOwners(entries, "amazon", c.Providers.Amazon.AccountOwners, true)
	if owner := strings.TrimSpace(c.Providers.Target.Owner); owner != "" {
		entries = append(entries, OwnerConfigEntry{Provider: "target", Owner: owner})
	}
	entries = appendSortedAccountOwners(entries, "target", c.Providers.Target.AccountOwners, true)
	if owner := strings.TrimSpace(c.Providers.HomeDepot.Owner); owner != "" {
		entries = append(entries, OwnerConfigEntry{Provider: "homedepot", Owner: owner})
	}
	return entries
}

// HasAnyOwnerConfigured reports whether at least one provider or account has a
// configured Monarch owner.
func (c *Config) HasAnyOwnerConfigured() bool {
	return len(c.ConfiguredOwners()) > 0
}

func appendSortedAccountOwners(entries []OwnerConfigEntry, provider string, owners map[string]string, aliasBlankToDefault bool) []OwnerConfigEntry {
	if len(owners) == 0 {
		return entries
	}
	rawKeys := make([]string, 0, len(owners))
	for k := range owners {
		rawKeys = append(rawKeys, k)
	}
	sort.Strings(rawKeys)

	type rankedOwner struct {
		owner string
		rank  int // 3 = exact canonical key, 2 = exact legacy blank key, 1 = padded alias
	}
	normalized := make(map[string]rankedOwner, len(owners))
	for _, k := range rawKeys {
		val := strings.TrimSpace(owners[k])
		if val == "" {
			continue
		}
		acct := strings.TrimSpace(k)
		rank := 1
		switch {
		case acct != "" && k == acct:
			rank = 3
		case k == "":
			if aliasBlankToDefault {
				acct = "default"
			}
			rank = 2
		case acct == "":
			if aliasBlankToDefault {
				acct = "default"
			}
		}
		if prev, ok := normalized[acct]; !ok || rank > prev.rank {
			normalized[acct] = rankedOwner{owner: val, rank: rank}
		}
	}

	keys := make([]string, 0, len(normalized))
	for k := range normalized {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		entries = append(entries, OwnerConfigEntry{
			Provider: provider,
			Account:  k,
			Owner:    normalized[k].owner,
		})
	}
	return entries
}

// NormalizeProviderKey normalizes a stored or user-supplied provider name
// (for example, "Home Depot" or "  homedepot  ") to its canonical lookup key.
// An empty or whitespace-only name returns "".
func NormalizeProviderKey(name string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(name), " ", ""))
}
