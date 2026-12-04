package sync

import (
	"strings"

	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// configureReview wires (or clears) the interactive reviewer on every handler.
// Handlers are reused across runs, so it is always called, never conditional.
func (o *Orchestrator) configureReview(opts Options) {
	policy := handlers.ReviewPolicy{
		OnlyLowConfidence: opts.ReviewLow,
		ReviewThreshold:   o.reviewThreshold(),
	}
	if o.simpleHandler != nil {
		o.simpleHandler.SetReviewer(opts.Reviewer, policy)
	}
	if o.walmartHandler != nil {
		o.walmartHandler.SetReviewer(opts.Reviewer, policy)
	}
	if o.amazonHandler != nil {
		o.amazonHandler.SetReviewer(opts.Reviewer, policy)
	}
}

// persistReview saves the user's edits to the categorization cache after the
// Monarch write succeeded. Edits the user chose not to save also evict the
// rejected LLM guess so it is not silently reused next run.
func (o *Orchestrator) persistReview(review *handlers.ReviewOutcome) {
	if review == nil || o.storage == nil {
		return
	}
	for _, ov := range review.Overrides {
		_, err := o.storage.UpsertCachedCategoryPreserving(&storage.CategoryCacheEntry{
			CacheKey:     categorizer.NormalizeItemName(ov.ItemName),
			ItemName:     ov.ItemName,
			CategoryID:   ov.CategoryID,
			CategoryName: ov.CategoryName,
			Source:       categorizer.SourceUser,
		})
		if err != nil {
			o.logger.Warn("Failed to save category override", "item", ov.ItemName, "error", err)
			continue
		}
		o.logger.Info("Saved category override", "item", ov.ItemName, "category", ov.CategoryName)
	}
	o.evictLLMGuesses(review.EvictItems)
}

// rollbackReview removes the fresh LLM guesses cached while categorizing an
// order the user skipped, so an unreviewed guess is not trusted next run.
func (o *Orchestrator) rollbackReview(review *handlers.ReviewOutcome) {
	if review == nil {
		return
	}
	o.evictLLMGuesses(review.LLMItems)
}

func (o *Orchestrator) evictLLMGuesses(items []string) {
	if o.storage == nil {
		return
	}
	for _, name := range items {
		key := strings.TrimSpace(categorizer.NormalizeItemName(name))
		if key == "" {
			continue
		}
		if _, err := o.storage.DeleteCachedCategoryIfSource(key, storage.CacheSourceLLM); err != nil {
			o.logger.Warn("Failed to evict LLM cache entry", "item", name, "error", err)
		}
	}
}
