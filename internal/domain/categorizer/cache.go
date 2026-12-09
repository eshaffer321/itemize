package categorizer

import (
	"sync"
)

// MemoryCache is a simple in-memory cache implementation that preserves
// entry provenance and model confidence.
type MemoryCache struct {
	mu    sync.RWMutex
	store map[string]CachedEntry
}

var _ Cache = (*MemoryCache)(nil)

// NewMemoryCache creates a new memory cache
func NewMemoryCache() *MemoryCache {
	return &MemoryCache{
		store: make(map[string]CachedEntry),
	}
}

// GetEntry retrieves the full cached entry with provenance and confidence.
func (c *MemoryCache) GetEntry(key string) (CachedEntry, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	entry, found := c.store[key]
	return entry, found
}

// SetEntry stores an LLM categorization along with its model confidence,
// without overwriting an existing user/learned entry.
func (c *MemoryCache) SetEntry(key, _, categoryID, _, _ string, confidence float64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if existing, ok := c.store[key]; ok && (existing.Source == SourceUser || existing.Source == SourceLearned) {
		return
	}
	c.store[key] = CachedEntry{
		CategoryID:    categoryID,
		Source:        SourceLLM,
		Confidence:    clampConfidence(confidence),
		HasConfidence: true,
	}
}

// ReplaceStaleEntry overwrites an existing entry—including confirmed user or
// learned entries whose category was retired—with an active LLM replacement.
func (c *MemoryCache) ReplaceStaleEntry(key, _, categoryID, _, _ string, confidence float64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.store[key] = CachedEntry{
		CategoryID:    categoryID,
		Source:        SourceLLM,
		Confidence:    clampConfidence(confidence),
		HasConfidence: true,
	}
}

// Clear removes all entries from cache
func (c *MemoryCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.store = make(map[string]CachedEntry)
}

// Size returns the number of cached entries
func (c *MemoryCache) Size() int {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return len(c.store)
}
