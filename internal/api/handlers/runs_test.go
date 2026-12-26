package handlers_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/api/handlers"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

func TestRunsHandler_List(t *testing.T) {
	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		handler := handlers.NewRunsHandler(nil)
		req := httptest.NewRequest(http.MethodGet, "/api/runs", nil)
		rec := httptest.NewRecorder()

		handler.List(rec, req)

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
		assert.Equal(t, "storage is not configured", apiErr.Message)
	})

	t.Run("returns empty list when no runs", func(t *testing.T) {
		repo := storage.NewMockRepository()
		handler := handlers.NewRunsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/runs", nil)
		rec := httptest.NewRecorder()

		handler.List(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.SyncRunListResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Empty(t, response.Runs)
		assert.Equal(t, 0, response.Count)
	})

	t.Run("returns runs from repository", func(t *testing.T) {
		repo := storage.NewMockRepository()

		// Create some sync runs
		runID1, _ := repo.StartSyncRun("walmart", 14, false)
		_ = repo.CompleteSyncRun(runID1, 10, 8, 1, 1)

		runID2, _ := repo.StartSyncRun("costco", 7, true)
		_ = repo.CompleteSyncRun(runID2, 5, 5, 0, 0)

		handler := handlers.NewRunsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/runs", nil)
		rec := httptest.NewRecorder()

		handler.List(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.SyncRunListResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Equal(t, 2, response.Count)
		assert.Len(t, response.Runs, 2)
	})

	t.Run("respects limit parameter", func(t *testing.T) {
		repo := storage.NewMockRepository()

		for i := 0; i < 5; i++ {
			runID, _ := repo.StartSyncRun("walmart", 14, false)
			_ = repo.CompleteSyncRun(runID, 10, 10, 0, 0)
		}

		handler := handlers.NewRunsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/runs?limit=3", nil)
		rec := httptest.NewRecorder()

		handler.List(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.SyncRunListResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Len(t, response.Runs, 3)
		assert.Equal(t, 3, response.Count)
		assert.Equal(t, 5, response.TotalCount)
		assert.Equal(t, 3, response.Limit)
		assert.Equal(t, 0, response.Offset)
	})

	t.Run("filters by normalized provider, tri-state dry_run, and paginates deterministically", func(t *testing.T) {
		repo := storage.NewMockRepository()
		hd1, _ := repo.StartSyncRun("Home Depot", 14, false)
		_, _ = repo.StartSyncRun("Home Depot", 14, true)
		hd2, _ := repo.StartSyncRun("Home Depot", 7, false)
		_, _ = repo.StartSyncRun("Walmart", 14, false)

		handler := handlers.NewRunsHandler(repo)

		// Page 0: live Home Depot runs via normalized provider key.
		rec0 := httptest.NewRecorder()
		handler.List(rec0, httptest.NewRequest(http.MethodGet, "/api/runs?provider=homedepot&dry_run=false&limit=1&offset=0", nil))
		require.Equal(t, http.StatusOK, rec0.Code)
		var resp0 dto.SyncRunListResponse
		require.NoError(t, json.NewDecoder(rec0.Body).Decode(&resp0))
		assert.Equal(t, 2, resp0.TotalCount)
		assert.Equal(t, 1, resp0.Count)
		assert.Equal(t, 1, resp0.Limit)
		assert.Equal(t, 0, resp0.Offset)
		require.Len(t, resp0.Runs, 1)
		assert.Equal(t, hd2, resp0.Runs[0].ID)

		// Page 1: second live Home Depot run.
		rec1 := httptest.NewRecorder()
		handler.List(rec1, httptest.NewRequest(http.MethodGet, "/api/runs?provider=homedepot&dry_run=false&limit=1&offset=1", nil))
		require.Equal(t, http.StatusOK, rec1.Code)
		var resp1 dto.SyncRunListResponse
		require.NoError(t, json.NewDecoder(rec1.Body).Decode(&resp1))
		assert.Equal(t, 2, resp1.TotalCount)
		assert.Equal(t, 1, resp1.Count)
		assert.Equal(t, 1, resp1.Offset)
		require.Len(t, resp1.Runs, 1)
		assert.Equal(t, hd1, resp1.Runs[0].ID)

		// dry_run=true returns only dry-run Home Depot run.
		recDry := httptest.NewRecorder()
		handler.List(recDry, httptest.NewRequest(http.MethodGet, "/api/runs?provider=Home+Depot&dry_run=true", nil))
		require.Equal(t, http.StatusOK, recDry.Code)
		var respDry dto.SyncRunListResponse
		require.NoError(t, json.NewDecoder(recDry.Body).Decode(&respDry))
		assert.Equal(t, 1, respDry.TotalCount)
		require.Len(t, respDry.Runs, 1)
		assert.True(t, respDry.Runs[0].DryRun)

		// Negative offset and excessive limit are clamped.
		recClamp := httptest.NewRecorder()
		handler.List(recClamp, httptest.NewRequest(http.MethodGet, "/api/runs?limit=500&offset=-3", nil))
		require.Equal(t, http.StatusOK, recClamp.Code)
		var respClamp dto.SyncRunListResponse
		require.NoError(t, json.NewDecoder(recClamp.Body).Decode(&respClamp))
		assert.Equal(t, 100, respClamp.Limit)
		assert.Equal(t, 0, respClamp.Offset)
		assert.Equal(t, 4, respClamp.TotalCount)
	})

	t.Run("rejects invalid dry_run query param with 400 Bad Request", func(t *testing.T) {
		handler := handlers.NewRunsHandler(storage.NewMockRepository())
		rec := httptest.NewRecorder()
		handler.List(rec, httptest.NewRequest(http.MethodGet, "/api/runs?dry_run=invalid", nil))

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code)
	})

	t.Run("returns 500 when ListSyncRuns fails", func(t *testing.T) {
		repo := &failingRunsRepo{Repository: storage.NewMockRepository(), err: errors.New("db error")}
		handler := handlers.NewRunsHandler(repo)
		rec := httptest.NewRecorder()
		handler.List(rec, httptest.NewRequest(http.MethodGet, "/api/runs", nil))

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})
}

type failingRunsRepo struct {
	storage.Repository
	err error
}

func (f *failingRunsRepo) ListSyncRuns(storage.SyncRunFilters) (*storage.SyncRunListResult, error) {
	return nil, f.err
}

func TestRunsHandler_Get(t *testing.T) {
	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		handler := handlers.NewRunsHandler(nil)
		req := httptest.NewRequest(http.MethodGet, "/api/runs/1", nil)
		req = req.WithContext(setChiURLParam(req.Context(), "id", "1"))
		rec := httptest.NewRecorder()

		handler.Get(rec, req)

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
		assert.Equal(t, "storage is not configured", apiErr.Message)
	})

	t.Run("returns run by ID", func(t *testing.T) {
		repo := storage.NewMockRepository()
		runID, _ := repo.StartSyncRun("walmart", 14, false)
		_ = repo.CompleteSyncRun(runID, 10, 8, 1, 1)

		handler := handlers.NewRunsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/runs/1", nil)
		req = req.WithContext(setChiURLParam(req.Context(), "id", "1"))
		rec := httptest.NewRecorder()

		handler.Get(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.SyncRunResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Equal(t, int64(1), response.ID)
		assert.Equal(t, "walmart", response.Provider)
		assert.Equal(t, 14, response.LookbackDays)
		assert.Equal(t, 10, response.OrdersFound)
		assert.Equal(t, 8, response.OrdersProcessed)
		assert.Equal(t, "completed", response.Status)
	})

	t.Run("returns 404 for non-existent run", func(t *testing.T) {
		repo := storage.NewMockRepository()
		handler := handlers.NewRunsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/runs/999", nil)
		req = req.WithContext(setChiURLParam(req.Context(), "id", "999"))
		rec := httptest.NewRecorder()

		handler.Get(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)

		var response dto.APIError
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Equal(t, dto.ErrCodeNotFound, response.Code)
	})

	t.Run("returns 400 for invalid ID", func(t *testing.T) {
		repo := storage.NewMockRepository()
		handler := handlers.NewRunsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/runs/invalid", nil)
		req = req.WithContext(setChiURLParam(req.Context(), "id", "invalid"))
		rec := httptest.NewRecorder()

		handler.Get(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})
}
