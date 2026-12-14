package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/infrastructure/telemetry"
)

const serveTestToken = "serve-token-0123456789"

func TestParseServeFlags_SecurityFlagsAndExplicitTracking(t *testing.T) {
	t.Run("defaults leave Set flags false", func(t *testing.T) {
		f, err := ParseServeFlags(nil, nil)
		require.NoError(t, err)
		assert.Equal(t, api.DefaultHost, f.Host)
		assert.Equal(t, 8080, f.Port)
		assert.False(t, f.HostSet)
		assert.False(t, f.PortSet)
		assert.False(t, f.AllowedOriginsSet)
		assert.Nil(t, f.AllowedOrigins)
		assert.False(t, f.AllowInsecureRemote)
	})

	t.Run("explicit flags are tracked and origins split", func(t *testing.T) {
		f, err := ParseServeFlags([]string{
			"-host", "100.64.1.2", "-port", "9090",
			"-allowed-origins", " tauri://localhost, ,https://ui.tailnet.ts.net ",
			"-allow-insecure-remote",
		}, nil)
		require.NoError(t, err)
		assert.True(t, f.HostSet)
		assert.True(t, f.PortSet)
		assert.True(t, f.AllowedOriginsSet)
		assert.Equal(t, []string{"tauri://localhost", "https://ui.tailnet.ts.net"}, f.AllowedOrigins)
		assert.True(t, f.AllowInsecureRemote)
	})

	t.Run(`-allowed-origins="" explicitly clears origins`, func(t *testing.T) {
		f, err := ParseServeFlags([]string{"-allowed-origins="}, nil)
		require.NoError(t, err)
		assert.True(t, f.AllowedOriginsSet)
		assert.NotNil(t, f.AllowedOrigins)
		assert.Empty(t, f.AllowedOrigins)
	})
}

func TestResolveServeAPIConfig_Precedence(t *testing.T) {
	parse := func(t *testing.T, args ...string) *ServeFlags {
		t.Helper()
		f, err := ParseServeFlags(args, nil)
		require.NoError(t, err)
		return f
	}

	t.Run("defaults without config", func(t *testing.T) {
		got, err := resolveServeAPIConfig(&config.Config{}, parse(t))
		require.NoError(t, err)
		assert.Equal(t, api.DefaultHost, got.Host)
		assert.Equal(t, 8080, got.Port)
		assert.Equal(t, []string{"http://localhost:3000", "http://localhost:5173"}, got.AllowedOrigins)
		assert.Empty(t, got.BearerToken)
	})

	cfgWithServer := func() *config.Config {
		return &config.Config{Server: config.ServerConfig{
			Host:           "localhost",
			Port:           9191,
			AllowedOrigins: []string{"https://yaml.example"},
			APIToken:       serveTestToken,
		}}
	}

	t.Run("config.yaml server values apply when flags are not given", func(t *testing.T) {
		got, err := resolveServeAPIConfig(cfgWithServer(), parse(t))
		require.NoError(t, err)
		assert.Equal(t, "localhost", got.Host)
		assert.Equal(t, 9191, got.Port)
		assert.Equal(t, []string{"https://yaml.example"}, got.AllowedOrigins)
		assert.Equal(t, serveTestToken, got.BearerToken)
	})

	t.Run("explicit flags beat config.yaml", func(t *testing.T) {
		got, err := resolveServeAPIConfig(cfgWithServer(), parse(t, "-host", "127.0.0.1", "-port", "8181", "-allowed-origins", "tauri://localhost"))
		require.NoError(t, err)
		assert.Equal(t, "127.0.0.1", got.Host)
		assert.Equal(t, 8181, got.Port)
		assert.Equal(t, []string{"tauri://localhost"}, got.AllowedOrigins)
	})

	t.Run(`-allowed-origins="" clears config origins`, func(t *testing.T) {
		got, err := resolveServeAPIConfig(cfgWithServer(), parse(t, "-allowed-origins="))
		require.NoError(t, err)
		assert.NotNil(t, got.AllowedOrigins)
		assert.Empty(t, got.AllowedOrigins)
	})

	t.Run("explicit empty config origins replace defaults", func(t *testing.T) {
		got, err := resolveServeAPIConfig(&config.Config{Server: config.ServerConfig{AllowedOrigins: []string{}}}, parse(t))
		require.NoError(t, err)
		assert.Empty(t, got.AllowedOrigins)
	})

	t.Run("non-loopback without token fails closed unless -allow-insecure-remote", func(t *testing.T) {
		_, err := resolveServeAPIConfig(&config.Config{}, parse(t, "-host", "0.0.0.0"))
		require.ErrorIs(t, err, api.ErrInsecureNonLoopbackBind)

		got, err := resolveServeAPIConfig(&config.Config{}, parse(t, "-host", "0.0.0.0", "-allow-insecure-remote"))
		require.NoError(t, err)
		assert.True(t, got.AllowInsecureRemote)
	})

	t.Run("invalid origins are rejected", func(t *testing.T) {
		_, err := resolveServeAPIConfig(&config.Config{}, parse(t, "-allowed-origins", "*"))
		require.ErrorIs(t, err, api.ErrInvalidConfig)
	})

	t.Run("missing config.yaml fallback remains valid on loopback", func(t *testing.T) {
		t.Setenv("ITEMIZE_API_TOKEN", "")
		t.Setenv("ITEMIZE_API_ALLOWED_ORIGINS", "")
		cfg := config.LoadOrEnv_WithPath(filepath.Join(t.TempDir(), "missing.yaml"))
		require.NoError(t, cfg.LoadError)
		got, err := resolveServeAPIConfig(cfg, parse(t))
		require.NoError(t, err)
		assert.Equal(t, api.DefaultHost, got.Host)
		assert.Empty(t, got.BearerToken)
	})

	t.Run("malformed config.yaml with server.api_token fails closed instead of starting unauthenticated", func(t *testing.T) {
		t.Setenv("ITEMIZE_API_TOKEN", "")
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte("server:\n  api_token: "+serveTestToken+"\nbroken: [unterminated\n"), 0o600))
		cfg := config.LoadOrEnv_WithPath(cfgPath)
		require.Error(t, cfg.LoadError)

		_, err := resolveServeAPIConfig(cfg, parse(t))
		require.ErrorIs(t, err, api.ErrInvalidConfig)
		assert.Equal(t, "config", telemetry.ClassifyErrorKindForProvider(err, "serve"))

		opened := false
		deps := defaultServeDeps()
		deps.openStorage = func(string) (storage.Repository, error) {
			opened = true
			return nil, errors.New("must not open storage")
		}
		err = runServe(context.Background(), cfg, parse(t), deps)
		require.ErrorIs(t, err, api.ErrInvalidConfig)
		assert.False(t, opened)
	})
}

func TestRunServe_InsecureNonLoopbackBindFailsBeforeOpeningStorage(t *testing.T) {
	cfg := &config.Config{}
	deps := defaultServeDeps()
	opened := false
	deps.openStorage = func(string) (storage.Repository, error) {
		opened = true
		return nil, errors.New("must not open storage")
	}
	err := runServe(context.Background(), cfg, &ServeFlags{Host: "0.0.0.0", HostSet: true, Port: 0}, deps)
	require.ErrorIs(t, err, api.ErrInsecureNonLoopbackBind)
	assert.False(t, opened)
}
