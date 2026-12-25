package categorizer

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
)

// Item represents a retail order item to be categorized
type Item struct {
	Name             string  `json:"name"`
	Price            float64 `json:"price"`
	Quantity         int     `json:"quantity,omitempty"`
	SKU              string  `json:"sku,omitempty"`
	RetailerCategory string  `json:"retailer_category,omitempty"`
	Provider         string  `json:"provider,omitempty"`
}

// Category represents a Monarch category
type Category struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	GroupName string `json:"group_name,omitempty"`
}

// LowConfidenceThreshold marks LLM categorizations below this confidence score
// as uncertain (for CLI callouts and Monarch NeedsReview flagging).
const LowConfidenceThreshold = 0.75

// IsLowConfidenceSignals reports whether categorization provenance and
// confidence signals indicate an unconfirmed guess (or unassigned item)
// requiring human review under threshold, without inspecting CategoryID.
// Confirmed user/learned cache hits, deterministic rules, and user edits
// always return false. If threshold <= 0, LowConfidenceThreshold is used.
func IsLowConfidenceSignals(source, cacheSource string, confidence float64, confidenceUnknown, needsReview bool, threshold float64) bool {
	if threshold <= 0 {
		threshold = LowConfidenceThreshold
	}
	switch source {
	case SourceRule, SourceUser, SourceLearned:
		return false
	case SourceCache:
		if cacheSource != SourceLLM {
			return false // user, learned, or legacy untyped cache entry
		}
	case SourceNone:
		return true
	case SourceLLM:
		// evaluate below
	default:
		return false
	}
	return needsReview || confidenceUnknown || confidence < threshold
}

// IsLowConfidence reports whether a single categorization is an unconfirmed
// model guess (or unassigned item) that requires human review under threshold.
// Confirmed user/learned cache hits, deterministic rules, and user edits
// always return false. If threshold <= 0, LowConfidenceThreshold is used.
func IsLowConfidence(cat ItemCategorization, threshold float64) bool {
	if IsLowConfidenceSignals(cat.Source, cat.CacheSource, cat.Confidence, cat.ConfidenceUnknown, cat.NeedsReview, threshold) {
		return true
	}
	return (cat.Source == SourceLLM || (cat.Source == SourceCache && cat.CacheSource == SourceLLM)) &&
		strings.TrimSpace(cat.CategoryID) == ""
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
	ItemName          string  `json:"item_name"`
	CategoryID        string  `json:"category_id"`
	CategoryName      string  `json:"category_name"`
	Confidence        float64 `json:"confidence"`
	ConfidenceUnknown bool    `json:"confidence_unknown,omitempty"`
	NeedsReview       bool    `json:"needs_review,omitempty"`
	Source            string  `json:"source,omitempty"`
	CacheSource       string  `json:"cache_source,omitempty"`
}

// CategorizationResult contains all categorization results
type CategorizationResult struct {
	Categorizations []ItemCategorization `json:"categorizations"`
}

// CachedEntry captures a cached category mapping along with provenance and
// confidence so unconfirmed model guesses do not masquerade as confirmed hits.
type CachedEntry struct {
	CategoryID    string
	Source        string
	Confidence    float64
	HasConfidence bool
}

// Cache stores category mappings keyed by normalized item name, preserving
// entry source ("user", "learned", "llm") and model confidence.
type Cache interface {
	// GetEntry returns the entry stored under key.
	GetEntry(key string) (CachedEntry, bool)
	// SetEntry records an LLM categorization and its confidence. It must not
	// overwrite an existing user or learned entry.
	SetEntry(key, itemName, categoryID, categoryName, model string, confidence float64)
	// ReplaceStaleEntry overwrites an entry whose Monarch category was deleted
	// or disabled, including a user or learned one, with an active LLM
	// categorization so the stale ID stops forcing LLM calls.
	ReplaceStaleEntry(key, itemName, categoryID, categoryName, model string, confidence float64)
}

// DefaultMaxBatchSize bounds how many uncached items are sent in a single chat
// request to avoid output token truncation and index-alignment drift on large orders.
const DefaultMaxBatchSize = 25

// Categorizer handles item categorization using a pluggable Backend.
type Categorizer struct {
	backend             Backend
	cache               Cache
	Model               string
	promptHints         []string
	rules               []Rule
	maxBatchSize        int
	examples            []Example
	examplesSet         bool
	exampleProvider     ExampleProvider
	maxFewShotExamples  int
	reviewThreshold     float64
	allowExplicitReview *bool
}

// NewCategorizerWithBackend creates a Categorizer backed by any domain Backend.
// Nil-safe on construction; CategorizeItems returns an error only if uncached
// items require backend classification when backend is nil.
func NewCategorizerWithBackend(backend Backend, cache Cache) *Categorizer {
	model := ""
	if backend != nil {
		model = backend.Info().Model
	}
	return &Categorizer{
		backend:            backend,
		cache:              cache,
		Model:              model,
		maxBatchSize:       0,
		maxFewShotExamples: DefaultMaxFewShotExamples,
	}
}

// NewCategorizer creates a Categorizer wrapping a ChatClient in ChatBackend.
func NewCategorizer(client ChatClient, cache Cache, model string) *Categorizer {
	if strings.TrimSpace(model) == "" {
		model = DefaultModel
	}
	if client == nil {
		return &Categorizer{
			cache:              cache,
			Model:              model,
			maxBatchSize:       0,
			maxFewShotExamples: DefaultMaxFewShotExamples,
		}
	}
	return NewCategorizerWithBackend(NewChatBackend(client, model), cache)
}

// WithCache returns a shallow copy of c using cache while preserving its
// backend, rules, prompt hints, examples, and review settings without mutating c.
func (c *Categorizer) WithCache(cache Cache) *Categorizer {
	if c == nil {
		return nil
	}
	cp := *c
	cp.cache = cache
	cp.promptHints = slices.Clone(c.promptHints)
	cp.rules = slices.Clone(c.rules)
	cp.examples = slices.Clone(c.examples)
	if c.allowExplicitReview != nil {
		v := *c.allowExplicitReview
		cp.allowExplicitReview = &v
	}
	return &cp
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

// SetMaxBatchSize sets the maximum number of uncached items sent per backend
// request. Non-positive values reset to 0 so the backend chooses its optimal chunk size.
func (c *Categorizer) SetMaxBatchSize(n int) {
	if n <= 0 {
		c.maxBatchSize = 0
		return
	}
	c.maxBatchSize = n
}

// ResolveReviewThreshold returns the effective low-confidence review threshold:
// explicit valid override in (0, 1] > valid backend default in (0, 1] >
// LowConfidenceThreshold. backendDefault is only evaluated when no valid
// override is supplied.
func ResolveReviewThreshold(override *float64, backendDefault func() float64) float64 {
	if override != nil && isValidThreshold(*override) {
		return *override
	}
	if backendDefault != nil {
		if dt := backendDefault(); isValidThreshold(dt) {
			return dt
		}
	}
	return LowConfidenceThreshold
}

func isValidThreshold(v float64) bool {
	return v > 0 && v <= 1 && !math.IsNaN(v) && !math.IsInf(v, 0)
}

// SetReviewThreshold overrides the confidence threshold below which items are
// flagged for human review. Values outside (0, 1] (or non-finite) clear the override.
func (c *Categorizer) SetReviewThreshold(t float64) {
	if !isValidThreshold(t) {
		c.reviewThreshold = 0
		return
	}
	c.reviewThreshold = t
}

// ReviewThreshold returns the effective review confidence threshold:
// explicit override > backend DefaultReviewThreshold > LowConfidenceThreshold.
func (c *Categorizer) ReviewThreshold() float64 {
	if c == nil {
		return ResolveReviewThreshold(nil, nil)
	}
	var override *float64
	if c.reviewThreshold > 0 {
		v := c.reviewThreshold
		override = &v
	}
	return ResolveReviewThreshold(override, func() float64 {
		if c.backend != nil {
			return c.backend.Info().DefaultReviewThreshold
		}
		return 0
	})
}

// SetAllowExplicitReview overrides whether the backend may return NeedsReview
// via an explicit abstain/review option.
func (c *Categorizer) SetAllowExplicitReview(allow bool) {
	c.allowExplicitReview = &allow
}

// AllowExplicitReview reports whether explicit review abstention is enabled:
// explicit override > backend DefaultExplicitReview > false.
func (c *Categorizer) AllowExplicitReview() bool {
	if c != nil && c.allowExplicitReview != nil {
		return *c.allowExplicitReview
	}
	if c != nil && c.backend != nil {
		return c.backend.Info().DefaultExplicitReview
	}
	return false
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
	legacyFallbacks := make(map[int]ItemCategorization)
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
			if entry, found := c.cache.GetEntry(normalizedName); found {
				if cat, exists := categoryByID[entry.CategoryID]; exists {
					cached := cachedItemCategorization(item.Name, cat, entry)
					if !isUnscoredLLMCacheEntry(entry) || !c.canRescoreLegacyCache() {
						result.Categorizations[i] = cached
						continue
					}
					legacyFallbacks[i] = cached
				} else {
					staleIndices[i] = true
				}
			}
		}

		uncachedItems = append(uncachedItems, item)
		uncachedIndices = append(uncachedIndices, i)
	}

	// If all items were resolved without the backend, return early.
	if len(uncachedItems) == 0 {
		return result, nil
	}

	if c.backend == nil {
		return nil, fmt.Errorf("LLM categorization failed: no categorization backend configured")
	}

	info := c.backend.Info()
	var exampleCandidates []Example
	if info.UsesExamples && c.maxFewShotExamples > 0 {
		exampleCandidates = c.resolveExampleCandidates()
	}

	resp, err := c.backend.Classify(ctx, ClassifyRequest{
		Items:               uncachedItems,
		Categories:          categories,
		PromptHints:         c.promptHints,
		ExampleCandidates:   exampleCandidates,
		MaxFewShotExamples:  c.maxFewShotExamples,
		AllowExplicitReview: c.AllowExplicitReview(),
		MaxBatchSize:        c.maxBatchSize,
	})
	if err != nil || resp == nil {
		if len(legacyFallbacks) == len(uncachedIndices) {
			for _, origIdx := range uncachedIndices {
				result.Categorizations[origIdx] = legacyFallbacks[origIdx]
			}
			return result, nil
		}
		if err != nil {
			return nil, fmt.Errorf("LLM categorization failed: %w", err)
		}
		return nil, fmt.Errorf("LLM categorization failed: no response from backend")
	}

	cacheModel := strings.TrimSpace(resp.Model)
	if cacheModel == "" {
		cacheModel = info.Model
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

	for j, origIdx := range uncachedIndices {
		origItem := items[origIdx]
		if j >= len(resp.Decisions) {
			if fallback, ok := legacyFallbacks[origIdx]; ok {
				result.Categorizations[origIdx] = fallback
				continue
			}
			result.Categorizations[origIdx] = ItemCategorization{
				ItemName:    origItem.Name,
				Source:      SourceLLM,
				NeedsReview: true,
			}
			continue
		}

		dec := resp.Decisions[j]
		src := strings.TrimSpace(dec.Source)
		if src == "" {
			src = SourceLLM
		}

		if src == SourceNone && strings.TrimSpace(dec.CategoryID) == "" && strings.TrimSpace(dec.CategoryName) == "" {
			if fallback, ok := legacyFallbacks[origIdx]; ok {
				result.Categorizations[origIdx] = fallback
				continue
			}
			result.Categorizations[origIdx] = ItemCategorization{
				ItemName:    origItem.Name,
				Source:      SourceNone,
				NeedsReview: true,
			}
			continue
		}

		cat := ItemCategorization{
			ItemName:     origItem.Name,
			CategoryID:   dec.CategoryID,
			CategoryName: dec.CategoryName,
			Confidence:   dec.Confidence,
			NeedsReview:  dec.NeedsReview,
			Source:       src,
		}

		// Validate category ID against active Monarch categories; recover by name if needed.
		if matched, ok := categoryByID[cat.CategoryID]; ok {
			cat.CategoryID = matched.ID
			cat.CategoryName = matched.Name
		} else if matched, ok := categoryByName[strings.ToLower(strings.TrimSpace(cat.CategoryName))]; ok {
			cat.CategoryID = matched.ID
			cat.CategoryName = matched.Name
		} else if fallback, ok := legacyFallbacks[origIdx]; ok {
			// Optional legacy rescore returned no usable category; keep the cached category.
			result.Categorizations[origIdx] = fallback
			continue
		} else {
			// No valid match — zero out the ID and confidence so callers know
			// to skip category update and -review-low flags the item.
			cat.CategoryID = ""
			cat.CategoryName = ""
			cat.Confidence = 0
		}

		// Never write unassigned items, explicit-review abstentions, or SourceNone to cache.
		if cat.CategoryID != "" && !cat.NeedsReview && cat.Source != SourceNone && c.cache != nil {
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

	if c.cache != nil {
		for _, w := range pendingWrites {
			if w.stale {
				c.cache.ReplaceStaleEntry(w.normalizedName, w.itemName, w.categoryID, w.categoryName, cacheModel, w.confidence)
				continue
			}
			c.cache.SetEntry(w.normalizedName, w.itemName, w.categoryID, w.categoryName, cacheModel, w.confidence)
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
			out.ConfidenceUnknown = true
		}
	}
	return out
}

func isUnscoredLLMCacheEntry(entry CachedEntry) bool {
	if entry.HasConfidence {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(entry.Source)) {
	case "", SourceUser, SourceLearned:
		return false
	default:
		return true
	}
}

func (c *Categorizer) canRescoreLegacyCache() bool {
	if c.backend == nil {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(c.backend.Info().Provider), "rules-only")
}

// ClampFiniteConfidence clamps finite confidence scores into [0, 1],
// returning (0, false) for NaN or +/-Inf.
func ClampFiniteConfidence(conf float64) (float64, bool) {
	if math.IsNaN(conf) || math.IsInf(conf, 0) {
		return 0, false
	}
	return clampConfidence(conf), true
}

func clampConfidence(conf float64) float64 {
	if math.IsNaN(conf) || conf < 0 {
		return 0
	}
	if math.IsInf(conf, 1) || conf > 1 {
		return 1
	}
	return conf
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

// normalizeItemName normalizes an item name for cache key
func (c *Categorizer) normalizeItemName(name string) string {
	return NormalizeItemName(name)
}
