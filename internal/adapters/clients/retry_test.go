package clients

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	anthropicclient "github.com/eshaffer321/itemize/internal/adapters/clients/anthropic"
	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	openaiclient "github.com/eshaffer321/itemize/internal/adapters/clients/openai"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

type funcChatClient struct {
	fn func(ctx context.Context, req categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error)
}

func (s *funcChatClient) CreateChatCompletion(ctx context.Context, req categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
	return s.fn(ctx, req)
}

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "i/o timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return true }

var _ net.Error = timeoutNetError{}

func okChatResponse() *categorizer.ChatCompletionResponse {
	return &categorizer.ChatCompletionResponse{
		Choices: []categorizer.Choice{
			{Message: categorizer.Message{Role: "assistant", Content: `{"categorizations":[]}`}},
		},
	}
}

func TestRetryingChatClient_RetriesStructuredStatusesAndSucceeds(t *testing.T) {
	statuses := []int{429, 500, 502, 503, 504, 529}
	for _, status := range statuses {
		t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
			var calls int
			var sleeps []time.Duration

			inner := &funcChatClient{fn: func(_ context.Context, _ categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
				calls++
				if calls == 1 {
					return nil, &llmerr.APIError{
						Provider:   "test",
						StatusCode: status,
						Message:    "transient failure",
					}
				}
				return okChatResponse(), nil
			}}

			client := NewRetryingChatClient(inner, discardLogger())
			client.sleep = func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				return nil
			}

			resp, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{Model: "m"})
			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.Equal(t, 2, calls)
			assert.Equal(t, []time.Duration{1 * time.Second}, sleeps)
		})
	}
}

func TestRetryingChatClient_HonorsAndClampsRetryAfter(t *testing.T) {
	t.Run("honors Retry-After over exponential backoff", func(t *testing.T) {
		var calls int
		var sleeps []time.Duration

		inner := &funcChatClient{fn: func(_ context.Context, _ categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
			calls++
			if calls == 1 {
				return nil, &llmerr.APIError{
					Provider:   "OpenAI",
					StatusCode: http.StatusTooManyRequests,
					Message:    "slow down",
					RetryAfter: 3 * time.Second,
				}
			}
			return okChatResponse(), nil
		}}

		client := NewRetryingChatClient(inner, discardLogger())
		client.sleep = func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}

		_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{Model: "m"})
		require.NoError(t, err)
		assert.Equal(t, []time.Duration{3 * time.Second}, sleeps)
	})

	t.Run("clamps excessive Retry-After to maxRetryAfter", func(t *testing.T) {
		var calls int
		var sleeps []time.Duration

		inner := &funcChatClient{fn: func(_ context.Context, _ categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
			calls++
			if calls == 1 {
				return nil, &llmerr.APIError{
					Provider:   "OpenAI",
					StatusCode: http.StatusTooManyRequests,
					Message:    "slow down",
					RetryAfter: 120 * time.Second,
				}
			}
			return okChatResponse(), nil
		}}

		client := NewRetryingChatClient(inner, discardLogger())
		client.sleep = func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}

		_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{Model: "m"})
		require.NoError(t, err)
		assert.Equal(t, []time.Duration{60 * time.Second}, sleeps)
	})
}

func TestRetryingChatClient_ExponentialBackoffCappedAtMaxDelay(t *testing.T) {
	var calls int
	var sleeps []time.Duration

	inner := &funcChatClient{fn: func(_ context.Context, _ categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
		calls++
		return nil, &llmerr.APIError{StatusCode: 529, Message: "overloaded"}
	}}

	client := NewRetryingChatClient(inner, discardLogger())
	client.maxAttempts = 5
	client.sleep = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}

	_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{Model: "m"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "after 5 attempts")
	assert.Equal(t, 5, calls)
	assert.Equal(t, []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}, sleeps)
}

func TestRetryingChatClient_RetriesTransientNetworkAndOpaqueErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "per-request deadline exceeded", err: context.DeadlineExceeded},
		{name: "net timeout", err: timeoutNetError{}},
		{name: "eof", err: io.EOF},
		{name: "unexpected eof", err: io.ErrUnexpectedEOF},
		{name: "econnreset", err: syscall.ECONNRESET},
		{name: "econnrefused", err: syscall.ECONNREFUSED},
		{name: "opaque connection reset", err: errors.New("read tcp: connection reset by peer")},
		{name: "opaque temporary failure", err: errors.New("temporary failure in upstream")},
		{name: "opaque overloaded", err: errors.New("server overloaded")},
		{name: "opaque too many requests", err: errors.New("too many requests")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			inner := &funcChatClient{fn: func(_ context.Context, _ categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
				calls++
				if calls == 1 {
					return nil, tc.err
				}
				return okChatResponse(), nil
			}}

			client := NewRetryingChatClient(inner, discardLogger())
			client.sleep = func(_ context.Context, _ time.Duration) error { return nil }

			resp, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{Model: "m"})
			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.Equal(t, 2, calls)
		})
	}
}

func TestRetryingChatClient_DoesNotRetryNonRetryableAPIErrors(t *testing.T) {
	cases := []struct {
		name string
		err  *llmerr.APIError
	}{
		{
			name: "400 with 500 in message",
			err: &llmerr.APIError{
				Provider:   "OpenAI",
				StatusCode: http.StatusBadRequest,
				Message:    "max_tokens must be <= 500",
			},
		},
		{
			name: "401 unauthorized",
			err: &llmerr.APIError{
				Provider:   "anthropic",
				StatusCode: http.StatusUnauthorized,
				Message:    "invalid x-api-key",
			},
		},
		{
			name: "403 forbidden",
			err: &llmerr.APIError{
				Provider:   "OpenAI",
				StatusCode: http.StatusForbidden,
				Message:    "forbidden",
			},
		},
		{
			name: "404 not found",
			err: &llmerr.APIError{
				Provider:   "OpenAI",
				StatusCode: http.StatusNotFound,
				Message:    "model not found",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			inner := &funcChatClient{fn: func(_ context.Context, _ categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
				calls++
				return nil, tc.err
			}}

			client := NewRetryingChatClient(inner, discardLogger())
			client.sleep = func(_ context.Context, _ time.Duration) error {
				t.Fatal("sleep should not be called on non-retryable error")
				return nil
			}

			_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{Model: "m"})
			require.Error(t, err)
			assert.Equal(t, 1, calls)
			assert.NotContains(t, err.Error(), "after 3 attempts")
		})
	}
}

func TestRetryingChatClient_ExhaustsRetries(t *testing.T) {
	var calls int
	var sleeps []time.Duration

	inner := &funcChatClient{fn: func(_ context.Context, _ categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
		calls++
		return nil, &llmerr.APIError{Provider: "OpenAI", StatusCode: 429, Message: "rate limit"}
	}}

	client := NewRetryingChatClient(inner, discardLogger())
	client.sleep = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}

	_, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{Model: "m"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "after 3 attempts")
	assert.Equal(t, 3, calls)
	assert.Equal(t, []time.Duration{1 * time.Second, 2 * time.Second}, sleeps)
}

func TestRetryingChatClient_ContextCancellationAbortsBackoffImmediately(t *testing.T) {
	var calls atomic.Int32

	inner := &funcChatClient{fn: func(_ context.Context, _ categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
		calls.Add(1)
		return nil, &llmerr.APIError{Provider: "OpenAI", StatusCode: http.StatusTooManyRequests, Message: "rate limit"}
	}}

	client := NewRetryingChatClient(inner, discardLogger())
	client.baseDelay = 30 * time.Second
	client.maxDelay = 30 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err := client.CreateChatCompletion(ctx, categorizer.ChatCompletionRequest{Model: "m"})
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Less(t, elapsed, 500*time.Millisecond)
	assert.Equal(t, int32(1), calls.Load())
}

func TestRetryingChatClient_PreCanceledAndInFlightCallerContext(t *testing.T) {
	t.Run("pre-canceled context makes zero calls", func(t *testing.T) {
		var calls int
		inner := &funcChatClient{fn: func(_ context.Context, _ categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
			calls++
			return okChatResponse(), nil
		}}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		client := NewRetryingChatClient(inner, discardLogger())
		_, err := client.CreateChatCompletion(ctx, categorizer.ChatCompletionRequest{Model: "m"})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 0, calls)
	})

	t.Run("caller context canceled during attempt does not retry", func(t *testing.T) {
		var calls int
		ctx, cancel := context.WithCancel(context.Background())

		inner := &funcChatClient{fn: func(_ context.Context, _ categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
			calls++
			cancel()
			return nil, errors.New("request failed because 503")
		}}

		client := NewRetryingChatClient(inner, discardLogger())
		client.sleep = func(_ context.Context, _ time.Duration) error {
			t.Fatal("sleep must not be called when caller context is done")
			return nil
		}

		_, err := client.CreateChatCompletion(ctx, categorizer.ChatCompletionRequest{Model: "m"})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, calls)
	})
}

func TestRetryingChatClient_EndToEndWithHTTPAdapters(t *testing.T) {
	t.Run("OpenAI 429 with Retry-After then 200", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if attempts.Add(1) == 1 {
				w.Header().Set("Retry-After", "2")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"message":"rate limited","type":"requests","code":"rate_limit_exceeded"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{\"categorizations\":[]}"}}]}`)
		}))
		defer srv.Close()

		raw := openaiclient.NewClientWithBaseURL("test-key", srv.URL)
		var sleeps []time.Duration
		client := NewRetryingChatClient(raw, discardLogger())
		client.sleep = func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}

		resp, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "gpt-test",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.NoError(t, err)
		require.Len(t, resp.Choices, 1)
		assert.Equal(t, int32(2), attempts.Load())
		assert.Equal(t, []time.Duration{2 * time.Second}, sleeps)
	})

	t.Run("Anthropic 529 with Retry-After then 200", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if attempts.Add(1) == 1 {
				w.Header().Set("Retry-After", "4")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(529)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"{\"categorizations\":[]}"}]}`)
		}))
		defer srv.Close()

		raw := anthropicclient.NewClientWithBaseURL("test-key", srv.URL)
		var sleeps []time.Duration
		client := NewRetryingChatClient(raw, discardLogger())
		client.sleep = func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		}

		resp, err := client.CreateChatCompletion(context.Background(), categorizer.ChatCompletionRequest{
			Model:    "claude-haiku-4-5",
			Messages: []categorizer.Message{{Role: "user", Content: "hi"}},
		})
		require.NoError(t, err)
		require.Len(t, resp.Choices, 1)
		assert.Equal(t, int32(2), attempts.Load())
		assert.Equal(t, []time.Duration{4 * time.Second}, sleeps)
	})
}
