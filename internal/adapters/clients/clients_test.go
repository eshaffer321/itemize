package clients

import (
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	anthropicclient "github.com/eshaffer321/itemize/internal/adapters/clients/anthropic"
	claudecliclient "github.com/eshaffer321/itemize/internal/adapters/clients/claudecli"
	openaiclient "github.com/eshaffer321/itemize/internal/adapters/clients/openai"
	openrouterclient "github.com/eshaffer321/itemize/internal/adapters/clients/openrouter"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

func unwrapRetryingChatClient(t *testing.T, client categorizer.ChatClient) categorizer.ChatClient {
	t.Helper()
	retrying, ok := client.(*RetryingChatClient)
	require.True(t, ok, "expected *RetryingChatClient")
	return retrying.Unwrap()
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestChatClient(cfg *config.Config, logger *slog.Logger) (categorizer.ChatClient, string, error) {
	_, model, client, warnings, err := SelectLLM(cfg)
	if err != nil {
		return nil, "", err
	}
	for _, w := range warnings {
		logger.Warn(w)
	}
	return NewRetryingChatClient(client, logger), model, nil
}

// clearLLMEnv removes env vars that SelectBackend/SelectLLM consults and isolates
// tests from developer credentials on disk or in the OS keyring.
func clearLLMEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"OPENAI_API_KEY", "OPENAI_APIKEY", "OPENAI_BASE_URL", "OPENAI_MODEL", "OPENAI_DECISIONS_MODEL",
		"CHATGPT_MODEL",
		"OPENROUTER_API_KEY", "OPENROUTER_MODEL",
		"ANTHROPIC_API_KEY", "CLAUDE_API_KEY", "ANTHROPIC_MODEL",
		"GEMINI_API_KEY", "GEMINI_MODEL",
		"CATEGORIZER_PROVIDER", "CATEGORIZER_REVIEW_THRESHOLD", "CATEGORIZER_EXPLICIT_REVIEW",
		"CLAUDE_CLI_BINARY", "CLAUDE_CLI_MODEL",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("ITEMIZE_DISABLE_KEYCHAIN", "1")
	t.Setenv("ITEMIZE_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "nonexistent-credentials.json"))
}

func TestNewChatClient_ExplicitOpenAI(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		OpenAI:      config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
		Categorizer: config.CategorizerConfig{Provider: "openai"},
	}

	client, model, err := newTestChatClient(cfg, discardLogger())

	require.NoError(t, err)
	_, ok := unwrapRetryingChatClient(t, client).(*openaiclient.Client)
	assert.True(t, ok, "expected openai client")
	assert.Equal(t, "gpt-test", model)
}

func TestNewChatClient_ExplicitOpenAI_MissingKey(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		Categorizer: config.CategorizerConfig{Provider: "openai"},
	}

	_, _, err := newTestChatClient(cfg, discardLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "OPENAI_API_KEY")
}

func TestNewChatClient_ExplicitAnthropic(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		Anthropic:   config.AnthropicConfig{APIKey: "anth-key", Model: "claude-test"},
		Categorizer: config.CategorizerConfig{Provider: "anthropic"},
	}

	client, model, err := newTestChatClient(cfg, discardLogger())

	require.NoError(t, err)
	_, ok := unwrapRetryingChatClient(t, client).(*anthropicclient.Client)
	assert.True(t, ok, "expected anthropic client")
	assert.Equal(t, "claude-test", model)
}

func TestNewChatClient_ExplicitAnthropic_DefaultsModelWhenMissing(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		Anthropic:   config.AnthropicConfig{APIKey: "anth-key"},
		Categorizer: config.CategorizerConfig{Provider: "anthropic"},
	}

	client, model, err := newTestChatClient(cfg, discardLogger())

	require.NoError(t, err)
	_, ok := unwrapRetryingChatClient(t, client).(*anthropicclient.Client)
	assert.True(t, ok, "expected anthropic client")
	assert.Equal(t, defaultAnthropicModel, model)
}

func TestNewChatClient_ExplicitAnthropic_MissingKey(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		Categorizer: config.CategorizerConfig{Provider: "anthropic"},
	}

	_, _, err := newTestChatClient(cfg, discardLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "ANTHROPIC_API_KEY")
}

func TestNewChatClient_UnknownProvider(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		Categorizer: config.CategorizerConfig{Provider: "unknown-provider"},
	}

	_, _, err := newTestChatClient(cfg, discardLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown categorizer provider")
}

func TestNewChatClient_AutoDetect_OpenAIOnly(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		OpenAI: config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
	}

	client, model, err := newTestChatClient(cfg, discardLogger())

	require.NoError(t, err)
	_, ok := unwrapRetryingChatClient(t, client).(*openaiclient.Client)
	assert.True(t, ok)
	assert.Equal(t, "gpt-test", model)
}

func TestNewChatClient_AutoDetect_AnthropicOnly(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		Anthropic: config.AnthropicConfig{APIKey: "anth-key", Model: "claude-test"},
	}

	client, model, err := newTestChatClient(cfg, discardLogger())

	require.NoError(t, err)
	_, ok := unwrapRetryingChatClient(t, client).(*anthropicclient.Client)
	assert.True(t, ok)
	assert.Equal(t, "claude-test", model)
}

func TestNewChatClient_AutoDetect_AnthropicOnly_DefaultsModelWhenMissing(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		Anthropic: config.AnthropicConfig{APIKey: "anth-key"},
	}

	client, model, err := newTestChatClient(cfg, discardLogger())

	require.NoError(t, err)
	_, ok := unwrapRetryingChatClient(t, client).(*anthropicclient.Client)
	assert.True(t, ok)
	assert.Equal(t, defaultAnthropicModel, model)
}

func TestNewChatClient_AutoDetect_BothKeysPrefersOpenAI(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		OpenAI:    config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
		Anthropic: config.AnthropicConfig{APIKey: "anth-key", Model: "claude-test"},
	}

	client, model, err := newTestChatClient(cfg, discardLogger())

	require.NoError(t, err)
	_, ok := unwrapRetryingChatClient(t, client).(*openaiclient.Client)
	assert.True(t, ok, "both keys set without explicit provider should default to openai")
	assert.Equal(t, "gpt-test", model)
}

func TestNewChatClient_AutoDetect_NoKeys(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{}

	_, _, err := newTestChatClient(cfg, discardLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no LLM API key configured")
}

func TestNewChatClient_CaseInsensitiveProvider(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		Anthropic:   config.AnthropicConfig{APIKey: "anth-key", Model: "claude-test"},
		Categorizer: config.CategorizerConfig{Provider: "  Anthropic  "},
	}

	client, _, err := newTestChatClient(cfg, discardLogger())

	require.NoError(t, err)
	_, ok := unwrapRetryingChatClient(t, client).(*anthropicclient.Client)
	assert.True(t, ok)
}

func TestNewMonarchClient_UsesCookie(t *testing.T) {
	t.Setenv("MONARCH_COOKIE", "")
	cfg := &config.Config{Monarch: config.MonarchConfig{Cookie: "sessionid=abc; csrftoken=def"}}

	client, err := NewMonarchClient(cfg, nil)
	require.NoError(t, err)
	assert.NotNil(t, client)
}

func TestNewMonarchClient_UsesInjectedLogger(t *testing.T) {
	t.Setenv("MONARCH_COOKIE", "")
	cfg := &config.Config{Monarch: config.MonarchConfig{Cookie: "sessionid=abc; csrftoken=def"}}

	client, err := NewMonarchClient(cfg, discardLogger())
	require.NoError(t, err)
	assert.NotNil(t, client)
}

func TestNewMonarchClient_FallsBackToCookieEnv(t *testing.T) {
	t.Setenv("MONARCH_COOKIE", "sessionid=abc; csrftoken=def")
	cfg := &config.Config{}

	client, err := NewMonarchClient(cfg, nil)
	require.NoError(t, err)
	assert.NotNil(t, client)
}

func TestNewMonarchClient_MissingCookie(t *testing.T) {
	t.Setenv("MONARCH_COOKIE", "")
	t.Setenv("MONARCH_TOKEN", "legacy-token")
	cfg := &config.Config{}

	_, err := NewMonarchClient(cfg, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MONARCH_COOKIE")
	assert.Contains(t, err.Error(), "MONARCH_TOKEN is no longer supported")
}

func TestNewClientsWithCache_InvalidRulesFailFast(t *testing.T) {
	clearLLMEnv(t)
	t.Setenv("MONARCH_COOKIE", "sessionid=abc; csrftoken=def")
	cfg := &config.Config{
		OpenAI: config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
		Categorizer: config.CategorizerConfig{
			Rules: []config.CategorizationRule{
				{Regex: "[bad", Category: "Pets"},
			},
		},
	}

	_, err := NewClientsWithCache(cfg, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid categorizer rules")
}

func TestNewClientsWithCache_WiresRulesAndExcludeCategories(t *testing.T) {
	clearLLMEnv(t)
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

	c, err := NewClientsWithCache(cfg, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"[TEMP] Amazon"}, c.ExcludeCategories)
	assert.NotNil(t, c.Categorizer)
}

func TestNewClientsWithCache_WiresMaxFewShotExamples(t *testing.T) {
	clearLLMEnv(t)
	t.Setenv("MONARCH_COOKIE", "sessionid=abc; csrftoken=def")

	t.Run("omitted defaults to DefaultMaxFewShotExamples", func(t *testing.T) {
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
		}
		c, err := NewClientsWithCache(cfg, nil)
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
		c, err := NewClientsWithCache(cfg, nil)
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
		c, err := NewClientsWithCache(cfg, nil)
		require.NoError(t, err)
		assert.Equal(t, 8, c.Categorizer.MaxFewShotExamples())
	})
}

func TestNewClients_DefaultMemoryCache(t *testing.T) {
	clearLLMEnv(t)
	t.Setenv("MONARCH_COOKIE", "sessionid=abc; csrftoken=def")
	cfg := &config.Config{
		OpenAI: config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
	}

	c, err := NewClients(cfg)
	require.NoError(t, err)
	assert.NotNil(t, c.Monarch)
	assert.NotNil(t, c.Categorizer)
	require.NotNil(t, c.IncludeOrderLinks)
	assert.True(t, *c.IncludeOrderLinks)

	disabled := false
	cfg.Monarch.IncludeOrderLinks = &disabled
	cDisabled, err := NewClients(cfg)
	require.NoError(t, err)
	require.NotNil(t, cDisabled.IncludeOrderLinks)
	assert.False(t, *cDisabled.IncludeOrderLinks)
}

func TestSelectLLM_ReturnsWarningsWhenBothKeysSet(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		OpenAI:    config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
		Anthropic: config.AnthropicConfig{APIKey: "anth-key", Model: "claude-test"},
	}

	provider, model, client, warnings, err := SelectLLM(cfg)
	require.NoError(t, err)
	assert.Equal(t, "openai", provider)
	assert.Equal(t, "gpt-test", model)
	assert.NotNil(t, client)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "CATEGORIZER_PROVIDER")

	_, _, _, err = HealthCheckLLM(t.Context(), &config.Config{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no LLM API key configured")
}

func TestNewClients_WiresMonarchSyncTagAndReviewSettings(t *testing.T) {
	clearLLMEnv(t)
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

	c, err := NewClients(cfg)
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
	assert.True(t, IsMonarchAuthError(wrapped))
	assert.Equal(t, wrapped, WrapMonarchError("fetch Monarch transactions", wrapped))

	missingCookieErr := errors.New("monarch cookie not set: set MONARCH_COOKIE")
	assert.True(t, IsMonarchAuthError(missingCookieErr))

	providerAuthErr := errors.New("amazon auth check failed: not authenticated")
	assert.False(t, IsMonarchAuthError(providerAuthErr))

	serverErr := WrapMonarchError("load Monarch categories", errors.New("502 bad gateway"))
	assert.False(t, IsMonarchAuthError(serverErr))
	assert.Contains(t, serverErr.Error(), "failed to load Monarch categories")
}

func TestSelectLLM_CustomOpenAIBaseURLAndClaudeCLI(t *testing.T) {
	t.Run("auto-detect selects openai when custom OPENAI_BASE_URL is set without API key", func(t *testing.T) {
		clearLLMEnv(t)
		t.Setenv("OPENAI_BASE_URL", "http://localhost:11434/v1/")
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{Model: "llama3.2"},
		}

		provider, model, client, warnings, err := SelectLLM(cfg)
		require.NoError(t, err)
		assert.Equal(t, "openai", provider)
		assert.Equal(t, "llama3.2", model)
		assert.Empty(t, warnings)
		oa, ok := client.(*openaiclient.Client)
		require.True(t, ok)
		assert.Equal(t, "http://localhost:11434/v1", oa.BaseURL())
	})

	t.Run("explicit openai with custom base_url in config works without API key", func(t *testing.T) {
		clearLLMEnv(t)
		cfg := &config.Config{
			OpenAI:      config.OpenAIConfig{BaseURL: "http://127.0.0.1:1234/v1", Model: "qwen2.5"},
			Categorizer: config.CategorizerConfig{Provider: "openai"},
		}

		provider, model, client, warnings, err := SelectLLM(cfg)
		require.NoError(t, err)
		assert.Equal(t, "openai", provider)
		assert.Equal(t, "qwen2.5", model)
		assert.Empty(t, warnings)
		oa, ok := client.(*openaiclient.Client)
		require.True(t, ok)
		assert.Equal(t, "http://127.0.0.1:1234/v1", oa.BaseURL())
	})

	t.Run("default OpenAI base URL still requires OPENAI_API_KEY", func(t *testing.T) {
		clearLLMEnv(t)
		cfg := &config.Config{
			OpenAI:      config.OpenAIConfig{BaseURL: "https://api.openai.com/v1/"},
			Categorizer: config.CategorizerConfig{Provider: "openai"},
		}

		_, _, _, _, err := SelectLLM(cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "OPENAI_API_KEY")
	})

	t.Run("invalid OPENAI_BASE_URL fails validation without echoing credentials", func(t *testing.T) {
		clearLLMEnv(t)
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{BaseURL: "ftp://user:supersecret@gateway.example/v1?api_key=leakme"},
		}

		_, _, _, _, err := SelectLLM(cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid OPENAI_BASE_URL")
		assert.NotContains(t, err.Error(), "supersecret")
		assert.NotContains(t, err.Error(), "leakme")
	})

	t.Run("non-loopback HTTP OPENAI_BASE_URL with API key is rejected", func(t *testing.T) {
		clearLLMEnv(t)
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{
				APIKey:  "sk-secret",
				BaseURL: "http://remote.example.com/v1",
			},
		}

		_, _, _, _, err := SelectLLM(cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unencrypted http://")
	})

	t.Run("custom OPENAI_BASE_URL plus ANTHROPIC_API_KEY prefers openai with warning", func(t *testing.T) {
		clearLLMEnv(t)
		cfg := &config.Config{
			OpenAI:    config.OpenAIConfig{BaseURL: "http://localhost:11434/v1", Model: "llama3.2"},
			Anthropic: config.AnthropicConfig{APIKey: "anth-key"},
		}

		provider, model, _, warnings, err := SelectLLM(cfg)
		require.NoError(t, err)
		assert.Equal(t, "openai", provider)
		assert.Equal(t, "llama3.2", model)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "OPENAI_BASE_URL")
		assert.Contains(t, warnings[0], "CATEGORIZER_PROVIDER=anthropic")
	})

	t.Run("explicit claude-cli requires no API key and uses defaults", func(t *testing.T) {
		clearLLMEnv(t)
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "  Claude-CLI  "},
		}

		provider, model, client, warnings, err := SelectLLM(cfg)
		require.NoError(t, err)
		assert.Equal(t, "claude-cli", provider)
		assert.Equal(t, defaultClaudeCLIModel, model)
		assert.Empty(t, warnings)
		cc, ok := client.(*claudecliclient.Client)
		require.True(t, ok)
		assert.Equal(t, claudecliclient.DefaultBinary, cc.Binary())
	})

	t.Run("explicit claude-cli overrides binary, model, and takes precedence over API keys", func(t *testing.T) {
		clearLLMEnv(t)
		t.Setenv("CATEGORIZER_PROVIDER", "claude-cli")
		t.Setenv("CLAUDE_CLI_MODEL", "sonnet")
		t.Setenv("CLAUDE_CLI_BINARY", "/opt/bin/claude")
		cfg := &config.Config{
			OpenAI:    config.OpenAIConfig{APIKey: "sk-open"},
			Anthropic: config.AnthropicConfig{APIKey: "sk-anth"},
		}

		provider, model, client, warnings, err := SelectLLM(cfg)
		require.NoError(t, err)
		assert.Equal(t, "claude-cli", provider)
		assert.Equal(t, "sonnet", model)
		assert.Empty(t, warnings)
		cc, ok := client.(*claudecliclient.Client)
		require.True(t, ok)
		assert.Equal(t, "/opt/bin/claude", cc.Binary())
	})

	t.Run("FormatEndpointForDisplay scrubs userinfo and query params", func(t *testing.T) {
		assert.Equal(t, "http://localhost:11434/v1", FormatEndpointForDisplay("http://user:secret@localhost:11434/v1/?api_key=abc#frag"))
		assert.Equal(t, "<invalid endpoint>", FormatEndpointForDisplay("user:secret@localhost:11434/v1"))
		assert.Equal(t, "<invalid endpoint>", FormatEndpointForDisplay("localhost:11434/v1?api_key=abc"))
		assert.Equal(t, "<invalid endpoint>", FormatEndpointForDisplay("http://user:secret@host:notaport/v1"))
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
	clearLLMEnv(t)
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

func TestNewChatClient_ExplicitOpenRouter(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		OpenRouter:  config.OpenRouterConfig{APIKey: "sk-or-v1-test", Model: "anthropic/claude-haiku-4.5"},
		Categorizer: config.CategorizerConfig{Provider: "openrouter"},
	}

	client, model, err := newTestChatClient(cfg, discardLogger())
	require.NoError(t, err)
	orClient, ok := unwrapRetryingChatClient(t, client).(*openrouterclient.Client)
	assert.True(t, ok, "expected openrouter client")
	assert.Equal(t, openrouterclient.DefaultBaseURL, orClient.BaseURL())
	assert.Equal(t, "anthropic/claude-haiku-4.5", model)
}

func TestNewChatClient_ExplicitGemini(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		Gemini:      config.GeminiConfig{APIKey: "AIza-test", Model: "gemini-flash-lite-latest"},
		Categorizer: config.CategorizerConfig{Provider: "gemini"},
	}

	client, model, err := newTestChatClient(cfg, discardLogger())
	require.NoError(t, err)
	oaClient, ok := unwrapRetryingChatClient(t, client).(*openaiclient.Client)
	require.True(t, ok, "expected openai-compat client")
	assert.Equal(t, defaultGeminiBaseURL, oaClient.BaseURL())
	assert.Equal(t, 120*time.Second, oaClient.HTTPTimeout())
	assert.Equal(t, "gemini-flash-lite-latest", model)
}

func TestNewChatClient_AutoDetect_GeminiOnly(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		Gemini: config.GeminiConfig{APIKey: "AIza-test"},
	}

	client, model, err := newTestChatClient(cfg, discardLogger())
	require.NoError(t, err)
	oaClient, ok := unwrapRetryingChatClient(t, client).(*openaiclient.Client)
	require.True(t, ok, "expected openai-compat client")
	assert.Equal(t, defaultGeminiBaseURL, oaClient.BaseURL())
	assert.Equal(t, defaultGeminiModel, model)
}
