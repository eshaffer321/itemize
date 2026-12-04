package llmretry

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"syscall"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestDo_DefaultRetriesTransientAndReturnsValue(t *testing.T) {
	var calls int
	res, err := Do(context.Background(), discardLogger(), func(_ context.Context) (string, error) {
		calls++
		if calls == 1 {
			return "", io.EOF
		}
		return "ok", nil
	})
	require.NoError(t, err)
	assert.Equal(t, "ok", res)
	assert.Equal(t, 2, calls)
}

func TestDoWithOptions_Terminal429NeverRetries(t *testing.T) {
	for _, code := range []string{"insufficient_quota", "credit_balance_exhausted", "daily_limit_exceeded"} {
		t.Run(code, func(t *testing.T) {
			var calls int
			opts := DefaultOptions()
			opts.Sleep = func(_ context.Context, _ time.Duration) error {
				t.Fatal("sleep must not be called on terminal 429")
				return nil
			}
			_, err := DoWithOptions(context.Background(), discardLogger(), opts, func(_ context.Context) (string, error) {
				calls++
				return "", &llmerr.APIError{
					Provider:   "OpenAI",
					StatusCode: http.StatusTooManyRequests,
					Code:       code,
					Message:    "429 quota exhausted",
				}
			})
			require.Error(t, err)
			assert.Equal(t, 1, calls)
			assert.NotContains(t, err.Error(), "after 3 attempts")
		})
	}
}

func TestDoWithOptions_HonorsAndClampsRetryAfter(t *testing.T) {
	var sleeps []time.Duration
	var calls int
	opts := DefaultOptions()
	opts.MaxAttempts = 4
	opts.Sleep = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}

	res, err := DoWithOptions(context.Background(), discardLogger(), opts, func(_ context.Context) (int, error) {
		calls++
		switch calls {
		case 1:
			return 0, &llmerr.APIError{StatusCode: 429, RetryAfter: 3 * time.Second}
		case 2:
			return 0, &llmerr.APIError{StatusCode: 429, RetryAfter: 120 * time.Second}
		default:
			return 42, nil
		}
	})
	require.NoError(t, err)
	assert.Equal(t, 42, res)
	assert.Equal(t, []time.Duration{3 * time.Second, 60 * time.Second}, sleeps)
}

func TestDoWithOptions_ExponentialBackoffAndExhaustion(t *testing.T) {
	var sleeps []time.Duration
	var calls int
	opts := DefaultOptions()
	opts.MaxAttempts = 5
	opts.Sleep = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}

	_, err := DoWithOptions(context.Background(), discardLogger(), opts, func(_ context.Context) (string, error) {
		calls++
		return "", &llmerr.APIError{StatusCode: 529, Message: "overloaded"}
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "after 5 attempts")
	assert.Equal(t, 5, calls)
	assert.Equal(t, []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}, sleeps)
}

func TestDoWithOptions_ContextCancellationAndErrors(t *testing.T) {
	t.Run("pre-canceled context makes zero calls", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var calls int
		_, err := Do(ctx, discardLogger(), func(_ context.Context) (int, error) {
			calls++
			return 1, nil
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 0, calls)
	})

	t.Run("context canceled during backoff aborts immediately", func(t *testing.T) {
		var calls, sleepCalls int
		ctx, cancel := context.WithCancel(context.Background())

		opts := DefaultOptions()
		opts.BaseDelay = 30 * time.Second
		opts.MaxDelay = 30 * time.Second
		opts.Sleep = func(sleepCtx context.Context, d time.Duration) error {
			sleepCalls++
			cancel()
			return SleepWithContext(sleepCtx, d)
		}

		start := time.Now()
		_, err := DoWithOptions(ctx, discardLogger(), opts, func(_ context.Context) (int, error) {
			calls++
			return 0, syscall.ECONNRESET
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Less(t, time.Since(start), 2*time.Second)
		assert.Equal(t, 1, calls)
		assert.Equal(t, 1, sleepCalls)
	})

	t.Run("nil fn returns error", func(t *testing.T) {
		_, err := Do[int](context.Background(), nil, nil)
		require.Error(t, err)
	})

	t.Run("does not infer retryable status codes from arbitrary error text such as port 5000", func(t *testing.T) {
		var calls int
		opts := DefaultOptions()
		opts.Sleep = func(_ context.Context, _ time.Duration) error {
			t.Fatal("sleep must not be called for non-retryable TLS error mentioning port 5000")
			return nil
		}
		_, err := DoWithOptions(context.Background(), discardLogger(), opts, func(_ context.Context) (int, error) {
			calls++
			return 0, errors.New(`Post "https://localhost:5000/v1/decisions": tls: failed to verify certificate`)
		})
		require.Error(t, err)
		assert.Equal(t, 1, calls)
	})

	t.Run("in-flight caller context cancel does not retry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var calls int
		_, err := Do(ctx, discardLogger(), func(_ context.Context) (int, error) {
			calls++
			cancel()
			return 0, errors.New("503 service unavailable")
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, calls)
	})
}
