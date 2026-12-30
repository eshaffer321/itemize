package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

type stubCacheHandlerRepo struct {
	storage.Repository
	listErr          error
	listEntries      []storage.CategoryCacheEntry
	lastFilter       string
	lastSource       string
	lastNeedsReview  *bool
	lastLimit        int
	upsertErr        error
	deleteKeyErr     error
	deletePatternErr error
	clearErr         error
	listBySourcesErr error
}

func (s *stubCacheHandlerRepo) ListCachedCategories(filter string, limit int) ([]storage.CategoryCacheEntry, error) {
	return s.ListCachedCategoriesFiltered(storage.CategoryCacheFilter{Query: filter, Limit: limit})
}

func (s *stubCacheHandlerRepo) ListCachedCategoriesFiltered(filter storage.CategoryCacheFilter) ([]storage.CategoryCacheEntry, error) {
	s.lastFilter = filter.Query
	s.lastSource = filter.Source
	s.lastNeedsReview = filter.NeedsReview
	s.lastLimit = filter.Limit
	if s.listErr != nil {
		return nil, s.listErr
	}
	if s.listEntries != nil {
		return s.listEntries, nil
	}
	return s.Repository.ListCachedCategoriesFiltered(filter)
}

func (s *stubCacheHandlerRepo) UpsertCachedCategoryPreserving(entry *storage.CategoryCacheEntry) (bool, error) {
	if s.upsertErr != nil {
		return false, s.upsertErr
	}
	return s.Repository.UpsertCachedCategoryPreserving(entry)
}

func (s *stubCacheHandlerRepo) DeleteCachedCategory(cacheKey string) (bool, error) {
	if s.deleteKeyErr != nil {
		return false, s.deleteKeyErr
	}
	return s.Repository.DeleteCachedCategory(cacheKey)
}

func (s *stubCacheHandlerRepo) DeleteCachedCategories(pattern string) (int64, error) {
	if s.deletePatternErr != nil {
		return 0, s.deletePatternErr
	}
	return s.Repository.DeleteCachedCategories(pattern)
}

func (s *stubCacheHandlerRepo) ClearCategoryCache() (int64, error) {
	if s.clearErr != nil {
		return 0, s.clearErr
	}
	return s.Repository.ClearCategoryCache()
}

func (s *stubCacheHandlerRepo) ListCachedCategoriesBySources(sources []string, limit int) ([]storage.CategoryCacheEntry, error) {
	if s.listBySourcesErr != nil {
		return nil, s.listBySourcesErr
	}
	return s.Repository.ListCachedCategoriesBySources(sources, limit)
}

func TestCacheHandler_List(t *testing.T) {
	testenv.Isolate(t)
	floatPtr := func(v float64) *float64 { return &v }

	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		h := NewCacheHandler(nil, nil, nil)
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/cache", nil))

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
	})

	t.Run("returns 200 with empty array and omitted query when empty", func(t *testing.T) {
		h := NewCacheHandler(storage.NewMockRepository(), nil, nil)
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/cache", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		var raw map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		assert.NotNil(t, raw["entries"])
		_, hasQuery := raw["query"]
		assert.False(t, hasQuery, "empty query should be omitted")

		var resp dto.CacheListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Empty(t, resp.Entries)
		assert.Equal(t, 0, resp.Count)
	})

	t.Run("rejects invalid limit or malformed query string with 400", func(t *testing.T) {
		h := NewCacheHandler(storage.NewMockRepository(), nil, nil)
		for _, q := range []string{"limit=0", "limit=-1", "limit=abc", "q=2%"} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/cache", nil)
			req.URL.RawQuery = q
			h.List(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "query=%s", q)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code, "query=%s", q)
		}
	})

	t.Run("filters by q, clamps limit to 1000, evaluates confidence and review threshold", func(t *testing.T) {
		repo := &stubCacheHandlerRepo{Repository: storage.NewMockRepository()}
		now := time.Date(2026, 12, 15, 18, 30, 0, 0, time.UTC)
		repo.listEntries = []storage.CategoryCacheEntry{
			{
				CacheKey:     "user milk",
				ItemName:     "User Milk",
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       storage.CacheSourceUser,
				Confidence:   floatPtr(1.0),
				HitCount:     4,
				CreatedAt:    now,
				UpdatedAt:    now,
				LastUsedAt:   now,
			},
			{
				CacheKey:     "mid llm milk",
				ItemName:     "Mid LLM Milk",
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       storage.CacheSourceLLM,
				Confidence:   floatPtr(0.60),
				Model:        "gpt-6-luna",
				HitCount:     1,
				CreatedAt:    now,
				UpdatedAt:    now,
				LastUsedAt:   now,
			},
			{
				CacheKey:     "low llm milk",
				ItemName:     "Low LLM Milk",
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       "", // defaults to "llm"
				Confidence:   floatPtr(0.35),
				HitCount:     0,
				CreatedAt:    now,
				UpdatedAt:    now,
				LastUsedAt:   now,
			},
			{
				CacheKey:     "nan llm milk",
				ItemName:     "NaN LLM Milk",
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       storage.CacheSourceLLM,
				Confidence:   floatPtr(math.NaN()),
				CreatedAt:    now,
				UpdatedAt:    now,
				LastUsedAt:   now,
			},
		}

		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				ReviewThreshold: floatPtr(0.50),
			},
		}
		h := NewCacheHandler(repo, cfg, nil)
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/cache?q=+milk+&limit=5000", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "milk", repo.lastFilter)
		assert.Equal(t, 1000, repo.lastLimit)

		var resp dto.CacheListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "milk", resp.Query)
		assert.Equal(t, 4, resp.Count)
		require.Len(t, resp.Entries, 4)

		// User confirmed entry.
		assert.Equal(t, "user milk", resp.Entries[0].CacheKey)
		assert.Equal(t, "user", resp.Entries[0].Source)
		require.NotNil(t, resp.Entries[0].Confidence)
		assert.InDelta(t, 1.0, *resp.Entries[0].Confidence, 1e-9)
		assert.False(t, resp.Entries[0].NeedsReview)
		assert.Equal(t, "2026-12-15T18:30:00Z", resp.Entries[0].CreatedAt)

		// Mid LLM (0.60 >= custom 0.50 threshold -> no review).
		assert.Equal(t, "llm", resp.Entries[1].Source)
		assert.Equal(t, "gpt-6-luna", resp.Entries[1].Model)
		require.NotNil(t, resp.Entries[1].Confidence)
		assert.InDelta(t, 0.60, *resp.Entries[1].Confidence, 1e-9)
		assert.False(t, resp.Entries[1].NeedsReview)

		// Empty source normalized to "llm"; 0.35 < 0.50 -> needs review.
		assert.Equal(t, "llm", resp.Entries[2].Source)
		require.NotNil(t, resp.Entries[2].Confidence)
		assert.InDelta(t, 0.35, *resp.Entries[2].Confidence, 1e-9)
		assert.True(t, resp.Entries[2].NeedsReview)

		// NaN sanitized to nil confidence and needs review.
		assert.Nil(t, resp.Entries[3].Confidence)
		assert.True(t, resp.Entries[3].NeedsReview)
	})

	t.Run("returns 500 on repository error", func(t *testing.T) {
		repo := &stubCacheHandlerRepo{
			Repository: storage.NewMockRepository(),
			listErr:    errors.New("sqlite locked"),
		}
		h := NewCacheHandler(repo, nil, nil)
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/cache", nil))

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeInternalError, apiErr.Code)
		assert.NotContains(t, apiErr.Message, "sqlite locked")
	})

	t.Run("filters by source and needs_review and rejects invalid values with 400", func(t *testing.T) {
		repo := storage.NewMockRepository()
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "user milk", ItemName: "User Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Source: storage.CacheSourceUser,
		}))
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "llm low", ItemName: "LLM Low", CategoryID: "cat_groc", CategoryName: "Groceries", Source: storage.CacheSourceLLM, Confidence: floatPtr(0.40),
		}))
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "llm high", ItemName: "LLM High", CategoryID: "cat_groc", CategoryName: "Groceries", Source: storage.CacheSourceLLM, Confidence: floatPtr(0.95),
		}))

		h := NewCacheHandler(repo, nil, nil)

		for _, badQ := range []string{"source=rule", "needs_review=maybe"} {
			rec := httptest.NewRecorder()
			h.List(rec, httptest.NewRequest(http.MethodGet, "/api/cache?"+badQ, nil))
			assert.Equal(t, http.StatusBadRequest, rec.Code, badQ)
		}

		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/cache?source=llm&needs_review=true", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.CacheListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "llm", resp.Source)
		require.NotNil(t, resp.NeedsReview)
		assert.True(t, *resp.NeedsReview)
		require.Len(t, resp.Entries, 1)
		assert.Equal(t, "llm low", resp.Entries[0].CacheKey)
		assert.True(t, resp.Entries[0].NeedsReview)
	})
}

func TestCacheHandler_Upsert(t *testing.T) {
	testenv.Isolate(t)

	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		h := NewCacheHandler(nil, nil, nil)
		req := httptest.NewRequest(http.MethodPut, "/api/cache", strings.NewReader(`{"item_name":"Milk","category_id":"c1","category_name":"Groceries"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.Upsert(rec, req)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	t.Run("enforces strict JSON validation (415, 400 unknown fields, trailing tokens, missing fields, 413)", func(t *testing.T) {
		h := NewCacheHandler(storage.NewMockRepository(), nil, nil)

		// Missing Content-Type -> 415
		rec := httptest.NewRecorder()
		h.Upsert(rec, httptest.NewRequest(http.MethodPut, "/api/cache", strings.NewReader(`{}`)))
		assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)

		badBodies := []string{
			``,
			`{"item_name":"Milk","category_id":"c1","category_name":"Groceries","extra":1}`,
			`{"item_name":"Milk","category_id":"c1","category_name":"Groceries"}{"extra":1}`,
			`{"category_id":"c1","category_name":"Groceries"}`,
			`{"item_name":"Milk","category_name":"Groceries"}`,
			`{"item_name":"Milk","category_id":"c1"}`,
		}
		for _, body := range badBodies {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPut, "/api/cache", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			h.Upsert(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", body)
		}

		// Oversized body -> 413
		oversized := `{"item_name":"` + strings.Repeat("a", maxJSONRequestBytes+100) + `","category_id":"c1","category_name":"Groceries"}`
		recLarge := httptest.NewRecorder()
		reqLarge := httptest.NewRequest(http.MethodPut, "/api/cache", strings.NewReader(oversized))
		reqLarge.Header.Set("Content-Type", "application/json")
		h.Upsert(recLarge, reqLarge)
		assert.Equal(t, http.StatusRequestEntityTooLarge, recLarge.Code)
	})

	t.Run("persists user override and upgrades existing llm entry", func(t *testing.T) {
		repo := storage.NewMockRepository()
		low := 0.35
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "kirkland towels", ItemName: "Kirkland Towels", CategoryID: "cat_groc", CategoryName: "Groceries", Source: storage.CacheSourceLLM, Confidence: &low, Model: "gpt-6-luna",
		}))

		h := NewCacheHandler(repo, nil, nil)
		body := `{"item_name":"Kirkland Towels","category_id":"cat_home","category_name":"Household"}`
		req := httptest.NewRequest(http.MethodPut, "/api/cache", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.Upsert(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.CacheUpsertResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, "kirkland towels", resp.Entry.CacheKey)
		assert.Equal(t, "Kirkland Towels", resp.Entry.ItemName)
		assert.Equal(t, "cat_home", resp.Entry.CategoryID)
		assert.Equal(t, "Household", resp.Entry.CategoryName)
		assert.Equal(t, storage.CacheSourceUser, resp.Entry.Source)
		require.NotNil(t, resp.Entry.Confidence)
		assert.InDelta(t, 1.0, *resp.Entry.Confidence, 1e-9)
		assert.False(t, resp.Entry.NeedsReview)
		assert.Empty(t, resp.Entry.Model)
	})

	t.Run("returns 500 on repository write error", func(t *testing.T) {
		repo := &stubCacheHandlerRepo{
			Repository: storage.NewMockRepository(),
			upsertErr:  errors.New("disk full"),
		}
		h := NewCacheHandler(repo, nil, nil)
		req := httptest.NewRequest(http.MethodPut, "/api/cache", strings.NewReader(`{"item_name":"Milk","category_id":"c1","category_name":"Groceries"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.Upsert(rec, req)
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.NotContains(t, rec.Body.String(), "disk full")
	})
}

func TestCacheHandler_Delete(t *testing.T) {
	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		h := NewCacheHandler(nil, nil, nil)
		rec := httptest.NewRecorder()
		h.Delete(rec, httptest.NewRequest(http.MethodDelete, "/api/cache?key=milk", nil))

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
	})

	t.Run("rejects missing, mutually-exclusive, duplicate, blank, or malformed query params with 400 without deleting", func(t *testing.T) {
		repo := storage.NewMockRepository()
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "whole milk", ItemName: "Whole Milk", CategoryID: "cat_groc", CategoryName: "Groceries",
		}))
		h := NewCacheHandler(repo, nil, nil)
		for _, rawQuery := range []string{
			"",
			"key=a&pattern=b",
			"key=&pattern=b",
			"key=%20%20",
			"pattern=%20%20",
			"key=a&key=b",
			"pattern=a&pattern=b",
			"pattern=milk&key=2%",
			"key=whole+milk&key=2%",
		} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodDelete, "/api/cache", nil)
			req.URL.RawQuery = rawQuery
			h.Delete(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "query=%s", rawQuery)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code, "query=%s", rawQuery)
		}

		// Malformed query must never partially drop a parameter and delete rows.
		stillPresent, err := repo.PeekCachedCategory("whole milk")
		require.NoError(t, err)
		assert.NotNil(t, stillPresent)
	})

	t.Run("exact key delete removes only matching entry and returns 404 on repeat", func(t *testing.T) {
		repo := storage.NewMockRepository()
		for _, item := range []string{"2% milk 1/2 gal", "20% milk 1/2 gal", "whole milk"} {
			require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
				CacheKey: item, ItemName: item, CategoryID: "cat_groc", CategoryName: "Groceries",
			}))
		}
		h := NewCacheHandler(repo, nil, nil)

		rec := httptest.NewRecorder()
		h.Delete(rec, httptest.NewRequest(http.MethodDelete, "/api/cache?key=2%25+MILK+1%2F2+GAL", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var resp dto.CacheDeleteResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, int64(1), resp.Deleted)
		assert.Equal(t, "2% milk 1/2 gal", resp.Key)
		assert.Empty(t, resp.Pattern)

		// Repeating delete returns 404.
		rec2 := httptest.NewRecorder()
		h.Delete(rec2, httptest.NewRequest(http.MethodDelete, "/api/cache?key=2%25+milk+1%2F2+gal", nil))
		assert.Equal(t, http.StatusNotFound, rec2.Code)
		var notFoundErr dto.APIError
		require.NoError(t, json.NewDecoder(rec2.Body).Decode(&notFoundErr))
		assert.Equal(t, dto.ErrCodeNotFound, notFoundErr.Code)

		// Remaining entries stay intact.
		remaining, err := repo.ListAllCachedCategories()
		require.NoError(t, err)
		assert.Len(t, remaining, 2)
	})

	t.Run("pattern delete deletes matching substring rows and returns count even when 0", func(t *testing.T) {
		repo := storage.NewMockRepository()
		for _, item := range []string{"kirkland dog food", "blue dog treats", "whole milk"} {
			require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
				CacheKey: item, ItemName: item, CategoryID: "cat_1", CategoryName: "Pets",
			}))
		}
		h := NewCacheHandler(repo, nil, nil)

		rec := httptest.NewRecorder()
		h.Delete(rec, httptest.NewRequest(http.MethodDelete, "/api/cache?pattern=dog", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.CacheDeleteResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, int64(2), resp.Deleted)
		assert.Equal(t, "dog", resp.Pattern)
		assert.Empty(t, resp.Key)

		recZero := httptest.NewRecorder()
		h.Delete(recZero, httptest.NewRequest(http.MethodDelete, "/api/cache?pattern=nonexistent", nil))
		require.Equal(t, http.StatusOK, recZero.Code)
		var respZero dto.CacheDeleteResponse
		require.NoError(t, json.Unmarshal(recZero.Body.Bytes(), &respZero))
		assert.Equal(t, int64(0), respZero.Deleted)
		assert.Equal(t, "nonexistent", respZero.Pattern)
	})

	t.Run("returns 500 on repository errors", func(t *testing.T) {
		repo := &stubCacheHandlerRepo{
			Repository:       storage.NewMockRepository(),
			deleteKeyErr:     errors.New("disk io error"),
			deletePatternErr: errors.New("disk io error"),
		}
		h := NewCacheHandler(repo, nil, nil)

		recKey := httptest.NewRecorder()
		h.Delete(recKey, httptest.NewRequest(http.MethodDelete, "/api/cache?key=milk", nil))
		assert.Equal(t, http.StatusInternalServerError, recKey.Code)

		recPat := httptest.NewRecorder()
		h.Delete(recPat, httptest.NewRequest(http.MethodDelete, "/api/cache?pattern=milk", nil))
		assert.Equal(t, http.StatusInternalServerError, recPat.Code)
	})
}

func TestCacheHandler_Clear(t *testing.T) {
	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		h := NewCacheHandler(nil, nil, nil)
		req := httptest.NewRequest(http.MethodPost, "/api/cache/clear", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.Clear(rec, req)

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	t.Run("enforces Content-Type, strict JSON, and 64 KiB body bound", func(t *testing.T) {
		h := NewCacheHandler(storage.NewMockRepository(), nil, nil)

		// Missing Content-Type -> 415.
		rec415 := httptest.NewRecorder()
		h.Clear(rec415, httptest.NewRequest(http.MethodPost, "/api/cache/clear", strings.NewReader(`{}`)))
		assert.Equal(t, http.StatusUnsupportedMediaType, rec415.Code)

		// Unknown field -> 400.
		req400 := httptest.NewRequest(http.MethodPost, "/api/cache/clear", strings.NewReader(`{"force":true}`))
		req400.Header.Set("Content-Type", "application/json")
		rec400 := httptest.NewRecorder()
		h.Clear(rec400, req400)
		assert.Equal(t, http.StatusBadRequest, rec400.Code)

		// Oversized body -> 413.
		oversized := `{"pad":"` + strings.Repeat("a", maxJSONRequestBytes+1024) + `"}`
		req413 := httptest.NewRequest(http.MethodPost, "/api/cache/clear", bytes.NewBufferString(oversized))
		req413.Header.Set("Content-Type", "application/json")
		rec413 := httptest.NewRecorder()
		h.Clear(rec413, req413)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec413.Code)
	})

	t.Run("clears all entries and returns count", func(t *testing.T) {
		repo := storage.NewMockRepository()
		for _, item := range []string{"item one", "item two"} {
			require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
				CacheKey: item, ItemName: item, CategoryID: "cat_1", CategoryName: "Groceries",
			}))
		}
		h := NewCacheHandler(repo, nil, nil)

		req := httptest.NewRequest(http.MethodPost, "/api/cache/clear", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		rec := httptest.NewRecorder()
		h.Clear(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.CacheClearResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, int64(2), resp.Cleared)

		// Empty body also succeeds with cleared: 0.
		reqEmpty := httptest.NewRequest(http.MethodPost, "/api/cache/clear", nil)
		reqEmpty.Header.Set("Content-Type", "application/json")
		recEmpty := httptest.NewRecorder()
		h.Clear(recEmpty, reqEmpty)
		require.Equal(t, http.StatusOK, recEmpty.Code)
		var respEmpty dto.CacheClearResponse
		require.NoError(t, json.Unmarshal(recEmpty.Body.Bytes(), &respEmpty))
		assert.Equal(t, int64(0), respEmpty.Cleared)
	})

	t.Run("returns 500 on repository error", func(t *testing.T) {
		repo := &stubCacheHandlerRepo{
			Repository: storage.NewMockRepository(),
			clearErr:   errors.New("write failed"),
		}
		h := NewCacheHandler(repo, nil, nil)
		req := httptest.NewRequest(http.MethodPost, "/api/cache/clear", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.Clear(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})
}

func TestCacheHandler_SuggestRules(t *testing.T) {
	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		h := NewCacheHandler(nil, nil, nil)
		rec := httptest.NewRecorder()
		h.SuggestRules(rec, httptest.NewRequest(http.MethodGet, "/api/cache/suggest-rules", nil))

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	t.Run("rejects invalid min_hits, limit, or malformed query string with 400", func(t *testing.T) {
		h := NewCacheHandler(storage.NewMockRepository(), nil, nil)
		for _, q := range []string{"min_hits=0", "min_hits=-2", "min_hits=abc", "limit=0", "limit=-1", "limit=xyz", "min_hits=2&limit=%ZZ"} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/cache/suggest-rules", nil)
			req.URL.RawQuery = q
			h.SuggestRules(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "query=%s", q)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code, "query=%s", q)
		}
	})

	t.Run("returns empty array with defaults when no suggestions match", func(t *testing.T) {
		h := NewCacheHandler(storage.NewMockRepository(), nil, nil)
		rec := httptest.NewRecorder()
		h.SuggestRules(rec, httptest.NewRequest(http.MethodGet, "/api/cache/suggest-rules", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		var raw map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		assert.NotNil(t, raw["suggestions"])

		var resp dto.CacheSuggestRulesResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Empty(t, resp.Suggestions)
		assert.Equal(t, 0, resp.Count)
		assert.Equal(t, 2, resp.MinHits)
		assert.Equal(t, 25, resp.Limit)
	})

	t.Run("returns contains and exact suggestions, respects existing config rules, and clamps limit to 200", func(t *testing.T) {
		repo := storage.NewMockRepository()
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "kirkland dog food", ItemName: "Kirkland Dog Food", CategoryID: "cat_pets", CategoryName: "Pets", Source: storage.CacheSourceUser,
		}))
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "blue buffalo dog food", ItemName: "Blue Buffalo Dog Food", CategoryID: "cat_pets", CategoryName: "Pets", Source: storage.CacheSourceLearned,
		}))
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "organic oat milk", ItemName: "Organic Oat Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Source: storage.CacheSourceUser,
		}))
		_, err := repo.GetCachedCategory("organic oat milk")
		require.NoError(t, err)
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "tidy cats litter", ItemName: "Tidy Cats Litter", CategoryID: "cat_pets", CategoryName: "Pets", Source: storage.CacheSourceUser,
		}))
		for range 3 {
			_, err = repo.GetCachedCategory("tidy cats litter")
			require.NoError(t, err)
		}

		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				Rules: []config.CategorizationRule{
					{Contains: "litter", Category: "Pets"},
				},
			},
		}
		h := NewCacheHandler(repo, cfg, nil)
		rec := httptest.NewRecorder()
		h.SuggestRules(rec, httptest.NewRequest(http.MethodGet, "/api/cache/suggest-rules?min_hits=1&limit=999", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.CacheSuggestRulesResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, 1, resp.MinHits)
		assert.Equal(t, 200, resp.Limit)
		assert.Equal(t, 2, resp.Count)
		require.Len(t, resp.Suggestions, 2)

		assert.Equal(t, "dog food", resp.Suggestions[0].Contains)
		assert.Empty(t, resp.Suggestions[0].Exact)
		assert.Equal(t, "Pets", resp.Suggestions[0].Category)
		assert.Equal(t, 2, resp.Suggestions[0].MatchCount)
		assert.Equal(t, []string{"user", "learned"}, resp.Suggestions[0].Sources)
		assert.ElementsMatch(t, []string{"Kirkland Dog Food", "Blue Buffalo Dog Food"}, resp.Suggestions[0].Examples)

		assert.Equal(t, "Organic Oat Milk", resp.Suggestions[1].Exact)
		assert.Empty(t, resp.Suggestions[1].Contains)
		assert.Equal(t, "Groceries", resp.Suggestions[1].Category)
		assert.Equal(t, 1, resp.Suggestions[1].TotalHits)
		assert.Equal(t, 1, resp.Suggestions[1].MatchCount)
	})

	t.Run("returns 500 on rule compile or repository error", func(t *testing.T) {
		repo := &stubCacheHandlerRepo{
			Repository:       storage.NewMockRepository(),
			listBySourcesErr: errors.New("query failed"),
		}
		h := NewCacheHandler(repo, nil, nil)
		rec := httptest.NewRecorder()
		h.SuggestRules(rec, httptest.NewRequest(http.MethodGet, "/api/cache/suggest-rules", nil))
		assert.Equal(t, http.StatusInternalServerError, rec.Code)

		badRuleCfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				Rules: []config.CategorizationRule{{Regex: "[invalid", Category: "Pets"}},
			},
		}
		hBadRule := NewCacheHandler(storage.NewMockRepository(), badRuleCfg, nil)
		recBadRule := httptest.NewRecorder()
		hBadRule.SuggestRules(recBadRule, httptest.NewRequest(http.MethodGet, "/api/cache/suggest-rules", nil))
		assert.Equal(t, http.StatusInternalServerError, recBadRule.Code)
	})

	t.Run("reads live rules from effectiveCfg so accepted rules drop out immediately", func(t *testing.T) {
		repo := storage.NewMockRepository()
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "organic oat milk", ItemName: "Organic Oat Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Source: storage.CacheSourceUser,
		}))
		for range 2 {
			_, err := repo.GetCachedCategory("organic oat milk")
			require.NoError(t, err)
		}

		liveCfg := &config.Config{}
		h := NewCacheHandler(repo, &config.Config{}, func() *config.Config { return liveCfg })

		recBefore := httptest.NewRecorder()
		h.SuggestRules(recBefore, httptest.NewRequest(http.MethodGet, "/api/cache/suggest-rules?min_hits=2", nil))
		require.Equal(t, http.StatusOK, recBefore.Code)
		var respBefore dto.CacheSuggestRulesResponse
		require.NoError(t, json.Unmarshal(recBefore.Body.Bytes(), &respBefore))
		require.Len(t, respBefore.Suggestions, 1)
		assert.Equal(t, "Organic Oat Milk", respBefore.Suggestions[0].Exact)

		// Swap live snapshot as /api/rules does on accept; next suggest-rules omits it.
		liveCfg = liveCfg.WithCategorizerRules([]config.CategorizationRule{
			{Exact: "Organic Oat Milk", Category: "Groceries"},
		})

		recAfter := httptest.NewRecorder()
		h.SuggestRules(recAfter, httptest.NewRequest(http.MethodGet, "/api/cache/suggest-rules?min_hits=2", nil))
		require.Equal(t, http.StatusOK, recAfter.Code)
		var respAfter dto.CacheSuggestRulesResponse
		require.NoError(t, json.Unmarshal(recAfter.Body.Bytes(), &respAfter))
		assert.Empty(t, respAfter.Suggestions)
	})
}
