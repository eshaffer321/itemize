package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadFromEnv_HomeDepot(t *testing.T) {
	t.Setenv("HOMEDEPOT_LOOKBACK_DAYS", "30")
	t.Setenv("HOMEDEPOT_MAX_ORDERS", "5")
	t.Setenv("HOMEDEPOT_COOKIE_FILE", "/tmp/hd-cookies.json")

	cfg := LoadFromEnv()
	hd := cfg.Providers.HomeDepot
	assert.True(t, hd.IsEnabled())
	assert.Equal(t, 30, hd.LookbackDays)
	assert.Equal(t, 5, hd.MaxOrders)
	assert.Equal(t, "/tmp/hd-cookies.json", hd.CookieFile)
}

func TestHomeDepotConfig_IsEnabledDefaultsTrue(t *testing.T) {
	assert.True(t, HomeDepotConfig{}.IsEnabled())
	off := false
	assert.False(t, HomeDepotConfig{Enabled: &off}.IsEnabled())
}

func TestHomeDepotConfig_RateLimitDuration(t *testing.T) {
	d, err := HomeDepotConfig{}.RateLimitDuration()
	require.NoError(t, err)
	assert.Zero(t, d, "empty means provider default")

	d, err = HomeDepotConfig{RateLimit: "2s"}.RateLimitDuration()
	require.NoError(t, err)
	assert.Equal(t, 2*time.Second, d)

	_, err = HomeDepotConfig{RateLimit: "fast"}.RateLimitDuration()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "providers.homedepot.rate_limit")

	_, err = HomeDepotConfig{RateLimit: "-1s"}.RateLimitDuration()
	require.Error(t, err)
}

func TestLoad_HomeDepotYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
providers:
  homedepot:
    enabled: false
    rate_limit: 3s
    lookback_days: 21
    max_orders: 4
    cookie_file: /tmp/hd.json
    owner: Shared
`), 0o600))
	cfg, err := loadRaw(path)
	require.NoError(t, err)
	hd := cfg.Providers.HomeDepot
	assert.False(t, hd.IsEnabled())
	assert.Equal(t, "3s", hd.RateLimit)
	assert.Equal(t, 21, hd.LookbackDays)
	assert.Equal(t, 4, hd.MaxOrders)
	assert.Equal(t, "/tmp/hd.json", hd.CookieFile)
	assert.Equal(t, "Shared", cfg.ResolveTargetOwner("homedepot", "", false))
	assert.Contains(t, cfg.ConfiguredOwners(), OwnerConfigEntry{Provider: "homedepot", Owner: "Shared"})
}

func TestLoadOrEnv_HomeDepotCookieFileEnvFillsUnsetConfig(t *testing.T) {
	testenv.Isolate(t)
	t.Setenv("HOMEDEPOT_COOKIE_FILE", " /tmp/env.json ")
	path := filepath.Join(t.TempDir(), "config.yaml")

	require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
	assert.Equal(t, "/tmp/env.json", LoadOrEnv_WithPath(path).Providers.HomeDepot.CookieFile)

	require.NoError(t, os.WriteFile(path, []byte("providers:\n  homedepot:\n    cookie_file: /tmp/yaml.json\n"), 0o600))
	assert.Equal(t, "/tmp/yaml.json", LoadOrEnv_WithPath(path).Providers.HomeDepot.CookieFile)
}
