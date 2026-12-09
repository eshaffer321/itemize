package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/stretchr/testify/assert"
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
				r := newTestRouter(t, RouterDeps{LoadConfig: func() *config.Config { return cfg }})
				code, _, _ := runTestCLI(t, r, []string{provider, arg}, "")
				assert.Equal(t, ExitCodeUsage, code)
				assert.Empty(t, cfg.Providers.Amazon.CookieFile)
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
	t.Run("cache help", func(t *testing.T) {
		r := newTestRouter(t, RouterDeps{})
		code, out, _ := runTestCLI(t, r, []string{"cache", "--help"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Contains(t, out, "Usage:")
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
	for _, args := range [][]string{{"undo", "-unknown"}, {"owners", "clear"}, {"owners", "list", "-unknown"}} {
		code, _, _ := runTestCLI(t, r, args, "")
		assert.Equal(t, ExitCodeUsage, code, args)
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
					RunProviderSync: func(_ context.Context, actual *config.Config, _ *slog.Logger, p, _ string, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
						called = true
						want := value
						if want == "" {
							if p == "amazon" {
								want = "amazon-original"
							} else {
								want = "home-original"
							}
						}
						assert.Equal(t, want, providerCookieFile(actual, p))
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
				assert.NoError(t, json.Unmarshal([]byte(out), &payload))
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
	r := newTestRouter(t, RouterDeps{RunOwners: func(ctx context.Context, cfg *config.Config, _ *slog.Logger, args []string, in io.Reader, out io.Writer) error {
		return RunOwnersCommand(ctx, OwnersDeps{Config: cfg, OwnersPath: "/tmp/owners-test.yaml"}, args, in, out)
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
			expected := providerCookieFile(cfg, provider)
			r := newTestRouter(t, RouterDeps{LoadConfig: func() *config.Config { return cfg }, RunProviderSync: func(_ context.Context, got *config.Config, _ *slog.Logger, p, _ string, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
				assert.Equal(t, expected, providerCookieFile(got, p))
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
	for _, tc := range []struct{ provider, expected string }{
		{"amazon", "amazon-path.json"},
		{"homedepot", "configured cookie_file"},
		{"walmart", "Walmart browser cookies"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Providers.Amazon.CookieFile = "/tmp/amazon-path.json"
			cfg.Providers.HomeDepot.CookieFile = "/tmp/hd-path.json"
			r := newTestRouter(t, RouterDeps{LoadConfig: func() *config.Config { return cfg }, RunProviderSync: func(context.Context, *config.Config, *slog.Logger, string, string, SyncFlags, io.Reader, io.Writer) (*sync.Result, error) {
				return nil, errors.New("401 unauthorized")
			}})
			_, out, _ := runTestCLI(t, r, []string{tc.provider, "-json"}, "")
			var payload ProviderSyncJSONOutput
			if assert.NoError(t, json.Unmarshal([]byte(out), &payload)) && assert.NotNil(t, payload.Error) {
				assert.Contains(t, payload.Error.Fix, tc.expected)
				if tc.provider != "amazon" {
					assert.NotContains(t, payload.Error.Fix, "amazon-path.json")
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
