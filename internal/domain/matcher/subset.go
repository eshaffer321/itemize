package matcher

import (
	"fmt"
	"math"
	"sort"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// subsetDateTolerance is wider than the normal match window because multi-shipment
// charges can post several days after the order date.
const subsetDateTolerance = 10

// subsetMaxDaysBefore allows minor timezone/posting skew where a bank feed row
// is dated shortly before the UTC order date, without pulling in unrelated
// transactions from days earlier.
const subsetMaxDaysBefore = 2

// FindSubsetByTotal finds a subset of Monarch transactions whose absolute amounts
// sum to the order total. Used as a fallback when the Amazon provider cannot
// discover all bank charges from the order's transaction page (e.g. when
// subsequent shipment charges post after the provider visited the order page).
//
// Only negative (purchase) transactions are considered; refunds/credits are
// excluded. Returns the matched transactions or an error if no valid subset
// is found.
func (m *Matcher) FindSubsetByTotal(
	order providers.Order,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
) ([]*monarch.Transaction, error) {
	return m.findSubset(order, monarchTxns, usedTxnIDs, nil)
}

// FindSubsetByTotalIncluding is FindSubsetByTotal restricted to subsets that
// contain at least one transaction matching one of requiredAmounts. Callers pass
// the charges the provider already attributes to this order when the provider
// reported extra charges (e.g. an exchange replacement charge listed under the
// original order) so discovery can select the order's own charge without
// assembling the total purely from unrelated orders. A nil or empty
// requiredAmounts applies no restriction.
func (m *Matcher) FindSubsetByTotalIncluding(
	order providers.Order,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	requiredAmounts []float64,
) ([]*monarch.Transaction, error) {
	var accept func([]*monarch.Transaction) bool
	if len(requiredAmounts) > 0 {
		accept = func(subset []*monarch.Transaction) bool {
			return containsAnyAmount(subset, requiredAmounts, m.config.AmountTolerance)
		}
	}
	return m.findSubset(order, monarchTxns, usedTxnIDs, accept)
}

// FindSubsetByTotalIncludingAll is FindSubsetByTotal restricted to subsets that
// contain a distinct transaction matching every amount in requiredAmounts
// (respecting multiplicity). Used for undercharge discovery where the provider
// reported a strict subset of the order's bank charges so discovery cannot drop
// one of the order's known charges and steal unrelated orders' transactions to
// hit the order total. A nil or empty requiredAmounts applies no restriction.
func (m *Matcher) FindSubsetByTotalIncludingAll(
	order providers.Order,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	requiredAmounts []float64,
) ([]*monarch.Transaction, error) {
	var accept func([]*monarch.Transaction) bool
	if len(requiredAmounts) > 0 {
		accept = func(subset []*monarch.Transaction) bool {
			return containsAllAmounts(subset, requiredAmounts, m.config.AmountTolerance)
		}
	}
	return m.findSubset(order, monarchTxns, usedTxnIDs, accept)
}

func (m *Matcher) findSubset(
	order providers.Order,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	accept func([]*monarch.Transaction) bool,
) ([]*monarch.Transaction, error) {
	target := order.GetTotal()
	if target <= 0 {
		return nil, fmt.Errorf("order total must be positive")
	}

	orderDate := order.GetDate()
	if orderDate.IsZero() {
		return nil, fmt.Errorf("order date is required for subset matching")
	}

	// Collect purchase candidates within the asymmetric date window:
	// [orderDate - subsetMaxDaysBefore, orderDate + subsetDateTolerance].
	var candidates []*monarch.Transaction
	for _, txn := range monarchTxns {
		if txn == nil || usedTxnIDs[txn.ID] || txn.Date.IsZero() {
			continue
		}
		if txn.Amount >= 0 { // skip refunds/credits
			continue
		}
		daysAfterOrder := txn.Date.Time.Sub(orderDate).Hours() / 24
		if daysAfterOrder < -subsetMaxDaysBefore || daysAfterOrder > subsetDateTolerance {
			continue
		}
		// A charge larger than the total can't be part of a subset summing to it.
		if -txn.Amount > target+m.config.AmountTolerance {
			continue
		}
		candidates = append(candidates, txn)
	}

	// The search looks at no more than 20 candidates. Monarch lists newest
	// first, so on a busy account the order's own charges could fall past the
	// cutoff; keep the ones closest to the order date.
	sort.SliceStable(candidates, func(i, j int) bool {
		return math.Abs(candidates[i].Date.Time.Sub(orderDate).Hours()) <
			math.Abs(candidates[j].Date.Time.Sub(orderDate).Hours())
	})

	// Brute-force subset search — n is always small (typically 1–5)
	matches := subsetSummingTo(candidates, target, m.config.AmountTolerance, accept)
	if matches == nil {
		return nil, fmt.Errorf("no combination of Monarch transactions sums to order total $%.2f", target)
	}
	return matches, nil
}

// subsetSummingTo returns the closest subset of txns whose absolute amounts
// sum to target within tolerance and that accept approves, or nil if none
// exists. A nil accept approves every subset. When multiple subsets are equally
// close, it prefers the one with fewer transactions.
func subsetSummingTo(
	txns []*monarch.Transaction,
	target, tolerance float64,
	accept func([]*monarch.Transaction) bool,
) []*monarch.Transaction {
	if accept == nil {
		accept = func([]*monarch.Transaction) bool { return true }
	}
	n := len(txns)
	if n > 20 {
		n = 20 // guard; 2^20 is ~1M — still fast, but cap for safety
	}

	var best []*monarch.Transaction
	bestDifference := math.Inf(1)

	// Search every valid subset. Iterating by size preserves the fewer-transactions
	// tie-breaker while allowing an exact total to beat an earlier tolerated match.
	for size := 1; size <= n; size++ {
		result, difference := closestSubsetOfSize(txns[:n], target, tolerance, accept, 0, size, nil)
		if result != nil && difference < bestDifference {
			best = result
			bestDifference = difference
		}
	}
	return best
}

// closestSubsetOfSize is a recursive backtracking search for the closest valid
// subset of exactly `size` transactions.
func closestSubsetOfSize(
	txns []*monarch.Transaction,
	target, tolerance float64,
	accept func([]*monarch.Transaction) bool,
	start, remaining int,
	current []*monarch.Transaction,
) ([]*monarch.Transaction, float64) {
	if remaining == 0 {
		sum := 0.0
		for _, t := range current {
			sum += math.Abs(t.Amount)
		}
		difference := math.Abs(sum - target)
		if difference <= tolerance && accept(current) {
			result := make([]*monarch.Transaction, len(current))
			copy(result, current)
			return result, difference
		}
		return nil, 0
	}

	var best []*monarch.Transaction
	bestDifference := math.Inf(1)
	for i := start; i <= len(txns)-remaining; i++ {
		found, difference := closestSubsetOfSize(txns, target, tolerance, accept, i+1, remaining-1,
			append(current, txns[i]))
		if found != nil && difference < bestDifference {
			best = found
			bestDifference = difference
		}
	}
	return best, bestDifference
}

// containsAnyAmount reports whether any transaction's absolute amount is within
// tolerance of one of amounts.
func containsAnyAmount(txns []*monarch.Transaction, amounts []float64, tolerance float64) bool {
	const epsilon = 0.0000001
	for _, t := range txns {
		for _, amount := range amounts {
			if math.Abs(math.Abs(t.Amount)-amount) <= tolerance+epsilon {
				return true
			}
		}
	}
	return false
}

// containsAllAmounts reports whether txns contains a distinct transaction
// matching every entry in amounts within tolerance (respecting multiplicity).
// Uses augmenting-path bipartite matching so repeated amounts run in polynomial
// time instead of backtracking through permutations.
func containsAllAmounts(txns []*monarch.Transaction, amounts []float64, tolerance float64) bool {
	if len(txns) < len(amounts) {
		return false
	}
	const epsilon = 0.0000001
	matchedTxn := make([]int, len(txns))
	for j := range matchedTxn {
		matchedTxn[j] = -1
	}
	var augment func(amountIdx int, visited []bool) bool
	augment = func(amountIdx int, visited []bool) bool {
		target := amounts[amountIdx]
		for j, t := range txns {
			if visited[j] || math.Abs(math.Abs(t.Amount)-target) > tolerance+epsilon {
				continue
			}
			visited[j] = true
			if matchedTxn[j] == -1 || augment(matchedTxn[j], visited) {
				matchedTxn[j] = amountIdx
				return true
			}
		}
		return false
	}
	for i := range amounts {
		if !augment(i, make([]bool, len(txns))) {
			return false
		}
	}
	return true
}
