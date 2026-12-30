package handlers

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/eshaffer321/itemize/internal/api/dto"
	appcache "github.com/eshaffer321/itemize/internal/application/cache"
	appstatus "github.com/eshaffer321/itemize/internal/application/status"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// CacheHandler handles /api/cache category cache inspection, deletion, clearing,
// and deterministic rule suggestion endpoints.
type CacheHandler struct {
	*Base
	cfg          *config.Config
	effectiveCfg func() *config.Config
}

// NewCacheHandler creates a cache handler backed by repo and optional app config.
// When effectiveCfg is non-nil and returns a non-nil *config.Config, it is used
// in place of static cfg so rule suggestions reflect live /api/rules updates.
func NewCacheHandler(repo storage.Repository, cfg *config.Config, effectiveCfg func() *config.Config) *CacheHandler {
	return &CacheHandler{
		Base:         NewBase(repo),
		cfg:          cfg,
		effectiveCfg: effectiveCfg,
	}
}

// List handles GET /api/cache.
func (h *CacheHandler) List(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	q, ok := h.parseQueryParams(w, r)
	if !ok {
		return
	}

	limit, err := parsePositiveIntParam(q, "limit", appcache.DefaultListLimit, appcache.MaxListLimit)
	if err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
		return
	}

	source, err := appcache.ValidateSourceFilter(q.Get("source"))
	if err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
		return
	}

	var needsReview *bool
	if rawNeedsReview := strings.TrimSpace(q.Get("needs_review")); rawNeedsReview != "" {
		parsed, parseErr := strconv.ParseBool(rawNeedsReview)
		if parseErr != nil {
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid needs_review parameter: must be a boolean"))
			return
		}
		needsReview = &parsed
	}

	query := strings.TrimSpace(q.Get("q"))
	threshold := appcache.ResolveReviewThreshold(resolveEffectiveConfig(h.cfg, h.effectiveCfg))
	rows, err := h.repo.ListCachedCategoriesFiltered(storage.CategoryCacheFilter{
		Query:           query,
		Source:          source,
		NeedsReview:     needsReview,
		ReviewThreshold: threshold,
		Limit:           limit,
	})
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	entries := make([]dto.CacheEntryResponse, 0, len(rows))
	for _, e := range rows {
		entries = append(entries, toCacheEntryResponse(e, threshold))
	}

	h.WriteJSON(w, http.StatusOK, dto.CacheListResponse{
		Entries:     entries,
		Count:       len(entries),
		Query:       query,
		Source:      source,
		NeedsReview: needsReview,
	})
}

// Upsert handles PUT /api/cache - persists a manual user-provenance category override.
func (h *CacheHandler) Upsert(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	var req dto.CacheUpsertRequest
	if !h.DecodeJSONBody(w, r, maxJSONRequestBytes, false, &req) {
		return
	}

	entry, err := appcache.UpsertUserOverride(h.repo, appcache.UpsertUserOverrideInput{
		CacheKey:     req.CacheKey,
		ItemName:     req.ItemName,
		CategoryID:   req.CategoryID,
		CategoryName: req.CategoryName,
	})
	if err != nil {
		if errors.Is(err, appcache.ErrInvalidParam) {
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
			return
		}
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	threshold := appcache.ResolveReviewThreshold(resolveEffectiveConfig(h.cfg, h.effectiveCfg))
	h.WriteJSON(w, http.StatusOK, dto.CacheUpsertResponse{
		Entry: toCacheEntryResponse(*entry, threshold),
	})
}

func toCacheEntryResponse(e storage.CategoryCacheEntry, threshold float64) dto.CacheEntryResponse {
	source := strings.TrimSpace(e.Source)
	if source == "" {
		source = storage.CacheSourceLLM
	}
	eval := appcache.EvaluateConfidence(source, e.Confidence, threshold)
	return dto.CacheEntryResponse{
		CacheKey:     e.CacheKey,
		ItemName:     e.ItemName,
		CategoryID:   e.CategoryID,
		CategoryName: e.CategoryName,
		Source:       source,
		Confidence:   eval.Confidence,
		NeedsReview:  eval.NeedsReview,
		Model:        e.Model,
		HitCount:     e.HitCount,
		CreatedAt:    appstatus.FormatRFC3339UTC(e.CreatedAt),
		UpdatedAt:    appstatus.FormatRFC3339UTC(e.UpdatedAt),
		LastUsedAt:   appstatus.FormatRFC3339UTC(e.LastUsedAt),
	}
}

// Delete handles DELETE /api/cache?key=... or DELETE /api/cache?pattern=...
// (strictly mutually exclusive).
func (h *CacheHandler) Delete(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	q, ok := h.parseQueryParams(w, r)
	if !ok {
		return
	}
	keys, hasKey := q["key"]
	patterns, hasPattern := q["pattern"]
	if hasKey && hasPattern {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("provide either key or pattern, not both"))
		return
	}
	if !hasKey && !hasPattern {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("either key or pattern query parameter is required"))
		return
	}

	if hasKey {
		if len(keys) != 1 {
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("key parameter must not be repeated"))
			return
		}
		key := strings.ToLower(strings.TrimSpace(keys[0]))
		if key == "" {
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("key parameter must not be blank"))
			return
		}
		deleted, err := h.repo.DeleteCachedCategory(key)
		if err != nil {
			h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
			return
		}
		if !deleted {
			h.WriteError(w, http.StatusNotFound, dto.NotFoundError("cache entry"))
			return
		}
		h.WriteJSON(w, http.StatusOK, dto.CacheDeleteResponse{
			Deleted: 1,
			Key:     key,
		})
		return
	}

	if len(patterns) != 1 {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("pattern parameter must not be repeated"))
		return
	}
	pattern := strings.TrimSpace(patterns[0])
	if pattern == "" {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("pattern parameter must not be blank"))
		return
	}
	deleted, err := h.repo.DeleteCachedCategories(pattern)
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}
	h.WriteJSON(w, http.StatusOK, dto.CacheDeleteResponse{
		Deleted: deleted,
		Pattern: pattern,
	})
}

// Clear handles POST /api/cache/clear.
func (h *CacheHandler) Clear(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	var req struct{}
	if !h.DecodeJSONBody(w, r, maxJSONRequestBytes, true, &req) {
		return
	}

	cleared, err := h.repo.ClearCategoryCache()
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}
	h.WriteJSON(w, http.StatusOK, dto.CacheClearResponse{
		Cleared: cleared,
	})
}

// SuggestRules handles GET /api/cache/suggest-rules.
func (h *CacheHandler) SuggestRules(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	q, ok := h.parseQueryParams(w, r)
	if !ok {
		return
	}

	minHits, err := parsePositiveIntParam(q, "min_hits", categorizer.DefaultSuggestMinHits, 0)
	if err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
		return
	}
	limit, err := parsePositiveIntParam(q, "limit", categorizer.DefaultSuggestLimit, appcache.MaxSuggestLimit)
	if err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError(err.Error()))
		return
	}

	var existingRules []config.CategorizationRule
	if cfg := resolveEffectiveConfig(h.cfg, h.effectiveCfg); cfg != nil {
		existingRules = cfg.Categorizer.Rules
	}
	suggestions, err := appcache.SuggestRules(h.repo, appcache.SuggestRulesOptions{
		MinHits:       minHits,
		Limit:         limit,
		ExistingRules: existingRules,
	})
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	out := make([]dto.SuggestedRuleResponse, 0, len(suggestions))
	for _, s := range suggestions {
		out = append(out, dto.SuggestedRuleResponse{
			Exact:      s.Exact,
			Contains:   s.Contains,
			Category:   s.Category,
			TotalHits:  s.TotalHits,
			MatchCount: s.MatchCount,
			Sources:    slices.Clone(s.Sources),
			Examples:   slices.Clone(s.Examples),
		})
	}

	h.WriteJSON(w, http.StatusOK, dto.CacheSuggestRulesResponse{
		Suggestions: out,
		Count:       len(out),
		MinHits:     minHits,
		Limit:       limit,
	})
}

func (h *CacheHandler) parseQueryParams(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid query string"))
		return nil, false
	}
	return q, true
}
