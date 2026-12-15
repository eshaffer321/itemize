package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/api/dto"
	appstatus "github.com/eshaffer321/itemize/internal/application/status"
	undosvc "github.com/eshaffer321/itemize/internal/application/undo"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

const (
	undoRequestTimeout = 30 * time.Second
	undoWriteGrace     = 5 * time.Second
)

// UndoHandler handles /api/undo/* endpoints.
type UndoHandler struct {
	*Base
	cfg             *config.Config
	monarchProvider MonarchProvider
	logger          *slog.Logger
	applyMu         sync.Mutex
	timeout         time.Duration
}

// NewUndoHandler creates an undo handler backed by repo, app config, and a lazy
// Monarch client provider.
func NewUndoHandler(repo storage.Repository, cfg *config.Config, monarchProvider MonarchProvider, logger *slog.Logger) *UndoHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &UndoHandler{
		Base:            NewBase(repo),
		cfg:             cfg,
		monarchProvider: monarchProvider,
		logger:          logger,
	}
}

func (h *UndoHandler) requestTimeout() time.Duration {
	if h.timeout > 0 {
		return h.timeout
	}
	return undoRequestTimeout
}

// Snapshots handles GET /api/undo/snapshots/{orderId} offline from local SQLite.
func (h *UndoHandler) Snapshots(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	orderID, ok := decodePathParam(r, "orderId")
	if !ok {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid order ID encoding"))
		return
	}

	svc := &undosvc.Service{
		Store:  h.repo,
		Logger: h.logger,
	}
	res, err := svc.Snapshots(orderID)
	if err != nil {
		switch {
		case errors.Is(err, undosvc.ErrInvalidOptions):
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
		case errors.Is(err, undosvc.ErrOrderNotFound):
			h.WriteError(w, http.StatusNotFound, dto.NotFoundError("order"))
		default:
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		}
		return
	}

	snapshots := make([]dto.UndoSnapshotResponse, 0, len(res.Snapshots))
	for _, snap := range res.Snapshots {
		tagIDs := make([]string, len(snap.OriginalTagIDs))
		copy(tagIDs, snap.OriginalTagIDs)
		snapshots = append(snapshots, dto.UndoSnapshotResponse{
			ID:                   snap.ID,
			TransactionID:        snap.TransactionID,
			Role:                 snap.Role,
			WasSplit:             snap.WasSplit,
			WasConsolidated:      snap.WasConsolidated,
			OriginalAmount:       snap.OriginalAmount,
			OriginalDate:         snap.OriginalDate,
			OriginalMerchantName: snap.OriginalMerchantName,
			OriginalCategoryID:   snap.OriginalCategoryID,
			OriginalCategoryName: snap.OriginalCategoryName,
			OriginalNotes:        snap.OriginalNotes,
			OriginalNeedsReview:  snap.OriginalNeedsReview,
			OriginalTagIDs:       tagIDs,
			OwnerModified:        snap.OwnerModified,
			CapturedAt:           appstatus.FormatRFC3339UTC(snap.CapturedAt),
		})
	}

	h.WriteJSON(w, http.StatusOK, dto.UndoSnapshotsResponse{
		OrderID:         res.OrderID,
		SnapshotOrderID: res.SnapshotOrderID,
		RelatedOrderIDs: nonEmptyStrings(res.RelatedOrderIDs),
		Provider:        res.Provider,
		Status:          res.Status,
		Revertible:      res.Revertible,
		HasSnapshots:    res.HasSnapshots,
		Snapshots:       snapshots,
	})
}

// Plan handles GET /api/undo/plan (read-only preview against live Monarch; no lock).
func (h *UndoHandler) Plan(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	last, err := ParseStrictBoolParam(r, "last", false)
	if err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid last parameter: must be a boolean"))
		return
	}

	opts := undosvc.Options{
		OrderID:  strings.TrimSpace(r.URL.Query().Get("order_id")),
		Last:     last,
		Provider: strings.TrimSpace(r.URL.Query().Get("provider")),
	}
	if err := undosvc.ValidateOptions(opts); err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
		return
	}

	mClient, ok := h.resolveMonarchClient(w, h.monarchProvider)
	if !ok {
		return
	}

	timeout := h.requestTimeout()
	if !h.extendWriteDeadline(w, timeout+undoWriteGrace) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	svc := &undosvc.Service{
		Monarch: clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{Logger: h.logger}),
		Store:   h.repo,
		Logger:  h.logger,
	}
	plan, err := svc.Plan(ctx, opts)
	if err != nil {
		h.writeUndoError(w, err, "failed to plan undo against Monarch")
		return
	}

	h.WriteJSON(w, http.StatusOK, toUndoPlanResponse(plan))
}

// Apply handles POST /api/undo (dry-run preview without lock, or live rollback
// guarded by both an in-process mutex and procguard cross-process file lock).
func (h *UndoHandler) Apply(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	var req dto.UndoRequest
	if !h.DecodeJSONBody(w, r, maxJSONRequestBytes, false, &req) {
		return
	}

	opts := undosvc.Options{
		OrderID:  strings.TrimSpace(req.OrderID),
		Last:     req.Last,
		Provider: strings.TrimSpace(req.Provider),
	}
	if err := undosvc.ValidateOptions(opts); err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
		return
	}

	mClient, ok := h.resolveMonarchClient(w, h.monarchProvider)
	if !ok {
		return
	}

	if !req.DryRun {
		if !h.applyMu.TryLock() {
			h.WriteError(w, http.StatusConflict, dto.UndoConflictError("another undo operation is already in progress (serve:undo); wait for it to finish and try again"))
			return
		}
		defer h.applyMu.Unlock()

		dbPath := ""
		if h.cfg != nil {
			dbPath = h.cfg.Storage.DatabasePath
		}
		lock, err := procguard.TryAcquire(dbPath, "serve:undo")
		if err != nil {
			if errors.Is(err, procguard.ErrLocked) {
				h.WriteError(w, http.StatusConflict, dto.UndoConflictError(err.Error()))
				return
			}
			h.logger.Error("failed to acquire undo database lock", slog.Any("error", err))
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
			return
		}
		defer lock.Release()
	}

	timeout := h.requestTimeout()
	if !h.extendWriteDeadline(w, timeout+undoWriteGrace) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	svc := &undosvc.Service{
		Monarch: clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{Logger: h.logger}),
		Store:   h.repo,
		Logger:  h.logger,
	}
	plan, err := svc.Plan(ctx, opts)
	if err != nil {
		h.writeUndoError(w, err, "failed to plan undo against Monarch")
		return
	}

	planResp := toUndoPlanResponse(plan)
	if req.DryRun {
		h.WriteJSON(w, http.StatusOK, dto.UndoResponse{
			DryRun:   true,
			OrderID:  plan.OrderID,
			Warnings: collectUndoPlanWarnings(plan),
			Plan:     planResp,
		})
		return
	}

	applyRes, err := svc.Apply(ctx, plan)
	if err != nil {
		h.writeUndoError(w, err, "failed to apply undo to Monarch")
		return
	}

	h.WriteJSON(w, http.StatusOK, dto.UndoResponse{
		DryRun:               false,
		OrderID:              applyRes.OrderID,
		TransactionsRestored: applyRes.TransactionsRestored,
		TransactionsUnsplit:  applyRes.TransactionsUnsplit,
		LocalStateReset:      applyRes.LocalStateReset,
		Warnings:             nonEmptyStrings(applyRes.Warnings),
		Plan:                 planResp,
	})
}

func (h *UndoHandler) writeUndoError(w http.ResponseWriter, err error, monarchFallbackMsg string) {
	switch {
	case errors.Is(err, undosvc.ErrInvalidOptions):
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
	case errors.Is(err, undosvc.ErrOrderNotFound):
		h.WriteError(w, http.StatusNotFound, dto.NewAPIError(dto.ErrCodeNotFound, err.Error()))
	case errors.Is(err, undosvc.ErrAlreadyReverted):
		h.WriteError(w, http.StatusConflict, dto.OrderAlreadyRevertedError(err.Error()))
	case errors.Is(err, undosvc.ErrNotRevertible):
		h.WriteError(w, http.StatusConflict, dto.OrderNotRevertibleError(err.Error()))
	case clients.IsRawMonarchAuthError(err):
		h.WriteError(w, http.StatusBadGateway, dto.MonarchAuthFailedError(""))
	case errors.Is(err, clients.ErrMonarchUpstream), errors.Is(err, context.DeadlineExceeded):
		h.WriteError(w, http.StatusBadGateway, dto.BadGatewayError(monarchFallbackMsg))
	default:
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
	}
}

func toUndoPlanResponse(plan *undosvc.Plan) dto.UndoPlanResponse {
	actions := make([]dto.UndoActionResponse, 0, len(plan.Actions))
	for _, a := range plan.Actions {
		changes := make([]dto.UndoFieldChangeResponse, 0, len(a.Changes))
		for _, ch := range a.Changes {
			changes = append(changes, dto.UndoFieldChangeResponse{
				Field:  ch.Field,
				Before: ch.Before,
				After:  ch.After,
			})
		}
		actions = append(actions, dto.UndoActionResponse{
			Kind:                string(a.Kind),
			Role:                a.Role,
			TransactionID:       a.TransactionID,
			TargetTransactionID: a.TargetTransactionID,
			MerchantName:        a.MerchantName,
			Amount:              a.Amount,
			Date:                a.Date,
			NeedUnsplit:         a.NeedUnsplit,
			CurrentSplitCount:   a.CurrentSplitCount,
			Changes:             changes,
			Warnings:            nonEmptyStrings(a.Warnings),
		})
	}

	return dto.UndoPlanResponse{
		OrderID:         plan.OrderID,
		SnapshotOrderID: plan.SnapshotOrderID,
		RelatedOrderIDs: nonEmptyStrings(plan.RelatedOrderIDs),
		Provider:        plan.Provider,
		Status:          plan.Status,
		OrderDate:       appstatus.FormatDate(plan.OrderDate),
		ProcessedAt:     appstatus.FormatRFC3339UTC(plan.ProcessedAt),
		OrderTotal:      plan.OrderTotal,
		HasSnapshots:    plan.HasSnapshots,
		Actions:         actions,
		Warnings:        nonEmptyStrings(plan.Warnings),
	}
}

func collectUndoPlanWarnings(plan *undosvc.Plan) []string {
	var warnings []string
	warnings = append(warnings, plan.Warnings...)
	for _, a := range plan.Actions {
		warnings = append(warnings, a.Warnings...)
	}
	return nonEmptyStrings(warnings)
}

func nonEmptyStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}
