package handlers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMergeNote(t *testing.T) {
	assert.Equal(t, "Multi-delivery order (3 charges: $50.00, $30.25, $0.01)", MergeNote([]float64{-50, 30.25, -0.01}))
}

func TestMergeNoteCharges(t *testing.T) {
	charges, ok := mergeNoteCharges(MergeNote([]float64{75.6, 0.01}))
	assert.True(t, ok)
	assert.Equal(t, []float64{75.6, 0.01}, charges)

	for _, note := range []string{
		"",
		"Groceries: Milk",
		"Multi-delivery order (3 charges: $50.00, $30.00)",          // count doesn't match
		"Multi-delivery order (2 charges: $50.00, $30.00) edited",   // the user changed it
		"Multi-delivery order (2 charges: $50.00, 30.00)",           // not the merge format
		"Multi-delivery order (2 charges: $50.00, $30.001)",         // not the merge format
		"Multi-delivery order (1 charges: $50.00)\nGroceries: Milk", // overwritten by a split
	} {
		_, ok := mergeNoteCharges(note)
		assert.False(t, ok, note)
	}
}

func TestMergeCharges_ReturnsConsolidatorError(t *testing.T) {
	failure := errors.New("update failed")

	merged, err := mergeCharges(context.Background(), &mockConsolidator{err: failure}, nil, &mockAmazonOrder{}, false)

	assert.ErrorIs(t, err, failure)
	assert.Nil(t, merged)
	var unfinished *UnfinishedMergeError
	assert.False(t, errors.As(err, &unfinished), "with no transactions there is no merge to record")
}

// A recorded merge is resumed only while the merged transaction carries the
// merged total: otherwise the merge never reached Monarch.
func TestRecordedMerge_RequiresMergedTotal(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	primary := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.bankCharges), Date: toMonarchDate(now)}
	merge := UnfinishedMerge{Merged: "t50", Undeleted: []string{"t30", "t20"}, Total: 100.05}

	set, err := recordedMerge(nextSync(merge, primary, txns[1], txns[2]), map[string]bool{})
	require.NoError(t, err)
	assert.Nil(t, set)

	merge.Total = 100
	set, err = recordedMerge(nextSync(merge, primary, txns[1], txns[2]), map[string]bool{})
	require.NoError(t, err)
	require.Len(t, set, 3)
	assert.Equal(t, []string{"t50", "t30", "t20"}, []string{set[0].ID, set[1].ID, set[2].ID})

	set, err = recordedMerge(nextSync(merge, primary, txns[1], txns[2]), map[string]bool{"t50": true})
	require.NoError(t, err)
	assert.Nil(t, set, "the merged transaction is another order's now")

	set, err = recordedMerge(context.Background(), map[string]bool{})
	require.NoError(t, err)
	assert.Nil(t, set, "nothing recorded")
}

func TestUnfinishedMergeError(t *testing.T) {
	partial := &UnfinishedMergeError{UnfinishedMerge: UnfinishedMerge{Merged: "t50", Undeleted: []string{"t30", "t20"}}}
	assert.Contains(t, partial.Error(), "could not delete t30, t20")
	assert.NoError(t, partial.Unwrap())

	failure := errors.New("update failed")
	wrapped := &UnfinishedMergeError{Err: failure}
	assert.Equal(t, "update failed", wrapped.Error())
	assert.ErrorIs(t, wrapped, failure)

	assert.Same(t, partial, failedAfterMerge(&monarch.Transaction{ID: "x"}, partial), "not wrapped twice")
	assert.NoError(t, failedAfterMerge(&monarch.Transaction{ID: "x"}, nil))
	assert.Same(t, failure, failedAfterMerge(nil, failure))
}

// An old transaction that happens to carry the same merge note is outside the
// order's date window and is not resumed.
func TestAmazonHandler_MergeOutsideDateWindowIsNotResumed(t *testing.T) {
	now := time.Now()
	order, _ := amazonThreeChargeOrder(now)
	old := &monarch.Transaction{ID: "old", Amount: -100, Notes: MergeNote(order.bankCharges), Date: toMonarchDate(now.AddDate(0, 0, -30))}
	e := newMergeEnv()
	used := map[string]bool{}

	res, err := e.amazon().ProcessOrder(context.Background(), order, []*monarch.Transaction{old}, used, rvCategories, nil, false)

	require.NoError(t, err)
	assert.True(t, res.Skipped)
	assert.Equal(t, "could not find all transactions: expected 3, found 0", res.SkipReason)
	assert.Empty(t, e.merger.calls)
	assert.Empty(t, e.mon.updateSplits)
	assert.Empty(t, used)
}
