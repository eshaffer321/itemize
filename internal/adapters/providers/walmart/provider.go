package walmart

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	walmartclient "github.com/eshaffer321/walmart-client-go/v2"
)

// ErrPurchaseHistoryIncomplete indicates purchase-history pagination stopped
// before all pages were fetched (page cap, repeated cursor, stalled empty page,
// or invalid/missing orderHistoryV2 response on a subsequent page).
var ErrPurchaseHistoryIncomplete = errors.New("walmart purchase history pagination incomplete")

const (
	defaultHistoryPageSize = 20
	defaultMaxHistoryPages = 50
)

type walmartLedgerClient interface {
	GetOrderLedger(context.Context, string) (*walmartclient.OrderLedger, error)
}

type walmartAPI interface {
	walmartLedgerClient
	GetPurchaseHistory(context.Context, walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error)
	GetOrderWithGroup(context.Context, string, string, bool) (*walmartclient.Order, error)
}

// Provider implements the OrderProvider interface for Walmart
type Provider struct {
	client          walmartAPI
	cookiePath      string
	logger          *slog.Logger
	historyPageSize int
	maxHistoryPages int
}

// NewProviderFromCookieFile creates a Walmart provider that loads cookiePath
// under the shared cross-process Walmart cookie lease into an isolated 0700
// temp snapshot per operation so walmart-client-go's unconditional Store.Save()
// never clobbers a concurrent connect or resurrects a disconnected file.
func NewProviderFromCookieFile(cookiePath string, logger *slog.Logger) *Provider {
	if logger == nil {
		logger = slog.Default()
	}
	trimmed := strings.TrimSpace(cookiePath)
	if trimmed != "" {
		trimmed = filepath.Clean(trimmed)
	}
	return &Provider{
		cookiePath: trimmed,
		logger:     logger,
	}
}

func (p *Provider) openClient(operation string) (walmartAPI, func(), error) {
	if p.client != nil || p.cookiePath == "" {
		return p.client, func() {}, nil
	}

	if _, dirErr := os.Stat(filepath.Dir(p.cookiePath)); errors.Is(dirErr, os.ErrNotExist) {
		return nil, func() {}, fmt.Errorf("%w (%s); run 'itemize connect walmart'", connectadapter.ErrWalmartCookieNotFound, p.cookiePath)
	}

	lease, lockErr := connectadapter.AcquireWalmartCookieLease(p.cookiePath, operation)
	if lockErr != nil {
		return nil, func() {}, lockErr
	}

	raw, readErr := connectadapter.ReadWalmartCookieSnapshot(p.cookiePath)
	lease.Release()
	if readErr != nil {
		return nil, func() {}, readErr
	}

	return connectadapter.NewWalmartTempClient(raw, p.logger, 3)
}

// Name returns the provider identifier
func (p *Provider) Name() string {
	return "walmart"
}

// DisplayName returns the human-readable name
func (p *Provider) DisplayName() string {
	return "Walmart"
}

func cancelledFetchError(ctx context.Context, err error, prefix string) error {
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s: %w", prefix, err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(err, ctxErr) {
			return fmt.Errorf("%s: %w", prefix, err)
		}
		return fmt.Errorf("%s: %w", prefix, ctxErr)
	}
	return nil
}

// fatalWalmartFetchError wraps sentinel errors where subsequent Walmart API
// calls in the same sync would fail the same way (bot challenge, access denied,
// or rate limit), returning nil for non-fatal errors.
func fatalWalmartFetchError(err error, action string) error {
	switch {
	case errors.Is(err, walmartclient.ErrBotChallenge), errors.Is(err, walmartclient.ErrAccessDenied):
		return fmt.Errorf("walmart session rejected while %s: %w", action, err)
	case errors.Is(err, walmartclient.ErrRateLimited):
		return fmt.Errorf("walmart rate limited while %s: %w", action, err)
	default:
		return nil
	}
}

// FetchOrders fetches orders within the specified date range
func (p *Provider) FetchOrders(ctx context.Context, opts providers.FetchOptions) (providers.FetchResult, error) {
	client, cleanup, err := p.openClient("walmart sync")
	if err != nil {
		return providers.FetchResult{}, err
	}
	defer cleanup()

	p.logger.Info("fetching orders",
		slog.Time("start_date", opts.StartDate),
		slog.Time("end_date", opts.EndDate),
		slog.Int("max_orders", opts.MaxOrders),
	)

	allGroups, historyErrs, err := p.fetchPurchaseHistory(ctx, client, opts)
	if err != nil {
		return providers.FetchResult{}, err
	}

	collapsed := collapseOrderSummaries(allGroups)
	if collapsed.emptyOrderIDCount > 0 {
		p.logger.Warn("skipping Walmart order summaries with empty order ID",
			slog.Int("count", collapsed.emptyOrderIDCount))
	}
	completedSummaries := make([]walmartclient.OrderSummary, 0, len(collapsed.orders))
	for _, entry := range collapsed.orders {
		if entry.distinctGroupCount > 1 {
			p.logger.Debug("collapsed multi-group Walmart order summary",
				slog.String("order_id", entry.summary.OrderID),
				slog.Int("group_count", entry.distinctGroupCount),
				slog.Bool("is_active", entry.summary.IsActive))
		}
		for _, dupGroupID := range entry.duplicateGroupIDs {
			attrs := []any{slog.String("order_id", entry.summary.OrderID)}
			if dupGroupID != "" {
				attrs = append(attrs, slog.String("group_id", dupGroupID))
			}
			p.logger.Warn("duplicate order summary returned by Walmart; collapsing duplicate", attrs...)
		}
		if entry.inStoreConflict {
			p.logger.Warn("conflicting fulfillment types for Walmart order summary; using first occurrence",
				slog.String("order_id", entry.summary.OrderID),
				slog.String("fulfillment_type", entry.summary.FulfillmentType))
		}
		if entry.summary.IsActive {
			p.logger.Debug("skipping active Walmart order before detail fetch",
				slog.String("order_id", entry.summary.OrderID))
			continue
		}
		completedSummaries = append(completedSummaries, entry.summary)
	}
	orderSummaries := completedSummaries
	if opts.MaxOrders > 0 && len(orderSummaries) > opts.MaxOrders {
		orderSummaries = orderSummaries[:opts.MaxOrders]
	}

	// Convert OrderSummary to full Orders
	var providerOrders []providers.Order
	partialErrors := append([]error(nil), historyErrs...)
	for _, summary := range orderSummaries {
		// Check for context cancellation before each order fetch
		if err := ctx.Err(); err != nil {
			return providers.FetchResult{}, fmt.Errorf("cancelled during order fetch: %w", err)
		}

		// The domain order requires details even when IncludeDetails is false.
		isInStore := summary.FulfillmentType == "IN_STORE"
		fullOrder, err := client.GetOrderWithGroup(ctx, summary.OrderID, summary.GroupID, isInStore)
		if err != nil {
			if cancelErr := cancelledFetchError(ctx, err, "cancelled during order fetch"); cancelErr != nil {
				return providers.FetchResult{}, cancelErr
			}
			if fatalErr := fatalWalmartFetchError(err, "fetching order details"); fatalErr != nil {
				return providers.FetchResult{}, fatalErr
			}
			p.logger.Warn("failed to fetch order details, skipping",
				slog.String("order_id", summary.OrderID),
				slog.String("error", err.Error()))
			partialErrors = append(partialErrors, fmt.Errorf("walmart order %s: %w", summary.OrderID, err))
			continue
		}

		order := NewOrder(fullOrder, nil, p.logger)
		order.client = client
		order.ctx = ctx
		order.inStore = isInStore
		providerOrders = append(providerOrders, order)
	}

	if len(providerOrders) == 0 && len(partialErrors) > 0 {
		return providers.FetchResult{}, fmt.Errorf("failed to fetch any Walmart orders (%d failed): %w", len(partialErrors), errors.Join(partialErrors...))
	}

	p.logger.Info("fetched orders",
		slog.Int("total", len(providerOrders)),
		slog.Int("partial_errors", len(partialErrors)),
	)

	return providers.FetchResult{Orders: providerOrders, PartialErrors: partialErrors}, nil
}

func (p *Provider) fetchPurchaseHistory(ctx context.Context, client walmartAPI, opts providers.FetchOptions) ([]walmartclient.OrderSummary, []error, error) {
	pageSize := p.historyPageSize
	if pageSize <= 0 {
		pageSize = defaultHistoryPageSize
	}
	maxPages := p.maxHistoryPages
	if maxPages <= 0 {
		maxPages = defaultMaxHistoryPages
	}

	minTimestamp := opts.StartDate.Unix()
	maxTimestamp := opts.EndDate.Unix()

	var allGroups []walmartclient.OrderSummary
	var historyErrs []error
	seenCursors := make(map[string]struct{})
	cursor := ""

	for page := 1; ; page++ {
		if page > 1 {
			if err := ctx.Err(); err != nil {
				return nil, nil, fmt.Errorf("cancelled during purchase history fetch: %w", err)
			}
		}

		req := walmartclient.PurchaseHistoryRequest{
			Cursor:       cursor,
			Limit:        pageSize,
			MinTimestamp: &minTimestamp,
			MaxTimestamp: &maxTimestamp,
		}

		resp, err := client.GetPurchaseHistory(ctx, req)
		if err != nil {
			if page == 1 {
				if cancelErr := cancelledFetchError(ctx, err, "cancelled during purchase history fetch"); cancelErr != nil {
					return nil, nil, cancelErr
				}
				return nil, nil, fmt.Errorf("failed to fetch walmart orders: %w", err)
			}
			if cancelErr := cancelledFetchError(ctx, err, "cancelled during purchase history fetch"); cancelErr != nil {
				return nil, nil, cancelErr
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, nil, fmt.Errorf("cancelled during purchase history fetch: %w", err)
			}
			if fatalErr := fatalWalmartFetchError(err, fmt.Sprintf("fetching purchase history (page %d)", page)); fatalErr != nil {
				return nil, nil, fatalErr
			}
			p.logger.Warn("failed to fetch purchase history page; continuing with fetched pages",
				slog.Int("page", page),
				slog.String("error", err.Error()))
			historyErrs = append(historyErrs, fmt.Errorf("walmart purchase history page %d: %w", page, err))
			break
		}

		if _, err := connectadapter.ValidateWalmartHistoryResponse(resp); err != nil {
			if page == 1 {
				return nil, nil, fmt.Errorf("failed to fetch walmart orders: %w", err)
			}
			p.logger.Warn("invalid purchase history response; stopping pagination",
				slog.Int("page", page),
				slog.String("error", err.Error()))
			historyErrs = append(historyErrs, fmt.Errorf("walmart purchase history page %d: %w: %w", page, ErrPurchaseHistoryIncomplete, err))
			break
		}

		groups := resp.Data.OrderHistoryV2.OrderGroups
		allGroups = append(allGroups, groups...)

		nextCursor := strings.TrimSpace(resp.Data.OrderHistoryV2.PageInfo.NextPageCursor)
		if nextCursor == "" {
			break
		}
		// Intentional trade-off to bound pagination requests: stopping early may miss an active split-fulfillment group on a later page.
		if opts.MaxOrders > 0 && countCompletedOrders(allGroups) >= opts.MaxOrders {
			break
		}

		if len(groups) == 0 {
			p.logger.Warn("Walmart purchase history returned empty page with nextPageCursor; stopping pagination",
				slog.Int("page", page))
			historyErrs = append(historyErrs, fmt.Errorf("walmart purchase history returned empty page %d with nextPageCursor: %w", page, ErrPurchaseHistoryIncomplete))
			break
		}
		if _, seen := seenCursors[nextCursor]; seen {
			p.logger.Warn("Walmart purchase history returned repeated nextPageCursor; stopping pagination",
				slog.Int("page", page))
			historyErrs = append(historyErrs, fmt.Errorf("walmart purchase history repeated cursor on page %d: %w", page, ErrPurchaseHistoryIncomplete))
			break
		}
		seenCursors[nextCursor] = struct{}{}

		if page >= maxPages {
			p.logger.Warn("Walmart purchase history reached max pages cap; stopping pagination",
				slog.Int("page", page),
				slog.Int("max_pages", maxPages))
			historyErrs = append(historyErrs, fmt.Errorf("walmart purchase history pagination stopped after %d pages: %w", maxPages, ErrPurchaseHistoryIncomplete))
			break
		}

		cursor = nextCursor
	}

	return allGroups, historyErrs, nil
}

func countCompletedOrders(groups []walmartclient.OrderSummary) int {
	collapsed := collapseOrderSummaries(groups)
	count := 0
	for _, entry := range collapsed.orders {
		if !entry.summary.IsActive {
			count++
		}
	}
	return count
}

type collapsedOrderSummary struct {
	summary            walmartclient.OrderSummary
	distinctGroupCount int
	duplicateGroupIDs  []string
	inStoreConflict    bool
}

type collapseOrderResult struct {
	orders            []collapsedOrderSummary
	emptyOrderIDCount int
}

// collapseOrderSummaries collapses Walmart purchase-history orderGroups entries
// by OrderID while preserving first-seen order. Distinct non-empty GroupIDs
// under the same OrderID represent normal split-fulfillment groups (e.g. store
// delivery plus shipping); repeated or blank GroupIDs are recorded as genuine
// duplicates. An order is marked IsActive if any of its groups is active.
func collapseOrderSummaries(orderSummaries []walmartclient.OrderSummary) collapseOrderResult {
	if len(orderSummaries) == 0 {
		return collapseOrderResult{}
	}

	orders := make([]collapsedOrderSummary, 0, len(orderSummaries))
	seenGroups := make([]map[string]bool, 0, len(orderSummaries))
	indexByOrderID := make(map[string]int, len(orderSummaries))
	emptyOrderIDCount := 0

	for _, raw := range orderSummaries {
		orderID := strings.TrimSpace(raw.OrderID)
		if orderID == "" {
			emptyOrderIDCount++
			continue
		}

		groupID := strings.TrimSpace(raw.GroupID)
		if idx, exists := indexByOrderID[orderID]; exists {
			entry := &orders[idx]
			groups := seenGroups[idx]

			entry.summary.IsActive = entry.summary.IsActive || raw.IsActive
			if (entry.summary.FulfillmentType == "IN_STORE") != (raw.FulfillmentType == "IN_STORE") {
				entry.inStoreConflict = true
			}

			switch {
			case groupID == "":
				entry.duplicateGroupIDs = append(entry.duplicateGroupIDs, "")
			case entry.summary.GroupID == "":
				// First occurrence had no group ID; backfill this one and warn
				// because we cannot confirm the earlier blank entry was distinct.
				entry.summary.GroupID = groupID
				groups[groupID] = true
				entry.distinctGroupCount++
				entry.duplicateGroupIDs = append(entry.duplicateGroupIDs, groupID)
			case groups[groupID]:
				entry.duplicateGroupIDs = append(entry.duplicateGroupIDs, groupID)
			default:
				groups[groupID] = true
				entry.distinctGroupCount++
			}
			continue
		}

		summary := raw
		summary.OrderID = orderID
		summary.GroupID = groupID

		groups := make(map[string]bool, 2)
		distinctCount := 0
		if groupID != "" {
			groups[groupID] = true
			distinctCount = 1
		}

		indexByOrderID[orderID] = len(orders)
		orders = append(orders, collapsedOrderSummary{
			summary:            summary,
			distinctGroupCount: distinctCount,
		})
		seenGroups = append(seenGroups, groups)
	}

	return collapseOrderResult{
		orders:            orders,
		emptyOrderIDCount: emptyOrderIDCount,
	}
}

// GetOrderDetails fetches full details for a specific order
func (p *Provider) GetOrderDetails(ctx context.Context, orderID string) (providers.Order, error) {
	// Note: We need to know if it's in-store or not, which we can't determine from just the ID
	// This is a limitation we'll need to handle
	p.logger.Warn("GetOrderDetails called without fulfillment type context",
		slog.String("order_id", orderID))
	return nil, fmt.Errorf("GetOrderDetails not supported for Walmart without fulfillment type")
}

// HealthCheck verifies the provider is accessible
func (p *Provider) HealthCheck(ctx context.Context) error {
	client, cleanup, err := p.openClient("walmart doctor")
	if err != nil {
		return err
	}
	defer cleanup()

	// Try to fetch recent purchase history as a health check
	now := time.Now()
	oneWeekAgo := now.AddDate(0, 0, -7).Unix()
	nowTimestamp := now.Unix()

	req := walmartclient.PurchaseHistoryRequest{
		Limit:        1,
		MinTimestamp: &oneWeekAgo,
		MaxTimestamp: &nowTimestamp,
	}

	resp, err := client.GetPurchaseHistory(ctx, req)
	if err != nil {
		return fmt.Errorf("walmart health check failed: %w", err)
	}
	if _, err := connectadapter.ValidateWalmartHistoryResponse(resp); err != nil {
		return fmt.Errorf("walmart health check failed: %w", err)
	}
	return nil
}
