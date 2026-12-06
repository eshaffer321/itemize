// Package llmerr defines shared error types and Retry-After parsing for LLM adapters.
package llmerr

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxParsedRetryAfter = 24 * time.Hour

// APIError represents an HTTP error returned by an LLM provider API.
type APIError struct {
	Provider   string
	StatusCode int
	Message    string
	Type       string
	Code       string
	Reason     string
	Body       string
	RetryAfter time.Duration
}

// Error formats the API error while preserving provider, status, and error metadata.
func (e *APIError) Error() string {
	if e.Message != "" {
		switch {
		case e.Type != "" && e.Code != "":
			return fmt.Sprintf("%s API error (status %d): %s (type: %s, code: %s)",
				e.Provider, e.StatusCode, e.Message, e.Type, e.Code)
		case e.Code != "":
			return fmt.Sprintf("%s API error (status %d): %s (code: %s)",
				e.Provider, e.StatusCode, e.Message, e.Code)
		case e.Type != "":
			return fmt.Sprintf("%s API error (status %d): %s (type: %s)",
				e.Provider, e.StatusCode, e.Message, e.Type)
		default:
			return fmt.Sprintf("%s API error (status %d): %s",
				e.Provider, e.StatusCode, e.Message)
		}
	}
	return fmt.Sprintf("%s API returned status %d: %s", e.Provider, e.StatusCode, e.Body)
}

// IsRetryable reports whether this API error represents a transient failure.
func (e *APIError) IsRetryable() bool {
	if e == nil {
		return false
	}
	if e.StatusCode == http.StatusPaymentRequired &&
		strings.EqualFold(strings.TrimSpace(e.Reason), "in_flight_budget_exhausted") {
		return true
	}
	if e.StatusCode == http.StatusTooManyRequests && isTerminal429(e.Type, e.Code) {
		return false
	}
	return IsRetryableStatus(e.StatusCode)
}

func isTerminal429(errType, errCode string) bool {
	for _, raw := range []string{errType, errCode} {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "insufficient_quota", "credit_balance_exhausted", "daily_limit_exceeded", "subscription_sharing_usage_limit_exceeded":
			return true
		}
	}
	return false
}

// IsRetryableStatus reports whether an HTTP status code from an LLM API is transient.
func IsRetryableStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusTooManyRequests, // 429
		http.StatusInternalServerError, // 500
		http.StatusBadGateway,          // 502
		http.StatusServiceUnavailable,  // 503
		http.StatusGatewayTimeout,      // 504
		529:                            // Anthropic overloaded
		return true
	default:
		return false
	}
}

// ParseRetryAfter parses an HTTP Retry-After header (seconds or HTTP-date)
// relative to now, returning 0 for missing, invalid, or past values.
func ParseRetryAfter(header string, now time.Time) time.Duration {
	trimmed := strings.TrimSpace(header)
	if trimmed == "" {
		return 0
	}

	if secs, err := strconv.Atoi(trimmed); err == nil {
		if secs <= 0 {
			return 0
		}
		if secs > int(maxParsedRetryAfter/time.Second) {
			return maxParsedRetryAfter
		}
		return time.Duration(secs) * time.Second
	}

	if secs, err := strconv.ParseFloat(trimmed, 64); err == nil {
		if math.IsNaN(secs) || math.IsInf(secs, 0) || secs <= 0 {
			return 0
		}
		if secs >= maxParsedRetryAfter.Seconds() {
			return maxParsedRetryAfter
		}
		return time.Duration(secs * float64(time.Second))
	}

	if target, err := http.ParseTime(trimmed); err == nil {
		d := target.Sub(now)
		if d <= 0 {
			return 0
		}
		if d > maxParsedRetryAfter {
			return maxParsedRetryAfter
		}
		return d
	}

	return 0
}
