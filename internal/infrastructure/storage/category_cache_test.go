package storage

import (
	"os"
	"testing"

	"github.com/eshaffer321/itemize/internal/testutil/testenv"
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

	// Edge cases & validation.
	blank, err := store.GetCachedCategory("   ")
	require.NoError(t, err)
	assert.Nil(t, blank)
	require.Error(t, store.UpsertCachedCategory(nil))
	require.Error(t, store.UpsertCachedCategory(&CategoryCacheEntry{CategoryID: "cat_1"}))
	require.Error(t, store.UpsertCachedCategory(&CategoryCacheEntry{CacheKey: "milk"}))

	// Derive cache_key from item_name and default limit <= 0.
	require.NoError(t, store.UpsertCachedCategory(&CategoryCacheEntry{
		ItemName:   "Bananas",
		CategoryID: "cat_groc",
	}))
	derived, err := store.ListCachedCategories("", 0)
	require.NoError(t, err)
	require.Len(t, derived, 1)
	assert.Equal(t, "bananas", derived[0].CacheKey)
	assert.Equal(t, "llm", derived[0].Source)

	// Derive item_name from cache_key when omitted.
	require.NoError(t, store.UpsertCachedCategory(&CategoryCacheEntry{
		CacheKey:   "apples",
		CategoryID: "cat_groc",
	}))
	gotApples, err := store.GetCachedCategory("apples")
	require.NoError(t, err)
	require.NotNil(t, gotApples)
	assert.Equal(t, "apples", gotApples.ItemName)
}

func TestMockRepository_CategoryCache(t *testing.T) {
	repo := NewMockRepository()

	// Empty key and miss.
	entry, err := repo.GetCachedCategory("   ")
	require.NoError(t, err)
	assert.Nil(t, entry)

	entry, err = repo.GetCachedCategory("milk")
	require.NoError(t, err)
	assert.Nil(t, entry)

	// Validation errors.
	require.Error(t, repo.UpsertCachedCategory(nil))
	require.Error(t, repo.UpsertCachedCategory(&CategoryCacheEntry{CategoryID: "cat_1"}))
	require.Error(t, repo.UpsertCachedCategory(&CategoryCacheEntry{CacheKey: "milk"}))
	_, err = repo.DeleteCachedCategories(" ")
	require.Error(t, err)

	// Upsert deriving key/name/source defaults.
	require.NoError(t, repo.UpsertCachedCategory(&CategoryCacheEntry{
		ItemName:     "Whole Milk",
		CategoryID:   "cat_groc",
		CategoryName: "Groceries",
	}))
	require.NoError(t, repo.UpsertCachedCategory(&CategoryCacheEntry{
		CacheKey:     "dog food",
		CategoryID:   "cat_pets",
		CategoryName: "Pets",
	}))

	// Hit increments HitCount and preserves it across upsert.
	got, err := repo.GetCachedCategory("whole milk")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, 1, got.HitCount)

	require.NoError(t, repo.UpsertCachedCategory(&CategoryCacheEntry{
		CacheKey:     "whole milk",
		ItemName:     "Whole Milk",
		CategoryID:   "cat_dairy",
		CategoryName: "Dairy",
	}))
	got, err = repo.GetCachedCategory("whole milk")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "cat_dairy", got.CategoryID)
	assert.Equal(t, 2, got.HitCount)

	// List all, default limit, capped limit, and filtered.
	all, err := repo.ListCachedCategories("", 0)
	require.NoError(t, err)
	assert.Len(t, all, 2)

	limited, err := repo.ListCachedCategories("", 1)
	require.NoError(t, err)
	assert.Len(t, limited, 1)

	filtered, err := repo.ListCachedCategories("pets", 10)
	require.NoError(t, err)
	require.Len(t, filtered, 1)
	assert.Equal(t, "dog food", filtered[0].CacheKey)

	// Delete and clear.
	deleted, err := repo.DeleteCachedCategories("dog")
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)

	cleared, err := repo.ClearCategoryCache()
	require.NoError(t, err)
	assert.Equal(t, int64(1), cleared)
}

func TestCategoryCache_ListBySources(t *testing.T) {
	seed := func(t *testing.T, repo CategoryCacheRepository) {
		t.Helper()
		require.NoError(t, repo.UpsertCachedCategory(&CategoryCacheEntry{
			CacheKey: "llm item", ItemName: "LLM Item",
			CategoryID: "cat_1", CategoryName: "Groceries", Source: CacheSourceLLM,
		}))
		require.NoError(t, repo.UpsertCachedCategory(&CategoryCacheEntry{
			CacheKey: "learned low", ItemName: "Learned Low",
			CategoryID: "cat_1", CategoryName: "Groceries", Source: CacheSourceLearned,
		}))
		require.NoError(t, repo.UpsertCachedCategory(&CategoryCacheEntry{
			CacheKey: "learned high", ItemName: "Learned High",
			CategoryID: "cat_1", CategoryName: "Groceries", Source: CacheSourceLearned,
		}))
		// Bump hit counts on learned high and user b.
		for range 3 {
			_, err := repo.GetCachedCategory("learned high")
			require.NoError(t, err)
		}
		require.NoError(t, repo.UpsertCachedCategory(&CategoryCacheEntry{
			CacheKey: "user b", ItemName: "User B",
			CategoryID: "cat_2", CategoryName: "Pets", Source: CacheSourceUser,
		}))
		require.NoError(t, repo.UpsertCachedCategory(&CategoryCacheEntry{
			CacheKey: "user a", ItemName: "User A",
			CategoryID: "cat_2", CategoryName: "Pets", Source: CacheSourceUser,
		}))
		_, err := repo.GetCachedCategory("user a")
		require.NoError(t, err)
		for range 2 {
			_, err = repo.GetCachedCategory("user b")
			require.NoError(t, err)
		}
	}

	assertBehavior := func(t *testing.T, repo CategoryCacheRepository) {
		t.Helper()
		seed(t, repo)

		// Empty/whitespace sources return empty slice without error.
		empty, err := repo.ListCachedCategoriesBySources(nil, 10)
		require.NoError(t, err)
		assert.Empty(t, empty)
		emptyWS, err := repo.ListCachedCategoriesBySources([]string{"  ", ""}, 10)
		require.NoError(t, err)
		assert.Empty(t, emptyWS)

		// Filter user + learned (excludes llm), deduplicates sources, and orders:
		// user (b hit_count=2 before a hit_count=1) -> learned (high hit_count=3 -> low hit_count=0).
		got, err := repo.ListCachedCategoriesBySources([]string{"  USER ", CacheSourceLearned, "user"}, 0)
		require.NoError(t, err)
		require.Len(t, got, 4)
		keys := []string{got[0].CacheKey, got[1].CacheKey, got[2].CacheKey, got[3].CacheKey}
		assert.Equal(t, []string{"user b", "user a", "learned high", "learned low"}, keys)

		// Limit caps results.
		limited, err := repo.ListCachedCategoriesBySources([]string{CacheSourceUser, CacheSourceLearned}, 2)
		require.NoError(t, err)
		require.Len(t, limited, 2)
		assert.Equal(t, []string{"user b", "user a"}, []string{limited[0].CacheKey, limited[1].CacheKey})

		// ListAllCachedCategories returns all 5 rows (including llm).
		allRows, err := repo.ListAllCachedCategories()
		require.NoError(t, err)
		assert.Len(t, allRows, 5)
	}

	t.Run("sqlite", func(t *testing.T) {
		tmpDB := createTempDB(t)
		defer os.Remove(tmpDB)
		store, err := NewStorage(tmpDB)
		require.NoError(t, err)
		defer store.Close()
		assertBehavior(t, store)
	})

	t.Run("mock", func(t *testing.T) {
		assertBehavior(t, NewMockRepository())
	})
}

func TestCategoryCache_ConfidencePersistenceAndLegacyNull(t *testing.T) {
	assertBehavior := func(t *testing.T, repo CategoryCacheRepository) {
		t.Helper()
		low := 0.58
		require.NoError(t, repo.UpsertCachedCategory(&CategoryCacheEntry{
			CacheKey:     "uncertain pack",
			ItemName:     "Uncertain Pack",
			CategoryID:   "cat_home",
			CategoryName: "Home",
			Source:       CacheSourceLLM,
			Confidence:   &low,
		}))

		got, err := repo.GetCachedCategory("uncertain pack")
		require.NoError(t, err)
		require.NotNil(t, got)
		require.NotNil(t, got.Confidence)
		assert.InDelta(t, 0.58, *got.Confidence, 1e-6)

		// Preserving upsert must not overwrite a confirmed user entry's confidence.
		_, err = repo.UpsertCachedCategoryPreserving(&CategoryCacheEntry{
			CacheKey:     "confirmed item",
			ItemName:     "Confirmed Item",
			CategoryID:   "cat_groc",
			CategoryName: "Groceries",
			Source:       CacheSourceUser,
		})
		require.NoError(t, err)

		lowOverride := 0.40
		written, err := repo.UpsertCachedCategoryPreserving(&CategoryCacheEntry{
			CacheKey:     "confirmed item",
			ItemName:     "Confirmed Item",
			CategoryID:   "cat_home",
			CategoryName: "Home",
			Source:       CacheSourceLLM,
			Confidence:   &lowOverride,
		})
		require.NoError(t, err)
		assert.False(t, written)

		confirmed, err := repo.PeekCachedCategory("confirmed item")
		require.NoError(t, err)
		require.NotNil(t, confirmed)
		assert.Equal(t, CacheSourceUser, confirmed.Source)
		require.NotNil(t, confirmed.Confidence)
		assert.InDelta(t, 1.0, *confirmed.Confidence, 1e-6)

		// Legacy LLM entry with NULL/nil confidence remains nil.
		_, err = repo.UpsertCachedCategoryPreserving(&CategoryCacheEntry{
			CacheKey:     "legacy llm",
			ItemName:     "Legacy LLM",
			CategoryID:   "cat_groc",
			CategoryName: "Groceries",
			Source:       CacheSourceLLM,
		})
		require.NoError(t, err)
		legacy, err := repo.PeekCachedCategory("legacy llm")
		require.NoError(t, err)
		require.NotNil(t, legacy)
		assert.Nil(t, legacy.Confidence)
	}

	t.Run("sqlite", func(t *testing.T) {
		tmpDB := createTempDB(t)
		defer os.Remove(tmpDB)
		store, err := NewStorage(tmpDB)
		require.NoError(t, err)
		defer store.Close()
		assertBehavior(t, store)
	})

	t.Run("mock", func(t *testing.T) {
		assertBehavior(t, NewMockRepository())
	})
}

func TestCategoryCache_DeleteCachedCategory(t *testing.T) {
	assertBehavior := func(t *testing.T, repo CategoryCacheRepository) {
		t.Helper()
		for _, item := range []string{
			"2% milk 1/2 gal",
			"20% milk 1/2 gal",
			"2_ milk 1/2 gal",
			"whole milk",
		} {
			require.NoError(t, repo.UpsertCachedCategory(&CategoryCacheEntry{
				CacheKey:     item,
				ItemName:     item,
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       CacheSourceLLM,
			}))
		}

		// Blank/whitespace key is a safe no-op.
		deleted, err := repo.DeleteCachedCategory("   ")
		require.NoError(t, err)
		assert.False(t, deleted)

		// Exact delete must not treat '%' or '_' as SQL wildcards and must normalize case/whitespace.
		deleted, err = repo.DeleteCachedCategory("  2% MILK 1/2 GAL ")
		require.NoError(t, err)
		assert.True(t, deleted)

		// Repeating the same delete returns false.
		deleted, err = repo.DeleteCachedCategory("2% milk 1/2 gal")
		require.NoError(t, err)
		assert.False(t, deleted)

		// Sibling entries with similar substrings/wildcards remain intact.
		remaining, err := repo.ListAllCachedCategories()
		require.NoError(t, err)
		keys := make([]string, 0, len(remaining))
		for _, e := range remaining {
			keys = append(keys, e.CacheKey)
		}
		assert.ElementsMatch(t, []string{"20% milk 1/2 gal", "2_ milk 1/2 gal", "whole milk"}, keys)

		// Deleting the underscore key removes only that exact row.
		deleted, err = repo.DeleteCachedCategory("2_ milk 1/2 gal")
		require.NoError(t, err)
		assert.True(t, deleted)

		stillHere, err := repo.PeekCachedCategory("20% milk 1/2 gal")
		require.NoError(t, err)
		require.NotNil(t, stillHere)
		stillWhole, err := repo.PeekCachedCategory("whole milk")
		require.NoError(t, err)
		require.NotNil(t, stillWhole)
	}

	t.Run("sqlite", func(t *testing.T) {
		testenv.Isolate(t)
		tmpDB := createTempDB(t)
		defer os.Remove(tmpDB)
		store, err := NewStorage(tmpDB)
		require.NoError(t, err)
		defer store.Close()
		assertBehavior(t, store)
	})

	t.Run("mock", func(t *testing.T) {
		assertBehavior(t, NewMockRepository())
	})
}

func TestCategoryCache_LiteralSubstringWildcards(t *testing.T) {
	assertBehavior := func(t *testing.T, repo CategoryCacheRepository) {
		t.Helper()
		for _, item := range []string{
			"2% milk 1/2 gal",
			"20% milk 1/2 gal",
			"2_ milk 1/2 gal",
			`slash\item`,
			"whole milk",
		} {
			require.NoError(t, repo.UpsertCachedCategory(&CategoryCacheEntry{
				CacheKey:     item,
				ItemName:     item,
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       CacheSourceLLM,
			}))
		}

		// List treats %, _, and \ as literals rather than SQL wildcards.
		pctMatches, err := repo.ListCachedCategories("2%", 50)
		require.NoError(t, err)
		require.Len(t, pctMatches, 1)
		assert.Equal(t, "2% milk 1/2 gal", pctMatches[0].CacheKey)

		underscoreMatches, err := repo.ListCachedCategories("2_", 50)
		require.NoError(t, err)
		require.Len(t, underscoreMatches, 1)
		assert.Equal(t, "2_ milk 1/2 gal", underscoreMatches[0].CacheKey)

		backslashMatches, err := repo.ListCachedCategories(`\`, 50)
		require.NoError(t, err)
		require.Len(t, backslashMatches, 1)
		assert.Equal(t, `slash\item`, backslashMatches[0].CacheKey)

		// DeleteCachedCategories("%") removes only entries literally containing '%'.
		deletedPct, err := repo.DeleteCachedCategories("%")
		require.NoError(t, err)
		assert.Equal(t, int64(2), deletedPct)

		// DeleteCachedCategories("_") removes only the row literally containing '_'.
		deletedUnderscore, err := repo.DeleteCachedCategories("_")
		require.NoError(t, err)
		assert.Equal(t, int64(1), deletedUnderscore)

		// Rows without % or _ survive intact.
		remaining, err := repo.ListAllCachedCategories()
		require.NoError(t, err)
		keys := make([]string, 0, len(remaining))
		for _, e := range remaining {
			keys = append(keys, e.CacheKey)
		}
		assert.ElementsMatch(t, []string{`slash\item`, "whole milk"}, keys)
	}

	t.Run("sqlite", func(t *testing.T) {
		testenv.Isolate(t)
		tmpDB := createTempDB(t)
		defer os.Remove(tmpDB)
		store, err := NewStorage(tmpDB)
		require.NoError(t, err)
		defer store.Close()
		assertBehavior(t, store)
	})

	t.Run("mock", func(t *testing.T) {
		assertBehavior(t, NewMockRepository())
	})
}
