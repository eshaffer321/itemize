package openai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

func TestBuildResponsesRequest(t *testing.T) {
	t.Run("extracts system and developer instructions, sets store=false stream=true, omits temperature", func(t *testing.T) {
		temp := 0.2
		req := categorizer.ChatCompletionRequest{
			Model:          "gpt-5-mini",
			Temperature:    &temp,
			ResponseFormat: &categorizer.ResponseFormat{Type: "json_object"},
			Messages: []categorizer.Message{
				{Role: "system", Content: "System instructions"},
				{Role: "developer", Content: "Developer guardrails"},
				{Role: "user", Content: "Categorize Milk"},
				{Role: "assistant", Content: `{"categorizations":[]}`},
			},
		}

		out, err := buildResponsesRequest(req, "")
		require.NoError(t, err)
		assert.Equal(t, "gpt-5-mini", out.Model)
		assert.False(t, out.Store)
		assert.True(t, out.Stream)
		assert.Equal(t, "System instructions\n\nDeveloper guardrails", out.Instructions)
		require.Len(t, out.Input, 2)
		assert.Equal(t, responsesInputMessage{Role: "user", Content: "Categorize Milk"}, out.Input[0])
		assert.Equal(t, responsesInputMessage{Role: "assistant", Content: `{"categorizations":[]}`}, out.Input[1])
		require.NotNil(t, out.Text)
		require.NotNil(t, out.Text.Format)
		assert.Equal(t, "json_object", out.Text.Format.Type)
		require.NotNil(t, out.Reasoning)
		assert.Equal(t, "low", out.Reasoning.Effort)
	})

	t.Run("non-reasoning model omits reasoning effort unless explicitly set", func(t *testing.T) {
		out, err := buildResponsesRequest(categorizer.ChatCompletionRequest{
			Model:    "gpt-4o-mini",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		}, "")
		require.NoError(t, err)
		assert.Nil(t, out.Reasoning)

		effort := "medium"
		outExplicit, err := buildResponsesRequest(categorizer.ChatCompletionRequest{
			Model:           "gpt-4o-mini",
			ReasoningEffort: &effort,
			Messages:        []categorizer.Message{{Role: "user", Content: "hi"}},
		}, "")
		require.NoError(t, err)
		require.NotNil(t, outExplicit.Reasoning)
		assert.Equal(t, "medium", outExplicit.Reasoning.Effort)
	})

	t.Run("uses default model fallback and rejects empty model", func(t *testing.T) {
		out, err := buildResponsesRequest(categorizer.ChatCompletionRequest{
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		}, "gpt-6-luna")
		require.NoError(t, err)
		assert.Equal(t, "gpt-6-luna", out.Model)

		_, err = buildResponsesRequest(categorizer.ChatCompletionRequest{}, "")
		require.Error(t, err)
	})
}

func TestParseResponsesSSE(t *testing.T) {
	t.Run("reassembles multi-chunk deltas ignoring comments blank lines and DONE", func(t *testing.T) {
		stream := strings.Join([]string{
			": keep-alive",
			"",
			"event: response.created",
			`data: {"type":"response.created"}`,
			"",
			`data: {"type":"response.output_text.delta","delta":"{\"cat"}`,
			"",
			`data: {"type":"response.output_text.delta","delta":"egorizations\":[1]}"}`,
			"",
			`data: {"type":"response.output_text.done","text":"ignored-when-deltas-present"}`,
			"",
			`data: {"type":"response.completed","response":{"output":[]}}`,
			"",
			"data: [DONE]",
			"",
		}, "\n")

		got, err := parseResponsesSSE(strings.NewReader(stream))
		require.NoError(t, err)
		assert.Equal(t, `{"categorizations":[1]}`, got)
	})

	t.Run("falls back to output_text.done and response.completed when deltas absent", func(t *testing.T) {
		streamDone := strings.Join([]string{
			`data: {"type":"response.output_text.done","text":"from-done"}`,
			"",
			`data: {"type":"response.completed"}`,
			"",
		}, "\n")
		got, err := parseResponsesSSE(strings.NewReader(streamDone))
		require.NoError(t, err)
		assert.Equal(t, "from-done", got)

		streamCompleted := strings.Join([]string{
			`data: {"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"from-completed"}]}]}}`,
			"",
		}, "\n")
		got, err = parseResponsesSSE(strings.NewReader(streamCompleted))
		require.NoError(t, err)
		assert.Equal(t, "from-completed", got)
	})

	t.Run("handles chunks larger than 64KB", func(t *testing.T) {
		large := strings.Repeat("a", 80*1024)
		stream := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"" + large + "\"}\n\ndata: {\"type\":\"response.completed\"}\n\n"
		got, err := parseResponsesSSE(strings.NewReader(stream))
		require.NoError(t, err)
		assert.Len(t, got, 80*1024)
	})

	t.Run("maps response.failed usage limit to non-retryable 429 APIError", func(t *testing.T) {
		stream := strings.Join([]string{
			`data: {"type":"response.failed","response":{"error":{"message":"Weekly cap hit","type":"usage_limit","code":"subscription_sharing_usage_limit_exceeded"}}}`,
			"",
		}, "\n")
		_, err := parseResponsesSSE(strings.NewReader(stream))
		require.Error(t, err)
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
		assert.False(t, apiErr.IsRetryable())
		assert.Contains(t, apiErr.Message, "Weekly cap hit")
	})

	t.Run("maps response.incomplete and error event", func(t *testing.T) {
		incomplete := `data: {"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}` + "\n\n"
		_, err := parseResponsesSSE(strings.NewReader(incomplete))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "max_output_tokens")

		errEvent := `data: {"type":"error","error":{"message":"bad input","type":"invalid_request_error","code":"bad_input"}}` + "\n\n"
		_, err = parseResponsesSSE(strings.NewReader(errEvent))
		require.Error(t, err)
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, "bad input", apiErr.Message)
	})

	t.Run("premature EOF returns io.ErrUnexpectedEOF", func(t *testing.T) {
		stream := `data: {"type":"response.output_text.delta","delta":"partial"}` + "\n\n"
		_, err := parseResponsesSSE(strings.NewReader(stream))
		require.Error(t, err)
		assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
	})
}

func TestFetchSIWCModels_AndSelectDefault(t *testing.T) {
	t.Run("filters visibility == list and selects preferred economical slug", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "/v1/models", r.URL.Path)
			assert.Equal(t, "Bearer tok-123", r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"models": [
					{"slug": "internal-hidden", "display_name": "Hidden", "visibility": "hide"},
					{"slug": "gpt-5.4", "display_name": "GPT-5.4", "visibility": "list"},
					{"slug": "gpt-5.4-mini", "display_name": "GPT-5.4 mini", "visibility": "list"},
					{"slug": "gpt-5.4-mini", "display_name": "Duplicate", "visibility": "list"}
				]
			}`)
		}))
		defer srv.Close()

		models, err := FetchSIWCModels(context.Background(), srv.Client(), srv.URL+"/v1", "tok-123")
		require.NoError(t, err)
		require.Len(t, models, 2)
		assert.Equal(t, "gpt-5.4", models[0].Slug)
		assert.Equal(t, "gpt-5.4-mini", models[1].Slug)
		assert.Equal(t, "gpt-5.4-mini", SelectDefaultSIWCModel(models))
	})

	t.Run("tolerates standard OpenAI data array and surfaces detail errors", func(t *testing.T) {
		srvData := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"gpt-custom-1"}]}`)
		}))
		defer srvData.Close()

		models, err := FetchSIWCModels(context.Background(), srvData.Client(), srvData.URL+"/v1", "tok")
		require.NoError(t, err)
		require.Len(t, models, 1)
		assert.Equal(t, "gpt-custom-1", SelectDefaultSIWCModel(models))

		srvErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"detail":"subscription_sharing_user_not_eligible"}`)
		}))
		defer srvErr.Close()

		_, err = FetchSIWCModels(context.Background(), srvErr.Client(), srvErr.URL+"/v1", "tok")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "subscription_sharing_user_not_eligible")
	})

	t.Run("SelectDefaultSIWCModel handles empty and non-preferred fallback", func(t *testing.T) {
		assert.Equal(t, "", SelectDefaultSIWCModel(nil))
		assert.Equal(t, "custom-alpha", SelectDefaultSIWCModel([]SIWCModel{
			{Slug: "custom-alpha", Visibility: "list"},
			{Slug: "custom-beta", Visibility: "list"},
		}))
	})
}

func TestParseResponsesSSE_AndSIWCEndpointEdgeCases(t *testing.T) {
	t.Run("nil reader and malformed JSON return errors", func(t *testing.T) {
		_, err := parseResponsesSSE(nil)
		require.Error(t, err)

		_, err = parseResponsesSSE(strings.NewReader("data: {bad-json\n\n"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "parse responses SSE event")
	})

	t.Run("response.failed eligibility maps to 403 and error event top-level fields map cleanly", func(t *testing.T) {
		stream403 := `data: {"type":"response.failed","response":{"error":{"message":"Not eligible","code":"subscription_sharing_user_not_eligible"}}}` + "\n\n"
		_, err := parseResponsesSSE(strings.NewReader(stream403))
		require.Error(t, err)
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, http.StatusForbidden, apiErr.StatusCode)

		streamTop := `data: {"type":"error","message":"top failure","code":"bad_request"}` + "\n\n"
		_, err = parseResponsesSSE(strings.NewReader(streamTop))
		require.Error(t, err)
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, "top failure", apiErr.Message)
		assert.Equal(t, "bad_request", apiErr.Code)
	})

	t.Run("siwcEndpointURL validates schemes and loopback vs remote http", func(t *testing.T) {
		u, err := siwcEndpointURL("", "/models", true)
		require.NoError(t, err)
		assert.Equal(t, DefaultBaseURL+"/models", u)

		_, err = siwcEndpointURL("://bad", "/models", false)
		require.Error(t, err)

		_, err = siwcEndpointURL("http://remote.example.com/v1", "/models", true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unencrypted http://")

		_, err = siwcEndpointURL("http://remote.example.com/v1", "/models", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unencrypted http://")
	})

	t.Run("returns immediately on response.completed even if subsequent Read errors", func(t *testing.T) {
		r := &completedThenErrorReader{
			payload: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"done-early\"}\n\ndata: {\"type\":\"response.completed\"}\n\n",
		}
		got, err := parseResponsesSSE(r)
		require.NoError(t, err)
		assert.Equal(t, "done-early", got)
	})
}

type completedThenErrorReader struct {
	payload string
	offset  int
}

func (r *completedThenErrorReader) Read(p []byte) (int, error) {
	if r.offset < len(r.payload) {
		n := copy(p, r.payload[r.offset:])
		r.offset += n
		return n, nil
	}
	return 0, io.ErrUnexpectedEOF
}
