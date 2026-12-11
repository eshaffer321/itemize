package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/clients/oauth"
	authsvc "github.com/eshaffer321/itemize/internal/application/auth"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeCLIAuthProvider struct {
	name        string
	waitCalls   atomic.Int32
	cancelCalls atomic.Int32
}

func (f *fakeCLIAuthProvider) Name() string        { return f.name }
func (f *fakeCLIAuthProvider) DisplayName() string { return "Fake Provider" }
func (f *fakeCLIAuthProvider) StartLogin(_ context.Context, _ authsvc.LoginOptions) (*authsvc.PendingFlow, error) {
	return &authsvc.PendingFlow{
		ID:          "cli-flow-1",
		Provider:    f.name,
		DisplayName: "Fake Provider",
		AuthURL:     "https://auth.example.com/login",
		Cancel: func() {
			f.cancelCalls.Add(1)
		},
		Wait: func(context.Context) (credentials.Record, error) {
			f.waitCalls.Add(1)
			return credentials.Record{
				Provider:    f.name,
				Kind:        credentials.KindOAuthPKCE,
				AccessToken: "secret-access-token-xyz",
			}, nil
		},
	}, nil
}
func (f *fakeCLIAuthProvider) Validate(context.Context, *credentials.Record) error { return nil }

func clearCLIAuthLLMEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"OPENAI_API_KEY", "OPENAI_APIKEY", "OPENAI_BASE_URL", "OPENAI_MODEL", "OPENAI_DECISIONS_MODEL",
		"CHATGPT_MODEL",
		"OPENROUTER_API_KEY", "OPENROUTER_MODEL",
		"ANTHROPIC_API_KEY", "CLAUDE_API_KEY", "ANTHROPIC_MODEL",
		"GEMINI_API_KEY", "GEMINI_MODEL",
		"CATEGORIZER_PROVIDER", "CLAUDE_CLI_BINARY", "CLAUDE_CLI_MODEL",
		"AGY_CLI_BINARY", "AGY_CLI_MODEL",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("ITEMIZE_DISABLE_KEYCHAIN", "1")
	t.Setenv("ITEMIZE_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "nonexistent.json"))
}

func TestRunAuthCommand_StatusStoresAndRedaction(t *testing.T) {
	t.Run("reports keyring store and redacted credentials in text and json", func(t *testing.T) {
		clearCLIAuthLLMEnv(t)
		kr := credentials.NewMemoryKeyring()
		store := credentials.NewStore(credentials.StoreOptions{
			Keyring:  kr,
			FilePath: filepath.Join(t.TempDir(), "creds.json"),
			GOOS:     "darwin",
		})
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-very-secret-keyring-key",
			Model:    "gpt-6-luna",
		}))
		require.NoError(t, store.SetActive(t.Context(), credentials.ProviderOpenAI))

		deps := AuthDeps{Store: store}
		var out, errOut bytes.Buffer
		err := RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"status"}, &out, &errOut)
		require.NoError(t, err)
		text := out.String()
		assert.Contains(t, text, "keyring")
		assert.Contains(t, text, "openai")
		assert.Contains(t, text, "auth_store")
		assert.NotContains(t, text, "sk-very-secret-keyring-key")

		out.Reset()
		err = RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"status", "-json"}, &out, &errOut)
		require.NoError(t, err)
		assert.NotContains(t, out.String(), "sk-very-secret-keyring-key")

		var payload AuthStatusJSON
		require.NoError(t, json.Unmarshal(out.Bytes(), &payload))
		assert.True(t, payload.OK)
		assert.Equal(t, "keyring", payload.Store)
		assert.Empty(t, payload.StorePath)
		assert.Equal(t, "openai", payload.EffectiveBackend.Provider)
		assert.Equal(t, "auth_store", payload.EffectiveBackend.Source)
		require.Len(t, payload.Credentials, 1)
		assert.True(t, payload.Credentials[0].HasSecret)
	})

	t.Run("reports file store and exact path when keyring fails", func(t *testing.T) {
		clearCLIAuthLLMEnv(t)
		kr := credentials.NewMemoryKeyring()
		kr.SetGetErr(errors.New("no dbus secret service"))
		kr.SetSetErr(errors.New("no dbus secret service"))
		credPath := filepath.Join(t.TempDir(), "credentials.json")
		var warnBuf bytes.Buffer
		store := credentials.NewStore(credentials.StoreOptions{
			Keyring:    kr,
			FilePath:   credPath,
			WarnWriter: &warnBuf,
			GOOS:       "linux",
		})
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderAnthropic,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-ant-secret-file",
		}))

		deps := AuthDeps{Store: store}
		var out, errOut bytes.Buffer
		err := RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"status"}, &out, &errOut)
		require.NoError(t, err)
		assert.Contains(t, out.String(), "file")
		assert.Contains(t, out.String(), credPath)
		assert.NotContains(t, out.String(), "sk-ant-secret-file")

		out.Reset()
		err = RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"status", "-json"}, &out, &errOut)
		require.NoError(t, err)
		assert.NotContains(t, out.String(), "sk-ant-secret-file")

		var payload AuthStatusJSON
		require.NoError(t, json.Unmarshal(out.Bytes(), &payload))
		assert.Equal(t, "file", payload.Store)
		assert.Equal(t, credPath, payload.StorePath)
	})
}

func TestRunAuthCommand_LoginLogoutAndFlagPlacement(t *testing.T) {
	clearCLIAuthLLMEnv(t)
	store := credentials.NewStore(credentials.StoreOptions{
		Keyring:  credentials.NewMemoryKeyring(),
		FilePath: filepath.Join(t.TempDir(), "creds.json"),
		GOOS:     "darwin",
	})
	svc := authsvc.NewService(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	svc.RegisterProvider(&fakeCLIAuthProvider{name: "fakeoauth"})
	deps := AuthDeps{Store: store, Service: svc}

	// Flags after positional <provider> + -json output must remain valid JSON on stdout.
	var out, errOut bytes.Buffer
	err := RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"login", "fakeoauth", "-no-browser", "-model", "m1", "-json"}, &out, &errOut)
	require.NoError(t, err)
	assert.Contains(t, errOut.String(), "https://auth.example.com/login")
	assert.NotContains(t, out.String(), "secret-access-token-xyz")
	var loginResp AuthLoginJSON
	require.NoError(t, json.Unmarshal(out.Bytes(), &loginResp))
	assert.True(t, loginResp.OK)
	assert.Equal(t, "fakeoauth", loginResp.Credential.Provider)
	assert.Equal(t, "m1", loginResp.Credential.Model)

	// Flags before positional <provider> also work for logout.
	out.Reset()
	errOut.Reset()
	err = RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"logout", "-json", "fakeoauth"}, &out, &errOut)
	require.NoError(t, err)
	var logoutResp AuthLogoutJSON
	require.NoError(t, json.Unmarshal(out.Bytes(), &logoutResp))
	assert.True(t, logoutResp.OK)
	assert.Equal(t, "fakeoauth", logoutResp.Provider)

	// Missing/unknown provider returns usageError.
	err = RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"login"}, &out, &errOut)
	assert.True(t, isUsageError(err))

	err = RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"login", "unknown"}, &out, &errOut)
	assert.True(t, isUsageError(err))

	// Text mode login + logout + help + missing subcommand.
	out.Reset()
	errOut.Reset()
	require.NoError(t, RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"login", "fakeoauth", "-no-browser"}, &out, &errOut))
	assert.Contains(t, out.String(), "Logged in to fakeoauth")

	out.Reset()
	require.NoError(t, RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"logout", "fakeoauth"}, &out, &errOut))
	assert.Contains(t, out.String(), "Removed saved credentials for fakeoauth")

	out.Reset()
	err = RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"-h"}, &out, &errOut)
	assert.True(t, isAuthHelpError(err))
	assert.Contains(t, out.String(), "itemize auth status")

	err = RunAuthCommand(t.Context(), &config.Config{}, deps, nil, nil, &out, &errOut)
	assert.True(t, isUsageError(err))
	err = RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"bogus"}, &out, &errOut)
	assert.True(t, isUsageError(err))

	// End-to-end RunAuthWithConfig path with isolated file store.
	out.Reset()
	errOut.Reset()
	require.NoError(t, RunAuthWithConfig(t.Context(), &config.Config{}, nil, []string{"status", "-json"}, &out, &errOut))
	var statusPayload AuthStatusJSON
	require.NoError(t, json.Unmarshal(out.Bytes(), &statusPayload))
	assert.Equal(t, "file", statusPayload.Store)
	assert.Contains(t, statusPayload.RegisteredProviders, "chatgpt")
	assert.Contains(t, statusPayload.RegisteredProviders, "openrouter")

	// Closed/failing prompt output writer in manual mode cancels flow and returns error before Wait.
	isolatedProvider := &fakeCLIAuthProvider{name: "isolatedfake"}
	svc.RegisterProvider(isolatedProvider)
	err = RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"login", "isolatedfake", "-no-browser", "-json"}, &out, failingWriter{err: errors.New("broken pipe")})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "write sign-in prompt")
	assert.Equal(t, int32(0), isolatedProvider.waitCalls.Load())
	assert.Equal(t, int32(1), isolatedProvider.cancelCalls.Load())

	// Unconfirmed browser launch + failing prompt writer returns prompt error before Wait.
	unconfirmedProvider := &fakeCLIAuthProvider{name: "unconfirmedfake"}
	svc.RegisterProvider(unconfirmedProvider)
	unconfirmedDeps := deps
	unconfirmedDeps.OpenBrowser = func(context.Context, string) error {
		return oauth.ErrBrowserLaunchUnconfirmed
	}

	err = RunAuthCommand(t.Context(), &config.Config{}, unconfirmedDeps, nil, []string{"login", "unconfirmedfake", "-json"}, &out, failingWriter{err: errors.New("broken pipe")})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "write sign-in prompt")
	assert.Equal(t, int32(0), unconfirmedProvider.waitCalls.Load())
	assert.Equal(t, int32(1), unconfirmedProvider.cancelCalls.Load())

	// Unconfirmed browser launch + healthy prompt writer still prints manual URL and finishes login.
	out.Reset()
	errOut.Reset()
	require.NoError(t, RunAuthCommand(t.Context(), &config.Config{}, unconfirmedDeps, nil, []string{"login", "fakeoauth"}, &out, &errOut))
	assert.Contains(t, out.String(), "Open this URL in your browser to sign in:")
	assert.Contains(t, out.String(), "Logged in to fakeoauth")

	// Text status output propagates stdout write errors.
	err = RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"status"}, failingWriter{err: errors.New("stdout broken")}, &errOut)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stdout broken")

	// auth status -json strips URL paths from effective_backend.endpoint so path-embedded secrets are not leaked.
	clearCLIAuthLLMEnv(t)
	t.Setenv("OPENAI_BASE_URL", "https://proxy.example:8443/v1/SECRET_PATH_TOKEN")
	out.Reset()
	errOut.Reset()
	require.NoError(t, RunAuthCommand(t.Context(), &config.Config{}, AuthDeps{Store: store}, nil, []string{"status", "-json"}, &out, &errOut))
	assert.NotContains(t, out.String(), "SECRET_PATH_TOKEN")
	var epStatus AuthStatusJSON
	require.NoError(t, json.Unmarshal(out.Bytes(), &epStatus))
	assert.Equal(t, "https://proxy.example:8443", epStatus.EffectiveBackend.Endpoint)
}

func TestRunAuthCommand_OpenRouterGuidanceAndJSON(t *testing.T) {
	clearCLIAuthLLMEnv(t)
	store := credentials.NewStore(credentials.StoreOptions{
		Keyring:  credentials.NewMemoryKeyring(),
		FilePath: filepath.Join(t.TempDir(), "creds.json"),
		GOOS:     "darwin",
	})
	svc := authsvc.NewService(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	svc.RegisterProvider(&fakeCLIAuthProvider{name: credentials.ProviderOpenRouter})
	deps := AuthDeps{Store: store, Service: svc}

	// Text login with default free model prints saved model + free-tier vs paid-model credits guidance.
	var out, errOut bytes.Buffer
	require.NoError(t, RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"login", "openrouter", "-no-browser"}, &out, &errOut))
	assert.Contains(t, out.String(), "Saved OpenRouter model: openrouter/free")
	assert.Contains(t, out.String(), "OpenRouter free tier (openrouter/free)")
	assert.Contains(t, out.String(), "20 RPM / 50 RPD")
	assert.Contains(t, out.String(), "require OpenRouter credits")

	// When OPENROUTER_MODEL overrides the saved free model, login distinguishes saved vs effective model.
	t.Setenv("OPENROUTER_MODEL", "anthropic/claude-haiku-4.5")
	out.Reset()
	require.NoError(t, RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"login", "openrouter", "-no-browser"}, &out, &errOut))
	assert.Contains(t, out.String(), "Saved OpenRouter model: openrouter/free (overridden by config/env to effective model anthropic/claude-haiku-4.5)")
	assert.Contains(t, out.String(), "OpenRouter model anthropic/claude-haiku-4.5 requires OpenRouter credits")
	t.Setenv("OPENROUTER_MODEL", "")

	// Status in text mode notes free vs paid tier.
	out.Reset()
	require.NoError(t, RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"status"}, &out, &errOut))
	assert.Contains(t, out.String(), "OpenRouter tier note")
	assert.Contains(t, out.String(), "20 RPM / 50 RPD")

	// Paid model login prints paid-credits guidance, and -json stays clean JSON.
	out.Reset()
	errOut.Reset()
	require.NoError(t, RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"login", "openrouter", "-no-browser", "-model", "anthropic/claude-haiku-4.5"}, &out, &errOut))
	assert.Contains(t, out.String(), "OpenRouter model anthropic/claude-haiku-4.5 requires OpenRouter credits")

	out.Reset()
	errOut.Reset()
	require.NoError(t, RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"login", "openrouter", "-no-browser", "-json"}, &out, &errOut))
	var loginPayload AuthLoginJSON
	require.NoError(t, json.Unmarshal(out.Bytes(), &loginPayload))
	assert.True(t, loginPayload.OK)
	assert.Equal(t, "openrouter", loginPayload.Credential.Provider)
	assert.NotContains(t, out.String(), "secret-access-token-xyz")
}

func TestRunAuthCommand_StatusGeminiRedaction(t *testing.T) {
	clearCLIAuthLLMEnv(t)
	store := credentials.NewStore(credentials.StoreOptions{
		Keyring:  credentials.NewMemoryKeyring(),
		FilePath: filepath.Join(t.TempDir(), "creds.json"),
		GOOS:     "darwin",
	})
	require.NoError(t, store.Set(t.Context(), credentials.Record{
		Provider: credentials.ProviderGemini,
		Kind:     credentials.KindAPIKey,
		APIKey:   "AIza-very-secret-gemini-key",
	}))
	require.NoError(t, store.SetActive(t.Context(), credentials.ProviderGemini))

	deps := AuthDeps{Store: store}
	var out, errOut bytes.Buffer
	require.NoError(t, RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"status"}, &out, &errOut))
	assert.Contains(t, out.String(), "Effective backend: gemini (gemini-3.5-flash-lite) [source: auth_store]")
	assert.NotContains(t, out.String(), "AIza-very-secret-gemini-key")

	out.Reset()
	require.NoError(t, RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"status", "-json"}, &out, &errOut))
	assert.NotContains(t, out.String(), "AIza-very-secret-gemini-key")

	var payload AuthStatusJSON
	require.NoError(t, json.Unmarshal(out.Bytes(), &payload))
	assert.True(t, payload.OK)
	assert.Equal(t, "gemini", payload.ActiveProvider)
	assert.Equal(t, "gemini", payload.EffectiveBackend.Provider)
	assert.Equal(t, "gemini-3.5-flash-lite", payload.EffectiveBackend.Model)
	assert.Equal(t, "", payload.EffectiveBackend.Endpoint)
	assert.Equal(t, "auth_store", payload.EffectiveBackend.Source)
	require.Len(t, payload.Credentials, 1)
	assert.True(t, payload.Credentials[0].HasSecret)
}

func TestRunAuthCommand_StatusErrNoLLMConfiguredSuppression(t *testing.T) {
	clearCLIAuthLLMEnv(t)
	store := credentials.NewStore(credentials.StoreOptions{
		Keyring:  credentials.NewMemoryKeyring(),
		FilePath: filepath.Join(t.TempDir(), "creds.json"),
		GOOS:     "darwin",
	})

	var out, errOut bytes.Buffer
	deps := AuthDeps{
		Store: store,
		ResolveBackend: func(*config.Config, credentials.Store, *slog.Logger) (clients.BackendResolution, error) {
			return clients.BackendResolution{}, clients.ErrNoLLMConfigured
		},
	}
	require.NoError(t, RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"status"}, &out, &errOut))
	assert.Contains(t, out.String(), "Effective backend: not configured\n")
	assert.NotContains(t, out.String(), "not configured (")

	out.Reset()
	deps.ResolveBackend = func(*config.Config, credentials.Store, *slog.Logger) (clients.BackendResolution, error) {
		return clients.BackendResolution{}, errors.New("corrupt credential store")
	}
	require.NoError(t, RunAuthCommand(t.Context(), &config.Config{}, deps, nil, []string{"status"}, &out, &errOut))
	assert.Contains(t, out.String(), "Effective backend: not configured (corrupt credential store)")
}
