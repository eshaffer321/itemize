package clients

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"

	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestCategorizer(client categorizer.ChatClient, cache categorizer.Cache, model string) *categorizer.Categorizer {
	return categorizer.NewCategorizerWithBackend(categorizer.NewChatBackendWithProvider(client, "", model), cache)
}

type stubChatClient struct {
	calls int
	resp  categorizer.CategorizationResult
}

func (s *stubChatClient) CreateChatCompletion(_ context.Context, _ categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
	s.calls++
	data, _ := json.Marshal(s.resp)
	return &categorizer.ChatCompletionResponse{
		Choices: []categorizer.Choice{{Message: categorizer.Message{Content: string(data)}}},
	}, nil
}

type failingCacheRepo struct {
	storage.MockRepository
	err error
}

func (f *failingCacheRepo) GetCachedCategory(string) (*storage.CategoryCacheEntry, error) {
	return nil, f.err
}

func (f *failingCacheRepo) UpsertCachedCategory(*storage.CategoryCacheEntry) error {
	return f.err
}

func (f *failingCacheRepo) UpsertCachedCategoryPreserving(*storage.CategoryCacheEntry) (bool, error) {
	return false, f.err
}

func (f *failingCacheRepo) ListCachedCategoriesBySources([]string, int) ([]storage.CategoryCacheEntry, error) {
	return nil, f.err
}

func TestStorageCache_PersistsAcrossCategorizerInstances(t *testing.T) {
	repo := storage.NewMockRepository()
	cache := NewStorageCache(repo, discardLogger())

	chat := &stubChatClient{
		resp: categorizer.CategorizationResult{
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Organic Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 0.96},
			},
		},
	}

	items := []categorizer.Item{{Name: "Organic Whole Milk", Price: 5.49}}
	categories := []categorizer.Category{{ID: "cat_groc", Name: "Groceries"}}

	// Run 1: misses cache, calls LLM, writes rich metadata to repo.
	cat1 := newTestCategorizer(chat, cache, "gpt-6-luna")
	res1, err := cat1.CategorizeItems(context.Background(), items, categories)
	require.NoError(t, err)
	require.Len(t, res1.Categorizations, 1)
	assert.Equal(t, "cat_groc", res1.Categorizations[0].CategoryID)
	assert.Equal(t, 1, chat.calls)

	entries, err := repo.ListCachedCategories("", 10)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "Organic Whole Milk", entries[0].ItemName)
	assert.Equal(t, "Groceries", entries[0].CategoryName)
	assert.Equal(t, "gpt-6-luna", entries[0].Model)

	// Run 2 (new Categorizer instance sharing the same repo): hits cache, 0 LLM calls,
	// and preserves the unconfirmed LLM confidence rather than promoting to 1.0.
	cat2 := newTestCategorizer(chat, NewStorageCache(repo, discardLogger()), "gpt-6-luna")
	res2, err := cat2.CategorizeItems(context.Background(), items, categories)
	require.NoError(t, err)
	require.Len(t, res2.Categorizations, 1)
	assert.Equal(t, "cat_groc", res2.Categorizations[0].CategoryID)
	assert.Equal(t, categorizer.SourceCache, res2.Categorizations[0].Source)
	assert.Equal(t, categorizer.SourceLLM, res2.Categorizations[0].CacheSource)
	assert.InDelta(t, 0.96, res2.Categorizations[0].Confidence, 1e-6)
	assert.Equal(t, 1, chat.calls, "second run should not call LLM")
}

func TestStorageCache_GracefullyHandlesStorageErrors(t *testing.T) {
	cache := NewStorageCache(&failingCacheRepo{err: errors.New("db locked")}, discardLogger())

	entry, ok := cache.GetEntry("milk")
	assert.False(t, ok)
	assert.Equal(t, categorizer.CachedEntry{}, entry)

	// Writes must not panic on storage error.
	cache.SetEntry("milk", "Milk", "cat_1", "Groceries", "gpt-6-luna", 0.9)
	cache.ReplaceStaleEntry("milk", "Milk", "cat_1", "Groceries", "gpt-6-luna", 0.9)

	// Nil logger & nil repo safety.
	nilRepoCache := NewStorageCache(nil, nil)
	entry, ok = nilRepoCache.GetEntry("milk")
	assert.False(t, ok)
	assert.Equal(t, categorizer.CachedEntry{}, entry)
	nilRepoCache.SetEntry("milk", "Milk", "cat_1", "Groceries", "gpt-6-luna", 0.9)
	nilRepoCache.ReplaceStaleEntry("milk", "Milk", "cat_1", "Groceries", "gpt-6-luna", 0.9)
}

func TestStorageCache_WritesKeepProvenance(t *testing.T) {
	repo := storage.NewMockRepository()
	require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey: "confirmed milk", ItemName: "Confirmed Milk",
		CategoryID: "cat_user", CategoryName: "Groceries", Source: storage.CacheSourceUser,
	}))
	cache := NewStorageCache(repo, discardLogger())

	// SetEntry stores an LLM guess with its confidence...
	cache.SetEntry("new item", "New Item", "cat_llm", "Snacks", "gpt-6-luna", 0.61)
	entry, ok := cache.GetEntry("new item")
	require.True(t, ok)
	assert.Equal(t, categorizer.CachedEntry{CategoryID: "cat_llm", Source: storage.CacheSourceLLM, Confidence: 0.61, HasConfidence: true}, entry)

	// ...but never overwrites a confirmed entry.
	cache.SetEntry("confirmed milk", "Confirmed Milk", "cat_llm", "Snacks", "gpt-6-luna", 0.99)
	entry, ok = cache.GetEntry("confirmed milk")
	require.True(t, ok)
	assert.Equal(t, "cat_user", entry.CategoryID)
	assert.Equal(t, storage.CacheSourceUser, entry.Source)

	// ReplaceStaleEntry does overwrite it, and records the replacement's confidence.
	cache.ReplaceStaleEntry("confirmed milk", "Confirmed Milk", "cat_active", "Groceries", "gpt-6-luna", 0.73)
	entry, ok = cache.GetEntry("confirmed milk")
	require.True(t, ok)
	assert.Equal(t, categorizer.CachedEntry{CategoryID: "cat_active", Source: storage.CacheSourceLLM, Confidence: 0.73, HasConfidence: true}, entry)
}

func TestStorageCache_SelfHealsDeletedMonarchCategoryEvenWhenUserOrLearned(t *testing.T) {
	repo := storage.NewMockRepository()
	require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey: "organic whole milk", ItemName: "Organic Whole Milk",
		CategoryID: "deleted_cat", CategoryName: "Old Groceries", Source: storage.CacheSourceUser,
	}))
	chat := &stubChatClient{
		resp: categorizer.CategorizationResult{
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Organic Whole Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 0.96},
			},
		},
	}
	items := []categorizer.Item{{Name: "Organic Whole Milk", Price: 5.49}}
	categories := []categorizer.Category{{ID: "cat_groc", Name: "Groceries"}}

	cat := newTestCategorizer(chat, NewStorageCache(repo, discardLogger()), "gpt-6-luna")
	_, err := cat.CategorizeItems(context.Background(), items, categories)
	require.NoError(t, err)
	assert.Equal(t, 1, chat.calls)

	// Next run hits the healed cache entry instead of calling the LLM again.
	_, err = cat.CategorizeItems(context.Background(), items, categories)
	require.NoError(t, err)
	assert.Equal(t, 1, chat.calls, "stale user/learned entry pointing to deleted category must self-heal")
}

func TestStorageCache_ListExamples(t *testing.T) {
	repo := storage.NewMockRepository()
	require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey: "user milk", ItemName: "User Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Source: storage.CacheSourceUser,
	}))
	require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey: "learned food", ItemName: "Learned Food", CategoryID: "cat_pets", CategoryName: "Pets", Source: storage.CacheSourceLearned,
	}))
	require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey: "llm item", ItemName: "LLM Item", CategoryID: "cat_groc", CategoryName: "Groceries", Source: storage.CacheSourceLLM,
	}))

	cache := NewStorageCache(repo, discardLogger())
	examples := cache.ListExamples()
	require.Len(t, examples, 2)
	assert.Equal(t, "User Milk", examples[0].ItemName)
	assert.Equal(t, categorizer.SourceUser, examples[0].Source)
	assert.Equal(t, "Learned Food", examples[1].ItemName)
	assert.Equal(t, categorizer.SourceLearned, examples[1].Source)

	// Error and nil safety.
	assert.Nil(t, NewStorageCache(&failingCacheRepo{err: errors.New("db error")}, discardLogger()).ListExamples())
	assert.Nil(t, NewStorageCache(nil, nil).ListExamples())
	var nilCache *StorageCache
	assert.Nil(t, nilCache.ListExamples())
}

func TestStorageCache_PreservesProvenanceAndConfidence(t *testing.T) {
	repo := storage.NewMockRepository()
	cache := NewStorageCache(repo, discardLogger())

	// Confirmed user entry is always treated as 1.0 even without stored confidence.
	require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey: "confirmed item", ItemName: "Confirmed Item",
		CategoryID: "cat_groc", CategoryName: "Groceries", Source: storage.CacheSourceUser,
	}))
	// Legacy LLM entry with nil confidence is automatically re-scored when a backend is available.
	require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey: "legacy llm", ItemName: "Legacy LLM",
		CategoryID: "cat_groc", CategoryName: "Groceries", Source: storage.CacheSourceLLM,
	}))

	chat := &stubChatClient{
		resp: categorizer.CategorizationResult{
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Legacy LLM", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 0.94},
				{ItemName: "Mystery Item", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 0.54},
			},
		},
	}
	categories := []categorizer.Category{{ID: "cat_groc", Name: "Groceries"}}
	cat := newTestCategorizer(chat, cache, "gpt-6-luna")

	// First call hits Confirmed Item, re-scores Legacy LLM, and classifies Mystery Item.
	res1, err := cat.CategorizeItems(context.Background(), []categorizer.Item{
		{Name: "Confirmed Item", Price: 3},
		{Name: "Legacy LLM", Price: 4},
		{Name: "Mystery Item", Price: 5},
	}, categories)
	require.NoError(t, err)
	assert.Equal(t, 1, chat.calls)
	assert.Equal(t, categorizer.SourceUser, res1.Categorizations[0].CacheSource)
	assert.InDelta(t, 1.0, res1.Categorizations[0].Confidence, 1e-6)
	assert.Equal(t, categorizer.SourceLLM, res1.Categorizations[1].Source)
	assert.InDelta(t, 0.94, res1.Categorizations[1].Confidence, 1e-6)
	assert.Equal(t, categorizer.SourceLLM, res1.Categorizations[2].Source)
	assert.InDelta(t, 0.54, res1.Categorizations[2].Confidence, 1e-6)

	// Second call hits cache for BOTH Legacy LLM (now healed at 0.94) and Mystery Item (0.54).
	res2, err := cat.CategorizeItems(context.Background(), []categorizer.Item{
		{Name: "Legacy LLM", Price: 4},
		{Name: "Mystery Item", Price: 5},
	}, categories)
	require.NoError(t, err)
	assert.Equal(t, 1, chat.calls)
	assert.Equal(t, categorizer.SourceCache, res2.Categorizations[0].Source)
	assert.Equal(t, categorizer.SourceLLM, res2.Categorizations[0].CacheSource)
	assert.InDelta(t, 0.94, res2.Categorizations[0].Confidence, 1e-6)
	assert.False(t, categorizer.IsLowConfidence(res2.Categorizations[0], categorizer.LowConfidenceThreshold))
	assert.Equal(t, categorizer.SourceCache, res2.Categorizations[1].Source)
	assert.Equal(t, categorizer.SourceLLM, res2.Categorizations[1].CacheSource)
	assert.InDelta(t, 0.54, res2.Categorizations[1].Confidence, 1e-6)
	assert.True(t, categorizer.HasLowConfidenceLLM(res2.Categorizations, categorizer.LowConfidenceThreshold))

	// NaN / Inf stored confidences are treated as unknown (HasConfidence=false).
	nanVal := math.NaN()
	require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey: "corrupt nan", ItemName: "Corrupt NaN",
		CategoryID: "cat_groc", CategoryName: "Groceries", Source: storage.CacheSourceLLM, Confidence: &nanVal,
	}))
	nanEntry, ok := cache.GetEntry("corrupt nan")
	require.True(t, ok)
	assert.False(t, nanEntry.HasConfidence)
}
