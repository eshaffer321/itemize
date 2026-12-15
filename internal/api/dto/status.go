package dto

import "github.com/eshaffer321/itemize/internal/application/status"

// StatusResponse is returned by GET /api/status.
type StatusResponse struct {
	Provider          string                   `json:"provider,omitempty"`
	Days              int                      `json:"days"`
	LastRuns          []StatusRunResponse      `json:"last_runs"`
	PendingOrders     []StatusOrderResponse    `json:"pending_orders"`
	ProvisionalOrders []StatusOrderResponse    `json:"provisional_orders"`
	FailedOrders      []StatusOrderResponse    `json:"failed_orders"`
	Counts            StatusCountsResponse     `json:"counts"`
	Subsystems        StatusSubsystemsResponse `json:"subsystems"`
}

// StatusRunResponse captures the most recent sync run for a provider.
type StatusRunResponse = status.ProviderRunStatus

// StatusOrderResponse is a concise order row in GET /api/status.
type StatusOrderResponse = status.FormattedOrderSummary

// StatusCountsResponse summarizes attention-needed order and unmatched totals.
type StatusCountsResponse struct {
	Pending        int `json:"pending"`
	Provisional    int `json:"provisional"`
	Failed         int `json:"failed"`
	UnmatchedOpen  int `json:"unmatched_open"`
	UnmatchedStale int `json:"unmatched_stale"`
}

// StatusSubsystemsResponse reports offline subsystem configuration and readiness.
type StatusSubsystemsResponse struct {
	StorageOK         bool `json:"storage_ok"`
	MonarchConfigured bool `json:"monarch_configured"`
	LLMConfigured     bool `json:"llm_configured"`
	SyncAvailable     bool `json:"sync_available"`
}
