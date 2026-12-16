package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	amazongo "github.com/eshaffer321/amazon-go"
	costcogo "github.com/eshaffer321/costco-go/pkg/costco"
	itemsync "github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/version"
	"github.com/getsentry/sentry-go"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ownedErrorEvent(ev *sentry.Event) *sentry.Event {
	if ev.Tags == nil {
		ev.Tags = map[string]string{}
	}
	ev.Tags["telemetry_kind"] = "error"
	return ev
}

func TestScrubEvent_StripsTokenLikeExtras(t *testing.T) {
	event := ownedErrorEvent(&sentry.Event{
		Extra: map[string]interface{}{
			"api_key":   "sk-abc123def456ghi789jkl012mno345p", // looks like a token
			"processed": 3,                                    // safe int
			"provider":  "walmart",                            // safe short string
		},
	})

	result := scrubEvent(event, nil)
	require.NotNil(t, result)
	assert.NotContains(t, result.Extra, "api_key", "token-like string should be stripped from extras")
	assert.Equal(t, 3, result.Extra["processed"], "safe int should be preserved")
	assert.Equal(t, "walmart", result.Extra["provider"], "safe short string should be preserved")
}

func TestScrubEvent_StripsTokenLikeTags(t *testing.T) {
	event := ownedErrorEvent(&sentry.Event{
		Tags: map[string]string{
			"provider":     "amazon",
			"leaked_token": "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9abc", // jwt-like
		},
	})

	result := scrubEvent(event, nil)
	require.NotNil(t, result)
	assert.Equal(t, "amazon", result.Tags["provider"], "safe tag should be preserved")
	assert.NotContains(t, result.Tags, "leaked_token", "token-like tag value should be stripped")
}

func TestScrubEvent_ClearsUserAndRequest(t *testing.T) {
	anonID := uuid.NewString()

	t.Run("strips non-UUID user ID and PII fields", func(t *testing.T) {
		event := ownedErrorEvent(&sentry.Event{
			User: sentry.User{
				Email:     "user@example.com",
				ID:        "12345",
				Username:  "alice",
				IPAddress: "203.0.113.1",
			},
			Request: &sentry.Request{
				URL: "https://api.example.com",
				Headers: map[string]string{
					"Authorization": "Bearer secret",
				},
			},
		})

		result := scrubEvent(event, nil)
		require.NotNil(t, result)
		assert.Empty(t, result.User.Email, "user email should be cleared")
		assert.Empty(t, result.User.ID, "non-UUID user ID should be cleared")
		assert.Empty(t, result.User.Username, "username should be cleared")
		assert.Empty(t, result.User.IPAddress, "IP address should be cleared")
		assert.Nil(t, result.Request, "request should be nil")
	})

	t.Run("preserves valid anonymous UUID while clearing other user fields", func(t *testing.T) {
		event := ownedErrorEvent(&sentry.Event{
			User: sentry.User{
				ID:    anonID,
				Email: "user@example.com",
			},
		})

		result := scrubEvent(event, nil)
		require.NotNil(t, result)
		assert.Equal(t, anonID, result.User.ID)
		assert.Empty(t, result.User.Email)
	})
}

func TestScrubEvent_PreservesShortAlphanumericStrings(t *testing.T) {
	event := ownedErrorEvent(&sentry.Event{
		Extra: map[string]interface{}{
			"dry_run":  "false",
			"provider": "costco",
			"stage":    "sync",
		},
	})

	result := scrubEvent(event, nil)
	require.NotNil(t, result)
	assert.Equal(t, "false", result.Extra["dry_run"])
	assert.Equal(t, "costco", result.Extra["provider"])
	assert.Equal(t, "sync", result.Extra["stage"])
}

func TestScrubEvent_StripsExactly20CharStrings(t *testing.T) {
	event := ownedErrorEvent(&sentry.Event{
		Extra: map[string]interface{}{
			"borderline": "abcdefghij1234567890", // exactly 20 chars — should be stripped
			"safe":       "abcdefghij123456789",  // 19 chars — should pass
		},
	})

	result := scrubEvent(event, nil)
	require.NotNil(t, result)
	assert.NotContains(t, result.Extra, "borderline", "20-char alphanumeric string should be stripped")
	assert.Contains(t, result.Extra, "safe", "19-char string should be preserved")
}

func TestIsEnabled_RespectsOptOutEnvVars(t *testing.T) {
	orig := version.Version
	t.Cleanup(func() { version.Version = orig })
	version.Version = "0.28.0"

	t.Run("ITEMIZE_NO_TELEMETRY", func(t *testing.T) {
		t.Setenv("ITEMIZE_NO_TELEMETRY", "1")
		assert.False(t, IsEnabled())
	})

	t.Run("DO_NOT_TRACK", func(t *testing.T) {
		t.Setenv("DO_NOT_TRACK", "1")
		assert.False(t, IsEnabled())
	})
}

func TestIsEnabled_DisabledOnDevBuildsByDefault(t *testing.T) {
	orig := version.Version
	t.Cleanup(func() { version.Version = orig })

	t.Setenv("ITEMIZE_NO_TELEMETRY", "")
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("ITEMIZE_TELEMETRY_DEV", "")

	version.Version = "dev"
	assert.False(t, IsEnabled(), "dev builds must not send telemetry by default")

	version.Version = ""
	assert.False(t, IsEnabled(), "empty version builds must not send telemetry by default")

	t.Setenv("ITEMIZE_TELEMETRY_DEV", "1")
	version.Version = "dev"
	assert.True(t, IsEnabled(), "ITEMIZE_TELEMETRY_DEV=1 should opt dev builds into telemetry")

	t.Setenv("ITEMIZE_TELEMETRY_DEV", "")
	version.Version = "0.28.0"
	assert.True(t, IsEnabled(), "tagged release builds should have telemetry enabled by default")
}

func TestScrubEvent_RedactsTokenLikeExceptionValues(t *testing.T) {
	event := ownedErrorEvent(&sentry.Event{
		Exception: []sentry.Exception{
			{Type: "AuthError", Value: "request failed: token abc123def456ghi789jkl"},
			{Type: "NotFoundError", Value: "order not found"},
		},
	})

	result := scrubEvent(event, nil)
	require.NotNil(t, result)
	assert.Equal(t, "request failed: token [redacted]", result.Exception[0].Value, "token substring in exception value should be redacted while preserving context")
	assert.Equal(t, "NotFoundError", result.Exception[1].Type, "exception type should be preserved")
	assert.Equal(t, "order not found", result.Exception[1].Value, "short exception value should be preserved")
}

func TestScrubEvent_RedactsCookieStyleExceptionValues(t *testing.T) {
	event := ownedErrorEvent(&sentry.Event{
		Exception: []sentry.Exception{
			{Type: "AuthError", Value: "walmart request failed, Cookie: auth_token=eyJhbGciOiJIUzI1NiJ9.abc; path=/"},
			{Type: "ParseError", Value: "unexpected end of JSON input"},
		},
	})

	result := scrubEvent(event, nil)
	require.NotNil(t, result)
	assert.Contains(t, result.Exception[0].Value, "auth_token=[redacted]", "cookie value should be redacted while keeping the cookie name")
	assert.NotContains(t, result.Exception[0].Value, "eyJhbGciOiJIUzI1NiJ9", "raw cookie value must not survive scrubbing")
	assert.Equal(t, "unexpected end of JSON input", result.Exception[1].Value, "exception values without cookies should be untouched")
}

func TestScrubEvent_WipesBreadcrumbData(t *testing.T) {
	event := ownedErrorEvent(&sentry.Event{
		Breadcrumbs: []*sentry.Breadcrumb{
			{
				Message: "fetching orders",
				Data: map[string]interface{}{
					"api_key": "sk-secret123abc456def789ghi",
					"count":   5,
				},
			},
		},
	})

	result := scrubEvent(event, nil)
	require.NotNil(t, result)
	assert.Nil(t, result.Breadcrumbs[0].Data, "breadcrumb data should be wiped")
	assert.Equal(t, "fetching orders", result.Breadcrumbs[0].Message, "breadcrumb message should be preserved")
}

func TestScrubEvent_DropsUnownedMonarchGoEventsWithGraphQLContext(t *testing.T) {
	// Simulates monarch-go calling sentry.CaptureException(err) directly on the
	// global hub without telemetry_kind and with raw GraphQL mutation variables.
	event := &sentry.Event{
		Tags: map[string]string{
			"graphql.operation": "UpdateTransactionSplit",
		},
		Contexts: map[string]sentry.Context{
			"graphql": {
				"query": "mutation UpdateTransactionSplit($input: UpdateTransactionSplitInput!) { ... }",
				"variables": map[string]any{
					"transactionId": "txn_123456789",
					"amount":        -42.50,
					"notes":         "Walmart groceries",
				},
			},
		},
		Exception: []sentry.Exception{
			{Type: "*errors.errorString", Value: "not authenticated"},
		},
	}

	result := scrubEvent(event, nil)
	assert.Nil(t, result, "events not emitted through telemetry.CaptureError must be dropped")
}

func TestScrubEvent_StripsGraphQLContextAndStacktraceHomePaths(t *testing.T) {
	event := &sentry.Event{
		Tags: map[string]string{
			"telemetry_kind": "error",
			"error_kind":     "unexpected",
		},
		Contexts: map[string]sentry.Context{
			"graphql": {
				"query":     "mutation Split { ... }",
				"variables": map[string]any{"amount": -99.99},
			},
			"os": {
				"name": "darwin",
			},
		},
		Exception: []sentry.Exception{
			{
				Type:  "*fmt.wrapError",
				Value: "sqlite database is locked",
				Stacktrace: &sentry.Stacktrace{
					Frames: []sentry.Frame{
						{
							Filename: "/Users/erickshaffer/.gemini/antigravity/worktrees/itemize/issue147_fix/internal/cli/router.go",
							AbsPath:  "/Users/erickshaffer/.gemini/antigravity/worktrees/itemize/issue147_fix/internal/cli/router.go",
							Module:   "github.com/eshaffer321/itemize/internal/cli",
							Function: "(*Router).runMultiSync",
							InApp:    true,
						},
						{
							Filename: "/Users/hermes/src/itemize/.claude/worktrees/ebay-provider-2f46bf/cmd/itemize/main.go",
							AbsPath:  "/Users/hermes/src/itemize/.claude/worktrees/ebay-provider-2f46bf/cmd/itemize/main.go",
							Module:   "main",
							Function: "main",
							InApp:    true,
						},
						{
							Filename: "/Users/erickshaffer/code/itemize/internal/infrastructure/telemetry/telemetry.go",
							AbsPath:  "/Users/erickshaffer/code/itemize/internal/infrastructure/telemetry/telemetry.go",
							Module:   "github.com/eshaffer321/itemize/internal/infrastructure/telemetry",
							Function: "func1",
							InApp:    true,
						},
						{
							Filename: "/home/alice/custom-script.go",
							AbsPath:  "/home/alice/custom-script.go",
							Module:   "other",
							Function: "run",
							InApp:    false,
						},
						{
							Filename: "/work/alice/modules/example.org/sdk/client.go",
							AbsPath:  "/work/alice/modules/example.org/sdk/client.go",
							Module:   "example.org/sdk",
							Function: "Do",
							InApp:    false,
						},
						{
							Filename: "vendor/example.org/sdk/helper.go",
							AbsPath:  "vendor/example.org/sdk/helper.go",
							Module:   "example.org/sdk",
							Function: "helper",
							InApp:    false,
						},
						{
							Filename: "/Users/me/cmd/itemize/internal/cli/x.go",
							AbsPath:  "/Users/me/cmd/itemize/internal/cli/x.go",
							Module:   "github.com/eshaffer321/itemize/internal/cli",
							Function: "run",
							InApp:    true,
						},
						{
							Filename: "/Users/me/cmd/foo/internal/bar/other.go",
							AbsPath:  "/Users/me/cmd/foo/internal/bar/other.go",
							Module:   "example.org/other/internal/bar",
							Function: "do",
							InApp:    false,
						},
					},
				},
			},
		},
	}

	result := scrubEvent(event, nil)
	require.NotNil(t, result)
	assert.NotContains(t, result.Contexts, "graphql", "graphql context must always be stripped")
	assert.Contains(t, result.Contexts, "os", "non-sensitive runtime context should be preserved")

	frames := result.Exception[0].Stacktrace.Frames
	require.Len(t, frames, 8)
	assert.Equal(t, "internal/cli/router.go", frames[0].Filename)
	assert.Equal(t, "internal/cli/router.go", frames[0].AbsPath)
	assert.Equal(t, "cmd/itemize/main.go", frames[1].Filename)
	assert.Equal(t, "cmd/itemize/main.go", frames[1].AbsPath)
	assert.Equal(t, "internal/infrastructure/telemetry/telemetry.go", frames[2].Filename)
	assert.False(t, frames[2].InApp, "telemetry wrapper frames should not be marked InApp so Sentry picks the real caller as culprit")
	assert.Equal(t, "[path]/custom-script.go", frames[3].Filename)
	assert.Equal(t, "[path]/client.go", frames[4].Filename)
	assert.Equal(t, "[path]/client.go", frames[4].AbsPath)
	assert.Equal(t, "vendor/example.org/sdk/helper.go", frames[5].Filename)
	assert.Equal(t, "vendor/example.org/sdk/helper.go", frames[5].AbsPath)
	assert.Equal(t, "internal/cli/x.go", frames[6].Filename, "ancestor cmd/ directory must not leak ahead of the real internal/ module boundary")
	assert.Equal(t, "internal/cli/x.go", frames[6].AbsPath)
	assert.Equal(t, "[path]/other.go", frames[7].Filename, "third-party module paths must reduce to basename only")
	assert.Equal(t, "[path]/other.go", frames[7].AbsPath)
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

func (r *recordingTransport) Events() []*sentry.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*sentry.Event, len(r.events))
	copy(out, r.events)
	return out
}

type recordingPostHogTransport struct {
	mu       sync.Mutex
	events   []posthogCapturePayload
	requests []*http.Request
}

func (r *recordingPostHogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	var payload posthogCapturePayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Body:       io.NopCloser(strings.NewReader("bad json")),
			Header:     make(http.Header),
		}, nil
	}
	r.mu.Lock()
	r.requests = append(r.requests, req)
	r.events = append(r.events, payload)
	r.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"status":1}`)),
		Header:     make(http.Header),
	}, nil
}

func (r *recordingPostHogTransport) Events() []posthogCapturePayload {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]posthogCapturePayload, len(r.events))
	copy(out, r.events)
	return out
}

func (r *recordingPostHogTransport) Requests() []*http.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*http.Request, len(r.requests))
	copy(out, r.requests)
	return out
}

func setupTelemetryTestBackends(t *testing.T) (*recordingTransport, *recordingPostHogTransport, string, func()) {
	t.Helper()

	origVersion := version.Version
	origKey := posthogAPIKey
	origHost := posthogHost
	t.Cleanup(func() {
		version.Version = origVersion
		posthogAPIKey = origKey
		posthogHost = origHost
		_ = sentry.Init(sentry.ClientOptions{})
		stateMu.Lock()
		activeInstallID = ""
		activePostHog = nil
		stateMu.Unlock()
	})

	version.Version = "0.28.0"
	t.Setenv("ITEMIZE_NO_TELEMETRY", "")
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("ITEMIZE_TELEMETRY_DEV", "")

	idPath := filepath.Join(t.TempDir(), ".itemize", "telemetry_id")
	t.Setenv(installIDEnvVar, idPath)

	sentryTransport := &recordingTransport{}
	require.NoError(t, sentry.Init(sentry.ClientOptions{
		Dsn:        "https://public@example.com/1",
		Transport:  sentryTransport,
		BeforeSend: scrubEvent,
	}))

	phTransport := &recordingPostHogTransport{}
	installID := loadOrCreateInstallID()
	phClient := newPostHogClient("phc_test_project_key", "https://us.i.posthog.com", installID, &http.Client{Transport: phTransport})

	stateMu.Lock()
	activeInstallID = installID
	activePostHog = phClient
	stateMu.Unlock()

	flush := func() {
		phClient.Flush(2 * time.Second)
	}
	return sentryTransport, phTransport, installID, flush
}

func TestCaptureSyncWithMeta_SendsToPostHogOnly(t *testing.T) {
	sentryTransport, phServer, installID, flush := setupTelemetryTestBackends(t)

	// Nil result is a safe no-op.
	CaptureSync("walmart", itemsync.Options{DryRun: true}, nil)
	flush()
	assert.Empty(t, phServer.Events())
	assert.Empty(t, sentryTransport.Events())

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
	flush()

	assert.Empty(t, sentryTransport.Events(), "usage events must never be sent to Sentry")

	events := phServer.Events()
	require.Len(t, events, 1)
	reqs := phServer.Requests()
	require.Len(t, reqs, 1)
	assert.Equal(t, http.MethodPost, reqs[0].Method)
	assert.Equal(t, "https://us.i.posthog.com/capture/", reqs[0].URL.String())
	assert.Equal(t, "application/json", reqs[0].Header.Get("Content-Type"))

	ev := events[0]
	assert.Equal(t, "phc_test_project_key", ev.APIKey)
	assert.Equal(t, "sync_complete", ev.Event)
	assert.Equal(t, installID, ev.DistinctID)
	assert.Equal(t, false, ev.Properties["$process_person_profile"])
	assert.NotContains(t, ev.Properties, "$geoip_disable")
	assert.Equal(t, "0.28.0", ev.Properties["version"])
	assert.Equal(t, "release", ev.Properties["environment"])
	assert.Equal(t, runtime.GOOS, ev.Properties["os"])
	assert.Equal(t, runtime.GOARCH, ev.Properties["arch"])

	assert.Equal(t, "amazon", ev.Properties["provider"])
	assert.Equal(t, false, ev.Properties["dry_run"])
	assert.Equal(t, "sync", ev.Properties["invocation"])
	assert.Equal(t, "anthropic", ev.Properties["llm_provider"])
	assert.Equal(t, true, ev.Properties["interactive"])
	assert.Equal(t, true, ev.Properties["review_low"])
	assert.Equal(t, true, ev.Properties["cache_enabled"])
	assert.Equal(t, true, ev.Properties["has_rules"])
	assert.Equal(t, true, ev.Properties["has_sync_tag"])
	assert.Equal(t, true, ev.Properties["has_owner"])

	// JSON numbers decode to float64.
	assert.Equal(t, float64(4), ev.Properties["processed"])
	assert.Equal(t, float64(3), ev.Properties["skipped"])
	assert.Equal(t, float64(1), ev.Properties["pending"])
	assert.Equal(t, float64(2), ev.Properties["refunds_processed"])
	assert.Equal(t, float64(1), ev.Properties["refunds_skipped"])
	assert.Equal(t, float64(0), ev.Properties["errors"])
	assert.Equal(t, float64(7), ev.Properties["lookback_days"])
	assert.Equal(t, float64(10), ev.Properties["max_orders"])
	assert.Equal(t, false, ev.Properties["force"])
	assert.Equal(t, true, ev.Properties["quit"])
	assert.Equal(t, float64(5), ev.Properties["source_llm"])
	assert.Equal(t, float64(6), ev.Properties["source_cache"])
	assert.Equal(t, float64(2), ev.Properties["source_rules"])
	assert.Equal(t, float64(1), ev.Properties["source_user"])
	assert.Equal(t, float64(2), ev.Properties["source_low_confidence"])
}

func TestCaptureCommand_SendsToPostHogOnlyWithGuardrails(t *testing.T) {
	sentryTransport, phServer, installID, flush := setupTelemetryTestBackends(t)

	// Empty command is a safe no-op.
	CaptureCommand("   ", CommandMeta{})
	flush()
	assert.Empty(t, phServer.Events())

	// Reserved keys cannot be overwritten and sensitive values are dropped.
	CaptureCommand("doctor", CommandMeta{
		Tags: map[string]string{
			"command":        "evil",
			"event_type":     "evil",
			"telemetry_kind": "evil",
			"json":           "true",
			"empty":          "",
			"secret_tag":     "sk-abc123def456ghi789jkl012",
		},
		Extras: map[string]any{
			"ok":                      4,
			"warn":                    1,
			"failed":                  0,
			"home_path":               "/Users/erick/cookies.json",
			"$process_person_profile": true,
		},
	})
	flush()

	assert.Empty(t, sentryTransport.Events(), "command_run must never be sent to Sentry")

	events := phServer.Events()
	require.Len(t, events, 1)
	reqs := phServer.Requests()
	require.Len(t, reqs, 1)
	assert.Equal(t, http.MethodPost, reqs[0].Method)
	assert.Equal(t, "https://us.i.posthog.com/capture/", reqs[0].URL.String())
	assert.Equal(t, "application/json", reqs[0].Header.Get("Content-Type"))

	ev := events[0]
	assert.Equal(t, "command_run", ev.Event)
	assert.Equal(t, installID, ev.DistinctID)
	assert.Equal(t, "doctor", ev.Properties["command"])
	assert.Equal(t, "true", ev.Properties["json"])
	assert.Equal(t, float64(4), ev.Properties["ok"])
	assert.Equal(t, float64(1), ev.Properties["warn"])
	assert.Equal(t, float64(0), ev.Properties["failed"])
	assert.Equal(t, false, ev.Properties["$process_person_profile"])
	assert.NotContains(t, ev.Properties, "empty")
	assert.NotContains(t, ev.Properties, "secret_tag")
	assert.NotContains(t, ev.Properties, "home_path")
	assert.NotContains(t, ev.Properties, "event_type")
	assert.NotContains(t, ev.Properties, "telemetry_kind")

	// Opt-out disables CaptureCommand.
	t.Setenv("ITEMIZE_NO_TELEMETRY", "1")
	CaptureCommand("serve", CommandMeta{})
	flush()
	assert.Len(t, phServer.Events(), 1)
}

func TestCaptureError_OnlySendsUnexpectedToSentryAndCountsAllInPostHog(t *testing.T) {
	sentryTransport, phServer, installID, flush := setupTelemetryTestBackends(t)

	// Nil error is a safe no-op.
	CaptureError(nil, "walmart", "sync")
	flush()
	assert.Empty(t, sentryTransport.Events())
	assert.Empty(t, phServer.Events())

	// Expected user-side errors must NOT create Sentry Issues, but DO emit
	// low-cardinality command_error counts (without error text) to PostHog.
	CaptureError(fmt.Errorf("sync failed: %w", itemsync.ErrMonarchAuth), "walmart", "sync")
	CaptureError(fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrSignInRequired), "amazon", "sync")
	CaptureError(fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrBlocked), "amazon", "sync")
	CaptureError(errors.New("no LLM API key configured"), "walmart", "init")
	CaptureError(context.Canceled, "walmart", "sync")
	flush()

	assert.Empty(t, sentryTransport.Events(), "expected auth/blocked/config/canceled errors must not be sent to Sentry")

	// Unexpected errors MUST be sent to Sentry (with anonymous UUID User.ID)
	// AND counted in PostHog.
	CaptureError(errors.New("sqlite database is locked"), "walmart", "sync")
	flush()

	sentryEvents := sentryTransport.Events()
	require.Len(t, sentryEvents, 1)
	assert.Equal(t, "unexpected", sentryEvents[0].Tags["error_kind"])
	assert.Equal(t, "error", sentryEvents[0].Tags["telemetry_kind"])
	assert.Equal(t, "walmart", sentryEvents[0].Tags["provider"])
	assert.Equal(t, "sync", sentryEvents[0].Tags["stage"])
	assert.Equal(t, installID, sentryEvents[0].User.ID)

	phEvents := phServer.Events()
	require.Len(t, phEvents, 6)
	gotKinds := make([]any, 0, len(phEvents))
	for _, ev := range phEvents {
		assert.Equal(t, "command_error", ev.Event)
		assert.Equal(t, installID, ev.DistinctID)
		assert.NotContains(t, ev.Properties, "message", "raw error messages must never be sent to PostHog")
		assert.NotContains(t, ev.Properties, "error", "raw error messages must never be sent to PostHog")
		gotKinds = append(gotKinds, ev.Properties["error_kind"])
	}
	assert.ElementsMatch(t, []any{"monarch_auth", "provider_auth", "provider_blocked", "config", "canceled", "unexpected"}, gotKinds)

	// Non-retail provider errors (e.g. serve port 4560) must not misclassify as provider_auth.
	CaptureError(errors.New("listen tcp :4560: bind: address already in use"), "serve", "serve")
	flush()
	require.Len(t, sentryTransport.Events(), 2)
	assert.Equal(t, "unexpected", sentryTransport.Events()[1].Tags["error_kind"])

	// Opt-out disables CaptureError and CaptureSyncWithMeta.
	t.Setenv("ITEMIZE_NO_TELEMETRY", "1")
	CaptureError(errors.New("boom"), "walmart", "sync")
	CaptureSyncWithMeta("walmart", itemsync.Options{}, &itemsync.Result{ProcessedCount: 1}, SyncMeta{})
	flush()
	assert.Len(t, sentryTransport.Events(), 2)
	assert.Len(t, phServer.Events(), 7)
}

func TestClassifyErrorKind(t *testing.T) {
	assert.Equal(t, "", ClassifyErrorKind(nil))
	assert.Equal(t, "canceled", ClassifyErrorKind(context.Canceled))
	assert.Equal(t, "canceled", ClassifyErrorKind(fmt.Errorf("wrapped: %w", context.DeadlineExceeded)))
	assert.Equal(t, "lock_conflict", ClassifyErrorKind(&procguard.LockedError{Holder: procguard.Holder{PID: 123, Operation: "walmart"}}))
	assert.Equal(t, "lock_conflict", ClassifyErrorKindForProvider(fmt.Errorf("undo: %w", procguard.ErrLocked), "walmart"))
	assert.Equal(t, "monarch_auth", ClassifyErrorKind(fmt.Errorf("sync failed: %w", itemsync.ErrMonarchAuth)))
	assert.Equal(t, "provider_auth", ClassifyErrorKind(errors.New("walmart session cookie expired")))
	assert.Equal(t, "provider_auth", ClassifyErrorKindForProvider(fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrSignInRequired), "amazon"))
	assert.Equal(t, "provider_blocked", ClassifyErrorKindForProvider(fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrBlocked), "amazon"))
	assert.Equal(t, "provider_blocked", ClassifyErrorKind(fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrBlocked)))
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
	assert.Equal(t, "config", ClassifyErrorKind(errors.New("agy CLI is not signed in — run 'agy login'")))
	assert.Equal(t, "config", ClassifyErrorKind(errors.New("claude CLI is not signed in — run 'claude auth login'")))
}

func TestClassifyErrorKindForProvider_TypedProviderAuthPrecedesConfigMarkers(t *testing.T) {
	missingTokenAuthErr := &costcogo.AuthError{StatusCode: 0, Description: "refresh token not set"}
	assert.Equal(t, "provider_auth", ClassifyErrorKindForProvider(missingTokenAuthErr, "costco"))
	assert.Equal(t, "provider_auth", ClassifyErrorKind(missingTokenAuthErr))

	amazonNotSignedIn := fmt.Errorf("not signed in: %w", amazongo.ErrSignInRequired)
	assert.Equal(t, "provider_auth", ClassifyErrorKindForProvider(amazonNotSignedIn, "amazon"))

	// Non-retail provider scope must not classify as provider_auth.
	assert.Equal(t, "config", ClassifyErrorKindForProvider(missingTokenAuthErr, "llm"))

	// Timeout joined with 401 still classifies as canceled (errors.Join is transparent to DeadlineExceeded).
	joinedTimeoutAndAuth := errors.Join(
		fmt.Errorf("failed to get online orders: %w", context.DeadlineExceeded),
		fmt.Errorf("failed to get receipts: %w", &costcogo.AuthError{StatusCode: 401, Description: "token expired"}),
	)
	assert.Equal(t, "canceled", ClassifyErrorKindForProvider(joinedTimeoutAndAuth, "costco"))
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

func TestInstallID_PersistsAndRespectsDisabledInit(t *testing.T) {
	orig := version.Version
	t.Cleanup(func() { version.Version = orig })

	idPath := filepath.Join(t.TempDir(), ".itemize", "telemetry_id")
	t.Setenv(installIDEnvVar, idPath)
	t.Setenv("ITEMIZE_NO_TELEMETRY", "")
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("ITEMIZE_TELEMETRY_DEV", "")

	// Disabled dev build Init() must not create the telemetry_id file.
	version.Version = "dev"
	flush := Init()
	flush()
	_, err := os.Stat(idPath)
	assert.True(t, os.IsNotExist(err), "Init() on disabled build must not create telemetry_id")

	// First load creates a valid UUIDv4 with 0600 permissions.
	id1 := loadOrCreateInstallID()
	_, parseErr := uuid.Parse(id1)
	require.NoError(t, parseErr)

	info, err := os.Stat(idPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// Second load returns the exact same ID.
	id2 := loadOrCreateInstallID()
	assert.Equal(t, id1, id2)

	// Corrupt file content is safely regenerated with a fresh valid UUID.
	require.NoError(t, os.WriteFile(idPath, []byte("not-a-uuid\n"), 0o600))
	id3 := loadOrCreateInstallID()
	_, parseErr = uuid.Parse(id3)
	require.NoError(t, parseErr)
	assert.NotEqual(t, id1, id3)
}

func TestInstallID_ConcurrentFirstCreationPublishesSingleWinner(t *testing.T) {
	idPath := filepath.Join(t.TempDir(), ".itemize", "telemetry_id")
	t.Setenv(installIDEnvVar, idPath)

	const workers = 16
	start := make(chan struct{})
	results := make([]string, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx] = loadOrCreateInstallID()
		}(i)
	}
	close(start)
	wg.Wait()

	persistedRaw, err := os.ReadFile(idPath)
	require.NoError(t, err)
	persisted := parseAnonymousUUID(string(persistedRaw))
	require.NotEmpty(t, persisted)

	for i, got := range results {
		assert.Equal(t, persisted, got, "worker %d must observe the single published install ID", i)
	}
}

func TestInstallID_RejectsNonRegularDirectoryAndFallsBackToEphemeral(t *testing.T) {
	dirPath := filepath.Join(t.TempDir(), "not-a-file")
	require.NoError(t, os.MkdirAll(dirPath, 0o700))
	t.Setenv(installIDEnvVar, dirPath)

	id1 := loadOrCreateInstallID()
	id2 := loadOrCreateInstallID()
	_, err := uuid.Parse(id1)
	require.NoError(t, err)
	_, err = uuid.Parse(id2)
	require.NoError(t, err)
	assert.NotEqual(t, id1, id2, "non-regular ID path should return ephemeral UUIDs without failing or overwriting")
}

type blockingRoundTripper struct {
	release chan struct{}
}

func (b *blockingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	select {
	case <-b.release:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"status":1}`)),
		Header:     make(http.Header),
	}, nil
}

func TestFlushBackends_UsesSingleSharedDeadline(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	ph := newPostHogClient("phc_test_key", "https://us.i.posthog.com", uuid.NewString(), &http.Client{
		Transport: &blockingRoundTripper{release: release},
	})
	ph.Capture("command_run", map[string]any{"command": "doctor"})

	budget := 100 * time.Millisecond
	slowSentry := func(d time.Duration) bool {
		time.Sleep(d)
		return false
	}

	start := time.Now()
	flushBackends(budget, ph, slowSentry)
	elapsed := time.Since(start)

	assert.Less(t, elapsed, 180*time.Millisecond, "PostHog and Sentry must flush concurrently under one shared deadline, not sequentially")
}

func TestInit_ReleaseLifecycleAndPlaceholders(t *testing.T) {
	origVersion := version.Version
	origDSN := dsn
	origKey := posthogAPIKey
	origHost := posthogHost
	t.Cleanup(func() {
		version.Version = origVersion
		dsn = origDSN
		posthogAPIKey = origKey
		posthogHost = origHost
		_ = sentry.Init(sentry.ClientOptions{})
	})

	idPath := filepath.Join(t.TempDir(), ".itemize", "telemetry_id")
	t.Setenv(installIDEnvVar, idPath)
	t.Setenv("ITEMIZE_NO_TELEMETRY", "")
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("ITEMIZE_TELEMETRY_DEV", "")
	version.Version = "0.28.0"

	// When both Sentry and PostHog are unconfigured placeholders, IsEnabled is false.
	dsn = sentryPlaceholder
	posthogAPIKey = posthogPlaceholder
	assert.False(t, IsEnabled())

	// With PostHog configured only, Init initializes PostHog, creates telemetry_id, and flushes cleanly.
	posthogAPIKey = "phc_test_key"
	posthogHost = "https://us.i.posthog.com"
	assert.True(t, IsEnabled())
	flush := Init()
	id, ph := currentTelemetryState()
	assert.NotEmpty(t, id)
	assert.NotNil(t, ph)
	flush()
	idAfter, phAfter := currentTelemetryState()
	assert.Empty(t, idAfter)
	assert.Nil(t, phAfter)
}

func TestPostHogClient_FlushAndNilSafety(t *testing.T) {
	var nilClient *posthogClient
	nilClient.Capture("sync_complete", map[string]any{"provider": "walmart"})
	nilClient.Flush(10 * time.Millisecond)

	// Unconfigured client safely ignores events.
	empty := newPostHogClient("", "", "id", nil)
	empty.Capture("sync_complete", map[string]any{"provider": "walmart"})
	empty.Flush(10 * time.Millisecond)
}

func TestScrubEvent_StripsServerName(t *testing.T) {
	event := ownedErrorEvent(&sentry.Event{
		ServerName: "Erick-MacBook-Pro.local",
		Message:    "unexpected error",
	})

	result := scrubEvent(event, nil)
	require.NotNil(t, result)
	assert.Empty(t, result.ServerName, "hostname must be stripped so real user/machine names never leak")
	assert.Equal(t, "unexpected error", result.Message)
}

func TestScrubEvent_RedactsPIIPathsEmailsOrderIDsAndHeaders(t *testing.T) {
	event := ownedErrorEvent(&sentry.Event{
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
				Value: `open /Users/erick/.amazon-go/cookies-wife.json and /Users/John Doe/.itemize/db.sqlite and /home/alice/.itemize/owners.yaml and ~/.walmart-api/cookies.json failed`,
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
	})

	result := scrubEvent(event, nil)
	require.NotNil(t, result)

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
		"John",
		"Doe",
		"db.sqlite",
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
		event := ownedErrorEvent(&sentry.Event{Exception: []sentry.Exception{{Value: "failed to fetch order " + id + ": home depot order " + id + " not found"}}})
		got := scrubEvent(event, nil).Exception[0].Value
		assert.NotContains(t, got, id)
		assert.Contains(t, got, "not found")
	}
}
