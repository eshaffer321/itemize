package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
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

func TestMergeCharges_PreMergeSnapshotErrorNotWrappedAsUnfinishedMerge(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	failure := errors.Join(ErrPreMergeSnapshot, errors.New("disk full"))

	merged, err := mergeCharges(context.Background(), &mockConsolidator{err: failure}, txns, order, false)

	assert.ErrorIs(t, err, ErrPreMergeSnapshot)
	assert.Nil(t, merged)
	var unfinished *UnfinishedMergeError
	assert.False(t, errors.As(err, &unfinished), "pre-write snapshot failure must not record an unfinished merge")
}

func TestMergeCharges_PropagatesDeleteErrWithFailedDeletions(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	deleteErr := fmt.Errorf("failed to delete 2 of 2 transactions: %w", clients.ErrMonarchAuth)
	mc := &mockConsolidator{
		result: &ConsolidationResult{
			ConsolidatedTransaction: &monarch.Transaction{ID: "t50", Amount: -100},
			FailedDeletions:         []string{"t30", "t20"},
			DeleteErr:               deleteErr,
		},
	}

	merged, err := mergeCharges(context.Background(), mc, txns, order, false)
	assert.Nil(t, merged)
	require.ErrorIs(t, err, clients.ErrMonarchAuth)
	assert.True(t, clients.IsMonarchAuthError(err))
	var unfinished *UnfinishedMergeError
	require.ErrorAs(t, err, &unfinished)
	assert.Equal(t, []string{"t30", "t20"}, unfinished.Undeleted)
	assert.Equal(t, map[string]float64{"t30": -30, "t20": -20}, unfinished.Amounts)
	assert.True(t, unfinished.UpdateConfirmed)
	assert.Equal(t, "merged charges into transaction t50 but could not delete t30, t20, so Monarch counts those charges twice until the next sync deletes them: failed to delete 2 of 2 transactions: "+clients.ErrMonarchAuth.Error(), err.Error())
	assert.NotContains(t, err.Error(), "if the merge into transaction")
}

// Review (#217): the merge's update landed (the merged transaction carries its
// note) but the amount was changed since, while recorded leftovers are still
// in Monarch, counted twice. Matching afresh could leave them behind and
// overwrite the record of them, so the order stops until they're settled:
// deleted, or kept by taking the merge note off.
func TestRecordedMerge_ChangedAmountWithLeftoversStops(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	merge := UnfinishedMerge{Merged: "t50", Undeleted: []string{"t30", "t20"}, Total: 100}
	changed := &monarch.Transaction{ID: "t50", Amount: -90, Notes: MergeNote(order.bankCharges), Date: toMonarchDate(now)}

	discard := slog.New(slog.DiscardHandler)
	set, err := recordedMerge(recordedState(merge, changed, txns[1], txns[2]), discard, map[string]bool{})
	require.Error(t, err)
	assert.Nil(t, set)
	for _, id := range []string{"t50", "t30", "t20"} {
		assert.Contains(t, err.Error(), id)
	}

	set, err = recordedMerge(recordedState(merge, changed), discard, map[string]bool{})
	require.NoError(t, err)
	assert.Nil(t, set, "no leftover left: the order is matched afresh")

	// Without the note, the update is taken as never landed, and the order is
	// matched afresh. The note may have been taken off by hand, though, so the
	// recorded charges are named for the user to check.
	unnoted := *changed
	unnoted.Notes = ""
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	set, err = recordedMerge(recordedState(merge, &unnoted, txns[1], txns[2]), logger, map[string]bool{})
	require.NoError(t, err)
	assert.Nil(t, set)
	for _, id := range []string{"t50", "t30", "t20"} {
		assert.Contains(t, logs.String(), id)
	}
}

// Review (#217): a recorded leftover is deleted by ID only while it is still
// the charge that went into the merged transaction: the amount recorded with
// the merge, or, for a merge recorded without amounts, at least a charge. A
// leftover corrected since is left for the user to reconcile.
func TestRecordedMerge_ChangedLeftoverStops(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	merged := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.bankCharges), Date: toMonarchDate(now)}
	recorded := map[string]float64{"t30": -30, "t20": -20}
	with := func(amount float64) *monarch.Transaction {
		changed := *txns[2]
		changed.Amount = amount
		return &changed
	}

	for name, tc := range map[string]struct {
		amounts map[string]float64
		t20     *monarch.Transaction
	}{
		"now a credit":                    {recorded, with(20)},
		"now a credit, no amounts stored": {nil, with(20)},
		"now zero, no amounts stored":     {nil, with(0)},
		"another amount":                  {recorded, with(-15)},
		"a cent more":                     {recorded, with(-20.01)},
		"a cent less":                     {recorded, with(-19.99)},
	} {
		t.Run(name, func(t *testing.T) {
			merge := UnfinishedMerge{Merged: "t50", Undeleted: []string{"t30", "t20"}, Total: 100, Amounts: tc.amounts}
			set, err := recordedMerge(recordedState(merge, merged, txns[1], tc.t20), slog.New(slog.DiscardHandler), map[string]bool{})
			require.Error(t, err)
			assert.Nil(t, set)
			assert.Contains(t, err.Error(), "t20")
			assert.NotContains(t, err.Error(), "t30")
		})
	}

	merge := UnfinishedMerge{Merged: "t50", Undeleted: []string{"t30", "t20"}, Total: 100, Amounts: recorded}
	set, err := recordedMerge(recordedState(merge, merged, txns[1], with(-20.004)), slog.New(slog.DiscardHandler), map[string]bool{})
	require.NoError(t, err)
	assert.Len(t, set, 3, "unchanged to the cent: resumed")
}

// Review (#217): a merge that fails records the amount of each charge it may
// have left, for the next sync to check before deleting it.
func TestMergeCharges_RecordsLeftoverAmounts(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)

	_, err := mergeCharges(context.Background(), &mockConsolidator{err: errors.New("update failed")}, txns, order, false)
	var unfinished *UnfinishedMergeError
	require.ErrorAs(t, err, &unfinished)
	assert.Equal(t, map[string]float64{"t30": -30, "t20": -20}, unfinished.Amounts)

	_, err = mergeCharges(context.Background(), &mergeFake{undeletable: map[string]bool{"t20": true}}, txns, order, false)
	require.ErrorAs(t, err, &unfinished)
	assert.Equal(t, map[string]float64{"t20": -20}, unfinished.Amounts)
}

// Review (#217): a recorded merged transaction that Monarch now shows as a
// credit isn't the purchase itemize merged. The merge isn't resumed, with or
// without leftovers, and the order stops with the transaction named.
func TestRecordedMerge_CreditPrimaryStops(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	credit := &monarch.Transaction{ID: "t50", Amount: 100, Notes: MergeNote(order.bankCharges), Date: toMonarchDate(now)}
	merge := UnfinishedMerge{Merged: "t50", Undeleted: []string{"t30", "t20"}, Total: 100}

	for name, present := range map[string][]*monarch.Transaction{
		"with leftovers": {credit, txns[1], txns[2]},
		"none left":      {credit},
	} {
		t.Run(name, func(t *testing.T) {
			set, err := recordedMerge(recordedState(merge, present...), slog.New(slog.DiscardHandler), map[string]bool{})
			require.Error(t, err)
			assert.Nil(t, set)
			assert.Contains(t, err.Error(), "t50")
			assert.Contains(t, err.Error(), "credit")
		})
	}
}

// A recorded charge that posted under a new ID is resumed under that ID, and
// checked against the orders that took it under that ID.
func TestRecordedMerge_FollowsRedirectedCharges(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	primary := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.bankCharges), Date: toMonarchDate(now)}
	merge := UnfinishedMerge{Merged: "t50", Undeleted: []string{"t30", "t20"}, Total: 100}
	posted := *txns[2]
	posted.ID = "t20b"
	present := map[string]*monarch.Transaction{"t50": primary, "t30": txns[1], "t20": &posted}

	discard := slog.New(slog.DiscardHandler)
	set, err := recordedMerge(recordedMergeState{merge: merge, present: present}, discard, map[string]bool{})
	require.NoError(t, err)
	assert.Equal(t, []string{"t50", "t30", "t20b"}, transactionIDs(set))

	_, err = recordedMerge(recordedMergeState{merge: merge, present: present}, discard, map[string]bool{"t20b": true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "t20b")

	present["t30"] = &posted
	set, err = recordedMerge(recordedMergeState{merge: merge, present: present}, discard, map[string]bool{})
	require.NoError(t, err)
	assert.Equal(t, []string{"t50", "t20b"}, transactionIDs(set), "two recorded IDs that lead to one transaction delete it once")
}

// A recorded merge is resumed only while the merged transaction carries the
// merged total: otherwise the update may never have landed, or the amount
// was changed since.
func TestRecordedMerge_RequiresMergedTotal(t *testing.T) {
	now := time.Now()
	order, txns := amazonThreeChargeOrder(now)
	primary := &monarch.Transaction{ID: "t50", Amount: -100, Notes: MergeNote(order.bankCharges), Date: toMonarchDate(now)}
	merge := UnfinishedMerge{Merged: "t50", Undeleted: []string{"t30", "t20"}, Total: 100.05}

	discard := slog.New(slog.DiscardHandler)
	set, err := recordedMerge(recordedState(merge, primary, txns[1], txns[2]), discard, map[string]bool{})
	require.NoError(t, err)
	assert.Nil(t, set)

	merge.Total = 100
	set, err = recordedMerge(recordedState(merge, primary, txns[1], txns[2]), discard, map[string]bool{})
	require.NoError(t, err)
	require.Len(t, set, 3)
	assert.Equal(t, []string{"t50", "t30", "t20"}, []string{set[0].ID, set[1].ID, set[2].ID})

	set, err = recordedMerge(recordedState(merge, primary, txns[1], txns[2]), discard, map[string]bool{"t50": true})
	require.Error(t, err, "the merge into a transaction another order now owns is not dropped silently")
	assert.Nil(t, set)
	for _, id := range []string{"t50", "t30", "t20"} {
		assert.Contains(t, err.Error(), id)
	}

	unnoted := *primary
	unnoted.Notes = "Groceries: Milk"
	set, err = recordedMerge(recordedState(merge, &unnoted, txns[1], txns[2]), discard, map[string]bool{"t50": true})
	require.Error(t, err, "the other order may have overwritten the merge note on the merged total")
	assert.Nil(t, set)

	other := *primary
	other.Amount = -50
	set, err = recordedMerge(recordedState(merge, &other, txns[1], txns[2]), discard, map[string]bool{"t50": true})
	require.Error(t, err, "a claimed transaction that still carries the merge note is reported")
	assert.Nil(t, set)

	unmerged := *primary
	unmerged.Amount = -50
	unmerged.Notes = ""
	set, err = recordedMerge(recordedState(merge, &unmerged, txns[1], txns[2]), discard, map[string]bool{"t50": true})
	require.NoError(t, err)
	assert.Nil(t, set, "with neither the merged total nor the merge note, the update may never have landed")

	set, err = recordedMerge(recordedMergeState{}, discard, map[string]bool{})
	require.NoError(t, err)
	assert.Nil(t, set, "nothing recorded")
}

func TestUnfinishedMergeError(t *testing.T) {
	partial := &UnfinishedMergeError{UnfinishedMerge: UnfinishedMerge{Merged: "t50", Undeleted: []string{"t30", "t20"}}}
	assert.Contains(t, partial.Error(), "could not delete t30, t20")
	assert.NoError(t, partial.Unwrap())

	confirmed := &UnfinishedMergeError{UnfinishedMerge: UnfinishedMerge{Merged: "t50", Undeleted: []string{"t30", "t20"}}, UpdateConfirmed: true}
	assert.Equal(t, "merged charges into transaction t50 but could not delete t30, t20, so Monarch counts those charges twice until the next sync deletes them", confirmed.Error())

	failure := errors.New("update failed")
	ambiguous := &UnfinishedMergeError{UnfinishedMerge: UnfinishedMerge{Merged: "t50", Undeleted: []string{"t30", "t20"}}, Err: failure}
	assert.Equal(t, "update failed; if the merge into transaction t50 reached Monarch, the next sync deletes t30, t20", ambiguous.Error())
	assert.ErrorIs(t, ambiguous, failure)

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

func TestChargeDateCandidates(t *testing.T) {
	d0, d1, d2 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 11, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 21, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		note     []float64
		provider []float64
		dates    []time.Time
		want     [][]time.Time
	}{
		{"reordered, exact", []float64{50, 30, 20}, []float64{20, 50, 30}, []time.Time{d2, d0, d1}, [][]time.Time{{d0}, {d1}, {d2}}},
		{"a cent apart: exact date first, then the other it can pair with", []float64{50, 49.99, 20}, []float64{49.99, 50, 20}, []time.Time{d2, d0, d1}, [][]time.Time{{d0, d2}, {d2, d0}, {d1}}},
		{"only a cent off", []float64{50.01, 30}, []float64{30, 50}, []time.Time{d1, d0}, [][]time.Time{{d0}, {d1}}},
		{"pairs only one way", []float64{50, 49.99}, []float64{50.01, 50}, []time.Time{d0, d1}, [][]time.Time{{d0}, {d1}}},
		{"repeated amount takes both dates", []float64{50, 50}, []float64{50, 50}, []time.Time{d0, d1}, [][]time.Time{{d0, d1}, {d0, d1}}},
		{"same date listed once", []float64{50, 50}, []float64{50, 50}, []time.Time{d0, d0}, [][]time.Time{{d0}, {d0}}},
		{"don't pair up", []float64{50, 30}, []float64{50, 25}, []time.Time{d0, d1}, nil},
		{"dates unknown", []float64{50, 30}, []float64{50, 30}, nil, nil},
		{"fewer charges", []float64{50, 30}, []float64{80}, []time.Time{d0}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, chargeDateCandidates(tt.note, tt.provider, tt.dates))
		})
	}
}
