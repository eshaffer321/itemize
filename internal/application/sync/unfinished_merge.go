package sync

import (
	"context"
	"errors"
	"fmt"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// storedUnfinishedMerge returns the unfinished merge record keeps, or nil.
func storedUnfinishedMerge(record *storage.ProcessingRecord) *storage.MultiDeliveryInfo {
	if record == nil {
		return nil
	}
	info, err := record.GetMultiDeliveryInfo()
	if err != nil || info == nil || !info.UnfinishedMerge || info.ConsolidatedTransactionID == "" {
		return nil
	}
	return info
}

// keepUnfinishedMerge sets the unfinished merge on record, a record that does
// not finish the order: a failure, a pending order or a dry run. merge is the
// one this run left, if any. Otherwise the merge the order's stored record
// keeps carries over, so the next sync can still finish it by ID. An error
// means the stored record could not be read, and record must not replace it.
func (o *Orchestrator) keepUnfinishedMerge(record *storage.ProcessingRecord, merge *handlers.UnfinishedMerge) error {
	var info *storage.MultiDeliveryInfo
	if merge != nil {
		info = &storage.MultiDeliveryInfo{
			UnfinishedMerge:           true,
			ConsolidatedTransactionID: merge.Merged,
			UndeletedTransactionIDs:   merge.Undeleted,
			MergedTotal:               merge.Total,
		}
	} else {
		stored, err := o.storage.GetRecord(record.OrderID)
		if err != nil {
			return fmt.Errorf("load the order's record to keep its unfinished merge: %w", err)
		}
		info = storedUnfinishedMerge(stored)
	}
	if info == nil {
		return nil
	}
	if err := record.SetMultiDeliveryInfo(info); err != nil {
		return fmt.Errorf("set unfinished merge: %w", err)
	}
	return nil
}

// withUnfinishedMerge passes the handler the unfinished merge stored with the
// order's last failure, along with those of its transactions that Monarch
// still has. A recorded transaction missing from this run's list is looked up
// by ID, and taken as deleted only when Monarch reports it not found.
func (o *Orchestrator) withUnfinishedMerge(
	ctx context.Context,
	order providers.Order,
	record *storage.ProcessingRecord,
	transactions []*monarch.Transaction,
) (context.Context, error) {
	info := storedUnfinishedMerge(record)
	if info == nil {
		return ctx, nil
	}
	ids := append([]string{info.ConsolidatedTransactionID}, info.UndeletedTransactionIDs...)
	present := make([]*monarch.Transaction, 0, len(ids))
	for _, id := range ids {
		txn, err := o.currentTransaction(ctx, id, transactions)
		if err != nil {
			return ctx, fmt.Errorf("check transaction %s of the unfinished merge into %s: %w", id, info.ConsolidatedTransactionID, err)
		}
		if txn != nil {
			present = append(present, txn)
		}
	}
	o.logger.Debug("Found unfinished multi-delivery merge",
		"order_id", order.GetID(),
		"merged_transaction_id", info.ConsolidatedTransactionID,
		"recorded_undeleted", info.UndeletedTransactionIDs,
		"still_in_monarch", len(present))
	merge := handlers.UnfinishedMerge{
		Merged:    info.ConsolidatedTransactionID,
		Undeleted: info.UndeletedTransactionIDs,
		Total:     info.MergedTotal,
	}
	return handlers.WithUnfinishedMerge(ctx, merge, present), nil
}

// currentTransaction returns transaction id from this run's list, or from
// Monarch when the list does not have it. It returns nil when Monarch has no
// transaction under that ID.
func (o *Orchestrator) currentTransaction(ctx context.Context, id string, transactions []*monarch.Transaction) (*monarch.Transaction, error) {
	for _, txn := range transactions {
		if txn != nil && txn.ID == id {
			return txn, nil
		}
	}
	if o.reconciliationClient == nil {
		return nil, errors.New("no Monarch client to look it up")
	}
	details, err := o.reconciliationClient.GetTransaction(ctx, id)
	if errors.Is(err, monarch.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if details == nil || details.Transaction == nil || details.ID != id {
		return nil, fmt.Errorf("monarch returned no transaction %s", id)
	}
	return details.Transaction, nil
}
