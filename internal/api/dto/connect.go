package dto

import "time"

// ConnectTargetsResponse is returned by GET /api/connect/targets.
type ConnectTargetsResponse struct {
	Targets []ConnectTargetResponse `json:"targets"`
}

// ConnectTargetResponse describes a registered guided-connect target and its
// current connection status without exposing host filesystem paths.
type ConnectTargetResponse struct {
	Name             string                       `json:"name"`
	DisplayName      string                       `json:"display_name"`
	SupportsAccounts bool                         `json:"supports_accounts"`
	SupportsPaste    bool                         `json:"supports_paste"`
	Status           *ConnectTargetStatusResponse `json:"status,omitempty"`
}

// ConnectTargetStatusResponse summarizes whether a connect target currently has
// saved credentials.
type ConnectTargetStatusResponse struct {
	Connected bool      `json:"connected"`
	Accounts  []string  `json:"accounts,omitempty"`
	Source    string    `json:"source,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// StartConnectRequest is the optional request body for POST /api/connect/{target}/start.
// CLI-only fields (BrowserPath, ProfileDir, CookieFile, Headless, SkipValidation)
// are intentionally excluded so strict JSON decoding rejects them with 400.
type StartConnectRequest struct {
	Account string  `json:"account,omitempty"`
	Paste   *string `json:"paste,omitempty"`
}

// ConnectFlowResponse is returned by POST /api/connect/{target}/start and
// GET /api/connect/flows/{flowId}.
type ConnectFlowResponse struct {
	FlowID     string                     `json:"flow_id"`
	Target     string                     `json:"target"`
	Account    string                     `json:"account,omitempty"`
	State      string                     `json:"state"`
	Message    string                     `json:"message,omitempty"`
	ExpiresAt  time.Time                  `json:"expires_at,omitzero"`
	Connection *ConnectConnectionResponse `json:"connection,omitempty"`
	Error      string                     `json:"error,omitempty"`
}

// ConnectConnectionResponse describes a completed connect flow without exposing
// host filesystem paths (StorageLocation is intentionally omitted).
type ConnectConnectionResponse struct {
	Target         string         `json:"target"`
	Account        string         `json:"account,omitempty"`
	StorageBackend string         `json:"storage_backend"`
	ExpiresAt      time.Time      `json:"expires_at,omitzero"`
	ShadowWarning  string         `json:"shadow_warning,omitempty"`
	Details        map[string]any `json:"details,omitempty"`
}

// CancelConnectFlowResponse is returned by DELETE /api/connect/flows/{flowId}.
type CancelConnectFlowResponse struct {
	FlowID  string `json:"flow_id"`
	State   string `json:"state"`
	Message string `json:"message"`
}

// DisconnectConnectResponse is returned by DELETE /api/connect/{target} without
// exposing StorageLocation.
type DisconnectConnectResponse struct {
	Target  string `json:"target"`
	Account string `json:"account,omitempty"`
	Message string `json:"message"`
}
