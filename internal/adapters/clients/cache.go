package clients

import (
	"log/slog"

	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// StorageCache adapts storage.CategoryCacheRepository to categorizer.RichCache
// so recurring items reuse previously assigned categories across CLI runs.
type StorageCache struct {
	repo   storage.CategoryCacheRepository
	logger *slog.Logger
}

var _ categorizer.RichCache = (*StorageCache)(nil)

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
	err := c.repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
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
