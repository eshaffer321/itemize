package clients

import (
	"log/slog"
	"math"

	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// maxFewShotCandidateLoad bounds how many confirmed (user/learned) rows
// StorageCache loads from SQLite for domain few-shot ranking.
const maxFewShotCandidateLoad = 500

// StorageCache adapts storage.CategoryCacheRepository to categorizer.RichCache
// and categorizer.ExampleProvider so recurring items reuse previously assigned
// categories and confirmed examples inform future LLM prompts.
type StorageCache struct {
	repo   storage.CategoryCacheRepository
	logger *slog.Logger
}

var (
	_ categorizer.RichCache             = (*StorageCache)(nil)
	_ categorizer.ProvenanceCache       = (*StorageCache)(nil)
	_ categorizer.StaleCacheHealer      = (*StorageCache)(nil)
	_ categorizer.StaleConfidenceHealer = (*StorageCache)(nil)
	_ categorizer.ExampleProvider       = (*StorageCache)(nil)
)

// NewStorageCache creates a persistent categorizer cache backed by repo.
func NewStorageCache(repo storage.CategoryCacheRepository, logger *slog.Logger) *StorageCache {
	if logger == nil {
		logger = slog.Default()
	}
	return &StorageCache{
		repo:   repo,
		logger: logger,
	}
}

// Get retrieves the cached Monarch category ID for key.
func (c *StorageCache) Get(key string) (string, bool) {
	if c == nil || c.repo == nil {
		return "", false
	}
	entry, err := c.repo.GetCachedCategory(key)
	if err != nil {
		c.logger.Warn("Failed to read categorization cache; falling back to LLM", "key", key, "error", err)
		return "", false
	}
	if entry == nil || entry.CategoryID == "" {
		return "", false
	}
	return entry.CategoryID, true
}

// GetEntry retrieves the cached category ID along with provenance and model
// confidence so unconfirmed LLM guesses retain their uncertainty on cache hits.
func (c *StorageCache) GetEntry(key string) (categorizer.CachedEntry, bool) {
	if c == nil || c.repo == nil {
		return categorizer.CachedEntry{}, false
	}
	entry, err := c.repo.GetCachedCategory(key)
	if err != nil {
		c.logger.Warn("Failed to read categorization cache; falling back to LLM", "key", key, "error", err)
		return categorizer.CachedEntry{}, false
	}
	if entry == nil || entry.CategoryID == "" {
		return categorizer.CachedEntry{}, false
	}
	out := categorizer.CachedEntry{
		CategoryID: entry.CategoryID,
		Source:     entry.Source,
	}
	if entry.Confidence != nil && !math.IsNaN(*entry.Confidence) && !math.IsInf(*entry.Confidence, 0) {
		out.Confidence = *entry.Confidence
		out.HasConfidence = true
	}
	return out, true
}

// Set stores a category mapping with minimal metadata.
func (c *StorageCache) Set(key, categoryID string) {
	c.SetDetailed(key, key, categoryID, "", "")
}

// SetDetailed stores a category mapping along with display and model metadata.
func (c *StorageCache) SetDetailed(key, itemName, categoryID, categoryName, model string) {
	c.setEntry(key, itemName, categoryID, categoryName, model, nil)
}

// SetEntry stores an LLM categorization along with display metadata and model confidence.
func (c *StorageCache) SetEntry(key, itemName, categoryID, categoryName, model string, confidence float64) {
	c.setEntry(key, itemName, categoryID, categoryName, model, &confidence)
}

func (c *StorageCache) setEntry(key, itemName, categoryID, categoryName, model string, confidence *float64) {
	if c == nil || c.repo == nil || categoryID == "" {
		return
	}
	// Preserving: an LLM guess must never clobber a user/learned entry.
	_, err := c.repo.UpsertCachedCategoryPreserving(&storage.CategoryCacheEntry{
		CacheKey:     key,
		ItemName:     itemName,
		CategoryID:   categoryID,
		CategoryName: categoryName,
		Source:       "llm",
		Confidence:   confidence,
		Model:        model,
	})
	if err != nil {
		c.logger.Warn("Failed to persist categorization cache entry", "key", key, "error", err)
	}
}

// ReplaceStale overwrites a cache entry whose Monarch category no longer exists
// (deleted, disabled, or excluded) with a fresh active categorization so stale
// user/learned IDs self-heal instead of triggering LLM calls indefinitely.
func (c *StorageCache) ReplaceStale(key, itemName, categoryID, categoryName, model string) {
	c.replaceStale(key, itemName, categoryID, categoryName, model, nil)
}

// ReplaceStaleEntry overwrites a stale cache entry with a fresh active
// categorization and records the new LLM confidence score.
func (c *StorageCache) ReplaceStaleEntry(key, itemName, categoryID, categoryName, model string, confidence float64) {
	c.replaceStale(key, itemName, categoryID, categoryName, model, &confidence)
}

func (c *StorageCache) replaceStale(key, itemName, categoryID, categoryName, model string, confidence *float64) {
	if c == nil || c.repo == nil || categoryID == "" {
		return
	}
	c.logger.Warn("Replacing stale cached category (no longer active in Monarch)", "key", key, "new_category", categoryName)
	if err := c.repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey:     key,
		ItemName:     itemName,
		CategoryID:   categoryID,
		CategoryName: categoryName,
		Source:       storage.CacheSourceLLM,
		Confidence:   confidence,
		Model:        model,
	}); err != nil {
		c.logger.Warn("Failed to replace stale categorization cache entry", "key", key, "error", err)
	}
}

// ListExamples loads confirmed (user/learned) cached entries so the domain
// categorizer can inject relevant few-shot examples into LLM prompts.
func (c *StorageCache) ListExamples() []categorizer.Example {
	if c == nil || c.repo == nil {
		return nil
	}
	entries, err := c.repo.ListCachedCategoriesBySources(
		[]string{storage.CacheSourceUser, storage.CacheSourceLearned},
		maxFewShotCandidateLoad,
	)
	if err != nil {
		c.logger.Warn("Failed to load few-shot examples from categorization cache", "error", err)
		return nil
	}
	examples := make([]categorizer.Example, 0, len(entries))
	for _, e := range entries {
		examples = append(examples, categorizer.Example{
			ItemName:     e.ItemName,
			CategoryID:   e.CategoryID,
			CategoryName: e.CategoryName,
			Source:       e.Source,
			HitCount:     e.HitCount,
		})
	}
	return examples
}
