package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/owners"
	apprules "github.com/eshaffer321/itemize/internal/application/rules"
	"github.com/eshaffer321/itemize/internal/application/service"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

func TestServer_RulesIntegration_SuggestAcceptLiveReloadAndConcurrency(t *testing.T) {
	testenv.Isolate(t)
	t.Setenv("MONARCH_COOKIE", "session_id=live-cookie-secret")
	t.Setenv("OPENAI_API_KEY", "sk-live-secret-key")

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	ownersPath := filepath.Join(dir, "owners.yaml")
	initialYAML := `# Header comment preserved on accept
monarch:
  cookie: "${MONARCH_COOKIE}" # inline cookie comment
openai:
  api_key: "${OPENAI_API_KEY}"
categorizer:
  # Existing rules
  rules:
    - exact: "rotisserie chicken" # inline rule comment
      category: "Groceries"
`
	require.NoError(t, os.WriteFile(cfgPath, []byte(initialYAML), 0600))

	loadedCfg := config.LoadOrEnv_WithPath(cfgPath)
	require.NoError(t, loadedCfg.LoadError)
	require.Equal(t, cfgPath, loadedCfg.ConfigPath)

	rulesSvc, err := apprules.NewService(loadedCfg, "")
	require.NoError(t, err)
	ownersSvc, err := owners.NewService(loadedCfg, ownersPath, func(*config.Config) (targets.Discovery, error) {
		return targets.Discovery{}, nil
	})
	require.NoError(t, err)

	// Seed SQLite cache with confirmed user entries that produce a deterministic suggestion.
	repo := storage.NewMockRepository()
	require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey:     "organic oat milk",
		ItemName:     "Organic Oat Milk",
		CategoryID:   "cat_groc",
		CategoryName: "Groceries",
		Source:       storage.CacheSourceUser,
	}))
	for range 3 {
		_, err = repo.GetCachedCategory("organic oat milk")
		require.NoError(t, err)
	}

	var doctorSeenRuleCount int
	var doctorMu sync.Mutex
	doctorDeps := doctor.Deps{
		CheckStorage: func(_ context.Context, _ *config.Config) (doctor.StorageStatus, error) {
			return doctor.StorageStatus{DatabasePath: ":memory:"}, nil
		},
		CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (doctor.MonarchStatus, error) {
			return doctor.MonarchStatus{}, nil
		},
		CheckLLM: func(_ context.Context, c *config.Config, _ bool) (doctor.LLMStatus, error) {
			doctorMu.Lock()
			doctorSeenRuleCount = len(c.Categorizer.Rules)
			doctorMu.Unlock()
			return doctor.LLMStatus{Provider: "openai", Model: "gpt-6-luna"}, nil
		},
	}

	var syncSeenRuleCount int
	var syncMu sync.Mutex
	syncSvc := service.NewSyncService(
		loadedCfg,
		nil,
		repo,
		slog.New(slog.DiscardHandler),
		map[string]service.ProviderFactory{
			"costco": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				return nil, nil
			},
		},
		service.WithClientFactory(func() (*clients.Clients, error) {
			eff := rulesSvc.ApplyToConfig(ownersSvc.EffectiveConfig())
			syncMu.Lock()
			syncSeenRuleCount = len(eff.Categorizer.Rules)
			syncMu.Unlock()
			return nil, clients.ErrMonarchNotConfigured
		}),
	)

	var firstGroup string
	cfg := DefaultConfig()
	cfg.OnFirstAPIRequest = func(group string) {
		firstGroup = group
	}
	srv := NewServer(
		cfg,
		repo,
		syncSvc,
		slog.New(slog.DiscardHandler),
		WithAppConfig(loadedCfg),
		WithDoctorDeps(doctorDeps),
		WithOwnersService(ownersSvc),
		WithRulesService(rulesSvc),
	)

	ts := httptest.NewServer(srv.Router())
	defer ts.Close()
	client := ts.Client()

	// 1. GET /api/rules shows initial 1 rule and telemetry records route group "rules".
	resp, err := client.Get(ts.URL + "/api/rules")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var listBefore dto.RulesListResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&listBefore))
	_ = resp.Body.Close()
	assert.Equal(t, "rules", firstGroup)
	assert.True(t, listBefore.Valid)
	assert.Equal(t, dto.RulesCountResponse{Total: 1, Exact: 1}, listBefore.Counts)
	require.Len(t, listBefore.Rules, 1)
	assert.Equal(t, "rotisserie chicken", listBefore.Rules[0].Pattern)

	// 2. GET /api/cache/suggest-rules shows "Organic Oat Milk" candidate.
	resp, err = client.Get(ts.URL + "/api/cache/suggest-rules?min_hits=2")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var sugBefore dto.CacheSuggestRulesResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&sugBefore))
	_ = resp.Body.Close()
	require.Len(t, sugBefore.Suggestions, 1)
	assert.Equal(t, "Organic Oat Milk", sugBefore.Suggestions[0].Exact)

	// 3. POST /api/rules accepts the suggested rule -> 201 Created.
	resp, err = client.Post(
		ts.URL+"/api/rules",
		"application/json",
		strings.NewReader(`{"exact":"Organic Oat Milk","category":"Groceries"}`),
	)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var created dto.AcceptRuleResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&created))
	_ = resp.Body.Close()
	assert.Equal(t, 2, created.Rule.Index)
	assert.Equal(t, dto.RuleMatchTypeExact, created.Rule.MatchType)
	assert.Equal(t, "Organic Oat Milk", created.Rule.Pattern)
	assert.Equal(t, dto.RulesCountResponse{Total: 2, Exact: 2}, created.Counts)

	// 4. Verify on-disk config.yaml preserves comments and literal ${MONARCH_COOKIE} / ${OPENAI_API_KEY}.
	onDiskBytes, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	onDisk := string(onDiskBytes)
	assert.Contains(t, onDisk, "# Header comment preserved on accept")
	assert.Contains(t, onDisk, "# inline cookie comment")
	assert.Contains(t, onDisk, "# inline rule comment")
	assert.Contains(t, onDisk, `"${MONARCH_COOKIE}"`)
	assert.Contains(t, onDisk, `"${OPENAI_API_KEY}"`)
	assert.NotContains(t, onDisk, "live-cookie-secret")
	assert.NotContains(t, onDisk, "sk-live-secret-key")

	// 5. GET /api/rules now shows 2 rules in order.
	resp, err = client.Get(ts.URL + "/api/rules")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var listAfter dto.RulesListResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&listAfter))
	_ = resp.Body.Close()
	require.Len(t, listAfter.Rules, 2)
	assert.Equal(t, "rotisserie chicken", listAfter.Rules[0].Pattern)
	assert.Equal(t, "Organic Oat Milk", listAfter.Rules[1].Pattern)

	// 6. GET /api/cache/suggest-rules immediately drops the accepted rule without restart.
	resp, err = client.Get(ts.URL + "/api/cache/suggest-rules?min_hits=2")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var sugAfter dto.CacheSuggestRulesResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&sugAfter))
	_ = resp.Body.Close()
	assert.Empty(t, sugAfter.Suggestions)

	// 7. GET /api/doctor sees the live 2-rule snapshot.
	resp, err = client.Get(ts.URL + "/api/doctor?offline=true")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	doctorMu.Lock()
	assert.Equal(t, 2, doctorSeenRuleCount)
	doctorMu.Unlock()

	// 8. Duplicate POST /api/rules returns 409 without duplicating on disk.
	resp, err = client.Post(
		ts.URL+"/api/rules",
		"application/json",
		strings.NewReader(`{"exact":"organic oat milk","category":"Groceries"}`),
	)
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	// 9. Concurrent POST /api/rules + GET /api/rules + GET /api/status + POST /api/sync passes under -race.
	var wg sync.WaitGroup
	const workers = 5
	errCh := make(chan error, workers*4)
	for i := range workers {
		wg.Add(4)
		go func(idx int) {
			defer wg.Done()
			r, postErr := client.Post(
				ts.URL+"/api/rules",
				"application/json",
				strings.NewReader(`{"contains":"batch-item-`+strconv.Itoa(idx)+`","category":"Groceries"}`),
			)
			if postErr != nil {
				errCh <- postErr
				return
			}
			defer func() { _ = r.Body.Close() }()
			if r.StatusCode != http.StatusCreated {
				errCh <- assert.AnError
			}
		}(i)
		go func() {
			defer wg.Done()
			r, getErr := client.Get(ts.URL + "/api/rules")
			if getErr != nil {
				errCh <- getErr
				return
			}
			defer func() { _ = r.Body.Close() }()
			if r.StatusCode != http.StatusOK {
				errCh <- assert.AnError
			}
		}()
		go func() {
			defer wg.Done()
			r, getErr := client.Get(ts.URL + "/api/status")
			if getErr != nil {
				errCh <- getErr
				return
			}
			defer func() { _ = r.Body.Close() }()
			if r.StatusCode != http.StatusOK {
				errCh <- assert.AnError
			}
		}()
		go func() {
			defer wg.Done()
			r, postErr := client.Post(
				ts.URL+"/api/sync",
				"application/json",
				strings.NewReader(`{"provider":"costco","dry_run":true}`),
			)
			if postErr != nil {
				errCh <- postErr
				return
			}
			defer func() { _ = r.Body.Close() }()
			if r.StatusCode != http.StatusServiceUnavailable {
				errCh <- assert.AnError
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		require.NoError(t, e)
	}

	syncMu.Lock()
	assert.GreaterOrEqual(t, syncSeenRuleCount, 2)
	syncMu.Unlock()

	resp, err = client.Get(ts.URL + "/api/rules")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var listFinal dto.RulesListResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&listFinal))
	_ = resp.Body.Close()
	assert.Equal(t, 2+workers, listFinal.Counts.Total)

	// 10. External edit to config.yaml followed by duplicate POST /api/rules -> 409
	// refreshes the live snapshot so GET /api/rules and GET /api/cache/suggest-rules sync immediately.
	require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey:     "almond butter",
		ItemName:     "Almond Butter",
		CategoryID:   "cat_groc",
		CategoryName: "Groceries",
		Source:       storage.CacheSourceUser,
	}))
	for range 3 {
		_, err = repo.GetCachedCategory("almond butter")
		require.NoError(t, err)
	}
	_, err = config.AppendRuleInFile(cfgPath, config.CategorizationRule{
		Exact:    "Almond Butter",
		Category: "Groceries",
	})
	require.NoError(t, err)

	resp, err = client.Post(
		ts.URL+"/api/rules",
		"application/json",
		strings.NewReader(`{"exact":"Almond Butter","category":"Groceries"}`),
	)
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	resp, err = client.Get(ts.URL + "/api/rules")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var listRefreshed dto.RulesListResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&listRefreshed))
	_ = resp.Body.Close()
	assert.Equal(t, 3+workers, listRefreshed.Counts.Total)
	assert.Equal(t, "Almond Butter", listRefreshed.Rules[len(listRefreshed.Rules)-1].Pattern)

	resp, err = client.Get(ts.URL + "/api/cache/suggest-rules?min_hits=2")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var sugRefreshed dto.CacheSuggestRulesResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&sugRefreshed))
	_ = resp.Body.Close()
	assert.Empty(t, sugRefreshed.Suggestions)
}

func TestServer_Rules_NonLoopbackAndCrossSiteEnforcement(t *testing.T) {
	testenv.Isolate(t)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	initial := "categorizer:\n  rules: []\n"
	require.NoError(t, os.WriteFile(cfgPath, []byte(initial), 0600))

	rulesSvc, err := apprules.NewService(config.LoadOrEnv_WithPath(cfgPath), cfgPath)
	require.NoError(t, err)

	// Non-loopback bind (0.0.0.0) with valid bearer token:
	// - Invalid/missing token -> 401 unauthorized
	// - Valid token -> 403 forbidden (AuthLoopback) without touching disk
	remoteCfg := DefaultConfig()
	remoteCfg.Host = "0.0.0.0"
	remoteCfg.BearerToken = validToken
	remoteSrv := NewServer(
		remoteCfg,
		storage.NewMockRepository(),
		nil,
		slog.New(slog.DiscardHandler),
		WithRulesService(rulesSvc),
	)

	for _, tc := range []struct {
		name       string
		method     string
		token      string
		wantStatus int
		wantCode   string
	}{
		{"GET missing token -> 401", http.MethodGet, "", http.StatusUnauthorized, dto.ErrCodeUnauthorized},
		{"POST invalid token -> 401", http.MethodPost, "wrong-token", http.StatusUnauthorized, dto.ErrCodeUnauthorized},
		{"GET valid token on non-loopback -> 403", http.MethodGet, validToken, http.StatusForbidden, dto.ErrCodeForbidden},
		{"POST valid token on non-loopback -> 403", http.MethodPost, validToken, http.StatusForbidden, dto.ErrCodeForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader
			if tc.method == http.MethodPost {
				body = strings.NewReader(`{"exact":"milk","category":"Groceries"}`)
			}
			req := httptest.NewRequest(tc.method, "/api/rules", body)
			req.Host = "127.0.0.1:8080"
			req.RemoteAddr = "127.0.0.1:54321"
			if tc.method == http.MethodPost {
				req.Header.Set("Content-Type", "application/json")
			}
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			rec := httptest.NewRecorder()
			remoteSrv.Router().ServeHTTP(rec, req)

			assert.Equal(t, tc.wantStatus, rec.Code)
			var apiErr dto.APIError
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &apiErr))
			assert.Equal(t, tc.wantCode, apiErr.Code)
		})
	}

	afterRemote, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, initial, string(afterRemote), "rejected non-loopback requests must not touch disk")

	// Loopback bind rejects cross-site Sec-Fetch-Site, disallowed Origin, bad Referer, and non-loopback RemoteAddr.
	loopCfg := DefaultConfig()
	loopCfg.Port = 8085
	loopCfg.AllowedOrigins = []string{"http://localhost:5173"}
	loopSrv := NewServer(
		loopCfg,
		storage.NewMockRepository(),
		nil,
		slog.New(slog.DiscardHandler),
		WithRulesService(rulesSvc),
	)

	for _, tc := range []struct {
		name       string
		method     string
		remoteAddr string
		headers    map[string]string
	}{
		{"GET cross-site Sec-Fetch-Site", http.MethodGet, "127.0.0.1:54321", map[string]string{"Sec-Fetch-Site": "cross-site"}},
		{"POST cross-site Sec-Fetch-Site", http.MethodPost, "127.0.0.1:54321", map[string]string{"Sec-Fetch-Site": "cross-site"}},
		{"GET disallowed Origin", http.MethodGet, "127.0.0.1:54321", map[string]string{"Origin": "https://evil.example"}},
		{"POST disallowed Origin", http.MethodPost, "127.0.0.1:54321", map[string]string{"Origin": "https://evil.example"}},
		{"POST disallowed Referer without Origin", http.MethodPost, "127.0.0.1:54321", map[string]string{"Referer": "https://evil.example/page"}},
		{"GET non-loopback RemoteAddr", http.MethodGet, "10.0.0.5:54321", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader
			if tc.method == http.MethodPost {
				body = strings.NewReader(`{"exact":"milk","category":"Groceries"}`)
			}
			req := httptest.NewRequest(tc.method, "/api/rules", body)
			req.Host = "127.0.0.1:8085"
			req.RemoteAddr = tc.remoteAddr
			if tc.method == http.MethodPost {
				req.Header.Set("Content-Type", "application/json")
			}
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			loopSrv.Router().ServeHTTP(rec, req)
			assert.Equal(t, http.StatusForbidden, rec.Code)
		})
	}
}

func TestServer_Rules_EnvOnlyStartupCreatesHomeConfig(t *testing.T) {
	testenv.Isolate(t)

	loadedCfg := config.LoadOrEnv()
	assert.Empty(t, loadedCfg.ConfigPath)

	rulesSvc, err := apprules.NewService(loadedCfg, "")
	require.NoError(t, err)

	srv := NewServer(
		DefaultConfig(),
		storage.NewMockRepository(),
		nil,
		slog.New(slog.DiscardHandler),
		WithAppConfig(loadedCfg),
		WithRulesService(rulesSvc),
	)
	ts := httptest.NewServer(srv.Router())
	defer ts.Close()

	resp, err := ts.Client().Post(
		ts.URL+"/api/rules",
		"application/json",
		strings.NewReader(`{"contains":"coffee beans","category":"Groceries"}`),
	)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	_ = resp.Body.Close()

	defPath, err := config.DefaultConfigPath()
	require.NoError(t, err)
	info, err := os.Stat(defPath)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
	}
	assert.NoFileExists(t, "config.yaml")

	resp, err = ts.Client().Get(ts.URL + "/api/rules")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var list dto.RulesListResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&list))
	_ = resp.Body.Close()
	require.Len(t, list.Rules, 1)
	assert.Equal(t, "coffee beans", list.Rules[0].Pattern)
}
