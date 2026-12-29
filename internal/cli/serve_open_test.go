package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients/oauth"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/infrastructure/telemetry"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

func TestParseServeAndUIFlags_OpenDefault(t *testing.T) {
	serveFlags, err := ParseServeFlags(nil, io.Discard)
	require.NoError(t, err)
	assert.False(t, serveFlags.Open)

	serveOpen, err := ParseServeFlags([]string{"-open", "-port", "8085"}, io.Discard)
	require.NoError(t, err)
	assert.True(t, serveOpen.Open)
	assert.Equal(t, 8085, serveOpen.Port)
	assert.True(t, serveOpen.PortSet)

	uiFlags, err := ParseUIFlags(nil, io.Discard)
	require.NoError(t, err)
	assert.True(t, uiFlags.Open)

	uiNoOpen, err := ParseUIFlags([]string{"-open=false", "-port", "9090"}, io.Discard)
	require.NoError(t, err)
	assert.False(t, uiNoOpen.Open)
	assert.Equal(t, 9090, uiNoOpen.Port)

	_, err = ParseUIFlags([]string{"-h"}, io.Discard)
	require.ErrorIs(t, err, flag.ErrHelp)
}

func TestRouter_UICommandDispatch(t *testing.T) {
	testenv.Isolate(t)

	var (
		gotFlags   *ServeFlags
		gotCommand string
	)
	router := NewRouter(RouterDeps{
		LoadConfig:    func() *config.Config { return &config.Config{} },
		InitTelemetry: func() func() { return func() {} },
		CaptureCommand: func(cmd string, _ telemetry.CommandMeta) {
			gotCommand = cmd
		},
		RunServe: func(_ *config.Config, flags *ServeFlags) error {
			gotFlags = flags
			return nil
		},
	})

	var stdout, stderr bytes.Buffer
	code := router.Run(context.Background(), []string{"ui", "-port", "8123"}, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, ExitCodeOK, code)
	assert.Equal(t, "ui", gotCommand)
	require.NotNil(t, gotFlags)
	assert.True(t, gotFlags.Open)
	assert.Equal(t, 8123, gotFlags.Port)

	code = router.Run(context.Background(), []string{"ui", "-open=false"}, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, ExitCodeOK, code)
	assert.False(t, gotFlags.Open)

	code = router.Run(context.Background(), []string{"ui", "-h"}, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, ExitCodeOK, code)

	code = router.Run(context.Background(), []string{"ui", "-not-a-flag"}, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, ExitCodeUsage, code)
}

type syncedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRunServe_OpenBrowserBehavior(t *testing.T) {
	testenv.Isolate(t)

	newTestDeps := func(out io.Writer, interactive bool, openFn func(context.Context, string) error) serveDeps {
		return serveDeps{
			openStorage:   func(string) (storage.Repository, error) { return storage.NewMockRepository(), nil },
			openBrowser:   openFn,
			isInteractive: func() bool { return interactive },
			out:           out,
		}
	}

	t.Run("opens actual bound loopback URL after listening on ephemeral port 0", func(t *testing.T) {
		type probeResult struct {
			url    string
			status int
			err    error
		}
		openedCh := make(chan probeResult, 1)
		out := &syncedBuffer{}
		deps := newTestDeps(out, true, func(_ context.Context, targetURL string) error {
			// Verify the HTTP listener is already accepting connections when OpenBrowser runs.
			resp, err := http.Get(targetURL + "/health")
			status := 0
			if err == nil {
				status = resp.StatusCode
				_ = resp.Body.Close()
			}
			openedCh <- probeResult{url: targetURL, status: status, err: err}
			return nil
		})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- runServe(ctx, &config.Config{}, &ServeFlags{Host: "127.0.0.1", Port: 0, Open: true}, deps)
		}()

		select {
		case got := <-openedCh:
			require.NoError(t, got.err, "listener must already accept HTTP requests when OpenBrowser fires")
			assert.Equal(t, http.StatusOK, got.status)
			assert.True(t, strings.HasPrefix(got.url, "http://127.0.0.1:"))
			assert.NotEqual(t, "http://127.0.0.1:0", got.url)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OpenBrowser to be called")
		}

		cancel()
		require.NoError(t, <-errCh)
		assert.Contains(t, out.String(), "Web UI available at http://127.0.0.1:")
	})

	t.Run("host localhost with explicit port opens http://localhost matching CORS same-origin", func(t *testing.T) {
		probeLn, err := net.Listen("tcp", "localhost:0")
		require.NoError(t, err)
		_, portStr, err := net.SplitHostPort(probeLn.Addr().String())
		require.NoError(t, err)
		var freePort int
		_, err = fmt.Sscanf(portStr, "%d", &freePort)
		require.NoError(t, err)
		require.NoError(t, probeLn.Close())

		type corsProbe struct {
			url       string
			putStatus int
			err       error
		}
		openedCh := make(chan corsProbe, 1)
		out := &syncedBuffer{}
		deps := newTestDeps(out, true, func(_ context.Context, targetURL string) error {
			req, reqErr := http.NewRequest(http.MethodPut, targetURL+"/api/cache", strings.NewReader(`{"item_name":"Coffee","category_id":"cat_1","category_name":"Groceries"}`))
			if reqErr != nil {
				openedCh <- corsProbe{url: targetURL, err: reqErr}
				return nil
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", targetURL)
			resp, doErr := http.DefaultClient.Do(req)
			status := 0
			if doErr == nil {
				status = resp.StatusCode
				_ = resp.Body.Close()
			}
			openedCh <- corsProbe{url: targetURL, putStatus: status, err: doErr}
			return nil
		})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- runServe(ctx, &config.Config{}, &ServeFlags{Host: "localhost", Port: freePort, Open: true}, deps)
		}()

		select {
		case got := <-openedCh:
			require.NoError(t, got.err)
			assert.Equal(t, fmt.Sprintf("http://localhost:%d", freePort), got.url)
			assert.Equal(t, http.StatusOK, got.putStatus, "mutations from auto-opened localhost origin must pass CORS same-origin check")
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OpenBrowser on localhost")
		}

		cancel()
		require.NoError(t, <-errCh)
	})

	t.Run("browser launch errors and ErrBrowserLaunchUnconfirmed are non-fatal", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			openErr error
			wantMsg string
		}{
			{"launch error prints manual URL hint", errors.New("no browser installed"), "Could not open browser automatically"},
			{"unconfirmed grace timeout stays silent", oauth.ErrBrowserLaunchUnconfirmed, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				called := make(chan struct{}, 1)
				out := &syncedBuffer{}
				deps := newTestDeps(out, true, func(_ context.Context, _ string) error {
					called <- struct{}{}
					return tc.openErr
				})
				ctx, cancel := context.WithCancel(context.Background())
				errCh := make(chan error, 1)
				go func() {
					errCh <- runServe(ctx, &config.Config{}, &ServeFlags{Host: "127.0.0.1", Port: 0, Open: true}, deps)
				}()

				select {
				case <-called:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for OpenBrowser")
				}
				// Give non-fatal goroutine a moment to finish writing output before cancelling.
				if tc.wantMsg != "" {
					require.Eventually(t, func() bool {
						return strings.Contains(out.String(), tc.wantMsg)
					}, 2*time.Second, 10*time.Millisecond)
				}
				cancel()
				require.NoError(t, <-errCh)
			})
		}
	})

	t.Run("skips browser launch in non-interactive environment", func(t *testing.T) {
		called := false
		out := &syncedBuffer{}
		deps := newTestDeps(out, false, func(_ context.Context, _ string) error {
			called = true
			return nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- runServe(ctx, &config.Config{}, &ServeFlags{Host: "127.0.0.1", Port: 0, Open: true}, deps)
		}()

		require.Eventually(t, func() bool {
			return strings.Contains(out.String(), "Skipping automatic browser launch in non-interactive environment")
		}, 5*time.Second, 10*time.Millisecond)
		cancel()
		require.NoError(t, <-errCh)
		assert.False(t, called)
	})

	t.Run("skips browser launch on non-loopback bind", func(t *testing.T) {
		called := false
		out := &syncedBuffer{}
		deps := newTestDeps(out, true, func(_ context.Context, _ string) error {
			called = true
			return nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- runServe(ctx, &config.Config{}, &ServeFlags{
				Host:                "0.0.0.0",
				Port:                0,
				Open:                true,
				AllowInsecureRemote: true,
			}, deps)
		}()

		require.Eventually(t, func() bool {
			return strings.Contains(out.String(), "Skipping automatic browser launch for non-loopback bind")
		}, 5*time.Second, 10*time.Millisecond)
		cancel()
		require.NoError(t, <-errCh)
		assert.False(t, called)
	})
}

func TestPrintUsage_IncludesUIAndOpenFlag(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, PrintUsage(&buf))
	out := buf.String()
	assert.Contains(t, out, "  ui          ")
	assert.Contains(t, out, "-open")
}
