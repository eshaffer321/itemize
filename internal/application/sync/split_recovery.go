package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// recoverStartedSplit looks for a split that an earlier run started for an
// unrecorded order. Monarch may have applied it even though that run stopped or
// got an error.
//
// If the live splits are the ones itemize sent, it returns a provisional record
// to finish through reconcileStoredOrder. If they differ, they are the user's
// own, and it returns the split transaction so that the order is skipped instead
// of being matched to another transaction. Otherwise both are nil and the order
// is processed as usual.
//
// Amazon and Walmart orders can span several transactions, which one logged
// split cannot restore, so they are left out.
func (o *Orchestrator) recoverStartedSplit(ctx context.Context, order providers.Order) (*storage.ProcessingRecord, *monarch.Transaction, error) {
	if o.reconciliationClient == nil {
		return nil, nil, nil
	}
	if _, ok := handlers.AsAmazonOrder(order); ok {
		return nil, nil, nil
	}
	if _, ok := handlers.AsWalmartOrder(order); ok {
		return nil, nil, nil
	}
	snapshots, err := o.storage.GetTransactionSnapshots(order.GetID())
	if err != nil {
		return nil, nil, fmt.Errorf("load snapshots: %w", err)
	}
	if len(snapshots) == 0 {
		return nil, nil, nil
	}
	calls, err := o.storage.GetAPICallsByOrderID(order.GetID())
	if err != nil {
		return nil, nil, fmt.Errorf("load logged Monarch calls: %w", err)
	}
	claimed, err := o.storage.ClaimedTransactionIDs(order.GetID())
	if err != nil {
		return nil, nil, fmt.Errorf("load transactions claimed by other orders: %w", err)
	}

	var userSplit *monarch.Transaction
	for _, snapshot := range snapshots {
		started := startedSplits(calls, snapshot)
		if len(started) == 0 {
			continue
		}
		details, err := o.reconciliationClient.GetTransaction(ctx, snapshot.TransactionID)
		if errors.Is(err, monarch.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("check started split on transaction %s: %w", snapshot.TransactionID, err)
		}
		if details == nil || details.Transaction == nil || claimed[details.Transaction.ID] {
			continue
		}
		live, err := o.reconciliationClient.GetSplits(ctx, details.Transaction.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("check started split on transaction %s: %w", details.Transaction.ID, err)
		}
		if len(live) == 0 {
			continue
		}
		for _, split := range started {
			if cachedSplitsMatch(split.splits, live) {
				return o.recoveredRecord(order, snapshot.TransactionID, details.Transaction.Amount, split), nil, nil
			}
		}
		userSplit = details.Transaction
	}
	return nil, userSplit, nil
}

// startedSplit is a split request itemize logged before sending it, with the
// review decision it made for the order.
type startedSplit struct {
	splits      []storage.SplitDetail
	needsReview bool
}

// startedSplits returns the splits that itemize started on the snapshot's
// transaction since the snapshot was taken.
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
			splits:      convertSplitsWithDetails(sent, nil),
			needsReview: needsReview || !known,
		})
	}
	return started
}

func (o *Orchestrator) recoveredRecord(order providers.Order, transactionID string, amount float64, split startedSplit) *storage.ProcessingRecord {
	items := convertOrderItems(order.GetItems())
	if split.needsReview {
		// Reconciliation derives the review flag from the items.
		for i := range items {
			items[i].Source = categorizer.SourceLLM
			items[i].NeedsReview = true
		}
	}
	record := &storage.ProcessingRecord{
		RunID:             o.runID,
		OrderID:           order.GetID(),
		Provider:          order.GetProviderName(),
		TransactionID:     transactionID,
		TransactionAmount: amount,
		OrderDate:         order.GetDate(),
		OrderTotal:        order.GetTotal(),
		OrderSubtotal:     order.GetSubtotal(),
		OrderTax:          order.GetTax(),
		OrderTip:          order.GetTip(),
		ItemCount:         len(items),
		SplitCount:        len(split.splits),
		ProcessedAt:       time.Now(),
		Status:            provisionalStatus,
		Items:             items,
		Splits:            split.splits,
	}
	o.populateRecordAudit(order, record)
	return record
}
