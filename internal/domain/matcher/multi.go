package matcher

import (
	"fmt"
	"math"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// MultiMatchResult contains results from multi-transaction matching
type MultiMatchResult struct {
	Matches  []*MatchResult // One per charge amount (same order as amounts)
	Amounts  []float64      // The amounts that were matched
	AllFound bool           // True if found match for every amount
}

// FindMultipleMatches finds transactions matching each charge amount
// Returns matches for each amount in the same order as amounts slice
// Prevents duplicate matches within the same operation
func (m *Matcher) FindMultipleMatches(
	order providers.Order,
	transactions []*monarch.Transaction,
	usedTransactionIDs map[string]bool,
	amounts []float64,
) (*MultiMatchResult, error) {
	return m.FindMultipleMatchesWithDates(order, transactions, usedTransactionIDs, amounts, nil)
}

// FindMultipleMatchesWithDates is FindMultipleMatches with an optional charge
// date per amount (chargeDates[i] pairs with amounts[i]; nil or a zero time
// means unknown). Multi-shipment orders are charged as each shipment ships,
// which can be more than DateTolerance days after the order date, so a
// transaction is eligible when it falls within DateTolerance of either the
// order date or that charge's own date. A known charge date is also used for
// scoring.
func (m *Matcher) FindMultipleMatchesWithDates(
	order providers.Order,
	transactions []*monarch.Transaction,
	usedTransactionIDs map[string]bool,
	amounts []float64,
	chargeDates []time.Time,
) (*MultiMatchResult, error) {
	if len(amounts) == 0 {
		return nil, fmt.Errorf("no amounts provided")
	}

	orderDate := order.GetDate()

	type chargeEdge struct {
		txIdx int
		cost  float64
	}
	candidates := make([]*monarch.Transaction, 0)
	candIdxByTx := make(map[string]int)
	edges := make([][]chargeEdge, len(amounts))

	for i, amount := range amounts {
		if amount <= 0 {
			return nil, fmt.Errorf("invalid amount at index %d: %.2f (must be positive)", i, amount)
		}
		var chargeDate time.Time
		if i < len(chargeDates) {
			chargeDate = chargeDates[i]
		}
		seenForCharge := make(map[string]bool)
		for _, tx := range transactions {
			if tx == nil || usedTransactionIDs[tx.ID] || seenForCharge[tx.ID] || tx.Date.IsZero() {
				continue
			}
			if tx.Amount > 0 {
				continue
			}
			if math.Abs(amount-(-tx.Amount)) > m.config.AmountTolerance+epsilon {
				continue
			}
			dateDiff, ok := m.matchDateDiff(tx, orderDate, chargeDate)
			if !ok {
				continue
			}
			seenForCharge[tx.ID] = true
			idx, exists := candIdxByTx[tx.ID]
			if !exists {
				idx = len(candidates)
				candIdxByTx[tx.ID] = idx
				candidates = append(candidates, tx)
			}
			edges[i] = append(edges[i], chargeEdge{txIdx: idx, cost: dateDiff})
		}
	}

	// Successive shortest augmenting path finds a maximum-cardinality assignment
	// with minimum total date difference across eligible (charge, tx) pairs.
	matchCharge := make([]int, len(amounts))
	matchedCost := make([]float64, len(amounts))
	for i := range matchCharge {
		matchCharge[i] = -1
	}
	matchTx := make([]int, len(candidates))
	for j := range matchTx {
		matchTx[j] = -1
	}

	distL := make([]float64, len(amounts))
	distR := make([]float64, len(candidates))
	prevR := make([]int, len(candidates))
	prevCost := make([]float64, len(candidates))

	for range len(amounts) {
		for i := range distL {
			if matchCharge[i] == -1 {
				distL[i] = 0
			} else {
				distL[i] = math.Inf(1)
			}
		}
		for j := range distR {
			distR[j] = math.Inf(1)
			prevR[j] = -1
		}

		for range len(amounts) {
			updated := false
			for i := range amounts {
				if math.IsInf(distL[i], 1) {
					continue
				}
				for _, e := range edges[i] {
					if matchCharge[i] == e.txIdx {
						continue
					}
					cand := distL[i] + e.cost
					if cand < distR[e.txIdx]-epsilon {
						distR[e.txIdx] = cand
						prevR[e.txIdx] = i
						prevCost[e.txIdx] = e.cost
						updated = true
						if owner := matchTx[e.txIdx]; owner != -1 {
							back := cand - matchedCost[owner]
							if back < distL[owner]-epsilon {
								distL[owner] = back
							}
						}
					}
				}
			}
			if !updated {
				break
			}
		}

		bestTx := -1
		bestDist := math.Inf(1)
		for j := range candidates {
			if matchTx[j] == -1 && distR[j] < bestDist-epsilon {
				bestDist = distR[j]
				bestTx = j
			}
		}
		if bestTx == -1 {
			break
		}

		for txIdx := bestTx; txIdx != -1; {
			ch := prevR[txIdx]
			oldTx := matchCharge[ch]
			matchCharge[ch] = txIdx
			matchedCost[ch] = prevCost[txIdx]
			matchTx[txIdx] = ch
			txIdx = oldTx
		}
	}

	result := &MultiMatchResult{
		Matches:  make([]*MatchResult, len(amounts)),
		Amounts:  amounts,
		AllFound: true,
	}
	for i, txIdx := range matchCharge {
		if txIdx == -1 {
			result.AllFound = false
			continue
		}
		tx := candidates[txIdx]
		result.Matches[i] = &MatchResult{
			Transaction: tx,
			DateDiff:    matchedCost[i],
			AmountDiff:  math.Abs(amounts[i] - math.Abs(tx.Amount)),
		}
	}

	// Validate sum of matched transactions equals sum of requested amounts
	// Note: We validate against requested amounts, NOT order.GetTotal(), because
	// orders may be partially paid with gift cards which don't appear in bank statements
	if result.AllFound {
		if err := m.validateMultiMatchSum(result); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// matchDateDiff checks whether tx falls within DateTolerance of orderDate or
// chargeDate and returns the scoring date diff (preferring chargeDate when known).
func (m *Matcher) matchDateDiff(tx *monarch.Transaction, orderDate, chargeDate time.Time) (float64, bool) {
	if tx == nil || tx.Date.IsZero() {
		return 0, false
	}
	tolerance := float64(m.config.DateTolerance)
	hasOrderDate := !orderDate.IsZero()
	hasChargeDate := !chargeDate.IsZero()
	if !hasOrderDate && !hasChargeDate {
		return 0, false
	}
	if hasChargeDate {
		chargeDiff := math.Abs(tx.Date.Time.Sub(chargeDate).Hours() / 24)
		if !hasOrderDate {
			if chargeDiff > tolerance {
				return 0, false
			}
			return chargeDiff, true
		}
		orderDiff := math.Abs(tx.Date.Time.Sub(orderDate).Hours() / 24)
		if orderDiff > tolerance && chargeDiff > tolerance {
			return 0, false
		}
		return chargeDiff, true
	}
	orderDiff := math.Abs(tx.Date.Time.Sub(orderDate).Hours() / 24)
	if orderDiff > tolerance {
		return 0, false
	}
	return orderDiff, true
}

// validateMultiMatchSum ensures matched transactions sum to requested amounts
// Uses tolerance-based comparison to handle floating-point arithmetic
// Note: We validate against sum of requested amounts (result.Amounts), NOT order total,
// because orders may be partially paid with gift cards which don't appear in bank statements
func (m *Matcher) validateMultiMatchSum(result *MultiMatchResult) error {
	if len(result.Matches) == 0 {
		return fmt.Errorf("no matches to validate")
	}

	// Sum the matched transaction amounts
	matchedSum := 0.0
	for i, match := range result.Matches {
		if match == nil {
			return fmt.Errorf("cannot validate sum with nil match at index %d", i)
		}
		matchedSum += math.Abs(match.Transaction.Amount)
	}

	// Sum the requested amounts (what we were looking for)
	requestedSum := 0.0
	for _, amount := range result.Amounts {
		requestedSum += amount
	}

	// Compare with tolerance (including floating-point epsilon matching findBestMatchForAmount)
	diff := math.Abs(matchedSum - requestedSum)

	if diff > m.config.AmountTolerance+epsilon {
		return fmt.Errorf(
			"matched sum $%.2f does not match requested amounts $%.2f (diff: $%.2f, tolerance: $%.2f)",
			matchedSum, requestedSum, diff, m.config.AmountTolerance,
		)
	}

	return nil
}
