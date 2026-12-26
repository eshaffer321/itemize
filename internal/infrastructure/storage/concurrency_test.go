package storage

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

func TestNewStorage_EnablesWALAndImmediateTransactions(t *testing.T) {
	testenv.Isolate(t)

	dbPath := filepath.Join(t.TempDir(), "wal.db")
	store, err := NewStorage(dbPath)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	c1, err := store.db.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = c1.Close() }()

	c2, err := store.db.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = c2.Close() }()

	for i, c := range []*sql.Conn{c1, c2} {
		var journalMode string
		require.NoError(t, c.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode), "conn %d", i)
		assert.Equal(t, "wal", journalMode, "conn %d", i)
	}

	// Prove write transactions begin with IMMEDIATE rather than DEFERRED:
	// with no SQL executed inside tx yet, a second connection with
	// busy_timeout=0 must immediately see SQLITE_BUSY on BEGIN IMMEDIATE.
	tx, err := store.db.Begin()
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	probeDB, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(0)")
	require.NoError(t, err)
	defer func() { _ = probeDB.Close() }()

	_, err = probeDB.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.Error(t, err, "expected BEGIN IMMEDIATE on probe connection to fail while store.db.Begin() holds the write lock")
	assert.Contains(t, err.Error(), "SQLITE_BUSY")

	// In-memory databases still open cleanly even though SQLite ignores WAL on :memory:.
	memStore, err := NewStorage(":memory:")
	require.NoError(t, err)
	defer func() { _ = memStore.Close() }()

	var memJournal string
	require.NoError(t, memStore.db.QueryRow("PRAGMA journal_mode").Scan(&memJournal))
	assert.Equal(t, "memory", memJournal)
}

func TestStorage_ConcurrentReadThenWriteNoSQLiteBusy(t *testing.T) {
	testenv.Isolate(t)

	dbPath := filepath.Join(t.TempDir(), "concurrent.db")
	store, err := NewStorage(dbPath)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	// Verify pooled connections can truly run concurrently.
	store.db.SetMaxOpenConns(16)
	store.db.SetMaxIdleConns(16)

	const (
		workers    = 8
		iterations = 20
	)
	now := time.Now().UTC().Truncate(time.Second)

	runID, err := store.StartSyncRun("walmart", 14, false)
	require.NoError(t, err)

	start := make(chan struct{})
	errCh := make(chan error, workers*iterations*10)
	var wg sync.WaitGroup

	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start

			for i := range iterations {
				orderID := fmt.Sprintf("ORD-W%d-I%d", worker, i)
				pendingTxn := fmt.Sprintf("TX-PENDING-W%d-I%d", worker, i)
				postedTxn := fmt.Sprintf("TX-POSTED-W%d-I%d", worker, i)

				if err := store.SaveRecord(&ProcessingRecord{
					RunID:         runID,
					OrderID:       orderID,
					Provider:      "walmart",
					TransactionID: pendingTxn,
					OrderDate:     now,
					ProcessedAt:   now,
					OrderTotal:    25.50,
					Status:        "provisional",
				}); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d SaveRecord: %w", worker, i, err)
				}

				if err := store.SaveLedger(&OrderLedger{
					OrderID:      "SHARED-LEDGER-ORDER",
					SyncRunID:    runID,
					Provider:     "walmart",
					LedgerState:  "finalized",
					LedgerJSON:   "{}",
					TotalCharged: 25.50,
					ChargeCount:  1,
					Charges: []LedgerCharge{
						{ChargeSequence: 1, ChargeAmount: 25.50, ChargeType: "payment"},
					},
				}); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d SaveLedger: %w", worker, i, err)
				}

				if err := store.SaveTransactionSnapshot(&TransactionSnapshot{
					RunID:              runID,
					OrderID:            orderID,
					TransactionID:      pendingTxn,
					Role:               SnapshotRoleMatched,
					OriginalAmount:     -25.50,
					OriginalCategoryID: "cat-orig",
				}); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d SaveTransactionSnapshot: %w", worker, i, err)
				}

				if err := store.RetargetTransactionSnapshot(orderID, pendingTxn, postedTxn, true); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d RetargetTransactionSnapshot: %w", worker, i, err)
				}

				if err := store.MarkOrderReverted(orderID, "stress undo"); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d MarkOrderReverted: %w", worker, i, err)
				}

				if _, err := store.UpsertCachedCategoryPreserving(&CategoryCacheEntry{
					CacheKey:     fmt.Sprintf("item-%d", i%4),
					ItemName:     fmt.Sprintf("Item %d", i%4),
					CategoryID:   "cat-groc",
					CategoryName: "Groceries",
					Source:       CacheSourceLLM,
				}); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d UpsertCachedCategoryPreserving: %w", worker, i, err)
				}

				if _, err := store.ListOrders(OrderFilters{Limit: 20, OrderDesc: true}); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d ListOrders: %w", worker, i, err)
				}

				if _, err := store.GetStats(0); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d GetStats: %w", worker, i, err)
				}
			}
		}(w)
	}

	close(start)
	wg.Wait()
	close(errCh)

	var errs []error
	for err := range errCh {
		errs = append(errs, err)
	}
	require.Empty(t, errs, "expected zero concurrency errors, got %d (first: %v)", len(errs), firstError(errs))

	// Verify ledger versions incremented cleanly without duplicates or lost writes.
	history, err := store.GetLedgerHistory("SHARED-LEDGER-ORDER")
	require.NoError(t, err)
	require.Len(t, history, workers*iterations)
	for i, ledger := range history {
		assert.Equal(t, workers*iterations-i, ledger.LedgerVersion, "ledger index %d", i)
	}
}

func firstError(errs []error) error {
	if len(errs) == 0 {
		return nil
	}
	return errs[0]
}
