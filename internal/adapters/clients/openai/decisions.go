package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/adapters/clients/llmretry"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

const (
	// DefaultDecisionsModel is the default model used by the OpenAI Decisions backend.
	DefaultDecisionsModel = "gpt-6-luna"
	// MaxDecisionsBatchSize is the maximum number of choice questions sent per /decisions call.
	MaxDecisionsBatchSize = 400
	// MaxDecisionsChoices is the hard choice-count limit per OpenAI Decisions question.
	MaxDecisionsChoices = 255
	// ExplicitReviewSentinel is the choice value used when explicit human review abstention is enabled.
	ExplicitReviewSentinel = "__itemize_needs_review__"
	// DecisionsThresholdWithReview is the calibrated confidence threshold when explicit review is enabled.
	DecisionsThresholdWithReview = 0.46
	// DecisionsThresholdNoReview is the calibrated confidence threshold when explicit review is disabled.
	DecisionsThresholdNoReview = 0.70

	decisionsTimeout = 60 * time.Second
)

// DecisionChoice represents one candidate choice in an OpenAI Decisions question.
type DecisionChoice struct {
	Value       string `json:"value"`
	Description string `json:"description,omitempty"`
}

// DecisionQuestion represents a single choice question in a POST /decisions request.
type DecisionQuestion struct {
	Type         string           `json:"type"`
	Name         string           `json:"name"`
	Instructions string           `json:"instructions"`
	Choices      []DecisionChoice `json:"choices"`
}

// DecisionsRequest is the request payload for POST /decisions.
type DecisionsRequest struct {
	Model     string             `json:"model"`
	Input     string             `json:"input"`
	Questions []DecisionQuestion `json:"questions"`
}

// DecisionAnswer captures a parsed answer for one Decisions question.
type DecisionAnswer struct {
	Type          string             `json:"type,omitempty"`
	Name          string             `json:"name,omitempty"`
	Choice        string             `json:"choice"`
	Confidence    float64            `json:"confidence"`
	HasConfidence bool               `json:"-"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
}

// DecisionsUsage captures token usage reported by POST /decisions.
type DecisionsUsage struct {
	InputTokens       int `json:"input_tokens"`
	CachedInputTokens int `json:"cached_input_tokens"`
	OutputTokens      int `json:"output_tokens"`
	TotalTokens       int `json:"total_tokens"`
}

// DecisionsResponse holds parsed question answers and token usage from POST /decisions.
type DecisionsResponse struct {
	AnswersByName map[string]DecisionAnswer
	Usage         DecisionsUsage
	Model         string
}

// ParseDecisionsResponse parses a raw JSON body from POST /decisions, supporting
// both array and object answer formats, both map and array probability formats,
// confidence/probability fallbacks, and cached input token details.
func ParseDecisionsResponse(raw []byte) (*DecisionsResponse, error) {
	var wire struct {
		Model   string          `json:"model"`
		Answers json.RawMessage `json:"answers"`
		Usage   struct {
			InputTokens        int `json:"input_tokens"`
			OutputTokens       int `json:"output_tokens"`
			TotalTokens        int `json:"total_tokens"`
			InputTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"input_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("unmarshal decisions response: %w", err)
	}

	trimmedAnswers := bytes.TrimSpace(wire.Answers)
	if len(trimmedAnswers) == 0 || bytes.Equal(trimmedAnswers, []byte("null")) {
		return nil, errors.New("decisions response missing answers")
	}

	out := &DecisionsResponse{
		AnswersByName: make(map[string]DecisionAnswer),
		Model:         strings.TrimSpace(wire.Model),
		Usage: DecisionsUsage{
			InputTokens:       wire.Usage.InputTokens,
			CachedInputTokens: wire.Usage.InputTokensDetails.CachedTokens,
			OutputTokens:      wire.Usage.OutputTokens,
			TotalTokens:       wire.Usage.TotalTokens,
		},
	}

	type answerObj struct {
		Type          string          `json:"type"`
		Name          string          `json:"name"`
		Choice        string          `json:"choice"`
		Confidence    *float64        `json:"confidence"`
		Probability   *float64        `json:"probability"`
		Probabilities json.RawMessage `json:"probabilities"`
	}

	parseProbs := func(rawProbs json.RawMessage) map[string]float64 {
		trimmed := bytes.TrimSpace(rawProbs)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return nil
		}
		var asMap map[string]float64
		if err := json.Unmarshal(trimmed, &asMap); err == nil {
			return asMap
		}
		var asList []struct {
			Value       string  `json:"value"`
			Choice      string  `json:"choice"`
			Probability float64 `json:"probability"`
		}
		if err := json.Unmarshal(trimmed, &asList); err == nil {
			m := make(map[string]float64, len(asList))
			for _, p := range asList {
				key := p.Value
				if key == "" {
					key = p.Choice
				}
				m[key] = p.Probability
			}
			return m
		}
		return nil
	}

	normalizeAnswer := func(name string, a answerObj) DecisionAnswer {
		probs := parseProbs(a.Probabilities)
		var conf float64
		hasConf := false
		switch {
		case a.Confidence != nil:
			conf = *a.Confidence
			hasConf = true
		case a.Probability != nil:
			conf = *a.Probability
			hasConf = true
		case len(probs) > 0:
			if p, ok := probs[a.Choice]; ok && p > 0 {
				conf = p
			} else if p, ok := probs[strings.TrimSpace(a.Choice)]; ok && p > 0 {
				conf = p
			}
		}
		return DecisionAnswer{
			Type:          a.Type,
			Name:          name,
			Choice:        a.Choice,
			Confidence:    conf,
			HasConfidence: hasConf,
			Probabilities: probs,
		}
	}

	var list []answerObj
	if err := json.Unmarshal(trimmedAnswers, &list); err == nil {
		for _, a := range list {
			out.AnswersByName[a.Name] = normalizeAnswer(a.Name, a)
		}
		return out, nil
	}

	var byName map[string]answerObj
	if err := json.Unmarshal(trimmedAnswers, &byName); err == nil {
		for k, a := range byName {
			name := a.Name
			if name == "" {
				name = k
			}
			out.AnswersByName[k] = normalizeAnswer(name, a)
		}
		return out, nil
	}

	return nil, errors.New("unexpected decisions answers format")
}

// DecisionsClient implements categorizer.Backend against OpenAI's /v1/decisions API.
type DecisionsClient struct {
	transport      *Client
	model          string
	explicitReview bool
	logger         *slog.Logger
}

var _ categorizer.Backend = (*DecisionsClient)(nil)

// NewDecisionsClient constructs a Decisions backend client. Empty model defaults to
// DefaultDecisionsModel; targeting the default api.openai.com endpoint requires
// DefaultDecisionsModel, while custom baseURL endpoints allow arbitrary model names.
// explicitReview defaults to true when nil.
func NewDecisionsClient(apiKey, baseURL, model string, explicitReview *bool, logger *slog.Logger) (*DecisionsClient, error) {
	transport := NewClientWithBaseURL(apiKey, baseURL)
	transport.httpClient = httpsec.NewSafeClient(decisionsTimeout, "OpenAI", transport.apiKey != "")

	trimmedModel := strings.TrimSpace(model)
	if trimmedModel == "" {
		trimmedModel = DefaultDecisionsModel
	}
	if transport.IsDefaultEndpoint() && trimmedModel != DefaultDecisionsModel {
		return nil, fmt.Errorf("unsupported OpenAI Decisions model %q on default endpoint (expected %q)", trimmedModel, DefaultDecisionsModel)
	}

	expRev := true
	if explicitReview != nil {
		expRev = *explicitReview
	}
	if logger == nil {
		logger = slog.Default()
	}

	return &DecisionsClient{
		transport:      transport,
		model:          trimmedModel,
		explicitReview: expRev,
		logger:         logger,
	}, nil
}

// Info describes the static capabilities and defaults of this Decisions backend.
func (c *DecisionsClient) Info() categorizer.BackendInfo {
	if c == nil {
		return categorizer.BackendInfo{
			Provider:               "openai-decisions",
			Model:                  DefaultDecisionsModel,
			DefaultReviewThreshold: DecisionsThresholdWithReview,
			UsesExamples:           true,
			DefaultExplicitReview:  true,
		}
	}
	threshold := DecisionsThresholdNoReview
	if c.explicitReview {
		threshold = DecisionsThresholdWithReview
	}
	return categorizer.BackendInfo{
		Provider:               "openai-decisions",
		Model:                  c.model,
		DefaultReviewThreshold: threshold,
		UsesExamples:           true,
		DefaultExplicitReview:  c.explicitReview,
	}
}

// Endpoint returns the sanitized custom endpoint URL, or "" when targeting the default OpenAI endpoint.
func (c *DecisionsClient) Endpoint() string {
	if c == nil || c.transport == nil {
		return ""
	}
	return c.transport.Endpoint()
}

// CheckOffline verifies local configuration without making network requests.
func (c *DecisionsClient) CheckOffline() (string, error) {
	if c == nil || c.transport == nil {
		return "", errors.New("OpenAI Decisions client is nil")
	}
	return c.transport.CheckOffline()
}

// HealthCheck verifies API key validity with a zero-token GET /models request.
func (c *DecisionsClient) HealthCheck(ctx context.Context) error {
	if c == nil || c.transport == nil {
		return errors.New("OpenAI Decisions client is nil")
	}
	return c.transport.HealthCheck(ctx)
}

// CreateDecisions executes a single POST /decisions request.
func (c *DecisionsClient) CreateDecisions(ctx context.Context, req DecisionsRequest) (*DecisionsResponse, error) {
	if c == nil || c.transport == nil {
		return nil, errors.New("OpenAI Decisions client is nil")
	}
	endpoint, err := c.transport.endpointURL("/decisions")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Model) == "" {
		req.Model = c.model
	}

	requestBody, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBuffer(requestBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", httpsec.SanitizeTransportError(err))
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.transport.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.transport.apiKey)
	}

	resp, err := c.transport.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to make request: %w", httpsec.SanitizeTransportError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	body, readErr := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if len(body) == 0 && readErr != nil {
			body = []byte(readErr.Error())
		}
		return nil, parseAPIError(resp.StatusCode, resp.Header, body)
	}
	if readErr != nil {
		return nil, fmt.Errorf("failed to read response: %w", readErr)
	}

	parsed, err := ParseDecisionsResponse(body)
	if err != nil {
		return nil, err
	}
	if parsed.Model == "" {
		parsed.Model = req.Model
	}
	return parsed, nil
}

// Classify categorizes req.Items in bounded chunks using POST /decisions.
func (c *DecisionsClient) Classify(ctx context.Context, req categorizer.ClassifyRequest) (*categorizer.ClassifyResponse, error) {
	if c == nil || c.transport == nil {
		return nil, errors.New("OpenAI Decisions client is nil")
	}
	if len(req.Items) == 0 {
		return &categorizer.ClassifyResponse{
			Decisions: []categorizer.ItemDecision{},
			Model:     c.model,
		}, nil
	}
	if len(req.Categories) == 0 {
		return nil, errors.New("no active Monarch categories")
	}

	if len(req.Categories) == 1 && !req.AllowExplicitReview {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		cat := req.Categories[0]
		decisions := make([]categorizer.ItemDecision, len(req.Items))
		for i := range decisions {
			decisions[i] = categorizer.ItemDecision{
				CategoryID:   cat.ID,
				CategoryName: cat.Name,
				Confidence:   1.0,
			}
		}
		return &categorizer.ClassifyResponse{
			Decisions: decisions,
			Model:     c.model,
		}, nil
	}

	batchSize := MaxDecisionsBatchSize
	if req.MaxBatchSize > 0 && req.MaxBatchSize < MaxDecisionsBatchSize {
		batchSize = req.MaxBatchSize
	}

	catByID := make(map[string]categorizer.Category, len(req.Categories))
	for _, cat := range req.Categories {
		catByID[cat.ID] = cat
	}
	catByName := buildUniqueCategoryNameMap(req.Categories)

	maxReal := MaxDecisionsChoices
	if req.AllowExplicitReview {
		maxReal = MaxDecisionsChoices - 1
	}

	var staticChoices []DecisionChoice
	if len(req.Categories) <= maxReal {
		staticChoices = buildDecisionChoices(req.Categories, req.AllowExplicitReview)
	}

	decisions := make([]categorizer.ItemDecision, len(req.Items))
	var usage categorizer.Usage
	respModel := c.model

	for start := 0; start < len(req.Items); start += batchSize {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}

		end := start + batchSize
		if end > len(req.Items) {
			end = len(req.Items)
		}
		chunk := req.Items[start:end]

		chunkExamples := categorizer.SelectFewShotExamples(chunk, req.Categories, req.ExampleCandidates, req.MaxFewShotExamples)
		inputDoc := buildDecisionInput(chunk, req.Categories, req.PromptHints, chunkExamples, req.AllowExplicitReview)

		questions := make([]DecisionQuestion, len(chunk))
		for j, item := range chunk {
			choices := staticChoices
			if choices == nil {
				shortlisted, _ := categorizer.ShortlistCategories(item, req.Categories, chunkExamples, maxReal)
				choices = buildDecisionChoices(shortlisted, req.AllowExplicitReview)
			}
			questions[j] = DecisionQuestion{
				Type:         "choice",
				Name:         fmt.Sprintf("item_%d", j+1),
				Instructions: fmt.Sprintf("Select the best category ID for item #%d: %q.", j+1, item.Name),
				Choices:      choices,
			}
		}

		decReq := DecisionsRequest{
			Model:     c.model,
			Input:     inputDoc,
			Questions: questions,
		}
		resp, err := llmretry.Do(ctx, c.logger, func(callCtx context.Context) (*DecisionsResponse, error) {
			return c.CreateDecisions(callCtx, decReq)
		})
		if err != nil {
			return nil, err
		}

		usage.APICalls++
		usage.InputTokens += resp.Usage.InputTokens
		usage.CachedInputTokens += resp.Usage.CachedInputTokens
		usage.OutputTokens += resp.Usage.OutputTokens
		if resp.Model != "" {
			respModel = resp.Model
		}

		for j := range chunk {
			qName := fmt.Sprintf("item_%d", j+1)
			ans, ok := resp.AnswersByName[qName]
			if !ok {
				decisions[start+j] = categorizer.ItemDecision{NeedsReview: true}
				continue
			}
			qCatByID, qCatByName := catByID, catByName
			if staticChoices == nil {
				qCatByID, qCatByName = allowedCategoriesForChoices(questions[j].Choices, catByID, catByName)
			}
			decisions[start+j] = mapDecisionAnswer(ans, qCatByID, qCatByName, req.AllowExplicitReview)
		}
	}

	return &categorizer.ClassifyResponse{
		Decisions: decisions,
		Usage:     usage,
		Model:     respModel,
	}, nil
}

func buildDecisionChoices(categories []categorizer.Category, allowExplicitReview bool) []DecisionChoice {
	extra := 0
	if allowExplicitReview {
		extra = 1
	}
	choices := make([]DecisionChoice, 0, len(categories)+extra)
	for _, cat := range categories {
		choices = append(choices, DecisionChoice{
			Value:       cat.ID,
			Description: cat.Name,
		})
	}
	if allowExplicitReview {
		choices = append(choices, DecisionChoice{
			Value:       ExplicitReviewSentinel,
			Description: "Needs human review (only when item is genuinely ambiguous or cryptic)",
		})
	}
	return choices
}

func buildDecisionInput(
	chunk []categorizer.Item,
	categories []categorizer.Category,
	promptHints []string,
	examples []categorizer.Example,
	allowExplicitReview bool,
) string {
	var b strings.Builder
	b.WriteString("Categorize each numbered retail receipt item into the user's Monarch budget category.\n")
	if retailer := categorizer.RetailerName(chunk); retailer != "" {
		fmt.Fprintf(&b, "Retailer: %s\n", retailer)
	}

	b.WriteString("\nCategory definitions:\n")
	for _, cat := range categories {
		if g := strings.TrimSpace(cat.GroupName); g != "" {
			fmt.Fprintf(&b, "- %s (%s)\n", cat.Name, g)
		} else {
			fmt.Fprintf(&b, "- %s\n", cat.Name)
		}
	}

	var cleanHints []string
	for _, hint := range promptHints {
		if trimmed := strings.TrimSpace(hint); trimmed != "" {
			cleanHints = append(cleanHints, trimmed)
		}
	}
	if len(cleanHints) > 0 {
		b.WriteString("\nUser instructions:\n")
		for _, hint := range cleanHints {
			fmt.Fprintf(&b, "- %s\n", hint)
		}
	}

	if len(examples) > 0 {
		b.WriteString("\nConfirmed user categorization examples:\n")
		for _, ex := range examples {
			fmt.Fprintf(&b, "- %q -> %s\n", ex.ItemName, ex.CategoryName)
		}
	}

	if allowExplicitReview {
		fmt.Fprintf(&b, "\nReview policy:\n- Choose %q ONLY if the item is genuinely ambiguous or cryptic and cannot be categorized reliably.\n", ExplicitReviewSentinel)
	}

	b.WriteString("\nReceipt items:\n")
	for i, it := range chunk {
		if rc := strings.TrimSpace(it.RetailerCategory); rc != "" {
			fmt.Fprintf(&b, "%d. %s [%s] ($%.2f)\n", i+1, it.Name, rc, it.Price)
		} else {
			fmt.Fprintf(&b, "%d. %s ($%.2f)\n", i+1, it.Name, it.Price)
		}
	}
	return b.String()
}

func mapDecisionAnswer(
	ans DecisionAnswer,
	catByID map[string]categorizer.Category,
	catByName map[string]categorizer.Category,
	allowExplicitReview bool,
) categorizer.ItemDecision {
	choice := strings.TrimSpace(ans.Choice)
	if allowExplicitReview && choice == ExplicitReviewSentinel {
		bestCat, bestProb, found := bestCategoryFromProbabilities(ans.Probabilities, catByID)
		if !found {
			return categorizer.ItemDecision{
				CategoryID:  "",
				Confidence:  0,
				NeedsReview: true,
			}
		}
		return categorizer.ItemDecision{
			CategoryID:   bestCat.ID,
			CategoryName: bestCat.Name,
			Confidence:   clampUnitInterval(bestProb),
			NeedsReview:  true,
		}
	}

	if cat, ok := catByID[choice]; ok {
		return categorizer.ItemDecision{
			CategoryID:   cat.ID,
			CategoryName: cat.Name,
			Confidence:   resolveAnswerConfidence(ans, choice),
		}
	}
	if cat, ok := catByName[strings.ToLower(choice)]; ok {
		return categorizer.ItemDecision{
			CategoryID:   cat.ID,
			CategoryName: cat.Name,
			Confidence:   resolveAnswerConfidence(ans, choice),
		}
	}
	return categorizer.ItemDecision{NeedsReview: true}
}

func bestCategoryFromProbabilities(probs map[string]float64, catByID map[string]categorizer.Category) (categorizer.Category, float64, bool) {
	var bestCat categorizer.Category
	var bestProb float64
	found := false
	for rawID, prob := range probs {
		id := strings.TrimSpace(rawID)
		if id == "" || id == ExplicitReviewSentinel || math.IsNaN(prob) || math.IsInf(prob, 0) || prob < 0 {
			continue
		}
		cat, ok := catByID[id]
		if !ok {
			continue
		}
		if !found || prob > bestProb || (prob == bestProb && cat.ID < bestCat.ID) {
			bestCat = cat
			bestProb = prob
			found = true
		}
	}
	return bestCat, bestProb, found
}

// buildUniqueCategoryNameMap indexes categories by trimmed lowercase name,
// excluding any name shared by multiple categories so ambiguous name answers fail closed.
func buildUniqueCategoryNameMap(categories []categorizer.Category) map[string]categorizer.Category {
	byName := make(map[string]categorizer.Category, len(categories))
	seen := make(map[string]bool, len(categories))
	for _, cat := range categories {
		key := strings.ToLower(strings.TrimSpace(cat.Name))
		if key == "" {
			continue
		}
		if seen[key] {
			delete(byName, key)
			continue
		}
		seen[key] = true
		byName[key] = cat
	}
	return byName
}

func allowedCategoriesForChoices(
	choices []DecisionChoice,
	allByID map[string]categorizer.Category,
	uniqueByName map[string]categorizer.Category,
) (map[string]categorizer.Category, map[string]categorizer.Category) {
	byID := make(map[string]categorizer.Category, len(choices))
	byName := make(map[string]categorizer.Category, len(choices))
	for _, ch := range choices {
		if ch.Value == ExplicitReviewSentinel {
			continue
		}
		if cat, ok := allByID[ch.Value]; ok {
			byID[cat.ID] = cat
			key := strings.ToLower(strings.TrimSpace(cat.Name))
			if uniqueCat, unique := uniqueByName[key]; unique && uniqueCat.ID == cat.ID {
				byName[key] = cat
			}
		}
	}
	return byID, byName
}

func resolveAnswerConfidence(ans DecisionAnswer, trimmedChoice string) float64 {
	if ans.HasConfidence {
		return clampUnitInterval(ans.Confidence)
	}
	conf := ans.Confidence
	if conf <= 0 && len(ans.Probabilities) > 0 {
		if p, ok := ans.Probabilities[ans.Choice]; ok {
			conf = p
		} else if p, ok := ans.Probabilities[trimmedChoice]; ok {
			conf = p
		}
	}
	return clampUnitInterval(conf)
}

func clampUnitInterval(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
