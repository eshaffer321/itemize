package homedepot

import (
	"context"
	"testing"

	hdgo "github.com/fnziman/homedepot-go"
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
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: -285.81, SalesDate: "2025-12-29"},
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 285.81, SalesDate: "2025-12-19"},
			{OrderOrigin: "#0639, Colma II", StoreNumber: "639", RegisterNumber: "19", TransactionID: "8788", SalesDate: "2026-08-08", TotalAmount: -60.95},
		},
		details: map[string]hdgo.OrderDetail{"WN1": {OrderNumber: "WN1", GrandTotalAmount: 285.81}},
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
		summary: hdgo.OrderSummary{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 285.81},
		detail:  hdgo.OrderDetail{OrderNumber: "WN1", SubTotalAmount: 259, TaxTotalAmount: 26.81, GrandTotalAmount: 0},
	}
	assert.InDelta(t, 285.81, o.GetTotal(), 0.001)

	o.detail.GrandTotalAmount = 175.77
	assert.InDelta(t, 175.77, o.GetTotal(), 0.001, "detail total wins when present")
}

// Order history is newest first, so a return precedes its original order.
// -order-id must resolve to the purchase, not the refund.
func TestProvider_GetOrderDetails_SkipsReturnWithSameNumber(t *testing.T) {
	m := &mockClient{
		summaries: []hdgo.OrderSummary{
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: -285.81, SalesDate: "2025-12-29"},
			{OrderOrigin: "online", OrderNumbers: []string{"WN1"}, TotalAmount: 285.81, SalesDate: "2025-12-19"},
		},
		details: map[string]hdgo.OrderDetail{"WN1": {OrderNumber: "WN1"}},
	}
	p := newTestProvider(m)

	order, err := p.GetOrderDetails(context.Background(), "WN1")
	require.NoError(t, err)
	assert.InDelta(t, 285.81, order.GetTotal(), 0.001)
}

func TestOrder_GetOrderReference(t *testing.T) {
	online := &Order{summary: hdgo.OrderSummary{OrderOrigin: "online", OrderNumbers: []string{"WN75086992"}}, detail: hdgo.OrderDetail{OrderNumber: "WN75086992"}}
	assert.Equal(t, "Order #WN75086992", online.GetOrderReference())

	instore := &Order{summary: hdgo.OrderSummary{OrderOrigin: "#0639, Colma II", StoreNumber: "639", RegisterNumber: "54", TransactionID: "5138", SalesDate: "2026-05-25T10:00:00.000Z"}}
	assert.Equal(t, "Receipt: store 639, register 54, transaction 5138 (2026-05-25)", instore.GetOrderReference())

	assert.Equal(t, "", (&Order{}).GetOrderReference())
	var _ providers.OrderReferenceProvider = (*Order)(nil)
}
