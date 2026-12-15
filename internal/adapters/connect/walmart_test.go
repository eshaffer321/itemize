package connect

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/browserauth"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	walmartclient "github.com/eshaffer321/walmart-client-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWalmartConnector_BrowserFlowHarvestsValidatesAndPersistsAtomic0600(t *testing.T) {
	home := testenv.Isolate(t)
	now := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
	future := float64(now.Add(24 * time.Hour).Unix())
	expired := float64(now.Add(-1 * time.Hour).Unix())

	fakeSess := newFakeBrowserSession(
		browserauth.BrowserVersion{
			Product:   "Chrome/152.0.7977.65",
			UserAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/152.0.0.0 Safari/537.36",
		},
		// Step 1: redirected to identity.walmart.com login/OTP (must wait).
		fakePollStep{
			targets: []browserauth.TargetInfo{
				{Type: "page", URL: "https://identity.walmart.com/account/verifyitsyou"},
			},
		},
		// Step 2: Walmart blocked/login route (must wait).
		fakePollStep{
			targets: []browserauth.TargetInfo{
				{Type: "page", URL: "https://www.walmart.com/blocked"},
			},
		},
		// Step 3: landed on orders, but auth cookie not settled yet.
		fakePollStep{
			targets: []browserauth.TargetInfo{
				{Type: "page", URL: "https://www.walmart.com/orders"},
			},
			cookies: []browserauth.Cookie{
				{Name: "CID", Value: "cid-secret", Domain: ".www.walmart.com", Path: "/", Expires: future},
				{Name: "SPID", Value: "spid-secret", Domain: ".www.walmart.com", Path: "/", Expires: future, HTTPOnly: true},
			},
		},
		// Step 4: full authenticated session + competing domains/paths/expired cookies.
		fakePollStep{
			targets: []browserauth.TargetInfo{
				{Type: "page", URL: "https://www.walmart.com/orders"},
			},
			cookies: []browserauth.Cookie{
				{Name: "CID", Value: "cid-apex-must-ignore", Domain: "walmart.com", Path: "/", Expires: future},
				{Name: "CID", Value: "cid-root", Domain: ".walmart.com", Path: "/", Expires: future},
				{Name: "CID", Value: "cid-www-wins", Domain: "www.walmart.com", Path: "/", Expires: future},
				{Name: "SPID", Value: "spid-secret", Domain: ".www.walmart.com", Path: "/", Expires: future, HTTPOnly: true},
				{Name: "auth", Value: "auth-token==", Domain: ".www.walmart.com", Path: "/", Expires: future, HTTPOnly: true},
				{Name: "auth", Value: "auth-history-only-must-ignore", Domain: "www.walmart.com", Path: "/orchestra/cph", Expires: future, HTTPOnly: true},
				{Name: "auth", Value: "auth-account-scoped", Domain: "www.walmart.com", Path: "/account", Expires: future, HTTPOnly: true},
				{Name: "orch_shared", Value: "orch-ok", Domain: ".walmart.com", Path: "/orchestra/", Expires: future},
				{Name: "apex_only", Value: "apex-ignored", Domain: "walmart.com", Path: "/", Expires: future},
				{Name: "customer", Value: "cust-1", Domain: ".www.walmart.com", Path: "/", Expires: future},
				{Name: "_px3", Value: "px3-val", Domain: ".walmart.com", Path: "/", Expires: future},
				{Name: "ak_bmsc", Value: "ak-val", Domain: ".walmart.com", Path: "/", Expires: future},
				{Name: "expired_cookie", Value: "stale", Domain: ".walmart.com", Path: "/", Expires: expired},
				{Name: "identity_only", Value: "id-val", Domain: "identity.walmart.com", Path: "/", Expires: future},
				{Name: "beacon_only", Value: "b-val", Domain: "b.www.walmart.com", Path: "/", Expires: future},
				{Name: "other_site", Value: "nope", Domain: ".example.com", Path: "/", Expires: future},
			},
		},
	)

	var gotLaunchOpts browserauth.LaunchOptions
	var validatedSnap *walmartCookieSnapshot
	conn := NewWalmartConnector(discardLogger())
	conn.pollInterval = time.Millisecond
	conn.goos = "darwin"
	conn.now = func() time.Time { return now }
	conn.launchBrowser = func(_ context.Context, opts browserauth.LaunchOptions) (browserSession, error) {
		gotLaunchOpts = opts
		return fakeSess, nil
	}
	conn.validateSnapshot = func(_ context.Context, snap *walmartCookieSnapshot) (int, error) {
		validatedSnap = snap
		return 4, nil
	}

	svc := appconnect.NewService(discardLogger())
	svc.Register(conn)

	// Disconnected before connect.
	st, err := conn.Status(t.Context())
	require.NoError(t, err)
	assert.False(t, st.Connected)

	var states []string
	snap, err := svc.Start(t.Context(), appconnect.Request{
		Target: TargetWalmart,
		OnStatus: func(ev appconnect.StatusEvent) {
			states = append(states, ev.State)
		},
	})
	require.NoError(t, err)
	summary, err := svc.Wait(t.Context(), snap.ID)
	require.NoError(t, err)

	// Ephemeral profile targeting Walmart orders.
	assert.True(t, gotLaunchOpts.Ephemeral)
	assert.Empty(t, gotLaunchOpts.ProfileDir)
	assert.Equal(t, walmartOrdersURL, gotLaunchOpts.StartURL)
	assert.True(t, fakeSess.closed.Load(), "ephemeral browser must close before returning")
	assert.Contains(t, states, appconnect.StateStarting)
	assert.Contains(t, states, appconnect.StateWaitingForLogin)
	assert.Contains(t, states, appconnect.StateValidating)
	assert.Contains(t, states, appconnect.StateCommitting)
	assert.Contains(t, states, appconnect.StateCompleted)

	// Verify saved file exists with 0600 permissions and loads cleanly in walmart-client-go.
	expectedPath := filepath.Join(home, ".walmart-api", "cookies.json")
	require.NotNil(t, summary)
	assert.Equal(t, TargetWalmart, summary.Target)
	assert.Equal(t, "file", summary.StorageBackend)
	assert.Equal(t, expectedPath, summary.StorageLocation)
	assert.Equal(t, 7, summary.Details["cookies"])
	assert.Equal(t, 4, summary.Details["orders_checked"])

	info, err := os.Stat(expectedPath)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	require.NotNil(t, validatedSnap)
	rawBytes, err := os.ReadFile(expectedPath)
	require.NoError(t, err)
	var diskSnap walmartCookieSnapshot
	require.NoError(t, json.Unmarshal(rawBytes, &diskSnap))
	require.NotNil(t, diskSnap.RequestProfile)
	assert.Equal(t, `"Chromium";v="152", "Not A(Brand";v="24"`, diskSnap.RequestProfile.Headers["sec-ch-ua"])
	assert.Equal(t, "?0", diskSnap.RequestProfile.Headers["sec-ch-ua-mobile"])
	assert.Equal(t, `"macOS"`, diskSnap.RequestProfile.Headers["sec-ch-ua-platform"])
	assert.Contains(t, diskSnap.RequestProfile.Headers["user-agent"], "Chrome/152.0.0.0")
	assert.NotContains(t, diskSnap.RequestProfile.Headers["user-agent"], "HeadlessChrome")
	assert.NotContains(t, diskSnap.RequestProfile.Headers, "cookie")

	// Round-trip through the real walmart-client-go/v2 SDK loader.
	client, err := walmartclient.NewWalmartClient(walmartclient.ClientConfig{
		CookieDir:  filepath.Dir(expectedPath),
		CookieFile: expectedPath,
		AutoSave:   false,
	})
	require.NoError(t, err)
	assert.Equal(t, 7, client.CookieCount())
	exported := client.ExportCookies()
	assert.Equal(t, "cid-www-wins", exported["CID"], "www.walmart.com must outrank .walmart.com")
	assert.Equal(t, "spid-secret", exported["SPID"])
	assert.Equal(t, "auth-token==", exported["auth"], "/orchestra/cph and /account-scoped auth must not shadow root / auth")
	assert.Equal(t, "orch-ok", exported["orch_shared"], "/orchestra/ matches both PurchaseHistoryV2 and getOrder")
	assert.Equal(t, "px3-val", exported["_px3"])
	assert.Equal(t, "ak-val", exported["ak_bmsc"])
	assert.NotContains(t, exported, "apex_only", "host-only walmart.com cookie is not sent to www.walmart.com")
	assert.NotContains(t, exported, "expired_cookie")
	assert.NotContains(t, exported, "identity_only")
	assert.NotContains(t, exported, "beacon_only")
	assert.NotContains(t, exported, "other_site")

	// Status reports connected, and Disconnect cleanly removes the cookie file.
	st, err = conn.Status(t.Context())
	require.NoError(t, err)
	assert.True(t, st.Connected)
	assert.Equal(t, "file", st.Source)

	discSummary, err := svc.Disconnect(t.Context(), TargetWalmart, "")
	require.NoError(t, err)
	require.NotNil(t, discSummary)
	assert.Equal(t, TargetWalmart, discSummary.Target)
	assert.Equal(t, expectedPath, discSummary.StorageLocation)

	_, statErr := os.Stat(expectedPath)
	assert.True(t, errors.Is(statErr, os.ErrNotExist))

	st, err = conn.Status(t.Context())
	require.NoError(t, err)
	assert.False(t, st.Connected)
}

func TestWalmartConnector_ValidationRetryResetAndFailure(t *testing.T) {
	t.Run("resets failedAttempts when cookies change and succeeds once session settles", func(t *testing.T) {
		home := testenv.Isolate(t)
		now := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
		future := float64(now.Add(24 * time.Hour).Unix())

		step1 := fakePollStep{
			targets: []browserauth.TargetInfo{{Type: "page", URL: "https://www.walmart.com/orders"}},
			cookies: []browserauth.Cookie{
				{Name: "CID", Value: "c1", Domain: ".www.walmart.com", Path: "/", Expires: future},
				{Name: "SPID", Value: "s1", Domain: ".www.walmart.com", Path: "/", Expires: future},
				{Name: "auth", Value: "a1", Domain: ".www.walmart.com", Path: "/", Expires: future},
			},
		}
		step2 := fakePollStep{
			targets: []browserauth.TargetInfo{{Type: "page", URL: "https://www.walmart.com/orders"}},
			cookies: []browserauth.Cookie{
				{Name: "CID", Value: "c1", Domain: ".www.walmart.com", Path: "/", Expires: future},
				{Name: "SPID", Value: "s1", Domain: ".www.walmart.com", Path: "/", Expires: future},
				{Name: "auth", Value: "a1", Domain: ".www.walmart.com", Path: "/", Expires: future},
				{Name: "_px3", Value: "px-settled", Domain: ".walmart.com", Path: "/", Expires: future},
			},
		}
		// Initial snapshot fails twice (2/3); changed snapshot fails once (would hit 3/3
		// and abort if failedAttempts did not reset on snapshot change), then succeeds.
		fakeSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			step1, step1, step2, step2,
		)

		attempts := 0
		conn := NewWalmartConnector(discardLogger())
		conn.pollInterval = time.Millisecond
		conn.now = func() time.Time { return now }
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return fakeSess, nil
		}
		conn.validateSnapshot = func(_ context.Context, _ *walmartCookieSnapshot) (int, error) {
			attempts++
			if attempts <= 3 {
				return 0, walmartclient.ErrBotChallenge
			}
			return 2, nil
		}

		var messages []string
		summary, err := conn.Connect(
			t.Context(),
			appconnect.Request{Target: TargetWalmart},
			func(_, msg string) { messages = append(messages, msg) },
			func(fn func(context.Context) error) error { return fn(t.Context()) },
		)
		require.NoError(t, err)
		require.NotNil(t, summary)
		assert.Equal(t, 4, attempts)
		assert.Contains(t, messages, "Waiting for Walmart session to settle...")
		assert.FileExists(t, filepath.Join(home, ".walmart-api", "cookies.json"))
	})

	t.Run("fails after maxWalmartValRetries preserving ErrBotChallenge and existing cookies.json", func(t *testing.T) {
		home := testenv.Isolate(t)
		existingPath := filepath.Join(home, ".walmart-api", "cookies.json")
		existingContent := []byte("{\"cookies\":{\"CID\":{\"value\":\"existing-good\"}}}\n")
		require.NoError(t, os.MkdirAll(filepath.Dir(existingPath), 0o700))
		require.NoError(t, os.WriteFile(existingPath, existingContent, 0o600))

		now := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
		future := float64(now.Add(24 * time.Hour).Unix())

		fakeSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			fakePollStep{
				targets: []browserauth.TargetInfo{{Type: "page", URL: "https://www.walmart.com/orders"}},
				cookies: []browserauth.Cookie{
					{Name: "CID", Value: "secret-cid", Domain: ".www.walmart.com", Path: "/", Expires: future},
					{Name: "SPID", Value: "secret-spid", Domain: ".www.walmart.com", Path: "/", Expires: future},
					{Name: "auth", Value: "secret-auth", Domain: ".www.walmart.com", Path: "/", Expires: future},
				},
			},
		)

		attempts := 0
		conn := NewWalmartConnector(discardLogger())
		conn.pollInterval = time.Millisecond
		conn.now = func() time.Time { return now }
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return fakeSess, nil
		}
		conn.validateSnapshot = func(_ context.Context, _ *walmartCookieSnapshot) (int, error) {
			attempts++
			return 0, walmartclient.ErrBotChallenge
		}

		commitCalled := false
		_, err := conn.Connect(
			t.Context(),
			appconnect.Request{Target: TargetWalmart},
			func(_, _ string) {},
			func(fn func(context.Context) error) error {
				commitCalled = true
				return fn(t.Context())
			},
		)
		require.Error(t, err)
		assert.ErrorIs(t, err, walmartclient.ErrBotChallenge)
		assert.Equal(t, maxWalmartValRetries, attempts)
		assert.False(t, commitCalled)
		assert.NotContains(t, err.Error(), "secret-cid")
		assert.NotContains(t, err.Error(), "secret-spid")
		assert.NotContains(t, err.Error(), "secret-auth")

		preserved, readErr := os.ReadFile(existingPath)
		require.NoError(t, readErr)
		assert.Equal(t, existingContent, preserved, "failed browser validation must not overwrite pre-existing cookies.json")
	})
}

func TestWalmartConnector_BrowserClosureCancellationAndUnsupportedOS(t *testing.T) {
	t.Run("browser closed mid-login returns ErrBrowserClosed", func(t *testing.T) {
		_ = testenv.Isolate(t)
		fakeSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			fakePollStep{closeNow: true},
		)
		conn := NewWalmartConnector(discardLogger())
		conn.pollInterval = time.Millisecond
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return fakeSess, nil
		}

		_, err := conn.Connect(
			t.Context(),
			appconnect.Request{Target: TargetWalmart},
			func(_, _ string) {},
			func(fn func(context.Context) error) error { return fn(t.Context()) },
		)
		require.Error(t, err)
		assert.ErrorIs(t, err, browserauth.ErrBrowserClosed)
	})

	t.Run("transport closed stops polling immediately", func(t *testing.T) {
		_ = testenv.Isolate(t)
		fakeSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			fakePollStep{targetsErr: browserauth.ErrTransportClosed},
		)
		conn := NewWalmartConnector(discardLogger())
		conn.pollInterval = time.Millisecond
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return fakeSess, nil
		}

		_, err := conn.Connect(
			t.Context(),
			appconnect.Request{Target: TargetWalmart},
			func(_, _ string) {},
			func(fn func(context.Context) error) error { return fn(t.Context()) },
		)
		require.Error(t, err)
		assert.ErrorIs(t, err, browserauth.ErrTransportClosed)
	})

	t.Run("unsupported OS points user to walmart -paste fallback", func(t *testing.T) {
		_ = testenv.Isolate(t)
		conn := NewWalmartConnector(discardLogger())
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return nil, browserauth.ErrBrowserUnsupported
		}

		_, err := conn.Connect(
			t.Context(),
			appconnect.Request{Target: TargetWalmart},
			func(_, _ string) {},
			func(fn func(context.Context) error) error { return fn(t.Context()) },
		)
		require.Error(t, err)
		assert.ErrorIs(t, err, browserauth.ErrBrowserUnsupported)
		assert.Contains(t, err.Error(), "itemize connect walmart -paste")
	})

	t.Run("aborted commit never writes cookies.json", func(t *testing.T) {
		home := testenv.Isolate(t)
		conn := NewWalmartConnector(discardLogger())
		conn.validateSnapshot = func(_ context.Context, _ *walmartCookieSnapshot) (int, error) {
			return 1, nil
		}

		_, err := conn.Connect(
			t.Context(),
			appconnect.Request{
				Target:     TargetWalmart,
				PasteInput: "CID=c1; SPID=s1; auth=a1",
			},
			func(_, _ string) {},
			func(_ func(context.Context) error) error { return context.Canceled },
		)
		require.ErrorIs(t, err, context.Canceled)
		_, statErr := os.Stat(filepath.Join(home, ".walmart-api", "cookies.json"))
		assert.True(t, errors.Is(statErr, os.ErrNotExist))
	})
}

func TestWalmartConnector_PasteParsingAndValidation(t *testing.T) {
	now := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
	validHash := "0d0e73dcfbe4c7a4cb6c8ce929e5b9a8b3e731e4bac81969eed76dbdab28b0d2"

	t.Run("DevTools multiline Copy as cURL with -b, allowlisted headers, and getOrder hash", func(t *testing.T) {
		home := testenv.Isolate(t)
		curlCmd := "curl 'https://www.walmart.com/orchestra/orders/graphql/getOrder/" + validHash + "?variables=%7B%7D' \\\n" +
			"  -H 'accept: application/json' \\\n" +
			"  -H 'authorization: Bearer never-save-me' \\\n" +
			"  -H 'user-agent: Mozilla/5.0 Chrome/152.0.0.0' \\\n" +
			"  -H 'sec-ch-ua: \"Chromium\";v=\"152\"' \\\n" +
			"  -H 'sec-ch-ua-platform: \"macOS\"' \\\n" +
			"  -H 'x-o-platform-version: usweb-1.290.0-abc' \\\n" +
			"  -H 'device_profile_ref_id: dev-ref-1' \\\n" +
			"  -b $'CID=cid-1; SPID=spid=with=eq; auth=auth\\x3dtoken; _px3=px-val'"

		conn := NewWalmartConnector(discardLogger())
		conn.now = func() time.Time { return now }
		conn.validateSnapshot = func(_ context.Context, snap *walmartCookieSnapshot) (int, error) {
			require.NotNil(t, snap.RequestProfile)
			assert.Equal(t, validHash, snap.RequestProfile.GetOrderHash)
			assert.Equal(t, "usweb-1.290.0-abc", snap.RequestProfile.Headers["x-o-platform-version"])
			assert.Equal(t, "dev-ref-1", snap.RequestProfile.Headers["device_profile_ref_id"])
			assert.NotContains(t, snap.RequestProfile.Headers, "authorization")
			assert.NotContains(t, snap.RequestProfile.Headers, "cookie")
			return 3, nil
		}

		summary, err := conn.Connect(
			t.Context(),
			appconnect.Request{Target: TargetWalmart, PasteInput: curlCmd},
			func(_, _ string) {},
			func(fn func(context.Context) error) error { return fn(t.Context()) },
		)
		require.NoError(t, err)
		require.NotNil(t, summary)
		assert.Equal(t, 4, summary.Details["cookies"])
		assert.Equal(t, 3, summary.Details["orders_checked"])

		cookiePath := filepath.Join(home, ".walmart-api", "cookies.json")
		client, err := walmartclient.NewWalmartClient(walmartclient.ClientConfig{
			CookieDir:  filepath.Dir(cookiePath),
			CookieFile: cookiePath,
			AutoSave:   false,
		})
		require.NoError(t, err)
		exported := client.ExportCookies()
		assert.Equal(t, "cid-1", exported["CID"])
		assert.Equal(t, "spid=with=eq", exported["SPID"])
		assert.Equal(t, "auth=token", exported["auth"])
		assert.Equal(t, "px-val", exported["_px3"])
	})

	t.Run("cURL with -H cookie, --url, -A user-agent, and ignored value flags", func(t *testing.T) {
		curlCmd := `curl -X GET -e "https://www.walmart.com/orders" --url="https://www.walmart.com/orchestra/orders/graphql/getOrder/` + validHash + `?v=1" -A "Mozilla/5.0 Custom" --header="Cookie: CID=c2; SPID=s2; auth=a2"`
		snap, err := ParseWalmartPasteInput(curlCmd, now)
		require.NoError(t, err)
		require.NotNil(t, snap.RequestProfile)
		assert.Equal(t, validHash, snap.RequestProfile.GetOrderHash)
		assert.Equal(t, "Mozilla/5.0 Custom", snap.RequestProfile.Headers["user-agent"])
		assert.Equal(t, "curl", snap.Cookies["CID"].Source)
		assert.True(t, snap.Cookies["CID"].Essential)
		assert.True(t, snap.Cookies["SPID"].Essential)
		assert.True(t, snap.Cookies["auth"].Essential)

		curlLong := `curl --url 'https://www.walmart.com/orchestra/orders/graphql/getOrder/` + validHash + `' --user-agent='Mozilla/5.0 Long' -b cookies.txt --cookie='CID=c9; SPID=s9; auth=a9'`
		snapLong, err := ParseWalmartPasteInput(curlLong, now)
		require.NoError(t, err)
		require.NotNil(t, snapLong.RequestProfile)
		assert.Equal(t, validHash, snapLong.RequestProfile.GetOrderHash)
		assert.Equal(t, "Mozilla/5.0 Long", snapLong.RequestProfile.Headers["user-agent"])
		assert.Equal(t, "c9", snapLong.Cookies["CID"].Value)

		// Non-Walmart URL must not populate GetOrderHash.
		curlForeign := `curl 'https://evil.example/orchestra/orders/graphql/getOrder/` + validHash + `' -b 'CID=c; SPID=s; auth=a'`
		snapForeign, err := ParseWalmartPasteInput(curlForeign, now)
		require.NoError(t, err)
		assert.Nil(t, snapForeign.RequestProfile)

		// Windows PowerShell curl.exe with bash-style single quotes is accepted for both Walmart and Monarch.
		curlExe := `C:\Windows\System32\curl.exe 'https://www.walmart.com/orders' -b 'CID=ce; SPID=se; auth=ae'`
		snapExe, err := ParseWalmartPasteInput(curlExe, now)
		require.NoError(t, err)
		assert.Equal(t, "ce", snapExe.Cookies["CID"].Value)

		monExe1, err := ParseMonarchPasteInput(`curl.exe 'https://api.monarch.com/graphql' -b 'session_id=mon1; csrftoken=ct1'`)
		require.NoError(t, err)
		assert.Equal(t, "session_id=mon1; csrftoken=ct1", monExe1)

		monExe2, err := ParseMonarchPasteInput(`C:\Windows\System32\curl.exe 'https://api.monarch.com/graphql' -H 'cookie: session_id=mon2; csrftoken=ct2'`)
		require.NoError(t, err)
		assert.Equal(t, "session_id=mon2; csrftoken=ct2", monExe2)

		monExe3, err := ParseMonarchPasteInput(`/usr/bin/curl.exe 'https://api.monarch.com/graphql' -b 'session_id=mon3'`)
		require.NoError(t, err)
		assert.Equal(t, "session_id=mon3", monExe3)

		// Quoted literal `^"` inside Bash --data-raw must NOT trip Windows cmd detection.
		bashQuotedCaret := `curl 'https://www.walmart.com/orders' --data-raw '{"pattern":"^"}' -b 'CID=qc; SPID=qs; auth=qa'`
		snapQuotedCaret, err := ParseWalmartPasteInput(bashQuotedCaret, now)
		require.NoError(t, err)
		assert.Equal(t, "qc", snapQuotedCaret.Cookies["CID"].Value)

		monQuotedCaret, err := ParseMonarchPasteInput(`curl 'https://api.monarch.com/graphql' --data-raw '{"pattern":"^"}' -H 'cookie: session_id=mq; csrftoken=mt'`)
		require.NoError(t, err)
		assert.Equal(t, "session_id=mq; csrftoken=mt", monQuotedCaret)

		// Windows Chrome/Edge "Copy as cURL (cmd)" caret-escaped syntax and caret continuations give an actionable error.
		curlCmdWin := "curl ^\"https://www.walmart.com/orders^\" ^\r\n  -b ^\"CID=c; SPID=s; auth=a^\""
		_, err = ParseWalmartPasteInput(curlCmdWin, now)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Copy as cURL (bash)")

		curlCmdCont := "curl \"https://www.walmart.com/orders\" ^\n  -b \"CID=c; SPID=s; auth=a\""
		_, err = ParseWalmartPasteInput(curlCmdCont, now)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Copy as cURL (bash)")

		_, monErr := ParseMonarchPasteInput("curl ^\"https://api.monarch.com/graphql^\" -b ^\"session_id=abc^\"")
		require.Error(t, monErr)
		assert.Contains(t, monErr.Error(), "Copy as cURL (bash)")
	})

	t.Run("paste cancellation returns ctx.Err and failed validation preserves pre-existing cookies.json", func(t *testing.T) {
		home := testenv.Isolate(t)
		existingPath := filepath.Join(home, ".walmart-api", "cookies.json")
		existingContent := []byte("{\"cookies\":{\"CID\":{\"value\":\"keep-existing\"}}}\n")
		require.NoError(t, os.MkdirAll(filepath.Dir(existingPath), 0o700))
		require.NoError(t, os.WriteFile(existingPath, existingContent, 0o600))

		cancelCtx, cancel := context.WithCancel(t.Context())
		conn := NewWalmartConnector(discardLogger())
		conn.validateSnapshot = func(_ context.Context, _ *walmartCookieSnapshot) (int, error) {
			cancel()
			return 0, errors.New("request failed: context canceled")
		}
		_, err := conn.Connect(
			cancelCtx,
			appconnect.Request{Target: TargetWalmart, PasteInput: "CID=c; SPID=s; auth=a"},
			func(_, _ string) {},
			func(fn func(context.Context) error) error { return fn(t.Context()) },
		)
		assert.ErrorIs(t, err, context.Canceled)
		assert.NotContains(t, err.Error(), "walmart rejected")

		conn.validateSnapshot = func(_ context.Context, _ *walmartCookieSnapshot) (int, error) {
			return 0, walmartclient.ErrBotChallenge
		}
		_, err = conn.Connect(
			t.Context(),
			appconnect.Request{Target: TargetWalmart, PasteInput: "CID=c; SPID=s; auth=a"},
			func(_, _ string) {},
			func(fn func(context.Context) error) error { return fn(t.Context()) },
		)
		assert.ErrorIs(t, err, walmartclient.ErrBotChallenge)
		preserved, readErr := os.ReadFile(existingPath)
		require.NoError(t, readErr)
		assert.Equal(t, existingContent, preserved)
	})

	t.Run("raw Cookie header accepted", func(t *testing.T) {
		snap, err := ParseWalmartPasteInput("Cookie: CID=c3; SPID=s3; auth=a3==; extra=x", now)
		require.NoError(t, err)
		assert.Len(t, snap.Cookies, 4)
		assert.Equal(t, "a3==", snap.Cookies["auth"].Value)
		assert.Equal(t, "paste", snap.Cookies["CID"].Source)
		assert.False(t, snap.Cookies["extra"].Essential)
	})

	t.Run("rejects malformed, missing-required, CRLF, oversized, and -paste + -browser inputs", func(t *testing.T) {
		_, err := ParseWalmartPasteInput("   ", now)
		require.Error(t, err)

		_, err = ParseWalmartPasteInput(strings.Repeat("a", MaxPasteBytes+1), now)
		require.Error(t, err)

		_, err = ParseWalmartPasteInput("CID=secret-cid; SPID=secret-spid", now)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "auth")
		assert.NotContains(t, err.Error(), "secret-cid")
		assert.NotContains(t, err.Error(), "secret-spid")

		_, err = ParseWalmartPasteInput("CID=c1; SPID=s1; auth=a1\r\nX-Injected: 1", now)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "CR/LF")

		_, err = ParseWalmartPasteInput(`curl 'https://www.walmart.com/orders' -H $'user-agent: bad\r\nheader' -b 'CID=c; SPID=s; auth=a'`, now)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "CR/LF")

		_, err = ParseWalmartPasteInput(`curl 'https://www.walmart.com/orders' -H 'accept: application/json'`, now)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no Cookie header")

		conn := NewWalmartConnector(discardLogger())
		_, err = conn.Connect(
			t.Context(),
			appconnect.Request{Target: TargetWalmart, PasteInput: "CID=c; SPID=s; auth=a", BrowserPath: "/bin/chrome"},
			func(_, _ string) {},
			func(fn func(context.Context) error) error { return fn(t.Context()) },
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot combine -paste with -browser")
	})
}

func TestWalmartConnector_AccountValidationSymlinkSafetyAndLeases(t *testing.T) {
	t.Run("rejects non-empty -account on NormalizeAccount and Disconnect", func(t *testing.T) {
		conn := NewWalmartConnector(discardLogger())
		assert.False(t, conn.Descriptor().SupportsAccounts)
		assert.True(t, conn.Descriptor().SupportsPaste)

		acct, err := conn.NormalizeAccount(appconnect.Request{Target: TargetWalmart})
		require.NoError(t, err)
		assert.Empty(t, acct)

		_, err = conn.NormalizeAccount(appconnect.Request{Target: TargetWalmart, Account: "wife"})
		assert.ErrorIs(t, err, appconnect.ErrAccountUnsupported)

		_, err = conn.Disconnect(t.Context(), "wife")
		assert.ErrorIs(t, err, appconnect.ErrAccountUnsupported)
	})

	t.Run("Disconnect returns ErrNotConnected without creating missing parent directory", func(t *testing.T) {
		home := testenv.Isolate(t)
		walmartDir := filepath.Join(home, ".walmart-api")
		conn := NewWalmartConnector(discardLogger())

		_, err := conn.Disconnect(t.Context(), "")
		assert.ErrorIs(t, err, appconnect.ErrNotConnected)

		_, statErr := os.Stat(walmartDir)
		assert.True(t, errors.Is(statErr, os.ErrNotExist), "Disconnect must not create ~/.walmart-api when absent")
	})

	t.Run("refuses symlink destination on write and symlink/dir on Disconnect", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX symlinks not portable on Windows")
		}
		home := testenv.Isolate(t)
		walmartDir := filepath.Join(home, ".walmart-api")
		require.NoError(t, os.MkdirAll(walmartDir, 0o700))

		victimDir := t.TempDir()
		victim := filepath.Join(victimDir, "victim.txt")
		require.NoError(t, os.WriteFile(victim, []byte("keep-me"), 0o600))
		cookiePath := filepath.Join(walmartDir, "cookies.json")
		require.NoError(t, os.Symlink(victim, cookiePath))

		// Lock target dir read-only so Disconnect would fail with EACCES if
		// acquireResourceLease mistakenly followed the symlink leaf.
		require.NoError(t, os.Chmod(victimDir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(victimDir, 0o700) })

		err := replaceWalmartCookieSnapshot(cookiePath, &walmartCookieSnapshot{
			Cookies: map[string]*walmartCookieEntry{"CID": {Value: "c"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "symlink")

		conn := NewWalmartConnector(discardLogger())
		_, stErr := conn.Status(t.Context())
		require.ErrorIs(t, stErr, ErrWalmartCookieSymlink)
		assert.Contains(t, stErr.Error(), "remove or move")

		_, err = conn.Disconnect(t.Context(), "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "symlink")
		_, lockInTargetErr := os.Stat(filepath.Join(victimDir, ".itemize-locks"))
		assert.True(t, errors.Is(lockInTargetErr, os.ErrNotExist), "lease must be placed beside the link, never beside the symlink target")

		got, readErr := os.ReadFile(victim)
		require.NoError(t, readErr)
		assert.Equal(t, "keep-me", string(got))

		// Directory at cookies.json path is also refused.
		require.NoError(t, os.Remove(cookiePath))
		require.NoError(t, os.MkdirAll(cookiePath, 0o700))
		_, err = conn.Disconnect(t.Context(), "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "non-regular")
	})

	t.Run("InspectWalmartCookieFile and ReadWalmartCookieSnapshot enforce boundary invariants", func(t *testing.T) {
		dir := t.TempDir()

		// Missing
		_, err := ReadWalmartCookieSnapshot(filepath.Join(dir, "missing.json"))
		assert.ErrorIs(t, err, ErrWalmartCookieNotFound)

		// Empty
		emptyPath := filepath.Join(dir, "empty.json")
		require.NoError(t, os.WriteFile(emptyPath, nil, 0o600))
		_, err = ReadWalmartCookieSnapshot(emptyPath)
		assert.ErrorIs(t, err, ErrWalmartCookieEmpty)

		// Directory
		dirPath := filepath.Join(dir, "as-dir")
		require.NoError(t, os.MkdirAll(dirPath, 0o700))
		_, err = ReadWalmartCookieSnapshot(dirPath)
		assert.ErrorIs(t, err, ErrWalmartCookieNonRegular)

		// Exactly MaxWalmartCookieFileBytes (4 MiB) -> accepted
		exactPath := filepath.Join(dir, "exact.json")
		exactData := make([]byte, MaxWalmartCookieFileBytes)
		for i := range exactData {
			exactData[i] = ' '
		}
		copy(exactData, `{"cookies":{}}`)
		require.NoError(t, os.WriteFile(exactPath, exactData, 0o600))
		gotExact, err := ReadWalmartCookieSnapshot(exactPath)
		require.NoError(t, err)
		assert.Len(t, gotExact, MaxWalmartCookieFileBytes)

		// MaxWalmartCookieFileBytes + 1 -> rejected
		overPath := filepath.Join(dir, "over.json")
		overData := append(exactData, ' ')
		require.NoError(t, os.WriteFile(overPath, overData, 0o600))
		_, err = ReadWalmartCookieSnapshot(overPath)
		assert.ErrorIs(t, err, ErrWalmartCookieTooLarge)
	})

	t.Run("cross-process lease blocks concurrent connect and disconnect", func(t *testing.T) {
		home := testenv.Isolate(t)
		cookiePath := filepath.Join(home, ".walmart-api", "cookies.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(cookiePath), 0o700))
		require.NoError(t, os.WriteFile(cookiePath, []byte(`{"cookies":{}}`), 0o600))

		lease, err := acquireResourceLease(TargetWalmart, cookiePath, "connect walmart")
		require.NoError(t, err)
		defer lease.Release()

		conn := NewWalmartConnector(discardLogger())
		_, err = conn.Connect(
			t.Context(),
			appconnect.Request{Target: TargetWalmart, PasteInput: "CID=c; SPID=s; auth=a"},
			func(_, _ string) {},
			func(fn func(context.Context) error) error { return fn(t.Context()) },
		)
		assert.ErrorIs(t, err, procguard.ErrLocked)

		_, err = conn.Disconnect(t.Context(), "")
		assert.ErrorIs(t, err, procguard.ErrLocked)
	})
}

func TestWalmartHelpers_PlatformFingerprintAndLiveTransportValidation(t *testing.T) {
	linuxProfile := deriveWalmartRequestProfile(browserauth.BrowserVersion{
		Product:   "Chromium/150.0.1.2",
		UserAgent: "Mozilla/5.0 Chromium/150.0.1.2",
	}, "linux")
	assert.Equal(t, `"Linux"`, linuxProfile.Headers["sec-ch-ua-platform"])
	assert.Equal(t, `"Chromium";v="150", "Not A(Brand";v="24"`, linuxProfile.Headers["sec-ch-ua"])

	winProfile := deriveWalmartRequestProfile(browserauth.BrowserVersion{
		UserAgent: "Mozilla/5.0 Chrome/151.0.0.0 Safari/537.36",
	}, "windows")
	assert.Equal(t, `"Windows"`, winProfile.Headers["sec-ch-ua-platform"])
	assert.Equal(t, `"Chromium";v="151", "Not A(Brand";v="24"`, winProfile.Headers["sec-ch-ua"])

	conn := NewWalmartConnector(discardLogger())
	_, err := conn.defaultValidateSnapshot(t.Context(), nil)
	require.Error(t, err)

	baseSnap := &walmartCookieSnapshot{
		Cookies: map[string]*walmartCookieEntry{
			"CID":  {Value: "cid-live", Essential: true},
			"SPID": {Value: "spid-live", Essential: true},
			"auth": {Value: "auth-live", Essential: true},
		},
		RequestProfile: &walmartRequestProfile{
			Headers: map[string]string{
				"user-agent":         "Mozilla/5.0 Chrome/152.0.0.0",
				"sec-ch-ua-platform": `"macOS"`,
			},
		},
	}

	t.Run("forwards cookies and profile headers and counts orders on HTTP 200", func(t *testing.T) {
		var gotCookie, gotUA, gotPlatform string
		origTransport := http.DefaultTransport
		http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			gotCookie = req.Header.Get("Cookie")
			gotUA = req.Header.Get("User-Agent")
			gotPlatform = req.Header.Get("Sec-Ch-Ua-Platform")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":{"orderHistoryV2":{"pageInfo":{},"orderGroups":[{"orderId":"o1"}]}}}`)),
				Request:    req,
			}, nil
		})
		t.Cleanup(func() { http.DefaultTransport = origTransport })

		n, err := conn.defaultValidateSnapshot(t.Context(), baseSnap)
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		assert.Contains(t, gotCookie, "CID=cid-live")
		assert.Contains(t, gotCookie, "SPID=spid-live")
		assert.Contains(t, gotCookie, "auth=auth-live")
		assert.Equal(t, "Mozilla/5.0 Chrome/152.0.0.0", gotUA)
		assert.Equal(t, `"macOS"`, gotPlatform)
	})

	t.Run("accepts valid account with empty orderGroups array", func(t *testing.T) {
		origTransport := http.DefaultTransport
		http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":{"orderHistoryV2":{"pageInfo":{},"orderGroups":[]}}}`)),
				Request:    req,
			}, nil
		})
		t.Cleanup(func() { http.DefaultTransport = origTransport })

		n, err := conn.defaultValidateSnapshot(t.Context(), baseSnap)
		require.NoError(t, err)
		assert.Equal(t, 0, n)
	})

	t.Run("rejects HTTP 200 GraphQL error response with missing orderHistoryV2 data", func(t *testing.T) {
		origTransport := http.DefaultTransport
		http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"errors":[{"message":"Unauthorized"}],"data":{"orderHistoryV2":null}}`)),
				Request:    req,
			}, nil
		})
		t.Cleanup(func() { http.DefaultTransport = origTransport })

		_, err := conn.defaultValidateSnapshot(t.Context(), baseSnap)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "orderHistoryV2")
	})

	t.Run("propagates HTTP 456 ErrBotChallenge", func(t *testing.T) {
		origTransport := http.DefaultTransport
		http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 456,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("px-ref-123")),
				Request:    req,
			}, nil
		})
		t.Cleanup(func() { http.DefaultTransport = origTransport })

		_, err := conn.defaultValidateSnapshot(t.Context(), baseSnap)
		require.Error(t, err)
		assert.ErrorIs(t, err, walmartclient.ErrBotChallenge)
	})

	t.Run("inner validation timeout maps to non-expired failure in connect.Service while outer flow timeout returns DeadlineExceeded", func(t *testing.T) {
		_ = testenv.Isolate(t)
		origTransport := http.DefaultTransport
		http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		t.Cleanup(func() { http.DefaultTransport = origTransport })

		c := NewWalmartConnector(discardLogger())
		c.valTimeout = 25 * time.Millisecond

		svc := appconnect.NewService(discardLogger())
		svc.Register(c)

		var sawValidating bool
		started, err := svc.Start(t.Context(), appconnect.Request{
			Target:     TargetWalmart,
			PasteInput: "CID=cid-live; SPID=spid-live; auth=auth-live",
			Timeout:    5 * time.Second,
			OnStatus: func(ev appconnect.StatusEvent) {
				if ev.State == appconnect.StateValidating {
					sawValidating = true
				}
			},
		})
		require.NoError(t, err)

		_, waitErr := svc.Wait(t.Context(), started.ID)
		require.Error(t, waitErr)
		assert.True(t, sawValidating, "connect.Service should reach validating state before inner validation times out")
		assert.False(t, errors.Is(waitErr, context.DeadlineExceeded), "inner validation timeout must not classify flow as StateExpired / context.DeadlineExceeded")
		assert.False(t, errors.Is(waitErr, context.Canceled))
		assert.Contains(t, waitErr.Error(), "timed out")

		// Contrast: when the outer flow timeout itself expires first, connect.Service classifies it as DeadlineExceeded.
		c.valTimeout = 5 * time.Second
		expiredFlow, err := svc.Start(t.Context(), appconnect.Request{
			Target:     TargetWalmart,
			PasteInput: "CID=cid-live; SPID=spid-live; auth=auth-live",
			Timeout:    25 * time.Millisecond,
		})
		require.NoError(t, err)

		_, expErr := svc.Wait(t.Context(), expiredFlow.ID)
		require.Error(t, expErr)
		assert.ErrorIs(t, expErr, context.DeadlineExceeded, "outer flow timeout must still report context.DeadlineExceeded")
	})
}

func TestWalmartLease_FirstRunUnderSymlinkedHomeNoSplitBrain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX flock cross-process lease subprocess check runs on macOS/Linux")
	}

	realHome := t.TempDir()
	symlinkHome := filepath.Join(t.TempDir(), "home-link")
	require.NoError(t, os.Symlink(realHome, symlinkHome))

	// First run: ~/.walmart-api does NOT exist yet under symlinkHome.
	cookieViaSymlink := filepath.Join(symlinkHome, ".walmart-api", "cookies.json")
	cookieViaReal := filepath.Join(realHome, ".walmart-api", "cookies.json")

	lease, err := AcquireWalmartCookieLease(cookieViaSymlink, "connect walmart")
	require.NoError(t, err)
	defer lease.Release()

	// Process B runs after ~/.walmart-api was created and resolves via real path;
	// it MUST collide on the identical canonical lease file (no split-brain).
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWalmartLeaseSubprocessHelper$")
	cmd.Env = append(os.Environ(),
		"GO_WANT_WALMART_LEASE_HELPER=1",
		"WALMART_LEASE_TARGET="+cookieViaReal,
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "walmart lease subprocess failed: %s", string(out))
	assert.Contains(t, string(out), "LOCKED")
}

func TestWalmartLeaseSubprocessHelper(t *testing.T) {
	if os.Getenv("GO_WANT_WALMART_LEASE_HELPER") != "1" {
		return
	}
	target := os.Getenv("WALMART_LEASE_TARGET")
	lease, err := AcquireWalmartCookieLease(target, "disconnect walmart")
	if errors.Is(err, procguard.ErrLocked) {
		_, _ = os.Stdout.WriteString("LOCKED\n")
		os.Exit(0)
	}
	if err != nil {
		_, _ = os.Stderr.WriteString("UNEXPECTED: " + err.Error() + "\n")
		os.Exit(2)
	}
	lease.Release()
	_, _ = os.Stdout.WriteString("ACQUIRED\n")
	os.Exit(3)
}
