package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/api/dto"
	learnsvc "github.com/eshaffer321/itemize/internal/application/learn"
	appstatus "github.com/eshaffer321/itemize/internal/application/status"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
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
	timeout         time.Duration
	now             func() time.Time
}

// NewLearnHandler creates a learn handler backed by repo, app config, and a
// lazy Monarch client provider.
func NewLearnHandler(repo storage.Repository, cfg *config.Config, monarchProvider MonarchProvider, logger *slog.Logger) *LearnHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &LearnHandler{
		Base:            NewBase(repo),
		cfg:             cfg,
		monarchProvider: monarchProvider,
		logger:          logger,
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

	var rules []categorizer.Rule
	var excluded []string
	if h.cfg != nil {
		var err error
		rules, err = clients.CompileCategorizerRules(h.cfg.Categorizer.Rules)
		if err != nil {
			h.logger.Error("failed to compile categorizer rules for learn", slog.Any("error", err))
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
			return
		}
		excluded = h.cfg.Categorizer.ExcludeCategories
	}

	timeout := h.requestTimeout()
	if !h.extendWriteDeadline(w, timeout+learnWriteGrace) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	svc := &learnsvc.Service{
		Monarch:  clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{Logger: h.logger}),
		Store:    h.repo,
		Rules:    rules,
		Excluded: excluded,
		Logger:   h.logger,
		Now:      h.now,
	}

	plan, err := svc.Plan(ctx, learnsvc.Options{
		Days:             days,
		Provider:         provider,
		IncludeMultiItem: req.IncludeMultiItem,
	})
	if err != nil {
		switch {
		case clients.IsRawMonarchAuthError(err):
			h.WriteError(w, http.StatusBadGateway, dto.MonarchAuthFailedError(""))
		case errors.Is(err, clients.ErrMonarchUpstream), errors.Is(err, context.DeadlineExceeded):
			h.WriteError(w, http.StatusBadGateway, dto.BadGatewayError("failed to scan Monarch transactions for learning"))
		default:
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		}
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

	proposals := make([]dto.LearnProposalResponse, 0, len(plan.Proposals))
	for _, p := range plan.Proposals {
		proposals = append(proposals, dto.LearnProposalResponse{
			ItemName:        p.ItemName,
			CacheKey:        p.CacheKey,
			OldCategoryID:   p.OldCategoryID,
			OldCategoryName: p.OldCategoryName,
			NewCategoryID:   p.NewCategoryID,
			NewCategoryName: p.NewCategoryName,
			OrderID:         p.OrderID,
			Provider:        p.Provider,
			ProcessedAt:     appstatus.FormatRFC3339UTC(p.ProcessedAt),
		})
	}

	skipCounts := make(map[string]int)
	skips := make([]dto.LearnSkipResponse, 0, len(plan.Skips))
	for _, s := range plan.Skips {
		reason := string(s.Reason)
		skipCounts[reason]++
		skips = append(skips, dto.LearnSkipResponse{
			OrderID:  s.OrderID,
			Provider: s.Provider,
			ItemName: s.ItemName,
			Reason:   reason,
			Detail:   httpsec.SanitizeDiagnosticText(s.Detail),
		})
	}

	h.WriteJSON(w, http.StatusOK, dto.LearnResponse{
		DryRun:           req.DryRun,
		Days:             days,
		Provider:         provider,
		IncludeMultiItem: req.IncludeMultiItem,
		Summary: dto.LearnSummaryResponse{
			RecordsScanned: plan.RecordsScanned,
			Proposals:      len(proposals),
			Skipped:        len(skips),
			Applied:        applyRes.Written,
			Preserved:      applyRes.Preserved,
			SkipCounts:     skipCounts,
		},
		Proposals: proposals,
		Skips:     skips,
	})
}
