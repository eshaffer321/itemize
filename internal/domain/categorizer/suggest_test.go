package categorizer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSuggestRules_GroupsContainsAndFallsBackToExact(t *testing.T) {
	confirmed := []CacheEntrySnapshot{
		// Multiple dog food items in Pets -> should suggest contains "dog food".
		{ItemName: "Kirkland Dog Food 40lb", CategoryName: "Pets", Source: SourceUser, HitCount: 4},
		{ItemName: "Blue Buffalo Dog Food", CategoryName: "Pets", Source: SourceLearned, HitCount: 3},
		// Multiple cat litter items in Pets -> should suggest contains "cat litter".
		{ItemName: "Scoop Away Cat Litter", CategoryName: "Pets", Source: SourceUser, HitCount: 2},
		{ItemName: "Tidy Cats Cat Litter", CategoryName: "Pets", Source: SourceUser, HitCount: 1},
		// Single high-hit item -> exact rule.
		{ItemName: "KS Bath Tissue", CategoryName: "Household", Source: SourceUser, HitCount: 5},
		// Single low-hit item (below minHits=2) -> ignored.
		{ItemName: "One Off Mug", CategoryName: "Household", Source: SourceUser, HitCount: 1},
		// LLM entry passed in confirmed slice -> ignored.
		{ItemName: "LLM Item", CategoryName: "Groceries", Source: SourceLLM, HitCount: 20},
	}

	got := SuggestRules(confirmed, confirmed, SuggestRulesOptions{MinHits: 2, Limit: 25})
	require.Len(t, got, 3)

	// Ordered by MatchCount DESC, TotalHits DESC.
	assert.Equal(t, SuggestedRule{
		Contains:   "dog food",
		Category:   "Pets",
		TotalHits:  7,
		MatchCount: 2,
		Sources:    []string{SourceUser, SourceLearned},
		Examples:   []string{"Kirkland Dog Food 40lb", "Blue Buffalo Dog Food"},
	}, got[0])

	assert.Equal(t, SuggestedRule{
		Contains:   "cat litter",
		Category:   "Pets",
		TotalHits:  3,
		MatchCount: 2,
		Sources:    []string{SourceUser},
		Examples:   []string{"Scoop Away Cat Litter", "Tidy Cats Cat Litter"},
	}, got[1])

	assert.Equal(t, SuggestedRule{
		Exact:      "KS Bath Tissue",
		Category:   "Household",
		TotalHits:  5,
		MatchCount: 1,
		Sources:    []string{SourceUser},
		Examples:   []string{"KS Bath Tissue"},
	}, got[2])
}

func TestSuggestRules_SkipsConflictingPhrasesAndExistingRules(t *testing.T) {
	existing, err := CompileRules([]RuleSpec{
		{Contains: "dog food", Category: "Pets"},
	})
	require.NoError(t, err)

	confirmed := []CacheEntrySnapshot{
		// Already covered by existing rule -> skipped.
		{ItemName: "Kirkland Dog Food", CategoryName: "Pets", Source: SourceUser, HitCount: 6},
		// Shares "kirkland signature" with Groceries, while allEntries has "kirkland signature" in Household (llm)!
		{ItemName: "Kirkland Signature Almond Milk", CategoryName: "Groceries", Source: SourceUser, HitCount: 4},
		{ItemName: "Kirkland Signature Olive Oil", CategoryName: "Groceries", Source: SourceLearned, HitCount: 3},
	}
	allEntries := append(append([]CacheEntrySnapshot(nil), confirmed...), CacheEntrySnapshot{
		ItemName:     "Kirkland Signature Paper Towels",
		CategoryName: "Household",
		Source:       SourceLLM,
		HitCount:     5,
	})

	got := SuggestRules(confirmed, allEntries, SuggestRulesOptions{
		MinHits:       3,
		ExistingRules: existing,
	})

	// "kirkland signature" must NOT be suggested as contains because Paper Towels is in Household.
	// Instead, both high-hit items fall back to exact rules and "Kirkland Dog Food" is skipped.
	require.Len(t, got, 2)
	assert.Empty(t, got[0].Contains)
	assert.Equal(t, "Kirkland Signature Almond Milk", got[0].Exact)
	assert.Equal(t, "Groceries", got[0].Category)
	assert.Equal(t, "Kirkland Signature Olive Oil", got[1].Exact)
	assert.Equal(t, "Groceries", got[1].Category)
}

func TestSuggestRules_RespectsLimitAndDefaults(t *testing.T) {
	confirmed := []CacheEntrySnapshot{
		{ItemName: "Item A", CategoryName: "Groceries", Source: SourceUser, HitCount: 5},
		{ItemName: "Item B", CategoryName: "Groceries", Source: SourceUser, HitCount: 4},
		{ItemName: "Item C", CategoryName: "Groceries", Source: SourceUser, HitCount: 3},
	}

	got := SuggestRules(confirmed, nil, SuggestRulesOptions{Limit: 2})
	require.Len(t, got, 2)
	assert.Equal(t, "Item A", got[0].Exact)
	assert.Equal(t, "Item B", got[1].Exact)

	// Confirmed items with empty fields or no confirmed records return nil.
	assert.Nil(t, SuggestRules(nil, nil, SuggestRulesOptions{}))
	assert.Nil(t, SuggestRules([]CacheEntrySnapshot{
		{ItemName: "  ", CategoryName: "Groceries", Source: SourceUser, HitCount: 5},
		{ItemName: "Valid", CategoryName: "  ", Source: SourceUser, HitCount: 5},
	}, nil, SuggestRulesOptions{}))
}
