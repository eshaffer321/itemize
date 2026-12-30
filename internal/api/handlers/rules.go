package handlers

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/api/dto"
	apprules "github.com/eshaffer321/itemize/internal/application/rules"
)

// RulesHandler handles GET /api/rules and POST /api/rules.
type RulesHandler struct {
	*Base
	rulesService *apprules.Service
	logger       *slog.Logger
}

// NewRulesHandler creates a categorization rules handler backed by rulesService.
func NewRulesHandler(rulesService *apprules.Service, logger *slog.Logger) *RulesHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &RulesHandler{
		Base:         &Base{},
		rulesService: rulesService,
		logger:       logger,
	}
}

// List handles GET /api/rules.
func (h *RulesHandler) List(w http.ResponseWriter, _ *http.Request) {
	if h.rulesService == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("rules service is not configured"))
		return
	}

	res := h.rulesService.List()
	items := make([]dto.RuleItemResponse, 0, len(res.Rules))
	for _, r := range res.Rules {
		items = append(items, toRuleItemResponse(r))
	}

	h.WriteJSON(w, http.StatusOK, dto.RulesListResponse{
		Rules:  items,
		Counts: toRulesCountResponse(res.Counts),
		Valid:  res.Valid,
		Error:  res.Error,
	})
}

// Accept handles POST /api/rules.
func (h *RulesHandler) Accept(w http.ResponseWriter, r *http.Request) {
	if h.rulesService == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("rules service is not configured"))
		return
	}

	var req dto.AcceptRuleRequest
	if !h.DecodeJSONBody(w, r, maxJSONRequestBytes, false, &req) {
		return
	}

	res, err := h.rulesService.Accept(apprules.AcceptInput{
		Exact:    req.Exact,
		Contains: req.Contains,
		Provider: req.Provider,
		Category: req.Category,
	})
	if err != nil {
		switch {
		case errors.Is(err, apprules.ErrInvalidRule):
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(httpsec.SanitizeDiagnosticText(err.Error())))
		case errors.Is(err, apprules.ErrDuplicateRule):
			h.WriteError(w, http.StatusConflict, dto.ConflictError(httpsec.SanitizeDiagnosticText(err.Error())))
		case errors.Is(err, apprules.ErrInvalidConfig):
			h.WriteError(w, http.StatusUnprocessableEntity, dto.ValidationError(httpsec.SanitizeDiagnosticText(err.Error())))
		default:
			h.logger.Error("failed to persist categorization rule", slog.Any("error", err))
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		}
		return
	}

	h.WriteJSON(w, http.StatusCreated, dto.AcceptRuleResponse{
		Rule:   toRuleItemResponse(res.Rule),
		Counts: toRulesCountResponse(res.Counts),
	})
}

func toRuleItemResponse(r apprules.RuleItem) dto.RuleItemResponse {
	return dto.RuleItemResponse{
		Index:     r.Index,
		MatchType: dto.RuleMatchType(r.MatchType),
		Pattern:   r.Pattern,
		Provider:  r.Provider,
		Category:  r.Category,
	}
}

func toRulesCountResponse(c apprules.Counts) dto.RulesCountResponse {
	return dto.RulesCountResponse{
		Total:    c.Total,
		Exact:    c.Exact,
		Contains: c.Contains,
		Regex:    c.Regex,
	}
}
