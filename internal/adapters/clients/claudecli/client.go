// Package claudecli contains the local Claude Code CLI subprocess adapter
// implementing categorizer.ChatClient and a zero-token HealthCheck.
//
// It invokes the user's locally installed `claude` binary in non-interactive
// print mode (`claude -p --output-format json`) with built-in tools disabled
// (`--tools ""`), settings-file hooks disabled (`--settings {"disableAllHooks":true}`),
// project MCP servers ignored (`--strict-mcp-config`), and session persistence
// disabled (`--no-session-persistence`), passing the user prompt on stdin so
// large batches avoid OS argument limits and process-list exposure.
package claudecli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

const (
	// DefaultBinary is the default executable name searched on PATH.
	DefaultBinary = "claude"

	defaultTimeout       = 2 * time.Minute
	defaultHealthTimeout = 15 * time.Second
	defaultWaitDelay     = 5 * time.Second
	minWaitDelay         = 100 * time.Millisecond
	disableHooksSettings = `{"disableAllHooks":true}`
)

// Client invokes a local Claude CLI binary to fulfill categorizer.ChatClient.
type Client struct {
	binary        string
	timeout       time.Duration
	healthTimeout time.Duration
	lookPath      func(string) (string, error)
	runCmd        func(ctx context.Context, binary string, args []string, stdin string) (stdout, stderr []byte, err error)
	now           func() time.Time
}

// NewClient creates a Claude CLI client targeting binary (defaults to "claude" when empty).
func NewClient(binary string) *Client {
	bin := strings.TrimSpace(binary)
	if bin == "" {
		bin = DefaultBinary
	}
	return &Client{
		binary:        bin,
		timeout:       defaultTimeout,
		healthTimeout: defaultHealthTimeout,
		lookPath:      exec.LookPath,
		runCmd:        defaultRunCmd,
		now:           time.Now,
	}
}

// Binary returns the configured Claude CLI binary name or path.
func (c *Client) Binary() string {
	if c == nil {
		return ""
	}
	return c.binary
}

// Endpoint returns "" because claudecli invokes a local binary rather than an HTTP endpoint.
func (c *Client) Endpoint() string {
	return ""
}

// CheckInstalled verifies that the configured claude CLI binary is resolvable
// without spawning a subprocess or making network calls.
func (c *Client) CheckInstalled() error {
	_, err := c.resolveBinary()
	return err
}

// CheckOffline verifies that the configured claude CLI binary is installed
// locally without spawning a subprocess or making network calls.
func (c *Client) CheckOffline() (string, error) {
	if err := c.CheckInstalled(); err != nil {
		return "", err
	}
	return "CLI found (offline)", nil
}

func (c *Client) resolveBinary() (string, error) {
	if c == nil {
		return "", errors.New("claude CLI client is nil")
	}
	bin := strings.TrimSpace(c.binary)
	if bin == "" {
		bin = DefaultBinary
	}
	lookPath := c.lookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	resolved, err := lookPath(bin)
	if err != nil {
		return "", fmt.Errorf("claude CLI binary %q not found in PATH — install Claude Code or set CLAUDE_CLI_BINARY", bin)
	}
	return resolved, nil
}

// CreateChatCompletion invokes `claude -p --output-format json` and returns the
// assistant response in the categorizer's ChatCompletionResponse shape.
func (c *Client) CreateChatCompletion(ctx context.Context, request categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	binPath, err := c.resolveBinary()
	if err != nil {
		return nil, err
	}

	args, prompt, err := buildInvocation(request)
	if err != nil {
		return nil, err
	}

	runCtx, cancel := withDefaultTimeout(ctx, c.timeout, defaultTimeout)
	defer cancel()

	runCmd := c.runCmd
	if runCmd == nil {
		runCmd = defaultRunCmd
	}

	stdout, stderr, cmdErr := runCmd(runCtx, binPath, args, prompt)
	if cmdErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if runCtxErr := runCtx.Err(); runCtxErr != nil {
			return nil, fmt.Errorf("claude CLI timed out: %w", runCtxErr)
		}
		if errors.Is(cmdErr, exec.ErrNotFound) {
			return nil, fmt.Errorf("claude CLI binary %q not found in PATH — install Claude Code or set CLAUDE_CLI_BINARY", c.binary)
		}
	}

	content, err := parseCompletionOutput(stdout, stderr, cmdErr)
	if err != nil {
		return nil, err
	}

	if request.ResponseFormat != nil && request.ResponseFormat.Type == "json_object" {
		extracted, extractErr := extractJSONObject(content)
		if extractErr != nil {
			return nil, extractErr
		}
		content = extracted
	}

	return &categorizer.ChatCompletionResponse{
		Choices: []categorizer.Choice{
			{Message: categorizer.Message{Role: "assistant", Content: content}},
		},
	}, nil
}

// HealthCheck verifies that the Claude CLI is installed and signed in without
// spending any LLM tokens.
func (c *Client) HealthCheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	binPath, err := c.resolveBinary()
	if err != nil {
		return err
	}

	runCtx, cancel := withDefaultTimeout(ctx, c.healthTimeout, defaultHealthTimeout)
	defer cancel()

	runCmd := c.runCmd
	if runCmd == nil {
		runCmd = defaultRunCmd
	}

	stdout, stderr, cmdErr := runCmd(runCtx, binPath, []string{"auth", "status", "--json"}, "")
	if cmdErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if runCtxErr := runCtx.Err(); runCtxErr != nil {
			return fmt.Errorf("claude CLI health check timed out: %w", runCtxErr)
		}
	}

	var status authStatusResponse
	if trimmed := bytes.TrimSpace(stdout); len(trimmed) > 0 && json.Unmarshal(trimmed, &status) == nil && status.LoggedIn != nil {
		if !*status.LoggedIn {
			return errors.New("claude CLI is not signed in — run 'claude auth login'")
		}
		if cmdErr != nil {
			detail := firstNonEmptyTrimmed(string(stderr), cmdErr.Error())
			return fmt.Errorf("claude CLI auth check exited with error: %s", detail)
		}
		if expStr := strings.TrimSpace(status.LoginExpiresAt); expStr != "" {
			nowFn := c.now
			if nowFn == nil {
				nowFn = time.Now
			}
			if exp, parseErr := time.Parse(time.RFC3339, expStr); parseErr == nil && !exp.After(nowFn()) {
				return errors.New("claude CLI login expired — run 'claude auth login'")
			}
		}
		return nil
	}

	// Older Claude CLI versions may not support `auth status`; inspect `--version`
	// only to include the installed version in an explicit unsupported-auth-check error
	// rather than falsely reporting authentication success.
	if cmdErr != nil && isUnsupportedSubcommandError(stdout, stderr) {
		verOut, verErrOut, verErr := runCmd(runCtx, binPath, []string{"--version"}, "")
		if verErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if runCtxErr := runCtx.Err(); runCtxErr != nil {
				return fmt.Errorf("claude CLI health check timed out: %w", runCtxErr)
			}
			detail := firstNonEmptyTrimmed(string(verErrOut), string(verOut))
			if detail != "" {
				return fmt.Errorf("claude CLI auth check unsupported and version check failed: %s", detail)
			}
			return fmt.Errorf("claude CLI auth check unsupported and version check failed: %w", verErr)
		}
		version := strings.TrimSpace(string(verOut))
		if version != "" {
			return fmt.Errorf("claude CLI (%s) does not support 'claude auth status --json'; authentication check unsupported — upgrade Claude Code CLI", version)
		}
		return errors.New("claude CLI does not support 'claude auth status --json'; authentication check unsupported — upgrade Claude Code CLI")
	}

	if cmdErr != nil {
		detail := firstNonEmptyTrimmed(string(stderr), string(stdout))
		if detail != "" {
			return fmt.Errorf("claude CLI auth check failed: %s", detail)
		}
		return fmt.Errorf("claude CLI auth check failed: %w", cmdErr)
	}

	return errors.New("unexpected output from 'claude auth status --json'")
}

type cliResponse struct {
	Type           string `json:"type"`
	Subtype        string `json:"subtype"`
	IsError        bool   `json:"is_error"`
	Result         string `json:"result"`
	APIErrorStatus *int   `json:"api_error_status"`
}

type authStatusResponse struct {
	LoggedIn       *bool  `json:"loggedIn"`
	AuthMethod     string `json:"authMethod"`
	LoginExpiresAt string `json:"loginExpiresAt"`
}

func buildInvocation(req categorizer.ChatCompletionRequest) ([]string, string, error) {
	var systemParts []string
	var userTurns []categorizer.Message
	for _, m := range req.Messages {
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

	var prompt string
	switch len(userTurns) {
	case 0:
		return nil, "", errors.New("claude CLI request contained no prompt messages")
	case 1:
		prompt = userTurns[0].Content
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
		prompt = b.String()
	}

	args := []string{
		"-p",
		"--output-format", "json",
		"--no-session-persistence",
		"--tools", "",
		"--disable-slash-commands",
		"--strict-mcp-config",
		"--setting-sources", "user",
		"--settings", disableHooksSettings,
	}
	if model := strings.TrimSpace(req.Model); model != "" && !strings.EqualFold(model, "default") {
		args = append(args, "--model", model)
	}
	if len(systemParts) > 0 {
		args = append(args, "--system-prompt", strings.Join(systemParts, "\n\n"))
	}

	return args, prompt, nil
}

func parseCompletionOutput(stdout, stderr []byte, cmdErr error) (string, error) {
	trimmedOut := bytes.TrimSpace(stdout)

	var env cliResponse
	parsed := len(trimmedOut) > 0 && json.Unmarshal(trimmedOut, &env) == nil && (env.Type != "" || env.IsError || env.Result != "" || env.APIErrorStatus != nil)

	if parsed && (env.IsError || cmdErr != nil) {
		msg := firstNonEmptyTrimmed(env.Result, string(stderr))
		if msg == "" && cmdErr != nil {
			msg = cmdErr.Error()
		}
		if msg == "" {
			msg = "unknown error"
		}
		if env.APIErrorStatus != nil && *env.APIErrorStatus > 0 {
			return "", &llmerr.APIError{
				Provider:   "claude-cli",
				StatusCode: *env.APIErrorStatus,
				Message:    msg,
			}
		}
		return "", fmt.Errorf("claude CLI error: %s", msg)
	}

	if cmdErr != nil {
		detail := firstNonEmptyTrimmed(string(stderr), string(trimmedOut))
		if detail != "" {
			return "", fmt.Errorf("claude CLI failed: %s: %w", detail, cmdErr)
		}
		return "", fmt.Errorf("claude CLI failed: %w", cmdErr)
	}

	if !parsed {
		if len(trimmedOut) == 0 {
			return "", errors.New("claude CLI returned empty output")
		}
		return "", fmt.Errorf("failed to parse claude CLI JSON response: %s", truncateForError(string(trimmedOut), 200))
	}

	content := strings.TrimSpace(env.Result)
	if content == "" {
		return "", errors.New("claude CLI response contained no text content")
	}
	return content, nil
}

// extractJSONObject normalizes a model reply into a standalone JSON object,
// handling raw JSON, markdown code fences (```json ... ```), and brief prose
// around a JSON object.
func extractJSONObject(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("claude CLI response did not contain a valid JSON object")
	}

	if strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		return trimmed, nil
	}

	// Unwrap markdown code fences if present.
	if stripped, ok := stripMarkdownCodeFence(trimmed); ok {
		if strings.HasPrefix(stripped, "{") && json.Valid([]byte(stripped)) {
			return stripped, nil
		}
		trimmed = stripped
	}

	// Scan for the first balanced JSON object while respecting string literals and escapes.
	for start := 0; start < len(trimmed); start++ {
		if trimmed[start] != '{' {
			continue
		}
		end, ok := findMatchingBrace(trimmed, start)
		if !ok {
			continue
		}
		candidate := trimmed[start : end+1]
		if json.Valid([]byte(candidate)) {
			return candidate, nil
		}
	}

	return "", errors.New("claude CLI response did not contain a valid JSON object")
}

func stripMarkdownCodeFence(s string) (string, bool) {
	start := strings.Index(s, "```")
	if start < 0 {
		return "", false
	}
	rest := s[start+3:]
	nl := strings.IndexByte(rest, '\n')
	if nl < 0 {
		return "", false
	}
	body := rest[nl+1:]
	end := strings.LastIndex(body, "```")
	if end < 0 {
		return "", false
	}
	return strings.TrimSpace(body[:end]), true
}

func findMatchingBrace(s string, start int) (int, bool) {
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		ch := s[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i, true
			}
		}
	}
	return -1, false
}

func isUnsupportedSubcommandError(stdout, stderr []byte) bool {
	combined := strings.ToLower(string(stderr) + "\n" + string(stdout))
	return strings.Contains(combined, "unknown command") ||
		strings.Contains(combined, "unknown option") ||
		strings.Contains(combined, "unrecognized") ||
		strings.Contains(combined, "invalid option")
}

func withDefaultTimeout(ctx context.Context, configured, fallback time.Duration) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	d := configured
	if d <= 0 {
		d = fallback
	}
	return context.WithTimeout(ctx, d)
}

func computeWaitDelay(ctx context.Context) time.Duration {
	delay := defaultWaitDelay
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining > 0 && remaining/2 < delay {
			delay = remaining / 2
		}
		if delay < minWaitDelay {
			delay = minWaitDelay
		}
	}
	return delay
}

func defaultRunCmd(ctx context.Context, binary string, args []string, stdin string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.WaitDelay = computeWaitDelay(ctx)
	// Strip ANTHROPIC_API_KEY so an unrelated shell API key cannot override the
	// user's Claude CLI sign-in/subscription billing when CATEGORIZER_PROVIDER=claude-cli.
	cmd.Env = filterEnvWithout(os.Environ(), "ANTHROPIC_API_KEY")
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func filterEnvWithout(environ []string, excludedKeys ...string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, _, hasEq := strings.Cut(entry, "=")
		if !hasEq {
			out = append(out, entry)
			continue
		}
		excluded := false
		for _, drop := range excludedKeys {
			if strings.EqualFold(key, drop) {
				excluded = true
				break
			}
		}
		if !excluded {
			out = append(out, entry)
		}
	}
	return out
}

func firstNonEmptyTrimmed(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func truncateForError(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
