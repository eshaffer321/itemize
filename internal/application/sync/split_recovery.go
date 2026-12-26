package sync

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	walmartprovider "github.com/eshaffer321/itemize/internal/adapters/providers/walmart"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// recoveredSplit is a split that an unrecorded order's earlier run applied.
type recoveredSplit struct {
	startedSplit
	snapshotTxnID   string // differs from transaction.ID if a pending one has posted
	transaction     *monarch.Transaction
	holdRefundCount int // non-zero for single-tx Walmart orders with inline refunds left unapplied
}

// findStartedSplit looks for a split that an earlier run started for an
// unrecorded order. Monarch may have applied it even though that run stopped or
// got an error.
//
// If the live splits are the ones itemize sent, it returns them for
// finishRecoveredSplit. If they differ, they are the user's own, and if another
// order reserved the transaction in this run, they may be that order's. It then
// returns the transaction so that the order is skipped instead of being matched
// to another one. Otherwise both are nil and the order is processed as usual.
//
// Amazon and Walmart orders can span several transactions, which one logged
// split cannot restore, so multi-snapshot orders are left out. Two cases are
// allowed:
//   - An unfinished merge with nothing left to delete: its charges are merged
//     into one transaction, and only a split of that one is looked for.
//     Leftovers are deleted before a split is sent, so a split that reported
//     an error leaves such a record.
//   - A single-transaction order with no unfinished merge and exactly one
//     active matched snapshot. For Walmart, recovery only finalizes when
//     GetRefundCharges is empty; orders with refund charges return
//     holdRefundCount > 0 so recoverStartedSplit finishes pending metadata,
//     reserves the transaction, and reports an error leaving the order
//     unfinalized instead of silently skipping inline refunds.
func (o *Orchestrator) findStartedSplit(ctx context.Context, order providers.Order, stored *storage.ProcessingRecord, usedTransactionIDs map[string]bool) (*recoveredSplit, *monarch.Transaction, error) {
	if o.reconciliationClient == nil {
		return nil, nil, nil
	}
	snapshots, err := o.storage.GetTransactionSnapshots(order.GetID())
	if err != nil {
		return nil, nil, fmt.Errorf("load snapshots: %w", err)
	}
	if len(snapshots) == 0 {
		return nil, nil, nil
	}
	onlyMerged := ""
	_, amazon := handlers.AsAmazonOrder(order)
	walmartOrder, walmart := handlers.AsWalmartOrder(order)
	var merge *storage.MultiDeliveryInfo
	if amazon || walmart {
		merge = storedUnfinishedMerge(stored)
		if merge != nil {
			if len(merge.UndeletedTransactionIDs) > 0 {
				return nil, nil, nil
			}
			onlyMerged = merge.ConsolidatedTransactionID
		} else if len(snapshots) != 1 || snapshots[0].Role != storage.SnapshotRoleMatched {
			return nil, nil, nil
		}
	}
	calls, err := o.storage.GetAPICallsByOrderID(order.GetID())
	if err != nil {
		return nil, nil, fmt.Errorf("load logged Monarch calls: %w", err)
	}
	claims, err := o.storage.TransactionClaims()
	if err != nil {
		return nil, nil, fmt.Errorf("load transactions claimed by other orders: %w", err)
	}
	claimed := make(map[string]bool, len(claims))
	for _, claim := range claims {
		if claim.OrderID != order.GetID() {
			claimed[claim.TransactionID] = true
		}
	}

	var notOurs *monarch.Transaction
	for _, snapshot := range snapshots {
		if onlyMerged != "" && snapshot.TransactionID != onlyMerged {
			continue
		}
		started := startedSplits(calls, snapshot)
		if len(started) == 0 {
			continue
		}
		details, err := o.transactionByID(ctx, snapshot.TransactionID, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("check started split on transaction %s: %w", snapshot.TransactionID, err)
		}
		if details == nil || details.Transaction == nil {
			continue
		}
		transaction := details.Transaction
		if claimed[transaction.ID] {
			continue
		}
		live, err := o.reconciliationClient.GetSplits(ctx, transaction.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("check started split on transaction %s: %w", transaction.ID, err)
		}
		if len(live) == 0 {
			continue
		}
		if !usedTransactionIDs[transaction.ID] || o.skippedSplits[transaction.ID] {
			for _, split := range started {
				if cachedSplitsMatch(split.splits, live) {
					if walmart && merge == nil {
						refunds, refundErr := walmartOrder.GetRefundCharges()
						if refundErr != nil && !errors.Is(refundErr, walmartprovider.ErrPaymentPending) {
							return nil, nil, fmt.Errorf("check Walmart refund charges for split recovery: %w", refundErr)
						}
						if len(refunds) > 0 {
							return &recoveredSplit{
								startedSplit:    split,
								snapshotTxnID:   snapshot.TransactionID,
								transaction:     transaction,
								holdRefundCount: len(refunds),
							}, nil, nil
						}
					}
					return &recoveredSplit{startedSplit: split, snapshotTxnID: snapshot.TransactionID, transaction: transaction}, nil, nil
				}
			}
		}
		notOurs = transaction
	}
	return nil, notOurs, nil
}

func (o *Orchestrator) markSkippedSplit(transaction *monarch.Transaction) {
	if transaction == nil {
		return
	}
	if o.skippedSplits == nil {
		o.skippedSplits = make(map[string]bool)
	}
	o.skippedSplits[transaction.ID] = true
}

// finishRecoveredSplit completes the review flag, tags and owner and records the
// order. It never writes splits, so an edit made meanwhile is safe. The record is
// saved last: if this run stops too, the next one recovers the order again.
func (o *Orchestrator) finishRecoveredSplit(ctx context.Context, order providers.Order, split *recoveredSplit, record *storage.ProcessingRecord) error {
	orderID, transaction := order.GetID(), split.transaction
	delete(o.skippedSplits, transaction.ID) // now owned by this order
	if o.syncMeta.OwnerUserID != nil {
		// Undo restores the owner only if the snapshot says it was changed.
		if err := o.storage.RetargetTransactionSnapshot(orderID, split.snapshotTxnID, split.snapshotTxnID, true); err != nil {
			return fmt.Errorf("mark owner change for undo: %w", err)
		}
	}
	// Recovery never runs again once the order is recorded, so a review flag,
	// owner or tag that could not be written must stop it here.
	if _, err := o.ensureReconciledMetadata(ctx, record, transaction); err != nil {
		return fmt.Errorf("finish recovered split: %w", err)
	}
	txns := o.orderTransactionsForResult(order, record, &handlers.ProcessResult{Transaction: transaction})
	if err := o.storage.SaveRecordWithTransactions(record, txns); err != nil {
		if o.claims != nil {
			o.claims.unsaved[orderID] = true
		}
		return wrapLedgerSaveError(false, fmt.Errorf("save recovered record: %w", err))
	}
	if o.claims != nil {
		delete(o.claims.unsaved, orderID)
	}
	if transaction.ID != split.snapshotTxnID {
		if err := o.storage.RetargetTransactionSnapshot(orderID, split.snapshotTxnID, transaction.ID, false); err != nil {
			o.logger.Warn("Failed to retarget transaction snapshot after recovery", "order_id", orderID, "transaction_id", transaction.ID, "error", err)
		}
	}
	o.resolveUnmatched(orderID, transaction.ID, o.nowTime())
	return nil
}

// startedSplit is a split request itemize logged before sending it, with the
// review decision it made for the order.
type startedSplit struct {
	runID       int64
	splits      []storage.SplitDetail
	needsReview bool
}

// startedSplits returns the splits that itemize started on the snapshot's
// transaction since the snapshot was taken, newest run first.
func startedSplits(calls []storage.APICall, snapshot storage.TransactionSnapshot) []startedSplit {
	isWrite := func(call storage.APICall, method string) bool {
		return call.Method == method && call.Phase == "intent" && !call.DryRun &&
			call.TransactionID == snapshot.TransactionID && call.RunID >= snapshot.RunID
	}

	// The review flag is written right after the splits. If a run stopped in
	// between, its decision is unknown and the order should be reviewed.
	reviewByRun := make(map[int64]bool)
	for _, call := range calls {
		var params monarch.UpdateTransactionParams
		if isWrite(call, "Transactions.Update") &&
			json.Unmarshal([]byte(call.RequestJSON), &params) == nil && params.NeedsReview != nil {
			reviewByRun[call.RunID] = *params.NeedsReview
		}
	}

	var started []startedSplit
	for _, call := range calls {
		var sent []*monarch.TransactionSplit
		if !isWrite(call, "Transactions.UpdateSplits") ||
			json.Unmarshal([]byte(call.RequestJSON), &sent) != nil || len(sent) == 0 {
			continue
		}
		needsReview, known := reviewByRun[call.RunID]
		started = append(started, startedSplit{
			runID:       call.RunID,
			splits:      convertSplitsWithDetails(sent, nil),
			needsReview: needsReview || !known,
		})
	}
	slices.SortStableFunc(started, func(a, b startedSplit) int { return cmp.Compare(b.runID, a.runID) })
	return started
}

func (o *Orchestrator) recoveredRecord(order providers.Order, split *recoveredSplit) *storage.ProcessingRecord {
	items := convertOrderItems(order.GetItems())
	if split.needsReview {
		// ensureReconciledMetadata derives the review flag from the items.
		for i := range items {
			items[i].Source = categorizer.SourceLLM
			items[i].NeedsReview = true
		}
	}
	status := "success"
	if split.transaction.Pending {
		status = provisionalStatus
	}
	record := &storage.ProcessingRecord{
		RunID:             o.runID,
		OrderID:           order.GetID(),
		Provider:          order.GetProviderName(),
		TransactionID:     split.transaction.ID,
		TransactionAmount: split.transaction.Amount,
		OrderDate:         order.GetDate(),
		OrderTotal:        order.GetTotal(),
		OrderSubtotal:     order.GetSubtotal(),
		OrderTax:          order.GetTax(),
		OrderTip:          order.GetTip(),
		ItemCount:         len(items),
		SplitCount:        len(split.splits),
		ProcessedAt:       time.Now(),
		Status:            status,
		Items:             items,
		Splits:            split.splits,
	}
	o.populateRecordAudit(order, record)
	return record
}
