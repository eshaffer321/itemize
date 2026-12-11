// Package agycli contains the local Antigravity CLI (`agy`) subprocess adapter
// implementing categorizer.ChatClient and a zero-token HealthCheck.
//
// It invokes the user's unmodified `agy` binary (permitted under Antigravity
// ToS §6) without touching ~/.gemini/, piping the prompt on stdin without -p so
// receipt items never appear in process arguments or hit OS argv limits.
//
// For CWE-1427 prompt-injection defense against untrusted retailer item names,
// every invocation passes session-only `--settings` JSON pinning strict tool
// permissions and wildcard deny rules alongside `--disable-slash-commands`,
// `--sandbox`, an isolated empty temp working directory, and stripped LLM API
// key environment variables.
package agycli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/cliutil"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

const (
	// DefaultBinary is the default executable name searched on PATH.
	DefaultBinary = "agy"

	defaultTimeout       = 2 * time.Minute
	defaultHealthTimeout = 15 * time.Second
	defaultAuthCacheTTL  = 5 * time.Minute

	// Session-only --settings lockbox verified against agy v1.5.28.
	// Uses "agentMode":"" + "toolPermission":"strict" + wildcard deny rules
	// because --mode default is invalid on agy v1.5.28 and falls back to auto.
	// unsandboxed(*) is omitted because agy warns on personal accounts while
	// command(*) covers both sandboxed and unsandboxed commands.
	hardenedSettingsJSON = `{"agentMode":"","toolPermission":"strict","allowNonWorkspaceAccess":false,"enableTerminalSandbox":true,"disableSlashCommands":true,"modelProvider":"","permissions":{"allow":[],"ask":[],"deny":["command(*)","read_file(*)","write_file(*)","read_url(*)","execute_url(*)","download_url(*)","mcp(*)"]}}`
)

var strippedEnvKeys = []string{
	"GEMINI_API_KEY",
	"GOOGLE_API_KEY",
	"OPENAI_API_KEY",
	"OPENAI_APIKEY",
	"ANTHROPIC_API_KEY",
	"CLAUDE_API_KEY",
	"OPENROUTER_API_KEY",
}

// Client invokes a local Antigravity CLI binary to fulfill categorizer.ChatClient.
type Client struct {
	binary            string
	timeout           time.Duration
	healthTimeout     time.Duration
	authCacheTTL      time.Duration
	lookPath          func(string) (string, error)
	runCmd            func(ctx context.Context, binary string, args []string, stdin string) (stdout, stderr []byte, err error)
	now               func() time.Time
	authMu            sync.Mutex
	authGen           uint64
	authVerifiedUntil time.Time
}

// NewClient creates an Antigravity CLI client targeting binary (defaults to "agy" when empty).
func NewClient(binary string) *Client {
	bin := strings.TrimSpace(binary)
	if bin == "" {
		bin = DefaultBinary
	}
	return &Client{
		binary:        bin,
		timeout:       defaultTimeout,
		healthTimeout: defaultHealthTimeout,
		authCacheTTL:  defaultAuthCacheTTL,
		lookPath:      exec.LookPath,
		runCmd:        defaultRunCmd,
		now:           time.Now,
	}
}

// Binary returns the configured Antigravity CLI binary name or path.
func (c *Client) Binary() string {
	if c == nil {
		return ""
	}
	return c.binary
}

// Endpoint returns "" because agycli invokes a local binary rather than an HTTP endpoint.
func (c *Client) Endpoint() string {
	return ""
}

// CheckInstalled verifies that the configured agy binary is resolvable without
// spawning a subprocess or making network calls.
func (c *Client) CheckInstalled() error {
	_, err := c.resolveBinary()
	return err
}

// CheckOffline verifies that the configured agy binary is installed locally
// without spawning a subprocess or making network calls.
func (c *Client) CheckOffline() (string, error) {
	if err := c.CheckInstalled(); err != nil {
		return "", err
	}
	return cliutil.OfflineFoundDetail, nil
}

func (c *Client) resolveBinary() (string, error) {
	if c == nil {
		return "", errors.New("agy CLI client is nil")
	}
	return cliutil.ResolveBinary(
		c.binary,
		DefaultBinary,
		c.lookPath,
		true,
		"agy CLI",
		"install Google Antigravity CLI ('agy') or set AGY_CLI_BINARY",
	)
}

func (c *Client) nowTime() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Client) isAuthFresh() bool {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	return !c.authVerifiedUntil.IsZero() && c.nowTime().Before(c.authVerifiedUntil)
}

func (c *Client) authGeneration() uint64 {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	return c.authGen
}

func (c *Client) markAuthVerifiedIfCurrent(gen uint64) {
	ttl := c.authCacheTTL
	if ttl <= 0 {
		ttl = defaultAuthCacheTTL
	}
	c.authMu.Lock()
	defer c.authMu.Unlock()
	if c.authGen != gen {
		return
	}
	c.authVerifiedUntil = c.nowTime().Add(ttl)
}

func (c *Client) clearAuthVerified() {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	c.authGen++
	c.authVerifiedUntil = time.Time{}
}

func (c *Client) cmdRunner() func(ctx context.Context, binary string, args []string, stdin string) ([]byte, []byte, error) {
	if c != nil && c.runCmd != nil {
		return c.runCmd
	}
	return defaultRunCmd
}

// CreateChatCompletion invokes `agy --output-format json ...` with the prompt
// on stdin and returns the assistant response in the categorizer's shape.
//
// It runs a fast `agy login --status` preflight (cached for a bounded TTL and
// invalidated on errors/timeouts) so signed-out users fail immediately instead
// of hanging 60 seconds waiting for an interactive OAuth callback.
func (c *Client) CreateChatCompletion(ctx context.Context, request categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	binPath, err := c.resolveBinary()
	if err != nil {
		return nil, err
	}

	prompt, err := buildPrompt(request.Messages)
	if err != nil {
		return nil, err
	}

	if !c.isAuthFresh() {
		if err := c.reverifyAuth(ctx, binPath); err != nil {
			return nil, err
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	printTimeout := effectiveTimeout(ctx, c.timeout, defaultTimeout)
	args := buildArgs(request.Model, printTimeout)

	runCtx, cancel := cliutil.WithDefaultTimeout(ctx, printTimeout, defaultTimeout)
	defer cancel()

	stdout, stderr, cmdErr := c.cmdRunner()(runCtx, binPath, args, prompt)
	if cmdErr != nil {
		c.clearAuthVerified()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if runCtxErr := runCtx.Err(); runCtxErr != nil {
			// If the user logged out mid-TTL, surface the non-retryable auth error
			// immediately so RetryingChatClient does not hang across retry attempts.
			if authErr := c.reverifyAuth(ctx, binPath); authErr != nil {
				return nil, authErr
			}
			return nil, fmt.Errorf("agy CLI timed out: %w", runCtxErr)
		}
		if errors.Is(cmdErr, exec.ErrNotFound) {
			return nil, fmt.Errorf("agy CLI binary %q not found in PATH — install Google Antigravity CLI ('agy') or set AGY_CLI_BINARY", c.binary)
		}
	}

	content, err := parseCompletionOutput(stdout, stderr, cmdErr)
	if err != nil {
		c.clearAuthVerified()
		// Also re-check auth when agy's native --print-timeout fires before runCtx.
		var timeoutErr *printTimeoutError
		if ctx.Err() == nil && errors.As(err, &timeoutErr) {
			if authErr := c.reverifyAuth(ctx, binPath); authErr != nil {
				return nil, authErr
			}
		}
		return nil, err
	}

	if request.ResponseFormat != nil && request.ResponseFormat.Type == "json_object" {
		extracted, extractErr := cliutil.ExtractJSONObject(content)
		if extractErr != nil {
			c.clearAuthVerified()
			return nil, fmt.Errorf("agy CLI %w", extractErr)
		}
		content = extracted
	}

	return &categorizer.ChatCompletionResponse{
		Choices: []categorizer.Choice{
			{Message: categorizer.Message{Role: "assistant", Content: content}},
		},
	}, nil
}

// HealthCheck verifies that the Antigravity CLI is installed and signed in
// without spending any LLM tokens. It never echoes stdout (which contains the
// signed-in Google email) into logs or errors.
func (c *Client) HealthCheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	binPath, err := c.resolveBinary()
	if err != nil {
		return err
	}

	if err := c.checkAuth(ctx, binPath); err != nil {
		c.clearAuthVerified()
		return err
	}
	return nil
}

// reverifyAuth runs a generation-guarded `agy login --status` probe, clearing
// cached auth on failure and refreshing the TTL only if no concurrent
// invalidation advanced the generation while the probe was in flight.
func (c *Client) reverifyAuth(ctx context.Context, binPath string) error {
	gen := c.authGeneration()
	if err := c.checkAuth(ctx, binPath); err != nil {
		c.clearAuthVerified()
		return err
	}
	c.markAuthVerifiedIfCurrent(gen)
	return nil
}

func (c *Client) checkAuth(ctx context.Context, binPath string) error {
	runCtx, cancel := cliutil.WithDefaultTimeout(ctx, c.healthTimeout, defaultHealthTimeout)
	defer cancel()

	runCmd := c.cmdRunner()
	stdout, stderr, cmdErr := runCmd(runCtx, binPath, []string{"login", "--status"}, "")
	if cmdErr == nil {
		return nil
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if runCtxErr := runCtx.Err(); runCtxErr != nil {
		return fmt.Errorf("agy CLI health check timed out: %w", runCtxErr)
	}
	if errors.Is(cmdErr, exec.ErrNotFound) {
		return fmt.Errorf("agy CLI binary %q not found in PATH — install Google Antigravity CLI ('agy') or set AGY_CLI_BINARY", c.binary)
	}

	// Older agy versions may not support `login --status`; inspect `--version`
	// to report an explicit unsupported-auth-check error without falsely passing.
	if cliutil.IsUnsupportedSubcommandError(stdout, stderr, "login", "--status", "-status") {
		verOut, verErrOut, verErr := runCmd(runCtx, binPath, []string{"--version"}, "")
		if verErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if runCtxErr := runCtx.Err(); runCtxErr != nil {
				return fmt.Errorf("agy CLI health check timed out: %w", runCtxErr)
			}
			detail := cliutil.FirstNonEmptyTrimmed(string(verErrOut), string(verOut))
			if detail != "" {
				return fmt.Errorf("agy CLI auth check unsupported and version check failed: %s", cliutil.TruncateForError(detail, 200))
			}
			return fmt.Errorf("agy CLI auth check unsupported and version check failed: %w", verErr)
		}
		version := strings.TrimSpace(string(verOut))
		if version != "" {
			return fmt.Errorf("agy CLI (%s) does not support 'agy login --status'; authentication check unsupported — upgrade Antigravity CLI", version)
		}
		return errors.New("agy CLI does not support 'agy login --status'; authentication check unsupported — upgrade Antigravity CLI")
	}

	// Never echo stdout here because `agy login --status` may print the user's Google email.
	combinedLower := strings.ToLower(string(stderr) + "\n" + string(stdout))
	if strings.Contains(combinedLower, "not signed in") || strings.Contains(combinedLower, "not logged in") {
		return errors.New("agy CLI is not signed in — run 'agy login'")
	}

	stderrTrimmed := strings.TrimSpace(string(stderr))
	var exitErr *exec.ExitError
	if stderrTrimmed == "" && len(bytes.TrimSpace(stdout)) == 0 && errors.As(cmdErr, &exitErr) && exitErr.ExitCode() == 1 {
		return errors.New("agy CLI is not signed in — run 'agy login'")
	}
	if stderrTrimmed != "" {
		return fmt.Errorf("agy CLI auth check failed: %s", cliutil.TruncateForError(stderrTrimmed, 200))
	}
	return fmt.Errorf("agy CLI auth check failed: %w", cmdErr)
}

type cliResponse struct {
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	Response       string `json:"response"`
	Error          string `json:"error"`
	FinishedReason string `json:"finished_reason"`
}

// printTimeoutError marks agy's native --print-timeout failure distinctly from
// arbitrary model/CLI errors so CreateChatCompletion only re-probes auth on
// actual print timeouts and llmretry treats signed-in timeouts as retryable.
type printTimeoutError struct {
	msg string
}

func (e *printTimeoutError) Error() string { return e.msg }
func (e *printTimeoutError) Unwrap() error { return context.DeadlineExceeded }

func buildPrompt(messages []categorizer.Message) (string, error) {
	var systemParts []string
	var userTurns []categorizer.Message
	for _, m := range messages {
		content := strings.TrimSpace(m.Content)
		if content == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(m.Role), "system") {
			systemParts = append(systemParts, content)
			continue
		}
		userTurns = append(userTurns, categorizer.Message{
			Role:    strings.TrimSpace(m.Role),
			Content: content,
		})
	}

	var body string
	switch len(userTurns) {
	case 0:
		return "", errors.New("agy CLI request contained no prompt messages")
	case 1:
		body = userTurns[0].Content
	default:
		var b strings.Builder
		for i, m := range userTurns {
			if i > 0 {
				b.WriteString("\n\n")
			}
			role := m.Role
			if role == "" {
				role = "user"
			}
			fmt.Fprintf(&b, "%s:\n%s", role, m.Content)
		}
		body = b.String()
	}

	if len(systemParts) > 0 {
		return strings.Join(systemParts, "\n\n") + "\n\n" + body, nil
	}
	return body, nil
}

func buildArgs(model string, printTimeout time.Duration) []string {
	if printTimeout <= 0 {
		printTimeout = defaultTimeout
	}
	args := []string{
		"--output-format", "json",
		"--disable-slash-commands",
		"--sandbox",
		"--settings", hardenedSettingsJSON,
		"--print-timeout", printTimeout.String(),
	}
	if trimmed := strings.TrimSpace(model); trimmed != "" && !strings.EqualFold(trimmed, "default") {
		args = append(args, "--model", trimmed)
	}
	return args
}

func effectiveTimeout(ctx context.Context, configured, fallback time.Duration) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		// Round to milliseconds and keep >= 1ms because agy treats --print-timeout 0s as unbounded.
		remaining := time.Until(deadline).Round(time.Millisecond)
		if remaining < time.Millisecond {
			return time.Millisecond
		}
		return remaining
	}
	if configured > 0 {
		return configured
	}
	return fallback
}

func parseCompletionOutput(stdout, stderr []byte, cmdErr error) (string, error) {
	trimmedOut := bytes.TrimSpace(stdout)

	var env cliResponse
	parsed := len(trimmedOut) > 0 &&
		json.Unmarshal(trimmedOut, &env) == nil &&
		(env.ConversationID != "" || env.Status != "" || env.Response != "" || env.Error != "")

	if parsed {
		status := strings.TrimSpace(env.Status)
		errMsg := strings.TrimSpace(env.Error)
		isSuccess := strings.EqualFold(status, "SUCCESS")

		if !isSuccess || errMsg != "" || cmdErr != nil {
			detail := cliutil.FirstNonEmptyTrimmed(errMsg, string(stderr))
			if detail == "" && cmdErr != nil {
				detail = cmdErr.Error()
			}
			if isNativePrintTimeout(env.FinishedReason, errMsg) {
				msg := fmt.Sprintf("agy CLI error (status %s)", status)
				if detail != "" {
					msg = fmt.Sprintf("agy CLI error (status %s): %s", status, cliutil.TruncateForError(detail, 200))
				}
				return "", &printTimeoutError{msg: msg}
			}
			if !isSuccess && status != "" {
				if detail != "" {
					return "", fmt.Errorf("agy CLI error (status %s): %s", status, cliutil.TruncateForError(detail, 200))
				}
				return "", fmt.Errorf("agy CLI error (status %s)", status)
			}
			if detail != "" {
				return "", fmt.Errorf("agy CLI error: %s", cliutil.TruncateForError(detail, 200))
			}
			return "", errors.New("agy CLI response did not report SUCCESS status")
		}

		content := strings.TrimSpace(env.Response)
		if content == "" {
			return "", errors.New("agy CLI response contained no text content")
		}
		return content, nil
	}

	if cmdErr != nil {
		detail := cliutil.FirstNonEmptyTrimmed(string(stderr), string(trimmedOut))
		if detail != "" {
			return "", fmt.Errorf("agy CLI failed: %s: %w", cliutil.TruncateForError(detail, 200), cmdErr)
		}
		return "", fmt.Errorf("agy CLI failed: %w", cmdErr)
	}

	if len(trimmedOut) == 0 {
		return "", errors.New("agy CLI returned empty output")
	}
	return "", fmt.Errorf("failed to parse agy CLI JSON response: %s", cliutil.TruncateForError(string(trimmedOut), 200))
}

func isNativePrintTimeout(finishedReason, errMsg string) bool {
	if strings.EqualFold(strings.TrimSpace(finishedReason), "print_timeout") {
		return true
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(errMsg)), "print timeout")
}

func defaultRunCmd(ctx context.Context, binary string, args []string, stdin string) ([]byte, []byte, error) {
	// Run inside an isolated empty temp directory so workspace files and
	// project-local .agents/hooks.json cannot be loaded by agy.
	return cliutil.RunCommand(ctx, binary, args, stdin, cliutil.RunOptions{
		StripEnv:           strippedEnvKeys,
		IsolatedDirPattern: "itemize-agy-*",
	})
}
