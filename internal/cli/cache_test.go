package cli

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	appcache "github.com/eshaffer321/itemize/internal/application/cache"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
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
	require.NoError(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"list"}, &out))
	assert.Contains(t, out.String(), "SOURCE")
	assert.Contains(t, out.String(), "Kirkland Dog Food")
	assert.Contains(t, out.String(), "Organic Whole Milk")
	assert.Contains(t, out.String(), "llm")
	assert.Contains(t, out.String(), "Showing 2 cached item(s).")

	// List with filter.
	out.Reset()
	require.NoError(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"list", "dog"}, &out))
	assert.Contains(t, out.String(), "Kirkland Dog Food")
	assert.NotContains(t, out.String(), "Organic Whole Milk")

	// Delete matching pattern.
	out.Reset()
	require.NoError(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"delete", "dog", "food"}, &out))
	assert.Contains(t, out.String(), `Deleted 1 cached item(s) matching "dog food".`)

	// Clear remaining.
	out.Reset()
	require.NoError(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"clear"}, &out))
	assert.Contains(t, out.String(), "Cleared 1 cached item(s).")

	// List empty.
	out.Reset()
	require.NoError(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"list"}, &out))
	assert.Contains(t, out.String(), "No cached categorizations found.")
}

func TestRunCacheCommand_ValidationErrors(t *testing.T) {
	repo := storage.NewMockRepository()
	var out bytes.Buffer

	require.Error(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, nil, &out))
	require.Error(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"unknown"}, &out))
	require.Error(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"delete"}, &out))
	require.Error(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"clear", "extra"}, &out))
	require.Error(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"suggest-rules", "extra"}, &out))
	require.Error(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"suggest-rules", "-min-hits", "0"}, &out))
	require.Error(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"suggest-rules", "-limit", "0"}, &out))
	require.Error(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"suggest-rules", "-bogus"}, &out))
}

func TestRunCacheCommand_SuggestRules(t *testing.T) {
	t.Run("empty state prints friendly message", func(t *testing.T) {
		repo := storage.NewMockRepository()
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "llm milk", ItemName: "LLM Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Source: storage.CacheSourceLLM,
		}))

		var out bytes.Buffer
		require.NoError(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"suggest-rules"}, &out))
		assert.Contains(t, out.String(), "No new rule suggestions found")
	})

	t.Run("emits valid YAML skipping existing rules and handling special characters", func(t *testing.T) {
		repo := storage.NewMockRepository()
		// Two dog food items -> contains rule.
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "kirkland dog food", ItemName: "Kirkland Dog Food", CategoryID: "cat_pets", CategoryName: "Pets", Source: storage.CacheSourceUser,
		}))
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "blue buffalo dog food", ItemName: "Blue Buffalo Dog Food", CategoryID: "cat_pets", CategoryName: "Pets", Source: storage.CacheSourceLearned,
		}))
		// Single high-hit item with special YAML characters (colon, quotes, hash, newline).
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "special: \"item\" #1\nline2", ItemName: "Special: \"Item\" #1\nline2", CategoryID: "cat_home", CategoryName: "Home: Supplies & #Care", Source: storage.CacheSourceUser,
		}))
		for range 3 {
			_, err := repo.GetCachedCategory("special: \"item\" #1\nline2")
			require.NoError(t, err)
		}
		// Existing rule covers cat litter -> skipped.
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "tidy cats cat litter", ItemName: "Tidy Cats Cat Litter", CategoryID: "cat_pets", CategoryName: "Pets", Source: storage.CacheSourceUser,
		}))
		for range 3 {
			_, err := repo.GetCachedCategory("tidy cats cat litter")
			require.NoError(t, err)
		}

		existing := []config.CategorizationRule{
			{Contains: "cat litter", Category: "Pets"},
		}
		var out bytes.Buffer
		require.NoError(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{ExistingRules: existing}, []string{"suggest-rules", "-min-hits", "2", "-limit", "10"}, &out))

		rendered := out.String()
		assert.Contains(t, rendered, "categorizer:")
		assert.Contains(t, rendered, "rules:")
		assert.Contains(t, rendered, `contains: "dog food"`)
		assert.NotContains(t, rendered, "cat litter")

		// Verify the emitted YAML round-trips cleanly through config.Config and CompileCategorizerRules.
		var parsed config.Config
		require.NoError(t, yaml.Unmarshal([]byte(rendered), &parsed))
		require.Len(t, parsed.Categorizer.Rules, 2)
		assert.Equal(t, "dog food", parsed.Categorizer.Rules[0].Contains)
		assert.Equal(t, "Pets", parsed.Categorizer.Rules[0].Category)
		assert.Equal(t, "Special: \"Item\" #1\nline2", parsed.Categorizer.Rules[1].Exact)
		assert.Equal(t, "Home: Supplies & #Care", parsed.Categorizer.Rules[1].Category)

		compiled, err := clients.CompileCategorizerRules(parsed.Categorizer.Rules)
		require.NoError(t, err)
		require.Len(t, compiled, 2)
	})

	t.Run("detects conflicts beyond 2000 rows and propagates write errors", func(t *testing.T) {
		repo := storage.NewMockRepository()
		// Oldest conflicting row in a different category.
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "organic blend socks", ItemName: "Organic Blend Socks", CategoryID: "cat_cloth", CategoryName: "Clothing", Source: storage.CacheSourceLLM,
		}))
		// Insert >2000 newer llm entries so the conflict is beyond a 2000-row window.
		for i := range 2005 {
			key := fmt.Sprintf("filler item %04d", i)
			require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
				CacheKey: key, ItemName: key, CategoryID: "cat_misc", CategoryName: "Shopping", Source: storage.CacheSourceLLM,
			}))
		}
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "organic blend coffee", ItemName: "Organic Blend Coffee", CategoryID: "cat_groc", CategoryName: "Groceries", Source: storage.CacheSourceUser,
		}))
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "organic blend tea", ItemName: "Organic Blend Tea", CategoryID: "cat_groc", CategoryName: "Groceries", Source: storage.CacheSourceUser,
		}))

		var out bytes.Buffer
		require.NoError(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"suggest-rules", "-min-hits", "1"}, &out))
		assert.NotContains(t, out.String(), `contains: "organic blend"`)

		// Write failure must be returned instead of silently dropped.
		errWriter := failingWriter{err: errors.New("broken pipe")}
		err := RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"suggest-rules", "-min-hits", "1"}, errWriter)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "broken pipe")
	})
}

func TestRunCacheCommand_ListConfidenceAndReviewStatus(t *testing.T) {
	floatPtr := func(v float64) *float64 { return &v }

	lineForItem := func(t *testing.T, output, itemName string) string {
		t.Helper()
		for _, line := range strings.Split(output, "\n") {
			if strings.Contains(line, itemName) {
				return line
			}
		}
		t.Fatalf("item %q not found in output:\n%s", itemName, output)
		return ""
	}

	t.Run("renders confidence and review distinction across sources and edge values", func(t *testing.T) {
		repo := storage.NewMockRepository()
		entries := []*storage.CategoryCacheEntry{
			{
				CacheKey:     "user milk",
				ItemName:     "User Milk",
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       storage.CacheSourceUser,
			},
			{
				CacheKey:     "learned food",
				ItemName:     "Learned Food",
				CategoryID:   "cat_pets",
				CategoryName: "Pets",
				Source:       storage.CacheSourceLearned,
			},
			{
				CacheKey:     "high llm coffee",
				ItemName:     "High LLM Coffee",
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       storage.CacheSourceLLM,
				Confidence:   floatPtr(0.92),
				Model:        "gpt-6-luna",
			},
			{
				CacheKey:     "low llm gadget",
				ItemName:     "Low LLM Gadget",
				CategoryID:   "cat_shop",
				CategoryName: "Shopping",
				Source:       storage.CacheSourceLLM,
				Confidence:   floatPtr(0.52),
				Model:        "gpt-6-luna",
			},
			{
				CacheKey:     "legacy llm item",
				ItemName:     "Legacy LLM Item",
				CategoryID:   "cat_shop",
				CategoryName: "Shopping",
				Source:       storage.CacheSourceLLM,
				Confidence:   nil,
				Model:        "gpt-6-luna",
			},
			{
				CacheKey:     "over one item",
				ItemName:     "Over One Item",
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       storage.CacheSourceLLM,
				Confidence:   floatPtr(1.4),
			},
			{
				CacheKey:     "negative item",
				ItemName:     "Negative Item",
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       storage.CacheSourceLLM,
				Confidence:   floatPtr(-0.2),
			},
			{
				CacheKey:     "nan item",
				ItemName:     "NaN Item",
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       storage.CacheSourceLLM,
				Confidence:   floatPtr(math.NaN()),
			},
			{
				CacheKey:     "inf item",
				ItemName:     "Inf Item",
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Source:       storage.CacheSourceLLM,
				Confidence:   floatPtr(math.Inf(1)),
			},
		}
		for _, e := range entries {
			require.NoError(t, repo.UpsertCachedCategory(e))
		}

		var out bytes.Buffer
		require.NoError(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{}, []string{"list"}, &out))
		rendered := out.String()

		header := strings.Split(rendered, "\n")[0]
		assert.Contains(t, header, "ITEM")
		assert.Contains(t, header, "CATEGORY")
		assert.Contains(t, header, "SOURCE")
		assert.Contains(t, header, "CONFIDENCE")
		assert.Contains(t, header, "HITS")
		assert.Contains(t, header, "MODEL")
		assert.Contains(t, header, "LAST USED")

		userLine := lineForItem(t, rendered, "User Milk")
		assert.Contains(t, userLine, "confirmed")
		assert.NotContains(t, userLine, "[review]")

		learnedLine := lineForItem(t, rendered, "Learned Food")
		assert.Contains(t, learnedLine, "confirmed")
		assert.NotContains(t, learnedLine, "[review]")

		highLine := lineForItem(t, rendered, "High LLM Coffee")
		assert.Contains(t, highLine, "0.92")
		assert.NotContains(t, highLine, "[review]")

		lowLine := lineForItem(t, rendered, "Low LLM Gadget")
		assert.Contains(t, lowLine, "0.52 [review]")

		legacyLine := lineForItem(t, rendered, "Legacy LLM Item")
		assert.Contains(t, legacyLine, "unknown [review]")

		overOneLine := lineForItem(t, rendered, "Over One Item")
		assert.Contains(t, overOneLine, "1.00")
		assert.NotContains(t, overOneLine, "[review]")

		negLine := lineForItem(t, rendered, "Negative Item")
		assert.Contains(t, negLine, "0.00 [review]")

		nanLine := lineForItem(t, rendered, "NaN Item")
		assert.Contains(t, nanLine, "unknown [review]")

		infLine := lineForItem(t, rendered, "Inf Item")
		assert.Contains(t, infLine, "unknown [review]")
	})

	t.Run("custom review threshold controls review badge", func(t *testing.T) {
		repo := storage.NewMockRepository()
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey:     "mid item",
			ItemName:     "Mid Item",
			CategoryID:   "cat_groc",
			CategoryName: "Groceries",
			Source:       storage.CacheSourceLLM,
			Confidence:   floatPtr(0.60),
		}))
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey:     "low item",
			ItemName:     "Low Item",
			CategoryID:   "cat_groc",
			CategoryName: "Groceries",
			Source:       storage.CacheSourceLLM,
			Confidence:   floatPtr(0.35),
		}))

		var out bytes.Buffer
		require.NoError(t, RunCacheCommandWithOptions(repo, CacheCommandOptions{ReviewThreshold: 0.46}, []string{"list"}, &out))
		rendered := out.String()

		midLine := lineForItem(t, rendered, "Mid Item")
		assert.Contains(t, midLine, "0.60")
		assert.NotContains(t, midLine, "[review]")

		lowLine := lineForItem(t, rendered, "Low Item")
		assert.Contains(t, lowLine, "0.35 [review]")
	})
}

func TestResolveCacheReviewThreshold(t *testing.T) {
	testenv.Isolate(t)
	floatPtr := func(v float64) *float64 { return &v }

	t.Run("nil config falls back to LowConfidenceThreshold", func(t *testing.T) {
		assert.InDelta(t, categorizer.LowConfidenceThreshold, appcache.ResolveReviewThreshold(nil), 1e-9)
	})

	t.Run("explicit valid ReviewThreshold is used", func(t *testing.T) {
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				ReviewThreshold: floatPtr(0.46),
			},
		}
		assert.InDelta(t, 0.46, appcache.ResolveReviewThreshold(cfg), 1e-9)
	})

	t.Run("invalid ReviewThreshold falls back without error", func(t *testing.T) {
		for _, invalid := range []float64{0, -0.1, 1.5} {
			cfg := &config.Config{
				Categorizer: config.CategorizerConfig{
					ReviewThreshold: floatPtr(invalid),
				},
			}
			assert.InDelta(t, categorizer.LowConfidenceThreshold, appcache.ResolveReviewThreshold(cfg), 1e-9)
		}
	})

	t.Run("openai-decisions backend default threshold is resolved when explicit threshold is unset", func(t *testing.T) {
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				Provider: "openai-decisions",
			},
			OpenAI: config.OpenAIConfig{
				APIKey: "sk-test-key",
			},
		}
		assert.InDelta(t, 0.46, appcache.ResolveReviewThreshold(cfg), 1e-9)
	})
}
