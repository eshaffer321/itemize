package telemetry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	gosync "sync"
	"time"

	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/version"
	"github.com/getsentry/sentry-go"
)

const (
	sentryPlaceholder  = "SENTRY_DSN_PLACEHOLDER"
	posthogPlaceholder = "POSTHOG_API_KEY_PLACEHOLDER"
	repoModulePrefix   = "github.com/eshaffer321/itemize/"
	telemetryModule    = repoModulePrefix + "internal/infrastructure/telemetry"
	flushTimeout       = 2 * time.Second
)

// Public client-side ingestion keys (overrideable at build time via -ldflags).
var (
	// dsn is the Sentry project DSN for unexpected error reporting only.
	dsn = "https://dd8d38ecea079b123faf44cbf4d9d3bf@o4509941888122880.ingest.us.sentry.io/4511661709197312"

	// posthogAPIKey is the public PostHog project write key ("phc_...") for
	// anonymous usage & DAU analytics.
	posthogAPIKey = "phc_w3Vs3Vs4ShPF7Nhu5HVAjh7i3Dx8Pzqn99RpHvzpWjjN"

	// posthogHost is the PostHog ingestion host (US: https://us.i.posthog.com,
	// EU: https://eu.i.posthog.com).
	posthogHost = "https://us.i.posthog.com"
)

var (
	stateMu         gosync.RWMutex
	activeInstallID string
	activePostHog   *posthogClient
)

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

func isSentryConfigured() bool {
	v := strings.TrimSpace(dsn)
	return v != "" && v != sentryPlaceholder
}

func isPostHogConfigured() bool {
	v := strings.TrimSpace(posthogAPIKey)
	h := strings.TrimSpace(posthogHost)
	return v != "" && v != posthogPlaceholder && h != ""
}

// IsEnabled reports whether telemetry is active for this run.
// Telemetry is disabled when opted out (ITEMIZE_NO_TELEMETRY or DO_NOT_TRACK=1)
// and on local dev builds unless ITEMIZE_TELEMETRY_DEV=1 is explicitly set.
func IsEnabled() bool {
	if os.Getenv("ITEMIZE_NO_TELEMETRY") != "" {
		return false
	}
	if os.Getenv("DO_NOT_TRACK") == "1" {
		return false
	}
	if environmentName() == "dev" && os.Getenv("ITEMIZE_TELEMETRY_DEV") != "1" {
		return false
	}
	return isSentryConfigured() || isPostHogConfigured()
}

func releaseVersion() string {
	v := strings.TrimSpace(version.Version)
	if v == "" || v == "dev" {
		return "dev"
	}
	return v
}

// releaseName returns the Sentry release string from build-time version metadata.
func releaseName() string {
	return "itemize@" + releaseVersion()
}

// environmentName returns the telemetry environment ("dev" for local builds, "release" for tagged builds).
func environmentName() string {
	if releaseVersion() == "dev" {
		return "dev"
	}
	return "release"
}

// Init initialises error telemetry (Sentry) and anonymous usage telemetry
// (PostHog), returning a flush function that must be deferred by the caller.
// If telemetry is disabled it returns a no-op and prints nothing.
func Init() func() {
	if !IsEnabled() {
		return func() {}
	}

	installID := loadOrCreateInstallID()
	var (
		sentryOK bool
		phClient *posthogClient
	)

	if isSentryConfigured() {
		err := sentry.Init(sentry.ClientOptions{
			Dsn:              dsn,
			Release:          releaseName(),
			Environment:      environmentName(),
			BeforeSend:       scrubEvent,
			TracesSampleRate: 0,
			// Explicitly opt out of attaching PII like IP addresses.
			SendDefaultPII: false,
		})
		if err == nil {
			sentryOK = true
		}
	}

	if isPostHogConfigured() {
		phClient = newPostHogClient(posthogAPIKey, posthogHost, installID, nil)
	}

	if !sentryOK && phClient == nil {
		return func() {}
	}

	stateMu.Lock()
	activeInstallID = installID
	activePostHog = phClient
	stateMu.Unlock()

	_, _ = fmt.Fprintln(os.Stderr, "Telemetry enabled. Set ITEMIZE_NO_TELEMETRY=1 to opt out. See https://github.com/eshaffer321/itemize#telemetry")

	return func() {
		var sentryFlush func(time.Duration) bool
		if sentryOK {
			sentryFlush = sentry.Flush
		}
		flushBackends(flushTimeout, phClient, sentryFlush)
		stateMu.Lock()
		if activePostHog == phClient {
			activePostHog = nil
		}
		activeInstallID = ""
		stateMu.Unlock()
	}
}

// flushBackends flushes PostHog and Sentry concurrently under a single shared
// deadline so shutdown never exceeds timeout even when both backends stall.
func flushBackends(timeout time.Duration, ph *posthogClient, flushSentry func(time.Duration) bool) {
	var wg gosync.WaitGroup
	if ph != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ph.Flush(timeout)
		}()
	}
	if flushSentry != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			flushSentry(timeout)
		}()
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func currentTelemetryState() (installID string, ph *posthogClient) {
	stateMu.RLock()
	defer stateMu.RUnlock()
	return activeInstallID, activePostHog
}

// SyncMeta carries safe, low-cardinality feature and backend signals for sync_complete events.
type SyncMeta struct {
	Invocation   string // "sync" or "single"
	LLMProvider  string // "openai", "openai-decisions", "chatgpt", "openrouter", "anthropic", "gemini", "claude-cli", "agy-cli", "ollama", "lmstudio", or "unknown"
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

// CaptureSync records a successful (or dry-run) sync to usage analytics (PostHog).
func CaptureSync(provider string, opts sync.Options, result *sync.Result) {
	CaptureSyncWithMeta(provider, opts, result, SyncMeta{})
}

// CaptureSyncWithMeta records a sync_complete usage event enriched with SyncMeta
// to PostHog (never to Sentry).
func CaptureSyncWithMeta(provider string, opts sync.Options, result *sync.Result, meta SyncMeta) {
	if !IsEnabled() || result == nil {
		return
	}
	_, ph := currentTelemetryState()
	if ph == nil {
		return
	}

	props := map[string]any{
		"provider":              provider,
		"dry_run":               opts.DryRun,
		"interactive":           meta.Interactive,
		"review_low":            meta.ReviewLow,
		"cache_enabled":         meta.CacheEnabled,
		"has_rules":             meta.HasRules,
		"has_sync_tag":          meta.HasSyncTag,
		"has_owner":             meta.HasOwner,
		"processed":             result.ProcessedCount,
		"skipped":               result.SkippedCount,
		"errors":                result.ErrorCount,
		"lookback_days":         opts.LookbackDays,
		"max_orders":            opts.MaxOrders,
		"force":                 opts.Force,
		"pending":               result.PendingCount,
		"refunds_processed":     result.RefundProcessedCount,
		"refunds_skipped":       result.RefundSkippedCount,
		"quit":                  result.Quit,
		"source_llm":            result.Sources.LLM,
		"source_cache":          result.Sources.Cache,
		"source_rules":          result.Sources.Rules,
		"source_user":           result.Sources.User,
		"source_low_confidence": result.Sources.LowConfidence,
	}
	if meta.Invocation != "" {
		props["invocation"] = meta.Invocation
	}
	if meta.LLMProvider != "" {
		props["llm_provider"] = meta.LLMProvider
	}

	ph.Capture("sync_complete", props)
}

// CaptureCommand records an anonymous command_run usage event to PostHog
// (never to Sentry).
func CaptureCommand(command string, meta CommandMeta) {
	command = strings.TrimSpace(command)
	if !IsEnabled() || command == "" {
		return
	}
	_, ph := currentTelemetryState()
	if ph == nil {
		return
	}

	props := make(map[string]any, len(meta.Tags)+len(meta.Extras)+1)
	for k, v := range meta.Tags {
		if k == "" || v == "" {
			continue
		}
		if k == "command" || k == "event_type" || k == "telemetry_kind" {
			continue
		}
		props[k] = v
	}
	for k, v := range meta.Extras {
		if k == "" || k == "command" || k == "event_type" || k == "telemetry_kind" {
			continue
		}
		props[k] = v
	}
	props["command"] = command

	ph.Capture("command_run", props)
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
	if errors.Is(err, procguard.ErrLocked) {
		return "lock_conflict"
	}
	if sync.IsMonarchAuthError(err) {
		return "monarch_auth"
	}
	if sync.IsProviderBlockedFailure(err) {
		return "provider_blocked"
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
		"not signed in",
		"invalid api server config",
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

// CaptureError records a low-cardinality command_error event in PostHog (no
// error text) and reports unexpected errors only to Sentry.
func CaptureError(err error, provider, stage string) {
	if !IsEnabled() || err == nil {
		return
	}

	kind := ClassifyErrorKindForProvider(err, provider)
	installID, ph := currentTelemetryState()

	if ph != nil {
		ph.Capture("command_error", map[string]any{
			"provider":   provider,
			"stage":      stage,
			"error_kind": kind,
		})
	}

	// Only unexpected errors belong in Sentry Issues; expected user-side auth,
	// blocked, lock-conflict, config, and cancellation failures are tracked as
	// counts in PostHog.
	if kind != "unexpected" {
		return
	}

	sentry.WithScope(func(scope *sentry.Scope) {
		if installID != "" {
			scope.SetUser(sentry.User{ID: installID})
		}
		scope.SetTag("provider", provider)
		scope.SetTag("stage", stage)
		scope.SetTag("error_kind", kind)
		scope.SetTag("telemetry_kind", "error")
		sentry.CaptureException(err)
	})
}

// scrubEvent is the Sentry BeforeSend hook. It is the last line of defence
// before an event leaves the process. Multiple independent passes are applied
// so that a gap in one layer is caught by another.
func scrubEvent(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
	if event == nil {
		return nil
	}

	// Gate: drop any event not explicitly emitted through telemetry.CaptureError
	// (e.g. third-party libraries like monarch-go calling sentry.CaptureException
	// directly on the global hub with raw GraphQL variables).
	if event.Tags["telemetry_kind"] != "error" {
		return nil
	}

	// Layer 1: strip identity (keeping only a valid anonymous UUID if present),
	// hostname, request context, and sensitive GraphQL context.
	event.User = sentry.User{ID: parseAnonymousUUID(event.User.ID)}
	event.Request = nil
	event.ServerName = ""
	delete(event.Contexts, "graphql")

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

	// Layer 4: scrub message, exception values, and stacktrace frame paths.
	if event.Message != "" {
		event.Message = scrubText(event.Message)
	}
	for i := range event.Exception {
		event.Exception[i].Value = scrubText(event.Exception[i].Value)
		if event.Exception[i].Stacktrace != nil {
			scrubStacktrace(event.Exception[i].Stacktrace)
		}
	}

	// Layer 5: wipe breadcrumb data — breadcrumbs can carry arbitrary key/value
	// pairs from anywhere in the call stack.
	for i := range event.Breadcrumbs {
		event.Breadcrumbs[i].Data = nil
	}

	return event
}

func scrubStacktrace(st *sentry.Stacktrace) {
	for i := range st.Frames {
		frame := &st.Frames[i]
		frame.Filename = scrubFramePath(frame.Filename, frame.Module)
		frame.AbsPath = scrubFramePath(frame.AbsPath, frame.Module)
		if frame.Module == telemetryModule || strings.HasSuffix(frame.Filename, "internal/infrastructure/telemetry/telemetry.go") {
			frame.InApp = false
		}
	}
}

// scrubFramePath strips local workstation/absolute path prefixes from stack
// frames while preserving repo-relative Go paths (cmd/, internal/, pkg/) only
// when the frame's module confirms the repository boundary. Already-relative
// paths stay unchanged, and all other absolute paths collapse to a basename-only
// placeholder so OS usernames and clone directories never reach Sentry.
func scrubFramePath(p, module string) string {
	if p == "" {
		return p
	}
	normalized := filepath.ToSlash(p)
	base := filepath.Base(normalized)

	if strings.HasPrefix(module, repoModulePrefix) {
		pkgRel := strings.TrimPrefix(module, repoModulePrefix)
		candidate := pkgRel + "/" + base
		if normalized == candidate || strings.HasSuffix(normalized, "/"+candidate) {
			return candidate
		}
	} else if module == "main" {
		if idx := strings.LastIndex(normalized, "/cmd/"); idx >= 0 {
			suffix := normalized[idx+len("/cmd/"):]
			if strings.Count(suffix, "/") == 1 {
				return "cmd/" + suffix
			}
		}
	}

	if homePathPattern.MatchString(normalized) || strings.HasPrefix(normalized, "/") || filepath.IsAbs(p) || isWindowsAbsPath(normalized) {
		return "[path]/" + base
	}
	return p
}

func isWindowsAbsPath(slashPath string) bool {
	if len(slashPath) < 3 || slashPath[1] != ':' || slashPath[2] != '/' {
		return false
	}
	c := slashPath[0]
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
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
