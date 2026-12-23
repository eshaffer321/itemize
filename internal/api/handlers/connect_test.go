package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api/dto"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
)

type stubConnector struct {
	desc         appconnect.TargetDescriptor
	normalizeFn  func(req appconnect.Request) (string, error)
	statusFn     func(ctx context.Context) (appconnect.TargetStatus, error)
	connectFn    func(ctx context.Context, req appconnect.Request, emit func(state, msg string), commit appconnect.CommitFunc) (*appconnect.ConnectionSummary, error)
	disconnectFn func(ctx context.Context, account string) (*appconnect.DisconnectSummary, error)
}

func (s *stubConnector) Descriptor() appconnect.TargetDescriptor { return s.desc }

func (s *stubConnector) NormalizeAccount(req appconnect.Request) (string, error) {
	if s.normalizeFn != nil {
		return s.normalizeFn(req)
	}
	return req.Account, nil
}

func (s *stubConnector) Status(ctx context.Context) (appconnect.TargetStatus, error) {
	if s.statusFn != nil {
		return s.statusFn(ctx)
	}
	return appconnect.TargetStatus{}, nil
}

func (s *stubConnector) Connect(ctx context.Context, req appconnect.Request, emit func(state, msg string), commit appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
	if s.connectFn != nil {
		return s.connectFn(ctx, req, emit, commit)
	}
	return &appconnect.ConnectionSummary{
		Target:         s.desc.Name,
		Account:        req.Account,
		StorageBackend: "file",
	}, nil
}

func (s *stubConnector) Disconnect(ctx context.Context, account string) (*appconnect.DisconnectSummary, error) {
	if s.disconnectFn != nil {
		return s.disconnectFn(ctx, account)
	}
	return &appconnect.DisconnectSummary{Target: s.desc.Name, Account: account}, nil
}

func withChiParams(req *http.Request, kv ...string) *http.Request {
	rctx := chi.NewRouteContext()
	for i := 0; i+1 < len(kv); i += 2 {
		rctx.URLParams.Add(kv[i], kv[i+1])
	}
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

func jsonPostRequest(target, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestConnectHandler_Targets(t *testing.T) {
	svc := appconnect.NewService(slog.New(slog.DiscardHandler))
	expires := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	svc.Register(&stubConnector{
		desc: appconnect.TargetDescriptor{Name: "monarch", DisplayName: "Monarch Money", SupportsPaste: true},
		statusFn: func(context.Context) (appconnect.TargetStatus, error) {
			return appconnect.TargetStatus{Connected: true, Source: "keyring", ExpiresAt: expires}, nil
		},
	})
	svc.Register(&stubConnector{
		desc: appconnect.TargetDescriptor{Name: "amazon", DisplayName: "Amazon", SupportsAccounts: true},
		statusFn: func(context.Context) (appconnect.TargetStatus, error) {
			return appconnect.TargetStatus{Connected: true, Accounts: []string{"default", "wife"}, Source: "file"}, nil
		},
	})

	h := NewConnectHandler(svc, slog.New(slog.DiscardHandler), ConnectDeps{})
	rec := httptest.NewRecorder()
	h.Targets(rec, httptest.NewRequest(http.MethodGet, "/api/connect/targets", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	var resp dto.ConnectTargetsResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.Len(t, resp.Targets, 2)
	assert.Equal(t, "amazon", resp.Targets[0].Name)
	require.NotNil(t, resp.Targets[0].Status)
	assert.Equal(t, []string{"default", "wife"}, resp.Targets[0].Status.Accounts)
	assert.Equal(t, "monarch", resp.Targets[1].Name)
	require.NotNil(t, resp.Targets[1].Status)
	assert.True(t, resp.Targets[1].Status.Connected)
	assert.Equal(t, expires, resp.Targets[1].Status.ExpiresAt)
}

func TestConnectHandler_StartRejectsCLIOnlyFieldsAndInvalidBodies(t *testing.T) {
	svc := appconnect.NewService(slog.New(slog.DiscardHandler))
	svc.Register(&stubConnector{
		desc: appconnect.TargetDescriptor{Name: "amazon", DisplayName: "Amazon", SupportsAccounts: true},
	})
	h := NewConnectHandler(svc, slog.New(slog.DiscardHandler), ConnectDeps{})

	t.Run("rejects non-JSON content type with 415", func(t *testing.T) {
		req := withChiParams(httptest.NewRequest(http.MethodPost, "/api/connect/amazon/start", strings.NewReader(`{}`)), "target", "amazon")
		rec := httptest.NewRecorder()
		h.Start(rec, req)
		assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
	})

	t.Run("rejects oversized body with 413", func(t *testing.T) {
		huge := `{"paste":"` + strings.Repeat("a", maxJSONRequestBytes+10) + `"}`
		req := withChiParams(jsonPostRequest("/api/connect/amazon/start", huge), "target", "amazon")
		rec := httptest.NewRecorder()
		h.Start(rec, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	})

	for _, field := range []struct {
		name string
		body string
	}{
		{"browser_path", `{"browser_path":"/usr/bin/chrome"}`},
		{"profile_dir", `{"profile_dir":"/tmp/profile"}`},
		{"cookie_file", `{"cookie_file":"/tmp/cookies.json"}`},
		{"headless", `{"headless":true}`},
		{"skip_validation", `{"skip_validation":true}`},
	} {
		t.Run("rejects CLI-only field "+field.name, func(t *testing.T) {
			req := withChiParams(jsonPostRequest("/api/connect/amazon/start", field.body), "target", "amazon")
			rec := httptest.NewRecorder()
			h.Start(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}

	t.Run("rejects blank or whitespace paste with 400", func(t *testing.T) {
		for _, body := range []string{`{"paste":""}`, `{"paste":"   "}`} {
			req := withChiParams(jsonPostRequest("/api/connect/amazon/start", body), "target", "amazon")
			rec := httptest.NewRecorder()
			h.Start(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, body)
		}
	})

	t.Run("allows empty JSON body", func(t *testing.T) {
		req := withChiParams(jsonPostRequest("/api/connect/amazon/start", ""), "target", "amazon")
		rec := httptest.NewRecorder()
		h.Start(rec, req)
		require.Equal(t, http.StatusAccepted, rec.Code)
		var resp dto.ConnectFlowResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, appconnect.StateStarting, resp.State)
		assert.Equal(t, "amazon", resp.Target)
	})
}

func TestConnectHandler_StartErrorMapping(t *testing.T) {
	t.Run("maps validation and capacity sentinels", func(t *testing.T) {
		svc := appconnect.NewService(slog.New(slog.DiscardHandler))
		svc.Register(&stubConnector{
			desc: appconnect.TargetDescriptor{Name: "monarch", DisplayName: "Monarch", SupportsPaste: false},
			normalizeFn: func(req appconnect.Request) (string, error) {
				if req.Account == "req" {
					return "", appconnect.ErrAccountRequired
				}
				if req.Account == "bad" {
					return "", appconnect.ErrInvalidAccountName
				}
				if req.Account != "" {
					return "", appconnect.ErrAccountUnsupported
				}
				return "", nil
			},
		})
		h := NewConnectHandler(svc, slog.New(slog.DiscardHandler), ConnectDeps{})

		cases := []struct {
			name   string
			target string
			body   string
			want   int
		}{
			{"unknown target", "nope", `{}`, http.StatusBadRequest},
			{"paste unsupported", "monarch", `{"paste":"cookie=1"}`, http.StatusBadRequest},
			{"account unsupported", "monarch", `{"account":"wife"}`, http.StatusBadRequest},
			{"account required", "monarch", `{"account":"req"}`, http.StatusBadRequest},
			{"invalid account", "monarch", `{"account":"bad"}`, http.StatusBadRequest},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := withChiParams(jsonPostRequest("/api/connect/"+tc.target+"/start", tc.body), "target", tc.target)
				rec := httptest.NewRecorder()
				h.Start(rec, req)
				assert.Equal(t, tc.want, rec.Code)
			})
		}
	})

	t.Run("returns 409 when target flow is committing", func(t *testing.T) {
		svc := appconnect.NewService(slog.New(slog.DiscardHandler))
		inCommit := make(chan struct{})
		releaseCommit := make(chan struct{})
		svc.Register(&stubConnector{
			desc: appconnect.TargetDescriptor{Name: "monarch", DisplayName: "Monarch"},
			connectFn: func(_ context.Context, _ appconnect.Request, _ func(state, msg string), commit appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
				err := commit(func(context.Context) error {
					close(inCommit)
					<-releaseCommit
					return nil
				})
				return &appconnect.ConnectionSummary{Target: "monarch", StorageBackend: "keyring"}, err
			},
		})
		h := NewConnectHandler(svc, slog.New(slog.DiscardHandler), ConnectDeps{})

		req1 := withChiParams(jsonPostRequest("/api/connect/monarch/start", `{}`), "target", "monarch")
		rec1 := httptest.NewRecorder()
		h.Start(rec1, req1)
		require.Equal(t, http.StatusAccepted, rec1.Code)
		var first dto.ConnectFlowResponse
		require.NoError(t, json.NewDecoder(rec1.Body).Decode(&first))

		<-inCommit

		req2 := withChiParams(jsonPostRequest("/api/connect/monarch/start", `{}`), "target", "monarch")
		rec2 := httptest.NewRecorder()
		h.Start(rec2, req2)
		assert.Equal(t, http.StatusConflict, rec2.Code)

		// CancelFlow while committing also returns 409.
		cancelReq := withChiParams(httptest.NewRequest(http.MethodDelete, "/api/connect/flows/"+first.FlowID, nil), "flowId", first.FlowID)
		cancelRec := httptest.NewRecorder()
		h.CancelFlow(cancelRec, cancelReq)
		assert.Equal(t, http.StatusConflict, cancelRec.Code)

		// Disconnect while committing also returns 409.
		discReq := withChiParams(httptest.NewRequest(http.MethodDelete, "/api/connect/monarch", nil), "target", "monarch")
		discRec := httptest.NewRecorder()
		h.Disconnect(discRec, discReq)
		assert.Equal(t, http.StatusConflict, discRec.Code)

		close(releaseCommit)
		_, err := svc.Wait(t.Context(), first.FlowID)
		require.NoError(t, err)
	})

	t.Run("returns 429 when max concurrent flows reached", func(t *testing.T) {
		svc := appconnect.NewService(slog.New(slog.DiscardHandler))
		release := make(chan struct{})
		for i := range 5 {
			name := fmt.Sprintf("t%d", i)
			svc.Register(&stubConnector{
				desc: appconnect.TargetDescriptor{Name: name, DisplayName: name},
				connectFn: func(ctx context.Context, _ appconnect.Request, _ func(state, msg string), _ appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-release:
						return &appconnect.ConnectionSummary{Target: name, StorageBackend: "file"}, nil
					}
				},
			})
		}
		h := NewConnectHandler(svc, slog.New(slog.DiscardHandler), ConnectDeps{})
		t.Cleanup(func() {
			close(release)
			h.Cancel()
			_ = h.Wait(t.Context())
		})

		for i := range 4 {
			name := fmt.Sprintf("t%d", i)
			req := withChiParams(jsonPostRequest("/api/connect/"+name+"/start", `{}`), "target", name)
			rec := httptest.NewRecorder()
			h.Start(rec, req)
			require.Equal(t, http.StatusAccepted, rec.Code)
		}

		req := withChiParams(jsonPostRequest("/api/connect/t4/start", `{}`), "target", "t4")
		rec := httptest.NewRecorder()
		h.Start(rec, req)
		assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	})
}

func TestConnectHandler_FlowStatusSanitizesPathsAndSecrets(t *testing.T) {
	home := filepath.Clean(t.TempDir())
	t.Setenv("HOME", home)

	emitted := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	svc := appconnect.NewService(slog.New(slog.DiscardHandler))
	svc.Register(&stubConnector{
		desc: appconnect.TargetDescriptor{Name: "amazon", DisplayName: "Amazon", SupportsAccounts: true},
		connectFn: func(_ context.Context, _ appconnect.Request, emit func(state, msg string), _ appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
			emit(appconnect.StateWaitingForLogin, "open https://example.test/auth?token=super-secret-value")
			close(emitted)
			<-release
			return &appconnect.ConnectionSummary{
				Target:          "amazon",
				Account:         "wife",
				StorageBackend:  "file",
				StorageLocation: filepath.Join(home, ".amazon-go", "cookies.json"),
				ShadowWarning:   "overridden by " + filepath.Join(home, ".itemize", "config.yaml"),
				Details: map[string]any{
					"cookies":          18,
					"title":            "Your Orders https://example.test/a?session=xyz",
					"profile_dir":      filepath.Join(home, ".itemize", "amazon"),
					"cookie_file":      filepath.Join(home, "cookies.json"),
					"storage_location": filepath.Join(home, "secret"),
					"path":             "/tmp/secret",
				},
			}, nil
		},
	})
	h := NewConnectHandler(svc, slog.New(slog.DiscardHandler), ConnectDeps{})

	startReq := withChiParams(jsonPostRequest("/api/connect/amazon/start", `{"account":"wife"}`), "target", "amazon")
	startRec := httptest.NewRecorder()
	h.Start(startRec, startReq)
	require.Equal(t, http.StatusAccepted, startRec.Code)
	var started dto.ConnectFlowResponse
	require.NoError(t, json.NewDecoder(startRec.Body).Decode(&started))

	// Check waiting-state Message sanitization before completion overwrites Message.
	<-emitted
	waitingRec := httptest.NewRecorder()
	h.FlowStatus(waitingRec, withChiParams(httptest.NewRequest(http.MethodGet, "/api/connect/flows/"+started.FlowID, nil), "flowId", started.FlowID))
	require.Equal(t, http.StatusOK, waitingRec.Code)
	var waiting dto.ConnectFlowResponse
	require.NoError(t, json.NewDecoder(waitingRec.Body).Decode(&waiting))
	assert.Equal(t, appconnect.StateWaitingForLogin, waiting.State)
	assert.Contains(t, waiting.Message, "open https://example.test/auth")
	assert.NotContains(t, waiting.Message, "super-secret-value")

	releaseOnce.Do(func() { close(release) })
	_, err := svc.Wait(t.Context(), started.FlowID)
	require.NoError(t, err)

	statusReq := withChiParams(httptest.NewRequest(http.MethodGet, "/api/connect/flows/"+started.FlowID, nil), "flowId", started.FlowID)
	statusRec := httptest.NewRecorder()
	h.FlowStatus(statusRec, statusReq)
	require.Equal(t, http.StatusOK, statusRec.Code)

	rawBody := statusRec.Body.String()
	assert.NotContains(t, rawBody, "storage_location")
	assert.NotContains(t, rawBody, "profile_dir")
	assert.NotContains(t, rawBody, "cookie_file")
	assert.NotContains(t, rawBody, "super-secret-value")
	assert.NotContains(t, rawBody, "session=xyz")
	assert.NotContains(t, rawBody, home)

	var resp dto.ConnectFlowResponse
	require.NoError(t, json.Unmarshal([]byte(rawBody), &resp))
	require.NotNil(t, resp.Connection)
	assert.Equal(t, "file", resp.Connection.StorageBackend)
	assert.Equal(t, float64(18), resp.Connection.Details["cookies"])
	_, hasPath := resp.Connection.Details["path"]
	assert.False(t, hasPath)
}

func TestConnectHandler_FlowStatusAndCancelErrors(t *testing.T) {
	svc := appconnect.NewService(slog.New(slog.DiscardHandler))
	release := make(chan struct{})
	svc.Register(&stubConnector{
		desc: appconnect.TargetDescriptor{Name: "monarch", DisplayName: "Monarch"},
		connectFn: func(ctx context.Context, _ appconnect.Request, _ func(state, msg string), _ appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
				return &appconnect.ConnectionSummary{Target: "monarch", StorageBackend: "keyring"}, nil
			}
		},
	})
	h := NewConnectHandler(svc, slog.New(slog.DiscardHandler), ConnectDeps{})

	// Blank flowId -> 400.
	blankRec := httptest.NewRecorder()
	h.FlowStatus(blankRec, withChiParams(httptest.NewRequest(http.MethodGet, "/api/connect/flows/", nil), "flowId", " "))
	assert.Equal(t, http.StatusBadRequest, blankRec.Code)

	cancelBlankRec := httptest.NewRecorder()
	h.CancelFlow(cancelBlankRec, withChiParams(httptest.NewRequest(http.MethodDelete, "/api/connect/flows/", nil), "flowId", ""))
	assert.Equal(t, http.StatusBadRequest, cancelBlankRec.Code)

	// Missing flowId -> 404.
	missingRec := httptest.NewRecorder()
	h.FlowStatus(missingRec, withChiParams(httptest.NewRequest(http.MethodGet, "/api/connect/flows/nope", nil), "flowId", "nope"))
	assert.Equal(t, http.StatusNotFound, missingRec.Code)

	cancelMissingRec := httptest.NewRecorder()
	h.CancelFlow(cancelMissingRec, withChiParams(httptest.NewRequest(http.MethodDelete, "/api/connect/flows/nope", nil), "flowId", "nope"))
	assert.Equal(t, http.StatusNotFound, cancelMissingRec.Code)

	// Active flow -> cancel returns 200 and state=canceled.
	startRec := httptest.NewRecorder()
	h.Start(startRec, withChiParams(jsonPostRequest("/api/connect/monarch/start", `{}`), "target", "monarch"))
	require.Equal(t, http.StatusAccepted, startRec.Code)
	var started dto.ConnectFlowResponse
	require.NoError(t, json.NewDecoder(startRec.Body).Decode(&started))

	cancelRec := httptest.NewRecorder()
	h.CancelFlow(cancelRec, withChiParams(httptest.NewRequest(http.MethodDelete, "/api/connect/flows/"+started.FlowID, nil), "flowId", started.FlowID))
	require.Equal(t, http.StatusOK, cancelRec.Code)
	var canceled dto.CancelConnectFlowResponse
	require.NoError(t, json.NewDecoder(cancelRec.Body).Decode(&canceled))
	assert.Equal(t, appconnect.StateCanceled, canceled.State)

	// Wait confirms flow settled cleanly; canceling again returns 409.
	_, _ = svc.Wait(t.Context(), started.FlowID)
	cancelAgainRec := httptest.NewRecorder()
	h.CancelFlow(cancelAgainRec, withChiParams(httptest.NewRequest(http.MethodDelete, "/api/connect/flows/"+started.FlowID, nil), "flowId", started.FlowID))
	assert.Equal(t, http.StatusConflict, cancelAgainRec.Code)
	close(release)
}

func TestConnectHandler_Disconnect(t *testing.T) {
	svc := appconnect.NewService(slog.New(slog.DiscardHandler))
	var calledAccount string
	svc.Register(&stubConnector{
		desc: appconnect.TargetDescriptor{Name: "amazon", DisplayName: "Amazon", SupportsAccounts: true},
		disconnectFn: func(_ context.Context, account string) (*appconnect.DisconnectSummary, error) {
			calledAccount = account
			if account == "locked" {
				return nil, &procguard.LockedError{LockPath: "/tmp/connect-amazon.lock", Holder: procguard.Holder{Operation: "sync"}}
			}
			if account == "missing" {
				return nil, appconnect.ErrNotConnected
			}
			if account == "boom" {
				return nil, errors.New("disk error")
			}
			return &appconnect.DisconnectSummary{
				Target:          "amazon",
				Account:         account,
				StorageLocation: "/Users/secret/.amazon-go/cookies.json",
			}, nil
		},
	})
	h := NewConnectHandler(svc, slog.New(slog.DiscardHandler), ConnectDeps{})

	t.Run("rejects malformed or repeated account query param", func(t *testing.T) {
		rec1 := httptest.NewRecorder()
		h.Disconnect(rec1, withChiParams(httptest.NewRequest(http.MethodDelete, "/api/connect/amazon?account=%ZZ", nil), "target", "amazon"))
		assert.Equal(t, http.StatusBadRequest, rec1.Code)

		rec2 := httptest.NewRecorder()
		h.Disconnect(rec2, withChiParams(httptest.NewRequest(http.MethodDelete, "/api/connect/amazon?account=a&account=b", nil), "target", "amazon"))
		assert.Equal(t, http.StatusBadRequest, rec2.Code)
	})

	t.Run("maps locked to 409, not connected to 404, and unexpected error to 500", func(t *testing.T) {
		rec409 := httptest.NewRecorder()
		h.Disconnect(rec409, withChiParams(httptest.NewRequest(http.MethodDelete, "/api/connect/amazon?account=locked", nil), "target", "amazon"))
		assert.Equal(t, http.StatusConflict, rec409.Code)

		rec404 := httptest.NewRecorder()
		h.Disconnect(rec404, withChiParams(httptest.NewRequest(http.MethodDelete, "/api/connect/amazon?account=missing", nil), "target", "amazon"))
		assert.Equal(t, http.StatusNotFound, rec404.Code)

		rec500 := httptest.NewRecorder()
		h.Disconnect(rec500, withChiParams(httptest.NewRequest(http.MethodDelete, "/api/connect/amazon?account=boom", nil), "target", "amazon"))
		assert.Equal(t, http.StatusInternalServerError, rec500.Code)
	})

	t.Run("omits storage_location on 200 success", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.Disconnect(rec, withChiParams(httptest.NewRequest(http.MethodDelete, "/api/connect/amazon?account=wife", nil), "target", "amazon"))
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "wife", calledAccount)
		assert.NotContains(t, rec.Body.String(), "storage_location")
		assert.NotContains(t, rec.Body.String(), "/Users/secret")
		var resp dto.DisconnectConnectResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, "amazon", resp.Target)
		assert.Equal(t, "wife", resp.Account)
		assert.Equal(t, "Disconnected amazon (wife)", resp.Message)
	})
}

func TestConnectHandler_CancelAndWait(t *testing.T) {
	svc := appconnect.NewService(slog.New(slog.DiscardHandler))
	startedCh := make(chan struct{})
	var exited atomic.Bool
	svc.Register(&stubConnector{
		desc: appconnect.TargetDescriptor{Name: "monarch", DisplayName: "Monarch"},
		connectFn: func(ctx context.Context, _ appconnect.Request, _ func(state, msg string), _ appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
			close(startedCh)
			<-ctx.Done()
			exited.Store(true)
			return nil, ctx.Err()
		},
	})

	var logBuf bytes.Buffer
	h := NewConnectHandler(svc, slog.New(slog.NewTextHandler(&logBuf, nil)), ConnectDeps{})

	rec := httptest.NewRecorder()
	h.Start(rec, withChiParams(jsonPostRequest("/api/connect/monarch/start", `{}`), "target", "monarch"))
	require.Equal(t, http.StatusAccepted, rec.Code)
	<-startedCh

	h.Cancel()
	h.Cancel() // idempotent
	require.NoError(t, h.Wait(t.Context()))
	assert.True(t, exited.Load())

	// After Cancel, Start rejects new flows with 503.
	afterRec := httptest.NewRecorder()
	h.Start(afterRec, withChiParams(jsonPostRequest("/api/connect/monarch/start", `{}`), "target", "monarch"))
	assert.Equal(t, http.StatusServiceUnavailable, afterRec.Code)
}

func TestConnectHandler_StartMapsStillStoppingTo409(t *testing.T) {
	svc := appconnect.NewService(slog.New(slog.DiscardHandler))
	// Use a connector whose cancellation ignores ctx until released so replaceWait expires.
	// Note: Start's replacement wait is 3s inside connect.Service.
	release := make(chan struct{})
	started := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
	})
	svc.Register(&stubConnector{
		desc: appconnect.TargetDescriptor{Name: "monarch", DisplayName: "Monarch"},
		connectFn: func(context.Context, appconnect.Request, func(string, string), appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
			close(started)
			<-release
			return nil, context.Canceled
		},
	})
	h := NewConnectHandler(svc, slog.New(slog.DiscardHandler), ConnectDeps{})

	rec1 := httptest.NewRecorder()
	h.Start(rec1, withChiParams(jsonPostRequest("/api/connect/monarch/start", `{}`), "target", "monarch"))
	require.Equal(t, http.StatusAccepted, rec1.Code)
	<-started

	rec2 := httptest.NewRecorder()
	h.Start(rec2, withChiParams(jsonPostRequest("/api/connect/monarch/start", `{}`), "target", "monarch"))
	assert.Equal(t, http.StatusConflict, rec2.Code)

	releaseOnce.Do(func() { close(release) })
	h.Cancel()
	require.NoError(t, h.Wait(t.Context()))
}
