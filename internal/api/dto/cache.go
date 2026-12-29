package dto

// CacheEntryResponse represents one cached item-to-category mapping returned by GET /api/cache.
type CacheEntryResponse struct {
	CacheKey     string   `json:"cache_key"`
	ItemName     string   `json:"item_name"`
	CategoryID   string   `json:"category_id"`
	CategoryName string   `json:"category_name"`
	Source       string   `json:"source"`
	Confidence   *float64 `json:"confidence,omitempty"`
	NeedsReview  bool     `json:"needs_review"`
	Model        string   `json:"model,omitempty"`
	HitCount     int      `json:"hit_count"`
	CreatedAt    string   `json:"created_at"`
	UpdatedAt    string   `json:"updated_at"`
	LastUsedAt   string   `json:"last_used_at"`
}

// CacheListResponse is returned by GET /api/cache.
type CacheListResponse struct {
	Entries     []CacheEntryResponse `json:"entries"`
	Count       int                  `json:"count"`
	Query       string               `json:"query,omitempty"`
	Source      string               `json:"source,omitempty"`
	NeedsReview *bool                `json:"needs_review,omitempty"`
}

// CacheUpsertRequest is the request body for PUT /api/cache.
type CacheUpsertRequest struct {
	CacheKey     string `json:"cache_key,omitempty"`
	ItemName     string `json:"item_name,omitempty"`
	CategoryID   string `json:"category_id"`
	CategoryName string `json:"category_name"`
}

// CacheUpsertResponse is returned by PUT /api/cache.
type CacheUpsertResponse struct {
	Entry CacheEntryResponse `json:"entry"`
}

// CacheDeleteResponse is returned by DELETE /api/cache.
type CacheDeleteResponse struct {
	Deleted int64  `json:"deleted"`
	Key     string `json:"key,omitempty"`
	Pattern string `json:"pattern,omitempty"`
}

// CacheClearResponse is returned by POST /api/cache/clear.
type CacheClearResponse struct {
	Cleared int64 `json:"cleared"`
}

// SuggestedRuleResponse represents a candidate deterministic categorization rule
// returned by GET /api/cache/suggest-rules.
type SuggestedRuleResponse struct {
	Exact      string   `json:"exact,omitempty"`
	Contains   string   `json:"contains,omitempty"`
	Category   string   `json:"category"`
	TotalHits  int      `json:"total_hits"`
	MatchCount int      `json:"match_count"`
	Sources    []string `json:"sources"`
	Examples   []string `json:"examples"`
}

// CacheSuggestRulesResponse is returned by GET /api/cache/suggest-rules.
type CacheSuggestRulesResponse struct {
	Suggestions []SuggestedRuleResponse `json:"suggestions"`
	Count       int                     `json:"count"`
	MinHits     int                     `json:"min_hits"`
	Limit       int                     `json:"limit"`
}
