package cli

import (
	"bytes"
	"testing"

	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunCacheCommand_ListDeleteClear(t *testing.T) {
	repo := storage.NewMockRepository()
	require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey:     "kirkland dog food",
		ItemName:     "Kirkland Dog Food",
		CategoryID:   "cat_pets",
		CategoryName: "Pets",
		Model:        "gpt-6-luna",
	}))
	require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey:     "organic whole milk",
		ItemName:     "Organic Whole Milk",
		CategoryID:   "cat_groc",
		CategoryName: "Groceries",
		Model:        "gpt-6-luna",
	}))

	// List all.
	var out bytes.Buffer
	require.NoError(t, RunCacheCommand(repo, []string{"list"}, &out))
	assert.Contains(t, out.String(), "SOURCE")
	assert.Contains(t, out.String(), "Kirkland Dog Food")
	assert.Contains(t, out.String(), "Organic Whole Milk")
	assert.Contains(t, out.String(), "llm")
	assert.Contains(t, out.String(), "Showing 2 cached item(s).")

	// List with filter.
	out.Reset()
	require.NoError(t, RunCacheCommand(repo, []string{"list", "dog"}, &out))
	assert.Contains(t, out.String(), "Kirkland Dog Food")
	assert.NotContains(t, out.String(), "Organic Whole Milk")

	// Delete matching pattern.
	out.Reset()
	require.NoError(t, RunCacheCommand(repo, []string{"delete", "dog", "food"}, &out))
	assert.Contains(t, out.String(), `Deleted 1 cached item(s) matching "dog food".`)

	// Clear remaining.
	out.Reset()
	require.NoError(t, RunCacheCommand(repo, []string{"clear"}, &out))
	assert.Contains(t, out.String(), "Cleared 1 cached item(s).")

	// List empty.
	out.Reset()
	require.NoError(t, RunCacheCommand(repo, []string{"list"}, &out))
	assert.Contains(t, out.String(), "No cached categorizations found.")
}

func TestRunCacheCommand_ValidationErrors(t *testing.T) {
	repo := storage.NewMockRepository()
	var out bytes.Buffer

	require.Error(t, RunCacheCommand(repo, nil, &out))
	require.Error(t, RunCacheCommand(repo, []string{"unknown"}, &out))
	require.Error(t, RunCacheCommand(repo, []string{"delete"}, &out))
	require.Error(t, RunCacheCommand(repo, []string{"clear", "extra"}, &out))
}
