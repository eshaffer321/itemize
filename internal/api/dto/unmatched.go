package dto

import appunmatched "github.com/eshaffer321/itemize/internal/application/unmatched"

// UnmatchedOrderResponse represents one unmatched order entry in GET /api/unmatched.
type UnmatchedOrderResponse = appunmatched.Order

// UnmatchedSummaryResponse summarizes unmatched order counts by state.
type UnmatchedSummaryResponse = appunmatched.Summary

// SuggestedRetryResponse describes an aggregated retry lookback suggestion for a stale target.
type SuggestedRetryResponse = appunmatched.SuggestedRetry

// UnmatchedListResponse is returned by GET /api/unmatched.
type UnmatchedListResponse struct {
	StaleOnly        bool                     `json:"stale_only"`
	IncludeAll       bool                     `json:"include_all"`
	Provider         string                   `json:"provider,omitempty"`
	Summary          UnmatchedSummaryResponse `json:"summary"`
	Orders           []UnmatchedOrderResponse `json:"orders"`
	SuggestedRetries []SuggestedRetryResponse `json:"suggested_retries"`
}

// DismissUnmatchedRequest is the optional JSON body for POST /api/unmatched/{orderId}/dismiss.
type DismissUnmatchedRequest struct {
	Reason string `json:"reason,omitempty"`
}

// DismissUnmatchedResponse is returned by POST /api/unmatched/{orderId}/dismiss.
type DismissUnmatchedResponse struct {
	OrderID   string `json:"order_id"`
	Reason    string `json:"reason,omitempty"`
	Dismissed bool   `json:"dismissed"`
}

// ClearUnmatchedRequest is the optional JSON body for POST /api/unmatched/clear.
// OlderThanDays uses *int so omitted defaults to sync.StaleUnmatchedDays (5)
// while explicit 0 intentionally clears all open unmatched orders.
type ClearUnmatchedRequest struct {
	OlderThanDays *int   `json:"older_than_days,omitempty"`
	Provider      string `json:"provider,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

// ClearUnmatchedResponse is returned by POST /api/unmatched/clear.
type ClearUnmatchedResponse struct {
	OlderThanDays  int    `json:"older_than_days"`
	Provider       string `json:"provider,omitempty"`
	Reason         string `json:"reason"`
	DismissedCount int64  `json:"dismissed_count"`
}
