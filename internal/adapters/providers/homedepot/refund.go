package homedepot

import (
	"errors"
	"math"
	"time"

	hdgo "github.com/keithah/homedepot-go"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
)

// refundIDPrefix keeps refund dedup IDs apart from purchases: online returns
// reuse the purchase's order number.
const refundIDPrefix = "homedepot-refund:"

// Reasons a return cannot be itemized. The refund is skipped rather than
// categorized from a guess.
var (
	errSeveralReturns   = errors.New("the order has several returns and Home Depot does not say which items belong to each refund")
	errRefundItems      = errors.New("its returned items do not add up to the refund")
	errExchangedReceipt = errors.New("the receipt is an exchange with both purchased and returned items")
)

// RefundOrder is one Home Depot return, as a providers.Order. Only the total is
// negative, which makes the matcher look for a credit. Items, subtotal and tax
// are positive; the splitter takes the sign from the Monarch transaction.
type RefundOrder struct {
	purchase Order // summary is the return entry
	items    []providers.OrderItem
	subtotal float64
}

// isReturn reports whether an order-history entry is a return. Uncharged orders
// can be listed with a total of -0.00.
func isReturn(s hdgo.OrderSummary) bool { return cents(s.TotalAmount) < 0 }

// refundID is the dedup ID for a return entry, or "" if its identity or date is
// missing (without a date it could never match a credit). An online order has
// at most one refund ID because newRefundOrder accepts only a return that is
// the order's sole return. That also collapses a return listed twice, under the
// store and online.
func refundID(s hdgo.OrderSummary) string {
	if id := summaryID(s); id != "" && normalizeSaleDate(s.SalesDate) != "" {
		return refundIDPrefix + id
	}
	return ""
}

// newRefundOrder itemizes a return. Online details describe the original order
// with its returned quantities; in-store returns have their own receipt with
// negative amounts.
func newRefundOrder(summary hdgo.OrderSummary, detail hdgo.OrderDetail) (*RefundOrder, error) {
	r := &RefundOrder{purchase: Order{summary: summary, detail: detail}}
	online := isOnlineOrder(summary)
	charged := 0.0 // all lines of an online order, returned or not
	for _, line := range detail.AllLineItems() {
		item := &refundItem{
			OrderItem: OrderItem{item: line},
			price:     -line.TotalPrice,
			unitPrice: -line.UnitPrice,
			quantity:  line.CurrentQuantity,
		}
		if online {
			item.price, item.unitPrice, item.quantity = line.ReturnedTotalPrice, line.ReturnedUnitPrice, line.ReturnedQuantity
		}
		charged += line.TotalPrice + line.ReturnedTotalPrice
		switch c := cents(item.price); {
		case c < 0:
			return nil, errExchangedReceipt
		case c == 0:
			continue // not returned, or a kit component priced on another line
		}
		r.items = append(r.items, item)
		r.subtotal += item.price
	}

	refund := -cents(summary.TotalAmount)
	if online && math.Abs(refund+cents(detail.ReturnTotal)) > 1 {
		return nil, errSeveralReturns
	}
	if len(r.items) == 0 {
		return nil, errRefundItems
	}
	// What the items don't explain must be their tax. Online, that is at most
	// their share of the order's tax, give or take a cent of rounding per line,
	// or that share plus all of the shipping. Any other rest may be a returned
	// item that is missing.
	rest := refund - cents(r.subtotal)
	if online {
		share, rounding := detail.TaxTotalAmount*r.subtotal/charged, float64(len(r.items))
		taxOnly := rest >= -1 && rest <= cents(share)+rounding
		withShipping := math.Abs(rest-cents(share+r.purchase.GetFees())) <= rounding
		if !taxOnly && !withShipping {
			return nil, errRefundItems
		}
	} else if math.Abs(rest+cents(detail.TaxTotalAmount)) > 1 {
		return nil, errRefundItems
	}
	return r, nil
}

func cents(amount float64) float64 { return math.Round(amount * 100) }

func (r *RefundOrder) GetID() string { return refundID(r.purchase.summary) }

// GetDate is the return date. Online details carry the purchase date.
func (r *RefundOrder) GetDate() time.Time { return parseSalesDate(r.purchase.summary.SalesDate) }

func (r *RefundOrder) GetTotal() float64    { return r.purchase.summary.TotalAmount }
func (r *RefundOrder) GetSubtotal() float64 { return r.subtotal }

// GetTax is the rest of the refund: tax plus any refunded shipping.
func (r *RefundOrder) GetTax() float64 {
	return math.Max(cents(-r.GetTotal()-r.subtotal)/100, 0)
}

func (r *RefundOrder) GetTip() float64                 { return 0 }
func (r *RefundOrder) GetFees() float64                { return 0 }
func (r *RefundOrder) GetItems() []providers.OrderItem { return r.items }
func (r *RefundOrder) GetProviderName() string         { return r.purchase.GetProviderName() }
func (r *RefundOrder) GetRawData() interface{}         { return r.purchase.GetRawData() }

// GetOrderReference names the original online order or the return receipt.
func (r *RefundOrder) GetOrderReference() string { return r.purchase.GetOrderReference() }

// refundItem is a returned line with positive amounts.
type refundItem struct {
	OrderItem
	price, unitPrice, quantity float64
}

func (i *refundItem) GetPrice() float64     { return i.price }
func (i *refundItem) GetUnitPrice() float64 { return i.unitPrice }
func (i *refundItem) GetQuantity() float64  { return i.quantity }

var _ providers.OrderReferenceProvider = (*RefundOrder)(nil)
