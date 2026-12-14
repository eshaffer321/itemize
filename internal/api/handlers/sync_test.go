package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/service"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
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
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		h.StartSync(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		badAcct := bytes.NewBufferString(`{"provider":"amazon","account":"../bad","dry_run":true}`)
		req2 := httptest.NewRequest(http.MethodPost, "/api/sync", badAcct)
		req2.Header.Set("Content-Type", "application/json")
		rec2 := httptest.NewRecorder()
		h.StartSync(rec2, req2)
		assert.Equal(t, http.StatusBadRequest, rec2.Code)
	})

	t.Run("accepts account on amazon and returns it in start and status responses", func(t *testing.T) {
		body := bytes.NewBufferString(`{"provider":"amazon","account":"wife","dry_run":true,"lookback_days":7}`)
		req := httptest.NewRequest(http.MethodPost, "/api/sync", body)
		req.Header.Set("Content-Type", "application/json")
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

func withJobIDParam(req *http.Request, jobID string) *http.Request {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("jobId", jobID)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

func TestSyncHandler_ContentTypeEnforcement(t *testing.T) {
	factoryCalled := make(chan struct{}, 1)
	svc := service.NewSyncService(&config.Config{}, nil, nil, nil, map[string]service.ProviderFactory{
		"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			select {
			case factoryCalled <- struct{}{}:
			default:
			}
			return nil, errors.New("intentional test stop")
		},
	})
	h := NewSyncHandler(svc)

	t.Run("rejects non-JSON Content-Type with 415 and never starts sync", func(t *testing.T) {
		for _, ct := range []string{
			"",
			"text/plain",
			"text/plain; charset=utf-8",
			"application/x-www-form-urlencoded",
			"multipart/form-data; boundary=abc",
			";;;",
		} {
			t.Run("content_type="+ct, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
				if ct != "" {
					req.Header.Set("Content-Type", ct)
				}
				rec := httptest.NewRecorder()

				h.StartSync(rec, req)

				assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
				var apiErr dto.APIError
				require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
				assert.Equal(t, dto.ErrCodeUnsupportedMediaType, apiErr.Code)
				assert.Empty(t, svc.ListAllSyncJobs(), "rejected request must not start a sync job")
			})
		}

		select {
		case <-factoryCalled:
			t.Fatal("provider factory must not be called for non-JSON requests")
		default:
		}
	})

	t.Run("accepts application/json with charset parameter", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		rec := httptest.NewRecorder()

		h.StartSync(rec, req)

		require.Equal(t, http.StatusAccepted, rec.Code)
		var resp dto.StartSyncResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, "walmart", resp.Provider)

		<-factoryCalled
		require.Eventually(t, func() bool {
			j, err := svc.GetSyncJob(resp.JobID)
			return err == nil && j.Status == service.StatusFailed
		}, time.Second, 10*time.Millisecond)
	})
}

func TestSyncHandler_ErrorStatusCodes(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	svc := service.NewSyncService(&config.Config{}, nil, nil, nil, map[string]service.ProviderFactory{
		"walmart": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil, errors.New("intentional test stop")
		},
	})
	h := NewSyncHandler(svc)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	t.Run("StartSync returns 400 Bad Request for malformed JSON, empty provider, and unknown provider", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			body        string
			wantMessage string
		}{
			{name: "malformed JSON", body: `{not-json`, wantMessage: "invalid request body"},
			{name: "empty provider", body: `{"provider":"   "}`, wantMessage: "provider is required"},
			{name: "unknown provider", body: `{"provider":"unknown","dry_run":true}`, wantMessage: "invalid provider"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(tc.body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()

				h.StartSync(rec, req)

				assert.Equal(t, http.StatusBadRequest, rec.Code)
				var apiErr dto.APIError
				require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
				assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code)
				assert.Contains(t, apiErr.Message, tc.wantMessage)
			})
		}
	})

	t.Run("GetSyncStatus and CancelSync return 400 for empty job ID and 404 for missing job ID", func(t *testing.T) {
		emptyGetReq := httptest.NewRequest(http.MethodGet, "/api/sync/", nil)
		emptyGetRec := httptest.NewRecorder()
		h.GetSyncStatus(emptyGetRec, emptyGetReq)
		assert.Equal(t, http.StatusBadRequest, emptyGetRec.Code)

		missingGetReq := withJobIDParam(httptest.NewRequest(http.MethodGet, "/api/sync/does-not-exist", nil), "does-not-exist")
		missingGetRec := httptest.NewRecorder()
		h.GetSyncStatus(missingGetRec, missingGetReq)
		assert.Equal(t, http.StatusNotFound, missingGetRec.Code)
		var getErr dto.APIError
		require.NoError(t, json.NewDecoder(missingGetRec.Body).Decode(&getErr))
		assert.Equal(t, dto.ErrCodeNotFound, getErr.Code)

		emptyDelReq := httptest.NewRequest(http.MethodDelete, "/api/sync/", nil)
		emptyDelRec := httptest.NewRecorder()
		h.CancelSync(emptyDelRec, emptyDelReq)
		assert.Equal(t, http.StatusBadRequest, emptyDelRec.Code)

		req := withJobIDParam(httptest.NewRequest(http.MethodDelete, "/api/sync/does-not-exist", nil), "does-not-exist")
		rec := httptest.NewRecorder()

		h.CancelSync(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeNotFound, apiErr.Code)
	})

	t.Run("StartSync returns 409 on active lock conflict and CancelSync returns 200 then 409 on terminal state", func(t *testing.T) {
		// Start first job and wait until worker holds provider lock.
		req1 := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
		req1.Header.Set("Content-Type", "application/json")
		rec1 := httptest.NewRecorder()
		h.StartSync(rec1, req1)
		require.Equal(t, http.StatusAccepted, rec1.Code)

		var startResp dto.StartSyncResponse
		require.NoError(t, json.NewDecoder(rec1.Body).Decode(&startResp))
		<-started

		// Second concurrent start for same provider must return 409 sync_conflict.
		req2 := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
		req2.Header.Set("Content-Type", "application/json")
		rec2 := httptest.NewRecorder()
		h.StartSync(rec2, req2)
		assert.Equal(t, http.StatusConflict, rec2.Code)
		var conflictErr dto.APIError
		require.NoError(t, json.NewDecoder(rec2.Body).Decode(&conflictErr))
		assert.Equal(t, "sync_conflict", conflictErr.Code)

		// Cancel running job returns 200 OK.
		cancelReq := withJobIDParam(httptest.NewRequest(http.MethodDelete, "/api/sync/"+startResp.JobID, nil), startResp.JobID)
		cancelRec := httptest.NewRecorder()
		h.CancelSync(cancelRec, cancelReq)
		assert.Equal(t, http.StatusOK, cancelRec.Code)

		// Cancelling an already-cancelled job returns 409 cancel_failed.
		cancelReq2 := withJobIDParam(httptest.NewRequest(http.MethodDelete, "/api/sync/"+startResp.JobID, nil), startResp.JobID)
		cancelRec2 := httptest.NewRecorder()
		h.CancelSync(cancelRec2, cancelReq2)
		assert.Equal(t, http.StatusConflict, cancelRec2.Code)
		var cancelErr dto.APIError
		require.NoError(t, json.NewDecoder(cancelRec2.Body).Decode(&cancelErr))
		assert.Equal(t, "cancel_failed", cancelErr.Code)

		// Wait until worker releases the provider lock before test returns.
		require.Eventually(t, func() bool {
			return len(svc.ListActiveSyncJobs()) == 0
		}, time.Second, 10*time.Millisecond)
	})
}

func TestSyncHandler_CrossProcessLockConflictReturns409AndAllowsDryRun(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "monarch_sync.db")
	started := make(chan struct{}, 2)
	svc := service.NewSyncService(&config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
	}, nil, nil, nil, map[string]service.ProviderFactory{
		"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			started <- struct{}{}
			return nil, errors.New("intentional test stop")
		},
	})
	h := NewSyncHandler(svc)

	externalLock, err := procguard.TryAcquire(dbPath, "walmart")
	require.NoError(t, err)
	defer externalLock.Release()

	// Live sync fails fast with 409 sync_conflict naming the external holder.
	liveReq := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart","dry_run":false}`))
	liveReq.Header.Set("Content-Type", "application/json")
	liveRec := httptest.NewRecorder()
	h.StartSync(liveRec, liveReq)
	require.Equal(t, http.StatusConflict, liveRec.Code)

	var conflictErr dto.APIError
	require.NoError(t, json.NewDecoder(liveRec.Body).Decode(&conflictErr))
	assert.Equal(t, "sync_conflict", conflictErr.Code)
	assert.Contains(t, conflictErr.Message, "walmart")

	// Dry-run sync is not blocked by the external live database lock.
	dryReq := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
	dryReq.Header.Set("Content-Type", "application/json")
	dryRec := httptest.NewRecorder()
	h.StartSync(dryRec, dryReq)
	require.Equal(t, http.StatusAccepted, dryRec.Code)
	<-started
	require.Eventually(t, func() bool {
		return len(svc.ListActiveSyncJobs()) == 0
	}, time.Second, 10*time.Millisecond)

	// Once the external lock is released, live sync succeeds.
	externalLock.Release()
	require.Eventually(t, func() bool {
		req := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart","dry_run":false}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.StartSync(rec, req)
		return rec.Code == http.StatusAccepted
	}, time.Second, 10*time.Millisecond)
	<-started
	require.Eventually(t, func() bool {
		return len(svc.ListActiveSyncJobs()) == 0
	}, time.Second, 10*time.Millisecond)
}

func TestSyncHandler_RequestValidationHardening(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	svc := service.NewSyncService(&config.Config{}, nil, nil, nil, map[string]service.ProviderFactory{
		"walmart": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil, errors.New("intentional test stop")
		},
		"costco": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			return nil, errors.New("intentional test stop")
		},
	})
	h := NewSyncHandler(svc)
	t.Cleanup(func() { close(release) })

	t.Run("rejects unknown fields, trailing tokens, empty body, and nil body with 400", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			nilB bool
		}{
			{name: "nil body", nilB: true},
			{name: "empty body", body: ``},
			{name: "unknown field", body: `{"provider":"costco","days":7}`},
			{name: "second JSON object", body: `{"provider":"costco"}{"extra":1}`},
			{name: "trailing null", body: `{"provider":"costco"} null`},
			{name: "trailing junk", body: `{"provider":"costco"} junk`},
			{name: "negative lookback_days", body: `{"provider":"costco","lookback_days":-1}`},
			{name: "excessive lookback_days", body: `{"provider":"costco","lookback_days":366}`},
			{name: "negative max_orders", body: `{"provider":"costco","max_orders":-5}`},
			{name: "excessive max_orders", body: `{"provider":"costco","max_orders":1001}`},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var req *http.Request
				if tc.nilB {
					req = httptest.NewRequest(http.MethodPost, "/api/sync", nil)
					req.Body = nil
				} else {
					req = httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(tc.body))
				}
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()

				h.StartSync(rec, req)

				assert.Equal(t, http.StatusBadRequest, rec.Code)
				var apiErr dto.APIError
				require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
				assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code)
			})
		}
	})

	t.Run("rejects oversized body and oversized trailing payload with 413", func(t *testing.T) {
		large := `{"provider":"costco","order_id":"` + string(bytes.Repeat([]byte("a"), 2<<20)) + `"}`
		req := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(large))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.StartSync(rec, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, "payload_too_large", apiErr.Code)

		trailing := `{"provider":"costco"}` + string(bytes.Repeat([]byte(" "), (64<<10)+10))
		req2 := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(trailing))
		req2.Header.Set("Content-Type", "application/json")
		rec2 := httptest.NewRecorder()
		h.StartSync(rec2, req2)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec2.Code)
		var apiErr2 dto.APIError
		require.NoError(t, json.NewDecoder(rec2.Body).Decode(&apiErr2))
		assert.Equal(t, "payload_too_large", apiErr2.Code)
	})

	t.Run("normalizes provider case and shares lock key", func(t *testing.T) {
		req1 := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"Walmart","dry_run":true}`))
		req1.Header.Set("Content-Type", "application/json")
		rec1 := httptest.NewRecorder()
		h.StartSync(rec1, req1)
		require.Equal(t, http.StatusAccepted, rec1.Code)

		var resp dto.StartSyncResponse
		require.NoError(t, json.NewDecoder(rec1.Body).Decode(&resp))
		assert.Equal(t, "walmart", resp.Provider)
		<-started

		req2 := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
		req2.Header.Set("Content-Type", "application/json")
		rec2 := httptest.NewRecorder()
		h.StartSync(rec2, req2)
		assert.Equal(t, http.StatusConflict, rec2.Code)
	})
}

func TestSyncHandler_ListActiveAndAllSyncs(t *testing.T) {
	t.Run("empty lists return [] not null", func(t *testing.T) {
		svc := service.NewSyncService(&config.Config{}, nil, nil, nil, map[string]service.ProviderFactory{})
		h := NewSyncHandler(svc)

		activeRec := httptest.NewRecorder()
		h.ListActiveSyncs(activeRec, httptest.NewRequest(http.MethodGet, "/api/sync/active", nil))
		require.Equal(t, http.StatusOK, activeRec.Code)
		assert.Contains(t, activeRec.Body.String(), `"jobs":[]`)

		allRec := httptest.NewRecorder()
		h.ListAllSyncs(allRec, httptest.NewRequest(http.MethodGet, "/api/sync", nil))
		require.Equal(t, http.StatusOK, allRec.Code)
		assert.Contains(t, allRec.Body.String(), `"jobs":[]`)
	})

	t.Run("lists active vs failed jobs with CompletedAt and Error projection", func(t *testing.T) {
		walmartStarted := make(chan struct{}, 1)
		releaseWalmart := make(chan struct{})
		svc := service.NewSyncService(&config.Config{}, nil, nil, nil, map[string]service.ProviderFactory{
			"walmart": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				walmartStarted <- struct{}{}
				select {
				case <-releaseWalmart:
				case <-ctx.Done():
				}
				return nil, errors.New("walmart stopped")
			},
			"costco": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				return nil, errors.New("costco boom")
			},
		})
		h := NewSyncHandler(svc)
		t.Cleanup(func() {
			select {
			case <-releaseWalmart:
			default:
				close(releaseWalmart)
			}
		})

		costcoID, err := svc.StartSync(context.Background(), service.SyncRequest{Provider: "costco", DryRun: true})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			j, err := svc.GetSyncJob(costcoID)
			return err == nil && j.Status == service.StatusFailed
		}, time.Second, 10*time.Millisecond)

		walmartID, err := svc.StartSync(context.Background(), service.SyncRequest{Provider: "walmart", DryRun: true})
		require.NoError(t, err)
		<-walmartStarted

		activeRec := httptest.NewRecorder()
		h.ListActiveSyncs(activeRec, httptest.NewRequest(http.MethodGet, "/api/sync/active", nil))
		require.Equal(t, http.StatusOK, activeRec.Code)
		var activeResp dto.ActiveSyncsResponse
		require.NoError(t, json.NewDecoder(activeRec.Body).Decode(&activeResp))
		assert.Equal(t, 1, activeResp.Count)
		require.Len(t, activeResp.Jobs, 1)
		assert.Equal(t, walmartID, activeResp.Jobs[0].JobID)
		assert.Nil(t, activeResp.Jobs[0].CompletedAt)

		allRec := httptest.NewRecorder()
		h.ListAllSyncs(allRec, httptest.NewRequest(http.MethodGet, "/api/sync", nil))
		require.Equal(t, http.StatusOK, allRec.Code)
		var allResp dto.AllSyncsResponse
		require.NoError(t, json.NewDecoder(allRec.Body).Decode(&allResp))
		assert.Equal(t, 2, allResp.Count)
		require.Len(t, allResp.Jobs, 2)

		byID := make(map[string]dto.SyncJobResponse, len(allResp.Jobs))
		for _, j := range allResp.Jobs {
			byID[j.JobID] = j
		}
		assert.Contains(t, byID, walmartID)
		require.Contains(t, byID, costcoID)
		assert.NotNil(t, byID[costcoID].CompletedAt)
		require.NotNil(t, byID[costcoID].Error)
		assert.Contains(t, *byID[costcoID].Error, "costco boom")

		close(releaseWalmart)
		require.Eventually(t, func() bool {
			return len(svc.ListActiveSyncJobs()) == 0
		}, time.Second, 10*time.Millisecond)
	})
}

func TestSyncHandler_DefaultAccountResolution(t *testing.T) {
	t.Run("target without account returns default in StartSyncResponse and SyncJobResponse", func(t *testing.T) {
		gotAccount := make(chan string, 1)
		svc := service.NewSyncService(&config.Config{}, nil, nil, nil, map[string]service.ProviderFactory{
			"target": func(_ context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
				gotAccount <- account
				return nil, errors.New("intentional test stop")
			},
		})
		h := NewSyncHandler(svc)

		req := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"target","dry_run":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.StartSync(rec, req)
		require.Equal(t, http.StatusAccepted, rec.Code)

		var startResp dto.StartSyncResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&startResp))
		assert.Equal(t, "default", startResp.Account)
		assert.Equal(t, "default", <-gotAccount)

		require.Eventually(t, func() bool {
			j, err := svc.GetSyncJob(startResp.JobID)
			return err == nil && j.Status == service.StatusFailed
		}, time.Second, 10*time.Millisecond)

		statusReq := withJobIDParam(httptest.NewRequest(http.MethodGet, "/api/sync/"+startResp.JobID, nil), startResp.JobID)
		statusRec := httptest.NewRecorder()
		h.GetSyncStatus(statusRec, statusReq)
		require.Equal(t, http.StatusOK, statusRec.Code)

		var jobResp dto.SyncJobResponse
		require.NoError(t, json.NewDecoder(statusRec.Body).Decode(&jobResp))
		assert.Equal(t, startResp.Account, jobResp.Account)
	})

	t.Run("amazon with configured AccountName returns configured account in StartSyncResponse", func(t *testing.T) {
		gotAccount := make(chan string, 1)
		cfg := &config.Config{}
		cfg.Providers.Amazon.AccountName = "wife"
		svc := service.NewSyncService(cfg, nil, nil, nil, map[string]service.ProviderFactory{
			"amazon": func(_ context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
				gotAccount <- account
				return nil, errors.New("intentional test stop")
			},
		})
		h := NewSyncHandler(svc)

		req := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"amazon","dry_run":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.StartSync(rec, req)
		require.Equal(t, http.StatusAccepted, rec.Code)

		var startResp dto.StartSyncResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&startResp))
		assert.Equal(t, "wife", startResp.Account)
		assert.Equal(t, "wife", <-gotAccount)

		require.Eventually(t, func() bool {
			j, err := svc.GetSyncJob(startResp.JobID)
			return err == nil && j.Status == service.StatusFailed
		}, time.Second, 10*time.Millisecond)
	})
}

func TestSyncHandler_StartSync_ServiceShuttingDownReturns503(t *testing.T) {
	t.Run("after Shutdown completes", func(t *testing.T) {
		svc := service.NewSyncService(&config.Config{}, nil, nil, nil, map[string]service.ProviderFactory{
			"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				return nil, errors.New("should not run")
			},
		})
		require.NoError(t, svc.Shutdown(context.Background()))

		h := NewSyncHandler(svc)
		req := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		h.StartSync(rec, req)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)

		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, "service_unavailable", apiErr.Code)
	})

	t.Run("while same-provider worker is still draining during Shutdown", func(t *testing.T) {
		started := make(chan struct{}, 1)
		sawCancel := make(chan struct{}, 1)
		release := make(chan struct{})

		svc := service.NewSyncService(&config.Config{}, nil, nil, nil, map[string]service.ProviderFactory{
			"walmart": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				started <- struct{}{}
				<-ctx.Done()
				close(sawCancel)
				<-release
				return nil, ctx.Err()
			},
		})
		h := NewSyncHandler(svc)

		_, err := svc.StartSync(context.Background(), service.SyncRequest{Provider: "walmart", DryRun: true})
		require.NoError(t, err)
		<-started

		shutdownDone := make(chan error, 1)
		go func() {
			shutdownDone <- svc.Shutdown(context.Background())
		}()

		<-sawCancel
		req := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"walmart","dry_run":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		h.StartSync(rec, req)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)

		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, "service_unavailable", apiErr.Code)

		close(release)
		require.NoError(t, <-shutdownDone)
	})
}
