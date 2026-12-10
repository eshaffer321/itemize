package walmart

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	walmartclient "github.com/eshaffer321/walmart-client-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type capturedLog struct {
	level   slog.Level
	message string
	attrs   map[string]any
}

type testLogHandler struct {
	mu      sync.Mutex
	records []capturedLog
}

func (h *testLogHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *testLogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedLog{
		level:   r.Level,
		message: r.Message,
		attrs:   attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *testLogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *testLogHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *testLogHandler) byLevel(level slog.Level) []capturedLog {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []capturedLog
	for _, r := range h.records {
		if r.level == level {
			out = append(out, r)
		}
	}
	return out
}

type detailCall struct {
	orderID   string
	groupID   string
	isInStore bool
}

type fakeWalmartClient struct {
	summaries   []walmartclient.OrderSummary
	historyErr  error
	historyReqs []walmartclient.PurchaseHistoryRequest
	detailErr   error
	detailCalls []detailCall
}

func (f *fakeWalmartClient) GetPurchaseHistory(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
	f.historyReqs = append(f.historyReqs, req)
	if f.historyErr != nil {
		return nil, f.historyErr
	}
	resp := &walmartclient.PurchaseHistoryResponse{}
	resp.Data.OrderHistoryV2.OrderGroups = f.summaries
	return resp, nil
}

func (f *fakeWalmartClient) GetOrderWithGroup(_ context.Context, orderID, groupID string, isInStore bool) (*walmartclient.Order, error) {
	f.detailCalls = append(f.detailCalls, detailCall{orderID: orderID, groupID: groupID, isInStore: isInStore})
	if f.detailErr != nil {
		return nil, f.detailErr
	}
	return &walmartclient.Order{ID: orderID}, nil
}

func (f *fakeWalmartClient) GetOrderLedger(_ context.Context, orderID string) (*walmartclient.OrderLedger, error) {
	return &walmartclient.OrderLedger{OrderID: orderID}, nil
}

// TestProvider_ImplementsInterface verifies Provider implements OrderProvider
func TestProvider_ImplementsInterface(t *testing.T) {
	var _ providers.OrderProvider = (*Provider)(nil)
}

// TestNewProvider tests provider creation
func TestNewProvider(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	provider := NewProvider(nil, logger)

	assert.NotNil(t, provider)
	assert.Equal(t, "walmart", provider.Name())
	assert.Equal(t, "Walmart", provider.DisplayName())
	assert.Equal(t, 2*time.Second, provider.GetRateLimit())
}

// TestProvider_SupportsFeatures tests feature flags
func TestProvider_SupportsFeatures(t *testing.T) {
	provider := NewProvider(nil, nil)

	assert.True(t, provider.SupportsDeliveryTips(), "Walmart supports delivery tips")
	assert.True(t, provider.SupportsRefunds(), "Walmart supports refunds")
	assert.True(t, provider.SupportsBulkFetch(), "Walmart supports bulk fetch")
}

// TestProvider_FetchOrders_EmptyResult tests fetching with no orders
func TestProvider_FetchOrders_EmptyResult(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	provider := newProvider(&fakeWalmartClient{}, logger)

	ctx := context.Background()
	opts := providers.FetchOptions{
		StartDate:      time.Now().AddDate(0, 0, -7),
		EndDate:        time.Now(),
		MaxOrders:      0,
		IncludeDetails: false,
	}

	orders, err := provider.FetchOrders(ctx, opts)

	require.NoError(t, err)
	assert.Empty(t, orders)
}

// TestProvider_FetchOrders_WithMaxOrders tests max orders limit
func TestProvider_FetchOrders_WithMaxOrders(t *testing.T) {
	client := &fakeWalmartClient{summaries: []walmartclient.OrderSummary{
		{OrderID: "order-1", GroupID: "group-1", FulfillmentType: "IN_STORE"},
		{OrderID: "order-2", GroupID: "group-2", FulfillmentType: "DFS"},
		{OrderID: "order-3", GroupID: "group-3", FulfillmentType: "IN_STORE"},
	}}
	provider := newProvider(client, nil)

	orders, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate:      time.Now().AddDate(0, 0, -7),
		EndDate:        time.Now(),
		MaxOrders:      2,
		IncludeDetails: true,
	})

	require.NoError(t, err)
	assert.Len(t, orders, 2)
	assert.Equal(t, []detailCall{
		{orderID: "order-1", groupID: "group-1", isInStore: true},
		{orderID: "order-2", groupID: "group-2", isInStore: false},
	}, client.detailCalls, "max orders must be applied before detail requests")
}

func TestProvider_FetchOrders_SkipsActiveOrdersBeforeMax(t *testing.T) {
	client := &fakeWalmartClient{summaries: []walmartclient.OrderSummary{
		{OrderID: "active-order", GroupID: "active-group", IsActive: true},
		{OrderID: "completed-order", GroupID: "completed-group", IsActive: false},
	}}
	provider := newProvider(client, nil)

	orders, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -7),
		EndDate:   time.Now(),
		MaxOrders: 1,
	})

	require.NoError(t, err)
	assert.Len(t, orders, 1)
	assert.Equal(t, []detailCall{
		{orderID: "completed-order", groupID: "completed-group", isInStore: false},
	}, client.detailCalls, "active orders must not consume detail requests or the max-orders budget")
}

func TestProvider_FetchOrders_PassesPurchaseHistoryGroupID(t *testing.T) {
	client := &fakeWalmartClient{summaries: []walmartclient.OrderSummary{
		{OrderID: "order-1", GroupID: "captured-group", FulfillmentType: "IN_STORE"},
	}}
	provider := newProvider(client, nil)

	_, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -7),
		EndDate:   time.Now(),
	})

	require.NoError(t, err)
	require.Len(t, client.detailCalls, 1)
	assert.Equal(t, "captured-group", client.detailCalls[0].groupID)
}

func TestProvider_FetchOrders_StopsOnBotChallenge(t *testing.T) {
	challenge := fmt.Errorf("wrapped challenge: %w", walmartclient.ErrBotChallenge)
	client := &fakeWalmartClient{
		summaries: []walmartclient.OrderSummary{
			{OrderID: "order-1", GroupID: "group-1"},
			{OrderID: "order-2", GroupID: "group-2"},
		},
		detailErr: challenge,
	}
	provider := newProvider(client, nil)

	orders, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -7),
		EndDate:   time.Now(),
	})

	require.Error(t, err)
	assert.ErrorIs(t, err, walmartclient.ErrBotChallenge)
	assert.Empty(t, orders)
	assert.Len(t, client.detailCalls, 1, "bot challenge must stop further detail requests")
}

func TestDedupeOrderSummariesByID(t *testing.T) {
	orders := []walmartclient.OrderSummary{
		{OrderID: "duplicate", FulfillmentType: "DFS", ItemCount: 2},
		{OrderID: "unique", FulfillmentType: "IN_STORE", ItemCount: 1},
		{OrderID: "duplicate", FulfillmentType: "DFS", ItemCount: 2},
	}

	collapsed := collapseOrderSummaries(orders)

	require.Len(t, collapsed.orders, 2)
	assert.Equal(t, "duplicate", collapsed.orders[0].summary.OrderID)
	assert.Equal(t, []string{""}, collapsed.orders[0].duplicateGroupIDs)
	assert.Equal(t, "unique", collapsed.orders[1].summary.OrderID)
	assert.Empty(t, collapsed.orders[1].duplicateGroupIDs)
	assert.Zero(t, collapsed.emptyOrderIDCount)
}

func TestProvider_FetchOrders_MultiGroupSplitOrder_ActiveThenInactive_NoWarn(t *testing.T) {
	handler := &testLogHandler{}
	client := &fakeWalmartClient{summaries: []walmartclient.OrderSummary{
		{OrderID: "200015585052535", GroupID: "group-shipping", FulfillmentType: "DELIVERY", IsActive: true, ItemCount: 2},
		{OrderID: "200015585052535", GroupID: "group-store", FulfillmentType: "DFS", IsActive: false, ItemCount: 1},
	}}
	provider := newProvider(client, slog.New(handler))

	orders, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -14),
		EndDate:   time.Now(),
	})

	require.NoError(t, err)
	assert.Empty(t, orders)
	assert.Empty(t, client.detailCalls, "partially-active split order must not be fetched")
	assert.Empty(t, handler.byLevel(slog.LevelWarn), "distinct fulfillment groups must not emit a warning")

	var sawCollapsedDebug bool
	for _, r := range handler.byLevel(slog.LevelDebug) {
		if r.message == "collapsed multi-group Walmart order summary" && r.attrs["order_id"] == "200015585052535" {
			sawCollapsedDebug = true
			assert.Equal(t, int64(2), r.attrs["group_count"])
			assert.Equal(t, true, r.attrs["is_active"])
		}
	}
	assert.True(t, sawCollapsedDebug, "expected debug log when collapsing distinct fulfillment groups")
}

func TestProvider_FetchOrders_MultiGroupSplitOrder_InactiveThenActive_SkipsOrder(t *testing.T) {
	handler := &testLogHandler{}
	client := &fakeWalmartClient{summaries: []walmartclient.OrderSummary{
		{OrderID: "200015585052535", GroupID: "group-store", FulfillmentType: "DFS", IsActive: false, ItemCount: 1},
		{OrderID: "200015585052535", GroupID: "group-shipping", FulfillmentType: "DELIVERY", IsActive: true, ItemCount: 2},
	}}
	provider := newProvider(client, slog.New(handler))

	orders, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -14),
		EndDate:   time.Now(),
	})

	require.NoError(t, err)
	assert.Empty(t, orders)
	assert.Empty(t, client.detailCalls, "active group arriving second must still skip the entire order")
	assert.Empty(t, handler.byLevel(slog.LevelWarn), "distinct fulfillment groups must not emit a warning")
}

func TestProvider_FetchOrders_MultiGroupSplitOrder_AllInactive_FetchesOnceAndCountsOnceAgainstMax(t *testing.T) {
	handler := &testLogHandler{}
	client := &fakeWalmartClient{summaries: []walmartclient.OrderSummary{
		{OrderID: "order-1", GroupID: "g1", FulfillmentType: "DELIVERY", IsActive: false},
		{OrderID: "order-1", GroupID: "g2", FulfillmentType: "DFS", IsActive: false},
		{OrderID: "order-2", GroupID: "g3", FulfillmentType: "IN_STORE", IsActive: false},
		{OrderID: "order-3", GroupID: "g4", FulfillmentType: "DFS", IsActive: false},
	}}
	provider := newProvider(client, slog.New(handler))

	orders, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -14),
		EndDate:   time.Now(),
		MaxOrders: 2,
	})

	require.NoError(t, err)
	require.Len(t, orders, 2)
	assert.Equal(t, []detailCall{
		{orderID: "order-1", groupID: "g1", isInStore: false},
		{orderID: "order-2", groupID: "g3", isInStore: true},
	}, client.detailCalls)
	assert.Empty(t, handler.byLevel(slog.LevelWarn))
}

func TestProvider_FetchOrders_DuplicateSameGroupID_WarnsAndMergesActive(t *testing.T) {
	t.Run("inactive duplicate warns and fetches once", func(t *testing.T) {
		handler := &testLogHandler{}
		client := &fakeWalmartClient{summaries: []walmartclient.OrderSummary{
			{OrderID: "order-1", GroupID: "g1", FulfillmentType: "DFS", IsActive: false},
			{OrderID: "order-1", GroupID: "g1", FulfillmentType: "DFS", IsActive: false},
		}}
		provider := newProvider(client, slog.New(handler))

		orders, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
			StartDate: time.Now().AddDate(0, 0, -14),
			EndDate:   time.Now(),
		})

		require.NoError(t, err)
		require.Len(t, orders, 1)
		assert.Equal(t, []detailCall{{orderID: "order-1", groupID: "g1", isInStore: false}}, client.detailCalls)
		warns := handler.byLevel(slog.LevelWarn)
		require.Len(t, warns, 1)
		assert.Contains(t, warns[0].message, "duplicate order summary")
		assert.Equal(t, "order-1", warns[0].attrs["order_id"])
		assert.Equal(t, "g1", warns[0].attrs["group_id"])
	})

	t.Run("inactive then active duplicate still skips order", func(t *testing.T) {
		handler := &testLogHandler{}
		client := &fakeWalmartClient{summaries: []walmartclient.OrderSummary{
			{OrderID: "order-1", GroupID: "g1", FulfillmentType: "DFS", IsActive: false},
			{OrderID: "order-1", GroupID: "g1", FulfillmentType: "DFS", IsActive: true},
		}}
		provider := newProvider(client, slog.New(handler))

		orders, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
			StartDate: time.Now().AddDate(0, 0, -14),
			EndDate:   time.Now(),
		})

		require.NoError(t, err)
		assert.Empty(t, orders)
		assert.Empty(t, client.detailCalls)
		require.Len(t, handler.byLevel(slog.LevelWarn), 1)
	})
}

func TestProvider_FetchOrders_MixedDistinctAndRepeatedGroupIDs_WarnsOnRepeatedGroup(t *testing.T) {
	handler := &testLogHandler{}
	client := &fakeWalmartClient{summaries: []walmartclient.OrderSummary{
		{OrderID: "order-1", GroupID: "g1", FulfillmentType: "DELIVERY", IsActive: false},
		{OrderID: "order-1", GroupID: "g2", FulfillmentType: "DFS", IsActive: false},
		{OrderID: "order-1", GroupID: "g1", FulfillmentType: "DELIVERY", IsActive: false},
	}}
	provider := newProvider(client, slog.New(handler))

	orders, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -14),
		EndDate:   time.Now(),
	})

	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.Equal(t, []detailCall{{orderID: "order-1", groupID: "g1", isInStore: false}}, client.detailCalls)
	warns := handler.byLevel(slog.LevelWarn)
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0].message, "duplicate order summary")
	assert.Equal(t, "g1", warns[0].attrs["group_id"])
}

func TestProvider_FetchOrders_BlankGroupIDDuplicatesAndBackfill(t *testing.T) {
	tests := []struct {
		name        string
		summaries   []walmartclient.OrderSummary
		wantGroupID string
	}{
		{
			name: "both blank group IDs warn",
			summaries: []walmartclient.OrderSummary{
				{OrderID: "order-1", GroupID: "", FulfillmentType: "DFS"},
				{OrderID: "order-1", GroupID: "  ", FulfillmentType: "DFS"},
			},
			wantGroupID: "",
		},
		{
			name: "blank then non-empty warns and backfills group ID",
			summaries: []walmartclient.OrderSummary{
				{OrderID: "order-1", GroupID: "", FulfillmentType: "DFS"},
				{OrderID: "order-1", GroupID: "g1", FulfillmentType: "DFS"},
			},
			wantGroupID: "g1",
		},
		{
			name: "non-empty then blank warns and keeps group ID",
			summaries: []walmartclient.OrderSummary{
				{OrderID: "order-1", GroupID: "g1", FulfillmentType: "DFS"},
				{OrderID: "order-1", GroupID: "", FulfillmentType: "DFS"},
			},
			wantGroupID: "g1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &testLogHandler{}
			client := &fakeWalmartClient{summaries: tt.summaries}
			provider := newProvider(client, slog.New(handler))

			orders, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
				StartDate: time.Now().AddDate(0, 0, -14),
				EndDate:   time.Now(),
			})

			require.NoError(t, err)
			require.Len(t, orders, 1)
			require.Equal(t, []detailCall{{orderID: "order-1", groupID: tt.wantGroupID, isInStore: false}}, client.detailCalls)
			warns := handler.byLevel(slog.LevelWarn)
			require.Len(t, warns, 1)
			assert.Contains(t, warns[0].message, "duplicate order summary")
		})
	}
}

func TestProvider_FetchOrders_ConflictingInStoreFlag_Warns(t *testing.T) {
	handler := &testLogHandler{}
	client := &fakeWalmartClient{summaries: []walmartclient.OrderSummary{
		{OrderID: "order-1", GroupID: "g1", FulfillmentType: "IN_STORE"},
		{OrderID: "order-1", GroupID: "g2", FulfillmentType: "DFS"},
	}}
	provider := newProvider(client, slog.New(handler))

	orders, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -14),
		EndDate:   time.Now(),
	})

	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.Equal(t, []detailCall{{orderID: "order-1", groupID: "g1", isInStore: true}}, client.detailCalls)
	warns := handler.byLevel(slog.LevelWarn)
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0].message, "conflicting fulfillment types")
}

func TestProvider_FetchOrders_EmptyOrderID_SkippedWithWarn(t *testing.T) {
	handler := &testLogHandler{}
	client := &fakeWalmartClient{summaries: []walmartclient.OrderSummary{
		{OrderID: "", GroupID: "g1", FulfillmentType: "DFS"},
		{OrderID: "   ", GroupID: "g2", FulfillmentType: "DFS"},
		{OrderID: "order-1", GroupID: "g3", FulfillmentType: "DFS"},
	}}
	provider := newProvider(client, slog.New(handler))

	orders, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -14),
		EndDate:   time.Now(),
	})

	require.NoError(t, err)
	require.Len(t, orders, 1)
	assert.Equal(t, []detailCall{{orderID: "order-1", groupID: "g3", isInStore: false}}, client.detailCalls)
	warns := handler.byLevel(slog.LevelWarn)
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0].message, "empty order ID")
	assert.Equal(t, int64(2), warns[0].attrs["count"])
}

// TestProvider_GetOrderDetails tests fetching order details
func TestProvider_GetOrderDetails(t *testing.T) {
	provider := NewProvider(nil, nil)

	ctx := context.Background()
	order, err := provider.GetOrderDetails(ctx, "test-order-123")

	// This should return an error because we can't determine fulfillment type from ID alone
	assert.Error(t, err)
	assert.Nil(t, order)
	assert.Contains(t, err.Error(), "not supported")
}

// TestProvider_HealthCheck tests health check functionality
func TestProvider_HealthCheck(t *testing.T) {
	t.Run("succeeds with 7-day purchase history window", func(t *testing.T) {
		client := &fakeWalmartClient{}
		provider := newProvider(client, nil)

		before := time.Now()
		err := provider.HealthCheck(context.Background())
		after := time.Now()

		require.NoError(t, err)
		require.Len(t, client.historyReqs, 1)
		req := client.historyReqs[0]
		require.NotNil(t, req.MinTimestamp)
		require.NotNil(t, req.MaxTimestamp)
		assert.Greater(t, *req.MaxTimestamp, *req.MinTimestamp)
		assert.GreaterOrEqual(t, *req.MaxTimestamp, before.Unix())
		assert.LessOrEqual(t, *req.MaxTimestamp, after.Unix())
		assert.GreaterOrEqual(t, *req.MinTimestamp, before.AddDate(0, 0, -7).Unix())
		assert.LessOrEqual(t, *req.MinTimestamp, after.AddDate(0, 0, -7).Unix())
	})

	t.Run("wraps client error", func(t *testing.T) {
		wantErr := errors.New("upstream unavailable")
		client := &fakeWalmartClient{historyErr: wantErr}
		provider := newProvider(client, nil)

		err := provider.HealthCheck(context.Background())

		require.Error(t, err)
		assert.ErrorIs(t, err, wantErr)
		assert.Contains(t, err.Error(), "walmart health check failed")
		require.Len(t, client.historyReqs, 1)
	})
}
