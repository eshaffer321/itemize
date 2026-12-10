package handlers

import (
	"encoding/json"
	"strings"
	"time"

	walmartprovider "github.com/eshaffer321/itemize/internal/adapters/providers/walmart"
)

// saveLedgerIfAvailable extracts and saves ledger data if storage is configured
func (h *WalmartHandler) saveLedgerIfAvailable(order WalmartOrder) {
	// Skip if no storage configured
	if h.ledgerStorage == nil {
		return
	}

	// Try to get the raw ledger from the concrete type
	walmartOrder, ok := order.(*walmartprovider.Order)
	if !ok {
		h.logger.Debug("Cannot save ledger - order is not a Walmart provider order")
		return
	}

	rawLedger := walmartOrder.GetRawLedger()
	if rawLedger == nil {
		h.logger.Debug("Cannot save ledger - no ledger data available")
		return
	}

	// Convert the raw ledger to LedgerData
	ledgerData := h.convertToLedgerData(order.GetID(), rawLedger)

	// Save it
	if err := h.ledgerStorage.SaveLedger(ledgerData, h.syncRunID); err != nil {
		h.logger.Warn("Failed to save ledger data",
			"order_id", order.GetID(),
			"error", err)
	} else {
		h.logger.Debug("Saved ledger data",
			"order_id", order.GetID(),
			"charge_count", ledgerData.ChargeCount)
	}
}

// convertToLedgerData converts raw Walmart ledger to the handler's LedgerData format
func (h *WalmartHandler) convertToLedgerData(orderID string, rawLedger interface{}) *LedgerData {
	ledgerData := &LedgerData{
		OrderID:  orderID,
		Provider: "walmart",
		IsValid:  true,
	}

	// Use reflection-free approach with type assertion
	// The rawLedger is *walmartclient.OrderLedger
	type walmartLedger struct {
		OrderID        string
		PaymentMethods []struct {
			PaymentType  string
			CardType     string
			LastFour     string
			FinalCharges []float64
			ChargedDates []time.Time
			TotalCharged float64
		}
	}

	// Marshal to JSON and back to extract the data
	// This avoids importing the walmart client in handlers
	rawJSON, err := json.Marshal(rawLedger)
	if err != nil {
		h.logger.Warn("Failed to marshal ledger JSON", "error", err)
		return ledgerData
	}
	ledgerData.RawJSON = string(rawJSON)

	// Parse for payment method extraction
	var parsed walmartLedger
	if err := json.Unmarshal(rawJSON, &parsed); err != nil {
		h.logger.Warn("Failed to parse ledger JSON", "error", err)
		return ledgerData
	}

	// Collect payment method types and charges
	var paymentTypes []string
	totalCharged := 0.0
	chargeCount := 0
	hasRefunds := false

	for _, pm := range parsed.PaymentMethods {
		paymentTypes = append(paymentTypes, pm.PaymentType)
		totalCharged += pm.TotalCharged

		pmData := PaymentMethodData{
			PaymentType:  pm.PaymentType,
			CardType:     pm.CardType,
			CardLastFour: pm.LastFour,
			FinalCharges: pm.FinalCharges,
			ChargedDates: pm.ChargedDates,
			TotalCharged: pm.TotalCharged,
		}
		ledgerData.PaymentMethods = append(ledgerData.PaymentMethods, pmData)

		for _, charge := range pm.FinalCharges {
			if charge > 0 {
				chargeCount++
			} else if charge < 0 {
				hasRefunds = true
			}
		}
	}

	ledgerData.TotalCharged = totalCharged
	ledgerData.ChargeCount = chargeCount
	ledgerData.PaymentMethodTypes = strings.Join(paymentTypes, ",")
	ledgerData.HasRefunds = hasRefunds

	return ledgerData
}
