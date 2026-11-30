package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/service"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

func TestSyncHandler_StartAndStatusWithAccount(t *testing.T) {
	gotAccount := make(chan string, 1)
	svc := service.NewSyncService(&config.Config{}, nil, nil, nil, map[string]service.ProviderFactory{
		"amazon": func(_ context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
			gotAccount <- account
			return nil, errors.New("intentional test stop")
		},
		"costco": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			return nil, errors.New("intentional test stop")
		},
	})
	h := NewSyncHandler(svc)

	t.Run("rejects account on costco or invalid account name with 400 Bad Request", func(t *testing.T) {
		body := bytes.NewBufferString(`{"provider":"costco","account":"wife","dry_run":true}`)
		req := httptest.NewRequest(http.MethodPost, "/api/sync", body)
		rec := httptest.NewRecorder()

		h.StartSync(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		badAcct := bytes.NewBufferString(`{"provider":"amazon","account":"../bad","dry_run":true}`)
		req2 := httptest.NewRequest(http.MethodPost, "/api/sync", badAcct)
		rec2 := httptest.NewRecorder()
		h.StartSync(rec2, req2)
		assert.Equal(t, http.StatusBadRequest, rec2.Code)
	})

	t.Run("accepts account on amazon and returns it in start and status responses", func(t *testing.T) {
		body := bytes.NewBufferString(`{"provider":"amazon","account":"wife","dry_run":true,"lookback_days":7}`)
		req := httptest.NewRequest(http.MethodPost, "/api/sync", body)
		rec := httptest.NewRecorder()

		h.StartSync(rec, req)
		require.Equal(t, http.StatusAccepted, rec.Code)

		var startResp dto.StartSyncResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&startResp))
		assert.Equal(t, "amazon", startResp.Provider)
		assert.Equal(t, "wife", startResp.Account)
		assert.NotEmpty(t, startResp.JobID)
		assert.Equal(t, "wife", <-gotAccount)

		require.Eventually(t, func() bool {
			j, err := svc.GetSyncJob(startResp.JobID)
			return err == nil && j.Status == service.StatusFailed
		}, time.Second, 10*time.Millisecond)

		statusReq := httptest.NewRequest(http.MethodGet, "/api/sync/"+startResp.JobID, nil)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("jobId", startResp.JobID)
		statusReq = statusReq.WithContext(context.WithValue(statusReq.Context(), chi.RouteCtxKey, rctx))
		statusRec := httptest.NewRecorder()

		h.GetSyncStatus(statusRec, statusReq)
		require.Equal(t, http.StatusOK, statusRec.Code)

		var jobResp dto.SyncJobResponse
		require.NoError(t, json.NewDecoder(statusRec.Body).Decode(&jobResp))
		assert.Equal(t, "amazon", jobResp.Provider)
		assert.Equal(t, "wife", jobResp.Account)
	})
}
