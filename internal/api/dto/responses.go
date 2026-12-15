package dto

import (
	"encoding/json"
	"time"
)

// HealthResponse is returned by the health check endpoint.
type HealthResponse struct {
	Status    string `json:"status"`
	Timestamp string `json:"timestamp"`
}

// OrderResponse represents an order in API responses.
type OrderResponse struct {
	OrderID           string                 `json:"order_id"`
	Provider          string                 `json:"provider"`
	TransactionID     string                 `json:"transaction_id,omitempty"`
	OrderDate         string                 `json:"order_date"`
	ProcessedAt       string                 `json:"processed_at"`
	OrderTotal        float64                `json:"order_total"`
	OrderSubtotal     float64                `json:"order_subtotal"`
	OrderTax          float64                `json:"order_tax"`
	OrderTip          float64                `json:"order_tip,omitempty"`
	TransactionAmount float64                `json:"transaction_amount"`
	Status            string                 `json:"status"`
	ErrorMessage      string                 `json:"error_message,omitempty"`
	ItemCount         int                    `json:"item_count"`
	SplitCount        int                    `json:"split_count"`
	MatchConfidence   float64                `json:"match_confidence"`
	DryRun            bool                   `json:"dry_run"`
	CategoryID        string                 `json:"category_id,omitempty"`
	CategoryName      string                 `json:"category_name,omitempty"`
	MonarchNotes      string                 `json:"monarch_notes,omitempty"`
	MultiDeliveryData *MultiDeliveryResponse `json:"multi_delivery_data,omitempty"`
	OrderFees         json.RawMessage        `json:"order_fees,omitempty"`
	MatchDiagnostics  json.RawMessage        `json:"match_diagnostics,omitempty"`
	Items             []ItemResponse         `json:"items,omitempty"`
	Splits            []SplitResponse        `json:"splits,omitempty"`
}

// MultiDeliveryResponse represents multi-delivery consolidation metadata on an order.
type MultiDeliveryResponse struct {
	IsMultiDelivery           bool               `json:"is_multi_delivery"`
	ChargeCount               int                `json:"charge_count"`
	OriginalTransactionIDs    []string           `json:"original_transaction_ids,omitempty"`
	ChargeAmounts             []float64          `json:"charge_amounts,omitempty"`
	ConsolidatedTransactionID string             `json:"consolidated_transaction_id,omitempty"`
	UnfinishedMerge           bool               `json:"unfinished_merge,omitempty"`
	UndeletedTransactionIDs   []string           `json:"undeleted_transaction_ids,omitempty"`
	UndeletedAmounts          map[string]float64 `json:"undeleted_amounts,omitempty"`
	MergedTotal               float64            `json:"merged_total,omitempty"`
}

// OrderTransactionResponse represents a Monarch transaction association for an order.
type OrderTransactionResponse struct {
	ID            int64   `json:"id"`
	RunID         int64   `json:"run_id,omitempty"`
	OrderID       string  `json:"order_id"`
	TransactionID string  `json:"transaction_id"`
	Role          string  `json:"role"`
	Amount        float64 `json:"amount"`
	CategoryID    string  `json:"category_id,omitempty"`
	CategoryName  string  `json:"category_name,omitempty"`
	Notes         string  `json:"notes,omitempty"`
	ObservedAt    string  `json:"observed_at,omitempty"`
	SupersededAt  string  `json:"superseded_at,omitempty"`
}

// OrderAttemptResponse represents one append-only processing attempt for an order.
type OrderAttemptResponse struct {
	ID        int64  `json:"id"`
	RunID     int64  `json:"run_id,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	OrderResponse
}

// OrderDetailResponse is returned by GET /api/orders/{id}, embedding top-level
// OrderResponse fields plus transaction associations and processing attempts.
type OrderDetailResponse struct {
	OrderResponse
	Transactions []OrderTransactionResponse `json:"transactions"`
	Attempts     []OrderAttemptResponse     `json:"attempts"`
}

// ItemResponse represents an item within an order.
type ItemResponse struct {
	Name        string  `json:"name"`
	Quantity    float64 `json:"quantity"`
	UnitPrice   float64 `json:"unit_price"`
	TotalPrice  float64 `json:"total_price"`
	Category    string  `json:"category,omitempty"`
	CategoryID  string  `json:"category_id,omitempty"`
	Source      string  `json:"source,omitempty"`
	Confidence  float64 `json:"confidence,omitempty"`
	Unmapped    bool    `json:"unmapped,omitempty"`
	NeedsReview bool    `json:"needs_review,omitempty"`
	CacheSource string  `json:"cache_source,omitempty"`
}

// SplitResponse represents a transaction split.
type SplitResponse struct {
	CategoryID   string         `json:"category_id"`
	CategoryName string         `json:"category_name"`
	Amount       float64        `json:"amount"`
	Items        []ItemResponse `json:"items,omitempty"`
	Notes        string         `json:"notes,omitempty"`
}

// OrderListResponse is returned when listing orders.
type OrderListResponse struct {
	Orders     []OrderResponse `json:"orders"`
	TotalCount int             `json:"total_count"`
	Limit      int             `json:"limit"`
	Offset     int             `json:"offset"`
}

// ItemSearchResultResponse represents an item found in search.
type ItemSearchResultResponse struct {
	OrderID   string  `json:"order_id"`
	Provider  string  `json:"provider"`
	OrderDate string  `json:"order_date"`
	ItemName  string  `json:"item_name"`
	ItemPrice float64 `json:"item_price"`
	Category  string  `json:"category,omitempty"`
}

// ItemSearchResponse is returned when searching items.
type ItemSearchResponse struct {
	Items []ItemSearchResultResponse `json:"items"`
	Query string                     `json:"query"`
	Count int                        `json:"count"`
}

// SyncRunResponse represents a sync run in API responses.
type SyncRunResponse struct {
	ID              int64  `json:"id"`
	Provider        string `json:"provider"`
	StartedAt       string `json:"started_at"`
	CompletedAt     string `json:"completed_at,omitempty"`
	LookbackDays    int    `json:"lookback_days"`
	DryRun          bool   `json:"dry_run"`
	OrdersFound     int    `json:"orders_found"`
	OrdersProcessed int    `json:"orders_processed"`
	OrdersSkipped   int    `json:"orders_skipped"`
	OrdersErrored   int    `json:"orders_errored"`
	Status          string `json:"status"`
}

// SyncRunListResponse is returned when listing sync runs.
type SyncRunListResponse struct {
	Runs       []SyncRunResponse `json:"runs"`
	Count      int               `json:"count"`
	TotalCount int               `json:"total_count"`
	Limit      int               `json:"limit"`
	Offset     int               `json:"offset"`
}

// StatsResponse represents aggregate statistics.
type StatsResponse struct {
	WindowDays         int                     `json:"window_days"`
	TotalProcessed     int                     `json:"total_processed"`
	SuccessCount       int                     `json:"success_count"`
	ProvisionalCount   int                     `json:"provisional_count"`
	FailedCount        int                     `json:"failed_count"`
	PendingCount       int                     `json:"pending_count"`
	RevertedCount      int                     `json:"reverted_count"`
	SkippedCount       int                     `json:"skipped_count"`
	OtherCount         int                     `json:"other_count"`
	DryRunCount        int                     `json:"dry_run_count"`
	TotalAmount        float64                 `json:"total_amount"`
	AverageOrderAmount float64                 `json:"average_order_amount"`
	TotalSplits        int                     `json:"total_splits"`
	ProviderStats      []ProviderStatsResponse `json:"provider_stats"`
}

// ProviderStatsResponse represents per-provider statistics.
type ProviderStatsResponse struct {
	Provider         string  `json:"provider"`
	Count            int     `json:"count"`
	SuccessCount     int     `json:"success_count"`
	ProvisionalCount int     `json:"provisional_count"`
	TotalAmount      float64 `json:"total_amount"`
}

// NewHealthResponse creates a health response with current timestamp.
func NewHealthResponse() HealthResponse {
	return HealthResponse{
		Status:    "ok",
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
}

// LedgerResponse represents a ledger snapshot in API responses.
type LedgerResponse struct {
	ID                 int64            `json:"id"`
	OrderID            string           `json:"order_id"`
	SyncRunID          int64            `json:"sync_run_id,omitempty"`
	Provider           string           `json:"provider"`
	FetchedAt          string           `json:"fetched_at"`
	LedgerState        string           `json:"ledger_state"`
	LedgerVersion      int              `json:"ledger_version"`
	TotalCharged       float64          `json:"total_charged"`
	ChargeCount        int              `json:"charge_count"`
	PaymentMethodTypes string           `json:"payment_method_types"`
	HasRefunds         bool             `json:"has_refunds"`
	IsValid            bool             `json:"is_valid"`
	ValidationNotes    string           `json:"validation_notes,omitempty"`
	Charges            []ChargeResponse `json:"charges,omitempty"`
}

// ChargeResponse represents a single charge within a ledger.
type ChargeResponse struct {
	ID                   int64   `json:"id"`
	ChargeSequence       int     `json:"charge_sequence"`
	ChargeAmount         float64 `json:"charge_amount"`
	ChargeType           string  `json:"charge_type"`
	ChargedAt            string  `json:"charged_at,omitempty"` // ISO8601 timestamp of when charge occurred
	PaymentMethod        string  `json:"payment_method"`
	CardType             string  `json:"card_type,omitempty"`
	CardLastFour         string  `json:"card_last_four,omitempty"`
	MonarchTransactionID string  `json:"monarch_transaction_id,omitempty"`
	IsMatched            bool    `json:"is_matched"`
	MatchConfidence      float64 `json:"match_confidence,omitempty"`
	SplitCount           int     `json:"split_count,omitempty"`
}

// LedgerListResponse is returned when listing ledgers.
type LedgerListResponse struct {
	Ledgers    []LedgerResponse `json:"ledgers"`
	TotalCount int              `json:"total_count"`
	Limit      int              `json:"limit"`
	Offset     int              `json:"offset"`
}
