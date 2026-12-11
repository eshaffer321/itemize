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

func (f *fakeConnector) Disconnect(ctx context.Context, account string) error {
	f.disconnectHits.Add(1)
	if f.disconnectFn != nil {
		return f.disconnectFn(ctx, account)
	}
	return nil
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
		assert.ErrorIs(t, svc.Disconnect(t.Context(), "monarch", ""), ErrFlowCommitting)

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

		require.NoError(t, svc.Disconnect(t.Context(), "amazon", "default"))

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
	assert.ErrorIs(t, svc.Disconnect(t.Context(), "amazon", "default"), ErrNotConnected)
	assert.ErrorIs(t, svc.Disconnect(t.Context(), "unknown", ""), ErrUnknownTarget)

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
