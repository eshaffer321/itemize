// Package cliutil provides shared subprocess, binary resolution, environment,
// timeout, and JSON response normalization helpers reused across local CLI LLM
// adapters (claudecli and agycli), with ExtractJSONObject also shared by
// anthropic for non-prefilled JSON responses.
package cliutil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

const (
	// DefaultWaitDelay bounds how long exec.CommandContext waits for inherited
	// stdout/stderr pipes to close after canceling a subprocess.
	DefaultWaitDelay = 5 * time.Second
	// MinWaitDelay is the lower bound applied when a context deadline is near.
	MinWaitDelay = 100 * time.Millisecond
	// OfflineFoundDetail is the uniform offline doctor detail returned when a
	// local CLI executable is resolved on PATH.
	OfflineFoundDetail = "CLI found (offline)"

	minRecoveryScanSteps = 64 * 1024
	recoveryScanFactor   = 4
)

// Runner executes a local CLI binary and returns its stdout, stderr, and error.
type Runner func(ctx context.Context, binary string, args []string, stdin string) (stdout, stderr []byte, err error)

// ErrNoJSONObject indicates that a CLI reply did not contain a valid JSON object.
var ErrNoJSONObject = errors.New("response did not contain a valid JSON object")

// ErrNoPromptMessages indicates that a chat request had no non-system user/assistant turns.
var ErrNoPromptMessages = errors.New("request contained no prompt messages")

// FoldMessages separates system instructions from non-system turns and folds
// multiple non-system turns into a single prompt body. Blank messages are
// skipped; empty non-system roles default to "user". Returns ErrNoPromptMessages
// when no non-system turns remain.
func FoldMessages(messages []categorizer.Message) (systemPrompt, userBody string, err error) {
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

	switch len(userTurns) {
	case 0:
		return "", "", ErrNoPromptMessages
	case 1:
		userBody = userTurns[0].Content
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
		userBody = b.String()
	}

	return strings.Join(systemParts, "\n\n"), userBody, nil
}

// RunOptions configures subprocess execution in RunCommand.
type RunOptions struct {
	// StripEnv names environment variables excluded case-insensitively from cmd.Env.
	StripEnv []string
	// IsolatedDirPattern, when non-empty, runs the subprocess inside a fresh
	// empty os.MkdirTemp("", IsolatedDirPattern) directory removed on return.
	IsolatedDirPattern string
}

// RunCommand executes binary with args and optional stdin under ctx, applying
// bounded WaitDelay, filtered environment variables, and optional isolated
// temporary working directory cleanup.
func RunCommand(ctx context.Context, binary string, args []string, stdin string, opts RunOptions) (stdoutBytes, stderrBytes []byte, err error) {
	var workDir string
	if opts.IsolatedDirPattern != "" {
		workDir, err = os.MkdirTemp("", opts.IsolatedDirPattern)
		if err != nil {
			return nil, nil, fmt.Errorf("create isolated working directory: %w", err)
		}
		defer func() {
			if removeErr := os.RemoveAll(workDir); removeErr != nil && err == nil {
				err = fmt.Errorf("clean up isolated working directory: %w", removeErr)
			}
		}()
	}

	cmd := exec.CommandContext(ctx, binary, args...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.WaitDelay = ComputeWaitDelay(ctx)
	if len(opts.StripEnv) > 0 {
		cmd.Env = FilterEnvWithout(os.Environ(), opts.StripEnv...)
	}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// BinaryNotFoundError formats a consistent actionable error when a local CLI
// executable cannot be found in PATH.
func BinaryNotFoundError(label, binary, installHint string) error {
	return fmt.Errorf("%s binary %q not found in PATH — %s", label, binary, installHint)
}

// ResolveBinary resolves binary (falling back to defaultBinary when blank) via
// lookPath (defaulting to exec.LookPath). When abs is true, relative lookup
// paths are canonicalized against the caller's cwd so they remain valid if the
// subprocess later switches cmd.Dir.
func ResolveBinary(binary, defaultBinary string, lookPath func(string) (string, error), abs bool, label, installHint string) (string, error) {
	bin := strings.TrimSpace(binary)
	if bin == "" {
		bin = defaultBinary
	}
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	resolved, err := lookPath(bin)
	if err != nil {
		return "", BinaryNotFoundError(label, bin, installHint)
	}
	if abs && !filepath.IsAbs(resolved) {
		absPath, absErr := filepath.Abs(resolved)
		if absErr != nil {
			return "", fmt.Errorf("resolve %s binary %q: %w", label, bin, absErr)
		}
		resolved = absPath
	}
	return resolved, nil
}

// UnsupportedAuthCheckError probes `<binary> --version` when an auth-status
// subcommand is unrecognized and returns an explicit upgrade error rather than
// falsely reporting authentication success.
func UnsupportedAuthCheckError(
	ctx, runCtx context.Context,
	runCmd Runner,
	binPath, label, authSubcommand, upgradeTarget string,
) error {
	verOut, verErrOut, verErr := runCmd(runCtx, binPath, []string{"--version"}, "")
	if verErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if runCtxErr := runCtx.Err(); runCtxErr != nil {
			return fmt.Errorf("%s health check timed out: %w", label, runCtxErr)
		}
		detail := FirstNonEmptyTrimmed(string(verErrOut), string(verOut))
		if detail != "" {
			return fmt.Errorf("%s auth check unsupported and version check failed: %s", label, TruncateForError(detail, 200))
		}
		return fmt.Errorf("%s auth check unsupported and version check failed: %w", label, verErr)
	}
	version := strings.TrimSpace(string(verOut))
	if version != "" {
		return fmt.Errorf("%s (%s) does not support '%s'; authentication check unsupported — upgrade %s", label, version, authSubcommand, upgradeTarget)
	}
	return fmt.Errorf("%s does not support '%s'; authentication check unsupported — upgrade %s", label, authSubcommand, upgradeTarget)
}

// ExtractJSONObject normalizes a model reply into a standalone JSON object,
// handling raw JSON, markdown code fences (```json ... ```), and brief prose
// surrounding a JSON object. Complete non-object JSON values (such as a root
// JSON array, raw or inside a markdown fence) are rejected rather than scanning
// inside them for nested objects.
func ExtractJSONObject(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ErrNoJSONObject
	}

	if json.Valid([]byte(trimmed)) {
		if strings.HasPrefix(trimmed, "{") {
			return trimmed, nil
		}
		return "", ErrNoJSONObject
	}

	fences := extractMarkdownCodeFences(trimmed)
	sawNonObjectJSONFence := false
	for _, body := range fences {
		if json.Valid([]byte(body)) {
			if strings.HasPrefix(body, "{") {
				return body, nil
			}
			sawNonObjectJSONFence = true
			continue
		}
		if candidate, found := findFirstJSONObject(body); found {
			return candidate, nil
		}
	}
	if sawNonObjectJSONFence {
		return "", ErrNoJSONObject
	}

	if candidate, found := findFirstJSONObject(stripMarkdownCodeFences(trimmed)); found {
		return candidate, nil
	}

	return "", ErrNoJSONObject
}

type braceSpan struct {
	start int
	end   int
}

// findFirstJSONObject locates the first valid balanced JSON object in s.
// It first performs a bounded candidate scan (starting only at '{' followed by
// optional whitespace and '"' or '}') so a stray '{' and quote on the same line
// cannot mask a valid JSON object later on that line. If pathological repeated
// prefixes exhaust the linear step budget, it falls back to a single-pass O(N)
// stack scan.
func findFirstJSONObject(s string) (string, bool) {
	trimmed := strings.TrimSpace(s)
	if json.Valid([]byte(trimmed)) {
		if strings.HasPrefix(trimmed, "{") {
			return trimmed, true
		}
		return "", false
	}
	if strings.IndexByte(trimmed, '}') < 0 {
		return "", false
	}

	budget := max(len(trimmed)*recoveryScanFactor, minRecoveryScanSteps)
	for start := 0; start < len(trimmed) && budget > 0; start++ {
		if trimmed[start] != '{' || !isLikelyJSONObjectStart(trimmed, start) {
			continue
		}
		end, ok := findMatchingBraceBounded(trimmed, start, &budget)
		if !ok {
			continue
		}
		candidate := trimmed[start : end+1]
		if json.Valid([]byte(candidate)) {
			return candidate, true
		}
	}

	if budget <= 0 {
		if candidate, found := findFirstJSONObjectStack(trimmed); found {
			return candidate, true
		}
		return findFirstJSONObjectReverseBounded(trimmed, max(len(trimmed)*recoveryScanFactor, minRecoveryScanSteps))
	}
	return "", false
}

// findFirstJSONObjectReverseBounded scans likely JSON object starts right-to-left
// within a linear step budget, preserving candidate-local quote state when
// repeated unclosed prefixes exhaust the forward budget and a same-line stray
// quote prevents stack recovery. It returns the earliest valid object found
// before the reverse budget expires.
func findFirstJSONObjectReverseBounded(trimmed string, budget int) (string, bool) {
	best := ""
	for start := len(trimmed) - 1; start >= 0 && budget > 0; start-- {
		if trimmed[start] != '{' || !isLikelyJSONObjectStart(trimmed, start) {
			continue
		}
		end, ok := findMatchingBraceBounded(trimmed, start, &budget)
		if !ok {
			continue
		}
		candidate := trimmed[start : end+1]
		if json.Valid([]byte(candidate)) {
			best = candidate
		}
	}
	return best, best != ""
}

func isLikelyJSONObjectStart(s string, braceIdx int) bool {
	for i := braceIdx + 1; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\n', '\r':
			continue
		case '"', '}':
			return true
		default:
			return false
		}
	}
	return false
}

func findMatchingBraceBounded(s string, start int, budget *int) (int, bool) {
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		if *budget <= 0 {
			return -1, false
		}
		*budget--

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

func findFirstJSONObjectStack(trimmed string) (string, bool) {
	var stack []int
	var spans []braceSpan
	inString := false
	escaped := false

	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if inString {
			if ch == '\n' || ch == '\r' {
				inString = false
				escaped = false
				continue
			}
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
			if len(stack) > 0 {
				inString = true
			}
		case '{':
			stack = append(stack, i)
		case '}':
			if len(stack) == 0 {
				continue
			}
			start := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			spans = append(spans, braceSpan{start: start, end: i})
		}
	}

	// Prefer earliest start and outermost span so {"a":{"b":1}} returns the full object.
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end > spans[j].end
	})

	for _, sp := range spans {
		candidate := trimmed[sp.start : sp.end+1]
		if json.Valid([]byte(candidate)) {
			return candidate, true
		}
	}
	return "", false
}

func extractMarkdownCodeFences(s string) []string {
	var blocks []string
	rest := s
	for {
		openIdx := strings.Index(rest, "```")
		if openIdx < 0 {
			break
		}
		afterOpen := rest[openIdx+3:]
		nl := strings.IndexByte(afterOpen, '\n')
		if nl < 0 {
			break
		}
		bodyStart := afterOpen[nl+1:]
		closeIdx := strings.Index(bodyStart, "```")
		if closeIdx < 0 {
			break
		}
		blocks = append(blocks, strings.TrimSpace(bodyStart[:closeIdx]))
		rest = bodyStart[closeIdx+3:]
	}
	return blocks
}

func stripMarkdownCodeFences(s string) string {
	var b strings.Builder
	rest := s
	for {
		openIdx := strings.Index(rest, "```")
		if openIdx < 0 {
			b.WriteString(rest)
			break
		}
		afterOpen := rest[openIdx+3:]
		nl := strings.IndexByte(afterOpen, '\n')
		if nl < 0 {
			b.WriteString(rest)
			break
		}
		bodyStart := afterOpen[nl+1:]
		closeIdx := strings.Index(bodyStart, "```")
		if closeIdx < 0 {
			b.WriteString(rest)
			break
		}
		b.WriteString(rest[:openIdx])
		b.WriteByte('\n')
		rest = bodyStart[closeIdx+3:]
	}
	return b.String()
}

var unsupportedDiagnosticPhrases = []string{
	"unknown command",
	"unknown option",
	"unknown flag",
	"flag provided but not defined",
	"unrecognized command",
	"unrecognized option",
	"unrecognized flag",
	"unrecognized argument",
	"invalid option",
	"invalid flag",
}

// IsUnsupportedSubcommandError reports whether any line of stderr or stdout
// reports an unrecognized subcommand, option, or flag (used when older CLI
// versions lack a zero-token auth-status subcommand). When expectedTokens are
// supplied, at least one token must appear on the SAME diagnostic line at
// exact token boundaries (so "--status" does not match "--status-format" and
// stdout text cannot satisfy an unrelated stderr diagnostic).
func IsUnsupportedSubcommandError(stdout, stderr []byte, expectedTokens ...string) bool {
	for _, stream := range [][]byte{stderr, stdout} {
		for _, line := range strings.Split(string(stream), "\n") {
			lower := strings.ToLower(line)
			if !containsAnyPhrase(lower, unsupportedDiagnosticPhrases) {
				continue
			}
			if len(expectedTokens) == 0 {
				return true
			}
			for _, token := range expectedTokens {
				if t := strings.ToLower(strings.TrimSpace(token)); t != "" && containsExactToken(lower, t) {
					return true
				}
			}
		}
	}
	return false
}

func containsAnyPhrase(s string, phrases []string) bool {
	for _, p := range phrases {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

func containsExactToken(s, token string) bool {
	offset := 0
	for {
		idx := strings.Index(s[offset:], token)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		end := pos + len(token)
		leftOK := pos == 0 || !isTokenChar(s[pos-1])
		rightOK := end == len(s) || !isTokenChar(s[end])
		if leftOK && rightOK {
			return true
		}
		offset = pos + 1
	}
}

func isTokenChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-' || b == '_'
}

// WithDefaultTimeout attaches a timeout derived from configured (or fallback
// when configured <= 0) only when ctx does not already carry a deadline.
func WithDefaultTimeout(ctx context.Context, configured, fallback time.Duration) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	d := configured
	if d <= 0 {
		d = fallback
	}
	return context.WithTimeout(ctx, d)
}

// ComputeWaitDelay returns a bounded exec.Cmd.WaitDelay derived from ctx's
// remaining deadline so subprocess cancellation cannot block indefinitely on
// inherited child pipes.
func ComputeWaitDelay(ctx context.Context) time.Duration {
	delay := DefaultWaitDelay
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return MinWaitDelay
		}
		if remaining/2 < delay {
			delay = remaining / 2
		}
		if delay < MinWaitDelay {
			delay = MinWaitDelay
		}
	}
	return delay
}

// FilterEnvWithout returns a copy of environ excluding any entries whose
// variable name matches excludedKeys case-insensitively.
func FilterEnvWithout(environ []string, excludedKeys ...string) []string {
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

// FirstNonEmptyTrimmed returns the first string in values that is non-empty
// after trimming whitespace.
func FirstNonEmptyTrimmed(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// TruncateForError trims s and truncates it to at most maxLen runes, appending
// "..." when truncated.
func TruncateForError(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if maxLen <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "..."
}
