package walmart

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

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

// Provider implements the OrderProvider interface for Walmart
type Provider struct {
	client    walmartAPI
	logger    *slog.Logger
	rateLimit time.Duration
}

// NewProvider creates a new Walmart provider
// Note: Caller is responsible for adding any scoping attributes (e.g., system="walmart")
func NewProvider(client *walmartclient.WalmartClient, logger *slog.Logger) *Provider {
	if client == nil {
		return newProvider(nil, logger)
	}
	return newProvider(client, logger)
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
	resp, err := p.client.GetPurchaseHistory(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch walmart orders: %w", err)
	}

	orderSummaries, duplicates := dedupeOrderSummariesByID(resp.Data.OrderHistoryV2.OrderGroups)
	for _, orderID := range duplicates {
		p.logger.Warn("duplicate order summary returned by Walmart; using first occurrence",
			slog.String("order_id", orderID))
	}
	completedSummaries := make([]walmartclient.OrderSummary, 0, len(orderSummaries))
	for _, summary := range orderSummaries {
		if summary.IsActive {
			p.logger.Debug("skipping active Walmart order before detail fetch",
				slog.String("order_id", summary.OrderID))
			continue
		}
		completedSummaries = append(completedSummaries, summary)
	}
	orderSummaries = completedSummaries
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
		fullOrder, err := p.client.GetOrderWithGroup(ctx, summary.OrderID, summary.GroupID, isInStore)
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
			client:       p.client,
			logger:       p.logger,
			ctx:          ctx,
			inStore:      isInStore,
		})
	}

	p.logger.Info("fetched orders", slog.Int("total", len(providerOrders)))

	return providerOrders, nil
}

func dedupeOrderSummariesByID(orderSummaries []walmartclient.OrderSummary) ([]walmartclient.OrderSummary, []string) {
	if len(orderSummaries) == 0 {
		return nil, nil
	}

	deduped := make([]walmartclient.OrderSummary, 0, len(orderSummaries))
	seen := make(map[string]bool, len(orderSummaries))
	var duplicates []string

	for _, summary := range orderSummaries {
		if seen[summary.OrderID] {
			duplicates = append(duplicates, summary.OrderID)
			continue
		}
		seen[summary.OrderID] = true
		deduped = append(deduped, summary)
	}

	return deduped, duplicates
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
	// Try to fetch recent purchase history as a health check
	now := time.Now()
	oneWeekAgo := now.AddDate(0, 0, -7).Unix()
	nowTimestamp := now.Unix()

	req := walmartclient.PurchaseHistoryRequest{
		MinTimestamp: &oneWeekAgo,
		MaxTimestamp: &nowTimestamp,
	}

	_, err := p.client.GetPurchaseHistory(ctx, req)
	if err != nil {
		return fmt.Errorf("walmart health check failed: %w", err)
	}
	return nil
}
