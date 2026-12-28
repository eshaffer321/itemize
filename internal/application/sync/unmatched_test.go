package sync

import (
	"context"
	"errors"
	"log/slog"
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
		&handlers.ProcessResult{Skipped: true, SkipReason: handlers.SkipReasonGiftCardOnly},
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

type errGetRecordRepo struct {
	*storage.MockRepository
	err error
}

func (r *errGetRecordRepo) GetRecord(string) (*storage.ProcessingRecord, error) {
	return nil, r.err
}

type errGetOrderTxnsRepo struct {
	*storage.MockRepository
	err error
}

func (r *errGetOrderTxnsRepo) GetOrderTransactions(string) ([]storage.OrderTransaction, error) {
	return nil, r.err
}

type errDismissUnmatchedRepo struct {
	*storage.MockRepository
	err error
}

func (r *errDismissUnmatchedRepo) DismissUnmatchedOrder(orderID, reason string, dismissedAt time.Time) (bool, error) {
	if r.err != nil {
		return false, r.err
	}
	return r.MockRepository.DismissUnmatchedOrder(orderID, reason, dismissedAt)
}

func TestUnmatchedLifecycle_PermanentSkipCleansPriorPending(t *testing.T) {
	const giftCardSkip = handlers.SkipReasonGiftCardOnly
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	orderDate := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	seedPending := func(t *testing.T, store *storage.MockRepository, orch *Orchestrator, order *mockSimpleOrder) {
		t.Helper()
		_, _, rep, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: handlers.SkipReasonNotCharged},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: false, Account: "wife"},
		)
		require.NoError(t, err)
		require.Equal(t, OutcomeUnmatched, rep.Outcome)
	}

	t.Run("dry-run leaves open unmatched and pending record untouched", func(t *testing.T) {
		store := storage.NewMockRepository()
		orch := newReviewTestOrchestrator(store, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		orch.now = func() time.Time { return now }
		order := &mockSimpleOrder{id: "ORD-GC-DRY", date: orderDate, total: 0, providerName: "Amazon"}
		seedPending(t, store, orch, order)

		processed, skipped, rep, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: giftCardSkip, FullNonBankCoverage: true},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: true, Account: "wife"},
		)
		require.NoError(t, err)
		assert.False(t, processed)
		assert.True(t, skipped)
		assert.Equal(t, OutcomeSkipped, rep.Outcome)

		unmatched, err := store.GetUnmatchedOrder(order.id)
		require.NoError(t, err)
		require.NotNil(t, unmatched)
		assert.Equal(t, storage.UnmatchedStateOpen, unmatched.State)
		assert.Empty(t, unmatched.DismissedReason)

		rec, err := store.GetRecord(order.id)
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "pending", rec.Status)
		assert.Equal(t, handlers.SkipReasonNotCharged, rec.ErrorMessage)
	})

	t.Run("leaves pending and unmatched open when full non-bank payment is unconfirmed", func(t *testing.T) {
		store := storage.NewMockRepository()
		orch := newReviewTestOrchestrator(store, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		orch.now = func() time.Time { return now }
		order := &mockSimpleOrder{id: "ORD-GC-MIXED", date: orderDate, total: 50, providerName: "Amazon"}
		seedPending(t, store, orch, order)

		processed, skipped, rep, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: giftCardSkip, FullNonBankCoverage: false},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: false, Account: "wife"},
		)
		require.NoError(t, err)
		assert.False(t, processed)
		assert.True(t, skipped)
		assert.Equal(t, OutcomeSkipped, rep.Outcome)

		unmatched, err := store.GetUnmatchedOrder(order.id)
		require.NoError(t, err)
		require.NotNil(t, unmatched)
		assert.Equal(t, storage.UnmatchedStateOpen, unmatched.State)

		rec, err := store.GetRecord(order.id)
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "pending", rec.Status)
		assert.Equal(t, handlers.SkipReasonNotCharged, rec.ErrorMessage)
	})

	t.Run("live permanent skip dismisses open unmatched and transitions pending record to skipped", func(t *testing.T) {
		store := storage.NewMockRepository()
		orch := newReviewTestOrchestrator(store, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		orch.now = func() time.Time { return now }
		order := &mockSimpleOrder{id: "ORD-GC-LIVE", date: orderDate, total: 0, providerName: "Amazon"}
		seedPending(t, store, orch, order)

		processed, skipped, rep, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: giftCardSkip, FullNonBankCoverage: true},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: false, Account: "wife"},
		)
		require.NoError(t, err)
		assert.False(t, processed)
		assert.True(t, skipped)
		assert.Equal(t, OutcomeSkipped, rep.Outcome)
		assert.Equal(t, giftCardSkip, rep.Reason)

		unmatched, err := store.GetUnmatchedOrder(order.id)
		require.NoError(t, err)
		require.NotNil(t, unmatched)
		assert.Equal(t, storage.UnmatchedStateDismissed, unmatched.State)
		assert.Equal(t, giftCardSkip, unmatched.DismissedReason)
		require.NotNil(t, unmatched.ResolvedAt)
		assert.True(t, unmatched.ResolvedAt.Equal(now))

		rec, err := store.GetRecord(order.id)
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "skipped", rec.Status)
		assert.Equal(t, giftCardSkip, rec.ErrorMessage)
		assert.False(t, rec.DryRun)

		// A later transient "not yet charged" result stays quietly dismissed
		// without reopening unmatched_orders or reverting processing_records to pending.
		processed, skipped, rep2, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: handlers.SkipReasonNotCharged},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: false, Account: "wife"},
		)
		require.NoError(t, err)
		assert.False(t, processed)
		assert.True(t, skipped)
		assert.Equal(t, OutcomeSkipped, rep2.Outcome)
		assert.Equal(t, "dismissed unmatched", rep2.Reason)

		unmatchedAfter, err := store.GetUnmatchedOrder(order.id)
		require.NoError(t, err)
		require.NotNil(t, unmatchedAfter)
		assert.Equal(t, storage.UnmatchedStateDismissed, unmatchedAfter.State)
		assert.Equal(t, 1, unmatchedAfter.AttemptCount)

		recAfter, err := store.GetRecord(order.id)
		require.NoError(t, err)
		require.NotNil(t, recAfter)
		assert.Equal(t, "skipped", recAfter.Status)
	})

	t.Run("does not create record or unmatched row for fresh gift-card order", func(t *testing.T) {
		store := storage.NewMockRepository()
		orch := newReviewTestOrchestrator(store, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		orch.now = func() time.Time { return now }
		order := &mockSimpleOrder{id: "ORD-GC-FRESH", date: orderDate, total: 0, providerName: "Amazon"}

		_, skipped, rep, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: giftCardSkip, FullNonBankCoverage: true},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: false, Account: "wife"},
		)
		require.NoError(t, err)
		assert.True(t, skipped)
		assert.Equal(t, OutcomeSkipped, rep.Outcome)

		unmatched, err := store.GetUnmatchedOrder(order.id)
		require.NoError(t, err)
		assert.Nil(t, unmatched)

		rec, err := store.GetRecord(order.id)
		require.NoError(t, err)
		assert.Nil(t, rec)
	})

	t.Run("does not overwrite non-pending, non-unmatched, dry-run, or unfinished-merge records", func(t *testing.T) {
		cases := []struct {
			name   string
			record *storage.ProcessingRecord
		}{
			{
				name:   "success",
				record: &storage.ProcessingRecord{OrderID: "ORD-GC-GUARD", Provider: "Amazon", Status: "success", ErrorMessage: ""},
			},
			{
				name:   "provisional",
				record: &storage.ProcessingRecord{OrderID: "ORD-GC-GUARD", Provider: "Amazon", Status: "provisional", ErrorMessage: ""},
			},
			{
				name:   "reverted",
				record: &storage.ProcessingRecord{OrderID: "ORD-GC-GUARD", Provider: "Amazon", Status: "reverted", ErrorMessage: "undone"},
			},
			{
				name:   "failed",
				record: &storage.ProcessingRecord{OrderID: "ORD-GC-GUARD", Provider: "Amazon", Status: "failed", ErrorMessage: handlers.SkipReasonNotCharged},
			},
			{
				name:   "dry-run pending",
				record: &storage.ProcessingRecord{OrderID: "ORD-GC-GUARD", Provider: "Amazon", Status: "pending", DryRun: true, ErrorMessage: handlers.SkipReasonNotCharged},
			},
			{
				name:   "pending non-unmatched reason",
				record: &storage.ProcessingRecord{OrderID: "ORD-GC-GUARD", Provider: "Amazon", Status: "pending", ErrorMessage: "awaiting manual review"},
			},
			{
				name: "pending with unfinished merge",
				record: func() *storage.ProcessingRecord {
					r := &storage.ProcessingRecord{OrderID: "ORD-GC-GUARD", Provider: "Amazon", Status: "pending", ErrorMessage: handlers.SkipReasonNotCharged}
					require.NoError(t, r.SetMultiDeliveryInfo(&storage.MultiDeliveryInfo{
						UnfinishedMerge:           true,
						ConsolidatedTransactionID: "tx-merged",
						UndeletedTransactionIDs:   []string{"tx-leftover"},
						MergedTotal:               50,
					}))
					return r
				}(),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				store := storage.NewMockRepository()
				require.NoError(t, store.SaveRecord(tc.record))
				orch := newReviewTestOrchestrator(store, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
				orch.now = func() time.Time { return now }
				order := &mockSimpleOrder{id: tc.record.OrderID, date: orderDate, total: 0, providerName: "Amazon"}

				processed, skipped, rep, err := orch.handleResult(
					order,
					&handlers.ProcessResult{Skipped: true, SkipReason: giftCardSkip, FullNonBankCoverage: true},
					nil,
					reviewTestMonarchCats,
					Options{DryRun: false, Account: "wife"},
				)
				require.NoError(t, err)
				assert.False(t, processed)
				assert.True(t, skipped)
				assert.Equal(t, OutcomeSkipped, rep.Outcome)

				got, err := store.GetRecord(tc.record.OrderID)
				require.NoError(t, err)
				require.NotNil(t, got)
				assert.Equal(t, tc.record.Status, got.Status)
				assert.Equal(t, tc.record.ErrorMessage, got.ErrorMessage)
				assert.Equal(t, tc.record.DryRun, got.DryRun)
			})
		}
	})

	t.Run("keeps unmatched open when failed record has unfinished merge", func(t *testing.T) {
		store := storage.NewMockRepository()
		orch := newReviewTestOrchestrator(store, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		orch.now = func() time.Time { return now }
		order := &mockSimpleOrder{id: "ORD-GC-FAILED-MERGE", date: orderDate, total: 50, providerName: "walmart"}
		seedPending(t, store, orch, order)

		failed := &storage.ProcessingRecord{OrderID: order.id, Provider: "walmart", Status: "failed", ErrorMessage: "partial merge"}
		require.NoError(t, failed.SetMultiDeliveryInfo(&storage.MultiDeliveryInfo{
			UnfinishedMerge:           true,
			ConsolidatedTransactionID: "tx-merged",
			UndeletedTransactionIDs:   []string{"tx-leftover"},
			MergedTotal:               50,
		}))
		require.NoError(t, store.SaveRecord(failed))

		_, skipped, rep, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: giftCardSkip, FullNonBankCoverage: true},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: false},
		)
		require.NoError(t, err)
		assert.True(t, skipped)
		assert.Equal(t, OutcomeSkipped, rep.Outcome)

		unmatched, err := store.GetUnmatchedOrder(order.id)
		require.NoError(t, err)
		require.NotNil(t, unmatched)
		assert.Equal(t, storage.UnmatchedStateOpen, unmatched.State)
	})

	t.Run("surfaces unreadable merge info without replacing record or dismissing unmatched", func(t *testing.T) {
		store := storage.NewMockRepository()
		orch := newReviewTestOrchestrator(store, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		orch.now = func() time.Time { return now }
		order := &mockSimpleOrder{id: "ORD-GC-BAD-MERGE", date: orderDate, total: 0, providerName: "Amazon"}
		seedPending(t, store, orch, order)

		bad := &storage.ProcessingRecord{
			OrderID:           order.id,
			Provider:          "Amazon",
			Status:            "pending",
			ErrorMessage:      handlers.SkipReasonNotCharged,
			MultiDeliveryData: "{not-json",
		}
		require.NoError(t, store.SaveRecord(bad))

		processed, skipped, rep, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: giftCardSkip, FullNonBankCoverage: true},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: false, Account: "wife"},
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decode processing record merge info")
		assert.False(t, processed)
		assert.False(t, skipped)
		assert.Equal(t, OutcomeError, rep.Outcome)

		got, getErr := store.GetRecord(order.id)
		require.NoError(t, getErr)
		assert.Equal(t, "pending", got.Status)
		assert.Equal(t, "{not-json", got.MultiDeliveryData)

		unmatched, getErr := store.GetUnmatchedOrder(order.id)
		require.NoError(t, getErr)
		assert.Equal(t, storage.UnmatchedStateOpen, unmatched.State)
	})

	t.Run("does not clobber already-resolved unmatched row", func(t *testing.T) {
		store := storage.NewMockRepository()
		orch := newReviewTestOrchestrator(store, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		orch.now = func() time.Time { return now }
		order := &mockSimpleOrder{id: "ORD-GC-RESOLVED", date: orderDate, total: 0, providerName: "Amazon"}
		seedPending(t, store, orch, order)
		require.NoError(t, store.ResolveUnmatchedOrder(order.id, "tx-prev", now.Add(-time.Hour)))

		_, skipped, rep, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: giftCardSkip, FullNonBankCoverage: true},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: false, Account: "wife"},
		)
		require.NoError(t, err)
		assert.True(t, skipped)
		assert.Equal(t, OutcomeSkipped, rep.Outcome)

		got, err := store.GetUnmatchedOrder(order.id)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, storage.UnmatchedStateResolved, got.State)
		assert.Equal(t, "tx-prev", got.ResolvedTransactionID)
	})

	t.Run("surfaces GetRecord errors without dismissing unmatched row", func(t *testing.T) {
		base := storage.NewMockRepository()
		seedOrch := newReviewTestOrchestrator(base, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		seedOrch.now = func() time.Time { return now }
		order := &mockSimpleOrder{id: "ORD-GC-ERR", date: orderDate, total: 0, providerName: "Amazon"}
		seedPending(t, base, seedOrch, order)

		wantErr := errors.New("sqlite read error")
		errStore := &errGetRecordRepo{MockRepository: base, err: wantErr}
		orch := newReviewTestOrchestrator(errStore, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		orch.now = func() time.Time { return now }

		processed, skipped, rep, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: giftCardSkip, FullNonBankCoverage: true},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: false, Account: "wife"},
		)
		require.ErrorIs(t, err, wantErr)
		assert.False(t, processed)
		assert.False(t, skipped)
		assert.Equal(t, OutcomeError, rep.Outcome)

		unmatched, getErr := base.GetUnmatchedOrder(order.id)
		require.NoError(t, getErr)
		require.NotNil(t, unmatched)
		assert.Equal(t, storage.UnmatchedStateOpen, unmatched.State)
	})

	t.Run("preserves pending and unmatched state when active refund transaction exists", func(t *testing.T) {
		store := storage.NewMockRepository()
		orch := newReviewTestOrchestrator(store, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		orch.now = func() time.Time { return now }
		order := &mockSimpleOrder{id: "ORD-GC-REFUND", date: orderDate, total: 50, providerName: "walmart"}
		seedPending(t, store, orch, order)
		require.NoError(t, store.ReplaceOrderTransactions(order.id, []storage.OrderTransaction{
			{
				OrderID:       order.id,
				TransactionID: "tx-refund-1",
				Role:          storage.OrderTransactionRoleRefund,
				Amount:        25.00,
			},
		}))

		processed, skipped, rep, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: giftCardSkip, FullNonBankCoverage: true},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: false, Account: ""},
		)
		require.NoError(t, err)
		assert.False(t, processed)
		assert.True(t, skipped)
		assert.Equal(t, OutcomeSkipped, rep.Outcome)

		rec, err := store.GetRecord(order.id)
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "pending", rec.Status)

		unmatched, err := store.GetUnmatchedOrder(order.id)
		require.NoError(t, err)
		require.NotNil(t, unmatched)
		assert.Equal(t, storage.UnmatchedStateOpen, unmatched.State)

		claims, err := store.TransactionClaims()
		require.NoError(t, err)
		var foundRefund bool
		for _, c := range claims {
			if c.OrderID == order.id && c.TransactionID == "tx-refund-1" && c.Role == storage.OrderTransactionRoleRefund {
				foundRefund = true
			}
		}
		assert.True(t, foundRefund, "refund claim must stay protected")
	})

	t.Run("cleans up when all prior transaction rows are superseded", func(t *testing.T) {
		store := storage.NewMockRepository()
		orch := newReviewTestOrchestrator(store, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		orch.now = func() time.Time { return now }
		order := &mockSimpleOrder{id: "ORD-GC-SUPERSEDED", date: orderDate, total: 50, providerName: "walmart"}
		seedPending(t, store, orch, order)
		require.NoError(t, store.ReplaceOrderTransactions(order.id, []storage.OrderTransaction{
			{
				OrderID:       order.id,
				TransactionID: "tx-refund-old",
				Role:          storage.OrderTransactionRoleRefund,
				Amount:        25.00,
				SupersededAt:  "2026-12-10T00:00:00Z",
			},
		}))

		processed, skipped, rep, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: giftCardSkip, FullNonBankCoverage: true},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: false, Account: ""},
		)
		require.NoError(t, err)
		assert.False(t, processed)
		assert.True(t, skipped)
		assert.Equal(t, OutcomeSkipped, rep.Outcome)

		rec, err := store.GetRecord(order.id)
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "skipped", rec.Status)
		assert.Equal(t, giftCardSkip, rec.ErrorMessage)

		unmatched, err := store.GetUnmatchedOrder(order.id)
		require.NoError(t, err)
		require.NotNil(t, unmatched)
		assert.Equal(t, storage.UnmatchedStateDismissed, unmatched.State)
		assert.Equal(t, giftCardSkip, unmatched.DismissedReason)
	})

	t.Run("surfaces GetOrderTransactions errors without mutating state", func(t *testing.T) {
		base := storage.NewMockRepository()
		seedOrch := newReviewTestOrchestrator(base, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		seedOrch.now = func() time.Time { return now }
		order := &mockSimpleOrder{id: "ORD-GC-TXERR", date: orderDate, total: 0, providerName: "Amazon"}
		seedPending(t, base, seedOrch, order)

		wantErr := errors.New("order txns read error")
		orch := newReviewTestOrchestrator(&errGetOrderTxnsRepo{MockRepository: base, err: wantErr}, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		orch.now = func() time.Time { return now }

		processed, skipped, rep, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: giftCardSkip, FullNonBankCoverage: true},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: false, Account: "wife"},
		)
		require.ErrorIs(t, err, wantErr)
		assert.False(t, processed)
		assert.False(t, skipped)
		assert.Equal(t, OutcomeError, rep.Outcome)

		rec, getErr := base.GetRecord(order.id)
		require.NoError(t, getErr)
		assert.Equal(t, "pending", rec.Status)

		unmatched, getErr := base.GetUnmatchedOrder(order.id)
		require.NoError(t, getErr)
		assert.Equal(t, storage.UnmatchedStateOpen, unmatched.State)
	})

	t.Run("surfaces SaveRecord errors without dismissing unmatched row", func(t *testing.T) {
		store := storage.NewMockRepository()
		orch := newReviewTestOrchestrator(store, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		orch.now = func() time.Time { return now }
		order := &mockSimpleOrder{id: "ORD-GC-SAVEERR", date: orderDate, total: 0, providerName: "Amazon"}
		seedPending(t, store, orch, order)

		wantErr := errors.New("sqlite write error")
		store.SaveRecordErr = wantErr
		processed, skipped, rep, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: giftCardSkip, FullNonBankCoverage: true},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: false, Account: "wife"},
		)
		require.ErrorIs(t, err, wantErr)
		assert.False(t, processed)
		assert.False(t, skipped)
		assert.Equal(t, OutcomeError, rep.Outcome)

		rec, getErr := store.GetRecord(order.id)
		require.NoError(t, getErr)
		assert.Equal(t, "pending", rec.Status)

		unmatched, getErr := store.GetUnmatchedOrder(order.id)
		require.NoError(t, getErr)
		assert.Equal(t, storage.UnmatchedStateOpen, unmatched.State)
	})

	t.Run("surfaces DismissUnmatchedOrder errors and retries cleanly on next sync", func(t *testing.T) {
		base := storage.NewMockRepository()
		seedOrch := newReviewTestOrchestrator(base, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		seedOrch.now = func() time.Time { return now }
		order := &mockSimpleOrder{id: "ORD-GC-DISMISSERR", date: orderDate, total: 0, providerName: "Amazon"}
		seedPending(t, base, seedOrch, order)

		wantErr := errors.New("dismiss write error")
		dismissRepo := &errDismissUnmatchedRepo{MockRepository: base, err: wantErr}
		orch := newReviewTestOrchestrator(dismissRepo, &stubLLMChat{}, &stubHandlerMonarch{}, nil)
		orch.now = func() time.Time { return now }

		processed, skipped, rep, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: giftCardSkip, FullNonBankCoverage: true},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: false, Account: "wife"},
		)
		require.ErrorIs(t, err, wantErr)
		assert.False(t, processed)
		assert.False(t, skipped)
		assert.Equal(t, OutcomeError, rep.Outcome)

		rec, getErr := base.GetRecord(order.id)
		require.NoError(t, getErr)
		assert.Equal(t, "skipped", rec.Status)

		unmatched, getErr := base.GetUnmatchedOrder(order.id)
		require.NoError(t, getErr)
		assert.Equal(t, storage.UnmatchedStateOpen, unmatched.State)

		// Next sync retries dismissal without needing to rewrite processing_records.
		dismissRepo.err = nil
		base.SaveRecordCalled = false
		processed, skipped, rep2, err := orch.handleResult(
			order,
			&handlers.ProcessResult{Skipped: true, SkipReason: giftCardSkip, FullNonBankCoverage: true},
			nil,
			reviewTestMonarchCats,
			Options{DryRun: false, Account: "wife"},
		)
		require.NoError(t, err)
		assert.False(t, processed)
		assert.True(t, skipped)
		assert.Equal(t, OutcomeSkipped, rep2.Outcome)
		assert.False(t, base.SaveRecordCalled)

		unmatchedAfter, getErr := base.GetUnmatchedOrder(order.id)
		require.NoError(t, getErr)
		assert.Equal(t, storage.UnmatchedStateDismissed, unmatchedAfter.State)
		assert.Equal(t, giftCardSkip, unmatchedAfter.DismissedReason)
	})
}

func TestUnmatchedHelpers_RetryCommandAndSkipClassification(t *testing.T) {
	assert.Equal(t, 7, RetryDaysForAge(2))
	assert.Equal(t, 22, RetryDaysForAge(20))
	assert.Equal(t, "itemize walmart -days 22", FormatRetryCommand("Walmart", "ignored", 22))
	assert.Equal(t, "itemize amazon -account wife -days 14", FormatRetryCommand("amazon", "wife", 14))
	assert.Equal(t, "itemize target -account default -days 10", FormatRetryCommand("target", "default", 10))
	assert.Equal(t, "itemize costco -account partner -days 10", FormatRetryCommand("costco", "partner", 10))
	assert.Equal(t, "itemize costco -days 10", FormatRetryCommand("costco", "", 10))

	assert.True(t, IsUnmatchedSkipReason(handlers.SkipReasonNotCharged))
	assert.True(t, IsUnmatchedSkipReason("payment pending"))
	assert.True(t, IsUnmatchedSkipReason(handlers.SkipReasonAwaitingPosting))
	assert.True(t, IsUnmatchedSkipReason(handlers.SkipReasonRefundNotPosted))
	assert.True(t, IsUnmatchedSkipReason("waiting for pending charges to post"))
	assert.True(t, IsUnmatchedSkipReason(handlers.FormatPartialChargesSkipReason(1, 2)))
	assert.True(t, IsUnmatchedSkipReason("no matching transaction found"))
	assert.True(t, IsUnmatchedSkipReason("no matching transaction found for ledger amount"))
	assert.True(t, IsUnmatchedSkipReason("could not find all transactions: expected 2, found 0"))
	assert.True(t, IsUnmatchedSkipReason("only $10.00 of $20.00 billed; $10.00 remaining"))
	assert.True(t, IsUnmatchedSkipReason("bank charges ($10.00) are less than expected ($20.00) - missing $10.00, likely a charge hasn't posted yet"))
	assert.False(t, IsUnmatchedSkipReason("billed $30.00 exceeds expected $20.00 by $10.00"))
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

type capturingLogHandler struct {
	records []slog.Record
}

func (h *capturingLogHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *capturingLogHandler) Handle(_ context.Context, r slog.Record) error {
	h.records = append(h.records, r.Clone())
	return nil
}
func (h *capturingLogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *capturingLogHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *capturingLogHandler) countAt(level slog.Level) int {
	n := 0
	for _, r := range h.records {
		if r.Level == level {
			n++
		}
	}
	return n
}

func (h *capturingLogHandler) countAtOrAbove(level slog.Level) int {
	n := 0
	for _, r := range h.records {
		if r.Level >= level {
			n++
		}
	}
	return n
}

func TestUnmatchedSync_NoWarnLogsForExpectedUnmatchedOrders(t *testing.T) {
	store := storage.NewMockRepository()
	hm := &stubHandlerMonarch{}
	orch := newReviewTestOrchestrator(store, &stubLLMChat{}, hm, nil)

	logs := &capturingLogHandler{}
	logger := slog.New(logs)
	orch.logger = logger
	orch.simpleHandler = handlers.NewSimpleHandler(orch.matcher, orch.splitter, hm, logger)

	orderDate := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	order := &mockSimpleOrder{
		id:           "ORD-NO-WARN",
		date:         orderDate,
		total:        55.00,
		subtotal:     55.00,
		providerName: "Costco",
	}

	// Fresh (2d old) unmatched order must not emit WARN logs, while keeping INFO diagnostics.
	orch.now = func() time.Time { return orderDate.AddDate(0, 0, 2) }
	_, _, rep, err := orch.processOrderWithReport(context.Background(), order, nil, map[string]bool{}, reviewTestCatList, reviewTestMonarchCats, Options{Account: "default"})
	require.NoError(t, err)
	assert.Equal(t, OutcomePending, rep.Outcome)
	assert.Equal(t, 0, logs.countAtOrAbove(slog.LevelWarn), "fresh unmatched order should not emit WARN logs")
	assert.GreaterOrEqual(t, logs.countAt(slog.LevelInfo), 1, "fresh unmatched order should still emit INFO diagnostics")

	// Stale (8d old) unmatched order must not emit WARN logs either (CLI renders inline + stale summary).
	logs.records = nil
	orch.now = func() time.Time { return orderDate.AddDate(0, 0, 8) }
	_, _, rep, err = orch.processOrderWithReport(context.Background(), order, nil, map[string]bool{}, reviewTestCatList, reviewTestMonarchCats, Options{Account: "default"})
	require.NoError(t, err)
	assert.Equal(t, OutcomeUnmatched, rep.Outcome)
	assert.Equal(t, 0, logs.countAtOrAbove(slog.LevelWarn), "stale unmatched order should log at INFO, not WARN")
	assert.GreaterOrEqual(t, logs.countAt(slog.LevelInfo), 1, "stale unmatched order should still emit INFO diagnostics")

	// Unexpected non-unmatched skip (becomes OutcomeError) must still emit WARN.
	logs.records = nil
	_, _, errRep, skipErr := orch.handleResult(
		order,
		&handlers.ProcessResult{Skipped: true, SkipReason: "billed $80.00 exceeds expected $55.00 by $25.00"},
		nil,
		reviewTestMonarchCats,
		Options{Account: "default"},
	)
	require.Error(t, skipErr)
	assert.Equal(t, OutcomeError, errRep.Outcome)
	assert.GreaterOrEqual(t, logs.countAtOrAbove(slog.LevelWarn), 1, "unexpected skip errors must still log WARN")
}

type errUnmatchedListRepo struct {
	*storage.MockRepository
	err error
}

func (r *errUnmatchedListRepo) ListUnmatchedOrders(_ storage.UnmatchedFilter) ([]storage.UnmatchedOrder, error) {
	return nil, r.err
}

func TestSummarizeOpenUnmatched(t *testing.T) {
	store := storage.NewMockRepository()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:   "W-PENDING",
		Provider:  "walmart",
		OrderDate: now.AddDate(0, 0, -2),
	}))
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:   "W-STALE-8",
		Provider:  "walmart",
		OrderDate: now.AddDate(0, 0, -8),
	}))
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:   "C-STALE-14",
		Provider:  "costco",
		OrderDate: now.AddDate(0, 0, -14),
	}))
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:   "W-DISMISSED",
		Provider:  "walmart",
		OrderDate: now.AddDate(0, 0, -30),
	}))
	_, err := store.DismissUnmatchedOrder("W-DISMISSED", "gift card", now)
	require.NoError(t, err)
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:   "C-RESOLVED",
		Provider:  "costco",
		OrderDate: now.AddDate(0, 0, -25),
	}))
	require.NoError(t, store.ResolveUnmatchedOrder("C-RESOLVED", "txn-1", now))

	t.Run("aggregates all open orders and excludes dismissed/resolved", func(t *testing.T) {
		sum, err := SummarizeOpenUnmatched(store, "", now)
		require.NoError(t, err)
		assert.Equal(t, OpenUnmatchedSummary{
			Open:            3,
			Pending:         1,
			Stale:           2,
			OldestStaleDays: 14,
		}, sum)
	})

	t.Run("filters by provider", func(t *testing.T) {
		sum, err := SummarizeOpenUnmatched(store, "walmart", now)
		require.NoError(t, err)
		assert.Equal(t, OpenUnmatchedSummary{
			Open:            2,
			Pending:         1,
			Stale:           1,
			OldestStaleDays: 8,
		}, sum)
	})

	t.Run("zero now defaults to current UTC time", func(t *testing.T) {
		zeroStore := storage.NewMockRepository()
		require.NoError(t, zeroStore.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:   "OLD-ORDER",
			Provider:  "target",
			OrderDate: time.Now().UTC().AddDate(0, 0, -12),
		}))
		sum, err := SummarizeOpenUnmatched(zeroStore, "", time.Time{})
		require.NoError(t, err)
		assert.Equal(t, 1, sum.Open)
		assert.Equal(t, 1, sum.Stale)
		assert.GreaterOrEqual(t, sum.OldestStaleDays, 11)
	})

	t.Run("SummarizeUnmatchedEntries counts all states and oldest stale age", func(t *testing.T) {
		all, err := store.ListUnmatchedOrders(storage.UnmatchedFilter{State: "all"})
		require.NoError(t, err)
		got := SummarizeUnmatchedEntries(all, now)
		assert.Equal(t, UnmatchedCounts{
			Total:           5,
			Open:            3,
			Pending:         1,
			Stale:           2,
			Dismissed:       1,
			Resolved:        1,
			OldestStaleDays: 14,
		}, got)
	})

	t.Run("propagates repository errors", func(t *testing.T) {
		wantErr := errors.New("sqlite busy")
		_, err := SummarizeOpenUnmatched(&errUnmatchedListRepo{
			MockRepository: storage.NewMockRepository(),
			err:            wantErr,
		}, "", now)
		require.ErrorIs(t, err, wantErr)
	})
}
