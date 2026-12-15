package handlers

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/service"
	appstatus "github.com/eshaffer321/itemize/internal/application/status"
	appsync "github.com/eshaffer321/itemize/internal/application/sync"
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
	var req dto.StartSyncRequest
	if !h.DecodeJSONBody(w, r, maxSyncRequestBytes, false, &req) {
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
		NoCache:      req.NoCache,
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

	response.Result = toSyncResultResponse(job.Result)

	if job.Error != nil {
		errMsg := job.Error.Error()
		response.Error = &errMsg
	}

	return response
}

func toSyncResultResponse(res *appsync.Result) *dto.SyncResultResponse {
	if res == nil {
		return nil
	}

	out := &dto.SyncResultResponse{
		RunID:                res.RunID,
		ProcessedCount:       res.ProcessedCount,
		SkippedCount:         res.SkippedCount,
		PendingCount:         res.PendingCount,
		UnmatchedCount:       res.UnmatchedCount,
		RefundProcessedCount: res.RefundProcessedCount,
		RefundSkippedCount:   res.RefundSkippedCount,
		ErrorCount:           res.ErrorCount,
		Sources: dto.SyncSourceCountsResponse{
			Rules:         res.Sources.Rules,
			Cache:         res.Sources.Cache,
			User:          res.Sources.User,
			LLM:           res.Sources.LLM,
			Unassigned:    res.Sources.Unassigned,
			LowConfidence: res.Sources.LowConfidence,
		},
		ReviewThreshold: res.ReviewThreshold,
		OrderReports:    make([]dto.SyncOrderReportResponse, 0, len(res.OrderReports)),
	}

	if res.FetchSummary != (appsync.FetchSummary{}) {
		out.FetchSummary = &dto.SyncFetchSummaryResponse{
			OrdersFetched:      res.FetchSummary.OrdersFetched,
			TransactionsCount:  res.FetchSummary.TransactionsCount,
			TotalCategories:    res.FetchSummary.TotalCategories,
			EligibleCategories: res.FetchSummary.EligibleCategories,
			Owner:              res.FetchSummary.Owner,
		}
	}

	for _, report := range res.OrderReports {
		out.OrderReports = append(out.OrderReports, toSyncOrderReportResponse(report, res.ReviewThreshold))
	}

	if len(res.NonOrderErrors) > 0 {
		errs := make([]string, 0, len(res.NonOrderErrors))
		for _, err := range res.NonOrderErrors {
			if err != nil {
				errs = append(errs, httpsec.SanitizeDiagnosticText(err.Error()))
			}
		}
		if len(errs) > 0 {
			out.NonOrderErrors = errs
		}
	}

	return out
}

func toSyncOrderReportResponse(r appsync.OrderReport, defaultThreshold float64) dto.SyncOrderReportResponse {
	threshold := appsync.EffectiveReviewThreshold(r.ReviewThreshold)
	if r.ReviewThreshold <= 0 {
		threshold = appsync.EffectiveReviewThreshold(defaultThreshold)
	}

	splits := make([]dto.SyncSplitReportResponse, 0, len(r.Splits))
	for _, sp := range r.Splits {
		items := make([]dto.SyncItemReportResponse, 0, len(sp.Items))
		for _, it := range sp.Items {
			items = append(items, dto.SyncItemReportResponse{
				Name:        it.Name,
				Price:       it.Price,
				Quantity:    it.Quantity,
				Source:      it.Source,
				CacheSource: it.CacheSource,
				Confidence:  it.Confidence,
				NeedsReview: appsync.ItemNeedsReview(it, threshold),
			})
		}
		splits = append(splits, dto.SyncSplitReportResponse{
			CategoryID:   sp.CategoryID,
			CategoryName: sp.CategoryName,
			Amount:       sp.Amount,
			Items:        items,
		})
	}

	var refunds []dto.SyncOrderReportResponse
	if len(r.Refunds) > 0 {
		refunds = make([]dto.SyncOrderReportResponse, 0, len(r.Refunds))
		for _, rf := range r.Refunds {
			refunds = append(refunds, toSyncOrderReportResponse(rf, threshold))
		}
	}

	var groupItems []string
	if len(r.GroupItems) > 0 {
		groupItems = slices.Clone(r.GroupItems)
	}

	return dto.SyncOrderReportResponse{
		OrderID:                 r.OrderID,
		OrderDate:               appstatus.FormatDate(r.OrderDate),
		OrderTotal:              r.OrderTotal,
		Outcome:                 string(r.Outcome),
		Reason:                  httpsec.SanitizeDiagnosticText(r.Reason),
		TransactionID:           r.TransactionID,
		TransactionAmount:       r.TransactionAmount,
		MatchedTransactionCount: r.MatchedTransactionCount,
		Splits:                  splits,
		Refunds:                 refunds,
		GroupSize:               r.GroupSize,
		GroupItems:              groupItems,
	}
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
