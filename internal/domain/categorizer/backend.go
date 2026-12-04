package categorizer

import (
	"context"
	"strings"
)

// Categorization source labels describing how an item was categorized.
const (
	SourceRule  = "rule"
	SourceCache = "cache"
	SourceLLM   = "llm"
	// SourceUser marks a category the user chose interactively.
	SourceUser = "user"
	// SourceLearned marks a category learned from a manual Monarch correction.
	SourceLearned = "learned"
	// SourceNone marks an item left unassigned by a zero-LLM (rules-and-review) backend.
	SourceNone = "none"
)

// BackendInfo describes static capabilities and provenance of a categorization backend.
type BackendInfo struct {
	Provider               string  // e.g. "openai", "openai-decisions", "anthropic", "claude-cli", "jev", "clef", "rules-only"
	Model                  string  // concrete model ID for cache provenance & display ("" for rules-only)
	DefaultReviewThreshold float64 // 0 => fall back to LowConfidenceThreshold (0.75)
	UsesExamples           bool    // false => Categorizer skips loading confirmed examples from cache
	DefaultExplicitReview  bool    // true => backend enables an explicit abstain/review option by default
}

// ClassifyRequest carries pure domain inputs for uncached, non-rule items.
type ClassifyRequest struct {
	Items               []Item
	Categories          []Category
	PromptHints         []string
	ExampleCandidates   []Example // validated confirmed user/learned pool; chunking adapters rank via SelectFewShotExamples
	MaxFewShotExamples  int       // 0 => disabled
	AllowExplicitReview bool      // true => backend may return NeedsReview=true via explicit abstain/review choice
	MaxBatchSize        int       // 0 => backend chooses its own optimal chunk size
}

// ItemDecision is a single backend classification aligned 1:1 with ClassifyRequest.Items.
type ItemDecision struct {
	CategoryID   string // "" when abstained or unassigned
	CategoryName string
	Confidence   float64 // [0, 1]
	NeedsReview  bool    // explicit abstain (Decisions/Chat) or unassigned (rules-only)
	Source       string  // optional override (e.g. SourceNone); empty defaults to SourceLLM
}

// Usage captures provider token/call telemetry across all adapter chunks.
type Usage struct {
	InputTokens       int
	CachedInputTokens int
	OutputTokens      int
	APICalls          int
}

// ClassifyResponse holds 1:1 aligned decisions for ClassifyRequest.Items.
type ClassifyResponse struct {
	Decisions []ItemDecision
	Usage     Usage
	Model     string // optional concrete model reported by backend response
}

// Backend is the single pure domain port implemented by all categorization providers.
type Backend interface {
	Info() BackendInfo
	Classify(ctx context.Context, req ClassifyRequest) (*ClassifyResponse, error)
}

// RetailerName extracts the first non-empty Item.Provider from items.
func RetailerName(items []Item) string {
	for _, it := range items {
		if p := strings.TrimSpace(it.Provider); p != "" {
			return p
		}
	}
	return ""
}
