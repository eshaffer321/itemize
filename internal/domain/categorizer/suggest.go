package categorizer

import (
	"sort"
	"strings"
	"unicode"
)

const (
	// DefaultSuggestMinHits is the minimum cache hit count required before a
	// single ungrouped user/learned item is suggested as an `exact` rule.
	DefaultSuggestMinHits = 2

	// DefaultSuggestLimit is the default maximum number of suggested rules.
	DefaultSuggestLimit = 25

	minSuggestPhraseLen = 4
)

// CacheEntrySnapshot is a pure domain view of a cached item mapping used for
// suggesting deterministic rules.
type CacheEntrySnapshot struct {
	ItemName     string
	CategoryID   string
	CategoryName string
	Source       string
	HitCount     int
}

// SuggestRulesOptions configures rule suggestion behavior.
type SuggestRulesOptions struct {
	MinHits       int
	Limit         int
	ExistingRules []Rule
}

// SuggestedRule represents a candidate deterministic rule derived from
// confirmed (user/learned) cache entries.
type SuggestedRule struct {
	Exact      string
	Contains   string
	Category   string
	TotalHits  int
	MatchCount int
	Sources    []string
	Examples   []string
}

type confirmedRecord struct {
	normName  string
	itemName  string
	catKey    string
	catName   string
	source    string
	sourcePri int
	hitCount  int
}

// SuggestRules inspects confirmed (user/learned) cache entries and proposes
// deterministic `contains` (multi-item shared phrases) and `exact` rules that
// do not conflict with any other category in allEntries or duplicate
// ExistingRules.
func SuggestRules(confirmed []CacheEntrySnapshot, allEntries []CacheEntrySnapshot, opts SuggestRulesOptions) []SuggestedRule {
	minHits := opts.MinHits
	if minHits <= 0 {
		minHits = DefaultSuggestMinHits
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultSuggestLimit
	}

	// Build conflict map across all entries (confirmed entries outrank llm entries).
	type conflictEntry struct {
		catKey    string
		sourcePri int
		hitCount  int
	}
	conflictMap := make(map[string]conflictEntry, len(allEntries)+len(confirmed))
	recordConflict := func(e CacheEntrySnapshot) {
		normName := NormalizeItemName(e.ItemName)
		catKey := strings.ToLower(strings.TrimSpace(e.CategoryName))
		if normName == "" || catKey == "" {
			return
		}
		pri := exampleSourcePriority(e.Source)
		if existing, exists := conflictMap[normName]; exists {
			if existing.sourcePri > pri {
				return
			}
			if existing.sourcePri == pri && existing.hitCount >= e.HitCount {
				return
			}
		}
		conflictMap[normName] = conflictEntry{
			catKey:    catKey,
			sourcePri: pri,
			hitCount:  e.HitCount,
		}
	}
	for _, e := range allEntries {
		recordConflict(e)
	}
	for _, e := range confirmed {
		recordConflict(e)
	}

	// Deduplicate and filter confirmed entries.
	dedupConfirmed := make(map[string]confirmedRecord, len(confirmed))
	for _, e := range confirmed {
		pri := exampleSourcePriority(e.Source)
		if pri == 0 {
			continue
		}
		trimmedName := strings.TrimSpace(e.ItemName)
		trimmedCat := strings.TrimSpace(e.CategoryName)
		if trimmedName == "" || trimmedCat == "" {
			continue
		}
		normName := NormalizeItemName(trimmedName)
		if _, covered := FindRule(opts.ExistingRules, Item{Name: trimmedName}); covered {
			continue
		}
		rec := confirmedRecord{
			normName:  normName,
			itemName:  trimmedName,
			catKey:    strings.ToLower(trimmedCat),
			catName:   trimmedCat,
			source:    strings.ToLower(strings.TrimSpace(e.Source)),
			sourcePri: pri,
			hitCount:  e.HitCount,
		}
		if existing, exists := dedupConfirmed[normName]; exists {
			if existing.sourcePri > rec.sourcePri {
				continue
			}
			if existing.sourcePri == rec.sourcePri && existing.hitCount >= rec.hitCount {
				continue
			}
		}
		dedupConfirmed[normName] = rec
	}

	if len(dedupConfirmed) == 0 {
		return nil
	}

	// Group confirmed records by canonical category key.
	byCat := make(map[string][]confirmedRecord)
	for _, rec := range dedupConfirmed {
		byCat[rec.catKey] = append(byCat[rec.catKey], rec)
	}

	catKeys := make([]string, 0, len(byCat))
	for k := range byCat {
		catKeys = append(catKeys, k)
	}
	sort.Strings(catKeys)

	var suggestions []SuggestedRule

	for _, catKey := range catKeys {
		recs := byCat[catKey]
		sort.Slice(recs, func(i, j int) bool {
			if recs[i].sourcePri != recs[j].sourcePri {
				return recs[i].sourcePri > recs[j].sourcePri
			}
			if recs[i].hitCount != recs[j].hitCount {
				return recs[i].hitCount > recs[j].hitCount
			}
			return recs[i].normName < recs[j].normName
		})
		displayCat := recs[0].catName

		covered := make([]bool, len(recs))

		// Phase 1: Multi-item `contains` rule suggestions via safe contiguous 2..4-word phrases.
		if len(recs) >= 2 {
			phraseSet := make(map[string]struct{})
			for _, rec := range recs {
				for _, p := range extractCandidatePhrases(rec.itemName) {
					phraseSet[p] = struct{}{}
				}
			}

			// Keep only phrases matching >= 2 confirmed entries in this category
			// and matching zero entries in any other category.
			var safePhrases []string
			for phrase := range phraseSet {
				matchCount := 0
				for _, rec := range recs {
					if strings.Contains(rec.normName, phrase) {
						matchCount++
					}
				}
				if matchCount < 2 {
					continue
				}
				hasConflict := false
				for itemKey, ce := range conflictMap {
					if ce.catKey != catKey && strings.Contains(itemKey, phrase) {
						hasConflict = true
						break
					}
				}
				if !hasConflict {
					safePhrases = append(safePhrases, phrase)
				}
			}

			for len(safePhrases) > 0 {
				bestPhrase := ""
				var bestIndices []int
				bestHits := -1

				for _, phrase := range safePhrases {
					var matchedIdx []int
					totalHits := 0
					for idx, rec := range recs {
						if covered[idx] {
							continue
						}
						if strings.Contains(rec.normName, phrase) {
							matchedIdx = append(matchedIdx, idx)
							totalHits += rec.hitCount
						}
					}
					if len(matchedIdx) < 2 {
						continue
					}
					if betterPhraseCandidate(phrase, len(matchedIdx), totalHits, bestPhrase, len(bestIndices), bestHits) {
						bestPhrase = phrase
						bestIndices = matchedIdx
						bestHits = totalHits
					}
				}

				if bestPhrase == "" {
					break
				}

				var examples []string
				sourceSet := make(map[string]struct{})
				for _, idx := range bestIndices {
					covered[idx] = true
					examples = append(examples, recs[idx].itemName)
					sourceSet[recs[idx].source] = struct{}{}
				}
				suggestions = append(suggestions, SuggestedRule{
					Contains:   bestPhrase,
					Category:   displayCat,
					TotalHits:  bestHits,
					MatchCount: len(bestIndices),
					Sources:    sortedSources(sourceSet),
					Examples:   examples,
				})
			}
		}

		// Phase 2: Single-item `exact` rules for remaining high-hit entries.
		for idx, rec := range recs {
			if covered[idx] || rec.hitCount < minHits {
				continue
			}
			suggestions = append(suggestions, SuggestedRule{
				Exact:      rec.itemName,
				Category:   displayCat,
				TotalHits:  rec.hitCount,
				MatchCount: 1,
				Sources:    []string{rec.source},
				Examples:   []string{rec.itemName},
			})
		}
	}

	sort.Slice(suggestions, func(i, j int) bool {
		a, b := suggestions[i], suggestions[j]
		if a.MatchCount != b.MatchCount {
			return a.MatchCount > b.MatchCount
		}
		if a.TotalHits != b.TotalHits {
			return a.TotalHits > b.TotalHits
		}
		ac := strings.ToLower(a.Category)
		bc := strings.ToLower(b.Category)
		if ac != bc {
			return ac < bc
		}
		ap := a.Contains
		if ap == "" {
			ap = a.Exact
		}
		bp := b.Contains
		if bp == "" {
			bp = b.Exact
		}
		return strings.ToLower(ap) < strings.ToLower(bp)
	})

	if len(suggestions) > limit {
		suggestions = suggestions[:limit]
	}
	return suggestions
}

func betterPhraseCandidate(phrase string, count, hits int, bestPhrase string, bestCount, bestHits int) bool {
	if bestPhrase == "" {
		return true
	}
	if count != bestCount {
		return count > bestCount
	}
	if len(phrase) != len(bestPhrase) {
		return len(phrase) > len(bestPhrase)
	}
	if hits != bestHits {
		return hits > bestHits
	}
	return phrase < bestPhrase
}

func extractCandidatePhrases(itemName string) []string {
	words := strings.FieldsFunc(strings.ToLower(itemName), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(words) < 2 {
		return nil
	}

	var phrases []string
	for n := 2; n <= 4; n++ {
		if len(words) < n {
			break
		}
		for i := 0; i <= len(words)-n; i++ {
			seg := words[i : i+n]
			meaningful := 0
			for _, w := range seg {
				if isMeaningfulToken(w) {
					meaningful++
				}
			}
			if meaningful < 2 {
				continue
			}
			phrase := strings.Join(seg, " ")
			if len([]rune(phrase)) < minSuggestPhraseLen {
				continue
			}
			phrases = append(phrases, phrase)
		}
	}
	return phrases
}

func sortedSources(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for src := range set {
		out = append(out, src)
	}
	sort.Slice(out, func(i, j int) bool {
		pi := exampleSourcePriority(out[i])
		pj := exampleSourcePriority(out[j])
		if pi != pj {
			return pi > pj
		}
		return out[i] < out[j]
	})
	return out
}
