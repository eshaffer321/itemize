package openrouter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClient_DefaultsOfflineAndEndpoint(t *testing.T) {
	t.Run("default client targets https://openrouter.ai/api/v1", func(t *testing.T) {
		c := NewClientWithOptions("sk-or-v1-secret", ClientOptions{})
		assert.Equal(t, DefaultBaseURL, c.BaseURL())
		assert.True(t, c.IsDefaultEndpoint())
		assert.Equal(t, "", c.Endpoint())

		detail, err := c.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "key configured (offline)", detail)
	})

	t.Run("empty key fails offline without leaking secret", func(t *testing.T) {
		c := NewClientWithOptions("   ", ClientOptions{})
		_, err := c.CheckOffline()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "itemize auth login openrouter")
		assert.Contains(t, err.Error(), "OPENROUTER_API_KEY")
	})

	t.Run("nil client is safe across helpers", func(t *testing.T) {
		var c *Client
		assert.Equal(t, "", c.BaseURL())
		assert.False(t, c.IsDefaultEndpoint())
		assert.Equal(t, "", c.Endpoint())
		assert.Equal(t, "", c.OnlineDetail())
		assert.Nil(t, c.OnlineWarnings())
		_, err := c.CheckOffline()
		require.Error(t, err)
		_, err = c.CheckKey(context.Background())
		require.Error(t, err)
		_, err = c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{})
		require.Error(t, err)
	})

	t.Run("custom endpoint scrubs userinfo, query, and fragment", func(t *testing.T) {
		c := NewClientWithOptions("sk-or-v1-test", ClientOptions{
			BaseURL: "https://user:secret@proxy.example.com/api/v1/?token=abc#frag",
		})
		assert.False(t, c.IsDefaultEndpoint())
		assert.Equal(t, "https://proxy.example.com/api/v1", c.Endpoint())

		bad := NewClientWithOptions("sk-or-v1-test", ClientOptions{
			BaseURL: "http://user:secret@host:notaport/api/v1",
		})
		assert.Equal(t, "<invalid endpoint>", bad.Endpoint())
	})

	t.Run("rejects non-loopback plain HTTP", func(t *testing.T) {
		c := NewClientWithOptions("sk-or-v1-secret", ClientOptions{
			BaseURL: "http://remote.example.com/api/v1",
		})
		err := c.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unencrypted http://")
		assert.NotContains(t, err.Error(), "sk-or-v1-secret")
	})
}

func TestIsFreeModel(t *testing.T) {
	assert.True(t, IsFreeModel(""))
	assert.True(t, IsFreeModel("openrouter/free"))
	assert.True(t, IsFreeModel("  OpenRouter/Free "))
	assert.True(t, IsFreeModel("meta-llama/llama-3.3-70b-instruct:free"))
	assert.False(t, IsFreeModel("anthropic/claude-haiku-4.5"))
	assert.False(t, IsFreeModel("openai/gpt-5-mini"))
}

func TestClient_AttributionHeadersAndChatCompletion(t *testing.T) {
	var (
		mu          sync.Mutex
		seenHeaders http.Header
		seenBody    map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenHeaders = r.Header.Clone()
		_ = json.NewDecoder(r.Body).Decode(&seenBody)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"{\"category\":\"Groceries\"}"}}]}`)
	}))
	defer srv.Close()

	c := NewClientWithOptions("sk-or-v1-chat-secret", ClientOptions{
		BaseURL: srv.URL + "/api/v1",
	})
	resp, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
		Messages: []categorizer.Message{{Role: "user", Content: "milk"}},
	})
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, "Bearer sk-or-v1-chat-secret", seenHeaders.Get("Authorization"))
	assert.Equal(t, AppReferer, seenHeaders.Get("HTTP-Referer"))
	assert.Equal(t, AppTitle, seenHeaders.Get("X-OpenRouter-Title"))
	assert.Equal(t, AppTitle, seenHeaders.Get("X-Title"))
	assert.Equal(t, DefaultModel, seenBody["model"])
}

func TestClient_HealthCheckAndDiagnostics(t *testing.T) {
	t.Run("free tier GET /key populates daily quota detail and warns on paid model", func(t *testing.T) {
		var (
			mu          sync.Mutex
			seenMethod  string
			seenPath    string
			seenHeaders http.Header
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seenMethod = r.Method
			seenPath = r.URL.Path
			seenHeaders = r.Header.Clone()
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"data": {
					"label": "sk-or-v1-xxx...yyy",
					"is_free_tier": true,
					"limit": null,
					"limit_remaining": null,
					"usage": 0,
					"free_model_daily_requests": {"limit": 50, "remaining": 47, "used": 3}
				}
			}`)
		}))
		defer srv.Close()

		var logBuf strings.Builder
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

		freeClient := NewClientWithOptions("sk-or-v1-free-secret", ClientOptions{
			BaseURL: srv.URL + "/api/v1",
			Model:   DefaultModel,
			Logger:  logger,
		})
		require.NoError(t, freeClient.HealthCheck(context.Background()))

		mu.Lock()
		assert.Equal(t, http.MethodGet, seenMethod)
		assert.Equal(t, "/api/v1/key", seenPath)
		assert.Equal(t, "Bearer sk-or-v1-free-secret", seenHeaders.Get("Authorization"))
		assert.Equal(t, AppReferer, seenHeaders.Get("HTTP-Referer"))
		assert.Equal(t, AppTitle, seenHeaders.Get("X-OpenRouter-Title"))
		assert.Equal(t, AppTitle, seenHeaders.Get("X-Title"))
		mu.Unlock()

		assert.Contains(t, freeClient.OnlineDetail(), "47/50 free reqs left today")
		assert.Contains(t, freeClient.OnlineDetail(), "paid models require credits")
		assert.Empty(t, freeClient.OnlineWarnings())
		assert.NotContains(t, logBuf.String(), "sk-or-v1-free-secret")

		paidClient := NewClientWithOptions("sk-or-v1-free-secret", ClientOptions{
			BaseURL: srv.URL + "/api/v1",
			Model:   "anthropic/claude-haiku-4.5",
		})
		require.NoError(t, paidClient.HealthCheck(context.Background()))
		warnings := paidClient.OnlineWarnings()
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "anthropic/claude-haiku-4.5")
		assert.Contains(t, warnings[0], "free tier")
		assert.Contains(t, warnings[0], DefaultModel)
	})

	t.Run("credited account reports remaining limit and warns when zero", func(t *testing.T) {
		var (
			remMu     sync.Mutex
			remaining = 12.5
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			remMu.Lock()
			cur := remaining
			remMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"is_free_tier":    false,
					"limit":           25.0,
					"limit_remaining": cur,
				},
			})
		}))
		defer srv.Close()

		c := NewClientWithOptions("sk-or-v1-paid", ClientOptions{
			BaseURL: srv.URL + "/api/v1",
			Model:   "anthropic/claude-haiku-4.5",
		})
		require.NoError(t, c.HealthCheck(context.Background()))
		assert.Equal(t, "key valid ($12.50 key limit remaining)", c.OnlineDetail())
		assert.Empty(t, c.OnlineWarnings())

		remMu.Lock()
		remaining = 0
		remMu.Unlock()
		require.NoError(t, c.HealthCheck(context.Background()))
		warnings := c.OnlineWarnings()
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "$0.00")
	})

	t.Run("401 unauthorized and invalid payloads fail cleanly", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/unauth/key":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"code":401,"message":"No auth credentials found"}}`)
			case "/missingdata/key":
				_, _ = io.WriteString(w, `{}`)
			case "/badjson/key":
				_, _ = io.WriteString(w, `{not-json`)
			}
		}))
		defer srv.Close()

		cUnauth := NewClientWithOptions("sk-or-v1-bad", ClientOptions{BaseURL: srv.URL + "/unauth"})
		err := cUnauth.HealthCheck(context.Background())
		require.Error(t, err)
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, "OpenRouter", apiErr.Provider)
		assert.Equal(t, http.StatusUnauthorized, apiErr.StatusCode)
		assert.Contains(t, apiErr.Message, "itemize auth login openrouter")
		assert.False(t, apiErr.IsRetryable())

		cMissing := NewClientWithOptions("sk-or-v1-bad", ClientOptions{BaseURL: srv.URL + "/missingdata"})
		err = cMissing.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "omitted data object")

		cBadJSON := NewClientWithOptions("sk-or-v1-bad", ClientOptions{BaseURL: srv.URL + "/badjson"})
		err = cBadJSON.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parse OpenRouter key response")
	})
}

func TestClient_ChatErrorTranslation(t *testing.T) {
	t.Run("402 Payment Required gives paid-credits vs openrouter/free guidance and is non-retryable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, `{"error":{"code":402,"message":"Insufficient credits. This account never purchased credits."}}`)
		}))
		defer srv.Close()

		c := NewClientWithOptions("sk-or-v1-secret", ClientOptions{
			BaseURL: srv.URL + "/api/v1",
			Model:   "anthropic/claude-haiku-4.5",
		})
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "anthropic/claude-haiku-4.5",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, "OpenRouter", apiErr.Provider)
		assert.Equal(t, http.StatusPaymentRequired, apiErr.StatusCode)
		assert.False(t, apiErr.IsRetryable())
		assert.Contains(t, apiErr.Message, "OpenRouter credits")
		assert.Contains(t, apiErr.Message, DefaultModel)
		assert.NotContains(t, err.Error(), "sk-or-v1-secret")
	})

	t.Run("429 free-models-per-min stays retryable with free-tier rate limit context", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":429,"message":"Rate limit exceeded: free-models-per-min"}}`)
		}))
		defer srv.Close()

		c := NewClientWithOptions("sk-or-v1-secret", ClientOptions{BaseURL: srv.URL + "/api/v1"})
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    DefaultModel,
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, "OpenRouter", apiErr.Provider)
		assert.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
		assert.True(t, apiErr.IsRetryable())
		assert.Contains(t, apiErr.Message, "20 RPM / 50 RPD")
	})

	t.Run("429 daily free cap marks Code=daily_limit_exceeded so retries stop", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":429,"message":"Rate limit exceeded: free-models-per-day. Add 10 credits to unlock 1000 free model requests per day"}}`)
		}))
		defer srv.Close()

		c := NewClientWithOptions("sk-or-v1-secret", ClientOptions{BaseURL: srv.URL + "/api/v1"})
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    DefaultModel,
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, "daily_limit_exceeded", apiErr.Code)
		assert.False(t, apiErr.IsRetryable())
		assert.Contains(t, apiErr.Message, "50 RPD")
		assert.Contains(t, apiErr.Message, "1,000 RPD")
	})

	t.Run("401 chat error suggests auth login openrouter", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"code":401,"message":"Invalid API key"}}`)
		}))
		defer srv.Close()

		c := NewClientWithOptions("sk-or-v1-secret", ClientOptions{BaseURL: srv.URL + "/api/v1"})
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    DefaultModel,
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "itemize auth login openrouter")
		assert.NotContains(t, err.Error(), "sk-or-v1-secret")
	})

	t.Run("402 and 429 fallback messages when upstream omits details", func(t *testing.T) {
		err402 := translateChatError(&llmerr.APIError{Provider: "OpenAI", StatusCode: http.StatusPaymentRequired}, "")
		assert.Contains(t, err402.Error(), "OpenRouter credits required")
		assert.Contains(t, err402.Error(), "configured model")

		err429Daily := translateChatError(&llmerr.APIError{Provider: "OpenAI", StatusCode: http.StatusTooManyRequests, Code: "daily_limit_exceeded"}, DefaultModel)
		assert.Contains(t, err429Daily.Error(), "50 RPD")

		err429Min := translateChatError(&llmerr.APIError{Provider: "OpenAI", StatusCode: http.StatusTooManyRequests, Message: "Rate limit exceeded: free-models-per-min"}, DefaultModel)
		assert.Contains(t, err429Min.Error(), "20 RPM / 50 RPD")

		err429Upstream := translateChatError(&llmerr.APIError{Provider: "OpenAI", StatusCode: http.StatusTooManyRequests, Message: "Provider returned error: upstream capacity"}, DefaultModel)
		assert.Equal(t, "OpenRouter API error (status 429): Provider returned error: upstream capacity", err429Upstream.Error())

		err402InFlight := translateChatError(&llmerr.APIError{
			Provider:   "OpenAI",
			StatusCode: http.StatusPaymentRequired,
			Message:    "In-flight budget exhausted",
			Reason:     "in_flight_budget_exhausted",
			RetryAfter: 5 * time.Second,
		}, "anthropic/claude-haiku-4.5")
		assert.Contains(t, err402InFlight.Error(), "in-flight budget limit reached")
		assert.Contains(t, err402InFlight.Error(), "wait 5s (Retry-After) and retry")
		assert.NotContains(t, err402InFlight.Error(), creditsURL)
		var inFlightAPI *llmerr.APIError
		require.True(t, errors.As(err402InFlight, &inFlightAPI))
		assert.True(t, inFlightAPI.IsRetryable())

		err402InFlightNoMsg := translateChatError(&llmerr.APIError{
			Provider:   "OpenAI",
			StatusCode: http.StatusPaymentRequired,
			Reason:     "in_flight_budget_exhausted",
		}, "anthropic/claude-haiku-4.5")
		assert.Contains(t, err402InFlightNoMsg.Error(), "wait for Retry-After and retry")

		err402KeyLimit := translateChatError(&llmerr.APIError{
			Provider:   "OpenAI",
			StatusCode: http.StatusPaymentRequired,
			Code:       "openrouter_key_limit",
			Message:    "Key spending limit exceeded",
		}, "anthropic/claude-haiku-4.5")
		assert.Contains(t, err402KeyLimit.Error(), "raise the API key spending cap")
		assert.NotContains(t, err402KeyLimit.Error(), creditsURL)

		err401 := translateChatError(&llmerr.APIError{Provider: "OpenAI", StatusCode: http.StatusUnauthorized}, DefaultModel)
		assert.Contains(t, err401.Error(), "invalid or revoked API key")

		nonAPIErr := errors.New("plain error")
		assert.Equal(t, nonAPIErr, translateChatError(nonAPIErr, DefaultModel))
		assert.Equal(t, nonAPIErr, translateKeyCheckError(nonAPIErr))
	})
}

func TestClient_RedirectSafetyAndDiagnosticsEdges(t *testing.T) {
	t.Run("client enforces redirect safety and preserves caller CheckRedirect", func(t *testing.T) {
		c := NewClientWithOptions("sk-or-v1-test", ClientOptions{})
		hc := c.httpClient
		require.NotNil(t, hc.CheckRedirect)

		reqURL, _ := url.Parse("https://openrouter.ai/api/v1/key")
		sameTarget, _ := url.Parse("https://openrouter.ai:443/api/v1/key2")
		otherTarget, _ := url.Parse("https://evil.example.com/api/v1/key")
		httpTarget, _ := url.Parse("http://openrouter.ai/api/v1/key")

		via := []*http.Request{{URL: reqURL, Header: http.Header{"Authorization": []string{"Bearer sk"}}}}

		nextSame := &http.Request{URL: sameTarget, Header: http.Header{"Referer": []string{"https://secret.example/foo?k=1"}}}
		require.NoError(t, hc.CheckRedirect(nextSame, via))
		assert.Empty(t, nextSame.Header.Get("Referer"))

		nextOther := &http.Request{URL: otherTarget, Header: http.Header{}}
		err := hc.CheckRedirect(nextOther, via)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different origin")

		nextDowngrade := &http.Request{URL: httpTarget, Header: http.Header{}}
		err = hc.CheckRedirect(nextDowngrade, via)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "https to non-https")

		tooMany := make([]*http.Request, 10)
		err = hc.CheckRedirect(&http.Request{URL: sameTarget, Header: http.Header{}}, tooMany)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "10 redirects")

		// Supplied HTTPClient preserves caller policy and still enforces OpenRouter redirect safety.
		callerErr := errors.New("caller stricter check")
		supplied := &http.Client{
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return callerErr
			},
		}
		wrappedClient := NewClientWithOptions("sk-or-v1-test", ClientOptions{HTTPClient: supplied})
		assert.ErrorIs(t, wrappedClient.httpClient.CheckRedirect(nextSame, via), callerErr)
		err = wrappedClient.httpClient.CheckRedirect(nextOther, via)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different origin")
	})

	t.Run("CreateChatCompletion rejects non-loopback plain HTTP and preserves encoded slashes", func(t *testing.T) {
		c := NewClientWithOptions("sk-or-v1-secret", ClientOptions{
			BaseURL: "http://remote.example.com/api/v1",
		})
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unencrypted http://")
		assert.NotContains(t, err.Error(), "sk-or-v1-secret")

		u, err := openRouterEndpointURL("https://proxy.example.com/tenant%2Fblue/api/v1/", "/key")
		require.NoError(t, err)
		assert.Equal(t, "https://proxy.example.com/tenant%2Fblue/api/v1/key", u)
	})

	t.Run("ClientOptions.HTTPClient applies to both HealthCheck and CreateChatCompletion", func(t *testing.T) {
		var (
			mu    sync.Mutex
			paths []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v1/key" {
				_, _ = io.WriteString(w, `{"data":{"is_free_tier":true}}`)
				return
			}
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
		}))
		defer srv.Close()

		var rtCalls atomicBool
		customClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rtCalls.set(true)
				return http.DefaultTransport.RoundTrip(req)
			}),
		}

		c := NewClientWithOptions("sk-or-v1-test", ClientOptions{
			BaseURL:    srv.URL + "/api/v1",
			HTTPClient: customClient,
		})
		require.NoError(t, c.HealthCheck(context.Background()))
		assert.True(t, rtCalls.get())

		rtCalls.set(false)
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.NoError(t, err)
		assert.True(t, rtCalls.get(), "custom HTTPClient transport must also be used for CreateChatCompletion")

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, []string{"/api/v1/key", "/api/v1/chat/completions"}, paths)
	})

	t.Run("OnlineDetail covers free-without-counter and credits-without-limit", func(t *testing.T) {
		c := NewClientWithOptions("sk-or-v1-test", ClientOptions{})
		assert.Equal(t, "", c.OnlineDetail())
		assert.Nil(t, c.OnlineWarnings())

		c.mu.Lock()
		c.lastKeyInfo = &KeyInfo{IsFreeTier: true}
		c.mu.Unlock()
		assert.Equal(t, "free tier (20 RPM / 50 RPD on openrouter/free; paid models require credits)", c.OnlineDetail())

		c.mu.Lock()
		c.lastKeyInfo = &KeyInfo{IsFreeTier: false}
		c.mu.Unlock()
		assert.Equal(t, "key valid (purchased-credit account)", c.OnlineDetail())

		lim := 10.0
		c.mu.Lock()
		c.lastKeyInfo = &KeyInfo{
			IsFreeTier:             false,
			LimitRemaining:         &lim,
			FreeModelDailyRequests: &FreeModelDailyRequests{Limit: 50, Remaining: 38, Used: 12},
		}
		c.mu.Unlock()
		assert.Equal(t, "key valid ($10.00 key limit remaining; 38/50 free reqs left today)", c.OnlineDetail())

		// Paid model omits free-model daily counter even if returned by /key.
		paidC := NewClientWithOptions("sk-or-v1-test", ClientOptions{Model: "anthropic/claude-haiku-4.5"})
		paidC.mu.Lock()
		paidC.lastKeyInfo = &KeyInfo{
			IsFreeTier:             false,
			LimitRemaining:         &lim,
			FreeModelDailyRequests: &FreeModelDailyRequests{Limit: 50, Remaining: 38, Used: 12},
		}
		paidC.mu.Unlock()
		assert.Equal(t, "key valid ($10.00 key limit remaining)", paidC.OnlineDetail())
	})

	t.Run("CheckKey sanitizes query strings and invalid redirect locations in transport errors", func(t *testing.T) {
		closedSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		closedURL := closedSrv.URL
		closedSrv.Close()

		c := NewClientWithOptions("sk-or-v1-test", ClientOptions{BaseURL: closedURL + "/api/v1?token=secret"})
		_, err := c.CheckKey(context.Background())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "secret")
		assert.Contains(t, err.Error(), "/api/v1/key")

		badLocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "/%zz?code=secret")
			w.WriteHeader(http.StatusFound)
		}))
		defer badLocSrv.Close()

		cLoc := NewClientWithOptions("sk-or-v1-test", ClientOptions{BaseURL: badLocSrv.URL + "/api/v1"})
		_, err = cLoc.CheckKey(context.Background())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "secret")
		assert.Contains(t, err.Error(), "invalid redirect Location header")
	})

	t.Run("parseOpenRouterAPIError handles top-level message and string codes", func(t *testing.T) {
		err := parseOpenRouterAPIError(http.StatusBadRequest, http.Header{}, []byte(`{"message":"top-level message"}`))
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, "top-level message", apiErr.Message)

		err2 := parseOpenRouterAPIError(http.StatusBadRequest, http.Header{}, []byte(`{"error":{"message":"bad","code":"bad_code"}}`))
		require.True(t, errors.As(err2, &apiErr))
		assert.Equal(t, "bad_code", apiErr.Code)

		err3 := parseOpenRouterAPIError(http.StatusUnauthorized, http.Header{}, []byte(`plain error`))
		translated := translateKeyCheckError(err3)
		assert.Contains(t, translated.Error(), "plain error")
		assert.Contains(t, translated.Error(), "itemize auth login openrouter")
	})
}

func TestClient_DefaultTimeoutsAndCustomHTTPClient(t *testing.T) {
	t.Run("default client uses 30s key-check timeout and 120s chat timeout", func(t *testing.T) {
		c := NewClientWithOptions("sk-or-v1-test", ClientOptions{})
		require.NotNil(t, c.httpClient)
		require.NotNil(t, c.chatHTTPClient)
		assert.Equal(t, 30*time.Second, c.httpClient.Timeout)
		assert.Equal(t, defaultKeyCheckTimeout, c.httpClient.Timeout)
		assert.Equal(t, 120*time.Second, c.chatHTTPClient.Timeout)
		assert.Equal(t, defaultChatTimeout, c.chatHTTPClient.Timeout)
	})

	t.Run("custom HTTPClient timeout is preserved for both key check and chat completion", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
		}))
		defer srv.Close()

		c := NewClientWithOptions("sk-or-v1-test", ClientOptions{
			BaseURL:    srv.URL + "/api/v1",
			HTTPClient: &http.Client{Timeout: 40 * time.Millisecond},
		})
		require.NotNil(t, c.httpClient)
		require.NotNil(t, c.chatHTTPClient)
		assert.Equal(t, 40*time.Millisecond, c.httpClient.Timeout)
		assert.Equal(t, 40*time.Millisecond, c.chatHTTPClient.Timeout)

		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "milk"}},
		})
		require.Error(t, err)
		var netErr net.Error
		isTimeout := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
		assert.True(t, isTimeout, "expected timeout/deadline error, got %v", err)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
