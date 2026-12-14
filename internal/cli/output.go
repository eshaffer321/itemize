package cli

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

const (
	ansiReset  = "\033[0m"
	ansiBold   = "\033[1m"
	ansiDim    = "\033[90m"
	ansiRed    = "\033[31m"
	ansiGreen  = "\033[32m"
	ansiYellow = "\033[33m"
	ansiCyan   = "\033[36m"

	liveMaxItemsPerSplit = 5
)

type outputStyler struct {
	color bool
}

func newOutputStyler(w io.Writer) outputStyler {
	if os.Getenv("NO_COLOR") != "" {
		return outputStyler{color: false}
	}
	f, ok := w.(*os.File)
	if !ok {
		return outputStyler{color: false}
	}
	info, err := f.Stat()
	if err != nil {
		return outputStyler{color: false}
	}
	return outputStyler{color: info.Mode()&os.ModeCharDevice != 0}
}

func (s outputStyler) wrap(code, text string) string {
	if !s.color || text == "" {
		return text
	}
	return code + text + ansiReset
}

// PrintHeader prints the application header to stdout.
func PrintHeader(providerName string, dryRun bool) {
	mode := "PRODUCTION"
	if dryRun {
		mode = "DRY-RUN"
	}
	fmt.Printf("itemize: %s (%s mode)\n", providerName, mode)
}

// PrintConfiguration prints sync configuration. account is the resolved
// provider account name; pass "" for providers without multi-account support.
func PrintConfiguration(providerName string, lookbackDays, maxOrders int, force bool, account string) {
	fmt.Printf("Provider: %s | Lookback: %d days", providerName, lookbackDays)
	if account != "" {
		fmt.Printf(" | Account: %s", account)
	}
	if maxOrders > 0 {
		fmt.Printf(" | Max orders: %d", maxOrders)
	}
	if force {
		fmt.Printf(" | Force: true")
	}
	fmt.Println()
}

// FprintStartupBanner prints a compact one-line banner immediately before
// external fetches start so slow provider scrapes never look hung.
func FprintStartupBanner(
	w io.Writer,
	providerName string,
	dryRun bool,
	lookbackDays, maxOrders int,
	force, noCache bool,
	account, orderID string,
) {
	FprintStartupBannerWithOwner(w, providerName, dryRun, lookbackDays, maxOrders, force, noCache, account, orderID, "")
}

// FprintStartupBannerWithOwner prints a compact one-line startup banner with
// an optional configured Monarch transaction owner.
func FprintStartupBannerWithOwner(
	w io.Writer,
	providerName string,
	dryRun bool,
	lookbackDays, maxOrders int,
	force, noCache bool,
	account, orderID, owner string,
) {
	st := newOutputStyler(w)
	mode := "LIVE"
	modeColor := ansiGreen
	if dryRun {
		mode = "DRY-RUN"
		modeColor = ansiCyan
	}

	parts := []string{
		fmt.Sprintf("itemize: %s (%s)", st.wrap(ansiBold, providerName), st.wrap(modeColor, mode)),
	}
	if account != "" {
		parts = append(parts, fmt.Sprintf("account=%s", account))
	}
	if strings.TrimSpace(owner) != "" {
		parts = append(parts, fmt.Sprintf("owner=%s", strings.TrimSpace(owner)))
	}
	if orderID != "" {
		parts = append(parts, fmt.Sprintf("order=%s", orderID))
	} else {
		parts = append(parts, fmt.Sprintf("%dd lookback", lookbackDays))
	}
	if maxOrders > 0 {
		parts = append(parts, fmt.Sprintf("max=%d", maxOrders))
	}
	if force {
		parts = append(parts, "force")
	}
	if noCache {
		parts = append(parts, "no-cache")
	}
	_, _ = fmt.Fprintln(w, strings.Join(parts, " · "))
}

// FprintFetchSummary prints a concise post-fetch line once orders, Monarch
// transactions, and filtered categories are loaded.
func FprintFetchSummary(w io.Writer, summary sync.FetchSummary) {
	st := newOutputStyler(w)
	line := fmt.Sprintf("Fetched %d %s · %d/%d Monarch categories eligible",
		summary.OrdersFetched,
		pluralize(summary.OrdersFetched, "order", "orders"),
		summary.EligibleCategories,
		summary.TotalCategories,
	)
	if strings.TrimSpace(summary.Owner) != "" {
		line += fmt.Sprintf(" · owner: %s", strings.TrimSpace(summary.Owner))
	}
	_, _ = fmt.Fprintln(w, st.wrap(ansiDim, line))
}

// RenderOrderReport prints a readable, aligned per-order breakdown to w.
// Already-processed skips stay silent unless verbose is true.
func RenderOrderReport(w io.Writer, report sync.OrderReport, dryRun, verbose bool) {
	if report.Outcome == sync.OutcomeSkippedProcessed && !verbose {
		return
	}

	st := newOutputStyler(w)
	dateStr := ""
	if !report.OrderDate.IsZero() {
		dateStr = report.OrderDate.Format("2006-01-02")
	}

	switch report.Outcome {
	case sync.OutcomeSkippedProcessed:
		_, _ = fmt.Fprintf(w, "\n%s\n", st.wrap(ansiDim, formatCompactOrderLine(dateStr, report.OrderID, report.OrderTotal, "skipped (already processed)")))
		return
	case sync.OutcomePending:
		msg := "pending"
		if report.Reason != "" && report.Reason != "payment pending" {
			msg = "pending: " + report.Reason
		}
		_, _ = fmt.Fprintf(w, "\n%s\n", st.wrap(ansiDim, formatCompactOrderLine(dateStr, report.OrderID, report.OrderTotal, msg)))
		return
	case sync.OutcomeUnmatched:
		msg := "⚠ unmatched"
		if report.Reason != "" {
			msg = "⚠ unmatched: " + report.Reason
		}
		_, _ = fmt.Fprintf(w, "\n%s\n", st.wrap(ansiYellow, formatCompactOrderLine(dateStr, report.OrderID, report.OrderTotal, msg)))
		return
	case sync.OutcomeSkipped, sync.OutcomeSkippedByUser:
		msg := "skipped"
		if report.Reason != "" {
			msg = "skipped: " + report.Reason
		}
		_, _ = fmt.Fprintf(w, "\n%s\n", st.wrap(ansiYellow, formatCompactOrderLine(dateStr, report.OrderID, report.OrderTotal, msg)))
		return
	case sync.OutcomeError:
		msg := "error"
		if report.Reason != "" {
			msg = "error: " + report.Reason
		}
		_, _ = fmt.Fprintf(w, "\n%s\n", st.wrap(ansiRed, formatCompactOrderLine(dateStr, report.OrderID, report.OrderTotal, msg)))
		return
	case sync.OutcomeRefundGroup:
		catName := "(uncategorized)"
		if len(report.Splits) > 0 {
			catName = report.Splits[0].CategoryName
		}
		prefix := "Refund group"
		if dateStr != "" {
			prefix = dateStr + " · " + prefix
		}
		_, _ = fmt.Fprintf(w, "\n%s (%d × %s) → %s\n",
			st.wrap(ansiBold, prefix),
			report.GroupSize,
			formatSignedAmount(math.Abs(report.TransactionAmount)),
			st.wrap(ansiCyan, catName),
		)
		for _, name := range report.GroupItems {
			_, _ = fmt.Fprintf(w, "  - %s\n", name)
		}
		return
	}

	// Processed, Reconciled, or Refund order block.
	action := formatOrderMatchAction(report)
	headerPrefix := fmt.Sprintf("Order %s", report.OrderID)
	if dateStr != "" {
		headerPrefix = dateStr + " · " + headerPrefix
	}
	_, _ = fmt.Fprintf(w, "\n%s (%s) %s\n",
		st.wrap(ansiBold, headerPrefix),
		formatOrderTotal(report.OrderTotal),
		st.wrap(ansiCyan, action),
	)

	if len(report.Splits) == 0 && report.Reason != "" {
		_, _ = fmt.Fprintf(w, "  %s\n", st.wrap(ansiDim, report.Reason))
	} else {
		renderSplits(w, st, report.Splits, dryRun || verbose, report.ReviewThreshold)
	}

	for _, refund := range report.Refunds {
		_, _ = fmt.Fprintf(w, "  %s\n", st.wrap(ansiCyan, fmt.Sprintf("Inline refund → %s", formatSignedAmount(refund.TransactionAmount))))
		t := refund.ReviewThreshold
		if t <= 0 {
			t = report.ReviewThreshold
		}
		renderSplits(w, st, refund.Splits, dryRun || verbose, t)
	}
}

func renderSplits(w io.Writer, st outputStyler, splits []sync.SplitReport, showAllItems bool, threshold float64) {
	threshold = sync.EffectiveReviewThreshold(threshold)
	catWidth := 24
	for _, s := range splits {
		if len(s.CategoryName) > catWidth {
			catWidth = len(s.CategoryName)
		}
	}

	for _, s := range splits {
		meta := formatSplitMeta(s.Items)
		amt := formatSignedAmount(s.Amount)
		if meta != "" {
			_, _ = fmt.Fprintf(w, "  %-*s  %10s  %s\n", catWidth, s.CategoryName, amt, st.wrap(ansiDim, meta))
		} else {
			_, _ = fmt.Fprintf(w, "  %-*s  %10s\n", catWidth, s.CategoryName, amt)
		}

		limit := len(s.Items)
		if !showAllItems && limit > liveMaxItemsPerSplit {
			limit = liveMaxItemsPerSplit
		}
		for i := 0; i < limit; i++ {
			item := s.Items[i]
			line := formatItemLine(item, st, threshold)
			_, _ = fmt.Fprintf(w, "    %s\n", line)
		}
		if len(s.Items) > limit {
			_, _ = fmt.Fprintf(w, "    %s\n", st.wrap(ansiDim, fmt.Sprintf("... (+%d more)", len(s.Items)-limit)))
		}
	}
}

func formatItemLine(item sync.ItemReport, st outputStyler, threshold float64) string {
	threshold = sync.EffectiveReviewThreshold(threshold)
	qty := ""
	if item.Quantity > 1 {
		qty = fmt.Sprintf(" (x%d)", item.Quantity)
	}
	base := fmt.Sprintf("- %s%s $%.2f", item.Name, qty, item.Price)

	if item.Source == "" {
		return base
	}
	if item.Source == categorizer.SourceNone {
		return base + " " + st.wrap(ansiYellow, "[unassigned]")
	}
	if item.Source == categorizer.SourceLLM && (item.NeedsReview || item.ConfidenceUnknown || item.Confidence < threshold) {
		badge := formatReviewBadge(item.Source, item.Confidence, item.ConfidenceUnknown)
		return base + " " + st.wrap(ansiYellow, badge)
	}
	if item.Source == categorizer.SourceCache && item.CacheSource == categorizer.SourceLLM && (item.NeedsReview || item.ConfidenceUnknown || item.Confidence < threshold) {
		badge := formatReviewBadge("cache:llm", item.Confidence, item.ConfidenceUnknown)
		return base + " " + st.wrap(ansiYellow, badge)
	}
	if item.NeedsReview {
		return base + " " + st.wrap(ansiYellow, fmt.Sprintf("[%s]", item.Source))
	}
	return base + " " + st.wrap(ansiDim, fmt.Sprintf("[%s]", item.Source))
}

func formatReviewBadge(sourceLabel string, confidence float64, confidenceUnknown bool) string {
	if confidenceUnknown || math.IsNaN(confidence) || math.IsInf(confidence, 0) {
		return fmt.Sprintf("[%s, review]", sourceLabel)
	}
	clamped := confidence
	if clamped < 0 {
		clamped = 0
	} else if clamped > 1 {
		clamped = 1
	}
	return fmt.Sprintf("[%s, review · %.0f%%]", sourceLabel, clamped*100)
}

func formatSplitMeta(items []sync.ItemReport) string {
	if len(items) == 0 {
		return ""
	}
	var rules, cache, user, llm, unassigned int
	for _, item := range items {
		switch item.Source {
		case categorizer.SourceRule:
			rules++
		case categorizer.SourceCache:
			cache++
		case categorizer.SourceUser:
			user++
		case categorizer.SourceLLM:
			llm++
		case categorizer.SourceNone:
			unassigned++
		}
	}
	countLabel := fmt.Sprintf("%d %s", len(items), pluralize(len(items), "item", "items"))
	var sources []string
	if llm > 0 {
		sources = append(sources, fmt.Sprintf("%d llm", llm))
	}
	if cache > 0 {
		sources = append(sources, fmt.Sprintf("%d cache", cache))
	}
	if rules > 0 {
		sources = append(sources, fmt.Sprintf("%d %s", rules, pluralize(rules, "rule", "rules")))
	}
	if user > 0 {
		sources = append(sources, fmt.Sprintf("%d user", user))
	}
	if unassigned > 0 {
		sources = append(sources, fmt.Sprintf("%d unassigned", unassigned))
	}
	if len(sources) == 0 {
		return "(" + countLabel + ")"
	}
	return fmt.Sprintf("(%s: %s)", countLabel, strings.Join(sources, ", "))
}

func formatOrderMatchAction(report sync.OrderReport) string {
	amt := formatSignedAmount(report.TransactionAmount)
	switch report.Outcome {
	case sync.OutcomeReconciled:
		if report.MatchedTransactionCount > 1 {
			return fmt.Sprintf("→ reconciled %d txns (%s)", report.MatchedTransactionCount, amt)
		}
		return fmt.Sprintf("→ reconciled %s", amt)
	case sync.OutcomeRefund:
		return fmt.Sprintf("→ refund %s", amt)
	default:
		if report.MatchedTransactionCount > 1 {
			return fmt.Sprintf("→ consolidated %d txns (%s)", report.MatchedTransactionCount, amt)
		}
		return fmt.Sprintf("→ matched %s", amt)
	}
}

func formatCompactOrderLine(dateStr, orderID string, total float64, status string) string {
	prefix := fmt.Sprintf("Order %s", orderID)
	if dateStr != "" {
		prefix = dateStr + " · " + prefix
	}
	if total != 0 {
		return fmt.Sprintf("%s (%s) · %s", prefix, formatOrderTotal(total), status)
	}
	return fmt.Sprintf("%s · %s", prefix, status)
}

func formatOrderTotal(amount float64) string {
	if amount < 0 {
		return fmt.Sprintf("-$%.2f", -amount)
	}
	return fmt.Sprintf("$%.2f", amount)
}

func formatSignedAmount(amount float64) string {
	if amount < 0 {
		return fmt.Sprintf("-$%.2f", -amount)
	}
	return fmt.Sprintf("+$%.2f", amount)
}

func formatCategorizationSummaryLine(sources sync.SourceCounts, threshold float64, st outputStyler) (string, bool) {
	total := sources.LLM + sources.Cache + sources.Rules + sources.User + sources.Unassigned
	if total == 0 {
		return "", false
	}
	line := fmt.Sprintf("Categorization: %d llm · %d cache · %d %s",
		sources.LLM,
		sources.Cache,
		sources.Rules,
		pluralize(sources.Rules, "rule", "rules"),
	)
	if sources.User > 0 {
		line += fmt.Sprintf(" · %d user", sources.User)
	}
	if sources.Unassigned > 0 {
		line += fmt.Sprintf(" · %d unassigned", sources.Unassigned)
	}
	if sources.LowConfidence > 0 {
		line += " " + st.wrap(ansiYellow, fmt.Sprintf("(%d for review / <%.2f)", sources.LowConfidence, sync.EffectiveReviewThreshold(threshold)))
	}
	return line, true
}

func pluralize(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}

// PrintSyncSummary prints the sync result summary to stdout.
func PrintSyncSummary(result *sync.Result, store storage.Repository, dryRun bool) {
	FprintSyncSummary(os.Stdout, result, store, dryRun, false)
}

// FprintSyncSummary prints the sync result summary to w. When inlineOrderReports
// is true, per-order errors already rendered via RenderOrderReport are not repeated
// in the Errors section (non-order errors like return-ledger failures still print).
func FprintSyncSummary(w io.Writer, result *sync.Result, store storage.Repository, dryRun, inlineOrderReports bool) {
	st := newOutputStyler(w)
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, st.wrap(ansiDim, strings.Repeat("-", 60)))

	nonPendingSkipped := result.SkippedCount - result.PendingCount - result.UnmatchedCount
	if nonPendingSkipped < 0 {
		nonPendingSkipped = 0
	}
	parts := []string{
		fmt.Sprintf("Processed=%d", result.ProcessedCount),
		fmt.Sprintf("Skipped=%d", nonPendingSkipped),
	}
	if result.PendingCount > 0 {
		parts = append(parts, fmt.Sprintf("Pending=%d", result.PendingCount))
	}
	if result.UnmatchedCount > 0 {
		parts = append(parts, fmt.Sprintf("Unmatched=%d", result.UnmatchedCount))
	}
	parts = append(parts, fmt.Sprintf("Errors=%d", result.ErrorCount))
	_, _ = fmt.Fprintf(w, "Summary: %s\n", strings.Join(parts, " "))

	if line, ok := formatCategorizationSummaryLine(result.Sources, result.ReviewThreshold, st); ok {
		_, _ = fmt.Fprintln(w, line)
	}

	if result.RefundProcessedCount > 0 || result.RefundSkippedCount > 0 {
		_, _ = fmt.Fprintf(w, "Amazon refunds: Categorized=%d Left untouched=%d\n",
			result.RefundProcessedCount,
			result.RefundSkippedCount)
	}

	errorsToPrint := result.Errors
	if inlineOrderReports {
		errorsToPrint = result.NonOrderErrors
	}
	if len(errorsToPrint) > 0 {
		_, _ = fmt.Fprintln(w, "\nErrors:")
		for _, err := range errorsToPrint {
			_, _ = fmt.Fprintf(w, "  - %v\n", err)
		}
	}

	if store != nil {
		fprintAllTimeStats(w, store)
	}

	if !dryRun {
		if result.ErrorCount > 0 {
			_, _ = fmt.Fprintf(w, "\nSync completed with %d %s.\n",
				result.ErrorCount,
				pluralize(result.ErrorCount, "error", "errors"))
		} else if result.ProcessedCount > 0 || result.RefundProcessedCount > 0 {
			_, _ = fmt.Fprintln(w, "\nSync completed successfully.")
		}
	}
}

func fprintAllTimeStats(w io.Writer, store storage.Repository) {
	if store == nil {
		return
	}
	stats, err := store.GetStats(0)
	if err != nil || stats == nil || stats.TotalProcessed <= 0 {
		return
	}
	successRate := float64(stats.SuccessCount+stats.ProvisionalCount) / float64(stats.TotalProcessed) * 100
	_, _ = fmt.Fprintf(w, "\nAll-Time Stats: Orders=%d Splits=%d Amount=$%.2f Success=%.1f%%\n",
		stats.TotalProcessed,
		stats.TotalSplits,
		stats.TotalAmount,
		successRate)
}

// FprintSyncError prints a CLI failure message to w along with an actionable
// Fix: line (distinguishing Monarch cookie expiration from retail provider auth
// failures) and a Tip: pointing to `itemize doctor`.
func FprintSyncError(w io.Writer, prefix, provider, account, cookieFile string, err error) {
	if err == nil {
		return
	}
	st := newOutputStyler(w)
	if prefix != "" {
		_, _ = fmt.Fprintf(w, "Error: %s: %v\n", prefix, err)
	} else {
		_, _ = fmt.Fprintf(w, "Error: %v\n", err)
	}
	if errors.Is(err, procguard.ErrLocked) || sync.IsProviderBlockedFailure(err) {
		return
	}

	var fix string
	switch {
	case sync.IsMonarchAuthError(err):
		if strings.Contains(strings.ToLower(err.Error()), "cookie not set") {
			fix = clients.MonarchCookieSetHint
		} else {
			fix = clients.MonarchCookieFixHint
		}
	case provider != "" && sync.IsProviderAuthFailure(err):
		fix = targets.FixCommand(provider, account, cookieFile)
	}

	if fix != "" {
		_, _ = fmt.Fprintf(w, "  %s %s\n", st.wrap(ansiBold, "Fix:"), fix)
	}
	if !strings.Contains(err.Error(), "itemize doctor") {
		_, _ = fmt.Fprintf(w, "  %s run 'itemize doctor' to check Monarch and all provider logins\n", st.wrap(ansiBold, "Tip:"))
	}
}

// StaleTargetScope describes one synced provider/account and its lookback window
// so stale unmatched orders can be checked and annotated if outside lookback.
type StaleTargetScope struct {
	Provider     string
	Account      string
	HasAccount   bool
	LookbackDays int
}

type staleUnmatchedItem struct {
	entry           storage.UnmatchedOrder
	lookbackDays    int
	outsideLookback bool
	ageDays         int
	detail          string
	retryCommand    string
}

// staleScopesForProvider builds the stale-unmatched query scopes for a
// single provider/account invocation. When Amazon runs without an explicit
// account name (account == ""), legacy unmatched rows may have account = ""
// while multi-target sync stores them under account = "default".
// When includeDefaultAlias is true, both exact accounts are queried without
// widening into unrelated named Amazon accounts (such as "wife").
func staleScopesForProvider(provider, account string, lookbackDays int, includeDefaultAlias bool) []StaleTargetScope {
	p := strings.ToLower(strings.TrimSpace(provider))
	if p == "" {
		return nil
	}
	acct := strings.TrimSpace(account)
	if p == "amazon" && acct == "" {
		scopes := []StaleTargetScope{{
			Provider:     p,
			Account:      "",
			HasAccount:   true,
			LookbackDays: lookbackDays,
		}}
		if includeDefaultAlias {
			scopes = append(scopes, StaleTargetScope{
				Provider:     p,
				Account:      "default",
				HasAccount:   true,
				LookbackDays: lookbackDays,
			})
		}
		return scopes
	}
	return []StaleTargetScope{{
		Provider:     p,
		Account:      acct,
		HasAccount:   acct != "",
		LookbackDays: lookbackDays,
	}}
}

// staleScopesForTargets builds stale-unmatched query scopes for healthy
// multi-sync targets while preserving legacy Amazon account = "" rows alongside
// the "default" display alias when no separate explicit "default" target ran.
func staleScopesForTargets(results []sync.TargetRunResult) []StaleTargetScope {
	hasExplicitAmazonDefault := false
	for _, tr := range results {
		if tr.Err == nil && strings.EqualFold(tr.Target.Provider, "amazon") && strings.TrimSpace(tr.Target.Account) == "default" {
			hasExplicitAmazonDefault = true
			break
		}
	}

	scopes := make([]StaleTargetScope, 0, len(results))
	for _, tr := range results {
		if tr.Err != nil {
			continue
		}
		// Anonymous Amazon targets map "" -> "default" via DisplayAccount(),
		// so pass the raw Target.Account for Amazon to retain legacy "" rows
		// and only add the "default" alias when no separate "default" target ran.
		if strings.EqualFold(tr.Target.Provider, "amazon") && strings.TrimSpace(tr.Target.Account) == "" {
			scopes = append(scopes, staleScopesForProvider(tr.Target.Provider, "", tr.Target.LookbackDays, !hasExplicitAmazonDefault)...)
			continue
		}
		acct := tr.Target.DisplayAccount()
		scopes = append(scopes, staleScopesForProvider(tr.Target.Provider, acct, tr.Target.LookbackDays, false)...)
	}
	return scopes
}

func collectStaleUnmatched(
	repo storage.UnmatchedOrderRepository,
	scopes []StaleTargetScope,
	now time.Time,
) ([]staleUnmatchedItem, error) {
	if repo == nil || len(scopes) == 0 {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now()
	}

	staleCutoff := sync.StaleCutoff(now)
	var matched []staleUnmatchedItem
	var errs []error
	seen := make(map[string]bool)

	for _, sc := range scopes {
		p := strings.ToLower(strings.TrimSpace(sc.Provider))
		if p == "" {
			continue
		}
		rows, err := repo.ListUnmatchedOrders(storage.UnmatchedFilter{
			State:      storage.UnmatchedStateOpen,
			Provider:   p,
			Account:    sc.Account,
			HasAccount: sc.HasAccount,
			OlderThan:  staleCutoff,
		})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, r := range rows {
			if seen[r.OrderID] {
				continue
			}
			seen[r.OrderID] = true
			age := sync.OrderAgeDays(r.OrderDate, now)
			outside := false
			if sc.LookbackDays > 0 && !r.OrderDate.IsZero() {
				lookbackStart := now.UTC().AddDate(0, 0, -sc.LookbackDays)
				outside = r.OrderDate.UTC().Before(lookbackStart)
			}
			detail := r.Reason
			if diagHint := handlers.SummarizeMatchDiagnostics(r.MatchDiagnosticsJSON); diagHint != "" {
				detail = diagHint
			}
			matched = append(matched, staleUnmatchedItem{
				entry:           r,
				lookbackDays:    sc.LookbackDays,
				outsideLookback: outside,
				ageDays:         age,
				detail:          detail,
				retryCommand:    sync.FormatRetryCommand(r.Provider, r.Account, sync.RetryDaysForAge(age)),
			})
		}
	}

	return matched, errors.Join(errs...)
}

// FprintStaleUnmatchedSummary queries open stale (>5d) unmatched orders matching
// scopes and prints a callout highlighting out-of-lookback orders and retry commands.
func FprintStaleUnmatchedSummary(
	w io.Writer,
	repo storage.UnmatchedOrderRepository,
	scopes []StaleTargetScope,
	now time.Time,
) {
	matched, _ := collectStaleUnmatched(repo, scopes, now)
	if len(matched) == 0 {
		return
	}

	outsideCount := 0
	type retryTarget struct {
		provider string
		account  string
		maxAge   int
	}
	var retryOrder []string
	retriesByKey := make(map[string]*retryTarget)

	for _, m := range matched {
		if m.outsideLookback {
			outsideCount++
			key := m.entry.Provider + ":" + m.entry.Account
			rt, ok := retriesByKey[key]
			if !ok {
				rt = &retryTarget{provider: m.entry.Provider, account: m.entry.Account, maxAge: m.ageDays}
				retriesByKey[key] = rt
				retryOrder = append(retryOrder, key)
			} else if m.ageDays > rt.maxAge {
				rt.maxAge = m.ageDays
			}
		}
	}

	st := newOutputStyler(w)
	header := fmt.Sprintf("Stale Unmatched Orders (%d >%dd old", len(matched), sync.StaleUnmatchedDays)
	if outsideCount > 0 {
		header += fmt.Sprintf(", %d outside lookback", outsideCount)
	}
	header += "):"
	_, _ = fmt.Fprintf(w, "\n%s\n", st.wrap(ansiYellow, header))

	const maxInline = 8
	limit := len(matched)
	if limit > maxInline {
		limit = maxInline
	}
	for i := 0; i < limit; i++ {
		m := matched[i]
		e := m.entry
		disp := targets.FormatDisplayName(e.Provider, e.Account)
		dateStr := ""
		if !e.OrderDate.IsZero() {
			dateStr = e.OrderDate.UTC().Format("2006-01-02")
		}
		line := fmt.Sprintf("  ⚠ %s (%dd ago) · %s #%s (%s) · %d %s",
			dateStr,
			m.ageDays,
			disp,
			e.OrderID,
			formatOrderTotal(e.OrderTotal),
			e.AttemptCount,
			pluralize(e.AttemptCount, "attempt", "attempts"),
		)
		if m.outsideLookback && m.lookbackDays > 0 {
			line += fmt.Sprintf(" · outside %dd lookback", m.lookbackDays)
		}
		if m.detail != "" {
			line += " · " + m.detail
		}
		_, _ = fmt.Fprintln(w, st.wrap(ansiYellow, line))
	}
	if len(matched) > limit {
		_, _ = fmt.Fprintf(w, "  %s\n", st.wrap(ansiDim, fmt.Sprintf("... (+%d more — run 'itemize unmatched' to view all)", len(matched)-limit)))
	}

	if len(retryOrder) == 1 {
		rt := retriesByKey[retryOrder[0]]
		cmd := sync.FormatRetryCommand(rt.provider, rt.account, sync.RetryDaysForAge(rt.maxAge))
		_, _ = fmt.Fprintf(w, "  %s %s\n", st.wrap(ansiBold, "Retry older orders:"), cmd)
	} else if len(retryOrder) > 1 {
		cmds := make([]string, 0, len(retryOrder))
		for _, k := range retryOrder {
			rt := retriesByKey[k]
			cmds = append(cmds, sync.FormatRetryCommand(rt.provider, rt.account, sync.RetryDaysForAge(rt.maxAge)))
		}
		_, _ = fmt.Fprintf(w, "  %s %s\n", st.wrap(ansiBold, "Retry older orders:"), strings.Join(cmds, " ; "))
	}
	_, _ = fmt.Fprintf(w, "  %s itemize unmatched\n", st.wrap(ansiBold, "Inspect or dismiss:"))
}
