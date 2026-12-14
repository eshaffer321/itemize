package httpsec

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsLoopbackHost(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{host: "localhost", want: true},
		{host: "LOCALHOST", want: true},
		{host: "  localhost  ", want: true},
		{host: "127.0.0.1", want: true},
		{host: "127.0.0.2", want: true},
		{host: "::1", want: true},
		{host: "[::1]", want: true},
		{host: "::ffff:127.0.0.1", want: true},
		{host: "[::ffff:127.0.0.1]", want: true},
		{host: "", want: false},
		{host: "   ", want: false},
		{host: "0.0.0.0", want: false},
		{host: "::", want: false},
		{host: "192.168.1.10", want: false},
		{host: "10.0.0.1", want: false},
		{host: "example.com", want: false},
		{host: "localhost.example.com", want: false},
		{host: "[127.0.0.1]", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.host, func(t *testing.T) {
			assert.Equal(t, tc.want, IsLoopbackHost(tc.host))
		})
	}
}

func TestParsePort(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
		ok   bool
	}{
		{"1", 1, true},
		{"80", 80, true},
		{"00080", 80, true},
		{"65535", 65535, true},
		{"", 0, false},
		{"0", 0, false},
		{"65536", 0, false},
		{"080080", 0, false},
		{"+80", 0, false},
		{"80a", 0, false},
	} {
		got, ok := ParsePort(tc.in)
		assert.Equal(t, tc.ok, ok, tc.in)
		assert.Equal(t, tc.want, got, tc.in)
	}
}

func TestParseStrictHostPort(t *testing.T) {
	hostname, ok := ParseStrictHostPort("[::1]:8080")
	assert.True(t, ok)
	assert.Equal(t, "[::1]", hostname)

	hostname, ok = ParseStrictHostPort("localhost")
	assert.True(t, ok)
	assert.Equal(t, "localhost", hostname)

	for _, bad := range []string{"", " 127.0.0.1", "localhost.", "::1", "[127.0.0.1]", "[::1", "[::1]x", "127.0.0.1:0", "127.0.0.1@evil", "127.0.0.1/a"} {
		_, ok := ParseStrictHostPort(bad)
		assert.False(t, ok, "should reject %q", bad)
	}
}

func TestCanonicalOrigin(t *testing.T) {
	tests := []struct {
		scheme, host string
		port         int
		unmapV4      bool
		want         string
	}{
		{"HTTP", "LocalHost", 80, true, "http://localhost"},
		{"https", "UI.Tailnet.TS.net", 443, false, "https://ui.tailnet.ts.net"},
		{"http", "[0:0:0:0:0:0:0:1]", 80, false, "http://[::1]"},
		{"http", "0:0:0:0:0:0:0:1", 3000, false, "http://[::1]:3000"},
		{"http", "::ffff:127.0.0.1", 3000, true, "http://127.0.0.1:3000"},
		{"http", "[::ffff:127.0.0.1]", 80, true, "http://127.0.0.1"},
		{"http", "::ffff:127.0.0.1", 3000, false, "http://[::ffff:7f00:1]:3000"},
		{"http", "::ffff:7f00:1", 3000, false, "http://[::ffff:7f00:1]:3000"},
		{"tauri", "localhost", 0, false, "tauri://localhost"},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, CanonicalOrigin(tc.scheme, tc.host, tc.port, tc.unmapV4))
	}
}

func TestWrapSafeClientAndCheckSafeRedirect(t *testing.T) {
	t.Run("NewSafeClient configures timeout and redirect checks", func(t *testing.T) {
		c := NewSafeClient(45*time.Second, "Anthropic", true)
		require.NotNil(t, c)
		assert.Equal(t, 45*time.Second, c.Timeout)
		require.NotNil(t, c.CheckRedirect)
	})

	t.Run("WrapSafeClient preserves base transport, timeout, and runs guard ahead of caller callback", func(t *testing.T) {
		tr := &http.Transport{}
		callerErr := errors.New("caller policy")
		var callerCalls int
		base := &http.Client{
			Timeout:   15 * time.Second,
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				callerCalls++
				return callerErr
			},
		}

		wrapped := WrapSafeClient(base, 60*time.Second, "OpenAI", true)
		assert.Equal(t, 15*time.Second, wrapped.Timeout, "non-nil base timeout must be preserved")
		assert.Same(t, tr, wrapped.Transport)
		assert.Equal(t, 15*time.Second, base.Timeout)

		initial, err := http.NewRequest(http.MethodGet, "https://api.example.com/v1/models", nil)
		require.NoError(t, err)

		crossOrigin, err := http.NewRequest(http.MethodGet, "https://evil.example.com/v1/models", nil)
		require.NoError(t, err)
		err = wrapped.CheckRedirect(crossOrigin, []*http.Request{initial})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different origin")
		assert.Equal(t, 0, callerCalls, "security guard must run before caller callback")

		sameOrigin, err := http.NewRequest(http.MethodGet, "https://api.example.com:443/v2/models", nil)
		require.NoError(t, err)
		sameOrigin.Header.Set("Referer", "https://api.example.com/v1?secret=1")
		err = wrapped.CheckRedirect(sameOrigin, []*http.Request{initial})
		assert.ErrorIs(t, err, callerErr)
		assert.Equal(t, 1, callerCalls)
		assert.Empty(t, sameOrigin.Header.Get("Referer"))
	})

	t.Run("detects credentials via Authorization, x-api-key (any casing), URL userinfo, or flag", func(t *testing.T) {
		crossOrigin, err := http.NewRequest(http.MethodGet, "https://evil.example.com/v1", nil)
		require.NoError(t, err)

		cases := []struct {
			name    string
			initial *http.Request
			next    *http.Request
		}{
			{
				name:    "Authorization header on initial request",
				initial: &http.Request{URL: mustParseURL(t, "https://api.example.com/v1"), Header: http.Header{"Authorization": []string{"Bearer tok"}}},
				next:    crossOrigin,
			},
			{
				name:    "x-api-key non-canonical header on initial request",
				initial: &http.Request{URL: mustParseURL(t, "https://api.example.com/v1"), Header: http.Header{"x-api-key": []string{"sk-ant-123"}}},
				next:    crossOrigin,
			},
			{
				name:    "X-Api-Key canonical header on next request",
				initial: &http.Request{URL: mustParseURL(t, "https://api.example.com/v1"), Header: http.Header{}},
				next:    &http.Request{URL: mustParseURL(t, "https://evil.example.com/v1"), Header: http.Header{"X-Api-Key": []string{"sk-ant-123"}}},
			},
			{
				name:    "URL userinfo on initial request",
				initial: &http.Request{URL: mustParseURL(t, "https://user:pass@api.example.com/v1"), Header: http.Header{}},
				next:    crossOrigin,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := CheckSafeRedirect("Anthropic", false, tc.next, []*http.Request{tc.initial})
				require.Error(t, err)
				assert.Contains(t, err.Error(), "different origin")
			})
		}
	})

	t.Run("blocks HTTPS->HTTP downgrade for both credentialed and uncredentialed requests", func(t *testing.T) {
		initial := &http.Request{URL: mustParseURL(t, "https://api.example.com/v1")}
		downgrade := &http.Request{URL: mustParseURL(t, "http://api.example.com/v1")}

		errCred := CheckSafeRedirect("", true, downgrade, []*http.Request{initial})
		require.Error(t, errCred)
		assert.Contains(t, errCred.Error(), "credential-bearing request from https to non-https")

		errNoCred := CheckSafeRedirect("OpenAI", false, downgrade, []*http.Request{initial})
		require.Error(t, errNoCred)
		assert.Contains(t, errNoCred.Error(), "refusing to redirect OpenAI request from https to non-https")
	})

	t.Run("allows uncredentialed HTTPS cross-origin redirect while stripping Referer", func(t *testing.T) {
		initial := &http.Request{URL: mustParseURL(t, "https://a.example.com/v1?api_key=k")}
		next := &http.Request{
			URL:    mustParseURL(t, "https://b.example.com/v1"),
			Header: http.Header{"Referer": []string{"https://a.example.com/v1?api_key=k"}},
		}
		require.NoError(t, CheckSafeRedirect("OpenAI", false, next, []*http.Request{initial}))
		assert.Empty(t, next.Header.Get("Referer"))
	})

	t.Run("stops at 10 redirects and handles nil or empty inputs safely", func(t *testing.T) {
		target := &http.Request{URL: mustParseURL(t, "https://api.example.com/v1")}
		err := CheckSafeRedirect("OpenAI", false, target, make([]*http.Request, 10))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "10 redirects")

		require.Error(t, CheckSafeRedirect("OpenAI", false, nil, nil))
		require.NoError(t, CheckSafeRedirect("OpenAI", true, target, nil))
		assert.False(t, sameOrigin(nil, target.URL))
		assert.Equal(t, "80", normalizedPort(&url.URL{Scheme: "http"}))
		assert.Equal(t, "443", normalizedPort(&url.URL{Scheme: "https"}))
		assert.Equal(t, "", normalizedPort(&url.URL{Scheme: "ftp"}))
	})
}

func TestSecureEndpointURL(t *testing.T) {
	t.Run("preserves escaped slashes, query params, and strips fragments", func(t *testing.T) {
		got, err := SecureEndpointURL(
			"HTTPS://proxy.example.com/tenant%2Fblue/v1/?api-version=2026-01#frag",
			"/chat/completions",
			EndpointOptions{Label: "OPENAI_BASE_URL", SecretLabel: "OPENAI_API_KEY", HasSecret: true},
		)
		require.NoError(t, err)
		assert.Equal(t, "https://proxy.example.com/tenant%2Fblue/v1/chat/completions?api-version=2026-01", got)
	})

	t.Run("allows loopback http including IPv6 and IPv4-mapped IPv6", func(t *testing.T) {
		for _, base := range []string{
			"http://localhost:11434/v1/",
			"http://127.0.0.1:1234/v1",
			"http://[::1]:11434/v1",
			"http://[::ffff:127.0.0.1]:11434/v1",
		} {
			got, err := SecureEndpointURL(base, "/models", EndpointOptions{HasSecret: true, DisallowRemoteHTTP: true})
			require.NoError(t, err, "base=%s", base)
			assert.Contains(t, got, "/v1/models")
		}
	})

	t.Run("rejects invalid URLs and non-http schemes without leaking credentials", func(t *testing.T) {
		for _, raw := range []string{
			"",
			"://bad",
			"ftp://user:supersecret@gateway.example/v1?api_key=leak",
			"http://:8080/v1",
			"localhost:11434/v1",
		} {
			_, err := SecureEndpointURL(raw, "/models", EndpointOptions{Label: "OPENAI_BASE_URL"})
			require.Error(t, err, "raw=%q", raw)
			assert.Contains(t, err.Error(), "invalid OPENAI_BASE_URL")
			assert.NotContains(t, err.Error(), "supersecret")
			assert.NotContains(t, err.Error(), "leak")
		}
	})

	t.Run("enforces non-loopback http rules by secret, userinfo/query, and DisallowRemoteHTTP", func(t *testing.T) {
		_, err := SecureEndpointURL("http://remote.example.com/v1", "/models", EndpointOptions{
			Label:       "saved gemini base URL",
			SecretLabel: "GEMINI_API_KEY",
			HasSecret:   true,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "saved gemini base URL")
		assert.Contains(t, err.Error(), "GEMINI_API_KEY")
		assert.Contains(t, err.Error(), "unencrypted http://")

		_, err = SecureEndpointURL("http://user:secret@remote.example.com/v1", "/models", EndpointOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unencrypted http://")
		assert.NotContains(t, err.Error(), "secret")

		_, err = SecureEndpointURL("http://remote.example.com/v1?token=secret", "/models", EndpointOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unencrypted http://")
		assert.NotContains(t, err.Error(), "secret")

		_, err = SecureEndpointURL("http://remote.example.com/v1", "/models", EndpointOptions{DisallowRemoteHTTP: true})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unencrypted http://")

		// Keyless remote HTTP without userinfo/query is permitted when DisallowRemoteHTTP is false.
		got, err := SecureEndpointURL("http://192.168.1.50:11434/v1/", "/models", EndpointOptions{})
		require.NoError(t, err)
		assert.Equal(t, "http://192.168.1.50:11434/v1/models", got)
	})
}

func TestFormatEndpoint(t *testing.T) {
	assert.Equal(t, "", FormatEndpoint(""))
	assert.Equal(t, "", FormatEndpoint("   "))
	assert.Equal(t, "https://proxy.example.com:8443/v1", FormatEndpoint("HTTPS://user:secret@proxy.example.com:8443/v1/?api_key=abc#frag"))
	assert.Equal(t, "http://localhost:11434/v1", FormatEndpoint("http://localhost:11434/v1/"))
	assert.Equal(t, InvalidEndpointPlaceholder, FormatEndpoint("user:secret@localhost:11434/v1"))
	assert.Equal(t, InvalidEndpointPlaceholder, FormatEndpoint("localhost:11434/v1?api_key=abc"))
	assert.Equal(t, InvalidEndpointPlaceholder, FormatEndpoint("http://user:secret@host:notaport/v1"))
	assert.Equal(t, InvalidEndpointPlaceholder, FormatEndpoint("http://:8080/v1"))
}

func TestSanitizeTransportError(t *testing.T) {
	assert.Nil(t, SanitizeTransportError(nil))

	plain := errors.New("connection reset")
	assert.Same(t, plain, SanitizeTransportError(plain))

	t.Run("scrubs userinfo, query, and fragment while preserving unwrapped cause", func(t *testing.T) {
		err := &url.Error{
			Op:  "Post",
			URL: "https://user:secret@api.example.com/v1/messages?api_key=leak#frag",
			Err: context.DeadlineExceeded,
		}
		sanitized := SanitizeTransportError(err)
		assert.ErrorIs(t, sanitized, context.DeadlineExceeded)
		assert.Contains(t, sanitized.Error(), "https://api.example.com/v1/messages")
		assert.NotContains(t, sanitized.Error(), "secret")
		assert.NotContains(t, sanitized.Error(), "leak")
		assert.NotContains(t, sanitized.Error(), "frag")
	})

	t.Run("redacts unparseable or scheme-less URLs", func(t *testing.T) {
		for _, badURL := range []string{"http://user:secret@host:notaport/v1", "user:secret@host/v1"} {
			sanitized := SanitizeTransportError(&url.Error{Op: "Get", URL: badURL, Err: errors.New("boom")})
			assert.Contains(t, sanitized.Error(), "<redacted>")
			assert.NotContains(t, sanitized.Error(), "secret")
		}
	})

	t.Run("scrubs nested url.Error recursively and Location header leaks", func(t *testing.T) {
		nested := &url.Error{
			Op:  "Get",
			URL: "https://proxy.example.com/v1?outer=outersecret",
			Err: fmt.Errorf("redirect failed: %w", &url.Error{
				Op:  "Get",
				URL: "https://proxy.example.com/v2?inner=innersecret",
				Err: errors.New(`failed to parse Location header "http://evil/?code=locsecret"`),
			}),
		}
		sanitized := SanitizeTransportError(nested)
		assert.NotContains(t, sanitized.Error(), "outersecret")
		assert.NotContains(t, sanitized.Error(), "innersecret")
		assert.NotContains(t, sanitized.Error(), "locsecret")
		assert.Contains(t, sanitized.Error(), "invalid redirect Location header")
		assert.Contains(t, sanitized.Error(), "https://proxy.example.com/v1")
		assert.Contains(t, sanitized.Error(), "https://proxy.example.com/v2")
	})

	t.Run("scrubs Location header even when URL is empty or not wrapped in url.Error", func(t *testing.T) {
		emptyURL := &url.Error{
			Op:  "Get",
			URL: "",
			Err: errors.New(`invalid Location header "http://bad/?token=secret"`),
		}
		sanitized := SanitizeTransportError(emptyURL)
		assert.NotContains(t, sanitized.Error(), "secret")
		assert.Contains(t, sanitized.Error(), "invalid redirect Location header")

		bare := errors.New(`failed to parse Location header "http://bad/?token=secret"`)
		sanitizedBare := SanitizeTransportError(bare)
		assert.NotContains(t, sanitizedBare.Error(), "secret")
		assert.Contains(t, sanitizedBare.Error(), "invalid redirect Location header")
	})
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}
