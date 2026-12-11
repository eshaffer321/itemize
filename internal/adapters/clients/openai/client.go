// Package openai contains the OpenAI HTTP adapter implementing categorizer.ChatClient.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

// DefaultBaseURL is the default OpenAI API endpoint.
const DefaultBaseURL = "https://api.openai.com/v1"

// Client is the HTTP-backed OpenAI (or OpenAI-compatible) implementation of categorizer.ChatClient.
type Client struct {
	apiKey        string
	httpClient    *http.Client
	baseURL       string
	headers       http.Header
	provider      string
	modelsMu      sync.Mutex
	lastModels    []string
	hasLastModels bool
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
		httpClient: httpsec.NewSafeClient(30*time.Second, "OpenAI", trimmedKey != ""),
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
	wrapped := httpsec.WrapSafeClient(c.httpClient, timeout, "OpenAI", c.apiKey != "")
	wrapped.Timeout = timeout
	c.httpClient = wrapped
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
	return httpsec.FormatEndpoint(c.baseURL)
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
		return nil, fmt.Errorf("failed to create request: %w", httpsec.SanitizeTransportError(err))
	}
	c.applyExtraHeaders(req)
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to make request: %w", httpsec.SanitizeTransportError(err))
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
		return fmt.Errorf("failed to create request: %w", httpsec.SanitizeTransportError(err))
	}
	c.applyExtraHeaders(req)
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to make request: %w", httpsec.SanitizeTransportError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return parseAPIErrorForProvider(c.providerName(), resp.StatusCode, resp.Header, body)
	}
	models, hasModels := parseOpenAIModelList(body)
	c.modelsMu.Lock()
	c.lastModels = models
	c.hasLastModels = hasModels
	c.modelsMu.Unlock()
	return nil
}

// OnlineModels returns the model IDs parsed from the most recent successful
// HealthCheck /models response, when the endpoint returned a JSON data array.
func (c *Client) OnlineModels() ([]string, bool) {
	if c == nil {
		return nil, false
	}
	c.modelsMu.Lock()
	defer c.modelsMu.Unlock()
	if !c.hasLastModels {
		return nil, false
	}
	out := make([]string, len(c.lastModels))
	copy(out, c.lastModels)
	return out, true
}

func parseOpenAIModelList(body []byte) ([]string, bool) {
	var parsed struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, false
	}
	trimmedData := bytes.TrimSpace(parsed.Data)
	if len(trimmedData) == 0 || bytes.Equal(trimmedData, []byte("null")) {
		return nil, false
	}
	var entries []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(trimmedData, &entries); err != nil {
		return nil, false
	}
	models := make([]string, 0, len(entries))
	for _, entry := range entries {
		if trimmed := strings.TrimSpace(entry.ID); trimmed != "" {
			models = append(models, trimmed)
		}
	}
	return models, true
}

func (c *Client) endpointURL(suffix string) (string, error) {
	return httpsec.SecureEndpointURL(c.baseURL, suffix, httpsec.EndpointOptions{
		Label:       "OPENAI_BASE_URL",
		SecretLabel: "OPENAI_API_KEY",
		HasSecret:   c.apiKey != "",
	})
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
