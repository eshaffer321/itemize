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
	nilResp        bool
	historyPages   []*walmartclient.PurchaseHistoryResponse
	historyErr     error
	historyErrAt   int // 1-indexed call number to fail; 0 fails all calls
	historyFn      func()
	historyReqs    []walmartclient.PurchaseHistoryRequest
	detailErr      error
	detailCalls    []detailCall
}

func (f *fakeWalmartClient) GetPurchaseHistory(_ context.Context, req walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error) {
	f.historyReqs = append(f.historyReqs, req)
	if f.historyFn != nil {
		f.historyFn()
	}
	callNum := len(f.historyReqs)
	if f.historyErr != nil && (f.historyErrAt == 0 || callNum == f.historyErrAt) {
		return nil, f.historyErr
	}
	if len(f.historyPages) > 0 {
		idx := callNum - 1
		if idx >= len(f.historyPages) {
			return &walmartclient.PurchaseHistoryResponse{}, nil
		}
		return f.historyPages[idx], nil
	}
	if f.nilResp {
		return nil, nil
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
}

func TestProvider_FetchOrders_ValidationAndPagination(t *testing.T) {
	opts := providers.FetchOptions{StartDate: time.Now().AddDate(0, 0, -7), EndDate: time.Now()}
	makePage := func(nextCursor string, ids ...string) *walmartclient.PurchaseHistoryResponse {
		resp := &walmartclient.PurchaseHistoryResponse{}
		resp.Data.OrderHistoryV2.PageInfo.NextPageCursor = nextCursor
		resp.Data.OrderHistoryV2.OrderGroups = make([]walmartclient.OrderSummary, 0, len(ids))
		for _, id := range ids {
			resp.Data.OrderHistoryV2.OrderGroups = append(resp.Data.OrderHistoryV2.OrderGroups, walmartclient.OrderSummary{
				OrderID: id,
				GroupID: "g-" + id,
			})
		}
		return resp
	}

	t.Run("rejects HTTP 200 GraphQL error response with nil OrderGroups", func(t *testing.T) {
		client := &fakeWalmartClient{nilOrderGroups: true}
		res, err := newProvider(client, nil).FetchOrders(context.Background(), opts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "orderHistoryV2")
		assert.Empty(t, res.Orders)
	})

	t.Run("rejects nil purchase history response without panicking", func(t *testing.T) {
		client := &fakeWalmartClient{nilResp: true}
		res, err := newProvider(client, nil).FetchOrders(context.Background(), opts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "orderHistoryV2")
		assert.Empty(t, res.Orders)
	})

	t.Run("paginates multi-page cursor until empty", func(t *testing.T) {
		client := &fakeWalmartClient{
			historyPages: []*walmartclient.PurchaseHistoryResponse{
				makePage("cursor-2", "order-1"),
				makePage("cursor-3", "order-2"),
				makePage("", "order-3"),
			},
		}
		res, err := newProvider(client, nil).FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		assert.Empty(t, res.PartialErrors)
		require.Len(t, res.Orders, 3)
		assert.Equal(t, "order-1", res.Orders[0].GetID())
		assert.Equal(t, "order-2", res.Orders[1].GetID())
		assert.Equal(t, "order-3", res.Orders[2].GetID())
		require.Len(t, client.historyReqs, 3)
		assert.Equal(t, "", client.historyReqs[0].Cursor)
		assert.Equal(t, "cursor-2", client.historyReqs[1].Cursor)
		assert.Equal(t, "cursor-3", client.historyReqs[2].Cursor)
	})

	t.Run("stops on repeated cursor and records partial error", func(t *testing.T) {
		client := &fakeWalmartClient{
			historyPages: []*walmartclient.PurchaseHistoryResponse{
				makePage("cursor-loop", "order-1"),
				makePage("cursor-loop", "order-2"),
			},
		}
		res, err := newProvider(client, nil).FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		require.Len(t, res.Orders, 2)
		require.Len(t, res.PartialErrors, 1)
		assert.Contains(t, res.PartialErrors[0].Error(), "cursor")
		require.Len(t, client.historyReqs, 2)
	})

	t.Run("stops at maxHistoryPages bound and records partial error", func(t *testing.T) {
		client := &fakeWalmartClient{
			historyPages: []*walmartclient.PurchaseHistoryResponse{
				makePage("cursor-2", "order-1"),
				makePage("cursor-3", "order-2"),
				makePage("", "order-3"),
			},
		}
		p := newProvider(client, nil)
		p.maxHistoryPages = 2
		res, err := p.FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		require.Len(t, res.Orders, 2)
		require.Len(t, res.PartialErrors, 1)
		assert.Contains(t, res.PartialErrors[0].Error(), "2 pages")
		require.Len(t, client.historyReqs, 2)
	})

	t.Run("stops at maxHistoryPages without partial error when completed summaries satisfy MaxOrders", func(t *testing.T) {
		client := &fakeWalmartClient{
			historyPages: []*walmartclient.PurchaseHistoryResponse{
				makePage("cursor-2", "order-1"),
				makePage("cursor-3", "order-2"),
				makePage("", "order-3"),
			},
		}
		p := newProvider(client, nil)
		p.maxHistoryPages = 2
		maxOpts := opts
		maxOpts.MaxOrders = 2
		res, err := p.FetchOrders(context.Background(), maxOpts)
		require.NoError(t, err)
		require.Len(t, res.Orders, 2)
		assert.Empty(t, res.PartialErrors)
		require.Len(t, client.historyReqs, 2)
	})

	t.Run("keeps repeated cursor partial error even when completed summaries satisfy MaxOrders", func(t *testing.T) {
		client := &fakeWalmartClient{
			historyPages: []*walmartclient.PurchaseHistoryResponse{
				makePage("cursor-loop", "order-1"),
				makePage("cursor-loop", "order-2"),
			},
		}
		maxOpts := opts
		maxOpts.MaxOrders = 2
		res, err := newProvider(client, nil).FetchOrders(context.Background(), maxOpts)
		require.NoError(t, err)
		require.Len(t, res.Orders, 2)
		require.Len(t, res.PartialErrors, 1)
		assert.Contains(t, res.PartialErrors[0].Error(), "cursor")
	})

	t.Run("caller ctx canceled while GetPurchaseHistory reports deadline exceeded wraps context.Canceled", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Hour))
		defer cancel()
		client := &fakeWalmartClient{
			historyErr: context.DeadlineExceeded,
			historyFn:  cancel,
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
