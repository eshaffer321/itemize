package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/api"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/owners"
	"github.com/eshaffer321/itemize/internal/application/service"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

func newTestServer(t *testing.T) (*api.Server, *storage.MockRepository) {
	t.Helper()
	repo := storage.NewMockRepository()
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
	server := api.NewServer(api.DefaultConfig(), repo, nil, logger) // nil syncService for read-only tests
	return server, repo
}

// newLoopbackRequest builds a router test request addressed to the default
// loopback bind. httptest.NewRequest defaults Host to example.com, which the
// DNS-rebinding guard (middleware.LoopbackHost) correctly rejects.
func newLoopbackRequest(method, target string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, target, body)
	req.Host = "127.0.0.1:8080"
	return req
}

func TestServer_HealthEndpoint(t *testing.T) {
	server, _ := newTestServer(t)

	req := newLoopbackRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()

	server.Router().ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)

	var response dto.HealthResponse
	err := json.NewDecoder(rec.Body).Decode(&response)
	require.NoError(t, err)
	assert.Equal(t, "ok", response.Status)
}

func TestServer_OrdersEndpoints(t *testing.T) {
	t.Run("GET /api/orders returns orders", func(t *testing.T) {
		server, repo := newTestServer(t)
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:   "ORDER-1",
			Provider:  "walmart",
			OrderDate: time.Now(),
			Status:    "success",
		})

		req := newLoopbackRequest(http.MethodGet, "/api/orders", nil)
		rec := httptest.NewRecorder()

		server.Router().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.OrderListResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)
		assert.Equal(t, 1, response.TotalCount)
	})

	t.Run("GET /api/orders/:id returns single order", func(t *testing.T) {
		server, repo := newTestServer(t)
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:   "ORDER-123",
			Provider:  "costco",
			OrderDate: time.Now(),
			Status:    "success",
		})

		req := newLoopbackRequest(http.MethodGet, "/api/orders/ORDER-123", nil)
		rec := httptest.NewRecorder()

		server.Router().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.OrderResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)
		assert.Equal(t, "ORDER-123", response.OrderID)
	})

	t.Run("GET /api/orders/:id returns 404 for missing order", func(t *testing.T) {
		server, _ := newTestServer(t)

		req := newLoopbackRequest(http.MethodGet, "/api/orders/MISSING", nil)
		rec := httptest.NewRecorder()

		server.Router().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
	})
}

func TestServer_ItemsEndpoints(t *testing.T) {
	t.Run("GET /api/items/search returns matching items", func(t *testing.T) {
		server, repo := newTestServer(t)
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:   "ORDER-1",
			Provider:  "walmart",
			OrderDate: time.Now(),
			Items: []storage.OrderItem{
				{Name: "Milk", TotalPrice: 3.99},
			},
		})

		req := newLoopbackRequest(http.MethodGet, "/api/items/search?q=milk", nil)
		rec := httptest.NewRecorder()

		server.Router().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.ItemSearchResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)
		assert.Equal(t, 1, response.Count)
	})

	t.Run("GET /api/items/search returns 400 without query", func(t *testing.T) {
		server, _ := newTestServer(t)

		req := newLoopbackRequest(http.MethodGet, "/api/items/search", nil)
		rec := httptest.NewRecorder()

		server.Router().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})
}

func TestServer_RunsEndpoints(t *testing.T) {
	t.Run("GET /api/runs returns runs", func(t *testing.T) {
		server, repo := newTestServer(t)
		runID, _ := repo.StartSyncRun("walmart", 14, false)
		_ = repo.CompleteSyncRun(runID, 10, 8, 1, 1)

		req := newLoopbackRequest(http.MethodGet, "/api/runs", nil)
		rec := httptest.NewRecorder()

		server.Router().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.SyncRunListResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)
		assert.Equal(t, 1, response.Count)
	})

	t.Run("GET /api/runs/:id returns single run", func(t *testing.T) {
		server, repo := newTestServer(t)
		runID, _ := repo.StartSyncRun("walmart", 14, false)
		_ = repo.CompleteSyncRun(runID, 10, 8, 1, 1)

		req := newLoopbackRequest(http.MethodGet, "/api/runs/1", nil)
		rec := httptest.NewRecorder()

		server.Router().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.SyncRunResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)
		assert.Equal(t, int64(1), response.ID)
	})
}

func TestServer_CORS(t *testing.T) {
	server, _ := newTestServer(t)

	t.Run("sets CORS headers for allowed origin", func(t *testing.T) {
		req := newLoopbackRequest(http.MethodGet, "/health", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		rec := httptest.NewRecorder()

		server.Router().ServeHTTP(rec, req)

		assert.Equal(t, "http://localhost:3000", rec.Header().Get("Access-Control-Allow-Origin"))
	})

	t.Run("handles OPTIONS preflight", func(t *testing.T) {
		req := newLoopbackRequest(http.MethodOptions, "/api/orders", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		rec := httptest.NewRecorder()

		server.Router().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNoContent, rec.Code)
	})
}

func TestServer_OnFirstAPIRequest(t *testing.T) {
	newServerWithHook := func(t *testing.T, cb func(string)) *api.Server {
		t.Helper()
		repo := storage.NewMockRepository()
		logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
		cfg := api.DefaultConfig()
		cfg.OnFirstAPIRequest = cb
		return api.NewServer(cfg, repo, nil, logger)
	}

	t.Run("ignores /health and OPTIONS, fires once for /api/*", func(t *testing.T) {
		var groups []string
		server := newServerWithHook(t, func(group string) {
			groups = append(groups, group)
		})

		// /health does not trigger.
		rec := httptest.NewRecorder()
		server.Router().ServeHTTP(rec, newLoopbackRequest(http.MethodGet, "/health", nil))
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Empty(t, groups)

		// OPTIONS preflight does not trigger.
		reqOpt := newLoopbackRequest(http.MethodOptions, "/api/orders", nil)
		reqOpt.Header.Set("Origin", "http://localhost:3000")
		recOpt := httptest.NewRecorder()
		server.Router().ServeHTTP(recOpt, reqOpt)
		assert.Empty(t, groups)

		// First real /api/* request fires once with safe route group (no IDs/queries).
		rec1 := httptest.NewRecorder()
		server.Router().ServeHTTP(rec1, newLoopbackRequest(http.MethodGet, "/api/orders/ORDER-123", nil))
		assert.Equal(t, []string{"orders"}, groups)

		// Second /api/* request does not fire again.
		rec2 := httptest.NewRecorder()
		server.Router().ServeHTTP(rec2, newLoopbackRequest(http.MethodGet, "/api/items/search?q=milk", nil))
		assert.Equal(t, []string{"orders"}, groups)
	})

	t.Run("maps all allowlisted and unknown route groups safely", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
			want   string
		}{
			{method: http.MethodGet, path: "/api", want: "other"},
			{method: http.MethodGet, path: "/api/", want: "other"},
			{method: http.MethodGet, path: "/api/orders/", want: "orders"},
			{method: http.MethodGet, path: "/api/orders/123/ledger", want: "orders"},
			{method: http.MethodGet, path: "/api/items/search?q=secret-item", want: "items"},
			{method: http.MethodGet, path: "/api/runs", want: "runs"},
			{method: http.MethodGet, path: "/api/stats", want: "stats"},
			{method: http.MethodGet, path: "/api/ledgers", want: "ledgers"},
			{method: http.MethodGet, path: "/api/sync", want: "sync"},
			{method: http.MethodGet, path: "/api/transactions", want: "transactions"},
			{method: http.MethodGet, path: "/api/status?provider=walmart&days=7", want: "status"},
			{method: http.MethodGet, path: "/api/doctor?offline=false&providers=monarch", want: "doctor"},
			{method: http.MethodGet, path: "/api/providers", want: "providers"},
			{method: http.MethodGet, path: "/api/categories?eligible=true", want: "categories"},
			{method: http.MethodGet, path: "/api/unmatched?provider=amazon:wife", want: "unmatched"},
			{method: http.MethodPost, path: "/api/unmatched/114-3920192/dismiss", want: "unmatched"},
			{method: http.MethodPost, path: "/api/unmatched/clear", want: "unmatched"},
			{method: http.MethodGet, path: "/api/undo/snapshots/ORD-123", want: "undo"},
			{method: http.MethodGet, path: "/api/undo/plan?order_id=ORD-123", want: "undo"},
			{method: http.MethodPost, path: "/api/undo", want: "undo"},
			{method: http.MethodPost, path: "/api/learn", want: "learn"},
			{method: http.MethodGet, path: "/api/cache?q=milk", want: "cache"},
			{method: http.MethodDelete, path: "/api/cache?key=milk", want: "cache"},
			{method: http.MethodPost, path: "/api/cache/clear", want: "cache"},
			{method: http.MethodGet, path: "/api/cache/suggest-rules", want: "cache"},
			{method: http.MethodGet, path: "/api/owners", want: "owners"},
			{method: http.MethodPut, path: "/api/owners/amazon:wife", want: "owners"},
			{method: http.MethodDelete, path: "/api/owners/amazon:wife", want: "owners"},
			{method: http.MethodGet, path: "/api/auth/status", want: "auth"},
			{method: http.MethodPost, path: "/api/auth/chatgpt/start", want: "auth"},
			{method: http.MethodGet, path: "/api/auth/flows/chatgpt-123", want: "auth"},
			{method: http.MethodGet, path: "/api/connect/targets", want: "connect"},
			{method: http.MethodPost, path: "/api/connect/monarch/start", want: "connect"},
			{method: http.MethodGet, path: "/api/connect/flows/monarch-123", want: "connect"},
			{method: http.MethodGet, path: "/api/unknown/123", want: "other"},
		} {
			var got string
			server := newServerWithHook(t, func(group string) {
				got = group
			})
			req := newLoopbackRequest(tc.method, tc.path, nil)
			if tc.method == http.MethodPost || tc.method == http.MethodPut {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			server.Router().ServeHTTP(rec, req)
			assert.Equal(t, tc.want, got, "%s %s", tc.method, tc.path)
		}
	})

	t.Run("fires exactly once under concurrent requests", func(t *testing.T) {
		var calls atomic.Int32
		server := newServerWithHook(t, func(group string) {
			assert.Equal(t, "orders", group)
			calls.Add(1)
		})

		const workers = 16
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				rec := httptest.NewRecorder()
				server.Router().ServeHTTP(rec, newLoopbackRequest(http.MethodGet, "/api/orders", nil))
			}()
		}
		wg.Wait()
		assert.Equal(t, int32(1), calls.Load())
	})
}

func TestServer_SyncCSRFAndStatusCodes(t *testing.T) {
	newSyncTestServer := func(t *testing.T, port int, factory service.ProviderFactory) (*api.Server, *service.SyncService) {
		t.Helper()
		repo := storage.NewMockRepository()
		logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
		svc := service.NewSyncService(&config.Config{}, nil, repo, logger, map[string]service.ProviderFactory{
			"walmart": factory,
		})
		cfg := api.DefaultConfig()
		cfg.Port = port
		return api.NewServer(cfg, repo, svc, logger), svc
	}

	t.Run("rejects cross-origin simple POST /api/sync with text/plain, logs 403, and never starts sync", func(t *testing.T) {
		var calls atomic.Int32
		var logBuf bytes.Buffer
		repo := storage.NewMockRepository()
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
		svc := service.NewSyncService(&config.Config{}, nil, repo, logger, map[string]service.ProviderFactory{
			"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				calls.Add(1)
				return nil, errors.New("should not run")
			},
		})
		cfg := api.DefaultConfig()
		cfg.Port = 8085
		server := api.NewServer(cfg, repo, svc, logger)

		req := newLoopbackRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart"}`))
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("Content-Type", "text/plain")
		rec := httptest.NewRecorder()

		server.Router().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Equal(t, int32(0), calls.Load())
		assert.Empty(t, svc.ListAllSyncJobs())
		assert.Contains(t, logBuf.String(), "status=403")
	})

	t.Run("rejects non-JSON POST /api/sync without Origin with 415 and never starts sync", func(t *testing.T) {
		var calls atomic.Int32
		server, svc := newSyncTestServer(t, 8085, func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			calls.Add(1)
			return nil, errors.New("should not run")
		})

		req := newLoopbackRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart"}`))
		req.Header.Set("Content-Type", "text/plain")
		rec := httptest.NewRecorder()

		server.Router().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
		assert.Equal(t, int32(0), calls.Load())
		assert.Empty(t, svc.ListAllSyncJobs())
	})

	t.Run("rejects cross-origin DELETE /api/sync/{jobId} without cancelling active job", func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		server, svc := newSyncTestServer(t, 8085, func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil, errors.New("done")
		})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		// Start legitimate same-origin loopback sync.
		startReq := newLoopbackRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
		startReq.Header.Set("Origin", "http://127.0.0.1:8085")
		startReq.Header.Set("Content-Type", "application/json")
		startRec := httptest.NewRecorder()
		server.Router().ServeHTTP(startRec, startReq)
		require.Equal(t, http.StatusAccepted, startRec.Code)

		var startResp dto.StartSyncResponse
		require.NoError(t, json.NewDecoder(startRec.Body).Decode(&startResp))
		<-started

		// Cross-origin DELETE must be rejected with 403 and leave the job running.
		delReq := newLoopbackRequest(http.MethodDelete, "/api/sync/"+startResp.JobID, nil)
		delReq.Header.Set("Origin", "https://evil.example")
		delRec := httptest.NewRecorder()
		server.Router().ServeHTTP(delRec, delReq)
		assert.Equal(t, http.StatusForbidden, delRec.Code)

		job, err := svc.GetSyncJob(startResp.JobID)
		require.NoError(t, err)
		assert.Equal(t, service.StatusRunning, job.Status)

		close(release)
		require.Eventually(t, func() bool {
			j, err := svc.GetSyncJob(startResp.JobID)
			return err == nil && j.Status == service.StatusFailed
		}, time.Second, 10*time.Millisecond)
	})

	t.Run("allows bound same-origin loopback and configured dev origins for POST /api/sync", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			origin       string
			secFetchSite string
			wantACAO     string
		}{
			{name: "same-origin 127.0.0.1 (no cross-origin ACAO)", origin: "http://127.0.0.1:8085", secFetchSite: "same-origin", wantACAO: ""},
			{name: "configured dev origin with cross-site fetch metadata", origin: "http://localhost:3000", secFetchSite: "cross-site", wantACAO: "http://localhost:3000"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				done := make(chan struct{}, 1)
				server, svc := newSyncTestServer(t, 8085, func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
					done <- struct{}{}
					return nil, errors.New("done")
				})

				req := newLoopbackRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
				req.Header.Set("Origin", tc.origin)
				req.Header.Set("Sec-Fetch-Site", tc.secFetchSite)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()

				server.Router().ServeHTTP(rec, req)

				require.Equal(t, http.StatusAccepted, rec.Code)
				assert.Equal(t, tc.wantACAO, rec.Header().Get("Access-Control-Allow-Origin"))
				<-done
				require.Eventually(t, func() bool {
					return len(svc.ListActiveSyncJobs()) == 0
				}, time.Second, 10*time.Millisecond)
			})
		}
	})

	t.Run("does not trust unbound loopback aliases on the same port", func(t *testing.T) {
		var calls atomic.Int32
		server, svc := newSyncTestServer(t, 8085, func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			calls.Add(1)
			return nil, errors.New("should not run")
		})

		for _, alias := range []string{"http://[::1]:8085", "http://localhost:8085"} {
			t.Run(alias, func(t *testing.T) {
				req := newLoopbackRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart"}`))
				req.Header.Set("Origin", alias)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()

				server.Router().ServeHTTP(rec, req)

				assert.Equal(t, http.StatusForbidden, rec.Code)
				assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
			})
		}
		assert.Equal(t, int32(0), calls.Load())
		assert.Empty(t, svc.ListAllSyncJobs())
	})

	t.Run("returns 400 for invalid provider and 404 for unknown job cancel", func(t *testing.T) {
		server, _ := newSyncTestServer(t, 8085, func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			return nil, errors.New("unused")
		})

		badReq := newLoopbackRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"nope","dry_run":true}`))
		badReq.Header.Set("Content-Type", "application/json")
		badRec := httptest.NewRecorder()
		server.Router().ServeHTTP(badRec, badReq)
		assert.Equal(t, http.StatusBadRequest, badRec.Code)

		delReq := newLoopbackRequest(http.MethodDelete, "/api/sync/missing-job", nil)
		delRec := httptest.NewRecorder()
		server.Router().ServeHTTP(delRec, delReq)
		assert.Equal(t, http.StatusNotFound, delRec.Code)
	})

	t.Run("derives same-origin strictly per bound loopback host and skips non-loopback or zero port", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			host           string
			port           int
			allowedOrigin  string
			rejectedOrigin string
		}{
			{
				name:           "IPv6 loopback allows [::1] and rejects 127.0.0.1",
				host:           "::1",
				port:           8085,
				allowedOrigin:  "http://[::1]:8085",
				rejectedOrigin: "http://127.0.0.1:8085",
			},
			{
				name:           "expanded IPv6 loopback canonicalizes to [::1]",
				host:           "0:0:0:0:0:0:0:1",
				port:           8085,
				allowedOrigin:  "http://[::1]:8085",
				rejectedOrigin: "http://[0:0:0:0:0:0:0:1]:8085",
			},
			{
				name:           "IPv4-mapped IPv6 loopback canonicalizes to 127.0.0.1",
				host:           "::ffff:127.0.0.1",
				port:           8085,
				allowedOrigin:  "http://127.0.0.1:8085",
				rejectedOrigin: "http://[::1]:8085",
			},
			{
				name:           "HTTP default port 80 omits :80 for IPv4 loopback",
				host:           "127.0.0.1",
				port:           80,
				allowedOrigin:  "http://127.0.0.1",
				rejectedOrigin: "http://127.0.0.1:80",
			},
			{
				name:           "HTTP default port 80 omits :80 for IPv6 loopback",
				host:           "::1",
				port:           80,
				allowedOrigin:  "http://[::1]",
				rejectedOrigin: "http://[::1]:80",
			},
			{
				name:           "localhost bind allows localhost and rejects 127.0.0.1",
				host:           "LOCALHOST",
				port:           8085,
				allowedOrigin:  "http://localhost:8085",
				rejectedOrigin: "http://127.0.0.1:8085",
			},
			{
				name:           "alternate IPv4 loopback allows 127.0.0.2 and rejects 127.0.0.1",
				host:           "127.0.0.2",
				port:           8085,
				allowedOrigin:  "http://127.0.0.2:8085",
				rejectedOrigin: "http://127.0.0.1:8085",
			},
			{
				name:           "wildcard non-loopback does not auto-allow 0.0.0.0",
				host:           "0.0.0.0",
				port:           8085,
				rejectedOrigin: "http://0.0.0.0:8085",
			},
			{
				name:           "zero port before Start derives no same-origin entry",
				host:           "127.0.0.1",
				port:           0,
				rejectedOrigin: "http://127.0.0.1:0",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repo := storage.NewMockRepository()
				logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
				done := make(chan struct{}, 1)
				svc := service.NewSyncService(&config.Config{}, nil, repo, logger, map[string]service.ProviderFactory{
					"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
						done <- struct{}{}
						return nil, errors.New("stop")
					},
				})
				srv := api.NewServer(api.Config{Host: tc.host, Port: tc.port}, repo, svc, logger)

				rejReq := newLoopbackRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart"}`))
				rejReq.Header.Set("Origin", tc.rejectedOrigin)
				rejReq.Header.Set("Content-Type", "application/json")
				rejRec := httptest.NewRecorder()
				srv.Router().ServeHTTP(rejRec, rejReq)
				assert.Equal(t, http.StatusForbidden, rejRec.Code)
				assert.Empty(t, rejRec.Header().Get("Access-Control-Allow-Origin"))

				if tc.allowedOrigin != "" {
					okReq := newLoopbackRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
					okReq.Header.Set("Origin", tc.allowedOrigin)
					okReq.Header.Set("Content-Type", "application/json")
					okRec := httptest.NewRecorder()
					srv.Router().ServeHTTP(okRec, okReq)
					require.Equal(t, http.StatusAccepted, okRec.Code)
					assert.Empty(t, okRec.Header().Get("Access-Control-Allow-Origin"))
					<-done
					require.Eventually(t, func() bool {
						return len(svc.ListActiveSyncJobs()) == 0
					}, time.Second, 10*time.Millisecond)
				}
			})
		}
	})

	t.Run("admits actual canonical same-origin after Start binds an OS-assigned port 0", func(t *testing.T) {
		repo := storage.NewMockRepository()
		logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
		done := make(chan struct{}, 1)
		svc := service.NewSyncService(&config.Config{}, nil, repo, logger, map[string]service.ProviderFactory{
			"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				done <- struct{}{}
				return nil, errors.New("stop")
			},
		})
		srv := api.NewServer(api.Config{Host: "127.0.0.1", Port: 0}, repo, svc, logger)

		errCh := make(chan error, 1)
		go func() {
			errCh <- srv.Start()
		}()
		require.Eventually(t, func() bool {
			return srv.BoundAddr() != ""
		}, 2*time.Second, 10*time.Millisecond)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
			<-errCh
		})

		sameOrigin := "http://" + srv.BoundAddr()
		okReq, err := http.NewRequest(http.MethodPost, sameOrigin+"/api/sync", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
		require.NoError(t, err)
		okReq.Header.Set("Origin", sameOrigin)
		okReq.Header.Set("Sec-Fetch-Site", "same-origin")
		okReq.Header.Set("Content-Type", "application/json")
		okResp, err := http.DefaultClient.Do(okReq)
		require.NoError(t, err)
		defer okResp.Body.Close()

		require.Equal(t, http.StatusAccepted, okResp.StatusCode)
		assert.Empty(t, okResp.Header.Get("Access-Control-Allow-Origin"))
		<-done
		require.Eventually(t, func() bool {
			return len(svc.ListActiveSyncJobs()) == 0
		}, time.Second, 10*time.Millisecond)

		evilReq, err := http.NewRequest(http.MethodPost, sameOrigin+"/api/sync", bytes.NewBufferString(`{"provider":"walmart"}`))
		require.NoError(t, err)
		evilReq.Header.Set("Origin", "https://evil.example")
		evilReq.Header.Set("Content-Type", "application/json")
		evilResp, err := http.DefaultClient.Do(evilReq)
		require.NoError(t, err)
		defer evilResp.Body.Close()
		assert.Equal(t, http.StatusForbidden, evilResp.StatusCode)
	})
}

func TestServer_JSONNotFoundAndMethodNotAllowed(t *testing.T) {
	t.Run("404 on unknown api routes and missing assets returns JSON dto.APIError", func(t *testing.T) {
		server, _ := newTestServer(t)

		for _, path := range []string{"/missing-asset.js", "/api/does-not-exist"} {
			// Extensionless root paths are client-side UI routes and serve the SPA.
			req := newLoopbackRequest(http.MethodGet, path, nil)
			rec := httptest.NewRecorder()
			server.Router().ServeHTTP(rec, req)

			assert.Equal(t, http.StatusNotFound, rec.Code, "path=%s", path)
			assert.Equal(t, "application/json", rec.Header().Get("Content-Type"), "path=%s", path)

			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr), "path=%s", path)
			assert.Equal(t, dto.ErrCodeNotFound, apiErr.Code)
			assert.Equal(t, "route not found", apiErr.Message)
		}
	})

	t.Run("405 on disallowed methods returns JSON dto.APIError while CORS 403 and OPTIONS 204 remain intact", func(t *testing.T) {
		server, _ := newTestServer(t)

		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodPost, "/api/orders"},
			{http.MethodPut, "/api/stats"},
			{http.MethodPost, "/health"},
		} {
			req := newLoopbackRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()
			server.Router().ServeHTTP(rec, req)

			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "%s %s", tc.method, tc.path)
			assert.Equal(t, "application/json", rec.Header().Get("Content-Type"), "%s %s", tc.method, tc.path)

			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr), "%s %s", tc.method, tc.path)
			assert.Equal(t, dto.ErrCodeMethodNotAllowed, apiErr.Code)
			assert.Equal(t, "method not allowed", apiErr.Message)
		}

		// Disallowed Origin on POST /api/orders still returns 403 from CORS middleware.
		corsReq := newLoopbackRequest(http.MethodPost, "/api/orders", nil)
		corsReq.Header.Set("Origin", "https://evil.example")
		corsRec := httptest.NewRecorder()
		server.Router().ServeHTTP(corsRec, corsReq)
		assert.Equal(t, http.StatusForbidden, corsRec.Code)

		// OPTIONS /api/orders still returns 204.
		optReq := newLoopbackRequest(http.MethodOptions, "/api/orders", nil)
		optReq.Header.Set("Origin", "http://localhost:3000")
		optReq.Header.Set("Access-Control-Request-Method", http.MethodGet)
		optRec := httptest.NewRecorder()
		server.Router().ServeHTTP(optRec, optReq)
		assert.Equal(t, http.StatusNoContent, optRec.Code)
	})

	t.Run("panicking route through NewServer returns JSON 500 and logs ERROR + status=500", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		srv := api.NewServer(api.DefaultConfig(), storage.NewMockRepository(), nil, logger)
		srv.Router().Get("/api/panic-test", func(w http.ResponseWriter, r *http.Request) {
			panic("router-boom")
		})

		req := newLoopbackRequest(http.MethodGet, "/api/panic-test", nil)
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		assert.NotContains(t, rec.Body.String(), "router-boom")
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeInternalError, apiErr.Code)

		logOut := buf.String()
		assert.Contains(t, logOut, `"level":"ERROR"`)
		assert.Contains(t, logOut, `"msg":"http panic recovered"`)
		assert.Contains(t, logOut, `"status":500`)
	})
}

type testRoundTripper func(*http.Request) (*http.Response, error)

func (f testRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestServer_FoundationRoutesAndLazyMonarchProvider(t *testing.T) {
	t.Run("always mounts new routes: unconfigured Monarch returns 503 on /api/categories while /api/status returns 200", func(t *testing.T) {
		server, _ := newTestServer(t)

		// /api/categories -> 503 service_unavailable (not 404)
		catRec := httptest.NewRecorder()
		server.Router().ServeHTTP(catRec, newLoopbackRequest(http.MethodGet, "/api/categories", nil))
		assert.Equal(t, http.StatusServiceUnavailable, catRec.Code)
		var catErr dto.APIError
		require.NoError(t, json.NewDecoder(catRec.Body).Decode(&catErr))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, catErr.Code)

		// /api/doctor -> 503 service_unavailable (not 404)
		docRec := httptest.NewRecorder()
		server.Router().ServeHTTP(docRec, newLoopbackRequest(http.MethodGet, "/api/doctor", nil))
		assert.Equal(t, http.StatusServiceUnavailable, docRec.Code)

		// /api/providers -> 503 service_unavailable (not 404)
		provRec := httptest.NewRecorder()
		server.Router().ServeHTTP(provRec, newLoopbackRequest(http.MethodGet, "/api/providers", nil))
		assert.Equal(t, http.StatusServiceUnavailable, provRec.Code)

		// /api/status -> 200 with subsystems.monarch_configured=false
		stRec := httptest.NewRecorder()
		server.Router().ServeHTTP(stRec, newLoopbackRequest(http.MethodGet, "/api/status", nil))
		require.Equal(t, http.StatusOK, stRec.Code)
		var st dto.StatusResponse
		require.NoError(t, json.NewDecoder(stRec.Body).Decode(&st))
		assert.True(t, st.Subsystems.StorageOK)
		assert.False(t, st.Subsystems.MonarchConfigured)
		assert.False(t, st.Subsystems.LLMConfigured)
		assert.False(t, st.Subsystems.SyncAvailable)
	})

	t.Run("lazy MonarchProvider activates /api/categories and /api/status without restarting server", func(t *testing.T) {
		var connected atomic.Bool
		liveClient, err := monarch.NewClient(&monarch.ClientOptions{
			BaseURL: "https://monarch.test",
			Cookie:  "session_id=test",
			HTTPClient: &http.Client{
				Transport: testRoundTripper(func(*http.Request) (*http.Response, error) {
					body := `{"data":{"categories":[{"id":"c1","name":"Groceries","isDisabled":false,"group":{"id":"g1","name":"Food","type":"expense"}}]}}`
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(bytes.NewBufferString(body)),
					}, nil
				}),
			},
		})
		require.NoError(t, err)

		repo := storage.NewMockRepository()
		srv := api.NewServer(
			api.DefaultConfig(),
			repo,
			nil,
			slog.New(slog.DiscardHandler),
			api.WithAppConfig(&config.Config{}),
			api.WithMonarchProvider(func() (*monarch.Client, error) {
				if !connected.Load() {
					return nil, clients.ErrMissingMonarchCookie()
				}
				return liveClient, nil
			}),
		)

		// Before connect: 503 on categories, monarch_configured=false on status.
		rec1 := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec1, newLoopbackRequest(http.MethodGet, "/api/categories", nil))
		assert.Equal(t, http.StatusServiceUnavailable, rec1.Code)

		st1 := httptest.NewRecorder()
		srv.Router().ServeHTTP(st1, newLoopbackRequest(http.MethodGet, "/api/status", nil))
		var statusBefore dto.StatusResponse
		require.NoError(t, json.NewDecoder(st1.Body).Decode(&statusBefore))
		assert.False(t, statusBefore.Subsystems.MonarchConfigured)

		// Connect Monarch at runtime without restarting Server.
		connected.Store(true)

		rec2 := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec2, newLoopbackRequest(http.MethodGet, "/api/categories", nil))
		require.Equal(t, http.StatusOK, rec2.Code)
		var cats dto.CategoryListResponse
		require.NoError(t, json.NewDecoder(rec2.Body).Decode(&cats))
		assert.Equal(t, 1, cats.TotalCount)
		assert.Equal(t, 1, cats.EligibleCount)

		st2 := httptest.NewRecorder()
		srv.Router().ServeHTTP(st2, newLoopbackRequest(http.MethodGet, "/api/status", nil))
		var statusAfter dto.StatusResponse
		require.NoError(t, json.NewDecoder(st2.Body).Decode(&statusAfter))
		assert.True(t, statusAfter.Subsystems.MonarchConfigured)
	})

	t.Run("WithMonarchProvider serves categories from provided client", func(t *testing.T) {
		staticClient, err := monarch.NewClient(&monarch.ClientOptions{
			BaseURL: "https://monarch.test",
			Cookie:  "session_id=test",
			HTTPClient: &http.Client{
				Transport: testRoundTripper(func(*http.Request) (*http.Response, error) {
					body := `{"data":{"categories":[{"id":"c1","name":"Groceries","isDisabled":false}]}}`
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(bytes.NewBufferString(body)),
					}, nil
				}),
			},
		})
		require.NoError(t, err)

		srv := api.NewServer(
			api.DefaultConfig(),
			storage.NewMockRepository(),
			nil,
			slog.New(slog.DiscardHandler),
			api.WithMonarchProvider(func() (*monarch.Client, error) { return staticClient, nil }),
		)
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, newLoopbackRequest(http.MethodGet, "/api/categories", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		var cats dto.CategoryListResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&cats))
		assert.Equal(t, 1, cats.TotalCount)
	})

	t.Run("unmatched routes are always mounted, return 503 with nil repo, and enforce CSRF on POST", func(t *testing.T) {
		nilRepoSrv := api.NewServer(api.DefaultConfig(), nil, nil, slog.New(slog.DiscardHandler))
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/api/unmatched"},
			{http.MethodPost, "/api/unmatched/ORD-1/dismiss"},
			{http.MethodPost, "/api/unmatched/clear"},
		} {
			req := newLoopbackRequest(tc.method, tc.path, nil)
			if tc.method == http.MethodPost {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			nilRepoSrv.Router().ServeHTTP(rec, req)
			assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "%s %s", tc.method, tc.path)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code, "%s %s", tc.method, tc.path)
		}

		// Cross-origin POST is rejected with 403 by CORS/CSRF middleware before reaching the handler.
		srv, _ := newTestServer(t)
		evilReq := newLoopbackRequest(http.MethodPost, "/api/unmatched/clear", bytes.NewBufferString(`{"older_than_days":0}`))
		evilReq.Header.Set("Origin", "https://evil.example")
		evilReq.Header.Set("Content-Type", "application/json")
		evilRec := httptest.NewRecorder()
		srv.Router().ServeHTTP(evilRec, evilReq)
		assert.Equal(t, http.StatusForbidden, evilRec.Code)
	})

	t.Run("offline undo snapshots returns 200 without Monarch while undo plan, undo apply, and learn return 503", func(t *testing.T) {
		srv, repo := newTestServer(t) // nil Monarch provider and client
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
			OrderID:       "ORD-OFFLINE",
			Provider:      "costco",
			TransactionID: "TXN-OFF-1",
			Status:        "success",
			ProcessedAt:   time.Now().UTC(),
		}))
		require.NoError(t, repo.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID:              "ORD-OFFLINE",
			TransactionID:        "TXN-OFF-1",
			Role:                 storage.SnapshotRoleMatched,
			OriginalAmount:       -25.00,
			OriginalMerchantName: "COSTCO",
			OriginalCategoryID:   "cat-1",
			CapturedAt:           time.Now().UTC(),
		}))

		// GET /api/undo/snapshots/{orderId} succeeds 200 offline.
		snapRec := httptest.NewRecorder()
		srv.Router().ServeHTTP(snapRec, newLoopbackRequest(http.MethodGet, "/api/undo/snapshots/ORD-OFFLINE", nil))
		require.Equal(t, http.StatusOK, snapRec.Code)
		var snapResp dto.UndoSnapshotsResponse
		require.NoError(t, json.NewDecoder(snapRec.Body).Decode(&snapResp))
		assert.Equal(t, "ORD-OFFLINE", snapResp.OrderID)
		assert.True(t, snapResp.HasSnapshots)
		assert.Len(t, snapResp.Snapshots, 1)

		// GET /api/undo/plan, POST /api/undo, POST /api/learn return 503 service_unavailable.
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/api/undo/plan?order_id=ORD-OFFLINE", ""},
			{http.MethodPost, "/api/undo", `{"order_id":"ORD-OFFLINE"}`},
			{http.MethodPost, "/api/learn", `{}`},
		} {
			var body io.Reader
			if tc.body != "" {
				body = bytes.NewBufferString(tc.body)
			}
			req := newLoopbackRequest(tc.method, tc.path, body)
			if tc.method == http.MethodPost {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "%s %s", tc.method, tc.path)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code, "%s %s", tc.method, tc.path)
		}
	})

	t.Run("cache routes are always mounted, return 503 with nil repo, and enforce CSRF on DELETE/POST", func(t *testing.T) {
		nilRepoSrv := api.NewServer(api.DefaultConfig(), nil, nil, slog.New(slog.DiscardHandler))
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/api/cache"},
			{http.MethodDelete, "/api/cache?key=milk"},
			{http.MethodPost, "/api/cache/clear"},
			{http.MethodGet, "/api/cache/suggest-rules"},
		} {
			req := newLoopbackRequest(tc.method, tc.path, nil)
			if tc.method == http.MethodPost {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			nilRepoSrv.Router().ServeHTTP(rec, req)
			assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "%s %s", tc.method, tc.path)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code, "%s %s", tc.method, tc.path)
		}

		srv, _ := newTestServer(t)
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodDelete, "/api/cache?key=milk", ""},
			{http.MethodPost, "/api/cache/clear", `{}`},
		} {
			var body io.Reader
			if tc.body != "" {
				body = bytes.NewBufferString(tc.body)
			}
			evilReq := newLoopbackRequest(tc.method, tc.path, body)
			evilReq.Header.Set("Origin", "https://evil.example")
			if tc.method == http.MethodPost {
				evilReq.Header.Set("Content-Type", "application/json")
			}
			evilRec := httptest.NewRecorder()
			srv.Router().ServeHTTP(evilRec, evilReq)
			assert.Equal(t, http.StatusForbidden, evilRec.Code, "%s %s", tc.method, tc.path)
		}
	})

	t.Run("owners routes are always mounted, enforce SameSite/CSRF and non-loopback 403 mutation guard", func(t *testing.T) {
		srv, _ := newTestServer(t)

		// Without WithOwnersService, all three routes return 503 (not 404).
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/api/owners"},
			{http.MethodPut, "/api/owners/walmart"},
			{http.MethodDelete, "/api/owners/walmart"},
		} {
			req := newLoopbackRequest(tc.method, tc.path, nil)
			if tc.method == http.MethodPut {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "%s %s", tc.method, tc.path)
		}

		// Cross-origin GET, PUT, and DELETE /api/owners* are rejected with 403 by CORS/SameSite admission.
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/api/owners"},
			{http.MethodPut, "/api/owners/walmart"},
			{http.MethodDelete, "/api/owners/walmart"},
		} {
			evilReq := newLoopbackRequest(tc.method, tc.path, nil)
			evilReq.Header.Set("Origin", "https://evil.example")
			if tc.method == http.MethodPut {
				evilReq.Header.Set("Content-Type", "application/json")
			}
			evilRec := httptest.NewRecorder()
			srv.Router().ServeHTTP(evilRec, evilReq)
			assert.Equal(t, http.StatusForbidden, evilRec.Code, "%s %s", tc.method, tc.path)
		}

		// Non-loopback bind (0.0.0.0) rejects PUT and DELETE /api/owners/walmart with 403 without modifying owners.yaml.
		ownersPath := t.TempDir() + "/owners.yaml"
		_, err := config.UpdateAndMergeOwnersInFile(&config.Config{}, ownersPath, []config.OwnerUpdate{
			{Provider: "walmart", Owner: "Erick"},
		})
		require.NoError(t, err)
		ownersSvc, err := owners.NewService(&config.Config{}, ownersPath, nil)
		require.NoError(t, err)

		remoteCfg := api.DefaultConfig()
		remoteCfg.Host = "0.0.0.0"
		remoteCfg.AllowInsecureRemote = true
		remoteSrv := api.NewServer(
			remoteCfg,
			storage.NewMockRepository(),
			nil,
			slog.New(slog.DiscardHandler),
			api.WithOwnersService(ownersSvc),
		)

		putReq := httptest.NewRequest(http.MethodPut, "/api/owners/walmart", bytes.NewBufferString(`{"owner":"Shared"}`))
		putReq.Header.Set("Content-Type", "application/json")
		putRec := httptest.NewRecorder()
		remoteSrv.Router().ServeHTTP(putRec, putReq)
		assert.Equal(t, http.StatusForbidden, putRec.Code)

		delReq := httptest.NewRequest(http.MethodDelete, "/api/owners/walmart", nil)
		delRec := httptest.NewRecorder()
		remoteSrv.Router().ServeHTTP(delRec, delReq)
		assert.Equal(t, http.StatusForbidden, delRec.Code)

		assert.Equal(t, "Erick", ownersSvc.ResolveTargetOwner("walmart", "", false), "non-loopback 403 must not modify owners.yaml")
	})
}

func TestServer_PercentEncodedPathParams(t *testing.T) {
	const refundID = "homedepot-refund:WN123456"
	const literalPctID = "ORD%201"
	const encodedTxnID = "monarch-txn:123"

	repo := storage.NewMockRepository()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{refundID, literalPctID} {
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
			OrderID:       id,
			Provider:      "homedepot",
			OrderDate:     now,
			ProcessedAt:   now,
			TransactionID: "txn-" + id,
			Status:        "success",
		}))
	}
	require.NoError(t, repo.SaveLedger(&storage.OrderLedger{
		OrderID:       refundID,
		Provider:      "homedepot",
		FetchedAt:     now,
		LedgerState:   storage.LedgerStateCharged,
		LedgerVersion: 1,
		TotalCharged:  42.00,
		ChargeCount:   1,
	}))
	require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:    refundID,
		Provider:   "homedepot",
		OrderDate:  now.AddDate(0, 0, -7),
		OrderTotal: 42.00,
	}))

	var gotTxnID string
	stubMonarch, err := monarch.NewClient(&monarch.ClientOptions{
		BaseURL: "https://monarch.test",
		Cookie:  "session_id=test",
		HTTPClient: &http.Client{
			Transport: testRoundTripper(func(r *http.Request) (*http.Response, error) {
				var gqlReq struct {
					Variables struct {
						ID string `json:"id"`
					} `json:"variables"`
				}
				_ = json.NewDecoder(r.Body).Decode(&gqlReq)
				gotTxnID = gqlReq.Variables.ID
				body, _ := json.Marshal(map[string]any{
					"data": map[string]any{
						"getTransaction": map[string]any{
							"id":        gqlReq.Variables.ID,
							"date":      "2026-12-20",
							"amount":    -42.00,
							"plaidName": "HOME DEPOT",
						},
					},
				})
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(body)),
				}, nil
			}),
		},
	})
	require.NoError(t, err)

	srv := api.NewServer(
		api.DefaultConfig(),
		repo,
		nil,
		slog.New(slog.DiscardHandler),
		api.WithMonarchProvider(func() (*monarch.Client, error) { return stubMonarch, nil }),
	)

	cases := []struct {
		name        string
		method      string
		validPath   string
		invalidBase string
		invalidRaw  string
		body        string
		check       func(t *testing.T, rec *httptest.ResponseRecorder)
	}{
		{
			name:        "GET /api/orders/{id}",
			method:      http.MethodGet,
			validPath:   "/api/orders/homedepot-refund%3AWN123456",
			invalidBase: "/api/orders/ORD-1",
			invalidRaw:  "/api/orders/%ZZ",
			check: func(t *testing.T, rec *httptest.ResponseRecorder) {
				var resp dto.OrderDetailResponse
				require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
				assert.Equal(t, refundID, resp.OrderID)
			},
		},
		{
			name:        "GET /api/orders/{orderID}/ledger",
			method:      http.MethodGet,
			validPath:   "/api/orders/homedepot-refund%3AWN123456/ledger",
			invalidBase: "/api/orders/ORD-1/ledger",
			invalidRaw:  "/api/orders/%ZZ/ledger",
			check: func(t *testing.T, rec *httptest.ResponseRecorder) {
				var resp dto.LedgerResponse
				require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
				assert.Equal(t, refundID, resp.OrderID)
			},
		},
		{
			name:        "GET /api/orders/{orderID}/ledgers",
			method:      http.MethodGet,
			validPath:   "/api/orders/homedepot-refund%3AWN123456/ledgers",
			invalidBase: "/api/orders/ORD-1/ledgers",
			invalidRaw:  "/api/orders/%ZZ/ledgers",
			check: func(t *testing.T, rec *httptest.ResponseRecorder) {
				var resp dto.LedgerListResponse
				require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
				assert.Equal(t, 1, resp.TotalCount)
				require.Len(t, resp.Ledgers, 1)
				assert.Equal(t, refundID, resp.Ledgers[0].OrderID)
			},
		},
		{
			name:        "GET /api/transactions/{id}",
			method:      http.MethodGet,
			validPath:   "/api/transactions/monarch-txn%3A123",
			invalidBase: "/api/transactions/tx-1",
			invalidRaw:  "/api/transactions/%ZZ",
			check: func(t *testing.T, rec *httptest.ResponseRecorder) {
				var resp dto.TransactionDetailResponse
				require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
				assert.Equal(t, encodedTxnID, gotTxnID)
				assert.Equal(t, encodedTxnID, resp.ID)
			},
		},
		{
			name:        "GET /api/undo/snapshots/{orderId}",
			method:      http.MethodGet,
			validPath:   "/api/undo/snapshots/homedepot-refund%3AWN123456",
			invalidBase: "/api/undo/snapshots/ORD-1",
			invalidRaw:  "/api/undo/snapshots/%ZZ",
			check: func(t *testing.T, rec *httptest.ResponseRecorder) {
				var resp dto.UndoSnapshotsResponse
				require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
				assert.Equal(t, refundID, resp.OrderID)
			},
		},
		{
			name:        "POST /api/unmatched/{orderId}/dismiss",
			method:      http.MethodPost,
			validPath:   "/api/unmatched/homedepot-refund%3AWN123456/dismiss",
			invalidBase: "/api/unmatched/ORD-1/dismiss",
			invalidRaw:  "/api/unmatched/%ZZ/dismiss",
			body:        `{"reason":"store credit"}`,
			check: func(t *testing.T, rec *httptest.ResponseRecorder) {
				var resp dto.DismissUnmatchedResponse
				require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
				assert.Equal(t, refundID, resp.OrderID)
				assert.True(t, resp.Dismissed)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/decodes encoded id", func(t *testing.T) {
			var body io.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			}
			req := newLoopbackRequest(tc.method, tc.validPath, body)
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			tc.check(t, rec)
		})

		t.Run(tc.name+"/rejects malformed escape", func(t *testing.T) {
			var body io.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			}
			req := newLoopbackRequest(tc.method, tc.invalidBase, body)
			req.URL.RawPath = tc.invalidRaw
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, req)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code)
			assert.Contains(t, apiErr.Message, "encoding")
		})
	}

	t.Run("GET /api/orders/{id} does not double-decode literal percent sequence", func(t *testing.T) {
		req := newLoopbackRequest(http.MethodGet, "/api/orders/ORD%25201", nil)
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp dto.OrderDetailResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, literalPctID, resp.OrderID)
	})
}

func TestServer_NilRepoReturns503(t *testing.T) {
	srv := api.NewServer(api.DefaultConfig(), nil, nil, slog.New(slog.DiscardHandler))

	for _, path := range []string{
		"/api/orders",
		"/api/orders/ORD-1",
		"/api/items/search?q=milk",
		"/api/items/search",
		"/api/runs",
		"/api/runs/1",
		"/api/stats",
		"/api/ledgers",
		"/api/ledgers/1",
		"/api/orders/ORD-1/ledger",
		"/api/orders/ORD-1/ledgers",
	} {
		t.Run("GET "+path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, newLoopbackRequest(http.MethodGet, path, nil))
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
			assert.Equal(t, "storage is not configured", apiErr.Message)
		})
	}
}
