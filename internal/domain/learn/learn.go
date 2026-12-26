// Package learn detects manual category corrections made in Monarch after
// itemize wrote a transaction, so they can be fed back into the categorizer
// cache. It is pure: callers supply the recorded order, the current Monarch
// state and the eligible categories; no storage, network, clock or logging.
package learn

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
)

// SkipReason explains why an order or item produced no proposal.
type SkipReason string

// Skip reasons. The first group is produced by Detect; the rest are applied by
// the application layer (cache/config aware) but live here so there is one enum.
const (
	SkipTransactionDeleted SkipReason = "transaction_deleted"
	SkipPending            SkipReason = "pending"
	SkipCategoryExcluded   SkipReason = "category_excluded"
	SkipAmbiguousResplit   SkipReason = "ambiguous_resplit"
	SkipMultiItem          SkipReason = "multi_item_single_category"
	SkipUnchanged          SkipReason = "unchanged"
	SkipNoBaseline         SkipReason = "no_recorded_category"
	SkipFetchFailed        SkipReason = "fetch_failed"

	SkipRuleConflict        SkipReason = "rule_conflict"
	SkipAlreadyLearned      SkipReason = "already_learned"
	SkipManualOverride      SkipReason = "manual_override_exists"
	SkipConflictingEvidence SkipReason = "conflicting_evidence"
)

// amountTolerance is the largest amount difference still treated as equal.
// amountEpsilon absorbs IEEE-754 float64 representation error at the tolerance
// boundary (for example, math.Abs(103.28-103.27) == 0.010000000000005116 > 0.01).
const (
	amountTolerance = 0.01
	amountEpsilon   = 0.0000001
)

// Category is an eligible (expense) Monarch category.
type Category struct {
	ID   string
	Name string
}

// RecordItem is an item recorded for an order.
type RecordItem struct {
	Name string
}

// RecordSplit is a split itemize recorded for an order.
type RecordSplit struct {
	CategoryID   string
	CategoryName string
	Amount       float64
	Notes        string
	Items        []RecordItem // authoritative items when populated; legacy records fall back to Notes
}

// Record is what itemize recorded when it processed an order.
type Record struct {
	OrderID      string
	Provider     string
	ProcessedAt  time.Time
	CategoryID   string // single-category orders
	CategoryName string
	Items        []RecordItem
	Splits       []RecordSplit
}

// Transaction is the current state of the Monarch transaction.
type Transaction struct {
	ID           string
	Amount       float64
	Pending      bool
	HasSplits    bool
	CategoryID   string
	CategoryName string
}

// CurrentSplit is a split currently on the Monarch transaction.
type CurrentSplit struct {
	CategoryID string
	Amount     float64
	Notes      string
}

// Options tunes detection.
type Options struct {
	// IncludeMultiItem also learns when a whole multi-item group changed
	// category. By default that is skipped: it does not prove per-item intent.
	IncludeMultiItem bool
}

// Proposal is a learned item-to-category mapping.
type Proposal struct {
	ItemName        string
	CacheKey        string
	OldCategoryID   string
	OldCategoryName string
	NewCategoryID   string
	NewCategoryName string
	OrderID         string
	Provider        string
	ProcessedAt     time.Time
}

// Skip records an order (and optionally item) that produced no proposal.
type Skip struct {
	OrderID  string
	Provider string
	ItemName string
	Reason   SkipReason
	Detail   string
}

// NormalizeKey is the cache key for an item name. It must stay identical to
// categorizer.NormalizeItemName (asserted in the application layer tests).
func NormalizeKey(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// Detect compares a recorded order with the current Monarch state. tx == nil
// means the transaction no longer exists. cats are the eligible categories.
func Detect(rec Record, tx *Transaction, splits []CurrentSplit, cats []Category, opts Options) ([]Proposal, []Skip) {
	skip := func(reason SkipReason, detail string) ([]Proposal, []Skip) {
		return nil, []Skip{{OrderID: rec.OrderID, Provider: rec.Provider, Reason: reason, Detail: detail}}
	}

	if tx == nil {
		return skip(SkipTransactionDeleted, "transaction no longer exists in Monarch")
	}
	if tx.Pending {
		return skip(SkipPending, "transaction is still pending")
	}

	byID := make(map[string]Category, len(cats))
	for _, c := range cats {
		byID[c.ID] = c
	}

	if len(rec.Splits) == 0 {
		return detectSingle(rec, tx, byID, opts)
	}
	return detectSplit(rec, tx, splits, byID, opts)
}

func detectSingle(rec Record, tx *Transaction, cats map[string]Category, opts Options) ([]Proposal, []Skip) {
	whole := func(reason SkipReason, detail string) ([]Proposal, []Skip) {
		return nil, []Skip{{OrderID: rec.OrderID, Provider: rec.Provider, Reason: reason, Detail: detail}}
	}
	if tx.HasSplits {
		return whole(SkipAmbiguousResplit, "transaction was split in Monarch but itemize recorded a single category")
	}
	if rec.CategoryID == "" {
		return whole(SkipNoBaseline, "no category recorded for this order")
	}
	if tx.CategoryID == rec.CategoryID {
		return whole(SkipUnchanged, "category matches what itemize wrote")
	}
	newCat, ok := cats[tx.CategoryID]
	if !ok {
		return whole(SkipCategoryExcluded, "new category is not an eligible expense category")
	}
	names := uniqueNames(rec.Items)
	if len(names) == 0 {
		return whole(SkipNoBaseline, "no items recorded for this order")
	}
	if len(names) > 1 && !opts.IncludeMultiItem {
		return whole(SkipMultiItem, "whole-order recategorization of a multi-item order")
	}
	oldName := firstNonEmpty(rec.CategoryName, cats[rec.CategoryID].Name, rec.CategoryID)
	return proposals(rec, names, rec.CategoryID, oldName, newCat), nil
}

func detectSplit(rec Record, tx *Transaction, current []CurrentSplit, cats map[string]Category, opts Options) ([]Proposal, []Skip) {
	ambiguous := func(detail string) ([]Proposal, []Skip) {
		return nil, []Skip{{OrderID: rec.OrderID, Provider: rec.Provider, Reason: SkipAmbiguousResplit, Detail: detail}}
	}
	if !tx.HasSplits || len(current) != len(rec.Splits) {
		return ambiguous("split structure differs from what itemize recorded")
	}

	// candidates[i] = indexes of current splits matching recorded split i.
	used := make(map[int]bool, len(current))
	pairs := make([]int, len(rec.Splits))
	for i, rs := range rec.Splits {
		matches := []int{}
		recKey := itemKey(rs.Notes)
		for j, cs := range current {
			if math.Abs(math.Abs(rs.Amount)-math.Abs(cs.Amount)) <= amountTolerance+amountEpsilon && equalKeys(recKey, itemKey(cs.Notes)) {
				matches = append(matches, j)
			}
		}
		if len(matches) != 1 || used[matches[0]] {
			return ambiguous("could not uniquely match recorded split " + firstNonEmpty(rs.CategoryName, rs.CategoryID))
		}
		used[matches[0]] = true
		pairs[i] = matches[0]
	}

	var props []Proposal
	var skips []Skip
	changed := false
	for i, rs := range rec.Splits {
		cs := current[pairs[i]]
		if cs.CategoryID == rs.CategoryID {
			continue
		}
		changed = true
		itemNames := resolveSplitItemNames(rs, rec.Items)
		oldName := firstNonEmpty(rs.CategoryName, cats[rs.CategoryID].Name, rs.CategoryID)
		newCat, ok := cats[cs.CategoryID]
		if !ok {
			skips = append(skips, Skip{OrderID: rec.OrderID, Provider: rec.Provider, Reason: SkipCategoryExcluded,
				Detail: "new category for split " + oldName + " is not an eligible expense category"})
			continue
		}
		if len(itemNames) == 0 {
			skips = append(skips, Skip{OrderID: rec.OrderID, Provider: rec.Provider, Reason: SkipNoBaseline,
				Detail: "no items in split " + oldName})
			continue
		}
		if len(itemNames) > 1 && !opts.IncludeMultiItem {
			skips = append(skips, Skip{OrderID: rec.OrderID, Provider: rec.Provider, Reason: SkipMultiItem,
				Detail: "whole split " + oldName + " recategorized"})
			continue
		}
		props = append(props, proposals(rec, itemNames, rs.CategoryID, oldName, newCat)...)
	}
	if !changed {
		return nil, []Skip{{OrderID: rec.OrderID, Provider: rec.Provider, Reason: SkipUnchanged, Detail: "all split categories match what itemize wrote"}}
	}
	return props, skips
}

func proposals(rec Record, names []string, oldID, oldName string, newCat Category) []Proposal {
	out := make([]Proposal, 0, len(names))
	for _, n := range names {
		out = append(out, Proposal{
			ItemName:        n,
			CacheKey:        NormalizeKey(n),
			OldCategoryID:   oldID,
			OldCategoryName: oldName,
			NewCategoryID:   newCat.ID,
			NewCategoryName: newCat.Name,
			OrderID:         rec.OrderID,
			Provider:        rec.Provider,
			ProcessedAt:     rec.ProcessedAt,
		})
	}
	return out
}

func uniqueNames(items []RecordItem) []string {
	seen := map[string]bool{}
	var out []string
	for _, it := range items {
		name := strings.TrimSpace(it.Name)
		key := NormalizeKey(name)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, name)
	}
	return out
}

// itemLine matches "- Name (x2) $1.23" lines in split notes, capturing any
// trailing "(xN)" suffix separately so resolveSplitItemNames can preserve
// real product names ending in "(x12)" when present in rec.Items.
var itemLine = regexp.MustCompile(`^-\s+(.*?)(\s+\(x\d+\))?\s+\$(-?[\d,]+(?:\.\d+)?)\s*$`)

// parseNotes extracts item names (with optional "(xN)" suffix stripped) and
// (name, price) signature keys from notes written by the splitter.
func parseNotes(notes string) (names []string, rawNames []string, keys []string) {
	for _, line := range strings.Split(notes, "\n") {
		m := itemLine.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		stripped := strings.TrimSpace(m[1])
		full := strings.TrimSpace(m[1] + m[2])
		names = append(names, stripped)
		rawNames = append(rawNames, full)
		keys = append(keys, NormalizeKey(stripped)+"|"+strings.ReplaceAll(m[3], ",", ""))
	}
	return names, rawNames, keys
}

// resolveSplitItemNames returns the unique item names belonging to a split:
// preferring authoritative rs.Items when stored, otherwise parsing rs.Notes
// and preserving any trailing "(xN)" suffix that matches a recorded item name
// (e.g. "AA Batteries (x12)" at quantity 1).
func resolveSplitItemNames(rs RecordSplit, orderItems []RecordItem) []string {
	if len(rs.Items) > 0 {
		return uniqueNames(rs.Items)
	}
	recordedByKey := make(map[string]string, len(orderItems))
	for _, it := range orderItems {
		if k := NormalizeKey(it.Name); k != "" {
			recordedByKey[k] = strings.TrimSpace(it.Name)
		}
	}
	stripped, full, _ := parseNotes(rs.Notes)
	seen := map[string]bool{}
	var out []string
	for i, n := range stripped {
		chosen := n
		if orig, ok := recordedByKey[NormalizeKey(full[i])]; ok {
			chosen = orig
		} else if orig, ok := recordedByKey[NormalizeKey(n)]; ok {
			chosen = orig
		}
		k := NormalizeKey(chosen)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, chosen)
	}
	return out
}

// itemKey returns the sorted multiset signature of items in notes.
func itemKey(notes string) []string {
	_, _, keys := parseNotes(notes)
	sort.Strings(keys)
	return keys
}

func equalKeys(a, b []string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false // empty notes can never be matched confidently
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
