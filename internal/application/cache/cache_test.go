package cache

import (
	"errors"
	"math"
	"testing"

	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubCacheRepo struct {
	*storage.MockRepository
	listBySourcesErr error
	listAllErr       error
}

func (s *stubCacheRepo) ListCachedCategoriesBySources(sources []string, limit int) ([]storage.CategoryCacheEntry, error) {
	if s.listBySourcesErr != nil {
		return nil, s.listBySourcesErr
	}
	return s.MockRepository.ListCachedCategoriesBySources(sources, limit)
}

func (s *stubCacheRepo) ListAllCachedCategories() ([]storage.CategoryCacheEntry, error) {
	if s.listAllErr != nil {
		return nil, s.listAllErr
	}
	return s.MockRepository.ListAllCachedCategories()
}

func TestResolveReviewThreshold(t *testing.T) {
	testenv.Isolate(t)
	floatPtr := func(v float64) *float64 { return &v }

	t.Run("nil config falls back to LowConfidenceThreshold", func(t *testing.T) {
		assert.InDelta(t, categorizer.LowConfidenceThreshold, ResolveReviewThreshold(nil), 1e-9)
	})

	t.Run("explicit valid ReviewThreshold overrides backend default", func(t *testing.T) {
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				ReviewThreshold: floatPtr(0.62),
			},
		}
		assert.InDelta(t, 0.62, ResolveReviewThreshold(cfg), 1e-9)
	})

	t.Run("invalid ReviewThreshold falls back safely", func(t *testing.T) {
		for _, bad := range []float64{0, -0.5, 1.25} {
			cfg := &config.Config{
				Categorizer: config.CategorizerConfig{
					ReviewThreshold: floatPtr(bad),
				},
			}
			assert.InDelta(t, categorizer.LowConfidenceThreshold, ResolveReviewThreshold(cfg), 1e-9)
		}
	})

	t.Run("uses backend DefaultReviewThreshold when explicit threshold is unset", func(t *testing.T) {
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				Provider: "openai-decisions",
			},
			OpenAI: config.OpenAIConfig{
				APIKey: "sk-test-key",
			},
		}
		assert.InDelta(t, 0.46, ResolveReviewThreshold(cfg), 1e-9)
	})
}

func TestEvaluateConfidence(t *testing.T) {
	floatPtr := func(v float64) *float64 { return &v }

	tests := []struct {
		name        string
		source      string
		confidence  *float64
		threshold   float64
		wantConf    *float64
		wantConfirm bool
		wantReview  bool
	}{
		{
			name:        "user source is confirmed and never needs review",
			source:      " USER ",
			confidence:  floatPtr(1.0),
			threshold:   0.75,
			wantConf:    floatPtr(1.0),
			wantConfirm: true,
			wantReview:  false,
		},
		{
			name:        "learned source with nil confidence is confirmed",
			source:      storage.CacheSourceLearned,
			confidence:  nil,
			threshold:   0.75,
			wantConf:    nil,
			wantConfirm: true,
			wantReview:  false,
		},
		{
			name:        "llm high confidence passes threshold",
			source:      storage.CacheSourceLLM,
			confidence:  floatPtr(0.88),
			threshold:   0.75,
			wantConf:    floatPtr(0.88),
			wantConfirm: false,
			wantReview:  false,
		},
		{
			name:        "llm low confidence triggers review",
			source:      storage.CacheSourceLLM,
			confidence:  floatPtr(0.50),
			threshold:   0.75,
			wantConf:    floatPtr(0.50),
			wantConfirm: false,
			wantReview:  true,
		},
		{
			name:        "llm nil confidence triggers review",
			source:      storage.CacheSourceLLM,
			confidence:  nil,
			threshold:   0.75,
			wantConf:    nil,
			wantConfirm: false,
			wantReview:  true,
		},
		{
			name:        "non-finite confidence is dropped and triggers review",
			source:      storage.CacheSourceLLM,
			confidence:  floatPtr(math.NaN()),
			threshold:   0.75,
			wantConf:    nil,
			wantConfirm: false,
			wantReview:  true,
		},
		{
			name:        "infinite confidence is dropped and triggers review",
			source:      storage.CacheSourceLLM,
			confidence:  floatPtr(math.Inf(1)),
			threshold:   0.75,
			wantConf:    nil,
			wantConfirm: false,
			wantReview:  true,
		},
		{
			name:        "out-of-range confidence values are clamped to [0, 1]",
			source:      storage.CacheSourceLLM,
			confidence:  floatPtr(1.4),
			threshold:   0.75,
			wantConf:    floatPtr(1.0),
			wantConfirm: false,
			wantReview:  false,
		},
		{
			name:        "negative confidence clamps to 0 and needs review",
			source:      storage.CacheSourceLLM,
			confidence:  floatPtr(-0.2),
			threshold:   0.75,
			wantConf:    floatPtr(0.0),
			wantConfirm: false,
			wantReview:  true,
		},
		{
			name:        "non-positive or NaN threshold falls back to LowConfidenceThreshold",
			source:      storage.CacheSourceLLM,
			confidence:  floatPtr(0.70),
			threshold:   math.NaN(),
			wantConf:    floatPtr(0.70),
			wantConfirm: false,
			wantReview:  true,
		},
		{
			name:        "custom lower threshold clears mid confidence",
			source:      storage.CacheSourceLLM,
			confidence:  floatPtr(0.60),
			threshold:   0.46,
			wantConf:    floatPtr(0.60),
			wantConfirm: false,
			wantReview:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := EvaluateConfidence(tc.source, tc.confidence, tc.threshold)
			assert.Equal(t, tc.wantConfirm, got.Confirmed)
			assert.Equal(t, tc.wantReview, got.NeedsReview)
			if tc.wantConf == nil {
				assert.Nil(t, got.Confidence)
			} else {
				require.NotNil(t, got.Confidence)
				assert.InDelta(t, *tc.wantConf, *got.Confidence, 1e-9)
				if tc.confidence != nil {
					assert.NotSame(t, tc.confidence, got.Confidence, "returned pointer should not alias input")
				}
			}
		})
	}
}

func TestSuggestRules(t *testing.T) {
	t.Run("rejects nil repo and negative options", func(t *testing.T) {
		_, err := SuggestRules(nil, SuggestRulesOptions{})
		require.ErrorIs(t, err, ErrNilRepository)

		repo := storage.NewMockRepository()
		_, err = SuggestRules(repo, SuggestRulesOptions{MinHits: -1})
		require.ErrorIs(t, err, ErrInvalidParam)

		_, err = SuggestRules(repo, SuggestRulesOptions{Limit: -1})
		require.ErrorIs(t, err, ErrInvalidParam)
	})

	t.Run("propagates rule compilation and repository errors", func(t *testing.T) {
		repo := storage.NewMockRepository()
		_, err := SuggestRules(repo, SuggestRulesOptions{
			ExistingRules: []config.CategorizationRule{{Regex: "[invalid", Category: "Pets"}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "compile existing categorizer rules")

		srcErr := errors.New("confirmed query failed")
		_, err = SuggestRules(&stubCacheRepo{MockRepository: repo, listBySourcesErr: srcErr}, SuggestRulesOptions{})
		require.ErrorIs(t, err, srcErr)

		allErr := errors.New("all query failed")
		_, err = SuggestRules(&stubCacheRepo{MockRepository: repo, listAllErr: allErr}, SuggestRulesOptions{})
		require.ErrorIs(t, err, allErr)
	})

	t.Run("suggests contains and exact rules while respecting existing rules and defaults", func(t *testing.T) {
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
		for range 2 {
			_, err := repo.GetCachedCategory("organic oat milk")
			require.NoError(t, err)
		}
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "tidy cats litter", ItemName: "Tidy Cats Litter", CategoryID: "cat_pets", CategoryName: "Pets", Source: storage.CacheSourceUser,
		}))
		for range 3 {
			_, err := repo.GetCachedCategory("tidy cats litter")
			require.NoError(t, err)
		}

		suggestions, err := SuggestRules(repo, SuggestRulesOptions{
			ExistingRules: []config.CategorizationRule{{Contains: "litter", Category: "Pets"}},
		})
		require.NoError(t, err)
		require.Len(t, suggestions, 2)
		assert.Equal(t, "dog food", suggestions[0].Contains)
		assert.Equal(t, "Pets", suggestions[0].Category)
		assert.Equal(t, 2, suggestions[0].MatchCount)
		assert.Equal(t, "Organic Oat Milk", suggestions[1].Exact)
		assert.Equal(t, "Groceries", suggestions[1].Category)
		assert.Equal(t, 2, suggestions[1].TotalHits)
	})
}

func TestValidateSourceFilter(t *testing.T) {
	got, err := ValidateSourceFilter("")
	require.NoError(t, err)
	assert.Equal(t, "", got)

	for _, tc := range []struct{ in, want string }{
		{" user ", storage.CacheSourceUser},
		{"LEARNED", storage.CacheSourceLearned},
		{"llm", storage.CacheSourceLLM},
	} {
		got, err := ValidateSourceFilter(tc.in)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got)
	}

	_, err = ValidateSourceFilter("rule")
	require.ErrorIs(t, err, ErrInvalidParam)
}

func TestUpsertUserOverride(t *testing.T) {
	t.Run("rejects nil repo and missing required fields", func(t *testing.T) {
		_, err := UpsertUserOverride(nil, UpsertUserOverrideInput{
			ItemName: "Milk", CategoryID: "cat_groc", CategoryName: "Groceries",
		})
		require.ErrorIs(t, err, ErrNilRepository)

		repo := storage.NewMockRepository()
		for _, bad := range []UpsertUserOverrideInput{
			{CategoryID: "cat_groc", CategoryName: "Groceries"},
			{ItemName: "   ", CacheKey: " ", CategoryID: "cat_groc", CategoryName: "Groceries"},
			{ItemName: "Milk", CategoryID: " ", CategoryName: "Groceries"},
			{ItemName: "Milk", CategoryID: "cat_groc", CategoryName: " "},
		} {
			_, err := UpsertUserOverride(repo, bad)
			require.ErrorIs(t, err, ErrInvalidParam)
		}
	})

	t.Run("derives normalized cache key from item_name and upgrades llm/learned entries to user", func(t *testing.T) {
		repo := storage.NewMockRepository()
		low := 0.42
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey:     "kirkland milk",
			ItemName:     "Kirkland Milk",
			CategoryID:   "cat_other",
			CategoryName: "Shopping",
			Source:       storage.CacheSourceLLM,
			Confidence:   &low,
			Model:        "gpt-6-luna",
		}))
		_, err := repo.GetCachedCategory("kirkland milk")
		require.NoError(t, err)

		entry, err := UpsertUserOverride(repo, UpsertUserOverrideInput{
			ItemName:     "  Kirkland Milk ",
			CategoryID:   "cat_groc",
			CategoryName: "Groceries",
		})
		require.NoError(t, err)
		assert.Equal(t, "kirkland milk", entry.CacheKey)
		assert.Equal(t, "Kirkland Milk", entry.ItemName)
		assert.Equal(t, "cat_groc", entry.CategoryID)
		assert.Equal(t, "Groceries", entry.CategoryName)
		assert.Equal(t, storage.CacheSourceUser, entry.Source)
		require.NotNil(t, entry.Confidence)
		assert.InDelta(t, 1.0, *entry.Confidence, 1e-9)
		assert.Empty(t, entry.Model)
		assert.Equal(t, 1, entry.HitCount, "existing hit_count should be preserved")

		// Subsequent learned upsert cannot downgrade user override.
		written, err := repo.UpsertCachedCategoryPreserving(&storage.CategoryCacheEntry{
			CacheKey:     "kirkland milk",
			ItemName:     "Kirkland Milk",
			CategoryID:   "cat_other",
			CategoryName: "Shopping",
			Source:       storage.CacheSourceLearned,
		})
		require.NoError(t, err)
		assert.False(t, written)
	})

	t.Run("preserves existing item_name when updating by cache_key only", func(t *testing.T) {
		repo := storage.NewMockRepository()
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey:     "organic oats",
			ItemName:     "Organic Oats 32oz",
			CategoryID:   "cat_old",
			CategoryName: "Old",
			Source:       storage.CacheSourceLearned,
		}))

		entry, err := UpsertUserOverride(repo, UpsertUserOverrideInput{
			CacheKey:     " ORGANIC OATS ",
			CategoryID:   "cat_groc",
			CategoryName: "Groceries",
		})
		require.NoError(t, err)
		assert.Equal(t, "organic oats", entry.CacheKey)
		assert.Equal(t, "Organic Oats 32oz", entry.ItemName)
		assert.Equal(t, storage.CacheSourceUser, entry.Source)
	})

	t.Run("returns lookup error before writing when updating by cache_key only", func(t *testing.T) {
		peekErr := errors.New("sqlite busy")
		repo := &failingPeekCacheRepo{
			Repository: storage.NewMockRepository(),
			peekErr:    peekErr,
		}
		_, err := UpsertUserOverride(repo, UpsertUserOverrideInput{
			CacheKey:     "organic oats",
			CategoryID:   "cat_groc",
			CategoryName: "Groceries",
		})
		require.ErrorIs(t, err, peekErr)
		assert.False(t, repo.upserted, "must not overwrite display name when lookup fails")
	})
}

type failingPeekCacheRepo struct {
	storage.Repository
	peekErr  error
	upserted bool
}

func (r *failingPeekCacheRepo) PeekCachedCategory(string) (*storage.CategoryCacheEntry, error) {
	return nil, r.peekErr
}

func (r *failingPeekCacheRepo) UpsertCachedCategoryPreserving(*storage.CategoryCacheEntry) (bool, error) {
	r.upserted = true
	return true, nil
}
