package api

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

func TestDefaultConfig_UsesLoopbackHost(t *testing.T) {
	cfg := DefaultConfig()
	assert.Equal(t, "127.0.0.1", cfg.Host)
	assert.Equal(t, 8080, cfg.Port)
	assert.Equal(t, "127.0.0.1:8080", cfg.ListenAddr())
}

func TestConfig_ListenAddr(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want string
	}{
		{
			name: "empty host defaults to loopback",
			cfg:  Config{Host: "", Port: 8080},
			want: "127.0.0.1:8080",
		},
		{
			name: "whitespace host defaults to loopback",
			cfg:  Config{Host: "   ", Port: 8080},
			want: "127.0.0.1:8080",
		},
		{
			name: "explicit IPv4 loopback",
			cfg:  Config{Host: "127.0.0.1", Port: 8080},
			want: "127.0.0.1:8080",
		},
		{
			name: "custom non-loopback IPv4",
			cfg:  Config{Host: "0.0.0.0", Port: 8085},
			want: "0.0.0.0:8085",
		},
		{
			name: "IPv6 loopback",
			cfg:  Config{Host: "::1", Port: 8080},
			want: "[::1]:8080",
		},
		{
			name: "bracketed IPv6 loopback",
			cfg:  Config{Host: "[::1]", Port: 8080},
			want: "[::1]:8080",
		},
		{
			name: "IPv6 all interfaces",
			cfg:  Config{Host: "::", Port: 8085},
			want: "[::]:8085",
		},
		{
			name: "hostname localhost",
			cfg:  Config{Host: "localhost", Port: 9000},
			want: "localhost:9000",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.cfg.ListenAddr())
		})
	}
}

func TestIsLoopbackHost(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		{host: "", want: true},
		{host: "127.0.0.1", want: true},
		{host: "127.0.0.2", want: true},
		{host: "::1", want: true},
		{host: "[::1]", want: true},
		{host: "::ffff:127.0.0.1", want: true},
		{host: "localhost", want: true},
		{host: "LOCALHOST", want: true},
		{host: "0.0.0.0", want: false},
		{host: "::", want: false},
		{host: "192.168.1.10", want: false},
		{host: "10.0.0.1", want: false},
		{host: "example.local", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.host, func(t *testing.T) {
			assert.Equal(t, tc.want, IsLoopbackHost(tc.host))
		})
	}
}

func TestServer_Start_BindAddressAndNonLoopbackWarning(t *testing.T) {
	errStop := errors.New("stop after listen")

	t.Run("empty host binds 127.0.0.1 without warning", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		srv := NewServer(Config{Port: 8080}, storage.NewMockRepository(), nil, nil, logger)

		var gotNetwork, gotAddr string
		srv.listen = func(network, address string) (net.Listener, error) {
			gotNetwork, gotAddr = network, address
			return nil, errStop
		}

		err := srv.Start()
		require.ErrorIs(t, err, errStop)
		assert.Equal(t, "tcp", gotNetwork)
		assert.Equal(t, "127.0.0.1:8080", gotAddr)
		assert.NotContains(t, logBuf.String(), "level=WARN")
	})

	t.Run("IPv6 loopback binds [::1]:8080 without warning", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		srv := NewServer(Config{Host: "::1", Port: 8080}, storage.NewMockRepository(), nil, nil, logger)

		var gotNetwork, gotAddr string
		srv.listen = func(network, address string) (net.Listener, error) {
			gotNetwork, gotAddr = network, address
			return nil, errStop
		}

		err := srv.Start()
		require.ErrorIs(t, err, errStop)
		assert.Equal(t, "tcp", gotNetwork)
		assert.Equal(t, "[::1]:8080", gotAddr)
		assert.NotContains(t, logBuf.String(), "level=WARN")
	})

	t.Run("non-loopback 0.0.0.0 with -allow-insecure-remote logs warning about unauthenticated binding", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		srv := NewServer(Config{Host: "0.0.0.0", Port: 8085, AllowInsecureRemote: true}, storage.NewMockRepository(), nil, nil, logger)

		var gotNetwork, gotAddr string
		srv.listen = func(network, address string) (net.Listener, error) {
			gotNetwork, gotAddr = network, address
			return nil, errStop
		}

		err := srv.Start()
		require.ErrorIs(t, err, errStop)
		assert.Equal(t, "tcp", gotNetwork)
		assert.Equal(t, "0.0.0.0:8085", gotAddr)
		logs := logBuf.String()
		assert.Contains(t, logs, "level=WARN")
		assert.Contains(t, strings.ToLower(logs), "non-loopback")
		assert.Contains(t, strings.ToLower(logs), "without authentication")
		assert.Contains(t, logs, "0.0.0.0:8085")
	})
}

func TestServer_StartAndShutdown_DefaultLoopback(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelError}))
	srv := NewServer(Config{Port: 0}, storage.NewMockRepository(), nil, nil, logger)

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start()
	}()

	require.Eventually(t, func() bool {
		return srv.BoundAddr() != ""
	}, 2*time.Second, 10*time.Millisecond)

	addr := srv.BoundAddr()
	host, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1", host)
	assert.NotEqual(t, "0", port)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.NoError(t, srv.Shutdown(ctx))
	require.NoError(t, <-errCh)
}

func TestServer_ShutdownBeforeStart(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelError}))
	srv := NewServer(Config{Port: 0}, storage.NewMockRepository(), nil, nil, logger)

	listenCalled := false
	srv.listen = func(network, address string) (net.Listener, error) {
		listenCalled = true
		return net.Listen(network, address)
	}

	require.NoError(t, srv.Shutdown(context.Background()))

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start()
	}()

	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Server.Start hung after Shutdown was already called")
	}
	assert.False(t, listenCalled, "Start should return early without binding when already closed")
}

func TestServer_ShutdownDuringListen(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelError}))
	srv := NewServer(Config{Port: 0}, storage.NewMockRepository(), nil, nil, logger)

	listenEntered := make(chan struct{})
	releaseListen := make(chan struct{})
	realLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = realLn.Close() })

	srv.listen = func(_, _ string) (net.Listener, error) {
		close(listenEntered)
		<-releaseListen
		return realLn, nil
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start()
	}()

	<-listenEntered
	require.NoError(t, srv.Shutdown(context.Background()))
	close(releaseListen)

	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Server.Start hung when Shutdown ran during listen")
	}

	assert.Empty(t, srv.BoundAddr(), "BoundAddr should remain empty when Shutdown ran before listener registration")
	_, acceptErr := realLn.Accept()
	require.ErrorIs(t, acceptErr, net.ErrClosed, "listener should be closed by second closed guard")
}
