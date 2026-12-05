package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeneratePKCEAndState(t *testing.T) {
	pkce, err := GeneratePKCE()
	require.NoError(t, err)
	assert.Equal(t, "S256", pkce.Method)
	assert.Len(t, pkce.Verifier, 43)
	assert.NotContains(t, pkce.Verifier, "=")

	sum := sha256.Sum256([]byte(pkce.Verifier))
	expectedChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	assert.Equal(t, expectedChallenge, pkce.Challenge)

	state1, err := GenerateState()
	require.NoError(t, err)
	state2, err := GenerateState()
	require.NoError(t, err)
	assert.Len(t, state1, 43)
	assert.NotEqual(t, state1, state2)
}

func TestLoopbackListener_Success(t *testing.T) {
	ctx := t.Context()
	ln, err := StartLoopback(ctx, CallbackConfig{
		CallbackPath:  "/auth/callback",
		ExpectedState: "state-123",
		Timeout:       5 * time.Second,
	})
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	redirect := ln.RedirectURI()
	assert.True(t, strings.HasPrefix(redirect, "http://127.0.0.1:"), "must bind strictly to 127.0.0.1, got %s", redirect)
	assert.True(t, strings.HasSuffix(redirect, "/auth/callback"))

	errCh := make(chan error, 1)
	resCh := make(chan CallbackResult, 1)
	go func() {
		res, wErr := ln.Wait(ctx)
		resCh <- res
		errCh <- wErr
	}()

	// Non-matching path returns 404 without terminating Wait.
	u, err := url.Parse(redirect)
	require.NoError(t, err)
	resp404, err := http.Get("http://" + u.Host + "/other")
	require.NoError(t, err)
	_ = resp404.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp404.StatusCode)

	// Valid callback returns 200 and resolves Wait.
	resp, err := http.Get(redirect + "?code=auth-code-99&state=state-123&client_id=dyn-1")
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(body), "Authorization response received")

	require.NoError(t, <-errCh)
	res := <-resCh
	assert.Equal(t, "auth-code-99", res.Code)
	assert.Equal(t, "state-123", res.State)
	assert.Equal(t, "dyn-1", res.ClientID)
}

func TestLoopbackListener_OAuthErrorCheckedBeforeStateAndEscaped(t *testing.T) {
	ctx := t.Context()
	ln, err := StartLoopback(ctx, CallbackConfig{
		CallbackPath:        "/auth/callback",
		ExpectedState:       "expected-state",
		AllowStatelessError: true,
		Timeout:             5 * time.Second,
	})
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	errCh := make(chan error, 1)
	go func() {
		_, wErr := ln.Wait(ctx)
		errCh <- wErr
	}()

	// Provider omits state on access_denied and sends XSS payload in error_description.
	q := url.Values{
		"error":             {"access_denied"},
		"error_description": {"<script>alert(1)</script>"},
	}
	resp, err := http.Get(ln.RedirectURI() + "?" + q.Encode())
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.NotContains(t, string(body), "<script>")
	assert.Contains(t, string(body), "&lt;script&gt;alert(1)&lt;/script&gt;")

	waitErr := <-errCh
	var oauthErr *OAuthError
	require.ErrorAs(t, waitErr, &oauthErr)
	assert.Equal(t, "access_denied", oauthErr.Code)
	assert.Equal(t, "<script>alert(1)</script>", oauthErr.Description)
}

func TestLoopbackListener_StateMismatchAndMissingCode(t *testing.T) {
	t.Run("ignores wrong-state and uncorrelated error callbacks until valid callback arrives", func(t *testing.T) {
		ctx := t.Context()
		ln, err := StartLoopback(ctx, CallbackConfig{
			CallbackPath:  "/auth/callback",
			ExpectedState: "good-state",
			Timeout:       5 * time.Second,
		})
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		resCh := make(chan CallbackResult, 1)
		errCh := make(chan error, 1)
		go func() {
			res, wErr := ln.Wait(ctx)
			resCh <- res
			errCh <- wErr
		}()

		// Wrong state on normal callback returns 400 and does NOT abort Wait.
		resp, err := http.Get(ln.RedirectURI() + "?code=bad&state=wrong-state")
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

		// Wrong non-empty state on error callback returns 400 and does NOT abort Wait.
		respErr, err := http.Get(ln.RedirectURI() + "?error=access_denied&state=wrong-state")
		require.NoError(t, err)
		_ = respErr.Body.Close()
		assert.Equal(t, http.StatusBadRequest, respErr.StatusCode)

		// Valid callback still succeeds.
		respOK, err := http.Get(ln.RedirectURI() + "?code=valid-code&state=good-state")
		require.NoError(t, err)
		_ = respOK.Body.Close()
		assert.Equal(t, http.StatusOK, respOK.StatusCode)

		require.NoError(t, <-errCh)
		res := <-resCh
		assert.Equal(t, "valid-code", res.Code)
		assert.Equal(t, "good-state", res.State)
	})

	t.Run("stateless error rejected when AllowStatelessError is false", func(t *testing.T) {
		ctx := t.Context()
		ln, err := StartLoopback(ctx, CallbackConfig{
			CallbackPath:  "/auth/callback",
			ExpectedState: "good-state",
			Timeout:       5 * time.Second,
		})
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		resCh := make(chan CallbackResult, 1)
		errCh := make(chan error, 1)
		go func() {
			res, wErr := ln.Wait(ctx)
			resCh <- res
			errCh <- wErr
		}()

		respErr, err := http.Get(ln.RedirectURI() + "?error=access_denied")
		require.NoError(t, err)
		_ = respErr.Body.Close()
		assert.Equal(t, http.StatusBadRequest, respErr.StatusCode)

		respOK, err := http.Get(ln.RedirectURI() + "?code=ok-after&state=good-state")
		require.NoError(t, err)
		_ = respOK.Body.Close()
		assert.Equal(t, http.StatusOK, respOK.StatusCode)

		require.NoError(t, <-errCh)
		assert.Equal(t, "ok-after", (<-resCh).Code)
	})

	t.Run("missing code", func(t *testing.T) {
		ctx := t.Context()
		ln, err := StartLoopback(ctx, CallbackConfig{
			CallbackPath:  "/auth/callback",
			ExpectedState: "good-state",
			Timeout:       5 * time.Second,
		})
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		errCh := make(chan error, 1)
		go func() {
			_, wErr := ln.Wait(ctx)
			errCh <- wErr
		}()

		resp, err := http.Get(ln.RedirectURI() + "?state=good-state")
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		waitErr := <-errCh
		require.Error(t, waitErr)
		assert.Contains(t, waitErr.Error(), "missing authorization code")
	})

	t.Run("duplicate callback after claimed outcome returns 409 Conflict", func(t *testing.T) {
		ctx := t.Context()
		ln, err := StartLoopback(ctx, CallbackConfig{
			CallbackPath:  "/auth/callback",
			ExpectedState: "good-state",
			Timeout:       5 * time.Second,
		})
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		resp1, err := http.Get(ln.RedirectURI() + "?code=first-code&state=good-state")
		require.NoError(t, err)
		_ = resp1.Body.Close()
		assert.Equal(t, http.StatusOK, resp1.StatusCode)

		resp2, err := http.Get(ln.RedirectURI() + "?code=second-code&state=good-state")
		require.NoError(t, err)
		body2, err := io.ReadAll(resp2.Body)
		require.NoError(t, err)
		_ = resp2.Body.Close()
		assert.Equal(t, http.StatusConflict, resp2.StatusCode)
		assert.Contains(t, string(body2), "Sign-in already handled")

		respErr2, err := http.Get(ln.RedirectURI() + "?error=access_denied&state=good-state")
		require.NoError(t, err)
		_ = respErr2.Body.Close()
		assert.Equal(t, http.StatusConflict, respErr2.StatusCode)

		res, waitErr := ln.Wait(ctx)
		require.NoError(t, waitErr)
		assert.Equal(t, "first-code", res.Code)
	})
}

func TestLoopbackListener_TimeoutAndCancellation(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		ln, err := StartLoopback(t.Context(), CallbackConfig{
			Timeout: 30 * time.Millisecond,
		})
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		_, err = ln.Wait(t.Context())
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("context canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		ln, err := StartLoopback(ctx, CallbackConfig{Timeout: time.Second})
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		cancel()
		_, err = ln.Wait(ctx)
		assert.ErrorIs(t, err, context.Canceled)
	})
}

func TestValidateBrowserURL_AndOpenBrowser(t *testing.T) {
	_, err := validateBrowserURL("https://auth.openai.com/oauth/authorize?state=1")
	assert.NoError(t, err)
	_, err = validateBrowserURL("http://127.0.0.1:8080/callback")
	assert.NoError(t, err)
	_, err = validateBrowserURL("http://localhost:3000")
	assert.NoError(t, err)

	_, err = validateBrowserURL("http://example.com/phish")
	assert.Error(t, err)
	_, err = validateBrowserURL("file:///etc/passwd")
	assert.Error(t, err)
	_, err = validateBrowserURL("javascript:alert(1)")
	assert.Error(t, err)
	_, err = validateBrowserURL("https://user:pass@example.com/auth")
	assert.Error(t, err)
	_, err = validateBrowserURL("https://example.com/auth?q=a b")
	assert.Error(t, err)
	_, err = validateBrowserURL("https://:443/authorize")
	assert.Error(t, err)
	_, err = validateBrowserURL("")
	assert.Error(t, err)

	var calledCmd string
	var calledArgs []string
	err = openBrowserWithRunner(t.Context(), "https://openrouter.ai/auth", "darwin", func(_ context.Context, name string, args ...string) error {
		calledCmd = name
		calledArgs = args
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, "open", calledCmd)
	assert.Equal(t, []string{"https://openrouter.ai/auth"}, calledArgs)

	err = openBrowserWithRunner(t.Context(), "https://openrouter.ai/auth", "linux", func(_ context.Context, name string, args ...string) error {
		calledCmd = name
		calledArgs = args
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, "xdg-open", calledCmd)

	err = openBrowserWithRunner(t.Context(), "https://openrouter.ai/auth", "windows", func(_ context.Context, name string, args ...string) error {
		calledCmd = name
		calledArgs = args
		return errors.New("boom")
	})
	require.Error(t, err)
	assert.Equal(t, "rundll32", calledCmd)

	exe, err := os.Executable()
	require.NoError(t, err)
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, defaultCmdRunner(canceledCtx, exe, "-test.run=^$"), context.Canceled)
	if runErr := defaultCmdRunner(t.Context(), exe, "-test.run=^$"); runErr != nil {
		assert.ErrorIs(t, runErr, ErrBrowserLaunchUnconfirmed)
	}
	assert.NoError(t, defaultCmdRunnerWithGrace(t.Context(), 5*time.Second, exe, "-test.run=^$"))
}

func TestLoopbackListener_MethodPathErrorHTMLAndControlCharSanitization(t *testing.T) {
	ctx := t.Context()
	ln, err := StartLoopback(ctx, CallbackConfig{
		CallbackPath:  "/auth/cb",
		ExpectedState: "s1",
		ErrorHTML:     "<p>Custom error: %s</p>",
		Timeout:       5 * time.Second,
	})
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	// Wrong HTTP method -> 405.
	postResp, err := http.Post(ln.RedirectURI(), "text/plain", nil)
	require.NoError(t, err)
	_ = postResp.Body.Close()
	assert.Equal(t, http.StatusMethodNotAllowed, postResp.StatusCode)

	// Wrong path -> 404.
	wrongPathURL := strings.Replace(ln.RedirectURI(), "/auth/cb", "/other", 1)
	notFoundResp, err := http.Get(wrongPathURL)
	require.NoError(t, err)
	_ = notFoundResp.Body.Close()
	assert.Equal(t, http.StatusNotFound, notFoundResp.StatusCode)

	// State mismatch with Custom ErrorHTML escapes HTML meta characters.
	badStateResp, err := http.Get(ln.RedirectURI() + "?state=wrong&code=abc")
	require.NoError(t, err)
	body, err := io.ReadAll(badStateResp.Body)
	require.NoError(t, err)
	_ = badStateResp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, badStateResp.StatusCode)
	assert.Contains(t, string(body), "<p>Custom error: OAuth state mismatch; please restart sign-in.</p>")

	// OAuthError with HTML markup in description & control chars in code:
	// custom ErrorHTML template must HTML-escape the substituted message.
	errResp, err := http.Get(ln.RedirectURI() + "?error=access%0Ad_denied&error_description=%3Cscript%3Ealert(1)%3C/script%3E&state=s1")
	require.NoError(t, err)
	errBody, err := io.ReadAll(errResp.Body)
	require.NoError(t, err)
	_ = errResp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, errResp.StatusCode)
	assert.Contains(t, string(errBody), "&lt;script&gt;alert(1)&lt;/script&gt;")
	assert.NotContains(t, string(errBody), "<script>")

	_, waitErr := ln.Wait(ctx)
	require.Error(t, waitErr)
	var oauthErr *OAuthError
	require.ErrorAs(t, waitErr, &oauthErr)
	assert.Equal(t, "access d_denied", oauthErr.Code)
	assert.NotContains(t, oauthErr.Error(), "\n")
}

func TestLoopbackListener_ExternalCloseUnblocksWaitAndEncodedPathRoundTrip(t *testing.T) {
	t.Run("external Close immediately unblocks Wait with net.ErrClosed", func(t *testing.T) {
		ln, err := StartLoopback(t.Context(), CallbackConfig{
			CallbackPath: "/auth/callback",
			Timeout:      time.Minute,
		})
		require.NoError(t, err)

		errCh := make(chan error, 1)
		go func() {
			_, wErr := ln.Wait(t.Context())
			errCh <- wErr
		}()

		require.NoError(t, ln.Close())
		select {
		case wErr := <-errCh:
			assert.ErrorIs(t, wErr, net.ErrClosed)
		case <-time.After(2 * time.Second):
			t.Fatal("Wait did not unblock after external Close")
		}
	})

	t.Run("decoded CallbackPath with special characters round-trips through RedirectURI", func(t *testing.T) {
		ctx := t.Context()
		ln, err := StartLoopback(ctx, CallbackConfig{
			CallbackPath:  "/oauth%2Dcallback",
			ExpectedState: "s1",
			Timeout:       5 * time.Second,
		})
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		parsed, err := url.Parse(ln.RedirectURI())
		require.NoError(t, err)
		assert.Equal(t, "/oauth%2Dcallback", parsed.Path)

		resp, err := http.Get(ln.RedirectURI() + "?code=encoded-ok&state=s1")
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)

		res, err := ln.Wait(ctx)
		require.NoError(t, err)
		assert.Equal(t, "encoded-ok", res.Code)

		_, secondErr := ln.Wait(ctx)
		require.Error(t, secondErr)
		assert.Contains(t, secondErr.Error(), "once")
	})

	t.Run("immediate Close releases listener port", func(t *testing.T) {
		ln, err := StartLoopback(t.Context(), CallbackConfig{Timeout: time.Second})
		require.NoError(t, err)
		addr := ln.listener.Addr().String()
		require.NoError(t, ln.Close())
		conn, dialErr := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if conn != nil {
			_ = conn.Close()
		}
		assert.Error(t, dialErr)
	})

	t.Run("rejects dot segments in CallbackPath", func(t *testing.T) {
		for _, badPath := range []string{"/auth/../callback", "/./callback", ".."} {
			_, err := StartLoopback(t.Context(), CallbackConfig{CallbackPath: badPath})
			require.Error(t, err, "path %q should be rejected", badPath)
		}
	})

	t.Run("rejects duplicate callback query params without consuming flow", func(t *testing.T) {
		ctx := t.Context()
		ln, err := StartLoopback(ctx, CallbackConfig{
			CallbackPath:  "/auth/callback",
			ExpectedState: "s-dup",
			Timeout:       5 * time.Second,
		})
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		dupResp, err := http.Get(ln.RedirectURI() + "?code=first&code=second&state=s-dup")
		require.NoError(t, err)
		_ = dupResp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, dupResp.StatusCode)

		malformedResp, err := http.Get(ln.RedirectURI() + "?code=%ZZ&code=valid&state=s-dup")
		require.NoError(t, err)
		_ = malformedResp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, malformedResp.StatusCode)

		goodResp, err := http.Get(ln.RedirectURI() + "?code=trailing%20&state=s-dup")
		require.NoError(t, err)
		_ = goodResp.Body.Close()
		assert.Equal(t, http.StatusOK, goodResp.StatusCode)

		res, err := ln.Wait(ctx)
		require.NoError(t, err)
		assert.Equal(t, "trailing ", res.Code)
	})
}

func TestHelperSleepProcess(t *testing.T) {
	holdFile := os.Getenv("ITEMIZE_TEST_HOLD_FILE")
	if holdFile == "" {
		return
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(holdFile); errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestDefaultCmdRunnerWithGrace_ReturnsUnconfirmedWhenProcessStaysAlive(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	holdFile := filepath.Join(t.TempDir(), "hold-browser-helper")
	require.NoError(t, os.WriteFile(holdFile, []byte("hold"), 0o600))
	t.Cleanup(func() { _ = os.Remove(holdFile) })
	t.Setenv("ITEMIZE_TEST_HOLD_FILE", holdFile)

	err = defaultCmdRunnerWithGrace(t.Context(), 5*time.Millisecond, exe, "-test.run=^TestHelperSleepProcess$")
	assert.ErrorIs(t, err, ErrBrowserLaunchUnconfirmed)
	_ = os.Remove(holdFile)
}
