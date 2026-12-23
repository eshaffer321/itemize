package api_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/api"
	"github.com/eshaffer321/itemize/internal/api/dto"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

type apiStubConnector struct {
	desc         appconnect.TargetDescriptor
	statusFn     func(context.Context) (appconnect.TargetStatus, error)
	connectFn    func(context.Context, appconnect.Request, func(string, string), appconnect.CommitFunc) (*appconnect.ConnectionSummary, error)
	disconnectFn func(context.Context, string) (*appconnect.DisconnectSummary, error)
}

func (s *apiStubConnector) Descriptor() appconnect.TargetDescriptor { return s.desc }
func (s *apiStubConnector) NormalizeAccount(req appconnect.Request) (string, error) {
	return req.Account, nil
}
func (s *apiStubConnector) Status(ctx context.Context) (appconnect.TargetStatus, error) {
	if s.statusFn != nil {
		return s.statusFn(ctx)
	}
	return appconnect.TargetStatus{}, nil
}
func (s *apiStubConnector) Connect(ctx context.Context, req appconnect.Request, emit func(string, string), commit appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
	if s.connectFn != nil {
		return s.connectFn(ctx, req, emit, commit)
	}
	return &appconnect.ConnectionSummary{Target: s.desc.Name, StorageBackend: "keyring"}, nil
}
func (s *apiStubConnector) Disconnect(ctx context.Context, account string) (*appconnect.DisconnectSummary, error) {
	if s.disconnectFn != nil {
		return s.disconnectFn(ctx, account)
	}
	return &appconnect.DisconnectSummary{Target: s.desc.Name, Account: account}, nil
}

func TestConnectSecurity_LoopbackOriginRefererAndBearer(t *testing.T) {
	testenv.Isolate(t)

	svc := appconnect.NewService(slog.New(slog.DiscardHandler))
	svc.Register(&apiStubConnector{
		desc: appconnect.TargetDescriptor{Name: "monarch", DisplayName: "Monarch Money", SupportsPaste: true},
	})

	t.Run("non-loopback bind rejects /api/connect/* even with valid bearer token", func(t *testing.T) {
		cfg := api.DefaultConfig()
		cfg.Host = "100.64.0.10"
		cfg.BearerToken = "super-secret-api-token-123456"
		srv := api.NewServer(cfg, storage.NewMockRepository(), nil, nil, slog.New(slog.DiscardHandler), api.WithConnectService(svc), api.WithConnectDeps(api.ConnectDeps{FlowTimeout: time.Minute}))

		for _, tc := range []struct {
			method string
			path   string
			token  string
			want   int
		}{
			{http.MethodGet, "/api/connect/targets", "", http.StatusUnauthorized},
			{http.MethodGet, "/api/connect/targets", cfg.BearerToken, http.StatusForbidden},
			{http.MethodPost, "/api/connect/monarch/start", cfg.BearerToken, http.StatusForbidden},
			{http.MethodGet, "/api/connect/flows/monarch-1", cfg.BearerToken, http.StatusForbidden},
			{http.MethodDelete, "/api/connect/flows/monarch-1", cfg.BearerToken, http.StatusForbidden},
			{http.MethodDelete, "/api/connect/monarch", cfg.BearerToken, http.StatusForbidden},
		} {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
			req.Host = "127.0.0.1:8080"
			req.RemoteAddr = "127.0.0.1:54321"
			if tc.method == http.MethodPost {
				req.Header.Set("Content-Type", "application/json")
			}
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			assert.Equal(t, tc.want, rec.Code, "%s %s", tc.method, tc.path)
		}
	})

	t.Run("loopback bind enforces peer IP, Host, Origin, Sec-Fetch-Site, and Referer", func(t *testing.T) {
		cfg := api.DefaultConfig()
		srv := api.NewServer(cfg, storage.NewMockRepository(), nil, nil, slog.New(slog.DiscardHandler), api.WithConnectService(svc), api.WithConnectDeps(api.ConnectDeps{FlowTimeout: time.Minute}))

		send := func(method, path, remoteAddr, host string, headers map[string]string, body string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.RemoteAddr = remoteAddr
			req.Host = host
			for k, v := range headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			return rec
		}

		// Non-loopback client peer rejected.
		assert.Equal(t, http.StatusForbidden, send(http.MethodGet, "/api/connect/targets", "198.51.100.5:4321", "127.0.0.1:8080", nil, "").Code)
		// DNS-rebinding Host header rejected.
		assert.Equal(t, http.StatusForbidden, send(http.MethodGet, "/api/connect/targets", "127.0.0.1:4321", "evil.example:8080", nil, "").Code)
		// Cross-origin GET rejected.
		assert.Equal(t, http.StatusForbidden, send(http.MethodGet, "/api/connect/targets", "127.0.0.1:4321", "127.0.0.1:8080", map[string]string{"Origin": "https://evil.example"}, "").Code)
		// Cross-site Fetch Metadata GET rejected.
		assert.Equal(t, http.StatusForbidden, send(http.MethodGet, "/api/connect/targets", "127.0.0.1:4321", "127.0.0.1:8080", map[string]string{"Sec-Fetch-Site": "cross-site"}, "").Code)
		// Cross-origin Referer on unsafe methods without Origin rejected.
		assert.Equal(t, http.StatusForbidden, send(http.MethodPost, "/api/connect/monarch/start", "127.0.0.1:4321", "127.0.0.1:8080", map[string]string{"Content-Type": "application/json", "Referer": "https://evil.example/page"}, `{}`).Code)
		assert.Equal(t, http.StatusForbidden, send(http.MethodDelete, "/api/connect/monarch", "127.0.0.1:4321", "127.0.0.1:8080", map[string]string{"Referer": "https://evil.example/page"}, "").Code)

		// Allowed dev UI origin succeeds across OPTIONS, GET, POST, DELETE.
		allowed := map[string]string{"Origin": "http://localhost:5173"}
		assert.Equal(t, http.StatusNoContent, send(http.MethodOptions, "/api/connect/targets", "127.0.0.1:4321", "127.0.0.1:8080", allowed, "").Code)
		assert.Equal(t, http.StatusOK, send(http.MethodGet, "/api/connect/targets", "127.0.0.1:4321", "127.0.0.1:8080", allowed, "").Code)

		startRec := send(http.MethodPost, "/api/connect/monarch/start", "127.0.0.1:4321", "127.0.0.1:8080", map[string]string{
			"Origin":       "http://localhost:5173",
			"Content-Type": "application/json",
		}, `{}`)
		require.Equal(t, http.StatusAccepted, startRec.Code)
		var started dto.ConnectFlowResponse
		require.NoError(t, json.NewDecoder(startRec.Body).Decode(&started))

		// Static /flows/{flowId} route takes precedence over /{target}.
		getRec := send(http.MethodGet, "/api/connect/flows/"+started.FlowID, "127.0.0.1:4321", "127.0.0.1:8080", allowed, "")
		assert.Equal(t, http.StatusOK, getRec.Code)

		delFlowRec := send(http.MethodDelete, "/api/connect/flows/"+started.FlowID, "127.0.0.1:4321", "127.0.0.1:8080", allowed, "")
		assert.True(t, delFlowRec.Code == http.StatusOK || delFlowRec.Code == http.StatusConflict)

		delTargetRec := send(http.MethodDelete, "/api/connect/monarch", "127.0.0.1:4321", "127.0.0.1:8080", allowed, "")
		assert.Equal(t, http.StatusOK, delTargetRec.Code)
	})
}

func TestConnectIntegration_MonarchConnectActivatesTransactionsWithoutRestart(t *testing.T) {
	testenv.Isolate(t)

	monarchStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		bodyBytes, _ := io.ReadAll(r.Body)
		if strings.Contains(string(bodyBytes), "allTransactions") {
			_, _ = io.WriteString(w, `{"data":{"allTransactions":{"totalCount":1,"results":[{"id":"txn-1","date":"2026-12-20","amount":-12.34,"pending":false,"createdAt":"2026-12-20T10:00:00Z","updatedAt":"2026-12-20T10:00:00Z"}]}}}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":{"categories":[{"id":"c1","name":"Groceries","isDisabled":false}]}}`)
	}))
	t.Cleanup(monarchStub.Close)

	monarchClient, err := monarch.NewClient(&monarch.ClientOptions{
		BaseURL: monarchStub.URL,
		Cookie:  "session_id=test",
	})
	require.NoError(t, err)

	var connected atomic.Bool
	svc := appconnect.NewService(slog.New(slog.DiscardHandler))
	svc.Register(&apiStubConnector{
		desc: appconnect.TargetDescriptor{Name: "monarch", DisplayName: "Monarch Money", SupportsPaste: true},
		statusFn: func(context.Context) (appconnect.TargetStatus, error) {
			return appconnect.TargetStatus{Connected: connected.Load(), Source: "keyring"}, nil
		},
		connectFn: func(_ context.Context, req appconnect.Request, _ func(string, string), commit appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
			require.NotEmpty(t, req.PasteInput)
			if err := commit(func(context.Context) error {
				connected.Store(true)
				return nil
			}); err != nil {
				return nil, err
			}
			return &appconnect.ConnectionSummary{
				Target:          "monarch",
				StorageBackend:  "keyring",
				StorageLocation: "/Users/secret/.itemize/credentials.json",
			}, nil
		},
	})

	cfg := api.DefaultConfig()
	srv := api.NewServer(
		cfg,
		storage.NewMockRepository(),
		nil,
		nil,
		slog.New(slog.DiscardHandler),
		api.WithConnectService(svc),
		api.WithMonarchProvider(func() (*monarch.Client, error) {
			if !connected.Load() {
				return nil, clients.ErrMonarchNotConfigured
			}
			return monarchClient, nil
		}),
	)

	send := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Host = "127.0.0.1:8080"
		req.RemoteAddr = "127.0.0.1:4321"
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		return rec
	}

	// Before connecting Monarch: /api/transactions and /api/categories return 503.
	assert.Equal(t, http.StatusServiceUnavailable, send(http.MethodGet, "/api/transactions", "").Code)
	assert.Equal(t, http.StatusServiceUnavailable, send(http.MethodGet, "/api/categories", "").Code)

	// Connect Monarch via paste.
	startRec := send(http.MethodPost, "/api/connect/monarch/start", `{"paste":"session_id=abc"}`)
	require.Equal(t, http.StatusAccepted, startRec.Code)
	var started dto.ConnectFlowResponse
	require.NoError(t, json.NewDecoder(startRec.Body).Decode(&started))

	// Poll flow status until completed.
	require.Eventually(t, func() bool {
		rec := send(http.MethodGet, "/api/connect/flows/"+started.FlowID, "")
		if rec.Code != http.StatusOK {
			return false
		}
		var snap dto.ConnectFlowResponse
		if err := json.NewDecoder(rec.Body).Decode(&snap); err != nil {
			return false
		}
		return snap.State == appconnect.StateCompleted
	}, 2*time.Second, 10*time.Millisecond)

	// Immediately available without server restart.
	txnRec := send(http.MethodGet, "/api/transactions", "")
	require.Equal(t, http.StatusOK, txnRec.Code)
	var txns dto.TransactionListResponse
	require.NoError(t, json.NewDecoder(txnRec.Body).Decode(&txns))
	require.Len(t, txns.Transactions, 1)
	assert.Equal(t, "txn-1", txns.Transactions[0].ID)

	catRec := send(http.MethodGet, "/api/categories", "")
	require.Equal(t, http.StatusOK, catRec.Code)
}

func TestConnectShutdown_CancelsActiveFlowAndRejectsNewStarts(t *testing.T) {
	testenv.Isolate(t)

	startedCh := make(chan struct{})
	exitedCh := make(chan struct{})
	svc := appconnect.NewService(slog.New(slog.DiscardHandler))
	svc.Register(&apiStubConnector{
		desc: appconnect.TargetDescriptor{Name: "monarch", DisplayName: "Monarch Money"},
		connectFn: func(ctx context.Context, _ appconnect.Request, _ func(string, string), _ appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
			close(startedCh)
			defer close(exitedCh)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})

	// Pick an ephemeral port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	cfg := api.DefaultConfig()
	cfg.Port = port
	srv := api.NewServer(cfg, storage.NewMockRepository(), nil, nil, slog.New(slog.DiscardHandler), api.WithConnectService(svc), api.WithConnectDeps(api.ConnectDeps{FlowTimeout: time.Minute}))

	startErrCh := make(chan error, 1)
	go func() { startErrCh <- srv.Start() }()
	require.Eventually(t, func() bool { return srv.BoundAddr() != "" }, 2*time.Second, 10*time.Millisecond)

	resp, err := http.Post("http://"+srv.BoundAddr()+"/api/connect/monarch/start", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	<-startedCh

	shutdownCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.NoError(t, srv.Shutdown(shutdownCtx))
	require.NoError(t, <-startErrCh)

	select {
	case <-exitedCh:
	default:
		t.Fatal("expected active connect flow to exit before Shutdown returned")
	}

	// Router rejects any late POST /start after shutdown.
	req := httptest.NewRequest(http.MethodPost, "/api/connect/monarch/start", strings.NewReader(`{}`))
	req.Host = "127.0.0.1:8080"
	req.RemoteAddr = "127.0.0.1:4321"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}
