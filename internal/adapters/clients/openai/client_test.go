package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

// newTestClient returns a Client pointed at the given test server.
func newTestClient(srv *httptest.Server) *Client {
	c := NewClientWithBaseURL("test-key", DefaultBaseURL)
	c.baseURL = srv.URL
	return c
}

func TestCreateChatCompletion_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/chat/completions", r.URL.Path)
		assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"hello"}}]}`)
	}))
	defer srv.Close()

	client := newTestClient(srv)
	resp, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
		Model:    "gpt-test",
		Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Len(t, resp.Choices, 1)
	assert.Equal(t, "hello", resp.Choices[0].Message.Content)
}

func TestCreateChatCompletion_StructuredErrorResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"invalid api key","type":"invalid_request_error","code":"invalid_api_key"}}`)
	}))
	defer srv.Close()

	client := newTestClient(srv)
	_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
		Model:    "gpt-test",
		Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "OpenAI API error")
	assert.Contains(t, err.Error(), "invalid api key")
}

func TestCreateChatCompletion_OpaqueServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "upstream borked")
	}))
	defer srv.Close()

	client := newTestClient(srv)
	_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
		Model:    "gpt-test",
		Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "502")
}

func TestCreateChatCompletion_ReturnsTypedAPIErrorForRetryAndAuth(t *testing.T) {
	t.Run("429 with Retry-After", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "4")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limit reached","type":"requests","code":"rate_limit_exceeded"}}`)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "gpt-test",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)

		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
		assert.Equal(t, 4*time.Second, apiErr.RetryAfter)
		assert.True(t, apiErr.IsRetryable())
		assert.Contains(t, err.Error(), "OpenAI API error")
		assert.Contains(t, err.Error(), "rate limit reached")
	})

	t.Run("500 internal server error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"internal failure","type":"server_error","code":"internal_error"}}`)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "gpt-test",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)

		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode)
		assert.True(t, apiErr.IsRetryable())
	})

	t.Run("401 unauthorized is non-retryable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"invalid api key","type":"invalid_request_error","code":"invalid_api_key"}}`)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "gpt-test",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)

		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, http.StatusUnauthorized, apiErr.StatusCode)
		assert.False(t, apiErr.IsRetryable())
	})
}

func TestHealthCheck_SuccessAndUnauthorized(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "/models", r.URL.Path)
			assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"gpt-6-luna"}]}`)
		}))
		defer srv.Close()

		require.NoError(t, newTestClient(srv).HealthCheck(context.Background()))
	})

	t.Run("unauthorized", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"Incorrect API key provided","type":"invalid_request_error","code":"invalid_api_key"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Incorrect API key provided")
	})
}

func TestNewClientWithBaseURL_CustomEndpointAndEmptyAPIKey(t *testing.T) {
	t.Run("empty baseURL falls back to default", func(t *testing.T) {
		c := NewClientWithBaseURL("sk-test", "   ")
		assert.Equal(t, DefaultBaseURL, c.BaseURL())
	})

	t.Run("strips trailing slash and omits Authorization header when apiKey is empty", func(t *testing.T) {
		var sawChatAuth, sawModelsAuth string
		var sawChatPath, sawModelsPath string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/chat/completions":
				sawChatPath = r.URL.Path
				sawChatAuth = r.Header.Get("Authorization")
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{\"categorizations\":[]}"}}]}`)
			case "/v1/models":
				sawModelsPath = r.URL.Path
				sawModelsAuth = r.Header.Get("Authorization")
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"llama3.2"}]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := NewClientWithBaseURL("", srv.URL+"/v1/")
		assert.Equal(t, srv.URL+"/v1", client.BaseURL())

		require.NoError(t, client.HealthCheck(context.Background()))
		assert.Equal(t, "/v1/models", sawModelsPath)
		assert.Empty(t, sawModelsAuth, "Authorization header must be omitted when apiKey is empty")

		resp, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "llama3.2",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.NoError(t, err)
		require.Len(t, resp.Choices, 1)
		assert.Equal(t, "/v1/chat/completions", sawChatPath)
		assert.Empty(t, sawChatAuth, "Authorization header must be omitted when apiKey is empty")
	})

	t.Run("preserves query params when appending operation paths", func(t *testing.T) {
		var sawModelsPath, sawModelsQuery string
		var sawChatPath, sawChatQuery string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/models":
				sawModelsPath = r.URL.Path
				sawModelsQuery = r.URL.RawQuery
				_, _ = io.WriteString(w, `{"object":"list","data":[]}`)
			case "/v1/chat/completions":
				sawChatPath = r.URL.Path
				sawChatQuery = r.URL.RawQuery
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := NewClientWithBaseURL("", srv.URL+"/v1?api-version=2026-01#ignored")
		require.NoError(t, client.HealthCheck(context.Background()))
		assert.Equal(t, "/v1/models", sawModelsPath)
		assert.Equal(t, "api-version=2026-01", sawModelsQuery)

		_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "local-model",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.NoError(t, err)
		assert.Equal(t, "/v1/chat/completions", sawChatPath)
		assert.Equal(t, "api-version=2026-01", sawChatQuery)
	})

	t.Run("rejects sending API key over non-loopback plain HTTP", func(t *testing.T) {
		client := NewClientWithBaseURL("sk-secret", "http://remote.example.com/v1")
		err := client.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unencrypted http://")

		_, err = client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "gpt-test",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unencrypted http://")
	})

	t.Run("rejects HTTPS-to-HTTP downgrade redirect when API key is set", func(t *testing.T) {
		client := NewClientWithBaseURL("sk-secret", "https://example.com/v1")
		prevReq, err := http.NewRequest(http.MethodGet, "https://example.com/v1/models", nil)
		require.NoError(t, err)
		nextReq, err := http.NewRequest(http.MethodGet, "http://example.com/v1/models", nil)
		require.NoError(t, err)

		err = client.httpClient.CheckRedirect(nextReq, []*http.Request{prevReq})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing to redirect credential-bearing")
	})

	t.Run("strips Referer header on redirects", func(t *testing.T) {
		client := NewClientWithBaseURL("", "https://example.com/v1?api_key=secret")
		prevReq, err := http.NewRequest(http.MethodGet, "https://example.com/v1/models?api_key=secret", nil)
		require.NoError(t, err)
		nextReq, err := http.NewRequest(http.MethodGet, "https://other.example.com/v1/models", nil)
		require.NoError(t, err)
		nextReq.Header.Set("Referer", prevReq.URL.String())

		require.NoError(t, client.httpClient.CheckRedirect(nextReq, []*http.Request{prevReq}))
		assert.Empty(t, nextReq.Header.Get("Referer"))
	})

	t.Run("rejects HTTPS-to-HTTP downgrade redirect even without API key", func(t *testing.T) {
		client := NewClientWithBaseURL("", "https://example.com/v1")
		prevReq, err := http.NewRequest(http.MethodPost, "https://example.com/v1/decisions", nil)
		require.NoError(t, err)
		nextReq, err := http.NewRequest(http.MethodPost, "http://example.com/v1/decisions", nil)
		require.NoError(t, err)

		err = client.httpClient.CheckRedirect(nextReq, []*http.Request{prevReq})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "from https to non-https")
	})

	t.Run("rejects cross-origin redirects for credential-bearing requests and allows same-origin", func(t *testing.T) {
		client := NewClientWithBaseURL("sk-secret", "https://proxy.example.com/v1")
		prevReq, err := http.NewRequest(http.MethodPost, "https://proxy.example.com:443/v1/decisions", nil)
		require.NoError(t, err)

		sameOriginReq, err := http.NewRequest(http.MethodPost, "https://proxy.example.com/v2/decisions", nil)
		require.NoError(t, err)
		require.NoError(t, client.httpClient.CheckRedirect(sameOriginReq, []*http.Request{prevReq}))

		crossOriginReq, err := http.NewRequest(http.MethodPost, "https://evil.example.com/v1/decisions", nil)
		require.NoError(t, err)
		err = client.httpClient.CheckRedirect(crossOriginReq, []*http.Request{prevReq})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different origin")

		keylessUserClient := NewClientWithBaseURL("", "https://user:pass@proxy.example.com/v1")
		userPrevReq, err := http.NewRequest(http.MethodPost, "https://user:pass@proxy.example.com/v1/decisions", nil)
		require.NoError(t, err)
		err = keylessUserClient.httpClient.CheckRedirect(crossOriginReq, []*http.Request{userPrevReq})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different origin")
	})

	t.Run("sanitizes query credentials from transport and redirect Location errors", func(t *testing.T) {
		// Closed local server port forces a connection-refused url.Error.
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		closedURL := srv.URL
		srv.Close()

		client := NewClientWithBaseURL("", closedURL+"/v1?api_key=supersecret")
		err := client.HealthCheck(context.Background())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "supersecret")
		assert.Contains(t, err.Error(), "/v1/models")

		// Malformed Location header containing credentials must also be scrubbed.
		badLocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "/%zz?api_key=leak-loc-secret")
			w.WriteHeader(http.StatusFound)
		}))
		defer badLocSrv.Close()

		locClient := NewClientWithBaseURL("", badLocSrv.URL+"/v1")
		err = locClient.HealthCheck(context.Background())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "leak-loc-secret")
		assert.Contains(t, err.Error(), "invalid redirect Location header")
	})
}

func TestIsReasoningModel(t *testing.T) {
	cases := []struct {
		model string
		want  bool
	}{
		{model: "gpt-5", want: true},
		{model: "gpt-5-mini", want: true},
		{model: "gpt-5.1", want: true},
		{model: "gpt-6-luna", want: true},
		{model: "gpt-10", want: true},
		{model: "  GPT-6-Luna  ", want: true},
		{model: "gpt-4o-mini", want: false},
		{model: "gpt-4.5", want: false},
		{model: "gpt-3.5-turbo", want: false},
		{model: "gpt-", want: false},
		{model: "gpt-foo5", want: false},
		{model: "my-gpt-5", want: false},
		{model: "o3-mini", want: false},
		{model: "claude-sonnet-5", want: false},
		{model: "", want: false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, isReasoningModel(tc.model), "model=%q", tc.model)
	}
}

func TestCreateChatCompletion_ReasoningModelWireNormalization(t *testing.T) {
	t.Run("GPT-5+ clears temperature and defaults reasoning_effort to low", func(t *testing.T) {
		var (
			mu        sync.Mutex
			wire      map[string]any
			decodeErr error
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var decoded map[string]any
			err := json.NewDecoder(r.Body).Decode(&decoded)
			mu.Lock()
			if err != nil {
				decodeErr = err
				mu.Unlock()
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			wire = decoded
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
		}))
		defer srv.Close()

		temp := 0.1
		client := newTestClient(srv)
		_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:       "gpt-6-luna",
			Temperature: &temp,
			Messages:    []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.NoError(t, err)
		mu.Lock()
		gotErr := decodeErr
		gotWire := wire
		mu.Unlock()
		require.NoError(t, gotErr)
		_, hasTemp := gotWire["temperature"]
		assert.False(t, hasTemp, "temperature must be omitted for reasoning models")
		assert.Equal(t, "low", gotWire["reasoning_effort"])
	})

	t.Run("GPT-5+ preserves caller reasoning_effort while clearing temperature", func(t *testing.T) {
		var (
			mu        sync.Mutex
			wire      map[string]any
			decodeErr error
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var decoded map[string]any
			err := json.NewDecoder(r.Body).Decode(&decoded)
			mu.Lock()
			if err != nil {
				decodeErr = err
				mu.Unlock()
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			wire = decoded
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
		}))
		defer srv.Close()

		temp := 0.7
		effort := "medium"
		client := newTestClient(srv)
		_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:           "gpt-5-mini",
			Temperature:     &temp,
			ReasoningEffort: &effort,
			Messages:        []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.NoError(t, err)
		mu.Lock()
		gotErr := decodeErr
		gotWire := wire
		mu.Unlock()
		require.NoError(t, gotErr)
		_, hasTemp := gotWire["temperature"]
		assert.False(t, hasTemp)
		assert.Equal(t, "medium", gotWire["reasoning_effort"])
	})

	t.Run("non-reasoning model preserves temperature and omits reasoning_effort", func(t *testing.T) {
		var (
			mu        sync.Mutex
			wire      map[string]any
			decodeErr error
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var decoded map[string]any
			err := json.NewDecoder(r.Body).Decode(&decoded)
			mu.Lock()
			if err != nil {
				decodeErr = err
				mu.Unlock()
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			wire = decoded
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
		}))
		defer srv.Close()

		temp := 0.1
		client := newTestClient(srv)
		_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:       "gpt-4o-mini",
			Temperature: &temp,
			Messages:    []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.NoError(t, err)
		mu.Lock()
		gotErr := decodeErr
		gotWire := wire
		mu.Unlock()
		require.NoError(t, gotErr)
		assert.InDelta(t, 0.1, gotWire["temperature"], 1e-6)
		_, hasEffort := gotWire["reasoning_effort"]
		assert.False(t, hasEffort)
	})
}

func TestClient_EndpointAndCheckOffline(t *testing.T) {
	t.Run("default endpoint with key", func(t *testing.T) {
		c := NewClientWithBaseURL("sk-test", DefaultBaseURL)
		assert.True(t, c.IsDefaultEndpoint())
		assert.Equal(t, "", c.Endpoint())

		detail, err := c.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "key configured (offline)", detail)
	})

	t.Run("default endpoint with trailing slash and empty key errors offline", func(t *testing.T) {
		c := NewClientWithBaseURL("", "https://api.openai.com/v1/")
		assert.True(t, c.IsDefaultEndpoint())
		assert.Equal(t, "", c.Endpoint())

		_, err := c.CheckOffline()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "OPENAI_API_KEY")
	})

	t.Run("custom endpoint scrubs userinfo, query, and fragment", func(t *testing.T) {
		c := NewClientWithBaseURL("", "http://user:secret@localhost:11434/v1/?api_key=abc#frag")
		assert.False(t, c.IsDefaultEndpoint())
		assert.Equal(t, "http://localhost:11434/v1", c.Endpoint())

		detail, err := c.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "custom endpoint configured (offline)", detail)
	})

	t.Run("custom endpoint with key reports key configured", func(t *testing.T) {
		c := NewClientWithBaseURL("sk-custom", "https://proxy.example.com/v1")
		assert.False(t, c.IsDefaultEndpoint())
		assert.Equal(t, "https://proxy.example.com/v1", c.Endpoint())

		detail, err := c.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "key configured (offline)", detail)
	})

	t.Run("invalid custom endpoint returns redacted placeholder", func(t *testing.T) {
		c := NewClientWithBaseURL("sk-custom", "http://user:secret@host:notaport/v1")
		assert.Equal(t, "<invalid endpoint>", c.Endpoint())
	})

	t.Run("nil client is safe", func(t *testing.T) {
		var c *Client
		assert.False(t, c.IsDefaultEndpoint())
		assert.Equal(t, "", c.Endpoint())
		_, err := c.CheckOffline()
		require.Error(t, err)
	})
}

func TestParseAPIError_SIWCDetailPayload(t *testing.T) {
	t.Run("parses top-level detail string when error.message is absent", func(t *testing.T) {
		err := parseAPIError(http.StatusForbidden, http.Header{}, []byte(`{"detail":"subscription_sharing_user_not_eligible: ChatGPT Free plan is not eligible"}`))
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)
		assert.Equal(t, "subscription_sharing_user_not_eligible: ChatGPT Free plan is not eligible", apiErr.Message)
		assert.Empty(t, apiErr.Body)
	})

	t.Run("parses 429 detail payload with Retry-After", func(t *testing.T) {
		hdr := http.Header{}
		hdr.Set("Retry-After", "12")
		err := parseAPIError(http.StatusTooManyRequests, hdr, []byte(`{"detail":"Weekly usage limit reached"}`))
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
		assert.Equal(t, 12*time.Second, apiErr.RetryAfter)
		assert.Equal(t, "Weekly usage limit reached", apiErr.Message)
	})

	t.Run("non-string detail extension does not break structured error fields", func(t *testing.T) {
		err := parseAPIError(http.StatusTooManyRequests, http.Header{}, []byte(`{"error":{"message":"quota exhausted","type":"insufficient_quota","code":"insufficient_quota"},"detail":[]}`))
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
		assert.Equal(t, "quota exhausted", apiErr.Message)
		assert.Equal(t, "insufficient_quota", apiErr.Type)
		assert.Equal(t, "insufficient_quota", apiErr.Code)
		assert.False(t, apiErr.IsRetryable())
	})

	t.Run("parses numeric error.code without dropping error.message", func(t *testing.T) {
		err := parseAPIError(http.StatusPaymentRequired, http.Header{}, []byte(`{"error":{"code":402,"message":"Insufficient credits"}}`))
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, http.StatusPaymentRequired, apiErr.StatusCode)
		assert.Equal(t, "Insufficient credits", apiErr.Message)
		assert.Equal(t, "402", apiErr.Code)
		assert.Empty(t, apiErr.Body)
	})

	t.Run("handles null error.code cleanly", func(t *testing.T) {
		err := parseAPIError(http.StatusBadRequest, http.Header{}, []byte(`{"error":{"code":null,"message":"bad input"}}`))
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, "bad input", apiErr.Message)
		assert.Empty(t, apiErr.Code)
	})

	t.Run("extracts metadata.reason when present on error or top level", func(t *testing.T) {
		errNested := parseAPIError(http.StatusPaymentRequired, http.Header{}, []byte(`{"error":{"code":402,"message":"Busy","metadata":{"reason":"in_flight_budget_exhausted"}}}`))
		var apiErr *llmerr.APIError
		require.True(t, errors.As(errNested, &apiErr))
		assert.Equal(t, "in_flight_budget_exhausted", apiErr.Reason)

		errTop := parseAPIError(http.StatusPaymentRequired, http.Header{}, []byte(`{"error":{"code":402,"message":"Busy"},"metadata":{"reason":"in_flight_budget_exhausted"}}`))
		require.True(t, errors.As(errTop, &apiErr))
		assert.Equal(t, "in_flight_budget_exhausted", apiErr.Reason)

		errNonStringReason := parseAPIError(http.StatusTooManyRequests, http.Header{}, []byte(`{"error":{"code":"insufficient_quota","type":"insufficient_quota","message":"Out of quota","metadata":{"reason":123}}}`))
		require.True(t, errors.As(errNonStringReason, &apiErr))
		assert.Equal(t, "insufficient_quota", apiErr.Code)
		assert.Equal(t, "Out of quota", apiErr.Message)
		assert.Empty(t, apiErr.Reason)
		assert.False(t, apiErr.IsRetryable())
	})

	t.Run("endpointURL preserves encoded slashes in base path", func(t *testing.T) {
		c := NewClientWithBaseURL("sk-test", "https://proxy.example.com/tenant%2Fblue/v1/")
		u, err := c.endpointURL("/chat/completions")
		require.NoError(t, err)
		assert.Equal(t, "https://proxy.example.com/tenant%2Fblue/v1/chat/completions", u)
	})
}

func TestClient_ExtraHeaders(t *testing.T) {
	t.Run("SetHeader and WithHeaders attach custom headers on chat and health checks without clobbering auth", func(t *testing.T) {
		var (
			mu          sync.Mutex
			seenHeaders []http.Header
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seenHeaders = append(seenHeaders, r.Header.Clone())
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1/models" {
				_, _ = io.WriteString(w, `{"data":[]}`)
				return
			}
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
		}))
		defer srv.Close()

		c := NewClientWithBaseURL("sk-real", srv.URL+"/v1").WithHeaders(http.Header{
			"HTTP-Referer":       []string{" https://github.com/eshaffer321/itemize "},
			"X-OpenRouter-Title": []string{"itemize"},
			"X-Title":            []string{"itemize"},
			"Empty-Val":          []string{"   "},
			"Authorization":      []string{"Bearer hijacked"},
			"Content-Type":       []string{"text/plain"},
			"":                   []string{"ignored"},
		})

		require.NoError(t, c.HealthCheck(context.Background()))
		_, err := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "gpt-4o-mini",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.NoError(t, err)

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, seenHeaders, 2)
		for i, hdr := range seenHeaders {
			assert.Equal(t, "https://github.com/eshaffer321/itemize", hdr.Get("HTTP-Referer"), "req %d", i)
			assert.Equal(t, "itemize", hdr.Get("X-OpenRouter-Title"), "req %d", i)
			assert.Equal(t, "itemize", hdr.Get("X-Title"), "req %d", i)
			assert.Equal(t, "Bearer sk-real", hdr.Get("Authorization"), "req %d", i)
			assert.Empty(t, hdr.Get("Empty-Val"), "req %d", i)
		}
		assert.Equal(t, "application/json", seenHeaders[1].Get("Content-Type"))
	})

	t.Run("nil client WithHeaders is safe", func(t *testing.T) {
		var c *Client
		assert.Nil(t, c.WithHeaders(http.Header{"X-Title": []string{"itemize"}}))
	})
}

func TestParseAPIError_ArrayWrappedGooglePayload(t *testing.T) {
	t.Run("unwraps leading array element with numeric code and status", func(t *testing.T) {
		body := []byte(`[{"error":{"code":503,"message":"This model is currently experiencing high demand.","status":"UNAVAILABLE"}}]`)
		err := parseAPIError(http.StatusServiceUnavailable, http.Header{}, body)
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, "OpenAI", apiErr.Provider)
		assert.Equal(t, http.StatusServiceUnavailable, apiErr.StatusCode)
		assert.Equal(t, "This model is currently experiencing high demand.", apiErr.Message)
		assert.Equal(t, "UNAVAILABLE", apiErr.Type)
		assert.Equal(t, "503", apiErr.Code)
		assert.Empty(t, apiErr.Body)
		assert.True(t, apiErr.IsRetryable())
	})

	t.Run("unwraps array with leading whitespace and preserves Retry-After", func(t *testing.T) {
		hdr := http.Header{}
		hdr.Set("Retry-After", "8")
		body := []byte("  \n [{\"error\":{\"code\":429,\"message\":\"Resource has been exhausted.\",\"status\":\"RESOURCE_EXHAUSTED\"}}]")
		err := parseAPIErrorForProvider("Gemini", http.StatusTooManyRequests, hdr, body)
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, "Gemini", apiErr.Provider)
		assert.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
		assert.Equal(t, "Resource has been exhausted.", apiErr.Message)
		assert.Equal(t, "RESOURCE_EXHAUSTED", apiErr.Type)
		assert.Equal(t, "429", apiErr.Code)
		assert.Equal(t, 8*time.Second, apiErr.RetryAfter)
		assert.Empty(t, apiErr.Body)
		assert.True(t, apiErr.IsRetryable())
	})

	t.Run("non-retryable 400 array-wrapped payload sets fields cleanly", func(t *testing.T) {
		body := []byte(`[{"error":{"code":400,"message":"API key not valid.","status":"INVALID_ARGUMENT"}}]`)
		err := parseAPIErrorForProvider("Gemini", http.StatusBadRequest, http.Header{}, body)
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, "Gemini", apiErr.Provider)
		assert.Equal(t, "API key not valid.", apiErr.Message)
		assert.Equal(t, "INVALID_ARGUMENT", apiErr.Type)
		assert.Equal(t, "400", apiErr.Code)
		assert.Empty(t, apiErr.Body)
		assert.False(t, apiErr.IsRetryable())
	})

	t.Run("empty or unrecognized array falls back to raw body", func(t *testing.T) {
		for _, raw := range []string{`[]`, `[{}]`, `[{"unexpected":true}]`} {
			err := parseAPIErrorForProvider("", http.StatusBadGateway, http.Header{}, []byte(raw))
			var apiErr *llmerr.APIError
			require.True(t, errors.As(err, &apiErr))
			assert.Equal(t, "OpenAI", apiErr.Provider)
			assert.Empty(t, apiErr.Message)
			assert.Equal(t, raw, apiErr.Body)
		}
	})
}

func TestClient_TimeoutAndProvider(t *testing.T) {
	t.Run("WithTimeout updates HTTP timeout and preserves redirect safety", func(t *testing.T) {
		c := NewClientWithBaseURL("sk-test", "https://generativelanguage.googleapis.com/v1beta/openai").
			WithTimeout(120 * time.Second).
			WithProvider("Gemini")
		assert.Equal(t, 120*time.Second, c.HTTPTimeout())
		assert.Equal(t, "Gemini", c.providerName())
		require.NotNil(t, c.httpClient.CheckRedirect)

		// Non-positive timeout is ignored.
		c.SetTimeout(0)
		c.SetTimeout(-5 * time.Second)
		assert.Equal(t, 120*time.Second, c.HTTPTimeout())

		// Verify redirect policy still blocks cross-origin credential redirects.
		initialReq, err := http.NewRequest(http.MethodGet, "https://generativelanguage.googleapis.com/v1beta/openai/models", nil)
		require.NoError(t, err)
		redirectReq, err := http.NewRequest(http.MethodGet, "https://evil.example.com/models", nil)
		require.NoError(t, err)
		redirectErr := c.httpClient.CheckRedirect(redirectReq, []*http.Request{initialReq})
		require.Error(t, redirectErr)
		assert.Contains(t, redirectErr.Error(), "different origin")
	})

	t.Run("SetTimeout preserves custom Transport without mutating caller HTTPClient", func(t *testing.T) {
		customTransport := &http.Transport{}
		callerClient := &http.Client{
			Timeout:   15 * time.Second,
			Transport: customTransport,
		}
		c := NewClientWithBaseURL("sk-test", DefaultBaseURL)
		c.SetHTTPClient(callerClient)
		c.SetTimeout(120 * time.Second)

		assert.Equal(t, 15*time.Second, callerClient.Timeout, "caller client must not be mutated")
		assert.Equal(t, 120*time.Second, c.HTTPTimeout())
		assert.Same(t, customTransport, c.httpClient.Transport)
		require.NotNil(t, c.httpClient.CheckRedirect)

		bare := &Client{apiKey: "sk-test"}
		bare.SetTimeout(45 * time.Second)
		assert.Equal(t, 45*time.Second, bare.HTTPTimeout())
		require.NotNil(t, bare.httpClient.CheckRedirect)
	})

	t.Run("SetTimeout enforces credential-redirect guard ahead of injected CheckRedirect", func(t *testing.T) {
		var customCalls int
		callerClient := &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				customCalls++
				return nil
			},
		}
		c := NewClientWithBaseURL("sk-secret", DefaultBaseURL)
		c.SetHTTPClient(callerClient)
		c.SetTimeout(120 * time.Second)

		initialReq, err := http.NewRequest(http.MethodGet, "https://api.example.com/v1/models", nil)
		require.NoError(t, err)

		// HTTPS -> HTTP downgrade must be blocked before calling injected callback.
		downgradeReq, err := http.NewRequest(http.MethodGet, "http://api.example.com/v1/models", nil)
		require.NoError(t, err)
		downgradeErr := c.httpClient.CheckRedirect(downgradeReq, []*http.Request{initialReq})
		require.Error(t, downgradeErr)
		assert.Contains(t, downgradeErr.Error(), "https to non-https")
		assert.Equal(t, 0, customCalls)

		// Same-origin HTTPS redirect passes guard and invokes injected callback.
		sameOriginReq, err := http.NewRequest(http.MethodGet, "https://api.example.com/v2/models", nil)
		require.NoError(t, err)
		require.NoError(t, c.httpClient.CheckRedirect(sameOriginReq, []*http.Request{initialReq}))
		assert.Equal(t, 1, customCalls)
	})

	t.Run("WithProvider propagates provider label to HTTP API errors", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `[{"error":{"code":503,"message":"Overloaded","status":"UNAVAILABLE"}}]`)
		}))
		defer srv.Close()

		c := NewClientWithBaseURL("AIza-test", srv.URL+"/v1beta/openai").WithProvider("Gemini")
		err := c.HealthCheck(context.Background())
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, "Gemini", apiErr.Provider)
		assert.Equal(t, "Overloaded", apiErr.Message)
		assert.Equal(t, "UNAVAILABLE", apiErr.Type)
		assert.Equal(t, "503", apiErr.Code)

		_, chatErr := c.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "gemini-3.5-flash-lite",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.True(t, errors.As(chatErr, &apiErr))
		assert.Equal(t, "Gemini", apiErr.Provider)
		assert.Equal(t, "Overloaded", apiErr.Message)
	})

	t.Run("nil client helpers are safe", func(t *testing.T) {
		var c *Client
		c.SetTimeout(120 * time.Second)
		assert.Nil(t, c.WithTimeout(120*time.Second))
		assert.Nil(t, c.WithProvider("Gemini"))
		assert.Equal(t, time.Duration(0), c.HTTPTimeout())
		assert.Equal(t, "OpenAI", c.providerName())
		models, ok := c.OnlineModels()
		assert.False(t, ok)
		assert.Nil(t, models)
	})

	t.Run("HealthCheck records OnlineModels from OpenAI-compatible data array and clears stale lists", func(t *testing.T) {
		var payload atomic.Value
		payload.Store(`{"object":"list","data":[{"id":"qwen2.5:latest"},{"id":"  "},{"id":"llama3.2"},{"id":"llama3.2"}]}`)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/models" {
				_, _ = io.WriteString(w, payload.Load().(string))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		c := NewClientWithBaseURL("", srv.URL+"/v1")
		require.NoError(t, c.HealthCheck(context.Background()))
		models, ok := c.OnlineModels()
		require.True(t, ok)
		assert.Equal(t, []string{"qwen2.5:latest", "llama3.2"}, models)
		// Mutating returned slice must not affect client state.
		models[0] = "tampered"
		models2, ok2 := c.OnlineModels()
		require.True(t, ok2)
		assert.Equal(t, "qwen2.5:latest", models2[0])

		// Non-list 200 JSON clears hasLastModels rather than retaining stale models.
		payload.Store(`{"status":"ok"}`)
		require.NoError(t, c.HealthCheck(context.Background()))
		_, ok = c.OnlineModels()
		assert.False(t, ok)
	})
}
