package dto

import (
	"time"

	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
)

// AuthStatusResponse is returned by GET /api/auth/status.
// Storage exposes only the backend name ("keyring", "file", or "unsupported")
// and intentionally omits host filesystem paths.
type AuthStatusResponse struct {
	Storage             string                       `json:"storage"`
	ActiveProvider      string                       `json:"active_provider,omitempty"`
	RegisteredProviders []string                     `json:"registered_providers"`
	Credentials         []credentials.RedactedStatus `json:"credentials"`
	EffectiveBackend    EffectiveBackendResponse     `json:"effective_backend"`
}

// EffectiveBackendResponse describes the currently resolved AI backend and its
// credential precedence source ("env", "config", "auth_store", or "none").
type EffectiveBackendResponse struct {
	Provider         string   `json:"provider,omitempty"`
	Model            string   `json:"model,omitempty"`
	Endpoint         string   `json:"endpoint,omitempty"`
	Configured       bool     `json:"configured"`
	PrecedenceSource string   `json:"precedence_source"`
	FixHint          string   `json:"fix_hint,omitempty"`
	Warnings         []string `json:"warnings,omitempty"`
	Error            string   `json:"error,omitempty"`
}

// StartAuthRequest is the optional request body for POST /api/auth/{provider}/start.
type StartAuthRequest struct {
	OpenBrowser *bool  `json:"open_browser,omitempty"`
	Model       string `json:"model,omitempty"`
}

// StartAuthResponse is returned by POST /api/auth/{provider}/start.
type StartAuthResponse struct {
	FlowID        string    `json:"flow_id"`
	Provider      string    `json:"provider"`
	Status        string    `json:"status"`
	AuthURL       string    `json:"auth_url"`
	RedirectURI   string    `json:"redirect_uri"`
	ExpiresAt     time.Time `json:"expires_at"`
	BrowserOpened bool      `json:"browser_opened"`
}

// AuthFlowResponse is returned by GET /api/auth/flows/{flowId}.
type AuthFlowResponse struct {
	FlowID      string                      `json:"flow_id"`
	Provider    string                      `json:"provider"`
	Status      string                      `json:"status"`
	AuthURL     string                      `json:"auth_url,omitempty"`
	RedirectURI string                      `json:"redirect_uri,omitempty"`
	ExpiresAt   time.Time                   `json:"expires_at,omitzero"`
	Credential  *credentials.RedactedStatus `json:"credential,omitempty"`
	Error       string                      `json:"error,omitempty"`
}

// CancelAuthFlowResponse is returned by DELETE /api/auth/flows/{flowId}.
type CancelAuthFlowResponse struct {
	FlowID  string `json:"flow_id"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

// DisconnectAuthResponse is returned by DELETE /api/auth/{provider}.
type DisconnectAuthResponse struct {
	Provider string `json:"provider"`
	Message  string `json:"message"`
}

// LocalDiscoverResponse is returned by GET /api/auth/local/discover.
type LocalDiscoverResponse struct {
	Servers []LocalServerResponse `json:"servers"`
}

// LocalServerResponse summarizes discovery output for one local LLM server.
type LocalServerResponse struct {
	Kind             string   `json:"kind"`
	Name             string   `json:"name"`
	BaseURL          string   `json:"base_url"`
	Reachable        bool     `json:"reachable"`
	Models           []string `json:"models"`
	RecommendedModel string   `json:"recommended_model,omitempty"`
	Error            string   `json:"error,omitempty"`
}

// SelectLocalRequest is the request body for POST /api/auth/local/select.
type SelectLocalRequest struct {
	Provider string `json:"provider"`
	BaseURL  string `json:"base_url"`
	Model    string `json:"model"`
}

// SelectLocalResponse is returned by POST /api/auth/local/select.
type SelectLocalResponse struct {
	Credential       credentials.RedactedStatus `json:"credential"`
	EffectiveBackend EffectiveBackendResponse   `json:"effective_backend"`
}

// SaveAPIKeyRequest is the request body for POST /api/auth/api-key.
// APIKey intentionally carries the inbound secret (mirroring
// StartConnectRequest.Paste); responses never echo it back.
type SaveAPIKeyRequest struct {
	Provider string `json:"provider"`
	APIKey   string `json:"api_key"`
	Model    string `json:"model,omitempty"`
}

// SaveAPIKeyResponse is returned by POST /api/auth/api-key.
type SaveAPIKeyResponse struct {
	Credential       credentials.RedactedStatus `json:"credential"`
	EffectiveBackend EffectiveBackendResponse   `json:"effective_backend"`
	ShadowWarning    string                     `json:"shadow_warning,omitempty"`
}

// SetActiveAuthRequest is the request body for PUT /api/auth/active.
// Model uses a pointer so an omitted field preserves the stored model while
// an explicit empty string resets non-local providers to their default model.
type SetActiveAuthRequest struct {
	Provider string  `json:"provider"`
	Model    *string `json:"model,omitempty"`
}

// SetActiveAuthResponse is returned by PUT /api/auth/active.
type SetActiveAuthResponse struct {
	ActiveProvider   string                     `json:"active_provider"`
	Credential       credentials.RedactedStatus `json:"credential"`
	EffectiveBackend EffectiveBackendResponse   `json:"effective_backend"`
	ShadowWarning    string                     `json:"shadow_warning,omitempty"`
}
