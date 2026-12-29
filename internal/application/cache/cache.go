// Package cache provides shared category-cache confidence evaluation, review
// threshold resolution, and deterministic rule-suggestion orchestration for
// both the CLI (`itemize cache`) and the local HTTP API (`/api/cache`).
package cache

import (
	"errors"
	"fmt"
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
	if cfg == nil {
		return categorizer.ResolveReviewThreshold(nil, nil)
	}
	return categorizer.ResolveReviewThreshold(cfg.Categorizer.ReviewThreshold, func() float64 {
		if backend, _, _, err := clients.SelectBackend(cfg, nil); err == nil && backend != nil {
			return backend.Info().DefaultReviewThreshold
		}
		return 0
	})
}

// EvaluateConfidence normalizes a cache entry's confidence score (clamping
// finite values to [0, 1] and dropping NaN/Inf) and determines whether the
// entry needs human review against threshold.
func EvaluateConfidence(source string, confidence *float64, threshold float64) ConfidenceEvaluation {
	threshold = categorizer.ResolveReviewThreshold(&threshold, nil)

	var sanitized *float64
	if confidence != nil {
		if c, ok := categorizer.ClampFiniteConfidence(*confidence); ok {
			sanitized = &c
		}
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

// ValidateSourceFilter normalizes and validates an optional cache source filter.
// Empty input returns ("", nil); valid sources are "user", "learned", and "llm".
func ValidateSourceFilter(raw string) (string, error) {
	clean := strings.ToLower(strings.TrimSpace(raw))
	if clean == "" {
		return "", nil
	}
	switch clean {
	case storage.CacheSourceUser, storage.CacheSourceLearned, storage.CacheSourceLLM:
		return clean, nil
	default:
		return "", fmt.Errorf("%w: invalid source parameter %q (expected user, learned, or llm)", ErrInvalidParam, raw)
	}
}

// UpsertUserOverrideInput describes a manual user category override to persist
// into item_category_cache with user provenance.
type UpsertUserOverrideInput struct {
	CacheKey     string
	ItemName     string
	CategoryID   string
	CategoryName string
}

// UpsertUserOverride validates and persists a user-provenance category override
// via UpsertCachedCategoryPreserving (honoring user > learned > llm precedence)
// and returns the resulting stored entry.
func UpsertUserOverride(repo storage.CategoryCacheRepository, in UpsertUserOverrideInput) (*storage.CategoryCacheEntry, error) {
	if repo == nil {
		return nil, ErrNilRepository
	}
	key := categorizer.NormalizeItemName(in.CacheKey)
	if key == "" {
		key = categorizer.NormalizeItemName(in.ItemName)
	}
	if key == "" {
		return nil, fmt.Errorf("%w: item_name or cache_key is required", ErrInvalidParam)
	}
	categoryID := strings.TrimSpace(in.CategoryID)
	if categoryID == "" {
		return nil, fmt.Errorf("%w: category_id is required", ErrInvalidParam)
	}
	categoryName := strings.TrimSpace(in.CategoryName)
	if categoryName == "" {
		return nil, fmt.Errorf("%w: category_name is required", ErrInvalidParam)
	}

	itemName := strings.TrimSpace(in.ItemName)
	if itemName == "" {
		existing, err := repo.PeekCachedCategory(key)
		if err != nil {
			return nil, fmt.Errorf("lookup existing category cache entry: %w", err)
		}
		if existing != nil && strings.TrimSpace(existing.ItemName) != "" {
			itemName = existing.ItemName
		} else {
			itemName = key
		}
	}

	conf := 1.0
	entry := &storage.CategoryCacheEntry{
		CacheKey:     key,
		ItemName:     itemName,
		CategoryID:   categoryID,
		CategoryName: categoryName,
		Source:       storage.CacheSourceUser,
		Confidence:   &conf,
		Model:        "",
	}
	if _, err := repo.UpsertCachedCategoryPreserving(entry); err != nil {
		return nil, fmt.Errorf("upsert user category override: %w", err)
	}

	stored, err := repo.PeekCachedCategory(key)
	if err != nil {
		return nil, fmt.Errorf("read stored category override: %w", err)
	}
	if stored != nil {
		return stored, nil
	}
	return entry, nil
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
