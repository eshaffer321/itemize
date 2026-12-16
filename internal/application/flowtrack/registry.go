// Package flowtrack provides a thread-safe bounded registry and synchronized
// flow handle shared by application/auth and application/connect.
package flowtrack

import (
	"errors"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultFlowTimeout is the default lifetime for a tracked interactive login flow.
	DefaultFlowTimeout = 5 * time.Minute
	// DefaultMaxConcurrent is the default cap on concurrent active interactive flows.
	DefaultMaxConcurrent = 4
	// DefaultMaxTerminal is the default cap on retained terminal flow snapshots.
	DefaultMaxTerminal = 64
)

// ErrTooManyFlows indicates that the global cap on concurrent active flows has been reached.
var ErrTooManyFlows = errors.New("too many concurrent flows")

// Flow synchronizes point-in-time snapshot state, cancellation, terminal error,
// and modification timestamps for a single tracked interactive flow.
type Flow[S any] struct {
	mu        sync.Mutex
	snapshot  S
	cancel    func()
	termErr   error
	updatedAt time.Time
}

// NewFlow constructs a Flow with initial snapshot state, optional cancel hook,
// and initial timestamp.
func NewFlow[S any](initial S, cancel func(), now time.Time) *Flow[S] {
	return &Flow[S]{
		snapshot:  initial,
		cancel:    cancel,
		updatedAt: now,
	}
}

// Snapshot returns a point-in-time copy of the flow's snapshot. If clone is
// non-nil, it is applied while holding the flow mutex to deep-copy reference fields.
func (f *Flow[S]) Snapshot(clone func(S) S) S {
	f.mu.Lock()
	defer f.mu.Unlock()
	if clone != nil {
		return clone(f.snapshot)
	}
	return f.snapshot
}

// WithLock runs fn while holding the flow mutex so callers can inspect or
// atomically transition snapshot, terminal error, cancel hook, and timestamp.
func (f *Flow[S]) WithLock(fn func(snap *S, termErr *error, cancel *func(), updatedAt *time.Time)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(&f.snapshot, &f.termErr, &f.cancel, &f.updatedAt)
}

// MarkCanceled transitions the flow to a canceled/terminal state if apply
// returns true, clears any stored cancel hook under the lock, and returns the
// cleared hook so the caller can invoke it after releasing outer locks.
func (f *Flow[S]) MarkCanceled(now time.Time, cause error, apply func(snap *S, cause error) bool) (bool, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if apply != nil && !apply(&f.snapshot, cause) {
		return false, nil
	}
	f.termErr = cause
	f.updatedAt = now
	cancel := f.cancel
	f.cancel = nil
	return true, cancel
}

// Cancel transitions the flow to a canceled/terminal state if apply returns true,
// clears the stored cancel hook under the lock, and invokes it outside the lock.
func (f *Flow[S]) Cancel(now time.Time, cause error, apply func(snap *S, cause error) bool) bool {
	ok, cancel := f.MarkCanceled(now, cause, apply)
	if ok && cancel != nil {
		cancel()
	}
	return ok
}

// ClearCancel atomically removes and returns any stored cancel hook so the
// caller can invoke it outside the flow mutex.
func (f *Flow[S]) ClearCancel() func() {
	f.mu.Lock()
	cancel := f.cancel
	f.cancel = nil
	f.mu.Unlock()
	return cancel
}

// Registry stores active and recently completed flows keyed by flow ID,
// providing synchronized lookup, insertion, search, enumeration, and bounded
// pruning of the oldest terminal entries.
type Registry[T any] struct {
	mu          sync.RWMutex
	maxTerminal int
	flows       map[string]T
}

// NewRegistry constructs a Registry retaining at most maxTerminal terminal
// entries (defaulting to DefaultMaxTerminal when maxTerminal <= 0).
func NewRegistry[T any](maxTerminal int) *Registry[T] {
	if maxTerminal <= 0 {
		maxTerminal = DefaultMaxTerminal
	}
	return &Registry[T]{
		maxTerminal: maxTerminal,
		flows:       make(map[string]T),
	}
}

// Get looks up a flow by trimmed ID.
func (r *Registry[T]) Get(id string) (T, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	v, ok := r.flows[strings.TrimSpace(id)]
	return v, ok
}

// Put stores flow under id and prunes excess terminal entries.
func (r *Registry[T]) Put(id string, flow T, terminalInfo func(T) (bool, time.Time)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flows[strings.TrimSpace(id)] = flow
	r.pruneLocked(terminalInfo)
}

// PutPolicy configures atomic admission checks when registering a new flow.
type PutPolicy[T any] struct {
	MaxActive       int
	Precheck        func() error
	CountsTowardCap func(T) bool
	OnAdmit         func(flows map[string]T)
	TerminalInfo    func(T) (bool, time.Time)
}

// PutWithPolicy atomically validates policy.Precheck (if non-nil), enforces that
// fewer than policy.MaxActive existing flows satisfy policy.CountsTowardCap
// (returning ErrTooManyFlows otherwise), invokes policy.OnAdmit (if non-nil, e.g.
// to mark superseded same-key flows canceled while holding the registry lock),
// inserts flow under id, and prunes excess terminal entries.
func (r *Registry[T]) PutWithPolicy(id string, flow T, policy PutPolicy[T]) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if policy.Precheck != nil {
		if err := policy.Precheck(); err != nil {
			return err
		}
	}
	if policy.MaxActive > 0 && policy.CountsTowardCap != nil {
		active := 0
		for _, existing := range r.flows {
			if policy.CountsTowardCap(existing) {
				active++
			}
		}
		if active >= policy.MaxActive {
			return ErrTooManyFlows
		}
	}
	if policy.OnAdmit != nil {
		policy.OnAdmit(r.flows)
	}
	r.flows[strings.TrimSpace(id)] = flow
	r.pruneLocked(policy.TerminalInfo)
	return nil
}

// Count returns the number of registered flows satisfying pred.
func (r *Registry[T]) Count(pred func(T) bool) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	count := 0
	for _, v := range r.flows {
		if pred(v) {
			count++
		}
	}
	return count
}

// CancelAll invokes cancelFn for every flow in a point-in-time snapshot without
// holding the registry lock.
func (r *Registry[T]) CancelAll(cancelFn func(T)) {
	if cancelFn == nil {
		return
	}
	for _, v := range r.Snapshot() {
		cancelFn(v)
	}
}

// Find returns the first registered flow satisfying pred.
func (r *Registry[T]) Find(pred func(T) bool) (T, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, v := range r.flows {
		if pred(v) {
			return v, true
		}
	}
	var zero T
	return zero, false
}

// Snapshot returns a point-in-time slice of all registered flows.
func (r *Registry[T]) Snapshot() []T {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]T, 0, len(r.flows))
	for _, v := range r.flows {
		out = append(out, v)
	}
	return out
}

// Prune evicts the oldest terminal flows exceeding maxTerminal.
func (r *Registry[T]) Prune(terminalInfo func(T) (bool, time.Time)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(terminalInfo)
}

func (r *Registry[T]) pruneLocked(terminalInfo func(T) (bool, time.Time)) {
	if terminalInfo == nil || len(r.flows) <= r.maxTerminal {
		return
	}
	type terminalEntry struct {
		id        string
		updatedAt time.Time
	}
	var terminal []terminalEntry
	for id, flow := range r.flows {
		if isTerm, ts := terminalInfo(flow); isTerm {
			terminal = append(terminal, terminalEntry{id: id, updatedAt: ts})
		}
	}
	if len(terminal) <= r.maxTerminal {
		return
	}
	sort.Slice(terminal, func(i, j int) bool {
		return terminal[i].updatedAt.Before(terminal[j].updatedAt)
	})
	for i := 0; i < len(terminal)-r.maxTerminal; i++ {
		delete(r.flows, terminal[i].id)
	}
}
