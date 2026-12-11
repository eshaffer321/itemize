package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/clients/localprobe"
	authsvc "github.com/eshaffer321/itemize/internal/application/auth"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/term"
)

func newTestInitStoreAndService(t *testing.T) (credentials.Store, *authsvc.Service) {
	t.Helper()
	clearCLIAuthLLMEnv(t)
	t.Setenv("MONARCH_COOKIE", "")
	store := credentials.NewStore(credentials.StoreOptions{
		Keyring:  credentials.NewMemoryKeyring(),
		FilePath: filepath.Join(t.TempDir(), "credentials.json"),
		GOOS:     "darwin",
	})
	svc := authsvc.NewService(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return store, svc
}

func makeInitDeps(
	t *testing.T,
	store credentials.Store,
	svc *authsvc.Service,
	input string,
	secrets []string,
) (InitDeps, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var out, errOut bytes.Buffer
	secretIdx := 0
	deps := InitDeps{
		In:     strings.NewReader(input),
		Out:    &out,
		ErrOut: &errOut,
		IsTerminal: func(io.Reader) bool {
			return true
		},
		ReadSecret: func(prompt string) (string, error) {
			_, _ = io.WriteString(&out, prompt)
			if secretIdx >= len(secrets) {
				return "", io.EOF
			}
			val := secrets[secretIdx]
			secretIdx++
			return val, nil
		},
		LookupEnv: func(string) (string, bool) {
			return "", false
		},
		Config:      &config.Config{},
		Store:       store,
		AuthService: svc,
		ProbeLocal: func(context.Context) []localprobe.Server {
			return nil
		},
		OpenBrowser: func(context.Context, string) error {
			return nil
		},
		CheckLLMRecord: func(_ context.Context, rec credentials.Record) (doctor.LLMStatus, error) {
			return doctor.LLMStatus{Provider: rec.Provider, Model: rec.Model}, nil
		},
		DiscoverTargets: func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{}, nil
		},
	}
	return deps, &out, &errOut
}

func TestParseInitFlags(t *testing.T) {
	var errOut bytes.Buffer
	flags, err := ParseInitFlags([]string{"-no-browser"}, &errOut)
	require.NoError(t, err)
	assert.True(t, flags.NoBrowser)

	_, err = ParseInitFlags([]string{"-h"}, &errOut)
	assert.ErrorIs(t, err, flag.ErrHelp)
	assert.Contains(t, errOut.String(), "itemize init [-no-browser]")

	_, err = ParseInitFlags([]string{"extra"}, &errOut)
	require.Error(t, err)
	assert.True(t, isUsageError(err))

	_, err = ParseInitFlags([]string{"-unknown"}, &errOut)
	require.Error(t, err)
}

func TestRunInitCommand_GuardsAndCancellation(t *testing.T) {
	t.Run("non-TTY returns error without touching store", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		deps, _, _ := makeInitDeps(t, store, svc, "", nil)
		deps.IsTerminal = func(io.Reader) bool { return false }

		res, err := RunInitCommand(t.Context(), deps, nil, nil)
		require.Error(t, err)
		assert.Equal(t, InitOutcomeFailed, res.Outcome)
		assert.Contains(t, err.Error(), initNotTerminalMsg)
		active, aErr := store.GetActive(t.Context())
		require.NoError(t, aErr)
		assert.Empty(t, active)
	})

	t.Run("quit, EOF, and ctx.Canceled exit cleanly with zero store mutation", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			input  string
			cancel bool
		}{
			{name: "quit on menu", input: "q\n"},
			{name: "EOF on menu", input: ""},
			{name: "canceled ctx", input: "1\n", cancel: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store, svc := newTestInitStoreAndService(t)
				require.NoError(t, svc.SaveActiveRecord(t.Context(), credentials.Record{
					Provider: credentials.ProviderOpenAI,
					Kind:     credentials.KindAPIKey,
					APIKey:   "sk-existing",
				}))
				deps, out, _ := makeInitDeps(t, store, svc, tc.input, nil)
				ctx, cancel := context.WithCancel(t.Context())
				if tc.cancel {
					cancel()
				} else {
					defer cancel()
				}

				res, err := RunInitCommand(ctx, deps, nil, nil)
				require.NoError(t, err)
				assert.Equal(t, InitOutcomeCanceled, res.Outcome)
				if !tc.cancel {
					assert.Contains(t, out.String(), "Current: openai (gpt-6-luna) [source: auth_store]")
					assert.Contains(t, out.String(), "Setup canceled; no credentials changed.")
				}
				active, aErr := store.GetActive(t.Context())
				require.NoError(t, aErr)
				assert.Equal(t, credentials.ProviderOpenAI, active)
			})
		}
	})
}

func TestRunInitCommand_LocalFlows(t *testing.T) {
	t.Run("auto-promoted single local server with multiple models uses recommended on Enter", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		deps, out, _ := makeInitDeps(t, store, svc, "9\n1\n\n", nil)
		deps.ProbeLocal = func(context.Context) []localprobe.Server {
			return []localprobe.Server{
				{
					Kind:              localprobe.KindOllama,
					Name:              "Ollama",
					BaseURL:           localprobe.DefaultOllamaBaseURL,
					Models:            []string{"nomic-embed-text", "llama3.2:latest", "qwen2.5:7b"},
					RecommendedModel:  "llama3.2:latest",
					CapabilitiesKnown: true,
					Reachable:         true,
				},
			}
		}

		res, err := RunInitCommand(t.Context(), deps, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeConfigured, res.Outcome)
		assert.Equal(t, credentials.ProviderOllama, res.Provider)
		assert.Contains(t, out.String(), "1. Local model (Ollama: llama3.2:latest)")

		active, err := store.GetActive(t.Context())
		require.NoError(t, err)
		assert.Equal(t, credentials.ProviderOllama, active)
		rec, err := store.Get(t.Context(), credentials.ProviderOllama)
		require.NoError(t, err)
		assert.Equal(t, "llama3.2:latest", rec.Model)
	})

	t.Run("two reachable local servers prompt server selection and numbered model choice", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		deps, out, _ := makeInitDeps(t, store, svc, "1\n2\n2\n", nil)
		deps.ProbeLocal = func(context.Context) []localprobe.Server {
			return []localprobe.Server{
				{
					Kind:             localprobe.KindOllama,
					Name:             "Ollama",
					BaseURL:          localprobe.DefaultOllamaBaseURL,
					Models:           []string{"llama3.2"},
					RecommendedModel: "llama3.2",
					Reachable:        true,
				},
				{
					Kind:             localprobe.KindLMStudio,
					Name:             "LM Studio",
					BaseURL:          localprobe.DefaultLMStudioBaseURL,
					Models:           []string{"qwen2.5", "mistral-7b"},
					RecommendedModel: "qwen2.5",
					Reachable:        true,
				},
			}
		}

		res, err := RunInitCommand(t.Context(), deps, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, credentials.ProviderLMStudio, res.Provider)
		assert.Contains(t, out.String(), "Select local server:")
		rec, err := store.Get(t.Context(), credentials.ProviderLMStudio)
		require.NoError(t, err)
		assert.Equal(t, "mistral-7b", rec.Model)
	})

	t.Run("embedding-only Ollama server is NOT auto-promoted or preselected", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		deps, out, _ := makeInitDeps(t, store, svc, "4\nq\n", nil)
		deps.ProbeLocal = func(context.Context) []localprobe.Server {
			return []localprobe.Server{
				{
					Kind:              localprobe.KindOllama,
					Name:              "Ollama",
					BaseURL:           localprobe.DefaultOllamaBaseURL,
					Models:            []string{"nomic-embed-text:latest"},
					RecommendedModel:  "",
					CapabilitiesKnown: true,
					Reachable:         true,
				},
			}
		}

		res, err := RunInitCommand(t.Context(), deps, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeCanceled, res.Outcome)
		text := out.String()
		assert.Contains(t, text, "1. Sign in with ChatGPT")
		assert.Contains(t, text, "4. Local model (Ollama / LM Studio)")
		assert.NotContains(t, text, "nomic-embed-text")
		assert.Contains(t, text, "ollama pull llama3.2")
	})

	t.Run("non-promoted local flow re-checks and manual entry validates loopback and retries", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		probeCount := 0
		checkCount := 0
		// Choose 4 (Local) -> r (re-check, still unreachable) -> m (manual) ->
		// bad URL (non-loopback) -> http://127.0.0.1:1234/v1 -> model qwen2.5 ->
		// check fails -> r (retry) -> Enter (default URL) -> model llama3.2 -> pass!
		input := "4\nr\nm\nhttp://remote.example.com/v1\nhttp://127.0.0.1:1234/v1\nqwen2.5\nr\n\nllama3.2\n"
		deps, out, _ := makeInitDeps(t, store, svc, input, nil)
		deps.ProbeLocal = func(context.Context) []localprobe.Server {
			probeCount++
			return nil
		}
		deps.CheckLLMRecord = func(_ context.Context, rec credentials.Record) (doctor.LLMStatus, error) {
			checkCount++
			if checkCount == 1 {
				assert.Equal(t, credentials.ProviderLMStudio, rec.Provider)
				return doctor.LLMStatus{FixHint: "load model"}, errors.New("connection refused")
			}
			return doctor.LLMStatus{Provider: rec.Provider, Model: rec.Model}, nil
		}

		res, err := RunInitCommand(t.Context(), deps, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeConfigured, res.Outcome)
		assert.Equal(t, credentials.ProviderOllama, res.Provider)
		assert.Equal(t, 2, probeCount)
		assert.Contains(t, out.String(), "must be localhost or a loopback IP")
		rec, err := store.Get(t.Context(), credentials.ProviderOllama)
		require.NoError(t, err)
		assert.Equal(t, "llama3.2", rec.Model)
	})

	t.Run("local verification failure back and quit leave store unchanged", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		deps, _, _ := makeInitDeps(t, store, svc, "1\n\nb\nq\n", nil)
		deps.ProbeLocal = func(context.Context) []localprobe.Server {
			return []localprobe.Server{{
				Kind: localprobe.KindOllama, Name: "Ollama",
				BaseURL: localprobe.DefaultOllamaBaseURL, Models: []string{"llama3.2"},
				RecommendedModel: "llama3.2", Reachable: true,
			}}
		}
		deps.CheckLLMRecord = func(context.Context, credentials.Record) (doctor.LLMStatus, error) {
			return doctor.LLMStatus{}, errors.New("boom")
		}

		res, err := RunInitCommand(t.Context(), deps, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeCanceled, res.Outcome)
		_, gErr := store.Get(t.Context(), credentials.ProviderOllama)
		assert.ErrorIs(t, gErr, credentials.ErrNotFound)
	})
}

func TestRunInitCommand_OAuthFlows(t *testing.T) {
	t.Run("ChatGPT and OpenRouter OAuth delegate to AuthService without duplicate CheckLLMRecord", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			provider  string
			choice    string
			noBrowser bool
		}{
			{name: "chatgpt", provider: credentials.ProviderChatGPT, choice: "1\n", noBrowser: true},
			{name: "openrouter", provider: credentials.ProviderOpenRouter, choice: "2\n", noBrowser: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store, svc := newTestInitStoreAndService(t)
				svc.RegisterProvider(&fakeCLIAuthProvider{name: tc.provider})

				var browserCalls int
				var checkCalls int
				deps, out, _ := makeInitDeps(t, store, svc, tc.choice, nil)
				deps.OpenBrowser = func(context.Context, string) error {
					browserCalls++
					return nil
				}
				deps.CheckLLMRecord = func(context.Context, credentials.Record) (doctor.LLMStatus, error) {
					checkCalls++
					return doctor.LLMStatus{}, nil
				}

				var args []string
				if tc.noBrowser {
					args = []string{"-no-browser"}
				}
				res, err := RunInitCommand(t.Context(), deps, nil, args)
				require.NoError(t, err)
				assert.Equal(t, InitOutcomeConfigured, res.Outcome)
				assert.Equal(t, tc.provider, res.Provider)
				assert.Zero(t, checkCalls, "OAuth path must not make a duplicate CheckLLM round-trip")
				assert.Contains(t, out.String(), "https://auth.example.com/login")
				if tc.noBrowser {
					assert.Zero(t, browserCalls)
				} else {
					assert.Equal(t, 1, browserCalls)
				}
			})
		}
	})

	t.Run("OAuth failure offers retry, back, and quit without mutating store", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		attempts := 0
		svc.RegisterProvider(&failingCLIAuthProvider{
			name: credentials.ProviderChatGPT,
			waitFn: func(context.Context) (credentials.Record, error) {
				attempts++
				if attempts == 1 {
					return credentials.Record{}, errors.New("oauth denied")
				}
				return credentials.Record{
					Provider:    credentials.ProviderChatGPT,
					Kind:        credentials.KindOAuthPKCE,
					AccessToken: "tok-ok",
				}, nil
			},
		})

		deps, out, _ := makeInitDeps(t, store, svc, "1\nr\n", nil)
		res, err := RunInitCommand(t.Context(), deps, nil, []string{"-no-browser"})
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeConfigured, res.Outcome)
		assert.Equal(t, 2, attempts)
		assert.Contains(t, out.String(), "Sign-in failed: oauth denied")
	})
}

type failingCLIAuthProvider struct {
	name   string
	waitFn func(context.Context) (credentials.Record, error)
}

func (f *failingCLIAuthProvider) Name() string        { return f.name }
func (f *failingCLIAuthProvider) DisplayName() string { return f.name }
func (f *failingCLIAuthProvider) StartLogin(context.Context, authsvc.LoginOptions) (*authsvc.PendingFlow, error) {
	return &authsvc.PendingFlow{
		Provider: f.name,
		AuthURL:  "https://auth.example.com/retry",
		Wait:     f.waitFn,
		Cancel:   func() {},
	}, nil
}
func (f *failingCLIAuthProvider) Validate(context.Context, *credentials.Record) error { return nil }

func TestRunInitCommand_APIKeyFlows(t *testing.T) {
	t.Run("Anthropic, OpenAI, and Gemini paths, disclosure gating, whitespace trim, and secret hygiene", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			provider       string
			subChoice      string
			browserAns     string
			secret         string
			wantURL        string
			wantDisclosure bool
			wantBrowser    bool
		}{
			{
				name:        "anthropic",
				provider:    credentials.ProviderAnthropic,
				subChoice:   "1",
				browserAns:  "y",
				secret:      "  sk-ant-secret-123  ",
				wantURL:     clients.AnthropicKeysURL,
				wantBrowser: true,
			},
			{
				name:       "openai",
				provider:   credentials.ProviderOpenAI,
				subChoice:  "2",
				browserAns: "",
				secret:     "sk-openai-secret-456",
				wantURL:    clients.OpenAIKeysURL,
			},
			{
				name:           "gemini",
				provider:       credentials.ProviderGemini,
				subChoice:      "3",
				browserAns:     "n",
				secret:         "AIza-gemini-secret-789",
				wantURL:        clients.GeminiKeysURL,
				wantDisclosure: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store, svc := newTestInitStoreAndService(t)
				input := "3\n" + tc.subChoice + "\n" + tc.browserAns + "\n"
				deps, out, errOut := makeInitDeps(t, store, svc, input, []string{tc.secret})
				var openedURL string
				deps.OpenBrowser = func(_ context.Context, u string) error {
					openedURL = u
					return nil
				}

				res, err := RunInitCommand(t.Context(), deps, nil, nil)
				require.NoError(t, err)
				assert.Equal(t, InitOutcomeConfigured, res.Outcome)
				assert.Equal(t, tc.provider, res.Provider)
				assert.Contains(t, out.String(), tc.wantURL)
				if tc.wantDisclosure {
					assert.Contains(t, out.String(), "Google AI Studio's free tier")
				} else {
					assert.NotContains(t, out.String(), "Google AI Studio's free tier")
				}
				if tc.wantBrowser {
					assert.Equal(t, tc.wantURL, openedURL)
				} else {
					assert.Empty(t, openedURL)
				}
				trimmed := strings.TrimSpace(tc.secret)
				assert.NotContains(t, out.String(), trimmed)
				assert.NotContains(t, errOut.String(), trimmed)

				rec, err := store.Get(t.Context(), tc.provider)
				require.NoError(t, err)
				assert.Equal(t, trimmed, rec.APIKey)
			})
		}
	})

	t.Run("exported OPENAI_API_KEY does not pass invalid Gemini key and cancel leaves store untouched", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		t.Setenv("OPENAI_API_KEY", "sk-valid-exported-openai-key")

		var seenAuth atomic.Value
		gemSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenAuth.Store(r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"API key not valid"}}`)
		}))
		defer gemSrv.Close()

		// Choose 3 (API key) -> 3 (Gemini) -> blank secret (rejected) -> r (retry) ->
		// bad secret (fails checkLLMRecord) -> q (quit).
		deps, out, _ := makeInitDeps(t, store, svc, "3\n3\nr\nq\n", []string{"   ", "AIza-invalid-key"})
		deps.CheckLLMRecord = func(ctx context.Context, rec credentials.Record) (doctor.LLMStatus, error) {
			rec.BaseURL = gemSrv.URL + "/v1beta/openai"
			return checkLLMRecord(ctx, rec, nil, localprobe.Options{})
		}

		res, err := RunInitCommand(t.Context(), deps, nil, []string{"-no-browser"})
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeCanceled, res.Outcome)
		assert.Equal(t, "Bearer AIza-invalid-key", seenAuth.Load())
		assert.Contains(t, out.String(), "Verification failed:")
		assert.NotContains(t, out.String(), "AIza-invalid-key")
		_, gErr := store.Get(t.Context(), credentials.ProviderGemini)
		assert.ErrorIs(t, gErr, credentials.ErrNotFound)
	})
}

func TestRunInitCommand_ShadowWarningsAndNextSteps(t *testing.T) {
	t.Run("warns on multiple shadowing env vars and aliases in one unset command", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		t.Setenv("CATEGORIZER_PROVIDER", "openai")
		t.Setenv("OPENAI_APIKEY", "sk-alias-key")
		t.Setenv("CLAUDE_API_KEY", "sk-ant-alias")
		t.Setenv("OPENAI_BASE_URL", "https://custom.example.com/v1")

		deps, out, _ := makeInitDeps(t, store, svc, "3\n3\n", []string{"AIza-gem"})
		deps.LookupEnv = func(k string) (string, bool) {
			switch k {
			case "CATEGORIZER_PROVIDER":
				return "openai", true
			case "OPENAI_APIKEY":
				return "sk-alias-key", true
			case "CLAUDE_API_KEY":
				return "sk-ant-alias", true
			case "OPENAI_BASE_URL":
				return "https://custom.example.com/v1", true
			default:
				return "", false
			}
		}

		res, err := RunInitCommand(t.Context(), deps, nil, []string{"-no-browser"})
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeConfigured, res.Outcome)
		text := out.String()
		assert.Contains(t, text, "shadowed by openai")
		assert.Contains(t, text, "Run: unset CATEGORIZER_PROVIDER OPENAI_APIKEY CLAUDE_API_KEY OPENAI_BASE_URL")
		assert.NotContains(t, text, "config.yaml")
	})

	t.Run("warns on OPENAI_MODEL override over saved Ollama and config.yaml override", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		t.Setenv("OPENAI_MODEL", "other-model")

		deps, out, _ := makeInitDeps(t, store, svc, "1\n\n", nil)
		deps.Config = &config.Config{
			FromConfigFile: true,
			Categorizer:    config.CategorizerConfig{Provider: "anthropic"},
			Anthropic:      config.AnthropicConfig{APIKey: "sk-ant-cfg"},
			OpenAI:         config.OpenAIConfig{Model: categorizer.DefaultModel}, // must NOT warn for local
		}
		deps.LookupEnv = func(k string) (string, bool) {
			if k == "OPENAI_MODEL" {
				return "other-model", true
			}
			return "", false
		}
		deps.ProbeLocal = func(context.Context) []localprobe.Server {
			return []localprobe.Server{{
				Kind: localprobe.KindOllama, Name: "Ollama",
				BaseURL: localprobe.DefaultOllamaBaseURL, Models: []string{"llama3.2"},
				RecommendedModel: "llama3.2", Reachable: true,
			}}
		}

		res, err := RunInitCommand(t.Context(), deps, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeConfigured, res.Outcome)
		text := out.String()
		assert.Contains(t, text, "Run: unset OPENAI_MODEL")
		assert.Contains(t, text, "Update or remove in config.yaml: categorizer.provider, anthropic.api_key")
		assert.NotContains(t, text, "openai.model")
	})

	t.Run("zero false-positive warning when CATEGORIZER_PROVIDER matches or OPENAI_BASE_URL is default", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		t.Setenv("CATEGORIZER_PROVIDER", "anthropic")
		t.Setenv("OPENAI_BASE_URL", "https://api.openai.com/v1")

		deps, out, _ := makeInitDeps(t, store, svc, "3\n1\n", []string{"sk-ant-good"})
		deps.LookupEnv = func(k string) (string, bool) {
			switch k {
			case "CATEGORIZER_PROVIDER":
				return "anthropic", true
			case "OPENAI_BASE_URL":
				return "https://api.openai.com/v1", true
			default:
				return "", false
			}
		}

		res, err := RunInitCommand(t.Context(), deps, nil, []string{"-no-browser"})
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeConfigured, res.Outcome)
		assert.NotContains(t, out.String(), "shadowed")
		assert.NotContains(t, out.String(), "unset")
	})

	t.Run("all 4 next-step combinations and discovery error degradation", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			cookie   string
			hasCost  bool
			discErr  error
			wantText string
		}{
			{
				name:     "monarch and retailer ready",
				cookie:   "sessionid=a; csrftoken=b",
				hasCost:  true,
				wantText: "Next: run 'itemize sync -dry-run'",
			},
			{
				name:     "monarch missing, retailer ready",
				cookie:   "",
				hasCost:  true,
				wantText: "Next: export MONARCH_COOKIE (from app.monarch.com) and run 'itemize doctor'.",
			},
			{
				name:     "monarch ready, retailer missing",
				cookie:   "sessionid=a; csrftoken=b",
				hasCost:  false,
				wantText: "Next: connect a retailer",
			},
			{
				name:     "neither ready",
				cookie:   "",
				hasCost:  false,
				wantText: "Next: export MONARCH_COOKIE, connect a retailer",
			},
			{
				name:     "discovery error degrades gracefully",
				cookie:   "sessionid=a; csrftoken=b",
				discErr:  errors.New("disk error"),
				wantText: "Next: run 'itemize doctor' to verify setup.",
			},
			{
				name:     "monarch missing and discovery error avoids bogus retailer prompt",
				cookie:   "",
				discErr:  errors.New("disk error"),
				wantText: "Next: export MONARCH_COOKIE (from app.monarch.com) and run 'itemize doctor'.",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store, svc := newTestInitStoreAndService(t)
				deps, out, _ := makeInitDeps(t, store, svc, "3\n2\n", []string{"sk-oa-ok"})
				deps.Config = &config.Config{Monarch: config.MonarchConfig{Cookie: tc.cookie}}
				deps.DiscoverTargets = func(*config.Config) (targets.Discovery, error) {
					if tc.discErr != nil {
						return targets.Discovery{}, tc.discErr
					}
					return targets.Discovery{HasCostco: tc.hasCost}, nil
				}
				res, err := RunInitCommand(t.Context(), deps, nil, []string{"-no-browser"})
				require.NoError(t, err)
				assert.Equal(t, InitOutcomeConfigured, res.Outcome)
				assert.Contains(t, out.String(), tc.wantText)
			})
		}
	})
}

func TestRunInitCommand_AdditionalPathsAndHelpers(t *testing.T) {
	t.Run("RunInitWithConfig handles help, usage error, and non-TTY cleanly", func(t *testing.T) {
		clearCLIAuthLLMEnv(t)
		var out, errOut bytes.Buffer

		res, err := RunInitWithConfig(t.Context(), &config.Config{}, nil, []string{"-h"}, strings.NewReader(""), &out, &errOut)
		assert.ErrorIs(t, err, flag.ErrHelp)
		assert.Empty(t, res.Outcome)
		assert.Contains(t, errOut.String(), "itemize init [-no-browser]")

		res, err = RunInitWithConfig(t.Context(), &config.Config{}, nil, []string{"badarg"}, strings.NewReader(""), &out, &errOut)
		assert.True(t, isUsageError(err))
		assert.Equal(t, InitOutcomeFailed, res.Outcome)

		res, err = RunInitWithConfig(t.Context(), &config.Config{}, nil, nil, strings.NewReader(""), &out, &errOut)
		require.Error(t, err)
		assert.Equal(t, InitOutcomeFailed, res.Outcome)
		assert.Contains(t, err.Error(), initNotTerminalMsg)
	})

	t.Run("RunInitCommand handles help, invalid flag, and nil defaults", func(t *testing.T) {
		clearCLIAuthLLMEnv(t)
		var out, errOut bytes.Buffer
		res, err := RunInitCommand(t.Context(), InitDeps{
			In:         strings.NewReader("q\n"),
			Out:        &out,
			ErrOut:     &errOut,
			IsTerminal: func(io.Reader) bool { return true },
			ProbeLocal: func(context.Context) []localprobe.Server { return nil },
		}, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeCanceled, res.Outcome)

		_, err = RunInitCommand(t.Context(), InitDeps{ErrOut: &errOut}, nil, []string{"-h"})
		assert.ErrorIs(t, err, flag.ErrHelp)

		_, err = RunInitCommand(t.Context(), InitDeps{ErrOut: &errOut}, nil, []string{"extra"})
		assert.True(t, isUsageError(err))
	})

	t.Run("readSecretWithReader fallback and fileFD edge cases", func(t *testing.T) {
		var out bytes.Buffer
		secret, err := readSecretWithReader(t.Context(), strings.NewReader("sk-fallback\n"), nil, &out, "Key: ")
		require.NoError(t, err)
		assert.Equal(t, "sk-fallback", secret)
		assert.Equal(t, "Key: ", out.String())

		cctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = readSecretWithReader(cctx, strings.NewReader("sk-x\n"), nil, &out, "Key: ")
		assert.ErrorIs(t, err, context.Canceled)

		_, ok := fileFD(nil)
		assert.False(t, ok)
	})

	t.Run("readTerminalSecretFallback enforces prompt ordering, restores state, and honors cancellation", func(t *testing.T) {
		savedState := &term.State{}
		restored := false
		prompted := make(chan struct{})
		got, err := readTerminalSecretFallback(
			t.Context(),
			func() { close(prompted) },
			func() (*term.State, error) { return savedState, nil },
			func(s *term.State) error {
				assert.Same(t, savedState, s)
				restored = true
				return nil
			},
			func() ([]byte, error) {
				<-prompted
				return []byte("sk-fb"), nil
			},
		)
		require.NoError(t, err)
		assert.Equal(t, "sk-fb", got)
		assert.True(t, restored)

		// Cancellation unblocks select and restores terminal state.
		cctx, cancel := context.WithCancel(t.Context())
		unblock := make(chan struct{})
		defer close(unblock)
		entered := make(chan struct{})
		var cancelRestored atomic.Bool
		done := make(chan error, 1)
		go func() {
			_, rErr := readTerminalSecretFallback(
				cctx,
				func() { close(entered) },
				func() (*term.State, error) { return savedState, nil },
				func(*term.State) error {
					cancelRestored.Store(true)
					return nil
				},
				func() ([]byte, error) {
					<-unblock
					return nil, nil
				},
			)
			done <- rErr
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("fallback prompt did not fire")
		}
		cancel()
		select {
		case cErr := <-done:
			assert.ErrorIs(t, cErr, context.Canceled)
			assert.True(t, cancelRestored.Load())
		case <-time.After(2 * time.Second):
			t.Fatal("readTerminalSecretFallback did not cancel promptly")
		}
	})

	t.Run("local subflows cover LM Studio 0-models hint, server/model back/quit/validation", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		deps, out, _ := makeInitDeps(t, store, svc, "4\nb\n4\nm\nhttp://user:pass@127.0.0.1:11434/v1\n\n\x07bad\nb\nq\n", nil)
		deps.ProbeLocal = func(context.Context) []localprobe.Server {
			return []localprobe.Server{{
				Kind:      localprobe.KindLMStudio,
				Name:      "LM Studio",
				BaseURL:   localprobe.DefaultLMStudioBaseURL,
				Reachable: true,
			}}
		}
		res, err := RunInitCommand(t.Context(), deps, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeCanceled, res.Outcome)
		text := out.String()
		assert.Contains(t, text, "Load a model and start Local Server in LM Studio")
		assert.Contains(t, text, "must not include userinfo credentials")
		assert.Contains(t, text, "Enter a valid non-empty model name.")

		// Multiple servers: invalid choice then back, then invalid model with control char then typed model.
		deps2, out2, _ := makeInitDeps(t, store, svc, "1\n9\nb\n1\n1\n\x07bad\ncustom-model\n", nil)
		deps2.ProbeLocal = func(context.Context) []localprobe.Server {
			return []localprobe.Server{
				{Kind: localprobe.KindOllama, Name: "Ollama", BaseURL: localprobe.DefaultOllamaBaseURL, Models: []string{"llama3.2", "qwen2.5"}, RecommendedModel: "llama3.2", Reachable: true},
				{Kind: localprobe.KindLMStudio, Name: "LM Studio", BaseURL: localprobe.DefaultLMStudioBaseURL, Models: []string{"m1"}, RecommendedModel: "m1", Reachable: true},
			}
		}
		res, err = RunInitCommand(t.Context(), deps2, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeConfigured, res.Outcome)
		assert.Contains(t, out2.String(), "Model name cannot contain control characters.")
		rec, err := store.Get(t.Context(), credentials.ProviderOllama)
		require.NoError(t, err)
		assert.Equal(t, "custom-model", rec.Model)
	})

	t.Run("API key subflow handles browser failure, invalid choices, back, and ReadSecret error", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		deps, out, _ := makeInitDeps(t, store, svc, "3\n9\n1\ny\nb\nq\n", []string{"bad\x00key"})
		deps.OpenBrowser = func(context.Context, string) error {
			return errors.New("no display")
		}
		res, err := RunInitCommand(t.Context(), deps, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeCanceled, res.Outcome)
		assert.Contains(t, out.String(), "Could not open browser")
		assert.Contains(t, out.String(), "API key cannot be empty or contain control characters.")

		// Non-EOF ReadSecret error surfaces as InitOutcomeFailed and preserves selected provider.
		depsErr, _, _ := makeInitDeps(t, store, svc, "3\n2\n", nil)
		depsErr.ReadSecret = func(string) (string, error) {
			return "", errors.New("broken tty")
		}
		res, err = RunInitCommand(t.Context(), depsErr, nil, []string{"-no-browser"})
		require.Error(t, err)
		assert.Equal(t, InitOutcomeFailed, res.Outcome)
		assert.Equal(t, credentials.ProviderOpenAI, res.Provider)
	})

	t.Run("manual local URL remains available even when a local server is discovered", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		deps, _, _ := makeInitDeps(t, store, svc, "1\nm\nhttp://127.0.0.1:2345/v1\nmy-model\n", nil)
		deps.ProbeLocal = func(context.Context) []localprobe.Server {
			return []localprobe.Server{{
				Kind: localprobe.KindOllama, Name: "Ollama",
				BaseURL: localprobe.DefaultOllamaBaseURL, Models: []string{"llama3.2"},
				RecommendedModel: "llama3.2", Reachable: true,
			}}
		}
		res, err := RunInitCommand(t.Context(), deps, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeConfigured, res.Outcome)
		rec, gErr := store.Get(t.Context(), credentials.ProviderOllama)
		require.NoError(t, gErr)
		assert.Equal(t, "http://127.0.0.1:2345/v1", rec.BaseURL)
		assert.Equal(t, "my-model", rec.Model)
	})

	t.Run("OAuth back and quit on failure leave store clean", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		require.NoError(t, svc.SaveActiveRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-keep",
		}))
		svc.RegisterProvider(&failingCLIAuthProvider{
			name: credentials.ProviderOpenRouter,
			waitFn: func(context.Context) (credentials.Record, error) {
				return credentials.Record{}, errors.New("oauth failed")
			},
		})
		deps, _, _ := makeInitDeps(t, store, svc, "2\nb\n2\nq\n", nil)
		res, err := RunInitCommand(t.Context(), deps, nil, []string{"-no-browser"})
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeCanceled, res.Outcome)

		active, aErr := store.GetActive(t.Context())
		require.NoError(t, aErr)
		assert.Equal(t, credentials.ProviderOpenAI, active)
		kept, gErr := store.Get(t.Context(), credentials.ProviderOpenAI)
		require.NoError(t, gErr)
		assert.Equal(t, "sk-keep", kept.APIKey)
		_, orErr := store.Get(t.Context(), credentials.ProviderOpenRouter)
		assert.ErrorIs(t, orErr, credentials.ErrNotFound)

		assert.Equal(t, "OpenRouter", providerDisplayName(credentials.ProviderOpenRouter))
		assert.Equal(t, "custom", providerDisplayName("custom"))
	})

	t.Run("InspectRecordShadow integrates via printShadowWarning without recommending unset for matching local URL", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		t.Setenv("CATEGORIZER_PROVIDER", "ollama")
		t.Setenv("OPENAI_BASE_URL", "HTTP://LOCALHOST:11434/v1/")
		t.Setenv("OPENAI_MODEL", "qwen2.5")

		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "ollama"},
			OpenAI:      config.OpenAIConfig{BaseURL: "HTTP://LOCALHOST:11434/v1/", Model: "qwen2.5"},
		}
		deps, out, _ := makeInitDeps(t, store, svc, "1\n1\n", nil)
		deps.Config = cfg
		deps.LookupEnv = osLookupEnvTestMap(map[string]string{
			"CATEGORIZER_PROVIDER": "ollama",
			"OPENAI_BASE_URL":      "HTTP://LOCALHOST:11434/v1/",
			"OPENAI_MODEL":         "qwen2.5",
		})
		deps.ProbeLocal = func(context.Context) []localprobe.Server {
			return []localprobe.Server{{
				Kind:             localprobe.KindOllama,
				Name:             "Ollama",
				BaseURL:          localprobe.DefaultOllamaBaseURL,
				Models:           []string{"llama3.2:latest"},
				RecommendedModel: "llama3.2:latest",
				Reachable:        true,
			}}
		}
		res, err := RunInitCommand(t.Context(), deps, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeConfigured, res.Outcome)
		text := out.String()
		assert.Contains(t, text, "shadowed by ollama (qwen2.5)")
		assert.Contains(t, text, "Run: unset OPENAI_MODEL")
		assert.NotContains(t, text, "OPENAI_BASE_URL")
		_ = clients.CredentialSourceAuthStore
	})

	t.Run("pickLocalModel filters non-completion models and escapes model IDs in terminal output", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		dirtyModel := "\x1b[31mllama3.2:3b\x1b[0m"
		deps, out, _ := makeInitDeps(t, store, svc, "1\nnomic-embed-text:latest\n1\n", nil)
		deps.ProbeLocal = func(context.Context) []localprobe.Server {
			return []localprobe.Server{{
				Kind:                localprobe.KindOllama,
				Name:                "Ollama",
				BaseURL:             localprobe.DefaultOllamaBaseURL,
				Models:              []string{"nomic-embed-text:latest", dirtyModel},
				NonCompletionModels: []string{"nomic-embed-text:latest"},
				RecommendedModel:    dirtyModel,
				CapabilitiesKnown:   true,
				Reachable:           true,
			}}
		}
		res, err := RunInitCommand(t.Context(), deps, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeConfigured, res.Outcome)
		text := out.String()
		assert.Contains(t, text, "does not support chat completion")
		assert.NotContains(t, text, "\x1b[31m")
		assert.Contains(t, text, "\\x1b[31mllama3.2:3b\\x1b[0m")

		saved, gErr := store.Get(t.Context(), credentials.ProviderOllama)
		require.NoError(t, gErr)
		assert.Equal(t, dirtyModel, saved.Model)

		// Re-run with saved ANSI model active to verify Current: banner escapes it too.
		deps2, out2, _ := makeInitDeps(t, store, svc, "q\n", nil)
		deps2.ProbeLocal = func(context.Context) []localprobe.Server { return nil }
		res2, err2 := RunInitCommand(t.Context(), deps2, nil, nil)
		require.NoError(t, err2)
		assert.Equal(t, InitOutcomeCanceled, res2.Outcome)
		assert.Contains(t, out2.String(), `Current: ollama ("\x1b[31mllama3.2:3b\x1b[0m")`)
		assert.NotContains(t, out2.String(), "\x1b[31m")
	})

	t.Run("printShadowWarning warns when YAML openai.base_url overrides saved local endpoint with matching models", func(t *testing.T) {
		store, svc := newTestInitStoreAndService(t)
		deps, out, _ := makeInitDeps(t, store, svc, "1\n1\n", nil)
		deps.Config = &config.Config{
			FromConfigFile: true,
			Categorizer:    config.CategorizerConfig{Provider: "ollama"},
			OpenAI:         config.OpenAIConfig{BaseURL: "http://localhost:22434/v1"},
		}
		deps.ProbeLocal = func(context.Context) []localprobe.Server {
			return []localprobe.Server{{
				Kind:             localprobe.KindOllama,
				Name:             "Ollama",
				BaseURL:          localprobe.DefaultOllamaBaseURL,
				Models:           []string{"llama3.2:latest"},
				RecommendedModel: "llama3.2:latest",
				Reachable:        true,
			}}
		}
		res, err := RunInitCommand(t.Context(), deps, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeConfigured, res.Outcome)
		text := out.String()
		assert.Contains(t, text, "Saved ollama endpoint")
		assert.Contains(t, text, "openai.base_url")
	})

	t.Run("FallbackCleanupError after commit prints warning banner, reports keyring, and completes setup for API key and OAuth", func(t *testing.T) {
		// Seed a second provider in fallback file so even after retiring OpenAI/OpenRouter,
		// fallback file state remains on disk and baseStore.Info() keeps returning BackendFile
		// during printPostSaveSummary (forcing init to use savedBackend instead of Info()).
		kr := credentials.NewMemoryKeyring()
		fallbackPath := filepath.Join(t.TempDir(), "credentials.json")
		baseStore := credentials.NewStore(credentials.StoreOptions{
			Keyring:  kr,
			FilePath: fallbackPath,
			GOOS:     "darwin",
		})
		kr.SetSetErr(errors.New("temporary keyring outage"))
		require.NoError(t, baseStore.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderAnthropic,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-ant-still-in-file",
		}))
		require.NoError(t, baseStore.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-old-fallback",
		}))
		kr.SetSetErr(nil)
		require.Equal(t, credentials.BackendFile, baseStore.Info(t.Context()).Backend)

		wrapStore := &initCleanupErrStore{
			Store: baseStore,
			err: &credentials.FallbackCleanupError{
				Provider: credentials.ProviderOpenAI,
				Err:      errors.New("chmod read-only"),
			},
		}
		svc := authsvc.NewService(wrapStore, slog.New(slog.NewTextHandler(io.Discard, nil)))
		deps, out, _ := makeInitDeps(t, wrapStore, svc, "3\n2\n", []string{"sk-oa-cleanup"})
		res, err := RunInitCommand(t.Context(), deps, nil, []string{"-no-browser"})
		require.NoError(t, err)
		assert.Equal(t, InitOutcomeConfigured, res.Outcome)
		require.Equal(t, credentials.BackendFile, wrapStore.Info(t.Context()).Backend, "precondition: store.Info() still reports BackendFile after commit")
		assert.Contains(t, out.String(), "retire superseded fallback file copy")
		assert.Contains(t, out.String(), "Saved openai in keyring")
		assert.NotContains(t, out.String(), fallbackPath)

		// OAuth path also completes with warning and reports keyring while store.Info() reports BackendFile.
		wrapOR := &initCleanupErrStore{
			Store: baseStore,
			err: &credentials.FallbackCleanupError{
				Provider: credentials.ProviderOpenRouter,
				Err:      errors.New("chmod read-only"),
			},
		}
		svcOR := authsvc.NewService(wrapOR, slog.New(slog.NewTextHandler(io.Discard, nil)))
		svcOR.RegisterProvider(&failingCLIAuthProvider{
			name: credentials.ProviderOpenRouter,
			waitFn: func(context.Context) (credentials.Record, error) {
				return credentials.Record{
					Provider:    credentials.ProviderOpenRouter,
					Kind:        credentials.KindOAuthPKCE,
					AccessToken: "sk-or-cleanup",
				}, nil
			},
		})
		depsOR, outOR, _ := makeInitDeps(t, wrapOR, svcOR, "2\n", nil)
		resOR, errOR := RunInitCommand(t.Context(), depsOR, nil, []string{"-no-browser"})
		require.NoError(t, errOR)
		assert.Equal(t, InitOutcomeConfigured, resOR.Outcome)
		assert.Equal(t, credentials.ProviderOpenRouter, resOR.Provider)
		require.Equal(t, credentials.BackendFile, wrapOR.Info(t.Context()).Backend, "precondition: store.Info() still reports BackendFile after OAuth commit")
		assert.Contains(t, outOR.String(), "retire superseded fallback file copy")
		assert.Contains(t, outOR.String(), "Saved openrouter in keyring")
		assert.NotContains(t, outOR.String(), fallbackPath)
	})
}

func osLookupEnvTestMap(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestValidateManualLocalURL(t *testing.T) {
	for _, tc := range []struct {
		name     string
		raw      string
		wantURL  string
		wantProv string
		wantErr  string
	}{
		{
			name:     "default ollama port",
			raw:      "http://localhost:11434/v1/",
			wantURL:  "http://localhost:11434/v1",
			wantProv: credentials.ProviderOllama,
		},
		{
			name:     "lmstudio port 1234",
			raw:      "http://127.0.0.1:1234/v1",
			wantURL:  "http://127.0.0.1:1234/v1",
			wantProv: credentials.ProviderLMStudio,
		},
		{
			name:     "non-1234 custom loopback port defaults to ollama",
			raw:      "http://localhost:8080/v1/",
			wantURL:  "http://localhost:8080/v1",
			wantProv: credentials.ProviderOllama,
		},
		{
			name:     "loopback ipv4 custom port defaults to ollama",
			raw:      "http://127.0.0.1:9000/v1",
			wantURL:  "http://127.0.0.1:9000/v1",
			wantProv: credentials.ProviderOllama,
		},
		{
			name:    "rejects non-loopback host",
			raw:     "https://api.example.com/v1",
			wantErr: "must be localhost or a loopback IP",
		},
		{
			name:    "rejects userinfo credentials",
			raw:     "http://user:pass@localhost:11434/v1",
			wantErr: "must not include userinfo",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotURL, gotProv, err := validateManualLocalURL(tc.raw)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantURL, gotURL)
			assert.Equal(t, tc.wantProv, gotProv)
		})
	}
}

type initCleanupErrStore struct {
	credentials.Store
	err error
}

func (s *initCleanupErrStore) SetActiveRecord(ctx context.Context, rec credentials.Record) error {
	type activeSetter interface {
		SetActiveRecord(context.Context, credentials.Record) error
	}
	if err := s.Store.(activeSetter).SetActiveRecord(ctx, rec); err != nil {
		return err
	}
	return s.err
}
