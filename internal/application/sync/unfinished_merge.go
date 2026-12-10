package sync

import (
	"context"
	"fmt"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// storedUnfinishedMerge returns the unfinished merge record keeps, or nil.
func storedUnfinishedMerge(record *storage.ProcessingRecord) *storage.MultiDeliveryInfo {
	if record == nil || !record.KeepsUnfinishedMerge() {
		return nil
	}
	info, _ := record.GetMultiDeliveryInfo()
	if info.ConsolidatedTransactionID == "" {
		return nil
	}
	return info
}

// setUnfinishedMerge records merge, the unfinished merge this run left, on
// record, a failure. With no merge, a merge the order's stored record keeps
// carries over in SaveRecord (storage.keptMultiDeliveryData).
func setUnfinishedMerge(record *storage.ProcessingRecord, merge *handlers.UnfinishedMerge) error {
	if merge == nil {
		return nil
	}
	info := &storage.MultiDeliveryInfo{
		UnfinishedMerge:           true,
		ConsolidatedTransactionID: merge.Merged,
		UndeletedTransactionIDs:   merge.Undeleted,
		UndeletedAmounts:          merge.Amounts,
		MergedTotal:               merge.Total,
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
	present := make(map[string]*monarch.Transaction, len(ids))
	for _, id := range ids {
		details, err := o.transactionByID(ctx, id, transactions)
		if err != nil {
			return ctx, fmt.Errorf("check transaction %s of the unfinished merge into %s: %w", id, info.ConsolidatedTransactionID, err)
		}
		if details != nil && details.Transaction != nil {
			present[id] = details.Transaction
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
		Amounts:   info.UndeletedAmounts,
	}
	return handlers.WithUnfinishedMerge(ctx, merge, present), nil
}
