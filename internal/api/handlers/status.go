package handlers

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/status"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// StatusHandler handles GET /api/status requests.
type StatusHandler struct {
	*Base
	cfg             *config.Config
	doctorDeps      *doctor.Deps
	monarchProvider MonarchProvider
	syncAvailable   bool
}

// NewStatusHandler creates a status handler backed by offline SQLite queries
// and offline subsystem readiness probes.
func NewStatusHandler(
	repo storage.Repository,
	cfg *config.Config,
	doctorDeps *doctor.Deps,
	monarchProvider MonarchProvider,
	syncAvailable bool,
) *StatusHandler {
	return &StatusHandler{
		Base:            NewBase(repo),
		cfg:             cfg,
		doctorDeps:      doctorDeps,
		monarchProvider: monarchProvider,
		syncAvailable:   syncAvailable,
	}
}

// Get handles GET /api/status.
func (h *StatusHandler) Get(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	days := status.DefaultDays
	if raw := strings.TrimSpace(r.URL.Query().Get("days")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid days parameter: must be a non-negative integer"))
			return
		}
		if parsed > status.MaxDays {
			parsed = status.MaxDays
		}
		days = parsed
	}

	provider := strings.TrimSpace(r.URL.Query().Get("provider"))
	report, err := status.Build(h.repo, status.Options{
		Provider: provider,
		Days:     days,
	})
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	resp := dto.StatusResponse{
		Provider:          report.Provider,
		Days:              report.Days,
		LastRuns:          toStatusRunResponses(report.LastRuns),
		PendingOrders:     toStatusOrderResponses(report.PendingOrders),
		ProvisionalOrders: toStatusOrderResponses(report.ProvisionalOrders),
		FailedOrders:      toStatusOrderResponses(report.FailedOrders),
		Counts: dto.StatusCountsResponse{
			Pending:        report.Counts.Pending,
			Provisional:    report.Counts.Provisional,
			Failed:         report.Counts.Failed,
			UnmatchedOpen:  report.Counts.UnmatchedOpen,
			UnmatchedStale: report.Counts.UnmatchedStale,
		},
		Subsystems: dto.StatusSubsystemsResponse{
			StorageOK:         true,
			MonarchConfigured: h.isMonarchConfigured(r.Context()),
			LLMConfigured:     h.isLLMConfigured(r.Context()),
			SyncAvailable:     h.syncAvailable,
		},
	}

	h.WriteJSON(w, http.StatusOK, resp)
}

func (h *StatusHandler) effectiveConfig() *config.Config {
	if h.cfg != nil {
		return h.cfg
	}
	return &config.Config{}
}

func (h *StatusHandler) isMonarchConfigured(ctx context.Context) bool {
	if h.monarchProvider != nil {
		c, err := h.monarchProvider()
		return err == nil && c != nil
	}
	if h.doctorDeps != nil && h.doctorDeps.CheckMonarch != nil {
		_, err := h.doctorDeps.CheckMonarch(ctx, h.effectiveConfig(), true)
		return err == nil
	}
	return false
}

func (h *StatusHandler) isLLMConfigured(ctx context.Context) bool {
	if h.doctorDeps != nil && h.doctorDeps.CheckLLM != nil {
		_, err := h.doctorDeps.CheckLLM(ctx, h.effectiveConfig(), true)
		return err == nil
	}
	return false
}

func toStatusRunResponses(runs []status.ProviderRunStatus) []dto.StatusRunResponse {
	out := make([]dto.StatusRunResponse, 0, len(runs))
	for _, r := range runs {
		out = append(out, dto.StatusRunResponse{
			Provider:        r.Provider,
			RunID:           r.RunID,
			StartedAt:       r.StartedAt,
			CompletedAt:     r.CompletedAt,
			Status:          r.Status,
			DryRun:          r.DryRun,
			OrdersFound:     r.OrdersFound,
			OrdersProcessed: r.OrdersProcessed,
			OrdersSkipped:   r.OrdersSkipped,
			OrdersErrored:   r.OrdersErrored,
		})
	}
	return out
}

func toStatusOrderResponses(orders []status.OrderSummary) []dto.StatusOrderResponse {
	out := make([]dto.StatusOrderResponse, 0, len(orders))
	for _, o := range orders {
		orderDate := ""
		if !o.OrderDate.IsZero() {
			orderDate = o.OrderDate.Format("2006-01-02")
		}
		processedAt := ""
		if !o.ProcessedAt.IsZero() {
			processedAt = o.ProcessedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, dto.StatusOrderResponse{
			OrderID:       o.OrderID,
			Provider:      o.Provider,
			OrderDate:     orderDate,
			ProcessedAt:   processedAt,
			OrderTotal:    o.OrderTotal,
			Status:        o.Status,
			Reason:        httpsec.SanitizeDiagnosticText(o.Reason),
			TransactionID: o.TransactionID,
			DryRun:        o.DryRun,
		})
	}
	return out
}
