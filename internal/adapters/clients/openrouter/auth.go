package openrouter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/adapters/clients/llmretry"
	"github.com/eshaffer321/itemize/internal/adapters/clients/oauth"
	"github.com/eshaffer321/itemize/internal/application/auth"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
)

const (
	openRouterCallbackPrefix = "/callback/"
	openRouterExchangePath   = "/auth/keys"
	openRouterFallbackHint   = "run 'itemize auth login openrouter' to retry or set OPENROUTER_API_KEY"
)

// AuthOptions configures AuthProvider for production and httptest usage.
type AuthOptions struct {
	AuthBaseURL string
	APIBaseURL  string
	HTTPClient  *http.Client
	Logger      *slog.Logger
}

// AuthProvider implements auth.AuthProvider for OpenRouter's zero-registration
// OAuth 2.0 PKCE flow.
type AuthProvider struct {
	authBaseURL string
	apiBaseURL  string
	httpClient  *http.Client
	logger      *slog.Logger
}

var _ auth.AuthProvider = (*AuthProvider)(nil)

// NewAuthProvider creates an OpenRouter OAuth PKCE auth provider.
func NewAuthProvider(opts AuthOptions) *AuthProvider {
	authBaseURL := strings.TrimRight(strings.TrimSpace(opts.AuthBaseURL), "/")
	if authBaseURL == "" {
		authBaseURL = DefaultAuthURL
	}
	apiBaseURL := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBaseURL == "" {
		apiBaseURL = DefaultBaseURL
	}
	// Treat the PKCE code+verifier exchange POST as credential-bearing so
	// cross-origin redirects can never forward the code or code_verifier, even
	// when a caller supplies a custom HTTPClient.
	httpClient := httpsec.WrapSafeClient(opts.HTTPClient, 30*time.Second, "OpenRouter", true)
	return &AuthProvider{
		authBaseURL: authBaseURL,
		apiBaseURL:  apiBaseURL,
		httpClient:  httpClient,
		logger:      opts.Logger,
	}
}

// Name returns the canonical provider key ("openrouter").
func (p *AuthProvider) Name() string {
	return credentials.ProviderOpenRouter
}

// DisplayName returns the human-readable provider label.
func (p *AuthProvider) DisplayName() string {
	return "OpenRouter (OAuth PKCE)"
}

// StartLogin initiates OpenRouter's 127.0.0.1 OAuth PKCE authorization flow.
func (p *AuthProvider) StartLogin(ctx context.Context, opts auth.LoginOptions) (*auth.PendingFlow, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	pkce, err := oauth.GeneratePKCE()
	if err != nil {
		return nil, err
	}
	state, err := oauth.GenerateState()
	if err != nil {
		return nil, err
	}
	callbackNonce, err := oauth.GenerateState()
	if err != nil {
		return nil, err
	}

	listener, err := oauth.StartLoopback(ctx, oauth.CallbackConfig{
		CallbackPath:        openRouterCallbackPrefix + callbackNonce,
		Timeout:             opts.Timeout,
		ExpectedState:       state,
		AllowStatelessError: true,
	})
	if err != nil {
		return nil, err
	}

	redirectURI := listener.RedirectURI()
	callbackURL, err := callbackURLWithState(redirectURI, state)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	authURL, err := p.buildAuthorizeURL(callbackURL, pkce.Challenge)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}

	if p.logger != nil {
		p.logger.Debug("started OpenRouter OAuth PKCE loopback listener", "redirect_uri", redirectURI)
	}

	selectedModel := strings.TrimSpace(opts.Model)
	if selectedModel == "" {
		selectedModel = DefaultModel
	}

	return &auth.PendingFlow{
		Provider:    credentials.ProviderOpenRouter,
		DisplayName: p.DisplayName(),
		AuthURL:     authURL,
		RedirectURI: redirectURI,
		Cancel: func() {
			_ = listener.Close()
		},
		Wait: func(waitCtx context.Context) (credentials.Record, error) {
			cb, waitErr := listener.Wait(waitCtx)
			if waitErr != nil {
				var oauthErr *oauth.OAuthError
				if errors.As(waitErr, &oauthErr) {
					code := strings.ToLower(strings.TrimSpace(oauthErr.Code))
					if code == "access_denied" || code == "canceled" || code == "cancelled" {
						return credentials.Record{}, fmt.Errorf("OpenRouter sign-in was declined or canceled (%s); %s", oauthErr.Error(), openRouterFallbackHint)
					}
					return credentials.Record{}, fmt.Errorf("OpenRouter sign-in failed (%s); %s", oauthErr.Error(), openRouterFallbackHint)
				}
				if errors.Is(waitErr, context.DeadlineExceeded) && waitCtx.Err() == nil {
					return credentials.Record{}, fmt.Errorf("%w: %w", auth.ErrFlowExpired, waitErr)
				}
				return credentials.Record{}, waitErr
			}

			return p.exchangeAuthorizationCode(waitCtx, cb.Code, pkce.Verifier, selectedModel)
		},
	}, nil
}

// Validate verifies a newly obtained OpenRouter credential against GET /api/v1/key.
func (p *AuthProvider) Validate(ctx context.Context, rec *credentials.Record) error {
	if rec == nil {
		return errors.New("openrouter credential record is nil")
	}
	key := strings.TrimSpace(rec.APIKey)
	if key == "" {
		return errors.New("openrouter credential record missing API key")
	}
	baseURL := p.apiBaseURL
	if baseURL == DefaultBaseURL && strings.TrimSpace(rec.BaseURL) != "" {
		baseURL = strings.TrimSpace(rec.BaseURL)
	}
	c := NewClientWithOptions(key, ClientOptions{
		BaseURL:    baseURL,
		Model:      rec.Model,
		HTTPClient: p.httpClient,
		Logger:     p.logger,
	})
	discardLog := slog.New(slog.NewTextHandler(io.Discard, nil))
	var attempt int
	info, err := llmretry.Do(ctx, discardLog, func(retryCtx context.Context) (*KeyInfo, error) {
		attempt++
		keyInfo, checkErr := c.CheckKey(retryCtx)
		if checkErr != nil && p.logger != nil && llmretry.IsRetryable(checkErr) {
			var apiErr *llmerr.APIError
			if errors.As(checkErr, &apiErr) {
				p.logger.Warn("OpenRouter key check failed; retrying",
					"attempt", attempt,
					"status", apiErr.StatusCode,
					"retry_after", apiErr.RetryAfter,
				)
			} else {
				p.logger.Warn("OpenRouter key check failed; retrying",
					"attempt", attempt,
				)
			}
		}
		return keyInfo, checkErr
	})
	if err != nil {
		return err
	}
	if p.logger != nil {
		p.logger.Debug("validated OpenRouter credential",
			"is_free_tier", info.IsFreeTier,
			"model", strings.TrimSpace(rec.Model),
		)
	}
	return nil
}

func callbackURLWithState(redirectURI, state string) (string, error) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return "", fmt.Errorf("parse OpenRouter callback URI: %w", err)
	}
	q := u.Query()
	q.Set("state", state)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (p *AuthProvider) buildAuthorizeURL(callbackURL, challenge string) (string, error) {
	base, err := openRouterEndpointURL(p.authBaseURL, "")
	if err != nil {
		return "", err
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("parse OpenRouter auth URL: %w", err)
	}
	if u.User != nil {
		return "", errors.New("OpenRouter auth URL must not contain userinfo")
	}
	q := u.Query()
	q.Set("callback_url", callbackURL)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (p *AuthProvider) exchangeAuthorizationCode(ctx context.Context, code, codeVerifier, selectedModel string) (credentials.Record, error) {
	endpoint, err := openRouterEndpointURL(p.apiBaseURL, openRouterExchangePath)
	if err != nil {
		return credentials.Record{}, err
	}

	payload, err := json.Marshal(struct {
		Code                string `json:"code"`
		CodeVerifier        string `json:"code_verifier"`
		CodeChallengeMethod string `json:"code_challenge_method"`
	}{
		Code:                code,
		CodeVerifier:        codeVerifier,
		CodeChallengeMethod: "S256",
	})
	if err != nil {
		return credentials.Record{}, fmt.Errorf("marshal OpenRouter token exchange payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return credentials.Record{}, fmt.Errorf("create OpenRouter token exchange request: %w", httpsec.SanitizeTransportError(err))
	}
	req.Header.Set("Content-Type", "application/json")
	applyAttributionHeaders(req)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return credentials.Record{}, fmt.Errorf("OpenRouter code exchange failed: %w", httpsec.SanitizeTransportError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return credentials.Record{}, fmt.Errorf("read OpenRouter code exchange response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return credentials.Record{}, formatExchangeError(resp.StatusCode, resp.Header, body)
	}

	var parsed struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return credentials.Record{}, fmt.Errorf("parse OpenRouter code exchange response: %w", err)
	}
	apiKey := strings.TrimSpace(parsed.Key)
	if apiKey == "" {
		return credentials.Record{}, errors.New("OpenRouter code exchange succeeded but returned an empty API key — run 'itemize auth login openrouter' to retry")
	}

	return credentials.Record{
		Provider: credentials.ProviderOpenRouter,
		Kind:     credentials.KindOAuthPKCE,
		APIKey:   apiKey,
		BaseURL:  p.apiBaseURL,
		Model:    selectedModel,
	}, nil
}

func formatExchangeError(statusCode int, headers http.Header, body []byte) error {
	// Parse internally only to classify 403 hints; never echo upstream response
	// bodies or messages in auth errors so echoed codes/tokens cannot leak.
	parsedErr := parseOpenRouterAPIError(statusCode, headers, body)
	var hintSource string
	var apiErr *llmerr.APIError
	if errors.As(parsedErr, &apiErr) {
		hintSource = strings.ToLower(apiErr.Message + " " + apiErr.Code + " " + apiErr.Type + " " + apiErr.Body)
	}
	switch statusCode {
	case http.StatusBadRequest:
		return errors.New("OpenRouter code exchange rejected (expired/reused code or PKCE verifier mismatch, status 400) — run 'itemize auth login openrouter' to retry")
	case http.StatusForbidden:
		if isExpiredOrInvalidCodeExchange(hintSource) {
			return errors.New("OpenRouter code exchange rejected (expired or invalid authorization code, status 403) — run 'itemize auth login openrouter' to restart sign-in")
		}
		return errors.New("OpenRouter code exchange forbidden (session or account verification required on openrouter.ai, status 403) — verify your OpenRouter session and run 'itemize auth login openrouter'")
	default:
		return fmt.Errorf("OpenRouter code exchange failed (status %d) — run 'itemize auth login openrouter' to retry", statusCode)
	}
}

func isExpiredOrInvalidCodeExchange(lower string) bool {
	if strings.Contains(lower, "expired") || strings.Contains(lower, "verifier") || strings.Contains(lower, "reused") {
		return true
	}
	return strings.Contains(lower, "invalid") && strings.Contains(lower, "code")
}
