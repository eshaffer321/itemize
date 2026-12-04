package clients

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/llmretry"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

// RetryingChatClient wraps a categorizer.ChatClient with context-aware
// exponential backoff retries on transient LLM errors (429, 500, 502, 503, 504,
// 529, and transient network/timeout failures) and respects Retry-After headers.
type RetryingChatClient struct {
	inner         categorizer.ChatClient
	logger        *slog.Logger
	maxAttempts   int
	baseDelay     time.Duration
	maxDelay      time.Duration
	maxRetryAfter time.Duration
	sleep         func(context.Context, time.Duration) error
}

// NewRetryingChatClient returns a RetryingChatClient decorating inner.
func NewRetryingChatClient(inner categorizer.ChatClient, logger *slog.Logger) *RetryingChatClient {
	if logger == nil {
		logger = slog.Default()
	}
	return &RetryingChatClient{
		inner:         inner,
		logger:        logger,
		maxAttempts:   llmretry.DefaultMaxAttempts,
		baseDelay:     llmretry.DefaultBaseDelay,
		maxDelay:      llmretry.DefaultMaxDelay,
		maxRetryAfter: llmretry.DefaultMaxRetryAfter,
		sleep:         llmretry.SleepWithContext,
	}
}

// Unwrap returns the wrapped ChatClient.
func (r *RetryingChatClient) Unwrap() categorizer.ChatClient {
	return r.inner
}

// CreateChatCompletion executes the chat completion with bounded, context-aware retries.
func (r *RetryingChatClient) CreateChatCompletion(ctx context.Context, req categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
	if r == nil || r.inner == nil {
		return nil, errors.New("retrying chat client: inner client is nil")
	}
	opts := llmretry.Options{
		MaxAttempts:   r.maxAttempts,
		BaseDelay:     r.baseDelay,
		MaxDelay:      r.maxDelay,
		MaxRetryAfter: r.maxRetryAfter,
		Sleep:         r.sleep,
	}
	return llmretry.DoWithOptions(ctx, r.logger, opts, func(callCtx context.Context) (*categorizer.ChatCompletionResponse, error) {
		return r.inner.CreateChatCompletion(callCtx, req)
	})
}
