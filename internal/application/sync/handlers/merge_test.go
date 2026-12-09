package handlers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/domain/matcher"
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
}

// A transaction with a merge note is an unfinished merge for this order only
// if it carries the order's total. A near-total match is someone else's.
func TestUnfinishedMerge_RequiresOrderTotal(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	primary := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.bankCharges), Date: toMonarchDate(now)}
	m := matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5})

	assert.Nil(t, unfinishedMerge(m, order, primary, txns, map[string]bool{}, 100.05, nil))

	set := unfinishedMerge(m, order, primary, txns, map[string]bool{}, 100, nil)
	require.Len(t, set, 3)
	assert.Equal(t, []string{"t50", "t30", "t20"}, []string{set[0].ID, set[1].ID, set[2].ID})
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
