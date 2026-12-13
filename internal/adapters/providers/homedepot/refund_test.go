package homedepot

import (
	"context"
	"errors"
	"testing"

	hdgo "github.com/keithah/homedepot-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
)

func onlineReturn(number, date string, total float64) hdgo.OrderSummary {
	return hdgo.OrderSummary{OrderOrigin: "online", OrderNumbers: []string{number}, SalesDate: date, TotalAmount: total}
}

func linesDetail(d hdgo.OrderDetail, lines ...hdgo.LineItem) hdgo.OrderDetail {
	d.FulfillmentGroups = []hdgo.FulfillmentGroup{{LineItems: lines}}
	return d
}

// twoLineReturn is an order for a kept lamp, a returned drill ($100), returned
// paint ($50), and a returned kit component with no price of its own.
// Everything is taxed at 10%. As in real responses, the subtotal and tax stay
// those of the original order, and only the grand total drops to what was kept.
func twoLineReturn() hdgo.OrderDetail {
	return linesDetail(hdgo.OrderDetail{OrderNumber: "WN1", SalesDate: "2026-01-10", SubTotalAmount: 170, TaxTotalAmount: 17, GrandTotalAmount: 22, ReturnTotal: -165},
		hdgo.LineItem{Description: "Lamp", CurrentQuantity: 1, UnitPrice: 20, TotalPrice: 20},
		hdgo.LineItem{Description: "Drill", ReturnedQuantity: 1, ReturnedUnitPrice: 100, ReturnedTotalPrice: 100},
		hdgo.LineItem{Description: "Paint", ReturnedQuantity: 2, ReturnedUnitPrice: 25, ReturnedTotalPrice: 50},
		hdgo.LineItem{Description: "Kit component", ReturnedQuantity: 1},
	)
}

func instoreReturnSummary(total float64) hdgo.OrderSummary {
	s := instoreSummary("100", "7", "2026-02-03", "1234")
	s.TotalAmount = total
	return s
}

const instoreKey = "1234"

func fetchAll(t *testing.T, m *mockClient) []providers.Order {
	t.Helper()
	fetchResult, err := newTestProvider(m).FetchOrders(context.Background(), providers.FetchOptions{})
	orders := fetchResult.Orders
	require.NoError(t, err)
	return orders
}

func TestProvider_FetchOrders_OnlineRefund(t *testing.T) {
	orders := fetchAll(t, &mockClient{
		summaries: []hdgo.OrderSummary{onlineReturn("WN1", "2026-01-20", -165)},
		details:   map[string]hdgo.OrderDetail{"WN1": twoLineReturn()},
	})
	require.Len(t, orders, 1)
	r := orders[0]

	assert.Equal(t, "homedepot-refund:WN1", r.GetID())
	assert.Equal(t, "homedepot", r.GetProviderName())
	assert.Equal(t, "2026-01-20", r.GetDate().Format("2006-01-02"), "the return date, not the purchase date")
	assert.InDelta(t, -165, r.GetTotal(), 0.001)
	assert.InDelta(t, 150, r.GetSubtotal(), 0.001)
	assert.InDelta(t, 15, r.GetTax(), 0.001)
	assert.Zero(t, r.GetFees())

	items := r.GetItems()
	require.Len(t, items, 2, "kept and unpriced lines are left out")
	assert.Equal(t, "Drill", items[0].GetName())
	assert.InDelta(t, 100, items[0].GetPrice(), 0.001)
	assert.Equal(t, "Paint", items[1].GetName())
	assert.InDelta(t, 50, items[1].GetPrice(), 0.001)
	assert.InDelta(t, 25, items[1].GetUnitPrice(), 0.001)
	assert.InDelta(t, 2, items[1].GetQuantity(), 0.001)

	ref, ok := r.(providers.OrderReferenceProvider)
	require.True(t, ok)
	assert.Equal(t, "Order #WN1", ref.GetOrderReference())
}

// Order history can list one return twice: under the store that took it and
// under the online store.
func TestProvider_FetchOrders_DuplicateReturnEntryIsOneRefund(t *testing.T) {
	store := onlineReturn("WN1", "2026-01-20", -165)
	store.StoreNumber, store.RegisterNumber, store.TransactionID = "100", "7", "1234"
	m := &mockClient{
		summaries: []hdgo.OrderSummary{store, onlineReturn("WN1", "2026-01-20", -165)},
		details:   map[string]hdgo.OrderDetail{"WN1": twoLineReturn()},
	}
	assert.Len(t, fetchAll(t, m), 1)
	assert.Equal(t, 1, m.getOrderCalls)
}

// The purchase and its refund share an order number but are separate orders.
func TestProvider_FetchOrders_PurchaseAndRefund(t *testing.T) {
	detail := linesDetail(hdgo.OrderDetail{OrderNumber: "WN1", SubTotalAmount: 100, TaxTotalAmount: 10, ReturnTotal: -110},
		hdgo.LineItem{Description: "Drill", OriginalOrderedQty: 1, ReturnedQuantity: 1, ReturnedTotalPrice: 100})
	orders := fetchAll(t, &mockClient{
		summaries: []hdgo.OrderSummary{onlineReturn("WN1", "2026-01-20", -110), onlineReturn("WN1", "2026-01-10", 110)},
		details:   map[string]hdgo.OrderDetail{"WN1": detail},
	})
	require.Len(t, orders, 2)
	assert.Equal(t, "homedepot-refund:WN1", orders[0].GetID())
	assert.Equal(t, "WN1", orders[1].GetID())
	assert.InDelta(t, 110, orders[1].GetTotal(), 0.001)
}

func TestProvider_FetchOrders_InstoreRefund(t *testing.T) {
	detail := linesDetail(hdgo.OrderDetail{SubTotalAmount: -40, TaxTotalAmount: -4, GrandTotalAmount: -44},
		hdgo.LineItem{Description: "Hose", CurrentQuantity: 2, UnitPrice: -15, TotalPrice: -30},
		hdgo.LineItem{Description: "Gloves", CurrentQuantity: 1, UnitPrice: -10, TotalPrice: -10})
	orders := fetchAll(t, &mockClient{
		summaries: []hdgo.OrderSummary{instoreReturnSummary(-44)},
		details:   map[string]hdgo.OrderDetail{instoreKey: detail},
	})
	require.Len(t, orders, 1)
	r := orders[0]
	assert.Equal(t, "homedepot-refund:hd-instore-100-7-2026-02-03-1234", r.GetID())
	assert.InDelta(t, -44, r.GetTotal(), 0.001)
	assert.InDelta(t, 40, r.GetSubtotal(), 0.001)
	assert.InDelta(t, 4, r.GetTax(), 0.001)
	require.Len(t, r.GetItems(), 2)
	assert.InDelta(t, 30, r.GetItems()[0].GetPrice(), 0.001)
	assert.InDelta(t, 15, r.GetItems()[0].GetUnitPrice(), 0.001)
	assert.InDelta(t, 2, r.GetItems()[0].GetQuantity(), 0.001)
}

// Refunds whose items cannot be established are skipped, never guessed, and
// do not fail the fetch.
func TestProvider_FetchOrders_SkipsRefundsThatDoNotAddUp(t *testing.T) {
	returned := func(d hdgo.OrderDetail, price float64) hdgo.OrderDetail {
		return linesDetail(d, hdgo.LineItem{Description: "Drill", ReturnedQuantity: 1, ReturnedTotalPrice: price})
	}
	tests := map[string]struct {
		summary hdgo.OrderSummary
		detail  hdgo.OrderDetail
	}{
		"one of several returns": {onlineReturn("WN1", "2026-01-20", -110), twoLineReturn()},
		"online, no return total": {onlineReturn("WN1", "2026-01-20", -110),
			returned(hdgo.OrderDetail{TaxTotalAmount: 10}, 100)},
		"online, items exceed refund": {onlineReturn("WN1", "2026-01-20", -110),
			returned(hdgo.OrderDetail{TaxTotalAmount: 10, ReturnTotal: -110}, 120)},
		"online, items missing": {onlineReturn("WN1", "2026-01-20", -110),
			returned(hdgo.OrderDetail{TaxTotalAmount: 10, ReturnTotal: -110}, 50)},
		"online, item missing from a larger order": {onlineReturn("WN1", "2026-01-20", -143),
			linesDetail(hdgo.OrderDetail{TaxTotalAmount: 63, ReturnTotal: -143},
				hdgo.LineItem{Description: "Saw", CurrentQuantity: 1, TotalPrice: 500},
				hdgo.LineItem{Description: "Drill", ReturnedQuantity: 1, ReturnedTotalPrice: 100},
				hdgo.LineItem{Description: "Paint", ReturnedQuantity: 1})},
		"online, item missing within the shipping charge": {onlineReturn("WN1", "2026-01-20", -115),
			returned(hdgo.OrderDetail{TaxTotalAmount: 10, ShippingCharge: 8, ReturnTotal: -115}, 100)},
		"online, no returned items": {onlineReturn("WN1", "2026-01-20", -110),
			returned(hdgo.OrderDetail{TaxTotalAmount: 200, ReturnTotal: -110}, 0)},
		"in-store, items missing": {instoreReturnSummary(-44),
			linesDetail(hdgo.OrderDetail{SubTotalAmount: -40, TaxTotalAmount: -4, GrandTotalAmount: -44},
				hdgo.LineItem{Description: "Hose", CurrentQuantity: 1, TotalPrice: -30})},
		"in-store exchange": {instoreReturnSummary(-44),
			linesDetail(hdgo.OrderDetail{SubTotalAmount: -40, TaxTotalAmount: -4, GrandTotalAmount: -44},
				hdgo.LineItem{Description: "Hose", CurrentQuantity: 1, TotalPrice: -50},
				hdgo.LineItem{Description: "Gloves", CurrentQuantity: 1, TotalPrice: 10})},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Empty(t, fetchAll(t, &mockClient{
				summaries: []hdgo.OrderSummary{tt.summary},
				details:   map[string]hdgo.OrderDetail{"WN1": tt.detail, instoreKey: tt.detail},
			}))
		})
	}
}

// Pro history lists some uncharged orders as -0.00 or a fraction of a cent.
func TestIsReturn(t *testing.T) {
	assert.True(t, isReturn(hdgo.OrderSummary{TotalAmount: -0.01}))
	assert.False(t, isReturn(hdgo.OrderSummary{TotalAmount: -0.001}))
	assert.False(t, isReturn(hdgo.OrderSummary{TotalAmount: 5}))
}

func TestProvider_GetOrderDetails_Refund(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{onlineReturn("WN1", "2026-01-20", -165), onlineReturn("WN1", "2026-01-10", 187)},
		details:   map[string]hdgo.OrderDetail{"WN1": twoLineReturn()},
	}
	order, err := newTestProvider(m).GetOrderDetails(context.Background(), "homedepot-refund:WN1")
	require.NoError(t, err)
	assert.Equal(t, "homedepot-refund:WN1", order.GetID())
	assert.InDelta(t, -165, order.GetTotal(), 0.001)

	m.summaries = []hdgo.OrderSummary{onlineReturn("WN1", "2026-01-20", -110)}
	_, err = newTestProvider(m).GetOrderDetails(context.Background(), "homedepot-refund:WN1")
	assert.ErrorContains(t, err, "several returns")
}

// An in-store exchange charges the difference. Its returned lines have negative
// prices, which the splitter would turn into positive splits.
func TestProvider_InstoreExchangePurchaseIsSkipped(t *testing.T) {
	s := instoreReturnSummary(22)
	m := &mockClient{
		summaries: []hdgo.OrderSummary{s},
		details: map[string]hdgo.OrderDetail{instoreKey: linesDetail(hdgo.OrderDetail{SubTotalAmount: 20, TaxTotalAmount: 2, GrandTotalAmount: 22},
			hdgo.LineItem{Description: "Drill", CurrentQuantity: 1, TotalPrice: 50},
			hdgo.LineItem{Description: "Hose", CurrentQuantity: 1, TotalPrice: -30})},
	}
	assert.Empty(t, fetchAll(t, m))
	_, err := newTestProvider(m).GetOrderDetails(context.Background(), summaryID(s))
	assert.ErrorContains(t, err, "exchange")
}

// Shipping is refunded along with the items in full or not at all.
func TestNewRefundOrder_Shipping(t *testing.T) {
	for name, refund := range map[string]float64{"kept": 110, "refunded": 118} {
		t.Run(name, func(t *testing.T) {
			r, err := newRefundOrder(onlineReturn("WN1", "2026-01-20", -refund), linesDetail(
				hdgo.OrderDetail{TaxTotalAmount: 10, ShippingCharge: 8, ReturnTotal: -refund},
				hdgo.LineItem{Description: "Drill", ReturnedQuantity: 1, ReturnedTotalPrice: 100}))
			require.NoError(t, err)
			assert.InDelta(t, refund-100, r.GetTax(), 0.001)
		})
	}
}

func TestRefundID_RequiresDate(t *testing.T) {
	assert.Empty(t, refundID(onlineReturn("WN1", "", -10)))
	assert.Empty(t, refundID(onlineReturn("WN1", "soon", -10)))
}

func TestProvider_GetOrderDetails_RefundTriesDuplicateListing(t *testing.T) {
	m := &mockClient{
		summaries:    []hdgo.OrderSummary{onlineReturn("WN1", "2026-01-20", -165), onlineReturn("WN1", "2026-01-20", -165)},
		details:      map[string]hdgo.OrderDetail{"WN1": twoLineReturn()},
		detailErrSeq: map[string][]error{"WN1": {errors.New("unknown orderOrigin")}},
	}
	order, err := newTestProvider(m).GetOrderDetails(context.Background(), "homedepot-refund:WN1")
	require.NoError(t, err)
	assert.InDelta(t, -165, order.GetTotal(), 0.001)
}

// A return that cannot be read is only a warning: it must not fail a sync that
// has nothing else to do.
func TestProvider_UnreadableRefundDoesNotFailFetch(t *testing.T) {
	assert.Empty(t, fetchAll(t, &mockClient{
		summaries:    []hdgo.OrderSummary{onlineReturn("WN1", "2026-01-20", -165), onlineReturn("WN2", "", -10)},
		detailErrSeq: map[string][]error{"WN1": {errors.New("unknown orderOrigin")}},
	}))
}

// A refund that reads fine must not hide that every purchase failed: the sync
// would otherwise report success while skipping all of them.
func TestProvider_RefundDoesNotHideFailedPurchases(t *testing.T) {
	_, err := newTestProvider(&mockClient{
		summaries: []hdgo.OrderSummary{onlineReturn("WN1", "2026-01-20", -165), onlineReturn("WN2", "2026-01-21", 50), onlineReturn("WN3", "2026-01-22", 60)},
		details:   map[string]hdgo.OrderDetail{"WN1": twoLineReturn()},
		detailErrs: map[string]error{
			"WN2": errors.New("detail failed"),
			"WN3": errors.New("detail failed"),
		},
	}).FetchOrders(context.Background(), providers.FetchOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to fetch any home depot order details")
}

// Shaped like a real response for a fully returned online order (item names and
// numbers changed): the subtotal and tax stay those of the original order, the
// grand total drops to 0, a kit component has no price of its own, and the
// return is listed under two stores.
func TestProvider_FetchOrders_RealFormatFullReturn(t *testing.T) {
	ret := onlineReturn("WN9", "2025-08-25", -84.71)
	ret.StoreNumber = "632"
	sameReturn := ret
	sameReturn.StoreNumber = "8119"
	purchase := onlineReturn("WN9", "2025-07-13", 84.71)
	purchase.StoreNumber = "8119"
	detail := linesDetail(hdgo.OrderDetail{OrderNumber: "WN9", SalesDate: "2025-07-13", SubTotalAmount: 77.98, TaxTotalAmount: 6.73, GrandTotalAmount: 0, ReturnTotal: -84.71},
		hdgo.LineItem{Description: "Deadbolt", CurrentQuantity: 0, ReturnedQuantity: 1, UnitPrice: 77.98, ReturnedUnitPrice: 77.98, ReturnedTotalPrice: 77.98},
		hdgo.LineItem{Description: "Deadbolt component", CurrentQuantity: 1, ReturnedQuantity: 1},
	)
	m := &mockClient{
		summaries: []hdgo.OrderSummary{ret, sameReturn, purchase},
		details:   map[string]hdgo.OrderDetail{"WN9": detail},
	}
	orders := fetchAll(t, m)
	require.Len(t, orders, 2, "one refund and its purchase")
	assert.Equal(t, 2, m.getOrderCalls)

	refund := orders[0]
	assert.Equal(t, "homedepot-refund:WN9", refund.GetID())
	assert.InDelta(t, -84.71, refund.GetTotal(), 0.001)
	assert.InDelta(t, 77.98, refund.GetSubtotal(), 0.001)
	assert.InDelta(t, 6.73, refund.GetTax(), 0.001)
	require.Len(t, refund.GetItems(), 1, "the unpriced component is left out")
	assert.Equal(t, "Deadbolt", refund.GetItems()[0].GetName())

	assert.Equal(t, "WN9", orders[1].GetID())
	assert.InDelta(t, 84.71, orders[1].GetTotal(), 0.001)
}
