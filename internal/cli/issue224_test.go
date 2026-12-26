package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue224CLIContracts(t *testing.T) {
	t.Run("boolean flags", func(t *testing.T) {
		for _, scan := range []func([]string) bool{HasJSONFlag, HasVerboseFlag} {
			name := "json"
			if scan([]string{"-verbose"}) {
				name = "verbose"
			}
			assert.False(t, scan([]string{"-" + name, "--" + name + "=false"}))
			assert.False(t, scan([]string{"--", "-" + name}))
			assert.True(t, scan([]string{"--" + name + "=TRUE"}))
		}
	})
	for _, provider := range []string{"walmart", "costco", "target"} {
		for _, arg := range []string{"-cookie-file=x", "--cookie-file="} {
			t.Run(provider+arg, func(t *testing.T) {
				cfg := &config.Config{}
				cfg.Providers.Amazon.CookieFile = "/tmp/amazon-existing.json"
				r := newTestRouter(t, RouterDeps{LoadConfig: func() *config.Config { return cfg }})
				code, _, stderr := runTestCLI(t, r, []string{provider, arg}, "")
				assert.Equal(t, ExitCodeUsage, code)
				assert.Contains(t, stderr, "-cookie-file is only supported for the amazon and homedepot providers")
				assert.Equal(t, "/tmp/amazon-existing.json", cfg.Providers.Amazon.CookieFile)
			})
		}
	}
	t.Run("doctor json usage", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{})
		code, out, _ := runTestCLI(t, r, []string{"doctor", "-json", "-providers", "nonesuch"}, "")
		assert.Equal(t, ExitCodeUsage, code)
		assert.Contains(t, out, `"command": "doctor"`)
	})
	for _, command := range []string{"undo", "owners"} {
		t.Run(command+" usage", func(t *testing.T) {
			fail := func(context.Context, *config.Config, *slog.Logger, []string, io.Reader, io.Writer) error {
				return asUsageError(io.EOF)
			}
			r := newTestRouter(t, RouterDeps{RunUndo: fail, RunOwners: fail})
			code, _, _ := runTestCLI(t, r, []string{command}, "")
			assert.Equal(t, ExitCodeUsage, code)
		})
	}
	for _, helpArg := range []string{"-h", "-help", "--help", "help"} {
		t.Run("cache "+helpArg, func(t *testing.T) {
			r := newTestRouter(t, RouterDeps{})
			code, out, _ := runTestCLI(t, r, []string{"cache", helpArg}, "")
			assert.Equal(t, ExitCodeOK, code)
			assert.Contains(t, out, "Usage:")
		})
	}
	t.Run("unmatched dismiss help", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{
			RunUnmatched: func(_ *config.Config, args []string, out io.Writer) error {
				return runUnmatchedCommandAt(storage.NewMockRepository(), args, out, time.Time{})
			},
		})
		code, out, _ := runTestCLI(t, r, []string{"unmatched", "dismiss", "-h"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Contains(t, out, "itemize unmatched")
	})
}

func TestIssue224BooleanSpellings(t *testing.T) {
	for _, name := range []string{"json", "verbose"} {
		scan := HasJSONFlag
		if name == "verbose" {
			scan = HasVerboseFlag
		}
		for _, value := range []string{"1", "t", "T", "TRUE", "true", "True"} {
			assert.True(t, scan([]string{"--" + name + "=" + value}), value)
		}
		for _, value := range []string{"0", "f", "F", "FALSE", "false", "False"} {
			assert.False(t, scan([]string{"-" + name, "--" + name + "=" + value}), value)
		}
		assert.True(t, scan([]string{"-" + name + "=false", "-" + name}))
		assert.False(t, scan([]string{"-" + name + "=false", "--", "-" + name}))
	}
}

func TestIssue224ProductionArgumentErrors(t *testing.T) {
	r := newTestRouter(t, RouterDeps{RunUndo: RunUndoWithConfig, RunOwners: RunOwnersWithConfig})
	for _, args := range [][]string{
		{"undo", "-unknown"},
		{"owners", "bogus"},
		{"owners", "clear"},
		{"owners", "set", "costco", "Erick", "extra"},
		{"owners", "list", "-unknown"},
	} {
		code, _, _ := runTestCLI(t, r, args, "")
		assert.Equal(t, ExitCodeUsage, code, args)
	}

	for _, command := range []string{"undo", "owners"} {
		t.Run(command+" runtime and auth classification unchanged", func(t *testing.T) {
			authErr := func(context.Context, *config.Config, *slog.Logger, []string, io.Reader, io.Writer) error {
				return errors.New("401 unauthorized: monarch cookie expired")
			}
			rAuth := newTestRouter(t, RouterDeps{RunUndo: authErr, RunOwners: authErr})
			code, _, _ := runTestCLI(t, rAuth, []string{command}, "")
			assert.Equal(t, ExitCodeAuth, code)

			runErr := func(context.Context, *config.Config, *slog.Logger, []string, io.Reader, io.Writer) error {
				return errors.New("sqlite disk error")
			}
			rRun := newTestRouter(t, RouterDeps{RunUndo: runErr, RunOwners: runErr})
			code, _, stderr := runTestCLI(t, rRun, []string{command}, "")
			assert.Equal(t, ExitCodeError, code)
			assert.Contains(t, stderr, "sqlite disk error")
		})
	}
}

func TestIssue224DoctorJSONParseError(t *testing.T) {
	r := newTestRouter(t, RouterDeps{})
	code, out, stderr := runTestCLI(t, r, []string{"doctor", "-json", "-timeout=bad"}, "")
	assert.Equal(t, ExitCodeUsage, code)
	assert.Empty(t, stderr)
	var payload CommandErrorJSONOutput
	assert.NoError(t, json.Unmarshal([]byte(out), &payload))
	assert.Equal(t, "doctor", payload.Command)
	assert.False(t, payload.OK)
}

func TestIssue224DoctorPositionalBoundary(t *testing.T) {
	r := newTestRouter(t, RouterDeps{})
	code, out, stderr := runTestCLI(t, r, []string{"doctor", "extra", "-json"}, "")
	assert.Equal(t, ExitCodeUsage, code)
	assert.Empty(t, out)
	assert.Contains(t, stderr, "unexpected positional arguments")
}

func TestIssue224SupportedCookieFiles(t *testing.T) {
	for _, provider := range []string{"amazon", "homedepot"} {
		for _, value := range []string{"/tmp/override.json", ""} {
			t.Run(provider+value, func(t *testing.T) {
				cfg := &config.Config{}
				cfg.Providers.Amazon.CookieFile = "amazon-original"
				cfg.Providers.HomeDepot.CookieFile = "home-original"
				called := false
				r := newTestRouter(t, RouterDeps{
					LoadConfig: func() *config.Config { return cfg },
					RunProviderSync: func(_ context.Context, actual *config.Config, _ *slog.Logger, target targets.Target, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
						p := target.Provider
						called = true
						want := value
						if want == "" {
							if p == "amazon" {
								want = "amazon-original"
							} else {
								want = "home-original"
							}
						}
						assert.Equal(t, want, targets.FixCookieFile(actual, p))
						return nil, nil
					},
				})
				code, _, _ := runTestCLI(t, r, []string{provider, "--cookie-file=" + value}, "")
				assert.Equal(t, ExitCodeOK, code)
				assert.True(t, called)
				if provider == "amazon" {
					assert.Equal(t, "home-original", cfg.Providers.HomeDepot.CookieFile)
				} else {
					assert.Equal(t, "amazon-original", cfg.Providers.Amazon.CookieFile)
				}
			})
		}
	}
}

func TestIssue224DoctorJSONAfterTerminatorValue(t *testing.T) {
	r := newTestRouter(t, RouterDeps{})
	code, out, stderr := runTestCLI(t, r, []string{"doctor", "-providers", "--", "-json", "-timeout=bad"}, "")
	assert.Equal(t, ExitCodeUsage, code)
	assert.Empty(t, stderr)
	var payload CommandErrorJSONOutput
	assert.NoError(t, json.Unmarshal([]byte(out), &payload))
	assert.Equal(t, "doctor", payload.Command)
}

func TestIssue224DoctorLastParsedJSONValue(t *testing.T) {
	r := newTestRouter(t, RouterDeps{})
	code, out, stderr := runTestCLI(t, r, []string{"doctor", "-json", "-providers", "--", "-json=false", "-timeout=bad"}, "")
	assert.Equal(t, ExitCodeUsage, code)
	assert.Empty(t, out)
	assert.Contains(t, stderr, "invalid value")
}

func TestDoctorMalformedRepeatedJSONFlag(t *testing.T) {
	r := newTestRouter(t, RouterDeps{})
	code, out, stderr := runTestCLI(t, r, []string{"doctor", "-json", "-json=bad"}, "")
	assert.Equal(t, ExitCodeUsage, code)
	assert.Empty(t, stderr)
	var payload CommandErrorJSONOutput
	if assert.NoError(t, json.Unmarshal([]byte(out), &payload)) {
		assert.False(t, payload.OK)
		assert.Equal(t, "doctor", payload.Command)
	}

	code, out, stderr = runTestCLI(t, r, []string{"doctor", "-json", "-json=false", "-json=bad"}, "")
	assert.Equal(t, ExitCodeUsage, code)
	assert.Empty(t, out)
	assert.NotEmpty(t, stderr)
}

func TestDoctorHelpHasNoFlagPanic(t *testing.T) {
	r := newTestRouter(t, RouterDeps{})
	code, _, stderr := runTestCLI(t, r, []string{"doctor", "--help"}, "")
	assert.Equal(t, ExitCodeOK, code)
	assert.Contains(t, stderr, "itemize doctor")
	assert.NotContains(t, stderr, "panic")
}

func TestDoctorJSONHintRespectsFlagValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		json bool
	}{
		{"consumed double dash", []string{"-providers", "--", "-timeout=bad", "-json"}, true},
		{"consumed json", []string{"-timeout=bad", "-providers", "-json"}, false},
		{"real terminator", []string{"-timeout=bad", "--", "-json"}, false},
		{"positional boundary", []string{"-timeout=bad", "extra", "-json"}, false},
		{"last false", []string{"-providers", "--", "-timeout=bad", "-json", "-json=false"}, false},
		{"double dash flag", []string{"--exclude", "--", "--timeout=bad", "--json"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestRouter(t, RouterDeps{})
			args := append([]string{"doctor"}, tc.args...)
			code, out, stderr := runTestCLI(t, r, args, "")
			assert.Equal(t, ExitCodeUsage, code)
			if tc.json {
				assert.Empty(t, stderr)
				var payload CommandErrorJSONOutput
				if assert.NoError(t, json.Unmarshal([]byte(out), &payload)) {
					assert.Equal(t, "doctor", payload.Command)
				}
			} else {
				assert.Empty(t, out)
				assert.NotEmpty(t, stderr)
			}
		})
	}
}

func TestProviderJSONHintRespectsFlagValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		json bool
	}{
		{"consumed double dash", []string{"-cookie-file", "--", "-json", "-days=bad"}, true},
		{"consumed json", []string{"-days=bad", "-cookie-file", "-json"}, false},
		{"real terminator", []string{"-days=bad", "--", "-json"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestRouter(t, RouterDeps{})
			code, out, _ := runTestCLI(t, r, append([]string{"homedepot"}, tc.args...), "")
			assert.Equal(t, ExitCodeUsage, code)
			if tc.json {
				var payload ProviderSyncJSONOutput
				if assert.NoError(t, json.Unmarshal([]byte(out), &payload)) {
					assert.False(t, payload.OK)
					assert.Equal(t, "homedepot", payload.Command)
				}
			} else {
				assert.Empty(t, out)
			}
		})
	}
}

func TestReviewHistoryJSONFlagValue(t *testing.T) {
	r := newTestRouter(t, RouterDeps{})
	code, out, _ := runTestCLI(t, r, []string{"history", "-search", "--", "-json", "-limit=0"}, "")
	assert.Equal(t, ExitCodeUsage, code)
	var payload CommandErrorJSONOutput
	if assert.NoError(t, json.Unmarshal([]byte(out), &payload)) {
		assert.Equal(t, "history", payload.Command)
	}
}

func TestReviewOwnersMalformedTargetIsUsage(t *testing.T) {
	ownersPath := filepath.Join(t.TempDir(), "owners-test.yaml")
	r := newTestRouter(t, RouterDeps{RunOwners: func(ctx context.Context, cfg *config.Config, _ *slog.Logger, args []string, in io.Reader, out io.Writer) error {
		return RunOwnersCommand(ctx, OwnersDeps{Config: cfg, OwnersPath: ownersPath}, args, in, out)
	}})
	code, _, _ := runTestCLI(t, r, []string{"owners", "clear", "amazon:"}, "")
	assert.Equal(t, ExitCodeUsage, code)
}

func TestReviewEmptyCookieOverridePreservesConfiguredPath(t *testing.T) {
	for _, provider := range []string{"amazon", "homedepot"} {
		t.Run(provider, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Providers.Amazon.CookieFile = "amazon-original"
			cfg.Providers.HomeDepot.CookieFile = "home-original"
			expected := targets.FixCookieFile(cfg, provider)
			r := newTestRouter(t, RouterDeps{LoadConfig: func() *config.Config { return cfg }, RunProviderSync: func(_ context.Context, got *config.Config, _ *slog.Logger, target targets.Target, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
				assert.Equal(t, expected, targets.FixCookieFile(got, target.Provider))
				return nil, nil
			}})
			code, _, _ := runTestCLI(t, r, []string{provider, "-cookie-file="}, "")
			assert.Equal(t, ExitCodeOK, code)
		})
	}
}

func TestReviewAuthJSONAfterConsumedTerminator(t *testing.T) {
	r := newTestRouter(t, RouterDeps{RunAuth: RunAuthWithConfig})
	code, out, _ := runTestCLI(t, r, []string{"auth", "login", "bogus", "-model", "--", "-json"}, "")
	assert.Equal(t, ExitCodeUsage, code)
	var payload CommandErrorJSONOutput
	if assert.NoError(t, json.Unmarshal([]byte(out), &payload)) {
		assert.Equal(t, "auth", payload.Command)
		assert.False(t, payload.OK)
	}
}

func TestReviewProviderCookieErrorContext(t *testing.T) {
	for _, tc := range []struct {
		name         string
		provider     string
		amazonCookie string
		hdCookie     string
		expected     string
		notExpected  []string
	}{
		{
			name:         "amazon uses configured amazon path",
			provider:     "amazon",
			amazonCookie: "/tmp/amazon-path.json",
			hdCookie:     "/tmp/hd-path.json",
			expected:     "amazon-path.json",
		},
		{
			name:         "homedepot with configured path uses configured hint",
			provider:     "homedepot",
			amazonCookie: "",
			hdCookie:     "/tmp/hd-path.json",
			expected:     "configured cookie_file",
			notExpected:  []string{"amazon-path.json"},
		},
		{
			name:         "homedepot without configured path ignores amazon cookie path",
			provider:     "homedepot",
			amazonCookie: "/tmp/amazon-path.json",
			hdCookie:     "",
			expected:     "~/.homedepot-api/cookies.json",
			notExpected:  []string{"configured cookie_file", "amazon-path.json"},
		},
		{
			name:         "walmart ignores amazon cookie path",
			provider:     "walmart",
			amazonCookie: "/tmp/amazon-path.json",
			hdCookie:     "/tmp/hd-path.json",
			expected:     "itemize connect walmart",
			notExpected:  []string{"amazon-path.json"},
		},
		{
			name:         "costco ignores amazon cookie path",
			provider:     "costco",
			amazonCookie: "/tmp/amazon-path.json",
			hdCookie:     "/tmp/hd-path.json",
			expected:     "itemize connect costco",
			notExpected:  []string{"amazon-path.json"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Providers.Amazon.CookieFile = tc.amazonCookie
			cfg.Providers.HomeDepot.CookieFile = tc.hdCookie
			r := newTestRouter(t, RouterDeps{LoadConfig: func() *config.Config { return cfg }, RunProviderSync: func(context.Context, *config.Config, *slog.Logger, targets.Target, SyncFlags, io.Reader, io.Writer) (*sync.Result, error) {
				return nil, errors.New("401 unauthorized")
			}})
			_, out, _ := runTestCLI(t, r, []string{tc.provider, "-json"}, "")
			var payload ProviderSyncJSONOutput
			if assert.NoError(t, json.Unmarshal([]byte(out), &payload)) && assert.NotNil(t, payload.Error) {
				assert.Contains(t, payload.Error.Fix, tc.expected)
				for _, absent := range tc.notExpected {
					assert.NotContains(t, payload.Error.Fix, absent)
				}
			}
		})
	}
}

func TestReviewAuthJSONFalseWhenModelValueLooksLikeFlag(t *testing.T) {
	r := newTestRouter(t, RouterDeps{RunAuth: RunAuthWithConfig})
	code, out, stderr := runTestCLI(t, r, []string{"auth", "login", "bogus", "-json=false", "-model", "-json"}, "")
	assert.Equal(t, ExitCodeUsage, code)
	assert.Empty(t, out)
	assert.Contains(t, stderr, "unknown provider")
}

func TestIssue224AuthLoginParseErrorPreservesJSONMode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantJSON bool
	}{
		{"consumed double dash then json then unknown", []string{"auth", "login", "bogus", "-model", "--", "-json", "-unknown"}, true},
		{"consumed double dash then unknown then json", []string{"auth", "login", "bogus", "-model", "--", "-unknown", "-json"}, true},
		{"repeated malformed json preserves true", []string{"auth", "login", "bogus", "-json", "-json=bad"}, true},
		{"repeated malformed json preserves false", []string{"auth", "login", "bogus", "-json", "-json=false", "-json=bad"}, false},
		{"model consumes json before unknown flag", []string{"auth", "login", "bogus", "-model", "-json", "-unknown"}, false},
		{"real double dash stops json flag", []string{"auth", "login", "bogus", "--", "-json"}, false},
		{"auth status parse error with json", []string{"auth", "status", "-unknown", "-json"}, true},
		{"auth logout parse error with json", []string{"auth", "logout", "bogus", "-unknown", "-json"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestRouter(t, RouterDeps{RunAuth: RunAuthWithConfig})
			code, out, stderr := runTestCLI(t, r, tc.args, "")
			assert.Equal(t, ExitCodeUsage, code)
			if tc.wantJSON {
				var payload CommandErrorJSONOutput
				if assert.NoError(t, json.Unmarshal([]byte(out), &payload)) {
					assert.Equal(t, "auth", payload.Command)
					assert.False(t, payload.OK)
				}
			} else {
				assert.Empty(t, out)
				assert.NotEmpty(t, stderr)
			}
		})
	}
	for _, sub := range []string{"status", "login", "logout"} {
		t.Run("auth "+sub+" help exits 0", func(t *testing.T) {
			r := newTestRouter(t, RouterDeps{RunAuth: RunAuthWithConfig})
			code, out, _ := runTestCLI(t, r, []string{"auth", sub, "-h"}, "")
			assert.Equal(t, ExitCodeOK, code)
			assert.Empty(t, out)
		})
	}
}

func TestIssue224VerboseFlagSafetyAndAuthLogger(t *testing.T) {
	assert.False(t, HasVerboseFlag([]string{"-verbose=bad"}))
	assert.False(t, HasVerboseFlag([]string{"--verbose=invalid"}))
	assert.False(t, HasVerboseFlag([]string{"-verbose", "-verbose=false", "-verbose=bad"}))
	assert.True(t, HasJSONFlag([]string{"-json=bad"}))

	for _, modelVal := range []string{"-verbose", "-verbose=bad", "--verbose=true"} {
		t.Run("auth login model "+modelVal+" does not enable debug logging", func(t *testing.T) {
			gotVerbose := false
			r := newTestRouter(t, RouterDeps{
				NewLogger: func(_ *config.Config, verbose bool) (*slog.Logger, func()) {
					gotVerbose = verbose
					return slog.New(slog.NewTextHandler(io.Discard, nil)), func() {}
				},
				RunAuth: RunAuthWithConfig,
			})
			_, _, _ = runTestCLI(t, r, []string{"auth", "login", "bogus", "-model", modelVal}, "")
			assert.False(t, gotVerbose)
		})
	}
}

func TestIssue224JSONHintAfterConsumedTerminatorAcrossCommands(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantCode int
		wantCmd  string
		wantJSON bool
	}{
		{"status consumed double dash", []string{"status", "-provider", "--", "-json", "-days=-1"}, ExitCodeUsage, "status", true},
		{"status consumed json", []string{"status", "-provider", "-json", "-days=-1"}, ExitCodeUsage, "status", false},
		{"learn consumed double dash", []string{"learn", "-provider", "--", "-json", "-days=0"}, ExitCodeUsage, "learn", true},
		{"learn consumed json", []string{"learn", "-provider", "-json", "-days=0"}, ExitCodeUsage, "learn", false},
		{"sync consumed double dash", []string{"sync", "-providers", "--", "-json", "-days=0"}, ExitCodeUsage, "sync", true},
		{"sync consumed json", []string{"sync", "-providers", "-json", "-days=0"}, ExitCodeUsage, "sync", false},
		{"unmatched list consumed double dash", []string{"unmatched", "list", "-provider", "--", "-json", "-limit=bad"}, ExitCodeUsage, "unmatched", true},
		{"unmatched list consumed json", []string{"unmatched", "list", "-provider", "-json", "-limit=bad"}, ExitCodeUsage, "unmatched", false},
		{"unmatched dismiss consumed double dash", []string{"unmatched", "dismiss", "NOPE", "-reason", "--", "-json"}, ExitCodeError, "unmatched", true},
		{"unmatched dismiss consumed json", []string{"unmatched", "dismiss", "NOPE", "-reason", "-json"}, ExitCodeError, "unmatched", false},
		{"unmatched dismiss parse error with json", []string{"unmatched", "dismiss", "NOPE", "-unknown", "-json"}, ExitCodeUsage, "unmatched", true},
		{"unmatched clear consumed double dash", []string{"unmatched", "clear", "-provider", "--", "-json", "-older-than=bad"}, ExitCodeUsage, "unmatched", true},
		{"unmatched clear parse error with json", []string{"unmatched", "clear", "-unknown", "-json"}, ExitCodeUsage, "unmatched", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestRouter(t, RouterDeps{
				RunUnmatched: func(_ *config.Config, args []string, out io.Writer) error {
					return runUnmatchedCommandAt(storage.NewMockRepository(), args, out, time.Time{})
				},
			})
			code, out, stderr := runTestCLI(t, r, tc.args, "")
			assert.Equal(t, tc.wantCode, code)
			if tc.wantJSON {
				var raw map[string]any
				if assert.NoError(t, json.Unmarshal([]byte(out), &raw)) {
					assert.Equal(t, tc.wantCmd, raw["command"])
					assert.Equal(t, false, raw["ok"])
				}
			} else {
				assert.Empty(t, out)
				assert.NotEmpty(t, stderr)
			}
		})
	}
}

func TestIssue224UnmatchedStorageInitPreservesJSONMode(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))
	cfg := &config.Config{}
	cfg.Storage.DatabasePath = filepath.Join(blocker, "monarch_sync.db")

	r := newTestRouter(t, RouterDeps{
		LoadConfig:   func() *config.Config { return cfg },
		RunUnmatched: defaultRunUnmatched,
	})

	code, out, _ := runTestCLI(t, r, []string{"unmatched", "dismiss", "ORD-1", "-reason", "--", "-json"}, "")
	assert.Equal(t, ExitCodeError, code)
	var payload CommandErrorJSONOutput
	if assert.NoError(t, json.Unmarshal([]byte(out), &payload)) {
		assert.Equal(t, "unmatched", payload.Command)
		assert.False(t, payload.OK)
		assert.NotNil(t, payload.Error)
		assert.Contains(t, payload.Error.Message, "failed to initialize storage")
	}

	code, out, stderr := runTestCLI(t, r, []string{"unmatched", "dismiss", "ORD-1", "-reason", "-json"}, "")
	assert.Equal(t, ExitCodeError, code)
	assert.Empty(t, out)
	assert.Contains(t, stderr, "failed to initialize storage")

	for _, args := range [][]string{
		{"unmatched", "list", "-provider", "walmart", "-json"},
		{"unmatched", "clear", "-provider", "walmart", "-json"},
	} {
		code, out, _ = runTestCLI(t, r, args, "")
		assert.Equal(t, ExitCodeError, code, args)
		var subPayload CommandErrorJSONOutput
		if assert.NoError(t, json.Unmarshal([]byte(out), &subPayload), args) {
			assert.Equal(t, "unmatched", subPayload.Command)
			assert.False(t, subPayload.OK)
			assert.NotNil(t, subPayload.Error)
			assert.Contains(t, subPayload.Error.Message, "failed to initialize storage")
		}
	}

	okCfg := &config.Config{}
	okCfg.Storage.DatabasePath = filepath.Join(t.TempDir(), "unmatched.db")
	rOK := newTestRouter(t, RouterDeps{
		LoadConfig:   func() *config.Config { return okCfg },
		RunUnmatched: defaultRunUnmatched,
	})
	code, out, _ = runTestCLI(t, rOK, []string{"unmatched", "list", "-json"}, "")
	assert.Equal(t, ExitCodeOK, code)
	var listPayload UnmatchedListJSONOutput
	if assert.NoError(t, json.Unmarshal([]byte(out), &listPayload)) {
		assert.True(t, listPayload.OK)
		assert.Equal(t, "unmatched", listPayload.Command)
	}
}
