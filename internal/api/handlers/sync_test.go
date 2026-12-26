package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/service"
	appsync "github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

func TestSyncHandler_StartAndStatusWithAccount(t *testing.T) {
	gotAccount := make(chan string, 1)
	gotCostcoAccount := make(chan string, 1)
	svc := service.NewSyncService(&config.Config{}, nil, nil, nil, map[string]service.ProviderFactory{
		"amazon": func(_ context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
			gotAccount <- account
			return nil, errors.New("intentional test stop")
		},
		"costco": func(_ context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
			gotCostcoAccount <- account
			return nil, errors.New("intentional test stop")
		},
		"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			return nil, errors.New("intentional test stop")
		},
	})
	h := NewSyncHandler(svc)

	t.Run("rejects account on walmart or invalid account name with 400 Bad Request", func(t *testing.T) {
		body := bytes.NewBufferString(`{"provider":"walmart","account":"wife","dry_run":true}`)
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

		badCostcoAcct := bytes.NewBufferString(`{"provider":"costco","account":"../evil","dry_run":true}`)
		req3 := httptest.NewRequest(http.MethodPost, "/api/sync", badCostcoAcct)
		req3.Header.Set("Content-Type", "application/json")
		rec3 := httptest.NewRecorder()
		h.StartSync(rec3, req3)
		assert.Equal(t, http.StatusBadRequest, rec3.Code)
	})

	t.Run("accepts account on costco and forwards it to provider factory", func(t *testing.T) {
		body := bytes.NewBufferString(`{"provider":"costco","account":"partner","dry_run":true,"lookback_days":7}`)
		req := httptest.NewRequest(http.MethodPost, "/api/sync", body)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		h.StartSync(rec, req)
		require.Equal(t, http.StatusAccepted, rec.Code)
		var resp dto.StartSyncResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, "costco", resp.Provider)
		assert.Equal(t, "partner", resp.Account)
		assert.Equal(t, "partner", <-gotCostcoAccount)
	})

	t.Run("two simultaneous costco syncs across accounts hit per-provider 409 conflict", func(t *testing.T) {
		started := make(chan string, 1)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })

		lockSvc := service.NewSyncService(&config.Config{}, nil, nil, nil, map[string]service.ProviderFactory{
			"costco": func(_ context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
				started <- account
				<-release
				return nil, errors.New("intentional test stop")
			},
		})
		lockHandler := NewSyncHandler(lockSvc)

		req1 := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"costco","account":"default","dry_run":true}`))
		req1.Header.Set("Content-Type", "application/json")
		rec1 := httptest.NewRecorder()
		lockHandler.StartSync(rec1, req1)
		require.Equal(t, http.StatusAccepted, rec1.Code)
		assert.Equal(t, "default", <-started)

		req2 := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"costco","account":"partner","dry_run":true}`))
		req2.Header.Set("Content-Type", "application/json")
		rec2 := httptest.NewRecorder()
		lockHandler.StartSync(rec2, req2)
		assert.Equal(t, http.StatusConflict, rec2.Code)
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

func TestSyncHandler_ToSyncResultResponseProjection(t *testing.T) {
	t.Run("nil result stays nil", func(t *testing.T) {
		resp := toSyncJobResponse(&service.SyncJob{
			ID:        "job-nil",
			Provider:  "walmart",
			Status:    service.StatusRunning,
			StartedAt: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC),
		})
		assert.Nil(t, resp.Result)
	})

	t.Run("zero fetch_summary is omitted while empty order_reports serializes as []", func(t *testing.T) {
		resp := toSyncJobResponse(&service.SyncJob{
			ID:        "job-empty",
			Provider:  "walmart",
			Status:    service.StatusCompleted,
			StartedAt: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC),
			Result: &appsync.Result{
				ProcessedCount: 0,
			},
		})
		require.NotNil(t, resp.Result)
		assert.Nil(t, resp.Result.FetchSummary)
		assert.NotNil(t, resp.Result.OrderReports)
		assert.Empty(t, resp.Result.OrderReports)

		raw, err := json.Marshal(resp)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), `"fetch_summary"`)
		assert.Contains(t, string(raw), `"order_reports":[]`)
	})

	t.Run("projects full SyncResultResponse fields with ItemNeedsReview parity and diagnostic sanitization", func(t *testing.T) {
		orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
		job := &service.SyncJob{
			ID:        "job-full",
			Provider:  "amazon",
			Status:    service.StatusCompleted,
			StartedAt: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC),
			Result: &appsync.Result{
				RunID:                42,
				ProcessedCount:       2,
				SkippedCount:         3, // includes pending + unmatched
				PendingCount:         1,
				UnmatchedCount:       1,
				RefundProcessedCount: 1,
				RefundSkippedCount:   2,
				ErrorCount:           1,
				FetchSummary: appsync.FetchSummary{
					OrdersFetched:      6,
					TransactionsCount:  12,
					TotalCategories:    40,
					EligibleCategories: 35,
					Owner:              "Alex",
				},
				Sources: appsync.SourceCounts{
					Rules:         1,
					Cache:         2,
					User:          1,
					LLM:           3,
					Unassigned:    1,
					LowConfidence: 2,
				},
				ReviewThreshold: 0.80,
				OrderReports: []appsync.OrderReport{
					{
						OrderID:                 "ORD-1",
						OrderDate:               orderDate,
						OrderTotal:              50.00,
						Outcome:                 appsync.OutcomeProcessed,
						TransactionID:           "tx-1",
						TransactionAmount:       -50.00,
						MatchedTransactionCount: 1,
						Splits: []appsync.SplitReport{
							{
								CategoryID:   "cat-groc",
								CategoryName: "Groceries",
								Amount:       -50.00,
								Items: []appsync.ItemReport{
									{
										Name:       "Low Conf LLM Item",
										Price:      20.00,
										Quantity:   1,
										Source:     categorizer.SourceLLM,
										Confidence: 0.79,
									},
									{
										Name:        "Confirmed User Cache Item",
										Price:       15.00,
										Quantity:    2,
										Source:      categorizer.SourceCache,
										CacheSource: categorizer.SourceUser,
										Confidence:  0.10,
									},
									{
										Name:              "Unknown Conf LLM Cache Item",
										Price:             15.00,
										Quantity:          1,
										Source:            categorizer.SourceCache,
										CacheSource:       categorizer.SourceLLM,
										ConfidenceUnknown: true,
									},
								},
							},
						},
						Refunds: []appsync.OrderReport{
							{
								OrderID:           "ORD-1-REFUND",
								OrderDate:         orderDate,
								OrderTotal:        10.00,
								Outcome:           appsync.OutcomeRefund,
								TransactionID:     "tx-ref-1",
								TransactionAmount: 10.00,
								Splits: []appsync.SplitReport{
									{
										CategoryID:   "cat-groc",
										CategoryName: "Groceries",
										Amount:       10.00,
										Items: []appsync.ItemReport{
											{
												Name:       "Returned Item",
												Price:      10.00,
												Quantity:   1,
												Source:     categorizer.SourceLLM,
												Confidence: 0.90,
											},
										},
									},
								},
							},
						},
					},
					{
						OrderID:    "amazon-refund-group:g1",
						OrderDate:  orderDate,
						OrderTotal: -12.00,
						Outcome:    appsync.OutcomeRefundGroup,
						Reason:     "error with session_id=leakme",
						GroupSize:  2,
						GroupItems: []string{"Widget A", "Widget B"},
					},
				},
				NonOrderErrors: []error{
					nil,
					errors.New("partial fetch failed with session_id=supersecret"),
				},
			},
		}

		resp := toSyncJobResponse(job)
		require.NotNil(t, resp.Result)
		res := resp.Result
		assert.Equal(t, int64(42), res.RunID)
		assert.Equal(t, 2, res.ProcessedCount)
		assert.Equal(t, 3, res.SkippedCount)
		assert.Equal(t, 1, res.PendingCount)
		assert.Equal(t, 1, res.UnmatchedCount)
		assert.Equal(t, 1, res.RefundProcessedCount)
		assert.Equal(t, 2, res.RefundSkippedCount)
		assert.Equal(t, 1, res.ErrorCount)
		assert.Equal(t, 0.80, res.ReviewThreshold)

		require.NotNil(t, res.FetchSummary)
		assert.Equal(t, dto.SyncFetchSummaryResponse{
			OrdersFetched:      6,
			TransactionsCount:  12,
			TotalCategories:    40,
			EligibleCategories: 35,
			Owner:              "Alex",
		}, *res.FetchSummary)
		assert.Equal(t, appsync.SourceCounts{
			Rules:         1,
			Cache:         2,
			User:          1,
			LLM:           3,
			Unassigned:    1,
			LowConfidence: 2,
		}, res.Sources)

		require.Len(t, res.OrderReports, 2)
		ord := res.OrderReports[0]
		assert.Equal(t, "ORD-1", ord.OrderID)
		assert.Equal(t, "2026-12-10", ord.OrderDate)
		assert.Equal(t, "processed", ord.Outcome)
		require.Len(t, ord.Splits, 1)
		require.Len(t, ord.Splits[0].Items, 3)
		assert.True(t, ord.Splits[0].Items[0].NeedsReview, "0.79 < 0.80 threshold")
		assert.False(t, ord.Splits[0].Items[1].NeedsReview, "confirmed user cache never needs review")
		assert.True(t, ord.Splits[0].Items[2].NeedsReview, "unknown confidence LLM cache needs review")
		require.Len(t, ord.Refunds, 1)
		assert.Equal(t, "ORD-1-REFUND", ord.Refunds[0].OrderID)
		assert.False(t, ord.Refunds[0].Splits[0].Items[0].NeedsReview, "0.90 >= 0.80 threshold")

		grp := res.OrderReports[1]
		assert.Equal(t, "refund_group", grp.Outcome)
		assert.Equal(t, 2, grp.GroupSize)
		assert.Equal(t, []string{"Widget A", "Widget B"}, grp.GroupItems)
		assert.NotContains(t, grp.Reason, "leakme")

		require.Len(t, res.NonOrderErrors, 1)
		assert.NotContains(t, res.NonOrderErrors[0], "supersecret")
		assert.Contains(t, res.NonOrderErrors[0], "partial fetch failed")
	})
}

type syncHandlerTestItem struct {
	name  string
	price float64
}

func (i syncHandlerTestItem) GetName() string       { return i.name }
func (i syncHandlerTestItem) GetPrice() float64     { return i.price }
func (i syncHandlerTestItem) GetQuantity() float64  { return 1 }
func (i syncHandlerTestItem) GetUnitPrice() float64 { return i.price }
func (i syncHandlerTestItem) GetSKU() string        { return "" }
func (i syncHandlerTestItem) GetCategory() string   { return "" }

type syncHandlerTestOrder struct {
	id           string
	date         time.Time
	total        float64
	providerName string
	items        []providers.OrderItem
}

func (o syncHandlerTestOrder) GetID() string                   { return o.id }
func (o syncHandlerTestOrder) GetDate() time.Time              { return o.date }
func (o syncHandlerTestOrder) GetTotal() float64               { return o.total }
func (o syncHandlerTestOrder) GetSubtotal() float64            { return o.total }
func (o syncHandlerTestOrder) GetTax() float64                 { return 0 }
func (o syncHandlerTestOrder) GetTip() float64                 { return 0 }
func (o syncHandlerTestOrder) GetFees() float64                { return 0 }
func (o syncHandlerTestOrder) GetItems() []providers.OrderItem { return o.items }
func (o syncHandlerTestOrder) GetProviderName() string         { return o.providerName }
func (o syncHandlerTestOrder) GetRawData() interface{}         { return nil }

type syncHandlerTestProvider struct {
	orders        []providers.Order
	partialErrors []error
}

func (p *syncHandlerTestProvider) Name() string        { return "costco" }
func (p *syncHandlerTestProvider) DisplayName() string { return "Costco" }
func (p *syncHandlerTestProvider) FetchOrders(context.Context, providers.FetchOptions) (providers.FetchResult, error) {
	return providers.FetchResult{Orders: p.orders, PartialErrors: p.partialErrors}, nil
}
func (p *syncHandlerTestProvider) GetOrderDetails(context.Context, string) (providers.Order, error) {
	return nil, nil
}
func (p *syncHandlerTestProvider) HealthCheck(context.Context) error { return nil }

type syncHandlerStubBackend struct{}

func (b *syncHandlerStubBackend) Info() categorizer.BackendInfo {
	return categorizer.BackendInfo{Provider: "stub", Model: "stub-model"}
}

func (b *syncHandlerStubBackend) Classify(_ context.Context, req categorizer.ClassifyRequest) (*categorizer.ClassifyResponse, error) {
	decisions := make([]categorizer.ItemDecision, len(req.Items))
	for i, it := range req.Items {
		conf := 0.92
		if strings.Contains(it.Name, "Uncertain") {
			conf = 0.55
		}
		decisions[i] = categorizer.ItemDecision{
			CategoryID:   "cat-llm",
			CategoryName: "Groceries",
			Confidence:   conf,
			Source:       categorizer.SourceLLM,
		}
	}
	return &categorizer.ClassifyResponse{Model: "stub-model", Decisions: decisions}, nil
}

func (b *syncHandlerStubBackend) HealthCheck(context.Context) error { return nil }

func TestSyncHandler_NoCacheEndToEndAndRunIDLinkage(t *testing.T) {
	testenv.Isolate(t)
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "handler_sync.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey:     "organic milk",
		ItemName:     "Organic Milk",
		CategoryID:   "cat-cached",
		CategoryName: "Cached Category",
		Source:       storage.CacheSourceUser,
	}))

	today := time.Now().UTC().Truncate(24 * time.Hour)
	staleDate := today.AddDate(0, 0, -10)

	mClient := newTestMonarchClient(t, func(r *http.Request) (*http.Response, error) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		if strings.Contains(body, "categories") && !strings.Contains(body, "allTransactions") {
			return jsonResponse(http.StatusOK, map[string]any{
				"data": map[string]any{
					"categories": []map[string]any{
						{"id": "cat-cached", "name": "Cached Category", "isDisabled": false, "group": map[string]any{"id": "g1", "name": "Living", "type": "expense"}},
						{"id": "cat-llm", "name": "Groceries", "isDisabled": false, "group": map[string]any{"id": "g1", "name": "Living", "type": "expense"}},
					},
				},
			}), nil
		}
		return jsonResponse(http.StatusOK, map[string]any{
			"data": map[string]any{
				"allTransactions": map[string]any{
					"totalCount": 1,
					"results": []map[string]any{
						{
							"id":       "tx-matched-1",
							"amount":   -25.00,
							"date":     today.Format("2006-01-02"),
							"merchant": map[string]any{"id": "m-costco", "name": "Costco"},
						},
					},
				},
			},
		}), nil
	})

	sharedClients := &clients.Clients{
		Monarch:         mClient,
		Categorizer:     categorizer.NewCategorizerWithBackend(&syncHandlerStubBackend{}, clients.NewStorageCache(store, nil)),
		ReviewThreshold: 0.75,
	}

	orders := []providers.Order{
		syncHandlerTestOrder{
			id:           "CST-MATCHED",
			date:         today,
			total:        25.00,
			providerName: "Costco",
			items: []providers.OrderItem{
				syncHandlerTestItem{name: "Organic Milk", price: 10.00},
				syncHandlerTestItem{name: "Uncertain Snack", price: 15.00},
			},
		},
		syncHandlerTestOrder{
			id:           "CST-PENDING",
			date:         today,
			total:        19.99,
			providerName: "Costco",
			items:        []providers.OrderItem{syncHandlerTestItem{name: "Fresh Item", price: 19.99}},
		},
		syncHandlerTestOrder{
			id:           "CST-UNMATCHED",
			date:         staleDate,
			total:        33.00,
			providerName: "Costco",
			items:        []providers.OrderItem{syncHandlerTestItem{name: "Old Item", price: 33.00}},
		},
	}

	svc := service.NewSyncService(&config.Config{}, sharedClients, store, nil, map[string]service.ProviderFactory{
		"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			return &syncHandlerTestProvider{
				orders:        orders,
				partialErrors: []error{errors.New("online fetch failed")},
			}, nil
		},
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, svc.Shutdown(ctx))
	})

	syncHandler := NewSyncHandler(svc)
	runsHandler := NewRunsHandler(store)

	startReq := httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"provider":"costco","dry_run":true,"no_cache":true,"lookback_days":14}`))
	startReq.Header.Set("Content-Type", "application/json")
	startRec := httptest.NewRecorder()
	syncHandler.StartSync(startRec, startReq)
	require.Equal(t, http.StatusAccepted, startRec.Code)

	var startResp dto.StartSyncResponse
	require.NoError(t, json.NewDecoder(startRec.Body).Decode(&startResp))

	var jobResp dto.SyncJobResponse
	require.Eventually(t, func() bool {
		getReq := withJobIDParam(httptest.NewRequest(http.MethodGet, "/api/sync/"+startResp.JobID, nil), startResp.JobID)
		getRec := httptest.NewRecorder()
		syncHandler.GetSyncStatus(getRec, getReq)
		if getRec.Code != http.StatusOK {
			return false
		}
		if err := json.NewDecoder(getRec.Body).Decode(&jobResp); err != nil {
			return false
		}
		return jobResp.Status == string(service.StatusCompleted) || jobResp.Status == string(service.StatusFailed)
	}, 5*time.Second, 10*time.Millisecond)

	require.Equal(t, string(service.StatusCompleted), jobResp.Status, "error=%v", jobResp.Error)
	require.NotNil(t, jobResp.Result)
	res := jobResp.Result

	assert.Positive(t, res.RunID)
	assert.Equal(t, 1, res.ProcessedCount)
	assert.Equal(t, 2, res.SkippedCount) // pending + unmatched preserved
	assert.Equal(t, 1, res.PendingCount)
	assert.Equal(t, 1, res.UnmatchedCount)
	assert.Equal(t, 1, res.ErrorCount) // partial fetch error
	assert.Equal(t, 0.75, res.ReviewThreshold)

	require.NotNil(t, res.FetchSummary)
	assert.Equal(t, 3, res.FetchSummary.OrdersFetched)
	assert.Equal(t, 1, res.FetchSummary.TransactionsCount)
	assert.Equal(t, 2, res.FetchSummary.TotalCategories)
	assert.Equal(t, 2, res.FetchSummary.EligibleCategories)

	// no_cache=true bypassed pre-populated SQLite cache for Organic Milk.
	assert.Equal(t, 0, res.Sources.Cache)
	assert.Equal(t, 2, res.Sources.LLM)
	assert.Equal(t, 1, res.Sources.LowConfidence)
	snackCached, err := store.PeekCachedCategory("uncertain snack")
	require.NoError(t, err)
	assert.Nil(t, snackCached)

	require.Len(t, res.OrderReports, 3)
	assert.Equal(t, "CST-MATCHED", res.OrderReports[0].OrderID)
	require.Len(t, res.OrderReports[0].Splits, 1)
	require.Len(t, res.OrderReports[0].Splits[0].Items, 2)
	assert.False(t, res.OrderReports[0].Splits[0].Items[0].NeedsReview)
	assert.True(t, res.OrderReports[0].Splits[0].Items[1].NeedsReview)

	require.Len(t, res.NonOrderErrors, 1)
	assert.Contains(t, res.NonOrderErrors[0], "online fetch failed")

	// Verify run_id links directly to GET /api/runs/{id}.
	runIDStr := strconv.FormatInt(res.RunID, 10)
	runReq := httptest.NewRequest(http.MethodGet, "/api/runs/"+runIDStr, nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", runIDStr)
	runReq = runReq.WithContext(context.WithValue(runReq.Context(), chi.RouteCtxKey, rctx))
	runRec := httptest.NewRecorder()
	runsHandler.Get(runRec, runReq)
	require.Equal(t, http.StatusOK, runRec.Code)

	var runResp dto.SyncRunResponse
	require.NoError(t, json.NewDecoder(runRec.Body).Decode(&runResp))
	assert.Equal(t, res.RunID, runResp.ID)
	assert.Equal(t, "Costco", runResp.Provider)
	assert.True(t, runResp.DryRun)
}

func TestSyncHandler_StartMultiSync_ValidationErrorsAndEmptyBody(t *testing.T) {
	started := make(chan struct{}, 2)
	svc := service.NewSyncService(&config.Config{}, nil, nil, nil, map[string]service.ProviderFactory{
		"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			started <- struct{}{}
			return nil, errors.New("intentional stop")
		},
	}, service.WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
		return targets.Discovery{CostcoAccounts: []string{""}}, nil
	}))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, svc.Shutdown(ctx))
	})
	h := NewSyncHandler(svc)

	t.Run("rejects non-JSON Content-Type with 415", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/sync/all", bytes.NewBufferString(`{"dry_run":true}`))
		req.Header.Set("Content-Type", "text/plain")
		rec := httptest.NewRecorder()
		h.StartMultiSync(rec, req)
		assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeUnsupportedMediaType, apiErr.Code)
		assert.Empty(t, svc.ListAllSyncJobs())
	})

	t.Run("rejects oversized body with 413", func(t *testing.T) {
		large := `{"providers":["` + strings.Repeat("a", 2<<20) + `"]}`
		req := httptest.NewRequest(http.MethodPost, "/api/sync/all", bytes.NewBufferString(large))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.StartMultiSync(rec, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	})

	t.Run("rejects invalid JSON, bounds, filters, and zero runnable targets with 400", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{"malformed JSON", `{not-json`},
			{"unknown field", `{"provider":"all"}`},
			{"trailing token", `{"dry_run":true} extra`},
			{"zero lookback_days", `{"lookback_days":0}`},
			{"negative lookback_days", `{"lookback_days":-1}`},
			{"excessive lookback_days", `{"lookback_days":366}`},
			{"negative max_orders", `{"max_orders":-1}`},
			{"excessive max_orders", `{"max_orders":1001}`},
			{"unknown target", `{"providers":["unknown"]}`},
			{"core target rejected", `{"providers":["monarch"]}`},
			{"invalid account", `{"providers":["amazon:../bad"]}`},
			{"blank provider entry", `{"providers":[""]}`},
			{"comma-only provider entry", `{"providers":[","]}`},
			{"embedded comma provider entry", `{"providers":["costco,walmart"]}`},
			{"comma-only exclude entry", `{"exclude":[","]}`},
			{"zero runnable targets", `{"exclude":["costco"]}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/sync/all", bytes.NewBufferString(tc.body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				h.StartMultiSync(rec, req)
				assert.Equal(t, http.StatusBadRequest, rec.Code)
				var apiErr dto.APIError
				require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
				assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code)
			})
		}
	})

	t.Run("returns 503 when target discovery is unconfigured and 500 when discovery errors", func(t *testing.T) {
		noDisc := NewSyncHandler(service.NewSyncService(&config.Config{}, nil, nil, nil, nil))
		req := httptest.NewRequest(http.MethodPost, "/api/sync/all", bytes.NewBufferString(`{"dry_run":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		noDisc.StartMultiSync(rec, req)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)

		errDisc := NewSyncHandler(service.NewSyncService(&config.Config{}, nil, nil, nil, nil,
			service.WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
				return targets.Discovery{}, errors.New("boom")
			}),
		))
		req2 := httptest.NewRequest(http.MethodPost, "/api/sync/all", bytes.NewBufferString(`{"dry_run":true}`))
		req2.Header.Set("Content-Type", "application/json")
		rec2 := httptest.NewRecorder()
		errDisc.StartMultiSync(rec2, req2)
		assert.Equal(t, http.StatusInternalServerError, rec2.Code)
	})

	t.Run("accepts empty JSON body and returns 202 with provider all", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/sync/all", nil)
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		rec := httptest.NewRecorder()
		h.StartMultiSync(rec, req)
		require.Equal(t, http.StatusAccepted, rec.Code)

		var startResp dto.StartSyncResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&startResp))
		assert.True(t, strings.HasPrefix(startResp.JobID, "all-"))
		assert.Equal(t, "all", startResp.Provider)
		assert.Empty(t, startResp.Account)
		assert.Equal(t, "pending", startResp.Status)

		// Job fails at preflight (nil clients) and finishes quickly.
		require.Eventually(t, func() bool {
			j, getErr := svc.GetSyncJob(startResp.JobID)
			return getErr == nil && j.Status == service.StatusFailed
		}, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("returns 503 when service is shutting down", func(t *testing.T) {
		shutSvc := service.NewSyncService(&config.Config{}, nil, nil, nil, nil,
			service.WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
				return targets.Discovery{CostcoAccounts: []string{""}}, nil
			}),
		)
		require.NoError(t, shutSvc.Shutdown(context.Background()))

		shutH := NewSyncHandler(shutSvc)
		req := httptest.NewRequest(http.MethodPost, "/api/sync/all", bytes.NewBufferString(`{"dry_run":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		shutH.StartMultiSync(rec, req)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})
}

func TestSyncHandler_ToMultiSyncResultResponseProjection(t *testing.T) {
	t.Run("single-provider job omits multi_result and multi-target progress fields", func(t *testing.T) {
		resp := toSyncJobResponse(&service.SyncJob{
			ID:        "costco-1",
			Provider:  "costco",
			Status:    service.StatusRunning,
			StartedAt: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
			Progress: service.SyncProgress{
				CurrentPhase: "fetching_orders",
				LastUpdate:   time.Date(2026, 12, 15, 10, 0, 1, 0, time.UTC),
			},
		})
		raw, err := json.Marshal(resp)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), `"multi_result"`)
		assert.NotContains(t, string(raw), `"targets_total"`)
		assert.NotContains(t, string(raw), `"targets_completed"`)
		assert.NotContains(t, string(raw), `"current_target"`)
	})

	t.Run("projects full multi_result with empty slices as [] and redacts secrets and home paths", func(t *testing.T) {
		job := &service.SyncJob{
			ID:        "all-1",
			Provider:  "all",
			Status:    service.StatusCompleted,
			Request:   service.SyncRequest{Provider: "all", DryRun: true},
			StartedAt: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
			Progress: service.SyncProgress{
				CurrentPhase:     "completed",
				TargetsTotal:     2,
				TargetsCompleted: 2,
				LastUpdate:       time.Date(2026, 12, 15, 10, 0, 5, 0, time.UTC),
			},
			MultiResult: &appsync.MultiRunResult{
				Preflight:            appsync.PreflightSummary{TotalCategories: 40, EligibleCategories: 32},
				TotalProcessed:       3,
				TotalPending:         1,
				TotalUnmatched:       1,
				TotalSkipped:         2,
				TotalOrderErrors:     1,
				TotalRefundProcessed: 1,
				TotalRefundSkipped:   2,
				FailedTargets:        1,
				Sources:              appsync.SourceCounts{Rules: 1, Cache: 2, LLM: 3, LowConfidence: 1},
				ReviewThreshold:      0.75,
				Targets: []appsync.TargetRunResult{
					{
						Target: targets.Target{
							Provider:    "costco",
							DisplayName: "Costco",
						},
						Result: &appsync.Result{
							RunID:          99,
							ProcessedCount: 3,
						},
						Duration: 250 * time.Millisecond,
					},
					{
						Target: targets.Target{
							Provider:    "amazon",
							Account:     "wife",
							DisplayName: "Amazon (wife)",
						},
						Err:      errors.New("cookie rejected with session_id=supersecret at /Users/alice/.amazon-go/cookies-wife.json"),
						FixHint:  `itemize amazon setup -account wife -cookie-file "/Users/alice/secret/cookies.json"`,
						Duration: 120 * time.Millisecond,
					},
				},
				Skipped: []targets.SkippedTarget{
					{
						Provider:    "homedepot",
						DisplayName: "Home Depot",
						Reason:      targets.SkipNotConfigured,
						Detail:      "/Users/alice/.homedepot-api/cookies.json not found",
					},
				},
			},
		}

		resp := toSyncJobResponse(job)
		assert.True(t, resp.DryRun)
		assert.Equal(t, 2, resp.Progress.TargetsTotal)
		assert.Equal(t, 2, resp.Progress.TargetsCompleted)
		require.NotNil(t, resp.MultiResult)

		mr := resp.MultiResult
		require.NotNil(t, mr.Preflight)
		assert.Equal(t, 40, mr.Preflight.TotalCategories)
		assert.Equal(t, 32, mr.Preflight.EligibleCategories)
		assert.Equal(t, 3, mr.TotalProcessed)
		assert.Equal(t, 1, mr.TotalPending)
		assert.Equal(t, 1, mr.TotalUnmatched)
		assert.Equal(t, 2, mr.TotalSkipped)
		assert.Equal(t, 1, mr.TotalOrderErrors)
		assert.Equal(t, 1, mr.TotalRefundProcessed)
		assert.Equal(t, 2, mr.TotalRefundSkipped)
		assert.Equal(t, 1, mr.FailedTargets)
		assert.Equal(t, 0.75, mr.ReviewThreshold)

		require.Len(t, mr.Targets, 2)
		assert.Equal(t, "costco", mr.Targets[0].Provider)
		assert.Equal(t, int64(99), mr.Targets[0].RunID)
		assert.Equal(t, int64(250), mr.Targets[0].DurationMs)
		assert.True(t, mr.Targets[0].OK)
		require.NotNil(t, mr.Targets[0].Result)
		assert.Equal(t, 3, mr.Targets[0].Result.ProcessedCount)

		assert.Equal(t, "amazon", mr.Targets[1].Provider)
		assert.Equal(t, "wife", mr.Targets[1].Account)
		assert.Equal(t, "Amazon (wife)", mr.Targets[1].DisplayName)
		assert.False(t, mr.Targets[1].OK)
		assert.NotContains(t, mr.Targets[1].Error, "supersecret")
		assert.NotContains(t, mr.Targets[1].Error, "/Users/alice")
		assert.NotContains(t, mr.Targets[1].FixHint, "/Users/alice")
		assert.Contains(t, mr.Targets[1].FixHint, "itemize amazon setup -account wife")

		require.Len(t, mr.SkippedTargets, 1)
		assert.Equal(t, "homedepot", mr.SkippedTargets[0].Provider)
		assert.Equal(t, targets.SkipNotConfigured, mr.SkippedTargets[0].Reason)
		assert.NotContains(t, mr.SkippedTargets[0].Detail, "/Users/alice")
	})

	t.Run("zero preflight omitted and empty targets/skipped serialize as []", func(t *testing.T) {
		resp := toSyncJobResponse(&service.SyncJob{
			ID:          "all-empty",
			Provider:    "all",
			Status:      service.StatusCompleted,
			StartedAt:   time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
			MultiResult: &appsync.MultiRunResult{},
		})
		raw, err := json.Marshal(resp)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), `"preflight"`)
		assert.Contains(t, string(raw), `"targets":[]`)
		assert.Contains(t, string(raw), `"skipped_targets":[]`)
	})
}

func TestSyncHandler_NotConfiguredReturns503(t *testing.T) {
	svc := service.NewSyncService(
		&config.Config{},
		nil,
		storage.NewMockRepository(),
		nil,
		map[string]service.ProviderFactory{
			"walmart": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
				return nil, nil
			},
		},
		service.WithClientFactory(func() (*clients.Clients, error) {
			return nil, clients.ErrNoLLMConfigured
		}),
		service.WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			// Empty discovery ensures POST /api/sync/all returns 503 not_configured
			// rather than 400 when both Monarch/LLM and retail targets are absent.
			return targets.Discovery{}, nil
		}),
	)
	h := NewSyncHandler(svc)

	for _, tc := range []struct {
		name string
		path string
		body string
		call func(http.ResponseWriter, *http.Request)
	}{
		{"single sync", "/api/sync", `{"provider":"walmart","dry_run":true}`, h.StartSync},
		{"multi sync", "/api/sync/all", `{"dry_run":true}`, h.StartMultiSync},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			tc.call(rec, req)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeNotConfigured, apiErr.Code)
		})
	}
}

func TestSyncHandler_StartSync_OrderIDValidationAndTrimming(t *testing.T) {
	testenv.Isolate(t)

	walmartCalled := make(chan struct{}, 1)
	svc := service.NewSyncService(&config.Config{}, nil, nil, nil, map[string]service.ProviderFactory{
		"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			select {
			case walmartCalled <- struct{}{}:
			default:
			}
			return nil, errors.New("intentional test stop")
		},
		"costco": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			return nil, errors.New("intentional test stop")
		},
	})
	h := NewSyncHandler(svc)

	for _, tc := range []struct {
		name    string
		body    string
		wantMsg string
	}{
		{name: "walmart order_id", body: `{"provider":"walmart","order_id":"ORD-1","dry_run":true}`, wantMsg: "order_id is not supported for the walmart provider"},
		{name: "walmart padded order_id", body: `{"provider":"Walmart","order_id":"  ORD-1  ","dry_run":true}`, wantMsg: "order_id is not supported for the walmart provider"},
		{name: "walmart whitespace-only order_id", body: `{"provider":"walmart","order_id":"   ","dry_run":true}`, wantMsg: "order_id is not supported for the walmart provider"},
		{name: "costco whitespace-only order_id", body: `{"provider":"costco","order_id":"   ","dry_run":true}`, wantMsg: "order_id must not be whitespace-only"},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/sync", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.StartSync(rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code)
			assert.Contains(t, apiErr.Message, tc.wantMsg)
		})
	}
	assert.Empty(t, walmartCalled, "walmart factory must not be called")
	assert.Empty(t, svc.ListAllSyncJobs(), "rejected requests must not start sync jobs")

	t.Run("trims order_id on non-walmart provider", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/sync", strings.NewReader(`{"provider":"costco","order_id":"  COSTCO-99  ","dry_run":true}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.StartSync(rec, req)

		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		var resp dto.StartSyncResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		job, err := svc.GetSyncJob(resp.JobID)
		require.NoError(t, err)
		assert.Equal(t, "COSTCO-99", job.Request.OrderID)
		require.Eventually(t, func() bool {
			j, getErr := svc.GetSyncJob(resp.JobID)
			return getErr == nil && j.Status == service.StatusFailed
		}, 2*time.Second, 10*time.Millisecond)
	})
}
