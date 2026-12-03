package categorizer

import (
	"sort"
	"strings"
	"unicode"
)

const (
	// DefaultMaxFewShotExamples bounds how many confirmed user/learned cache
	// entries are injected into a single categorization LLM prompt.
	DefaultMaxFewShotExamples = 15

	// MaxFewShotExampleLimit is the hard upper bound for few-shot examples per prompt.
	MaxFewShotExampleLimit = 50

	maxExampleItemRunes = 120
)

// Example represents a confirmed item-to-category mapping (from user or learned
// provenance) that can be injected as a few-shot prompt example.
type Example struct {
	ItemName     string
	CategoryID   string
	CategoryName string
	Source       string
	HitCount     int
}

// ExampleProvider supplies confirmed examples to Categorizer dynamically.
type ExampleProvider interface {
	ListExamples() []Example
}

var retailStopwords = map[string]struct{}{
	"oz": {}, "lb": {}, "lbs": {}, "ct": {}, "pk": {},
	"pack": {}, "count": {}, "fl": {}, "ml": {}, "kg": {},
	"the": {}, "and": {}, "for": {}, "with": {}, "of": {},
}

func exampleSourcePriority(source string) int {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case SourceUser:
		return 2
	case SourceLearned:
		return 1
	default:
		return 0
	}
}

// sanitizeExampleItemName strips control characters/newlines, collapses
// whitespace runs, trims, and caps length at maxExampleItemRunes.
func sanitizeExampleItemName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	collapsed := strings.Join(strings.Fields(b.String()), " ")
	if collapsed == "" {
		return ""
	}
	runes := []rune(collapsed)
	if len(runes) > maxExampleItemRunes {
		return strings.TrimSpace(string(runes[:maxExampleItemRunes]))
	}
	return collapsed
}

func tokenizeMeaningful(parts ...string) map[string]struct{} {
	tokens := make(map[string]struct{})
	for _, part := range parts {
		words := strings.FieldsFunc(strings.ToLower(part), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		for _, w := range words {
			if !isMeaningfulToken(w) {
				continue
			}
			tokens[w] = struct{}{}
		}
	}
	return tokens
}

func isMeaningfulToken(w string) bool {
	if len([]rune(w)) < 2 || isAllDigits(w) {
		return false
	}
	if _, stop := retailStopwords[w]; stop {
		return false
	}
	return !isNumericUnitToken(w)
}

func isNumericUnitToken(w string) bool {
	i := 0
	for i < len(w) && w[i] >= '0' && w[i] <= '9' {
		i++
	}
	if i == 0 || i == len(w) {
		return false
	}
	_, isUnit := retailStopwords[w[i:]]
	return isUnit
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func tokenOverlap(a, b map[string]struct{}) (shared int, jaccard float64) {
	if len(a) == 0 || len(b) == 0 {
		return 0, 0
	}
	for tok := range a {
		if _, ok := b[tok]; ok {
			shared++
		}
	}
	if shared == 0 {
		return 0, 0
	}
	union := len(a) + len(b) - shared
	return shared, float64(shared) / float64(union)
}

// selectFewShotExamples validates, deduplicates, ranks, and caps candidate
// examples against active Monarch categories and the current item batch.
func selectFewShotExamples(batch []Item, categories []Category, candidates []Example, limit int) []Example {
	if limit <= 0 || len(candidates) == 0 || len(categories) == 0 {
		return nil
	}
	if limit > MaxFewShotExampleLimit {
		limit = MaxFewShotExampleLimit
	}

	categoryByID := make(map[string]Category, len(categories))
	categoryByName := make(map[string]Category, len(categories))
	for _, cat := range categories {
		categoryByID[cat.ID] = cat
		categoryByName[strings.ToLower(strings.TrimSpace(cat.Name))] = cat
	}

	// Validate and deduplicate candidates by normalized item name.
	type rankedCandidate struct {
		example   Example
		normName  string
		sourcePri int
		tokens    map[string]struct{}
		maxShared int
		maxJacc   float64
	}

	dedup := make(map[string]rankedCandidate, len(candidates))
	for _, cand := range candidates {
		pri := exampleSourcePriority(cand.Source)
		if pri == 0 {
			continue
		}
		cleanName := sanitizeExampleItemName(cand.ItemName)
		if cleanName == "" {
			continue
		}

		var resolved Category
		var ok bool
		trimmedID := strings.TrimSpace(cand.CategoryID)
		if trimmedID != "" {
			resolved, ok = categoryByID[trimmedID]
		} else {
			resolved, ok = categoryByName[strings.ToLower(strings.TrimSpace(cand.CategoryName))]
		}
		if !ok {
			continue
		}

		normKey := NormalizeItemName(cleanName)
		cleanSource := strings.ToLower(strings.TrimSpace(cand.Source))
		entry := rankedCandidate{
			example: Example{
				ItemName:     cleanName,
				CategoryID:   resolved.ID,
				CategoryName: resolved.Name,
				Source:       cleanSource,
				HitCount:     cand.HitCount,
			},
			normName:  normKey,
			sourcePri: pri,
		}

		if existing, exists := dedup[normKey]; exists {
			if existing.sourcePri > entry.sourcePri {
				continue
			}
			if existing.sourcePri == entry.sourcePri {
				if existing.example.HitCount > entry.example.HitCount {
					continue
				}
				if existing.example.HitCount == entry.example.HitCount && existing.example.CategoryID <= entry.example.CategoryID {
					continue
				}
			}
		}
		dedup[normKey] = entry
	}

	if len(dedup) == 0 {
		return nil
	}

	batchTokens := make([]map[string]struct{}, 0, len(batch))
	for _, item := range batch {
		toks := tokenizeMeaningful(item.Name, item.RetailerCategory)
		if len(toks) > 0 {
			batchTokens = append(batchTokens, toks)
		}
	}

	ranked := make([]rankedCandidate, 0, len(dedup))
	for _, cand := range dedup {
		if len(batchTokens) > 0 {
			cand.tokens = tokenizeMeaningful(cand.example.ItemName)
			for _, bt := range batchTokens {
				shared, jacc := tokenOverlap(cand.tokens, bt)
				if shared > cand.maxShared || (shared == cand.maxShared && jacc > cand.maxJacc) {
					cand.maxShared = shared
					cand.maxJacc = jacc
				}
			}
		}
		ranked = append(ranked, cand)
	}

	sort.Slice(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		aMatched := a.maxShared > 0
		bMatched := b.maxShared > 0
		if aMatched != bMatched {
			return aMatched
		}
		if a.maxShared != b.maxShared {
			return a.maxShared > b.maxShared
		}
		if a.maxJacc != b.maxJacc {
			return a.maxJacc > b.maxJacc
		}
		if a.sourcePri != b.sourcePri {
			return a.sourcePri > b.sourcePri
		}
		if a.example.HitCount != b.example.HitCount {
			return a.example.HitCount > b.example.HitCount
		}
		return a.normName < b.normName
	})

	if len(ranked) > limit {
		ranked = ranked[:limit]
	}

	selected := make([]Example, len(ranked))
	for i, rc := range ranked {
		selected[i] = rc.example
	}
	return selected
}
