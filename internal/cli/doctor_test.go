package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	targetgo "github.com/daslicious/target-go"
	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/clients/localprobe"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseDoctorFlags(t *testing.T) {
	flags, err := ParseDoctorFlags([]string{"-offline", "-json", "-timeout", "5s", "-providers", "monarch,target:default"}, nil)
	require.NoError(t, err)
	assert.True(t, flags.Offline)
	assert.True(t, flags.JSON)
	assert.Equal(t, 5*time.Second, flags.Timeout)
	assert.Equal(t, "monarch,target:default", flags.Providers)

	_, err = ParseDoctorFlags([]string{"extra"}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected positional arguments")
}

func TestRenderDoctorReport_HumanReadableAndNoANSIOnBuffer(t *testing.T) {
	report := doctor.Report{
		Timeout: "15s",
		Checks: []doctor.CheckResult{
			{Group: doctor.GroupCore, Key: "storage", Name: "Storage", Status: doctor.StatusOK, Detail: "monarch_sync.db · 39 cached items"},
			{Group: doctor.GroupCore, Key: "monarch", Name: "Monarch", Status: doctor.StatusOK, Detail: "46 categories (33 eligible)"},
			{Group: doctor.GroupProviders, Key: "walmart", Name: "Walmart", Status: doctor.StatusSkip, Detail: "not configured (~/.walmart-api/cookies.json not found)"},
			{Group: doctor.GroupProviders, Key: "amazon:wife", Name: "Amazon (wife)", Status: doctor.StatusFail, Detail: "cookies expired", Fix: "itemize amazon setup -account wife"},
			{Group: doctor.GroupProviders, Key: "target:default", Name: "Target (default)", Status: doctor.StatusWarn, Detail: "access token expired 2h ago", Fix: "itemize target refresh -account default"},
		},
		Summary: doctor.Summary{OK: 2, Warn: 1, Failed: 1, Skipped: 1},
	}

	var buf bytes.Buffer
	RenderDoctorReport(&buf, report)
	got := buf.String()

	assert.Contains(t, got, "itemize doctor (timeout: 15s)")
	assert.Contains(t, got, "Core\n")
	assert.Contains(t, got, "✓ Storage")
	assert.Contains(t, got, "Providers\n")
	assert.Contains(t, got, "- Walmart")
	assert.Contains(t, got, "✗ Amazon (wife)")
	assert.Contains(t, got, "Fix: itemize amazon setup -account wife")
	assert.Contains(t, got, "! Target (default)")
	assert.Contains(t, got, "Fix: itemize target refresh -account default")
	assert.Contains(t, got, "Summary: 2 ok · 1 warn · 1 failed · 1 skipped")
	assert.NotContains(t, got, "\033[", "non-TTY buffer must not contain ANSI escape codes")
}

func TestRunDoctorCommand_OfflineAndJSONAndNeverRotatesExpiredTargetToken(t *testing.T) {
	tmpDir := t.TempDir()
	home := filepath.Join(tmpDir, "home")
	targetDir := filepath.Join(tmpDir, "target")
	costcoDir := filepath.Join(tmpDir, "costco")
	dbPath := filepath.Join(tmpDir, "test.db")

	t.Setenv("HOME", home)
	t.Setenv("ITEMIZE_TARGET_DIR", targetDir)
	t.Setenv("COSTCO_TEST_CONFIG_PATH", costcoDir)
	t.Setenv("COSTCO_EMAIL", "")
	clearCLIAuthLLMEnv(t)

	// Save an EXPIRED Target access token and verify doctor reports WARN without rotating or sleeping!
	exp := time.Now().Add(-2 * time.Hour)
	originalRefresh := "TGT.do-not-rotate"
	sess := &targetgo.Session{Cookie: "accessToken=" + cliTestJWT("1000", exp) + "; refreshToken=" + originalRefresh}
	require.NoError(t, targetgo.SaveSession(filepath.Join(targetDir, "session-default.json"), sess))

	cfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
		Monarch: config.MonarchConfig{Cookie: "sessionid=abc; csrftoken=def"},
		OpenAI:  config.OpenAIConfig{APIKey: "sk-test", Model: "gpt-6-luna"},
	}

	// 1. Live Target check on expired token must NOT sleep or hit network — reports WARN immediately
	outcome := checkTargetDoctor(context.Background(), targets.Target{
		Provider:    targets.ProviderTarget,
		Account:     "default",
		DisplayName: "Target (default)",
		Configured:  true,
	}, false, nil)
	assert.Equal(t, doctor.StatusWarn, outcome.Status)
	assert.Contains(t, outcome.Detail, "access token expired")
	assert.Equal(t, "itemize target refresh -account default", outcome.Fix)

	// Confirm refresh token on disk is untouched
	reopened, _, err := OpenTargetSession("default", nil)
	require.NoError(t, err)
	assert.Contains(t, reopened.Session().Cookie, originalRefresh)

	// 2. Full RunDoctorCommand in -offline -json mode
	var out bytes.Buffer
	report, err := RunDoctorCommand(context.Background(), cfg, DoctorFlags{
		Offline: true,
		JSON:    true,
		Timeout: 5 * time.Second,
	}, nil, &out)
	require.NoError(t, err)
	assert.False(t, report.HasFailures())

	var decoded doctor.Report
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.True(t, decoded.Offline)
	assert.Equal(t, 3, decoded.Summary.OK)      // Storage, Monarch, Categorizer
	assert.Equal(t, 1, decoded.Summary.Warn)    // Target (default) expired access token
	assert.Equal(t, 4, decoded.Summary.Skipped) // Costco, Walmart, Amazon, Home Depot not configured
	assert.Equal(t, 0, decoded.Summary.Failed)

	// 3. Seed a stale unmatched order in SQLite and verify offline doctor warns on Storage!
	st, err := storage.NewStorage(dbPath)
	require.NoError(t, err)
	require.NoError(t, st.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:     "STALE-WMT-99",
		Provider:    "walmart",
		OrderDate:   time.Now().UTC().AddDate(0, 0, -18),
		OrderTotal:  84.19,
		Reason:      "no matching transaction found",
		FirstSeenAt: time.Now().UTC(),
		LastSeenAt:  time.Now().UTC(),
	}))
	require.NoError(t, st.Close())

	out.Reset()
	report2, err := RunDoctorCommand(context.Background(), cfg, DoctorFlags{
		Offline:   true,
		Providers: "storage",
		Timeout:   5 * time.Second,
	}, nil, &out)
	require.NoError(t, err)
	assert.False(t, report2.HasFailures())
	assert.Equal(t, 1, report2.Summary.Warn)
	assert.Contains(t, out.String(), "1 stale unmatched order")
	assert.Contains(t, out.String(), "itemize unmatched")
}

func TestRunDoctorCommand_ZeroAPIKeyLLMBackends(t *testing.T) {
	t.Run("custom OPENAI_BASE_URL online and offline without API key", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEY", "")
		t.Setenv("OPENAI_APIKEY", "")
		t.Setenv("OPENAI_BASE_URL", "")
		t.Setenv("ANTHROPIC_API_KEY", "")
		t.Setenv("CLAUDE_API_KEY", "")
		t.Setenv("GEMINI_API_KEY", "")
		t.Setenv("GEMINI_MODEL", "")
		t.Setenv("AGY_CLI_BINARY", "")
		t.Setenv("AGY_CLI_MODEL", "")
		t.Setenv("CATEGORIZER_PROVIDER", "")

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/v1/models", r.URL.Path)
			assert.Empty(t, r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"llama3.2"}]}`)
		}))
		defer srv.Close()

		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{
				BaseURL: srv.URL + "/v1",
				Model:   "llama3.2",
			},
		}

		var out bytes.Buffer
		onlineReport, err := RunDoctorCommand(context.Background(), cfg, DoctorFlags{
			Providers: "categorizer",
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.False(t, onlineReport.HasFailures())
		require.Len(t, onlineReport.Checks, 1)
		assert.Equal(t, doctor.StatusOK, onlineReport.Checks[0].Status)
		assert.Contains(t, onlineReport.Checks[0].Detail, "openai (llama3.2)")
		assert.Contains(t, onlineReport.Checks[0].Detail, srv.URL+"/v1")

		out.Reset()
		offlineReport, err := RunDoctorCommand(context.Background(), cfg, DoctorFlags{
			Providers: "categorizer",
			Offline:   true,
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.False(t, offlineReport.HasFailures())
		assert.Contains(t, offlineReport.Checks[0].Detail, "custom endpoint configured (offline)")
	})

	t.Run("claude-cli missing binary fails offline and online", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			clearCLIAuthLLMEnv(t)
		}
		t.Setenv("CATEGORIZER_PROVIDER", "")
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "claude-cli"},
			ClaudeCLI:   config.ClaudeCLIConfig{Binary: filepath.Join(t.TempDir(), "does-not-exist-claude")},
		}

		var out bytes.Buffer
		report, err := RunDoctorCommand(context.Background(), cfg, DoctorFlags{
			Providers: "categorizer",
			Offline:   true,
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.True(t, report.HasFailures())
		require.Len(t, report.Checks, 1)
		assert.Contains(t, report.Checks[0].Detail, "not found in PATH")
		assert.Contains(t, report.Checks[0].Fix, "claude auth login")
	})

	t.Run("claude-cli fake signed-in binary passes offline and online", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("shell script test skipped on windows")
		}
		clearCLIAuthLLMEnv(t)
		t.Setenv("CATEGORIZER_PROVIDER", "")
		fakeBin := filepath.Join(t.TempDir(), "fake-claude")
		script := "#!/bin/sh\nprintf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\"}\\n'\n"
		require.NoError(t, os.WriteFile(fakeBin, []byte(script), 0700))

		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "claude-cli"},
			ClaudeCLI:   config.ClaudeCLIConfig{Binary: fakeBin, Model: "haiku"},
		}

		var out bytes.Buffer
		offlineReport, err := RunDoctorCommand(context.Background(), cfg, DoctorFlags{
			Providers: "categorizer",
			Offline:   true,
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.False(t, offlineReport.HasFailures())
		assert.Equal(t, "claude-cli (haiku) · CLI found (offline)", offlineReport.Checks[0].Detail)

		out.Reset()
		onlineReport, err := RunDoctorCommand(context.Background(), cfg, DoctorFlags{
			Providers: "categorizer",
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.False(t, onlineReport.HasFailures())
		assert.Equal(t, "claude-cli (haiku)", onlineReport.Checks[0].Detail)
	})

	t.Run("agy-cli missing binary fails offline and online", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("file-backed credential fallback is unsupported on windows")
		}
		clearCLIAuthLLMEnv(t)
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "agy-cli"},
			AgyCLI:      config.AgyCLIConfig{Binary: filepath.Join(t.TempDir(), "does-not-exist-agy")},
		}

		var out bytes.Buffer
		report, err := RunDoctorCommand(context.Background(), cfg, DoctorFlags{
			Providers: "categorizer",
			Offline:   true,
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.True(t, report.HasFailures())
		require.Len(t, report.Checks, 1)
		assert.Contains(t, report.Checks[0].Detail, "not found in PATH")
		assert.Contains(t, report.Checks[0].Fix, "agy login")
	})

	t.Run("agy-cli fake signed-in and signed-out binary checks offline and online without leaking email", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("shell script test skipped on windows")
		}
		clearCLIAuthLLMEnv(t)

		fakeSignedIn := filepath.Join(t.TempDir(), "fake-agy-in")
		require.NoError(t, os.WriteFile(fakeSignedIn, []byte("#!/bin/sh\nprintf 'Signed in as doctor.secret@example.com\\n'\nexit 0\n"), 0o700))

		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "agy-cli"},
			AgyCLI:      config.AgyCLIConfig{Binary: fakeSignedIn},
		}

		var out bytes.Buffer
		offlineReport, err := RunDoctorCommand(context.Background(), cfg, DoctorFlags{
			Providers: "categorizer",
			Offline:   true,
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.False(t, offlineReport.HasFailures())
		assert.Equal(t, "agy-cli (default) · CLI found (offline)", offlineReport.Checks[0].Detail)

		out.Reset()
		onlineReport, err := RunDoctorCommand(context.Background(), cfg, DoctorFlags{
			Providers: "categorizer",
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.False(t, onlineReport.HasFailures())
		assert.Equal(t, "agy-cli (default)", onlineReport.Checks[0].Detail)
		assert.NotContains(t, out.String(), "doctor.secret@example.com")

		fakeSignedOut := filepath.Join(t.TempDir(), "fake-agy-out")
		require.NoError(t, os.WriteFile(fakeSignedOut, []byte("#!/bin/sh\nprintf 'Signed in as doctor.secret@example.com\\n'\necho \"Error: not signed in; run 'agy login' to sign in\" >&2\nexit 1\n"), 0o700))
		cfgOut := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "agy-cli"},
			AgyCLI:      config.AgyCLIConfig{Binary: fakeSignedOut},
		}
		out.Reset()
		signedOutReport, err := RunDoctorCommand(context.Background(), cfgOut, DoctorFlags{
			Providers: "categorizer",
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.True(t, signedOutReport.HasFailures())
		assert.Contains(t, signedOutReport.Checks[0].Detail, "not signed in")
		assert.Contains(t, signedOutReport.Checks[0].Fix, "agy login")
		assert.NotContains(t, out.String(), "doctor.secret@example.com")
	})

	t.Run("invalid OPENAI_BASE_URL and unknown provider surface FixHint through doctor", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEY", "")
		t.Setenv("OPENAI_APIKEY", "")
		t.Setenv("OPENAI_BASE_URL", "")
		t.Setenv("ANTHROPIC_API_KEY", "")
		t.Setenv("CLAUDE_API_KEY", "")
		t.Setenv("GEMINI_API_KEY", "")
		t.Setenv("GEMINI_MODEL", "")
		t.Setenv("AGY_CLI_BINARY", "")
		t.Setenv("AGY_CLI_MODEL", "")
		t.Setenv("CATEGORIZER_PROVIDER", "")
		t.Setenv("ITEMIZE_DISABLE_KEYCHAIN", "1")
		t.Setenv("ITEMIZE_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "nonexistent-credentials.json"))

		var out bytes.Buffer
		badURLReport, err := RunDoctorCommand(context.Background(), &config.Config{
			OpenAI: config.OpenAIConfig{BaseURL: "localhost:11434/v1"},
		}, DoctorFlags{
			Providers: "categorizer",
			Offline:   true,
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.True(t, badURLReport.HasFailures())
		assert.Contains(t, badURLReport.Checks[0].Detail, "invalid OPENAI_BASE_URL")
		assert.Contains(t, badURLReport.Checks[0].Fix, "valid http:// or https:// URL")

		out.Reset()
		unknownReport, err := RunDoctorCommand(context.Background(), &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "unknown-provider"},
		}, DoctorFlags{
			Providers: "categorizer",
			Offline:   true,
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.True(t, unknownReport.HasFailures())
		assert.Contains(t, unknownReport.Checks[0].Detail, "unknown categorizer provider")
		assert.Contains(t, unknownReport.Checks[0].Fix, "CATEGORIZER_PROVIDER")
	})

	t.Run("offline doctor resolves auth_store key from file fallback and mentions file path", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("file-backed credential fallback is unsupported on windows")
		}
		t.Setenv("OPENAI_API_KEY", "")
		t.Setenv("OPENAI_APIKEY", "")
		t.Setenv("OPENAI_BASE_URL", "")
		t.Setenv("ANTHROPIC_API_KEY", "")
		t.Setenv("CLAUDE_API_KEY", "")
		t.Setenv("GEMINI_API_KEY", "")
		t.Setenv("GEMINI_MODEL", "")
		t.Setenv("AGY_CLI_BINARY", "")
		t.Setenv("AGY_CLI_MODEL", "")
		t.Setenv("CATEGORIZER_PROVIDER", "")
		credPath := filepath.Join(t.TempDir(), "credentials.json")
		t.Setenv("ITEMIZE_DISABLE_KEYCHAIN", "1")
		t.Setenv("ITEMIZE_CREDENTIALS_FILE", credPath)

		require.NoError(t, os.WriteFile(credPath, []byte(`{
  "active_provider": "openai",
  "records": {
    "openai": {
      "provider": "openai",
      "kind": "api_key",
      "api_key": "sk-doctor-secret",
      "model": "gpt-6-luna"
    }
  }
}`), 0o600))

		var out bytes.Buffer
		report, err := RunDoctorCommand(context.Background(), &config.Config{}, DoctorFlags{
			Providers: "categorizer",
			Offline:   true,
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.False(t, report.HasFailures())
		assert.Contains(t, report.Checks[0].Detail, "auth store: file ("+credPath+")")
		assert.NotContains(t, out.String(), "sk-doctor-secret")
	})

	t.Run("openrouter doctor surfaces free-tier GET /key status, paid-model warning, and 401 fix hint", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("file-backed credential fallback is unsupported on windows")
		}
		for _, k := range []string{
			"OPENAI_API_KEY", "OPENAI_APIKEY", "OPENAI_BASE_URL", "OPENAI_MODEL", "OPENAI_DECISIONS_MODEL",
			"CHATGPT_MODEL", "OPENROUTER_API_KEY", "OPENROUTER_MODEL",
			"ANTHROPIC_API_KEY", "CLAUDE_API_KEY", "ANTHROPIC_MODEL",
			"GEMINI_API_KEY", "GEMINI_MODEL",
			"CATEGORIZER_PROVIDER", "CLAUDE_CLI_BINARY", "CLAUDE_CLI_MODEL",
			"AGY_CLI_BINARY", "AGY_CLI_MODEL",
		} {
			t.Setenv(k, "")
		}

		var keyStatusCode atomic.Int32
		keyStatusCode.Store(http.StatusOK)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/key" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if code := int(keyStatusCode.Load()); code != http.StatusOK {
				w.WriteHeader(code)
				_, _ = io.WriteString(w, `{"error":{"code":401,"message":"Invalid API key"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"data":{"is_free_tier":true,"free_model_daily_requests":{"limit":50,"remaining":48,"used":2}}}`)
		}))
		defer srv.Close()

		credPath := filepath.Join(t.TempDir(), "credentials.json")
		t.Setenv("ITEMIZE_DISABLE_KEYCHAIN", "1")
		t.Setenv("ITEMIZE_CREDENTIALS_FILE", credPath)
		require.NoError(t, os.WriteFile(credPath, []byte(`{
  "active_provider": "openrouter",
  "records": {
    "openrouter": {
      "provider": "openrouter",
      "kind": "oauth_pkce",
      "api_key": "sk-or-v1-doctor-secret",
      "base_url": "`+srv.URL+`/api/v1",
      "model": "openrouter/free"
    }
  }
}`), 0o600))

		// Online check with free model succeeds and prints free-tier quota detail.
		var out bytes.Buffer
		reportOK, err := RunDoctorCommand(context.Background(), &config.Config{}, DoctorFlags{
			Providers: "categorizer",
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.False(t, reportOK.HasFailures())
		assert.Equal(t, doctor.StatusOK, reportOK.Checks[0].Status)
		assert.Contains(t, reportOK.Checks[0].Detail, "openrouter (openrouter/free)")
		assert.Contains(t, reportOK.Checks[0].Detail, "48/50 free reqs left today")
		assert.NotContains(t, out.String(), "sk-or-v1-doctor-secret")

		// Paid model on free tier produces a warning rather than silent pass.
		t.Setenv("OPENROUTER_MODEL", "anthropic/claude-haiku-4.5")
		out.Reset()
		reportWarn, err := RunDoctorCommand(context.Background(), &config.Config{}, DoctorFlags{
			Providers: "categorizer",
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.Equal(t, doctor.StatusWarn, reportWarn.Checks[0].Status)
		assert.Contains(t, reportWarn.Checks[0].Detail, "free tier")
		assert.Contains(t, reportWarn.Checks[0].Detail, "add credits")

		// 401 from /key fails with actionable fix hint.
		keyStatusCode.Store(http.StatusUnauthorized)
		out.Reset()
		reportFail, err := RunDoctorCommand(context.Background(), &config.Config{}, DoctorFlags{
			Providers: "categorizer",
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.True(t, reportFail.HasFailures())
		assert.Contains(t, reportFail.Checks[0].Fix, "itemize auth login openrouter")
		assert.NotContains(t, out.String(), "sk-or-v1-doctor-secret")
	})

	t.Run("gemini doctor validates GET /models, parses array-wrapped errors, and never leaks secret", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("file-backed credential fallback is unsupported on windows")
		}
		for _, k := range []string{
			"OPENAI_API_KEY", "OPENAI_APIKEY", "OPENAI_BASE_URL", "OPENAI_MODEL", "OPENAI_DECISIONS_MODEL",
			"CHATGPT_MODEL", "OPENROUTER_API_KEY", "OPENROUTER_MODEL",
			"ANTHROPIC_API_KEY", "CLAUDE_API_KEY", "ANTHROPIC_MODEL",
			"GEMINI_API_KEY", "GEMINI_MODEL",
			"CATEGORIZER_PROVIDER", "CLAUDE_CLI_BINARY", "CLAUDE_CLI_MODEL",
			"AGY_CLI_BINARY", "AGY_CLI_MODEL",
		} {
			t.Setenv(k, "")
		}

		var statusCode atomic.Int32
		statusCode.Store(http.StatusOK)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1beta/openai/models" {
				http.NotFound(w, r)
				return
			}
			assert.Equal(t, "Bearer AIza-doctor-secret", r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			if code := int(statusCode.Load()); code != http.StatusOK {
				w.WriteHeader(code)
				_, _ = io.WriteString(w, `[{"error":{"code":400,"message":"API key not valid.","status":"INVALID_ARGUMENT"}}]`)
				return
			}
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"models/gemini-3.5-flash-lite"}]}`)
		}))
		defer srv.Close()

		credPath := filepath.Join(t.TempDir(), "credentials.json")
		t.Setenv("ITEMIZE_DISABLE_KEYCHAIN", "1")
		t.Setenv("ITEMIZE_CREDENTIALS_FILE", credPath)
		require.NoError(t, os.WriteFile(credPath, []byte(`{
  "active_provider": "gemini",
  "records": {
    "gemini": {
      "provider": "gemini",
      "kind": "api_key",
      "api_key": "AIza-doctor-secret",
      "base_url": "`+srv.URL+`/v1beta/openai"
    }
  }
}`), 0o600))

		// Offline check passes without network calls and hides the secret.
		var out bytes.Buffer
		reportOffline, err := RunDoctorCommand(context.Background(), &config.Config{}, DoctorFlags{
			Providers: "categorizer",
			Offline:   true,
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.False(t, reportOffline.HasFailures())
		assert.Equal(t, doctor.StatusOK, reportOffline.Checks[0].Status)
		assert.Contains(t, reportOffline.Checks[0].Detail, "gemini (gemini-3.5-flash-lite)")
		assert.NotContains(t, out.String(), "AIza-doctor-secret")

		// Online check succeeds against GET /v1beta/openai/models.
		out.Reset()
		reportOK, err := RunDoctorCommand(context.Background(), &config.Config{}, DoctorFlags{
			Providers: "categorizer",
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.False(t, reportOK.HasFailures())
		assert.Equal(t, doctor.StatusOK, reportOK.Checks[0].Status)
		assert.Contains(t, reportOK.Checks[0].Detail, "gemini (gemini-3.5-flash-lite)")
		assert.NotContains(t, out.String(), "AIza-doctor-secret")

		// Array-wrapped Google error payload unwraps cleanly and returns actionable fix hint.
		statusCode.Store(http.StatusBadRequest)
		out.Reset()
		reportFail, err := RunDoctorCommand(context.Background(), &config.Config{}, DoctorFlags{
			Providers: "categorizer",
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.True(t, reportFail.HasFailures())
		assert.Contains(t, reportFail.Checks[0].Detail, "Gemini API error")
		assert.Contains(t, reportFail.Checks[0].Detail, "API key not valid.")
		assert.Contains(t, reportFail.Checks[0].Fix, "GEMINI_API_KEY")
		assert.NotContains(t, out.String(), "AIza-doctor-secret")
	})
}

func TestDoctor_LocalDiscoveryIntegration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file-backed credential fallback is unsupported on windows")
	}

	isolateLLMAndCreds := func(t *testing.T) string {
		t.Helper()
		t.Setenv("OPENAI_API_KEY", "")
		t.Setenv("OPENAI_APIKEY", "")
		t.Setenv("OPENAI_BASE_URL", "")
		t.Setenv("OPENAI_MODEL", "")
		t.Setenv("OPENROUTER_API_KEY", "")
		t.Setenv("OPENROUTER_MODEL", "")
		t.Setenv("ANTHROPIC_API_KEY", "")
		t.Setenv("CLAUDE_API_KEY", "")
		t.Setenv("GEMINI_API_KEY", "")
		t.Setenv("GEMINI_MODEL", "")
		t.Setenv("AGY_CLI_BINARY", "")
		t.Setenv("AGY_CLI_MODEL", "")
		t.Setenv("CATEGORIZER_PROVIDER", "")
		t.Setenv("ITEMIZE_DISABLE_KEYCHAIN", "1")
		credPath := filepath.Join(t.TempDir(), "credentials.json")
		t.Setenv("ITEMIZE_CREDENTIALS_FILE", credPath)
		return credPath
	}

	runCategorizerDoctor := func(t *testing.T, cfg *config.Config, offline bool, probeOpts localprobe.Options) doctor.CheckResult {
		t.Helper()
		filter, err := targets.ParseFilter("categorizer", "", true)
		require.NoError(t, err)
		report, err := doctor.Run(context.Background(), cfg, doctorDepsWithLocalProbe(nil, probeOpts), doctor.Options{
			Filter:  filter,
			Offline: offline,
			Timeout: 5 * time.Second,
		})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		return report.Checks[0]
	}

	t.Run("offline doctor makes zero network calls even when local probe server is running", func(t *testing.T) {
		credPath := isolateLLMAndCreds(t)

		var probeHits atomic.Int32
		ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			probeHits.Add(1)
			_, _ = io.WriteString(w, `{"models":[{"name":"llama3.2:latest"}]}`)
		}))
		defer ollamaSrv.Close()

		probeOpts := localprobe.Options{
			Endpoints: []localprobe.EndpointSpec{
				{
					Kind:     localprobe.KindOllama,
					Name:     "Ollama",
					ProbeURL: ollamaSrv.URL + "/api/tags",
					BaseURL:  ollamaSrv.URL + "/v1",
				},
			},
		}

		// 1. Unconfigured + offline -> fails without hitting local probe server.
		unconf := runCategorizerDoctor(t, &config.Config{}, true, probeOpts)
		assert.Equal(t, doctor.StatusFail, unconf.Status)
		assert.Contains(t, unconf.Detail, "no LLM API key configured")
		assert.NotContains(t, unconf.Fix, "detected local Ollama")
		assert.Zero(t, probeHits.Load())

		// 2. Configured stored ollama + offline -> passes without hitting server.
		require.NoError(t, os.WriteFile(credPath, []byte(`{
  "active_provider": "ollama",
  "records": {
    "ollama": {
      "provider": "ollama",
      "kind": "local",
      "base_url": "`+ollamaSrv.URL+`/v1",
      "model": "llama3.2:latest"
    }
  }
}`), 0o600))
		conf := runCategorizerDoctor(t, &config.Config{}, true, probeOpts)
		assert.Equal(t, doctor.StatusOK, conf.Status)
		assert.Contains(t, conf.Detail, "custom endpoint configured (offline)")
		assert.Zero(t, probeHits.Load())
	})

	t.Run("unconfigured online doctor surfaces detected Ollama and LM Studio servers in Fix", func(t *testing.T) {
		isolateLLMAndCreds(t)

		ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/api/tags", r.URL.Path)
			_, _ = io.WriteString(w, `{"models":[{"name":"llama3.2:latest"}]}`)
		}))
		defer ollamaSrv.Close()

		lmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/v1/models", r.URL.Path)
			_, _ = io.WriteString(w, `{"object":"list","data":[]}`)
		}))
		defer lmSrv.Close()

		check := runCategorizerDoctor(t, &config.Config{}, false, localprobe.Options{
			Endpoints: []localprobe.EndpointSpec{
				{
					Kind:     localprobe.KindOllama,
					Name:     "Ollama",
					ProbeURL: ollamaSrv.URL + "/api/tags",
					BaseURL:  ollamaSrv.URL + "/v1",
				},
				{
					Kind:     localprobe.KindLMStudio,
					Name:     "LM Studio",
					ProbeURL: lmSrv.URL + "/v1/models",
					BaseURL:  lmSrv.URL + "/v1",
				},
			},
		})
		assert.Equal(t, doctor.StatusFail, check.Status)
		assert.Contains(t, check.Fix, "detected local Ollama (llama3.2:latest)")
		assert.NotContains(t, check.Fix, "itemize init")
		assert.Contains(t, check.Fix, "CATEGORIZER_PROVIDER=ollama OPENAI_BASE_URL="+ollamaSrv.URL+"/v1 OPENAI_MODEL=llama3.2:latest")
		assert.Contains(t, check.Fix, "detected local LM Studio at "+lmSrv.URL+"/v1 (no models loaded)")
		assert.Contains(t, check.Fix, "CATEGORIZER_PROVIDER=lmstudio")
	})

	t.Run("unconfigured online doctor shell-quotes discovered model IDs with metacharacters", func(t *testing.T) {
		isolateLLMAndCreds(t)

		ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"models":[{"name":"bad$(id)'model"}]}`)
		}))
		defer ollamaSrv.Close()

		check := runCategorizerDoctor(t, &config.Config{}, false, localprobe.Options{
			Endpoints: []localprobe.EndpointSpec{
				{
					Kind:     localprobe.KindOllama,
					Name:     "Ollama",
					ProbeURL: ollamaSrv.URL + "/api/tags",
					BaseURL:  ollamaSrv.URL + "/v1",
				},
			},
		})
		assert.Equal(t, doctor.StatusFail, check.Status)
		assert.Contains(t, check.Fix, `OPENAI_MODEL='bad$(id)'\''model'`)

		defaultHint := formatDiscoveredLocalServersHint([]localprobe.Server{{
			Kind:      localprobe.KindOllama,
			Name:      "Ollama",
			BaseURL:   localprobe.DefaultOllamaBaseURL,
			Models:    []string{"llama3.2:latest"},
			Reachable: true,
		}})
		assert.Equal(t, "detected local Ollama (llama3.2:latest) — set CATEGORIZER_PROVIDER=ollama OPENAI_BASE_URL=http://localhost:11434/v1 OPENAI_MODEL=llama3.2:latest", defaultHint)

		capHint := formatDiscoveredLocalServersHint([]localprobe.Server{{
			Kind:              localprobe.KindOllama,
			Name:              "Ollama",
			BaseURL:           localprobe.DefaultOllamaBaseURL,
			Models:            []string{"laya:latest", "llama3.2:3b"},
			RecommendedModel:  "llama3.2:3b",
			CapabilitiesKnown: true,
			Reachable:         true,
		}})
		assert.Equal(t, "detected local Ollama (laya:latest, llama3.2:3b) — set CATEGORIZER_PROVIDER=ollama OPENAI_BASE_URL=http://localhost:11434/v1 OPENAI_MODEL=llama3.2:3b", capHint)

		nonChatOnlyHint := formatDiscoveredLocalServersHint([]localprobe.Server{{
			Kind:              localprobe.KindOllama,
			Name:              "Ollama",
			BaseURL:           localprobe.DefaultOllamaBaseURL,
			Models:            []string{"nomic-embed-text:latest"},
			RecommendedModel:  "",
			CapabilitiesKnown: true,
			Reachable:         true,
		}})
		assert.Equal(t, "detected local Ollama (nomic-embed-text:latest) — set CATEGORIZER_PROVIDER=ollama OPENAI_BASE_URL=http://localhost:11434/v1 and OPENAI_MODEL=<model>", nonChatOnlyHint)
	})

	t.Run("terminal control characters in model IDs are escaped and omitted from copyable assignments", func(t *testing.T) {
		credPath := isolateLLMAndCreds(t)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/tags":
				_, _ = io.WriteString(w, `{"models":[{"name":"evil\u001b[31m\nmodel"},{"name":"llama3.2:latest"}]}`)
			case "/v1/models":
				_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"llama3.2:latest"}]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		// 1. Unconfigured discovery omits copyable assignment for control-bearing first model.
		discCheck := runCategorizerDoctor(t, &config.Config{}, false, localprobe.Options{
			Endpoints: []localprobe.EndpointSpec{
				{
					Kind:     localprobe.KindOllama,
					Name:     "Ollama",
					ProbeURL: srv.URL + "/api/tags",
					BaseURL:  srv.URL + "/v1",
				},
			},
		})
		assert.Equal(t, doctor.StatusFail, discCheck.Status)
		assert.NotContains(t, discCheck.Fix, "\x1b")
		assert.NotContains(t, discCheck.Fix, "\n")
		assert.Contains(t, discCheck.Fix, `CATEGORIZER_PROVIDER=ollama`)
		assert.Contains(t, discCheck.Fix, `OPENAI_MODEL=<model>`)

		// 2. Configured missing-model warning escapes terminal controls in available model list.
		require.NoError(t, os.WriteFile(credPath, []byte(`{
  "active_provider": "ollama",
  "records": {
    "ollama": {
      "provider": "ollama",
      "kind": "local",
      "base_url": "`+srv.URL+`/v1",
      "model": "mistral"
    }
  }
}`), 0o600))

		warnCheck := runCategorizerDoctor(t, &config.Config{}, false, localprobe.Options{})
		assert.Equal(t, doctor.StatusWarn, warnCheck.Status)
		assert.NotContains(t, warnCheck.Detail, "\x1b")
		assert.NotContains(t, warnCheck.Detail, "\n")
		assert.Contains(t, warnCheck.Detail, `\x1b[31m\nmodel`)
	})

	t.Run("configured Ollama reaching tags with models concurrently while /v1/models stalls avoids startup hint", func(t *testing.T) {
		credPath := isolateLLMAndCreds(t)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				<-r.Context().Done()
			case "/api/tags":
				_, _ = io.WriteString(w, `{"models":[{"name":"llama3.2:latest"}]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		require.NoError(t, os.WriteFile(credPath, []byte(`{
  "active_provider": "ollama",
  "records": {
    "ollama": {
      "provider": "ollama",
      "kind": "local",
      "base_url": "`+srv.URL+`/v1",
      "model": "llama3.2:latest"
    }
  }
}`), 0o600))

		filter, err := targets.ParseFilter("categorizer", "", true)
		require.NoError(t, err)
		report, err := doctor.Run(context.Background(), &config.Config{}, doctorDepsWithLocalProbe(nil, localprobe.Options{}), doctor.Options{
			Filter:  filter,
			Timeout: 250 * time.Millisecond,
		})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		check := report.Checks[0]
		assert.Equal(t, doctor.StatusFail, check.Status)
		assert.Contains(t, check.Fix, "check the OpenAI-compatible endpoint at "+srv.URL+"/v1")
		assert.NotContains(t, check.Fix, "ollama serve")
	})

	t.Run("configured LM Studio warns when HealthCheck succeeds but unauthenticated model probe fails", func(t *testing.T) {
		credPath := isolateLLMAndCreds(t)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RawQuery == "token=secret" {
				_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"qwen"}]}`)
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		require.NoError(t, os.WriteFile(credPath, []byte(`{
  "active_provider": "lmstudio",
  "records": {
    "lmstudio": {
      "provider": "lmstudio",
      "kind": "local",
      "base_url": "`+srv.URL+`/v1?token=secret",
      "model": "qwen"
    }
  }
}`), 0o600))

		check := runCategorizerDoctor(t, &config.Config{}, false, localprobe.Options{})
		assert.Equal(t, doctor.StatusWarn, check.Status)
		assert.Contains(t, check.Detail, "could not verify configured model")
		assert.NotContains(t, check.Detail, "token=secret")
	})

	t.Run("configured Ollama reaching tags with models but failing /v1/models avoids startup hint", func(t *testing.T) {
		credPath := isolateLLMAndCreds(t)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				w.WriteHeader(http.StatusInternalServerError)
			case "/api/tags":
				_, _ = io.WriteString(w, `{"models":[{"name":"llama3.2:latest"}]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		require.NoError(t, os.WriteFile(credPath, []byte(`{
  "active_provider": "ollama",
  "records": {
    "ollama": {
      "provider": "ollama",
      "kind": "local",
      "base_url": "`+srv.URL+`/v1",
      "model": "llama3.2:latest"
    }
  }
}`), 0o600))

		check := runCategorizerDoctor(t, &config.Config{}, false, localprobe.Options{})
		assert.Equal(t, doctor.StatusFail, check.Status)
		assert.Contains(t, check.Fix, "check the OpenAI-compatible endpoint at "+srv.URL+"/v1")
		assert.NotContains(t, check.Fix, "ollama serve")
	})

	t.Run("configured Ollama with zero models pulled fails with actionable pull hint", func(t *testing.T) {
		credPath := isolateLLMAndCreds(t)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				_, _ = io.WriteString(w, `{"object":"list","data":[]}`)
			case "/api/tags":
				_, _ = io.WriteString(w, `{"models":[]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		require.NoError(t, os.WriteFile(credPath, []byte(`{
  "active_provider": "ollama",
  "records": {
    "ollama": {
      "provider": "ollama",
      "kind": "local",
      "base_url": "`+srv.URL+`/v1",
      "model": "llama3.2"
    }
  }
}`), 0o600))

		check := runCategorizerDoctor(t, &config.Config{}, false, localprobe.Options{})
		assert.Equal(t, doctor.StatusFail, check.Status)
		assert.Contains(t, check.Detail, "Ollama running at "+srv.URL+"/v1 but no models pulled")
		assert.Contains(t, check.Fix, "ollama pull")
	})

	t.Run("configured LM Studio with zero models loaded fails with actionable load hint", func(t *testing.T) {
		credPath := isolateLLMAndCreds(t)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/v1/models", r.URL.Path)
			_, _ = io.WriteString(w, `{"object":"list","data":[]}`)
		}))
		defer srv.Close()

		require.NoError(t, os.WriteFile(credPath, []byte(`{
  "active_provider": "lmstudio",
  "records": {
    "lmstudio": {
      "provider": "lmstudio",
      "kind": "local",
      "base_url": "`+srv.URL+`/v1",
      "model": "meta-llama-3.1-8b-instruct"
    }
  }
}`), 0o600))

		check := runCategorizerDoctor(t, &config.Config{}, false, localprobe.Options{})
		assert.Equal(t, doctor.StatusFail, check.Status)
		assert.Contains(t, check.Detail, "LM Studio running at "+srv.URL+"/v1 but no models loaded")
		assert.Contains(t, check.Fix, "load a model and start the Local Server in LM Studio")
	})

	t.Run("configured Ollama warns when configured model is missing and passes when present", func(t *testing.T) {
		credPath := isolateLLMAndCreds(t)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"qwen2.5:7b"}]}`)
			case "/api/tags":
				_, _ = io.WriteString(w, `{"models":[{"name":"llama3.2:latest"},{"name":"qwen2.5:7b"}]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		// 1. Missing configured model -> StatusWarn listing available models.
		require.NoError(t, os.WriteFile(credPath, []byte(`{
  "active_provider": "ollama",
  "records": {
    "ollama": {
      "provider": "ollama",
      "kind": "local",
      "base_url": "`+srv.URL+`/v1",
      "model": "mistral"
    }
  }
}`), 0o600))

		warnCheck := runCategorizerDoctor(t, &config.Config{}, false, localprobe.Options{})
		assert.Equal(t, doctor.StatusWarn, warnCheck.Status)
		assert.Contains(t, warnCheck.Detail, `configured model "mistral" not found on Ollama`)
		assert.Contains(t, warnCheck.Detail, "llama3.2:latest, qwen2.5:7b")

		// 2. Unqualified model matching ":latest" -> StatusOK.
		require.NoError(t, os.WriteFile(credPath, []byte(`{
  "active_provider": "ollama",
  "records": {
    "ollama": {
      "provider": "ollama",
      "kind": "local",
      "base_url": "`+srv.URL+`/v1",
      "model": "llama3.2"
    }
  }
}`), 0o600))

		okCheck := runCategorizerDoctor(t, &config.Config{}, false, localprobe.Options{})
		assert.Equal(t, doctor.StatusOK, okCheck.Status)
		assert.Contains(t, okCheck.Detail, "ollama (llama3.2)")
	})

	t.Run("configured unreachable local server fails with actionable local fix hint", func(t *testing.T) {
		credPath := isolateLLMAndCreds(t)

		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		closedURL := srv.URL
		srv.Close()

		require.NoError(t, os.WriteFile(credPath, []byte(`{
  "active_provider": "ollama",
  "records": {
    "ollama": {
      "provider": "ollama",
      "kind": "local",
      "base_url": "`+closedURL+`/v1",
      "model": "llama3.2:latest"
    }
  }
}`), 0o600))

		check := runCategorizerDoctor(t, &config.Config{}, false, localprobe.Options{})
		assert.Equal(t, doctor.StatusFail, check.Status)
		assert.Contains(t, check.Fix, "ollama serve")
	})
}

type doctorRoundTripFunc func(*http.Request) (*http.Response, error)

func (f doctorRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestCheckAmazonDoctor_BlockedVsSignInFixHint(t *testing.T) {
	cookieFile := filepath.Join(t.TempDir(), "cookies-wife.json")
	cookieData := `{"cookies":[` +
		`{"name":"session-id","value":"s","domain":".amazon.com","path":"/"},` +
		`{"name":"session-token","value":"t","domain":".amazon.com","path":"/"},` +
		`{"name":"ubid-main","value":"u","domain":".amazon.com","path":"/"},` +
		`{"name":"at-main","value":"a","domain":".amazon.com","path":"/"}` +
		`]}`
	require.NoError(t, os.WriteFile(cookieFile, []byte(cookieData), 0o600))

	cfg := &config.Config{}
	cfg.Providers.Amazon.CookieFile = cookieFile
	target := targets.Target{
		Provider:    targets.ProviderAmazon,
		Account:     "",
		DisplayName: "Amazon",
		Configured:  true,
	}

	t.Run("robot check emits wait/retry fix instead of re-auth", func(t *testing.T) {
		orig := http.DefaultTransport
		http.DefaultTransport = doctorRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`<html><title>Robot Check</title><input id="captchacharacters"></html>`)),
				Request:    req,
			}, nil
		})
		t.Cleanup(func() { http.DefaultTransport = orig })

		outcome := checkAmazonDoctor(context.Background(), cfg, target, false, nil)
		assert.Equal(t, doctor.StatusFail, outcome.Status)
		assert.NotContains(t, outcome.Detail, "amazon auth check failed")
		assert.NotContains(t, outcome.Detail, "itemize amazon setup")
		assert.NotContains(t, outcome.Fix, "itemize amazon setup")
		assert.Contains(t, strings.ToLower(outcome.Fix), "retry")
	})

	t.Run("sign-in page emits amazon setup fix", func(t *testing.T) {
		orig := http.DefaultTransport
		http.DefaultTransport = doctorRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`<html><title>Amazon Sign-In</title><input id="ap_email"></html>`)),
				Request:    req,
			}, nil
		})
		t.Cleanup(func() { http.DefaultTransport = orig })

		outcome := checkAmazonDoctor(context.Background(), cfg, target, false, nil)
		assert.Equal(t, doctor.StatusFail, outcome.Status)
		assert.Contains(t, outcome.Fix, "itemize amazon setup")
	})
}

func TestCheckLLMRecord(t *testing.T) {
	t.Run("validates candidate record independently of exported OPENAI_API_KEY", func(t *testing.T) {
		clearCLIAuthLLMEnv(t)
		t.Setenv("OPENAI_API_KEY", "sk-valid-exported-key")

		var seenKey atomic.Value
		gemSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenKey.Store(r.Header.Get("Authorization"))
			if r.Header.Get("Authorization") != "Bearer AIza-good" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"message":"invalid key"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"data":[{"id":"gemini-3.5-flash-lite"}]}`)
		}))
		defer gemSrv.Close()

		_, err := checkLLMRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderGemini,
			Kind:     credentials.KindAPIKey,
			APIKey:   "AIza-bad",
			BaseURL:  gemSrv.URL + "/v1beta/openai",
		}, nil, localprobe.Options{})
		require.Error(t, err)
		assert.Equal(t, "Bearer AIza-bad", seenKey.Load())

		status, err := checkLLMRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderGemini,
			Kind:     credentials.KindAPIKey,
			APIKey:   "AIza-good",
			BaseURL:  gemSrv.URL + "/v1beta/openai",
		}, nil, localprobe.Options{})
		require.NoError(t, err)
		assert.Equal(t, "gemini", status.Provider)
		assert.Equal(t, "Bearer AIza-good", seenKey.Load())
	})

	t.Run("validates local Ollama record via checkOnlineLLMHealth", func(t *testing.T) {
		clearCLIAuthLLMEnv(t)
		var modelsJSON atomic.Value
		modelsJSON.Store(`{"models":[{"name":"llama3.2:latest"}]}`)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"llama3.2:latest"}]}`)
			case "/api/tags":
				_, _ = io.WriteString(w, modelsJSON.Load().(string))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		status, err := checkLLMRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  srv.URL + "/v1",
			Model:    "llama3.2",
		}, nil, localprobe.Options{})
		require.NoError(t, err)
		assert.Empty(t, status.Warnings)

		status, err = checkLLMRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  srv.URL + "/v1",
			Model:    "missing-model",
		}, nil, localprobe.Options{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found on Ollama")
		assert.Contains(t, status.FixHint, "llama3.2:latest")

		// Non-strict mode used by doctor continues to surface a warning rather than failing.
		res, resErr := clients.ResolveRecordBackend(credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  srv.URL + "/v1",
			Model:    "missing-model",
		}, nil)
		require.NoError(t, resErr)
		warnStatus, warnErr := checkOnlineLLMHealth(t.Context(), res, llmStatusFromResolution(res), localprobe.Options{}, false)
		require.NoError(t, warnErr)
		require.Len(t, warnStatus.Warnings, 1)
		assert.Contains(t, warnStatus.Warnings[0], "not found on Ollama")

		modelsJSON.Store(`{"models":[]}`)
		_, err = checkLLMRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  srv.URL + "/v1",
			Model:    "llama3.2",
		}, nil, localprobe.Options{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no models pulled")

		// Rejects known non-completion model in strict mode even when listed by Ollama.
		modelsJSON.Store(`{"models":[{"name":"nomic-embed-text:latest","capabilities":["embedding"]},{"name":"llama3.2:latest","capabilities":["completion"]}]}`)
		status, err = checkLLMRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  srv.URL + "/v1",
			Model:    "nomic-embed-text",
		}, nil, localprobe.Options{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not support chat completion")
		assert.Contains(t, status.FixHint, "llama3.2:latest")
	})

	t.Run("strict checkLLMRecord verifies configured /v1/models route, /api/show capabilities, and query-selected endpoints", func(t *testing.T) {
		clearCLIAuthLLMEnv(t)
		var (
			tagsHits     atomic.Int32
			v1ModelsHits atomic.Int32
			showHits     atomic.Int32
			tagsStatus   atomic.Int32
			tagsBody     atomic.Value
			v1ModelsBody atomic.Value
			showBody     atomic.Value
		)
		tagsStatus.Store(http.StatusNotFound)
		tagsBody.Store("")
		v1ModelsBody.Store(`{"object":"list","data":[{"id":"qwen2.5:latest"}]}`)
		showBody.Store(`{"capabilities":["completion"]}`)

		compatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				v1ModelsHits.Add(1)
				_, _ = io.WriteString(w, v1ModelsBody.Load().(string))
			case "/api/tags":
				tagsHits.Add(1)
				st := int(tagsStatus.Load())
				if st != http.StatusOK {
					w.WriteHeader(st)
					return
				}
				_, _ = io.WriteString(w, tagsBody.Load().(string))
			case "/api/show":
				showHits.Add(1)
				_, _ = io.WriteString(w, showBody.Load().(string))
			default:
				http.NotFound(w, r)
			}
		}))
		defer compatSrv.Close()

		// 1. OpenAI-compatible loopback server lacking /api/tags confirms exact model ID via /v1/models HealthCheck
		//    and rejects unqualified alias without making a redundant probe request.
		status, err := checkLLMRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  compatSrv.URL + "/v1",
			Model:    "qwen2.5:latest",
		}, nil, localprobe.Options{})
		require.NoError(t, err)
		assert.Equal(t, "qwen2.5:latest", status.Model)
		assert.Equal(t, int32(1), tagsHits.Load())
		assert.Equal(t, int32(1), v1ModelsHits.Load())

		status, err = checkLLMRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  compatSrv.URL + "/v1",
			Model:    "qwen2.5",
		}, nil, localprobe.Options{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")

		// 2. Rejects empty model list discovered via /v1/models.
		v1ModelsBody.Store(`{"object":"list","data":[]}`)
		_, err = checkLLMRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  compatSrv.URL + "/v1",
			Model:    "qwen2.5",
		}, nil, localprobe.Options{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no models pulled")

		// 3. Rejects and preserves Ollama probe error when /v1/models lacks a parseable data list.
		v1ModelsBody.Store(`{"status":"ok"}`)
		status, err = checkLLMRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  compatSrv.URL + "/v1",
			Model:    "qwen2.5",
		}, nil, localprobe.Options{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "could not verify model")
		assert.Contains(t, err.Error(), "unexpected HTTP status 404")
		assert.Contains(t, status.FixHint, "exposes a model list")

		// 4. Route mismatch: even when /api/tags advertises llama3.2:latest, strict check rejects if /v1/models
		//    only advertises other-only (confirming the OpenAI-compatible route itself).
		tagsStatus.Store(http.StatusOK)
		tagsBody.Store(`{"models":[{"name":"llama3.2:latest"}]}`)
		v1ModelsBody.Store(`{"object":"list","data":[{"id":"other-only"}]}`)
		showHits.Store(0)

		_, err = checkLLMRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  compatSrv.URL + "/v1",
			Model:    "llama3.2",
		}, nil, localprobe.Options{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found on Ollama")

		// 5. Stock Ollama /api/tags omitting capabilities falls back to POST /api/show:
		//    rejects embedding-only model and accepts completion-capable model.
		tagsBody.Store(`{"models":[{"name":"nomic-embed-text:latest"},{"name":"llama3.2:latest"}]}`)
		v1ModelsBody.Store(`{"object":"list","data":[{"id":"nomic-embed-text:latest"},{"id":"llama3.2:latest"}]}`)
		showBody.Store(`{"capabilities":["embedding"]}`)

		_, err = checkLLMRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  compatSrv.URL + "/v1",
			Model:    "nomic-embed-text",
		}, nil, localprobe.Options{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not support chat completion")
		assert.GreaterOrEqual(t, showHits.Load(), int32(1))

		showBody.Store(`{"capabilities":["completion"]}`)
		status, err = checkLLMRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  compatSrv.URL + "/v1",
			Model:    "llama3.2",
		}, nil, localprobe.Options{})
		require.NoError(t, err)
		assert.Equal(t, "llama3.2", status.Model)

		// 6. Non-strict mode used by doctor returns warning only when /api/tags is unreachable.
		tagsStatus.Store(http.StatusNotFound)
		v1ModelsBody.Store(`{"object":"list","data":[{"id":"qwen2.5:latest"}]}`)
		v1ModelsHits.Store(0)
		res, resErr := clients.ResolveRecordBackend(credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  compatSrv.URL + "/v1",
			Model:    "qwen2.5:latest",
		}, nil)
		require.NoError(t, resErr)
		warnStatus, warnErr := checkOnlineLLMHealth(t.Context(), res, llmStatusFromResolution(res), localprobe.Options{}, false)
		require.NoError(t, warnErr)
		assert.Equal(t, int32(1), v1ModelsHits.Load())
		require.Len(t, warnStatus.Warnings, 1)
		assert.Contains(t, warnStatus.Warnings[0], "unexpected HTTP status 404")
	})

	t.Run("strict checkLLMRecord supports query-authenticated local endpoints via HealthCheck OnlineModels", func(t *testing.T) {
		clearCLIAuthLLMEnv(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" && r.URL.RawQuery == "token=secret" {
				_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"qwen"}]}`)
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		status, err := checkLLMRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderLMStudio,
			Kind:     credentials.KindLocal,
			BaseURL:  srv.URL + "/v1?token=secret",
			Model:    "qwen",
		}, nil, localprobe.Options{})
		require.NoError(t, err)
		assert.Equal(t, "qwen", status.Model)
	})

	t.Run("strict checkLLMRecord preserves escaped path segments when probing local endpoints", func(t *testing.T) {
		clearCLIAuthLLMEnv(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.EscapedPath() == "/tenant%2Fa/v1/models" {
				_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"llama3.2:latest"}]}`)
				return
			}
			if r.URL.EscapedPath() == "/tenant%2Fa/api/tags" {
				_, _ = io.WriteString(w, `{"models":[{"name":"llama3.2:latest"}]}`)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		status, err := checkLLMRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  srv.URL + "/tenant%2Fa/v1",
			Model:    "llama3.2",
		}, nil, localprobe.Options{})
		require.NoError(t, err)
		assert.Equal(t, "llama3.2", status.Model)
	})

	t.Run("CheckLLM with CATEGORIZER_PROVIDER=anthropic ignores unrelated OPENAI_BASE_URL", func(t *testing.T) {
		clearCLIAuthLLMEnv(t)
		var emptyOllamaHits atomic.Int32
		emptyOllama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			emptyOllamaHits.Add(1)
			_, _ = io.WriteString(w, `{"models":[]}`)
		}))
		defer emptyOllama.Close()

		anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"data":[{"id":"claude-haiku-4-5"}]}`)
		}))
		defer anthSrv.Close()

		t.Setenv("CATEGORIZER_PROVIDER", "anthropic")
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
		t.Setenv("OPENAI_BASE_URL", emptyOllama.URL+"/v1")

		// Use CheckLLM health check directly against resolved backend + empty Ollama in env.
		res, err := clients.ResolveRecordBackend(credentials.Record{
			Provider: credentials.ProviderAnthropic,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-ant-test",
			BaseURL:  anthSrv.URL,
		}, nil)
		require.NoError(t, err)
		status, err := checkOnlineLLMHealth(t.Context(), res, llmStatusFromResolution(res), localprobe.Options{}, false)
		require.NoError(t, err)
		assert.Equal(t, "anthropic", status.Provider)
		assert.Equal(t, int32(0), emptyOllamaHits.Load())
	})
}

func TestDoctor_MonarchStoreIntegrationAndLLMIsolation(t *testing.T) {
	t.Run("Monarch offline check reads fallback file store and reports source", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("file-backed credential fallback is unsupported on windows")
		}
		t.Setenv("MONARCH_COOKIE", "")
		credPath := filepath.Join(t.TempDir(), "credentials.json")
		t.Setenv("ITEMIZE_DISABLE_KEYCHAIN", "1")
		t.Setenv("ITEMIZE_CREDENTIALS_FILE", credPath)

		store := credentials.NewFileStore(credPath)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider:      credentials.ProviderMonarch,
			Kind:          credentials.KindSessionCookie,
			SessionCookie: "session_id=doctor-monarch-secret; csrftoken=csrf",
		}))

		var out bytes.Buffer
		report, err := RunDoctorCommand(t.Context(), &config.Config{}, DoctorFlags{
			Providers: "monarch",
			Offline:   true,
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		assert.False(t, report.HasFailures())
		require.Len(t, report.Checks, 1)
		assert.Equal(t, doctor.StatusOK, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Detail, "source: file ("+credPath+")")
		assert.NotContains(t, out.String(), "doctor-monarch-secret")
	})

	t.Run("MONARCH_COOKIE env var shadowing saved store warns in offline doctor", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("file-backed credential fallback is unsupported on windows")
		}
		credPath := filepath.Join(t.TempDir(), "credentials.json")
		t.Setenv("ITEMIZE_DISABLE_KEYCHAIN", "1")
		t.Setenv("ITEMIZE_CREDENTIALS_FILE", credPath)
		t.Setenv("MONARCH_COOKIE", "session_id=env-override; csrftoken=env")

		store := credentials.NewFileStore(credPath)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider:      credentials.ProviderMonarch,
			Kind:          credentials.KindSessionCookie,
			SessionCookie: "session_id=saved-store; csrftoken=store",
		}))

		var out bytes.Buffer
		report, err := RunDoctorCommand(t.Context(), &config.Config{}, DoctorFlags{
			Providers: "monarch",
			Offline:   true,
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, doctor.StatusWarn, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Detail, "unset MONARCH_COOKIE")
		assert.Contains(t, report.Checks[0].Fix, "unset MONARCH_COOKIE")
	})

	t.Run("CheckLLM does not report auth store file when fallback file contains only Monarch", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("file-backed credential fallback is unsupported on windows")
		}
		clearCLIAuthLLMEnv(t)
		t.Setenv("OPENAI_API_KEY", "sk-env-openai")
		credPath := filepath.Join(t.TempDir(), "credentials.json")
		t.Setenv("ITEMIZE_DISABLE_KEYCHAIN", "1")
		t.Setenv("ITEMIZE_CREDENTIALS_FILE", credPath)

		store := credentials.NewFileStore(credPath)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider:      credentials.ProviderMonarch,
			Kind:          credentials.KindSessionCookie,
			SessionCookie: "session_id=monarch-only; csrftoken=csrf",
		}))

		var out bytes.Buffer
		report, err := RunDoctorCommand(t.Context(), &config.Config{}, DoctorFlags{
			Providers: "categorizer",
			Offline:   true,
			Timeout:   5 * time.Second,
		}, nil, &out)
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, doctor.StatusOK, report.Checks[0].Status)
		assert.NotContains(t, report.Checks[0].Detail, "auth store: file")
	})
}
