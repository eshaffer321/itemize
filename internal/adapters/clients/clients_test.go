package clients

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agycliclient "github.com/eshaffer321/itemize/internal/adapters/clients/agycli"
	anthropicclient "github.com/eshaffer321/itemize/internal/adapters/clients/anthropic"
	claudecliclient "github.com/eshaffer321/itemize/internal/adapters/clients/claudecli"
	openaiclient "github.com/eshaffer321/itemize/internal/adapters/clients/openai"
	openrouterclient "github.com/eshaffer321/itemize/internal/adapters/clients/openrouter"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func selectTestChatBackend(t *testing.T, cfg *config.Config, logger *slog.Logger) (LLMClient, categorizer.BackendInfo, []string, error) {
	t.Helper()
	backend, warnings, _, err := SelectBackend(cfg, logger)
	if err != nil {
		return nil, categorizer.BackendInfo{}, warnings, err
	}
	diag, ok := backend.(*chatDiagnosticBackend)
	require.True(t, ok, "expected *chatDiagnosticBackend")
	return diag.raw, backend.Info(), warnings, nil
}

func TestSelectBackend_ExplicitOpenAI(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{
		OpenAI:      config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
		Categorizer: config.CategorizerConfig{Provider: "openai"},
	}

	raw, info, _, err := selectTestChatBackend(t, cfg, discardLogger())

	require.NoError(t, err)
	_, ok := raw.(*openaiclient.Client)
	assert.True(t, ok, "expected openai client")
	assert.Equal(t, "gpt-test", info.Model)
}

func TestSelectBackend_ExplicitOpenAI_MissingKey(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{
		Categorizer: config.CategorizerConfig{Provider: "openai"},
	}

	_, _, _, err := selectTestChatBackend(t, cfg, discardLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "OPENAI_API_KEY")
}

func TestSelectBackend_ExplicitAnthropic(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{
		Anthropic:   config.AnthropicConfig{APIKey: "anth-key", Model: "claude-test"},
		Categorizer: config.CategorizerConfig{Provider: "anthropic"},
	}

	raw, info, _, err := selectTestChatBackend(t, cfg, discardLogger())

	require.NoError(t, err)
	_, ok := raw.(*anthropicclient.Client)
	assert.True(t, ok, "expected anthropic client")
	assert.Equal(t, "claude-test", info.Model)
}

func TestSelectBackend_ExplicitAnthropic_DefaultsModelWhenMissing(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{
		Anthropic:   config.AnthropicConfig{APIKey: "anth-key"},
		Categorizer: config.CategorizerConfig{Provider: "anthropic"},
	}

	raw, info, _, err := selectTestChatBackend(t, cfg, discardLogger())

	require.NoError(t, err)
	_, ok := raw.(*anthropicclient.Client)
	assert.True(t, ok, "expected anthropic client")
	assert.Equal(t, defaultAnthropicModel, info.Model)
}

func TestSelectBackend_ExplicitAnthropic_MissingKey(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{
		Categorizer: config.CategorizerConfig{Provider: "anthropic"},
	}

	_, _, _, err := selectTestChatBackend(t, cfg, discardLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "ANTHROPIC_API_KEY")
}

func TestSelectBackend_UnknownProvider(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{
		Categorizer: config.CategorizerConfig{Provider: "unknown-provider"},
	}

	_, _, _, err := selectTestChatBackend(t, cfg, discardLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown categorizer provider")
}

func TestSelectBackend_AutoDetect_OpenAIOnly(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{
		OpenAI: config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
	}

	raw, info, _, err := selectTestChatBackend(t, cfg, discardLogger())

	require.NoError(t, err)
	_, ok := raw.(*openaiclient.Client)
	assert.True(t, ok)
	assert.Equal(t, "gpt-test", info.Model)
}

func TestSelectBackend_AutoDetect_AnthropicOnly(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{
		Anthropic: config.AnthropicConfig{APIKey: "anth-key", Model: "claude-test"},
	}

	raw, info, _, err := selectTestChatBackend(t, cfg, discardLogger())

	require.NoError(t, err)
	_, ok := raw.(*anthropicclient.Client)
	assert.True(t, ok)
	assert.Equal(t, "claude-test", info.Model)
}

func TestSelectBackend_AutoDetect_AnthropicOnly_DefaultsModelWhenMissing(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{
		Anthropic: config.AnthropicConfig{APIKey: "anth-key"},
	}

	raw, info, _, err := selectTestChatBackend(t, cfg, discardLogger())

	require.NoError(t, err)
	_, ok := raw.(*anthropicclient.Client)
	assert.True(t, ok)
	assert.Equal(t, defaultAnthropicModel, info.Model)
}

func TestSelectBackend_AutoDetect_BothKeysPrefersOpenAI(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{
		OpenAI:    config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
		Anthropic: config.AnthropicConfig{APIKey: "anth-key", Model: "claude-test"},
	}

	raw, info, _, err := selectTestChatBackend(t, cfg, discardLogger())

	require.NoError(t, err)
	_, ok := raw.(*openaiclient.Client)
	assert.True(t, ok, "both keys set without explicit provider should default to openai")
	assert.Equal(t, "gpt-test", info.Model)
}

func TestSelectBackend_AutoDetect_NoKeys(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{}

	_, _, _, err := selectTestChatBackend(t, cfg, discardLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no LLM API key configured")
}

func TestSelectBackend_CaseInsensitiveProvider(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{
		Anthropic:   config.AnthropicConfig{APIKey: "anth-key", Model: "claude-test"},
		Categorizer: config.CategorizerConfig{Provider: "  Anthropic  "},
	}

	raw, _, _, err := selectTestChatBackend(t, cfg, discardLogger())

	require.NoError(t, err)
	_, ok := raw.(*anthropicclient.Client)
	assert.True(t, ok)
}

func TestNewMonarchClient_UsesCookie(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{Monarch: config.MonarchConfig{Cookie: "sessionid=abc; csrftoken=def"}}

	client, err := NewMonarchClient(cfg, nil)
	require.NoError(t, err)
	assert.NotNil(t, client)
}

func TestNewMonarchClient_UsesInjectedLogger(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{Monarch: config.MonarchConfig{Cookie: "sessionid=abc; csrftoken=def"}}

	client, err := NewMonarchClient(cfg, discardLogger())
	require.NoError(t, err)
	assert.NotNil(t, client)
}

func TestNewMonarchClient_FallsBackToCookieEnv(t *testing.T) {
	testenv.Isolate(t)
	t.Setenv("MONARCH_COOKIE", "sessionid=abc; csrftoken=def")
	cfg := &config.Config{}

	client, err := NewMonarchClient(cfg, nil)
	require.NoError(t, err)
	assert.NotNil(t, client)
}

func TestNewMonarchClient_MissingCookie(t *testing.T) {
	t.Setenv("MONARCH_COOKIE", "")
	t.Setenv("MONARCH_TOKEN", "legacy-token")
	t.Setenv(credentials.EnvDisableKeychain, "1")
	t.Setenv(credentials.EnvCredentialsFile, filepath.Join(t.TempDir(), "credentials.json"))
	cfg := &config.Config{}

	_, err := NewMonarchClient(cfg, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "monarch cookie not set")
	assert.Contains(t, err.Error(), "itemize connect monarch")
	assert.Contains(t, err.Error(), "MONARCH_COOKIE")
	assert.Contains(t, err.Error(), "MONARCH_TOKEN is no longer supported")
	assert.True(t, IsMonarchAuthError(err))
}

func TestNewMonarchClient_DoesNotRequireLLMKey(t *testing.T) {
	testenv.Isolate(t)

	_, err := NewMonarchClient(&config.Config{}, discardLogger())
	assert.Error(t, err, "missing MONARCH_COOKIE fails")

	client, err := NewMonarchClient(&config.Config{
		Monarch: config.MonarchConfig{Cookie: "session_id=abc; csrftoken=xyz"},
	}, discardLogger())
	require.NoError(t, err)
	assert.NotNil(t, client)
}

func TestResolveMonarchCookieWithStore_PrecedenceFailClosedAndShadowWarning(t *testing.T) {
	ctx := context.Background()
	exp := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)

	newTestStore := func(t *testing.T, kr credentials.Keyring, filePath string) credentials.Store {
		t.Helper()
		return credentials.NewStore(credentials.StoreOptions{
			Keyring:    kr,
			FilePath:   filePath,
			GOOS:       "darwin",
			WarnWriter: io.Discard,
		})
	}

	t.Run("precedence is env > config.yaml > store", func(t *testing.T) {
		store := newTestStore(t, credentials.NewMemoryKeyring(), filepath.Join(t.TempDir(), "creds.json"))
		require.NoError(t, store.Set(ctx, credentials.Record{
			Provider:      credentials.ProviderMonarch,
			Kind:          credentials.KindSessionCookie,
			SessionCookie: "session_id=from-store; csrftoken=s",
			ExpiresAt:     exp,
		}))

		// 1. Store only.
		t.Setenv("MONARCH_COOKIE", "")
		res, err := ResolveMonarchCookieWithStore(&config.Config{}, store)
		require.NoError(t, err)
		assert.Equal(t, "session_id=from-store; csrftoken=s", res.Cookie)
		assert.Equal(t, CredentialSourceAuthStore, res.Source)
		assert.Equal(t, credentials.BackendKeyring, res.StoreInfo.Backend)
		assert.True(t, res.ExpiresAt.Equal(exp))
		assert.Empty(t, MonarchShadowWarning(ctx, res, store))

		mClient, err := NewMonarchClientWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.NotNil(t, mClient)

		// 2. config.yaml overrides store and produces config shadow warning.
		cfg := &config.Config{Monarch: config.MonarchConfig{Cookie: "session_id=from-cfg; csrftoken=c"}}
		res, err = ResolveMonarchCookieWithStore(cfg, store)
		require.NoError(t, err)
		assert.Equal(t, "session_id=from-cfg; csrftoken=c", res.Cookie)
		assert.Equal(t, CredentialSourceConfig, res.Source)
		warn := MonarchShadowWarning(ctx, res, store)
		assert.Contains(t, warn, "monarch.cookie in config.yaml")

		// 3. Env overrides both config.yaml and store and produces env shadow warning.
		t.Setenv("MONARCH_COOKIE", "session_id=from-env; csrftoken=e")
		res, err = ResolveMonarchCookieWithStore(cfg, store)
		require.NoError(t, err)
		assert.Equal(t, "session_id=from-env; csrftoken=e", res.Cookie)
		assert.Equal(t, CredentialSourceEnv, res.Source)
		warn = MonarchShadowWarning(ctx, res, store)
		assert.Contains(t, warn, "unset MONARCH_COOKIE")
	})

	t.Run("fails closed on corrupt credential store", func(t *testing.T) {
		t.Setenv("MONARCH_COOKIE", "")
		corruptPath := filepath.Join(t.TempDir(), "corrupt.json")
		require.NoError(t, os.WriteFile(corruptPath, []byte("{not-json"), 0o600))
		store := credentials.NewStore(credentials.StoreOptions{
			FilePath:        corruptPath,
			DisableKeychain: true,
			ForceFile:       true,
			GOOS:            "darwin",
			WarnWriter:      io.Discard,
		})

		_, err := ResolveMonarchCookieWithStore(&config.Config{}, store)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read Monarch credential from store")
		assert.NotContains(t, err.Error(), "monarch cookie not set")

		_, err = NewMonarchClientWithStore(&config.Config{}, store, discardLogger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read Monarch credential from store")
	})

	t.Run("NewClientsWithOptions uses injected Store for Monarch and LLM", func(t *testing.T) {
		testenv.Isolate(t)
		store := newTestStore(t, credentials.NewMemoryKeyring(), filepath.Join(t.TempDir(), "creds.json"))
		require.NoError(t, store.Set(ctx, credentials.Record{
			Provider:      credentials.ProviderMonarch,
			Kind:          credentials.KindSessionCookie,
			SessionCookie: "session_id=store-client; csrftoken=tok",
		}))
		require.NoError(t, store.Set(ctx, credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-injected-test",
		}))
		require.NoError(t, store.SetActive(ctx, credentials.ProviderOpenAI))

		c, err := NewClientsWithOptions(&config.Config{}, ClientOptions{
			Logger: discardLogger(),
			Store:  store,
		})
		require.NoError(t, err)
		assert.NotNil(t, c.Monarch)
		assert.NotNil(t, c.Categorizer)
	})
}

func TestCompileCategorizerRules(t *testing.T) {
	rules, err := CompileCategorizerRules([]config.CategorizationRule{
		{Contains: "dog food", Category: "Pets"},
	})
	require.NoError(t, err)
	require.Len(t, rules, 1)
	cat, ok := categorizer.FindRule(rules, categorizer.Item{Name: "Kirkland Dog Food"})
	assert.True(t, ok)
	assert.Equal(t, "pets", cat)
}

func TestEligibleCategories(t *testing.T) {
	cats := []*monarch.TransactionCategory{
		nil,
		{ID: "dis", Name: "Old", IsDisabled: true},
		{ID: "inc", Name: "Paycheck", Group: &monarch.CategoryGroup{Type: "income", Name: "Income"}},
		{ID: "xfr", Name: "Transfer", Group: &monarch.CategoryGroup{Type: "transfer", Name: "Transfers"}},
		{ID: "exc", Name: "Uncategorized", Group: &monarch.CategoryGroup{Type: "expense", Name: "Other"}},
		{ID: "groc", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense", Name: " Food "}},
		{ID: "pets", Name: "Pets"},
	}
	got := EligibleCategories(cats, []string{"  uncategorized "})
	assert.Equal(t, []categorizer.Category{
		{ID: "groc", Name: "Groceries", GroupName: "Food"},
		{ID: "pets", Name: "Pets", GroupName: ""},
	}, got)
}

func TestNewClientsWithOptions_InvalidRulesFailFast(t *testing.T) {
	testenv.Isolate(t)
	t.Setenv("MONARCH_COOKIE", "sessionid=abc; csrftoken=def")
	cfg := &config.Config{
		OpenAI: config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
		Categorizer: config.CategorizerConfig{
			Rules: []config.CategorizationRule{
				{Regex: "[bad", Category: "Pets"},
			},
		},
	}

	_, err := NewClientsWithOptions(cfg, ClientOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid categorizer rules")
}

func TestNewClientsWithOptions_WiresRulesAndExcludeCategories(t *testing.T) {
	testenv.Isolate(t)
	t.Setenv("MONARCH_COOKIE", "sessionid=abc; csrftoken=def")
	cfg := &config.Config{
		OpenAI: config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
		Categorizer: config.CategorizerConfig{
			ExcludeCategories: []string{"[TEMP] Amazon"},
			PromptHints:       []string{"Dog items go in Pets."},
			Rules: []config.CategorizationRule{
				{Contains: "dog food", Category: "Pets"},
			},
		},
	}

	c, err := NewClientsWithOptions(cfg, ClientOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"[TEMP] Amazon"}, c.ExcludeCategories)
	assert.NotNil(t, c.Categorizer)
}

func TestNewClientsWithOptions_WiresMaxFewShotExamples(t *testing.T) {
	testenv.Isolate(t)
	t.Setenv("MONARCH_COOKIE", "sessionid=abc; csrftoken=def")

	t.Run("omitted defaults to DefaultMaxFewShotExamples", func(t *testing.T) {
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
		}
		c, err := NewClientsWithOptions(cfg, ClientOptions{})
		require.NoError(t, err)
		assert.Equal(t, categorizer.DefaultMaxFewShotExamples, c.Categorizer.MaxFewShotExamples())
	})

	t.Run("explicit zero disables few-shot injection", func(t *testing.T) {
		zero := 0
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
			Categorizer: config.CategorizerConfig{
				MaxFewShotExamples: &zero,
			},
		}
		c, err := NewClientsWithOptions(cfg, ClientOptions{})
		require.NoError(t, err)
		assert.Equal(t, 0, c.Categorizer.MaxFewShotExamples())
	})

	t.Run("custom positive value is wired and clamped", func(t *testing.T) {
		custom := 8
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
			Categorizer: config.CategorizerConfig{
				MaxFewShotExamples: &custom,
			},
		}
		c, err := NewClientsWithOptions(cfg, ClientOptions{})
		require.NoError(t, err)
		assert.Equal(t, 8, c.Categorizer.MaxFewShotExamples())
	})
}

func TestNewClientsWithOptions_DefaultMemoryCache(t *testing.T) {
	testenv.Isolate(t)
	t.Setenv("MONARCH_COOKIE", "sessionid=abc; csrftoken=def")
	cfg := &config.Config{
		OpenAI: config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
	}

	c, err := NewClientsWithOptions(cfg, ClientOptions{})
	require.NoError(t, err)
	assert.NotNil(t, c.Monarch)
	assert.NotNil(t, c.Categorizer)
	require.NotNil(t, c.IncludeOrderLinks)
	assert.True(t, *c.IncludeOrderLinks)

	disabled := false
	cfg.Monarch.IncludeOrderLinks = &disabled
	cDisabled, err := NewClientsWithOptions(cfg, ClientOptions{})
	require.NoError(t, err)
	require.NotNil(t, cDisabled.IncludeOrderLinks)
	assert.False(t, *cDisabled.IncludeOrderLinks)
}

func TestSelectBackend_ReturnsWarningsWhenBothKeysSet(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{
		OpenAI:    config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
		Anthropic: config.AnthropicConfig{APIKey: "anth-key", Model: "claude-test"},
	}

	raw, info, warnings, err := selectTestChatBackend(t, cfg, discardLogger())
	require.NoError(t, err)
	assert.Equal(t, "openai", info.Provider)
	assert.Equal(t, "gpt-test", info.Model)
	assert.NotNil(t, raw)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "CATEGORIZER_PROVIDER")

	_, _, _, err = SelectBackend(&config.Config{}, discardLogger())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no LLM API key configured")
}

func TestNewClientsWithOptions_WiresMonarchSyncTagAndReviewSettings(t *testing.T) {
	testenv.Isolate(t)
	t.Setenv("MONARCH_COOKIE", "sessionid=abc; csrftoken=def")
	t.Setenv("MONARCH_SYNC_TAG", "")
	t.Setenv("MONARCH_SYNC_TAG_COLOR", "")

	reviewFalse := false
	cfg := &config.Config{
		OpenAI: config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
		Monarch: config.MonarchConfig{
			SyncTag:             "  itemized  ",
			ReviewLowConfidence: &reviewFalse,
		},
	}

	c, err := NewClientsWithOptions(cfg, ClientOptions{})
	require.NoError(t, err)
	assert.Equal(t, "itemized", c.SyncTag)
	assert.Equal(t, config.DefaultSyncTagColor, c.SyncTagColor)
	require.NotNil(t, c.ReviewLowConfidence)
	assert.False(t, *c.ReviewLowConfidence)
}

func TestWrapMonarchError_AndIsMonarchAuthError(t *testing.T) {
	assert.NoError(t, WrapMonarchError("load Monarch categories", nil))
	assert.False(t, IsMonarchAuthError(nil))
	assert.False(t, IsRawMonarchAuthError(nil))

	raw401 := errors.New("failed to get transactions: not authenticated")
	wrapped := WrapMonarchError("fetch Monarch transactions", raw401)
	require.Error(t, wrapped)
	assert.ErrorIs(t, wrapped, ErrMonarchAuth)
	assert.NotErrorIs(t, wrapped, ErrMonarchUpstream)
	assert.True(t, IsMonarchAuthError(wrapped))
	assert.Equal(t, wrapped, WrapMonarchError("fetch Monarch transactions", wrapped))

	missingCookieErr := errors.New("monarch cookie not set: set MONARCH_COOKIE")
	assert.True(t, IsMonarchAuthError(missingCookieErr))

	providerAuthErr := errors.New("amazon auth check failed: not authenticated")
	assert.False(t, IsMonarchAuthError(providerAuthErr))

	innerErr := errors.New("502 bad gateway")
	serverErr := WrapMonarchError("load Monarch categories", innerErr)
	assert.False(t, IsMonarchAuthError(serverErr))
	assert.ErrorIs(t, serverErr, ErrMonarchUpstream)
	assert.ErrorIs(t, serverErr, innerErr)
	assert.Equal(t, "failed to load Monarch categories: 502 bad gateway", serverErr.Error())
}

func TestSelectBackend_CustomOpenAIBaseURLAndClaudeCLI(t *testing.T) {
	t.Run("auto-detect selects openai when custom OPENAI_BASE_URL is set without API key", func(t *testing.T) {
		testenv.Isolate(t)
		t.Setenv("OPENAI_BASE_URL", "http://localhost:11434/v1/")
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{Model: "llama3.2"},
		}

		raw, info, warnings, err := selectTestChatBackend(t, cfg, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "openai", info.Provider)
		assert.Equal(t, "llama3.2", info.Model)
		assert.Empty(t, warnings)
		oa, ok := raw.(*openaiclient.Client)
		require.True(t, ok)
		assert.Equal(t, "http://localhost:11434/v1", oa.BaseURL())
	})

	t.Run("explicit openai with custom base_url in config works without API key", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			OpenAI:      config.OpenAIConfig{BaseURL: "http://127.0.0.1:1234/v1", Model: "qwen2.5"},
			Categorizer: config.CategorizerConfig{Provider: "openai"},
		}

		raw, info, warnings, err := selectTestChatBackend(t, cfg, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "openai", info.Provider)
		assert.Equal(t, "qwen2.5", info.Model)
		assert.Empty(t, warnings)
		oa, ok := raw.(*openaiclient.Client)
		require.True(t, ok)
		assert.Equal(t, "http://127.0.0.1:1234/v1", oa.BaseURL())
	})

	t.Run("default OpenAI base URL still requires OPENAI_API_KEY", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			OpenAI:      config.OpenAIConfig{BaseURL: "https://api.openai.com/v1/"},
			Categorizer: config.CategorizerConfig{Provider: "openai"},
		}

		_, _, _, err := selectTestChatBackend(t, cfg, discardLogger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "OPENAI_API_KEY")
	})

	t.Run("invalid OPENAI_BASE_URL fails validation without echoing credentials", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{BaseURL: "ftp://user:supersecret@gateway.example/v1?api_key=leakme"},
		}

		_, _, _, err := selectTestChatBackend(t, cfg, discardLogger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid OPENAI_BASE_URL")
		assert.NotContains(t, err.Error(), "supersecret")
		assert.NotContains(t, err.Error(), "leakme")
	})

	t.Run("non-loopback HTTP OPENAI_BASE_URL with API key is rejected", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{
				APIKey:  "sk-secret",
				BaseURL: "http://remote.example.com/v1",
			},
		}

		_, _, _, err := selectTestChatBackend(t, cfg, discardLogger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unencrypted http://")
	})

	t.Run("custom OPENAI_BASE_URL plus ANTHROPIC_API_KEY prefers openai with warning", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			OpenAI:    config.OpenAIConfig{BaseURL: "http://localhost:11434/v1", Model: "llama3.2"},
			Anthropic: config.AnthropicConfig{APIKey: "anth-key"},
		}

		_, info, warnings, err := selectTestChatBackend(t, cfg, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "openai", info.Provider)
		assert.Equal(t, "llama3.2", info.Model)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "OPENAI_BASE_URL")
		assert.Contains(t, warnings[0], "CATEGORIZER_PROVIDER=anthropic")
	})

	t.Run("explicit claude-cli requires no API key and uses defaults", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "  Claude-CLI  "},
		}

		raw, info, warnings, err := selectTestChatBackend(t, cfg, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "claude-cli", info.Provider)
		assert.Equal(t, defaultClaudeCLIModel, info.Model)
		assert.Empty(t, warnings)
		cc, ok := raw.(*claudecliclient.Client)
		require.True(t, ok)
		assert.Equal(t, claudecliclient.DefaultBinary, cc.Binary())
	})

	t.Run("explicit claude-cli overrides binary, model, and takes precedence over API keys", func(t *testing.T) {
		testenv.Isolate(t)
		t.Setenv("CATEGORIZER_PROVIDER", "claude-cli")
		t.Setenv("CLAUDE_CLI_MODEL", "sonnet")
		t.Setenv("CLAUDE_CLI_BINARY", "/opt/bin/claude")
		cfg := &config.Config{
			OpenAI:    config.OpenAIConfig{APIKey: "sk-open"},
			Anthropic: config.AnthropicConfig{APIKey: "sk-anth"},
		}

		raw, info, warnings, err := selectTestChatBackend(t, cfg, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "claude-cli", info.Provider)
		assert.Equal(t, "sonnet", info.Model)
		assert.Empty(t, warnings)
		cc, ok := raw.(*claudecliclient.Client)
		require.True(t, ok)
		assert.Equal(t, "/opt/bin/claude", cc.Binary())
	})

	t.Run("explicit agy-cli requires no API key, defaults model to default, and respects overrides", func(t *testing.T) {
		testenv.Isolate(t)
		store := credentials.NewStore(credentials.StoreOptions{
			FilePath:  filepath.Join(t.TempDir(), "credentials.json"),
			ForceFile: true,
			GOOS:      "linux",
		})
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "  AGY-CLI  "},
		}

		backend, warnings, _, err := SelectBackendWithStore(cfg, store, discardLogger())
		require.NoError(t, err)
		diag, ok := backend.(*chatDiagnosticBackend)
		require.True(t, ok)
		info := backend.Info()
		assert.Equal(t, "agy-cli", info.Provider)
		assert.Equal(t, defaultAgyCLIModel, info.Model)
		assert.Empty(t, warnings)
		ac, ok := diag.raw.(*agycliclient.Client)
		require.True(t, ok)
		assert.Equal(t, agycliclient.DefaultBinary, ac.Binary())

		t.Setenv("CATEGORIZER_PROVIDER", "agy-cli")
		t.Setenv("AGY_CLI_MODEL", "gemini-4-hydrogen-low")
		t.Setenv("AGY_CLI_BINARY", "/opt/bin/agy")
		backendOverride, warningsOverride, _, err := SelectBackendWithStore(&config.Config{
			OpenAI:    config.OpenAIConfig{APIKey: "sk-open"},
			Anthropic: config.AnthropicConfig{APIKey: "sk-anth"},
		}, store, discardLogger())
		require.NoError(t, err)
		diagOverride, ok := backendOverride.(*chatDiagnosticBackend)
		require.True(t, ok)
		infoOverride := backendOverride.Info()
		assert.Equal(t, "agy-cli", infoOverride.Provider)
		assert.Equal(t, "gemini-4-hydrogen-low", infoOverride.Model)
		assert.Empty(t, warningsOverride)
		acOverride, ok := diagOverride.raw.(*agycliclient.Client)
		require.True(t, ok)
		assert.Equal(t, "/opt/bin/agy", acOverride.Binary())
	})

	t.Run("IsCustomOpenAIBaseURL distinguishes custom from default OpenAI endpoints", func(t *testing.T) {
		assert.True(t, IsCustomOpenAIBaseURL("http://localhost:11434/v1"))
		assert.False(t, IsCustomOpenAIBaseURL("https://api.openai.com/v1/"))
		assert.False(t, IsCustomOpenAIBaseURL(""))
	})

	t.Run("rejects remote HTTP base URL carrying userinfo or query credentials even without API key", func(t *testing.T) {
		require.Error(t, ValidateOpenAIBaseURL("http://user:secret@proxy.example.com/v1"))
		require.Error(t, ValidateOpenAIBaseURL("http://proxy.example.com/v1?api_key=secret"))
		require.NoError(t, ValidateOpenAIBaseURL("https://user:secret@proxy.example.com/v1"))
		require.NoError(t, ValidateOpenAIBaseURL("http://localhost:11434/v1"))
	})
}

func TestNewClientsWithOptions_WiresDecisionsAndReviewThreshold(t *testing.T) {
	testenv.Isolate(t)
	t.Setenv("MONARCH_COOKIE", "sessionid=abc; csrftoken=def")

	t.Run("openai-decisions defaults to 0.46 and explicit review true", func(t *testing.T) {
		cfg := &config.Config{
			OpenAI:      config.OpenAIConfig{APIKey: "sk-test"},
			Categorizer: config.CategorizerConfig{Provider: "openai-decisions"},
		}
		c, err := NewClientsWithOptions(cfg, ClientOptions{Logger: discardLogger()})
		require.NoError(t, err)
		require.NotNil(t, c.Categorizer)
		assert.InDelta(t, 0.46, c.ReviewThreshold, 1e-9)
		assert.InDelta(t, 0.46, c.Categorizer.ReviewThreshold(), 1e-9)
		assert.True(t, c.Categorizer.AllowExplicitReview())
	})

	t.Run("explicit_review false sets 0.70 default and custom review_threshold overrides it", func(t *testing.T) {
		explicitFalse := false
		customThresh := 0.62
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{APIKey: "sk-test"},
			Categorizer: config.CategorizerConfig{
				Provider:        "openai-decisions",
				ExplicitReview:  &explicitFalse,
				ReviewThreshold: &customThresh,
			},
		}
		c, err := NewClientsWithOptions(cfg, ClientOptions{Logger: discardLogger()})
		require.NoError(t, err)
		assert.InDelta(t, 0.62, c.ReviewThreshold, 1e-9)
		assert.InDelta(t, 0.62, c.Categorizer.ReviewThreshold(), 1e-9)
		assert.False(t, c.Categorizer.AllowExplicitReview())
	})

	t.Run("invalid ReviewThreshold returns error", func(t *testing.T) {
		bad := 0.0
		cfg := &config.Config{
			OpenAI:      config.OpenAIConfig{APIKey: "sk-test"},
			Categorizer: config.CategorizerConfig{ReviewThreshold: &bad},
		}
		_, err := NewClientsWithOptions(cfg, ClientOptions{Logger: discardLogger()})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "review_threshold")
	})
}

func TestSelectBackend_ExplicitOpenRouter(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{
		OpenRouter:  config.OpenRouterConfig{APIKey: "sk-or-v1-test", Model: "anthropic/claude-haiku-4.5"},
		Categorizer: config.CategorizerConfig{Provider: "openrouter"},
	}

	raw, info, _, err := selectTestChatBackend(t, cfg, discardLogger())
	require.NoError(t, err)
	orClient, ok := raw.(*openrouterclient.Client)
	assert.True(t, ok, "expected openrouter client")
	assert.Equal(t, openrouterclient.DefaultBaseURL, orClient.BaseURL())
	assert.Equal(t, "anthropic/claude-haiku-4.5", info.Model)
}

func TestSelectBackend_ExplicitGemini(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{
		Gemini:      config.GeminiConfig{APIKey: "AIza-test", Model: "gemini-flash-lite-latest"},
		Categorizer: config.CategorizerConfig{Provider: "gemini"},
	}

	raw, info, _, err := selectTestChatBackend(t, cfg, discardLogger())
	require.NoError(t, err)
	oaClient, ok := raw.(*openaiclient.Client)
	require.True(t, ok, "expected openai-compat client")
	assert.Equal(t, defaultGeminiBaseURL, oaClient.BaseURL())
	assert.Equal(t, 120*time.Second, oaClient.HTTPTimeout())
	assert.Equal(t, "gemini-flash-lite-latest", info.Model)
}

func TestSelectBackend_AutoDetect_GeminiOnly(t *testing.T) {
	testenv.Isolate(t)
	cfg := &config.Config{
		Gemini: config.GeminiConfig{APIKey: "AIza-test"},
	}

	raw, info, _, err := selectTestChatBackend(t, cfg, discardLogger())
	require.NoError(t, err)
	oaClient, ok := raw.(*openaiclient.Client)
	require.True(t, ok, "expected openai-compat client")
	assert.Equal(t, defaultGeminiBaseURL, oaClient.BaseURL())
	assert.Equal(t, defaultGeminiModel, info.Model)
}

func TestStoreSnapshot_GetWithInfoCachesRecordAndStoreInfo(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "credentials.json")
	inner := credentials.NewStore(credentials.StoreOptions{
		FilePath:   filePath,
		ForceFile:  true,
		GOOS:       "darwin",
		WarnWriter: io.Discard,
	})
	require.NoError(t, inner.Set(t.Context(), credentials.Record{
		Provider:      credentials.ProviderMonarch,
		Kind:          credentials.KindSessionCookie,
		SessionCookie: "session_id=cached; csrftoken=c",
	}))

	snap := newStoreSnapshot(inner)
	rec1, info1, err := snap.GetWithInfo(t.Context(), credentials.ProviderMonarch)
	require.NoError(t, err)
	require.NotNil(t, rec1)
	assert.Equal(t, "session_id=cached; csrftoken=c", rec1.SessionCookie)
	assert.Equal(t, credentials.BackendFile, info1.Backend)
	assert.Equal(t, filePath, info1.Path)

	// Mutate underlying store; cached snapshot must serve the prior record and StoreInfo.
	require.NoError(t, inner.Delete(t.Context(), credentials.ProviderMonarch))
	rec2, info2, err := snap.GetWithInfo(t.Context(), credentials.ProviderMonarch)
	require.NoError(t, err)
	require.NotNil(t, rec2)
	assert.Equal(t, "session_id=cached; csrftoken=c", rec2.SessionCookie)
	assert.Equal(t, info1, info2)
	assert.Equal(t, filePath, snap.ConfiguredFilePath())
}

func TestMonarchShadowAndAuthFailHints(t *testing.T) {
	warn := "shadowed"
	envRes := MonarchCookieResolution{Source: CredentialSourceEnv}
	assert.Equal(t, "run 'unset MONARCH_COOKIE' to use the saved Monarch session", MonarchShadowFixHint(envRes, warn))
	assert.Equal(t, "run 'unset MONARCH_COOKIE' to use the saved Monarch session, or run 'itemize connect monarch'", MonarchAuthFailHint(envRes, warn))

	bothRes := MonarchCookieResolution{Source: CredentialSourceEnv, HasConfigOverride: true}
	assert.Equal(t, "run 'unset MONARCH_COOKIE' and remove monarch.cookie from config.yaml to use the saved Monarch session", MonarchShadowFixHint(bothRes, warn))
	assert.Equal(t, "run 'unset MONARCH_COOKIE' and remove monarch.cookie from config.yaml to use the saved Monarch session, or run 'itemize connect monarch'", MonarchAuthFailHint(bothRes, warn))

	cfgRes := MonarchCookieResolution{Source: CredentialSourceConfig}
	assert.Equal(t, "remove monarch.cookie from config.yaml to use the saved Monarch session", MonarchShadowFixHint(cfgRes, warn))
	assert.Equal(t, "remove monarch.cookie from config.yaml to use the saved Monarch session, or run 'itemize connect monarch'", MonarchAuthFailHint(cfgRes, warn))

	assert.Empty(t, MonarchShadowFixHint(envRes, ""))
	assert.Equal(t, MonarchSavedSessionFixHint, MonarchAuthFailHint(MonarchCookieResolution{Source: CredentialSourceAuthStore}, ""))
	assert.Equal(t, MonarchCookieFixHint, MonarchAuthFailHint(envRes, ""))
}

func TestErrMissingMonarchCookieWrapsSentinel(t *testing.T) {
	err := ErrMissingMonarchCookie()
	require.ErrorIs(t, err, ErrMonarchNotConfigured)
	assert.Contains(t, err.Error(), "itemize connect monarch")
}

type stubClassifyBackend struct {
	calls int
}

func (b *stubClassifyBackend) Info() categorizer.BackendInfo {
	return categorizer.BackendInfo{Provider: "stub", Model: "stub-model"}
}

func (b *stubClassifyBackend) Classify(_ context.Context, req categorizer.ClassifyRequest) (*categorizer.ClassifyResponse, error) {
	b.calls++
	decisions := make([]categorizer.ItemDecision, len(req.Items))
	for i := range req.Items {
		decisions[i] = categorizer.ItemDecision{
			CategoryID:   "cat-llm",
			CategoryName: "Groceries",
			Confidence:   0.95,
			Source:       categorizer.SourceLLM,
		}
	}
	return &categorizer.ClassifyResponse{Model: "stub-model", Decisions: decisions}, nil
}

func (b *stubClassifyBackend) HealthCheck(context.Context) error { return nil }

func TestClients_WithoutPersistentCache(t *testing.T) {
	t.Run("nil receiver returns nil", func(t *testing.T) {
		var c *Clients
		assert.Nil(t, c.WithoutPersistentCache())
	})

	t.Run("handles nil categorizer and clones config fields", func(t *testing.T) {
		reviewLow := true
		includeLinks := false
		orig := &Clients{
			ExcludeCategories:   []string{"Transfers"},
			SyncTag:             "itemize",
			ReviewLowConfidence: &reviewLow,
			IncludeOrderLinks:   &includeLinks,
			ReviewThreshold:     0.8,
		}
		cp := orig.WithoutPersistentCache()
		require.NotNil(t, cp)
		assert.Nil(t, cp.Categorizer)
		assert.Equal(t, "itemize", cp.SyncTag)
		assert.Equal(t, 0.8, cp.ReviewThreshold)

		cp.ExcludeCategories[0] = "Mutated"
		*cp.ReviewLowConfidence = false
		*cp.IncludeOrderLinks = true
		assert.Equal(t, "Transfers", orig.ExcludeCategories[0])
		assert.True(t, *orig.ReviewLowConfidence)
		assert.False(t, *orig.IncludeOrderLinks)
	})

	t.Run("bypasses StorageCache reads and writes while leaving original Clients intact", func(t *testing.T) {
		repo := storage.NewMockRepository()
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey:     "organic milk",
			ItemName:     "Organic Milk",
			CategoryID:   "cat-cached",
			CategoryName: "Cached",
			Source:       storage.CacheSourceUser,
		}))

		backend := &stubClassifyBackend{}
		storageCache := NewStorageCache(repo, discardLogger())
		orig := &Clients{
			Categorizer: categorizer.NewCategorizerWithBackend(backend, storageCache),
		}

		noCacheClients := orig.WithoutPersistentCache()
		require.NotNil(t, noCacheClients)
		require.NotNil(t, noCacheClients.Categorizer)

		cats := []categorizer.Category{
			{ID: "cat-cached", Name: "Cached"},
			{ID: "cat-llm", Name: "Groceries"},
		}
		items := []categorizer.Item{
			{Name: "Organic Milk", Price: 5.99},
			{Name: "Fresh Bananas", Price: 2.50},
		}

		resNoCache, err := noCacheClients.Categorizer.CategorizeItems(context.Background(), items, cats)
		require.NoError(t, err)
		assert.Equal(t, 1, backend.calls)
		assert.Equal(t, categorizer.SourceLLM, resNoCache.Categorizations[0].Source)
		assert.Equal(t, "cat-llm", resNoCache.Categorizations[0].CategoryID)

		bananas, err := repo.PeekCachedCategory("fresh bananas")
		require.NoError(t, err)
		assert.Nil(t, bananas, "no-cache client must not persist new items to StorageCache")

		// Original Clients still uses StorageCache for Organic Milk.
		resOrig, err := orig.Categorizer.CategorizeItems(context.Background(), []categorizer.Item{{Name: "Organic Milk", Price: 5.99}}, cats)
		require.NoError(t, err)
		assert.Equal(t, 1, backend.calls, "original client should hit persistent cache without extra LLM call")
		assert.Equal(t, categorizer.SourceCache, resOrig.Categorizations[0].Source)
		assert.Equal(t, "cat-cached", resOrig.Categorizations[0].CategoryID)
	})
}

func TestIsNotConfiguredError(t *testing.T) {
	testenv.Isolate(t)

	assert.True(t, IsNotConfiguredError(ErrMissingMonarchCookie()))
	assert.True(t, IsNotConfiguredError(errNoLLMKeyConfigured()))
	assert.True(t, IsNotConfiguredError(ErrMissingLLMKey))

	// Explicit provider missing key/model matches IsNotConfiguredError without
	// matching ErrNoLLMConfigured (preserving doctor/auth suppression semantics).
	t.Setenv("CATEGORIZER_PROVIDER", "openrouter")
	_, err := ResolveBackendWithStore(&config.Config{}, nil, discardLogger())
	require.Error(t, err)
	assert.True(t, IsNotConfiguredError(err))
	assert.False(t, errors.Is(err, ErrNoLLMConfigured))

	t.Setenv("CATEGORIZER_PROVIDER", "ollama")
	_, err = ResolveBackendWithStore(&config.Config{}, nil, discardLogger())
	require.Error(t, err)
	assert.True(t, IsNotConfiguredError(err))
	assert.False(t, errors.Is(err, ErrNoLLMConfigured))

	assert.False(t, IsNotConfiguredError(errors.New("corrupt credentials.json")))
	assert.False(t, IsNotConfiguredError(nil))
}
