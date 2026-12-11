package claudecli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients/cliutil"
	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

func newMockClient(
	lookPath func(string) (string, error),
	runCmd func(ctx context.Context, binary string, args []string, stdin string) ([]byte, []byte, error),
) *Client {
	c := NewClient("claude")
	if lookPath != nil {
		c.lookPath = lookPath
	} else {
		c.lookPath = func(bin string) (string, error) { return "/usr/local/bin/" + bin, nil }
	}
	c.runCmd = runCmd
	return c
}

func TestNewClient_DefaultsAndBinaryAccessor(t *testing.T) {
	assert.Equal(t, DefaultBinary, NewClient("").Binary())
	assert.Equal(t, DefaultBinary, NewClient("   ").Binary())
	assert.Equal(t, "/opt/bin/claude", NewClient("  /opt/bin/claude  ").Binary())

	var nilClient *Client
	assert.Equal(t, "", nilClient.Binary())
	assert.Equal(t, "", nilClient.Endpoint())
	require.Error(t, nilClient.CheckInstalled())
	_, err := nilClient.CheckOffline()
	require.Error(t, err)
}

func TestClient_EndpointAndCheckOffline(t *testing.T) {
	c := newMockClient(nil, nil)
	assert.Equal(t, "", c.Endpoint())

	detail, err := c.CheckOffline()
	require.NoError(t, err)
	assert.Equal(t, "CLI found (offline)", detail)

	missing := newMockClient(func(string) (string, error) {
		return "", exec.ErrNotFound
	}, nil)
	assert.Equal(t, "", missing.Endpoint())
	_, err = missing.CheckOffline()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found in PATH")
}

func TestCreateChatCompletion_BuildsArgsAndParsesJSONEnvelope(t *testing.T) {
	var capturedBin string
	var capturedArgs []string
	var capturedStdin string

	c := newMockClient(nil, func(_ context.Context, binary string, args []string, stdin string) ([]byte, []byte, error) {
		capturedBin = binary
		capturedArgs = append([]string(nil), args...)
		capturedStdin = stdin
		return []byte(`{"type":"result","subtype":"success","is_error":false,"result":"{\"categorizations\":[{\"item_name\":\"Milk\",\"category_id\":\"cat-1\",\"category_name\":\"Groceries\",\"confidence\":0.95}]}"}`), nil, nil
	})

	resp, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
		Model:          "claude-haiku-4-5",
		ResponseFormat: &categorizer.ResponseFormat{Type: "json_object"},
		Messages: []categorizer.Message{
			{Role: "system", Content: "Always respond with valid JSON."},
			{Role: "user", Content: "Categorize Milk"},
		},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Len(t, resp.Choices, 1)
	assert.Equal(t, "assistant", resp.Choices[0].Message.Role)
	assert.JSONEq(t, `{"categorizations":[{"item_name":"Milk","category_id":"cat-1","category_name":"Groceries","confidence":0.95}]}`, resp.Choices[0].Message.Content)

	assert.Equal(t, "/usr/local/bin/claude", capturedBin)
	assert.Equal(t, []string{
		"-p",
		"--output-format", "json",
		"--no-session-persistence",
		"--tools", "",
		"--disable-slash-commands",
		"--strict-mcp-config",
		"--setting-sources", "user",
		"--settings", `{"disableAllHooks":true}`,
		"--model", "claude-haiku-4-5",
		"--system-prompt", "Always respond with valid JSON.",
	}, capturedArgs)
	assert.Equal(t, "Categorize Milk", capturedStdin)
}

func TestCreateChatCompletion_DefaultModelOmitsModelFlagAndHandlesMultiTurn(t *testing.T) {
	var capturedArgs []string
	var capturedStdin string

	c := newMockClient(nil, func(_ context.Context, _ string, args []string, stdin string) ([]byte, []byte, error) {
		capturedArgs = append([]string(nil), args...)
		capturedStdin = stdin
		return []byte(`{"type":"result","is_error":false,"result":"plain reply"}`), nil, nil
	})

	resp, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
		Model: "default",
		Messages: []categorizer.Message{
			{Role: "system", Content: "System 1"},
			{Role: "system", Content: "System 2"},
			{Role: "user", Content: "First"},
			{Role: "assistant", Content: "Second"},
			{Role: "user", Content: "Third"},
		},
	})

	require.NoError(t, err)
	assert.Equal(t, "plain reply", resp.Choices[0].Message.Content)
	assert.NotContains(t, capturedArgs, "--model")
	assert.Equal(t, []string{
		"-p",
		"--output-format", "json",
		"--no-session-persistence",
		"--tools", "",
		"--disable-slash-commands",
		"--strict-mcp-config",
		"--setting-sources", "user",
		"--settings", `{"disableAllHooks":true}`,
		"--system-prompt", "System 1\n\nSystem 2",
	}, capturedArgs)
	assert.Equal(t, "user:\nFirst\n\nassistant:\nSecond\n\nuser:\nThird", capturedStdin)
}

func TestCreateChatCompletion_ExtractsJSONFromFencesAndProse(t *testing.T) {
	tests := []struct {
		name   string
		result string
		want   string
	}{
		{
			name:   "markdown json code fence",
			result: "```json\n{\"categorizations\":[{\"item_name\":\"Eggs\"}]}\n```",
			want:   `{"categorizations":[{"item_name":"Eggs"}]}`,
		},
		{
			name:   "bare markdown code fence",
			result: "```\n{\"categorizations\":[]}\n```",
			want:   `{"categorizations":[]}`,
		},
		{
			name:   "prose surrounding json with braces inside string",
			result: "Here is the JSON result:\n{\"categorizations\":[{\"item_name\":\"Cup {Large} \\\"XL\\\"\"}]}\nDone.",
			want:   `{"categorizations":[{"item_name":"Cup {Large} \"XL\""}]}`,
		},
		{
			name:   "unmatched opening brace in prose before valid JSON",
			result: "Note: { is an unmatched brace.\n{\"categorizations\":[{\"item_name\":\"Bread\"}]}",
			want:   `{"categorizations":[{"item_name":"Bread"}]}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newMockClient(nil, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
				payload := `{"type":"result","is_error":false,"result":` + quoteJSON(t, tc.result) + `}`
				return []byte(payload), nil, nil
			})
			resp, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
				Model:          "claude-haiku-4-5",
				ResponseFormat: &categorizer.ResponseFormat{Type: "json_object"},
				Messages:       []categorizer.Message{{Role: "user", Content: "hi"}},
			})
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, resp.Choices[0].Message.Content)
		})
	}
}

func TestCreateChatCompletion_Errors(t *testing.T) {
	t.Run("binary not found", func(t *testing.T) {
		c := newMockClient(func(string) (string, error) {
			return "", exec.ErrNotFound
		}, nil)
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found in PATH")
		assert.Contains(t, err.Error(), "CLAUDE_CLI_BINARY")
	})

	t.Run("no prompt messages", func(t *testing.T) {
		c := newMockClient(nil, nil)
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "system", Content: "only system"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no prompt messages")
	})

	t.Run("root JSON array reply is rejected", func(t *testing.T) {
		c := newMockClient(nil, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return []byte(`{"type":"result","is_error":false,"result":"[{\"item_name\":\"Milk\"}]"}`), nil, nil
		})
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:          "claude-haiku-4-5",
			ResponseFormat: &categorizer.ResponseFormat{Type: "json_object"},
			Messages:       []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.ErrorIs(t, err, cliutil.ErrNoJSONObject)
	})

	t.Run("auth failure JSON envelope with non-zero exit", func(t *testing.T) {
		c := newMockClient(nil, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return []byte(`{"type":"result","is_error":true,"api_error_status":null,"result":"Failed to authenticate: run claude auth login"}`),
				nil, errors.New("exit status 1")
		})
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Failed to authenticate")
		var apiErr *llmerr.APIError
		assert.False(t, errors.As(err, &apiErr))
	})

	t.Run("429 API error status wraps as retryable llmerr.APIError", func(t *testing.T) {
		c := newMockClient(nil, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return []byte(`{"type":"result","is_error":true,"api_error_status":429,"result":"rate limit exceeded"}`),
				nil, errors.New("exit status 1")
		})
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, 429, apiErr.StatusCode)
		assert.True(t, apiErr.IsRetryable())
		assert.Contains(t, err.Error(), "rate limit exceeded")
	})

	t.Run("401 API error status wraps as non-retryable llmerr.APIError", func(t *testing.T) {
		c := newMockClient(nil, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return []byte(`{"type":"result","is_error":true,"api_error_status":401,"result":"unauthorized"}`),
				nil, errors.New("exit status 1")
		})
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, 401, apiErr.StatusCode)
		assert.False(t, apiErr.IsRetryable())
	})

	t.Run("non-zero exit with plain stderr", func(t *testing.T) {
		c := newMockClient(nil, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return nil, []byte("something broke on stderr\n"), errors.New("exit status 2")
		})
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "something broke on stderr")
	})

	t.Run("invalid JSON response when json_object requested", func(t *testing.T) {
		c := newMockClient(nil, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return []byte(`{"type":"result","is_error":false,"result":"Sorry, I cannot help with that."}`), nil, nil
		})
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			ResponseFormat: &categorizer.ResponseFormat{Type: "json_object"},
			Messages:       []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "did not contain a valid JSON object")
	})

	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		c := newMockClient(nil, nil)
		_, err := c.CreateChatCompletion(ctx, categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("internal timeout fires when command blocks", func(t *testing.T) {
		c := newMockClient(nil, func(ctx context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			<-ctx.Done()
			return nil, nil, ctx.Err()
		})
		c.timeout = 10 * time.Millisecond
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Contains(t, err.Error(), "timed out")
	})

	t.Run("empty stdout or invalid JSON envelope or empty result", func(t *testing.T) {
		cEmpty := newMockClient(nil, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return nil, nil, nil
		})
		_, err := cEmpty.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty output")

		cBad := newMockClient(nil, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return []byte("not json at all"), nil, nil
		})
		_, err = cBad.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to parse claude CLI JSON response")

		cNoText := newMockClient(nil, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return []byte(`{"type":"result","is_error":false,"result":"   "}`), nil, nil
		})
		_, err = cNoText.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no text content")
	})
}

func TestHealthCheck(t *testing.T) {
	fixedNow := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	t.Run("logged in with future expiry succeeds", func(t *testing.T) {
		c := newMockClient(nil, func(_ context.Context, _ string, args []string, _ string) ([]byte, []byte, error) {
			assert.Equal(t, []string{"auth", "status", "--json"}, args)
			return []byte(`{"loggedIn":true,"authMethod":"claude.ai","loginExpiresAt":"2026-12-04T12:00:00Z"}`), nil, nil
		})
		c.now = func() time.Time { return fixedNow }
		require.NoError(t, c.HealthCheck(context.Background()))
	})

	t.Run("logged in with non-zero exit fails", func(t *testing.T) {
		c := newMockClient(nil, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return []byte(`{"loggedIn":true,"authMethod":"claude.ai"}`), []byte("warning: nonzero"), errors.New("exit status 1")
		})
		err := c.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exited with error")
	})

	t.Run("logged out fails with login hint", func(t *testing.T) {
		c := newMockClient(nil, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return []byte(`{"loggedIn":false,"authMethod":"none"}`), nil, errors.New("exit status 1")
		})
		err := c.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not signed in")
		assert.Contains(t, err.Error(), "claude auth login")
	})

	t.Run("expired loginExpiresAt fails with login hint", func(t *testing.T) {
		c := newMockClient(nil, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return []byte(`{"loggedIn":true,"authMethod":"claude.ai","loginExpiresAt":"2026-12-02T12:00:00Z"}`), nil, nil
		})
		c.now = func() time.Time { return fixedNow }
		err := c.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "login expired")
		assert.Contains(t, err.Error(), "claude auth login")
	})

	t.Run("reports unsupported auth check error when auth status subcommand is unsupported", func(t *testing.T) {
		calls := 0
		c := newMockClient(nil, func(_ context.Context, _ string, args []string, _ string) ([]byte, []byte, error) {
			calls++
			if calls == 1 {
				assert.Equal(t, []string{"auth", "status", "--json"}, args)
				return nil, []byte("error: unknown command 'auth'"), errors.New("exit status 1")
			}
			assert.Equal(t, []string{"--version"}, args)
			return []byte("1.0.0 (Claude Code)\n"), nil, nil
		})
		err := c.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "1.0.0 (Claude Code)")
		assert.Contains(t, err.Error(), "authentication check unsupported")
		assert.Equal(t, 2, calls)
	})

	t.Run("unrelated unknown-option diagnostic does not trigger version fallback", func(t *testing.T) {
		calls := 0
		c := newMockClient(nil, func(_ context.Context, _ string, args []string, _ string) ([]byte, []byte, error) {
			calls++
			assert.Equal(t, []string{"auth", "status", "--json"}, args)
			return nil, []byte("error: unknown option '--unrelated'"), errors.New("exit status 1")
		})
		err := c.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown option '--unrelated'")
		assert.NotContains(t, err.Error(), "authentication check unsupported")
		assert.Equal(t, 1, calls)
	})

	t.Run("missing binary fails", func(t *testing.T) {
		c := newMockClient(func(string) (string, error) { return "", exec.ErrNotFound }, nil)
		err := c.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found in PATH")
	})

	t.Run("auth check non-zero failure and unexpected output", func(t *testing.T) {
		cFail := newMockClient(nil, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return nil, []byte("keychain locked"), errors.New("exit status 1")
		})
		err := cFail.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "keychain locked")

		cUnexpected := newMockClient(nil, func(_ context.Context, _ string, _ []string, _ string) ([]byte, []byte, error) {
			return []byte(`{"status":"weird"}`), nil, nil
		})
		err = cUnexpected.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected output")
	})
}

func TestSubprocessExecution_WithFakeBinaryScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test skipped on windows")
	}

	tmpDir := t.TempDir()
	fakeBin := filepath.Join(tmpDir, "fake-claude")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-should-not-leak-to-claude-cli")
	script := "#!/bin/sh\n" +
		"if [ -n \"$ANTHROPIC_API_KEY\" ]; then\n" +
		"  printf '{\"type\":\"result\",\"is_error\":true,\"result\":\"ANTHROPIC_API_KEY leaked\"}\\n'\n" +
		"  exit 1\n" +
		"fi\n" +
		"if [ \"$1\" = \"auth\" ] && [ \"$2\" = \"status\" ]; then\n" +
		"  cat <<'EOF'\n" +
		"{\"loggedIn\":true,\"authMethod\":\"claude.ai\"}\n" +
		"EOF\n" +
		"  exit 0\n" +
		"fi\n" +
		"echo \"non-fatal warning on stderr\" >&2\n" +
		"prompt=\"$(cat)\"\n" +
		"if [ -z \"$prompt\" ]; then\n" +
		"  cat <<'EOF'\n" +
		"{\"type\":\"result\",\"is_error\":true,\"result\":\"empty stdin\"}\n" +
		"EOF\n" +
		"  exit 1\n" +
		"fi\n" +
		"cat <<'EOF'\n" +
		"{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"```json\\n{\\\"categorizations\\\":[{\\\"item_name\\\":\\\"Bananas\\\",\\\"category_id\\\":\\\"g1\\\",\\\"category_name\\\":\\\"Groceries\\\",\\\"confidence\\\":0.98}]}\\n```\"}\n" +
		"EOF\n"
	require.NoError(t, os.WriteFile(fakeBin, []byte(script), 0700))

	client := NewClient(fakeBin)
	require.NoError(t, client.CheckInstalled())
	require.NoError(t, client.HealthCheck(context.Background()))

	resp, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
		Model:          "claude-haiku-4-5",
		ResponseFormat: &categorizer.ResponseFormat{Type: "json_object"},
		Messages: []categorizer.Message{
			{Role: "system", Content: "Return JSON."},
			{Role: "user", Content: "1. Bananas - $1.99"},
		},
	})
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
	assert.JSONEq(t, `{"categorizations":[{"item_name":"Bananas","category_id":"g1","category_name":"Groceries","confidence":0.98}]}`, resp.Choices[0].Message.Content)
}

func TestSubprocessCancellation_BoundsWaitWhenChildHoldsPipesOpen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test skipped on windows")
	}

	tmpDir := t.TempDir()
	readyFile := filepath.Join(tmpDir, "child-ready")
	wrapperBin := filepath.Join(tmpDir, "blocking-wrapper")
	// Spawns a background child that inherits stdout/stderr without exec,
	// signals readiness via readyFile, then blocks. Killing only the wrapper
	// leaves the child holding pipes open; cmd.WaitDelay must bound how long
	// CreateChatCompletion waits after cancellation.
	script := "#!/bin/sh\n(touch \"" + readyFile + "\"; sleep 12) &\nwait\n"
	require.NoError(t, os.WriteFile(wrapperBin, []byte(script), 0700))

	client := NewClient(wrapperBin)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, err := client.CreateChatCompletion(ctx, categorizer.ChatCompletionRequest{
			Model:    "claude-haiku-4-5",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		errCh <- err
	}()

	// Wait for the background child to actually start and inherit pipes.
	require.Eventually(t, func() bool {
		_, err := os.Stat(readyFile)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "child process did not signal readiness")

	canceledAt := time.Now()
	cancel()

	err := <-errCh
	elapsedSinceCancel := time.Since(canceledAt)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Less(t, elapsedSinceCancel, 6*time.Second, "WaitDelay should bound pipe wait well before child sleep exits")
}

func quoteJSON(t *testing.T, s string) string {
	t.Helper()
	b, err := jsonMarshalString(s)
	require.NoError(t, err)
	return string(b)
}

func jsonMarshalString(s string) ([]byte, error) {
	// Keep test helper self-contained without pulling extra packages.
	var out []byte
	out = append(out, '"')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			out = append(out, '\\', '"')
		case '\\':
			out = append(out, '\\', '\\')
		case '\n':
			out = append(out, '\\', 'n')
		case '\r':
			out = append(out, '\\', 'r')
		case '\t':
			out = append(out, '\\', 't')
		default:
			out = append(out, s[i])
		}
	}
	out = append(out, '"')
	return out, nil
}
