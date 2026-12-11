package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	walmartprovider "github.com/eshaffer321/itemize/internal/adapters/providers/walmart"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Layer 2 of deduplication (docs/deduplication-safety.md): a matched Monarch
// transaction that already carries splits is never consolidated, reviewed or
// rewritten, by any handler. These tests pin that rule for Walmart and Amazon;
// SimpleHandler's copy lives in simple_test.go.

func assertAlreadySplitSkip(t *testing.T, result *ProcessResult, err error, splitID string) {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Skipped)
	assert.False(t, result.Processed)
	assert.Equal(t, SkipReasonAlreadySplit, result.SkipReason)
	require.NotNil(t, result.Transaction)
	assert.Equal(t, splitID, result.Transaction.ID)
}

func TestWalmartHandler_AlreadySplit_SingleTransactionPaths(t *testing.T) {
	orderDate := time.Now()
	item := []providers.OrderItem{&walmartTestItem{name: "Milk", price: 45, quantity: 1}}
	tests := []struct {
		name  string
		order *walmartTestOrder
		txns  []*monarch.Transaction
	}{
		{
			name:  "ledger charge equals order total",
			order: &walmartTestOrder{id: "W-TOTAL", date: orderDate, total: 50, subtotal: 45, tax: 5, items: item, charges: []float64{50}},
			txns:  []*monarch.Transaction{{ID: "split", Amount: -50, Date: walmartToMonarchDate(orderDate), HasSplits: true}},
		},
		{
			name:  "ledger charge differs from order total (gift card)",
			order: &walmartTestOrder{id: "W-LEDGER", date: orderDate, total: 50, subtotal: 45, tax: 5, items: item, charges: []float64{40}},
			txns:  []*monarch.Transaction{{ID: "split", Amount: -40, Date: walmartToMonarchDate(orderDate), HasSplits: true}},
		},
		{
			name:  "ledger unavailable, falls back to order total",
			order: &walmartTestOrder{id: "W-FALLBACK", date: orderDate, total: 50, subtotal: 45, tax: 5, items: item, chargesErr: errors.New("ledger unavailable")},
			txns:  []*monarch.Transaction{{ID: "split", Amount: -50, Date: walmartToMonarchDate(orderDate), HasSplits: true}},
		},
		{
			name:  "multi-delivery matched by one aggregate transaction",
			order: &walmartTestOrder{id: "W-AGG", date: orderDate, total: 51.15, subtotal: 47, tax: 4.15, items: item, charges: []float64{42.16, 8.99}, isMultiDeliver: true},
			txns:  []*monarch.Transaction{{ID: "split", Amount: -51.15, Date: walmartToMonarchDate(orderDate), HasSplits: true}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
			monarchClient := &walmartTestMonarch{}
			consolidator := &walmartTestConsolidator{}
			handler := createTestWalmartHandler(t, splitter, consolidator, monarchClient)
			used := map[string]bool{}

			result, err := handler.ProcessOrder(context.Background(), tt.order, tt.txns, used, nil, nil, false)

			assertAlreadySplitSkip(t, result, err, "split")
			assert.Zero(t, monarchClient.updateCount, "must not update an already-split transaction")
			assert.Zero(t, monarchClient.updateSplitsCount, "must not overwrite existing splits")
			assert.Empty(t, splitter.calls, "must not categorize")
			assert.Empty(t, consolidator.receivedTransactions)
			assert.Equal(t, map[string]bool{"split": true}, used, "the split transaction stays reserved for this run")
		})
	}
}

func TestWalmartHandler_AlreadySplit_MultiDeliverySkipsBeforeConsolidation(t *testing.T) {
	orderDate := time.Now()
	order := &walmartTestOrder{
		id: "W-MULTI", date: orderDate, total: 150, subtotal: 140, tax: 10, isMultiDeliver: true,
		items:   []providers.OrderItem{&walmartTestItem{name: "Item", price: 140, quantity: 1}},
		charges: []float64{80, 70},
	}
	txns := []*monarch.Transaction{
		{ID: "unsplit", Amount: -80, Date: walmartToMonarchDate(orderDate)},
		{ID: "split", Amount: -70, Date: walmartToMonarchDate(orderDate.AddDate(0, 0, 1)), HasSplits: true},
	}
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	monarchClient := &walmartTestMonarch{}
	consolidator := &walmartTestConsolidator{result: &ConsolidationResult{ConsolidatedTransaction: &monarch.Transaction{ID: "unsplit", Amount: -150}}}
	handler := createTestWalmartHandler(t, splitter, consolidator, monarchClient)
	used := map[string]bool{}

	result, err := handler.ProcessOrder(context.Background(), order, txns, used, nil, nil, false)

	assertAlreadySplitSkip(t, result, err, "split")
	assert.Empty(t, consolidator.receivedTransactions, "must not merge or delete transactions")
	assert.Zero(t, monarchClient.updateCount)
	assert.Zero(t, monarchClient.updateSplitsCount)
	assert.Empty(t, splitter.calls)
	assert.Equal(t, map[string]bool{"split": true}, used, "only the split transaction stays reserved")
}

func TestWalmartHandler_AlreadySplit_AggregateSubsetSkipsBeforeConsolidation(t *testing.T) {
	orderDate := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	order := &walmartTestOrder{
		id: "W-AGG-SUBSET", date: orderDate, total: 100, subtotal: 95, tax: 5, isMultiDeliver: true,
		items:   []providers.OrderItem{&walmartTestItem{name: "Item", price: 95, quantity: 1}},
		charges: []float64{60, 40},
	}
	// The bank re-split the $100 order into $70 + $30, so the subset fallback matches both.
	txns := []*monarch.Transaction{
		{ID: "split", Amount: -70, Date: walmartToMonarchDate(orderDate), HasSplits: true},
		{ID: "unsplit", Amount: -30, Date: walmartToMonarchDate(orderDate.AddDate(0, 0, 1))},
	}
	consolidator := &walmartTestConsolidator{result: &ConsolidationResult{ConsolidatedTransaction: &monarch.Transaction{ID: "split", Amount: -100}}}
	monarchClient := &walmartTestMonarch{}
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	handler := createTestWalmartHandler(t, splitter, consolidator, monarchClient)
	used := map[string]bool{}

	result, err := handler.ProcessOrder(context.Background(), order, txns, used, nil, nil, false)

	assertAlreadySplitSkip(t, result, err, "split")
	assert.Empty(t, consolidator.receivedTransactions)
	assert.Zero(t, monarchClient.updateCount)
	assert.Zero(t, monarchClient.updateSplitsCount)
	assert.Equal(t, map[string]bool{"split": true}, used)
}

func TestWalmartHandler_AlreadySplit_InterruptedConsolidationIsNotResumed(t *testing.T) {
	orderDate := time.Now()
	charges := []float64{60, 40}
	order := &walmartTestOrder{
		id: "W-RESUME", date: orderDate, total: 100, subtotal: 95, tax: 5, isMultiDeliver: true,
		items:   []providers.OrderItem{&walmartTestItem{name: "Item", price: 95, quantity: 1}},
		charges: charges,
	}
	// The primary already carries the consolidated amount and note, and has
	// splits; one extra charge was never deleted.
	txns := []*monarch.Transaction{
		{ID: "primary", Amount: -100, Date: walmartToMonarchDate(orderDate), Notes: MergeNote(charges), HasSplits: true},
		{ID: "extra", Amount: -40, Date: walmartToMonarchDate(orderDate)},
	}
	consolidator := &walmartTestConsolidator{result: &ConsolidationResult{ConsolidatedTransaction: &monarch.Transaction{ID: "primary", Amount: -100}}}
	monarchClient := &walmartTestMonarch{}
	handler := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "groceries"}, consolidator, monarchClient)
	used := map[string]bool{}

	result, err := handler.ProcessOrder(context.Background(), order, txns, used, nil, nil, false)

	assertAlreadySplitSkip(t, result, err, "primary")
	assert.Empty(t, consolidator.receivedTransactions, "must not delete the leftover charge")
	assert.Zero(t, monarchClient.updateCount)
	assert.Zero(t, monarchClient.updateSplitsCount)
	assert.Equal(t, map[string]bool{"primary": true, "extra": true}, used,
		"the leftover charge belongs to this order's interrupted merge; no other order may take it")
}

func TestWalmartHandler_AlreadySplit_InterruptedConsolidationReservesMergedPrimary(t *testing.T) {
	orderDate := time.Now()
	charges := []float64{60, 40}
	order := &walmartTestOrder{
		id: "W-RESUME-SPLIT-EXTRA", date: orderDate, total: 100, subtotal: 95, tax: 5, isMultiDeliver: true,
		items:   []providers.OrderItem{&walmartTestItem{name: "Item", price: 95, quantity: 1}},
		charges: charges,
	}
	// The primary already carries the merged amount but no splits; the leftover
	// charge is the split one.
	txns := []*monarch.Transaction{
		{ID: "primary", Amount: -100, Date: walmartToMonarchDate(orderDate), Notes: MergeNote(charges)},
		{ID: "split-extra", Amount: -40, Date: walmartToMonarchDate(orderDate), HasSplits: true},
	}
	consolidator := &walmartTestConsolidator{result: &ConsolidationResult{ConsolidatedTransaction: &monarch.Transaction{ID: "primary", Amount: -100}}}
	monarchClient := &walmartTestMonarch{}
	handler := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "groceries"}, consolidator, monarchClient)
	used := map[string]bool{}

	result, err := handler.ProcessOrder(context.Background(), order, txns, used, nil, nil, false)

	assertAlreadySplitSkip(t, result, err, "split-extra")
	assert.Empty(t, consolidator.receivedTransactions)
	assert.Zero(t, monarchClient.updateCount)
	assert.Zero(t, monarchClient.updateSplitsCount)
	assert.Equal(t, map[string]bool{"primary": true, "split-extra": true}, used,
		"the primary already carries this order's merged amount, so a later order must not match it")
}

func TestWalmartHandler_AlreadySplit_RefundOnlyCreditIsNotRewritten(t *testing.T) {
	orderDate := time.Now()
	returned := []providers.OrderItem{&walmartTestItem{name: "Returned item", price: 15, quantity: 1}}
	order := &walmartTestOrder{
		id: "W-REFUND", date: orderDate, total: 15, subtotal: 15, items: returned,
		chargesErr:    fmt.Errorf("%w (order may be fully refunded or paid entirely with gift card)", walmartprovider.ErrNoPositiveCharges),
		refundCharges: []float64{15},
		refundItems:   returned,
	}
	txns := []*monarch.Transaction{{ID: "split-credit", Amount: 15, Date: walmartToMonarchDate(orderDate), HasSplits: true}}
	monarchClient := &walmartTestMonarch{}
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	handler := createTestWalmartHandler(t, splitter, nil, monarchClient)
	used := map[string]bool{}

	result, err := handler.ProcessOrder(context.Background(), order, txns, used, nil, nil, false)

	assertAlreadySplitSkip(t, result, err, "split-credit")
	assert.Empty(t, result.Refunds)
	assert.Zero(t, monarchClient.updateCount)
	assert.Zero(t, monarchClient.updateSplitsCount)
	assert.Empty(t, splitter.calls)
	assert.Equal(t, map[string]bool{"split-credit": true}, used)
}

func TestWalmartHandler_AlreadySplit_PurchaseSkipsWholeOrderIncludingRefund(t *testing.T) {
	orderDate := time.Now()
	order := &walmartTestOrder{
		id: "W-PURCHASE-REFUND", date: orderDate, total: 50, subtotal: 45, tax: 5,
		items:         []providers.OrderItem{&walmartTestItem{name: "Milk", price: 45, quantity: 1}},
		charges:       []float64{50},
		refundCharges: []float64{5.58},
		refundItems:   []providers.OrderItem{&walmartTestItem{name: "Milk", price: 5, quantity: 1}},
	}
	txns := []*monarch.Transaction{
		{ID: "split-purchase", Amount: -50, Date: walmartToMonarchDate(orderDate), HasSplits: true},
		{ID: "refund", Amount: 5.58, Date: walmartToMonarchDate(orderDate.AddDate(0, 0, 1))},
	}
	monarchClient := &walmartTestMonarch{}
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	handler := createTestWalmartHandler(t, splitter, nil, monarchClient)
	used := map[string]bool{}

	result, err := handler.ProcessOrder(context.Background(), order, txns, used, nil, nil, false)

	assertAlreadySplitSkip(t, result, err, "split-purchase")
	assert.Empty(t, result.Refunds)
	assert.Zero(t, monarchClient.updateCount, "the refund must not be categorized either")
	assert.Zero(t, monarchClient.updateSplitsCount)
	assert.Equal(t, map[string]bool{"split-purchase": true}, used, "the refund credit stays free")
}

func TestWalmartHandler_AlreadySplit_RefundCreditLeavesProcessedPurchase(t *testing.T) {
	orderDate := time.Now()
	order := &walmartTestOrder{
		id: "W-REFUND-SPLIT", date: orderDate, total: 50, subtotal: 45, tax: 5,
		items:         []providers.OrderItem{&walmartTestItem{name: "Milk", price: 45, quantity: 1}},
		charges:       []float64{50},
		refundCharges: []float64{5.58},
		refundItems:   []providers.OrderItem{&walmartTestItem{name: "Milk", price: 5, quantity: 1}},
	}
	txns := []*monarch.Transaction{
		{ID: "purchase", Amount: -50, Date: walmartToMonarchDate(orderDate)},
		{ID: "split-refund", Amount: 5.58, Date: walmartToMonarchDate(orderDate.AddDate(0, 0, 1)), HasSplits: true},
	}
	monarchClient := &walmartTestMonarch{}
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	handler := createTestWalmartHandler(t, splitter, nil, monarchClient)

	result, err := handler.ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, false)

	require.NoError(t, err)
	assert.True(t, result.Processed, "the purchase is still categorized")
	assert.Equal(t, "purchase", result.Transaction.ID)
	assert.Empty(t, result.Refunds, "the split refund credit is left alone")
	require.Len(t, monarchClient.updateCalls, 1)
	assert.Equal(t, "purchase", monarchClient.updateCalls[0].id)
	assert.Zero(t, monarchClient.updateSplitsCount)
}

func TestWalmartHandler_AlreadySplit_UnmatchedPurchaseWithSplitRefundStaysUnmatched(t *testing.T) {
	orderDate := time.Now()
	order := &walmartTestOrder{
		id: "W-NO-PURCHASE", date: orderDate, total: 50, subtotal: 45, tax: 5,
		items:         []providers.OrderItem{&walmartTestItem{name: "Milk", price: 45, quantity: 1}},
		charges:       []float64{50},
		refundCharges: []float64{5.58},
		refundItems:   []providers.OrderItem{&walmartTestItem{name: "Milk", price: 5, quantity: 1}},
	}
	// No purchase transaction in Monarch; only the refund credit, already split.
	txns := []*monarch.Transaction{
		{ID: "split-refund", Amount: 5.58, Date: walmartToMonarchDate(orderDate.AddDate(0, 0, 1)), HasSplits: true},
	}
	monarchClient := &walmartTestMonarch{}
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	handler := createTestWalmartHandler(t, splitter, nil, monarchClient)
	used := map[string]bool{}

	result, err := handler.ProcessOrder(context.Background(), order, txns, used, nil, nil, false)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Skipped)
	assert.False(t, result.Processed, "a skipped split refund must not turn the order into a processed one")
	assert.Equal(t, "no matching transaction found", result.SkipReason)
	assert.Empty(t, result.Refunds)
	assert.Zero(t, monarchClient.updateCount)
	assert.Zero(t, monarchClient.updateSplitsCount)
	assert.Empty(t, splitter.calls)
	assert.Equal(t, map[string]bool{"split-refund": true}, used)
}

func TestWalmartHandler_AlreadySplit_InterruptedMergeWarnsAboutLeftoverCharges(t *testing.T) {
	orderDate := time.Now()
	charges := []float64{60, 40}
	order := &walmartTestOrder{
		id: "W-LEFTOVER", date: orderDate, total: 100, subtotal: 95, tax: 5, isMultiDeliver: true,
		items:   []providers.OrderItem{&walmartTestItem{name: "Item", price: 95, quantity: 1}},
		charges: charges,
	}
	// The merged primary was split, and a $40 charge matching one of the
	// original charges is still listed: a failed deletion, or an unrelated charge.
	txns := []*monarch.Transaction{
		{ID: "primary", Amount: -100, Date: walmartToMonarchDate(orderDate), Notes: MergeNote(charges), HasSplits: true},
		{ID: "txn-extra-40", Amount: -40, Date: walmartToMonarchDate(orderDate)},
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	handler := NewWalmartHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}),
		&walmartTestConsolidator{}, &walmartTestSplitter{categoryID: "groceries"}, &walmartTestMonarch{}, logger)

	result, err := handler.ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, false)

	assertAlreadySplitSkip(t, result, err, "primary")
	assert.Contains(t, logs.String(), "level=WARN", "a possibly double-counted leftover charge needs the user's attention")
	// Matched only by amount and date, so it's named as a charge to check, not one to delete.
	assert.Contains(t, logs.String(), "possible_leftover_transaction_ids=[txn-extra-40]", "the warning names the charge to check")
}

func TestAmazonHandler_AlreadySplit_SingleCharge(t *testing.T) {
	orderDate := time.Now()
	order := &mockAmazonOrder{
		id: "A-SINGLE", date: orderDate, total: 50, subtotal: 50,
		items:       []providers.OrderItem{&mockItem{name: "Item", price: 50}},
		bankCharges: []float64{50},
	}
	txns := []*monarch.Transaction{{ID: "split", Amount: -50, Date: toMonarchDate(orderDate), HasSplits: true}}
	splitter := &mockSplitter{categoryID: "household", notes: "Household"}
	monarchClient := &mockMonarch{}
	handler := NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), &mockConsolidator{}, splitter, monarchClient, nil)
	used := map[string]bool{}

	result, err := handler.ProcessOrder(context.Background(), order, txns, used, nil, nil, false)

	assertAlreadySplitSkip(t, result, err, "split")
	assert.False(t, monarchClient.updateCalled)
	assert.False(t, monarchClient.updateSplitsCalled)
	assert.Nil(t, splitter.lastOrder, "must not categorize")
	assert.Equal(t, map[string]bool{"split": true}, used)
}

func TestAmazonHandler_AlreadySplit_MultiChargeSkipsBeforeConsolidation(t *testing.T) {
	orderDate := time.Now()
	order := &mockAmazonOrder{
		id: "A-MULTI", date: orderDate, total: 50, subtotal: 50,
		items:       []providers.OrderItem{&mockItem{name: "Item", price: 50}},
		bankCharges: []float64{30, 20},
	}
	txns := []*monarch.Transaction{
		{ID: "unsplit", Amount: -30, Date: toMonarchDate(orderDate)},
		{ID: "split", Amount: -20, Date: toMonarchDate(orderDate), HasSplits: true},
	}
	consolidator := &mockConsolidator{}
	splitter := &mockSplitter{categoryID: "household", notes: "Household"}
	monarchClient := &mockMonarch{}
	handler := NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), consolidator, splitter, monarchClient, nil)
	used := map[string]bool{}

	result, err := handler.ProcessOrder(context.Background(), order, txns, used, nil, nil, false)

	assertAlreadySplitSkip(t, result, err, "split")
	assert.Nil(t, consolidator.lastOrder, "must not merge or delete transactions")
	assert.False(t, monarchClient.updateCalled)
	assert.False(t, monarchClient.updateSplitsCalled)
	assert.Nil(t, splitter.lastOrder)
	assert.Equal(t, map[string]bool{"split": true}, used, "only the split transaction stays reserved")
}

func TestAlreadySplit_ReviewerIsNeverPrompted(t *testing.T) {
	failReviewer := func(t *testing.T) func(context.Context, ReviewRequest) (ReviewDecision, error) {
		return func(context.Context, ReviewRequest) (ReviewDecision, error) {
			t.Error("reviewer must not be prompted for an already-split transaction")
			return ReviewDecision{Action: ReviewSkip}, nil
		}
	}

	t.Run("amazon multi-shipment (deferred consolidation)", func(t *testing.T) {
		h, mon, con, cat, order, txns := rvAmazonSetup(0.5)
		txns[1].HasSplits = true
		h.SetReviewer(failReviewer(t), ReviewPolicy{})

		res, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)

		assertAlreadySplitSkip(t, res, err, txns[1].ID)
		assert.Zero(t, con.calls)
		assert.Zero(t, cat.calls, "must not call the LLM")
		assert.Empty(t, mon.updateTxn)
		assert.Empty(t, mon.updateSplits)
	})

	t.Run("walmart multi-delivery", func(t *testing.T) {
		h, mon, con, cat, order, txns := rvWalmartSetup(0.5)
		txns[0].HasSplits = true
		h.SetReviewer(failReviewer(t), ReviewPolicy{})

		res, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)

		assertAlreadySplitSkip(t, res, err, txns[0].ID)
		assert.Zero(t, con.calls)
		assert.Zero(t, cat.calls, "must not call the LLM")
		assert.Empty(t, mon.updateTxn)
		assert.Empty(t, mon.updateSplits)
	})
}
