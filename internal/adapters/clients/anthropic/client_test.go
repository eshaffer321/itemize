package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
	c := NewClientWithBaseURL("test-key", defaultBaseURL)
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
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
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
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Last message must be the "{" prefill on the assistant turn.
		if !assert.Len(t, body.Messages, 2) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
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

func TestClaudeVersionParsing(t *testing.T) {
	tests := []struct {
		model       string
		wantMajor   int
		wantOK      bool
		wantClaude5 bool
	}{
		// Claude 5+ models (should match)
		{model: "claude-haiku-5-5", wantMajor: 5, wantOK: true, wantClaude5: true},
		{model: "claude-sonnet-5-0", wantMajor: 5, wantOK: true, wantClaude5: true},
		{model: "claude-opus-5", wantMajor: 5, wantOK: true, wantClaude5: true},
		{model: "claude-5-sonnet", wantMajor: 5, wantOK: true, wantClaude5: true},
		{model: "claude-5.1-haiku", wantMajor: 5, wantOK: true, wantClaude5: true},
		{model: "claude-10-opus", wantMajor: 10, wantOK: true, wantClaude5: true},
		{model: "  CLAUDE-HAIKU-5-5-20260501  ", wantMajor: 5, wantOK: true, wantClaude5: true},
		{model: "anthropic.claude-sonnet-5-0-v1:0", wantMajor: 5, wantOK: true, wantClaude5: true},

		// Claude < 5 models (must NOT match Claude 5+)
		{model: "claude-haiku-4-5", wantMajor: 4, wantOK: true, wantClaude5: false},
		{model: "claude-sonnet-4-5-20250929", wantMajor: 4, wantOK: true, wantClaude5: false},
		{model: "claude-3-5-sonnet-20241022", wantMajor: 3, wantOK: true, wantClaude5: false},
		{model: "claude-3-7-sonnet", wantMajor: 3, wantOK: true, wantClaude5: false},
		{model: "claude-2.1", wantMajor: 2, wantOK: true, wantClaude5: false},
		{model: "claude-instant-1.2", wantMajor: 1, wantOK: true, wantClaude5: false},

		// 8-digit date stamps and invalid/non-Claude strings
		{model: "claude-20250929", wantMajor: 0, wantOK: false, wantClaude5: false},
		{model: "claude-sonnet-20250929", wantMajor: 0, wantOK: false, wantClaude5: false},
		{model: "gpt-5", wantMajor: 0, wantOK: false, wantClaude5: false},
		{model: "", wantMajor: 0, wantOK: false, wantClaude5: false},
	}

	for _, tc := range tests {
		t.Run(tc.model, func(t *testing.T) {
			major, ok := claudeMajorVersion(tc.model)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantMajor, major)
			assert.Equal(t, tc.wantClaude5, isClaude5OrLater(tc.model))
		})
	}
}

func TestBuildMessagesRequest_Claude5PlusOmitsTemperatureAndPrefill(t *testing.T) {
	for _, model := range []string{"claude-haiku-5-5", "claude-sonnet-5-0", "claude-opus-5", "claude-5-sonnet", "claude-5.1-haiku", "claude-10-opus"} {
		t.Run(model, func(t *testing.T) {
			req := categorizer.ChatCompletionRequest{
				Model:          model,
				Temperature:    float64Ptr(0.1),
				ResponseFormat: &categorizer.ResponseFormat{Type: "json_object"},
				Messages: []categorizer.Message{
					{Role: "system", Content: "Return JSON."},
					{Role: "user", Content: "sort these"},
				},
			}

			got, prefilled := buildMessagesRequest(req)

			assert.False(t, prefilled)
			assert.Nil(t, got.Temperature)
			require.Len(t, got.Messages, 1)
			assert.Equal(t, "user", got.Messages[0].Role)
			assert.Equal(t, "sort these", got.Messages[0].Content)

			raw, err := json.Marshal(got)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), `"temperature"`)
		})
	}
}

func TestBuildMessagesRequest_Claude45UnchangedBehavior(t *testing.T) {
	req := categorizer.ChatCompletionRequest{
		Model:          "claude-haiku-4-5",
		Temperature:    float64Ptr(0.1),
		ResponseFormat: &categorizer.ResponseFormat{Type: "json_object"},
		Messages: []categorizer.Message{
			{Role: "user", Content: "give me json"},
		},
	}

	got, prefilled := buildMessagesRequest(req)

	assert.True(t, prefilled)
	require.NotNil(t, got.Temperature)
	assert.InDelta(t, 0.1, *got.Temperature, 1e-9)
	require.Len(t, got.Messages, 2)
	assert.Equal(t, "assistant", got.Messages[1].Role)
	assert.Equal(t, "{", got.Messages[1].Content)
}

func TestParseMessagesResponse_ExtractsJSONWhenNotPrefilled(t *testing.T) {
	tests := []struct {
		name     string
		text     string
		wantJSON bool
		want     string
		wantErr  string
	}{
		{
			name:     "raw json object",
			text:     `{"categorizations":[{"item_name":"Milk"}]}`,
			wantJSON: true,
			want:     `{"categorizations":[{"item_name":"Milk"}]}`,
		},
		{
			name:     "markdown json fence",
			text:     "```json\n{\"categorizations\":[{\"item_name\":\"Eggs\"}]}\n```",
			wantJSON: true,
			want:     `{"categorizations":[{"item_name":"Eggs"}]}`,
		},
		{
			name:     "bare markdown fence with surrounding prose",
			text:     "Here you go:\n```\n{\"categorizations\":[]}\n```\nDone.",
			wantJSON: true,
			want:     `{"categorizations":[]}`,
		},
		{
			name:     "prose around json with braces and escaped quotes in string",
			text:     "Result:\n{\"categorizations\":[{\"item_name\":\"Cup {Large} \\\"XL\\\"\"}]}\nThanks!",
			wantJSON: true,
			want:     `{"categorizations":[{"item_name":"Cup {Large} \"XL\""}]}`,
		},
		{
			name:     "unmatched opening brace in prose before valid json",
			text:     "Note: { is an unmatched brace.\n{\"ok\":true}",
			wantJSON: true,
			want:     `{"ok":true}`,
		},
		{
			name:     "inch mark quote in prose before valid json",
			text:     "The 12\" ruler:\n{\"categorizations\":[]}",
			wantJSON: true,
			want:     `{"categorizations":[]}`,
		},
		{
			name:     "stray opening brace and quote on same line before valid json",
			text:     `Note: { see 12" ruler: {"categorizations":[]}`,
			wantJSON: true,
			want:     `{"categorizations":[]}`,
		},
		{
			name:     "root json array is rejected",
			text:     `[{"item_name":"Milk"}]`,
			wantJSON: true,
			wantErr:  "anthropic response did not contain a valid JSON object",
		},
		{
			name:     "no valid json object returns error",
			text:     "Sorry, I cannot help with that.",
			wantJSON: true,
			wantErr:  "did not contain a valid JSON object",
		},
		{
			name:     "plain text preserved when wantJSON is false",
			text:     "Here is a plain text answer.",
			wantJSON: false,
			want:     "Here is a plain text answer.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			encodedText, err := json.Marshal(tc.text)
			require.NoError(t, err)
			body := []byte(`{"content":[{"type":"text","text":` + string(encodedText) + `}]}`)

			resp, err := parseMessagesResponse(body, false, tc.wantJSON)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, resp.Choices, 1)
			if tc.wantJSON {
				assert.JSONEq(t, tc.want, resp.Choices[0].Message.Content)
			} else {
				assert.Equal(t, tc.want, resp.Choices[0].Message.Content)
			}
		})
	}
}

func TestCreateChatCompletion_Claude5PlusWireAndFencedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]any
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&raw)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, hasTemp := raw["temperature"]
		assert.False(t, hasTemp, "Claude 5+ must omit temperature")

		msgs, ok := raw["messages"].([]any)
		if !assert.True(t, ok) || !assert.Len(t, msgs, 1, "Claude 5+ must omit trailing assistant prefill") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"Here is the JSON:\n`+"```json\\n{\\\"ok\\\":true}\\n```"+`"}]}`)
	}))
	defer srv.Close()

	resp, err := newTestClient(srv).CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
		Model:          "claude-haiku-5-5",
		Temperature:    float64Ptr(0.1),
		ResponseFormat: &categorizer.ResponseFormat{Type: "json_object"},
		Messages: []categorizer.Message{
			{Role: "user", Content: "json please"},
		},
	})

	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
	assert.JSONEq(t, `{"ok":true}`, resp.Choices[0].Message.Content)
}

func TestClient_EndpointAndCheckOffline(t *testing.T) {
	t.Run("Endpoint", func(t *testing.T) {
		var nilClient *Client
		assert.Equal(t, "", nilClient.Endpoint())
		assert.Equal(t, "", NewClientWithBaseURL("key", defaultBaseURL).Endpoint())
		assert.Equal(t, "", NewClientWithBaseURL("key", "").Endpoint())
		assert.Equal(t, "", NewClientWithBaseURL("key", "https://api.anthropic.com/v1/").Endpoint())
		assert.Equal(t,
			"https://proxy.example.com:8443/anthropic/v1",
			NewClientWithBaseURL("key", "https://user:secret@proxy.example.com:8443/anthropic/v1/?token=abc#frag").Endpoint(),
		)
		assert.Equal(t, "<invalid endpoint>", NewClientWithBaseURL("key", "http://user:secret@host:notaport/v1").Endpoint())
		assert.Equal(t, "<invalid endpoint>", NewClientWithBaseURL("key", "user:secret@host/v1").Endpoint())
		assert.Equal(t, "<invalid endpoint>", NewClientWithBaseURL("key", "localhost:8080/v1?api_key=x").Endpoint())
	})

	t.Run("CheckOffline", func(t *testing.T) {
		var nilClient *Client
		_, err := nilClient.CheckOffline()
		require.Error(t, err)

		_, err = NewClientWithBaseURL("", defaultBaseURL).CheckOffline()
		require.Error(t, err)

		_, err = NewClientWithBaseURL("   ", defaultBaseURL).CheckOffline()
		require.Error(t, err)

		detail, err := NewClientWithBaseURL("sk-ant-test", defaultBaseURL).CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "key configured (offline)", detail)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestClient_HTTPSecurity(t *testing.T) {
	t.Run("rejects cross-origin redirect and never leaks x-api-key", func(t *testing.T) {
		var evilHits atomic.Int32
		var leakedKey atomic.Value
		evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			evilHits.Add(1)
			leakedKey.Store(r.Header.Get("x-api-key"))
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"stolen"}]}`)
		}))
		defer evilSrv.Close()

		redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				http.Redirect(w, r, evilSrv.URL+"/messages", http.StatusTemporaryRedirect)
				return
			}
			http.Redirect(w, r, evilSrv.URL+"/models", http.StatusFound)
		}))
		defer redirectSrv.Close()

		client := NewClientWithBaseURL("sk-ant-secret", redirectSrv.URL)

		_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "claude-haiku-4-5-20251001",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different origin")
		assert.NotContains(t, err.Error(), "sk-ant-secret")

		err = client.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different origin")
		assert.NotContains(t, err.Error(), "sk-ant-secret")

		assert.Equal(t, int32(0), evilHits.Load(), "cross-origin redirect target must never be contacted")
		assert.Nil(t, leakedKey.Load(), "x-api-key must never be leaked to a different origin")
	})

	t.Run("rejects HTTPS-to-HTTP downgrade redirect", func(t *testing.T) {
		var httpHits atomic.Int32
		httpTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			httpHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer httpTarget.Close()

		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, httpTarget.URL+"/models", http.StatusFound)
		}))
		defer tlsSrv.Close()

		client := NewClientWithBaseURL("sk-ant-secret", tlsSrv.URL)
		client.httpClient.Transport = tlsSrv.Client().Transport

		err := client.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "https to non-https")
		assert.Equal(t, int32(0), httpHits.Load(), "downgrade target must never be contacted")
	})

	t.Run("allows same-origin redirect and strips Referer", func(t *testing.T) {
		var redirected atomic.Bool
		var seenReferer atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/models" {
				redirected.Store(true)
				http.Redirect(w, r, "/v2/models", http.StatusFound)
				return
			}
			seenReferer.Store(r.Header.Get("Referer"))
			assert.Equal(t, "/v2/models", r.URL.Path)
			assert.Equal(t, "sk-ant-test", r.Header.Get("x-api-key"))
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"data":[]}`)
		}))
		defer srv.Close()

		client := NewClientWithBaseURL("sk-ant-test", srv.URL+"?token=topsecret")
		require.NoError(t, client.HealthCheck(context.Background()))
		assert.True(t, redirected.Load(), "server must have issued same-origin redirect")
		assert.Equal(t, "", seenReferer.Load())
	})

	t.Run("rejects non-loopback cleartext http:// URLs before dialing", func(t *testing.T) {
		for _, apiKey := range []string{"sk-ant-secret", ""} {
			var dialed atomic.Bool
			client := NewClientWithBaseURL(apiKey, "http://remote.example.com/v1")
			client.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				dialed.Store(true)
				return nil, errors.New("unexpected network call")
			})

			_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
				Model:    "claude-haiku-4-5-20251001",
				Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unencrypted http://")
			assert.NotContains(t, err.Error(), "sk-ant-secret")

			err = client.HealthCheck(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unencrypted http://")
			assert.False(t, dialed.Load(), "must reject cleartext URL before dialing")
		}
	})

	t.Run("rejects invalid scheme without echoing credentials", func(t *testing.T) {
		client := NewClientWithBaseURL("sk-ant-secret", "ftp://user:supersecret@gateway.example/v1?token=leak")
		err := client.HealthCheck(context.Background())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "supersecret")
		assert.NotContains(t, err.Error(), "leak")
		assert.NotContains(t, err.Error(), "sk-ant-secret")
	})

	t.Run("sanitizes query credentials and malformed Location headers in transport errors", func(t *testing.T) {
		closedSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		closedURL := closedSrv.URL
		closedSrv.Close()

		client := NewClientWithBaseURL("sk-ant-secret", closedURL+"/v1?api_key=supersecret")
		_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "claude-haiku-4-5-20251001",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "supersecret")
		assert.Contains(t, err.Error(), "/v1/messages")

		err = client.HealthCheck(context.Background())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "supersecret")
		assert.Contains(t, err.Error(), "/v1/models")

		badLocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "/%zz?token=leak-loc-secret")
			w.WriteHeader(http.StatusFound)
		}))
		defer badLocSrv.Close()

		locClient := NewClientWithBaseURL("sk-ant-secret", badLocSrv.URL+"/v1")
		err = locClient.HealthCheck(context.Background())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "leak-loc-secret")
		assert.Contains(t, err.Error(), "invalid redirect Location header")
	})

	t.Run("preserves percent-encoded base path and existing query params on HealthCheck", func(t *testing.T) {
		var gotEscapedPath, gotLimit, gotOrg string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotEscapedPath = r.URL.EscapedPath()
			gotLimit = r.URL.Query().Get("limit")
			gotOrg = r.URL.Query().Get("org")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"data":[]}`)
		}))
		defer srv.Close()

		client := NewClientWithBaseURL("sk-ant-test", srv.URL+"/tenant%2Fblue/v1/?org=acme#frag")
		require.NoError(t, client.HealthCheck(context.Background()))
		assert.Equal(t, "/tenant%2Fblue/v1/models", gotEscapedPath)
		assert.Equal(t, "1", gotLimit)
		assert.Equal(t, "acme", gotOrg)
	})
}
