package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	openaiclient "github.com/eshaffer321/itemize/internal/adapters/clients/openai"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/api"
	"github.com/eshaffer321/itemize/internal/api/dto"
	authsvc "github.com/eshaffer321/itemize/internal/application/auth"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/service"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

type blockingFetchProvider struct {
	started chan struct{}
}

func (p *blockingFetchProvider) Name() string        { return "walmart" }
func (p *blockingFetchProvider) DisplayName() string { return "Walmart" }
func (p *blockingFetchProvider) GetOrderDetails(_ context.Context, _ string) (providers.Order, error) {
	return nil, nil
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

	monarchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if bytes.Contains(body, []byte("allTransactions")) {
			_, _ = w.Write([]byte(`{"data":{"allTransactions":{"totalCount":0,"results":[]}}}`))
			return
		}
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

	t.Run("newProviderForAccount resolves blank Target account via config.ResolveDefaultAccount", func(t *testing.T) {
		testenv.Isolate(t)
		targetDir := t.TempDir()
		t.Setenv("ITEMIZE_TARGET_DIR", targetDir)

		cfg := &config.Config{}
		cfg.Providers.Target.AccountName = "wife"

		_, err := newProviderForAccount(context.Background(), cfg, slog.Default(), targets.ProviderTarget, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "session-wife.json")

		_, err = newProviderForAccount(context.Background(), cfg, slog.Default(), "unknown", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown provider")

		factories := newServeProviderFactory(nil)
		for _, provider := range targets.AllProviders {
			assert.Contains(t, factories, provider)
		}

		hintFn := targetFixHintForError(cfg)
		assert.Equal(t, "itemize connect costco", hintFn(targets.Target{Provider: targets.ProviderCostco}, errors.New("401")))
	})

	t.Run("defaultRunProviderSync resolves blank Target account before provider creation", func(t *testing.T) {
		tmpDir := t.TempDir()
		testenv.Isolate(t)
		t.Setenv("ITEMIZE_TARGET_DIR", tmpDir)
		t.Setenv("MONARCH_COOKIE", "sessionid=test")
		t.Setenv("OPENAI_API_KEY", "sk-test")

		cfg := &config.Config{
			Storage: config.StorageConfig{DatabasePath: filepath.Join(tmpDir, "monarch_sync.db")},
		}
		cfg.Providers.Target.AccountName = "wife"

		_, err := defaultRunProviderSync(context.Background(), cfg, slog.Default(), targets.Target{Provider: "target"}, SyncFlags{DryRun: true}, bytes.NewReader(nil), io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "session-wife.json")
	})
}

func TestRunServe_FoundationEndpointsWithoutLLMKey(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "monarch_sync.db")

	monarchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if bytes.Contains(body, []byte("allTransactions")) {
			_, _ = w.Write([]byte(`{"data":{"allTransactions":{"totalCount":0,"results":[]}}}`))
			return
		}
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
	openStorageCalls := 0
	newMonarchCalls := 0
	deps := serveDeps{
		openStorage: func(path string) (storage.Repository, error) {
			openStorageCalls++
			return storage.NewStorage(path)
		},
		// Simulate missing LLM key: initClients fails so POST /api/sync returns 503
		// not_configured while SyncService stays mounted and newMonarch initializes
		// /api/transactions independently (#182).
		initClients: func(_ *config.Config, _ clients.ClientOptions) (*clients.Clients, error) {
			return nil, clients.ErrNoLLMConfigured
		},
		newMonarch: func(_ *config.Config, _ *slog.Logger) (*monarch.Client, error) {
			newMonarchCalls++
			return monarchClient, nil
		},
		providerFactory: func(_ func(*config.Config, bool) *slog.Logger) map[string]service.ProviderFactory {
			return map[string]service.ProviderFactory{
				"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
					return &emptyWalmartProvider{}, nil
				},
			}
		},
		doctorDeps: func(store storage.Repository, _ *slog.Logger) doctor.Deps {
			return doctor.Deps{
				CheckStorage: func(_ context.Context, c *config.Config) (doctor.StorageStatus, error) {
					return doctor.CheckStorageRepo(store, c)
				},
				CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (doctor.MonarchStatus, error) {
					return doctor.MonarchStatus{}, nil
				},
				CheckLLM: func(_ context.Context, _ *config.Config, _ bool) (doctor.LLMStatus, error) {
					return doctor.LLMStatus{}, clients.ErrNoLLMConfigured
				},
				Discover: func(_ *config.Config) (targets.Discovery, error) {
					return targets.Discovery{CostcoAccounts: []string{""}}, nil
				},
				CheckProvider: func(_ context.Context, _ *config.Config, _ targets.Target, _ bool) doctor.ProviderOutcome {
					return doctor.ProviderOutcome{Status: doctor.StatusOK, Detail: "tokens present"}
				},
			}
		},
		discoverTargets: func(_ *config.Config) (targets.Discovery, error) {
			return targets.Discovery{CostcoAccounts: []string{""}}, nil
		},
		shutdownTimeout: 2 * time.Second,
	}

	httpClient := &http.Client{Timeout: 2 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	port := reserveEphemeralPort(t)
	errCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		errCh <- runServe(ctx, cfg, &ServeFlags{Host: "127.0.0.1", Port: port}, deps)
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	require.Eventually(t, func() bool {
		resp, reqErr := httpClient.Get(baseURL + "/health")
		if reqErr != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 20*time.Millisecond)

	// /api/status uses offline doctorDeps.CheckMonarch without constructing a Monarch HTTP client.
	stResp, err := httpClient.Get(baseURL + "/api/status")
	require.NoError(t, err)
	defer stResp.Body.Close()
	require.Equal(t, http.StatusOK, stResp.StatusCode)
	var stBody dto.StatusResponse
	require.NoError(t, json.NewDecoder(stResp.Body).Decode(&stBody))
	assert.Equal(t, dto.StatusSubsystemsResponse{
		StorageOK:         true,
		MonarchConfigured: true,
		LLMConfigured:     false,
		SyncAvailable:     false,
	}, stBody.Subsystems)
	assert.Equal(t, 0, newMonarchCalls, "startup and GET /api/status must not construct a Monarch client eagerly")

	// /api/sync is mounted with lazy client resolution and returns 503 not_configured until an LLM key is added.
	syncResp, err := httpClient.Post(baseURL+"/api/sync", "application/json", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
	require.NoError(t, err)
	defer syncResp.Body.Close()
	require.Equal(t, http.StatusServiceUnavailable, syncResp.StatusCode)
	var syncErr dto.APIError
	require.NoError(t, json.NewDecoder(syncResp.Body).Decode(&syncErr))
	assert.Equal(t, dto.ErrCodeNotConfigured, syncErr.Code)

	// /api/transactions resolves Monarch lazily and stays available when LLM credentials are missing.
	txnResp, err := httpClient.Get(baseURL + "/api/transactions")
	require.NoError(t, err)
	_ = txnResp.Body.Close()
	assert.Equal(t, http.StatusOK, txnResp.StatusCode)
	assert.Equal(t, 1, newMonarchCalls)

	// /api/categories resolves Monarch lazily and works independently of LLM key.
	catResp, err := httpClient.Get(baseURL + "/api/categories")
	require.NoError(t, err)
	defer catResp.Body.Close()
	require.Equal(t, http.StatusOK, catResp.StatusCode)
	var catBody dto.CategoryListResponse
	require.NoError(t, json.NewDecoder(catResp.Body).Decode(&catBody))
	assert.Equal(t, 1, catBody.TotalCount)
	assert.Equal(t, 2, newMonarchCalls)

	// /api/doctor runs using open store without calling openStorage again.
	docResp, err := httpClient.Get(baseURL + "/api/doctor")
	require.NoError(t, err)
	defer docResp.Body.Close()
	require.Equal(t, http.StatusOK, docResp.StatusCode)
	assert.Equal(t, 1, openStorageCalls, "GET /api/doctor must reuse already-open storage")

	// /api/providers returns canonical providers.
	provResp, err := httpClient.Get(baseURL + "/api/providers")
	require.NoError(t, err)
	defer provResp.Body.Close()
	require.Equal(t, http.StatusOK, provResp.StatusCode)
	var provBody dto.ProvidersResponse
	require.NoError(t, json.NewDecoder(provResp.Body).Decode(&provBody))
	assert.Equal(t, 5, provBody.Count)

	cancel()
	require.NoError(t, <-errCh)
}

func TestDefaultServeDeps_DoctorCheckStorageReusesRepo(t *testing.T) {
	repo := storage.NewMockRepository()
	require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey:     "milk",
		ItemName:     "Milk",
		CategoryID:   "c1",
		CategoryName: "Groceries",
		Source:       "user",
	}))

	deps := defaultServeDeps()
	docDeps := deps.doctorDeps(repo, slog.New(slog.DiscardHandler))
	st, err := docDeps.CheckStorage(context.Background(), &config.Config{
		Storage: config.StorageConfig{DatabasePath: "/nonexistent/should/not/be/opened.db"},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, st.CachedItems)
}

func TestRunServe_PostSyncAllWiresDiscoverTargetsAndDrainsShutdown(t *testing.T) {
	testenv.Isolate(t)
	dbPath := filepath.Join(t.TempDir(), "monarch_sync_all.db")
	fetchingStarted := make(chan struct{}, 1)

	monarchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if bytes.Contains(body, []byte("allTransactions")) {
			_, _ = w.Write([]byte(`{"data":{"allTransactions":{"totalCount":0,"results":[]}}}`))
			return
		}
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
		discoverTargets: func(_ *config.Config) (targets.Discovery, error) {
			return targets.Discovery{HasWalmart: true}, nil
		},
		providerFactory: func(_ func(*config.Config, bool) *slog.Logger) map[string]service.ProviderFactory {
			return map[string]service.ProviderFactory{
				"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
					return &blockingFetchProvider{started: fetchingStarted}, nil
				},
			}
		},
		shutdownTimeout: 5 * time.Second,
	}

	httpClient := &http.Client{Timeout: 2 * time.Second}
	baseURL, cancel, errCh := startTestRunServe(t, cfg, deps, httpClient)

	resp, err := httpClient.Post(
		baseURL+"/api/sync/all",
		"application/json",
		bytes.NewBufferString(`{"dry_run":false}`),
	)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusAccepted, resp.StatusCode)

	var startResp dto.StartSyncResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&startResp))
	assert.Equal(t, "all", startResp.Provider)

	select {
	case <-fetchingStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for multi-sync FetchOrders to start")
	}

	// Confirm the cross-process lock is held under "serve:sync".
	_, lockErr := procguard.TryAcquire(dbPath, "sync")
	require.ErrorIs(t, lockErr, procguard.ErrLocked)
	var locked *procguard.LockedError
	require.ErrorAs(t, lockErr, &locked)
	assert.Equal(t, "serve:sync", locked.Holder.Operation)

	// Trigger graceful shutdown and verify procguard is released cleanly.
	cancel()
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("runServe did not finish shutting down in time")
	}

	g, err := procguard.TryAcquire(dbPath, "sync")
	require.NoError(t, err)
	g.Release()
}

func TestRunServe_OwnersEndpointsAndLiveSyncWiring(t *testing.T) {
	testenv.Isolate(t)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "monarch_owners_serve.db")
	ownersPath := filepath.Join(dir, "owners.yaml")

	monarchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if bytes.Contains(body, []byte("categories")) {
			_, _ = w.Write([]byte(`{"data":{"categories":[{"id":"cat-1","name":"Groceries","isDisabled":false,"group":{"id":"grp-1","name":"Food","type":"expense"}}]}}`))
			return
		}
		if bytes.Contains(body, []byte("allTransactions")) {
			_, _ = w.Write([]byte(`{"data":{"allTransactions":{"totalCount":0,"results":[]}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"myHousehold":{"id":"hh-1","name":"Shaffer Household","users":[{"id":"u-1","name":"Erick Shaffer","displayName":"Erick","email":"erick@example.com"}]}}}`))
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
		newMonarch: func(_ *config.Config, _ *slog.Logger) (*monarch.Client, error) {
			return monarchClient, nil
		},
		discoverTargets: func(_ *config.Config) (targets.Discovery, error) {
			return targets.Discovery{HasWalmart: true}, nil
		},
		ownersPath: func() (string, error) {
			return ownersPath, nil
		},
		providerFactory: func(_ func(*config.Config, bool) *slog.Logger) map[string]service.ProviderFactory {
			return map[string]service.ProviderFactory{
				"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
					return &emptyWalmartProvider{}, nil
				},
			}
		},
		shutdownTimeout: 5 * time.Second,
	}

	httpClient := &http.Client{Timeout: 2 * time.Second}
	baseURL, cancel, errCh := startTestRunServe(t, cfg, deps, httpClient)

	// PUT /api/owners/walmart sets Erick via live Monarch household.
	putReq, err := http.NewRequest(http.MethodPut, baseURL+"/api/owners/walmart", bytes.NewBufferString(`{"owner":"Erick"}`))
	require.NoError(t, err)
	putReq.Header.Set("Content-Type", "application/json")
	putResp, err := httpClient.Do(putReq)
	require.NoError(t, err)
	defer putResp.Body.Close()
	require.Equal(t, http.StatusOK, putResp.StatusCode)

	// GET /api/owners reflects the newly persisted mapping.
	getResp, err := httpClient.Get(baseURL + "/api/owners")
	require.NoError(t, err)
	defer getResp.Body.Close()
	require.Equal(t, http.StatusOK, getResp.StatusCode)
	var ownersBody dto.OwnersListResponse
	require.NoError(t, json.NewDecoder(getResp.Body).Decode(&ownersBody))
	require.Len(t, ownersBody.Mappings, 1)
	assert.Equal(t, "Erick", ownersBody.Mappings[0].ConfiguredOwner)

	// POST /api/sync immediately resolves the updated owner without restarting runServe.
	syncResp, err := httpClient.Post(baseURL+"/api/sync", "application/json", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
	require.NoError(t, err)
	defer syncResp.Body.Close()
	require.Equal(t, http.StatusAccepted, syncResp.StatusCode)
	var startResp dto.StartSyncResponse
	require.NoError(t, json.NewDecoder(syncResp.Body).Decode(&startResp))

	var statusResp dto.SyncJobResponse
	require.Eventually(t, func() bool {
		r, rErr := httpClient.Get(baseURL + "/api/sync/" + startResp.JobID)
		if rErr != nil {
			return false
		}
		defer r.Body.Close()
		if r.StatusCode != http.StatusOK {
			return false
		}
		if dErr := json.NewDecoder(r.Body).Decode(&statusResp); dErr != nil {
			return false
		}
		return statusResp.Status == "completed" || statusResp.Status == "failed"
	}, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, "completed", statusResp.Status)
	require.NotNil(t, statusResp.Result)
	require.NotNil(t, statusResp.Result.FetchSummary)
	assert.Equal(t, "Erick (erick@example.com)", statusResp.Result.FetchSummary.Owner)

	cancel()
	require.NoError(t, <-errCh)
}

func TestRunServe_OwnersInitFailureDisablesOnlyOwnersEndpoints(t *testing.T) {
	testenv.Isolate(t)

	cases := []struct {
		name       string
		ownersPath func(dir string) func() (string, error)
	}{
		{
			name: "ownersPath error warns and returns 503",
			ownersPath: func(_ string) func() (string, error) {
				return func() (string, error) {
					return "", errors.New("no home dir")
				}
			},
		},
		{
			name: "corrupt owners.yaml warns and returns 503",
			ownersPath: func(dir string) func() (string, error) {
				badPath := filepath.Join(dir, "bad-owners.yaml")
				require.NoError(t, os.WriteFile(badPath, []byte("providers:\n  walmart: [unclosed\n"), 0600))
				return func() (string, error) {
					return badPath, nil
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := &config.Config{
				Storage: config.StorageConfig{DatabasePath: filepath.Join(dir, "serve.db")},
			}
			deps := serveDeps{
				openStorage: func(path string) (storage.Repository, error) {
					return storage.NewStorage(path)
				},
				initClients: func(_ *config.Config, _ clients.ClientOptions) (*clients.Clients, error) {
					return &clients.Clients{}, nil
				},
				providerFactory: func(_ func(*config.Config, bool) *slog.Logger) map[string]service.ProviderFactory {
					return map[string]service.ProviderFactory{}
				},
				ownersPath:      tc.ownersPath(dir),
				shutdownTimeout: 5 * time.Second,
			}

			httpClient := &http.Client{Timeout: 2 * time.Second}
			baseURL, cancel, errCh := startTestRunServe(t, cfg, deps, httpClient)

			healthResp, err := httpClient.Get(baseURL + "/health")
			require.NoError(t, err)
			defer healthResp.Body.Close()
			assert.Equal(t, http.StatusOK, healthResp.StatusCode)

			ownersResp, err := httpClient.Get(baseURL + "/api/owners")
			require.NoError(t, err)
			defer ownersResp.Body.Close()
			assert.Equal(t, http.StatusServiceUnavailable, ownersResp.StatusCode)

			cancel()
			require.NoError(t, <-errCh)
		})
	}
}

type emptyWalmartProvider struct{}

func (p *emptyWalmartProvider) Name() string        { return "walmart" }
func (p *emptyWalmartProvider) DisplayName() string { return "Walmart" }
func (p *emptyWalmartProvider) FetchOrders(context.Context, providers.FetchOptions) (providers.FetchResult, error) {
	return providers.FetchResult{}, nil
}
func (p *emptyWalmartProvider) GetOrderDetails(context.Context, string) (providers.Order, error) {
	return nil, nil
}
func (p *emptyWalmartProvider) HealthCheck(context.Context) error { return nil }

func TestRunServe_AuthRoutesMountedAndShutdownCancelsPendingFlow(t *testing.T) {
	testenv.Isolate(t)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "monarch_auth_serve.db")
	credPath := filepath.Join(dir, "credentials.json")
	t.Setenv(credentials.EnvDisableKeychain, "1")
	t.Setenv(credentials.EnvCredentialsFile, credPath)

	var seenStore credentials.Store
	var seenRefresh []*openaiclient.SIWCRefreshState
	cfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
	}
	deps := serveDeps{
		openStorage: func(path string) (storage.Repository, error) {
			return storage.NewStorage(path)
		},
		newCredStore: credentials.DefaultStore,
		initClients: func(_ *config.Config, opts clients.ClientOptions) (*clients.Clients, error) {
			seenStore = opts.Store
			seenRefresh = append(seenRefresh, opts.SIWCRefresh)
			return nil, clients.ErrNoLLMConfigured
		},
		newMonarch: func(_ *config.Config, _ *slog.Logger) (*monarch.Client, error) {
			return nil, clients.ErrMissingMonarchCookie()
		},
		providerFactory: func(_ func(*config.Config, bool) *slog.Logger) map[string]service.ProviderFactory {
			return map[string]service.ProviderFactory{
				"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
					return &emptyWalmartProvider{}, nil
				},
			}
		},
		shutdownTimeout: 5 * time.Second,
	}

	httpClient := &http.Client{Timeout: 2 * time.Second}
	baseURL, cancel, errCh := startTestRunServe(t, cfg, deps, httpClient)

	// GET /api/auth/status registers chatgpt and openrouter and omits store_path.
	stResp, err := httpClient.Get(baseURL + "/api/auth/status")
	require.NoError(t, err)
	defer stResp.Body.Close()
	require.Equal(t, http.StatusOK, stResp.StatusCode)
	rawBytes, err := io.ReadAll(stResp.Body)
	require.NoError(t, err)
	assert.NotContains(t, string(rawBytes), "store_path")
	assert.NotContains(t, string(rawBytes), credPath)

	var st dto.AuthStatusResponse
	require.NoError(t, json.Unmarshal(rawBytes, &st))
	assert.Equal(t, credentials.BackendFile, st.Storage)
	assert.Equal(t, []string{"chatgpt", "openrouter"}, st.RegisteredProviders)
	assert.False(t, st.EffectiveBackend.Configured)
	assert.Equal(t, "none", st.EffectiveBackend.PrecedenceSource)

	// POST /api/sync forwards credStore and a single shared SIWCRefreshState into initClients.
	for range 2 {
		syncResp, sErr := httpClient.Post(baseURL+"/api/sync", "application/json", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
		require.NoError(t, sErr)
		_ = syncResp.Body.Close()
		assert.Equal(t, http.StatusServiceUnavailable, syncResp.StatusCode)
	}
	assert.NotNil(t, seenStore)
	require.Len(t, seenRefresh, 2)
	assert.NotNil(t, seenRefresh[0])
	assert.Same(t, seenRefresh[0], seenRefresh[1], "per-job initClients calls must share one SIWCRefreshState")

	// Start an openrouter OAuth flow and confirm shutdown closes its callback listener.
	startResp, err := httpClient.Post(baseURL+"/api/auth/openrouter/start", "application/json", nil)
	require.NoError(t, err)
	defer startResp.Body.Close()
	require.Equal(t, http.StatusAccepted, startResp.StatusCode)
	var started dto.StartAuthResponse
	require.NoError(t, json.NewDecoder(startResp.Body).Decode(&started))
	require.NotEmpty(t, started.RedirectURI)

	cancel()
	require.NoError(t, <-errCh)

	cbParsed, err := url.Parse(started.RedirectURI)
	require.NoError(t, err)
	conn, dialErr := net.DialTimeout("tcp", cbParsed.Host, 500*time.Millisecond)
	if conn != nil {
		_ = conn.Close()
	}
	require.Error(t, dialErr, "ephemeral OAuth callback listener must be closed after runServe shutdown")
	assert.ErrorIs(t, dialErr, syscall.ECONNREFUSED)
}

func TestServeShutdownTimeoutAndStartErrorDrain(t *testing.T) {
	testenv.Isolate(t)

	for _, tc := range []struct {
		name string
		in   time.Duration
		want time.Duration
	}{
		{"zero falls back to default", 0, defaultServeShutdownTimeout},
		{"negative falls back to default", -time.Second, defaultServeShutdownTimeout},
		{"positive preserved", 2 * time.Second, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, serveShutdownTimeout(tc.in))
		})
	}

	// Bind a port beforehand so server.Start fails and exercises the startErrCh drainServe path.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	port := ln.Addr().(*net.TCPAddr).Port

	dir := t.TempDir()
	logPath := filepath.Join(dir, "serve.log")
	t.Setenv(credentials.EnvDisableKeychain, "1")
	t.Setenv(credentials.EnvCredentialsFile, filepath.Join(dir, "credentials.json"))
	cfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: filepath.Join(dir, "test.db")},
		Observability: config.ObservabilityConfig{
			Logging: config.LoggingConfig{Level: "info", FilePath: logPath},
		},
	}
	err = runServe(t.Context(), cfg, &ServeFlags{Host: "127.0.0.1", Port: port}, serveDeps{
		openStorage:  func(path string) (storage.Repository, error) { return storage.NewStorage(path) },
		newCredStore: credentials.DefaultStore,
		initClients: func(_ *config.Config, _ clients.ClientOptions) (*clients.Clients, error) {
			return nil, clients.ErrNoLLMConfigured
		},
		shutdownTimeout: time.Second,
	})
	require.ErrorIs(t, err, syscall.EADDRINUSE)
	assert.NotErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, context.DeadlineExceeded)
	logBytes, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr)
	assert.Contains(t, string(logBytes), "shutting down API server", "startErrCh path must shut down API server via drainServe")
	assert.Contains(t, string(logBytes), "background job cleanup stopped", "startErrCh path must shut down sync service via drainServe")

	// Verify drainServe shuts down both a pending OAuth flow and an active blocking sync job.
	credStore := credentials.DefaultStore(slog.New(slog.DiscardHandler))
	authService := newDefaultAuthService(credStore, slog.New(slog.DiscardHandler))
	pendingFlow, flowErr := authService.StartLogin(t.Context(), credentials.ProviderOpenRouter, authsvc.LoginOptions{Timeout: time.Minute})
	require.NoError(t, flowErr)
	defer pendingFlow.Cancel()

	monarchStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":{"categories":[{"id":"c1","name":"Groceries","isDisabled":false,"group":{"id":"g1","name":"Food","type":"expense"}}]}}`)
	}))
	defer monarchStub.Close()
	monarchClient, mErr := monarch.NewClient(&monarch.ClientOptions{BaseURL: monarchStub.URL, Cookie: "session_id=test"})
	require.NoError(t, mErr)

	started := make(chan struct{}, 1)
	syncSvc := service.NewSyncService(cfg, &clients.Clients{Monarch: monarchClient}, storage.NewMockRepository(), slog.New(slog.DiscardHandler), map[string]service.ProviderFactory{
		"walmart": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			return &blockingFetchProvider{started: started}, nil
		},
	})
	_, syncErr := syncSvc.StartSync(t.Context(), service.SyncRequest{Provider: "walmart", DryRun: true})
	require.NoError(t, syncErr)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("blocking sync job did not start")
	}

	srv := api.NewServer(api.DefaultConfig(), storage.NewMockRepository(), syncSvc, slog.New(slog.DiscardHandler), api.WithAuthService(authService))
	drainCtx, drainCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer drainCancel()
	srvErr, syncDrainErr := drainServe(drainCtx, srv, syncSvc, slog.New(slog.DiscardHandler))
	assert.NoError(t, srvErr)
	assert.NoError(t, syncDrainErr)
	snap, snapErr := authService.FlowStatus(pendingFlow.ID)
	require.NoError(t, snapErr)
	assert.Equal(t, "canceled", snap.State)
	assert.Empty(t, syncSvc.ListActiveSyncJobs())
}

type serveTestConnector struct {
	desc      appconnect.TargetDescriptor
	connectFn func(context.Context, appconnect.Request, func(string, string), appconnect.CommitFunc) (*appconnect.ConnectionSummary, error)
}

func (c *serveTestConnector) Descriptor() appconnect.TargetDescriptor { return c.desc }
func (c *serveTestConnector) NormalizeAccount(req appconnect.Request) (string, error) {
	return req.Account, nil
}
func (c *serveTestConnector) Status(context.Context) (appconnect.TargetStatus, error) {
	return appconnect.TargetStatus{}, nil
}
func (c *serveTestConnector) Connect(ctx context.Context, req appconnect.Request, emit func(string, string), commit appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
	return c.connectFn(ctx, req, emit, commit)
}
func (c *serveTestConnector) Disconnect(context.Context, string) (*appconnect.DisconnectSummary, error) {
	return nil, appconnect.ErrNotConnected
}

func TestRunServe_ConnectAPIEndToEndAndShutdown(t *testing.T) {
	testenv.Isolate(t)

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")
	credPath := filepath.Join(dir, "credentials.json")
	store := credentials.NewStore(credentials.StoreOptions{
		FilePath:        credPath,
		DisableKeychain: true,
		ForceFile:       true,
		GOOS:            "linux",
	})

	monarchStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":{"allTransactions":{"totalCount":0,"results":[]}}}`)
	}))
	t.Cleanup(monarchStub.Close)

	flowStarted := make(chan struct{})
	flowExited := make(chan struct{})
	cfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
	}

	deps := serveDeps{
		openStorage:  func(path string) (storage.Repository, error) { return storage.NewStorage(path) },
		newCredStore: func(*slog.Logger) credentials.Store { return store },
		newConnectService: func(_ *config.Config, s credentials.Store, logger *slog.Logger) *appconnect.Service {
			svc := appconnect.NewService(logger)
			svc.Register(&serveTestConnector{
				desc: appconnect.TargetDescriptor{Name: "monarch", DisplayName: "Monarch Money", SupportsPaste: true},
				connectFn: func(ctx context.Context, req appconnect.Request, _ func(string, string), commit appconnect.CommitFunc) (*appconnect.ConnectionSummary, error) {
					if req.PasteInput != "" {
						err := commit(func(writeCtx context.Context) error {
							return s.Set(writeCtx, credentials.Record{
								Provider:      credentials.ProviderMonarch,
								Kind:          credentials.KindSessionCookie,
								SessionCookie: req.PasteInput,
							})
						})
						if err != nil {
							return nil, err
						}
						return &appconnect.ConnectionSummary{Target: "monarch", StorageBackend: credentials.BackendFile}, nil
					}
					close(flowStarted)
					defer close(flowExited)
					<-ctx.Done()
					return nil, ctx.Err()
				},
			})
			return svc
		},
		newMonarch: func(c *config.Config, logger *slog.Logger) (*monarch.Client, error) {
			res, err := clients.ResolveMonarchCookieWithStore(c, store)
			if err != nil {
				return nil, err
			}
			if res.Cookie == "" {
				return nil, clients.ErrMonarchNotConfigured
			}
			return monarch.NewClient(&monarch.ClientOptions{
				BaseURL: monarchStub.URL,
				Cookie:  res.Cookie,
			})
		},
		shutdownTimeout: 2 * time.Second,
	}

	port := reserveEphemeralPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	done := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-done
	})
	go func() {
		defer close(done)
		errCh <- runServe(ctx, cfg, &ServeFlags{Host: "127.0.0.1", Port: port}, deps)
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	httpClient := &http.Client{Timeout: 2 * time.Second}
	require.Eventually(t, func() bool {
		resp, err := httpClient.Get(baseURL + "/health")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 20*time.Millisecond)

	// Targets endpoint lists monarch.
	targetsResp, err := httpClient.Get(baseURL + "/api/connect/targets")
	require.NoError(t, err)
	defer targetsResp.Body.Close()
	require.Equal(t, http.StatusOK, targetsResp.StatusCode)

	// Before connecting Monarch, /api/transactions returns 503.
	beforeTxn, err := httpClient.Get(baseURL + "/api/transactions")
	require.NoError(t, err)
	_ = beforeTxn.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, beforeTxn.StatusCode)

	// Connect Monarch via paste.
	startResp, err := httpClient.Post(baseURL+"/api/connect/monarch/start", "application/json", bytes.NewBufferString(`{"paste":"session_id=live"}`))
	require.NoError(t, err)
	var started dto.ConnectFlowResponse
	require.NoError(t, json.NewDecoder(startResp.Body).Decode(&started))
	_ = startResp.Body.Close()
	require.Equal(t, http.StatusAccepted, startResp.StatusCode)

	require.Eventually(t, func() bool {
		r, rErr := httpClient.Get(baseURL + "/api/connect/flows/" + started.FlowID)
		if rErr != nil {
			return false
		}
		defer r.Body.Close()
		var snap dto.ConnectFlowResponse
		if json.NewDecoder(r.Body).Decode(&snap) != nil {
			return false
		}
		return snap.State == appconnect.StateCompleted
	}, 2*time.Second, 10*time.Millisecond)

	// /api/transactions immediately flips to 200 without restarting runServe.
	afterTxn, err := httpClient.Get(baseURL + "/api/transactions")
	require.NoError(t, err)
	_ = afterTxn.Body.Close()
	assert.Equal(t, http.StatusOK, afterTxn.StatusCode)

	// Start an interactive blocking flow and confirm cancelling runServe shuts it down cleanly.
	blockResp, err := httpClient.Post(baseURL+"/api/connect/monarch/start", "application/json", bytes.NewBufferString(`{}`))
	require.NoError(t, err)
	_ = blockResp.Body.Close()
	require.Equal(t, http.StatusAccepted, blockResp.StatusCode)
	<-flowStarted

	cancel()
	require.NoError(t, <-errCh)
	select {
	case <-flowExited:
	default:
		t.Fatal("expected active connect flow to exit during runServe shutdown")
	}
}

func TestRunServe_RulesEndpointsAndLiveSyncWiring(t *testing.T) {
	testenv.Isolate(t)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "monarch_rules_serve.db")
	cfgPath := filepath.Join(dir, "config.yaml")
	ownersPath := filepath.Join(dir, "owners.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`# Comment preserved
monarch:
  cookie: "${MONARCH_COOKIE}"
categorizer:
  rules:
    - exact: "rotisserie chicken"
      category: "Groceries"
`), 0600))

	cfg := config.LoadOrEnv_WithPath(cfgPath)
	cfg.Storage.DatabasePath = dbPath

	monarchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if bytes.Contains(body, []byte("categories")) {
			_, _ = w.Write([]byte(`{"data":{"categories":[{"id":"cat-1","name":"Groceries","isDisabled":false,"group":{"id":"grp-1","name":"Food","type":"expense"}}]}}`))
			return
		}
		if bytes.Contains(body, []byte("allTransactions")) {
			_, _ = w.Write([]byte(`{"data":{"allTransactions":{"totalCount":0,"results":[]}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"myHousehold":{"id":"hh-1","name":"Shaffer Household","users":[{"id":"u-1","name":"Erick Shaffer","displayName":"Erick","email":"erick@example.com"}]}}}`))
	}))
	t.Cleanup(monarchSrv.Close)

	monarchClient, err := monarch.NewClient(&monarch.ClientOptions{
		BaseURL: monarchSrv.URL,
		Cookie:  "sessionid=test",
	})
	require.NoError(t, err)

	var seenRules []config.CategorizationRule
	var seenOwner string
	var seenMu sync.Mutex
	deps := serveDeps{
		openStorage: func(path string) (storage.Repository, error) {
			return storage.NewStorage(path)
		},
		initClients: func(c *config.Config, _ clients.ClientOptions) (*clients.Clients, error) {
			seenMu.Lock()
			seenRules = append([]config.CategorizationRule(nil), c.Categorizer.Rules...)
			seenOwner = c.ResolveTargetOwner("walmart", "", false)
			seenMu.Unlock()
			return &clients.Clients{Monarch: monarchClient}, nil
		},
		newMonarch: func(_ *config.Config, _ *slog.Logger) (*monarch.Client, error) {
			return monarchClient, nil
		},
		discoverTargets: func(_ *config.Config) (targets.Discovery, error) {
			return targets.Discovery{HasWalmart: true}, nil
		},
		ownersPath: func() (string, error) {
			return ownersPath, nil
		},
		rulesPath: func(c *config.Config) (string, error) {
			return config.ResolveRulesConfigPath(c)
		},
		providerFactory: func(_ func(*config.Config, bool) *slog.Logger) map[string]service.ProviderFactory {
			return map[string]service.ProviderFactory{
				"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
					return &emptyWalmartProvider{}, nil
				},
			}
		},
		shutdownTimeout: 5 * time.Second,
	}

	httpClient := &http.Client{Timeout: 2 * time.Second}
	baseURL, cancel, errCh := startTestRunServe(t, cfg, deps, httpClient)

	// Update owner via PUT /api/owners/walmart AND accept a new rule via POST /api/rules.
	putReq, err := http.NewRequest(http.MethodPut, baseURL+"/api/owners/walmart", bytes.NewBufferString(`{"owner":"Erick"}`))
	require.NoError(t, err)
	putReq.Header.Set("Content-Type", "application/json")
	putResp, err := httpClient.Do(putReq)
	require.NoError(t, err)
	defer putResp.Body.Close()
	require.Equal(t, http.StatusOK, putResp.StatusCode)

	postResp, err := httpClient.Post(baseURL+"/api/rules", "application/json", bytes.NewBufferString(`{"contains":"sparkling water","category":"Beverages"}`))
	require.NoError(t, err)
	defer postResp.Body.Close()
	require.Equal(t, http.StatusCreated, postResp.StatusCode)

	// Trigger POST /api/sync and verify initClients receives BOTH the live owner AND the live 2-rule snapshot.
	syncResp, err := httpClient.Post(baseURL+"/api/sync", "application/json", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
	require.NoError(t, err)
	defer syncResp.Body.Close()
	require.Equal(t, http.StatusAccepted, syncResp.StatusCode)
	var startResp dto.StartSyncResponse
	require.NoError(t, json.NewDecoder(syncResp.Body).Decode(&startResp))

	require.Eventually(t, func() bool {
		r, rErr := httpClient.Get(baseURL + "/api/sync/" + startResp.JobID)
		if rErr != nil {
			return false
		}
		defer r.Body.Close()
		var statusResp dto.SyncJobResponse
		if json.NewDecoder(r.Body).Decode(&statusResp) != nil {
			return false
		}
		return statusResp.Status == "completed" || statusResp.Status == "failed"
	}, 5*time.Second, 20*time.Millisecond)

	seenMu.Lock()
	assert.Equal(t, "Erick", seenOwner, "rulesSvc.ApplyToConfig must preserve live owners from ownersSvc.EffectiveConfig")
	require.Len(t, seenRules, 2)
	assert.Equal(t, "rotisserie chicken", seenRules[0].Exact)
	assert.Equal(t, "sparkling water", seenRules[1].Contains)
	seenMu.Unlock()

	cancel()
	require.NoError(t, <-errCh)
}
