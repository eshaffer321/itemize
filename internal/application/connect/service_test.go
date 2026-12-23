package connect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/application/flowtrack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeConnector struct {
	desc           TargetDescriptor
	normalizeFn    func(req Request) (string, error)
	statusFn       func(ctx context.Context) (TargetStatus, error)
	connectFn      func(ctx context.Context, req Request, emit func(state, msg string), commit CommitFunc) (*ConnectionSummary, error)
	disconnectFn   func(ctx context.Context, account string) error
	disconnectHits atomic.Int32
}

func (f *fakeConnector) Descriptor() TargetDescriptor { return f.desc }

func (f *fakeConnector) NormalizeAccount(req Request) (string, error) {
	if f.normalizeFn != nil {
		return f.normalizeFn(req)
	}
	return req.Account, nil
}

func (f *fakeConnector) Status(ctx context.Context) (TargetStatus, error) {
	if f.statusFn != nil {
		return f.statusFn(ctx)
	}
	return TargetStatus{}, nil
}

func (f *fakeConnector) Connect(ctx context.Context, req Request, emit func(state, msg string), commit CommitFunc) (*ConnectionSummary, error) {
	if f.connectFn != nil {
		return f.connectFn(ctx, req, emit, commit)
	}
	return &ConnectionSummary{Target: f.desc.Name, Account: req.Account, StorageBackend: "file"}, nil
}

func (f *fakeConnector) Disconnect(ctx context.Context, account string) (*DisconnectSummary, error) {
	f.disconnectHits.Add(1)
	if f.disconnectFn != nil {
		if err := f.disconnectFn(ctx, account); err != nil {
			return nil, err
		}
	}
	return &DisconnectSummary{Target: f.desc.Name, Account: account}, nil
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestService_NormalizeAccountDedupReplacementAndFlowCap(t *testing.T) {
	svc := NewService(discardLogger())

	var (
		mu             sync.Mutex
		startedOrder   []string
		canceledEvents []string
		releaseAll     = make(chan struct{})
	)
	firstEntered := make(chan struct{})
	firstExited := make(chan struct{})

	var callNum atomic.Int32
	amz := &fakeConnector{
		desc: TargetDescriptor{Name: "amazon", DisplayName: "Amazon", SupportsAccounts: true},
		normalizeFn: func(req Request) (string, error) {
			if req.Account != "" {
				return req.Account, nil
			}
			if req.CookieFile != "" || req.ProfileDir != "" {
				p := req.CookieFile
				if p == "" {
					p = req.ProfileDir
				}
				return "file:" + filepath.Clean(p), nil
			}
			return "default", nil
		},
		connectFn: func(ctx context.Context, req Request, emit func(state, msg string), _ CommitFunc) (*ConnectionSummary, error) {
			n := callNum.Add(1)
			emit(StateWaitingForLogin, "waiting")
			mu.Lock()
			startedOrder = append(startedOrder, fmt.Sprintf("%d:%s", n, req.Account))
			mu.Unlock()
			if n == 1 {
				close(firstEntered)
				defer close(firstExited)
			}
			select {
			case <-ctx.Done():
				mu.Lock()
				canceledEvents = append(canceledEvents, fmt.Sprintf("%d:%s", n, req.Account))
				mu.Unlock()
				return nil, ctx.Err()
			case <-releaseAll:
				return &ConnectionSummary{Target: "amazon", Account: req.Account, StorageBackend: "file"}, nil
			}
		},
	}
	svc.Register(amz)

	// Start returns immediately (<100ms) with StateStarting.
	startedAt := time.Now()
	snap1, err := svc.Start(t.Context(), Request{Target: "amazon", Account: ""})
	require.NoError(t, err)
	assert.Less(t, time.Since(startedAt), 250*time.Millisecond)
	assert.Equal(t, StateStarting, snap1.State)
	assert.Equal(t, "default", snap1.Account)
	<-firstEntered

	// Starting ("amazon", "default") must normalize to the same flow key,
	// cancel & await snap1 BEFORE starting the replacement.
	snap2, err := svc.Start(t.Context(), Request{Target: "amazon", Account: "default"})
	require.NoError(t, err)
	assert.NotEqual(t, snap1.ID, snap2.ID)
	select {
	case <-firstExited:
	default:
		t.Fatal("replacement Start returned before prior same-key flow finished exiting")
	}

	// Verify 3 more distinct keys (including legacy -cookie-file paths) reach the 4-flow cap.
	snap3, err := svc.Start(t.Context(), Request{Target: "amazon", Account: "wife"})
	require.NoError(t, err)
	snap4, err := svc.Start(t.Context(), Request{Target: "amazon", CookieFile: "/tmp/a.json"})
	require.NoError(t, err)
	assert.Empty(t, snap4.Account, "file-keyed legacy flow must not leak filesystem path in FlowSnapshot.Account")
	snap5, err := svc.Start(t.Context(), Request{Target: "amazon", CookieFile: "/tmp/b.json"})
	require.NoError(t, err)

	// 5th distinct concurrent flow hits ErrTooManyFlows.
	_, err = svc.Start(t.Context(), Request{Target: "amazon", Account: "extra"})
	require.ErrorIs(t, err, ErrTooManyFlows)

	// Restarting an existing key ("wife") while at 4 active flows succeeds because
	// replacement cancels the prior flow BEFORE checking the 4-flow cap.
	snap3Replacement, err := svc.Start(t.Context(), Request{Target: "amazon", Account: "wife"})
	require.NoError(t, err)
	assert.NotEqual(t, snap3.ID, snap3Replacement.ID)

	close(releaseAll)
	for _, id := range []string{snap2.ID, snap3Replacement.ID, snap4.ID, snap5.ID} {
		sum, wErr := svc.Wait(t.Context(), id)
		require.NoError(t, wErr)
		assert.Equal(t, "amazon", sum.Target)
	}
	assert.NotEmpty(t, canceledEvents)
}

func TestService_CommitBarrierSerializesAgainstCancelFlow(t *testing.T) {
	t.Run("CancelFlow before commit skips persistent write even when validation ignores ctx", func(t *testing.T) {
		svc := NewService(discardLogger())
		inValidation := make(chan struct{})
		finishValidation := make(chan struct{})
		var writeCalled atomic.Bool

		svc.Register(&fakeConnector{
			desc: TargetDescriptor{Name: "amazon", DisplayName: "Amazon", SupportsAccounts: true},
			connectFn: func(_ context.Context, _ Request, emit func(state, msg string), commit CommitFunc) (*ConnectionSummary, error) {
				emit(StateValidating, "validating")
				close(inValidation)
				// Simulate non-context-aware SDK HealthCheck ignoring ctx cancellation.
				<-finishValidation
				if err := commit(func(_ context.Context) error {
					writeCalled.Store(true)
					return nil
				}); err != nil {
					return nil, err
				}
				return &ConnectionSummary{Target: "amazon", StorageBackend: "file"}, nil
			},
		})

		snap, err := svc.Start(t.Context(), Request{Target: "amazon", Account: "default"})
		require.NoError(t, err)
		<-inValidation

		require.NoError(t, svc.CancelFlow(snap.ID))
		close(finishValidation)

		_, waitErr := svc.Wait(t.Context(), snap.ID)
		require.ErrorIs(t, waitErr, context.Canceled)
		assert.False(t, writeCalled.Load(), "canceled flow must never invoke persistent commit write")

		st, err := svc.FlowStatus(snap.ID)
		require.NoError(t, err)
		assert.Equal(t, StateCanceled, st.State)
	})

	t.Run("CancelFlow after commit enters StateCommitting returns ErrFlowNotCancellable and write completes", func(t *testing.T) {
		svc := NewService(discardLogger())
		inCommit := make(chan struct{})
		finishCommit := make(chan struct{})
		var writeCompleted atomic.Bool

		svc.Register(&fakeConnector{
			desc: TargetDescriptor{Name: "monarch", DisplayName: "Monarch", SupportsPaste: true},
			connectFn: func(_ context.Context, _ Request, _ func(state, msg string), commit CommitFunc) (*ConnectionSummary, error) {
				err := commit(func(writeCtx context.Context) error {
					assert.NoError(t, writeCtx.Err())
					close(inCommit)
					<-finishCommit
					writeCompleted.Store(true)
					return nil
				})
				if err != nil {
					return nil, err
				}
				return &ConnectionSummary{Target: "monarch", StorageBackend: "keyring"}, nil
			},
		})

		snap, err := svc.Start(t.Context(), Request{Target: "monarch"})
		require.NoError(t, err)
		<-inCommit

		assert.ErrorIs(t, svc.CancelFlow(snap.ID), ErrFlowNotCancellable)
		// Same-key restart and Disconnect must also reject with ErrFlowCommitting.
		_, restartErr := svc.Start(t.Context(), Request{Target: "monarch"})
		assert.ErrorIs(t, restartErr, ErrFlowCommitting)
		_, discErr := svc.Disconnect(t.Context(), "monarch", "")
		assert.ErrorIs(t, discErr, ErrFlowCommitting)

		close(finishCommit)
		sum, waitErr := svc.Wait(t.Context(), snap.ID)
		require.NoError(t, waitErr)
		assert.True(t, writeCompleted.Load())
		assert.Equal(t, "keyring", sum.StorageBackend)
	})
}

func TestService_DisconnectSerializesAgainstActiveFlowAndCancelAllWaitsForCleanup(t *testing.T) {
	t.Run("Disconnect cancels and awaits active flow before deleting credentials", func(t *testing.T) {
		svc := NewService(discardLogger())
		entered := make(chan struct{})
		var events []string
		var mu sync.Mutex

		svc.Register(&fakeConnector{
			desc: TargetDescriptor{Name: "amazon", DisplayName: "Amazon", SupportsAccounts: true},
			normalizeFn: func(req Request) (string, error) {
				if req.Account == "" {
					return "default", nil
				}
				return req.Account, nil
			},
			connectFn: func(ctx context.Context, _ Request, _ func(state, msg string), commit CommitFunc) (*ConnectionSummary, error) {
				close(entered)
				<-ctx.Done()
				// Brief cleanup delay to prove Disconnect waits until worker finishes.
				time.Sleep(40 * time.Millisecond)
				err := commit(func(_ context.Context) error {
					mu.Lock()
					events = append(events, "committed-after-cancel")
					mu.Unlock()
					return nil
				})
				mu.Lock()
				events = append(events, "worker-exited")
				mu.Unlock()
				return nil, err
			},
			disconnectFn: func(_ context.Context, account string) error {
				mu.Lock()
				events = append(events, "disconnected:"+account)
				mu.Unlock()
				return nil
			},
		})

		_, err := svc.Start(t.Context(), Request{Target: "amazon", Account: ""})
		require.NoError(t, err)
		<-entered

		discSum, discErr := svc.Disconnect(t.Context(), "amazon", "default")
		require.NoError(t, discErr)
		assert.Equal(t, "default", discSum.Account)

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, []string{"worker-exited", "disconnected:default"}, events)
	})

	t.Run("CancelAllFlows blocks until worker cleanup completes", func(t *testing.T) {
		svc := NewService(discardLogger())
		entered := make(chan struct{})
		var cleaned atomic.Bool

		svc.Register(&fakeConnector{
			desc: TargetDescriptor{Name: "monarch", DisplayName: "Monarch"},
			connectFn: func(ctx context.Context, _ Request, _ func(state, msg string), _ CommitFunc) (*ConnectionSummary, error) {
				close(entered)
				<-ctx.Done()
				time.Sleep(50 * time.Millisecond)
				cleaned.Store(true)
				return nil, ctx.Err()
			},
		})

		_, err := svc.Start(t.Context(), Request{Target: "monarch"})
		require.NoError(t, err)
		<-entered

		require.NoError(t, svc.CancelAllFlows(t.Context()))
		assert.True(t, cleaned.Load(), "CancelAllFlows must wait for worker teardown before returning")
	})
}

func TestService_ValidationErrorsTargetsAndExpiry(t *testing.T) {
	svc := NewService(discardLogger())
	svc.Register(&fakeConnector{
		desc: TargetDescriptor{Name: "amazon", DisplayName: "Amazon", SupportsAccounts: true, SupportsPaste: false},
		statusFn: func(_ context.Context) (TargetStatus, error) {
			return TargetStatus{Connected: true, Accounts: []string{"default"}, Source: "file"}, nil
		},
		connectFn: func(ctx context.Context, _ Request, _ func(state, msg string), _ CommitFunc) (*ConnectionSummary, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
		disconnectFn: func(_ context.Context, _ string) error {
			return ErrNotConnected
		},
	})
	svc.Register(&fakeConnector{
		desc: TargetDescriptor{Name: "monarch", DisplayName: "Monarch", SupportsPaste: true},
	})

	targets := svc.Targets(t.Context())
	require.Len(t, targets, 2)
	assert.Equal(t, "amazon", targets[0].Name)
	require.NotNil(t, targets[0].Status)
	assert.True(t, targets[0].Status.Connected)
	assert.Equal(t, "monarch", targets[1].Name)

	_, err := svc.Start(t.Context(), Request{Target: "unknown"})
	assert.ErrorIs(t, err, ErrUnknownTarget)

	_, err = svc.Start(t.Context(), Request{Target: "amazon", PasteInput: "cookie=val"})
	assert.ErrorIs(t, err, ErrPasteUnsupported)

	_, err = svc.Start(t.Context(), Request{Target: "monarch", PasteInput: "cookie=val", BrowserPath: "/usr/bin/chrome"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot combine -paste with -browser")

	_, err = svc.FlowStatus("missing-id")
	assert.ErrorIs(t, err, ErrFlowNotFound)
	assert.ErrorIs(t, svc.CancelFlow("missing-id"), ErrFlowNotFound)
	_, err = svc.Disconnect(t.Context(), "amazon", "default")
	assert.ErrorIs(t, err, ErrNotConnected)
	_, err = svc.Disconnect(t.Context(), "unknown", "")
	assert.ErrorIs(t, err, ErrUnknownTarget)

	// Short timeout transitions flow to StateExpired.
	snap, err := svc.Start(t.Context(), Request{Target: "amazon", Account: "default", Timeout: 25 * time.Millisecond})
	require.NoError(t, err)
	_, waitErr := svc.Wait(t.Context(), snap.ID)
	require.ErrorIs(t, waitErr, context.DeadlineExceeded)
	st, err := svc.FlowStatus(snap.ID)
	require.NoError(t, err)
	assert.Equal(t, StateExpired, st.State)
}

func TestService_CommitWriteFailureReportsRealErrorNotFlowTimeout(t *testing.T) {
	svc := NewService(discardLogger())
	diskErr := errors.New("disk full")

	svc.Register(&fakeConnector{
		desc: TargetDescriptor{Name: "monarch", DisplayName: "Monarch"},
		connectFn: func(_ context.Context, _ Request, _ func(state, msg string), commit CommitFunc) (*ConnectionSummary, error) {
			return nil, commit(func(_ context.Context) error {
				return diskErr
			})
		},
	})

	snap, err := svc.Start(t.Context(), Request{Target: "monarch"})
	require.NoError(t, err)
	_, waitErr := svc.Wait(t.Context(), snap.ID)
	require.ErrorIs(t, waitErr, diskErr)
	st, err := svc.FlowStatus(snap.ID)
	require.NoError(t, err)
	assert.Equal(t, StateFailed, st.State)
}

func TestService_TeardownSerializationWorkerCapShutdownAndCommitWait(t *testing.T) {
	t.Run("CancelFlow while cleaning up still serializes Start, Disconnect, and active cap", func(t *testing.T) {
		svc := NewService(discardLogger())
		svc.replaceWait = 500 * time.Millisecond

		releaseCleanup := make(chan struct{})
		entered := make(chan string, 8)
		var firstCleaned atomic.Bool
		var secondEnteredBeforeCleanup atomic.Bool
		var calls atomic.Int32

		svc.Register(&fakeConnector{
			desc: TargetDescriptor{Name: "amazon", DisplayName: "Amazon", SupportsAccounts: true},
			normalizeFn: func(req Request) (string, error) {
				if req.Account == "" {
					return "default", nil
				}
				return req.Account, nil
			},
			connectFn: func(ctx context.Context, req Request, _ func(state, msg string), _ CommitFunc) (*ConnectionSummary, error) {
				n := calls.Add(1)
				entered <- req.Account
				if req.Account == "acct1" && n == 1 {
					<-ctx.Done()
					<-releaseCleanup
					firstCleaned.Store(true)
					return nil, ctx.Err()
				}
				if req.Account == "acct1" && n > 1 {
					if !firstCleaned.Load() {
						secondEnteredBeforeCleanup.Store(true)
					}
					return &ConnectionSummary{Target: "amazon", Account: "acct1", StorageBackend: "file"}, nil
				}
				<-ctx.Done()
				<-releaseCleanup
				return nil, ctx.Err()
			},
		})

		// Start 4 concurrent flows (at maxConcurrentFlows) and cancel all 4 while cleanup is blocked.
		var ids []string
		for _, acct := range []string{"acct1", "acct2", "acct3", "acct4"} {
			snap, err := svc.Start(t.Context(), Request{Target: "amazon", Account: acct})
			require.NoError(t, err)
			ids = append(ids, snap.ID)
			<-entered
		}
		for _, id := range ids {
			require.NoError(t, svc.CancelFlow(id))
		}

		// Canceled-but-still-running workers must still count toward maxConcurrentFlows.
		_, err := svc.Start(t.Context(), Request{Target: "amazon", Account: "acct5"})
		assert.ErrorIs(t, err, ErrTooManyFlows)

		// Starting acct1 again must wait until acct1's canceled worker finishes cleanup.
		startDone := make(chan error, 1)
		go func() {
			snap2, sErr := svc.Start(t.Context(), Request{Target: "amazon", Account: "acct1"})
			if sErr != nil {
				startDone <- sErr
				return
			}
			_, wErr := svc.Wait(t.Context(), snap2.ID)
			startDone <- wErr
		}()

		// Give the replacement goroutine time to enter cancelAndAwaitKeyFlow before releasing cleanup.
		time.Sleep(30 * time.Millisecond)
		close(releaseCleanup)

		require.NoError(t, <-startDone)
		assert.False(t, secondEnteredBeforeCleanup.Load(), "replacement flow must not overlap still-cleaning canceled worker")
	})

	t.Run("Wait returns committed ConnectionSummary even if caller ctx cancels during commit", func(t *testing.T) {
		svc := NewService(discardLogger())
		inCommit := make(chan struct{})
		finishCommit := make(chan struct{})

		svc.Register(&fakeConnector{
			desc: TargetDescriptor{Name: "monarch", DisplayName: "Monarch"},
			connectFn: func(_ context.Context, _ Request, _ func(state, msg string), commit CommitFunc) (*ConnectionSummary, error) {
				if err := commit(func(_ context.Context) error {
					close(inCommit)
					<-finishCommit
					return nil
				}); err != nil {
					return nil, err
				}
				return &ConnectionSummary{Target: "monarch", StorageBackend: "keyring"}, nil
			},
		})

		snap, err := svc.Start(t.Context(), Request{Target: "monarch"})
		require.NoError(t, err)
		<-inCommit

		waitCtx, cancelWait := context.WithCancel(t.Context())
		cancelWait()

		waitDone := make(chan struct{})
		var sum *ConnectionSummary
		var waitErr error
		go func() {
			defer close(waitDone)
			sum, waitErr = svc.Wait(waitCtx, snap.ID)
		}()

		time.Sleep(20 * time.Millisecond)
		close(finishCommit)
		<-waitDone

		require.NoError(t, waitErr)
		require.NotNil(t, sum)
		assert.Equal(t, "keyring", sum.StorageBackend)
	})

	t.Run("CancelAllFlows stops admitting new workers and races safely with Start", func(t *testing.T) {
		svc := NewService(discardLogger())
		svc.Register(&fakeConnector{
			desc: TargetDescriptor{Name: "monarch", DisplayName: "Monarch"},
			connectFn: func(ctx context.Context, _ Request, _ func(state, msg string), _ CommitFunc) (*ConnectionSummary, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		})

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = svc.Start(t.Context(), Request{Target: "monarch"})
		}()
		go func() {
			defer wg.Done()
			_ = svc.CancelAllFlows(t.Context())
		}()
		wg.Wait()

		// After shutdown, new Start calls are rejected cleanly with context.Canceled.
		_, err := svc.Start(t.Context(), Request{Target: "monarch"})
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("expired caller ctx waiting on keyLock does not cancel replacement flow", func(t *testing.T) {
		svc := NewService(discardLogger())
		flow1Blocked := make(chan struct{})
		releaseFlow1 := make(chan struct{})
		var flow2Canceled atomic.Bool
		flow2Started := make(chan struct{})
		var calls atomic.Int32

		svc.Register(&fakeConnector{
			desc: TargetDescriptor{Name: "monarch", DisplayName: "Monarch"},
			connectFn: func(ctx context.Context, _ Request, _ func(state, msg string), _ CommitFunc) (*ConnectionSummary, error) {
				n := calls.Add(1)
				if n == 1 {
					close(flow1Blocked)
					<-releaseFlow1
					return nil, ctx.Err()
				}
				close(flow2Started)
				<-ctx.Done()
				flow2Canceled.Store(true)
				return nil, ctx.Err()
			},
		})

		_, err := svc.Start(t.Context(), Request{Target: "monarch"})
		require.NoError(t, err)
		<-flow1Blocked

		// Start #2 acquires keyLock and blocks waiting for flow1 to finish.
		start2Done := make(chan FlowSnapshot, 1)
		go func() {
			s2, sErr := svc.Start(t.Context(), Request{Target: "monarch"})
			if sErr == nil {
				start2Done <- s2
			}
		}()
		time.Sleep(20 * time.Millisecond)

		// Start #3 waits on keyLock with a short timeout and expires before keyLock is released.
		shortCtx, cancelShort := context.WithTimeout(t.Context(), 25*time.Millisecond)
		defer cancelShort()
		start3Err := make(chan error, 1)
		go func() {
			_, sErr := svc.Start(shortCtx, Request{Target: "monarch"})
			start3Err <- sErr
		}()

		// Wait until shortCtx expires, then let flow1 finish so Start #2 launches flow2.
		<-shortCtx.Done()
		close(releaseFlow1)

		s2 := <-start2Done
		<-flow2Started
		assert.ErrorIs(t, <-start3Err, context.DeadlineExceeded)
		// Start #3 must NOT have canceled flow2!
		time.Sleep(20 * time.Millisecond)
		assert.False(t, flow2Canceled.Load())
		st2, err := svc.FlowStatus(s2.ID)
		require.NoError(t, err)
		assert.NotEqual(t, StateCanceled, st2.State)
		require.NoError(t, svc.CancelAllFlows(t.Context()))
	})

	t.Run("terminal history eviction keeps newest 64 finished flows, preserves running flows, and clones Details", func(t *testing.T) {
		svc := NewService(discardLogger())
		activeEntered := make(chan struct{})
		releaseActive := make(chan struct{})

		svc.Register(&fakeConnector{
			desc: TargetDescriptor{Name: "amazon", DisplayName: "Amazon", SupportsAccounts: true},
			connectFn: func(ctx context.Context, req Request, _ func(state, msg string), _ CommitFunc) (*ConnectionSummary, error) {
				if req.Account == "long-running" {
					close(activeEntered)
					select {
					case <-releaseActive:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					return &ConnectionSummary{
						Target:  "amazon",
						Account: "long-running",
						Details: map[string]any{"cookies": 10},
					}, nil
				}
				return &ConnectionSummary{
					Target:  "amazon",
					Account: req.Account,
					Details: map[string]any{"cookies": 5},
				}, nil
			},
		})

		// Keep one running flow active while completing 66 short flows.
		activeSnap, err := svc.Start(t.Context(), Request{Target: "amazon", Account: "long-running"})
		require.NoError(t, err)
		<-activeEntered

		var firstID, lastID string
		for i := 0; i < flowtrack.DefaultMaxTerminal+2; i++ {
			snap, sErr := svc.Start(t.Context(), Request{Target: "amazon", Account: "quick"})
			require.NoError(t, sErr)
			sum, wErr := svc.Wait(t.Context(), snap.ID)
			require.NoError(t, wErr)
			// Mutating caller's returned Details map must not mutate internal snapshot.
			sum.Details["cookies"] = 999
			st, stErr := svc.FlowStatus(snap.ID)
			require.NoError(t, stErr)
			assert.Equal(t, 5, st.Connection.Details["cookies"])
			if i == 0 {
				firstID = snap.ID
			}
			lastID = snap.ID
		}

		// Oldest finished flow was evicted, newest finished flow and still-running flow remain tracked.
		_, err = svc.FlowStatus(firstID)
		assert.ErrorIs(t, err, ErrFlowNotFound)
		_, err = svc.FlowStatus(lastID)
		require.NoError(t, err)
		_, err = svc.FlowStatus(activeSnap.ID)
		require.NoError(t, err)

		close(releaseActive)
		sum, err := svc.Wait(t.Context(), activeSnap.ID)
		require.NoError(t, err)
		assert.Equal(t, 10, sum.Details["cookies"])
	})
}

func TestService_FlowStatusDeepCopiesConnectionDetails(t *testing.T) {
	svc := NewService(discardLogger())
	svc.Register(&fakeConnector{
		desc: TargetDescriptor{Name: "monarch", DisplayName: "Monarch"},
		connectFn: func(_ context.Context, _ Request, _ func(state, msg string), _ CommitFunc) (*ConnectionSummary, error) {
			return &ConnectionSummary{
				Target:         "monarch",
				StorageBackend: "keyring",
				Details:        map[string]any{"cookies": 5},
			}, nil
		},
	})

	snap, err := svc.Start(t.Context(), Request{Target: "monarch"})
	require.NoError(t, err)
	_, err = svc.Wait(t.Context(), snap.ID)
	require.NoError(t, err)

	got1, err := svc.FlowStatus(snap.ID)
	require.NoError(t, err)
	require.NotNil(t, got1.Connection)
	got1.Connection.Details["cookies"] = 999

	got2, err := svc.FlowStatus(snap.ID)
	require.NoError(t, err)
	require.NotNil(t, got2.Connection)
	assert.Equal(t, 5, got2.Connection.Details["cookies"])

	_, err = svc.FlowStatus("does-not-exist")
	assert.ErrorIs(t, err, ErrFlowNotFound)
}

func TestService_StartAdmissionCancellationPreservesActiveFlow(t *testing.T) {
	svc := NewService(discardLogger())
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	svc.Register(&fakeConnector{
		desc: TargetDescriptor{Name: "monarch", DisplayName: "Monarch"},
		connectFn: func(ctx context.Context, _ Request, _ func(state, msg string), _ CommitFunc) (*ConnectionSummary, error) {
			if calls.Add(1) == 1 {
				close(started)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
				return &ConnectionSummary{Target: "monarch", StorageBackend: "keyring"}, nil
			}
		},
	})

	active, err := svc.Start(t.Context(), Request{Target: "monarch"})
	require.NoError(t, err)
	<-started

	// Pre-hold the key lock to simulate a queued admission wait.
	unlockKey, lockErr := svc.acquireKeyLock(t.Context(), flowKey{target: "monarch", account: ""})
	require.NoError(t, lockErr)

	admCtx, admCancel := context.WithCancel(t.Context())
	startErrCh := make(chan error, 1)
	go func() {
		_, sErr := svc.Start(t.Context(), Request{Target: "monarch", AdmissionCtx: admCtx})
		startErrCh <- sErr
	}()

	admCancel()
	select {
	case sErr := <-startErrCh:
		assert.ErrorIs(t, sErr, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("queued Start did not abort when AdmissionCtx was canceled")
	}

	unlockKey()

	// Original active flow must still be running and able to complete.
	snap, err := svc.FlowStatus(active.ID)
	require.NoError(t, err)
	assert.Equal(t, StateStarting, snap.State)
	assert.Equal(t, int32(1), calls.Load())

	close(release)
	_, err = svc.Wait(t.Context(), active.ID)
	require.NoError(t, err)
}

func TestService_TargetDescriptorsDoesNotInvokeStatus(t *testing.T) {
	svc := NewService(discardLogger())
	var statusCalls atomic.Int32
	for _, name := range []string{"walmart", "monarch", "amazon"} {
		n := name
		svc.Register(&fakeConnector{
			desc: TargetDescriptor{Name: n, DisplayName: n, SupportsPaste: n != "amazon"},
			statusFn: func(_ context.Context) (TargetStatus, error) {
				statusCalls.Add(1)
				return TargetStatus{Connected: true}, nil
			},
		})
	}

	descs := svc.TargetDescriptors()
	require.Len(t, descs, 3)
	assert.Equal(t, []string{"amazon", "monarch", "walmart"}, []string{descs[0].Name, descs[1].Name, descs[2].Name})
	for _, d := range descs {
		assert.Nil(t, d.Status, "TargetDescriptors must not populate live Status")
	}
	assert.Zero(t, statusCalls.Load(), "TargetDescriptors must not invoke Connector.Status")

	// Targets still populates live Status via Connector.Status.
	withStatus := svc.Targets(t.Context())
	require.Len(t, withStatus, 3)
	assert.Equal(t, int32(3), statusCalls.Load())
	for _, d := range withStatus {
		require.NotNil(t, d.Status)
		assert.True(t, d.Status.Connected)
	}
}
