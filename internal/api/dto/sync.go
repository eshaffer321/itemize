package dto

import appsync "github.com/eshaffer321/itemize/internal/application/sync"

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
type SyncSourceCountsResponse = appsync.FormattedSourceCounts

// SyncItemReportResponse captures one categorized item in a sync order report.
type SyncItemReportResponse = appsync.FormattedItemReport

// SyncSplitReportResponse captures one category allocation within a sync order report.
type SyncSplitReportResponse = appsync.FormattedSplitReport

// SyncOrderReportResponse captures one order outcome in a sync result.
type SyncOrderReportResponse = appsync.FormattedOrderReport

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
