package openai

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
	"sync"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/adapters/clients/oauth"
	"github.com/eshaffer321/itemize/internal/application/auth"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
)

const (
	// DefaultSIWCAuthBaseURL is OpenAI's Sign in with ChatGPT OAuth origin.
	DefaultSIWCAuthBaseURL = "https://auth.openai.com"

	siwcAuthorizePath   = "/api/accounts/authorize"
	siwcTokenPath       = "/api/accounts/oauth/token"
	siwcDynamicClientID = "dynamic_agent_client"
	siwcResource        = "https://api.openai.com/v1"
	siwcScopeDirect     = "chatgpt.tokens.use.direct"
	siwcRequestedScopes = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"
	siwcAgentNameHint   = "itemize"
	siwcRefreshSkew     = 60 * time.Second
	siwcFallbackHint    = "run 'itemize init' (or 'itemize auth login openrouter', or set OPENAI_API_KEY with CATEGORIZER_PROVIDER=openai or unset)"
)

// SIWCRefreshState serializes ChatGPT SIWC token refreshes and retains an
// unpersisted rotated token across SIWCClient instances sharing a store.
type SIWCRefreshState struct {
	mu             sync.Mutex
	pendingRefresh *credentials.Record
	pendingOrigin  *credentials.Record
	pendingFromGen string
}

// SIWCOptions configures SIWCAuthProvider and SIWCClient for production and tests.
type SIWCOptions struct {
	AuthBaseURL      string
	APIBaseURL       string
	HostIDPath       string
	Store            credentials.Store
	RefreshState     *SIWCRefreshState
	Logger           *slog.Logger
	Now              func() time.Time
	HTTPClient       *http.Client
	StreamHTTPClient *http.Client
	Model            string
}

type siwcTokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	Scope            string `json:"scope"`
	TokenType        string `json:"token_type"`
	ClientID         string `json:"client_id"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// SIWCAuthProvider implements auth.AuthProvider for OpenAI Sign in with ChatGPT.
type SIWCAuthProvider struct {
	authBaseURL string
	apiBaseURL  string
	hostIDPath  string
	store       credentials.Store
	logger      *slog.Logger
	now         func() time.Time
	httpClient  *http.Client
}

var _ auth.AuthProvider = (*SIWCAuthProvider)(nil)

// NewSIWCAuthProvider creates a Sign in with ChatGPT auth.AuthProvider.
func NewSIWCAuthProvider(opts SIWCOptions) *SIWCAuthProvider {
	authBaseURL := strings.TrimRight(strings.TrimSpace(opts.AuthBaseURL), "/")
	if authBaseURL == "" {
		authBaseURL = DefaultSIWCAuthBaseURL
	}
	apiBaseURL := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBaseURL == "" {
		apiBaseURL = DefaultBaseURL
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	httpClient := httpsec.WrapSafeClient(opts.HTTPClient, 30*time.Second, "OpenAI", true)
	return &SIWCAuthProvider{
		authBaseURL: authBaseURL,
		apiBaseURL:  apiBaseURL,
		hostIDPath:  strings.TrimSpace(opts.HostIDPath),
		store:       opts.Store,
		logger:      opts.Logger,
		now:         nowFn,
		httpClient:  httpClient,
	}
}

// Name returns the canonical provider key ("chatgpt").
func (p *SIWCAuthProvider) Name() string {
	return credentials.ProviderChatGPT
}

// DisplayName returns the human-readable provider label.
func (p *SIWCAuthProvider) DisplayName() string {
	return "ChatGPT (Sign in with ChatGPT)"
}

// StartLogin initiates the 127.0.0.1 PKCE Sign in with ChatGPT authorization flow.
func (p *SIWCAuthProvider) StartLogin(ctx context.Context, opts auth.LoginOptions) (*auth.PendingFlow, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	hostID, err := credentials.LoadOrCreateHostID(p.hostIDPath)
	if err != nil {
		return nil, fmt.Errorf("load ChatGPT host ID: %w", err)
	}

	clientID := siwcDynamicClientID
	storedClientID := ""
	if p.store != nil {
		if existing, getErr := p.store.Get(ctx, credentials.ProviderChatGPT); getErr == nil && existing != nil {
			if trimmed := strings.TrimSpace(existing.ClientID); trimmed != "" {
				clientID = trimmed
				storedClientID = trimmed
			}
		}
	}

	pkce, err := oauth.GeneratePKCE()
	if err != nil {
		return nil, err
	}
	state, err := oauth.GenerateState()
	if err != nil {
		return nil, err
	}

	listener, err := oauth.StartLoopback(ctx, oauth.CallbackConfig{
		CallbackPath:        "/auth/callback",
		Timeout:             opts.Timeout,
		ExpectedState:       state,
		AllowStatelessError: true,
	})
	if err != nil {
		return nil, err
	}

	redirectURI := listener.RedirectURI()
	authURL, err := p.buildAuthorizeURL(clientID, redirectURI, pkce.Challenge, state, hostID)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}

	modelOverride := strings.TrimSpace(opts.Model)
	return &auth.PendingFlow{
		Provider:    credentials.ProviderChatGPT,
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
					if strings.EqualFold(oauthErr.Code, "access_denied") {
						return credentials.Record{}, fmt.Errorf("ChatGPT sign-in was declined or canceled (%s); %s", oauthErr.Error(), siwcFallbackHint)
					}
					return credentials.Record{}, fmt.Errorf("ChatGPT sign-in failed (%s); %s", oauthErr.Error(), siwcFallbackHint)
				}
				return credentials.Record{}, auth.WrapCallbackWaitError(waitCtx, waitErr)
			}

			issuedClientID := strings.TrimSpace(cb.ClientID)
			if issuedClientID == "" {
				issuedClientID = storedClientID
			}
			if issuedClientID == "" {
				return credentials.Record{}, errors.New("ChatGPT OAuth callback did not include an issued client_id")
			}

			return p.exchangeAuthorizationCode(waitCtx, issuedClientID, cb.Code, pkce.Verifier, redirectURI, modelOverride)
		},
	}, nil
}

func (p *SIWCAuthProvider) buildAuthorizeURL(clientID, redirectURI, challenge, state, hostID string) (string, error) {
	endpoint, err := siwcEndpointURL(p.authBaseURL, siwcAuthorizePath, false)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("parse SIWC authorize endpoint: %w", err)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	q.Set("agent_name_hint", siwcAgentNameHint)
	q.Set("ext_agent_host_id", hostID)
	q.Set("resource", siwcResource)
	q.Set("scope", siwcRequestedScopes)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (p *SIWCAuthProvider) exchangeAuthorizationCode(ctx context.Context, clientID, code, verifier, redirectURI, modelOverride string) (credentials.Record, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", clientID)
	form.Set("code", code)
	form.Set("code_verifier", verifier)
	form.Set("redirect_uri", redirectURI)
	form.Set("resource", siwcResource)

	tok, err := postSIWCTokenRequest(ctx, p.httpClient, p.authBaseURL, form)
	if err != nil {
		return credentials.Record{}, err
	}
	if strings.TrimSpace(tok.ClientID) != "" {
		clientID = strings.TrimSpace(tok.ClientID)
	}

	scopes := parseSpaceScopes(tok.Scope)
	if !hasScope(scopes, siwcScopeDirect) {
		return credentials.Record{}, fmt.Errorf(
			"ChatGPT subscription permission (%s) was not granted; identity-only tokens or ineligible plans cannot run inference — %s",
			siwcScopeDirect, siwcFallbackHint,
		)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return credentials.Record{}, errors.New("ChatGPT OAuth token response did not include an access_token")
	}

	now := p.now().UTC()
	var expiresAt time.Time
	if tok.ExpiresIn > 0 {
		expiresAt = now.Add(time.Duration(tok.ExpiresIn) * time.Second)
	}

	return credentials.Record{
		Provider:     credentials.ProviderChatGPT,
		Kind:         credentials.KindOAuthPKCE,
		AccessToken:  strings.TrimSpace(tok.AccessToken),
		RefreshToken: strings.TrimSpace(tok.RefreshToken),
		ClientID:     clientID,
		Scopes:       scopes,
		Model:        modelOverride,
		ExpiresAt:    expiresAt,
		UpdatedAt:    now,
	}, nil
}

// Validate verifies granted ChatGPT scopes and checks eligible models via GET /v1/models.
func (p *SIWCAuthProvider) Validate(ctx context.Context, rec *credentials.Record) error {
	if rec == nil {
		return errors.New("ChatGPT credential record is nil")
	}
	if strings.TrimSpace(rec.AccessToken) == "" {
		return errors.New("ChatGPT credential record is missing an access token")
	}
	if !hasScope(rec.Scopes, siwcScopeDirect) {
		return fmt.Errorf(
			"ChatGPT credential is missing required scope %q — %s",
			siwcScopeDirect, siwcFallbackHint,
		)
	}

	models, err := FetchSIWCModels(ctx, p.httpClient, p.apiBaseURL, rec.AccessToken)
	if err != nil {
		return enrichSIWCAPIError(err)
	}
	if len(models) == 0 {
		return fmt.Errorf("ChatGPT account returned zero eligible models for subscription inference; %s", siwcFallbackHint)
	}

	requested := strings.TrimSpace(rec.Model)
	if requested == "" {
		rec.Model = SelectDefaultSIWCModel(models)
		return nil
	}

	if canonical, ok := matchSIWCModelSlug(models, requested); ok {
		rec.Model = canonical
		return nil
	}
	return fmt.Errorf(
		"model %q is not available on your ChatGPT subscription (available: %s)",
		requested, strings.Join(siwcModelSlugs(models), ", "),
	)
}

// SIWCClient executes categorizer chat completions via Sign in with ChatGPT's
// streaming Responses API and handles automatic refresh-token rotation.
type SIWCClient struct {
	store            credentials.Store
	model            string
	authBaseURL      string
	apiBaseURL       string
	httpClient       *http.Client
	streamHTTPClient *http.Client
	logger           *slog.Logger
	now              func() time.Time
	refresh          *SIWCRefreshState
}

// NewSIWCClient constructs a Sign in with ChatGPT Responses API client backed by store.
func NewSIWCClient(opts SIWCOptions) *SIWCClient {
	authBaseURL := strings.TrimRight(strings.TrimSpace(opts.AuthBaseURL), "/")
	if authBaseURL == "" {
		authBaseURL = DefaultSIWCAuthBaseURL
	}
	apiBaseURL := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBaseURL == "" {
		apiBaseURL = DefaultBaseURL
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	httpClient := httpsec.WrapSafeClient(opts.HTTPClient, 30*time.Second, "OpenAI", true)
	streamBase := opts.StreamHTTPClient
	if streamBase == nil {
		streamBase = opts.HTTPClient
	}
	streamClient := httpsec.WrapSafeClient(streamBase, 120*time.Second, "OpenAI", true)
	refresh := opts.RefreshState
	if refresh == nil {
		refresh = &SIWCRefreshState{}
	}
	return &SIWCClient{
		store:            opts.Store,
		model:            strings.TrimSpace(opts.Model),
		authBaseURL:      authBaseURL,
		apiBaseURL:       apiBaseURL,
		httpClient:       httpClient,
		streamHTTPClient: streamClient,
		logger:           opts.Logger,
		now:              nowFn,
		refresh:          refresh,
	}
}

// Endpoint returns "" for the default OpenAI API endpoint, or the sanitized custom URL.
func (c *SIWCClient) Endpoint() string {
	if c == nil {
		return ""
	}
	u, err := url.Parse(c.apiBaseURL)
	if err == nil &&
		strings.EqualFold(u.Scheme, "https") &&
		strings.EqualFold(u.Host, "api.openai.com") &&
		strings.TrimRight(u.Path, "/") == "/v1" &&
		u.User == nil &&
		u.RawQuery == "" &&
		u.Fragment == "" {
		return ""
	}
	return httpsec.FormatEndpoint(c.apiBaseURL)
}

// CheckOffline validates local SIWC credentials and required scopes without network calls.
func (c *SIWCClient) CheckOffline() (string, error) {
	if c == nil || c.store == nil {
		return "", errors.New("ChatGPT client credential store is not configured")
	}
	rec, err := c.store.Get(context.Background(), credentials.ProviderChatGPT)
	if err != nil {
		if errors.Is(err, credentials.ErrNotFound) {
			return "", errors.New("ChatGPT credentials not found; run 'itemize auth login chatgpt'")
		}
		return "", fmt.Errorf("read ChatGPT credentials: %w", err)
	}
	if !rec.HasSecret() {
		return "", errors.New("ChatGPT credentials are empty; run 'itemize auth login chatgpt'")
	}
	if !hasScope(rec.Scopes, siwcScopeDirect) {
		return "", fmt.Errorf("ChatGPT credentials lack %s scope; run 'itemize auth login chatgpt'", siwcScopeDirect)
	}
	now := c.now().UTC()
	if strings.TrimSpace(rec.AccessToken) != "" && (rec.ExpiresAt.IsZero() || rec.ExpiresAt.After(now.Add(siwcRefreshSkew))) {
		return "ChatGPT subscription configured (offline)", nil
	}
	if strings.TrimSpace(rec.RefreshToken) != "" && strings.TrimSpace(rec.ClientID) != "" {
		return "ChatGPT subscription configured (token will refresh on use)", nil
	}
	return "", errors.New("ChatGPT session expired; run 'itemize auth login chatgpt'")
}

// HealthCheck refreshes expired tokens if needed and verifies GET /v1/models without spending inference tokens.
func (c *SIWCClient) HealthCheck(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	token, storedModel, err := c.validAccessToken(ctx, false, "")
	if err != nil {
		return err
	}

	models, err := FetchSIWCModels(ctx, c.httpClient, c.apiBaseURL, token)
	if err != nil && isUnauthorizedAPIError(err) {
		token, storedModel, err = c.validAccessToken(ctx, true, token)
		if err != nil {
			return err
		}
		models, err = FetchSIWCModels(ctx, c.httpClient, c.apiBaseURL, token)
	}
	if err != nil {
		return enrichSIWCAPIError(err)
	}
	if len(models) == 0 {
		return fmt.Errorf("ChatGPT account returned zero eligible models; %s", siwcFallbackHint)
	}

	effectiveModel := c.model
	if effectiveModel == "" {
		effectiveModel = strings.TrimSpace(storedModel)
	}
	if effectiveModel != "" {
		if _, ok := matchSIWCModelSlug(models, effectiveModel); !ok {
			return fmt.Errorf(
				"model %q is not available on your ChatGPT subscription (available: %s)",
				effectiveModel, strings.Join(siwcModelSlugs(models), ", "),
			)
		}
	}
	return nil
}

// CreateChatCompletion translates req to OpenAI's streaming Responses API (POST /v1/responses).
func (c *SIWCClient) CreateChatCompletion(ctx context.Context, req categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	token, storedModel, err := c.validAccessToken(ctx, false, "")
	if err != nil {
		return nil, err
	}

	fallbackModel := c.model
	if fallbackModel == "" {
		fallbackModel = strings.TrimSpace(storedModel)
	}
	payload, err := buildResponsesRequest(req, fallbackModel)
	if err != nil {
		return nil, err
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal responses request: %w", err)
	}

	text, statusCode, err := c.doResponsesRequest(ctx, token, bodyBytes)
	if err != nil && statusCode == http.StatusUnauthorized {
		refreshedToken, _, refreshErr := c.validAccessToken(ctx, true, token)
		if refreshErr != nil {
			return nil, refreshErr
		}
		text, _, err = c.doResponsesRequest(ctx, refreshedToken, bodyBytes)
	}
	if err != nil {
		return nil, enrichSIWCAPIError(err)
	}

	return &categorizer.ChatCompletionResponse{
		Choices: []categorizer.Choice{
			{
				Message: categorizer.Message{
					Role:    "assistant",
					Content: text,
				},
			},
		},
	}, nil
}

func (c *SIWCClient) doResponsesRequest(ctx context.Context, token string, bodyBytes []byte) (string, int, error) {
	endpoint, err := siwcEndpointURL(c.apiBaseURL, "/responses", token != "")
	if err != nil {
		return "", 0, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", 0, fmt.Errorf("failed to create responses request: %w", httpsec.SanitizeTransportError(err))
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.streamHTTPClient.Do(httpReq)
	if err != nil {
		return "", 0, fmt.Errorf("failed to make responses request: %w", httpsec.SanitizeTransportError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		errBody, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			return "", resp.StatusCode, fmt.Errorf("failed to read responses error body (status %d): %w", resp.StatusCode, readErr)
		}
		return "", resp.StatusCode, parseAPIError(resp.StatusCode, resp.Header, errBody)
	}

	text, err := parseResponsesSSE(resp.Body)
	if err != nil {
		return "", resp.StatusCode, err
	}
	return text, resp.StatusCode, nil
}

func (c *SIWCClient) validAccessToken(ctx context.Context, forceRefresh bool, rejectedToken string) (string, string, error) {
	if c == nil || c.store == nil {
		return "", "", errors.New("ChatGPT credential store is not configured")
	}

	rec, err := c.store.Get(ctx, credentials.ProviderChatGPT)
	if err != nil {
		if errors.Is(err, credentials.ErrNotFound) {
			return "", "", errors.New("ChatGPT credentials not found; run 'itemize auth login chatgpt'")
		}
		return "", "", fmt.Errorf("read ChatGPT credentials: %w", err)
	}
	if !hasScope(rec.Scopes, siwcScopeDirect) {
		return "", "", fmt.Errorf("ChatGPT credentials lack %s scope; run 'itemize auth login chatgpt'", siwcScopeDirect)
	}

	now := c.now().UTC()
	if !forceRefresh && strings.TrimSpace(rec.AccessToken) != "" && (rec.ExpiresAt.IsZero() || rec.ExpiresAt.After(now.Add(siwcRefreshSkew))) {
		return strings.TrimSpace(rec.AccessToken), strings.TrimSpace(rec.Model), nil
	}

	c.refresh.mu.Lock()
	defer c.refresh.mu.Unlock()

	// Re-read under lock so concurrent callers reuse an already-rotated token.
	latest, err := c.store.Get(ctx, credentials.ProviderChatGPT)
	if err != nil {
		if errors.Is(err, credentials.ErrNotFound) {
			c.refresh.pendingRefresh = nil
			c.refresh.pendingOrigin = nil
			c.refresh.pendingFromGen = ""
			return "", "", errors.New("ChatGPT credentials not found; run 'itemize auth login chatgpt'")
		}
		return "", "", fmt.Errorf("read ChatGPT credentials: %w", err)
	}

	// Retry persisting any rotated token that previously failed persistence
	// instead of exchanging the already-consumed refresh token again. The
	// token-identity check, latest-model merge, and write execute atomically
	// under the credential store lock so concurrent ActivateExisting edits
	// cannot be overwritten.
	if c.refresh.pendingRefresh != nil {
		var origin credentials.Record
		if c.refresh.pendingOrigin != nil {
			origin = *c.refresh.pendingOrigin
		}
		saved, setErr := c.persistRefreshedRecord(ctx, origin, *c.refresh.pendingRefresh, c.refresh.pendingFromGen)
		switch {
		case errors.Is(setErr, credentials.ErrNotFound):
			c.clearPendingRefreshLocked()
			return "", "", errors.New("ChatGPT credentials not found; run 'itemize auth login chatgpt'")
		case errors.Is(setErr, errSIWCTokenIdentityChanged):
			c.clearPendingRefreshLocked()
			reloaded, getErr := c.store.Get(ctx, credentials.ProviderChatGPT)
			if getErr != nil {
				if errors.Is(getErr, credentials.ErrNotFound) {
					return "", "", errors.New("ChatGPT credentials not found; run 'itemize auth login chatgpt'")
				}
				return "", "", fmt.Errorf("read ChatGPT credentials: %w", getErr)
			}
			latest = reloaded
		default:
			isCleanup := credentials.IsFallbackCleanupError(setErr)
			if setErr != nil && !isCleanup {
				return "", "", fmt.Errorf("persist refreshed ChatGPT credentials: %w", setErr)
			}
			if isCleanup && c.logger != nil {
				c.logger.Warn("persisted refreshed ChatGPT credentials with fallback cleanup warning", "error", setErr)
			}
			c.clearPendingRefreshLocked()
			reloaded, getErr := c.store.Get(ctx, credentials.ProviderChatGPT)
			if getErr != nil || reloaded == nil {
				if errors.Is(getErr, credentials.ErrNotFound) {
					return "", "", errors.New("ChatGPT credentials not found after persisting refresh; run 'itemize auth login chatgpt'")
				}
				if isCleanup {
					// saved holds the committed record; only return it if immediately usable;
					// never fall through to postSIWCTokenRequest with a stale baseGen.
					now = c.now().UTC()
					savedTok := strings.TrimSpace(saved.AccessToken)
					if hasScope(saved.Scopes, siwcScopeDirect) &&
						savedTok != "" &&
						(!forceRefresh || savedTok != strings.TrimSpace(rejectedToken)) &&
						(saved.ExpiresAt.IsZero() || saved.ExpiresAt.After(now.Add(siwcRefreshSkew))) {
						return savedTok, strings.TrimSpace(saved.Model), nil
					}
				}
				if getErr != nil {
					return "", "", fmt.Errorf("reload ChatGPT credentials after persisting refresh: %w", getErr)
				}
				return "", "", errors.New("ChatGPT credentials not found after persisting refresh; run 'itemize auth login chatgpt'")
			}
			latest = reloaded
		}
	}

	if !hasScope(latest.Scopes, siwcScopeDirect) {
		return "", "", fmt.Errorf("ChatGPT credentials lack %s scope; run 'itemize auth login chatgpt'", siwcScopeDirect)
	}

	now = c.now().UTC()
	if !forceRefresh && strings.TrimSpace(latest.AccessToken) != "" && (latest.ExpiresAt.IsZero() || latest.ExpiresAt.After(now.Add(siwcRefreshSkew))) {
		return strings.TrimSpace(latest.AccessToken), strings.TrimSpace(latest.Model), nil
	}
	if forceRefresh && strings.TrimSpace(latest.AccessToken) != "" && strings.TrimSpace(latest.AccessToken) != strings.TrimSpace(rejectedToken) {
		if latest.ExpiresAt.IsZero() || latest.ExpiresAt.After(now.Add(siwcRefreshSkew)) {
			return strings.TrimSpace(latest.AccessToken), strings.TrimSpace(latest.Model), nil
		}
	}

	baseGen := siwcRecordGen(latest)
	refreshToken := strings.TrimSpace(latest.RefreshToken)
	clientID := strings.TrimSpace(latest.ClientID)
	if refreshToken == "" || clientID == "" {
		return "", "", errors.New("ChatGPT session cannot be refreshed; run 'itemize auth login chatgpt'")
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", clientID)
	form.Set("resource", siwcResource)

	tok, err := postSIWCTokenRequest(ctx, c.httpClient, c.authBaseURL, form)
	if err != nil {
		return "", "", err
	}

	newAccess := strings.TrimSpace(tok.AccessToken)
	if newAccess == "" {
		return "", "", errors.New("ChatGPT token refresh did not return an access_token; run 'itemize auth login chatgpt'")
	}

	updated := *latest
	updated.Provider = credentials.ProviderChatGPT
	updated.Kind = credentials.KindOAuthPKCE
	updated.AccessToken = newAccess
	if rotated := strings.TrimSpace(tok.RefreshToken); rotated != "" {
		updated.RefreshToken = rotated
	}
	if trimmedClient := strings.TrimSpace(tok.ClientID); trimmedClient != "" {
		updated.ClientID = trimmedClient
	}
	if parsedScopes := parseSpaceScopes(tok.Scope); len(parsedScopes) > 0 {
		updated.Scopes = parsedScopes
	}
	if tok.ExpiresIn > 0 {
		updated.ExpiresAt = now.Add(time.Duration(tok.ExpiresIn) * time.Second)
	} else {
		updated.ExpiresAt = time.Time{}
	}
	updated.UpdatedAt = now

	if !hasScope(updated.Scopes, siwcScopeDirect) {
		return "", "", fmt.Errorf("ChatGPT refreshed token lacks %s scope; run 'itemize auth login chatgpt'", siwcScopeDirect)
	}

	// Atomically verify token identity, merge any concurrent metadata-only
	// Model update (e.g. from ActivateExisting), and persist rotated tokens
	// under the credential store lock so neither concurrent logout/re-login
	// nor concurrent model switches can be overwritten.
	persisted, err := c.persistRefreshedRecord(ctx, *latest, updated, baseGen)
	if err != nil {
		switch {
		case errors.Is(err, credentials.ErrNotFound):
			return "", "", errors.New("ChatGPT session was removed during token refresh; run 'itemize auth login chatgpt'")
		case errors.Is(err, errSIWCTokenIdentityChanged):
			return "", "", err
		case credentials.IsFallbackCleanupError(err):
			if c.logger != nil {
				c.logger.Warn("persisted refreshed ChatGPT credentials with fallback cleanup warning", "error", err)
			}
		default:
			copyRec := updated
			originCopy := *latest
			c.refresh.pendingRefresh = &copyRec
			c.refresh.pendingOrigin = &originCopy
			c.refresh.pendingFromGen = baseGen
			return "", "", fmt.Errorf("persist refreshed ChatGPT credentials: %w", err)
		}
	}
	if c.logger != nil {
		c.logger.Debug("refreshed ChatGPT SIWC access token", "expires_at", persisted.ExpiresAt)
	}

	return persisted.AccessToken, strings.TrimSpace(persisted.Model), nil
}

var errSIWCTokenIdentityChanged = errors.New("ChatGPT credentials changed during token refresh; please retry")

func (c *SIWCClient) clearPendingRefreshLocked() {
	c.refresh.pendingRefresh = nil
	c.refresh.pendingOrigin = nil
	c.refresh.pendingFromGen = ""
}

func (c *SIWCClient) persistRefreshedRecord(ctx context.Context, origin, rotated credentials.Record, baseGen string) (credentials.Record, error) {
	return c.store.UpdateExisting(ctx, credentials.ProviderChatGPT, func(current credentials.Record) (credentials.Record, error) {
		genMatches := baseGen != "" && siwcRecordGen(&current) == baseGen
		if !genMatches && !siwcSameTokenIdentity(&current, &origin) {
			return credentials.Record{}, errSIWCTokenIdentityChanged
		}
		merged := rotated
		merged.Provider = credentials.ProviderChatGPT
		merged.Kind = credentials.KindOAuthPKCE
		merged.Model = current.Model
		return merged, nil
	})
}

func siwcSameTokenIdentity(a, b *credentials.Record) bool {
	if a == nil || b == nil {
		return false
	}
	return a.Kind == credentials.KindOAuthPKCE &&
		strings.TrimSpace(a.ClientID) == strings.TrimSpace(b.ClientID) &&
		strings.TrimSpace(a.RefreshToken) == strings.TrimSpace(b.RefreshToken) &&
		strings.TrimSpace(a.AccessToken) == strings.TrimSpace(b.AccessToken)
}

func siwcRecordGen(rec *credentials.Record) string {
	if rec == nil {
		return ""
	}
	if id := strings.TrimSpace(rec.WriteID); id != "" {
		return "id:" + id
	}
	return fmt.Sprintf("%s|%s|%s|%d",
		strings.TrimSpace(rec.ClientID),
		strings.TrimSpace(rec.RefreshToken),
		strings.TrimSpace(rec.AccessToken),
		rec.WriteSeq,
	)
}

func postSIWCTokenRequest(ctx context.Context, httpClient *http.Client, authBaseURL string, form url.Values) (siwcTokenResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	httpClient = httpsec.WrapSafeClient(httpClient, 30*time.Second, "OpenAI", true)
	endpoint, err := siwcEndpointURL(authBaseURL, siwcTokenPath, true)
	if err != nil {
		return siwcTokenResponse{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return siwcTokenResponse{}, fmt.Errorf("create ChatGPT token request: %w", httpsec.SanitizeTransportError(err))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return siwcTokenResponse{}, fmt.Errorf("ChatGPT token request failed: %w", httpsec.SanitizeTransportError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return siwcTokenResponse{}, fmt.Errorf("read ChatGPT token response: %w", err)
	}

	var parsed siwcTokenResponse
	_ = json.Unmarshal(body, &parsed)

	if resp.StatusCode != http.StatusOK {
		oauthCode := strings.ToLower(strings.TrimSpace(parsed.Error))
		oauthDesc := strings.TrimSpace(parsed.ErrorDescription)
		if oauthCode == "invalid_grant" || oauthCode == "invalid_client" ||
			resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			msg := oauthDesc
			if msg == "" {
				msg = oauthCode
			}
			if msg == "" {
				if apiErr := parseAPIError(resp.StatusCode, resp.Header, body); apiErr != nil {
					msg = apiErr.Error()
				}
			}
			return siwcTokenResponse{}, fmt.Errorf("ChatGPT OAuth session is invalid or expired (%s); run 'itemize auth login chatgpt' (or %s)", msg, siwcFallbackHint)
		}
		return siwcTokenResponse{}, parseAPIError(resp.StatusCode, resp.Header, body)
	}

	return parsed, nil
}

func enrichSIWCAPIError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *llmerr.APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	lowerMsg := strings.ToLower(apiErr.Message + " " + apiErr.Code + " " + apiErr.Type)
	if apiErr.StatusCode == http.StatusTooManyRequests && strings.Contains(lowerMsg, "subscription_sharing_usage_limit_exceeded") {
		if apiErr.IsRetryable() {
			apiErr.Code = "subscription_sharing_usage_limit_exceeded"
		}
		return fmt.Errorf("%w (ChatGPT subscription usage limit reached; %s)", err, siwcFallbackHint)
	}
	if apiErr.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w (ChatGPT subscription access denied or ineligible plan/workspace; %s)", err, siwcFallbackHint)
	}
	return err
}

func isUnauthorizedAPIError(err error) bool {
	var apiErr *llmerr.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnauthorized
}

func parseSpaceScopes(raw string) []string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return nil
	}
	out := make([]string, 0, len(fields))
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

func hasScope(scopes []string, target string) bool {
	for _, s := range scopes {
		if strings.EqualFold(strings.TrimSpace(s), target) {
			return true
		}
	}
	return false
}

func matchSIWCModelSlug(models []SIWCModel, candidate string) (string, bool) {
	trimmed := strings.TrimSpace(candidate)
	for _, m := range models {
		if strings.EqualFold(strings.TrimSpace(m.Slug), trimmed) {
			return strings.TrimSpace(m.Slug), true
		}
	}
	return "", false
}

func siwcModelSlugs(models []SIWCModel) []string {
	slugs := make([]string, 0, len(models))
	for _, m := range models {
		if s := strings.TrimSpace(m.Slug); s != "" {
			slugs = append(slugs, s)
		}
	}
	return slugs
}
