// Package llmretry provides context-aware exponential backoff retries for
// individual HTTP LLM requests without importing adapter-specific packages.
package llmretry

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
)

const (
	// DefaultMaxAttempts is the default total attempts (1 initial + 2 retries).
	DefaultMaxAttempts = 3
	// DefaultBaseDelay is the initial backoff delay before the first retry.
	DefaultBaseDelay = 1 * time.Second
	// DefaultMaxDelay caps exponential backoff between retries.
	DefaultMaxDelay = 8 * time.Second
	// DefaultMaxRetryAfter caps provider-supplied Retry-After delays.
	DefaultMaxRetryAfter = 60 * time.Second
)

// Options configures retry attempts, backoff delays, and sleep behavior.
type Options struct {
	MaxAttempts   int
	BaseDelay     time.Duration
	MaxDelay      time.Duration
	MaxRetryAfter time.Duration
	Sleep         func(context.Context, time.Duration) error
}

// DefaultOptions returns standard retry settings for transient LLM requests.
func DefaultOptions() Options {
	return Options{
		MaxAttempts:   DefaultMaxAttempts,
		BaseDelay:     DefaultBaseDelay,
		MaxDelay:      DefaultMaxDelay,
		MaxRetryAfter: DefaultMaxRetryAfter,
		Sleep:         SleepWithContext,
	}
}

// Do executes fn with default bounded, context-aware retries on transient LLM errors.
func Do[T any](ctx context.Context, logger *slog.Logger, fn func(context.Context) (T, error)) (T, error) {
	return DoWithOptions(ctx, logger, DefaultOptions(), fn)
}

// DoWithOptions executes fn with the supplied retry configuration.
func DoWithOptions[T any](ctx context.Context, logger *slog.Logger, opts Options, fn func(context.Context) (T, error)) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if fn == nil {
		return zero, errors.New("llmretry: fn is nil")
	}
	if logger == nil {
		logger = slog.Default()
	}

	maxAttempts := opts.MaxAttempts
	if maxAttempts < 1 {
		maxAttempts = DefaultMaxAttempts
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = SleepWithContext
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		res, err := fn(ctx)
		if err == nil {
			return res, nil
		}

		// Never retry if the caller's own context has ended.
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(err, ctxErr) {
				return zero, err
			}
			return zero, fmt.Errorf("%w: %w", ctxErr, err)
		}

		if !IsRetryable(err) {
			return zero, err
		}

		if attempt == maxAttempts {
			return zero, fmt.Errorf("%w after %d attempts", err, maxAttempts)
		}

		delay := retryDelay(attempt, err, opts)
		logger.Warn("LLM request failed; retrying",
			"attempt", attempt,
			"max_attempts", maxAttempts,
			"delay", delay,
			"error", err,
		)

		if sleepErr := sleepFn(ctx, delay); sleepErr != nil {
			return zero, fmt.Errorf("LLM retry aborted: %w", sleepErr)
		}
	}

	return zero, nil
}

func retryDelay(attempt int, err error, opts Options) time.Duration {
	delay := opts.BaseDelay
	if delay <= 0 {
		delay = DefaultBaseDelay
	}
	maxDelay := opts.MaxDelay
	if maxDelay <= 0 {
		maxDelay = DefaultMaxDelay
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
		maxRA := opts.MaxRetryAfter
		if maxRA <= 0 {
			maxRA = DefaultMaxRetryAfter
		}
		if delay > maxRA {
			delay = maxRA
		}
	}

	return delay
}

// IsRetryable reports whether err represents a transient LLM request failure.
func IsRetryable(err error) bool {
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
		strings.Contains(lower, "too many requests")
}

// SleepWithContext sleeps for d unless ctx is canceled first.
func SleepWithContext(ctx context.Context, d time.Duration) error {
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
