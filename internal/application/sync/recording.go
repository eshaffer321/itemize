package sync

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// convertOrderItems converts provider order items to storage order items
func convertOrderItems(items []providers.OrderItem) []storage.OrderItem {
	if items == nil {
		return nil
	}

	result := make([]storage.OrderItem, len(items))
	for i, item := range items {
		result[i] = storage.OrderItem{
			Name:       item.GetName(),
			Quantity:   item.GetQuantity(),
			UnitPrice:  item.GetUnitPrice(),
			TotalPrice: item.GetPrice(),
			SKU:        strings.TrimSpace(item.GetSKU()),
			Category:   item.GetCategory(),
		}
	}
	return result
}

// attachItemCategorizations enriches stored OrderItem rows with categorization
// provenance (Source, Confidence, Category) so pending-to-posted reconciliation
// can preserve the original NeedsReview decision without calling the LLM again.
func applyItemCategorization(dst *storage.OrderItem, cat categorizer.ItemCategorization) {
	dst.Source = cat.Source
	dst.CacheSource = cat.CacheSource
	dst.Confidence = cat.Confidence
	dst.CategoryID = cat.CategoryID
	dst.NeedsReview = cat.NeedsReview
	dst.Unmapped = cat.CategoryID == "" && cat.Source != ""
	if dst.Category == "" && cat.CategoryName != "" {
		dst.Category = cat.CategoryName
	}
}

func attachItemCategorizations(
	stored []storage.OrderItem,
	catItems []categorizer.Item,
	cats []categorizer.ItemCategorization,
) []storage.OrderItem {
	if len(stored) == 0 || len(cats) == 0 {
		return stored
	}
	if len(cats) == len(stored) {
		for i := range stored {
			applyItemCategorization(&stored[i], cats[i])
		}
		return stored
	}

	// Partial-shipment orders (e.g. Amazon): match categorized items by name in order.
	used := make([]bool, len(cats))
	for i := range stored {
		for j, cat := range cats {
			if used[j] {
				continue
			}
			name := cat.ItemName
			if j < len(catItems) && catItems[j].Name != "" {
				name = catItems[j].Name
			}
			if name == stored[i].Name {
				used[j] = true
				applyItemCategorization(&stored[i], cat)
				break
			}
		}
	}
	return stored
}

// convertSplitsWithDetails converts monarch splits to storage split details,
// attaching category names and per-split items when handler provenance is available.
func convertSplitsWithDetails(splits []*monarch.TransactionSplit, res *handlers.ProcessResult) []storage.SplitDetail {
	if splits == nil {
		return nil
	}

	itemsByCat := make(map[string][]storage.OrderItem)
	nameByCat := make(map[string]string)
	if res != nil {
		for i, item := range res.CategorizedItems {
			if i >= len(res.Categorizations) {
				break
			}
			cat := res.Categorizations[i]
			qty := float64(item.Quantity)
			if qty <= 0 {
				qty = 1
			}
			itemsByCat[cat.CategoryID] = append(itemsByCat[cat.CategoryID], storage.OrderItem{
				Name:       item.Name,
				Quantity:   qty,
				UnitPrice:  item.Price / qty,
				TotalPrice: item.Price,
				SKU:        strings.TrimSpace(item.SKU),
				Category:   item.RetailerCategory,
			})
			if cat.CategoryName != "" {
				nameByCat[cat.CategoryID] = cat.CategoryName
			}
		}
	}

	result := make([]storage.SplitDetail, len(splits))
	for i, split := range splits {
		catName := nameByCat[split.CategoryID]
		if catName == "" && split.Category != nil {
			catName = split.Category.Name
		}
		result[i] = storage.SplitDetail{
			CategoryID:   split.CategoryID,
			CategoryName: catName,
			Amount:       split.Amount,
			Items:        itemsByCat[split.CategoryID],
			Notes:        split.Notes,
		}
	}
	return result
}

// Recording and audit trail functions for the sync orchestrator.
// These handle persisting processing results and API call logs to storage.

// recordError records a processing error to storage. merge is the unfinished
// merge the failure left, if any; otherwise the order keeps the one its record
// already has.
func (o *Orchestrator) recordError(order providers.Order, errorMsg string, result *handlers.ProcessResult, merge *handlers.UnfinishedMerge) {
	if o.storage != nil {
		record := &storage.ProcessingRecord{
			RunID:         o.runID,
			OrderID:       order.GetID(),
			Provider:      order.GetProviderName(),
			OrderDate:     order.GetDate(),
			OrderTotal:    order.GetTotal(),
			OrderSubtotal: order.GetSubtotal(),
			OrderTax:      order.GetTax(),
			OrderTip:      order.GetTip(),
			ItemCount:     len(order.GetItems()),
			ProcessedAt:   time.Now(),
			Status:        "failed",
			ErrorMessage:  errorMsg,
			Items:         convertOrderItems(order.GetItems()),
		}
		if result != nil {
			record.MatchDiagnosticsJSON = result.MatchDiagnosticsJSON
			record.CategoryID = result.CategoryID
			record.CategoryName = result.CategoryName
			record.MonarchNotes = result.MonarchNotes
		}
		o.populateRecordAudit(order, record)
		if err := setUnfinishedMerge(record, merge); err != nil {
			o.logger.Error("Not saving error record, which could lose the order's unfinished merge", "order_id", order.GetID(), "error", err)
			return
		}
		if err := o.storage.SaveRecord(record); err != nil {
			o.logger.Error("Failed to save error record", "order_id", order.GetID(), "error", err)
		}
	}
}

// recordPending records an order that is pending (not yet charged/shipped)
// This allows tracking without blocking retries on future syncs
func (o *Orchestrator) recordPending(order providers.Order, reason string) {
	if err := o.recordStatus(order, "pending", reason); err != nil {
		o.logger.Error("Failed to save pending record", "order_id", order.GetID(), "error", err)
	}
}

// recordSkipped updates a prior pending order once a permanent skip confirms no
// bank transaction will ever exist to match.
func (o *Orchestrator) recordSkipped(order providers.Order, reason string) error {
	if err := o.recordStatus(order, "skipped", reason); err != nil {
		o.logger.Error("Failed to save skipped record", "order_id", order.GetID(), "error", err)
		return err
	}
	return nil
}

func (o *Orchestrator) recordStatus(order providers.Order, status, reason string) error {
	if o.storage == nil {
		return nil
	}
	record := &storage.ProcessingRecord{
		RunID:         o.runID,
		OrderID:       order.GetID(),
		Provider:      order.GetProviderName(),
		OrderDate:     order.GetDate(),
		OrderTotal:    order.GetTotal(),
		OrderSubtotal: order.GetSubtotal(),
		OrderTax:      order.GetTax(),
		OrderTip:      order.GetTip(),
		ItemCount:     len(order.GetItems()),
		ProcessedAt:   time.Now(),
		Status:        status,
		ErrorMessage:  reason,
		Items:         convertOrderItems(order.GetItems()),
	}
	o.populateRecordAudit(order, record)
	return o.storage.SaveRecord(record)
}

// recordSuccessWithResult records a successful processing with optional handler result.
// It returns a non-nil error if saving the processing record or its owned transactions fails.
func (o *Orchestrator) recordSuccessWithResult(
	order providers.Order,
	transaction *monarch.Transaction,
	splits []*monarch.TransactionSplit,
	dryRun bool,
	result *handlers.ProcessResult,
) error {
	if o.storage != nil {
		itemsToRecord := order.GetItems()
		if result != nil && len(result.RecordedItems) > 0 {
			itemsToRecord = result.RecordedItems
		}
		record := &storage.ProcessingRecord{
			RunID:         o.runID,
			OrderID:       order.GetID(),
			Provider:      order.GetProviderName(),
			OrderDate:     order.GetDate(),
			OrderTotal:    order.GetTotal(),
			OrderSubtotal: order.GetSubtotal(),
			OrderTax:      order.GetTax(),
			OrderTip:      order.GetTip(),
			ItemCount:     len(itemsToRecord),
			SplitCount:    len(splits),
			ProcessedAt:   time.Now(),
			Status:        "success",
			DryRun:        dryRun,
			Items:         convertOrderItems(itemsToRecord),
			Splits:        convertSplitsWithDetails(splits, result),
		}

		// Add transaction info if available
		if transaction != nil {
			record.TransactionID = transaction.ID
			record.TransactionAmount = transaction.Amount
			if transaction.Pending && !dryRun {
				// Pending feed rows can be replaced with a new transaction ID
				// when they post. Keep the cached categorization provisional so
				// a later sync resolves and verifies the posted transaction.
				record.Status = "provisional"
			}
		}
		if dryRun {
			record.Status = "dry-run"
		}

		// Add audit trail data from handler result
		if result != nil {
			record.CategoryID = result.CategoryID
			record.CategoryName = result.CategoryName
			record.MonarchNotes = result.MonarchNotes
			record.MatchDiagnosticsJSON = result.MatchDiagnosticsJSON
			if len(result.Categorizations) > 0 {
				record.Items = attachItemCategorizations(record.Items, result.CategorizedItems, result.Categorizations)
			}
			if len(result.ReconciledTransactions) > 0 {
				record.SplitCount = len(result.ReconciledTransactions)
			}
		}

		o.populateRecordAudit(order, record)

		if o.claims != nil {
			delete(o.claims.unsaved, order.GetID())
		}
		if o.claims != nil && result != nil {
			for _, refund := range result.Refunds {
				if refund.Transaction != nil {
					addTo(o.claims.refunds, order.GetID(), refund.Transaction.ID)
				}
			}
		}
		var saveErr error
		if !dryRun && result != nil {
			txns := o.orderTransactionsForResult(order, record, result)
			saveErr = o.storage.SaveRecordWithTransactions(record, txns)
		} else {
			saveErr = o.storage.SaveRecord(record)
		}
		if saveErr != nil {
			o.logger.Error("Failed to save success record", "order_id", order.GetID(), "error", saveErr)
			if o.claims != nil {
				o.claims.unsaved[order.GetID()] = true
			}
			return fmt.Errorf("save processing record: %w", saveErr) // what the order owns must agree with its record
		}
	}
	return nil
}

func (o *Orchestrator) populateRecordAudit(order providers.Order, record *storage.ProcessingRecord) {
	if rawData := order.GetRawData(); rawData != nil {
		if rawJSON, err := json.Marshal(rawData); err == nil {
			record.RawOrderJSON = string(rawJSON)
		}
	}

	if feesData := extractFeesBreakdown(order); feesData != "" {
		record.OrderFeesJSON = feesData
	}
}

// orderTransactionsForResult builds the order_transactions rows representing
// what the order owns now.
func (o *Orchestrator) orderTransactionsForResult(order providers.Order, record *storage.ProcessingRecord, result *handlers.ProcessResult) []storage.OrderTransaction {
	if result == nil {
		return nil
	}
	var txns []storage.OrderTransaction
	add := func(txn *monarch.Transaction, role, categoryID, categoryName, notes string) {
		txns = append(txns, storage.OrderTransaction{
			RunID:         o.runID,
			OrderID:       order.GetID(),
			TransactionID: txn.ID,
			Role:          role,
			Amount:        txn.Amount,
			CategoryID:    categoryID,
			CategoryName:  categoryName,
			Notes:         notes,
		})
	}
	if len(result.ReconciledTransactions) > 0 {
		for _, txn := range result.ReconciledTransactions {
			if txn != nil {
				add(txn, "reconciled", "", "", txn.Notes)
			}
		}
	} else {
		if result.Transaction != nil {
			add(result.Transaction, "matched", record.CategoryID, record.CategoryName, record.MonarchNotes)
		}
		for _, refund := range result.Refunds {
			if refund.Transaction == nil || (result.Transaction != nil && refund.Transaction.ID == result.Transaction.ID) {
				continue
			}
			add(refund.Transaction, storage.OrderTransactionRoleRefund, "", "", refund.Transaction.Notes)
		}
	}
	return txns
}

// recordPendingRefundTransactions persists refund rows without superseding any
// active matched association (for example when -force runs on an already-synced
// order whose purchase is outside the current window).
func (o *Orchestrator) recordPendingRefundTransactions(order providers.Order, result *handlers.ProcessResult) error {
	if o.storage == nil || result == nil {
		return nil
	}
	stored, err := o.storage.GetRecord(order.GetID())
	if err != nil {
		return fmt.Errorf("load processing record: %w", err)
	}
	for _, refund := range result.Refunds {
		if refund.Transaction == nil {
			continue
		}
		if stored != nil && stored.TransactionID == refund.Transaction.ID {
			continue
		}
		notes := refund.MonarchNotes
		if notes == "" {
			notes = refund.Transaction.Notes
		}
		row := &storage.OrderTransaction{
			RunID:         o.runID,
			OrderID:       order.GetID(),
			TransactionID: refund.Transaction.ID,
			Role:          storage.OrderTransactionRoleRefund,
			Amount:        refund.Transaction.Amount,
			CategoryID:    refund.CategoryID,
			CategoryName:  refund.CategoryName,
			Notes:         notes,
		}
		if err := o.storage.RetargetOrderTransaction(refund.Transaction.ID, row); err != nil {
			o.logger.Error("Failed to save refund transaction", "order_id", order.GetID(), "transaction_id", refund.Transaction.ID, "error", err)
			if o.claims != nil {
				o.claims.unsaved[order.GetID()] = true
			}
			return fmt.Errorf("save refund transaction: %w", err)
		}
		if o.claims != nil {
			addTo(o.claims.refunds, order.GetID(), refund.Transaction.ID)
		}
	}
	return nil
}

// extractFeesBreakdown extracts fee breakdown from provider-specific order data
func extractFeesBreakdown(order providers.Order) string {
	rawData := order.GetRawData()
	if rawData == nil {
		return ""
	}

	// Try to extract fees from the raw data structure
	// Different providers have different fee structures
	type feesExtractor interface {
		GetFees() interface{}
	}

	if extractor, ok := rawData.(feesExtractor); ok {
		if fees := extractor.GetFees(); fees != nil {
			if feesJSON, err := json.Marshal(fees); err == nil {
				return string(feesJSON)
			}
		}
	}

	// Fallback: try to extract from a map structure
	if dataMap, ok := rawData.(map[string]interface{}); ok {
		if priceDetails, ok := dataMap["priceDetails"].(map[string]interface{}); ok {
			if fees, ok := priceDetails["fees"]; ok {
				if feesJSON, err := json.Marshal(fees); err == nil {
					return string(feesJSON)
				}
			}
		}
	}

	return ""
}
