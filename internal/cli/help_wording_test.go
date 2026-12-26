package cli

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRouter_WalmartRejectsOrderIDEarly(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		json bool
	}{
		{name: "plain", args: []string{"walmart", "-order-id", "ORD-1"}},
		{name: "whitespace-only", args: []string{"walmart", "-order-id", "   "}},
		{name: "json", args: []string{"walmart", "-order-id", "ORD-1", "-json"}, json: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loadCalled := false
			syncCalled := false
			r := newTestRouter(t, RouterDeps{
				LoadConfig: func() *config.Config {
					loadCalled = true
					return &config.Config{}
				},
				RunProviderSync: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ targets.Target, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
					syncCalled = true
					return &sync.Result{}, nil
				},
			})

			code, stdout, stderr := runTestCLI(t, r, tc.args, "")
			assert.Equal(t, ExitCodeUsage, code)
			assert.False(t, loadCalled, "must reject before loading config")
			assert.False(t, syncCalled, "must reject before running sync")

			if tc.json {
				var out ProviderSyncJSONOutput
				require.NoError(t, json.Unmarshal([]byte(stdout), &out))
				assert.False(t, out.OK)
				require.NotNil(t, out.Error)
				assert.Contains(t, out.Error.Message, "-order-id is not supported for the walmart provider")
			} else {
				assert.Contains(t, stderr, "-order-id is not supported for the walmart provider")
			}
		})
	}
}

func TestHelpWording_DryRunAndOrderID(t *testing.T) {
	r := newTestRouter(t, RouterDeps{})

	t.Run("top-level help", func(t *testing.T) {
		code, stdout, stderr := runTestCLI(t, r, []string{"--help"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Empty(t, stderr)
		assert.NotContains(t, stdout, "Run without making changes")
		assert.Contains(t, stdout, "without writing to Monarch")
		assert.Contains(t, stdout, "local SQLite")
		assert.Contains(t, stdout, "costco warehouse receipts")
		assert.Contains(t, stdout, "not supported on walmart")
	})

	t.Run("sync help and order-id error", func(t *testing.T) {
		code, _, stderr := runTestCLI(t, r, []string{"sync", "--help"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.NotContains(t, stderr, "Preview all targets without making Monarch changes")
		assert.Contains(t, stderr, "without writing to Monarch")
		assert.Contains(t, stderr, "local SQLite")

		code, _, stderr = runTestCLI(t, r, []string{"sync", "-order-id", "ORD-1"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "amazon, target, homedepot, and costco")
	})

	for _, provider := range []string{"amazon", "walmart", "costco", "target", "homedepot"} {
		t.Run(provider+" help", func(t *testing.T) {
			code, _, stderr := runTestCLI(t, r, []string{provider, "--help"}, "")
			assert.Equal(t, ExitCodeOK, code)
			assert.NotContains(t, stderr, "Run without making changes")
			assert.Contains(t, stderr, "without writing to Monarch")
			assert.Contains(t, stderr, "local SQLite")
			if provider != "amazon" {
				assert.Contains(t, stderr, "costco warehouse receipts")
				assert.Contains(t, stderr, "not supported on walmart")
			}
		})
	}
}
