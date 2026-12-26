package handlers

import (
	"cmp"
	"net/http"
	"slices"
	"strconv"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

const defaultStatsDaysBack = 30

// StatsHandler handles stats-related HTTP requests.
type StatsHandler struct {
	*Base
}

// NewStatsHandler creates a new stats handler.
func NewStatsHandler(repo storage.Repository) *StatsHandler {
	return &StatsHandler{
		Base: NewBase(repo),
	}
}

// Get handles GET /api/stats - returns aggregate statistics.
func (h *StatsHandler) Get(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		h.WriteError(w, http.StatusServiceUnavailable, dto.ServiceUnavailableError("storage is not configured"))
		return
	}

	daysBack := defaultStatsDaysBack
	if raw := r.URL.Query().Get("days_back"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			h.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid days_back parameter: must be a non-negative integer"))
			return
		}
		daysBack = parsed
	}

	stats, err := h.repo.GetStats(daysBack)
	if err != nil {
		h.WriteError(w, http.StatusInternalServerError, dto.InternalError())
		return
	}

	// Convert provider stats map to a deterministically sorted slice.
	providers := make([]dto.ProviderStatsResponse, 0, len(stats.ProviderStats))
	for provider, pStats := range stats.ProviderStats {
		providers = append(providers, dto.ProviderStatsResponse{
			Provider:         provider,
			Count:            pStats.Count,
			SuccessCount:     pStats.SuccessCount,
			ProvisionalCount: pStats.ProvisionalCount,
			TotalAmount:      pStats.TotalAmount,
		})
	}
	slices.SortFunc(providers, func(a, b dto.ProviderStatsResponse) int {
		return cmp.Compare(a.Provider, b.Provider)
	})

	response := dto.StatsResponse{
		WindowDays:         stats.WindowDays,
		TotalProcessed:     stats.TotalProcessed,
		SuccessCount:       stats.SuccessCount,
		ProvisionalCount:   stats.ProvisionalCount,
		FailedCount:        stats.FailedCount,
		PendingCount:       stats.PendingCount,
		RevertedCount:      stats.RevertedCount,
		SkippedCount:       stats.SkippedCount,
		OtherCount:         stats.OtherCount,
		DryRunCount:        stats.DryRunCount,
		TotalAmount:        stats.TotalAmount,
		AverageOrderAmount: stats.AverageOrderAmount,
		TotalSplits:        stats.TotalSplits,
		ProviderStats:      providers,
	}

	h.WriteJSON(w, http.StatusOK, response)
}
