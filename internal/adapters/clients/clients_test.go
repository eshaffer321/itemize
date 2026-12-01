package clients

import (
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	anthropicclient "github.com/eshaffer321/itemize/internal/adapters/clients/anthropic"
	openaiclient "github.com/eshaffer321/itemize/internal/adapters/clients/openai"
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

// clearLLMEnv removes env vars that newChatClient consults via cfg.GetAPIKey
// so each test controls inputs purely through the config struct.
func clearLLMEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"OPENAI_API_KEY", "OPENAI_APIKEY",
		"ANTHROPIC_API_KEY", "CLAUDE_API_KEY",
	} {
		t.Setenv(k, "")
	}
}

func TestNewChatClient_ExplicitOpenAI(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		OpenAI:      config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
		Categorizer: config.CategorizerConfig{Provider: "openai"},
	}

	client, model, err := newChatClient(cfg, discardLogger())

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

	_, _, err := newChatClient(cfg, discardLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "OPENAI_API_KEY")
}

func TestNewChatClient_ExplicitAnthropic(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		Anthropic:   config.AnthropicConfig{APIKey: "anth-key", Model: "claude-test"},
		Categorizer: config.CategorizerConfig{Provider: "anthropic"},
	}

	client, model, err := newChatClient(cfg, discardLogger())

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

	client, model, err := newChatClient(cfg, discardLogger())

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

	_, _, err := newChatClient(cfg, discardLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "ANTHROPIC_API_KEY")
}

func TestNewChatClient_UnknownProvider(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		Categorizer: config.CategorizerConfig{Provider: "gemini"},
	}

	_, _, err := newChatClient(cfg, discardLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown categorizer provider")
}

func TestNewChatClient_AutoDetect_OpenAIOnly(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		OpenAI: config.OpenAIConfig{APIKey: "open-key", Model: "gpt-test"},
	}

	client, model, err := newChatClient(cfg, discardLogger())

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

	client, model, err := newChatClient(cfg, discardLogger())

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

	client, model, err := newChatClient(cfg, discardLogger())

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

	client, model, err := newChatClient(cfg, discardLogger())

	require.NoError(t, err)
	_, ok := unwrapRetryingChatClient(t, client).(*openaiclient.Client)
	assert.True(t, ok, "both keys set without explicit provider should default to openai")
	assert.Equal(t, "gpt-test", model)
}

func TestNewChatClient_AutoDetect_NoKeys(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{}

	_, _, err := newChatClient(cfg, discardLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no LLM API key configured")
}

func TestNewChatClient_CaseInsensitiveProvider(t *testing.T) {
	clearLLMEnv(t)
	cfg := &config.Config{
		Anthropic:   config.AnthropicConfig{APIKey: "anth-key", Model: "claude-test"},
		Categorizer: config.CategorizerConfig{Provider: "  Anthropic  "},
	}

	client, _, err := newChatClient(cfg, discardLogger())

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
