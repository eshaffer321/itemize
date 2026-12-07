package telemetry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/version"
	"github.com/getsentry/sentry-go"
)

// dsn is the Sentry project DSN. It is intentionally public — Sentry DSNs are
// client-side keys rate-limited at the project level.
const dsn = "https://dd8d38ecea079b123faf44cbf4d9d3bf@o4509941888122880.ingest.us.sentry.io/4511661709197312"

// tokenPattern matches whole values (extras, tags) that look like API keys.
var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_\-]{20,}$`)

// tokenSubstring finds token-like sequences embedded within longer strings
// (e.g. error messages that include a credential in the middle).
var tokenSubstring = regexp.MustCompile(`[A-Za-z0-9_\-]{20,}`)

// cookiePattern matches cookie/header-style "name=value" pairs (e.g. a raw
// Cookie or Set-Cookie header accidentally included in an error message).
// It redacts the value while keeping the cookie name for context.
var cookiePattern = regexp.MustCompile(`(?i)\b([\w\-]*(?:session|auth|token|cookie|csrf|ubid|at-main|x-main)[\w\-]*)=[^;\s"'&]+`)

var (
	headerSecretPattern  = regexp.MustCompile(`(?i)\b(authorization|x-api-key)\s*:\s*[^\r\n;,]+`)
	emailPattern         = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	homePathPattern      = regexp.MustCompile(`(?:~|/Users|/home)/[^\s"'` + "`" + `,;:\)]+`)
	orderIDPattern       = regexp.MustCompile(`(?i)\b(?:\d{3}-\d{7}-\d{7}|W[A-Z]\d{6,}|H\d{4}-\d{4,}|hd-instore-[\w\-]+)\b`)
	quotedLabelPattern   = regexp.MustCompile(`(?i)\b(owner|sync tag|tag|account|rule|item|for|category|pattern)\s+"[^"]*"`)
	validListPattern     = regexp.MustCompile(`(?i)(valid:\s*)(?:[^()\r\n]|\([^)\r\n]*\))+`)
	householdListPattern = regexp.MustCompile(`(?i)(household members\s*)\((?:[^()]|\([^)]*\))*\)`)
)

// IsEnabled reports whether telemetry is active for this run.
func IsEnabled() bool {
	if os.Getenv("ITEMIZE_NO_TELEMETRY") != "" {
		return false
	}
	if os.Getenv("DO_NOT_TRACK") == "1" {
		return false
	}
	return dsn != "SENTRY_DSN_PLACEHOLDER" && dsn != ""
}

// releaseName returns the Sentry release string from build-time version metadata.
func releaseName() string {
	v := strings.TrimSpace(version.Version)
	if v == "" || v == "dev" {
		return "itemize@dev"
	}
	return "itemize@" + v
}

// environmentName returns the Sentry environment ("dev" for local builds, "release" for tagged builds).
func environmentName() string {
	v := strings.TrimSpace(version.Version)
	if v == "" || v == "dev" {
		return "dev"
	}
	return "release"
}

// Init initialises Sentry and returns a flush function that must be deferred by
// the caller. If telemetry is disabled it returns a no-op and prints nothing.
func Init() func() {
	if !IsEnabled() {
		return func() {}
	}

	err := sentry.Init(sentry.ClientOptions{
		Dsn:              dsn,
		Release:          releaseName(),
		Environment:      environmentName(),
		BeforeSend:       scrubEvent,
		TracesSampleRate: 0,
		// Explicitly opt out of attaching PII like IP addresses.
		SendDefaultPII: false,
	})
	if err != nil {
		// Non-fatal: telemetry failure must never break the CLI.
		return func() {}
	}

	_, _ = fmt.Fprintln(os.Stderr, "Telemetry enabled. Set ITEMIZE_NO_TELEMETRY=1 to opt out. See https://github.com/eshaffer321/itemize#telemetry")

	return func() {
		sentry.Flush(2 * time.Second)
	}
}

// SyncMeta carries safe, low-cardinality feature and backend signals for sync_complete events.
type SyncMeta struct {
	Invocation   string // "sync" or "single"
	LLMProvider  string // "openai", "openai-decisions", "chatgpt", "openrouter", "anthropic", "gemini", "claude-cli", "ollama", "lmstudio", or "unknown"
	Interactive  bool
	ReviewLow    bool
	CacheEnabled bool
	HasRules     bool
	HasSyncTag   bool
	HasOwner     bool
}

// CommandMeta carries safe tags and numeric/boolean extras for command_run events.
type CommandMeta struct {
	Tags   map[string]string
	Extras map[string]any
}

// CaptureSync records a successful (or dry-run) sync as a Sentry message event
// so the dashboard shows usage broken down by provider and flag combination.
func CaptureSync(provider string, opts sync.Options, result *sync.Result) {
	CaptureSyncWithMeta(provider, opts, result, SyncMeta{})
}

// CaptureSyncWithMeta records a sync_complete usage event enriched with SyncMeta.
func CaptureSyncWithMeta(provider string, opts sync.Options, result *sync.Result, meta SyncMeta) {
	if !IsEnabled() || result == nil {
		return
	}
	sentry.WithScope(func(scope *sentry.Scope) {
		scope.SetTag("provider", provider)
		scope.SetTag("dry_run", strconv.FormatBool(opts.DryRun))
		scope.SetTag("event_type", "sync_complete")
		scope.SetTag("telemetry_kind", "usage")
		if meta.Invocation != "" {
			scope.SetTag("invocation", meta.Invocation)
		}
		if meta.LLMProvider != "" {
			scope.SetTag("llm_provider", meta.LLMProvider)
		}
		scope.SetTag("interactive", strconv.FormatBool(meta.Interactive))
		scope.SetTag("review_low", strconv.FormatBool(meta.ReviewLow))
		scope.SetTag("cache_enabled", strconv.FormatBool(meta.CacheEnabled))
		scope.SetTag("has_rules", strconv.FormatBool(meta.HasRules))
		scope.SetTag("has_sync_tag", strconv.FormatBool(meta.HasSyncTag))
		scope.SetTag("has_owner", strconv.FormatBool(meta.HasOwner))

		scope.SetExtra("processed", result.ProcessedCount)
		scope.SetExtra("skipped", result.SkippedCount)
		scope.SetExtra("errors", result.ErrorCount)
		scope.SetExtra("lookback_days", opts.LookbackDays)
		scope.SetExtra("max_orders", opts.MaxOrders)
		scope.SetExtra("force", opts.Force)
		scope.SetExtra("pending", result.PendingCount)
		scope.SetExtra("refunds_processed", result.RefundProcessedCount)
		scope.SetExtra("refunds_skipped", result.RefundSkippedCount)
		scope.SetExtra("quit", result.Quit)
		scope.SetExtra("source_llm", result.Sources.LLM)
		scope.SetExtra("source_cache", result.Sources.Cache)
		scope.SetExtra("source_rules", result.Sources.Rules)
		scope.SetExtra("source_user", result.Sources.User)
		scope.SetExtra("source_low_confidence", result.Sources.LowConfidence)
		sentry.CaptureMessage("sync_complete")
	})
}

// CaptureCommand records an anonymous command_run usage event.
func CaptureCommand(command string, meta CommandMeta) {
	command = strings.TrimSpace(command)
	if !IsEnabled() || command == "" {
		return
	}
	sentry.WithScope(func(scope *sentry.Scope) {
		for k, v := range meta.Tags {
			if k == "" || v == "" {
				continue
			}
			if k == "command" || k == "event_type" || k == "telemetry_kind" {
				continue
			}
			scope.SetTag(k, v)
		}
		scope.SetTag("command", command)
		scope.SetTag("event_type", "command_run")
		scope.SetTag("telemetry_kind", "usage")
		for k, v := range meta.Extras {
			if k == "" {
				continue
			}
			scope.SetExtra(k, v)
		}
		sentry.CaptureMessage("command_run")
	})
}

// ClassifyErrorKind categorizes an error into a low-cardinality error_kind tag.
func ClassifyErrorKind(err error) string {
	return ClassifyErrorKindForProvider(err, "")
}

// ClassifyErrorKindForProvider categorizes an error into a low-cardinality
// error_kind string, scoping provider_auth detection to retail providers.
func ClassifyErrorKindForProvider(err error, provider string) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "canceled"
	}
	if sync.IsMonarchAuthError(err) {
		return "monarch_auth"
	}
	lower := strings.ToLower(err.Error())
	configMarkers := []string{
		"not set",
		"no llm api key",
		"invalid categorizer rules",
		"no runnable sync targets",
		"not a terminal",
		"flag provided",
		"unknown provider",
		"unknown categorizer provider",
		"unknown target",
		"invalid target",
		"invalid account name",
		"0 eligible",
		"unknown monarch owner",
		"ambiguous monarch owner",
		"invalid openai_base_url",
		"not found in path",
	}
	for _, marker := range configMarkers {
		if strings.Contains(lower, marker) {
			return "config"
		}
	}
	if (provider == "" || isRetailProvider(provider)) && sync.IsProviderAuthFailure(err) {
		return "provider_auth"
	}
	return "unexpected"
}

func isRetailProvider(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "walmart", "costco", "amazon", "target", "homedepot":
		return true
	default:
		return false
	}
}

// CaptureError records a fatal error with the provider and stage it occurred in.
func CaptureError(err error, provider, stage string) {
	if !IsEnabled() || err == nil {
		return
	}
	sentry.WithScope(func(scope *sentry.Scope) {
		scope.SetTag("provider", provider)
		scope.SetTag("stage", stage)
		scope.SetTag("error_kind", ClassifyErrorKindForProvider(err, provider))
		scope.SetTag("telemetry_kind", "error")
		sentry.CaptureException(err)
	})
}

// scrubEvent is the Sentry BeforeSend hook. It is the last line of defence
// before an event leaves the process. Multiple independent passes are applied
// so that a gap in one layer is caught by another.
func scrubEvent(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
	// Layer 1: strip identity, hostname, and request context entirely.
	event.User = sentry.User{}
	event.Request = nil
	event.ServerName = ""

	// Layer 2: scrub Extras — drop any string value containing tokens, cookies, headers, emails, or paths.
	for k, v := range event.Extra {
		if s, ok := v.(string); ok && hasSensitiveValue(s) {
			delete(event.Extra, k)
		}
	}

	// Layer 3: scrub Tags — same rule.
	for k, v := range event.Tags {
		if hasSensitiveValue(v) {
			delete(event.Tags, k)
		}
	}

	// Layer 4: scrub message and exception values for credentials, headers,
	// emails, local paths, order IDs, and quoted user values.
	if event.Message != "" {
		event.Message = scrubText(event.Message)
	}
	for i := range event.Exception {
		event.Exception[i].Value = scrubText(event.Exception[i].Value)
	}

	// Layer 5: wipe breadcrumb data — breadcrumbs can carry arbitrary key/value
	// pairs from anywhere in the call stack.
	for i := range event.Breadcrumbs {
		event.Breadcrumbs[i].Data = nil
	}

	return event
}

func hasSensitiveValue(s string) bool {
	return tokenPattern.MatchString(s) ||
		tokenSubstring.MatchString(s) ||
		cookiePattern.MatchString(s) ||
		headerSecretPattern.MatchString(s) ||
		emailPattern.MatchString(s) ||
		homePathPattern.MatchString(s)
}

func scrubText(s string) string {
	v := headerSecretPattern.ReplaceAllString(s, "$1: [redacted]")
	v = cookiePattern.ReplaceAllString(v, "$1=[redacted]")
	v = emailPattern.ReplaceAllString(v, "[email]")
	v = homePathPattern.ReplaceAllString(v, "[path]")
	v = orderIDPattern.ReplaceAllString(v, "[order-id]")
	v = validListPattern.ReplaceAllString(v, "$1[redacted]")
	v = householdListPattern.ReplaceAllString(v, "$1([redacted])")
	v = quotedLabelPattern.ReplaceAllString(v, `$1 "[redacted]"`)
	return tokenSubstring.ReplaceAllString(v, "[redacted]")
}
