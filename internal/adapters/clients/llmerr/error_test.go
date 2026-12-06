package llmerr

import (
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestAPIError_ErrorFormatting(t *testing.T) {
	t.Run("structured OpenAI error with type and code", func(t *testing.T) {
		err := &APIError{
			Provider:   "OpenAI",
			StatusCode: http.StatusTooManyRequests,
			Message:    "Rate limit reached",
			Type:       "requests",
			Code:       "rate_limit_exceeded",
		}
		got := err.Error()
		assert.Contains(t, got, "OpenAI API error")
		assert.Contains(t, got, "429")
		assert.Contains(t, got, "Rate limit reached")
		assert.Contains(t, got, "type: requests")
		assert.Contains(t, got, "code: rate_limit_exceeded")
	})

	t.Run("structured Anthropic error with type only", func(t *testing.T) {
		err := &APIError{
			Provider:   "anthropic",
			StatusCode: 529,
			Message:    "Overloaded",
			Type:       "overloaded_error",
		}
		got := err.Error()
		assert.Contains(t, got, "anthropic API error")
		assert.Contains(t, got, "529")
		assert.Contains(t, got, "Overloaded")
		assert.Contains(t, got, "type: overloaded_error")
		assert.NotContains(t, got, "code:")
	})

	t.Run("structured error with message only", func(t *testing.T) {
		err := &APIError{
			Provider:   "OpenAI",
			StatusCode: http.StatusInternalServerError,
			Message:    "Internal server error",
		}
		got := err.Error()
		assert.Equal(t, "OpenAI API error (status 500): Internal server error", got)
	})

	t.Run("opaque body error", func(t *testing.T) {
		err := &APIError{
			Provider:   "anthropic",
			StatusCode: http.StatusBadGateway,
			Body:       "upstream borked",
		}
		assert.Equal(t, "anthropic API returned status 502: upstream borked", err.Error())
	})
}

func TestIsRetryableStatus_AndAPIErrorIsRetryable(t *testing.T) {
	retryable := []int{429, 500, 502, 503, 504, 529}
	for _, code := range retryable {
		assert.True(t, IsRetryableStatus(code), "status %d should be retryable", code)
		err := &APIError{StatusCode: code}
		assert.True(t, err.IsRetryable(), "APIError status %d should be retryable", code)
	}

	nonRetryable := []int{200, 400, 401, 403, 404, 422}
	for _, code := range nonRetryable {
		assert.False(t, IsRetryableStatus(code), "status %d should not be retryable", code)
		err := &APIError{StatusCode: code}
		assert.False(t, err.IsRetryable(), "APIError status %d should not be retryable", code)
	}

	var nilErr *APIError
	assert.False(t, nilErr.IsRetryable())

	t.Run("terminal 429 quota/billing/daily-limit codes are not retryable", func(t *testing.T) {
		terminal := []*APIError{
			{Provider: "OpenAI", StatusCode: http.StatusTooManyRequests, Code: "insufficient_quota", Type: "insufficient_quota"},
			{Provider: "anthropic", StatusCode: http.StatusTooManyRequests, Type: "credit_balance_exhausted"},
			{Provider: "clef", StatusCode: http.StatusTooManyRequests, Code: "daily_limit_exceeded"},
			{Provider: "OpenAI", StatusCode: http.StatusTooManyRequests, Code: "INSUFFICIENT_QUOTA"},
			{Provider: "chatgpt", StatusCode: http.StatusTooManyRequests, Code: "subscription_sharing_usage_limit_exceeded"},
			{Provider: "chatgpt", StatusCode: http.StatusTooManyRequests, Type: "subscription_sharing_usage_limit_exceeded"},
		}
		for _, err := range terminal {
			assert.False(t, err.IsRetryable(), "terminal 429 (%s / %s) must not be retryable", err.Type, err.Code)
		}

		transientRateLimit := &APIError{
			Provider:   "OpenAI",
			StatusCode: http.StatusTooManyRequests,
			Type:       "requests",
			Code:       "rate_limit_exceeded",
		}
		assert.True(t, transientRateLimit.IsRetryable())

		inFlight402 := &APIError{
			Provider:   "OpenRouter",
			StatusCode: http.StatusPaymentRequired,
			Reason:     "in_flight_budget_exhausted",
		}
		assert.True(t, inFlight402.IsRetryable())

		credit402 := &APIError{
			Provider:   "OpenRouter",
			StatusCode: http.StatusPaymentRequired,
			Code:       "openrouter_key_limit",
		}
		assert.False(t, credit402.IsRetryable())
	})
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	t.Run("empty and whitespace", func(t *testing.T) {
		assert.Equal(t, time.Duration(0), ParseRetryAfter("", now))
		assert.Equal(t, time.Duration(0), ParseRetryAfter("   ", now))
	})

	t.Run("integer seconds", func(t *testing.T) {
		assert.Equal(t, 5*time.Second, ParseRetryAfter("5", now))
		assert.Equal(t, 5*time.Second, ParseRetryAfter("  5  ", now))
		assert.Equal(t, time.Duration(0), ParseRetryAfter("0", now))
		assert.Equal(t, time.Duration(0), ParseRetryAfter("-3", now))
	})

	t.Run("fractional seconds and edge floats", func(t *testing.T) {
		assert.Equal(t, 1500*time.Millisecond, ParseRetryAfter("1.5", now))
		assert.Equal(t, time.Duration(0), ParseRetryAfter("NaN", now))
		assert.Equal(t, time.Duration(0), ParseRetryAfter("Inf", now))
		assert.Equal(t, time.Duration(0), ParseRetryAfter("+Inf", now))
		assert.Equal(t, time.Duration(0), ParseRetryAfter("-Inf", now))
		assert.Equal(t, time.Duration(0), ParseRetryAfter("0.0", now))
		// Huge values must be capped safely without int64 overflow.
		assert.Equal(t, 24*time.Hour, ParseRetryAfter("999999999999999", now))
		assert.Equal(t, 24*time.Hour, ParseRetryAfter("1e20", now))
		assert.False(t, math.IsNaN(ParseRetryAfter("1e20", now).Seconds()))
	})

	t.Run("HTTP-date future and past", func(t *testing.T) {
		future := now.Add(12 * time.Second).UTC().Format(http.TimeFormat)
		assert.Equal(t, 12*time.Second, ParseRetryAfter(future, now))

		past := now.Add(-5 * time.Second).UTC().Format(http.TimeFormat)
		assert.Equal(t, time.Duration(0), ParseRetryAfter(past, now))
	})

	t.Run("garbage string", func(t *testing.T) {
		assert.Equal(t, time.Duration(0), ParseRetryAfter("not-a-duration", now))
	})
}
