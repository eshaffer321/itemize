package storage

import "time"

// Repository defines the complete storage interface.
// This interface allows swapping implementations (SQLite, PostgreSQL, etc.)
// and makes testing with mocks straightforward.
type Repository interface {
	OrderRepository
	SyncRunRepository
	APICallRepository
	LedgerRepository
	CategoryCacheRepository
	SnapshotRepository
	UnmatchedOrderRepository
	Close() error
}

// OrderRepository handles processing record operations
type OrderRepository interface {
	// SaveRecord saves or updates a processing record
	SaveRecord(record *ProcessingRecord) error

	// SaveRecordWithTransactions atomically saves or updates a processing record
	// (and appends its processing_attempts row) and replaces the order's current
	// order_transactions associations in a single transaction. Earlier refund
	// credits are kept when txns has none.
	SaveRecordWithTransactions(record *ProcessingRecord, txns []OrderTransaction) error

	// GetAttemptsByOrderID retrieves append-only attempts for an order.
	GetAttemptsByOrderID(orderID string) ([]ProcessingAttempt, error)

	// ReplaceOrderTransactions records what an order owns after it was matched
	// (again) and marks its earlier associations as superseded. Earlier refund
	// credits are kept when txns has none.
	ReplaceOrderTransactions(orderID string, txns []OrderTransaction) error

	// RetargetOrderTransaction records txn in place of oldTxnID, which Monarch
	// replaced, and leaves the order's other associations as they are.
	RetargetOrderTransaction(oldTxnID string, txn *OrderTransaction) error

	// GetOrderTransactions retrieves Monarch transaction associations for an
	// order, including superseded ones.
	GetOrderTransactions(orderID string) ([]OrderTransaction, error)

	// ListRecentRecords returns successful, non-dry-run records processed since
	// the given time (newest first), optionally filtered by provider.
	ListRecentRecords(since time.Time, provider string) ([]ProcessingRecord, error)

	// GetRecord retrieves a record by order ID
	GetRecord(orderID string) (*ProcessingRecord, error)

	// IsProcessed checks if an order has been successfully processed (non-dry-run)
	IsProcessed(orderID string) (bool, error)

	// TransactionClaims returns every Monarch transaction that a synced order
	// (success or provisional, non-dry-run) currently owns, ordered by order ID.
	TransactionClaims() ([]TransactionClaim, error)

	// UnfinishedMergeOrderIDs returns the orders whose record keeps an
	// unfinished merge of their charges (MultiDeliveryInfo.UnfinishedMerge),
	// ordered by order ID.
	UnfinishedMergeOrderIDs() ([]string, error)

	// ClearUnfinishedMerge forgets the unfinished merge into mergedID that the
	// order's record keeps, keeping the record itself. A merge into another
	// transaction is left alone.
	ClearUnfinishedMerge(orderID, mergedID string) error

	// GetStats returns aggregate statistics. daysBack <= 0 returns all-time
	// statistics; daysBack > 0 restricts to records processed within the last N days.
	GetStats(daysBack int) (*Stats, error)

	// ListOrders returns orders matching the given filters with pagination
	ListOrders(filters OrderFilters) (*OrderListResult, error)

	// SearchItems searches for items across all orders
	SearchItems(query string, limit int) ([]ItemSearchResult, error)
}

// OrderFilters defines filters for listing orders
type OrderFilters struct {
	Provider        string  // Filter by provider (empty = all)
	Status          string  // Filter by status (empty = all)
	Search          string  // Search order IDs (partial match)
	RunID           int64   // Filter by sync run ID (> 0 queries processing_attempts)
	NeedsReview     *bool   // Optional filter for orders containing low-confidence/needs-review items
	ReviewThreshold float64 // Confidence threshold for NeedsReview (<= 0 defaults to 0.75)
	DaysBack        int     // How many days back to look (0 = all time)
	Limit           int     // Max results (0 = default 50)
	Offset          int     // Pagination offset
	OrderBy         string  // Sort field: "date", "total", "processed_at" (default: "processed_at")
	OrderDesc       bool    // Sort descending (default: true)
}

// OrderListResult contains paginated order results
type OrderListResult struct {
	Orders     []*ProcessingRecord `json:"orders"`
	TotalCount int                 `json:"total_count"`
	Limit      int                 `json:"limit"`
	Offset     int                 `json:"offset"`
}

// ItemSearchResult represents an item found in search
type ItemSearchResult struct {
	OrderID   string  `json:"order_id"`
	Provider  string  `json:"provider"`
	OrderDate string  `json:"order_date"`
	ItemName  string  `json:"item_name"`
	ItemPrice float64 `json:"item_price"`
	SKU       string  `json:"sku,omitempty"`
	Category  string  `json:"category,omitempty"`
}

// SyncRunRepository handles sync run tracking
type SyncRunRepository interface {
	// StartSyncRun records the start of a sync run and returns the run ID
	StartSyncRun(provider string, lookbackDays int, dryRun bool) (int64, error)

	// CompleteSyncRun records the completion of a sync run
	CompleteSyncRun(runID int64, ordersFound, processed, skipped, errors int) error

	// ListSyncRuns returns sync runs matching filters with pagination.
	ListSyncRuns(filters SyncRunFilters) (*SyncRunListResult, error)

	// GetSyncRun retrieves a sync run by ID
	GetSyncRun(runID int64) (*SyncRun, error)
}

// SyncRunFilters defines filters for listing sync runs.
type SyncRunFilters struct {
	Provider string // Optional provider filter (case- and space-insensitive)
	DryRun   *bool  // Optional dry-run filter (nil = all)
	Limit    int    // Max results (<= 0 -> 20, > 100 -> 100)
	Offset   int    // Pagination offset (< 0 -> 0)
}

// SyncRunListResult contains paginated sync run results.
type SyncRunListResult struct {
	Runs       []SyncRun `json:"runs"`
	TotalCount int       `json:"total_count"`
	Limit      int       `json:"limit"`
	Offset     int       `json:"offset"`
}

// SyncRun represents a sync run record
type SyncRun struct {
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

// APICallRepository handles API call logging
type APICallRepository interface {
	// LogAPICall logs an API call to the database
	LogAPICall(call *APICall) error

	// GetAPICallsByOrderID retrieves all API calls for a specific order
	GetAPICallsByOrderID(orderID string) ([]APICall, error)

	// LogProviderFetch logs an external provider/Monarch fetch snapshot.
	LogProviderFetch(fetch *ProviderFetchLog) error
}

// LedgerRepository handles order ledger storage and history
type LedgerRepository interface {
	// SaveLedger saves a ledger snapshot with its charges
	SaveLedger(ledger *OrderLedger) error

	// GetLatestLedger retrieves the most recent ledger for an order
	GetLatestLedger(orderID string) (*OrderLedger, error)

	// GetLedgerHistory retrieves all ledger snapshots for an order (newest first)
	GetLedgerHistory(orderID string) ([]*OrderLedger, error)

	// GetLedgerByID retrieves a specific ledger by ID
	GetLedgerByID(id int64) (*OrderLedger, error)

	// ListLedgers returns ledgers matching the given filters with pagination
	ListLedgers(filters LedgerFilters) (*LedgerListResult, error)
}

// CategoryCacheFilter defines filter parameters for listing category cache entries.
type CategoryCacheFilter struct {
	Query           string  // Case-insensitive substring on item_name, cache_key, or category_name
	Source          string  // Optional normalized source filter ("user", "learned", "llm")
	NeedsReview     *bool   // Optional filter for unconfirmed low-confidence/unknown entries
	ReviewThreshold float64 // Threshold in (0, 1] for NeedsReview (<= 0 defaults to 0.75)
	Limit           int     // Max results (<= 0 defaults to 200)
}

// CategoryCacheRepository handles persistent item-to-category cache storage.
type CategoryCacheRepository interface {
	// GetCachedCategory returns the cached entry for cacheKey (nil, nil if not found)
	// and increments hit_count and updates last_used_at on a hit.
	GetCachedCategory(cacheKey string) (*CategoryCacheEntry, error)

	// UpsertCachedCategory inserts or updates a cached item-to-category mapping.
	UpsertCachedCategory(entry *CategoryCacheEntry) error

	// UpsertCachedCategoryPreserving upserts but never replaces an entry whose
	// source outranks the new one (user > learned > llm). Reports if written.
	UpsertCachedCategoryPreserving(entry *CategoryCacheEntry) (bool, error)

	// DeleteCachedCategoryIfSource deletes an entry only when its source matches.
	DeleteCachedCategoryIfSource(cacheKey, source string) (bool, error)

	// PeekCachedCategory reads an entry without touching hit counters.
	PeekCachedCategory(cacheKey string) (*CategoryCacheEntry, error)

	// ListCachedCategories lists cached mappings matching an optional case-insensitive
	// substring filter on item_name, cache_key, or category_name.
	ListCachedCategories(filter string, limit int) ([]CategoryCacheEntry, error)

	// ListCachedCategoriesFiltered lists cached mappings matching optional query,
	// source, and needs_review filters, applying Limit after filtering.
	ListCachedCategoriesFiltered(filter CategoryCacheFilter) ([]CategoryCacheEntry, error)

	// ListAllCachedCategories returns all cached item-to-category mappings
	// without a row cap, ordered by last_used_at DESC, cache_key ASC.
	ListAllCachedCategories() ([]CategoryCacheEntry, error)

	// ListCachedCategoriesBySources lists cached mappings whose source is in
	// sources (e.g., "user", "learned"), ordered by source priority
	// (user > learned > llm), hit_count DESC, last_used_at DESC, cache_key ASC.
	// When limit <= 0, all matching rows are returned.
	ListCachedCategoriesBySources(sources []string, limit int) ([]CategoryCacheEntry, error)

	// DeleteCachedCategory removes the entry matching cacheKey exactly (case-insensitive,
	// trimmed) and returns true when a row was deleted.
	DeleteCachedCategory(cacheKey string) (bool, error)

	// DeleteCachedCategories removes entries whose cache_key or item_name contains
	// pattern (case-insensitive) and returns the number of rows deleted.
	DeleteCachedCategories(pattern string) (int64, error)

	// ClearCategoryCache removes all entries from the cache and returns rows deleted.
	ClearCategoryCache() (int64, error)
}

// SnapshotRepository persists pre-mutation Monarch transaction snapshots and
// manages order revert state for `itemize undo`.
type SnapshotRepository interface {
	// SaveTransactionSnapshot stores a pre-mutation Monarch transaction snapshot.
	// If an active (non-reverted) snapshot already exists for (order_id, transaction_id)
	// from the same sync run or for an already-processed (success/provisional) order,
	// original metadata is preserved while was_split and owner_modified are OR-merged.
	// Stale active snapshots from failed runs are refreshed with the new snapshot.
	SaveTransactionSnapshot(snapshot *TransactionSnapshot) error

	// GetTransactionSnapshots returns active (non-reverted) snapshots for orderID in capture order.
	GetTransactionSnapshots(orderID string) ([]TransactionSnapshot, error)

	// RetargetTransactionSnapshot moves or updates an active snapshot when a pending
	// transaction posts under a replacement ID (or records owner_modified on same ID).
	RetargetTransactionSnapshot(orderID, oldTxnID, newTxnID string, ownerModified bool) error

	// MarkSnapshotsReverted marks all active snapshots for orderID as reverted.
	MarkSnapshotsReverted(orderID string) error

	// MarkOrderReverted marks an order's processing record as 'reverted', appends an
	// audit entry to processing_attempts, and marks active snapshots as reverted and
	// transaction associations as superseded. It removes a resolved unmatched entry,
	// so that the order can be listed as unmatched again.
	MarkOrderReverted(orderID, note string) error

	// MarkOrderRevertedPreservingSnapshots marks an order as reverted like
	// MarkOrderReverted while leaving active snapshots for keepTxnIDs un-reverted.
	MarkOrderRevertedPreservingSnapshots(orderID, note string, keepTxnIDs []string) error

	// GetLatestProcessedRecord returns the most recent non-dry-run record with status
	// 'success' or 'provisional', optionally filtered case-insensitively by provider.
	GetLatestProcessedRecord(provider string) (*ProcessingRecord, error)
}

// UnmatchedOrderRepository tracks unmatched/pending orders across sync runs.
type UnmatchedOrderRepository interface {
	// GetUnmatchedOrder retrieves an unmatched order entry by order ID (nil, nil when absent).
	GetUnmatchedOrder(orderID string) (*UnmatchedOrder, error)

	// RecordUnmatchedOrder inserts a new open unmatched order (attempt_count = 1)
	// or increments attempt_count and updates last_seen_at / reason / diagnostics.
	// Dismissed entries remain dismissed unless ResetDismissed is true; resolved
	// entries are never overwritten unless ResetDismissed is true.
	RecordUnmatchedOrder(entry *UnmatchedOrder) error

	// ResolveUnmatchedOrder marks an unmatched order resolved when it exists.
	ResolveUnmatchedOrder(orderID, transactionID string, resolvedAt time.Time) error

	// DismissUnmatchedOrder marks an unmatched order dismissed and returns true if updated.
	DismissUnmatchedOrder(orderID, reason string, dismissedAt time.Time) (bool, error)

	// DismissUnmatchedOrders bulk-dismisses open unmatched orders matching filter.
	DismissUnmatchedOrders(filter UnmatchedFilter, reason string, dismissedAt time.Time) (int64, error)

	// ListUnmatchedOrders lists unmatched orders matching filter, ordered oldest order_date first.
	ListUnmatchedOrders(filter UnmatchedFilter) ([]UnmatchedOrder, error)
}
