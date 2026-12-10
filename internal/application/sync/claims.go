package sync

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// TransactionClaims tracks which order owns each Monarch transaction during a
// sync, so that no two orders write to the same one. It starts from what SQLite
// records and follows every match and redirect made since, including those of
// dry runs, which SQLite does not record. Runs for several accounts of one
// retailer share one value.
type TransactionClaims struct {
	loaded  bool
	stored  []storage.TransactionClaim
	owners  map[string]map[string]bool // transaction ID -> orders that own it
	refunds map[string]map[string]bool // order ID -> refund credits among its transactions

	// held maps a transaction to the synced orders it may belong to while
	// Monarch cannot say. Other orders must not take it until that is settled.
	// heldAsRefund has those that may replace a refund credit.
	held, heldAsRefund map[string]map[string]bool
	// merging has the transactions held for an unfinished merge, which are
	// known by ID: no other order holds them as a guess.
	merging map[string]bool

	// resolved is where each transaction recorded for a synced order is now.
	resolved map[recordedKey]resolution

	// unsynced has the orders that were not synced when they were fetched, except
	// those the user dismissed as never matching.
	unsynced []providers.Order

	// unmatched has the charges of unsynced orders found in storage. They stand
	// in for those that were not fetched.
	unmatched          []expectedCharge
	failedChargeOrders map[string]bool
	charges            map[string][]expectedCharge // by order ID, for those looked up

	// chargesUnknown has the orders whose charges could not be read in this run.
	// The next run tries again.
	chargesUnknown map[string]bool

	// contested has the synced orders whose main transaction is, or may be, another
	// order's too. -force does not match them again: it cannot tell whose it is.
	contested map[string]bool

	// tied maps a transaction to the synced orders whose vanished ones it could
	// replace equally well, while there are not enough replacements.
	tied map[string][]string

	// processed has the orders that a run went through without an error. unsaved has
	// those whose new match could not be saved in full.
	processed, unsaved map[string]bool

	// holding lists the recorded transactions that keep others from being matched
	// without Monarch confirming it, and those that another order took. reported
	// has those already named, with an empty transaction ID for an order's main one.
	holding  []recordedTransaction
	reported map[recordedKey]bool
}

type recordedKey struct{ orderID, transactionID string }

// NewTransactionClaims returns an empty set that the first run fills from storage.
func NewTransactionClaims() *TransactionClaims {
	return &TransactionClaims{
		owners:       make(map[string]map[string]bool),
		refunds:      make(map[string]map[string]bool),
		held:         make(map[string]map[string]bool),
		heldAsRefund: make(map[string]map[string]bool),
		merging:      make(map[string]bool),
		resolved:     make(map[recordedKey]resolution),
		reported:     make(map[recordedKey]bool),
		charges:      make(map[string][]expectedCharge),

		contested:      make(map[string]bool),
		chargesUnknown: make(map[string]bool),
		processed:      make(map[string]bool),
		unsaved:        make(map[string]bool),
	}
}

type resolutionState int

const (
	resolutionFound      resolutionState = iota
	resolutionWaiting                    // gone from Monarch, no posted replacement yet
	resolutionAmbiguous                  // gone, and several replacements fit equally well
	resolutionContested                  // gone, and its replacement may be another order's
	resolutionReadFailed                 // Monarch could not be asked
	resolutionConflict                   // Monarch redirects to another order's transaction
)

// resolution is the outcome of looking up one recorded transaction.
type resolution struct {
	state            resolutionState
	transaction      *monarch.Transaction // set when found, contested or in conflict
	alsoUndo         []string             // ambiguous orders that hold the same candidates
	takenBy          []string             // the owners, when in conflict
	shared           bool                 // in conflict because other orders' pending transactions redirect to it too
	inferred         bool                 // found by amount and date, not by ID
	rival            string               // the other order, when contested
	rivalFetchFailed bool
	rivalSynced      bool  // the rival's own transaction is gone too
	canRematch       bool  // set when ambiguous and undo lets the order match a candidate
	err              error // set when the read failed
}

func addTo(sets map[string]map[string]bool, key, value string) {
	if sets[key] == nil {
		sets[key] = make(map[string]bool)
	}
	sets[key][value] = true
}

// claim records that orderID owns transactionID.
func (c *TransactionClaims) claim(orderID, transactionID string) {
	if transactionID != "" {
		addTo(c.owners, transactionID, orderID)
	}
}

// otherOwners returns the orders besides orderID that own transactionID.
func (c *TransactionClaims) otherOwners(orderID, transactionID string) []string {
	var others []string
	for owner := range c.owners[transactionID] {
		if owner != orderID {
			others = append(others, owner)
		}
	}
	sort.Strings(others)
	return others
}

// usedFor returns the transactions that the given orders must not match: those
// that any other order owns or may own. Their own are left out, so an order
// that -force matches again can keep its transaction.
func (c *TransactionClaims) usedFor(orderIDs ...string) map[string]bool {
	own := make(map[string]bool, len(orderIDs))
	for _, id := range orderIDs {
		own[id] = true
	}
	used := make(map[string]bool, len(c.owners))
	for _, sets := range []map[string]map[string]bool{c.owners, c.held} {
		for transactionID, orders := range sets {
			for id := range orders {
				if !own[id] {
					used[transactionID] = true
					break
				}
			}
		}
	}
	return used
}

// settle updates the claims after the given orders were matched with used, a
// map from usedFor that the handler added its matches to. A successful match
// replaces what the orders owned, except refund credits when the new match has
// none (storage.ReplaceOrderTransactions does the same). It returns the
// transactions still in Monarch that the orders gave up.
func (c *TransactionClaims) settle(used map[string]bool, matched, hasRefunds bool, orderIDs ...string) []string {
	before := c.usedFor(orderIDs...)
	released := make(map[string]bool)
	if matched {
		for _, orderID := range orderIDs {
			if c.unsaved[orderID] {
				continue // storage still has the earlier transactions
			}
			for transactionID, owners := range c.owners {
				if owners[orderID] && (hasRefunds || !c.refunds[orderID][transactionID]) {
					delete(owners, orderID)
					res, known := c.resolved[recordedKey{orderID, transactionID}]
					switch {
					case !known:
						released[transactionID] = true
					case res.state == resolutionFound:
						released[res.transaction.ID] = true
					}
				}
			}
			for transactionID, orders := range c.held {
				if hasRefunds || !c.heldAsRefund[transactionID][orderID] {
					delete(orders, orderID)
				}
			}
		}
	}
	for transactionID := range used {
		if !before[transactionID] {
			for _, orderID := range orderIDs {
				c.claim(orderID, transactionID)
			}
		}
	}
	var left []string
	for transactionID := range released {
		if len(c.owners[transactionID]) == 0 {
			left = append(left, transactionID)
		}
	}
	sort.Strings(left)
	return left
}

// holdsMerge reports whether the order holds transactions of its recorded
// unfinished merge.
func (c *TransactionClaims) holdsMerge(orderID string) bool {
	for transactionID, orders := range c.held {
		if orders[orderID] && c.merging[transactionID] {
			return true
		}
	}
	return false
}

// load reads which orders are synced and, the first time, what they own. Later
// runs know that already, including what a dry run did not save.
func (c *TransactionClaims) load(store storage.Repository) error {
	stored, err := store.TransactionClaims()
	if err != nil {
		return fmt.Errorf("load transactions claimed by synced orders: %w", err)
	}
	if c.loaded {
		c.stored = stored
		return nil
	}
	for _, s := range stored {
		c.claim(s.OrderID, s.TransactionID)
		if s.Role == storage.OrderTransactionRoleRefund {
			addTo(c.refunds, s.OrderID, s.TransactionID)
		}
	}
	c.stored, c.loaded = stored, true
	return nil
}

// isSynced reports whether a record's order owns its Monarch transactions.
func isSynced(record *storage.ProcessingRecord) bool {
	return record != nil && !record.DryRun && (record.Status == "success" || record.Status == provisionalStatus)
}

// provisionalMargin is how long before the fetched Monarch transactions begin
// an order can have been placed or synced and still post within them.
const provisionalMargin = 14 * 24 * time.Hour

// prepareClaims loads what synced orders own and finds out where their
// transactions are now, before any order is matched. This covers the fetched
// orders and the retailer's other recent orders that have a transaction which
// may have been pending: those of other accounts and those that -order-id, -days
// or -max leave out. Nothing records whether a secondary transaction was pending.
func (o *Orchestrator) prepareClaims(
	ctx context.Context,
	orders []providers.Order,
	transactions []*monarch.Transaction,
	opts Options,
) (*TransactionClaims, error) {
	claims := opts.Claims
	if claims == nil {
		claims = NewTransactionClaims()
	}
	if o.storage == nil {
		return claims, nil
	}
	if err := claims.load(o.storage); err != nil {
		return nil, err
	}

	synced := make(map[string]bool, len(claims.stored))
	for _, s := range claims.stored {
		synced[s.OrderID] = true
	}
	unmatchedOrders, err := o.storage.ListUnmatchedOrders(storage.UnmatchedFilter{State: storage.UnmatchedStateOpen})
	if err != nil {
		return nil, fmt.Errorf("load unmatched orders: %w", err)
	}
	for id := range claims.chargesUnknown {
		delete(claims.charges, id)
	}
	claims.chargesUnknown = make(map[string]bool)
	claims.unmatched = nil
	for _, u := range unmatchedOrders {
		if o.isOwnProvider(u.Provider) {
			claims.unmatched = append(claims.unmatched, expectedCharge{
				orderID: u.OrderID, amounts: []float64{u.ExpectedAmount, u.OrderTotal}, dates: []time.Time{u.OrderDate},
			})
		}
	}
	claims.failedChargeOrders = make(map[string]bool)
	if o.isOwnProvider("amazon") {
		// The Amazon handler wraps this failure once before recording it.
		failures, err := o.storage.FailedOrderTotals("amazon", "failed to get bank charges: "+amazonprovider.TransactionsUnavailable+": ")
		if err != nil {
			return nil, fmt.Errorf("load failed Amazon transaction fetches: %w", err)
		}
		for _, failure := range failures {
			charge := expectedCharge{orderID: failure.OrderID, amounts: []float64{failure.OrderTotal}, dates: []time.Time{failure.OrderDate}}
			if slices.ContainsFunc(transactions, func(tx *monarch.Transaction) bool { return tx != nil && charge.fits(tx) }) {
				claims.unmatched = append(claims.unmatched, charge)
				claims.failedChargeOrders[failure.OrderID] = true
			}
		}
	}
	fetched := make(map[string]bool, len(orders))
	for _, order := range orders {
		id := order.GetID()
		fetched[id] = true
		delete(claims.failedChargeOrders, id) // use this run's order, not its old failure
		if amazonOrder, ok := order.(*amazonprovider.Order); ok && amazonOrder.IsTransactionFetchFailure() {
			claims.failedChargeOrders[id] = true
		}
		if synced[id] {
			continue
		}
		unmatched, err := o.storage.GetUnmatchedOrder(id)
		if err != nil {
			return nil, fmt.Errorf("load unmatched order %s: %w", id, err)
		}
		if unmatched == nil || unmatched.State != storage.UnmatchedStateDismissed {
			same := func(other providers.Order) bool { return other.GetID() == id }
			claims.unsynced = append(slices.DeleteFunc(claims.unsynced, same), order)
			delete(claims.charges, id)
		}
	}
	oldest := o.nowTime().AddDate(0, 0, -opts.LookbackDays-monarchBufferDays).Add(-provisionalMargin)

	var records []*storage.ProcessingRecord
	seen := make(map[string]bool)
	for _, s := range claims.stored {
		maybePending := (s.Status == provisionalStatus || s.Role != "") && o.isOwnProvider(s.Provider)
		if seen[s.OrderID] || (!fetched[s.OrderID] && !maybePending) {
			continue
		}
		seen[s.OrderID] = true
		record, err := o.storage.GetRecord(s.OrderID)
		if err != nil {
			return nil, fmt.Errorf("load synced order %s: %w", s.OrderID, err)
		}
		if !isSynced(record) || record.TransactionID == "" {
			continue
		}
		if !fetched[s.OrderID] && record.OrderDate.Before(oldest) && record.ProcessedAt.Before(oldest) {
			continue
		}
		records = append(records, record)
	}
	claims.resetHolds()
	// Before replacements are inferred, so none is a recorded charge.
	if err := o.holdUnfinishedMerges(ctx, claims, transactions, fetched, opts); err != nil {
		return nil, err
	}
	if err := o.resolveRecords(ctx, claims, records, transactions, opts.DryRun); err != nil {
		return nil, err
	}
	return claims, nil
}

// resetHolds forgets what an earlier run held: each run works it out again.
func (c *TransactionClaims) resetHolds() {
	c.held, c.heldAsRefund = make(map[string]map[string]bool), make(map[string]map[string]bool)
	c.merging = make(map[string]bool)
	c.holding = nil
}

// holdUnfinishedMerges holds the transactions of each of this provider's
// recorded unfinished merges for the order it belongs to, fetched or not: the
// merged transaction, the charges left to delete, and what the order owned
// while it was synced, such as refund credits (a -force run that leaves a
// merge unfinished turns a success into a failure). A failed record claims
// nothing, so without the hold another order could match one, or take it as a
// replacement, before the merge is finished. One that another order owns is
// left to that order: the merged order's next sync reports it. Other
// providers' merges are theirs to hold: their orders match other charges.
//
// A merge with nothing left in Monarch is cleared (not in a dry run), and one
// whose order is older than the sync window, which no sync of this window
// finishes, is reported.
func (o *Orchestrator) holdUnfinishedMerges(ctx context.Context, claims *TransactionClaims, transactions []*monarch.Transaction, fetched map[string]bool, opts Options) error {
	orderIDs, err := o.storage.UnfinishedMergeOrderIDs()
	if err != nil {
		return fmt.Errorf("load unfinished merges: %w", err)
	}
	for _, orderID := range orderIDs {
		record, err := o.storage.GetRecord(orderID)
		if err != nil {
			return fmt.Errorf("load unfinished merge of order %s: %w", orderID, err)
		}
		info := storedUnfinishedMerge(record)
		if info == nil || !o.isOwnProvider(record.Provider) {
			continue
		}
		rows, err := o.storage.GetOrderTransactions(orderID)
		if err != nil {
			return fmt.Errorf("load transactions of order %s: %w", orderID, err)
		}
		refunds := make(map[string]bool)
		mergeIDs := append([]string{info.ConsolidatedTransactionID}, info.UndeletedTransactionIDs...)
		ids := slices.Clone(mergeIDs)
		for _, row := range rows {
			if row.SupersededAt == "" && row.TransactionID != "" {
				ids = append(ids, row.TransactionID)
				refunds[row.TransactionID] = row.Role == storage.OrderTransactionRoleRefund
			}
		}
		found := make(map[string]*monarch.TransactionDetails, len(ids))
		for _, id := range ids {
			details, err := o.transactionByID(ctx, id, transactions)
			if err != nil {
				return fmt.Errorf("check transaction %s of order %s's unfinished merge: %w", id, orderID, err)
			}
			found[id] = details
		}
		var left []string
		for _, id := range mergeIDs {
			if details := found[id]; details != nil && details.Transaction != nil {
				left = append(left, id)
			}
		}
		if len(left) == 0 {
			if err := o.clearUnfinishedMerge(record, info, opts.DryRun); err != nil {
				return err
			}
			continue
		}
		o.reportMergeOutsideWindow(record, left, fetched, opts)
		for _, id := range ids {
			// A pending transaction that posted since is held under both IDs.
			details := found[id]
			heldIDs := []string{id}
			if details != nil && details.Transaction != nil && details.ID != id {
				heldIDs = append(heldIDs, details.ID)
			}
			for _, heldID := range heldIDs {
				if len(claims.otherOwners(orderID, heldID)) > 0 {
					continue
				}
				addTo(claims.held, heldID, orderID)
				claims.merging[heldID] = true
				if refunds[id] {
					addTo(claims.heldAsRefund, heldID, orderID)
				}
			}
		}
	}
	return nil
}

// clearUnfinishedMerge forgets a recorded merge that has nothing left in
// Monarch: the merged transaction and every charge left to delete are gone,
// as when the user cleaned up by hand. There is nothing to finish or hold.
func (o *Orchestrator) clearUnfinishedMerge(record *storage.ProcessingRecord, info *storage.MultiDeliveryInfo, dryRun bool) error {
	o.logger.Info("Clearing an unfinished merge: its merged transaction and the charges it left are gone from Monarch",
		"order_id", record.OrderID, "merged_transaction_id", info.ConsolidatedTransactionID,
		"undeleted_transaction_ids", info.UndeletedTransactionIDs, "dry_run", dryRun)
	if dryRun {
		return nil
	}
	if err := o.storage.ClearUnfinishedMerge(record.OrderID, info.ConsolidatedTransactionID); err != nil {
		return fmt.Errorf("clear unfinished merge of order %s: %w", record.OrderID, err)
	}
	return nil
}

// reportMergeOutsideWindow warns about a recorded merge whose order is older
// than this run's window and wasn't fetched: only a sync that fetches the
// order finishes the merge, so until one does, left (what Monarch still has
// of it) stays held and may be counted twice.
func (o *Orchestrator) reportMergeOutsideWindow(record *storage.ProcessingRecord, left []string, fetched map[string]bool, opts Options) {
	now := o.nowTime()
	if opts.LookbackDays <= 0 || fetched[record.OrderID] || !record.OrderDate.Before(now.AddDate(0, 0, -opts.LookbackDays)) {
		return
	}
	days := RetryDaysForAge(OrderAgeDays(record.OrderDate, now))
	provider := ""
	if o.provider != nil {
		provider = o.provider.Name()
	}
	o.logger.Warn("An unfinished merge's order is older than this sync's window, so this sync can't finish it: its transactions stay held and leftovers may be counted twice. Finish it with a sync whose -days covers the order",
		"order_id", record.OrderID, "order_date", record.OrderDate.Format("2006-01-02"), "transactions_left", left,
		"command", fmt.Sprintf("itemize %s -days %d -order-id %s", provider, days, record.OrderID))
}

// isOwnProvider compares a stored provider name, which can be a key
// ("homedepot") or a display name ("Home Depot").
func (o *Orchestrator) isOwnProvider(name string) bool {
	normalize := func(s string) string { return strings.ToLower(strings.ReplaceAll(s, " ", "")) }
	return o.provider != nil &&
		(normalize(name) == normalize(o.provider.Name()) || normalize(name) == normalize(o.provider.DisplayName()))
}

// recordedTransaction is a transaction that a synced order owned when last seen.
type recordedTransaction struct {
	record *storage.ProcessingRecord // amount, date and notes to find a replacement by
	row    *storage.OrderTransaction // set for a refund credit or already-split row

	orderDate time.Time // of the order, when record has the transaction's date instead
}

func (r recordedTransaction) key() recordedKey {
	return recordedKey{r.record.OrderID, r.record.TransactionID}
}

// resolveRecords finds the current Monarch transaction of each record and claims
// it. Lookups by ID come first because Monarch's answer is certain. Only then do
// transactions that are gone look for a replacement, among those left over.
func (o *Orchestrator) resolveRecords(
	ctx context.Context,
	claims *TransactionClaims,
	records []*storage.ProcessingRecord,
	transactions []*monarch.Transaction,
	dryRun bool,
) error {
	if o.reconciliationClient == nil {
		return nil
	}
	var recorded []recordedTransaction
	add := func(r recordedTransaction) {
		if !claims.owners[r.record.TransactionID][r.record.OrderID] {
			return // from a dry run, or given up earlier in this sync
		}
		// A pending transaction can post between the runs of two accounts.
		known, ok := claims.resolved[r.key()]
		if ok && known.inferred && (r.row != nil || !claims.processed[r.record.OrderID]) {
			// Only reconciling an order's main transaction settles a guess.
			delete(claims.owners[known.transaction.ID], r.record.OrderID)
			ok = false
		}
		if !ok || known.state != resolutionFound || known.transaction.Pending {
			recorded = append(recorded, r)
		} else if known.inferred {
			claims.holding = append(claims.holding, r)
		}
	}
	for _, record := range records {
		add(recordedTransaction{record: record})
		rows, err := o.storage.GetOrderTransactions(record.OrderID)
		if err != nil {
			return fmt.Errorf("load transactions of order %s: %w", record.OrderID, err)
		}
		for i := range rows {
			row := &rows[i]
			if row.SupersededAt != "" || row.TransactionID == record.TransactionID {
				continue
			}
			if row.Role == "matched" || row.Role == "posted_replacement" {
				continue // an earlier ID of the main transaction that failed to be superseded
			}
			stand := *record
			stand.TransactionID, stand.TransactionAmount, stand.MonarchNotes = row.TransactionID, row.Amount, row.Notes
			add(recordedTransaction{record: &stand, row: row})
		}
	}

	var gone, unread []recordedTransaction
	type redirect struct {
		r           recordedTransaction
		transaction *monarch.Transaction
	}
	var redirects []redirect
	for _, r := range recorded {
		details, err := o.transactionByID(ctx, r.record.TransactionID, transactions)
		switch {
		case err != nil:
			unread = append(unread, o.datedByTransaction(r))
			o.setResolution(claims, r, resolution{state: resolutionReadFailed, err: err}, dryRun)
			if r.row == nil {
				// -force must not match the order again: its own hold would not
				// keep it from another order's charge.
				claims.contested[r.record.OrderID] = true
			}
		case details == nil || details.Transaction == nil:
			gone = append(gone, o.datedByTransaction(r))
		case details.ID != r.record.TransactionID:
			redirects = append(redirects, redirect{r, details.Transaction})
		default:
			o.setResolution(claims, r, resolution{state: resolutionFound, transaction: details.Transaction}, dryRun)
		}
	}

	// Redirects are classified together, so that when several orders' pending
	// transactions point to one posted transaction, the order of lookups does not
	// decide whose it is. Orders recorded with the same pending one share it.
	for _, rd := range redirects {
		var rivals []string
		for _, other := range redirects {
			if other.transaction.ID == rd.transaction.ID && other.r.record.OrderID != rd.r.record.OrderID &&
				other.r.record.TransactionID != rd.r.record.TransactionID && !slices.Contains(rivals, other.r.record.OrderID) {
				rivals = append(rivals, other.r.record.OrderID)
			}
		}
		sort.Strings(rivals)
		switch {
		case len(rivals) > 0 && !claims.owners[rd.transaction.ID][rd.r.record.OrderID]:
			// Neither order may take it, and no other order either.
			claims.claim(rd.r.record.OrderID, rd.transaction.ID)
			o.setResolution(claims, rd.r, resolution{
				state: resolutionConflict, transaction: rd.transaction, takenBy: rivals, shared: true,
			}, dryRun)
			claims.holding = append(claims.holding, rd.r)
		case claims.takenByStranger(rd.r.record, rd.transaction.ID):
			o.setResolution(claims, rd.r, resolution{
				state: resolutionConflict, transaction: rd.transaction,
				takenBy: claims.otherOwners(rd.r.record.OrderID, rd.transaction.ID),
			}, dryRun)
			claims.holding = append(claims.holding, rd.r)
		default:
			o.setResolution(claims, rd.r, resolution{state: resolutionFound, transaction: rd.transaction}, dryRun)
		}
	}

	// A transaction that could not be read may have posted as any of these.
	for _, r := range unread {
		claims.hold(r, transactions)
	}

	for _, r := range gone {
		if r.row == nil {
			delete(claims.contested, r.record.OrderID)
		}
	}

	// Assign the closest replacement first and look again, since each one taken
	// narrows the choice for the rest. Orders recorded with the same transaction
	// get the same replacement. One that fits several others equally well is left
	// alone until there are enough for all of them.
	claims.tied = make(map[string][]string)
	for len(gone) > 0 {
		matches, usedBy := make([]*monarch.Transaction, len(gone)), make([]map[string]bool, len(gone))
		best, bestDays := -1, math.MaxInt
		for i, r := range gone {
			used := claims.taken()
			for id := range claims.tied {
				used[id] = true
			}
			for _, candidate := range replacementCandidates(r.record, transactions, used, true) {
				if claims.rivalFor(r, candidate, transactions) != "" {
					used[candidate.ID] = true
					if r.row == nil {
						claims.contested[r.record.OrderID] = true
					}
				}
			}
			match, _ := findPostedReplacement(r.record, transactions, used)
			if match == nil {
				continue
			}
			matches[i], usedBy[i] = match, used
			days := daysApart(r.record, match)
			if carriesNotes(match, r.record) {
				days -= 1000 // notes say more than dates, which decide between equal notes
			}
			if days < bestDays {
				best, bestDays = i, days
			}
		}
		if best < 0 {
			break
		}
		bestMatch := matches[best]
		first, orders := claims.firstOfTied(gone, matches, usedBy, best, transactions)
		if first < 0 {
			claims.tied[bestMatch.ID] = orders
			continue
		}
		bestID := gone[first].record.TransactionID
		var rest []recordedTransaction
		for _, r := range gone {
			if r.record.TransactionID == bestID {
				o.setResolution(claims, r, resolution{state: resolutionFound, transaction: bestMatch, inferred: true}, dryRun)
				claims.holding = append(claims.holding, r)
			} else {
				rest = append(rest, r)
			}
		}
		gone = rest
		claims.tied = make(map[string][]string) // one order fewer may break a tie
	}
	for _, r := range gone {
		res := resolution{state: resolutionWaiting}
		if _, ambiguous := findPostedReplacement(r.record, transactions, claims.taken()); ambiguous {
			res.state = resolutionAmbiguous
		}
		for _, candidate := range replacementCandidates(r.record, transactions, claims.taken(), true) {
			if rival := otherThan(r.record.OrderID, claims.tied[candidate.ID]); rival != "" {
				res.state, res.transaction, res.rival, res.rivalSynced = resolutionContested, candidate, rival, true
				if r.row == nil {
					claims.contested[r.record.OrderID] = true
				}
				break
			}
			if rival := claims.rivalFor(r, candidate, transactions); rival != "" {
				res.state, res.transaction, res.rival = resolutionContested, candidate, rival
				res.rivalFetchFailed = claims.failedChargeOrders[rival]
				break
			}
			if !candidate.Pending && calendarDays(r.orderDate, candidate.Date.Time) <= 5 {
				res.canRematch = true
			}
		}
		o.setResolution(claims, r, res, dryRun)
	}
	for _, r := range gone {
		claims.hold(r, transactions)
	}
	for _, r := range gone {
		// Undoing one of several ambiguous orders does not free what the others hold.
		res := claims.resolved[r.key()]
		if res.state != resolutionAmbiguous {
			continue
		}
		for _, other := range gone {
			if other.record.OrderID != r.record.OrderID && claims.resolved[other.key()].state == resolutionAmbiguous &&
				claims.holdSame(r.record.OrderID, other.record.OrderID) && !slices.Contains(res.alsoUndo, other.record.OrderID) {
				res.alsoUndo = append(res.alsoUndo, other.record.OrderID)
			}
		}
		claims.resolved[r.key()] = res
		if r.row == nil && len(res.alsoUndo) > 0 {
			claims.contested[r.record.OrderID] = true
		}
	}
	for _, record := range records {
		res, ok := claims.resolved[recordedKey{record.OrderID, record.TransactionID}]
		if !ok || !claims.owners[record.TransactionID][record.OrderID] {
			continue
		}
		if res.state == resolutionConflict || (res.state == resolutionFound &&
			len(claims.otherOwners(record.OrderID, res.transaction.ID))+len(claims.otherOwners(record.OrderID, record.TransactionID)) > 0) {
			claims.contested[record.OrderID] = true
		}
	}
	return nil
}

// holdSame reports whether two orders hold a transaction in common.
func (c *TransactionClaims) holdSame(orderID, otherID string) bool {
	for _, orders := range c.held {
		if orders[orderID] && orders[otherID] {
			return true
		}
	}
	return false
}

// firstOfTied decides which vanished transaction gets the match of gone[best] if
// it fits several equally well: one that leaves replacements for all the others.
// If there is none, it returns the tied orders instead. used has the transactions
// that each of gone cannot take.
func (c *TransactionClaims) firstOfTied(gone []recordedTransaction, matches []*monarch.Transaction, used []map[string]bool, best int, transactions []*monarch.Transaction) (int, []string) {
	match := matches[best]
	var orders []string
	var tied []int // one for each vanished transaction
	seen := make(map[string]bool)
	for i, r := range gone {
		if matches[i] == nil || matches[i].ID != match.ID || daysApart(r.record, match) != daysApart(gone[best].record, match) {
			continue
		}
		if carriesNotes(match, gone[best].record) && !carriesNotes(match, r.record) {
			continue
		}
		orders = append(orders, r.record.OrderID)
		if !seen[r.record.TransactionID] {
			seen[r.record.TransactionID] = true
			tied = append(tied, i)
		}
	}
	if len(tied) == 1 || otherThan(gone[best].record.OrderID, orders) == "" {
		return best, nil
	}
	// With match gone, a new order may need one of the other replacements.
	c.tied[match.ID] = orders
	replacements := make([]map[string]bool, len(tied))
	for k, i := range tied {
		replacements[k] = make(map[string]bool)
		for _, candidate := range replacementCandidates(gone[i].record, transactions, used[i], false) {
			replacements[k][candidate.ID] = candidate.ID != match.ID && c.rivalFor(gone[i], candidate, transactions) == ""
		}
	}
	delete(c.tied, match.ID)
	for first, i := range tied {
		pairs := mostPairs(len(tied), len(transactions), func(k, j int) bool {
			return k != first && transactions[j] != nil && replacements[k][transactions[j].ID]
		})
		if pairs == len(tied)-1 {
			return i, nil
		}
	}
	return -1, orders
}

// otherThan returns the first of orderIDs besides orderID if orderID is among them.
func otherThan(orderID string, orderIDs []string) string {
	other, found := "", false
	for _, id := range orderIDs {
		if id == orderID {
			found = true
		} else if other == "" {
			other = id
		}
	}
	if !found {
		return ""
	}
	return other
}

// carriesNotes reports whether a transaction has the notes written for a record.
func carriesNotes(transaction *monarch.Transaction, record *storage.ProcessingRecord) bool {
	return record.MonarchNotes != "" && strings.TrimSpace(transaction.Notes) == strings.TrimSpace(record.MonarchNotes)
}

// datedByTransaction replaces the order date with the date of the recorded
// transaction, if a snapshot has it. The replacement is closer to that one.
func (o *Orchestrator) datedByTransaction(r recordedTransaction) recordedTransaction {
	r.orderDate = r.record.OrderDate
	snapshots, err := o.storage.GetTransactionSnapshots(r.record.OrderID)
	if err != nil {
		o.logger.Warn("Failed to load transaction snapshots; using the order date",
			"order_id", r.record.OrderID, "error", err)
		return r
	}
	for _, snapshot := range snapshots {
		if snapshot.TransactionID != r.record.TransactionID {
			continue
		}
		if date, err := time.Parse("2006-01-02", snapshot.OriginalDate); err == nil {
			dated := *r.record
			dated.OrderDate = date
			r.record = &dated
		}
		break
	}
	return r
}

// expectedCharge is a bank charge that an unsynced order still has to match.
type expectedCharge struct {
	orderID string
	amounts []float64   // one of these
	dates   []time.Time // of the order and, if known, of the charge
	sum     bool        // of the order's reported charges, which the bank may post as one
}

func (e expectedCharge) daysFrom(transaction *monarch.Transaction) int {
	days := math.MaxInt
	for _, date := range e.dates {
		days = min(days, calendarDays(date, transaction.Date.Time))
	}
	return days
}

func (e expectedCharge) fits(transaction *monarch.Transaction) bool {
	for _, amount := range e.amounts {
		if math.Abs(amount+transaction.Amount) <= 0.011 {
			return e.daysFrom(transaction) <= 5
		}
	}
	return false
}

// expectedCharges returns the charges that the unsynced orders still have to match.
func (c *TransactionClaims) expectedCharges() []expectedCharge {
	synced := make(map[string]bool)
	for _, orders := range c.owners {
		for id := range orders {
			synced[id] = true
		}
	}
	var expected []expectedCharge
	fetched := make(map[string]bool, len(c.unsynced))
	for _, order := range c.unsynced {
		id := order.GetID()
		fetched[id] = true
		if synced[id] {
			continue
		}
		// Looking up charges can take a request, so do it once.
		if _, ok := c.charges[id]; !ok {
			charges, known := chargesOf(order)
			c.charges[id] = charges
			if !known {
				c.chargesUnknown[id] = true
			}
		}
		expected = append(expected, c.charges[id]...)
	}
	for _, e := range c.unmatched {
		if !synced[e.orderID] && !fetched[e.orderID] {
			expected = append(expected, e)
		}
	}
	return expected
}

// chargesOf returns the bank charges of an order. These are card charges, which
// can differ from the order total. If they cannot be read, it returns the total
// and false.
func chargesOf(order providers.Order) ([]expectedCharge, bool) {
	known, sum := true, -1 // the index of the sum in amounts
	amounts := [][]float64{{order.GetTotal()}}
	if charged, ok := order.(interface{ GetFinalCharges() ([]float64, error) }); ok {
		final, err := charged.GetFinalCharges()
		switch {
		case err == nil:
			amounts = nil
			reported := 0.0
			for _, amount := range final {
				amounts = append(amounts, []float64{amount})
				reported += amount
			}
			if len(final) > 1 {
				sum = len(amounts)
				amounts = append(amounts, []float64{reported})
			}
			// Amazon can report a charge later than the bank does. Gift cards reduce
			// the charge, but some promotions do not.
			if partly, ok := order.(interface{ GetNonBankAmount() (float64, error) }); ok {
				if nonBank, err := partly.GetNonBankAmount(); err == nil {
					if rest := order.GetTotal() - reported; rest-nonBank > 0.011 {
						amounts = append(amounts, []float64{rest - nonBank, rest})
					}
				}
			}
		case errors.Is(err, amazonprovider.ErrGiftCardOrder) || strings.Contains(err.Error(), "no positive charges found"):
			amounts = nil
		default:
			known = false
		}
	}
	// The Walmart handler matches a single refund that has item detail to a credit.
	if refunded, ok := order.(interface {
		GetRefundCharges() ([]float64, error)
		GetRefundItems() ([]providers.OrderItem, error)
	}); ok {
		refunds, refundErr := refunded.GetRefundCharges()
		if refundErr == nil && len(refunds) == 1 {
			if items, itemsErr := refunded.GetRefundItems(); itemsErr == nil && len(items) > 0 {
				amounts = append(amounts, []float64{-math.Abs(refunds[0])})
			}
		}
	}
	var chargeDates []time.Time
	if dated, ok := order.(interface{ GetFinalChargeDates() []time.Time }); ok {
		chargeDates = dated.GetFinalChargeDates()
	}
	charges := make([]expectedCharge, len(amounts))
	for i := range amounts {
		charges[i] = expectedCharge{orderID: order.GetID(), amounts: amounts[i], dates: []time.Time{order.GetDate()}, sum: i == sum}
		if i < len(chargeDates) && !chargeDates[i].IsZero() {
			charges[i].dates = append(charges[i].dates, chargeDates[i])
		}
	}
	return charges, known
}

// withoutNeedlessSums leaves out the sum of an order's charges if each charge can
// get a transaction that no other order needs.
func withoutNeedlessSums(charges []expectedCharge, transactions []*monarch.Transaction) []expectedCharge {
	var needed []expectedCharge
	for _, e := range charges {
		if e.sum {
			var all, ofOthers []expectedCharge
			for _, other := range charges {
				if other.sum {
					continue
				}
				all = append(all, other)
				if other.orderID != e.orderID {
					ofOthers = append(ofOthers, other)
				}
			}
			if mostMatches(all, transactions)-mostMatches(ofOthers, transactions) == len(all)-len(ofOthers) {
				continue
			}
		}
		needed = append(needed, e)
	}
	return needed
}

// mostMatches returns how many of the charges can each get a transaction of
// their own.
func mostMatches(charges []expectedCharge, transactions []*monarch.Transaction) int {
	return mostPairs(len(charges), len(transactions), func(i, j int) bool { return charges[i].fits(transactions[j]) })
}

// mostPairs returns how many of n items can each get one of m others that fits.
func mostPairs(n, m int, fits func(i, j int) bool) int {
	takenBy := make([]int, m)
	for j := range takenBy {
		takenBy[j] = -1
	}
	var place func(i int, tried []bool) bool
	place = func(i int, tried []bool) bool {
		for j := range takenBy {
			if tried[j] || !fits(i, j) {
				continue
			}
			tried[j] = true
			if takenBy[j] < 0 || place(takenBy[j], tried) {
				takenBy[j] = i
				return true
			}
		}
		return false
	}
	count := 0
	for i := range n {
		if place(i, make([]bool, m)) {
			count++
		}
	}
	return count
}

// rivalFor returns an unsynced order that is at least as close to a possible
// replacement as the order of r, if taking it would leave an unsynced order
// without a transaction. Otherwise it returns "". The charge of r may have been
// canceled, and the transaction may be the other order's.
func (c *TransactionClaims) rivalFor(r recordedTransaction, match *monarch.Transaction, transactions []*monarch.Transaction) string {
	if carriesNotes(match, r.record) {
		return ""
	}
	taken := c.taken()
	var others []*monarch.Transaction
	for _, transaction := range transactions {
		if transaction != nil && transaction.ID != match.ID && !transaction.IsSplitTransaction && !taken[transaction.ID] && c.tied[transaction.ID] == nil {
			others = append(others, transaction)
		}
	}
	rival := ""
	charges := withoutNeedlessSums(c.expectedCharges(), others)
	for _, e := range charges {
		if e.fits(match) && e.daysFrom(match) <= calendarDays(r.orderDate, match.Date.Time) {
			rival = e.orderID
			break
		}
	}
	if rival == "" {
		return ""
	}
	if mostMatches(charges, others) == mostMatches(charges, append([]*monarch.Transaction{match}, others...)) {
		return ""
	}
	return rival
}

// calendarDays returns the whole days between two dates, or 0 if one is unknown.
func calendarDays(a, b time.Time) int {
	if a.IsZero() || b.IsZero() {
		return 0
	}
	day := func(t time.Time) time.Time { return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC) }
	return int(math.Abs(day(a).Sub(day(b)).Hours()) / 24)
}

// takenByStranger reports whether transactionID, where Monarch redirects the
// record's transaction, belongs to an order that was not recorded with the same
// pending transaction.
func (c *TransactionClaims) takenByStranger(record *storage.ProcessingRecord, transactionID string) bool {
	for _, owner := range c.otherOwners(record.OrderID, transactionID) {
		if !c.owners[record.TransactionID][owner] {
			return true
		}
	}
	return false
}

// taken returns every transaction that an order owns or may own. One that an
// order already owns cannot also replace another of its transactions.
func (c *TransactionClaims) taken() map[string]bool {
	return c.usedFor()
}

// setResolution claims the transaction that was found and remembers the outcome
// for reconcileStoredOrder. Reconciliation saves a new ID for the order's main
// transaction; other rows have nothing to reconcile, so theirs is saved here.
func (o *Orchestrator) setResolution(claims *TransactionClaims, r recordedTransaction, res resolution, dryRun bool) {
	orderID := r.record.OrderID
	recordedID := r.record.TransactionID
	claims.resolved[recordedKey{orderID, recordedID}] = res
	if res.state == resolutionFound {
		claims.claim(orderID, res.transaction.ID)
	}
	if r.row == nil {
		return
	}
	if res.state != resolutionFound || res.transaction.ID == recordedID {
		if res.state != resolutionFound {
			o.logger.Debug("Could not find an order's secondary transaction in Monarch",
				"order_id", orderID, "transaction_id", recordedID, "role", r.row.Role, "error", res.err)
		}
		return
	}
	if r.row.Role == storage.OrderTransactionRoleRefund {
		addTo(claims.refunds, orderID, res.transaction.ID)
	}
	if res.inferred {
		return // a guess is made again each time, and reported
	}
	o.logger.Info("Secondary transaction posted under a new ID",
		"order_id", orderID, "previous_transaction_id", recordedID, "transaction_id", res.transaction.ID, "role", r.row.Role)
	if dryRun {
		return
	}
	row := *r.row
	row.RunID, row.TransactionID, row.Amount = o.runID, res.transaction.ID, res.transaction.Amount
	if err := o.storage.RetargetOrderTransaction(recordedID, &row); err != nil {
		o.logger.Warn("Failed to save the new ID of a secondary transaction",
			"order_id", orderID, "transaction_id", res.transaction.ID, "error", err)
	}
}

// hold keeps the possible replacements of a recorded transaction from other
// orders. They can be pending too: a bank may replace one pending transaction
// with another before it posts.
func (c *TransactionClaims) hold(r recordedTransaction, transactions []*monarch.Transaction) {
	holds := false
	for _, candidate := range replacementCandidates(r.record, transactions, nil, true) {
		if len(c.owners[candidate.ID]) == 0 && !c.merging[candidate.ID] {
			addTo(c.held, candidate.ID, r.record.OrderID)
			if r.row != nil && r.row.Role == storage.OrderTransactionRoleRefund {
				addTo(c.heldAsRefund, candidate.ID, r.record.OrderID)
			}
			holds = true
		}
	}
	if holds {
		c.holding = append(c.holding, r)
	}
}

// keeps reports whether a recorded transaction is still unsettled. It stops being
// so when -force matches its order again.
func (c *TransactionClaims) keeps(r recordedTransaction) bool {
	switch res := c.resolved[r.key()]; res.state {
	case resolutionFound:
		return c.owners[res.transaction.ID][r.record.OrderID]
	case resolutionConflict:
		return c.owners[r.record.TransactionID][r.record.OrderID]
	}
	for _, orders := range c.held {
		if orders[r.record.OrderID] {
			return true
		}
	}
	return false
}

// reportHolding names the orders that keep transactions from others, or whose own
// was taken, and that no run has reported. Without it, an order could wait for one
// of those transactions for no visible reason.
func (o *Orchestrator) reportHolding(claims *TransactionClaims, opts Options, result *Result) {
	for _, r := range claims.holding {
		orderID, key := r.record.OrderID, recordedKey{orderID: r.record.OrderID}
		if r.row != nil {
			key = r.key()
		}
		if claims.reported[key] || !claims.keeps(r) {
			continue
		}
		claims.reported[key] = true
		record := *r.record
		if !r.orderDate.IsZero() {
			record.OrderDate = r.orderDate
		}
		res := claims.resolved[r.key()]
		outcome, reason := o.unresolvedReason(&record, res)
		if r.row != nil {
			reason = fmt.Sprintf("%s transaction %s: %s", r.row.Role, record.TransactionID, reason)
		}
		if res.state != resolutionConflict {
			reason += " (until this is settled, other orders cannot match what may be its transaction)"
		}
		result.SkippedCount++
		o.recordOrderReport(result, opts, OrderReport{
			OrderID:    orderID,
			OrderDate:  record.OrderDate,
			OrderTotal: record.OrderTotal,
			Outcome:    outcome,
			Reason:     reason,
		})
	}
}

// warnLeftBehind says that a re-match changed nothing on the earlier transactions.
func (o *Orchestrator) warnLeftBehind(dryRun bool, transactionIDs []string, orderIDs ...string) {
	if !dryRun && len(transactionIDs) > 0 {
		o.logger.Warn("Order moved to another transaction; the earlier one keeps its category, notes and splits. `itemize undo` restores both if it has a snapshot of the earlier one; otherwise correct that one in Monarch",
			"order_ids", orderIDs, "earlier_transactions", transactionIDs)
	}
}

// unresolvedReason explains why an order's recorded transaction has no known
// place in Monarch and, where waiting may not help, what to do.
func (o *Orchestrator) unresolvedReason(record *storage.ProcessingRecord, res resolution) (OrderOutcome, string) {
	switch res.state {
	case resolutionReadFailed:
		return OutcomeSkipped, "could not resolve cached Monarch transaction; will retry"
	case resolutionConflict:
		if res.shared {
			return OutcomeSkipped, fmt.Sprintf("its pending transaction posted as %s, and so did that of order %s, so Monarch cannot say whose it is; if it is this order's, %s; otherwise %s",
				res.transaction.ID, strings.Join(res.takenBy, ", "), undoHint(res.takenBy...), undoHint(record.OrderID))
		}
		return OutcomeSkipped, fmt.Sprintf("its pending transaction posted as %s, which order %s already took; %s",
			res.transaction.ID, strings.Join(res.takenBy, ", "), undoHint(res.takenBy...))
	case resolutionAmbiguous:
		reason := "pending replacement is ambiguous: several posted transactions fit equally well; "
		if !res.canRematch {
			return OutcomeSkipped, reason + "they are too far from the order date to match again, so run `itemize undo " + record.OrderID + "` and categorize the right one in Monarch yourself"
		}
		return OutcomeSkipped, reason + undoHint(append([]string{record.OrderID}, res.alsoUndo...)...)
	case resolutionContested:
		if res.rivalFetchFailed {
			return OutcomeSkipped, fmt.Sprintf("its pending transaction is gone, and %s may belong to it or to order %s, whose charge lookup failed; sync again including order %s before assuming whose charge it is",
				res.transaction.ID, res.rival, res.rival)
		}
		if res.rivalSynced {
			return OutcomeSkipped, fmt.Sprintf("its pending transaction is gone, and %s may belong to it or to order %s, whose transaction is gone too; this settles when the other charge posts. If one of the orders was canceled, run `itemize undo %s` or `itemize undo %s` for that one, then sync again",
				res.transaction.ID, res.rival, record.OrderID, res.rival)
		}
		return OutcomeSkipped, fmt.Sprintf("its pending transaction is gone, and %s may belong to it or to order %s; this settles when the other charge posts. If order %s will never post, run a sync without -dry-run that includes it, then `itemize unmatched dismiss %s`. If this order's charge was canceled, run `itemize undo %s`, then %s (with -account if that order is in another account)",
			res.transaction.ID, res.rival, res.rival, res.rival, record.OrderID, o.matchOrderCommand(res.rival))
	case resolutionFound:
		return OutcomeSkipped, fmt.Sprintf("its pending transaction is gone, and %s is assumed to have replaced it; if that is wrong, %s",
			res.transaction.ID, undoHint(record.OrderID))
	}
	if IsOrderStale(record.OrderDate, o.nowTime()) {
		return OutcomePending, "previously matched transaction missing in Monarch; if canceled or changed, " + undoHint(record.OrderID)
	}
	return OutcomePending, "previously matched transaction missing in Monarch; awaiting posted replacement"
}

// resolutionFor returns where a synced order's transaction is now, looking it up
// if prepareClaims has not.
func (o *Orchestrator) resolutionFor(
	ctx context.Context,
	record *storage.ProcessingRecord,
	transactions []*monarch.Transaction,
	used map[string]bool,
	dryRun bool,
) (resolution, *TransactionClaims, error) {
	key := recordedKey{record.OrderID, record.TransactionID}
	claims := o.claims
	if claims != nil {
		if res, ok := claims.resolved[key]; ok {
			if res.state == resolutionFound {
				// An earlier account's run may have found it; it can have changed since.
				res = o.refreshed(ctx, res, transactions)
			}
			return res, claims, nil
		}
	}
	claims = NewTransactionClaims()
	for id := range used {
		owners := []string{"another order"} // only without prepareClaims
		if o.claims != nil {
			owners = o.claims.otherOwners(record.OrderID, id)
			for holder := range o.claims.held[id] {
				owners = append(owners, holder)
			}
		}
		for _, owner := range owners {
			claims.claim(owner, id)
		}
	}
	claims.claim(record.OrderID, record.TransactionID)
	err := o.resolveRecords(ctx, claims, []*storage.ProcessingRecord{record}, transactions, dryRun)
	return claims.resolved[key], claims, err
}

// refreshed returns res with its transaction as this run's list has it, or as
// Monarch returns it if the list does not. If Monarch has no transaction under
// that ID now, reconciliation waits for the next sync to look again.
func (o *Orchestrator) refreshed(ctx context.Context, res resolution, transactions []*monarch.Transaction) resolution {
	id := res.transaction.ID
	details, err := o.transactionByID(ctx, id, transactions)
	switch {
	case err != nil:
	case details == nil || details.Transaction == nil || details.ID != id:
		err = fmt.Errorf("transaction %s changed since it was resolved", id)
	default:
		res.transaction = details.Transaction
		return res
	}
	return resolution{state: resolutionReadFailed, err: err}
}

// matchOrderCommand tells how to match one order. Walmart cannot look up a
// single order, and Costco only a warehouse receipt, so for them it is a sync
// that reaches back to the order.
func (o *Orchestrator) matchOrderCommand(orderID string) string {
	switch name := o.provider.Name(); name {
	case "walmart", "costco":
		return fmt.Sprintf("`itemize %s -days N`, with N reaching back to order %s", name, orderID)
	default:
		return fmt.Sprintf("`itemize %s -order-id %s`", name, orderID)
	}
}

// undoHint tells how to match orders afresh after their claims went wrong.
func undoHint(orderIDs ...string) string {
	commands := make([]string, len(orderIDs))
	for i, id := range orderIDs {
		commands[i] = "`itemize undo " + id + "`"
	}
	return "run " + strings.Join(commands, " and ") + ", then sync again"
}
