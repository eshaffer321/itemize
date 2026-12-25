package status

// ProviderRunStatus captures the most recent sync run for a provider.
type ProviderRunStatus struct {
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

// FormattedOrderSummary is the serialized order row shared by CLI and HTTP
// status responses.
type FormattedOrderSummary struct {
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
