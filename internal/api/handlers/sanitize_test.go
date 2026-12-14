package handlers

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
)

func TestSanitizeDiagnosticText(t *testing.T) {
	fakeHome := filepath.Join(t.TempDir(), "alice-home")
	t.Setenv("HOME", fakeHome)

	t.Run("redacts active HOME and generic OS home paths while keeping readable tilde paths", func(t *testing.T) {
		in := "store at " + filepath.Join(fakeHome, ".itemize", "credentials.json") +
			" and db " + filepath.Join(fakeHome, "monarch_sync.db") +
			" and mac /Users/bob/.amazon-go/cookies.json" +
			" and linux /home/carol/.costco/tokens.json" +
			` and win C:\Users\dave\.walmart-api\cookies.json`
		got := sanitizeDiagnosticText(in)

		assert.NotContains(t, got, fakeHome)
		assert.NotContains(t, got, "/Users/bob")
		assert.NotContains(t, got, "/home/carol")
		assert.NotContains(t, got, `C:\Users\dave`)
		assert.Contains(t, got, "~/.itemize/credentials.json")
		assert.Contains(t, got, "~/monarch_sync.db")
		assert.Contains(t, got, "~/.amazon-go/cookies.json")
		assert.Contains(t, got, "~/.costco/tokens.json")
	})

	t.Run("redacts cookies, API keys, refresh tokens, bearer headers, JWTs, and URL userinfo", func(t *testing.T) {
		in := "failed: Authorization: Bearer topsecret123; X-Api-Key: secretkey456; " +
			"session_id=abc123session; csrftoken=csrf987xyz; refresh_token=rt_secret_val; " +
			"key sk-proj-supersecret12345678 and sk-ant-api03-secret987654 and AIzaSySecretGeminiKey123456789 " +
			"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1c2VyIn0.sig12345 " +
			"url https://myuser:mypass@proxy.example.com/v1"
		got := sanitizeDiagnosticText(in)

		for _, secret := range []string{
			"topsecret123",
			"secretkey456",
			"abc123session",
			"csrf987xyz",
			"rt_secret_val",
			"sk-proj-supersecret12345678",
			"sk-ant-api03-secret987654",
			"AIzaSySecretGeminiKey123456789",
			"eyJhbGciOiJIUzI1NiJ9",
			"myuser:mypass",
		} {
			assert.NotContains(t, got, secret)
		}
		assert.Contains(t, got, "[redacted]")
	})

	t.Run("preserves benign hints, placeholders, and model/endpoint names", func(t *testing.T) {
		assert.Equal(t, "", sanitizeDiagnosticText(""))
		assert.Equal(t, clients.MonarchCookieSetHint, sanitizeDiagnosticText(clients.MonarchCookieSetHint))
		benign := "openai (gpt-6-luna) · https://api.openai.com/v1 · refresh token present · 2 rules valid"
		assert.Equal(t, benign, sanitizeDiagnosticText(benign))
	})
}
