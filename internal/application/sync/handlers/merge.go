package handlers

import (
	"context"
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// MergeNote is the note on a transaction that several charges were merged
// into. It lists the charges' amounts in merge order. The first charge's
// transaction is the one kept, so after an unfinished merge the note tells a
// later sync which charges it still has to delete.
func MergeNote(amounts []float64) string {
	formatted := make([]string, len(amounts))
	for i, amount := range amounts {
		formatted[i] = fmt.Sprintf("$%.2f", math.Abs(amount))
	}
	return fmt.Sprintf("Multi-delivery order (%d charges: %s)", len(amounts), strings.Join(formatted, ", "))
}

// mergeNoteCharges returns the amounts a MergeNote lists, and false for any
// other note.
func mergeNoteCharges(note string) ([]float64, bool) {
	_, list, ok := strings.Cut(strings.TrimSuffix(note, ")"), " charges: ")
	if !ok {
		return nil, false
	}
	parts := strings.Split(list, ", ")
	amounts := make([]float64, len(parts))
	for i, part := range parts {
		amount, err := strconv.ParseFloat(strings.TrimPrefix(part, "$"), 64)
		if err != nil {
			return nil, false
		}
		amounts[i] = amount
	}
	if MergeNote(amounts) != note {
		return nil, false
	}
	return amounts, true
}

// mergeCharges merges txns into the first of them and returns the merged
// transaction. A charge that could not be deleted is an error: Monarch then
// counts it twice, and splitting the merged transaction would overwrite the
// merge note that a later sync finishes the merge from.
func mergeCharges(ctx context.Context, c TransactionConsolidator, txns []*monarch.Transaction, order providers.Order, dryRun bool) (*monarch.Transaction, error) {
	result, err := c.ConsolidateTransactions(ctx, txns, order, dryRun)
	if err != nil {
		return nil, err
	}
	if len(result.FailedDeletions) > 0 {
		return nil, fmt.Errorf("merged charges into transaction %s but could not delete %s, so Monarch counts those charges twice until they are deleted",
			result.ConsolidatedTransaction.ID, strings.Join(result.FailedDeletions, ", "))
	}
	return result.ConsolidatedTransaction, nil
}

// unfinishedMerge returns primary followed by the transactions that an earlier
// merge into it still has to delete, or nil when primary is not a merge for
// total. The merge note lists the merged charges in order and the first one
// became primary, so the leftovers are the unclaimed transactions that match
// the others. chargeDates, when it has a date for each charge in the note,
// widens the date window as in matcher.FindMultipleMatchesWithDates.
func unfinishedMerge(
	m *matcher.Matcher,
	order providers.Order,
	primary *monarch.Transaction,
	txns []*monarch.Transaction,
	used map[string]bool,
	total float64,
	chargeDates []time.Time,
) []*monarch.Transaction {
	if primary == nil || math.Abs(math.Abs(primary.Amount)-math.Abs(total)) > 0.01 {
		return nil
	}
	charges, ok := mergeNoteCharges(primary.Notes)
	if !ok || len(charges) < 2 {
		return nil
	}
	var leftoverDates []time.Time
	if len(chargeDates) == len(charges) {
		leftoverDates = chargeDates[1:]
	}
	exclude := make(map[string]bool, len(used)+1)
	maps.Copy(exclude, used)
	exclude[primary.ID] = true
	leftovers, err := m.FindMultipleMatchesWithDates(order, txns, exclude, charges[1:], leftoverDates)
	if err != nil {
		return nil
	}
	set := []*monarch.Transaction{primary}
	for _, match := range leftovers.Matches {
		if match != nil {
			set = append(set, match.Transaction)
		}
	}
	return set
}
