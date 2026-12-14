package handlers

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	diagHeaderSecretPattern = regexp.MustCompile(`(?i)\b(authorization|x-api-key|cookie|set-cookie)\s*:\s*[^\r\n;,]+`)
	diagBearerPattern       = regexp.MustCompile(`(?i)\b(bearer)\s+\S+`)
	diagURLUserinfoPattern  = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s@]+)@`)
	diagKVSecretPattern     = regexp.MustCompile(`(?i)\b([\w\-]*(?:session|auth|token|cookie|csrf|secret|password|apikey|api_key|ubid|at-main|x-main|thd_customer)[\w\-]*)\s*=\s*([^;\s"'&,)]+)`)
	diagProviderKeyPattern  = regexp.MustCompile(`\b(?:sk-(?:proj-|ant-|or-v1-)?[A-Za-z0-9_\-]{8,}|AIza[A-Za-z0-9_\-]{16,}|gh[po]_[A-Za-z0-9]{16,})\b`)
	diagJWTPattern          = regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{6,}\.[A-Za-z0-9_\-]{6,}(?:\.[A-Za-z0-9_\-]+)?\b`)
	diagUnixHomePattern     = regexp.MustCompile(`/(?:Users|home)/[^/\s"'` + "`" + `,;:\)]+`)
	diagWindowsHomePattern  = regexp.MustCompile(`(?i)[A-Z]:\\Users\\[^\\\s"'` + "`" + `,;:\)]+`)
)

// sanitizeDiagnosticText strips raw secrets (cookies, API keys, refresh tokens,
// bearer headers, URL userinfo) and absolute user home-directory paths from
// diagnostic messages returned by HTTP endpoints.
func sanitizeDiagnosticText(s string) string {
	if s == "" {
		return ""
	}
	out := redactHomePaths(s)
	out = diagHeaderSecretPattern.ReplaceAllString(out, "$1: [redacted]")
	out = diagBearerPattern.ReplaceAllString(out, "$1 [redacted]")
	out = diagURLUserinfoPattern.ReplaceAllString(out, "$1[redacted]@")
	out = diagKVSecretPattern.ReplaceAllStringFunc(out, func(match string) string {
		parts := diagKVSecretPattern.FindStringSubmatch(match)
		if len(parts) < 3 {
			return match
		}
		val := parts[2]
		// Preserve documentation placeholders like `session_id=...`.
		if val == "..." || (strings.HasPrefix(val, "<") && strings.HasSuffix(val, ">")) {
			return match
		}
		return parts[1] + "=[redacted]"
	})
	out = diagProviderKeyPattern.ReplaceAllString(out, "[redacted]")
	out = diagJWTPattern.ReplaceAllString(out, "[redacted]")
	return out
}

func redactHomePaths(s string) string {
	out := s
	if homeDir, err := os.UserHomeDir(); err == nil {
		homeDir = filepath.Clean(strings.TrimSpace(homeDir))
		if homeDir != "" && homeDir != "/" && homeDir != "." {
			out = replacePathPrefix(out, homeDir)
			if slashed := filepath.ToSlash(homeDir); slashed != homeDir {
				out = replacePathPrefix(out, slashed)
			}
		}
	}
	out = diagUnixHomePattern.ReplaceAllString(out, "~")
	out = diagWindowsHomePattern.ReplaceAllString(out, "~")
	return out
}

func replacePathPrefix(s, prefix string) string {
	if prefix == "" || !strings.Contains(s, prefix) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	rest := s
	for {
		idx := strings.Index(rest, prefix)
		if idx < 0 {
			b.WriteString(rest)
			break
		}
		b.WriteString(rest[:idx])
		after := rest[idx+len(prefix):]
		if after == "" || isPathPrefixBoundary(after[0]) {
			b.WriteByte('~')
			if after != "" && (after[0] == '/' || after[0] == '\\') {
				b.WriteByte('/')
				after = after[1:]
			}
		} else {
			b.WriteString(prefix)
		}
		rest = after
	}
	return b.String()
}

func isPathPrefixBoundary(ch byte) bool {
	switch ch {
	case '/', '\\', ' ', '\t', '\n', '\r', '"', '\'', ')', ',', ';', ':':
		return true
	default:
		return false
	}
}
