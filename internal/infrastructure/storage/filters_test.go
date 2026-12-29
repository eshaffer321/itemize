package storage

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

func TestListCachedCategoriesFiltered_SQLiteAndMockParity(t *testing.T) {
	testenv.Isolate(t)

	floatPtr := func(v float64) *float64 { return &v }
	boolPtr := func(v bool) *bool { return &v }

	seed := func(t *testing.T, repo Repository) {
		t.Helper()
		entries := []CategoryCacheEntry{
			{
				CacheKey:     "user milk",
				ItemName:     "User Milk",
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       CacheSourceUser,
				Confidence:   floatPtr(1.0),
			},
			{
				CacheKey:     "learned coffee",
				ItemName:     "Learned Coffee",
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       CacheSourceLearned,
				Confidence:   floatPtr(1.0),
			},
			{
				CacheKey:     "llm high towels",
				ItemName:     "LLM High Towels",
				CategoryID:   "cat_home",
				CategoryName: "Household",
				Source:       CacheSourceLLM,
				Confidence:   floatPtr(0.91),
				Model:        "gpt-6-luna",
			},
			{
				CacheKey:     "llm mid gadget",
				ItemName:     "LLM Mid Gadget",
				CategoryID:   "cat_elec",
				CategoryName: "Electronics",
				Source:       CacheSourceLLM,
				Confidence:   floatPtr(0.60),
				Model:        "gpt-6-luna",
			},
			{
				CacheKey:     "llm unknown milk",
				ItemName:     "LLM Unknown Milk",
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       CacheSourceLLM,
				Confidence:   nil,
			},
			{
				CacheKey:     "llm inf confidence",
				ItemName:     "LLM Inf Confidence",
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       CacheSourceLLM,
				Confidence:   floatPtr(math.Inf(1)),
			},
			{
				CacheKey:     "llm maxfloat confidence",
				ItemName:     "LLM MaxFloat Confidence",
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       CacheSourceLLM,
				Confidence:   floatPtr(math.MaxFloat64),
			},
		}
		for i := range entries {
			require.NoError(t, repo.UpsertCachedCategory(&entries[i]))
		}
	}

	runSuite := func(t *testing.T, repo Repository) {
		seed(t, repo)

		t.Run("source filter matches user, learned, llm", func(t *testing.T) {
			users, err := repo.ListCachedCategoriesFiltered(CategoryCacheFilter{Source: CacheSourceUser})
			require.NoError(t, err)
			require.Len(t, users, 1)
			assert.Equal(t, "user milk", users[0].CacheKey)

			learned, err := repo.ListCachedCategoriesFiltered(CategoryCacheFilter{Source: CacheSourceLearned})
			require.NoError(t, err)
			require.Len(t, learned, 1)
			assert.Equal(t, "learned coffee", learned[0].CacheKey)

			llm, err := repo.ListCachedCategoriesFiltered(CategoryCacheFilter{Source: CacheSourceLLM})
			require.NoError(t, err)
			assert.Len(t, llm, 5)
		})

		t.Run("needs_review=true returns only low/nil/non-finite confidence llm entries", func(t *testing.T) {
			rows, err := repo.ListCachedCategoriesFiltered(CategoryCacheFilter{
				NeedsReview:     boolPtr(true),
				ReviewThreshold: 0.75,
			})
			require.NoError(t, err)
			keys := make([]string, 0, len(rows))
			for _, r := range rows {
				keys = append(keys, r.CacheKey)
			}
			assert.ElementsMatch(t, []string{"llm mid gadget", "llm unknown milk", "llm inf confidence"}, keys)
		})

		t.Run("needs_review=false returns confirmed and high-confidence llm entries", func(t *testing.T) {
			rows, err := repo.ListCachedCategoriesFiltered(CategoryCacheFilter{
				NeedsReview:     boolPtr(false),
				ReviewThreshold: 0.75,
			})
			require.NoError(t, err)
			keys := make([]string, 0, len(rows))
			for _, r := range rows {
				keys = append(keys, r.CacheKey)
			}
			assert.ElementsMatch(t, []string{"user milk", "learned coffee", "llm high towels", "llm maxfloat confidence"}, keys)
		})

		t.Run("custom ReviewThreshold adjusts boundary", func(t *testing.T) {
			rows, err := repo.ListCachedCategoriesFiltered(CategoryCacheFilter{
				NeedsReview:     boolPtr(true),
				ReviewThreshold: 0.50,
			})
			require.NoError(t, err)
			keys := make([]string, 0, len(rows))
			for _, r := range rows {
				keys = append(keys, r.CacheKey)
			}
			assert.ElementsMatch(t, []string{"llm unknown milk", "llm inf confidence"}, keys)
		})

		t.Run("query + source + needs_review + limit apply limit after filtering", func(t *testing.T) {
			rows, err := repo.ListCachedCategoriesFiltered(CategoryCacheFilter{
				Query:           "milk",
				Source:          CacheSourceLLM,
				NeedsReview:     boolPtr(true),
				ReviewThreshold: 0.75,
				Limit:           1,
			})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, "llm unknown milk", rows[0].CacheKey)
		})
	}

	t.Run("sqlite", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "cache_filter.db")
		store, err := NewStorage(dbPath)
		require.NoError(t, err)
		defer func() { _ = store.Close() }()
		runSuite(t, store)
	})

	t.Run("mock", func(t *testing.T) {
		runSuite(t, NewMockRepository())
	})
}

func TestListOrders_RunIDAndNeedsReview_SQLiteAndMockParity(t *testing.T) {
	testenv.Isolate(t)

	boolPtr := func(v bool) *bool { return &v }
	baseTime := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	seed := func(t *testing.T, repo Repository) (int64, int64) {
		t.Helper()
		run1, err := repo.StartSyncRun("Costco", 14, true)
		require.NoError(t, err)
		run2, err := repo.StartSyncRun("Costco", 14, false)
		require.NoError(t, err)

		// ORD-LOW: dry-run in run1 (low-confidence LLM), later succeeded in run2 with user override.
		require.NoError(t, repo.SaveRecord(&ProcessingRecord{
			RunID:       run1,
			OrderID:     "ORD-LOW",
			Provider:    "costco",
			OrderDate:   baseTime,
			ProcessedAt: baseTime,
			OrderTotal:  40.00,
			Status:      "dry-run",
			DryRun:      true,
			Items: []OrderItem{
				{Name: "Mystery Snack", Source: "llm", Confidence: 0.55, CategoryID: "cat_groc"},
			},
		}))
		// Second attempt in run1 for same order should be deduplicated to latest attempt in run1.
		require.NoError(t, repo.SaveRecord(&ProcessingRecord{
			RunID:       run1,
			OrderID:     "ORD-LOW",
			Provider:    "costco",
			OrderDate:   baseTime,
			ProcessedAt: baseTime.Add(time.Minute),
			OrderTotal:  40.00,
			Status:      "dry-run",
			DryRun:      true,
			Items: []OrderItem{
				{Name: "Mystery Snack", Source: "llm", Confidence: 0.58, CategoryID: "cat_groc"},
			},
		}))
		// Run2 commits ORD-LOW with confirmed user category -> processing_records is now clean!
		require.NoError(t, repo.SaveRecord(&ProcessingRecord{
			RunID:       run2,
			OrderID:     "ORD-LOW",
			Provider:    "costco",
			OrderDate:   baseTime,
			ProcessedAt: baseTime.Add(time.Hour),
			OrderTotal:  40.00,
			Status:      "success",
			DryRun:      false,
			Items: []OrderItem{
				{Name: "Mystery Snack", Source: "user", Confidence: 1.0, CategoryID: "cat_groc", NeedsReview: true}, // user overrides ignore NeedsReview
			},
		}))

		// ORD-UNASSIGNED: source="none"
		require.NoError(t, repo.SaveRecord(&ProcessingRecord{
			RunID:       run2,
			OrderID:     "ORD-UNASSIGNED",
			Provider:    "costco",
			OrderDate:   baseTime.Add(2 * time.Hour),
			ProcessedAt: baseTime.Add(2 * time.Hour),
			OrderTotal:  19.99,
			Status:      "success",
			Items: []OrderItem{
				{Name: "Unknown Item", Source: "none", Unmapped: true, NeedsReview: true},
			},
		}))

		// ORD-CACHE-LLM: cached llm guess below threshold
		require.NoError(t, repo.SaveRecord(&ProcessingRecord{
			RunID:       run2,
			OrderID:     "ORD-CACHE-LLM",
			Provider:    "amazon",
			OrderDate:   baseTime.Add(3 * time.Hour),
			ProcessedAt: baseTime.Add(3 * time.Hour),
			OrderTotal:  25.00,
			Status:      "success",
			Items: []OrderItem{
				{Name: "USB Cable", Source: "cache", CacheSource: "llm", Confidence: 0.62, CategoryID: "cat_elec"},
			},
		}))

		// ORD-CACHE-USER: cached user override with low confidence/needs_review -> MUST NOT need review
		require.NoError(t, repo.SaveRecord(&ProcessingRecord{
			RunID:       run2,
			OrderID:     "ORD-CACHE-USER",
			Provider:    "amazon",
			OrderDate:   baseTime.Add(4 * time.Hour),
			ProcessedAt: baseTime.Add(4 * time.Hour),
			OrderTotal:  15.00,
			Status:      "success",
			Items: []OrderItem{
				{Name: "Confirmed Cable", Source: "cache", CacheSource: "user", Confidence: 0.10, NeedsReview: true, CategoryID: "cat_elec"},
			},
		}))

		// ORD-EXPLICIT: high-confidence LLM with explicit needs_review=true
		require.NoError(t, repo.SaveRecord(&ProcessingRecord{
			RunID:       run2,
			OrderID:     "ORD-EXPLICIT",
			Provider:    "walmart",
			OrderDate:   baseTime.Add(5 * time.Hour),
			ProcessedAt: baseTime.Add(5 * time.Hour),
			OrderTotal:  30.00,
			Status:      "success",
			Items: []OrderItem{
				{Name: "Ambiguous Combo", Source: "llm", Confidence: 0.92, NeedsReview: true, CategoryID: "cat_home"},
			},
		}))

		// ORD-CLEAN: rule + high-confidence llm + legacy empty-source item
		require.NoError(t, repo.SaveRecord(&ProcessingRecord{
			RunID:       run2,
			OrderID:     "ORD-CLEAN",
			Provider:    "walmart",
			OrderDate:   baseTime.Add(6 * time.Hour),
			ProcessedAt: baseTime.Add(6 * time.Hour),
			OrderTotal:  55.00,
			Status:      "success",
			Items: []OrderItem{
				{Name: "Milk", Source: "rule", Confidence: 0.0, CategoryID: "cat_groc"},
				{Name: "Bread", Source: "llm", Confidence: 0.91, CategoryID: "cat_groc"},
				{Name: "Legacy Item", Source: ""},
			},
		}))

		return run1, run2
	}

	runSuite := func(t *testing.T, repo Repository) {
		run1, run2 := seed(t, repo)

		t.Run("run_id queries historical attempts deduplicated per order_id", func(t *testing.T) {
			res, err := repo.ListOrders(OrderFilters{RunID: run1})
			require.NoError(t, err)
			assert.Equal(t, 1, res.TotalCount)
			require.Len(t, res.Orders, 1)
			assert.Equal(t, "ORD-LOW", res.Orders[0].OrderID)
			assert.Equal(t, run1, res.Orders[0].RunID)
			assert.Equal(t, "dry-run", res.Orders[0].Status)
			assert.True(t, res.Orders[0].DryRun)
			require.Len(t, res.Orders[0].Items, 1)
			assert.InDelta(t, 0.58, res.Orders[0].Items[0].Confidence, 1e-9, "should keep latest attempt for order within run")
		})

		t.Run("run_id + needs_review=true on historical run sees that run's low-confidence items", func(t *testing.T) {
			res, err := repo.ListOrders(OrderFilters{
				RunID:           run1,
				NeedsReview:     boolPtr(true),
				ReviewThreshold: 0.75,
			})
			require.NoError(t, err)
			assert.Equal(t, 1, res.TotalCount)
			require.Len(t, res.Orders, 1)
			assert.Equal(t, "ORD-LOW", res.Orders[0].OrderID)
		})

		t.Run("needs_review=true on processing_records matches low/unassigned/explicit items only", func(t *testing.T) {
			res, err := repo.ListOrders(OrderFilters{
				NeedsReview:     boolPtr(true),
				ReviewThreshold: 0.75,
			})
			require.NoError(t, err)
			ids := make([]string, 0, len(res.Orders))
			for _, o := range res.Orders {
				ids = append(ids, o.OrderID)
			}
			assert.Equal(t, 3, res.TotalCount)
			assert.ElementsMatch(t, []string{"ORD-UNASSIGNED", "ORD-CACHE-LLM", "ORD-EXPLICIT"}, ids)
		})

		t.Run("needs_review=false excludes needs-review orders", func(t *testing.T) {
			res, err := repo.ListOrders(OrderFilters{
				NeedsReview:     boolPtr(false),
				ReviewThreshold: 0.75,
			})
			require.NoError(t, err)
			ids := make([]string, 0, len(res.Orders))
			for _, o := range res.Orders {
				ids = append(ids, o.OrderID)
			}
			assert.Equal(t, 3, res.TotalCount)
			assert.ElementsMatch(t, []string{"ORD-LOW", "ORD-CACHE-USER", "ORD-CLEAN"}, ids)
		})

		t.Run("custom ReviewThreshold clears mid-confidence cache-llm order", func(t *testing.T) {
			res, err := repo.ListOrders(OrderFilters{
				RunID:           run2,
				NeedsReview:     boolPtr(true),
				ReviewThreshold: 0.50,
			})
			require.NoError(t, err)
			ids := make([]string, 0, len(res.Orders))
			for _, o := range res.Orders {
				ids = append(ids, o.OrderID)
			}
			assert.ElementsMatch(t, []string{"ORD-UNASSIGNED", "ORD-EXPLICIT"}, ids)
		})

		t.Run("padded provenance whitespace matches RecordNeedsReview across SQLite and mock", func(t *testing.T) {
			paddedRecords := []*ProcessingRecord{
				{
					RunID:       run2,
					OrderID:     "ORD-PADDED-LLM",
					Provider:    "costco",
					OrderDate:   time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC),
					ProcessedAt: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
					Status:      "success",
					Items:       []OrderItem{{Name: "Padded LLM", CategoryID: "cat_groc", Source: "\tllm\t", Confidence: 0.50}},
				},
				{
					RunID:       run2,
					OrderID:     "ORD-PADDED-CACHE-LLM",
					Provider:    "costco",
					OrderDate:   time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC),
					ProcessedAt: time.Date(2026, 12, 22, 10, 1, 0, 0, time.UTC),
					Status:      "success",
					Items:       []OrderItem{{Name: "Padded Cache LLM", CategoryID: "cat_groc", Source: " cache\n", CacheSource: "\tllm ", Confidence: 0.50}},
				},
				{
					RunID:       run2,
					OrderID:     "ORD-PADDED-NONE",
					Provider:    "costco",
					OrderDate:   time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC),
					ProcessedAt: time.Date(2026, 12, 22, 10, 2, 0, 0, time.UTC),
					Status:      "success",
					Items:       []OrderItem{{Name: "Padded None", Source: "\tnone\r\n", Confidence: 0.99}},
				},
			}
			for _, rec := range paddedRecords {
				require.NoError(t, repo.SaveRecord(rec))
				assert.True(t, RecordNeedsReview(rec, 0.75), rec.OrderID)
			}

			resTrue, err := repo.ListOrders(OrderFilters{NeedsReview: boolPtr(true), ReviewThreshold: 0.75})
			require.NoError(t, err)
			var idsTrue []string
			for _, o := range resTrue.Orders {
				idsTrue = append(idsTrue, o.OrderID)
			}
			for _, rec := range paddedRecords {
				assert.Contains(t, idsTrue, rec.OrderID)
			}

			resFalse, err := repo.ListOrders(OrderFilters{NeedsReview: boolPtr(false), ReviewThreshold: 0.75})
			require.NoError(t, err)
			var idsFalse []string
			for _, o := range resFalse.Orders {
				idsFalse = append(idsFalse, o.OrderID)
			}
			for _, rec := range paddedRecords {
				assert.NotContains(t, idsFalse, rec.OrderID)
			}
		})
	}

	t.Run("sqlite", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "orders_filter.db")
		store, err := NewStorage(dbPath)
		require.NoError(t, err)
		defer func() { _ = store.Close() }()
		runSuite(t, store)

		// Corrupt items_json must not break SQLite json_each query.
		_, err = store.db.Exec(`UPDATE processing_records SET items_json = '{corrupt' WHERE order_id = 'ORD-CLEAN'`)
		require.NoError(t, err)
		res, err := store.ListOrders(OrderFilters{NeedsReview: boolPtr(true)})
		require.NoError(t, err)
		assert.Equal(t, 6, res.TotalCount)
	})

	t.Run("mock", func(t *testing.T) {
		runSuite(t, NewMockRepository())
	})
}
