package categorizer

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Item represents a retail order item to be categorized
type Item struct {
	Name             string  `json:"name"`
	Price            float64 `json:"price"`
	Quantity         int     `json:"quantity,omitempty"`
	RetailerCategory string  `json:"retailer_category,omitempty"`
	Provider         string  `json:"provider,omitempty"`
}

// Category represents a Monarch category
type Category struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	GroupName string `json:"group_name,omitempty"`
}

// Categorization source labels describing how an item was categorized.
const (
	SourceRule  = "rule"
	SourceCache = "cache"
	SourceLLM   = "llm"
	// SourceUser marks a category the user chose interactively.
	SourceUser = "user"
	// SourceLearned marks a category learned from a manual Monarch correction.
	SourceLearned = "learned"

	// LowConfidenceThreshold marks LLM categorizations below this confidence score
	// as uncertain (for CLI callouts and Monarch NeedsReview flagging).
	LowConfidenceThreshold = 0.75
)

// IsLowConfidence reports whether a single categorization is an unconfirmed
// model guess (either fresh from the LLM or recalled from an unconfirmed LLM
// cache entry) with confidence below threshold or without a valid category ID.
// Confirmed user/learned cache hits, deterministic rules, and user edits
// always return false. If threshold <= 0, LowConfidenceThreshold is used.
func IsLowConfidence(cat ItemCategorization, threshold float64) bool {
	if threshold <= 0 {
		threshold = LowConfidenceThreshold
	}
	isUnconfirmedModel := cat.Source == SourceLLM || (cat.Source == SourceCache && cat.CacheSource == SourceLLM)
	if !isUnconfirmedModel {
		return false
	}
	return cat.Confidence < threshold || strings.TrimSpace(cat.CategoryID) == ""
}

// HasLowConfidenceLLM reports whether any item was categorized by the LLM (or
// resolved from an unconfirmed LLM cache entry) with confidence below
// threshold or without a valid Monarch category ID.
// If threshold <= 0, LowConfidenceThreshold is used.
func HasLowConfidenceLLM(cats []ItemCategorization, threshold float64) bool {
	if threshold <= 0 {
		threshold = LowConfidenceThreshold
	}
	for _, cat := range cats {
		if IsLowConfidence(cat, threshold) {
			return true
		}
	}
	return false
}

// NormalizeItemName returns the cache key used for an item name.
func NormalizeItemName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// ItemCategorization represents the categorization result for a single item
type ItemCategorization struct {
	ItemName     string  `json:"item_name"`
	CategoryID   string  `json:"category_id"`
	CategoryName string  `json:"category_name"`
	Confidence   float64 `json:"confidence"`
	Source       string  `json:"source,omitempty"`
	CacheSource  string  `json:"cache_source,omitempty"`
}

// CategorizationResult contains all categorization results
type CategorizationResult struct {
	Categorizations []ItemCategorization `json:"categorizations"`
}

// Chat-completion request/response types.
// The shape mirrors OpenAI's chat-completions API and is treated as the
// shared vocabulary that adapters translate to and from. Adapters for
// non-OpenAI backends (e.g. Anthropic) consume the same types.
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

// ChatClient is the LLM-backend interface the categorizer depends on.
// Concrete implementations live in internal/adapters/clients/{openai,anthropic}.
type ChatClient interface {
	CreateChatCompletion(ctx context.Context, request ChatCompletionRequest) (*ChatCompletionResponse, error)
}

// Cache interface for category mappings
type Cache interface {
	Get(key string) (string, bool)
	Set(key string, value string)
}

// RichCache is an optional extension of Cache that also stores display and
// provenance metadata for persistent caches (e.g., SQLite).
type RichCache interface {
	Cache
	SetDetailed(key, itemName, categoryID, categoryName, model string)
}

// CachedEntry captures a cached category mapping along with provenance and
// confidence so unconfirmed model guesses do not masquerade as confirmed hits.
type CachedEntry struct {
	CategoryID    string
	Source        string
	Confidence    float64
	HasConfidence bool
}

// ProvenanceCache is an optional extension of Cache that preserves entry
// source ("user", "learned", "llm") and model confidence across cache hits.
type ProvenanceCache interface {
	Cache
	GetEntry(key string) (CachedEntry, bool)
	SetEntry(key, itemName, categoryID, categoryName, model string, confidence float64)
}

// StaleCacheHealer is an optional extension of Cache implemented by persistent
// caches so an entry whose Monarch category was deleted or disabled can be
// replaced once the LLM assigns an active category (even if the stale row had
// user/learned provenance).
type StaleCacheHealer interface {
	ReplaceStale(key, itemName, categoryID, categoryName, model string)
}

// StaleConfidenceHealer extends StaleCacheHealer to also persist the
// replacement LLM guess's confidence score.
type StaleConfidenceHealer interface {
	ReplaceStaleEntry(key, itemName, categoryID, categoryName, model string, confidence float64)
}

// DefaultMaxBatchSize bounds how many uncached items are sent in a single LLM
// request to avoid output token truncation and index-alignment drift on large orders.
const DefaultMaxBatchSize = 25

// Categorizer handles item categorization using a pluggable LLM backend.
type Categorizer struct {
	client             ChatClient
	cache              Cache
	Model              string
	promptHints        []string
	rules              []Rule
	maxBatchSize       int
	examples           []Example
	examplesSet        bool
	exampleProvider    ExampleProvider
	maxFewShotExamples int
}

// NewCategorizer creates a new categorizer
func NewCategorizer(client ChatClient, cache Cache, model string) *Categorizer {
	if strings.TrimSpace(model) == "" {
		model = DefaultModel
	}

	return &Categorizer{
		client:             client,
		cache:              cache,
		Model:              model,
		maxBatchSize:       DefaultMaxBatchSize,
		maxFewShotExamples: DefaultMaxFewShotExamples,
	}
}

// SetExamples configures static few-shot examples (typically user/learned cache
// entries) and overrides dynamic ExampleProvider lookups. Passing nil or an
// empty slice clears static examples and disables provider fallback.
func (c *Categorizer) SetExamples(examples []Example) {
	c.examples = append([]Example(nil), examples...)
	c.examplesSet = true
}

// SetExampleProvider configures a dynamic source of few-shot examples.
func (c *Categorizer) SetExampleProvider(provider ExampleProvider) {
	c.exampleProvider = provider
}

// SetMaxFewShotExamples bounds how many few-shot examples are injected into
// each LLM prompt. Values <= 0 disable few-shot injection; values above
// MaxFewShotExampleLimit are clamped.
func (c *Categorizer) SetMaxFewShotExamples(n int) {
	if n <= 0 {
		c.maxFewShotExamples = 0
		return
	}
	if n > MaxFewShotExampleLimit {
		n = MaxFewShotExampleLimit
	}
	c.maxFewShotExamples = n
}

// MaxFewShotExamples returns the configured per-prompt few-shot example cap.
func (c *Categorizer) MaxFewShotExamples() int {
	return c.maxFewShotExamples
}

// SetMaxBatchSize sets the maximum number of uncached items sent per LLM request.
// Non-positive values reset the batch size to DefaultMaxBatchSize.
func (c *Categorizer) SetMaxBatchSize(n int) {
	if n <= 0 {
		c.maxBatchSize = DefaultMaxBatchSize
		return
	}
	c.maxBatchSize = n
}

// SetRules sets deterministic item-to-category rules evaluated before cache
// lookup and LLM categorization.
func (c *Categorizer) SetRules(rules []Rule) {
	c.rules = append([]Rule(nil), rules...)
}

// SetPromptHints sets optional user-defined categorization guidance appended to
// the LLM prompt. Blank entries are ignored.
func (c *Categorizer) SetPromptHints(hints []string) {
	cleaned := make([]string, 0, len(hints))
	for _, h := range hints {
		if trimmed := strings.TrimSpace(h); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	c.promptHints = cleaned
}

const DefaultModel = "gpt-6-luna"

// CategorizeItems categorizes a list of items using available categories
func (c *Categorizer) CategorizeItems(ctx context.Context, items []Item, categories []Category) (*CategorizationResult, error) {
	if len(items) == 0 {
		return &CategorizationResult{Categorizations: []ItemCategorization{}}, nil
	}

	// Build category lookups so we can validate both cached and LLM-returned IDs.
	categoryByID := make(map[string]Category, len(categories))
	categoryByName := make(map[string]Category, len(categories))
	for _, cat := range categories {
		categoryByID[cat.ID] = cat
		categoryByName[strings.ToLower(strings.TrimSpace(cat.Name))] = cat
	}

	result := &CategorizationResult{
		Categorizations: make([]ItemCategorization, len(items)),
	}

	// Resolve rules, then cache, collecting remaining items for the LLM while
	// preserving exact input indices.
	var uncachedItems []Item
	var uncachedIndices []int
	staleIndices := make(map[int]bool)
	for i, item := range items {
		// 1. Deterministic user rules take precedence over cache and LLM.
		if cat, matched := matchRule(c.rules, item, categoryByName); matched {
			result.Categorizations[i] = ItemCategorization{
				ItemName:     item.Name,
				CategoryID:   cat.ID,
				CategoryName: cat.Name,
				Confidence:   1.0,
				Source:       SourceRule,
			}
			continue
		}

		// 2. Check cache and verify the cached category still exists in Monarch.
		normalizedName := c.normalizeItemName(item.Name)
		if c.cache != nil {
			if pc, ok := c.cache.(ProvenanceCache); ok {
				if entry, found := pc.GetEntry(normalizedName); found {
					if cat, exists := categoryByID[entry.CategoryID]; exists {
						result.Categorizations[i] = cachedItemCategorization(item.Name, cat, entry)
						continue
					}
					staleIndices[i] = true
				}
			} else if categoryID, found := c.cache.Get(normalizedName); found {
				if cat, exists := categoryByID[categoryID]; exists {
					result.Categorizations[i] = ItemCategorization{
						ItemName:     item.Name,
						CategoryID:   cat.ID,
						CategoryName: cat.Name,
						Confidence:   1.0, // Legacy Cache implementations have no provenance; preserve confirmed behavior.
						Source:       SourceCache,
					}
					continue
				}
				staleIndices[i] = true
			}
		}

		uncachedItems = append(uncachedItems, item)
		uncachedIndices = append(uncachedIndices, i)
	}

	// If all items were resolved without the LLM, return early.
	if len(uncachedItems) == 0 {
		return result, nil
	}

	batchSize := c.maxBatchSize
	if batchSize <= 0 {
		batchSize = DefaultMaxBatchSize
	}

	type pendingCacheWrite struct {
		normalizedName string
		itemName       string
		categoryID     string
		categoryName   string
		confidence     float64
		stale          bool
	}
	var pendingWrites []pendingCacheWrite

	// Call the LLM in bounded chunks so large orders don't exceed output token
	// limits or drift item indices. Cache writes are buffered until every chunk
	// succeeds so failed/canceled runs never partially populate the cache.
	for start := 0; start < len(uncachedItems); start += batchSize {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("LLM categorization failed: %w", err)
		}

		end := start + batchSize
		if end > len(uncachedItems) {
			end = len(uncachedItems)
		}
		chunkItems := uncachedItems[start:end]
		chunkIndices := uncachedIndices[start:end]

		llmResult, err := c.callLLM(ctx, chunkItems, categories)
		if err != nil {
			return nil, fmt.Errorf("LLM categorization failed: %w", err)
		}

		// Map this chunk's LLM results back to their original input positions.
		// Extra entries (hallucinations) beyond len(chunkItems) are ignored;
		// missing entries leave the slot uncategorized without shifting indices.
		llmCategorizations := llmResult.Categorizations
		for j, origIdx := range chunkIndices {
			origItem := items[origIdx]
			if j >= len(llmCategorizations) {
				result.Categorizations[origIdx] = ItemCategorization{
					ItemName: origItem.Name,
					Source:   SourceLLM,
				}
				continue
			}

			cat := llmCategorizations[j]
			cat.ItemName = origItem.Name
			cat.Source = SourceLLM

			// Validate category ID against active Monarch categories; recover by name if needed.
			if matched, ok := categoryByID[cat.CategoryID]; ok {
				cat.CategoryID = matched.ID
				cat.CategoryName = matched.Name
			} else if matched, ok := categoryByName[strings.ToLower(strings.TrimSpace(cat.CategoryName))]; ok {
				cat.CategoryID = matched.ID
				cat.CategoryName = matched.Name
			} else {
				// No valid match — zero out the ID and confidence so callers know
				// to skip category update and -review-low flags the item.
				cat.CategoryID = ""
				cat.Confidence = 0
			}

			if cat.CategoryID != "" && c.cache != nil {
				pendingWrites = append(pendingWrites, pendingCacheWrite{
					normalizedName: c.normalizeItemName(origItem.Name),
					itemName:       origItem.Name,
					categoryID:     cat.CategoryID,
					categoryName:   cat.CategoryName,
					confidence:     clampConfidence(cat.Confidence),
					stale:          staleIndices[origIdx],
				})
			}

			result.Categorizations[origIdx] = cat
		}
	}

	if c.cache != nil {
		for _, w := range pendingWrites {
			if w.stale {
				if healer, ok := c.cache.(StaleConfidenceHealer); ok {
					healer.ReplaceStaleEntry(w.normalizedName, w.itemName, w.categoryID, w.categoryName, c.Model, w.confidence)
					continue
				}
				if healer, ok := c.cache.(StaleCacheHealer); ok {
					healer.ReplaceStale(w.normalizedName, w.itemName, w.categoryID, w.categoryName, c.Model)
					continue
				}
			}
			if pc, ok := c.cache.(ProvenanceCache); ok {
				pc.SetEntry(w.normalizedName, w.itemName, w.categoryID, w.categoryName, c.Model, w.confidence)
			} else if rich, ok := c.cache.(RichCache); ok {
				rich.SetDetailed(w.normalizedName, w.itemName, w.categoryID, w.categoryName, c.Model)
			} else {
				c.cache.Set(w.normalizedName, w.categoryID)
			}
		}
	}

	return result, nil
}

func cachedItemCategorization(itemName string, cat Category, entry CachedEntry) ItemCategorization {
	out := ItemCategorization{
		ItemName:     itemName,
		CategoryID:   cat.ID,
		CategoryName: cat.Name,
		Source:       SourceCache,
	}
	switch strings.ToLower(strings.TrimSpace(entry.Source)) {
	case SourceUser, SourceLearned:
		out.CacheSource = strings.ToLower(strings.TrimSpace(entry.Source))
		out.Confidence = 1.0
	case "":
		// Untyped/legacy entries without source metadata stay treated as confirmed.
		out.Confidence = 1.0
	default:
		out.CacheSource = SourceLLM
		if entry.HasConfidence {
			out.Confidence = clampConfidence(entry.Confidence)
		} else {
			// Legacy LLM rows written before confidence tracking remain unconfirmed.
			out.Confidence = 0
		}
	}
	return out
}

func clampConfidence(conf float64) float64 {
	if conf < 0 {
		return 0
	}
	if conf > 1 {
		return 1
	}
	return conf
}

// callLLM builds the categorization prompt, invokes the ChatClient once, and
// parses the JSON response. Retries and backoff live in the ChatClient adapter.
func (c *Categorizer) callLLM(ctx context.Context, items []Item, categories []Category) (*CategorizationResult, error) {
	prompt := c.buildPrompt(items, categories)

	request := ChatCompletionRequest{
		Model: c.Model,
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
	if isReasoningModel(c.Model) {
		reasoningEffort := "low"
		request.ReasoningEffort = &reasoningEffort
	} else {
		temperature := 0.1
		request.Temperature = &temperature
	}

	response, err := c.client.CreateChatCompletion(ctx, request)
	if err != nil {
		return nil, err
	}

	if response == nil || len(response.Choices) == 0 {
		return nil, fmt.Errorf("no response from LLM")
	}

	// Parse JSON response
	var result CategorizationResult
	if err := json.Unmarshal([]byte(response.Choices[0].Message.Content), &result); err != nil {
		return nil, fmt.Errorf("failed to parse LLM response: %w", err)
	}

	return &result, nil
}

// isReasoningModel reports whether model is a GPT-5-or-later reasoning model,
// which takes reasoning_effort and rejects a custom temperature.
func isReasoningModel(model string) bool {
	rest, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(model)), "gpt-")
	if !ok {
		return false
	}
	end := strings.IndexFunc(rest, func(r rune) bool { return r < '0' || r > '9' })
	if end == -1 {
		end = len(rest)
	}
	generation, err := strconv.Atoi(rest[:end])
	return err == nil && generation >= 5
}

func (c *Categorizer) resolveExampleCandidates() []Example {
	if c.maxFewShotExamples <= 0 {
		return nil
	}
	if c.examplesSet {
		return c.examples
	}
	if c.exampleProvider != nil {
		return c.exampleProvider.ListExamples()
	}
	if ep, ok := c.cache.(ExampleProvider); ok {
		return ep.ListExamples()
	}
	return nil
}

// buildPrompt creates the prompt for the LLM
func (c *Categorizer) buildPrompt(items []Item, categories []Category) string {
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
	for _, cat := range categories {
		groupName := strings.TrimSpace(cat.GroupName)
		if groupName != "" {
			fmt.Fprintf(&categoriesList, "- %s (%s) (ID: %s)\n", cat.Name, groupName, cat.ID)
		} else {
			fmt.Fprintf(&categoriesList, "- %s (ID: %s)\n", cat.Name, cat.ID)
		}
	}

	var extraContext strings.Builder
	selectedExamples := selectFewShotExamples(items, categories, c.resolveExampleCandidates(), c.maxFewShotExamples)
	if len(selectedExamples) > 0 {
		extraContext.WriteString("\nConfirmed User Categorization Examples (follow these conventions for similar items):\n")
		for _, ex := range selectedExamples {
			fmt.Fprintf(&extraContext, "- %q -> %s (ID: %s)\n", ex.ItemName, ex.CategoryName, ex.CategoryID)
		}
	}

	if len(c.promptHints) > 0 {
		extraContext.WriteString("\nUser-Specific Instructions (follow these closely):\n")
		for _, hint := range c.promptHints {
			fmt.Fprintf(&extraContext, "- %s\n", hint)
		}
	}

	prompt := fmt.Sprintf(`Please categorize the following items into the most appropriate categories.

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
      "confidence": 0.95
    }
  ]
}`, itemsList.String(), categoriesList.String(), extraContext.String())

	return prompt
}

// normalizeItemName normalizes an item name for cache key
func (c *Categorizer) normalizeItemName(name string) string {
	return NormalizeItemName(name)
}
