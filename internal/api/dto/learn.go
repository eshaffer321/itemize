package dto

// LearnRequest is the optional JSON request body for POST /api/learn.
type LearnRequest struct {
	Days             int    `json:"days,omitempty"`
	Provider         string `json:"provider,omitempty"`
	IncludeMultiItem bool   `json:"include_multi_item,omitempty"`
	DryRun           bool   `json:"dry_run,omitempty"`
}

// LearnProposalResponse represents one learned item-to-category mapping.
type LearnProposalResponse struct {
	ItemName        string `json:"item_name"`
	CacheKey        string `json:"cache_key"`
	OldCategoryID   string `json:"old_category_id,omitempty"`
	OldCategoryName string `json:"old_category_name,omitempty"`
	NewCategoryID   string `json:"new_category_id"`
	NewCategoryName string `json:"new_category_name,omitempty"`
	OrderID         string `json:"order_id"`
	Provider        string `json:"provider"`
	ProcessedAt     string `json:"processed_at,omitempty"`
}

// LearnSkipResponse represents one skipped item or order during POST /api/learn.
type LearnSkipResponse struct {
	OrderID  string `json:"order_id"`
	Provider string `json:"provider,omitempty"`
	ItemName string `json:"item_name,omitempty"`
	Reason   string `json:"reason"`
	Detail   string `json:"detail,omitempty"`
}

// LearnSummaryResponse summarizes scan, proposal, skip, and apply counts for POST /api/learn.
type LearnSummaryResponse struct {
	RecordsScanned int            `json:"records_scanned"`
	Proposals      int            `json:"proposals"`
	Skipped        int            `json:"skipped"`
	Applied        int            `json:"applied"`
	Preserved      int            `json:"preserved"`
	SkipCounts     map[string]int `json:"skip_counts"`
}

// LearnResponse is returned by POST /api/learn.
type LearnResponse struct {
	DryRun           bool                    `json:"dry_run"`
	Days             int                     `json:"days"`
	Provider         string                  `json:"provider,omitempty"`
	IncludeMultiItem bool                    `json:"include_multi_item"`
	Summary          LearnSummaryResponse    `json:"summary"`
	Proposals        []LearnProposalResponse `json:"proposals"`
	Skips            []LearnSkipResponse     `json:"skips"`
}
