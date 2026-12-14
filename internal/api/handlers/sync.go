package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/service"
)

const maxSyncRequestBytes = 64 << 10

// SyncHandler handles sync-related HTTP requests.
type SyncHandler struct {
	*Base
	syncService *service.SyncService
}

// NewSyncHandler creates a new sync handler.
func NewSyncHandler(syncService *service.SyncService) *SyncHandler {
	return &SyncHandler{
		Base:        &Base{},
		syncService: syncService,
	}
}

// StartSync handles POST /api/sync - starts a new sync job.
func (h *SyncHandler) StartSync(w http.ResponseWriter, r *http.Request) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		h.WriteError(w, http.StatusUnsupportedMediaType, dto.UnsupportedMediaTypeError("Content-Type must be application/json"))
		return
	}

	if r.Body == nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid request body"))
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxSyncRequestBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	var req dto.StartSyncRequest
	if err := dec.Decode(&req); err != nil {
		h.writeSyncDecodeError(w, err)
		return
	}

	var extra struct{}
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		h.writeSyncDecodeError(w, err)
		return
	}

	req.Provider = service.NormalizeProvider(req.Provider)
	req.Account = strings.TrimSpace(req.Account)
	if req.Provider == "" {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("provider is required"))
		return
	}

	serviceReq := service.SyncRequest{
		Provider:     req.Provider,
		Account:      req.Account,
		DryRun:       req.DryRun,
		LookbackDays: req.LookbackDays,
		MaxOrders:    req.MaxOrders,
		Force:        req.Force,
		Verbose:      req.Verbose,
		OrderID:      req.OrderID,
	}

	jobID, err := h.syncService.StartSync(r.Context(), serviceReq)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrInvalidSyncRequest):
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
		case errors.Is(err, service.ErrServiceShuttingDown):
			h.WriteError(w, http.StatusServiceUnavailable, dto.NewAPIError("service_unavailable", err.Error()))
		case errors.Is(err, service.ErrSyncAlreadyRunning):
			h.WriteError(w, http.StatusConflict, dto.APIError{
				Code:    "sync_conflict",
				Message: err.Error(),
			})
		default:
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		}
		return
	}

	account := req.Account
	if job, err := h.syncService.GetSyncJob(jobID); err == nil {
		account = job.Account
	}

	response := dto.StartSyncResponse{
		JobID:    jobID,
		Provider: req.Provider,
		Account:  account,
		Status:   "pending",
	}

	h.WriteJSON(w, http.StatusAccepted, response)
}

func (h *SyncHandler) writeSyncDecodeError(w http.ResponseWriter, err error) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		h.WriteError(w, http.StatusRequestEntityTooLarge, dto.PayloadTooLargeError("request body too large"))
		return
	}
	h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid request body"))
}

// GetSyncStatus handles GET /api/sync/{jobId} - gets sync job status.
func (h *SyncHandler) GetSyncStatus(w http.ResponseWriter, r *http.Request) {
	jobID := chi.URLParam(r, "jobId")
	if jobID == "" {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("job ID is required"))
		return
	}

	job, err := h.syncService.GetSyncJob(jobID)
	if err != nil {
		if errors.Is(err, service.ErrJobNotFound) {
			h.WriteError(w, http.StatusNotFound, dto.NotFoundError("sync job"))
			return
		}
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	response := toSyncJobResponse(job)
	h.WriteJSON(w, http.StatusOK, response)
}

// ListActiveSyncs handles GET /api/sync/active - lists active sync jobs.
func (h *SyncHandler) ListActiveSyncs(w http.ResponseWriter, r *http.Request) {
	jobs := h.syncService.ListActiveSyncJobs()

	response := dto.ActiveSyncsResponse{
		Jobs:  make([]dto.SyncJobResponse, 0, len(jobs)),
		Count: len(jobs),
	}

	for _, job := range jobs {
		response.Jobs = append(response.Jobs, toSyncJobResponse(job))
	}

	h.WriteJSON(w, http.StatusOK, response)
}

// ListAllSyncs handles GET /api/sync - lists all sync jobs.
func (h *SyncHandler) ListAllSyncs(w http.ResponseWriter, r *http.Request) {
	jobs := h.syncService.ListAllSyncJobs()

	response := dto.AllSyncsResponse{
		Jobs:  make([]dto.SyncJobResponse, 0, len(jobs)),
		Count: len(jobs),
	}

	for _, job := range jobs {
		response.Jobs = append(response.Jobs, toSyncJobResponse(job))
	}

	h.WriteJSON(w, http.StatusOK, response)
}

// CancelSync handles DELETE /api/sync/{jobId} - cancels a sync job.
func (h *SyncHandler) CancelSync(w http.ResponseWriter, r *http.Request) {
	jobID := chi.URLParam(r, "jobId")
	if jobID == "" {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("job ID is required"))
		return
	}

	if err := h.syncService.CancelSync(jobID); err != nil {
		switch {
		case errors.Is(err, service.ErrJobNotFound):
			h.WriteError(w, http.StatusNotFound, dto.NotFoundError("sync job"))
		case errors.Is(err, service.ErrJobNotCancellable):
			h.WriteError(w, http.StatusConflict, dto.APIError{
				Code:    "cancel_failed",
				Message: err.Error(),
			})
		default:
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		}
		return
	}

	h.WriteJSON(w, http.StatusOK, dto.MessageResponse{
		Message: "Sync job cancelled successfully",
	})
}

// toSyncJobResponse converts a service model to an API response.
func toSyncJobResponse(job *service.SyncJob) dto.SyncJobResponse {
	response := dto.SyncJobResponse{
		JobID:     job.ID,
		Provider:  job.Provider,
		Account:   job.Account,
		Status:    string(job.Status),
		DryRun:    job.Request.DryRun,
		StartedAt: job.StartedAt.Format(time.RFC3339),
		Progress:  toProgressResponse(job.Progress),
	}

	if job.CompletedAt != nil {
		completedAt := job.CompletedAt.Format(time.RFC3339)
		response.CompletedAt = &completedAt
	}

	if job.Result != nil {
		response.Result = &dto.SyncResultResponse{
			ProcessedCount: job.Result.ProcessedCount,
			SkippedCount:   job.Result.SkippedCount,
			ErrorCount:     job.Result.ErrorCount,
		}
	}

	if job.Error != nil {
		errMsg := job.Error.Error()
		response.Error = &errMsg
	}

	return response
}

// toProgressResponse converts progress to API response.
func toProgressResponse(progress service.SyncProgress) dto.SyncProgressResponse {
	return dto.SyncProgressResponse{
		CurrentPhase:    progress.CurrentPhase,
		TotalOrders:     progress.TotalOrders,
		ProcessedOrders: progress.ProcessedOrders,
		SkippedOrders:   progress.SkippedOrders,
		ErroredOrders:   progress.ErroredOrders,
		LastUpdate:      progress.LastUpdate.Format(time.RFC3339),
	}
}
