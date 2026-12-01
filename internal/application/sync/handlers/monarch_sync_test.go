package handlers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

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

	t.Run("logs warning without failing when SetTransactionTags errors", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
		mc := &simpleTestMonarch{setTagsErr: errors.New("tag api down")}
		tx := &monarch.Transaction{ID: "txn-3"}

		err := ApplySingleTransaction(
			ctx, mc, tx,
			&monarch.UpdateTransactionParams{CategoryID: &catID, Notes: &notes},
			false,
			SyncMetadataConfig{SyncTagID: "sync-tag"},
			logger, "ORD-3",
		)
		require.NoError(t, err)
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

	t.Run("warns gracefully when GetSplits or secondary updates fail after UpdateSplits succeeds", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
		mc := &simpleTestMonarch{
			getSplitsErr: errors.New("get splits failed"),
			setTagsErr:   errors.New("set tags failed"),
		}
		tx := &monarch.Transaction{ID: "parent-err"}

		err := ApplySplitTransaction(ctx, mc, tx, splits, true, SyncMetadataConfig{SyncTagID: "sync-tag"}, logger, "ORD-ERR")
		require.NoError(t, err)
		assert.Contains(t, logBuf.String(), "Failed to apply sync tag to split parent transaction")
		assert.Contains(t, logBuf.String(), "Failed to load split children for metadata sync")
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
