package categorizer

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestCompileRules_Validation(t *testing.T) {
	tests := []struct {
		name    string
		specs   []RuleSpec
		wantErr string
	}{
		{
			name:    "missing category",
			specs:   []RuleSpec{{Contains: "dog food"}},
			wantErr: "category is required",
		},
		{
			name:    "missing matcher",
			specs:   []RuleSpec{{Category: "Pets"}},
			wantErr: "must specify one of exact, contains, or regex",
		},
		{
			name:    "multiple matchers",
			specs:   []RuleSpec{{Exact: "Milk", Contains: "milk", Category: "Groceries"}},
			wantErr: "specify only one of exact, contains, or regex",
		},
		{
			name:    "invalid regex",
			specs:   []RuleSpec{{Regex: "[unclosed", Category: "Pets"}},
			wantErr: "invalid regex",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := CompileRules(tt.specs)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestCategorizer_RulesTakePrecedenceOverCacheAndLLM(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)
	cat := newTestCategorizer(mockClient, mockCache, "gpt-4o-mini")

	rules, err := CompileRules([]RuleSpec{
		{Contains: "dog food", Category: "Pets"},
		{Exact: "KS BATH TISSUE", Provider: "costco", Category: "Home & Garden"},
		{Regex: `(?i)protein\s+powder`, Category: "Health & Wellness"},
	})
	require.NoError(t, err)
	cat.SetRules(rules)

	items := []Item{
		{Name: "Kirkland Dog Food 40lb", Price: 39.99, Provider: "Costco"}, // hits contains rule (even if cached differently!)
		{Name: "KS BATH TISSUE", Price: 19.99, Provider: "Costco"},         // hits exact + provider rule
		{Name: "KS BATH TISSUE", Price: 19.99, Provider: "Walmart"},        // provider mismatch -> misses rule -> hits cache
		{Name: "Whey Protein  Powder", Price: 49.99, Provider: "Amazon"},   // hits regex rule
		{Name: "LEGO Star Wars Set", Price: 29.99, Provider: "Target"},     // misses rules & cache -> hits LLM
	}
	categories := []Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_pets", Name: "Pets"},
		{ID: "cat_home", Name: "Home & Garden"},
		{ID: "cat_health", Name: "Health & Wellness"},
		{ID: "cat_toys", Name: "Toys"},
	}

	// Only items[2] and items[4] should consult the cache.
	mockCache.On("GetEntry", "ks bath tissue").Return(confirmedEntry("cat_groc"), true)
	mockCache.On("GetEntry", "lego star wars set").Return(CachedEntry{}, false)

	// Only items[4] should hit the LLM.
	llmResp := CategorizationResult{
		Categorizations: []ItemCategorization{
			{ItemName: "LEGO Star Wars Set", CategoryID: "cat_toys", CategoryName: "Toys", Confidence: 0.96},
		},
	}
	respJSON, err := json.Marshal(llmResp)
	require.NoError(t, err)

	mockClient.On("CreateChatCompletion", ctx, mock.MatchedBy(func(req ChatCompletionRequest) bool {
		prompt := req.Messages[1].Content
		return assert.Contains(t, prompt, "LEGO Star Wars Set") &&
			assert.NotContains(t, prompt, "Kirkland Dog Food") &&
			assert.NotContains(t, prompt, "Whey Protein")
	})).Return(&ChatCompletionResponse{
		Choices: []Choice{{Message: Message{Content: string(respJSON)}}},
	}, nil)
	mockCache.On("SetEntry", "lego star wars set", "LEGO Star Wars Set", "cat_toys", "Toys", "gpt-4o-mini", 0.96).Return()

	result, err := cat.CategorizeItems(ctx, items, categories)
	require.NoError(t, err)
	require.Len(t, result.Categorizations, 5)

	assert.Equal(t, "cat_pets", result.Categorizations[0].CategoryID)
	assert.Equal(t, "Pets", result.Categorizations[0].CategoryName)
	assert.Equal(t, 1.0, result.Categorizations[0].Confidence)
	assert.Equal(t, SourceRule, result.Categorizations[0].Source)

	assert.Equal(t, "cat_home", result.Categorizations[1].CategoryID)
	assert.Equal(t, SourceRule, result.Categorizations[1].Source)
	assert.Equal(t, "cat_groc", result.Categorizations[2].CategoryID)
	assert.Equal(t, SourceCache, result.Categorizations[2].Source)
	assert.Equal(t, "cat_health", result.Categorizations[3].CategoryID)
	assert.Equal(t, SourceRule, result.Categorizations[3].Source)
	assert.Equal(t, "cat_toys", result.Categorizations[4].CategoryID)
	assert.Equal(t, SourceLLM, result.Categorizations[4].Source)

	mockClient.AssertExpectations(t)
	mockCache.AssertExpectations(t)
}

func TestCategorizer_RuleWithUnknownMonarchCategoryFallsThrough(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)
	cat := newTestCategorizer(mockClient, mockCache, "gpt-4o-mini")

	rules, err := CompileRules([]RuleSpec{
		{Contains: "dog food", Category: "Nonexistent Category"},
	})
	require.NoError(t, err)
	cat.SetRules(rules)

	items := []Item{{Name: "Dog Food", Price: 25.00}}
	categories := []Category{{ID: "cat_pets", Name: "Pets"}}

	mockCache.On("GetEntry", "dog food").Return(confirmedEntry("cat_pets"), true)

	result, err := cat.CategorizeItems(ctx, items, categories)
	require.NoError(t, err)
	require.Len(t, result.Categorizations, 1)
	assert.Equal(t, "cat_pets", result.Categorizations[0].CategoryID)

	mockClient.AssertNotCalled(t, "CreateChatCompletion")
	mockCache.AssertExpectations(t)
}

func TestFindRuleAndNormalizeItemName(t *testing.T) {
	assert.Equal(t, "kirkland milk", NormalizeItemName("  Kirkland Milk \n"))

	rules, err := CompileRules([]RuleSpec{
		{Contains: "dog food", Provider: "costco", Category: "Pets"},
		{Exact: "usb cable", Category: "Electronics"},
	})
	require.NoError(t, err)

	cat, ok := FindRule(rules, Item{Name: "Kirkland Dog Food", Provider: "Costco"})
	assert.True(t, ok)
	assert.Equal(t, "pets", cat)

	_, ok = FindRule(rules, Item{Name: "Kirkland Dog Food", Provider: "Walmart"})
	assert.False(t, ok)

	cat, ok = FindRule(rules, Item{Name: " USB Cable "})
	assert.True(t, ok)
	assert.Equal(t, "electronics", cat)
}

func TestCategorizer_HallucinatedCategoryZeroesConfidence(t *testing.T) {
	ctx := context.Background()
	mockClient := new(MockChatClient)
	cat := newTestCategorizer(mockClient, nil, "gpt-4o-mini")

	mockClient.On("CreateChatCompletion", ctx, mock.Anything).Return(&ChatCompletionResponse{
		Choices: []Choice{{Message: Message{
			Content: `{"categorizations":[{"item_name":"Mystery Item","category_id":"fake_id","category_name":"Invented Category","confidence":0.95}]}`,
		}}},
	}, nil)

	res, err := cat.CategorizeItems(ctx, []Item{{Name: "Mystery Item", Price: 10}}, []Category{{ID: "groc", Name: "Groceries"}})
	require.NoError(t, err)
	require.Len(t, res.Categorizations, 1)
	assert.Empty(t, res.Categorizations[0].CategoryID)
	assert.Zero(t, res.Categorizations[0].Confidence, "hallucinated category must not retain 0.95 confidence")
}
