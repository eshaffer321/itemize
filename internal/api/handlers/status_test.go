package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

type failingStatusRepo struct {
	storage.Repository
	listSyncRunsErr error
}

func (f *failingStatusRepo) ListSyncRuns(filters storage.SyncRunFilters) (*storage.SyncRunListResult, error) {
	if f.listSyncRunsErr != nil {
		return nil, f.listSyncRunsErr
	}
	return f.Repository.ListSyncRuns(filters)
}

func TestStatusHandler_Get(t *testing.T) {
	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		h := NewStatusHandler(nil, nil, nil, nil, false, false, nil)
		rec := httptest.NewRecorder()
		h.Get(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
	})

	t.Run("rejects negative and non-integer days with 400", func(t *testing.T) {
		h := NewStatusHandler(storage.NewMockRepository(), nil, nil, nil, false, false, nil)
		for _, raw := range []string{"-1", "-30", "abc", "1.5"} {
			rec := httptest.NewRecorder()
			h.Get(rec, httptest.NewRequest(http.MethodGet, "/api/status?days="+raw, nil))
			assert.Equal(t, http.StatusBadRequest, rec.Code, "days=%s", raw)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code)
		}
	})

	t.Run("returns 500 when storage query fails", func(t *testing.T) {
		repo := &failingStatusRepo{
			Repository:      storage.NewMockRepository(),
			listSyncRunsErr: errors.New("sqlite locked"),
		}
		h := NewStatusHandler(repo, nil, nil, nil, false, false, nil)
		rec := httptest.NewRecorder()
		h.Get(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeInternalError, apiErr.Code)
	})

	t.Run("returns 200 with empty arrays, clamped days, and unconfigured subsystems", func(t *testing.T) {
		repo := storage.NewMockRepository()
		h := NewStatusHandler(
			repo,
			&config.Config{},
			nil,
			func() (*monarch.Client, error) { return nil, clients.ErrMissingMonarchCookie() },
			false,
			false,
			nil,
		)

		rec := httptest.NewRecorder()
		h.Get(rec, httptest.NewRequest(http.MethodGet, "/api/status?days=9999", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		var raw map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		_, hasProvider := raw["provider"]
		assert.False(t, hasProvider, "empty provider should be omitted")
		assert.NotNil(t, raw["last_runs"])
		assert.NotNil(t, raw["pending_orders"])
		assert.NotNil(t, raw["provisional_orders"])
		assert.NotNil(t, raw["failed_orders"])

		var resp dto.StatusResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, 3650, resp.Days)
		assert.Equal(t, dto.StatusSubsystemsResponse{
			StorageOK:         true,
			MonarchConfigured: false,
			LLMConfigured:     false,
			SyncAvailable:     false,
		}, resp.Subsystems)
	})

	t.Run("aggregates runs, orders, unmatched counts, UTC timestamps, and offline subsystem checks", func(t *testing.T) {
		repo := storage.NewMockRepository()
		now := time.Now().UTC().Truncate(time.Second)
		mst := time.FixedZone("MST", -7*3600)
		processedMST := now.Add(-1 * time.Hour).In(mst)

		runID, err := repo.StartSyncRun("Home Depot", 14, true)
		require.NoError(t, err)
		require.NoError(t, repo.CompleteSyncRun(runID, 3, 2, 0, 1))

		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
			OrderID:      "HD-PEND",
			Provider:     "homedepot",
			OrderDate:    now.AddDate(0, 0, -1),
			ProcessedAt:  processedMST,
			OrderTotal:   34.50,
			Status:       "pending",
			ErrorMessage: "awaiting charge",
		}))
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
			OrderID:       "HD-PROV",
			Provider:      "homedepot",
			OrderDate:     now.AddDate(0, 0, -2),
			ProcessedAt:   processedMST,
			OrderTotal:    88.00,
			Status:        "provisional",
			TransactionID: "txn-1",
		}))
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
			OrderID:      "WM-FAIL",
			Provider:     "walmart",
			OrderDate:    now.AddDate(0, 0, -2),
			ProcessedAt:  processedMST,
			OrderTotal:   19.99,
			Status:       "failed",
			ErrorMessage: "session_id=leaksecret failed",
		}))
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "HD-UNM-FRESH",
			Provider:   "homedepot",
			OrderDate:  now.AddDate(0, 0, -1),
			OrderTotal: 15.00,
			Reason:     "bank lag",
		}))
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "HD-UNM-STALE",
			Provider:   "homedepot",
			OrderDate:  now.AddDate(0, 0, -9),
			OrderTotal: 55.00,
			Reason:     "no match",
		}))

		llmCheckedOffline := false
		monarchCheckedOffline := false
		deps := &doctor.Deps{
			CheckMonarch: func(_ context.Context, _ *config.Config, offline bool) (doctor.MonarchStatus, error) {
				monarchCheckedOffline = offline
				return doctor.MonarchStatus{}, nil
			},
			CheckLLM: func(_ context.Context, _ *config.Config, offline bool) (doctor.LLMStatus, error) {
				llmCheckedOffline = offline
				return doctor.LLMStatus{Provider: "openai", Model: "gpt-6-luna"}, nil
			},
		}

		// No monarchProvider -> falls back to offline doctorDeps.CheckMonarch.
		h := NewStatusHandler(repo, nil, deps, nil, true, false, nil)
		rec := httptest.NewRecorder()
		h.Get(rec, httptest.NewRequest(http.MethodGet, "/api/status?provider=Home+Depot&days=0", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, monarchCheckedOffline)
		assert.True(t, llmCheckedOffline)

		var resp dto.StatusResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, "Home Depot", resp.Provider)
		assert.Equal(t, 0, resp.Days)
		require.Len(t, resp.LastRuns, 1)
		assert.Equal(t, runID, resp.LastRuns[0].RunID)
		assert.Equal(t, dto.StatusCountsResponse{
			Pending:        1,
			Provisional:    1,
			Failed:         0,
			UnmatchedOpen:  2,
			UnmatchedStale: 1,
		}, resp.Counts)
		assert.Equal(t, dto.StatusSubsystemsResponse{
			StorageOK:         true,
			MonarchConfigured: true,
			LLMConfigured:     true,
			SyncAvailable:     true,
		}, resp.Subsystems)
		require.Len(t, resp.PendingOrders, 1)
		assert.Equal(t, processedMST.UTC().Format(time.RFC3339), resp.PendingOrders[0].ProcessedAt)

		// Unfiltered query also sanitizes order error messages.
		recAll := httptest.NewRecorder()
		h.Get(recAll, httptest.NewRequest(http.MethodGet, "/api/status?days=30", nil))
		require.Equal(t, http.StatusOK, recAll.Code)
		assert.NotContains(t, recAll.Body.String(), "leaksecret")
	})

	t.Run("lazy sync readiness requires both Monarch and LLM configured", func(t *testing.T) {
		repo := storage.NewMockRepository()
		llmReady := false
		deps := &doctor.Deps{
			CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (doctor.MonarchStatus, error) {
				return doctor.MonarchStatus{}, nil
			},
			CheckLLM: func(_ context.Context, _ *config.Config, _ bool) (doctor.LLMStatus, error) {
				if !llmReady {
					return doctor.LLMStatus{}, clients.ErrNoLLMConfigured
				}
				return doctor.LLMStatus{Provider: "openrouter"}, nil
			},
		}
		h := NewStatusHandler(repo, nil, deps, nil, true, true, nil)

		rec1 := httptest.NewRecorder()
		h.Get(rec1, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		require.Equal(t, http.StatusOK, rec1.Code)
		var resp1 dto.StatusResponse
		require.NoError(t, json.NewDecoder(rec1.Body).Decode(&resp1))
		assert.True(t, resp1.Subsystems.MonarchConfigured)
		assert.False(t, resp1.Subsystems.LLMConfigured)
		assert.False(t, resp1.Subsystems.SyncAvailable)

		llmReady = true
		rec2 := httptest.NewRecorder()
		h.Get(rec2, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		require.Equal(t, http.StatusOK, rec2.Code)
		var resp2 dto.StatusResponse
		require.NoError(t, json.NewDecoder(rec2.Body).Decode(&resp2))
		assert.True(t, resp2.Subsystems.LLMConfigured)
		assert.True(t, resp2.Subsystems.SyncAvailable)

		// Invalid categorizer regex rule keeps sync_available false even when Monarch and LLM are ready.
		badRuleCfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				Rules: []config.CategorizationRule{{Regex: "[", Category: "Pets"}},
			},
		}
		hBadRule := NewStatusHandler(repo, badRuleCfg, deps, nil, true, true, nil)
		recBadRule := httptest.NewRecorder()
		hBadRule.Get(recBadRule, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		require.Equal(t, http.StatusOK, recBadRule.Code)
		var respBadRule dto.StatusResponse
		require.NoError(t, json.NewDecoder(recBadRule.Body).Decode(&respBadRule))
		assert.True(t, respBadRule.Subsystems.MonarchConfigured)
		assert.True(t, respBadRule.Subsystems.LLMConfigured)
		assert.False(t, respBadRule.Subsystems.SyncAvailable)

		// Out-of-range review_threshold also keeps sync_available false.
		badThresh := 1.5
		badThreshCfg := &config.Config{
			Categorizer: config.CategorizerConfig{ReviewThreshold: &badThresh},
		}
		hBadThresh := NewStatusHandler(repo, badThreshCfg, deps, nil, true, true, nil)
		recBadThresh := httptest.NewRecorder()
		hBadThresh.Get(recBadThresh, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		require.Equal(t, http.StatusOK, recBadThresh.Code)
		var respBadThresh dto.StatusResponse
		require.NoError(t, json.NewDecoder(recBadThresh.Body).Decode(&respBadThresh))
		assert.False(t, respBadThresh.Subsystems.SyncAvailable)

		// Live effectiveCfg overrides static cfg when checking sync rule validity.
		liveCfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				Rules: []config.CategorizationRule{{Exact: "milk", Category: "Groceries"}},
			},
		}
		hLive := NewStatusHandler(repo, badRuleCfg, deps, nil, true, true, func() *config.Config { return liveCfg })
		recLive := httptest.NewRecorder()
		hLive.Get(recLive, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		require.Equal(t, http.StatusOK, recLive.Code)
		var respLive dto.StatusResponse
		require.NoError(t, json.NewDecoder(recLive.Body).Decode(&respLive))
		assert.True(t, respLive.Subsystems.SyncAvailable)
	})
}
