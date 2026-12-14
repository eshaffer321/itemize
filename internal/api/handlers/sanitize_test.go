package handlers

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
)

func TestSanitizeDiagnosticText(t *testing.T) {
	fakeHome := filepath.Join(t.TempDir(), "alice-home")
	t.Setenv("HOME", fakeHome)

	t.Run("redacts active HOME, backtick-quoted HOME, and Unix/Windows home paths including %q escaped and forward-slashed", func(t *testing.T) {
		winEscaped := fmt.Sprintf("check storage.database_path (%q)", `C:\Users\dave\monarch_sync.db`)
		in := "store at " + filepath.Join(fakeHome, ".itemize", "credentials.json") +
			" bare `" + fakeHome + "`" +
			" and db " + filepath.Join(fakeHome, "monarch_sync.db") +
			" and mac /Users/bob/.amazon-go/cookies.json" +
			" and linux /home/carol/.costco/tokens.json" +
			` and win C:\Users\dave\.walmart-api\cookies.json` +
			" and fwd c:/users/eve/.amazon-go/cookies.json " +
			winEscaped
		got := sanitizeDiagnosticText(in)

		for _, forbidden := range []string{fakeHome, "/Users/bob", "/home/carol", `C:\Users\dave`, `C:\\Users\\dave`, "c:/users/eve"} {
			assert.NotContains(t, got, forbidden)
		}
		assert.Contains(t, got, "~/.itemize/credentials.json")
		assert.Contains(t, got, "`~`")
		assert.Contains(t, got, "~/monarch_sync.db")
		assert.Contains(t, got, "~/.amazon-go/cookies.json")
		assert.Contains(t, got, "~/.costco/tokens.json")
	})

	t.Run("does not corrupt URLs or non-home paths sharing a suffix with HOME or /home", func(t *testing.T) {
		t.Setenv("HOME", "/root")
		in := "endpoint https://proxy.example.com/home/v1 and https://www.homedepot.com/home/orders and /var/root/db.sqlite and http://localhost:11434/root/v1"
		got := sanitizeDiagnosticText(in)
		assert.Equal(t, in, got)

		// Real /root home path is still redacted.
		assert.Equal(t, "db ~/monarch_sync.db", sanitizeDiagnosticText("db /root/monarch_sync.db"))
	})

	t.Run("redacts multi-cookie headers, CSRF headers, quoted KV secrets, JSON credential fields, and embedded-@ URL userinfo", func(t *testing.T) {
		in := "Cookie: session_id=abc123; _px3=\"pxsecret999\"; cf_clearance=cfsecret888\n" +
			"Authorization: Bearer topsecret123; X-Api-Key: secretkey456; X-CSRFToken: csrfhdr777\n" +
			`quoted session_id="qsession111" refresh_token='qrefresh222' password="hunter2" api-key=hkey333 ` +
			`json {"access_token":"jsonaccess444","refresh_token":"jsonrefresh555","cookie":"jsoncookie666","authToken":"jsonauth777"} ` +
			"keys sk-proj-supersecret12345678 sk-ant-api03-secret987654 AIzaSySecretGeminiKey123456789 " +
			"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1c2VyIn0.sig12345 " +
			"url https://myuser:pass@stillprivate@proxy.example.com/v1?ok=1"
		got := sanitizeDiagnosticText(in)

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
		assert.Equal(t, "", sanitizeDiagnosticText(""))
		assert.Equal(t, clients.MonarchCookieSetHint, sanitizeDiagnosticText(clients.MonarchCookieSetHint))
		for _, hint := range []string{
			`export ANTHROPIC_API_KEY="sk-ant-..."`,
			`export GEMINI_API_KEY="AIza..."`,
			"openai (gpt-6-luna) · https://api.openai.com/v1 · refresh token present · 2 rules valid",
			"https://api.example.com/users/test@example.com/status",
		} {
			assert.Equal(t, hint, sanitizeDiagnosticText(hint))
		}
		// Real secret mixed with placeholder in quoted cookie is still redacted.
		mixed := `MONARCH_COOKIE="session_id=realval999; csrftoken=..."`
		assert.NotContains(t, sanitizeDiagnosticText(mixed), "realval999")
	})
}
