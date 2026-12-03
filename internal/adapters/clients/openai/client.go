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
		apiKey:  trimmedKey,
		baseURL: strings.TrimRight(trimmedURL, "/"),
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return errors.New("stopped after 10 redirects")
				}
				// Never forward Referer on redirects so query params on a custom
				// OPENAI_BASE_URL cannot leak to another origin.
				req.Header.Del("Referer")
				if trimmedKey != "" && len(via) > 0 &&
					strings.EqualFold(via[len(via)-1].URL.Scheme, "https") &&
					!strings.EqualFold(req.URL.Scheme, "https") {
					return errors.New("refusing to redirect credential-bearing OpenAI request from https to non-https")
				}
				return nil
			},
		},
	}
}

// BaseURL returns the normalized base URL targeted by this client.
func (c *Client) BaseURL() string {
	if c == nil {
		return ""
	}
	return c.baseURL
}

// CreateChatCompletion calls the OpenAI chat-completions endpoint.
func (c *Client) CreateChatCompletion(ctx context.Context, request categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
	endpoint, err := c.endpointURL("/chat/completions")
	if err != nil {
		return nil, err
	}

	requestBody, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBuffer(requestBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", sanitizeTransportError(err))
	}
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
		return nil, parseAPIError(resp.StatusCode, resp.Header, body)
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
		return parseAPIError(resp.StatusCode, resp.Header, body)
	}
	return nil
}

func (c *Client) endpointURL(suffix string) (string, error) {
	u, err := url.Parse(c.baseURL)
	if err != nil || (strings.ToLower(u.Scheme) != "http" && strings.ToLower(u.Scheme) != "https") || u.Host == "" {
		return "", errors.New("invalid OPENAI_BASE_URL: must be an http:// or https:// URL with a host")
	}
	if c.apiKey != "" && strings.EqualFold(u.Scheme, "http") && !IsLoopbackHost(u.Hostname()) {
		return "", errors.New("refusing to send OPENAI_API_KEY over unencrypted http:// OPENAI_BASE_URL — use https:// or remove OPENAI_API_KEY for keyless local endpoints")
	}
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
	apiErr := &llmerr.APIError{
		Provider:   "OpenAI",
		StatusCode: statusCode,
		RetryAfter: llmerr.ParseRetryAfter(headers.Get("Retry-After"), time.Now()),
	}
	var errorResp struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &errorResp); err == nil && errorResp.Error.Message != "" {
		apiErr.Message = errorResp.Error.Message
		apiErr.Type = errorResp.Error.Type
		apiErr.Code = errorResp.Error.Code
		return apiErr
	}
	apiErr.Body = string(body)
	return apiErr
}
