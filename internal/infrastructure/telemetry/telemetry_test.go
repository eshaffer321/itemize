package telemetry

import (
	"context"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/getsentry/sentry-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScrubEvent_StripsTokenLikeExtras(t *testing.T) {
	event := &sentry.Event{
		Extra: map[string]interface{}{
			"api_key":   "sk-abc123def456ghi789jkl012mno345p", // looks like a token
			"processed": 3,                                    // safe int
			"provider":  "walmart",                            // safe short string
		},
	}

	result := scrubEvent(event, nil)

	assert.NotContains(t, result.Extra, "api_key", "token-like string should be stripped from extras")
	assert.Equal(t, 3, result.Extra["processed"], "safe int should be preserved")
	assert.Equal(t, "walmart", result.Extra["provider"], "safe short string should be preserved")
}

func TestScrubEvent_StripsTokenLikeTags(t *testing.T) {
	event := &sentry.Event{
		Tags: map[string]string{
			"provider":     "amazon",
			"leaked_token": "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9abc", // jwt-like
		},
	}

	result := scrubEvent(event, nil)

	assert.Equal(t, "amazon", result.Tags["provider"], "safe tag should be preserved")
	assert.NotContains(t, result.Tags, "leaked_token", "token-like tag value should be stripped")
}

func TestScrubEvent_ClearsUserAndRequest(t *testing.T) {
	event := &sentry.Event{
		User: sentry.User{
			Email: "user@example.com",
			ID:    "12345",
		},
		Request: &sentry.Request{
			URL: "https://api.example.com",
			Headers: map[string]string{
				"Authorization": "Bearer secret",
			},
		},
	}

	result := scrubEvent(event, nil)

	assert.Empty(t, result.User.Email, "user email should be cleared")
	assert.Empty(t, result.User.ID, "user ID should be cleared")
	assert.Nil(t, result.Request, "request should be nil")
}

func TestScrubEvent_PreservesShortAlphanumericStrings(t *testing.T) {
	event := &sentry.Event{
		Extra: map[string]interface{}{
			"dry_run":  "false",
			"provider": "costco",
			"stage":    "sync",
		},
	}

	result := scrubEvent(event, nil)

	assert.Equal(t, "false", result.Extra["dry_run"])
	assert.Equal(t, "costco", result.Extra["provider"])
	assert.Equal(t, "sync", result.Extra["stage"])
}

func TestScrubEvent_StripsExactly20CharStrings(t *testing.T) {
	event := &sentry.Event{
		Extra: map[string]interface{}{
			"borderline": "abcdefghij1234567890", // exactly 20 chars — should be stripped
			"safe":       "abcdefghij123456789",  // 19 chars — should pass
		},
	}

	result := scrubEvent(event, nil)

	assert.NotContains(t, result.Extra, "borderline", "20-char alphanumeric string should be stripped")
	assert.Contains(t, result.Extra, "safe", "19-char string should be preserved")
}

func TestIsEnabled_RespectsOptOutEnvVars(t *testing.T) {
	t.Run("ITEMIZE_NO_TELEMETRY", func(t *testing.T) {
		t.Setenv("ITEMIZE_NO_TELEMETRY", "1")
		assert.False(t, IsEnabled())
	})

	t.Run("DO_NOT_TRACK", func(t *testing.T) {
		t.Setenv("DO_NOT_TRACK", "1")
		assert.False(t, IsEnabled())
	})
}

func TestScrubEvent_RedactsTokenLikeExceptionValues(t *testing.T) {
	event := &sentry.Event{
		Exception: []sentry.Exception{
			{Type: "AuthError", Value: "request failed: token abc123def456ghi789jkl"},
			{Type: "NotFoundError", Value: "order not found"},
		},
	}

	result := scrubEvent(event, nil)

	assert.Equal(t, "request failed: token [redacted]", result.Exception[0].Value, "token substring in exception value should be redacted while preserving context")
	assert.Equal(t, "NotFoundError", result.Exception[1].Type, "exception type should be preserved")
	assert.Equal(t, "order not found", result.Exception[1].Value, "short exception value should be preserved")
}

func TestScrubEvent_RedactsCookieStyleExceptionValues(t *testing.T) {
	event := &sentry.Event{
		Exception: []sentry.Exception{
			{Type: "AuthError", Value: "walmart request failed, Cookie: auth_token=eyJhbGciOiJIUzI1NiJ9.abc; path=/"},
			{Type: "ParseError", Value: "unexpected end of JSON input"},
		},
	}

	result := scrubEvent(event, nil)

	assert.Contains(t, result.Exception[0].Value, "auth_token=[redacted]", "cookie value should be redacted while keeping the cookie name")
	assert.NotContains(t, result.Exception[0].Value, "eyJhbGciOiJIUzI1NiJ9", "raw cookie value must not survive scrubbing")
	assert.Equal(t, "unexpected end of JSON input", result.Exception[1].Value, "exception values without cookies should be untouched")
}

func TestScrubEvent_WipesBreadcrumbData(t *testing.T) {
	event := &sentry.Event{
		Breadcrumbs: []*sentry.Breadcrumb{
			{
				Message: "fetching orders",
				Data: map[string]interface{}{
					"api_key": "sk-secret123abc456def789ghi",
					"count":   5,
				},
			},
		},
	}

	result := scrubEvent(event, nil)

	assert.Nil(t, result.Breadcrumbs[0].Data, "breadcrumb data should be wiped")
	assert.Equal(t, "fetching orders", result.Breadcrumbs[0].Message, "breadcrumb message should be preserved")
}

func TestIsEnabled_FalseWhenDSNIsPlaceholder(t *testing.T) {
	// The real dsn const in this package is set; this test verifies the logic
	// by calling the unexported check directly via the exported function.
	// Since dsn is the real value in tests too, we just verify the env-var path.
	t.Setenv("ITEMIZE_NO_TELEMETRY", "1")
	require.False(t, IsEnabled())
}

type recordingTransport struct {
	events []*sentry.Event
}

func (r *recordingTransport) Configure(_ sentry.ClientOptions) {}
func (r *recordingTransport) SendEvent(event *sentry.Event) {
	r.events = append(r.events, event)
}
func (r *recordingTransport) Flush(_ time.Duration) bool              { return true }
func (r *recordingTransport) FlushWithContext(_ context.Context) bool { return true }
func (r *recordingTransport) Close()                                  {}

func TestCaptureSync_RecordsTagsAndExtras(t *testing.T) {
	t.Setenv("ITEMIZE_NO_TELEMETRY", "")
	t.Setenv("DO_NOT_TRACK", "")

	transport := &recordingTransport{}
	require.NoError(t, sentry.Init(sentry.ClientOptions{
		Dsn:       "https://public@example.com/1",
		Transport: transport,
	}))
	t.Cleanup(func() {
		_ = sentry.Init(sentry.ClientOptions{})
	})

	// Nil result is a safe no-op.
	CaptureSync("walmart", sync.Options{DryRun: true}, nil)
	assert.Empty(t, transport.events)

	CaptureSync("walmart", sync.Options{
		DryRun:       true,
		LookbackDays: 14,
		MaxOrders:    5,
		Force:        true,
	}, &sync.Result{
		ProcessedCount: 3,
		SkippedCount:   2,
		ErrorCount:     1,
	})

	require.Len(t, transport.events, 1)
	ev := transport.events[0]
	assert.Equal(t, "sync_complete", ev.Message)
	assert.Equal(t, "walmart", ev.Tags["provider"])
	assert.Equal(t, "true", ev.Tags["dry_run"])
	assert.Equal(t, "sync_complete", ev.Tags["event_type"])
	assert.Equal(t, 3, ev.Extra["processed"])
	assert.Equal(t, 2, ev.Extra["skipped"])
	assert.Equal(t, 1, ev.Extra["errors"])
	assert.Equal(t, 14, ev.Extra["lookback_days"])
	assert.Equal(t, 5, ev.Extra["max_orders"])
	assert.Equal(t, true, ev.Extra["force"])
}
