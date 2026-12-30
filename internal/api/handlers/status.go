package handlers

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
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
	syncLazy        bool
	effectiveCfg    func() *config.Config
}

// NewStatusHandler creates a status handler backed by offline SQLite queries
// and offline subsystem readiness probes. When syncLazy is true (per-job client
// resolution), sync_available requires Monarch and LLM credentials plus valid
// categorizer review-threshold and rule configuration. When effectiveCfg is
// non-nil and returns a non-nil *config.Config, it is used in place of static
// cfg so rule and owner changes take effect immediately.
func NewStatusHandler(
	repo storage.Repository,
	cfg *config.Config,
	doctorDeps *doctor.Deps,
	monarchProvider MonarchProvider,
	syncAvailable bool,
	syncLazy bool,
	effectiveCfg func() *config.Config,
) *StatusHandler {
	return &StatusHandler{
		Base:            NewBase(repo),
		cfg:             cfg,
		doctorDeps:      doctorDeps,
		monarchProvider: monarchProvider,
		syncAvailable:   syncAvailable,
		syncLazy:        syncLazy,
		effectiveCfg:    effectiveCfg,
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
		Provider:         provider,
		Days:             days,
		IncludeUnmatched: true,
	})
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	monarchConfigured := h.isMonarchConfigured(r.Context())
	llmConfigured := h.isLLMConfigured(r.Context())
	syncAvailable := h.syncAvailable && (!h.syncLazy || (monarchConfigured && llmConfigured && h.isSyncConfigValid()))

	resp := dto.StatusResponse{
		Provider:          report.Provider,
		Days:              report.Days,
		LastRuns:          report.LastRuns,
		PendingOrders:     status.FormatOrderSummaries(report.PendingOrders, status.FormatRFC3339UTC, httpsec.SanitizeDiagnosticText),
		ProvisionalOrders: status.FormatOrderSummaries(report.ProvisionalOrders, status.FormatRFC3339UTC, httpsec.SanitizeDiagnosticText),
		FailedOrders:      status.FormatOrderSummaries(report.FailedOrders, status.FormatRFC3339UTC, httpsec.SanitizeDiagnosticText),
		Counts: dto.StatusCountsResponse{
			Pending:        report.Counts.Pending,
			Provisional:    report.Counts.Provisional,
			Failed:         report.Counts.Failed,
			UnmatchedOpen:  report.Counts.UnmatchedOpen,
			UnmatchedStale: report.Counts.UnmatchedStale,
		},
		Subsystems: dto.StatusSubsystemsResponse{
			StorageOK:         true,
			MonarchConfigured: monarchConfigured,
			LLMConfigured:     llmConfigured,
			SyncAvailable:     syncAvailable,
		},
	}

	h.WriteJSON(w, http.StatusOK, resp)
}

func (h *StatusHandler) effectiveConfig() *config.Config {
	if cfg := resolveEffectiveConfig(h.cfg, h.effectiveCfg); cfg != nil {
		return cfg
	}
	return &config.Config{}
}

func (h *StatusHandler) isMonarchConfigured(ctx context.Context) bool {
	if h.doctorDeps != nil && h.doctorDeps.CheckMonarch != nil {
		_, err := h.doctorDeps.CheckMonarch(ctx, h.effectiveConfig(), true)
		return err == nil
	}
	if h.monarchProvider != nil {
		c, err := h.monarchProvider()
		return err == nil && c != nil
	}
	return false
}

func (h *StatusHandler) isSyncConfigValid() bool {
	cfg := h.effectiveConfig()
	if err := config.ValidateReviewThreshold(cfg.Categorizer.ReviewThreshold); err != nil {
		return false
	}
	_, err := clients.CompileCategorizerRules(cfg.Categorizer.Rules)
	return err == nil
}

func (h *StatusHandler) isLLMConfigured(ctx context.Context) bool {
	if h.doctorDeps != nil && h.doctorDeps.CheckLLM != nil {
		_, err := h.doctorDeps.CheckLLM(ctx, h.effectiveConfig(), true)
		return err == nil
	}
	return false
}
