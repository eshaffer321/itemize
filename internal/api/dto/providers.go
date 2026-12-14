package dto

// ProviderTargetResponse describes a single retail provider or multi-account
// target returned by GET /api/providers.
type ProviderTargetResponse struct {
	Provider         string `json:"provider"`
	Account          string `json:"account,omitempty"`
	Target           string `json:"target"`
	DisplayName      string `json:"display_name"`
	SupportsAccounts bool   `json:"supports_accounts"`
	Enabled          bool   `json:"enabled"`
	Configured       bool   `json:"configured"`
	Status           string `json:"status"`
	LookbackDays     int    `json:"lookback_days"`
	MaxOrders        int    `json:"max_orders"`
	Owner            string `json:"owner,omitempty"`
	Detail           string `json:"detail,omitempty"`
	FixHint          string `json:"fix_hint,omitempty"`
}

// ProvidersResponse is returned by GET /api/providers.
type ProvidersResponse struct {
	Providers []ProviderTargetResponse `json:"providers"`
	Count     int                      `json:"count"`
}
