package cli

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestListAmazonAccounts_ReturnsAmazonGoCookieAccounts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".amazon-go")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cookies-amazon-wife.json"), []byte("x"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cookies-amazon-me.json"), []byte("x"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cookies.json"), []byte("x"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "not-a-profile.txt"), []byte("x"), 0o600))
	cfg := &config.Config{}

	accounts, err := ListAmazonAccounts(cfg)
	require.NoError(t, err)

	assert.Equal(t, []string{"amazon-me", "amazon-wife"}, accounts, "should list only amazon-go account cookie files")
}

func TestListAmazonAccounts_MissingDirReturnsEmptyNotError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := &config.Config{}

	accounts, err := ListAmazonAccounts(cfg)

	require.NoError(t, err, "an amazon-go cookie dir that was never created is a normal first-run state, not an error")
	assert.Empty(t, accounts)
}

func TestResolveAmazonAccount_UsesSinglePositionalAccount(t *testing.T) {
	cfg := &config.Config{}
	account, err := ResolveAmazonAccount(cfg, "", []string{"amazon-wife"})

	require.NoError(t, err)
	assert.Equal(t, "amazon-wife", account)
}

func TestResolveAmazonAccount_RejectsUnexpectedExtraArgs(t *testing.T) {
	cfg := &config.Config{}
	_, err := ResolveAmazonAccount(cfg, "", []string{"amazon-wife", "extra"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected arguments")
	assert.Contains(t, err.Error(), "-account amazon-wife")
}

func TestResolveAmazonSetupAccount_RequiresExplicitAccount(t *testing.T) {
	account, err := ResolveAmazonSetupAccount("", nil)

	require.Error(t, err)
	assert.Empty(t, account)
	assert.Contains(t, err.Error(), "requires -account")
}

func TestResolveAmazonSetupAccount_AcceptsFlagOrPositionalName(t *testing.T) {
	account, err := ResolveAmazonSetupAccount("wife", nil)
	require.NoError(t, err)
	assert.Equal(t, "wife", account)

	account, err = ResolveAmazonSetupAccount("", []string{"wife"})
	require.NoError(t, err)
	assert.Equal(t, "wife", account)
}

func TestResolveAmazonAccount_FlagBeatsConfig(t *testing.T) {
	cfg := &config.Config{}
	cfg.Providers.Amazon.AccountName = "from-config"

	account, err := ResolveAmazonAccount(cfg, "from-flag", nil)

	require.NoError(t, err)
	assert.Equal(t, "from-flag", account)
}

func TestResolveAmazonAccount_RejectsPositionalAccountWhenFlagSet(t *testing.T) {
	cfg := &config.Config{}
	_, err := ResolveAmazonAccount(cfg, "from-flag", []string{"from-positional"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "use either -account or a positional account")
}

func TestNewCostcoProviderWithLogger_MissingSavedConfigReturnsNotConfigured(t *testing.T) {
	t.Setenv("COSTCO_TEST_CONFIG_PATH", t.TempDir())
	t.Setenv("COSTCO_EMAIL", "")
	t.Setenv("COSTCO_WAREHOUSE", "")

	provider, err := NewCostcoProviderWithLogger(&config.Config{}, nil, "")

	require.Error(t, err)
	assert.Nil(t, provider)
	assert.ErrorIs(t, err, ErrProviderNotConfigured)
}

func TestNewCostcoProviderWithLogger_EmailAloneIsNotConfigured(t *testing.T) {
	testenv.Isolate(t)
	t.Setenv("COSTCO_TEST_CONFIG_PATH", t.TempDir())
	cfg := &config.Config{}
	cfg.Providers.Costco.Email = "member@example.com"
	cfg.Providers.Costco.WarehouseNumber = "847"

	provider, err := NewCostcoProviderWithLogger(cfg, nil, "")

	assert.ErrorIs(t, err, ErrProviderNotConfigured)
	assert.Nil(t, provider)
}

func TestListAllAmazonAccounts_IncludesDefaultWhenPresent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".amazon-go")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cookies.json"), []byte(`[{"name":"session-id"}]`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cookies-wife.json"), []byte(`[{"name":"session-id"}]`), 0o600))

	accounts, err := ListAllAmazonAccounts(&config.Config{})
	require.NoError(t, err)
	assert.Equal(t, []string{"", "wife"}, accounts)
}

func TestHasWalmartAndAmazonAndCostcoCredentials(t *testing.T) {
	testenv.Isolate(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("COSTCO_TEST_CONFIG_PATH", filepath.Join(home, ".costco"))
	t.Setenv("COSTCO_EMAIL", "")

	hasWalmart, detail := HasWalmartCredentials()
	assert.False(t, hasWalmart)
	assert.Contains(t, detail, "cookies.json not found")

	require.NoError(t, os.MkdirAll(filepath.Join(home, ".walmart-api"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".walmart-api", "cookies.json"), []byte(`[]`), 0o600))
	hasWalmart, _ = HasWalmartCredentials()
	assert.True(t, hasWalmart)

	hasCostco, detail := HasCostcoCredentials(&config.Config{}, "")
	assert.False(t, hasCostco)
	assert.Contains(t, detail, "not found")

	cfgWithCostco := &config.Config{}
	cfgWithCostco.Providers.Costco.Email = "member@example.com"
	hasCostco, _ = HasCostcoCredentials(cfgWithCostco, "")
	assert.False(t, hasCostco)

	hasAmazon, detail := HasAmazonCredentials(&config.Config{}, "wife")
	assert.False(t, hasAmazon)
	assert.Contains(t, detail, "cookies-wife.json not found")

	require.NoError(t, os.MkdirAll(filepath.Join(home, ".amazon-go"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".amazon-go", "cookies-wife.json"), []byte(`[{"name":"x"}]`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".amazon-go", "cookies-wife.bak.json"), []byte(`[{"name":"x"}]`), 0o600))
	hasAmazon, _ = HasAmazonCredentials(&config.Config{}, "wife")
	assert.True(t, hasAmazon)

	// Backup file with dot must be ignored by ListAmazonAccounts, and path traversal rejected
	listed, err := ListAmazonAccounts(&config.Config{})
	require.NoError(t, err)
	assert.Equal(t, []string{"wife"}, listed)

	_, err = ResolveAmazonCookiePath(&config.Config{}, "../traversal")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid Amazon account name")

	// NewAmazonProviderExact keeps "" distinct from AccountName and ignores CookieFile when account != ""
	cfgWithEnv := &config.Config{}
	cfgWithEnv.Providers.Amazon.AccountName = "wife"
	cfgWithEnv.Providers.Amazon.CookieFile = "/tmp/custom.json"
	exactDefault, err := NewAmazonProviderExact(cfgWithEnv, nil, "")
	require.NoError(t, err)
	assert.NotNil(t, exactDefault)
	exactNamed, err := NewAmazonProviderExact(cfgWithEnv, nil, "personal")
	require.NoError(t, err)
	assert.NotNil(t, exactNamed)

	// Configured ~/ cookie_file expands consistently across ResolveAmazonCookiePath,
	// ListAllAmazonAccounts discovery, and NewAmazonProviderExact provider loading.
	cfgTilde := &config.Config{}
	cfgTilde.Providers.Amazon.CookieFile = "~/custom-amazon.json"
	resolvedTilde, err := ResolveAmazonCookiePath(cfgTilde, "")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, "custom-amazon.json"), resolvedTilde)
	resolvedNamed, err := ResolveAmazonCookiePath(cfgTilde, "wife")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".amazon-go", "cookies-wife.json"), resolvedNamed)

	// Create a valid cookie snapshot at ~/custom-amazon.json and verify discovery + provider load via HealthCheck.
	tildeSnapshot := `{"cookies":[` +
		`{"name":"session-id","value":"tilde-custom-session","domain":".amazon.com","path":"/"},` +
		`{"name":"at-main","value":"tilde-custom-at","domain":".amazon.com","path":"/"},` +
		`{"name":"ubid-main","value":"tilde-custom-ubid","domain":".amazon.com","path":"/"},` +
		`{"name":"session-token","value":"tilde-custom-token","domain":".amazon.com","path":"/"}` +
		`]}`
	require.NoError(t, os.WriteFile(resolvedTilde, []byte(tildeSnapshot), 0o600))
	allAccounts, err := ListAllAmazonAccounts(cfgTilde)
	require.NoError(t, err)
	assert.Contains(t, allAccounts, "", "ListAllAmazonAccounts must discover unnamed account via expanded ~/ cookie_file")
	hasCreds, detail := HasAmazonCredentials(cfgTilde, "")
	assert.True(t, hasCreds, detail)

	var capturedCookieHeader string
	origTransport := http.DefaultTransport
	http.DefaultTransport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		capturedCookieHeader = req.Header.Get("Cookie")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("<html><head><title>Your Orders</title></head><body>Your Orders</body></html>")),
			Request:    req,
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = origTransport })

	exactTilde, err := NewAmazonProviderExact(cfgTilde, nil, "")
	require.NoError(t, err)
	require.NotNil(t, exactTilde)
	require.NoError(t, exactTilde.HealthCheck(t.Context()))
	assert.Contains(t, capturedCookieHeader, "session-id=tilde-custom-session")
	assert.Contains(t, capturedCookieHeader, "at-main=tilde-custom-at")

	// Named account "wife" must NOT inherit ~/custom-amazon.json; its own cookies-wife.json lacks essential cookies.
	capturedCookieHeader = ""
	exactWifeWithTildeCfg, err := NewAmazonProviderExact(cfgTilde, nil, "wife")
	require.NoError(t, err)
	require.Error(t, exactWifeWithTildeCfg.HealthCheck(t.Context()))
	assert.Empty(t, capturedCookieHeader, "named account must not load unnamed cfg.CookieFile")
}

func TestNewWalmartProviderWithLogger_UsesIsolatedCookieSnapshot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	cookieDir := filepath.Join(home, ".walmart-api")
	cookiePath := filepath.Join(cookieDir, "cookies.json")
	require.NoError(t, os.MkdirAll(cookieDir, 0o700))
	snapJSON := `{"cookies":{"CID":{"value":"c1","essential":true},"SPID":{"value":"s1","essential":true},"auth":{"value":"a1","essential":true}},"request_profile":{"headers":{"user-agent":"Mozilla/5.0 Test"}}}`
	require.NoError(t, os.WriteFile(cookiePath, []byte(snapJSON), 0o600))

	var capturedCookieHeader string
	origTransport := http.DefaultTransport
	http.DefaultTransport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		capturedCookieHeader = req.Header.Get("Cookie")
		// Simulate disconnect removing cookies.json while the request is in flight.
		_ = os.Remove(cookiePath)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"data":{"orderHistoryV2":{"pageInfo":{},"orderGroups":[]}}}`)),
			Request:    req,
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = origTransport })

	provider, err := NewWalmartProviderWithLogger(&config.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	require.NotNil(t, provider)

	require.NoError(t, provider.HealthCheck(t.Context()))
	assert.Contains(t, capturedCookieHeader, "CID=c1")
	assert.Contains(t, capturedCookieHeader, "SPID=s1")
	assert.Contains(t, capturedCookieHeader, "auth=a1")

	_, statErr := os.Stat(cookiePath)
	assert.True(t, errors.Is(statErr, os.ErrNotExist), "NewWalmartProviderWithLogger must isolate temp cookie snapshots so in-flight calls never resurrect deleted cookies.json")

	// Subsequent call observes the missing cookie file cleanly with connect guidance.
	err = provider.HealthCheck(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "itemize connect walmart")
}

func TestInspectWalmartCredentials_DiagnosticsAndFixHints(t *testing.T) {
	wantDisplay := filepath.Join("~", ".walmart-api", "cookies.json")
	tests := []struct {
		name           string
		setup          func(t *testing.T, cookiePath string)
		skipOnWindows  bool
		wantValid      bool
		wantConfigured bool
		wantDetailPart string
		wantFix        string
	}{
		{
			name:           "missing file",
			setup:          func(_ *testing.T, _ string) {},
			wantValid:      false,
			wantConfigured: false,
			wantDetailPart: "not found",
			wantFix:        "itemize connect walmart",
		},
		{
			name: "empty file",
			setup: func(t *testing.T, cookiePath string) {
				require.NoError(t, os.MkdirAll(filepath.Dir(cookiePath), 0o700))
				require.NoError(t, os.WriteFile(cookiePath, nil, 0o600))
			},
			wantValid:      false,
			wantConfigured: false,
			wantDetailPart: "is empty",
			wantFix:        "itemize connect walmart",
		},
		{
			name: "non-regular directory",
			setup: func(t *testing.T, cookiePath string) {
				require.NoError(t, os.MkdirAll(cookiePath, 0o700))
			},
			wantValid:      false,
			wantConfigured: true,
			wantDetailPart: "is not a regular file",
			wantFix:        "remove or move " + wantDisplay + " aside, then run 'itemize connect walmart'",
		},
		{
			name: "oversized file over 4 MiB",
			setup: func(t *testing.T, cookiePath string) {
				require.NoError(t, os.MkdirAll(filepath.Dir(cookiePath), 0o700))
				oversized := make([]byte, connectadapter.MaxWalmartCookieFileBytes+1)
				require.NoError(t, os.WriteFile(cookiePath, oversized, 0o600))
			},
			wantValid:      false,
			wantConfigured: true,
			wantDetailPart: "exceeds maximum size",
			wantFix:        "remove " + wantDisplay + ", then run 'itemize connect walmart'",
		},
		{
			name: "symlink cookie file",
			setup: func(t *testing.T, cookiePath string) {
				require.NoError(t, os.MkdirAll(filepath.Dir(cookiePath), 0o700))
				realFile := filepath.Join(t.TempDir(), "real.json")
				require.NoError(t, os.WriteFile(realFile, []byte(`{"cookies":{"CID":{"value":"c"}}}`), 0o600))
				require.NoError(t, os.Symlink(realFile, cookiePath))
			},
			skipOnWindows:  true,
			wantValid:      false,
			wantConfigured: true,
			wantDetailPart: "is a symlink",
			wantFix:        "remove or move " + wantDisplay + " aside, then run 'itemize connect walmart'",
		},
		{
			name: "valid regular file",
			setup: func(t *testing.T, cookiePath string) {
				require.NoError(t, os.MkdirAll(filepath.Dir(cookiePath), 0o700))
				require.NoError(t, os.WriteFile(cookiePath, []byte(`{"cookies":{"CID":{"value":"c"}}}`), 0o600))
			},
			wantValid:      true,
			wantConfigured: true,
			wantDetailPart: wantDisplay,
			wantFix:        "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipOnWindows && runtime.GOOS == "windows" {
				t.Skip("symlink test runs on POSIX")
			}
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)

			cookiePath := filepath.Join(home, ".walmart-api", "cookies.json")
			tc.setup(t, cookiePath)

			st := inspectWalmartCredentials()
			assert.Equal(t, tc.wantValid, st.valid)
			assert.Equal(t, tc.wantConfigured, st.configured)
			assert.Contains(t, st.detail, tc.wantDetailPart)
			assert.Equal(t, tc.wantFix, st.fix)

			hasCreds, hasDetail := HasWalmartCredentials()
			assert.Equal(t, tc.wantConfigured, hasCreds)
			assert.Contains(t, hasDetail, tc.wantDetailPart)

			// Verify offline doctor mirrors the exact same status, detail, and fix hint.
			outcome := checkWalmartDoctor(t.Context(), &config.Config{}, true, nil)
			if tc.wantValid {
				assert.Equal(t, doctor.StatusOK, outcome.Status)
				assert.Contains(t, outcome.Detail, tc.wantDetailPart)
				assert.Empty(t, outcome.Fix)
			} else {
				assert.Equal(t, doctor.StatusFail, outcome.Status)
				assert.Contains(t, outcome.Detail, tc.wantDetailPart)
				assert.Equal(t, tc.wantFix, outcome.Fix)
			}
		})
	}
}

func TestRunDoctorCommand_WalmartBrokenCookiePathsFailLoudlyWithFixHints(t *testing.T) {
	wantDisplay := filepath.Join("~", ".walmart-api", "cookies.json")
	cases := []struct {
		name               string
		setup              func(t *testing.T, cookiePath string)
		skipOnWindows      bool
		wantUnfilteredStat doctor.Status
		wantExplicitStat   doctor.Status
		wantDetailPart     string
		wantExplicitFix    string
	}{
		{
			name:               "missing file stays skipped when unfiltered",
			setup:              func(_ *testing.T, _ string) {},
			wantUnfilteredStat: doctor.StatusSkip,
			wantExplicitStat:   doctor.StatusFail,
			wantDetailPart:     "not found",
			wantExplicitFix:    "itemize connect walmart",
		},
		{
			name: "empty file stays skipped when unfiltered",
			setup: func(t *testing.T, cookiePath string) {
				require.NoError(t, os.MkdirAll(filepath.Dir(cookiePath), 0o700))
				require.NoError(t, os.WriteFile(cookiePath, nil, 0o600))
			},
			wantUnfilteredStat: doctor.StatusSkip,
			wantExplicitStat:   doctor.StatusFail,
			wantDetailPart:     "is empty",
			wantExplicitFix:    "itemize connect walmart",
		},
		{
			name: "symlink fails loudly in both unfiltered and explicit doctor with move/remove hint",
			setup: func(t *testing.T, cookiePath string) {
				require.NoError(t, os.MkdirAll(filepath.Dir(cookiePath), 0o700))
				realFile := filepath.Join(t.TempDir(), "real.json")
				require.NoError(t, os.WriteFile(realFile, []byte(`{"cookies":{"CID":{"value":"c"}}}`), 0o600))
				require.NoError(t, os.Symlink(realFile, cookiePath))
			},
			skipOnWindows:      true,
			wantUnfilteredStat: doctor.StatusFail,
			wantExplicitStat:   doctor.StatusFail,
			wantDetailPart:     "is a symlink",
			wantExplicitFix:    "remove or move " + wantDisplay + " aside, then run 'itemize connect walmart'",
		},
		{
			name: "non-regular directory fails loudly in both unfiltered and explicit doctor with move/remove hint",
			setup: func(t *testing.T, cookiePath string) {
				require.NoError(t, os.MkdirAll(cookiePath, 0o700))
			},
			wantUnfilteredStat: doctor.StatusFail,
			wantExplicitStat:   doctor.StatusFail,
			wantDetailPart:     "is not a regular file",
			wantExplicitFix:    "remove or move " + wantDisplay + " aside, then run 'itemize connect walmart'",
		},
		{
			name: "oversized file fails loudly in both unfiltered and explicit doctor with remove hint",
			setup: func(t *testing.T, cookiePath string) {
				require.NoError(t, os.MkdirAll(filepath.Dir(cookiePath), 0o700))
				oversized := make([]byte, connectadapter.MaxWalmartCookieFileBytes+1)
				require.NoError(t, os.WriteFile(cookiePath, oversized, 0o600))
			},
			wantUnfilteredStat: doctor.StatusFail,
			wantExplicitStat:   doctor.StatusFail,
			wantDetailPart:     "exceeds maximum size",
			wantExplicitFix:    "remove " + wantDisplay + ", then run 'itemize connect walmart'",
		},
	}

	findWalmartCheck := func(t *testing.T, rep doctor.Report) doctor.CheckResult {
		t.Helper()
		for _, c := range rep.Checks {
			if c.Key == targets.ProviderWalmart {
				return c
			}
		}
		t.Fatalf("walmart check missing from doctor report: %+v", rep.Checks)
		return doctor.CheckResult{}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipOnWindows && runtime.GOOS == "windows" {
				t.Skip("symlink test runs on POSIX")
			}
			testenv.Isolate(t)
			tmpDir := t.TempDir()
			home := filepath.Join(tmpDir, "home")
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("ITEMIZE_TARGET_DIR", filepath.Join(tmpDir, "target"))
			t.Setenv("COSTCO_TEST_CONFIG_PATH", filepath.Join(tmpDir, "costco"))

			cookiePath := filepath.Join(home, ".walmart-api", "cookies.json")
			tc.setup(t, cookiePath)

			cfg := &config.Config{
				Storage: config.StorageConfig{DatabasePath: filepath.Join(tmpDir, "test.db")},
				Monarch: config.MonarchConfig{Cookie: "session_id=abc; csrftoken=def"},
				OpenAI:  config.OpenAIConfig{APIKey: "sk-test", Model: "gpt-6-luna"},
			}

			// 1. Unfiltered `itemize doctor -offline`
			repUnfiltered, err := RunDoctorCommand(t.Context(), cfg, DoctorFlags{
				Offline: true,
				Timeout: 5 * time.Second,
			}, nil, io.Discard)
			require.NoError(t, err)
			wUnf := findWalmartCheck(t, repUnfiltered)
			assert.Equal(t, tc.wantUnfilteredStat, wUnf.Status)
			assert.Contains(t, wUnf.Detail, tc.wantDetailPart)
			if tc.wantUnfilteredStat == doctor.StatusFail {
				assert.True(t, repUnfiltered.HasFailures(), "broken Walmart cookie path must fail unfiltered doctor")
				assert.Equal(t, tc.wantExplicitFix, wUnf.Fix)
			} else {
				assert.False(t, repUnfiltered.HasFailures())
				assert.Empty(t, wUnf.Fix)
			}

			// 2. Explicit `itemize doctor -offline -providers walmart`
			repExplicit, err := RunDoctorCommand(t.Context(), cfg, DoctorFlags{
				Offline:   true,
				Providers: "walmart",
				Timeout:   5 * time.Second,
			}, nil, io.Discard)
			require.NoError(t, err)
			wExp := findWalmartCheck(t, repExplicit)
			assert.Equal(t, tc.wantExplicitStat, wExp.Status)
			assert.Contains(t, wExp.Detail, tc.wantDetailPart)
			assert.Equal(t, tc.wantExplicitFix, wExp.Fix)
			assert.True(t, repExplicit.HasFailures())
		})
	}

	// Verify classifyCLIError also emits actionable Walmart cookie fix hints for `itemize walmart -json`.
	t.Run("classifyCLIError emits actionable fix hints for broken Walmart cookie errors", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)

		symErr := classifyCLIError(connectadapter.ErrWalmartCookieSymlink, targets.ProviderWalmart, "", "", "sync")
		require.NotNil(t, symErr)
		assert.Equal(t, "provider_auth", symErr.Kind)
		assert.Equal(t, "remove or move "+wantDisplay+" aside, then run 'itemize connect walmart'", symErr.Fix)

		bigErr := classifyCLIError(connectadapter.ErrWalmartCookieTooLarge, targets.ProviderWalmart, "", "", "sync")
		require.NotNil(t, bigErr)
		assert.Equal(t, "provider_auth", bigErr.Kind)
		assert.Equal(t, "remove "+wantDisplay+", then run 'itemize connect walmart'", bigErr.Fix)
	})

	// Verify unfiltered `itemize sync` schedules a broken Walmart path (instead of skipping)
	// and surfaces the actionable FixHint through RunMultiSyncWithDeps.
	t.Run("RunMultiSyncWithDeps runs broken Walmart cookie path and surfaces actionable FixHint", func(t *testing.T) {
		tmpDir := t.TempDir()
		home := filepath.Join(tmpDir, "home")
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("ITEMIZE_TARGET_DIR", filepath.Join(tmpDir, "target"))
		t.Setenv("COSTCO_TEST_CONFIG_PATH", filepath.Join(tmpDir, "costco"))
		t.Setenv("COSTCO_EMAIL", "")

		cookiePath := filepath.Join(home, ".walmart-api", "cookies.json")
		require.NoError(t, os.MkdirAll(cookiePath, 0o700)) // non-regular directory works on all OSes

		res, err := RunMultiSyncWithDeps(t.Context(), &config.Config{}, MultiSyncFlags{DryRun: true}, nil, MultiSyncDeps{
			Discover: DiscoverTargets,
			Preflight: func(_ context.Context) (sync.PreflightSummary, error) {
				return sync.PreflightSummary{TotalCategories: 10, EligibleCategories: 8}, nil
			},
			RunTarget: func(_ context.Context, target targets.Target, _ *sync.TransactionClaims) (*sync.Result, error) {
				assert.Equal(t, targets.ProviderWalmart, target.Provider)
				_, readErr := connectadapter.ReadWalmartCookieSnapshot(cookiePath)
				return nil, readErr
			},
		}, io.Discard)
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.True(t, res.HasTargetFailures(), "broken Walmart cookie path must fail sync rather than skip")
		require.Len(t, res.Targets, 1)
		assert.Equal(t, targets.ProviderWalmart, res.Targets[0].Target.Provider)
		assert.ErrorIs(t, res.Targets[0].Err, connectadapter.ErrWalmartCookieNonRegular)
		assert.Equal(t, "remove or move "+wantDisplay+" aside, then run 'itemize connect walmart'", res.Targets[0].FixHint)
	})

	t.Run("classifyCLIError and RunMultiSyncWithDeps emit actionable fix hints for broken Costco token paths", func(t *testing.T) {
		home := testenv.Isolate(t)

		wantCostcoDisplay := filepath.Join("~", ".costco", "tokens.json")
		symErr := classifyCLIError(connectadapter.ErrCostcoTokenSymlink, targets.ProviderCostco, "", "", "sync")
		require.NotNil(t, symErr)
		assert.Equal(t, "provider_auth", symErr.Kind)
		assert.Equal(t, "remove or move "+wantCostcoDisplay+" aside, then run 'itemize connect costco'", symErr.Fix)

		bigErr := classifyCLIError(connectadapter.ErrCostcoTokenTooLarge, targets.ProviderCostco, "", "", "sync")
		require.NotNil(t, bigErr)
		assert.Equal(t, "provider_auth", bigErr.Kind)
		assert.Equal(t, "remove "+wantCostcoDisplay+", then run 'itemize connect costco'", bigErr.Fix)

		// Unfiltered sync schedules a non-regular ~/.costco/tokens.json directory instead of skipping.
		tokenPath := filepath.Join(home, ".costco", "tokens.json")
		require.NoError(t, os.MkdirAll(tokenPath, 0o700))

		res, err := RunMultiSyncWithDeps(t.Context(), &config.Config{}, MultiSyncFlags{DryRun: true}, nil, MultiSyncDeps{
			Discover: DiscoverTargets,
			Preflight: func(_ context.Context) (sync.PreflightSummary, error) {
				return sync.PreflightSummary{TotalCategories: 10, EligibleCategories: 8}, nil
			},
			RunTarget: func(_ context.Context, target targets.Target, _ *sync.TransactionClaims) (*sync.Result, error) {
				assert.Equal(t, targets.ProviderCostco, target.Provider)
				_, provErr := NewCostcoProviderWithLogger(&config.Config{}, nil, target.Account)
				return nil, provErr
			},
		}, io.Discard)
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.True(t, res.HasTargetFailures(), "broken Costco token path must fail sync rather than skip")
		require.Len(t, res.Targets, 1)
		assert.Equal(t, targets.ProviderCostco, res.Targets[0].Target.Provider)
		assert.ErrorIs(t, res.Targets[0].Err, connectadapter.ErrCostcoTokenNonRegular)
		assert.Equal(t, "remove or move "+wantCostcoDisplay+" aside, then run 'itemize connect costco'", res.Targets[0].FixHint)

		// Broken Costco config.json (directory/symlink) is also surfaced loudly with config.json move/remove fix hint.
		require.NoError(t, os.Remove(tokenPath))
		cfgPath := filepath.Join(home, ".costco", "config.json")
		require.NoError(t, os.MkdirAll(cfgPath, 0o700))

		wantCfgDisplay := filepath.Join("~", ".costco", "config.json")
		hasBrokenCfg, brokenCfgDetail := HasCostcoCredentials(&config.Config{}, "")
		assert.True(t, hasBrokenCfg)
		assert.Contains(t, brokenCfgDetail, "not a regular file")

		cfgDoc := checkCostcoDoctor(t.Context(), &config.Config{}, targets.Target{Provider: targets.ProviderCostco}, true, nil)
		assert.Equal(t, doctor.StatusFail, cfgDoc.Status)
		assert.Equal(t, "remove or move "+wantCfgDisplay+" aside, then run 'itemize connect costco'", cfgDoc.Fix)

		_, cfgProvErr := NewCostcoProviderWithLogger(&config.Config{}, nil, "")
		require.ErrorIs(t, cfgProvErr, connectadapter.ErrCostcoConfigNonRegular)
		cfgClassified := classifyCLIError(cfgProvErr, targets.ProviderCostco, "", "", "sync")
		require.NotNil(t, cfgClassified)
		assert.Equal(t, "provider_auth", cfgClassified.Kind)
		assert.Equal(t, "remove or move "+wantCfgDisplay+" aside, then run 'itemize connect costco'", cfgClassified.Fix)

		// Zero-byte tokens.json behaves consistently as empty/unconfigured (matching Connector.Status and Walmart).
		require.NoError(t, os.Remove(cfgPath))
		require.NoError(t, os.WriteFile(tokenPath, nil, 0o600))
		hasEmptyTok, emptyTokDetail := HasCostcoCredentials(&config.Config{}, "")
		assert.False(t, hasEmptyTok)
		assert.Contains(t, emptyTokDetail, "is empty")

		_, emptyProvErr := NewCostcoProviderWithLogger(&config.Config{}, nil, "")
		require.ErrorIs(t, emptyProvErr, ErrProviderNotConfigured)

		emptyDoc := checkCostcoDoctor(t.Context(), &config.Config{}, targets.Target{Provider: targets.ProviderCostco}, true, nil)
		assert.Equal(t, doctor.StatusFail, emptyDoc.Status)
		assert.Contains(t, emptyDoc.Detail, "is empty")
		assert.Equal(t, "itemize connect costco", emptyDoc.Fix)

		// Explicit config.yaml / COSTCO_WAREHOUSE takes precedence over a previously saved default warehouse in config.json.
		require.NoError(t, os.WriteFile(tokenPath, []byte(`{"id_token":"a","refresh_token":"b"}`), 0o600))
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"email":"member@example.com","warehouse_number":"847"}`), 0o600))
		savedCfg, loadErr := InspectCostcoConfig("")
		require.NoError(t, loadErr)
		cfgWithWarehouse := &config.Config{Providers: config.ProvidersConfig{Costco: config.CostcoConfig{WarehouseNumber: "421"}}}
		resolved := connectadapter.ResolveCostcoClientConfig(cfgWithWarehouse, "", "", savedCfg, nil)
		assert.Equal(t, "421", resolved.WarehouseNumber)

		t.Setenv("COSTCO_WAREHOUSE", "555")
		resolvedEnv := connectadapter.ResolveCostcoClientConfig(&config.Config{}, "", "", savedCfg, nil)
		assert.Equal(t, "555", resolvedEnv.WarehouseNumber)

		t.Setenv("COSTCO_WAREHOUSE", "")
		resolvedSaved := connectadapter.ResolveCostcoClientConfig(&config.Config{}, "", "", savedCfg, nil)
		assert.Equal(t, "847", resolvedSaved.WarehouseNumber)

		resolvedDefault := connectadapter.ResolveCostcoClientConfig(&config.Config{}, "", "", nil, nil)
		assert.Equal(t, "847", resolvedDefault.WarehouseNumber)

		prov, provErr := NewCostcoProviderWithLogger(cfgWithWarehouse, nil, "")
		require.NoError(t, provErr)
		require.NotNil(t, prov)
	})
}

func TestCostcoEmailWithoutTokensIsNotConfigured(t *testing.T) {
	home := testenv.Isolate(t)
	cfg := &config.Config{}
	cfg.Providers.Costco.Email = "member@example.com"
	costcoDir := filepath.Join(home, ".costco")
	require.NoError(t, os.MkdirAll(costcoDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(costcoDir, "config.json"), []byte(`{"email":"saved@example.com","warehouse_number":"421"}`), 0o600))

	hasCredentials, _ := HasCostcoCredentials(cfg, "")
	assert.False(t, hasCredentials)
	provider, err := NewCostcoProviderWithLogger(cfg, nil, "")
	assert.Nil(t, provider)
	assert.ErrorIs(t, err, ErrProviderNotConfigured)
}
