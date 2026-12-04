package categorizer

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSelectFewShotExamples_FiltersValidatesAndDeduplicates(t *testing.T) {
	categories := []Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_pets", Name: "Pets"},
	}
	batch := []Item{{Name: "Kirkland Dog Treats", Price: 12.99}}

	candidates := []Example{
		// Valid user example.
		{ItemName: "Kirkland Dog Food", CategoryID: "cat_pets", CategoryName: "Old Name", Source: SourceUser, HitCount: 2},
		// Duplicate item name with lower source (learned) should lose to user.
		{ItemName: "  kirkland dog food ", CategoryID: "cat_groc", CategoryName: "Groceries", Source: SourceLearned, HitCount: 99},
		// LLM source must be rejected.
		{ItemName: "Organic Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Source: SourceLLM, HitCount: 10},
		// Deleted/excluded CategoryID must be dropped even if CategoryName matches an active one!
		{ItemName: "Deleted Cat Item", CategoryID: "cat_deleted", CategoryName: "Groceries", Source: SourceUser, HitCount: 10},
		// Empty CategoryID resolves by active CategoryName.
		{ItemName: "Dog Biscuit", CategoryID: "", CategoryName: "  groceries ", Source: SourceLearned, HitCount: 1},
		// Empty CategoryID with inactive CategoryName is dropped.
		{ItemName: "Missing Cat", CategoryID: "", CategoryName: "Nonexistent", Source: SourceUser, HitCount: 5},
		// Control characters & newlines sanitized.
		{ItemName: "Line1\nLine2\t\x00Tab", CategoryID: "cat_groc", CategoryName: "Groceries", Source: SourceUser, HitCount: 1},
		// Control-only item name dropped.
		{ItemName: "\n\t\r", CategoryID: "cat_groc", CategoryName: "Groceries", Source: SourceUser, HitCount: 1},
	}

	got := selectFewShotExamples(batch, categories, candidates, DefaultMaxFewShotExamples)
	require.Len(t, got, 3)

	// Token-matching "Kirkland Dog Food" ranks first, with canonical CategoryName "Pets".
	assert.Equal(t, Example{
		ItemName:     "Kirkland Dog Food",
		CategoryID:   "cat_pets",
		CategoryName: "Pets",
		Source:       SourceUser,
		HitCount:     2,
	}, got[0])

	// "Dog Biscuit" shares "dog" token with batch, so it ranks second ahead of unrelated "Line1 Line2 Tab".
	assert.Equal(t, "Dog Biscuit", got[1].ItemName)
	assert.Equal(t, "cat_groc", got[1].CategoryID)
	assert.Equal(t, "Groceries", got[1].CategoryName)

	assert.Equal(t, "Line1 Line2 Tab", got[2].ItemName)
}

func TestSelectFewShotExamples_PrioritizesSimilarityAndCapsDeterministically(t *testing.T) {
	categories := []Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_home", Name: "Home & Garden"},
		{ID: "cat_health", Name: "Health & Wellness"},
	}
	batch := []Item{
		{Name: "Kirkland Organic Almond Milk 6pk", RetailerCategory: "Beverages", Price: 9.99},
	}

	candidates := []Example{
		// Unrelated user item with huge HitCount — should rank below token-similar items.
		{ItemName: "Bounty Paper Towels", CategoryID: "cat_home", Source: SourceUser, HitCount: 100},
		// Shares 1 token ("milk")
		{ItemName: "Horizon Whole Milk", CategoryID: "cat_groc", Source: SourceUser, HitCount: 1},
		// Shares 2 tokens ("almond", "milk") with high Jaccard
		{ItemName: "Silk Almond Milk", CategoryID: "cat_groc", Source: SourceLearned, HitCount: 1},
		// Shares 3 tokens ("kirkland", "organic", "almond", "milk" -> actually 4!)
		{ItemName: "Kirkland Signature Organic Almond Milk", CategoryID: "cat_groc", Source: SourceLearned, HitCount: 1},
		// Stopword-only overlap ("6pk" / "oz") must NOT count as similarity!
		{ItemName: "Widget 6pk 12oz", CategoryID: "cat_home", Source: SourceUser, HitCount: 5},
		// Tie-breaker check among unrelated: user > learned, hit_count DESC, alpha ASC.
		{ItemName: "Zebra Cleaner", CategoryID: "cat_home", Source: SourceUser, HitCount: 5},
		{ItemName: "Alpha Cleaner", CategoryID: "cat_home", Source: SourceUser, HitCount: 5},
		{ItemName: "Omega Supplement", CategoryID: "cat_health", Source: SourceLearned, HitCount: 50},
	}

	got := selectFewShotExamples(batch, categories, candidates, 6)
	require.Len(t, got, 6)

	names := make([]string, len(got))
	for i, ex := range got {
		names[i] = ex.ItemName
	}
	assert.Equal(t, []string{
		"Kirkland Signature Organic Almond Milk",
		"Silk Almond Milk",
		"Horizon Whole Milk",
		"Bounty Paper Towels", // user, hit 100
		"Alpha Cleaner",       // user, hit 5, alpha before Widget/Zebra
		"Widget 6pk 12oz",     // user, hit 5, alpha before Zebra (stopwords ignored)
	}, names)
}

func TestSelectFewShotExamples_TruncatesLongNamesAndClampsLimit(t *testing.T) {
	categories := []Category{{ID: "cat_groc", Name: "Groceries"}}
	longName := strings.Repeat("a", 150)

	var candidates []Example
	candidates = append(candidates, Example{
		ItemName: longName, CategoryID: "cat_groc", Source: SourceUser, HitCount: 100,
	})
	for i := 0; i < 65; i++ {
		candidates = append(candidates, Example{
			ItemName:   fmt.Sprintf("Item %02d", i),
			CategoryID: "cat_groc",
			Source:     SourceLearned,
			HitCount:   i,
		})
	}

	// Limit above MaxFewShotExampleLimit is clamped to 50.
	got := selectFewShotExamples([]Item{{Name: "Unrelated"}}, categories, candidates, 999)
	require.Len(t, got, MaxFewShotExampleLimit)
	assert.Len(t, []rune(got[0].ItemName), maxExampleItemRunes)

	// Non-positive limit returns nil.
	assert.Nil(t, selectFewShotExamples([]Item{{Name: "Unrelated"}}, categories, candidates, 0))
	assert.Nil(t, selectFewShotExamples([]Item{{Name: "Unrelated"}}, categories, candidates, -3))
}

func TestSelectFewShotExamples_RejectsAmbiguousCategoryNamesAndDeduplicatesBeforeTruncating(t *testing.T) {
	categories := []Category{
		{ID: "cat_shop_personal", Name: "Shopping", GroupName: "Personal"},
		{ID: "cat_shop_business", Name: "Shopping", GroupName: "Business"},
		{ID: "cat_pets", Name: "Pets"},
		{ID: "cat_home", Name: "Home & Garden"},
	}

	sharedPrefix := strings.Repeat("b", maxExampleItemRunes)
	candidates := []Example{
		// Name-only example with ambiguous "Shopping" must be rejected.
		{ItemName: "Ambiguous Item", CategoryID: "", CategoryName: "Shopping", Source: SourceUser, HitCount: 10},
		// Explicit CategoryID still resolves even when category name is duplicated across groups.
		{ItemName: "Explicit ID Item", CategoryID: "cat_shop_business", CategoryName: "Shopping", Source: SourceUser, HitCount: 5},
		// Two distinct products sharing the first 120 runes, differing only in suffix.
		{ItemName: sharedPrefix + " Dog Food", CategoryID: "cat_pets", Source: SourceUser, HitCount: 10},
		{ItemName: sharedPrefix + " Paper Towels", CategoryID: "cat_home", Source: SourceLearned, HitCount: 1},
	}

	// Query matches "Paper Towels" suffix — full-name scoring must pick Home & Garden over Pets
	// and omit the colliding shortened prefix!
	got := selectFewShotExamples([]Item{{Name: "Bounty Paper Towels"}}, categories, candidates, 10)
	require.Len(t, got, 2)
	assert.Equal(t, "cat_home", got[0].CategoryID)
	assert.Len(t, []rune(got[0].ItemName), maxExampleItemRunes)
	assert.Equal(t, "Explicit ID Item", got[1].ItemName)
	assert.Equal(t, "cat_shop_business", got[1].CategoryID)
}

func TestShortlistCategories(t *testing.T) {
	categories := []Category{
		{ID: "cat_1", Name: "Electronics", GroupName: "Tech"},
		{ID: "cat_2", Name: "Groceries", GroupName: "Food"},
		{ID: "cat_3", Name: "Pet Supplies", GroupName: "Pets"},
		{ID: "cat_4", Name: "Auto & Gas", GroupName: "Transport"},
	}

	t.Run("no truncation when maxChoices <= 0 or >= len", func(t *testing.T) {
		got, truncated := ShortlistCategories(Item{Name: "Milk"}, categories, nil, 0)
		assert.False(t, truncated)
		assert.Equal(t, categories, got)

		got, truncated = ShortlistCategories(Item{Name: "Milk"}, categories, nil, 4)
		assert.False(t, truncated)
		assert.Equal(t, categories, got)
	})

	t.Run("enforces floor of min(len, 2)", func(t *testing.T) {
		got, truncated := ShortlistCategories(Item{Name: "Dog Biscuit"}, categories, nil, 1)
		assert.True(t, truncated)
		assert.Len(t, got, 2)

		twoCats := categories[:2]
		got2, truncated2 := ShortlistCategories(Item{Name: "Milk"}, twoCats, nil, 1)
		assert.False(t, truncated2)
		assert.Len(t, got2, 2)

		oneCat := categories[:1]
		got1, truncated1 := ShortlistCategories(Item{Name: "Laptop"}, oneCat, nil, 1)
		assert.False(t, truncated1)
		assert.Len(t, got1, 1)
	})

	t.Run("ranks lexical, group, and confirmed example matches highest", func(t *testing.T) {
		examples := []Example{
			{ItemName: "Purina Pro Plan", CategoryID: "cat_3", Source: SourceUser},
		}
		got, truncated := ShortlistCategories(
			Item{Name: "Purina Dog Chew", RetailerCategory: "Pet Care"},
			categories,
			examples,
			2,
		)
		assert.True(t, truncated)
		require.Len(t, got, 2)
		assert.Equal(t, "cat_3", got[0].ID)
	})
}

func TestRetailerName(t *testing.T) {
	assert.Equal(t, "", RetailerName(nil))
	assert.Equal(t, "", RetailerName([]Item{{Name: "A"}, {Name: "B", Provider: "  "}}))
	assert.Equal(t, "Walmart", RetailerName([]Item{{Name: "A"}, {Name: "B", Provider: " Walmart "}}))
}
