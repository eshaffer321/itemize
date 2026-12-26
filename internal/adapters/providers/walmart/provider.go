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

type walmartLedgerClient interface {
	GetOrderLedger(context.Context, string) (*walmartclient.OrderLedger, error)
}

type walmartAPI interface {
	walmartLedgerClient
	GetPurchaseHistory(context.Context, walmartclient.PurchaseHistoryRequest) (*walmartclient.PurchaseHistoryResponse, error)
	GetOrderWithGroup(context.Context, string, string, bool) (*walmartclient.Order, error)
}

const defaultMaxHistoryPages = 50

// Provider implements the OrderProvider interface for Walmart
type Provider struct {
	client          walmartAPI
	cookiePath      string
	logger          *slog.Logger
	maxHistoryPages int
}

func (p *Provider) historyPageLimit() int {
	if p.maxHistoryPages > 0 {
		return p.maxHistoryPages
	}
	return defaultMaxHistoryPages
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

func cancelledFetchError(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("cancelled during order fetch: %w", err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(err, ctxErr) {
			return fmt.Errorf("cancelled during order fetch: %w", err)
		}
		return fmt.Errorf("cancelled during order fetch: %w", ctxErr)
	}
	return nil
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

	// Calculate timestamps for Walmart API
	minTimestamp := opts.StartDate.Unix()
	maxTimestamp := opts.EndDate.Unix()

	// Fetch purchase history across all cursor pages up to the safety limit.
	var allOrderGroups []walmartclient.OrderSummary
	var partialErrors []error
	cursor := ""
	seenCursors := make(map[string]bool)
	maxPages := p.historyPageLimit()
	hitMaxPages := false
	for page := 0; page < maxPages; page++ {
		if err := ctx.Err(); err != nil {
			return providers.FetchResult{}, fmt.Errorf("cancelled during order fetch: %w", err)
		}
		req := walmartclient.PurchaseHistoryRequest{
			Cursor:       cursor,
			MinTimestamp: &minTimestamp,
			MaxTimestamp: &maxTimestamp,
		}
		resp, err := client.GetPurchaseHistory(ctx, req)
		if err != nil {
			if cancelErr := cancelledFetchError(ctx, err); cancelErr != nil {
				return providers.FetchResult{}, cancelErr
			}
			return providers.FetchResult{}, fmt.Errorf("failed to fetch walmart orders: %w", err)
		}
		if _, err := connectadapter.ValidateWalmartHistoryResponse(resp); err != nil {
			return providers.FetchResult{}, fmt.Errorf("failed to fetch walmart orders: %w", err)
		}
		allOrderGroups = append(allOrderGroups, resp.Data.OrderHistoryV2.OrderGroups...)
		nextCursor := strings.TrimSpace(resp.Data.OrderHistoryV2.PageInfo.NextPageCursor)
		if nextCursor == "" {
			break
		}
		if seenCursors[nextCursor] {
			p.logger.Warn("Walmart purchase history returned repeated cursor; stopping pagination",
				slog.Int("page", page+1),
				slog.String("cursor", nextCursor))
			partialErrors = append(partialErrors, fmt.Errorf("walmart purchase history repeated cursor %q on page %d; results may be incomplete", nextCursor, page+1))
			break
		}
		if page+1 >= maxPages {
			hitMaxPages = true
			break
		}
		seenCursors[nextCursor] = true
		cursor = nextCursor
	}

	collapsed := collapseOrderSummaries(allOrderGroups)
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
	if hitMaxPages && (opts.MaxOrders <= 0 || len(completedSummaries) < opts.MaxOrders) {
		p.logger.Warn("Walmart purchase history reached max page limit; stopping pagination",
			slog.Int("max_pages", maxPages))
		partialErrors = append(partialErrors, fmt.Errorf("walmart purchase history stopped after %d pages with more orders remaining", maxPages))
	}
	if opts.MaxOrders > 0 && len(orderSummaries) > opts.MaxOrders {
		orderSummaries = orderSummaries[:opts.MaxOrders]
	}

	// Convert OrderSummary to full Orders
	var providerOrders []providers.Order
	detailFailureCount := 0
	for _, summary := range orderSummaries {
		// Check for context cancellation before each order fetch
		if err := ctx.Err(); err != nil {
			return providers.FetchResult{}, fmt.Errorf("cancelled during order fetch: %w", err)
		}

		// The domain order requires details even when IncludeDetails is false.
		isInStore := summary.FulfillmentType == "IN_STORE"
		fullOrder, err := client.GetOrderWithGroup(ctx, summary.OrderID, summary.GroupID, isInStore)
		if err != nil {
			if cancelErr := cancelledFetchError(ctx, err); cancelErr != nil {
				return providers.FetchResult{}, cancelErr
			}
			if errors.Is(err, walmartclient.ErrBotChallenge) {
				return providers.FetchResult{}, fmt.Errorf("walmart session rejected while fetching order details: %w", err)
			}
			p.logger.Warn("failed to fetch order details, skipping",
				slog.String("order_id", summary.OrderID),
				slog.String("error", err.Error()))
			partialErrors = append(partialErrors, fmt.Errorf("walmart order %s: %w", summary.OrderID, err))
			detailFailureCount++
			continue
		}

		order := NewOrder(fullOrder, nil, p.logger)
		order.client = client
		order.ctx = ctx
		order.inStore = isInStore
		providerOrders = append(providerOrders, order)
	}

	if len(providerOrders) == 0 && detailFailureCount > 0 {
		return providers.FetchResult{}, fmt.Errorf("failed to fetch any Walmart order details (%d failed): %w", detailFailureCount, errors.Join(partialErrors...))
	}

	p.logger.Info("fetched orders", slog.Int("total", len(providerOrders)))

	return providers.FetchResult{Orders: providerOrders, PartialErrors: partialErrors}, nil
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
