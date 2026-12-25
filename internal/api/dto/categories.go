package dto

// CategoryItemResponse extends CategoryResponse with disabled and eligibility
// flags for GET /api/categories.
type CategoryItemResponse struct {
	CategoryResponse `tstype:",extends"`
	IsDisabled       bool `json:"is_disabled"`
	Eligible         bool `json:"eligible"`
}

// CategoryListResponse is returned by GET /api/categories.
type CategoryListResponse struct {
	Categories         []CategoryItemResponse `json:"categories"`
	TotalCount         int                    `json:"total_count"`
	EligibleCount      int                    `json:"eligible_count"`
	ExcludedCategories []string               `json:"excluded_categories"`
}
