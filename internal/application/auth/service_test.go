package auth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/application/flowtrack"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeAuthProvider struct {
	name        string
	displayName string
	startFn     func(ctx context.Context, opts LoginOptions) (*PendingFlow, error)
	validateFn  func(ctx context.Context, rec *credentials.Record) error
}

func (f *fakeAuthProvider) Name() string        { return f.name }
func (f *fakeAuthProvider) DisplayName() string { return f.displayName }

func (f *fakeAuthProvider) StartLogin(ctx context.Context, opts LoginOptions) (*PendingFlow, error) {
	if f.startFn != nil {
		return f.startFn(ctx, opts)
	}
	return &PendingFlow{
		ID:          "flow-1",
		Provider:    f.name,
		DisplayName: f.displayName,
		AuthURL:     "https://auth.example.com/authorize?state=abc",
		RedirectURI: "http://127.0.0.1:9999/auth/callback",
		Wait: func(context.Context) (credentials.Record, error) {
			return credentials.Record{
				Provider:     f.name,
				Kind:         credentials.KindOAuthPKCE,
				AccessToken:  "access-secret-123",
				RefreshToken: "refresh-secret-456",
				ExpiresAt:    time.Now().Add(time.Hour),
			}, nil
		},
	}, nil
}

func (f *fakeAuthProvider) Validate(ctx context.Context, rec *credentials.Record) error {
	if f.validateFn != nil {
		return f.validateFn(ctx, rec)
	}
	return nil
}

func newTestAuthService(t *testing.T, kr credentials.Keyring) (*Service, credentials.Store) {
	t.Helper()
	store := credentials.NewStore(credentials.StoreOptions{
		Keyring:  kr,
		FilePath: filepath.Join(t.TempDir(), "credentials.json"),
		GOOS:     "darwin",
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return NewService(store, slog.New(slog.NewTextHandler(io.Discard, nil))), store
}

func TestService_LoginStatusAndLogout(t *testing.T) {
	svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
	assert.Same(t, store, svc.Store())
	svc.RegisterProvider(&fakeAuthProvider{
		name:        "fakeoauth",
		displayName: "Fake OAuth",
	})

	assert.Equal(t, []string{"fakeoauth"}, svc.Providers())

	flow, err := svc.StartLogin(t.Context(), "fakeoauth", LoginOptions{
		Model: "model-from-flag",
	})
	require.NoError(t, err)
	assert.Equal(t, "https://auth.example.com/authorize?state=abc", flow.AuthURL)
	rec, err := flow.Wait(t.Context())
	require.NoError(t, err)
	status := rec.Redacted(time.Now().UTC())
	assert.Equal(t, "fakeoauth", status.Provider)
	assert.Equal(t, "model-from-flag", status.Model)
	assert.True(t, status.HasSecret)

	// Status reports store info + redacted credentials + active provider.
	st, err := svc.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, credentials.BackendKeyring, st.Store.Backend)
	assert.Equal(t, "fakeoauth", st.ActiveProvider)
	require.Len(t, st.Credentials, 1)
	assert.True(t, st.Credentials[0].HasSecret)

	// Logout clears credential and active pointer.
	require.NoError(t, svc.Logout(t.Context(), "fakeoauth"))
	_, err = store.Get(t.Context(), "fakeoauth")
	assert.ErrorIs(t, err, credentials.ErrNotFound)

	stAfter, err := svc.Status(t.Context())
	require.NoError(t, err)
	assert.Empty(t, stAfter.ActiveProvider)
	assert.Empty(t, stAfter.Credentials)
}

func TestService_UnknownProviderAndValidationError(t *testing.T) {
	svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())

	_, err := svc.StartLogin(t.Context(), "unknown", LoginOptions{})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnknownProvider)

	svc.RegisterProvider(&fakeAuthProvider{
		name:        "bad",
		displayName: "Bad",
		validateFn: func(context.Context, *credentials.Record) error {
			return errors.New("token rejected")
		},
	})
	flow, err := svc.StartLogin(t.Context(), "bad", LoginOptions{})
	require.NoError(t, err)
	_, err = flow.Wait(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "token rejected")
	_, getErr := store.Get(t.Context(), "bad")
	assert.ErrorIs(t, getErr, credentials.ErrNotFound)

	snap, err := svc.FlowStatus(flow.ID)
	require.NoError(t, err)
	assert.Equal(t, "failed", snap.State)
	assert.Contains(t, snap.Error, "token rejected")
}

func TestService_FlowLifecycleAndCancel(t *testing.T) {
	svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
	svc.RegisterProvider(&fakeAuthProvider{
		name:        "pending",
		displayName: "Pending",
		startFn: func(ctx context.Context, _ LoginOptions) (*PendingFlow, error) {
			return &PendingFlow{
				ID:      "flow-cancel",
				AuthURL: "https://auth.example.com/start",
				Wait: func(wctx context.Context) (credentials.Record, error) {
					select {
					case <-ctx.Done():
						return credentials.Record{}, ctx.Err()
					case <-wctx.Done():
						return credentials.Record{}, wctx.Err()
					}
				},
			}, nil
		},
	})

	flow, err := svc.StartLogin(t.Context(), "pending", LoginOptions{})
	require.NoError(t, err)

	snap, err := svc.FlowStatus(flow.ID)
	require.NoError(t, err)
	assert.Equal(t, "pending", snap.State)

	require.NoError(t, svc.CancelFlow(flow.ID))
	_, waitErr := flow.Wait(t.Context())
	assert.ErrorIs(t, waitErr, context.Canceled)

	snapAfter, err := svc.FlowStatus(flow.ID)
	require.NoError(t, err)
	assert.Equal(t, "canceled", snapAfter.State)

	_, err = svc.FlowStatus("missing")
	assert.ErrorIs(t, err, ErrFlowNotFound)
	assert.ErrorIs(t, svc.CancelFlow("missing"), ErrFlowNotFound)
	assert.Error(t, svc.Logout(t.Context(), ""))
}

func TestService_CancelFlowPropagatesIntoValidateAndPreventsCompletion(t *testing.T) {
	svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
	validateStarted := make(chan struct{})
	svc.RegisterProvider(&fakeAuthProvider{
		name:        "slowvalidate",
		displayName: "Slow Validate",
		startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
			return &PendingFlow{
				ID:      "flow-validate-cancel",
				AuthURL: "https://auth.example.com/start",
				Wait: func(context.Context) (credentials.Record, error) {
					return credentials.Record{
						Provider:    "slowvalidate",
						Kind:        credentials.KindOAuthPKCE,
						AccessToken: "tok",
					}, nil
				},
			}, nil
		},
		validateFn: func(ctx context.Context, _ *credentials.Record) error {
			close(validateStarted)
			<-ctx.Done()
			return ctx.Err()
		},
	})

	flow, err := svc.StartLogin(t.Context(), "slowvalidate", LoginOptions{})
	require.NoError(t, err)

	errCh := make(chan error, 1)
	go func() {
		_, wErr := flow.Wait(t.Context())
		errCh <- wErr
	}()

	select {
	case <-validateStarted:
	case wErr := <-errCh:
		t.Fatalf("Wait exited before Validate started: %v", wErr)
	case <-time.After(2 * time.Second):
		_ = svc.CancelFlow(flow.ID)
		select {
		case <-errCh:
		case <-time.After(2 * time.Second):
		}
		t.Fatal("timed out waiting for Validate to start")
	}
	require.NoError(t, svc.CancelFlow(flow.ID))

	select {
	case wErr := <-errCh:
		assert.ErrorIs(t, wErr, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("Wait did not unblock when CancelFlow canceled Validate")
	}

	snap, err := svc.FlowStatus(flow.ID)
	require.NoError(t, err)
	assert.Equal(t, "canceled", snap.State)

	_, getErr := store.Get(t.Context(), "slowvalidate")
	assert.ErrorIs(t, getErr, credentials.ErrNotFound)
}

type failingActiveStore struct {
	credentials.Store
	setActiveErr error
}

func (f *failingActiveStore) SetActiveRecord(_ context.Context, _ credentials.Record) error {
	return f.setActiveErr
}

func TestService_UniquePublicFlowIDsAndDirectFlowCancel(t *testing.T) {
	testenv.Isolate(t)
	t.Run("provider fixed ID receives distinct public flow IDs and delayed CancelFlow ignores later attempt", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "dup",
			displayName: "Dup",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					ID:      "fixed-id",
					AuthURL: "https://auth.example.com/start",
					Wait: func(wctx context.Context) (credentials.Record, error) {
						<-wctx.Done()
						return credentials.Record{}, wctx.Err()
					},
				}, nil
			},
		})

		f1, err := svc.StartLogin(t.Context(), "dup", LoginOptions{})
		require.NoError(t, err)
		assert.NotEqual(t, "fixed-id", f1.ID)

		// Direct flow.Cancel() cancels f1 cleanly.
		f1.Cancel()
		snap1, err := svc.FlowStatus(f1.ID)
		require.NoError(t, err)
		assert.Equal(t, "canceled", snap1.State)
		assert.Empty(t, snap1.AuthURL)

		// Second login gets a distinct public flow ID; delayed CancelFlow(f1.ID) reports not-cancellable and cannot cancel f2.
		f2, err := svc.StartLogin(t.Context(), "dup", LoginOptions{})
		require.NoError(t, err)
		assert.NotEqual(t, f1.ID, f2.ID)
		assert.ErrorIs(t, svc.CancelFlow(f1.ID), ErrFlowNotCancellable)
		snap2, err := svc.FlowStatus(f2.ID)
		require.NoError(t, err)
		assert.Equal(t, "pending", snap2.State)
		require.NoError(t, svc.CancelFlow(f2.ID))
	})

	t.Run("SetActiveRecord failure keeps error visible", func(t *testing.T) {
		baseStore := credentials.NewStore(credentials.StoreOptions{
			Keyring:  credentials.NewMemoryKeyring(),
			FilePath: filepath.Join(t.TempDir(), "creds.json"),
			GOOS:     "darwin",
		})
		svc := NewService(&failingActiveStore{
			Store:        baseStore,
			setActiveErr: errors.New("active write failed"),
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "rollbackp",
			displayName: "Rollback",
		})

		flow, err := svc.StartLogin(t.Context(), "rollbackp", LoginOptions{})
		require.NoError(t, err)
		_, err = flow.Wait(t.Context())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "active write failed")
	})

	t.Run("second Wait call on same flow is rejected", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		var calls int
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "once",
			displayName: "Once",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					ID:      "flow-once",
					AuthURL: "https://auth.example.com/start",
					Wait: func(context.Context) (credentials.Record, error) {
						calls++
						return credentials.Record{
							Provider: "once",
							Kind:     credentials.KindAPIKey,
							APIKey:   "sk-once",
						}, nil
					},
				}, nil
			},
		})
		flow, err := svc.StartLogin(t.Context(), "once", LoginOptions{})
		require.NoError(t, err)
		_, err = flow.Wait(t.Context())
		require.NoError(t, err)
		_, err = flow.Wait(t.Context())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "once")
		assert.Equal(t, 1, calls)
	})

	t.Run("mismatched rec.Provider is rejected and not saved", func(t *testing.T) {
		svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "expected",
			displayName: "Expected",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					ID:      "flow-mismatch",
					AuthURL: "https://auth.example.com/start",
					Wait: func(context.Context) (credentials.Record, error) {
						return credentials.Record{
							Provider: "other",
							Kind:     credentials.KindAPIKey,
							APIKey:   "sk-wrong",
						}, nil
					},
				}, nil
			},
		})
		flow, err := svc.StartLogin(t.Context(), "expected", LoginOptions{})
		require.NoError(t, err)
		_, err = flow.Wait(t.Context())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "mismatched provider")
		_, getErr := store.Get(t.Context(), "expected")
		assert.ErrorIs(t, getErr, credentials.ErrNotFound)
		_, getOtherErr := store.Get(t.Context(), "other")
		assert.ErrorIs(t, getOtherErr, credentials.ErrNotFound)
	})

	t.Run("canceled StartLogin ctx never invokes origWait or writes store", func(t *testing.T) {
		svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
		var waitInvoked bool
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "precut",
			displayName: "Precut",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					ID:      "flow-precut",
					AuthURL: "https://auth.example.com/start",
					Wait: func(context.Context) (credentials.Record, error) {
						waitInvoked = true
						return credentials.Record{Provider: "precut", Kind: credentials.KindAPIKey, APIKey: "sk-x"}, nil
					},
				}, nil
			},
		})
		ctx, cancel := context.WithCancel(t.Context())
		flow, err := svc.StartLogin(ctx, "precut", LoginOptions{})
		require.NoError(t, err)
		cancel()
		_, err = flow.Wait(t.Context())
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, waitInvoked)
		_, getErr := store.Get(t.Context(), "precut")
		assert.ErrorIs(t, getErr, credentials.ErrNotFound)
	})

	t.Run("incomplete flow still invokes provider Cancel cleanup", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		var cleanupCalls int
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "incomplete",
			displayName: "Incomplete",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					ID:     "flow-incomplete",
					Cancel: func() { cleanupCalls++ },
				}, nil
			},
		})
		_, err := svc.StartLogin(t.Context(), "incomplete", LoginOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "incomplete")
		assert.Equal(t, 1, cleanupCalls)
	})

	t.Run("canceled waitCtx runs provider Cancel cleanup once without invoking origWait", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		var cleanupCalls int
		var waitCalled bool
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "waitcut",
			displayName: "WaitCut",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					ID:      "flow-waitcut",
					AuthURL: "https://auth.example.com/start",
					Wait: func(context.Context) (credentials.Record, error) {
						waitCalled = true
						return credentials.Record{}, nil
					},
					Cancel: func() { cleanupCalls++ },
				}, nil
			},
		})

		waitCtx, waitCancel := context.WithCancel(t.Context())
		waitCancel()
		flow, err := svc.StartLogin(t.Context(), "waitcut", LoginOptions{})
		require.NoError(t, err)
		_, err = flow.Wait(waitCtx)
		require.ErrorIs(t, err, context.Canceled)
		flow.Cancel() // subsequent cancel must not double-invoke cleanup
		assert.False(t, waitCalled)
		assert.Equal(t, 1, cleanupCalls)
	})

	t.Run("StartLogin context canceled during Validate blocks commit directly", func(t *testing.T) {
		svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
		startCtx, startCancel := context.WithCancel(t.Context())
		var cleanupCalls int
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "valcut",
			displayName: "ValCut",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					ID:      "flow-valcut",
					AuthURL: "https://auth.example.com/start",
					Wait: func(context.Context) (credentials.Record, error) {
						return credentials.Record{
							Provider: "valcut",
							Kind:     credentials.KindAPIKey,
							APIKey:   "sk-valcut",
						}, nil
					},
					Cancel: func() { cleanupCalls++ },
				}, nil
			},
			validateFn: func(context.Context, *credentials.Record) error {
				startCancel()
				return nil
			},
		})

		flow, err := svc.StartLogin(startCtx, "valcut", LoginOptions{})
		require.NoError(t, err)
		_, err = flow.Wait(t.Context())
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 1, cleanupCalls)
		_, getErr := store.Get(t.Context(), "valcut")
		assert.ErrorIs(t, getErr, credentials.ErrNotFound)
	})

	t.Run("abandoned flow context cancellation transitions pending flow and runs cleanup without Wait", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		startCtx, startCancel := context.WithCancel(t.Context())
		var cleanupCalls atomic.Int32
		cleaned := make(chan struct{})
		var closeOnce sync.Once
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "abandoned",
			displayName: "Abandoned",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					ID:      "flow-abandoned",
					AuthURL: "https://auth.example.com/start",
					Wait:    func(context.Context) (credentials.Record, error) { return credentials.Record{}, nil },
					Cancel: func() {
						cleanupCalls.Add(1)
						closeOnce.Do(func() { close(cleaned) })
					},
				}, nil
			},
		})

		abandonedFlow, err := svc.StartLogin(startCtx, "abandoned", LoginOptions{})
		require.NoError(t, err)

		startCancel()
		select {
		case <-cleaned:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for abandoned flow cleanup")
		}

		require.Eventually(t, func() bool {
			snap, snapErr := svc.FlowStatus(abandonedFlow.ID)
			return snapErr == nil && snap.State == "canceled" && snap.AuthURL == ""
		}, 2*time.Second, 10*time.Millisecond)
		assert.Equal(t, int32(1), cleanupCalls.Load())

		// Reusing the same flow ID succeeds once the abandoned flow is canceled.
		f2, err := svc.StartLogin(t.Context(), "abandoned", LoginOptions{})
		require.NoError(t, err)
		require.NoError(t, svc.CancelFlow(f2.ID))
	})

	t.Run("expired StartLogin deadline preserves context.DeadlineExceeded in Wait", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		cleaned := make(chan struct{})
		var closeOnce sync.Once
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "deadline",
			displayName: "Deadline",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					ID:      "flow-deadline",
					AuthURL: "https://auth.example.com/start",
					Wait:    func(context.Context) (credentials.Record, error) { return credentials.Record{}, nil },
					Cancel:  func() { closeOnce.Do(func() { close(cleaned) }) },
				}, nil
			},
		})

		deadlineCtx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		defer cancel()
		flow, err := svc.StartLogin(deadlineCtx, "deadline", LoginOptions{})
		require.NoError(t, err)

		// Wait for the async observer to transition the flow after deadline expiry.
		select {
		case <-cleaned:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for deadline observer")
		}

		_, waitErr := flow.Wait(t.Context())
		assert.ErrorIs(t, waitErr, context.DeadlineExceeded)
	})

	t.Run("terminal flows are pruned upon finishing without waiting for next StartLogin", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		var seq atomic.Int32
		for i := range flowtrack.DefaultMaxConcurrent {
			name := fmt.Sprintf("prune-%d", i)
			svc.RegisterProvider(&fakeAuthProvider{
				name:        name,
				displayName: name,
				startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
					n := seq.Add(1)
					return &PendingFlow{
						ID:      fmt.Sprintf("flow-%s-%d", name, n),
						AuthURL: "https://auth.example.com/start",
						Wait: func(context.Context) (credentials.Record, error) {
							return credentials.Record{Provider: name, Kind: credentials.KindAPIKey, APIKey: "sk-p"}, nil
						},
					}, nil
				},
			})
		}

		// Fill the terminal retention window sequentially.
		for i := 0; i < flowtrack.DefaultMaxTerminal; i++ {
			f, err := svc.StartLogin(t.Context(), "prune-0", LoginOptions{})
			require.NoError(t, err)
			_, err = f.Wait(t.Context())
			require.NoError(t, err)
		}
		// Start flowtrack.DefaultMaxConcurrent pending flows across distinct providers so the
		// registry exceeds DefaultMaxTerminal before any of them finish.
		pending := make([]*PendingFlow, 0, flowtrack.DefaultMaxConcurrent)
		for i := range flowtrack.DefaultMaxConcurrent {
			f, err := svc.StartLogin(t.Context(), fmt.Sprintf("prune-%d", i), LoginOptions{})
			require.NoError(t, err)
			pending = append(pending, f)
		}
		require.Equal(t, flowtrack.DefaultMaxTerminal+flowtrack.DefaultMaxConcurrent, len(svc.flows.Snapshot()))
		for _, f := range pending {
			_, err := f.Wait(t.Context())
			require.NoError(t, err)
		}

		assert.LessOrEqual(t, len(svc.flows.Snapshot()), flowtrack.DefaultMaxTerminal)
	})

	t.Run("commit write ignores caller cancellation after committing transition", func(t *testing.T) {
		baseStore := credentials.NewStore(credentials.StoreOptions{
			Keyring:  credentials.NewMemoryKeyring(),
			FilePath: filepath.Join(t.TempDir(), "creds.json"),
			GOOS:     "darwin",
		})
		waitCtx, waitCancel := context.WithCancel(t.Context())
		ctxAwareStore := &ctxCancelCheckingStore{
			Store:      baseStore,
			cancelFunc: waitCancel,
		}
		svc := NewService(ctxAwareStore, slog.New(slog.NewTextHandler(io.Discard, nil)))
		svc.RegisterProvider(&fakeAuthProvider{name: "commitiso", displayName: "CommitIso"})

		flow, err := svc.StartLogin(waitCtx, "commitiso", LoginOptions{})
		require.NoError(t, err)
		rec, err := flow.Wait(waitCtx)
		require.NoError(t, err)
		assert.Equal(t, "commitiso", rec.Provider)
		assert.NoError(t, ctxAwareStore.seenCtxErr, "committed store write must not receive canceled caller context")
	})

	t.Run("late provider error after CancelFlow preserves context.Canceled", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		valStarted := make(chan struct{})
		releaseVal := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() {
			releaseOnce.Do(func() { close(releaseVal) })
		})
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "lateerr",
			displayName: "LateErr",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					ID:      "flow-lateerr",
					AuthURL: "https://auth.example.com/start",
					Wait: func(context.Context) (credentials.Record, error) {
						return credentials.Record{Provider: "lateerr", Kind: credentials.KindAPIKey, APIKey: "sk-late"}, nil
					},
				}, nil
			},
			validateFn: func(context.Context, *credentials.Record) error {
				close(valStarted)
				<-releaseVal
				return errors.New("late provider error")
			},
		})

		flow, err := svc.StartLogin(t.Context(), "lateerr", LoginOptions{})
		require.NoError(t, err)

		errCh := make(chan error, 1)
		go func() {
			_, wErr := flow.Wait(t.Context())
			errCh <- wErr
		}()

		select {
		case <-valStarted:
		case wErr := <-errCh:
			t.Fatalf("Wait exited before Validate started: %v", wErr)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Validate to start")
		}

		require.NoError(t, svc.CancelFlow(flow.ID))
		releaseOnce.Do(func() { close(releaseVal) })

		var waitErr error
		select {
		case waitErr = <-errCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Wait to return after CancelFlow")
		}
		assert.ErrorIs(t, waitErr, context.Canceled)
		snap, err := svc.FlowStatus(flow.ID)
		require.NoError(t, err)
		assert.Equal(t, "canceled", snap.State)
		assert.Contains(t, snap.Error, context.Canceled.Error())
	})

	t.Run("start deadline expiring during Validate yields context.DeadlineExceeded", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		valStarted := make(chan struct{})
		var enteredWhileLive atomic.Bool
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "valdl",
			displayName: "ValDeadline",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					AuthURL: "https://auth.example.com/start",
					Wait: func(context.Context) (credentials.Record, error) {
						return credentials.Record{Provider: "valdl", Kind: credentials.KindAPIKey, APIKey: "sk-vdl"}, nil
					},
				}, nil
			},
			validateFn: func(ctx context.Context, _ *credentials.Record) error {
				enteredWhileLive.Store(ctx.Err() == nil)
				close(valStarted)
				<-ctx.Done()
				return context.Canceled
			},
		})

		ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
		defer cancel()
		flow, err := svc.StartLogin(ctx, "valdl", LoginOptions{})
		require.NoError(t, err)

		waitCh := make(chan error, 1)
		go func() {
			_, wErr := flow.Wait(t.Context())
			waitCh <- wErr
		}()

		select {
		case <-valStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("Validate did not start within watchdog")
		}
		require.True(t, enteredWhileLive.Load(), "Validate must enter while start context deadline is still active")

		waitErr := <-waitCh
		assert.ErrorIs(t, waitErr, context.DeadlineExceeded)
		snap, err := svc.FlowStatus(flow.ID)
		require.NoError(t, err)
		assert.Equal(t, "expired", snap.State)
	})

	t.Run("Validate changing rec.Provider to another provider is rejected before commit", func(t *testing.T) {
		svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "prov-a",
			displayName: "ProvA",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					AuthURL: "https://auth.example.com/start",
					Wait: func(context.Context) (credentials.Record, error) {
						return credentials.Record{Provider: "prov-a", Kind: credentials.KindAPIKey, APIKey: "sk-a"}, nil
					},
				}, nil
			},
			validateFn: func(_ context.Context, rec *credentials.Record) error {
				rec.Provider = "prov-b"
				return nil
			},
		})

		flow, err := svc.StartLogin(t.Context(), "prov-a", LoginOptions{})
		require.NoError(t, err)
		_, waitErr := flow.Wait(t.Context())
		require.Error(t, waitErr)
		assert.Contains(t, waitErr.Error(), "changed credential provider")
		_, getErr := store.Get(t.Context(), "prov-b")
		assert.ErrorIs(t, getErr, credentials.ErrNotFound)
	})

	t.Run("waitCtx cancellation while Validate returns provider error preserves canceled status", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		valStarted := make(chan struct{})
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "waitcxl",
			displayName: "WaitCancel",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					AuthURL: "https://auth.example.com/start",
					Wait: func(context.Context) (credentials.Record, error) {
						return credentials.Record{Provider: "waitcxl", Kind: credentials.KindAPIKey, APIKey: "sk-wc"}, nil
					},
				}, nil
			},
			validateFn: func(ctx context.Context, _ *credentials.Record) error {
				close(valStarted)
				<-ctx.Done()
				return errors.New("provider network error after abort")
			},
		})

		flow, err := svc.StartLogin(t.Context(), "waitcxl", LoginOptions{})
		require.NoError(t, err)

		waitCtx, waitCancel := context.WithCancel(t.Context())
		waitCh := make(chan error, 1)
		go func() {
			_, wErr := flow.Wait(waitCtx)
			waitCh <- wErr
		}()

		select {
		case <-valStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("Validate did not start")
		}
		waitCancel()

		waitErr := <-waitCh
		assert.ErrorIs(t, waitErr, context.Canceled)
		snap, err := svc.FlowStatus(flow.ID)
		require.NoError(t, err)
		assert.Equal(t, "canceled", snap.State)
	})

	t.Run("Logout preserves chatgpt-host.json in shared ITEMIZE_AUTH_DIR", func(t *testing.T) {
		authDir := filepath.Join(t.TempDir(), "auth")
		t.Setenv("ITEMIZE_AUTH_DIR", authDir)
		hostPath := filepath.Join(authDir, "chatgpt-host.json")
		hostID, err := credentials.LoadOrCreateHostID(hostPath)
		require.NoError(t, err)

		credStore := credentials.NewStore(credentials.StoreOptions{
			Keyring:         credentials.NewMemoryKeyring(),
			FilePath:        filepath.Join(authDir, "credentials.json"),
			DisableKeychain: runtime.GOOS != "windows",
			WarnWriter:      io.Discard,
		})
		svc := NewService(credStore, slog.New(slog.NewTextHandler(io.Discard, nil)))
		require.NoError(t, credStore.Set(t.Context(), credentials.Record{
			Provider:    credentials.ProviderChatGPT,
			Kind:        credentials.KindOAuthPKCE,
			AccessToken: "tok-logout",
		}))
		require.NoError(t, svc.Logout(t.Context(), credentials.ProviderChatGPT))

		_, gErr := credStore.Get(t.Context(), credentials.ProviderChatGPT)
		assert.ErrorIs(t, gErr, credentials.ErrNotFound)

		rawHost, readErr := os.ReadFile(hostPath)
		require.NoError(t, readErr)
		assert.Contains(t, string(rawHost), hostID)
	})
}

type ctxCancelCheckingStore struct {
	credentials.Store
	cancelFunc func()
	seenCtxErr error
}

func (s *ctxCancelCheckingStore) SetActiveRecord(ctx context.Context, rec credentials.Record) error {
	s.cancelFunc()
	s.seenCtxErr = ctx.Err()
	if s.seenCtxErr != nil {
		return s.seenCtxErr
	}
	return s.Store.SetActiveRecord(ctx, rec)
}

type cleanupErrStore struct {
	credentials.Store
	cleanupErr error
}

func (s *cleanupErrStore) SetActiveRecord(ctx context.Context, rec credentials.Record) error {
	if err := s.Store.SetActiveRecord(ctx, rec); err != nil {
		return err
	}
	return s.cleanupErr
}

func (s *cleanupErrStore) ActivateExisting(ctx context.Context, provider string, model *string) (credentials.Record, error) {
	rec, err := s.Store.ActivateExisting(ctx, provider, model)
	if err != nil {
		return credentials.Record{}, err
	}
	return rec, s.cleanupErr
}

func TestService_SaveActiveRecord(t *testing.T) {
	t.Run("atomically saves and activates credential record", func(t *testing.T) {
		svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
		require.NoError(t, store.SetActiveRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-old",
		}))

		err := svc.SaveActiveRecord(t.Context(), credentials.Record{
			Provider: "  Anthropic ",
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-ant-new",
			Model:    "claude-haiku-4-5",
		})
		require.NoError(t, err)

		active, err := store.GetActive(t.Context())
		require.NoError(t, err)
		assert.Equal(t, credentials.ProviderAnthropic, active)

		rec, err := store.Get(t.Context(), credentials.ProviderAnthropic)
		require.NoError(t, err)
		assert.Equal(t, "sk-ant-new", rec.APIKey)
		assert.Equal(t, "claude-haiku-4-5", rec.Model)
		assert.False(t, rec.UpdatedAt.IsZero())
	})

	t.Run("canceled context leaves store untouched", func(t *testing.T) {
		svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
		require.NoError(t, store.SetActiveRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-old",
		}))

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := svc.SaveActiveRecord(ctx, credentials.Record{
			Provider: credentials.ProviderGemini,
			Kind:     credentials.KindAPIKey,
			APIKey:   "AIza-test",
		})
		require.ErrorIs(t, err, context.Canceled)

		active, aErr := store.GetActive(t.Context())
		require.NoError(t, aErr)
		assert.Equal(t, credentials.ProviderOpenAI, active)
		_, gErr := store.Get(t.Context(), credentials.ProviderGemini)
		assert.ErrorIs(t, gErr, credentials.ErrNotFound)
	})

	t.Run("rejects empty provider", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		err := svc.SaveActiveRecord(t.Context(), credentials.Record{Kind: credentials.KindAPIKey, APIKey: "sk-x"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "provider cannot be empty")
	})

	t.Run("accepts nil context, propagates FallbackCleanupError after logging saved credential", func(t *testing.T) {
		var logBuf syncSafeBuffer
		svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
		cleanupErr := &credentials.FallbackCleanupError{
			Provider: credentials.ProviderOpenAI,
			Err:      errors.New("chmod read-only"),
		}
		wrapSvc := NewService(&cleanupErrStore{Store: store, cleanupErr: cleanupErr}, slog.New(slog.NewTextHandler(&logBuf, nil)))

		//nolint:staticcheck // intentionally testing nil context fallback
		err := wrapSvc.SaveActiveRecord(nil, credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-saved-despite-cleanup",
		})
		var gotCleanup *credentials.FallbackCleanupError
		require.ErrorAs(t, err, &gotCleanup)
		assert.Contains(t, logBuf.String(), "saved AI credential")

		gotRec, gErr := store.Get(t.Context(), credentials.ProviderOpenAI)
		require.NoError(t, gErr)
		assert.Equal(t, "sk-saved-despite-cleanup", gotRec.APIKey)

		_ = svc
	})

	t.Run("OAuth StartLogin preserves committed record and completed state on FallbackCleanupError", func(t *testing.T) {
		var logBuf syncSafeBuffer
		_, store := newTestAuthService(t, credentials.NewMemoryKeyring())
		cleanupErr := &credentials.FallbackCleanupError{
			Provider: credentials.ProviderOpenRouter,
			Err:      errors.New("chmod read-only"),
		}
		wrapSvc := NewService(&cleanupErrStore{Store: store, cleanupErr: cleanupErr}, slog.New(slog.NewTextHandler(&logBuf, nil)))
		wrapSvc.RegisterProvider(&fakeAuthProvider{
			name:        credentials.ProviderOpenRouter,
			displayName: "OpenRouter",
		})

		flow, err := wrapSvc.StartLogin(t.Context(), credentials.ProviderOpenRouter, LoginOptions{})
		require.NoError(t, err)
		rec, waitErr := flow.Wait(t.Context())
		var gotCleanup *credentials.FallbackCleanupError
		require.ErrorAs(t, waitErr, &gotCleanup)
		assert.Equal(t, credentials.ProviderOpenRouter, rec.Provider)
		assert.Equal(t, "access-secret-123", rec.AccessToken)
		assert.Contains(t, logBuf.String(), "store=keyring")

		snap, sErr := wrapSvc.FlowStatus(flow.ID)
		require.NoError(t, sErr)
		assert.Equal(t, "completed", snap.State)
	})
}

func TestService_IsolatesMonarchNonAICredentials(t *testing.T) {
	ctx := t.Context()
	svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
	svc.RegisterProvider(&fakeAuthProvider{
		name:        "fakeoauth",
		displayName: "Fake OAuth",
	})

	// Seed an AI provider ("fakeoauth") and a non-AI Monarch session cookie.
	flow, err := svc.StartLogin(ctx, "fakeoauth", LoginOptions{})
	require.NoError(t, err)
	_, err = flow.Wait(ctx)
	require.NoError(t, err)
	require.NoError(t, store.Set(ctx, credentials.Record{
		Provider:      credentials.ProviderMonarch,
		Kind:          credentials.KindSessionCookie,
		SessionCookie: "session_id=monarch-secret; csrftoken=csrf",
		ExpiresAt:     time.Now().Add(24 * time.Hour),
	}))

	// Status must hide Monarch while keeping registered synthetic AI providers ("fakeoauth").
	st, err := svc.Status(ctx)
	require.NoError(t, err)
	assert.Equal(t, credentials.BackendKeyring, st.Store.Backend)
	assert.Equal(t, "fakeoauth", st.ActiveProvider)
	require.Len(t, st.Credentials, 1)
	assert.Equal(t, "fakeoauth", st.Credentials[0].Provider)

	// SaveActiveRecord must reject Monarch / KindSessionCookie.
	err = svc.SaveActiveRecord(ctx, credentials.Record{
		Provider:      credentials.ProviderMonarch,
		Kind:          credentials.KindSessionCookie,
		SessionCookie: "session_id=monarch-secret",
	})
	require.ErrorIs(t, err, credentials.ErrNonAIProvider)

	// Logout must refuse Monarch with an actionable pointer to `itemize disconnect monarch`
	// and must not delete the stored Monarch cookie.
	logoutErr := svc.Logout(ctx, credentials.ProviderMonarch)
	require.Error(t, logoutErr)
	assert.Contains(t, logoutErr.Error(), "itemize disconnect monarch")

	monarchRec, err := store.Get(ctx, credentials.ProviderMonarch)
	require.NoError(t, err)
	assert.Equal(t, "session_id=monarch-secret; csrftoken=csrf", monarchRec.SessionCookie)

	// Unknown AI provider names and synthetic test providers still follow normal Logout path.
	require.NoError(t, svc.Logout(ctx, "nonexistent-ai"))
	require.NoError(t, svc.Logout(ctx, "fakeoauth"))
	_, err = store.Get(ctx, "fakeoauth")
	assert.ErrorIs(t, err, credentials.ErrNotFound)
}

type syncSafeBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *syncSafeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *syncSafeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func TestService_FlowExtensionsAndSelectLocal(t *testing.T) {
	testenv.Isolate(t)
	t.Run("SelectLocal validates inputs, saves atomically, and handles cleanup error", func(t *testing.T) {
		svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
		ctx := t.Context()

		_, err := svc.SelectLocal(ctx, "openai", "http://127.0.0.1:11434/v1", "llama3")
		require.Error(t, err)
		_, err = svc.SelectLocal(ctx, "ollama", "", "llama3")
		require.Error(t, err)
		_, err = svc.SelectLocal(ctx, "lmstudio", "http://127.0.0.1:1234/v1", "   ")
		require.Error(t, err)

		cred, err := svc.SelectLocal(ctx, " OLLAMA ", "http://127.0.0.1:11434/v1", " llama3.2 ")
		require.NoError(t, err)
		assert.Equal(t, credentials.ProviderOllama, cred.Provider)
		assert.Equal(t, credentials.KindLocal, cred.Kind)
		assert.Equal(t, "llama3.2", cred.Model)
		assert.False(t, cred.HasSecret)

		active, err := store.GetActive(ctx)
		require.NoError(t, err)
		assert.Equal(t, credentials.ProviderOllama, active)
		stored, err := store.Get(ctx, credentials.ProviderOllama)
		require.NoError(t, err)
		assert.Equal(t, "http://127.0.0.1:11434/v1", stored.BaseURL)
		assert.Equal(t, "llama3.2", stored.Model)

		// FallbackCleanupError still returns the committed redacted credential.
		wrapSvc := NewService(&cleanupErrStore{
			Store: store,
			cleanupErr: &credentials.FallbackCleanupError{
				Provider: credentials.ProviderLMStudio,
				Err:      errors.New("permission denied"),
			},
		}, slog.New(slog.DiscardHandler))
		cred2, err := wrapSvc.SelectLocal(ctx, "lmstudio", "http://127.0.0.1:1234/v1", "qwen")
		require.True(t, credentials.IsFallbackCleanupError(err))
		assert.Equal(t, credentials.ProviderLMStudio, cred2.Provider)
		assert.Equal(t, "qwen", cred2.Model)
	})

	t.Run("same-provider pending flow is replaced and global cap of 4 is enforced", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		var startCalls atomic.Int32
		canceledCh := make(chan string, 10)
		for i := range 5 {
			name := fmt.Sprintf("prov%d", i)
			svc.RegisterProvider(&fakeAuthProvider{
				name:        name,
				displayName: name,
				startFn: func(_ context.Context, _ LoginOptions) (*PendingFlow, error) {
					n := startCalls.Add(1)
					tag := fmt.Sprintf("%s-%d", name, n)
					return &PendingFlow{
						AuthURL:     "https://auth.example.com/" + tag + "?state=s",
						RedirectURI: "http://127.0.0.1:12345/cb/" + tag,
						Wait: func(wctx context.Context) (credentials.Record, error) {
							<-wctx.Done()
							return credentials.Record{}, wctx.Err()
						},
						Cancel: func() {
							canceledCh <- tag
						},
					}, nil
				},
			})
		}

		// Fill all 4 concurrent pending slots.
		flows := make([]*PendingFlow, 4)
		for i := range 4 {
			f, err := svc.StartLogin(t.Context(), fmt.Sprintf("prov%d", i), LoginOptions{Timeout: time.Minute})
			require.NoError(t, err)
			assert.False(t, f.ExpiresAt.IsZero())
			snap, err := svc.FlowStatus(f.ID)
			require.NoError(t, err)
			assert.Equal(t, f.RedirectURI, snap.RedirectURI)
			assert.Equal(t, f.ExpiresAt, snap.ExpiresAt)
			flows[i] = f
		}

		// 5th distinct provider hits ErrTooManyFlows without invoking StartLogin.
		callsBefore := startCalls.Load()
		_, err := svc.StartLogin(t.Context(), "prov4", LoginOptions{})
		require.ErrorIs(t, err, ErrTooManyFlows)
		assert.Equal(t, callsBefore, startCalls.Load())

		// Re-starting an existing provider (prov0) replaces its prior pending flow even at cap 4.
		replacement, err := svc.StartLogin(t.Context(), "prov0", LoginOptions{})
		require.NoError(t, err)
		assert.NotEqual(t, flows[0].ID, replacement.ID)

		select {
		case tag := <-canceledCh:
			assert.Equal(t, "prov0-1", tag)
		case <-time.After(2 * time.Second):
			t.Fatal("expected replaced flow cancel hook to run")
		}

		oldSnap, err := svc.FlowStatus(flows[0].ID)
		require.NoError(t, err)
		assert.Equal(t, "canceled", oldSnap.State)
		assert.Empty(t, oldSnap.AuthURL)
		assert.Empty(t, oldSnap.RedirectURI)
		assert.ErrorIs(t, svc.CancelFlow(flows[0].ID), ErrFlowNotCancellable)

		// CancelAllFlows cancels all remaining 4 pending flows.
		svc.CancelAllFlows()
		for _, id := range []string{replacement.ID, flows[1].ID, flows[2].ID, flows[3].ID} {
			snap, sErr := svc.FlowStatus(id)
			require.NoError(t, sErr)
			assert.Equal(t, "canceled", snap.State)
			assert.Empty(t, snap.AuthURL)
			assert.Empty(t, snap.RedirectURI)
		}
	})

	t.Run("completed snapshot deep-clones credential and expired/committing states map cleanly", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "clonep",
			displayName: "Clone",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					AuthURL:     "https://auth.example.com/start?state=1",
					RedirectURI: "http://127.0.0.1:9999/cb",
					Wait: func(context.Context) (credentials.Record, error) {
						return credentials.Record{
							Provider: "clonep",
							Kind:     credentials.KindOAuthPKCE,
							APIKey:   "sk-secret-value",
							Scopes:   []string{"read", "write"},
						}, nil
					},
				}, nil
			},
		})

		f, err := svc.StartLogin(t.Context(), "clonep", LoginOptions{Timeout: time.Minute})
		require.NoError(t, err)
		_, err = f.Wait(t.Context())
		require.NoError(t, err)

		snap1, err := svc.FlowStatus(f.ID)
		require.NoError(t, err)
		assert.Equal(t, "completed", snap1.State)
		assert.Empty(t, snap1.AuthURL)
		assert.Empty(t, snap1.RedirectURI)
		require.NotNil(t, snap1.Credential)
		assert.Equal(t, []string{"read", "write"}, snap1.Credential.Scopes)
		snap1.Credential.Scopes[0] = "mutated"

		snap2, err := svc.FlowStatus(f.ID)
		require.NoError(t, err)
		assert.Equal(t, []string{"read", "write"}, snap2.Credential.Scopes)
		assert.ErrorIs(t, svc.CancelFlow(f.ID), ErrFlowNotCancellable)
	})

	t.Run("expired flow returns DeadlineExceeded and ErrFlowNotCancellable; committing timeout stays failed", func(t *testing.T) {
		svc, baseStore := newTestAuthService(t, credentials.NewMemoryKeyring())
		cleaned := make(chan struct{})
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "expp",
			displayName: "Exp",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					AuthURL:     "https://auth.example.com/exp?state=1",
					RedirectURI: "http://127.0.0.1:9999/cb",
					Wait: func(ctx context.Context) (credentials.Record, error) {
						<-ctx.Done()
						return credentials.Record{}, ctx.Err()
					},
					Cancel: func() { close(cleaned) },
				}, nil
			},
		})
		f, err := svc.StartLogin(t.Context(), "expp", LoginOptions{Timeout: 15 * time.Millisecond})
		require.NoError(t, err)
		<-cleaned
		_, waitErr := f.Wait(t.Context())
		assert.ErrorIs(t, waitErr, context.DeadlineExceeded)
		snap, err := svc.FlowStatus(f.ID)
		require.NoError(t, err)
		assert.Equal(t, "expired", snap.State)
		assert.ErrorIs(t, svc.CancelFlow(f.ID), ErrFlowNotCancellable)

		// Pre-canceled context is rejected before invoking provider.
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = svc.StartLogin(canceledCtx, "expp", LoginOptions{})
		assert.ErrorIs(t, err, context.Canceled)

		// Write timeout after entering committing stays "failed", not "expired".
		failSvc := NewService(&failingActiveStore{
			Store:        baseStore,
			setActiveErr: context.DeadlineExceeded,
		}, slog.New(slog.DiscardHandler))
		failSvc.RegisterProvider(&fakeAuthProvider{name: "commitdl", displayName: "CommitDL"})
		cf, err := failSvc.StartLogin(t.Context(), "commitdl", LoginOptions{Timeout: time.Minute})
		require.NoError(t, err)
		_, waitErr = cf.Wait(t.Context())
		require.ErrorIs(t, waitErr, context.DeadlineExceeded)
		cSnap, err := failSvc.FlowStatus(cf.ID)
		require.NoError(t, err)
		assert.Equal(t, "failed", cSnap.State)
	})

	t.Run("Logout cancels pending flow and rejects committing flow with ErrFlowNotCancellable", func(t *testing.T) {
		svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
		ctx := t.Context()
		require.NoError(t, store.Set(ctx, credentials.Record{
			Provider: "openrouter",
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-or-v1-old-1234567890",
		}))

		canceled := make(chan struct{})
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "openrouter",
			displayName: "OpenRouter",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					AuthURL: "https://auth.example.com/or?state=1",
					Wait: func(wctx context.Context) (credentials.Record, error) {
						<-wctx.Done()
						return credentials.Record{}, wctx.Err()
					},
					Cancel: func() { close(canceled) },
				}, nil
			},
		})
		f, err := svc.StartLogin(ctx, "openrouter", LoginOptions{Timeout: time.Minute})
		require.NoError(t, err)

		require.NoError(t, svc.Logout(ctx, "openrouter"))
		select {
		case <-canceled:
		case <-time.After(2 * time.Second):
			t.Fatal("Logout did not cancel pending flow for the same provider")
		}
		snap, err := svc.FlowStatus(f.ID)
		require.NoError(t, err)
		assert.Equal(t, "canceled", snap.State)
		_, getErr := store.Get(ctx, "openrouter")
		assert.ErrorIs(t, getErr, credentials.ErrNotFound)

		// Committing flow blocks Logout with ErrFlowNotCancellable and leaves credential intact.
		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		defer releaseOnce.Do(func() { close(release) })
		blockStore := &blockingSetActiveStore{Store: store, entered: entered, release: release}
		bSvc := NewService(blockStore, slog.New(slog.DiscardHandler))
		require.NoError(t, store.Set(ctx, credentials.Record{
			Provider: "chatgpt",
			Kind:     credentials.KindOAuthPKCE,
			APIKey:   "at-old",
		}))
		bSvc.RegisterProvider(&fakeAuthProvider{name: "chatgpt", displayName: "ChatGPT"})
		bf, err := bSvc.StartLogin(ctx, "chatgpt", LoginOptions{Timeout: time.Minute})
		require.NoError(t, err)
		waitDone := make(chan error, 1)
		go func() {
			_, wErr := bf.Wait(ctx)
			waitDone <- wErr
		}()
		<-entered
		assert.ErrorIs(t, bSvc.Logout(ctx, "chatgpt"), ErrFlowNotCancellable)
		_, getErr = store.Get(ctx, "chatgpt")
		assert.NoError(t, getErr)
		releaseOnce.Do(func() { close(release) })
		require.NoError(t, <-waitDone)
	})

	t.Run("commit boundary preserves canceled state even if flowCtx deadline fires later", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		valEntered := make(chan struct{})
		allowValReturn := make(chan struct{})
		var allowOnce sync.Once
		defer allowOnce.Do(func() { close(allowValReturn) })

		svc.RegisterProvider(&fakeAuthProvider{
			name:        "racep",
			displayName: "RaceP",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					AuthURL: "https://auth.example.com/race",
					Wait: func(context.Context) (credentials.Record, error) {
						return credentials.Record{Provider: "racep", Kind: credentials.KindAPIKey, APIKey: "sk-race"}, nil
					},
				}, nil
			},
			validateFn: func(context.Context, *credentials.Record) error {
				close(valEntered)
				<-allowValReturn
				return nil
			},
		})

		dlCtx, dlCancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer dlCancel()
		f, err := svc.StartLogin(dlCtx, "racep", LoginOptions{Timeout: 150 * time.Millisecond})
		require.NoError(t, err)
		waitDone := make(chan error, 1)
		go func() {
			_, wErr := f.Wait(t.Context())
			waitDone <- wErr
		}()
		select {
		case <-valEntered:
		case wErr := <-waitDone:
			t.Fatalf("Wait exited before Validate entered: %v", wErr)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Validate to enter")
		}

		// Record canceled without running runCleanup so dlCtx expires before commit-point check.
		tf, ok := svc.flows.Get(f.ID)
		require.True(t, ok)
		tf.WithLock(func(snap *FlowSnapshot, te *error, cancelFn *func(), _ *time.Time) {
			snap.State = "canceled"
			snap.Error = context.Canceled.Error()
			*te = context.Canceled
			*cancelFn = nil
		})
		<-dlCtx.Done()
		require.ErrorIs(t, dlCtx.Err(), context.DeadlineExceeded)
		allowOnce.Do(func() { close(allowValReturn) })

		require.ErrorIs(t, <-waitDone, context.Canceled)
		snap, err := svc.FlowStatus(f.ID)
		require.NoError(t, err)
		assert.Equal(t, "canceled", snap.State)
	})

	t.Run("expired slow StartLogin does not evict live flow and Validate timeout stays failed", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		var firstCanceled, secondCanceled atomic.Bool
		var callNum atomic.Int32
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "slowp",
			displayName: "SlowP",
			startFn: func(ctx context.Context, _ LoginOptions) (*PendingFlow, error) {
				n := callNum.Add(1)
				if n == 2 {
					<-ctx.Done()
				}
				return &PendingFlow{
					AuthURL: "https://auth.example.com/slow",
					Wait: func(wctx context.Context) (credentials.Record, error) {
						<-wctx.Done()
						return credentials.Record{}, wctx.Err()
					},
					Cancel: func() {
						if n == 1 {
							firstCanceled.Store(true)
						} else {
							secondCanceled.Store(true)
						}
					},
				}, nil
			},
		})
		f1, err := svc.StartLogin(t.Context(), "slowp", LoginOptions{Timeout: time.Minute})
		require.NoError(t, err)
		_, err = svc.StartLogin(t.Context(), "slowp", LoginOptions{Timeout: 15 * time.Millisecond})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.False(t, firstCanceled.Load(), "expired StartLogin must not evict live flow")
		assert.True(t, secondCanceled.Load(), "expired StartLogin must clean up its own flow")
		snap1, err := svc.FlowStatus(f1.ID)
		require.NoError(t, err)
		assert.Equal(t, "pending", snap1.State)
		require.NoError(t, svc.CancelFlow(f1.ID))

		svc.RegisterProvider(&fakeAuthProvider{
			name:        "valto",
			displayName: "ValTO",
			validateFn: func(context.Context, *credentials.Record) error {
				return fmt.Errorf("upstream key check: %w", context.DeadlineExceeded)
			},
		})
		f2, err := svc.StartLogin(t.Context(), "valto", LoginOptions{Timeout: time.Minute})
		require.NoError(t, err)
		_, err = f2.Wait(t.Context())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		snap2, err := svc.FlowStatus(f2.ID)
		require.NoError(t, err)
		assert.Equal(t, "failed", snap2.State, "internal Validate timeout on a live flow must be failed, not expired")
	})

	t.Run("LogoutExisting cancels pending first-login flow before returning ErrNotFound", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "firstlogin",
			displayName: "FirstLogin",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					AuthURL: "https://auth.example.com/first",
					Wait: func(wctx context.Context) (credentials.Record, error) {
						<-wctx.Done()
						return credentials.Record{}, wctx.Err()
					},
				}, nil
			},
		})
		f, err := svc.StartLogin(t.Context(), "firstlogin", LoginOptions{Timeout: time.Minute})
		require.NoError(t, err)
		err = svc.LogoutExisting(t.Context(), "firstlogin")
		require.ErrorIs(t, err, credentials.ErrNotFound)
		snap, err := svc.FlowStatus(f.ID)
		require.NoError(t, err)
		assert.Equal(t, "canceled", snap.State)
	})

	t.Run("Logout during StartLogin provider setup aborts registration and allows later start", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		entered := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		var firstCanceled atomic.Bool
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "racy",
			displayName: "Racy",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				n := calls.Add(1)
				if n == 1 {
					close(entered)
					<-release
				}
				return &PendingFlow{
					AuthURL: "https://auth.example.com/racy",
					Wait: func(wctx context.Context) (credentials.Record, error) {
						<-wctx.Done()
						return credentials.Record{}, wctx.Err()
					},
					Cancel: func() {
						if n == 1 {
							firstCanceled.Store(true)
						}
					},
				}, nil
			},
		})

		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseFn()

		errCh := make(chan error, 1)
		go func() {
			_, err := svc.StartLogin(t.Context(), "racy", LoginOptions{Timeout: time.Minute})
			errCh <- err
		}()
		select {
		case <-entered:
		case earlyErr := <-errCh:
			t.Fatalf("StartLogin exited before entering provider setup: %v", earlyErr)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for StartLogin to enter provider setup")
		}
		require.NoError(t, svc.Logout(t.Context(), "racy"))
		releaseFn()

		select {
		case startErr := <-errCh:
			require.ErrorIs(t, startErr, context.Canceled)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for StartLogin to abort after Logout")
		}
		assert.True(t, firstCanceled.Load(), "aborted StartLogin must close its provider listener")

		// A fresh StartLogin initiated after Logout returns succeeds normally.
		f2, err := svc.StartLogin(t.Context(), "racy", LoginOptions{Timeout: time.Minute})
		require.NoError(t, err)
		require.NoError(t, svc.CancelFlow(f2.ID))
	})

	t.Run("live-flow exchange timeout stays failed while ErrFlowExpired marks expired", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "exchangeto",
			displayName: "ExchangeTO",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					AuthURL: "https://auth.example.com/ex",
					Wait: func(context.Context) (credentials.Record, error) {
						return credentials.Record{}, fmt.Errorf("code exchange failed: %w", context.DeadlineExceeded)
					},
				}, nil
			},
		})
		fEx, err := svc.StartLogin(t.Context(), "exchangeto", LoginOptions{Timeout: time.Minute})
		require.NoError(t, err)
		_, err = fEx.Wait(t.Context())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		snapEx, err := svc.FlowStatus(fEx.ID)
		require.NoError(t, err)
		assert.Equal(t, "failed", snapEx.State)
		assert.Contains(t, snapEx.Error, "code exchange failed")

		svc.RegisterProvider(&fakeAuthProvider{
			name:        "cbto",
			displayName: "CBTO",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					AuthURL: "https://auth.example.com/cb",
					Wait: func(context.Context) (credentials.Record, error) {
						return credentials.Record{}, fmt.Errorf("%w: %w", ErrFlowExpired, context.DeadlineExceeded)
					},
				}, nil
			},
		})
		fCB, err := svc.StartLogin(t.Context(), "cbto", LoginOptions{Timeout: time.Minute})
		require.NoError(t, err)
		_, err = fCB.Wait(t.Context())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		snapCB, err := svc.FlowStatus(fCB.ID)
		require.NoError(t, err)
		assert.Equal(t, "expired", snapCB.State)
	})
}

type blockingSetActiveStore struct {
	credentials.Store
	entered chan struct{}
	release chan struct{}
}

func (s *blockingSetActiveStore) SetActiveRecord(ctx context.Context, rec credentials.Record) error {
	close(s.entered)
	<-s.release
	return s.Store.SetActiveRecord(ctx, rec)
}

func TestService_SaveAPIKey(t *testing.T) {
	testenv.Isolate(t)
	ctx := t.Context()

	t.Run("saves all supported cloud API key providers and overwrites OAuth openrouter cleanly", func(t *testing.T) {
		svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())

		// Pre-seed an OAuth OpenRouter record so we verify manual API key replaces it cleanly as KindAPIKey.
		require.NoError(t, store.SetActiveRecord(ctx, credentials.Record{
			Provider:    credentials.ProviderOpenRouter,
			Kind:        credentials.KindOAuthPKCE,
			AccessToken: "sk-or-oauth-old",
			ExpiresAt:   time.Now().UTC().Add(time.Hour),
		}))

		cases := []struct {
			provider string
			key      string
			model    string
		}{
			{credentials.ProviderOpenAI, "sk-openai-test-1234", "gpt-4.1-mini"},
			{credentials.ProviderAnthropic, "sk-ant-test-1234", "claude-sonnet-4-5"},
			{credentials.ProviderGemini, "AIzaSyTestKey1234567890", "gemini-2.5-flash"},
			{credentials.ProviderOpenRouter, "sk-or-v1-manual-9999", ""},
		}

		for _, tc := range cases {
			var validatedRec credentials.Record
			cred, err := svc.SaveAPIKey(ctx, tc.provider, "  "+tc.key+"  ", "  "+tc.model+"  ", func(_ context.Context, rec credentials.Record) error {
				validatedRec = rec
				return nil
			})
			require.NoError(t, err)
			assert.Equal(t, tc.provider, validatedRec.Provider)
			assert.Equal(t, tc.key, validatedRec.APIKey)
			assert.Equal(t, tc.model, validatedRec.Model)
			assert.Equal(t, credentials.KindAPIKey, validatedRec.Kind)

			assert.Equal(t, tc.provider, cred.Provider)
			assert.Equal(t, credentials.KindAPIKey, cred.Kind)
			assert.True(t, cred.HasSecret)
			assert.Equal(t, tc.model, cred.Model)

			stored, getErr := store.Get(ctx, tc.provider)
			require.NoError(t, getErr)
			assert.Equal(t, credentials.KindAPIKey, stored.Kind)
			assert.Equal(t, tc.key, stored.APIKey)
			assert.Empty(t, stored.AccessToken)
			assert.Equal(t, tc.model, stored.Model)

			active, actErr := store.GetActive(ctx)
			require.NoError(t, actErr)
			assert.Equal(t, tc.provider, active)
		}
	})

	t.Run("rejects invalid provider, blank/control-char key, control-char model, and failed validation without mutating store", func(t *testing.T) {
		svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
		require.NoError(t, store.SetActiveRecord(ctx, credentials.Record{
			Provider: credentials.ProviderAnthropic,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-ant-existing",
		}))

		for _, badProvider := range []string{"", "monarch", "chatgpt", "ollama", "lmstudio", "agy-cli", "unknown"} {
			_, err := svc.SaveAPIKey(ctx, badProvider, "sk-valid-key", "", nil)
			require.ErrorIs(t, err, ErrUnsupportedAPIKeyProvider)
		}
		for _, badKey := range []string{"", "   ", "sk-key\n", "sk-key\r\n", "sk-\x00key", "\tsk-key"} {
			_, err := svc.SaveAPIKey(ctx, credentials.ProviderOpenAI, badKey, "", nil)
			require.ErrorIs(t, err, ErrInvalidInput)
			if trimmed := strings.TrimSpace(badKey); trimmed != "" {
				assert.NotContains(t, err.Error(), trimmed, "error must never echo raw api_key")
			}
		}
		_, err := svc.SaveAPIKey(ctx, credentials.ProviderOpenAI, "sk-valid-key", "gpt-4o\n", nil)
		require.ErrorIs(t, err, ErrInvalidInput)

		valSentinel := errors.New("upstream rejected key")
		_, err = svc.SaveAPIKey(ctx, credentials.ProviderOpenAI, "sk-bad-key", "", func(context.Context, credentials.Record) error {
			return valSentinel
		})
		require.ErrorIs(t, err, valSentinel)

		_, getErr := store.Get(ctx, credentials.ProviderOpenAI)
		assert.ErrorIs(t, getErr, credentials.ErrNotFound)
		active, actErr := store.GetActive(ctx)
		require.NoError(t, actErr)
		assert.Equal(t, credentials.ProviderAnthropic, active)
	})

	t.Run("cancels pending OAuth flow on save and rejects committing flow with ErrFlowNotCancellable", func(t *testing.T) {
		baseStore := credentials.NewStore(credentials.StoreOptions{
			Keyring:    credentials.NewMemoryKeyring(),
			FilePath:   filepath.Join(t.TempDir(), "credentials.json"),
			WarnWriter: io.Discard,
			GOOS:       "darwin",
		})
		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseCommit := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseCommit()
		blocking := &blockingSetActiveStore{Store: baseStore, entered: entered, release: release}
		svc := NewService(blocking, nil)

		// First test: pending OAuth flow is canceled when manual API key is saved.
		svcPending, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		svcPending.RegisterProvider(&fakeAuthProvider{
			name: "openrouter",
			startFn: func(_ context.Context, _ LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					AuthURL:     "https://openrouter.ai/auth",
					RedirectURI: "http://127.0.0.1:12345/cb",
					Wait: func(wctx context.Context) (credentials.Record, error) {
						<-wctx.Done()
						return credentials.Record{}, wctx.Err()
					},
				}, nil
			},
		})
		pf, err := svcPending.StartLogin(ctx, credentials.ProviderOpenRouter, LoginOptions{})
		require.NoError(t, err)
		cred, err := svcPending.SaveAPIKey(ctx, credentials.ProviderOpenRouter, "sk-or-manual", "", nil)
		require.NoError(t, err)
		assert.Equal(t, credentials.KindAPIKey, cred.Kind)
		snap, err := svcPending.FlowStatus(pf.ID)
		require.NoError(t, err)
		assert.Equal(t, "canceled", snap.State)

		// Second test: committing OAuth flow returns ErrFlowNotCancellable before validation.
		svc.RegisterProvider(&fakeAuthProvider{
			name: "openrouter",
			startFn: func(_ context.Context, _ LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					AuthURL:     "https://openrouter.ai/auth",
					RedirectURI: "http://127.0.0.1:12345/cb",
					Wait: func(context.Context) (credentials.Record, error) {
						return credentials.Record{
							Provider:    credentials.ProviderOpenRouter,
							Kind:        credentials.KindOAuthPKCE,
							AccessToken: "sk-or-committing",
						}, nil
					},
				}, nil
			},
		})
		cf, err := svc.StartLogin(ctx, credentials.ProviderOpenRouter, LoginOptions{})
		require.NoError(t, err)
		waitDone := make(chan error, 1)
		go func() {
			_, wErr := cf.Wait(ctx)
			waitDone <- wErr
		}()
		<-entered

		validateCalled := false
		_, err = svc.SaveAPIKey(ctx, credentials.ProviderOpenRouter, "sk-or-blocked", "", func(context.Context, credentials.Record) error {
			validateCalled = true
			return nil
		})
		require.ErrorIs(t, err, ErrFlowNotCancellable)
		assert.False(t, validateCalled, "committing flow must reject before running network validation")

		releaseCommit()
		require.NoError(t, <-waitDone)
	})

	t.Run("propagates FallbackCleanupError alongside committed status", func(t *testing.T) {
		baseStore := credentials.NewStore(credentials.StoreOptions{
			Keyring:    credentials.NewMemoryKeyring(),
			FilePath:   filepath.Join(t.TempDir(), "credentials.json"),
			WarnWriter: io.Discard,
			GOOS:       "darwin",
		})
		cleanupErr := &credentials.FallbackCleanupError{Provider: credentials.ProviderOpenAI, Err: errors.New("readonly fallback")}
		svc := NewService(&cleanupErrStore{Store: baseStore, cleanupErr: cleanupErr}, nil)

		cred, err := svc.SaveAPIKey(ctx, credentials.ProviderOpenAI, "sk-openai-clean", "gpt-4o", nil)
		require.Error(t, err)
		assert.True(t, credentials.IsFallbackCleanupError(err))
		assert.Equal(t, credentials.ProviderOpenAI, cred.Provider)
		assert.Equal(t, "gpt-4o", cred.Model)
	})
}

func TestService_SwitchActive(t *testing.T) {
	testenv.Isolate(t)
	ctx := t.Context()
	strPtr := func(s string) *string { return &s }

	t.Run("switches providers, updates/resets models, returns localBaseURL, and enforces guards", func(t *testing.T) {
		svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
		require.NoError(t, store.SetActiveRecord(ctx, credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-open",
			Model:    "gpt-4o-mini",
		}))
		require.NoError(t, store.Set(ctx, credentials.Record{
			Provider: credentials.ProviderAnthropic,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-ant",
			Model:    "claude-sonnet-4-5",
		}))
		require.NoError(t, store.Set(ctx, credentials.Record{
			Provider: credentials.ProviderOllama,
			Kind:     credentials.KindLocal,
			BaseURL:  "http://127.0.0.1:11434/v1",
			Model:    "llama3.2",
		}))
		require.NoError(t, store.Set(ctx, credentials.Record{
			Provider:    credentials.ProviderChatGPT,
			Kind:        credentials.KindOAuthPKCE,
			AccessToken: "tok-expired",
			ExpiresAt:   time.Now().UTC().Add(-time.Minute),
		}))

		// Switch to anthropic preserving model.
		cred, localURL, err := svc.SwitchActive(ctx, credentials.ProviderAnthropic, nil)
		require.NoError(t, err)
		assert.Equal(t, credentials.ProviderAnthropic, cred.Provider)
		assert.Equal(t, "claude-sonnet-4-5", cred.Model)
		assert.Empty(t, localURL)

		// Reset non-local model to empty.
		cred, _, err = svc.SwitchActive(ctx, credentials.ProviderAnthropic, strPtr(""))
		require.NoError(t, err)
		assert.Empty(t, cred.Model)

		// Switch to ollama and verify localBaseURL is returned; empty model rejected.
		_, _, err = svc.SwitchActive(ctx, credentials.ProviderOllama, strPtr(" "))
		require.ErrorIs(t, err, ErrInvalidInput)
		cred, localURL, err = svc.SwitchActive(ctx, credentials.ProviderOllama, strPtr("qwen2.5:7b"))
		require.NoError(t, err)
		assert.Equal(t, credentials.ProviderOllama, cred.Provider)
		assert.Equal(t, "qwen2.5:7b", cred.Model)
		assert.Equal(t, "http://127.0.0.1:11434/v1", localURL)

		// Rejections: empty provider, unsupported/non-AI provider, control chars, not found, expired.
		_, _, err = svc.SwitchActive(ctx, "", nil)
		require.ErrorIs(t, err, ErrInvalidInput)
		for _, bad := range []string{"monarch", "agy-cli", "claude-cli", "unknown"} {
			_, _, err = svc.SwitchActive(ctx, bad, nil)
			require.ErrorIs(t, err, ErrUnsupportedProvider)
		}
		_, _, err = svc.SwitchActive(ctx, credentials.ProviderOpenAI, strPtr("gpt-4o\n"))
		require.ErrorIs(t, err, ErrInvalidInput)
		_, _, err = svc.SwitchActive(ctx, credentials.ProviderGemini, nil)
		require.ErrorIs(t, err, credentials.ErrNotFound)
		_, _, err = svc.SwitchActive(ctx, credentials.ProviderChatGPT, nil)
		require.ErrorIs(t, err, credentials.ErrCredentialExpired)
	})

	t.Run("rejects committing flow and propagates FallbackCleanupError", func(t *testing.T) {
		baseStore := credentials.NewStore(credentials.StoreOptions{
			Keyring:    credentials.NewMemoryKeyring(),
			FilePath:   filepath.Join(t.TempDir(), "credentials.json"),
			WarnWriter: io.Discard,
			GOOS:       "darwin",
		})
		require.NoError(t, baseStore.Set(ctx, credentials.Record{
			Provider: credentials.ProviderOpenRouter,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-or-existing",
		}))

		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseCommit := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseCommit()
		blocking := &blockingSetActiveStore{Store: baseStore, entered: entered, release: release}
		svc := NewService(blocking, nil)
		svc.RegisterProvider(&fakeAuthProvider{
			name: "openrouter",
			startFn: func(_ context.Context, _ LoginOptions) (*PendingFlow, error) {
				return &PendingFlow{
					AuthURL:     "https://openrouter.ai/auth",
					RedirectURI: "http://127.0.0.1:12345/cb",
					Wait: func(context.Context) (credentials.Record, error) {
						return credentials.Record{
							Provider:    credentials.ProviderOpenRouter,
							Kind:        credentials.KindOAuthPKCE,
							AccessToken: "sk-or-new",
						}, nil
					},
				}, nil
			},
		})
		cf, err := svc.StartLogin(ctx, credentials.ProviderOpenRouter, LoginOptions{})
		require.NoError(t, err)
		waitDone := make(chan error, 1)
		go func() {
			_, wErr := cf.Wait(ctx)
			waitDone <- wErr
		}()
		<-entered

		_, _, err = svc.SwitchActive(ctx, credentials.ProviderOpenRouter, nil)
		require.ErrorIs(t, err, ErrFlowNotCancellable)

		releaseCommit()
		require.NoError(t, <-waitDone)

		// FallbackCleanupError returns both credential and cleanup error.
		cleanupErr := &credentials.FallbackCleanupError{Provider: credentials.ProviderOpenRouter, Err: errors.New("readonly fallback")}
		svcCleanup := NewService(&cleanupErrStore{Store: baseStore, cleanupErr: cleanupErr}, nil)
		cred, _, err := svcCleanup.SwitchActive(ctx, credentials.ProviderOpenRouter, nil)
		require.Error(t, err)
		assert.True(t, credentials.IsFallbackCleanupError(err))
		assert.Equal(t, credentials.ProviderOpenRouter, cred.Provider)
	})
}
