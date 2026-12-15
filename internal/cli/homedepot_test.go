package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

func TestNewHomeDepotProvider_ErrorsOmitCookiePath(t *testing.T) {
	secretDir := filepath.Join(t.TempDir(), "secret-username")
	cfg := &config.Config{}
	cfg.Providers.HomeDepot.CookieFile = filepath.Join(secretDir, "cookies.json")

	_, err := NewHomeDepotProviderWithLogger(cfg, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-username", "cookie paths must not reach telemetry")
	assert.Contains(t, err.Error(), "cookie file not found")
}

func TestNewHomeDepotProvider_InvalidCookieContentOmitted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cookies.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"not":"SECRET-COOKIE-VALUE"`), 0o600))
	cfg := &config.Config{}
	cfg.Providers.HomeDepot.CookieFile = path

	_, err := NewHomeDepotProviderWithLogger(cfg, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "SECRET-COOKIE-VALUE")
	assert.NotContains(t, err.Error(), path)
}

func TestNewHomeDepotProvider_InvalidRateLimit(t *testing.T) {
	cfg := &config.Config{}
	cfg.Providers.HomeDepot.RateLimit = "soon"
	_, err := NewHomeDepotProviderWithLogger(cfg, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rate_limit")
}

func TestHasHomeDepotCredentials_UsesConfiguredCookieFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := &config.Config{}
	ok, detail := HasHomeDepotCredentials(cfg)
	assert.False(t, ok)
	assert.Contains(t, detail, filepath.Join("~", ".homedepot-api", "cookies.json"))

	path := filepath.Join(t.TempDir(), "hd.json")
	require.NoError(t, os.WriteFile(path, []byte("[]"), 0o600))
	cfg.Providers.HomeDepot.CookieFile = path
	ok, _ = HasHomeDepotCredentials(cfg)
	assert.True(t, ok)
}

func TestServeProviderFactory_IncludesHomeDepot(t *testing.T) {
	factory := newServeProviderFactory(nil)
	_, ok := factory["homedepot"]
	assert.True(t, ok, "POST /api/sync with provider=homedepot must be accepted")

	cfg := &config.Config{}
	cfg.Providers.HomeDepot.CookieFile = filepath.Join(t.TempDir(), "missing.json")
	_, err := factory["homedepot"](context.Background(), cfg, "", false)
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "cookie file not found"))
}

func TestProviderCookieFile(t *testing.T) {
	cfg := &config.Config{}
	cfg.Providers.Amazon.CookieFile = "/a.json"
	cfg.Providers.HomeDepot.CookieFile = "/hd.json"
	assert.Equal(t, "/hd.json", targets.FixCookieFile(cfg, "homedepot"))
	assert.Equal(t, "/a.json", targets.FixCookieFile(cfg, "amazon"))
	assert.Equal(t, "", targets.FixCookieFile(nil, "homedepot"))
}
