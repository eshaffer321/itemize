package openrouter

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	authsvc "github.com/eshaffer321/itemize/internal/application/auth"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestCredentialStore(t *testing.T) credentials.Store {
	t.Helper()
	return credentials.NewStore(credentials.StoreOptions{
		Keyring:   credentials.NewMemoryKeyring(),
		FilePath:  filepath.Join(t.TempDir(), "credentials.json"),
		ForceFile: true,
		GOOS:      "linux",
	})
}

func TestAuthProvider_PKCEAndExchangeLifecycle(t *testing.T) {
	t.Run("completes PKCE loopback flow, exchanges code, validates via GET /key, and persists KindOAuthPKCE", func(t *testing.T) {
		var (
			mu             sync.Mutex
			exchangeMethod string
			exchangeErr    error
			exchangeBody   map[string]string
			exchangeHdrs   http.Header
			keyCheckMethod string
			keyCheckCalls  int
			keyCheckHdrs   http.Header
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/auth/keys":
				var decoded map[string]string
				decErr := json.NewDecoder(r.Body).Decode(&decoded)
				mu.Lock()
				exchangeMethod = r.Method
				exchangeErr = decErr
				exchangeBody = decoded
				exchangeHdrs = r.Header.Clone()
				mu.Unlock()
				if r.Method != http.MethodPost || decErr != nil {
					http.Error(w, "bad exchange request", http.StatusBadRequest)
					return
				}
				_, _ = io.WriteString(w, `{"key":"sk-or-v1-pkce-issued-secret"}`)
			case "/api/v1/key":
				mu.Lock()
				keyCheckMethod = r.Method
				keyCheckCalls++
				keyCheckHdrs = r.Header.Clone()
				mu.Unlock()
				if r.Method != http.MethodGet {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				_, _ = io.WriteString(w, `{"data":{"is_free_tier":true,"free_model_daily_requests":{"limit":50,"remaining":50,"used":0}}}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		var logBuf strings.Builder
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		store := newTestCredentialStore(t)
		svc := authsvc.NewService(store, logger)
		provider := NewAuthProvider(AuthOptions{
			AuthBaseURL: srv.URL + "/auth",
			APIBaseURL:  srv.URL + "/api/v1",
			Logger:      logger,
		})
		assert.Equal(t, "openrouter", provider.Name())
		assert.Equal(t, "OpenRouter (OAuth PKCE)", provider.DisplayName())
		svc.RegisterProvider(provider)

		var (
			promptedURL   string
			expectedState string
		)
		httpClient := &http.Client{Timeout: 5 * time.Second}
		flow, err := svc.StartLogin(context.Background(), "openrouter", authsvc.LoginOptions{
			Timeout: 5 * time.Second,
		})
		require.NoError(t, err)
		defer flow.Cancel()
		promptedURL = flow.AuthURL
		parsed, parseErr := url.Parse(flow.AuthURL)
		require.NoError(t, parseErr)
		q := parsed.Query()
		cbURL := q.Get("callback_url")
		require.NotEmpty(t, cbURL)
		assert.Empty(t, q.Get("state"), "state must travel inside callback_url rather than outer /auth query")
		assert.Equal(t, "S256", q.Get("code_challenge_method"))
		assert.NotEmpty(t, q.Get("code_challenge"))

		cbParsed, cbParseErr := url.Parse(cbURL)
		require.NoError(t, cbParseErr)
		assert.Equal(t, "127.0.0.1", cbParsed.Hostname())
		assert.True(t, strings.HasPrefix(cbParsed.Path, openRouterCallbackPrefix))
		expectedState = cbParsed.Query().Get("state")
		require.NotEmpty(t, expectedState)

		// Simulate OpenRouter's production redirect: preserves callback_url (including state) and appends only code.
		go func() {
			// First probe a guessable /callback?error=access_denied path and verify it gets 404 without killing the pending flow.
			guessURL := (&url.URL{
				Scheme:   "http",
				Host:     cbParsed.Host,
				Path:     "/callback",
				RawQuery: "error=access_denied",
			}).String()
			if guessResp, guessErr := httpClient.Get(guessURL); guessErr == nil {
				assert.Equal(t, http.StatusNotFound, guessResp.StatusCode)
				_ = guessResp.Body.Close()
			}

			cbQuery := cbParsed.Query()
			cbQuery.Set("code", "or-auth-code-secret")
			cbParsed.RawQuery = cbQuery.Encode()
			resp, getErr := httpClient.Get(cbParsed.String())
			if getErr == nil {
				_ = resp.Body.Close()
			}
		}()
		gotRec, err := flow.Wait(context.Background())
		require.NoError(t, err)
		status := gotRec.Redacted(time.Now().UTC())
		assert.NotEmpty(t, promptedURL)
		assert.Equal(t, "openrouter", status.Provider)
		assert.Equal(t, credentials.KindOAuthPKCE, status.Kind)
		assert.Equal(t, DefaultModel, status.Model)
		assert.True(t, status.HasSecret)

		rec, err := store.Get(context.Background(), credentials.ProviderOpenRouter)
		require.NoError(t, err)
		assert.Equal(t, "sk-or-v1-pkce-issued-secret", rec.APIKey)
		assert.Equal(t, DefaultModel, rec.Model)
		assert.Equal(t, srv.URL+"/api/v1", rec.BaseURL)

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, http.MethodPost, exchangeMethod)
		require.NoError(t, exchangeErr)
		assert.Equal(t, http.MethodGet, keyCheckMethod)
		assert.Equal(t, "or-auth-code-secret", exchangeBody["code"])
		assert.Equal(t, "S256", exchangeBody["code_challenge_method"])
		verifier := exchangeBody["code_verifier"]
		require.Len(t, verifier, 43)

		// Verify S256(verifier) matches the code_challenge sent in authURL.
		parsedAuth, err := url.Parse(promptedURL)
		require.NoError(t, err)
		sum := sha256.Sum256([]byte(verifier))
		expectedChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
		assert.Equal(t, expectedChallenge, parsedAuth.Query().Get("code_challenge"))

		assert.Equal(t, AppReferer, exchangeHdrs.Get("HTTP-Referer"))
		assert.Equal(t, AppTitle, exchangeHdrs.Get("X-OpenRouter-Title"))
		assert.Equal(t, AppTitle, exchangeHdrs.Get("X-Title"))

		assert.Equal(t, 1, keyCheckCalls)
		assert.Equal(t, "Bearer sk-or-v1-pkce-issued-secret", keyCheckHdrs.Get("Authorization"))

		// Secret hygiene: key, verifier, code, and state must never appear in logs.
		logs := logBuf.String()
		assert.NotContains(t, logs, "sk-or-v1-pkce-issued-secret")
		assert.NotContains(t, logs, verifier)
		assert.NotContains(t, logs, "or-auth-code-secret")
		assert.NotContains(t, logs, expectedState)
	})

	t.Run("preserves custom -model override in persisted credential", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/auth/keys":
				_, _ = io.WriteString(w, `{"key":"sk-or-v1-paid-model-secret"}`)
			case "/api/v1/key":
				_, _ = io.WriteString(w, `{"data":{"is_free_tier":false}}`)
			}
		}))
		defer srv.Close()

		store := newTestCredentialStore(t)
		svc := authsvc.NewService(store, nil)
		svc.RegisterProvider(NewAuthProvider(AuthOptions{
			AuthBaseURL: srv.URL + "/auth",
			APIBaseURL:  srv.URL + "/api/v1",
		}))

		httpClient := &http.Client{Timeout: 5 * time.Second}
		flow, err := svc.StartLogin(context.Background(), "openrouter", authsvc.LoginOptions{
			Model:   "anthropic/claude-haiku-4.5",
			Timeout: 5 * time.Second,
		})
		require.NoError(t, err)
		defer flow.Cancel()
		parsed, _ := url.Parse(flow.AuthURL)
		cbParsed, _ := url.Parse(parsed.Query().Get("callback_url"))
		q := cbParsed.Query()
		q.Set("code", "code-123")
		cbParsed.RawQuery = q.Encode()
		go func() {
			resp, getErr := httpClient.Get(cbParsed.String())
			if getErr == nil {
				_ = resp.Body.Close()
			}
		}()
		gotRec, err := flow.Wait(context.Background())
		require.NoError(t, err)
		status := gotRec.Redacted(time.Now().UTC())
		assert.Equal(t, "anthropic/claude-haiku-4.5", status.Model)
	})
}

func TestAuthProvider_EdgeAndErrorCases(t *testing.T) {
	t.Run("denied consent without state param yields clean declined message (not state mismatch)", func(t *testing.T) {
		provider := NewAuthProvider(AuthOptions{})
		flow, err := provider.StartLogin(context.Background(), authsvc.LoginOptions{Timeout: 5 * time.Second})
		require.NoError(t, err)
		defer flow.Cancel()

		cbParsed, err := url.Parse(flow.RedirectURI)
		require.NoError(t, err)
		cbParsed.RawQuery = "error=access_denied&error_description=User+denied+access"

		go func() {
			resp, getErr := (&http.Client{Timeout: 5 * time.Second}).Get(cbParsed.String())
			if getErr == nil {
				_ = resp.Body.Close()
			}
		}()

		_, waitErr := flow.Wait(context.Background())
		require.Error(t, waitErr)
		assert.Contains(t, waitErr.Error(), "declined or canceled")
		assert.NotContains(t, waitErr.Error(), "state mismatch")
		assert.Contains(t, waitErr.Error(), "itemize auth login openrouter")
	})

	t.Run("non-access_denied OAuth error yields sign-in failed guidance", func(t *testing.T) {
		provider := NewAuthProvider(AuthOptions{})
		flow, err := provider.StartLogin(context.Background(), authsvc.LoginOptions{Timeout: 5 * time.Second})
		require.NoError(t, err)
		defer flow.Cancel()

		cbParsed, err := url.Parse(flow.RedirectURI)
		require.NoError(t, err)
		cbParsed.RawQuery = "error=server_error&error_description=temporarily+unavailable"

		go func() {
			resp, getErr := (&http.Client{Timeout: 5 * time.Second}).Get(cbParsed.String())
			if getErr == nil {
				_ = resp.Body.Close()
			}
		}()

		_, waitErr := flow.Wait(context.Background())
		require.Error(t, waitErr)
		assert.Contains(t, waitErr.Error(), "OpenRouter sign-in failed")
		assert.Contains(t, waitErr.Error(), "itemize auth login openrouter")
	})

	t.Run("exchange handles 400, 403, 500, empty key, and malformed JSON", func(t *testing.T) {
		cases := []struct {
			name        string
			status      int
			body        string
			wantContain string
		}{
			{
				name:        "400 expired or mismatched verifier strips echoed secret",
				status:      http.StatusBadRequest,
				body:        `{"error":{"code":400,"message":"Invalid code verifier: echoed-verifier-secret"}}`,
				wantContain: "expired/reused code",
			},
			{
				name:        "403 expired authorization code suggests restarting login",
				status:      http.StatusForbidden,
				body:        `{"error":{"code":403,"message":"Authorization code expired: echoed-verifier-secret"}}`,
				wantContain: "expired or invalid authorization code",
			},
			{
				name:        "403 unverified session suggests account verification",
				status:      http.StatusForbidden,
				body:        `{"error":{"code":403,"message":"Account verification required"}}`,
				wantContain: "verification required",
			},
			{
				name:        "500 upstream error",
				status:      http.StatusInternalServerError,
				body:        `internal error`,
				wantContain: "status 500",
			},
			{
				name:        "200 empty key",
				status:      http.StatusOK,
				body:        `{"key":"   "}`,
				wantContain: "empty API key",
			},
			{
				name:        "200 invalid JSON",
				status:      http.StatusOK,
				body:        `{bad`,
				wantContain: "parse OpenRouter code exchange response",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				}))
				defer srv.Close()

				provider := NewAuthProvider(AuthOptions{
					AuthBaseURL: srv.URL + "/auth",
					APIBaseURL:  srv.URL + "/api/v1",
				})
				flow, err := provider.StartLogin(context.Background(), authsvc.LoginOptions{Timeout: 5 * time.Second})
				require.NoError(t, err)
				defer flow.Cancel()

				cbParsed, err := url.Parse(flow.AuthURL)
				require.NoError(t, err)
				innerCB, err := url.Parse(cbParsed.Query().Get("callback_url"))
				require.NoError(t, err)
				q := innerCB.Query()
				q.Set("code", "secret-code-do-not-leak")
				innerCB.RawQuery = q.Encode()

				go func() {
					resp, getErr := (&http.Client{Timeout: 5 * time.Second}).Get(innerCB.String())
					if getErr == nil {
						_ = resp.Body.Close()
					}
				}()

				_, waitErr := flow.Wait(context.Background())
				require.Error(t, waitErr)
				assert.Contains(t, waitErr.Error(), tc.wantContain)
				assert.NotContains(t, waitErr.Error(), "secret-code-do-not-leak")
				assert.NotContains(t, waitErr.Error(), "echoed-verifier-secret")
			})
		}
	})

	t.Run("Validate checks nil record, missing key, and uses GET /key", func(t *testing.T) {
		p := NewAuthProvider(AuthOptions{})
		require.Error(t, p.Validate(context.Background(), nil))
		require.Error(t, p.Validate(context.Background(), &credentials.Record{APIKey: "   "}))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer sk-or-v1-good" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"code":401,"message":"Invalid key"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"data":{"is_free_tier":true}}`)
		}))
		defer srv.Close()

		require.NoError(t, p.Validate(context.Background(), &credentials.Record{
			APIKey:  "sk-or-v1-good",
			BaseURL: srv.URL + "/api/v1",
		}))
		err := p.Validate(context.Background(), &credentials.Record{
			APIKey:  "sk-or-v1-bad",
			BaseURL: srv.URL + "/api/v1",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "itemize auth login openrouter")
	})

	t.Run("Validate retries transient 503 on GET /key without minting another key", func(t *testing.T) {
		var (
			mu            sync.Mutex
			exchangeCalls int
			keyCalls      int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/auth/keys":
				mu.Lock()
				exchangeCalls++
				mu.Unlock()
				_, _ = io.WriteString(w, `{"key":"sk-or-v1-retried-key"}`)
			case "/api/v1/key":
				mu.Lock()
				keyCalls++
				attempt := keyCalls
				mu.Unlock()
				if attempt == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"error":{"code":503,"message":"temporarily unavailable: sk-or-v1-retried-key"}}`)
					return
				}
				_, _ = io.WriteString(w, `{"data":{"is_free_tier":true}}`)
			}
		}))
		defer srv.Close()

		var logBuf strings.Builder
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		store := newTestCredentialStore(t)
		svc := authsvc.NewService(store, logger)
		svc.RegisterProvider(NewAuthProvider(AuthOptions{
			AuthBaseURL: srv.URL + "/auth",
			APIBaseURL:  srv.URL + "/api/v1",
			Logger:      logger,
		}))

		httpClient := &http.Client{Timeout: 5 * time.Second}
		flow, err := svc.StartLogin(context.Background(), "openrouter", authsvc.LoginOptions{
			Timeout: 10 * time.Second,
		})
		require.NoError(t, err)
		defer flow.Cancel()
		parsed, _ := url.Parse(flow.AuthURL)
		cbParsed, _ := url.Parse(parsed.Query().Get("callback_url"))
		q := cbParsed.Query()
		q.Set("code", "code-retry")
		cbParsed.RawQuery = q.Encode()
		go func() {
			resp, getErr := httpClient.Get(cbParsed.String())
			if getErr == nil {
				_ = resp.Body.Close()
			}
		}()
		gotRec, err := flow.Wait(context.Background())
		require.NoError(t, err)
		status := gotRec.Redacted(time.Now().UTC())
		assert.Equal(t, "openrouter", status.Provider)
		assert.NotContains(t, logBuf.String(), "sk-or-v1-retried-key")
		assert.Contains(t, logBuf.String(), "status=503")

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, 1, exchangeCalls, "must exchange code only once even when GET /key hits transient 503")
		assert.Equal(t, 2, keyCalls)
	})

	t.Run("rejects insecure non-loopback HTTP authBaseURL", func(t *testing.T) {
		p := NewAuthProvider(AuthOptions{AuthBaseURL: "http://openrouter.ai/auth"})
		_, err := p.StartLogin(context.Background(), authsvc.LoginOptions{Timeout: time.Second})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unencrypted http://")
	})

	t.Run("PKCE exchange client blocks cross-origin redirects even without Authorization header", func(t *testing.T) {
		var otherCalled atomicBool
		otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			otherCalled.set(true)
			_, _ = io.WriteString(w, `{"key":"sk-or-v1-hijacked"}`)
		}))
		defer otherSrv.Close()

		redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, otherSrv.URL+"/api/v1/auth/keys", http.StatusTemporaryRedirect)
		}))
		defer redirectSrv.Close()

		p := NewAuthProvider(AuthOptions{
			AuthBaseURL: redirectSrv.URL + "/auth",
			APIBaseURL:  redirectSrv.URL + "/api/v1",
			HTTPClient:  &http.Client{Timeout: 5 * time.Second},
		})
		_, err := p.exchangeAuthorizationCode(context.Background(), "secret-code", "secret-verifier", DefaultModel)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different origin")
		assert.False(t, otherCalled.get())
		assert.NotContains(t, err.Error(), "secret-code")
		assert.NotContains(t, err.Error(), "secret-verifier")
	})

	t.Run("callback wait expiry wraps ErrFlowExpired only when waitCtx is live", func(t *testing.T) {
		p := NewAuthProvider(AuthOptions{
			AuthBaseURL: "https://openrouter.example/auth",
			APIBaseURL:  "https://openrouter.example/api/v1",
		})

		flowExp, err := p.StartLogin(context.Background(), authsvc.LoginOptions{Timeout: 25 * time.Millisecond})
		require.NoError(t, err)
		defer flowExp.Cancel()
		_, err = flowExp.Wait(context.Background())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.ErrorIs(t, err, authsvc.ErrFlowExpired)

		flowCxl, err := p.StartLogin(context.Background(), authsvc.LoginOptions{Timeout: 5 * time.Second})
		require.NoError(t, err)
		defer flowCxl.Cancel()
		cxlCtx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = flowCxl.Wait(cxlCtx)
		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, authsvc.ErrFlowExpired)

		flowDL, err := p.StartLogin(context.Background(), authsvc.LoginOptions{Timeout: 5 * time.Second})
		require.NoError(t, err)
		defer flowDL.Cancel()
		dlCtx, dlCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer dlCancel()
		_, err = flowDL.Wait(dlCtx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.NotErrorIs(t, err, authsvc.ErrFlowExpired)
	})
}

type atomicBool struct {
	mu sync.Mutex
	v  bool
}

func (a *atomicBool) set(v bool) {
	a.mu.Lock()
	a.v = v
	a.mu.Unlock()
}

func (a *atomicBool) get() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.v
}
