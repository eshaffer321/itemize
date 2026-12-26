package undo

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeMonarch struct {
	txns          map[string]*monarch.TransactionDetails
	splits        map[string][]*monarch.TransactionSplit
	getErr        map[string]error
	getSplitsErr  map[string]error
	updateErr     error
	updateSplitEr error
	setTagsErr    error

	calls            []string
	updateCalls      []updateCall
	splitUpdateCalls []splitUpdateCall
	tagUpdateCalls   []tagUpdateCall
}

type updateCall struct {
	id     string
	params *monarch.UpdateTransactionParams
}

type splitUpdateCall struct {
	id     string
	splits []*monarch.TransactionSplit
}

type tagUpdateCall struct {
	id   string
	tags []string
}

func (f *fakeMonarch) GetTransaction(_ context.Context, id string) (*monarch.TransactionDetails, error) {
	if err, ok := f.getErr[id]; ok {
		return nil, err
	}
	tx, ok := f.txns[id]
	if !ok {
		return nil, monarch.ErrNotFound
	}
	return tx, nil
}

func (f *fakeMonarch) GetSplits(_ context.Context, id string) ([]*monarch.TransactionSplit, error) {
	if err, ok := f.getSplitsErr[id]; ok {
		return nil, err
	}
	return f.splits[id], nil
}

func (f *fakeMonarch) UpdateTransaction(_ context.Context, id string, params *monarch.UpdateTransactionParams) error {
	f.calls = append(f.calls, "update:"+id)
	f.updateCalls = append(f.updateCalls, updateCall{id: id, params: params})
	return f.updateErr
}

func (f *fakeMonarch) UpdateSplits(_ context.Context, id string, splits []*monarch.TransactionSplit) error {
	f.calls = append(f.calls, "update_splits:"+id)
	f.splitUpdateCalls = append(f.splitUpdateCalls, splitUpdateCall{id: id, splits: splits})
	if f.updateSplitEr != nil {
		return f.updateSplitEr
	}
	f.splits[id] = splits
	return nil
}

func (f *fakeMonarch) SetTransactionTags(_ context.Context, id string, tagIDs ...string) error {
	f.calls = append(f.calls, "set_tags:"+id)
	f.tagUpdateCalls = append(f.tagUpdateCalls, tagUpdateCall{id: id, tags: tagIDs})
	return f.setTagsErr
}

func TestService_SingleCategoryUndo(t *testing.T) {
	ctx := context.Background()
	store := storage.NewMockRepository()
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:       "ORD-SINGLE",
		Provider:      "costco",
		TransactionID: "TXN-1",
		OrderDate:     now,
		ProcessedAt:   now,
		OrderTotal:    45.00,
		Status:        "success",
	}))
	require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
		OrderID:              "ORD-SINGLE",
		TransactionID:        "TXN-1",
		Role:                 storage.SnapshotRoleMatched,
		OriginalAmount:       -45.00,
		OriginalDate:         "2026-11-20",
		OriginalMerchantName: "COSTCO",
		OriginalCategoryID:   "cat-uncat",
		OriginalCategoryName: "Uncategorized",
		OriginalNotes:        "",
		OriginalNeedsReview:  true,
		OriginalTagIDs:       []string{},
		OriginalOwnerUserID:  "user-orig",
		OwnerModified:        true,
	}))

	fm := &fakeMonarch{
		txns: map[string]*monarch.TransactionDetails{
			"TXN-1": {
				Transaction: &monarch.Transaction{
					ID:          "TXN-1",
					Amount:      -45.00,
					Date:        monarch.Date{Time: now},
					Merchant:    &monarch.Merchant{Name: "COSTCO"},
					Category:    &monarch.TransactionCategory{ID: "cat-groc", Name: "Groceries"},
					Notes:       "Groceries:\n- Milk $45.00",
					NeedsReview: false,
					Tags:        []*monarch.Tag{{ID: "sync-tag", Name: "itemize"}},
					OwnedByUser: &monarch.HouseholdUser{ID: "user-new", DisplayName: "Bob"},
				},
			},
		},
		splits: map[string][]*monarch.TransactionSplit{},
	}

	svc := &Service{Monarch: fm, Store: store}
	plan, err := svc.Plan(ctx, Options{OrderID: "ORD-SINGLE"})
	require.NoError(t, err)
	assert.True(t, plan.HasSnapshots)
	require.Len(t, plan.Actions, 1)
	assert.Equal(t, ActionRestore, plan.Actions[0].Kind)
	assert.False(t, plan.Actions[0].NeedUnsplit)
	assert.True(t, plan.Actions[0].SetTags)
	assert.Empty(t, fm.calls, "Plan must make zero Monarch writes")
	processed, err := store.IsProcessed("ORD-SINGLE")
	require.NoError(t, err)
	assert.True(t, processed, "Plan must not mutate local storage")

	res, err := svc.Apply(ctx, plan)
	require.NoError(t, err)
	assert.Equal(t, 1, res.TransactionsRestored)
	assert.Equal(t, 0, res.TransactionsUnsplit)
	assert.True(t, res.LocalStateReset)
	assert.Equal(t, []string{"update:TXN-1", "set_tags:TXN-1"}, fm.calls)

	require.Len(t, fm.updateCalls, 1)
	p := fm.updateCalls[0].params
	require.NotNil(t, p.CategoryID)
	assert.Equal(t, "cat-uncat", *p.CategoryID)
	require.NotNil(t, p.Notes)
	assert.Equal(t, "", *p.Notes)
	require.NotNil(t, p.NeedsReview)
	assert.True(t, *p.NeedsReview)
	require.NotNil(t, p.OwnerUserID)
	assert.Equal(t, "user-orig", *p.OwnerUserID)

	require.Len(t, fm.tagUpdateCalls, 1)
	assert.NotNil(t, fm.tagUpdateCalls[0].tags, "empty tag slice must be non-nil []string{}")
	assert.Empty(t, fm.tagUpdateCalls[0].tags)

	processed, err = store.IsProcessed("ORD-SINGLE")
	require.NoError(t, err)
	assert.False(t, processed)
}

func TestService_SplitUndoUnsplitsBeforeUpdateAndLeavesUntouchedOwnerAlone(t *testing.T) {
	ctx := context.Background()
	store := storage.NewMockRepository()
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:       "ORD-SPLIT",
		Provider:      "walmart",
		TransactionID: "TXN-SP",
		OrderDate:     now,
		ProcessedAt:   now,
		OrderTotal:    100.00,
		SplitCount:    2,
		Status:        "success",
	}))
	require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
		OrderID:              "ORD-SPLIT",
		TransactionID:        "TXN-SP",
		Role:                 storage.SnapshotRoleMatched,
		WasSplit:             true,
		OriginalAmount:       -100.00,
		OriginalCategoryID:   "cat-shop",
		OriginalCategoryName: "Shopping",
		OriginalNotes:        "pre-split note",
		OriginalNeedsReview:  false,
		OriginalTagIDs:       []string{"tag-keep"},
		OwnerModified:        false,
	}))

	fm := &fakeMonarch{
		txns: map[string]*monarch.TransactionDetails{
			"TXN-SP": {
				Transaction: &monarch.Transaction{
					ID:          "TXN-SP",
					Amount:      -100.00,
					NeedsReview: false,
					Tags:        []*monarch.Tag{{ID: "tag-keep"}, {ID: "sync-tag"}},
				},
			},
		},
		splits: map[string][]*monarch.TransactionSplit{
			"TXN-SP": {
				{ID: "sp-1", Amount: -60.00, CategoryID: "cat-groc"},
				{ID: "sp-2", Amount: -40.00, CategoryID: "cat-home"},
			},
		},
	}

	svc := &Service{Monarch: fm, Store: store}
	plan, err := svc.Plan(ctx, Options{OrderID: "ORD-SPLIT"})
	require.NoError(t, err)
	require.Len(t, plan.Actions, 1)
	assert.True(t, plan.Actions[0].NeedUnsplit)
	assert.Equal(t, 2, plan.Actions[0].CurrentSplitCount)

	res, err := svc.Apply(ctx, plan)
	require.NoError(t, err)
	assert.Equal(t, 1, res.TransactionsRestored)
	assert.Equal(t, 1, res.TransactionsUnsplit)
	assert.Equal(t, []string{"update_splits:TXN-SP", "update:TXN-SP", "set_tags:TXN-SP"}, fm.calls)
	assert.Empty(t, fm.splitUpdateCalls[0].splits)
	assert.Nil(t, fm.updateCalls[0].params.OwnerUserID, "must leave owner untouched when !OwnerModified")
	assert.Equal(t, []string{"tag-keep"}, fm.tagUpdateCalls[0].tags)
	processed, err := store.IsProcessed("ORD-SPLIT")
	require.NoError(t, err)
	assert.False(t, processed)
}

func TestService_LastAndProviderSelection(t *testing.T) {
	ctx := context.Background()
	store := storage.NewMockRepository()
	t1 := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)

	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "ORD-W", Provider: "walmart", TransactionID: "TXN-W", ProcessedAt: t1, Status: "success",
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "ORD-C", Provider: "costco", TransactionID: "TXN-C", ProcessedAt: t2, Status: "success",
	}))
	require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
		OrderID: "ORD-W", TransactionID: "TXN-W", OriginalCategoryID: "cat-1",
	}))
	require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
		OrderID: "ORD-C", TransactionID: "TXN-C", OriginalCategoryID: "cat-2",
	}))

	fm := &fakeMonarch{
		txns: map[string]*monarch.TransactionDetails{
			"TXN-W": {Transaction: &monarch.Transaction{ID: "TXN-W"}},
			"TXN-C": {Transaction: &monarch.Transaction{ID: "TXN-C"}},
		},
		splits: map[string][]*monarch.TransactionSplit{},
	}
	svc := &Service{Monarch: fm, Store: store}

	planAll, err := svc.Plan(ctx, Options{Last: true})
	require.NoError(t, err)
	assert.Equal(t, "ORD-C", planAll.OrderID)

	planWalmart, err := svc.Plan(ctx, Options{Last: true, Provider: "Walmart"})
	require.NoError(t, err)
	assert.Equal(t, "ORD-W", planWalmart.OrderID)
}

func TestService_ConsolidatedDeletedAndMissingAndLegacyCases(t *testing.T) {
	ctx := context.Background()

	t.Run("consolidated order warns about deleted extras and keeps consolidated amount", func(t *testing.T) {
		store := storage.NewMockRepository()
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			OrderID: "ORD-CONS", Provider: "walmart", TransactionID: "TXN-P", Status: "success",
		}))
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID: "ORD-CONS", TransactionID: "TXN-P", Role: storage.SnapshotRoleConsolidatedPrimary,
			WasConsolidated: true, WasSplit: true, OriginalAmount: -30.00, OriginalCategoryID: "cat-orig",
		}))
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID: "ORD-CONS", TransactionID: "TXN-D", Role: storage.SnapshotRoleConsolidatedDeleted,
			WasConsolidated: true, OriginalAmount: -20.00, OriginalDate: "2026-11-10", OriginalMerchantName: "WALMART",
		}))

		fm := &fakeMonarch{
			txns: map[string]*monarch.TransactionDetails{
				"TXN-P": {Transaction: &monarch.Transaction{ID: "TXN-P", Amount: -50.00}},
			},
			splits: map[string][]*monarch.TransactionSplit{
				"TXN-P": {{ID: "sp-1", Amount: -25.00}, {ID: "sp-2", Amount: -25.00}},
			},
		}
		svc := &Service{Monarch: fm, Store: store}
		plan, err := svc.Plan(ctx, Options{OrderID: "ORD-CONS"})
		require.NoError(t, err)
		require.Len(t, plan.Actions, 2)
		assert.Equal(t, ActionRestore, plan.Actions[0].Kind)
		assert.Nil(t, plan.Actions[0].UpdateParams.Amount, "must never alter consolidated transaction amount")
		assert.NotEmpty(t, plan.Actions[0].Warnings)
		assert.Equal(t, ActionCannotRestoreDeleted, plan.Actions[1].Kind)
		assert.Contains(t, plan.Actions[1].Warnings[0], "TXN-D")

		res, err := svc.Apply(ctx, plan)
		require.NoError(t, err)
		assert.Equal(t, 1, res.TransactionsRestored)
		assert.Equal(t, 1, res.TransactionsUnsplit)
		assert.True(t, res.LocalStateReset)
	})

	t.Run("legacy without snapshot unsplits when split exists and leaves unsplit untouched", func(t *testing.T) {
		store := storage.NewMockRepository()
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			OrderID: "ORD-LEG-SPLIT", Provider: "costco", TransactionID: "TXN-LS", Status: "success",
		}))
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			OrderID: "ORD-LEG-SINGLE", Provider: "costco", TransactionID: "TXN-L1", Status: "success",
		}))

		fm := &fakeMonarch{
			txns: map[string]*monarch.TransactionDetails{
				"TXN-LS": {Transaction: &monarch.Transaction{ID: "TXN-LS", Amount: -60.00}},
				"TXN-L1": {Transaction: &monarch.Transaction{ID: "TXN-L1", Amount: -20.00}},
			},
			splits: map[string][]*monarch.TransactionSplit{
				"TXN-LS": {{ID: "s1"}, {ID: "s2"}},
			},
		}
		svc := &Service{Monarch: fm, Store: store}

		planSplit, err := svc.Plan(ctx, Options{OrderID: "ORD-LEG-SPLIT"})
		require.NoError(t, err)
		assert.False(t, planSplit.HasSnapshots)
		require.Len(t, planSplit.Actions, 1)
		assert.Equal(t, ActionLegacyUnsplitOnly, planSplit.Actions[0].Kind)

		resSplit, err := svc.Apply(ctx, planSplit)
		require.NoError(t, err)
		assert.Equal(t, 1, resSplit.TransactionsUnsplit)
		assert.Equal(t, []string{"update_splits:TXN-LS"}, fm.calls)
		processed, err := store.IsProcessed("ORD-LEG-SPLIT")
		require.NoError(t, err)
		assert.False(t, processed)

		fm.calls = nil
		planSingle, err := svc.Plan(ctx, Options{OrderID: "ORD-LEG-SINGLE"})
		require.NoError(t, err)
		require.Len(t, planSingle.Actions, 1)
		assert.Equal(t, ActionLegacyNoSnapshot, planSingle.Actions[0].Kind)

		resSingle, err := svc.Apply(ctx, planSingle)
		require.NoError(t, err)
		assert.Equal(t, 0, resSingle.TransactionsRestored)
		assert.Empty(t, fm.calls)
		processed, err = store.IsProcessed("ORD-LEG-SINGLE")
		require.NoError(t, err)
		assert.False(t, processed)
	})

	t.Run("missing Monarch transaction resets local state with warning", func(t *testing.T) {
		store := storage.NewMockRepository()
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			OrderID: "ORD-MISS", Provider: "amazon", TransactionID: "TXN-GONE", Status: "success",
		}))
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID: "ORD-MISS", TransactionID: "TXN-GONE", OriginalCategoryID: "cat-1",
		}))

		fm := &fakeMonarch{
			txns:   map[string]*monarch.TransactionDetails{},
			splits: map[string][]*monarch.TransactionSplit{},
		}
		svc := &Service{Monarch: fm, Store: store}
		plan, err := svc.Plan(ctx, Options{OrderID: "ORD-MISS"})
		require.NoError(t, err)
		require.Len(t, plan.Actions, 1)
		assert.Equal(t, ActionMissingInMonarch, plan.Actions[0].Kind)

		res, err := svc.Apply(ctx, plan)
		require.NoError(t, err)
		assert.Equal(t, 0, res.TransactionsRestored)
		assert.True(t, res.LocalStateReset)
		assert.NotEmpty(t, res.Warnings)
		processed, err := store.IsProcessed("ORD-MISS")
		require.NoError(t, err)
		assert.False(t, processed)
	})
}

func TestService_ErrorsAndFailurePreservesState(t *testing.T) {
	ctx := context.Background()
	store := storage.NewMockRepository()
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "ORD-DRY", Provider: "walmart", Status: "dry-run", DryRun: true,
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "ORD-REV", Provider: "walmart", Status: "reverted",
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "ORD-FAIL", Provider: "walmart", Status: "failed",
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "ORD-OK", Provider: "walmart", TransactionID: "TXN-OK", Status: "success",
	}))
	require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
		OrderID: "ORD-OK", TransactionID: "TXN-OK", OriginalCategoryID: "cat-1",
	}))

	fm := &fakeMonarch{
		txns: map[string]*monarch.TransactionDetails{
			"TXN-OK": {Transaction: &monarch.Transaction{ID: "TXN-OK"}},
		},
		splits:    map[string][]*monarch.TransactionSplit{},
		updateErr: errors.New("monarch 500"),
	}
	svc := &Service{Monarch: fm, Store: store}

	_, err := svc.Plan(ctx, Options{})
	require.Error(t, err)
	_, err = svc.Plan(ctx, Options{OrderID: "ORD-1", Last: true})
	require.Error(t, err)
	_, err = svc.Plan(ctx, Options{OrderID: "ORD-1", Provider: "walmart"})
	require.Error(t, err)
	_, err = svc.Plan(ctx, Options{OrderID: "UNKNOWN"})
	require.Error(t, err)
	_, err = svc.Plan(ctx, Options{OrderID: "ORD-DRY"})
	require.Error(t, err)
	_, err = svc.Plan(ctx, Options{OrderID: "ORD-REV"})
	require.Error(t, err)
	_, err = svc.Plan(ctx, Options{OrderID: "ORD-FAIL"})
	require.Error(t, err)

	plan, err := svc.Plan(ctx, Options{OrderID: "ORD-OK"})
	require.NoError(t, err)
	_, err = svc.Apply(ctx, plan)
	require.Error(t, err)
	processed, err := store.IsProcessed("ORD-OK")
	require.NoError(t, err)
	assert.True(t, processed, "Monarch failure must not mark order reverted")
	snaps, err := store.GetTransactionSnapshots("ORD-OK")
	require.NoError(t, err)
	assert.Len(t, snaps, 1, "snapshot must stay active for retry after Monarch error")
}

func TestService_EdgeCasesAndApplyFailures(t *testing.T) {
	ctx := context.Background()

	t.Run("posted_replacement deduplicates against superseded pending snapshot", func(t *testing.T) {
		store := storage.NewMockRepository()
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			OrderID: "ORD-PEND", Provider: "costco", TransactionID: "TXN-POST", Status: "success",
		}))
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID: "ORD-PEND", TransactionID: "TXN-PEND", Role: storage.SnapshotRoleMatched, OriginalCategoryID: "cat-pend",
		}))
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID: "ORD-PEND", TransactionID: "TXN-POST", Role: storage.SnapshotRolePostedReplacement, OriginalCategoryID: "cat-post",
		}))

		fm := &fakeMonarch{
			txns: map[string]*monarch.TransactionDetails{
				// Pending ID redirects to posted TXN-POST
				"TXN-PEND": {Transaction: &monarch.Transaction{ID: "TXN-POST", Amount: -25.00}},
				"TXN-POST": {Transaction: &monarch.Transaction{ID: "TXN-POST", Amount: -25.00}},
			},
			splits: map[string][]*monarch.TransactionSplit{},
		}
		svc := &Service{Monarch: fm, Store: store}
		plan, err := svc.Plan(ctx, Options{OrderID: "ORD-PEND"})
		require.NoError(t, err)
		require.Len(t, plan.Actions, 1)
		assert.Equal(t, storage.SnapshotRolePostedReplacement, plan.Actions[0].Role)
		assert.Equal(t, "TXN-POST", plan.Actions[0].TargetTransactionID)
		assert.Equal(t, "cat-post", *plan.Actions[0].UpdateParams.CategoryID)
	})

	t.Run("empty OriginalCategoryID warns and leaves CategoryID nil", func(t *testing.T) {
		store := storage.NewMockRepository()
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			OrderID: "ORD-NOCAT", Provider: "costco", TransactionID: "TXN-NC", Status: "success",
		}))
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID: "ORD-NOCAT", TransactionID: "TXN-NC", OriginalNotes: "kept",
		}))
		fm := &fakeMonarch{
			txns:   map[string]*monarch.TransactionDetails{"TXN-NC": {Transaction: &monarch.Transaction{ID: "TXN-NC", Notes: "changed"}}},
			splits: map[string][]*monarch.TransactionSplit{},
		}
		svc := &Service{Monarch: fm, Store: store}
		plan, err := svc.Plan(ctx, Options{OrderID: "ORD-NOCAT"})
		require.NoError(t, err)
		require.Len(t, plan.Actions, 1)
		assert.Nil(t, plan.Actions[0].UpdateParams.CategoryID)
		assert.NotEmpty(t, plan.Actions[0].Warnings)
	})

	t.Run("legacy multi-delivery and empty transaction ID", func(t *testing.T) {
		store := storage.NewMockRepository()
		recMD := &storage.ProcessingRecord{
			OrderID: "ORD-LEG-MD", Provider: "walmart", TransactionID: "TXN-PRIM", Status: "success",
		}
		require.NoError(t, recMD.SetMultiDeliveryInfo(&storage.MultiDeliveryInfo{
			IsMultiDelivery:           true,
			OriginalTransactionIDs:    []string{"TXN-PRIM", "TXN-DEL-1"},
			ConsolidatedTransactionID: "TXN-PRIM",
		}))
		require.NoError(t, store.SaveRecord(recMD))
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			OrderID: "ORD-LEG-EMPTY", Provider: "amazon", Status: "success",
		}))

		fm := &fakeMonarch{
			txns:   map[string]*monarch.TransactionDetails{"TXN-PRIM": {Transaction: &monarch.Transaction{ID: "TXN-PRIM"}}},
			splits: map[string][]*monarch.TransactionSplit{},
		}
		svc := &Service{Monarch: fm, Store: store}

		planMD, err := svc.Plan(ctx, Options{OrderID: "ORD-LEG-MD"})
		require.NoError(t, err)
		require.Len(t, planMD.Actions, 2)
		assert.Equal(t, ActionCannotRestoreDeleted, planMD.Actions[0].Kind)
		assert.Equal(t, "TXN-DEL-1", planMD.Actions[0].TransactionID)
		assert.Equal(t, ActionLegacyNoSnapshot, planMD.Actions[1].Kind)

		planEmpty, err := svc.Plan(ctx, Options{OrderID: "ORD-LEG-EMPTY"})
		require.NoError(t, err)
		assert.Empty(t, planEmpty.Actions)
		assert.GreaterOrEqual(t, len(planEmpty.Warnings), 2)
	})

	t.Run("Plan -last errors when empty DB", func(t *testing.T) {
		store := storage.NewMockRepository()
		svc := &Service{Monarch: &fakeMonarch{}, Store: store}
		_, err := svc.Plan(ctx, Options{Last: true})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no processed orders found")
		_, err = svc.Plan(ctx, Options{Last: true, Provider: "target"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), `provider "target"`)
	})

	t.Run("Apply failure on UpdateSplits or SetTransactionTags preserves local state", func(t *testing.T) {
		store := storage.NewMockRepository()
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			OrderID: "ORD-ERR-SP", Provider: "costco", TransactionID: "TXN-ES", Status: "success",
		}))
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID: "ORD-ERR-SP", TransactionID: "TXN-ES", WasSplit: true, OriginalCategoryID: "cat-1",
		}))

		fm := &fakeMonarch{
			txns:          map[string]*monarch.TransactionDetails{"TXN-ES": {Transaction: &monarch.Transaction{ID: "TXN-ES"}}},
			splits:        map[string][]*monarch.TransactionSplit{"TXN-ES": {{ID: "s1"}}},
			updateSplitEr: errors.New("split error"),
		}
		svc := &Service{Monarch: fm, Store: store}
		plan, err := svc.Plan(ctx, Options{OrderID: "ORD-ERR-SP"})
		require.NoError(t, err)
		_, err = svc.Apply(ctx, plan)
		require.Error(t, err)
		processed, err := store.IsProcessed("ORD-ERR-SP")
		require.NoError(t, err)
		assert.True(t, processed)

		fm.updateSplitEr = nil
		fm.setTagsErr = errors.New("tags error")
		_, err = svc.Apply(ctx, plan)
		require.Error(t, err)
		processed, err = store.IsProcessed("ORD-ERR-SP")
		require.NoError(t, err)
		assert.True(t, processed)
	})

	t.Run("consolidated primary preserves migrated user tags from deleted extras", func(t *testing.T) {
		store := storage.NewMockRepository()
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			OrderID: "ORD-TAGS", Provider: "walmart", TransactionID: "TXN-P", Status: "success",
		}))
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID: "ORD-TAGS", TransactionID: "TXN-P", Role: storage.SnapshotRoleConsolidatedPrimary,
			WasConsolidated: true, OriginalCategoryID: "cat-1", OriginalTagIDs: []string{"tag-p"},
		}))
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID: "ORD-TAGS", TransactionID: "TXN-D", Role: storage.SnapshotRoleConsolidatedDeleted,
			WasConsolidated: true, OriginalTagIDs: []string{"tag-d"},
		}))

		fm := &fakeMonarch{
			txns: map[string]*monarch.TransactionDetails{
				"TXN-P": {Transaction: &monarch.Transaction{
					ID:     "TXN-P",
					Amount: -50.00,
					Tags:   []*monarch.Tag{{ID: "tag-p"}, {ID: "tag-d"}, {ID: "sync-tag"}},
				}},
			},
			splits: map[string][]*monarch.TransactionSplit{},
		}
		svc := &Service{Monarch: fm, Store: store}
		plan, err := svc.Plan(ctx, Options{OrderID: "ORD-TAGS"})
		require.NoError(t, err)
		require.Len(t, plan.Actions, 2)
		assert.Equal(t, []string{"tag-p", "tag-d"}, plan.Actions[0].TargetTagIDs)
		assert.Contains(t, plan.Actions[0].Warnings[0], "1 tag(s) from deleted charges will be preserved")
	})

	t.Run("buildRestoreChanges compares IDs cleanly and truncates UTF-8 by runes", func(t *testing.T) {
		liveTx := &monarch.Transaction{
			ID:          "TXN-DIFF",
			Category:    &monarch.TransactionCategory{ID: "cat-1", Name: "Groceries"},
			OwnedByUser: &monarch.HouseholdUser{ID: "user-1", DisplayName: "Alice"},
			Notes:       "abc",
			NeedsReview: false,
		}
		snap := storage.TransactionSnapshot{
			OriginalCategoryID:  "cat-1",
			OriginalNotes:       "abc",
			OriginalNeedsReview: false,
			OriginalOwnerUserID: "user-1",
			OwnerModified:       true,
		}
		changes := buildRestoreChanges(liveTx, nil, snap, false, nil)
		assert.Empty(t, changes, "matching IDs must not emit spurious Owner or Category diff")

		utf8Note := "日本語テスト文字列が長すぎる場合にマルチバイト文字が途中で切れないことの確認用テキストですabcdefghijklmnopqrstuvwxyz"
		quoted := quoteOrEmpty(utf8Note)
		assert.True(t, len([]rune(quoted)) < len([]rune(utf8Note)))
		assert.Contains(t, quoted, "...")
	})

	t.Run("shared MonarchAdapter handles nil client, nil tags, and no write retries", func(t *testing.T) {
		adapter := clients.NewMonarchAdapter(nil, clients.MonarchAdapterOptions{})
		_, err := adapter.GetTransaction(ctx, "1")
		require.Error(t, err)
		_, err = adapter.GetSplits(ctx, "1")
		require.Error(t, err)
		require.Error(t, adapter.UpdateTransaction(ctx, "1", &monarch.UpdateTransactionParams{}))
		require.Error(t, adapter.UpdateSplits(ctx, "1", nil))
		require.NoError(t, adapter.SetTransactionTags(ctx, "1"))

		// Verify undo's MonarchAdapter wiring does not silently retry failed writes
		// and passes a non-nil empty tag slice when clearing tags.
		var gotTagSlice []string
		tagCalls := 0
		retryableErr := monarch.WrapError(monarch.ErrServerError, "SERVER_ERROR", "server error: 502 (Bad Gateway)")
		tagAdapter := clients.NewMonarchAdapter(&monarch.Client{
			Tags: &undoStubTagService{
				setFn: func(_ context.Context, _ string, tagIDs ...string) error {
					tagCalls++
					gotTagSlice = tagIDs
					return retryableErr
				},
			},
		}, clients.MonarchAdapterOptions{})

		err = tagAdapter.SetTransactionTags(ctx, "txn-undo")
		require.ErrorIs(t, err, monarch.ErrServerError)
		assert.Equal(t, 1, tagCalls, "undo must not expand write retries")
		assert.NotNil(t, gotTagSlice, "nil tags must be normalized to non-nil empty slice")
		assert.Empty(t, gotTagSlice)
	})
}

type undoStubTagService struct {
	setFn func(ctx context.Context, id string, tagIDs ...string) error
}

func (s *undoStubTagService) List(context.Context) ([]*monarch.Tag, error) { return nil, nil }
func (s *undoStubTagService) Create(context.Context, string, string) (*monarch.Tag, error) {
	return nil, nil
}
func (s *undoStubTagService) SetTransactionTags(ctx context.Context, id string, tagIDs ...string) error {
	return s.setFn(ctx, id, tagIDs...)
}

type failingSnapshotStore struct {
	*storage.MockRepository
	getRecordErr    error
	getSnapshotsErr error
}

func (f *failingSnapshotStore) GetRecord(orderID string) (*storage.ProcessingRecord, error) {
	if f.getRecordErr != nil {
		return nil, f.getRecordErr
	}
	return f.MockRepository.GetRecord(orderID)
}

func (f *failingSnapshotStore) GetTransactionSnapshots(orderID string) ([]storage.TransactionSnapshot, error) {
	if f.getSnapshotsErr != nil {
		return nil, f.getSnapshotsErr
	}
	return f.MockRepository.GetTransactionSnapshots(orderID)
}

func TestService_SentinelErrors(t *testing.T) {
	ctx := context.Background()
	store := storage.NewMockRepository()
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "ORD-DRY", Provider: "walmart", Status: "dry-run", DryRun: true, ProcessedAt: now,
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "ORD-REVERTED", Provider: "walmart", Status: "reverted", ProcessedAt: now,
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "ORD-FAILED", Provider: "walmart", Status: "failed", ProcessedAt: now,
	}))

	svc := &Service{Monarch: &fakeMonarch{}, Store: store}

	t.Run("ErrInvalidOptions on malformed Plan and Apply inputs", func(t *testing.T) {
		for _, opts := range []Options{
			{},
			{OrderID: "   "},
			{OrderID: "ORD-1", Last: true},
			{OrderID: "ORD-1", Provider: "walmart"},
		} {
			_, err := svc.Plan(ctx, opts)
			require.ErrorIs(t, err, ErrInvalidOptions, "opts=%+v", opts)
		}

		_, err := svc.Apply(ctx, nil)
		require.ErrorIs(t, err, ErrInvalidOptions)
		_, err = svc.Apply(ctx, &Plan{OrderID: "   "})
		require.ErrorIs(t, err, ErrInvalidOptions)
	})

	t.Run("ErrOrderNotFound on missing order ID and empty -last", func(t *testing.T) {
		_, err := svc.Plan(ctx, Options{OrderID: "ORD-MISSING"})
		require.ErrorIs(t, err, ErrOrderNotFound)

		_, err = svc.Plan(ctx, Options{Last: true})
		require.ErrorIs(t, err, ErrOrderNotFound)

		_, err = svc.Plan(ctx, Options{Last: true, Provider: "costco"})
		require.ErrorIs(t, err, ErrOrderNotFound)
	})

	t.Run("ErrNotRevertible and ErrAlreadyReverted on non-revertible statuses", func(t *testing.T) {
		_, err := svc.Plan(ctx, Options{OrderID: "ORD-DRY"})
		require.ErrorIs(t, err, ErrNotRevertible)
		assert.NotErrorIs(t, err, ErrAlreadyReverted)

		_, err = svc.Plan(ctx, Options{OrderID: "ORD-FAILED"})
		require.ErrorIs(t, err, ErrNotRevertible)

		_, err = svc.Plan(ctx, Options{OrderID: "ORD-REVERTED"})
		require.ErrorIs(t, err, ErrAlreadyReverted)
		assert.NotErrorIs(t, err, ErrNotRevertible)
	})
}

func TestService_Snapshots(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	t.Run("works offline without Monarch for regular, legacy, and non-revertible orders", func(t *testing.T) {
		store := storage.NewMockRepository()
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			OrderID: "ORD-SNAP", Provider: "costco", TransactionID: "TXN-1", Status: "success", ProcessedAt: now,
		}))
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID:              "ORD-SNAP",
			TransactionID:        "TXN-1",
			Role:                 storage.SnapshotRoleMatched,
			WasSplit:             true,
			OriginalAmount:       -45.00,
			OriginalDate:         "2026-11-20",
			OriginalMerchantName: "COSTCO",
			OriginalCategoryID:   "cat-uncat",
			OriginalCategoryName: "Uncategorized",
			OriginalNotes:        "before",
			OriginalNeedsReview:  true,
			OriginalTagIDs:       []string{"tag-1"},
			OwnerModified:        true,
			CapturedAt:           now,
		}))
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			OrderID: "ORD-LEGACY", Provider: "walmart", TransactionID: "TXN-2", Status: "provisional", ProcessedAt: now,
		}))
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			OrderID: "ORD-REVERTED", Provider: "target", TransactionID: "TXN-3", Status: "reverted", ProcessedAt: now,
		}))

		svc := &Service{Store: store} // Monarch intentionally nil

		got, err := svc.Snapshots("ORD-SNAP")
		require.NoError(t, err)
		assert.Equal(t, "ORD-SNAP", got.OrderID)
		assert.Equal(t, "ORD-SNAP", got.SnapshotOrderID)
		assert.Empty(t, got.RelatedOrderIDs)
		assert.Equal(t, "costco", got.Provider)
		assert.Equal(t, "success", got.Status)
		assert.True(t, got.Revertible)
		assert.True(t, got.HasSnapshots)
		require.Len(t, got.Snapshots, 1)
		assert.Equal(t, "TXN-1", got.Snapshots[0].TransactionID)
		assert.Equal(t, []string{"tag-1"}, got.Snapshots[0].OriginalTagIDs)

		legacy, err := svc.Snapshots("ORD-LEGACY")
		require.NoError(t, err)
		assert.True(t, legacy.Revertible)
		assert.False(t, legacy.HasSnapshots)
		assert.NotNil(t, legacy.Snapshots)
		assert.Empty(t, legacy.Snapshots)

		reverted, err := svc.Snapshots("ORD-REVERTED")
		require.NoError(t, err)
		assert.False(t, reverted.Revertible)
		assert.False(t, reverted.HasSnapshots)
	})

	t.Run("resolves Amazon refund-group snapshots stored under refund_group_id", func(t *testing.T) {
		store := storage.NewMockRepository()
		const groupID = "amazon-refund-group:111-1+111-2"
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			OrderID:              "111-1",
			Provider:             "amazon",
			TransactionID:        "TXN-REF-1",
			Status:               "success",
			ProcessedAt:          now,
			MatchDiagnosticsJSON: `{"refund_group_id":"amazon-refund-group:111-1+111-2","member_order_ids":["111-1","111-2"]}`,
		}))
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID:              groupID,
			TransactionID:        "TXN-REF-1",
			Role:                 storage.SnapshotRoleRefund,
			OriginalAmount:       25.00,
			OriginalMerchantName: "Amazon",
			OriginalCategoryID:   "cat-shop",
			OriginalCategoryName: "Shopping",
			CapturedAt:           now,
		}))

		svc := &Service{Store: store}
		got, err := svc.Snapshots("111-1")
		require.NoError(t, err)
		assert.Equal(t, "111-1", got.OrderID)
		assert.Equal(t, groupID, got.SnapshotOrderID)
		assert.Equal(t, []string{"111-1", "111-2"}, got.RelatedOrderIDs)
		assert.True(t, got.Revertible)
		assert.True(t, got.HasSnapshots)
		require.Len(t, got.Snapshots, 1)
		assert.Equal(t, "TXN-REF-1", got.Snapshots[0].TransactionID)
		assert.Equal(t, storage.SnapshotRoleRefund, got.Snapshots[0].Role)
	})

	t.Run("returns sentinel and storage errors appropriately", func(t *testing.T) {
		var nilSvc *Service
		_, err := nilSvc.Snapshots("ORD-1")
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrOrderNotFound)

		store := storage.NewMockRepository()
		svc := &Service{Store: store}
		_, err = svc.Snapshots("   ")
		require.ErrorIs(t, err, ErrInvalidOptions)

		_, err = svc.Snapshots("ORD-MISSING")
		require.ErrorIs(t, err, ErrOrderNotFound)

		dbErr := errors.New("sqlite busy")
		failRec := &Service{Store: &failingSnapshotStore{MockRepository: store, getRecordErr: dbErr}}
		_, err = failRec.Snapshots("ORD-1")
		require.ErrorIs(t, err, dbErr)
		assert.NotErrorIs(t, err, ErrOrderNotFound)

		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{OrderID: "ORD-1", Provider: "walmart", Status: "success"}))
		failSnap := &Service{Store: &failingSnapshotStore{MockRepository: store, getSnapshotsErr: dbErr}}
		_, err = failSnap.Snapshots("ORD-1")
		require.ErrorIs(t, err, dbErr)
	})

	t.Run("NewService wires nil Monarch for offline Snapshots and MonarchAdapter when non-nil", func(t *testing.T) {
		store := storage.NewMockRepository()
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{OrderID: "ORD-NEW", Provider: "costco", Status: "success"}))

		offlineSvc := NewService(nil, store, nil)
		assert.Nil(t, offlineSvc.Monarch)
		snap, err := offlineSvc.Snapshots("ORD-NEW")
		require.NoError(t, err)
		assert.Equal(t, "ORD-NEW", snap.OrderID)

		liveSvc := NewService(&monarch.Client{}, store, nil)
		assert.NotNil(t, liveSvc.Monarch)
		assert.Equal(t, store, liveSvc.Store)
	})
}

func TestService_RefundOnlyPendingAndFailedUndo(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)

	for _, status := range []string{"pending", "failed"} {
		t.Run(status+" order with active refund row is revertible and restores only refund", func(t *testing.T) {
			ctx := context.Background()
			store := storage.NewMockRepository()
			runID, err := store.StartSyncRun("walmart", 14, false)
			require.NoError(t, err)
			txnID := ""
			if status == "failed" {
				txnID = "TXN-PURCH-STALE"
			}
			require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
				OrderID:       "WM-" + status,
				Provider:      "walmart",
				Status:        status,
				TransactionID: txnID,
				OrderDate:     now,
				ProcessedAt:   now,
			}))
			require.NoError(t, store.ReplaceOrderTransactions("WM-"+status, []storage.OrderTransaction{
				{RunID: runID, OrderID: "WM-" + status, TransactionID: "TXN-REF", Role: storage.OrderTransactionRoleRefund, Amount: 15.00},
			}))
			require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
				RunID:                runID,
				OrderID:              "WM-" + status,
				TransactionID:        "TXN-REF",
				Role:                 storage.SnapshotRoleRefund,
				OriginalAmount:       15.00,
				OriginalDate:         "2026-12-10",
				OriginalMerchantName: "Walmart",
				OriginalCategoryID:   "cat-uncat",
				OriginalCategoryName: "Uncategorized",
				OriginalNotes:        "orig-refund",
				CapturedAt:           now,
			}))
			require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
				RunID:                runID,
				OrderID:              "WM-" + status,
				TransactionID:        "TXN-PURCH-STALE",
				Role:                 storage.SnapshotRoleMatched,
				OriginalAmount:       -50.00,
				OriginalDate:         "2026-12-10",
				OriginalMerchantName: "Walmart",
				OriginalCategoryID:   "cat-uncat",
				OriginalCategoryName: "Uncategorized",
				CapturedAt:           now,
			}))

			fm := &fakeMonarch{
				txns: map[string]*monarch.TransactionDetails{
					"TXN-REF": {
						Transaction: &monarch.Transaction{
							ID:       "TXN-REF",
							Amount:   15.00,
							Date:     monarch.Date{Time: now},
							Merchant: &monarch.Merchant{Name: "Walmart"},
							Category: &monarch.TransactionCategory{ID: "cat-home", Name: "Home"},
							Notes:    "Kettle",
						},
					},
					"TXN-PURCH-STALE": {
						Transaction: &monarch.Transaction{
							ID:       "TXN-PURCH-STALE",
							Amount:   -50.00,
							Date:     monarch.Date{Time: now},
							Merchant: &monarch.Merchant{Name: "Walmart"},
							Category: &monarch.TransactionCategory{ID: "cat-home", Name: "Home"},
						},
					},
				},
				splits: map[string][]*monarch.TransactionSplit{},
			}
			svc := &Service{Monarch: fm, Store: store}

			snaps, err := svc.Snapshots("WM-" + status)
			require.NoError(t, err)
			assert.True(t, snaps.Revertible)
			require.Len(t, snaps.Snapshots, 1)
			assert.Equal(t, "TXN-REF", snaps.Snapshots[0].TransactionID)

			plan, err := svc.Plan(ctx, Options{OrderID: "WM-" + status})
			require.NoError(t, err)
			require.Len(t, plan.Actions, 1)
			assert.Equal(t, "TXN-REF", plan.Actions[0].TransactionID)
			assert.Equal(t, ActionRestore, plan.Actions[0].Kind)
			require.Len(t, plan.Warnings, 1)
			assert.Contains(t, plan.Warnings[0], "TXN-PURCH-STALE")
			assert.Contains(t, plan.Warnings[0], "preserved")

			applyRes, err := svc.Apply(ctx, plan)
			require.NoError(t, err)
			assert.Equal(t, 1, applyRes.TransactionsRestored)
			assert.True(t, applyRes.LocalStateReset)
			assert.Equal(t, []string{"update:TXN-REF"}, fm.calls)
			assert.Equal(t, plan.Warnings, applyRes.Warnings)

			rec, err := store.GetRecord("WM-" + status)
			require.NoError(t, err)
			require.NotNil(t, rec)
			assert.Equal(t, "reverted", rec.Status)
			activeSnaps, err := store.GetTransactionSnapshots("WM-" + status)
			require.NoError(t, err)
			require.Len(t, activeSnaps, 1)
			assert.Equal(t, "TXN-PURCH-STALE", activeSnaps[0].TransactionID)
			claims, err := store.TransactionClaims()
			require.NoError(t, err)
			assert.Empty(t, claims)
		})
	}

	t.Run("pending order without active refund row stays ErrNotRevertible", func(t *testing.T) {
		store := storage.NewMockRepository()
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			OrderID: "WM-PEND-EMPTY", Provider: "walmart", Status: "pending", ProcessedAt: now,
		}))
		svc := &Service{Monarch: &fakeMonarch{}, Store: store}
		snaps, err := svc.Snapshots("WM-PEND-EMPTY")
		require.NoError(t, err)
		assert.False(t, snaps.Revertible)
		_, err = svc.Plan(context.Background(), Options{OrderID: "WM-PEND-EMPTY"})
		require.ErrorIs(t, err, ErrNotRevertible)
	})

	t.Run("failed order with unfinished merge stays ErrNotRevertible even with refund row", func(t *testing.T) {
		store := storage.NewMockRepository()
		runID, err := store.StartSyncRun("walmart", 14, false)
		require.NoError(t, err)
		rec := &storage.ProcessingRecord{
			OrderID: "WM-MERGE-FAIL", Provider: "walmart", Status: "failed", ProcessedAt: now,
		}
		require.NoError(t, rec.SetMultiDeliveryInfo(&storage.MultiDeliveryInfo{
			IsMultiDelivery:           true,
			UnfinishedMerge:           true,
			ConsolidatedTransactionID: "TXN-MERGED",
			UndeletedTransactionIDs:   []string{"TXN-EXTRA"},
		}))
		require.NoError(t, store.SaveRecord(rec))
		require.NoError(t, store.ReplaceOrderTransactions("WM-MERGE-FAIL", []storage.OrderTransaction{
			{RunID: runID, OrderID: "WM-MERGE-FAIL", TransactionID: "TXN-REF", Role: storage.OrderTransactionRoleRefund, Amount: 15.00},
		}))
		svc := &Service{Monarch: &fakeMonarch{}, Store: store}
		snaps, err := svc.Snapshots("WM-MERGE-FAIL")
		require.NoError(t, err)
		assert.False(t, snaps.Revertible)
		_, err = svc.Plan(context.Background(), Options{OrderID: "WM-MERGE-FAIL"})
		require.ErrorIs(t, err, ErrNotRevertible)
	})

	t.Run("failed mixed order warns about un-reverted purchase snapshot with write intent and preserves it across resync", func(t *testing.T) {
		ctx := context.Background()
		store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
		require.NoError(t, err)
		defer func() { _ = store.Close() }()

		run1, err := store.StartSyncRun("walmart", 14, false)
		require.NoError(t, err)
		run2, err := store.StartSyncRun("walmart", 14, false)
		require.NoError(t, err)
		run3, err := store.StartSyncRun("walmart", 14, false)
		require.NoError(t, err)

		const orderID = "WM-MIXED-INTENT"
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			RunID:       run2,
			OrderID:     orderID,
			Provider:    "walmart",
			Status:      "failed",
			OrderDate:   now,
			ProcessedAt: now,
		}))
		require.NoError(t, store.ReplaceOrderTransactions(orderID, []storage.OrderTransaction{
			{RunID: run1, OrderID: orderID, TransactionID: "TXN-REF", Role: storage.OrderTransactionRoleRefund, Amount: 15.00},
		}))
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			RunID:                run1,
			OrderID:              orderID,
			TransactionID:        "TXN-REF",
			Role:                 storage.SnapshotRoleRefund,
			OriginalAmount:       15.00,
			OriginalDate:         "2026-12-10",
			OriginalMerchantName: "Walmart",
			OriginalCategoryID:   "cat-uncat",
			OriginalCategoryName: "Uncategorized",
			OriginalNotes:        "orig-refund",
			CapturedAt:           now,
		}))
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			RunID:                run2,
			OrderID:              orderID,
			TransactionID:        "TXN-PURCH",
			Role:                 storage.SnapshotRoleMatched,
			OriginalAmount:       -50.00,
			OriginalDate:         "2026-12-10",
			OriginalMerchantName: "Walmart",
			OriginalCategoryID:   "cat-uncat",
			OriginalCategoryName: "Uncategorized",
			OriginalNotes:        "orig-purchase",
			CapturedAt:           now,
		}))
		require.NoError(t, store.LogAPICall(&storage.APICall{
			RunID:         run2,
			OrderID:       orderID,
			TransactionID: "TXN-PURCH",
			Method:        "Transactions.Update",
			Phase:         "intent",
		}))

		fm := &fakeMonarch{
			txns: map[string]*monarch.TransactionDetails{
				"TXN-REF": {
					Transaction: &monarch.Transaction{
						ID:       "TXN-REF",
						Amount:   15.00,
						Date:     monarch.Date{Time: now},
						Merchant: &monarch.Merchant{Name: "Walmart"},
						Category: &monarch.TransactionCategory{ID: "cat-home", Name: "Home"},
						Notes:    "Kettle",
					},
				},
			},
			splits: map[string][]*monarch.TransactionSplit{},
		}
		svc := &Service{Monarch: fm, Store: store}

		plan, err := svc.Plan(ctx, Options{OrderID: orderID})
		require.NoError(t, err)
		require.Len(t, plan.Actions, 1)
		assert.Equal(t, "TXN-REF", plan.Actions[0].TransactionID)
		require.NotEmpty(t, plan.Warnings)
		assert.Contains(t, plan.Warnings[0], "TXN-PURCH")
		assert.Contains(t, plan.Warnings[0], "write intent")
		assert.Contains(t, plan.Warnings[0], "preserved")

		applyRes, err := svc.Apply(ctx, plan)
		require.NoError(t, err)
		assert.Equal(t, 1, applyRes.TransactionsRestored)
		assert.Equal(t, []string{"update:TXN-REF"}, fm.calls)
		assert.Equal(t, plan.Warnings, applyRes.Warnings)

		activeSnaps, err := store.GetTransactionSnapshots(orderID)
		require.NoError(t, err)
		require.Len(t, activeSnaps, 1, "un-reverted purchase snapshot must remain active")
		assert.Equal(t, "TXN-PURCH", activeSnaps[0].TransactionID)
		assert.Equal(t, "cat-uncat", activeSnaps[0].OriginalCategoryID)
		assert.Equal(t, "orig-purchase", activeSnaps[0].OriginalNotes)

		// Next sync sees TXN-PURCH already mutated in Monarch; the preserved
		// snapshot + logged write intent must keep Run 2's original values.
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			RunID:                run3,
			OrderID:              orderID,
			TransactionID:        "TXN-PURCH",
			Role:                 storage.SnapshotRoleMatched,
			OriginalAmount:       -50.00,
			OriginalDate:         "2026-12-10",
			OriginalMerchantName: "Walmart",
			OriginalCategoryID:   "cat-home",
			OriginalCategoryName: "Home",
			OriginalNotes:        "Blender",
			CapturedAt:           now.Add(time.Hour),
		}))
		afterResync, err := store.GetTransactionSnapshots(orderID)
		require.NoError(t, err)
		require.Len(t, afterResync, 1)
		assert.Equal(t, "cat-uncat", afterResync[0].OriginalCategoryID)
		assert.Equal(t, "orig-purchase", afterResync[0].OriginalNotes)
	})
}
