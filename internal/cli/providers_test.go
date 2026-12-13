package cli

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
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

	provider, err := NewCostcoProviderWithLogger(&config.Config{}, nil)

	require.Error(t, err)
	assert.Nil(t, provider)
	assert.ErrorIs(t, err, ErrProviderNotConfigured)
}

func TestNewCostcoProviderWithLogger_MissingSavedConfigFallsBackToAppConfig(t *testing.T) {
	t.Setenv("COSTCO_TEST_CONFIG_PATH", t.TempDir())
	cfg := &config.Config{}
	cfg.Providers.Costco.Email = "member@example.com"
	cfg.Providers.Costco.WarehouseNumber = "847"

	provider, err := NewCostcoProviderWithLogger(cfg, nil)

	require.NoError(t, err)
	require.NotNil(t, provider)
	assert.Equal(t, "costco", provider.Name())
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

	hasCostco, detail := HasCostcoCredentials(&config.Config{})
	assert.False(t, hasCostco)
	assert.Contains(t, detail, "not found")

	cfgWithCostco := &config.Config{}
	cfgWithCostco.Providers.Costco.Email = "member@example.com"
	hasCostco, _ = HasCostcoCredentials(cfgWithCostco)
	assert.True(t, hasCostco)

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
		wantOK         bool
		wantDetailPart string
		wantFix        string
	}{
		{
			name:           "missing file",
			setup:          func(_ *testing.T, _ string) {},
			wantOK:         false,
			wantDetailPart: "not found",
			wantFix:        "itemize connect walmart",
		},
		{
			name: "empty file",
			setup: func(t *testing.T, cookiePath string) {
				require.NoError(t, os.MkdirAll(filepath.Dir(cookiePath), 0o700))
				require.NoError(t, os.WriteFile(cookiePath, nil, 0o600))
			},
			wantOK:         false,
			wantDetailPart: "is empty",
			wantFix:        "itemize connect walmart",
		},
		{
			name: "non-regular directory",
			setup: func(t *testing.T, cookiePath string) {
				require.NoError(t, os.MkdirAll(cookiePath, 0o700))
			},
			wantOK:         false,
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
			wantOK:         false,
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
			wantOK:         false,
			wantDetailPart: "is a symlink",
			wantFix:        "remove or move " + wantDisplay + " aside, then run 'itemize connect walmart'",
		},
		{
			name: "valid regular file",
			setup: func(t *testing.T, cookiePath string) {
				require.NoError(t, os.MkdirAll(filepath.Dir(cookiePath), 0o700))
				require.NoError(t, os.WriteFile(cookiePath, []byte(`{"cookies":{"CID":{"value":"c"}}}`), 0o600))
			},
			wantOK:         true,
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

			ok, detail, fix := inspectWalmartCredentials()
			assert.Equal(t, tc.wantOK, ok)
			assert.Contains(t, detail, tc.wantDetailPart)
			assert.Equal(t, tc.wantFix, fix)

			// Verify offline doctor mirrors the exact same status, detail, and fix hint.
			outcome := checkWalmartDoctor(t.Context(), &config.Config{}, true, nil)
			if tc.wantOK {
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
