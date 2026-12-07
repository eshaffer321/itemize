package homedepot

import (
	"context"
	"math"
	"testing"
	"time"

	hdgo "github.com/keithah/homedepot-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
)

// A return shows up in order history as its own summary with a negative
// total that reuses the original order number (online) or gets its own
// receipt (in-store). itemize does not sync refunds, so returns are skipped
// without fetching details and without counting as failures.
func TestProvider_FetchOrders_SkipsReturns(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: -220.17, SalesDate: "2026-01-20"},
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 220.17, SalesDate: "2026-01-10"},
			{OrderOrigin: "#0100, Sample Store", StoreNumber: "100", RegisterNumber: "9", TransactionID: "4321", SalesDate: "2026-02-08", TotalAmount: -44.00},
		},
		details: map[string]hdgo.OrderDetail{"WN1": {OrderNumber: "WN1", GrandTotalAmount: 220.17}},
	}
	p := newTestProvider(m)

	orders, err := p.FetchOrders(context.Background(), providers.FetchOptions{})
	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.Equal(t, "WN1", orders[0].GetID())
	assert.Equal(t, 1, m.getOrderCalls, "returns must not trigger detail fetches")
}

// If order history only contains returns, the fetch is an empty success,
// not an "every order failed" error.
func TestProvider_FetchOrders_OnlyReturnsIsEmptySuccess(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: -10},
		},
	}
	p := newTestProvider(m)

	orders, err := p.FetchOrders(context.Background(), providers.FetchOptions{})
	require.NoError(t, err)
	assert.Empty(t, orders)
}

// Two summaries with the same dedup ID must yield one order per run;
// otherwise the orchestrator processes (and could split) the charge twice.
func TestProvider_FetchOrders_DeduplicatesSameID(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 10},
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 10},
		},
		details: map[string]hdgo.OrderDetail{"WN1": {OrderNumber: "WN1", GrandTotalAmount: 10}},
	}
	p := newTestProvider(m)

	orders, err := p.FetchOrders(context.Background(), providers.FetchOptions{})
	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.Equal(t, 1, m.getOrderCalls)
}

// A fully returned online order reports grandTotalAmount 0 in its details,
// but the original card charge (the summary total) is what sits in Monarch.
func TestOrder_GetTotal_FallsBackToSummaryWhenDetailTotalZero(t *testing.T) {
	o := &Order{
		summary: hdgo.OrderSummary{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 220.17},
		detail:  hdgo.OrderDetail{OrderNumber: "WN1", SubTotalAmount: 200, TaxTotalAmount: 20.17, GrandTotalAmount: 0},
	}
	assert.InDelta(t, 220.17, o.GetTotal(), 0.001)

	// Partially returned: the detail total shrinks, but the card was charged
	// the original (summary) amount.
	o.detail.GrandTotalAmount = 110.08
	assert.InDelta(t, 220.17, o.GetTotal(), 0.001, "summary total is the charge")

	// No summary total: fall back to the detail total.
	o.summary.TotalAmount = 0
	assert.InDelta(t, 110.08, o.GetTotal(), 0.001)
}

func TestOrder_GetProviderName_MatchesProviderName(t *testing.T) {
	p := newTestProvider(&mockClient{})
	assert.Equal(t, p.Name(), (&Order{}).GetProviderName())
}

// Cancelled orders were never charged; matching their summary total could
// claim an unrelated charge of the same amount.
func TestProvider_FetchOrders_SkipsCancelled(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 50, OrderStatus: "Order Canceled"},
			{OrderOrigin: "online", OrderNumbers: []string{"WN2"}, TotalAmount: 60, OrderStatus: "Delivered"},
		},
		details: map[string]hdgo.OrderDetail{"WN2": {OrderNumber: "WN2"}},
	}
	orders, err := newTestProvider(m).FetchOrders(context.Background(), providers.FetchOptions{})
	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.Equal(t, "WN2", orders[0].GetID())
	assert.Equal(t, 1, m.getOrderCalls)
}

// The dedup key must not depend on what the detail endpoint echoes back;
// FetchOrders and -order-id both key on the summary identity.
func TestOrder_GetID_UsesSummaryIdentity(t *testing.T) {
	o := &Order{
		summary: hdgo.OrderSummary{OrderOrigin: "instore", StoreNumber: "100", RegisterNumber: "7", TransactionID: "1234", SalesDate: "2026-02-03"},
		detail:  hdgo.OrderDetail{OrderNumber: "H0100-123456"},
	}
	assert.Equal(t, "hd-instore-100-7-2026-02-03-1234", o.GetID())

	o.summary = hdgo.OrderSummary{}
	assert.Equal(t, "H0100-123456", o.GetID(), "detail number only when the summary has no identity")
}

// -max limits the orders returned, counted after returns, cancellations and
// duplicates are filtered out.
func TestProvider_FetchOrders_MaxCountsAcceptedOrders(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: -10},
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 10},
			{OrderOrigin: "online", OrderNumbers: []string{"WN2"}, TotalAmount: 20},
			{OrderOrigin: "online", OrderNumbers: []string{"WN3"}, TotalAmount: 30},
		},
		details: map[string]hdgo.OrderDetail{"WN1": {OrderNumber: "WN1"}, "WN2": {OrderNumber: "WN2"}, "WN3": {OrderNumber: "WN3"}},
	}
	orders, err := newTestProvider(m).FetchOrders(context.Background(), providers.FetchOptions{MaxOrders: 2})
	require.NoError(t, err)
	require.Len(t, orders, 2)
	assert.Equal(t, "WN1", orders[0].GetID())
	assert.Equal(t, "WN2", orders[1].GetID())
	assert.Equal(t, 2, m.getOrderCalls)
}

// Order history is newest first, so a return precedes its original order.
// -order-id must resolve to the purchase, not the refund.
func TestProvider_GetOrderDetails_SkipsReturnWithSameNumber(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: -220.17, SalesDate: "2026-01-20"},
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 220.17, SalesDate: "2026-01-10"},
		},
		details: map[string]hdgo.OrderDetail{"WN1": {OrderNumber: "WN1"}},
	}
	p := newTestProvider(m)

	order, err := p.GetOrderDetails(context.Background(), "WN1")
	require.NoError(t, err)
	assert.InDelta(t, 220.17, order.GetTotal(), 0.001)
}

func TestOrder_GetOrderReference(t *testing.T) {
	online := &Order{summary: hdgo.OrderSummary{OrderOrigin: "online", OrderNumbers: []string{"WN00000001"}}, detail: hdgo.OrderDetail{OrderNumber: "WN00000001"}}
	assert.Equal(t, "Order #WN00000001", online.GetOrderReference())

	instore := &Order{summary: hdgo.OrderSummary{OrderOrigin: "#0100, Sample Store", StoreNumber: "100", RegisterNumber: "7", TransactionID: "1234", SalesDate: "2026-02-03T10:00:00.000Z"}}
	assert.Equal(t, "Receipt: store 100, register 7, transaction 1234 (2026-02-03)", instore.GetOrderReference())

	assert.Equal(t, "", (&Order{}).GetOrderReference())
	var _ providers.OrderReferenceProvider = (*Order)(nil)
}

// A partially returned order's detail reflects the reduced items, so its
// split would not add up to the original charge. Skip it rather than write
// wrong category amounts. A full return (detail total 0) keeps its original
// items and is processed.
func TestProvider_FetchOrders_SkipsPartiallyReturnedOrders(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 220.17},
			{OrderOrigin: "online", OrderNumbers: []string{"WN2"}, TotalAmount: 220.17},
			{OrderOrigin: "online", OrderNumbers: []string{"WN3"}, TotalAmount: 100},
		},
		details: map[string]hdgo.OrderDetail{
			"WN1": {OrderNumber: "WN1", SubTotalAmount: 100, TaxTotalAmount: 10.08, GrandTotalAmount: 110.08},
			"WN2": {OrderNumber: "WN2", SubTotalAmount: 200, TaxTotalAmount: 20.17, GrandTotalAmount: 0},
			"WN3": {OrderNumber: "WN3", SubTotalAmount: 92, TaxTotalAmount: 8, GrandTotalAmount: 100.005},
		},
	}
	orders, err := newTestProvider(m).FetchOrders(context.Background(), providers.FetchOptions{})
	require.NoError(t, err)
	var ids []string
	for _, o := range orders {
		ids = append(ids, o.GetID())
	}
	assert.Equal(t, []string{"WN2", "WN3"}, ids)
}

func TestIsCancelled(t *testing.T) {
	for status, want := range map[string]bool{
		"Canceled":            true,
		"Cancelled":           true,
		"Order Canceled":      true,
		" ORDER CANCELLED ":   true,
		"Partially Cancelled": false,
		"Cancel Requested":    false,
		"Delivered":           false,
		"":                    false,
	} {
		assert.Equal(t, want, isCancelled(hdgo.OrderSummary{OrderStatus: status}), status)
	}
}

func TestProvider_GetOrderDetails_RefusesPartiallyReturnedOrder(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 220.17}},
		details:   map[string]hdgo.OrderDetail{"WN1": {OrderNumber: "WN1", GrandTotalAmount: 110.08}},
	}
	_, err := newTestProvider(m).GetOrderDetails(context.Background(), "WN1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "partially returned")
}

// A one-cent difference is rounding, not a return; the splitter absorbs it.
func TestIsPartiallyReturned_CentBoundary(t *testing.T) {
	cases := []struct {
		summary, detail float64
		want            bool
	}{
		{100.00, 99.99, false},
		{42.99, 42.98, false},
		{0.30, 0.29, false},
		{220.17, 220.16, false},
		{100.00, 99.98, true},
		{99.98, 100.00, true},
		{220.17, 110.08, true},
		{220.17, 0, false},
	}
	for _, c := range cases {
		got := isPartiallyReturned(hdgo.OrderSummary{TotalAmount: c.summary}, hdgo.OrderDetail{GrandTotalAmount: c.detail})
		assert.Equal(t, c.want, got, "%v vs %v", c.summary, c.detail)
	}
}

// A fully returned line reports totalPrice 0 and currentQuantity 0; the
// original charge moves to returnedTotalPrice/returnedQuantity. The card
// charge in Monarch is the original one, so items must carry it too, or a
// multi-item returned order splits on zero amounts.
func TestOrderItem_ReturnedLine_UsesOriginalCharge(t *testing.T) {
	it := &OrderItem{item: hdgo.LineItem{
		UnitPrice: 200, TotalPrice: 0, CurrentQuantity: 0, OriginalOrderedQty: 1,
		ReturnedQuantity: 1, ReturnedUnitPrice: 200, ReturnedTotalPrice: 200,
	}}
	assert.InDelta(t, 200, it.GetPrice(), 0.001)
	assert.InDelta(t, 1, it.GetQuantity(), 0.001)

	partial := &OrderItem{item: hdgo.LineItem{
		UnitPrice: 10, TotalPrice: 20, CurrentQuantity: 2, OriginalOrderedQty: 3,
		ReturnedQuantity: 1, ReturnedTotalPrice: 10,
	}}
	assert.InDelta(t, 30, partial.GetPrice(), 0.001)
	assert.InDelta(t, 3, partial.GetQuantity(), 0.001)
}

// Pro accounts report currentQuantity already net of cancellations
// (ordered 1, cancelled 1, current 0), so subtracting cancelledQuantity from
// it again under-counts partial cancellations.
func TestOrderItem_GetQuantity_PartialCancel(t *testing.T) {
	it := &OrderItem{item: hdgo.LineItem{UnitPrice: 5, TotalPrice: 10, CurrentQuantity: 2, OriginalOrderedQty: 3, CancelledQuantity: 1}}
	assert.InDelta(t, 2, it.GetQuantity(), 0.001)

	noOriginal := &OrderItem{item: hdgo.LineItem{TotalPrice: 10, CurrentQuantity: 2}}
	assert.InDelta(t, 2, noOriginal.GetQuantity(), 0.001, "fall back when orginalOrderedQuantity is absent")
}

// A fully cancelled line was never charged and carries no price; sending it
// to the categorizer only adds a zero-amount item.
func TestOrder_GetItems_DropsFullyCancelledLines(t *testing.T) {
	o := &Order{detail: hdgo.OrderDetail{FulfillmentGroups: []hdgo.FulfillmentGroup{{LineItems: []hdgo.LineItem{
		{Description: "Kept", UnitPrice: 10, TotalPrice: 10, CurrentQuantity: 1, OriginalOrderedQty: 1},
		{Description: "Cancelled", UnitPrice: 100, TotalPrice: 0, CurrentQuantity: 0, OriginalOrderedQty: 1, CancelledQuantity: 1},
		{Description: "Returned", UnitPrice: 5, TotalPrice: 0, CurrentQuantity: 0, OriginalOrderedQty: 1, ReturnedQuantity: 1, ReturnedTotalPrice: 5},
	}}}}}
	var names []string
	for _, it := range o.GetItems() {
		names = append(names, it.GetName())
	}
	assert.Equal(t, []string{"Kept", "Returned"}, names)
}

// Pro order history leaves orderStatus empty and reports a cancelled order's
// total as 0; only the detail says "Canceled". It was never charged, so it
// must not surface as an unmatched order.
func TestProvider_FetchOrders_SkipsOrdersCancelledInDetail(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 0},
			{OrderOrigin: "online", OrderNumbers: []string{"WN2"}, TotalAmount: 0},
			{OrderOrigin: "online", OrderNumbers: []string{"WN3"}, TotalAmount: 60},
		},
		details: map[string]hdgo.OrderDetail{
			"WN1": {OrderNumber: "WN1", StatusDescription: "Canceled", GrandTotalAmount: 0},
			"WN2": {OrderNumber: "WN2", StatusDescription: "Processing", GrandTotalAmount: 0},
			"WN3": {OrderNumber: "WN3", StatusDescription: "Delivered", GrandTotalAmount: 60},
		},
	}
	orders, err := newTestProvider(m).FetchOrders(context.Background(), providers.FetchOptions{})
	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.Equal(t, "WN3", orders[0].GetID())
}

func TestProvider_GetOrderDetails_RefusesUnchargedOrder(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 0}},
		details:   map[string]hdgo.OrderDetail{"WN1": {OrderNumber: "WN1", StatusDescription: "Canceled"}},
	}
	_, err := newTestProvider(m).GetOrderDetails(context.Background(), "WN1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nothing was charged")
}

// Without an order-history total, a returned order's charge is the current
// grand total plus what was returned (returnTotal is negative). Otherwise a
// fully returned order looks uncharged and is silently dropped.
func TestOrder_GetTotal_NoSummaryTotal_AddsBackReturns(t *testing.T) {
	o := &Order{detail: hdgo.OrderDetail{SubTotalAmount: 200, TaxTotalAmount: 20.17, GrandTotalAmount: 0, ReturnTotal: -220.17}}
	assert.InDelta(t, 220.17, o.GetTotal(), 0.001)
	assert.False(t, isUncharged(o))
}

// The real API reports a cancelled order's total as -0, which must not be
// treated as a return (skipped before details) or as charged.
func TestProvider_FetchOrders_NegativeZeroTotalCancelled(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: math.Copysign(0, -1)},
			{OrderOrigin: "online", OrderNumbers: []string{"WN2"}, TotalAmount: 5},
		},
		details: map[string]hdgo.OrderDetail{
			"WN1": {OrderNumber: "WN1", StatusDescription: "Canceled"},
			"WN2": {OrderNumber: "WN2", GrandTotalAmount: 5},
		},
	}
	orders, err := newTestProvider(m).FetchOrders(context.Background(), providers.FetchOptions{})
	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.Equal(t, "WN2", orders[0].GetID())
}

// -order-id must keep looking past an uncharged summary that shares the
// order number with a charged one.
func TestProvider_GetOrderDetails_SkipsUnchargedDuplicate(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 0, SalesDate: "2026-03-02"},
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 42, SalesDate: "2026-03-01"},
		},
		detailSeq: map[string][]hdgo.OrderDetail{"WN1": {
			{OrderNumber: "WN1", StatusDescription: "Canceled"},
			{OrderNumber: "WN1", GrandTotalAmount: 42},
		}},
	}
	order, err := newTestProvider(m).GetOrderDetails(context.Background(), "WN1")
	require.NoError(t, err)
	assert.InDelta(t, 42, order.GetTotal(), 0.001)
}

// An uncharged (cancelled) summary must not claim the dedup ID: the charged
// order that shares its number still has to sync, once.
func TestProvider_FetchOrders_UnchargedDuplicateDoesNotHideChargedOrder(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 0, SalesDate: "2026-03-02"},
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 42, SalesDate: "2026-03-01"},
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 42, SalesDate: "2026-03-01"},
		},
		detailSeq: map[string][]hdgo.OrderDetail{"WN1": {
			{OrderNumber: "WN1", StatusDescription: "Canceled"},
			{OrderNumber: "WN1", GrandTotalAmount: 42},
		}},
	}
	orders, err := newTestProvider(m).FetchOrders(context.Background(), providers.FetchOptions{})
	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.InDelta(t, 42, orders[0].GetTotal(), 0.001)
	assert.Equal(t, 2, m.getOrderCalls, "the repeated charged summary is a duplicate")
}

// A partially returned order is a final answer for its ID, as in
// GetOrderDetails: a later summary with the same number must not sync it.
func TestProvider_FetchOrders_PartiallyReturnedOrderClaimsID(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 100},
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 60},
		},
		details: map[string]hdgo.OrderDetail{"WN1": {OrderNumber: "WN1", GrandTotalAmount: 60}},
	}
	orders, err := newTestProvider(m).FetchOrders(context.Background(), providers.FetchOptions{})
	require.NoError(t, err)
	assert.Empty(t, orders)
}

// The orchestrator keeps only the order whose GetID equals -order-id, so
// resolving a secondary order number would silently process nothing.
func TestProvider_GetOrderDetails_ReturnedIDMatchesRequest(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{{OrderOrigin: "online", OrderNumbers: []string{"WN1", "WN2"}, TotalAmount: 42}},
		details:   map[string]hdgo.OrderDetail{"WN1": {OrderNumber: "WN1", GrandTotalAmount: 42}},
	}
	p := newTestProvider(m)

	order, err := p.GetOrderDetails(context.Background(), "WN1")
	require.NoError(t, err)
	assert.Equal(t, "WN1", order.GetID())

	_, err = p.GetOrderDetails(context.Background(), "WN2")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

// Without orginalOrderedQuantity, the line total shows whether
// currentQuantity is already net of cancellations (Pro) or still gross.
func TestOrderItem_GetQuantity_FallbackUsesLineTotal(t *testing.T) {
	cases := map[string]struct {
		item hdgo.LineItem
		want float64
	}{
		"net current":              {hdgo.LineItem{UnitPrice: 5, TotalPrice: 10, CurrentQuantity: 2, CancelledQuantity: 1}, 2},
		"net current with returns": {hdgo.LineItem{UnitPrice: 5, TotalPrice: 10, CurrentQuantity: 2, CancelledQuantity: 1, ReturnedQuantity: 1, ReturnedTotalPrice: 5}, 3},
		"gross current":            {hdgo.LineItem{UnitPrice: 5, TotalPrice: 10, CurrentQuantity: 3, CancelledQuantity: 1}, 2},
		"fully cancelled, gross":   {hdgo.LineItem{UnitPrice: 5, TotalPrice: 0, CurrentQuantity: 1, CancelledQuantity: 1}, 0},
		"no unit price":            {hdgo.LineItem{CurrentQuantity: 3, CancelledQuantity: 1}, 2},
	}
	for name, c := range cases {
		assert.InDelta(t, c.want, (&OrderItem{item: c.item}).GetQuantity(), 0.001, name)
	}
}

// Without an order-history total, the original charge is rebuilt from
// returnTotal, so a partial return must still be detected.
func TestProvider_PartiallyReturnedWithoutSummaryTotal(t *testing.T) {
	newMock := func() *mockClient {
		return &mockClient{
			summaries: []hdgo.OrderSummary{{OrderOrigin: "online", OrderNumbers: []string{"WN1"}}},
			details:   map[string]hdgo.OrderDetail{"WN1": {OrderNumber: "WN1", GrandTotalAmount: 60, ReturnTotal: -40}},
		}
	}
	orders, err := newTestProvider(newMock()).FetchOrders(context.Background(), providers.FetchOptions{})
	require.NoError(t, err)
	assert.Empty(t, orders)

	_, err = newTestProvider(newMock()).GetOrderDetails(context.Background(), "WN1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "partially returned")

	assert.False(t, isPartiallyReturned(hdgo.OrderSummary{}, hdgo.OrderDetail{GrandTotalAmount: 60}), "no returns")
	assert.False(t, isPartiallyReturned(hdgo.OrderSummary{}, hdgo.OrderDetail{ReturnTotal: -100}), "full return")
}

func TestProvider_GetOrderDetails_PacesDetailRequests(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}},
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 42},
		},
		detailSeq: map[string][]hdgo.OrderDetail{"WN1": {{OrderNumber: "WN1"}, {OrderNumber: "WN1", GrandTotalAmount: 42}}},
	}
	p, sleeps := newRecordingProvider(m)
	_, err := p.GetOrderDetails(context.Background(), "WN1")
	require.NoError(t, err)
	assert.Equal(t, []time.Duration{p.rateLimit}, *sleeps, "only the second request waits")
}

// An HTTP 200 with an empty body decodes to a detail with no items. Accepting
// it would record the order as processed without categorizing anything.
func TestProvider_ChargedOrderWithoutItemsIsAFailure(t *testing.T) {
	newMock := func() *mockClient {
		return &mockClient{
			keepEmptyDetails: true,
			summaries: []hdgo.OrderSummary{
				{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 42},
				{OrderOrigin: "online", OrderNumbers: []string{"WN2"}, TotalAmount: 20},
			},
			details: map[string]hdgo.OrderDetail{
				"WN1": {},
				"WN2": {FulfillmentGroups: []hdgo.FulfillmentGroup{{LineItems: []hdgo.LineItem{
					{Description: "Returned", OriginalOrderedQty: 1, ReturnedQuantity: 1, ReturnedTotalPrice: 20},
				}}}},
			},
		}
	}
	orders, err := newTestProvider(newMock()).FetchOrders(context.Background(), providers.FetchOptions{})
	require.NoError(t, err)
	require.Len(t, orders, 1, "only the order with items is kept, even if fully returned")
	assert.Equal(t, "WN2", orders[0].GetID())

	_, err = newTestProvider(newMock()).GetOrderDetails(context.Background(), "WN1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no items")

	onlyEmpty := newMock()
	onlyEmpty.summaries = onlyEmpty.summaries[:1]
	_, err = newTestProvider(onlyEmpty).FetchOrders(context.Background(), providers.FetchOptions{})
	require.Error(t, err, "an empty response for every order is not an empty success")
}
