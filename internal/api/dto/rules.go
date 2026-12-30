package dto

// RuleMatchType identifies how a deterministic categorization rule matches item names.
type RuleMatchType string

const (
	RuleMatchTypeExact    RuleMatchType = "exact"
	RuleMatchTypeContains RuleMatchType = "contains"
	RuleMatchTypeRegex    RuleMatchType = "regex"
)

// RuleItemResponse represents one configured categorization rule in evaluation order.
type RuleItemResponse struct {
	Index     int           `json:"index"`
	MatchType RuleMatchType `json:"match_type"`
	Pattern   string        `json:"pattern"`
	Provider  string        `json:"provider,omitempty"`
	Category  string        `json:"category"`
}

// RulesCountResponse summarizes configured categorization rules by match type.
type RulesCountResponse struct {
	Total    int `json:"total"`
	Exact    int `json:"exact"`
	Contains int `json:"contains"`
	Regex    int `json:"regex"`
}

// RulesListResponse is returned by GET /api/rules.
// Host filesystem paths are intentionally omitted.
type RulesListResponse struct {
	Rules  []RuleItemResponse `json:"rules"`
	Counts RulesCountResponse `json:"counts"`
	Valid  bool               `json:"valid"`
	Error  string             `json:"error,omitempty"`
}

// AcceptRuleRequest is the request body for POST /api/rules.
type AcceptRuleRequest struct {
	Exact    string `json:"exact,omitempty"`
	Contains string `json:"contains,omitempty"`
	Provider string `json:"provider,omitempty"`
	Category string `json:"category"`
}

// AcceptRuleResponse is returned by POST /api/rules (201 Created).
type AcceptRuleResponse struct {
	Rule   RuleItemResponse   `json:"rule"`
	Counts RulesCountResponse `json:"counts"`
}
