package handlers_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/api/handlers"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

func TestOrdersHandler_List(t *testing.T) {
	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		handler := handlers.NewOrdersHandler(nil, nil)
		req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
		rec := httptest.NewRecorder()

		handler.List(rec, req)

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
		assert.Equal(t, "storage is not configured", apiErr.Message)
	})

	t.Run("returns empty list when no orders", func(t *testing.T) {
		repo := storage.NewMockRepository()
		handler := handlers.NewOrdersHandler(repo, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
		rec := httptest.NewRecorder()

		handler.List(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

		var response dto.OrderListResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Empty(t, response.Orders)
		assert.Equal(t, 0, response.TotalCount)
		assert.Equal(t, 50, response.Limit) // default limit
		assert.Equal(t, 0, response.Offset)
	})

	t.Run("returns orders from repository", func(t *testing.T) {
		repo := storage.NewMockRepository()
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:     "ORDER-1",
			Provider:    "walmart",
			OrderDate:   time.Now(),
			ProcessedAt: time.Now(),
			OrderTotal:  100.50,
			Status:      "success",
			ItemCount:   3,
			Items: []storage.OrderItem{
				{Name: "Milk", Quantity: 1, UnitPrice: 3.99, TotalPrice: 3.99, Category: "Groceries"},
			},
		})
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:     "ORDER-2",
			Provider:    "costco",
			OrderDate:   time.Now(),
			ProcessedAt: time.Now(),
			OrderTotal:  250.00,
			Status:      "success",
			ItemCount:   5,
		})

		handler := handlers.NewOrdersHandler(repo, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
		rec := httptest.NewRecorder()

		handler.List(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.OrderListResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Equal(t, 2, response.TotalCount)
		assert.Len(t, response.Orders, 2)
	})

	t.Run("filters by provider", func(t *testing.T) {
		repo := storage.NewMockRepository()
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:  "ORDER-1",
			Provider: "walmart",
			Status:   "success",
		})
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:  "ORDER-2",
			Provider: "costco",
			Status:   "success",
		})

		handler := handlers.NewOrdersHandler(repo, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/orders?provider=walmart", nil)
		rec := httptest.NewRecorder()

		handler.List(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.OrderListResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Equal(t, 1, response.TotalCount)
		assert.Equal(t, "walmart", response.Orders[0].Provider)
	})

	t.Run("filters by status", func(t *testing.T) {
		repo := storage.NewMockRepository()
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:  "ORDER-1",
			Provider: "walmart",
			Status:   "success",
		})
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:  "ORDER-2",
			Provider: "walmart",
			Status:   "failed",
		})

		handler := handlers.NewOrdersHandler(repo, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/orders?status=failed", nil)
		rec := httptest.NewRecorder()

		handler.List(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.OrderListResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Equal(t, 1, response.TotalCount)
		assert.Equal(t, "failed", response.Orders[0].Status)
	})

	t.Run("respects pagination params", func(t *testing.T) {
		repo := storage.NewMockRepository()
		for i := 0; i < 10; i++ {
			repo.AddRecord(&storage.ProcessingRecord{
				OrderID:  "ORDER-" + string(rune('A'+i)),
				Provider: "walmart",
				Status:   "success",
			})
		}

		handler := handlers.NewOrdersHandler(repo, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/orders?limit=3&offset=2", nil)
		rec := httptest.NewRecorder()

		handler.List(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.OrderListResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Equal(t, 10, response.TotalCount)
		assert.Len(t, response.Orders, 3)
		assert.Equal(t, 3, response.Limit)
		assert.Equal(t, 2, response.Offset)
	})
}

func TestOrdersHandler_Get(t *testing.T) {
	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		handler := handlers.NewOrdersHandler(nil, nil)
		req := httptest.NewRequest(http.MethodGet, "/api/orders/ORDER-123", nil)
		req = req.WithContext(setChiURLParam(req.Context(), "id", "ORDER-123"))
		rec := httptest.NewRecorder()

		handler.Get(rec, req)

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
		assert.Equal(t, "storage is not configured", apiErr.Message)
	})

	t.Run("returns 400 on malformed percent-encoded order ID", func(t *testing.T) {
		handler := handlers.NewOrdersHandler(storage.NewMockRepository(), nil)
		req := httptest.NewRequest(http.MethodGet, "/api/orders/ORD-1", nil)
		req.URL.RawPath = "/api/orders/%ZZ"
		req = req.WithContext(setChiURLParam(req.Context(), "id", "%ZZ"))
		rec := httptest.NewRecorder()

		handler.Get(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code)
		assert.Equal(t, "invalid order ID encoding", apiErr.Message)
	})

	t.Run("returns order by ID", func(t *testing.T) {
		repo := storage.NewMockRepository()
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:     "ORDER-123",
			Provider:    "walmart",
			OrderDate:   time.Date(2024, 1, 15, 0, 0, 0, 0, time.UTC),
			ProcessedAt: time.Date(2024, 1, 16, 10, 30, 0, 0, time.UTC),
			OrderTotal:  150.00,
			Status:      "success",
			ItemCount:   2,
			Items: []storage.OrderItem{
				{Name: "Milk", Quantity: 2, UnitPrice: 3.99, TotalPrice: 7.98, Category: "Groceries"},
				{Name: "Bread", Quantity: 1, UnitPrice: 2.50, TotalPrice: 2.50, Category: "Groceries"},
			},
			Splits: []storage.SplitDetail{
				{CategoryID: "cat-1", CategoryName: "Groceries", Amount: 10.48},
			},
		})

		handler := handlers.NewOrdersHandler(repo, nil)

		// Set up chi router context for URL params
		req := httptest.NewRequest(http.MethodGet, "/api/orders/ORDER-123", nil)
		req = req.WithContext(setChiURLParam(req.Context(), "id", "ORDER-123"))

		rec := httptest.NewRecorder()

		handler.Get(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)

		var response dto.OrderResponse
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Equal(t, "ORDER-123", response.OrderID)
		assert.Equal(t, "walmart", response.Provider)
		assert.Equal(t, 150.00, response.OrderTotal)
		assert.Len(t, response.Items, 2)
		assert.Len(t, response.Splits, 1)
	})

	t.Run("does not report a match confidence", func(t *testing.T) {
		// Nothing computes a match confidence, so the order response must not
		// carry one, even when a stored row has a stale value.
		repo := storage.NewMockRepository()
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:         "ORDER-CONF",
			Provider:        "walmart",
			OrderDate:       time.Date(2024, 1, 15, 0, 0, 0, 0, time.UTC),
			ProcessedAt:     time.Date(2024, 1, 16, 10, 30, 0, 0, time.UTC),
			Status:          "success",
			MatchConfidence: 1.0,
		})

		handler := handlers.NewOrdersHandler(repo, nil)
		req := httptest.NewRequest(http.MethodGet, "/api/orders/ORDER-CONF", nil)
		req = req.WithContext(setChiURLParam(req.Context(), "id", "ORDER-CONF"))
		rec := httptest.NewRecorder()

		handler.Get(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var raw map[string]json.RawMessage
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&raw))
		assert.Contains(t, raw, "order_id")
		assert.NotContains(t, raw, "match_confidence")
	})

	t.Run("returns 404 for non-existent order", func(t *testing.T) {
		repo := storage.NewMockRepository()
		handler := handlers.NewOrdersHandler(repo, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/orders/NONEXISTENT", nil)
		req = req.WithContext(setChiURLParam(req.Context(), "id", "NONEXISTENT"))

		rec := httptest.NewRecorder()

		handler.Get(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)

		var response dto.APIError
		err := json.NewDecoder(rec.Body).Decode(&response)
		require.NoError(t, err)

		assert.Equal(t, dto.ErrCodeNotFound, response.Code)
	})
}

func TestOrdersHandler_List_QueryParamHardening(t *testing.T) {
	t.Run("clamps negative offset and limit", func(t *testing.T) {
		repo := storage.NewMockRepository()
		repo.AddRecord(&storage.ProcessingRecord{
			OrderID:    "ORDER-1",
			Provider:   "walmart",
			OrderTotal: 10.00,
			Status:     "success",
		})
		handler := handlers.NewOrdersHandler(repo, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/orders?limit=-5&offset=-5", nil)
		rec := httptest.NewRecorder()

		handler.List(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		var response dto.OrderListResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&response))
		assert.Equal(t, 0, response.Offset)
		assert.Equal(t, 50, response.Limit)
		assert.Len(t, response.Orders, 1)
	})

	t.Run("invalid order_desc preserves default DESC sorting", func(t *testing.T) {
		repo := storage.NewMockRepository()
		repo.AddRecord(&storage.ProcessingRecord{OrderID: "LOW", Provider: "walmart", OrderTotal: 10.00})
		repo.AddRecord(&storage.ProcessingRecord{OrderID: "HIGH", Provider: "walmart", OrderTotal: 99.00})
		handler := handlers.NewOrdersHandler(repo, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/orders?order_by=total&order_desc=garbage", nil)
		rec := httptest.NewRecorder()

		handler.List(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		var response dto.OrderListResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&response))
		require.Len(t, response.Orders, 2)
		assert.Equal(t, "HIGH", response.Orders[0].OrderID)
		assert.Equal(t, "LOW", response.Orders[1].OrderID)
	})

	t.Run("uppercase order_desc=TRUE preserves DESC sorting", func(t *testing.T) {
		repo := storage.NewMockRepository()
		repo.AddRecord(&storage.ProcessingRecord{OrderID: "LOW", Provider: "walmart", OrderTotal: 10.00})
		repo.AddRecord(&storage.ProcessingRecord{OrderID: "HIGH", Provider: "walmart", OrderTotal: 99.00})
		handler := handlers.NewOrdersHandler(repo, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/orders?order_by=total&order_desc=TRUE", nil)
		rec := httptest.NewRecorder()

		handler.List(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		var response dto.OrderListResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&response))
		require.Len(t, response.Orders, 2)
		assert.Equal(t, "HIGH", response.Orders[0].OrderID)
	})
}

// Helper to set chi URL param in context
func setChiURLParam(ctx context.Context, key, value string) context.Context {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add(key, value)
	return context.WithValue(ctx, chi.RouteCtxKey, rctx)
}

func TestOrdersHandler_UTCTimestampSerialization(t *testing.T) {
	mst := time.FixedZone("MST", -7*3600)
	ist := time.FixedZone("IST", 5*3600+30*60)

	mstEvening := time.Date(2026, 12, 13, 21, 16, 19, 0, mst)
	istMorning := time.Date(2026, 12, 14, 1, 15, 30, 0, ist)

	repo := storage.NewMockRepository()
	repo.AddRecord(&storage.ProcessingRecord{
		OrderID:     "ORDER-MST",
		Provider:    "walmart",
		OrderDate:   time.Date(2026, 12, 13, 21, 16, 19, 0, mst),
		ProcessedAt: mstEvening,
		Status:      "success",
	})
	repo.AddRecord(&storage.ProcessingRecord{
		OrderID:     "ORDER-IST",
		Provider:    "costco",
		OrderDate:   time.Date(2026, 12, 14, 1, 15, 30, 0, ist),
		ProcessedAt: istMorning,
		Status:      "success",
	})
	repo.AddRecord(&storage.ProcessingRecord{
		OrderID:   "ORDER-ZERO",
		Provider:  "target",
		OrderDate: time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC),
		Status:    "success",
	})

	handler := handlers.NewOrdersHandler(repo, nil)

	t.Run("Get converts non-UTC ProcessedAt to UTC RFC3339 while keeping OrderDate calendar date", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/orders/ORDER-MST", nil)
		req = req.WithContext(setChiURLParam(req.Context(), "id", "ORDER-MST"))
		rec := httptest.NewRecorder()
		handler.Get(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.OrderResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, "2026-12-13", resp.OrderDate)
		assert.Equal(t, "2026-12-14T04:16:19Z", resp.ProcessedAt)
		parsed, err := time.Parse(time.RFC3339, resp.ProcessedAt)
		require.NoError(t, err)
		assert.True(t, parsed.Equal(mstEvening.Truncate(time.Second)))
	})

	t.Run("List converts MST, IST, and zero ProcessedAt to UTC RFC3339", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/orders", nil)
		rec := httptest.NewRecorder()
		handler.List(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.OrderListResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		byID := make(map[string]dto.OrderResponse, len(resp.Orders))
		for _, o := range resp.Orders {
			byID[o.OrderID] = o
		}

		assert.Equal(t, "2026-12-14T04:16:19Z", byID["ORDER-MST"].ProcessedAt)
		assert.Equal(t, "2026-12-13", byID["ORDER-MST"].OrderDate)
		assert.Equal(t, "2026-12-13T19:45:30Z", byID["ORDER-IST"].ProcessedAt)
		assert.Equal(t, "2026-12-14", byID["ORDER-IST"].OrderDate)
		assert.Equal(t, "0001-01-01T00:00:00Z", byID["ORDER-ZERO"].ProcessedAt)
	})
}

type ordersSpyRepo struct {
	storage.Repository
	getTxnsErr        error
	getAttemptsErr    error
	getTxnsCalls      int
	getAttemptsCalls  int
	returnNilTxns     bool
	returnNilAttempts bool
}

func (r *ordersSpyRepo) GetOrderTransactions(orderID string) ([]storage.OrderTransaction, error) {
	r.getTxnsCalls++
	if r.getTxnsErr != nil {
		return nil, r.getTxnsErr
	}
	if r.returnNilTxns {
		return nil, nil
	}
	return r.Repository.GetOrderTransactions(orderID)
}

func (r *ordersSpyRepo) GetAttemptsByOrderID(orderID string) ([]storage.ProcessingAttempt, error) {
	r.getAttemptsCalls++
	if r.getAttemptsErr != nil {
		return nil, r.getAttemptsErr
	}
	if r.returnNilAttempts {
		return nil, nil
	}
	return r.Repository.GetAttemptsByOrderID(orderID)
}

func TestOrdersHandler_EnrichedDTOsAndDetail(t *testing.T) {
	t.Run("List returns enriched order/item/split metadata without transactions, attempts, or raw_order_json", func(t *testing.T) {
		mockRepo := storage.NewMockRepository()
		rec := &storage.ProcessingRecord{
			OrderID:              "ORD-RICH",
			Provider:             "walmart",
			TransactionID:        "txn-1",
			OrderDate:            time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			ProcessedAt:          time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
			OrderTotal:           42.50,
			Status:               "success",
			CategoryID:           "cat-groc",
			CategoryName:         "Groceries",
			MonarchNotes:         "Groceries: Organic Milk",
			OrderFeesJSON:        `{"delivery_fee":4.99}`,
			MatchDiagnosticsJSON: `{"refund_group_id":"amazon-refund-group:g1","member_order_ids":["A1","A2"]}`,
			RawOrderJSON:         `{"secret":"must-never-leak"}`,
			Items: []storage.OrderItem{
				{
					Name:        "Organic Milk",
					Quantity:    1,
					UnitPrice:   5.99,
					TotalPrice:  5.99,
					SKU:         "1553261",
					Category:    "Groceries",
					CategoryID:  "cat-groc",
					Source:      "cache",
					Confidence:  0.88,
					Unmapped:    false,
					NeedsReview: true,
					CacheSource: "llm",
				},
			},
			Splits: []storage.SplitDetail{
				{
					CategoryID:   "cat-groc",
					CategoryName: "Groceries",
					Amount:       -42.50,
					Notes:        "Groceries: Organic Milk",
					Items: []storage.OrderItem{
						{
							Name:        "Mystery Item",
							Quantity:    1,
							UnitPrice:   10.00,
							TotalPrice:  10.00,
							Source:      "none",
							Unmapped:    true,
							NeedsReview: true,
						},
					},
				},
			},
		}
		require.NoError(t, rec.SetMultiDeliveryInfo(&storage.MultiDeliveryInfo{
			IsMultiDelivery:           true,
			ChargeCount:               2,
			OriginalTransactionIDs:    []string{"tx-a", "tx-b"},
			ChargeAmounts:             []float64{-20.00, -22.50},
			ConsolidatedTransactionID: "txn-1",
			UnfinishedMerge:           false,
			UndeletedAmounts:          map[string]float64{"tx-b": -22.50},
			MergedTotal:               -42.50,
		}))
		mockRepo.AddRecord(rec)

		spy := &ordersSpyRepo{Repository: mockRepo}
		handler := handlers.NewOrdersHandler(spy, nil)

		httpRec := httptest.NewRecorder()
		handler.List(httpRec, httptest.NewRequest(http.MethodGet, "/api/orders", nil))
		require.Equal(t, http.StatusOK, httpRec.Code)
		assert.Equal(t, 0, spy.getTxnsCalls, "List must not query order_transactions (avoid N+1)")
		assert.Equal(t, 0, spy.getAttemptsCalls, "List must not query processing_attempts (avoid N+1)")
		assert.NotContains(t, httpRec.Body.String(), "must-never-leak")
		assert.NotContains(t, httpRec.Body.String(), `"raw_order_json"`)

		var rawList struct {
			Orders []map[string]any `json:"orders"`
		}
		require.NoError(t, json.Unmarshal(httpRec.Body.Bytes(), &rawList))
		require.Len(t, rawList.Orders, 1)
		assert.NotContains(t, rawList.Orders[0], "transactions")
		assert.NotContains(t, rawList.Orders[0], "attempts")

		var resp dto.OrderListResponse
		require.NoError(t, json.Unmarshal(httpRec.Body.Bytes(), &resp))
		require.Len(t, resp.Orders, 1)
		got := resp.Orders[0]
		assert.Equal(t, "cat-groc", got.CategoryID)
		assert.Equal(t, "Groceries", got.CategoryName)
		assert.Equal(t, "Groceries: Organic Milk", got.MonarchNotes)
		require.NotNil(t, got.MultiDeliveryData)
		assert.True(t, got.MultiDeliveryData.IsMultiDelivery)
		assert.Equal(t, 2, got.MultiDeliveryData.ChargeCount)
		assert.Equal(t, []string{"tx-a", "tx-b"}, got.MultiDeliveryData.OriginalTransactionIDs)
		assert.Equal(t, []float64{-20.00, -22.50}, got.MultiDeliveryData.ChargeAmounts)
		assert.Equal(t, "txn-1", got.MultiDeliveryData.ConsolidatedTransactionID)
		assert.Equal(t, map[string]float64{"tx-b": -22.50}, got.MultiDeliveryData.UndeletedAmounts)
		assert.JSONEq(t, `{"delivery_fee":4.99}`, string(got.OrderFees))
		assert.JSONEq(t, `{"refund_group_id":"amazon-refund-group:g1","member_order_ids":["A1","A2"]}`, string(got.MatchDiagnostics))

		require.Len(t, got.Items, 1)
		assert.Equal(t, dto.ItemResponse{
			Name:        "Organic Milk",
			Quantity:    1,
			UnitPrice:   5.99,
			TotalPrice:  5.99,
			SKU:         "1553261",
			Category:    "Groceries",
			CategoryID:  "cat-groc",
			Source:      "cache",
			Confidence:  0.88,
			NeedsReview: true,
			CacheSource: "llm",
		}, got.Items[0])

		require.Len(t, got.Splits, 1)
		require.Len(t, got.Splits[0].Items, 1)
		assert.Equal(t, dto.ItemResponse{
			Name:        "Mystery Item",
			Quantity:    1,
			UnitPrice:   10.00,
			TotalPrice:  10.00,
			Source:      "none",
			Unmapped:    true,
			NeedsReview: true,
		}, got.Splits[0].Items[0])
	})

	t.Run("Get returns transactions (including superseded_at), attempts, and empty [] when nil", func(t *testing.T) {
		mockRepo := storage.NewMockRepository()
		// First failed attempt carries a diagnostic error containing a secret and home path;
		// second attempt succeeds and clears processing_records.error_message, while
		// attempt 1 remains in processing_attempts and must be sanitized on GET /api/orders/{id}.
		require.NoError(t, mockRepo.SaveRecord(&storage.ProcessingRecord{
			ID:           10,
			RunID:        6,
			OrderID:      "ORD-HIST",
			Provider:     "amazon",
			OrderDate:    time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC),
			ProcessedAt:  time.Date(2026, 12, 11, 13, 0, 0, 0, time.UTC),
			Status:       "failed",
			ErrorMessage: "auth failed with session_id=attempt1secret reading /Users/alice/cookies.json",
		}))
		require.NoError(t, mockRepo.SaveRecord(&storage.ProcessingRecord{
			ID:           11,
			RunID:        7,
			OrderID:      "ORD-HIST",
			Provider:     "amazon",
			OrderDate:    time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC),
			ProcessedAt:  time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC),
			Status:       "success",
			RawOrderJSON: `{"hidden":"secret"}`,
		}))
		require.NoError(t, mockRepo.ReplaceOrderTransactions("ORD-HIST", []storage.OrderTransaction{
			{
				ID:            1,
				RunID:         7,
				OrderID:       "ORD-HIST",
				TransactionID: "txn-old",
				Role:          "matched",
				Amount:        -25.00,
				ObservedAt:    "2026-12-11T14:00:00Z",
				SupersededAt:  "2026-12-12T10:00:00Z",
			},
			{
				ID:            2,
				RunID:         8,
				OrderID:       "ORD-HIST",
				TransactionID: "txn-new",
				Role:          "posted_replacement",
				Amount:        -25.00,
				CategoryID:    "cat-1",
				CategoryName:  "Shopping",
				Notes:         "replaced pending",
				ObservedAt:    "2026-12-12T10:00:00Z",
			},
		}))

		handler := handlers.NewOrdersHandler(mockRepo, nil)
		req := httptest.NewRequest(http.MethodGet, "/api/orders/ORD-HIST", nil)
		req = req.WithContext(setChiURLParam(req.Context(), "id", "ORD-HIST"))
		httpRec := httptest.NewRecorder()
		handler.Get(httpRec, req)

		require.Equal(t, http.StatusOK, httpRec.Code)
		assert.NotContains(t, httpRec.Body.String(), "hidden")
		assert.NotContains(t, httpRec.Body.String(), "attempt1secret")
		assert.NotContains(t, httpRec.Body.String(), "/Users/alice")

		var detail dto.OrderDetailResponse
		require.NoError(t, json.Unmarshal(httpRec.Body.Bytes(), &detail))
		assert.Equal(t, "ORD-HIST", detail.OrderID)
		require.Len(t, detail.Transactions, 2)
		assert.Equal(t, "txn-old", detail.Transactions[0].TransactionID)
		assert.Equal(t, "2026-12-12T10:00:00Z", detail.Transactions[0].SupersededAt)
		assert.Equal(t, "txn-new", detail.Transactions[1].TransactionID)
		assert.Equal(t, "", detail.Transactions[1].SupersededAt)
		assert.Equal(t, "Shopping", detail.Transactions[1].CategoryName)

		require.Len(t, detail.Attempts, 2)
		assert.Equal(t, int64(10), detail.Attempts[0].ID)
		assert.Equal(t, int64(6), detail.Attempts[0].RunID)
		assert.Contains(t, detail.Attempts[0].ErrorMessage, "[redacted]")
		assert.Contains(t, detail.Attempts[0].ErrorMessage, "~/cookies.json")
		assert.Equal(t, int64(11), detail.Attempts[1].ID)
		assert.Equal(t, int64(7), detail.Attempts[1].RunID)
		assert.Equal(t, "ORD-HIST", detail.Attempts[1].OrderID)

		// Order with nil transactions/attempts returns [] rather than null.
		spy := &ordersSpyRepo{
			Repository:        mockRepo,
			returnNilTxns:     true,
			returnNilAttempts: true,
		}
		handlerEmpty := handlers.NewOrdersHandler(spy, nil)
		reqEmpty := httptest.NewRequest(http.MethodGet, "/api/orders/ORD-HIST", nil)
		reqEmpty = reqEmpty.WithContext(setChiURLParam(reqEmpty.Context(), "id", "ORD-HIST"))
		recEmpty := httptest.NewRecorder()
		handlerEmpty.Get(recEmpty, reqEmpty)

		require.Equal(t, http.StatusOK, recEmpty.Code)
		assert.Contains(t, recEmpty.Body.String(), `"transactions":[]`)
		assert.Contains(t, recEmpty.Body.String(), `"attempts":[]`)
	})

	t.Run("Get omits corrupt or literal null JSON columns while still returning 200", func(t *testing.T) {
		mockRepo := storage.NewMockRepository()
		mockRepo.AddRecord(&storage.ProcessingRecord{
			OrderID:              "ORD-CORRUPT",
			Provider:             "costco",
			OrderDate:            time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			ProcessedAt:          time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
			Status:               "success",
			OrderFeesJSON:        "{corrupt-fees",
			MatchDiagnosticsJSON: "  null  ",
			MultiDeliveryData:    "{corrupt-md",
		})
		mockRepo.AddRecord(&storage.ProcessingRecord{
			OrderID:              "ORD-NULL-MD",
			Provider:             "costco",
			OrderDate:            time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			ProcessedAt:          time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
			Status:               "success",
			OrderFeesJSON:        "null",
			MatchDiagnosticsJSON: "{corrupt-diag",
			MultiDeliveryData:    "null",
		})

		handler := handlers.NewOrdersHandler(mockRepo, nil)
		for _, id := range []string{"ORD-CORRUPT", "ORD-NULL-MD"} {
			req := httptest.NewRequest(http.MethodGet, "/api/orders/"+id, nil)
			req = req.WithContext(setChiURLParam(req.Context(), "id", id))
			httpRec := httptest.NewRecorder()
			handler.Get(httpRec, req)
			require.Equal(t, http.StatusOK, httpRec.Code, id)

			var raw map[string]any
			require.NoError(t, json.Unmarshal(httpRec.Body.Bytes(), &raw), id)
			assert.NotContains(t, raw, "order_fees", id)
			assert.NotContains(t, raw, "match_diagnostics", id)
			assert.NotContains(t, raw, "multi_delivery_data", id)
		}
	})

	t.Run("Get returns 500 when GetRecord, GetOrderTransactions, or GetAttemptsByOrderID fails", func(t *testing.T) {
		baseRepo := storage.NewMockRepository()
		baseRepo.AddRecord(&storage.ProcessingRecord{OrderID: "ORD-ERR", Provider: "walmart", Status: "success"})

		t.Run("GetRecord error", func(t *testing.T) {
			errRepo := storage.NewMockRepository()
			errRepo.GetRecordErr = errors.New("db unavailable")
			h := handlers.NewOrdersHandler(errRepo, nil)
			req := httptest.NewRequest(http.MethodGet, "/api/orders/ORD-ERR", nil)
			req = req.WithContext(setChiURLParam(req.Context(), "id", "ORD-ERR"))
			rec := httptest.NewRecorder()
			h.Get(rec, req)
			assert.Equal(t, http.StatusInternalServerError, rec.Code)
		})

		t.Run("GetOrderTransactions error", func(t *testing.T) {
			spy := &ordersSpyRepo{Repository: baseRepo, getTxnsErr: errors.New("txns query failed")}
			h := handlers.NewOrdersHandler(spy, nil)
			req := httptest.NewRequest(http.MethodGet, "/api/orders/ORD-ERR", nil)
			req = req.WithContext(setChiURLParam(req.Context(), "id", "ORD-ERR"))
			rec := httptest.NewRecorder()
			h.Get(rec, req)
			assert.Equal(t, http.StatusInternalServerError, rec.Code)
		})

		t.Run("GetAttemptsByOrderID error", func(t *testing.T) {
			spy := &ordersSpyRepo{Repository: baseRepo, getAttemptsErr: errors.New("attempts query failed")}
			h := handlers.NewOrdersHandler(spy, nil)
			req := httptest.NewRequest(http.MethodGet, "/api/orders/ORD-ERR", nil)
			req = req.WithContext(setChiURLParam(req.Context(), "id", "ORD-ERR"))
			rec := httptest.NewRecorder()
			h.Get(rec, req)
			assert.Equal(t, http.StatusInternalServerError, rec.Code)
		})
	})
}

func TestOrdersHandler_List_RunIDAndNeedsReview(t *testing.T) {
	floatPtr := func(v float64) *float64 { return &v }

	repo := storage.NewMockRepository()
	run1, err := repo.StartSyncRun("Costco", 14, true)
	require.NoError(t, err)
	run2, err := repo.StartSyncRun("Costco", 14, false)
	require.NoError(t, err)

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
		RunID:       run1,
		OrderID:     "ORD-1",
		Provider:    "costco",
		OrderDate:   now,
		ProcessedAt: now,
		Status:      "dry-run",
		DryRun:      true,
		Items: []storage.OrderItem{
			{Name: "Mystery Item", Source: "llm", Confidence: 0.60, CategoryID: "cat_groc"},
		},
	}))
	require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
		RunID:       run2,
		OrderID:     "ORD-1",
		Provider:    "costco",
		OrderDate:   now,
		ProcessedAt: now.Add(time.Hour),
		Status:      "success",
		DryRun:      false,
		Items: []storage.OrderItem{
			{Name: "Mystery Item", Source: "user", Confidence: 1.0, CategoryID: "cat_groc"},
		},
	}))
	require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
		RunID:       run2,
		OrderID:     "ORD-2",
		Provider:    "amazon",
		OrderDate:   now.Add(2 * time.Hour),
		ProcessedAt: now.Add(2 * time.Hour),
		Status:      "success",
		Items: []storage.OrderItem{
			{Name: "Low Conf Item", Source: "llm", Confidence: 0.40, CategoryID: "cat_home"},
		},
	}))

	handler := handlers.NewOrdersHandler(repo, nil)

	t.Run("rejects invalid run_id and needs_review params with 400", func(t *testing.T) {
		for _, q := range []string{"run_id=0", "run_id=-5", "run_id=abc", "run_id=%ZZ", "needs_review=maybe", "needs_review=%ZZ"} {
			rec := httptest.NewRecorder()
			handler.List(rec, httptest.NewRequest(http.MethodGet, "/api/orders?"+q, nil))
			assert.Equal(t, http.StatusBadRequest, rec.Code, q)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code, q)
		}
	})

	t.Run("filters historical orders by run_id", func(t *testing.T) {
		rec := httptest.NewRecorder()
		handler.List(rec, httptest.NewRequest(http.MethodGet, "/api/orders?run_id=1", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var resp dto.OrderListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, 1, resp.TotalCount)
		require.Len(t, resp.Orders, 1)
		assert.Equal(t, "ORD-1", resp.Orders[0].OrderID)
		assert.Equal(t, run1, resp.Orders[0].RunID)
		assert.Equal(t, "dry-run", resp.Orders[0].Status)
		assert.True(t, resp.Orders[0].NeedsReview)
	})

	t.Run("filters orders by needs_review=true and respects configured review_threshold", func(t *testing.T) {
		rec := httptest.NewRecorder()
		handler.List(rec, httptest.NewRequest(http.MethodGet, "/api/orders?needs_review=true", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var resp dto.OrderListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, 1, resp.TotalCount)
		require.Len(t, resp.Orders, 1)
		assert.Equal(t, "ORD-2", resp.Orders[0].OrderID)
		assert.True(t, resp.Orders[0].NeedsReview)

		// Lower threshold (0.35) clears ORD-2 (0.40 >= 0.35).
		customHandler := handlers.NewOrdersHandler(repo, &config.Config{
			Categorizer: config.CategorizerConfig{ReviewThreshold: floatPtr(0.35)},
		})
		recCustom := httptest.NewRecorder()
		customHandler.List(recCustom, httptest.NewRequest(http.MethodGet, "/api/orders?needs_review=true", nil))
		require.Equal(t, http.StatusOK, recCustom.Code)
		var respCustom dto.OrderListResponse
		require.NoError(t, json.Unmarshal(recCustom.Body.Bytes(), &respCustom))
		assert.Equal(t, 0, respCustom.TotalCount)
		assert.Empty(t, respCustom.Orders)
	})
}
