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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/application/flowtrack"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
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

	var promptedURL string
	browserCalled := false
	status, err := svc.Login(t.Context(), "fakeoauth", LoginOptions{
		Model:     "model-from-flag",
		NoBrowser: true,
		OpenBrowser: func(context.Context, string) error {
			browserCalled = true
			return nil
		},
		OnPrompt: func(authURL string) {
			promptedURL = authURL
		},
	})
	require.NoError(t, err)
	assert.False(t, browserCalled, "-no-browser must skip browser launch")
	assert.Equal(t, "https://auth.example.com/authorize?state=abc", promptedURL)
	assert.Equal(t, "fakeoauth", status.Provider)
	assert.Equal(t, "model-from-flag", status.Model)
	assert.True(t, status.HasSecret)

	// Browser error falls back to OnPrompt.
	promptedURL = ""
	_, err = svc.Login(t.Context(), "fakeoauth", LoginOptions{
		OpenBrowser: func(context.Context, string) error {
			return errors.New("headless")
		},
		OnPrompt: func(authURL string) {
			promptedURL = authURL
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "https://auth.example.com/authorize?state=abc", promptedURL)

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

	_, err := svc.Login(t.Context(), "unknown", LoginOptions{})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnknownProvider)

	svc.RegisterProvider(&fakeAuthProvider{
		name:        "bad",
		displayName: "Bad",
		validateFn: func(context.Context, *credentials.Record) error {
			return errors.New("token rejected")
		},
	})
	flow, err := svc.StartLogin(t.Context(), "bad", LoginOptions{NoBrowser: true})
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

func (f *failingActiveStore) SetActive(_ context.Context, _ string) error {
	return f.setActiveErr
}

func (f *failingActiveStore) SetActiveRecord(_ context.Context, _ credentials.Record) error {
	return f.setActiveErr
}

func TestService_UniquePublicFlowIDsAndDirectFlowCancel(t *testing.T) {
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

		// Second login gets a distinct public flow ID; delayed CancelFlow(f1.ID) cannot cancel f2.
		f2, err := svc.StartLogin(t.Context(), "dup", LoginOptions{})
		require.NoError(t, err)
		assert.NotEqual(t, f1.ID, f2.ID)
		require.NoError(t, svc.CancelFlow(f1.ID))
		snap2, err := svc.FlowStatus(f2.ID)
		require.NoError(t, err)
		assert.Equal(t, "pending", snap2.State)
		require.NoError(t, svc.CancelFlow(f2.ID))
	})

	t.Run("SetActive failure keeps error visible", func(t *testing.T) {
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

		_, err := svc.Login(t.Context(), "rollbackp", LoginOptions{NoBrowser: true})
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
		_, err := svc.Login(t.Context(), "expected", LoginOptions{NoBrowser: true})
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

	t.Run("Login invokes OnPrompt even when OpenBrowser succeeds", func(t *testing.T) {
		svc, _ := newTestAuthService(t, credentials.NewMemoryKeyring())
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "prompted",
			displayName: "Prompted",
		})
		var browserURL, promptedURL string
		_, err := svc.Login(t.Context(), "prompted", LoginOptions{
			OpenBrowser: func(_ context.Context, rawURL string) error {
				browserURL = rawURL
				return nil
			},
			OnPrompt: func(rawURL string) {
				promptedURL = rawURL
			},
		})
		require.NoError(t, err)
		assert.NotEmpty(t, browserURL)
		assert.Equal(t, browserURL, promptedURL)
	})

	t.Run("rejects store without atomic SetActiveRecord", func(t *testing.T) {
		baseStore := credentials.NewStore(credentials.StoreOptions{
			Keyring:  credentials.NewMemoryKeyring(),
			FilePath: filepath.Join(t.TempDir(), "creds.json"),
			GOOS:     "darwin",
		})
		nonAtomic := struct{ credentials.Store }{Store: baseStore}
		svc := NewService(nonAtomic, slog.New(slog.NewTextHandler(io.Discard, nil)))
		svc.RegisterProvider(&fakeAuthProvider{name: "nonatomic", displayName: "NonAtomic"})

		_, err := svc.Login(t.Context(), "nonatomic", LoginOptions{NoBrowser: true})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "atomic")
		_, getErr := baseStore.Get(t.Context(), "nonatomic")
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
		svc.RegisterProvider(&fakeAuthProvider{
			name:        "prune",
			displayName: "Prune",
			startFn: func(context.Context, LoginOptions) (*PendingFlow, error) {
				n := seq.Add(1)
				return &PendingFlow{
					ID:      fmt.Sprintf("flow-prune-%d", n),
					AuthURL: "https://auth.example.com/start",
					Wait: func(context.Context) (credentials.Record, error) {
						return credentials.Record{Provider: "prune", Kind: credentials.KindAPIKey, APIKey: "sk-p"}, nil
					},
				}, nil
			},
		})

		total := flowtrack.DefaultMaxTerminal + 4
		flows := make([]*PendingFlow, 0, total)
		for i := 0; i < total; i++ {
			f, err := svc.StartLogin(t.Context(), "prune", LoginOptions{})
			require.NoError(t, err)
			flows = append(flows, f)
		}
		for _, f := range flows {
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

		rec, err := svc.Login(waitCtx, "commitiso", LoginOptions{NoBrowser: true})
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
		assert.Equal(t, "failed", snap.State)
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
	return s.Store.(activeRecordSetter).SetActiveRecord(ctx, rec)
}

type nonAtomicStore struct {
	credentials.Store
}

type cleanupErrStore struct {
	credentials.Store
	cleanupErr error
}

func (s *cleanupErrStore) SetActiveRecord(ctx context.Context, rec credentials.Record) error {
	if err := s.Store.(activeRecordSetter).SetActiveRecord(ctx, rec); err != nil {
		return err
	}
	return s.cleanupErr
}

func TestService_SaveActiveRecord(t *testing.T) {
	t.Run("atomically saves and activates credential record", func(t *testing.T) {
		svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
		require.NoError(t, store.Set(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-old",
		}))
		require.NoError(t, store.SetActive(t.Context(), credentials.ProviderOpenAI))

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
		require.NoError(t, store.SetActive(t.Context(), credentials.ProviderOpenAI))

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

	t.Run("rejects empty provider and non-atomic store", func(t *testing.T) {
		svc, store := newTestAuthService(t, credentials.NewMemoryKeyring())
		err := svc.SaveActiveRecord(t.Context(), credentials.Record{Kind: credentials.KindAPIKey, APIKey: "sk-x"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "provider cannot be empty")

		nonAtomicSvc := NewService(nonAtomicStore{Store: store}, nil)
		err = nonAtomicSvc.SaveActiveRecord(t.Context(), credentials.Record{
			Provider: credentials.ProviderOpenAI,
			Kind:     credentials.KindAPIKey,
			APIKey:   "sk-x",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not support atomic save")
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

	t.Run("OAuth StartLogin and Login preserve committed record and completed state on FallbackCleanupError", func(t *testing.T) {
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

		status, loginErr := wrapSvc.Login(t.Context(), credentials.ProviderOpenRouter, LoginOptions{NoBrowser: true})
		require.ErrorAs(t, loginErr, &gotCleanup)
		assert.Equal(t, credentials.ProviderOpenRouter, status.Provider)
		assert.True(t, status.HasSecret)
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
	_, err := svc.Login(ctx, "fakeoauth", LoginOptions{NoBrowser: true})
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
