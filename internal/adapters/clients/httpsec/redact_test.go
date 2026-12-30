package httpsec

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestShortenHomePath(t *testing.T) {
	fakeHome := filepath.Join(t.TempDir(), "home-user")
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)

	assert.Equal(t, "~", ShortenHomePath(fakeHome))
	assert.Equal(t, "~"+string(filepath.Separator)+filepath.Join(".itemize", "credentials.json"), ShortenHomePath(filepath.Join(fakeHome, ".itemize", "credentials.json")))
	assert.Equal(t, "/etc/hosts", ShortenHomePath("/etc/hosts"))

	// Sibling paths that merely share a prefix (with or without space) must not be shortened.
	spacedSibling := filepath.Join(fakeHome+" smith", "cookies.json")
	assert.Equal(t, spacedSibling, ShortenHomePath(spacedSibling))
	dashedSibling := filepath.Join(fakeHome+"-other", "cookies.json")
	assert.Equal(t, dashedSibling, ShortenHomePath(dashedSibling))
	// Non-leading occurrence in prose is left untouched by whole-path ShortenHomePath.
	prose := "file " + filepath.Join(fakeHome, "cookies.json")
	assert.Equal(t, prose, ShortenHomePath(prose))
}

func TestSanitizeDiagnosticText(t *testing.T) {
	fakeHome := filepath.Join(t.TempDir(), "alice-home")
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)

	t.Run("redacts active HOME, backtick-quoted HOME, spaced usernames, and Unix/Windows home paths including %q escaped", func(t *testing.T) {
		winEscaped := fmt.Sprintf("check storage.database_path (%q)", `C:\Users\dave\monarch_sync.db`)
		winSpacedEscaped := fmt.Sprintf("check (%q)", `C:\Users\Alice Smith\monarch_sync.db`)
		in := "store at " + filepath.Join(fakeHome, ".itemize", "credentials.json") +
			" bare `" + fakeHome + "`" +
			" and db " + filepath.Join(fakeHome, "monarch_sync.db") +
			" and mac /Users/bob/.amazon-go/cookies.json" +
			" and spaced-unix /Users/Alice Smith/db.sqlite · 2 cached items" +
			" and spaced-linux /home/Bob Jones/.costco/tokens.json" +
			" and linux /home/carol/.costco/tokens.json" +
			` and win C:\Users\dave\.walmart-api\cookies.json` +
			` and spaced-win C:\Users\Alice Smith\db.sqlite` +
			" and fwd c:/users/eve/.amazon-go/cookies.json " +
			winEscaped + " " + winSpacedEscaped
		got := SanitizeDiagnosticText(in)

		for _, forbidden := range []string{
			fakeHome,
			"/Users/bob",
			"/Users/Alice",
			"Alice Smith",
			"Smith/db.sqlite",
			"Bob Jones",
			"/home/carol",
			`C:\Users\dave`,
			`C:\\Users\\dave`,
			`C:\Users\Alice`,
			`C:\\Users\\Alice`,
			"c:/users/eve",
		} {
			assert.NotContains(t, got, forbidden, "leaked %q in %q", forbidden, got)
		}
		assert.Contains(t, got, "~/"+filepath.Join(".itemize", "credentials.json"))
		assert.Contains(t, got, "`~`")
		assert.Contains(t, got, "~/monarch_sync.db")
		assert.Contains(t, got, "~/db.sqlite · 2 cached items")
		assert.Contains(t, got, "~/.amazon-go/cookies.json")
		assert.Contains(t, got, "~/.costco/tokens.json")
	})

	t.Run("does not corrupt URLs, prose between homes, or non-home paths sharing a suffix with HOME", func(t *testing.T) {
		t.Setenv("HOME", "/root")
		t.Setenv("USERPROFILE", "/root")
		in := "endpoint https://proxy.example.com/home/v1 and https://www.homedepot.com/home/orders and /var/root/db.sqlite and http://localhost:11434/root/v1"
		got := SanitizeDiagnosticText(in)
		assert.Equal(t, in, got)

		// Real /root home path is still redacted.
		assert.Equal(t, "db ~/monarch_sync.db", SanitizeDiagnosticText("db /root/monarch_sync.db"))

		// Bare home followed by prose before another home preserves prose and redacts both.
		assert.Equal(t, "~ and ~/db.sqlite", SanitizeDiagnosticText("/Users/alice and /Users/bob/db.sqlite"))
	})

	t.Run("redacts multi-cookie headers, CSRF headers, quoted KV secrets, JSON credential fields, and embedded-@ URL userinfo", func(t *testing.T) {
		in := "Cookie: session_id=abc123; _px3=\"pxsecret999\"; cf_clearance=cfsecret888\n" +
			"Authorization: Bearer topsecret123; X-Api-Key: secretkey456; X-CSRFToken: csrfhdr777\n" +
			`quoted session_id="qsession111" refresh_token='qrefresh222' password="hunter2" api-key=hkey333 code_verifier=pkcekv888 code-verifier="pkcedash999" thd_customer=thdkv555 ` +
			`json {"access_token":"jsonaccess444","refresh_token":"jsonrefresh555","cookie":"jsoncookie666","authToken":"jsonauth777","code_verifier":"pkcejson777","thd_customer":"thdjson666"} ` +
			"keys sk-proj-supersecret12345678 sk-ant-api03-secret987654 AIzaSySecretGeminiKey123456789 " +
			"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1c2VyIn0.sig12345 " +
			"url https://myuser:pass@stillprivate@proxy.example.com/v1?ok=1"
		got := SanitizeDiagnosticText(in)

		for _, secret := range []string{
			"abc123",
			"pxsecret999",
			"cfsecret888",
			"topsecret123",
			"secretkey456",
			"csrfhdr777",
			"qsession111",
			"qrefresh222",
			"hunter2",
			"hkey333",
			"pkcekv888",
			"pkcedash999",
			"pkcejson777",
			"thdkv555",
			"thdjson666",
			"jsonaccess444",
			"jsonrefresh555",
			"jsoncookie666",
			"jsonauth777",
			"sk-proj-supersecret12345678",
			"sk-ant-api03-secret987654",
			"AIzaSySecretGeminiKey123456789",
			"eyJhbGciOiJIUzI1NiJ9",
			"myuser",
			"stillprivate",
		} {
			assert.NotContains(t, got, secret, "leaked secret %q in %q", secret, got)
		}
		assert.Contains(t, got, "https://[redacted]@proxy.example.com/v1?ok=1")
		assert.Contains(t, got, `"access_token":"[redacted]"`)
	})

	t.Run("preserves benign hints, placeholders, credential-free URLs, and model names", func(t *testing.T) {
		assert.Equal(t, "", SanitizeDiagnosticText(""))
		for _, hint := range []string{
			`run 'itemize connect monarch' (or set MONARCH_COOKIE="session_id=...; csrftoken=...")`,
			`export ANTHROPIC_API_KEY="sk-ant-..."`,
			`export GEMINI_API_KEY="AIza..."`,
			"openai (gpt-6-luna) · https://api.openai.com/v1 · refresh token present · 2 rules valid",
			"https://api.example.com/users/test@example.com/status",
		} {
			assert.Equal(t, hint, SanitizeDiagnosticText(hint))
		}
		// Real secret mixed with placeholder in quoted cookie is still redacted.
		mixed := `MONARCH_COOKIE="session_id=realval999; csrftoken=..."`
		assert.NotContains(t, SanitizeDiagnosticText(mixed), "realval999")
	})

	t.Run("shared header and KV helpers support strict telemetry redaction", func(t *testing.T) {
		assert.True(t, HasHeaderOrKVSecret("Authorization: Bearer abc"))
		assert.True(t, HasHeaderOrKVSecret("Cookie: _px3=secret"))
		assert.True(t, HasHeaderOrKVSecret("session_id=abc123"))
		assert.False(t, HasHeaderOrKVSecret("plain provider walmart"))

		assert.Equal(t, "X-Api-Key: [redacted]", RedactHeaderSecrets("X-Api-Key: sk-live123"))
		assert.Equal(t, `session_id="[redacted]"`, RedactKVSecrets(`session_id="..."`, false))
		assert.Equal(t, `session_id="..."`, RedactKVSecrets(`session_id="..."`, true))
	})

	t.Run("single- and double-quoted KV secrets with embedded opposite quotes are still redacted", func(t *testing.T) {
		// Paired checks: single-quoted value with and without embedded `""`,
		// plus double-quoted value with and without embedded `''`.
		for _, in := range []string{
			`token='secret_plain_123'`,
			`token='secret""embedded_123'`,
			`token="secret_plain_456"`,
			`token="secret''embedded_456"`,
		} {
			got := SanitizeDiagnosticText(in)
			assert.NotContains(t, got, "secret", "leaked secret in %q -> %q", in, got)
			assert.Contains(t, got, "[redacted]", "expected redaction for %q", in)
		}

		// Empty values and placeholder values still follow preservePlaceholders rules.
		assert.Equal(t, `token=""`, RedactKVSecrets(`token=""`, true))
		assert.Equal(t, `token=''`, RedactKVSecrets(`token=''`, true))
		assert.Equal(t, `token="[redacted]"`, RedactKVSecrets(`token=""`, false))
		assert.Equal(t, `token='[redacted]'`, RedactKVSecrets(`token=''`, false))
		assert.Equal(t, `token='...'`, RedactKVSecrets(`token='...'`, true))
	})

	t.Run("HasHomePath and RedactHomePathsAsToken redact spaced usernames, Windows paths, and tilde paths", func(t *testing.T) {
		assert.False(t, HasHomePath(""))
		assert.False(t, HasHomePath("retry in ~5 days at https://proxy.example.com/home/v1"))
		assert.True(t, HasHomePath("/Users/John Doe/.itemize/db.sqlite"))
		assert.True(t, HasHomePath("~/.walmart-api/cookies.json"))
		assert.True(t, HasHomePath(`C:\Users\Alice Smith\.amazon-go\cookies.json`))

		assert.Equal(t, "", RedactHomePathsAsToken("", "[path]"))
		assert.Equal(t, "retry in ~5 days", RedactHomePathsAsToken("retry in ~5 days", "[path]"))

		in := `open /Users/John Doe/.itemize/cookies.json and /home/alice/.itemize/owners.yaml and ~/.walmart-api/cookies.json and C:\Users\Alice Smith\.amazon-go\cookies.json and /Users/alice failed`
		got := RedactHomePathsAsToken(in, "[path]")
		assert.Equal(t, "open [path] and [path] and [path] and [path] and [path] failed", got)
	})

	t.Run("HasControlChars, FormatTerminalSafe, and SanitizeControlChars handle control characters", func(t *testing.T) {
		assert.False(t, HasControlChars("gpt-5-mini"))
		assert.True(t, HasControlChars("gpt-5\x1b[31m"))
		assert.True(t, HasControlChars("line1\nline2"))

		assert.Equal(t, "gpt-5-mini", FormatTerminalSafe("gpt-5-mini"))
		assert.Equal(t, `"gpt-5\x1b[31m"`, FormatTerminalSafe("gpt-5\x1b[31m"))

		assert.Equal(t, "bad   value", SanitizeControlChars("bad\r\n\tvalue"))
	})
}
