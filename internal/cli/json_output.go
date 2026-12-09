package cli

import (
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/infrastructure/telemetry"
)

// Predictable CLI exit codes for agent and cron orchestration.
const (
	ExitCodeOK    = 0 // Clean success (zero target failures, zero order errors)
	ExitCodeError = 1 // General/config/storage error or partial/target/order failure
	ExitCodeUsage = 2 // CLI flag or usage error
	ExitCodeAuth  = 3 // Authentication failure (Monarch cookie or retailer session)
)

// StructuredError represents a classified CLI error in JSON output.
type StructuredError struct {
	Kind       string `json:"kind"`
	Message    string `json:"message"`
	Fix        string `json:"fix,omitempty"`
	Stage      string `json:"stage,omitempty"`
	Provider   string `json:"provider,omitempty"`
	Account    string `json:"account,omitempty"`
	AccountKey string `json:"account_key,omitempty"`
}

// ReviewItemAlert identifies a low-confidence or review-flagged categorized item.
type ReviewItemAlert struct {
	Provider      string  `json:"provider"`
	Account       string  `json:"account,omitempty"`
	AccountKey    string  `json:"account_key,omitempty"`
	OrderID       string  `json:"order_id"`
	OrderDate     string  `json:"order_date,omitempty"`
	TransactionID string  `json:"transaction_id,omitempty"`
	ItemName      string  `json:"item_name"`
	Price         float64 `json:"price"`
	Quantity      int     `json:"quantity"`
	CategoryID    string  `json:"category_id,omitempty"`
	CategoryName  string  `json:"category_name,omitempty"`
	Source        string  `json:"source,omitempty"`
	CacheSource   string  `json:"cache_source,omitempty"`
	Confidence    float64 `json:"confidence,omitempty"`
	NeedsReview   bool    `json:"needs_review"`
}

// StaleUnmatchedAlert captures an open stale (>5d) unmatched order requiring attention.
type StaleUnmatchedAlert struct {
	OrderID         string  `json:"order_id"`
	Provider        string  `json:"provider"`
	Account         string  `json:"account,omitempty"`
	Target          string  `json:"target"`
	OrderDate       string  `json:"order_date,omitempty"`
	OrderTotal      float64 `json:"order_total"`
	AgeDays         int     `json:"age_days"`
	AttemptCount    int     `json:"attempt_count"`
	OutsideLookback bool    `json:"outside_lookback"`
	Reason          string  `json:"reason,omitempty"`
	Detail          string  `json:"detail,omitempty"`
	RetryCommand    string  `json:"retry_command,omitempty"`
}

// SyncOrderSummary captures an unmatched order from the current sync run.
type SyncOrderSummary struct {
	Provider   string  `json:"provider"`
	Account    string  `json:"account,omitempty"`
	AccountKey string  `json:"account_key,omitempty"`
	OrderID    string  `json:"order_id"`
	OrderDate  string  `json:"order_date,omitempty"`
	OrderTotal float64 `json:"order_total"`
	Reason     string  `json:"reason,omitempty"`
}

// SyncActionRequired aggregates actionable conditions for callers and cron wrappers.
type SyncActionRequired struct {
	AuthErrors     []StructuredError     `json:"auth_errors"`
	ReviewItems    []ReviewItemAlert     `json:"review_items"`
	Unmatched      []SyncOrderSummary    `json:"unmatched"`
	StaleUnmatched []StaleUnmatchedAlert `json:"stale_unmatched"`
}

// SourceCountsJSON breaks down item categorization sources.
type SourceCountsJSON struct {
	Rules         int `json:"rules"`
	Cache         int `json:"cache"`
	User          int `json:"user"`
	LLM           int `json:"llm"`
	Unassigned    int `json:"unassigned"`
	LowConfidence int `json:"low_confidence"`
}

// SyncCountsJSON summarizes order outcomes for a single sync target.
type SyncCountsJSON struct {
	Fetched         int `json:"fetched"`
	Matched         int `json:"matched"`
	Split           int `json:"split"`
	Processed       int `json:"processed"`
	Pending         int `json:"pending"`
	Skipped         int `json:"skipped"`
	Unmatched       int `json:"unmatched"`
	Failed          int `json:"failed"`
	RefundProcessed int `json:"refund_processed,omitempty"`
	RefundSkipped   int `json:"refund_skipped,omitempty"`
}

// SyncItemJSON captures one categorized item in JSON order reports.
type SyncItemJSON struct {
	Name        string  `json:"name"`
	Price       float64 `json:"price"`
	Quantity    int     `json:"quantity"`
	Source      string  `json:"source,omitempty"`
	CacheSource string  `json:"cache_source,omitempty"`
	Confidence  float64 `json:"confidence,omitempty"`
	NeedsReview bool    `json:"needs_review"`
}

// SyncSplitJSON captures one category allocation within a JSON order report.
type SyncSplitJSON struct {
	CategoryID   string         `json:"category_id,omitempty"`
	CategoryName string         `json:"category_name"`
	Amount       float64        `json:"amount"`
	Items        []SyncItemJSON `json:"items"`
}

// SyncOrderJSON captures one order outcome in JSON sync output.
type SyncOrderJSON struct {
	OrderID                 string          `json:"order_id"`
	OrderDate               string          `json:"order_date,omitempty"`
	OrderTotal              float64         `json:"order_total"`
	Outcome                 string          `json:"outcome"`
	Reason                  string          `json:"reason,omitempty"`
	TransactionID           string          `json:"transaction_id,omitempty"`
	TransactionAmount       float64         `json:"transaction_amount,omitempty"`
	MatchedTransactionCount int             `json:"matched_transaction_count,omitempty"`
	Splits                  []SyncSplitJSON `json:"splits"`
	Refunds                 []SyncOrderJSON `json:"refunds,omitempty"`
	GroupSize               int             `json:"group_size,omitempty"`
	GroupItems              []string        `json:"group_items,omitempty"`
}

// ProviderSyncJSONOutput is the structured payload for `itemize <provider> -json`.
type ProviderSyncJSONOutput struct {
	OK              bool               `json:"ok"`
	Command         string             `json:"command"`
	Provider        string             `json:"provider"`
	Account         string             `json:"account,omitempty"`
	Owner           string             `json:"owner,omitempty"`
	DryRun          bool               `json:"dry_run"`
	LookbackDays    int                `json:"lookback_days"`
	MaxOrders       int                `json:"max_orders"`
	Force           bool               `json:"force"`
	NoCache         bool               `json:"no_cache"`
	OrderID         string             `json:"order_id,omitempty"`
	RunID           int64              `json:"run_id,omitempty"`
	Timestamp       string             `json:"timestamp"`
	DurationMs      int64              `json:"duration_ms"`
	ReviewThreshold float64            `json:"review_threshold"`
	Quit            bool               `json:"quit,omitempty"`
	Summary         SyncCountsJSON     `json:"summary"`
	Categorization  SourceCountsJSON   `json:"categorization"`
	Orders          []SyncOrderJSON    `json:"orders"`
	Errors          []string           `json:"errors"`
	Error           *StructuredError   `json:"error,omitempty"`
	ActionRequired  SyncActionRequired `json:"action_required"`
}

// MultiSyncTargetJSON captures one target's execution outcome inside `itemize sync -json`.
type MultiSyncTargetJSON struct {
	Provider       string           `json:"provider"`
	Account        string           `json:"account,omitempty"`
	AccountKey     string           `json:"account_key,omitempty"`
	DisplayName    string           `json:"display_name"`
	Owner          string           `json:"owner,omitempty"`
	LookbackDays   int              `json:"lookback_days"`
	MaxOrders      int              `json:"max_orders"`
	RunID          int64            `json:"run_id,omitempty"`
	DurationMs     int64            `json:"duration_ms"`
	OK             bool             `json:"ok"`
	Quit           bool             `json:"quit,omitempty"`
	Summary        SyncCountsJSON   `json:"summary"`
	Categorization SourceCountsJSON `json:"categorization"`
	Orders         []SyncOrderJSON  `json:"orders"`
	Errors         []string         `json:"errors"`
	Error          *StructuredError `json:"error,omitempty"`
}

// SkippedTargetJSON captures a target skipped during discovery/filtering.
type SkippedTargetJSON struct {
	Provider    string `json:"provider"`
	Account     string `json:"account,omitempty"`
	DisplayName string `json:"display_name"`
	Reason      string `json:"reason"`
}

// PreflightJSON captures upfront Monarch validation results.
type PreflightJSON struct {
	TotalCategories    int `json:"total_categories"`
	EligibleCategories int `json:"eligible_categories"`
}

// MultiSyncCountsJSON aggregates counts across all targets in `itemize sync -json`.
type MultiSyncCountsJSON struct {
	TargetsRun      int `json:"targets_run"`
	TargetsFailed   int `json:"targets_failed"`
	TargetsSkipped  int `json:"targets_skipped"`
	Fetched         int `json:"fetched"`
	Matched         int `json:"matched"`
	Split           int `json:"split"`
	Processed       int `json:"processed"`
	Pending         int `json:"pending"`
	Skipped         int `json:"skipped"`
	Unmatched       int `json:"unmatched"`
	Failed          int `json:"failed"`
	RefundProcessed int `json:"refund_processed,omitempty"`
	RefundSkipped   int `json:"refund_skipped,omitempty"`
}

// MultiSyncJSONOutput is the structured payload for `itemize sync -json`.
type MultiSyncJSONOutput struct {
	OK              bool                  `json:"ok"`
	Command         string                `json:"command"`
	DryRun          bool                  `json:"dry_run"`
	LookbackDays    *int                  `json:"lookback_days,omitempty"`
	MaxOrders       *int                  `json:"max_orders,omitempty"`
	Force           bool                  `json:"force"`
	NoCache         bool                  `json:"no_cache"`
	FailFast        bool                  `json:"fail_fast"`
	Timestamp       string                `json:"timestamp"`
	DurationMs      int64                 `json:"duration_ms"`
	ReviewThreshold float64               `json:"review_threshold"`
	Quit            bool                  `json:"quit,omitempty"`
	Preflight       *PreflightJSON        `json:"preflight,omitempty"`
	Summary         MultiSyncCountsJSON   `json:"summary"`
	Categorization  SourceCountsJSON      `json:"categorization"`
	Targets         []MultiSyncTargetJSON `json:"targets"`
	SkippedTargets  []SkippedTargetJSON   `json:"skipped_targets"`
	Error           *StructuredError      `json:"error,omitempty"`
	ActionRequired  SyncActionRequired    `json:"action_required"`
}

// CommandErrorJSONOutput is the structured error payload for JSON-capable commands
// such as `status -json`, `history -json`, and `unmatched -json`.
type CommandErrorJSONOutput struct {
	OK        bool             `json:"ok"`
	Command   string           `json:"command"`
	Timestamp string           `json:"timestamp"`
	Error     *StructuredError `json:"error"`
}

// AmazonAccountJSON represents one saved Amazon account in `-list-accounts -json`.
type AmazonAccountJSON struct {
	Account string `json:"account"`
	Owner   string `json:"owner,omitempty"`
}

// AmazonListAccountsJSONOutput is the structured payload for `itemize amazon -list-accounts -json`.
type AmazonListAccountsJSONOutput struct {
	OK       bool                `json:"ok"`
	Command  string              `json:"command"`
	Action   string              `json:"action"`
	Accounts []AmazonAccountJSON `json:"accounts"`
}

// HasJSONFlag is an early-error hint where callers cannot receive parsed flags,
// including delegated commands and parsers that fail before returning options.
// Commands with registered flag metadata should prefer resolveFlagJSON.
func HasJSONFlag(args []string) bool { return scanBoolFlag(args, "json", true) }

// scanBoolFlag is an early-error hint, not a full parser: it scans through
// positional values because some commands accept flags after positionals.
// When defaultOnInvalid is true, malformed "=value" forms count as enabled
// so "-json=invalid" still emits a structured JSON error.
// Parsed flag values remain authoritative after successful parsing.
func scanBoolFlag(args []string, name string, defaultOnInvalid bool) bool {
	enabled := false
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "-"+name || arg == "--"+name {
			enabled = true
			continue
		}
		for _, prefix := range []string{"-" + name + "=", "--" + name + "="} {
			if strings.HasPrefix(arg, prefix) {
				if value, err := strconv.ParseBool(strings.TrimPrefix(arg, prefix)); err == nil {
					enabled = value
				} else if defaultOnInvalid {
					enabled = true
				}
			}
		}
	}
	return enabled
}

type usageError struct {
	err error
}

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

func asUsageError(err error) error {
	if err == nil {
		return nil
	}
	return &usageError{err: err}
}

func isUsageError(err error) bool {
	var ue *usageError
	return errors.As(err, &ue)
}

type jsonWrittenError struct {
	err      error
	exitCode int
}

func (e *jsonWrittenError) Error() string { return e.err.Error() }
func (e *jsonWrittenError) Unwrap() error { return e.err }

type jsonModeError struct {
	err     error
	enabled bool
}

func (e *jsonModeError) Error() string { return e.err.Error() }
func (e *jsonModeError) Unwrap() error { return e.err }

func wrapJSONMode(err *error, enabled *bool) {
	if *err != nil && !errors.Is(*err, flag.ErrHelp) {
		*err = &jsonModeError{err: *err, enabled: *enabled}
	}
}

func jsonErrorEnabled(err error, fallbackArgs []string) bool {
	var jme *jsonModeError
	if errors.As(err, &jme) {
		return jme.enabled
	}
	return HasJSONFlag(fallbackArgs)
}

func newEmptyActionRequired() SyncActionRequired {
	return SyncActionRequired{
		AuthErrors:     []StructuredError{},
		ReviewItems:    []ReviewItemAlert{},
		Unmatched:      []SyncOrderSummary{},
		StaleUnmatched: []StaleUnmatchedAlert{},
	}
}

func classifyCLIError(err error, provider, account, cookieFile, stage string) *StructuredError {
	if err == nil {
		return nil
	}
	unwrapped := unwrapStagedError(err)
	kind := telemetry.ClassifyErrorKindForProvider(unwrapped, provider)
	if kind == "" {
		kind = "unexpected"
	}

	var fix string
	switch kind {
	case "monarch_auth":
		if strings.Contains(strings.ToLower(unwrapped.Error()), "cookie not set") {
			fix = clients.MonarchCookieSetHint
		} else {
			fix = clients.MonarchCookieFixHint
		}
	case "provider_auth":
		if provider != "" {
			fix = targets.FixCommand(provider, account, cookieFile)
		}
	}

	if stage == "" {
		stage = errorStage(err, "")
	}

	return &StructuredError{
		Kind:     kind,
		Message:  unwrapped.Error(),
		Fix:      fix,
		Stage:    stage,
		Provider: provider,
		Account:  account,
	}
}

func isAuthErrorKind(kind string) bool {
	return kind == "monarch_auth" || kind == "provider_auth"
}

func isAuthError(err error, provider string) bool {
	if err == nil {
		return false
	}
	return isAuthErrorKind(telemetry.ClassifyErrorKindForProvider(unwrapStagedError(err), provider))
}

func exitCodeForError(err error, provider string) int {
	if err == nil {
		return ExitCodeOK
	}
	if isAuthError(err, provider) {
		return ExitCodeAuth
	}
	return ExitCodeError
}

func exitCodeForProviderSync(res *sync.Result, provider string) int {
	if res == nil {
		return ExitCodeOK
	}
	for _, e := range res.Errors {
		if isAuthError(e, provider) {
			return ExitCodeAuth
		}
	}
	for _, e := range res.NonOrderErrors {
		if isAuthError(e, provider) {
			return ExitCodeAuth
		}
	}
	if res.ErrorCount > 0 {
		return ExitCodeError
	}
	return ExitCodeOK
}

func targetRunError(tr sync.TargetRunResult, cookieFile string) *StructuredError {
	if tr.Err == nil {
		return nil
	}
	se := classifyCLIError(tr.Err, tr.Target.Provider, tr.Target.Account, cookieFile, "sync")
	se.AccountKey = tr.Target.Account
	se.Account = tr.Target.DisplayAccount()
	if !tr.Target.Configured && se.Kind != "monarch_auth" {
		se.Kind = "provider_auth"
	}
	if tr.FixHint != "" {
		if se.Kind != "monarch_auth" {
			se.Kind = "provider_auth"
		}
		se.Fix = tr.FixHint
	}
	return se
}

func exitCodeForMultiSync(res *sync.MultiRunResult) int {
	if res == nil {
		return ExitCodeOK
	}
	for _, tr := range res.Targets {
		if tr.Err != nil {
			if se := targetRunError(tr, ""); se != nil && isAuthErrorKind(se.Kind) {
				return ExitCodeAuth
			}
		}
		if tr.Result != nil && exitCodeForProviderSync(tr.Result, tr.Target.Provider) == ExitCodeAuth {
			return ExitCodeAuth
		}
	}
	if res.HasTargetFailures() || res.TotalOrderErrors > 0 {
		return ExitCodeError
	}
	return ExitCodeOK
}

func itemNeedsReview(item sync.ItemReport, threshold float64) bool {
	threshold = sync.EffectiveReviewThreshold(threshold)
	if item.NeedsReview {
		return true
	}
	if item.Source == categorizer.SourceLLM && (item.ConfidenceUnknown || item.Confidence < threshold) {
		return true
	}
	if item.Source == categorizer.SourceCache && item.CacheSource == categorizer.SourceLLM && (item.ConfidenceUnknown || item.Confidence < threshold) {
		return true
	}
	return false
}

func toSourceCountsJSON(s sync.SourceCounts) SourceCountsJSON {
	return SourceCountsJSON{
		Rules:         s.Rules,
		Cache:         s.Cache,
		User:          s.User,
		LLM:           s.LLM,
		Unassigned:    s.Unassigned,
		LowConfidence: s.LowConfidence,
	}
}

func computeSyncCountsJSON(res *sync.Result) SyncCountsJSON {
	if res == nil {
		return SyncCountsJSON{}
	}
	nonPendingSkipped := res.SkippedCount - res.PendingCount - res.UnmatchedCount
	if nonPendingSkipped < 0 {
		nonPendingSkipped = 0
	}

	var matched, split int
	if len(res.OrderReports) > 0 {
		for _, r := range res.OrderReports {
			if r.Outcome == sync.OutcomeProcessed ||
				r.Outcome == sync.OutcomeReconciled ||
				r.Outcome == sync.OutcomeRefund ||
				r.Outcome == sync.OutcomeRefundGroup ||
				r.TransactionID != "" ||
				r.MatchedTransactionCount > 0 {
				matched++
			}
			if len(r.Splits) > 1 {
				split++
			}
		}
	} else {
		matched = res.ProcessedCount + res.RefundProcessedCount
	}

	return SyncCountsJSON{
		Fetched:         res.FetchSummary.OrdersFetched,
		Matched:         matched,
		Split:           split,
		Processed:       res.ProcessedCount,
		Pending:         res.PendingCount,
		Skipped:         nonPendingSkipped,
		Unmatched:       res.UnmatchedCount,
		Failed:          res.ErrorCount,
		RefundProcessed: res.RefundProcessedCount,
		RefundSkipped:   res.RefundSkippedCount,
	}
}

func toSyncOrderJSON(r sync.OrderReport, defaultThreshold float64) SyncOrderJSON {
	threshold := sync.EffectiveReviewThreshold(r.ReviewThreshold)
	if r.ReviewThreshold <= 0 {
		threshold = sync.EffectiveReviewThreshold(defaultThreshold)
	}

	splits := make([]SyncSplitJSON, 0, len(r.Splits))
	for _, sp := range r.Splits {
		items := make([]SyncItemJSON, 0, len(sp.Items))
		for _, it := range sp.Items {
			items = append(items, SyncItemJSON{
				Name:        it.Name,
				Price:       it.Price,
				Quantity:    it.Quantity,
				Source:      it.Source,
				CacheSource: it.CacheSource,
				Confidence:  it.Confidence,
				NeedsReview: itemNeedsReview(it, threshold),
			})
		}
		splits = append(splits, SyncSplitJSON{
			CategoryID:   sp.CategoryID,
			CategoryName: sp.CategoryName,
			Amount:       sp.Amount,
			Items:        items,
		})
	}

	var refunds []SyncOrderJSON
	if len(r.Refunds) > 0 {
		refunds = make([]SyncOrderJSON, 0, len(r.Refunds))
		for _, rf := range r.Refunds {
			refunds = append(refunds, toSyncOrderJSON(rf, threshold))
		}
	}

	var groupItems []string
	if len(r.GroupItems) > 0 {
		groupItems = append([]string(nil), r.GroupItems...)
	}

	return SyncOrderJSON{
		OrderID:                 r.OrderID,
		OrderDate:               formatDate(r.OrderDate),
		OrderTotal:              r.OrderTotal,
		Outcome:                 string(r.Outcome),
		Reason:                  r.Reason,
		TransactionID:           r.TransactionID,
		TransactionAmount:       r.TransactionAmount,
		MatchedTransactionCount: r.MatchedTransactionCount,
		Splits:                  splits,
		Refunds:                 refunds,
		GroupSize:               r.GroupSize,
		GroupItems:              groupItems,
	}
}

func collectOrderActionItems(
	provider string,
	account string,
	accountKey string,
	reports []sync.OrderReport,
	defaultThreshold float64,
	action *SyncActionRequired,
) {
	for _, r := range reports {
		if r.Outcome == sync.OutcomeUnmatched {
			action.Unmatched = append(action.Unmatched, SyncOrderSummary{
				Provider:   provider,
				Account:    account,
				AccountKey: accountKey,
				OrderID:    r.OrderID,
				OrderDate:  formatDate(r.OrderDate),
				OrderTotal: r.OrderTotal,
				Reason:     r.Reason,
			})
		}
		collectReportReviewItems(provider, account, accountKey, r, defaultThreshold, &action.ReviewItems)
	}
}

func collectReportReviewItems(
	provider string,
	account string,
	accountKey string,
	r sync.OrderReport,
	defaultThreshold float64,
	out *[]ReviewItemAlert,
) {
	threshold := sync.EffectiveReviewThreshold(r.ReviewThreshold)
	if r.ReviewThreshold <= 0 {
		threshold = sync.EffectiveReviewThreshold(defaultThreshold)
	}
	orderDate := formatDate(r.OrderDate)
	for _, sp := range r.Splits {
		for _, it := range sp.Items {
			if !itemNeedsReview(it, threshold) {
				continue
			}
			*out = append(*out, ReviewItemAlert{
				Provider:      provider,
				Account:       account,
				AccountKey:    accountKey,
				OrderID:       r.OrderID,
				OrderDate:     orderDate,
				TransactionID: r.TransactionID,
				ItemName:      it.Name,
				Price:         it.Price,
				Quantity:      it.Quantity,
				CategoryID:    sp.CategoryID,
				CategoryName:  sp.CategoryName,
				Source:        it.Source,
				CacheSource:   it.CacheSource,
				Confidence:    it.Confidence,
				NeedsReview:   true,
			})
		}
	}
	for _, rf := range r.Refunds {
		collectReportReviewItems(provider, account, accountKey, rf, threshold, out)
	}
}

func appendUniqueAuthError(dst *[]StructuredError, se StructuredError) {
	if dst == nil {
		return
	}
	key := se.Provider + ":" + se.Account + ":" + se.AccountKey + ":" + se.Kind + ":" + se.Message
	for _, existing := range *dst {
		existingKey := existing.Provider + ":" + existing.Account + ":" + existing.AccountKey + ":" + existing.Kind + ":" + existing.Message
		if existingKey == key {
			return
		}
	}
	*dst = append(*dst, se)
}

func appendResultAuthErrors(res *sync.Result, provider, account, accountKey, cookieFile string, dst *[]StructuredError) {
	if res == nil || dst == nil {
		return
	}
	add := func(err error) {
		if err == nil || !isAuthError(err, provider) {
			return
		}
		se := classifyCLIError(err, provider, accountKey, cookieFile, "sync")
		if se == nil {
			return
		}
		se.Account = account
		se.AccountKey = accountKey
		appendUniqueAuthError(dst, *se)
	}
	for _, e := range res.Errors {
		add(e)
	}
	for _, e := range res.NonOrderErrors {
		add(e)
	}
}

func toStaleUnmatchedAlerts(items []staleUnmatchedItem) []StaleUnmatchedAlert {
	alerts := make([]StaleUnmatchedAlert, 0, len(items))
	for _, m := range items {
		e := m.entry
		alerts = append(alerts, StaleUnmatchedAlert{
			OrderID:         e.OrderID,
			Provider:        e.Provider,
			Account:         e.Account,
			Target:          targets.FormatDisplayName(e.Provider, e.Account),
			OrderDate:       formatDate(e.OrderDate),
			OrderTotal:      e.OrderTotal,
			AgeDays:         m.ageDays,
			AttemptCount:    e.AttemptCount,
			OutsideLookback: m.outsideLookback,
			Reason:          e.Reason,
			Detail:          m.detail,
			RetryCommand:    m.retryCommand,
		})
	}
	return alerts
}

func buildProviderSyncJSONOutput(
	provider string,
	account string,
	owner string,
	flags SyncFlags,
	res *sync.Result,
	repo storage.UnmatchedOrderRepository,
	now time.Time,
	duration time.Duration,
) (ProviderSyncJSONOutput, error) {
	if now.IsZero() {
		now = time.Now()
	}
	out := ProviderSyncJSONOutput{
		OK:             true,
		Command:        provider,
		Provider:       provider,
		Account:        account,
		Owner:          owner,
		DryRun:         flags.DryRun,
		LookbackDays:   flags.LookbackDays,
		MaxOrders:      flags.MaxOrders,
		Force:          flags.Force,
		NoCache:        flags.NoCache,
		OrderID:        flags.OrderID,
		Timestamp:      now.UTC().Format(time.RFC3339),
		DurationMs:     duration.Milliseconds(),
		Orders:         []SyncOrderJSON{},
		Errors:         []string{},
		ActionRequired: newEmptyActionRequired(),
	}

	if res != nil {
		if out.Owner == "" {
			out.Owner = res.FetchSummary.Owner
		}
		out.RunID = res.RunID
		out.Quit = res.Quit
		out.ReviewThreshold = sync.EffectiveReviewThreshold(res.ReviewThreshold)
		out.Summary = computeSyncCountsJSON(res)
		out.Categorization = toSourceCountsJSON(res.Sources)
		out.Orders = make([]SyncOrderJSON, 0, len(res.OrderReports))
		for _, r := range res.OrderReports {
			out.Orders = append(out.Orders, toSyncOrderJSON(r, out.ReviewThreshold))
		}
		for _, e := range res.Errors {
			if e != nil {
				out.Errors = append(out.Errors, e.Error())
			}
		}
		if res.ErrorCount > 0 {
			out.OK = false
		}
		collectOrderActionItems(provider, account, account, res.OrderReports, out.ReviewThreshold, &out.ActionRequired)
		appendResultAuthErrors(res, provider, account, account, "", &out.ActionRequired.AuthErrors)
	} else {
		out.ReviewThreshold = sync.LowConfidenceThreshold
	}

	var staleErr error
	if repo != nil && flags.OrderID == "" {
		var stale []staleUnmatchedItem
		stale, staleErr = collectStaleUnmatched(repo, staleScopesForProvider(provider, account, flags.LookbackDays, true), now)
		out.ActionRequired.StaleUnmatched = toStaleUnmatchedAlerts(stale)
		if staleErr != nil {
			wrapped := fmt.Errorf("list stale unmatched orders: %w", staleErr)
			out.OK = false
			out.Errors = append(out.Errors, wrapped.Error())
			if out.Error == nil {
				out.Error = classifyCLIError(wrapped, provider, account, "", "stale_unmatched")
			}
			staleErr = wrapped
		}
	}

	return out, staleErr
}

func buildProviderSyncErrorJSONOutput(
	provider string,
	account string,
	owner string,
	flags SyncFlags,
	cookieFile string,
	err error,
	now time.Time,
) ProviderSyncJSONOutput {
	if now.IsZero() {
		now = time.Now()
	}
	se := classifyCLIError(err, provider, account, cookieFile, "")
	action := newEmptyActionRequired()
	if se != nil && isAuthErrorKind(se.Kind) {
		action.AuthErrors = append(action.AuthErrors, *se)
	}
	return ProviderSyncJSONOutput{
		OK:             false,
		Command:        provider,
		Provider:       provider,
		Account:        account,
		Owner:          owner,
		DryRun:         flags.DryRun,
		LookbackDays:   flags.LookbackDays,
		MaxOrders:      flags.MaxOrders,
		Force:          flags.Force,
		NoCache:        flags.NoCache,
		OrderID:        flags.OrderID,
		Timestamp:      now.UTC().Format(time.RFC3339),
		Orders:         []SyncOrderJSON{},
		Errors:         []string{},
		Error:          se,
		ActionRequired: action,
	}
}

func buildMultiSyncJSONOutput(
	cfg *config.Config,
	flags MultiSyncFlags,
	res *sync.MultiRunResult,
	repo storage.UnmatchedOrderRepository,
	now time.Time,
	duration time.Duration,
) (MultiSyncJSONOutput, error) {
	if now.IsZero() {
		now = time.Now()
	}
	var cookieFile string
	if cfg != nil {
		cookieFile = cfg.Providers.Amazon.CookieFile
	}

	out := MultiSyncJSONOutput{
		OK:             true,
		Command:        "sync",
		DryRun:         flags.DryRun,
		LookbackDays:   flags.DaysOverride,
		MaxOrders:      flags.MaxOverride,
		Force:          flags.Force,
		NoCache:        flags.NoCache,
		FailFast:       flags.FailFast,
		Timestamp:      now.UTC().Format(time.RFC3339),
		DurationMs:     duration.Milliseconds(),
		Targets:        []MultiSyncTargetJSON{},
		SkippedTargets: []SkippedTargetJSON{},
		ActionRequired: newEmptyActionRequired(),
	}

	if res == nil {
		out.ReviewThreshold = sync.LowConfidenceThreshold
		return out, nil
	}

	out.ReviewThreshold = sync.EffectiveReviewThreshold(res.ReviewThreshold)
	out.Quit = res.Quit
	if res.Preflight.TotalCategories > 0 || res.Preflight.EligibleCategories > 0 {
		out.Preflight = &PreflightJSON{
			TotalCategories:    res.Preflight.TotalCategories,
			EligibleCategories: res.Preflight.EligibleCategories,
		}
	}
	out.Categorization = toSourceCountsJSON(res.Sources)

	out.SkippedTargets = make([]SkippedTargetJSON, 0, len(res.Skipped))
	for _, sk := range res.Skipped {
		out.SkippedTargets = append(out.SkippedTargets, SkippedTargetJSON{
			Provider:    sk.Provider,
			Account:     sk.Account,
			DisplayName: sk.DisplayName,
			Reason:      string(sk.Reason),
		})
	}

	out.Targets = make([]MultiSyncTargetJSON, 0, len(res.Targets))

	var totalFetched, totalMatched, totalSplit int
	for _, tr := range res.Targets {
		acct := tr.Target.DisplayAccount()
		owner := ""
		if tr.Result != nil && tr.Result.FetchSummary.Owner != "" {
			owner = tr.Result.FetchSummary.Owner
		} else if cfg != nil {
			owner = cfg.ResolveOwner(tr.Target.Provider, tr.Target.Account)
		}

		tJSON := MultiSyncTargetJSON{
			Provider:     tr.Target.Provider,
			Account:      acct,
			AccountKey:   tr.Target.Account,
			DisplayName:  tr.Target.DisplayName,
			Owner:        owner,
			LookbackDays: tr.Target.LookbackDays,
			MaxOrders:    tr.Target.MaxOrders,
			DurationMs:   tr.Duration.Milliseconds(),
			OK:           tr.Err == nil && (tr.Result == nil || tr.Result.ErrorCount == 0),
			Orders:       []SyncOrderJSON{},
			Errors:       []string{},
		}

		if tr.Err != nil {
			tJSON.Error = targetRunError(tr, providerCookieFile(cfg, tr.Target.Provider))
			if tJSON.Error != nil && isAuthErrorKind(tJSON.Error.Kind) {
				out.ActionRequired.AuthErrors = append(out.ActionRequired.AuthErrors, *tJSON.Error)
			}
		}

		if tr.Result != nil {
			tJSON.RunID = tr.Result.RunID
			tJSON.Quit = tr.Result.Quit
			tJSON.Summary = computeSyncCountsJSON(tr.Result)
			tJSON.Categorization = toSourceCountsJSON(tr.Result.Sources)
			tJSON.Orders = make([]SyncOrderJSON, 0, len(tr.Result.OrderReports))
			for _, r := range tr.Result.OrderReports {
				tJSON.Orders = append(tJSON.Orders, toSyncOrderJSON(r, out.ReviewThreshold))
			}
			for _, e := range tr.Result.Errors {
				if e != nil {
					tJSON.Errors = append(tJSON.Errors, e.Error())
				}
			}
			totalFetched += tJSON.Summary.Fetched
			totalMatched += tJSON.Summary.Matched
			totalSplit += tJSON.Summary.Split
			collectOrderActionItems(tr.Target.Provider, acct, tr.Target.Account, tr.Result.OrderReports, out.ReviewThreshold, &out.ActionRequired)
			appendResultAuthErrors(tr.Result, tr.Target.Provider, acct, tr.Target.Account, cookieFile, &out.ActionRequired.AuthErrors)
		}

		out.Targets = append(out.Targets, tJSON)
	}

	scopes := staleScopesForTargets(res.Targets)

	out.Summary = MultiSyncCountsJSON{
		TargetsRun:      len(res.Targets),
		TargetsFailed:   res.FailedTargets,
		TargetsSkipped:  len(res.Skipped),
		Fetched:         totalFetched,
		Matched:         totalMatched,
		Split:           totalSplit,
		Processed:       res.TotalProcessed,
		Pending:         res.TotalPending,
		Skipped:         res.TotalSkipped,
		Unmatched:       res.TotalUnmatched,
		Failed:          res.TotalOrderErrors,
		RefundProcessed: res.TotalRefundProcessed,
		RefundSkipped:   res.TotalRefundSkipped,
	}

	if res.HasTargetFailures() || res.TotalOrderErrors > 0 {
		out.OK = false
	}

	var staleErr error
	if repo != nil && len(scopes) > 0 {
		var stale []staleUnmatchedItem
		stale, staleErr = collectStaleUnmatched(repo, scopes, now)
		out.ActionRequired.StaleUnmatched = toStaleUnmatchedAlerts(stale)
		if staleErr != nil {
			wrapped := fmt.Errorf("list stale unmatched orders: %w", staleErr)
			out.OK = false
			if out.Error == nil {
				out.Error = classifyCLIError(wrapped, "", "", cookieFile, "stale_unmatched")
			}
			staleErr = wrapped
		}
	}

	return out, staleErr
}

func buildMultiSyncErrorJSONOutput(
	flags MultiSyncFlags,
	cookieFile string,
	err error,
	now time.Time,
) MultiSyncJSONOutput {
	if now.IsZero() {
		now = time.Now()
	}
	se := classifyCLIError(err, "", "", cookieFile, "")
	action := newEmptyActionRequired()
	if se != nil && isAuthErrorKind(se.Kind) {
		action.AuthErrors = append(action.AuthErrors, *se)
	}
	return MultiSyncJSONOutput{
		OK:             false,
		Command:        "sync",
		DryRun:         flags.DryRun,
		LookbackDays:   flags.DaysOverride,
		MaxOrders:      flags.MaxOverride,
		Force:          flags.Force,
		NoCache:        flags.NoCache,
		FailFast:       flags.FailFast,
		Timestamp:      now.UTC().Format(time.RFC3339),
		Targets:        []MultiSyncTargetJSON{},
		SkippedTargets: []SkippedTargetJSON{},
		Error:          se,
		ActionRequired: action,
	}
}
