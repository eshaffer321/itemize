package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api/dto"
	authsvc "github.com/eshaffer321/itemize/internal/application/auth"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

const validToken = "test-token-0123456789abcdef"

func TestConfig_Validate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr error
	}{
		{"default loopback", DefaultConfig(), nil},
		{"empty host is loopback", Config{}, nil},
		{"loopback with token", Config{Host: "127.0.0.1", BearerToken: validToken}, nil},
		{"non-loopback without token fails closed", Config{Host: "0.0.0.0"}, ErrInsecureNonLoopbackBind},
		{"tailscale IP without token fails closed", Config{Host: "100.64.1.2"}, ErrInsecureNonLoopbackBind},
		{"whitespace-only token is unset", Config{Host: "0.0.0.0", BearerToken: " \t "}, ErrInsecureNonLoopbackBind},
		{"non-loopback with token", Config{Host: "0.0.0.0", BearerToken: validToken}, nil},
		{"non-loopback with insecure opt-in", Config{Host: "0.0.0.0", AllowInsecureRemote: true}, nil},
		{"short token", Config{BearerToken: "short-token"}, ErrInvalidConfig},
		{"token with space", Config{BearerToken: "abcdefgh ijklmnopq"}, ErrInvalidConfig},
		{"token with control char", Config{BearerToken: "abcdefgh\x01ijklmnopq"}, ErrInvalidConfig},
		{"token with non-ASCII", Config{BearerToken: "abcdefghijklmnop\u00e9"}, ErrInvalidConfig},
		{"wildcard origin", Config{AllowedOrigins: []string{"*"}}, ErrInvalidConfig},
		{"null origin", Config{AllowedOrigins: []string{"null"}}, ErrInvalidConfig},
		{"origin with path", Config{AllowedOrigins: []string{"https://example.com/path"}}, ErrInvalidConfig},
		{"explicit empty origins", Config{AllowedOrigins: []string{}}, nil},
		{"custom scheme origins", Config{AllowedOrigins: []string{"tauri://localhost", "wails://wails.localhost"}}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if tc.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.wantErr)
			if tc.cfg.BearerToken != "" {
				assert.NotContains(t, err.Error(), tc.cfg.BearerToken, "token must never appear in errors")
			}
		})
	}
	assert.Contains(t, ErrInsecureNonLoopbackBind.Error(), "ITEMIZE_API_TOKEN is not set")
}

func TestServer_Start_FailsClosedBeforeListen(t *testing.T) {
	for name, cfg := range map[string]Config{
		"non-loopback without token": {Host: "0.0.0.0", Port: 8085},
		"invalid origins":            {Host: "127.0.0.1", Port: 8085, AllowedOrigins: []string{"https://*.example.com"}},
		"short token":                {Host: "127.0.0.1", Port: 8085, BearerToken: "too-short"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := NewServer(cfg, storage.NewMockRepository(), nil, slog.New(slog.DiscardHandler))
			listenCalls := 0
			srv.listen = func(string, string) (net.Listener, error) {
				listenCalls++
				return nil, errors.New("must not listen")
			}
			err := srv.Start()
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrInsecureNonLoopbackBind) || errors.Is(err, ErrInvalidConfig), err)
			assert.Zero(t, listenCalls)
		})
	}
}

func TestServer_Start_NonLoopbackWithTokenBindsWithoutWarning(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv := NewServer(Config{Host: "0.0.0.0", Port: 8085, BearerToken: validToken}, storage.NewMockRepository(), nil, logger)
	errStop := errors.New("stop after listen")
	var gotAddr string
	srv.listen = func(_, address string) (net.Listener, error) {
		gotAddr = address
		return nil, errStop
	}
	require.ErrorIs(t, srv.Start(), errStop)
	assert.Equal(t, "0.0.0.0:8085", gotAddr)
	assert.NotContains(t, logBuf.String(), "without authentication")
	assert.NotContains(t, logBuf.String(), validToken)
}

// syncBuffer is a goroutine-safe bytes.Buffer for capturing server logs.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestServer_SSEStreamingOverRealTCP proves the transport is SSE-ready: over a
// real Server.Start() listener (configured with a short default write deadline),
// a handler behind middleware.Logging can clear its deadlines, flush a first
// frame that reaches the client before the handler returns, keep streaming
// past the default write deadline without r.Context() cancellation, and
// Logging still records status=200. httptest.ResponseRecorder cannot catch
// net/http's background-read ReadTimeout cancellation, hence real TCP.
func TestServer_SSEStreamingOverRealTCP(t *testing.T) {
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	srv := newServerWithTimeouts(
		Config{Host: "127.0.0.1", Port: 0},
		storage.NewMockRepository(),
		nil,
		logger,
		routeTimeouts{read: 150 * time.Millisecond, write: 150 * time.Millisecond, transactionsWrite: 300 * time.Millisecond},
	)

	firstReceived := make(chan struct{})
	handlerDone := make(chan error, 1)
	srv.Router().Get("/test/stream", func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.SetReadDeadline(time.Time{}); err != nil {
			handlerDone <- err
			return
		}
		if err := rc.SetWriteDeadline(time.Time{}); err != nil {
			handlerDone <- err
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 1; i <= 3; i++ {
			if _, err := fmt.Fprintf(w, "data: frame-%d\n\n", i); err != nil {
				handlerDone <- err
				return
			}
			if err := rc.Flush(); err != nil {
				handlerDone <- err
				return
			}
			if i == 1 {
				select {
				case <-firstReceived:
				case <-time.After(5 * time.Second):
					handlerDone <- errors.New("client never received first frame before handler returned")
					return
				}
			}
			time.Sleep(300 * time.Millisecond) // idle gap between frames
		}
		handlerDone <- r.Context().Err()
	})

	startErr := make(chan error, 1)
	go func() { startErr <- srv.Start() }()
	require.Eventually(t, func() bool { return srv.BoundAddr() != "" }, 5*time.Second, 10*time.Millisecond)
	t.Cleanup(func() {
		// t.Context() is already canceled when Cleanup runs; use a live context.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, srv.Shutdown(ctx))
		require.NoError(t, <-startErr)
	})

	srv.mu.Lock()
	httpSrv := srv.httpServer
	srv.mu.Unlock()
	assert.True(t, httpSrv.DisableGeneralOptionsHandler, "OPTIONS * must pass through router deadlines instead of globalOptionsHandler")
	assert.Equal(t, 10*time.Second, httpSrv.ReadHeaderTimeout)
	assert.Zero(t, httpSrv.ReadTimeout, "ReadTimeout would cancel idle SSE streams")
	assert.Zero(t, httpSrv.WriteTimeout, "WriteTimeout would cut off SSE streams")
	assert.Equal(t, 60*time.Second, httpSrv.IdleTimeout)

	resp, err := http.Get("http://" + srv.BoundAddr() + "/test/stream")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

	reader := bufio.NewReader(resp.Body)
	readFrame := func() string {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		_, err = reader.ReadString('\n') // blank separator
		require.NoError(t, err)
		return strings.TrimSpace(line)
	}
	assert.Equal(t, "data: frame-1", readFrame())
	close(firstReceived)
	assert.Equal(t, "data: frame-2", readFrame())
	assert.Equal(t, "data: frame-3", readFrame())

	require.NoError(t, <-handlerDone)
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "path=/test/stream status=200")
	}, 5*time.Second, 10*time.Millisecond)
}

// deadlineRecorder captures ResponseController deadlines set through the
// production router middleware stack.
type deadlineRecorder struct {
	*httptest.ResponseRecorder
	readDeadline  time.Time
	writeDeadline time.Time
}

func (d *deadlineRecorder) SetReadDeadline(t time.Time) error {
	d.readDeadline = t
	return nil
}

func (d *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	d.writeDeadline = t
	return nil
}

type staticRoundTripper func(*http.Request) (*http.Response, error)

func (f staticRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func newStubMonarchClient(t *testing.T) *monarch.Client {
	t.Helper()
	client, err := monarch.NewClient(&monarch.ClientOptions{
		BaseURL: "https://monarch.test",
		Cookie:  "session_id=test",
		HTTPClient: &http.Client{
			Transport: staticRoundTripper(func(*http.Request) (*http.Response, error) {
				body := `{"data":{"allTransactions":{"totalCount":0,"results":[]}}}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}),
		},
	})
	require.NoError(t, err)
	return client
}

// TestServer_RouteDeadlinesWiring exercises the production router wiring in
// NewServer to verify default (30s) write deadlines on /health, /api/orders,
// and early rejections (401/403/404), the 60s override on /api/transactions,
// and the 15s global body-read deadline before BearerAuth rejects a POST.
func TestServer_RouteDeadlinesWiring(t *testing.T) {
	cfg := DefaultConfig()
	cfg.BearerToken = validToken
	stubMonarch := newStubMonarchClient(t)
	srv := NewServer(cfg, storage.NewMockRepository(), nil, slog.New(slog.DiscardHandler), WithMonarchProvider(func() (*monarch.Client, error) { return stubMonarch, nil }))

	send := func(method, target, host, token string, body io.Reader) (*deadlineRecorder, time.Time) {
		req := httptest.NewRequest(method, target, body)
		req.Host = host
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		before := time.Now()
		srv.Router().ServeHTTP(rec, req)
		return rec, before
	}

	t.Run("/health uses default 30s write deadline and no read deadline", func(t *testing.T) {
		rec, before := send(http.MethodGet, "/health", "127.0.0.1:8080", "", nil)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, rec.readDeadline.IsZero())
		assert.WithinDuration(t, before.Add(defaultRouteWriteTimeout), rec.writeDeadline, 2*time.Second)
	})

	t.Run("/api/orders uses default 30s write deadline and no read deadline", func(t *testing.T) {
		rec, before := send(http.MethodGet, "/api/orders", "127.0.0.1:8080", validToken, nil)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, rec.readDeadline.IsZero())
		assert.WithinDuration(t, before.Add(defaultRouteWriteTimeout), rec.writeDeadline, 2*time.Second)
	})

	t.Run("/api/transactions overrides write deadline to 60s", func(t *testing.T) {
		rec, before := send(http.MethodGet, "/api/transactions", "127.0.0.1:8080", validToken, nil)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, rec.readDeadline.IsZero())
		assert.WithinDuration(t, before.Add(transactionsRouteWriteTimeout), rec.writeDeadline, 2*time.Second)
	})

	t.Run("early 403/404/401 responses carry the default 30s write bound", func(t *testing.T) {
		rec403, before403 := send(http.MethodGet, "/api/orders", "evil.example:8080", "", nil)
		assert.Equal(t, http.StatusForbidden, rec403.Code)
		assert.WithinDuration(t, before403.Add(defaultRouteWriteTimeout), rec403.writeDeadline, 2*time.Second)

		rec404, before404 := send(http.MethodGet, "/api/does-not-exist", "127.0.0.1:8080", validToken, nil)
		assert.Equal(t, http.StatusNotFound, rec404.Code)
		assert.WithinDuration(t, before404.Add(defaultRouteWriteTimeout), rec404.writeDeadline, 2*time.Second)

		rec401, before401 := send(http.MethodGet, "/api/orders", "127.0.0.1:8080", "", nil)
		assert.Equal(t, http.StatusUnauthorized, rec401.Code)
		assert.WithinDuration(t, before401.Add(defaultRouteWriteTimeout), rec401.writeDeadline, 2*time.Second)
	})

	t.Run("unauthenticated POST arms the 15s body read deadline ahead of BearerAuth", func(t *testing.T) {
		rec, before := send(http.MethodPost, "/api/orders", "127.0.0.1:8080", "", strings.NewReader(`{"a":1}`))
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.WithinDuration(t, before.Add(defaultRouteReadTimeout), rec.readDeadline, 2*time.Second)
		assert.WithinDuration(t, before.Add(defaultRouteWriteTimeout), rec.writeDeadline, 2*time.Second)
	})
}

// TestServer_UnauthenticatedSlowBodyClosedOverRealTCP proves the production
// middleware ordering in NewServer/setupMiddleware places the global body read
// deadline ahead of BearerAuth: a real-TCP client that POSTs a partial body
// without a token gets 401 and has its connection closed shortly after the read
// deadline rather than pinning the server indefinitely during body discard.
func TestServer_UnauthenticatedSlowBodyClosedOverRealTCP(t *testing.T) {
	const shortRead = 150 * time.Millisecond
	srv := newServerWithTimeouts(
		Config{Host: "127.0.0.1", Port: 0, BearerToken: validToken},
		storage.NewMockRepository(),
		nil,
		slog.New(slog.DiscardHandler),
		routeTimeouts{read: shortRead, write: 2 * time.Second, transactionsWrite: 4 * time.Second},
	)

	startErr := make(chan error, 1)
	go func() { startErr <- srv.Start() }()
	require.Eventually(t, func() bool { return srv.BoundAddr() != "" }, 5*time.Second, 10*time.Millisecond)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, srv.Shutdown(ctx))
		require.NoError(t, <-startErr)
	})

	for _, tc := range []struct {
		name       string
		requestRow string
		wantStatus string
	}{
		{"unauthenticated POST /api/orders", "POST /api/orders HTTP/1.1", "401 Unauthorized"},
		{"server-wide OPTIONS * bypasses globalOptionsHandler", "OPTIONS * HTTP/1.1", "404 Not Found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.Dial("tcp", srv.BoundAddr())
			require.NoError(t, err)
			defer func() { _ = conn.Close() }()

			rawReq := fmt.Sprintf("%s\r\nHost: %s\r\nContent-Length: 100000\r\n\r\npartial", tc.requestRow, srv.BoundAddr())
			_, err = io.WriteString(conn, rawReq)
			require.NoError(t, err)

			require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
			start := time.Now()
			respBytes, err := io.ReadAll(conn)
			require.NoError(t, err, "server kept the connection open past the body read deadline")
			assert.Contains(t, string(respBytes), tc.wantStatus)
			assert.Less(t, time.Since(start), 2*time.Second)
		})
	}
}

// TestServer_SlowOnlineDoctorOverRealTCP proves GET /api/doctor?offline=false
// extends its per-request write deadline via http.ResponseController so a slow
// online check hitting its 1s per-check timeout returns structured HTTP 200
// JSON with a per-check timeout failure rather than getting its TCP connection
// dropped at a shorter default write timeout.
func TestServer_SlowOnlineDoctorOverRealTCP(t *testing.T) {
	srv := newServerWithTimeouts(
		Config{Host: "127.0.0.1", Port: 0},
		storage.NewMockRepository(),
		nil,
		slog.New(slog.DiscardHandler),
		routeTimeouts{read: 200 * time.Millisecond, write: 200 * time.Millisecond, transactionsWrite: 400 * time.Millisecond},
		WithAppConfig(&config.Config{}),
		WithDoctorDeps(doctor.Deps{
			CheckMonarch: func(ctx context.Context, _ *config.Config, offline bool) (doctor.MonarchStatus, error) {
				if offline {
					return doctor.MonarchStatus{}, errors.New("expected online check")
				}
				<-ctx.Done()
				return doctor.MonarchStatus{}, ctx.Err()
			},
		}),
	)

	startErr := make(chan error, 1)
	go func() { startErr <- srv.Start() }()
	require.Eventually(t, func() bool { return srv.BoundAddr() != "" }, 5*time.Second, 10*time.Millisecond)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, srv.Shutdown(ctx))
		require.NoError(t, <-startErr)
	})

	httpClient := &http.Client{Timeout: 5 * time.Second}
	resp, err := httpClient.Get("http://" + srv.BoundAddr() + "/api/doctor?offline=false&providers=monarch&timeout=1s")
	require.NoError(t, err, "slow online doctor should not be dropped at the 200ms default write deadline")
	defer func() { _ = resp.Body.Close() }()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	var body dto.DoctorResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	assert.False(t, body.Offline)
	assert.Equal(t, "1s", body.Timeout)
	assert.False(t, body.Healthy)
	assert.Equal(t, 1, body.Summary.Failed)
	require.Len(t, body.Checks, 1)
	assert.Equal(t, "monarch", body.Checks[0].Key)
	assert.Equal(t, dto.DoctorCheckStatusFail, body.Checks[0].Status)
	assert.Contains(t, body.Checks[0].Detail, "timed out after 1s")
}

func TestServer_OnlineDoctorRequiresSameSiteOrAllowedOrigin(t *testing.T) {
	var onlineCalls int
	cfg := DefaultConfig()
	cfg.AllowedOrigins = []string{"http://localhost:3000"}
	srv := NewServer(
		cfg,
		storage.NewMockRepository(),
		nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithAppConfig(&config.Config{}),
		WithDoctorDeps(doctor.Deps{
			CheckMonarch: func(_ context.Context, _ *config.Config, offline bool) (doctor.MonarchStatus, error) {
				if !offline {
					onlineCalls++
				}
				return doctor.MonarchStatus{}, nil
			},
		}),
	)

	// 1. Disallowed cross-origin GET /api/doctor?offline=false is rejected with 403 before running probes.
	reqBadOrigin := httptest.NewRequest(http.MethodGet, "/api/doctor?offline=false&providers=monarch", nil)
	reqBadOrigin.Host = "127.0.0.1:8085"
	reqBadOrigin.Header.Set("Origin", "https://evil.example")
	recBadOrigin := httptest.NewRecorder()
	srv.Router().ServeHTTP(recBadOrigin, reqBadOrigin)
	assert.Equal(t, http.StatusForbidden, recBadOrigin.Code)
	assert.Equal(t, 0, onlineCalls, "disallowed origin must not execute online doctor probes")

	// 2. Cross-site Fetch Metadata without Origin (e.g. <img> / no-cors fetch) is also rejected with 403.
	reqCrossSite := httptest.NewRequest(http.MethodGet, "/api/doctor?offline=false&providers=monarch", nil)
	reqCrossSite.Host = "127.0.0.1:8085"
	reqCrossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	recCrossSite := httptest.NewRecorder()
	srv.Router().ServeHTTP(recCrossSite, reqCrossSite)
	assert.Equal(t, http.StatusForbidden, recCrossSite.Code)
	assert.Equal(t, 0, onlineCalls, "cross-site fetch metadata must not execute online doctor probes")

	// 3. Allowlisted Origin is admitted and executes online probes.
	reqAllowed := httptest.NewRequest(http.MethodGet, "/api/doctor?offline=false&providers=monarch", nil)
	reqAllowed.Host = "127.0.0.1:8085"
	reqAllowed.Header.Set("Origin", "http://localhost:3000")
	recAllowed := httptest.NewRecorder()
	srv.Router().ServeHTTP(recAllowed, reqAllowed)
	assert.Equal(t, http.StatusOK, recAllowed.Code)
	assert.Equal(t, 1, onlineCalls)

	// 4. Default offline GET /api/doctor remains readable without write admission.
	reqOffline := httptest.NewRequest(http.MethodGet, "/api/doctor?providers=monarch", nil)
	reqOffline.Host = "127.0.0.1:8085"
	reqOffline.Header.Set("Sec-Fetch-Site", "cross-site")
	recOffline := httptest.NewRecorder()
	srv.Router().ServeHTTP(recOffline, reqOffline)
	assert.Equal(t, http.StatusOK, recOffline.Code)
	assert.Equal(t, 1, onlineCalls)

	// 5. GET /api/categories also enforces Origin / Fetch Metadata admission before calling Monarch.
	reqCatBadOrigin := httptest.NewRequest(http.MethodGet, "/api/categories", nil)
	reqCatBadOrigin.Host = "127.0.0.1:8085"
	reqCatBadOrigin.Header.Set("Origin", "https://evil.example")
	recCatBadOrigin := httptest.NewRecorder()
	srv.Router().ServeHTTP(recCatBadOrigin, reqCatBadOrigin)
	assert.Equal(t, http.StatusForbidden, recCatBadOrigin.Code)

	reqCatCrossSite := httptest.NewRequest(http.MethodGet, "/api/categories", nil)
	reqCatCrossSite.Host = "127.0.0.1:8085"
	reqCatCrossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	recCatCrossSite := httptest.NewRecorder()
	srv.Router().ServeHTTP(recCatCrossSite, reqCatCrossSite)
	assert.Equal(t, http.StatusForbidden, recCatCrossSite.Code)

	// 6. GET /api/undo/plan also enforces Origin / Fetch Metadata admission before calling Monarch,
	// while offline GET /api/undo/snapshots/{orderId} remains readable without write admission.
	reqUndoBadOrigin := httptest.NewRequest(http.MethodGet, "/api/undo/plan?order_id=ORD-1", nil)
	reqUndoBadOrigin.Host = "127.0.0.1:8085"
	reqUndoBadOrigin.Header.Set("Origin", "https://evil.example")
	recUndoBadOrigin := httptest.NewRecorder()
	srv.Router().ServeHTTP(recUndoBadOrigin, reqUndoBadOrigin)
	assert.Equal(t, http.StatusForbidden, recUndoBadOrigin.Code)

	reqUndoCrossSite := httptest.NewRequest(http.MethodGet, "/api/undo/plan?order_id=ORD-1", nil)
	reqUndoCrossSite.Host = "127.0.0.1:8085"
	reqUndoCrossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	recUndoCrossSite := httptest.NewRecorder()
	srv.Router().ServeHTTP(recUndoCrossSite, reqUndoCrossSite)
	assert.Equal(t, http.StatusForbidden, recUndoCrossSite.Code)

	reqSnapCrossSite := httptest.NewRequest(http.MethodGet, "/api/undo/snapshots/ORD-1", nil)
	reqSnapCrossSite.Host = "127.0.0.1:8085"
	reqSnapCrossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	recSnapCrossSite := httptest.NewRecorder()
	srv.Router().ServeHTTP(recSnapCrossSite, reqSnapCrossSite)
	assert.Equal(t, http.StatusNotFound, recSnapCrossSite.Code, "offline snapshots should reach handler instead of 403")

	// 7. POST /api/undo and POST /api/learn reject disallowed cross-origin requests with 403.
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/api/undo", `{"order_id":"ORD-1"}`},
		{"/api/learn", `{}`},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Host = "127.0.0.1:8085"
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code, tc.path)
	}
}

func TestServer_LiveAndPrivilegedRoutesRequireSameSiteAdmission(t *testing.T) {
	testenv.Isolate(t)

	var monarchCalls, onlineDoctorCalls int
	stubClient, err := monarch.NewClient(&monarch.ClientOptions{
		BaseURL: "https://monarch.test",
		Cookie:  "session_id=test",
		HTTPClient: &http.Client{
			Transport: staticRoundTripper(func(r *http.Request) (*http.Response, error) {
				reqBytes, _ := io.ReadAll(r.Body)
				body := `{"data":{"allTransactions":{"totalCount":0,"results":[]}}}`
				if strings.Contains(string(reqBytes), "getTransaction") {
					body = `{"data":{"getTransaction":{"id":"tx-123","amount":-10,"date":"2026-12-01","plaidName":"STORE"}}}`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}),
		},
	})
	require.NoError(t, err)

	credStore := credentials.NewStore(credentials.StoreOptions{
		FilePath:        filepath.Join(t.TempDir(), "credentials.json"),
		DisableKeychain: true,
		ForceFile:       true,
		GOOS:            "linux",
	})
	authService := authsvc.NewService(credStore, slog.New(slog.DiscardHandler))
	connectService := appconnect.NewService(slog.New(slog.DiscardHandler))

	cfg := DefaultConfig()
	cfg.Port = 8085
	cfg.AllowedOrigins = []string{"http://localhost:3000"}
	srv := NewServer(
		cfg,
		storage.NewMockRepository(),
		nil,
		slog.New(slog.DiscardHandler),
		WithAppConfig(&config.Config{}),
		WithMonarchProvider(func() (*monarch.Client, error) {
			monarchCalls++
			return stubClient, nil
		}),
		WithDoctorDeps(doctor.Deps{
			CheckMonarch: func(_ context.Context, _ *config.Config, offline bool) (doctor.MonarchStatus, error) {
				if !offline {
					onlineDoctorCalls++
				}
				return doctor.MonarchStatus{}, nil
			},
		}),
		WithAuthService(authService),
		WithConnectService(connectService),
	)

	guardedRoutes := []string{
		"/api/transactions",
		"/api/transactions/tx-123",
		"/api/transactions/tx%3A123",
		"/api/categories",
		"/api/undo/plan?order_id=ORD-1",
		"/api/owners",
		"/api/doctor?offline=false&providers=monarch",
		"/api/auth/status",
		"/api/auth/local/discover",
		"/api/connect/targets",
		"/api/rules",
	}

	for _, path := range guardedRoutes {
		for _, tc := range []struct {
			name   string
			header string
			value  string
		}{
			{name: "cross-site origin", header: "Origin", value: "https://evil.example"},
			{name: "cross-site fetch metadata", header: "Sec-Fetch-Site", value: "cross-site"},
		} {
			t.Run(path+"_"+tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.Host = "127.0.0.1:8085"
				req.RemoteAddr = "127.0.0.1:54321"
				req.Header.Set(tc.header, tc.value)
				rec := httptest.NewRecorder()

				srv.Router().ServeHTTP(rec, req)

				assert.Equal(t, http.StatusForbidden, rec.Code)
				var apiErr dto.APIError
				require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
				assert.Equal(t, dto.ErrCodeForbidden, apiErr.Code)
				assert.Equal(t, "cross-origin request forbidden", apiErr.Message)
			})
		}
	}
	assert.Zero(t, monarchCalls, "cross-site requests must not resolve Monarch client")
	assert.Zero(t, onlineDoctorCalls, "cross-site requests must not execute online doctor checks")

	// Allowlisted and same-origin requests remain admitted on /api/transactions routes.
	for _, tc := range []struct {
		path   string
		origin string
	}{
		{"/api/transactions", "http://localhost:3000"},
		{"/api/transactions/tx-123", "http://localhost:3000"},
		{"/api/transactions", "http://127.0.0.1:8085"},
		{"/api/transactions/tx-123", "http://127.0.0.1:8085"},
	} {
		t.Run("admitted_"+tc.path+"_"+tc.origin, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Host = "127.0.0.1:8085"
			req.Header.Set("Origin", tc.origin)
			rec := httptest.NewRecorder()

			srv.Router().ServeHTTP(rec, req)

			assert.Equal(t, http.StatusOK, rec.Code)
		})
	}
	assert.Equal(t, 4, monarchCalls)

	// Offline/local reads and non-matching /api/transactionsfoo prefix are not blocked by the cross-site guard.
	for _, tc := range []struct {
		path       string
		wantStatus int
	}{
		{"/api/doctor?providers=monarch", http.StatusOK},
		{"/api/undo/snapshots/ORD-1", http.StatusNotFound},
		{"/api/orders", http.StatusOK},
		{"/api/transactionsfoo", http.StatusNotFound},
	} {
		t.Run("unguarded_"+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Host = "127.0.0.1:8085"
			req.Header.Set("Sec-Fetch-Site", "cross-site")
			rec := httptest.NewRecorder()

			srv.Router().ServeHTTP(rec, req)

			assert.Equal(t, tc.wantStatus, rec.Code)
		})
	}
}
