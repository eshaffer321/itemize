package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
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
	}
	report := sync.OrderReport{
		OrderID:                 "ORD-42",
		OrderDate:               time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
		OrderTotal:              30.00,
		Outcome:                 sync.OutcomeProcessed,
		TransactionAmount:       -30.00,
		MatchedTransactionCount: 1,
		Splits: []sync.SplitReport{
			{CategoryName: "Groceries", Amount: -30.00, Items: items},
		},
	}

	// Dry-run shows all 6 items + low-confidence callout.
	var dryBuf bytes.Buffer
	RenderOrderReport(&dryBuf, report, true, false)
	dryOut := dryBuf.String()
	assert.Contains(t, dryOut, "2026-11-28 · Order ORD-42 ($30.00) → matched -$30.00")
	assert.Contains(t, dryOut, "Groceries")
	assert.Contains(t, dryOut, "(6 items: 5 llm, 1 cache)")
	assert.Contains(t, dryOut, "- Milk (x2) $5.00 [cache]")
	assert.Contains(t, dryOut, "- Mystery Spice $3.00 [llm, ?0.62]")
	assert.NotContains(t, dryOut, "+1 more")

	// Live run without -verbose caps at 5 items with (+1 more).
	var liveBuf bytes.Buffer
	RenderOrderReport(&liveBuf, report, false, false)
	assert.Contains(t, liveBuf.String(), "... (+1 more)")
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
	assert.Contains(t, summary, "Categorization: 5 llm · 3 cache · 1 rule (1 low-confidence <0.75)")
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
		assert.Contains(t, out, "Fix: copy a fresh Cookie header from app.monarch.com GraphQL requests into MONARCH_COOKIE")
		assert.Contains(t, out, "Tip: run 'itemize doctor'")
		assert.NotContains(t, out, "~/.walmart-api/cookies.json")
	})

	t.Run("Walmart auth failure points to Walmart cookie fix and doctor", func(t *testing.T) {
		var buf bytes.Buffer
		walmartErr := errors.New("failed to fetch orders: failed to fetch walmart orders: access denied - cookies expired, please update from browser")
		FprintSyncError(&buf, "Sync failed", "walmart", "", "", walmartErr)

		out := buf.String()
		assert.Contains(t, out, "Error: Sync failed:")
		assert.Contains(t, out, "Fix: save Walmart browser cookies to ~/.walmart-api/cookies.json")
		assert.Contains(t, out, "Tip: run 'itemize doctor'")
		assert.NotContains(t, out, "MONARCH_COOKIE")
	})

	t.Run("Multi-sync preflight Monarch failure points to MONARCH_COOKIE and doctor", func(t *testing.T) {
		var buf bytes.Buffer
		preflightErr := errors.New("monarch preflight failed: monarch session expired or rejected (MONARCH_COOKIE): not authenticated")
		FprintSyncError(&buf, "", "", "", "", preflightErr)

		out := buf.String()
		assert.Contains(t, out, "Error: monarch preflight failed:")
		assert.Contains(t, out, "Fix: copy a fresh Cookie header from app.monarch.com GraphQL requests into MONARCH_COOKIE")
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
