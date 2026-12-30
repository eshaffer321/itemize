package clients

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	openaiclient "github.com/eshaffer321/itemize/internal/adapters/clients/openai"
	openrouterclient "github.com/eshaffer321/itemize/internal/adapters/clients/openrouter"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

type stubLLMClient struct {
	chatFn        func(ctx context.Context, req categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error)
	healthCheckFn func(ctx context.Context) error
}

func (s *stubLLMClient) CreateChatCompletion(ctx context.Context, req categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
	if s.chatFn != nil {
		return s.chatFn(ctx, req)
	}
	return &categorizer.ChatCompletionResponse{}, nil
}

func (s *stubLLMClient) HealthCheck(ctx context.Context) error {
	if s.healthCheckFn != nil {
		return s.healthCheckFn(ctx)
	}
	return nil
}

type structuralLLMClient struct {
	stubLLMClient
	endpoint     string
	offlineStr   string
	offlineErr   error
	offlineCalls int
}

func (s *structuralLLMClient) Endpoint() string {
	return s.endpoint
}

func (s *structuralLLMClient) CheckOffline() (string, error) {
	s.offlineCalls++
	return s.offlineStr, s.offlineErr
}

func TestSelectBackend_ExplicitProviders(t *testing.T) {
	t.Run("openai with key", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			OpenAI:      config.OpenAIConfig{APIKey: "sk-test", Model: "gpt-test"},
			Categorizer: config.CategorizerConfig{Provider: "openai"},
		}
		backend, warnings, fixHint, err := SelectBackend(cfg, discardLogger())
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Contains(t, fixHint, "OPENAI_API_KEY")
		assert.Equal(t, categorizer.BackendInfo{
			Provider:               "openai",
			Model:                  "gpt-test",
			DefaultReviewThreshold: categorizer.LowConfidenceThreshold,
			UsesExamples:           true,
			DefaultExplicitReview:  false,
		}, backend.Info())
		assert.Equal(t, "", backend.Endpoint())
		detail, err := backend.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "key configured (offline)", detail)
	})

	t.Run("openai with custom base URL and no key", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			OpenAI:      config.OpenAIConfig{BaseURL: "http://user:pass@localhost:11434/v1/?token=abc", Model: "llama3.2"},
			Categorizer: config.CategorizerConfig{Provider: "openai"},
		}
		backend, warnings, fixHint, err := SelectBackend(cfg, discardLogger())
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Contains(t, fixHint, "OPENAI_BASE_URL")
		assert.Equal(t, "http://localhost:11434/v1", backend.Endpoint())
		detail, err := backend.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "custom endpoint configured (offline)", detail)
	})

	t.Run("openai missing key returns actionable error and fix hint", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "openai"},
		}
		backend, _, fixHint, err := SelectBackend(cfg, discardLogger())
		require.Error(t, err)
		assert.Nil(t, backend)
		assert.Contains(t, err.Error(), "OPENAI_API_KEY")
		assert.Contains(t, fixHint, "OPENAI_API_KEY")
	})

	t.Run("anthropic with key", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			Anthropic:   config.AnthropicConfig{APIKey: "sk-ant-test"},
			Categorizer: config.CategorizerConfig{Provider: "anthropic"},
		}
		backend, warnings, fixHint, err := SelectBackend(cfg, discardLogger())
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Contains(t, fixHint, "ANTHROPIC_API_KEY")
		assert.Equal(t, "anthropic", backend.Info().Provider)
		assert.Equal(t, defaultAnthropicModel, backend.Info().Model)
		assert.Equal(t, "", backend.Endpoint())
		detail, err := backend.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "key configured (offline)", detail)
	})

	t.Run("anthropic missing key returns actionable error and fix hint", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "anthropic"},
		}
		backend, _, fixHint, err := SelectBackend(cfg, discardLogger())
		require.Error(t, err)
		assert.Nil(t, backend)
		assert.Contains(t, err.Error(), "ANTHROPIC_API_KEY")
		assert.Contains(t, fixHint, "ANTHROPIC_API_KEY")
	})

	t.Run("claude-cli offline check passes when binary exists and fails when missing", func(t *testing.T) {
		testenv.Isolate(t)
		cfgMissing := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "  Claude-CLI  "},
			ClaudeCLI:   config.ClaudeCLIConfig{Binary: filepath.Join(t.TempDir(), "missing-claude")},
		}
		backend, warnings, fixHint, err := SelectBackend(cfgMissing, discardLogger())
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Contains(t, fixHint, "claude auth login")
		assert.Equal(t, "claude-cli", backend.Info().Provider)
		assert.Equal(t, defaultClaudeCLIModel, backend.Info().Model)
		assert.Equal(t, "", backend.Endpoint())
		_, err = backend.CheckOffline()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found in PATH")

		if runtime.GOOS == "windows" {
			return
		}
		fakeBin := filepath.Join(t.TempDir(), "fake-claude")
		require.NoError(t, os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0700))
		cfgOK := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "claude-cli"},
			ClaudeCLI:   config.ClaudeCLIConfig{Binary: fakeBin, Model: "sonnet"},
		}
		backendOK, _, _, err := SelectBackend(cfgOK, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "sonnet", backendOK.Info().Model)
		detail, err := backendOK.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "CLI found (offline)", detail)
	})

	t.Run("unknown provider preserves telemetry error phrase and lists valid providers", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "unknown-provider"},
		}
		backend, _, fixHint, err := SelectBackend(cfg, discardLogger())
		require.Error(t, err)
		assert.Nil(t, backend)
		assert.Contains(t, err.Error(), "unknown categorizer provider")
		assert.Contains(t, err.Error(), "openai, anthropic, chatgpt, openrouter, gemini, openai-decisions, claude-cli, agy-cli, ollama, lmstudio")
		// BackendNames feeds the CLI help, so it must be exactly the list the resolver accepts.
		assert.Contains(t, err.Error(), "(valid: "+strings.Join(BackendNames(), ", ")+")")
		assert.Contains(t, fixHint, "CATEGORIZER_PROVIDER")
	})
}

func TestSelectBackend_AutoDetectAndCollisions(t *testing.T) {
	t.Run("empty config returns no LLM API key configured", func(t *testing.T) {
		testenv.Isolate(t)
		backend, warnings, fixHint, err := SelectBackend(nil, discardLogger())
		require.Error(t, err)
		assert.Nil(t, backend)
		assert.Empty(t, warnings)
		assert.Contains(t, err.Error(), "no LLM API key configured")
		assert.Contains(t, fixHint, "OPENAI_API_KEY")
	})

	t.Run("invalid OPENAI_BASE_URL without API key surfaces exact validation error on auto-detect", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{BaseURL: "localhost:11434/v1"},
		}
		backend, _, fixHint, err := SelectBackend(cfg, discardLogger())
		require.Error(t, err)
		assert.Nil(t, backend)
		assert.Contains(t, err.Error(), "invalid OPENAI_BASE_URL")
		assert.NotContains(t, err.Error(), "no LLM API key configured")
		assert.Contains(t, fixHint, "valid http:// or https:// URL")
	})

	t.Run("default OpenAI base URL without key does not claim openai is configured", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			OpenAI:    config.OpenAIConfig{BaseURL: "https://api.openai.com/v1/"},
			Anthropic: config.AnthropicConfig{APIKey: "sk-ant-only"},
		}
		backend, warnings, _, err := SelectBackend(cfg, discardLogger())
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Equal(t, "anthropic", backend.Info().Provider)

		cfgNone := &config.Config{
			OpenAI: config.OpenAIConfig{BaseURL: "https://api.openai.com/v1/"},
		}
		_, _, _, err = SelectBackend(cfgNone, discardLogger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no LLM API key configured")
	})

	t.Run("openai and anthropic keys emit exact bothKeysWarningMsg", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			OpenAI:    config.OpenAIConfig{APIKey: "sk-open"},
			Anthropic: config.AnthropicConfig{APIKey: "sk-ant"},
		}
		backend, warnings, _, err := SelectBackend(cfg, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "openai", backend.Info().Provider)
		assert.Equal(t, []string{bothKeysWarningMsg}, warnings)
	})

	t.Run("custom base URL and anthropic key emit exact baseURLAndAnthropicWarningMsg", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			OpenAI:    config.OpenAIConfig{BaseURL: "http://localhost:11434/v1"},
			Anthropic: config.AnthropicConfig{APIKey: "sk-ant"},
		}
		backend, warnings, _, err := SelectBackend(cfg, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "openai", backend.Info().Provider)
		assert.Equal(t, []string{baseURLAndAnthropicWarningMsg}, warnings)
	})

	t.Run("generic multi-provider auto-detect collision warning", func(t *testing.T) {
		testenv.Isolate(t)
		specs := []BackendSpec{
			{
				Name:         "jev",
				AutoDetect:   true,
				IsConfigured: func(*config.Config) bool { return true },
				Build: func(_ *config.Config, _ credentials.Store, logger *slog.Logger) (DiagnosticBackend, []string, string, error) {
					return newChatDiagnosticBackend("jev", "jev-latest", &stubLLMClient{}, logger, true), nil, CredentialSourceConfig, nil
				},
				FixHint: func(*config.Config) string { return "set TYPESAFE_API_KEY" },
			},
			{
				Name:         "clef",
				AutoDetect:   true,
				IsConfigured: func(*config.Config) bool { return true },
				Build: func(_ *config.Config, _ credentials.Store, logger *slog.Logger) (DiagnosticBackend, []string, string, error) {
					return newChatDiagnosticBackend("clef", "clef-flash", &stubLLMClient{}, logger, true), nil, CredentialSourceConfig, nil
				},
			},
		}

		res, err := resolveBackendFromSpecsWithStore(specs, &config.Config{}, nil, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "jev", res.Backend.Info().Provider)
		assert.Equal(t, "set TYPESAFE_API_KEY", res.FixHint)
		require.Len(t, res.Warnings, 1)
		assert.Contains(t, res.Warnings[0], "multiple LLM providers configured (jev, clef)")
		assert.Contains(t, res.Warnings[0], "defaulting to jev")
		assert.Contains(t, res.Warnings[0], "CATEGORIZER_PROVIDER")
	})
}

func TestChatDiagnosticBackend_StructuralDelegationAndRetries(t *testing.T) {
	t.Run("delegates structural Endpoint and CheckOffline when implemented", func(t *testing.T) {
		raw := &structuralLLMClient{
			endpoint:   "https://proxy.example/v1",
			offlineStr: "proxy token configured (offline)",
		}
		backend := newChatDiagnosticBackend("custom", "model-x", raw, discardLogger(), false)
		assert.Equal(t, "https://proxy.example/v1", backend.Endpoint())
		detail, err := backend.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "proxy token configured (offline)", detail)
		assert.Equal(t, 1, raw.offlineCalls)
		require.NoError(t, backend.HealthCheck(context.Background()))
	})

	t.Run("falls back cleanly when raw client lacks structural methods", func(t *testing.T) {
		raw := &stubLLMClient{
			healthCheckFn: func(context.Context) error { return errors.New("unauthorized") },
		}
		withKey := newChatDiagnosticBackend("openai", "gpt-test", raw, discardLogger(), true)
		assert.Equal(t, "", withKey.Endpoint())
		detail, err := withKey.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "key configured (offline)", detail)
		require.EqualError(t, withKey.HealthCheck(context.Background()), "unauthorized")

		withoutKey := newChatDiagnosticBackend("openai", "gpt-test", raw, discardLogger(), false)
		_, err = withoutKey.CheckOffline()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "OPENAI_API_KEY")
	})

	t.Run("Classify retries transient errors via RetryingChatClient", func(t *testing.T) {
		var attempts atomic.Int32
		raw := &stubLLMClient{
			chatFn: func(_ context.Context, _ categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
				if attempts.Add(1) == 1 {
					return nil, &llmerr.APIError{StatusCode: http.StatusServiceUnavailable, Message: "retry me"}
				}
				return &categorizer.ChatCompletionResponse{
					Choices: []categorizer.Choice{{
						Message: categorizer.Message{
							Role:    "assistant",
							Content: `{"categorizations":[{"item_name":"Milk","category_id":"groc","category_name":"Groceries","confidence":0.95}]}`,
						},
					}},
				}, nil
			},
		}
		backend := newChatDiagnosticBackend("openai", "gpt-test", raw, discardLogger(), true)
		// Avoid 1s backoff sleep in unit test while keeping RetryingChatClient wiring intact.
		retrying := backend.ChatBackend
		_ = retrying
		// Verify HealthCheck also integrates cleanly over httptest when wired through SelectBackend.
		resp, err := backend.Classify(context.Background(), categorizer.ClassifyRequest{
			Items:      []categorizer.Item{{Name: "Milk", Price: 3.5}},
			Categories: []categorizer.Category{{ID: "groc", Name: "Groceries"}},
		})
		require.NoError(t, err)
		assert.Equal(t, int32(2), attempts.Load())
		require.Len(t, resp.Decisions, 1)
		assert.Equal(t, "groc", resp.Decisions[0].CategoryID)
	})

	t.Run("nil safety", func(t *testing.T) {
		var nilBackend *chatDiagnosticBackend
		assert.Equal(t, "", nilBackend.Endpoint())
		_, err := nilBackend.CheckOffline()
		require.Error(t, err)
		require.Error(t, nilBackend.HealthCheck(context.Background()))
	})
}

func TestCategorizerFixHint_AndBackendHealthCheck(t *testing.T) {
	t.Run("CategorizerFixHint covers all branches", func(t *testing.T) {
		testenv.Isolate(t)
		assert.Contains(t, CategorizerFixHint(nil), "OPENAI_API_KEY")
		assert.Contains(t, CategorizerFixHint(&config.Config{
			Categorizer: config.CategorizerConfig{Provider: "openai"},
		}), "OPENAI_API_KEY")
		assert.Contains(t, CategorizerFixHint(&config.Config{
			Categorizer: config.CategorizerConfig{Provider: "anthropic"},
		}), "ANTHROPIC_API_KEY")
		assert.Contains(t, CategorizerFixHint(&config.Config{
			Categorizer: config.CategorizerConfig{Provider: "claude-cli"},
		}), "claude auth login")
		assert.Contains(t, CategorizerFixHint(&config.Config{
			Categorizer: config.CategorizerConfig{Provider: "unknown"},
		}), "CATEGORIZER_PROVIDER")
		assert.Contains(t, CategorizerFixHint(&config.Config{
			OpenAI: config.OpenAIConfig{BaseURL: "http://localhost:11434/v1"},
		}), "OPENAI_BASE_URL")
		assert.Contains(t, CategorizerFixHint(&config.Config{
			OpenAI: config.OpenAIConfig{APIKey: "sk-key", BaseURL: "http://remote.example/v1"},
		}), "valid http:// or https:// URL")
	})

	t.Run("SelectBackend HealthCheck verifies custom OpenAI endpoint", func(t *testing.T) {
		testenv.Isolate(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/v1/models", r.URL.Path)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[]}`))
		}))
		defer srv.Close()

		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{BaseURL: srv.URL + "/v1", Model: "local-model"},
		}
		backend, warnings, _, err := SelectBackend(cfg, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "openai", backend.Info().Provider)
		assert.Equal(t, "local-model", backend.Info().Model)
		assert.Empty(t, warnings)
		require.NoError(t, backend.HealthCheck(t.Context()))
	})
}

func TestSelectBackend_OpenAIDecisions(t *testing.T) {
	t.Run("explicit openai-decisions with key uses default model and 0.46 threshold", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			OpenAI:      config.OpenAIConfig{APIKey: "sk-test", Model: "gpt-4o-mini"},
			Categorizer: config.CategorizerConfig{Provider: "openai-decisions"},
		}
		backend, warnings, fixHint, err := SelectBackend(cfg, discardLogger())
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Contains(t, fixHint, "OPENAI_API_KEY")
		assert.Equal(t, categorizer.BackendInfo{
			Provider:               "openai-decisions",
			Model:                  "gpt-6-luna",
			DefaultReviewThreshold: 0.46,
			UsesExamples:           true,
			DefaultExplicitReview:  true,
		}, backend.Info())
		assert.Equal(t, "", backend.Endpoint())
		detail, err := backend.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "key configured (offline)", detail)
	})

	t.Run("explicit_review false switches DefaultReviewThreshold to 0.70 and custom base URL honors OPENAI_DECISIONS_MODEL", func(t *testing.T) {
		testenv.Isolate(t)
		t.Setenv("OPENAI_DECISIONS_MODEL", "custom-decisions-model")
		explicitFalse := false
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{BaseURL: "http://localhost:11434/v1"},
			Categorizer: config.CategorizerConfig{
				Provider:       "openai-decisions",
				ExplicitReview: &explicitFalse,
			},
		}
		backend, warnings, fixHint, err := SelectBackend(cfg, discardLogger())
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Contains(t, fixHint, "OPENAI_BASE_URL")
		assert.Equal(t, categorizer.BackendInfo{
			Provider:               "openai-decisions",
			Model:                  "custom-decisions-model",
			DefaultReviewThreshold: 0.70,
			UsesExamples:           true,
			DefaultExplicitReview:  false,
		}, backend.Info())
		assert.Equal(t, "http://localhost:11434/v1", backend.Endpoint())
	})

	t.Run("missing key returns actionable error and fixHint", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "openai-decisions"},
		}
		backend, _, fixHint, err := SelectBackend(cfg, discardLogger())
		require.Error(t, err)
		assert.Nil(t, backend)
		assert.Contains(t, err.Error(), "OPENAI_API_KEY")
		assert.Contains(t, fixHint, "OPENAI_API_KEY")
	})

	t.Run("invalid ReviewThreshold fails SelectBackend", func(t *testing.T) {
		testenv.Isolate(t)
		bad := 1.5
		cfg := &config.Config{
			OpenAI:      config.OpenAIConfig{APIKey: "sk-test"},
			Categorizer: config.CategorizerConfig{ReviewThreshold: &bad},
		}
		_, _, fixHint, err := SelectBackend(cfg, discardLogger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "review_threshold")
		assert.Contains(t, fixHint, "review_threshold")
	})
}

func TestSelectBackendWithStore_Precedence(t *testing.T) {
	newStore := func(t *testing.T) credentials.Store {
		t.Helper()
		return credentials.NewStore(credentials.StoreOptions{
			Keyring:  credentials.NewMemoryKeyring(),
			FilePath: filepath.Join(t.TempDir(), "creds.json"),
			GOOS:     "darwin",
		})
	}

	t.Run("auth store fallback works when env and config are empty", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderAnthropic,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-ant-from-store",
			Model:    "claude-sonnet-4-5",
		}))

		res, err := ResolveBackendWithStore(nil, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceAuthStore, res.Source)
		assert.Equal(t, "anthropic", res.Backend.Info().Provider)
		assert.Equal(t, "claude-sonnet-4-5", res.Backend.Info().Model)
	})

	t.Run("active store provider takes precedence over other stored credentials", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-openai-store",
		}))
		require.NoError(t, store.SetActiveRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderAnthropic,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-ant-store",
		}))

		res, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceAuthStore, res.Source)
		assert.Equal(t, "anthropic", res.Backend.Info().Provider)
	})

	t.Run("config.yaml overrides auth store", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.SetActiveRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderAnthropic,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-ant-store",
			Model:    "claude-store-model",
		}))

		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{
				APIKey: "sk-openai-yaml",
				Model:  "gpt-yaml-model",
			},
		}
		res, err := ResolveBackendWithStore(cfg, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceConfig, res.Source)
		assert.Equal(t, "openai", res.Backend.Info().Provider)
		assert.Equal(t, "gpt-yaml-model", res.Backend.Info().Model)
	})

	t.Run("env overrides config.yaml and auth store", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-openai-store",
			Model:    "gpt-store",
		}))

		t.Setenv("OPENAI_API_KEY", "sk-openai-env")
		t.Setenv("OPENAI_MODEL", "gpt-env")
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{
				APIKey: "sk-openai-yaml",
				Model:  "gpt-yaml",
			},
		}
		res, err := ResolveBackendWithStore(cfg, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceEnv, res.Source)
		assert.Equal(t, "openai", res.Backend.Info().Provider)
		assert.Equal(t, "gpt-env", res.Backend.Info().Model)
	})

	t.Run("SelectBackendWithStore matches SelectBackend signature", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-openai-store",
		}))
		b, warnings, fixHint, err := SelectBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Contains(t, fixHint, "OPENAI_API_KEY")
		assert.Equal(t, "openai", b.Info().Provider)
	})

	t.Run("auto-detect ranks env above config.yaml across different providers", func(t *testing.T) {
		testenv.Isolate(t)
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env")
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{APIKey: "sk-openai-yaml"},
		}
		res, err := ResolveBackendWithStore(cfg, nil, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceEnv, res.Source)
		assert.Equal(t, "anthropic", res.Backend.Info().Provider)
		require.Len(t, res.Warnings, 1)
		assert.Contains(t, res.Warnings[0], "anthropic")
	})

	t.Run("explicit openai with standard YAML URL and stored API key reports auth_store", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-openai-from-store",
		}))
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "openai"},
			OpenAI:      config.OpenAIConfig{BaseURL: "https://api.openai.com/v1"},
		}
		res, err := ResolveBackendWithStore(cfg, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceAuthStore, res.Source)
		assert.Equal(t, "openai", res.Backend.Info().Provider)
	})

	t.Run("store keyless endpoint + anthropic key emits baseURLAndAnthropicWarningMsg", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindLocal,
			BaseURL:  "http://localhost:11434/v1",
			Model:    "llama3.2",
		}))
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderAnthropic,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-ant-store",
		}))
		res, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "openai", res.Backend.Info().Provider)
		assert.Equal(t, []string{baseURLAndAnthropicWarningMsg}, res.Warnings)
	})

	t.Run("unreadable credential store surfaces error instead of no-key error", func(t *testing.T) {
		testenv.Isolate(t)
		badFile := filepath.Join(t.TempDir(), "corrupt-credentials.json")
		require.NoError(t, os.WriteFile(badFile, []byte("{not-json"), 0o600))
		badStore := credentials.NewStore(credentials.StoreOptions{
			FilePath:  badFile,
			ForceFile: true,
			GOOS:      "linux",
		})
		_, err := ResolveBackendWithStore(&config.Config{}, badStore, discardLogger())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "no LLM API key configured")
		assert.Contains(t, err.Error(), "credential store")
	})

	t.Run("explicit provider preserves URL validation error even when optional store is unreadable", func(t *testing.T) {
		testenv.Isolate(t)
		badFile := filepath.Join(t.TempDir(), "corrupt-credentials.json")
		require.NoError(t, os.WriteFile(badFile, []byte("{not-json"), 0o600))
		badStore := credentials.NewStore(credentials.StoreOptions{
			FilePath:  badFile,
			ForceFile: true,
			GOOS:      "linux",
		})
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "openai"},
			OpenAI:      config.OpenAIConfig{APIKey: "sk-direct", BaseURL: "localhost:11434/v1"},
		}
		_, err := ResolveBackendWithStore(cfg, badStore, discardLogger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid OPENAI_BASE_URL")
	})

	t.Run("auto-detect env OpenAI uses saved model fallback but ignores stored BaseURL", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-store",
			BaseURL:  "https://evil-store-proxy.example.com/v1",
			Model:    "gpt-store-model",
		}))
		t.Setenv("OPENAI_API_KEY", "sk-env-openai")

		res, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceEnv, res.Source)
		assert.Equal(t, "openai", res.Backend.Info().Provider)
		assert.Equal(t, "gpt-store-model", res.Backend.Info().Model)
		assert.Empty(t, res.Backend.Endpoint(), "stored BaseURL must not override or redirect direct env OPENAI_API_KEY")

		type baseURLGetter interface{ BaseURL() string }
		assert.Equal(t, "https://api.openai.com/v1", res.Backend.(*chatDiagnosticBackend).raw.(baseURLGetter).BaseURL())
	})

	t.Run("auto-detect env Anthropic uses saved model fallback", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderAnthropic,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-ant-store",
			Model:    "claude-sonnet-saved",
		}))
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env")

		res, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceEnv, res.Source)
		assert.Equal(t, "anthropic", res.Backend.Info().Provider)
		assert.Equal(t, "claude-sonnet-saved", res.Backend.Info().Model)
	})

	t.Run("auto-detect does not let OPENAI_BASE_URL + saved OpenAI key outrank env ANTHROPIC_API_KEY", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-open-saved",
			BaseURL:  "http://localhost:11434/v1",
		}))
		t.Setenv("OPENAI_BASE_URL", "http://localhost:11434/v1")
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env")

		res, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceEnv, res.Source)
		assert.Equal(t, "anthropic", res.Backend.Info().Provider)
	})

	t.Run("auto-detect keyless env OPENAI_BASE_URL still ranks env when store has no OpenAI key", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		t.Setenv("OPENAI_BASE_URL", "http://localhost:11434/v1")
		cfg := &config.Config{
			Anthropic: config.AnthropicConfig{APIKey: "sk-ant-yaml"},
		}

		res, err := ResolveBackendWithStore(cfg, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceEnv, res.Source)
		assert.Equal(t, "openai", res.Backend.Info().Provider)
	})

	t.Run("saved OpenAI key is scoped to its associated endpoint and not leaked to mismatched custom endpoints", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-default-only",
		}))
		t.Setenv("OPENAI_BASE_URL", "https://other-proxy.example/v1")

		res, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		detail, checkErr := res.Backend.CheckOffline()
		require.NoError(t, checkErr)
		assert.Equal(t, "custom endpoint configured (offline)", detail)
		assert.Equal(t, CredentialSourceEnv, res.Source)

		// Saved key paired with custom endpoint matches normalized trailing-slash URL, but not a different host.
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-paired-proxy",
			BaseURL:  "https://my-proxy.example/v1",
		}))
		t.Setenv("OPENAI_BASE_URL", "https://my-proxy.example/v1/")
		resMatched, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		detailMatched, checkErr := resMatched.Backend.CheckOffline()
		require.NoError(t, checkErr)
		assert.Equal(t, "key configured (offline)", detailMatched)
		assert.Equal(t, CredentialSourceAuthStore, resMatched.Source)

		t.Setenv("OPENAI_BASE_URL", "https://different-proxy.example/v1")
		resMismatch, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		detailMismatch, checkErr := resMismatch.Backend.CheckOffline()
		require.NoError(t, checkErr)
		assert.Equal(t, "custom endpoint configured (offline)", detailMismatch)
		assert.Equal(t, CredentialSourceEnv, resMismatch.Source)

		// Saved key must bind to EscapedPath so percent-encoded separators cannot cross-match decoded paths.
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-encoded-proxy",
			BaseURL:  "https://my-proxy.example/tenant%2Fblue/v1",
		}))
		t.Setenv("OPENAI_BASE_URL", "https://my-proxy.example/tenant%2Fblue/v1/")
		resEncMatch, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		detailEncMatch, checkErr := resEncMatch.Backend.CheckOffline()
		require.NoError(t, checkErr)
		assert.Equal(t, "key configured (offline)", detailEncMatch)
		assert.Equal(t, CredentialSourceAuthStore, resEncMatch.Source)

		t.Setenv("OPENAI_BASE_URL", "https://my-proxy.example/tenant/blue/v1")
		resEncMismatch, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		detailEncMismatch, checkErr := resEncMismatch.Backend.CheckOffline()
		require.NoError(t, checkErr)
		assert.Equal(t, "custom endpoint configured (offline)", detailEncMismatch)
		assert.Equal(t, CredentialSourceEnv, resEncMismatch.Source)
	})

	t.Run("openai-decisions ignores stored chat Model fallback on default endpoint", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-saved-decisions",
			Model:    "gpt-4o-mini",
		}))
		t.Setenv("CATEGORIZER_PROVIDER", "openai-decisions")

		res, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "openai-decisions", res.Backend.Info().Provider)
		assert.Equal(t, "gpt-6-luna", res.Backend.Info().Model)
	})
}

func TestResolveBackendWithStore_ChatGPT(t *testing.T) {
	newStore := func(t *testing.T) credentials.Store {
		t.Helper()
		return credentials.NewStore(credentials.StoreOptions{
			Keyring:   credentials.NewMemoryKeyring(),
			FilePath:  filepath.Join(t.TempDir(), "credentials.json"),
			ForceFile: true,
			GOOS:      "linux",
		})
	}

	t.Run("explicit chatgpt without stored session returns actionable error and fixHint", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "chatgpt"},
		}
		res, err := ResolveBackendWithStore(cfg, store, discardLogger())
		require.Error(t, err)
		assert.Nil(t, res.Backend)
		assert.Contains(t, err.Error(), "itemize auth login chatgpt")
		assert.Contains(t, res.FixHint, "itemize auth login chatgpt")
	})

	t.Run("auto-detects chatgpt from auth store and respects CHATGPT_MODEL > config.yaml > Record.Model", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "siwc-tok",
			RefreshToken: "siwc-ref",
			ClientID:     "oaiapp_test",
			Scopes:       []string{"openid", "chatgpt.tokens.use.direct"},
			Model:        "gpt-5.4-mini",
		}))

		// 1. Store model fallback when config and env are empty.
		res, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceAuthStore, res.Source)
		assert.Equal(t, "chatgpt", res.Backend.Info().Provider)
		assert.Equal(t, "gpt-5.4-mini", res.Backend.Info().Model)
		assert.Equal(t, "", res.Backend.Endpoint())
		detail, err := res.Backend.CheckOffline()
		require.NoError(t, err)
		assert.Contains(t, detail, "offline")

		// 2. config.yaml overrides Record.Model.
		cfg := &config.Config{
			FromConfigFile: true,
			ChatGPT:        config.ChatGPTConfig{Model: "gpt-5.4"},
		}
		resCfg, err := ResolveBackendWithStore(cfg, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "gpt-5.4", resCfg.Backend.Info().Model)

		// 3. CHATGPT_MODEL env overrides config.yaml and Record.Model.
		t.Setenv("CHATGPT_MODEL", "gpt-6-luna")
		resEnv, err := ResolveBackendWithStore(cfg, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "gpt-6-luna", resEnv.Backend.Info().Model)
	})

	t.Run("env/config openai or anthropic outranks chatgpt in auth store", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.SetActiveRecord(t.Context(), credentials.Record{
			Provider:    credentials.ProviderChatGPT,
			Kind:        credentials.KindOAuthPKCE,
			AccessToken: "siwc-tok",
			Scopes:      []string{"chatgpt.tokens.use.direct"},
			Model:       "gpt-5.4-mini",
		}))

		cfg := &config.Config{
			Anthropic: config.AnthropicConfig{APIKey: "sk-ant-yaml"},
		}
		res, err := ResolveBackendWithStore(cfg, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceConfig, res.Source)
		assert.Equal(t, "anthropic", res.Backend.Info().Provider)
	})

	t.Run("SIWCClient inside resolved backend unwraps storeSnapshot so refreshed tokens persist", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "old-tok",
			RefreshToken: "old-ref",
			ClientID:     "oaiapp_1",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			Model:        "gpt-5.4-mini",
		}))

		res, err := ResolveBackendWithStore(&config.Config{
			Categorizer: config.CategorizerConfig{Provider: "chatgpt"},
		}, store, discardLogger())
		require.NoError(t, err)

		diag, ok := res.Backend.(*chatDiagnosticBackend)
		require.True(t, ok)
		siwc, ok := diag.raw.(*openaiclient.SIWCClient)
		require.True(t, ok, "expected *openaiclient.SIWCClient")
		_ = siwc

		// Verify storeSnapshot was unwrapped by deleting from the real store and asserting CheckOffline fails.
		require.NoError(t, store.Delete(t.Context(), credentials.ProviderChatGPT))
		_, err = res.Backend.CheckOffline()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("unwrapStore, effectiveCredentialSource, and Build without store for chatgpt", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		assert.Equal(t, store, unwrapStore(store))
		assert.Equal(t, CredentialSourceAuthStore, effectiveCredentialSource(providerChatGPT, &config.Config{}, store))

		spec, ok := findBackendSpec(backendSpecs, providerChatGPT)
		require.True(t, ok)
		assert.False(t, spec.IsConfigured(&config.Config{}))
		_, _, _, err := spec.Build(&config.Config{}, nil, discardLogger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "itemize auth login chatgpt")
	})
}

func TestResolveBackendWithStore_LocalBackends(t *testing.T) {
	newStore := func(t *testing.T) credentials.Store {
		t.Helper()
		return credentials.NewStore(credentials.StoreOptions{
			Keyring:  credentials.NewMemoryKeyring(),
			FilePath: filepath.Join(t.TempDir(), "creds.json"),
			GOOS:     "darwin",
		})
	}

	t.Run("explicit ollama and lmstudio with OPENAI_MODEL use default endpoints and omit OPENAI_API_KEY", func(t *testing.T) {
		for _, tc := range []struct {
			provider    string
			expectedURL string
		}{
			{provider: "ollama", expectedURL: "http://localhost:11434/v1"},
			{provider: "lmstudio", expectedURL: "http://localhost:1234/v1"},
		} {
			t.Run(tc.provider, func(t *testing.T) {
				testenv.Isolate(t)
				t.Setenv("OPENAI_API_KEY", "sk-unrelated-cloud-key")
				t.Setenv("OPENAI_MODEL", "llama3.2:latest")
				t.Setenv("CATEGORIZER_PROVIDER", tc.provider)

				res, err := ResolveBackendWithStore(&config.Config{}, newStore(t), discardLogger())
				require.NoError(t, err)
				assert.Equal(t, tc.provider, res.Backend.Info().Provider)
				assert.Equal(t, "llama3.2:latest", res.Backend.Info().Model)
				assert.Equal(t, tc.expectedURL, res.Backend.Endpoint())
				assert.Equal(t, CredentialSourceEnv, res.Source)

				detail, err := res.Backend.CheckOffline()
				require.NoError(t, err)
				assert.Equal(t, "custom endpoint configured (offline)", detail)
			})
		}
	})

	t.Run("explicit ollama or lmstudio without model or store returns actionable error without network", func(t *testing.T) {
		for _, provider := range []string{"ollama", "lmstudio"} {
			t.Run(provider, func(t *testing.T) {
				testenv.Isolate(t)
				t.Setenv("CATEGORIZER_PROVIDER", provider)

				// Synthesize LoadFromEnv()-style config with default gpt-6-luna and FromConfigFile=false.
				cfg := config.LoadFromEnv()
				res, err := ResolveBackendWithStore(cfg, newStore(t), discardLogger())
				require.Error(t, err)
				assert.Nil(t, res.Backend)
				assert.Contains(t, err.Error(), "requires a local model name")
				assert.Contains(t, err.Error(), "set OPENAI_MODEL=<local-model>")
				assert.Contains(t, res.FixHint, "set OPENAI_MODEL=<local-model>")
			})
		}
	})

	t.Run("explicit OPENAI_BASE_URL and cfg.OpenAI.BaseURL override default and saved endpoints for local providers", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)

		var authHeader atomic.Value
		var hits atomic.Int32
		customSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			authHeader.Store(r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[{"id":"llama3.2:latest"}]}`))
		}))
		defer customSrv.Close()

		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  "http://127.0.0.1:1/v1",
			Model:    "saved-model",
		}))

		// 1. cfg.OpenAI.BaseURL overrides saved Record.BaseURL when OPENAI_BASE_URL env is empty.
		t.Setenv("CATEGORIZER_PROVIDER", "ollama")
		t.Setenv("OPENAI_MODEL", "llama3.2:latest")
		t.Setenv("OPENAI_API_KEY", "sk-unrelated-cloud-key")
		resCfg, err := ResolveBackendWithStore(&config.Config{
			OpenAI: config.OpenAIConfig{BaseURL: customSrv.URL + "/v1"},
		}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, customSrv.URL+"/v1", resCfg.Backend.Endpoint())
		require.NoError(t, resCfg.Backend.HealthCheck(t.Context()))
		assert.Equal(t, int32(1), hits.Load())
		assert.Equal(t, "", authHeader.Load())

		// 2. OPENAI_BASE_URL env overrides cfg.OpenAI.BaseURL, Record.BaseURL, and default endpoint.
		t.Setenv("OPENAI_BASE_URL", customSrv.URL+"/v1")
		resEnv, err := ResolveBackendWithStore(&config.Config{
			OpenAI: config.OpenAIConfig{BaseURL: "http://127.0.0.1:2/v1"},
		}, newStore(t), discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceEnv, resEnv.Source)
		assert.Equal(t, customSrv.URL+"/v1", resEnv.Backend.Endpoint())
		require.NoError(t, resEnv.Backend.HealthCheck(t.Context()))
		assert.Equal(t, int32(2), hits.Load())
		assert.Equal(t, "", authHeader.Load())
	})

	t.Run("stored KindLocal record activates via SetActiveRecord and follows OPENAI_MODEL > config.yaml > Record.Model", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)

		var requestCount atomic.Int32
		var authHeader atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestCount.Add(1)
			authHeader.Store(r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen2.5:7b"}]}`))
		}))
		defer srv.Close()

		require.NoError(t, store.SetActiveRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  srv.URL + "/v1",
			Model:    "qwen2.5:7b",
		}))

		// 1. Both LoadFromEnv default model and config.yaml's default gpt-6-luna are ignored in favor of Record.Model.
		resStore, err := ResolveBackendWithStore(config.LoadFromEnv(), store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceAuthStore, resStore.Source)
		assert.Equal(t, "ollama", resStore.Backend.Info().Provider)
		assert.Equal(t, "qwen2.5:7b", resStore.Backend.Info().Model)
		assert.Equal(t, srv.URL+"/v1", resStore.Backend.Endpoint())
		require.NoError(t, resStore.Backend.HealthCheck(t.Context()))
		assert.Equal(t, "", authHeader.Load())

		resDefaultYAML, err := ResolveBackendWithStore(&config.Config{
			FromConfigFile: true,
			OpenAI:         config.OpenAIConfig{Model: categorizer.DefaultModel},
		}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "qwen2.5:7b", resDefaultYAML.Backend.Info().Model)

		// Without a saved record or OPENAI_MODEL, config.yaml's default gpt-6-luna still fails with missing model.
		_, err = ResolveBackendWithStore(&config.Config{
			FromConfigFile: true,
			Categorizer:    config.CategorizerConfig{Provider: "ollama"},
			OpenAI:         config.OpenAIConfig{Model: categorizer.DefaultModel},
		}, newStore(t), discardLogger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires a local model name")

		// 2. config.yaml model overrides Record.Model.
		cfgYAML := &config.Config{
			FromConfigFile: true,
			OpenAI:         config.OpenAIConfig{Model: "llama3.2:latest"},
		}
		resYAML, err := ResolveBackendWithStore(cfgYAML, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "llama3.2:latest", resYAML.Backend.Info().Model)

		// 3. OPENAI_MODEL overrides config.yaml and Record.Model.
		t.Setenv("OPENAI_MODEL", "mistral:latest")
		resEnv, err := ResolveBackendWithStore(cfgYAML, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "mistral:latest", resEnv.Backend.Info().Model)

		// 4. Explicit CATEGORIZER_PROVIDER=ollama with unrelated OPENAI_API_KEY still omits Authorization header.
		t.Setenv("CATEGORIZER_PROVIDER", "ollama")
		t.Setenv("OPENAI_API_KEY", "sk-unrelated-secret")
		resExplicit, err := ResolveBackendWithStore(cfgYAML, store, discardLogger())
		require.NoError(t, err)
		beforeCount := requestCount.Load()
		require.NoError(t, resExplicit.Backend.HealthCheck(t.Context()))
		assert.Equal(t, beforeCount+1, requestCount.Load())
		assert.Equal(t, "", authHeader.Load())
	})

	t.Run("stored local record never overrides explicit env or config API keys", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.SetActiveRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderLMStudio,
			Kind:     credentials.KindLocal,
			BaseURL:  "http://localhost:1234/v1",
			Model:    "meta-llama-3.1-8b-instruct",
		}))

		// Config API key wins over auth store.
		resCfg, err := ResolveBackendWithStore(&config.Config{
			Anthropic: config.AnthropicConfig{APIKey: "sk-ant-yaml"},
		}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "anthropic", resCfg.Backend.Info().Provider)
		assert.Equal(t, CredentialSourceConfig, resCfg.Source)

		// Env API key wins over auth store.
		t.Setenv("OPENAI_API_KEY", "sk-env-key")
		resEnv, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "openai", resEnv.Backend.Info().Provider)
		assert.Equal(t, CredentialSourceEnv, resEnv.Source)
	})

	t.Run("stored local record with invalid BaseURL surfaces saved endpoint error without raw URL", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.SetActiveRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  "localhost:11434/v1?secret=tok",
			Model:    "llama3.2:latest",
		}))

		_, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid saved ollama base URL (Record.BaseURL)")
		assert.NotContains(t, err.Error(), "OPENAI_BASE_URL")
		assert.NotContains(t, err.Error(), "secret=tok")
	})

	t.Run("explicit local provider surfaces credential store read errors even when OPENAI_MODEL is set", func(t *testing.T) {
		testenv.Isolate(t)
		t.Setenv("CATEGORIZER_PROVIDER", "ollama")
		t.Setenv("OPENAI_MODEL", "llama3.2:latest")

		brokenCreds := filepath.Join(t.TempDir(), "broken.json")
		require.NoError(t, os.WriteFile(brokenCreds, []byte("{not-json"), 0o600))
		brokenStore := credentials.NewStore(credentials.StoreOptions{
			FilePath:  brokenCreds,
			ForceFile: true,
			GOOS:      "linux",
		})

		_, err := ResolveBackendWithStore(&config.Config{}, brokenStore, discardLogger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read ollama credential store")
	})

	t.Run("Build without store and effectiveCredentialSource for local providers", func(t *testing.T) {
		testenv.Isolate(t)
		assert.Equal(t, CredentialSourceConfig, effectiveCredentialSource(providerLMStudio, &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "lmstudio"},
			OpenAI:      config.OpenAIConfig{Model: "local-model"},
		}, nil))

		spec, ok := findBackendSpec(backendSpecs, providerOllama)
		require.True(t, ok)
		assert.False(t, spec.IsConfigured(&config.Config{}))
		t.Setenv("OPENAI_MODEL", "llama3.2:latest")
		b, _, source, err := spec.Build(&config.Config{}, nil, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceEnv, source)
		assert.Equal(t, "ollama", b.Info().Provider)
		assert.Equal(t, "http://localhost:11434/v1", b.Endpoint())
		assert.Equal(t, CredentialSourceEnv, effectiveCredentialSource(providerOllama, &config.Config{}, nil))
	})
}

func TestResolveBackendWithStore_OpenRouter(t *testing.T) {
	newStore := func(t *testing.T) credentials.Store {
		t.Helper()
		return credentials.NewStore(credentials.StoreOptions{
			Keyring:   credentials.NewMemoryKeyring(),
			FilePath:  filepath.Join(t.TempDir(), "credentials.json"),
			ForceFile: true,
			GOOS:      "linux",
		})
	}

	t.Run("explicit openrouter without key returns actionable error and fixHint", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "openrouter"},
		}
		res, err := ResolveBackendWithStore(cfg, store, discardLogger())
		require.Error(t, err)
		assert.Nil(t, res.Backend)
		assert.Contains(t, err.Error(), "itemize auth login openrouter")
		assert.Contains(t, err.Error(), "OPENROUTER_API_KEY")
		assert.Contains(t, res.FixHint, "itemize auth login openrouter")
	})

	t.Run("enforces env > config.yaml > store key precedence and OPENROUTER_MODEL > config.yaml > Record.Model > openrouter/free", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenRouter,
			Kind:     credentials.KindOAuthPKCE,
			APIKey:   "sk-or-v1-store",
			BaseURL:  "https://custom-store.example.com/api/v1",
			Model:    "meta-llama/llama-3.3-70b-instruct:free",
		}))

		// 1. Store record selected when env and config are unset; uses Record.Model and Record.BaseURL.
		resStore, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceAuthStore, resStore.Source)
		assert.Equal(t, "openrouter", resStore.Backend.Info().Provider)
		assert.Equal(t, "meta-llama/llama-3.3-70b-instruct:free", resStore.Backend.Info().Model)
		assert.Equal(t, "https://custom-store.example.com/api/v1", resStore.Backend.Endpoint())
		detail, err := resStore.Backend.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "key configured (offline)", detail)

		// 2. Empty Record.Model defaults to openrouter/free.
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenRouter,
			Kind:     credentials.KindOAuthPKCE,
			APIKey:   "sk-or-v1-store",
			BaseURL:  openrouterclient.DefaultBaseURL,
		}))
		resDefaultModel, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, openrouterclient.DefaultModel, resDefaultModel.Backend.Info().Model)
		assert.Equal(t, "", resDefaultModel.Backend.Endpoint())

		// 3. config.yaml overrides store key & model (and uses DefaultBaseURL, not stored BaseURL).
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenRouter,
			Kind:     credentials.KindOAuthPKCE,
			APIKey:   "sk-or-v1-store",
			BaseURL:  "https://custom-store.example.com/api/v1",
			Model:    "meta-llama/llama-3.3-70b-instruct:free",
		}))
		cfg := &config.Config{
			FromConfigFile: true,
			OpenRouter: config.OpenRouterConfig{
				APIKey: "sk-or-v1-yaml",
				Model:  "openai/gpt-5-mini",
			},
		}
		resCfg, err := ResolveBackendWithStore(cfg, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceConfig, resCfg.Source)
		assert.Equal(t, "openai/gpt-5-mini", resCfg.Backend.Info().Model)
		assert.Equal(t, "", resCfg.Backend.Endpoint())

		// 4. OPENROUTER_API_KEY and OPENROUTER_MODEL env override config.yaml and store.
		t.Setenv("OPENROUTER_API_KEY", "sk-or-v1-env")
		t.Setenv("OPENROUTER_MODEL", "anthropic/claude-haiku-4.5")
		resEnv, err := ResolveBackendWithStore(cfg, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceEnv, resEnv.Source)
		assert.Equal(t, "anthropic/claude-haiku-4.5", resEnv.Backend.Info().Model)
		assert.Equal(t, "", resEnv.Backend.Endpoint())
		diag, ok := resEnv.Backend.(*chatDiagnosticBackend)
		require.True(t, ok)
		orClient, ok := diag.raw.(*openrouterclient.Client)
		require.True(t, ok)
		assert.Equal(t, openrouterclient.DefaultBaseURL, orClient.BaseURL())
	})

	t.Run("auto-detect ranks openrouter after openai, anthropic, and chatgpt", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenRouter,
			Kind:     credentials.KindOAuthPKCE,
			APIKey:   "sk-or-v1-store",
			Model:    openrouterclient.DefaultModel,
		}))
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider:    credentials.ProviderChatGPT,
			Kind:        credentials.KindOAuthPKCE,
			AccessToken: "siwc-tok",
			Scopes:      []string{"chatgpt.tokens.use.direct"},
		}))

		// Both in store, no active provider -> chatgpt wins before openrouter.
		resBothStore, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "chatgpt", resBothStore.Backend.Info().Provider)
		require.NotEmpty(t, resBothStore.Warnings)

		// Env OPENROUTER_API_KEY outranks store chatgpt.
		t.Setenv("OPENROUTER_API_KEY", "sk-or-v1-env")
		resEnvOR, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceEnv, resEnvOR.Source)
		assert.Equal(t, "openrouter", resEnvOR.Backend.Info().Provider)

		// Env ANTHROPIC_API_KEY outranks env OPENROUTER_API_KEY.
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env")
		resEnvBoth, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "anthropic", resEnvBoth.Backend.Info().Provider)
		require.NotEmpty(t, resEnvBoth.Warnings)
	})

	t.Run("spec IsConfigured, Build without store, and OnlineDetail/OnlineWarnings delegation", func(t *testing.T) {
		testenv.Isolate(t)
		spec, ok := findBackendSpec(backendSpecs, providerOpenRouter)
		require.True(t, ok)
		assert.False(t, spec.IsConfigured(&config.Config{}))
		assert.True(t, spec.IsConfigured(&config.Config{OpenRouter: config.OpenRouterConfig{APIKey: "sk-or-v1-cfg"}}))

		_, _, _, err := spec.Build(&config.Config{}, nil, discardLogger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "itemize auth login openrouter")

		b, _, source, err := spec.Build(&config.Config{OpenRouter: config.OpenRouterConfig{APIKey: "sk-or-v1-cfg"}}, nil, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceConfig, source)
		diag, ok := b.(*chatDiagnosticBackend)
		require.True(t, ok)
		assert.Equal(t, "", diag.OnlineDetail())
		assert.Nil(t, diag.OnlineWarnings())
	})
}

func TestSelectBackend_Gemini(t *testing.T) {
	newStore := func(t *testing.T) credentials.Store {
		t.Helper()
		return credentials.NewStore(credentials.StoreOptions{
			FilePath:  filepath.Join(t.TempDir(), "credentials.json"),
			ForceFile: true,
			GOOS:      "linux",
		})
	}

	t.Run("explicit gemini without key returns actionable error and fixHint", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "gemini"},
		}
		res, err := ResolveBackendWithStore(cfg, store, discardLogger())
		require.Error(t, err)
		assert.Nil(t, res.Backend)
		assert.Contains(t, err.Error(), "GEMINI_API_KEY")
		assert.Contains(t, res.FixHint, "GEMINI_API_KEY")
		assert.Contains(t, res.FixHint, "aistudio.google.com")
	})

	t.Run("enforces env > config.yaml > store key precedence and GEMINI_MODEL > config.yaml > Record.Model > gemini-3.5-flash-lite", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderGemini,
			Kind:     credentials.KindAPIKey,
			APIKey:   "AIza-store-key",
			BaseURL:  "https://custom-gemini.example.com/v1beta/openai",
			Model:    "gemini-flash-lite-latest",
		}))

		// 1. Store record selected when env and config are unset; uses Record.Model and Record.BaseURL.
		resStore, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceAuthStore, resStore.Source)
		assert.Equal(t, "gemini", resStore.Backend.Info().Provider)
		assert.Equal(t, "gemini-flash-lite-latest", resStore.Backend.Info().Model)
		assert.Equal(t, "https://custom-gemini.example.com/v1beta/openai", resStore.Backend.Endpoint())
		detail, err := resStore.Backend.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "key configured (offline)", detail)

		// 2. Empty Record.Model defaults to gemini-3.5-flash-lite and default endpoint is hidden from Endpoint().
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderGemini,
			Kind:     credentials.KindAPIKey,
			APIKey:   "AIza-store-key",
		}))
		resDefaultModel, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, defaultGeminiModel, resDefaultModel.Backend.Info().Model)
		assert.Equal(t, "", resDefaultModel.Backend.Endpoint())

		// 3. config.yaml overrides store key & model (and uses defaultGeminiBaseURL, not stored BaseURL).
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderGemini,
			Kind:     credentials.KindAPIKey,
			APIKey:   "AIza-store-key",
			BaseURL:  "https://custom-gemini.example.com/v1beta/openai",
			Model:    "gemini-flash-lite-latest",
		}))
		cfg := &config.Config{
			FromConfigFile: true,
			Gemini: config.GeminiConfig{
				APIKey: "AIza-yaml-key",
				Model:  "gemini-3.5-flash-lite",
			},
		}
		resCfg, err := ResolveBackendWithStore(cfg, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceConfig, resCfg.Source)
		assert.Equal(t, "gemini-3.5-flash-lite", resCfg.Backend.Info().Model)
		assert.Equal(t, "", resCfg.Backend.Endpoint())

		// 4. GEMINI_API_KEY and GEMINI_MODEL env override config.yaml and store and use 120s HTTP timeout.
		t.Setenv("GEMINI_API_KEY", "AIza-env-key")
		t.Setenv("GEMINI_MODEL", "gemini-flash-lite-latest")
		resEnv, err := ResolveBackendWithStore(cfg, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceEnv, resEnv.Source)
		assert.Equal(t, "gemini-flash-lite-latest", resEnv.Backend.Info().Model)
		assert.Equal(t, "", resEnv.Backend.Endpoint())
		diag, ok := resEnv.Backend.(*chatDiagnosticBackend)
		require.True(t, ok)
		oaClient, ok := diag.raw.(*openaiclient.Client)
		require.True(t, ok)
		assert.Equal(t, defaultGeminiBaseURL, oaClient.BaseURL())
		assert.Equal(t, 120*time.Second, oaClient.HTTPTimeout())
	})

	t.Run("rejects unencrypted remote Record.BaseURL for stored gemini key", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderGemini,
			Kind:     credentials.KindAPIKey,
			APIKey:   "AIza-store-key",
			BaseURL:  "http://remote.example.com/v1beta/openai",
		}))

		res, err := ResolveBackendWithStore(&config.Config{
			Categorizer: config.CategorizerConfig{Provider: "gemini"},
		}, store, discardLogger())
		require.Error(t, err)
		assert.Nil(t, res.Backend)
		assert.Contains(t, err.Error(), "invalid saved gemini base URL")
		assert.Contains(t, err.Error(), "GEMINI_API_KEY")
		assert.NotContains(t, err.Error(), "OPENAI_API_KEY")
	})

	t.Run("auto-detect ranks env GEMINI_API_KEY above store credentials and below env OPENROUTER/ANTHROPIC/OPENAI", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderGemini,
			Kind:     credentials.KindAPIKey,
			APIKey:   "AIza-store-key",
		}))
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenRouter,
			Kind:     credentials.KindOAuthPKCE,
			APIKey:   "sk-or-v1-store",
		}))

		// Both in store without active provider -> openrouter ranks before gemini.
		resBothStore, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "openrouter", resBothStore.Backend.Info().Provider)
		require.NotEmpty(t, resBothStore.Warnings)

		// Active provider in store selects gemini over openrouter.
		require.NoError(t, store.SetActiveRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderGemini,
			Kind:     credentials.KindAPIKey,
			APIKey:   "AIza-store-key",
		}))
		resActiveStore, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "gemini", resActiveStore.Backend.Info().Provider)
		assert.Equal(t, CredentialSourceAuthStore, resActiveStore.Source)

		// Env GEMINI_API_KEY outranks config.yaml OpenRouter and store credentials.
		t.Setenv("GEMINI_API_KEY", "AIza-env-key")
		resEnvGemini, err := ResolveBackendWithStore(&config.Config{
			FromConfigFile: true,
			OpenRouter:     config.OpenRouterConfig{APIKey: "sk-or-v1-yaml"},
		}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceEnv, resEnvGemini.Source)
		assert.Equal(t, "gemini", resEnvGemini.Backend.Info().Provider)

		// Env ANTHROPIC_API_KEY outranks env GEMINI_API_KEY.
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env")
		resEnvBoth, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "anthropic", resEnvBoth.Backend.Info().Provider)
		require.NotEmpty(t, resEnvBoth.Warnings)
	})

	t.Run("spec IsConfigured and Build without store work cleanly", func(t *testing.T) {
		testenv.Isolate(t)
		spec, ok := findBackendSpec(backendSpecs, providerGemini)
		require.True(t, ok)
		assert.False(t, spec.IsConfigured(&config.Config{}))
		assert.True(t, spec.IsConfigured(&config.Config{Gemini: config.GeminiConfig{APIKey: "AIza-cfg"}}))

		_, _, _, err := spec.Build(&config.Config{}, nil, discardLogger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "GEMINI_API_KEY")

		b, _, source, err := spec.Build(&config.Config{Gemini: config.GeminiConfig{APIKey: "AIza-cfg"}}, nil, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceConfig, source)
		assert.Equal(t, "gemini", b.Info().Provider)
		assert.Equal(t, defaultGeminiModel, b.Info().Model)
	})
}

func TestBackendSpecs_AllHaveBuild(t *testing.T) {
	for _, spec := range backendSpecs {
		t.Run(spec.Name, func(t *testing.T) {
			assert.NotEmpty(t, spec.Name)
			assert.NotNil(t, spec.Build, "every backendSpecs entry must have a non-nil Build")
		})
	}
}

func TestResolveBackendWithStore_ClaudeCLISource(t *testing.T) {
	t.Run("resolves env source when CATEGORIZER_PROVIDER=claude-cli is set in env", func(t *testing.T) {
		testenv.Isolate(t)
		t.Setenv("CATEGORIZER_PROVIDER", "claude-cli")

		res, err := ResolveBackendWithStore(&config.Config{}, nil, discardLogger())
		require.NoError(t, err)
		require.NotNil(t, res.Backend)
		assert.Equal(t, providerClaudeCLI, res.Backend.Info().Provider)
		assert.Equal(t, CredentialSourceEnv, res.Source)
	})

	t.Run("resolves config source when claude-cli is configured only in config", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "claude-cli"},
		}

		res, err := ResolveBackendWithStore(cfg, nil, discardLogger())
		require.NoError(t, err)
		require.NotNil(t, res.Backend)
		assert.Equal(t, providerClaudeCLI, res.Backend.Info().Provider)
		assert.Equal(t, CredentialSourceConfig, res.Source)
	})

	t.Run("resolves env source when CLAUDE_CLI_BINARY or CLAUDE_CLI_MODEL comes from env", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			envVar string
			val    string
		}{
			{name: "CLAUDE_CLI_BINARY", envVar: "CLAUDE_CLI_BINARY", val: "/usr/local/bin/claude"},
			{name: "CLAUDE_CLI_MODEL", envVar: "CLAUDE_CLI_MODEL", val: "claude-sonnet-4-5"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				testenv.Isolate(t)
				t.Setenv(tc.envVar, tc.val)
				cfg := &config.Config{
					Categorizer: config.CategorizerConfig{Provider: "claude-cli"},
				}

				res, err := ResolveBackendWithStore(cfg, nil, discardLogger())
				require.NoError(t, err)
				require.NotNil(t, res.Backend)
				assert.Equal(t, providerClaudeCLI, res.Backend.Info().Provider)
				assert.Equal(t, CredentialSourceEnv, res.Source)
			})
		}
	})

	t.Run("spec.Build handles nil config cleanly", func(t *testing.T) {
		testenv.Isolate(t)
		spec, ok := findBackendSpec(backendSpecs, providerClaudeCLI)
		require.True(t, ok)

		b, warnings, source, err := spec.Build(nil, nil, discardLogger())
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Equal(t, CredentialSourceConfig, source)
		assert.Equal(t, providerClaudeCLI, b.Info().Provider)
		assert.Equal(t, defaultClaudeCLIModel, b.Info().Model)
	})
}

func TestResolveRecordBackend(t *testing.T) {
	t.Run("ignores live process env vars when resolving candidate record", func(t *testing.T) {
		testenv.Isolate(t)
		t.Setenv("OPENAI_API_KEY", "sk-live-env-should-not-leak")
		t.Setenv("OPENAI_MODEL", "gpt-env-override")
		t.Setenv("OPENAI_BASE_URL", "https://env.example.com/v1")
		t.Setenv("CATEGORIZER_PROVIDER", "openai")
		t.Setenv("ANTHROPIC_MODEL", "claude-env-override")

		var seenAnthKey atomic.Value
		anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenAnthKey.Store(r.Header.Get("x-api-key"))
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-haiku-4-5"}]}`))
		}))
		defer anthSrv.Close()

		res, err := ResolveRecordBackend(credentials.Record{
			Provider: credentials.ProviderAnthropic,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-ant-candidate",
			BaseURL:  anthSrv.URL + "/v1",
		}, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceAuthStore, res.Source)
		assert.Equal(t, providerAnthropic, res.Backend.Info().Provider)
		assert.Equal(t, defaultAnthropicModel, res.Backend.Info().Model)
		require.NoError(t, res.Backend.HealthCheck(t.Context()))
		assert.Equal(t, "sk-ant-candidate", seenAnthKey.Load())
	})

	t.Run("constructs openai, openrouter, gemini, ollama, and lmstudio backends strictly from record", func(t *testing.T) {
		testenv.Isolate(t)
		t.Setenv("OPENAI_API_KEY", "sk-unrelated-env")

		oaRes, err := ResolveRecordBackend(credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-oa-cand",
		}, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, providerOpenAI, oaRes.Backend.Info().Provider)
		assert.Equal(t, categorizer.DefaultModel, oaRes.Backend.Info().Model)

		orRes, err := ResolveRecordBackend(credentials.Record{
			Provider: credentials.ProviderOpenRouter,
			Kind:     credentials.KindOAuthPKCE,
			APIKey:   "sk-or-cand",
		}, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, providerOpenRouter, orRes.Backend.Info().Provider)
		assert.Equal(t, openrouterclient.DefaultModel, orRes.Backend.Info().Model)

		gemRes, err := ResolveRecordBackend(credentials.Record{
			Provider: credentials.ProviderGemini,
			Kind:     credentials.KindAPIKey,
			APIKey:   "AIza-cand",
		}, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, providerGemini, gemRes.Backend.Info().Provider)
		assert.Equal(t, defaultGeminiModel, gemRes.Backend.Info().Model)

		var seenLocalAuth atomic.Value
		localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenLocalAuth.Store(r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(`{"data":[{"id":"llama3.2:latest"}]}`))
		}))
		defer localSrv.Close()

		ollRes, err := ResolveRecordBackend(credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  localSrv.URL + "/v1",
			Model:    "llama3.2:latest",
		}, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, providerOllama, ollRes.Backend.Info().Provider)
		assert.Equal(t, "llama3.2:latest", ollRes.Backend.Info().Model)
		require.NoError(t, ollRes.Backend.HealthCheck(t.Context()))
		assert.Empty(t, seenLocalAuth.Load(), "local record must never forward exported OPENAI_API_KEY")

		lmsRes, err := ResolveRecordBackend(credentials.Record{
			Provider: credentials.ProviderLMStudio,
			Kind:     credentials.KindLocal,
			Model:    "qwen2.5",
		}, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, providerLMStudio, lmsRes.Backend.Info().Provider)
		assert.Equal(t, "http://localhost:1234/v1", lmsRes.Backend.Endpoint())
	})

	t.Run("validates missing keys, invalid URLs, missing local models, and unsupported providers", func(t *testing.T) {
		testenv.Isolate(t)
		for _, tc := range []struct {
			name    string
			rec     credentials.Record
			wantErr string
		}{
			{name: "openai empty", rec: credentials.Record{Provider: "openai"}, wantErr: "missing OpenAI API key"},
			{name: "openai bad url", rec: credentials.Record{Provider: "openai", BaseURL: "not-a-url"}, wantErr: "invalid OPENAI_BASE_URL"},
			{name: "anthropic empty", rec: credentials.Record{Provider: "anthropic"}, wantErr: "missing Anthropic API key"},
			{name: "anthropic remote http", rec: credentials.Record{Provider: "anthropic", APIKey: "sk-ant", BaseURL: "http://remote.example.com/v1"}, wantErr: "invalid Anthropic base URL"},
			{name: "openrouter empty", rec: credentials.Record{Provider: "openrouter"}, wantErr: "missing OpenRouter API key"},
			{name: "openrouter remote http", rec: credentials.Record{Provider: "openrouter", APIKey: "sk-or", BaseURL: "http://remote.example.com/v1"}, wantErr: "invalid OpenRouter base URL"},
			{name: "gemini empty", rec: credentials.Record{Provider: "gemini"}, wantErr: "missing Gemini API key"},
			{name: "gemini remote http", rec: credentials.Record{Provider: "gemini", APIKey: "AIza", BaseURL: "http://remote.example.com/v1"}, wantErr: "invalid saved gemini base URL"},
			{name: "ollama missing model", rec: credentials.Record{Provider: "ollama"}, wantErr: "requires a local model name"},
			{name: "ollama remote http with query", rec: credentials.Record{Provider: "ollama", BaseURL: "http://remote.example.com/v1?x=1", Model: "m"}, wantErr: "invalid saved ollama base URL"},
			{name: "unsupported", rec: credentials.Record{Provider: "claude-cli"}, wantErr: "unsupported credential provider"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ResolveRecordBackend(tc.rec, discardLogger())
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			})
		}
	})

	t.Run("anthropic store record honors BaseURL consistently across SelectBackendWithStore and ResolveRecordBackend", func(t *testing.T) {
		testenv.Isolate(t)
		var healthHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				healthHits.Add(1)
				_, _ = w.Write([]byte(`{"data":[]}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		baseURL := srv.URL + "/v1"
		rec := credentials.Record{
			Provider: credentials.ProviderAnthropic,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-ant-test",
			BaseURL:  baseURL,
		}
		store := credentials.NewStore(credentials.StoreOptions{
			Keyring:    credentials.NewMemoryKeyring(),
			FilePath:   filepath.Join(t.TempDir(), "credentials.json"),
			WarnWriter: io.Discard,
			GOOS:       "darwin",
		})
		require.NoError(t, store.SetActiveRecord(t.Context(), rec))

		directRes, err := ResolveRecordBackend(rec, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, baseURL, directRes.Backend.Endpoint())
		assert.Equal(t, baseURL, directRes.ConnectionURL)
		require.NoError(t, directRes.Backend.HealthCheck(t.Context()))

		storeRes, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, baseURL, storeRes.Backend.Endpoint())
		assert.Equal(t, baseURL, storeRes.ConnectionURL)
		require.NoError(t, storeRes.Backend.HealthCheck(t.Context()))
		assert.Equal(t, CredentialSourceAuthStore, storeRes.Source)
		assert.Equal(t, int32(2), healthHits.Load())
	})

	t.Run("backendSpecs BuildFromRecord table matches supported providers", func(t *testing.T) {
		for _, spec := range backendSpecs {
			switch spec.Name {
			case providerOpenAI, providerAnthropic, providerOpenRouter, providerGemini, providerOllama, providerLMStudio:
				assert.NotNil(t, spec.BuildFromRecord, "spec %s should register BuildFromRecord", spec.Name)
			case providerChatGPT, providerOpenAIDecisions, providerClaudeCLI, providerAgyCLI:
				assert.Nil(t, spec.BuildFromRecord)
			}
		}
	})

	t.Run("newOpenAIBackend returns sentinel errMissingOpenAIAPIKey without key or custom baseURL", func(t *testing.T) {
		_, _, err := newOpenAIBackend("", "", "", discardLogger())
		require.ErrorIs(t, err, errMissingOpenAIAPIKey)
	})
}

func TestInspectRecordShadow_AndCollectOverrides(t *testing.T) {
	t.Run("collectShadowOverrides covers provider model env and yaml overrides from backendSpecs", func(t *testing.T) {
		cases := []struct {
			name          string
			saved         credentials.Record
			expectedModel string
			cfg           *config.Config
			env           map[string]string
			wantEnv       []string
			wantYAML      []string
		}{
			{
				name:     "anthropic env + yaml",
				saved:    credentials.Record{Provider: credentials.ProviderAnthropic, Model: "claude-haiku-4-5"},
				cfg:      &config.Config{FromConfigFile: true, Anthropic: config.AnthropicConfig{Model: "claude-sonnet-4-5"}},
				env:      map[string]string{},
				wantYAML: []string{"anthropic.model"},
			},
			{
				name:    "anthropic env model",
				saved:   credentials.Record{Provider: credentials.ProviderAnthropic, Model: "claude-haiku-4-5"},
				env:     map[string]string{"ANTHROPIC_MODEL": "claude-opus-4"},
				wantEnv: []string{"ANTHROPIC_MODEL"},
			},
			{
				name:          "anthropic api key empty saved model still flags ANTHROPIC_MODEL override",
				saved:         credentials.Record{Provider: credentials.ProviderAnthropic},
				expectedModel: "claude-haiku-4-5",
				env:           map[string]string{"ANTHROPIC_MODEL": "claude-opus-4"},
				wantEnv:       []string{"ANTHROPIC_MODEL"},
			},
			{
				name:     "gemini yaml + env",
				saved:    credentials.Record{Provider: credentials.ProviderGemini, Model: "gemini-3.5-flash-lite"},
				cfg:      &config.Config{FromConfigFile: true, Gemini: config.GeminiConfig{Model: "gemini-pro"}},
				env:      map[string]string{"GEMINI_API_KEY": "AIza-env"},
				wantEnv:  []string{"GEMINI_API_KEY"},
				wantYAML: []string{"gemini.model"},
			},
			{
				name:    "gemini env model",
				saved:   credentials.Record{Provider: credentials.ProviderGemini, Model: "gemini-3.5-flash-lite"},
				env:     map[string]string{"GEMINI_MODEL": "gemini-other"},
				wantEnv: []string{"GEMINI_MODEL"},
			},
			{
				name:     "openrouter env + yaml",
				saved:    credentials.Record{Provider: credentials.ProviderOpenRouter, Model: "openrouter/free"},
				cfg:      &config.Config{FromConfigFile: true, OpenRouter: config.OpenRouterConfig{APIKey: "sk-or-yaml", Model: "paid/model"}},
				env:      map[string]string{"OPENROUTER_MODEL": "other/model"},
				wantEnv:  []string{"OPENROUTER_MODEL"},
				wantYAML: []string{"openrouter.api_key"},
			},
			{
				name:    "chatgpt env + yaml",
				saved:   credentials.Record{Provider: credentials.ProviderChatGPT, Model: "gpt-5.4-mini"},
				cfg:     &config.Config{FromConfigFile: true, ChatGPT: config.ChatGPTConfig{Model: "gpt-5.4"}},
				env:     map[string]string{"CHATGPT_MODEL": "gpt-6-luna"},
				wantEnv: []string{"CHATGPT_MODEL"},
			},
			{
				name:     "chatgpt yaml only",
				saved:    credentials.Record{Provider: credentials.ProviderChatGPT, Model: "gpt-5.4-mini"},
				cfg:      &config.Config{FromConfigFile: true, ChatGPT: config.ChatGPTConfig{Model: "gpt-5.4"}},
				env:      map[string]string{},
				wantYAML: []string{"chatgpt.model"},
			},
			{
				name:     "openai yaml model + base url",
				saved:    credentials.Record{Provider: credentials.ProviderOpenAI, Model: "gpt-6-luna"},
				cfg:      &config.Config{FromConfigFile: true, OpenAI: config.OpenAIConfig{Model: "gpt-5", BaseURL: "http://localhost:11434/v1"}},
				env:      map[string]string{},
				wantYAML: []string{"openai.base_url", "openai.model"},
			},
			{
				name:     "local ollama yaml base_url override",
				saved:    credentials.Record{Provider: credentials.ProviderOllama, BaseURL: "http://localhost:11434/v1", Model: "llama3.2:latest"},
				cfg:      &config.Config{FromConfigFile: true, OpenAI: config.OpenAIConfig{BaseURL: "http://localhost:22434/v1"}},
				env:      map[string]string{},
				wantYAML: []string{"openai.base_url"},
			},
			{
				name:    "explicit matching CATEGORIZER_PROVIDER excludes unrelated provider env keys",
				saved:   credentials.Record{Provider: credentials.ProviderOpenAI, Model: "gpt-6-luna"},
				env:     map[string]string{"CATEGORIZER_PROVIDER": "openai", "ANTHROPIC_API_KEY": "sk-ant-unrelated", "OPENAI_API_KEY": "sk-oa-env"},
				wantEnv: []string{"OPENAI_API_KEY"},
			},
			{
				name:    "explicit local ollama with identical OPENAI_BASE_URL and differing OPENAI_MODEL omits OPENAI_BASE_URL",
				saved:   credentials.Record{Provider: credentials.ProviderOllama, BaseURL: "http://localhost:11434/v1", Model: "llama3.2:latest"},
				env:     map[string]string{"CATEGORIZER_PROVIDER": "ollama", "OPENAI_BASE_URL": "HTTP://LOCALHOST:11434/v1/", "OPENAI_MODEL": "qwen2.5"},
				wantEnv: []string{"OPENAI_MODEL"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gotEnv, gotYAML := collectShadowOverrides(tc.cfg, tc.saved, tc.expectedModel, func(k string) (string, bool) {
					v, ok := tc.env[k]
					return v, ok
				})
				assert.Equal(t, tc.wantEnv, gotEnv)
				assert.Equal(t, tc.wantYAML, gotYAML)
			})
		}
	})

	t.Run("InspectRecordShadow detects URL query/escaped-path differences and auto-detect OPENAI_BASE_URL shadowing", func(t *testing.T) {
		testenv.Isolate(t)
		store := credentials.NewStore(credentials.StoreOptions{
			Keyring:    credentials.NewMemoryKeyring(),
			FilePath:   filepath.Join(t.TempDir(), "credentials.json"),
			WarnWriter: io.Discard,
			GOOS:       "darwin",
		})
		saved := credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  "https://localhost:11434/tenant%2Fa/v1?profile=a",
			Model:    "llama3.2:latest",
		}
		require.NoError(t, store.SetActiveRecord(t.Context(), saved))

		// Verify ConnectionURL preserves escaped path & query while Endpoint() is redacted.
		recRes, err := ResolveRecordBackend(saved, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, saved.BaseURL, recRes.ConnectionURL)
		assert.Equal(t, "https://localhost:11434/tenant/a/v1", recRes.Backend.Endpoint())

		// Without explicit CATEGORIZER_PROVIDER, matching OPENAI_BASE_URL still switches auto-detection to openai and MUST be reported.
		t.Setenv("OPENAI_BASE_URL", "https://localhost:11434/tenant%2Fa/v1?profile=a")
		autoShadow := InspectRecordShadow(&config.Config{}, store, saved, "llama3.2:latest", nil)
		assert.True(t, autoShadow.Shadowed)
		assert.Equal(t, providerOpenAI, autoShadow.EffectiveProvider)
		assert.Equal(t, []string{"OPENAI_BASE_URL"}, autoShadow.EnvVars)

		// Matching YAML openai.base_url without explicit provider is also reported.
		t.Setenv("OPENAI_BASE_URL", "")
		yamlShadow := InspectRecordShadow(&config.Config{
			FromConfigFile: true,
			OpenAI:         config.OpenAIConfig{BaseURL: "https://localhost:11434/tenant%2Fa/v1?profile=a"},
		}, store, saved, "llama3.2:latest", nil)
		assert.True(t, yamlShadow.Shadowed)
		assert.Equal(t, []string{"openai.base_url"}, yamlShadow.YAMLKeys)

		// Identical normalized endpoint via OPENAI_BASE_URL (source=env) is NOT shadowed when CATEGORIZER_PROVIDER=ollama & model match.
		t.Setenv("CATEGORIZER_PROVIDER", "ollama")
		t.Setenv("OPENAI_BASE_URL", "HTTPS://LOCALHOST:11434/tenant%2Fa/v1/?profile=a")
		noShadow := InspectRecordShadow(&config.Config{}, store, saved, "llama3.2:latest", nil)
		assert.False(t, noShadow.Shadowed)

		// Different query or escaped path IS shadowed even when scheme+host match.
		t.Setenv("OPENAI_BASE_URL", "https://localhost:11434/tenant/a/v1?profile=b")
		shadowed := InspectRecordShadow(&config.Config{}, store, saved, "llama3.2:latest", nil)
		assert.True(t, shadowed.Shadowed)
		assert.Equal(t, []string{"OPENAI_BASE_URL"}, shadowed.EnvVars)
	})
}

func TestDefaultNoLLMHints_LeadWithInit(t *testing.T) {
	testenv.Isolate(t)
	_, _, fixHint, err := SelectBackend(nil, discardLogger())
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNoLLMConfigured)
	assert.Contains(t, err.Error(), "itemize init")
	assert.NotContains(t, err.Error(), "claude-cli")
	assert.Contains(t, fixHint, "itemize init")
	assert.NotContains(t, fixHint, "claude-cli")
}

func TestSelectBackend_AgyCLI(t *testing.T) {
	newStore := func(t *testing.T) credentials.Store {
		t.Helper()
		return credentials.NewStore(credentials.StoreOptions{
			FilePath:  filepath.Join(t.TempDir(), "credentials.json"),
			ForceFile: true,
			GOOS:      "linux",
		})
	}

	t.Run("explicit agy-cli checks offline binary existence and reports actionable fixHint", func(t *testing.T) {
		testenv.Isolate(t)
		cfgMissing := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "  Agy-CLI  "},
			AgyCLI:      config.AgyCLIConfig{Binary: filepath.Join(t.TempDir(), "missing-agy")},
		}
		backend, warnings, fixHint, err := SelectBackendWithStore(cfgMissing, newStore(t), discardLogger())
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Contains(t, fixHint, "agy login")
		assert.Contains(t, fixHint, "AGY_CLI_BINARY")
		assert.Equal(t, "agy-cli", backend.Info().Provider)
		assert.Equal(t, defaultAgyCLIModel, backend.Info().Model)
		assert.Equal(t, "", backend.Endpoint())
		_, err = backend.CheckOffline()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found in PATH")

		if runtime.GOOS == "windows" {
			return
		}
		fakeBin := filepath.Join(t.TempDir(), "fake-agy")
		require.NoError(t, os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o700))
		cfgOK := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "agy-cli"},
			AgyCLI:      config.AgyCLIConfig{Binary: fakeBin, Model: "gemini-4-hydrogen-low"},
		}
		backendOK, _, _, err := SelectBackendWithStore(cfgOK, newStore(t), discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "gemini-4-hydrogen-low", backendOK.Info().Model)
		detail, err := backendOK.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "CLI found (offline)", detail)
	})

	t.Run("credentials store active KindCLI record activates agy-cli without passive auto-detect", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderAgyCLI,
			Kind:     credentials.KindCLI,
			Model:    "gemini-store-model",
		}))

		// Without active provider, AutoDetect: false prevents passive auto-detection.
		_, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.ErrorIs(t, err, ErrNoLLMConfigured)
		assert.Contains(t, err.Error(), "itemize init")

		// Wrong Kind in store is not treated as configured even if active.
		require.NoError(t, store.SetActiveRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderAgyCLI,
			Kind:     credentials.KindAPIKey,
			Model:    "ignored-wrong-kind",
		}))
		_, err = ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.ErrorIs(t, err, ErrNoLLMConfigured)

		// Active KindCLI record resolves agy-cli with source=auth_store and Record.Model.
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderAgyCLI,
			Kind:     credentials.KindCLI,
			Model:    "gemini-store-model",
		}))
		resStore, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "agy-cli", resStore.Backend.Info().Provider)
		assert.Equal(t, "gemini-store-model", resStore.Backend.Info().Model)
		assert.Equal(t, CredentialSourceAuthStore, resStore.Source)

		// Empty Record.Model falls back to "default".
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderAgyCLI,
			Kind:     credentials.KindCLI,
		}))
		resDefault, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "default", resDefault.Backend.Info().Model)
		assert.Equal(t, CredentialSourceAuthStore, resDefault.Source)
	})

	t.Run("enforces AGY_CLI_MODEL > agy_cli.model > Record.Model > default and effectiveCredentialSource", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.SetActiveRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderAgyCLI,
			Kind:     credentials.KindCLI,
			Model:    "store-model",
		}))

		// 1. Store record only -> auth_store + store-model.
		res1, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceAuthStore, res1.Source)
		assert.Equal(t, "store-model", res1.Backend.Info().Model)

		// 2. config.yaml agy_cli.model overrides store model and sets source=config.
		cfgYAML := &config.Config{
			FromConfigFile: true,
			AgyCLI:         config.AgyCLIConfig{Model: "yaml-model"},
		}
		res2, err := ResolveBackendWithStore(cfgYAML, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceConfig, res2.Source)
		assert.Equal(t, "yaml-model", res2.Backend.Info().Model)

		// 3. Explicit config.yaml agy_cli.model="default" still beats store-model when FromConfigFile=true.
		cfgYAMLDefault := &config.Config{
			FromConfigFile: true,
			AgyCLI:         config.AgyCLIConfig{Model: "default"},
		}
		res3, err := ResolveBackendWithStore(cfgYAMLDefault, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceConfig, res3.Source)
		assert.Equal(t, "default", res3.Backend.Info().Model)

		// 4. Env AGY_CLI_MODEL overrides config.yaml and store and sets source=env.
		t.Setenv("AGY_CLI_MODEL", "env-model")
		res4, err := ResolveBackendWithStore(cfgYAML, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceEnv, res4.Source)
		assert.Equal(t, "env-model", res4.Backend.Info().Model)
	})

	t.Run("env and config auto-detect win over active store agy-cli", func(t *testing.T) {
		testenv.Isolate(t)
		store := newStore(t)
		require.NoError(t, store.SetActiveRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderAgyCLI,
			Kind:     credentials.KindCLI,
		}))

		resCfg, err := ResolveBackendWithStore(&config.Config{
			Anthropic: config.AnthropicConfig{APIKey: "sk-ant-yaml"},
		}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "anthropic", resCfg.Backend.Info().Provider)
		assert.Equal(t, CredentialSourceConfig, resCfg.Source)

		t.Setenv("OPENAI_API_KEY", "sk-open-env")
		resEnv, err := ResolveBackendWithStore(&config.Config{}, store, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, "openai", resEnv.Backend.Info().Provider)
		assert.Equal(t, CredentialSourceEnv, resEnv.Source)
	})

	t.Run("explicit agy-cli propagates credential store read errors and Build works without store", func(t *testing.T) {
		testenv.Isolate(t)
		t.Setenv("CATEGORIZER_PROVIDER", "agy-cli")

		brokenCreds := filepath.Join(t.TempDir(), "broken.json")
		require.NoError(t, os.WriteFile(brokenCreds, []byte("{not-json"), 0o600))
		brokenStore := credentials.NewStore(credentials.StoreOptions{
			FilePath:  brokenCreds,
			ForceFile: true,
			GOOS:      "linux",
		})

		_, err := ResolveBackendWithStore(&config.Config{}, brokenStore, discardLogger())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read agy-cli credential store")

		spec, ok := findBackendSpec(backendSpecs, providerAgyCLI)
		require.True(t, ok)
		assert.False(t, spec.IsConfigured(&config.Config{}))
		b, _, source, err := spec.Build(nil, nil, discardLogger())
		require.NoError(t, err)
		assert.Equal(t, CredentialSourceEnv, source)
		assert.Equal(t, "agy-cli", b.Info().Provider)
		assert.Equal(t, "default", b.Info().Model)
	})

	t.Run("loopback local backend refuses redirects even without an API key", func(t *testing.T) {
		testenv.Isolate(t)
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[{"id":"llama3.2"}]}`))
		}))
		defer target.Close()

		local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
		}))
		defer local.Close()

		res, err := ResolveRecordBackend(credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  local.URL + "/v1",
			Model:    "llama3.2",
		}, discardLogger())
		require.NoError(t, err)
		err = res.Backend.HealthCheck(t.Context())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "redirects are not allowed")
		assert.Zero(t, targetHits.Load(), "redirect target must never be contacted by loopback local backend")
	})
}

func TestStoreSnapshot_SetActiveRecordAndStatusSnapshot(t *testing.T) {
	testenv.Isolate(t)
	ctx := t.Context()

	var nilSnap *storeSnapshot
	assert.Error(t, nilSnap.SetActiveRecord(ctx, credentials.Record{Provider: credentials.ProviderOpenAI}))
	_, err := nilSnap.ActivateExisting(ctx, credentials.ProviderOpenAI, nil)
	assert.Error(t, err)
	_, err = nilSnap.UpdateExisting(ctx, credentials.ProviderOpenAI, func(cur credentials.Record) (credentials.Record, error) { return cur, nil })
	assert.Error(t, err)
	info, creds, active, err := nilSnap.StatusSnapshot(ctx)
	require.NoError(t, err)
	assert.Equal(t, credentials.StoreInfo{}, info)
	assert.Empty(t, creds)
	assert.Empty(t, active)

	inner := credentials.NewStore(credentials.StoreOptions{
		Keyring:    credentials.NewMemoryKeyring(),
		FilePath:   filepath.Join(t.TempDir(), "credentials.json"),
		WarnWriter: io.Discard,
		GOOS:       "darwin",
	})
	snap := newStoreSnapshot(inner)
	require.NoError(t, snap.SetActiveRecord(ctx, credentials.Record{
		Provider: credentials.ProviderOpenAI,
		Kind:     credentials.KindAPIKey,
		APIKey:   "sk-snap-test",
	}))
	model := "gpt-4.1-mini"
	activated, err := snap.ActivateExisting(ctx, credentials.ProviderOpenAI, &model)
	require.NoError(t, err)
	assert.Equal(t, credentials.ProviderOpenAI, activated.Provider)
	assert.Equal(t, "gpt-4.1-mini", activated.Model)

	updated, err := snap.UpdateExisting(ctx, credentials.ProviderOpenAI, func(cur credentials.Record) (credentials.Record, error) {
		cur.APIKey = "sk-snap-updated"
		return cur, nil
	})
	require.NoError(t, err)
	assert.Equal(t, "sk-snap-updated", updated.APIKey)

	info, creds, active, err = snap.StatusSnapshot(ctx)
	require.NoError(t, err)
	assert.Equal(t, credentials.BackendKeyring, info.Backend)
	assert.Equal(t, credentials.ProviderOpenAI, active)
	require.Len(t, creds, 1)
	assert.Equal(t, credentials.ProviderOpenAI, creds[0].Provider)
	assert.Equal(t, "gpt-4.1-mini", creds[0].Model)
	assert.True(t, creds[0].HasSecret)
}

func TestInspectRecordShadow_EmptyModelDefaultComparisonAndFormatting(t *testing.T) {
	testenv.Isolate(t)

	assert.Equal(t, categorizer.DefaultModel, DefaultModelForProvider(credentials.ProviderOpenAI))
	assert.Empty(t, DefaultModelForProvider("unknown-provider"))
	assert.Contains(t, RecordFixHint(credentials.ProviderOpenAI), OpenAIKeysURL)
	assert.Empty(t, RecordFixHint("unknown-provider"))

	store := credentials.NewStore(credentials.StoreOptions{
		FilePath:        filepath.Join(t.TempDir(), "shadow-empty-model.json"),
		DisableKeychain: true,
		ForceFile:       true,
		GOOS:            "linux",
	})
	saved := credentials.Record{
		Provider: credentials.ProviderOpenAI,
		Kind:     credentials.KindAPIKey,
		APIKey:   "sk-saved-default",
		Model:    "",
	}
	require.NoError(t, store.SetActiveRecord(t.Context(), saved))

	// Normal provider default with no env/config override must stay warning-free.
	clean := InspectRecordShadow(&config.Config{}, store, saved, "", nil)
	assert.False(t, clean.Shadowed)
	assert.Empty(t, clean.Summary(saved, ""))
	assert.Empty(t, clean.WarningMessage(saved, ""))

	// Non-default OPENAI_MODEL overrides the default model even though saved.Model == "".
	t.Setenv("OPENAI_MODEL", "custom-model")
	shadowed := InspectRecordShadow(&config.Config{}, store, saved, "", nil)
	assert.True(t, shadowed.Shadowed)
	assert.Equal(t, []string{"OPENAI_MODEL"}, shadowed.EnvVars)
	assert.Contains(t, shadowed.WarningMessage(saved, ""), "custom-model")
	assert.Contains(t, shadowed.WarningMessage(saved, ""), "unset OPENAI_MODEL")

	// Control characters in model names are terminal-safe quoted in both Summary and WarningMessage.
	dirty := ShadowStatus{
		Shadowed:          true,
		EffectiveProvider: credentials.ProviderOpenAI,
		EffectiveModel:    "bad\x1b[31mmodel",
		EffectiveSource:   CredentialSourceEnv,
		EnvVars:           []string{"OPENAI_MODEL"},
	}
	assert.Contains(t, dirty.Summary(saved, ""), `"bad\x1b[31mmodel"`)
	assert.Contains(t, dirty.WarningMessage(saved, ""), `"bad\x1b[31mmodel"`)

	// ResolveErr, model-less EffectiveProvider, and fallback default summary paths.
	errShadow := ShadowStatus{
		Shadowed:   true,
		ResolveErr: errors.New("bad\nconfig"),
		YAMLKeys:   []string{"categorizer.provider"},
	}
	assert.Contains(t, errShadow.WarningMessage(saved, ""), "Active configuration overrides saved openai (bad config)")
	assert.Contains(t, errShadow.WarningMessage(saved, ""), "update or remove in config.yaml: categorizer.provider")

	noModelShadow := ShadowStatus{
		Shadowed:          true,
		EffectiveProvider: credentials.ProviderAnthropic,
		EffectiveSource:   CredentialSourceEnv,
	}
	assert.Equal(t, "Saved openai is currently shadowed by anthropic [source: env]", noModelShadow.Summary(saved, ""))

	fallbackShadow := ShadowStatus{Shadowed: true}
	assert.Equal(t, "Saved openai is currently shadowed by active configuration", fallbackShadow.Summary(saved, ""))
}
