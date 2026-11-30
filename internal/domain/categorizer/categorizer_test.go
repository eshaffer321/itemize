package categorizer

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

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

// MockCache for testing
type MockCache struct {
	mock.Mock
}

func (m *MockCache) Get(key string) (string, bool) {
	args := m.Called(key)
	return args.String(0), args.Bool(1)
}

func (m *MockCache) Set(key string, value string) {
	m.Called(key, value)
}

func TestCategorizer_CategorizeItems_Success(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)

	categorizer := NewCategorizer(mockClient, mockCache, "gpt-4o-mini")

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
	mockCache.On("Get", "great value milk").Return("", false)
	mockCache.On("Get", "bounty paper towels").Return("", false)
	mockCache.On("Get", "iphone charger").Return("", false)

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

	// Mock cache sets
	mockCache.On("Set", "great value milk", "cat_1").Return()
	mockCache.On("Set", "bounty paper towels", "cat_2").Return()
	mockCache.On("Set", "iphone charger", "cat_3").Return()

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

	categorizer := NewCategorizer(mockClient, mockCache, "")

	// Test data
	items := []Item{
		{Name: "Great Value Milk", Price: 3.99},
		{Name: "Bounty Paper Towels", Price: 15.99},
	}

	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
		{ID: "cat_2", Name: "Household"},
	}

	// Mock cache hits
	mockCache.On("Get", "great value milk").Return("cat_1", true)
	mockCache.On("Get", "bounty paper towels").Return("cat_2", true)

	// Execute - should not call OpenAI
	result, err := categorizer.CategorizeItems(ctx, items, categories)

	// Verify
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Len(t, result.Categorizations, 2)

	assert.Equal(t, "Great Value Milk", result.Categorizations[0].ItemName)
	assert.Equal(t, "cat_1", result.Categorizations[0].CategoryID)
	assert.Equal(t, "Groceries", result.Categorizations[0].CategoryName)
	assert.Equal(t, float64(1.0), result.Categorizations[0].Confidence) // Cached items have 100% confidence

	// Verify OpenAI was NOT called
	mockClient.AssertNotCalled(t, "CreateChatCompletion")
	mockCache.AssertExpectations(t)
}

func TestCategorizer_CategorizeItems_PartialCache(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)

	categorizer := NewCategorizer(mockClient, mockCache, "gpt-5.4-nano")

	// Test data
	items := []Item{
		{Name: "Great Value Milk", Price: 3.99}, // Cached
		{Name: "iPhone Charger", Price: 19.99},  // Not cached
	}

	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
		{ID: "cat_3", Name: "Electronics"},
	}

	// Mock cache - one hit, one miss
	mockCache.On("Get", "great value milk").Return("cat_1", true)
	mockCache.On("Get", "iphone charger").Return("", false)

	// Expected OpenAI response for uncached item only
	openAIResponse := CategorizationResult{
		Categorizations: []ItemCategorization{
			{ItemName: "iPhone Charger", CategoryID: "cat_3", CategoryName: "Electronics", Confidence: 0.98},
		},
	}

	responseJSON, _ := json.Marshal(openAIResponse)

	// Mock OpenAI call for uncached item
	mockClient.On("CreateChatCompletion", ctx, mock.MatchedBy(func(req ChatCompletionRequest) bool {
		// Should only include uncached item, and GPT-5-family models should omit temperature.
		return req.Model == "gpt-5.4-nano" &&
			req.Temperature == nil &&
			req.ReasoningEffort != nil &&
			*req.ReasoningEffort == "low"
	})).Return(&ChatCompletionResponse{
		Choices: []Choice{
			{
				Message: Message{
					Content: string(responseJSON),
				},
			},
		},
	}, nil)

	// Mock cache set for new item
	mockCache.On("Set", "iphone charger", "cat_3").Return()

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

	categorizer := NewCategorizer(mockClient, mockCache, "")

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

	categorizer := NewCategorizer(mockClient, mockCache, "")

	items := []Item{
		{Name: "Test Item", Price: 10.00},
	}

	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
	}

	// Mock cache miss
	mockCache.On("Get", "test item").Return("", false)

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
	categorizer := &Categorizer{}

	items := []Item{
		{Name: "Milk", Price: 3.99},
		{Name: "Bread", Price: 2.50},
	}

	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
		{ID: "cat_2", Name: "Electronics"},
	}

	prompt := categorizer.buildPrompt(items, categories)

	// Verify prompt contains key information
	assert.Contains(t, prompt, "Milk")
	assert.Contains(t, prompt, "$3.99")
	assert.Contains(t, prompt, "Bread")
	assert.Contains(t, prompt, "$2.50")
	assert.Contains(t, prompt, "Groceries")
	assert.Contains(t, prompt, "Electronics")
	assert.Contains(t, prompt, "cat_1")
	assert.Contains(t, prompt, "cat_2")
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

func TestCategorizer_CategorizeItems_RetriesOnTransientError(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)

	categorizer := NewCategorizer(mockClient, mockCache, "")

	items := []Item{
		{Name: "Test Item", Price: 10.00},
	}

	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
	}

	// Mock cache miss
	mockCache.On("Get", "test item").Return("", false)

	// Expected OpenAI response
	openAIResponse := CategorizationResult{
		Categorizations: []ItemCategorization{
			{ItemName: "Test Item", CategoryID: "cat_1", CategoryName: "Groceries", Confidence: 0.95},
		},
	}
	responseJSON, _ := json.Marshal(openAIResponse)

	// First call fails with timeout error, second succeeds
	mockClient.On("CreateChatCompletion", ctx, mock.Anything).Return(nil, context.DeadlineExceeded).Once()
	mockClient.On("CreateChatCompletion", ctx, mock.Anything).Return(&ChatCompletionResponse{
		Choices: []Choice{
			{
				Message: Message{
					Content: string(responseJSON),
				},
			},
		},
	}, nil).Once()

	// Mock cache set
	mockCache.On("Set", "test item", "cat_1").Return()

	// Execute
	result, err := categorizer.CategorizeItems(ctx, items, categories)

	// Verify success after retry
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Len(t, result.Categorizations, 1)
	assert.Equal(t, "Test Item", result.Categorizations[0].ItemName)

	// Verify OpenAI was called twice (1 failure + 1 success)
	mockClient.AssertNumberOfCalls(t, "CreateChatCompletion", 2)
	mockCache.AssertExpectations(t)
}

func TestCategorizer_CategorizeItems_ExhaustsRetries(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)

	categorizer := NewCategorizer(mockClient, mockCache, "")

	items := []Item{
		{Name: "Test Item", Price: 10.00},
	}

	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
	}

	// Mock cache miss
	mockCache.On("Get", "test item").Return("", false)

	// All calls fail with timeout error
	mockClient.On("CreateChatCompletion", ctx, mock.Anything).Return(nil, context.DeadlineExceeded)

	// Execute
	result, err := categorizer.CategorizeItems(ctx, items, categories)

	// Verify error after exhausting retries
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "after 3 attempts")

	// Verify OpenAI was called 3 times (all retries exhausted)
	mockClient.AssertNumberOfCalls(t, "CreateChatCompletion", 3)
	mockCache.AssertExpectations(t)
}

func TestNewCategorizer_DefaultsModelWhenEmpty(t *testing.T) {
	categorizer := NewCategorizer(new(MockChatClient), new(MockCache), "")

	assert.Equal(t, DefaultModel, categorizer.Model)
}

func TestIsReasoningModel(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{"gpt-5.4-nano", true},
		{"gpt-5.6-luna", true},
		{"gpt-6-luna", true},
		{"gpt-6-sol", true},
		{" GPT-6-Luna ", true},
		{"gpt-4o-mini", false},
		{"gpt-4.1", false},
		{"claude-haiku-4-5", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			assert.Equal(t, tt.want, isReasoningModel(tt.model))
		})
	}
}

func TestCategorizer_CategorizeItems_PreservesInputOrderOnPartialCache(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)
	cat := NewCategorizer(mockClient, mockCache, "gpt-4o-mini")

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

	mockCache.On("Get", "iphone charger").Return("", false)
	mockCache.On("Get", "great value milk").Return("cat_1", true)
	mockCache.On("Get", "bounty paper towels").Return("", false)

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

	mockCache.On("Set", "iphone charger", "cat_3").Return()
	mockCache.On("Set", "bounty paper towels", "cat_2").Return()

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
	cat := NewCategorizer(mockClient, mockCache, "gpt-4o-mini")

	items := []Item{
		{Name: "Great Value Milk", Price: 3.99},
	}
	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
	}

	// Cache returns an ID that no longer exists in Monarch categories.
	mockCache.On("Get", "great value milk").Return("deleted_cat_999", true)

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
	mockCache.On("Set", "great value milk", "cat_1").Return()

	result, err := cat.CategorizeItems(ctx, items, categories)
	require.NoError(t, err)
	require.Len(t, result.Categorizations, 1)
	assert.Equal(t, "cat_1", result.Categorizations[0].CategoryID)
	assert.Equal(t, "Groceries", result.Categorizations[0].CategoryName)

	mockClient.AssertExpectations(t)
	mockCache.AssertExpectations(t)
}

func TestCategorizer_CategorizeItems_CachesUnderOriginalInputItemName(t *testing.T) {
	ctx := context.Background()

	mockClient := new(MockChatClient)
	mockCache := new(MockCache)
	cat := NewCategorizer(mockClient, mockCache, "gpt-4o-mini")

	items := []Item{
		{Name: "Great Value Milk (1 Gal)", Price: 3.99},
	}
	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
	}

	mockCache.On("Get", "great value milk (1 gal)").Return("", false)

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
	mockCache.On("Set", "great value milk (1 gal)", "cat_1").Return()

	result, err := cat.CategorizeItems(ctx, items, categories)
	require.NoError(t, err)
	require.Len(t, result.Categorizations, 1)
	assert.Equal(t, "Great Value Milk (1 Gal)", result.Categorizations[0].ItemName)
	assert.Equal(t, "cat_1", result.Categorizations[0].CategoryID)

	mockClient.AssertExpectations(t)
	mockCache.AssertExpectations(t)
}

func TestCategorizer_BuildPrompt_IncludesRetailerCategoryGroupAndHints(t *testing.T) {
	cat := NewCategorizer(nil, nil, "gpt-4o-mini")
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

	prompt := cat.buildPrompt(items, categories)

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
	cat := NewCategorizer(mockClient, mockCache, "gpt-4o-mini")

	items := []Item{
		{Name: "Milk", Price: 3.99},
		{Name: "Unknown Gadget", Price: 12.00},
		{Name: "Omitted Item", Price: 5.00},
	}
	categories := []Category{
		{ID: "cat_1", Name: "Groceries"},
	}

	mockCache.On("Get", "milk").Return("", false)
	mockCache.On("Get", "unknown gadget").Return("", false)
	mockCache.On("Get", "omitted item").Return("", false)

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
	mockCache.On("Set", "milk", "cat_1").Return()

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
