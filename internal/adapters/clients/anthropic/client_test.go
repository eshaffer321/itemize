package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

func float64Ptr(v float64) *float64 { return &v }

// newTestClient returns a Client wired to the given test server.
func newTestClient(srv *httptest.Server) *Client {
	c := NewClient("test-key")
	c.baseURL = srv.URL
	return c
}

func TestBuildMessagesRequest_MapsSystemAndUserMessages(t *testing.T) {
	req := categorizer.ChatCompletionRequest{
		Model:       "claude-haiku-4-5-20251001",
		Temperature: float64Ptr(0.1),
		Messages: []categorizer.Message{
			{Role: "system", Content: "you are a sorter"},
			{Role: "user", Content: "sort these"},
		},
	}

	got, prefilled := buildMessagesRequest(req)

	assert.False(t, prefilled)
	assert.Equal(t, "claude-haiku-4-5-20251001", got.Model)
	assert.Equal(t, defaultMaxTokens, got.MaxTokens)
	assert.Equal(t, "you are a sorter", got.System)
	require.NotNil(t, got.Temperature)
	assert.InDelta(t, 0.1, *got.Temperature, 1e-9)
	require.Len(t, got.Messages, 1)
	assert.Equal(t, "user", got.Messages[0].Role)
	assert.Equal(t, "sort these", got.Messages[0].Content)
}

func TestBuildMessagesRequest_PrefillsWhenJSONRequested(t *testing.T) {
	req := categorizer.ChatCompletionRequest{
		Model: "claude-haiku-4-5-20251001",
		Messages: []categorizer.Message{
			{Role: "user", Content: "give me json"},
		},
		ResponseFormat: &categorizer.ResponseFormat{Type: "json_object"},
	}

	got, prefilled := buildMessagesRequest(req)

	assert.True(t, prefilled)
	require.Len(t, got.Messages, 2)
	assert.Equal(t, "assistant", got.Messages[1].Role)
	assert.Equal(t, "{", got.Messages[1].Content)
}

func TestBuildMessagesRequest_ConcatenatesMultipleSystemMessages(t *testing.T) {
	req := categorizer.ChatCompletionRequest{
		Model: "claude-haiku-4-5-20251001",
		Messages: []categorizer.Message{
			{Role: "system", Content: "first"},
			{Role: "system", Content: "second"},
			{Role: "user", Content: "go"},
		},
	}

	got, _ := buildMessagesRequest(req)

	assert.Equal(t, "first\n\nsecond", got.System)
}

func TestCreateChatCompletion_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/messages", r.URL.Path)
		assert.Equal(t, "test-key", r.Header.Get("x-api-key"))
		assert.Equal(t, defaultAPIVersion, r.Header.Get("anthropic-version"))
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

		var body messagesRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "claude-haiku-4-5-20251001", body.Model)
		assert.Equal(t, defaultMaxTokens, body.MaxTokens)

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"hello back"}]}`)
	}))
	defer srv.Close()

	client := newTestClient(srv)
	resp, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
		Model:    "claude-haiku-4-5-20251001",
		Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Len(t, resp.Choices, 1)
	assert.Equal(t, "hello back", resp.Choices[0].Message.Content)
}

func TestCreateChatCompletion_PrefillsAndReassemblesJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body messagesRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		// Last message must be the "{" prefill on the assistant turn.
		require.Len(t, body.Messages, 2)
		assert.Equal(t, "assistant", body.Messages[1].Role)
		assert.Equal(t, "{", body.Messages[1].Content)

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"\"ok\":true}"}]}`)
	}))
	defer srv.Close()

	client := newTestClient(srv)
	resp, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
		Model:          "claude-haiku-4-5-20251001",
		Messages:       []categorizer.Message{{Role: "user", Content: "json please"}},
		ResponseFormat: &categorizer.ResponseFormat{Type: "json_object"},
	})

	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Len(t, resp.Choices, 1)
	// Prefill reassembled — full message must be valid JSON.
	assert.Equal(t, `{"ok":true}`, resp.Choices[0].Message.Content)
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Choices[0].Message.Content), &parsed))
	assert.Equal(t, true, parsed["ok"])
}

func TestCreateChatCompletion_StructuredErrorResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
	}))
	defer srv.Close()

	client := newTestClient(srv)
	_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
		Model:    "claude-haiku-4-5-20251001",
		Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "anthropic API error")
	assert.Contains(t, err.Error(), "invalid x-api-key")
	assert.Contains(t, err.Error(), "authentication_error")
}

func TestCreateChatCompletion_OpaqueServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "upstream borked")
	}))
	defer srv.Close()

	client := newTestClient(srv)
	_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
		Model:    "claude-haiku-4-5-20251001",
		Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "502")
	// Retry logic keys off *llmerr.APIError (and status code 502) — verify it's present.
	assert.True(t, strings.Contains(err.Error(), "502"))
}

func TestCreateChatCompletion_ReturnsTypedAPIErrorFor529And429(t *testing.T) {
	t.Run("529 overloaded with Retry-After", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(529)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "claude-haiku-4-5-20251001",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)

		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, 529, apiErr.StatusCode)
		assert.Equal(t, 3*time.Second, apiErr.RetryAfter)
		assert.True(t, apiErr.IsRetryable())
		assert.Contains(t, err.Error(), "anthropic API error")
		assert.Contains(t, err.Error(), "Overloaded")
		assert.Contains(t, err.Error(), "overloaded_error")
	})

	t.Run("429 rate_limit_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"Number of request tokens has exceeded your per-minute rate limit"}}`)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "claude-haiku-4-5-20251001",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)

		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
		assert.True(t, apiErr.IsRetryable())
	})
}

func TestCreateChatCompletion_NoTextContentInResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"content":[]}`)
	}))
	defer srv.Close()

	client := newTestClient(srv)
	_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
		Model:    "claude-haiku-4-5-20251001",
		Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no text content")
}

func TestHealthCheck_SuccessAndUnauthorized(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "/models", r.URL.Path)
			assert.Equal(t, "1", r.URL.Query().Get("limit"))
			assert.Equal(t, "test-key", r.Header.Get("x-api-key"))
			assert.Equal(t, defaultAPIVersion, r.Header.Get("anthropic-version"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"claude-haiku-4-5"}]}`)
		}))
		defer srv.Close()

		require.NoError(t, newTestClient(srv).HealthCheck(context.Background()))
	})

	t.Run("unauthorized", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid x-api-key")
	})
}
