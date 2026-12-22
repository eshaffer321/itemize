package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	amazongo "github.com/eshaffer321/amazon-go"
	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrintSyncSummaryReportsAmazonRefundOutcome(t *testing.T) {
	previous := os.Stdout
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = writer
	t.Cleanup(func() { os.Stdout = previous })

	PrintSyncSummary(&sync.Result{RefundProcessedCount: 3, RefundSkippedCount: 1}, nil, false)
	require.NoError(t, writer.Close())
	os.Stdout = previous
	output, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())

	assert.Contains(t, string(output), "Amazon refunds: Categorized=3 Left untouched=1")
	assert.Contains(t, string(output), "Sync completed successfully.")
}

func TestPrintSyncSummaryDoesNotReportSuccessWhenOrdersFailed(t *testing.T) {
	previous := os.Stdout
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = writer
	t.Cleanup(func() { os.Stdout = previous })

	PrintSyncSummary(&sync.Result{ProcessedCount: 1, ErrorCount: 2}, nil, false)
	require.NoError(t, writer.Close())
	os.Stdout = previous
	output, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())

	assert.Contains(t, string(output), "Sync completed with 2 errors.")
	assert.NotContains(t, string(output), "Sync completed successfully.")
}

func TestRenderOrderReport_DryRunAndLiveDensityAndLowConfidence(t *testing.T) {
	items := []sync.ItemReport{
		{Name: "Milk", Price: 5.00, Quantity: 2, Source: categorizer.SourceCache, Confidence: 1.0},
		{Name: "Bread", Price: 4.00, Quantity: 1, Source: categorizer.SourceLLM, Confidence: 0.95},
		{Name: "Eggs", Price: 6.00, Quantity: 1, Source: categorizer.SourceLLM, Confidence: 0.95},
		{Name: "Apples", Price: 5.00, Quantity: 1, Source: categorizer.SourceLLM, Confidence: 0.95},
		{Name: "Cheese", Price: 7.00, Quantity: 1, Source: categorizer.SourceLLM, Confidence: 0.95},
		{Name: "Mystery Spice", Price: 3.00, Quantity: 1, Source: categorizer.SourceLLM, Confidence: 0.62},
		{Name: "Repeat Mystery", Price: 3.00, Quantity: 1, Source: categorizer.SourceCache, CacheSource: categorizer.SourceLLM, Confidence: 0.51},
	}
	report := sync.OrderReport{
		OrderID:                 "ORD-42",
		OrderDate:               time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
		OrderTotal:              33.00,
		Outcome:                 sync.OutcomeProcessed,
		TransactionAmount:       -33.00,
		MatchedTransactionCount: 1,
		Splits: []sync.SplitReport{
			{CategoryName: "Groceries", Amount: -33.00, Items: items},
		},
	}

	// Dry-run shows all 7 items + low-confidence callout.
	var dryBuf bytes.Buffer
	RenderOrderReport(&dryBuf, report, true, false)
	dryOut := dryBuf.String()
	assert.Contains(t, dryOut, "2026-11-28 · Order ORD-42 ($33.00) → matched -$33.00")
	assert.Contains(t, dryOut, "Groceries")
	assert.Contains(t, dryOut, "(7 items: 5 llm, 2 cache)")
	assert.Contains(t, dryOut, "- Milk (x2) $5.00 [cache]")
	assert.Contains(t, dryOut, "- Mystery Spice $3.00 [llm, review · 62%]")
	assert.Contains(t, dryOut, "- Repeat Mystery $3.00 [cache:llm, review · 51%]")
	assert.NotContains(t, dryOut, "+2 more")

	// Live run without -verbose caps at 5 items with (+2 more).
	var liveBuf bytes.Buffer
	RenderOrderReport(&liveBuf, report, false, false)
	assert.Contains(t, liveBuf.String(), "... (+2 more)")
	assert.NotContains(t, liveBuf.String(), "Mystery Spice")

	// Already-processed skips stay silent unless verbose.
	var skipBuf bytes.Buffer
	RenderOrderReport(&skipBuf, sync.OrderReport{OrderID: "OLD-1", Outcome: sync.OutcomeSkippedProcessed}, true, false)
	assert.Empty(t, skipBuf.String())

	RenderOrderReport(&skipBuf, sync.OrderReport{OrderID: "OLD-1", Outcome: sync.OutcomeSkippedProcessed}, true, true)
	assert.Contains(t, skipBuf.String(), "skipped (already processed)")
}

func TestFprintBannerFetchAndSummaryAvoidsDuplicateOrderErrors(t *testing.T) {
	var buf bytes.Buffer
	FprintStartupBanner(&buf, "Amazon", true, 14, 5, true, true, "wife", "")
	FprintFetchSummary(&buf, sync.FetchSummary{OrdersFetched: 3, TotalCategories: 46, EligibleCategories: 33})

	out := buf.String()
	assert.Contains(t, out, "itemize: Amazon (DRY-RUN) · account=wife · 14d lookback · max=5 · force · no-cache")
	assert.Contains(t, out, "Fetched 3 orders · 33/46 Monarch categories eligible")

	buf.Reset()
	res := &sync.Result{
		ProcessedCount: 2,
		SkippedCount:   3,
		PendingCount:   1,
		ErrorCount:     2,
		Errors:         []error{errors.New("order 1: no match"), errors.New("return ledger unavailable")},
		NonOrderErrors: []error{errors.New("return ledger unavailable")},
		Sources:        sync.SourceCounts{LLM: 5, Cache: 3, Rules: 1, LowConfidence: 1},
	}
	FprintSyncSummary(&buf, res, nil, true, true)
	summary := buf.String()
	assert.Contains(t, summary, "Summary: Processed=2 Skipped=2 Pending=1 Errors=2")
	assert.Contains(t, summary, "Categorization: 5 llm · 3 cache · 1 rule (1 for review / <0.75)")
	assert.Contains(t, summary, "return ledger unavailable")
	assert.NotContains(t, summary, "order 1: no match")
}

func TestRenderOrderReport_SkippedByUserAndUserSourceCounts(t *testing.T) {
	var buf bytes.Buffer
	RenderOrderReport(&buf, sync.OrderReport{
		OrderID:    "ORD-SKIP",
		OrderTotal: 42.50,
		Outcome:    sync.OutcomeSkippedByUser,
		Reason:     "skipped by user",
	}, false, false)
	assert.Contains(t, buf.String(), "ORD-SKIP")
	assert.Contains(t, buf.String(), "skipped: skipped by user")
	assert.NotContains(t, buf.String(), "matched")

	buf.Reset()
	FprintSyncSummary(&buf, &sync.Result{
		ProcessedCount: 1,
		Sources:        sync.SourceCounts{User: 2},
	}, nil, true, true)
	assert.Contains(t, buf.String(), "Categorization: 0 llm · 0 cache · 0 rules · 2 user")
}

func TestFprintSyncError_DistinguishesMonarchAndProviderFailuresWithDoctorTip(t *testing.T) {
	t.Run("Monarch auth failure during walmart sync points to MONARCH_COOKIE and doctor", func(t *testing.T) {
		var buf bytes.Buffer
		monarchErr := errors.Join(sync.ErrMonarchAuth, errors.New("failed to get transaction categories: not authenticated"))
		FprintSyncError(&buf, "Sync failed", "walmart", "", "", monarchErr)

		out := buf.String()
		assert.Contains(t, out, "Error: Sync failed:")
		assert.Contains(t, out, "MONARCH_COOKIE")
		assert.Contains(t, out, "Fix: run 'itemize connect monarch' (or copy a fresh Cookie header from app.monarch.com GraphQL requests into MONARCH_COOKIE)")
		assert.Contains(t, out, "Tip: run 'itemize doctor'")
		assert.NotContains(t, out, "~/.walmart-api/cookies.json")
	})

	t.Run("Walmart auth failure points to Walmart cookie fix and doctor", func(t *testing.T) {
		var buf bytes.Buffer
		walmartErr := errors.New("failed to fetch orders: failed to fetch walmart orders: access denied - cookies expired, please update from browser")
		FprintSyncError(&buf, "Sync failed", "walmart", "", "", walmartErr)

		out := buf.String()
		assert.Contains(t, out, "Error: Sync failed:")
		assert.Contains(t, out, "Fix: itemize connect walmart")
		assert.Contains(t, out, "Tip: run 'itemize doctor'")
		assert.NotContains(t, out, "MONARCH_COOKIE")
	})

	t.Run("Broken Costco or Walmart path error prints move/remove Fix hint in human mode", func(t *testing.T) {
		testenv.Isolate(t)

		var costcoBuf bytes.Buffer
		FprintSyncError(&costcoBuf, "Sync failed", "costco", "", "", connectadapter.ErrCostcoTokenNonRegular)
		assert.Contains(t, costcoBuf.String(), "Fix: remove or move "+filepath.Join("~", ".costco", "tokens.json")+" aside, then run 'itemize connect costco'")

		var costcoCfgBuf bytes.Buffer
		FprintSyncError(&costcoCfgBuf, "Sync failed", "costco", "", "", connectadapter.ErrCostcoConfigSymlink)
		assert.Contains(t, costcoCfgBuf.String(), "Fix: remove or move "+filepath.Join("~", ".costco", "config.json")+" aside, then run 'itemize connect costco'")

		var walmartBuf bytes.Buffer
		FprintSyncError(&walmartBuf, "Sync failed", "walmart", "", "", connectadapter.ErrWalmartCookieSymlink)
		assert.Contains(t, walmartBuf.String(), "Fix: remove or move "+filepath.Join("~", ".walmart-api", "cookies.json")+" aside, then run 'itemize connect walmart'")
	})

	t.Run("Multi-sync preflight Monarch failure points to MONARCH_COOKIE and doctor", func(t *testing.T) {
		var buf bytes.Buffer
		preflightErr := errors.New("monarch preflight failed: monarch session expired or rejected (MONARCH_COOKIE): not authenticated")
		FprintSyncError(&buf, "", "", "", "", preflightErr)

		out := buf.String()
		assert.Contains(t, out, "Error: monarch preflight failed:")
		assert.Contains(t, out, "Fix: run 'itemize connect monarch' (or copy a fresh Cookie header from app.monarch.com GraphQL requests into MONARCH_COOKIE)")
		assert.Contains(t, out, "Tip: run 'itemize doctor'")
	})

	t.Run("Generic runtime failure includes doctor tip without misattributed Fix", func(t *testing.T) {
		var buf bytes.Buffer
		FprintSyncError(&buf, "Sync failed", "walmart", "", "", errors.New("sqlite database is locked"))

		out := buf.String()
		assert.Contains(t, out, "Error: Sync failed: sqlite database is locked")
		assert.NotContains(t, out, "Fix:")
		assert.Contains(t, out, "Tip: run 'itemize doctor'")
	})

	t.Run("Amazon blocked failure omits Fix and doctor Tip", func(t *testing.T) {
		var buf bytes.Buffer
		blockedErr := fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrBlocked)
		FprintSyncError(&buf, "Sync failed", "amazon", "wife", "", blockedErr)

		out := buf.String()
		assert.Contains(t, out, "Error: Sync failed:")
		assert.NotContains(t, out, "Fix:")
		assert.NotContains(t, out, "Tip:")
	})

	t.Run("Amazon sign-in failure with transaction-fetch text still prints setup Fix and Tip", func(t *testing.T) {
		var buf bytes.Buffer
		signInErr := fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrSignInRequired)
		FprintSyncError(&buf, "Sync failed", "amazon", "wife", "", signInErr)

		out := buf.String()
		assert.Contains(t, out, "Error: Sync failed:")
		assert.Contains(t, out, "Fix: itemize amazon setup -account wife")
		assert.Contains(t, out, "Tip: run 'itemize doctor'")
	})
}

func TestFprintBannerAndFetchSummaryWithOwner(t *testing.T) {
	var buf bytes.Buffer
	FprintStartupBannerWithOwner(&buf, "Amazon", true, 14, 0, false, false, "wife", "", "Jane")
	FprintFetchSummary(&buf, sync.FetchSummary{
		OrdersFetched:      2,
		TotalCategories:    46,
		EligibleCategories: 33,
		Owner:              "Jane (jane@example.com)",
	})

	out := buf.String()
	assert.Contains(t, out, "account=wife · owner=Jane · 14d lookback")
	assert.Contains(t, out, "Fetched 2 orders · 33/46 Monarch categories eligible · owner: Jane (jane@example.com)")
}

func TestStaleUnmatchedCalloutInSingleAndCombinedSummaries(t *testing.T) {
	store := storage.NewMockRepository()
	now := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)

	// 20-day-old Walmart order (outside 14d lookback)
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:              "20001428910",
		Provider:             "walmart",
		OrderDate:            now.AddDate(0, 0, -20),
		OrderTotal:           84.19,
		Reason:               "no matching transaction found",
		MatchDiagnosticsJSON: `{"order_id":"20001428910","expected_amount":84.19,"candidate_count":1,"candidates":[{"id":"tx1","date":"2026-11-13","amount":-86.19,"amount_diff":2.00,"date_diff_days":1,"reason":"amount_mismatch"}]}`,
		FirstSeenAt:          now.AddDate(0, 0, -18),
		LastSeenAt:           now.AddDate(0, 0, -6),
	}))
	// 8-day-old Amazon (wife) order (inside 14d lookback, >5d stale)
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:     "114-3920192",
		Provider:    "amazon",
		Account:     "wife",
		OrderDate:   now.AddDate(0, 0, -8),
		OrderTotal:  31.40,
		Reason:      "no matching transaction found",
		FirstSeenAt: now.AddDate(0, 0, -7),
		LastSeenAt:  now,
	}))
	// 2-day-old fresh Amazon (wife) order (inside 5d grace window — should NOT appear in stale list)
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:     "114-FRESH",
		Provider:    "amazon",
		Account:     "wife",
		OrderDate:   now.AddDate(0, 0, -2),
		OrderTotal:  19.99,
		Reason:      "payment pending",
		FirstSeenAt: now,
		LastSeenAt:  now,
	}))

	// 1. Inline OrderReport rendering for OutcomeUnmatched
	var orderBuf bytes.Buffer
	RenderOrderReport(&orderBuf, sync.OrderReport{
		OrderID:    "114-3920192",
		OrderDate:  now.AddDate(0, 0, -8),
		OrderTotal: 31.40,
		Outcome:    sync.OutcomeUnmatched,
		Reason:     "no matching transaction found (8d old)",
	}, false, false)
	assert.Contains(t, orderBuf.String(), "unmatched: no matching transaction found (8d old)")

	// 2. Single-provider Walmart sync summary (14d lookback) flags the 20d-old order as outside lookback!
	var singleBuf bytes.Buffer
	FprintSyncSummary(&singleBuf, &sync.Result{ProcessedCount: 1, SkippedCount: 1, UnmatchedCount: 1}, store, false, true)
	FprintStaleUnmatchedSummary(&singleBuf, store, []StaleTargetScope{
		{Provider: "walmart", LookbackDays: 14},
	}, now)
	singleOut := singleBuf.String()
	assert.Contains(t, singleOut, "Unmatched=1")
	assert.Contains(t, singleOut, "Stale Unmatched Orders (1 >5d old, 1 outside lookback)")
	assert.Contains(t, singleOut, "#20001428910 ($84.19)")
	assert.Contains(t, singleOut, "outside 14d lookback")
	assert.Contains(t, singleOut, "off by $2.00")
	assert.Contains(t, singleOut, "itemize walmart -days 22")
	assert.Contains(t, singleOut, "itemize unmatched")

	// 3. Combined multi-sync summary covers both Walmart and Amazon (wife)
	var multiBuf bytes.Buffer
	multiRes := &sync.MultiRunResult{
		Targets: []sync.TargetRunResult{
			{
				Target: targets.Target{Provider: "walmart", DisplayName: "Walmart", LookbackDays: 14, Configured: true},
				Result: &sync.Result{ProcessedCount: 2},
			},
			{
				Target: targets.Target{Provider: "amazon", Account: "wife", DisplayName: "Amazon (wife)", LookbackDays: 14, Configured: true},
				Result: &sync.Result{SkippedCount: 1, UnmatchedCount: 1},
			},
		},
		TotalProcessed: 2,
		TotalUnmatched: 1,
	}
	fprintCombinedSyncSummaryAt(&multiBuf, multiRes, store, false, now)
	multiOut := multiBuf.String()
	assert.Contains(t, multiOut, "Unmatched=1")
	assert.Contains(t, multiOut, "Stale Unmatched Orders (2 >5d old, 1 outside lookback)")
	assert.Contains(t, multiOut, "Walmart")
	assert.Contains(t, multiOut, "Amazon (wife)")
	assert.Contains(t, multiOut, "itemize walmart -days 22")
	assert.NotContains(t, multiOut, "114-FRESH")
}

func TestRenderAndSummary_UnassignedNeedsReviewAndCustomThreshold(t *testing.T) {
	report := sync.OrderReport{
		OrderID:                 "ORD-DEC",
		OrderDate:               time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
		OrderTotal:              40.00,
		Outcome:                 sync.OutcomeProcessed,
		TransactionAmount:       -40.00,
		MatchedTransactionCount: 1,
		ReviewThreshold:         0.46,
		Splits: []sync.SplitReport{
			{
				CategoryName: "Groceries",
				Amount:       -40.00,
				Items: []sync.ItemReport{
					{Name: "Confident Mid", Price: 10.00, Quantity: 1, Source: categorizer.SourceLLM, Confidence: 0.60},
					{Name: "Explicit Abstain", Price: 10.00, Quantity: 1, Source: categorizer.SourceLLM, Confidence: 0.60, NeedsReview: true},
					{Name: "Cached Abstain", Price: 10.00, Quantity: 1, Source: categorizer.SourceCache, CacheSource: categorizer.SourceLLM, Confidence: 0.60, NeedsReview: true},
					{Name: "No Backend Match", Price: 10.00, Quantity: 1, Source: categorizer.SourceNone, NeedsReview: true},
				},
			},
		},
	}

	var buf bytes.Buffer
	RenderOrderReport(&buf, report, true, false)
	out := buf.String()
	assert.Contains(t, out, "(4 items: 2 llm, 1 cache, 1 unassigned)")
	assert.Contains(t, out, "- Confident Mid $10.00 [llm]")
	assert.Contains(t, out, "- Explicit Abstain $10.00 [llm, review · 60%]")
	assert.Contains(t, out, "- Cached Abstain $10.00 [cache:llm, review · 60%]")
	assert.Contains(t, out, "- No Backend Match $10.00 [unassigned]")

	// Unknown confidence omits the numeric score instead of printing a misleading 0.00.
	plainSt := outputStyler{color: false}
	assert.Equal(t, "- Whole Milk $19.14 [cache:llm, review]",
		formatItemLine(sync.ItemReport{Name: "Whole Milk", Price: 19.14, Source: categorizer.SourceCache, CacheSource: categorizer.SourceLLM, ConfidenceUnknown: true}, plainSt, 0.75, false))
	assert.Equal(t, "- Unknown LLM $5.00 [llm, review]",
		formatItemLine(sync.ItemReport{Name: "Unknown LLM", Price: 5.00, Source: categorizer.SourceLLM, ConfidenceUnknown: true}, plainSt, 0.75, false))
	assert.Equal(t, "- Kirkland Coffee [llm]",
		formatItemLine(sync.ItemReport{Name: "Kirkland Coffee", Price: 0, Source: categorizer.SourceLLM, Confidence: 0.95}, plainSt, 0.75, true))

	// omitAmounts omits placeholder amounts both with and without item metadata.
	var omitBuf bytes.Buffer
	renderSplits(&omitBuf, plainSt, []sync.SplitReport{
		{CategoryName: "Groceries", Items: []sync.ItemReport{{Name: "Kirkland Coffee", Price: 0, Source: categorizer.SourceLLM, Confidence: 0.95}}},
		{CategoryName: "Electronics"},
	}, true, 0.75, true)
	assert.NotContains(t, omitBuf.String(), "+$0.00")
	assert.NotContains(t, omitBuf.String(), "$0.00")
	assert.Contains(t, omitBuf.String(), "Groceries")
	assert.Contains(t, omitBuf.String(), "- Kirkland Coffee [llm]")
	assert.Contains(t, omitBuf.String(), "  Electronics\n")

	// Verify yellow color wrapping when color styler is enabled.
	yellowSt := outputStyler{color: true}
	assert.Contains(t, formatItemLine(sync.ItemReport{Name: "Abstain", Price: 10, Source: categorizer.SourceLLM, Confidence: 0.60, NeedsReview: true}, yellowSt, 0.46, false), ansiYellow)
	assert.Contains(t, formatItemLine(sync.ItemReport{Name: "Unassigned", Price: 10, Source: categorizer.SourceNone}, yellowSt, 0.46, false), ansiYellow)
	assert.NotContains(t, formatItemLine(sync.ItemReport{Name: "Confident", Price: 10, Source: categorizer.SourceLLM, Confidence: 0.60}, yellowSt, 0.46, false), ansiYellow)
	assert.NotContains(t, formatItemLine(sync.ItemReport{Name: "Rule Item", Price: 10, Source: categorizer.SourceRule, NeedsReview: true}, yellowSt, 0.75, false), ansiYellow)

	// Summary renders Unassigned even when LLM/Cache/Rules/User are all zero, and uses Result.ReviewThreshold.
	buf.Reset()
	FprintSyncSummary(&buf, &sync.Result{
		ProcessedCount:  1,
		ReviewThreshold: 0.46,
		Sources:         sync.SourceCounts{Unassigned: 2, LowConfidence: 1},
	}, nil, true, true)
	assert.Contains(t, buf.String(), "Categorization: 0 llm · 0 cache · 0 rules · 2 unassigned (1 for review / <0.46)")
}

func TestRenderOrderReport_PendingReasons(t *testing.T) {
	date := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)

	t.Run("SkipReasonNotCharged renders explicit reason", func(t *testing.T) {
		var buf bytes.Buffer
		RenderOrderReport(&buf, sync.OrderReport{
			OrderID:    "112-7892131-5507415",
			OrderDate:  date,
			OrderTotal: 18.65,
			Outcome:    sync.OutcomePending,
			Reason:     handlers.SkipReasonNotCharged,
		}, false, false)
		assert.Contains(t, buf.String(), "2026-12-04 · Order 112-7892131-5507415 ($18.65) · pending: not yet charged")
	})

	t.Run("SkipReasonAwaitingPosting avoids pending stutter", func(t *testing.T) {
		var buf bytes.Buffer
		RenderOrderReport(&buf, sync.OrderReport{
			OrderID:    "112-7627499-2799460",
			OrderDate:  date,
			OrderTotal: 34.96,
			Outcome:    sync.OutcomePending,
			Reason:     handlers.SkipReasonAwaitingPosting,
		}, false, false)
		assert.Contains(t, buf.String(), "2026-12-04 · Order 112-7627499-2799460 ($34.96) · pending: waiting for all charges to post before merging")
	})

	t.Run("legacy payment pending still renders bare pending", func(t *testing.T) {
		var buf bytes.Buffer
		RenderOrderReport(&buf, sync.OrderReport{
			OrderID:    "112-LEGACY",
			OrderDate:  date,
			OrderTotal: 10.00,
			Outcome:    sync.OutcomePending,
			Reason:     "payment pending",
		}, false, false)
		assert.Equal(t, "\n2026-12-04 · Order 112-LEGACY ($10.00) · pending\n", buf.String())
	})
}

func TestFprintAllTimeStats(t *testing.T) {
	tmp := t.TempDir() + "/stats.db"
	store, err := storage.NewStorage(tmp)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	now := time.Now().UTC()
	// 45-day-old success order (must be included in All-Time Stats)
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "old-1", Provider: "amazon", TransactionID: "tx-1",
		Status: "success", DryRun: false, OrderTotal: 100.00, SplitCount: 2,
		OrderDate: now.AddDate(0, 0, -45), ProcessedAt: now.AddDate(0, 0, -45),
	}))
	// Recent provisional order (included in Orders, Splits, Amount, and Success rate)
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "prov-1", Provider: "walmart", TransactionID: "tx-2",
		Status: "provisional", DryRun: false, OrderTotal: 50.00, SplitCount: 1,
		OrderDate: now.AddDate(0, 0, -2), ProcessedAt: now.AddDate(0, 0, -2),
	}))
	// Dry-run, failed, and reverted orders (dollars/splits excluded; failed/reverted count in TotalProcessed)
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "dry-1", Provider: "amazon", TransactionID: "tx-3",
		Status: "success", DryRun: true, OrderTotal: 999.00, SplitCount: 9,
		OrderDate: now.AddDate(0, 0, -1), ProcessedAt: now.AddDate(0, 0, -1),
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "fail-1", Provider: "target", TransactionID: "tx-4",
		Status: "failed", DryRun: false, OrderTotal: 88.00, SplitCount: 3,
		OrderDate: now.AddDate(0, 0, -1), ProcessedAt: now.AddDate(0, 0, -1),
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "rev-1", Provider: "costco", TransactionID: "tx-5",
		Status: "reverted", DryRun: false, OrderTotal: 77.00, SplitCount: 4,
		OrderDate: now.AddDate(0, 0, -1), ProcessedAt: now.AddDate(0, 0, -1),
	}))

	var buf bytes.Buffer
	fprintAllTimeStats(&buf, store)
	assert.Equal(t, "\nAll-Time Stats: Orders=4 Splits=3 Amount=$150.00 Success=50.0%\n", buf.String())
}
