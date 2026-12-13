package walmart

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	walmartclient "github.com/eshaffer321/walmart-client-go/v2"
)

const maxWalmartCookieFileBytes = 4 << 20 // 4 MiB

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
	client     walmartAPI
	cookiePath string
	logger     *slog.Logger
	rateLimit  time.Duration
}

// NewProvider creates a new Walmart provider backed by an injected client.
// Note: Caller is responsible for adding any scoping attributes (e.g., system="walmart")
func NewProvider(client *walmartclient.WalmartClient, logger *slog.Logger) *Provider {
	if client == nil {
		return newProvider(nil, logger)
	}
	return newProvider(client, logger)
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
		rateLimit:  2 * time.Second,
	}
}

func newProvider(client walmartAPI, logger *slog.Logger) *Provider {
	if logger == nil {
		logger = slog.Default()
	}
	return &Provider{
		client:    client,
		logger:    logger,
		rateLimit: 2 * time.Second,
	}
}

func (p *Provider) openClient(operation string) (walmartAPI, func(), error) {
	if p.client != nil || p.cookiePath == "" {
		return p.client, func() {}, nil
	}

	if _, dirErr := os.Stat(filepath.Dir(p.cookiePath)); errors.Is(dirErr, os.ErrNotExist) {
		return nil, func() {}, fmt.Errorf("walmart cookies not found (%s); run 'itemize connect walmart'", p.cookiePath)
	}

	lease, lockErr := connectadapter.AcquireWalmartCookieLease(p.cookiePath, operation)
	if lockErr != nil {
		return nil, func() {}, lockErr
	}

	raw, readErr := readWalmartCookieSnapshot(p.cookiePath)
	lease.Release()
	if readErr != nil {
		return nil, func() {}, readErr
	}

	tmpDir, err := os.MkdirTemp("", "itemize-walmart-session-*")
	if err != nil {
		return nil, func() {}, fmt.Errorf("create temporary Walmart session directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }
	if runtime.GOOS != "windows" {
		// #nosec G302 -- temp dir holds transient Walmart cookies during sync/doctor; 0700 is intentional.
		if err := os.Chmod(tmpDir, 0o700); err != nil {
			cleanup()
			return nil, func() {}, fmt.Errorf("secure temporary Walmart session directory: %w", err)
		}
	}

	tempPath := filepath.Join(tmpDir, "cookies.json")
	if err := os.WriteFile(tempPath, raw, 0o600); err != nil {
		cleanup()
		return nil, func() {}, fmt.Errorf("write temporary Walmart session snapshot: %w", err)
	}

	client, err := walmartclient.NewWalmartClient(walmartclient.ClientConfig{
		RateLimit:       2 * time.Second,
		LedgerRateLimit: 30 * time.Second,
		MaxRetries:      3,
		AutoSave:        false,
		CookieDir:       tmpDir,
		CookieFile:      tempPath,
		Logger:          p.logger,
	})
	if err != nil {
		cleanup()
		return nil, func() {}, fmt.Errorf("failed to create Walmart client: %w", err)
	}
	return client, cleanup, nil
}

func readWalmartCookieSnapshot(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("walmart cookies not found (%s); run 'itemize connect walmart'", path)
		}
		return nil, fmt.Errorf("inspect Walmart cookie file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing symlink Walmart cookie file %q", path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing non-regular Walmart cookie path %q", path)
	}
	if info.Size() == 0 {
		return nil, fmt.Errorf("walmart cookie file %q is empty; run 'itemize connect walmart'", path)
	}
	if info.Size() > maxWalmartCookieFileBytes {
		return nil, fmt.Errorf("walmart cookie file %q exceeds %d bytes", path, maxWalmartCookieFileBytes)
	}
	// #nosec G304 -- path is the Lstat-verified regular Walmart cookie snapshot.
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open Walmart cookie file: %w", err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxWalmartCookieFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read Walmart cookie file: %w", err)
	}
	if len(data) > maxWalmartCookieFileBytes {
		return nil, fmt.Errorf("walmart cookie file %q exceeds %d bytes", path, maxWalmartCookieFileBytes)
	}
	return data, nil
}

// Name returns the provider identifier
func (p *Provider) Name() string {
	return "walmart"
}

// DisplayName returns the human-readable name
func (p *Provider) DisplayName() string {
	return "Walmart"
}

// FetchOrders fetches orders within the specified date range
func (p *Provider) FetchOrders(ctx context.Context, opts providers.FetchOptions) ([]providers.Order, error) {
	client, cleanup, err := p.openClient("walmart sync")
	if err != nil {
		return nil, err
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

	// Create request for purchase history
	req := walmartclient.PurchaseHistoryRequest{
		MinTimestamp: &minTimestamp,
		MaxTimestamp: &maxTimestamp,
	}

	// Fetch purchase history from Walmart API
	resp, err := client.GetPurchaseHistory(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch walmart orders: %w", err)
	}

	collapsed := collapseOrderSummaries(resp.Data.OrderHistoryV2.OrderGroups)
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
	for _, summary := range orderSummaries {
		// Check for context cancellation before each order fetch
		if err := ctx.Err(); err != nil {
			return providerOrders, fmt.Errorf("cancelled during order fetch: %w", err)
		}

		// The domain order requires details even when IncludeDetails is false.
		isInStore := summary.FulfillmentType == "IN_STORE"
		fullOrder, err := client.GetOrderWithGroup(ctx, summary.OrderID, summary.GroupID, isInStore)
		if err != nil {
			if errors.Is(err, walmartclient.ErrBotChallenge) {
				return providerOrders, fmt.Errorf("walmart session rejected while fetching order details: %w", err)
			}
			p.logger.Warn("failed to fetch order details, skipping",
				slog.String("order_id", summary.OrderID),
				slog.String("error", err.Error()))
			continue
		}

		providerOrders = append(providerOrders, &Order{
			walmartOrder: fullOrder,
			client:       client,
			logger:       p.logger,
			ctx:          ctx,
			inStore:      isInStore,
		})
	}

	p.logger.Info("fetched orders", slog.Int("total", len(providerOrders)))

	return providerOrders, nil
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

// SupportsDeliveryTips returns true if provider supports delivery tips
func (p *Provider) SupportsDeliveryTips() bool {
	return true // Walmart has delivery orders with tips
}

// SupportsRefunds returns true if provider supports refunds
func (p *Provider) SupportsRefunds() bool {
	return true
}

// SupportsBulkFetch returns true if provider supports bulk fetching
func (p *Provider) SupportsBulkFetch() bool {
	return true
}

// GetRateLimit returns the rate limit for API calls
func (p *Provider) GetRateLimit() time.Duration {
	return p.rateLimit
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
	if resp == nil || resp.Data.OrderHistoryV2.OrderGroups == nil {
		return errors.New("walmart health check failed: purchase history returned no orderHistoryV2 data (session rejected or GraphQL error)")
	}
	return nil
}
