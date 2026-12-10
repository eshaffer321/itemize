// Package anthropic contains the Anthropic (Claude) HTTP adapter
// implementing categorizer.ChatClient.
//
// It translates the OpenAI-shaped chat-completion request the categorizer
// uses into Anthropic's Messages API request, and translates the response
// back. When the caller asks for JSON (ResponseFormat.Type == "json_object"),
// the adapter prefills the assistant turn with "{" so the model emits a
// JSON object suitable for the categorizer's existing json.Unmarshal step.
package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

const (
	defaultBaseURL       = "https://api.anthropic.com/v1"
	defaultAPIVersion    = "2023-06-01"
	defaultMaxTokens     = 4096
	defaultClientTimeout = 30 * time.Second
)

// Client is the HTTP-backed Anthropic implementation of categorizer.ChatClient.
type Client struct {
	apiKey     string
	httpClient *http.Client
	baseURL    string
	apiVersion string
}

// NewClient creates a new Anthropic client.
func NewClient(apiKey string) *Client {
	return NewClientWithBaseURL(apiKey, defaultBaseURL)
}

// NewClientWithBaseURL creates an Anthropic client targeting baseURL (falling back to the default Anthropic endpoint when empty).
func NewClientWithBaseURL(apiKey, baseURL string) *Client {
	trimmedURL := strings.TrimSpace(baseURL)
	if trimmedURL == "" {
		trimmedURL = defaultBaseURL
	}
	return &Client{
		apiKey:     apiKey,
		baseURL:    strings.TrimRight(trimmedURL, "/"),
		apiVersion: defaultAPIVersion,
		httpClient: httpsec.NewSafeClient(defaultClientTimeout, "Anthropic", strings.TrimSpace(apiKey) != ""),
	}
}

// Endpoint returns "" for the default Anthropic API endpoint, or a sanitized
// custom base URL (without userinfo, query parameters, or fragments).
func (c *Client) Endpoint() string {
	if c == nil {
		return ""
	}
	out := httpsec.FormatEndpoint(c.baseURL)
	if strings.EqualFold(out, defaultBaseURL) {
		return ""
	}
	return out
}

func (c *Client) endpointURL(suffix string) (string, error) {
	return httpsec.SecureEndpointURL(c.baseURL, suffix, httpsec.EndpointOptions{
		Label:              "Anthropic base URL",
		SecretLabel:        "Anthropic API key",
		HasSecret:          strings.TrimSpace(c.apiKey) != "",
		DisallowRemoteHTTP: true,
	})
}

// CheckOffline verifies that an Anthropic API key is configured without making
// network calls.
func (c *Client) CheckOffline() (string, error) {
	if c == nil {
		return "", errors.New("anthropic client is nil")
	}
	if strings.TrimSpace(c.apiKey) == "" {
		return "", errors.New("ANTHROPIC_API_KEY (or CLAUDE_API_KEY) is not set")
	}
	return "key configured (offline)", nil
}

// CreateChatCompletion translates the request to Anthropic's Messages API,
// posts it, and returns the response in the categorizer's vocabulary.
func (c *Client) CreateChatCompletion(ctx context.Context, request categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
	endpoint, err := c.endpointURL("/messages")
	if err != nil {
		return nil, err
	}

	msgReq, prefilled := buildMessagesRequest(request)

	requestBody, err := json.Marshal(msgReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBuffer(requestBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", httpsec.SanitizeTransportError(err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", c.apiKey)
	req.Header.Set("anthropic-version", c.apiVersion)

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
		return nil, parseAPIError(resp.StatusCode, resp.Header, body)
	}

	wantJSON := request.ResponseFormat != nil && request.ResponseFormat.Type == "json_object"
	return parseMessagesResponse(body, prefilled, wantJSON)
}

// HealthCheck verifies API key validity with a zero-token GET /models?limit=1 request.
func (c *Client) HealthCheck(ctx context.Context) error {
	endpoint, err := c.endpointURL("/models")
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", httpsec.SanitizeTransportError(err))
	}
	q := req.URL.Query()
	q.Set("limit", "1")
	req.URL.RawQuery = q.Encode()
	req.Header.Set("x-api-key", c.apiKey)
	req.Header.Set("anthropic-version", c.apiVersion)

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
		return parseAPIError(resp.StatusCode, resp.Header, body)
	}
	return nil
}

func parseAPIError(statusCode int, headers http.Header, body []byte) error {
	apiErr := &llmerr.APIError{
		Provider:   "anthropic",
		StatusCode: statusCode,
		RetryAfter: llmerr.ParseRetryAfter(headers.Get("Retry-After"), time.Now()),
	}
	var errorResp struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &errorResp); err == nil && errorResp.Error.Message != "" {
		apiErr.Message = errorResp.Error.Message
		apiErr.Type = errorResp.Error.Type
		return apiErr
	}
	apiErr.Body = string(body)
	return apiErr
}

// messagesRequest is Anthropic's Messages API request body.
type messagesRequest struct {
	Model       string         `json:"model"`
	MaxTokens   int            `json:"max_tokens"`
	System      string         `json:"system,omitempty"`
	Temperature *float64       `json:"temperature,omitempty"`
	Messages    []messagesTurn `json:"messages"`
}

type messagesTurn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// messagesResponse is the relevant subset of Anthropic's Messages API response.
type messagesResponse struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

// buildMessagesRequest translates a ChatCompletionRequest into Anthropic's
// Messages API shape. Returns the request plus a bool indicating whether the
// assistant turn was prefilled with "{" — needed to reconstruct the JSON on
// the response side.
//
// For Claude 5+ models, Temperature is omitted (nil) and assistant prefill is
// omitted because newer Claude models reject trailing assistant prefills and
// lock temperature on certain variants.
func buildMessagesRequest(req categorizer.ChatCompletionRequest) (messagesRequest, bool) {
	claude5Plus := isClaude5OrLater(req.Model)
	temperature := req.Temperature
	if claude5Plus {
		temperature = nil
	}
	out := messagesRequest{
		Model:       req.Model,
		MaxTokens:   defaultMaxTokens,
		Temperature: temperature,
	}

	for _, m := range req.Messages {
		if m.Role == "system" {
			// Anthropic takes system as a top-level field; concatenate
			// if multiple system messages are passed.
			if out.System == "" {
				out.System = m.Content
			} else {
				out.System += "\n\n" + m.Content
			}
			continue
		}
		out.Messages = append(out.Messages, messagesTurn{Role: m.Role, Content: m.Content})
	}

	prefilled := false
	if !claude5Plus && req.ResponseFormat != nil && req.ResponseFormat.Type == "json_object" {
		out.Messages = append(out.Messages, messagesTurn{Role: "assistant", Content: "{"})
		prefilled = true
	}

	return out, prefilled
}

// parseMessagesResponse extracts the assistant text from Anthropic's response
// and wraps it in the categorizer's ChatCompletionResponse vocabulary. If the
// assistant turn was prefilled with "{", that character is prepended so the
// caller can json.Unmarshal directly. When !prefilled && wantJSON, optional
// markdown code fences and surrounding prose are stripped to extract a valid
// JSON object.
func parseMessagesResponse(body []byte, prefilled, wantJSON bool) (*categorizer.ChatCompletionResponse, error) {
	var resp messagesResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}

	var text string
	for _, block := range resp.Content {
		if block.Type == "text" {
			text = block.Text
			break
		}
	}
	if text == "" {
		return nil, fmt.Errorf("anthropic response contained no text content")
	}

	if prefilled {
		text = "{" + text
	} else if wantJSON {
		extracted, err := extractJSONObject(text)
		if err != nil {
			return nil, err
		}
		text = extracted
	}

	return &categorizer.ChatCompletionResponse{
		Choices: []categorizer.Choice{
			{Message: categorizer.Message{Role: "assistant", Content: text}},
		},
	}, nil
}

// isClaude5OrLater reports whether model identifies a Claude 5+ model.
func isClaude5OrLater(model string) bool {
	major, ok := claudeMajorVersion(model)
	return ok && major >= 5
}

// claudeMajorVersion parses the Claude major version after the "claude-"
// identifier and optional model family prefix (e.g. "haiku", "sonnet", "opus").
// Date stamps (>= 100) and non-Claude names return (0, false).
func claudeMajorVersion(model string) (int, bool) {
	m := strings.ToLower(strings.TrimSpace(model))
	idx := strings.Index(m, "claude-")
	if idx < 0 {
		return 0, false
	}
	if idx > 0 {
		prev := m[idx-1]
		if prev != '/' && prev != '.' && prev != ':' {
			return 0, false
		}
	}

	rest := m[idx+len("claude-"):]
	parts := strings.Split(rest, "-")
	if len(parts) == 0 {
		return 0, false
	}

	if major, ok := parseClaudeMajorToken(parts[0]); ok {
		return major, true
	}
	if len(parts) >= 2 && isAlphaToken(parts[0]) {
		return parseClaudeMajorToken(parts[1])
	}
	return 0, false
}

func parseClaudeMajorToken(tok string) (int, bool) {
	if before, _, ok := strings.Cut(tok, "@"); ok {
		tok = before
	}
	if tok == "" {
		return 0, false
	}
	dotParts := strings.Split(tok, ".")
	if len(dotParts) > 2 {
		return 0, false
	}
	for _, p := range dotParts {
		if !isDigits(p) {
			return 0, false
		}
	}
	major, err := strconv.Atoi(dotParts[0])
	if err != nil || major <= 0 || major >= 100 {
		return 0, false
	}
	return major, true
}

func isAlphaToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func extractJSONObject(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("anthropic response did not contain a valid JSON object")
	}

	if strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		return trimmed, nil
	}

	if stripped, ok := stripMarkdownCodeFence(trimmed); ok {
		if strings.HasPrefix(stripped, "{") && json.Valid([]byte(stripped)) {
			return stripped, nil
		}
		if candidate, found := scanJSONObject(stripped); found {
			return candidate, nil
		}
	}

	if candidate, found := scanJSONObject(trimmed); found {
		return candidate, nil
	}

	return "", errors.New("anthropic response did not contain a valid JSON object")
}

func scanJSONObject(s string) (string, bool) {
	for start := 0; start < len(s); start++ {
		if s[start] != '{' {
			continue
		}
		end, ok := findMatchingBrace(s, start)
		if !ok {
			continue
		}
		candidate := s[start : end+1]
		if json.Valid([]byte(candidate)) {
			return candidate, true
		}
	}
	return "", false
}

func stripMarkdownCodeFence(s string) (string, bool) {
	start := strings.Index(s, "```")
	if start < 0 {
		return "", false
	}
	rest := s[start+3:]
	nl := strings.IndexByte(rest, '\n')
	if nl < 0 {
		return "", false
	}
	body := rest[nl+1:]
	end := strings.Index(body, "```")
	if end < 0 {
		return "", false
	}
	return strings.TrimSpace(body[:end]), true
}

func findMatchingBrace(s string, start int) (int, bool) {
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		ch := s[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i, true
			}
		}
	}
	return -1, false
}
