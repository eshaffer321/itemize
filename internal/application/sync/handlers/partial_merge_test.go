package handlers

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mergeFake stands in for Consolidator. Like the real one, it gives the first
// transaction the order total and a merge note (keeping a merge note that is
// already there) and deletes the others, except those in undeletable, which it
// reports in FailedDeletions.
type mergeFake struct {
	undeletable map[string]bool
	calls       [][]string
	totals      []float64
	merged      *monarch.Transaction
	failed      []string
}

func (f *mergeFake) ConsolidateTransactions(_ context.Context, txns []*monarch.Transaction, order providers.Order, _ bool) (*ConsolidationResult, error) {
	ids := make([]string, len(txns))
	amounts := make([]float64, len(txns))
	for i, txn := range txns {
		ids[i] = txn.ID
		amounts[i] = txn.Amount
	}
	f.calls = append(f.calls, ids)
	f.totals = append(f.totals, order.GetTotal())

	merged := *txns[0]
	if !strings.HasPrefix(merged.Notes, "Multi-delivery order (") {
		merged.Notes = MergeNote(amounts)
	}
	merged.Amount = -math.Abs(order.GetTotal())
	f.merged = &merged

	f.failed = nil
	for _, txn := range txns[1:] {
		if f.undeletable[txn.ID] {
			f.failed = append(f.failed, txn.ID)
		}
	}
	return &ConsolidationResult{ConsolidatedTransaction: &merged, FailedDeletions: f.failed}, nil
}

type mergeEnv struct {
	merger *mergeFake
	mon    *rvMonarch
	cat    *rvCategorizer
}

func newMergeEnv(undeletable ...string) *mergeEnv {
	failing := make(map[string]bool, len(undeletable))
	for _, id := range undeletable {
		failing[id] = true
	}
	return &mergeEnv{
		merger: &mergeFake{undeletable: failing},
		mon:    &rvMonarch{},
		cat:    &rvCategorizer{cats: rvCats(0.95)},
	}
}

func (e *mergeEnv) walmart() *WalmartHandler {
	return NewWalmartHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), e.merger, splitter.NewSplitter(e.cat), e.mon, nil)
}

func (e *mergeEnv) amazon() *AmazonHandler {
	return NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), e.merger, splitter.NewSplitter(e.cat), e.mon, nil)
}

// leftovers returns the transactions of txns that the last merge failed to delete.
func (e *mergeEnv) leftovers(txns []*monarch.Transaction) []*monarch.Transaction {
	var out []*monarch.Transaction
	for _, txn := range txns {
		for _, id := range e.merger.failed {
			if txn.ID == id {
				out = append(out, txn)
			}
		}
	}
	return out
}

// assertStoppedAfterPartialMerge checks that a handler whose merge left
// charges undeleted reports it and writes nothing more to Monarch, so the
// merged transaction keeps the merge note a later sync resumes from.
func assertStoppedAfterPartialMerge(t *testing.T, e *mergeEnv, res *ProcessResult, err error, merged string, undeleted ...string) {
	t.Helper()
	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), merged)
	for _, id := range undeleted {
		assert.Contains(t, err.Error(), id)
	}
	assert.Empty(t, e.mon.updateTxn, "no category or notes write over the merge note")
	assert.Empty(t, e.mon.updateSplits, "no split of a half-merged transaction")
}

var mergeItems = []providers.OrderItem{
	&walmartTestItem{name: "Milk", price: 40, quantity: 1},
	&walmartTestItem{name: "Charger", price: 52, quantity: 1},
}

func walmartThreeChargeOrder(now time.Time) (*walmartTestOrder, []*monarch.Transaction) {
	order := &walmartTestOrder{
		id: "W-PARTIAL", date: now, total: 100, subtotal: 92, tax: 8, isMultiDeliver: true,
		charges: []float64{50, 30, 20},
		items:   mergeItems,
	}
	txns := []*monarch.Transaction{
		{ID: "t50", Amount: -50, Date: walmartToMonarchDate(now)},
		{ID: "t30", Amount: -30, Date: walmartToMonarchDate(now.AddDate(0, 0, 1))},
		{ID: "t20", Amount: -20, Date: walmartToMonarchDate(now.AddDate(0, 0, 2))},
	}
	return order, txns
}

func amazonThreeChargeOrder(now time.Time) (*mockAmazonOrder, []*monarch.Transaction) {
	order := &mockAmazonOrder{
		id: "112-PARTIAL", date: now, total: 100, subtotal: 100,
		bankCharges: []float64{50, 30, 20},
		items: []providers.OrderItem{
			&mockItem{name: "Milk", price: 40},
			&mockItem{name: "Charger", price: 60},
		},
	}
	txns := []*monarch.Transaction{
		{ID: "t50", Amount: -50, Date: toMonarchDate(now)},
		{ID: "t30", Amount: -30, Date: toMonarchDate(now.AddDate(0, 0, 1))},
		{ID: "t20", Amount: -20, Date: toMonarchDate(now.AddDate(0, 0, 2))},
	}
	return order, txns
}

// Regression (#217): a $100 Walmart order charged $50 + $30 + $20. The merge
// raised the $50 charge to $100 but could not delete the $20 one. The handler
// split the merged transaction, overwrote its merge note and reported success,
// leaving $120 in Monarch for a $100 order that later syncs never revisited.
func TestWalmartHandler_PartialMerge_StopsAndNextSyncFinishesIt(t *testing.T) {
	now := time.Now()
	order, txns := walmartThreeChargeOrder(now)
	e := newMergeEnv("t20")

	res, err := e.walmart().ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)

	assertStoppedAfterPartialMerge(t, e, res, err, "t50", "t20")
	assert.Zero(t, e.cat.calls, "nothing is categorized against a half-merged transaction")

	// Next sync: Monarch has the merged $100 transaction and the $20 leftover.
	e.merger.undeletable = nil
	used := map[string]bool{}
	res, err = e.walmart().ProcessOrder(context.Background(), order, []*monarch.Transaction{e.merger.merged, txns[2]}, used, rvCategories, nil, false)

	require.NoError(t, err)
	assert.True(t, res.Processed)
	require.Len(t, e.merger.calls, 2)
	assert.Equal(t, []string{"t50", "t20"}, e.merger.calls[1], "the merge is finished before splitting")
	assert.InDelta(t, 100, e.merger.totals[1], 0.001)
	assert.Equal(t, []string{"t50"}, e.mon.updateSplits)
	assert.True(t, used["t50"])
	assert.True(t, used["t20"])
}

// Regression (#217): Walmart's aggregate fallback merges bank transactions
// that don't line up with the ledger charges. Its merge note lists the bank
// amounts, which the old resume check (built from the ledger charges) never
// recognized, so the next sync split the merged transaction and left the
// leftover in place.
func TestWalmartHandler_PartialAggregateMerge_StopsAndNextSyncFinishesIt(t *testing.T) {
	now := time.Now()
	order := &walmartTestOrder{
		id: "W-PARTIAL-AGG", date: now, total: 100, subtotal: 92, tax: 8, isMultiDeliver: true,
		charges: []float64{60, 40}, // the bank charged $70 + $30 instead
		items:   mergeItems,
	}
	txns := []*monarch.Transaction{
		{ID: "b70", Amount: -70, Date: walmartToMonarchDate(now)},
		{ID: "b30", Amount: -30, Date: walmartToMonarchDate(now.AddDate(0, 0, 1))},
	}
	e := newMergeEnv("b70", "b30")

	res, err := e.walmart().ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)

	require.Len(t, e.merger.calls, 1)
	require.Len(t, e.merger.failed, 1)
	assertStoppedAfterPartialMerge(t, e, res, err, e.merger.merged.ID, e.merger.failed...)

	leftover := e.leftovers(txns)
	e.merger.undeletable = nil
	res, err = e.walmart().ProcessOrder(context.Background(), order, append([]*monarch.Transaction{e.merger.merged}, leftover...), map[string]bool{}, rvCategories, nil, false)

	require.NoError(t, err)
	assert.True(t, res.Processed)
	require.Len(t, e.merger.calls, 2)
	assert.Equal(t, []string{e.merger.merged.ID, leftover[0].ID}, e.merger.calls[1])
	assert.InDelta(t, 100, e.merger.totals[1], 0.001)
	assert.Equal(t, []string{e.merger.merged.ID}, e.mon.updateSplits)
}

func TestWalmartHandler_PartialMergeDuringResume_Stops(t *testing.T) {
	now := time.Now()
	order, txns := walmartThreeChargeOrder(now)
	merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.charges), Date: walmartToMonarchDate(now)}
	e := newMergeEnv("t20")

	res, err := e.walmart().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged, txns[2]}, map[string]bool{}, rvCategories, nil, false)

	require.Len(t, e.merger.calls, 1)
	assertStoppedAfterPartialMerge(t, e, res, err, "t50", "t20")
}

// The first charge's transaction became the merged one, so a transaction that
// matches the first charge now can only be unrelated and must not be deleted
// as a leftover.
func TestWalmartHandler_ResumeLeavesMatchForFirstChargeAlone(t *testing.T) {
	now := time.Now()
	order, txns := walmartThreeChargeOrder(now)
	merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.charges), Date: walmartToMonarchDate(now)}
	unrelated := &monarch.Transaction{ID: "unrelated-50", Amount: -50, Date: walmartToMonarchDate(now)}
	e := newMergeEnv()
	used := map[string]bool{}

	res, err := e.walmart().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged, unrelated, txns[2]}, used, rvCategories, nil, false)

	require.NoError(t, err)
	assert.True(t, res.Processed)
	require.Len(t, e.merger.calls, 1)
	assert.Equal(t, []string{"t50", "t20"}, e.merger.calls[0])
	assert.False(t, used["unrelated-50"])
}

// Regression (#217): the same partial merge for an Amazon order.
func TestAmazonHandler_PartialMerge_StopsAndNextSyncFinishesIt(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	e := newMergeEnv("t20")

	res, err := e.amazon().ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)

	assertStoppedAfterPartialMerge(t, e, res, err, "t50", "t20")
	assert.Zero(t, e.cat.calls, "nothing is categorized against a half-merged transaction")

	// Next sync: Monarch has the merged $100 transaction and the $20 leftover.
	e.merger.undeletable = nil
	used := map[string]bool{}
	res, err = e.amazon().ProcessOrder(context.Background(), order, []*monarch.Transaction{e.merger.merged, txns[2]}, used, rvCategories, nil, false)

	require.NoError(t, err)
	require.NotNil(t, res)
	assert.True(t, res.Processed, res.SkipReason)
	require.Len(t, e.merger.calls, 2)
	assert.Equal(t, []string{"t50", "t20"}, e.merger.calls[1], "the merge is finished before splitting")
	assert.InDelta(t, 100, e.merger.totals[1], 0.001, "the merged total, not the merged total plus the leftover")
	assert.Equal(t, []string{"t50"}, e.mon.updateSplits)
	splitTotal := 0.0
	for _, split := range e.mon.lastSplits {
		splitTotal += split.Amount
	}
	assert.InDelta(t, -100, splitTotal, 0.001)
	assert.True(t, used["t50"])
	assert.True(t, used["t20"])
}

func TestAmazonHandler_PartialMergeAfterReview_Stops(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	e := newMergeEnv("t20")
	h := e.amazon()
	h.SetReviewer(func(context.Context, ReviewRequest) (ReviewDecision, error) {
		return ReviewDecision{Action: ReviewApprove}, nil
	}, ReviewPolicy{})

	res, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)

	require.Len(t, e.merger.calls, 1)
	assertStoppedAfterPartialMerge(t, e, res, err, "t50", "t20")
}

// An Amazon order whose merge finished but whose split failed is split on the
// next sync instead of being skipped as "could not find all transactions".
func TestAmazonHandler_FinishedMergeIsSplitOnNextSync(t *testing.T) {
	now := time.Now()
	order, _ := amazonThreeChargeOrder(now)
	merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.bankCharges), Date: toMonarchDate(now)}
	e := newMergeEnv()
	used := map[string]bool{}

	res, err := e.amazon().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged}, used, rvCategories, nil, false)

	require.NoError(t, err)
	require.NotNil(t, res)
	assert.True(t, res.Processed, res.SkipReason)
	assert.Empty(t, e.merger.calls, "nothing left to merge")
	assert.Equal(t, []string{"t50"}, e.mon.updateSplits)
	assert.Equal(t, 1, res.MatchedTransactionCount)
	assert.True(t, used["t50"])
}

func TestAmazonHandler_ResumeLeavesMatchForFirstChargeAlone(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.bankCharges), Date: toMonarchDate(now)}
	unrelated := &monarch.Transaction{ID: "unrelated-50", Amount: -50, Date: toMonarchDate(now)}
	e := newMergeEnv()
	used := map[string]bool{}

	res, err := e.amazon().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged, unrelated, txns[2]}, used, rvCategories, nil, false)

	require.NoError(t, err)
	require.NotNil(t, res)
	assert.True(t, res.Processed, res.SkipReason)
	require.Len(t, e.merger.calls, 1)
	assert.Equal(t, []string{"t50", "t20"}, e.merger.calls[0])
	assert.False(t, used["unrelated-50"])
}

// Review of a resumed merge previews the merged transaction, which already
// carries the order's total, not the merged total plus the leftovers.
func TestAmazonHandler_ResumeReviewPreviewsMergedTotal(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.bankCharges), Date: toMonarchDate(now)}
	e := newMergeEnv()
	h := e.amazon()
	var seen ReviewRequest
	h.SetReviewer(func(_ context.Context, req ReviewRequest) (ReviewDecision, error) {
		seen = req
		return ReviewDecision{Action: ReviewApprove}, nil
	}, ReviewPolicy{})

	res, err := h.ProcessOrder(context.Background(), order, []*monarch.Transaction{merged, txns[2]}, map[string]bool{}, rvCategories, nil, false)

	require.NoError(t, err)
	require.NotNil(t, res)
	assert.True(t, res.Processed, res.SkipReason)
	require.NotNil(t, seen.Transaction)
	assert.InDelta(t, -100, seen.Transaction.Amount, 0.001)
	assert.Equal(t, [][]string{{"t50", "t20"}}, e.merger.calls)
}

// A merged transaction from some other set of charges is not this order's.
func TestAmazonHandler_OtherOrdersMergeIsNotResumed(t *testing.T) {
	now := time.Now()
	order, _ := amazonThreeChargeOrder(now)
	other := &monarch.Transaction{ID: "other", Amount: -100, Notes: MergeNote([]float64{60, 40}), Date: toMonarchDate(now)}
	e := newMergeEnv()
	used := map[string]bool{}

	res, err := e.amazon().ProcessOrder(context.Background(), order, []*monarch.Transaction{other}, used, rvCategories, nil, false)

	require.NoError(t, err)
	assert.True(t, res.Skipped)
	assert.Equal(t, "could not find all transactions: expected 3, found 0", res.SkipReason)
	assert.Empty(t, e.merger.calls)
	assert.Empty(t, used)
}
