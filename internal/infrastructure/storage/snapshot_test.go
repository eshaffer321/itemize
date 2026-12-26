package storage

import (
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
			require.NoError(t, repo.ReplaceOrderTransactions("ORD-1", []OrderTransaction{
				{
					RunID:         runID,
					OrderID:       "ORD-1",
					TransactionID: "TXN-2",
					Role:          "reconciled",
					Amount:        -15.00,
				},
			}))
			processed, err := repo.IsProcessed("ORD-1")
			require.NoError(t, err)
			require.True(t, processed)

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

			processed, err = repo.IsProcessed("ORD-1")
			require.NoError(t, err)
			assert.False(t, processed)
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
			processed, err = repo.IsProcessed("ORD-1")
			require.NoError(t, err)
			assert.True(t, processed)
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

			// 2. Superseding when newTxnID already has a snapshot, OR-ing owner_modified,
			// was_split, and was_consolidated while preserving newTxnID's baseline fields.
			require.NoError(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{
				RunID:              runA,
				OrderID:            "ORD-RET-2",
				TransactionID:      "TXN-PEND-2",
				Role:               SnapshotRoleMatched,
				OriginalCategoryID: "cat-pend-2",
				OwnerModified:      true,
				WasSplit:           true,
				WasConsolidated:    true,
			}))
			require.NoError(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{
				RunID:              runB,
				OrderID:            "ORD-RET-2",
				TransactionID:      "TXN-POST-2",
				Role:               SnapshotRolePostedReplacement,
				OriginalCategoryID: "cat-post-2",
				OwnerModified:      false,
				WasSplit:           false,
				WasConsolidated:    false,
			}))
			require.NoError(t, repo.RetargetTransactionSnapshot("ORD-RET-2", "TXN-PEND-2", "TXN-POST-2", false))
			ret2, err := repo.GetTransactionSnapshots("ORD-RET-2")
			require.NoError(t, err)
			require.Len(t, ret2, 1)
			assert.Equal(t, "TXN-POST-2", ret2[0].TransactionID)
			assert.Equal(t, "cat-post-2", ret2[0].OriginalCategoryID)
			assert.True(t, ret2[0].OwnerModified)
			assert.True(t, ret2[0].WasSplit)
			assert.True(t, ret2[0].WasConsolidated)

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

// A run can be interrupted after Monarch was changed but before the order was
// recorded. The next run then sees itemize's own values, so the first snapshot
// must be kept once a write was started.
func TestSaveTransactionSnapshot_KeepsBaselineOnceWriteStarted(t *testing.T) {
	backends := map[string]func(t *testing.T) Repository{
		"SQLite": func(t *testing.T) Repository {
			store, err := NewStorage(createTempDB(t))
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			return store
		},
		"MockRepository": func(*testing.T) Repository { return NewMockRepository() },
	}
	for backend, newRepo := range backends {
		tests := map[string]struct {
			call *APICall
			want string
		}{
			"no write started":       {nil, "second"},
			"update started":         {&APICall{Method: "Transactions.Update", TransactionID: "TX", Phase: "intent"}, "first"},
			"split started":          {&APICall{Method: "Transactions.UpdateSplits", TransactionID: "TX", Phase: "intent"}, "first"},
			"other transaction":      {&APICall{Method: "Transactions.Update", TransactionID: "OTHER", Phase: "intent"}, "second"},
			"only read":              {&APICall{Method: "Transactions.Get", TransactionID: "TX", Phase: "completed"}, "second"},
			"only a dry run's write": {&APICall{Method: "Transactions.Update", TransactionID: "TX", Phase: "intent", DryRun: true}, "second"},
		}
		for name, tt := range tests {
			t.Run(backend+"/"+name, func(t *testing.T) {
				repo := newRepo(t)
				save := func(notes string) int64 {
					runID, err := repo.StartSyncRun("homedepot", 14, false)
					require.NoError(t, err)
					require.NoError(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{RunID: runID, OrderID: name, TransactionID: "TX", OriginalNotes: notes}))
					return runID
				}
				firstRun := save("first")
				if tt.call != nil {
					tt.call.RunID, tt.call.OrderID = firstRun, name
					require.NoError(t, repo.LogAPICall(tt.call))
				}
				save("second")
				snaps, err := repo.GetTransactionSnapshots(name)
				require.NoError(t, err)
				require.Len(t, snaps, 1)
				assert.Equal(t, tt.want, snaps[0].OriginalNotes)
			})
		}
	}
}

// Undo treats a consolidated transaction differently, so a kept snapshot must
// still learn that the retry consolidated it.
func TestSaveTransactionSnapshot_KeptBaselineBecomesConsolidated(t *testing.T) {
	sqlite, err := NewStorage(createTempDB(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlite.Close() })

	for backend, repo := range map[string]Repository{"SQLite": sqlite, "MockRepository": NewMockRepository()} {
		t.Run(backend, func(t *testing.T) {
			save := func(snap TransactionSnapshot) {
				runID, err := repo.StartSyncRun("walmart", 14, false)
				require.NoError(t, err)
				snap.RunID, snap.OrderID, snap.TransactionID = runID, "ORD", "TX"
				require.NoError(t, repo.SaveTransactionSnapshot(&snap))
				require.NoError(t, repo.LogAPICall(&APICall{RunID: runID, OrderID: "ORD", TransactionID: "TX", Method: "Transactions.Update", Phase: "intent"}))
			}
			save(TransactionSnapshot{Role: SnapshotRoleMatched, OriginalNotes: "first"})
			save(TransactionSnapshot{Role: SnapshotRoleConsolidatedPrimary, WasConsolidated: true, OriginalNotes: "second"})
			save(TransactionSnapshot{Role: SnapshotRoleMatched, OriginalNotes: "third"})

			snaps, err := repo.GetTransactionSnapshots("ORD")
			require.NoError(t, err)
			require.Len(t, snaps, 1)
			assert.Equal(t, "first", snaps[0].OriginalNotes)
			assert.Equal(t, SnapshotRoleConsolidatedPrimary, snaps[0].Role)
			assert.True(t, snaps[0].WasConsolidated)
		})
	}
}

func TestSnapshotRepository_SQLiteNullLegacyColumnsAndMalformedJSON(t *testing.T) {
	tmpDB := createTempDB(t)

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
	processed, err := store.IsProcessed("ORD-NULL-LEG")
	require.NoError(t, err)
	assert.False(t, processed)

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

func TestSnapshotRepository_MarkOrderRevertedPreservingSnapshots(t *testing.T) {
	sqlite, err := NewStorage(createTempDB(t))
	require.NoError(t, err)
	defer func() { _ = sqlite.Close() }()

	for name, repo := range map[string]Repository{"sqlite": sqlite, "mock": NewMockRepository()} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, repo.SaveRecord(&ProcessingRecord{
				OrderID:  "ORD-KEEP",
				Provider: "walmart",
				Status:   "failed",
			}))
			require.NoError(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{
				OrderID:       "ORD-KEEP",
				TransactionID: "TXN-REF",
				Role:          SnapshotRoleRefund,
			}))
			require.NoError(t, repo.SaveTransactionSnapshot(&TransactionSnapshot{
				OrderID:       "ORD-KEEP",
				TransactionID: "TXN-PURCH",
				Role:          SnapshotRoleMatched,
			}))

			require.NoError(t, repo.MarkOrderRevertedPreservingSnapshots("ORD-KEEP", "keep purchase", []string{"", " TXN-PURCH ", "TXN-PURCH"}))

			rec, err := repo.GetRecord("ORD-KEEP")
			require.NoError(t, err)
			require.NotNil(t, rec)
			assert.Equal(t, "reverted", rec.Status)
			assert.Equal(t, "keep purchase", rec.ErrorMessage)

			snaps, err := repo.GetTransactionSnapshots("ORD-KEEP")
			require.NoError(t, err)
			require.Len(t, snaps, 1)
			assert.Equal(t, "TXN-PURCH", snaps[0].TransactionID)
		})
	}
}
