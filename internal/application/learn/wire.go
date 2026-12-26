package learn

// ProjectedProposal is the serialized item-to-category mapping shared by
// `itemize learn -json` and `POST /api/learn`.
type ProjectedProposal struct {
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

// ProjectedSkip is the serialized skipped item/order entry shared by
// `itemize learn -json` and `POST /api/learn`.
type ProjectedSkip struct {
	OrderID  string `json:"order_id"`
	Provider string `json:"provider,omitempty"`
	ItemName string `json:"item_name,omitempty"`
	Reason   string `json:"reason"`
	Detail   string `json:"detail,omitempty"`
}

// Summary aggregates scan, proposal, skip, and apply counts for structured
// learn output.
type Summary struct {
	RecordsScanned int            `json:"records_scanned"`
	Proposals      int            `json:"proposals"`
	Skipped        int            `json:"skipped"`
	Applied        int            `json:"applied"`
	Preserved      int            `json:"preserved"`
	SkipCounts     map[string]int `json:"skip_counts"`
}
