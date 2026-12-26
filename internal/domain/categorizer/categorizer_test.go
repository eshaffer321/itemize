package categorizer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func newTestCategorizer(client ChatClient, cache Cache, model string) *Categorizer {
	if client == nil {
		return NewCategorizerWithBackend(nil, cache)
	}
	return NewCategorizerWithBackend(NewChatBackendWithProvider(client, "", model), cache)
}

// MockChatClient for testing — implements categorizer.ChatClient.
type MockChatClient struct {
	mock.Mock
}

func (m *MockChatClient) CreateChatCompletion(ctx context.Context, request ChatCompletionRequest) (*ChatCompletionResponse, error) {
	args := m.Called(ctx, request)
	if response := args.Get(0); response != nil {
		return response.(*ChatCompletionResponse), args.Error(1)
	}
	return nil, args.Error(1)
}

// MockCache is a testify mock of the Cache port production caches implement.
type MockCache struct {
	mock.Mock
}

var _ Cache = (*MockCache)(nil)

func (m *MockCache) GetEntry(key string) (CachedEntry, bool) {
	args := m.Called(key)
	return args.Get(0).(CachedEntry), args.Bool(1)
}

func (m *MockCache) SetEntry(key, itemName, categoryID, categoryName, model string, confidence float64) {
	m.Called(key, itemName, categoryID, categoryName, model, confidence)
}

func (m *MockCache) ReplaceStaleEntry(key, itemName, categoryID, categoryName, model string, confidence float64) {
	m.Called(key, itemName, categoryID, categoryName, model, confidence)
}

// confirmedEntry builds a user-confirmed cache entry, the provenance a person
// assigns when they recategorize an item in Monarch.
func confirmedEntry(categoryID string) CachedEntry {
	return CachedEntry{CategoryID: categoryID, Source: SourceUser, Confidence: 1.0, HasConfidence: true}
}

func TestCategorizer_CategorizeItems_Success(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)

	categorizer := newTestCategorizer(mockClient, mockCache, "gpt-4o-mini")

	// Test data
	items := []Item{
		{Name: "Great Value Milk", Price: 3.99},
		{Name: "Bounty Paper Towels", Price: 15.99},
		{Name: "iPhone Charger", Price: 19.99},
	}

	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
		{ID: "cat_2", Name: "Household"},
		{ID: "cat_3", Name: "Electronics"},
		{ID: "cat_4", Name: "Clothing"},
	}

	// Mock cache misses
	mockCache.On("GetEntry", "great value milk").Return(CachedEntry{}, false)
	mockCache.On("GetEntry", "bounty paper towels").Return(CachedEntry{}, false)
	mockCache.On("GetEntry", "iphone charger").Return(CachedEntry{}, false)

	// Expected OpenAI response
	openAIResponse := CategorizationResult{
		Categorizations: []ItemCategorization{
			{ItemName: "Great Value Milk", CategoryID: "cat_1", CategoryName: "Groceries", Confidence: 0.95},
			{ItemName: "Bounty Paper Towels", CategoryID: "cat_2", CategoryName: "Household", Confidence: 0.90},
			{ItemName: "iPhone Charger", CategoryID: "cat_3", CategoryName: "Electronics", Confidence: 0.98},
		},
	}

	responseJSON, _ := json.Marshal(openAIResponse)

	// Mock OpenAI call
	mockClient.On("CreateChatCompletion", ctx, mock.MatchedBy(func(req ChatCompletionRequest) bool {
		// Verify the request contains the configured model and has a system message
		return req.Model == "gpt-4o-mini" &&
			req.Temperature != nil &&
			*req.Temperature == 0.1 &&
			req.ReasoningEffort == nil &&
			len(req.Messages) > 0 &&
			req.ResponseFormat != nil &&
			req.ResponseFormat.Type == "json_object"
	})).Return(&ChatCompletionResponse{
		Choices: []Choice{
			{
				Message: Message{
					Content: string(responseJSON),
				},
			},
		},
	}, nil)

	// Mock cache writes: LLM guesses are stored with their model and confidence.
	mockCache.On("SetEntry", "great value milk", "Great Value Milk", "cat_1", "Groceries", "gpt-4o-mini", 0.95).Return()
	mockCache.On("SetEntry", "bounty paper towels", "Bounty Paper Towels", "cat_2", "Household", "gpt-4o-mini", 0.90).Return()
	mockCache.On("SetEntry", "iphone charger", "iPhone Charger", "cat_3", "Electronics", "gpt-4o-mini", 0.98).Return()

	// Execute
	result, err := categorizer.CategorizeItems(ctx, items, categories)

	// Verify
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Len(t, result.Categorizations, 3)

	assert.Equal(t, "Great Value Milk", result.Categorizations[0].ItemName)
	assert.Equal(t, "cat_1", result.Categorizations[0].CategoryID)
	assert.Equal(t, "Groceries", result.Categorizations[0].CategoryName)

	mockClient.AssertExpectations(t)
	mockCache.AssertExpectations(t)
}

func TestCategorizer_CategorizeItems_WithCache(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)

	categorizer := newTestCategorizer(mockClient, mockCache, "")

	// Test data
	items := []Item{
		{Name: "Great Value Milk", Price: 3.99},
		{Name: "Bounty Paper Towels", Price: 15.99},
	}

	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
		{ID: "cat_2", Name: "Household"},
	}

	// Mock confirmed cache hits
	mockCache.On("GetEntry", "great value milk").Return(confirmedEntry("cat_1"), true)
	mockCache.On("GetEntry", "bounty paper towels").Return(confirmedEntry("cat_2"), true)

	// Execute - should not call OpenAI
	result, err := categorizer.CategorizeItems(ctx, items, categories)

	// Verify
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Len(t, result.Categorizations, 2)

	assert.Equal(t, "Great Value Milk", result.Categorizations[0].ItemName)
	assert.Equal(t, "cat_1", result.Categorizations[0].CategoryID)
	assert.Equal(t, "Groceries", result.Categorizations[0].CategoryName)
	assert.Equal(t, float64(1.0), result.Categorizations[0].Confidence) // Confirmed cache hits have 100% confidence
	assert.Equal(t, SourceCache, result.Categorizations[0].Source)
	assert.Equal(t, SourceUser, result.Categorizations[0].CacheSource)

	// Verify OpenAI was NOT called
	mockClient.AssertNotCalled(t, "CreateChatCompletion")
	mockCache.AssertExpectations(t)
}

func TestCategorizer_CategorizeItems_PartialCache(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)

	categorizer := newTestCategorizer(mockClient, mockCache, "gpt-5.4-nano")

	// Test data
	items := []Item{
		{Name: "Great Value Milk", Price: 3.99}, // Cached
		{Name: "iPhone Charger", Price: 19.99},  // Not cached
	}

	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
		{ID: "cat_3", Name: "Electronics"},
	}

	// Mock cache - one confirmed hit, one miss
	mockCache.On("GetEntry", "great value milk").Return(confirmedEntry("cat_1"), true)
	mockCache.On("GetEntry", "iphone charger").Return(CachedEntry{}, false)

	// Expected OpenAI response for uncached item only
	openAIResponse := CategorizationResult{
		Categorizations: []ItemCategorization{
			{ItemName: "iPhone Charger", CategoryID: "cat_3", CategoryName: "Electronics", Confidence: 0.98},
		},
	}

	responseJSON, _ := json.Marshal(openAIResponse)

	// Mock OpenAI call for uncached item
	mockClient.On("CreateChatCompletion", ctx, mock.MatchedBy(func(req ChatCompletionRequest) bool {
		// Domain ChatBackend stays vendor-agnostic; OpenAI adapter translates GPT-5+ parameters on the wire.
		return req.Model == "gpt-5.4-nano" &&
			req.Temperature != nil &&
			*req.Temperature == 0.1 &&
			req.ReasoningEffort == nil
	})).Return(&ChatCompletionResponse{
		Choices: []Choice{
			{
				Message: Message{
					Content: string(responseJSON),
				},
			},
		},
	}, nil)

	// Mock cache write for new item
	mockCache.On("SetEntry", "iphone charger", "iPhone Charger", "cat_3", "Electronics", "gpt-5.4-nano", 0.98).Return()

	// Execute
	result, err := categorizer.CategorizeItems(ctx, items, categories)

	// Verify
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Len(t, result.Categorizations, 2)

	// Check cached item
	assert.Equal(t, "Great Value Milk", result.Categorizations[0].ItemName)
	assert.Equal(t, float64(1.0), result.Categorizations[0].Confidence)

	// Check newly categorized item
	assert.Equal(t, "iPhone Charger", result.Categorizations[1].ItemName)
	assert.Equal(t, float64(0.98), result.Categorizations[1].Confidence)

	mockClient.AssertExpectations(t)
	mockCache.AssertExpectations(t)
}

func TestCategorizer_CategorizeItems_EmptyItems(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)

	categorizer := newTestCategorizer(mockClient, mockCache, "")

	// Test with empty items
	result, err := categorizer.CategorizeItems(ctx, []Item{}, []Category{{ID: "cat_1", Name: "Groceries"}})

	// Should return empty result without error
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Len(t, result.Categorizations, 0)

	// Verify OpenAI was NOT called
	mockClient.AssertNotCalled(t, "CreateChatCompletion")
}

func TestCategorizer_CategorizeItems_OpenAIError(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)

	categorizer := newTestCategorizer(mockClient, mockCache, "")

	items := []Item{
		{Name: "Test Item", Price: 10.00},
	}

	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
	}

	// Mock cache miss
	mockCache.On("GetEntry", "test item").Return(CachedEntry{}, false)

	// Mock OpenAI error
	mockClient.On("CreateChatCompletion", ctx, mock.Anything).Return(nil, assert.AnError)

	// Execute
	result, err := categorizer.CategorizeItems(ctx, items, categories)

	// Verify error handling
	assert.Error(t, err)
	assert.Nil(t, result)

	mockClient.AssertExpectations(t)
	mockCache.AssertExpectations(t)
}

func TestCategorizer_BuildPrompt(t *testing.T) {
	backend := NewChatBackendWithProvider(new(MockChatClient), "", DefaultModel)

	items := []Item{
		{Name: "Milk", Price: 3.99, Provider: "Costco"},
		{Name: "Bread", Price: 2.50},
	}

	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
		{ID: "cat_2", Name: "Electronics"},
	}

	prompt := backend.buildPrompt(items, ClassifyRequest{Items: items, Categories: categories})

	// Verify prompt contains key information
	assert.Contains(t, prompt, "Retailer: Costco")
	assert.Contains(t, prompt, "Milk")
	assert.Contains(t, prompt, "$3.99")
	assert.Contains(t, prompt, "Bread")
	assert.Contains(t, prompt, "$2.50")
	assert.Contains(t, prompt, "Groceries")
	assert.Contains(t, prompt, "Electronics")
	assert.Contains(t, prompt, "cat_1")
	assert.Contains(t, prompt, "cat_2")
	assert.NotContains(t, prompt, `"needs_review"`)

	explicitPrompt := backend.buildPrompt(items, ClassifyRequest{
		Items:               items,
		Categories:          categories,
		AllowExplicitReview: true,
	})
	assert.Contains(t, explicitPrompt, `"needs_review"`)
}

func TestChatBackend_BuildPrompt_IsNonPrescriptive(t *testing.T) {
	backend := NewChatBackendWithProvider(nil, "", "gpt-6-luna")

	items := []Item{
		{Name: "Paper Towels", Price: 12.99},
		{Name: "Organic Milk", Price: 5.49},
	}
	categories := []Category{
		{ID: "cat_food", Name: "Food"},
		{ID: "cat_shop", Name: "Shopping"},
		{ID: "cat_cloth", Name: "Clothing"},
	}

	prompt := backend.buildPrompt(items, ClassifyRequest{Items: items, Categories: categories})

	assert.Contains(t, prompt, "Evaluate each item individually")
	assert.NotContains(t, prompt, "Home & Garden")
	assert.NotContains(t, prompt, "Personal Care")
	assert.NotContains(t, prompt, "Health & Wellness")
	assert.NotContains(t, prompt, "Do NOT put non-food items in Groceries")
	assert.NotContains(t, prompt, "should be used ONLY for food items")
}

func TestCategorizer_NormalizeItemName(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"Great Value Milk", "great value milk"},
		{"  BREAD  ", "bread"},
		{"iPhone-Charger", "iphone-charger"},
		{"Paper Towels (6 pack)", "paper towels (6 pack)"},
	}

	categorizer := &Categorizer{}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := categorizer.normalizeItemName(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestNewCategorizer_DefaultsModelWhenEmpty(t *testing.T) {
	categorizer := newTestCategorizer(new(MockChatClient), new(MockCache), "")

	assert.Equal(t, DefaultModel, categorizer.Model)
}

func TestCategorizer_CategorizeItems_PreservesInputOrderOnPartialCache(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)
	cat := newTestCategorizer(mockClient, mockCache, "gpt-4o-mini")

	items := []Item{
		{Name: "iPhone Charger", Price: 19.99},     // index 0: cache miss
		{Name: "Great Value Milk", Price: 3.99},    // index 1: cache hit
		{Name: "Bounty Paper Towels", Price: 15.9}, // index 2: cache miss
	}
	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
		{ID: "cat_2", Name: "Household"},
		{ID: "cat_3", Name: "Electronics"},
	}

	mockCache.On("GetEntry", "iphone charger").Return(CachedEntry{}, false)
	mockCache.On("GetEntry", "great value milk").Return(confirmedEntry("cat_1"), true)
	mockCache.On("GetEntry", "bounty paper towels").Return(CachedEntry{}, false)

	llmResp := CategorizationResult{
		Categorizations: []ItemCategorization{
			{ItemName: "iPhone Charger", CategoryID: "cat_3", CategoryName: "Electronics", Confidence: 0.98},
			{ItemName: "Bounty Paper Towels", CategoryID: "cat_2", CategoryName: "Household", Confidence: 0.92},
		},
	}
	respJSON, err := json.Marshal(llmResp)
	require.NoError(t, err)

	mockClient.On("CreateChatCompletion", ctx, mock.Anything).Return(&ChatCompletionResponse{
		Choices: []Choice{{Message: Message{Content: string(respJSON)}}},
	}, nil)

	mockCache.On("SetEntry", "iphone charger", "iPhone Charger", "cat_3", "Electronics", "gpt-4o-mini", 0.98).Return()
	mockCache.On("SetEntry", "bounty paper towels", "Bounty Paper Towels", "cat_2", "Household", "gpt-4o-mini", 0.92).Return()

	result, err := cat.CategorizeItems(ctx, items, categories)
	require.NoError(t, err)
	require.Len(t, result.Categorizations, 3)

	assert.Equal(t, "iPhone Charger", result.Categorizations[0].ItemName)
	assert.Equal(t, "cat_3", result.Categorizations[0].CategoryID)
	assert.Equal(t, "Great Value Milk", result.Categorizations[1].ItemName)
	assert.Equal(t, "cat_1", result.Categorizations[1].CategoryID)
	assert.Equal(t, "Bounty Paper Towels", result.Categorizations[2].ItemName)
	assert.Equal(t, "cat_2", result.Categorizations[2].CategoryID)

	mockClient.AssertExpectations(t)
	mockCache.AssertExpectations(t)
}

func TestCategorizer_CategorizeItems_IgnoresStaleCachedCategoryID(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)
	cat := newTestCategorizer(mockClient, mockCache, "gpt-4o-mini")

	items := []Item{
		{Name: "Great Value Milk", Price: 3.99},
	}
	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
	}

	// Cache returns a confirmed entry whose ID no longer exists in Monarch categories.
	mockCache.On("GetEntry", "great value milk").Return(confirmedEntry("deleted_cat_999"), true)

	llmResp := CategorizationResult{
		Categorizations: []ItemCategorization{
			{ItemName: "Great Value Milk", CategoryID: "cat_1", CategoryName: "Groceries", Confidence: 0.95},
		},
	}
	respJSON, err := json.Marshal(llmResp)
	require.NoError(t, err)

	mockClient.On("CreateChatCompletion", ctx, mock.Anything).Return(&ChatCompletionResponse{
		Choices: []Choice{{Message: Message{Content: string(respJSON)}}},
	}, nil)
	// The stale entry is replaced (even though it was confirmed), never written through SetEntry.
	mockCache.On("ReplaceStaleEntry", "great value milk", "Great Value Milk", "cat_1", "Groceries", "gpt-4o-mini", 0.95).Return()

	result, err := cat.CategorizeItems(ctx, items, categories)
	require.NoError(t, err)
	require.Len(t, result.Categorizations, 1)
	assert.Equal(t, "cat_1", result.Categorizations[0].CategoryID)
	assert.Equal(t, "Groceries", result.Categorizations[0].CategoryName)
	assert.Equal(t, SourceLLM, result.Categorizations[0].Source)

	mockClient.AssertExpectations(t)
	mockCache.AssertExpectations(t)
	mockCache.AssertNotCalled(t, "SetEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestCategorizer_CategorizeItems_CachesUnderOriginalInputItemName(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)
	cat := newTestCategorizer(mockClient, mockCache, "gpt-4o-mini")

	items := []Item{
		{Name: "Great Value Milk (1 Gal)", Price: 3.99},
	}
	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
	}

	mockCache.On("GetEntry", "great value milk (1 gal)").Return(CachedEntry{}, false)

	// LLM shortens the item name in its JSON response.
	llmResp := CategorizationResult{
		Categorizations: []ItemCategorization{
			{ItemName: "Great Value Milk", CategoryID: "cat_1", CategoryName: "Groceries", Confidence: 0.95},
		},
	}
	respJSON, err := json.Marshal(llmResp)
	require.NoError(t, err)

	mockClient.On("CreateChatCompletion", ctx, mock.Anything).Return(&ChatCompletionResponse{
		Choices: []Choice{{Message: Message{Content: string(respJSON)}}},
	}, nil)
	mockCache.On("SetEntry", "great value milk (1 gal)", "Great Value Milk (1 Gal)", "cat_1", "Groceries", "gpt-4o-mini", 0.95).Return()

	result, err := cat.CategorizeItems(ctx, items, categories)
	require.NoError(t, err)
	require.Len(t, result.Categorizations, 1)
	assert.Equal(t, "Great Value Milk (1 Gal)", result.Categorizations[0].ItemName)
	assert.Equal(t, "cat_1", result.Categorizations[0].CategoryID)

	mockClient.AssertExpectations(t)
	mockCache.AssertExpectations(t)
}

func TestCategorizer_BuildPrompt_IncludesRetailerCategoryGroupAndHints(t *testing.T) {
	var prompt string
	client := &stubChunkClient{fn: func(_ context.Context, req ChatCompletionRequest) (*ChatCompletionResponse, error) {
		prompt = req.Messages[1].Content
		raw, err := json.Marshal(CategorizationResult{
			Categorizations: []ItemCategorization{
				{ItemName: "Organic Milk", CategoryID: "cat_1", CategoryName: "Groceries", Confidence: 0.95},
				{ItemName: "Mystery Item", CategoryID: "cat_2", CategoryName: "Pets", Confidence: 0.90},
			},
		})
		require.NoError(t, err)
		return &ChatCompletionResponse{Choices: []Choice{{Message: Message{Content: string(raw)}}}}, nil
	}}
	cat := newTestCategorizer(client, nil, "gpt-4o-mini")
	cat.SetPromptHints([]string{
		"Put protein powder in Health & Wellness.",
		"   ", // blank hint should be ignored
		"Put dog food in Pets.",
	})

	items := []Item{
		{Name: "Organic Milk", Price: 5.49, RetailerCategory: "Dairy"},
		{Name: "Mystery Item", Price: 9.99},
	}
	categories := []Category{
		{ID: "cat_1", Name: "Groceries", GroupName: "Food & Dining"},
		{ID: "cat_2", Name: "Pets"},
	}

	_, err := cat.CategorizeItems(context.Background(), items, categories)
	require.NoError(t, err)

	assert.Contains(t, prompt, "1. Organic Milk [Dairy] - $5.49")
	assert.Contains(t, prompt, "2. Mystery Item - $9.99")
	assert.Contains(t, prompt, "- Groceries (Food & Dining) (ID: cat_1)")
	assert.Contains(t, prompt, "- Pets (ID: cat_2)")
	assert.Contains(t, prompt, "User-Specific Instructions")
	assert.Contains(t, prompt, "- Put protein powder in Health & Wellness.")
	assert.Contains(t, prompt, "- Put dog food in Pets.")
}

func TestCategorizer_CategorizeItems_HandlesShortAndInvalidLLMResponses(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)
	cat := newTestCategorizer(mockClient, mockCache, "gpt-4o-mini")

	items := []Item{
		{Name: "Milk", Price: 3.99},
		{Name: "Unknown Gadget", Price: 12.00},
		{Name: "Omitted Item", Price: 5.00},
	}
	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
	}

	mockCache.On("GetEntry", "milk").Return(CachedEntry{}, false)
	mockCache.On("GetEntry", "unknown gadget").Return(CachedEntry{}, false)
	mockCache.On("GetEntry", "omitted item").Return(CachedEntry{}, false)

	// Entry 0 has wrong ID but valid name (recovers via name);
	// Entry 1 has invalid ID and unknown name (zeros ID, skipped from cache);
	// Entry 2 is omitted by the LLM (slot kept aligned with empty CategoryID).
	llmResp := CategorizationResult{
		Categorizations: []ItemCategorization{
			{ItemName: "Milk", CategoryID: "bad_id", CategoryName: "Groceries", Confidence: 0.9},
			{ItemName: "Unknown Gadget", CategoryID: "bad_id_2", CategoryName: "Bogus", Confidence: 0.5},
		},
	}
	respJSON, err := json.Marshal(llmResp)
	require.NoError(t, err)

	mockClient.On("CreateChatCompletion", ctx, mock.Anything).Return(&ChatCompletionResponse{
		Choices: []Choice{{Message: Message{Content: string(respJSON)}}},
	}, nil)
	mockCache.On("SetEntry", "milk", "Milk", "cat_1", "Groceries", "gpt-4o-mini", 0.9).Return()

	result, err := cat.CategorizeItems(ctx, items, categories)
	require.NoError(t, err)
	require.Len(t, result.Categorizations, 3)

	assert.Equal(t, "cat_1", result.Categorizations[0].CategoryID)
	assert.Equal(t, "Groceries", result.Categorizations[0].CategoryName)

	assert.Equal(t, "Unknown Gadget", result.Categorizations[1].ItemName)
	assert.Equal(t, "", result.Categorizations[1].CategoryID)

	assert.Equal(t, "Omitted Item", result.Categorizations[2].ItemName)
	assert.Equal(t, "", result.Categorizations[2].CategoryID)

	mockClient.AssertExpectations(t)
	mockCache.AssertExpectations(t)
}

func TestHasLowConfidenceLLM(t *testing.T) {
	assert.False(t, HasLowConfidenceLLM(nil, 0))
	assert.False(t, HasLowConfidenceLLM([]ItemCategorization{
		{ItemName: "Milk", CategoryID: "cat_1", Confidence: 0.90, Source: SourceLLM},
		{ItemName: "Dog Food", CategoryID: "cat_2", Confidence: 0.10, Source: SourceRule},
		{ItemName: "Bread", CategoryID: "cat_1", Confidence: 0.0, Source: SourceCache},
	}, 0))
	assert.True(t, HasLowConfidenceLLM([]ItemCategorization{
		{ItemName: "Mystery Item", CategoryID: "cat_1", Confidence: 0.74, Source: SourceLLM},
	}, 0))
	assert.True(t, HasLowConfidenceLLM([]ItemCategorization{
		{ItemName: "Unmapped Item", CategoryID: "", Confidence: 0.95, Source: SourceLLM},
	}, LowConfidenceThreshold))
	assert.False(t, HasLowConfidenceLLM([]ItemCategorization{
		{ItemName: "Borderline", CategoryID: "cat_1", Confidence: 0.75, Source: SourceLLM},
	}, LowConfidenceThreshold))
}

// recordingStaleCache serves fixed entries and records every write as
// "key=categoryID" so tests can tell ordinary writes from stale replacements.
type recordingStaleCache struct {
	entries    map[string]CachedEntry
	setCalls   []string
	staleCalls []string
}

var _ Cache = (*recordingStaleCache)(nil)

func (r *recordingStaleCache) GetEntry(key string) (CachedEntry, bool) {
	entry, ok := r.entries[key]
	return entry, ok
}

func (r *recordingStaleCache) SetEntry(key, _, categoryID, _, _ string, _ float64) {
	r.setCalls = append(r.setCalls, key+"="+categoryID)
}

func (r *recordingStaleCache) ReplaceStaleEntry(key, _, categoryID, _, _ string, _ float64) {
	r.staleCalls = append(r.staleCalls, key+"="+categoryID)
}

type stubChunkClient struct {
	fn func(ctx context.Context, req ChatCompletionRequest) (*ChatCompletionResponse, error)
}

func (s *stubChunkClient) CreateChatCompletion(ctx context.Context, req ChatCompletionRequest) (*ChatCompletionResponse, error) {
	return s.fn(ctx, req)
}

func TestCategorizer_CategorizeItems_ChunksLargeBatchesWithDefaultMaxBatchSize(t *testing.T) {
	assert.Equal(t, 25, DefaultMaxBatchSize)

	categories := []Category{
		{ID: "cat_0", Name: "Groceries"},
		{ID: "cat_1", Name: "Household"},
		{ID: "cat_2", Name: "Electronics"},
	}

	items := make([]Item, 60)
	for i := range items {
		items[i] = Item{Name: fmt.Sprintf("Item %02d", i), Price: float64(i) + 0.99}
	}

	cache := &recordingStaleCache{}
	var chunkSizes []int
	offset := 0
	client := &stubChunkClient{fn: func(_ context.Context, req ChatCompletionRequest) (*ChatCompletionResponse, error) {
		prompt := req.Messages[1].Content
		// Count numbered lines matching items in this chunk by scanning items[offset:].
		var chunkCats []ItemCategorization
		for offset < len(items) {
			marker := fmt.Sprintf(". %s - $", items[offset].Name)
			if !strings.Contains(prompt, marker) {
				break
			}
			cat := categories[offset%len(categories)]
			chunkCats = append(chunkCats, ItemCategorization{
				ItemName:     items[offset].Name,
				CategoryID:   cat.ID,
				CategoryName: cat.Name,
				Confidence:   0.95,
			})
			offset++
		}
		chunkSizes = append(chunkSizes, len(chunkCats))
		raw, err := json.Marshal(CategorizationResult{Categorizations: chunkCats})
		require.NoError(t, err)
		return &ChatCompletionResponse{
			Choices: []Choice{{Message: Message{Content: string(raw)}}},
		}, nil
	}}

	cat := newTestCategorizer(client, cache, "gpt-4o-mini")
	res, err := cat.CategorizeItems(context.Background(), items, categories)
	require.NoError(t, err)
	require.Len(t, res.Categorizations, 60)
	assert.Equal(t, []int{25, 25, 10}, chunkSizes)
	assert.Len(t, cache.setCalls, 60)

	for i := range items {
		expectedCat := categories[i%len(categories)]
		assert.Equal(t, items[i].Name, res.Categorizations[i].ItemName)
		assert.Equal(t, expectedCat.ID, res.Categorizations[i].CategoryID)
		assert.Equal(t, expectedCat.Name, res.Categorizations[i].CategoryName)
		assert.Equal(t, SourceLLM, res.Categorizations[i].Source)
	}
}

func TestCategorizer_CategorizeItems_ChunksMixedWithRulesCacheAndStaleCache(t *testing.T) {
	categories := []Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_pets", Name: "Pets"},
		{ID: "cat_elec", Name: "Electronics"},
	}

	items := make([]Item, 0, DefaultMaxBatchSize+5)
	items = append(items,
		Item{Name: "Dog Food", Price: 20},     // 0: rule -> Pets
		Item{Name: "Cached Milk", Price: 4},   // 1: cache -> Groceries
		Item{Name: "Uncached One", Price: 10}, // 2: LLM chunk 1 [0]
		Item{Name: "Stale Item", Price: 12},   // 3: stale cache -> LLM chunk 1 [1] (healed)
	)
	for i := 2; i < DefaultMaxBatchSize; i++ {
		items = append(items, Item{Name: fmt.Sprintf("Filler %02d", i), Price: 1}) // chunk 1 [2..24]
	}
	cachedBreadIdx := len(items)
	uncachedTwoIdx := cachedBreadIdx + 1
	uncachedThreeIdx := cachedBreadIdx + 2
	items = append(items,
		Item{Name: "Cached Bread", Price: 3},    // cache -> Groceries
		Item{Name: "Uncached Two", Price: 15},   // LLM chunk 2 [0]
		Item{Name: "Uncached Three", Price: 18}, // LLM chunk 2 [1]
	)

	rules, err := CompileRules([]RuleSpec{{Exact: "dog food", Category: "Pets"}})
	require.NoError(t, err)

	cache := &recordingStaleCache{
		entries: map[string]CachedEntry{
			"cached milk":  confirmedEntry("cat_groc"),
			"cached bread": confirmedEntry("cat_groc"),
			"stale item":   confirmedEntry("deleted_cat"),
		},
	}

	var calls int
	client := &stubChunkClient{fn: func(_ context.Context, req ChatCompletionRequest) (*ChatCompletionResponse, error) {
		calls++
		prompt := req.Messages[1].Content
		var resp CategorizationResult
		if calls == 1 {
			assert.Contains(t, prompt, "1. Uncached One")
			assert.Contains(t, prompt, "2. Stale Item")
			assert.NotContains(t, prompt, "Uncached Two")
			resp.Categorizations = make([]ItemCategorization, DefaultMaxBatchSize)
			resp.Categorizations[0] = ItemCategorization{ItemName: "Uncached One", CategoryID: "cat_elec", CategoryName: "Electronics", Confidence: 0.9}
			resp.Categorizations[1] = ItemCategorization{ItemName: "Stale Item", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 0.88}
			for i := 2; i < DefaultMaxBatchSize; i++ {
				resp.Categorizations[i] = ItemCategorization{ItemName: fmt.Sprintf("Filler %02d", i), CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 0.9}
			}
		} else {
			assert.Contains(t, prompt, "1. Uncached Two")
			assert.Contains(t, prompt, "2. Uncached Three")
			resp.Categorizations = []ItemCategorization{
				{ItemName: "Uncached Two", CategoryID: "cat_pets", CategoryName: "Pets", Confidence: 0.91},
				{ItemName: "Uncached Three", CategoryID: "cat_elec", CategoryName: "Electronics", Confidence: 0.92},
			}
		}
		raw, err := json.Marshal(resp)
		require.NoError(t, err)
		return &ChatCompletionResponse{Choices: []Choice{{Message: Message{Content: string(raw)}}}}, nil
	}}

	cat := newTestCategorizer(client, cache, "gpt-4o-mini")
	cat.SetRules(rules)

	res, err := cat.CategorizeItems(context.Background(), items, categories)
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	require.Len(t, res.Categorizations, len(items))

	assert.Equal(t, SourceRule, res.Categorizations[0].Source)
	assert.Equal(t, "cat_pets", res.Categorizations[0].CategoryID)

	assert.Equal(t, SourceCache, res.Categorizations[1].Source)
	assert.Equal(t, "cat_groc", res.Categorizations[1].CategoryID)

	assert.Equal(t, SourceLLM, res.Categorizations[2].Source)
	assert.Equal(t, "cat_elec", res.Categorizations[2].CategoryID)

	assert.Equal(t, SourceLLM, res.Categorizations[3].Source)
	assert.Equal(t, "cat_groc", res.Categorizations[3].CategoryID)

	assert.Equal(t, SourceCache, res.Categorizations[cachedBreadIdx].Source)
	assert.Equal(t, "cat_groc", res.Categorizations[cachedBreadIdx].CategoryID)

	assert.Equal(t, SourceLLM, res.Categorizations[uncachedTwoIdx].Source)
	assert.Equal(t, "cat_pets", res.Categorizations[uncachedTwoIdx].CategoryID)

	assert.Equal(t, SourceLLM, res.Categorizations[uncachedThreeIdx].Source)
	assert.Equal(t, "cat_elec", res.Categorizations[uncachedThreeIdx].CategoryID)

	assert.Equal(t, []string{"stale item=cat_groc"}, cache.staleCalls)
	assert.Len(t, cache.setCalls, DefaultMaxBatchSize+1)
}

func TestCategorizer_CategorizeItems_ChunkLengthMismatchDoesNotShiftNextChunk(t *testing.T) {
	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
		{ID: "cat_2", Name: "Electronics"},
	}
	items := make([]Item, DefaultMaxBatchSize+2)
	for i := range items {
		items[i] = Item{Name: fmt.Sprintf("Item %02d", i), Price: float64(i + 1)}
	}

	var calls int
	client := &stubChunkClient{fn: func(_ context.Context, _ ChatCompletionRequest) (*ChatCompletionResponse, error) {
		calls++
		var resp CategorizationResult
		if calls == 1 {
			// Chunk 1 returns 1 fewer entry than requested.
			resp.Categorizations = make([]ItemCategorization, DefaultMaxBatchSize-1)
			for i := range resp.Categorizations {
				resp.Categorizations[i] = ItemCategorization{
					ItemName:     items[i].Name,
					CategoryID:   "cat_1",
					CategoryName: "Groceries",
					Confidence:   0.9,
				}
			}
		} else {
			// Chunk 2 returns 3 entries (1 extra hallucination) for 2 items.
			resp.Categorizations = []ItemCategorization{
				{ItemName: items[DefaultMaxBatchSize].Name, CategoryID: "cat_2", CategoryName: "Electronics", Confidence: 0.95},
				{ItemName: items[DefaultMaxBatchSize+1].Name, CategoryID: "cat_1", CategoryName: "Groceries", Confidence: 0.85},
				{ItemName: "Hallucinated", CategoryID: "cat_1", CategoryName: "Groceries", Confidence: 0.99},
			}
		}
		raw, err := json.Marshal(resp)
		require.NoError(t, err)
		return &ChatCompletionResponse{Choices: []Choice{{Message: Message{Content: string(raw)}}}}, nil
	}}

	cat := newTestCategorizer(client, &recordingStaleCache{}, "gpt-4o-mini")

	res, err := cat.CategorizeItems(context.Background(), items, categories)
	require.NoError(t, err)
	require.Len(t, res.Categorizations, DefaultMaxBatchSize+2)

	assert.Equal(t, "cat_1", res.Categorizations[0].CategoryID)
	assert.Equal(t, "", res.Categorizations[DefaultMaxBatchSize-1].CategoryID)
	assert.Equal(t, items[DefaultMaxBatchSize-1].Name, res.Categorizations[DefaultMaxBatchSize-1].ItemName)
	assert.Equal(t, "cat_2", res.Categorizations[DefaultMaxBatchSize].CategoryID)
	assert.Equal(t, items[DefaultMaxBatchSize].Name, res.Categorizations[DefaultMaxBatchSize].ItemName)
	assert.Equal(t, "cat_1", res.Categorizations[DefaultMaxBatchSize+1].CategoryID)
	assert.Equal(t, items[DefaultMaxBatchSize+1].Name, res.Categorizations[DefaultMaxBatchSize+1].ItemName)
}

func TestCategorizer_CategorizeItems_ChunkFailureAndCancellationSkipCacheWrites(t *testing.T) {
	categories := []Category{{ID: "cat_1", Name: "Groceries"}}
	items := make([]Item, DefaultMaxBatchSize+1)
	for i := range items {
		items[i] = Item{Name: fmt.Sprintf("Item %02d", i), Price: float64(i + 1)}
	}
	firstChunkResp := make([]ItemCategorization, DefaultMaxBatchSize)
	for i := range firstChunkResp {
		firstChunkResp[i] = ItemCategorization{
			ItemName:     items[i].Name,
			CategoryID:   "cat_1",
			CategoryName: "Groceries",
			Confidence:   0.9,
		}
	}

	t.Run("error on second chunk leaves cache empty", func(t *testing.T) {
		cache := &recordingStaleCache{}
		var calls int
		client := &stubChunkClient{fn: func(_ context.Context, _ ChatCompletionRequest) (*ChatCompletionResponse, error) {
			calls++
			if calls == 1 {
				raw, err := json.Marshal(CategorizationResult{Categorizations: firstChunkResp})
				require.NoError(t, err)
				return &ChatCompletionResponse{Choices: []Choice{{Message: Message{Content: string(raw)}}}}, nil
			}
			return nil, errors.New("boom on chunk 2")
		}}

		cat := newTestCategorizer(client, cache, "gpt-4o-mini")

		res, err := cat.CategorizeItems(context.Background(), items, categories)
		require.Error(t, err)
		assert.Nil(t, res)
		assert.Equal(t, 2, calls)
		assert.Empty(t, cache.setCalls)
		assert.Empty(t, cache.staleCalls)
	})

	t.Run("context canceled between chunks stops before chunk 2", func(t *testing.T) {
		cache := &recordingStaleCache{}
		ctx, cancel := context.WithCancel(context.Background())
		var calls int
		client := &stubChunkClient{fn: func(_ context.Context, _ ChatCompletionRequest) (*ChatCompletionResponse, error) {
			calls++
			cancel()
			raw, err := json.Marshal(CategorizationResult{Categorizations: firstChunkResp})
			require.NoError(t, err)
			return &ChatCompletionResponse{Choices: []Choice{{Message: Message{Content: string(raw)}}}}, nil
		}}

		cat := newTestCategorizer(client, cache, "gpt-4o-mini")

		res, err := cat.CategorizeItems(ctx, items, categories)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, res)
		assert.Equal(t, 1, calls)
		assert.Empty(t, cache.setCalls)
	})
}

func TestCategorizer_CategorizeItems_NilOrEmptyResponseReturnsError(t *testing.T) {
	categories := []Category{{ID: "cat_1", Name: "Groceries"}}
	items := []Item{{Name: "Item 1", Price: 1}}

	for _, tc := range []struct {
		name string
		resp *ChatCompletionResponse
	}{
		{name: "nil response", resp: nil},
		{name: "empty choices", resp: &ChatCompletionResponse{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &stubChunkClient{fn: func(_ context.Context, _ ChatCompletionRequest) (*ChatCompletionResponse, error) {
				return tc.resp, nil
			}}
			cat := newTestCategorizer(client, nil, "gpt-4o-mini")
			res, err := cat.CategorizeItems(context.Background(), items, categories)
			require.Error(t, err)
			assert.Nil(t, res)
			assert.Contains(t, err.Error(), "no response from LLM")
		})
	}
}

type stubExampleCache struct {
	MockCache
	examples []Example
}

func (s *stubExampleCache) ListExamples() []Example {
	return s.examples
}

func TestCategorizer_FewShotPromptInjection(t *testing.T) {
	categories := []Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_pets", Name: "Pets"},
	}

	respJSON, err := json.Marshal(CategorizationResult{
		Categorizations: []ItemCategorization{
			{ItemName: "Organic Oat Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 0.94},
		},
	})
	require.NoError(t, err)

	t.Run("uses cache ExampleProvider and includes prompt hints alongside examples", func(t *testing.T) {
		var capturedPrompt string
		client := &stubChunkClient{fn: func(_ context.Context, req ChatCompletionRequest) (*ChatCompletionResponse, error) {
			capturedPrompt = req.Messages[1].Content
			return &ChatCompletionResponse{Choices: []Choice{{Message: Message{Content: string(respJSON)}}}}, nil
		}}

		cache := &stubExampleCache{
			examples: []Example{
				{ItemName: "Organic Almond Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Source: SourceUser, HitCount: 3},
				{ItemName: "Stale Deleted Item", CategoryID: "cat_deleted", CategoryName: "Deleted", Source: SourceUser, HitCount: 5},
				{ItemName: "LLM Ignored", CategoryID: "cat_pets", CategoryName: "Pets", Source: SourceLLM, HitCount: 10},
			},
		}
		cache.On("GetEntry", "organic oat milk").Return(CachedEntry{}, false)
		cache.On("SetEntry", "organic oat milk", "Organic Oat Milk", "cat_groc", "Groceries", "gpt-4o-mini", 0.94).Return()

		cat := newTestCategorizer(client, cache, "gpt-4o-mini")
		cat.SetPromptHints([]string{"Always put plant milk in Groceries."})

		_, err := cat.CategorizeItems(context.Background(), []Item{{Name: "Organic Oat Milk", Price: 4.99}}, categories)
		require.NoError(t, err)

		assert.Contains(t, capturedPrompt, "Confirmed User Categorization Examples (follow these conventions for similar items):")
		assert.Contains(t, capturedPrompt, `"Organic Almond Milk" -> Groceries (ID: cat_groc)`)
		assert.NotContains(t, capturedPrompt, "Stale Deleted Item")
		assert.NotContains(t, capturedPrompt, "LLM Ignored")
		assert.Contains(t, capturedPrompt, "User-Specific Instructions (follow these closely):")
		assert.Contains(t, capturedPrompt, "Always put plant milk in Groceries.")
	})

	t.Run("SetMaxFewShotExamples(0) disables cache example injection", func(t *testing.T) {
		var capturedPrompt string
		client := &stubChunkClient{fn: func(_ context.Context, req ChatCompletionRequest) (*ChatCompletionResponse, error) {
			capturedPrompt = req.Messages[1].Content
			return &ChatCompletionResponse{Choices: []Choice{{Message: Message{Content: string(respJSON)}}}}, nil
		}}

		cache := &stubExampleCache{
			examples: []Example{
				{ItemName: "Cache Example", CategoryID: "cat_groc", Source: SourceLearned, HitCount: 1},
			},
		}
		cache.On("GetEntry", "organic oat milk").Return(CachedEntry{}, false)
		cache.On("SetEntry", "organic oat milk", "Organic Oat Milk", "cat_groc", "Groceries", "gpt-4o-mini", 0.94).Return()

		cat := newTestCategorizer(client, cache, "gpt-4o-mini")

		_, err := cat.CategorizeItems(context.Background(), []Item{{Name: "Organic Oat Milk", Price: 4.99}}, categories)
		require.NoError(t, err)
		assert.Contains(t, capturedPrompt, `"Cache Example" -> Groceries (ID: cat_groc)`)

		// Zero disables few-shot injection completely.
		cat.SetMaxFewShotExamples(0)
		_, err = cat.CategorizeItems(context.Background(), []Item{{Name: "Organic Oat Milk", Price: 4.99}}, categories)
		require.NoError(t, err)
		assert.NotContains(t, capturedPrompt, "Confirmed User Categorization Examples")
	})
}

func TestCategorizer_PreservesLowConfidenceForCachedLLMGuesses(t *testing.T) {
	categories := []Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_home", Name: "Home & Garden"},
	}
	items := []Item{{Name: "Mystery Item Pack", Price: 12.99}}

	respJSON, err := json.Marshal(CategorizationResult{
		Categorizations: []ItemCategorization{
			{ItemName: "Mystery Item Pack", CategoryID: "cat_home", CategoryName: "Home & Garden", Confidence: 0.52},
		},
	})
	require.NoError(t, err)

	calls := 0
	client := &stubChunkClient{fn: func(_ context.Context, _ ChatCompletionRequest) (*ChatCompletionResponse, error) {
		calls++
		return &ChatCompletionResponse{Choices: []Choice{{Message: Message{Content: string(respJSON)}}}}, nil
	}}

	cache := NewMemoryCache()
	cat := newTestCategorizer(client, cache, "gpt-6-luna")

	// Run 1: LLM returns low confidence (0.52) and caches it.
	res1, err := cat.CategorizeItems(context.Background(), items, categories)
	require.NoError(t, err)
	require.Len(t, res1.Categorizations, 1)
	assert.Equal(t, SourceLLM, res1.Categorizations[0].Source)
	assert.InDelta(t, 0.52, res1.Categorizations[0].Confidence, 1e-6)
	assert.True(t, HasLowConfidenceLLM(res1.Categorizations, LowConfidenceThreshold))

	// Run 2: repeat purchase hits cache, skips LLM, and MUST retain low confidence so review still catches it.
	res2, err := cat.CategorizeItems(context.Background(), items, categories)
	require.NoError(t, err)
	require.Len(t, res2.Categorizations, 1)
	assert.Equal(t, 1, calls, "repeat purchase should hit cache without calling LLM")
	assert.Equal(t, SourceCache, res2.Categorizations[0].Source)
	assert.Equal(t, SourceLLM, res2.Categorizations[0].CacheSource)
	assert.InDelta(t, 0.52, res2.Categorizations[0].Confidence, 1e-6)
	assert.True(t, HasLowConfidenceLLM(res2.Categorizations, LowConfidenceThreshold),
		"cached unconfirmed low-confidence LLM guess must still trigger low-confidence review")

	// Threshold sensitivity: a 0.80 LLM guess passes 0.75, fails 0.85, while confirmed user entry always passes.
	assert.False(t, HasLowConfidenceLLM([]ItemCategorization{
		{ItemName: "Confirmed Soap", CategoryID: "cat_home", Source: SourceCache, CacheSource: SourceUser, Confidence: 1.0},
		{ItemName: "Learned Detergent", CategoryID: "cat_home", Source: SourceCache, CacheSource: SourceLearned, Confidence: 1.0},
	}, 0.99))
	assert.True(t, HasLowConfidenceLLM([]ItemCategorization{
		{ItemName: "Borderline Guess", CategoryID: "cat_home", Source: SourceCache, CacheSource: SourceLLM, Confidence: 0.80},
	}, 0.85))
	assert.False(t, HasLowConfidenceLLM([]ItemCategorization{
		{ItemName: "Borderline Guess", CategoryID: "cat_home", Source: SourceCache, CacheSource: SourceLLM, Confidence: 0.80},
	}, 0.75))
}

func TestCategorizer_MemoryCacheHealsStaleConfirmedEntry(t *testing.T) {
	categories := []Category{
		{ID: "cat_active", Name: "Home & Garden"},
	}
	items := []Item{{Name: "Retired Category Item", Price: 9.99}}

	respJSON, err := json.Marshal(CategorizationResult{
		Categorizations: []ItemCategorization{
			{ItemName: "Retired Category Item", CategoryID: "cat_active", CategoryName: "Home & Garden", Confidence: 0.62},
		},
	})
	require.NoError(t, err)

	var calls int
	client := &stubChunkClient{fn: func(_ context.Context, _ ChatCompletionRequest) (*ChatCompletionResponse, error) {
		calls++
		return &ChatCompletionResponse{Choices: []Choice{{Message: Message{Content: string(respJSON)}}}}, nil
	}}

	cache := NewMemoryCache()
	cache.store["retired category item"] = confirmedEntry("deleted-cat")

	// Ordinary SetEntry still refuses to overwrite a valid user entry.
	cache.SetEntry("retired category item", "Retired Category Item", "cat_active", "Home & Garden", "gpt-6-luna", 0.99)
	entryBefore, ok := cache.GetEntry("retired category item")
	require.True(t, ok)
	assert.Equal(t, "deleted-cat", entryBefore.CategoryID)
	assert.Equal(t, SourceUser, entryBefore.Source)

	cat := newTestCategorizer(client, cache, "gpt-6-luna")

	res1, err := cat.CategorizeItems(context.Background(), items, categories)
	require.NoError(t, err)
	require.Len(t, res1.Categorizations, 1)
	assert.Equal(t, 1, calls)
	assert.Equal(t, "cat_active", res1.Categorizations[0].CategoryID)

	res2, err := cat.CategorizeItems(context.Background(), items, categories)
	require.NoError(t, err)
	require.Len(t, res2.Categorizations, 1)
	assert.Equal(t, 1, calls, "healed MemoryCache entry should satisfy repeat lookup without calling LLM again")
	assert.Equal(t, SourceCache, res2.Categorizations[0].Source)
	assert.Equal(t, SourceLLM, res2.Categorizations[0].CacheSource)
	assert.Equal(t, "cat_active", res2.Categorizations[0].CategoryID)
	assert.InDelta(t, 0.62, res2.Categorizations[0].Confidence, 1e-6)
}

type stubBackend struct {
	info     BackendInfo
	calls    int
	lastReq  ClassifyRequest
	classify func(ctx context.Context, req ClassifyRequest) (*ClassifyResponse, error)
}

func (b *stubBackend) Info() BackendInfo {
	return b.info
}

func (b *stubBackend) Classify(ctx context.Context, req ClassifyRequest) (*ClassifyResponse, error) {
	b.calls++
	b.lastReq = req
	return b.classify(ctx, req)
}

func TestCategorizer_BackendContractThresholdCacheAndReviewFlags(t *testing.T) {
	categories := []Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_home", Name: "Home & Garden"},
	}

	t.Run("preserves empty Model for rules-only backend and skips examples when UsesExamples is false", func(t *testing.T) {
		exCache := &stubExampleCache{
			examples: []Example{{ItemName: "Milk", CategoryID: "cat_groc", Source: SourceUser}},
		}
		exCache.On("GetEntry", "mystery").Return(CachedEntry{}, false)
		backend := &stubBackend{
			info: BackendInfo{
				Provider:               "rules-only",
				Model:                  "",
				DefaultReviewThreshold: 0.46,
				UsesExamples:           false,
				DefaultExplicitReview:  true,
			},
			classify: func(_ context.Context, req ClassifyRequest) (*ClassifyResponse, error) {
				assert.Empty(t, req.ExampleCandidates)
				assert.True(t, req.AllowExplicitReview)
				return &ClassifyResponse{
					Decisions: []ItemDecision{
						{NeedsReview: true, Source: SourceNone},
					},
				}, nil
			},
		}

		cat := NewCategorizerWithBackend(backend, exCache)

		assert.Equal(t, "", cat.Model)
		assert.InDelta(t, 0.46, cat.ReviewThreshold(), 1e-9)
		assert.True(t, cat.AllowExplicitReview())

		cat.SetReviewThreshold(0.62)
		assert.InDelta(t, 0.62, cat.ReviewThreshold(), 1e-9)
		cat.SetReviewThreshold(0)
		assert.InDelta(t, 0.46, cat.ReviewThreshold(), 1e-9)
		cat.SetAllowExplicitReview(false)
		assert.False(t, cat.AllowExplicitReview())
		cat.SetAllowExplicitReview(true)

		res, err := cat.CategorizeItems(context.Background(), []Item{{Name: "Mystery", Price: 5.0}}, categories)
		require.NoError(t, err)
		require.Len(t, res.Categorizations, 1)
		assert.Equal(t, SourceNone, res.Categorizations[0].Source)
		assert.Equal(t, "", res.Categorizations[0].CategoryID)
		assert.True(t, res.Categorizations[0].NeedsReview)
		exCache.AssertNotCalled(t, "SetEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		exCache.AssertNotCalled(t, "ReplaceStaleEntry", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("never caches NeedsReview or empty CategoryID items", func(t *testing.T) {
		backend := &stubBackend{
			info: BackendInfo{
				Provider:               "openai-decisions",
				Model:                  "gpt-6-luna",
				DefaultReviewThreshold: 0.46,
				UsesExamples:           true,
				DefaultExplicitReview:  true,
			},
			classify: func(_ context.Context, _ ClassifyRequest) (*ClassifyResponse, error) {
				return &ClassifyResponse{
					Model: "gpt-6-luna-2026",
					Decisions: []ItemDecision{
						{CategoryID: "cat_groc", Confidence: 0.92, NeedsReview: false},
						{CategoryID: "cat_home", Confidence: 0.40, NeedsReview: true},
						{CategoryID: "", Confidence: 0.0, NeedsReview: true},
					},
				}, nil
			},
		}

		cache := NewMemoryCache()
		cat := NewCategorizerWithBackend(backend, cache)
		res, err := cat.CategorizeItems(context.Background(), []Item{
			{Name: "Whole Milk", Price: 4.50},
			{Name: "Abstained Fallback", Price: 7.00},
			{Name: "Completely Empty", Price: 9.00},
		}, categories)
		require.NoError(t, err)
		require.Len(t, res.Categorizations, 3)

		assert.Equal(t, 1, cache.Size(), "only confident non-review item should be cached")
		milk, cachedMilk := cache.GetEntry("whole milk")
		assert.True(t, cachedMilk)
		assert.Equal(t, SourceLLM, milk.Source)
		assert.InDelta(t, 0.92, milk.Confidence, 1e-9)
		_, cachedAbstain := cache.GetEntry("abstained fallback")
		assert.False(t, cachedAbstain)
		_, cachedEmpty := cache.GetEntry("completely empty")
		assert.False(t, cachedEmpty)
	})

	t.Run("nil backend errors only when uncached items remain", func(t *testing.T) {
		cache := NewMemoryCache()
		cache.store["milk"] = confirmedEntry("cat_groc")
		cat := NewCategorizerWithBackend(nil, cache)
		assert.Equal(t, "", cat.Model)

		res, err := cat.CategorizeItems(context.Background(), []Item{{Name: "Milk", Price: 2.0}}, categories)
		require.NoError(t, err)
		assert.Equal(t, "cat_groc", res.Categorizations[0].CategoryID)

		_, err = cat.CategorizeItems(context.Background(), []Item{{Name: "Eggs", Price: 3.0}}, categories)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no categorization backend")
	})

	t.Run("IsLowConfidence respects rule/user/learned immunity and SourceNone/NeedsReview", func(t *testing.T) {
		assert.False(t, IsLowConfidence(ItemCategorization{Source: SourceRule, NeedsReview: true, Confidence: 0}, 0.75))
		assert.False(t, IsLowConfidence(ItemCategorization{Source: SourceUser, NeedsReview: true, Confidence: 0}, 0.75))
		assert.False(t, IsLowConfidence(ItemCategorization{Source: SourceLearned, NeedsReview: true, Confidence: 0}, 0.75))
		assert.False(t, IsLowConfidence(ItemCategorization{Source: SourceCache, CacheSource: SourceUser, NeedsReview: true, Confidence: 0}, 0.75))
		assert.False(t, IsLowConfidence(ItemCategorization{Source: SourceCache, CacheSource: "", NeedsReview: true, Confidence: 0}, 0.75))
		assert.True(t, IsLowConfidence(ItemCategorization{Source: SourceNone, Confidence: 1.0}, 0.75))
		assert.True(t, IsLowConfidence(ItemCategorization{Source: SourceLLM, CategoryID: "cat_groc", Confidence: 0.95, NeedsReview: true}, 0.75))
		assert.True(t, IsLowConfidence(ItemCategorization{Source: SourceCache, CacheSource: SourceLLM, CategoryID: "cat_groc", Confidence: 0.95, NeedsReview: true}, 0.75))
		assert.False(t, IsLowConfidence(ItemCategorization{Source: SourceLLM, CategoryID: "cat_groc", Confidence: 0.50}, 0.46))
		assert.True(t, IsLowConfidence(ItemCategorization{Source: SourceLLM, CategoryID: "cat_groc", Confidence: 0.45}, 0.46))
		assert.True(t, IsLowConfidence(ItemCategorization{Source: SourceLLM, CategoryID: "", Confidence: 0.99}, 0.75))
		assert.True(t, IsLowConfidence(ItemCategorization{Source: SourceCache, CacheSource: SourceLLM, CategoryID: "   ", Confidence: 0.99}, 0.75))
	})
}

func TestCategorizer_RescoresLegacyUnscoredLLMCacheEntries(t *testing.T) {
	categories := []Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_gas", Name: "Car Gas"},
	}

	t.Run("rescores legacy unscored llm cache row and persists real confidence", func(t *testing.T) {
		cache := NewMemoryCache()
		// Seed a legacy LLM row (pre-migration 00015: source='llm', HasConfidence=false),
		// a confirmed user row without confidence, and a scored 0.0 LLM row.
		cache.store["whole milk"] = CachedEntry{
			CategoryID:    "cat_groc",
			Source:        SourceLLM,
			HasConfidence: false,
		}
		cache.store["confirmed bread"] = CachedEntry{
			CategoryID:    "cat_groc",
			Source:        SourceUser,
			HasConfidence: false,
		}
		cache.store["explicit zero"] = CachedEntry{
			CategoryID:    "cat_groc",
			Source:        SourceLLM,
			Confidence:    0.0,
			HasConfidence: true,
		}

		var requested []string
		backend := &stubBackend{
			info: BackendInfo{Provider: "openai", Model: "gpt-6-luna"},
			classify: func(_ context.Context, req ClassifyRequest) (*ClassifyResponse, error) {
				for _, it := range req.Items {
					requested = append(requested, it.Name)
				}
				return &ClassifyResponse{
					Model: "gpt-6-luna",
					Decisions: []ItemDecision{
						{
							CategoryID:   "cat_groc",
							CategoryName: "Groceries",
							Confidence:   0.98,
							Source:       SourceLLM,
						},
					},
				}, nil
			},
		}

		cat := NewCategorizerWithBackend(backend, cache)
		items := []Item{
			{Name: "WHOLE MILK", Price: 19.14},
			{Name: "Confirmed Bread", Price: 4.99},
			{Name: "Explicit Zero", Price: 1.00},
		}

		res1, err := cat.CategorizeItems(context.Background(), items, categories)
		require.NoError(t, err)
		require.Len(t, res1.Categorizations, 3)

		// Only the legacy unscored LLM row should have been sent to the backend.
		assert.Equal(t, []string{"WHOLE MILK"}, requested)
		assert.Equal(t, SourceLLM, res1.Categorizations[0].Source)
		assert.InDelta(t, 0.98, res1.Categorizations[0].Confidence, 1e-6)
		assert.False(t, res1.Categorizations[0].ConfidenceUnknown)
		assert.False(t, IsLowConfidence(res1.Categorizations[0], LowConfidenceThreshold))

		// Confirmed user entry is never re-scored.
		assert.Equal(t, SourceCache, res1.Categorizations[1].Source)
		assert.Equal(t, SourceUser, res1.Categorizations[1].CacheSource)
		assert.InDelta(t, 1.0, res1.Categorizations[1].Confidence, 1e-6)

		// Genuine scored 0.0 LLM entry stays a cache hit (no infinite re-score loop).
		assert.Equal(t, SourceCache, res1.Categorizations[2].Source)
		assert.Equal(t, SourceLLM, res1.Categorizations[2].CacheSource)
		assert.InDelta(t, 0.0, res1.Categorizations[2].Confidence, 1e-6)
		assert.False(t, res1.Categorizations[2].ConfidenceUnknown)

		// Subsequent lookup for WHOLE MILK hits healed cache without another LLM call.
		res2, err := cat.CategorizeItems(context.Background(), []Item{{Name: "WHOLE MILK", Price: 19.14}}, categories)
		require.NoError(t, err)
		assert.Equal(t, 1, backend.calls, "healed cache entry should not trigger a second LLM call")
		assert.Equal(t, SourceCache, res2.Categorizations[0].Source)
		assert.Equal(t, SourceLLM, res2.Categorizations[0].CacheSource)
		assert.InDelta(t, 0.98, res2.Categorizations[0].Confidence, 1e-6)
		assert.False(t, IsLowConfidence(res2.Categorizations[0], LowConfidenceThreshold))
	})

	t.Run("nil backend preserves legacy unscored llm cache row with ConfidenceUnknown", func(t *testing.T) {
		cache := NewMemoryCache()
		cache.store["regular gas"] = CachedEntry{
			CategoryID:    "cat_gas",
			Source:        SourceLLM,
			HasConfidence: false,
		}

		cat := newTestCategorizer(nil, cache, "")
		res, err := cat.CategorizeItems(context.Background(), []Item{{Name: "REGULAR GAS", Price: 48.87}}, categories)
		require.NoError(t, err)
		require.Len(t, res.Categorizations, 1)
		assert.Equal(t, SourceCache, res.Categorizations[0].Source)
		assert.Equal(t, SourceLLM, res.Categorizations[0].CacheSource)
		assert.True(t, res.Categorizations[0].ConfidenceUnknown)
		assert.True(t, IsLowConfidence(res.Categorizations[0], LowConfidenceThreshold))
	})

	t.Run("rules-only backend preserves legacy unscored llm cache row without unassigning it", func(t *testing.T) {
		cache := NewMemoryCache()
		cache.store["regular gas"] = CachedEntry{
			CategoryID:    "cat_gas",
			Source:        SourceLLM,
			HasConfidence: false,
		}
		backend := &stubBackend{
			info: BackendInfo{Provider: "rules-only"},
			classify: func(_ context.Context, req ClassifyRequest) (*ClassifyResponse, error) {
				t.Fatalf("rules-only backend should not be called to rescore legacy cached item")
				return nil, nil
			},
		}

		cat := NewCategorizerWithBackend(backend, cache)
		res, err := cat.CategorizeItems(context.Background(), []Item{{Name: "REGULAR GAS", Price: 48.87}}, categories)
		require.NoError(t, err)
		require.Len(t, res.Categorizations, 1)
		assert.Equal(t, SourceCache, res.Categorizations[0].Source)
		assert.Equal(t, SourceLLM, res.Categorizations[0].CacheSource)
		assert.Equal(t, "cat_gas", res.Categorizations[0].CategoryID)
		assert.True(t, res.Categorizations[0].ConfidenceUnknown)
		assert.True(t, IsLowConfidence(res.Categorizations[0], LowConfidenceThreshold))
	})

	t.Run("backend failure falls back to legacy cached category when all backend items are legacy rescores", func(t *testing.T) {
		cache := NewMemoryCache()
		cache.store["whole milk"] = CachedEntry{
			CategoryID:    "cat_groc",
			Source:        SourceLLM,
			HasConfidence: false,
		}
		backend := &stubBackend{
			info: BackendInfo{Provider: "openai", Model: "gpt-6-luna"},
			classify: func(_ context.Context, _ ClassifyRequest) (*ClassifyResponse, error) {
				return nil, errors.New("upstream 503 outage")
			},
		}

		cat := NewCategorizerWithBackend(backend, cache)
		res, err := cat.CategorizeItems(context.Background(), []Item{{Name: "WHOLE MILK", Price: 19.14}}, categories)
		require.NoError(t, err, "outage during optional legacy rescore must not fail an all-cached batch")
		require.Len(t, res.Categorizations, 1)
		assert.Equal(t, SourceCache, res.Categorizations[0].Source)
		assert.Equal(t, SourceLLM, res.Categorizations[0].CacheSource)
		assert.Equal(t, "cat_groc", res.Categorizations[0].CategoryID)
		assert.True(t, res.Categorizations[0].ConfidenceUnknown)
		assert.True(t, IsLowConfidence(res.Categorizations[0], LowConfidenceThreshold))

		// When a genuinely uncached item is also in the batch, backend errors must still propagate.
		_, err = cat.CategorizeItems(context.Background(), []Item{
			{Name: "WHOLE MILK", Price: 19.14},
			{Name: "Brand New Item", Price: 5.00},
		}, categories)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "upstream 503 outage")
	})

	t.Run("unusable rescore decisions restore legacy cached category while valid replacements persist", func(t *testing.T) {
		cases := []struct {
			name string
			resp *ClassifyResponse
		}{
			{
				name: "empty NeedsReview decision (e.g. ChatBackend missing item)",
				resp: &ClassifyResponse{
					Model:     "gpt-6-luna",
					Decisions: []ItemDecision{{NeedsReview: true, Source: SourceLLM}},
				},
			},
			{
				name: "short Decisions slice",
				resp: &ClassifyResponse{
					Model:     "gpt-6-luna",
					Decisions: nil,
				},
			},
			{
				name: "SourceNone empty decision",
				resp: &ClassifyResponse{
					Model:     "gpt-6-luna",
					Decisions: []ItemDecision{{Source: SourceNone, NeedsReview: true}},
				},
			},
			{
				name: "unknown category ID",
				resp: &ClassifyResponse{
					Model:     "gpt-6-luna",
					Decisions: []ItemDecision{{CategoryID: "cat_deleted", CategoryName: "Nonexistent", Confidence: 0.9, Source: SourceLLM}},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cache := NewMemoryCache()
				cache.store["whole milk"] = CachedEntry{
					CategoryID:    "cat_groc",
					Source:        SourceLLM,
					HasConfidence: false,
				}
				backend := &stubBackend{
					info: BackendInfo{Provider: "openai", Model: "gpt-6-luna"},
					classify: func(_ context.Context, _ ClassifyRequest) (*ClassifyResponse, error) {
						return tc.resp, nil
					},
				}

				cat := NewCategorizerWithBackend(backend, cache)
				res, err := cat.CategorizeItems(context.Background(), []Item{{Name: "WHOLE MILK", Price: 19.14}}, categories)
				require.NoError(t, err)
				require.Len(t, res.Categorizations, 1)
				assert.Equal(t, SourceCache, res.Categorizations[0].Source)
				assert.Equal(t, SourceLLM, res.Categorizations[0].CacheSource)
				assert.Equal(t, "cat_groc", res.Categorizations[0].CategoryID)
				assert.Equal(t, "Groceries", res.Categorizations[0].CategoryName)
				assert.True(t, res.Categorizations[0].ConfidenceUnknown)
				assert.True(t, IsLowConfidence(res.Categorizations[0], LowConfidenceThreshold))

				// Unusable rescore must not overwrite the legacy cache entry.
				entry, ok := cache.GetEntry("whole milk")
				require.True(t, ok)
				assert.Equal(t, "cat_groc", entry.CategoryID)
				assert.False(t, entry.HasConfidence)
			})
		}

		// Valid replacement with a real category (even NeedsReview=true) is kept instead of fallback.
		cache := NewMemoryCache()
		cache.store["whole milk"] = CachedEntry{
			CategoryID:    "cat_groc",
			Source:        SourceLLM,
			HasConfidence: false,
		}
		backend := &stubBackend{
			info: BackendInfo{Provider: "openai-decisions", Model: "gpt-6-luna"},
			classify: func(_ context.Context, _ ClassifyRequest) (*ClassifyResponse, error) {
				return &ClassifyResponse{
					Model: "gpt-6-luna",
					Decisions: []ItemDecision{
						{CategoryID: "cat_gas", CategoryName: "Car Gas", Confidence: 0.42, NeedsReview: true, Source: SourceLLM},
					},
				}, nil
			},
		}
		cat := NewCategorizerWithBackend(backend, cache)
		res, err := cat.CategorizeItems(context.Background(), []Item{{Name: "WHOLE MILK", Price: 19.14}}, categories)
		require.NoError(t, err)
		assert.Equal(t, SourceLLM, res.Categorizations[0].Source)
		assert.Equal(t, "cat_gas", res.Categorizations[0].CategoryID)
		assert.True(t, res.Categorizations[0].NeedsReview)
	})

	t.Run("clampConfidence bounds NaN, Inf, and out-of-range values", func(t *testing.T) {
		assert.Equal(t, 0.0, clampConfidence(math.NaN()))
		assert.Equal(t, 0.0, clampConfidence(math.Inf(-1)))
		assert.Equal(t, 0.0, clampConfidence(-0.25))
		assert.Equal(t, 1.0, clampConfidence(math.Inf(1)))
		assert.Equal(t, 1.0, clampConfidence(1.5))
		assert.InDelta(t, 0.65, clampConfidence(0.65), 1e-9)
	})

	t.Run("ClampFiniteConfidence rejects NaN and Inf while clamping finite values", func(t *testing.T) {
		for _, nonFinite := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
			v, ok := ClampFiniteConfidence(nonFinite)
			assert.False(t, ok)
			assert.Equal(t, 0.0, v)
		}
		v, ok := ClampFiniteConfidence(-0.4)
		assert.True(t, ok)
		assert.Equal(t, 0.0, v)

		v, ok = ClampFiniteConfidence(1.4)
		assert.True(t, ok)
		assert.Equal(t, 1.0, v)

		v, ok = ClampFiniteConfidence(0.62)
		assert.True(t, ok)
		assert.InDelta(t, 0.62, v, 1e-9)
	})

	t.Run("ResolveReviewThreshold enforces override > backend default > LowConfidenceThreshold", func(t *testing.T) {
		f := func(v float64) *float64 { return &v }
		backendCalled := false
		backendFn := func() float64 {
			backendCalled = true
			return 0.46
		}
		assert.InDelta(t, 0.62, ResolveReviewThreshold(f(0.62), backendFn), 1e-9)
		assert.False(t, backendCalled, "valid override must skip backend default callback")

		assert.InDelta(t, 0.46, ResolveReviewThreshold(nil, backendFn), 1e-9)
		assert.True(t, backendCalled)

		assert.InDelta(t, 0.46, ResolveReviewThreshold(f(1.5), backendFn), 1e-9)
		assert.InDelta(t, LowConfidenceThreshold, ResolveReviewThreshold(f(0), func() float64 { return math.NaN() }), 1e-9)
		assert.InDelta(t, LowConfidenceThreshold, ResolveReviewThreshold(nil, nil), 1e-9)

		cat := NewCategorizerWithBackend(nil, nil)
		cat.SetReviewThreshold(0.62)
		assert.InDelta(t, 0.62, cat.ReviewThreshold(), 1e-9)
		cat.SetReviewThreshold(1.5)
		assert.InDelta(t, LowConfidenceThreshold, cat.ReviewThreshold(), 1e-9)
	})
}

func TestCategorizer_WithCache(t *testing.T) {
	t.Run("nil receiver returns nil", func(t *testing.T) {
		var nilCat *Categorizer
		assert.Nil(t, nilCat.WithCache(NewMemoryCache()))
	})

	t.Run("swaps cache while preserving backend, rules, hints, and review settings without mutating original", func(t *testing.T) {
		origCache := NewMemoryCache()
		origCache.store["organic milk"] = CachedEntry{
			CategoryID:    "cat_cached",
			Source:        SourceUser,
			Confidence:    1.0,
			HasConfidence: true,
		}

		var backendCalls int
		var sawHints []string
		var sawExplicitReview bool
		backend := &stubBackend{
			info: BackendInfo{Provider: "openai", Model: "test-model"},
			classify: func(_ context.Context, req ClassifyRequest) (*ClassifyResponse, error) {
				backendCalls++
				sawHints = append([]string(nil), req.PromptHints...)
				sawExplicitReview = req.AllowExplicitReview
				decisions := make([]ItemDecision, len(req.Items))
				for i := range req.Items {
					decisions[i] = ItemDecision{
						CategoryID:   "cat_llm",
						CategoryName: "Groceries",
						Confidence:   0.92,
						Source:       SourceLLM,
					}
				}
				return &ClassifyResponse{Model: "test-model", Decisions: decisions}, nil
			},
		}

		rules, err := CompileRules([]RuleSpec{{Exact: "rule item", Category: "Household"}})
		require.NoError(t, err)

		orig := NewCategorizerWithBackend(backend, origCache)
		orig.SetPromptHints([]string{"prefer groceries"})
		orig.SetRules(rules)
		orig.SetReviewThreshold(0.85)
		orig.SetAllowExplicitReview(true)

		freshCache := NewMemoryCache()
		cloned := orig.WithCache(freshCache)
		require.NotNil(t, cloned)
		assert.Equal(t, 0.85, cloned.ReviewThreshold())
		assert.True(t, cloned.AllowExplicitReview())

		categories := []Category{
			{ID: "cat_cached", Name: "Cached"},
			{ID: "cat_llm", Name: "Groceries"},
			{ID: "cat_house", Name: "Household"},
		}
		items := []Item{
			{Name: "Rule Item", Price: 3.00},
			{Name: "Organic Milk", Price: 5.99},
			{Name: "New Banana", Price: 1.99},
		}

		// Cloned categorizer bypasses origCache (hits LLM for Organic Milk) and writes only to freshCache.
		clonedRes, err := cloned.CategorizeItems(context.Background(), items, categories)
		require.NoError(t, err)
		assert.Equal(t, 1, backendCalls)
		assert.Equal(t, []string{"prefer groceries"}, sawHints)
		assert.True(t, sawExplicitReview)
		assert.Equal(t, SourceRule, clonedRes.Categorizations[0].Source)
		assert.Equal(t, "cat_house", clonedRes.Categorizations[0].CategoryID)
		assert.Equal(t, SourceLLM, clonedRes.Categorizations[1].Source)
		assert.Equal(t, "cat_llm", clonedRes.Categorizations[1].CategoryID)
		assert.Equal(t, SourceLLM, clonedRes.Categorizations[2].Source)

		_, inOrig := origCache.GetEntry("new banana")
		assert.False(t, inOrig, "cloned categorizer must not write to original cache")
		_, inFresh := freshCache.GetEntry("new banana")
		assert.True(t, inFresh, "cloned categorizer should write to its own fresh cache")

		// Mutating settings on cloned must not affect orig.
		cloned.SetAllowExplicitReview(false)
		cloned.SetPromptHints([]string{"changed"})
		assert.True(t, orig.AllowExplicitReview())

		// Original categorizer still reads from origCache for Organic Milk.
		origRes, err := orig.CategorizeItems(context.Background(), []Item{{Name: "Organic Milk", Price: 5.99}}, categories)
		require.NoError(t, err)
		assert.Equal(t, 1, backendCalls, "original categorizer should still hit origCache without extra LLM call")
		assert.Equal(t, SourceCache, origRes.Categorizations[0].Source)
		assert.Equal(t, "cat_cached", origRes.Categorizations[0].CategoryID)
	})
}
