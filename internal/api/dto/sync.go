package dto

// StartSyncRequest is the request body for starting a sync.
type StartSyncRequest struct {
	Provider     string `json:"provider"`          // "walmart", "costco", "amazon", "target", "homedepot"
	Account      string `json:"account,omitempty"` // Optional: saved account name ("amazon" and "target")
	DryRun       bool   `json:"dry_run"`           // Preview mode
	LookbackDays int    `json:"lookback_days"`     // How many days to look back (default 14)
	MaxOrders    int    `json:"max_orders"`        // Max orders to process (0 = all)
	Force        bool   `json:"force"`             // Force reprocess already processed orders
	NoCache      bool   `json:"no_cache"`          // Bypass persistent categorization cache
	Verbose      bool   `json:"verbose"`           // Verbose logging
	OrderID      string `json:"order_id"`          // Optional: process only this order
}

// StartSyncResponse is returned when a sync is started.
type StartSyncResponse struct {
	JobID    string `json:"job_id"`
	Provider string `json:"provider"`
	Account  string `json:"account,omitempty"`
	Status   string `json:"status"`
}

// SyncJobResponse represents a sync job's status.
type SyncJobResponse struct {
	JobID       string               `json:"job_id"`
	Provider    string               `json:"provider"`
	Account     string               `json:"account,omitempty"`
	Status      string               `json:"status"`
	DryRun      bool                 `json:"dry_run"`
	StartedAt   string               `json:"started_at"`
	CompletedAt *string              `json:"completed_at,omitempty"`
	Progress    SyncProgressResponse `json:"progress"`
	Result      *SyncResultResponse  `json:"result,omitempty"`
	Error       *string              `json:"error,omitempty"`
}

// SyncProgressResponse represents real-time progress.
type SyncProgressResponse struct {
	CurrentPhase    string `json:"current_phase"`
	TotalOrders     int    `json:"total_orders"`
	ProcessedOrders int    `json:"processed_orders"`
	SkippedOrders   int    `json:"skipped_orders"`
	ErroredOrders   int    `json:"errored_orders"`
	LastUpdate      string `json:"last_update"`
}

// SyncFetchSummaryResponse summarizes initial provider and Monarch fetches.
type SyncFetchSummaryResponse struct {
	OrdersFetched      int    `json:"orders_fetched"`
	TransactionsCount  int    `json:"transactions_count"`
	TotalCategories    int    `json:"total_categories"`
	EligibleCategories int    `json:"eligible_categories"`
	Owner              string `json:"owner,omitempty"`
}

// SyncSourceCountsResponse breaks down item categorization sources.
type SyncSourceCountsResponse struct {
	Rules         int `json:"rules"`
	Cache         int `json:"cache"`
	User          int `json:"user"`
	LLM           int `json:"llm"`
	Unassigned    int `json:"unassigned"`
	LowConfidence int `json:"low_confidence"`
}

// SyncItemReportResponse captures one categorized item in a sync order report.
type SyncItemReportResponse struct {
	Name        string  `json:"name"`
	Price       float64 `json:"price"`
	Quantity    int     `json:"quantity"`
	Source      string  `json:"source,omitempty"`
	CacheSource string  `json:"cache_source,omitempty"`
	Confidence  float64 `json:"confidence,omitempty"`
	NeedsReview bool    `json:"needs_review"`
}

// SyncSplitReportResponse captures one category allocation within a sync order report.
type SyncSplitReportResponse struct {
	CategoryID   string                   `json:"category_id,omitempty"`
	CategoryName string                   `json:"category_name"`
	Amount       float64                  `json:"amount"`
	Items        []SyncItemReportResponse `json:"items"`
}

// SyncOrderReportResponse captures one order outcome in a sync result.
type SyncOrderReportResponse struct {
	OrderID                 string                    `json:"order_id"`
	OrderDate               string                    `json:"order_date,omitempty"`
	OrderTotal              float64                   `json:"order_total"`
	Outcome                 string                    `json:"outcome"`
	Reason                  string                    `json:"reason,omitempty"`
	TransactionID           string                    `json:"transaction_id,omitempty"`
	TransactionAmount       float64                   `json:"transaction_amount,omitempty"`
	MatchedTransactionCount int                       `json:"matched_transaction_count,omitempty"`
	Splits                  []SyncSplitReportResponse `json:"splits"`
	Refunds                 []SyncOrderReportResponse `json:"refunds,omitempty"`
	GroupSize               int                       `json:"group_size,omitempty"`
	GroupItems              []string                  `json:"group_items,omitempty"`
}

// SyncResultResponse represents the final result.
type SyncResultResponse struct {
	RunID                int64                     `json:"run_id,omitempty"`
	ProcessedCount       int                       `json:"processed_count"`
	SkippedCount         int                       `json:"skipped_count"`
	PendingCount         int                       `json:"pending_count"`
	UnmatchedCount       int                       `json:"unmatched_count"`
	RefundProcessedCount int                       `json:"refund_processed_count,omitempty"`
	RefundSkippedCount   int                       `json:"refund_skipped_count,omitempty"`
	ErrorCount           int                       `json:"error_count"`
	FetchSummary         *SyncFetchSummaryResponse `json:"fetch_summary,omitempty"`
	Sources              SyncSourceCountsResponse  `json:"sources"`
	ReviewThreshold      float64                   `json:"review_threshold,omitempty"`
	OrderReports         []SyncOrderReportResponse `json:"order_reports"`
	NonOrderErrors       []string                  `json:"non_order_errors,omitempty"`
}

// ActiveSyncsResponse lists active sync jobs.
type ActiveSyncsResponse struct {
	Jobs  []SyncJobResponse `json:"jobs"`
	Count int               `json:"count"`
}

// AllSyncsResponse lists all sync jobs (including completed).
type AllSyncsResponse struct {
	Jobs  []SyncJobResponse `json:"jobs"`
	Count int               `json:"count"`
}

// MessageResponse is a generic message response.
type MessageResponse struct {
	Message string `json:"message"`
}
