// Package openai contains the OpenAI HTTP adapter implementing categorizer.ChatClient.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

// DefaultBaseURL is the default OpenAI API endpoint.
const DefaultBaseURL = "https://api.openai.com/v1"

// Client is the HTTP-backed OpenAI (or OpenAI-compatible) implementation of categorizer.ChatClient.
type Client struct {
	apiKey     string
	httpClient *http.Client
	baseURL    string
	headers    http.Header
	provider   string
}

// NewClient creates a new OpenAI client targeting DefaultBaseURL.
func NewClient(apiKey string) *Client {
	return NewClientWithBaseURL(apiKey, DefaultBaseURL)
}

// NewClientWithBaseURL creates an OpenAI client targeting baseURL (falling back to DefaultBaseURL when empty).
func NewClientWithBaseURL(apiKey, baseURL string) *Client {
	trimmedURL := strings.TrimSpace(baseURL)
	if trimmedURL == "" {
		trimmedURL = DefaultBaseURL
	}
	trimmedKey := strings.TrimSpace(apiKey)
	return &Client{
		apiKey:     trimmedKey,
		baseURL:    strings.TrimRight(trimmedURL, "/"),
		httpClient: newHTTPClient(trimmedKey, 30*time.Second),
	}
}

// SetHTTPClient replaces the underlying HTTP client when httpClient is non-nil.
func (c *Client) SetHTTPClient(httpClient *http.Client) {
	if c == nil || httpClient == nil {
		return
	}
	c.httpClient = httpClient
}

// SetTimeout updates the underlying HTTP client timeout while preserving any
// existing HTTP client configuration (such as a custom Transport or
// CheckRedirect callback) and ensuring the adapter's credential-redirect guard
// runs before any caller callback. Non-positive timeouts are ignored.
func (c *Client) SetTimeout(timeout time.Duration) {
	if c == nil || timeout <= 0 {
		return
	}
	if c.httpClient == nil {
		c.httpClient = newHTTPClient(c.apiKey, timeout)
		return
	}
	copied := *c.httpClient
	copied.Timeout = timeout
	origCheck := copied.CheckRedirect
	apiKey := c.apiKey
	copied.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := checkSafeRedirect(apiKey, req, via); err != nil {
			return err
		}
		if origCheck != nil {
			return origCheck(req, via)
		}
		return nil
	}
	c.httpClient = &copied
}

// WithTimeout updates the underlying HTTP client timeout while preserving the
// client's redirect safety policy and returns c.
func (c *Client) WithTimeout(timeout time.Duration) *Client {
	c.SetTimeout(timeout)
	return c
}

// HTTPTimeout returns the timeout configured on the underlying HTTP client.
func (c *Client) HTTPTimeout() time.Duration {
	if c == nil || c.httpClient == nil {
		return 0
	}
	return c.httpClient.Timeout
}

// WithProvider sets the provider label used in parsed API error messages and returns c.
func (c *Client) WithProvider(name string) *Client {
	if c == nil {
		return nil
	}
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		c.provider = trimmed
	}
	return c
}

func (c *Client) providerName() string {
	if c != nil && strings.TrimSpace(c.provider) != "" {
		return c.provider
	}
	return "OpenAI"
}

// SetHeader attaches an optional extra HTTP header sent on every API request.
// Empty keys/values are ignored and Authorization/Content-Type cannot be overridden.
func (c *Client) SetHeader(key, value string) {
	if c == nil {
		return
	}
	k := strings.TrimSpace(key)
	v := strings.TrimSpace(value)
	if k == "" || v == "" {
		return
	}
	if c.headers == nil {
		c.headers = make(http.Header)
	}
	c.headers.Set(k, v)
}

// WithHeaders merges optional extra HTTP headers onto the client and returns c.
func (c *Client) WithHeaders(headers http.Header) *Client {
	if c == nil {
		return nil
	}
	for k, vals := range headers {
		trimmedKey := strings.TrimSpace(k)
		if trimmedKey == "" {
			continue
		}
		for _, v := range vals {
			trimmedVal := strings.TrimSpace(v)
			if trimmedVal == "" {
				continue
			}
			if c.headers == nil {
				c.headers = make(http.Header)
			}
			c.headers.Set(trimmedKey, trimmedVal)
		}
	}
	return c
}

func (c *Client) applyExtraHeaders(req *http.Request) {
	if c == nil || req == nil || len(c.headers) == 0 {
		return
	}
	for k, vals := range c.headers {
		if strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "Content-Type") {
			continue
		}
		for _, v := range vals {
			req.Header.Set(k, v)
		}
	}
}

func newHTTPClient(apiKey string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return checkSafeRedirect(apiKey, req, via)
		},
	}
}

func checkSafeRedirect(apiKey string, req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	// Never forward Referer on redirects so query params on a custom
	// OPENAI_BASE_URL cannot leak to another origin.
	req.Header.Del("Referer")
	if len(via) > 0 {
		credentialed := apiKey != "" || hasRequestCredentials(via[0], req)
		if strings.EqualFold(via[len(via)-1].URL.Scheme, "https") &&
			!strings.EqualFold(req.URL.Scheme, "https") {
			if credentialed {
				return errors.New("refusing to redirect credential-bearing OpenAI request from https to non-https")
			}
			return errors.New("refusing to redirect OpenAI request from https to non-https")
		}
		if credentialed && !sameOrigin(via[0].URL, req.URL) {
			return errors.New("refusing to redirect credential-bearing OpenAI request to a different origin")
		}
	}
	return nil
}

func hasRequestCredentials(initial, next *http.Request) bool {
	if initial != nil {
		if (initial.URL != nil && initial.URL.User != nil) || initial.Header.Get("Authorization") != "" {
			return true
		}
	}
	if next != nil {
		if (next.URL != nil && next.URL.User != nil) || next.Header.Get("Authorization") != "" {
			return true
		}
	}
	return false
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	if !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return normalizedPort(a) == normalizedPort(b)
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

// IsDefaultEndpoint reports whether this client targets OpenAI's default API endpoint.
func (c *Client) IsDefaultEndpoint() bool {
	if c == nil {
		return false
	}
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, "https") &&
		strings.EqualFold(u.Host, "api.openai.com") &&
		strings.TrimRight(u.Path, "/") == "/v1" &&
		u.User == nil &&
		u.RawQuery == "" &&
		u.Fragment == ""
}

// Endpoint returns the sanitized custom endpoint URL, or "" when targeting the default OpenAI endpoint.
func (c *Client) Endpoint() string {
	if c == nil || c.IsDefaultEndpoint() {
		return ""
	}
	return sanitizeEndpointURL(c.baseURL)
}

// CheckOffline verifies local client configuration without making network requests.
func (c *Client) CheckOffline() (string, error) {
	if c == nil {
		return "", errors.New("OpenAI client is nil")
	}
	if c.apiKey != "" {
		return "key configured (offline)", nil
	}
	if !c.IsDefaultEndpoint() {
		return "custom endpoint configured (offline)", nil
	}
	return "", errors.New("OPENAI_API_KEY is not set")
}

func sanitizeEndpointURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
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

// isReasoningModel reports whether model is a GPT-5-or-later reasoning model,
// which takes reasoning_effort and rejects a custom temperature.
func isReasoningModel(model string) bool {
	rest, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(model)), "gpt-")
	if !ok {
		return false
	}
	end := strings.IndexFunc(rest, func(r rune) bool { return r < '0' || r > '9' })
	if end == -1 {
		end = len(rest)
	}
	generation, err := strconv.Atoi(rest[:end])
	return err == nil && generation >= 5
}

// CreateChatCompletion calls the OpenAI chat-completions endpoint.
func (c *Client) CreateChatCompletion(ctx context.Context, request categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
	endpoint, err := c.endpointURL("/chat/completions")
	if err != nil {
		return nil, err
	}

	if isReasoningModel(request.Model) {
		request.Temperature = nil
		if request.ReasoningEffort == nil {
			effort := "low"
			request.ReasoningEffort = &effort
		}
	}

	requestBody, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBuffer(requestBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", sanitizeTransportError(err))
	}
	c.applyExtraHeaders(req)
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to make request: %w", sanitizeTransportError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, parseAPIErrorForProvider(c.providerName(), resp.StatusCode, resp.Header, body)
	}

	var response categorizer.ChatCompletionResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}
	return &response, nil
}

// HealthCheck verifies API key validity with a zero-token GET /models request.
func (c *Client) HealthCheck(ctx context.Context) error {
	endpoint, err := c.endpointURL("/models")
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", sanitizeTransportError(err))
	}
	c.applyExtraHeaders(req)
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to make request: %w", sanitizeTransportError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return parseAPIErrorForProvider(c.providerName(), resp.StatusCode, resp.Header, body)
	}
	return nil
}

func (c *Client) endpointURL(suffix string) (string, error) {
	u, err := url.Parse(c.baseURL)
	if err != nil || (strings.ToLower(u.Scheme) != "http" && strings.ToLower(u.Scheme) != "https") || u.Host == "" {
		return "", errors.New("invalid OPENAI_BASE_URL: must be an http:// or https:// URL with a host")
	}
	if strings.EqualFold(u.Scheme, "http") && !IsLoopbackHost(u.Hostname()) {
		if c.apiKey != "" {
			return "", errors.New("refusing to send OPENAI_API_KEY over unencrypted http:// OPENAI_BASE_URL — use https:// or remove OPENAI_API_KEY for keyless local endpoints")
		}
		if u.User != nil || u.RawQuery != "" {
			return "", errors.New("refusing to send credentials or query parameters over unencrypted http:// OPENAI_BASE_URL — use https:// for remote endpoints")
		}
	}
	escapedBase := strings.TrimRight(u.EscapedPath(), "/")
	u.RawPath = escapedBase + suffix
	u.Path = strings.TrimRight(u.Path, "/") + suffix
	u.Fragment = ""
	return u.String(), nil
}

// IsLoopbackHost reports whether host is localhost or a loopback IP literal.
func IsLoopbackHost(host string) bool {
	h := strings.TrimSpace(host)
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func sanitizeTransportError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.URL != "" {
		inner := sanitizeInnerTransportError(urlErr.Err)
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

func sanitizeInnerTransportError(err error) error {
	if err == nil {
		return nil
	}
	// Preserve timeout/cancellation and typed network errors, while scrubbing
	// raw redirect Location headers that may carry query credentials.
	if strings.Contains(strings.ToLower(err.Error()), "location header") {
		return errors.New("invalid redirect Location header")
	}
	var nested *url.Error
	if errors.As(err, &nested) {
		return sanitizeTransportError(nested)
	}
	return err
}

func parseAPIError(statusCode int, headers http.Header, body []byte) error {
	return parseAPIErrorForProvider("OpenAI", statusCode, headers, body)
}

func parseAPIErrorForProvider(provider string, statusCode int, headers http.Header, body []byte) error {
	if strings.TrimSpace(provider) == "" {
		provider = "OpenAI"
	}
	apiErr := &llmerr.APIError{
		Provider:   provider,
		StatusCode: statusCode,
		RetryAfter: llmerr.ParseRetryAfter(headers.Get("Retry-After"), time.Now()),
	}

	payload := bytes.TrimSpace(body)
	if len(payload) > 0 && payload[0] == '[' {
		var elements []json.RawMessage
		if err := json.Unmarshal(payload, &elements); err == nil && len(elements) > 0 {
			payload = elements[0]
		}
	}

	var errorResp struct {
		Error struct {
			Message  string          `json:"message"`
			Type     string          `json:"type"`
			Status   string          `json:"status"`
			Code     json.RawMessage `json:"code"`
			Metadata json.RawMessage `json:"metadata"`
		} `json:"error"`
		Metadata json.RawMessage `json:"metadata"`
		Detail   json.RawMessage `json:"detail"`
	}
	if err := json.Unmarshal(payload, &errorResp); err == nil {
		reason := parseMetadataReason(errorResp.Error.Metadata)
		if reason == "" {
			reason = parseMetadataReason(errorResp.Metadata)
		}
		if errorResp.Error.Message != "" {
			apiErr.Message = errorResp.Error.Message
			errType := strings.TrimSpace(errorResp.Error.Type)
			if errType == "" {
				errType = strings.TrimSpace(errorResp.Error.Status)
			}
			apiErr.Type = errType
			apiErr.Code = parseErrorCode(errorResp.Error.Code)
			apiErr.Reason = reason
			return apiErr
		}
		if len(errorResp.Detail) > 0 {
			var detail string
			if err := json.Unmarshal(errorResp.Detail, &detail); err == nil {
				if trimmed := strings.TrimSpace(detail); trimmed != "" {
					apiErr.Message = trimmed
					apiErr.Reason = reason
					return apiErr
				}
			}
		}
	}
	apiErr.Body = string(body)
	return apiErr
}

func parseMetadataReason(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var meta struct {
		Reason json.RawMessage `json:"reason"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return ""
	}
	var asString string
	if err := json.Unmarshal(meta.Reason, &asString); err != nil {
		return ""
	}
	return strings.TrimSpace(asString)
}

func parseErrorCode(raw json.RawMessage) string {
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
