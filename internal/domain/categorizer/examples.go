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

// sanitizeExampleItemName strips control characters/newlines and collapses
// whitespace runs while preserving the full name for deduplication and scoring.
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
	return strings.Join(strings.Fields(b.String()), " ")
}

func truncateExampleDisplayName(name string, maxRunes int) string {
	runes := []rune(name)
	if len(runes) <= maxRunes {
		return name
	}
	return strings.TrimSpace(string(runes[:maxRunes]))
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

// SelectFewShotExamples validates, deduplicates, ranks, and caps candidate
// examples against active Monarch categories and the current item batch.
func SelectFewShotExamples(batch []Item, categories []Category, candidates []Example, limit int) []Example {
	return selectFewShotExamples(batch, categories, candidates, limit)
}

// ShortlistCategories picks up to maxChoices candidate categories for item using
// lightweight lexical matching against category names, group names, retailer
// hints, and confirmed examples. It operates strictly on real Monarch categories
// and enforces a floor of min(len(categories), 2) choices when maxChoices > 0.
func ShortlistCategories(item Item, categories []Category, examples []Example, maxChoices int) (shortlisted []Category, truncated bool) {
	if len(categories) == 0 {
		return nil, false
	}
	if maxChoices <= 0 || maxChoices >= len(categories) {
		out := append([]Category(nil), categories...)
		return out, false
	}

	limit := maxChoices
	if floor := min(len(categories), 2); limit < floor {
		limit = floor
	}

	queryTokens := tokenizeMeaningful(item.Name, item.RetailerCategory)
	exampleBoost := make(map[string]int)
	if len(queryTokens) > 0 {
		for _, ex := range examples {
			if strings.TrimSpace(ex.CategoryID) == "" {
				continue
			}
			exTokens := tokenizeMeaningful(ex.ItemName)
			shared, _ := tokenOverlap(queryTokens, exTokens)
			if shared > 0 {
				exampleBoost[ex.CategoryID] += shared * 3
			}
		}
	}

	type scoredCat struct {
		cat   Category
		score int
		idx   int
	}
	scored := make([]scoredCat, len(categories))
	for i, c := range categories {
		s := exampleBoost[c.ID]
		catTokens := tokenizeMeaningful(c.Name, c.GroupName)
		for qt := range queryTokens {
			for ct := range catTokens {
				if qt == ct {
					s += 4
				} else if len(qt) >= 3 && len(ct) >= 3 && (strings.Contains(ct, qt) || strings.Contains(qt, ct)) {
					s += 2
				}
			}
		}
		switch strings.ToLower(strings.TrimSpace(c.Name)) {
		case "groceries", "household supplies", "personal care", "health & wellness", "home improvement", "shopping":
			s++
		}
		scored[i] = scoredCat{cat: c, score: s, idx: i}
	}

	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].idx < scored[j].idx
	})

	out := make([]Category, 0, limit)
	for i := 0; i < limit && i < len(scored); i++ {
		out = append(out, scored[i].cat)
	}
	return out, len(out) < len(categories)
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
	ambiguousNames := make(map[string]bool)
	for _, cat := range categories {
		categoryByID[cat.ID] = cat
		normCat := strings.ToLower(strings.TrimSpace(cat.Name))
		if existing, exists := categoryByName[normCat]; exists && existing.ID != cat.ID {
			ambiguousNames[normCat] = true
			continue
		}
		categoryByName[normCat] = cat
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
			normCat := strings.ToLower(strings.TrimSpace(cand.CategoryName))
			if !ambiguousNames[normCat] {
				resolved, ok = categoryByName[normCat]
			}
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

	selected := make([]Example, 0, min(limit, len(ranked)))
	seenDisplay := make(map[string]struct{}, min(limit, len(ranked)))
	for _, rc := range ranked {
		ex := rc.example
		ex.ItemName = truncateExampleDisplayName(ex.ItemName, maxExampleItemRunes)
		displayKey := NormalizeItemName(ex.ItemName)
		if _, dup := seenDisplay[displayKey]; dup {
			continue
		}
		seenDisplay[displayKey] = struct{}{}
		selected = append(selected, ex)
		if len(selected) >= limit {
			break
		}
	}
	return selected
}
