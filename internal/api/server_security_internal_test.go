package api

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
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
			srv := NewServer(cfg, storage.NewMockRepository(), nil, nil, slog.New(slog.DiscardHandler))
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
	srv := NewServer(Config{Host: "0.0.0.0", Port: 8085, BearerToken: validToken}, storage.NewMockRepository(), nil, nil, logger)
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
// real Server.Start() listener, a handler behind middleware.Logging can clear
// its deadlines, flush a first frame that reaches the client before the handler
// returns, keep streaming after an idle gap without r.Context() cancellation,
// and Logging still records status=200. httptest.ResponseRecorder cannot catch
// net/http's background-read ReadTimeout cancellation, hence real TCP.
func TestServer_SSEStreamingOverRealTCP(t *testing.T) {
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	srv := NewServer(Config{Host: "127.0.0.1", Port: 0}, storage.NewMockRepository(), nil, nil, logger)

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
