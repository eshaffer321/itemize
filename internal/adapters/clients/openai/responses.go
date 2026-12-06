package openai

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

const (
	sseInitialBufSize = 64 * 1024
	sseMaxTokenSize   = 2 * 1024 * 1024
)

var preferredSIWCModels = []string{
	"gpt-6-luna",
	"gpt-5.4-mini",
	"gpt-5-mini",
	"gpt-5.4-nano",
	"gpt-4.1-mini",
	"gpt-4o-mini",
}

type responsesRequest struct {
	Model        string                  `json:"model"`
	Instructions string                  `json:"instructions,omitempty"`
	Input        []responsesInputMessage `json:"input"`
	Store        bool                    `json:"store"`
	Stream       bool                    `json:"stream"`
	Text         *responsesTextConfig    `json:"text,omitempty"`
	Reasoning    *responsesReasoning     `json:"reasoning,omitempty"`
}

type responsesInputMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type responsesTextConfig struct {
	Format *responsesTextFormat `json:"format,omitempty"`
}

type responsesTextFormat struct {
	Type string `json:"type"`
}

type responsesReasoning struct {
	Effort string `json:"effort"`
}

// SIWCModel describes a model returned by GET /v1/models for Sign in with ChatGPT.
type SIWCModel struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name,omitempty"`
	Visibility  string `json:"visibility,omitempty"`
}

func buildResponsesRequest(req categorizer.ChatCompletionRequest, defaultModel string) (responsesRequest, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(defaultModel)
	}
	if model == "" {
		return responsesRequest{}, errors.New("responses request model cannot be empty")
	}

	var instructions []string
	input := make([]responsesInputMessage, 0, len(req.Messages))
	for _, msg := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		switch role {
		case "system", "developer":
			if trimmed := strings.TrimSpace(msg.Content); trimmed != "" {
				instructions = append(instructions, trimmed)
			}
		default:
			if role == "" {
				role = "user"
			}
			input = append(input, responsesInputMessage{
				Role:    role,
				Content: msg.Content,
			})
		}
	}

	out := responsesRequest{
		Model:        model,
		Instructions: strings.Join(instructions, "\n\n"),
		Input:        input,
		Store:        false,
		Stream:       true,
	}

	if req.ResponseFormat != nil && strings.TrimSpace(req.ResponseFormat.Type) == "json_object" {
		out.Text = &responsesTextConfig{
			Format: &responsesTextFormat{Type: "json_object"},
		}
	}

	if req.ReasoningEffort != nil && strings.TrimSpace(*req.ReasoningEffort) != "" {
		out.Reasoning = &responsesReasoning{Effort: strings.TrimSpace(*req.ReasoningEffort)}
	} else if isReasoningModel(model) {
		out.Reasoning = &responsesReasoning{Effort: "low"}
	}

	return out, nil
}

type sseEnvelope struct {
	Type     string              `json:"type"`
	Delta    string              `json:"delta"`
	Text     string              `json:"text"`
	Message  string              `json:"message"`
	Code     string              `json:"code"`
	Error    *sseErrorPayload    `json:"error"`
	Response *sseResponsePayload `json:"response"`
}

type sseErrorPayload struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code"`
}

type sseResponsePayload struct {
	Error             *sseErrorPayload          `json:"error"`
	IncompleteDetails *sseIncompleteDetails     `json:"incomplete_details"`
	Output            []sseResponseOutputObject `json:"output"`
}

type sseIncompleteDetails struct {
	Reason string `json:"reason"`
}

type sseResponseOutputObject struct {
	Type    string                   `json:"type"`
	Content []sseResponseContentItem `json:"content"`
}

type sseResponseContentItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func parseResponsesSSE(r io.Reader) (string, error) {
	if r == nil {
		return "", errors.New("responses stream reader is nil")
	}

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, sseInitialBufSize), sseMaxTokenSize)

	var (
		dataLines     []string
		deltaBuf      strings.Builder
		doneBuf       strings.Builder
		completedText string
		completed     bool
	)

	flushFrame := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if payload == "" || payload == "[DONE]" {
			return nil
		}

		var ev sseEnvelope
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return fmt.Errorf("parse responses SSE event: %w", err)
		}

		switch ev.Type {
		case "response.output_text.delta":
			deltaBuf.WriteString(ev.Delta)
		case "response.output_text.done":
			if ev.Text != "" {
				doneBuf.WriteString(ev.Text)
			}
		case "response.completed":
			completed = true
			if ev.Response != nil {
				completedText = extractCompletedResponseText(ev.Response)
			}
		case "response.failed":
			var errPayload *sseErrorPayload
			if ev.Response != nil {
				errPayload = ev.Response.Error
			}
			if errPayload == nil {
				errPayload = ev.Error
			}
			return ssePayloadToAPIError(errPayload, ev.Message, ev.Code, "response failed")
		case "response.incomplete":
			reason := "unknown"
			if ev.Response != nil && ev.Response.IncompleteDetails != nil && strings.TrimSpace(ev.Response.IncompleteDetails.Reason) != "" {
				reason = strings.TrimSpace(ev.Response.IncompleteDetails.Reason)
			}
			return fmt.Errorf("responses stream incomplete (reason: %s)", reason)
		case "error":
			return ssePayloadToAPIError(ev.Error, ev.Message, ev.Code, "responses stream error")
		}
		return nil
	}

	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if err := flushFrame(); err != nil {
				return "", err
			}
			if completed {
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line[len("data:"):], " ")
			dataLines = append(dataLines, val)
		}
	}

	if !completed {
		if err := scanner.Err(); err != nil {
			return "", fmt.Errorf("read responses SSE stream: %w", err)
		}
		if err := flushFrame(); err != nil {
			return "", err
		}
	}
	if !completed {
		return "", fmt.Errorf("responses stream ended before response.completed: %w", io.ErrUnexpectedEOF)
	}

	if deltaBuf.Len() > 0 {
		return deltaBuf.String(), nil
	}
	if doneBuf.Len() > 0 {
		return doneBuf.String(), nil
	}
	return completedText, nil
}

func extractCompletedResponseText(resp *sseResponsePayload) string {
	if resp == nil {
		return ""
	}
	var out strings.Builder
	for _, item := range resp.Output {
		for _, content := range item.Content {
			if content.Type == "output_text" || content.Type == "text" {
				out.WriteString(content.Text)
			}
		}
	}
	return out.String()
}

func ssePayloadToAPIError(payload *sseErrorPayload, topMsg, topCode, fallbackMsg string) error {
	var msg, errType, code string
	if payload != nil {
		msg = strings.TrimSpace(payload.Message)
		errType = strings.TrimSpace(payload.Type)
		code = strings.TrimSpace(payload.Code)
	}
	if msg == "" {
		msg = strings.TrimSpace(topMsg)
	}
	if msg == "" {
		msg = fallbackMsg
	}
	if code == "" {
		code = strings.TrimSpace(topCode)
	}
	return &llmerr.APIError{
		Provider:   "OpenAI",
		StatusCode: sseErrorStatusCode(errType, code),
		Message:    msg,
		Type:       errType,
		Code:       code,
	}
}

func sseErrorStatusCode(errType, code string) int {
	for _, raw := range []string{code, errType} {
		lower := strings.ToLower(strings.TrimSpace(raw))
		switch lower {
		case "subscription_sharing_usage_limit_exceeded", "rate_limit_exceeded", "insufficient_quota":
			return http.StatusTooManyRequests
		case "subscription_sharing_user_not_eligible":
			return http.StatusForbidden
		}
		if strings.Contains(lower, "not_eligible") || strings.Contains(lower, "forbidden") {
			return http.StatusForbidden
		}
	}
	return http.StatusInternalServerError
}

// FetchSIWCModels calls GET <baseURL>/models with a SIWC Bearer token and returns
// models with visibility == "list" (or standard OpenAI {"data":[{"id":...}]} fallback).
func FetchSIWCModels(ctx context.Context, httpClient *http.Client, baseURL, accessToken string) ([]SIWCModel, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if httpClient == nil {
		httpClient = newHTTPClient(accessToken, 30*time.Second)
	}
	endpoint, err := siwcEndpointURL(baseURL, "/models", accessToken != "")
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create models request: %w", sanitizeTransportError(err))
	}
	if strings.TrimSpace(accessToken) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch models: %w", sanitizeTransportError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read models response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, parseAPIError(resp.StatusCode, resp.Header, body)
	}

	var payload struct {
		Models []SIWCModel `json:"models"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("failed to parse models response: %w", err)
	}

	if len(payload.Models) > 0 {
		out := make([]SIWCModel, 0, len(payload.Models))
		seen := make(map[string]bool)
		for _, m := range payload.Models {
			slug := strings.TrimSpace(m.Slug)
			if slug == "" || !strings.EqualFold(strings.TrimSpace(m.Visibility), "list") {
				continue
			}
			key := strings.ToLower(slug)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, SIWCModel{
				Slug:        slug,
				DisplayName: strings.TrimSpace(m.DisplayName),
				Visibility:  "list",
			})
		}
		return out, nil
	}

	out := make([]SIWCModel, 0, len(payload.Data))
	seen := make(map[string]bool)
	for _, d := range payload.Data {
		id := strings.TrimSpace(d.ID)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, SIWCModel{
			Slug:       id,
			Visibility: "list",
		})
	}
	return out, nil
}

// SelectDefaultSIWCModel picks a fast, economical model slug from eligible SIWC
// models, falling back to the first model in the list.
func SelectDefaultSIWCModel(models []SIWCModel) string {
	for _, pref := range preferredSIWCModels {
		for _, m := range models {
			if strings.EqualFold(strings.TrimSpace(m.Slug), pref) {
				return strings.TrimSpace(m.Slug)
			}
		}
	}
	for _, m := range models {
		if slug := strings.TrimSpace(m.Slug); slug != "" {
			return slug
		}
	}
	return ""
}

func siwcEndpointURL(baseURL, suffix string, hasSecret bool) (string, error) {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		trimmed = DefaultBaseURL
	}
	u, err := url.Parse(strings.TrimRight(trimmed, "/"))
	if err != nil || (strings.ToLower(u.Scheme) != "http" && strings.ToLower(u.Scheme) != "https") || u.Host == "" {
		return "", errors.New("invalid OpenAI endpoint URL: must be an http:// or https:// URL with a host")
	}
	if strings.EqualFold(u.Scheme, "http") && !IsLoopbackHost(u.Hostname()) {
		if hasSecret {
			return "", errors.New("refusing to send ChatGPT credentials over unencrypted http:// endpoint")
		}
		return "", errors.New("refusing to connect over unencrypted http:// endpoint")
	}
	u.Path = strings.TrimRight(u.Path, "/") + suffix
	u.Fragment = ""
	return u.String(), nil
}
