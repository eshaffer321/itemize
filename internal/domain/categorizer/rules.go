package categorizer

import (
	"fmt"
	"regexp"
	"strings"
)

// RuleSpec describes a user-configured deterministic item-to-category rule.
// Exactly one of Exact, Contains, or Regex must be non-empty.
type RuleSpec struct {
	Exact    string
	Contains string
	Regex    string
	Provider string // Optional retailer filter (case-insensitive, e.g. "costco")
	Category string // Target Monarch category name (case-insensitive)
}

// Rule is a validated, compiled categorization rule.
type Rule struct {
	exact    string
	contains string
	regex    *regexp.Regexp
	provider string
	category string
}

// CompileRules validates and compiles user rule specs in order.
func CompileRules(specs []RuleSpec) ([]Rule, error) {
	if len(specs) == 0 {
		return nil, nil
	}

	rules := make([]Rule, 0, len(specs))
	for i, spec := range specs {
		category := strings.TrimSpace(spec.Category)
		if category == "" {
			return nil, fmt.Errorf("rule %d: category is required", i+1)
		}

		exact := strings.TrimSpace(spec.Exact)
		contains := strings.TrimSpace(spec.Contains)
		regexPattern := strings.TrimSpace(spec.Regex)

		matchCount := 0
		if exact != "" {
			matchCount++
		}
		if contains != "" {
			matchCount++
		}
		if regexPattern != "" {
			matchCount++
		}
		if matchCount == 0 {
			return nil, fmt.Errorf("rule %d: must specify one of exact, contains, or regex", i+1)
		}
		if matchCount > 1 {
			return nil, fmt.Errorf("rule %d: specify only one of exact, contains, or regex", i+1)
		}

		rule := Rule{
			exact:    strings.ToLower(exact),
			contains: strings.ToLower(contains),
			provider: strings.ToLower(strings.TrimSpace(spec.Provider)),
			category: strings.ToLower(category),
		}
		if regexPattern != "" {
			compiled, err := regexp.Compile(regexPattern)
			if err != nil {
				return nil, fmt.Errorf("rule %d: invalid regex %q: %w", i+1, regexPattern, err)
			}
			rule.regex = compiled
		}
		rules = append(rules, rule)
	}

	return rules, nil
}

// Matches reports whether this rule matches item.
func (r Rule) Matches(item Item) bool {
	if r.provider != "" {
		if strings.ToLower(strings.TrimSpace(item.Provider)) != r.provider {
			return false
		}
	}

	normalized := strings.ToLower(strings.TrimSpace(item.Name))
	switch {
	case r.exact != "":
		return normalized == r.exact
	case r.contains != "":
		return strings.Contains(normalized, r.contains)
	case r.regex != nil:
		return r.regex.MatchString(item.Name)
	default:
		return false
	}
}

// matchRule finds the first rule matching item whose target category exists in
// Monarch's active categories.
func matchRule(rules []Rule, item Item, categoryByName map[string]Category) (Category, bool) {
	for _, rule := range rules {
		if !rule.Matches(item) {
			continue
		}
		if cat, ok := categoryByName[rule.category]; ok {
			return cat, true
		}
	}
	return Category{}, false
}

// FindRule returns the first rule matching item regardless of whether its
// target category currently exists, plus the rule's (lower-cased) category
// name. It lets callers warn when a rule will override a cached category.
func FindRule(rules []Rule, item Item) (categoryName string, ok bool) {
	for _, rule := range rules {
		if rule.Matches(item) {
			return rule.category, true
		}
	}
	return "", false
}
