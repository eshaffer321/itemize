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
	"sync/atomic"
	"testing"
	"time"

	targetgo "github.com/daslicious/target-go"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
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
	assert.Equal(t, 3, decoded.Summary.Skipped) // Costco, Walmart, Amazon not configured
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

	t.Run("invalid OPENAI_BASE_URL and unknown provider surface FixHint through doctor", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEY", "")
		t.Setenv("OPENAI_APIKEY", "")
		t.Setenv("OPENAI_BASE_URL", "")
		t.Setenv("ANTHROPIC_API_KEY", "")
		t.Setenv("CLAUDE_API_KEY", "")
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
			Categorizer: config.CategorizerConfig{Provider: "gemini"},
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
			"CATEGORIZER_PROVIDER", "CLAUDE_CLI_BINARY", "CLAUDE_CLI_MODEL",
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
}
