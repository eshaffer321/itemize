package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients/llmerr"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

func discardDecisionsLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestNewDecisionsClient_ModelValidationAndInfo(t *testing.T) {
	t.Run("default endpoint defaults empty model and explicit review", func(t *testing.T) {
		c, err := NewDecisionsClient("sk-test", "", "", nil, nil)
		require.NoError(t, err)
		info := c.Info()
		assert.Equal(t, "openai-decisions", info.Provider)
		assert.Equal(t, DefaultDecisionsModel, info.Model)
		assert.InDelta(t, DecisionsThresholdWithReview, info.DefaultReviewThreshold, 1e-9)
		assert.True(t, info.UsesExamples)
		assert.True(t, info.DefaultExplicitReview)
		assert.Equal(t, "", c.Endpoint())

		detail, err := c.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "key configured (offline)", detail)
	})

	t.Run("default endpoint rejects unsupported model", func(t *testing.T) {
		_, err := NewDecisionsClient("sk-test", "https://api.openai.com/v1/", "gpt-4o-mini", nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "gpt-4o-mini")
		assert.Contains(t, err.Error(), DefaultDecisionsModel)
	})

	t.Run("explicitReview false switches default review threshold to 0.70", func(t *testing.T) {
		explicitOff := false
		c, err := NewDecisionsClient("sk-test", "", "", &explicitOff, nil)
		require.NoError(t, err)
		info := c.Info()
		assert.False(t, info.DefaultExplicitReview)
		assert.InDelta(t, DecisionsThresholdNoReview, info.DefaultReviewThreshold, 1e-9)
	})

	t.Run("custom endpoint allows arbitrary model and scrubs endpoint", func(t *testing.T) {
		c, err := NewDecisionsClient("", "http://user:pass@localhost:8080/v1/?api_key=secret#frag", "custom-decisions-v1", nil, nil)
		require.NoError(t, err)
		assert.Equal(t, "custom-decisions-v1", c.Info().Model)
		assert.Equal(t, "http://localhost:8080/v1", c.Endpoint())

		detail, err := c.CheckOffline()
		require.NoError(t, err)
		assert.Equal(t, "custom endpoint configured (offline)", detail)
	})

	t.Run("default endpoint without key fails CheckOffline", func(t *testing.T) {
		c, err := NewDecisionsClient("", "", "", nil, nil)
		require.NoError(t, err)
		_, err = c.CheckOffline()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "OPENAI_API_KEY")
	})
}

func TestDecisionsClient_HealthCheck(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "/models", r.URL.Path)
			assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"gpt-6-luna"}]}`)
		}))
		defer srv.Close()

		c, err := NewDecisionsClient("test-key", srv.URL, "", nil, discardDecisionsLogger())
		require.NoError(t, err)
		require.NoError(t, c.HealthCheck(context.Background()))
	})

	t.Run("unauthorized returns APIError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"bad key","type":"invalid_request_error","code":"invalid_api_key"}}`)
		}))
		defer srv.Close()

		c, err := NewDecisionsClient("bad-key", srv.URL, "", nil, discardDecisionsLogger())
		require.NoError(t, err)
		err = c.HealthCheck(context.Background())
		require.Error(t, err)
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, http.StatusUnauthorized, apiErr.StatusCode)
	})
}

func TestDecisionsClient_Classify_EdgeCases(t *testing.T) {
	t.Run("empty items returns empty response with zero API calls", func(t *testing.T) {
		c, err := NewDecisionsClient("test-key", "http://localhost:1", "", nil, discardDecisionsLogger())
		require.NoError(t, err)

		resp, err := c.Classify(context.Background(), categorizer.ClassifyRequest{
			Categories: []categorizer.Category{{ID: "cat_1", Name: "Groceries"}},
		})
		require.NoError(t, err)
		assert.Empty(t, resp.Decisions)
		assert.Equal(t, 0, resp.Usage.APICalls)
		assert.Equal(t, DefaultDecisionsModel, resp.Model)
	})

	t.Run("zero categories returns explicit error", func(t *testing.T) {
		c, err := NewDecisionsClient("test-key", "http://localhost:1", "", nil, discardDecisionsLogger())
		require.NoError(t, err)

		_, err = c.Classify(context.Background(), categorizer.ClassifyRequest{
			Items: []categorizer.Item{{Name: "Milk", Price: 4.50}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no active Monarch categories")
	})

	t.Run("single category without explicit review short-circuits locally", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		c, err := NewDecisionsClient("test-key", srv.URL, "", nil, discardDecisionsLogger())
		require.NoError(t, err)

		resp, err := c.Classify(context.Background(), categorizer.ClassifyRequest{
			Items: []categorizer.Item{
				{Name: "Milk", Price: 4.50},
				{Name: "Bread", Price: 3.00},
			},
			Categories:          []categorizer.Category{{ID: "cat_groc", Name: "Groceries"}},
			AllowExplicitReview: false,
		})
		require.NoError(t, err)
		assert.Equal(t, int32(0), calls.Load())
		assert.Equal(t, 0, resp.Usage.APICalls)
		require.Len(t, resp.Decisions, 2)
		for _, d := range resp.Decisions {
			assert.Equal(t, "cat_groc", d.CategoryID)
			assert.Equal(t, "Groceries", d.CategoryName)
			assert.InDelta(t, 1.0, d.Confidence, 1e-9)
			assert.False(t, d.NeedsReview)
		}
	})

	t.Run("single category with explicit review sends 2 choices including sentinel", func(t *testing.T) {
		var (
			mu        sync.Mutex
			captured  DecisionsRequest
			decodeErr error
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req DecisionsRequest
			err := json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			if err != nil {
				decodeErr = err
				mu.Unlock()
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			captured = req
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"answers": [{"name": "item_1", "choice": "cat_groc", "confidence": 0.91}],
				"usage": {"input_tokens": 50, "output_tokens": 0, "total_tokens": 50}
			}`)
		}))
		defer srv.Close()

		c, err := NewDecisionsClient("test-key", srv.URL, "", nil, discardDecisionsLogger())
		require.NoError(t, err)

		resp, err := c.Classify(context.Background(), categorizer.ClassifyRequest{
			Items:               []categorizer.Item{{Name: "Milk", Price: 4.50}},
			Categories:          []categorizer.Category{{ID: "cat_groc", Name: "Groceries"}},
			AllowExplicitReview: true,
		})
		require.NoError(t, err)
		mu.Lock()
		gotErr := decodeErr
		gotCaptured := captured
		mu.Unlock()
		require.NoError(t, gotErr)
		require.Len(t, gotCaptured.Questions, 1)
		require.Len(t, gotCaptured.Questions[0].Choices, 2)
		assert.Equal(t, "cat_groc", gotCaptured.Questions[0].Choices[0].Value)
		assert.Equal(t, ExplicitReviewSentinel, gotCaptured.Questions[0].Choices[1].Value)
		require.Len(t, resp.Decisions, 1)
		assert.Equal(t, "cat_groc", resp.Decisions[0].CategoryID)
		assert.False(t, resp.Decisions[0].NeedsReview)
	})
}

func TestDecisionsClient_Classify_ChunkingAt400AndCustomBatch(t *testing.T) {
	makeItems := func(n int) []categorizer.Item {
		items := make([]categorizer.Item, n)
		for i := range items {
			items[i] = categorizer.Item{
				Name:     fmt.Sprintf("Item %03d", i),
				Price:    float64(i+1) * 0.5,
				Provider: "Walmart",
			}
		}
		return items
	}
	cats := []categorizer.Category{
		{ID: "cat_groc", Name: "Groceries", GroupName: "Food"},
		{ID: "cat_home", Name: "Household Supplies", GroupName: "Home"},
	}

	t.Run("405 items chunk at 400 and 5", func(t *testing.T) {
		var (
			mu         sync.Mutex
			chunkSizes []int
			decodeErr  error
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req DecisionsRequest
			err := json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			if err != nil {
				decodeErr = err
				mu.Unlock()
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			chunkSizes = append(chunkSizes, len(req.Questions))
			mu.Unlock()

			answers := make([]map[string]any, len(req.Questions))
			for i, q := range req.Questions {
				choice := "cat_groc"
				if i%2 == 1 {
					choice = "cat_home"
				}
				answers[i] = map[string]any{
					"name":       q.Name,
					"choice":     choice,
					"confidence": 0.9,
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": answers,
				"usage": map[string]any{
					"input_tokens":         100,
					"input_tokens_details": map[string]int{"cached_tokens": 25},
					"output_tokens":        0,
					"total_tokens":         100,
				},
			})
		}))
		defer srv.Close()

		c, err := NewDecisionsClient("test-key", srv.URL, "", nil, discardDecisionsLogger())
		require.NoError(t, err)

		resp, err := c.Classify(context.Background(), categorizer.ClassifyRequest{
			Items:        makeItems(405),
			Categories:   cats,
			MaxBatchSize: 500, // clamped to MaxDecisionsBatchSize (400)
		})
		require.NoError(t, err)
		mu.Lock()
		gotErr := decodeErr
		gotSizes := append([]int(nil), chunkSizes...)
		mu.Unlock()
		require.NoError(t, gotErr)
		assert.Equal(t, []int{400, 5}, gotSizes)
		assert.Equal(t, 2, resp.Usage.APICalls)
		assert.Equal(t, 200, resp.Usage.InputTokens)
		assert.Equal(t, 50, resp.Usage.CachedInputTokens)
		require.Len(t, resp.Decisions, 405)
		assert.Equal(t, "cat_groc", resp.Decisions[0].CategoryID)
		assert.Equal(t, "cat_home", resp.Decisions[1].CategoryID)
		assert.Equal(t, "cat_groc", resp.Decisions[404].CategoryID)
	})

	t.Run("custom MaxBatchSize < 400 overrides default chunk size", func(t *testing.T) {
		var (
			mu         sync.Mutex
			chunkSizes []int
			decodeErr  error
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req DecisionsRequest
			err := json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			if err != nil {
				decodeErr = err
				mu.Unlock()
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			chunkSizes = append(chunkSizes, len(req.Questions))
			mu.Unlock()
			answers := make([]map[string]any, len(req.Questions))
			for i, q := range req.Questions {
				answers[i] = map[string]any{"name": q.Name, "choice": "cat_groc", "confidence": 0.85}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"answers": answers})
		}))
		defer srv.Close()

		c, err := NewDecisionsClient("test-key", srv.URL, "", nil, discardDecisionsLogger())
		require.NoError(t, err)

		resp, err := c.Classify(context.Background(), categorizer.ClassifyRequest{
			Items:        makeItems(5),
			Categories:   cats,
			MaxBatchSize: 2,
		})
		require.NoError(t, err)
		mu.Lock()
		gotErr := decodeErr
		gotSizes := append([]int(nil), chunkSizes...)
		mu.Unlock()
		require.NoError(t, gotErr)
		assert.Equal(t, []int{2, 2, 1}, gotSizes)
		assert.Equal(t, 3, resp.Usage.APICalls)
		require.Len(t, resp.Decisions, 5)
	})
}

func TestDecisionsClient_Classify_PerChunkRetryAndTerminal429(t *testing.T) {
	cats := []categorizer.Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_home", Name: "Household Supplies"},
	}

	t.Run("retries only failing chunk on transient 500", func(t *testing.T) {
		var (
			mu        sync.Mutex
			reqNum    int
			seenItems [][]string
			decodeErr error
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req DecisionsRequest
			err := json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			if err != nil {
				decodeErr = err
				mu.Unlock()
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			reqNum++
			n := reqNum
			seenItems = append(seenItems, []string{req.Questions[0].Instructions})
			mu.Unlock()

			if n == 2 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"error":{"message":"transient boom","type":"server_error"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": []map[string]any{
					{"name": "item_1", "choice": "cat_groc", "confidence": 0.9},
				},
			})
		}))
		defer srv.Close()

		c, err := NewDecisionsClient("test-key", srv.URL, "", nil, discardDecisionsLogger())
		require.NoError(t, err)

		resp, err := c.Classify(context.Background(), categorizer.ClassifyRequest{
			Items: []categorizer.Item{
				{Name: "Milk", Price: 4.0},
				{Name: "Bread", Price: 3.0},
			},
			Categories:   cats,
			MaxBatchSize: 1,
		})
		require.NoError(t, err)
		mu.Lock()
		gotErr := decodeErr
		gotReqNum := reqNum
		gotSeen := append([][]string(nil), seenItems...)
		mu.Unlock()
		require.NoError(t, gotErr)
		assert.Equal(t, 3, gotReqNum)
		assert.Equal(t, 2, resp.Usage.APICalls)
		assert.Contains(t, gotSeen[0][0], "Milk")
		assert.Contains(t, gotSeen[1][0], "Bread")
		assert.Contains(t, gotSeen[2][0], "Bread")
		require.Len(t, resp.Decisions, 2)
		assert.Equal(t, "cat_groc", resp.Decisions[0].CategoryID)
		assert.Equal(t, "cat_groc", resp.Decisions[1].CategoryID)
	})

	t.Run("terminal 429 insufficient_quota is not retried", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"You exceeded your current quota","type":"insufficient_quota","code":"insufficient_quota"}}`)
		}))
		defer srv.Close()

		c, err := NewDecisionsClient("test-key", srv.URL, "", nil, discardDecisionsLogger())
		require.NoError(t, err)

		_, err = c.Classify(context.Background(), categorizer.ClassifyRequest{
			Items:      []categorizer.Item{{Name: "Milk", Price: 4.0}},
			Categories: cats,
		})
		require.Error(t, err)
		assert.Equal(t, int32(1), attempts.Load())

		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
		assert.False(t, apiErr.IsRetryable())
	})
}

func TestDecisionsClient_Classify_ShortlistOver254AndSentinelPinned(t *testing.T) {
	cats := make([]categorizer.Category, 260)
	for i := range cats {
		cats[i] = categorizer.Category{
			ID:   fmt.Sprintf("cat_%03d", i),
			Name: fmt.Sprintf("Category %03d", i),
		}
	}
	cats[258] = categorizer.Category{
		ID:        "cat_usb_tech",
		Name:      "Electronics & Cables",
		GroupName: "Tech",
	}

	var (
		mu        sync.Mutex
		captured  DecisionsRequest
		decodeErr error
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req DecisionsRequest
		err := json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		if err != nil {
			decodeErr = err
			mu.Unlock()
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		captured = req
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": []map[string]any{
				{"name": "item_1", "choice": "cat_usb_tech", "confidence": 0.93},
			},
		})
	}))
	defer srv.Close()

	c, err := NewDecisionsClient("test-key", srv.URL, "", nil, discardDecisionsLogger())
	require.NoError(t, err)

	resp, err := c.Classify(context.Background(), categorizer.ClassifyRequest{
		Items: []categorizer.Item{
			{Name: "USB-C Charger Cable", RetailerCategory: "Electronics", Price: 14.99, Provider: "Amazon"},
		},
		Categories:          cats,
		AllowExplicitReview: true,
		PromptHints:         []string{"Cables go in Electronics & Cables"},
		ExampleCandidates: []categorizer.Example{
			{ItemName: "Lightning Cable", CategoryID: "cat_usb_tech", CategoryName: "Electronics & Cables", Source: categorizer.SourceUser, HitCount: 3},
		},
		MaxFewShotExamples: 5,
	})
	require.NoError(t, err)
	mu.Lock()
	gotErr := decodeErr
	gotCaptured := captured
	mu.Unlock()
	require.NoError(t, gotErr)
	require.Len(t, gotCaptured.Questions, 1)

	choices := gotCaptured.Questions[0].Choices
	require.Len(t, choices, MaxDecisionsChoices)
	assert.Equal(t, ExplicitReviewSentinel, choices[len(choices)-1].Value)

	var foundTech bool
	for _, ch := range choices[:len(choices)-1] {
		if ch.Value == "cat_usb_tech" {
			foundTech = true
			assert.Equal(t, "Electronics & Cables", ch.Description)
		}
	}
	assert.True(t, foundTech, "shortlist must retain relevant lexical/example match")
	assert.Contains(t, gotCaptured.Input, "Retailer: Amazon")
	assert.Contains(t, gotCaptured.Input, "Cables go in Electronics & Cables")
	assert.Contains(t, gotCaptured.Input, "Lightning Cable")
	assert.Contains(t, gotCaptured.Input, ExplicitReviewSentinel)
	assert.Equal(t, "cat_usb_tech", resp.Decisions[0].CategoryID)
}

func TestDecisionsClient_Classify_ShortlistChoiceValidationAndErrors(t *testing.T) {
	t.Run("rejects active category omitted from shortlist on direct choice and sentinel probabilities", func(t *testing.T) {
		cats := make([]categorizer.Category, 260)
		for i := range cats {
			cats[i] = categorizer.Category{
				ID:   fmt.Sprintf("cat_%03d", i),
				Name: fmt.Sprintf("Category %03d", i),
			}
		}
		// Pick the last category which will not be in the top-254 shortlist for "Milk".
		excluded := cats[259]
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": []map[string]any{
					{"name": "item_1", "choice": excluded.ID, "confidence": 0.95},
					{
						"name":       "item_2",
						"choice":     ExplicitReviewSentinel,
						"confidence": 0.40,
						"probabilities": map[string]float64{
							ExplicitReviewSentinel: 0.40,
							excluded.ID:            0.90,
						},
					},
				},
			})
		}))
		defer srv.Close()

		c, err := NewDecisionsClient("test-key", srv.URL, "", nil, discardDecisionsLogger())
		require.NoError(t, err)

		resp, err := c.Classify(context.Background(), categorizer.ClassifyRequest{
			Items: []categorizer.Item{
				{Name: "Milk", Price: 4.00},
				{Name: "Bread", Price: 3.00},
			},
			Categories:          cats,
			AllowExplicitReview: true,
		})
		require.NoError(t, err)
		require.Len(t, resp.Decisions, 2)
		assert.Equal(t, "", resp.Decisions[0].CategoryID)
		assert.True(t, resp.Decisions[0].NeedsReview)
		assert.Equal(t, "", resp.Decisions[1].CategoryID)
		assert.True(t, resp.Decisions[1].NeedsReview)
	})

	t.Run("non-2xx with truncated body still returns typed APIError with status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "partial")
		}))
		defer srv.Close()

		c, err := NewDecisionsClient("bad-key", srv.URL, "", nil, discardDecisionsLogger())
		require.NoError(t, err)

		_, err = c.CreateDecisions(context.Background(), DecisionsRequest{
			Input:     "test",
			Questions: []DecisionQuestion{{Type: "choice", Name: "q1", Choices: []DecisionChoice{{Value: "a"}, {Value: "b"}}}},
		})
		require.Error(t, err)
		var apiErr *llmerr.APIError
		require.True(t, errors.As(err, &apiErr))
		assert.Equal(t, http.StatusUnauthorized, apiErr.StatusCode)
	})
}

func TestDecisionsClient_Classify_SentinelFallbacks(t *testing.T) {
	cats := []categorizer.Category{
		{ID: "cat_a", Name: "Alpha"},
		{ID: "cat_b", Name: "Beta"},
		{ID: "cat_groc", Name: "Groceries"},
	}

	t.Run("map probabilities selects highest valid category with deterministic ID tie-break", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"answers": {
					"item_1": {
						"choice": "__itemize_needs_review__",
						"confidence": 0.61,
						"probabilities": {
							"__itemize_needs_review__": 0.61,
							"unknown_cat": 0.99,
							"cat_b": 0.20,
							"cat_a": 0.20
						}
					},
					"item_2": {
						"choice": "__itemize_needs_review__",
						"probability": 0.55,
						"probabilities": {
							"__itemize_needs_review__": 0.55,
							"cat_groc": 0.35,
							"cat_a": 0.10
						}
					}
				}
			}`)
		}))
		defer srv.Close()

		c, err := NewDecisionsClient("test-key", srv.URL, "", nil, discardDecisionsLogger())
		require.NoError(t, err)

		resp, err := c.Classify(context.Background(), categorizer.ClassifyRequest{
			Items: []categorizer.Item{
				{Name: "Mystery Bundle", Price: 19.99},
				{Name: "GV ITEM 9912", Price: 4.50},
			},
			Categories:          cats,
			AllowExplicitReview: true,
		})
		require.NoError(t, err)
		require.Len(t, resp.Decisions, 2)

		assert.Equal(t, "cat_a", resp.Decisions[0].CategoryID)
		assert.Equal(t, "Alpha", resp.Decisions[0].CategoryName)
		assert.InDelta(t, 0.20, resp.Decisions[0].Confidence, 1e-9)
		assert.True(t, resp.Decisions[0].NeedsReview)

		assert.Equal(t, "cat_groc", resp.Decisions[1].CategoryID)
		assert.Equal(t, "Groceries", resp.Decisions[1].CategoryName)
		assert.InDelta(t, 0.35, resp.Decisions[1].Confidence, 1e-9)
		assert.True(t, resp.Decisions[1].NeedsReview)
	})

	t.Run("array probabilities selects highest valid category", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"answers": [{
					"type": "choice",
					"name": "item_1",
					"choice": "__itemize_needs_review__",
					"confidence": 0.58,
					"probabilities": [
						{"value": "__itemize_needs_review__", "probability": 0.58},
						{"value": "cat_b", "probability": 0.28},
						{"value": "cat_a", "probability": 0.14}
					]
				}]
			}`)
		}))
		defer srv.Close()

		c, err := NewDecisionsClient("test-key", srv.URL, "", nil, discardDecisionsLogger())
		require.NoError(t, err)

		resp, err := c.Classify(context.Background(), categorizer.ClassifyRequest{
			Items:               []categorizer.Item{{Name: "Ambiguous Item", Price: 9.99}},
			Categories:          cats,
			AllowExplicitReview: true,
		})
		require.NoError(t, err)
		require.Len(t, resp.Decisions, 1)
		assert.Equal(t, "cat_b", resp.Decisions[0].CategoryID)
		assert.Equal(t, "Beta", resp.Decisions[0].CategoryName)
		assert.InDelta(t, 0.28, resp.Decisions[0].Confidence, 1e-9)
		assert.True(t, resp.Decisions[0].NeedsReview)
	})

	t.Run("empty probabilities sentinel fallback leaves item unassigned with NeedsReview", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"answers": [{
					"name": "item_1",
					"choice": "__itemize_needs_review__",
					"confidence": 0.72
				}]
			}`)
		}))
		defer srv.Close()

		c, err := NewDecisionsClient("test-key", srv.URL, "", nil, discardDecisionsLogger())
		require.NoError(t, err)

		resp, err := c.Classify(context.Background(), categorizer.ClassifyRequest{
			Items:               []categorizer.Item{{Name: "Cryptic Item", Price: 5.00}},
			Categories:          cats,
			AllowExplicitReview: true,
		})
		require.NoError(t, err)
		require.Len(t, resp.Decisions, 1)
		assert.Equal(t, "", resp.Decisions[0].CategoryID)
		assert.Equal(t, 0.0, resp.Decisions[0].Confidence)
		assert.True(t, resp.Decisions[0].NeedsReview)
	})
}

func TestParseDecisionsResponse_VariantsAndErrors(t *testing.T) {
	t.Run("array answers with array probabilities and probability fallback", func(t *testing.T) {
		raw := []byte(`{
			"model": "gpt-6-luna",
			"answers": [{
				"type": "choice",
				"name": "item_1",
				"choice": "cat_groc",
				"probability": 0.87,
				"probabilities": [
					{"value": "cat_groc", "probability": 0.87},
					{"value": "cat_home", "probability": 0.13}
				]
			}],
			"usage": {
				"input_tokens": 140,
				"output_tokens": 2,
				"total_tokens": 142,
				"input_tokens_details": {"cached_tokens": 40}
			}
		}`)
		parsed, err := ParseDecisionsResponse(raw)
		require.NoError(t, err)
		assert.Equal(t, "gpt-6-luna", parsed.Model)
		assert.Equal(t, 140, parsed.Usage.InputTokens)
		assert.Equal(t, 40, parsed.Usage.CachedInputTokens)
		assert.Equal(t, 2, parsed.Usage.OutputTokens)
		assert.Equal(t, 142, parsed.Usage.TotalTokens)

		ans := parsed.AnswersByName["item_1"]
		assert.Equal(t, "cat_groc", ans.Choice)
		assert.InDelta(t, 0.87, ans.Confidence, 1e-9)
		assert.InDelta(t, 0.13, ans.Probabilities["cat_home"], 1e-9)
	})

	t.Run("map answers with map probabilities", func(t *testing.T) {
		raw := []byte(`{
			"answers": {
				"item_1": {
					"choice": "cat_home",
					"probabilities": {"cat_home": 0.79, "cat_groc": 0.21}
				}
			}
		}`)
		parsed, err := ParseDecisionsResponse(raw)
		require.NoError(t, err)
		ans := parsed.AnswersByName["item_1"]
		assert.Equal(t, "item_1", ans.Name)
		assert.Equal(t, "cat_home", ans.Choice)
		assert.InDelta(t, 0.79, ans.Confidence, 1e-9)
	})

	t.Run("explicit zero confidence is preserved even when probability is high", func(t *testing.T) {
		raw := []byte(`{
			"answers": [{
				"name": "item_1",
				"choice": "cat_groc",
				"confidence": 0,
				"probabilities": {"cat_groc": 0.95, "cat_home": 0.05}
			}]
		}`)
		parsed, err := ParseDecisionsResponse(raw)
		require.NoError(t, err)
		ans := parsed.AnswersByName["item_1"]
		assert.True(t, ans.HasConfidence)
		assert.Equal(t, 0.0, ans.Confidence)
		assert.Equal(t, 0.0, resolveAnswerConfidence(ans, "cat_groc"))

		dec := mapDecisionAnswer(ans,
			map[string]categorizer.Category{"cat_groc": {ID: "cat_groc", Name: "Groceries"}},
			map[string]categorizer.Category{"groceries": {ID: "cat_groc", Name: "Groceries"}},
			false,
		)
		assert.Equal(t, 0.0, dec.Confidence)
	})

	t.Run("missing or malformed answers return error", func(t *testing.T) {
		_, err := ParseDecisionsResponse([]byte(`{}`))
		require.Error(t, err)
		_, err = ParseDecisionsResponse([]byte(`{"answers": null}`))
		require.Error(t, err)
		_, err = ParseDecisionsResponse([]byte(`{"answers": 42}`))
		require.Error(t, err)
		_, err = ParseDecisionsResponse([]byte(`not json`))
		require.Error(t, err)
	})
}

func TestDecisionsClient_RejectsUnofferedSentinelAndAmbiguousNames(t *testing.T) {
	t.Run("rejects explicit review sentinel when not offered", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{
				"model": "gpt-6-luna",
				"answers": [{
					"type": "choice",
					"name": "item_1",
					"choice": %q,
					"probabilities": {"cat_groc": 0.91, "cat_home": 0.09}
				}]
			}`, ExplicitReviewSentinel)
		}))
		defer srv.Close()

		c, err := NewDecisionsClient("sk-test", srv.URL, "gpt-6-luna", nil, discardDecisionsLogger())
		require.NoError(t, err)

		resp, err := c.Classify(context.Background(), categorizer.ClassifyRequest{
			Items:               []categorizer.Item{{Name: "Milk", Price: 3.99}},
			Categories:          []categorizer.Category{{ID: "cat_groc", Name: "Groceries"}, {ID: "cat_home", Name: "Home"}},
			AllowExplicitReview: false,
		})
		require.NoError(t, err)
		require.Len(t, resp.Decisions, 1)
		assert.Equal(t, "", resp.Decisions[0].CategoryID)
		assert.Equal(t, 0.0, resp.Decisions[0].Confidence)
		assert.True(t, resp.Decisions[0].NeedsReview)
	})

	t.Run("rejects ambiguous duplicate category name on full and shortlisted paths", func(t *testing.T) {
		var mu sync.Mutex
		var responseChoice string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			ch := responseChoice
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{
				"model": "gpt-6-luna",
				"answers": [{
					"type": "choice",
					"name": "item_1",
					"choice": %q,
					"confidence": 0.92
				}]
			}`, ch)
		}))
		defer srv.Close()

		c, err := NewDecisionsClient("sk-test", srv.URL, "gpt-6-luna", nil, discardDecisionsLogger())
		require.NoError(t, err)

		dupCats := []categorizer.Category{
			{ID: "cat_shop_personal", Name: "Shopping", GroupName: "Personal"},
			{ID: "cat_shop_household", Name: "Shopping", GroupName: "Household"},
			{ID: "cat_shop_other", Name: " shopping ", GroupName: "Other"},
			{ID: "cat_groc", Name: "Groceries", GroupName: "Food"},
		}

		// Duplicate name must fail closed on the static choice path.
		mu.Lock()
		responseChoice = "Shopping"
		mu.Unlock()
		resp, err := c.Classify(context.Background(), categorizer.ClassifyRequest{
			Items:               []categorizer.Item{{Name: "Shopping Tote", Price: 12.0}},
			Categories:          dupCats,
			AllowExplicitReview: true,
		})
		require.NoError(t, err)
		require.Len(t, resp.Decisions, 1)
		assert.Equal(t, "", resp.Decisions[0].CategoryID)
		assert.True(t, resp.Decisions[0].NeedsReview)

		// Exact ID still resolves cleanly when names collide.
		mu.Lock()
		responseChoice = "cat_shop_household"
		mu.Unlock()
		respID, err := c.Classify(context.Background(), categorizer.ClassifyRequest{
			Items:               []categorizer.Item{{Name: "Shopping Tote", Price: 12.0}},
			Categories:          dupCats,
			AllowExplicitReview: true,
		})
		require.NoError(t, err)
		require.Len(t, respID.Decisions, 1)
		assert.Equal(t, "cat_shop_household", respID.Decisions[0].CategoryID)
		assert.False(t, respID.Decisions[0].NeedsReview)

		// >254 categories exercises the shortlisted path; duplicate name must still fail closed.
		manyCats := append([]categorizer.Category(nil), dupCats...)
		for i := 0; i < 260; i++ {
			manyCats = append(manyCats, categorizer.Category{
				ID:   fmt.Sprintf("cat_extra_%03d", i),
				Name: fmt.Sprintf("Extra Category %03d", i),
			})
		}
		mu.Lock()
		responseChoice = "Shopping"
		mu.Unlock()
		respShortlist, err := c.Classify(context.Background(), categorizer.ClassifyRequest{
			Items:               []categorizer.Item{{Name: "Shopping Tote", Price: 12.0}},
			Categories:          manyCats,
			AllowExplicitReview: true,
		})
		require.NoError(t, err)
		require.Len(t, respShortlist.Decisions, 1)
		assert.Equal(t, "", respShortlist.Decisions[0].CategoryID)
		assert.True(t, respShortlist.Decisions[0].NeedsReview)
	})
}
