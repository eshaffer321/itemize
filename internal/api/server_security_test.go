package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/api"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/service"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/infrastructure/telemetry"
)

const testAPIToken = "test-token-0123456789abcdef"

var corsAllowHeaders = []string{
	"Access-Control-Allow-Origin", "Access-Control-Allow-Methods",
	"Access-Control-Allow-Headers", "Access-Control-Allow-Credentials",
}

func serveRouter(srv *api.Server, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	return rec
}

func TestServer_DNSRebindingGuard(t *testing.T) {
	var calls atomic.Int32
	repo := storage.NewMockRepository()
	logger := slog.New(slog.DiscardHandler)
	svc := service.NewSyncService(&config.Config{}, nil, repo, logger, map[string]service.ProviderFactory{
		"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			calls.Add(1)
			return nil, errors.New("should not run")
		},
	})
	cfg := api.DefaultConfig()
	cfg.Port = 8080
	srv := api.NewServer(cfg, repo, svc, logger)

	assertForbiddenHost := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		assert.Equal(t, http.StatusForbidden, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeForbidden, apiErr.Code)
		assert.Equal(t, "host header not allowed", apiErr.Message)
	}

	t.Run("GET /api/orders with rebound Host is 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
		req.Host = "evil.example:8080"
		assertForbiddenHost(t, serveRouter(srv, req))
	})

	t.Run("GET /health with rebound Host is 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		req.Host = "evil.example:8080"
		assertForbiddenHost(t, serveRouter(srv, req))
	})

	t.Run("POST /api/sync with same-origin Origin but rebound Host is 403 and starts no job", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
		req.Host = "evil.example:8080"
		req.Header.Set("Origin", "http://127.0.0.1:8080")
		req.Header.Set("Content-Type", "application/json")
		assertForbiddenHost(t, serveRouter(srv, req))
		assert.Equal(t, int32(0), calls.Load())
		assert.Empty(t, svc.ListAllSyncJobs())
	})

	t.Run("OPTIONS with rebound Host is 403 without CORS headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/api/orders", nil)
		req.Host = "evil.example:8080"
		req.Header.Set("Origin", "http://localhost:3000")
		rec := serveRouter(srv, req)
		assertForbiddenHost(t, rec)
		assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
	})

	for _, host := range []string{"localhost:8080", "127.0.0.1:8080", "[::1]:8080", "[::1]", "localhost:54321"} {
		t.Run("loopback Host "+host+" is admitted", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
			req.Host = host
			assert.Equal(t, http.StatusOK, serveRouter(srv, req).Code)
		})
	}

	t.Run("guard is inactive on non-loopback binds (Tailscale/LAN Host headers)", func(t *testing.T) {
		remote := api.NewServer(api.Config{Host: "100.64.1.2", Port: 8080, BearerToken: testAPIToken}, storage.NewMockRepository(), nil, logger)
		for _, host := range []string{"100.64.1.2:8080", "host.ts.net:8080"} {
			req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
			req.Host = host
			req.Header.Set("Authorization", "Bearer "+testAPIToken)
			assert.Equal(t, http.StatusOK, serveRouter(remote, req).Code, host)
		}
	})
}

func TestServer_CORSRouteAwarePreflightAndVary(t *testing.T) {
	srv, _ := newTestServer(t) // nil syncService: /api/sync is unmounted

	t.Run("GET with allowlisted Origin emits ACAO and Vary: Origin", func(t *testing.T) {
		req := newLoopbackRequest(http.MethodGet, "/api/orders", nil)
		req.Header.Set("Origin", "http://localhost:5173")
		rec := serveRouter(srv, req)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "http://localhost:5173", rec.Header().Get("Access-Control-Allow-Origin"))
		assert.Contains(t, rec.Header().Values("Vary"), "Origin")
	})

	for _, path := range []string{"/does-not-exist", "/api/sync"} {
		t.Run("OPTIONS "+path+" is 404 JSON without CORS allow headers", func(t *testing.T) {
			req := newLoopbackRequest(http.MethodOptions, path, nil)
			req.Header.Set("Origin", "http://localhost:3000")
			req.Header.Set("Access-Control-Request-Method", http.MethodPost)
			rec := serveRouter(srv, req)
			assert.Equal(t, http.StatusNotFound, rec.Code)
			for _, h := range corsAllowHeaders {
				assert.Empty(t, rec.Header().Get(h), h)
			}
		})
	}

	t.Run("OPTIONS on a parameterized route is recognized as an existing route", func(t *testing.T) {
		req := newLoopbackRequest(http.MethodOptions, "/api/orders/ORDER-123", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		rec := serveRouter(srv, req)
		assert.Equal(t, http.StatusNoContent, rec.Code)
		assert.Equal(t, "http://localhost:3000", rec.Header().Get("Access-Control-Allow-Origin"))
	})

	t.Run("custom configured origins replace defaults", func(t *testing.T) {
		cfg := api.DefaultConfig()
		cfg.AllowedOrigins = []string{"TAURI://localhost", "https://ui.tailnet.ts.net:443"}
		custom := api.NewServer(cfg, storage.NewMockRepository(), nil, slog.New(slog.DiscardHandler))

		for origin, want := range map[string]string{
			"tauri://localhost":         "tauri://localhost",
			"https://ui.tailnet.ts.net": "https://ui.tailnet.ts.net",
			"http://localhost:3000":     "",
		} {
			req := newLoopbackRequest(http.MethodGet, "/api/orders", nil)
			req.Header.Set("Origin", origin)
			assert.Equal(t, want, serveRouter(custom, req).Header().Get("Access-Control-Allow-Origin"), origin)
		}
	})

	t.Run("invalid configured origins fail closed in the router", func(t *testing.T) {
		cfg := api.DefaultConfig()
		cfg.AllowedOrigins = []string{"http://localhost:3000", "*"}
		bad := api.NewServer(cfg, storage.NewMockRepository(), nil, slog.New(slog.DiscardHandler))
		req := newLoopbackRequest(http.MethodGet, "/api/orders", nil)
		req.Header.Set("Origin", "http://localhost:3000")
		assert.Empty(t, serveRouter(bad, req).Header().Get("Access-Control-Allow-Origin"))
	})
}

func TestServer_BearerAuthRemoteBrowserFlow(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var hookCalls atomic.Int32
	cfg := api.Config{
		Host:              "0.0.0.0",
		Port:              8080,
		AllowedOrigins:    []string{"https://ui.tailnet.ts.net"},
		BearerToken:       testAPIToken,
		OnFirstAPIRequest: func(string) { hookCalls.Add(1) },
	}
	srv := api.NewServer(cfg, storage.NewMockRepository(), nil, logger)
	const origin = "https://ui.tailnet.ts.net"

	t.Run("preflight needs no token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/api/orders", nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", http.MethodGet)
		req.Header.Set("Access-Control-Request-Headers", "authorization")
		rec := serveRouter(srv, req)
		assert.Equal(t, http.StatusNoContent, rec.Code)
		assert.Equal(t, origin, rec.Header().Get("Access-Control-Allow-Origin"))
		assert.Contains(t, rec.Header().Values("Vary"), "Origin")
		assert.Contains(t, rec.Header().Get("Access-Control-Allow-Headers"), "Authorization")
	})

	for name, authz := range map[string]string{"missing": "", "bad": "Bearer wrong-token-0123456789"} {
		t.Run(name+" token is 401 readable by the allowlisted origin and fires no telemetry", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
			req.Header.Set("Origin", origin)
			if authz != "" {
				req.Header.Set("Authorization", authz)
			}
			rec := serveRouter(srv, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code)
			assert.Equal(t, origin, rec.Header().Get("Access-Control-Allow-Origin"))
			assert.Contains(t, rec.Header().Values("Vary"), "Origin")
			assert.Equal(t, `Bearer realm="itemize"`, rec.Header().Get("WWW-Authenticate"))
			assert.Equal(t, int32(0), hookCalls.Load())
		})
	}

	t.Run("OPTIONS on unknown /api route without token is 401, not a CORS 204", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodOptions, "/api/nope", nil)
		req.Header.Set("Origin", origin)
		rec := serveRouter(srv, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
	})

	t.Run("valid token is 200 and fires telemetry once", func(t *testing.T) {
		for i := 0; i < 2; i++ {
			req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
			req.Header.Set("Origin", origin)
			req.Header.Set("Authorization", "Bearer "+testAPIToken)
			assert.Equal(t, http.StatusOK, serveRouter(srv, req).Code)
		}
		assert.Equal(t, int32(1), hookCalls.Load())
	})

	t.Run("health stays unauthenticated", func(t *testing.T) {
		assert.Equal(t, http.StatusOK, serveRouter(srv, httptest.NewRequest(http.MethodGet, "/health", nil)).Code)
	})

	t.Run("token never appears in logs", func(t *testing.T) {
		logBuf.Reset()

		unauthReq := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
		unauthReq.Header.Set("Origin", origin)
		assert.Equal(t, http.StatusUnauthorized, serveRouter(srv, unauthReq).Code)

		authReq := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
		authReq.Header.Set("Origin", origin)
		authReq.Header.Set("Authorization", "Bearer "+testAPIToken)
		assert.Equal(t, http.StatusOK, serveRouter(srv, authReq).Code)

		logs := logBuf.String()
		assert.Contains(t, logs, "status=401")
		assert.Contains(t, logs, "status=200")
		assert.NotContains(t, logs, testAPIToken)
	})
}

func TestServer_ConfigErrorsClassifyAsConfigTelemetry(t *testing.T) {
	insecure := api.Config{Host: "0.0.0.0", Port: 8080}.Validate()
	require.ErrorIs(t, insecure, api.ErrInsecureNonLoopbackBind)
	assert.Equal(t, "config", telemetry.ClassifyErrorKindForProvider(insecure, "serve"))

	invalid := api.Config{Host: "127.0.0.1", AllowedOrigins: []string{"*"}}.Validate()
	require.ErrorIs(t, invalid, api.ErrInvalidConfig)
	assert.Equal(t, "config", telemetry.ClassifyErrorKindForProvider(invalid, "serve"))
}

func TestServer_PutCacheSecurityGuards(t *testing.T) {
	repo := storage.NewMockRepository()
	logger := slog.New(slog.DiscardHandler)
	cfg := api.DefaultConfig()
	cfg.Port = 8080
	cfg.BearerToken = testAPIToken
	srv := api.NewServer(cfg, repo, nil, logger)

	body := `{"item_name":"Kirkland Milk","category_id":"cat_groc","category_name":"Groceries"}`

	t.Run("rejects rebound Host with 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/api/cache", bytes.NewBufferString(body))
		req.Host = "evil.example:8080"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+testAPIToken)
		assert.Equal(t, http.StatusForbidden, serveRouter(srv, req).Code)
	})

	t.Run("rejects disallowed cross-site Origin with 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/api/cache", bytes.NewBufferString(body))
		req.Host = "127.0.0.1:8080"
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+testAPIToken)
		assert.Equal(t, http.StatusForbidden, serveRouter(srv, req).Code)
	})

	t.Run("rejects missing bearer token with 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/api/cache", bytes.NewBufferString(body))
		req.Host = "127.0.0.1:8080"
		req.Header.Set("Origin", "http://127.0.0.1:8080")
		req.Header.Set("Content-Type", "application/json")
		assert.Equal(t, http.StatusUnauthorized, serveRouter(srv, req).Code)
	})

	t.Run("admits valid same-origin authenticated PUT /api/cache and persists user override", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/api/cache", bytes.NewBufferString(body))
		req.Host = "127.0.0.1:8080"
		req.Header.Set("Origin", "http://127.0.0.1:8080")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+testAPIToken)
		rec := serveRouter(srv, req)
		require.Equal(t, http.StatusOK, rec.Code)

		stored, err := repo.PeekCachedCategory("kirkland milk")
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Equal(t, storage.CacheSourceUser, stored.Source)
		assert.Equal(t, "cat_groc", stored.CategoryID)
	})
}
