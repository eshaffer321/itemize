package walmart

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	walmartclient "github.com/eshaffer321/walmart-client-go/v2"
)

// ErrPaymentPending indicates a Walmart order ledger has no payment entries yet.
var ErrPaymentPending = errors.New("payment pending")

// ErrNoPositiveCharges indicates a Walmart order ledger has no positive
// credit-card charges (for example, fully refunded or paid entirely with gift cards).
var ErrNoPositiveCharges = errors.New("no positive charges found")

// Order wraps a Walmart order and implements providers.Order interface
type Order struct {
	walmartOrder *walmartclient.Order
	client       walmartLedgerClient
	logger       *slog.Logger
	ctx          context.Context
	inStore      bool

	// ledgerCache stores the order ledger to avoid duplicate API calls.
	// Note: Assumes single-threaded access per Order instance.
	// The sync orchestrator processes orders sequentially, so no mutex needed.
	ledgerCache *walmartclient.OrderLedger
}

// NewOrder wraps a Walmart order with an optional pre-fetched ledger.
func NewOrder(walmartOrder *walmartclient.Order, ledger *walmartclient.OrderLedger, logger *slog.Logger) *Order {
	return &Order{
		walmartOrder: walmartOrder,
		ledgerCache:  ledger,
		logger:       logger,
	}
}

// GetID returns the order ID
func (o *Order) GetID() string {
	return o.walmartOrder.ID
}

// GetDate returns the order date
func (o *Order) GetDate() time.Time {
	// Try multiple date formats that Walmart uses
	formats := []string{
		time.RFC3339,                   // "2006-01-02T15:04:05Z07:00"
		"2006-01-02T15:04:05.000-0700", // Walmart's format with milliseconds and timezone
		"2006-01-02T15:04:05-0700",     // Without milliseconds
		"2006-01-02",                   // Date only
	}

	for _, format := range formats {
		t, err := time.Parse(format, o.walmartOrder.OrderDate)
		if err == nil {
			return t
		}
	}

	// If all parsing fails, log warning and return zero time
	if o.logger != nil {
		o.logger.Warn("failed to parse order date with all formats",
			slog.String("order_id", o.walmartOrder.ID),
			slog.String("date_string", o.walmartOrder.OrderDate))
	}
	return time.Time{}
}

// GetTotal returns the total order amount (including tip if present)
func (o *Order) GetTotal() float64 {
	if o.walmartOrder.PriceDetails == nil {
		return 0.0
	}

	total := 0.0

	// Start with grand total
	if o.walmartOrder.PriceDetails.GrandTotal != nil {
		total = o.walmartOrder.PriceDetails.GrandTotal.Value
	}

	// Add driver tip if present
	if o.walmartOrder.PriceDetails.DriverTip != nil {
		total += o.walmartOrder.PriceDetails.DriverTip.Value
	}

	return total
}

// GetSubtotal returns the order subtotal (before tax and fees)
func (o *Order) GetSubtotal() float64 {
	if o.walmartOrder.PriceDetails == nil || o.walmartOrder.PriceDetails.SubTotal == nil {
		return 0.0
	}
	return o.walmartOrder.PriceDetails.SubTotal.Value
}

// GetTax returns the tax amount
func (o *Order) GetTax() float64 {
	if o.walmartOrder.PriceDetails == nil || o.walmartOrder.PriceDetails.TaxTotal == nil {
		return 0.0
	}
	return o.walmartOrder.PriceDetails.TaxTotal.Value
}

// GetTip returns the driver tip amount
func (o *Order) GetTip() float64 {
	if o.walmartOrder.PriceDetails == nil || o.walmartOrder.PriceDetails.DriverTip == nil {
		return 0.0
	}
	return o.walmartOrder.PriceDetails.DriverTip.Value
}

// GetFees returns the sum of all fees
func (o *Order) GetFees() float64 {
	if o.walmartOrder.PriceDetails == nil {
		return 0.0
	}

	total := 0.0
	for _, fee := range o.walmartOrder.PriceDetails.Fees {
		total += fee.Value
	}
	return total
}

// GetItems returns the order items
func (o *Order) GetItems() []providers.OrderItem {
	var items []providers.OrderItem

	for _, group := range o.walmartOrder.Groups {
		for _, item := range group.Items {
			items = append(items, &OrderItem{item: item})
		}
	}

	return items
}

// GetProviderName returns the provider name
func (o *Order) GetProviderName() string {
	return "walmart"
}

// GetRawData returns the raw Walmart order data
func (o *Order) GetRawData() interface{} {
	return o.walmartOrder
}

// GetOrderReference returns a clickable Walmart order URL for online/delivery
// orders or a receipt reference for in-store receipts.
func (o *Order) GetOrderReference() string {
	if o == nil || o.walmartOrder == nil {
		return ""
	}
	id := strings.TrimSpace(o.walmartOrder.ID)
	if id == "" {
		return ""
	}
	if o.inStore || strings.EqualFold(strings.TrimSpace(o.walmartOrder.Type), "IN_STORE") {
		return fmt.Sprintf("Receipt #%s", id)
	}
	return fmt.Sprintf("https://www.walmart.com/orders/%s", url.PathEscape(id))
}

var _ providers.OrderReferenceProvider = (*Order)(nil)

// OrderItem wraps a Walmart order item and implements providers.OrderItem interface
type OrderItem struct {
	item walmartclient.OrderItem
}

// GetName returns the item name
func (i *OrderItem) GetName() string {
	if i.item.ProductInfo != nil {
		return i.item.ProductInfo.Name
	}
	return ""
}

// GetPrice returns the line price (total for this item including quantity)
func (i *OrderItem) GetPrice() float64 {
	if i.item.PriceInfo != nil && i.item.PriceInfo.LinePrice != nil {
		return i.item.PriceInfo.LinePrice.Value
	}
	return 0.0
}

// GetQuantity returns the item quantity
func (i *OrderItem) GetQuantity() float64 {
	return i.item.Quantity
}

// GetUnitPrice returns the unit price
func (i *OrderItem) GetUnitPrice() float64 {
	if i.item.PriceInfo != nil && i.item.PriceInfo.UnitPrice != nil {
		return i.item.PriceInfo.UnitPrice.Value
	}
	return 0.0
}

// GetSKU returns the item SKU
func (i *OrderItem) GetSKU() string {
	if i.item.ProductInfo != nil {
		return i.item.ProductInfo.USItemID
	}
	return ""
}

// GetCategory returns the item category (if available from provider)
func (i *OrderItem) GetCategory() string {
	// Walmart API doesn't provide category in order items
	return ""
}

// GetFinalCharges returns the actual bank charges for this order
// Returns multiple charges for multi-delivery orders
// Uses cached ledger result to avoid duplicate API calls
func (o *Order) GetFinalCharges() ([]float64, error) {
	ledger, err := o.getLedger()
	if err != nil {
		return nil, err
	}

	// Extract and validate charges
	if len(ledger.PaymentMethods) == 0 {
		if charge, ok := o.inStoreCreditCardCharge(); ok {
			if o.logger != nil {
				o.logger.Debug("Using completed in-store order total because Walmart ledger is empty",
					"order_id", o.GetID(),
					"charge", charge)
			}
			return []float64{charge}, nil
		}
		return nil, fmt.Errorf("order not yet charged (%w)", ErrPaymentPending)
	}

	// Collect positive charges from credit card payment methods only
	// Gift cards don't appear in bank transactions, so skip them
	var positiveCharges []float64
	for _, pm := range ledger.PaymentMethods {
		// Only include credit card charges (bank transactions)
		// Gift cards and store credit don't appear in bank statements
		if pm.PaymentType != "CREDITCARD" {
			if o.logger != nil {
				o.logger.Debug("Skipping non-credit-card payment (won't appear in bank)",
					"order_id", o.GetID(),
					"payment_type", pm.PaymentType,
					"amount", pm.TotalCharged)
			}
			continue
		}

		// Filter to positive charges only (actual bank charges).
		// Refunds are exposed separately via GetRefundCharges.
		for _, charge := range pm.FinalCharges {
			if charge > 0 {
				positiveCharges = append(positiveCharges, charge)
			}
		}
	}

	if len(positiveCharges) == 0 {
		return nil, fmt.Errorf("%w (order may be fully refunded or paid entirely with gift card)", ErrNoPositiveCharges)
	}

	return positiveCharges, nil
}

// FullNonBankCoverage reports whether finalized non-credit-card payments (gift
// cards, store credit) cover the full order total with no credit-card payment
// method present in the ledger.
func (o *Order) FullNonBankCoverage() bool {
	ledger, err := o.getLedger()
	if err != nil || ledger == nil || len(ledger.PaymentMethods) == 0 {
		return false
	}
	expected := o.GetTotal()
	if expected <= 0 {
		return false
	}
	var nonBankTotal float64
	for _, pm := range ledger.PaymentMethods {
		if pm.PaymentType == "CREDITCARD" {
			return false
		}
		for _, charge := range pm.FinalCharges {
			if charge > 0 {
				nonBankTotal += charge
			}
		}
	}
	expectedCents := int64(math.Round(expected * 100))
	nonBankCents := int64(math.Round(nonBankTotal * 100))
	return expectedCents > 0 && nonBankCents > 0 && nonBankCents+1 >= expectedCents
}

// inStoreCreditCardCharge returns the single bank charge represented by a
// completed in-store receipt. Walmart does not populate the order-ledger API
// for these receipts, so the receipt total is the authoritative charge when
// its order payload identifies one credit-card payment method.
func (o *Order) inStoreCreditCardCharge() (float64, bool) {
	if o.walmartOrder.Type != "IN_STORE" || len(o.walmartOrder.PaymentMethods) != 1 {
		return 0, false
	}
	if o.walmartOrder.PaymentMethods[0].PaymentType != "CREDITCARD" {
		return 0, false
	}

	charge := o.GetTotal()
	return charge, charge > 0
}

// GetRefundCharges returns credit-card refunds for this order as positive amounts.
// Walmart records refunds as negative ledger entries, while Monarch records the
// corresponding bank credits as positive transactions.
func (o *Order) GetRefundCharges() ([]float64, error) {
	ledger, err := o.getLedger()
	if err != nil {
		return nil, err
	}

	if len(ledger.PaymentMethods) == 0 {
		return nil, fmt.Errorf("order not yet charged (%w)", ErrPaymentPending)
	}

	var refunds []float64
	for _, pm := range ledger.PaymentMethods {
		if pm.PaymentType != "CREDITCARD" {
			continue
		}

		for _, charge := range pm.FinalCharges {
			if charge < 0 {
				refunds = append(refunds, -charge)
			}
		}
	}

	return refunds, nil
}

// GetRefundItems returns the item(s) that Walmart explicitly marked as refunded.
func (o *Order) GetRefundItems() ([]providers.OrderItem, error) {
	refunded := o.walmartOrder.GetRefundedItems()
	items := make([]providers.OrderItem, 0, len(refunded))
	for _, item := range refunded {
		items = append(items, &OrderItem{item: item})
	}
	return items, nil
}

func (o *Order) getLedger() (*walmartclient.OrderLedger, error) {
	if o.ledgerCache != nil {
		return o.ledgerCache, nil
	}

	if o.client == nil {
		return nil, fmt.Errorf("client not available")
	}

	ctx := o.ctx
	if ctx == nil {
		ctx = context.Background()
	}

	const maxAttempts = 2
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		ledger, err := o.client.GetOrderLedger(ctx, o.GetID())
		if err == nil {
			o.ledgerCache = ledger
			return ledger, nil
		}

		lastErr = err
		if attempt == maxAttempts || !isRetryableLedgerError(ctx, err) {
			break
		}
		if o.logger != nil {
			o.logger.Warn("transient ledger request failed; retrying",
				"order_id", o.GetID(),
				"attempt", attempt,
				"error", err)
		}
	}

	return nil, fmt.Errorf("failed to get order ledger: %w", lastErr)
}

func isRetryableLedgerError(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return false
	}

	var networkErr net.Error
	return errors.As(err, &networkErr) && networkErr.Timeout()
}

// GetRawLedger returns the cached ledger data for persistence
// Returns nil if ledger hasn't been fetched yet
func (o *Order) GetRawLedger() *walmartclient.OrderLedger {
	return o.ledgerCache
}
