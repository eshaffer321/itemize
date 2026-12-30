package openai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/adapters/clients/llmretry"
	"github.com/eshaffer321/itemize/internal/application/auth"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

func newTestCredStore(t *testing.T) credentials.Store {
	t.Helper()
	return credentials.NewStore(credentials.StoreOptions{
		Keyring:   credentials.NewMemoryKeyring(),
		FilePath:  filepath.Join(t.TempDir(), "credentials.json"),
		ForceFile: true,
		GOOS:      "linux",
	})
}

func doTestGET(t *testing.T, rawURL string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

func TestSIWCAuthProvider_StartLogin_AndLogoutHostIDPersistence(t *testing.T) {
	store := newTestCredStore(t)
	hostIDPath := filepath.Join(t.TempDir(), "chatgpt-host.json")

	var mu sync.Mutex
	var tokenForm url.Values
	var tokenContentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/oauth/token":
			body, err := io.ReadAll(r.Body)
			if !assert.NoError(t, err) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			form, err := url.ParseQuery(string(body))
			if !assert.NoError(t, err) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			tokenForm = form
			tokenContentType = r.Header.Get("Content-Type")
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"access_token": "siwc-access-1",
				"refresh_token": "siwc-refresh-1",
				"expires_in": 3600,
				"scope": "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct",
				"token_type": "Bearer"
			}`)
		case "/v1/models":
			assert.Equal(t, "Bearer siwc-access-1", r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-5.4","visibility":"list"},{"slug":"gpt-5.4-mini","visibility":"list"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	provider := NewSIWCAuthProvider(SIWCOptions{
		AuthBaseURL: srv.URL,
		APIBaseURL:  srv.URL + "/v1",
		HostIDPath:  hostIDPath,
		Store:       store,
		Now:         func() time.Time { return now },
	})

	svc := auth.NewService(store, nil)
	svc.RegisterProvider(provider)

	flow, err := svc.StartLogin(context.Background(), "chatgpt", auth.LoginOptions{})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(flow.RedirectURI, "http://127.0.0.1:"), "must bind 127.0.0.1 not localhost: %s", flow.RedirectURI)
	assert.True(t, strings.HasSuffix(flow.RedirectURI, "/auth/callback"))

	parsedAuth, err := url.Parse(flow.AuthURL)
	require.NoError(t, err)
	q := parsedAuth.Query()
	assert.Equal(t, "code", q.Get("response_type"))
	assert.Equal(t, "dynamic_agent_client", q.Get("client_id"))
	assert.Equal(t, flow.RedirectURI, q.Get("redirect_uri"))
	assert.Equal(t, "S256", q.Get("code_challenge_method"))
	assert.NotEmpty(t, q.Get("code_challenge"))
	assert.Equal(t, "itemize", q.Get("agent_name_hint"))
	firstHostID := q.Get("ext_agent_host_id")
	assert.True(t, strings.HasPrefix(firstHostID, "urn:uuid:"), "ext_agent_host_id must have urn:uuid: prefix")
	assert.Equal(t, "https://api.openai.com/v1", q.Get("resource"))
	assert.Equal(t, siwcRequestedScopes, q.Get("scope"))

	// Simulate OpenAI redirecting back with code + state + dynamically issued client_id.
	cbURL := fmt.Sprintf("%s?code=auth-code-123&state=%s&client_id=oaiapp_issued_999", flow.RedirectURI, url.QueryEscape(q.Get("state")))
	cbResp := doTestGET(t, cbURL)
	_ = cbResp.Body.Close()
	assert.Equal(t, http.StatusOK, cbResp.StatusCode)

	rec, err := flow.Wait(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "chatgpt", rec.Provider)
	assert.Equal(t, "oaiapp_issued_999", rec.ClientID)
	assert.Equal(t, "siwc-access-1", rec.AccessToken)
	assert.Equal(t, "siwc-refresh-1", rec.RefreshToken)
	assert.Equal(t, "gpt-5.4-mini", rec.Model)
	assert.Contains(t, rec.Scopes, "chatgpt.tokens.use.direct")

	mu.Lock()
	assert.Equal(t, "application/x-www-form-urlencoded", tokenContentType)
	assert.Equal(t, "authorization_code", tokenForm.Get("grant_type"))
	assert.Equal(t, "oaiapp_issued_999", tokenForm.Get("client_id"))
	assert.Equal(t, "auth-code-123", tokenForm.Get("code"))
	assert.NotEmpty(t, tokenForm.Get("code_verifier"))
	assert.Equal(t, flow.RedirectURI, tokenForm.Get("redirect_uri"))
	assert.Equal(t, "https://api.openai.com/v1", tokenForm.Get("resource"))
	mu.Unlock()

	// Re-authorizing while stored record exists reuses stored oaiapp_... ClientID.
	flowReauth, err := svc.StartLogin(context.Background(), "chatgpt", auth.LoginOptions{})
	require.NoError(t, err)
	reauthURL, err := url.Parse(flowReauth.AuthURL)
	require.NoError(t, err)
	assert.Equal(t, "oaiapp_issued_999", reauthURL.Query().Get("client_id"))
	assert.Equal(t, firstHostID, reauthURL.Query().Get("ext_agent_host_id"))
	flowReauth.Cancel()

	// After logout, ClientID clears (uses dynamic_agent_client) while ext_agent_host_id persists.
	require.NoError(t, svc.Logout(context.Background(), "chatgpt"))
	flowAfterLogout, err := svc.StartLogin(context.Background(), "chatgpt", auth.LoginOptions{})
	require.NoError(t, err)
	afterLogoutURL, err := url.Parse(flowAfterLogout.AuthURL)
	require.NoError(t, err)
	assert.Equal(t, "dynamic_agent_client", afterLogoutURL.Query().Get("client_id"))
	assert.Equal(t, firstHostID, afterLogoutURL.Query().Get("ext_agent_host_id"))
	flowAfterLogout.Cancel()
}

func TestSIWCAuthProvider_DeclinedConsentAndMissingScope(t *testing.T) {
	t.Run("declined consent surfaces actionable fallback message", func(t *testing.T) {
		store := newTestCredStore(t)
		provider := NewSIWCAuthProvider(SIWCOptions{
			AuthBaseURL: "https://auth.example.test",
			HostIDPath:  filepath.Join(t.TempDir(), "host.json"),
			Store:       store,
		})
		flow, err := provider.StartLogin(context.Background(), auth.LoginOptions{})
		require.NoError(t, err)
		u, err := url.Parse(flow.AuthURL)
		require.NoError(t, err)

		cbResp := doTestGET(t, fmt.Sprintf("%s?error=access_denied&error_description=User+declined&state=%s", flow.RedirectURI, url.QueryEscape(u.Query().Get("state"))))
		_ = cbResp.Body.Close()

		_, err = flow.Wait(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "access_denied")
		assert.Contains(t, err.Error(), "OPENAI_API_KEY")
		assert.Contains(t, err.Error(), "CATEGORIZER_PROVIDER=openai")
	})

	t.Run("identity-only grant without chatgpt.tokens.use.direct is rejected", func(t *testing.T) {
		store := newTestCredStore(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"access_token": "id-only-tok",
				"refresh_token": "id-only-ref",
				"expires_in": 3600,
				"scope": "openid profile email offline_access"
			}`)
		}))
		defer srv.Close()

		provider := NewSIWCAuthProvider(SIWCOptions{
			AuthBaseURL: srv.URL,
			HostIDPath:  filepath.Join(t.TempDir(), "host.json"),
			Store:       store,
		})
		flow, err := provider.StartLogin(context.Background(), auth.LoginOptions{})
		require.NoError(t, err)
		u, err := url.Parse(flow.AuthURL)
		require.NoError(t, err)

		cbResp := doTestGET(t, fmt.Sprintf("%s?code=c1&client_id=oaiapp_1&state=%s", flow.RedirectURI, url.QueryEscape(u.Query().Get("state"))))
		_ = cbResp.Body.Close()

		_, err = flow.Wait(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "chatgpt.tokens.use.direct")
	})

	t.Run("Validate rejects model unavailable to tier", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-5.4-mini","visibility":"list"}]}`)
		}))
		defer srv.Close()

		provider := NewSIWCAuthProvider(SIWCOptions{APIBaseURL: srv.URL + "/v1"})
		err := provider.Validate(context.Background(), &credentials.Record{
			Provider:    credentials.ProviderChatGPT,
			AccessToken: "tok",
			Scopes:      []string{"chatgpt.tokens.use.direct"},
			Model:       "nonexistent-pro-model",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nonexistent-pro-model")
		assert.Contains(t, err.Error(), "gpt-5.4-mini")
	})
}

func TestSIWCClient_RefreshRotationAndConcurrency(t *testing.T) {
	now := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)

	t.Run("proactive refresh under concurrency performs one refresh and persists rotated refresh token", func(t *testing.T) {
		store := newTestCredStore(t)
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "old-access",
			RefreshToken: "old-refresh",
			ClientID:     "oaiapp_concurrent",
			Scopes:       []string{"openid", "chatgpt.tokens.use.direct"},
			Model:        "gpt-5.4-mini",
			ExpiresAt:    now.Add(30 * time.Second), // inside 60s skew -> triggers proactive refresh
		}))

		var refreshCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/accounts/oauth/token":
				count := refreshCalls.Add(1)
				body, _ := io.ReadAll(r.Body)
				form, _ := url.ParseQuery(string(body))
				assert.Equal(t, "refresh_token", form.Get("grant_type"))
				assert.Equal(t, "old-refresh", form.Get("refresh_token"))
				assert.Equal(t, "oaiapp_concurrent", form.Get("client_id"))
				assert.Equal(t, "https://api.openai.com/v1", form.Get("resource"))
				time.Sleep(25 * time.Millisecond)
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"access_token":"fresh-access-%d","refresh_token":"rotated-refresh-%d","expires_in":3600}`, count, count)
			case "/v1/responses":
				assert.Equal(t, "Bearer fresh-access-1", r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\"}\n\n")
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := NewSIWCClient(SIWCOptions{
			AuthBaseURL: srv.URL,
			APIBaseURL:  srv.URL + "/v1",
			Store:       store,
			Now:         func() time.Time { return now },
		})

		var wg sync.WaitGroup
		errs := make(chan error, 6)
		for range 6 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				resp, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
					Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
				})
				if err != nil {
					errs <- err
					return
				}
				if len(resp.Choices) != 1 || resp.Choices[0].Message.Content != "ok" {
					errs <- errors.New("unexpected response")
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}

		assert.Equal(t, int32(1), refreshCalls.Load(), "concurrent callers must share one single-flight refresh")
		stored, err := store.Get(context.Background(), credentials.ProviderChatGPT)
		require.NoError(t, err)
		assert.Equal(t, "fresh-access-1", stored.AccessToken)
		assert.Equal(t, "rotated-refresh-1", stored.RefreshToken)
	})

	t.Run("reactive 401 refresh retries once on responses and healthcheck", func(t *testing.T) {
		store := newTestCredStore(t)
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "revoked-early-access",
			RefreshToken: "ref-1",
			ClientID:     "oaiapp_401",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			Model:        "gpt-5.4-mini",
			ExpiresAt:    now.Add(1 * time.Hour),
		}))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/accounts/oauth/token":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"access_token":"refreshed-after-401","refresh_token":"ref-2","expires_in":3600}`)
			case "/v1/responses":
				if r.Header.Get("Authorization") == "Bearer revoked-early-access" {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = io.WriteString(w, `{"detail":"token expired"}`)
					return
				}
				assert.Equal(t, "Bearer refreshed-after-401", r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"recovered\"}\n\ndata: {\"type\":\"response.completed\"}\n\n")
			case "/v1/models":
				assert.Equal(t, "Bearer refreshed-after-401", r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-5.4-mini","visibility":"list"}]}`)
			}
		}))
		defer srv.Close()

		client := NewSIWCClient(SIWCOptions{
			AuthBaseURL: srv.URL,
			APIBaseURL:  srv.URL + "/v1",
			Store:       store,
			Now:         func() time.Time { return now },
		})

		resp, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.NoError(t, err)
		assert.Equal(t, "recovered", resp.Choices[0].Message.Content)
		require.NoError(t, client.HealthCheck(context.Background()))
	})

	t.Run("terminal invalid_grant refresh returns actionable re-login error", func(t *testing.T) {
		store := newTestCredStore(t)
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "expired",
			RefreshToken: "revoked-refresh",
			ClientID:     "oaiapp_bad",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:    now.Add(-5 * time.Minute),
		}))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"refresh token revoked"}`)
		}))
		defer srv.Close()

		client := NewSIWCClient(SIWCOptions{
			AuthBaseURL: srv.URL,
			APIBaseURL:  srv.URL + "/v1",
			Store:       store,
			Now:         func() time.Time { return now },
		})
		_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "gpt-5.4-mini",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "itemize auth login chatgpt")
	})
}

func TestSIWCClient_ErrorHandlingAndCheckOffline(t *testing.T) {
	now := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)

	t.Run("429 subscription_sharing_usage_limit_exceeded is terminal and not retried by llmretry", func(t *testing.T) {
		store := newTestCredStore(t)
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:    credentials.ProviderChatGPT,
			Kind:        credentials.KindOAuthPKCE,
			AccessToken: "tok-1",
			Scopes:      []string{"chatgpt.tokens.use.direct"},
			Model:       "gpt-5.4-mini",
			ExpiresAt:   now.Add(1 * time.Hour),
		}))

		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"Weekly cap reached","type":"rate_limit","code":"subscription_sharing_usage_limit_exceeded"}}`)
		}))
		defer srv.Close()

		client := NewSIWCClient(SIWCOptions{
			APIBaseURL: srv.URL + "/v1",
			Store:      store,
			Now:        func() time.Time { return now },
		})

		_, err := llmretry.DoWithOptions(context.Background(), nil, llmretry.Options{
			MaxAttempts: 3,
			Sleep:       func(context.Context, time.Duration) error { return nil },
		}, func(ctx context.Context) (*categorizer.ChatCompletionResponse, error) {
			return client.CreateChatCompletion(ctx, categorizer.ChatCompletionRequest{
				Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
			})
		})
		require.Error(t, err)
		assert.Equal(t, int32(1), attempts.Load(), "terminal plan usage limit must not be retried")
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.False(t, apiErr.IsRetryable())
		assert.Contains(t, err.Error(), "OPENAI_API_KEY")
		assert.Contains(t, err.Error(), "CATEGORIZER_PROVIDER=openai")
	})

	t.Run("403 eligibility error surfaces fallback guidance", func(t *testing.T) {
		store := newTestCredStore(t)
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:    credentials.ProviderChatGPT,
			Kind:        credentials.KindOAuthPKCE,
			AccessToken: "tok-1",
			Scopes:      []string{"chatgpt.tokens.use.direct"},
			Model:       "gpt-5.4-mini",
			ExpiresAt:   now.Add(1 * time.Hour),
		}))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"detail":"subscription_sharing_user_not_eligible"}`)
		}))
		defer srv.Close()

		client := NewSIWCClient(SIWCOptions{
			APIBaseURL: srv.URL + "/v1",
			Store:      store,
			Now:        func() time.Time { return now },
		})
		_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "subscription_sharing_user_not_eligible")
		assert.Contains(t, err.Error(), "OPENAI_API_KEY")
		assert.Contains(t, err.Error(), "itemize init")
		assert.NotContains(t, err.Error(), "claude-cli")
	})

	t.Run("CheckOffline and Endpoint", func(t *testing.T) {
		store := newTestCredStore(t)
		client := NewSIWCClient(SIWCOptions{
			Store: store,
			Now:   func() time.Time { return now },
		})
		assert.Equal(t, "", client.Endpoint())

		_, err := client.CheckOffline()
		require.Error(t, err)

		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "valid",
			RefreshToken: "ref",
			ClientID:     "oaiapp_1",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:    now.Add(20 * time.Minute),
		}))
		detail, err := client.CheckOffline()
		require.NoError(t, err)
		assert.Contains(t, detail, "offline")

		// Expired access token with valid refresh token still passes offline check.
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "expired",
			RefreshToken: "ref",
			ClientID:     "oaiapp_1",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:    now.Add(-5 * time.Minute),
		}))
		detail, err = client.CheckOffline()
		require.NoError(t, err)
		assert.Contains(t, detail, "refresh on use")
	})
}

func TestSIWCClient_HealthCheck_AndEdgeCases(t *testing.T) {
	now := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)

	t.Run("HealthCheck refreshes once on 401 and retries GET /models", func(t *testing.T) {
		store := newTestCredStore(t)
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "stale-tok",
			RefreshToken: "ref-tok",
			ClientID:     "oaiapp_hc",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			Model:        "gpt-5.4-mini",
			ExpiresAt:    now.Add(1 * time.Hour),
		}))

		var modelCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				if modelCalls.Add(1) == 1 {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = io.WriteString(w, `{"detail":"token revoked"}`)
					return
				}
				assert.Equal(t, "Bearer fresh-tok", r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-5.4-mini","visibility":"list"}]}`)
			case "/api/accounts/oauth/token":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"access_token":"fresh-tok","refresh_token":"ref-tok-2","expires_in":3600}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := NewSIWCClient(SIWCOptions{
			AuthBaseURL: srv.URL,
			APIBaseURL:  srv.URL + "/v1",
			Store:       store,
			Now:         func() time.Time { return now },
		})
		require.NoError(t, client.HealthCheck(context.Background()))
		assert.Equal(t, int32(2), modelCalls.Load())
	})

	t.Run("HealthCheck rejects zero eligible models and unavailable configured model", func(t *testing.T) {
		store := newTestCredStore(t)
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:    credentials.ProviderChatGPT,
			Kind:        credentials.KindOAuthPKCE,
			AccessToken: "tok",
			Scopes:      []string{"chatgpt.tokens.use.direct"},
			Model:       "unavailable-model",
			ExpiresAt:   now.Add(1 * time.Hour),
		}))

		srvEmpty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[]}`)
		}))
		defer srvEmpty.Close()

		cEmpty := NewSIWCClient(SIWCOptions{
			APIBaseURL: srvEmpty.URL + "/v1",
			Store:      store,
			Now:        func() time.Time { return now },
		})
		err := cEmpty.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "zero eligible models")

		srvMismatch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-5.4-mini","visibility":"list"}]}`)
		}))
		defer srvMismatch.Close()

		cMismatch := NewSIWCClient(SIWCOptions{
			APIBaseURL: srvMismatch.URL + "/v1",
			Store:      store,
			Now:        func() time.Time { return now },
		})
		err = cMismatch.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unavailable-model")
		assert.Contains(t, err.Error(), "gpt-5.4-mini")
	})

	t.Run("Validate handles nil record, missing token/scope, zero models, and case-insensitive normalization", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-5.4-mini","visibility":"list"}]}`)
		}))
		defer srv.Close()

		p := NewSIWCAuthProvider(SIWCOptions{APIBaseURL: srv.URL + "/v1"})
		require.Error(t, p.Validate(context.Background(), nil))
		require.Error(t, p.Validate(context.Background(), &credentials.Record{}))
		require.Error(t, p.Validate(context.Background(), &credentials.Record{AccessToken: "tok"}))

		rec := &credentials.Record{
			AccessToken: "tok",
			Scopes:      []string{"chatgpt.tokens.use.direct"},
			Model:       "GPT-5.4-MINI",
		}
		require.NoError(t, p.Validate(context.Background(), rec))
		assert.Equal(t, "gpt-5.4-mini", rec.Model)

		srvEmpty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"slug":"hidden","visibility":"hide"}]}`)
		}))
		defer srvEmpty.Close()
		pEmpty := NewSIWCAuthProvider(SIWCOptions{APIBaseURL: srvEmpty.URL + "/v1"})
		err := pEmpty.Validate(context.Background(), &credentials.Record{
			AccessToken: "tok",
			Scopes:      []string{"chatgpt.tokens.use.direct"},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "zero eligible models")
	})

	t.Run("CheckOffline and Endpoint cover nil, empty secret, missing scope, unrefreshable expiry, and custom endpoint", func(t *testing.T) {
		var nilClient *SIWCClient
		assert.Equal(t, "", nilClient.Endpoint())
		_, err := nilClient.CheckOffline()
		require.Error(t, err)

		store := newTestCredStore(t)
		customClient := NewSIWCClient(SIWCOptions{
			APIBaseURL: "https://user:pass@proxy.example.com/v1?x=1#frag",
			Store:      store,
			Now:        func() time.Time { return now },
		})
		assert.Equal(t, "https://proxy.example.com/v1", customClient.Endpoint())

		// Empty record (APIKey only without AccessToken/RefreshToken and no scope)
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider: credentials.ProviderChatGPT,
			Kind:     credentials.KindOAuthPKCE,
		}))
		_, err = customClient.CheckOffline()
		require.Error(t, err)

		// Has secret but missing scope
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:    credentials.ProviderChatGPT,
			Kind:        credentials.KindOAuthPKCE,
			AccessToken: "tok",
		}))
		_, err = customClient.CheckOffline()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "chatgpt.tokens.use.direct")

		// Expired without refresh_token/client_id
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:    credentials.ProviderChatGPT,
			Kind:        credentials.KindOAuthPKCE,
			AccessToken: "tok",
			Scopes:      []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:   now.Add(-5 * time.Minute),
		}))
		_, err = customClient.CheckOffline()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expired")
	})

	t.Run("StartLogin covers non-access_denied OAuth error, missing client_id, and empty access_token", func(t *testing.T) {
		store := newTestCredStore(t)
		hostIDPath := filepath.Join(t.TempDir(), "host.json")

		// Non-access_denied error
		pErr := NewSIWCAuthProvider(SIWCOptions{
			AuthBaseURL: "https://auth.example.test",
			HostIDPath:  hostIDPath,
			Store:       store,
		})
		flow1, err := pErr.StartLogin(context.Background(), auth.LoginOptions{})
		require.NoError(t, err)
		u1, _ := url.Parse(flow1.AuthURL)
		resp1 := doTestGET(t, fmt.Sprintf("%s?error=server_error&error_description=boom&state=%s", flow1.RedirectURI, url.QueryEscape(u1.Query().Get("state"))))
		_ = resp1.Body.Close()
		_, err = flow1.Wait(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "server_error")

		// Missing client_id in callback when none stored
		flow2, err := pErr.StartLogin(context.Background(), auth.LoginOptions{})
		require.NoError(t, err)
		u2, _ := url.Parse(flow2.AuthURL)
		resp2 := doTestGET(t, fmt.Sprintf("%s?code=c1&state=%s", flow2.RedirectURI, url.QueryEscape(u2.Query().Get("state"))))
		_ = resp2.Body.Close()
		_, err = flow2.Wait(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "client_id")

		// Token endpoint returns empty access_token
		srvEmptyTok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"","scope":"chatgpt.tokens.use.direct"}`)
		}))
		defer srvEmptyTok.Close()
		pEmptyTok := NewSIWCAuthProvider(SIWCOptions{
			AuthBaseURL: srvEmptyTok.URL,
			HostIDPath:  hostIDPath,
			Store:       store,
		})
		flow3, err := pEmptyTok.StartLogin(context.Background(), auth.LoginOptions{})
		require.NoError(t, err)
		u3, _ := url.Parse(flow3.AuthURL)
		resp3 := doTestGET(t, fmt.Sprintf("%s?code=c1&client_id=oaiapp_1&state=%s", flow3.RedirectURI, url.QueryEscape(u3.Query().Get("state"))))
		_ = resp3.Body.Close()
		_, err = flow3.Wait(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "access_token")
	})

	t.Run("validAccessToken, postSIWCTokenRequest 500, and 429 detail enrichSIWCAPIError", func(t *testing.T) {
		// Nil store
		_, _, err := NewSIWCClient(SIWCOptions{}).validAccessToken(context.Background(), false, "")
		require.Error(t, err)

		// Missing credentials
		store := newTestCredStore(t)
		c := NewSIWCClient(SIWCOptions{Store: store, Now: func() time.Time { return now }})
		_, _, err = c.validAccessToken(context.Background(), false, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")

		// Missing scope
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:    credentials.ProviderChatGPT,
			Kind:        credentials.KindOAuthPKCE,
			AccessToken: "tok",
		}))
		_, _, err = c.validAccessToken(context.Background(), false, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "chatgpt.tokens.use.direct")

		// Missing RefreshToken / ClientID when expired
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:    credentials.ProviderChatGPT,
			Kind:        credentials.KindOAuthPKCE,
			AccessToken: "tok",
			Scopes:      []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:   now.Add(-5 * time.Minute),
		}))
		_, _, err = c.validAccessToken(context.Background(), false, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot be refreshed")

		// 500 from token endpoint
		srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"upstream auth down","type":"server_error"}}`)
		}))
		defer srv500.Close()
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "tok",
			RefreshToken: "ref",
			ClientID:     "oaiapp_1",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:    now.Add(-5 * time.Minute),
		}))
		c500 := NewSIWCClient(SIWCOptions{
			AuthBaseURL: srv500.URL,
			Store:       store,
			Now:         func() time.Time { return now },
		})
		_, _, err = c500.validAccessToken(context.Background(), false, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "upstream auth down")

		// 429 detail payload sets Code so IsRetryable() == false
		enriched := enrichSIWCAPIError(parseAPIError(http.StatusTooManyRequests, http.Header{}, []byte(`{"detail":"subscription_sharing_usage_limit_exceeded: weekly quota"}`)))
		var apiErr *llmerr.APIError
		require.True(t, errors.As(enriched, &apiErr))
		assert.Equal(t, "subscription_sharing_usage_limit_exceeded", apiErr.Code)
		assert.False(t, apiErr.IsRetryable())

		// 429 with generic code and usage-limit message also becomes non-retryable.
		enrichedGeneric := enrichSIWCAPIError(&llmerr.APIError{
			Provider:   "OpenAI",
			StatusCode: http.StatusTooManyRequests,
			Message:    "subscription_sharing_usage_limit_exceeded: weekly limit",
			Code:       "rate_limit",
		})
		require.True(t, errors.As(enrichedGeneric, &apiErr))
		assert.Equal(t, "subscription_sharing_usage_limit_exceeded", apiErr.Code)
		assert.False(t, apiErr.IsRetryable())
	})

	t.Run("refresh omitting expires_in clears old expired deadline", func(t *testing.T) {
		store := newTestCredStore(t)
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "expired-tok",
			RefreshToken: "ref-1",
			ClientID:     "oaiapp_1",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:    now.Add(-10 * time.Minute),
		}))

		var refreshCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			refreshCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"new-no-expiry","refresh_token":"ref-2"}`)
		}))
		defer srv.Close()

		c := NewSIWCClient(SIWCOptions{
			AuthBaseURL: srv.URL,
			Store:       store,
			Now:         func() time.Time { return now },
		})
		tok1, _, err := c.validAccessToken(context.Background(), false, "")
		require.NoError(t, err)
		assert.Equal(t, "new-no-expiry", tok1)

		tok2, _, err := c.validAccessToken(context.Background(), false, "")
		require.NoError(t, err)
		assert.Equal(t, "new-no-expiry", tok2)
		assert.Equal(t, int32(1), refreshCalls.Load(), "unset expires_in must not trigger repeated refreshes")
	})

	t.Run("forced 401 refresh skips duplicate exchange when rejected token already replaced", func(t *testing.T) {
		store := newTestCredStore(t)
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "newer-token",
			RefreshToken: "ref-2",
			ClientID:     "oaiapp_1",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:    now.Add(1 * time.Hour),
		}))

		var refreshCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			refreshCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		c := NewSIWCClient(SIWCOptions{
			AuthBaseURL: srv.URL,
			Store:       store,
			Now:         func() time.Time { return now },
		})
		tok, _, err := c.validAccessToken(context.Background(), true, "old-401-token")
		require.NoError(t, err)
		assert.Equal(t, "newer-token", tok)
		assert.Equal(t, int32(0), refreshCalls.Load())
	})

	t.Run("pending rotated token retries store.Set without re-exchanging and discards on supersession", func(t *testing.T) {
		baseStore := newTestCredStore(t)
		fStore := &faultySetStore{inner: baseStore}
		require.NoError(t, baseStore.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "expired-tok",
			RefreshToken: "ref-1",
			ClientID:     "oaiapp_1",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:    now.Add(-5 * time.Minute),
		}))

		var refreshCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := refreshCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"rotated-access-%d","refresh_token":"rotated-ref-%d","expires_in":3600}`, n, n)
		}))
		defer srv.Close()

		c := NewSIWCClient(SIWCOptions{
			AuthBaseURL: srv.URL,
			Store:       fStore,
			Now:         func() time.Time { return now },
		})

		// First attempt fails store.Set after exchanging refresh token.
		fStore.failSet.Store(true)
		_, _, err := c.validAccessToken(context.Background(), false, "")
		require.Error(t, err)
		assert.Equal(t, int32(1), refreshCalls.Load())

		// Storage recovers -> pending Set succeeds and returns rotated token without another exchange.
		fStore.failSet.Store(false)
		tok, _, err := c.validAccessToken(context.Background(), false, "")
		require.NoError(t, err)
		assert.Equal(t, "rotated-access-1", tok)
		assert.Equal(t, int32(1), refreshCalls.Load())
		assert.Nil(t, c.refresh.pendingRefresh)
		assert.Empty(t, c.refresh.pendingFromGen)

		// Simulate another Set failure followed by a new login superseding the generation.
		require.NoError(t, baseStore.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "expired-gen2",
			RefreshToken: "ref-gen2",
			ClientID:     "oaiapp_1",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:    now.Add(-5 * time.Minute),
		}))
		fStore.failSet.Store(true)
		_, _, err = c.validAccessToken(context.Background(), false, "")
		require.Error(t, err)
		assert.Equal(t, int32(2), refreshCalls.Load())

		// New login lands in store while pending replacement was queued.
		fStore.failSet.Store(false)
		require.NoError(t, baseStore.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "brand-new-login-tok",
			RefreshToken: "brand-new-login-ref",
			ClientID:     "oaiapp_new",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:    now.Add(1 * time.Hour),
		}))
		tokNew, _, err := c.validAccessToken(context.Background(), false, "")
		require.NoError(t, err)
		assert.Equal(t, "brand-new-login-tok", tokNew)
		assert.Equal(t, int32(2), refreshCalls.Load())

		// Force refresh under lock so the pending-replacement discard branch runs directly.
		tokForced, _, err := c.validAccessToken(context.Background(), true, "expired-gen2")
		require.NoError(t, err)
		assert.Equal(t, "brand-new-login-tok", tokForced)
		assert.Equal(t, int32(2), refreshCalls.Load())
		assert.Nil(t, c.refresh.pendingRefresh)
		assert.Empty(t, c.refresh.pendingFromGen)
	})

	t.Run("expired pending replacement propagates reload Get failure without losing rotated token", func(t *testing.T) {
		curNow := now
		baseStore := newTestCredStore(t)
		fStore := &faultySetStore{inner: baseStore}
		require.NoError(t, baseStore.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "expired-tok",
			RefreshToken: "ref-1",
			ClientID:     "oaiapp_1",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:    curNow.Add(-5 * time.Minute),
		}))

		var refreshCalls atomic.Int32
		var seenRefreshTokens []string
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(body))
			n := refreshCalls.Add(1)
			mu.Lock()
			seenRefreshTokens = append(seenRefreshTokens, form.Get("refresh_token"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"rotated-access-%d","refresh_token":"rotated-ref-%d","expires_in":3600}`, n, n)
		}))
		defer srv.Close()

		c := NewSIWCClient(SIWCOptions{
			AuthBaseURL: srv.URL,
			Store:       fStore,
			Now:         func() time.Time { return curNow },
		})

		// First exchange fails store.Set and stores pending replacement.
		fStore.failSet.Store(true)
		_, _, err := c.validAccessToken(context.Background(), false, "")
		require.Error(t, err)
		assert.Equal(t, int32(1), refreshCalls.Load())

		// Advance clock past pending replacement's ExpiresAt, recover Set, and fail reload Get.
		curNow = curNow.Add(2 * time.Hour)
		fStore.failSet.Store(false)
		fStore.armGetFailAfterSet.Store(true)
		_, _, err = c.validAccessToken(context.Background(), false, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "reload ChatGPT credentials")
		assert.Equal(t, int32(1), refreshCalls.Load(), "must not exchange stale pre-reload WriteID snapshot")
		assert.Nil(t, c.refresh.pendingRefresh)
		assert.Empty(t, c.refresh.pendingFromGen)

		// Next call reads the saved replacement from storage and rotates from rotated-ref-1 cleanly.
		tok2, _, err := c.validAccessToken(context.Background(), false, "")
		require.NoError(t, err)
		assert.Equal(t, "rotated-access-2", tok2)
		assert.Equal(t, int32(2), refreshCalls.Load())
		mu.Lock()
		assert.Equal(t, []string{"ref-1", "rotated-ref-1"}, seenRefreshTokens)
		mu.Unlock()
	})

	t.Run("FallbackCleanupError on refresh or pending retry counts as committed save with Warn log", func(t *testing.T) {
		baseStore := newTestCredStore(t)
		fStore := &faultySetStore{inner: baseStore}
		require.NoError(t, baseStore.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "expired-tok",
			RefreshToken: "ref-1",
			ClientID:     "oaiapp_1",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:    now.Add(-5 * time.Minute),
		}))

		var refreshCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := refreshCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"rotated-access-%d","refresh_token":"rotated-ref-%d","expires_in":3600}`, n, n)
		}))
		defer srv.Close()

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		c := NewSIWCClient(SIWCOptions{
			AuthBaseURL: srv.URL,
			Store:       fStore,
			Logger:      logger,
			Now:         func() time.Time { return now },
		})

		// Fresh refresh: Set commits to store, then returns FallbackCleanupError.
		fStore.returnCleanupErr.Store(true)
		tok, _, err := c.validAccessToken(context.Background(), false, "")
		require.NoError(t, err)
		assert.Equal(t, "rotated-access-1", tok)
		assert.Equal(t, int32(1), refreshCalls.Load())
		assert.Nil(t, c.refresh.pendingRefresh)
		assert.Empty(t, c.refresh.pendingFromGen)
		assert.Contains(t, logBuf.String(), "level=WARN")
		got1, err := baseStore.Get(context.Background(), credentials.ProviderChatGPT)
		require.NoError(t, err)
		assert.Equal(t, "rotated-access-1", got1.AccessToken)
		assert.Equal(t, "rotated-ref-1", got1.RefreshToken)

		// Pending retry: first Set fails hard to populate pendingRefresh, then retry returns FallbackCleanupError.
		logBuf.Reset()
		require.NoError(t, baseStore.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "expired-tok-2",
			RefreshToken: "ref-2",
			ClientID:     "oaiapp_1",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:    now.Add(-5 * time.Minute),
		}))
		fStore.failSet.Store(true)
		_, _, err = c.validAccessToken(context.Background(), false, "")
		require.Error(t, err)
		assert.Equal(t, int32(2), refreshCalls.Load())
		require.NotNil(t, c.refresh.pendingRefresh)

		fStore.failSet.Store(false)
		fStore.returnCleanupErr.Store(true)
		tok2, _, err := c.validAccessToken(context.Background(), false, "")
		require.NoError(t, err)
		assert.Equal(t, "rotated-access-2", tok2)
		assert.Equal(t, int32(2), refreshCalls.Load())
		assert.Nil(t, c.refresh.pendingRefresh)
		assert.Empty(t, c.refresh.pendingFromGen)
		assert.Contains(t, logBuf.String(), "level=WARN")
		got2, err := baseStore.Get(context.Background(), credentials.ProviderChatGPT)
		require.NoError(t, err)
		assert.Equal(t, "rotated-access-2", got2.AccessToken)
		assert.Equal(t, "rotated-ref-2", got2.RefreshToken)

		// Pending retry where Set returns FallbackCleanupError AND reload Get fails:
		// falls back to the committed saved record without re-exchanging.
		logBuf.Reset()
		require.NoError(t, baseStore.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "expired-tok-3",
			RefreshToken: "ref-3",
			ClientID:     "oaiapp_1",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:    now.Add(-5 * time.Minute),
		}))
		fStore.failSet.Store(true)
		_, _, err = c.validAccessToken(context.Background(), false, "")
		require.Error(t, err)
		assert.Equal(t, int32(3), refreshCalls.Load())
		require.NotNil(t, c.refresh.pendingRefresh)

		fStore.failSet.Store(false)
		fStore.returnCleanupErr.Store(true)
		fStore.armGetFailAfterSet.Store(true)
		tok3, _, err := c.validAccessToken(context.Background(), false, "")
		require.NoError(t, err)
		assert.Equal(t, "rotated-access-3", tok3)
		assert.Equal(t, int32(3), refreshCalls.Load())
		assert.Equal(t, int32(1), fStore.getFailCount.Load(), "reload Get must have failed on retry")
		assert.False(t, fStore.armGetFailAfterSet.Load(), "armGetFailAfterSet must be consumed even when Set returns FallbackCleanupError")
		assert.False(t, fStore.failNextGet.Load(), "failNextGet must be consumed by the reload Get")
		assert.Nil(t, c.refresh.pendingRefresh)
		assert.Empty(t, c.refresh.pendingFromGen)
		assert.Contains(t, logBuf.String(), "level=WARN")
		got3, err := baseStore.Get(context.Background(), credentials.ProviderChatGPT)
		require.NoError(t, err)
		assert.Equal(t, "rotated-access-3", got3.AccessToken)
		assert.Equal(t, "rotated-ref-3", got3.RefreshToken)
	})

	t.Run("Pending retry FallbackCleanupError reload edge cases", func(t *testing.T) {
		for name, tc := range map[string]struct {
			advanceBeforeRetry time.Duration
			forceRefresh       bool
			rejectedToken      string
			getErr             error
			wantErrSubstr      string
		}{
			"ErrNotFound on reload returns sign-in-required error instead of reusing saved": {
				getErr:        credentials.ErrNotFound,
				wantErrSubstr: "not found",
			},
			"expired saved token with reload Get failure returns reload error without re-exchanging": {
				advanceBeforeRetry: 2 * time.Hour,
				wantErrSubstr:      "reload ChatGPT credentials after persisting refresh",
			},
			"forceRefresh matching saved token with reload Get failure returns reload error without re-exchanging": {
				forceRefresh:  true,
				rejectedToken: "rotated-access-1",
				wantErrSubstr: "reload ChatGPT credentials after persisting refresh",
			},
		} {
			t.Run(name, func(t *testing.T) {
				baseStore := newTestCredStore(t)
				fStore := &faultySetStore{inner: baseStore}
				curNow := now
				require.NoError(t, baseStore.Set(context.Background(), credentials.Record{
					Provider:     credentials.ProviderChatGPT,
					Kind:         credentials.KindOAuthPKCE,
					AccessToken:  "expired-tok",
					RefreshToken: "ref-1",
					ClientID:     "oaiapp_1",
					Scopes:       []string{"chatgpt.tokens.use.direct"},
					ExpiresAt:    curNow.Add(-5 * time.Minute),
				}))

				var refreshCalls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					n := refreshCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"access_token":"rotated-access-%d","refresh_token":"rotated-ref-%d","expires_in":3600}`, n, n)
				}))
				defer srv.Close()

				c := NewSIWCClient(SIWCOptions{
					AuthBaseURL: srv.URL,
					Store:       fStore,
					Now:         func() time.Time { return curNow },
				})

				fStore.failSet.Store(true)
				_, _, err := c.validAccessToken(context.Background(), false, "")
				require.Error(t, err)
				assert.Equal(t, int32(1), refreshCalls.Load())
				require.NotNil(t, c.refresh.pendingRefresh)

				curNow = curNow.Add(tc.advanceBeforeRetry)
				fStore.failSet.Store(false)
				fStore.returnCleanupErr.Store(true)
				fStore.armGetFailAfterSet.Store(true)
				if tc.getErr != nil {
					getErr := tc.getErr
					fStore.nextGetErr.Store(&getErr)
				}

				_, _, err = c.validAccessToken(context.Background(), tc.forceRefresh, tc.rejectedToken)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErrSubstr)
				assert.Equal(t, int32(1), fStore.getFailCount.Load(), "reload Get must have failed on retry")
				assert.Equal(t, int32(1), refreshCalls.Load(), "must not re-exchange refresh token using stale pre-Set baseGen")
				assert.Nil(t, c.refresh.pendingRefresh)
				assert.Empty(t, c.refresh.pendingFromGen)
			})
		}
	})

	t.Run("shared SIWCRefreshState serializes concurrent refresh and recovers failed save across clients", func(t *testing.T) {
		baseStore := newTestCredStore(t)
		fStore := &faultySetStore{inner: baseStore}
		require.NoError(t, baseStore.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "expired-shared",
			RefreshToken: "ref-shared-1",
			ClientID:     "oaiapp_1",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:    now.Add(-5 * time.Minute),
		}))

		var refreshCalls atomic.Int32
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := refreshCalls.Add(1)
			if n == 1 {
				entered <- struct{}{}
				<-release
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"shared-access-%d","refresh_token":"shared-ref-%d","expires_in":3600}`, n, n)
		}))
		defer srv.Close()

		shared := &SIWCRefreshState{}
		c1 := NewSIWCClient(SIWCOptions{AuthBaseURL: srv.URL, Store: fStore, RefreshState: shared, Now: func() time.Time { return now }})
		c2 := NewSIWCClient(SIWCOptions{AuthBaseURL: srv.URL, Store: fStore, RefreshState: shared, Now: func() time.Time { return now }})

		type res struct {
			tok string
			err error
		}
		ch1, ch2 := make(chan res, 1), make(chan res, 1)
		go func() {
			tok, _, err := c1.validAccessToken(context.Background(), false, "")
			ch1 <- res{tok, err}
		}()
		<-entered
		go func() {
			tok, _, err := c2.validAccessToken(context.Background(), false, "")
			ch2 <- res{tok, err}
		}()
		close(release)
		r1, r2 := <-ch1, <-ch2
		require.NoError(t, r1.err)
		require.NoError(t, r2.err)
		assert.Equal(t, "shared-access-1", r1.tok)
		assert.Equal(t, "shared-access-1", r2.tok)
		assert.Equal(t, int32(1), refreshCalls.Load(), "concurrent clients sharing SIWCRefreshState must refresh once")

		// Failed store.Set on c1 is recovered by a brand-new c3 sharing the same state without another exchange.
		require.NoError(t, baseStore.Set(context.Background(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "expired-shared-2",
			RefreshToken: "ref-shared-2",
			ClientID:     "oaiapp_1",
			Scopes:       []string{"chatgpt.tokens.use.direct"},
			ExpiresAt:    now.Add(-5 * time.Minute),
		}))
		fStore.failSet.Store(true)
		_, _, err := c1.validAccessToken(context.Background(), false, "")
		require.Error(t, err)
		assert.Equal(t, int32(2), refreshCalls.Load())

		fStore.failSet.Store(false)
		c3 := NewSIWCClient(SIWCOptions{AuthBaseURL: srv.URL, Store: fStore, RefreshState: shared, Now: func() time.Time { return now }})
		tok3, _, err := c3.validAccessToken(context.Background(), false, "")
		require.NoError(t, err)
		assert.Equal(t, "shared-access-2", tok3)
		assert.Equal(t, int32(2), refreshCalls.Load(), "new client must persist rotated token without re-exchanging")
	})
}

func TestSIWC_SuppliedHTTPClientRedirectSafety(t *testing.T) {
	t.Run("token exchange with supplied HTTPClient rejects cross-origin 307 and allows same-origin 307", func(t *testing.T) {
		var evilHits atomic.Int32
		evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			evilHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"access_token":"stolen","scope":"chatgpt.tokens.use.direct"}`)
		}))
		defer evilSrv.Close()

		crossSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, evilSrv.URL+siwcTokenPath, http.StatusTemporaryRedirect)
		}))
		defer crossSrv.Close()

		supplied := &http.Client{Timeout: 5 * time.Second}
		pCross := NewSIWCAuthProvider(SIWCOptions{
			AuthBaseURL: crossSrv.URL,
			HTTPClient:  supplied,
		})
		_, err := pCross.exchangeAuthorizationCode(context.Background(), "cid", "code", "verifier", "http://127.0.0.1:9999/auth/callback", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different origin")
		assert.Equal(t, int32(0), evilHits.Load(), "cross-origin redirect target must not be contacted")

		_, err = postSIWCTokenRequest(context.Background(), supplied, crossSrv.URL, url.Values{"grant_type": {"refresh_token"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different origin")
		assert.Equal(t, int32(0), evilHits.Load(), "postSIWCTokenRequest must block cross-origin redirect on supplied client")

		var redirected atomic.Bool
		sameSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == siwcTokenPath {
				redirected.Store(true)
				http.Redirect(w, r, "/oauth/token-v2", http.StatusTemporaryRedirect)
				return
			}
			assert.Equal(t, "/oauth/token-v2", r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"tok-ok","refresh_token":"ref-ok","expires_in":3600,"scope":"openid chatgpt.tokens.use.direct"}`)
		}))
		defer sameSrv.Close()

		pSame := NewSIWCAuthProvider(SIWCOptions{
			AuthBaseURL: sameSrv.URL,
			HTTPClient:  supplied,
		})
		rec, err := pSame.exchangeAuthorizationCode(context.Background(), "cid", "code", "verifier", "http://127.0.0.1:9999/auth/callback", "")
		require.NoError(t, err)
		assert.True(t, redirected.Load(), "expected same-origin redirect to occur")
		assert.Equal(t, "tok-ok", rec.AccessToken)
	})

	t.Run("Responses streaming with supplied StreamHTTPClient rejects cross-origin 307 and allows same-origin 307", func(t *testing.T) {
		var evilHits atomic.Int32
		evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			evilHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer evilSrv.Close()

		crossSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, evilSrv.URL+"/v1/responses", http.StatusTemporaryRedirect)
		}))
		defer crossSrv.Close()

		store := newTestCredStore(t)
		now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		require.NoError(t, store.Set(context.Background(), credentials.Record{
			Provider:    credentials.ProviderChatGPT,
			Kind:        credentials.KindOAuthPKCE,
			AccessToken: "siwc-secret-token",
			Scopes:      []string{siwcScopeDirect},
			Model:       "gpt-6-luna",
			ExpiresAt:   now.Add(1 * time.Hour),
		}))

		suppliedStream := &http.Client{Timeout: 5 * time.Second}
		cCross := NewSIWCClient(SIWCOptions{
			APIBaseURL:       crossSrv.URL + "/v1",
			Store:            store,
			StreamHTTPClient: suppliedStream,
			Now:              func() time.Time { return now },
		})
		_, err := cCross.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "gpt-6-luna",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different origin")
		assert.Equal(t, int32(0), evilHits.Load(), "cross-origin streaming redirect target must not be contacted")

		var redirected atomic.Bool
		sameSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/responses" {
				redirected.Store(true)
				http.Redirect(w, r, "/v2/responses", http.StatusTemporaryRedirect)
				return
			}
			assert.Equal(t, "/v2/responses", r.URL.Path)
			assert.Equal(t, "Bearer siwc-secret-token", r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\"}\n\n")
		}))
		defer sameSrv.Close()

		cSame := NewSIWCClient(SIWCOptions{
			APIBaseURL:       sameSrv.URL + "/v1",
			Store:            store,
			StreamHTTPClient: suppliedStream,
			Now:              func() time.Time { return now },
		})
		resp, err := cSame.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "gpt-6-luna",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.NoError(t, err)
		assert.True(t, redirected.Load(), "expected same-origin streaming redirect to occur")
		require.Len(t, resp.Choices, 1)
		assert.Equal(t, "ok", resp.Choices[0].Message.Content)
	})

	t.Run("FetchSIWCModels with supplied httpClient rejects cross-origin redirect and allows same-origin redirect", func(t *testing.T) {
		var evilHits atomic.Int32
		evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			evilHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-6-luna","visibility":"list"}]}`)
		}))
		defer evilSrv.Close()

		crossSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, evilSrv.URL+"/v1/models", http.StatusFound)
		}))
		defer crossSrv.Close()

		supplied := &http.Client{Timeout: 5 * time.Second}
		_, err := FetchSIWCModels(context.Background(), supplied, crossSrv.URL+"/v1", "siwc-secret-token")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different origin")
		assert.Equal(t, int32(0), evilHits.Load(), "cross-origin model fetch target must not be contacted")

		var redirected atomic.Bool
		sameSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				redirected.Store(true)
				http.Redirect(w, r, "/v2/models", http.StatusFound)
				return
			}
			assert.Equal(t, "/v2/models", r.URL.Path)
			assert.Equal(t, "Bearer siwc-secret-token", r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-6-luna","visibility":"list"}]}`)
		}))
		defer sameSrv.Close()

		models, err := FetchSIWCModels(context.Background(), supplied, sameSrv.URL+"/v1", "siwc-secret-token")
		require.NoError(t, err)
		assert.True(t, redirected.Load(), "expected same-origin model redirect to occur")
		require.Len(t, models, 1)
		assert.Equal(t, "gpt-6-luna", models[0].Slug)
	})
}

type faultySetStore struct {
	inner              credentials.Store
	failSet            atomic.Bool
	returnCleanupErr   atomic.Bool
	armGetFailAfterSet atomic.Bool
	failNextGet        atomic.Bool
	nextGetErr         atomic.Pointer[error]
	getFailCount       atomic.Int32
}

func (f *faultySetStore) Get(ctx context.Context, provider string) (*credentials.Record, error) {
	if f.failNextGet.Swap(false) {
		f.getFailCount.Add(1)
		if errPtr := f.nextGetErr.Swap(nil); errPtr != nil && *errPtr != nil {
			return nil, *errPtr
		}
		return nil, errors.New("simulated transient post-set reload failure")
	}
	return f.inner.Get(ctx, provider)
}

func (f *faultySetStore) GetWithInfo(ctx context.Context, provider string) (*credentials.Record, credentials.StoreInfo, error) {
	if f.failNextGet.Swap(false) {
		return nil, credentials.StoreInfo{}, errors.New("simulated transient store read failure")
	}
	return f.inner.GetWithInfo(ctx, provider)
}

func (f *faultySetStore) Set(ctx context.Context, rec credentials.Record) error {
	if f.failSet.Load() {
		return errors.New("simulated transient store write failure")
	}
	if err := f.inner.Set(ctx, rec); err != nil {
		return err
	}
	if f.armGetFailAfterSet.Swap(false) {
		f.failNextGet.Store(true)
	}
	if f.returnCleanupErr.Swap(false) {
		return &credentials.FallbackCleanupError{
			Provider: rec.Provider,
			Err:      errors.New("simulated fallback file cleanup error"),
		}
	}
	return nil
}

func (f *faultySetStore) Delete(ctx context.Context, provider string) error {
	return f.inner.Delete(ctx, provider)
}

func (f *faultySetStore) List(ctx context.Context) ([]credentials.RedactedStatus, error) {
	return f.inner.List(ctx)
}

func (f *faultySetStore) GetActive(ctx context.Context) (string, error) {
	return f.inner.GetActive(ctx)
}

func (f *faultySetStore) SetActiveRecord(ctx context.Context, rec credentials.Record) error {
	return f.inner.SetActiveRecord(ctx, rec)
}

func (f *faultySetStore) ActivateExisting(ctx context.Context, provider string, model *string) (credentials.Record, error) {
	return f.inner.ActivateExisting(ctx, provider, model)
}

func (f *faultySetStore) UpdateExisting(ctx context.Context, provider string, update func(current credentials.Record) (credentials.Record, error)) (credentials.Record, error) {
	if f.failSet.Load() {
		return credentials.Record{}, errors.New("simulated transient store write failure")
	}
	rec, err := f.inner.UpdateExisting(ctx, provider, update)
	if err != nil {
		return rec, err
	}
	if f.armGetFailAfterSet.Swap(false) {
		f.failNextGet.Store(true)
	}
	if f.returnCleanupErr.Swap(false) {
		return rec, &credentials.FallbackCleanupError{
			Provider: rec.Provider,
			Err:      errors.New("simulated fallback file cleanup error"),
		}
	}
	return rec, nil
}

func (f *faultySetStore) StatusSnapshot(ctx context.Context) (credentials.StoreInfo, []credentials.RedactedStatus, string, error) {
	return f.inner.StatusSnapshot(ctx)
}

func (f *faultySetStore) BackendName() string {
	return f.inner.BackendName()
}

func (f *faultySetStore) Info(ctx context.Context) credentials.StoreInfo {
	return f.inner.Info(ctx)
}

func (f *faultySetStore) ConfiguredFilePath() string {
	return f.inner.ConfiguredFilePath()
}

func TestSIWCAuthProvider_CallbackWaitExpiryClassification(t *testing.T) {
	newProvider := func(t *testing.T) *SIWCAuthProvider {
		t.Helper()
		return NewSIWCAuthProvider(SIWCOptions{
			AuthBaseURL: "https://auth.example.com",
			APIBaseURL:  "https://api.example.com/v1",
			HostIDPath:  filepath.Join(t.TempDir(), "host-id.json"),
			Store:       newTestCredStore(t),
		})
	}

	t.Run("listener timeout with live waitCtx wraps ErrFlowExpired", func(t *testing.T) {
		p := newProvider(t)
		flow, err := p.StartLogin(context.Background(), auth.LoginOptions{Timeout: 25 * time.Millisecond})
		require.NoError(t, err)
		defer flow.Cancel()

		_, err = flow.Wait(context.Background())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.ErrorIs(t, err, auth.ErrFlowExpired)
	})

	t.Run("canceled waitCtx does not wrap ErrFlowExpired", func(t *testing.T) {
		p := newProvider(t)
		flow, err := p.StartLogin(context.Background(), auth.LoginOptions{Timeout: 5 * time.Second})
		require.NoError(t, err)
		defer flow.Cancel()

		waitCtx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = flow.Wait(waitCtx)
		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, auth.ErrFlowExpired)
	})

	t.Run("expired waitCtx does not wrap ErrFlowExpired", func(t *testing.T) {
		p := newProvider(t)
		flow, err := p.StartLogin(context.Background(), auth.LoginOptions{Timeout: 5 * time.Second})
		require.NoError(t, err)
		defer flow.Cancel()

		waitCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		_, err = flow.Wait(waitCtx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.NotErrorIs(t, err, auth.ErrFlowExpired)
	})
}

func TestSIWCClient_ConcurrentActivateExistingDuringRefreshPreservesRotatedTokensAndModel(t *testing.T) {
	testenv.Isolate(t)
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	store := newTestCredStore(t)
	require.NoError(t, store.SetActiveRecord(t.Context(), credentials.Record{
		Provider:     credentials.ProviderChatGPT,
		Kind:         credentials.KindOAuthPKCE,
		AccessToken:  "access-expired",
		RefreshToken: "refresh-single-use-1",
		ClientID:     "client-1",
		Scopes:       []string{siwcScopeDirect, "offline_access"},
		Model:        "gpt-5-mini",
		ExpiresAt:    now.Add(-time.Minute),
	}))

	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseRefresh) }) }
	defer release()

	authStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != siwcTokenPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		close(refreshStarted)
		<-releaseRefresh
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"access-rotated-2","refresh_token":"refresh-single-use-2","expires_in":3600,"scope":"` + siwcScopeDirect + ` offline_access"}`))
	}))
	t.Cleanup(authStub.Close)

	client := NewSIWCClient(SIWCOptions{
		AuthBaseURL: authStub.URL,
		Store:       store,
		HTTPClient:  authStub.Client(),
		Now:         func() time.Time { return now },
	})

	type tokResult struct {
		tok   string
		model string
		err   error
	}
	resCh := make(chan tokResult, 1)
	go func() {
		tok, model, err := client.validAccessToken(t.Context(), false, "")
		resCh <- tokResult{tok: tok, model: model, err: err}
	}()

	<-refreshStarted
	// While the OAuth refresh HTTP request is in flight, update ChatGPT's model
	// twice (B then C) via ActivateExisting; atomic UpdateExisting must preserve
	// the latest model C together with the rotated tokens.
	modelB := "gpt-5-codex"
	_, err := store.ActivateExisting(t.Context(), credentials.ProviderChatGPT, &modelB)
	require.NoError(t, err)
	modelC := "gpt-5-pro"
	_, err = store.ActivateExisting(t.Context(), credentials.ProviderChatGPT, &modelC)
	require.NoError(t, err)
	release()

	res := <-resCh
	require.NoError(t, res.err)
	assert.Equal(t, "access-rotated-2", res.tok)
	assert.Equal(t, "gpt-5-pro", res.model)

	stored, err := store.Get(t.Context(), credentials.ProviderChatGPT)
	require.NoError(t, err)
	assert.Equal(t, "access-rotated-2", stored.AccessToken)
	assert.Equal(t, "refresh-single-use-2", stored.RefreshToken)
	assert.Equal(t, "gpt-5-pro", stored.Model)

	// Verify pendingRefresh retry preserves a metadata-only Model edit, clears on
	// real re-login (token-identity change) without overwriting newer tokens, and
	// clears on logout without restoring a deleted session.
	t.Run("pendingRefresh retry preserves metadata-only model update and drops on real re-login or logout", func(t *testing.T) {
		baseStore := newTestCredStore(t)
		require.NoError(t, baseStore.SetActiveRecord(t.Context(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "access-old",
			RefreshToken: "refresh-1",
			ClientID:     "client-1",
			Scopes:       []string{siwcScopeDirect, "offline_access"},
			Model:        "gpt-5-mini",
			ExpiresAt:    now.Add(-time.Minute),
		}))

		faulty := &faultySetStore{inner: baseStore}
		faulty.failSet.Store(true)

		var tokenHits atomic.Int32
		stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hit := tokenHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"access-pending-%d","refresh_token":"refresh-%d","expires_in":3600,"scope":"%s offline_access"}`, hit+1, hit+1, siwcScopeDirect)
		}))
		t.Cleanup(stub.Close)

		c := NewSIWCClient(SIWCOptions{
			AuthBaseURL: stub.URL,
			Store:       faulty,
			HTTPClient:  stub.Client(),
			Now:         func() time.Time { return now },
		})

		// 1) First attempt exchanges token, fails UpdateExisting, and queues pendingRefresh + pendingOrigin.
		_, _, err := c.validAccessToken(t.Context(), false, "")
		require.Error(t, err)
		assert.Equal(t, int32(1), tokenHits.Load())
		require.NotNil(t, c.refresh.pendingRefresh)
		require.NotNil(t, c.refresh.pendingOrigin)

		// While pendingRefresh is queued, ActivateExisting updates Model twice (B then C).
		modelB := "gpt-5-nano"
		_, err = baseStore.ActivateExisting(t.Context(), credentials.ProviderChatGPT, &modelB)
		require.NoError(t, err)
		modelC := "gpt-5-turbo"
		_, err = baseStore.ActivateExisting(t.Context(), credentials.ProviderChatGPT, &modelC)
		require.NoError(t, err)

		// Retry persists pendingRefresh without re-calling /oauth/token and preserves modelC.
		faulty.failSet.Store(false)
		tok, model, err := c.validAccessToken(t.Context(), false, "")
		require.NoError(t, err)
		assert.Equal(t, int32(1), tokenHits.Load(), "pendingRefresh retry must not re-exchange consumed refresh token")
		assert.Equal(t, "access-pending-2", tok)
		assert.Equal(t, "gpt-5-turbo", model)
		assert.Nil(t, c.refresh.pendingRefresh)
		assert.Nil(t, c.refresh.pendingOrigin)
		assert.Empty(t, c.refresh.pendingFromGen)

		rec, err := baseStore.Get(t.Context(), credentials.ProviderChatGPT)
		require.NoError(t, err)
		assert.Equal(t, "access-pending-2", rec.AccessToken)
		assert.Equal(t, "refresh-2", rec.RefreshToken)
		assert.Equal(t, "gpt-5-turbo", rec.Model)

		// 2) Queue another pendingRefresh, then overwrite store with a real re-login (different tokens).
		require.NoError(t, baseStore.SetActiveRecord(t.Context(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "access-session-a",
			RefreshToken: "refresh-session-a",
			ClientID:     "client-1",
			Scopes:       []string{siwcScopeDirect, "offline_access"},
			Model:        "gpt-5-mini",
			ExpiresAt:    now.Add(-time.Minute),
		}))
		faulty.failSet.Store(true)
		_, _, err = c.validAccessToken(t.Context(), false, "")
		require.Error(t, err)
		assert.Equal(t, int32(2), tokenHits.Load())
		require.NotNil(t, c.refresh.pendingRefresh)
		require.NotNil(t, c.refresh.pendingOrigin)

		// Real re-login writes fresh tokens into the store before retry.
		require.NoError(t, baseStore.SetActiveRecord(t.Context(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "access-relogin-fresh",
			RefreshToken: "refresh-relogin-fresh",
			ClientID:     "client-relogin",
			Scopes:       []string{siwcScopeDirect, "offline_access"},
			Model:        "gpt-5-pro",
			ExpiresAt:    now.Add(2 * time.Hour),
		}))

		// Force refresh path under lock so the pending-retry branch runs directly against the re-logged-in record.
		faulty.failSet.Store(false)
		tok, model, err = c.validAccessToken(t.Context(), true, "access-session-a")
		require.NoError(t, err)
		assert.Equal(t, "access-relogin-fresh", tok, "retry must return newer re-login token instead of overwriting it")
		assert.Equal(t, "gpt-5-pro", model)
		assert.Equal(t, int32(2), tokenHits.Load())
		assert.Nil(t, c.refresh.pendingRefresh, "token-identity change must clear pendingRefresh")
		assert.Nil(t, c.refresh.pendingOrigin, "token-identity change must clear pendingOrigin")
		assert.Empty(t, c.refresh.pendingFromGen, "token-identity change must clear pendingFromGen")

		storedAfterRelogin, err := baseStore.Get(t.Context(), credentials.ProviderChatGPT)
		require.NoError(t, err)
		assert.Equal(t, "access-relogin-fresh", storedAfterRelogin.AccessToken)
		assert.Equal(t, "refresh-relogin-fresh", storedAfterRelogin.RefreshToken)
		assert.Equal(t, "client-relogin", storedAfterRelogin.ClientID)
		assert.Equal(t, "gpt-5-pro", storedAfterRelogin.Model)

		// 3) Queue a pendingRefresh, then delete credentials (logout) before retry: must clear pending and not resurrect.
		require.NoError(t, baseStore.SetActiveRecord(t.Context(), credentials.Record{
			Provider:     credentials.ProviderChatGPT,
			Kind:         credentials.KindOAuthPKCE,
			AccessToken:  "access-session-b",
			RefreshToken: "refresh-session-b",
			ClientID:     "client-1",
			Scopes:       []string{siwcScopeDirect, "offline_access"},
			Model:        "gpt-5-mini",
			ExpiresAt:    now.Add(-time.Minute),
		}))
		faulty.failSet.Store(true)
		_, _, err = c.validAccessToken(t.Context(), false, "")
		require.Error(t, err)
		require.NotNil(t, c.refresh.pendingRefresh)

		require.NoError(t, baseStore.Delete(t.Context(), credentials.ProviderChatGPT))
		faulty.failSet.Store(false)
		_, _, err = c.validAccessToken(t.Context(), false, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
		_, getErr := baseStore.Get(t.Context(), credentials.ProviderChatGPT)
		assert.ErrorIs(t, getErr, credentials.ErrNotFound, "logout must not be undone by pendingRefresh")
	})
}
