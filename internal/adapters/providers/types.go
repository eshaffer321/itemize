package providers

import (
	"context"
	"strings"
	"time"
)

// OrderReferenceProvider is an optional interface implemented by provider
// orders that can format a clickable order URL or human-readable order/receipt
// reference for inclusion in Monarch transaction notes.
type OrderReferenceProvider interface {
	GetOrderReference() string
}

// OrderReference returns the trimmed order URL or receipt reference exposed by
// order, or "" when order is nil or does not implement OrderReferenceProvider.
func OrderReference(order Order) string {
	if order == nil {
		return ""
	}
	if rp, ok := order.(OrderReferenceProvider); ok {
		return strings.TrimSpace(rp.GetOrderReference())
	}
	return ""
}

// Order represents a generic order from any provider
type Order interface {
	GetID() string
	GetDate() time.Time
	GetTotal() float64    // Total amount charged
	GetSubtotal() float64 // Subtotal before tax/fees
	GetTax() float64      // Tax amount
	GetTip() float64      // Delivery tip if applicable
	GetFees() float64     // Other fees (service, delivery, etc)
	GetItems() []OrderItem
	GetProviderName() string // "Walmart", "Costco", etc.
	GetRawData() interface{} // Provider-specific data if needed
}

// OrderItem represents a single item in an order
type OrderItem interface {
	GetName() string
	GetPrice() float64 // Line total for this item
	GetQuantity() float64
	GetUnitPrice() float64
	GetDescription() string
	GetSKU() string
	GetCategory() string // Provider's category if available
}

// FetchOptions configures how orders are fetched
type FetchOptions struct {
	StartDate      time.Time
	EndDate        time.Time
	MaxOrders      int
	IncludeDetails bool // Whether to fetch full order details
}

// FetchResult is what a provider returns from FetchOrders.
//
// A non-nil error from FetchOrders still means "no usable orders". PartialErrors
// is non-empty only when at least one source failed and at least one succeeded:
// the run processes Orders but must still surface the failure and exit non-zero.
// Each partial error wraps its cause with %w so error classification (for
// example errors.Is against an auth sentinel) keeps working.
type FetchResult struct {
	Orders        []Order
	PartialErrors []error
}

// OrderProvider is the interface that all providers must implement
type OrderProvider interface {
	// Provider identification
	Name() string        // "walmart", "costco", etc.
	DisplayName() string // "Walmart", "Costco", etc.

	// Order operations
	FetchOrders(ctx context.Context, opts FetchOptions) (FetchResult, error)
	GetOrderDetails(ctx context.Context, orderID string) (Order, error)

	// Provider capabilities
	SupportsDeliveryTips() bool
	SupportsRefunds() bool
	SupportsBulkFetch() bool

	// Rate limiting
	GetRateLimit() time.Duration

	// Health check
	HealthCheck(ctx context.Context) error
}
