package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amazon "github.com/eshaffer321/amazon-go"
	"github.com/eshaffer321/itemize/internal/adapters/browserauth"
	"github.com/eshaffer321/itemize/internal/adapters/clients"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type domStorageCall struct {
	targetID string
	origin   string
	isLocal  bool
}

type fakeBrowserSession struct {
	mu              sync.Mutex
	steps           []fakePollStep
	stepIdx         int
	lastStepIdx     int
	domStorageCalls []domStorageCall
	version         browserauth.BrowserVersion
	done            chan struct{}
	closed          atomic.Bool
	closeErr        error
	onGetTargets    func()
}

type fakePollStep struct {
	targets         []browserauth.TargetInfo
	cookies         []browserauth.Cookie
	localStorage    []browserauth.DOMStorageEntry
	sessionStorage  []browserauth.DOMStorageEntry
	targetsErr      error
	cookiesErr      error
	localStorageErr error
	sessStorageErr  error
	closeNow        bool
}

func newFakeBrowserSession(ver browserauth.BrowserVersion, steps ...fakePollStep) *fakeBrowserSession {
	return &fakeBrowserSession{
		steps:   steps,
		version: ver,
		done:    make(chan struct{}),
	}
}

func (f *fakeBrowserSession) currentStep(advance bool) fakePollStep {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.steps) == 0 {
		return fakePollStep{}
	}
	idx := f.stepIdx
	if idx >= len(f.steps) {
		idx = len(f.steps) - 1
	}
	step := f.steps[idx]
	f.lastStepIdx = idx
	if advance && f.stepIdx < len(f.steps)-1 {
		f.stepIdx++
	}
	return step
}

func (f *fakeBrowserSession) GetTargets(_ context.Context) ([]browserauth.TargetInfo, error) {
	step := f.currentStep(true)
	if f.onGetTargets != nil {
		f.onGetTargets()
	}
	if step.closeNow {
		_ = f.Close()
		return nil, browserauth.ErrBrowserClosed
	}
	return step.targets, step.targetsErr
}

func (f *fakeBrowserSession) GetCookies(_ context.Context) ([]browserauth.Cookie, error) {
	f.mu.Lock()
	idx := f.lastStepIdx
	step := f.steps[idx]
	f.mu.Unlock()
	return step.cookies, step.cookiesErr
}

func (f *fakeBrowserSession) GetDOMStorageItems(
	_ context.Context,
	targetID, origin string,
	isLocalStorage bool,
) ([]browserauth.DOMStorageEntry, error) {
	f.mu.Lock()
	f.domStorageCalls = append(f.domStorageCalls, domStorageCall{
		targetID: targetID,
		origin:   origin,
		isLocal:  isLocalStorage,
	})
	var step fakePollStep
	if len(f.steps) > 0 {
		step = f.steps[f.lastStepIdx]
	}
	f.mu.Unlock()
	if isLocalStorage {
		return step.localStorage, step.localStorageErr
	}
	return step.sessionStorage, step.sessStorageErr
}

func (f *fakeBrowserSession) DOMStorageCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.domStorageCalls)
}

func (f *fakeBrowserSession) DOMStorageCalls() []domStorageCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domStorageCall(nil), f.domStorageCalls...)
}

func (f *fakeBrowserSession) Version() browserauth.BrowserVersion { return f.version }
func (f *fakeBrowserSession) Done() <-chan struct{}               { return f.done }

func (f *fakeBrowserSession) Close() error {
	if f.closed.CompareAndSwap(false, true) {
		close(f.done)
	}
	return f.closeErr
}

func newTestCredStore(t *testing.T) credentials.Store {
	t.Helper()
	filePath := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv("ITEMIZE_CREDENTIALS_FILE", filePath)
	return credentials.NewStore(credentials.StoreOptions{
		Keyring:    credentials.NewMemoryKeyring(),
		FilePath:   filePath,
		GOOS:       "darwin",
		WarnWriter: io.Discard,
	})
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestMonarchConnector_CookieFilteringHostCheckRetryShadowAndPaste(t *testing.T) {
	testenv.Isolate(t)
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("RFC 6265 specificity dedup drops app.monarch.com, non-matching paths, and expired cookies", func(t *testing.T) {
		cookies := []browserauth.Cookie{
			{Name: "session_id", Value: "from-root", Domain: ".monarch.com", Path: "/", Expires: float64(now.Add(24 * time.Hour).Unix())},
			{Name: "session_id", Value: "from-dot-api", Domain: ".api.monarch.com", Path: "/", Expires: float64(now.Add(48 * time.Hour).Unix())},
			{Name: "session_id", Value: "wrong-auth-path", Domain: "api.monarch.com", Path: "/auth", Expires: float64(now.Add(48 * time.Hour).Unix())},
			{Name: "csrftoken", Value: "csrf-root", Domain: ".monarch.com", Path: "/", Expires: float64(now.Add(24 * time.Hour).Unix())},
			{Name: "csrftoken", Value: "csrf-1", Domain: ".monarch.com", Path: "/graphql", Expires: float64(now.Add(24 * time.Hour).Unix())},
			{Name: "cf_clearance", Value: "cf-ok", Domain: ".monarch.com", Path: "/"},
			{Name: "expired_cookie", Value: "old", Domain: ".monarch.com", Path: "/", Expires: float64(now.Add(-time.Hour).Unix())},
			{Name: "__stripe_mid", Value: "stripe-junk", Domain: "app.monarch.com", Path: "/"},
			{Name: "_dd_s", Value: "datadog-junk", Domain: ".app.monarch.com", Path: "/"},
			{Name: "bad_crlf", Value: "x\r\nInjected: 1", Domain: ".monarch.com", Path: "/"},
		}

		header, exp, count, ok := buildMonarchCookieHeader(cookies, now)
		require.True(t, ok)
		assert.Equal(t, 3, count)
		assert.Equal(t, "cf_clearance=cf-ok; csrftoken=csrf-1; session_id=from-dot-api", header)
		assert.True(t, exp.Equal(now.Add(48*time.Hour)))
		assert.NotContains(t, header, "stripe-junk")
		assert.NotContains(t, header, "datadog-junk")
		assert.NotContains(t, header, "expired_cookie")
		assert.NotContains(t, header, "bad_crlf")

		// Also accept Django-style "sessionid" cookie name if Monarch sends it instead of "session_id".
		legacyHeader, legacyExp, legacyCount, legacyOK := buildMonarchCookieHeader([]browserauth.Cookie{
			{Name: "sessionid", Value: "dj-sid", Domain: "api.monarch.com", Path: "/", Expires: float64(now.Add(12 * time.Hour).Unix())},
			{Name: "csrftoken", Value: "dj-csrf", Domain: ".monarch.com", Path: "/"},
		}, now)
		require.True(t, legacyOK)
		assert.Equal(t, 2, legacyCount)
		assert.Equal(t, "csrftoken=dj-csrf; sessionid=dj-sid", legacyHeader)
		assert.True(t, legacyExp.Equal(now.Add(12*time.Hour)))
	})

	t.Run("browser flow ignores accounts.google.com, retries transient validation failure, saves to keyring, and warns on env vs config shadow", func(t *testing.T) {
		t.Setenv("MONARCH_COOKIE", "")
		store := newTestCredStore(t)
		cfg := &config.Config{}

		sess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			// Poll 1: on third-party OAuth host -> MUST be ignored even if cookies exist.
			fakePollStep{
				targets: []browserauth.TargetInfo{{Type: "page", URL: "https://accounts.google.com/o/oauth2/auth"}},
				cookies: []browserauth.Cookie{{Name: "session_id", Value: "wrong", Domain: ".api.monarch.com"}},
			},
			// Poll 2: on app.monarch.com/login -> MUST be ignored.
			fakePollStep{
				targets: []browserauth.TargetInfo{{Type: "page", URL: "https://app.monarch.com/login"}},
			},
			// Poll 3: authenticated dashboard; first validation attempt returns transient error -> retried!
			fakePollStep{
				targets: []browserauth.TargetInfo{{Type: "page", URL: "https://app.monarch.com/dashboard"}},
				cookies: []browserauth.Cookie{
					{Name: "session_id", Value: "real-sid", Domain: ".api.monarch.com", Expires: float64(now.Add(72 * time.Hour).Unix())},
					{Name: "csrftoken", Value: "real-csrf", Domain: ".monarch.com"},
				},
			},
			// Poll 4: validation succeeds.
			fakePollStep{
				targets: []browserauth.TargetInfo{{Type: "page", URL: "https://app.monarch.com/dashboard"}},
				cookies: []browserauth.Cookie{
					{Name: "session_id", Value: "real-sid", Domain: ".api.monarch.com", Expires: float64(now.Add(72 * time.Hour).Unix())},
					{Name: "csrftoken", Value: "real-csrf", Domain: ".monarch.com"},
				},
			},
		)

		var valCalls atomic.Int32
		conn := NewMonarchConnector(cfg, store, discardLogger())
		conn.pollInterval = 5 * time.Millisecond
		conn.now = func() time.Time { return now }
		conn.launchBrowser = func(_ context.Context, opts browserauth.LaunchOptions) (browserSession, error) {
			assert.True(t, opts.Ephemeral)
			assert.Equal(t, monarchAppURL, opts.StartURL)
			return sess, nil
		}
		conn.validateCookie = func(_ context.Context, cookie string) (int, error) {
			assert.Contains(t, cookie, "session_id=real-sid")
			if valCalls.Add(1) == 1 {
				return 0, errors.New("temporary 503 during settle")
			}
			return 46, nil
		}

		svc := appconnect.NewService(discardLogger())
		svc.Register(conn)

		snap, err := svc.Start(t.Context(), appconnect.Request{Target: TargetMonarch})
		require.NoError(t, err)
		sum, err := svc.Wait(t.Context(), snap.ID)
		require.NoError(t, err)
		assert.Equal(t, int32(2), valCalls.Load())
		assert.Equal(t, credentials.BackendKeyring, sum.StorageBackend)
		assert.Equal(t, 46, sum.Details["categories"])
		assert.Empty(t, sum.ShadowWarning)
		assert.True(t, sess.closed.Load())

		// Verify saved in store and Status reports connected.
		rec, err := store.Get(t.Context(), credentials.ProviderMonarch)
		require.NoError(t, err)
		assert.Equal(t, "csrftoken=real-csrf; session_id=real-sid", rec.SessionCookie)

		st, err := conn.Status(t.Context())
		require.NoError(t, err)
		assert.True(t, st.Connected)
		assert.Equal(t, clients.CredentialSourceAuthStore, st.Source)

		// Disconnect removes Monarch; second Disconnect returns ErrNotConnected.
		discMon, err := svc.Disconnect(t.Context(), TargetMonarch, "")
		require.NoError(t, err)
		assert.Equal(t, TargetMonarch, discMon.Target)
		_, err = svc.Disconnect(t.Context(), TargetMonarch, "")
		assert.ErrorIs(t, err, appconnect.ErrNotConnected)
	})

	t.Run("failed validation leaves prior stored Monarch cookie untouched", func(t *testing.T) {
		t.Setenv("MONARCH_COOKIE", "")
		store := newTestCredStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider:      credentials.ProviderMonarch,
			Kind:          credentials.KindSessionCookie,
			SessionCookie: "session_id=keep-existing; csrftoken=keep",
		}))

		conn := NewMonarchConnector(&config.Config{}, store, discardLogger())
		conn.validateCookie = func(_ context.Context, _ string) (int, error) {
			return 0, errors.New("401 unauthorized")
		}
		svc := appconnect.NewService(discardLogger())
		svc.Register(conn)

		snap, err := svc.Start(t.Context(), appconnect.Request{
			Target:     TargetMonarch,
			PasteInput: "session_id=bad-new; csrftoken=bad",
		})
		require.NoError(t, err)
		_, waitErr := svc.Wait(t.Context(), snap.ID)
		require.Error(t, waitErr)
		assert.Contains(t, waitErr.Error(), "401 unauthorized")

		rec, err := store.Get(t.Context(), credentials.ProviderMonarch)
		require.NoError(t, err)
		assert.Equal(t, "session_id=keep-existing; csrftoken=keep", rec.SessionCookie)
	})

	t.Run("paste mode parses raw Cookie, DevTools cURL with $'...' ANSI-C escapes, rejects CRLF, and surfaces distinct env vs config shadow warnings", func(t *testing.T) {
		curlWithANSIC := `curl 'https://api.monarch.com/graphql' \
  -H 'accept: */*' \
  -H $'cookie: session_id=abc123; g_state={"i_l":0}; csrftoken=tok\'val'`
		got, err := ParseMonarchPasteInput(curlWithANSIC)
		require.NoError(t, err)
		assert.Equal(t, `session_id=abc123; g_state={"i_l":0}; csrftoken=tok'val`, got)

		gotRaw, err := ParseMonarchPasteInput("Cookie: session_id=raw1; csrftoken=raw2\n")
		require.NoError(t, err)
		assert.Equal(t, "session_id=raw1; csrftoken=raw2", gotRaw)

		_, err = ParseMonarchPasteInput("session_id=good\r\nX-Evil: header")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "CR/LF")

		_, err = ParseMonarchPasteInput("curl 'https://api.monarch.com/graphql' -b $'session_id=bad\\ninjected'")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "CR/LF")

		// Distinct env vs config ShadowWarning.
		store := newTestCredStore(t)
		cfg := &config.Config{Monarch: config.MonarchConfig{Cookie: "session_id=cfg; csrftoken=c"}}
		conn := NewMonarchConnector(cfg, store, discardLogger())
		conn.validateCookie = func(_ context.Context, _ string) (int, error) { return 42, nil }
		svc := appconnect.NewService(discardLogger())
		svc.Register(conn)

		t.Setenv("MONARCH_COOKIE", "")
		snapCfg, err := svc.Start(t.Context(), appconnect.Request{Target: TargetMonarch, PasteInput: "session_id=new1; csrftoken=c1"})
		require.NoError(t, err)
		sumCfg, err := svc.Wait(t.Context(), snapCfg.ID)
		require.NoError(t, err)
		assert.Contains(t, sumCfg.ShadowWarning, "monarch.cookie in config.yaml")

		t.Setenv("MONARCH_COOKIE", "session_id=env-shadow; csrftoken=e")
		snapEnv, err := svc.Start(t.Context(), appconnect.Request{Target: TargetMonarch, PasteInput: "session_id=new2; csrftoken=c2"})
		require.NoError(t, err)
		sumEnv, err := svc.Wait(t.Context(), snapEnv.ID)
		require.NoError(t, err)
		assert.Contains(t, sumEnv.ShadowWarning, "unset MONARCH_COOKIE")
	})

	t.Run("closing browser mid-login cancels flow cleanly and rejects -account", func(t *testing.T) {
		store := newTestCredStore(t)
		conn := NewMonarchConnector(&config.Config{}, store, discardLogger())
		conn.pollInterval = 5 * time.Millisecond
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return newFakeBrowserSession(browserauth.BrowserVersion{}, fakePollStep{closeNow: true}), nil
		}
		svc := appconnect.NewService(discardLogger())
		svc.Register(conn)

		_, err := svc.Start(t.Context(), RequestWithAccount(TargetMonarch, "wife"))
		assert.ErrorIs(t, err, appconnect.ErrAccountUnsupported)

		snap, err := svc.Start(t.Context(), appconnect.Request{Target: TargetMonarch})
		require.NoError(t, err)
		_, waitErr := svc.Wait(t.Context(), snap.ID)
		require.ErrorIs(t, waitErr, context.Canceled)
		require.ErrorIs(t, waitErr, browserauth.ErrBrowserClosed)
	})
}

func RequestWithAccount(target, account string) appconnect.Request {
	return appconnect.Request{Target: target, Account: account}
}

func TestAmazonConnector_FingerprintHeadlessFailFastHardenedSaveAndDisconnect(t *testing.T) {
	t.Run("DeriveAmazonFingerprint normalizes HeadlessChrome/ to Chrome/ and sets OS platform", func(t *testing.T) {
		fpMac := DeriveAmazonFingerprint(browserauth.BrowserVersion{
			Product:   "HeadlessChrome/152.0.6778.0",
			UserAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 HeadlessChrome/152.0.6778.0 Safari/537.36",
		}, "darwin")
		assert.NotContains(t, fpMac.UserAgent, "HeadlessChrome/")
		assert.Contains(t, fpMac.UserAgent, "Chrome/152.0.6778.0")
		assert.Equal(t, `"Chromium";v="152", "Not A(Brand";v="24"`, fpMac.SecCHUA)
		assert.Equal(t, "?0", fpMac.SecCHUAMobile)
		assert.Equal(t, `"macOS"`, fpMac.SecCHUAPlatform)

		fpLinux := DeriveAmazonFingerprint(browserauth.BrowserVersion{
			Product:   "Chrome/145.0.0.0",
			UserAgent: "Mozilla/5.0 Chrome/145.0.0.0",
		}, "linux")
		assert.Equal(t, `"Linux"`, fpLinux.SecCHUAPlatform)
	})

	t.Run("headless mode fails fast on /ap/signin without waiting for timeout", func(t *testing.T) {
		home := testenv.Isolate(t)
		profileDir := filepath.Join(home, "existing-profile")
		require.NoError(t, os.MkdirAll(profileDir, 0o700))

		conn := NewAmazonConnector(&config.Config{}, discardLogger())
		conn.pollInterval = 5 * time.Millisecond
		conn.launchBrowser = func(_ context.Context, opts browserauth.LaunchOptions) (browserSession, error) {
			assert.True(t, opts.Headless)
			assert.False(t, opts.Ephemeral)
			return newFakeBrowserSession(
				browserauth.BrowserVersion{Product: "HeadlessChrome/152.0.0.0"},
				fakePollStep{
					targets: []browserauth.TargetInfo{{Type: "page", URL: "https://www.amazon.com/ap/signin?openid=1", Title: "Amazon Sign-In"}},
				},
			), nil
		}

		svc := appconnect.NewService(discardLogger())
		svc.Register(conn)

		started := time.Now()
		snap, err := svc.Start(t.Context(), appconnect.Request{
			Target:     TargetAmazon,
			ProfileDir: profileDir,
			Headless:   true,
			Timeout:    30 * time.Second,
		})
		require.NoError(t, err)
		_, waitErr := svc.Wait(t.Context(), snap.ID)
		require.Error(t, waitErr)
		assert.Contains(t, waitErr.Error(), "Rerun without -headless")
		assert.Less(t, time.Since(started), 2*time.Second)
	})

	t.Run("end-to-end Amazon connect filters cookies, validates, saves 0600 snapshot, and Disconnect preserves Chrome profile", func(t *testing.T) {
		home := testenv.Isolate(t)

		sess := newFakeBrowserSession(
			browserauth.BrowserVersion{
				Product:   "Chrome/152.0.0.0",
				UserAgent: "Mozilla/5.0 Chrome/152.0.0.0 Safari/537.36",
			},
			fakePollStep{
				targets: []browserauth.TargetInfo{{Type: "page", URL: "https://www.amazon.com/your-orders/orders", Title: "Your Orders"}},
				cookies: []browserauth.Cookie{
					{Name: "session-id", Value: "sid-1", Domain: ".amazon.com", Path: "/", HTTPOnly: true, Secure: true},
					{Name: "at-main", Value: "at-1", Domain: ".amazon.com", Path: "/", HTTPOnly: true, Secure: true},
					{Name: "ubid-main", Value: "ubid-1", Domain: ".amazon.com", Path: "/"},
					{Name: "session-token", Value: "tok-1", Domain: "www.amazon.com", Path: "/"},
					{Name: "unrelated", Value: "drop-me", Domain: ".google.com", Path: "/"},
				},
			},
		)

		conn := NewAmazonConnector(&config.Config{}, discardLogger())
		conn.pollInterval = 5 * time.Millisecond
		conn.launchBrowser = func(_ context.Context, opts browserauth.LaunchOptions) (browserSession, error) {
			assert.False(t, opts.Ephemeral)
			assert.Equal(t, filepath.Join(home, ".itemize", "amazon", "default"), opts.ProfileDir)
			return sess, nil
		}
		conn.validateCookies = func(cookies []*amazon.Cookie, fp amazon.BrowserFingerprint) ([]*amazon.Cookie, error) {
			assert.Len(t, cookies, 4, "must drop non-amazon.com cookies")
			assert.Equal(t, `"Chromium";v="152", "Not A(Brand";v="24"`, fp.SecCHUA)
			return cookies, nil
		}

		svc := appconnect.NewService(discardLogger())
		svc.Register(conn)

		snap, err := svc.Start(t.Context(), appconnect.Request{Target: TargetAmazon})
		require.NoError(t, err)
		sum, err := svc.Wait(t.Context(), snap.ID)
		require.NoError(t, err)
		assert.Equal(t, "default", sum.Account)
		assert.Equal(t, filepath.Join(home, ".amazon-go", "cookies-default.json"), sum.StorageLocation)

		info, err := os.Stat(sum.StorageLocation)
		require.NoError(t, err)
		if runtime.GOOS != "windows" {
			assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		}
		profileDir := filepath.Join(home, ".itemize", "amazon", "default")
		assert.DirExists(t, profileDir)

		st, err := conn.Status(t.Context())
		require.NoError(t, err)
		assert.True(t, st.Connected)
		assert.Equal(t, []string{"default"}, st.Accounts)

		// Disconnect removes cookie file ONLY and preserves persistent Chrome profile.
		discAmz, err := svc.Disconnect(t.Context(), TargetAmazon, "default")
		require.NoError(t, err)
		assert.Equal(t, "default", discAmz.Account)
		assert.Equal(t, sum.StorageLocation, discAmz.StorageLocation)
		assert.NoFileExists(t, sum.StorageLocation)
		assert.DirExists(t, profileDir)
		_, err = svc.Disconnect(t.Context(), TargetAmazon, "default")
		assert.ErrorIs(t, err, appconnect.ErrNotConnected)
	})

	t.Run("replaceAmazonCookieSnapshotAt refuses symlink destination and preserves existing parent dir permissions", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink/POSIX permissions test skipped on windows")
		}
		dir := t.TempDir()
		realTarget := filepath.Join(dir, "victim.json")
		require.NoError(t, os.WriteFile(realTarget, []byte("untouched"), 0o600))
		symDest := filepath.Join(dir, "cookies-default.json")
		require.NoError(t, os.Symlink(realTarget, symDest))

		err := replaceAmazonCookieSnapshotForTest(symDest, []*amazon.Cookie{
			{Name: "session-id", Value: "x", Domain: ".amazon.com", Path: "/"},
		}, amazon.BrowserFingerprint{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "symlink")
		got, _ := os.ReadFile(realTarget)
		assert.Equal(t, "untouched", string(got))

		// Writing into a pre-existing 0755 directory must NOT alter its permissions.
		sharedDir := filepath.Join(t.TempDir(), "shared")
		require.NoError(t, os.MkdirAll(sharedDir, 0o755))
		require.NoError(t, os.Chmod(sharedDir, 0o755))
		sharedDest := filepath.Join(sharedDir, "cookies-shared.json")
		require.NoError(t, replaceAmazonCookieSnapshotForTest(sharedDest, []*amazon.Cookie{
			{Name: "session-id", Value: "x", Domain: ".amazon.com", Path: "/"},
		}, amazon.BrowserFingerprint{}))
		dirInfo, err := os.Stat(sharedDir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o755), dirInfo.Mode().Perm())
		fileInfo, err := os.Stat(sharedDest)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())
	})

	t.Run("ValidateAndRefreshAmazonCookies uses private 0700 temp dir and refreshes cookies", func(t *testing.T) {
		fp := amazon.BrowserFingerprint{
			UserAgent:       "Mozilla/5.0 Chrome/152.0.0.0 Safari/537.36",
			SecCHUA:         `"Chromium";v="152", "Not A(Brand";v="24"`,
			SecCHUAMobile:   "?0",
			SecCHUAPlatform: `"macOS"`,
		}
		origTransport := http.DefaultTransport
		http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Set-Cookie": []string{"session-token=refreshed-tok; Path=/; Domain=.amazon.com"},
				},
				Body:    io.NopCloser(strings.NewReader(`<html><title>Your Orders</title></html>`)),
				Request: req,
			}, nil
		})
		t.Cleanup(func() { http.DefaultTransport = origTransport })

		refreshed, err := ValidateAndRefreshAmazonCookies([]*amazon.Cookie{
			{Name: "session-id", Value: "sid", Domain: ".amazon.com", Path: "/"},
			{Name: "session-token", Value: "old-tok", Domain: ".amazon.com", Path: "/"},
			{Name: "ubid-main", Value: "ubid", Domain: ".amazon.com", Path: "/"},
			{Name: "at-main", Value: "at", Domain: ".amazon.com", Path: "/"},
		}, fp)
		require.NoError(t, err)
		found := false
		for _, c := range refreshed {
			if c.Name == "session-token" && c.Value == "refreshed-tok" {
				found = true
			}
		}
		assert.True(t, found)

		// Also verify replaceAmazonCookieSnapshotAt persists expected cookies (retaining
		// session cookies, dropping nil/expired entries, deduplicating identities, and
		// sorting deterministically) alongside BrowserFingerprint.
		dest := filepath.Join(t.TempDir(), "sub", "cookies-wife.json")
		futureExp := time.Now().Add(24 * time.Hour).Unix()
		pastExp := time.Now().Add(-time.Hour).Unix()
		snapshotInput := append([]*amazon.Cookie{
			nil,
			{Name: "expired-cookie", Value: "gone", Domain: ".amazon.com", Path: "/", Expires: pastExp},
			{Name: "session-cookie", Value: "keep-session", Domain: ".amazon.com", Path: "/", Expires: 0},
			{Name: "dup-cookie", Value: "old-val", Domain: ".amazon.com", Path: "/", Expires: futureExp},
			{Name: "dup-cookie", Value: "new-val", Domain: ".amazon.com", Path: "/", Expires: futureExp},
		}, refreshed...)
		require.NoError(t, replaceAmazonCookieSnapshotForTest(dest, snapshotInput, fp))
		raw, err := os.ReadFile(dest)
		require.NoError(t, err)
		var cf amazon.CookieFile
		require.NoError(t, json.Unmarshal(raw, &cf))
		require.NotNil(t, cf.BrowserFingerprint)
		assert.Equal(t, fp, *cf.BrowserFingerprint)
		gotCookies := make(map[string]string, len(cf.Cookies))
		for _, ck := range cf.Cookies {
			require.NotNil(t, ck)
			gotCookies[ck.Name] = ck.Value
		}
		assert.Equal(t, map[string]string{
			"at-main":        "at",
			"dup-cookie":     "new-val",
			"session-cookie": "keep-session",
			"session-id":     "sid",
			"session-token":  "refreshed-tok",
			"ubid-main":      "ubid",
		}, gotCookies)
		assert.Len(t, cf.Cookies, 6)
		for i := 1; i < len(cf.Cookies); i++ {
			assert.LessOrEqual(t, cf.Cookies[i-1].Name, cf.Cookies[i].Name, "persisted cookies must be sorted deterministically")
		}
	})

	t.Run("Monarch paste edge cases, double-quoted cURL, ANSI-C escapes, and browser persistent validation failure", func(t *testing.T) {
		gotDouble, err := ParseMonarchPasteInput(`curl "https://api.monarch.com/graphql" -H "Cookie: session_id=dbl; csrftoken=tok\"1"`)
		require.NoError(t, err)
		assert.Equal(t, `session_id=dbl; csrftoken=tok"1`, gotDouble)

		gotBFlag, err := ParseMonarchPasteInput(`curl https://api.monarch.com/graphql --cookie='session_id=bflag; csrftoken=c'`)
		require.NoError(t, err)
		assert.Equal(t, "session_id=bflag; csrftoken=c", gotBFlag)

		gotEscapes, err := ParseMonarchPasteInput(`curl https://api.monarch.com/graphql \
  --header="Cookie: session_id=eqhdr; csrftoken=c"`)
		require.NoError(t, err)
		assert.Equal(t, "session_id=eqhdr; csrftoken=c", gotEscapes)

		gotANSI, err := ParseMonarchPasteInput(`curl https://api.monarch.com/graphql -b $'session_id=\x61\u0062\t\\; csrftoken=ok'`)
		require.NoError(t, err)
		assert.Equal(t, "session_id=ab\t\\; csrftoken=ok", gotANSI)

		for _, bad := range []string{
			"",
			"   ",
			"not-a-cookie",
			strings.Repeat("a", MaxPasteBytes+1),
			`curl 'https://api.monarch.com/graphql' -H 'accept: */*'`,
			`curl 'unterminated`,
			`curl "unterminated`,
			`curl $'unterminated`,
		} {
			_, pErr := ParseMonarchPasteInput(bad)
			assert.Error(t, pErr, "expected error for %q", bad[:min(len(bad), 32)])
		}

		// Persistent browser validation failure exhausts retries and leaves prior cookie intact.
		testenv.Isolate(t)
		t.Setenv("MONARCH_COOKIE", "")
		store := newTestCredStore(t)
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider:      credentials.ProviderMonarch,
			Kind:          credentials.KindSessionCookie,
			SessionCookie: "session_id=prior; csrftoken=p",
		}))
		conn := NewMonarchConnector(&config.Config{}, store, discardLogger())
		conn.pollInterval = 2 * time.Millisecond
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return newFakeBrowserSession(
				browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
				fakePollStep{
					targets: []browserauth.TargetInfo{{Type: "page", URL: "https://app.monarch.com/dashboard"}},
					cookies: []browserauth.Cookie{{Name: "session_id", Value: "bad", Domain: "api.monarch.com"}},
				},
			), nil
		}
		conn.validateCookie = func(_ context.Context, _ string) (int, error) {
			return 0, errors.New("403 forbidden")
		}
		svc := appconnect.NewService(discardLogger())
		svc.Register(conn)
		snap, err := svc.Start(t.Context(), appconnect.Request{Target: TargetMonarch})
		require.NoError(t, err)
		_, waitErr := svc.Wait(t.Context(), snap.ID)
		require.Error(t, waitErr)
		assert.Contains(t, waitErr.Error(), "403 forbidden")
		rec, err := store.Get(t.Context(), credentials.ProviderMonarch)
		require.NoError(t, err)
		assert.Equal(t, "session_id=prior; csrftoken=p", rec.SessionCookie)

		_, err = conn.Disconnect(t.Context(), "extra")
		assert.ErrorIs(t, err, appconnect.ErrAccountUnsupported)
	})

	t.Run("Amazon auth check error, skip validation, legacy cookies.json warning, path expansion, and browser close", func(t *testing.T) {
		home := testenv.Isolate(t)

		// Create legacy ~/.amazon-go/cookies.json to verify shadow warning and Status discovery.
		legacyDir := filepath.Join(home, ".amazon-go")
		require.NoError(t, os.MkdirAll(legacyDir, 0o700))
		legacyPath := filepath.Join(legacyDir, "cookies.json")
		require.NoError(t, os.WriteFile(legacyPath, []byte(`{"cookies":[{"name":"session-id","value":"legacy"}]}`), 0o600))

		expanded, err := browserauth.ExpandUserPath("~/sub/dir")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(home, "sub", "dir"), expanded)

		_, err = PrepareAmazonProfile("")
		require.Error(t, err)
		_, err = PrepareAmazonProfile("../evil")
		require.Error(t, err)

		conn := NewAmazonConnector(&config.Config{}, discardLogger())
		conn.pollInterval = 2 * time.Millisecond

		st, err := conn.Status(t.Context())
		require.NoError(t, err)
		assert.True(t, st.Connected)
		assert.Equal(t, []string{"default"}, st.Accounts)

		// Validation error wraps *AmazonAuthCheckError and does not write cookies-default.json.
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return newFakeBrowserSession(
				browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
				fakePollStep{
					targets: []browserauth.TargetInfo{{Type: "page", URL: "https://www.amazon.com/gp/css/order-history", Title: "Your Orders"}},
					cookies: []browserauth.Cookie{
						{Name: "session-id", Value: "s", Domain: ".amazon.com"},
						{Name: "x-main", Value: "x", Domain: ".amazon.com"},
						{Name: "ubid-main", Value: "u", Domain: ".amazon.com"},
						{Name: "session-token", Value: "t", Domain: ".amazon.com"},
					},
				},
			), nil
		}
		conn.validateCookies = func(_ []*amazon.Cookie, _ amazon.BrowserFingerprint) ([]*amazon.Cookie, error) {
			return nil, errors.New("sign-in page returned")
		}
		svc := appconnect.NewService(discardLogger())
		svc.Register(conn)

		snapFail, err := svc.Start(t.Context(), appconnect.Request{Target: TargetAmazon})
		require.NoError(t, err)
		_, waitErr := svc.Wait(t.Context(), snapFail.ID)
		var authCheckErr *AmazonAuthCheckError
		require.ErrorAs(t, waitErr, &authCheckErr)
		assert.Contains(t, authCheckErr.Error(), "sign-in page returned")
		assert.NoFileExists(t, filepath.Join(legacyDir, "cookies-default.json"))

		// SkipValidation saves cookies-default.json and emits legacy shadow warning.
		snapSkip, err := svc.Start(t.Context(), appconnect.Request{Target: TargetAmazon, SkipValidation: true})
		require.NoError(t, err)
		sumSkip, err := svc.Wait(t.Context(), snapSkip.ID)
		require.NoError(t, err)
		assert.Contains(t, sumSkip.ShadowWarning, "cookies.json")
		assert.FileExists(t, filepath.Join(legacyDir, "cookies-default.json"))

		// Browser closed mid-login cancels cleanly.
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return newFakeBrowserSession(browserauth.BrowserVersion{}, fakePollStep{closeNow: true}), nil
		}
		snapClose, err := svc.Start(t.Context(), appconnect.Request{Target: TargetAmazon, Account: "wife"})
		require.NoError(t, err)
		_, closeErr := svc.Wait(t.Context(), snapClose.ID)
		require.ErrorIs(t, closeErr, context.Canceled)
		require.ErrorIs(t, closeErr, browserauth.ErrBrowserClosed)

		// Invalid account name rejected by NormalizeAccount and Disconnect.
		_, err = svc.Start(t.Context(), appconnect.Request{Target: TargetAmazon, Account: "../bad"})
		require.Error(t, err)
		_, err = conn.Disconnect(t.Context(), "../bad")
		assert.Error(t, err)

		// Explicit -cookie-file normalizes to file: key distinct from "default", and Windows fingerprint platform works.
		explicitFile := filepath.Join(t.TempDir(), "custom-amz.json")
		normKey, err := conn.NormalizeAccount(appconnect.Request{Target: TargetAmazon, CookieFile: explicitFile})
		require.NoError(t, err)
		assert.Equal(t, "file:"+filepath.Clean(explicitFile), normKey)
		fpWin := DeriveAmazonFingerprint(browserauth.BrowserVersion{
			UserAgent: "Mozilla/5.0 Chromium/150.0.0.0",
		}, "windows")
		assert.Equal(t, `"Windows"`, fpWin.SecCHUAPlatform)
		assert.Contains(t, fpWin.SecCHUA, `"150"`)

		// Missing profile dir fails cleanly in Connect.
		snapBadDir, err := svc.Start(t.Context(), appconnect.Request{
			Target:     TargetAmazon,
			ProfileDir: filepath.Join(t.TempDir(), "does-not-exist"),
		})
		require.NoError(t, err)
		_, badDirErr := svc.Wait(t.Context(), snapBadDir.ID)
		require.Error(t, badDirErr)
		assert.Contains(t, badDirErr.Error(), "invalid profile dir")

		// Poll loop tolerates transient sign-in page, waits until at least 4 essential
		// cookies arrive (not stopping on 2), and succeeds even when a stale sign-in tab
		// coexists with an authenticated Orders tab in headless mode.
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return newFakeBrowserSession(
				browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
				fakePollStep{targetsErr: errors.New("transient cdp blip")},
				fakePollStep{targets: []browserauth.TargetInfo{{Type: "page", URL: "https://www.amazon.com/ap/signin"}}},
				fakePollStep{
					targets: []browserauth.TargetInfo{{Type: "page", URL: "https://www.amazon.com/gp/css/order-history", Title: "Your Orders"}},
					cookies: []browserauth.Cookie{
						{Name: "session-id", Value: "only-2-sid", Domain: ".amazon.com"},
						{Name: "at-main", Value: "only-2-at", Domain: ".amazon.com"},
					},
				},
				fakePollStep{
					targets: []browserauth.TargetInfo{
						{Type: "page", URL: "https://www.amazon.com/ap/signin", Title: "Amazon Sign-In"},
						{Type: "page", URL: "https://www.amazon.com/gp/css/order-history", Title: "Your Orders"},
					},
					cookies: []browserauth.Cookie{
						{Name: "session-id", Value: "full-sid", Domain: ".amazon.com"},
						{Name: "at-main", Value: "full-at", Domain: ".amazon.com"},
						{Name: "ubid-main", Value: "full-ubid", Domain: ".amazon.com"},
						{Name: "session-token", Value: "full-tok", Domain: ".amazon.com"},
					},
				},
			), nil
		}
		conn.validateCookies = func(cookies []*amazon.Cookie, _ amazon.BrowserFingerprint) ([]*amazon.Cookie, error) {
			return cookies, nil
		}
		snapPoll, err := svc.Start(t.Context(), appconnect.Request{Target: TargetAmazon, Account: "polltest"})
		require.NoError(t, err)
		sumPoll, err := svc.Wait(t.Context(), snapPoll.ID)
		require.NoError(t, err)
		assert.Equal(t, "polltest", sumPoll.Account)
		assert.Equal(t, 4, sumPoll.Details["cookies"])

		// Launch error propagates cleanly.
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return nil, browserauth.ErrBrowserNotFound
		}
		snapNoBrowser, err := svc.Start(t.Context(), appconnect.Request{Target: TargetAmazon, Account: "nobrowser"})
		require.NoError(t, err)
		_, noBrowserErr := svc.Wait(t.Context(), snapNoBrowser.ID)
		require.ErrorIs(t, noBrowserErr, browserauth.ErrBrowserNotFound)

		// Disconnect refuses symlink target.
		if runtime.GOOS != "windows" {
			symTarget := filepath.Join(t.TempDir(), "real.json")
			require.NoError(t, os.WriteFile(symTarget, []byte("{}"), 0o600))
			symCookie := filepath.Join(legacyDir, "cookies-symacct.json")
			require.NoError(t, os.Symlink(symTarget, symCookie))
			_, err = conn.Disconnect(t.Context(), "symacct")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "symlink")
		}
	})

	t.Run("cfg CookieFile does not hijack named accounts, serializes shared explicit file, and Status/Disconnect stay consistent", func(t *testing.T) {
		home := testenv.Isolate(t)
		customCookie := filepath.Join(t.TempDir(), "configured-amazon.json")
		cfg := &config.Config{
			Providers: config.ProvidersConfig{
				Amazon: config.AmazonConfig{CookieFile: customCookie},
			},
		}

		fourCookies := []browserauth.Cookie{
			{Name: "session-id", Value: "sid", Domain: ".amazon.com"},
			{Name: "at-main", Value: "at", Domain: ".amazon.com"},
			{Name: "ubid-main", Value: "ubid", Domain: ".amazon.com"},
			{Name: "session-token", Value: "tok", Domain: ".amazon.com"},
		}
		conn := NewAmazonConnector(cfg, discardLogger())
		conn.pollInterval = 2 * time.Millisecond
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return newFakeBrowserSession(
				browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
				fakePollStep{
					targets: []browserauth.TargetInfo{{Type: "page", URL: "https://www.amazon.com/your-orders/orders", Title: "Your Orders"}},
					cookies: fourCookies,
				},
			), nil
		}
		conn.validateCookies = func(cookies []*amazon.Cookie, _ amazon.BrowserFingerprint) ([]*amazon.Cookie, error) {
			return cookies, nil
		}

		svc := appconnect.NewService(discardLogger())
		svc.Register(conn)

		// 1. Named account "wife" writes ~/.amazon-go/cookies-wife.json, NOT cfg.CookieFile.
		snapWife, err := svc.Start(t.Context(), appconnect.Request{Target: TargetAmazon, Account: "wife"})
		require.NoError(t, err)
		sumWife, err := svc.Wait(t.Context(), snapWife.ID)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(home, ".amazon-go", "cookies-wife.json"), sumWife.StorageLocation)
		assert.FileExists(t, sumWife.StorageLocation)
		assert.NoFileExists(t, customCookie)

		// 2. Unnamed default connect writes cfg.CookieFile, and Status reports BOTH "default" and "wife".
		snapDef, err := svc.Start(t.Context(), appconnect.Request{Target: TargetAmazon})
		require.NoError(t, err)
		sumDef, err := svc.Wait(t.Context(), snapDef.ID)
		require.NoError(t, err)
		assert.Equal(t, customCookie, sumDef.StorageLocation)
		assert.FileExists(t, customCookie)

		st, err := conn.Status(t.Context())
		require.NoError(t, err)
		assert.True(t, st.Connected)
		assert.Equal(t, []string{"default", "wife"}, st.Accounts)

		// 3. Explicit -cookie-file normalizes to the same file: lock key regardless of account name,
		// AND matches the named account's own key when pointing at ~/.amazon-go/cookies-wife.json.
		sharedFile := filepath.Join(t.TempDir(), "shared.json")
		k1, err := conn.NormalizeAccount(appconnect.Request{Target: TargetAmazon, Account: "wife", CookieFile: sharedFile})
		require.NoError(t, err)
		k2, err := conn.NormalizeAccount(appconnect.Request{Target: TargetAmazon, Account: "husband", CookieFile: sharedFile})
		require.NoError(t, err)
		assert.Equal(t, "file:"+filepath.Clean(sharedFile), k1)
		assert.Equal(t, k1, k2)

		kNamedWife, err := conn.NormalizeAccount(appconnect.Request{Target: TargetAmazon, Account: "wife"})
		require.NoError(t, err)
		kExplicitWife, err := conn.NormalizeAccount(appconnect.Request{Target: TargetAmazon, CookieFile: filepath.Join(home, ".amazon-go", "cookies-wife.json")})
		require.NoError(t, err)
		assert.Equal(t, kNamedWife, kExplicitWife, "named account and explicit CookieFile pointing to same file must share lock key")

		// Target-specific unsupported-OS errors: Monarch suggests -paste; Amazon does NOT.
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return nil, browserauth.ErrBrowserUnsupported
		}
		snapWinAmz, err := svc.Start(t.Context(), appconnect.Request{Target: TargetAmazon, Account: "wincheck"})
		require.NoError(t, err)
		_, winAmzErr := svc.Wait(t.Context(), snapWinAmz.ID)
		require.ErrorIs(t, winAmzErr, browserauth.ErrBrowserUnsupported)
		assert.NotContains(t, winAmzErr.Error(), "-paste")

		mConn := NewMonarchConnector(&config.Config{}, newTestCredStore(t), discardLogger())
		mConn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return nil, browserauth.ErrBrowserUnsupported
		}
		svc.Register(mConn)
		snapWinMon, err := svc.Start(t.Context(), appconnect.Request{Target: TargetMonarch})
		require.NoError(t, err)
		_, winMonErr := svc.Wait(t.Context(), snapWinMon.ID)
		require.ErrorIs(t, winMonErr, browserauth.ErrBrowserUnsupported)
		assert.Contains(t, winMonErr.Error(), "itemize connect monarch -paste")

		// 4. Unnamed Disconnect removes cfg.CookieFile (reporting empty account + exact path); named Disconnect removes cookies-wife.json.
		discCustom, err := svc.Disconnect(t.Context(), TargetAmazon, "")
		require.NoError(t, err)
		assert.Empty(t, discCustom.Account)
		assert.Equal(t, customCookie, discCustom.StorageLocation)
		assert.NoFileExists(t, customCookie)
		assert.FileExists(t, sumWife.StorageLocation)
		discWife, err := svc.Disconnect(t.Context(), TargetAmazon, "wife")
		require.NoError(t, err)
		assert.Equal(t, "wife", discWife.Account)
		assert.Equal(t, sumWife.StorageLocation, discWife.StorageLocation)
		assert.NoFileExists(t, sumWife.StorageLocation)

		// 5. Legacy-only cookies.json: explicit named "default" must NOT delete it,
		// while unnamed "" disconnect locks the legacy cookies.json key and deletes it.
		connNoCfg := NewAmazonConnector(&config.Config{}, discardLogger())
		legacyPath := filepath.Join(home, ".amazon-go", "cookies.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0o700))
		require.NoError(t, os.WriteFile(legacyPath, []byte(`{"cookies":[]}`), 0o600))
		_, err = connNoCfg.Disconnect(t.Context(), "default")
		assert.ErrorIs(t, err, appconnect.ErrNotConnected)
		assert.FileExists(t, legacyPath, "explicit -account default must not delete separate unnamed legacy cookies.json")

		discKey, err := connNoCfg.NormalizeAccount(appconnect.Request{Target: TargetAmazon, ForDisconnect: true})
		require.NoError(t, err)
		assert.Equal(t, "file:"+filepath.Clean(legacyPath), discKey, "unnamed disconnect must lock legacy cookies.json")

		discLegacy, err := connNoCfg.Disconnect(t.Context(), "")
		require.NoError(t, err)
		assert.Empty(t, discLegacy.Account)
		assert.Equal(t, legacyPath, discLegacy.StorageLocation)
		assert.NoFileExists(t, legacyPath)
		_, err = connNoCfg.Disconnect(t.Context(), "")
		assert.ErrorIs(t, err, appconnect.ErrNotConnected)
	})

	t.Run("tilde cookie_file, expired refreshed cookies, terminal transport errors, skip-auth-check, and cross-process leases", func(t *testing.T) {
		home := testenv.Isolate(t)

		// 1. Tilde-prefixed cfg.Providers.Amazon.CookieFile expands consistently across Connect, Status, and Disconnect.
		cfgTilde := &config.Config{
			Providers: config.ProvidersConfig{
				Amazon: config.AmazonConfig{CookieFile: "~/custom-amz.json"},
			},
		}
		expandedCustom := filepath.Join(home, "custom-amz.json")
		validCookies := []browserauth.Cookie{
			{Name: "session-id", Value: "sid", Domain: ".amazon.com"},
			{Name: "at-main", Value: "at", Domain: ".amazon.com"},
			{Name: "ubid-main", Value: "ubid", Domain: ".amazon.com"},
			{Name: "session-token", Value: "tok", Domain: ".amazon.com"},
		}
		connTilde := NewAmazonConnector(cfgTilde, discardLogger())
		connTilde.pollInterval = 2 * time.Millisecond
		connTilde.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return newFakeBrowserSession(
				browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
				fakePollStep{
					targets: []browserauth.TargetInfo{{Type: "page", URL: "https://www.amazon.com/your-orders/orders", Title: "Your Orders"}},
					cookies: validCookies,
				},
			), nil
		}
		connTilde.validateCookies = func(cookies []*amazon.Cookie, _ amazon.BrowserFingerprint) ([]*amazon.Cookie, error) {
			return cookies, nil
		}
		svcTilde := appconnect.NewService(discardLogger())
		svcTilde.Register(connTilde)
		snapT, err := svcTilde.Start(t.Context(), appconnect.Request{Target: TargetAmazon})
		require.NoError(t, err)
		sumT, err := svcTilde.Wait(t.Context(), snapT.ID)
		require.NoError(t, err)
		assert.Equal(t, expandedCustom, sumT.StorageLocation)
		assert.FileExists(t, expandedCustom)

		stT, err := connTilde.Status(t.Context())
		require.NoError(t, err)
		assert.True(t, stT.Connected)
		assert.Contains(t, stT.Accounts, "default")

		// 2. Expired refreshed cookies fail with *AmazonAuthCheckError and preserve prior file.
		priorData, err := os.ReadFile(expandedCustom)
		require.NoError(t, err)
		connTilde.validateCookies = func(_ []*amazon.Cookie, _ amazon.BrowserFingerprint) ([]*amazon.Cookie, error) {
			return []*amazon.Cookie{
				{Name: "session-id", Value: "sid", Domain: ".amazon.com", Expires: time.Now().Add(-time.Hour).Unix()},
				{Name: "at-main", Value: "at", Domain: ".amazon.com"},
				{Name: "ubid-main", Value: "ubid", Domain: ".amazon.com"},
				{Name: "session-token", Value: "tok", Domain: ".amazon.com"},
			}, nil
		}
		snapExp, err := svcTilde.Start(t.Context(), appconnect.Request{Target: TargetAmazon})
		require.NoError(t, err)
		_, expErr := svcTilde.Wait(t.Context(), snapExp.ID)
		var authErr *AmazonAuthCheckError
		require.ErrorAs(t, expErr, &authErr)
		afterData, err := os.ReadFile(expandedCustom)
		require.NoError(t, err)
		assert.Equal(t, priorData, afterData, "prior cookie snapshot must remain intact on expired refreshed cookies")

		discTilde, err := svcTilde.Disconnect(t.Context(), TargetAmazon, "")
		require.NoError(t, err)
		assert.Empty(t, discTilde.Account)
		assert.Equal(t, expandedCustom, discTilde.StorageLocation)
		assert.NoFileExists(t, expandedCustom)

		// 3. Legacy SkipValidation saves non-empty cookies even without session-id.
		skipDest := filepath.Join(t.TempDir(), "skip.json")
		connSkip := NewAmazonConnector(&config.Config{}, discardLogger())
		connSkip.pollInterval = 2 * time.Millisecond
		connSkip.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return newFakeBrowserSession(
				browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
				fakePollStep{
					targets: []browserauth.TargetInfo{{Type: "page", URL: "https://www.amazon.com/your-orders/orders", Title: "Your Orders"}},
					cookies: []browserauth.Cookie{{Name: "ubid-main", Value: "only-ubid", Domain: ".amazon.com"}},
				},
			), nil
		}
		svcSkip := appconnect.NewService(discardLogger())
		svcSkip.Register(connSkip)
		snapS, err := svcSkip.Start(t.Context(), appconnect.Request{
			Target:         TargetAmazon,
			CookieFile:     skipDest,
			SkipValidation: true,
		})
		require.NoError(t, err)
		sumS, err := svcSkip.Wait(t.Context(), snapS.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, sumS.Details["cookies"])
		assert.FileExists(t, skipDest)

		// 4. Terminal CDP transport error (ErrTransportClosed + ErrFrameTooLarge) stops polling immediately
		// in BOTH Monarch and Amazon connectors and surfaces ErrFrameTooLarge (NOT context.Canceled).
		frameErr := fmt.Errorf("%w: %w", browserauth.ErrTransportClosed, browserauth.ErrFrameTooLarge)
		connAmzErr := NewAmazonConnector(&config.Config{}, discardLogger())
		connAmzErr.pollInterval = 2 * time.Millisecond
		connAmzErr.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return newFakeBrowserSession(browserauth.BrowserVersion{}, fakePollStep{targetsErr: frameErr}), nil
		}
		svcErr := appconnect.NewService(discardLogger())
		svcErr.Register(connAmzErr)
		snapAE, err := svcErr.Start(t.Context(), appconnect.Request{Target: TargetAmazon, Account: "errtest", Timeout: 10 * time.Second})
		require.NoError(t, err)
		_, amzWaitErr := svcErr.Wait(t.Context(), snapAE.ID)
		require.ErrorIs(t, amzWaitErr, browserauth.ErrFrameTooLarge)
		assert.NotErrorIs(t, amzWaitErr, context.Canceled)

		mStore := newTestCredStore(t)
		connMonErr := NewMonarchConnector(&config.Config{}, mStore, discardLogger())
		connMonErr.pollInterval = 2 * time.Millisecond
		connMonErr.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return newFakeBrowserSession(browserauth.BrowserVersion{}, fakePollStep{targetsErr: frameErr}), nil
		}
		svcErr.Register(connMonErr)
		snapME, err := svcErr.Start(t.Context(), appconnect.Request{Target: TargetMonarch, Timeout: 10 * time.Second})
		require.NoError(t, err)
		_, monWaitErr := svcErr.Wait(t.Context(), snapME.ID)
		require.ErrorIs(t, monWaitErr, browserauth.ErrFrameTooLarge)
		assert.NotErrorIs(t, monWaitErr, context.Canceled)

		// 5. Cross-process advisory lease blocks a separate Service's Disconnect while Connect holds the lease.
		enteredMon := make(chan struct{})
		releaseMon := make(chan struct{})
		connMonA := NewMonarchConnector(&config.Config{}, mStore, discardLogger())
		connMonA.pollInterval = 2 * time.Millisecond
		connMonA.launchBrowser = func(ctx context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			close(enteredMon)
			select {
			case <-releaseMon:
			case <-ctx.Done():
			}
			return nil, context.Canceled
		}
		svcA := appconnect.NewService(discardLogger())
		svcA.Register(connMonA)
		snapA, err := svcA.Start(t.Context(), appconnect.Request{Target: TargetMonarch})
		require.NoError(t, err)
		<-enteredMon

		// Separate Service (simulating second CLI process) cannot disconnect while first process holds lease.
		connMonB := NewMonarchConnector(&config.Config{}, mStore, discardLogger())
		svcB := appconnect.NewService(discardLogger())
		svcB.Register(connMonB)
		_, err = svcB.Disconnect(t.Context(), TargetMonarch, "")
		assert.ErrorIs(t, err, procguard.ErrLocked)

		close(releaseMon)
		_, _ = svcA.Wait(t.Context(), snapA.ID)

		// 6. Existing managed Amazon profile with 0755 permissions is tightened to 0700 by PrepareAmazonProfile.
		if runtime.GOOS != "windows" {
			existingProf := filepath.Join(home, ".itemize", "amazon", "tighten")
			require.NoError(t, os.MkdirAll(existingProf, 0o755))
			require.NoError(t, os.Chmod(existingProf, 0o755))
			gotProf, err := PrepareAmazonProfile("tighten")
			require.NoError(t, err)
			assert.Equal(t, existingProf, gotProf)
			profInfo, err := os.Stat(existingProf)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o700), profInfo.Mode().Perm())
		}

		// 7. Monarch lease never collides with ITEMIZE_CREDENTIALS_FILE even if named connect-monarch.lock.
		specialCredPath := filepath.Join(t.TempDir(), "connect-monarch.lock")
		require.NoError(t, os.WriteFile(specialCredPath, []byte("precious-creds"), 0o600))
		t.Setenv("ITEMIZE_CREDENTIALS_FILE", specialCredPath)
		lease, err := acquireResourceLease(TargetMonarch, specialCredPath, "connect monarch")
		require.NoError(t, err)
		lease.Release()
		afterCred, err := os.ReadFile(specialCredPath)
		require.NoError(t, err)
		assert.Equal(t, "precious-creds", string(afterCred))

		// 8. Default credentials path and explicit ITEMIZE_CREDENTIALS_FILE pointing at that
		// same default path share one cross-process lease.
		t.Setenv("ITEMIZE_DISABLE_KEYCHAIN", "1")
		t.Setenv("ITEMIZE_CREDENTIALS_FILE", "")
		defaultCredPath, err := credentials.DefaultCredentialsPath()
		require.NoError(t, err)
		defStoreA := credentials.DefaultStore(discardLogger())
		connDefA := NewMonarchConnector(&config.Config{}, defStoreA, discardLogger())
		leaseDefA, err := connDefA.acquireCrossProcessLease("connect monarch")
		require.NoError(t, err)

		t.Setenv("ITEMIZE_CREDENTIALS_FILE", defaultCredPath)
		defStoreB := credentials.DefaultStore(discardLogger())
		connDefB := NewMonarchConnector(&config.Config{}, defStoreB, discardLogger())
		_, err = connDefB.Disconnect(t.Context(), "")
		assert.ErrorIs(t, err, procguard.ErrLocked)
		leaseDefA.Release()

		// 9. Injected FileStore preserves lease identity independent of ITEMIZE_CREDENTIALS_FILE
		// without probing the OS keyring.
		explicitFile := filepath.Join(t.TempDir(), "explicit-creds.json")
		t.Setenv("ITEMIZE_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "env-a.json"))
		fsA := credentials.NewFileStore(explicitFile)
		connExpA := NewMonarchConnector(&config.Config{}, fsA, discardLogger())
		leaseExpA, err := connExpA.acquireCrossProcessLease("connect monarch")
		require.NoError(t, err)

		t.Setenv("ITEMIZE_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "env-b.json"))
		fsB := credentials.NewFileStore(explicitFile)
		connExpB := NewMonarchConnector(&config.Config{}, fsB, discardLogger())
		_, err = connExpB.Disconnect(t.Context(), "")
		assert.ErrorIs(t, err, procguard.ErrLocked)
		leaseExpA.Release()

		// Keyring-backed fallbackStore must NOT probe the OS keyring when acquiring a lease.
		var krCalls int
		krStore := credentials.NewStore(credentials.StoreOptions{
			Keyring:    &countingKeyring{calls: &krCalls},
			FilePath:   explicitFile,
			GOOS:       "darwin",
			WarnWriter: io.Discard,
		})
		connKR := NewMonarchConnector(&config.Config{}, krStore, discardLogger())
		krLease, err := connKR.acquireCrossProcessLease("connect monarch")
		require.NoError(t, err)
		assert.Zero(t, krCalls, "acquireCrossProcessLease must not probe the OS keyring")
		krLease.Release()

		// 10. Amazon lease identity depends only on the canonical cookie destination,
		// not on ITEMIZE_CREDENTIALS_FILE, and places zero lock files beside the snapshot.
		sharedAmzDir := t.TempDir()
		sharedAmzFile := filepath.Join(sharedAmzDir, "cookies-shared.json")
		require.NoError(t, replaceAmazonCookieSnapshotForTest(sharedAmzFile, []*amazon.Cookie{
			{Name: "session-id", Value: "s", Domain: ".amazon.com"},
		}, amazon.BrowserFingerprint{}))
		t.Setenv("ITEMIZE_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "env-amz-a.json"))
		amzLease, err := acquireResourceLease(TargetAmazon, sharedAmzFile, "connect amazon")
		require.NoError(t, err)
		t.Setenv("ITEMIZE_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "env-amz-b.json"))
		connAmzB := NewAmazonConnector(&config.Config{
			Providers: config.ProvidersConfig{Amazon: config.AmazonConfig{CookieFile: sharedAmzFile}},
		}, discardLogger())
		_, err = connAmzB.Disconnect(t.Context(), "")
		assert.ErrorIs(t, err, procguard.ErrLocked)
		entries, err := os.ReadDir(sharedAmzDir)
		require.NoError(t, err)
		for _, entry := range entries {
			if !entry.IsDir() {
				assert.Equal(t, "cookies-shared.json", entry.Name(), "snapshot directory must not contain loose lease files")
			}
		}
		amzLease.Release()

		// 11. Custom Amazon Disconnect refuses empty directories and non-snapshot regular files,
		// preserving data at mistaken cookie_file paths, while still removing genuine snapshots.
		emptyDirTarget := filepath.Join(t.TempDir(), "empty-dir")
		require.NoError(t, os.MkdirAll(emptyDirTarget, 0o700))
		connBadDir := NewAmazonConnector(&config.Config{
			Providers: config.ProvidersConfig{Amazon: config.AmazonConfig{CookieFile: emptyDirTarget}},
		}, discardLogger())
		_, err = connBadDir.Disconnect(t.Context(), "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "non-regular")
		assert.DirExists(t, emptyDirTarget)

		for _, tc := range []struct {
			name    string
			content string
		}{
			{"plain_text", "important personal notes"},
			{"unrelated_json", `{"name":"my-app","version":"1.0.0"}`},
			{"empty_object", `{}`},
			{"empty_cookies_no_timestamp", `{"cookies":[]}`},
			{"non_amazon_cookies", `{"cookies":[{"name":"sid","value":"1","domain":"example.com"}]}`},
		} {
			badFile := filepath.Join(t.TempDir(), tc.name+".json")
			require.NoError(t, os.WriteFile(badFile, []byte(tc.content), 0o600))
			connBadFile := NewAmazonConnector(&config.Config{
				Providers: config.ProvidersConfig{Amazon: config.AmazonConfig{CookieFile: badFile}},
			}, discardLogger())
			_, dErr := connBadFile.Disconnect(t.Context(), "")
			require.Error(t, dErr, "case %s must be refused", tc.name)
			assert.Contains(t, dErr.Error(), "not an Amazon cookie snapshot")
			assert.FileExists(t, badFile, "case %s must leave file untouched", tc.name)
		}

		// Valid Amazon snapshot at custom cookie_file still disconnects cleanly.
		discValid, err := connAmzB.Disconnect(t.Context(), "")
		require.NoError(t, err)
		assert.Empty(t, discValid.Account)
		assert.Equal(t, sharedAmzFile, discValid.StorageLocation)
		assert.NoFileExists(t, sharedAmzFile)
	})

	t.Run("headless mode succeeds when authenticated Orders tab coexists with stale sign-in tab", func(t *testing.T) {
		home := testenv.Isolate(t)
		profileDir := filepath.Join(home, "profile-two-tabs")
		require.NoError(t, os.MkdirAll(profileDir, 0o700))
		destFile := filepath.Join(t.TempDir(), "headless.json")

		conn := NewAmazonConnector(&config.Config{}, discardLogger())
		conn.pollInterval = 2 * time.Millisecond
		conn.launchBrowser = func(_ context.Context, opts browserauth.LaunchOptions) (browserSession, error) {
			assert.True(t, opts.Headless)
			return newFakeBrowserSession(
				browserauth.BrowserVersion{Product: "HeadlessChrome/152.0.0.0"},
				fakePollStep{
					targets: []browserauth.TargetInfo{
						{Type: "page", URL: "https://www.amazon.com/ap/signin?stale=1", Title: "Amazon Sign-In"},
						{Type: "page", URL: "https://www.amazon.com/your-orders/orders", Title: "Your Orders"},
					},
					cookies: []browserauth.Cookie{
						{Name: "session-id", Value: "sid", Domain: ".amazon.com"},
						{Name: "at-main", Value: "at", Domain: ".amazon.com"},
						{Name: "ubid-main", Value: "ubid", Domain: ".amazon.com"},
						{Name: "session-token", Value: "tok", Domain: ".amazon.com"},
					},
				},
			), nil
		}
		conn.validateCookies = func(cookies []*amazon.Cookie, _ amazon.BrowserFingerprint) ([]*amazon.Cookie, error) {
			return cookies, nil
		}

		svc := appconnect.NewService(discardLogger())
		svc.Register(conn)
		snap, err := svc.Start(t.Context(), appconnect.Request{
			Target:     TargetAmazon,
			ProfileDir: profileDir,
			CookieFile: destFile,
			Headless:   true,
		})
		require.NoError(t, err)
		sum, err := svc.Wait(t.Context(), snap.ID)
		require.NoError(t, err)
		assert.Equal(t, destFile, sum.StorageLocation)
		assert.FileExists(t, destFile)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type countingKeyring struct {
	calls *int
}

func (k *countingKeyring) Get(_, _ string) (string, error) {
	*k.calls++
	return "", credentials.ErrKeyringNotFound
}

func (k *countingKeyring) Set(_, _, _ string) error {
	*k.calls++
	return nil
}

func (k *countingKeyring) Delete(_, _ string) error {
	*k.calls++
	return nil
}

func TestConnectLease_CrossProcessDifferentHomeAndEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX flock cross-process lease subprocess check runs on macOS/Linux")
	}

	homeA := t.TempDir()
	homeB := t.TempDir()
	t.Setenv("HOME", homeA)
	t.Setenv("USERPROFILE", homeA)
	t.Setenv("ITEMIZE_CREDENTIALS_FILE", filepath.Join(homeA, "env-a.json"))

	// 1. Monarch explicit FileStore: child process with DIFFERENT HOME and
	// DIFFERENT ITEMIZE_CREDENTIALS_FILE must hit procguard.ErrLocked.
	sharedCreds := filepath.Join(t.TempDir(), "shared-creds.json")
	connMon := NewMonarchConnector(&config.Config{}, credentials.NewFileStore(sharedCreds), discardLogger())
	monLease, err := connMon.acquireCrossProcessLease("connect monarch")
	require.NoError(t, err)
	defer monLease.Release()

	cmdMon := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestConnectLeaseSubprocessHelper$")
	cmdMon.Env = append(os.Environ(),
		"GO_WANT_CONNECT_LEASE_HELPER=monarch",
		"CONNECT_LEASE_TARGET="+sharedCreds,
		"HOME="+homeB,
		"USERPROFILE="+homeB,
		"ITEMIZE_CREDENTIALS_FILE="+filepath.Join(homeB, "env-b.json"),
	)
	outMon, err := cmdMon.CombinedOutput()
	require.NoError(t, err, "child Monarch subprocess failed: %s", string(outMon))
	assert.Contains(t, string(outMon), "LOCKED")
	monLease.Release()

	// 2. Amazon custom cookie file: child process with DIFFERENT HOME, DIFFERENT
	// ITEMIZE_CREDENTIALS_FILE, and (on macOS) different basename casing must hit procguard.ErrLocked.
	sharedAmzDir := t.TempDir()
	sharedAmz := filepath.Join(sharedAmzDir, "cookies-shared.json")
	require.NoError(t, replaceAmazonCookieSnapshotForTest(sharedAmz, []*amazon.Cookie{
		{Name: "session-id", Value: "s", Domain: ".amazon.com"},
	}, amazon.BrowserFingerprint{}))
	amzLease, err := acquireResourceLease(TargetAmazon, sharedAmz, "connect amazon")
	require.NoError(t, err)
	defer amzLease.Release()

	childAmzTarget := sharedAmz
	if runtime.GOOS == "darwin" {
		childAmzTarget = filepath.Join(sharedAmzDir, "COOKIES-SHARED.JSON")
	}
	cmdAmz := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestConnectLeaseSubprocessHelper$")
	cmdAmz.Env = append(os.Environ(),
		"GO_WANT_CONNECT_LEASE_HELPER=amazon",
		"CONNECT_LEASE_TARGET="+childAmzTarget,
		"HOME="+homeB,
		"USERPROFILE="+homeB,
		"ITEMIZE_CREDENTIALS_FILE="+filepath.Join(homeB, "env-b.json"),
	)
	outAmz, err := cmdAmz.CombinedOutput()
	require.NoError(t, err, "child Amazon subprocess failed: %s", string(outAmz))
	assert.Contains(t, string(outAmz), "LOCKED")
	amzLease.Release()
}

type fallbackCleanupStore struct {
	credentials.Store
	cleanupErr error
}

func (f *fallbackCleanupStore) Set(ctx context.Context, rec credentials.Record) error {
	if err := f.Store.Set(ctx, rec); err != nil {
		return err
	}
	return f.cleanupErr
}

func TestMonarchConnector_FallbackCleanupWarningCommitsKeyringSession(t *testing.T) {
	testenv.Isolate(t)
	t.Setenv("MONARCH_COOKIE", "")

	base := newTestCredStore(t)
	store := &fallbackCleanupStore{
		Store: base,
		cleanupErr: &credentials.FallbackCleanupError{
			Provider: credentials.ProviderMonarch,
			Err:      errors.New("permission denied removing fallback file"),
		},
	}
	conn := NewMonarchConnector(&config.Config{}, store, discardLogger())
	conn.validateCookie = func(_ context.Context, _ string) (int, error) { return 12, nil }

	svc := appconnect.NewService(discardLogger())
	svc.Register(conn)
	snap, err := svc.Start(t.Context(), appconnect.Request{
		Target:     TargetMonarch,
		PasteInput: "session_id=kr-ok; csrftoken=c",
	})
	require.NoError(t, err)
	sum, err := svc.Wait(t.Context(), snap.ID)
	require.NoError(t, err)
	assert.Equal(t, credentials.BackendKeyring, sum.StorageBackend)
	assert.Contains(t, sum.ShadowWarning, "failed to retire superseded fallback file copy")
}

func TestConnectLeaseSubprocessHelper(t *testing.T) {
	mode := os.Getenv("GO_WANT_CONNECT_LEASE_HELPER")
	if mode == "" {
		return
	}
	target := os.Getenv("CONNECT_LEASE_TARGET")
	switch mode {
	case "monarch":
		conn := NewMonarchConnector(&config.Config{}, credentials.NewFileStore(target), discardLogger())
		_, err := conn.Disconnect(t.Context(), "")
		if !errors.Is(err, procguard.ErrLocked) {
			t.Fatalf("expected procguard.ErrLocked, got %v", err)
		}
		fmt.Println("LOCKED")
	case "amazon":
		conn := NewAmazonConnector(&config.Config{
			Providers: config.ProvidersConfig{Amazon: config.AmazonConfig{CookieFile: target}},
		}, discardLogger())
		_, err := conn.Disconnect(t.Context(), "")
		if !errors.Is(err, procguard.ErrLocked) {
			t.Fatalf("expected procguard.ErrLocked, got %v", err)
		}
		fmt.Println("LOCKED")
	default:
		t.Fatalf("unknown helper mode %q", mode)
	}
}

func replaceAmazonCookieSnapshotForTest(destination string, cookies []*amazon.Cookie, fingerprint amazon.BrowserFingerprint) error {
	now := time.Now().UTC()
	return replaceAmazonCookieSnapshotAt(destination, prepareAmazonCookies(cookies, now), fingerprint, now)
}
