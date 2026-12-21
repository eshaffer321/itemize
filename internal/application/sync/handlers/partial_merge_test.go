package handlers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	walmartprovider "github.com/eshaffer321/itemize/internal/adapters/providers/walmart"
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
	updateErr   error // returned before anything changes, like a failed update of the first transaction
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
	if f.updateErr != nil {
		return nil, f.updateErr
	}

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
// charges undeleted reports exactly which, for the orchestrator to record, and
// writes nothing more to Monarch. It returns the merge to record.
func assertStoppedAfterPartialMerge(t *testing.T, e *mergeEnv, res *ProcessResult, err error, merged string, undeleted ...string) UnfinishedMerge {
	t.Helper()
	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), merged)
	for _, id := range undeleted {
		assert.Contains(t, err.Error(), id)
	}
	var unfinished *UnfinishedMergeError
	require.ErrorAs(t, err, &unfinished)
	assert.Equal(t, merged, unfinished.Merged)
	assert.Equal(t, undeleted, unfinished.Undeleted)
	assert.Empty(t, e.mon.updateTxn, "no category or notes write over the merge note")
	assert.Empty(t, e.mon.updateSplits, "no split of a half-merged transaction")
	return unfinished.UnfinishedMerge
}

// nextSync is the context the orchestrator gives the handler on the sync after
// one that recorded merge: present are the merge's transactions Monarch still has.
func nextSync(merge UnfinishedMerge, present ...*monarch.Transaction) context.Context {
	return WithUnfinishedMerge(context.Background(), merge, byID(present...))
}

// recordedState is the unfinished merge nextSync passes, for recordedMerge.
func recordedState(merge UnfinishedMerge, present ...*monarch.Transaction) recordedMergeState {
	return recordedMergeState{merge: merge, present: byID(present...)}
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

	merge := assertStoppedAfterPartialMerge(t, e, res, err, "t50", "t20")
	assert.Zero(t, e.cat.calls, "nothing is categorized against a half-merged transaction")
	assert.InDelta(t, 100, merge.Total, 0.001)

	// Next sync: Monarch has the merged $100 transaction and the $20 leftover.
	e.merger.undeletable = nil
	used := map[string]bool{}
	res, err = e.walmart().ProcessOrder(nextSync(merge, e.merger.merged, txns[2]), order, []*monarch.Transaction{e.merger.merged, txns[2]}, used, rvCategories, nil, false)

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
	merge := assertStoppedAfterPartialMerge(t, e, res, err, e.merger.merged.ID, e.merger.failed...)

	leftover := e.leftovers(txns)
	e.merger.undeletable = nil
	present := append([]*monarch.Transaction{e.merger.merged}, leftover...)
	res, err = e.walmart().ProcessOrder(nextSync(merge, present...), order, present, map[string]bool{}, rvCategories, nil, false)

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
	merge := UnfinishedMerge{Merged: "t50", Undeleted: []string{"t20"}, Total: 100}

	res, err := e.walmart().ProcessOrder(nextSync(merge, merged, txns[2]), order, []*monarch.Transaction{merged, txns[2]}, map[string]bool{}, rvCategories, nil, false)

	require.Len(t, e.merger.calls, 1)
	assertStoppedAfterPartialMerge(t, e, res, err, "t50", "t20")
}

// Regression (#217, review): the recorded leftover was deleted after all, and
// an unrelated charge for the same amount from the same store is in Monarch.
// Only recorded charges are deleted, so the merged transaction is split and
// the unrelated charge is left alone.
func TestWalmartHandler_RecordedMerge_DeletesOnlyRecordedCharges(t *testing.T) {
	now := time.Now()
	order, _ := walmartThreeChargeOrder(now)
	merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.charges), Date: walmartToMonarchDate(now)}
	unrelated := &monarch.Transaction{ID: "unrelated-20", Amount: -20, Date: walmartToMonarchDate(now.AddDate(0, 0, 2))}
	e := newMergeEnv()
	used := map[string]bool{}
	merge := UnfinishedMerge{Merged: "t50", Undeleted: []string{"t20"}, Total: 100}

	res, err := e.walmart().ProcessOrder(nextSync(merge, merged), order, []*monarch.Transaction{merged, unrelated}, used, rvCategories, nil, false)

	require.NoError(t, err)
	assert.True(t, res.Processed, res.SkipReason)
	assert.Empty(t, e.merger.calls, "nothing left to delete")
	assert.Equal(t, []string{"t50"}, e.mon.updateSplits)
	assert.False(t, used["unrelated-20"])
}

// Regression (#217, review): Walmart's aggregate fallback can merge a charge
// that posted up to 10 days after the order, past the 5-day window the old
// resume searched. The recorded IDs find it wherever it is.
func TestWalmartHandler_AggregateLeftoverPastMatchWindow_IsFinishedFromRecord(t *testing.T) {
	now := time.Now().AddDate(0, 0, -12)
	order := &walmartTestOrder{
		id: "W-LATE", date: now, total: 100, subtotal: 92, tax: 8, isMultiDeliver: true,
		charges: []float64{60, 40}, // the bank charged $70 + $30 instead
		items:   mergeItems,
	}
	txns := []*monarch.Transaction{
		{ID: "b70", Amount: -70, Date: walmartToMonarchDate(now)},
		{ID: "b30", Amount: -30, Date: walmartToMonarchDate(now.AddDate(0, 0, 8))},
	}
	e := newMergeEnv("b30")

	res, err := e.walmart().ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)

	require.Len(t, e.merger.calls, 1)
	merge := assertStoppedAfterPartialMerge(t, e, res, err, "b70", "b30")

	e.merger.undeletable = nil
	res, err = e.walmart().ProcessOrder(nextSync(merge, e.merger.merged, txns[1]), order, []*monarch.Transaction{e.merger.merged, txns[1]}, map[string]bool{}, rvCategories, nil, false)

	require.NoError(t, err)
	assert.True(t, res.Processed, res.SkipReason)
	require.Len(t, e.merger.calls, 2)
	assert.Equal(t, []string{"b70", "b30"}, e.merger.calls[1])
	assert.Equal(t, []string{"b70"}, e.mon.updateSplits)
}

// Without a record (the merge predates it, or the database was reset),
// itemize can only match the merge note's other charges by amount and date.
// It names them for the user to check and deletes nothing.
func TestWalmartHandler_UnrecordedMerge_ReportsPossibleLeftovers(t *testing.T) {
	now := time.Now()
	order, txns := walmartThreeChargeOrder(now)
	merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.charges), Date: walmartToMonarchDate(now)}
	unrelated := &monarch.Transaction{ID: "unrelated-50", Amount: -50, Date: walmartToMonarchDate(now)}
	e := newMergeEnv()
	used := map[string]bool{}

	res, err := e.walmart().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged, unrelated, txns[2]}, used, rvCategories, nil, false)

	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "t20")
	assert.NotContains(t, err.Error(), "unrelated-50", "the first charge's transaction became the merged one")
	assert.Empty(t, e.merger.calls, "nothing is deleted on a guess")
	assert.Empty(t, e.mon.updateSplits)
	assert.True(t, used["t50"])
	assert.True(t, used["t20"], "held for the run, so no other order splits it")
	assert.False(t, used["unrelated-50"])
}

// A merge that finished, with nothing recorded, is split.
func TestWalmartHandler_UnrecordedFinishedMerge_IsSplit(t *testing.T) {
	now := time.Now()
	order, _ := walmartThreeChargeOrder(now)
	merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.charges), Date: walmartToMonarchDate(now)}
	e := newMergeEnv()

	res, err := e.walmart().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged}, map[string]bool{}, rvCategories, nil, false)

	require.NoError(t, err)
	assert.True(t, res.Processed, res.SkipReason)
	assert.Empty(t, e.merger.calls)
	assert.Equal(t, []string{"t50"}, e.mon.updateSplits)
}

// The update of the first transaction failed, perhaps after reaching Monarch.
// Every other charge is recorded as undeleted: the next sync deletes them if
// the update landed, and otherwise merges the charges again.
func TestWalmartHandler_FailedMergeUpdate_IsFinishedOrRedone(t *testing.T) {
	now := time.Now()
	order, txns := walmartThreeChargeOrder(now)
	e := newMergeEnv()
	e.merger.updateErr = errors.New("gateway timeout")

	res, err := e.walmart().ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)

	merge := assertStoppedAfterPartialMerge(t, e, res, err, "t50", "t30", "t20")
	assert.ErrorIs(t, err, e.merger.updateErr)
	e.merger.updateErr = nil

	t.Run("update landed", func(t *testing.T) {
		e := newMergeEnv()
		landed := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.charges), Date: txns[0].Date}
		res, err := e.walmart().ProcessOrder(nextSync(merge, landed, txns[1], txns[2]), order, []*monarch.Transaction{landed, txns[1], txns[2]}, map[string]bool{}, rvCategories, nil, false)
		require.NoError(t, err)
		assert.True(t, res.Processed, res.SkipReason)
		assert.Equal(t, [][]string{{"t50", "t30", "t20"}}, e.merger.calls)
	})
	t.Run("update lost", func(t *testing.T) {
		e := newMergeEnv()
		res, err := e.walmart().ProcessOrder(nextSync(merge, txns...), order, txns, map[string]bool{}, rvCategories, nil, false)
		require.NoError(t, err)
		assert.True(t, res.Processed, res.SkipReason)
		assert.Equal(t, [][]string{{"t50", "t30", "t20"}}, e.merger.calls)
		assert.InDelta(t, 100, e.merger.totals[0], 0.001)
	})
}

// A split that fails after the merge finished records the merged transaction,
// so the next sync splits it by ID.
func TestWalmartHandler_SplitFailureAfterMerge_RecordsMergedTransaction(t *testing.T) {
	now := time.Now()
	order, txns := walmartThreeChargeOrder(now)
	e := newMergeEnv()
	failure := errors.New("splits rejected")
	h := NewWalmartHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), e.merger, splitter.NewSplitter(e.cat), &failingSplits{rvMonarch: e.mon, err: failure}, nil)

	res, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)

	require.Error(t, err)
	assert.Nil(t, res)
	assert.ErrorIs(t, err, failure)
	var unfinished *UnfinishedMergeError
	require.ErrorAs(t, err, &unfinished)
	assert.Equal(t, UnfinishedMerge{Merged: "t50", Total: 100}, unfinished.UnfinishedMerge)
}

// A recorded leftover that another order now claims is not deleted.
func TestWalmartHandler_RecordedChargeClaimedByAnotherOrder_Stops(t *testing.T) {
	now := time.Now()
	order, txns := walmartThreeChargeOrder(now)
	merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.charges), Date: walmartToMonarchDate(now)}
	e := newMergeEnv()
	merge := UnfinishedMerge{Merged: "t50", Undeleted: []string{"t20"}, Total: 100}

	res, err := e.walmart().ProcessOrder(nextSync(merge, merged, txns[2]), order, []*monarch.Transaction{merged, txns[2]}, map[string]bool{"t20": true}, rvCategories, nil, false)

	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "t20")
	assert.Empty(t, e.merger.calls)
	assert.Empty(t, e.mon.updateSplits)
}

type failingSplits struct {
	*rvMonarch
	err error
}

func (f *failingSplits) UpdateSplits(context.Context, string, []*monarch.TransactionSplit) error {
	return f.err
}

// Review of #230 (F4): finishing a recorded merge doesn't need Amazon's
// charges, so an answer without them (a failed fetch of the order's
// transactions reads as payment pending, or gift cards only, or a read error)
// doesn't skip the merge, as it doesn't for Walmart's ledger.
func TestAmazonHandler_RecordedMergeIsFinishedWithoutProviderCharges(t *testing.T) {
	for name, err := range map[string]error{
		"payment pending":          amazonprovider.ErrPaymentPending,
		"gift cards only":          amazonprovider.ErrGiftCardOrder,
		"transactions unavailable": amazonprovider.ErrTransactionsUnavailable,
		"read error":               errors.New("parse transactions"),
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			order, txns := amazonThreeChargeOrder(now)
			e := newMergeEnv("t20")
			res, procErr := e.amazon().ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
			merge := assertStoppedAfterPartialMerge(t, e, res, procErr, "t50", "t20")

			e.merger.undeletable = nil
			order.bankCharges, order.bankChargesErr = nil, err
			order.nonBankErr = errors.New("no payment details")
			res, procErr = e.amazon().ProcessOrder(nextSync(merge, e.merger.merged, txns[2]), order, []*monarch.Transaction{e.merger.merged, txns[2]}, map[string]bool{}, rvCategories, nil, false)

			require.NoError(t, procErr)
			require.NotNil(t, res)
			assert.True(t, res.Processed, res.SkipReason)
			require.Len(t, e.merger.calls, 2)
			assert.Equal(t, []string{"t50", "t20"}, e.merger.calls[1])
			assert.Equal(t, []string{"t50"}, e.mon.updateSplits)
		})
	}
}

// Regression (#217): the same partial merge for an Amazon order.
func TestAmazonHandler_PartialMerge_StopsAndNextSyncFinishesIt(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	e := newMergeEnv("t20")

	res, err := e.amazon().ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)

	merge := assertStoppedAfterPartialMerge(t, e, res, err, "t50", "t20")
	assert.Zero(t, e.cat.calls, "nothing is categorized against a half-merged transaction")

	// Next sync: Monarch has the merged $100 transaction and the $20 leftover.
	e.merger.undeletable = nil
	used := map[string]bool{}
	res, err = e.amazon().ProcessOrder(nextSync(merge, e.merger.merged, txns[2]), order, []*monarch.Transaction{e.merger.merged, txns[2]}, used, rvCategories, nil, false)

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

func TestAmazonHandler_UnrecordedMerge_ReportsPossibleLeftovers(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.bankCharges), Date: toMonarchDate(now)}
	unrelated := &monarch.Transaction{ID: "unrelated-50", Amount: -50, Date: toMonarchDate(now)}
	e := newMergeEnv()
	used := map[string]bool{}

	res, err := e.amazon().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged, unrelated, txns[2]}, used, rvCategories, nil, false)

	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "t20")
	assert.NotContains(t, err.Error(), "unrelated-50")
	assert.Empty(t, e.merger.calls, "nothing is deleted on a guess")
	assert.Empty(t, e.mon.updateSplits)
	assert.True(t, used["t20"])
	assert.False(t, used["unrelated-50"])
}

func TestAmazonHandler_RecordedMerge_DeletesOnlyRecordedCharges(t *testing.T) {
	now := time.Now()
	order, _ := amazonThreeChargeOrder(now)
	merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.bankCharges), Date: toMonarchDate(now)}
	unrelated := &monarch.Transaction{ID: "unrelated-20", Amount: -20, Date: toMonarchDate(now.AddDate(0, 0, 2))}
	e := newMergeEnv()
	used := map[string]bool{}
	merge := UnfinishedMerge{Merged: "t50", Undeleted: []string{"t20"}, Total: 100}

	res, err := e.amazon().ProcessOrder(nextSync(merge, merged), order, []*monarch.Transaction{merged, unrelated}, used, rvCategories, nil, false)

	require.NoError(t, err)
	require.NotNil(t, res)
	assert.True(t, res.Processed, res.SkipReason)
	assert.Empty(t, e.merger.calls)
	assert.Equal(t, []string{"t50"}, e.mon.updateSplits)
	assert.False(t, used["unrelated-20"])
}

// Regression (#217, review): the merge note lists Monarch's amounts, which
// can be a cent off Amazon's reported charges. The merge is still found.
func TestAmazonHandler_MergeNoteACentOff_IsStillFound(t *testing.T) {
	now := time.Now()
	order, _ := amazonThreeChargeOrder(now)
	merged := &monarch.Transaction{ID: "t50", Amount: -100.01, Notes: MergeNote([]float64{50.01, 30, 20}), Date: toMonarchDate(now)}
	e := newMergeEnv()

	res, err := e.amazon().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged}, map[string]bool{}, rvCategories, nil, false)

	require.NoError(t, err)
	require.NotNil(t, res)
	assert.True(t, res.Processed, res.SkipReason)
	assert.Equal(t, []string{"t50"}, e.mon.updateSplits)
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

	merge := UnfinishedMerge{Merged: "t50", Undeleted: []string{"t20"}, Total: 100}

	res, err := h.ProcessOrder(nextSync(merge, merged, txns[2]), order, []*monarch.Transaction{merged, txns[2]}, map[string]bool{}, rvCategories, nil, false)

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

// The merged transaction of a recorded merge was split by hand. Itemize
// leaves it alone and holds the recorded charges for the run.
func TestWalmartHandler_RecordedMergeAlreadySplit_HoldsAndSkips(t *testing.T) {
	now := time.Now()
	order, txns := walmartThreeChargeOrder(now)
	merged := &monarch.Transaction{ID: "t50", Amount: -100, HasSplits: true, Date: walmartToMonarchDate(now)}
	e := newMergeEnv()
	used := map[string]bool{}
	merge := UnfinishedMerge{Merged: "t50", Undeleted: []string{"t20"}, Total: 100}

	res, err := e.walmart().ProcessOrder(nextSync(merge, merged, txns[2]), order, []*monarch.Transaction{merged, txns[2]}, used, rvCategories, nil, false)

	require.NoError(t, err)
	assert.True(t, IsAlreadySplit(res))
	assert.Empty(t, e.merger.calls)
	assert.Empty(t, e.mon.updateSplits)
	assert.True(t, used["t50"])
	assert.True(t, used["t20"])
}

func TestAmazonHandler_SplitFailureAfterMerge_RecordsMergedTransaction(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	e := newMergeEnv()
	failure := errors.New("splits rejected")
	h := NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), e.merger, splitter.NewSplitter(e.cat), &failingSplits{rvMonarch: e.mon, err: failure}, nil)

	res, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)

	require.Error(t, err)
	assert.Nil(t, res)
	assert.ErrorIs(t, err, failure)
	var unfinished *UnfinishedMergeError
	require.ErrorAs(t, err, &unfinished)
	assert.Equal(t, UnfinishedMerge{Merged: "t50", Total: 100}, unfinished.UnfinishedMerge)

	// A failure before anything was merged records nothing.
	single, singleTxns := amazonThreeChargeOrder(now)
	single.bankCharges = []float64{100}
	single.chargeDates = nil
	_, err = h.ProcessOrder(context.Background(), single, []*monarch.Transaction{{ID: "t100", Amount: -100, Date: singleTxns[0].Date}}, map[string]bool{}, rvCategories, nil, false)
	require.ErrorIs(t, err, failure)
	assert.False(t, errors.As(err, &unfinished))
}

// Regression (#217, review): the merge note lists the charges in merge order,
// which can differ from the order Amazon reports them in. Each leftover is
// looked for near its own charge's date, not the date of the charge Amazon
// lists in the same position.
func TestAmazonHandler_UnrecordedMerge_ChargeDatesFollowTheNote(t *testing.T) {
	day0 := time.Now().AddDate(0, 0, -25)
	order := &mockAmazonOrder{
		id: "112-REORDERED", date: day0, total: 100, subtotal: 100,
		bankCharges: []float64{20, 50, 30},
		chargeDates: []time.Time{day0.AddDate(0, 0, 20), day0, day0.AddDate(0, 0, 10)},
		items: []providers.OrderItem{
			&mockItem{name: "Milk", price: 40},
			&mockItem{name: "Charger", price: 60},
		},
	}
	merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote([]float64{50, 30, 20}), Date: toMonarchDate(day0)}
	leftover := &monarch.Transaction{ID: "t20", Amount: -20, Date: toMonarchDate(day0.AddDate(0, 0, 20))}
	e := newMergeEnv()

	res, err := e.amazon().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged, leftover}, map[string]bool{}, rvCategories, nil, false)

	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "t20")
	assert.Empty(t, e.mon.updateSplits, "not split while a possible leftover remains")
}

// Regression (#217, review): when Walmart's ledger can't be read, the order
// falls back to its total, which matches the merged transaction. A recorded
// merge is finished first.
func TestWalmartHandler_LedgerError_StillFinishesRecordedMerge(t *testing.T) {
	now := time.Now()
	order, txns := walmartThreeChargeOrder(now)
	e := newMergeEnv("t20")
	res, err := e.walmart().ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
	merge := assertStoppedAfterPartialMerge(t, e, res, err, "t50", "t20")

	e.merger.undeletable = nil
	order.chargesErr = errors.New("ledger unavailable")
	res, err = e.walmart().ProcessOrder(nextSync(merge, e.merger.merged, txns[2]), order, []*monarch.Transaction{e.merger.merged, txns[2]}, map[string]bool{}, rvCategories, nil, false)

	require.NoError(t, err)
	assert.True(t, res.Processed, res.SkipReason)
	require.Len(t, e.merger.calls, 2)
	assert.Equal(t, []string{"t50", "t20"}, e.merger.calls[1])
	assert.Equal(t, []string{"t50"}, e.mon.updateSplits)
}

func TestWalmartHandler_RecordedMerge_ChecksRefundsAfterGenericLedgerError(t *testing.T) {
	t.Run("transient ledger recovery after recorded merge processes refund", func(t *testing.T) {
		now := time.Now()
		order, txns := walmartThreeChargeOrder(now)
		e := newMergeEnv("t20")
		res, err := e.walmart().ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
		merge := assertStoppedAfterPartialMerge(t, e, res, err, "t50", "t20")

		e.merger.undeletable = nil
		order.chargesErr = errors.New("ledger unavailable")
		order.refundCharges = []float64{5}
		order.refundItems = []providers.OrderItem{&walmartTestItem{name: "Milk", price: 5, quantity: 1}}
		refundTxn := &monarch.Transaction{ID: "r5", Amount: 5, Date: walmartToMonarchDate(now.AddDate(0, 0, 1))}

		res, err = e.walmart().ProcessOrder(
			nextSync(merge, e.merger.merged, txns[2]),
			order,
			[]*monarch.Transaction{e.merger.merged, txns[2], refundTxn},
			map[string]bool{},
			rvCategories,
			nil,
			false,
		)
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.True(t, res.Processed)
		require.Len(t, res.Refunds, 1)
		assert.Equal(t, "r5", res.Refunds[0].Transaction.ID)
	})

	t.Run("persistent refund ledger error preserves finished merge and surfaces error", func(t *testing.T) {
		now := time.Now()
		order, txns := walmartThreeChargeOrder(now)
		e := newMergeEnv("t20")
		res, err := e.walmart().ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
		merge := assertStoppedAfterPartialMerge(t, e, res, err, "t50", "t20")

		e.merger.undeletable = nil
		ledgerErr := errors.New("ledger still unavailable")
		order.chargesErr = ledgerErr
		order.refundsErr = ledgerErr

		res, err = e.walmart().ProcessOrder(
			nextSync(merge, e.merger.merged, txns[2]),
			order,
			[]*monarch.Transaction{e.merger.merged, txns[2]},
			map[string]bool{},
			rvCategories,
			nil,
			false,
		)
		require.Error(t, err)
		assert.ErrorIs(t, err, ledgerErr)
		require.NotNil(t, res, "finished recorded merge must be preserved when refund lookup fails")
		assert.True(t, res.Processed)
		assert.Equal(t, "t50", res.Transaction.ID)
	})
}

// Review (#217): whatever Walmart's ledger reports on the next sync (one
// charge now, none, or only refunds), a recorded merge is finished first. A
// match by another route would succeed and overwrite the record of the
// charges the merge left behind.
func TestWalmartHandler_RecordedMergeIsFinishedOnEveryRoute(t *testing.T) {
	for name, ledger := range map[string]func(o *walmartTestOrder){
		"one charge": func(o *walmartTestOrder) { o.charges = []float64{100} },
		"no charges": func(o *walmartTestOrder) { o.charges = nil },
		"refunds only": func(o *walmartTestOrder) {
			o.charges = nil
			o.chargesErr = walmartprovider.ErrNoPositiveCharges
			o.refundCharges = []float64{5}
		},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			order, txns := walmartThreeChargeOrder(now)
			e := newMergeEnv("t20")
			res, err := e.walmart().ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
			merge := assertStoppedAfterPartialMerge(t, e, res, err, "t50", "t20")

			e.merger.undeletable = nil
			ledger(order)
			res, err = e.walmart().ProcessOrder(nextSync(merge, e.merger.merged, txns[2]), order, []*monarch.Transaction{e.merger.merged, txns[2]}, map[string]bool{}, rvCategories, nil, false)

			require.NoError(t, err)
			require.NotNil(t, res)
			assert.True(t, res.Processed, res.SkipReason)
			require.Len(t, e.merger.calls, 2)
			assert.Equal(t, []string{"t50", "t20"}, e.merger.calls[1])
			assert.Equal(t, []string{"t50"}, e.mon.updateSplits)
		})
	}
}

// Review of #230 (F1): a merge that waits for a charge to post skips the
// order, and its refund must not turn that skip into a success. Saving a
// success would erase the recorded merge (or drop the held possible
// leftovers) while a leftover is still counted twice. The refund is processed
// with the purchase once the charge posts.
func TestWalmartHandler_RefundDoesNotFinishAWaitingMerge(t *testing.T) {
	now := time.Now()
	refund := &monarch.Transaction{ID: "r5", Amount: 5, Date: walmartToMonarchDate(now.AddDate(0, 0, 3))}
	withRefund := func(o *walmartTestOrder) {
		o.refundCharges = []float64{5}
		o.refundItems = []providers.OrderItem{&walmartTestItem{name: "Milk", price: 5, quantity: 1}}
	}
	pending := func(txn *monarch.Transaction) *monarch.Transaction {
		p := *txn
		p.Pending = true
		return &p
	}
	for name, run := range map[string]func(t *testing.T, e *mergeEnv, order *walmartTestOrder, txns []*monarch.Transaction) (*ProcessResult, error){
		"recorded merge": func(t *testing.T, e *mergeEnv, order *walmartTestOrder, txns []*monarch.Transaction) (*ProcessResult, error) {
			res, err := e.walmart().ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
			merge := assertStoppedAfterPartialMerge(t, e, res, err, "t50", "t20")
			e.merger.undeletable = nil
			e.mon.updateTxn, e.mon.updateSplits = nil, nil
			leftover := pending(txns[2])
			withRefund(order)
			return e.walmart().ProcessOrder(nextSync(merge, e.merger.merged, leftover), order, []*monarch.Transaction{e.merger.merged, leftover, refund}, map[string]bool{}, rvCategories, nil, false)
		},
		"unrecorded merge": func(t *testing.T, e *mergeEnv, order *walmartTestOrder, txns []*monarch.Transaction) (*ProcessResult, error) {
			merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.charges), Date: walmartToMonarchDate(now)}
			withRefund(order)
			return e.walmart().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged, pending(txns[2]), refund}, map[string]bool{}, rvCategories, nil, false)
		},
	} {
		t.Run(name, func(t *testing.T) {
			order, txns := walmartThreeChargeOrder(now)
			e := newMergeEnv("t20")
			calls := len(e.merger.calls)

			res, err := run(t, e, order, txns)

			require.NoError(t, err)
			require.NotNil(t, res)
			assert.True(t, res.Skipped)
			assert.Equal(t, SkipReasonAwaitingPosting, res.SkipReason)
			assert.False(t, res.Processed)
			assert.Empty(t, res.Refunds)
			assert.Empty(t, e.mon.updateTxn, "the refund isn't written")
			assert.Empty(t, e.mon.updateSplits)
			if name == "unrecorded merge" {
				assert.Len(t, e.merger.calls, calls)
			}
		})
	}
}

// Review (#217): the recorded merged transaction turned into a credit. The
// next sync deletes none of the recorded leftovers and splits nothing.
func TestWalmartHandler_RecordedMergeOnACredit_DeletesNothing(t *testing.T) {
	now := time.Now()
	order, txns := walmartThreeChargeOrder(now)
	credit := &monarch.Transaction{ID: "t50", Amount: 100, Notes: MergeNote([]float64{50, 30, 20}), Date: walmartToMonarchDate(now)}
	e := newMergeEnv()
	merge := UnfinishedMerge{Merged: "t50", Undeleted: []string{"t20"}, Total: 100}

	res, err := e.walmart().ProcessOrder(nextSync(merge, credit, txns[2]), order, []*monarch.Transaction{credit, txns[2]}, map[string]bool{}, rvCategories, nil, false)

	require.Error(t, err)
	assert.Nil(t, res)
	assert.Empty(t, e.merger.calls)
	assert.Empty(t, e.mon.updateSplits)
	assert.Empty(t, e.mon.updateTxn)
}

// Review (#217): the merged total alone doesn't show that the merge reached
// Monarch: the update that sets it also writes the merge note. Without that
// note, recorded charges are not deleted.
func TestWalmartHandler_RecordedMergeWithoutMergeNote_DeletesNothing(t *testing.T) {
	now := time.Now()
	order, txns := walmartThreeChargeOrder(now)
	corrected := &monarch.Transaction{ID: "t50", Amount: -100, Notes: "fixed by hand", Date: walmartToMonarchDate(now)}
	e := newMergeEnv()
	merge := UnfinishedMerge{Merged: "t50", Undeleted: []string{"t30", "t20"}, Total: 100}

	res, err := e.walmart().ProcessOrder(nextSync(merge, corrected, txns[1], txns[2]), order, []*monarch.Transaction{corrected, txns[1], txns[2]}, map[string]bool{}, rvCategories, nil, false)

	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "t30")
	assert.Empty(t, e.merger.calls)
	assert.Empty(t, e.mon.updateSplits)
}

// Regression (#217, review): note and provider charges a cent apart and in a
// different order. The $49.99 leftover, 20 days after the order, is looked for
// near its own charge's date, not the $50 charge's.
func TestAmazonHandler_UnrecordedMerge_CentApartReorderedChargesAreFound(t *testing.T) {
	day0 := time.Now().AddDate(0, 0, -25)
	order := &mockAmazonOrder{
		id: "112-CENT-REORDERED", date: day0, total: 119.99, subtotal: 119.99,
		bankCharges: []float64{49.99, 50, 20},
		chargeDates: []time.Time{day0.AddDate(0, 0, 20), day0, day0.AddDate(0, 0, 3)},
		items: []providers.OrderItem{
			&mockItem{name: "Milk", price: 59.99},
			&mockItem{name: "Charger", price: 60},
		},
	}
	merged := &monarch.Transaction{ID: "t50", Amount: -119.99, Notes: MergeNote([]float64{50, 49.99, 20}), Date: toMonarchDate(day0)}
	leftover := &monarch.Transaction{ID: "t4999", Amount: -49.99, Date: toMonarchDate(day0.AddDate(0, 0, 20))}
	e := newMergeEnv()

	res, err := e.amazon().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged, leftover}, map[string]bool{}, rvCategories, nil, false)

	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "t4999")
	assert.Empty(t, e.mon.updateSplits, "not split while a possible leftover remains")
}

// The mirror case: Monarch's $50 is Amazon's $49.99 charge a cent off, so the
// $49.99 leftover is Amazon's $50 charge, 20 days after the order. Which pairing
// is right is unknowable, so the leftover is looked for near both dates.
func TestAmazonHandler_UnrecordedMerge_AmbiguousChargeIsLookedForNearEachDate(t *testing.T) {
	day0 := time.Now().AddDate(0, 0, -25)
	order := &mockAmazonOrder{
		id: "112-CENT-AMBIGUOUS", date: day0, total: 119.99, subtotal: 119.99,
		bankCharges: []float64{49.99, 50, 20},
		chargeDates: []time.Time{day0, day0.AddDate(0, 0, 20), day0.AddDate(0, 0, 3)},
		items: []providers.OrderItem{
			&mockItem{name: "Milk", price: 59.99},
			&mockItem{name: "Charger", price: 60},
		},
	}
	merged := &monarch.Transaction{ID: "t50", Amount: -119.99, Notes: MergeNote([]float64{50, 49.99, 20}), Date: toMonarchDate(day0)}
	leftover := &monarch.Transaction{ID: "t4999", Amount: -49.99, Date: toMonarchDate(day0.AddDate(0, 0, 20))}
	e := newMergeEnv()

	res, err := e.amazon().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged, leftover}, map[string]bool{}, rvCategories, nil, false)

	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "t4999")
	assert.Empty(t, e.mon.updateSplits)
}

// Two leftovers of the same amount are each found, not the same one twice.
func TestAmazonHandler_UnrecordedMerge_RepeatedAmountLeftoversAreEachFound(t *testing.T) {
	day0 := time.Now().AddDate(0, 0, -10)
	order := &mockAmazonOrder{
		id: "112-REPEATED", date: day0, total: 110, subtotal: 110,
		bankCharges: []float64{50, 30, 30},
		chargeDates: []time.Time{day0, day0.AddDate(0, 0, 1), day0.AddDate(0, 0, 2)},
		items: []providers.OrderItem{
			&mockItem{name: "Milk", price: 50},
			&mockItem{name: "Charger", price: 60},
		},
	}
	merged := &monarch.Transaction{ID: "t50", Amount: -110, Notes: MergeNote([]float64{50, 30, 30}), Date: toMonarchDate(day0)}
	first := &monarch.Transaction{ID: "t30a", Amount: -30, Date: toMonarchDate(day0.AddDate(0, 0, 1))}
	second := &monarch.Transaction{ID: "t30b", Amount: -30, Date: toMonarchDate(day0.AddDate(0, 0, 2))}
	e := newMergeEnv()

	res, err := e.amazon().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged, first, second}, map[string]bool{}, rvCategories, nil, false)

	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "and t30a, t30b match", "each named once")
	assert.Empty(t, e.mon.updateSplits)
}

// Review (#217): a pairing to the cent exists only if $50 pairs with $49.99;
// pairing it with $50.01 first leaves the rest unpaired. The $20 leftover is
// still looked for near its own date.
func TestAmazonHandler_UnrecordedMerge_PairingNeedsTheWholeSet(t *testing.T) {
	day0 := time.Now().AddDate(0, 0, -25)
	order := &mockAmazonOrder{
		id: "112-WHOLE-SET", date: day0, total: 120.01, subtotal: 120.01,
		bankCharges: []float64{50.01, 49.99, 20},
		chargeDates: []time.Time{day0.AddDate(0, 0, 10), day0, day0.AddDate(0, 0, 20)},
		items: []providers.OrderItem{
			&mockItem{name: "Milk", price: 60.01},
			&mockItem{name: "Charger", price: 60},
		},
	}
	merged := &monarch.Transaction{ID: "t50", Amount: -120.01, Notes: MergeNote([]float64{50, 50.01, 20}), Date: toMonarchDate(day0)}
	leftover := &monarch.Transaction{ID: "t20", Amount: -20, Date: toMonarchDate(day0.AddDate(0, 0, 20))}
	e := newMergeEnv()

	res, err := e.amazon().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged, leftover}, map[string]bool{}, rvCategories, nil, false)

	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "t20")
	assert.Empty(t, e.mon.updateSplits)
}

// Review (#217): the note can't say which of two $50 charges is left, so the
// leftover is looked for near both of their dates.
func TestAmazonHandler_UnrecordedMerge_RepeatedAmountIsLookedForNearEachDate(t *testing.T) {
	day0 := time.Now().AddDate(0, 0, -25)
	order := &mockAmazonOrder{
		id: "112-TWO-FIFTIES", date: day0, total: 120, subtotal: 120,
		bankCharges: []float64{20, 50, 50},
		chargeDates: []time.Time{day0.AddDate(0, 0, 10), day0.AddDate(0, 0, 20), day0},
		items: []providers.OrderItem{
			&mockItem{name: "Milk", price: 60},
			&mockItem{name: "Charger", price: 60},
		},
	}
	merged := &monarch.Transaction{ID: "t50", Amount: -120, Notes: MergeNote([]float64{50, 50, 20}), Date: toMonarchDate(day0)}
	leftover := &monarch.Transaction{ID: "t50b", Amount: -50, Date: toMonarchDate(day0.AddDate(0, 0, 20))}
	e := newMergeEnv()

	res, err := e.amazon().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged, leftover}, map[string]bool{}, rvCategories, nil, false)

	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "t50b")
	assert.Empty(t, e.mon.updateSplits)
}

// Review (#217): two transactions fit the same note charge in its date
// window. Either may be the leftover, so both are held and named.
func TestAmazonHandler_UnrecordedMerge_EveryPossibleLeftoverIsNamed(t *testing.T) {
	day0 := time.Now().AddDate(0, 0, -10)
	order := &mockAmazonOrder{
		id: "112-TWO-CANDIDATES", date: day0, total: 100, subtotal: 100,
		bankCharges: []float64{50, 30, 20},
		chargeDates: []time.Time{day0, day0.AddDate(0, 0, 1), day0.AddDate(0, 0, 2)},
		items: []providers.OrderItem{
			&mockItem{name: "Milk", price: 40},
			&mockItem{name: "Charger", price: 60},
		},
	}
	merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote([]float64{50, 30, 20}), Date: toMonarchDate(day0)}
	closer := &monarch.Transaction{ID: "t30a", Amount: -30, Date: toMonarchDate(day0.AddDate(0, 0, 1))}
	farther := &monarch.Transaction{ID: "t30b", Amount: -30, Date: toMonarchDate(day0.AddDate(0, 0, 3))}
	used := map[string]bool{}
	e := newMergeEnv()

	res, err := e.amazon().ProcessOrder(context.Background(), order, []*monarch.Transaction{merged, closer, farther}, used, rvCategories, nil, false)

	require.Error(t, err)
	assert.Nil(t, res)
	assert.Contains(t, err.Error(), "and t30a, t30b match")
	assert.True(t, used["t30b"], "held from later orders this run")
	assert.Empty(t, e.mon.updateSplits)
}

// Review (#217): a possible leftover that is still pending means nothing is
// written yet, but the posted ones found with it stay reserved, so a later
// order can't match them this run.
func TestAmazonHandler_UnrecordedMerge_PendingCandidateStillReservesTheSet(t *testing.T) {
	day0 := time.Now().AddDate(0, 0, -10)
	order := &mockAmazonOrder{
		id: "112-PENDING-CANDIDATE", date: day0, total: 100, subtotal: 100,
		bankCharges: []float64{50, 30, 20},
		chargeDates: []time.Time{day0, day0.AddDate(0, 0, 1), day0.AddDate(0, 0, 2)},
		items: []providers.OrderItem{
			&mockItem{name: "Milk", price: 40},
			&mockItem{name: "Charger", price: 60},
		},
	}
	merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote([]float64{50, 30, 20}), Date: toMonarchDate(day0)}
	posted30 := &monarch.Transaction{ID: "t30", Amount: -30, Date: toMonarchDate(day0.AddDate(0, 0, 1))}
	posted20 := &monarch.Transaction{ID: "t20", Amount: -20, Date: toMonarchDate(day0.AddDate(0, 0, 2))}
	pending30 := &monarch.Transaction{ID: "p30", Amount: -30, Pending: true, Date: toMonarchDate(day0.AddDate(0, 0, 3))}
	used := map[string]bool{}
	e := newMergeEnv()
	var logs bytes.Buffer
	handler := NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), e.merger, splitter.NewSplitter(e.cat), e.mon,
		slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))

	res, err := handler.ProcessOrder(context.Background(), order, []*monarch.Transaction{merged, posted30, posted20, pending30}, used, rvCategories, nil, false)

	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, SkipReasonAwaitingPosting, res.SkipReason)
	for _, id := range []string{"t50", "t30", "t20", "p30"} {
		assert.True(t, used[id], "%s reserved", id)
	}
	for _, id := range []string{"t50", "t30", "t20", "p30"} {
		assert.Contains(t, logs.String(), id, "the warning names the merged transaction and every possible leftover")
	}
	assert.Empty(t, e.mon.updateSplits)
	assert.Empty(t, e.merger.calls)
}

// byID maps each transaction's ID to it, as the orchestrator passes the
// recorded transactions Monarch still has.
func byID(txns ...*monarch.Transaction) map[string]*monarch.Transaction {
	m := make(map[string]*monarch.Transaction, len(txns))
	for _, txn := range txns {
		if txn != nil {
			m[txn.ID] = txn
		}
	}
	return m
}
