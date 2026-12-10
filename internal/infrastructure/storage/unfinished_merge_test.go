package storage

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func unfinishedMergeRecord(t *testing.T, orderID, status string, dryRun bool) *ProcessingRecord {
	t.Helper()
	record := &ProcessingRecord{
		OrderID: orderID, Provider: "Amazon", OrderDate: time.Now(), ProcessedAt: time.Now(),
		Status: status, DryRun: dryRun, ErrorMessage: "could not delete t20",
	}
	require.NoError(t, record.SetMultiDeliveryInfo(&MultiDeliveryInfo{
		UnfinishedMerge: true, ConsolidatedTransactionID: "t50", UndeletedTransactionIDs: []string{"t20"}, MergedTotal: 100,
	}))
	return record
}

// A -force run that merges a synced order's charges and fails partway must
// record the unfinished merge, so it replaces the order's success. Ordinary
// failures and dry runs still don't.
func TestSaveRecord_UnfinishedMergeFailureReplacesSuccess(t *testing.T) {
	stores := map[string]Repository{"sqlite": nil, "mock": NewMockRepository()}
	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			if store == nil {
				s, err := NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
				require.NoError(t, err)
				t.Cleanup(func() { _ = s.Close() })
				store = s
			}
			success := &ProcessingRecord{OrderID: "A", Provider: "Amazon", TransactionID: "t0", OrderDate: time.Now(), ProcessedAt: time.Now(), Status: "success"}
			require.NoError(t, store.SaveRecord(success))

			require.NoError(t, store.SaveRecord(unfinishedMergeRecord(t, "A", "failed", true)))
			record, err := store.GetRecord("A")
			require.NoError(t, err)
			assert.Equal(t, "success", record.Status, "a dry run doesn't replace a success")

			require.NoError(t, store.SaveRecord(&ProcessingRecord{OrderID: "A", Provider: "Amazon", OrderDate: time.Now(), ProcessedAt: time.Now(), Status: "failed"}))
			record, err = store.GetRecord("A")
			require.NoError(t, err)
			assert.Equal(t, "success", record.Status, "an ordinary failure doesn't replace a success")

			require.NoError(t, store.SaveRecord(unfinishedMergeRecord(t, "A", "failed", false)))
			record, err = store.GetRecord("A")
			require.NoError(t, err)
			assert.Equal(t, "failed", record.Status)
			info, err := record.GetMultiDeliveryInfo()
			require.NoError(t, err)
			require.NotNil(t, info)
			assert.Equal(t, []string{"t20"}, info.UndeletedTransactionIDs)
		})
	}
}

// Review of #230 (F3): a sync clears a recorded merge that has nothing left in
// Monarch. It clears only the merge it looked at: one into another
// transaction, recorded since, is kept.
func TestClearUnfinishedMerge(t *testing.T) {
	stores := map[string]Repository{"sqlite": nil, "mock": NewMockRepository()}
	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			if store == nil {
				s, err := NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
				require.NoError(t, err)
				t.Cleanup(func() { _ = s.Close() })
				store = s
			}
			require.NoError(t, store.SaveRecord(unfinishedMergeRecord(t, "A", "failed", false)))

			require.NoError(t, store.ClearUnfinishedMerge("A", "t99"))
			ids, err := store.UnfinishedMergeOrderIDs()
			require.NoError(t, err)
			assert.Equal(t, []string{"A"}, ids, "a merge into another transaction is kept")

			require.NoError(t, store.ClearUnfinishedMerge("A", "t50"))
			ids, err = store.UnfinishedMergeOrderIDs()
			require.NoError(t, err)
			assert.Empty(t, ids)
			record, err := store.GetRecord("A")
			require.NoError(t, err)
			assert.Equal(t, "failed", record.Status, "the record is kept")
			assert.False(t, record.KeepsUnfinishedMerge())

			require.NoError(t, store.ClearUnfinishedMerge("missing", "t50"))
		})
	}
}

func TestUnfinishedMergeOrderIDs(t *testing.T) {
	stores := map[string]Repository{"sqlite": nil, "mock": NewMockRepository()}
	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			if store == nil {
				s, err := NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
				require.NoError(t, err)
				t.Cleanup(func() { _ = s.Close() })
				store = s
			}
			require.NoError(t, store.SaveRecord(unfinishedMergeRecord(t, "B", "failed", false)))
			require.NoError(t, store.SaveRecord(unfinishedMergeRecord(t, "A", "pending", false)))
			require.NoError(t, store.SaveRecord(&ProcessingRecord{OrderID: "C", Provider: "Amazon", OrderDate: time.Now(), ProcessedAt: time.Now(), Status: "failed"}))
			finished := &ProcessingRecord{OrderID: "D", Provider: "Amazon", OrderDate: time.Now(), ProcessedAt: time.Now(), Status: "success"}
			require.NoError(t, finished.SetMultiDeliveryInfo(&MultiDeliveryInfo{IsMultiDelivery: true, ConsolidatedTransactionID: "t9"}))
			require.NoError(t, store.SaveRecord(finished))

			ids, err := store.UnfinishedMergeOrderIDs()
			require.NoError(t, err)
			assert.Equal(t, []string{"A", "B"}, ids)
		})
	}
}

// Review (#217): a run that loaded the order before another run recorded an
// unfinished merge can save a record without it (pending, an ordinary failure,
// a dry run). The stored merge is kept inside the write, so it survives every
// write but a real success; a record with an unfinished merge of its own
// replaces it.
func TestSaveRecord_KeepsStoredUnfinishedMerge(t *testing.T) {
	stores := map[string]Repository{"sqlite": nil, "mock": NewMockRepository()}
	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			if store == nil {
				s, err := NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
				require.NoError(t, err)
				t.Cleanup(func() { _ = s.Close() })
				store = s
			}
			require.NoError(t, store.SaveRecord(unfinishedMergeRecord(t, "A", "failed", false)))
			undeleted := func() []string {
				t.Helper()
				record, err := store.GetRecord("A")
				require.NoError(t, err)
				info, err := record.GetMultiDeliveryInfo()
				require.NoError(t, err)
				if info == nil || !info.UnfinishedMerge {
					return nil
				}
				return info.UndeletedTransactionIDs
			}

			for _, stale := range []*ProcessingRecord{
				{OrderID: "A", Provider: "Amazon", OrderDate: time.Now(), ProcessedAt: time.Now(), Status: "pending"},
				{OrderID: "A", Provider: "Amazon", OrderDate: time.Now(), ProcessedAt: time.Now(), Status: "failed", ErrorMessage: "timeout"},
				{OrderID: "A", Provider: "Amazon", TransactionID: "t50", OrderDate: time.Now(), ProcessedAt: time.Now(), Status: "success", DryRun: true},
			} {
				require.NoError(t, store.SaveRecord(stale))
				assert.Equal(t, []string{"t20"}, undeleted(), "a %s record (dry run %t) keeps the stored merge", stale.Status, stale.DryRun)
				ids, err := store.UnfinishedMergeOrderIDs()
				require.NoError(t, err)
				assert.Equal(t, []string{"A"}, ids)
			}

			newer := unfinishedMergeRecord(t, "A", "failed", false)
			require.NoError(t, newer.SetMultiDeliveryInfo(&MultiDeliveryInfo{UnfinishedMerge: true, ConsolidatedTransactionID: "t50", UndeletedTransactionIDs: []string{"t30"}, MergedTotal: 100}))
			require.NoError(t, store.SaveRecord(newer))
			assert.Equal(t, []string{"t30"}, undeleted(), "a record's own unfinished merge replaces the stored one")

			require.NoError(t, store.SaveRecord(&ProcessingRecord{OrderID: "A", Provider: "Amazon", TransactionID: "t50", OrderDate: time.Now(), ProcessedAt: time.Now(), Status: "success"}))
			assert.Nil(t, undeleted(), "a real success finishes the merge")
		})
	}
}

// Migration 00004 backfills status but leaves processed_at nullable and
// dry_run unfilled, so a legacy row can carry NULLs there; saving over it must
// still work.
func TestSaveRecord_OverLegacyRowWithNulls(t *testing.T) {
	s, err := NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	_, err = s.db.Exec(`INSERT INTO processing_records (order_id, provider, processed_at, status, dry_run) VALUES ('L', 'Walmart', NULL, 'unknown', NULL)`)
	require.NoError(t, err)

	require.NoError(t, s.SaveRecord(&ProcessingRecord{OrderID: "L", Provider: "Walmart", OrderDate: time.Now(), ProcessedAt: time.Now(), Status: "failed"}))
	var status string
	require.NoError(t, s.db.QueryRow(`SELECT status FROM processing_records WHERE order_id = 'L'`).Scan(&status))
	assert.Equal(t, "failed", status)
}
