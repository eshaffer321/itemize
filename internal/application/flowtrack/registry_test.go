package flowtrack

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type sampleSnap struct {
	ID    string
	State string
	Err   string
}

func TestFlow_SnapshotCancelAndClearCancel(t *testing.T) {
	now := time.Now().UTC()
	canceled := 0
	f := NewFlow(sampleSnap{ID: "f1", State: "pending"}, func() { canceled++ }, now)

	assert.Equal(t, "pending", f.Snapshot(nil).State)
	cloned := f.Snapshot(func(s sampleSnap) sampleSnap {
		s.State += "-cloned"
		return s
	})
	assert.Equal(t, "pending-cloned", cloned.State)

	// Rejecting cancel leaves state and hook intact.
	ok := f.Cancel(now.Add(time.Second), context.Canceled, func(s *sampleSnap, _ error) bool {
		return s.State == "other"
	})
	assert.False(t, ok)
	assert.Equal(t, 0, canceled)

	// Accepting cancel updates state, clears hook, and invokes hook once outside lock.
	ok = f.Cancel(now.Add(2*time.Second), context.Canceled, func(s *sampleSnap, cause error) bool {
		if s.State != "pending" {
			return false
		}
		s.State = "canceled"
		s.Err = cause.Error()
		return true
	})
	assert.True(t, ok)
	assert.Equal(t, 1, canceled)
	assert.Equal(t, "canceled", f.Snapshot(nil).State)
	assert.Nil(t, f.ClearCancel())

	// ClearCancel returns stored hook once on non-canceled flow.
	cleaned := 0
	f2 := NewFlow(sampleSnap{ID: "f2", State: "pending"}, func() { cleaned++ }, now)
	hook := f2.ClearCancel()
	require.NotNil(t, hook)
	hook()
	assert.Equal(t, 1, cleaned)
	assert.Nil(t, f2.ClearCancel())
}

func TestRegistry_PutPutIfFindSnapshotAndPrune(t *testing.T) {
	reg := NewRegistry[*Flow[sampleSnap]](2)
	base := time.Now().UTC()

	termInfo := func(f *Flow[sampleSnap]) (bool, time.Time) {
		var isTerm bool
		var ts time.Time
		f.WithLock(func(snap *sampleSnap, _ *error, _ *func(), updatedAt *time.Time) {
			isTerm = snap.State != "pending"
			ts = *updatedAt
		})
		return isTerm, ts
	}

	active := NewFlow(sampleSnap{ID: "active", State: "pending"}, nil, base)
	require.NoError(t, reg.PutWithPolicy(" active ", active, PutPolicy[*Flow[sampleSnap]]{TerminalInfo: termInfo}))
	got, ok := reg.Get("active")
	require.True(t, ok)
	assert.Equal(t, active, got)

	// PutWithPolicy rejects when Precheck returns error.
	errLimit := errors.New("limit reached")
	err := reg.PutWithPolicy("blocked", NewFlow(sampleSnap{ID: "blocked", State: "pending"}, nil, base), PutPolicy[*Flow[sampleSnap]]{
		Precheck:     func() error { return errLimit },
		TerminalInfo: termInfo,
	})
	require.ErrorIs(t, err, errLimit)
	_, ok = reg.Get("blocked")
	assert.False(t, ok)

	// PutWithPolicy enforces MaxActive via CountsTowardCap without calling OnAdmit.
	isPending := func(f *Flow[sampleSnap]) bool { return f.Snapshot(nil).State == "pending" }
	assert.Equal(t, 1, reg.Count(isPending))
	admitCalled := false
	err = reg.PutWithPolicy("capped", NewFlow(sampleSnap{ID: "capped", State: "pending"}, nil, base), PutPolicy[*Flow[sampleSnap]]{
		MaxActive:       1,
		CountsTowardCap: isPending,
		OnAdmit:         func(map[string]*Flow[sampleSnap]) { admitCalled = true },
		TerminalInfo:    termInfo,
	})
	require.ErrorIs(t, err, ErrTooManyFlows)
	assert.False(t, admitCalled)

	// Insert 3 terminal entries with ascending timestamps; oldest (t1) is pruned while active + t2 + t3 remain.
	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf("t%d", i)
		tf := NewFlow(sampleSnap{ID: id, State: "completed"}, nil, base.Add(time.Duration(i)*time.Second))
		require.NoError(t, reg.PutWithPolicy(id, tf, PutPolicy[*Flow[sampleSnap]]{TerminalInfo: termInfo}))
	}
	_, hasT1 := reg.Get("t1")
	_, hasT2 := reg.Get("t2")
	_, hasT3 := reg.Get("t3")
	_, hasActive := reg.Get("active")
	assert.False(t, hasT1, "oldest terminal flow must be pruned")
	assert.True(t, hasT2)
	assert.True(t, hasT3)
	assert.True(t, hasActive, "active flows must never be pruned")

	found, ok := reg.Find(func(f *Flow[sampleSnap]) bool {
		return f.Snapshot(nil).ID == "t3"
	})
	require.True(t, ok)
	assert.Equal(t, "t3", found.Snapshot(nil).ID)

	_, ok = reg.Find(func(_ *Flow[sampleSnap]) bool { return false })
	assert.False(t, ok)

	assert.Len(t, reg.Snapshot(), 3)

	// Marking active as terminal and pruning drops t2 (now oldest terminal).
	active.WithLock(func(snap *sampleSnap, _ *error, _ *func(), updatedAt *time.Time) {
		snap.State = "completed"
		*updatedAt = base.Add(10 * time.Second)
	})
	reg.Prune(termInfo)
	_, hasT2After := reg.Get("t2")
	assert.False(t, hasT2After)
	assert.Len(t, reg.Snapshot(), 2)

	// DefaultMaxTerminal fallback when <= 0, plus CancelAll and MarkCanceled.
	defReg := NewRegistry[*Flow[sampleSnap]](0)
	assert.Equal(t, DefaultMaxTerminal, defReg.maxTerminal)
	hookCalls := 0
	pending := NewFlow(sampleSnap{ID: "p1", State: "pending"}, func() { hookCalls++ }, base)
	require.NoError(t, defReg.PutWithPolicy("p1", pending, PutPolicy[*Flow[sampleSnap]]{TerminalInfo: termInfo}))
	var deferredHook func()
	defReg.CancelAll(func(f *Flow[sampleSnap]) {
		ok, hook := f.MarkCanceled(base.Add(time.Second), context.Canceled, func(s *sampleSnap, _ error) bool {
			s.State = "canceled"
			return true
		})
		assert.True(t, ok)
		deferredHook = hook
	})
	assert.Equal(t, 0, hookCalls, "MarkCanceled must defer hook execution to caller")
	require.NotNil(t, deferredHook)
	deferredHook()
	assert.Equal(t, 1, hookCalls)
	assert.Equal(t, "canceled", pending.Snapshot(nil).State)
}
