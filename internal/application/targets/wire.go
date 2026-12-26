package targets

// SkipReason explains why a provider or account was skipped.
type SkipReason string

const (
	SkipDisabled      SkipReason = "disabled in config"
	SkipNotConfigured SkipReason = "not configured"
	SkipExcluded      SkipReason = "excluded"
)

// SkippedTarget represents a provider or account omitted from execution.
type SkippedTarget struct {
	Provider    string     `json:"provider"`
	Account     string     `json:"account,omitempty"`
	DisplayName string     `json:"display_name"`
	Reason      SkipReason `json:"reason"`
	Detail      string     `json:"detail,omitempty"`
}
