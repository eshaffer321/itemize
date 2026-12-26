package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestLoadFromYAML(t *testing.T) {
	configPath, err := filepath.Abs(filepath.Join("..", "..", "..", "config.yaml"))
	require.NoError(t, err)

	raw, err := os.ReadFile(configPath)
	require.NoError(t, err, "checked-in config.yaml must exist at repo root")

	// Reject any dead or typoed YAML keys in the checked-in config.yaml.
	var strictCfg Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	require.NoError(t, dec.Decode(&strictCfg), "checked-in config.yaml must contain only live Config fields")

	t.Setenv("AGY_CLI_BINARY", "/opt/bin/agy-test")
	t.Setenv("AGY_CLI_MODEL", "gemini-4-test")
	t.Setenv("COSTCO_ACCOUNT_NAME", "partner")

	cfg, err := loadRaw(configPath)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.True(t, cfg.FromConfigFile)
	assert.Equal(t, "monarch_sync.db", cfg.Storage.DatabasePath)
	assert.Equal(t, "gpt-6-luna", cfg.OpenAI.Model)
	assert.Equal(t, "claude-haiku-4-5", cfg.Anthropic.Model)
	assert.Equal(t, "/opt/bin/agy-test", cfg.AgyCLI.Binary)
	assert.Equal(t, "gemini-4-test", cfg.AgyCLI.Model)
	assert.Equal(t, "partner", cfg.Providers.Costco.AccountName)
	assert.Equal(t, "#4A90D9", cfg.Monarch.SyncTagColor)
	assert.True(t, cfg.Monarch.IsReviewLowConfidenceEnabled())
	assert.True(t, cfg.Monarch.IsIncludeOrderLinksEnabled())
	assert.True(t, cfg.Providers.Walmart.IsEnabled())
	assert.Equal(t, 14, cfg.Providers.Walmart.LookbackDays)
	assert.Equal(t, "1s", cfg.Providers.HomeDepot.RateLimit)
	hdRate, err := cfg.Providers.HomeDepot.RateLimitDuration()
	require.NoError(t, err)
	assert.Equal(t, time.Second, hdRate)
	assert.Equal(t, "info", cfg.Observability.Logging.Level)
	assert.Equal(t, "json", cfg.Observability.Logging.Format)
	assert.Equal(t, "monarch_sync.log", cfg.Observability.Logging.FilePath)

	// Unset/empty COSTCO_ACCOUNT_NAME expands to empty so legacy ~/.costco/ remains default.
	t.Setenv("COSTCO_ACCOUNT_NAME", "")
	cfgEmptyAcct, err := loadRaw(configPath)
	require.NoError(t, err)
	assert.Equal(t, "", cfgEmptyAcct.Providers.Costco.AccountName)
}

func TestLoadFromEnv(t *testing.T) {
	t.Setenv("MONARCH_DB_PATH", "test.db")
	t.Setenv("MONARCH_COOKIE", "sessionid=abc; csrftoken=def")
	t.Setenv("OPENAI_API_KEY", "test-key")

	cfg := LoadFromEnv()
	assert.NotNil(t, cfg)
	assert.Equal(t, "test.db", cfg.Storage.DatabasePath)
	assert.Equal(t, "sessionid=abc; csrftoken=def", cfg.Monarch.Cookie)
	assert.Equal(t, "test-key", cfg.OpenAI.APIKey)
}

func TestLoadFromEnv_Defaults(t *testing.T) {
	home := testenv.Isolate(t)
	t.Setenv("MONARCH_DB_PATH", "")
	t.Setenv("OPENAI_MODEL", "")

	cfg := LoadFromEnv()
	assert.NotNil(t, cfg)
	assert.Equal(t, filepath.Join(home, ".itemize", "monarch_sync.db"), cfg.Storage.DatabasePath)
	assert.Equal(t, "gpt-6-luna", cfg.OpenAI.Model)
}

func TestLoadOrEnv(t *testing.T) {
	home := testenv.Isolate(t)
	t.Setenv("MONARCH_DB_PATH", "")

	// Test that LoadOrEnv falls back cleanly to ~/.itemize/monarch_sync.db when config.yaml is absent
	cfg := LoadOrEnv()
	require.NotNil(t, cfg)
	assert.Empty(t, cfg.LoadWarning)
	assert.Equal(t, filepath.Join(home, ".itemize", "monarch_sync.db"), cfg.Storage.DatabasePath)
}

func TestDefaultDatabasePath(t *testing.T) {
	t.Run("fresh install defaults to ~/.itemize/monarch_sync.db", func(t *testing.T) {
		home := testenv.Isolate(t)
		require.NoError(t, os.Unsetenv("MONARCH_DB_PATH"))

		assert.Equal(t, filepath.Join(home, ".itemize", "monarch_sync.db"), DefaultDatabasePath())
	})

	t.Run("falls back to legacy ./monarch_sync.db when ~/.itemize/monarch_sync.db does not exist", func(t *testing.T) {
		testenv.Isolate(t)
		require.NoError(t, os.Unsetenv("MONARCH_DB_PATH"))
		require.NoError(t, os.WriteFile("monarch_sync.db", []byte(""), 0o600))

		assert.Equal(t, "monarch_sync.db", DefaultDatabasePath())
	})

	t.Run("prefers ~/.itemize/monarch_sync.db when both exist", func(t *testing.T) {
		home := testenv.Isolate(t)
		require.NoError(t, os.Unsetenv("MONARCH_DB_PATH"))
		homeDB := filepath.Join(home, ".itemize", "monarch_sync.db")
		require.NoError(t, os.MkdirAll(filepath.Dir(homeDB), 0o700))
		require.NoError(t, os.WriteFile(homeDB, []byte(""), 0o600))
		require.NoError(t, os.WriteFile("monarch_sync.db", []byte(""), 0o600))

		assert.Equal(t, homeDB, DefaultDatabasePath())
	})

	t.Run("MONARCH_DB_PATH overrides default with home expansion", func(t *testing.T) {
		home := testenv.Isolate(t)
		t.Setenv("MONARCH_DB_PATH", "~/custom/my.db")

		assert.Equal(t, filepath.Join(home, "custom", "my.db"), DefaultDatabasePath())
	})
}

func TestLoadOrEnv_GlobalConfigAndRelativeDB(t *testing.T) {
	t.Run("loads ~/.itemize/config.yaml when ./config.yaml is absent and resolves relative DB path", func(t *testing.T) {
		home := testenv.Isolate(t)
		require.NoError(t, os.Unsetenv("MONARCH_DB_PATH"))

		homeCfg := filepath.Join(home, ".itemize", "config.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(homeCfg), 0o700))
		require.NoError(t, os.WriteFile(homeCfg, []byte("storage:\n  database_path: \"custom.db\"\n"), 0o600))

		cfg := LoadOrEnv()
		require.NotNil(t, cfg)
		assert.True(t, cfg.FromConfigFile)
		assert.Equal(t, filepath.Join(home, ".itemize", "custom.db"), cfg.Storage.DatabasePath)
	})

	t.Run("preserves :memory: and absolute database_path in ~/.itemize/config.yaml", func(t *testing.T) {
		home := testenv.Isolate(t)
		homeCfg := filepath.Join(home, ".itemize", "config.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(homeCfg), 0o700))

		require.NoError(t, os.WriteFile(homeCfg, []byte("storage:\n  database_path: \":memory:\"\n"), 0o600))
		cfg := LoadOrEnv()
		assert.Equal(t, ":memory:", cfg.Storage.DatabasePath)

		absDB := filepath.Join(t.TempDir(), "abs.db")
		require.NoError(t, os.WriteFile(homeCfg, []byte("storage:\n  database_path: \""+absDB+"\"\n"), 0o600))
		cfg = LoadOrEnv()
		assert.Equal(t, absDB, cfg.Storage.DatabasePath)
	})

	t.Run("resolves relative file-backed SQLite URIs against ~/.itemize/ while preserving memory and absolute URIs", func(t *testing.T) {
		home := testenv.Isolate(t)
		homeCfg := filepath.Join(home, ".itemize", "config.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(homeCfg), 0o700))

		cases := []struct {
			name string
			in   string
			want string
		}{
			{"relative URI with query", "file:monarch_sync.db?cache=shared", "file:" + filepath.Join(home, ".itemize", "monarch_sync.db") + "?cache=shared"},
			{"relative nested URI with fragment", "file:sub/my.db?cache=shared#frag", "file:" + filepath.Join(home, ".itemize", "sub", "my.db") + "?cache=shared#frag"},
			{"in-memory file URI", "file::memory:?cache=shared", "file::memory:?cache=shared"},
			{"mode=memory URI", "file:memdb1?mode=memory&cache=shared", "file:memdb1?mode=memory&cache=shared"},
			{"absolute file URI", "file:///tmp/abs.db?cache=shared", "file:///tmp/abs.db?cache=shared"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				require.NoError(t, os.WriteFile(homeCfg, []byte("storage:\n  database_path: \""+tc.in+"\"\n"), 0o600))
				cfg := LoadOrEnv()
				assert.Equal(t, tc.want, cfg.Storage.DatabasePath)
			})
		}

		t.Run("escapes URI-reserved characters in HOME while preserving existing escapes in relative URI", func(t *testing.T) {
			testenv.Isolate(t)
			specialHome := filepath.Join(t.TempDir(), "alex#work?100% home")
			t.Setenv("HOME", specialHome)
			t.Setenv("USERPROFILE", specialHome)
			specialCfg := filepath.Join(specialHome, ".itemize", "config.yaml")
			require.NoError(t, os.MkdirAll(filepath.Dir(specialCfg), 0o700))
			require.NoError(t, os.WriteFile(specialCfg, []byte("storage:\n  database_path: \"file:my%20ledger.db?cache=shared\"\n"), 0o600))

			cfg := LoadOrEnv()
			assert.Contains(t, cfg.Storage.DatabasePath, "alex%23work%3F100%25%20home/.itemize/my%20ledger.db?cache=shared")
			assert.True(t, strings.HasPrefix(cfg.Storage.DatabasePath, "file:"))
		})
	})

	t.Run("./config.yaml takes precedence over ~/.itemize/config.yaml including malformed local files", func(t *testing.T) {
		home := testenv.Isolate(t)
		homeCfg := filepath.Join(home, ".itemize", "config.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(homeCfg), 0o700))
		require.NoError(t, os.WriteFile(homeCfg, []byte("storage:\n  database_path: \"global.db\"\n"), 0o600))

		require.NoError(t, os.WriteFile("config.yaml", []byte("storage:\n  database_path: \"local.db\"\n"), 0o600))
		cfg := LoadOrEnv()
		assert.Equal(t, "local.db", cfg.Storage.DatabasePath)

		require.NoError(t, os.WriteFile("config.yaml", []byte(":\n  - [broken"), 0o600))
		bad := LoadOrEnv()
		assert.Error(t, bad.LoadError)
	})

	t.Run("omitted storage.database_path in config.yaml defaults to DefaultDatabasePath", func(t *testing.T) {
		home := testenv.Isolate(t)
		require.NoError(t, os.Unsetenv("MONARCH_DB_PATH"))
		require.NoError(t, os.WriteFile("config.yaml", []byte("monarch:\n  sync_tag: \"itemized\"\n"), 0o600))

		cfg := LoadOrEnv()
		assert.Equal(t, filepath.Join(home, ".itemize", "monarch_sync.db"), cfg.Storage.DatabasePath)
	})

	t.Run("omitted storage.database_path in ~/.itemize/config.yaml does not rebase legacy ./monarch_sync.db or relative MONARCH_DB_PATH", func(t *testing.T) {
		home := testenv.Isolate(t)
		require.NoError(t, os.Unsetenv("MONARCH_DB_PATH"))
		homeCfg := filepath.Join(home, ".itemize", "config.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(homeCfg), 0o700))
		require.NoError(t, os.WriteFile(homeCfg, []byte("monarch:\n  sync_tag: \"itemized\"\n"), 0o600))
		require.NoError(t, os.WriteFile("monarch_sync.db", []byte(""), 0o600))

		cfg := LoadOrEnv()
		assert.Equal(t, "monarch_sync.db", cfg.Storage.DatabasePath)

		t.Setenv("MONARCH_DB_PATH", "rel/custom.db")
		cfg = LoadOrEnv()
		assert.Equal(t, "rel/custom.db", cfg.Storage.DatabasePath)
	})
}

func TestLoadOrEnv_FallbackToEnv(t *testing.T) {
	testenv.Isolate(t)
	t.Setenv("MONARCH_DB_PATH", "fallback.db")

	cfg := LoadOrEnv_WithPath(filepath.Join(t.TempDir(), "nonexistent.yaml"))
	require.NotNil(t, cfg)
	assert.Empty(t, cfg.LoadWarning)
	assert.Equal(t, "fallback.db", cfg.Storage.DatabasePath)
}

func TestEnvVarExpansion(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	configContent := `
storage:
  database_path: "${TEST_DB_PATH}"
monarch:
  cookie: "${TEST_MONARCH_COOKIE}"
`

	err := os.WriteFile(configPath, []byte(configContent), 0600)
	require.NoError(t, err)

	t.Setenv("TEST_DB_PATH", "expanded.db")
	t.Setenv("TEST_MONARCH_COOKIE", "sessionid=expanded")

	cfg, err := loadRaw(configPath)
	require.NoError(t, err)
	assert.Equal(t, "expanded.db", cfg.Storage.DatabasePath)
	assert.Equal(t, "sessionid=expanded", cfg.Monarch.Cookie)
}

func TestValidateConfigPathRejectsUnsafePaths(t *testing.T) {
	tests := []string{
		"",
		"../config.yaml",
		"config.json",
	}

	for _, path := range tests {
		t.Run(path, func(t *testing.T) {
			_, _, err := validateConfigPath(path)
			require.Error(t, err)
		})
	}
}

func TestValidateConfigPathAcceptsRelativeYAMLWithinWorkingDirectory(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)
	require.NoError(t, os.Mkdir("config", 0700))
	require.NoError(t, os.WriteFile(filepath.Join("config", "local.yml"), []byte("storage: {}\n"), 0600))

	rootDir, rootPath, err := validateConfigPath(filepath.Join("config", "local.yml"))

	require.NoError(t, err)
	assert.Equal(t, ".", rootDir)
	assert.Equal(t, filepath.Join("config", "local.yml"), rootPath)
}

func TestValidateConfigPathAcceptsAbsoluteYAML(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("storage: {}\n"), 0600))

	rootDir, rootPath, err := validateConfigPath(configPath)

	require.NoError(t, err)
	assert.Equal(t, filepath.Dir(configPath), rootDir)
	assert.Equal(t, filepath.Base(configPath), rootPath)
}

func TestValidateConfigPathRejectsMissingFileAndDirectory(t *testing.T) {
	tmpDir := t.TempDir()

	_, _, err := validateConfigPath(filepath.Join(tmpDir, "missing.yaml"))
	require.Error(t, err)

	_, _, err = validateConfigPath(tmpDir + string(filepath.Separator) + "config.yaml" + string(filepath.Separator))
	require.Error(t, err)

	dirPath := filepath.Join(tmpDir, "directory.yaml")
	require.NoError(t, os.Mkdir(dirPath, 0700))

	_, _, err = validateConfigPath(dirPath)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a file")
}

func TestCategorizerConfig_LoadRulesHintsAndCacheFlag(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	content := `
categorizer:
  provider: "anthropic"
  cache_enabled: false
  exclude_categories:
    - "[TEMP] Amazon"
    - "Uncategorized"
  prompt_hints:
    - "Put protein powder in Health & Wellness."
  rules:
    - contains: "dog food"
      category: "Pets"
    - exact: "KS BATH TISSUE"
      provider: "costco"
      category: "Home & Garden"
    - regex: "(?i)cat litter"
      category: "Pets"
`
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0600))

	cfg, err := loadRaw(configPath)
	require.NoError(t, err)

	assert.Equal(t, "anthropic", cfg.Categorizer.Provider)
	assert.False(t, cfg.Categorizer.IsCacheEnabled())
	assert.Equal(t, []string{"[TEMP] Amazon", "Uncategorized"}, cfg.Categorizer.ExcludeCategories)
	assert.Equal(t, []string{"Put protein powder in Health & Wellness."}, cfg.Categorizer.PromptHints)
	require.Len(t, cfg.Categorizer.Rules, 3)
	assert.Equal(t, "dog food", cfg.Categorizer.Rules[0].Contains)
	assert.Equal(t, "Pets", cfg.Categorizer.Rules[0].Category)
	assert.Equal(t, "costco", cfg.Categorizer.Rules[1].Provider)
	assert.Equal(t, "KS BATH TISSUE", cfg.Categorizer.Rules[1].Exact)
	assert.Equal(t, "(?i)cat litter", cfg.Categorizer.Rules[2].Regex)
}

func TestCategorizerConfig_CacheEnabledDefaultsTrue(t *testing.T) {
	var cfg CategorizerConfig
	assert.True(t, cfg.IsCacheEnabled())

	enabled := true
	cfg.CacheEnabled = &enabled
	assert.True(t, cfg.IsCacheEnabled())

	disabled := false
	cfg.CacheEnabled = &disabled
	assert.False(t, cfg.IsCacheEnabled())
}

func TestLoadOrEnv_EnvOverridesLoggingConfigYAML(t *testing.T) {
	tmpDir := testenv.Isolate(t)
	configPath := filepath.Join(tmpDir, "config.yaml")

	content := `
observability:
  logging:
    level: "info"
    format: "json"
    file_path: "monarch_sync.log"
`
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0600))

	t.Setenv("LOG_LEVEL", "debug")
	t.Setenv("LOG_FORMAT", "maven")

	cfg := LoadOrEnv_WithPath(configPath)
	assert.Equal(t, "debug", cfg.Observability.Logging.Level)
	assert.Equal(t, "maven", cfg.Observability.Logging.Format)
	assert.Equal(t, "monarch_sync.log", cfg.Observability.Logging.FilePath)
}

func TestProvidersConfig_EnabledDefaultsTrueAndSupportsExplicitDisableAndAccounts(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	content := `
providers:
  walmart:
    enabled: false
  amazon:
    lookback_days: 21
    accounts:
      - personal
      - wife
`
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0600))

	cfg, err := loadRaw(configPath)
	require.NoError(t, err)

	assert.False(t, cfg.Providers.Walmart.IsEnabled(), "explicit enabled: false must disable provider")
	assert.True(t, cfg.Providers.Costco.IsEnabled(), "omitted provider section must default to enabled")
	assert.True(t, cfg.Providers.Amazon.IsEnabled(), "omitted enabled field must default to true")
	assert.True(t, cfg.Providers.Target.IsEnabled(), "omitted target section must default to enabled")
	assert.Equal(t, 21, cfg.Providers.Amazon.LookbackDays)
	assert.Equal(t, []string{"personal", "wife"}, cfg.Providers.Amazon.Accounts)
}

func TestLoadFromEnv_TargetEnvVars(t *testing.T) {
	t.Setenv("TARGET_LOOKBACK_DAYS", "30")
	t.Setenv("TARGET_MAX_ORDERS", "5")
	t.Setenv("TARGET_ACCOUNT_NAME", "partner")

	cfg := LoadFromEnv()
	assert.True(t, cfg.Providers.Target.IsEnabled())
	assert.Equal(t, 30, cfg.Providers.Target.LookbackDays)
	assert.Equal(t, 5, cfg.Providers.Target.MaxOrders)
	assert.Equal(t, "partner", cfg.Providers.Target.AccountName)
}

func TestLoad_EnvExpansionHandlesQuotesInCookieAndLoadWarningOnMalformedYAML(t *testing.T) {
	tmpDir := testenv.Isolate(t)
	t.Setenv("MONARCH_COOKIE", "")
	configPath := filepath.Join(tmpDir, "config.yaml")

	content := `
monarch:
  cookie: "${TEST_COOKIE_WITH_QUOTES}"
openai:
  model: "gpt-6-luna"
`
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0600))
	cookieVal := `sessionid=abc; g_state={"i_l":0}; csrftoken="xyz\123"`
	t.Setenv("TEST_COOKIE_WITH_QUOTES", cookieVal)
	t.Setenv("OPENAI_MODEL", "gpt-override")

	cfg := LoadOrEnv_WithPath(configPath)
	assert.Empty(t, cfg.LoadWarning)
	assert.Equal(t, cookieVal, cfg.Monarch.Cookie)
	assert.Equal(t, "gpt-override", cfg.OpenAI.Model)

	brokenPath := filepath.Join(tmpDir, "broken.yaml")
	require.NoError(t, os.WriteFile(brokenPath, []byte("providers:\n  walmart: [unclosed\n"), 0600))
	brokenCfg := LoadOrEnv_WithPath(brokenPath)
	assert.Contains(t, brokenCfg.LoadWarning, "failed to parse")
}

func TestMonarchConfig_SyncTagAndReviewLowConfidence(t *testing.T) {
	var zero MonarchConfig
	assert.True(t, zero.IsReviewLowConfidenceEnabled())

	tmpDir := testenv.Isolate(t)
	t.Setenv("MONARCH_COOKIE", "")
	configPath := filepath.Join(tmpDir, "config.yaml")
	content := `
monarch:
  cookie: "sessionid=abc"
  sync_tag: "itemized"
  sync_tag_color: "#112233"
  review_low_confidence: false
`
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0600))

	cfg, err := loadRaw(configPath)
	require.NoError(t, err)
	assert.Equal(t, "itemized", cfg.Monarch.SyncTag)
	assert.Equal(t, "#112233", cfg.Monarch.SyncTagColor)
	assert.False(t, cfg.Monarch.IsReviewLowConfidenceEnabled())

	// Explicit env vars override config.yaml values
	t.Setenv("MONARCH_SYNC_TAG", "env-tag")
	t.Setenv("MONARCH_SYNC_TAG_COLOR", "#445566")
	t.Setenv("MONARCH_REVIEW_LOW_CONFIDENCE", "true")
	overridden := LoadOrEnv_WithPath(configPath)
	assert.Equal(t, "env-tag", overridden.Monarch.SyncTag)
	assert.Equal(t, "#445566", overridden.Monarch.SyncTagColor)
	assert.True(t, overridden.Monarch.IsReviewLowConfidenceEnabled())

	// Invalid bool env leaves existing value untouched
	t.Setenv("MONARCH_REVIEW_LOW_CONFIDENCE", "maybe")
	invalidBool := LoadOrEnv_WithPath(configPath)
	assert.False(t, invalidBool.Monarch.IsReviewLowConfidenceEnabled())

	// LoadFromEnv reads false/0 values
	t.Setenv("MONARCH_REVIEW_LOW_CONFIDENCE", "0")
	fromEnv := LoadFromEnv()
	assert.False(t, fromEnv.Monarch.IsReviewLowConfidenceEnabled())
	assert.Equal(t, "env-tag", fromEnv.Monarch.SyncTag)
	assert.Equal(t, "#445566", fromEnv.Monarch.SyncTagColor)
}

func TestMonarchConfig_IncludeOrderLinks(t *testing.T) {
	var zero MonarchConfig
	assert.True(t, zero.IsIncludeOrderLinksEnabled())

	tmpDir := testenv.Isolate(t)
	configPath := filepath.Join(tmpDir, "config.yaml")
	content := `
monarch:
  cookie: "sessionid=abc"
  include_order_links: false
`
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0600))

	cfg, err := loadRaw(configPath)
	require.NoError(t, err)
	assert.False(t, cfg.Monarch.IsIncludeOrderLinksEnabled())

	t.Setenv("MONARCH_INCLUDE_ORDER_LINKS", "true")
	overridden := LoadOrEnv_WithPath(configPath)
	assert.True(t, overridden.Monarch.IsIncludeOrderLinksEnabled())

	t.Setenv("MONARCH_INCLUDE_ORDER_LINKS", "invalid")
	invalidBool := LoadOrEnv_WithPath(configPath)
	assert.False(t, invalidBool.Monarch.IsIncludeOrderLinksEnabled())

	t.Setenv("MONARCH_INCLUDE_ORDER_LINKS", "false")
	fromEnv := LoadFromEnv()
	assert.False(t, fromEnv.Monarch.IsIncludeOrderLinksEnabled())
}

func TestConfig_OwnerResolutionAndDiscovery(t *testing.T) {
	var nilCfg *Config
	assert.Equal(t, "", nilCfg.ResolveTargetOwner("amazon", "personal", false))
	assert.Nil(t, nilCfg.ConfiguredOwners())
	assert.False(t, nilCfg.HasAnyOwnerConfigured())

	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")
	content := `
providers:
  costco:
    owner: " Shared "
  walmart:
    owner: "Erick"
  amazon:
    owner: "Shared"
    account_owners:
      default: "Erick"
      wife: "Jane"
  target:
    owner: "Shared"
    account_owners:
      partner: "Jane"
`
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0600))

	cfg, err := loadRaw(configPath)
	require.NoError(t, err)

	assert.Equal(t, "Shared", cfg.ResolveTargetOwner("costco", "", false))
	assert.Equal(t, "Erick", cfg.ResolveTargetOwner("walmart", "", false))
	assert.Equal(t, "Erick", cfg.ResolveTargetOwner("amazon", "", false))
	assert.Equal(t, "Erick", cfg.ResolveTargetOwner("amazon", "default", false))
	assert.Equal(t, "Jane", cfg.ResolveTargetOwner("amazon", "wife", false))
	assert.Equal(t, "Shared", cfg.ResolveTargetOwner("amazon", "other", false))
	assert.Equal(t, "Shared", cfg.ResolveTargetOwner("target", "", false))
	assert.Equal(t, "Shared", cfg.ResolveTargetOwner("target", "default", false))
	assert.Equal(t, "Jane", cfg.ResolveTargetOwner("target", "partner", false))
	assert.Equal(t, "", cfg.ResolveTargetOwner("unknown", "", false))

	assert.True(t, cfg.HasAnyOwnerConfigured())
	assert.Equal(t, []OwnerConfigEntry{
		{Provider: "costco", Owner: "Shared"},
		{Provider: "walmart", Owner: "Erick"},
		{Provider: "amazon", Owner: "Shared"},
		{Provider: "amazon", Account: "default", Owner: "Erick"},
		{Provider: "amazon", Account: "wife", Owner: "Jane"},
		{Provider: "target", Owner: "Shared"},
		{Provider: "target", Account: "partner", Owner: "Jane"},
	}, cfg.ConfiguredOwners())
}

func TestConfig_ResolveOwner_ConfiguredAccountNameFallback(t *testing.T) {
	tests := []struct {
		name     string
		cfg      *Config
		provider string
		account  string
		want     string
	}{
		{
			name: "amazon blank account uses configured AccountName",
			cfg: func() *Config {
				c := &Config{}
				c.Providers.Amazon.Owner = "Shared"
				c.Providers.Amazon.AccountName = "wife"
				c.Providers.Amazon.AccountOwners = map[string]string{"wife": "Jane"}
				return c
			}(),
			provider: "amazon",
			account:  "",
			want:     "Jane",
		},
		{
			name: "target blank account uses configured AccountName",
			cfg: func() *Config {
				c := &Config{}
				c.Providers.Target.Owner = "Shared"
				c.Providers.Target.AccountName = "wife"
				c.Providers.Target.AccountOwners = map[string]string{"wife": "Jane"}
				return c
			}(),
			provider: "target",
			account:  "",
			want:     "Jane",
		},
		{
			name: "target blank account without AccountName falls back to default",
			cfg: func() *Config {
				c := &Config{}
				c.Providers.Target.Owner = "Shared"
				c.Providers.Target.AccountOwners = map[string]string{"default": "Erick"}
				return c
			}(),
			provider: "target",
			account:  "",
			want:     "Erick",
		},
		{
			name: "amazon unnamed account prefers default over legacy blank key",
			cfg: func() *Config {
				c := &Config{}
				c.Providers.Amazon.AccountOwners = map[string]string{"": "MemberA", "default": "Shared"}
				return c
			}(),
			provider: "amazon",
			account:  "",
			want:     "Shared",
		},
		{
			name: "amazon default lookup falls back to legacy blank key when default absent",
			cfg: func() *Config {
				c := &Config{}
				c.Providers.Amazon.AccountOwners = map[string]string{"": "MemberA"}
				return c
			}(),
			provider: "amazon",
			account:  "default",
			want:     "MemberA",
		},
		{
			name: "target default lookup falls back to legacy blank key when default absent",
			cfg: func() *Config {
				c := &Config{}
				c.Providers.Target.AccountOwners = map[string]string{"": "MemberA"}
				return c
			}(),
			provider: "target",
			account:  "default",
			want:     "MemberA",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resolved := ResolveDefaultAccount(tc.cfg, tc.provider, tc.account)
			assert.Equal(t, tc.want, tc.cfg.ResolveTargetOwner(tc.provider, resolved, false))
		})
	}

	t.Run("ConfiguredOwners normalizes legacy blank account key to default with default precedence", func(t *testing.T) {
		both := &Config{}
		both.Providers.Amazon.AccountOwners = map[string]string{"": "MemberA", "default": "Shared"}
		assert.Equal(t, []OwnerConfigEntry{
			{Provider: "amazon", Account: "default", Owner: "Shared"},
		}, both.ConfiguredOwners())

		legacyOnly := &Config{}
		legacyOnly.Providers.Amazon.AccountOwners = map[string]string{"": "MemberA"}
		assert.Equal(t, []OwnerConfigEntry{
			{Provider: "amazon", Account: "default", Owner: "MemberA"},
		}, legacyOnly.ConfiguredOwners())

		paddedCollision := &Config{}
		paddedCollision.Providers.Amazon.AccountOwners = map[string]string{
			"personal":  "MissingMember",
			"personal ": "Shared",
		}
		paddedCollision.Providers.Target.AccountOwners = map[string]string{
			"partner":  "MissingTarget",
			"partner ": "Shared",
			"":         "LegacyBlank",
			"default":  "CanonicalDefault",
		}
		assert.Equal(t, "MissingMember", paddedCollision.ResolveTargetOwner("amazon", "personal", false))
		assert.Equal(t, "MissingTarget", paddedCollision.ResolveTargetOwner("target", "partner", false))
		assert.Equal(t, "CanonicalDefault", paddedCollision.ResolveTargetOwner("target", "", false))
		assert.Equal(t, []OwnerConfigEntry{
			{Provider: "amazon", Account: "personal", Owner: "MissingMember"},
			{Provider: "target", Account: "default", Owner: "CanonicalDefault"},
			{Provider: "target", Account: "partner", Owner: "MissingTarget"},
		}, paddedCollision.ConfiguredOwners())

		blankVsPadded := &Config{}
		blankVsPadded.Providers.Amazon.AccountOwners = map[string]string{
			"":         "MissingAmazon",
			" default": "Shared",
			"   ":      "WhitespaceOnly",
		}
		blankVsPadded.Providers.Target.AccountOwners = map[string]string{
			"":         "MissingTarget",
			" default": "Shared",
			"   ":      "WhitespaceOnly",
		}
		assert.Equal(t, "MissingAmazon", blankVsPadded.ResolveTargetOwner("amazon", "default", false))
		assert.Equal(t, "MissingAmazon", blankVsPadded.ResolveTargetOwner("amazon", "", false))
		assert.Equal(t, "MissingTarget", blankVsPadded.ResolveTargetOwner("target", "default", false))
		assert.Equal(t, "MissingTarget", blankVsPadded.ResolveTargetOwner("target", "", false))
		assert.Equal(t, []OwnerConfigEntry{
			{Provider: "amazon", Account: "default", Owner: "MissingAmazon"},
			{Provider: "target", Account: "default", Owner: "MissingTarget"},
		}, blankVsPadded.ConfiguredOwners())
	})
}

func TestConfig_ZeroAPIKeyLLMSettingsAndEnvOverrides(t *testing.T) {
	tmpDir := testenv.Isolate(t)
	configPath := filepath.Join(tmpDir, "config.yaml")
	content := `
storage:
  database_path: "yaml-only.db"
openai:
  model: "llama3.2"
  base_url: "http://localhost:11434/v1"
claude_cli:
  binary: "/usr/local/bin/claude"
  model: "haiku"
agy_cli:
  binary: "/usr/local/bin/agy"
  model: "gemini-4-hydrogen-low"
categorizer:
  provider: "openai"
`
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0600))

	t.Setenv("MONARCH_DB_PATH", "")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("CLAUDE_CLI_BINARY", "")
	t.Setenv("CLAUDE_CLI_MODEL", "")
	t.Setenv("AGY_CLI_BINARY", "")
	t.Setenv("AGY_CLI_MODEL", "")
	t.Setenv("CATEGORIZER_PROVIDER", "")

	cfg, err := loadRaw(configPath)
	require.NoError(t, err)
	assert.Equal(t, "yaml-only.db", cfg.Storage.DatabasePath)
	assert.Equal(t, "http://localhost:11434/v1", cfg.OpenAI.BaseURL)
	assert.Equal(t, "/usr/local/bin/claude", cfg.ClaudeCLI.Binary)
	assert.Equal(t, "haiku", cfg.ClaudeCLI.Model)
	assert.Equal(t, "/usr/local/bin/agy", cfg.AgyCLI.Binary)
	assert.Equal(t, "gemini-4-hydrogen-low", cfg.AgyCLI.Model)
	assert.Equal(t, "openai", cfg.Categorizer.Provider)

	// Env overrides config.yaml while preserving YAML-only fields
	t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:1234/v1")
	t.Setenv("CLAUDE_CLI_BINARY", "/opt/bin/claude")
	t.Setenv("CLAUDE_CLI_MODEL", "sonnet")
	t.Setenv("AGY_CLI_BINARY", "/opt/bin/agy")
	t.Setenv("AGY_CLI_MODEL", "gemini-4-neon")
	t.Setenv("CATEGORIZER_PROVIDER", "agy-cli")
	overridden := LoadOrEnv_WithPath(configPath)
	assert.Equal(t, "yaml-only.db", overridden.Storage.DatabasePath)
	assert.Equal(t, "http://127.0.0.1:1234/v1", overridden.OpenAI.BaseURL)
	assert.Equal(t, "/opt/bin/claude", overridden.ClaudeCLI.Binary)
	assert.Equal(t, "sonnet", overridden.ClaudeCLI.Model)
	assert.Equal(t, "/opt/bin/agy", overridden.AgyCLI.Binary)
	assert.Equal(t, "gemini-4-neon", overridden.AgyCLI.Model)
	assert.Equal(t, "agy-cli", overridden.Categorizer.Provider)

	// LoadFromEnv picks up the same env vars
	fromEnv := LoadFromEnv()
	assert.Equal(t, "http://127.0.0.1:1234/v1", fromEnv.OpenAI.BaseURL)
	assert.Equal(t, "/opt/bin/claude", fromEnv.ClaudeCLI.Binary)
	assert.Equal(t, "sonnet", fromEnv.ClaudeCLI.Model)
	assert.Equal(t, "/opt/bin/agy", fromEnv.AgyCLI.Binary)
	assert.Equal(t, "gemini-4-neon", fromEnv.AgyCLI.Model)
	assert.Equal(t, "agy-cli", fromEnv.Categorizer.Provider)
}

func TestCategorizerConfig_MaxFewShotExamplesYAML(t *testing.T) {
	tmpDir := t.TempDir()

	t.Run("omitted leaves nil default", func(t *testing.T) {
		p := filepath.Join(tmpDir, "omitted.yaml")
		require.NoError(t, os.WriteFile(p, []byte("categorizer:\n  provider: openai\n"), 0600))
		cfg, err := loadRaw(p)
		require.NoError(t, err)
		assert.Nil(t, cfg.Categorizer.MaxFewShotExamples)
	})

	t.Run("explicit zero disables few-shot injection", func(t *testing.T) {
		p := filepath.Join(tmpDir, "zero.yaml")
		require.NoError(t, os.WriteFile(p, []byte("categorizer:\n  max_few_shot_examples: 0\n"), 0600))
		cfg, err := loadRaw(p)
		require.NoError(t, err)
		require.NotNil(t, cfg.Categorizer.MaxFewShotExamples)
		assert.Equal(t, 0, *cfg.Categorizer.MaxFewShotExamples)
	})

	t.Run("positive integer sets custom cap", func(t *testing.T) {
		p := filepath.Join(tmpDir, "positive.yaml")
		require.NoError(t, os.WriteFile(p, []byte("categorizer:\n  max_few_shot_examples: 8\n"), 0600))
		cfg, err := loadRaw(p)
		require.NoError(t, err)
		require.NotNil(t, cfg.Categorizer.MaxFewShotExamples)
		assert.Equal(t, 8, *cfg.Categorizer.MaxFewShotExamples)
	})
}

func TestCategorizerBackendConfig_YAMLAndEnvOverrides(t *testing.T) {
	tmpDir := testenv.Isolate(t)

	t.Run("valid YAML fields and env overrides", func(t *testing.T) {
		p := filepath.Join(tmpDir, "valid.yaml")
		content := `
openai:
  decisions_model: "gpt-6-luna"
categorizer:
  provider: "openai-decisions"
  review_threshold: 0.46
  explicit_review: true
`
		require.NoError(t, os.WriteFile(p, []byte(content), 0600))

		t.Setenv("OPENAI_DECISIONS_MODEL", "")
		t.Setenv("CATEGORIZER_REVIEW_THRESHOLD", "")
		t.Setenv("CATEGORIZER_EXPLICIT_REVIEW", "")

		cfg, err := loadRaw(p)
		require.NoError(t, err)
		assert.Equal(t, "gpt-6-luna", cfg.OpenAI.DecisionsModel)
		require.NotNil(t, cfg.Categorizer.ReviewThreshold)
		assert.InDelta(t, 0.46, *cfg.Categorizer.ReviewThreshold, 1e-9)
		require.NotNil(t, cfg.Categorizer.ExplicitReview)
		assert.True(t, *cfg.Categorizer.ExplicitReview)

		t.Setenv("OPENAI_DECISIONS_MODEL", "gpt-custom-decisions")
		t.Setenv("CATEGORIZER_REVIEW_THRESHOLD", "0.7")
		t.Setenv("CATEGORIZER_EXPLICIT_REVIEW", "false")
		overridden := LoadOrEnv_WithPath(p)
		assert.Empty(t, overridden.LoadWarning)
		assert.Equal(t, "gpt-custom-decisions", overridden.OpenAI.DecisionsModel)
		require.NotNil(t, overridden.Categorizer.ReviewThreshold)
		assert.InDelta(t, 0.7, *overridden.Categorizer.ReviewThreshold, 1e-9)
		require.NotNil(t, overridden.Categorizer.ExplicitReview)
		assert.False(t, *overridden.Categorizer.ExplicitReview)

		fromEnv := LoadFromEnv()
		assert.Empty(t, fromEnv.LoadWarning)
		assert.Equal(t, "gpt-custom-decisions", fromEnv.OpenAI.DecisionsModel)
		require.NotNil(t, fromEnv.Categorizer.ReviewThreshold)
		assert.InDelta(t, 0.7, *fromEnv.Categorizer.ReviewThreshold, 1e-9)
		require.NotNil(t, fromEnv.Categorizer.ExplicitReview)
		assert.False(t, *fromEnv.Categorizer.ExplicitReview)
	})

	t.Run("YAML rejects out-of-range review_threshold", func(t *testing.T) {
		for _, raw := range []string{"0", "-0.2", "1.01", ".nan", ".inf"} {
			p := filepath.Join(tmpDir, "bad_"+raw+".yaml")
			require.NoError(t, os.WriteFile(p, []byte("categorizer:\n  review_threshold: "+raw+"\n"), 0600))
			parsed, err := loadRaw(p)
			require.NoError(t, err)
			require.Error(t, ValidateReviewThreshold(parsed.Categorizer.ReviewThreshold), "threshold %s must fail validation", raw)
			loaded := LoadOrEnv_WithPath(p)
			assert.Contains(t, loaded.LoadWarning, "review_threshold", "threshold %s must emit LoadWarning", raw)
		}
	})

	t.Run("invalid env values append LoadWarning without clobbering prior warning", func(t *testing.T) {
		brokenPath := filepath.Join(tmpDir, "broken.yaml")
		require.NoError(t, os.WriteFile(brokenPath, []byte("categorizer: [unclosed\n"), 0600))

		t.Setenv("CATEGORIZER_REVIEW_THRESHOLD", "1.5")
		t.Setenv("CATEGORIZER_EXPLICIT_REVIEW", "maybe")

		cfg := LoadOrEnv_WithPath(brokenPath)
		assert.Nil(t, cfg.Categorizer.ReviewThreshold)
		assert.Nil(t, cfg.Categorizer.ExplicitReview)
		assert.Contains(t, cfg.LoadWarning, "failed to parse")
		assert.Contains(t, cfg.LoadWarning, "CATEGORIZER_REVIEW_THRESHOLD")
		assert.Contains(t, cfg.LoadWarning, "CATEGORIZER_EXPLICIT_REVIEW")

		t.Setenv("CATEGORIZER_REVIEW_THRESHOLD", "NaN")
		envOnly := LoadFromEnv()
		assert.Nil(t, envOnly.Categorizer.ReviewThreshold)
		assert.Contains(t, envOnly.LoadWarning, "CATEGORIZER_REVIEW_THRESHOLD")
	})

	t.Run("valid env review_threshold overrides invalid YAML threshold and preserves other YAML settings", func(t *testing.T) {
		p := filepath.Join(tmpDir, "bad_thresh.yaml")
		content := `
storage:
  database_path: "keep-me.db"
categorizer:
  review_threshold: 0
  prompt_hints:
    - "Keep this hint"
`
		require.NoError(t, os.WriteFile(p, []byte(content), 0600))

		t.Setenv("CATEGORIZER_REVIEW_THRESHOLD", "0.8")
		cfg := LoadOrEnv_WithPath(p)
		assert.Empty(t, cfg.LoadWarning)
		assert.Equal(t, "keep-me.db", cfg.Storage.DatabasePath)
		assert.Equal(t, []string{"Keep this hint"}, cfg.Categorizer.PromptHints)
		require.NotNil(t, cfg.Categorizer.ReviewThreshold)
		assert.InDelta(t, 0.8, *cfg.Categorizer.ReviewThreshold, 1e-9)

		// Without env override, invalid YAML threshold is cleared and recorded in LoadWarning while preserving YAML settings.
		t.Setenv("CATEGORIZER_REVIEW_THRESHOLD", "")
		withoutEnv := LoadOrEnv_WithPath(p)
		assert.Nil(t, withoutEnv.Categorizer.ReviewThreshold)
		assert.Equal(t, "keep-me.db", withoutEnv.Storage.DatabasePath)
		assert.Contains(t, withoutEnv.LoadWarning, "review_threshold")
	})
}

func TestLoadOrEnv_EnvOverridesAPIKeysOverConfigYAML(t *testing.T) {
	tmpDir := testenv.Isolate(t)
	p := filepath.Join(tmpDir, "config.yaml")
	content := `
openai:
  api_key: "sk-yaml-openai"
anthropic:
  api_key: "sk-ant-yaml"
`
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))

	t.Setenv("OPENAI_API_KEY", "sk-env-openai")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env")
	cfg := LoadOrEnv_WithPath(p)
	assert.Equal(t, "sk-env-openai", cfg.OpenAI.APIKey)
	assert.Equal(t, "sk-ant-env", cfg.Anthropic.APIKey)

	// Secondary env var aliases also override config.yaml when primary env vars are unset.
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_APIKEY", "sk-env-alias")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("CLAUDE_API_KEY", "sk-claude-alias")
	cfgAlias := LoadOrEnv_WithPath(p)
	assert.Equal(t, "sk-env-alias", cfgAlias.OpenAI.APIKey)
	assert.Equal(t, "sk-claude-alias", cfgAlias.Anthropic.APIKey)
}

func TestChatGPTConfig_YAMLAndEnvOverride(t *testing.T) {
	tmpDir := testenv.Isolate(t)
	p := filepath.Join(tmpDir, "config.yaml")
	content := `
chatgpt:
  model: "gpt-5.4-mini"
categorizer:
  provider: "chatgpt"
`
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))

	t.Setenv("CATEGORIZER_PROVIDER", "")
	t.Setenv("CHATGPT_MODEL", "")
	cfg := LoadOrEnv_WithPath(p)
	assert.Equal(t, "chatgpt", cfg.Categorizer.Provider)
	assert.Equal(t, "gpt-5.4-mini", cfg.ChatGPT.Model)

	t.Setenv("CHATGPT_MODEL", "gpt-5.4")
	overridden := LoadOrEnv_WithPath(p)
	assert.Equal(t, "gpt-5.4", overridden.ChatGPT.Model)

	fromEnv := LoadFromEnv()
	assert.Equal(t, "gpt-5.4", fromEnv.ChatGPT.Model)
}

func TestOpenRouterConfig_YAMLAndEnvOverride(t *testing.T) {
	tmpDir := testenv.Isolate(t)
	p := filepath.Join(tmpDir, "config.yaml")
	content := `
openrouter:
  api_key: "sk-or-v1-yaml"
  model: "openrouter/free"
categorizer:
  provider: "openrouter"
`
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))

	t.Setenv("CATEGORIZER_PROVIDER", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("OPENROUTER_MODEL", "")
	cfg := LoadOrEnv_WithPath(p)
	assert.Equal(t, "openrouter", cfg.Categorizer.Provider)
	assert.Equal(t, "sk-or-v1-yaml", cfg.OpenRouter.APIKey)
	assert.Equal(t, "openrouter/free", cfg.OpenRouter.Model)

	t.Setenv("OPENROUTER_API_KEY", "sk-or-v1-env")
	t.Setenv("OPENROUTER_MODEL", "anthropic/claude-haiku-4.5")
	overridden := LoadOrEnv_WithPath(p)
	assert.Equal(t, "sk-or-v1-env", overridden.OpenRouter.APIKey)
	assert.Equal(t, "anthropic/claude-haiku-4.5", overridden.OpenRouter.Model)

	fromEnv := LoadFromEnv()
	assert.Equal(t, "sk-or-v1-env", fromEnv.OpenRouter.APIKey)
	assert.Equal(t, "anthropic/claude-haiku-4.5", fromEnv.OpenRouter.Model)
}

func TestGeminiConfig_YAMLAndEnvOverride(t *testing.T) {
	tmpDir := testenv.Isolate(t)
	p := filepath.Join(tmpDir, "config.yaml")
	content := `
gemini:
  api_key: "AIza-yaml-key"
  model: "gemini-3.5-flash-lite"
categorizer:
  provider: "gemini"
`
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))

	t.Setenv("CATEGORIZER_PROVIDER", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GEMINI_MODEL", "")
	cfg := LoadOrEnv_WithPath(p)
	assert.Equal(t, "gemini", cfg.Categorizer.Provider)
	assert.Equal(t, "AIza-yaml-key", cfg.Gemini.APIKey)
	assert.Equal(t, "gemini-3.5-flash-lite", cfg.Gemini.Model)

	t.Setenv("GEMINI_API_KEY", "  AIza-env-key  ")
	t.Setenv("GEMINI_MODEL", "  gemini-flash-lite-latest  ")
	overridden := LoadOrEnv_WithPath(p)
	assert.Equal(t, "AIza-env-key", overridden.Gemini.APIKey)
	assert.Equal(t, "gemini-flash-lite-latest", overridden.Gemini.Model)

	fromEnv := LoadFromEnv()
	assert.Equal(t, "AIza-env-key", fromEnv.Gemini.APIKey)
	assert.Equal(t, "gemini-flash-lite-latest", fromEnv.Gemini.Model)
}

func TestLoadOrEnv_MonarchCookieEnvOverridesConfigYAML(t *testing.T) {
	tmpDir := testenv.Isolate(t)
	p := filepath.Join(tmpDir, "config.yaml")
	content := `
monarch:
  cookie: "sessionid=yaml; csrftoken=yaml"
`
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))

	t.Run("unset env keeps config.yaml cookie", func(t *testing.T) {
		t.Setenv("MONARCH_COOKIE", "")
		cfg := LoadOrEnv_WithPath(p)
		assert.Empty(t, cfg.LoadWarning)
		assert.Equal(t, "sessionid=yaml; csrftoken=yaml", cfg.Monarch.Cookie)
	})

	t.Run("whitespace-only env keeps config.yaml cookie", func(t *testing.T) {
		t.Setenv("MONARCH_COOKIE", "   \t  ")
		cfg := LoadOrEnv_WithPath(p)
		assert.Empty(t, cfg.LoadWarning)
		assert.Equal(t, "sessionid=yaml; csrftoken=yaml", cfg.Monarch.Cookie)
	})

	t.Run("explicit MONARCH_COOKIE env overrides config.yaml cookie and trims whitespace", func(t *testing.T) {
		envCookie := `sessionid=env; g_state={"i_l":0}; csrftoken="xyz\123"`
		t.Setenv("MONARCH_COOKIE", "  "+envCookie+"  ")

		cfg := LoadOrEnv_WithPath(p)
		assert.Empty(t, cfg.LoadWarning)
		assert.Equal(t, envCookie, cfg.Monarch.Cookie)
		assert.Equal(t, envCookie, cfg.GetAPIKey(cfg.Monarch.Cookie, "MONARCH_COOKIE"))

		fromEnv := LoadFromEnv()
		assert.Equal(t, envCookie, fromEnv.Monarch.Cookie)
	})
}

func TestLoad_IgnoresRemovedLegacyYAMLFields(t *testing.T) {
	tmpDir := testenv.Isolate(t)
	p := filepath.Join(tmpDir, "legacy.yaml")
	content := `
providers:
  walmart:
    enabled: true
    rate_limit: 2s
    lookback_days: 10
    debug: true
  costco:
    enabled: true
    rate_limit: 2s
    debug: false
    email: "member@example.com"
    password: "legacy-unused-password"
  amazon:
    enabled: true
    rate_limit: 1s
    debug: false
  target:
    enabled: true
    rate_limit: 3s
    debug: false
observability:
  logging:
    level: "warn"
    format: "json"
  metrics:
    enabled: true
    port: 9090
  tracing:
    enabled: false
    endpoint: "localhost:4317"
`
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))

	cfg, err := loadRaw(p)
	require.NoError(t, err)
	assert.Equal(t, 10, cfg.Providers.Walmart.LookbackDays)
	assert.Equal(t, "member@example.com", cfg.Providers.Costco.Email)
	assert.Equal(t, "warn", cfg.Observability.Logging.Level)
}

func TestNormalizeProviderKey(t *testing.T) {
	assert.Equal(t, "", NormalizeProviderKey(""))
	assert.Equal(t, "", NormalizeProviderKey("   "))
	assert.Equal(t, "homedepot", NormalizeProviderKey("Home Depot"))
	assert.Equal(t, "homedepot", NormalizeProviderKey("  homedepot  "))
	assert.Equal(t, "walmart", NormalizeProviderKey("Walmart"))
}

func TestCostcoMultiAccountConfigAndOwners(t *testing.T) {
	dir := testenv.Isolate(t)

	t.Setenv("COSTCO_ACCOUNT_NAME", "partner")
	envCfg := LoadFromEnv()
	assert.Equal(t, "partner", envCfg.Providers.Costco.AccountName)
	assert.Equal(t, "partner", ConfiguredAccountName(envCfg, "costco"))
	assert.Equal(t, "partner", ResolveDefaultAccount(envCfg, "costco", ""))
	assert.Equal(t, "explicit", ResolveDefaultAccount(envCfg, "costco", " explicit "))

	t.Setenv("COSTCO_ACCOUNT_NAME", "")
	emptyEnvCfg := LoadFromEnv()
	assert.Equal(t, "", ResolveDefaultAccount(emptyEnvCfg, "costco", ""))

	yamlPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(yamlPath, []byte(`providers:
  costco:
    account_name: "partner"
    accounts:
      - default
      - partner
    owner: "Shared"
    account_owners:
      default: "Erick"
      partner: "Jane"
`), 0o600))

	cfg := LoadOrEnv_WithPath(yamlPath)
	assert.Equal(t, "partner", cfg.Providers.Costco.AccountName)
	assert.Equal(t, []string{"default", "partner"}, cfg.Providers.Costco.Accounts)
	assert.Equal(t, "Jane", cfg.ResolveTargetOwner("costco", "partner", false))
	assert.Equal(t, "Erick", cfg.ResolveTargetOwner("costco", "default", false))
	assert.Equal(t, "Jane", cfg.ResolveTargetOwner("costco", ResolveDefaultAccount(cfg, "costco", ""), false), "empty account uses configured AccountName")
	assert.Equal(t, "Shared", cfg.ResolveTargetOwner("costco", "unmapped", false), "unmapped account falls back to provider owner")

	// When AccountName is empty, ResolveTargetOwner("costco", "", false) checks "default" then Owner.
	noDefaultName := &Config{
		Providers: ProvidersConfig{
			Costco: CostcoConfig{
				Owner: "Shared",
				AccountOwners: map[string]string{
					"default": "Erick",
					"partner": "Jane",
				},
			},
		},
	}
	assert.Equal(t, "Erick", noDefaultName.ResolveTargetOwner("costco", "", false))
	assert.Equal(t, "Erick", noDefaultName.ResolveTargetOwner("costco", "default", false))
	assert.Equal(t, "Jane", noDefaultName.ResolveTargetOwner("costco", "partner", false))
	assert.Equal(t, "Shared", noDefaultName.ResolveTargetOwner("costco", "other", false))

	// Costco never aliases AccountOwners[""] to named "default": named "default"
	// falls back to Costco.Owner, and ConfiguredOwners keeps "" and "default" distinct
	// (while Amazon retains legacy "" -> "default" aliasing).
	blankKeyCfg := &Config{
		Providers: ProvidersConfig{
			Costco: CostcoConfig{
				Owner:         "Shared",
				AccountOwners: map[string]string{"": "BlankKeyOwner"},
			},
			Amazon: AmazonConfig{
				AccountOwners: map[string]string{"": "AmazonLegacy"},
			},
		},
	}
	assert.Equal(t, "Shared", blankKeyCfg.ResolveTargetOwner("costco", "", false))
	assert.Equal(t, "Shared", blankKeyCfg.ResolveTargetOwner("costco", "default", false))
	assert.Equal(t, "AmazonLegacy", blankKeyCfg.ResolveTargetOwner("amazon", "default", false))
	assert.Equal(t, []OwnerConfigEntry{
		{Provider: "costco", Owner: "Shared"},
		{Provider: "costco", Account: "", Owner: "BlankKeyOwner"},
		{Provider: "amazon", Account: "default", Owner: "AmazonLegacy"},
	}, blankKeyCfg.ConfiguredOwners())
	bothKeysCfg := &Config{
		Providers: ProvidersConfig{
			Costco: CostcoConfig{
				AccountOwners: map[string]string{"": "BlankKeyOwner", "default": "NamedDefault"},
			},
		},
	}
	assert.Equal(t, []OwnerConfigEntry{
		{Provider: "costco", Account: "", Owner: "BlankKeyOwner"},
		{Provider: "costco", Account: "default", Owner: "NamedDefault"},
	}, bothKeysCfg.ConfiguredOwners())

	// ConfiguredOwners emits provider fallback + sorted per-account owners.
	assert.Equal(t, []OwnerConfigEntry{
		{Provider: "costco", Owner: "Shared"},
		{Provider: "costco", Account: "default", Owner: "Erick"},
		{Provider: "costco", Account: "partner", Owner: "Jane"},
	}, cfg.ConfiguredOwners())
	assert.True(t, cfg.HasAnyOwnerConfigured())

	// CloneBaseOwners deep-copies Costco Accounts and AccountOwners.
	cloned := cfg.CloneBaseOwners()
	cloned.Providers.Costco.Accounts[0] = "mutated"
	cloned.Providers.Costco.AccountOwners["partner"] = "Mutated"
	assert.Equal(t, "default", cfg.Providers.Costco.Accounts[0])
	assert.Equal(t, "Jane", cfg.Providers.Costco.AccountOwners["partner"])

	// Custom YAML omitting providers.costco.account_name falls back to COSTCO_ACCOUNT_NAME,
	// while explicit YAML account_name takes precedence over the env fallback.
	t.Setenv("COSTCO_ACCOUNT_NAME", "partner")
	omittedYAML := filepath.Join(dir, "omitted-account.yaml")
	require.NoError(t, os.WriteFile(omittedYAML, []byte("providers:\n  costco:\n    enabled: true\n"), 0o600))
	omittedCfg := LoadOrEnv_WithPath(omittedYAML)
	assert.Equal(t, "partner", omittedCfg.Providers.Costco.AccountName)
	assert.Equal(t, "partner", ResolveDefaultAccount(omittedCfg, "costco", ""))

	explicitYAML := filepath.Join(dir, "explicit-account.yaml")
	require.NoError(t, os.WriteFile(explicitYAML, []byte("providers:\n  costco:\n    account_name: \"yaml-acct\"\n"), 0o600))
	explicitCfg := LoadOrEnv_WithPath(explicitYAML)
	assert.Equal(t, "yaml-acct", explicitCfg.Providers.Costco.AccountName)
	assert.Equal(t, "yaml-acct", ResolveDefaultAccount(explicitCfg, "costco", ""))

	// ResolveTargetOwner never substitutes AccountName and isolates coexisting legacy
	// accounts from AccountOwners["default"] when distinctLegacy is true.
	var nilCfg *Config
	assert.Equal(t, "", nilCfg.ResolveTargetOwner("costco", "", false))
	targetCfg := &Config{
		Providers: ProvidersConfig{
			Costco: CostcoConfig{
				AccountName:   "partner",
				Owner:         "Erick",
				AccountOwners: map[string]string{"default": "Jane", "partner": "Shared"},
			},
			Amazon:    AmazonConfig{AccountName: "wife", AccountOwners: map[string]string{"default": "Erick", "wife": "Jane"}},
			Target:    TargetConfig{AccountName: "wife", AccountOwners: map[string]string{"default": "Shared"}},
			Walmart:   WalmartConfig{Owner: "Erick"},
			HomeDepot: HomeDepotConfig{Owner: "Shared"},
		},
	}
	assert.Equal(t, "Jane", targetCfg.ResolveTargetOwner("costco", "default", false))
	assert.Equal(t, "Erick", targetCfg.ResolveTargetOwner("costco", "", true), "distinctLegacy falls back to provider owner, not AccountOwners[default]")
	assert.Equal(t, "Shared", targetCfg.ResolveTargetOwner("costco", "partner", false))
	targetCfg.Providers.Costco.AccountOwners[""] = "BlankKeyOnly"
	assert.Equal(t, "Erick", targetCfg.ResolveTargetOwner("costco", "", true), "distinctLegacy uses Costco.Owner consistently even if blank AccountOwners key exists")
	assert.Equal(t, "Erick", targetCfg.ResolveTargetOwner("amazon", "default", false))
	assert.Equal(t, "Shared", targetCfg.ResolveTargetOwner("target", "default", false))
	assert.Equal(t, "Erick", targetCfg.ResolveTargetOwner("walmart", "", false))
	assert.Equal(t, "Shared", targetCfg.ResolveTargetOwner("homedepot", "", false))
	assert.Equal(t, "", targetCfg.ResolveTargetOwner("unknown", "", false))
}
