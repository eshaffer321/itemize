package openai

import (
	"context"
	"errors"
	"fmt"
	"io"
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
			require.NoError(t, err)
			form, err := url.ParseQuery(string(body))
			require.NoError(t, err)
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
	cbResp, err := http.Get(cbURL) //nolint:noctx
	require.NoError(t, err)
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

		cbResp, err := http.Get(fmt.Sprintf("%s?error=access_denied&error_description=User+declined&state=%s", flow.RedirectURI, url.QueryEscape(u.Query().Get("state")))) //nolint:noctx
		require.NoError(t, err)
		_ = cbResp.Body.Close()

		_, err = flow.Wait(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "access_denied")
		assert.Contains(t, err.Error(), "openrouter")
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

		cbResp, err := http.Get(fmt.Sprintf("%s?code=c1&client_id=oaiapp_1&state=%s", flow.RedirectURI, url.QueryEscape(u.Query().Get("state")))) //nolint:noctx
		require.NoError(t, err)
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
		assert.Contains(t, err.Error(), "openrouter")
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
