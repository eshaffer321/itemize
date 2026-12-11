package cliutil

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
			name: "unmatched opening brace before valid json",
			raw:  "Note: { is unmatched.\n{\"item\":\"Milk\"}",
			want: `{"item":"Milk"}`,
		},
		{
			name: "non-json fence followed by valid json",
			raw:  "Example:\n```sh\necho hi\n```\n{\"ok\":true}",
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
	assert.True(t, IsUnsupportedSubcommandError([]byte("flag provided but not defined: -status"), nil, "login", "status"))
	assert.True(t, IsUnsupportedSubcommandError(nil, []byte("unrecognized option --status"), "login", "--status"))
	assert.True(t, IsUnsupportedSubcommandError(nil, []byte("invalid option --status")))
	assert.True(t, IsUnsupportedSubcommandError(nil, []byte("invalid flag --status"), "--status"))
	assert.False(t, IsUnsupportedSubcommandError(nil, []byte("keyring error: unrecognized credential format"), "login", "--status"))
	assert.False(t, IsUnsupportedSubcommandError(nil, []byte("error: unknown flag: --unrelated"), "login", "--status"))
	assert.False(t, IsUnsupportedSubcommandError(nil, []byte("Error: not signed in; run 'agy login' to sign in"), "login", "--status"))
}
