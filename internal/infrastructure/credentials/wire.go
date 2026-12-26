package credentials

import "time"

// AuthKind identifies the authentication mechanism for a stored credential record.
type AuthKind string

const (
	KindOAuthPKCE     AuthKind = "oauth_pkce"
	KindAPIKey        AuthKind = "api_key"
	KindLocal         AuthKind = "local"
	KindCLI           AuthKind = "cli"
	KindSessionCookie AuthKind = "session_cookie"
)

// RedactedStatus describes a stored credential without exposing any secret values.
type RedactedStatus struct {
	Provider  string    `json:"provider"`
	Kind      AuthKind  `json:"kind"`
	HasSecret bool      `json:"has_secret"`
	Model     string    `json:"model,omitempty"`
	BaseURL   string    `json:"base_url,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	Expired   bool      `json:"expired,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
	Scopes    []string  `json:"scopes,omitempty"`
}
