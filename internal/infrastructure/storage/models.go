package storage

import (
	"encoding/json"
	"math"
	"strings"
	"time"
)

const defaultReviewThreshold = 0.75

// NormalizeReviewThreshold returns threshold when finite and in (0, 1],
// otherwise falling back to defaultReviewThreshold (0.75).
func NormalizeReviewThreshold(threshold float64) float64 {
	if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold <= 0 || threshold > 1 {
		return defaultReviewThreshold
	}
	return threshold
}

// OrderItemNeedsReview reports whether one stored OrderItem requires human
// review under threshold, mirroring categorizer.IsLowConfidence and
// recordCategorizations provenance rules.
func OrderItemNeedsReview(item OrderItem, recordCategoryID string, threshold float64) bool {
	threshold = NormalizeReviewThreshold(threshold)
	source := strings.ToLower(strings.TrimSpace(item.Source))
	cacheSource := strings.ToLower(strings.TrimSpace(item.CacheSource))

	switch source {
	case "none":
		return true
	case "llm":
		// evaluate below
	case "cache":
		if cacheSource != "llm" {
			return false
		}
	default:
		return false
	}

	if item.NeedsReview || item.Unmapped {
		return true
	}
	if strings.TrimSpace(item.CategoryID) == "" &&
		strings.TrimSpace(recordCategoryID) == "" &&
		strings.TrimSpace(item.Category) == "" {
		return true
	}
	return item.Confidence < threshold
}

// RecordNeedsReview reports whether record contains at least one item
// requiring human review under threshold.
func RecordNeedsReview(record *ProcessingRecord, threshold float64) bool {
	if record == nil || len(record.Items) == 0 {
		return false
	}
	threshold = NormalizeReviewThreshold(threshold)
	for _, item := range record.Items {
		if OrderItemNeedsReview(item, record.CategoryID, threshold) {
			return true
		}
	}
	return false
}

// CacheEntryNeedsReview reports whether a category cache entry requires human
// review under threshold.
func CacheEntryNeedsReview(entry CategoryCacheEntry, threshold float64) bool {
	threshold = NormalizeReviewThreshold(threshold)
	source := strings.ToLower(strings.TrimSpace(entry.Source))
	if source == CacheSourceUser || source == CacheSourceLearned {
		return false
	}
	if entry.Confidence == nil || math.IsNaN(*entry.Confidence) || math.IsInf(*entry.Confidence, 0) {
		return true
	}
	return *entry.Confidence < threshold
}

// ProcessingRecord includes detailed split information
type ProcessingRecord struct {
	ID                int64     `json:"id"`
	RunID             int64     `json:"run_id,omitempty"`
	OrderID           string    `json:"order_id"`
	Provider          string    `json:"provider"`
	TransactionID     string    `json:"transaction_id"`
	OrderDate         time.Time `json:"order_date"`
	ProcessedAt       time.Time `json:"processed_at"`
	OrderTotal        float64   `json:"order_total"`
	OrderSubtotal     float64   `json:"order_subtotal"`
	OrderTax          float64   `json:"order_tax"`
	OrderTip          float64   `json:"order_tip"`
	TransactionAmount float64   `json:"transaction_amount"`
	SplitCount        int       `json:"split_count"`
	Status            string    `json:"status"`
	ErrorMessage      string    `json:"error_message,omitempty"`
	ItemCount         int       `json:"item_count"`
	MatchConfidence   float64   `json:"match_confidence"`
	DryRun            bool      `json:"dry_run"`

	// Detailed data stored as JSON
	Items      []OrderItem   `json:"items"`
	Splits     []SplitDetail `json:"splits"`
	ItemsJSON  string        `json:"-"` // For DB storage
	SplitsJSON string        `json:"-"` // For DB storage

	// Multi-delivery tracking (JSON)
	MultiDeliveryData string `json:"multi_delivery_data,omitempty"` // For DB storage

	// Audit trail fields for debugging and reconstruction
	MonarchNotes  string `json:"monarch_notes,omitempty"`   // Notes/description sent to Monarch
	CategoryID    string `json:"category_id,omitempty"`     // Category ID for single-category orders
	CategoryName  string `json:"category_name,omitempty"`   // Human-readable category name
	OrderFeesJSON string `json:"order_fees_json,omitempty"` // Raw fees breakdown from provider
	RawOrderJSON  string `json:"raw_order_json,omitempty"`  // Complete raw order data from provider

	// MatchDiagnosticsJSON captures why matching did or did not happen.
	MatchDiagnosticsJSON string `json:"match_diagnostics_json,omitempty"`
}

// ProcessingAttempt is an append-only snapshot of each attempt to process an order.
type ProcessingAttempt struct {
	ProcessingRecord
	CreatedAt string `json:"created_at,omitempty"`
}

// OrderTransaction records every Monarch transaction observed or touched for an order.
type OrderTransaction struct {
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
	// SupersededAt is set once the order no longer owns the transaction: the
	// order was undone or matched again, or the transaction posted under a new ID.
	SupersededAt string `json:"superseded_at,omitempty"`
}

// OrderTransactionRoleRefund marks a refund credit that belongs to a purchase.
const OrderTransactionRoleRefund = "refund"

// TransactionClaim is one Monarch transaction that a synced order owns.
type TransactionClaim struct {
	OrderID       string
	Provider      string
	Status        string // "success" or "provisional"
	TransactionID string
	// Role is empty for the transaction named by the order's record, otherwise
	// the role of the order_transactions row.
	Role string
}

// OrderItem represents an item in the order
type OrderItem struct {
	Name        string  `json:"name"`
	Quantity    float64 `json:"quantity"`
	UnitPrice   float64 `json:"unit_price"`
	TotalPrice  float64 `json:"total_price"`
	SKU         string  `json:"sku,omitempty"`
	Category    string  `json:"category,omitempty"`
	CategoryID  string  `json:"category_id,omitempty"`
	Source      string  `json:"source,omitempty"`
	Confidence  float64 `json:"confidence,omitempty"`
	Unmapped    bool    `json:"unmapped,omitempty"`
	NeedsReview bool    `json:"needs_review,omitempty"`
	CacheSource string  `json:"cache_source,omitempty"`
}

// SplitDetail represents how the transaction was split
type SplitDetail struct {
	CategoryID   string      `json:"category_id"`
	CategoryName string      `json:"category_name"`
	Amount       float64     `json:"amount"`
	Items        []OrderItem `json:"items"`
	Notes        string      `json:"notes"`
}

// MultiDeliveryInfo tracks multi-delivery consolidation metadata
type MultiDeliveryInfo struct {
	IsMultiDelivery           bool      `json:"is_multi_delivery"`
	ChargeCount               int       `json:"charge_count"`
	OriginalTransactionIDs    []string  `json:"original_transaction_ids"`
	ChargeAmounts             []float64 `json:"charge_amounts"`
	ConsolidatedTransactionID string    `json:"consolidated_transaction_id"`

	// UnfinishedMerge marks a failed order whose charges were merged into
	// ConsolidatedTransactionID, giving it MergedTotal, without the order being
	// split. The next sync deletes those of UndeletedTransactionIDs that Monarch
	// still has, by ID, and splits the merged transaction.
	UnfinishedMerge         bool               `json:"unfinished_merge,omitempty"`
	UndeletedTransactionIDs []string           `json:"undeleted_transaction_ids,omitempty"`
	UndeletedAmounts        map[string]float64 `json:"undeleted_amounts,omitempty"` // each undeleted charge's signed amount when merged
	MergedTotal             float64            `json:"merged_total,omitempty"`
}

// SetMultiDeliveryInfo serializes multi-delivery metadata to JSON for storage
func (r *ProcessingRecord) SetMultiDeliveryInfo(info *MultiDeliveryInfo) error {
	if info == nil {
		r.MultiDeliveryData = ""
		return nil
	}

	data, err := json.Marshal(info)
	if err != nil {
		return err
	}
	r.MultiDeliveryData = string(data)
	return nil
}

// GetMultiDeliveryInfo deserializes multi-delivery metadata from JSON
func (r *ProcessingRecord) GetMultiDeliveryInfo() (*MultiDeliveryInfo, error) {
	if r.MultiDeliveryData == "" {
		return nil, nil
	}

	var info MultiDeliveryInfo
	err := json.Unmarshal([]byte(r.MultiDeliveryData), &info)
	if err != nil {
		return nil, err
	}
	return &info, nil
}

// KeepsUnfinishedMerge reports whether the record keeps an unfinished merge of
// the order's charges (MultiDeliveryInfo.UnfinishedMerge).
func (r *ProcessingRecord) KeepsUnfinishedMerge() bool {
	info, err := r.GetMultiDeliveryInfo()
	return err == nil && info != nil && info.UnfinishedMerge
}

// replacesSuccess reports whether record may replace a real success record.
// A record that doesn't finish the order never does, except a failure that
// keeps an unfinished merge (a -force run): the next sync finishes the merge
// from it.
func replacesSuccess(record *ProcessingRecord) bool {
	return finishesOrder(record) || failedWithMerge(record)
}

// failedWithMerge reports whether record is a real failure that keeps an
// unfinished merge: the only record besides a success that may replace one.
func failedWithMerge(record *ProcessingRecord) bool {
	return !record.DryRun && record.Status == "failed" && record.KeepsUnfinishedMerge()
}

// finishesOrder reports whether record is a real success, which settles the
// order and anything a failed sync of it left to do.
func finishesOrder(record *ProcessingRecord) bool {
	return !record.DryRun && (record.Status == "success" || record.Status == "provisional")
}

// keptMultiDeliveryData returns the multi-delivery data to store with record
// over a stored record whose data is storedData. A stored unfinished merge is
// replaced only by a real success, which finished it, or by a record with an
// unfinished merge of its own. SaveRecord applies this inside its write, so a
// run that loaded the order before another run recorded the merge, and saves
// without it, doesn't erase it.
func keptMultiDeliveryData(record *ProcessingRecord, storedData string) string {
	stored := &ProcessingRecord{MultiDeliveryData: storedData}
	if !stored.KeepsUnfinishedMerge() || finishesOrder(record) || record.KeepsUnfinishedMerge() {
		return record.MultiDeliveryData
	}
	return storedData
}

// Stats contains enhanced statistics
type Stats struct {
	WindowDays         int                      `json:"window_days"`
	TotalProcessed     int                      `json:"total_processed"`
	SuccessCount       int                      `json:"success_count"`
	ProvisionalCount   int                      `json:"provisional_count"`
	FailedCount        int                      `json:"failed_count"`
	PendingCount       int                      `json:"pending_count"`
	RevertedCount      int                      `json:"reverted_count"`
	SkippedCount       int                      `json:"skipped_count"`
	OtherCount         int                      `json:"other_count"`
	DryRunCount        int                      `json:"dry_run_count"`
	TotalAmount        float64                  `json:"total_amount"`
	AverageOrderAmount float64                  `json:"average_order_amount"`
	TotalSplits        int                      `json:"total_splits"`
	ProviderStats      map[string]ProviderStats `json:"provider_stats"`
}

// ProviderStats contains per-provider statistics
type ProviderStats struct {
	Count            int     `json:"count"`
	SuccessCount     int     `json:"success_count"`
	ProvisionalCount int     `json:"provisional_count"`
	TotalAmount      float64 `json:"total_amount"`
}

// APICall represents a logged API call
type APICall struct {
	RunID         int64
	OrderID       string
	TransactionID string
	Phase         string
	Method        string
	RequestJSON   string
	ResponseJSON  string
	Error         string
	DurationMs    int64
	DryRun        bool
}

// ProviderFetchLog captures a provider/Monarch fetch request and summarized response.
type ProviderFetchLog struct {
	ID               int64  `json:"id"`
	RunID            int64  `json:"run_id,omitempty"`
	Provider         string `json:"provider"`
	FetchType        string `json:"fetch_type"`
	RequestJSON      string `json:"request_json,omitempty"`
	ResponseJSON     string `json:"response_json,omitempty"`
	Error            string `json:"error,omitempty"`
	DurationMs       int64  `json:"duration_ms"`
	OrderCount       int    `json:"order_count"`
	TransactionCount int    `json:"transaction_count"`
	CreatedAt        string `json:"created_at,omitempty"`
}

// LedgerState represents the current state of an order's ledger
type LedgerState string

const (
	LedgerStatePending       LedgerState = "payment_pending"
	LedgerStateCharged       LedgerState = "charged"
	LedgerStatePartialRefund LedgerState = "partial_refund"
)

// OrderLedger represents a snapshot of an order's ledger at a point in time
type OrderLedger struct {
	ID                 int64       `json:"id"`
	OrderID            string      `json:"order_id"`
	SyncRunID          int64       `json:"sync_run_id,omitempty"`
	Provider           string      `json:"provider"`
	FetchedAt          time.Time   `json:"fetched_at"`
	LedgerState        LedgerState `json:"ledger_state"`
	LedgerVersion      int         `json:"ledger_version"`
	LedgerJSON         string      `json:"ledger_json"`          // Raw provider JSON
	TotalCharged       float64     `json:"total_charged"`        // Sum of all charges
	ChargeCount        int         `json:"charge_count"`         // Number of charges
	PaymentMethodTypes string      `json:"payment_method_types"` // Comma-separated: "CREDITCARD,GIFTCARD"
	HasRefunds         bool        `json:"has_refunds"`
	IsValid            bool        `json:"is_valid"`
	ValidationNotes    string      `json:"validation_notes,omitempty"`

	// Populated from ledger_charges table
	Charges []LedgerCharge `json:"charges,omitempty"`
}

// LedgerCharge represents a single charge within a ledger
type LedgerCharge struct {
	ID             int64     `json:"id"`
	OrderLedgerID  int64     `json:"order_ledger_id"`
	OrderID        string    `json:"order_id"`
	SyncRunID      int64     `json:"sync_run_id,omitempty"`
	ChargeSequence int       `json:"charge_sequence"` // Order within ledger
	ChargeAmount   float64   `json:"charge_amount"`
	ChargeType     string    `json:"charge_type"`         // "payment", "refund"
	PaymentMethod  string    `json:"payment_method"`      // "CREDITCARD", "GIFTCARD"
	CardType       string    `json:"card_type,omitempty"` // "VISA", "AMEX"
	CardLastFour   string    `json:"card_last_four,omitempty"`
	ChargedAt      time.Time `json:"charged_at,omitzero"` // When the charge occurred
}

// LedgerFilters defines filters for querying ledgers
type LedgerFilters struct {
	OrderID  string      // Filter by order ID
	Provider string      // Filter by provider
	State    LedgerState // Filter by ledger state
	Limit    int         // Max results (0 = default 50)
	Offset   int         // Pagination offset
}

// LedgerListResult contains paginated ledger results
type LedgerListResult struct {
	Ledgers    []*OrderLedger `json:"ledgers"`
	TotalCount int            `json:"total_count"`
	Limit      int            `json:"limit"`
	Offset     int            `json:"offset"`
}

// CategoryCacheEntry represents a persistent item-to-category mapping.
type CategoryCacheEntry struct {
	CacheKey     string    `json:"cache_key"`
	ItemName     string    `json:"item_name"`
	CategoryID   string    `json:"category_id"`
	CategoryName string    `json:"category_name"`
	Source       string    `json:"source"`
	Confidence   *float64  `json:"confidence,omitempty"`
	Model        string    `json:"model,omitempty"`
	HitCount     int       `json:"hit_count"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	LastUsedAt   time.Time `json:"last_used_at"`
}

// Transaction snapshot role constants.
const (
	SnapshotRoleMatched             = "matched"
	SnapshotRoleRefund              = "refund"
	SnapshotRoleConsolidatedPrimary = "consolidated_primary"
	SnapshotRoleConsolidatedDeleted = "consolidated_deleted"
	SnapshotRolePostedReplacement   = "posted_replacement"
)

// TransactionSnapshot stores a Monarch transaction's state before itemize mutates it.
type TransactionSnapshot struct {
	ID                   int64      `json:"id"`
	RunID                int64      `json:"run_id,omitempty"`
	OrderID              string     `json:"order_id"`
	TransactionID        string     `json:"transaction_id"`
	Role                 string     `json:"role"`
	WasSplit             bool       `json:"was_split"`
	WasConsolidated      bool       `json:"was_consolidated"`
	OriginalAmount       float64    `json:"original_amount"`
	OriginalDate         string     `json:"original_date,omitempty"`
	OriginalAccountID    string     `json:"original_account_id,omitempty"`
	OriginalMerchantName string     `json:"original_merchant_name,omitempty"`
	OriginalCategoryID   string     `json:"original_category_id,omitempty"`
	OriginalCategoryName string     `json:"original_category_name,omitempty"`
	OriginalNotes        string     `json:"original_notes,omitempty"`
	OriginalNeedsReview  bool       `json:"original_needs_review"`
	OriginalTagIDs       []string   `json:"original_tag_ids"`
	OriginalOwnerUserID  string     `json:"original_owner_user_id,omitempty"`
	OwnerModified        bool       `json:"owner_modified"`
	CapturedAt           time.Time  `json:"captured_at,omitzero"`
	RevertedAt           *time.Time `json:"reverted_at,omitempty"`
}

// UnmatchedState represents the lifecycle state of an unmatched order.
type UnmatchedState string

const (
	UnmatchedStateOpen      UnmatchedState = "open"
	UnmatchedStateResolved  UnmatchedState = "resolved"
	UnmatchedStateDismissed UnmatchedState = "dismissed"
)

// UnmatchedOrder tracks a retailer order that has not yet matched a Monarch transaction.
type UnmatchedOrder struct {
	OrderID               string         `json:"order_id"`
	Provider              string         `json:"provider"`
	Account               string         `json:"account,omitempty"`
	OrderDate             time.Time      `json:"order_date"`
	OrderTotal            float64        `json:"order_total"`
	ExpectedAmount        float64        `json:"expected_amount,omitempty"`
	ItemCount             int            `json:"item_count"`
	ItemsSummary          string         `json:"items_summary,omitempty"`
	Reason                string         `json:"reason"`
	MatchDiagnosticsJSON  string         `json:"match_diagnostics_json,omitempty"`
	State                 UnmatchedState `json:"state"`
	AttemptCount          int            `json:"attempt_count"`
	FirstSeenAt           time.Time      `json:"first_seen_at"`
	LastSeenAt            time.Time      `json:"last_seen_at"`
	ResolvedAt            *time.Time     `json:"resolved_at,omitempty"`
	ResolvedTransactionID string         `json:"resolved_transaction_id,omitempty"`
	DismissedReason       string         `json:"dismissed_reason,omitempty"`

	// ResetDismissed re-opens a dismissed entry when true (used by sync -force).
	ResetDismissed bool `json:"-"`
}

// UnmatchedFilter defines query and bulk-dismiss filters for unmatched orders.
type UnmatchedFilter struct {
	State      UnmatchedState // "open", "dismissed", "resolved", or "" / "all" for all
	Provider   string         // Canonical lowercase provider filter (empty = all)
	Account    string         // Optional account filter; MatchAccount distinguishes "" from unset
	HasAccount bool           // When true, filter by exact Account (including "")
	OlderThan  time.Time      // When non-zero, only include orders with order_date < OlderThan
	Limit      int            // Max results (0 = unlimited)
}
