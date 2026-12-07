package storage

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnapshotRepository_SaveGetPreserveRevertAndLatest(t *testing.T) {
	backends := []struct {
		name string
		new  func(t *testing.T) Repository
	}{
		{
			name: "SQLite",
			new: func(t *testing.T) Repository {
				t.Helper()
				tmpDB := createTempDB(t)
				t.Cleanup(func() { _ = os.Remove(tmpDB) })
				s, err := NewStorage(tmpDB)
				require.NoError(t, err)
				t.Cleanup(func() { _ = s.Close() })
				return s
			},
		},
		{
			name: "MockRepository",
			new: func(t *testing.T) Repository {
				t.Helper()
				return NewMockRepository()
			},
		},
	}

	for _, b := range backends {
		t.Run(b.name, func(t *testing.T) {
			repo := b.new(t)

			runID, err := repo.StartSyncRun("walmart", 14, false)
			require.NoError(t, err)

			// Validation errors for empty order/transaction ID.
			require.Error(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{TransactionID: "tx-1"}))
			require.Error(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{OrderID: "ord-1"}))
			require.NoError(t, repo.SaveTransactionSnapshot(nil))

			// Save consolidated_primary + consolidated_deleted snapshots.
			require.NoError(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{
				RunID:                runID,
				OrderID:              "ORD-1",
				TransactionID:        "TXN-1",
				Role:                 SnapshotRoleConsolidatedPrimary,
				WasConsolidated:      true,
				OriginalAmount:       -25.00,
				OriginalDate:         "2026-11-10",
				OriginalAccountID:    "acct-1",
				OriginalMerchantName: "WALMART",
				OriginalCategoryID:   "cat-orig",
				OriginalCategoryName: "Shopping",
				OriginalNotes:        "before-itemize",
				OriginalNeedsReview:  true,
				OriginalTagIDs:       []string{"tag-user"},
				OriginalOwnerUserID:  "user-1",
				OwnerModified:        false,
			}))
			require.NoError(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{
				RunID:           runID,
				OrderID:         "ORD-1",
				TransactionID:   "TXN-2",
				Role:            SnapshotRoleConsolidatedDeleted,
				WasConsolidated: true,
				OriginalAmount:  -15.00,
				OriginalDate:    "2026-11-11",
			}))

			// Second save for same (ORD-1, TXN-1) preserves original metadata
			// while OR-merging was_split and owner_modified.
			require.NoError(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{
				RunID:               runID,
				OrderID:             "ORD-1",
				TransactionID:       "TXN-1",
				Role:                SnapshotRoleMatched,
				WasSplit:            true,
				OriginalAmount:      -40.00,
				OriginalCategoryID:  "cat-changed",
				OriginalNotes:       "Multi-delivery order",
				OriginalNeedsReview: false,
				OriginalTagIDs:      []string{"tag-sync"},
				OriginalOwnerUserID: "user-2",
				OwnerModified:       true,
			}))

			snaps, err := repo.GetTransactionSnapshots("ORD-1")
			require.NoError(t, err)
			require.Len(t, snaps, 2)

			assert.Equal(t, SnapshotRoleConsolidatedPrimary, snaps[0].Role)
			assert.True(t, snaps[0].WasConsolidated)
			assert.True(t, snaps[0].WasSplit)
			assert.True(t, snaps[0].OwnerModified)
			assert.Equal(t, -25.00, snaps[0].OriginalAmount)
			assert.Equal(t, "cat-orig", snaps[0].OriginalCategoryID)
			assert.Equal(t, "Shopping", snaps[0].OriginalCategoryName)
			assert.Equal(t, "before-itemize", snaps[0].OriginalNotes)
			assert.True(t, snaps[0].OriginalNeedsReview)
			assert.Equal(t, []string{"tag-user"}, snaps[0].OriginalTagIDs)
			assert.Equal(t, "user-1", snaps[0].OriginalOwnerUserID)

			assert.Equal(t, SnapshotRoleConsolidatedDeleted, snaps[1].Role)
			assert.Equal(t, []string{}, snaps[1].OriginalTagIDs)

			// Save processing record & order transaction so we can verify MarkOrderReverted.
			t1 := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
			require.NoError(t, repo.SaveRecord(&ProcessingRecord{
				RunID:         runID,
				OrderID:       "ORD-1",
				Provider:      "Walmart",
				TransactionID: "TXN-1",
				OrderDate:     t1,
				ProcessedAt:   t1,
				OrderTotal:    40.00,
				Status:        "success",
			}))
			require.NoError(t, repo.SaveOrderTransaction(&OrderTransaction{
				RunID:         runID,
				OrderID:       "ORD-1",
				TransactionID: "TXN-2",
				Role:          "reconciled",
				Amount:        -15.00,
			}))
			require.True(t, repo.IsProcessed("ORD-1"))

			claims, err := repo.TransactionClaims()
			require.NoError(t, err)
			assert.Equal(t, []TransactionClaim{
				{OrderID: "ORD-1", Provider: "Walmart", Status: "success", TransactionID: "TXN-1"},
				{OrderID: "ORD-1", Provider: "Walmart", Status: "success", TransactionID: "TXN-2", Role: "reconciled"},
			}, claims)

			// MarkOrderReverted on unknown order errors.
			require.Error(t, repo.MarkOrderReverted("NOPE", "revert"))

			// MarkOrderReverted on ORD-1 updates status, appends attempt, clears dedup/claims, marks snapshots reverted.
			require.NoError(t, repo.MarkOrderReverted("ORD-1", "reverted via unit test"))

			assert.False(t, repo.IsProcessed("ORD-1"))
			rec, err := repo.GetRecord("ORD-1")
			require.NoError(t, err)
			require.NotNil(t, rec)
			assert.Equal(t, "reverted", rec.Status)
			assert.Equal(t, "reverted via unit test", rec.ErrorMessage)

			claimsAfter, err := repo.TransactionClaims()
			require.NoError(t, err)
			assert.Empty(t, claimsAfter)

			attempts, err := repo.GetAttemptsByOrderID("ORD-1")
			require.NoError(t, err)
			require.GreaterOrEqual(t, len(attempts), 2)
			assert.Equal(t, "reverted", attempts[len(attempts)-1].Status)
			assert.Equal(t, "reverted via unit test", attempts[len(attempts)-1].ErrorMessage)

			activeSnaps, err := repo.GetTransactionSnapshots("ORD-1")
			require.NoError(t, err)
			assert.Empty(t, activeSnaps)

			recent, err := repo.ListRecentRecords(t1.Add(-time.Hour), "")
			require.NoError(t, err)
			assert.Empty(t, recent)

			// Re-syncing ORD-1 after revert works without -force and captures fresh snapshot.
			require.NoError(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{
				RunID:              runID,
				OrderID:            "ORD-1",
				TransactionID:      "TXN-1",
				Role:               SnapshotRoleMatched,
				OriginalCategoryID: "cat-resync",
			}))
			require.NoError(t, repo.SaveRecord(&ProcessingRecord{
				RunID:         runID,
				OrderID:       "ORD-1",
				Provider:      "Walmart",
				TransactionID: "TXN-1",
				OrderDate:     t1,
				ProcessedAt:   t1.Add(time.Hour),
				OrderTotal:    40.00,
				Status:        "success",
			}))
			assert.True(t, repo.IsProcessed("ORD-1"))
			assert.Equal(t, []string{"TXN-1"}, claimedBy(t, repo, "ORD-1"), "the undone match stays released")
			snapsAfterResync, err := repo.GetTransactionSnapshots("ORD-1")
			require.NoError(t, err)
			require.Len(t, snapsAfterResync, 1)
			assert.Equal(t, "cat-resync", snapsAfterResync[0].OriginalCategoryID)

			// GetLatestProcessedRecord: ignores dry-run, failed, reverted; filters provider case-insensitively.
			t2 := t1.Add(2 * time.Hour)
			t3 := t1.Add(3 * time.Hour)
			require.NoError(t, repo.SaveRecord(&ProcessingRecord{
				OrderID:     "ORD-COSTCO-PROV",
				Provider:    "Costco",
				OrderDate:   t2,
				ProcessedAt: t2,
				Status:      "provisional",
			}))
			require.NoError(t, repo.SaveRecord(&ProcessingRecord{
				OrderID:     "ORD-DRY",
				Provider:    "Amazon",
				OrderDate:   t3,
				ProcessedAt: t3,
				Status:      "dry-run",
				DryRun:      true,
			}))
			require.NoError(t, repo.SaveRecord(&ProcessingRecord{
				OrderID:     "ORD-FAIL",
				Provider:    "Amazon",
				OrderDate:   t3,
				ProcessedAt: t3,
				Status:      "failed",
			}))

			latestAll, err := repo.GetLatestProcessedRecord("")
			require.NoError(t, err)
			require.NotNil(t, latestAll)
			assert.Equal(t, "ORD-COSTCO-PROV", latestAll.OrderID)

			latestWalmart, err := repo.GetLatestProcessedRecord("WALMART")
			require.NoError(t, err)
			require.NotNil(t, latestWalmart)
			assert.Equal(t, "ORD-1", latestWalmart.OrderID)

			latestNone, err := repo.GetLatestProcessedRecord("target")
			require.NoError(t, err)
			assert.Nil(t, latestNone)

			// Failed order's stale snapshot is refreshed on a later run with a different runID.
			runA, err := repo.StartSyncRun("costco", 14, false)
			require.NoError(t, err)
			runB, err := repo.StartSyncRun("costco", 14, false)
			require.NoError(t, err)
			require.NoError(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{
				RunID:              runA,
				OrderID:            "ORD-RETRY",
				TransactionID:      "TXN-RETRY",
				OriginalCategoryID: "cat-stale",
				OriginalNotes:      "stale",
				WasSplit:           true,
				OwnerModified:      true,
			}))
			require.NoError(t, repo.SaveRecord(&ProcessingRecord{
				RunID:         runA,
				OrderID:       "ORD-RETRY",
				Provider:      "costco",
				TransactionID: "TXN-RETRY",
				Status:        "failed",
			}))
			require.NoError(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{
				RunID:              runB,
				OrderID:            "ORD-RETRY",
				TransactionID:      "TXN-RETRY",
				OriginalCategoryID: "cat-fresh",
				OriginalNotes:      "fresh",
				WasSplit:           false,
				OwnerModified:      false,
			}))
			refreshed, err := repo.GetTransactionSnapshots("ORD-RETRY")
			require.NoError(t, err)
			require.Len(t, refreshed, 1)
			assert.Equal(t, "cat-fresh", refreshed[0].OriginalCategoryID)
			assert.Equal(t, "fresh", refreshed[0].OriginalNotes)
			assert.False(t, refreshed[0].WasSplit)
			assert.False(t, refreshed[0].OwnerModified)

			// RetargetTransactionSnapshot:
			// 1. Cloning when stateMatches==true (old -> new with no snapshot on new).
			require.NoError(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{
				RunID:              runA,
				OrderID:            "ORD-RET-1",
				TransactionID:      "TXN-PEND-1",
				Role:               SnapshotRoleMatched,
				WasSplit:           true,
				OriginalCategoryID: "cat-orig-pend",
				OriginalNotes:      "pre-sync",
				OriginalTagIDs:     []string{"t-orig"},
			}))
			require.NoError(t, repo.RetargetTransactionSnapshot("ORD-RET-1", "TXN-PEND-1", "TXN-POST-1", true))
			ret1, err := repo.GetTransactionSnapshots("ORD-RET-1")
			require.NoError(t, err)
			require.Len(t, ret1, 1)
			assert.Equal(t, "TXN-POST-1", ret1[0].TransactionID)
			assert.Equal(t, SnapshotRolePostedReplacement, ret1[0].Role)
			assert.Equal(t, "cat-orig-pend", ret1[0].OriginalCategoryID)
			assert.Equal(t, "pre-sync", ret1[0].OriginalNotes)
			assert.True(t, ret1[0].WasSplit)
			assert.True(t, ret1[0].OwnerModified)

			// 2. Superseding when newTxnID already has a snapshot, OR-ing owner_modified.
			require.NoError(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{
				RunID:              runA,
				OrderID:            "ORD-RET-2",
				TransactionID:      "TXN-PEND-2",
				Role:               SnapshotRoleMatched,
				OriginalCategoryID: "cat-pend-2",
				OwnerModified:      true,
			}))
			require.NoError(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{
				RunID:              runB,
				OrderID:            "ORD-RET-2",
				TransactionID:      "TXN-POST-2",
				Role:               SnapshotRolePostedReplacement,
				OriginalCategoryID: "cat-post-2",
				OwnerModified:      false,
			}))
			require.NoError(t, repo.RetargetTransactionSnapshot("ORD-RET-2", "TXN-PEND-2", "TXN-POST-2", false))
			ret2, err := repo.GetTransactionSnapshots("ORD-RET-2")
			require.NoError(t, err)
			require.Len(t, ret2, 1)
			assert.Equal(t, "TXN-POST-2", ret2[0].TransactionID)
			assert.Equal(t, "cat-post-2", ret2[0].OriginalCategoryID)
			assert.True(t, ret2[0].OwnerModified)

			// 3. Same-ID ownerModified update and legacy no-op.
			require.NoError(t, repo.RetargetTransactionSnapshot("ORD-RET-2", "TXN-POST-2", "TXN-POST-2", true))
			require.NoError(t, repo.RetargetTransactionSnapshot("ORD-LEGACY-NONE", "TXN-1", "TXN-2", true))
			legSnaps, err := repo.GetTransactionSnapshots("ORD-LEGACY-NONE")
			require.NoError(t, err)
			assert.Empty(t, legSnaps)

			// MarkSnapshotsReverted clears active snapshots cleanly.
			require.NoError(t, repo.MarkSnapshotsReverted("ORD-RET-1"))
			afterGroupRev, err := repo.GetTransactionSnapshots("ORD-RET-1")
			require.NoError(t, err)
			assert.Empty(t, afterGroupRev)
		})
	}
}

func TestSnapshotRepository_SQLiteNullLegacyColumnsAndMalformedJSON(t *testing.T) {
	tmpDB := createTempDB(t)
	defer func() { _ = os.Remove(tmpDB) }()

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	// Insert a legacy processing_records row with NULL nullable numeric/text columns.
	_, err = store.db.Exec(`
		INSERT INTO processing_records (order_id, provider, status, order_total)
		VALUES ('ORD-NULL-LEG', NULL, 'success', NULL)
	`)
	require.NoError(t, err)
	require.NoError(t, store.MarkOrderReverted("ORD-NULL-LEG", "reverted legacy row"))

	var status string
	err = store.db.QueryRow(`SELECT status FROM processing_records WHERE order_id = 'ORD-NULL-LEG'`).Scan(&status)
	require.NoError(t, err)
	assert.Equal(t, "reverted", status)
	assert.False(t, store.IsProcessed("ORD-NULL-LEG"))

	// Malformed original_tag_ids_json must surface an error rather than silently clearing tags.
	_, err = store.db.Exec(`
		INSERT INTO transaction_snapshots (order_id, transaction_id, original_tag_ids_json)
		VALUES ('ORD-BAD-JSON', 'TXN-BAD', '{not-json')
	`)
	require.NoError(t, err)
	_, err = store.GetTransactionSnapshots("ORD-BAD-JSON")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unmarshal original_tag_ids_json")
}
