package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/api/middleware"
	learnsvc "github.com/eshaffer321/itemize/internal/application/learn"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

const (
	defaultLearnDays    = 30
	maxLearnDays        = 365
	learnRequestTimeout = 60 * time.Second
	learnWriteGrace     = 5 * time.Second
)

// LearnHandler handles POST /api/learn requests.
type LearnHandler struct {
	*Base
	cfg             *config.Config
	monarchProvider MonarchProvider
	logger          *slog.Logger
	effectiveCfg    func() *config.Config
	timeout         time.Duration
	now             func() time.Time
}

// NewLearnHandler creates a learn handler backed by repo, app config, and a
// lazy Monarch client provider. When effectiveCfg is non-nil and returns a
// non-nil *config.Config, it is used in place of static cfg so rule updates
// take effect immediately.
func NewLearnHandler(
	repo storage.Repository,
	cfg *config.Config,
	monarchProvider MonarchProvider,
	logger *slog.Logger,
	effectiveCfg func() *config.Config,
) *LearnHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &LearnHandler{
		Base:            NewBase(repo),
		cfg:             cfg,
		monarchProvider: monarchProvider,
		logger:          logger,
		effectiveCfg:    effectiveCfg,
	}
}

func (h *LearnHandler) requestTimeout() time.Duration {
	if h.timeout > 0 {
		return h.timeout
	}
	return learnRequestTimeout
}

// Run handles POST /api/learn.
func (h *LearnHandler) Run(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	var req dto.LearnRequest
	if !h.DecodeJSONBody(w, r, maxJSONRequestBytes, true, &req) {
		return
	}

	if req.Days < 0 || req.Days > maxLearnDays {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("days must be between 1 and 365"))
		return
	}
	days := req.Days
	if days == 0 {
		days = defaultLearnDays
	}

	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if provider != "" && !slices.Contains(targets.AllProviders, provider) {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(fmt.Sprintf("unknown provider %q (valid: %s)", req.Provider, strings.Join(targets.AllProviders, ", "))))
		return
	}

	mClient, ok := h.resolveMonarchClient(w, h.monarchProvider)
	if !ok {
		return
	}

	svc, err := learnsvc.NewService(mClient, h.repo, resolveEffectiveConfig(h.cfg, h.effectiveCfg), h.logger)
	if err != nil {
		h.logger.Error("failed to initialize learn service", slog.Any("error", err))
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}
	svc.Now = h.now

	timeout := h.requestTimeout()
	if !middleware.SetWriteDeadline(w, timeout+learnWriteGrace) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	plan, err := svc.Plan(ctx, learnsvc.Options{
		Days:             days,
		Provider:         provider,
		IncludeMultiItem: req.IncludeMultiItem,
	})
	if err != nil {
		if h.handleMonarchError(w, err, "failed to scan Monarch transactions for learning") {
			return
		}
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	var applyRes learnsvc.ApplyResult
	if !req.DryRun && len(plan.Proposals) > 0 {
		applyRes, err = svc.Apply(ctx, plan.Proposals)
		if err != nil {
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
			return
		}
	}

	proj := learnsvc.Project(plan, applyRes)
	h.WriteJSON(w, http.StatusOK, dto.LearnResponse{
		DryRun:           req.DryRun,
		Days:             days,
		Provider:         provider,
		IncludeMultiItem: req.IncludeMultiItem,
		Summary:          proj.Summary,
		Proposals:        proj.Proposals,
		Skips:            proj.Skips,
	})
}
