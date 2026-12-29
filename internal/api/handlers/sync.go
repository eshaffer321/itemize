package handlers

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/service"
	appsync "github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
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
		h.writeStartSyncError(w, err)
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

// StartMultiSync handles POST /api/sync/all - starts a multi-provider/multi-account sync job.
func (h *SyncHandler) StartMultiSync(w http.ResponseWriter, r *http.Request) {
	var req dto.StartMultiSyncRequest
	if !h.DecodeJSONBody(w, r, maxSyncRequestBytes, true, &req) {
		return
	}

	serviceReq := service.MultiSyncRequest{
		Providers:    req.Providers,
		Exclude:      req.Exclude,
		DryRun:       req.DryRun,
		LookbackDays: req.LookbackDays,
		MaxOrders:    req.MaxOrders,
		Force:        req.Force,
		NoCache:      req.NoCache,
		FailFast:     req.FailFast,
		Verbose:      req.Verbose,
	}

	jobID, err := h.syncService.StartMultiSync(r.Context(), serviceReq)
	if err != nil {
		h.writeStartSyncError(w, err)
		return
	}

	h.WriteJSON(w, http.StatusAccepted, dto.StartSyncResponse{
		JobID:    jobID,
		Provider: "all",
		Status:   string(service.StatusPending),
	})
}

func (h *SyncHandler) writeStartSyncError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrInvalidSyncRequest):
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(httpsec.SanitizeDiagnosticText(err.Error())))
	case errors.Is(err, service.ErrSyncNotConfigured):
		h.WriteError(w, http.StatusServiceUnavailable, dto.NotConfiguredError(httpsec.SanitizeDiagnosticText(err.Error())))
	case errors.Is(err, service.ErrServiceShuttingDown), errors.Is(err, service.ErrTargetDiscoveryNotConfigured):
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError(err.Error()))
	case errors.Is(err, service.ErrSyncAlreadyRunning):
		h.WriteError(w, http.StatusConflict, dto.APIError{
			Code:    "sync_conflict",
			Message: err.Error(),
		})
	default:
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
	}
}

// ApplySync handles POST /api/sync/{jobId}/apply - commits a staged dry-run
// sync proposal with optional per-item category overrides to Monarch.
func (h *SyncHandler) ApplySync(w http.ResponseWriter, r *http.Request) {
	jobID := strings.TrimSpace(chi.URLParam(r, "jobId"))
	if jobID == "" {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("job ID is required"))
		return
	}

	var req dto.ApplySyncProposalRequest
	if !h.DecodeJSONBody(w, r, maxSyncRequestBytes, false, &req) {
		return
	}

	saveOverrides := true
	if req.SaveOverrides != nil {
		saveOverrides = *req.SaveOverrides
	}

	overrides := make([]appsync.ItemOverrideInput, 0, len(req.Overrides))
	for _, ov := range req.Overrides {
		overrides = append(overrides, appsync.ItemOverrideInput{
			OrderID:      ov.OrderID,
			Provider:     ov.Provider,
			Account:      ov.Account,
			Kind:         ov.Kind,
			ItemName:     ov.ItemName,
			ItemIndex:    ov.ItemIndex,
			CategoryID:   ov.CategoryID,
			CategoryName: ov.CategoryName,
		})
	}

	res, err := h.syncService.ApplyStagedProposal(r.Context(), jobID, service.ApplyProposalRequest{
		ProposalHash:  req.ProposalHash,
		Confirm:       req.Confirm,
		SaveOverrides: saveOverrides,
		Overrides:     overrides,
	})
	if err != nil {
		h.writeApplySyncError(w, err)
		return
	}

	h.WriteJSON(w, http.StatusAccepted, dto.ApplySyncProposalResponse{
		JobID:        res.JobID,
		SourceJobID:  res.SourceJobID,
		Provider:     res.Provider,
		Account:      res.Account,
		Status:       string(res.Status),
		ProposalHash: res.ProposalHash,
	})
}

func (h *SyncHandler) writeApplySyncError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrJobNotFound):
		h.WriteError(w, http.StatusNotFound, dto.NotFoundError("sync job"))
	case errors.Is(err, service.ErrInvalidApplyRequest), errors.Is(err, service.ErrInvalidSyncRequest):
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(httpsec.SanitizeDiagnosticText(err.Error())))
	case errors.Is(err, service.ErrProposalNotStaged):
		h.WriteError(w, http.StatusConflict, dto.NewAPIError(dto.ErrCodeProposalNotStaged, httpsec.SanitizeDiagnosticText(err.Error())))
	case errors.Is(err, service.ErrProposalExpired):
		h.WriteError(w, http.StatusConflict, dto.NewAPIError(dto.ErrCodeProposalExpired, httpsec.SanitizeDiagnosticText(err.Error())))
	case errors.Is(err, service.ErrProposalAlreadyApplied):
		h.WriteError(w, http.StatusConflict, dto.NewAPIError(dto.ErrCodeProposalAlreadyApplied, httpsec.SanitizeDiagnosticText(err.Error())))
	case errors.Is(err, service.ErrProposalStale):
		h.WriteError(w, http.StatusConflict, dto.NewAPIError(dto.ErrCodeProposalStale, httpsec.SanitizeDiagnosticText(err.Error())))
	case errors.Is(err, service.ErrSyncAlreadyRunning):
		h.WriteError(w, http.StatusConflict, dto.APIError{
			Code:    "sync_conflict",
			Message: httpsec.SanitizeDiagnosticText(err.Error()),
		})
	case errors.Is(err, service.ErrSyncNotConfigured):
		h.WriteError(w, http.StatusServiceUnavailable, dto.NotConfiguredError(httpsec.SanitizeDiagnosticText(err.Error())))
	case errors.Is(err, service.ErrServiceShuttingDown):
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError(err.Error()))
	default:
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
	}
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
		JobID:       job.ID,
		Provider:    job.Provider,
		Account:     job.Account,
		SourceJobID: job.SourceJobID,
		Status:      string(job.Status),
		DryRun:      job.Request.DryRun,
		StartedAt:   job.StartedAt.Format(time.RFC3339),
		Progress:    toProgressResponse(job.Progress),
	}

	if job.CompletedAt != nil {
		completedAt := job.CompletedAt.Format(time.RFC3339)
		response.CompletedAt = &completedAt
	}

	response.Result = toSyncResultResponse(job.Result)
	response.MultiResult = toMultiSyncResultResponse(job.MultiResult)
	response.StagedProposal = toStagedProposalResponse(job.StagedProposal)

	if job.Error != nil {
		errMsg := httpsec.SanitizeDiagnosticText(job.Error.Error())
		response.Error = &errMsg
	}

	return response
}

func toStagedProposalResponse(sp *service.StagedProposalSummary) *dto.StagedProposalResponse {
	if sp == nil {
		return nil
	}
	out := &dto.StagedProposalResponse{
		ProposalHash:     sp.ProposalHash,
		Status:           string(sp.Status),
		ApplicableOrders: sp.ApplicableOrders,
		StagedAt:         sp.StagedAt.UTC().Format(time.RFC3339),
		ExpiresAt:        sp.ExpiresAt.UTC().Format(time.RFC3339),
		AppliedJobID:     sp.AppliedJobID,
	}
	if sp.AppliedAt != nil {
		t := sp.AppliedAt.UTC().Format(time.RFC3339)
		out.AppliedAt = &t
	}
	return out
}

func toMultiSyncResultResponse(res *appsync.MultiRunResult) *dto.MultiSyncResultResponse {
	if res == nil {
		return nil
	}

	out := &dto.MultiSyncResultResponse{
		TotalProcessed:       res.TotalProcessed,
		TotalPending:         res.TotalPending,
		TotalUnmatched:       res.TotalUnmatched,
		TotalSkipped:         res.TotalSkipped,
		TotalOrderErrors:     res.TotalOrderErrors,
		TotalRefundProcessed: res.TotalRefundProcessed,
		TotalRefundSkipped:   res.TotalRefundSkipped,
		FailedTargets:        res.FailedTargets,
		Sources:              res.Sources,
		ReviewThreshold:      res.ReviewThreshold,
		Targets:              make([]dto.MultiSyncTargetResultResponse, 0, len(res.Targets)),
		SkippedTargets:       make([]targets.SkippedTarget, 0, len(res.Skipped)),
	}

	if res.Preflight.HasData() {
		pf := res.Preflight
		out.Preflight = &pf
	}

	for _, tr := range res.Targets {
		entry := dto.MultiSyncTargetResultResponse{
			Provider:    tr.Target.Provider,
			Account:     tr.Target.Account,
			DisplayName: tr.Target.DisplayName,
			DurationMs:  tr.Duration.Milliseconds(),
			OK:          tr.OK(),
			Result:      toSyncResultResponse(tr.Result),
			FixHint:     httpsec.SanitizeDiagnosticText(tr.FixHint),
		}
		if tr.Result != nil {
			entry.RunID = tr.Result.RunID
		}
		if tr.Err != nil {
			entry.Error = httpsec.SanitizeDiagnosticText(tr.Err.Error())
		}
		out.Targets = append(out.Targets, entry)
	}

	for _, sk := range res.Skipped {
		sk.Detail = httpsec.SanitizeDiagnosticText(sk.Detail)
		out.SkippedTargets = append(out.SkippedTargets, sk)
	}

	return out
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
		Sources:              res.Sources,
		ReviewThreshold:      res.ReviewThreshold,
		OrderReports:         appsync.FormatOrderReports(res.OrderReports, res.ReviewThreshold, httpsec.SanitizeDiagnosticText),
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

// toProgressResponse converts progress to API response.
func toProgressResponse(progress service.SyncProgress) dto.SyncProgressResponse {
	return dto.SyncProgressResponse{
		CurrentPhase:     progress.CurrentPhase,
		TotalOrders:      progress.TotalOrders,
		ProcessedOrders:  progress.ProcessedOrders,
		SkippedOrders:    progress.SkippedOrders,
		ErroredOrders:    progress.ErroredOrders,
		TargetsTotal:     progress.TargetsTotal,
		TargetsCompleted: progress.TargetsCompleted,
		CurrentTarget:    progress.CurrentTarget,
		LastUpdate:       progress.LastUpdate.Format(time.RFC3339),
	}
}
