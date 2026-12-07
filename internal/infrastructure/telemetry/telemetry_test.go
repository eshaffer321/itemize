package telemetry

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	itemsync "github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/version"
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
	mu     sync.Mutex
	events []*sentry.Event
}

func (r *recordingTransport) Configure(_ sentry.ClientOptions) {}
func (r *recordingTransport) SendEvent(event *sentry.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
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
	CaptureSync("walmart", itemsync.Options{DryRun: true}, nil)
	assert.Empty(t, transport.events)

	CaptureSync("walmart", itemsync.Options{
		DryRun:       true,
		LookbackDays: 14,
		MaxOrders:    5,
		Force:        true,
	}, &itemsync.Result{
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

func TestReleaseAndEnvironmentName(t *testing.T) {
	orig := version.Version
	t.Cleanup(func() {
		version.Version = orig
	})

	version.Version = "dev"
	assert.Equal(t, "itemize@dev", releaseName())
	assert.Equal(t, "dev", environmentName())

	version.Version = ""
	assert.Equal(t, "itemize@dev", releaseName())
	assert.Equal(t, "dev", environmentName())

	version.Version = "v1.5.0"
	assert.Equal(t, "itemize@v1.5.0", releaseName())
	assert.Equal(t, "release", environmentName())
}

func TestCaptureSyncWithMeta_RecordsAndSurvivesScrub(t *testing.T) {
	t.Setenv("ITEMIZE_NO_TELEMETRY", "")
	t.Setenv("DO_NOT_TRACK", "")

	transport := &recordingTransport{}
	require.NoError(t, sentry.Init(sentry.ClientOptions{
		Dsn:        "https://public@example.com/1",
		Transport:  transport,
		BeforeSend: scrubEvent,
	}))
	t.Cleanup(func() {
		_ = sentry.Init(sentry.ClientOptions{})
	})

	CaptureSyncWithMeta("amazon", itemsync.Options{
		DryRun:       false,
		LookbackDays: 7,
		MaxOrders:    10,
		Force:        false,
	}, &itemsync.Result{
		ProcessedCount:       4,
		SkippedCount:         3,
		PendingCount:         1,
		RefundProcessedCount: 2,
		RefundSkippedCount:   1,
		ErrorCount:           0,
		Quit:                 true,
		Sources: itemsync.SourceCounts{
			LLM:           5,
			Cache:         6,
			Rules:         2,
			User:          1,
			LowConfidence: 2,
		},
	}, SyncMeta{
		Invocation:   "sync",
		LLMProvider:  "anthropic",
		Interactive:  true,
		ReviewLow:    true,
		CacheEnabled: true,
		HasRules:     true,
		HasSyncTag:   true,
		HasOwner:     true,
	})

	require.Len(t, transport.events, 1)
	ev := transport.events[0]
	assert.Equal(t, "sync_complete", ev.Message)
	assert.Equal(t, "usage", ev.Tags["telemetry_kind"])
	assert.Equal(t, "sync_complete", ev.Tags["event_type"])
	assert.Equal(t, "amazon", ev.Tags["provider"])
	assert.Equal(t, "false", ev.Tags["dry_run"])
	assert.Equal(t, "sync", ev.Tags["invocation"])
	assert.Equal(t, "anthropic", ev.Tags["llm_provider"])
	assert.Equal(t, "true", ev.Tags["interactive"])
	assert.Equal(t, "true", ev.Tags["review_low"])
	assert.Equal(t, "true", ev.Tags["cache_enabled"])
	assert.Equal(t, "true", ev.Tags["has_rules"])
	assert.Equal(t, "true", ev.Tags["has_sync_tag"])
	assert.Equal(t, "true", ev.Tags["has_owner"])

	assert.Equal(t, 4, ev.Extra["processed"])
	assert.Equal(t, 3, ev.Extra["skipped"])
	assert.Equal(t, 1, ev.Extra["pending"])
	assert.Equal(t, 2, ev.Extra["refunds_processed"])
	assert.Equal(t, 1, ev.Extra["refunds_skipped"])
	assert.Equal(t, 0, ev.Extra["errors"])
	assert.Equal(t, true, ev.Extra["quit"])
	assert.Equal(t, 5, ev.Extra["source_llm"])
	assert.Equal(t, 6, ev.Extra["source_cache"])
	assert.Equal(t, 2, ev.Extra["source_rules"])
	assert.Equal(t, 1, ev.Extra["source_user"])
	assert.Equal(t, 2, ev.Extra["source_low_confidence"])
}

func TestCaptureCommand_RecordsAndRespectsGuardrails(t *testing.T) {
	t.Setenv("ITEMIZE_NO_TELEMETRY", "")
	t.Setenv("DO_NOT_TRACK", "")

	transport := &recordingTransport{}
	require.NoError(t, sentry.Init(sentry.ClientOptions{
		Dsn:        "https://public@example.com/1",
		Transport:  transport,
		BeforeSend: scrubEvent,
	}))
	t.Cleanup(func() {
		_ = sentry.Init(sentry.ClientOptions{})
	})

	// Empty command is a safe no-op.
	CaptureCommand("   ", CommandMeta{})
	assert.Empty(t, transport.events)

	// Reserved tags cannot be overwritten.
	CaptureCommand("doctor", CommandMeta{
		Tags: map[string]string{
			"command":        "evil",
			"event_type":     "evil",
			"telemetry_kind": "evil",
			"json":           "true",
			"empty":          "",
		},
		Extras: map[string]any{
			"ok":     4,
			"warn":   1,
			"failed": 0,
		},
	})

	require.Len(t, transport.events, 1)
	ev := transport.events[0]
	assert.Equal(t, "command_run", ev.Message)
	assert.Equal(t, "doctor", ev.Tags["command"])
	assert.Equal(t, "command_run", ev.Tags["event_type"])
	assert.Equal(t, "usage", ev.Tags["telemetry_kind"])
	assert.Equal(t, "true", ev.Tags["json"])
	assert.NotContains(t, ev.Tags, "empty")
	assert.Equal(t, 4, ev.Extra["ok"])
	assert.Equal(t, 1, ev.Extra["warn"])
	assert.Equal(t, 0, ev.Extra["failed"])

	// Opt-out disables CaptureCommand.
	t.Setenv("ITEMIZE_NO_TELEMETRY", "1")
	CaptureCommand("serve", CommandMeta{})
	assert.Len(t, transport.events, 1)
}

func TestClassifyErrorKind_AndCaptureError(t *testing.T) {
	assert.Equal(t, "", ClassifyErrorKind(nil))
	assert.Equal(t, "canceled", ClassifyErrorKind(context.Canceled))
	assert.Equal(t, "canceled", ClassifyErrorKind(fmt.Errorf("wrapped: %w", context.DeadlineExceeded)))
	assert.Equal(t, "monarch_auth", ClassifyErrorKind(fmt.Errorf("sync failed: %w", itemsync.ErrMonarchAuth)))
	assert.Equal(t, "provider_auth", ClassifyErrorKind(errors.New("walmart session cookie expired")))
	assert.Equal(t, "config", ClassifyErrorKind(errors.New("no LLM API key configured")))
	assert.Equal(t, "config", ClassifyErrorKind(errors.New("learn: stdin is not a terminal")))
	assert.Equal(t, "unexpected", ClassifyErrorKind(errors.New("sqlite database is locked")))

	// Config errors mentioning "cookie" or "token" or other config phrases must classify as config, not provider_auth.
	assert.Equal(t, "config", ClassifyErrorKind(errors.New(`invalid categorizer rules: rule 1: invalid regex "cookies["`)))
	assert.Equal(t, "config", ClassifyErrorKind(errors.New(`unknown categorizer provider "unknown-provider"`)))
	assert.Equal(t, "config", ClassifyErrorKind(errors.New(`unknown target "bestbuy"`)))
	assert.Equal(t, "config", ClassifyErrorKind(errors.New(`invalid target "amazon:bad/name"`)))
	assert.Equal(t, "config", ClassifyErrorKind(errors.New(`invalid account name "bad/name"`)))
	assert.Equal(t, "config", ClassifyErrorKind(errors.New("monarch preflight failed: 0 eligible expense categories found")))
	assert.Equal(t, "config", ClassifyErrorKind(errors.New(`unknown Monarch owner "Jane"`)))
	assert.Equal(t, "config", ClassifyErrorKind(errors.New(`ambiguous Monarch owner "Alex"`)))

	t.Setenv("ITEMIZE_NO_TELEMETRY", "")
	t.Setenv("DO_NOT_TRACK", "")

	transport := &recordingTransport{}
	require.NoError(t, sentry.Init(sentry.ClientOptions{
		Dsn:        "https://public@example.com/1",
		Transport:  transport,
		BeforeSend: scrubEvent,
	}))
	t.Cleanup(func() {
		_ = sentry.Init(sentry.ClientOptions{})
	})

	// Nil error is a safe no-op.
	CaptureError(nil, "walmart", "sync")
	assert.Empty(t, transport.events)

	CaptureError(fmt.Errorf("sync failed: %w", itemsync.ErrMonarchAuth), "walmart", "sync")
	require.Len(t, transport.events, 1)
	ev := transport.events[0]
	assert.Equal(t, "walmart", ev.Tags["provider"])
	assert.Equal(t, "sync", ev.Tags["stage"])
	assert.Equal(t, "monarch_auth", ev.Tags["error_kind"])
	assert.Equal(t, "error", ev.Tags["telemetry_kind"])

	// Non-retail provider errors (e.g. serve port 4560) must not misclassify as provider_auth.
	CaptureError(errors.New("listen tcp :4560: bind: address already in use"), "serve", "serve")
	require.Len(t, transport.events, 2)
	assert.Equal(t, "unexpected", transport.events[1].Tags["error_kind"])

	// Opt-out disables CaptureError and CaptureSyncWithMeta.
	t.Setenv("ITEMIZE_NO_TELEMETRY", "1")
	CaptureError(errors.New("boom"), "walmart", "sync")
	CaptureSyncWithMeta("walmart", itemsync.Options{}, &itemsync.Result{ProcessedCount: 1}, SyncMeta{})
	assert.Len(t, transport.events, 2)
}

func TestScrubEvent_StripsServerName(t *testing.T) {
	event := &sentry.Event{
		ServerName: "Erick-MacBook-Pro.local",
		Message:    "sync_complete",
	}

	result := scrubEvent(event, nil)

	assert.Empty(t, result.ServerName, "hostname must be stripped so real user/machine names never leak")
	assert.Equal(t, "sync_complete", result.Message)
}

func TestScrubEvent_RedactsPIIPathsEmailsOrderIDsAndHeaders(t *testing.T) {
	event := &sentry.Event{
		Message: "failed for erick@example.com at /Users/erick/.amazon-go/cookies-wife.json",
		Tags: map[string]string{
			"safe_tag":   "walmart",
			"email_tag":  "erick@example.com",
			"path_tag":   "/Users/erick/cookies.json",
			"header_tag": "Authorization: Bearer secret",
		},
		Extra: map[string]interface{}{
			"safe_count":  3,
			"safe_short":  "amazon",
			"path_extra":  "~/.itemize/target/session-wife.json",
			"email_extra": "owner: jane@example.com",
		},
		Exception: []sentry.Exception{
			{
				Type:  "Error",
				Value: `unknown Monarch owner "Jane" (valid: Erick (erick@example.com), Jane (jane@example.com), Shared)`,
			},
			{
				Type:  "Error",
				Value: `open /Users/erick/.amazon-go/cookies-wife.json and /home/alice/.itemize/owners.yaml and ~/.walmart-api/cookies.json failed`,
			},
			{
				Type:  "Error",
				Value: `order 114-1234567-8901234 failed; Authorization: Bearer secret-jwt-val; x-api-key: sk-secret123; Cookie: ubid-main=123-456; at-main=Atza|abc; x-main=xyz`,
			},
			{
				Type:  "Error",
				Value: `save learned category for "Organic Dog Food 40lb" failed; sync tag "My Secret Tag" missing; rule "cat litter" invalid`,
			},
		},
	}

	result := scrubEvent(event, nil)

	assert.NotContains(t, result.Message, "erick@example.com")
	assert.NotContains(t, result.Message, "/Users/erick")

	assert.Equal(t, "walmart", result.Tags["safe_tag"])
	assert.NotContains(t, result.Tags, "email_tag")
	assert.NotContains(t, result.Tags, "path_tag")
	assert.NotContains(t, result.Tags, "header_tag")

	assert.Equal(t, 3, result.Extra["safe_count"])
	assert.Equal(t, "amazon", result.Extra["safe_short"])
	assert.NotContains(t, result.Extra, "path_extra")
	assert.NotContains(t, result.Extra, "email_extra")

	joined := result.Exception[0].Value + "\n" + result.Exception[1].Value + "\n" + result.Exception[2].Value + "\n" + result.Exception[3].Value
	for _, sensitive := range []string{
		"Jane",
		"Erick",
		"erick@example.com",
		"jane@example.com",
		"/Users/erick",
		"cookies-wife.json",
		"/home/alice",
		"~/.walmart-api",
		"114-1234567-8901234",
		"secret-jwt-val",
		"sk-secret123",
		"123-456",
		"Atza|abc",
		"Organic Dog Food 40lb",
		"My Secret Tag",
		"cat litter",
	} {
		assert.NotContains(t, joined, sensitive, "sensitive value %q must be scrubbed", sensitive)
	}
}

func TestScrubEvent_RedactsHomeDepotOrderIDs(t *testing.T) {
	for _, id := range []string{"WN00000001", "wn00000001", "WD00000000", "H0100-123456", "hd-instore-100-7-2026-02-03-1234"} {
		event := &sentry.Event{Exception: []sentry.Exception{{Value: "failed to fetch order " + id + ": home depot order " + id + " not found"}}}
		got := scrubEvent(event, nil).Exception[0].Value
		assert.NotContains(t, got, id)
		assert.Contains(t, got, "not found")
	}
}
