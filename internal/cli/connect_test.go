package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/browserauth"
	"github.com/eshaffer321/itemize/internal/adapters/clients"
	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/telemetry"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type cliStubConnector struct {
	desc         appconnect.TargetDescriptor
	normalizeFn  func(req appconnect.Request) (string, error)
	statusFn     func(ctx context.Context) (appconnect.TargetStatus, error)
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
func (c *cliStubConnector) Status(ctx context.Context) (appconnect.TargetStatus, error) {
	if c.statusFn != nil {
		return c.statusFn(ctx)
	}
	return appconnect.TargetStatus{}, nil
}
func (c *cliStubConnector) Connect(ctx context.Context, req appconnect.Request, emit func(state, msg string), commit appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
	return c.connectFn(ctx, req, emit, commit)
}
func (c *cliStubConnector) Disconnect(ctx context.Context, account string) (*appconnect.DisconnectSummary, error) {
	if c.disconnectFn != nil {
		if err := c.disconnectFn(ctx, account); err != nil {
			return nil, err
		}
	}
	return &appconnect.DisconnectSummary{Target: c.desc.Name, Account: account}, nil
}

func TestConnectAndDisconnectCLI_JSONPurityCancellationZeroTelemetryAndUsage(t *testing.T) {
	testenv.Isolate(t)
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

		// Explicitly override all telemetry hooks to fail the test if connect/disconnect ever emit telemetry.
		r := newTestRouter(t, RouterDeps{
			InitTelemetry: func() func() {
				t.Fatalf("connect/disconnect must not call InitTelemetry")
				return func() {}
			},
			CaptureCommand: func(cmd string, _ telemetry.CommandMeta) {
				t.Fatalf("connect/disconnect must not call CaptureCommand (%q)", cmd)
			},
			CaptureError: func(err error, provider, stage string) {
				t.Fatalf("connect/disconnect must not call CaptureError (%v, %s, %s)", err, provider, stage)
			},
			CaptureSync: func(provider string, _ SyncFlags, _ telemetry.SyncMeta, _ *sync.Result) {
				t.Fatalf("connect/disconnect must not call CaptureSync (%s)", provider)
			},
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
		require.NoError(t, writeConnectSummary(&buf, nil, &appconnect.ConnectionSummary{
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
		var fid string
		sigCtx, cleanup := withConnectSignals(ctx, svc, true, &fid)
		assert.NotNil(t, sigCtx)
		cleanup()
	})

	t.Run("paste mode respects timeout and cancellation on non-closing pipe and accepts multiline cURL", func(t *testing.T) {
		var gotPaste string
		svc := appconnect.NewService(nil)
		svc.Register(&cliStubConnector{
			desc: appconnect.TargetDescriptor{Name: "monarch", DisplayName: "Monarch", SupportsPaste: true},
			connectFn: func(_ context.Context, req appconnect.Request, _ func(state, msg string), _ appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
				gotPaste = req.PasteInput
				return &appconnect.ConnectionSummary{Target: "monarch", StorageBackend: "keyring"}, nil
			},
		})

		// 1. Non-closing pipe honors -timeout without hanging.
		rPipe, wPipe, err := os.Pipe()
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = rPipe.Close()
			_ = wPipe.Close()
		})
		_, err = wPipe.WriteString("session_id=partial-no-eof")
		require.NoError(t, err)

		started := time.Now()
		err = RunConnectCommand(t.Context(), &config.Config{}, ConnectDeps{
			Service:    svc,
			IsTerminal: func(io.Reader) bool { return false },
		}, nil, []string{"monarch", "-paste", "-timeout", "80ms"}, rPipe, io.Discard, io.Discard)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(started), 2*time.Second)

		// 2. Parent context cancellation stops paste read promptly.
		rPipe2, wPipe2, err := os.Pipe()
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = rPipe2.Close()
			_ = wPipe2.Close()
		})
		pCtx, pCancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(50 * time.Millisecond)
			pCancel()
		}()
		err = RunConnectCommand(pCtx, &config.Config{}, ConnectDeps{
			Service:    svc,
			IsTerminal: func(io.Reader) bool { return false },
		}, nil, []string{"monarch", "-paste", "-timeout", "10s"}, rPipe2, io.Discard, io.Discard)
		require.ErrorIs(t, err, context.Canceled)

		// 3. Finite multiline DevTools cURL over pipe completes cleanly.
		rPipe3, wPipe3, err := os.Pipe()
		require.NoError(t, err)
		t.Cleanup(func() { _ = rPipe3.Close() })
		multiline := "curl 'https://api.monarch.com/graphql' \\\n  -H 'cookie: session_id=multi; csrftoken=tok'\n"
		go func() {
			_, _ = wPipe3.WriteString(multiline)
			_ = wPipe3.Close()
		}()
		var out bytes.Buffer
		err = RunConnectCommand(t.Context(), &config.Config{}, ConnectDeps{
			Service:    svc,
			IsTerminal: func(io.Reader) bool { return false },
		}, nil, []string{"monarch", "-paste", "-timeout", "5s"}, rPipe3, &out, io.Discard)
		require.NoError(t, err)
		assert.Equal(t, multiline, gotPaste)
		assert.Contains(t, out.String(), "Connected monarch [keyring]")

		// 4. Oversized paste input (> connectadapter.MaxPasteBytes) fails cleanly at the CLI boundary.
		oversized := strings.NewReader(strings.Repeat("a", connectadapter.MaxPasteBytes+1))
		err = RunConnectCommand(t.Context(), &config.Config{}, ConnectDeps{
			Service:    svc,
			IsTerminal: func(io.Reader) bool { return false },
		}, nil, []string{"monarch", "-paste", "-timeout", "5s"}, oversized, io.Discard, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pasted input exceeds")
	})

	t.Run("injected shared Service does not cancel unrelated active flow on failed Start", func(t *testing.T) {
		svc := appconnect.NewService(nil)
		amazonRunning := make(chan struct{})
		releaseAmazon := make(chan struct{})
		svc.Register(&cliStubConnector{
			desc: appconnect.TargetDescriptor{Name: "amazon", DisplayName: "Amazon", SupportsAccounts: true},
			connectFn: func(ctx context.Context, _ appconnect.Request, _ func(state, msg string), _ appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
				close(amazonRunning)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-releaseAmazon:
					return &appconnect.ConnectionSummary{Target: "amazon", Account: "default", StorageBackend: "file"}, nil
				}
			},
		})
		svc.Register(&cliStubConnector{
			desc: appconnect.TargetDescriptor{Name: "monarch", DisplayName: "Monarch", SupportsPaste: true},
			normalizeFn: func(req appconnect.Request) (string, error) {
				if req.Account != "" {
					return "", appconnect.ErrAccountUnsupported
				}
				return "", nil
			},
		})

		amzSnap, err := svc.Start(t.Context(), appconnect.Request{Target: "amazon", Account: "default"})
		require.NoError(t, err)
		<-amazonRunning

		// Failing Monarch command sharing svc must NOT cancel the unrelated Amazon flow.
		err = RunConnectCommand(t.Context(), &config.Config{}, ConnectDeps{
			Service:    svc,
			IsTerminal: func(io.Reader) bool { return false },
		}, nil, []string{"monarch", "-account", "bad"}, nil, io.Discard, io.Discard)
		require.Error(t, err)

		close(releaseAmazon)
		sum, err := svc.Wait(t.Context(), amzSnap.ID)
		require.NoError(t, err)
		assert.Equal(t, "amazon", sum.Target)
	})

	t.Run("Monarch shadow hints account for both MONARCH_COOKIE and monarch.cookie when both exist", func(t *testing.T) {
		t.Setenv("MONARCH_COOKIE", "session_id=env; csrftoken=e")
		cfg := &config.Config{Monarch: config.MonarchConfig{Cookie: "session_id=cfg; csrftoken=c"}}
		store := credentials.NewStore(credentials.StoreOptions{
			Keyring:    credentials.NewMemoryKeyring(),
			FilePath:   t.TempDir() + "/creds.json",
			GOOS:       "darwin",
			WarnWriter: io.Discard,
		})
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider:      credentials.ProviderMonarch,
			Kind:          credentials.KindSessionCookie,
			SessionCookie: "session_id=saved; csrftoken=s",
		}))

		st, err := checkMonarchDoctorWithStore(t.Context(), cfg, store, true, nil)
		require.NoError(t, err)
		assert.Equal(t, clients.CredentialSourceEnv, st.CredentialSource)
		assert.Contains(t, st.ShadowWarning, "unset MONARCH_COOKIE")
		assert.Contains(t, st.ShadowWarning, "monarch.cookie")
		assert.Contains(t, st.FixHint, "unset MONARCH_COOKIE")
		assert.Contains(t, st.FixHint, "monarch.cookie")
	})

	t.Run("unnamed Amazon disconnect JSON distinguishes custom cookie_file from named default account", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)

		defaultCookie := filepath.Join(home, ".amazon-go", "cookies-default.json")
		customCookie := filepath.Join(home, "custom-amz.json")
		validSnap := `{"cookies":[{"name":"session-id","value":"s","domain":".amazon.com","path":"/"}],"updated_at":"2026-12-12T00:00:00Z"}`
		require.NoError(t, os.MkdirAll(filepath.Dir(defaultCookie), 0o700))
		require.NoError(t, os.WriteFile(defaultCookie, []byte(validSnap), 0o600))
		require.NoError(t, os.WriteFile(customCookie, []byte(validSnap), 0o600))

		// 1. With cfg.Providers.Amazon.CookieFile set, unnamed disconnect removes ONLY the custom file
		// and reports storage_location with empty account (NOT "default").
		cfgCustom := &config.Config{
			Providers: config.ProvidersConfig{Amazon: config.AmazonConfig{CookieFile: "~/custom-amz.json"}},
		}
		var outCustom bytes.Buffer
		require.NoError(t, RunDisconnectCommand(t.Context(), cfgCustom, ConnectDeps{}, nil, []string{"amazon", "-json"}, &outCustom, io.Discard))
		var customResp DisconnectJSONOutput
		require.NoError(t, json.Unmarshal(outCustom.Bytes(), &customResp))
		assert.True(t, customResp.OK)
		assert.Equal(t, "amazon", customResp.Target)
		assert.Empty(t, customResp.Account, "custom cookie_file disconnect must not falsely claim account=default")
		assert.Equal(t, customCookie, customResp.StorageLocation)
		assert.NoFileExists(t, customCookie)
		assert.FileExists(t, defaultCookie, "named default cookie snapshot must remain untouched")

		// 2. Without custom cookie_file, unnamed disconnect removes cookies-default.json and reports account="default".
		var outDefault bytes.Buffer
		require.NoError(t, RunDisconnectCommand(t.Context(), &config.Config{}, ConnectDeps{}, nil, []string{"amazon", "-json"}, &outDefault, io.Discard))
		var defaultResp DisconnectJSONOutput
		require.NoError(t, json.Unmarshal(outDefault.Bytes(), &defaultResp))
		assert.True(t, defaultResp.OK)
		assert.Equal(t, "amazon", defaultResp.Target)
		assert.Equal(t, "default", defaultResp.Account)
		assert.Equal(t, defaultCookie, defaultResp.StorageLocation)
		assert.NoFileExists(t, defaultCookie)
	})

	t.Run("default connect service registers walmart, formats summary, rejects -account, and disconnects cleanly", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)

		svc := newDefaultConnectService(&config.Config{}, credentials.NewStore(credentials.StoreOptions{
			Keyring:    credentials.NewMemoryKeyring(),
			FilePath:   filepath.Join(t.TempDir(), "creds.json"),
			GOOS:       "darwin",
			WarnWriter: io.Discard,
		}), nil)
		descs := svc.Targets(t.Context())
		names := make([]string, 0, len(descs))
		var walmartDesc appconnect.TargetDescriptor
		for _, d := range descs {
			names = append(names, d.Name)
			if d.Name == connectadapter.TargetWalmart {
				walmartDesc = d
			}
		}
		assert.Contains(t, names, connectadapter.TargetWalmart)
		assert.Equal(t, "Walmart", walmartDesc.DisplayName)
		assert.False(t, walmartDesc.SupportsAccounts)
		assert.True(t, walmartDesc.SupportsPaste)

		// -account is a usage error for walmart (both browser and -paste).
		err := RunConnectCommand(t.Context(), &config.Config{}, ConnectDeps{
			Service:    svc,
			IsTerminal: func(io.Reader) bool { return false },
		}, nil, []string{"walmart", "-paste", "-account", "wife"}, strings.NewReader("CID=c; SPID=s; auth=a"), io.Discard, io.Discard)
		require.Error(t, err)
		assert.True(t, isUsageError(err))

		// Human summary formats cookie count and safe dry-run next step.
		var sumBuf bytes.Buffer
		require.NoError(t, writeConnectSummary(&sumBuf, nil, &appconnect.ConnectionSummary{
			Target:          connectadapter.TargetWalmart,
			StorageBackend:  "file",
			StorageLocation: filepath.Join(home, ".walmart-api", "cookies.json"),
			Details:         map[string]any{"cookies": 62, "orders_checked": 6},
		}))
		assert.Contains(t, sumBuf.String(), "Connected walmart [file:")
		assert.Contains(t, sumBuf.String(), "Saved 62 Walmart cookies.")
		assert.Contains(t, sumBuf.String(), "itemize walmart -dry-run -days 14 -max 1")

		// Disconnect removes ~/.walmart-api/cookies.json and returns ErrNotConnected when absent.
		walmartCookie := filepath.Join(home, ".walmart-api", "cookies.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(walmartCookie), 0o700))
		require.NoError(t, os.WriteFile(walmartCookie, []byte(`{"cookies":{"CID":{"value":"c"}}}`), 0o600))

		okCreds, _ := HasWalmartCredentials()
		assert.True(t, okCreds)

		var outDisc bytes.Buffer
		require.NoError(t, RunDisconnectCommand(t.Context(), &config.Config{}, ConnectDeps{Service: svc}, nil, []string{"walmart", "-json"}, &outDisc, io.Discard))
		var discResp DisconnectJSONOutput
		require.NoError(t, json.Unmarshal(outDisc.Bytes(), &discResp))
		assert.True(t, discResp.OK)
		assert.Equal(t, "walmart", discResp.Target)
		assert.Empty(t, discResp.Account)
		assert.Equal(t, walmartCookie, discResp.StorageLocation)
		assert.NoFileExists(t, walmartCookie)

		okCreds, _ = HasWalmartCredentials()
		assert.False(t, okCreds)

		err = RunDisconnectCommand(t.Context(), &config.Config{}, ConnectDeps{Service: svc}, nil, []string{"walmart"}, io.Discard, io.Discard)
		assert.ErrorIs(t, err, appconnect.ErrNotConnected)

		// Offline doctor surfaces `itemize connect walmart` when credentials are missing.
		outcome := checkWalmartDoctor(t.Context(), &config.Config{}, true, nil)
		assert.Equal(t, "itemize connect walmart", outcome.Fix)

		// Symlinked Walmart cookies.json reports configured=true so doctor/sync do
		// not silently skip it, and offline doctor fails loudly with a remove/move hint.
		if runtime.GOOS != "windows" {
			targetFile := filepath.Join(t.TempDir(), "real-walmart.json")
			require.NoError(t, os.WriteFile(targetFile, []byte(`{"cookies":{"CID":{"value":"c"}}}`), 0o600))
			require.NoError(t, os.Symlink(targetFile, walmartCookie))

			okSym, symDetail := HasWalmartCredentials()
			assert.True(t, okSym, "broken Walmart symlink must remain discoverable so doctor/sync fail loudly instead of skipping")
			assert.Contains(t, symDetail, "symlink")

			symOutcome := checkWalmartDoctor(t.Context(), &config.Config{}, true, nil)
			assert.Equal(t, doctor.StatusFail, symOutcome.Status)
			assert.Contains(t, symOutcome.Detail, "symlink")
			assert.Contains(t, symOutcome.Fix, "remove or move")
			require.NoError(t, os.Remove(walmartCookie))
		}
	})

	t.Run("paste unknown target and missing target list registered targets dynamically", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)

		svc := newDefaultConnectService(&config.Config{}, credentials.NewStore(credentials.StoreOptions{
			Keyring:    credentials.NewMemoryKeyring(),
			FilePath:   filepath.Join(t.TempDir(), "creds.json"),
			GOOS:       "darwin",
			WarnWriter: io.Discard,
		}), nil)

		// Paste mode on an unknown target lists all registered targets sorted alphabetically.
		err := RunConnectCommand(t.Context(), &config.Config{}, ConnectDeps{
			Service:    svc,
			IsTerminal: func(io.Reader) bool { return false },
		}, nil, []string{"bogus", "-paste"}, strings.NewReader("CID=c; SPID=s; auth=a"), io.Discard, io.Discard)
		require.Error(t, err)
		assert.True(t, isUsageError(err))
		assert.ErrorIs(t, err, appconnect.ErrUnknownTarget)
		assert.Contains(t, err.Error(), `(available: amazon, costco, monarch, walmart)`)

		// Empty registry omits the "(available: ...)" suffix cleanly.
		emptySvc := appconnect.NewService(nil)
		err = validateConnectPasteTarget(emptySvc, "bogus", "")
		require.Error(t, err)
		assert.True(t, isUsageError(err))
		assert.ErrorIs(t, err, appconnect.ErrUnknownTarget)
		assert.NotContains(t, err.Error(), "available:")

		// Missing target in connect and disconnect reuses the same available-target formatter.
		err = RunConnectCommand(t.Context(), &config.Config{}, ConnectDeps{Service: svc}, nil, nil, strings.NewReader(""), io.Discard, io.Discard)
		require.Error(t, err)
		assert.True(t, isUsageError(err))
		assert.Contains(t, err.Error(), `(available: amazon, costco, monarch, walmart)`)

		err = RunDisconnectCommand(t.Context(), &config.Config{}, ConnectDeps{Service: svc}, nil, nil, io.Discard, io.Discard)
		require.Error(t, err)
		assert.True(t, isUsageError(err))
		assert.Contains(t, err.Error(), `(available: amazon, costco, monarch, walmart)`)

		// Usage-error target listing (bare connect/disconnect and -paste preflight)
		// must never invoke Connector.Status / acquire credential-store locks.
		guardSvc := appconnect.NewService(nil)
		statusCalled := false
		guardSvc.Register(&cliStubConnector{
			desc: appconnect.TargetDescriptor{Name: "monarch", DisplayName: "Monarch", SupportsPaste: true},
			statusFn: func(_ context.Context) (appconnect.TargetStatus, error) {
				statusCalled = true
				return appconnect.TargetStatus{}, nil
			},
		})
		err = RunDisconnectCommand(t.Context(), &config.Config{}, ConnectDeps{Service: guardSvc}, nil, nil, io.Discard, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `(available: monarch)`)
		err = RunConnectCommand(t.Context(), &config.Config{}, ConnectDeps{Service: guardSvc}, nil, nil, strings.NewReader(""), io.Discard, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `(available: monarch)`)
		err = RunConnectCommand(t.Context(), &config.Config{}, ConnectDeps{
			Service:    guardSvc,
			IsTerminal: func(io.Reader) bool { return false },
		}, nil, []string{"bogus", "-paste"}, strings.NewReader("a=b"), io.Discard, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `(available: monarch)`)
		assert.False(t, statusCalled, "usage-error target listing must not invoke Connector.Status")
	})

	t.Run("default connect service registers costco, formats summary, rejects -account, and disconnects cleanly", func(t *testing.T) {
		testenv.Isolate(t)
		costcoDir := filepath.Join(t.TempDir(), ".costco")
		t.Setenv("COSTCO_TEST_CONFIG_PATH", costcoDir)

		svc := newDefaultConnectService(&config.Config{}, credentials.NewStore(credentials.StoreOptions{
			Keyring:    credentials.NewMemoryKeyring(),
			FilePath:   filepath.Join(t.TempDir(), "creds.json"),
			GOOS:       "darwin",
			WarnWriter: io.Discard,
		}), nil)
		descs := svc.Targets(t.Context())
		var costcoDesc appconnect.TargetDescriptor
		for _, d := range descs {
			if d.Name == connectadapter.TargetCostco {
				costcoDesc = d
			}
		}
		assert.Equal(t, connectadapter.TargetCostco, costcoDesc.Name)
		assert.Equal(t, "Costco", costcoDesc.DisplayName)
		assert.True(t, costcoDesc.SupportsAccounts)
		assert.True(t, costcoDesc.SupportsPaste)

		// Invalid -account name (path traversal) is a usage error for costco and
		// rejects before prompting/reading stdin on -paste.
		var pasteErrOut bytes.Buffer
		err := RunConnectCommand(t.Context(), &config.Config{}, ConnectDeps{
			Service:    svc,
			IsTerminal: func(io.Reader) bool { return true },
		}, nil, []string{"costco", "-paste", "-account", "../evil"}, strings.NewReader(""), io.Discard, &pasteErrOut)
		require.Error(t, err)
		assert.True(t, isUsageError(err), "invalid Costco account name must exit with usage code")
		assert.ErrorIs(t, err, appconnect.ErrInvalidAccountName)
		assert.Contains(t, err.Error(), "invalid Costco account name")
		assert.Empty(t, pasteErrOut.String(), "invalid -account must fail before prompting on stdin")

		// Invalid -account name on disconnect is also a usage error for costco.
		discBadErr := RunDisconnectCommand(t.Context(), &config.Config{}, ConnectDeps{Service: svc}, nil, []string{"costco", "-account", "../evil"}, io.Discard, io.Discard)
		require.Error(t, discBadErr)
		assert.True(t, isUsageError(discBadErr), "disconnect with invalid Costco account must exit with usage code")
		assert.ErrorIs(t, discBadErr, appconnect.ErrInvalidAccountName)
		assert.Contains(t, discBadErr.Error(), "invalid Costco account name")

		// Human summary formats verified Costco expiry and safe dry-run next step.
		exp := time.Date(2026, 12, 15, 10, 30, 0, 0, time.UTC)
		var sumBuf bytes.Buffer
		costcoSummary := &appconnect.ConnectionSummary{
			Target:          connectadapter.TargetCostco,
			StorageBackend:  "file",
			StorageLocation: filepath.Join(costcoDir, "tokens.json"),
			ExpiresAt:       exp,
			Details:         map[string]any{"warehouse": "847", "has_refresh_token": true},
		}
		require.NoError(t, writeConnectSummary(&sumBuf, nil, costcoSummary))
		assert.Contains(t, sumBuf.String(), "Connected costco [file:")
		assert.Contains(t, sumBuf.String(), "Verified live Costco session (access token expires")
		assert.Contains(t, sumBuf.String(), "refresh token saved")
		assert.Contains(t, sumBuf.String(), "itemize costco -dry-run -days 14 -max 1")

		// Legacy connect summary adapts when providers.costco.account_name points elsewhere.
		cfgPartner := &config.Config{Providers: config.ProvidersConfig{Costco: config.CostcoConfig{AccountName: "partner"}}}
		var partnerSumBuf bytes.Buffer
		require.NoError(t, writeConnectSummary(&partnerSumBuf, cfgPartner, costcoSummary))
		assert.Contains(t, partnerSumBuf.String(), `providers.costco.account_name is set to "partner"`)
		assert.Contains(t, partnerSumBuf.String(), "itemize costco -account default -dry-run -days 14 -max 1")

		// When named accounts/default/ also exists, guide the user to clear account_name rather than targeting named default.
		namedDefDir := filepath.Join(costcoDir, "accounts", "default")
		require.NoError(t, os.MkdirAll(namedDefDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(namedDefDir, "config.json"), []byte(`{"warehouse_number":"421"}`), 0o600))
		var coexistSumBuf bytes.Buffer
		require.NoError(t, writeConnectSummary(&coexistSumBuf, cfgPartner, costcoSummary))
		assert.Contains(t, coexistSumBuf.String(), "clear providers.costco.account_name / COSTCO_ACCOUNT_NAME")
		assert.NotContains(t, coexistSumBuf.String(), "-account default")
		require.NoError(t, os.RemoveAll(filepath.Join(costcoDir, "accounts")))

		// Disconnect removes ~/.costco/tokens.json and clears default config.json so HasCostcoCredentials flips false.
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		tokPath := filepath.Join(costcoDir, "tokens.json")
		cfgPath := filepath.Join(costcoDir, "config.json")
		require.NoError(t, os.WriteFile(tokPath, []byte(`{"id_token":"a","refresh_token":"b"}`), 0o600))
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"email":"member@example.com","warehouse_number":"847"}`), 0o600))

		okCreds, _ := HasCostcoCredentials(&config.Config{}, "")
		assert.True(t, okCreds)

		var outDisc bytes.Buffer
		require.NoError(t, RunDisconnectCommand(t.Context(), &config.Config{}, ConnectDeps{Service: svc}, nil, []string{"costco", "-json"}, &outDisc, io.Discard))
		var discResp DisconnectJSONOutput
		require.NoError(t, json.Unmarshal(outDisc.Bytes(), &discResp))
		assert.True(t, discResp.OK)
		assert.Equal(t, "costco", discResp.Target)
		assert.Empty(t, discResp.Account)
		assert.Equal(t, tokPath, discResp.StorageLocation)
		assert.NoFileExists(t, tokPath)
		assert.NoFileExists(t, cfgPath)

		okCreds, _ = HasCostcoCredentials(&config.Config{}, "")
		assert.False(t, okCreds)

		// Offline doctor surfaces `itemize connect costco` when credentials are missing.
		outcome := checkCostcoDoctor(t.Context(), &config.Config{}, targets.Target{Provider: targets.ProviderCostco}, true, nil)
		assert.Equal(t, "itemize connect costco", outcome.Fix)

		// Custom warehouse preserved on disconnect leaves Costco cleanly unconfigured for sync/discovery.
		require.NoError(t, os.WriteFile(tokPath, []byte(`{"id_token":"a","refresh_token":"b"}`), 0o600))
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"email":"member@example.com","warehouse_number":"421"}`), 0o600))
		require.NoError(t, RunDisconnectCommand(t.Context(), &config.Config{}, ConnectDeps{Service: svc}, nil, []string{"costco"}, io.Discard, io.Discard))
		okCreds, _ = HasCostcoCredentials(&config.Config{}, "")
		assert.False(t, okCreds)
		_, provErr := NewCostcoProviderWithLogger(&config.Config{}, nil, "")
		require.ErrorIs(t, provErr, ErrProviderNotConfigured)

		// Symlinked Costco tokens.json stays discoverable so doctor/sync fail loudly with actionable fix hint.
		if runtime.GOOS != "windows" {
			targetFile := filepath.Join(t.TempDir(), "real-costco.json")
			require.NoError(t, os.WriteFile(targetFile, []byte(`{"id_token":"a","refresh_token":"b"}`), 0o600))
			require.NoError(t, os.Symlink(targetFile, tokPath))

			okSym, symDetail := HasCostcoCredentials(&config.Config{}, "")
			assert.True(t, okSym)
			assert.Contains(t, symDetail, "symlink")

			symOutcome := checkCostcoDoctor(t.Context(), &config.Config{}, targets.Target{Provider: targets.ProviderCostco}, true, nil)
			assert.Equal(t, doctor.StatusFail, symOutcome.Status)
			assert.Contains(t, symOutcome.Detail, "symlink")
			assert.Contains(t, symOutcome.Fix, "remove or move")
			assert.Contains(t, symOutcome.Fix, "itemize connect costco")
			require.NoError(t, os.Remove(tokPath))
		}
	})
}
