package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// mergeNotePrefix starts every MergeNote.
const mergeNotePrefix = "Multi-delivery order ("

// IsMergeNote reports whether note is a merge note, as MergeNote writes them.
func IsMergeNote(note string) bool {
	return strings.HasPrefix(note, mergeNotePrefix)
}

// MergeNote is the note on a transaction that several charges were merged
// into. It lists the charges' amounts in merge order; the first charge's
// transaction is the one kept.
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

// UnfinishedMerge is a merge of an order's charges that a sync did not see
// through to the order's split. Merged is the transaction that carries Total
// once the merge reaches Monarch, and Undeleted are the charges merged into it
// that may still be in Monarch.
type UnfinishedMerge struct {
	Merged    string
	Undeleted []string
	Total     float64
	// Amounts maps each of Undeleted to its signed amount when merged, so the
	// next sync deletes it only if it is still that charge. Nil for a merge
	// recorded without them.
	Amounts map[string]float64
}

// UnfinishedMergeError is an order's failure after its charges may have been
// merged. The orchestrator records the merge with the failed order, and the
// next sync finishes it by these IDs (see WithUnfinishedMerge). Err is the
// failure, unless it is only that charges could not be deleted.
type UnfinishedMergeError struct {
	UnfinishedMerge
	Err error
}

func (e *UnfinishedMergeError) Error() string {
	if e.Err != nil && len(e.Undeleted) > 0 {
		return fmt.Sprintf("%v; if the merge into transaction %s reached Monarch, the next sync deletes %s", e.Err, e.Merged, strings.Join(e.Undeleted, ", "))
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("merged charges into transaction %s but could not delete %s, so Monarch counts those charges twice until the next sync deletes them",
		e.Merged, strings.Join(e.Undeleted, ", "))
}

func (e *UnfinishedMergeError) Unwrap() error { return e.Err }

type unfinishedMergeKey struct{}

type recordedMergeState struct {
	merge   UnfinishedMerge
	present map[string]*monarch.Transaction
	refresh RefreshFunc
}

// RefreshFunc reads a recorded merge's transactions from Monarch again, keyed
// like WithUnfinishedMerge's present, for a check right before they are
// deleted.
type RefreshFunc func(ctx context.Context) (map[string]*monarch.Transaction, error)

// WithUnfinishedMerge passes a handler the unfinished merge recorded with the
// order's last failure, and present: each of its recorded IDs that Monarch
// still has, mapped to that transaction as it is now (a pending one that
// posted since carries its new ID). A recorded charge not in present, or nil
// there, has been deleted.
func WithUnfinishedMerge(ctx context.Context, merge UnfinishedMerge, present map[string]*monarch.Transaction, refresh RefreshFunc) context.Context {
	return context.WithValue(ctx, unfinishedMergeKey{}, recordedMergeState{merge: merge, present: present, refresh: refresh})
}

// recordedMergeFrom returns the unfinished merge WithUnfinishedMerge passed in
// ctx, or the zero state, which records nothing.
func recordedMergeFrom(ctx context.Context) recordedMergeState {
	state, _ := ctx.Value(unfinishedMergeKey{}).(recordedMergeState)
	return state
}

// mergeCharges merges txns into the first of them and returns the merged
// transaction. Any failure is an *UnfinishedMergeError: when the merge did not
// delete every other charge, Monarch counts those twice, and the next sync
// must delete exactly them before splitting the merged transaction.
func mergeCharges(ctx context.Context, c TransactionConsolidator, txns []*monarch.Transaction, order providers.Order, dryRun bool) (*monarch.Transaction, error) {
	total := math.Abs(order.GetTotal())
	result, err := c.ConsolidateTransactions(ctx, txns, order, dryRun)
	if err != nil {
		if len(txns) == 0 {
			return nil, err
		}
		// The update of the first transaction may have reached Monarch even
		// though the call failed, so every other charge may still be there.
		undeleted := make([]string, 0, len(txns)-1)
		for _, txn := range txns[1:] {
			undeleted = append(undeleted, txn.ID)
		}
		return nil, &UnfinishedMergeError{UnfinishedMerge: UnfinishedMerge{
			Merged: txns[0].ID, Undeleted: undeleted, Total: total, Amounts: chargeAmounts(txns, undeleted),
		}, Err: err}
	}
	if len(result.FailedDeletions) > 0 {
		return nil, &UnfinishedMergeError{UnfinishedMerge: UnfinishedMerge{
			Merged: result.ConsolidatedTransaction.ID, Undeleted: result.FailedDeletions, Total: total,
			Amounts: chargeAmounts(txns, result.FailedDeletions),
		}}
	}
	return result.ConsolidatedTransaction, nil
}

// chargeAmounts maps each of ids to the signed amount of the transaction in
// txns with that ID.
func chargeAmounts(txns []*monarch.Transaction, ids []string) map[string]float64 {
	byID := make(map[string]float64, len(txns))
	for _, txn := range txns {
		byID[txn.ID] = txn.Amount
	}
	amounts := make(map[string]float64, len(ids))
	for _, id := range ids {
		if amount, ok := byID[id]; ok {
			amounts[id] = amount
		}
	}
	return amounts
}

// failedAfterMerge records merged with a failure that came after its merge
// finished, so the next sync splits merged by ID rather than looking for the
// charges that went into it.
func failedAfterMerge(merged *monarch.Transaction, err error) error {
	var unfinished *UnfinishedMergeError
	if err == nil || merged == nil || errors.As(err, &unfinished) {
		return err
	}
	return &UnfinishedMergeError{UnfinishedMerge: UnfinishedMerge{Merged: merged.ID, Total: math.Abs(merged.Amount)}, Err: err}
}

// recordedMerge returns state's recorded unfinished merge to finish: the
// merged transaction followed by those of its undeleted charges that Monarch
// still has. It returns nil when nothing was recorded, or when the merged
// transaction is gone, claimed, or does not carry the merged total: the update
// may never have landed, or the amount was changed since, so the order is
// matched afresh. A recorded charge that is claimed is an error:
// another order now owns it, so deleting it could remove that order's
// transaction.
func recordedMerge(state recordedMergeState, logger *slog.Logger, used map[string]bool) ([]*monarch.Transaction, error) {
	merged := state.present[state.merge.Merged]
	if merged == nil || used[merged.ID] {
		return nil, nil
	}
	set := []*monarch.Transaction{merged}
	inSet := map[string]bool{merged.ID: true}
	var recordedIDs []string // of set[1:], which may have posted under new IDs
	for _, id := range state.merge.Undeleted {
		txn := state.present[id]
		if txn == nil || inSet[txn.ID] {
			continue
		}
		inSet[txn.ID] = true
		set = append(set, txn)
		recordedIDs = append(recordedIDs, id)
	}
	if merged.Amount >= 0 {
		// Merged charges are a purchase: a credit isn't the merge itemize made.
		leftovers := ""
		if len(set) > 1 {
			ids := make([]string, 0, len(set)-1)
			for _, txn := range set[1:] {
				ids = append(ids, txn.ID)
			}
			leftovers = " or delete " + strings.Join(ids, ", ")
		}
		return nil, fmt.Errorf("transaction %s, which an earlier sync merged this order's charges into, is now a credit of $%.2f, not a charge, so itemize won't finish that merge%s: check it in Monarch",
			merged.ID, merged.Amount, leftovers)
	}
	if !SameAmount(merged.Amount, state.merge.Total) {
		return nil, changedMerge(logger, merged, set[1:], state.merge.Total)
	}
	for i, txn := range set[1:] {
		if used[txn.ID] {
			return nil, fmt.Errorf("charge %s, merged into transaction %s by an earlier sync, is now matched to another order; check both in Monarch", txn.ID, merged.ID)
		}
		if change := changedCharge(txn, state.merge.Amounts, recordedIDs[i]); change != "" {
			return nil, fmt.Errorf("charge %s, merged into transaction %s by an earlier sync, is now %s, so itemize won't delete it: reconcile it in Monarch (delete it if it is still counted twice) and sync again",
				txn.ID, merged.ID, change)
		}
	}
	if len(set) > 1 && !IsMergeNote(merged.Notes) && firstSplit(set) == nil {
		// The update that gives the merged transaction its total also writes the
		// merge note. Without the note, the total may have come from elsewhere.
		// (A split overwrites the note; the handler leaves a split set alone.)
		leftovers := make([]string, 0, len(set)-1)
		for _, txn := range set[1:] {
			leftovers = append(leftovers, txn.ID)
		}
		return nil, fmt.Errorf("transaction %s carries the merged total but not the merge note an earlier sync wrote, so itemize won't delete %s: check them in Monarch, delete those that are leftovers counted twice, and sync again",
			merged.ID, strings.Join(leftovers, ", "))
	}
	return set, nil
}

// changedMerge is recordedMerge's answer when the merged transaction no longer
// carries the merged total. If it still carries this merge's note, the update
// landed and the amount was changed since: leftovers still in Monarch are
// counted twice, and matching afresh could leave them behind and overwrite the
// record of them, so it's an error until they are deleted or the note is taken
// off. Without the note, the update is taken as never landed (it writes the
// note) and the order is matched afresh, which merges the charges again if
// they are all still there. The note may have been taken off by hand, so any
// recorded charge still in Monarch is named for the user to check.
func changedMerge(logger *slog.Logger, merged *monarch.Transaction, leftovers []*monarch.Transaction, total float64) error {
	if len(leftovers) == 0 {
		return nil
	}
	ids := make([]string, 0, len(leftovers))
	for _, txn := range leftovers {
		ids = append(ids, txn.ID)
	}
	noteCharges, ok := mergeNoteCharges(merged.Notes)
	if !ok || !SameAmount(sumCharges(noteCharges), total) {
		if logger != nil {
			logger.Warn("Merged transaction carries neither the merged total nor the merge note of an earlier unfinished merge; matching the order afresh. If the note was taken off by hand, check that the recorded charges aren't counted twice",
				"merged_transaction_id", merged.ID,
				"merged_total", total,
				"recorded_charges", ids)
		}
		return nil
	}
	return fmt.Errorf("transaction %s carries the merge note an earlier sync wrote but $%.2f, not the merged total $%.2f, and %s from that merge are still in Monarch: delete those counted twice and sync again, or take the merge note off %s to match the order afresh",
		merged.ID, math.Abs(merged.Amount), total, strings.Join(ids, ", "), merged.ID)
}

// changedCharge describes how leftover, recorded as recordedID, is no longer
// the charge that went into the merged transaction, or returns "" if it still
// is: a charge of the amount recorded with the merge, in whole cents, or any
// charge when no amount was recorded.
func changedCharge(leftover *monarch.Transaction, amounts map[string]float64, recordedID string) string {
	if leftover.Amount >= 0 {
		return fmt.Sprintf("a credit of $%.2f", leftover.Amount)
	}
	if was, ok := amounts[recordedID]; ok && signedCents(leftover.Amount) != signedCents(was) {
		return fmt.Sprintf("$%.2f, not the $%.2f it was when merged", math.Abs(leftover.Amount), math.Abs(was))
	}
	return ""
}

// holdMergeIfSplit skips the order when a transaction of its unfinished merge
// already has splits. It holds the whole set for this run: a wrongly held
// charge only goes unmatched, while a released leftover could be split for
// another order.
func holdMergeIfSplit(logger *slog.Logger, orderID string, used map[string]bool, set []*monarch.Transaction) *ProcessResult {
	skip := skipIfAlreadySplit(logger, orderID, used, set...)
	if skip == nil {
		return nil
	}
	leftovers := make([]string, 0, len(set)-1)
	for i, txn := range set {
		used[txn.ID] = true
		if i > 0 {
			leftovers = append(leftovers, txn.ID)
		}
	}
	if logger != nil && len(leftovers) > 0 {
		logger.Warn("Merged multi-delivery charge already has splits, so itemize is leaving it alone; these charges may be leftovers counted twice: check each in Monarch and delete only true duplicates",
			"order_id", orderID,
			"merged_transaction_id", set[0].ID,
			"possible_leftover_transaction_ids", leftovers)
	}
	return skip
}

// beginRecordedMerge starts finishing a recorded merge, set being the merged
// transaction followed by the charges left to delete. If one of them already
// has splits it holds the set and returns the skip; otherwise it logs that the
// merge is being finished and returns nil.
func beginRecordedMerge(logger *slog.Logger, orderID string, used map[string]bool, set []*monarch.Transaction) *ProcessResult {
	if skip := holdMergeIfSplit(logger, orderID, used, set); skip != nil {
		return skip
	}
	if logger != nil {
		logger.Info("Finishing unfinished multi-delivery merge",
			"order_id", orderID,
			"merged_transaction_id", set[0].ID,
			"undeleted_count", len(set)-1)
	}
	return nil
}

// checkUnrecordedMerge handles merged, a transaction matched to the order,
// when nothing records a merge of the order's charges (the merge predates the
// record, or the database was reset). If merged carries a merge note and its
// total, itemize won't delete charges it can only match to the note by amount
// and date. If any match the note's other charges, it holds them all for this
// run and returns an error naming them for the user to check; if one of them
// already has splits, it skips the order as already split. It returns nil,
// nil when merged is no merge or none match. providerCharges and chargeDates,
// the provider's charges and their dates when it knows them, widen the date
// window for each leftover as in matcher.FindMultipleMatchesWithDates.
func checkUnrecordedMerge(
	logger *slog.Logger,
	m *matcher.Matcher,
	order providers.Order,
	merged *monarch.Transaction,
	txns []*monarch.Transaction,
	used map[string]bool,
	providerCharges []float64,
	chargeDates []time.Time,
) (*ProcessResult, error) {
	if merged == nil {
		return nil, nil
	}
	charges, ok := mergeNoteCharges(merged.Notes)
	if !ok || len(charges) < 2 || !SameAmount(merged.Amount, sumCharges(charges)) {
		return nil, nil
	}
	// Each leftover is looked for near every date its charge can have, and
	// every transaction that fits is a possible leftover.
	candidates := chargeDateCandidates(charges, providerCharges, chargeDates)
	exclude := make(map[string]bool, len(used)+1)
	maps.Copy(exclude, used)
	exclude[merged.ID] = true
	set := []*monarch.Transaction{merged}
	var possible []string
	for i, charge := range charges[1:] {
		for _, date := range searchDates(candidates, i+1) {
			for {
				matches, err := m.FindMultipleMatchesWithDates(order, txns, exclude, []float64{charge}, []time.Time{date})
				if err != nil {
					return nil, fmt.Errorf("look for charges left by the merge into transaction %s: %w", merged.ID, err)
				}
				match := matches.Matches[0]
				if match == nil {
					break
				}
				exclude[match.Transaction.ID] = true
				set = append(set, match.Transaction)
				possible = append(possible, match.Transaction.ID)
			}
		}
	}
	if len(possible) == 0 {
		return nil, nil
	}
	// Reserved for the run whatever happens next, so no later order matches a
	// possible leftover.
	for _, txn := range set {
		used[txn.ID] = true
	}
	if hasPendingTransaction(set) {
		if logger != nil {
			logger.Warn("Transactions match the other charges of this order's earlier merge; holding them until all have posted, then itemize will ask you to check them",
				"order_id", order.GetID(),
				"merged_transaction_id", merged.ID,
				"possible_leftovers", possible)
		}
		return &ProcessResult{Skipped: true, SkipReason: SkipReasonAwaitingPosting}, nil
	}
	if skip := holdMergeIfSplit(logger, order.GetID(), used, set); skip != nil {
		return skip, nil
	}
	return nil, fmt.Errorf("transaction %s carries this order's merge of %d charges, and %s match its other charges by amount and date. Nothing records which charges that merge left undeleted, so itemize won't delete them: check each in Monarch, delete those that are leftovers counted twice, and sync again",
		merged.ID, len(charges), strings.Join(possible, ", "))
}

// chargeDateCandidates returns, for each of noteCharges, the dates of the
// providerCharges it can be: those it pairs with in some one-to-one pairing of
// the two lists to the cent. The note lists Monarch's amounts in merge order,
// which can differ from the provider's by a cent and in order, so a charge can
// have several. An exact-cent pair's date comes first. It returns nil when the
// dates are unknown or the charges don't pair up.
func chargeDateCandidates(noteCharges, providerCharges []float64, dates []time.Time) [][]time.Time {
	if len(dates) != len(providerCharges) || !sameCharges(noteCharges, providerCharges) {
		return nil
	}
	candidates := make([][]time.Time, len(noteCharges))
	for i, charge := range noteCharges {
		var exact, near []time.Time
		for j, provided := range providerCharges {
			if !SameAmount(charge, provided) || !sameCharges(without(noteCharges, i), without(providerCharges, j)) {
				continue
			}
			if cents(charge) == cents(provided) {
				exact = appendNewTime(exact, dates[j])
			} else {
				near = appendNewTime(near, dates[j])
			}
		}
		for _, date := range near {
			exact = appendNewTime(exact, date)
		}
		candidates[i] = exact
	}
	return candidates
}

// searchDates returns the dates to look for the note's charge i near: its
// candidates, or none (the order date only) when they are unknown.
func searchDates(candidates [][]time.Time, i int) []time.Time {
	if candidates == nil {
		return []time.Time{{}}
	}
	return candidates[i]
}

func without(values []float64, i int) []float64 {
	return append(slices.Clone(values[:i]), values[i+1:]...)
}

// signedCents rounds amount to whole cents, keeping its sign.
func signedCents(amount float64) int64 {
	return int64(math.Round(amount * 100))
}

// recheckRecordedMerge reads set, a recorded merge to finish, from Monarch
// again after an interactive review, which can take any time, so that the
// charges deleted are the ones that were checked: recordedMerge must accept
// them again, with the same IDs, amounts to the cent, splits and pending
// state (sameTransactions), or the order stops, keeping the record. Other
// fields, such as the account, are not compared. It does nothing without a
// review, a leftover to delete, or a way to read Monarch again.
func (r *reviewer) recheckRecordedMerge(ctx context.Context, logger *slog.Logger, used map[string]bool, set []*monarch.Transaction) error {
	state := recordedMergeFrom(ctx)
	if !r.reviewing() || len(set) < 2 || state.refresh == nil {
		return nil
	}
	present, err := state.refresh(ctx)
	if err != nil {
		return fmt.Errorf("read the unfinished merge into %s again after review: %w", set[0].ID, err)
	}
	others := make(map[string]bool, len(used)) // set is held for this order by now
	for id, isUsed := range used {
		others[id] = isUsed
	}
	for _, txn := range set {
		delete(others, txn.ID)
	}
	fresh, err := recordedMerge(recordedMergeState{merge: state.merge, present: present}, logger, others)
	if err != nil {
		return err
	}
	if !sameTransactions(fresh, set) {
		return fmt.Errorf("the unfinished merge into %s changed in Monarch during review, so itemize won't finish it now: sync again", set[0].ID)
	}
	return nil
}

// sameTransactions reports whether a and b are the same transactions, in the
// same order, with the same amounts to the cent, splits and pending state.
func sameTransactions(a, b []*monarch.Transaction) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || signedCents(a[i].Amount) != signedCents(b[i].Amount) ||
			a[i].HasSplits != b[i].HasSplits || a[i].Pending != b[i].Pending {
			return false
		}
	}
	return true
}

func cents(amount float64) int64 {
	return int64(math.Round(math.Abs(amount) * 100))
}

func appendNewTime(dates []time.Time, date time.Time) []time.Time {
	for _, d := range dates {
		if d.Equal(date) {
			return dates
		}
	}
	return append(dates, date)
}

// SameAmount reports whether a and b are the same amount to the cent,
// ignoring sign.
func SameAmount(a, b float64) bool {
	return math.Abs(math.Abs(a)-math.Abs(b)) <= 0.01+1e-9
}

// sameCharges reports whether a and b are the same charges to the cent, in
// any order.
func sameCharges(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	for i := range x {
		if !SameAmount(x[i], y[i]) {
			return false
		}
	}
	return true
}
