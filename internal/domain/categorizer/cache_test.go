package categorizer

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemoryCache_GetSetEntry(t *testing.T) {
	cache := NewMemoryCache()

	cache.SetEntry("milk", "Milk", "cat_1", "Groceries", "gpt-6-luna", 0.82)

	entry, found := cache.GetEntry("milk")
	assert.True(t, found)
	assert.Equal(t, CachedEntry{CategoryID: "cat_1", Source: SourceLLM, Confidence: 0.82, HasConfidence: true}, entry)

	entry, found = cache.GetEntry("bread")
	assert.False(t, found)
	assert.Equal(t, CachedEntry{}, entry)
}

func TestMemoryCache_SetEntryClampsConfidence(t *testing.T) {
	cache := NewMemoryCache()

	cache.SetEntry("over", "Over", "cat_1", "Groceries", "gpt-6-luna", 1.7)
	cache.SetEntry("under", "Under", "cat_1", "Groceries", "gpt-6-luna", -0.3)

	over, _ := cache.GetEntry("over")
	under, _ := cache.GetEntry("under")
	assert.Equal(t, 1.0, over.Confidence)
	assert.Equal(t, 0.0, under.Confidence)
}

func TestMemoryCache_SetEntryPreservesConfirmedEntries(t *testing.T) {
	for _, source := range []string{SourceUser, SourceLearned} {
		t.Run(source, func(t *testing.T) {
			cache := NewMemoryCache()
			confirmed := CachedEntry{CategoryID: "cat_user", Source: source, Confidence: 1.0, HasConfidence: true}
			cache.store["milk"] = confirmed

			cache.SetEntry("milk", "Milk", "cat_llm", "Snacks", "gpt-6-luna", 0.99)

			entry, found := cache.GetEntry("milk")
			require.True(t, found)
			assert.Equal(t, confirmed, entry, "an LLM guess must never clobber a confirmed entry")
		})
	}
}

func TestMemoryCache_SetEntryOverwritesLLMEntries(t *testing.T) {
	cache := NewMemoryCache()
	cache.SetEntry("milk", "Milk", "cat_old", "Snacks", "gpt-6-luna", 0.40)

	cache.SetEntry("milk", "Milk", "cat_new", "Groceries", "gpt-6-luna", 0.91)

	entry, found := cache.GetEntry("milk")
	require.True(t, found)
	assert.Equal(t, "cat_new", entry.CategoryID)
	assert.InDelta(t, 0.91, entry.Confidence, 1e-9)
}

func TestMemoryCache_ReplaceStaleEntryOverwritesConfirmedEntries(t *testing.T) {
	cache := NewMemoryCache()
	cache.store["milk"] = CachedEntry{CategoryID: "cat_retired", Source: SourceUser, Confidence: 1.0, HasConfidence: true}

	cache.ReplaceStaleEntry("milk", "Milk", "cat_active", "Groceries", "gpt-6-luna", 0.77)

	entry, found := cache.GetEntry("milk")
	require.True(t, found)
	assert.Equal(t, CachedEntry{CategoryID: "cat_active", Source: SourceLLM, Confidence: 0.77, HasConfidence: true}, entry)
}

func TestMemoryCache_Clear(t *testing.T) {
	cache := NewMemoryCache()

	cache.SetEntry("milk", "Milk", "cat_1", "Groceries", "gpt-6-luna", 0.9)
	cache.SetEntry("bread", "Bread", "cat_1", "Groceries", "gpt-6-luna", 0.9)

	assert.Equal(t, 2, cache.Size())

	cache.Clear()

	assert.Equal(t, 0, cache.Size())

	_, found := cache.GetEntry("milk")
	assert.False(t, found)
}

func TestMemoryCache_Concurrent(t *testing.T) {
	cache := NewMemoryCache()

	var wg sync.WaitGroup
	numGoroutines := 100

	wg.Add(numGoroutines * 3)

	for i := 0; i < numGoroutines; i++ {
		go func(id int) {
			defer wg.Done()
			key := fmt.Sprintf("key_%d", id)
			cache.SetEntry(key, key, fmt.Sprintf("value_%d", id), "", "gpt-6-luna", 0.9)
		}(i)
	}

	for i := 0; i < numGoroutines; i++ {
		go func(id int) {
			defer wg.Done()
			key := fmt.Sprintf("key_%d", id)
			cache.ReplaceStaleEntry(key, key, fmt.Sprintf("healed_%d", id), "", "gpt-6-luna", 0.8)
		}(i)
	}

	for i := 0; i < numGoroutines; i++ {
		go func(id int) {
			defer wg.Done()
			// May or may not find the value depending on timing.
			cache.GetEntry(fmt.Sprintf("key_%d", id))
		}(i)
	}

	wg.Wait()

	assert.Equal(t, numGoroutines, cache.Size())
}

func TestMemoryCache_Size(t *testing.T) {
	cache := NewMemoryCache()

	assert.Equal(t, 0, cache.Size())

	cache.SetEntry("item1", "Item 1", "cat1", "", "gpt-6-luna", 0.9)
	assert.Equal(t, 1, cache.Size())

	cache.SetEntry("item2", "Item 2", "cat2", "", "gpt-6-luna", 0.9)
	assert.Equal(t, 2, cache.Size())

	// Overwrite existing
	cache.SetEntry("item1", "Item 1", "cat3", "", "gpt-6-luna", 0.9)
	assert.Equal(t, 2, cache.Size())
}
