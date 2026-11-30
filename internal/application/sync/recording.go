package sync

import (
	"encoding/json"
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
			Category:   item.GetCategory(),
		}
	}
	return result
}

// attachItemCategorizations enriches stored OrderItem rows with categorization
// provenance (Source, Confidence, Category) so pending-to-posted reconciliation
// can preserve the original NeedsReview decision without calling the LLM again.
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
			stored[i].Source = cats[i].Source
			stored[i].Confidence = cats[i].Confidence
			stored[i].CategoryID = cats[i].CategoryID
			stored[i].Unmapped = cats[i].Source == categorizer.SourceLLM && cats[i].CategoryID == ""
			if stored[i].Category == "" && cats[i].CategoryName != "" {
				stored[i].Category = cats[i].CategoryName
			}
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
				stored[i].Source = cat.Source
				stored[i].Confidence = cat.Confidence
				stored[i].CategoryID = cat.CategoryID
				stored[i].Unmapped = cat.Source == categorizer.SourceLLM && cat.CategoryID == ""
				if stored[i].Category == "" && cat.CategoryName != "" {
					stored[i].Category = cat.CategoryName
				}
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

// recordError records a processing error to storage
func (o *Orchestrator) recordError(order providers.Order, errorMsg string, result *handlers.ProcessResult) {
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
		if err := o.storage.SaveRecord(record); err != nil {
			o.logger.Error("Failed to save error record", "order_id", order.GetID(), "error", err)
		}
	}
}

// recordPending records an order that is pending (not yet charged/shipped)
// This allows tracking without blocking retries on future syncs
func (o *Orchestrator) recordPending(order providers.Order, reason string) {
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
			Status:        "pending",
			ErrorMessage:  reason,
			Items:         convertOrderItems(order.GetItems()),
		}
		o.populateRecordAudit(order, record)
		if err := o.storage.SaveRecord(record); err != nil {
			o.logger.Error("Failed to save pending record", "order_id", order.GetID(), "error", err)
		}
	}
}

// recordSuccessWithResult records a successful processing with optional handler result and multi-delivery info
func (o *Orchestrator) recordSuccessWithResult(
	order providers.Order,
	transaction *monarch.Transaction,
	splits []*monarch.TransactionSplit,
	confidence float64,
	dryRun bool,
	result *handlers.ProcessResult,
	multiDeliveryInfo *storage.MultiDeliveryInfo,
) {
	if o.storage != nil {
		itemsToRecord := order.GetItems()
		if result != nil && len(result.RecordedItems) > 0 {
			itemsToRecord = result.RecordedItems
		}
		record := &storage.ProcessingRecord{
			RunID:           o.runID,
			OrderID:         order.GetID(),
			Provider:        order.GetProviderName(),
			OrderDate:       order.GetDate(),
			OrderTotal:      order.GetTotal(),
			OrderSubtotal:   order.GetSubtotal(),
			OrderTax:        order.GetTax(),
			OrderTip:        order.GetTip(),
			ItemCount:       len(itemsToRecord),
			SplitCount:      len(splits),
			ProcessedAt:     time.Now(),
			Status:          "success",
			MatchConfidence: confidence,
			DryRun:          dryRun,
			Items:           convertOrderItems(itemsToRecord),
			Splits:          convertSplitsWithDetails(splits, result),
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

		// Add multi-delivery metadata if provided
		if multiDeliveryInfo != nil {
			if err := record.SetMultiDeliveryInfo(multiDeliveryInfo); err != nil {
				o.logger.Error("Failed to set multi-delivery info", "error", err)
			}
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

		if err := o.storage.SaveRecord(record); err != nil {
			o.logger.Error("Failed to save success record", "order_id", order.GetID(), "error", err)
		}
		if !dryRun {
			o.recordOrderTransactions(order, record, result)
		}
	}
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

func (o *Orchestrator) recordOrderTransactions(order providers.Order, record *storage.ProcessingRecord, result *handlers.ProcessResult) {
	if o.storage == nil || result == nil {
		return
	}
	if len(result.ReconciledTransactions) > 0 {
		for _, txn := range result.ReconciledTransactions {
			if txn == nil {
				continue
			}
			if err := o.storage.SaveOrderTransaction(&storage.OrderTransaction{
				RunID:         o.runID,
				OrderID:       order.GetID(),
				TransactionID: txn.ID,
				Role:          "reconciled",
				Amount:        txn.Amount,
				Notes:         txn.Notes,
			}); err != nil {
				o.logger.Error("Failed to save reconciled order transaction", "order_id", order.GetID(), "transaction_id", txn.ID, "error", err)
			}
		}
		return
	}
	if result.Transaction != nil {
		if err := o.storage.SaveOrderTransaction(&storage.OrderTransaction{
			RunID:         o.runID,
			OrderID:       order.GetID(),
			TransactionID: result.Transaction.ID,
			Role:          "matched",
			Amount:        result.Transaction.Amount,
			CategoryID:    record.CategoryID,
			CategoryName:  record.CategoryName,
			Notes:         record.MonarchNotes,
		}); err != nil {
			o.logger.Error("Failed to save order transaction", "order_id", order.GetID(), "transaction_id", result.Transaction.ID, "error", err)
		}
	}
	for _, refund := range result.Refunds {
		if refund.Transaction == nil {
			continue
		}
		if result.Transaction != nil && refund.Transaction.ID == result.Transaction.ID {
			continue
		}
		if err := o.storage.SaveOrderTransaction(&storage.OrderTransaction{
			RunID:         o.runID,
			OrderID:       order.GetID(),
			TransactionID: refund.Transaction.ID,
			Role:          "refund",
			Amount:        refund.Transaction.Amount,
			Notes:         refund.Transaction.Notes,
		}); err != nil {
			o.logger.Error("Failed to save refund order transaction", "order_id", order.GetID(), "transaction_id", refund.Transaction.ID, "error", err)
		}
	}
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
