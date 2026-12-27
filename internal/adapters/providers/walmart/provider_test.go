package walmart

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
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
	summaries      []walmartclient.OrderSummary
	nilOrderGroups bool
	historyErr     error
	historyFn      func(context.Context, walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error)
	historyReqs    []walmartclient.PurchaseHistoryRequest
	detailErr      error
	detailCalls    []detailCall
}

func (f *fakeWalmartClient) GetPurchaseHistory(ctx context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
	f.historyReqs = append(f.historyReqs, req)
	if f.historyFn != nil {
		return f.historyFn(ctx, req)
	}
	if f.historyErr != nil {
		return nil, f.historyErr
	}
	resp := &walmartclient.PurchaseHistoryResponse{}
	if !f.nilOrderGroups {
		if f.summaries == nil {
			resp.Data.OrderHistoryV2.OrderGroups = []walmartclient.OrderSummary{}
		} else {
			resp.Data.OrderHistoryV2.OrderGroups = f.summaries
		}
	}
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

func newProvider(client walmartAPI, logger *slog.Logger) *Provider {
	if logger == nil {
		logger = slog.Default()
	}
	return &Provider{
		client: client,
		logger: logger,
	}
}

// TestProvider_ImplementsInterface verifies Provider implements OrderProvider
func TestProvider_ImplementsInterface(t *testing.T) {
	var _ providers.OrderProvider = (*Provider)(nil)
}

// TestNewProviderFromCookieFile tests provider creation metadata
func TestNewProviderFromCookieFile(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	provider := NewProviderFromCookieFile("/tmp/cookies.json", logger)

	assert.NotNil(t, provider)
	assert.Equal(t, "walmart", provider.Name())
	assert.Equal(t, "Walmart", provider.DisplayName())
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

	fetchResult, err := provider.FetchOrders(ctx, opts)
	orders := fetchResult.Orders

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

	fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate:      time.Now().AddDate(0, 0, -7),
		EndDate:        time.Now(),
		MaxOrders:      2,
		IncludeDetails: true,
	})
	orders := fetchResult.Orders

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

	fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -7),
		EndDate:   time.Now(),
		MaxOrders: 1,
	})
	orders := fetchResult.Orders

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

	fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -7),
		EndDate:   time.Now(),
	})
	orders := fetchResult.Orders

	require.Error(t, err)
	assert.ErrorIs(t, err, walmartclient.ErrBotChallenge)
	assert.Empty(t, orders)
	assert.Len(t, client.detailCalls, 1, "bot challenge must stop further detail requests")
}

func TestProvider_FetchOrders_StopsOnAccessDeniedAndRateLimit(t *testing.T) {
	tests := []struct {
		name       string
		sentinel   error
		wantPrefix string
	}{
		{
			name:       "access denied stops detail loop",
			sentinel:   walmartclient.ErrAccessDenied,
			wantPrefix: "walmart session rejected while fetching order details",
		},
		{
			name:       "rate limit stops detail loop",
			sentinel:   walmartclient.ErrRateLimited,
			wantPrefix: "walmart rate limited while fetching order details",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeWalmartClient{
				summaries: []walmartclient.OrderSummary{
					{OrderID: "order-1", GroupID: "group-1"},
					{OrderID: "order-2", GroupID: "group-2"},
				},
				detailErr: fmt.Errorf("wrapped error: %w", tt.sentinel),
			}
			provider := newProvider(client, nil)

			fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
				StartDate: time.Now().AddDate(0, 0, -7),
				EndDate:   time.Now(),
			})

			require.Error(t, err)
			assert.ErrorIs(t, err, tt.sentinel)
			assert.Contains(t, err.Error(), tt.wantPrefix)
			assert.Empty(t, fetchResult.Orders)
			assert.Empty(t, fetchResult.PartialErrors)
			assert.Len(t, client.detailCalls, 1, "fatal error must stop further detail requests")
		})
	}
}

type perOrderErrWalmartClient struct {
	*fakeWalmartClient
	errs map[string]error
	fn   func(orderID string)
}

func (c *perOrderErrWalmartClient) GetOrderWithGroup(ctx context.Context, orderID, groupID string, isInStore bool) (*walmartclient.Order, error) {
	if c.fn != nil {
		c.fn(orderID)
	}
	if err := c.errs[orderID]; err != nil {
		c.detailCalls = append(c.detailCalls, detailCall{orderID: orderID, groupID: groupID, isInStore: isInStore})
		return nil, err
	}
	return c.fakeWalmartClient.GetOrderWithGroup(ctx, orderID, groupID, isInStore)
}

func TestProvider_FetchOrders_PartialDetailFailures(t *testing.T) {
	opts := providers.FetchOptions{StartDate: time.Now().AddDate(0, 0, -7), EndDate: time.Now()}

	t.Run("mixed success and failure returns orders and partial errors", func(t *testing.T) {
		cause := errors.New("HTTP 500")
		client := &perOrderErrWalmartClient{
			fakeWalmartClient: &fakeWalmartClient{
				summaries: []walmartclient.OrderSummary{
					{OrderID: "active-1", IsActive: true},
					{OrderID: "ok-1", GroupID: "g1"},
					{OrderID: "bad-1", GroupID: "g2"},
				},
			},
			errs: map[string]error{"bad-1": cause},
		}
		res, err := newProvider(client, nil).FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		require.Len(t, res.Orders, 1)
		assert.Equal(t, "ok-1", res.Orders[0].GetID())
		require.Len(t, res.PartialErrors, 1)
		assert.ErrorIs(t, res.PartialErrors[0], cause)
	})

	t.Run("all attempted orders failing returns fatal error", func(t *testing.T) {
		cause := errors.New("HTTP 500")
		client := &perOrderErrWalmartClient{
			fakeWalmartClient: &fakeWalmartClient{
				summaries: []walmartclient.OrderSummary{
					{OrderID: "bad-1", GroupID: "g1"},
					{OrderID: "bad-2", GroupID: "g2"},
				},
			},
			errs: map[string]error{"bad-1": cause, "bad-2": cause},
		}
		res, err := newProvider(client, nil).FetchOrders(context.Background(), opts)
		require.Error(t, err)
		assert.ErrorIs(t, err, cause)
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
	})

	t.Run("context canceled during last order detail call is fatal", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := &perOrderErrWalmartClient{
			fakeWalmartClient: &fakeWalmartClient{
				summaries: []walmartclient.OrderSummary{
					{OrderID: "ok-1", GroupID: "g1"},
					{OrderID: "last-1", GroupID: "g2"},
				},
			},
			errs: map[string]error{"last-1": context.Canceled},
			fn: func(orderID string) {
				if orderID == "last-1" {
					cancel()
				}
			},
		}
		res, err := newProvider(client, nil).FetchOrders(ctx, opts)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, res.Orders)
	})

	t.Run("per-request deadline exceeded while caller ctx is live degrades to partial error", func(t *testing.T) {
		perReqTimeout := fmt.Errorf("request timed out: %w", context.DeadlineExceeded)
		client := &perOrderErrWalmartClient{
			fakeWalmartClient: &fakeWalmartClient{
				summaries: []walmartclient.OrderSummary{
					{OrderID: "slow-1", GroupID: "g1"},
					{OrderID: "ok-1", GroupID: "g2"},
				},
			},
			errs: map[string]error{"slow-1": perReqTimeout},
		}
		res, err := newProvider(client, nil).FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		require.Len(t, res.Orders, 1)
		assert.Equal(t, "ok-1", res.Orders[0].GetID())
		require.Len(t, res.PartialErrors, 1)
		assert.ErrorIs(t, res.PartialErrors[0], context.DeadlineExceeded)
	})

	t.Run("caller ctx canceled while detail reports deadline exceeded is fatal", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Hour))
		defer cancel()
		client := &perOrderErrWalmartClient{
			fakeWalmartClient: &fakeWalmartClient{
				summaries: []walmartclient.OrderSummary{
					{OrderID: "ok-1", GroupID: "g1"},
					{OrderID: "slow-1", GroupID: "g2"},
				},
			},
			errs: map[string]error{"slow-1": context.DeadlineExceeded},
			fn: func(orderID string) {
				if orderID == "slow-1" {
					cancel()
				}
			},
		}
		res, err := newProvider(client, nil).FetchOrders(ctx, opts)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, res.Orders)
	})

	t.Run("caller ctx canceled while GetPurchaseHistory reports deadline exceeded wraps context.Canceled", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Hour))
		defer cancel()
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, _ walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				cancel()
				return nil, context.DeadlineExceeded
			},
		}
		res, err := newProvider(client, nil).FetchOrders(ctx, opts)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, res.Orders)
	})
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

	fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -14),
		EndDate:   time.Now(),
	})
	orders := fetchResult.Orders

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

	fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -14),
		EndDate:   time.Now(),
	})
	orders := fetchResult.Orders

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

	fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -14),
		EndDate:   time.Now(),
		MaxOrders: 2,
	})
	orders := fetchResult.Orders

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

		fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
			StartDate: time.Now().AddDate(0, 0, -14),
			EndDate:   time.Now(),
		})
		orders := fetchResult.Orders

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

		fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
			StartDate: time.Now().AddDate(0, 0, -14),
			EndDate:   time.Now(),
		})
		orders := fetchResult.Orders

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

	fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -14),
		EndDate:   time.Now(),
	})
	orders := fetchResult.Orders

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

			fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
				StartDate: time.Now().AddDate(0, 0, -14),
				EndDate:   time.Now(),
			})
			orders := fetchResult.Orders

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

	fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -14),
		EndDate:   time.Now(),
	})
	orders := fetchResult.Orders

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

	fetchResult, err := provider.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate: time.Now().AddDate(0, 0, -14),
		EndDate:   time.Now(),
	})
	orders := fetchResult.Orders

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
	provider := newProvider(nil, nil)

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
		assert.Equal(t, 1, req.Limit)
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

	t.Run("rejects HTTP 200 GraphQL error response with nil OrderGroups", func(t *testing.T) {
		client := &fakeWalmartClient{nilOrderGroups: true}
		provider := newProvider(client, nil)

		err := provider.HealthCheck(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "orderHistoryV2")
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestProviderFromCookieFile_IsolatesSnapshotFromDisconnectAndRespectsLease(t *testing.T) {
	snapJSON := `{"cookies":{"CID":{"value":"c1","essential":true},"SPID":{"value":"s1","essential":true},"auth":{"value":"a1","essential":true}},"request_profile":{"headers":{"user-agent":"Mozilla/5.0 Test"}}}`

	t.Run("HealthCheck and FetchOrders read under lease and never resurrect deleted cookies.json", func(t *testing.T) {
		cookieDir := filepath.Join(t.TempDir(), ".walmart-api")
		cookiePath := filepath.Join(cookieDir, "cookies.json")
		require.NoError(t, os.MkdirAll(cookieDir, 0o700))
		require.NoError(t, os.WriteFile(cookiePath, []byte(snapJSON), 0o600))

		origTransport := http.DefaultTransport
		http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			// Simulate `itemize disconnect walmart` deleting cookies.json while the
			// Walmart HTTP request is already in flight.
			_ = os.Remove(cookiePath)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":{"orderHistoryV2":{"pageInfo":{},"orderGroups":[]}}}`)),
				Request:    req,
			}, nil
		})
		t.Cleanup(func() { http.DefaultTransport = origTransport })

		p := NewProviderFromCookieFile(cookiePath, slog.New(slog.NewTextHandler(io.Discard, nil)))
		require.NoError(t, p.HealthCheck(t.Context()))
		_, statErr := os.Stat(cookiePath)
		assert.True(t, errors.Is(statErr, os.ErrNotExist), "in-flight HealthCheck must not resurrect deleted cookies.json")

		// Restore snapshot and confirm FetchOrders likewise never resurrects a deleted file.
		require.NoError(t, os.WriteFile(cookiePath, []byte(snapJSON), 0o600))
		fetchResult, err := p.FetchOrders(t.Context(), providers.FetchOptions{
			StartDate: time.Now().AddDate(0, 0, -7),
			EndDate:   time.Now(),
		})
		orders := fetchResult.Orders
		require.NoError(t, err)
		assert.Empty(t, orders)
		_, statErr = os.Stat(cookiePath)
		assert.True(t, errors.Is(statErr, os.ErrNotExist), "in-flight FetchOrders must not resurrect deleted cookies.json")
	})

	t.Run("fails fast with ErrLocked when connect/disconnect holds Walmart lease", func(t *testing.T) {
		cookieDir := filepath.Join(t.TempDir(), ".walmart-api")
		cookiePath := filepath.Join(cookieDir, "cookies.json")
		require.NoError(t, os.MkdirAll(cookieDir, 0o700))
		require.NoError(t, os.WriteFile(cookiePath, []byte(snapJSON), 0o600))

		lease, err := connectadapter.AcquireWalmartCookieLease(cookiePath, "connect walmart")
		require.NoError(t, err)
		defer lease.Release()

		p := NewProviderFromCookieFile(cookiePath, slog.New(slog.NewTextHandler(io.Discard, nil)))
		err = p.HealthCheck(t.Context())
		assert.ErrorIs(t, err, procguard.ErrLocked)
	})

	t.Run("refuses missing and symlink cookie files without creating .itemize-locks", func(t *testing.T) {
		missingDir := filepath.Join(t.TempDir(), "absent-walmart")
		pMissing := NewProviderFromCookieFile(filepath.Join(missingDir, "cookies.json"), slog.New(slog.NewTextHandler(io.Discard, nil)))
		err := pMissing.HealthCheck(t.Context())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "itemize connect walmart")
		_, statErr := os.Stat(missingDir)
		assert.True(t, errors.Is(statErr, os.ErrNotExist))

		if runtime.GOOS == "windows" {
			return
		}
		symDir := filepath.Join(t.TempDir(), ".walmart-api")
		require.NoError(t, os.MkdirAll(symDir, 0o700))
		realFile := filepath.Join(t.TempDir(), "real.json")
		require.NoError(t, os.WriteFile(realFile, []byte(snapJSON), 0o600))
		symPath := filepath.Join(symDir, "cookies.json")
		require.NoError(t, os.Symlink(realFile, symPath))

		pSym := NewProviderFromCookieFile(symPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
		err = pSym.HealthCheck(t.Context())
		require.Error(t, err)
		assert.ErrorIs(t, err, connectadapter.ErrWalmartCookieSymlink)
	})

	t.Run("enforces empty, directory, and 4 MiB snapshot boundaries without leaking temp dirs", func(t *testing.T) {
		tmpBase := t.TempDir()
		t.Setenv("TMPDIR", tmpBase)

		origTransport := http.DefaultTransport
		http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":{"orderHistoryV2":{"pageInfo":{},"orderGroups":[]}}}`)),
				Request:    req,
			}, nil
		})
		t.Cleanup(func() { http.DefaultTransport = origTransport })

		cookieDir := filepath.Join(t.TempDir(), ".walmart-api")
		require.NoError(t, os.MkdirAll(cookieDir, 0o700))

		// Empty file rejected
		emptyPath := filepath.Join(cookieDir, "empty.json")
		require.NoError(t, os.WriteFile(emptyPath, nil, 0o600))
		err := NewProviderFromCookieFile(emptyPath, slog.New(slog.NewTextHandler(io.Discard, nil))).HealthCheck(t.Context())
		assert.ErrorIs(t, err, connectadapter.ErrWalmartCookieEmpty)

		// Directory rejected
		dirPath := filepath.Join(cookieDir, "dir.json")
		require.NoError(t, os.MkdirAll(dirPath, 0o700))
		err = NewProviderFromCookieFile(dirPath, slog.New(slog.NewTextHandler(io.Discard, nil))).HealthCheck(t.Context())
		assert.ErrorIs(t, err, connectadapter.ErrWalmartCookieNonRegular)

		// Exactly 4 MiB valid JSON -> accepted
		exactPath := filepath.Join(cookieDir, "exact.json")
		exact := make([]byte, connectadapter.MaxWalmartCookieFileBytes)
		for i := range exact {
			exact[i] = ' '
		}
		copy(exact, snapJSON)
		require.NoError(t, os.WriteFile(exactPath, exact, 0o600))
		require.NoError(t, NewProviderFromCookieFile(exactPath, slog.New(slog.NewTextHandler(io.Discard, nil))).HealthCheck(t.Context()))

		// 4 MiB + 1 -> rejected
		overPath := filepath.Join(cookieDir, "over.json")
		require.NoError(t, os.WriteFile(overPath, append(exact, ' '), 0o600))
		err = NewProviderFromCookieFile(overPath, slog.New(slog.NewTextHandler(io.Discard, nil))).HealthCheck(t.Context())
		assert.ErrorIs(t, err, connectadapter.ErrWalmartCookieTooLarge)

		// No leaked itemize-walmart-session-* temp directories remain.
		matches, globErr := filepath.Glob(filepath.Join(tmpBase, "itemize-walmart-session-*"))
		require.NoError(t, globErr)
		assert.Empty(t, matches, "temporary Walmart session directories must be cleaned up")
	})
}

func historyPageResp(nextCursor string, groups ...walmartclient.OrderSummary) *walmartclient.PurchaseHistoryResponse {
	resp := &walmartclient.PurchaseHistoryResponse{}
	resp.Data.OrderHistoryV2.PageInfo.NextPageCursor = nextCursor
	if groups == nil {
		resp.Data.OrderHistoryV2.OrderGroups = []walmartclient.OrderSummary{}
	} else {
		resp.Data.OrderHistoryV2.OrderGroups = groups
	}
	return resp
}

func TestProvider_FetchOrders_PurchaseHistoryPagination(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	baseOpts := providers.FetchOptions{StartDate: start, EndDate: end}

	t.Run("follows nextPageCursor across multiple pages and collapses split fulfillment groups", func(t *testing.T) {
		handler := &testLogHandler{}
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				switch req.Cursor {
				case "":
					return historyPageResp("cursor-2",
						walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1a", FulfillmentType: "DELIVERY", IsActive: false},
						walmartclient.OrderSummary{OrderID: "order-2", GroupID: "g2a", FulfillmentType: "IN_STORE", IsActive: false},
					), nil
				case "cursor-2":
					return historyPageResp("cursor-3",
						// Second fulfillment group for order-1 on a later page must collapse without warning.
						walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1b", FulfillmentType: "DFS", IsActive: false},
						// order-3 has inactive group on page 2 and active group on page 3; whole order must be skipped.
						walmartclient.OrderSummary{OrderID: "order-3", GroupID: "g3a", FulfillmentType: "DFS", IsActive: false},
					), nil
				case "cursor-3":
					return historyPageResp("   ",
						walmartclient.OrderSummary{OrderID: "order-3", GroupID: "g3b", FulfillmentType: "DELIVERY", IsActive: true},
						walmartclient.OrderSummary{OrderID: "order-4", GroupID: "g4", FulfillmentType: "DFS", IsActive: false},
					), nil
				default:
					return nil, fmt.Errorf("unexpected cursor %q", req.Cursor)
				}
			},
		}

		res, err := newProvider(client, slog.New(handler)).FetchOrders(context.Background(), baseOpts)

		require.NoError(t, err)
		assert.Empty(t, res.PartialErrors)
		require.Len(t, client.historyReqs, 3)
		assert.Equal(t, []string{"", "cursor-2", "cursor-3"}, []string{
			client.historyReqs[0].Cursor,
			client.historyReqs[1].Cursor,
			client.historyReqs[2].Cursor,
		})
		for i, req := range client.historyReqs {
			assert.Equal(t, 20, req.Limit, "page %d should request default page size 20", i+1)
			require.NotNil(t, req.MinTimestamp)
			require.NotNil(t, req.MaxTimestamp)
			assert.Equal(t, start.Unix(), *req.MinTimestamp)
			assert.Equal(t, end.Unix(), *req.MaxTimestamp)
		}
		assert.Equal(t, []detailCall{
			{orderID: "order-1", groupID: "g1a", isInStore: false},
			{orderID: "order-2", groupID: "g2a", isInStore: true},
			{orderID: "order-4", groupID: "g4", isInStore: false},
		}, client.detailCalls)
		assert.Empty(t, handler.byLevel(slog.LevelWarn))
	})

	t.Run("stops early once MaxOrders completed unique orders are collected", func(t *testing.T) {
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				switch req.Cursor {
				case "":
					return historyPageResp("cursor-2",
						walmartclient.OrderSummary{OrderID: "active-1", GroupID: "ga1", IsActive: true},
						walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1a", IsActive: false},
						walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1b", IsActive: false},
					), nil
				case "cursor-2":
					return historyPageResp("cursor-3",
						walmartclient.OrderSummary{OrderID: "order-2", GroupID: "g2", IsActive: false},
					), nil
				default:
					return nil, errors.New("unexpected page 3 fetch after MaxOrders reached")
				}
			},
		}
		opts := baseOpts
		opts.MaxOrders = 2

		res, err := newProvider(client, nil).FetchOrders(context.Background(), opts)

		require.NoError(t, err)
		assert.Empty(t, res.PartialErrors)
		require.Len(t, client.historyReqs, 2, "must fetch page 2 because active and split orders yield only 1 completed order on page 1, then stop before page 3")
		assert.Equal(t, []detailCall{
			{orderID: "order-1", groupID: "g1a", isInStore: false},
			{orderID: "order-2", groupID: "g2", isInStore: false},
		}, client.detailCalls)
	})

	t.Run("transient error on page 2 returns page 1 orders with PartialErrors", func(t *testing.T) {
		page2Err := errors.New("HTTP 502 bad gateway")
		handler := &testLogHandler{}
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				if req.Cursor == "" {
					return historyPageResp("cursor-2",
						walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1", IsActive: false},
					), nil
				}
				return nil, page2Err
			},
		}

		res, err := newProvider(client, slog.New(handler)).FetchOrders(context.Background(), baseOpts)

		require.NoError(t, err)
		require.Len(t, res.Orders, 1)
		assert.Equal(t, "order-1", res.Orders[0].GetID())
		require.Len(t, res.PartialErrors, 1)
		assert.ErrorIs(t, res.PartialErrors[0], page2Err)
		require.Len(t, handler.byLevel(slog.LevelWarn), 1)
	})

	t.Run("transient error on page 2 with zero usable orders is fatal", func(t *testing.T) {
		page2Err := errors.New("HTTP 503 unavailable")
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				if req.Cursor == "" {
					return historyPageResp("cursor-2",
						walmartclient.OrderSummary{OrderID: "active-1", GroupID: "g1", IsActive: true},
					), nil
				}
				return nil, page2Err
			},
		}

		res, err := newProvider(client, nil).FetchOrders(context.Background(), baseOpts)

		require.Error(t, err)
		assert.ErrorIs(t, err, page2Err)
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
	})

	t.Run("bot challenge on page 2 fails fast without fetching details", func(t *testing.T) {
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				if req.Cursor == "" {
					return historyPageResp("cursor-2",
						walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1", IsActive: false},
					), nil
				}
				return nil, fmt.Errorf("blocked: %w", walmartclient.ErrBotChallenge)
			},
		}

		res, err := newProvider(client, nil).FetchOrders(context.Background(), baseOpts)

		require.Error(t, err)
		assert.ErrorIs(t, err, walmartclient.ErrBotChallenge)
		assert.Empty(t, res.Orders)
		assert.Empty(t, client.detailCalls)
	})

	for _, tc := range []struct {
		name       string
		sentinel   error
		wantPrefix string
	}{
		{
			name:       "access denied on page 2 fails fast without fetching details",
			sentinel:   walmartclient.ErrAccessDenied,
			wantPrefix: "walmart session rejected while fetching purchase history (page 2)",
		},
		{
			name:       "rate limited on page 2 fails fast without fetching details",
			sentinel:   walmartclient.ErrRateLimited,
			wantPrefix: "walmart rate limited while fetching purchase history (page 2)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeWalmartClient{
				historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
					if req.Cursor == "" {
						return historyPageResp("cursor-2",
							walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1", IsActive: false},
						), nil
					}
					return nil, fmt.Errorf("blocked: %w", tc.sentinel)
				},
			}

			res, err := newProvider(client, nil).FetchOrders(context.Background(), baseOpts)

			require.Error(t, err)
			assert.ErrorIs(t, err, tc.sentinel)
			assert.Contains(t, err.Error(), tc.wantPrefix)
			assert.Empty(t, res.Orders)
			assert.Empty(t, res.PartialErrors)
			assert.Empty(t, client.detailCalls)
		})
	}

	t.Run("context canceled before page 2 fails fast without calling page 2", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				cancel()
				return historyPageResp("cursor-2",
					walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1", IsActive: false},
				), nil
			},
		}

		res, err := newProvider(client, nil).FetchOrders(ctx, baseOpts)

		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, res.Orders)
		assert.Len(t, client.historyReqs, 1)
		assert.Empty(t, client.detailCalls)
	})

	t.Run("context deadline exceeded returned by page 2 fails fast", func(t *testing.T) {
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				if req.Cursor == "" {
					return historyPageResp("cursor-2",
						walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1", IsActive: false},
					), nil
				}
				return nil, fmt.Errorf("timed out: %w", context.DeadlineExceeded)
			},
		}

		res, err := newProvider(client, nil).FetchOrders(context.Background(), baseOpts)

		require.Error(t, err)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Empty(t, res.Orders)
		assert.Empty(t, client.detailCalls)
	})

	t.Run("nil response on page 1 fails fast", func(t *testing.T) {
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, _ walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				return nil, nil
			},
		}

		res, err := newProvider(client, nil).FetchOrders(context.Background(), baseOpts)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "orderHistoryV2")
		assert.Empty(t, res.Orders)
	})

	t.Run("nil response on page 2 keeps page 1 orders and reports ErrPurchaseHistoryIncomplete", func(t *testing.T) {
		handler := &testLogHandler{}
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				if req.Cursor == "" {
					return historyPageResp("cursor-2",
						walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1", IsActive: false},
					), nil
				}
				return nil, nil
			},
		}

		res, err := newProvider(client, slog.New(handler)).FetchOrders(context.Background(), baseOpts)

		require.NoError(t, err)
		require.Len(t, res.Orders, 1)
		assert.Equal(t, "order-1", res.Orders[0].GetID())
		require.Len(t, res.PartialErrors, 1)
		assert.ErrorIs(t, res.PartialErrors[0], ErrPurchaseHistoryIncomplete)
		assert.Contains(t, res.PartialErrors[0].Error(), "orderHistoryV2")
		require.Len(t, handler.byLevel(slog.LevelWarn), 1)
	})

	t.Run("maxPages cap stops pagination and reports ErrPurchaseHistoryIncomplete", func(t *testing.T) {
		handler := &testLogHandler{}
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				switch req.Cursor {
				case "":
					return historyPageResp("cursor-2",
						walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1", IsActive: false},
					), nil
				case "cursor-2":
					return historyPageResp("cursor-3",
						walmartclient.OrderSummary{OrderID: "order-2", GroupID: "g2", IsActive: false},
					), nil
				default:
					return nil, errors.New("unexpected fetch beyond maxHistoryPages")
				}
			},
		}
		p := newProvider(client, slog.New(handler))
		p.historyPageSize = 5
		p.maxHistoryPages = 2

		res, err := p.FetchOrders(context.Background(), baseOpts)

		require.NoError(t, err)
		require.Len(t, res.Orders, 2)
		assert.Equal(t, []string{"order-1", "order-2"}, []string{res.Orders[0].GetID(), res.Orders[1].GetID()})
		require.Len(t, res.PartialErrors, 1)
		assert.ErrorIs(t, res.PartialErrors[0], ErrPurchaseHistoryIncomplete)
		require.Len(t, client.historyReqs, 2)
		assert.Equal(t, 5, client.historyReqs[0].Limit)
		assert.Equal(t, 5, client.historyReqs[1].Limit)
		require.Len(t, handler.byLevel(slog.LevelWarn), 1)
	})

	t.Run("MaxOrders satisfied on maxPages page omits ErrPurchaseHistoryIncomplete", func(t *testing.T) {
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				if req.Cursor == "" {
					return historyPageResp("cursor-2",
						walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1", IsActive: false},
					), nil
				}
				return historyPageResp("cursor-3",
					walmartclient.OrderSummary{OrderID: "order-2", GroupID: "g2", IsActive: false},
				), nil
			},
		}
		p := newProvider(client, nil)
		p.maxHistoryPages = 2
		opts := baseOpts
		opts.MaxOrders = 2

		res, err := p.FetchOrders(context.Background(), opts)

		require.NoError(t, err)
		require.Len(t, res.Orders, 2)
		assert.Empty(t, res.PartialErrors)
		assert.Len(t, client.historyReqs, 2)
	})

	t.Run("repeated cursor stops pagination and reports ErrPurchaseHistoryIncomplete", func(t *testing.T) {
		handler := &testLogHandler{}
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				if req.Cursor == "" {
					return historyPageResp("cursor-repeat",
						walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1", IsActive: false},
					), nil
				}
				return historyPageResp("  cursor-repeat  ",
					walmartclient.OrderSummary{OrderID: "order-2", GroupID: "g2", IsActive: false},
				), nil
			},
		}

		res, err := newProvider(client, slog.New(handler)).FetchOrders(context.Background(), baseOpts)

		require.NoError(t, err)
		require.Len(t, res.Orders, 2)
		require.Len(t, res.PartialErrors, 1)
		assert.ErrorIs(t, res.PartialErrors[0], ErrPurchaseHistoryIncomplete)
		assert.Len(t, client.historyReqs, 2)
		require.Len(t, handler.byLevel(slog.LevelWarn), 1)
	})

	t.Run("repeated cursor suppresses ErrPurchaseHistoryIncomplete when MaxOrders is satisfied", func(t *testing.T) {
		handler := &testLogHandler{}
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				if req.Cursor == "" {
					return historyPageResp("cursor-repeat",
						walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1", IsActive: false},
					), nil
				}
				return historyPageResp("cursor-repeat",
					walmartclient.OrderSummary{OrderID: "order-2", GroupID: "g2", IsActive: false},
				), nil
			},
		}
		opts := baseOpts
		opts.MaxOrders = 2

		res, err := newProvider(client, slog.New(handler)).FetchOrders(context.Background(), opts)

		require.NoError(t, err)
		require.Len(t, res.Orders, 2)
		assert.Empty(t, res.PartialErrors)
		assert.Empty(t, handler.byLevel(slog.LevelWarn))
	})

	t.Run("stalled empty page with non-empty cursor reports ErrPurchaseHistoryIncomplete", func(t *testing.T) {
		handler := &testLogHandler{}
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				if req.Cursor == "" {
					return historyPageResp("cursor-2",
						walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1", IsActive: false},
					), nil
				}
				return historyPageResp("cursor-3"), nil
			},
		}

		res, err := newProvider(client, slog.New(handler)).FetchOrders(context.Background(), baseOpts)

		require.NoError(t, err)
		require.Len(t, res.Orders, 1)
		assert.Equal(t, "order-1", res.Orders[0].GetID())
		require.Len(t, res.PartialErrors, 1)
		assert.ErrorIs(t, res.PartialErrors[0], ErrPurchaseHistoryIncomplete)
		assert.Len(t, client.historyReqs, 2)
		require.Len(t, handler.byLevel(slog.LevelWarn), 1)
	})

	t.Run("incomplete history with only active orders returns fatal ErrPurchaseHistoryIncomplete", func(t *testing.T) {
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, _ walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				return historyPageResp("cursor-2",
					walmartclient.OrderSummary{OrderID: "active-1", GroupID: "g1", IsActive: true},
				), nil
			},
		}
		p := newProvider(client, nil)
		p.maxHistoryPages = 1

		res, err := p.FetchOrders(context.Background(), baseOpts)

		require.Error(t, err)
		assert.ErrorIs(t, err, ErrPurchaseHistoryIncomplete)
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
	})

	t.Run("non-wrapping error on page 2 while caller context is canceled fails fast with ctx error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				if req.Cursor == "" {
					return historyPageResp("cursor-2",
						walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1", IsActive: false},
					), nil
				}
				cancel()
				return nil, errors.New("connection reset")
			},
		}

		res, err := newProvider(client, nil).FetchOrders(ctx, baseOpts)

		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, res.Orders)
		assert.Empty(t, client.detailCalls)
	})

	t.Run("nil OrderGroups on page 1 fails fast", func(t *testing.T) {
		client := &fakeWalmartClient{nilOrderGroups: true}

		res, err := newProvider(client, nil).FetchOrders(context.Background(), baseOpts)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "orderHistoryV2")
		assert.Empty(t, res.Orders)
		assert.Empty(t, client.detailCalls)
	})

	t.Run("nil OrderGroups on page 2 keeps page 1 orders and reports ErrPurchaseHistoryIncomplete", func(t *testing.T) {
		handler := &testLogHandler{}
		client := &fakeWalmartClient{
			historyFn: func(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
				if req.Cursor == "" {
					return historyPageResp("cursor-2",
						walmartclient.OrderSummary{OrderID: "order-1", GroupID: "g1", IsActive: false},
					), nil
				}
				return &walmartclient.PurchaseHistoryResponse{}, nil
			},
		}

		res, err := newProvider(client, slog.New(handler)).FetchOrders(context.Background(), baseOpts)

		require.NoError(t, err)
		require.Len(t, res.Orders, 1)
		assert.Equal(t, "order-1", res.Orders[0].GetID())
		require.Len(t, res.PartialErrors, 1)
		assert.ErrorIs(t, res.PartialErrors[0], ErrPurchaseHistoryIncomplete)
		assert.Contains(t, res.PartialErrors[0].Error(), "orderHistoryV2")
		require.Len(t, handler.byLevel(slog.LevelWarn), 1)
	})
}
