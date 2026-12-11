package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/browserauth"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type cliStubConnector struct {
	desc         appconnect.TargetDescriptor
	normalizeFn  func(req appconnect.Request) (string, error)
	connectFn    func(ctx context.Context, req appconnect.Request, emit func(state, msg string), commit appconnect.CommitFunc) (*appconnect.ConnectionSummary, error)
	disconnectFn func(ctx context.Context, account string) error
}

func (c *cliStubConnector) Descriptor() appconnect.TargetDescriptor { return c.desc }
func (c *cliStubConnector) NormalizeAccount(req appconnect.Request) (string, error) {
	if c.normalizeFn != nil {
		return c.normalizeFn(req)
	}
	return req.Account, nil
}
func (c *cliStubConnector) Status(_ context.Context) (appconnect.TargetStatus, error) {
	return appconnect.TargetStatus{}, nil
}
func (c *cliStubConnector) Connect(ctx context.Context, req appconnect.Request, emit func(state, msg string), commit appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
	return c.connectFn(ctx, req, emit, commit)
}
func (c *cliStubConnector) Disconnect(ctx context.Context, account string) error {
	if c.disconnectFn != nil {
		return c.disconnectFn(ctx, account)
	}
	return nil
}

func TestConnectAndDisconnectCLI_JSONPurityCancellationZeroTelemetryAndUsage(t *testing.T) {
	t.Run("connect -json routes OnStatus to stderr and emits one clean JSON doc on stdout", func(t *testing.T) {
		svc := appconnect.NewService(nil)
		svc.Register(&cliStubConnector{
			desc: appconnect.TargetDescriptor{Name: "monarch", DisplayName: "Monarch", SupportsPaste: true},
			connectFn: func(_ context.Context, req appconnect.Request, emit func(state, msg string), _ appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
				assert.Equal(t, "session_id=abc; csrftoken=def", strings.TrimSpace(req.PasteInput))
				emit(appconnect.StateValidating, "Validating pasted Monarch session...")
				return &appconnect.ConnectionSummary{
					Target:         "monarch",
					StorageBackend: credentials.BackendKeyring,
					Details:        map[string]any{"categories": 46},
				}, nil
			},
		})

		var out, errOut bytes.Buffer
		err := RunConnectCommand(
			t.Context(),
			&config.Config{},
			ConnectDeps{Service: svc, IsTerminal: func(io.Reader) bool { return false }},
			nil,
			[]string{"monarch", "-paste", "-json"},
			strings.NewReader("session_id=abc; csrftoken=def\n"),
			&out,
			&errOut,
		)
		require.NoError(t, err)
		assert.Contains(t, errOut.String(), "Validating pasted Monarch session...")

		var decoded ConnectJSONOutput
		require.NoError(t, json.Unmarshal(out.Bytes(), &decoded), "stdout must be one valid JSON object")
		assert.True(t, decoded.OK)
		assert.Equal(t, "connect", decoded.Command)
		require.NotNil(t, decoded.Connection)
		assert.Equal(t, "monarch", decoded.Connection.Target)
		assert.Equal(t, credentials.BackendKeyring, decoded.Connection.StorageBackend)
	})

	t.Run("user cancellation exits 0 in interactive mode and 1 with Kind=canceled in -json or non-interactive mode", func(t *testing.T) {
		cancelErr := errors.Join(browserauth.ErrBrowserClosed, context.Canceled)

		// Interactive human mode -> exit 0.
		rInteractive := newTestRouter(t, RouterDeps{
			IsTerminal: func(io.Reader) bool { return true },
			RunConnect: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _ io.Reader, _, _ io.Writer) error {
				return cancelErr
			},
		})
		code, stdout, stderr := runTestCLI(t, rInteractive, []string{"connect", "monarch"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, "Canceled.")

		// Non-interactive mode -> exit 1.
		rNonInteractive := newTestRouter(t, RouterDeps{
			IsTerminal: func(io.Reader) bool { return false },
			RunConnect: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _ io.Reader, _, _ io.Writer) error {
				return cancelErr
			},
		})
		code, _, stderr = runTestCLI(t, rNonInteractive, []string{"connect", "monarch"}, "")
		assert.Equal(t, ExitCodeError, code)
		assert.Contains(t, stderr, "browser closed")

		// -json mode -> exit 1 with StructuredError{Kind: "canceled"} on stdout.
		rJSON := newTestRouter(t, RouterDeps{
			IsTerminal: func(io.Reader) bool { return true },
			RunConnect: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _ io.Reader, _, _ io.Writer) error {
				return &jsonModeError{err: cancelErr, enabled: true}
			},
		})
		code, stdout, _ = runTestCLI(t, rJSON, []string{"connect", "monarch", "-json"}, "")
		assert.Equal(t, ExitCodeError, code)
		var errDoc CommandErrorJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &errDoc))
		assert.False(t, errDoc.OK)
		assert.Equal(t, "connect", errDoc.Command)
		require.NotNil(t, errDoc.Error)
		assert.Equal(t, "canceled", errDoc.Error.Kind)
	})

	t.Run("connect and disconnect emit zero telemetry and handle usage exit codes", func(t *testing.T) {
		svc := appconnect.NewService(nil)
		svc.Register(&cliStubConnector{
			desc: appconnect.TargetDescriptor{Name: "monarch", DisplayName: "Monarch", SupportsPaste: true},
			normalizeFn: func(req appconnect.Request) (string, error) {
				if req.Account != "" {
					return "", appconnect.ErrAccountUnsupported
				}
				return "", nil
			},
			connectFn: func(_ context.Context, _ appconnect.Request, _ func(state, msg string), _ appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
				return &appconnect.ConnectionSummary{Target: "monarch", StorageBackend: "keyring"}, nil
			},
			disconnectFn: func(_ context.Context, _ string) error { return nil },
		})

		// newTestRouter panics via t.Fatalf if InitTelemetry, CaptureCommand, or CaptureError is called.
		r := newTestRouter(t, RouterDeps{
			RunConnect: func(ctx context.Context, cfg *config.Config, logger *slog.Logger, args []string, in io.Reader, out, errOut io.Writer) error {
				return RunConnectCommand(ctx, cfg, ConnectDeps{Service: svc, IsTerminal: func(io.Reader) bool { return false }}, logger, args, in, out, errOut)
			},
			RunDisconnect: func(ctx context.Context, cfg *config.Config, logger *slog.Logger, args []string, out, errOut io.Writer) error {
				return RunDisconnectCommand(ctx, cfg, ConnectDeps{Service: svc}, logger, args, out, errOut)
			},
		})

		code, stdout, stderr := runTestCLI(t, r, []string{"connect", "monarch", "-timeout", "10s"}, "")
		assert.Equal(t, ExitCodeOK, code, stderr)
		assert.Contains(t, stdout, "Connected monarch [keyring]")

		// Usage errors return exit 2.
		code, _, _ = runTestCLI(t, r, []string{"connect"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		code, _, _ = runTestCLI(t, r, []string{"connect", "monarch", "-paste", "-browser", "/bin/chrome"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		code, _, _ = runTestCLI(t, r, []string{"connect", "monarch", "-account", "wife"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		code, _, _ = runTestCLI(t, r, []string{"connect", "unknown"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		code, _, _ = runTestCLI(t, r, []string{"connect", "-help"}, "")
		assert.Equal(t, ExitCodeOK, code)

		// Disconnect works in human and -json modes with zero telemetry.
		code, stdout, stderr = runTestCLI(t, r, []string{"disconnect", "monarch"}, "")
		assert.Equal(t, ExitCodeOK, code, stderr)
		assert.Contains(t, stdout, "Disconnected monarch.")

		code, stdout, stderr = runTestCLI(t, r, []string{"disconnect", "monarch", "-json"}, "")
		assert.Equal(t, ExitCodeOK, code, stderr)
		var discOut DisconnectJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &discOut))
		assert.True(t, discOut.OK)
		assert.Equal(t, "disconnect", discOut.Command)
		assert.Equal(t, "monarch", discOut.Target)

		code, _, _ = runTestCLI(t, r, []string{"disconnect"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		code, _, _ = runTestCLI(t, r, []string{"disconnect", "-help"}, "")
		assert.Equal(t, ExitCodeOK, code)
	})

	t.Run("connect human output includes shadow warning and Amazon next step", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, writeConnectSummary(&buf, &appconnect.ConnectionSummary{
			Target:          "amazon",
			Account:         "wife",
			StorageBackend:  "file",
			StorageLocation: "/tmp/cookies-wife.json",
			ShadowWarning:   "legacy cookies.json exists",
			Details:         map[string]any{"cookies": 18},
		}))
		out := buf.String()
		assert.Contains(t, out, "Connected amazon (wife) [file: /tmp/cookies-wife.json].")
		assert.Contains(t, out, "Saved 18 Amazon cookies.")
		assert.Contains(t, out, "Warning: legacy cookies.json exists")
		assert.Contains(t, out, "itemize amazon -account wife -dry-run -days 14 -max 1")

		// Ensure timeout<=0 fails with usage error.
		var errOut bytes.Buffer
		err := RunConnectCommand(t.Context(), &config.Config{}, ConnectDeps{}, nil, []string{"monarch", "-timeout", "0s"}, nil, io.Discard, &errOut)
		assert.True(t, isUsageError(err))

		// Verify withConnectSignals cancels cleanly on short context.
		svc := appconnect.NewService(nil)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		sigCtx, cleanup := withConnectSignals(ctx, svc)
		assert.NotNil(t, sigCtx)
		cleanup()
	})
}
