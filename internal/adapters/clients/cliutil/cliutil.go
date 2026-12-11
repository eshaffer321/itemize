// Package cliutil provides shared subprocess, environment, timeout, and JSON
// response normalization helpers reused across local CLI LLM adapters
// (claudecli and agycli).
package cliutil

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	// DefaultWaitDelay bounds how long exec.CommandContext waits for inherited
	// stdout/stderr pipes to close after canceling a subprocess.
	DefaultWaitDelay = 5 * time.Second
	// MinWaitDelay is the lower bound applied when a context deadline is near.
	MinWaitDelay = 100 * time.Millisecond
)

// ErrNoJSONObject indicates that a CLI reply did not contain a valid JSON object.
var ErrNoJSONObject = errors.New("response did not contain a valid JSON object")

// ExtractJSONObject normalizes a model reply into a standalone JSON object,
// handling raw JSON, markdown code fences (```json ... ```), and brief prose
// surrounding a JSON object. Complete non-object JSON values (such as a root
// JSON array) are rejected rather than scanning inside them for nested objects.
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

	if stripped, ok := stripMarkdownCodeFence(trimmed); ok {
		if json.Valid([]byte(stripped)) {
			if strings.HasPrefix(stripped, "{") {
				return stripped, nil
			}
			return "", ErrNoJSONObject
		}
		if candidate, found := findFirstJSONObject(stripped); found {
			return candidate, nil
		}
	}

	if candidate, found := findFirstJSONObject(trimmed); found {
		return candidate, nil
	}

	return "", ErrNoJSONObject
}

func findFirstJSONObject(s string) (string, bool) {
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		return trimmed, true
	}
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
			return candidate, true
		}
	}
	return "", false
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

// IsUnsupportedSubcommandError reports whether CLI output indicates an
// unrecognized subcommand, option, or flag (used when older CLI versions lack
// a zero-token auth-status subcommand). When expectedTokens are supplied, at
// least one token must also appear in the output so unrelated diagnostics do
// not trigger the version-check fallback.
func IsUnsupportedSubcommandError(stdout, stderr []byte, expectedTokens ...string) bool {
	combined := strings.ToLower(string(stderr) + "\n" + string(stdout))
	matchedDiagnostic := strings.Contains(combined, "unknown command") ||
		strings.Contains(combined, "unknown option") ||
		strings.Contains(combined, "unknown flag") ||
		strings.Contains(combined, "flag provided but not defined") ||
		strings.Contains(combined, "unrecognized command") ||
		strings.Contains(combined, "unrecognized option") ||
		strings.Contains(combined, "unrecognized flag") ||
		strings.Contains(combined, "unrecognized argument") ||
		strings.Contains(combined, "invalid option") ||
		strings.Contains(combined, "invalid flag")
	if !matchedDiagnostic {
		return false
	}
	if len(expectedTokens) == 0 {
		return true
	}
	for _, token := range expectedTokens {
		if t := strings.ToLower(strings.TrimSpace(token)); t != "" && strings.Contains(combined, t) {
			return true
		}
	}
	return false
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
