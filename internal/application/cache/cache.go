// Package cache provides shared category-cache confidence evaluation, review
// threshold resolution, and deterministic rule-suggestion orchestration for
// both the CLI (`itemize cache`) and the local HTTP API (`/api/cache`).
package cache

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

const (
	// DefaultListLimit is the default maximum number of cache entries returned.
	DefaultListLimit = 200
	// MaxListLimit is the maximum page size accepted for HTTP cache listings.
	MaxListLimit = 1000
	// MaxSuggestLimit is the maximum number of rule suggestions accepted over HTTP.
	MaxSuggestLimit = 200
)

var (
	// ErrNilRepository indicates no category cache repository was provided.
	ErrNilRepository = errors.New("cache repository is nil")
	// ErrInvalidParam indicates malformed min_hits or limit input.
	ErrInvalidParam = errors.New("invalid cache parameter")
)

// ConfidenceEvaluation captures the normalized confidence and review status of
// a cached item-to-category mapping.
type ConfidenceEvaluation struct {
	// Confidence is the sanitized [0, 1] score, or nil when absent/non-finite.
	Confidence *float64
	// Confirmed is true for human-confirmed ("user" or "learned") entries.
	Confirmed bool
	// NeedsReview is true for non-confirmed entries whose confidence is unknown
	// or below the effective review threshold.
	NeedsReview bool
}

// ResolveReviewThreshold returns the effective low-confidence review threshold:
// explicit valid config override > configured backend default >
// categorizer.LowConfidenceThreshold.
func ResolveReviewThreshold(cfg *config.Config) float64 {
	if cfg != nil && cfg.Categorizer.ReviewThreshold != nil && config.ValidateReviewThreshold(cfg.Categorizer.ReviewThreshold) == nil {
		return *cfg.Categorizer.ReviewThreshold
	}
	if cfg != nil {
		if backend, _, _, err := clients.SelectBackend(cfg, nil); err == nil && backend != nil {
			if dt := backend.Info().DefaultReviewThreshold; dt > 0 {
				return dt
			}
		}
	}
	return categorizer.LowConfidenceThreshold
}

// EvaluateConfidence normalizes a cache entry's confidence score (clamping
// finite values to [0, 1] and dropping NaN/Inf) and determines whether the
// entry needs human review against threshold.
func EvaluateConfidence(source string, confidence *float64, threshold float64) ConfidenceEvaluation {
	if threshold <= 0 || math.IsNaN(threshold) || math.IsInf(threshold, 0) {
		threshold = categorizer.LowConfidenceThreshold
	}

	var sanitized *float64
	if confidence != nil && !math.IsNaN(*confidence) && !math.IsInf(*confidence, 0) {
		c := *confidence
		if c < 0 {
			c = 0
		} else if c > 1 {
			c = 1
		}
		sanitized = &c
	}

	switch strings.ToLower(strings.TrimSpace(source)) {
	case storage.CacheSourceUser, storage.CacheSourceLearned:
		return ConfidenceEvaluation{
			Confidence:  sanitized,
			Confirmed:   true,
			NeedsReview: false,
		}
	default:
		needsReview := sanitized == nil || *sanitized < threshold
		return ConfidenceEvaluation{
			Confidence:  sanitized,
			Confirmed:   false,
			NeedsReview: needsReview,
		}
	}
}

// SuggestRulesOptions configures deterministic rule suggestion orchestration.
type SuggestRulesOptions struct {
	MinHits       int
	Limit         int
	ExistingRules []config.CategorizationRule
}

// SuggestRules loads confirmed ("user"/"learned") and full cache snapshots from
// repo, compiles existing config rules, and returns candidate deterministic
// rules via categorizer.SuggestRules.
func SuggestRules(repo storage.CategoryCacheRepository, opts SuggestRulesOptions) ([]categorizer.SuggestedRule, error) {
	if repo == nil {
		return nil, ErrNilRepository
	}
	if opts.MinHits < 0 {
		return nil, fmt.Errorf("%w: min_hits must be >= 1", ErrInvalidParam)
	}
	if opts.Limit < 0 {
		return nil, fmt.Errorf("%w: limit must be >= 1", ErrInvalidParam)
	}

	minHits := opts.MinHits
	if minHits == 0 {
		minHits = categorizer.DefaultSuggestMinHits
	}
	limit := opts.Limit
	if limit == 0 {
		limit = categorizer.DefaultSuggestLimit
	}

	compiled, err := clients.CompileCategorizerRules(opts.ExistingRules)
	if err != nil {
		return nil, fmt.Errorf("compile existing categorizer rules: %w", err)
	}

	confirmedEntries, err := repo.ListCachedCategoriesBySources([]string{storage.CacheSourceUser, storage.CacheSourceLearned}, 0)
	if err != nil {
		return nil, fmt.Errorf("list confirmed cached categories: %w", err)
	}
	allEntries, err := repo.ListAllCachedCategories()
	if err != nil {
		return nil, fmt.Errorf("list cached categories: %w", err)
	}

	suggestions := categorizer.SuggestRules(
		toCacheEntrySnapshots(confirmedEntries),
		toCacheEntrySnapshots(allEntries),
		categorizer.SuggestRulesOptions{
			MinHits:       minHits,
			Limit:         limit,
			ExistingRules: compiled,
		},
	)
	return suggestions, nil
}

func toCacheEntrySnapshots(entries []storage.CategoryCacheEntry) []categorizer.CacheEntrySnapshot {
	out := make([]categorizer.CacheEntrySnapshot, len(entries))
	for i, e := range entries {
		out[i] = categorizer.CacheEntrySnapshot{
			ItemName:     e.ItemName,
			CategoryID:   e.CategoryID,
			CategoryName: e.CategoryName,
			Source:       e.Source,
			HitCount:     e.HitCount,
		}
	}
	return out
}
