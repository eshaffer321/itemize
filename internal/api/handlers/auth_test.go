package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/adapters/clients/localprobe"
	"github.com/eshaffer321/itemize/internal/api/dto"
	authsvc "github.com/eshaffer321/itemize/internal/application/auth"
	"github.com/eshaffer321/itemize/internal/application/flowtrack"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

type stubAuthProvider struct {
	name    string
	startFn func(ctx context.Context, opts authsvc.LoginOptions) (*authsvc.PendingFlow, error)
}

func (p *stubAuthProvider) Name() string        { return p.name }
func (p *stubAuthProvider) DisplayName() string { return strings.ToUpper(p.name) }
func (p *stubAuthProvider) StartLogin(ctx context.Context, opts authsvc.LoginOptions) (*authsvc.PendingFlow, error) {
	if p.startFn != nil {
		return p.startFn(ctx, opts)
	}
	return &authsvc.PendingFlow{
		AuthURL:     "https://auth.example.com/authorize?state=st-1&code_challenge=cc",
		RedirectURI: "http://127.0.0.1:43210/callback",
		Wait: func(wctx context.Context) (credentials.Record, error) {
			<-wctx.Done()
			return credentials.Record{}, wctx.Err()
		},
	}, nil
}
func (p *stubAuthProvider) Validate(context.Context, *credentials.Record) error { return nil }

type cleanupErrCredStore struct {
	credentials.Store
	err error
}

func (s *cleanupErrCredStore) SetActiveRecord(ctx context.Context, rec credentials.Record) error {
	if err := s.Store.SetActiveRecord(ctx, rec); err != nil {
		return err
	}
	return s.err
}

func (s *cleanupErrCredStore) ActivateExisting(ctx context.Context, provider string, model *string) (credentials.Record, error) {
	rec, err := s.Store.ActivateExisting(ctx, provider, model)
	if err != nil {
		return credentials.Record{}, err
	}
	return rec, s.err
}

type failingCredStore struct {
	credentials.Store
	getErr    error
	listErr   error
	deleteErr error
}

func (s *failingCredStore) Get(ctx context.Context, provider string) (*credentials.Record, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.Store.Get(ctx, provider)
}

func (s *failingCredStore) List(ctx context.Context) ([]credentials.RedactedStatus, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.Store.List(ctx)
}

func (s *failingCredStore) StatusSnapshot(ctx context.Context) (credentials.StoreInfo, []credentials.RedactedStatus, string, error) {
	if s.listErr != nil {
		return credentials.StoreInfo{}, nil, "", s.listErr
	}
	return s.Store.StatusSnapshot(ctx)
}

func (s *failingCredStore) Delete(ctx context.Context, provider string) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	return s.Store.Delete(ctx, provider)
}

func newTestAuthHandler(t *testing.T, store credentials.Store, deps AuthDeps, logger *slog.Logger) (*AuthHandler, *authsvc.Service, chi.Router) {
	t.Helper()
	if store == nil {
		credPath := filepath.Join(t.TempDir(), "credentials.json")
		store = credentials.NewStore(credentials.StoreOptions{
			FilePath:        credPath,
			DisableKeychain: true,
			ForceFile:       true,
			GOOS:            "linux",
		})
	}
	svc := authsvc.NewService(store, logger)
	h := NewAuthHandler(svc, &config.Config{}, logger, deps)
	t.Cleanup(func() {
		h.Cancel()
		_ = h.Wait(context.Background())
	})
	r := chi.NewRouter()
	r.Get("/api/auth/status", h.Status)
	r.Post("/api/auth/api-key", h.SaveAPIKey)
	r.Put("/api/auth/active", h.SetActive)
	r.Get("/api/auth/local/discover", h.DiscoverLocal)
	r.Post("/api/auth/local/select", h.SelectLocal)
	r.Get("/api/auth/flows/{flowId}", h.FlowStatus)
	r.Delete("/api/auth/flows/{flowId}", h.CancelFlow)
	r.Post("/api/auth/{provider}/start", h.Start)
	r.Delete("/api/auth/{provider}", h.Disconnect)
	return h, svc, r
}

func TestAuthHandler_Status(t *testing.T) {
	testenv.Isolate(t)

	t.Run("omits store_path, returns non-nil slices, and sanitizes unconfigured backend", func(t *testing.T) {
		credPath := filepath.Join(t.TempDir(), "secret-credentials.json")
		store := credentials.NewStore(credentials.StoreOptions{
			FilePath:        credPath,
			DisableKeychain: true,
			ForceFile:       true,
			GOOS:            "linux",
		})
		_, svc, r := newTestAuthHandler(t, store, AuthDeps{
			ResolveBackend: func(*config.Config, credentials.Store, *slog.Logger) (clients.BackendResolution, error) {
				return clients.BackendResolution{
					FixHint:  "run itemize init",
					Warnings: []string{"warning with /Users/alice/file"},
				}, errors.New("failed reading OPENAI_API_KEY=sk-test-1234567890")
			},
		}, nil)
		svc.RegisterProvider(&stubAuthProvider{name: "openrouter"})

		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/status", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		body := rec.Body.String()
		assert.NotContains(t, body, "store_path")
		assert.NotContains(t, body, credPath)
		assert.NotContains(t, body, "sk-test-1234567890")
		assert.NotContains(t, body, "/Users/alice")
		assert.Contains(t, body, `"credentials":[]`)

		var resp dto.AuthStatusResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, credentials.BackendFile, resp.Storage)
		assert.Equal(t, []string{"openrouter"}, resp.RegisteredProviders)
		assert.False(t, resp.EffectiveBackend.Configured)
		assert.Equal(t, "none", resp.EffectiveBackend.PrecedenceSource)
		assert.Equal(t, "run itemize init", resp.EffectiveBackend.FixHint)
		require.Len(t, resp.EffectiveBackend.Warnings, 1)
		assert.NotContains(t, resp.EffectiveBackend.Warnings[0], "/Users/alice")
	})

	t.Run("strips URL path from effective_backend.endpoint matching CLI auth status", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEY", "sk-test-1234567890")
		t.Setenv("OPENAI_BASE_URL", "https://proxy.example:8443/v1/SECRET_PATH_TOKEN")
		_, _, r := newTestAuthHandler(t, nil, AuthDeps{}, nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/status", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		assert.NotContains(t, rec.Body.String(), "SECRET_PATH_TOKEN")
		var resp dto.AuthStatusResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "https://proxy.example:8443", resp.EffectiveBackend.Endpoint)
	})

	t.Run("returns 500 when store status fails", func(t *testing.T) {
		base := credentials.NewStore(credentials.StoreOptions{
			Keyring:  credentials.NewMemoryKeyring(),
			FilePath: filepath.Join(t.TempDir(), "c.json"),
			GOOS:     "darwin",
		})
		_, _, r := newTestAuthHandler(t, &failingCredStore{Store: base, listErr: errors.New("boom sk-1234567890")}, AuthDeps{}, nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/status", nil))
		require.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.NotContains(t, rec.Body.String(), "sk-1234567890")
	})
}

func TestAuthHandler_StartPollCancelLifecycle(t *testing.T) {
	testenv.Isolate(t)

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewJSONHandler(lockedWriter{mu: &logMu, w: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var browserCalled atomic.Int32
	var browserShouldFail atomic.Bool
	_, svc, r := newTestAuthHandler(t, nil, AuthDeps{
		FlowTimeout: time.Minute,
		OpenBrowser: func(_ context.Context, targetURL string) error {
			browserCalled.Add(1)
			if browserShouldFail.Load() {
				return fmt.Errorf("failed opening %s", targetURL)
			}
			return nil
		},
	}, logger)

	svc.RegisterProvider(&stubAuthProvider{name: "chatgpt"})
	svc.RegisterProvider(&stubAuthProvider{
		name: "failing",
		startFn: func(context.Context, authsvc.LoginOptions) (*authsvc.PendingFlow, error) {
			return &authsvc.PendingFlow{
				AuthURL:     "https://auth.example.com/fail?state=secret-state-xyz",
				RedirectURI: "http://127.0.0.1:43211/cb",
				Wait: func(context.Context) (credentials.Record, error) {
					return credentials.Record{}, &url.Error{
						Op:  "Post",
						URL: "https://auth.example.com/token?code=secret-code&state=secret-state-xyz",
						Err: errors.New(`rejected code_verifier="my-verifier-999" access_token=tok-abc-123`),
					}
				},
			}, nil
		},
	})
	svc.RegisterProvider(&stubAuthProvider{
		name: "brokenstart",
		startFn: func(context.Context, authsvc.LoginOptions) (*authsvc.PendingFlow, error) {
			return nil, errors.New("listener failed: code_verifier=leak-start")
		},
	})

	// 415 on wrong content type.
	req415 := httptest.NewRequest(http.MethodPost, "/api/auth/chatgpt/start", strings.NewReader(`{}`))
	req415.Header.Set("Content-Type", "text/plain")
	rec415 := httptest.NewRecorder()
	r.ServeHTTP(rec415, req415)
	assert.Equal(t, http.StatusUnsupportedMediaType, rec415.Code)

	// 400 on unknown JSON field.
	reqBadJSON := httptest.NewRequest(http.MethodPost, "/api/auth/chatgpt/start", strings.NewReader(`{"extra":true}`))
	reqBadJSON.Header.Set("Content-Type", "application/json")
	recBadJSON := httptest.NewRecorder()
	r.ServeHTTP(recBadJSON, reqBadJSON)
	assert.Equal(t, http.StatusBadRequest, recBadJSON.Code)

	// 400 on unregistered provider.
	reqUnk := httptest.NewRequest(http.MethodPost, "/api/auth/openai/start", strings.NewReader(`{}`))
	reqUnk.Header.Set("Content-Type", "application/json")
	recUnk := httptest.NewRecorder()
	r.ServeHTTP(recUnk, reqUnk)
	assert.Equal(t, http.StatusBadRequest, recUnk.Code)

	// 500 on provider start failure (never leaks error details).
	reqBroken := httptest.NewRequest(http.MethodPost, "/api/auth/brokenstart/start", nil)
	reqBroken.Header.Set("Content-Type", "application/json")
	recBroken := httptest.NewRecorder()
	r.ServeHTTP(recBroken, reqBroken)
	assert.Equal(t, http.StatusInternalServerError, recBroken.Code)
	assert.NotContains(t, recBroken.Body.String(), "leak-start")

	// Empty body defaults open_browser to false.
	reqStart := httptest.NewRequest(http.MethodPost, "/api/auth/chatgpt/start", nil)
	reqStart.Header.Set("Content-Type", "application/json")
	recStart := httptest.NewRecorder()
	r.ServeHTTP(recStart, reqStart)
	require.Equal(t, http.StatusAccepted, recStart.Code)
	assert.Zero(t, browserCalled.Load())

	var started dto.StartAuthResponse
	require.NoError(t, json.NewDecoder(recStart.Body).Decode(&started))
	assert.Equal(t, "pending", started.Status)
	assert.False(t, started.BrowserOpened)
	assert.NotEmpty(t, started.AuthURL)
	assert.NotEmpty(t, started.RedirectURI)

	// Poll pending flow.
	recPoll := httptest.NewRecorder()
	r.ServeHTTP(recPoll, httptest.NewRequest(http.MethodGet, "/api/auth/flows/"+started.FlowID, nil))
	require.Equal(t, http.StatusOK, recPoll.Code)
	var polled dto.AuthFlowResponse
	require.NoError(t, json.NewDecoder(recPoll.Body).Decode(&polled))
	assert.Equal(t, "pending", polled.Status)
	assert.Equal(t, started.AuthURL, polled.AuthURL)

	// Cancel pending flow -> 200 "cancelled"; second cancel -> 409 conflict.
	recCancel := httptest.NewRecorder()
	r.ServeHTTP(recCancel, httptest.NewRequest(http.MethodDelete, "/api/auth/flows/"+started.FlowID, nil))
	require.Equal(t, http.StatusOK, recCancel.Code)
	var cancelResp dto.CancelAuthFlowResponse
	require.NoError(t, json.NewDecoder(recCancel.Body).Decode(&cancelResp))
	assert.Equal(t, "cancelled", cancelResp.Status)
	assert.Equal(t, started.FlowID, cancelResp.FlowID)

	recCancel2 := httptest.NewRecorder()
	r.ServeHTTP(recCancel2, httptest.NewRequest(http.MethodDelete, "/api/auth/flows/"+started.FlowID, nil))
	require.Equal(t, http.StatusConflict, recCancel2.Code)
	var conflictErr dto.APIError
	require.NoError(t, json.NewDecoder(recCancel2.Body).Decode(&conflictErr))
	assert.Equal(t, dto.ErrCodeConflict, conflictErr.Code)

	// Poll cancelled flow -> "cancelled" without error or auth_url.
	recPollCxl := httptest.NewRecorder()
	r.ServeHTTP(recPollCxl, httptest.NewRequest(http.MethodGet, "/api/auth/flows/"+started.FlowID, nil))
	require.Equal(t, http.StatusOK, recPollCxl.Code)
	var polledCxl dto.AuthFlowResponse
	require.NoError(t, json.NewDecoder(recPollCxl.Body).Decode(&polledCxl))
	assert.Equal(t, "cancelled", polledCxl.Status)
	assert.Empty(t, polledCxl.AuthURL)
	assert.Empty(t, polledCxl.Error)

	// Unknown flow -> 404.
	rec404 := httptest.NewRecorder()
	r.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/api/auth/flows/does-not-exist", nil))
	assert.Equal(t, http.StatusNotFound, rec404.Code)
	recDel404 := httptest.NewRecorder()
	r.ServeHTTP(recDel404, httptest.NewRequest(http.MethodDelete, "/api/auth/flows/does-not-exist", nil))
	assert.Equal(t, http.StatusNotFound, recDel404.Code)

	// open_browser: true failure is non-fatal and never logs auth_url.
	browserShouldFail.Store(true)
	reqOpenFail := httptest.NewRequest(http.MethodPost, "/api/auth/chatgpt/start", strings.NewReader(`{"open_browser":true}`))
	reqOpenFail.Header.Set("Content-Type", "application/json")
	recOpenFail := httptest.NewRecorder()
	r.ServeHTTP(recOpenFail, reqOpenFail)
	require.Equal(t, http.StatusAccepted, recOpenFail.Code)
	var openFailResp dto.StartAuthResponse
	require.NoError(t, json.NewDecoder(recOpenFail.Body).Decode(&openFailResp))
	assert.False(t, openFailResp.BrowserOpened)
	assert.Equal(t, int32(1), browserCalled.Load())

	// open_browser: true success reports browser_opened: true.
	browserShouldFail.Store(false)
	reqOpenOK := httptest.NewRequest(http.MethodPost, "/api/auth/chatgpt/start", strings.NewReader(`{"open_browser":true}`))
	reqOpenOK.Header.Set("Content-Type", "application/json")
	recOpenOK := httptest.NewRecorder()
	r.ServeHTTP(recOpenOK, reqOpenOK)
	require.Equal(t, http.StatusAccepted, recOpenOK.Code)
	var openOKResp dto.StartAuthResponse
	require.NoError(t, json.NewDecoder(recOpenOK.Body).Decode(&openOKResp))
	assert.True(t, openOKResp.BrowserOpened)

	// If another start replaces the flow during OpenBrowser, Start reports the updated state without stale URLs.
	var replSvc *authsvc.Service
	_, replSvc, replRouter := newTestAuthHandler(t, nil, AuthDeps{
		OpenBrowser: func(ctx context.Context, _ string) error {
			_, sErr := replSvc.StartLogin(ctx, "chatgpt", authsvc.LoginOptions{Timeout: time.Minute})
			return sErr
		},
	}, nil)
	replSvc.RegisterProvider(&stubAuthProvider{name: "chatgpt"})
	reqRepl := httptest.NewRequest(http.MethodPost, "/api/auth/chatgpt/start", strings.NewReader(`{"open_browser":true}`))
	reqRepl.Header.Set("Content-Type", "application/json")
	recRepl := httptest.NewRecorder()
	replRouter.ServeHTTP(recRepl, reqRepl)
	require.Equal(t, http.StatusAccepted, recRepl.Code)
	var replResp dto.StartAuthResponse
	require.NoError(t, json.NewDecoder(recRepl.Body).Decode(&replResp))
	assert.Equal(t, "cancelled", replResp.Status)
	assert.Empty(t, replResp.AuthURL)
	assert.Empty(t, replResp.RedirectURI)

	// If enough replacements occur during OpenBrowser to prune the flow (ErrFlowNotFound),
	// Start must still omit stale URLs and avoid reporting "pending".
	var pruneSvc *authsvc.Service
	_, pruneSvc, pruneRouter := newTestAuthHandler(t, nil, AuthDeps{
		OpenBrowser: func(ctx context.Context, _ string) error {
			for range flowtrack.DefaultMaxTerminal + 1 {
				if _, sErr := pruneSvc.StartLogin(ctx, "chatgpt", authsvc.LoginOptions{Timeout: time.Minute}); sErr != nil {
					return sErr
				}
			}
			return nil
		},
	}, nil)
	pruneSvc.RegisterProvider(&stubAuthProvider{name: "chatgpt"})
	reqPrune := httptest.NewRequest(http.MethodPost, "/api/auth/chatgpt/start", strings.NewReader(`{"open_browser":true}`))
	reqPrune.Header.Set("Content-Type", "application/json")
	recPrune := httptest.NewRecorder()
	pruneRouter.ServeHTTP(recPrune, reqPrune)
	require.Equal(t, http.StatusAccepted, recPrune.Code)
	var pruneResp dto.StartAuthResponse
	require.NoError(t, json.NewDecoder(recPrune.Body).Decode(&pruneResp))
	assert.Equal(t, "cancelled", pruneResp.Status)
	assert.Empty(t, pruneResp.AuthURL)
	assert.Empty(t, pruneResp.RedirectURI)

	// Use a dedicated short-timeout handler for expiry so the pending/cancel cases above cannot flake.
	_, expSvc, expRouter := newTestAuthHandler(t, nil, AuthDeps{FlowTimeout: 30 * time.Millisecond}, nil)
	expSvc.RegisterProvider(&stubAuthProvider{name: "chatgpt"})
	reqExp := httptest.NewRequest(http.MethodPost, "/api/auth/chatgpt/start", nil)
	reqExp.Header.Set("Content-Type", "application/json")
	recExp := httptest.NewRecorder()
	expRouter.ServeHTTP(recExp, reqExp)
	require.Equal(t, http.StatusAccepted, recExp.Code)
	var expStart dto.StartAuthResponse
	require.NoError(t, json.NewDecoder(recExp.Body).Decode(&expStart))

	require.Eventually(t, func() bool {
		rec := httptest.NewRecorder()
		expRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/flows/"+expStart.FlowID, nil))
		var resp dto.AuthFlowResponse
		return rec.Code == http.StatusOK && json.NewDecoder(rec.Body).Decode(&resp) == nil && resp.Status == "expired"
	}, 2*time.Second, 10*time.Millisecond)

	// Failing flow sanitizes secrets from error response and logs.
	reqFail := httptest.NewRequest(http.MethodPost, "/api/auth/failing/start", strings.NewReader(`{}`))
	reqFail.Header.Set("Content-Type", "application/json")
	recFail := httptest.NewRecorder()
	r.ServeHTTP(recFail, reqFail)
	require.Equal(t, http.StatusAccepted, recFail.Code)
	var failStart dto.StartAuthResponse
	require.NoError(t, json.NewDecoder(recFail.Body).Decode(&failStart))

	var failPollBody string
	require.Eventually(t, func() bool {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/flows/"+failStart.FlowID, nil))
		var resp dto.AuthFlowResponse
		if rec.Code == http.StatusOK && json.Unmarshal(rec.Body.Bytes(), &resp) == nil && resp.Status == "failed" {
			failPollBody = rec.Body.String()
			return true
		}
		return false
	}, 2*time.Second, 15*time.Millisecond)
	for _, secret := range []string{"secret-code", "secret-state-xyz", "my-verifier-999", "tok-abc-123"} {
		assert.NotContains(t, failPollBody, secret)
	}
	// Wait until the worker goroutine actually emits the failure log entry before checking redaction.
	var logs string
	require.Eventually(t, func() bool {
		logMu.Lock()
		logs = logBuf.String()
		logMu.Unlock()
		return strings.Contains(logs, "auth flow ended with error") && strings.Contains(logs, failStart.FlowID)
	}, 2*time.Second, 10*time.Millisecond)
	for _, secret := range []string{"secret-code", "secret-state-xyz", "my-verifier-999", "tok-abc-123", "leak-start", "state=st-1"} {
		assert.NotContains(t, logs, secret)
	}
}

func TestAuthHandler_GlobalCap429AndShutdown503(t *testing.T) {
	testenv.Isolate(t)

	h, svc, r := newTestAuthHandler(t, nil, AuthDeps{FlowTimeout: time.Minute}, nil)
	for i := range 5 {
		svc.RegisterProvider(&stubAuthProvider{name: fmt.Sprintf("p%d", i)})
	}
	for i := range 4 {
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/auth/p%d/start", i), nil)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		require.Equal(t, http.StatusAccepted, rec.Code)
	}
	req429 := httptest.NewRequest(http.MethodPost, "/api/auth/p4/start", nil)
	req429.Header.Set("Content-Type", "application/json")
	rec429 := httptest.NewRecorder()
	r.ServeHTTP(rec429, req429)
	require.Equal(t, http.StatusTooManyRequests, rec429.Code)
	var apiErr dto.APIError
	require.NoError(t, json.NewDecoder(rec429.Body).Decode(&apiErr))
	assert.Equal(t, dto.ErrCodeTooManyRequests, apiErr.Code)

	h.Cancel()
	require.NoError(t, h.Wait(context.Background()))

	req503 := httptest.NewRequest(http.MethodPost, "/api/auth/p0/start", nil)
	req503.Header.Set("Content-Type", "application/json")
	rec503 := httptest.NewRecorder()
	r.ServeHTTP(rec503, req503)
	assert.Equal(t, http.StatusServiceUnavailable, rec503.Code)
}

type blockingCommitStore struct {
	credentials.Store
	entered chan struct{}
	release chan struct{}
}

func (s *blockingCommitStore) SetActiveRecord(ctx context.Context, rec credentials.Record) error {
	close(s.entered)
	<-s.release
	return s.Store.SetActiveRecord(ctx, rec)
}

func TestAuthHandler_CommittingMapsToPendingWithoutAuthURLAndReturns409OnCancel(t *testing.T) {
	testenv.Isolate(t)

	base := credentials.NewStore(credentials.StoreOptions{
		FilePath:        filepath.Join(t.TempDir(), "creds.json"),
		DisableKeychain: true,
		ForceFile:       true,
		GOOS:            "linux",
	})
	bs := &blockingCommitStore{
		Store:   base,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	var releaseOnce sync.Once
	// Defer (not t.Cleanup) so the barrier unlocks before newTestAuthHandler's t.Cleanup waits.
	defer releaseOnce.Do(func() { close(bs.release) })

	_, svc, r := newTestAuthHandler(t, bs, AuthDeps{FlowTimeout: time.Minute}, nil)
	// Pre-seed a credential for openrouter so we can verify DELETE /api/auth/openrouter also returns 409 while committing.
	require.NoError(t, base.Set(t.Context(), credentials.Record{
		Provider: credentials.ProviderOpenRouter,
		Kind:     credentials.KindAPIKey,
		APIKey:   "sk-or-v1-existing-1234567890",
	}))
	svc.RegisterProvider(&stubAuthProvider{
		name: credentials.ProviderOpenRouter,
		startFn: func(context.Context, authsvc.LoginOptions) (*authsvc.PendingFlow, error) {
			return &authsvc.PendingFlow{
				AuthURL:     "https://auth.example.com/fast?state=st",
				RedirectURI: "http://127.0.0.1:43219/cb",
				Wait: func(context.Context) (credentials.Record, error) {
					return credentials.Record{Provider: credentials.ProviderOpenRouter, Kind: credentials.KindAPIKey, APIKey: "sk-fast-1234567890"}, nil
				},
			}, nil
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/api/auth/openrouter/start", nil)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	require.Equal(t, http.StatusAccepted, rec.Code)
	var started dto.StartAuthResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&started))

	select {
	case <-bs.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SetActiveRecord to start")
	}

	pollRec := httptest.NewRecorder()
	r.ServeHTTP(pollRec, httptest.NewRequest(http.MethodGet, "/api/auth/flows/"+started.FlowID, nil))
	require.Equal(t, http.StatusOK, pollRec.Code)
	var polled dto.AuthFlowResponse
	require.NoError(t, json.NewDecoder(pollRec.Body).Decode(&polled))
	assert.Equal(t, "pending", polled.Status)
	assert.Empty(t, polled.AuthURL)
	assert.Empty(t, polled.RedirectURI)

	cxlRec := httptest.NewRecorder()
	r.ServeHTTP(cxlRec, httptest.NewRequest(http.MethodDelete, "/api/auth/flows/"+started.FlowID, nil))
	assert.Equal(t, http.StatusConflict, cxlRec.Code)

	discRec := httptest.NewRecorder()
	r.ServeHTTP(discRec, httptest.NewRequest(http.MethodDelete, "/api/auth/openrouter", nil))
	assert.Equal(t, http.StatusConflict, discRec.Code)

	releaseOnce.Do(func() { close(bs.release) })
	require.Eventually(t, func() bool {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/flows/"+started.FlowID, nil))
		var resp dto.AuthFlowResponse
		return rec.Code == http.StatusOK && json.NewDecoder(rec.Body).Decode(&resp) == nil && resp.Status == "completed"
	}, 2*time.Second, 15*time.Millisecond)
}

func TestAuthHandler_Disconnect(t *testing.T) {
	testenv.Isolate(t)

	credPath := filepath.Join(t.TempDir(), "creds.json")
	store := credentials.NewStore(credentials.StoreOptions{
		FilePath:        credPath,
		DisableKeychain: true,
		ForceFile:       true,
		GOOS:            "linux",
	})
	_, svc, r := newTestAuthHandler(t, store, AuthDeps{}, nil)

	for _, invalid := range []string{"monarch", "agy-cli", "unknown"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/auth/"+invalid, nil))
		assert.Equal(t, http.StatusBadRequest, rec.Code, invalid)
	}

	// Absent reserved provider returns 404.
	rec404 := httptest.NewRecorder()
	r.ServeHTTP(rec404, httptest.NewRequest(http.MethodDelete, "/api/auth/openai", nil))
	assert.Equal(t, http.StatusNotFound, rec404.Code)

	// Stored provider deletes cleanly with 200; second delete returns 404.
	require.NoError(t, svc.SaveActiveRecord(t.Context(), credentials.Record{
		Provider: credentials.ProviderAnthropic,
		Kind:     credentials.KindAPIKey,
		APIKey:   "sk-ant-test-1234567890",
	}))
	rec200 := httptest.NewRecorder()
	r.ServeHTTP(rec200, httptest.NewRequest(http.MethodDelete, "/api/auth/anthropic", nil))
	require.Equal(t, http.StatusOK, rec200.Code)
	assert.NotContains(t, rec200.Body.String(), "sk-ant-test-1234567890")

	recAgain := httptest.NewRecorder()
	r.ServeHTTP(recAgain, httptest.NewRequest(http.MethodDelete, "/api/auth/anthropic", nil))
	assert.Equal(t, http.StatusNotFound, recAgain.Code)
}

func TestAuthHandler_LocalDiscoverAndSelect(t *testing.T) {
	testenv.Isolate(t)

	baseStore := credentials.NewStore(credentials.StoreOptions{
		Keyring:  credentials.NewMemoryKeyring(),
		FilePath: filepath.Join(t.TempDir(), "creds.json"),
		GOOS:     "darwin",
	})
	var probeResp localprobe.Server
	var capsResp []string
	var capsKnown bool
	_, _, r := newTestAuthHandler(t, baseStore, AuthDeps{
		DiscoverLocal: func(context.Context, localprobe.Options) []localprobe.Server {
			return []localprobe.Server{
				{
					Kind:                localprobe.KindOllama,
					Name:                "Ollama",
					BaseURL:             "http://localhost:11434/v1/",
					Reachable:           true,
					Models:              []string{"nomic-embed-text:latest", "llama3.2:latest"},
					NonCompletionModels: []string{"nomic-embed-text:latest"},
					CapabilitiesKnown:   true,
					RecommendedModel:    "llama3.2:latest",
				},
				{
					Kind:      localprobe.KindLMStudio,
					Name:      "LM Studio",
					BaseURL:   "http://localhost:1234/v1",
					Reachable: false,
					Err:       errors.New("dial tcp 127.0.0.1:1234: connection refused token=secret-tok"),
				},
			}
		},
		ProbeLocal: func(_ context.Context, spec localprobe.EndpointSpec, _ localprobe.Options) localprobe.Server {
			out := probeResp
			out.Kind = spec.Kind
			out.Name = spec.Name
			out.BaseURL = spec.BaseURL
			return out
		},
		ProbeOllamaCapabilities: func(context.Context, string, string, localprobe.Options) ([]string, bool) {
			return capsResp, capsKnown
		},
	}, nil)

	// Discover returns non-nil models, excludes embedding-only models, and sanitizes errors.
	recDisc := httptest.NewRecorder()
	r.ServeHTTP(recDisc, httptest.NewRequest(http.MethodGet, "/api/auth/local/discover", nil))
	require.Equal(t, http.StatusOK, recDisc.Code)
	assert.NotContains(t, recDisc.Body.String(), "secret-tok")
	assert.Contains(t, recDisc.Body.String(), `"models":[]`)
	var disc dto.LocalDiscoverResponse
	require.NoError(t, json.NewDecoder(recDisc.Body).Decode(&disc))
	require.Len(t, disc.Servers, 2)
	assert.Equal(t, "http://localhost:11434/v1", disc.Servers[0].BaseURL)
	assert.Equal(t, []string{"llama3.2:latest"}, disc.Servers[0].Models)
	assert.Empty(t, disc.Servers[0].Error)
	assert.NotEmpty(t, disc.Servers[1].Error)

	postSelect := func(contentType, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/local/select", strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	assert.Equal(t, http.StatusUnsupportedMediaType, postSelect("text/plain", `{}`).Code)
	assert.Equal(t, http.StatusBadRequest, postSelect("application/json", `{"provider":"openai","base_url":"http://127.0.0.1:11434/v1","model":"x"}`).Code)
	assert.Equal(t, http.StatusBadRequest, postSelect("application/json", `{"provider":"ollama","base_url":"http://127.0.0.1:11434/v1","model":""}`).Code)
	assert.Equal(t, http.StatusBadRequest, postSelect("application/json", `{"provider":"ollama","base_url":"http://evil.example:11434/v1","model":"llama3.2"}`).Code)

	// Unreachable -> 422 local_server_unreachable.
	probeResp = localprobe.Server{Reachable: false, Err: errors.New("connection refused")}
	recUnreach := postSelect("application/json", `{"provider":"ollama","base_url":"http://127.0.0.1:11434/v1","model":"llama3.2"}`)
	require.Equal(t, http.StatusUnprocessableEntity, recUnreach.Code)
	var apiErr dto.APIError
	require.NoError(t, json.NewDecoder(recUnreach.Body).Decode(&apiErr))
	assert.Equal(t, dto.ErrCodeLocalServerUnreachable, apiErr.Code)

	// Missing model -> 422 model_not_found.
	probeResp = localprobe.Server{Reachable: true, Models: []string{"qwen2.5:latest"}}
	recNoModel := postSelect("application/json", `{"provider":"ollama","base_url":"http://127.0.0.1:11434/v1","model":"llama3.2"}`)
	require.Equal(t, http.StatusUnprocessableEntity, recNoModel.Code)
	require.NoError(t, json.NewDecoder(recNoModel.Body).Decode(&apiErr))
	assert.Equal(t, dto.ErrCodeModelNotFound, apiErr.Code)

	// Known non-completion model -> 422 validation_error.
	probeResp = localprobe.Server{
		Reachable:           true,
		Models:              []string{"nomic-embed-text:latest"},
		NonCompletionModels: []string{"nomic-embed-text:latest"},
		CapabilitiesKnown:   true,
	}
	recEmbed := postSelect("application/json", `{"provider":"ollama","base_url":"http://127.0.0.1:11434/v1","model":"nomic-embed-text"}`)
	require.Equal(t, http.StatusUnprocessableEntity, recEmbed.Code)
	require.NoError(t, json.NewDecoder(recEmbed.Body).Decode(&apiErr))
	assert.Equal(t, dto.ErrCodeValidation, apiErr.Code)

	// Older Ollama without capabilities in /api/tags falls back to ProbeOllamaCapabilities.
	probeResp = localprobe.Server{Reachable: true, Models: []string{"bge-m3:latest"}, CapabilitiesKnown: false}
	capsResp, capsKnown = []string{"embedding"}, true
	recEmbedShow := postSelect("application/json", `{"provider":"ollama","base_url":"http://127.0.0.1:11434/v1","model":"bge-m3"}`)
	require.Equal(t, http.StatusUnprocessableEntity, recEmbedShow.Code)
	require.NoError(t, json.NewDecoder(recEmbedShow.Body).Decode(&apiErr))
	assert.Equal(t, dto.ErrCodeValidation, apiErr.Code)
	capsResp, capsKnown = nil, false

	// Valid selection succeeds (Ollama unqualified matches :latest).
	probeResp = localprobe.Server{Reachable: true, Models: []string{"llama3.2:latest"}, CapabilitiesKnown: true}
	recOK := postSelect("application/json", `{"provider":"ollama","base_url":"http://127.0.0.1:11434/v1/","model":"llama3.2"}`)
	require.Equal(t, http.StatusOK, recOK.Code)
	var sel dto.SelectLocalResponse
	require.NoError(t, json.NewDecoder(recOK.Body).Decode(&sel))
	assert.Equal(t, credentials.ProviderOllama, sel.Credential.Provider)
	assert.Equal(t, credentials.KindLocal, sel.Credential.Kind)
	assert.Equal(t, "llama3.2", sel.Credential.Model)
	assert.True(t, sel.EffectiveBackend.Configured)
	assert.Equal(t, clients.CredentialSourceAuthStore, sel.EffectiveBackend.PrecedenceSource)
	assert.Equal(t, "http://127.0.0.1:11434", sel.EffectiveBackend.Endpoint)

	// FallbackCleanupError still returns 200 and surfaces a sanitized warning.
	_, _, rWarn := newTestAuthHandler(t, &cleanupErrCredStore{
		Store: baseStore,
		err:   &credentials.FallbackCleanupError{Provider: credentials.ProviderLMStudio, Err: errors.New("chmod failed /Users/bob/creds.json")},
	}, AuthDeps{
		ProbeLocal: func(_ context.Context, spec localprobe.EndpointSpec, _ localprobe.Options) localprobe.Server {
			return localprobe.Server{Kind: spec.Kind, Name: spec.Name, BaseURL: spec.BaseURL, Reachable: true, Models: []string{"qwen"}}
		},
	}, nil)
	reqWarn := httptest.NewRequest(http.MethodPost, "/api/auth/local/select", strings.NewReader(`{"provider":"lmstudio","base_url":"http://127.0.0.1:1234/v1","model":"qwen"}`))
	reqWarn.Header.Set("Content-Type", "application/json")
	recWarn := httptest.NewRecorder()
	rWarn.ServeHTTP(recWarn, reqWarn)
	require.Equal(t, http.StatusOK, recWarn.Code)
	assert.NotContains(t, recWarn.Body.String(), "/Users/bob")
	var warnSel dto.SelectLocalResponse
	require.NoError(t, json.NewDecoder(recWarn.Body).Decode(&warnSel))
	assert.NotEmpty(t, warnSel.EffectiveBackend.Warnings)
}

func TestAuthHandler_SelectLocalVerifiesOpenAICompatibleEndpoint(t *testing.T) {
	testenv.Isolate(t)

	// Stub server emulating Ollama (/api/tags + /v1/models) and LM Studio (/v1/models),
	// returning 404 for /models and /v1/models/models.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			_, _ = w.Write([]byte(`{"models":[{"name":"llama3.2:latest","capabilities":["completion"]},{"name":"only-in-tags:latest","capabilities":["completion"]}]}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen2.5"},{"id":"llama3.2:latest"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	_, _, r := newTestAuthHandler(t, nil, AuthDeps{}, nil)
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/local/select", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// Ollama root URL without /v1 hits 404 on /models and is rejected.
	recOllamaRoot := post(fmt.Sprintf(`{"provider":"ollama","base_url":%q,"model":"llama3.2"}`, srv.URL))
	require.Equal(t, http.StatusUnprocessableEntity, recOllamaRoot.Code)
	var apiErr dto.APIError
	require.NoError(t, json.NewDecoder(recOllamaRoot.Body).Decode(&apiErr))
	assert.Equal(t, dto.ErrCodeLocalServerUnreachable, apiErr.Code)

	// LM Studio URL with trailing /models hits 404 on /v1/models/models and is rejected.
	recLMModels := post(fmt.Sprintf(`{"provider":"lmstudio","base_url":%q,"model":"qwen2.5"}`, srv.URL+"/v1/models"))
	require.Equal(t, http.StatusUnprocessableEntity, recLMModels.Code)
	require.NoError(t, json.NewDecoder(recLMModels.Body).Decode(&apiErr))
	assert.Equal(t, dto.ErrCodeLocalServerUnreachable, apiErr.Code)

	// Model present in /api/tags but missing from /v1/models is rejected with 422 model_not_found.
	recMissingCompat := post(fmt.Sprintf(`{"provider":"ollama","base_url":%q,"model":"only-in-tags"}`, srv.URL+"/v1"))
	require.Equal(t, http.StatusUnprocessableEntity, recMissingCompat.Code)
	require.NoError(t, json.NewDecoder(recMissingCompat.Body).Decode(&apiErr))
	assert.Equal(t, dto.ErrCodeModelNotFound, apiErr.Code)

	// Canonical /v1 URLs pass for both Ollama and LM Studio.
	recOllamaV1 := post(fmt.Sprintf(`{"provider":"ollama","base_url":%q,"model":"llama3.2"}`, srv.URL+"/v1"))
	require.Equal(t, http.StatusOK, recOllamaV1.Code)
	recLMV1 := post(fmt.Sprintf(`{"provider":"lmstudio","base_url":%q,"model":"qwen2.5"}`, srv.URL+"/v1"))
	require.Equal(t, http.StatusOK, recLMV1.Code)
}

func TestAuthHandler_SaveAPIKey(t *testing.T) {
	testenv.Isolate(t)

	t.Run("validates JSON, rejects invalid inputs, scrubs secrets on 422/502, and saves valid key", func(t *testing.T) {
		var logMu sync.Mutex
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(lockedWriter{mu: &logMu, w: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug}))

		const secretKey = "custom-raw-secret-token-xyz-987654"
		var validateErr error
		_, svc, r := newTestAuthHandler(t, nil, AuthDeps{
			ValidateRecord: func(_ context.Context, rec credentials.Record) error {
				return validateErr
			},
		}, logger)

		post := func(body, contentType string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/api/auth/api-key", strings.NewReader(body))
			if contentType != "" {
				req.Header.Set("Content-Type", contentType)
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			return rec
		}

		// 415 missing content-type, 400 unknown field, unsupported provider, blank/control-char key/model.
		assert.Equal(t, http.StatusUnsupportedMediaType, post(`{"provider":"openai","api_key":"sk-1"}`, "").Code)
		assert.Equal(t, http.StatusBadRequest, post(`{"provider":"openai","api_key":"sk-1","extra":true}`, "application/json").Code)
		assert.Equal(t, http.StatusBadRequest, post(`{"provider":"monarch","api_key":"sk-1"}`, "application/json").Code)
		assert.Equal(t, http.StatusBadRequest, post(`{"provider":"chatgpt","api_key":"sk-1"}`, "application/json").Code)
		assert.Equal(t, http.StatusBadRequest, post(`{"provider":"ollama","api_key":"sk-1"}`, "application/json").Code)
		assert.Equal(t, http.StatusBadRequest, post(`{"provider":"openai","api_key":"   "}`, "application/json").Code)
		assert.Equal(t, http.StatusBadRequest, post(`{"provider":"openai","api_key":"sk-1\n"}`, "application/json").Code)
		assert.Equal(t, http.StatusBadRequest, post(`{"provider":"openai","api_key":"sk-1","model":"gpt-4o\n"}`, "application/json").Code)

		// 422 on upstream 401 auth rejection: scrubs echoed secret and includes fix hint, does not save.
		validateErr = &llmerr.APIError{
			Provider:   "OpenAI",
			StatusCode: http.StatusUnauthorized,
			Message:    "invalid key " + secretKey,
		}
		rec422 := post(fmt.Sprintf(`{"provider":"openai","api_key":%q}`, secretKey), "application/json")
		require.Equal(t, http.StatusUnprocessableEntity, rec422.Code)
		assert.NotContains(t, rec422.Body.String(), secretKey)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec422.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeValidation, apiErr.Code)
		assert.Contains(t, apiErr.Message, clients.OpenAIKeysURL)
		_, getErr := svc.Store().Get(t.Context(), credentials.ProviderOpenAI)
		assert.ErrorIs(t, getErr, credentials.ErrNotFound)

		// 422 on terminal 429 (insufficient_quota) — must NOT be misclassified as 502 connectivity failure.
		validateErr = &llmerr.APIError{
			Provider:   "OpenAI",
			StatusCode: http.StatusTooManyRequests,
			Type:       "insufficient_quota",
			Code:       "insufficient_quota",
			Message:    "You exceeded your current quota",
		}
		recQuota := post(fmt.Sprintf(`{"provider":"openai","api_key":%q}`, secretKey), "application/json")
		require.Equal(t, http.StatusUnprocessableEntity, recQuota.Code)
		var quotaErr dto.APIError
		require.NoError(t, json.NewDecoder(recQuota.Body).Decode(&quotaErr))
		assert.Equal(t, dto.ErrCodeValidation, quotaErr.Code)

		// 502 on upstream connectivity error and on retryable 503/429.
		for _, connErr := range []error{
			&url.Error{Op: "Get", URL: "https://api.openai.com/v1/models?token=" + secretKey, Err: errors.New("dial tcp: connection refused")},
			context.DeadlineExceeded,
			&llmerr.APIError{Provider: "OpenAI", StatusCode: http.StatusServiceUnavailable, Message: "overloaded"},
			&llmerr.APIError{Provider: "OpenAI", StatusCode: http.StatusTooManyRequests, Code: "rate_limit_exceeded", Message: "rate limited"},
		} {
			validateErr = connErr
			rec502 := post(fmt.Sprintf(`{"provider":"openai","api_key":%q}`, secretKey), "application/json")
			require.Equal(t, http.StatusBadGateway, rec502.Code)
			assert.NotContains(t, rec502.Body.String(), secretKey)
			var gwErr dto.APIError
			require.NoError(t, json.NewDecoder(rec502.Body).Decode(&gwErr))
			assert.Equal(t, dto.ErrCodeBadGateway, gwErr.Code)
		}

		// Valid save persists KindAPIKey, activates provider, and keeps secret out of body & logs.
		validateErr = nil
		recOK := post(fmt.Sprintf(`{"provider":"openai","api_key":%q,"model":"gpt-4.1-mini"}`, secretKey), "application/json")
		require.Equal(t, http.StatusOK, recOK.Code)
		assert.NotContains(t, recOK.Body.String(), secretKey)
		var saved dto.SaveAPIKeyResponse
		require.NoError(t, json.NewDecoder(recOK.Body).Decode(&saved))
		assert.Equal(t, credentials.ProviderOpenAI, saved.Credential.Provider)
		assert.Equal(t, credentials.KindAPIKey, saved.Credential.Kind)
		assert.True(t, saved.Credential.HasSecret)
		assert.Equal(t, "gpt-4.1-mini", saved.Credential.Model)
		assert.True(t, saved.EffectiveBackend.Configured)
		assert.Equal(t, clients.CredentialSourceAuthStore, saved.EffectiveBackend.PrecedenceSource)
		assert.Empty(t, saved.ShadowWarning)

		logMu.Lock()
		logged := logBuf.String()
		logMu.Unlock()
		assert.NotContains(t, logged, secretKey)
	})

	t.Run("surfaces shadow_warning for env/config overrides, handles 409 committing flow, and handles FallbackCleanupError", func(t *testing.T) {
		// Env shadowing: mutation succeeds with 200, effective_backend stays env, shadow_warning explains why.
		t.Setenv("OPENAI_API_KEY", "sk-env-shadow-1234567890")
		_, _, rEnv := newTestAuthHandler(t, nil, AuthDeps{
			ValidateRecord: func(context.Context, credentials.Record) error { return nil },
		}, nil)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/api-key", strings.NewReader(`{"provider":"anthropic","api_key":"sk-ant-saved-1234"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		rEnv.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		var envResp dto.SaveAPIKeyResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&envResp))
		assert.Equal(t, credentials.ProviderAnthropic, envResp.Credential.Provider)
		assert.Equal(t, clients.CredentialSourceEnv, envResp.EffectiveBackend.PrecedenceSource)
		assert.Contains(t, envResp.ShadowWarning, "OPENAI_API_KEY")

		// Empty saved model compared against provider default detects OPENAI_MODEL override on both save and reset.
		t.Setenv("OPENAI_API_KEY", "")
		t.Setenv("OPENAI_MODEL", "custom-override-model")
		_, _, rModelOverride := newTestAuthHandler(t, nil, AuthDeps{
			ValidateRecord: func(context.Context, credentials.Record) error { return nil },
		}, nil)
		saveNoModelReq := httptest.NewRequest(http.MethodPost, "/api/auth/api-key", strings.NewReader(`{"provider":"openai","api_key":"sk-openai-saved-1234"}`))
		saveNoModelReq.Header.Set("Content-Type", "application/json")
		saveNoModelRec := httptest.NewRecorder()
		rModelOverride.ServeHTTP(saveNoModelRec, saveNoModelReq)
		require.Equal(t, http.StatusOK, saveNoModelRec.Code)
		var saveNoModelResp dto.SaveAPIKeyResponse
		require.NoError(t, json.NewDecoder(saveNoModelRec.Body).Decode(&saveNoModelResp))
		assert.Equal(t, "custom-override-model", saveNoModelResp.EffectiveBackend.Model)
		assert.Contains(t, saveNoModelResp.ShadowWarning, "OPENAI_MODEL")

		resetModelReq := httptest.NewRequest(http.MethodPut, "/api/auth/active", strings.NewReader(`{"provider":"openai","model":""}`))
		resetModelReq.Header.Set("Content-Type", "application/json")
		resetModelRec := httptest.NewRecorder()
		rModelOverride.ServeHTTP(resetModelRec, resetModelReq)
		require.Equal(t, http.StatusOK, resetModelRec.Code)
		var resetModelResp dto.SetActiveAuthResponse
		require.NoError(t, json.NewDecoder(resetModelRec.Body).Decode(&resetModelResp))
		assert.Empty(t, resetModelResp.Credential.Model)
		assert.Equal(t, "custom-override-model", resetModelResp.EffectiveBackend.Model)
		assert.Contains(t, resetModelResp.ShadowWarning, "OPENAI_MODEL")

		// Without OPENAI_MODEL override, resetting to empty model stays warning-free.
		t.Setenv("OPENAI_MODEL", "")
		resetCleanReq := httptest.NewRequest(http.MethodPut, "/api/auth/active", strings.NewReader(`{"provider":"openai","model":""}`))
		resetCleanReq.Header.Set("Content-Type", "application/json")
		resetCleanRec := httptest.NewRecorder()
		rModelOverride.ServeHTTP(resetCleanRec, resetCleanReq)
		require.Equal(t, http.StatusOK, resetCleanRec.Code)
		var resetCleanResp dto.SetActiveAuthResponse
		require.NoError(t, json.NewDecoder(resetCleanRec.Body).Decode(&resetCleanResp))
		assert.Empty(t, resetCleanResp.ShadowWarning)

		// Config.yaml shadowing (without env var).
		t.Setenv("OPENAI_API_KEY", "")
		credPath := filepath.Join(t.TempDir(), "cfg-shadow.json")
		storeCfg := credentials.NewStore(credentials.StoreOptions{
			FilePath:        credPath,
			DisableKeychain: true,
			ForceFile:       true,
			GOOS:            "linux",
		})
		appCfg := &config.Config{FromConfigFile: true}
		appCfg.OpenAI.APIKey = "sk-yaml-shadow-1234567890"
		svcCfg := authsvc.NewService(storeCfg, nil)
		hCfg := NewAuthHandler(svcCfg, appCfg, nil, AuthDeps{
			ValidateRecord: func(context.Context, credentials.Record) error { return nil },
		})
		t.Cleanup(func() {
			hCfg.Cancel()
			_ = hCfg.Wait(context.Background())
		})
		rCfg := chi.NewRouter()
		rCfg.Post("/api/auth/api-key", hCfg.SaveAPIKey)
		reqCfg := httptest.NewRequest(http.MethodPost, "/api/auth/api-key", strings.NewReader(`{"provider":"gemini","api_key":"AIzaSyValid1234567890"}`))
		reqCfg.Header.Set("Content-Type", "application/json")
		recCfg := httptest.NewRecorder()
		rCfg.ServeHTTP(recCfg, reqCfg)
		require.Equal(t, http.StatusOK, recCfg.Code)
		var cfgResp dto.SaveAPIKeyResponse
		require.NoError(t, json.NewDecoder(recCfg.Body).Decode(&cfgResp))
		assert.Equal(t, clients.CredentialSourceConfig, cfgResp.EffectiveBackend.PrecedenceSource)
		assert.Contains(t, cfgResp.ShadowWarning, "openai.api_key")

		// Committing OAuth flow -> 409 conflict.
		baseStore := credentials.NewStore(credentials.StoreOptions{
			FilePath:        filepath.Join(t.TempDir(), "commit.json"),
			DisableKeychain: true,
			ForceFile:       true,
			GOOS:            "linux",
		})
		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseCommit := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseCommit()
		blocking := &blockingCommitStore{Store: baseStore, entered: entered, release: release}
		_, svcBlock, rBlock := newTestAuthHandler(t, blocking, AuthDeps{
			ValidateRecord: func(context.Context, credentials.Record) error { return nil },
		}, nil)
		svcBlock.RegisterProvider(&stubAuthProvider{
			name: "openrouter",
			startFn: func(context.Context, authsvc.LoginOptions) (*authsvc.PendingFlow, error) {
				return &authsvc.PendingFlow{
					AuthURL:     "https://openrouter.ai/auth",
					RedirectURI: "http://127.0.0.1:43210/cb",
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
		startReq := httptest.NewRequest(http.MethodPost, "/api/auth/openrouter/start", strings.NewReader(`{}`))
		startReq.Header.Set("Content-Type", "application/json")
		startRec := httptest.NewRecorder()
		rBlock.ServeHTTP(startRec, startReq)
		require.Equal(t, http.StatusAccepted, startRec.Code)
		<-entered

		conflictReq := httptest.NewRequest(http.MethodPost, "/api/auth/api-key", strings.NewReader(`{"provider":"openrouter","api_key":"sk-or-manual"}`))
		conflictReq.Header.Set("Content-Type", "application/json")
		conflictRec := httptest.NewRecorder()
		rBlock.ServeHTTP(conflictRec, conflictReq)
		require.Equal(t, http.StatusConflict, conflictRec.Code)
		releaseCommit()

		// FallbackCleanupError returns 200 and surfaces sanitized warning in effective_backend.warnings.
		cleanBase := credentials.NewStore(credentials.StoreOptions{
			FilePath:        filepath.Join(t.TempDir(), "cleanup.json"),
			DisableKeychain: true,
			ForceFile:       true,
			GOOS:            "linux",
		})
		_, _, rWarn := newTestAuthHandler(t, &cleanupErrCredStore{
			Store: cleanBase,
			err:   &credentials.FallbackCleanupError{Provider: credentials.ProviderOpenAI, Err: errors.New("chmod failed /Users/alice/creds.json")},
		}, AuthDeps{
			ValidateRecord: func(context.Context, credentials.Record) error { return nil },
		}, nil)
		warnReq := httptest.NewRequest(http.MethodPost, "/api/auth/api-key", strings.NewReader(`{"provider":"openai","api_key":"sk-open-clean"}`))
		warnReq.Header.Set("Content-Type", "application/json")
		warnRec := httptest.NewRecorder()
		rWarn.ServeHTTP(warnRec, warnReq)
		require.Equal(t, http.StatusOK, warnRec.Code)
		assert.NotContains(t, warnRec.Body.String(), "/Users/alice")
		var warnResp dto.SaveAPIKeyResponse
		require.NoError(t, json.NewDecoder(warnRec.Body).Decode(&warnResp))
		assert.NotEmpty(t, warnResp.EffectiveBackend.Warnings)
	})
}

func TestAuthHandler_SetActive(t *testing.T) {
	testenv.Isolate(t)

	credPath := filepath.Join(t.TempDir(), "active.json")
	store := credentials.NewStore(credentials.StoreOptions{
		FilePath:        credPath,
		DisableKeychain: true,
		ForceFile:       true,
		GOOS:            "linux",
	})
	require.NoError(t, store.SetActiveRecord(t.Context(), credentials.Record{
		Provider: credentials.ProviderOpenAI,
		Kind:     credentials.KindAPIKey,
		APIKey:   "sk-open-1",
		Model:    "gpt-4o-mini",
	}))
	require.NoError(t, store.Set(t.Context(), credentials.Record{
		Provider: credentials.ProviderAnthropic,
		Kind:     credentials.KindAPIKey,
		APIKey:   "sk-ant-1",
		Model:    "claude-sonnet-4-5",
	}))
	require.NoError(t, store.Set(t.Context(), credentials.Record{
		Provider: credentials.ProviderOllama,
		Kind:     credentials.KindLocal,
		BaseURL:  "http://127.0.0.1:11434/v1",
		Model:    "llama3.2",
	}))
	require.NoError(t, store.Set(t.Context(), credentials.Record{
		Provider:    credentials.ProviderChatGPT,
		Kind:        credentials.KindOAuthPKCE,
		AccessToken: "tok-expired",
		ExpiresAt:   time.Now().UTC().Add(-time.Minute),
	}))
	require.NoError(t, store.Set(t.Context(), credentials.Record{
		Provider: credentials.ProviderOpenRouter,
		Kind:     credentials.KindAPIKey,
	}))

	_, _, r := newTestAuthHandler(t, store, AuthDeps{}, nil)
	put := func(body, contentType string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/api/auth/active", strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 415 & 400 validation errors.
	assert.Equal(t, http.StatusUnsupportedMediaType, put(`{"provider":"anthropic"}`, "").Code)
	assert.Equal(t, http.StatusBadRequest, put(`{"provider":"anthropic","extra":1}`, "application/json").Code)
	assert.Equal(t, http.StatusBadRequest, put(`{"provider":""}`, "application/json").Code)
	assert.Equal(t, http.StatusBadRequest, put(`{"provider":"monarch"}`, "application/json").Code)
	assert.Equal(t, http.StatusBadRequest, put(`{"provider":"agy-cli"}`, "application/json").Code)
	assert.Equal(t, http.StatusBadRequest, put(`{"provider":"anthropic","model":"bad\nmodel"}`, "application/json").Code)
	assert.Equal(t, http.StatusBadRequest, put(`{"provider":"ollama","model":""}`, "application/json").Code)

	// 404 when no credential stored.
	rec404 := put(`{"provider":"gemini"}`, "application/json")
	require.Equal(t, http.StatusNotFound, rec404.Code)

	// 422 on expired OAuth and secretless non-local without mutating active_provider.
	recExp := put(`{"provider":"chatgpt"}`, "application/json")
	require.Equal(t, http.StatusUnprocessableEntity, recExp.Code)
	assert.Contains(t, recExp.Body.String(), "re-authenticate first")
	recNoSec := put(`{"provider":"openrouter"}`, "application/json")
	require.Equal(t, http.StatusUnprocessableEntity, recNoSec.Code)
	assert.Contains(t, recNoSec.Body.String(), "re-authenticate first")
	active, err := store.GetActive(t.Context())
	require.NoError(t, err)
	assert.Equal(t, credentials.ProviderOpenAI, active)

	// Switch to anthropic omitting model -> preserves stored model.
	recAnth := put(`{"provider":"anthropic"}`, "application/json")
	require.Equal(t, http.StatusOK, recAnth.Code)
	var anthResp dto.SetActiveAuthResponse
	require.NoError(t, json.NewDecoder(recAnth.Body).Decode(&anthResp))
	assert.Equal(t, credentials.ProviderAnthropic, anthResp.ActiveProvider)
	assert.Equal(t, "claude-sonnet-4-5", anthResp.Credential.Model)
	assert.Equal(t, credentials.ProviderAnthropic, anthResp.EffectiveBackend.Provider)
	assert.Equal(t, clients.CredentialSourceAuthStore, anthResp.EffectiveBackend.PrecedenceSource)
	assert.Empty(t, anthResp.ShadowWarning)

	// Reset anthropic model to empty string -> provider default.
	recReset := put(`{"provider":"anthropic","model":""}`, "application/json")
	require.Equal(t, http.StatusOK, recReset.Code)
	var resetResp dto.SetActiveAuthResponse
	require.NoError(t, json.NewDecoder(recReset.Body).Decode(&resetResp))
	assert.Empty(t, resetResp.Credential.Model)

	// Switch to local ollama with new model -> preserves BaseURL and avoids false endpoint shadow warning.
	recOllama := put(`{"provider":"ollama","model":"qwen2.5:7b"}`, "application/json")
	require.Equal(t, http.StatusOK, recOllama.Code)
	var ollamaResp dto.SetActiveAuthResponse
	require.NoError(t, json.NewDecoder(recOllama.Body).Decode(&ollamaResp))
	assert.Equal(t, credentials.ProviderOllama, ollamaResp.ActiveProvider)
	assert.Equal(t, "qwen2.5:7b", ollamaResp.Credential.Model)
	assert.Equal(t, credentials.ProviderOllama, ollamaResp.EffectiveBackend.Provider)
	assert.Empty(t, ollamaResp.ShadowWarning)

	// Env shadow warning on switch.
	t.Setenv("CATEGORIZER_PROVIDER", "openai")
	t.Setenv("OPENAI_API_KEY", "sk-env-shadow-switch")
	recShadow := put(`{"provider":"anthropic","model":"claude-haiku-4-5"}`, "application/json")
	require.Equal(t, http.StatusOK, recShadow.Code)
	var shadowResp dto.SetActiveAuthResponse
	require.NoError(t, json.NewDecoder(recShadow.Body).Decode(&shadowResp))
	assert.Equal(t, credentials.ProviderAnthropic, shadowResp.ActiveProvider)
	assert.Equal(t, clients.CredentialSourceEnv, shadowResp.EffectiveBackend.PrecedenceSource)
	assert.Contains(t, shadowResp.ShadowWarning, "CATEGORIZER_PROVIDER")

	// FallbackCleanupError surfaces sanitized warning in effective_backend.warnings.
	t.Setenv("CATEGORIZER_PROVIDER", "")
	t.Setenv("OPENAI_API_KEY", "")
	_, _, rWarn := newTestAuthHandler(t, &cleanupErrCredStore{
		Store: store,
		err:   &credentials.FallbackCleanupError{Provider: credentials.ProviderOpenAI, Err: errors.New("chmod failed /Users/bob/creds.json")},
	}, AuthDeps{}, nil)
	warnReq := httptest.NewRequest(http.MethodPut, "/api/auth/active", strings.NewReader(`{"provider":"openai"}`))
	warnReq.Header.Set("Content-Type", "application/json")
	warnRec := httptest.NewRecorder()
	rWarn.ServeHTTP(warnRec, warnReq)
	require.Equal(t, http.StatusOK, warnRec.Code)
	assert.NotContains(t, warnRec.Body.String(), "/Users/bob")
	var warnResp dto.SetActiveAuthResponse
	require.NoError(t, json.NewDecoder(warnRec.Body).Decode(&warnResp))
	assert.NotEmpty(t, warnResp.EffectiveBackend.Warnings)

	// Local endpoint shadow warning when OPENAI_BASE_URL overrides Ollama endpoint.
	t.Setenv("CATEGORIZER_PROVIDER", "ollama")
	t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:9999/v1")
	recLocalShadow := put(`{"provider":"ollama","model":"qwen2.5:7b"}`, "application/json")
	require.Equal(t, http.StatusOK, recLocalShadow.Code)
	var localShadowResp dto.SetActiveAuthResponse
	require.NoError(t, json.NewDecoder(recLocalShadow.Body).Decode(&localShadowResp))
	assert.Contains(t, localShadowResp.ShadowWarning, "endpoint")
	assert.Contains(t, localShadowResp.ShadowWarning, "OPENAI_BASE_URL")

	// ResolveErr shadow warning when CATEGORIZER_PROVIDER is invalid.
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("CATEGORIZER_PROVIDER", "does-not-exist")
	recResolveShadow := put(`{"provider":"openai"}`, "application/json")
	require.Equal(t, http.StatusOK, recResolveShadow.Code)
	var resolveShadowResp dto.SetActiveAuthResponse
	require.NoError(t, json.NewDecoder(recResolveShadow.Body).Decode(&resolveShadowResp))
	assert.Contains(t, resolveShadowResp.ShadowWarning, "Active configuration overrides saved openai")
	t.Setenv("CATEGORIZER_PROVIDER", "")

	// Refreshable ChatGPT OAuth record with past access-token ExpiresAt succeeds (F2).
	require.NoError(t, store.Set(t.Context(), credentials.Record{
		Provider:     credentials.ProviderChatGPT,
		Kind:         credentials.KindOAuthPKCE,
		AccessToken:  "tok-expired-access",
		RefreshToken: "refresh-live-token",
		ClientID:     "client-123",
		ExpiresAt:    time.Now().UTC().Add(-time.Hour),
	}))
	recRefreshable := put(`{"provider":"chatgpt","model":"gpt-5-codex"}`, "application/json")
	require.Equal(t, http.StatusOK, recRefreshable.Code)
	var refreshableResp dto.SetActiveAuthResponse
	require.NoError(t, json.NewDecoder(recRefreshable.Body).Decode(&refreshableResp))
	assert.Equal(t, credentials.ProviderChatGPT, refreshableResp.ActiveProvider)
	assert.False(t, refreshableResp.Credential.Expired)
	assert.Equal(t, "gpt-5-codex", refreshableResp.Credential.Model)

	// Committing flow -> 409 conflict.
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCommit := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseCommit()
	blocking := &blockingCommitStore{Store: store, entered: entered, release: release}
	_, svcBlock, rBlock := newTestAuthHandler(t, blocking, AuthDeps{}, nil)
	svcBlock.RegisterProvider(&stubAuthProvider{
		name: "openrouter",
		startFn: func(context.Context, authsvc.LoginOptions) (*authsvc.PendingFlow, error) {
			return &authsvc.PendingFlow{
				AuthURL:     "https://openrouter.ai/auth",
				RedirectURI: "http://127.0.0.1:43210/cb",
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
	startReq := httptest.NewRequest(http.MethodPost, "/api/auth/openrouter/start", strings.NewReader(`{}`))
	startReq.Header.Set("Content-Type", "application/json")
	startRec := httptest.NewRecorder()
	rBlock.ServeHTTP(startRec, startReq)
	require.Equal(t, http.StatusAccepted, startRec.Code)
	<-entered

	req409 := httptest.NewRequest(http.MethodPut, "/api/auth/active", strings.NewReader(`{"provider":"openrouter"}`))
	req409.Header.Set("Content-Type", "application/json")
	rec409 := httptest.NewRecorder()
	rBlock.ServeHTTP(rec409, req409)
	require.Equal(t, http.StatusConflict, rec409.Code)
	releaseCommit()
}

func TestDefaultValidateRecordAndHints(t *testing.T) {
	testenv.Isolate(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer sk-valid-default" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4.1-mini"}]}`))
	}))
	t.Cleanup(srv.Close)

	validate := defaultValidateRecord(slog.New(slog.DiscardHandler))

	require.NoError(t, validate(t.Context(), credentials.Record{
		Provider: credentials.ProviderOpenAI,
		Kind:     credentials.KindAPIKey,
		APIKey:   "sk-valid-default",
		BaseURL:  srv.URL,
	}))

	err401 := validate(t.Context(), credentials.Record{
		Provider: credentials.ProviderOpenAI,
		Kind:     credentials.KindAPIKey,
		APIKey:   "sk-wrong-default",
		BaseURL:  srv.URL,
	})
	require.Error(t, err401)
	assert.Contains(t, err401.Error(), "bad key")
	var apiErr *llmerr.APIError
	require.ErrorAs(t, err401, &apiErr)
	assert.Equal(t, http.StatusUnauthorized, apiErr.StatusCode)
	var recErr *recordValidationError
	require.ErrorAs(t, err401, &recErr)
	assert.Contains(t, recErr.fixHint, clients.OpenAIKeysURL)

	errUnsupported := validate(t.Context(), credentials.Record{
		Provider: "unsupported",
		Kind:     credentials.KindAPIKey,
		APIKey:   "sk-1",
	})
	require.Error(t, errUnsupported)

	assert.Contains(t, clients.RecordFixHint(credentials.ProviderAnthropic), clients.AnthropicKeysURL)
	assert.Contains(t, clients.RecordFixHint(credentials.ProviderGemini), clients.GeminiKeysURL)
	assert.Contains(t, clients.RecordFixHint(credentials.ProviderOpenRouter), "itemize auth login openrouter")
	assert.Empty(t, clients.RecordFixHint("unknown"))
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
