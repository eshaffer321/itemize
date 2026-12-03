package openai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

// newTestClient returns a Client pointed at the given test server.
func newTestClient(srv *httptest.Server) *Client {
	c := NewClient("test-key")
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
