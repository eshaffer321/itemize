package handlers_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/api/handlers"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

func TestStatsHandler_Get(t *testing.T) {
	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		h := handlers.NewStatsHandler(nil)
		req := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
		rec := httptest.NewRecorder()
		h.Get(rec, req)

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
		assert.Equal(t, "storage is not configured", apiErr.Message)
	})

	t.Run("empty repository returns non-nil empty provider_stats", func(t *testing.T) {
		repo := storage.NewMockRepository()
		h := handlers.NewStatsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
		rec := httptest.NewRecorder()
		h.Get(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)

		var raw map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		psRaw, ok := raw["provider_stats"].([]any)
		require.True(t, ok, "provider_stats must serialize as JSON array, not null")
		assert.Empty(t, psRaw)

		var resp dto.StatsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, 30, resp.WindowDays)
		assert.Empty(t, resp.ProviderStats)
	})

	t.Run("windowing, status buckets, sorted providers, and deterministic JSON", func(t *testing.T) {
		repo := storage.NewMockRepository()
		now := time.Now().UTC()

		records := []*storage.ProcessingRecord{
			{
				OrderID: "old-amz", Provider: "Amazon", TransactionID: "tx-1",
				Status: "success", DryRun: false, OrderTotal: 100.00, SplitCount: 2,
				OrderDate: now.AddDate(0, 0, -45), ProcessedAt: now.AddDate(0, 0, -45),
			},
			{
				OrderID: "new-amz", Provider: "amazon", TransactionID: "tx-2",
				Status: "success", DryRun: false, OrderTotal: 50.00, SplitCount: 3,
				OrderDate: now.AddDate(0, 0, -1), ProcessedAt: now.AddDate(0, 0, -1),
			},
			{
				OrderID: "new-costco", Provider: "Costco", TransactionID: "tx-3",
				Status: "provisional", DryRun: false, OrderTotal: 80.00, SplitCount: 4,
				OrderDate: now.AddDate(0, 0, -3), ProcessedAt: now.AddDate(0, 0, -3),
			},
			{
				OrderID: "new-target", Provider: "Target", TransactionID: "tx-4",
				Status: "failed", DryRun: false, OrderTotal: 99.00, SplitCount: 5,
				OrderDate: now.AddDate(0, 0, -4), ProcessedAt: now.AddDate(0, 0, -4),
			},
			{
				OrderID: "new-walmart-1", Provider: "walmart", TransactionID: "tx-5",
				Status: "pending", DryRun: false, OrderTotal: 25.00, SplitCount: 1,
				OrderDate: now.AddDate(0, 0, -5), ProcessedAt: now.AddDate(0, 0, -5),
			},
			{
				OrderID: "new-walmart-2", Provider: "Walmart", TransactionID: "tx-6",
				Status: "reverted", DryRun: false, OrderTotal: 60.00, SplitCount: 2,
				OrderDate: now.AddDate(0, 0, -6), ProcessedAt: now.AddDate(0, 0, -6),
			},
			{
				OrderID: "new-hd", Provider: "homedepot", TransactionID: "tx-7",
				Status: "skipped", DryRun: false, OrderTotal: 15.00, SplitCount: 1,
				OrderDate: now.AddDate(0, 0, -7), ProcessedAt: now.AddDate(0, 0, -7),
			},
			{
				OrderID: "dry-1", Provider: "Amazon", TransactionID: "tx-8",
				Status: "success", DryRun: true, OrderTotal: 500.00, SplitCount: 9,
				OrderDate: now.AddDate(0, 0, -1), ProcessedAt: now.AddDate(0, 0, -1),
			},
		}
		for _, r := range records {
			require.NoError(t, repo.SaveRecord(r))
		}

		h := handlers.NewStatsHandler(repo)

		// Default (30 days) & 25 consecutive calls byte-identical
		var firstBody string
		for i := 0; i < 25; i++ {
			req := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
			rec := httptest.NewRecorder()
			h.Get(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)
			if i == 0 {
				firstBody = rec.Body.String()
			} else {
				assert.Equal(t, firstBody, rec.Body.String(), "call %d differed", i)
			}
		}

		var resp30 dto.StatsResponse
		require.NoError(t, json.Unmarshal([]byte(firstBody), &resp30))
		assert.Equal(t, 30, resp30.WindowDays)
		assert.Equal(t, 6, resp30.TotalProcessed)
		assert.Equal(t, 1, resp30.SuccessCount)
		assert.Equal(t, 1, resp30.ProvisionalCount)
		assert.Equal(t, 1, resp30.FailedCount)
		assert.Equal(t, 1, resp30.PendingCount)
		assert.Equal(t, 1, resp30.RevertedCount)
		assert.Equal(t, 1, resp30.SkippedCount)
		assert.Equal(t, 0, resp30.OtherCount)
		assert.Equal(t, 1, resp30.DryRunCount)
		assert.InDelta(t, 130.0, resp30.TotalAmount, 1e-6)
		assert.InDelta(t, 65.0, resp30.AverageOrderAmount, 1e-6)
		assert.Equal(t, 7, resp30.TotalSplits)
		require.Len(t, resp30.ProviderStats, 5)
		assert.Equal(t, []string{"amazon", "costco", "homedepot", "target", "walmart"}, []string{
			resp30.ProviderStats[0].Provider,
			resp30.ProviderStats[1].Provider,
			resp30.ProviderStats[2].Provider,
			resp30.ProviderStats[3].Provider,
			resp30.ProviderStats[4].Provider,
		})
		assert.Equal(t, 1, resp30.ProviderStats[1].ProvisionalCount)

		// days_back=0 (all time)
		reqAll := httptest.NewRequest(http.MethodGet, "/api/stats?days_back=0", nil)
		recAll := httptest.NewRecorder()
		h.Get(recAll, reqAll)
		require.Equal(t, http.StatusOK, recAll.Code)

		var respAll dto.StatsResponse
		require.NoError(t, json.Unmarshal(recAll.Body.Bytes(), &respAll))
		assert.Equal(t, 0, respAll.WindowDays)
		assert.Equal(t, 7, respAll.TotalProcessed)
		assert.Equal(t, 2, respAll.SuccessCount)
		assert.InDelta(t, 230.0, respAll.TotalAmount, 1e-6)

		// days_back=2
		req2 := httptest.NewRequest(http.MethodGet, "/api/stats?days_back=2", nil)
		rec2 := httptest.NewRecorder()
		h.Get(rec2, req2)
		require.Equal(t, http.StatusOK, rec2.Code)
		var resp2 dto.StatsResponse
		require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &resp2))
		assert.Equal(t, 2, resp2.WindowDays)
		assert.Equal(t, 1, resp2.TotalProcessed)
		assert.Equal(t, 1, resp2.SuccessCount)
		assert.Equal(t, 1, resp2.DryRunCount)
		assert.InDelta(t, 50.0, resp2.TotalAmount, 1e-6)
		assert.Equal(t, 3, resp2.TotalSplits)

		// huge days_back does not overflow cutoff
		reqHuge := httptest.NewRequest(http.MethodGet, "/api/stats?days_back=9223372036854775807", nil)
		recHuge := httptest.NewRecorder()
		h.Get(recHuge, reqHuge)
		require.Equal(t, http.StatusOK, recHuge.Code)
		var respHuge dto.StatsResponse
		require.NoError(t, json.Unmarshal(recHuge.Body.Bytes(), &respHuge))
		assert.Equal(t, 7, respHuge.TotalProcessed)
	})

	t.Run("unknown status increments OtherCount with zero financial totals", func(t *testing.T) {
		repo := storage.NewMockRepository()
		now := time.Now().UTC()
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
			OrderID: "unk-1", Provider: "amazon", TransactionID: "tx-unk",
			Status: "mystery", DryRun: false, OrderTotal: 42.00, SplitCount: 2,
			OrderDate: now, ProcessedAt: now,
		}))
		h := handlers.NewStatsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
		rec := httptest.NewRecorder()
		h.Get(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var resp dto.StatsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, 1, resp.TotalProcessed)
		assert.Equal(t, 1, resp.OtherCount)
		assert.Equal(t, 0.0, resp.TotalAmount)
		assert.Equal(t, 0.0, resp.AverageOrderAmount)
		assert.Equal(t, 0, resp.TotalSplits)
	})

	t.Run("invalid days_back returns 400 Bad Request", func(t *testing.T) {
		repo := storage.NewMockRepository()
		h := handlers.NewStatsHandler(repo)

		for _, q := range []string{"-1", "abc", "1.5"} {
			req := httptest.NewRequest(http.MethodGet, "/api/stats?days_back="+q, nil)
			rec := httptest.NewRecorder()
			h.Get(rec, req)

			assert.Equal(t, http.StatusBadRequest, rec.Code, q)
			var errResp dto.APIError
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
			assert.Equal(t, dto.ErrCodeBadRequest, errResp.Code)
		}
	})

	t.Run("repository error returns 500 Internal Server Error", func(t *testing.T) {
		repo := storage.NewMockRepository()
		repo.GetStatsErr = errors.New("db unavailable")
		h := handlers.NewStatsHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
		rec := httptest.NewRecorder()
		h.Get(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		var errResp dto.APIError
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
		assert.Equal(t, dto.ErrCodeInternalError, errResp.Code)
	})
}
