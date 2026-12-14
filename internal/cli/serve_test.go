package cli

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/service"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

type blockingFetchProvider struct {
	started chan struct{}
}

func (p *blockingFetchProvider) Name() string        { return "walmart" }
func (p *blockingFetchProvider) DisplayName() string { return "Walmart" }
func (p *blockingFetchProvider) GetOrderDetails(_ context.Context, _ string) (providers.Order, error) {
	return nil, nil
}
func (p *blockingFetchProvider) SupportsDeliveryTips() bool { return false }
func (p *blockingFetchProvider) SupportsRefunds() bool      { return false }
func (p *blockingFetchProvider) SupportsBulkFetch() bool    { return true }
func (p *blockingFetchProvider) GetRateLimit() time.Duration {
	return 0
}
func (p *blockingFetchProvider) HealthCheck(_ context.Context) error { return nil }

func (p *blockingFetchProvider) FetchOrders(ctx context.Context, _ providers.FetchOptions) (providers.FetchResult, error) {
	select {
	case p.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return providers.FetchResult{}, ctx.Err()
}

func reserveEphemeralPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

// startTestRunServe launches runServe on an ephemeral localhost port, waits for
// /api/sync to respond 200 OK, and registers a t.Cleanup hook that cancels ctx
// and waits for the background runServe goroutine to finish so its deferred
// logging.CloseLogFile() cannot race with subsequent tests if a test fails early.
func startTestRunServe(t *testing.T, cfg *config.Config, deps serveDeps, httpClient *http.Client) (string, context.CancelFunc, <-chan error) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("runServe goroutine did not exit during test cleanup")
		}
	})

	for attempt := range 5 {
		port := reserveEphemeralPort(t)
		flags := &ServeFlags{Host: "127.0.0.1", Port: port}
		errCh := make(chan error, 1)
		wg.Add(1)
		go func(f *ServeFlags, ch chan<- error) {
			defer wg.Done()
			ch <- runServe(ctx, cfg, f, deps)
		}(flags, errCh)

		baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
		ready := false
		exited := false
		var earlyErr error
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case earlyErr = <-errCh:
				exited = true
			default:
			}
			if exited {
				break
			}
			resp, reqErr := httpClient.Get(baseURL + "/api/sync")
			if reqErr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					ready = true
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		if ready {
			return baseURL, cancel, errCh
		}
		if errors.Is(earlyErr, syscall.EADDRINUSE) && attempt < 4 {
			continue
		}
		require.NoError(t, earlyErr)
		if exited {
			t.Fatal("runServe exited unexpectedly without error before becoming ready")
		}
		t.Fatal("timed out waiting for runServe HTTP server to become ready")
	}

	t.Fatal("exhausted runServe startup retries")
	return "", cancel, nil
}

func TestRunServe_StorageOpenError(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))

	cfg := &config.Config{
		Storage: config.StorageConfig{
			DatabasePath: filepath.Join(blocker, "monarch_sync.db"),
		},
	}
	err := RunServe(cfg, &ServeFlags{Host: "127.0.0.1", Port: 0})
	require.Error(t, err)
}

func TestRunServe_GracefulShutdownDrainsActiveSyncAndClosesStore(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "monarch_sync.db")
	fetchingStarted := make(chan struct{}, 1)

	monarchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"categories":[{"id":"cat-1","name":"Groceries","isDisabled":false,"group":{"id":"grp-1","name":"Food","type":"expense"}}]}}`))
	}))
	t.Cleanup(monarchSrv.Close)

	monarchClient, err := monarch.NewClient(&monarch.ClientOptions{
		BaseURL: monarchSrv.URL,
		Cookie:  "sessionid=test",
	})
	require.NoError(t, err)

	cfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
	}
	deps := serveDeps{
		openStorage: func(path string) (storage.Repository, error) {
			return storage.NewStorage(path)
		},
		initClients: func(_ *config.Config, _ clients.ClientOptions) (*clients.Clients, error) {
			return &clients.Clients{Monarch: monarchClient}, nil
		},
		providerFactory: func(_ func(*config.Config, bool) *slog.Logger) map[string]service.ProviderFactory {
			return map[string]service.ProviderFactory{
				"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
					return &blockingFetchProvider{started: fetchingStarted}, nil
				},
			}
		},
		shutdownTimeout: 0, // exercises fallback to defaultServeShutdownTimeout
	}

	httpClient := &http.Client{Timeout: time.Second}
	baseURL, cancel, errCh := startTestRunServe(t, cfg, deps, httpClient)

	// Start a live sync job that blocks inside FetchOrders until ctx is cancelled.
	resp, err := httpClient.Post(
		baseURL+"/api/sync",
		"application/json",
		bytes.NewBufferString(`{"provider":"walmart","dry_run":false}`),
	)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusAccepted, resp.StatusCode)

	select {
	case <-fetchingStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for FetchOrders to start")
	}

	// Confirm the cross-process lock is held while the sync job is active.
	_, lockErr := procguard.TryAcquire(dbPath, "sync")
	require.ErrorIs(t, lockErr, procguard.ErrLocked)

	// Trigger graceful shutdown.
	cancel()

	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("runServe did not finish shutting down in time")
	}

	// procguard lock must be released before runServe returns.
	g, err := procguard.TryAcquire(dbPath, "sync")
	require.NoError(t, err)
	g.Release()

	// SQLite sync_runs row must have been updated by completeFailedRun before store.Close().
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	var status string
	var completedAt sql.NullTime
	err = db.QueryRow(`SELECT status, completed_at FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&status, &completedAt)
	require.NoError(t, err)
	assert.Equal(t, "completed_with_errors", status)
	assert.True(t, completedAt.Valid, "sync_runs.completed_at should be recorded before store.Close()")
}

type trackingCloseRepo struct {
	storage.Repository
	closed *bool
}

func (r *trackingCloseRepo) Close() error {
	*r.closed = true
	return r.Repository.Close()
}

func TestRunServe_BindErrorStopsBackgroundCleanup(t *testing.T) {
	occupiedLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = occupiedLn.Close() }()
	port := occupiedLn.Addr().(*net.TCPAddr).Port

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "monarch_sync.db")
	logPath := filepath.Join(tmpDir, "serve.log")
	storeClosed := false

	cfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
		Observability: config.ObservabilityConfig{
			Logging: config.LoggingConfig{FilePath: logPath},
		},
	}
	flags := &ServeFlags{Host: "127.0.0.1", Port: port}
	deps := serveDeps{
		openStorage: func(path string) (storage.Repository, error) {
			repo, openErr := storage.NewStorage(path)
			if openErr != nil {
				return nil, openErr
			}
			return &trackingCloseRepo{Repository: repo, closed: &storeClosed}, nil
		},
		initClients: func(_ *config.Config, _ clients.ClientOptions) (*clients.Clients, error) {
			return &clients.Clients{}, nil
		},
		providerFactory: func(_ func(*config.Config, bool) *slog.Logger) map[string]service.ProviderFactory {
			return map[string]service.ProviderFactory{}
		},
		shutdownTimeout: 2 * time.Second,
	}

	err = runServe(context.Background(), cfg, flags, deps)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "server error")
	assert.True(t, storeClosed, "storage must be closed before runServe returns")

	logBytes, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr)
	assert.Contains(t, string(logBytes), "background job cleanup stopped", "StopBackgroundCleanup must run and complete on bind failure")
}

func TestRunServe_ShutdownTimeoutReturnsDeadlineExceeded(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "monarch_sync.db")
	factoryEntered := make(chan struct{}, 1)
	releaseFactory := make(chan struct{})
	t.Cleanup(func() { close(releaseFactory) })

	cfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
	}
	deps := serveDeps{
		openStorage: func(path string) (storage.Repository, error) {
			return storage.NewStorage(path)
		},
		initClients: func(_ *config.Config, _ clients.ClientOptions) (*clients.Clients, error) {
			return &clients.Clients{}, nil
		},
		providerFactory: func(_ func(*config.Config, bool) *slog.Logger) map[string]service.ProviderFactory {
			return map[string]service.ProviderFactory{
				"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
					select {
					case factoryEntered <- struct{}{}:
					default:
					}
					<-releaseFactory
					return nil, errors.New("released")
				},
			}
		},
		shutdownTimeout: 30 * time.Millisecond,
	}

	httpClient := &http.Client{Timeout: time.Second}
	baseURL, cancel, errCh := startTestRunServe(t, cfg, deps, httpClient)

	resp, err := httpClient.Post(
		baseURL+"/api/sync",
		"application/json",
		bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`),
	)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusAccepted, resp.StatusCode)

	select {
	case <-factoryEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for provider factory to start")
	}
	cancel()

	select {
	case err := <-errCh:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("runServe did not time out as expected")
	}
}

func TestServeAndTargetProviderAccountWiring(t *testing.T) {
	t.Run("newServeProviderFactory passes amazon and target accounts verbatim", func(t *testing.T) {
		targetDir := t.TempDir()
		t.Setenv("ITEMIZE_TARGET_DIR", targetDir)

		cfg := &config.Config{}
		cfg.Providers.Amazon.AccountName = "ignored-by-exact"
		cfg.Providers.Target.AccountName = "ignored-by-factory"

		factories := newServeProviderFactory(nil)

		amzEmpty, err := factories["amazon"](context.Background(), cfg, "", false)
		require.NoError(t, err)
		assert.Equal(t, "amazon", amzEmpty.Name())

		amzWife, err := factories["amazon"](context.Background(), cfg, "wife", false)
		require.NoError(t, err)
		assert.Equal(t, "amazon", amzWife.Name())

		_, err = factories["amazon"](context.Background(), cfg, "../bad", false)
		require.Error(t, err)

		// Target factory passes account verbatim ("wife"), not cfg.Providers.Target.AccountName ("ignored-by-factory").
		_, err = factories["target"](context.Background(), cfg, "wife", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "session-wife.json")
	})

	t.Run("createProviderForTarget resolves blank Target account via config.ResolveDefaultAccount", func(t *testing.T) {
		targetDir := t.TempDir()
		t.Setenv("ITEMIZE_TARGET_DIR", targetDir)

		cfg := &config.Config{}
		cfg.Providers.Target.AccountName = "wife"

		_, err := createProviderForTarget(context.Background(), cfg, slog.Default(), targets.Target{
			Provider: targets.ProviderTarget,
			Account:  "",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "session-wife.json")
	})

	t.Run("defaultRunProviderSync resolves blank Target account before provider creation", func(t *testing.T) {
		tmpDir := t.TempDir()
		clearCLIAuthLLMEnv(t)
		t.Setenv("ITEMIZE_TARGET_DIR", tmpDir)
		t.Setenv("MONARCH_COOKIE", "sessionid=test")
		t.Setenv("OPENAI_API_KEY", "sk-test")

		cfg := &config.Config{
			Storage: config.StorageConfig{DatabasePath: filepath.Join(tmpDir, "monarch_sync.db")},
		}
		cfg.Providers.Target.AccountName = "wife"

		_, err := defaultRunProviderSync(context.Background(), cfg, slog.Default(), "target", "", SyncFlags{DryRun: true}, bytes.NewReader(nil), io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "session-wife.json")
	})
}
