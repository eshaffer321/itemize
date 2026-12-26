package storage

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// claimedBy returns "transaction" or "transaction/role" for each claim of an order.
func claimedBy(t *testing.T, repo Repository, orderID string) []string {
	t.Helper()
	claims, err := repo.TransactionClaims()
	require.NoError(t, err)
	var got []string
	for _, c := range claims {
		if c.OrderID != orderID {
			continue
		}
		id := c.TransactionID
		if c.Role != "" {
			id += "/" + c.Role
		}
		got = append(got, id)
	}
	return got
}

func TestTransactionClaims(t *testing.T) {
	sqlite, err := NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
	require.NoError(t, err)
	defer func() { _ = sqlite.Close() }()

	for name, repo := range map[string]Repository{"sqlite": sqlite, "mock": NewMockRepository()} {
		t.Run(name, func(t *testing.T) {
			realRun, err := repo.StartSyncRun("Amazon", 30, false)
			require.NoError(t, err)
			dryRun, err := repo.StartSyncRun("Amazon", 30, true)
			require.NoError(t, err)
			save := func(orderID, status, txnID string) {
				require.NoError(t, repo.SaveRecord(&ProcessingRecord{
					OrderID: orderID, Provider: "Amazon", Status: status, DryRun: status == "dry-run",
					TransactionID: txnID, OrderDate: time.Now(), ProcessedAt: time.Now(),
				}))
			}
			row := func(runID int64, orderID, txnID, role string) OrderTransaction {
				return OrderTransaction{RunID: runID, OrderID: orderID, TransactionID: txnID, Role: role}
			}
			save("multi", "success", "m1")
			require.NoError(t, repo.ReplaceOrderTransactions("multi", []OrderTransaction{
				row(realRun, "multi", "m1", "matched"),
				row(0, "multi", "m3", "refund"), // run tracking failed
				row(realRun, "multi", "m2", "refund"),
				row(dryRun, "multi", "preview", "matched"),
			}))
			save("pending", "provisional", "p1")
			save("pending-mixed", "pending", "")
			require.NoError(t, repo.ReplaceOrderTransactions("pending-mixed", []OrderTransaction{
				row(realRun, "pending-mixed", "pm-ref", OrderTransactionRoleRefund),
				row(realRun, "pending-mixed", "pm-match", "matched"),
			}))
			save("failed", "failed", "f1")
			require.NoError(t, repo.ReplaceOrderTransactions("failed", []OrderTransaction{
				row(realRun, "failed", "f2", "matched"),
			}))
			save("failed-mixed", "failed", "fm-purch")
			require.NoError(t, repo.ReplaceOrderTransactions("failed-mixed", []OrderTransaction{
				row(realRun, "failed-mixed", "fm-ref", OrderTransactionRoleRefund),
				row(realRun, "failed-mixed", "fm-match", "matched"),
			}))
			save("pending-same-id", "pending", "ps-ref")
			require.NoError(t, repo.ReplaceOrderTransactions("pending-same-id", []OrderTransaction{
				row(realRun, "pending-same-id", "ps-ref", OrderTransactionRoleRefund),
			}))
			save("failed-same-id", "failed", "fs-ref")
			require.NoError(t, repo.ReplaceOrderTransactions("failed-same-id", []OrderTransaction{
				row(realRun, "failed-same-id", "fs-ref", OrderTransactionRoleRefund),
			}))
			save("preview", "dry-run", "d1")
			assert.Equal(t, []string{"m1", "m2/refund", "m3/refund"}, claimedBy(t, repo, "multi"))
			assert.Equal(t, []string{"p1"}, claimedBy(t, repo, "pending"))
			assert.Equal(t, []string{"pm-ref/refund"}, claimedBy(t, repo, "pending-mixed"))
			assert.Empty(t, claimedBy(t, repo, "failed"))
			assert.Equal(t, []string{"fm-ref/refund"}, claimedBy(t, repo, "failed-mixed"))
			assert.Equal(t, []string{"ps-ref/refund"}, claimedBy(t, repo, "pending-same-id"))
			assert.Equal(t, []string{"fs-ref/refund"}, claimedBy(t, repo, "failed-same-id"))
			assert.Empty(t, claimedBy(t, repo, "preview"))

			// A pending transaction posts under a new ID.
			save("multi", "success", "m1-posted")
			posted := row(realRun, "multi", "m1-posted", "posted_replacement")
			require.NoError(t, repo.RetargetOrderTransaction("m1", &posted))
			assert.Equal(t, []string{"m1-posted", "m2/refund", "m3/refund"}, claimedBy(t, repo, "multi"))

			// Matched again: without refunds the earlier credits stay, with refunds they go.
			save("multi", "success", "n1")
			require.NoError(t, repo.ReplaceOrderTransactions("multi", []OrderTransaction{row(realRun, "multi", "n1", "matched")}))
			assert.Equal(t, []string{"n1", "m2/refund", "m3/refund"}, claimedBy(t, repo, "multi"))
			require.NoError(t, repo.ReplaceOrderTransactions("multi", []OrderTransaction{
				row(realRun, "multi", "n1", "matched"), row(realRun, "multi", "n2", "refund"),
			}))
			assert.Equal(t, []string{"n1", "n2/refund"}, claimedBy(t, repo, "multi"))

			// The record names the main transaction. A row for another one is left
			// over from a save that failed.
			save("leftover", "success", "l2")
			require.NoError(t, repo.ReplaceOrderTransactions("leftover", []OrderTransaction{
				row(realRun, "leftover", "l1", "matched"),
			}))
			assert.Equal(t, []string{"l2"}, claimedBy(t, repo, "leftover"))

			// Promoting a prior refund row to matched supersedes that refund row while
			// leaving unrelated earlier refund credits active.
			save("promo", "pending", "")
			require.NoError(t, repo.ReplaceOrderTransactions("promo", []OrderTransaction{
				row(realRun, "promo", "pr-1", OrderTransactionRoleRefund),
				row(realRun, "promo", "pr-other", OrderTransactionRoleRefund),
			}))
			save("promo", "success", "pr-1")
			require.NoError(t, repo.ReplaceOrderTransactions("promo", []OrderTransaction{
				row(realRun, "promo", "pr-1", "matched"),
			}))
			assert.Equal(t, []string{"pr-1", "pr-other/refund"}, claimedBy(t, repo, "promo"))
			promoRows, err := repo.GetOrderTransactions("promo")
			require.NoError(t, err)
			var activePromo []string
			for _, r := range promoRows {
				if r.SupersededAt == "" {
					activePromo = append(activePromo, r.TransactionID+"/"+r.Role)
				}
			}
			assert.ElementsMatch(t, []string{"pr-1/matched", "pr-other/refund"}, activePromo)

			// Undone and synced again: only the new match counts. History stays.
			require.NoError(t, repo.MarkOrderReverted("multi", "undo"))
			save("multi", "success", "z1")
			assert.Equal(t, []string{"z1"}, claimedBy(t, repo, "multi"))
			rows, err := repo.GetOrderTransactions("multi")
			require.NoError(t, err)
			assert.Len(t, rows, 8)
			for _, r := range rows {
				assert.NotEmpty(t, r.SupersededAt, r.TransactionID)
			}
		})
	}
}

// Earlier versions never marked rows as out of date, so the migration has to.
func TestMigration_MarksOutOfDateOrderTransactions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "itemize.db")
	store, err := NewStorage(path)
	require.NoError(t, err)
	require.NoError(t, goose.DownTo(store.db, "migrations", 15))
	exec := func(query string, args ...any) {
		_, err := store.db.Exec(query, args...)
		require.NoError(t, err, query)
	}
	for id := 1; id <= 9; id++ {
		exec(`INSERT INTO sync_runs (id, provider, dry_run) VALUES (?, 'Walmart', ?)`, id, id == 9)
	}
	record := func(orderID, status, txnID string) {
		exec(`INSERT INTO processing_records (order_id, provider, status, transaction_id, dry_run) VALUES (?, 'Walmart', ?, ?, 0)`,
			orderID, status, sql.NullString{String: txnID, Valid: txnID != ""})
	}
	row := func(runID int, orderID, txnID, role string) {
		exec(`INSERT INTO order_transactions (run_id, order_id, transaction_id, role, observed_at) VALUES (?, ?, ?, ?, ?)`,
			runID, orderID, txnID, role, time.Date(2026, 1, runID, 0, 0, 0, 0, time.UTC).Format("2006-01-02 15:04:05"))
	}

	record("undone", "reverted", "u1")
	row(1, "undone", "u1", "matched")

	record("resynced", "success", "r2") // undone between runs 1 and 3
	row(1, "resynced", "r1", "matched")
	row(1, "resynced", "r1-credit", "refund")
	exec(`INSERT INTO processing_attempts (order_id, status, created_at) VALUES ('resynced', 'reverted', '2026-01-02 00:00:00')`)
	row(3, "resynced", "r2", "matched")

	record("forced", "success", "f2")
	row(1, "forced", "f1", "matched")
	row(1, "forced", "f-credit", "refund")
	row(2, "forced", "f2", "matched")
	row(9, "forced", "f-preview", "matched")

	record("posted", "success", "p-posted")
	row(1, "posted", "p-pending", "matched")
	row(1, "posted", "p-credit", "refund")
	row(2, "posted", "p-posted", "posted_replacement")

	record("split", "success", "s1-posted")
	row(1, "split", "s1", "reconciled")
	row(1, "split", "s2", "reconciled")
	row(2, "split", "s1-posted", "posted_replacement")
	row(3, "split", "s1-posted", "posted_replacement")

	record("save-failed", "success", "k1") // the record of run 2 was not saved
	row(1, "save-failed", "k1", "reconciled")
	row(1, "save-failed", "k2", "reconciled")
	row(2, "save-failed", "k3", "matched")

	record("untracked", "success", "t2") // undone between two syncs without a run ID
	row(1, "untracked", "t1", "matched")
	row(1, "untracked", "t-credit", "refund")
	exec(`INSERT INTO processing_attempts (order_id, status, created_at) VALUES ('untracked', 'reverted', '2026-01-02 00:00:00')`)
	row(3, "untracked", "t2", "matched")
	exec(`UPDATE order_transactions SET run_id = NULL WHERE order_id = 'untracked'`)

	record("unmatched-again", "pending", "") // undone, then synced without a match
	exec(`INSERT INTO processing_attempts (order_id, status) VALUES ('unmatched-again', 'reverted')`)
	record("failed", "failed", "")
	for _, orderID := range []string{"undone", "unmatched-again", "failed", "posted"} {
		exec(`INSERT INTO unmatched_orders (order_id, provider, order_date, state) VALUES (?, 'walmart', '2026-01-01', 'resolved')`, orderID)
	}
	require.NoError(t, store.Close())

	store, err = NewStorage(path)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	assert.Empty(t, claimedBy(t, store, "undone"))
	assert.Equal(t, []string{"r2"}, claimedBy(t, store, "resynced"))
	assert.Equal(t, []string{"f2", "f-credit/refund"}, claimedBy(t, store, "forced"))
	assert.Equal(t, []string{"p-posted", "p-credit/refund"}, claimedBy(t, store, "posted"))
	assert.Equal(t, []string{"s1-posted", "s2/reconciled"}, claimedBy(t, store, "split"))

	assert.Equal(t, []string{"k1", "k2/reconciled"}, claimedBy(t, store, "save-failed"))
	assert.Equal(t, []string{"t2"}, claimedBy(t, store, "untracked"))

	// Undone orders can be listed as unmatched again.
	for orderID, kept := range map[string]bool{"undone": false, "unmatched-again": false, "failed": true, "posted": true} {
		entry, err := store.GetUnmatchedOrder(orderID)
		require.NoError(t, err)
		assert.Equal(t, kept, entry != nil, orderID)
	}
}

func TestSaveRecordWithTransactions_AtomicRollbackAndRefundPreservation(t *testing.T) {
	t.Run("sqlite rolls back record and attempts when order_transactions fails", func(t *testing.T) {
		testenv.Isolate(t)
		store, err := NewStorage(filepath.Join(t.TempDir(), "atomic.db"))
		require.NoError(t, err)
		defer func() { _ = store.Close() }()

		runID, err := store.StartSyncRun("Amazon", 30, false)
		require.NoError(t, err)
		now := time.Now().UTC().Truncate(time.Second)

		// Seed an initial synced record with a matched charge and a refund credit.
		require.NoError(t, store.SaveRecordWithTransactions(&ProcessingRecord{
			RunID: runID, OrderID: "ORD-1", Provider: "Amazon", Status: "success",
			TransactionID: "TX-1", OrderDate: now, ProcessedAt: now,
		}, []OrderTransaction{
			{RunID: runID, OrderID: "ORD-1", TransactionID: "TX-1", Role: "matched"},
			{RunID: runID, OrderID: "ORD-1", TransactionID: "CR-1", Role: OrderTransactionRoleRefund},
		}))
		assert.Equal(t, []string{"TX-1", "CR-1/refund"}, claimedBy(t, store, "ORD-1"))

		// Force order_transactions insert failure inside SQLite.
		_, err = store.db.Exec(`
			CREATE TRIGGER fail_ot_insert
			BEFORE INSERT ON order_transactions
			BEGIN
				SELECT RAISE(ABORT, 'ot insert boom');
			END;
		`)
		require.NoError(t, err)

		err = store.SaveRecordWithTransactions(&ProcessingRecord{
			RunID: runID, OrderID: "ORD-1", Provider: "Amazon", Status: "success",
			TransactionID: "TX-2", OrderDate: now, ProcessedAt: now,
		}, []OrderTransaction{
			{RunID: runID, OrderID: "ORD-1", TransactionID: "TX-2", Role: "matched"},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ot insert boom")

		rec, err := store.GetRecord("ORD-1")
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "TX-1", rec.TransactionID)
		attempts, err := store.GetAttemptsByOrderID("ORD-1")
		require.NoError(t, err)
		assert.Len(t, attempts, 1)
		assert.Equal(t, []string{"TX-1", "CR-1/refund"}, claimedBy(t, store, "ORD-1"))

		// After the fault clears, updating without refunds keeps the prior refund credit.
		_, err = store.db.Exec(`DROP TRIGGER fail_ot_insert`)
		require.NoError(t, err)
		require.NoError(t, store.SaveRecordWithTransactions(&ProcessingRecord{
			RunID: runID, OrderID: "ORD-1", Provider: "Amazon", Status: "success",
			TransactionID: "TX-2", OrderDate: now, ProcessedAt: now,
		}, []OrderTransaction{
			{RunID: runID, OrderID: "ORD-1", TransactionID: "TX-2", Role: "matched"},
		}))
		rec, err = store.GetRecord("ORD-1")
		require.NoError(t, err)
		assert.Equal(t, "TX-2", rec.TransactionID)
		assert.Equal(t, []string{"TX-2", "CR-1/refund"}, claimedBy(t, store, "ORD-1"))
	})

	t.Run("mock leaves state untouched on injected error", func(t *testing.T) {
		mock := NewMockRepository()
		mock.ReplaceOrderTransactionsErr = assert.AnError
		err := mock.SaveRecordWithTransactions(&ProcessingRecord{
			OrderID: "ORD-M", Provider: "Amazon", Status: "success", TransactionID: "TX-M",
		}, []OrderTransaction{{OrderID: "ORD-M", TransactionID: "TX-M", Role: "matched"}})
		require.ErrorIs(t, err, assert.AnError)
		rec, err := mock.GetRecord("ORD-M")
		require.NoError(t, err)
		assert.Nil(t, rec)
		attempts, err := mock.GetAttemptsByOrderID("ORD-M")
		require.NoError(t, err)
		assert.Empty(t, attempts)
		assert.Empty(t, claimedBy(t, mock, "ORD-M"))

		mock.Reset()
		require.NoError(t, mock.SaveRecordWithTransactions(&ProcessingRecord{
			OrderID: "ORD-M", Provider: "Amazon", Status: "success", TransactionID: "TX-M",
		}, []OrderTransaction{{OrderID: "ORD-M", TransactionID: "TX-M", Role: "matched"}}))
		assert.Equal(t, []string{"TX-M"}, claimedBy(t, mock, "ORD-M"))
	})
}
