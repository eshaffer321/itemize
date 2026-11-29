package storage

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCategoryCache_SQLiteCRUDAndHitCount(t *testing.T) {
	tmpDB := createTempDB(t)
	defer os.Remove(tmpDB)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Miss returns nil, nil.
	entry, err := store.GetCachedCategory("organic whole milk")
	require.NoError(t, err)
	assert.Nil(t, entry)

	// Upsert new entry.
	err = store.UpsertCachedCategory(&CategoryCacheEntry{
		CacheKey:     "  Organic Whole Milk ",
		ItemName:     "Organic Whole Milk",
		CategoryID:   "cat_groc",
		CategoryName: "Groceries",
		Source:       "llm",
		Model:        "gpt-6-luna",
	})
	require.NoError(t, err)

	// First hit increments hit_count to 1.
	entry, err = store.GetCachedCategory("organic whole milk")
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.Equal(t, "organic whole milk", entry.CacheKey)
	assert.Equal(t, "Organic Whole Milk", entry.ItemName)
	assert.Equal(t, "cat_groc", entry.CategoryID)
	assert.Equal(t, "Groceries", entry.CategoryName)
	assert.Equal(t, "llm", entry.Source)
	assert.Equal(t, "gpt-6-luna", entry.Model)
	assert.Equal(t, 1, entry.HitCount)

	// Second hit increments hit_count to 2.
	entry, err = store.GetCachedCategory("ORGANIC WHOLE MILK")
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.Equal(t, 2, entry.HitCount)

	// Upsert updates category while preserving hit_count.
	err = store.UpsertCachedCategory(&CategoryCacheEntry{
		CacheKey:     "organic whole milk",
		ItemName:     "Organic Whole Milk",
		CategoryID:   "cat_dairy",
		CategoryName: "Dairy",
		Source:       "manual",
	})
	require.NoError(t, err)

	entry, err = store.GetCachedCategory("organic whole milk")
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.Equal(t, "cat_dairy", entry.CategoryID)
	assert.Equal(t, "Dairy", entry.CategoryName)
	assert.Equal(t, "manual", entry.Source)
	assert.Equal(t, 3, entry.HitCount)

	// Add a second item to test filtering & deletion.
	err = store.UpsertCachedCategory(&CategoryCacheEntry{
		CacheKey:     "kirkland dog food",
		ItemName:     "Kirkland Dog Food",
		CategoryID:   "cat_pets",
		CategoryName: "Pets",
		Source:       "llm",
	})
	require.NoError(t, err)

	all, err := store.ListCachedCategories("", 50)
	require.NoError(t, err)
	require.Len(t, all, 2)

	filtered, err := store.ListCachedCategories("pets", 50)
	require.NoError(t, err)
	require.Len(t, filtered, 1)
	assert.Equal(t, "kirkland dog food", filtered[0].CacheKey)

	// Delete matching pattern.
	deleted, err := store.DeleteCachedCategories("dog")
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)

	remaining, err := store.ListCachedCategories("", 50)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	assert.Equal(t, "organic whole milk", remaining[0].CacheKey)

	// Empty delete pattern is rejected.
	_, err = store.DeleteCachedCategories("   ")
	require.Error(t, err)

	// Clear removes everything.
	cleared, err := store.ClearCategoryCache()
	require.NoError(t, err)
	assert.Equal(t, int64(1), cleared)

	empty, err := store.ListCachedCategories("", 50)
	require.NoError(t, err)
	assert.Empty(t, empty)
}
