package handlers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMergeTagIDs_PreservesAndDeduplicates(t *testing.T) {
	existing := []*monarch.Tag{
		nil,
		{ID: "  tag-user-1  ", Name: "Vacation"},
		{ID: "", Name: "Invalid"},
		{ID: "tag-user-2", Name: "Reimbursable"},
		{ID: "tag-user-1", Name: "Duplicate"},
	}

	merged, changed := MergeTagIDs(existing, "  tag-sync  ", "", "tag-user-2")
	assert.True(t, changed)
	assert.Equal(t, []string{"tag-user-1", "tag-user-2", "tag-sync"}, merged)

	// Already contains sync tag -> changed=false
	mergedSame, changedSame := MergeTagIDs(existing, "tag-user-1")
	assert.False(t, changedSame)
	assert.Equal(t, []string{"tag-user-1", "tag-user-2"}, mergedSame)

	// Empty sync tag -> changed=false
	mergedNoAdd, changedNoAdd := MergeTagIDs(existing, "")
	assert.False(t, changedNoAdd)
	assert.Equal(t, []string{"tag-user-1", "tag-user-2"}, mergedNoAdd)
}

func TestMergeTags_AcrossTransactions(t *testing.T) {
	tx1 := &monarch.Transaction{
		ID:   "tx-1",
		Tags: []*monarch.Tag{nil, {ID: "t1", Name: "One"}, {ID: "", Name: "Empty"}},
	}
	tx2 := &monarch.Transaction{
		ID:   "tx-2",
		Tags: []*monarch.Tag{{ID: "t1", Name: "One"}, {ID: "t2", Name: "Two"}},
	}

	got := MergeTags(nil, tx1, tx2)
	require.Len(t, got, 2)
	assert.Equal(t, "t1", got[0].ID)
	assert.Equal(t, "t2", got[1].ID)

	// Mutating returned slice elements must not mutate source transaction tags
	got[0].Name = "Changed"
	assert.Equal(t, "One", tx1.Tags[1].Name)

	assert.Nil(t, MergeTags(nil, &monarch.Transaction{ID: "empty"}))
}

func TestShouldReviewOrder(t *testing.T) {
	confident := []categorizer.ItemCategorization{
		{ItemName: "Milk", CategoryID: "groc", Confidence: 0.92, Source: categorizer.SourceLLM},
	}
	lowConf := []categorizer.ItemCategorization{
		{ItemName: "Mystery", CategoryID: "misc", Confidence: 0.60, Source: categorizer.SourceLLM},
	}

	assert.False(t, ShouldReviewOrder(confident, true, SyncMetadataConfig{}))
	assert.True(t, ShouldReviewOrder(lowConf, true, SyncMetadataConfig{}))
	assert.True(t, ShouldReviewOrder(confident, false, SyncMetadataConfig{}))

	disabled := false
	assert.False(t, ShouldReviewOrder(lowConf, false, SyncMetadataConfig{ReviewLowConfidence: &disabled}))

	// Custom ReviewThreshold overrides default 0.75
	assert.False(t, ShouldReviewOrder(lowConf, true, SyncMetadataConfig{ReviewThreshold: 0.46}))
	assert.True(t, ShouldReviewOrder(lowConf, true, SyncMetadataConfig{ReviewThreshold: 0.70}))
}

func TestApplySingleTransaction_PreservesTagsAndSkipsNoopTagWrite(t *testing.T) {
	ctx := context.Background()
	catID := "cat-groc"
	notes := "Groceries:\n- Milk $5.00"

	t.Run("merges sync tag with existing user tags", func(t *testing.T) {
		mc := &simpleTestMonarch{}
		tx := &monarch.Transaction{
			ID:   "txn-1",
			Tags: []*monarch.Tag{{ID: "user-tag-1"}, {ID: "user-tag-2"}},
		}
		err := ApplySingleTransaction(
			ctx, mc, tx,
			&monarch.UpdateTransactionParams{CategoryID: &catID, Notes: &notes},
			false,
			SyncMetadataConfig{SyncTagID: "sync-tag"},
			nil, "ORD-1",
		)
		require.NoError(t, err)
		require.NotNil(t, mc.lastUpdateParams.NeedsReview)
		assert.False(t, *mc.lastUpdateParams.NeedsReview)
		assert.Equal(t, []string{"user-tag-1", "user-tag-2", "sync-tag"}, mc.tagsByTxnID["txn-1"])
	})

	t.Run("skips SetTransactionTags when sync tag is already present", func(t *testing.T) {
		mc := &simpleTestMonarch{}
		tx := &monarch.Transaction{
			ID:   "txn-2",
			Tags: []*monarch.Tag{{ID: "user-tag-1"}, {ID: "sync-tag"}},
		}
		err := ApplySingleTransaction(
			ctx, mc, tx,
			&monarch.UpdateTransactionParams{CategoryID: &catID, Notes: &notes},
			true,
			SyncMetadataConfig{SyncTagID: "sync-tag"},
			nil, "ORD-2",
		)
		require.NoError(t, err)
		require.NotNil(t, mc.lastUpdateParams.NeedsReview)
		assert.True(t, *mc.lastUpdateParams.NeedsReview)
		assert.Empty(t, mc.tagsByTxnID)
	})

	t.Run("logs warning and returns error when SetTransactionTags errors", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
		tagErr := errors.New("tag api down")
		mc := &simpleTestMonarch{setTagsErr: tagErr}
		tx := &monarch.Transaction{ID: "txn-3"}

		err := ApplySingleTransaction(
			ctx, mc, tx,
			&monarch.UpdateTransactionParams{CategoryID: &catID, Notes: &notes},
			false,
			SyncMetadataConfig{SyncTagID: "sync-tag"},
			logger, "ORD-3",
		)
		require.ErrorIs(t, err, tagErr)
		assert.Contains(t, logBuf.String(), "Failed to apply sync tag")
	})
}

func TestApplySplitTransaction_ParentAndChildrenMetadata(t *testing.T) {
	ctx := context.Background()
	splits := []*monarch.TransactionSplit{
		{CategoryID: "groc", Amount: -20.00},
		{CategoryID: "home", Amount: -10.00},
	}

	t.Run("confident split with no tags skips GetSplits and marks parent reviewed", func(t *testing.T) {
		mc := &simpleTestMonarch{
			getSplitsErr: errors.New("should not call GetSplits"),
		}
		tx := &monarch.Transaction{ID: "parent-1"}

		err := ApplySplitTransaction(ctx, mc, tx, splits, false, SyncMetadataConfig{}, nil, "ORD-1")
		require.NoError(t, err)
		assert.True(t, mc.updateSplitsCaled)
		require.Len(t, mc.updateCalls, 1)
		assert.Equal(t, "parent-1", mc.updateCalls[0].id)
		assert.False(t, *mc.updateCalls[0].params.NeedsReview)
		assert.Empty(t, mc.tagsByTxnID)
	})

	t.Run("preserves existing user tags onto split children and adds sync tag to parent and children", func(t *testing.T) {
		mc := &simpleTestMonarch{
			splitsByTxnID: map[string][]*monarch.TransactionSplit{
				"parent-2": {
					nil,
					{ID: ""},
					{ID: "child-a", CategoryID: "groc", Amount: -20.00},
					{ID: "child-b", CategoryID: "home", Amount: -10.00},
				},
			},
		}
		tx := &monarch.Transaction{
			ID:   "parent-2",
			Tags: []*monarch.Tag{{ID: "user-tag"}},
		}

		err := ApplySplitTransaction(ctx, mc, tx, splits, false, SyncMetadataConfig{SyncTagID: "sync-tag"}, nil, "ORD-2")
		require.NoError(t, err)
		assert.Equal(t, []string{"user-tag", "sync-tag"}, mc.tagsByTxnID["parent-2"])
		assert.Equal(t, []string{"user-tag", "sync-tag"}, mc.tagsByTxnID["child-a"])
		assert.Equal(t, []string{"user-tag", "sync-tag"}, mc.tagsByTxnID["child-b"])
		// Confident -> only parent updated with NeedsReview=false (children already default to NeedsReview=false on split)
		require.Len(t, mc.updateCalls, 1)
		assert.Equal(t, "parent-2", mc.updateCalls[0].id)
	})

	t.Run("preserves pre-existing user tags onto split children even when sync_tag is disabled", func(t *testing.T) {
		mc := &simpleTestMonarch{
			splitsByTxnID: map[string][]*monarch.TransactionSplit{
				"parent-user-only": {
					{ID: "child-1", CategoryID: "groc", Amount: -20.00},
				},
			},
		}
		tx := &monarch.Transaction{
			ID:   "parent-user-only",
			Tags: []*monarch.Tag{{ID: "user-vacation"}},
		}

		err := ApplySplitTransaction(ctx, mc, tx, splits, false, SyncMetadataConfig{}, nil, "ORD-USER-TAG")
		require.NoError(t, err)
		assert.NotContains(t, mc.tagsByTxnID, "parent-user-only", "parent already has user-vacation")
		assert.Equal(t, []string{"user-vacation"}, mc.tagsByTxnID["child-1"])
	})

	t.Run("warns and returns joined errors when GetSplits or secondary updates fail after UpdateSplits succeeds", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
		getSplitsErr := errors.New("get splits failed")
		setTagsErr := errors.New("set tags failed")
		mc := &simpleTestMonarch{
			getSplitsErr: getSplitsErr,
			setTagsErr:   setTagsErr,
		}
		tx := &monarch.Transaction{ID: "parent-err"}

		err := ApplySplitTransaction(ctx, mc, tx, splits, true, SyncMetadataConfig{SyncTagID: "sync-tag"}, logger, "ORD-ERR")
		require.ErrorIs(t, err, setTagsErr)
		require.ErrorIs(t, err, getSplitsErr)
		assert.Contains(t, logBuf.String(), "Failed to apply sync tag to split parent transaction")
		assert.Contains(t, logBuf.String(), "Failed to load split children for metadata sync")
	})

	t.Run("joins parent and all child metadata errors without short-circuiting", func(t *testing.T) {
		parentUpdateErr := errors.New("parent update failed")
		parentTagErr := errors.New("parent tag failed")
		child1UpdateErr := errors.New("child-1 update failed")
		child1TagErr := errors.New("child-1 tag failed")
		child2UpdateErr := errors.New("child-2 update failed")
		child2TagErr := errors.New("child-2 tag failed")
		mc := &simpleTestMonarch{
			updateErrByID: map[string]error{
				"parent-all": parentUpdateErr,
				"child-1":    child1UpdateErr,
				"child-2":    child2UpdateErr,
			},
			setTagsErrByID: map[string]error{
				"parent-all": parentTagErr,
				"child-1":    child1TagErr,
				"child-2":    child2TagErr,
			},
			splitsByTxnID: map[string][]*monarch.TransactionSplit{
				"parent-all": {
					{ID: "child-1"},
					{ID: "child-2"},
				},
			},
		}
		tx := &monarch.Transaction{ID: "parent-all"}

		err := ApplySplitTransaction(ctx, mc, tx, splits, true, SyncMetadataConfig{SyncTagID: "sync-tag"}, nil, "ORD-ALL")
		require.ErrorIs(t, err, parentUpdateErr)
		require.ErrorIs(t, err, parentTagErr)
		require.ErrorIs(t, err, child1UpdateErr)
		require.ErrorIs(t, err, child1TagErr)
		require.ErrorIs(t, err, child2UpdateErr)
		require.ErrorIs(t, err, child2TagErr)
		assert.Len(t, mc.updateCalls, 3, "parent and both children must be attempted")
	})

	t.Run("returns parent metadata error even when GetSplits is skipped", func(t *testing.T) {
		parentErr := errors.New("parent review update failed")
		mc := &simpleTestMonarch{
			updateErr:    parentErr,
			getSplitsErr: errors.New("should not call GetSplits"),
		}
		tx := &monarch.Transaction{ID: "parent-no-children"}

		err := ApplySplitTransaction(ctx, mc, tx, splits, false, SyncMetadataConfig{}, nil, "ORD-PARENT-ONLY")
		require.ErrorIs(t, err, parentErr)
	})
}

func TestOwnerMatchesAndApplication(t *testing.T) {
	user1 := "user-1"
	shared := ""
	assert.True(t, OwnerMatches(&monarch.HouseholdUser{ID: "user-1"}, nil))
	assert.True(t, OwnerMatches(&monarch.HouseholdUser{ID: "user-1"}, &user1))
	assert.False(t, OwnerMatches(&monarch.HouseholdUser{ID: "user-2"}, &user1))
	assert.False(t, OwnerMatches(nil, &user1))
	assert.True(t, OwnerMatches(nil, &shared))
	assert.False(t, OwnerMatches(&monarch.HouseholdUser{ID: "user-1"}, &shared))

	t.Run("ApplySingleTransaction sets OwnerUserID for user and Shared", func(t *testing.T) {
		ctx := context.Background()
		catID := "cat-1"
		mc := &simpleTestMonarch{}
		tx := &monarch.Transaction{ID: "txn-single"}

		err := ApplySingleTransaction(ctx, mc, tx, &monarch.UpdateTransactionParams{CategoryID: &catID}, false, SyncMetadataConfig{OwnerUserID: &user1}, nil, "ORD-1")
		require.NoError(t, err)
		require.NotNil(t, mc.lastUpdateParams.OwnerUserID)
		assert.Equal(t, "user-1", *mc.lastUpdateParams.OwnerUserID)

		err = ApplySingleTransaction(ctx, mc, tx, &monarch.UpdateTransactionParams{CategoryID: &catID}, false, SyncMetadataConfig{OwnerUserID: &shared}, nil, "ORD-2")
		require.NoError(t, err)
		require.NotNil(t, mc.lastUpdateParams.OwnerUserID)
		assert.Equal(t, "", *mc.lastUpdateParams.OwnerUserID)
	})

	t.Run("ApplySplitTransaction sets OwnerUserID on splits, parent, and mismatched children without mutating input", func(t *testing.T) {
		ctx := context.Background()
		origSplits := []*monarch.TransactionSplit{
			{CategoryID: "groc", Amount: -20.00},
			{CategoryID: "home", Amount: -10.00},
		}
		mc := &simpleTestMonarch{
			splitsByTxnID: map[string][]*monarch.TransactionSplit{
				"parent-own": {
					{ID: "child-ok", OwnedByUser: &monarch.HouseholdUser{ID: "user-1"}},
					{ID: "child-fix", OwnedByUser: nil},
				},
			},
		}
		tx := &monarch.Transaction{ID: "parent-own"}

		err := ApplySplitTransaction(ctx, mc, tx, origSplits, false, SyncMetadataConfig{OwnerUserID: &user1}, nil, "ORD-OWN")
		require.NoError(t, err)
		assert.Nil(t, origSplits[0].OwnerUserID, "must not mutate caller slice elements")
		assert.Nil(t, origSplits[1].OwnerUserID)

		// Parent + child-fix updated; child-ok skipped because OwnedByUser already matched.
		require.Len(t, mc.updateCalls, 2)
		assert.Equal(t, "parent-own", mc.updateCalls[0].id)
		require.NotNil(t, mc.updateCalls[0].params.OwnerUserID)
		assert.Equal(t, "user-1", *mc.updateCalls[0].params.OwnerUserID)
		assert.Equal(t, "child-fix", mc.updateCalls[1].id)
		require.NotNil(t, mc.updateCalls[1].params.OwnerUserID)
		assert.Equal(t, "user-1", *mc.updateCalls[1].params.OwnerUserID)
	})
}

func TestApply_RecordsPreMutationSnapshotBeforeWrites(t *testing.T) {
	ctx := context.Background()
	owner := "user-2"

	t.Run("ApplySingleTransaction records snapshot before UpdateTransaction", func(t *testing.T) {
		mc := &simpleTestMonarch{}
		var captured []TransactionSnapshotData
		var updateCalledBeforeSnapshot bool

		cfg := SyncMetadataConfig{
			SyncTagID:   "sync-tag",
			OwnerUserID: &owner,
			RecordSnapshot: func(_ context.Context, snap TransactionSnapshotData) error {
				updateCalledBeforeSnapshot = mc.updateCalled
				captured = append(captured, snap)
				return nil
			},
		}

		tx := &monarch.Transaction{
			ID:          "txn-single-1",
			Amount:      -42.50,
			Date:        monarch.Date{Time: time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)},
			Account:     &monarch.Account{ID: "acct-1"},
			Merchant:    &monarch.Merchant{Name: "Costco"},
			Category:    &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
			Notes:       "orig note",
			NeedsReview: true,
			Tags:        []*monarch.Tag{{ID: "tag-user"}},
			OwnedByUser: &monarch.HouseholdUser{ID: "user-1"},
		}
		catID := "cat-groc"
		notes := "Groceries"
		err := ApplySingleTransaction(ctx, mc, tx, &monarch.UpdateTransactionParams{CategoryID: &catID, Notes: &notes}, false, cfg, nil, "ORD-S1")
		require.NoError(t, err)
		assert.False(t, updateCalledBeforeSnapshot, "snapshot must be recorded before UpdateTransaction")
		require.Len(t, captured, 1)
		assert.Equal(t, "ORD-S1", captured[0].OrderID)
		assert.Equal(t, "txn-single-1", captured[0].TransactionID)
		assert.False(t, captured[0].WasSplit)
		assert.Equal(t, -42.50, captured[0].OriginalAmount)
		assert.Equal(t, "2026-11-15", captured[0].OriginalDate)
		assert.Equal(t, "acct-1", captured[0].OriginalAccountID)
		assert.Equal(t, "Costco", captured[0].OriginalMerchantName)
		assert.Equal(t, "cat-uncat", captured[0].OriginalCategoryID)
		assert.Equal(t, "Uncategorized", captured[0].OriginalCategoryName)
		assert.Equal(t, "orig note", captured[0].OriginalNotes)
		assert.True(t, captured[0].OriginalNeedsReview)
		assert.Equal(t, []string{"tag-user"}, captured[0].OriginalTagIDs)
		assert.Equal(t, "user-1", captured[0].OriginalOwnerUserID)
		assert.True(t, captured[0].OwnerModified)
	})

	t.Run("ApplySplitTransaction records snapshot before UpdateSplits", func(t *testing.T) {
		mc := &simpleTestMonarch{}
		var captured []TransactionSnapshotData
		var splitsCalledBeforeSnapshot bool

		cfg := SyncMetadataConfig{
			RecordSnapshot: func(_ context.Context, snap TransactionSnapshotData) error {
				splitsCalledBeforeSnapshot = mc.updateSplitsCaled
				captured = append(captured, snap)
				return nil
			},
		}

		tx := &monarch.Transaction{
			ID:       "txn-split-1",
			Amount:   -80.00,
			Category: &monarch.TransactionCategory{ID: "cat-shop", Name: "Shopping"},
		}
		splits := []*monarch.TransactionSplit{
			{CategoryID: "cat-groc", Amount: -50.00},
			{CategoryID: "cat-home", Amount: -30.00},
		}
		err := ApplySplitTransaction(ctx, mc, tx, splits, false, cfg, nil, "ORD-SP1")
		require.NoError(t, err)
		assert.False(t, splitsCalledBeforeSnapshot, "snapshot must be recorded before UpdateSplits")
		require.Len(t, captured, 1)
		assert.True(t, captured[0].WasSplit)
		assert.False(t, captured[0].OwnerModified)
		assert.Equal(t, "cat-shop", captured[0].OriginalCategoryID)
	})
}

// Undo needs the snapshot. Without it the simple handler writes nothing; other
// handlers may already have consolidated charges, so they finish the order.
func TestApply_SnapshotFailure(t *testing.T) {
	ctx, errDisk := context.Background(), errors.New("disk full")
	cfg := SyncMetadataConfig{RecordSnapshot: func(context.Context, TransactionSnapshotData) error { return errDisk }}
	simple := NewSimpleHandler(nil, nil, nil, nil)
	simple.SetSyncMetadata(cfg)
	tx := &monarch.Transaction{ID: "txn-1", Amount: 110}
	splits := []*monarch.TransactionSplit{{CategoryID: "a", Amount: 60}, {CategoryID: "b", Amount: 50}}

	mc := &simpleTestMonarch{}
	require.ErrorIs(t, ApplySingleTransaction(ctx, mc, tx, nil, false, simple.syncMeta, nil, "ORD-1"), errDisk)
	require.ErrorIs(t, ApplySplitTransaction(ctx, mc, tx, splits, false, simple.syncMeta, nil, "ORD-1"), errDisk)
	assert.False(t, mc.updateCalled)
	assert.False(t, mc.updateSplitsCaled)

	require.NoError(t, ApplySingleTransaction(ctx, mc, tx, nil, false, cfg, nil, "ORD-1"))
	require.NoError(t, ApplySplitTransaction(ctx, mc, tx, splits, false, cfg, nil, "ORD-1"))
	assert.True(t, mc.updateCalled)
	assert.True(t, mc.updateSplitsCaled)
}

func TestApply_NilLoggerWarningPathsDoNotPanic(t *testing.T) {
	ctx := context.Background()
	tx := &monarch.Transaction{ID: "txn-warn", Amount: -45.00}
	splits := []*monarch.TransactionSplit{{CategoryID: "a", Amount: -25}, {CategoryID: "b", Amount: -20}}

	t.Run("ApplySingleTransaction with nil logger and failing tag write", func(t *testing.T) {
		tagErr := errors.New("tag api down")
		mc := &simpleTestMonarch{setTagsErr: tagErr}
		cfg := SyncMetadataConfig{SyncTagID: "tag-sync"}
		require.ErrorIs(t, ApplySingleTransaction(ctx, mc, tx, nil, false, cfg, nil, "ORD-WARN-1"), tagErr)
		assert.True(t, mc.updateCalled)
	})

	t.Run("ApplySplitTransaction with nil logger and failing metadata/tag/GetSplits writes", func(t *testing.T) {
		tagErr := errors.New("tag api down")
		splitsErr := errors.New("splits fetch down")
		mc := &simpleTestMonarch{
			setTagsErr:   tagErr,
			getSplitsErr: splitsErr,
		}
		cfg := SyncMetadataConfig{SyncTagID: "tag-sync"}
		err := ApplySplitTransaction(ctx, mc, tx, splits, true, cfg, nil, "ORD-WARN-2")
		require.ErrorIs(t, err, tagErr)
		require.ErrorIs(t, err, splitsErr)
		assert.True(t, mc.updateSplitsCaled)
		assert.True(t, mc.updateCalled)
	})

	t.Run("ApplySingleTransaction and ApplySplitTransaction with nil logger and optional snapshot failure", func(t *testing.T) {
		mc := &simpleTestMonarch{}
		cfg := SyncMetadataConfig{
			RequireSnapshot: false,
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error {
				return errors.New("snapshot store unavailable")
			},
		}
		require.NoError(t, ApplySingleTransaction(ctx, mc, tx, nil, false, cfg, nil, "ORD-SNAP-1"))
		assert.True(t, mc.updateCalled)

		require.NoError(t, ApplySplitTransaction(ctx, mc, tx, splits, false, cfg, nil, "ORD-SNAP-2"))
		assert.True(t, mc.updateSplitsCaled)
	})
}
