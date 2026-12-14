package handlers

import (
	"errors"
	"net/http"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

// CategoriesHandler handles GET /api/categories requests.
type CategoriesHandler struct {
	*Base
	cfg             *config.Config
	monarchProvider MonarchProvider
}

// NewCategoriesHandler creates a categories handler backed by a lazy Monarch
// client provider.
func NewCategoriesHandler(cfg *config.Config, monarchProvider MonarchProvider) *CategoriesHandler {
	return &CategoriesHandler{
		Base:            &Base{},
		cfg:             cfg,
		monarchProvider: monarchProvider,
	}
}

// List handles GET /api/categories.
func (h *CategoriesHandler) List(w http.ResponseWriter, r *http.Request) {
	eligibleOnly, err := parseStrictBoolParam(r, "eligible", false)
	if err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid eligible parameter: must be a boolean"))
		return
	}
	includeDisabled, err := parseStrictBoolParam(r, "include_disabled", false)
	if err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid include_disabled parameter: must be a boolean"))
		return
	}

	if h.monarchProvider == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("Monarch is not configured"))
		return
	}
	mClient, err := h.monarchProvider()
	if err != nil {
		if errors.Is(err, clients.ErrMonarchNotConfigured) {
			h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("Monarch is not configured"))
			return
		}
		if clients.IsRawMonarchAuthError(err) {
			h.WriteError(w, http.StatusBadGateway, dto.MonarchAuthFailedError(""))
			return
		}
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("Monarch client is unavailable"))
		return
	}
	if mClient == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("Monarch is not configured"))
		return
	}

	rawCats, err := clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{}).ListCategories(r.Context())
	if err != nil {
		if clients.IsRawMonarchAuthError(err) {
			h.WriteError(w, http.StatusBadGateway, dto.MonarchAuthFailedError(""))
			return
		}
		h.WriteError(w, http.StatusBadGateway, dto.BadGatewayError("failed to fetch Monarch categories"))
		return
	}

	excluded := make([]string, 0)
	if h.cfg != nil && len(h.cfg.Categorizer.ExcludeCategories) > 0 {
		excluded = append(excluded, h.cfg.Categorizer.ExcludeCategories...)
	}

	eligibleList := clients.EligibleCategories(rawCats, excluded)
	eligibleIDs := make(map[string]struct{}, len(eligibleList))
	for _, cat := range eligibleList {
		eligibleIDs[cat.ID] = struct{}{}
	}

	items := make([]dto.CategoryItemResponse, 0, len(rawCats))
	totalCount := 0
	for _, cat := range rawCats {
		if cat == nil {
			continue
		}
		totalCount++
		_, isEligible := eligibleIDs[cat.ID]
		if eligibleOnly && !isEligible {
			continue
		}
		if !includeDisabled && cat.IsDisabled {
			continue
		}
		items = append(items, dto.CategoryItemResponse{
			CategoryResponse: *toCategoryResponse(cat),
			IsDisabled:       cat.IsDisabled,
			Eligible:         isEligible,
		})
	}

	h.WriteJSON(w, http.StatusOK, dto.CategoryListResponse{
		Categories:         items,
		TotalCount:         totalCount,
		EligibleCount:      len(eligibleList),
		ExcludedCategories: excluded,
	})
}
