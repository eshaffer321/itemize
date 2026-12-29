package sync

// PreflightSummary captures upfront Monarch validation results before running targets.
type PreflightSummary struct {
	TotalCategories    int `json:"total_categories"`
	EligibleCategories int `json:"eligible_categories"`
}

// SourceCounts tracks how many items were resolved by rules, cache, user edit, LLM, or left unassigned.
type SourceCounts struct {
	Rules         int `json:"rules"`
	Cache         int `json:"cache"`
	User          int `json:"user"`
	LLM           int `json:"llm"`
	Unassigned    int `json:"unassigned"`
	LowConfidence int `json:"low_confidence"`
}

// FormattedItemReport is the JSON wire representation of one categorized item
// shared by CLI JSON output and HTTP API responses.
type FormattedItemReport struct {
	ItemIndex         *int    `json:"item_index,omitempty"`
	Name              string  `json:"name"`
	Price             float64 `json:"price"`
	Quantity          int     `json:"quantity"`
	SKU               string  `json:"sku,omitempty"`
	Source            string  `json:"source,omitempty"`
	CacheSource       string  `json:"cache_source,omitempty"`
	Confidence        float64 `json:"confidence,omitempty"`
	ConfidenceUnknown bool    `json:"confidence_unknown,omitempty"`
	NeedsReview       bool    `json:"needs_review"`
}

// FormattedSplitReport is the JSON wire representation of one category
// allocation within a sync order report.
type FormattedSplitReport struct {
	CategoryID   string                `json:"category_id,omitempty"`
	CategoryName string                `json:"category_name"`
	Amount       float64               `json:"amount"`
	Items        []FormattedItemReport `json:"items"`
}

// FormattedOrderReport is the JSON wire representation of an OrderReport shared
// by CLI JSON output and HTTP API responses.
type FormattedOrderReport struct {
	OrderID                 string                 `json:"order_id"`
	StagedOrderID           string                 `json:"staged_order_id,omitempty"`
	OrderDate               string                 `json:"order_date,omitempty"`
	OrderTotal              float64                `json:"order_total"`
	Outcome                 string                 `json:"outcome"`
	Reason                  string                 `json:"reason,omitempty"`
	TransactionID           string                 `json:"transaction_id,omitempty"`
	TransactionAmount       float64                `json:"transaction_amount,omitempty"`
	MatchedTransactionCount int                    `json:"matched_transaction_count,omitempty"`
	Splits                  []FormattedSplitReport `json:"splits"`
	Refunds                 []FormattedOrderReport `json:"refunds,omitempty"`
	GroupSize               int                    `json:"group_size,omitempty"`
	GroupItems              []string               `json:"group_items,omitempty"`
}
