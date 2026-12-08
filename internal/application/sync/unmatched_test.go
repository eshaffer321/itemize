package sync

import (
	"context"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnmatchedLifecycle_GraceVsStaleAndResolution(t *testing.T) {
	store := storage.NewMockRepository()
	llm := &stubLLMChat{
		response: `{"categorizations":[{"item_name":"Organic Milk","category_id":"groc","category_name":"Groceries","confidence":0.95}]}`,
	}
	hm := &stubHandlerMonarch{}
	rc := &reconciliationTestClient{detailsByID: map[string]*monarch.TransactionDetails{}}
	orch := newReviewTestOrchestrator(store, llm, hm, rc)

	day1 := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	orch.now = func() time.Time { return day1 }

	orderDate := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC) // 2 days old on day1
	order := &mockSimpleOrder{
		id:           "ORD-TRACK-1",
		date:         orderDate,
		total:        42.50,
		subtotal:     40.00,
		tax:          2.50,
		providerName: "Target",
		items: []providers.OrderItem{
			&mockOrderItem{name: "Organic Milk", price: 40.00, quantity: 1},
		},
	}

	// 1. Dry-run does not mutate unmatched_orders, classifies 2d-old order as OutcomePending.
	processed, skipped, rep, err := orch.processOrderWithReport(
		context.Background(),
		order,
		nil,
		map[string]bool{},
		reviewTestCatList,
		reviewTestMonarchCats,
		Options{DryRun: true, Account: "default"},
	)
	require.NoError(t, err)
	assert.False(t, processed)
	assert.True(t, skipped)
	require.NotNil(t, rep)
	assert.Equal(t, OutcomePending, rep.Outcome)

	dryEntry, err := store.GetUnmatchedOrder("ORD-TRACK-1")
	require.NoError(t, err)
	assert.Nil(t, dryEntry, "dry-run must not write unmatched_orders")

	// 2. Live sync at 2 days old -> OutcomePending, stored in unmatched_orders (attempt 1).
	processed, skipped, rep, err = orch.processOrderWithReport(
		context.Background(),
		order,
		nil,
		map[string]bool{},
		reviewTestCatList,
		reviewTestMonarchCats,
		Options{DryRun: false, Account: "default"},
	)
	require.NoError(t, err)
	assert.False(t, processed)
	assert.True(t, skipped)
	assert.Equal(t, OutcomePending, rep.Outcome)

	entry, err := store.GetUnmatchedOrder("ORD-TRACK-1")
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.Equal(t, "target", entry.Provider)
	assert.Equal(t, "default", entry.Account)
	assert.Equal(t, storage.UnmatchedStateOpen, entry.State)
	assert.Equal(t, 1, entry.AttemptCount)
	assert.Contains(t, entry.ItemsSummary, "Organic Milk")
	assert.NotEmpty(t, entry.MatchDiagnosticsJSON)

	// 3. Advance clock to 8 days after orderDate (>5d grace window) -> OutcomeUnmatched, attempt 2.
	day8 := orderDate.AddDate(0, 0, 8)
	orch.now = func() time.Time { return day8 }

	var runRes Result
	processed, skipped, rep, err = orch.processOrderWithReport(
		context.Background(),
		order,
		nil,
		map[string]bool{},
		reviewTestCatList,
		reviewTestMonarchCats,
		Options{DryRun: false, Account: "default"},
	)
	require.NoError(t, err)
	assert.False(t, processed)
	assert.True(t, skipped)
	assert.Equal(t, OutcomeUnmatched, rep.Outcome)
	orch.recordOrderReport(&runRes, Options{}, *rep)
	assert.Equal(t, 1, runRes.UnmatchedCount)
	assert.Equal(t, 0, runRes.PendingCount)

	entry2, err := store.GetUnmatchedOrder("ORD-TRACK-1")
	require.NoError(t, err)
	require.NotNil(t, entry2)
	assert.Equal(t, 2, entry2.AttemptCount)

	// 4. Later sync (e.g. with wider -days) finds the posted Monarch transaction -> auto-resolves!
	txns := []*monarch.Transaction{
		{ID: "tx-target-42", Amount: -42.50, Date: toMonarchDate(orderDate.AddDate(0, 0, 2))},
	}
	processed, skipped, rep, err = orch.processOrderWithReport(
		context.Background(),
		order,
		txns,
		map[string]bool{},
		reviewTestCatList,
		reviewTestMonarchCats,
		Options{DryRun: false, Account: "default"},
	)
	require.NoError(t, err)
	assert.True(t, processed)
	assert.False(t, skipped)
	assert.Equal(t, OutcomeProcessed, rep.Outcome)

	resolved, err := store.GetUnmatchedOrder("ORD-TRACK-1")
	require.NoError(t, err)
	require.NotNil(t, resolved)
	assert.Equal(t, storage.UnmatchedStateResolved, resolved.State)
	assert.Equal(t, "tx-target-42", resolved.ResolvedTransactionID)
}

func TestUnmatchedLifecycle_DismissedAndGiftCardSkip(t *testing.T) {
	store := storage.NewMockRepository()
	llm := &stubLLMChat{}
	hm := &stubHandlerMonarch{}
	orch := newReviewTestOrchestrator(store, llm, hm, nil)

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	orch.now = func() time.Time { return now }
	staleDate := now.AddDate(0, 0, -10)

	order := &mockSimpleOrder{
		id: "ORD-UNLINKED-CARD", date: staleDate, total: 99.00, subtotal: 99.00, providerName: "Walmart",
		items: []providers.OrderItem{&mockOrderItem{name: "Toaster", price: 99.00, quantity: 1}},
	}

	// Record once, then user dismisses it.
	_, _, _, err := orch.processOrderWithReport(context.Background(), order, nil, map[string]bool{}, reviewTestCatList, reviewTestMonarchCats, Options{})
	require.NoError(t, err)
	ok, err := store.DismissUnmatchedOrder("ORD-UNLINKED-CARD", "paid on Apple Card", now)
	require.NoError(t, err)
	assert.True(t, ok)

	// Next normal sync skips quietly as dismissed without incrementing attempt count.
	processed, skipped, rep, err := orch.processOrderWithReport(context.Background(), order, nil, map[string]bool{}, reviewTestCatList, reviewTestMonarchCats, Options{})
	require.NoError(t, err)
	assert.False(t, processed)
	assert.True(t, skipped)
	assert.Equal(t, OutcomeSkipped, rep.Outcome)
	assert.Contains(t, rep.Reason, "dismissed")

	afterSkip, err := store.GetUnmatchedOrder("ORD-UNLINKED-CARD")
	require.NoError(t, err)
	assert.Equal(t, storage.UnmatchedStateDismissed, afterSkip.State)
	assert.Equal(t, 1, afterSkip.AttemptCount)

	// -force re-evaluates and re-opens the dismissed entry.
	_, _, repForce, err := orch.processOrderWithReport(context.Background(), order, nil, map[string]bool{}, reviewTestCatList, reviewTestMonarchCats, Options{Force: true})
	require.NoError(t, err)
	assert.Equal(t, OutcomeUnmatched, repForce.Outcome)
	afterForce, err := store.GetUnmatchedOrder("ORD-UNLINKED-CARD")
	require.NoError(t, err)
	assert.Equal(t, storage.UnmatchedStateOpen, afterForce.State)

	// Gift-card-only skip never enters unmatched_orders and never errors.
	gcOrder := &mockSimpleOrder{
		id: "ORD-GIFTCARD", date: staleDate, total: 25.00, providerName: "Amazon",
	}
	processed, skipped, gcRep, err := orch.handleResult(
		gcOrder,
		&handlers.ProcessResult{Skipped: true, SkipReason: "paid entirely with gift cards/points"},
		nil,
		reviewTestMonarchCats,
		Options{},
	)
	require.NoError(t, err)
	assert.False(t, processed)
	assert.True(t, skipped)
	assert.Equal(t, OutcomeSkipped, gcRep.Outcome)
	gcStored, err := store.GetUnmatchedOrder("ORD-GIFTCARD")
	require.NoError(t, err)
	assert.Nil(t, gcStored)
}

func TestUnmatchedHelpers_RetryCommandAndSkipClassification(t *testing.T) {
	assert.Equal(t, 7, RetryDaysForAge(2))
	assert.Equal(t, 22, RetryDaysForAge(20))
	assert.Equal(t, "itemize walmart -days 22", FormatRetryCommand("Walmart", "", 22))
	assert.Equal(t, "itemize amazon -account wife -days 14", FormatRetryCommand("amazon", "wife", 14))
	assert.Equal(t, "itemize target -account default -days 10", FormatRetryCommand("target", "default", 10))
	assert.Equal(t, "itemize costco -days 10", FormatRetryCommand("costco", "ignored", 10))

	assert.True(t, IsUnmatchedSkipReason("payment pending"))
	assert.True(t, IsUnmatchedSkipReason(handlers.SkipReasonAwaitingPosting))
	assert.True(t, IsUnmatchedSkipReason("no matching transaction found"))
	assert.True(t, IsUnmatchedSkipReason("no matching transaction found for ledger amount"))
	assert.True(t, IsUnmatchedSkipReason("could not find all transactions: expected 2, found 0"))
	assert.True(t, IsUnmatchedSkipReason("bank charges ($10.00) are less than expected ($20.00) - missing $10.00, likely a charge hasn't posted yet"))
	assert.False(t, IsUnmatchedSkipReason("bank charges ($30.00) exceed expected ($20.00) by $10.00 - possible duplicate or extra charge"))

	assert.Equal(t, 0, OrderAgeDays(time.Time{}, time.Now()))
	assert.False(t, IsOrderStale(time.Time{}, time.Now()))

	items := []providers.OrderItem{
		&mockOrderItem{name: "Very Long Grocery Product Name That Exceeds Thirty Two Runes", price: 10, quantity: 1},
		&mockOrderItem{name: "Eggs", price: 5, quantity: 1},
		&mockOrderItem{name: "Butter", price: 6, quantity: 1},
	}
	summary := SummarizeOrderItems(items)
	assert.Contains(t, summary, "…")
	assert.Contains(t, summary, "(+1 more)")
	assert.Empty(t, SummarizeOrderItems(nil))
}
