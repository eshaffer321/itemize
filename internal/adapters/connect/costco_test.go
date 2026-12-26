package connect

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	costcogo "github.com/eshaffer321/costco-go/pkg/costco"
	"github.com/eshaffer321/itemize/internal/adapters/browserauth"
	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeTestJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	raw, err := json.Marshal(claims)
	require.NoError(t, err)
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return hdr + "." + payload + ".test-sig"
}

func makeMSALEntryJSON(t *testing.T, credType, secret, clientID, env, homeAccountID, expiresOn string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"homeAccountId":  homeAccountID,
		"environment":    env,
		"credentialType": credType,
		"secret":         secret,
		"clientId":       clientID,
		"expiresOn":      expiresOn,
	})
	require.NoError(t, err)
	return string(raw)
}

func testCostcoHTTPClient(fn func(*http.Request) (*http.Response, error)) *http.Client {
	return httpsec.WrapSafeClient(&http.Client{
		Timeout:   5 * time.Second,
		Transport: roundTripFunc(fn),
	}, 5*time.Second, "Costco", true)
}

func setIsolatedCostcoDir(t *testing.T) string {
	t.Helper()
	testenv.Isolate(t)
	dir := filepath.Join(t.TempDir(), ".costco")
	t.Setenv("COSTCO_TEST_CONFIG_PATH", dir)
	t.Setenv("COSTCO_WAREHOUSE", "")
	return dir
}

func TestCostcoConnector_BrowserConnect(t *testing.T) {
	t.Run("zero page CDP during signin, harvests localStorage MSAL tokens, closes browser before commit, and round-trips via costco-go", func(t *testing.T) {
		costcoDir := setIsolatedCostcoDir(t)
		fixedNow := time.Date(2026, 12, 15, 3, 15, 0, 0, time.UTC)
		expTime := fixedNow.Add(15 * time.Minute)
		idTok := makeTestJWT(t, map[string]any{
			"acr":   "B2C_1A_SSO_WCS_signup_signin_221",
			"aud":   costcogo.ClientID,
			"exp":   expTime.Unix(),
			"email": "member@example.com",
		})
		refreshTok := "rt-live-token-123"

		fakeSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.7977.65"},
			// Poll 1: initial myaccount page before redirect to signin -> MUST NOT call DOMStorage.
			fakePollStep{
				targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://www.costco.com/myaccount/"}},
			},
			// Poll 2: active signin.costco.com login -> MUST NOT call DOMStorage.
			fakePollStep{
				targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://signin.costco.com/e0714dd4/B2C_1A_SSO_WCS_signup_signin_221/oauth2/v2.0/authorize"}},
			},
			// Poll 3: returned to www.costco.com before MSAL finishes writing tokens.
			fakePollStep{
				targets:      []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://www.costco.com/myaccount"}},
				localStorage: []browserauth.DOMStorageEntry{{Key: "transcendEmailAccessToken", Value: "other"}},
			},
			// Poll 4: MSAL IdToken + RefreshToken + preferredWarehouse populated in localStorage.
			fakePollStep{
				targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://www.costco.com/myaccount/"}},
				localStorage: []browserauth.DOMStorageEntry{
					{Key: "preferredWarehouse", Value: `{"warehouseNumber":"421","name":"Test Warehouse"}`},
					{Key: "msal." + costcogo.ClientID + ".active-account-filters", Value: `{"homeAccountId":"acct-1.b2c","localAccountId":"acct-1"}`},
					// Decoy unrelated MSAL entry should be ignored in favor of costcogo.ClientID + signin.costco.com.
					{Key: "00-decoy-id", Value: makeMSALEntryJSON(t, "IdToken", "wrong-id", "other-client", "login.microsoftonline.com", "acct-9.other", "")},
					{Key: "msal-id-1", Value: makeMSALEntryJSON(t, "IdToken", idTok, costcogo.ClientID, costcoSignInHost, "acct-1.b2c", "")},
					{Key: "msal-rt-1", Value: makeMSALEntryJSON(t, "RefreshToken", refreshTok, costcogo.ClientID, costcoSignInHost, "acct-1.b2c", "")},
				},
			},
		)

		var (
			launchOpts            browserauth.LaunchOptions
			validatedWarehouse    string
			browserClosedAtCommit bool
			emittedStates         []string
		)
		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		conn.pollInterval = 5 * time.Millisecond
		conn.now = func() time.Time { return fixedNow }
		conn.launchBrowser = func(_ context.Context, opts browserauth.LaunchOptions) (browserSession, error) {
			launchOpts = opts
			return fakeSess, nil
		}
		conn.validateTokens = func(_ context.Context, tokens *costcogo.StoredTokens, warehouse string) error {
			assert.Equal(t, idTok, tokens.IDToken)
			assert.Equal(t, refreshTok, tokens.RefreshToken)
			assert.True(t, tokens.RefreshTokenExpiresAt.IsZero(), "empty MSAL expiresOn must not write an already-expired RefreshTokenExpiresAt")
			validatedWarehouse = warehouse
			return nil
		}

		summary, err := conn.Connect(
			t.Context(),
			appconnect.Request{Target: TargetCostco},
			func(state, _ string) { emittedStates = append(emittedStates, state) },
			func(fn func(context.Context) error) error {
				browserClosedAtCommit = fakeSess.closed.Load()
				return fn(t.Context())
			},
		)
		require.NoError(t, err)
		require.NotNil(t, summary)

		assert.True(t, launchOpts.Ephemeral)
		assert.Empty(t, launchOpts.ProfileDir)
		assert.Equal(t, costcoOrdersURL, launchOpts.StartURL)
		assert.True(t, browserClosedAtCommit, "ephemeral browser must close before entering StateCommitting")
		assert.Equal(t, "421", validatedWarehouse)
		// Poll 3 checked localStorage + sessionStorage (2 calls), Poll 4 found both in localStorage (1 call) -> 3 total, ZERO on polls 1-2.
		assert.Equal(t, []domStorageCall{
			{targetID: "T1", origin: costcoOrigin, isLocal: true},
			{targetID: "T1", origin: costcoOrigin, isLocal: false},
			{targetID: "T1", origin: costcoOrigin, isLocal: true},
		}, fakeSess.DOMStorageCalls())
		assert.Contains(t, emittedStates, appconnect.StateStarting)
		assert.Contains(t, emittedStates, appconnect.StateWaitingForLogin)
		assert.Contains(t, emittedStates, appconnect.StateValidating)

		expectedTokenPath := filepath.Join(costcoDir, "tokens.json")
		assert.Equal(t, TargetCostco, summary.Target)
		assert.Equal(t, "file", summary.StorageBackend)
		assert.Equal(t, expectedTokenPath, summary.StorageLocation)
		assert.Equal(t, expTime.Unix(), summary.ExpiresAt.Unix())
		assert.Equal(t, "421", summary.Details["warehouse"])
		assert.Equal(t, true, summary.Details["has_refresh_token"])
		assert.NotContains(t, summary.Details, "email", "summary details must stay PII-free")

		// Round-trip directly via costco-go loaders!
		loadedTokens, err := costcogo.LoadTokens()
		require.NoError(t, err)
		require.NotNil(t, loadedTokens)
		assert.Equal(t, idTok, loadedTokens.IDToken)
		assert.Equal(t, refreshTok, loadedTokens.RefreshToken)
		assert.Equal(t, expTime.Unix(), loadedTokens.TokenExpiry.Unix())
		assert.True(t, loadedTokens.RefreshTokenExpiresAt.IsZero())

		loadedCfg, err := LoadCostcoConfig(filepath.Join(costcoDir, "config.json"), "")
		require.NoError(t, err)
		require.NotNil(t, loadedCfg)
		assert.Equal(t, "member@example.com", loadedCfg.Email)
		assert.Equal(t, "421", loadedCfg.WarehouseNumber)

		if runtime.GOOS != "windows" {
			tokInfo, statErr := os.Stat(expectedTokenPath)
			require.NoError(t, statErr)
			assert.Equal(t, os.FileMode(0o600), tokInfo.Mode().Perm())
			cfgInfo, statErr := os.Stat(filepath.Join(costcoDir, "config.json"))
			require.NoError(t, statErr)
			assert.Equal(t, os.FileMode(0o600), cfgInfo.Mode().Perm())
		}

		// Status reflects connected state with token expiry.
		st, err := conn.Status(t.Context())
		require.NoError(t, err)
		assert.True(t, st.Connected)
		assert.Equal(t, "file", st.Source)
		assert.Equal(t, expTime.Unix(), st.ExpiresAt.Unix())
	})

	t.Run("falls back to sessionStorage when localStorage lacks refresh token and prefers active account", func(t *testing.T) {
		costcoDir := setIsolatedCostcoDir(t)
		fixedNow := time.Date(2026, 12, 15, 3, 15, 0, 0, time.UTC)
		activeID := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(20 * time.Minute).Unix(), "emails": []string{"active@example.com"}})
		staleID := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(5 * time.Minute).Unix(), "email": "stale@example.com"})
		expRefresh := fmt.Sprintf("%d", fixedNow.Add(90*24*time.Hour).Unix())

		fakeSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			fakePollStep{targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "iframe", URL: "https://signin.costco.com/authorize"}}},
			fakePollStep{
				targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://www.costco.com/myaccount/"}},
				localStorage: []browserauth.DOMStorageEntry{
					{Key: "msal." + costcogo.ClientID + ".active-account", Value: `"uid-active"`},
					{Key: "a-stale-id", Value: makeMSALEntryJSON(t, "IdToken", staleID, costcogo.ClientID, costcoSignInHost, "uid-old.b2c", "")},
					{Key: "z-active-id", Value: makeMSALEntryJSON(t, "IdToken", activeID, costcogo.ClientID, costcoSignInHost, "uid-active.b2c", "")},
				},
				sessionStorage: []browserauth.DOMStorageEntry{
					{Key: "rt-old", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-stale", costcogo.ClientID, costcoSignInHost, "uid-old.b2c", expRefresh)},
					{Key: "rt-active", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-active", costcogo.ClientID, costcoSignInHost, "uid-active.b2c", expRefresh)},
				},
			},
		)

		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		conn.pollInterval = 5 * time.Millisecond
		conn.now = func() time.Time { return fixedNow }
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) { return fakeSess, nil }
		conn.validateTokens = func(_ context.Context, tokens *costcogo.StoredTokens, warehouse string) error {
			assert.Equal(t, activeID, tokens.IDToken)
			assert.Equal(t, "rt-active", tokens.RefreshToken)
			assert.WithinDuration(t, fixedNow.Add(90*24*time.Hour), tokens.RefreshTokenExpiresAt, time.Second)
			assert.Equal(t, costcogo.DefaultWarehouse, warehouse)
			return nil
		}

		summary, err := conn.Connect(t.Context(), appconnect.Request{Target: TargetCostco}, func(_, _ string) {}, func(fn func(context.Context) error) error {
			return fn(t.Context())
		})
		require.NoError(t, err)
		assert.Equal(t, costcogo.DefaultWarehouse, summary.Details["warehouse"])

		loadedCfg, err := LoadCostcoConfig(filepath.Join(costcoDir, "config.json"), "")
		require.NoError(t, err)
		assert.Equal(t, "active@example.com", loadedCfg.Email)
	})

	t.Run("resets validation retry counter when harvested tokens change and fails after max retries on identical failing tokens", func(t *testing.T) {
		_ = setIsolatedCostcoDir(t)
		fixedNow := time.Date(2026, 12, 15, 3, 15, 0, 0, time.UTC)
		tok1 := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(15 * time.Minute).Unix()})
		tok2 := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(25 * time.Minute).Unix()})

		stepWith := func(idTok, rt string) fakePollStep {
			return fakePollStep{
				targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://www.costco.com/myaccount/"}},
				localStorage: []browserauth.DOMStorageEntry{
					{Key: "id", Value: makeMSALEntryJSON(t, "IdToken", idTok, costcogo.ClientID, costcoSignInHost, "a.b", "")},
					{Key: "rt", Value: makeMSALEntryJSON(t, "RefreshToken", rt, costcogo.ClientID, costcoSignInHost, "a.b", "")},
				},
			}
		}

		// Two failures on tok1, then switch to tok2 -> resets counter and succeeds on attempt 3 of tok2.
		fakeSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			fakePollStep{targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://signin.costco.com/authorize"}}},
			stepWith(tok1, "rt1"),
			stepWith(tok1, "rt1"),
			stepWith(tok2, "rt2"),
			stepWith(tok2, "rt2"),
			stepWith(tok2, "rt2"),
		)

		calls := 0
		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		conn.pollInterval = 5 * time.Millisecond
		conn.now = func() time.Time { return fixedNow }
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) { return fakeSess, nil }
		conn.validateTokens = func(_ context.Context, tokens *costcogo.StoredTokens, _ string) error {
			calls++
			if tokens.IDToken == tok2 && calls == 5 {
				return nil
			}
			return errors.New("still settling")
		}

		_, err := conn.Connect(t.Context(), appconnect.Request{Target: TargetCostco}, func(_, _ string) {}, func(fn func(context.Context) error) error {
			return fn(t.Context())
		})
		require.NoError(t, err)
		assert.Equal(t, 5, calls)

		// Identical failing tokens fail on attempt 3 (maxCostcoValRetries).
		failSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			fakePollStep{targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://signin.costco.com/authorize"}}},
			stepWith(tok1, "rt1"),
		)
		failCalls := 0
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) { return failSess, nil }
		conn.validateTokens = func(_ context.Context, _ *costcogo.StoredTokens, _ string) error {
			failCalls++
			return errors.New("rejected 401")
		}
		_, err = conn.Connect(t.Context(), appconnect.Request{Target: TargetCostco}, func(_, _ string) {}, func(fn func(context.Context) error) error {
			return fn(t.Context())
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "costco session validation failed")
		assert.Equal(t, maxCostcoValRetries, failCalls)
	})

	t.Run("handles unsupported OS, browser closure, transport error, and transient DOMStorage error", func(t *testing.T) {
		_ = setIsolatedCostcoDir(t)
		fixedNow := time.Date(2026, 12, 15, 3, 15, 0, 0, time.UTC)
		idTok := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(15 * time.Minute).Unix()})

		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		conn.pollInterval = 5 * time.Millisecond
		conn.now = func() time.Time { return fixedNow }

		// Unsupported OS guides user to -paste.
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return nil, browserauth.ErrBrowserUnsupported
		}
		_, err := conn.Connect(t.Context(), appconnect.Request{Target: TargetCostco}, func(_, _ string) {}, func(fn func(context.Context) error) error {
			return fn(t.Context())
		})
		require.ErrorIs(t, err, browserauth.ErrBrowserUnsupported)
		assert.Contains(t, err.Error(), "itemize connect costco -paste")

		// Browser closed mid-login maps to ErrBrowserClosed + context.Canceled.
		closedSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			fakePollStep{closeNow: true},
		)
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) { return closedSess, nil }
		_, err = conn.Connect(t.Context(), appconnect.Request{Target: TargetCostco}, func(_, _ string) {}, func(fn func(context.Context) error) error {
			return fn(t.Context())
		})
		require.ErrorIs(t, err, browserauth.ErrBrowserClosed)
		require.ErrorIs(t, err, context.Canceled)

		// Transport closed during DOMStorage propagates ErrTransportClosed.
		transportSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			fakePollStep{targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://signin.costco.com/authorize"}}},
			fakePollStep{
				targets:         []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://www.costco.com/myaccount/"}},
				localStorageErr: browserauth.ErrTransportClosed,
			},
		)
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			return transportSess, nil
		}
		_, err = conn.Connect(t.Context(), appconnect.Request{Target: TargetCostco}, func(_, _ string) {}, func(fn func(context.Context) error) error {
			return fn(t.Context())
		})
		require.ErrorIs(t, err, browserauth.ErrTransportClosed)

		// Transient DOMStorage error during redirect recovers cleanly on the next poll.
		recoverSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			fakePollStep{targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://signin.costco.com/authorize"}}},
			fakePollStep{
				targets:         []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://www.costco.com/myaccount/"}},
				localStorageErr: errors.New("frame navigated"),
			},
			fakePollStep{
				targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://www.costco.com/myaccount/"}},
				localStorage: []browserauth.DOMStorageEntry{
					{Key: "id", Value: makeMSALEntryJSON(t, "IdToken", idTok, costcogo.ClientID, costcoSignInHost, "a.b", "")},
					{Key: "rt", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-ok", costcogo.ClientID, costcoSignInHost, "a.b", "")},
				},
			},
		)
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) { return recoverSess, nil }
		conn.validateTokens = func(_ context.Context, _ *costcogo.StoredTokens, _ string) error { return nil }
		_, err = conn.Connect(t.Context(), appconnect.Request{Target: TargetCostco}, func(_, _ string) {}, func(fn func(context.Context) error) error {
			return fn(t.Context())
		})
		require.NoError(t, err)
	})
}

func TestCostcoConnector_PasteAndValidation(t *testing.T) {
	t.Run("parses pasted OAuth token JSON, preserves existing custom warehouse, and validates via live GraphQL handler", func(t *testing.T) {
		costcoDir := setIsolatedCostcoDir(t)
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(costcoDir, "config.json"), []byte(`{"email":"old@example.com","warehouse_number":"999"}`), 0o600))

		fixedNow := time.Date(2026, 12, 15, 3, 15, 0, 0, time.UTC)
		expTime := fixedNow.Add(15 * time.Minute)
		idTok := makeTestJWT(t, map[string]any{"exp": expTime.Unix(), "email": "new@example.com"})

		var gotAuth, gotClientID, gotWCS, gotWarehouse string
		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		conn.now = func() time.Time { return fixedNow }
		conn.graphQLEndpoint = "https://ecom-api.costco.com/ebusiness/order/v1/orders/graphql"
		conn.httpClient = testCostcoHTTPClient(func(r *http.Request) (*http.Response, error) {
			gotAuth = r.Header.Get(costcogo.HeaderAuthorization)
			gotClientID = r.Header.Get(costcogo.HeaderClientIdentifier)
			gotWCS = r.Header.Get(costcogo.HeaderWCSClientID)
			var req costcogo.GraphQLRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			gotWarehouse, _ = req.Variables["warehouseNumber"].(string)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":{"getOnlineOrders":[{"pageNumber":1,"pageSize":1,"totalNumberOfRecords":0,"bcOrders":[]}]}}`)),
				Request:    r,
			}, nil
		})

		pasteJSON := fmt.Sprintf(`{"id_token":%q,"refresh_token":"rt-pasted","refresh_token_expires_in":7776000}`, idTok)
		summary, err := conn.Connect(
			t.Context(),
			appconnect.Request{Target: TargetCostco, PasteInput: pasteJSON},
			func(_, _ string) {},
			func(fn func(context.Context) error) error { return fn(t.Context()) },
		)
		require.NoError(t, err)
		assert.Equal(t, "Bearer "+idTok, gotAuth)
		assert.Equal(t, costcogo.ClientIdentifier, gotClientID)
		assert.Equal(t, costcogo.WCSClientID, gotWCS)
		assert.Equal(t, "999", gotWarehouse)
		assert.Equal(t, "999", summary.Details["warehouse"])

		loadedTokens, err := costcogo.LoadTokens()
		require.NoError(t, err)
		assert.Equal(t, idTok, loadedTokens.IDToken)
		assert.Equal(t, "rt-pasted", loadedTokens.RefreshToken)
		assert.Equal(t, fixedNow.Add(7776000*time.Second), loadedTokens.RefreshTokenExpiresAt)

		loadedCfg, err := LoadCostcoConfig(filepath.Join(costcoDir, "config.json"), "")
		require.NoError(t, err)
		assert.Equal(t, "new@example.com", loadedCfg.Email)
		assert.Equal(t, "999", loadedCfg.WarehouseNumber)
	})

	t.Run("defaultValidateTokens classifies HTTP 401/403/500, GraphQL errors, empty payloads, and sanitizes transport errors", func(t *testing.T) {
		cases := []struct {
			name    string
			status  int
			body    string
			wantErr string
		}{
			{name: "401 unauthorized", status: http.StatusUnauthorized, body: `secret-body`, wantErr: "HTTP 401"},
			{name: "403 forbidden", status: http.StatusForbidden, body: `forbidden`, wantErr: "HTTP 403"},
			{name: "500 server error", status: http.StatusInternalServerError, body: `oops`, wantErr: "HTTP 500"},
			{name: "invalid JSON", status: http.StatusOK, body: `<html>blocked</html>`, wantErr: "decode Costco validation response"},
			{name: "GraphQL errors", status: http.StatusOK, body: `{"errors":[{"message":"invalid token"}]}`, wantErr: "invalid token"},
			{name: "empty getOnlineOrders", status: http.StatusOK, body: `{"data":{"getOnlineOrders":[]}}`, wantErr: "no order data"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				conn := NewCostcoConnector(&config.Config{}, discardLogger())
				conn.graphQLEndpoint = "https://ecom-api.costco.com/ebusiness/order/v1/orders/graphql"
				conn.httpClient = testCostcoHTTPClient(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: tc.status,
						Header:     http.Header{},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
						Request:    r,
					}, nil
				})
				err := conn.defaultValidateTokens(t.Context(), &costcogo.StoredTokens{IDToken: "tok-secret-123"}, "847")
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.NotContains(t, err.Error(), "tok-secret-123")
				assert.NotContains(t, err.Error(), "secret-body")
			})
		}

		// GraphQL error text is sanitized (redacting echoed secrets) and truncated to a bounded length.
		longSecretErr := "Bearer eyJsecret.jwt.token " + strings.Repeat("x", 350)
		sanConn := NewCostcoConnector(&config.Config{}, discardLogger())
		sanConn.graphQLEndpoint = "https://ecom-api.costco.com/ebusiness/order/v1/orders/graphql"
		sanConn.httpClient = testCostcoHTTPClient(func(r *http.Request) (*http.Response, error) {
			raw, _ := json.Marshal(map[string]any{
				"errors": []map[string]string{{"message": longSecretErr}},
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(string(raw))),
				Request:    r,
			}, nil
		})
		sanErr := sanConn.defaultValidateTokens(t.Context(), &costcogo.StoredTokens{IDToken: "tok-secret-123"}, "847")
		require.Error(t, sanErr)
		assert.NotContains(t, sanErr.Error(), "eyJsecret.jwt.token", "echoed Bearer token must be redacted")
		assert.Less(t, len(sanErr.Error()), 260, "GraphQL error message must be length-bounded")
		assert.True(t, strings.HasSuffix(sanErr.Error(), "..."))

		// Cross-origin redirect on credentialed Costco endpoint is blocked by httpsec.
		redirectConn := NewCostcoConnector(&config.Config{}, discardLogger())
		redirectConn.graphQLEndpoint = "https://ecom-api.costco.com/ebusiness/order/v1/orders/graphql"
		redirectConn.httpClient = testCostcoHTTPClient(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://evil.example.com/steal"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    r,
			}, nil
		})
		err := redirectConn.defaultValidateTokens(t.Context(), &costcogo.StoredTokens{IDToken: "tok-secret-123"}, "847")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different origin")
		assert.NotContains(t, err.Error(), "tok-secret-123")

		// Timeout reports explicit timeout message without hanging.
		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		conn.graphQLEndpoint = "https://ecom-api.costco.com/ebusiness/order/v1/orders/graphql"
		conn.valTimeout = 50 * time.Millisecond
		conn.httpClient = testCostcoHTTPClient(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		err = conn.defaultValidateTokens(t.Context(), &costcogo.StoredTokens{IDToken: "tok"}, "847")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timed out")
	})

	t.Run("ParseCostcoPasteInput rejects invalid, oversized, missing-field, and CR/LF payloads", func(t *testing.T) {
		now := time.Date(2026, 12, 15, 3, 15, 0, 0, time.UTC)

		_, err := ParseCostcoPasteInput("", now)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty")

		_, err = ParseCostcoPasteInput(strings.Repeat("a", MaxPasteBytes+1), now)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds")

		_, err = ParseCostcoPasteInput("curl https://signin.costco.com", now)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "JSON response body")

		_, err = ParseCostcoPasteInput("{not-json", now)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid Costco token JSON")

		_, err = ParseCostcoPasteInput(`{"id_token":"abc"}`, now)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refresh_token")

		_, err = ParseCostcoPasteInput(`{"id_token":"abc\r\nX-Inject: 1","refresh_token":"rt"}`, now)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "CR/LF")

		// Combining -paste with -browser is rejected.
		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		_, err = conn.Connect(t.Context(), appconnect.Request{
			Target:      TargetCostco,
			PasteInput:  `{"id_token":"a","refresh_token":"b"}`,
			BrowserPath: "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		}, func(_, _ string) {}, func(fn func(context.Context) error) error { return fn(t.Context()) })
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot combine -paste with -browser")

		// Paste rejected by live validation returns actionable error and writes nothing.
		badPasteDir := setIsolatedCostcoDir(t)
		rejConn := NewCostcoConnector(&config.Config{}, discardLogger())
		rejConn.validateTokens = func(_ context.Context, _ *costcogo.StoredTokens, _ string) error {
			return errors.New("HTTP 401")
		}
		_, err = rejConn.Connect(t.Context(), appconnect.Request{
			Target:     TargetCostco,
			PasteInput: `{"id_token":"a","refresh_token":"b"}`,
		}, func(_, _ string) {}, func(fn func(context.Context) error) error { return fn(t.Context()) })
		require.Error(t, err)
		assert.Contains(t, err.Error(), "costco rejected the pasted session")
		assert.NoFileExists(t, filepath.Join(badPasteDir, "tokens.json"))

		// DefaultCostcoDir resolves ~/.costco when COSTCO_TEST_CONFIG_PATH is unset.
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("COSTCO_TEST_CONFIG_PATH", "")
		defDir, err := DefaultCostcoDir()
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(home, ".costco"), defDir)
	})
}

func TestCostcoConnector_StatusDisconnectSecurityAndServiceCommitBarrier(t *testing.T) {
	t.Run("NormalizeAccount resolves legacy and named accounts and rejects invalid names", func(t *testing.T) {
		costcoDir := setIsolatedCostcoDir(t)
		conn := NewCostcoConnector(&config.Config{}, discardLogger())

		legacyKey, err := conn.NormalizeAccount(appconnect.Request{Target: TargetCostco})
		require.NoError(t, err)
		assert.Equal(t, "file:"+filepath.Join(costcoDir, "tokens.json"), legacyKey)

		namedKey, err := conn.NormalizeAccount(appconnect.Request{Target: TargetCostco, Account: "partner"})
		require.NoError(t, err)
		assert.Equal(t, "file:"+filepath.Join(costcoDir, "accounts", "partner", "tokens.json"), namedKey)

		_, err = conn.NormalizeAccount(appconnect.Request{Target: TargetCostco, Account: "../evil"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid Costco account name")

		_, err = conn.Disconnect(t.Context(), "../evil")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid Costco account name")
	})

	t.Run("Disconnect does not create missing dir, removes default config, and preserves custom warehouse while clearing email", func(t *testing.T) {
		costcoDir := setIsolatedCostcoDir(t)
		conn := NewCostcoConnector(&config.Config{}, discardLogger())

		// Missing dir -> ErrNotConnected without creating directory.
		_, err := conn.Disconnect(t.Context(), "")
		require.ErrorIs(t, err, appconnect.ErrNotConnected)
		_, statErr := os.Stat(costcoDir)
		assert.True(t, errors.Is(statErr, os.ErrNotExist), "Disconnect must not create ~/.costco when absent")

		// Default-only config + tokens -> both removed on disconnect.
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		tokPath := filepath.Join(costcoDir, "tokens.json")
		cfgPath := filepath.Join(costcoDir, "config.json")
		require.NoError(t, os.WriteFile(tokPath, []byte(`{"id_token":"a","refresh_token":"b"}`), 0o600))
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"email":"member@example.com","warehouse_number":"847"}`), 0o600))

		disc, err := conn.Disconnect(t.Context(), "")
		require.NoError(t, err)
		assert.Equal(t, TargetCostco, disc.Target)
		assert.Equal(t, tokPath, disc.StorageLocation)
		assert.NoFileExists(t, tokPath)
		assert.NoFileExists(t, cfgPath)

		// Custom warehouse config + tokens -> tokens removed, email cleared, custom warehouse preserved!
		require.NoError(t, os.WriteFile(tokPath, []byte(`{"id_token":"a","refresh_token":"b"}`), 0o600))
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"email":"member@example.com","warehouse_number":"421"}`), 0o600))

		_, err = conn.Disconnect(t.Context(), "")
		require.NoError(t, err)
		assert.NoFileExists(t, tokPath)
		assert.FileExists(t, cfgPath)
		savedCfg, err := LoadCostcoConfig(cfgPath, "")
		require.NoError(t, err)
		require.NotNil(t, savedCfg)
		assert.Empty(t, savedCfg.Email)
		assert.Equal(t, "421", savedCfg.WarehouseNumber)

		st, err := conn.Status(t.Context())
		require.NoError(t, err)
		assert.False(t, st.Connected)
	})

	t.Run("refuses symlinks, non-regular paths, oversized files, and corrupt JSON loudly", func(t *testing.T) {
		costcoDir := setIsolatedCostcoDir(t)
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		tokPath := filepath.Join(costcoDir, "tokens.json")
		cfgPath := filepath.Join(costcoDir, "config.json")
		conn := NewCostcoConnector(&config.Config{}, discardLogger())

		// Empty file -> Status reports Connected=false cleanly.
		require.NoError(t, os.WriteFile(tokPath, nil, 0o600))
		st, err := conn.Status(t.Context())
		require.NoError(t, err)
		assert.False(t, st.Connected)

		// Empty token JSON object -> Status reports Connected=false cleanly.
		require.NoError(t, os.WriteFile(tokPath, []byte(`{}`), 0o600))
		st, err = conn.Status(t.Context())
		require.NoError(t, err)
		assert.False(t, st.Connected)

		// Corrupt JSON -> Status fails loudly.
		require.NoError(t, os.WriteFile(tokPath, []byte(`{bad`), 0o600))
		_, err = conn.Status(t.Context())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parse Costco token file")

		// Oversized file -> ErrCostcoTokenTooLarge.
		oversized := make([]byte, MaxCostcoTokenFileBytes+1)
		require.NoError(t, os.WriteFile(tokPath, oversized, 0o600))
		_, err = conn.Status(t.Context())
		require.ErrorIs(t, err, ErrCostcoTokenTooLarge)
		require.NoError(t, os.Remove(tokPath))

		// Directory at tokens.json -> ErrCostcoTokenNonRegular and refused by Disconnect.
		require.NoError(t, os.Mkdir(tokPath, 0o700))
		_, err = conn.Status(t.Context())
		require.ErrorIs(t, err, ErrCostcoTokenNonRegular)
		_, err = conn.Disconnect(t.Context(), "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "non-regular")
		require.NoError(t, os.Remove(tokPath))

		if runtime.GOOS != "windows" {
			targetFile := filepath.Join(t.TempDir(), "real.json")
			require.NoError(t, os.WriteFile(targetFile, []byte(`{"id_token":"a","refresh_token":"b"}`), 0o600))

			// Symlink at tokens.json -> rejected by Status, Connect, and Disconnect.
			require.NoError(t, os.Symlink(targetFile, tokPath))
			_, err = conn.Status(t.Context())
			require.ErrorIs(t, err, ErrCostcoTokenSymlink)
			_, err = conn.Disconnect(t.Context(), "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "symlink")
			require.NoError(t, os.Remove(tokPath))

			// Symlink at config.json -> Connect fails BEFORE writing tokens.json!
			require.NoError(t, os.Symlink(targetFile, cfgPath))
			conn.validateTokens = func(_ context.Context, _ *costcogo.StoredTokens, _ string) error { return nil }
			_, err = conn.Connect(t.Context(), appconnect.Request{
				Target:     TargetCostco,
				PasteInput: `{"id_token":"a","refresh_token":"b"}`,
			}, func(_, _ string) {}, func(fn func(context.Context) error) error { return fn(t.Context()) })
			require.ErrorIs(t, err, ErrCostcoConfigSymlink)
			assert.NoFileExists(t, tokPath, "symlinked config.json must fail before tokens.json is written")
		}
	})

	t.Run("cross-process lease blocks overlapping connect/disconnect and service commit barrier prevents writes after cancel", func(t *testing.T) {
		costcoDir := setIsolatedCostcoDir(t)
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		tokPath := filepath.Join(costcoDir, "tokens.json")
		require.NoError(t, os.WriteFile(tokPath, []byte(`{"id_token":"a","refresh_token":"b"}`), 0o600))

		lease, err := AcquireCostcoTokenLease(tokPath, "other process")
		require.NoError(t, err)
		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		_, err = conn.Disconnect(t.Context(), "")
		require.ErrorIs(t, err, procguard.ErrLocked)
		lease.Release()

		// Service commit barrier: canceling flow during validation prevents writing tokens.json.
		require.NoError(t, os.Remove(tokPath))
		inVal := make(chan struct{})
		releaseVal := make(chan struct{})
		var once sync.Once
		svcConn := NewCostcoConnector(&config.Config{}, discardLogger())
		svcConn.validateTokens = func(_ context.Context, _ *costcogo.StoredTokens, _ string) error {
			once.Do(func() { close(inVal) })
			<-releaseVal
			return nil
		}

		svc := appconnect.NewService(discardLogger())
		svc.Register(svcConn)
		snap, err := svc.Start(t.Context(), appconnect.Request{
			Target:     TargetCostco,
			PasteInput: `{"id_token":"a","refresh_token":"b"}`,
		})
		require.NoError(t, err)
		<-inVal
		require.NoError(t, svc.CancelFlow(snap.ID))
		close(releaseVal)

		_, err = svc.Wait(t.Context(), snap.ID)
		require.Error(t, err)
		assert.NoFileExists(t, tokPath, "canceled flow must never commit Costco tokens to disk")
	})

	t.Run("resolveCostcoWarehouseForAccount respects precedence, leaves default fallback unset, isolates named accounts, and extracts preferredWarehouse", func(t *testing.T) {
		costcoDir := setIsolatedCostcoDir(t)
		cfgPath := filepath.Join(costcoDir, "config.json")
		t.Setenv("COSTCO_WAREHOUSE", "")

		// 1. Default when nothing configured: request uses DefaultWarehouse, persisted remains empty.
		reqW, persistW, err := resolveCostcoWarehouseForAccount(cfgPath, &config.Config{}, "", "")
		require.NoError(t, err)
		assert.Equal(t, costcogo.DefaultWarehouse, reqW)
		assert.Empty(t, persistW)

		// 2. Discovered preferredWarehouse when no config/env.
		reqW, persistW, err = resolveCostcoWarehouseForAccount(cfgPath, &config.Config{}, "", "512")
		require.NoError(t, err)
		assert.Equal(t, "512", reqW)
		assert.Equal(t, "512", persistW)

		// 3. Explicit config/env overrides discovered and previously saved fallback/custom values for unnamed default.
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"warehouse_number":"847"}`), 0o600))
		cfg := &config.Config{Providers: config.ProvidersConfig{Costco: config.CostcoConfig{WarehouseNumber: "333"}}}
		reqW, persistW, err = resolveCostcoWarehouseForAccount(cfgPath, cfg, "", "512")
		require.NoError(t, err)
		assert.Equal(t, "333", reqW)
		assert.Equal(t, "333", persistW)

		// 3b. Named accounts ignore global config/env warehouse overrides.
		t.Setenv("COSTCO_WAREHOUSE", "999")
		reqW, persistW, err = resolveCostcoWarehouseForAccount(cfgPath, cfg, "partner", "512")
		require.NoError(t, err)
		assert.Equal(t, "512", reqW)
		assert.Equal(t, "512", persistW)
		t.Setenv("COSTCO_WAREHOUSE", "")

		// 4. Existing saved non-default config.json is preserved when cfg/env are unset.
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"warehouse_number":"777"}`), 0o600))
		reqW, persistW, err = resolveCostcoWarehouseForAccount(cfgPath, &config.Config{}, "", "512")
		require.NoError(t, err)
		assert.Equal(t, "777", reqW)
		assert.Equal(t, "777", persistW)

		// extractPreferredWarehouse handles numeric id and rejects invalid strings.
		assert.Equal(t, "105", extractPreferredWarehouse([]browserauth.DOMStorageEntry{
			{Key: "preferredWarehouse", Value: `{"stlocID":105}`},
		}))
		assert.Empty(t, extractPreferredWarehouse([]browserauth.DOMStorageEntry{
			{Key: "preferredWarehouse", Value: `{"warehouseNumber":"../bad"}`},
		}))
	})
}

func TestCostcoConnector_ConnectCancelDuringBrowserPoll(t *testing.T) {
	_ = setIsolatedCostcoDir(t)
	var called atomic.Int32
	polled := make(chan struct{})
	var pollOnce sync.Once
	fakeSess := newFakeBrowserSession(
		browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
		fakePollStep{targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://www.costco.com/myaccount/"}}},
	)
	fakeSess.onGetTargets = func() {
		pollOnce.Do(func() { close(polled) })
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		<-polled
		cancel()
	}()

	conn := NewCostcoConnector(&config.Config{}, discardLogger())
	conn.pollInterval = 5 * time.Millisecond
	conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
		called.Add(1)
		return fakeSess, nil
	}

	_, err := conn.Connect(ctx, appconnect.Request{Target: TargetCostco}, func(_, _ string) {}, func(fn func(context.Context) error) error {
		return fn(t.Context())
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(1), called.Load())
	assert.True(t, fakeSess.closed.Load())
}

func TestCostcoConnector_HardenedEdgeCases(t *testing.T) {
	t.Run("never attaches page CDP before signin.costco.com is observed even across prolonged initial load", func(t *testing.T) {
		_ = setIsolatedCostcoDir(t)
		fixedNow := time.Date(2026, 12, 15, 3, 15, 0, 0, time.UTC)
		idTok := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(15 * time.Minute).Unix()})

		// Even if www.costco.com lingers for 10 polls before redirecting to signin.costco.com,
		// zero DOMStorage calls occur until signin.costco.com has been observed.
		preSignInStep := fakePollStep{
			targets: []browserauth.TargetInfo{{TargetID: "T-INIT", Type: "page", URL: "https://www.costco.com/myaccount/"}},
			localStorage: []browserauth.DOMStorageEntry{
				{Key: "id", Value: makeMSALEntryJSON(t, "IdToken", idTok, costcogo.ClientID, costcoSignInHost, "u1.b2c", "")},
				{Key: "rt", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-premature", costcogo.ClientID, costcoSignInHost, "u1.b2c", "")},
			},
		}
		steps := make([]fakePollStep, 0, 12)
		for range 10 {
			steps = append(steps, preSignInStep)
		}
		steps = append(steps,
			fakePollStep{targets: []browserauth.TargetInfo{{TargetID: "T-SIGNIN", Type: "page", URL: "https://signin.costco.com/authorize"}}},
			fakePollStep{
				targets: []browserauth.TargetInfo{{TargetID: "T-POST", Type: "page", URL: "https://www.costco.com/myaccount/"}},
				localStorage: []browserauth.DOMStorageEntry{
					{Key: "id", Value: makeMSALEntryJSON(t, "IdToken", idTok, costcogo.ClientID, costcoSignInHost, "u1.b2c", "")},
					{Key: "rt", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-post-signin", costcogo.ClientID, costcoSignInHost, "u1.b2c", "")},
				},
			},
		)
		fakeSess := newFakeBrowserSession(browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"}, steps...)

		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		conn.pollInterval = 2 * time.Millisecond
		conn.now = func() time.Time { return fixedNow }
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) { return fakeSess, nil }
		var validatedRT string
		conn.validateTokens = func(_ context.Context, tok *costcogo.StoredTokens, _ string) error {
			validatedRT = tok.RefreshToken
			return nil
		}

		summary, err := conn.Connect(t.Context(), appconnect.Request{Target: TargetCostco}, func(_, _ string) {}, func(fn func(context.Context) error) error {
			return fn(t.Context())
		})
		require.NoError(t, err)
		assert.Equal(t, TargetCostco, summary.Target)
		assert.Equal(t, "rt-post-signin", validatedRT)
		assert.Equal(t, []domStorageCall{{targetID: "T-POST", origin: costcoOrigin, isLocal: true}}, fakeSess.DOMStorageCalls())
	})

	t.Run("enforces same-account and same-client pairing, exact active-account match, and skips expired tokens", func(t *testing.T) {
		fixedNow := time.Date(2026, 12, 15, 3, 15, 0, 0, time.UTC)
		freshID1 := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(15 * time.Minute).Unix(), "email": "id1@example.com"})
		freshID10 := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(15 * time.Minute).Unix(), "email": "id10@example.com"})
		expiredID := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(-5 * time.Minute).Unix()})
		pastRefreshExp := fmt.Sprintf("%d", fixedNow.Add(-1*time.Minute).Unix())
		futureRefreshExp := fmt.Sprintf("%d", fixedNow.Add(24*time.Hour).Unix())

		// 1. Foreign clientId on signin.costco.com must NOT pair with costcogo.ClientID.
		_, ok := extractCostcoMSALSession([]browserauth.DOMStorageEntry{
			{Key: "id", Value: makeMSALEntryJSON(t, "IdToken", freshID1, costcogo.ClientID, costcoSignInHost, "id1.b2c", "")},
			{Key: "rt", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-foreign", "other-client-id", costcoSignInHost, "id1.b2c", "")},
		}, nil, fixedNow)
		assert.False(t, ok, "foreign clientId refresh token must not pair with Costco ID token")

		// 2. Cross-account IdToken (acctA) + RefreshToken (acctB) must NOT pair.
		_, ok = extractCostcoMSALSession([]browserauth.DOMStorageEntry{
			{Key: "id", Value: makeMSALEntryJSON(t, "IdToken", freshID1, costcogo.ClientID, costcoSignInHost, "acctA.b2c", "")},
			{Key: "rt", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-b", costcogo.ClientID, costcoSignInHost, "acctB.b2c", "")},
		}, nil, fixedNow)
		assert.False(t, ok, "tokens from different homeAccountIds must never be paired")

		// 3. Active local ID "id1" must NOT prefix-match "id10.b2c", and expired refresh/id tokens must be skipped.
		got, ok := extractCostcoMSALSession([]browserauth.DOMStorageEntry{
			{Key: "msal." + costcogo.ClientID + ".active-account", Value: `"id1"`},
			{Key: "00-id10-id", Value: makeMSALEntryJSON(t, "IdToken", freshID10, costcogo.ClientID, costcoSignInHost, "id10.b2c", "")},
			{Key: "00-id10-rt", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-10", costcogo.ClientID, costcoSignInHost, "id10.b2c", futureRefreshExp)},
			{Key: "01-id1-expired-id", Value: makeMSALEntryJSON(t, "IdToken", expiredID, costcogo.ClientID, costcoSignInHost, "id1.b2c", "")},
			{Key: "02-id1-fresh-id", Value: makeMSALEntryJSON(t, "IdToken", freshID1, costcogo.ClientID, costcoSignInHost, "id1.b2c", "")},
			{Key: "01-id1-expired-rt", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-expired", costcogo.ClientID, costcoSignInHost, "id1.b2c", pastRefreshExp)},
			{Key: "02-id1-valid-rt", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-1-valid", costcogo.ClientID, costcoSignInHost, "id1.b2c", futureRefreshExp)},
		}, nil, fixedNow)
		require.True(t, ok)
		assert.Equal(t, freshID1, got.Tokens.IDToken)
		assert.Equal(t, "rt-1-valid", got.Tokens.RefreshToken)
		assert.Equal(t, "id1@example.com", got.Email)

		// 4. Exact activeHomeID takes precedence without prefix fallback.
		assert.True(t, matchesActiveMSALAccount("id1.b2c", "id1.b2c", "id1"))
		assert.False(t, matchesActiveMSALAccount("id1.other", "id1.b2c", "id1"))
		assert.False(t, matchesActiveMSALAccount("id10.b2c", "", "id1"))
		assert.True(t, matchesActiveMSALAccount("id1-policy.b2c", "", "id1"))
	})

	t.Run("connect repairs malformed regular config.json and disconnect retries partial config cleanup", func(t *testing.T) {
		costcoDir := setIsolatedCostcoDir(t)
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		cfgPath := filepath.Join(costcoDir, "config.json")
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{malformed-json`), 0o600))

		fixedNow := time.Date(2026, 12, 15, 3, 15, 0, 0, time.UTC)
		idTok := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(15 * time.Minute).Unix(), "email": "fixed@example.com"})
		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		conn.now = func() time.Time { return fixedNow }
		conn.validateTokens = func(_ context.Context, _ *costcogo.StoredTokens, _ string) error { return nil }

		_, err := conn.Connect(t.Context(), appconnect.Request{
			Target:     TargetCostco,
			PasteInput: fmt.Sprintf(`{"id_token":%q,"refresh_token":"rt-repair"}`, idTok),
		}, func(_, _ string) {}, func(fn func(context.Context) error) error { return fn(t.Context()) })
		require.NoError(t, err)
		repaired, err := LoadCostcoConfig(cfgPath, "")
		require.NoError(t, err)
		require.NotNil(t, repaired)
		assert.Equal(t, "fixed@example.com", repaired.Email)
		assert.Empty(t, repaired.WarehouseNumber, "built-in default fallback must not be persisted as an override")

		// Simulate a prior partial disconnect where tokens.json is already removed
		// but config.json still retains a saved email + custom warehouse.
		require.NoError(t, os.Remove(filepath.Join(costcoDir, "tokens.json")))
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"email":"stale@example.com","warehouse_number":"421"}`), 0o600))

		disc, err := conn.Disconnect(t.Context(), "")
		require.NoError(t, err, "second disconnect must retry and clear stale email from config.json")
		assert.Equal(t, cfgPath, disc.StorageLocation)

		cleaned, err := LoadCostcoConfig(cfgPath, "")
		require.NoError(t, err)
		require.NotNil(t, cleaned)
		assert.Empty(t, cleaned.Email)
		assert.Equal(t, "421", cleaned.WarehouseNumber)

		// Now that both tokens and saved email are gone, Disconnect returns ErrNotConnected.
		_, err = conn.Disconnect(t.Context(), "")
		require.ErrorIs(t, err, appconnect.ErrNotConnected)
	})

	t.Run("reads sessionStorage when localStorage has another complete account but active account is split", func(t *testing.T) {
		costcoDir := setIsolatedCostcoDir(t)
		fixedNow := time.Date(2026, 12, 15, 3, 15, 0, 0, time.UTC)
		idA := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(15 * time.Minute).Unix(), "email": "acctA@example.com"})
		idB := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(15 * time.Minute).Unix(), "email": "acctB@example.com"})

		fakeSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			fakePollStep{targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://signin.costco.com/authorize"}}},
			fakePollStep{
				targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://www.costco.com/myaccount/"}},
				localStorage: []browserauth.DOMStorageEntry{
					{Key: "msal." + costcogo.ClientID + ".active-account-filters", Value: `{"homeAccountId":"acctB.b2c","localAccountId":"acctB"}`},
					{Key: "a-id", Value: makeMSALEntryJSON(t, "IdToken", idA, costcogo.ClientID, costcoSignInHost, "acctA.b2c", "")},
					{Key: "a-rt", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-acctA", costcogo.ClientID, costcoSignInHost, "acctA.b2c", "")},
					{Key: "b-id", Value: makeMSALEntryJSON(t, "IdToken", idB, costcogo.ClientID, costcoSignInHost, "acctB.b2c", "")},
				},
				sessionStorage: []browserauth.DOMStorageEntry{
					{Key: "b-rt", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-acctB-session", costcogo.ClientID, costcoSignInHost, "acctB.b2c", "")},
				},
			},
		)

		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		conn.pollInterval = 5 * time.Millisecond
		conn.now = func() time.Time { return fixedNow }
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) { return fakeSess, nil }
		var validatedRT string
		conn.validateTokens = func(_ context.Context, tok *costcogo.StoredTokens, _ string) error {
			validatedRT = tok.RefreshToken
			return nil
		}

		_, err := conn.Connect(t.Context(), appconnect.Request{Target: TargetCostco}, func(_, _ string) {}, func(fn func(context.Context) error) error {
			return fn(t.Context())
		})
		require.NoError(t, err)
		assert.Equal(t, "rt-acctB-session", validatedRT, "must read sessionStorage for active account B rather than returning inactive account A")
		assert.Equal(t, 2, fakeSess.DOMStorageCallCount(), "must consult both localStorage and sessionStorage when active account is split")

		savedCfg, err := LoadCostcoConfig(filepath.Join(costcoDir, "config.json"), "")
		require.NoError(t, err)
		require.NotNil(t, savedCfg)
		assert.Equal(t, "acctB@example.com", savedCfg.Email)
	})

	t.Run("delays CDP attachment across slow initial redirect before signin.costco.com", func(t *testing.T) {
		_ = setIsolatedCostcoDir(t)
		fixedNow := time.Date(2026, 12, 15, 3, 15, 0, 0, time.UTC)
		idTok := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(15 * time.Minute).Unix()})

		// Initial page lingers on www.costco.com for 4 ticks before redirecting to
		// signin.costco.com; DOMStorage must NOT attach during those 4 initial ticks.
		var sawSignInPoll bool
		preSignInStep := fakePollStep{targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://www.costco.com/myaccount/"}}}
		fakeSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			preSignInStep,
			preSignInStep,
			preSignInStep,
			preSignInStep,
			fakePollStep{targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://signin.costco.com/authorize"}}},
			fakePollStep{
				targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://www.costco.com/myaccount/"}},
				localStorage: []browserauth.DOMStorageEntry{
					{Key: "id", Value: makeMSALEntryJSON(t, "IdToken", idTok, costcogo.ClientID, costcoSignInHost, "u1.b2c", "")},
					{Key: "rt", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-slow-redirect", costcogo.ClientID, costcoSignInHost, "u1.b2c", "")},
				},
			},
		)

		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		conn.pollInterval = 5 * time.Millisecond
		conn.now = func() time.Time { return fixedNow }
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) { return fakeSess, nil }
		conn.validateTokens = func(_ context.Context, _ *costcogo.StoredTokens, _ string) error {
			sawSignInPoll = true
			return nil
		}

		_, err := conn.Connect(t.Context(), appconnect.Request{Target: TargetCostco}, func(_, _ string) {}, func(fn func(context.Context) error) error {
			return fn(t.Context())
		})
		require.NoError(t, err)
		assert.True(t, sawSignInPoll)
		assert.Equal(t, 1, fakeSess.DOMStorageCallCount(), "must attach DOMStorage only once after signin.costco.com completes")
	})

	t.Run("disconnect propagates I/O read errors on unreadable config.json instead of hiding them", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0000 permission test requires non-root POSIX")
		}
		costcoDir := setIsolatedCostcoDir(t)
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		tokPath := filepath.Join(costcoDir, "tokens.json")
		cfgPath := filepath.Join(costcoDir, "config.json")

		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"email":"member@example.com"}`), 0o600))
		require.NoError(t, os.Chmod(cfgPath, 0o000))
		t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o600) })

		conn := NewCostcoConnector(&config.Config{}, discardLogger())

		// 1. tokens.json absent + unreadable config.json -> surfaces permission error, NOT ErrNotConnected.
		_, err := conn.Disconnect(t.Context(), "")
		require.Error(t, err)
		assert.False(t, errors.Is(err, appconnect.ErrNotConnected), "I/O read error must not be disguised as ErrNotConnected")
		assert.ErrorIs(t, err, os.ErrPermission)

		// 2. tokens.json present + unreadable config.json -> removes tokens.json and reports config read error.
		require.NoError(t, os.WriteFile(tokPath, []byte(`{"id_token":"a","refresh_token":"b"}`), 0o600))
		_, err = conn.Disconnect(t.Context(), "")
		require.Error(t, err)
		assert.ErrorIs(t, err, os.ErrPermission)
		assert.NoFileExists(t, tokPath)
	})

	t.Run("waits for active account token pair instead of saving another cached account", func(t *testing.T) {
		costcoDir := setIsolatedCostcoDir(t)
		fixedNow := time.Date(2026, 12, 15, 3, 15, 0, 0, time.UTC)
		idA := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(15 * time.Minute).Unix(), "email": "acctA@example.com"})
		idB := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(15 * time.Minute).Unix(), "email": "acctB@example.com"})

		// Poll 1: active account B has only IdToken (not in sessionStorage yet), while cached account A has a complete pair.
		// Poll 2: active account B's RefreshToken arrives in sessionStorage.
		fakeSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			fakePollStep{targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://signin.costco.com/authorize"}}},
			fakePollStep{
				targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://www.costco.com/myaccount/"}},
				localStorage: []browserauth.DOMStorageEntry{
					{Key: "msal." + costcogo.ClientID + ".active-account-filters", Value: `{"homeAccountId":"acctB.b2c","localAccountId":"acctB"}`},
					{Key: "a-id", Value: makeMSALEntryJSON(t, "IdToken", idA, costcogo.ClientID, costcoSignInHost, "acctA.b2c", "")},
					{Key: "a-rt", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-acctA", costcogo.ClientID, costcoSignInHost, "acctA.b2c", "")},
					{Key: "b-id", Value: makeMSALEntryJSON(t, "IdToken", idB, costcogo.ClientID, costcoSignInHost, "acctB.b2c", "")},
				},
			},
			fakePollStep{
				targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://www.costco.com/myaccount/"}},
				localStorage: []browserauth.DOMStorageEntry{
					{Key: "msal." + costcogo.ClientID + ".active-account-filters", Value: `{"homeAccountId":"acctB.b2c","localAccountId":"acctB"}`},
					{Key: "a-id", Value: makeMSALEntryJSON(t, "IdToken", idA, costcogo.ClientID, costcoSignInHost, "acctA.b2c", "")},
					{Key: "a-rt", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-acctA", costcogo.ClientID, costcoSignInHost, "acctA.b2c", "")},
					{Key: "b-id", Value: makeMSALEntryJSON(t, "IdToken", idB, costcogo.ClientID, costcoSignInHost, "acctB.b2c", "")},
				},
				sessionStorage: []browserauth.DOMStorageEntry{
					{Key: "b-rt", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-acctB-delayed", costcogo.ClientID, costcoSignInHost, "acctB.b2c", "")},
				},
			},
		)

		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		conn.pollInterval = 5 * time.Millisecond
		conn.now = func() time.Time { return fixedNow }
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) { return fakeSess, nil }
		var validatedRTs []string
		conn.validateTokens = func(_ context.Context, tok *costcogo.StoredTokens, _ string) error {
			validatedRTs = append(validatedRTs, tok.RefreshToken)
			return nil
		}

		_, err := conn.Connect(t.Context(), appconnect.Request{Target: TargetCostco}, func(_, _ string) {}, func(fn func(context.Context) error) error {
			return fn(t.Context())
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"rt-acctB-delayed"}, validatedRTs, "must never validate or save inactive account A while active account B is incomplete")

		savedCfg, err := LoadCostcoConfig(filepath.Join(costcoDir, "config.json"), "")
		require.NoError(t, err)
		assert.Equal(t, "acctB@example.com", savedCfg.Email)
	})

	t.Run("browser close failure stops credential commit and surfaces cleanup error on failed flow", func(t *testing.T) {
		costcoDir := setIsolatedCostcoDir(t)
		fixedNow := time.Date(2026, 12, 15, 3, 15, 0, 0, time.UTC)
		idTok := makeTestJWT(t, map[string]any{"exp": fixedNow.Add(15 * time.Minute).Unix()})
		closeBoom := errors.New("browser process group did not exit cleanly")

		// 1. Happy capture + failed Close -> aborts BEFORE committing tokens.json.
		fakeSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			fakePollStep{targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://signin.costco.com/authorize"}}},
			fakePollStep{
				targets: []browserauth.TargetInfo{{TargetID: "T1", Type: "page", URL: "https://www.costco.com/myaccount/"}},
				localStorage: []browserauth.DOMStorageEntry{
					{Key: "id", Value: makeMSALEntryJSON(t, "IdToken", idTok, costcogo.ClientID, costcoSignInHost, "u1.b2c", "")},
					{Key: "rt", Value: makeMSALEntryJSON(t, "RefreshToken", "rt-1", costcogo.ClientID, costcoSignInHost, "u1.b2c", "")},
				},
			},
		)
		fakeSess.closeErr = closeBoom

		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		conn.pollInterval = 5 * time.Millisecond
		conn.now = func() time.Time { return fixedNow }
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) { return fakeSess, nil }
		conn.validateTokens = func(_ context.Context, _ *costcogo.StoredTokens, _ string) error { return nil }

		commitCalled := false
		_, err := conn.Connect(t.Context(), appconnect.Request{Target: TargetCostco}, func(_, _ string) {}, func(fn func(context.Context) error) error {
			commitCalled = true
			return fn(t.Context())
		})
		require.ErrorIs(t, err, closeBoom)
		assert.False(t, commitCalled, "failed browser teardown must prevent credential commit")
		assert.NoFileExists(t, filepath.Join(costcoDir, "tokens.json"))

		// 2. Failed flow + failed Close -> preserves BOTH flow error and teardown error.
		failSess := newFakeBrowserSession(
			browserauth.BrowserVersion{Product: "Chrome/152.0.0.0"},
			fakePollStep{targetsErr: browserauth.ErrTransportClosed},
		)
		failSess.closeErr = closeBoom
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) { return failSess, nil }
		_, err = conn.Connect(t.Context(), appconnect.Request{Target: TargetCostco}, func(_, _ string) {}, func(fn func(context.Context) error) error {
			return fn(t.Context())
		})
		require.ErrorIs(t, err, browserauth.ErrTransportClosed)
		require.ErrorIs(t, err, closeBoom)
	})

	t.Run("disconnect reports symlinked config.json cleanup error on initial run and retry", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test requires POSIX")
		}
		costcoDir := setIsolatedCostcoDir(t)
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		tokPath := filepath.Join(costcoDir, "tokens.json")
		cfgPath := filepath.Join(costcoDir, "config.json")
		realTarget := filepath.Join(t.TempDir(), "real-cfg.json")
		require.NoError(t, os.WriteFile(realTarget, []byte(`{"email":"member@example.com"}`), 0o600))
		require.NoError(t, os.WriteFile(tokPath, []byte(`{"id_token":"a","refresh_token":"b"}`), 0o600))
		require.NoError(t, os.Symlink(realTarget, cfgPath))

		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		// First disconnect removes tokens.json, leaves symlink untouched, and reports ErrCostcoConfigSymlink.
		_, err := conn.Disconnect(t.Context(), "")
		require.ErrorIs(t, err, ErrCostcoConfigSymlink)
		assert.NoFileExists(t, tokPath)
		info, lstatErr := os.Lstat(cfgPath)
		require.NoError(t, lstatErr)
		assert.NotZero(t, info.Mode()&os.ModeSymlink, "unsafe symlink config must remain untouched")

		// Retry disconnect also reports ErrCostcoConfigSymlink rather than ErrNotConnected.
		_, err = conn.Disconnect(t.Context(), "")
		require.ErrorIs(t, err, ErrCostcoConfigSymlink)
		assert.False(t, errors.Is(err, appconnect.ErrNotConnected))
	})

	t.Run("connect refuses to overwrite unreadable config.json in both paste and browser modes", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0000 permission test requires non-root POSIX")
		}
		costcoDir := setIsolatedCostcoDir(t)
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		tokPath := filepath.Join(costcoDir, "tokens.json")
		cfgPath := filepath.Join(costcoDir, "config.json")
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"warehouse_number":"421"}`), 0o600))
		require.NoError(t, os.Chmod(cfgPath, 0o000))
		t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o600) })

		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		conn.validateTokens = func(_ context.Context, _ *costcogo.StoredTokens, _ string) error { return nil }

		// Paste mode fails before writing tokens.json or replacing config.json.
		_, err := conn.Connect(t.Context(), appconnect.Request{
			Target:     TargetCostco,
			PasteInput: `{"id_token":"a","refresh_token":"b"}`,
		}, func(_, _ string) {}, func(fn func(context.Context) error) error { return fn(t.Context()) })
		require.ErrorIs(t, err, os.ErrPermission)
		assert.NoFileExists(t, tokPath)

		// Browser mode fails fast before even launching Chrome.
		launched := false
		conn.launchBrowser = func(_ context.Context, _ browserauth.LaunchOptions) (browserSession, error) {
			launched = true
			return nil, errors.New("should not launch")
		}
		_, err = conn.Connect(t.Context(), appconnect.Request{Target: TargetCostco}, func(_, _ string) {}, func(fn func(context.Context) error) error {
			return fn(t.Context())
		})
		require.ErrorIs(t, err, os.ErrPermission)
		assert.False(t, launched, "browser connect must fail before launching Chrome when config.json is unreadable")

		// Verify original warehouse 421 remained intact on disk.
		require.NoError(t, os.Chmod(cfgPath, 0o600))
		preserved, err := LoadCostcoConfig(cfgPath, "")
		require.NoError(t, err)
		require.NotNil(t, preserved)
		assert.Equal(t, "421", preserved.WarehouseNumber)
	})

	t.Run("openRegularNoFollow classifies Unix domain sockets as non-regular files", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket test requires POSIX")
		}
		sockDir, err := os.MkdirTemp("", "ic-sock-*")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "s.sock")

		ln, err := net.Listen("unix", sockPath)
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		_, err = LoadCostcoTokens(sockPath, "")
		require.ErrorIs(t, err, ErrCostcoTokenNonRegular)

		_, err = ReadWalmartCookieSnapshot(sockPath)
		require.ErrorIs(t, err, ErrWalmartCookieNonRegular)
	})

	t.Run("DefaultCostcoDir preserves trailing spaces in COSTCO_TEST_CONFIG_PATH to match costco-go", func(t *testing.T) {
		testenv.Isolate(t)
		spacedDir := filepath.Join(t.TempDir(), "costco dir ")
		t.Setenv("COSTCO_TEST_CONFIG_PATH", spacedDir)

		gotDir, err := DefaultCostcoDir()
		require.NoError(t, err)
		assert.Equal(t, spacedDir, gotDir)

		gotTok, err := CostcoTokenPathForAccount("")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(spacedDir, "tokens.json"), gotTok)
	})

	t.Run("writeAtomicNoSymlink and Connect refuse non-regular directory destinations without modifying them", func(t *testing.T) {
		costcoDir := setIsolatedCostcoDir(t)
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))

		// 1. Directory at tokens.json -> writeAtomicNoSymlink and Connect refuse non-regular destination.
		tokPath := filepath.Join(costcoDir, "tokens.json")
		require.NoError(t, os.MkdirAll(tokPath, 0o700))
		sentinelFile := filepath.Join(tokPath, "keep.txt")
		require.NoError(t, os.WriteFile(sentinelFile, []byte("keep"), 0o600))

		err := writeAtomicNoSymlink(tokPath, []byte(`{"id_token":"a"}`), "Costco token")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing non-regular Costco token destination")
		assert.FileExists(t, sentinelFile)

		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		conn.validateTokens = func(_ context.Context, _ *costcogo.StoredTokens, _ string) error { return nil }
		_, err = conn.Connect(t.Context(), appconnect.Request{
			Target:     TargetCostco,
			PasteInput: `{"id_token":"a","refresh_token":"b"}`,
		}, func(_, _ string) {}, func(fn func(context.Context) error) error { return fn(t.Context()) })
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing non-regular Costco token destination")
		assert.FileExists(t, sentinelFile)

		// 2. Directory at config.json -> Connect fails before touching tokens.json.
		require.NoError(t, os.RemoveAll(tokPath))
		cfgPath := filepath.Join(costcoDir, "config.json")
		require.NoError(t, os.MkdirAll(cfgPath, 0o700))
		_, err = conn.Connect(t.Context(), appconnect.Request{
			Target:     TargetCostco,
			PasteInput: `{"id_token":"a","refresh_token":"b"}`,
		}, func(_, _ string) {}, func(fn func(context.Context) error) error { return fn(t.Context()) })
		require.ErrorIs(t, err, ErrCostcoConfigNonRegular)
		assert.NoFileExists(t, tokPath)
	})

	t.Run("disconnect retry cleans up default-only warehouse config with no email while preserving custom warehouse", func(t *testing.T) {
		costcoDir := setIsolatedCostcoDir(t)
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		cfgPath := filepath.Join(costcoDir, "config.json")
		conn := NewCostcoConnector(&config.Config{}, discardLogger())

		// Default-only config (warehouse 847, no email) left after partial disconnect is cleaned up on retry.
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"warehouse_number":"847"}`), 0o600))
		disc, err := conn.Disconnect(t.Context(), "")
		require.NoError(t, err)
		assert.Equal(t, cfgPath, disc.StorageLocation)
		assert.NoFileExists(t, cfgPath)

		// Custom warehouse (421, no email) is preserved and reports ErrNotConnected.
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"warehouse_number":"421"}`), 0o600))
		_, err = conn.Disconnect(t.Context(), "")
		require.ErrorIs(t, err, appconnect.ErrNotConnected)
		assert.FileExists(t, cfgPath)
	})

	t.Run("failed config publish rolls back tokens.json so previous session stays intact", func(t *testing.T) {
		costcoDir := setIsolatedCostcoDir(t)
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		tokPath := filepath.Join(costcoDir, "tokens.json")
		cfgPath := filepath.Join(costcoDir, "config.json")

		origTokJSON := "{\n  \"id_token\": \"old-id\",\n  \"refresh_token\": \"old-rt\"\n}\n"
		origCfgJSON := "{\n  \"email\": \"old@example.com\",\n  \"warehouse_number\": \"421\"\n}\n"
		require.NoError(t, os.WriteFile(tokPath, []byte(origTokJSON), 0o600))
		require.NoError(t, os.WriteFile(cfgPath, []byte(origCfgJSON), 0o600))

		renameBoom := errors.New("simulated config rename failure")
		conn := NewCostcoConnector(&config.Config{}, discardLogger())
		conn.validateTokens = func(_ context.Context, _ *costcogo.StoredTokens, _ string) error { return nil }
		conn.renameFile = func(oldpath, newpath string) error {
			if newpath == cfgPath {
				return renameBoom
			}
			return os.Rename(oldpath, newpath)
		}

		_, err := conn.Connect(t.Context(), appconnect.Request{
			Target:     TargetCostco,
			PasteInput: `{"id_token":"new-id","refresh_token":"new-rt"}`,
		}, func(_, _ string) {}, func(fn func(context.Context) error) error { return fn(t.Context()) })
		require.ErrorIs(t, err, renameBoom)
		assert.Contains(t, err.Error(), "previous Costco tokens preserved")

		gotTok, loadErr := LoadCostcoTokens(tokPath, "")
		require.NoError(t, loadErr)
		require.NotNil(t, gotTok)
		assert.Equal(t, "old-id", gotTok.IDToken, "rollback must restore previous tokens.json after config rename failure")
		assert.Equal(t, "old-rt", gotTok.RefreshToken)

		gotCfg, loadErr := LoadCostcoConfig(cfgPath, "")
		require.NoError(t, loadErr)
		require.NotNil(t, gotCfg)
		assert.Equal(t, "old@example.com", gotCfg.Email)
		assert.Equal(t, "421", gotCfg.WarehouseNumber)

		// Also verify first-time save (no prior tokens.json) removes the newly renamed token on config rename failure.
		require.NoError(t, os.Remove(tokPath))
		require.NoError(t, os.Remove(cfgPath))
		_, err = conn.Connect(t.Context(), appconnect.Request{
			Target:     TargetCostco,
			PasteInput: `{"id_token":"fresh-id","refresh_token":"fresh-rt"}`,
		}, func(_, _ string) {}, func(fn func(context.Context) error) error { return fn(t.Context()) })
		require.ErrorIs(t, err, renameBoom)
		assert.NoFileExists(t, tokPath, "failed initial save must not leave an orphaned tokens.json active")
	})

	t.Run("openRegularVerifySameFile enforces symlink, non-regular, and regular-file invariants", func(t *testing.T) {
		dir := t.TempDir()

		// 1. Missing file returns os.ErrNotExist.
		_, _, err := openRegularVerifySameFile(filepath.Join(dir, "missing.json"))
		require.ErrorIs(t, err, os.ErrNotExist)

		// 2. Directory returns errFileNonRegular.
		subDir := filepath.Join(dir, "subdir")
		require.NoError(t, os.MkdirAll(subDir, 0o700))
		_, _, err = openRegularVerifySameFile(subDir)
		require.ErrorIs(t, err, errFileNonRegular)

		// 3. Regular file opens and returns matching FileInfo and bytes.
		regPath := filepath.Join(dir, "regular.json")
		require.NoError(t, os.WriteFile(regPath, []byte(`{"ok":true}`), 0o600))
		f, info, err := openRegularVerifySameFile(regPath)
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		assert.True(t, info.Mode().IsRegular())
		got, err := io.ReadAll(f)
		require.NoError(t, err)
		assert.Equal(t, `{"ok":true}`, string(got))

		// 4. Symlink returns errFileSymlink on POSIX.
		if runtime.GOOS != "windows" {
			symPath := filepath.Join(dir, "link.json")
			require.NoError(t, os.Symlink(regPath, symPath))
			_, _, err = openRegularVerifySameFile(symPath)
			require.ErrorIs(t, err, errFileSymlink)
		}
	})
}

func TestCostcoConnector_MultiAccountStorageDiscoveryConnectAndDisconnect(t *testing.T) {
	costcoDir := setIsolatedCostcoDir(t)
	t.Setenv("COSTCO_EMAIL", "global@example.com")
	t.Setenv("COSTCO_WAREHOUSE", "999")

	// Path resolution for legacy vs named accounts + traversal rejection.
	legacyDir, err := CostcoDirForAccount("")
	require.NoError(t, err)
	assert.Equal(t, costcoDir, legacyDir)

	partnerDir, err := CostcoDirForAccount("partner")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(costcoDir, "accounts", "partner"), partnerDir)

	_, err = CostcoDirForAccount("../evil")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid Costco account name")

	// Connect legacy and named accounts via paste, verifying global email/warehouse
	// only apply to legacy "" and never leak into named "partner".
	cfg := &config.Config{
		Providers: config.ProvidersConfig{
			Costco: config.CostcoConfig{
				Email:           "global-cfg@example.com",
				WarehouseNumber: "777",
			},
		},
	}
	conn := NewCostcoConnector(cfg, discardLogger())
	var validatedWarehouses []string
	conn.validateTokens = func(_ context.Context, _ *costcogo.StoredTokens, warehouse string) error {
		validatedWarehouses = append(validatedWarehouses, warehouse)
		return nil
	}

	fixedNow := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	conn.now = func() time.Time { return fixedNow }
	legacyExp := fixedNow.Add(45 * time.Minute)
	partnerExp := fixedNow.Add(15 * time.Minute)

	legacyID := makeTestJWT(t, map[string]any{"exp": legacyExp.Unix()})
	partnerID := makeTestJWT(t, map[string]any{"exp": partnerExp.Unix(), "email": "partner@example.com"})

	legacySummary, err := conn.Connect(t.Context(), appconnect.Request{
		Target:     TargetCostco,
		PasteInput: fmt.Sprintf(`{"id_token":%q,"refresh_token":"rt-legacy"}`, legacyID),
	}, func(_, _ string) {}, func(fn func(context.Context) error) error { return fn(t.Context()) })
	require.NoError(t, err)
	assert.Empty(t, legacySummary.Account)
	assert.Equal(t, filepath.Join(costcoDir, "tokens.json"), legacySummary.StorageLocation)

	partnerSummary, err := conn.Connect(t.Context(), appconnect.Request{
		Target:     TargetCostco,
		Account:    "partner",
		PasteInput: fmt.Sprintf(`{"id_token":%q,"refresh_token":"rt-partner"}`, partnerID),
	}, func(_, _ string) {}, func(fn func(context.Context) error) error { return fn(t.Context()) })
	require.NoError(t, err)
	assert.Equal(t, "partner", partnerSummary.Account)
	assert.Equal(t, filepath.Join(partnerDir, "tokens.json"), partnerSummary.StorageLocation)

	// Legacy used cfg warehouse 777; partner ignored global 777/999 and used DefaultWarehouse.
	assert.Equal(t, []string{"777", costcogo.DefaultWarehouse}, validatedWarehouses)

	partnerCfg, err := LoadCostcoConfig(filepath.Join(partnerDir, "config.json"), "partner")
	require.NoError(t, err)
	require.NotNil(t, partnerCfg)
	assert.Equal(t, "partner@example.com", partnerCfg.Email)
	assert.Empty(t, partnerCfg.WarehouseNumber, "global warehouse must not leak into named account config.json")

	// Connecting a named account with no email in JWT must NOT inherit global COSTCO_EMAIL.
	partner2ID := makeTestJWT(t, map[string]any{"exp": partnerExp.Unix()})
	_, err = conn.Connect(t.Context(), appconnect.Request{
		Target:     TargetCostco,
		Account:    "second",
		PasteInput: fmt.Sprintf(`{"id_token":%q,"refresh_token":"rt-second"}`, partner2ID),
	}, func(_, _ string) {}, func(fn func(context.Context) error) error { return fn(t.Context()) })
	require.NoError(t, err)
	secondCfg, err := LoadCostcoConfig(filepath.Join(costcoDir, "accounts", "second", "config.json"), "second")
	require.NoError(t, err)
	require.NotNil(t, secondCfg)
	assert.Empty(t, secondCfg.Email, "global COSTCO_EMAIL must not leak into named account")

	// ResolveCostcoClientConfig isolates global warehouse for named accounts and sets ConfigDir.
	resolvedPartner := ResolveCostcoClientConfig(cfg, "partner", partnerDir, &CostcoStoredConfig{WarehouseNumber: "512"}, nil)
	assert.Equal(t, "512", resolvedPartner.WarehouseNumber)
	assert.Equal(t, partnerDir, resolvedPartner.ConfigDir)
	resolvedLegacy := ResolveCostcoClientConfig(cfg, "", legacyDir, &CostcoStoredConfig{WarehouseNumber: "512"}, nil)
	assert.Equal(t, "777", resolvedLegacy.WarehouseNumber)
	assert.Equal(t, legacyDir, resolvedLegacy.ConfigDir)

	// Discovery & Status list all accounts and pick earliest expiry.
	named, err := listNamedCostcoAccountsIn(costcoDir)
	require.NoError(t, err)
	assert.Equal(t, []string{"partner", "second"}, named)
	all, err := ListAllCostcoAccounts()
	require.NoError(t, err)
	assert.Equal(t, []string{"", "partner", "second"}, all)

	st, err := conn.Status(t.Context())
	require.NoError(t, err)
	assert.True(t, st.Connected)
	assert.Equal(t, []string{"default", "partner", "second"}, st.Accounts)
	assert.Equal(t, partnerExp.Unix(), st.ExpiresAt.Unix())

	// Disconnect partner leaves legacy and second intact.
	discRes, err := conn.Disconnect(t.Context(), "partner")
	require.NoError(t, err)
	assert.Equal(t, "partner", discRes.Account)
	assert.NoFileExists(t, filepath.Join(partnerDir, "tokens.json"))
	assert.FileExists(t, filepath.Join(costcoDir, "tokens.json"))

	allAfterDisc, err := ListAllCostcoAccounts()
	require.NoError(t, err)
	assert.Equal(t, []string{"", "second"}, allAfterDisc)

	// Broken named account tokens.json (corrupt JSON) stays discovered so doctor/sync fail loudly.
	brokenDir := filepath.Join(costcoDir, "accounts", "broken")
	require.NoError(t, os.MkdirAll(brokenDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(brokenDir, "tokens.json"), []byte(`{not-json`), 0o600))
	allWithBroken, err := ListAllCostcoAccounts()
	require.NoError(t, err)
	assert.Contains(t, allWithBroken, "broken")

	// Status also fails loudly on a malformed named account tokens.json while ignoring stray files/invalid dir names.
	require.NoError(t, os.WriteFile(filepath.Join(costcoDir, "accounts", ".DS_Store"), []byte("ignore"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(costcoDir, "accounts", "bad.name"), 0o700))
	_, err = conn.Status(t.Context())
	require.Error(t, err)
	require.NoError(t, os.RemoveAll(brokenDir))

	// Broken config.json (without tokens.json) also stays discovered so doctor/sync fail loudly.
	brokenCfgDir := filepath.Join(costcoDir, "accounts", "broken-cfg")
	require.NoError(t, os.MkdirAll(brokenCfgDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(brokenCfgDir, "config.json"), []byte(`{broken`), 0o600))
	allWithBrokenCfg, err := ListAllCostcoAccounts()
	require.NoError(t, err)
	assert.Contains(t, allWithBrokenCfg, "broken-cfg")
	assert.NotContains(t, allWithBrokenCfg, "bad.name")
	require.NoError(t, os.RemoveAll(brokenCfgDir))

	// Non-regular tokens.json (e.g. a directory) stays discovered so doctor/sync fail loudly.
	nonRegDir := filepath.Join(costcoDir, "accounts", "bad-tok-dir")
	require.NoError(t, os.MkdirAll(filepath.Join(nonRegDir, "tokens.json"), 0o700))
	allWithNonReg, err := ListAllCostcoAccounts()
	require.NoError(t, err)
	assert.Contains(t, allWithNonReg, "bad-tok-dir")
	require.NoError(t, os.RemoveAll(nonRegDir))

	// Non-regular config.json (e.g. a directory) also stays discovered.
	nonRegCfgDir := filepath.Join(costcoDir, "accounts", "bad-cfg-dir")
	require.NoError(t, os.MkdirAll(filepath.Join(nonRegCfgDir, "config.json"), 0o700))
	allWithNonRegCfg, err := ListAllCostcoAccounts()
	require.NoError(t, err)
	assert.Contains(t, allWithNonRegCfg, "bad-cfg-dir")
	require.NoError(t, os.RemoveAll(nonRegCfgDir))

	// Status ignores stray files and invalid dir names when all valid accounts parse cleanly.
	stClean, err := conn.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"default", "second"}, stClean.Accounts)
}

func TestCostcoConnector_MultiAccountEdgeCasesAndLeases(t *testing.T) {
	costcoDir := setIsolatedCostcoDir(t)

	// Missing accounts directory returns empty slice with no error.
	named, err := listNamedCostcoAccountsIn(costcoDir)
	require.NoError(t, err)
	assert.Empty(t, named)

	// Legacy config path and invalid account rejection.
	defCfgPath, err := CostcoConfigPathForAccount("")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(costcoDir, "config.json"), defCfgPath)
	_, err = CostcoConfigPathForAccount("../bad")
	require.Error(t, err)
	resolvedDefault := ResolveCostcoClientConfig(&config.Config{
		Providers: config.ProvidersConfig{Costco: config.CostcoConfig{WarehouseNumber: "812"}},
	}, "", "", nil, nil)
	assert.Equal(t, "812", resolvedDefault.WarehouseNumber)

	// Lease-if-dir-exists emits account-aware fix command when account directory is missing.
	missingLegacyTok := filepath.Join(costcoDir, "missing-legacy", "tokens.json")
	_, err = AcquireCostcoTokenLeaseIfDirExists(missingLegacyTok, "", "sync costco")
	require.ErrorIs(t, err, ErrCostcoTokenNotFound)
	assert.Contains(t, err.Error(), "itemize connect costco")

	missingNamedTok := filepath.Join(costcoDir, "accounts", "partner", "tokens.json")
	_, err = AcquireCostcoTokenLeaseIfDirExists(missingNamedTok, "partner", "sync costco:partner")
	require.ErrorIs(t, err, ErrCostcoTokenNotFound)
	assert.Contains(t, err.Error(), "itemize connect costco -account partner")

	// Browser Connect for a named account propagates account-aware paste hint on unsupported OS.
	conn := NewCostcoConnector(&config.Config{}, discardLogger())
	conn.launchBrowser = func(context.Context, browserauth.LaunchOptions) (browserSession, error) {
		return nil, browserauth.ErrBrowserUnsupported
	}
	_, err = conn.Connect(t.Context(), appconnect.Request{
		Target:  TargetCostco,
		Account: "partner",
	}, func(_, _ string) {}, func(fn func(context.Context) error) error { return fn(t.Context()) })
	require.ErrorIs(t, err, browserauth.ErrBrowserUnsupported)
	assert.Contains(t, err.Error(), "itemize connect costco -account partner -paste")

	// DiscoverCostcoState + targets.ResolveSingleTarget map "default" -> "" only
	// when legacy ~/.costco/ has state and ~/.costco/accounts/default/ has none.
	resolveAlias := func(acct string) string {
		accts, hasNamedDef, dErr := DiscoverCostcoState()
		require.NoError(t, dErr)
		tgt, rErr := targets.ResolveSingleTarget(&config.Config{}, targets.Discovery{
			CostcoAccounts:        accts,
			CostcoHasNamedDefault: hasNamedDef,
		}, targets.ProviderCostco, acct)
		require.NoError(t, rErr)
		return tgt.Account
	}
	assert.Equal(t, "default", resolveAlias("default"), "unconfigured both paths keeps default")
	assert.Equal(t, "partner", resolveAlias("partner"), "non-default stays unchanged")
	assert.Equal(t, "", resolveAlias(""), "empty stays empty")

	require.NoError(t, os.MkdirAll(costcoDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(costcoDir, "tokens.json"), []byte(`{"id_token":"leg","refresh_token":"rt"}`), 0o600))
	assert.Equal(t, "", resolveAlias("default"), "legacy-only aliases default -> empty")

	namedDefDir := filepath.Join(costcoDir, "accounts", "default")
	require.NoError(t, os.MkdirAll(namedDefDir, 0o700))

	// Disconnected config-only named default (preserving custom warehouse) must not alias to legacy.
	require.NoError(t, os.WriteFile(filepath.Join(namedDefDir, "config.json"), []byte(`{"warehouse_number":"421"}`), 0o600))
	assert.Equal(t, "default", resolveAlias("default"), "config-only named default must not fall back to legacy")
	hasNamedDef, err := HasCostcoNamedDefault()
	require.NoError(t, err)
	assert.True(t, hasNamedDef)
	require.NoError(t, os.Remove(filepath.Join(namedDefDir, "config.json")))

	// Empty (0-byte) named default tokens.json must also prevent legacy fallback.
	require.NoError(t, os.WriteFile(filepath.Join(namedDefDir, "tokens.json"), nil, 0o600))
	assert.Equal(t, "default", resolveAlias("default"), "empty-token named default must not fall back to legacy")

	// Broken JSON named default must not fall back to legacy.
	require.NoError(t, os.WriteFile(filepath.Join(namedDefDir, "tokens.json"), []byte(`{corrupt`), 0o600))
	assert.Equal(t, "default", resolveAlias("default"), "broken named default must not fall back to legacy")

	// Valid named default coexisting with legacy stays distinct in both discovery and Status.
	require.NoError(t, os.WriteFile(filepath.Join(namedDefDir, "tokens.json"), []byte(`{"id_token":"named","refresh_token":"rt"}`), 0o600))
	assert.Equal(t, "default", resolveAlias("default"), "valid named default stays distinct from legacy")

	assert.Contains(t, CostcoDisplayPath("", "tokens.json"), "tokens.json")
	assert.Contains(t, CostcoDisplayPath("partner", "config.json"), filepath.Join("accounts", "partner", "config.json"))

	stBoth, err := conn.Status(t.Context())
	require.NoError(t, err)
	assert.True(t, stBoth.Connected)
	assert.Equal(t, []string{"default", "~/.costco"}, stBoth.Accounts, "Status must keep legacy and named default distinct")

	// Account-aware recovery command when a named account's config/token file is a symlink.
	if runtime.GOOS != "windows" {
		partnerDir := filepath.Join(costcoDir, "accounts", "partner")
		require.NoError(t, os.MkdirAll(partnerDir, 0o700))
		realCfg := filepath.Join(t.TempDir(), "real-config.json")
		require.NoError(t, os.WriteFile(realCfg, []byte(`{"warehouse_number":"100"}`), 0o600))
		symCfg := filepath.Join(partnerDir, "config.json")
		require.NoError(t, os.Symlink(realCfg, symCfg))
		_, symErr := LoadCostcoConfig(symCfg, "partner")
		require.ErrorIs(t, symErr, ErrCostcoConfigSymlink)
		assert.Contains(t, symErr.Error(), "itemize connect costco -account partner")

		symTok := filepath.Join(partnerDir, "tokens.json")
		require.NoError(t, os.Symlink(realCfg, symTok))
		_, symTokErr := LoadCostcoTokens(symTok, "partner")
		require.ErrorIs(t, symTokErr, ErrCostcoTokenSymlink)
		assert.Contains(t, symTokErr.Error(), "itemize connect costco -account partner")
	}
}
