package httpsec

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// FuzzSanitizeAndRedact checks panic freedom and ensures synthetic canary
// secrets, tokens, URL credentials, and home paths do not leak through
// SanitizeDiagnosticText, FormatEndpoint, FormatEndpointOrigin, or
// SanitizeTransportError. (httpsec exposes FormatEndpoint* / SanitizeTransportError
// rather than a RedactURL helper.)
func FuzzSanitizeAndRedact(f *testing.F) {
	f.Add("prefix", "suffix")
	f.Add("Authorization: Bearer fuzz_tok_123", "https://u:p@example.com/v1?k=v")
	f.Add(`{"api_key":"fuzz_key_999"}`, `C:\Users\fuzzname\secret.db`)
	f.Add("Cookie: _px3=abc; cf_clearance=def\n", "/Users/Alice Smith/db.sqlite")
	f.Add("url=", "http://[::1]:8080/api/v1")

	f.Fuzz(func(t *testing.T, prefix, suffix string) {
		// Arbitrary inputs must never panic.
		_ = SanitizeDiagnosticText(prefix)
		_ = FormatEndpoint(prefix)
		_ = FormatEndpointOrigin(prefix)
		_ = RedactHeaderSecrets(prefix)
		_ = RedactKVSecrets(prefix, false)
		_ = RedactHomePathsAsToken(prefix, "[path]")
		_ = HasHeaderOrKVSecret(prefix)
		_ = HasHomePath(prefix)

		// Canary secrets placed on clean line/token boundaries must not leak.
		const (
			canaryCookie  = "CNRYCOOKIE98765"
			canaryBearer  = "CNRYBEARER54321"
			canaryAPIKey  = "CNRYAPIKEY24680"
			canaryCSRF    = "CNRYCSRF13579"
			canaryUser    = "cnryuser11"
			canaryPass    = "cnrypass22@part2"
			canaryJSON    = "CNRYJSONTOK3344"
			canaryKV      = "CNRYKVTOK5566"
			canarySK      = "sk-proj-CNRYKEY8899001122"
			canaryGemini  = "AIzaCNRYGEMINI1234567890"
			canaryJWT     = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJDTlJZIn0.CNRYsig99"
			canaryHomeUsr = "cnryhomeuser"
		)
		diagInput := strings.Join([]string{
			prefix,
			"Cookie: session_id=" + canaryCookie + "; _px3=" + canaryCookie,
			"Authorization: Bearer " + canaryBearer,
			"X-Api-Key: " + canaryAPIKey,
			"X-CSRF-Token: " + canaryCSRF,
			"https://" + canaryUser + ":" + canaryPass + "@proxy.example.com/v1?ok=1",
			fmt.Sprintf(`{"access_token":%q}`, canaryJSON),
			"refresh_token=" + canaryKV,
			canarySK,
			canaryGemini,
			canaryJWT,
			"/Users/" + canaryHomeUsr + "/monarch_sync.db",
			`C:\Users\` + canaryHomeUsr + `\cookies.json`,
			suffix,
		}, "\n")
		gotDiag := SanitizeDiagnosticText(diagInput)
		for _, canary := range []string{
			canaryCookie, canaryBearer, canaryAPIKey, canaryCSRF,
			canaryUser, canaryPass, canaryJSON, canaryKV,
			canarySK, canaryGemini, canaryJWT, canaryHomeUsr,
		} {
			if strings.Contains(gotDiag, canary) {
				t.Fatalf("SanitizeDiagnosticText leaked canary %q in %q", canary, gotDiag)
			}
		}

		// URL endpoint redactors must strip userinfo, query, fragment (and path for Origin).
		const (
			canaryQuery = "CNRYQUERY777"
			canaryFrag  = "CNRYFRAG888"
			canaryPath  = "CNRYPATH999"
		)
		rawURL := "https://" + canaryUser + ":" + canaryPass + "@proxy.example.com/" + canaryPath + "?token=" + canaryQuery + "#" + canaryFrag
		for _, secret := range []string{canaryUser, canaryPass, canaryQuery, canaryFrag} {
			if got := FormatEndpoint(rawURL); strings.Contains(got, secret) {
				t.Fatalf("FormatEndpoint leaked %q in %q", secret, got)
			}
			if got := FormatEndpointOrigin(rawURL); strings.Contains(got, secret) {
				t.Fatalf("FormatEndpointOrigin leaked %q in %q", secret, got)
			}
		}
		if got := FormatEndpointOrigin(rawURL); strings.Contains(got, canaryPath) {
			t.Fatalf("FormatEndpointOrigin leaked path %q in %q", canaryPath, got)
		}

		// Transport error sanitizer must strip userinfo, query, fragment, and redirect Location headers.
		urlErr := &url.Error{
			Op:  "Get",
			URL: rawURL,
			Err: errors.New("invalid Location header: https://evil.example/?tok=" + canaryQuery + " " + prefix),
		}
		sanitized := SanitizeTransportError(urlErr)
		msg := sanitized.Error()
		for _, secret := range []string{canaryUser, canaryPass, canaryQuery, canaryFrag} {
			if strings.Contains(msg, secret) {
				t.Fatalf("SanitizeTransportError leaked %q in %q", secret, msg)
			}
		}
	})
}
