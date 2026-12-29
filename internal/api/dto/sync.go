package dto

import (
	appsync "github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
)

// StartSyncRequest is the request body for starting a sync.
type StartSyncRequest struct {
	Provider     string `json:"provider"`          // "walmart", "costco", "amazon", "target", "homedepot"
	Account      string `json:"account,omitempty"` // Optional: saved account name ("costco", "amazon", and "target")
	DryRun       bool   `json:"dry_run"`           // Preview mode
	LookbackDays int    `json:"lookback_days"`     // How many days to look back (default 14)
	MaxOrders    int    `json:"max_orders"`        // Max orders to process (0 = all)
	Force        bool   `json:"force"`             // Force reprocess already processed orders
	NoCache      bool   `json:"no_cache"`          // Bypass persistent categorization cache
	Verbose      bool   `json:"verbose"`           // Verbose logging
	OrderID      string `json:"order_id"`          // Optional: process only this order
}

// StartMultiSyncRequest is the request body for starting a multi-provider/multi-account sync.
type StartMultiSyncRequest struct {
	Providers    []string `json:"providers,omitempty"`     // Optional target specs (e.g. ["costco","amazon:wife"])
	Exclude      []string `json:"exclude,omitempty"`       // Optional target specs to skip
	DryRun       bool     `json:"dry_run"`                 // Preview mode
	LookbackDays *int     `json:"lookback_days,omitempty"` // Optional override (1..365); nil preserves per-provider config default
	MaxOrders    *int     `json:"max_orders,omitempty"`    // Optional override (0..1000); nil preserves per-provider config default
	Force        bool     `json:"force"`                   // Force reprocess already processed orders
	NoCache      bool     `json:"no_cache"`                // Bypass persistent categorization cache
	FailFast     bool     `json:"fail_fast"`               // Stop on first returned target error (ErrorCount > 0 alone, including per-order and partial fetch errors, does not trip fail_fast)
	Verbose      bool     `json:"verbose"`                 // Verbose logging
}

// StartSyncResponse is returned when a sync is started.
type StartSyncResponse struct {
	JobID    string `json:"job_id"`
	Provider string `json:"provider"`
	Account  string `json:"account,omitempty"`
	Status   string `json:"status"`
}

// SyncItemOverrideRequest overrides one item's category when applying a staged
// dry-run sync proposal via POST /api/sync/{jobId}/apply.
type SyncItemOverrideRequest struct {
	OrderID      string  `json:"order_id"`
	Provider     string  `json:"provider,omitempty"`
	Account      *string `json:"account,omitempty"`
	Kind         string  `json:"kind,omitempty"`
	ItemName     string  `json:"item_name"`
	ItemIndex    *int    `json:"item_index,omitempty"`
	CategoryID   string  `json:"category_id"`
	CategoryName string  `json:"category_name,omitempty"`
}

// ApplySyncProposalRequest is the request body for POST /api/sync/{jobId}/apply.
type ApplySyncProposalRequest struct {
	ProposalHash  string                    `json:"proposal_hash"`
	Confirm       bool                      `json:"confirm"`
	SaveOverrides *bool                     `json:"save_overrides,omitempty"`
	Overrides     []SyncItemOverrideRequest `json:"overrides,omitempty"`
}

// ApplySyncProposalResponse is returned (202 Accepted) when a staged dry-run
// proposal apply job starts.
type ApplySyncProposalResponse struct {
	JobID        string `json:"job_id"`
	SourceJobID  string `json:"source_job_id"`
	Provider     string `json:"provider"`
	Account      string `json:"account,omitempty"`
	Status       string `json:"status"`
	ProposalHash string `json:"proposal_hash"`
}

// StagedProposalResponse describes a completed dry-run job's staged proposal
// eligibility, hash, TTL, and apply status.
type StagedProposalResponse struct {
	ProposalHash     string  `json:"proposal_hash"`
	Status           string  `json:"status"`
	ApplicableOrders int     `json:"applicable_orders"`
	StagedAt         string  `json:"staged_at"`
	ExpiresAt        string  `json:"expires_at"`
	AppliedJobID     string  `json:"applied_job_id,omitempty"`
	AppliedAt        *string `json:"applied_at,omitempty"`
}

// SyncJobResponse represents a sync job's status.
type SyncJobResponse struct {
	JobID          string                   `json:"job_id"`
	Provider       string                   `json:"provider"`
	Account        string                   `json:"account,omitempty"`
	SourceJobID    string                   `json:"source_job_id,omitempty"`
	Status         string                   `json:"status"`
	DryRun         bool                     `json:"dry_run"`
	StartedAt      string                   `json:"started_at"`
	CompletedAt    *string                  `json:"completed_at,omitempty"`
	Progress       SyncProgressResponse     `json:"progress"`
	Result         *SyncResultResponse      `json:"result,omitempty"`
	MultiResult    *MultiSyncResultResponse `json:"multi_result,omitempty"`
	StagedProposal *StagedProposalResponse  `json:"staged_proposal,omitempty"`
	Error          *string                  `json:"error,omitempty"`
}

// SyncProgressResponse represents real-time progress.
type SyncProgressResponse struct {
	CurrentPhase     string `json:"current_phase"`
	TotalOrders      int    `json:"total_orders"`
	ProcessedOrders  int    `json:"processed_orders"`
	SkippedOrders    int    `json:"skipped_orders"`
	ErroredOrders    int    `json:"errored_orders"`
	TargetsTotal     int    `json:"targets_total,omitempty"`
	TargetsCompleted int    `json:"targets_completed,omitempty"`
	CurrentTarget    string `json:"current_target,omitempty"`
	LastUpdate       string `json:"last_update"`
}

// SyncFetchSummaryResponse summarizes initial provider and Monarch fetches.
type SyncFetchSummaryResponse struct {
	OrdersFetched      int    `json:"orders_fetched"`
	TransactionsCount  int    `json:"transactions_count"`
	TotalCategories    int    `json:"total_categories"`
	EligibleCategories int    `json:"eligible_categories"`
	Owner              string `json:"owner,omitempty"`
}

// SyncResultResponse represents the final result.
type SyncResultResponse struct {
	RunID                int64                          `json:"run_id,omitempty"`
	ProcessedCount       int                            `json:"processed_count"`
	SkippedCount         int                            `json:"skipped_count"`
	PendingCount         int                            `json:"pending_count"`
	UnmatchedCount       int                            `json:"unmatched_count"`
	RefundProcessedCount int                            `json:"refund_processed_count,omitempty"`
	RefundSkippedCount   int                            `json:"refund_skipped_count,omitempty"`
	ErrorCount           int                            `json:"error_count"`
	FetchSummary         *SyncFetchSummaryResponse      `json:"fetch_summary,omitempty"`
	Sources              appsync.SourceCounts           `json:"sources"`
	ReviewThreshold      float64                        `json:"review_threshold,omitempty"`
	OrderReports         []appsync.FormattedOrderReport `json:"order_reports"`
	NonOrderErrors       []string                       `json:"non_order_errors,omitempty"`
}

// MultiSyncTargetResultResponse captures one target's execution outcome inside a multi-sync job.
type MultiSyncTargetResultResponse struct {
	Provider    string              `json:"provider"`
	Account     string              `json:"account,omitempty"`
	DisplayName string              `json:"display_name"`
	RunID       int64               `json:"run_id,omitempty"`
	DurationMs  int64               `json:"duration_ms"`
	OK          bool                `json:"ok"`
	Result      *SyncResultResponse `json:"result,omitempty"`
	Error       string              `json:"error,omitempty"`
	FixHint     string              `json:"fix_hint,omitempty"`
}

// MultiSyncResultResponse represents the aggregate and per-target result of a multi-sync job.
type MultiSyncResultResponse struct {
	Preflight            *appsync.PreflightSummary       `json:"preflight,omitempty"`
	TotalProcessed       int                             `json:"total_processed"`
	TotalPending         int                             `json:"total_pending"`
	TotalUnmatched       int                             `json:"total_unmatched"`
	TotalSkipped         int                             `json:"total_skipped"`
	TotalOrderErrors     int                             `json:"total_order_errors"`
	TotalRefundProcessed int                             `json:"total_refund_processed,omitempty"`
	TotalRefundSkipped   int                             `json:"total_refund_skipped,omitempty"`
	FailedTargets        int                             `json:"failed_targets"`
	Sources              appsync.SourceCounts            `json:"sources"`
	ReviewThreshold      float64                         `json:"review_threshold,omitempty"`
	Targets              []MultiSyncTargetResultResponse `json:"targets"`
	SkippedTargets       []targets.SkippedTarget         `json:"skipped_targets"`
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
