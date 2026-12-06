// Package openrouter implements OpenRouter's zero-registration OAuth PKCE
// login flow and OpenAI-compatible chat inference client.
package openrouter

import (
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

	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	openaiclient "github.com/eshaffer321/itemize/internal/adapters/clients/openai"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

const (
	// DefaultBaseURL is the default OpenRouter OpenAI-compatible API endpoint.
	DefaultBaseURL = "https://openrouter.ai/api/v1"
	// DefaultAuthURL is the OpenRouter OAuth PKCE authorization page.
	DefaultAuthURL = "https://openrouter.ai/auth"
	// DefaultModel is OpenRouter's zero-cost free model router.
	DefaultModel = "openrouter/free"
	// AppReferer is sent via HTTP-Referer for OpenRouter app attribution.
	AppReferer = "https://github.com/eshaffer321/itemize"
	// AppTitle is sent via X-OpenRouter-Title / X-Title for OpenRouter app attribution.
	AppTitle = "itemize"

	defaultKeyCheckTimeout = 30 * time.Second
	defaultChatTimeout     = 120 * time.Second
	maxResponseBytes       = 1 << 20
	creditsURL             = "https://openrouter.ai/settings/credits"
)

// ClientOptions configures an OpenRouter Client for production and test use.
// HTTPClient, when supplied, is wrapped with OpenRouter's redirect safety policy
// and applied to both key checks (CheckKey/HealthCheck) and chat inference.
type ClientOptions struct {
	BaseURL    string
	Model      string
	HTTPClient *http.Client
	Logger     *slog.Logger
}

// FreeModelDailyRequests summarizes OpenRouter's daily free-model request quota.
type FreeModelDailyRequests struct {
	Limit     int `json:"limit"`
	Remaining int `json:"remaining"`
	Used      int `json:"used"`
}

// KeyInfo describes the metadata returned by GET /api/v1/key.
type KeyInfo struct {
	Label                  string                  `json:"label"`
	IsFreeTier             bool                    `json:"is_free_tier"`
	Limit                  *float64                `json:"limit"`
	LimitRemaining         *float64                `json:"limit_remaining"`
	Usage                  float64                 `json:"usage"`
	FreeModelDailyRequests *FreeModelDailyRequests `json:"free_model_daily_requests,omitempty"`
}

// Client wraps an OpenAI-compatible client configured for OpenRouter and adds
// zero-token key diagnostics and OpenRouter-specific error guidance.
type Client struct {
	apiKey         string
	baseURL        string
	model          string
	openaiClient   *openaiclient.Client
	httpClient     *http.Client
	chatHTTPClient *http.Client
	logger         *slog.Logger

	mu          sync.RWMutex
	lastKeyInfo *KeyInfo
}

// NewClient creates an OpenRouter client targeting DefaultBaseURL.
func NewClient(apiKey string) *Client {
	return NewClientWithOptions(apiKey, ClientOptions{})
}

// NewClientWithOptions creates an OpenRouter client with optional overrides.
func NewClientWithOptions(apiKey string, opts ClientOptions) *Client {
	trimmedKey := strings.TrimSpace(apiKey)
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = DefaultModel
	}
	keyHTTPClient := wrapSafeHTTPClient(opts.HTTPClient, trimmedKey != "", defaultKeyCheckTimeout)
	chatHTTPClient := wrapSafeHTTPClient(opts.HTTPClient, trimmedKey != "", defaultChatTimeout)
	oa := openaiclient.NewClientWithBaseURL(trimmedKey, baseURL).WithHeaders(attributionHeaders())
	oa.SetHTTPClient(chatHTTPClient)
	return &Client{
		apiKey:         trimmedKey,
		baseURL:        baseURL,
		model:          model,
		openaiClient:   oa,
		httpClient:     keyHTTPClient,
		chatHTTPClient: chatHTTPClient,
		logger:         opts.Logger,
	}
}

func attributionHeaders() http.Header {
	h := make(http.Header)
	h.Set("HTTP-Referer", AppReferer)
	h.Set("X-OpenRouter-Title", AppTitle)
	h.Set("X-Title", AppTitle)
	return h
}

func applyAttributionHeaders(req *http.Request) {
	if req == nil {
		return
	}
	req.Header.Set("HTTP-Referer", AppReferer)
	req.Header.Set("X-OpenRouter-Title", AppTitle)
	req.Header.Set("X-Title", AppTitle)
}

func wrapSafeHTTPClient(supplied *http.Client, credentialed bool, timeout time.Duration) *http.Client {
	if supplied == nil {
		return newSafeHTTPClient(credentialed, timeout)
	}
	copied := *supplied
	origCheck := supplied.CheckRedirect
	copied.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := enforceSafeRedirect(credentialed, req, via); err != nil {
			return err
		}
		if origCheck != nil {
			return origCheck(req, via)
		}
		return nil
	}
	return &copied
}

func newSafeHTTPClient(credentialed bool, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return enforceSafeRedirect(credentialed, req, via)
		},
	}
}

func enforceSafeRedirect(credentialed bool, req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	req.Header.Del("Referer")
	if len(via) > 0 {
		hasCreds := credentialed || hasRequestCredentials(via[0], req)
		if strings.EqualFold(via[len(via)-1].URL.Scheme, "https") &&
			!strings.EqualFold(req.URL.Scheme, "https") {
			if hasCreds {
				return errors.New("refusing to redirect credential-bearing OpenRouter request from https to non-https")
			}
			return errors.New("refusing to redirect OpenRouter request from https to non-https")
		}
		if hasCreds && !sameOrigin(via[0].URL, req.URL) {
			return errors.New("refusing to redirect credential-bearing OpenRouter request to a different origin")
		}
	}
	return nil
}

func hasRequestCredentials(initial, next *http.Request) bool {
	for _, r := range []*http.Request{initial, next} {
		if r == nil {
			continue
		}
		if (r.URL != nil && r.URL.User != nil) || r.Header.Get("Authorization") != "" {
			return true
		}
	}
	return false
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		normalizedPort(a) == normalizedPort(b)
}

func normalizedPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

// BaseURL returns the normalized base URL targeted by this client.
func (c *Client) BaseURL() string {
	if c == nil {
		return ""
	}
	return c.baseURL
}

// IsDefaultEndpoint reports whether this client targets OpenRouter's default API endpoint.
func (c *Client) IsDefaultEndpoint() bool {
	if c == nil {
		return false
	}
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, "https") &&
		strings.EqualFold(u.Host, "openrouter.ai") &&
		strings.TrimRight(u.Path, "/") == "/api/v1" &&
		u.User == nil &&
		u.RawQuery == "" &&
		u.Fragment == ""
}

// Endpoint returns the sanitized custom endpoint URL, or "" when targeting the default OpenRouter endpoint.
func (c *Client) Endpoint() string {
	if c == nil || c.IsDefaultEndpoint() {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(c.baseURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	cleaned := url.URL{
		Scheme: strings.ToLower(u.Scheme),
		Host:   u.Host,
		Path:   strings.TrimRight(u.Path, "/"),
	}
	return cleaned.String()
}

// CheckOffline verifies local OpenRouter configuration without making network requests.
func (c *Client) CheckOffline() (string, error) {
	if c == nil {
		return "", errors.New("OpenRouter client is nil")
	}
	if c.apiKey == "" {
		return "", errors.New("OpenRouter API key is not set — run 'itemize auth login openrouter' or set OPENROUTER_API_KEY")
	}
	return "key configured (offline)", nil
}

// IsFreeModel reports whether model is OpenRouter's free router or a ":free" model variant.
func IsFreeModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return m == "" || m == DefaultModel || strings.HasSuffix(m, ":free")
}

// CheckKey queries GET /api/v1/key (zero tokens) to validate the API key and
// retrieve free-tier and credit limit metadata.
func (c *Client) CheckKey(ctx context.Context) (*KeyInfo, error) {
	if c == nil {
		return nil, errors.New("OpenRouter client is nil")
	}
	if c.apiKey == "" {
		return nil, errors.New("OpenRouter API key is not set — run 'itemize auth login openrouter' or set OPENROUTER_API_KEY")
	}
	endpoint, err := secureEndpointURL(c.baseURL, "/key", true)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create OpenRouter key check request: %w", sanitizeTransportError(err))
	}
	applyAttributionHeaders(req)
	req.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to check OpenRouter key: %w", sanitizeTransportError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to read OpenRouter key response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, translateKeyCheckError(parseOpenRouterAPIError(resp.StatusCode, resp.Header, body))
	}

	var payload struct {
		Data *KeyInfo `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("failed to parse OpenRouter key response: %w", err)
	}
	if payload.Data == nil {
		return nil, errors.New("OpenRouter /key response omitted data object")
	}

	if c.logger != nil {
		c.logger.Debug("verified OpenRouter API key",
			"is_free_tier", payload.Data.IsFreeTier,
			"has_limit", payload.Data.Limit != nil,
		)
	}
	return payload.Data, nil
}

// HealthCheck verifies OpenRouter API key validity via the zero-token GET /api/v1/key endpoint.
func (c *Client) HealthCheck(ctx context.Context) error {
	info, err := c.CheckKey(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.lastKeyInfo = info
	c.mu.Unlock()
	return nil
}

// OnlineDetail returns a concise tier summary from the most recent HealthCheck.
func (c *Client) OnlineDetail() string {
	if c == nil {
		return ""
	}
	c.mu.RLock()
	info := c.lastKeyInfo
	c.mu.RUnlock()
	if info == nil {
		return ""
	}
	if info.IsFreeTier {
		if info.FreeModelDailyRequests != nil && info.FreeModelDailyRequests.Limit > 0 {
			return fmt.Sprintf(
				"free tier (%d/%d free reqs left today; paid models require credits)",
				info.FreeModelDailyRequests.Remaining,
				info.FreeModelDailyRequests.Limit,
			)
		}
		return "free tier (20 RPM / 50 RPD on openrouter/free; paid models require credits)"
	}
	var parts []string
	if info.LimitRemaining != nil {
		parts = append(parts, fmt.Sprintf("$%.2f key limit remaining", *info.LimitRemaining))
	}
	if IsFreeModel(c.model) && info.FreeModelDailyRequests != nil && info.FreeModelDailyRequests.Limit > 0 {
		parts = append(parts, fmt.Sprintf("%d/%d free reqs left today", info.FreeModelDailyRequests.Remaining, info.FreeModelDailyRequests.Limit))
	}
	if len(parts) > 0 {
		return fmt.Sprintf("key valid (%s)", strings.Join(parts, "; "))
	}
	return "key valid (purchased-credit account)"
}

// OnlineWarnings returns non-fatal diagnostic warnings from the most recent HealthCheck.
func (c *Client) OnlineWarnings() []string {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	info := c.lastKeyInfo
	c.mu.RUnlock()
	if info == nil {
		return nil
	}
	var warnings []string
	if info.IsFreeTier && !IsFreeModel(c.model) {
		warnings = append(warnings, fmt.Sprintf(
			"model %q is a paid model, but this OpenRouter account is on the free tier — add credits at %s or switch to %q",
			c.model, creditsURL, DefaultModel,
		))
	}
	if info.LimitRemaining != nil && *info.LimitRemaining <= 0 {
		warnings = append(warnings, fmt.Sprintf(
			"OpenRouter key spending limit remaining is $0.00 — increase the key limit or switch to %q",
			DefaultModel,
		))
	}
	return warnings
}

// CreateChatCompletion sends a chat completion request to OpenRouter via the
// shared OpenAI adapter and enriches OpenRouter-specific errors (402, 429, 401).
func (c *Client) CreateChatCompletion(ctx context.Context, request categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
	if c == nil || c.openaiClient == nil {
		return nil, errors.New("OpenRouter client is nil")
	}
	if strings.TrimSpace(request.Model) == "" {
		request.Model = c.model
	}
	resp, err := c.openaiClient.CreateChatCompletion(ctx, request)
	if err != nil {
		return nil, translateChatError(err, request.Model)
	}
	return resp, nil
}

func translateKeyCheckError(err error) error {
	var apiErr *llmerr.APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	out := *apiErr
	out.Provider = "OpenRouter"
	if out.StatusCode == http.StatusUnauthorized || out.StatusCode == http.StatusForbidden {
		base := strings.TrimSpace(out.Message)
		if base == "" {
			base = strings.TrimSpace(out.Body)
		}
		if base == "" {
			base = http.StatusText(out.StatusCode)
		}
		out.Message = fmt.Sprintf("%s — run 'itemize auth login openrouter' or verify OPENROUTER_API_KEY", base)
		out.Body = ""
	}
	return &out
}

func translateChatError(err error, model string) error {
	var apiErr *llmerr.APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	out := *apiErr
	out.Provider = "OpenRouter"
	rawMsg := strings.TrimSpace(out.Message)
	if rawMsg == "" {
		rawMsg = strings.TrimSpace(out.Body)
	}

	switch out.StatusCode {
	case http.StatusUnauthorized:
		if rawMsg == "" {
			rawMsg = "invalid or revoked API key"
		}
		out.Message = fmt.Sprintf("%s — run 'itemize auth login openrouter' or verify OPENROUTER_API_KEY", rawMsg)
		out.Body = ""
	case http.StatusPaymentRequired:
		if strings.EqualFold(strings.TrimSpace(out.Reason), "in_flight_budget_exhausted") {
			waitHint := "wait for Retry-After and retry"
			if out.RetryAfter > 0 {
				waitHint = fmt.Sprintf("wait %s (Retry-After) and retry", out.RetryAfter)
			}
			if rawMsg != "" {
				out.Message = fmt.Sprintf("%s — temporary OpenRouter in-flight budget limit reached; %s", rawMsg, waitHint)
			} else {
				out.Message = fmt.Sprintf("temporary OpenRouter in-flight budget limit reached — %s", waitHint)
			}
			out.Body = ""
			return &out
		}
		if strings.Contains(strings.ToLower(rawMsg+" "+out.Type+" "+out.Code+" "+out.Reason), "openrouter_key_limit") {
			if rawMsg == "" {
				rawMsg = "OpenRouter API key spending limit reached"
			}
			out.Message = fmt.Sprintf("%s — raise the API key spending cap or wait for it to reset on OpenRouter, or switch to %q", rawMsg, DefaultModel)
			out.Body = ""
			return &out
		}
		modelLabel := strings.TrimSpace(model)
		if modelLabel == "" {
			modelLabel = "configured model"
		}
		if rawMsg != "" {
			out.Message = fmt.Sprintf("%s — %q requires OpenRouter credits (%s); for zero-cost usage without a card, set OPENROUTER_MODEL=%s or run 'itemize auth login openrouter -model %s'",
				rawMsg, modelLabel, creditsURL, DefaultModel, DefaultModel)
		} else {
			out.Message = fmt.Sprintf("OpenRouter credits required for %q (%s); for zero-cost usage without a card, set OPENROUTER_MODEL=%s or run 'itemize auth login openrouter -model %s'",
				modelLabel, creditsURL, DefaultModel, DefaultModel)
		}
		out.Body = ""
	case http.StatusTooManyRequests:
		combined := strings.ToLower(rawMsg + " " + out.Code + " " + out.Type)
		if isOpenRouterDailyCap(combined) {
			out.Code = "daily_limit_exceeded"
			if rawMsg == "" {
				rawMsg = "free model daily request limit reached"
			}
			out.Message = fmt.Sprintf("%s (free tier allows 50 RPD with <$10 lifetime credits, or 1,000 RPD after purchasing >=$10 in credits at %s)", rawMsg, creditsURL)
			out.Body = ""
		} else if strings.Contains(combined, "free-models-per-min") || strings.Contains(combined, "free-models") {
			if rawMsg == "" {
				rawMsg = "free-tier rate limit reached"
			}
			out.Message = fmt.Sprintf("%s (free tier: 20 RPM / 50 RPD on %s)", rawMsg, DefaultModel)
			out.Body = ""
		}
	}
	return &out
}

func isOpenRouterDailyCap(lower string) bool {
	return strings.Contains(lower, "free-models-per-day") ||
		strings.Contains(lower, "daily limit") ||
		strings.Contains(lower, "daily_limit_exceeded") ||
		strings.Contains(lower, "requests per day") ||
		strings.Contains(lower, "per-day")
}

func parseOpenRouterAPIError(statusCode int, headers http.Header, body []byte) error {
	apiErr := &llmerr.APIError{
		Provider:   "OpenRouter",
		StatusCode: statusCode,
		RetryAfter: llmerr.ParseRetryAfter(headers.Get("Retry-After"), time.Now()),
	}
	var errorResp struct {
		Error struct {
			Message string          `json:"message"`
			Type    string          `json:"type"`
			Code    json.RawMessage `json:"code"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &errorResp); err == nil {
		if trimmed := strings.TrimSpace(errorResp.Error.Message); trimmed != "" {
			apiErr.Message = trimmed
			apiErr.Type = strings.TrimSpace(errorResp.Error.Type)
			apiErr.Code = parseJSONCode(errorResp.Error.Code)
			return apiErr
		}
		if trimmed := strings.TrimSpace(errorResp.Message); trimmed != "" {
			apiErr.Message = trimmed
			return apiErr
		}
	}
	apiErr.Body = strings.TrimSpace(string(body))
	return apiErr
}

func parseJSONCode(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return strings.TrimSpace(asString)
	}
	return trimmed
}

func secureEndpointURL(baseURL, suffix string, hasSecret bool) (string, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || (strings.ToLower(u.Scheme) != "http" && strings.ToLower(u.Scheme) != "https") || u.Host == "" {
		return "", errors.New("invalid OpenRouter base URL: must be an http:// or https:// URL with a host")
	}
	if strings.EqualFold(u.Scheme, "http") && !openaiclient.IsLoopbackHost(u.Hostname()) {
		if hasSecret {
			return "", errors.New("refusing to send OpenRouter credentials over unencrypted http:// — use https://")
		}
		if u.User != nil || u.RawQuery != "" {
			return "", errors.New("refusing to send credentials or query parameters over unencrypted http:// — use https://")
		}
	}
	escapedBase := strings.TrimRight(u.EscapedPath(), "/")
	u.RawPath = escapedBase + suffix
	u.Path = strings.TrimRight(u.Path, "/") + suffix
	u.Fragment = ""
	return u.String(), nil
}

func sanitizeTransportError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.URL != "" {
		inner := urlErr.Err
		if inner != nil && strings.Contains(strings.ToLower(inner.Error()), "location header") {
			inner = errors.New("invalid redirect Location header")
		}
		if parsed, parseErr := url.Parse(urlErr.URL); parseErr == nil {
			cleaned := url.URL{
				Scheme: parsed.Scheme,
				Host:   parsed.Host,
				Path:   parsed.Path,
			}
			return &url.Error{
				Op:  urlErr.Op,
				URL: cleaned.String(),
				Err: inner,
			}
		}
		return &url.Error{
			Op:  urlErr.Op,
			URL: "<redacted>",
			Err: inner,
		}
	}
	return err
}
