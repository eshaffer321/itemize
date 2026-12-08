package homedepot

import (
	"fmt"
	"math"
	"strings"
	"time"

	hdgo "github.com/keithah/homedepot-go"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
)

// Order wraps a Home Depot OrderDetail and its originating OrderSummary
// to implement providers.Order. The summary is retained because in-store
// orders don't populate orderNumber on the detail — the store/transaction
// composite from the summary is used as the stable ID instead.
type Order struct {
	summary hdgo.OrderSummary
	detail  hdgo.OrderDetail
}

// GetID returns a stable unique identifier, used as the dedup key in
// processing_records. Online orders use orderNumber. In-store receipts have
// no orderNumber, so the ID is the full receipt identity homedepot-go needs to
// fetch the receipt: store, register, normalized sale date, and transaction
// ID. Transaction IDs repeat across registers and days, so dropping any part
// could make a second purchase look already processed.
//
// Returns "" when the identity is incomplete; FetchOrders rejects those
// orders rather than persisting an ambiguous key.
func (o *Order) GetID() string {
	if id := summaryID(o.summary); id != "" {
		return id
	}
	return strings.TrimSpace(o.detail.OrderNumber)
}

// summaryID derives the dedup ID from an order-history summary alone, so
// incomplete identities can be rejected before fetching details and
// -order-id lookups can match without fetching every order.
func summaryID(s hdgo.OrderSummary) string {
	if len(s.OrderNumbers) > 0 {
		if n := strings.TrimSpace(s.OrderNumbers[0]); n != "" {
			return n
		}
	}
	store := strings.TrimSpace(s.StoreNumber)
	register := strings.TrimSpace(s.RegisterNumber)
	txn := strings.TrimSpace(s.TransactionID)
	day := normalizeSaleDate(s.SalesDate)
	if store == "" || register == "" || txn == "" || day == "" {
		return ""
	}
	return fmt.Sprintf("hd-instore-%s-%s-%s-%s", store, register, day, txn)
}

// isOnlineOrder reports whether the summary has an order number. In-store
// receipts are identified by store, register, date and transaction instead.
func isOnlineOrder(s hdgo.OrderSummary) bool {
	return len(s.OrderNumbers) > 0 && strings.TrimSpace(s.OrderNumbers[0]) != ""
}

// normalizeSaleDate reduces Home Depot's salesDate (RFC3339, millisecond, or
// date-only) to YYYY-MM-DD so the same receipt always yields the same ID.
func normalizeSaleDate(raw string) string {
	t := parseSalesDate(strings.TrimSpace(raw))
	if t.IsZero() {
		return ""
	}
	return t.Format("2006-01-02")
}

func parseSalesDate(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05.000Z", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t
		}
	}
	return time.Time{}
}

// GetDate parses the ISO-8601 salesDate the API returns. Home Depot has
// been observed to use full RFC3339 timestamps and date-only strings;
// try both.
func (o *Order) GetDate() time.Time {
	raw := o.detail.SalesDate
	if raw == "" {
		raw = o.summary.SalesDate
	}
	return parseSalesDate(raw)
}

// GetTotal returns the amount charged for the order: the order-history
// total. Returned items reduce the detail grand total (to 0 for a full
// return), but the original card charge in Monarch stays the summary total.
// Without a summary total, the charge is the detail grand total plus what
// was returned (returnTotal is negative).
func (o *Order) GetTotal() float64 {
	if o.summary.TotalAmount > 0 {
		return o.summary.TotalAmount
	}
	return o.detail.GrandTotalAmount - o.detail.ReturnTotal
}

func (o *Order) GetSubtotal() float64 { return o.detail.SubTotalAmount }
func (o *Order) GetTax() float64      { return o.detail.TaxTotalAmount }

// GetTip returns 0 — Home Depot doesn't have driver tips.
func (o *Order) GetTip() float64 { return 0 }

// GetFees returns the sum of shipping and delivery charges. Home Depot
// reports these separately on the order detail.
func (o *Order) GetFees() float64 {
	return o.detail.ShippingCharge + o.detail.DeliveryCharge
}

// GetItems flattens line items across every fulfillment group, dropping
// fully cancelled lines: they were never charged and carry no price.
func (o *Order) GetItems() []providers.OrderItem {
	all := o.detail.AllLineItems()
	out := make([]providers.OrderItem, 0, len(all))
	for i := range all {
		it := &OrderItem{item: all[i]}
		if all[i].CancelledQuantity > 0 && it.GetQuantity() <= 0 && it.GetPrice() <= 0 {
			continue
		}
		out = append(out, it)
	}
	return out
}

// GetProviderName returns the provider key ("homedepot"), matching
// Provider.Name(), the CLI name, and categorizer rule `provider:` values.
// Provider.DisplayName() stays "Home Depot" for Monarch merchant matching.
func (o *Order) GetProviderName() string { return "homedepot" }

// GetRawData exposes the underlying detail for handlers that want to peek
// at provider-specific fields.
func (o *Order) GetRawData() interface{} { return o.detail }

// OrderItem wraps a single homedepot-go LineItem to implement
// providers.OrderItem.
type OrderItem struct {
	item hdgo.LineItem
}

// GetName combines brand and description when both are present. Home Depot
// listings frequently split them ("RIDGID" + "18V Cordless Drill"), and
// concatenating gives the categorizer better signal than either alone.
func (i *OrderItem) GetName() string {
	brand := strings.TrimSpace(i.item.BrandName)
	desc := strings.TrimSpace(i.item.Description)
	switch {
	case brand != "" && desc != "":
		return brand + " " + desc
	case desc != "":
		return desc
	default:
		return brand
	}
}

// GetPrice returns what the line was originally charged. Returned units
// leave totalPrice (a fully returned line reports 0) and move to
// returnedTotalPrice, but the card charge in Monarch is the original one.
func (i *OrderItem) GetPrice() float64 { return i.item.TotalPrice + i.item.ReturnedTotalPrice }

// GetQuantity returns the charged quantity: units ordered minus units
// cancelled. Returned units still count, matching GetPrice. Without
// orginalOrderedQuantity it falls back to currentQuantity, which Pro accounts
// report already net of cancellations; the line total tells the two apart.
func (i *OrderItem) GetQuantity() float64 {
	if i.item.OriginalOrderedQty > 0 {
		return math.Max(i.item.OriginalOrderedQty-i.item.CancelledQuantity, 0)
	}
	current := i.item.PurchasedQuantity()
	if i.item.UnitPrice > 0 && math.Round(i.item.UnitPrice*i.item.CurrentQuantity*100) == math.Round(i.item.TotalPrice*100) {
		current = i.item.CurrentQuantity
	}
	return current + i.item.ReturnedQuantity
}

// GetUnitPrice returns the per-unit price.
func (i *OrderItem) GetUnitPrice() float64 { return i.item.UnitPrice }

// GetDescription returns the item description.
func (i *OrderItem) GetDescription() string { return i.item.Description }

// GetSKU prefers Home Depot's own thdSku (globally unique on
// homedepot.com) and falls back to skuNumber, then modelNumber.
func (i *OrderItem) GetSKU() string {
	switch {
	case i.item.THDSKU != "":
		return i.item.THDSKU
	case i.item.SKUNumber != "":
		return i.item.SKUNumber
	default:
		return i.item.ModelNumber
	}
}

// GetCategory returns "" — Home Depot's line-item response doesn't carry
// a category we can map cleanly to Monarch. The LLM categorizer does the
// mapping downstream.
func (i *OrderItem) GetCategory() string { return "" }

// GetOrderReference returns a human-readable reference for Monarch notes:
// the online order number, or the in-store receipt identity.
func (o *Order) GetOrderReference() string {
	if o == nil {
		return ""
	}
	if n := strings.TrimSpace(o.detail.OrderNumber); n != "" {
		return "Order #" + n
	}
	s := o.summary
	if len(s.OrderNumbers) > 0 {
		if n := strings.TrimSpace(s.OrderNumbers[0]); n != "" {
			return "Order #" + n
		}
	}
	store := strings.TrimSpace(s.StoreNumber)
	register := strings.TrimSpace(s.RegisterNumber)
	txn := strings.TrimSpace(s.TransactionID)
	day := normalizeSaleDate(s.SalesDate)
	if store == "" || register == "" || txn == "" || day == "" {
		return ""
	}
	return fmt.Sprintf("Receipt: store %s, register %s, transaction %s (%s)", store, register, txn, day)
}

var _ providers.OrderReferenceProvider = (*Order)(nil)
