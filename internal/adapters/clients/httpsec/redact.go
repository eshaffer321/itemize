package httpsec

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var (
	// Single-value sensitive headers stop at line breaks, semicolons, or commas.
	diagHeaderSecretPattern = regexp.MustCompile(`(?i)\b(authorization|x-api-key|x-csrf-?token)\s*:\s*[^\r\n;,]+`)
	// Cookie headers are semicolon-delimited lists; redact through end-of-line so
	// unnamed/bot-defense cookies (e.g. _px3, cf_clearance) never leak.
	diagCookieHeaderPattern = regexp.MustCompile(`(?i)\b((?:set-)?cookie)\s*:\s*[^\r\n]+`)
	diagBearerPattern       = regexp.MustCompile(`(?i)\b(bearer)\s+\S+`)
	// Match greedily through the last '@' within the URL authority without
	// crossing '/', '?', '#', or whitespace so passwords containing '@' are
	// fully redacted while credential-free URLs stay intact.
	diagURLUserinfoPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s?#]+)@`)
	// JSON string fields whose keys name credentials or cookies.
	diagJSONSecretPattern = regexp.MustCompile(`(?i)("[\w\-]*(?:session|auth|token|cookie|csrf|secret|password|api[-_]?key|code[-_]?verifier|ubid|at-main|x-main|thd_customer)[\w\-]*"\s*:\s*)"((?:\\.|[^"\\])*)"`)
	// Unquoted or quoted key=value assignments for secrets, cookies, and tokens.
	diagKVSecretPattern    = regexp.MustCompile(`(?i)\b([\w\-]*(?:session|auth|token|cookie|csrf|secret|password|api[-_]?key|code[-_]?verifier|ubid|at-main|x-main|thd_customer)[\w\-]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^;\s"'&,)]+))`)
	diagProviderKeyPattern = regexp.MustCompile(`\b(?:sk-(?:proj-|ant-|or-v1-)?[A-Za-z0-9_\-]{8,}|AIza[A-Za-z0-9_\-]{16,}|gh[po]_[A-Za-z0-9]{16,})\b`)
	diagJWTPattern         = regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{6,}\.[A-Za-z0-9_\-]{6,}(?:\.[A-Za-z0-9_\-]+)?\b`)
	// Require a path-start left boundary so URL paths like https://host/home/v1
	// are never rewritten as home directories. Spaced-username variants require a
	// trailing path separator and exclude '·' so multi-word usernames like
	// "/Users/Alice Smith/db.sqlite" are fully scrubbed without consuming prose.
	diagUnixHomeSpacedPattern    = regexp.MustCompile(`(^|[\s"'` + "`" + `(\[{=:,;])/(?:Users|home)/[^/\s"'` + "`" + `,;:\)\]}·]+(?: [^\s/"'` + "`" + `,;:\)\]}·]+){1,3}/`)
	diagUnixHomePattern          = regexp.MustCompile(`(^|[\s"'` + "`" + `(\[{=:,;])/(?:Users|home)/[^/\s"'` + "`" + `,;:\)\]}]+`)
	diagWindowsHomeSpacedPattern = regexp.MustCompile(`(?i)(^|[\s"'` + "`" + `(\[{=:,;])[A-Z]:(?:\\\\|\\|/)Users(?:\\\\|\\|/)[^\\/\s"'` + "`" + `,;:\)\]}·]+(?: [^\\/\s"'` + "`" + `,;:\)\]}·]+){1,3}(\\\\|\\|/)`)
	diagWindowsHomePattern       = regexp.MustCompile(`(?i)(^|[\s"'` + "`" + `(\[{=:,;])[A-Z]:(?:\\\\|\\|/)Users(?:\\\\|\\|/)[^\\/\s"'` + "`" + `,;:\)\]}]+`)
	// Matches tilde-rooted paths through the end of the path token so callers
	// such as Sentry telemetry can replace the entire path (including filename).
	diagTildePathPattern = regexp.MustCompile(`(^|[\s"'` + "`" + `(\[{=:,;])~(?:\\\\|\\|/)[^\s"'` + "`" + `,;:\)\]}]+`)
)

// HasControlChars reports whether s contains any Unicode control character.
func HasControlChars(s string) bool {
	return strings.ContainsFunc(s, unicode.IsControl)
}

// FormatTerminalSafe quotes s when it contains Unicode control characters so
// untrusted identifiers (such as remote model names) cannot inject terminal
// escape sequences or spoof multi-line output.
func FormatTerminalSafe(s string) string {
	if HasControlChars(s) {
		return strconv.Quote(s)
	}
	return s
}

// SanitizeControlChars replaces Unicode control characters with spaces so
// diagnostic text renders cleanly on a single line.
func SanitizeControlChars(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// ShortenHomePath replaces the current user's home directory prefix on a single
// filesystem path with "~" for display in diagnostics and hints. Only exact
// equality or a home-plus-separator prefix matches so sibling paths (such as
// "/home/alice smith/cookies.json" when HOME="/home/alice") stay intact.
func ShortenHomePath(path string) string {
	return replaceCurrentUserHomePrefix(path, "~", string(filepath.Separator), true)
}

// HasHeaderOrKVSecret reports whether s contains a sensitive HTTP header
// (Authorization, X-API-Key, X-CSRF-Token, Cookie/Set-Cookie) or a secret
// key=value pair. Shared by diagnostic redaction and Sentry telemetry scrubbing.
func HasHeaderOrKVSecret(s string) bool {
	return diagHeaderSecretPattern.MatchString(s) ||
		diagCookieHeaderPattern.MatchString(s) ||
		diagKVSecretPattern.MatchString(s)
}

// RedactHeaderSecrets replaces sensitive single-value HTTP headers
// (Authorization, X-API-Key, X-CSRF-Token) with "[redacted]".
func RedactHeaderSecrets(s string) string {
	return diagHeaderSecretPattern.ReplaceAllString(s, "$1: [redacted]")
}

// RedactKVSecrets replaces secret/cookie/token key=value assignments with
// "[redacted]". When preservePlaceholders is true, documentation placeholders
// such as "session_id=...; csrftoken=..." are left intact for CLI/HTTP hints.
func RedactKVSecrets(s string, preservePlaceholders bool) string {
	return diagKVSecretPattern.ReplaceAllStringFunc(s, func(match string) string {
		parts := diagKVSecretPattern.FindStringSubmatch(match)
		if len(parts) < 5 {
			return match
		}
		eqIdx := strings.IndexByte(match, '=')
		if eqIdx < 0 {
			return match
		}
		key := parts[1]
		rhs := strings.TrimSpace(match[eqIdx+1:])
		switch {
		case strings.HasPrefix(rhs, `"`):
			if preservePlaceholders && isPlaceholderSecret(parts[2]) {
				return match
			}
			return key + `="[redacted]"`
		case strings.HasPrefix(rhs, `'`):
			if preservePlaceholders && isPlaceholderSecret(parts[3]) {
				return match
			}
			return key + `='[redacted]'`
		default:
			if preservePlaceholders && isPlaceholderSecret(parts[4]) {
				return match
			}
			return key + "=[redacted]"
		}
	})
}

// SanitizeDiagnosticText strips raw secrets (cookies, API keys, refresh tokens,
// bearer/CSRF headers, JSON credential fields, URL userinfo) and absolute user
// home-directory paths from diagnostic messages returned by HTTP endpoints.
func SanitizeDiagnosticText(s string) string {
	if s == "" {
		return ""
	}
	out := redactHomePaths(s)
	out = diagCookieHeaderPattern.ReplaceAllString(out, "$1: [redacted]")
	out = RedactHeaderSecrets(out)
	out = diagBearerPattern.ReplaceAllString(out, "$1 [redacted]")
	out = diagURLUserinfoPattern.ReplaceAllString(out, "$1[redacted]@")
	out = diagJSONSecretPattern.ReplaceAllStringFunc(out, func(match string) string {
		parts := diagJSONSecretPattern.FindStringSubmatch(match)
		if len(parts) < 3 {
			return match
		}
		if isPlaceholderSecret(parts[2]) {
			return match
		}
		return parts[1] + `"[redacted]"`
	})
	out = RedactKVSecrets(out, true)
	out = diagProviderKeyPattern.ReplaceAllString(out, "[redacted]")
	out = diagJWTPattern.ReplaceAllString(out, "[redacted]")
	return out
}

// isPlaceholderSecret reports whether val is documentation placeholder syntax
// (such as "...", "<token>", "sk-ant-...", "AIza...", or
// "session_id=...; csrftoken=...") rather than a real credential value.
func isPlaceholderSecret(val string) bool {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" || trimmed == "..." {
		return true
	}
	if strings.HasPrefix(trimmed, "<") && strings.HasSuffix(trimmed, ">") {
		return true
	}
	if strings.HasSuffix(trimmed, "...") && len(trimmed)-3 <= 8 {
		return true
	}
	if strings.Contains(trimmed, ";") {
		parts := strings.Split(trimmed, ";")
		sawPair := false
		for _, part := range parts {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			_, rhs, ok := strings.Cut(p, "=")
			if !ok || !isPlaceholderSecret(rhs) {
				return false
			}
			sawPair = true
		}
		return sawPair
	}
	return false
}

// HasHomePath reports whether s contains a home-rooted filesystem path
// (tilde-prefixed, current os.UserHomeDir, or Unix/Windows user home directory,
// including spaced usernames). Shared by diagnostic and telemetry scrubbing.
func HasHomePath(s string) bool {
	if s == "" {
		return false
	}
	return diagTildePathPattern.MatchString(s) || redactHomePathsWith(s, "~") != s
}

// RedactHomePathsAsToken replaces home-rooted paths (including spaced usernames,
// Windows paths, current user's home dir, and ~/... paths plus their relative
// subpaths) with token (for example, "[path]" in Sentry telemetry).
func RedactHomePathsAsToken(s, token string) string {
	if s == "" {
		return ""
	}
	// Replace existing ~/... paths first so prose tildes like "~5 days" stay intact.
	out := diagTildePathPattern.ReplaceAllString(s, "$1"+token)
	// Normalize Unix/Windows/current-user home prefixes directly to token.
	out = redactHomePathsWith(out, token)
	// Strip any relative subpath immediately following token + path separator.
	return stripTokenPathTail(out, token)
}

func redactHomePaths(s string) string {
	return redactHomePathsWith(s, "~")
}

func redactHomePathsWith(s, replacement string) string {
	out := replaceCurrentUserHomePrefix(s, replacement, "/", false)
	out = diagUnixHomeSpacedPattern.ReplaceAllString(out, "$1"+replacement+"/")
	out = diagUnixHomePattern.ReplaceAllString(out, "$1"+replacement)
	out = diagWindowsHomeSpacedPattern.ReplaceAllString(out, "$1"+replacement+"$2")
	out = diagWindowsHomePattern.ReplaceAllString(out, "$1"+replacement)
	return out
}

func replaceCurrentUserHomePrefix(s, replacement, sep string, wholePath bool) string {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return s
	}
	homeDir = filepath.Clean(strings.TrimSpace(homeDir))
	if homeDir == "" || homeDir == "/" || homeDir == "." {
		return s
	}
	out := replacePathPrefix(s, homeDir, replacement, sep, wholePath)
	if !wholePath && strings.Contains(homeDir, `\`) {
		// Also match Go %q-escaped Windows paths ("C:\\Users\\alice\\...").
		out = replacePathPrefix(out, strings.ReplaceAll(homeDir, `\`, `\\`), replacement, sep, false)
	}
	if slashed := filepath.ToSlash(homeDir); slashed != homeDir {
		out = replacePathPrefix(out, slashed, replacement, sep, wholePath)
	}
	return out
}

func stripTokenPathTail(s, token string) string {
	if token == "" || !strings.Contains(s, token) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	pos := 0
	for pos < len(s) {
		rel := strings.Index(s[pos:], token)
		if rel < 0 {
			b.WriteString(s[pos:])
			break
		}
		idx := pos + rel
		b.WriteString(s[pos : idx+len(token)])
		end := idx + len(token)
		if end < len(s) && (s[end] == '/' || s[end] == '\\') {
			for end < len(s) && !isPathTokenStop(s[end]) {
				end++
			}
		}
		pos = end
	}
	return b.String()
}

func isPathTokenStop(ch byte) bool {
	switch ch {
	case ' ', '\t', '\n', '\r', '"', '\'', '`', ',', ';', ':', ')', ']', '}':
		return true
	default:
		return false
	}
}

func replacePathPrefix(s, prefix, replacement, sep string, wholePath bool) string {
	if prefix == "" || !strings.Contains(s, prefix) {
		return s
	}
	if wholePath {
		if s == prefix {
			return replacement
		}
		if strings.HasPrefix(s, prefix) && len(s) > len(prefix) && (s[len(prefix)] == '/' || s[len(prefix)] == '\\') {
			return replacement + sep + s[len(prefix)+1:]
		}
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	pos := 0
	for pos < len(s) {
		rel := strings.Index(s[pos:], prefix)
		if rel < 0 {
			b.WriteString(s[pos:])
			break
		}
		idx := pos + rel
		b.WriteString(s[pos:idx])

		leftOK := idx == 0 || isPathLeftBoundary(s[idx-1])
		end := idx + len(prefix)
		rightOK := end == len(s) || isPathRightBoundary(s[end])
		if leftOK && rightOK {
			b.WriteString(replacement)
			if end < len(s) {
				switch {
				case strings.HasPrefix(s[end:], `\\`):
					b.WriteString(`\\`)
					end += 2
				case s[end] == '/' || s[end] == '\\':
					b.WriteString(sep)
					end++
				}
			}
		} else {
			b.WriteString(prefix)
		}
		pos = end
	}
	return b.String()
}

func isPathLeftBoundary(ch byte) bool {
	switch ch {
	case ' ', '\t', '\n', '\r', '"', '\'', '`', '(', '[', '{', '=', ':', ',', ';':
		return true
	default:
		return false
	}
}

func isPathRightBoundary(ch byte) bool {
	switch ch {
	case '/', '\\', ' ', '\t', '\n', '\r', '"', '\'', '`', ')', ']', '}', ',', ';', ':':
		return true
	default:
		return false
	}
}
