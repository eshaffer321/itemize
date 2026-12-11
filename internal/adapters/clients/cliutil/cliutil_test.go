package cliutil

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

func TestExtractJSONObject(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{
			name: "raw valid json",
			raw:  `  {"a":1,"b":"ok"}  `,
			want: `{"a":1,"b":"ok"}`,
		},
		{
			name: "markdown json fence",
			raw:  "```json\n{\"categorizations\":[{\"item_name\":\"Eggs\"}]}\n```",
			want: `{"categorizations":[{"item_name":"Eggs"}]}`,
		},
		{
			name: "bare markdown fence with surrounding prose inside",
			raw:  "```\nResult:\n{\"ok\":true}\n```",
			want: `{"ok":true}`,
		},
		{
			name: "prose around json containing escaped quotes and braces",
			raw:  "Sure:\n{\"item\":\"Cup {Large} \\\"XL\\\"\"}\nThanks!",
			want: `{"item":"Cup {Large} \"XL\""}`,
		},
		{
			name: "unmatched opening brace before valid nested json",
			raw:  "Note: { is unmatched.\n{\"categorizations\":[{\"item_name\":\"Bread\"}]}",
			want: `{"categorizations":[{"item_name":"Bread"}]}`,
		},
		{
			name: "non-json fence followed by standalone valid json object",
			raw:  "Example:\n```sh\necho hi\n```\n{\"ok\":true}",
			want: `{"ok":true}`,
		},
		{
			name:    "non-json fence followed by json array fence is rejected",
			raw:     "Example:\n```sh\necho hi\n```\n```json\n[{\"categorizations\":[]}]\n```",
			wantErr: true,
		},
		{
			name: "non-json fence followed by valid json object fence",
			raw:  "Example:\n```sh\necho hi\n```\n```json\n{\"ok\":true}\n```",
			want: `{"ok":true}`,
		},
		{
			name:    "empty input",
			raw:     "   ",
			wantErr: true,
		},
		{
			name:    "json array is not object",
			raw:     `[1, 2, 3]`,
			wantErr: true,
		},
		{
			name:    "json array of objects is rejected instead of extracting first element",
			raw:     `[{"item_name":"Milk","category_id":"g1"}]`,
			wantErr: true,
		},
		{
			name:    "fenced json array of objects is rejected",
			raw:     "```json\n[{\"item_name\":\"Milk\",\"category_id\":\"g1\"}]\n```",
			wantErr: true,
		},
		{
			name:    "plain prose without json",
			raw:     "Sorry, I cannot help with that.",
			wantErr: true,
		},
		{
			name:    "unclosed json object",
			raw:     `{"a": 1`,
			wantErr: true,
		},
		{
			name:    "invalid json between braces",
			raw:     `{not valid json}`,
			wantErr: true,
		},
		{
			name:    "fence without newline",
			raw:     "```inline```",
			wantErr: true,
		},
		{
			name:    "unclosed fence",
			raw:     "```json\nnot json",
			wantErr: true,
		},
		{
			name: "many stray braces before valid json remain linear time",
			raw:  strings.Repeat("{", 20000) + "\n{\"ok\":true}",
			want: `{"ok":true}`,
		},
		{
			name:    "many stray braces without valid json fail quickly",
			raw:     strings.Repeat("{", 20000),
			wantErr: true,
		},
		{
			name: "inch mark quote in surrounding prose does not swallow json object",
			raw:  "The 12\" ruler:\n{\"categorizations\":[]}",
			want: `{"categorizations":[]}`,
		},
		{
			name: "same-line quote in surrounding prose does not swallow json object",
			raw:  `The 12" ruler {"categorizations":[]}`,
			want: `{"categorizations":[]}`,
		},
		{
			name: "stray opening brace and prose quote on prior line still recover json object",
			raw:  "Note: { see 12\" ruler\n{\"categorizations\":[{\"item_name\":\"Cup {Large} \\\"XL\\\"\"}]}",
			want: `{"categorizations":[{"item_name":"Cup {Large} \"XL\""}]}`,
		},
		{
			name: "stray opening brace and prose quote on same line still recover json object",
			raw:  `Note: { see 12" ruler: {"categorizations":[]}`,
			want: `{"categorizations":[]}`,
		},
		{
			name: "stray opening brace followed by unclosed quoted text on same line still recovers json object",
			raw:  `Note: { "unclosed quote {"categorizations":[]}`,
			want: `{"categorizations":[]}`,
		},
		{
			name: "repeated valid-looking prefixes fall back cleanly to linear stack recovery",
			raw:  strings.Repeat(`{"a":`, 5000) + `{"ok":true}`,
			want: `{"ok":true}`,
		},
		{
			name: "repeated valid-looking prefixes with prose quote and newline stay linear and recover",
			raw:  strings.Repeat(`{"a":`, 5000) + "12\" ruler\n{\"ok\":true}",
			want: `{"ok":true}`,
		},
		{
			name: "repeated valid-looking prefixes with same-line unclosed quote recover object via bounded tail scan",
			raw:  strings.Repeat(`{"a":`, 200) + `Note: { "unclosed quote {"categorizations":[]}`,
			want: `{"categorizations":[]}`,
		},
		{
			name: "repeated prefixes with same-line unclosed quote prefer earliest recoverable object in tail",
			raw:  strings.Repeat(`{"a":`, 200) + `Note: { "unclosed quote {"first":1} {"second":2}`,
			want: `{"first":1}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ExtractJSONObject(tc.raw)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrNoJSONObject)
				return
			}
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, got)
		})
	}
}

func TestResolveBinary(t *testing.T) {
	t.Run("resolves default when empty and canonicalizes relative path when abs=true", func(t *testing.T) {
		var lookedUp string
		got, err := ResolveBinary("  ", "agy", func(bin string) (string, error) {
			lookedUp = bin
			return filepath.Join(".", "bin", bin), nil
		}, true, "agy CLI", "install agy")
		require.NoError(t, err)
		assert.Equal(t, "agy", lookedUp)
		assert.True(t, filepath.IsAbs(got))
		assert.Equal(t, "agy", filepath.Base(got))
	})

	t.Run("preserves relative path when abs=false and formats not-found hint", func(t *testing.T) {
		rel := filepath.Join(".", "bin", "claude")
		got, err := ResolveBinary(rel, "claude", func(bin string) (string, error) {
			return bin, nil
		}, false, "claude CLI", "install Claude Code")
		require.NoError(t, err)
		assert.Equal(t, rel, got)

		_, err = ResolveBinary("missing-bin", "agy", func(string) (string, error) {
			return "", exec.ErrNotFound
		}, true, "agy CLI", "install agy")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found in PATH")
		assert.Contains(t, err.Error(), "install agy")
	})
}

func TestRunCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test skipped on windows")
	}

	tmpDir := t.TempDir()
	scriptPath := filepath.Join(tmpDir, "echo-env")
	cwdFile := filepath.Join(tmpDir, "cwd.txt")
	script := "#!/bin/sh\nset -eu\npwd > \"" + cwdFile + "\"\nprintf 'secret=%s|stdin=%s' \"${SECRET_KEY:-}\" \"$(cat)\"\n"
	require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o700))

	t.Setenv("SECRET_KEY", "must-strip")
	stdout, stderr, err := RunCommand(context.Background(), scriptPath, nil, "hello", RunOptions{
		StripEnv:           []string{"SECRET_KEY"},
		IsolatedDirPattern: "itemize-cliutil-test-*",
	})
	require.NoError(t, err)
	assert.Empty(t, stderr)
	assert.Equal(t, "secret=|stdin=hello", string(stdout))

	cwdRaw, err := os.ReadFile(cwdFile)
	require.NoError(t, err)
	cwd := strings.TrimSpace(string(cwdRaw))
	assert.Contains(t, filepath.Base(cwd), "itemize-cliutil-test-")
	_, statErr := os.Stat(cwd)
	assert.True(t, os.IsNotExist(statErr), "isolated working dir must be cleaned up on exit")

	t.Setenv("TMPDIR", filepath.Join(tmpDir, "does-not-exist"))
	_, _, err = RunCommand(context.Background(), scriptPath, nil, "", RunOptions{
		IsolatedDirPattern: "itemize-cliutil-test-*",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "create isolated working directory")
}

func TestFilterEnvWithout(t *testing.T) {
	environ := []string{
		"PATH=/usr/bin",
		"GEMINI_API_KEY=secret1",
		"openai_api_key=secret2",
		"KEEP_ME=value=with=equals",
		"MALFORMED_ENTRY_WITHOUT_EQ",
	}

	filtered := FilterEnvWithout(environ, "GEMINI_API_KEY", "OPENAI_API_KEY")
	assert.Equal(t, []string{
		"PATH=/usr/bin",
		"KEEP_ME=value=with=equals",
		"MALFORMED_ENTRY_WITHOUT_EQ",
	}, filtered)
}

func TestWithDefaultTimeout(t *testing.T) {
	t.Run("preserves existing context deadline", func(t *testing.T) {
		parent, parentCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer parentCancel()
		parentDeadline, _ := parent.Deadline()

		gotCtx, cancel := WithDefaultTimeout(parent, 2*time.Minute, time.Minute)
		defer cancel()
		gotDeadline, ok := gotCtx.Deadline()
		require.True(t, ok)
		assert.Equal(t, parentDeadline, gotDeadline)
	})

	t.Run("uses configured duration when positive", func(t *testing.T) {
		configured := 200 * time.Millisecond
		before := time.Now()
		gotCtx, cancel := WithDefaultTimeout(context.Background(), configured, time.Minute)
		after := time.Now()
		defer cancel()
		deadline, ok := gotCtx.Deadline()
		require.True(t, ok)
		assert.False(t, deadline.Before(before.Add(configured)), "deadline must be >= before + configured")
		assert.False(t, deadline.After(after.Add(configured)), "deadline must be <= after + configured")
	})

	t.Run("falls back when configured is non-positive", func(t *testing.T) {
		fallback := 150 * time.Millisecond
		before := time.Now()
		gotCtx, cancel := WithDefaultTimeout(context.Background(), 0, fallback)
		after := time.Now()
		defer cancel()
		deadline, ok := gotCtx.Deadline()
		require.True(t, ok)
		assert.False(t, deadline.Before(before.Add(fallback)), "deadline must be >= before + fallback")
		assert.False(t, deadline.After(after.Add(fallback)), "deadline must be <= after + fallback")
	})
}

func TestComputeWaitDelay(t *testing.T) {
	assert.Equal(t, DefaultWaitDelay, ComputeWaitDelay(context.Background()))

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer shortCancel()
	shortDelay := ComputeWaitDelay(shortCtx)
	assert.GreaterOrEqual(t, shortDelay, MinWaitDelay)
	assert.LessOrEqual(t, shortDelay, 350*time.Millisecond)

	tinyCtx, tinyCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer tinyCancel()
	assert.Equal(t, MinWaitDelay, ComputeWaitDelay(tinyCtx))

	expiredCtx, expiredCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expiredCancel()
	assert.Equal(t, MinWaitDelay, ComputeWaitDelay(expiredCtx))
}

func TestFirstNonEmptyTrimmed(t *testing.T) {
	assert.Equal(t, "hello", FirstNonEmptyTrimmed("", "   ", "  hello  ", "world"))
	assert.Equal(t, "", FirstNonEmptyTrimmed("", "  \t\n "))
}

func TestTruncateForError(t *testing.T) {
	assert.Equal(t, "hello", TruncateForError("  hello  ", 10))
	assert.Equal(t, "hello", TruncateForError("hello", 5))
	assert.Equal(t, "hel...", TruncateForError("hello", 3))
	assert.Equal(t, "caf...", TruncateForError("café!", 3))
	assert.Equal(t, "", TruncateForError("hello", 0))
}

func TestIsUnsupportedSubcommandError(t *testing.T) {
	assert.True(t, IsUnsupportedSubcommandError(nil, []byte("error: unknown command 'auth'"), "auth", "status"))
	assert.True(t, IsUnsupportedSubcommandError(nil, []byte("Error: unknown flag: --status"), "login", "--status"))
	assert.True(t, IsUnsupportedSubcommandError([]byte("flag provided but not defined: -status"), nil, "login", "-status"))
	assert.True(t, IsUnsupportedSubcommandError(nil, []byte("unrecognized option --status"), "login", "--status"))
	assert.True(t, IsUnsupportedSubcommandError(nil, []byte("invalid option --status")))
	assert.True(t, IsUnsupportedSubcommandError(nil, []byte("invalid flag --status"), "--status"))

	// Must not match prefix collisions, unrelated diagnostics, or tokens on a different stream/line.
	assert.False(t, IsUnsupportedSubcommandError(nil, []byte("Error: unknown flag: --status-format"), "login", "--status"))
	assert.False(t, IsUnsupportedSubcommandError([]byte("status ok\n"), []byte("Error: unknown flag: --other\n"), "login", "--status", "status"))
	assert.False(t, IsUnsupportedSubcommandError(nil, []byte("keyring error: unrecognized credential format"), "login", "--status"))
	assert.False(t, IsUnsupportedSubcommandError(nil, []byte("error: unknown flag: --unrelated"), "login", "--status"))
	assert.False(t, IsUnsupportedSubcommandError(nil, []byte("Error: not signed in; run 'agy login' to sign in"), "login", "--status"))
}

func TestBinaryNotFoundError(t *testing.T) {
	err := BinaryNotFoundError("agy CLI", "agy", "install agy")
	require.Error(t, err)
	assert.Equal(t, `agy CLI binary "agy" not found in PATH — install agy`, err.Error())
}

func TestUnsupportedAuthCheckError(t *testing.T) {
	t.Run("includes version when version probe succeeds", func(t *testing.T) {
		err := UnsupportedAuthCheckError(context.Background(), context.Background(), func(_ context.Context, _ string, args []string, _ string) ([]byte, []byte, error) {
			assert.Equal(t, []string{"--version"}, args)
			return []byte("1.2.3\n"), nil, nil
		}, "/bin/tool", "tool CLI", "tool auth status", "Tool CLI")
		require.Error(t, err)
		assert.Equal(t, "tool CLI (1.2.3) does not support 'tool auth status'; authentication check unsupported — upgrade Tool CLI", err.Error())
	})

	t.Run("omits version parens when stdout is blank", func(t *testing.T) {
		err := UnsupportedAuthCheckError(context.Background(), context.Background(), func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return []byte("   \n"), nil, nil
		}, "/bin/tool", "tool CLI", "tool auth status", "Tool CLI")
		require.Error(t, err)
		assert.Equal(t, "tool CLI does not support 'tool auth status'; authentication check unsupported — upgrade Tool CLI", err.Error())
	})

	t.Run("reports version probe stderr detail and raw error fallback", func(t *testing.T) {
		err := UnsupportedAuthCheckError(context.Background(), context.Background(), func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return nil, []byte("broken binary"), errors.New("exit status 1")
		}, "/bin/tool", "tool CLI", "tool auth status", "Tool CLI")
		require.Error(t, err)
		assert.Equal(t, "tool CLI auth check unsupported and version check failed: broken binary", err.Error())

		err = UnsupportedAuthCheckError(context.Background(), context.Background(), func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return nil, nil, errors.New("exit status 2")
		}, "/bin/tool", "tool CLI", "tool auth status", "Tool CLI")
		require.Error(t, err)
		assert.Equal(t, "tool CLI auth check unsupported and version check failed: exit status 2", err.Error())
	})

	t.Run("propagates parent cancel and runCtx timeout", func(t *testing.T) {
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		err := UnsupportedAuthCheckError(canceledCtx, canceledCtx, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return nil, nil, context.Canceled
		}, "/bin/tool", "tool CLI", "tool auth status", "Tool CLI")
		require.ErrorIs(t, err, context.Canceled)

		expiredRunCtx, expCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer expCancel()
		err = UnsupportedAuthCheckError(context.Background(), expiredRunCtx, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return nil, nil, context.DeadlineExceeded
		}, "/bin/tool", "tool CLI", "tool auth status", "Tool CLI")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Contains(t, err.Error(), "tool CLI health check timed out")
	})
}

func TestFoldMessages(t *testing.T) {
	t.Run("rejects empty or system-only messages", func(t *testing.T) {
		_, _, err := FoldMessages(nil)
		require.ErrorIs(t, err, ErrNoPromptMessages)

		_, _, err = FoldMessages([]categorizer.Message{
			{Role: "system", Content: "Return JSON."},
			{Role: "user", Content: "   \n\t  "},
		})
		require.ErrorIs(t, err, ErrNoPromptMessages)
	})

	t.Run("single user turn keeps content unwrapped and joins multiple system messages", func(t *testing.T) {
		sys, body, err := FoldMessages([]categorizer.Message{
			{Role: "SYSTEM", Content: "  Sys 1  "},
			{Role: "system", Content: "Sys 2"},
			{Role: "user", Content: "  Classify Milk  "},
		})
		require.NoError(t, err)
		assert.Equal(t, "Sys 1\n\nSys 2", sys)
		assert.Equal(t, "Classify Milk", body)
	})

	t.Run("multi-turn folds role headers and defaults blank role to user", func(t *testing.T) {
		sys, body, err := FoldMessages([]categorizer.Message{
			{Role: "", Content: "First"},
			{Role: "assistant", Content: "Second"},
			{Role: "user", Content: "Third"},
		})
		require.NoError(t, err)
		assert.Equal(t, "", sys)
		assert.Equal(t, "user:\nFirst\n\nassistant:\nSecond\n\nuser:\nThird", body)
	})
}
