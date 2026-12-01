package clients

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"syscall"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

const (
	defaultMaxAttempts   = 3
	defaultBaseDelay     = 1 * time.Second
	defaultMaxDelay      = 8 * time.Second
	defaultMaxRetryAfter = 60 * time.Second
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
		maxAttempts:   defaultMaxAttempts,
		baseDelay:     defaultBaseDelay,
		maxDelay:      defaultMaxDelay,
		maxRetryAfter: defaultMaxRetryAfter,
		sleep:         sleepWithContext,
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	maxAttempts := r.maxAttempts
	if maxAttempts < 1 {
		maxAttempts = defaultMaxAttempts
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		resp, err := r.inner.CreateChatCompletion(ctx, req)
		if err == nil {
			return resp, nil
		}

		// Never retry if the caller's own context has ended.
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(err, ctxErr) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %w", ctxErr, err)
		}

		if !isRetryableLLMError(err) {
			return nil, err
		}

		if attempt == maxAttempts {
			return nil, fmt.Errorf("%w after %d attempts", err, maxAttempts)
		}

		delay := r.retryDelay(attempt, err)
		r.logger.Warn("LLM request failed; retrying",
			"attempt", attempt,
			"max_attempts", maxAttempts,
			"delay", delay,
			"error", err,
		)

		if sleepErr := r.sleep(ctx, delay); sleepErr != nil {
			return nil, fmt.Errorf("LLM retry aborted: %w", sleepErr)
		}
	}

	return nil, nil
}

func (r *RetryingChatClient) retryDelay(attempt int, err error) time.Duration {
	delay := r.baseDelay
	if delay <= 0 {
		delay = defaultBaseDelay
	}
	maxDelay := r.maxDelay
	if maxDelay <= 0 {
		maxDelay = defaultMaxDelay
	}
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay >= maxDelay {
			delay = maxDelay
			break
		}
	}
	if delay > maxDelay {
		delay = maxDelay
	}

	var apiErr *llmerr.APIError
	if errors.As(err, &apiErr) && apiErr.RetryAfter > 0 {
		delay = apiErr.RetryAfter
		maxRA := r.maxRetryAfter
		if maxRA <= 0 {
			maxRA = defaultMaxRetryAfter
		}
		if delay > maxRA {
			delay = maxRA
		}
	}

	return delay
}

func isRetryableLLMError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}

	var apiErr *llmerr.APIError
	if errors.As(err, &apiErr) {
		return apiErr.IsRetryable()
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}

	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}

	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "timeout") ||
		strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "connection reset") ||
		strings.Contains(lower, "temporary failure") ||
		strings.Contains(lower, "overloaded") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "429") ||
		strings.Contains(lower, "500") ||
		strings.Contains(lower, "502") ||
		strings.Contains(lower, "503") ||
		strings.Contains(lower, "504") ||
		strings.Contains(lower, "529")
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
