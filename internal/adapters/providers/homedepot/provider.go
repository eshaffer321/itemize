// Package homedepot implements providers.OrderProvider for Home Depot
// purchases. It wraps github.com/keithah/homedepot-go, which speaks the
// internal /oms/customer/order/v1 endpoints homedepot.com itself uses via
// cookie-replay auth.
package homedepot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	hdgo "github.com/keithah/homedepot-go"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
)

// hdClient is the subset of homedepot-go's *Client the provider depends on.
// Extracting it as an interface lets us mock the client in tests without
// spinning up an httptest server.
type hdClient interface {
	ListOrders(ctx context.Context, start, end time.Time) ([]hdgo.OrderSummary, error)
	GetOrder(ctx context.Context, summary hdgo.OrderSummary) (hdgo.OrderDetail, error)
	HealthCheck(ctx context.Context) error
}

const (
	// defaultRateLimit is the pause between successive /orderdetails requests
	// when config does not set providers.homedepot.rate_limit.
	defaultRateLimit = 1 * time.Second
	// maxDetailAttempts bounds retries of a rate-limited detail request.
	maxDetailAttempts = 3
	// orderLookupDays is how far back -order-id searches. Home Depot keeps
	// about 24 months of purchase history.
	orderLookupDays = 730
)

// Provider is the Home Depot OrderProvider.
type Provider struct {
	client    hdClient
	logger    *slog.Logger
	rateLimit time.Duration
	sleep     func(ctx context.Context, d time.Duration) error
	now       func() time.Time
}

// NewProvider constructs a Home Depot provider from a homedepot-go client.
// rateLimit is the pause between successive order-detail requests; zero or
// negative uses the 1s default. Callers are responsible for scoping the
// logger (e.g. system="homedepot").
func NewProvider(client *hdgo.Client, logger *slog.Logger, rateLimit time.Duration) *Provider {
	var p *Provider
	if client == nil {
		p = newProvider(nil, logger)
	} else {
		p = newProvider(client, logger)
	}
	if rateLimit > 0 {
		p.rateLimit = rateLimit
	}
	return p
}

func newProvider(client hdClient, logger *slog.Logger) *Provider {
	if logger == nil {
		logger = slog.Default()
	}
	return &Provider{
		client:    client,
		logger:    logger,
		rateLimit: defaultRateLimit,
		sleep:     sleepContext,
		now:       time.Now,
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Name is the CLI-facing identifier.
func (p *Provider) Name() string { return "homedepot" }

// DisplayName is the human-readable identifier. It's also what the sync
// orchestrator uses when substring-matching against Monarch merchant
// names (see internal/application/sync/fetch.go), so "Home Depot"
// matches "THE HOME DEPOT" (case-insensitive) cleanly.
func (p *Provider) DisplayName() string { return "Home Depot" }

// FetchOrders returns full-detail orders whose salesDate falls in the
// given range. Follows the same "always fetch details" pattern as the
// Walmart provider — the domain layer requires them for categorization.
//
// Detail requests are paced by the provider rate limit, and rate-limited
// requests are retried with backoff. Systemic failures (auth, throttling
// that outlasts retries, network or 5xx outages, cancellation) abort the
// fetch with an error. Isolated failures (one order's 4xx or malformed
// response) skip that order; if every order fails, FetchOrders returns an
// error so the sync is not reported as an empty success. Returns do not count
// toward that error: one that cannot be read is only a warning. All returned
// errors are sanitized (see SanitizeError).
func (p *Provider) FetchOrders(ctx context.Context, opts providers.FetchOptions) (providers.FetchResult, error) {
	if p.client == nil {
		return providers.FetchResult{}, fmt.Errorf("home depot client not initialized")
	}

	p.logger.Info("fetching orders",
		slog.Time("start_date", opts.StartDate),
		slog.Time("end_date", opts.EndDate),
		slog.Int("max_orders", opts.MaxOrders),
	)

	summaries, err := p.client.ListOrders(ctx, opts.StartDate, opts.EndDate)
	if err != nil {
		return providers.FetchResult{}, fmt.Errorf("failed to list home depot orders: %w", SanitizeError(err))
	}

	orders := make([]providers.Order, 0, len(summaries))
	var skipped []string
	purchases := 0 // refunds must not hide that every purchase failed
	seen := make(map[string]bool, len(summaries))
	attempted := 0
	for _, summary := range summaries {
		if opts.MaxOrders > 0 && len(orders) >= opts.MaxOrders {
			break
		}
		if err := ctx.Err(); err != nil {
			return providers.FetchResult{}, fmt.Errorf("cancelled during order fetch: %w", SanitizeError(err))
		}

		// Cancelled orders were never charged.
		if isCancelled(summary) {
			p.logger.Debug("skipping cancelled home depot order",
				slog.String("order_ref", summaryRef(summary)),
				slog.String("status", summary.OrderStatus))
			continue
		}

		// Returns appear as their own summary with a negative total, reusing
		// the original order number online.
		id, isRefund := summaryID(summary), isReturn(summary)
		if isRefund {
			id = refundID(summary)
		}
		if id == "" {
			p.logger.Warn("skipping home depot order with incomplete identity",
				slog.String("order_ref", summaryRef(summary)),
				slog.String("origin", summary.OrderOrigin))
			if !isRefund {
				skipped = append(skipped, summaryRef(summary))
			}
			continue
		}
		if seen[id] {
			p.logger.Debug("skipping duplicate home depot order summary", slog.String("order_id", id))
			continue
		}

		if attempted > 0 {
			if err := p.sleep(ctx, p.rateLimit); err != nil {
				return providers.FetchResult{}, fmt.Errorf("cancelled during order fetch: %w", SanitizeError(err))
			}
		}
		attempted++

		detail, err := p.getOrderWithRetry(ctx, summary)
		if err != nil {
			var hdErr *Error
			if errors.As(err, &hdErr) && hdErr.systemic() {
				return providers.FetchResult{}, fmt.Errorf("failed to fetch home depot order details: %w", err)
			}
			p.logger.Warn("failed to fetch home depot order details, skipping",
				slog.String("order_ref", summaryRef(summary)),
				slog.String("origin", summary.OrderOrigin),
				slog.String("error", err.Error()))
			if !isRefund {
				skipped = append(skipped, summaryRef(summary))
			}
			continue
		}
		if isRefund {
			refund, err := newRefundOrder(summary, detail)
			if err != nil {
				p.logger.Warn("skipping home depot refund; categorize it by hand",
					slog.String("order_ref", id),
					slog.Float64("refund", summary.TotalAmount),
					slog.String("reason", err.Error()))
				continue
			}
			seen[id] = true
			orders = append(orders, refund)
			continue
		}
		order := &Order{summary: summary, detail: detail}
		if isUncharged(order) {
			p.logger.Debug("skipping uncharged home depot order",
				slog.String("order_ref", id),
				slog.String("status", detail.StatusDescription))
			continue // a charged summary with the same ID may follow
		}
		// An empty 200 response has no items; accepting it would record the
		// order as processed without categorizing anything.
		if len(order.GetItems()) == 0 {
			p.logger.Warn("home depot order details have no items, skipping", slog.String("order_ref", id))
			skipped = append(skipped, id)
			continue
		}
		seen[id] = true
		if isPartiallyReturned(summary, detail) {
			p.logger.Warn("skipping partially returned home depot order; its items no longer add up to the original charge",
				slog.String("order_ref", id),
				slog.Float64("charged", summary.TotalAmount),
				slog.Float64("current_total", detail.GrandTotalAmount))
			continue
		}
		if hasReturnedLines(detail) {
			p.logger.Warn("skipping home depot exchange receipt; split it by hand", slog.String("order_ref", id))
			continue
		}
		orders = append(orders, order)
		purchases++
	}

	if len(skipped) > 0 {
		p.logger.Warn("skipped home depot orders",
			slog.Int("skipped", len(skipped)),
			slog.Int("fetched", len(orders)),
			slog.Any("order_refs", skipped))
		if purchases == 0 {
			return providers.FetchResult{}, fmt.Errorf("failed to fetch any home depot order details (%d skipped)", len(skipped))
		}
	}

	p.logger.Info("fetched orders", slog.Int("total", len(orders)))
	return providers.FetchResult{Orders: orders}, nil
}

// getOrderWithRetry fetches one order's details, retrying rate-limited
// requests with exponential backoff from the provider rate limit. The
// returned error is always sanitized.
func (p *Provider) getOrderWithRetry(ctx context.Context, summary hdgo.OrderSummary) (hdgo.OrderDetail, error) {
	backoff := p.rateLimit
	if backoff <= 0 {
		backoff = defaultRateLimit
	}
	for attempt := 1; ; attempt++ {
		detail, err := p.client.GetOrder(ctx, summary)
		if err == nil {
			return detail, nil
		}
		if !errors.Is(err, hdgo.ErrRateLimited) || attempt >= maxDetailAttempts {
			return hdgo.OrderDetail{}, SanitizeError(err)
		}
		backoff *= 2
		p.logger.Debug("home depot rate-limited order details, backing off",
			slog.String("order_ref", summaryRef(summary)),
			slog.Int("attempt", attempt),
			slog.Duration("backoff", backoff))
		if err := p.sleep(ctx, backoff); err != nil {
			return hdgo.OrderDetail{}, SanitizeError(err)
		}
	}
}

// GetOrderDetails supports -order-id. Home Depot's /orderdetails needs the
// order-history summary (origin plus store/register/transaction for in-store
// receipts), so this lists the last ~24 months of history, matches orderID
// against each summary's dedup ID, and fetches details for the match only.
func (p *Provider) GetOrderDetails(ctx context.Context, orderID string) (providers.Order, error) {
	if p.client == nil {
		return nil, fmt.Errorf("home depot client not initialized")
	}
	end := p.now()
	summaries, err := p.client.ListOrders(ctx, end.AddDate(0, 0, -orderLookupDays), end)
	if err != nil {
		return nil, fmt.Errorf("failed to list home depot orders: %w", SanitizeError(err))
	}
	foundUncharged := false
	var refundErr error
	attempted := 0
	for _, summary := range summaries {
		if isCancelled(summary) || !summaryMatches(summary, orderID) {
			continue
		}
		if attempted > 0 {
			if err := p.sleep(ctx, p.rateLimit); err != nil {
				return nil, fmt.Errorf("cancelled during order lookup: %w", SanitizeError(err))
			}
		}
		attempted++
		detail, err := p.getOrderWithRetry(ctx, summary)
		if err != nil {
			err = fmt.Errorf("failed to fetch home depot order details: %w", err)
			var hdErr *Error
			if isReturn(summary) && errors.As(err, &hdErr) && !hdErr.systemic() {
				refundErr = err
				continue // the same return may be listed again
			}
			return nil, err
		}
		if isReturn(summary) {
			refund, err := newRefundOrder(summary, detail)
			if err != nil {
				refundErr = fmt.Errorf("home depot refund %s must be categorized by hand: %w", orderID, err)
				continue
			}
			return refund, nil
		}
		order := &Order{summary: summary, detail: detail}
		if isUncharged(order) {
			foundUncharged = true
			continue // a charged summary with the same number may follow
		}
		if len(order.GetItems()) == 0 {
			return nil, fmt.Errorf("home depot returned no items for order %s; try again later", orderID)
		}
		if isPartiallyReturned(summary, detail) {
			return nil, fmt.Errorf("home depot order %s was partially returned; its items no longer add up to the original charge, so it must be split by hand", orderID)
		}
		if hasReturnedLines(detail) {
			return nil, fmt.Errorf("home depot order %s must be split by hand: %w", orderID, errExchangedReceipt)
		}
		return order, nil
	}
	if refundErr != nil {
		return nil, refundErr
	}
	if foundUncharged {
		return nil, fmt.Errorf("home depot order %s was cancelled or nothing was charged for it", orderID)
	}
	return nil, fmt.Errorf("home depot order %s not found in the last %d days of purchase history", orderID, orderLookupDays)
}

// summaryMatches reports whether id is the summary's dedup ID. Returns match
// only their refund ID, so an order number resolves to the purchase. Secondary
// order numbers do not match: the orchestrator filters on GetID, so they would
// be dropped without an error.
func summaryMatches(s hdgo.OrderSummary, id string) bool {
	if isReturn(s) {
		return id != "" && refundID(s) == id
	}
	return id != "" && summaryID(s) == id
}

// SupportsDeliveryTips — Home Depot orders don't include driver tips.
func (p *Provider) SupportsDeliveryTips() bool { return false }

// SupportsRefunds — returns are synced as separate orders with a negative
// total (see RefundOrder).
func (p *Provider) SupportsRefunds() bool { return true }

// SupportsBulkFetch — ListOrders returns everything in the range.
func (p *Provider) SupportsBulkFetch() bool { return true }

// GetRateLimit is the pause FetchOrders inserts between successive order
// detail requests (providers.homedepot.rate_limit, default 1s).
func (p *Provider) GetRateLimit() time.Duration { return p.rateLimit }

// HealthCheck confirms cookies are valid by issuing a small /orderhistory
// request via homedepot-go.
func (p *Provider) HealthCheck(ctx context.Context) error {
	if p.client == nil {
		return fmt.Errorf("home depot client not initialized")
	}
	if err := p.client.HealthCheck(ctx); err != nil {
		return fmt.Errorf("home depot health check failed: %w", SanitizeError(err))
	}
	return nil
}

// summaryRef returns a short human-readable identifier for the summary,
// used only in log lines. Handles both online (orderNumber) and in-store
// (store + transactionId) cases.
func summaryRef(s hdgo.OrderSummary) string {
	if len(s.OrderNumbers) > 0 && s.OrderNumbers[0] != "" {
		return s.OrderNumbers[0]
	}
	if s.TransactionID != "" {
		return fmt.Sprintf("store-%s/txn-%s", s.StoreNumber, s.TransactionID)
	}
	return "unknown"
}

// isCancelled reports whether an order-history summary is a fully cancelled
// order. Only whole-order statuses count: "Partially Cancelled" or
// "Cancel Requested" orders may still have been charged.
func isCancelled(s hdgo.OrderSummary) bool { return isCancelledStatus(s.OrderStatus) }

func isCancelledStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "canceled", "cancelled", "order canceled", "order cancelled":
		return true
	default:
		return false
	}
}

// isUncharged reports whether an order has no card charge to match: it was
// cancelled according to its details, or its total is zero. Pro order history
// leaves orderStatus empty and reports cancelled orders with a zero total, so
// the summary-level isCancelled check cannot catch them.
func isUncharged(o *Order) bool {
	if isCancelledStatus(o.detail.StatusDescription) {
		return true
	}
	return math.Round(o.GetTotal()*100) <= 0
}

// isPartiallyReturned reports whether the order's details no longer match the
// original charge: some items were returned, so the detail total (and its
// line items) shrank but is not zero. Splitting the reduced items against the
// original charge would put the difference in the wrong category.
func isPartiallyReturned(summary hdgo.OrderSummary, detail hdgo.OrderDetail) bool {
	charged := (&Order{summary: summary, detail: detail}).GetTotal()
	if detail.GrandTotalAmount <= 0 || charged <= 0 {
		return false
	}
	// Compare whole cents: a one-cent difference is rounding, which the
	// splitter absorbs, and raw float subtraction lands on either side of it.
	diff := math.Round(charged*100) - math.Round(detail.GrandTotalAmount*100)
	return math.Abs(diff) > 1
}

// hasReturnedLines reports whether a purchase receipt also contains returned
// items, which have a negative price. The splitter expects positive prices.
func hasReturnedLines(detail hdgo.OrderDetail) bool {
	for _, line := range detail.AllLineItems() {
		if cents(line.TotalPrice) < 0 {
			return true
		}
	}
	return false
}
