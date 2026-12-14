package dto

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
type StatusRunResponse struct {
	Provider        string `json:"provider"`
	RunID           int64  `json:"run_id"`
	StartedAt       string `json:"started_at"`
	CompletedAt     string `json:"completed_at,omitempty"`
	Status          string `json:"status"`
	DryRun          bool   `json:"dry_run"`
	OrdersFound     int    `json:"orders_found"`
	OrdersProcessed int    `json:"orders_processed"`
	OrdersSkipped   int    `json:"orders_skipped"`
	OrdersErrored   int    `json:"orders_errored"`
}

// StatusOrderResponse is a concise order row in GET /api/status.
type StatusOrderResponse struct {
	OrderID       string  `json:"order_id"`
	Provider      string  `json:"provider"`
	OrderDate     string  `json:"order_date"`
	ProcessedAt   string  `json:"processed_at"`
	OrderTotal    float64 `json:"order_total"`
	Status        string  `json:"status"`
	Reason        string  `json:"reason,omitempty"`
	TransactionID string  `json:"transaction_id,omitempty"`
	DryRun        bool    `json:"dry_run,omitempty"`
}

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
