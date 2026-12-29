package sync

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type reportTestOrder struct {
	id    string
	date  time.Time
	total float64
	items []providers.OrderItem
}

func (o *reportTestOrder) GetID() string                   { return o.id }
func (o *reportTestOrder) GetDate() time.Time              { return o.date }
func (o *reportTestOrder) GetTotal() float64               { return o.total }
func (o *reportTestOrder) GetSubtotal() float64            { return o.total }
func (o *reportTestOrder) GetTax() float64                 { return 0 }
func (o *reportTestOrder) GetTip() float64                 { return 0 }
func (o *reportTestOrder) GetFees() float64                { return 0 }
func (o *reportTestOrder) GetItems() []providers.OrderItem { return o.items }
func (o *reportTestOrder) GetProviderName() string         { return "Costco" }
func (o *reportTestOrder) GetRawData() interface{}         { return nil }

func TestBuildOrderReportFromHandlerResult_AllPaths(t *testing.T) {
	orderDate := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	order := &reportTestOrder{id: "ORD-1", date: orderDate, total: 144.32}
	catNames := categoryNameLookup([]*monarch.TransactionCategory{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_home", Name: "Home Spending"},
		{ID: "cat_toys", Name: "Toys"},
	})

	t.Run("multi-category split sorts by abs amount descending and maps provenance", func(t *testing.T) {
		res := &handlers.ProcessResult{
			Processed:               true,
			Transaction:             &monarch.Transaction{ID: "tx1", Amount: -144.32},
			MatchedTransactionCount: 2,
			Splits: []*monarch.TransactionSplit{
				{CategoryID: "cat_home", Amount: -21.19, Notes: "Home Spending:\n- Wreath $19.99"},
				{CategoryID: "cat_groc", Amount: -123.13, Notes: "Groceries:\n- Milk $19.14"},
			},
			CategorizedItems: []categorizer.Item{
				{Name: "Wreath", Price: 19.99, Quantity: 1},
				{Name: "Milk", Price: 19.14, Quantity: 3},
			},
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Wreath", CategoryID: "cat_home", CategoryName: "Home Spending", Confidence: 0.65, Source: categorizer.SourceLLM},
				{ItemName: "Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 1.0, Source: categorizer.SourceCache},
			},
		}

		rep := buildOrderReportFromHandlerResult(order, res, catNames)
		assert.Equal(t, OutcomeProcessed, rep.Outcome)
		assert.Equal(t, 2, rep.MatchedTransactionCount)
		require.Len(t, rep.Splits, 2)
		assert.Equal(t, "Groceries", rep.Splits[0].CategoryName)
		assert.Equal(t, -123.13, rep.Splits[0].Amount)
		require.Len(t, rep.Splits[0].Items, 1)
		assert.Equal(t, categorizer.SourceCache, rep.Splits[0].Items[0].Source)

		assert.Equal(t, "Home Spending", rep.Splits[1].CategoryName)
		require.Len(t, rep.Splits[1].Items, 1)
		assert.Equal(t, 0.65, rep.Splits[1].Items[0].Confidence)

		var counts SourceCounts
		tallyReportSources(rep, &counts)
		assert.Equal(t, 1, counts.Cache)
		assert.Equal(t, 1, counts.LLM)
		assert.Equal(t, 1, counts.LowConfidence)
	})

	t.Run("single category with empty ID falls back cleanly", func(t *testing.T) {
		res := &handlers.ProcessResult{
			Processed:    true,
			Transaction:  &monarch.Transaction{ID: "tx2", Amount: -15.00},
			MonarchNotes: "Unknown:\n- Mystery $15.00",
			CategorizedItems: []categorizer.Item{
				{Name: "Mystery", Price: 15.00},
			},
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Mystery", CategoryID: "", Confidence: 0.0, Source: categorizer.SourceLLM},
			},
		}
		rep := buildOrderReportFromHandlerResult(order, res, catNames)
		assert.Equal(t, OutcomeProcessed, rep.Outcome)
		require.Len(t, rep.Splits, 1)
		assert.Equal(t, "Unknown", rep.Splits[0].CategoryName)
	})

	t.Run("already-split reconciliation is reported as reconciled with summed amount", func(t *testing.T) {
		res := &handlers.ProcessResult{
			Processed:    true,
			Transaction:  &monarch.Transaction{ID: "tx-a", Amount: -40.00},
			MonarchNotes: "Reconciled already-split Monarch transactions",
			ReconciledTransactions: []*monarch.Transaction{
				{ID: "tx-a", Amount: -40.00},
				{ID: "tx-b", Amount: -60.00},
			},
		}
		rep := buildOrderReportFromHandlerResult(order, res, catNames)
		assert.Equal(t, OutcomeReconciled, rep.Outcome)
		assert.Equal(t, 2, rep.MatchedTransactionCount)
		assert.Equal(t, -100.00, rep.TransactionAmount)
		assert.Empty(t, rep.Splits)
	})

	t.Run("walmart purchase with inline refund attaches child refund report", func(t *testing.T) {
		res := &handlers.ProcessResult{
			Processed:        true,
			Transaction:      &monarch.Transaction{ID: "tx-p", Amount: -30.00},
			CategoryID:       "cat_groc",
			CategoryName:     "Groceries",
			CategorizedItems: []categorizer.Item{{Name: "Milk", Price: 30.00, Quantity: 1}},
			Categorizations:  []categorizer.ItemCategorization{{ItemName: "Milk", CategoryID: "cat_groc", Source: categorizer.SourceRule, Confidence: 1.0}},
			Refunds: []handlers.RefundProcessResult{
				{
					Amount:           -20.00,
					Transaction:      &monarch.Transaction{ID: "tx-r", Amount: 20.00},
					CategoryID:       "cat_toys",
					CategoryName:     "Toys",
					CategorizedItems: []categorizer.Item{{Name: "LEGO", Price: 20.00, Quantity: 1}},
					Categorizations:  []categorizer.ItemCategorization{{ItemName: "LEGO", CategoryID: "cat_toys", Source: categorizer.SourceLLM, Confidence: 0.9}},
				},
			},
		}
		rep := buildOrderReportFromHandlerResult(order, res, catNames)
		assert.Equal(t, OutcomeProcessed, rep.Outcome)
		require.Len(t, rep.Refunds, 1)
		assert.Equal(t, OutcomeRefund, rep.Refunds[0].Outcome)
		assert.Equal(t, 20.00, rep.Refunds[0].TransactionAmount)

		var counts SourceCounts
		tallyReportSources(rep, &counts)
		assert.Equal(t, 1, counts.Rules)
		assert.Equal(t, 1, counts.LLM)
	})

	t.Run("refund-only order uses OutcomeRefund", func(t *testing.T) {
		tx := &monarch.Transaction{ID: "tx-ref", Amount: 20.00}
		res := &handlers.ProcessResult{
			Processed:    true,
			Transaction:  tx,
			CategoryID:   "cat_toys",
			CategoryName: "Toys",
			Refunds:      []handlers.RefundProcessResult{{Amount: -20.00, Transaction: tx, CategoryID: "cat_toys", CategoryName: "Toys"}},
		}
		rep := buildOrderReportFromHandlerResult(order, res, catNames)
		assert.Equal(t, OutcomeRefund, rep.Outcome)
		assert.Empty(t, rep.Refunds)
	})

	t.Run("pending, unmatched, skipped, and error outcomes", func(t *testing.T) {
		freshNow := order.GetDate().AddDate(0, 0, 2)
		staleNow := order.GetDate().AddDate(0, 0, 8)

		p := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: handlers.SkipReasonNotCharged}, nil, catNames, freshNow)
		assert.Equal(t, OutcomePending, p.Outcome)
		assert.Equal(t, handlers.SkipReasonNotCharged, p.Reason)

		pPostingFresh := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: handlers.SkipReasonAwaitingPosting}, nil, catNames, freshNow)
		assert.Equal(t, OutcomePending, pPostingFresh.Outcome)
		assert.Equal(t, handlers.SkipReasonAwaitingPosting, pPostingFresh.Reason)

		pPostingStale := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: handlers.SkipReasonAwaitingPosting}, nil, catNames, staleNow)
		assert.Equal(t, OutcomeUnmatched, pPostingStale.Outcome)
		assert.Equal(t, handlers.SkipReasonAwaitingPosting+" (8d old)", pPostingStale.Reason)

		s := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: "transaction already has splits"}, nil, catNames, freshNow)
		assert.Equal(t, OutcomeSkipped, s.Outcome)

		uFresh := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: "no matching transaction found"}, nil, catNames, freshNow)
		assert.Equal(t, OutcomePending, uFresh.Outcome)
		assert.Contains(t, uFresh.Reason, "awaiting Monarch transaction")

		uStale := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: "no matching transaction found"}, nil, catNames, staleNow)
		assert.Equal(t, OutcomeUnmatched, uStale.Outcome)
		assert.Contains(t, uStale.Reason, "8d old")

		e := buildOrderReportAt(order, nil, errors.New("boom"), catNames, freshNow)
		assert.Equal(t, OutcomeError, e.Outcome)
		assert.Equal(t, "boom", e.Reason)

		partialErr := buildOrderReportAt(order, &handlers.ProcessResult{
			Processed:   true,
			Transaction: &monarch.Transaction{ID: "txn-purch", Amount: -50.00},
			Splits: []*monarch.TransactionSplit{
				{CategoryID: "cat_groc", Amount: -30.00},
				{CategoryID: "cat_home", Amount: -20.00},
			},
			CategorizedItems: []categorizer.Item{
				{Name: "Milk", Price: 30.00, Quantity: 1},
				{Name: "Mystery Lamp", Price: 20.00, Quantity: 1},
			},
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Milk", CategoryID: "cat_groc", Source: categorizer.SourceCache, Confidence: 1.0},
				{ItemName: "Mystery Lamp", CategoryID: "cat_home", Source: categorizer.SourceLLM, Confidence: 0.45, NeedsReview: true},
			},
		}, errors.New("refund failed"), catNames, freshNow)
		assert.Equal(t, OutcomeError, partialErr.Outcome)
		assert.Equal(t, "refund failed", partialErr.Reason)
		assert.Equal(t, "txn-purch", partialErr.TransactionID)
		assert.Equal(t, -50.00, partialErr.TransactionAmount)
		assert.Equal(t, 1, partialErr.MatchedTransactionCount)
		require.Len(t, partialErr.Splits, 2)
		var partialSources SourceCounts
		tallyReportSources(partialErr, &partialSources)
		assert.Equal(t, 1, partialSources.Cache)
		assert.Equal(t, 1, partialSources.LLM)
		assert.Equal(t, 1, partialSources.LowConfidence)
	})
}

func TestBuildOrderReportAt_StaleWaitingReasonsEscalateToUnmatched(t *testing.T) {
	orderDate := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	order := &reportTestOrder{id: "112-4358006-2805839", date: orderDate, total: 220.18}
	freshNow := orderDate.AddDate(0, 0, 2)
	staleNow := orderDate.AddDate(0, 0, 6)

	// Stale SkipReasonAwaitingPosting, SkipReasonNotCharged, partial charges, undercharge,
	// and legacy "payment pending" must escalate to OutcomeUnmatched so Totals, table
	// UNMATCHED, and Stale Unmatched Orders agree.
	stalePosting := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: handlers.SkipReasonAwaitingPosting}, nil, nil, staleNow)
	assert.Equal(t, OutcomeUnmatched, stalePosting.Outcome)
	assert.Equal(t, handlers.SkipReasonAwaitingPosting+" (6d old)", stalePosting.Reason)

	staleNotCharged := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: "  " + handlers.SkipReasonNotCharged + "  "}, nil, nil, staleNow)
	assert.Equal(t, OutcomeUnmatched, staleNotCharged.Outcome)
	assert.Equal(t, handlers.SkipReasonNotCharged+" (6d old)", staleNotCharged.Reason)

	stalePartial := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: handlers.FormatPartialChargesSkipReason(1, 2)}, nil, nil, staleNow)
	assert.Equal(t, OutcomeUnmatched, stalePartial.Outcome)
	assert.Equal(t, "1 of 2 charges in Monarch; waiting for the rest (6d old)", stalePartial.Reason)

	underchargeReason := "only $170.58 of $209.79 billed; $39.21 remaining"
	staleUndercharge := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: underchargeReason}, nil, nil, staleNow)
	assert.Equal(t, OutcomeUnmatched, staleUndercharge.Outcome)
	assert.Equal(t, underchargeReason+" (6d old)", staleUndercharge.Reason)

	staleLegacyPending := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: "payment pending"}, nil, nil, staleNow)
	assert.Equal(t, OutcomeUnmatched, staleLegacyPending.Outcome)
	assert.Contains(t, staleLegacyPending.Reason, "(6d old)")

	// Fresh descriptive reasons remain OutcomePending with their specific reason preserved.
	freshPosting := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: handlers.SkipReasonAwaitingPosting}, nil, nil, freshNow)
	assert.Equal(t, OutcomePending, freshPosting.Outcome)
	assert.Equal(t, handlers.SkipReasonAwaitingPosting, freshPosting.Reason)

	freshNotCharged := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: handlers.SkipReasonNotCharged}, nil, nil, freshNow)
	assert.Equal(t, OutcomePending, freshNotCharged.Outcome)
	assert.Equal(t, handlers.SkipReasonNotCharged, freshNotCharged.Reason)

	freshPartial := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: handlers.FormatPartialChargesSkipReason(1, 2)}, nil, nil, freshNow)
	assert.Equal(t, OutcomePending, freshPartial.Outcome)
	assert.Equal(t, "1 of 2 charges in Monarch; waiting for the rest", freshPartial.Reason)

	freshUndercharge := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: underchargeReason}, nil, nil, freshNow)
	assert.Equal(t, OutcomePending, freshUndercharge.Outcome)
	assert.Equal(t, underchargeReason, freshUndercharge.Reason)

	// Fresh multi-charge 0-found keeps the calm generic "awaiting Monarch transaction" phrasing.
	freshMultiMiss := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: "could not find all transactions: expected 2, found 0"}, nil, nil, freshNow)
	assert.Equal(t, OutcomePending, freshMultiMiss.Outcome)
	assert.Equal(t, "awaiting Monarch transaction (2d old)", freshMultiMiss.Reason)

	// Same-day order omits "(0d old)" suffix.
	sameDayMiss := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: "could not find all transactions: expected 2, found 0"}, nil, nil, orderDate)
	assert.Equal(t, OutcomePending, sameDayMiss.Outcome)
	assert.Equal(t, "awaiting Monarch transaction", sameDayMiss.Reason)

	// Exact 5-day grace boundary (orderDate == StaleCutoff) stays OutcomePending.
	exactBoundary := orderDate.AddDate(0, 0, StaleUnmatchedDays)
	atBoundary := buildOrderReportAt(order, &handlers.ProcessResult{Skipped: true, SkipReason: handlers.SkipReasonAwaitingPosting}, nil, nil, exactBoundary)
	assert.Equal(t, OutcomePending, atBoundary.Outcome)
	assert.Equal(t, handlers.SkipReasonAwaitingPosting, atBoundary.Reason)
}

func TestBuildReconciledRecordReport_ResolvesCategoryNameFromMonarchList(t *testing.T) {
	order := &reportTestOrder{id: "ORD-REC", date: time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), total: 50.00}
	catNames := categoryNameLookup([]*monarch.TransactionCategory{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_home", Name: "Home Spending"},
	})

	record := &storage.ProcessingRecord{
		TransactionID:     "tx-old",
		TransactionAmount: -50.00,
		Splits: []storage.SplitDetail{
			// CategoryName intentionally blank (matches storage.convertSplits behavior).
			{
				CategoryID: "cat_groc",
				Amount:     -35.00,
				Notes:      "Groceries:\n- Milk $35.00",
				Items:      []storage.OrderItem{{Name: "Milk", SKU: "MILK-001", TotalPrice: 35.00, Quantity: 0}},
			},
			{
				CategoryID: "cat_home",
				Amount:     -15.00,
				Notes:      "Home Spending:\n- Soap $15.00",
				Items:      []storage.OrderItem{{Name: "Soap", TotalPrice: 15.00, Quantity: 2}},
			},
		},
	}
	tx := &monarch.Transaction{ID: "tx-posted", Amount: -50.00}

	rep := buildReconciledRecordReport(order, record, tx, catNames)
	assert.Equal(t, OutcomeReconciled, rep.Outcome)
	assert.Equal(t, "tx-posted", rep.TransactionID)
	require.Len(t, rep.Splits, 2)
	assert.Equal(t, "Groceries", rep.Splits[0].CategoryName)
	require.Len(t, rep.Splits[0].Items, 1)
	assert.Equal(t, 1, rep.Splits[0].Items[0].Quantity)
	assert.Equal(t, "MILK-001", rep.Splits[0].Items[0].SKU)
	assert.Equal(t, "Home Spending", rep.Splits[1].CategoryName)
	assert.Equal(t, 2, rep.Splits[1].Items[0].Quantity)
	assert.Empty(t, rep.Splits[1].Items[0].SKU)

	formatted := FormatOrderReport(rep, 0, nil)
	require.Len(t, formatted.Splits, 2)
	require.Len(t, formatted.Splits[0].Items, 1)
	assert.Equal(t, "MILK-001", formatted.Splits[0].Items[0].SKU)
	require.Len(t, formatted.Splits[1].Items, 1)
	assert.Empty(t, formatted.Splits[1].Items[0].SKU)

	// Single-category reconciled record without live tx falls back to record fields.
	single := buildReconciledRecordReport(order, &storage.ProcessingRecord{
		TransactionID:     "tx-single",
		TransactionAmount: -25.00,
		CategoryID:        "cat_groc",
	}, nil, catNames)
	assert.Equal(t, "tx-single", single.TransactionID)
	assert.Equal(t, -25.00, single.TransactionAmount)
	require.Len(t, single.Splits, 1)
	assert.Equal(t, "Groceries", single.Splits[0].CategoryName)

	// Notes-only unpriced multi-category reconciled record renders "Mixed (no item prices)".
	unpricedMulti := buildReconciledRecordReport(order, &storage.ProcessingRecord{
		TransactionID:     "tx-unpriced",
		TransactionAmount: -125.00,
		MonarchNotes:      "Groceries:\n- Coffee\n\nElectronics:\n- Router\n\nOrder #ORD-REC",
		Items: []storage.OrderItem{
			{Name: "Coffee", CategoryID: "cat_groc", Category: "Groceries", Source: categorizer.SourceLLM},
			{Name: "Router", CategoryID: "cat_home", Category: "Home Spending", Source: categorizer.SourceLLM},
		},
	}, &monarch.Transaction{ID: "tx-unpriced-posted", Amount: -125.00}, catNames)
	require.Len(t, unpricedMulti.Splits, 1)
	assert.Equal(t, "", unpricedMulti.Splits[0].CategoryID)
	assert.Equal(t, "Mixed (no item prices)", unpricedMulti.Splits[0].CategoryName)

	// Multi-section notes-only record with no stored items must NOT fall back to the first section header.
	noItemsMulti := buildReconciledRecordReport(order, &storage.ProcessingRecord{
		TransactionID:     "tx-unpriced-no-items",
		TransactionAmount: -125.00,
		MonarchNotes:      "Groceries:\n- Coffee\n\nElectronics:\n- Router\n\nOrder #ORD-REC",
	}, &monarch.Transaction{ID: "tx-unpriced-no-items-posted", Amount: -125.00}, catNames)
	require.Len(t, noItemsMulti.Splits, 1)
	assert.Equal(t, "", noItemsMulti.Splits[0].CategoryID)
	assert.Equal(t, "(uncategorized)", noItemsMulti.Splits[0].CategoryName)

	// Nil record returns minimal reconciled report safely.
	minimal := buildReconciledRecordReport(order, nil, tx, catNames)
	assert.Equal(t, OutcomeReconciled, minimal.Outcome)
	assert.Empty(t, minimal.Splits)
}

func TestRecordOrderReport_InvokesCallbackAndTracksPendingAndSources(t *testing.T) {
	o := &Orchestrator{}
	result := &Result{}
	var seen []OrderReport
	opts := Options{
		OrderCallback: func(r OrderReport) {
			seen = append(seen, r)
		},
	}

	o.recordOrderReport(result, opts, OrderReport{
		OrderID: "ORD-PENDING",
		Outcome: OutcomePending,
		Reason:  "payment pending",
	})
	o.recordOrderReport(result, opts, OrderReport{
		OrderID: "ORD-OK",
		Outcome: OutcomeProcessed,
		Splits: []SplitReport{
			{
				CategoryName: "Groceries",
				Amount:       -20,
				Items: []ItemReport{
					{Name: "Milk", Source: categorizer.SourceCache},
					{Name: "Mystery Snack", Source: categorizer.SourceCache, CacheSource: categorizer.SourceLLM, Confidence: 0.55},
				},
			},
			{
				CategoryName: "Books",
				Amount:       -20,
				Items:        []ItemReport{{Name: "Novel", Source: categorizer.SourceLLM, Confidence: 0.60}},
			},
		},
	})

	sortSplitReports(result.OrderReports[1].Splits)
	assert.Equal(t, "Books", result.OrderReports[1].Splits[0].CategoryName)
	assert.Equal(t, 1, result.PendingCount)
	assert.Equal(t, 2, result.Sources.Cache)
	assert.Equal(t, 1, result.Sources.LLM)
	assert.Equal(t, 2, result.Sources.LowConfidence)
	require.Len(t, seen, 2)
	assert.Equal(t, "ORD-PENDING", seen[0].OrderID)
	assert.Equal(t, "ORD-OK", seen[1].OrderID)
}

// processOrder is a test convenience wrapper over processOrderWithReport.
func (o *Orchestrator) processOrder(
	ctx context.Context,
	order providers.Order,
	providerTransactions []*monarch.Transaction,
	usedTransactionIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	opts Options,
) (bool, bool, error) {
	processed, skipped, _, err := o.processOrderWithReport(
		ctx,
		order,
		providerTransactions,
		usedTransactionIDs,
		catCategories,
		monarchCategories,
		opts,
	)
	return processed, skipped, err
}

func TestTallyReportSources_UnassignedNeedsReviewAndCustomThreshold(t *testing.T) {
	rep := OrderReport{
		ReviewThreshold: 0.46,
		Splits: []SplitReport{
			{
				CategoryName: "Groceries",
				Items: []ItemReport{
					{Name: "Milk", Source: categorizer.SourceLLM, Confidence: 0.60},                                              // >= 0.46, not low confidence
					{Name: "Abstain", Source: categorizer.SourceLLM, Confidence: 0.60, NeedsReview: true},                        // NeedsReview=true -> low confidence
					{Name: "CachedLLM", Source: categorizer.SourceCache, CacheSource: categorizer.SourceLLM, Confidence: 0.40},   // < 0.46 -> low confidence
					{Name: "CachedUser", Source: categorizer.SourceCache, CacheSource: categorizer.SourceUser, Confidence: 0.10}, // confirmed -> not low confidence
					{Name: "UnassignedItem", Source: categorizer.SourceNone, NeedsReview: true},                                  // SourceNone -> Unassigned
				},
			},
		},
		Refunds: []OrderReport{
			{
				Splits: []SplitReport{{
					Items: []ItemReport{
						{Name: "RefundMid", Source: categorizer.SourceLLM, Confidence: 0.60}, // inherits parent 0.46 threshold
					},
				}},
			},
		},
	}

	var counts SourceCounts
	tallyReportSources(rep, &counts)
	assert.Equal(t, 3, counts.LLM)
	assert.Equal(t, 2, counts.Cache)
	assert.Equal(t, 1, counts.Unassigned)
	assert.Equal(t, 2, counts.LowConfidence)

	// Verify buildSplitReports populates NeedsReview.
	built := buildSplitReports(
		nil,
		"groc",
		"Groceries",
		"",
		-20,
		[]categorizer.Item{{Name: "Abstain", Price: 20, Quantity: 1}},
		[]categorizer.ItemCategorization{{ItemName: "Abstain", CategoryID: "groc", CategoryName: "Groceries", Confidence: 0.6, NeedsReview: true, Source: categorizer.SourceLLM}},
		nil,
	)
	require.Len(t, built, 1)
	require.Len(t, built[0].Items, 1)
	assert.True(t, built[0].Items[0].NeedsReview)
}

func TestBuildOrderReportAt_MixedAndAllUnassignedNotesOnlyLabel(t *testing.T) {
	order := &reportTestOrder{id: "ORD-MIX", date: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC), total: 12.0}
	catNames := map[string]string{"cat-groc": "Groceries"}

	t.Run("mixed mapped and unassigned items use Mixed (unassigned items)", func(t *testing.T) {
		res := &handlers.ProcessResult{
			Processed:    true,
			Transaction:  &monarch.Transaction{ID: "tx-mix", Amount: -12.00},
			MonarchNotes: "Groceries:\n- Milk ($5.00)\n\nUnassigned:\n- Mystery ($7.00)",
			CategorizedItems: []categorizer.Item{
				{Name: "Milk", Price: 5.00, Quantity: 1},
				{Name: "Mystery", Price: 7.00, Quantity: 1},
			},
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Milk", CategoryID: "cat-groc", CategoryName: "Groceries", Source: categorizer.SourceLLM, Confidence: 0.90},
				{ItemName: "Mystery", CategoryID: "", Source: categorizer.SourceNone, NeedsReview: true},
			},
		}
		rep := buildOrderReportAt(order, res, nil, catNames, time.Now())
		require.Len(t, rep.Splits, 1)
		assert.Equal(t, "", rep.Splits[0].CategoryID)
		assert.Equal(t, "Mixed (unassigned items)", rep.Splits[0].CategoryName)
	})

	t.Run("all unassigned items use Unassigned", func(t *testing.T) {
		res := &handlers.ProcessResult{
			Processed:    true,
			Transaction:  &monarch.Transaction{ID: "tx-none", Amount: -12.00},
			MonarchNotes: "Unassigned:\n- Mystery ($12.00)",
			CategorizedItems: []categorizer.Item{
				{Name: "Mystery", Price: 12.00, Quantity: 1},
			},
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Mystery", CategoryID: "", Source: categorizer.SourceNone, NeedsReview: true},
			},
		}
		rep := buildOrderReportAt(order, res, nil, catNames, time.Now())
		require.Len(t, rep.Splits, 1)
		assert.Equal(t, "", rep.Splits[0].CategoryID)
		assert.Equal(t, "Unassigned", rep.Splits[0].CategoryName)
	})

	t.Run("unpriced multi-category notes-only order uses Mixed (no item prices)", func(t *testing.T) {
		res := &handlers.ProcessResult{
			Processed:    true,
			Transaction:  &monarch.Transaction{ID: "tx-unpriced", Amount: -125.00},
			MonarchNotes: "Groceries:\n- Kirkland Coffee\n\nElectronics:\n- Wi-Fi Router\n\nOrder #ONL-2",
			CategorizedItems: []categorizer.Item{
				{Name: "Kirkland Coffee", Price: 0, Quantity: 1, SKU: "1553261"},
				{Name: "Wi-Fi Router", Price: 0, Quantity: 1, SKU: "9988776"},
			},
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Kirkland Coffee", CategoryID: "cat-groc", CategoryName: "Groceries", Source: categorizer.SourceLLM, Confidence: 0.95},
				{ItemName: "Wi-Fi Router", CategoryID: "cat-elec", CategoryName: "Electronics", Source: categorizer.SourceLLM, Confidence: 0.95},
			},
		}
		rep := buildOrderReportAt(order, res, nil, catNames, time.Now())
		require.Len(t, rep.Splits, 1)
		assert.Equal(t, "", rep.Splits[0].CategoryID)
		assert.Equal(t, "Mixed (no item prices)", rep.Splits[0].CategoryName)
		assert.Equal(t, -125.00, rep.Splits[0].Amount)
		require.Len(t, rep.Splits[0].Items, 2)
		assert.Equal(t, "1553261", rep.Splits[0].Items[0].SKU)
		assert.Equal(t, "9988776", rep.Splits[0].Items[1].SKU)

		formatted := FormatOrderReport(rep, LowConfidenceThreshold, nil)
		require.Len(t, formatted.Splits, 1)
		assert.Equal(t, "Mixed (no item prices)", formatted.Splits[0].CategoryName)
		require.Len(t, formatted.Splits[0].Items, 2)
		assert.Equal(t, "1553261", formatted.Splits[0].Items[0].SKU)
		assert.Equal(t, "9988776", formatted.Splits[0].Items[1].SKU)
	})

	t.Run("whitespace-padded category IDs are trimmed before classifying notes-only labels", func(t *testing.T) {
		mixedPadded := resolveUnassignedOrNotesCategoryName("", "", "Groceries:\n- Coffee\n\nElectronics:\n- Router", []categorizer.ItemCategorization{
			{ItemName: "Coffee", CategoryID: "  cat-groc  "},
			{ItemName: "Router", CategoryID: "  cat-elec  "},
		}, catNames)
		assert.Equal(t, "Mixed (no item prices)", mixedPadded)

		unassignedPadded := resolveUnassignedOrNotesCategoryName("", "", "Groceries:\n- Coffee\n\nUnassigned:\n- Mystery", []categorizer.ItemCategorization{
			{ItemName: "Coffee", CategoryID: "  cat-groc  "},
			{ItemName: "Mystery", CategoryID: "   "},
		}, catNames)
		assert.Equal(t, "Mixed (unassigned items)", unassignedPadded)
	})
}

func TestItemNeedsReview(t *testing.T) {
	cases := []struct {
		name      string
		item      ItemReport
		threshold float64
		want      bool
	}{
		{
			name:      "explicit NeedsReview flag on LLM needs review even above threshold",
			item:      ItemReport{Source: categorizer.SourceLLM, Confidence: 0.95, NeedsReview: true},
			threshold: 0.75,
			want:      true,
		},
		{
			name:      "explicit NeedsReview flag on LLM cache hit needs review even above threshold",
			item:      ItemReport{Source: categorizer.SourceCache, CacheSource: categorizer.SourceLLM, Confidence: 0.95, NeedsReview: true},
			threshold: 0.75,
			want:      true,
		},
		{
			name:      "unassigned SourceNone always needs review even without NeedsReview flag",
			item:      ItemReport{Source: categorizer.SourceNone, Confidence: 1.0},
			threshold: 0.75,
			want:      true,
		},
		{
			name:      "deterministic rule is immune even if NeedsReview is set",
			item:      ItemReport{Source: categorizer.SourceRule, NeedsReview: true},
			threshold: 0.75,
			want:      false,
		},
		{
			name:      "user edit is immune even if NeedsReview is set",
			item:      ItemReport{Source: categorizer.SourceUser, NeedsReview: true},
			threshold: 0.75,
			want:      false,
		},
		{
			name:      "LLM below threshold needs review",
			item:      ItemReport{Source: categorizer.SourceLLM, Confidence: 0.74},
			threshold: 0.75,
			want:      true,
		},
		{
			name:      "LLM at threshold does not need review",
			item:      ItemReport{Source: categorizer.SourceLLM, Confidence: 0.75},
			threshold: 0.75,
			want:      false,
		},
		{
			name:      "LLM with unknown confidence needs review",
			item:      ItemReport{Source: categorizer.SourceLLM, Confidence: 0.99, ConfidenceUnknown: true},
			threshold: 0.75,
			want:      true,
		},
		{
			name:      "LLM cache hit below custom threshold needs review",
			item:      ItemReport{Source: categorizer.SourceCache, CacheSource: categorizer.SourceLLM, Confidence: 0.80},
			threshold: 0.85,
			want:      true,
		},
		{
			name:      "LLM cache hit with unknown confidence needs review",
			item:      ItemReport{Source: categorizer.SourceCache, CacheSource: categorizer.SourceLLM, ConfidenceUnknown: true},
			threshold: 0.75,
			want:      true,
		},
		{
			name:      "user cache hit below threshold does not need review",
			item:      ItemReport{Source: categorizer.SourceCache, CacheSource: categorizer.SourceUser, Confidence: 0.10},
			threshold: 0.75,
			want:      false,
		},
		{
			name:      "learned cache hit does not need review",
			item:      ItemReport{Source: categorizer.SourceCache, CacheSource: categorizer.SourceLearned, Confidence: 0.10},
			threshold: 0.75,
			want:      false,
		},
		{
			name:      "rule does not need review",
			item:      ItemReport{Source: categorizer.SourceRule, Confidence: 1.0},
			threshold: 0.75,
			want:      false,
		},
		{
			name:      "non-positive threshold falls back to LowConfidenceThreshold",
			item:      ItemReport{Source: categorizer.SourceLLM, Confidence: LowConfidenceThreshold - 0.01},
			threshold: 0,
			want:      true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ItemNeedsReview(tc.item, tc.threshold))
		})
	}
}

func TestFormatOrderReports(t *testing.T) {
	empty := FormatOrderReports(nil, 0.75, nil)
	assert.NotNil(t, empty)
	assert.Empty(t, empty)

	orderDate := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	srcGroup := []string{"Item A", "Item B"}
	formatted := FormatOrderReports([]OrderReport{
		{
			OrderID:                 "ORD-1",
			OrderDate:               orderDate,
			OrderTotal:              45.00,
			Outcome:                 OutcomeProcessed,
			Reason:                  "raw-reason",
			TransactionID:           "tx-1",
			TransactionAmount:       -45.00,
			MatchedTransactionCount: 1,
			ReviewThreshold:         0.80,
			Splits: []SplitReport{
				{
					CategoryID:   "cat-1",
					CategoryName: "Groceries",
					Amount:       -45.00,
					Items: []ItemReport{
						{Name: "Low Conf", Price: 20.00, Quantity: 1, Source: categorizer.SourceLLM, Confidence: 0.79},
						{Name: "High Conf", Price: 25.00, Quantity: 2, Source: categorizer.SourceLLM, Confidence: 0.85},
						{Name: "Legacy Unscored", Price: 5.00, Quantity: 1, Source: categorizer.SourceCache, CacheSource: categorizer.SourceLLM, ConfidenceUnknown: true},
						{Name: "Scored Zero", Price: 4.00, Quantity: 1, Source: categorizer.SourceLLM, Confidence: 0.0},
					},
				},
			},
			Refunds: []OrderReport{
				{
					OrderID:   "ORD-1-REF",
					Outcome:   OutcomeRefund,
					Reason:    "refund-raw",
					GroupSize: 2,
					Splits: []SplitReport{
						{
							CategoryID:   "cat-1",
							CategoryName: "Groceries",
							Amount:       10.00,
							Items: []ItemReport{
								{Name: "Returned", Price: 10.00, Quantity: 1, Source: categorizer.SourceLLM, Confidence: 0.79},
							},
						},
					},
				},
			},
			GroupSize:  2,
			GroupItems: srcGroup,
		},
	}, 0.75, func(s string) string { return "clean:" + s })

	require.Len(t, formatted, 1)
	got := formatted[0]
	assert.Equal(t, "ORD-1", got.OrderID)
	assert.Equal(t, "2026-12-10", got.OrderDate)
	assert.Equal(t, "clean:raw-reason", got.Reason)
	require.Len(t, got.Splits, 1)
	require.Len(t, got.Splits[0].Items, 4)
	assert.True(t, got.Splits[0].Items[0].NeedsReview, "0.79 < parent threshold 0.80")
	assert.False(t, got.Splits[0].Items[1].NeedsReview, "0.85 >= parent threshold 0.80")
	assert.True(t, got.Splits[0].Items[2].NeedsReview, "legacy unscored cache row needs review")
	assert.True(t, got.Splits[0].Items[2].ConfidenceUnknown, "legacy unscored cache row preserves confidence_unknown")
	assert.True(t, got.Splits[0].Items[3].NeedsReview, "scored 0.0 LLM row needs review")
	assert.False(t, got.Splits[0].Items[3].ConfidenceUnknown, "scored 0.0 LLM row does not set confidence_unknown")

	legacyJSON, err := json.Marshal(got.Splits[0].Items[2])
	require.NoError(t, err)
	assert.Contains(t, string(legacyJSON), `"confidence_unknown":true`)
	scoredZeroJSON, err := json.Marshal(got.Splits[0].Items[3])
	require.NoError(t, err)
	assert.NotContains(t, string(scoredZeroJSON), `"confidence_unknown"`)

	require.Len(t, got.Refunds, 1)
	assert.Equal(t, "", got.Refunds[0].OrderDate, "zero OrderDate formats as empty string")
	assert.Equal(t, "clean:refund-raw", got.Refunds[0].Reason)
	assert.True(t, got.Refunds[0].Splits[0].Items[0].NeedsReview, "0.79 needs review because refund inherits parent threshold 0.80 instead of formatter default 0.75")

	// Cloned GroupItems must not alias input slice.
	srcGroup[0] = "MUTATED"
	assert.Equal(t, []string{"Item A", "Item B"}, got.GroupItems)
}

func TestBuildSplitReportsAndFormatOrderReport_ItemIndexAndStagedOrderID(t *testing.T) {
	items := []categorizer.Item{
		{Name: "Coffee Beans", Price: 12.00, Quantity: 1},
		{Name: "Paper Towels", Price: 18.00, Quantity: 1},
	}
	cats := []categorizer.ItemCategorization{
		{ItemName: "Coffee Beans", CategoryID: "cat_groc", CategoryName: "Groceries", Source: categorizer.SourceLLM, Confidence: 0.9},
		{ItemName: "Paper Towels", CategoryID: "cat_home", CategoryName: "Household", Source: categorizer.SourceLLM, Confidence: 0.6},
	}
	splits := []*monarch.TransactionSplit{
		{CategoryID: "cat_groc", Amount: -12.00},
		{CategoryID: "cat_home", Amount: -18.00},
	}
	catNames := map[string]string{"cat_groc": "Groceries", "cat_home": "Household"}

	built := buildSplitReports(splits, "", "", "", -30.00, items, cats, catNames)
	require.Len(t, built, 2)

	// Verify 0-based ItemIndex is attached to each item across splits.
	idxByName := make(map[string]int, 2)
	for _, sp := range built {
		for _, it := range sp.Items {
			require.NotNil(t, it.ItemIndex, "buildSplitReports must populate 0-based ItemIndex for %s", it.Name)
			idxByName[it.Name] = *it.ItemIndex
		}
	}
	assert.Equal(t, map[string]int{"Coffee Beans": 0, "Paper Towels": 1}, idxByName)

	// Verify FormatOrderReport clones non-nil ItemIndex, preserves nil ItemIndex,
	// and propagates StagedOrderID in JSON wire output.
	zero := 0
	rep := FormatOrderReport(OrderReport{
		OrderID:       "AMZ-100",
		StagedOrderID: "amazon-refund:RMA-1",
		Outcome:       OutcomeRefund,
		Splits: []SplitReport{
			{
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Amount:       12.00,
				Items: []ItemReport{
					{ItemIndex: &zero, Name: "Indexed Zero", Price: 12.00, Quantity: 1},
					{ItemIndex: nil, Name: "Unindexed Legacy", Price: 5.00, Quantity: 1},
				},
			},
		},
	}, 0.75, nil)

	assert.Equal(t, "AMZ-100", rep.OrderID)
	assert.Equal(t, "amazon-refund:RMA-1", rep.StagedOrderID)
	require.Len(t, rep.Splits, 1)
	require.Len(t, rep.Splits[0].Items, 2)
	require.NotNil(t, rep.Splits[0].Items[0].ItemIndex)
	assert.Equal(t, 0, *rep.Splits[0].Items[0].ItemIndex)
	assert.Nil(t, rep.Splits[0].Items[1].ItemIndex)

	// Mutating source zero must not mutate formatted pointer.
	zero = 99
	assert.Equal(t, 0, *rep.Splits[0].Items[0].ItemIndex)

	rawJSON, err := json.Marshal(rep)
	require.NoError(t, err)
	assert.Contains(t, string(rawJSON), `"staged_order_id":"amazon-refund:RMA-1"`)
	item0JSON, err := json.Marshal(rep.Splits[0].Items[0])
	require.NoError(t, err)
	assert.Contains(t, string(item0JSON), `"item_index":0`)
	item1JSON, err := json.Marshal(rep.Splits[0].Items[1])
	require.NoError(t, err)
	assert.NotContains(t, string(item1JSON), `"item_index"`)
}
