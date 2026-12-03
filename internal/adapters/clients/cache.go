package clients

import (
	"log/slog"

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
	_ categorizer.RichCache       = (*StorageCache)(nil)
	_ categorizer.ExampleProvider = (*StorageCache)(nil)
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

// Set stores a category mapping with minimal metadata.
func (c *StorageCache) Set(key, categoryID string) {
	c.SetDetailed(key, key, categoryID, "", "")
}

// SetDetailed stores a category mapping along with display and model metadata.
func (c *StorageCache) SetDetailed(key, itemName, categoryID, categoryName, model string) {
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
