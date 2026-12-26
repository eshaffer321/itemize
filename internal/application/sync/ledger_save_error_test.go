package sync

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type replaceTxnsErrStore struct {
	*storage.MockRepository
	replaceErr error
}

func (s *replaceTxnsErrStore) ReplaceOrderTransactions(orderID string, txns []storage.OrderTransaction) error {
	if s.replaceErr != nil {
		return s.replaceErr
	}
	return s.MockRepository.ReplaceOrderTransactions(orderID, txns)
}

func (s *replaceTxnsErrStore) SaveRecordWithTransactions(record *storage.ProcessingRecord, txns []storage.OrderTransaction) error {
	if s.replaceErr != nil {
		return s.replaceErr
	}
	return s.MockRepository.SaveRecordWithTransactions(record, txns)
}

func TestLedgerSaveError_NormalOrderSaveRecordFailsAndRecovers(t *testing.T) {
	testenv.Isolate(t)
	f := newInterruptedSplit(t, "0.95", func(f *interruptedSplit) {
		require.NoError(t, f.store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:     interruptedOrderID,
			Provider:    "homedepot",
			OrderDate:   f.prov.orders[0].GetDate(),
			OrderTotal:  f.prov.orders[0].GetTotal(),
			FirstSeenAt: f.prov.orders[0].GetDate(),
			LastSeenAt:  f.prov.orders[0].GetDate(),
			State:       storage.UnmatchedStateOpen,
		}))
	})

	// Unmatched entry must NOT be resolved when SaveRecord failed on Run 1.
	unmatched, err := f.store.ListUnmatchedOrders(storage.UnmatchedFilter{})
	require.NoError(t, err)
	require.Len(t, unmatched, 1)
	assert.Equal(t, storage.UnmatchedStateOpen, unmatched[0].State)

	// Run 2 recovers cleanly without rewriting splits.
	res := f.run(t, Options{})
	assert.Equal(t, 1, res.ProcessedCount)
	assert.Equal(t, 0, res.ErrorCount)
	assert.NotContains(t, f.txSvc.calls, "update_splits:CREDIT")
	assert.NotNil(t, f.record(t))
}

type replaceTxnsErrRepo struct {
	storage.Repository
	replaceErr error
}

func (s *replaceTxnsErrRepo) ReplaceOrderTransactions(orderID string, txns []storage.OrderTransaction) error {
	if s.replaceErr != nil {
		return s.replaceErr
	}
	return s.Repository.ReplaceOrderTransactions(orderID, txns)
}

func (s *replaceTxnsErrRepo) SaveRecordWithTransactions(record *storage.ProcessingRecord, txns []storage.OrderTransaction) error {
	if s.replaceErr != nil {
		return s.replaceErr
	}
	return s.Repository.SaveRecordWithTransactions(record, txns)
}

func TestLedgerSaveError_RunRecoveryReplaceOrderTransactionsPreservesReport(t *testing.T) {
	testenv.Isolate(t)
	f := newInterruptedSplit(t, "0.95", nil)
	f.orch.storage = &replaceTxnsErrRepo{Repository: f.store, replaceErr: errors.New("replace failed")}

	res := f.run(t, Options{})
	assert.Equal(t, 0, res.ProcessedCount)
	assert.Equal(t, 1, res.ErrorCount)
	require.Len(t, res.OrderReports, 1)
	report := res.OrderReports[0]
	assert.Equal(t, OutcomeError, report.Outcome)
	assert.Equal(t, "CREDIT", report.TransactionID)
	assert.Equal(t, 165.00, report.TransactionAmount)
	assert.Equal(t, 1, report.MatchedTransactionCount)
	assert.Len(t, report.Splits, 2)
	assert.Contains(t, report.Reason, "replace failed")
}

func TestLedgerSaveError_SaveRecordFailurePreservesClaimAndReview(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORD-SAVE-FAIL", orderDate, 50.00)
	store := storage.NewMockRepository()
	store.SaveRecordErr = errors.New("disk full")
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:     order.GetID(),
		Provider:    "Amazon",
		OrderDate:   orderDate,
		OrderTotal:  50.00,
		FirstSeenAt: orderDate,
		LastSeenAt:  orderDate,
		State:       storage.UnmatchedStateOpen,
	}))

	claims := NewTransactionClaims()
	claims.claim(order.GetID(), "earlier-txn")
	orch := &Orchestrator{
		storage: store,
		claims:  claims,
		logger:  reconciliationTestLogger(),
	}

	tx := &monarch.Transaction{ID: "new-txn", Amount: -50.00}
	result := &handlers.ProcessResult{
		Processed:   true,
		Transaction: tx,
		Splits: []*monarch.TransactionSplit{
			{ID: "s1", CategoryID: "groc", Amount: -30.00},
			{ID: "s2", CategoryID: "home", Amount: -20.00},
		},
		Categorizations: []categorizer.ItemCategorization{
			{ItemName: "Milk", CategoryID: "groc", CategoryName: "Groceries", Source: categorizer.SourceLLM},
			{ItemName: "Soap", CategoryID: "home", CategoryName: "Home", Source: categorizer.SourceLLM},
		},
		Review: &handlers.ReviewOutcome{
			SaveOverrides: true,
			Overrides:     []handlers.ItemOverride{{ItemName: "Milk", CategoryID: "groc", CategoryName: "Groceries"}},
		},
	}

	processed, skipped, report, handleErr := orch.handleResult(order, result, nil, nil, Options{})
	require.Error(t, handleErr)
	assert.Contains(t, handleErr.Error(), "monarch updated")
	assert.Contains(t, handleErr.Error(), "disk full")
	assert.False(t, processed)
	assert.False(t, skipped)
	require.NotNil(t, report)
	assert.Equal(t, OutcomeError, report.Outcome)
	assert.Equal(t, "new-txn", report.TransactionID)
	assert.Equal(t, -50.00, report.TransactionAmount)
	assert.Len(t, report.Splits, 2)
	assert.True(t, claims.unsaved[order.GetID()])

	// Unmatched stays open because ledger save failed.
	unmatched, listErr := store.ListUnmatchedOrders(storage.UnmatchedFilter{})
	require.NoError(t, listErr)
	require.Len(t, unmatched, 1)
	assert.Equal(t, storage.UnmatchedStateOpen, unmatched[0].State)

	// User review overrides still persisted since Monarch update succeeded.
	cached, cacheErr := store.GetCachedCategory(categorizer.NormalizeItemName("Milk"))
	require.NoError(t, cacheErr)
	require.NotNil(t, cached)
	assert.Equal(t, "groc", cached.CategoryID)
}

func TestLedgerSaveError_ReplaceOrderTransactionsFails(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORD-TXN-SAVE-FAIL", orderDate, 25.00)
	base := storage.NewMockRepository()
	store := &replaceTxnsErrStore{MockRepository: base, replaceErr: errors.New("sqlite locked")}
	require.NoError(t, base.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:     order.GetID(),
		Provider:    "Amazon",
		OrderDate:   orderDate,
		OrderTotal:  25.00,
		FirstSeenAt: orderDate,
		LastSeenAt:  orderDate,
		State:       storage.UnmatchedStateOpen,
	}))

	claims := NewTransactionClaims()
	orch := &Orchestrator{
		storage: store,
		claims:  claims,
		logger:  reconciliationTestLogger(),
	}
	result := &handlers.ProcessResult{
		Processed:    true,
		Transaction:  &monarch.Transaction{ID: "txn-25", Amount: -25.00},
		CategoryID:   "groc",
		CategoryName: "Groceries",
	}

	processed, skipped, report, handleErr := orch.handleResult(order, result, nil, nil, Options{})
	require.Error(t, handleErr)
	assert.Contains(t, handleErr.Error(), "monarch updated")
	assert.Contains(t, handleErr.Error(), "sqlite locked")
	assert.False(t, processed)
	assert.False(t, skipped)
	require.NotNil(t, report)
	assert.Equal(t, OutcomeError, report.Outcome)
	assert.Equal(t, "txn-25", report.TransactionID)
	assert.True(t, claims.unsaved[order.GetID()])

	unmatched, listErr := base.ListUnmatchedOrders(storage.UnmatchedFilter{})
	require.NoError(t, listErr)
	require.Len(t, unmatched, 1)
	assert.Equal(t, storage.UnmatchedStateOpen, unmatched[0].State)
}

func TestLedgerSaveError_DryRunSaveRecordFails(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORD-DRY-SAVE-FAIL", orderDate, 25.00)
	store := storage.NewMockRepository()
	store.SaveRecordErr = errors.New("read-only database")

	orch := &Orchestrator{
		storage: store,
		claims:  NewTransactionClaims(),
		logger:  reconciliationTestLogger(),
	}
	result := &handlers.ProcessResult{
		Processed:   true,
		Transaction: &monarch.Transaction{ID: "txn-dry", Amount: -25.00},
	}

	processed, skipped, report, handleErr := orch.handleResult(order, result, nil, nil, Options{DryRun: true})
	require.Error(t, handleErr)
	assert.Contains(t, handleErr.Error(), "record dry-run result")
	assert.NotContains(t, handleErr.Error(), "monarch updated")
	assert.False(t, processed)
	assert.False(t, skipped)
	require.NotNil(t, report)
	assert.Equal(t, OutcomeError, report.Outcome)
}

func TestLedgerSaveError_FinishRecoveredSplitReplaceOrderTransactionsFails(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := &mockSimpleOrder{
		id:           "ORD-REC-TXN-FAIL",
		date:         orderDate,
		total:        -30.00,
		providerName: "homedepot",
	}
	base := storage.NewMockRepository()
	require.NoError(t, base.SaveTransactionSnapshot(&storage.TransactionSnapshot{
		OrderID:       order.GetID(),
		TransactionID: "PENDING",
		Role:          storage.SnapshotRoleMatched,
	}))
	require.NoError(t, base.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:     order.GetID(),
		Provider:    "homedepot",
		OrderDate:   orderDate,
		OrderTotal:  -30.00,
		FirstSeenAt: orderDate,
		LastSeenAt:  orderDate,
		State:       storage.UnmatchedStateOpen,
	}))
	store := &replaceTxnsErrStore{MockRepository: base, replaceErr: errors.New("replace failed")}
	orch := &Orchestrator{
		storage: store,
		claims:  NewTransactionClaims(),
		logger:  reconciliationTestLogger(),
	}
	split := &recoveredSplit{
		snapshotTxnID: "PENDING",
		transaction:   &monarch.Transaction{ID: "POSTED", Amount: 30.00},
	}
	record := &storage.ProcessingRecord{
		OrderID:       order.GetID(),
		Provider:      "homedepot",
		TransactionID: "POSTED",
		Status:        "success",
		SplitCount:    2,
	}

	err := orch.finishRecoveredSplit(context.Background(), order, split, record)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "monarch updated")
	assert.Contains(t, err.Error(), "replace failed")
	assert.NotContains(t, err.Error(), "save recovered order transactions")
	assert.True(t, orch.claims.unsaved[order.GetID()])

	// Record, snapshot retargeting, and unmatched resolution must not commit when
	// replacing order_transactions fails atomically.
	rec, recErr := base.GetRecord(order.GetID())
	require.NoError(t, recErr)
	assert.Nil(t, rec)
	snaps, snapErr := base.GetTransactionSnapshots(order.GetID())
	require.NoError(t, snapErr)
	require.Len(t, snaps, 1)
	assert.Equal(t, "PENDING", snaps[0].TransactionID)
	entry, unmatchedErr := base.GetUnmatchedOrder(order.GetID())
	require.NoError(t, unmatchedErr)
	require.NotNil(t, entry)
	assert.Equal(t, storage.UnmatchedStateOpen, entry.State)
}

func TestLedgerSaveError_MixedOrderHandlerAndSaveFailureJoinErrors(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORD-MIXED-SAVE", orderDate, 50.00)
	store := storage.NewMockRepository()
	store.SaveRecordErr = errors.New("disk full")
	orch := &Orchestrator{
		storage: store,
		claims:  NewTransactionClaims(),
		logger:  reconciliationTestLogger(),
	}
	handlerErr := errors.New("refund failed")
	result := &handlers.ProcessResult{
		Processed:   true,
		Transaction: &monarch.Transaction{ID: "txn-mixed", Amount: -50.00},
	}

	processed, skipped, report, err := orch.handleResult(order, result, handlerErr, nil, Options{})
	require.Error(t, err)
	assert.ErrorIs(t, err, handlerErr)
	assert.Contains(t, err.Error(), "monarch updated")
	assert.Contains(t, err.Error(), "disk full")
	assert.False(t, processed)
	assert.False(t, skipped)
	require.NotNil(t, report)
	assert.Equal(t, OutcomeError, report.Outcome)
	assert.NotContains(t, report.Reason, "\n")
	assert.Contains(t, report.Reason, "refund failed")
	assert.Contains(t, report.Reason, "disk full")
}

func TestLedgerSaveError_AmazonRefundGroupSaveFails(t *testing.T) {
	now := time.Date(2026, time.July, 17, 15, 30, 0, 0, time.UTC)
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	records := []amazonprovider.ReturnRecord{
		{
			OrderID: "112-1111111-2222222", RMAID: "RMA1", RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &issuedAt,
			Items: []amazonprovider.ReturnedItem{{ASIN: "B0CUP1", Name: "Cup 1", Price: 14.41}},
		},
		{
			OrderID: "112-1111111-2222222", RMAID: "RMA2", RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &issuedAt,
			Items: []amazonprovider.ReturnedItem{{ASIN: "B0CUP2", Name: "Cup 2", Price: 14.41}},
		},
	}
	transactions := []*monarch.Transaction{
		{ID: "credit-1", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Amazon"}},
		{ID: "credit-2", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Amazon"}},
	}
	claims := NewTransactionClaims()
	claims.claim("amazon-refund:RMA1", "earlier-1")
	claims.claim("amazon-refund:RMA2", "earlier-2")

	repo := storage.NewMockRepository()
	repo.SaveRecordErr = errors.New("disk full")
	spl := splitter.NewSplitter(&mockCategorizer{categoryID: "kid-needs", categoryName: "Kid Needs"})
	orch := &Orchestrator{
		amazonHandler: handlers.NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil, spl, &processOrderTestMonarch{}, slog.Default()),
		logger:        reconciliationTestLogger(),
		storage:       repo,
		claims:        claims,
	}
	result := &Result{}
	orch.processAmazonReturns(context.Background(), records, transactions, claims, []categorizer.Category{{ID: "kid-needs", Name: "Kid Needs"}}, nil, Options{LookbackDays: 14, Force: true}, now, result)

	assert.Equal(t, 0, result.RefundProcessedCount)
	assert.Equal(t, 1, result.ErrorCount)
	require.Len(t, result.Errors, 1)
	assert.Contains(t, result.Errors[0].Error(), "monarch updated")
	assert.Contains(t, result.Errors[0].Error(), "disk full")
	require.Len(t, result.OrderReports, 1)
	assert.Equal(t, OutcomeError, result.OrderReports[0].Outcome)
	assert.NotContains(t, result.OrderReports[0].Reason, "\n")
	assert.Equal(t, 2, result.OrderReports[0].GroupSize)
	assert.Len(t, result.OrderReports[0].Splits, 1)

	used := claims.usedFor()
	assert.True(t, used["earlier-1"])
	assert.True(t, used["earlier-2"])
	assert.True(t, used["credit-1"])
	assert.True(t, used["credit-2"])
}
