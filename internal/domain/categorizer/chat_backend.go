package categorizer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Chat-completion request/response types.
// The shape mirrors OpenAI's chat-completions API and is treated as the
// shared vocabulary that adapters translate to and from. Adapters for
// non-OpenAI backends (e.g. Anthropic, Claude CLI) consume the same types.
type ChatCompletionRequest struct {
	Model           string          `json:"model"`
	Messages        []Message       `json:"messages"`
	Temperature     *float64        `json:"temperature,omitempty"`
	ReasoningEffort *string         `json:"reasoning_effort,omitempty"`
	ResponseFormat  *ResponseFormat `json:"response_format,omitempty"`
}

type ResponseFormat struct {
	Type string `json:"type"`
}

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type ChatCompletionResponse struct {
	Choices []Choice `json:"choices"`
}

type Choice struct {
	Message Message `json:"message"`
}

// ChatClient is the chat-completions adapter interface wrapped by ChatBackend.
// Concrete implementations live in internal/adapters/clients/{openai,anthropic,claudecli}.
type ChatClient interface {
	CreateChatCompletion(ctx context.Context, request ChatCompletionRequest) (*ChatCompletionResponse, error)
}

// ChatBackend adapts a ChatClient to the domain Backend interface, owning
// prompt construction, per-chunk few-shot ranking, and bounded batching.
type ChatBackend struct {
	client   ChatClient
	provider string
	model    string
}

var _ Backend = (*ChatBackend)(nil)

// NewChatBackend wraps client as a ChatBackend with default provider metadata.
func NewChatBackend(client ChatClient, model string) *ChatBackend {
	return NewChatBackendWithProvider(client, "", model)
}

// NewChatBackendWithProvider wraps client as a ChatBackend with an explicit provider name.
func NewChatBackendWithProvider(client ChatClient, provider, model string) *ChatBackend {
	trimmedModel := strings.TrimSpace(model)
	if trimmedModel == "" {
		trimmedModel = DefaultModel
	}
	return &ChatBackend{
		client:   client,
		provider: strings.TrimSpace(provider),
		model:    trimmedModel,
	}
}

// Info describes the capabilities and provenance of this ChatBackend.
func (b *ChatBackend) Info() BackendInfo {
	if b == nil {
		return BackendInfo{
			Model:                  DefaultModel,
			DefaultReviewThreshold: LowConfidenceThreshold,
			UsesExamples:           true,
		}
	}
	return BackendInfo{
		Provider:               b.provider,
		Model:                  b.model,
		DefaultReviewThreshold: LowConfidenceThreshold,
		UsesExamples:           true,
		DefaultExplicitReview:  false,
	}
}

// Classify categorizes req.Items in bounded chunks using the wrapped ChatClient.
func (b *ChatBackend) Classify(ctx context.Context, req ClassifyRequest) (*ClassifyResponse, error) {
	if b == nil || b.client == nil {
		return nil, errors.New("chat client is nil")
	}
	if len(req.Items) == 0 {
		return &ClassifyResponse{
			Decisions: []ItemDecision{},
			Model:     b.model,
		}, nil
	}

	batchSize := req.MaxBatchSize
	if batchSize <= 0 {
		batchSize = DefaultMaxBatchSize
	}

	decisions := make([]ItemDecision, len(req.Items))
	var usage Usage

	for start := 0; start < len(req.Items); start += batchSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		end := start + batchSize
		if end > len(req.Items) {
			end = len(req.Items)
		}
		chunk := req.Items[start:end]

		chunkResult, err := b.classifyChunk(ctx, chunk, req)
		if err != nil {
			return nil, err
		}
		usage.APICalls++

		for j := range chunk {
			if j >= len(chunkResult.Categorizations) {
				decisions[start+j] = ItemDecision{
					NeedsReview: true,
				}
				continue
			}
			entry := chunkResult.Categorizations[j]
			decisions[start+j] = ItemDecision{
				CategoryID:   entry.CategoryID,
				CategoryName: entry.CategoryName,
				Confidence:   entry.Confidence,
				NeedsReview:  entry.NeedsReview && req.AllowExplicitReview,
			}
		}
	}

	return &ClassifyResponse{
		Decisions: decisions,
		Usage:     usage,
		Model:     b.model,
	}, nil
}

func (b *ChatBackend) classifyChunk(ctx context.Context, chunk []Item, req ClassifyRequest) (*CategorizationResult, error) {
	prompt := b.buildPrompt(chunk, req)
	temperature := 0.1
	request := ChatCompletionRequest{
		Model:       b.model,
		Temperature: &temperature,
		ResponseFormat: &ResponseFormat{
			Type: "json_object",
		},
		Messages: []Message{
			{
				Role:    "system",
				Content: "You are a helpful assistant that categorizes shopping items into appropriate categories. Always respond with valid JSON.",
			},
			{
				Role:    "user",
				Content: prompt,
			},
		},
	}

	response, err := b.client.CreateChatCompletion(ctx, request)
	if err != nil {
		return nil, err
	}
	if response == nil || len(response.Choices) == 0 {
		return nil, fmt.Errorf("no response from LLM")
	}

	var result CategorizationResult
	if err := json.Unmarshal([]byte(response.Choices[0].Message.Content), &result); err != nil {
		return nil, fmt.Errorf("failed to parse LLM response: %w", err)
	}
	return &result, nil
}

func (b *ChatBackend) buildPrompt(items []Item, req ClassifyRequest) string {
	var itemsList strings.Builder
	for i, item := range items {
		retailerCat := strings.TrimSpace(item.RetailerCategory)
		if retailerCat != "" {
			fmt.Fprintf(&itemsList, "%d. %s [%s] - $%.2f\n", i+1, item.Name, retailerCat, item.Price)
		} else {
			fmt.Fprintf(&itemsList, "%d. %s - $%.2f\n", i+1, item.Name, item.Price)
		}
	}

	var categoriesList strings.Builder
	for _, cat := range req.Categories {
		groupName := strings.TrimSpace(cat.GroupName)
		if groupName != "" {
			fmt.Fprintf(&categoriesList, "- %s (%s) (ID: %s)\n", cat.Name, groupName, cat.ID)
		} else {
			fmt.Fprintf(&categoriesList, "- %s (ID: %s)\n", cat.Name, cat.ID)
		}
	}

	var extraContext strings.Builder
	if retailer := RetailerName(items); retailer != "" {
		fmt.Fprintf(&extraContext, "\nRetailer: %s\n", retailer)
	}

	selectedExamples := SelectFewShotExamples(items, req.Categories, req.ExampleCandidates, req.MaxFewShotExamples)
	if len(selectedExamples) > 0 {
		extraContext.WriteString("\nConfirmed User Categorization Examples (follow these conventions for similar items):\n")
		for _, ex := range selectedExamples {
			fmt.Fprintf(&extraContext, "- %q -> %s (ID: %s)\n", ex.ItemName, ex.CategoryName, ex.CategoryID)
		}
	}

	if len(req.PromptHints) > 0 {
		extraContext.WriteString("\nUser-Specific Instructions (follow these closely):\n")
		for _, hint := range req.PromptHints {
			fmt.Fprintf(&extraContext, "- %s\n", hint)
		}
	}

	reviewField := ""
	if req.AllowExplicitReview {
		extraContext.WriteString("\nReview Guidance:\n- Set \"needs_review\": true ONLY when an item name is genuinely ambiguous or too abbreviated to classify reliably; still provide your best category_id guess.\n")
		reviewField = ",\n      \"needs_review\": false"
	}

	return fmt.Sprintf(`Please categorize the following items into the most appropriate categories.

Items to categorize:
%s
Available categories (use ONLY these exact IDs):
%s
IMPORTANT Instructions:
1. Match each item to the MOST appropriate category from the list above
2. You MUST use the exact category_id values shown in the list — do NOT invent IDs or use words like "Uncategorized"
3. If no category is a good fit, pick the closest one available
4. Distinguish between different types of items:
   - "Groceries" should be used ONLY for food items (milk, bread, meat, produce, snacks, beverages)
   - "Home & Garden" for cleaning supplies, paper products, laundry, trash bags, home maintenance
   - "Personal Care" for toiletries: shampoo, deodorant, toothpaste, soap, cosmetics
   - "Health & Wellness" for vitamins, medicine, first aid
5. Do NOT put non-food items in Groceries
6. Provide a confidence score (0.0 to 1.0) for each categorization
%s
Return the result as a JSON object with this structure:
{
  "categorizations": [
    {
      "item_name": "exact item name",
      "category_id": "exact ID from the list above",
      "category_name": "category name",
      "confidence": 0.95%s
    }
  ]
}`, itemsList.String(), categoriesList.String(), extraContext.String(), reviewField)
}
