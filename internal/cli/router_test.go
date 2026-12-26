package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	learnsvc "github.com/eshaffer321/itemize/internal/application/learn"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/infrastructure/telemetry"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestRouter(t *testing.T, override RouterDeps) *Router {
	t.Helper()
	testenv.Isolate(t)

	deps := RouterDeps{
		LoadConfig: func() *config.Config {
			return &config.Config{}
		},
		NewLogger: func(_ *config.Config, _ bool) (*slog.Logger, func()) {
			return slog.New(slog.NewTextHandler(io.Discard, nil)), func() {}
		},
		IsTerminal: func(_ io.Reader) bool {
			return false
		},
		VersionString: func() string {
			return "itemize test-version"
		},
		InitTelemetry: func() func() {
			return func() {}
		},
		CaptureError:   func(_ error, _, _ string) {},
		CaptureSync:    func(_ string, _ SyncFlags, _ telemetry.SyncMeta, _ *sync.Result) {},
		CaptureCommand: func(_ string, _ telemetry.CommandMeta) {},
		RunServe: func(_ *config.Config, _ *ServeFlags) error {
			t.Fatalf("unexpected RunServe call")
			return nil
		},
		RunCache: func(_ *config.Config, _ []string, _ io.Writer) error {
			t.Fatalf("unexpected RunCache call")
			return nil
		},
		RunUnmatched: func(_ *config.Config, _ []string, _ io.Writer) error {
			t.Fatalf("unexpected RunUnmatched call")
			return nil
		},
		RunStatus: func(_ *config.Config, _ StatusFlags, _ io.Writer) error {
			t.Fatalf("unexpected RunStatus call")
			return nil
		},
		RunHistory: func(_ *config.Config, _ HistoryFlags, _ io.Writer) error {
			t.Fatalf("unexpected RunHistory call")
			return nil
		},
		RunDoctor: func(_ context.Context, _ *config.Config, _ DoctorFlags, _ *slog.Logger, _ io.Writer) (doctor.Report, error) {
			t.Fatalf("unexpected RunDoctor call")
			return doctor.Report{}, nil
		},
		RunMultiSync: func(_ context.Context, _ *config.Config, _ MultiSyncFlags, _ *slog.Logger, _ io.Writer) (*sync.MultiRunResult, error) {
			t.Fatalf("unexpected RunMultiSync call")
			return nil, nil
		},
		RunLearn: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _ io.Reader, _ io.Writer) error {
			t.Fatalf("unexpected RunLearn call")
			return nil
		},
		RunUndo: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _ io.Reader, _ io.Writer) error {
			t.Fatalf("unexpected RunUndo call")
			return nil
		},
		RunOwners: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _ io.Reader, _ io.Writer) error {
			t.Fatalf("unexpected RunOwners call")
			return nil
		},
		RunInit: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _ io.Reader, _, _ io.Writer) (InitResult, error) {
			t.Fatalf("unexpected RunInit call")
			return InitResult{}, nil
		},
		RunAuth: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _, _ io.Writer) error {
			t.Fatalf("unexpected RunAuth call")
			return nil
		},
		RunConnect: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _ io.Reader, _, _ io.Writer) error {
			t.Fatalf("unexpected RunConnect call")
			return nil
		},
		RunDisconnect: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _, _ io.Writer) error {
			t.Fatalf("unexpected RunDisconnect call")
			return nil
		},
		RunTargetRefresh: func(_ context.Context, _ *config.Config, _ bool, _ string, _ io.Writer) error {
			t.Fatalf("unexpected RunTargetRefresh call")
			return nil
		},
		RunTargetSetSession: func(_ context.Context, _ string, _ io.Reader, _ io.Writer) error {
			t.Fatalf("unexpected RunTargetSetSession call")
			return nil
		},
		RunTargetOrders: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ string, _ SyncFlags, _ io.Writer) error {
			t.Fatalf("unexpected RunTargetOrders call")
			return nil
		},
		ListAmazonAccounts: func(_ *config.Config) ([]string, error) {
			t.Fatalf("unexpected ListAmazonAccounts call")
			return nil, nil
		},
		ListCostcoAccounts: func() ([]string, bool, error) {
			return nil, false, nil
		},
		RunAmazonSetup: func(_ context.Context, _ *config.Config, _ AmazonImportOptions) error {
			t.Fatalf("unexpected RunAmazonSetup call")
			return nil
		},
		RunAmazonReturns: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ string, _ io.Writer) error {
			t.Fatalf("unexpected RunAmazonReturns call")
			return nil
		},
		RunAmazonImport: func(_ context.Context, _ *config.Config, _ AmazonImportOptions) error {
			t.Fatalf("unexpected RunAmazonImport call")
			return nil
		},
		RunProviderSync: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ targets.Target, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
			t.Fatalf("unexpected RunProviderSync call")
			return nil, nil
		},
	}

	if override.LoadConfig != nil {
		deps.LoadConfig = override.LoadConfig
	}
	if override.NewLogger != nil {
		deps.NewLogger = override.NewLogger
	}
	if override.IsTerminal != nil {
		deps.IsTerminal = override.IsTerminal
	}
	if override.VersionString != nil {
		deps.VersionString = override.VersionString
	}
	if override.InitTelemetry != nil {
		deps.InitTelemetry = override.InitTelemetry
	}
	if override.CaptureError != nil {
		deps.CaptureError = override.CaptureError
	}
	if override.CaptureSync != nil {
		deps.CaptureSync = override.CaptureSync
	}
	if override.CaptureCommand != nil {
		deps.CaptureCommand = override.CaptureCommand
	}
	if override.RunServe != nil {
		deps.RunServe = override.RunServe
	}
	if override.RunCache != nil {
		deps.RunCache = override.RunCache
	}
	if override.RunUnmatched != nil {
		deps.RunUnmatched = override.RunUnmatched
	}
	if override.RunStatus != nil {
		deps.RunStatus = override.RunStatus
	}
	if override.RunHistory != nil {
		deps.RunHistory = override.RunHistory
	}
	if override.RunDoctor != nil {
		deps.RunDoctor = override.RunDoctor
	}
	if override.RunMultiSync != nil {
		deps.RunMultiSync = override.RunMultiSync
	}
	if override.RunLearn != nil {
		deps.RunLearn = override.RunLearn
	}
	if override.RunUndo != nil {
		deps.RunUndo = override.RunUndo
	}
	if override.RunOwners != nil {
		deps.RunOwners = override.RunOwners
	}
	if override.RunInit != nil {
		deps.RunInit = override.RunInit
	}
	if override.RunAuth != nil {
		deps.RunAuth = override.RunAuth
	}
	if override.RunConnect != nil {
		deps.RunConnect = override.RunConnect
	}
	if override.RunDisconnect != nil {
		deps.RunDisconnect = override.RunDisconnect
	}
	if override.RunTargetRefresh != nil {
		deps.RunTargetRefresh = override.RunTargetRefresh
	}
	if override.RunTargetSetSession != nil {
		deps.RunTargetSetSession = override.RunTargetSetSession
	}
	if override.RunTargetOrders != nil {
		deps.RunTargetOrders = override.RunTargetOrders
	}
	if override.ListAmazonAccounts != nil {
		deps.ListAmazonAccounts = override.ListAmazonAccounts
	}
	if override.ListCostcoAccounts != nil {
		deps.ListCostcoAccounts = override.ListCostcoAccounts
	}
	if override.RunAmazonSetup != nil {
		deps.RunAmazonSetup = override.RunAmazonSetup
	}
	if override.RunAmazonReturns != nil {
		deps.RunAmazonReturns = override.RunAmazonReturns
	}
	if override.RunAmazonImport != nil {
		deps.RunAmazonImport = override.RunAmazonImport
	}
	if override.RunProviderSync != nil {
		deps.RunProviderSync = override.RunProviderSync
	}

	return NewRouter(deps)
}

func runTestCLI(t *testing.T, r *Router, args []string, stdin string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	origOSArgs := slices.Clone(os.Args)
	origArgs := slices.Clone(args)

	code := r.Run(context.Background(), args, strings.NewReader(stdin), &stdout, &stderr)

	assert.Equal(t, origOSArgs, os.Args, "router must never mutate os.Args")
	assert.Equal(t, origArgs, args, "router must never mutate caller args slice")
	return code, stdout.String(), stderr.String()
}

func TestRouter_TopLevelDispatch(t *testing.T) {
	t.Run("empty args prints usage and exits 2", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{})
		code, stdout, stderr := runTestCLI(t, r, nil, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stdout, "Usage: itemize <command> [flags]")
		assert.Empty(t, stderr)
	})

	t.Run("empty slice prints usage and exits 2", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{})
		code, stdout, stderr := runTestCLI(t, r, []string{}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stdout, "Usage: itemize <command> [flags]")
		assert.Empty(t, stderr)
	})

	for _, cmd := range []string{"version", "-version", "--version"} {
		t.Run("version command "+cmd, func(t *testing.T) {
			r := newTestRouter(t, RouterDeps{
				VersionString: func() string { return "itemize v1.2.3" },
			})
			code, stdout, stderr := runTestCLI(t, r, []string{cmd}, "")
			assert.Equal(t, 0, code)
			assert.Equal(t, "itemize v1.2.3\n", stdout)
			assert.Empty(t, stderr)
		})
	}

	for _, command := range []string{"help", "-h", "-help", "--help"} {
		t.Run("top-level help "+command, func(t *testing.T) {
			r := newTestRouter(t, RouterDeps{
				LoadConfig: func() *config.Config {
					t.Fatal("top-level help must not load config")
					return nil
				},
				InitTelemetry: func() func() {
					t.Fatal("top-level help must not initialize telemetry")
					return func() {}
				},
			})
			code, stdout, stderr := runTestCLI(t, r, []string{command}, "")
			assert.Equal(t, ExitCodeOK, code)
			var want bytes.Buffer
			require.NoError(t, PrintUsage(&want))
			assert.Equal(t, want.String(), stdout)
			// Pin the documented command and flag entries independently of PrintUsage.
			for _, entry := range []string{
				"\nCommands:\n",
				"\n  sync ", "\n  status ", "\n  history ", "\n  doctor ",
				"\n  serve ", "\n  amazon ", "\n  costco ", "\n  walmart ",
				"\n  target ", "\n  homedepot ", "\n  cache list ", "\n  unmatched ",
				"\n  learn ", "\n  undo ", "\n  owners ", "\n  auth ",
				"\n  help        Print this usage (also: -h, -help, --help)\n", "\n  version ",
				"\n  -provider name", "\n  -host string", "\n  -dry-run ",
			} {
				assert.Contains(t, stdout, entry)
			}
			assert.Empty(t, stderr)
		})
	}

	t.Run("unknown provider prints message and usage and exits 2", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{})
		code, stdout, stderr := runTestCLI(t, r, []string{"bogus"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stdout, "Unknown provider: bogus\n")
		assert.Contains(t, stdout, "Usage: itemize <command> [flags]")
		assert.Empty(t, stderr)
	})
}

type failingUsageWriter struct{}

func (failingUsageWriter) Write([]byte) (int, error) {
	return 0, errors.New("usage output unavailable")
}

func TestRouter_TopLevelHelpWriteFailure(t *testing.T) {
	assert.NoError(t, PrintUsage(nil))

	for _, command := range []string{"help", "-h", "-help", "--help"} {
		t.Run(command, func(t *testing.T) {
			r := newTestRouter(t, RouterDeps{
				LoadConfig: func() *config.Config {
					t.Fatal("top-level help must not load config")
					return nil
				},
			})
			var stderr bytes.Buffer
			code := r.Run(context.Background(), []string{command}, strings.NewReader(""), failingUsageWriter{}, &stderr)
			assert.Equal(t, ExitCodeError, code)
			assert.Contains(t, stderr.String(), "usage output unavailable")
		})
	}
}

func TestRouter_OtherUsageWriteFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"empty args", nil},
		{"empty slice", []string{}},
		{"unknown command", []string{"bogus"}},
		{"cache help", []string{"cache", "help"}},
		{"cache -h", []string{"cache", "-h"}},
		{"cache -help", []string{"cache", "-help"}},
		{"cache --help", []string{"cache", "--help"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestRouter(t, RouterDeps{
				LoadConfig: func() *config.Config {
					t.Fatal("usage must not load config")
					return nil
				},
			})
			var stderr bytes.Buffer
			code := r.Run(context.Background(), tc.args, strings.NewReader(""), failingUsageWriter{}, &stderr)
			assert.Equal(t, ExitCodeError, code)
			assert.Contains(t, stderr.String(), "usage output unavailable")
		})
	}
}

type failAfterUnknownHeaderWriter struct {
	buf bytes.Buffer
}

func (w *failAfterUnknownHeaderWriter) Write(p []byte) (int, error) {
	if w.buf.Len() > 0 {
		return 0, errors.New("usage output unavailable")
	}
	return w.buf.Write(p)
}

func TestRouter_UnknownCommandUsageWriteFailure(t *testing.T) {
	r := newTestRouter(t, RouterDeps{})
	var stdout failAfterUnknownHeaderWriter
	var stderr bytes.Buffer
	code := r.Run(context.Background(), []string{"bogus"}, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, ExitCodeError, code)
	assert.Equal(t, "Unknown provider: bogus\n", stdout.buf.String())
	assert.Contains(t, stderr.String(), "usage output unavailable")
}

func TestRouter_Serve(t *testing.T) {
	t.Run("default host 127.0.0.1 and port 8080", func(t *testing.T) {
		var gotFlags *ServeFlags
		r := newTestRouter(t, RouterDeps{
			RunServe: func(_ *config.Config, flags *ServeFlags) error {
				gotFlags = flags
				return nil
			},
		})
		code, stdout, stderr := runTestCLI(t, r, []string{"serve"}, "")
		assert.Equal(t, 0, code)
		assert.Empty(t, stdout)
		assert.Empty(t, stderr)
		require.NotNil(t, gotFlags)
		assert.Equal(t, "127.0.0.1", gotFlags.Host)
		assert.Equal(t, 8080, gotFlags.Port)
		assert.False(t, gotFlags.Verbose)
	})

	t.Run("custom port and verbose", func(t *testing.T) {
		var gotFlags *ServeFlags
		r := newTestRouter(t, RouterDeps{
			RunServe: func(_ *config.Config, flags *ServeFlags) error {
				gotFlags = flags
				return nil
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"serve", "-port", "9090", "-verbose"}, "")
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
		require.NotNil(t, gotFlags)
		assert.Equal(t, "127.0.0.1", gotFlags.Host)
		assert.Equal(t, 9090, gotFlags.Port)
		assert.True(t, gotFlags.Verbose)
	})

	t.Run("custom host, port, and verbose", func(t *testing.T) {
		var gotFlags *ServeFlags
		r := newTestRouter(t, RouterDeps{
			RunServe: func(_ *config.Config, flags *ServeFlags) error {
				gotFlags = flags
				return nil
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"serve", "-host", "0.0.0.0", "-port", "8085", "-verbose"}, "")
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
		require.NotNil(t, gotFlags)
		assert.Equal(t, "0.0.0.0", gotFlags.Host)
		assert.Equal(t, 8085, gotFlags.Port)
		assert.True(t, gotFlags.Verbose)
	})

	t.Run("IPv6 host", func(t *testing.T) {
		var gotFlags *ServeFlags
		r := newTestRouter(t, RouterDeps{
			RunServe: func(_ *config.Config, flags *ServeFlags) error {
				gotFlags = flags
				return nil
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"serve", "-host", "::1"}, "")
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
		require.NotNil(t, gotFlags)
		assert.Equal(t, "::1", gotFlags.Host)
		assert.Equal(t, 8080, gotFlags.Port)
	})

	t.Run("serve error captures telemetry and exits 1", func(t *testing.T) {
		var capErr error
		var capProvider, capStage string
		r := newTestRouter(t, RouterDeps{
			RunServe: func(_ *config.Config, _ *ServeFlags) error {
				return errors.New("port busy")
			},
			CaptureError: func(err error, provider, stage string) {
				capErr, capProvider, capStage = err, provider, stage
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"serve"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "Error: Server error: port busy")
		assert.EqualError(t, capErr, "port busy")
		assert.Equal(t, "serve", capProvider)
		assert.Equal(t, "serve", capStage)
	})

	t.Run("help exits 0 and invalid flag exits 2", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{})
		code, _, stderr := runTestCLI(t, r, []string{"serve", "-h"}, "")
		assert.Equal(t, 0, code)
		assert.Contains(t, stderr, "-host")
		assert.Contains(t, stderr, "-port")

		code, _, stderr = runTestCLI(t, r, []string{"serve", "-bogus"}, "")
		assert.Equal(t, 2, code)
		assert.Contains(t, stderr, "flag provided but not defined: -bogus")
	})

	t.Run("usage output documents -host flag", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, PrintUsage(&buf))
		assert.Contains(t, buf.String(), "-host")
	})
}

func TestRouter_Cache(t *testing.T) {
	for _, sub := range [][]string{
		{"cache", "list", "foo"},
		{"cache", "delete", "bar"},
		{"cache", "clear"},
		{"cache", "suggest-rules"},
	} {
		t.Run(strings.Join(sub, " "), func(t *testing.T) {
			var gotArgs []string
			r := newTestRouter(t, RouterDeps{
				RunCache: func(_ *config.Config, args []string, out io.Writer) error {
					gotArgs = append([]string(nil), args...)
					_, _ = io.WriteString(out, "cache ok\n")
					return nil
				},
			})
			code, stdout, stderr := runTestCLI(t, r, sub, "")
			assert.Equal(t, 0, code)
			assert.Equal(t, sub[1:], gotArgs)
			assert.Equal(t, "cache ok\n", stdout)
			assert.Empty(t, stderr)
		})
	}

	t.Run("cache error exits 1", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{
			RunCache: func(_ *config.Config, _ []string, _ io.Writer) error {
				return errors.New("bad subcommand")
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"cache"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "Error: bad subcommand")
	})
}

func TestRouter_Doctor(t *testing.T) {
	t.Run("healthy report exits 0 and forwards flags", func(t *testing.T) {
		var gotFlags DoctorFlags
		var gotVerbose bool
		r := newTestRouter(t, RouterDeps{
			NewLogger: func(_ *config.Config, verbose bool) (*slog.Logger, func()) {
				gotVerbose = verbose
				return slog.New(slog.NewTextHandler(io.Discard, nil)), func() {}
			},
			RunDoctor: func(_ context.Context, _ *config.Config, flags DoctorFlags, _ *slog.Logger, out io.Writer) (doctor.Report, error) {
				gotFlags = flags
				_, _ = io.WriteString(out, "ok\n")
				return doctor.Report{Summary: doctor.Summary{OK: 2}}, nil
			},
		})
		code, stdout, stderr := runTestCLI(t, r, []string{"doctor", "-offline", "-json", "-providers", "monarch", "-verbose"}, "")
		assert.Equal(t, 0, code)
		assert.Equal(t, "ok\n", stdout)
		assert.Empty(t, stderr)
		assert.True(t, gotVerbose)
		assert.True(t, gotFlags.Offline)
		assert.True(t, gotFlags.JSON)
		assert.Equal(t, "monarch", gotFlags.Providers)
	})

	t.Run("report with failures exits 1", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{
			RunDoctor: func(_ context.Context, _ *config.Config, _ DoctorFlags, _ *slog.Logger, _ io.Writer) (doctor.Report, error) {
				return doctor.Report{
					Checks:  []doctor.CheckResult{{Status: doctor.StatusFail}},
					Summary: doctor.Summary{Failed: 1},
				}, nil
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"doctor"}, "")
		assert.Equal(t, 1, code)
		assert.Empty(t, stderr)
	})

	t.Run("doctor execution error exits 1", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{
			RunDoctor: func(_ context.Context, _ *config.Config, _ DoctorFlags, _ *slog.Logger, _ io.Writer) (doctor.Report, error) {
				return doctor.Report{}, errors.New("boom")
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"doctor"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "Error: boom")
	})

	t.Run("help exits 0 and invalid flag or positional arg exits 2", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{})
		code, _, stderr := runTestCLI(t, r, []string{"doctor", "-h"}, "")
		assert.Equal(t, 0, code)
		assert.Contains(t, stderr, "itemize doctor [flags]")

		code, _, stderr = runTestCLI(t, r, []string{"doctor", "-bogus"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "Error:")

		code, _, stderr = runTestCLI(t, r, []string{"doctor", "extra"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "unexpected positional arguments")
	})
}

func TestRouter_MultiSync(t *testing.T) {
	t.Run("success captures sync for each target", func(t *testing.T) {
		var captured []string
		flushed := false
		r := newTestRouter(t, RouterDeps{
			InitTelemetry: func() func() {
				return func() { flushed = true }
			},
			RunMultiSync: func(_ context.Context, _ *config.Config, flags MultiSyncFlags, _ *slog.Logger, _ io.Writer) (*sync.MultiRunResult, error) {
				assert.True(t, flags.DryRun)
				return &sync.MultiRunResult{
					Targets: []sync.TargetRunResult{
						{
							Target: targets.Target{Provider: "costco", LookbackDays: 7, MaxOrders: 2},
							Result: &sync.Result{ProcessedCount: 1},
						},
						{
							Target: targets.Target{Provider: "amazon", Account: "wife", LookbackDays: 14},
							Result: &sync.Result{ProcessedCount: 2},
						},
					},
				}, nil
			},
			CaptureSync: func(provider string, flags SyncFlags, meta telemetry.SyncMeta, _ *sync.Result) {
				assert.Equal(t, "sync", meta.Invocation)
				captured = append(captured, provider+":"+flags.Account)
			},
		})

		code, _, stderr := runTestCLI(t, r, []string{"sync", "-dry-run"}, "")
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
		assert.True(t, flushed)
		assert.Equal(t, []string{"costco:", "amazon:wife"}, captured)
	})

	t.Run("quit prints early-exit notice and exits 0", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{
			RunMultiSync: func(_ context.Context, _ *config.Config, _ MultiSyncFlags, _ *slog.Logger, _ io.Writer) (*sync.MultiRunResult, error) {
				return &sync.MultiRunResult{Quit: true}, nil
			},
		})
		code, stdout, stderr := runTestCLI(t, r, []string{"sync"}, "")
		assert.Equal(t, 0, code)
		assert.Contains(t, stdout, "Review ended early; remaining targets/orders were not processed.")
		assert.Empty(t, stderr)
	})

	t.Run("target failure captures error and sync and exits 1", func(t *testing.T) {
		var capErrProviders []string
		var capSyncProviders []string
		r := newTestRouter(t, RouterDeps{
			RunMultiSync: func(_ context.Context, _ *config.Config, _ MultiSyncFlags, _ *slog.Logger, _ io.Writer) (*sync.MultiRunResult, error) {
				return &sync.MultiRunResult{
					FailedTargets: 1,
					Targets: []sync.TargetRunResult{
						{Target: targets.Target{Provider: "walmart"}, Err: errors.New("auth failed")},
						{Target: targets.Target{Provider: "costco"}, Result: &sync.Result{ProcessedCount: 1}},
					},
				}, nil
			},
			CaptureError: func(_ error, provider, stage string) {
				capErrProviders = append(capErrProviders, provider+":"+stage)
			},
			CaptureSync: func(provider string, _ SyncFlags, _ telemetry.SyncMeta, _ *sync.Result) {
				capSyncProviders = append(capSyncProviders, provider)
			},
		})
		code, _, _ := runTestCLI(t, r, []string{"sync"}, "")
		assert.Equal(t, ExitCodeAuth, code)
		assert.Equal(t, []string{"walmart:sync"}, capErrProviders)
		assert.Equal(t, []string{"costco"}, capSyncProviders)
	})

	t.Run("RunMultiSync error preserves stage and exits 1", func(t *testing.T) {
		var capProvider, capStage string
		r := newTestRouter(t, RouterDeps{
			RunMultiSync: func(_ context.Context, _ *config.Config, _ MultiSyncFlags, _ *slog.Logger, _ io.Writer) (*sync.MultiRunResult, error) {
				return nil, &stagedError{stage: "init", err: errors.New("db failed")}
			},
			CaptureError: func(_ error, provider, stage string) {
				capProvider, capStage = provider, stage
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"sync"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "Error: db failed")
		assert.Equal(t, "sync", capProvider)
		assert.Equal(t, "init", capStage)
	})

	t.Run("interactive review requires TTY", func(t *testing.T) {
		rNonTTY := newTestRouter(t, RouterDeps{
			IsTerminal: func(_ io.Reader) bool { return false },
		})
		code, _, stderr := runTestCLI(t, rNonTTY, []string{"sync", "-interactive"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "not a TTY")

		code, _, stderr = runTestCLI(t, rNonTTY, []string{"sync", "-review-low"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "not a TTY")

		rTTY := newTestRouter(t, RouterDeps{
			IsTerminal: func(_ io.Reader) bool { return true },
			RunMultiSync: func(_ context.Context, _ *config.Config, flags MultiSyncFlags, _ *slog.Logger, _ io.Writer) (*sync.MultiRunResult, error) {
				assert.True(t, flags.Interactive)
				return &sync.MultiRunResult{}, nil
			},
		})
		code, _, stderr = runTestCLI(t, rTTY, []string{"sync", "-interactive"}, "")
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
	})

	t.Run("help exits 0 and invalid flag or days exits 2", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{})
		code, _, stderr := runTestCLI(t, r, []string{"sync", "-h"}, "")
		assert.Equal(t, 0, code)
		assert.Contains(t, stderr, "itemize sync [flags]")

		code, _, stderr = runTestCLI(t, r, []string{"sync", "-bogus"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "Error:")

		code, _, stderr = runTestCLI(t, r, []string{"sync", "-days", "0"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "-days must be greater than 0")
	})
}

func TestRouter_Learn(t *testing.T) {
	t.Run("forwards args, stdin, stdout and detects verbose", func(t *testing.T) {
		var gotVerbose bool
		var gotArgs []string
		var gotStdin string
		r := newTestRouter(t, RouterDeps{
			NewLogger: func(_ *config.Config, verbose bool) (*slog.Logger, func()) {
				gotVerbose = verbose
				return slog.New(slog.NewTextHandler(io.Discard, nil)), func() {}
			},
			RunLearn: func(_ context.Context, _ *config.Config, _ *slog.Logger, args []string, in io.Reader, out io.Writer) error {
				gotArgs = append([]string(nil), args...)
				b, _ := io.ReadAll(in)
				gotStdin = string(b)
				_, _ = io.WriteString(out, "learned 2\n")
				return nil
			},
		})
		code, stdout, stderr := runTestCLI(t, r, []string{"learn", "-days", "7", "-verbose"}, "y\n")
		assert.Equal(t, 0, code)
		assert.True(t, gotVerbose)
		assert.Equal(t, []string{"-days", "7", "-verbose"}, gotArgs)
		assert.Equal(t, "y\n", gotStdin)
		assert.Equal(t, "learned 2\n", stdout)
		assert.Empty(t, stderr)
	})

	t.Run("learn error exits 1", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{
			RunLearn: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _ io.Reader, _ io.Writer) error {
				return errors.New("no monarch cookie")
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"learn"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "Error: no monarch cookie")
	})

	t.Run("owners routes args and stdio", func(t *testing.T) {
		var gotArgs []string
		r := newTestRouter(t, RouterDeps{
			RunOwners: func(_ context.Context, _ *config.Config, _ *slog.Logger, args []string, _ io.Reader, out io.Writer) error {
				gotArgs = append([]string(nil), args...)
				_, _ = io.WriteString(out, "owners ok\n")
				return nil
			},
		})
		code, stdout, stderr := runTestCLI(t, r, []string{"owners", "set", "amazon:wife", "Jane"}, "")
		assert.Equal(t, 0, code)
		assert.Equal(t, []string{"set", "amazon:wife", "Jane"}, gotArgs)
		assert.Equal(t, "owners ok\n", stdout)
		assert.Empty(t, stderr)
	})
}

func TestRouter_Undo(t *testing.T) {
	t.Run("forwards args, stdio, and verbose flag", func(t *testing.T) {
		var gotVerbose bool
		var gotArgs []string
		var gotStdin string
		r := newTestRouter(t, RouterDeps{
			NewLogger: func(_ *config.Config, verbose bool) (*slog.Logger, func()) {
				gotVerbose = verbose
				return slog.New(slog.NewTextHandler(io.Discard, nil)), func() {}
			},
			RunUndo: func(_ context.Context, _ *config.Config, _ *slog.Logger, args []string, in io.Reader, out io.Writer) error {
				gotArgs = append([]string(nil), args...)
				b, _ := io.ReadAll(in)
				gotStdin = string(b)
				_, _ = io.WriteString(out, "undo ok\n")
				return nil
			},
		})
		code, stdout, stderr := runTestCLI(t, r, []string{"undo", "ORD-1", "-dry-run", "-verbose"}, "y\n")
		assert.Equal(t, 0, code)
		assert.True(t, gotVerbose)
		assert.Equal(t, []string{"ORD-1", "-dry-run", "-verbose"}, gotArgs)
		assert.Equal(t, "y\n", gotStdin)
		assert.Equal(t, "undo ok\n", stdout)
		assert.Empty(t, stderr)
	})

	t.Run("undo error exits 1", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{
			RunUndo: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _ io.Reader, _ io.Writer) error {
				return errors.New("order not found")
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"undo", "ORD-X", "-yes"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "Error: order not found")
	})
}

func TestRouter_ProviderSyncAndValidation(t *testing.T) {
	for _, provider := range []string{"costco", "walmart", "amazon", "target", "homedepot"} {
		t.Run("standard sync "+provider, func(t *testing.T) {
			var gotProvider string
			var gotFlags SyncFlags
			var capProvider string
			r := newTestRouter(t, RouterDeps{
				RunProviderSync: func(_ context.Context, _ *config.Config, _ *slog.Logger, target targets.Target, flags SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
					gotProvider = target.Provider
					gotFlags = flags
					return &sync.Result{ProcessedCount: 3}, nil
				},
				CaptureSync: func(p string, _ SyncFlags, meta telemetry.SyncMeta, _ *sync.Result) {
					assert.Equal(t, "single", meta.Invocation)
					capProvider = p
				},
			})
			args := []string{provider, "-dry-run", "-days", "7", "-max", "5", "-force", "-no-cache"}
			if provider != "walmart" {
				args = append(args, "-order-id", "ORD-1")
			}
			code, _, stderr := runTestCLI(t, r, args, "")
			assert.Equal(t, 0, code)
			assert.Empty(t, stderr)
			assert.Equal(t, provider, gotProvider)
			assert.Equal(t, provider, capProvider)
			assert.True(t, gotFlags.DryRun)
			assert.Equal(t, 7, gotFlags.LookbackDays)
			assert.Equal(t, 5, gotFlags.MaxOrders)
			assert.True(t, gotFlags.Force)
			assert.True(t, gotFlags.NoCache)
			if provider != "walmart" {
				assert.Equal(t, "ORD-1", gotFlags.OrderID)
			}
		})
	}

	t.Run("quit notice and sync error telemetry", func(t *testing.T) {
		rQuit := newTestRouter(t, RouterDeps{
			RunProviderSync: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ targets.Target, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
				return &sync.Result{Quit: true}, nil
			},
		})
		code, stdout, _ := runTestCLI(t, rQuit, []string{"walmart"}, "")
		assert.Equal(t, 0, code)
		assert.Contains(t, stdout, "Review ended early; remaining orders were not processed.")

		var capProvider, capStage string
		rErr := newTestRouter(t, RouterDeps{
			RunProviderSync: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ targets.Target, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
				return nil, &stagedError{stage: "provider_create", err: errors.New("bad creds")}
			},
			CaptureError: func(_ error, provider, stage string) {
				capProvider, capStage = provider, stage
			},
		})
		code, _, stderr := runTestCLI(t, rErr, []string{"costco"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "Error: bad creds")
		assert.Equal(t, "costco", capProvider)
		assert.Equal(t, "provider_create", capStage)
	})

	t.Run("amazon positional shorthand and cookie-file override", func(t *testing.T) {
		var gotAccount string
		var gotFlags SyncFlags
		var gotCookieFile string
		r := newTestRouter(t, RouterDeps{
			RunProviderSync: func(_ context.Context, cfg *config.Config, _ *slog.Logger, target targets.Target, flags SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
				assert.Equal(t, "amazon", target.Provider)
				gotAccount = target.Account
				gotFlags = flags
				gotCookieFile = cfg.Providers.Amazon.CookieFile
				return &sync.Result{}, nil
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"amazon", "wife", "-dry-run", "-days", "7", "-cookie-file", "/tmp/c.json"}, "")
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
		assert.Equal(t, "wife", gotAccount)
		assert.True(t, gotFlags.DryRun)
		assert.Equal(t, 7, gotFlags.LookbackDays)
		assert.Equal(t, []string{"wife"}, gotFlags.ExtraArgs)
		assert.Equal(t, "/tmp/c.json", gotCookieFile)
	})

	t.Run("amazon flag before positional and conflicting -account", func(t *testing.T) {
		var gotAccount string
		var gotFlags SyncFlags
		r := newTestRouter(t, RouterDeps{
			RunProviderSync: func(_ context.Context, _ *config.Config, _ *slog.Logger, target targets.Target, flags SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
				gotAccount = target.Account
				gotFlags = flags
				return &sync.Result{}, nil
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"amazon", "-dry-run", "wife"}, "")
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
		assert.Equal(t, "wife", gotAccount)
		assert.True(t, gotFlags.DryRun)

		code, _, stderr = runTestCLI(t, r, []string{"amazon", "wife", "-account", "personal"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "use either -account or a positional account, not both")
	})

	t.Run("non-sync commands do not initialize telemetry and sync flushes telemetry", func(t *testing.T) {
		initCount := 0
		flushCount := 0
		r := newTestRouter(t, RouterDeps{
			InitTelemetry: func() func() {
				initCount++
				return func() { flushCount++ }
			},
			ListAmazonAccounts: func(_ *config.Config) ([]string, error) { return nil, nil },
			RunProviderSync: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ targets.Target, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
				return &sync.Result{}, nil
			},
		})

		code, _, _ := runTestCLI(t, r, []string{"walmart", "-h"}, "")
		assert.Equal(t, 0, code)
		code, _, _ = runTestCLI(t, r, []string{"amazon", "-list-accounts"}, "")
		assert.Equal(t, 0, code)
		assert.Equal(t, 0, initCount, "help and non-sync subcommands should not initialize telemetry")

		code, _, _ = runTestCLI(t, r, []string{"walmart", "-dry-run"}, "")
		assert.Equal(t, 0, code)
		assert.Equal(t, 1, initCount)
		assert.Equal(t, 1, flushCount)
	})

	t.Run("provider sync fallback error stage", func(t *testing.T) {
		var capStage string
		r := newTestRouter(t, RouterDeps{
			RunProviderSync: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ targets.Target, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
				return nil, errors.New("unexpected failure")
			},
			CaptureError: func(_ error, _, stage string) {
				capStage = stage
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"walmart"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "Error: unexpected failure")
		assert.Equal(t, "sync", capStage)
	})

	t.Run("validation errors and help/invalid flags", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{})

		code, _, stderr := runTestCLI(t, r, []string{"walmart", "-account", "foo"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "-account is only supported for the amazon, target, and costco providers")

		code, _, stderr = runTestCLI(t, r, []string{"homedepot", "-account", "foo"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "-account is only supported for the amazon, target, and costco providers")

		code, _, stderr = runTestCLI(t, r, []string{"costco", "-account", "../evil"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "invalid Costco account name")

		for _, provider := range []string{"walmart", "costco", "target"} {
			code, _, stderr = runTestCLI(t, r, []string{provider, "unexpected"}, "")
			assert.Equal(t, ExitCodeUsage, code)
			assert.Contains(t, stderr, "Unexpected positional arguments")
		}

		code, _, stderr = runTestCLI(t, r, []string{"walmart", "-interactive"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "not a TTY")

		code, _, stderr = runTestCLI(t, r, []string{"amazon", "-h"}, "")
		assert.Equal(t, 0, code)
		assert.Contains(t, stderr, "itemize amazon setup -account <name>")

		code, _, stderr = runTestCLI(t, r, []string{"walmart", "-h"}, "")
		assert.Equal(t, 0, code)
		assert.Contains(t, stderr, "Sync Flags:")

		code, _, stderr = runTestCLI(t, r, []string{"walmart", "-bogus"}, "")
		assert.Equal(t, 2, code)
		assert.Contains(t, stderr, "flag provided but not defined: -bogus")
	})
}

func TestRouter_AmazonSubcommands(t *testing.T) {
	t.Run("amazon setup with flag and positional", func(t *testing.T) {
		for _, args := range [][]string{
			{"amazon", "setup", "-account", "wife"},
			{"amazon", "setup", "wife"},
		} {
			var gotOpts AmazonImportOptions
			r := newTestRouter(t, RouterDeps{
				RunAmazonSetup: func(_ context.Context, _ *config.Config, opts AmazonImportOptions) error {
					gotOpts = opts
					return nil
				},
			})
			code, _, stderr := runTestCLI(t, r, args, "")
			assert.Equal(t, 0, code)
			assert.Empty(t, stderr)
			assert.Equal(t, "wife", gotOpts.Account)
		}
	})

	t.Run("amazon setup rejects import-browser-profile and bad account", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{})

		code, _, stderr := runTestCLI(t, r, []string{"amazon", "setup", "-account", "wife", "-import-browser-profile", "/tmp/p"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "omit -import-browser-profile")

		code, _, stderr = runTestCLI(t, r, []string{"amazon", "setup", "-account", "bad/name"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "invalid Amazon account name")

		code, _, stderr = runTestCLI(t, r, []string{"amazon", "setup"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "amazon setup requires -account")

		code, _, stderr = runTestCLI(t, r, []string{"amazon", "setup", "a", "b"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "unexpected arguments")
	})

	t.Run("amazon returns with flag, positional, and error", func(t *testing.T) {
		for _, args := range [][]string{
			{"amazon", "returns", "-account", "wife"},
			{"amazon", "returns", "wife"},
		} {
			var gotAccount string
			r := newTestRouter(t, RouterDeps{
				RunAmazonReturns: func(_ context.Context, _ *config.Config, _ *slog.Logger, account string, out io.Writer) error {
					gotAccount = account
					_, _ = io.WriteString(out, "[]\n")
					return nil
				},
			})
			code, stdout, stderr := runTestCLI(t, r, args, "")
			assert.Equal(t, 0, code)
			assert.Equal(t, "wife", gotAccount)
			assert.Equal(t, "[]\n", stdout)
			assert.Empty(t, stderr)
		}

		rErr := newTestRouter(t, RouterDeps{
			RunAmazonReturns: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ string, _ io.Writer) error {
				return errors.New("fetch failed")
			},
		})
		code, _, stderr := runTestCLI(t, rErr, []string{"amazon", "returns", "-account", "wife"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "Error: fetch failed")
	})

	t.Run("amazon -list-accounts cases", func(t *testing.T) {
		rEmpty := newTestRouter(t, RouterDeps{
			ListAmazonAccounts: func(_ *config.Config) ([]string, error) { return nil, nil },
		})
		code, stdout, _ := runTestCLI(t, rEmpty, []string{"amazon", "-list-accounts"}, "")
		assert.Equal(t, 0, code)
		assert.Contains(t, stdout, "No saved Amazon accounts found.")

		rPop := newTestRouter(t, RouterDeps{
			ListAmazonAccounts: func(_ *config.Config) ([]string, error) { return []string{"personal", "wife"}, nil },
		})
		code, stdout, _ = runTestCLI(t, rPop, []string{"amazon", "-list-accounts"}, "")
		assert.Equal(t, 0, code)
		assert.Contains(t, stdout, "Saved Amazon accounts:\n  personal\n  wife\n")

		// Positional account + -list-accounts rejects extra account args in either order
		code, _, stderr := runTestCLI(t, rPop, []string{"amazon", "-list-accounts", "wife"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "-list-accounts does not accept account arguments")

		code, _, stderr = runTestCLI(t, rPop, []string{"amazon", "wife", "-list-accounts"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "-list-accounts does not accept account arguments")

		// Single-account provider rejects -list-accounts on stdout with exit 2
		code, stdout, _ = runTestCLI(t, rPop, []string{"walmart", "-list-accounts"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stdout, "-list-accounts is only supported for the amazon and costco providers")
	})

	t.Run("amazon -import-browser-profile and non-amazon rejection", func(t *testing.T) {
		var gotOpts AmazonImportOptions
		r := newTestRouter(t, RouterDeps{
			RunAmazonImport: func(_ context.Context, _ *config.Config, opts AmazonImportOptions) error {
				gotOpts = opts
				return nil
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"amazon", "-import-browser-profile", "/tmp/prof", "-account", "wife", "-headless", "-skip-auth-check"}, "")
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
		assert.Equal(t, "/tmp/prof", gotOpts.ProfileDir)
		assert.Equal(t, "wife", gotOpts.Account)
		assert.True(t, gotOpts.Headless)
		assert.True(t, gotOpts.SkipAuthCheck)

		code, stdout, _ := runTestCLI(t, r, []string{"costco", "-import-browser-profile", "/tmp/prof"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stdout, "-import-browser-profile is only supported for the amazon provider")

		// Import error stays on terminal stderr without sending telemetry.
		capCalled := false
		rErr := newTestRouter(t, RouterDeps{
			RunAmazonImport: func(_ context.Context, _ *config.Config, _ AmazonImportOptions) error {
				return errors.New("profile missing")
			},
			CaptureError: func(_ error, _, _ string) {
				capCalled = true
			},
		})
		code, _, stderr = runTestCLI(t, rErr, []string{"amazon", "-import-browser-profile", "/tmp/prof"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "Error: Amazon authentication failed: profile missing")
		assert.False(t, capCalled)
	})

	t.Run("amazon setup and import do not let cfg CookieFile hijack named accounts", func(t *testing.T) {
		cfgWithCookie := func() *config.Config {
			cfg := &config.Config{}
			cfg.Providers.Amazon.CookieFile = "/configured/default-amazon.json"
			return cfg
		}

		// 1. Named import omits cfg.Providers.Amazon.CookieFile so it writes ~/.amazon-go/cookies-wife.json.
		var gotImportOpts AmazonImportOptions
		rImport := newTestRouter(t, RouterDeps{
			LoadConfig: cfgWithCookie,
			RunAmazonImport: func(_ context.Context, _ *config.Config, opts AmazonImportOptions) error {
				gotImportOpts = opts
				return nil
			},
		})
		code, _, stderr := runTestCLI(t, rImport, []string{"amazon", "-import-browser-profile", "/tmp/prof", "-account", "wife"}, "")
		assert.Equal(t, 0, code, stderr)
		assert.Equal(t, "wife", gotImportOpts.Account)
		assert.Empty(t, gotImportOpts.CookieFile, "configured CookieFile must not override named account import")

		// 2. Unnamed import falls back to cfg.Providers.Amazon.CookieFile.
		gotImportOpts = AmazonImportOptions{}
		code, _, stderr = runTestCLI(t, rImport, []string{"amazon", "-import-browser-profile", "/tmp/prof"}, "")
		assert.Equal(t, 0, code, stderr)
		assert.Empty(t, gotImportOpts.Account)
		assert.Equal(t, "/configured/default-amazon.json", gotImportOpts.CookieFile)

		// 3. Explicit -cookie-file overrides even when a named account is passed.
		gotImportOpts = AmazonImportOptions{}
		code, _, stderr = runTestCLI(t, rImport, []string{"amazon", "-import-browser-profile", "/tmp/prof", "-account", "wife", "-cookie-file", "/explicit/override.json"}, "")
		assert.Equal(t, 0, code, stderr)
		assert.Equal(t, "wife", gotImportOpts.Account)
		assert.Equal(t, "/explicit/override.json", gotImportOpts.CookieFile)

		// 4. amazon setup -account wife does not inherit cfg.Providers.Amazon.CookieFile.
		var gotSetupOpts AmazonImportOptions
		rSetup := newTestRouter(t, RouterDeps{
			LoadConfig: cfgWithCookie,
			RunAmazonSetup: func(_ context.Context, _ *config.Config, opts AmazonImportOptions) error {
				gotSetupOpts = opts
				return nil
			},
		})
		code, _, stderr = runTestCLI(t, rSetup, []string{"amazon", "setup", "-account", "wife"}, "")
		assert.Equal(t, 0, code, stderr)
		assert.Equal(t, "wife", gotSetupOpts.Account)
		assert.Empty(t, gotSetupOpts.CookieFile, "configured CookieFile must not override named amazon setup")
	})
}

func TestRouter_TargetSubcommands(t *testing.T) {
	t.Run("target set-session forwards stdin and stdout", func(t *testing.T) {
		var gotAccount, gotStdin string
		r := newTestRouter(t, RouterDeps{
			RunTargetSetSession: func(_ context.Context, account string, in io.Reader, out io.Writer) error {
				gotAccount = account
				b, _ := io.ReadAll(in)
				gotStdin = string(b)
				_, _ = io.WriteString(out, "saved\n")
				return nil
			},
		})
		code, stdout, stderr := runTestCLI(t, r, []string{"target", "set-session", "-account", "personal"}, "curl https://target.com")
		assert.Equal(t, 0, code)
		assert.Equal(t, "personal", gotAccount)
		assert.Equal(t, "curl https://target.com", gotStdin)
		assert.Equal(t, "saved\n", stdout)
		assert.Empty(t, stderr)
	})

	t.Run("target refresh forwards verbose and account", func(t *testing.T) {
		var gotAccount string
		var gotVerbose bool
		r := newTestRouter(t, RouterDeps{
			RunTargetRefresh: func(_ context.Context, _ *config.Config, verbose bool, account string, out io.Writer) error {
				gotVerbose = verbose
				gotAccount = account
				_, _ = io.WriteString(out, "renewed\n")
				return nil
			},
		})
		code, stdout, stderr := runTestCLI(t, r, []string{"target", "refresh", "-account", "personal", "-verbose"}, "")
		assert.Equal(t, 0, code)
		assert.True(t, gotVerbose)
		assert.Equal(t, "personal", gotAccount)
		assert.Equal(t, "renewed\n", stdout)
		assert.Empty(t, stderr)
	})

	t.Run("target orders forwards days/max and order-id", func(t *testing.T) {
		var gotAccount string
		var gotFlags SyncFlags
		r := newTestRouter(t, RouterDeps{
			RunTargetOrders: func(_ context.Context, _ *config.Config, _ *slog.Logger, account string, flags SyncFlags, _ io.Writer) error {
				gotAccount = account
				gotFlags = flags
				return nil
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"target", "orders", "-account", "personal", "-days", "7", "-max", "3"}, "")
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
		assert.Equal(t, "personal", gotAccount)
		assert.Equal(t, 7, gotFlags.LookbackDays)
		assert.Equal(t, 3, gotFlags.MaxOrders)

		code, _, stderr = runTestCLI(t, r, []string{"target", "orders", "-account", "personal", "-order-id", "123"}, "")
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
		assert.Equal(t, "123", gotFlags.OrderID)
	})

	t.Run("target rejects invalid account name", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{})
		code, _, stderr := runTestCLI(t, r, []string{"target", "-account", "bad/name"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "invalid Target account name")
	})

	t.Run("target subcommand error paths and interactive TTY check", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{
			RunTargetSetSession: func(_ context.Context, _ string, _ io.Reader, _ io.Writer) error {
				return errors.New("invalid curl")
			},
			RunTargetRefresh: func(_ context.Context, _ *config.Config, _ bool, _ string, _ io.Writer) error {
				return errors.New("refresh expired")
			},
			RunTargetOrders: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ string, _ SyncFlags, _ io.Writer) error {
				return errors.New("fetch failed")
			},
		})

		code, _, stderr := runTestCLI(t, r, []string{"target", "set-session", "-account", "personal"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "Error: Target session for personal: invalid curl")

		code, _, stderr = runTestCLI(t, r, []string{"target", "refresh", "-account", "personal"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "Error: Target login for personal: refresh expired")

		code, _, stderr = runTestCLI(t, r, []string{"target", "orders", "-account", "personal"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "Error: fetch failed")

		code, _, stderr = runTestCLI(t, r, []string{"target", "orders", "-interactive"}, "")
		assert.Equal(t, 1, code)
		assert.Contains(t, stderr, "not a TTY")
	})
}

func TestRouter_NilContextAndStreams(t *testing.T) {
	r := newTestRouter(t, RouterDeps{})
	// Should not panic with nil ctx, stdin, stdout, stderr.
	//nolint:staticcheck // intentionally testing nil context handling
	code := r.Run(nil, nil, nil, nil, nil)
	assert.Equal(t, ExitCodeUsage, code)

	// Package-level cli.Run with empty args returns ExitCodeUsage without panicking.
	var out bytes.Buffer
	assert.Equal(t, ExitCodeUsage, Run(context.Background(), nil, nil, &out, &out))
	assert.Contains(t, out.String(), "Usage: itemize <command> [flags]")
}

func TestFlagParsers_Direct(t *testing.T) {
	t.Run("ParseSyncFlags with nil errOut and extra args", func(t *testing.T) {
		flags, err := ParseSyncFlags("walmart", []string{"-dry-run", "-days", "3", "extra"}, nil)
		require.NoError(t, err)
		assert.True(t, flags.DryRun)
		assert.Equal(t, 3, flags.LookbackDays)
		assert.Equal(t, []string{"extra"}, flags.ExtraArgs)

		_, err = ParseSyncFlags("walmart", []string{"-h"}, nil)
		assert.ErrorIs(t, err, flag.ErrHelp)
	})

	t.Run("ParseServeFlags with nil errOut and defaults", func(t *testing.T) {
		flags, err := ParseServeFlags(nil, nil)
		require.NoError(t, err)
		assert.Equal(t, "127.0.0.1", flags.Host)
		assert.Equal(t, 8080, flags.Port)
		assert.False(t, flags.Verbose)

		_, err = ParseServeFlags([]string{"-bogus"}, nil)
		assert.Error(t, err)
	})
}

func TestRouter_SyncErrorHints(t *testing.T) {
	t.Run("walmart sync failing on Monarch cookie prints MONARCH_COOKIE fix and doctor tip", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{
			RunProviderSync: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ targets.Target, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
				return nil, &stagedError{
					stage: "sync",
					err:   errors.Join(sync.ErrMonarchAuth, errors.New("failed to get transaction categories: not authenticated")),
				}
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"walmart", "-dry-run"}, "")
		assert.Equal(t, ExitCodeAuth, code)
		assert.Contains(t, stderr, "MONARCH_COOKIE")
		assert.Contains(t, stderr, "Fix: "+clients.MonarchCookieFixHint)
		assert.Contains(t, stderr, "Tip: run 'itemize doctor'")
		assert.NotContains(t, stderr, "~/.walmart-api/cookies.json")
	})

	t.Run("learn failing on Monarch cookie prints MONARCH_COOKIE fix and doctor tip", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{
			RunLearn: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _ io.Reader, _ io.Writer) error {
				return errors.Join(sync.ErrMonarchAuth, errors.New("not authenticated"))
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"learn"}, "")
		assert.Equal(t, ExitCodeAuth, code)
		assert.Contains(t, stderr, "Fix: "+clients.MonarchCookieFixHint)
		assert.Contains(t, stderr, "Tip: run 'itemize doctor'")
	})

	t.Run("undo failing on Monarch cookie prints MONARCH_COOKIE fix and doctor tip", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{
			RunUndo: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _ io.Reader, _ io.Writer) error {
				return errors.Join(sync.ErrMonarchAuth, errors.New("not authenticated"))
			},
		})
		code, _, stderr := runTestCLI(t, r, []string{"undo", "ORD-1", "-yes"}, "")
		assert.Equal(t, ExitCodeAuth, code)
		assert.Contains(t, stderr, "Fix: "+clients.MonarchCookieFixHint)
		assert.Contains(t, stderr, "Tip: run 'itemize doctor'")
	})
}

func TestRouter_UpgradedTelemetry(t *testing.T) {
	t.Run("serve emits CaptureCommand before RunServe blocks", func(t *testing.T) {
		var order []string
		flushed := false
		r := newTestRouter(t, RouterDeps{
			InitTelemetry: func() func() {
				order = append(order, "init")
				return func() { flushed = true }
			},
			CaptureCommand: func(cmd string, _ telemetry.CommandMeta) {
				order = append(order, "cmd:"+cmd)
			},
			RunServe: func(_ *config.Config, _ *ServeFlags) error {
				order = append(order, "serve")
				return nil
			},
		})

		code, _, stderr := runTestCLI(t, r, []string{"serve"}, "")
		assert.Equal(t, 0, code)
		assert.Empty(t, stderr)
		assert.True(t, flushed)
		assert.Equal(t, []string{"init", "cmd:serve", "serve"}, order)
	})

	t.Run("doctor online emits CaptureCommand and offline skips telemetry", func(t *testing.T) {
		initCount := 0
		flushCount := 0
		var gotCmd string
		var gotMeta telemetry.CommandMeta

		r := newTestRouter(t, RouterDeps{
			InitTelemetry: func() func() {
				initCount++
				return func() { flushCount++ }
			},
			CaptureCommand: func(cmd string, meta telemetry.CommandMeta) {
				gotCmd = cmd
				gotMeta = meta
			},
			RunDoctor: func(_ context.Context, _ *config.Config, _ DoctorFlags, _ *slog.Logger, _ io.Writer) (doctor.Report, error) {
				return doctor.Report{
					Summary: doctor.Summary{OK: 3, Warn: 1, Failed: 0, Skipped: 2},
				}, nil
			},
		})

		// Offline must not initialize or send telemetry.
		code, _, _ := runTestCLI(t, r, []string{"doctor", "-offline"}, "")
		assert.Equal(t, 0, code)
		assert.Equal(t, 0, initCount)
		assert.Empty(t, gotCmd)

		// Online initializes, emits, and flushes.
		code, _, _ = runTestCLI(t, r, []string{"doctor", "-json"}, "")
		assert.Equal(t, 0, code)
		assert.Equal(t, 1, initCount)
		assert.Equal(t, 1, flushCount)
		assert.Equal(t, "doctor", gotCmd)
		assert.Equal(t, "true", gotMeta.Tags["json"])
		assert.Equal(t, 3, gotMeta.Extras["ok"])
		assert.Equal(t, 1, gotMeta.Extras["warn"])
		assert.Equal(t, 0, gotMeta.Extras["failed"])
		assert.Equal(t, 2, gotMeta.Extras["skipped"])
	})

	t.Run("doctor online error emits CaptureError and offline error skips telemetry", func(t *testing.T) {
		initCount := 0
		var capProvider, capStage string
		r := newTestRouter(t, RouterDeps{
			InitTelemetry: func() func() {
				initCount++
				return func() {}
			},
			CaptureError: func(_ error, provider, stage string) {
				capProvider, capStage = provider, stage
			},
			RunDoctor: func(_ context.Context, _ *config.Config, _ DoctorFlags, _ *slog.Logger, _ io.Writer) (doctor.Report, error) {
				return doctor.Report{}, errors.New("doctor boom")
			},
		})

		code, _, _ := runTestCLI(t, r, []string{"doctor", "-offline"}, "")
		assert.Equal(t, 1, code)
		assert.Equal(t, 0, initCount)
		assert.Empty(t, capProvider)

		code, _, _ = runTestCLI(t, r, []string{"doctor"}, "")
		assert.Equal(t, 1, code)
		assert.Equal(t, 1, initCount)
		assert.Equal(t, "doctor", capProvider)
		assert.Equal(t, "doctor", capStage)
	})

	t.Run("learn emits CaptureCommand with safe tags and skips invalid/help", func(t *testing.T) {
		initCount := 0
		flushCount := 0
		var gotCmd string
		var gotMeta telemetry.CommandMeta
		var capProvider string
		runCalls := 0

		r := newTestRouter(t, RouterDeps{
			InitTelemetry: func() func() {
				initCount++
				return func() { flushCount++ }
			},
			CaptureCommand: func(cmd string, meta telemetry.CommandMeta) {
				gotCmd = cmd
				gotMeta = meta
			},
			CaptureError: func(_ error, provider, _ string) {
				capProvider = provider
			},
			RunLearn: func(_ context.Context, _ *config.Config, _ *slog.Logger, args []string, in io.Reader, out io.Writer) error {
				runCalls++
				return RunLearnCommand(context.Background(), LearnDeps{
					Service:    &fakeLearnService{plan: samplePlan()},
					IsTerminal: func(io.Reader) bool { return false },
				}, args, in, out)
			},
		})

		// -h exits 0 cleanly and invalid flags exit 2; neither invokes RunLearn nor telemetry.
		code, _, stderr := runTestCLI(t, r, []string{"learn", "-h"}, "")
		assert.Equal(t, 0, code)
		assert.Contains(t, stderr, "-days")
		code, _, _ = runTestCLI(t, r, []string{"learn", "-bogus"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		// Non-TTY without -yes/-dry-run invokes RunLearn (to report non-TTY error) without initializing telemetry.
		code, _, _ = runTestCLI(t, r, []string{"learn"}, "")
		assert.Equal(t, 1, code)
		assert.Equal(t, 1, runCalls)
		assert.Equal(t, 0, initCount)
		assert.Empty(t, capProvider)

		// Valid flags initialize telemetry and capture safe tags (unknown provider omitted).
		code, _, _ = runTestCLI(t, r, []string{"learn", "-dry-run", "-yes", "-include-multi-item", "-provider", "walmart"}, "")
		assert.Equal(t, 0, code)
		assert.Equal(t, 1, initCount)
		assert.Equal(t, 1, flushCount)
		assert.Equal(t, "learn", gotCmd)
		assert.Equal(t, "true", gotMeta.Tags["dry_run"])
		assert.Equal(t, "true", gotMeta.Tags["yes"])
		assert.Equal(t, "true", gotMeta.Tags["include_multi"])
		assert.Equal(t, "walmart", gotMeta.Tags["provider"])

		// Non-standard provider value is not echoed into tags.
		gotMeta = telemetry.CommandMeta{}
		code, _, _ = runTestCLI(t, r, []string{"learn", "-dry-run", "-provider", "secret-custom"}, "")
		assert.Equal(t, 0, code)
		assert.NotContains(t, gotMeta.Tags, "provider")
	})

	t.Run("learn runtime error captures CaptureError", func(t *testing.T) {
		var capProvider, capStage string
		r := newTestRouter(t, RouterDeps{
			CaptureError: func(_ error, provider, stage string) {
				capProvider, capStage = provider, stage
			},
			RunLearn: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _ io.Reader, _ io.Writer) error {
				return errors.New("monarch failed")
			},
		})
		code, _, _ := runTestCLI(t, r, []string{"learn", "-yes"}, "")
		assert.Equal(t, 1, code)
		assert.Equal(t, "learn", capProvider)
		assert.Equal(t, "learn", capStage)
	})

	t.Run("cache and owners never initialize telemetry", func(t *testing.T) {
		initCount := 0
		r := newTestRouter(t, RouterDeps{
			InitTelemetry: func() func() {
				initCount++
				return func() {}
			},
			RunCache: func(_ *config.Config, _ []string, _ io.Writer) error { return nil },
			RunOwners: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _ io.Reader, _ io.Writer) error {
				return nil
			},
		})

		code, _, _ := runTestCLI(t, r, []string{"cache", "list"}, "")
		assert.Equal(t, 0, code)
		code, _, _ = runTestCLI(t, r, []string{"owners", "list"}, "")
		assert.Equal(t, 0, code)
		assert.Equal(t, 0, initCount)
	})

	t.Run("sync and single-provider populate SyncMeta feature and backend flags", func(t *testing.T) {
		testenv.Isolate(t)
		t.Setenv("MONARCH_SYNC_TAG", "")

		cfg := &config.Config{
			Monarch:   config.MonarchConfig{SyncTag: "itemized"},
			Anthropic: config.AnthropicConfig{APIKey: "sk-ant-test"},
			Categorizer: config.CategorizerConfig{
				Rules: []config.CategorizationRule{{Exact: "milk", Category: "Groceries"}},
			},
			Providers: config.ProvidersConfig{
				Walmart: config.WalmartConfig{Owner: "Erick"},
			},
		}

		var gotMeta []telemetry.SyncMeta
		r := newTestRouter(t, RouterDeps{
			LoadConfig: func() *config.Config { return cfg },
			IsTerminal: func(_ io.Reader) bool { return true },
			RunMultiSync: func(_ context.Context, _ *config.Config, _ MultiSyncFlags, _ *slog.Logger, _ io.Writer) (*sync.MultiRunResult, error) {
				return &sync.MultiRunResult{
					Targets: []sync.TargetRunResult{
						{Target: targets.Target{Provider: "walmart"}, Result: &sync.Result{ProcessedCount: 1}},
					},
				}, nil
			},
			RunProviderSync: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ targets.Target, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
				return &sync.Result{ProcessedCount: 2}, nil
			},
			CaptureSync: func(_ string, _ SyncFlags, meta telemetry.SyncMeta, _ *sync.Result) {
				gotMeta = append(gotMeta, meta)
			},
		})

		code, _, _ := runTestCLI(t, r, []string{"sync", "-review-low"}, "")
		assert.Equal(t, 0, code)
		code, _, _ = runTestCLI(t, r, []string{"walmart", "-no-cache", "-interactive"}, "")
		assert.Equal(t, 0, code)

		require.Len(t, gotMeta, 2)
		assert.Equal(t, telemetry.SyncMeta{
			Invocation:   "sync",
			LLMProvider:  "anthropic",
			Interactive:  true,
			ReviewLow:    true,
			CacheEnabled: true,
			HasRules:     true,
			HasSyncTag:   true,
			HasOwner:     true,
		}, gotMeta[0])
		assert.Equal(t, telemetry.SyncMeta{
			Invocation:   "single",
			LLMProvider:  "anthropic",
			Interactive:  true,
			ReviewLow:    false,
			CacheEnabled: false,
			HasRules:     true,
			HasSyncTag:   true,
			HasOwner:     true,
		}, gotMeta[1])
	})

	t.Run("invalid -providers filter on doctor and sync fails fast before telemetry", func(t *testing.T) {
		initCount := 0
		capErrCount := 0
		r := newTestRouter(t, RouterDeps{
			InitTelemetry: func() func() {
				initCount++
				return func() {}
			},
			CaptureError: func(_ error, _, _ string) {
				capErrCount++
			},
		})

		code, _, stderr := runTestCLI(t, r, []string{"doctor", "-providers", "bogus"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "Error:")

		code, _, stderr = runTestCLI(t, r, []string{"sync", "-providers", "amazon:bad/name"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, stderr, "Error:")

		assert.Equal(t, 0, initCount)
		assert.Equal(t, 0, capErrCount)
	})
}

func TestBuildSyncTelemetryMeta(t *testing.T) {
	testenv.Isolate(t)

	t.Run("nil config falls back cleanly", func(t *testing.T) {
		meta := buildSyncTelemetryMeta(nil, "single", "walmart", "", false, SyncFlags{})
		assert.Equal(t, telemetry.SyncMeta{
			Invocation:   "single",
			LLMProvider:  "unknown",
			CacheEnabled: true,
		}, meta)
	})

	t.Run("env fallbacks, disabled cache, and amazon/target owner resolution", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEY", "sk-openai-test")
		t.Setenv("MONARCH_SYNC_TAG", "itemized")

		disabled := false
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{CacheEnabled: &disabled},
			Providers: config.ProvidersConfig{
				Amazon: config.AmazonConfig{
					AccountOwners: map[string]string{"default": "Erick", "wife": "Jane"},
				},
				Target: config.TargetConfig{
					AccountOwners: map[string]string{"default": "Shared"},
				},
			},
		}

		amzDefault := buildSyncTelemetryMeta(cfg, "single", "amazon", "", false, SyncFlags{})
		assert.Equal(t, "openai", amzDefault.LLMProvider)
		assert.False(t, amzDefault.CacheEnabled)
		assert.True(t, amzDefault.HasSyncTag)
		assert.True(t, amzDefault.HasOwner)

		amzOther := buildSyncTelemetryMeta(cfg, "sync", "amazon", "other", false, SyncFlags{})
		assert.False(t, amzOther.HasOwner)

		tgtDefault := buildSyncTelemetryMeta(cfg, "single", "target", "", false, SyncFlags{})
		assert.True(t, tgtDefault.HasOwner)

		tgtNamed := buildSyncTelemetryMeta(cfg, "sync", "target", "wife", false, SyncFlags{})
		assert.False(t, tgtNamed.HasOwner)
	})

	t.Run("selects claude-cli and falls back to unknown on invalid provider", func(t *testing.T) {
		cliMeta := buildSyncTelemetryMeta(&config.Config{
			Categorizer: config.CategorizerConfig{Provider: "claude-cli"},
		}, "single", "walmart", "", false, SyncFlags{})
		assert.Equal(t, "claude-cli", cliMeta.LLMProvider)

		agyMeta := buildSyncTelemetryMeta(&config.Config{
			Categorizer: config.CategorizerConfig{Provider: "agy-cli"},
		}, "single", "walmart", "", false, SyncFlags{})
		if runtime.GOOS != "windows" {
			assert.Equal(t, "agy-cli", agyMeta.LLMProvider)
		}

		unknownMeta := buildSyncTelemetryMeta(&config.Config{
			Categorizer: config.CategorizerConfig{Provider: "bogus"},
		}, "single", "walmart", "", false, SyncFlags{})
		assert.Equal(t, "unknown", unknownMeta.LLMProvider)
	})
}

func TestRouter_JSONOutputAndExitCodes(t *testing.T) {
	t.Run("single provider sync -json emits structured JSON and exit codes 0, 1, 2, 3", func(t *testing.T) {
		for _, prov := range []string{"walmart", "costco", "amazon", "target"} {
			r := newTestRouter(t, RouterDeps{
				RunProviderSync: func(_ context.Context, _ *config.Config, _ *slog.Logger, target targets.Target, flags SyncFlags, _ io.Reader, out io.Writer) (*sync.Result, error) {
					assert.True(t, flags.JSON)
					res := &sync.Result{RunID: 9, ProcessedCount: 1}
					payload, err := buildProviderSyncJSONOutput(target, "", flags, res, nil, fixedTestTime(), 0)
					require.NoError(t, err)
					require.NoError(t, writeJSON(out, payload))
					return res, nil
				},
			})
			code, stdout, stderr := runTestCLI(t, r, []string{prov, "-dry-run", "-json"}, "")
			assert.Equal(t, ExitCodeOK, code, prov)
			assert.Empty(t, stderr, prov)
			var payload ProviderSyncJSONOutput
			require.NoError(t, json.Unmarshal([]byte(stdout), &payload), prov)
			assert.True(t, payload.OK)
			assert.Equal(t, prov, payload.Provider)
		}

		// Order error -> exit 1
		rErr := newTestRouter(t, RouterDeps{
			RunProviderSync: func(_ context.Context, _ *config.Config, _ *slog.Logger, target targets.Target, flags SyncFlags, _ io.Reader, out io.Writer) (*sync.Result, error) {
				res := &sync.Result{ErrorCount: 1, Errors: []error{errors.New("order parse failure")}}
				payload, err := buildProviderSyncJSONOutput(target, "", flags, res, nil, fixedTestTime(), 0)
				require.NoError(t, err)
				require.NoError(t, writeJSON(out, payload))
				return res, nil
			},
		})
		code, stdout, stderr := runTestCLI(t, rErr, []string{"walmart", "-json"}, "")
		assert.Equal(t, ExitCodeError, code)
		assert.Empty(t, stderr)
		var errPayload ProviderSyncJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &errPayload))
		assert.False(t, errPayload.OK)
		assert.Equal(t, 1, errPayload.Summary.Failed)

		// Monarch auth error -> exit 3 with structured auth error on stdout
		rAuth := newTestRouter(t, RouterDeps{
			RunProviderSync: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ targets.Target, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
				return nil, &stagedError{stage: "sync", err: errors.Join(sync.ErrMonarchAuth, errors.New("401 unauthorized"))}
			},
		})
		code, stdout, stderr = runTestCLI(t, rAuth, []string{"walmart", "-json"}, "")
		assert.Equal(t, ExitCodeAuth, code)
		assert.Empty(t, stderr)
		var authPayload ProviderSyncJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &authPayload))
		assert.False(t, authPayload.OK)
		require.NotNil(t, authPayload.Error)
		assert.Equal(t, "monarch_auth", authPayload.Error.Kind)
		require.Len(t, authPayload.ActionRequired.AuthErrors, 1)

		// Reject -json combined with -interactive even on TTY -> exit 2 with JSON error
		rCombo := newTestRouter(t, RouterDeps{IsTerminal: func(_ io.Reader) bool { return true }})
		code, stdout, _ = runTestCLI(t, rCombo, []string{"costco", "-json", "-interactive"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		var comboPayload ProviderSyncJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &comboPayload))
		assert.False(t, comboPayload.OK)
		require.NotNil(t, comboPayload.Error)
		assert.Contains(t, comboPayload.Error.Message, "-json cannot be combined")

		// Invalid flag -> exit 2
		code, stdout, _ = runTestCLI(t, rCombo, []string{"costco", "-json", "-bogus"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		var usagePayload ProviderSyncJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &usagePayload))
		assert.False(t, usagePayload.OK)
	})

	t.Run("sync -json preflight auth error emits JSON on stdout and exits 3", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{
			RunMultiSync: func(_ context.Context, _ *config.Config, flags MultiSyncFlags, _ *slog.Logger, _ io.Writer) (*sync.MultiRunResult, error) {
				assert.True(t, flags.JSON)
				return nil, &stagedError{stage: "sync", err: errors.Join(sync.ErrMonarchAuth, errors.New("cookie rejected"))}
			},
		})
		code, stdout, stderr := runTestCLI(t, r, []string{"sync", "-dry-run", "-json"}, "")
		assert.Equal(t, ExitCodeAuth, code)
		assert.Empty(t, stderr)
		var payload MultiSyncJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
		assert.False(t, payload.OK)
		require.NotNil(t, payload.Error)
		assert.Equal(t, "monarch_auth", payload.Error.Kind)
		require.Len(t, payload.ActionRequired.AuthErrors, 1)
	})

	t.Run("sync -json rejects -review-low and -bogus with exit 2 JSON error", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{IsTerminal: func(_ io.Reader) bool { return true }})
		code, stdout, _ := runTestCLI(t, r, []string{"sync", "-json", "-review-low"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		var payload MultiSyncJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
		assert.False(t, payload.OK)
		require.NotNil(t, payload.Error)
		assert.Contains(t, payload.Error.Message, "-json cannot be combined")

		code, stdout, _ = runTestCLI(t, r, []string{"sync", "-json", "-bogus"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		var bogusPayload MultiSyncJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &bogusPayload))
		assert.False(t, bogusPayload.OK)
		require.NotNil(t, bogusPayload.Error)
	})

	t.Run("sync -json preserves completed targets on mid-run cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		r := newTestRouter(t, RouterDeps{
			RunMultiSync: func(runCtx context.Context, cfg *config.Config, flags MultiSyncFlags, _ *slog.Logger, out io.Writer) (*sync.MultiRunResult, error) {
				return RunMultiSyncWithDeps(runCtx, cfg, flags, nil, MultiSyncDeps{
					Discover: func(_ *config.Config) (targets.Discovery, error) {
						return targets.Discovery{CostcoAccounts: []string{""}, HasWalmart: true}, nil
					},
					Preflight: func(_ context.Context) (sync.PreflightSummary, error) {
						return sync.PreflightSummary{TotalCategories: 10, EligibleCategories: 8}, nil
					},
					RunTarget: func(_ context.Context, _ targets.Target, _ *sync.TransactionClaims) (*sync.Result, error) {
						cancel()
						return &sync.Result{ProcessedCount: 1}, nil
					},
				}, out)
			},
		})
		var stdoutBuf, stderrBuf bytes.Buffer
		code := r.Run(ctx, []string{"sync", "-dry-run", "-json"}, strings.NewReader(""), &stdoutBuf, &stderrBuf)
		stdout, stderr := stdoutBuf.String(), stderrBuf.String()
		assert.Equal(t, ExitCodeError, code)
		assert.Empty(t, stderr)
		var payload MultiSyncJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &payload), "must emit exactly one JSON doc: %s", stdout)
		assert.False(t, payload.OK)
		require.Len(t, payload.Targets, 1)
		assert.Equal(t, 1, payload.Summary.Processed)
		require.NotNil(t, payload.Error)
		assert.Equal(t, "canceled", payload.Error.Kind)
	})

	t.Run("unmatched -json usage errors exit 2 and execution errors exit 1", func(t *testing.T) {
		rReal := newTestRouter(t, RouterDeps{
			RunUnmatched: func(_ *config.Config, args []string, out io.Writer) error {
				return runUnmatchedCommandAt(storage.NewMockRepository(), args, out, time.Time{})
			},
		})
		code, stdout, stderr := runTestCLI(t, rReal, []string{"unmatched", "list", "-json=invalid"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Empty(t, stderr)
		var usagePayload CommandErrorJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &usagePayload))
		assert.False(t, usagePayload.OK)

		rExecErr := newTestRouter(t, RouterDeps{
			RunUnmatched: func(_ *config.Config, _ []string, _ io.Writer) error {
				return errors.New("no open unmatched order found")
			},
		})
		code, stdout, stderr = runTestCLI(t, rExecErr, []string{"unmatched", "dismiss", "NOPE", "-json"}, "")
		assert.Equal(t, ExitCodeError, code)
		assert.Empty(t, stderr)
		var payload CommandErrorJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
		assert.False(t, payload.OK)
		assert.Equal(t, "unmatched", payload.Command)
		require.NotNil(t, payload.Error)
		assert.Contains(t, payload.Error.Message, "no open unmatched order found")
	})

	t.Run("status -json success emits valid StatusReport and exits 0", func(t *testing.T) {
		called := false
		r := newTestRouter(t, RouterDeps{
			RunStatus: func(_ *config.Config, flags StatusFlags, out io.Writer) error {
				called = true
				assert.True(t, flags.JSON)
				return writeJSON(out, StatusReport{
					Days:              30,
					LastRuns:          []ProviderRunStatus{},
					PendingOrders:     []StatusOrderSummary{},
					ProvisionalOrders: []StatusOrderSummary{},
					FailedOrders:      []StatusOrderSummary{},
				})
			},
		})
		code, stdout, stderr := runTestCLI(t, r, []string{"status", "-json"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Empty(t, stderr)
		assert.True(t, called)
		var report StatusReport
		require.NoError(t, json.Unmarshal([]byte(stdout), &report))
		assert.Equal(t, 30, report.Days)

		code, stdout, _ = runTestCLI(t, r, []string{"status", "-days", "-1", "-json"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		var errPayload CommandErrorJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &errPayload))
		assert.False(t, errPayload.OK)
	})

	t.Run("learn -json success, partial apply failure, and monarch auth error", func(t *testing.T) {
		rOK := newTestRouter(t, RouterDeps{
			RunLearn: func(_ context.Context, _ *config.Config, _ *slog.Logger, args []string, _ io.Reader, out io.Writer) error {
				flags, err := ParseLearnFlags(args, nil)
				require.NoError(t, err)
				assert.True(t, flags.JSON)
				return writeJSON(out, LearnJSONOutput{
					OK:        true,
					Command:   "learn",
					DryRun:    true,
					Days:      flags.Days,
					Proposals: []LearnProposalJSON{},
					Skips:     []LearnSkipJSON{},
					Summary:   LearnSummaryJSON{SkipCounts: map[string]int{}},
				})
			},
		})
		code, stdout, stderr := runTestCLI(t, rOK, []string{"learn", "-dry-run", "-json"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Empty(t, stderr)
		var okPayload LearnJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &okPayload))
		assert.True(t, okPayload.OK)

		rAuth := newTestRouter(t, RouterDeps{
			RunLearn: func(_ context.Context, _ *config.Config, _ *slog.Logger, _ []string, _ io.Reader, _ io.Writer) error {
				return errors.Join(sync.ErrMonarchAuth, errors.New("not authenticated"))
			},
		})
		code, stdout, stderr = runTestCLI(t, rAuth, []string{"learn", "-yes", "-json"}, "")
		assert.Equal(t, ExitCodeAuth, code)
		assert.Empty(t, stderr)
		var errPayload LearnJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &errPayload))
		assert.False(t, errPayload.OK)
		require.NotNil(t, errPayload.Error)
		assert.Equal(t, "monarch_auth", errPayload.Error.Kind)

		rPartial := newTestRouter(t, RouterDeps{
			RunLearn: func(runCtx context.Context, _ *config.Config, _ *slog.Logger, args []string, in io.Reader, out io.Writer) error {
				svc := &fakeLearnService{
					plan:     samplePlan(),
					applyRes: learnsvc.ApplyResult{Written: 2, Preserved: 1},
					applyErr: errors.New("db write failed"),
				}
				return RunLearnCommand(runCtx, LearnDeps{Service: svc}, args, in, out)
			},
		})
		code, stdout, stderr = runTestCLI(t, rPartial, []string{"learn", "-yes", "-json"}, "")
		assert.Equal(t, ExitCodeError, code)
		assert.Empty(t, stderr)
		var partialPayload LearnJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &partialPayload), "must emit single JSON doc: %s", stdout)
		assert.False(t, partialPayload.OK)
		assert.Equal(t, 2, partialPayload.Summary.Applied)
		assert.Equal(t, 1, partialPayload.Summary.Preserved)
		require.NotNil(t, partialPayload.Error)
		assert.Contains(t, partialPayload.Error.Message, "db write failed")

		code, stdout, _ = runTestCLI(t, rPartial, []string{"learn", "-json"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		var usagePayload LearnJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &usagePayload))
		assert.False(t, usagePayload.OK)
	})

	t.Run("amazon -list-accounts -json emits structured account list", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{
			LoadConfig: func() *config.Config {
				return &config.Config{
					Providers: config.ProvidersConfig{
						Amazon: config.AmazonConfig{
							AccountOwners: map[string]string{"wife": "Jane"},
						},
					},
				}
			},
			ListAmazonAccounts: func(_ *config.Config) ([]string, error) {
				return []string{"default", "wife"}, nil
			},
		})
		code, stdout, stderr := runTestCLI(t, r, []string{"amazon", "-list-accounts", "-json"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Empty(t, stderr)
		var payload ProviderListAccountsJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
		assert.True(t, payload.OK)
		assert.Equal(t, "list_accounts", payload.Action)
		require.Len(t, payload.Accounts, 2)
		assert.Equal(t, "wife", payload.Accounts[1].Account)
		assert.Equal(t, "Jane", payload.Accounts[1].Owner)
	})

	t.Run("auth command routes through RunAuth, maps usage errors, and never initializes telemetry", func(t *testing.T) {
		initCount := 0
		cmdCount := 0
		store := credentials.NewStore(credentials.StoreOptions{
			Keyring:  credentials.NewMemoryKeyring(),
			FilePath: filepath.Join(t.TempDir(), "credentials.json"),
			GOOS:     "darwin",
		})
		r := newTestRouter(t, RouterDeps{
			InitTelemetry: func() func() {
				initCount++
				return func() {}
			},
			CaptureCommand: func(_ string, _ telemetry.CommandMeta) {
				cmdCount++
			},
			RunAuth: func(runCtx context.Context, cfg *config.Config, logger *slog.Logger, args []string, out, errOut io.Writer) error {
				return RunAuthCommand(runCtx, cfg, AuthDeps{Store: store}, logger, args, out, errOut)
			},
		})
		code, _, _ := runTestCLI(t, r, []string{"auth", "-h"}, "")
		assert.Equal(t, ExitCodeOK, code)

		code, _, _ = runTestCLI(t, r, []string{"auth", "login"}, "")
		assert.Equal(t, ExitCodeUsage, code)

		code, stdout, stderr := runTestCLI(t, r, []string{"auth", "status", "-json"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Empty(t, stderr)
		var payload AuthStatusJSON
		require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
		assert.True(t, payload.OK)
		assert.Equal(t, 0, initCount, "auth credential command must not initialize telemetry")
		assert.Equal(t, 0, cmdCount, "auth credential command must not emit CaptureCommand")
	})

	t.Run("init command enforces flags and TTY before telemetry, emits allowlisted CaptureCommand, and never calls CaptureError", func(t *testing.T) {
		initCount := 0
		captureErrCount := 0
		var captured []telemetry.CommandMeta
		var runInitResult InitResult
		var runInitErr error
		isTTY := false

		r := newTestRouter(t, RouterDeps{
			IsTerminal: func(io.Reader) bool { return isTTY },
			InitTelemetry: func() func() {
				initCount++
				return func() {}
			},
			CaptureError: func(error, string, string) {
				captureErrCount++
			},
			CaptureCommand: func(cmd string, meta telemetry.CommandMeta) {
				assert.Equal(t, "init", cmd)
				captured = append(captured, meta)
			},
			RunInit: func(context.Context, *config.Config, *slog.Logger, []string, io.Reader, io.Writer, io.Writer) (InitResult, error) {
				return runInitResult, runInitErr
			},
		})

		// 1. -h exits 0 without telemetry.
		code, _, stderr := runTestCLI(t, r, []string{"init", "-h"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Contains(t, stderr, "itemize init [-no-browser]")
		assert.Zero(t, initCount)

		// 2. Invalid flag and extra positional arg exit 2 without telemetry.
		code, _, _ = runTestCLI(t, r, []string{"init", "-bogus"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		code, _, _ = runTestCLI(t, r, []string{"init", "extra"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Zero(t, initCount)

		// 3. Non-TTY exits 1 without telemetry.
		code, _, stderr = runTestCLI(t, r, []string{"init"}, "")
		assert.Equal(t, ExitCodeError, code)
		assert.Contains(t, stderr, initNotTerminalMsg)
		assert.Zero(t, initCount)

		// 4. TTY configured emits allowlisted provider + outcome and never CaptureError.
		isTTY = true
		runInitResult = InitResult{Provider: credentials.ProviderGemini, Outcome: InitOutcomeConfigured}
		runInitErr = nil
		code, _, _ = runTestCLI(t, r, []string{"init", "-no-browser"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Equal(t, 1, initCount)
		require.Len(t, captured, 1)
		assert.Equal(t, map[string]string{"provider": "gemini", "outcome": "configured"}, captured[0].Tags)
		assert.Zero(t, captureErrCount)

		// 5. TTY failure strips non-allowlisted provider and never calls CaptureError.
		runInitResult = InitResult{Provider: "sk-secret-value", Outcome: InitOutcomeFailed}
		runInitErr = errors.New("verification failed")
		code, _, stderr = runTestCLI(t, r, []string{"init"}, "")
		assert.Equal(t, ExitCodeError, code)
		assert.Contains(t, stderr, "verification failed")
		require.Len(t, captured, 2)
		assert.Equal(t, map[string]string{"outcome": "failed"}, captured[1].Tags)
		assert.Zero(t, captureErrCount)
	})
}

func fixedTestTime() time.Time {
	return time.Date(2026, 12, 4, 17, 0, 0, 0, time.UTC)
}
