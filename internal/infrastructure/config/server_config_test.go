package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadOrEnv_ServerConfig(t *testing.T) {
	tmpDir := testenv.Isolate(t)
	write := func(t *testing.T, content string) string {
		t.Helper()
		p := filepath.Join(tmpDir, "config.yaml")
		require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
		return p
	}

	t.Run("parses server block and expands ${ITEMIZE_API_TOKEN}", func(t *testing.T) {
		t.Setenv("ITEMIZE_API_TOKEN", "")
		t.Setenv("ITEMIZE_API_ALLOWED_ORIGINS", "")
		t.Setenv("YAML_TOKEN", "yaml-token-0123456789")
		p := write(t, `
server:
  host: 100.64.1.2
  port: 9090
  allowed_origins:
    - tauri://localhost
    - https://ui.tailnet.ts.net
  api_token: ${YAML_TOKEN}
`)
		cfg := LoadOrEnv_WithPath(p)
		assert.Empty(t, cfg.LoadWarning)
		assert.Equal(t, "100.64.1.2", cfg.Server.Host)
		assert.Equal(t, 9090, cfg.Server.Port)
		assert.Equal(t, []string{"tauri://localhost", "https://ui.tailnet.ts.net"}, cfg.Server.AllowedOrigins)
		assert.Equal(t, "yaml-token-0123456789", cfg.Server.APIToken)
	})

	t.Run("absent allowed_origins is nil and explicit [] is non-nil empty", func(t *testing.T) {
		t.Setenv("ITEMIZE_API_ALLOWED_ORIGINS", "")
		cfg := LoadOrEnv_WithPath(write(t, "server:\n  port: 8080\n"))
		assert.Nil(t, cfg.Server.AllowedOrigins)

		cfg = LoadOrEnv_WithPath(write(t, "server:\n  allowed_origins: []\n"))
		assert.NotNil(t, cfg.Server.AllowedOrigins)
		assert.Empty(t, cfg.Server.AllowedOrigins)
	})

	t.Run("env overrides config.yaml; blank env is ignored", func(t *testing.T) {
		p := write(t, `
server:
  allowed_origins: [https://yaml.example]
  api_token: yaml-token-0123456789
`)
		t.Setenv("ITEMIZE_API_TOKEN", "   ")
		t.Setenv("ITEMIZE_API_ALLOWED_ORIGINS", " ")
		cfg := LoadOrEnv_WithPath(p)
		assert.Equal(t, "yaml-token-0123456789", cfg.Server.APIToken)
		assert.Equal(t, []string{"https://yaml.example"}, cfg.Server.AllowedOrigins)

		t.Setenv("ITEMIZE_API_TOKEN", "  env-token-0123456789  ")
		t.Setenv("ITEMIZE_API_ALLOWED_ORIGINS", " wails://wails.localhost , ,https://env.example ")
		cfg = LoadOrEnv_WithPath(p)
		assert.Equal(t, "env-token-0123456789", cfg.Server.APIToken)
		assert.Equal(t, []string{"wails://wails.localhost", "https://env.example"}, cfg.Server.AllowedOrigins)
	})

	t.Run("env-only fallback reads server env vars and leaves LoadError nil", func(t *testing.T) {
		t.Setenv("ITEMIZE_API_TOKEN", "env-token-0123456789")
		t.Setenv("ITEMIZE_API_ALLOWED_ORIGINS", "tauri://localhost")
		cfg := LoadOrEnv_WithPath(filepath.Join(tmpDir, "missing.yaml"))
		assert.NoError(t, cfg.LoadError)
		assert.Equal(t, "env-token-0123456789", cfg.Server.APIToken)
		assert.Equal(t, []string{"tauri://localhost"}, cfg.Server.AllowedOrigins)
	})

	t.Run("malformed config.yaml records LoadError distinctly from missing-file fallback", func(t *testing.T) {
		t.Setenv("ITEMIZE_API_TOKEN", "")
		p := write(t, "server:\n  api_token: yaml-token-0123456789\nbroken: [unterminated\n")
		cfg := LoadOrEnv_WithPath(p)
		require.Error(t, cfg.LoadError)
		assert.Contains(t, cfg.LoadWarning, "failed to parse")
		assert.Empty(t, cfg.Server.APIToken)
	})
}

func TestSplitCommaList(t *testing.T) {
	assert.Equal(t, []string{}, SplitCommaList(""))
	assert.Equal(t, []string{}, SplitCommaList(" , ,"))
	assert.Equal(t, []string{"a", "b"}, SplitCommaList(" a ,, b "))
}
