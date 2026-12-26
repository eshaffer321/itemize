package unmatched

import "encoding/json"

// Order represents one projected unmatched order entry shared by CLI and HTTP API.
type Order struct {
	OrderID               string          `json:"order_id"`
	Provider              string          `json:"provider"`
	Account               string          `json:"account,omitempty"`
	Target                string          `json:"target"`
	State                 string          `json:"state"`
	Status                string          `json:"status"`
	Stale                 bool            `json:"stale"`
	AgeDays               int             `json:"age_days"`
	OrderDate             string          `json:"order_date,omitempty"`
	OrderTotal            float64         `json:"order_total"`
	ExpectedAmount        float64         `json:"expected_amount"`
	ItemCount             int             `json:"item_count"`
	ItemsSummary          string          `json:"items_summary,omitempty"`
	AttemptCount          int             `json:"attempt_count"`
	FirstSeenAt           string          `json:"first_seen_at,omitempty"`
	LastSeenAt            string          `json:"last_seen_at,omitempty"`
	Reason                string          `json:"reason,omitempty"`
	Detail                string          `json:"detail,omitempty"`
	Diagnostics           json.RawMessage `json:"diagnostics,omitempty"`
	DismissedReason       string          `json:"dismissed_reason,omitempty"`
	ResolvedAt            string          `json:"resolved_at,omitempty"`
	ResolvedTransactionID string          `json:"resolved_transaction_id,omitempty"`
	RetryCommand          string          `json:"retry_command,omitempty"`
}

// Summary summarizes unmatched order counts by state.
type Summary struct {
	Total     int `json:"total"`
	Open      int `json:"open"`
	Pending   int `json:"pending"`
	Stale     int `json:"stale"`
	Dismissed int `json:"dismissed"`
	Resolved  int `json:"resolved"`
}

// SuggestedRetry describes one aggregated retry lookback window for a stale target.
type SuggestedRetry struct {
	Provider     string `json:"provider"`
	Account      string `json:"account,omitempty"`
	LookbackDays int    `json:"lookback_days"`
	Command      string `json:"command"`
}
