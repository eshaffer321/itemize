package sync

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecordSuccessWithResult_RollsBackRecordWhenOrderTransactionsFail(t *testing.T) {
	testenv.Isolate(t)

	dbPath := filepath.Join(t.TempDir(), "atomic.db")
	store, err := storage.NewStorage(dbPath)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	const (
		orderID = "ORD-ATOMIC-1"
		txnID   = "TX-ATOMIC-1"
	)
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder(orderID, orderDate, 42.00)

	// Seed an open unmatched entry so we can verify nothing drifted.
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:     orderID,
		Provider:    "amazon",
		OrderDate:   orderDate,
		OrderTotal:  42.00,
		FirstSeenAt: orderDate,
		LastSeenAt:  orderDate,
		State:       storage.UnmatchedStateOpen,
	}))

	// Fail any insert into order_transactions inside SQLite itself.
	_, err = store.DB().Exec(`
		CREATE TRIGGER fail_order_txns_insert
		BEFORE INSERT ON order_transactions
		BEGIN
			SELECT RAISE(ABORT, 'injected order_transactions failure');
		END;
	`)
	require.NoError(t, err)

	orch := &Orchestrator{
		storage: store,
		claims:  NewTransactionClaims(),
		logger:  reconciliationTestLogger(),
	}
	tx := &monarch.Transaction{ID: txnID, Amount: -42.00}
	result := &handlers.ProcessResult{
		Processed:    true,
		Transaction:  tx,
		CategoryID:   "cat-home",
		CategoryName: "Home",
	}

	err = orch.persistCommittedResult(order, result, Options{}, orderDate)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "injected order_transactions failure")
	assert.True(t, orch.claims.unsaved[orderID])

	// processing_records, processing_attempts, order_transactions,
	// TransactionClaims, and unmatched_orders must all remain clean so the next
	// sync retries cleanly.
	rec, err := store.GetRecord(orderID)
	require.NoError(t, err)
	assert.Nil(t, rec, "processing_records must be rolled back when order_transactions fails")

	attempts, err := store.GetAttemptsByOrderID(orderID)
	require.NoError(t, err)
	assert.Empty(t, attempts, "processing_attempts must be rolled back when order_transactions fails")

	claims, err := store.TransactionClaims()
	require.NoError(t, err)
	assert.Empty(t, claims, "TransactionClaims must stay empty after rollback")

	entry, err := store.GetUnmatchedOrder(orderID)
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.Equal(t, storage.UnmatchedStateOpen, entry.State, "unmatched order must remain open after rollback")

	// Once the DB fault clears, retrying succeeds atomically.
	_, err = store.DB().Exec(`DROP TRIGGER fail_order_txns_insert`)
	require.NoError(t, err)

	require.NoError(t, orch.persistCommittedResult(order, result, Options{}, orderDate))
	assert.False(t, orch.claims.unsaved[orderID])

	rec, err = store.GetRecord(orderID)
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, "success", rec.Status)
	assert.Equal(t, txnID, rec.TransactionID)

	txns, err := store.GetOrderTransactions(orderID)
	require.NoError(t, err)
	require.Len(t, txns, 1)
	assert.Equal(t, txnID, txns[0].TransactionID)

	entry, err = store.GetUnmatchedOrder(orderID)
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.Equal(t, storage.UnmatchedStateResolved, entry.State, "unmatched order must resolve after retry succeeds")
}

func TestFinishRecoveredSplit_RollsBackRecordWhenOrderTransactionsFail(t *testing.T) {
	testenv.Isolate(t)

	dbPath := filepath.Join(t.TempDir(), "atomic-recovery.db")
	store, err := storage.NewStorage(dbPath)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	const orderID = "ORD-REC-ATOMIC-1"
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := &mockSimpleOrder{
		id:           orderID,
		date:         orderDate,
		total:        -30.00,
		providerName: "homedepot",
	}

	require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
		OrderID:       orderID,
		TransactionID: "PENDING",
		Role:          storage.SnapshotRoleMatched,
	}))
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:     orderID,
		Provider:    "homedepot",
		OrderDate:   orderDate,
		OrderTotal:  -30.00,
		FirstSeenAt: orderDate,
		LastSeenAt:  orderDate,
		State:       storage.UnmatchedStateOpen,
	}))

	_, err = store.DB().Exec(`
		CREATE TRIGGER fail_order_txns_insert
		BEFORE INSERT ON order_transactions
		BEGIN
			SELECT RAISE(ABORT, 'injected order_transactions failure');
		END;
	`)
	require.NoError(t, err)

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
		OrderID:       orderID,
		Provider:      "homedepot",
		TransactionID: "POSTED",
		OrderDate:     orderDate,
		ProcessedAt:   orderDate,
		Status:        "success",
		SplitCount:    2,
	}

	err = orch.finishRecoveredSplit(context.Background(), order, split, record)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "injected order_transactions failure")
	assert.True(t, orch.claims.unsaved[orderID])

	rec, err := store.GetRecord(orderID)
	require.NoError(t, err)
	assert.Nil(t, rec, "recovered processing_records must be rolled back when order_transactions fails")

	claims, err := store.TransactionClaims()
	require.NoError(t, err)
	assert.Empty(t, claims)

	snaps, err := store.GetTransactionSnapshots(orderID)
	require.NoError(t, err)
	require.Len(t, snaps, 1)
	assert.Equal(t, "PENDING", snaps[0].TransactionID, "snapshot must not retarget when commit rolled back")

	entry, err := store.GetUnmatchedOrder(orderID)
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.Equal(t, storage.UnmatchedStateOpen, entry.State, "unmatched order must remain open when commit rolled back")

	// After the DB fault clears, recovery succeeds atomically.
	_, err = store.DB().Exec(`DROP TRIGGER fail_order_txns_insert`)
	require.NoError(t, err)

	require.NoError(t, orch.finishRecoveredSplit(context.Background(), order, split, record))
	assert.False(t, orch.claims.unsaved[orderID])

	rec, err = store.GetRecord(orderID)
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, "success", rec.Status)
	assert.Equal(t, "POSTED", rec.TransactionID)

	snaps, err = store.GetTransactionSnapshots(orderID)
	require.NoError(t, err)
	require.Len(t, snaps, 1)
	assert.Equal(t, "POSTED", snaps[0].TransactionID)

	entry, err = store.GetUnmatchedOrder(orderID)
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.Equal(t, storage.UnmatchedStateResolved, entry.State)
}
