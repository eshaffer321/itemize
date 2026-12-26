package handlers_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/api/handlers"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

type stubLedgerRepo struct {
	storage.Repository
	listErr    error
	getByIDErr error
	latestErr  error
	historyErr error
}

func (s *stubLedgerRepo) ListLedgers(filters storage.LedgerFilters) (*storage.LedgerListResult, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.Repository.ListLedgers(filters)
}

func (s *stubLedgerRepo) GetLedgerByID(id int64) (*storage.OrderLedger, error) {
	if s.getByIDErr != nil {
		return nil, s.getByIDErr
	}
	return s.Repository.GetLedgerByID(id)
}

func (s *stubLedgerRepo) GetLatestLedger(orderID string) (*storage.OrderLedger, error) {
	if s.latestErr != nil {
		return nil, s.latestErr
	}
	return s.Repository.GetLatestLedger(orderID)
}

func (s *stubLedgerRepo) GetLedgerHistory(orderID string) ([]*storage.OrderLedger, error) {
	if s.historyErr != nil {
		return nil, s.historyErr
	}
	return s.Repository.GetLedgerHistory(orderID)
}

func TestLedgersHandler_List(t *testing.T) {
	t.Run("returns empty list when no ledgers", func(t *testing.T) {
		repo := storage.NewMockRepository()
		h := handlers.NewLedgersHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/ledgers", nil)
		rec := httptest.NewRecorder()
		h.List(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.LedgerListResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Empty(t, resp.Ledgers)
		assert.Equal(t, 0, resp.TotalCount)
		assert.Equal(t, 50, resp.Limit)
		assert.Equal(t, 0, resp.Offset)
	})

	t.Run("filters by order_id, provider, state, and clamps negative offset/limit", func(t *testing.T) {
		repo := storage.NewMockRepository()
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		require.NoError(t, repo.SaveLedger(&storage.OrderLedger{
			OrderID:     "ORD-1",
			Provider:    "amazon",
			FetchedAt:   now,
			LedgerState: storage.LedgerStateCharged,
			Charges: []storage.LedgerCharge{
				{ChargeSequence: 1, ChargeAmount: 25.50, ChargedAt: now},
				{ChargeSequence: 2, ChargeAmount: 10.00}, // zero ChargedAt
			},
		}))
		require.NoError(t, repo.SaveLedger(&storage.OrderLedger{
			OrderID:     "ORD-2",
			Provider:    "walmart",
			FetchedAt:   now,
			LedgerState: storage.LedgerStatePending,
		}))

		h := handlers.NewLedgersHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/ledgers?order_id=ORD-1&provider=amazon&state=charged&limit=-1&offset=-5", nil)
		rec := httptest.NewRecorder()
		h.List(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.LedgerListResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, 50, resp.Limit)
		assert.Equal(t, 0, resp.Offset)
		assert.Equal(t, 1, resp.TotalCount)
		require.Len(t, resp.Ledgers, 1)
		assert.Equal(t, "ORD-1", resp.Ledgers[0].OrderID)
		require.Len(t, resp.Ledgers[0].Charges, 2)
		assert.NotEmpty(t, resp.Ledgers[0].Charges[0].ChargedAt)
		assert.Empty(t, resp.Ledgers[0].Charges[1].ChargedAt)
	})

	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		h := handlers.NewLedgersHandler(nil)
		req := httptest.NewRequest(http.MethodGet, "/api/ledgers", nil)
		rec := httptest.NewRecorder()
		h.List(rec, req)

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
		assert.Equal(t, "storage is not configured", apiErr.Message)
	})

	t.Run("returns 500 on repository error", func(t *testing.T) {
		repo := &stubLedgerRepo{Repository: storage.NewMockRepository(), listErr: errors.New("db error")}
		h := handlers.NewLedgersHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/ledgers", nil)
		rec := httptest.NewRecorder()
		h.List(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})
}

func TestLedgersHandler_Get(t *testing.T) {
	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		h := handlers.NewLedgersHandler(nil)
		req := httptest.NewRequest(http.MethodGet, "/api/ledgers/1", nil)
		req = req.WithContext(setChiURLParam(req.Context(), "id", "1"))
		rec := httptest.NewRecorder()
		h.Get(rec, req)

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
		assert.Equal(t, "storage is not configured", apiErr.Message)
	})

	t.Run("returns 400 on missing or invalid ID", func(t *testing.T) {
		h := handlers.NewLedgersHandler(storage.NewMockRepository())

		reqMissing := httptest.NewRequest(http.MethodGet, "/api/ledgers/", nil)
		recMissing := httptest.NewRecorder()
		h.Get(recMissing, reqMissing)
		assert.Equal(t, http.StatusBadRequest, recMissing.Code)

		reqInvalid := httptest.NewRequest(http.MethodGet, "/api/ledgers/abc", nil)
		reqInvalid = reqInvalid.WithContext(setChiURLParam(reqInvalid.Context(), "id", "abc"))
		recInvalid := httptest.NewRecorder()
		h.Get(recInvalid, reqInvalid)
		assert.Equal(t, http.StatusBadRequest, recInvalid.Code)
	})

	t.Run("returns 404 when ledger not found and 200 when found", func(t *testing.T) {
		repo := storage.NewMockRepository()
		ledger := &storage.OrderLedger{
			OrderID:      "ORD-99",
			Provider:     "amazon",
			FetchedAt:    time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
			LedgerState:  storage.LedgerStateCharged,
			TotalCharged: 42.00,
			ChargeCount:  1,
			IsValid:      true,
		}
		require.NoError(t, repo.SaveLedger(ledger))
		h := handlers.NewLedgersHandler(repo)

		req404 := httptest.NewRequest(http.MethodGet, "/api/ledgers/9999", nil)
		req404 = req404.WithContext(setChiURLParam(req404.Context(), "id", "9999"))
		rec404 := httptest.NewRecorder()
		h.Get(rec404, req404)
		assert.Equal(t, http.StatusNotFound, rec404.Code)

		req200 := httptest.NewRequest(http.MethodGet, "/api/ledgers/1", nil)
		req200 = req200.WithContext(setChiURLParam(req200.Context(), "id", "1"))
		rec200 := httptest.NewRecorder()
		h.Get(rec200, req200)
		require.Equal(t, http.StatusOK, rec200.Code)

		var resp dto.LedgerResponse
		require.NoError(t, json.NewDecoder(rec200.Body).Decode(&resp))
		assert.Equal(t, int64(1), resp.ID)
		assert.Equal(t, "ORD-99", resp.OrderID)
		assert.Equal(t, 42.00, resp.TotalCharged)
	})

	t.Run("omits dead match fields from serialized charges", func(t *testing.T) {
		repo := storage.NewMockRepository()
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		ledger := &storage.OrderLedger{
			OrderID:      "ORD-NOMATCH",
			Provider:     "walmart",
			FetchedAt:    now,
			LedgerState:  storage.LedgerStateCharged,
			TotalCharged: 19.99,
			ChargeCount:  1,
			IsValid:      true,
			Charges: []storage.LedgerCharge{
				{
					ChargeSequence: 1,
					ChargeAmount:   19.99,
					ChargeType:     "payment",
					PaymentMethod:  "CREDITCARD",
					CardType:       "VISA",
					CardLastFour:   "4242",
					ChargedAt:      now,
				},
			},
		}
		require.NoError(t, repo.SaveLedger(ledger))
		h := handlers.NewLedgersHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/ledgers/1", nil)
		req = req.WithContext(setChiURLParam(req.Context(), "id", "1"))
		rec := httptest.NewRecorder()
		h.Get(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var raw map[string]any
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&raw))
		charges, ok := raw["charges"].([]any)
		require.True(t, ok)
		require.Len(t, charges, 1)
		charge, ok := charges[0].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, float64(1), charge["charge_sequence"])
		assert.Equal(t, 19.99, charge["charge_amount"])
		assert.Equal(t, "payment", charge["charge_type"])
		assert.Equal(t, "CREDITCARD", charge["payment_method"])
		assert.Equal(t, "VISA", charge["card_type"])
		assert.Equal(t, "4242", charge["card_last_four"])
		assert.Equal(t, "2026-12-01T10:00:00Z", charge["charged_at"])
		for _, forbidden := range []string{"is_matched", "match_confidence", "monarch_transaction_id", "matched_at", "split_count"} {
			assert.NotContains(t, charge, forbidden)
		}
	})

	t.Run("returns 500 on repository error", func(t *testing.T) {
		repo := &stubLedgerRepo{Repository: storage.NewMockRepository(), getByIDErr: errors.New("db error")}
		h := handlers.NewLedgersHandler(repo)

		req := httptest.NewRequest(http.MethodGet, "/api/ledgers/1", nil)
		req = req.WithContext(setChiURLParam(req.Context(), "id", "1"))
		rec := httptest.NewRecorder()
		h.Get(rec, req)
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})
}

func TestLedgersHandler_GetByOrderIDAndHistory(t *testing.T) {
	t.Run("GetByOrderID handles 400, 404, 500, and 200", func(t *testing.T) {
		mockRepo := storage.NewMockRepository()
		require.NoError(t, mockRepo.SaveLedger(&storage.OrderLedger{
			OrderID:     "ORD-1",
			Provider:    "amazon",
			FetchedAt:   time.Now().UTC(),
			LedgerState: storage.LedgerStateCharged,
		}))
		h := handlers.NewLedgersHandler(mockRepo)

		rec400 := httptest.NewRecorder()
		h.GetByOrderID(rec400, httptest.NewRequest(http.MethodGet, "/api/orders//ledger", nil))
		assert.Equal(t, http.StatusBadRequest, rec400.Code)

		reqBadEnc := httptest.NewRequest(http.MethodGet, "/api/orders/ORD-1/ledger", nil)
		reqBadEnc.URL.RawPath = "/api/orders/%ZZ/ledger"
		reqBadEnc = reqBadEnc.WithContext(setChiURLParam(reqBadEnc.Context(), "orderID", "%ZZ"))
		recBadEnc := httptest.NewRecorder()
		h.GetByOrderID(recBadEnc, reqBadEnc)
		require.Equal(t, http.StatusBadRequest, recBadEnc.Code)
		var badEncErr dto.APIError
		require.NoError(t, json.NewDecoder(recBadEnc.Body).Decode(&badEncErr))
		assert.Equal(t, dto.ErrCodeBadRequest, badEncErr.Code)
		assert.Equal(t, "invalid order ID encoding", badEncErr.Message)

		req503 := httptest.NewRequest(http.MethodGet, "/api/orders/ORD-1/ledger", nil)
		req503 = req503.WithContext(setChiURLParam(req503.Context(), "orderID", "ORD-1"))
		rec503 := httptest.NewRecorder()
		handlers.NewLedgersHandler(nil).GetByOrderID(rec503, req503)
		require.Equal(t, http.StatusServiceUnavailable, rec503.Code)
		var err503 dto.APIError
		require.NoError(t, json.NewDecoder(rec503.Body).Decode(&err503))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, err503.Code)
		assert.Equal(t, "storage is not configured", err503.Message)

		req404 := httptest.NewRequest(http.MethodGet, "/api/orders/MISSING/ledger", nil)
		req404 = req404.WithContext(setChiURLParam(req404.Context(), "orderID", "MISSING"))
		rec404 := httptest.NewRecorder()
		h.GetByOrderID(rec404, req404)
		assert.Equal(t, http.StatusNotFound, rec404.Code)

		req200 := httptest.NewRequest(http.MethodGet, "/api/orders/ORD-1/ledger", nil)
		req200 = req200.WithContext(setChiURLParam(req200.Context(), "orderID", "ORD-1"))
		rec200 := httptest.NewRecorder()
		h.GetByOrderID(rec200, req200)
		require.Equal(t, http.StatusOK, rec200.Code)
		var resp dto.LedgerResponse
		require.NoError(t, json.NewDecoder(rec200.Body).Decode(&resp))
		assert.Equal(t, "ORD-1", resp.OrderID)

		errH := handlers.NewLedgersHandler(&stubLedgerRepo{Repository: mockRepo, latestErr: errors.New("db error")})
		rec500 := httptest.NewRecorder()
		errH.GetByOrderID(rec500, req200)
		assert.Equal(t, http.StatusInternalServerError, rec500.Code)
	})

	t.Run("GetHistoryByOrderID handles 400, 500, empty, and multiple snapshots", func(t *testing.T) {
		mockRepo := storage.NewMockRepository()
		require.NoError(t, mockRepo.SaveLedger(&storage.OrderLedger{
			OrderID:     "ORD-HIST",
			Provider:    "amazon",
			FetchedAt:   time.Now().UTC().Add(-time.Hour),
			LedgerState: storage.LedgerStatePending,
		}))
		require.NoError(t, mockRepo.SaveLedger(&storage.OrderLedger{
			OrderID:     "ORD-HIST",
			Provider:    "amazon",
			FetchedAt:   time.Now().UTC(),
			LedgerState: storage.LedgerStateCharged,
		}))
		h := handlers.NewLedgersHandler(mockRepo)

		rec400 := httptest.NewRecorder()
		h.GetHistoryByOrderID(rec400, httptest.NewRequest(http.MethodGet, "/api/orders//ledgers", nil))
		assert.Equal(t, http.StatusBadRequest, rec400.Code)

		reqBadEnc := httptest.NewRequest(http.MethodGet, "/api/orders/ORD-1/ledgers", nil)
		reqBadEnc.URL.RawPath = "/api/orders/%ZZ/ledgers"
		reqBadEnc = reqBadEnc.WithContext(setChiURLParam(reqBadEnc.Context(), "orderID", "%ZZ"))
		recBadEnc := httptest.NewRecorder()
		h.GetHistoryByOrderID(recBadEnc, reqBadEnc)
		require.Equal(t, http.StatusBadRequest, recBadEnc.Code)
		var badEncErr dto.APIError
		require.NoError(t, json.NewDecoder(recBadEnc.Body).Decode(&badEncErr))
		assert.Equal(t, dto.ErrCodeBadRequest, badEncErr.Code)
		assert.Equal(t, "invalid order ID encoding", badEncErr.Message)

		req503 := httptest.NewRequest(http.MethodGet, "/api/orders/ORD-1/ledgers", nil)
		req503 = req503.WithContext(setChiURLParam(req503.Context(), "orderID", "ORD-1"))
		rec503 := httptest.NewRecorder()
		handlers.NewLedgersHandler(nil).GetHistoryByOrderID(rec503, req503)
		require.Equal(t, http.StatusServiceUnavailable, rec503.Code)
		var err503 dto.APIError
		require.NoError(t, json.NewDecoder(rec503.Body).Decode(&err503))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, err503.Code)
		assert.Equal(t, "storage is not configured", err503.Message)

		reqEmpty := httptest.NewRequest(http.MethodGet, "/api/orders/NONE/ledgers", nil)
		reqEmpty = reqEmpty.WithContext(setChiURLParam(reqEmpty.Context(), "orderID", "NONE"))
		recEmpty := httptest.NewRecorder()
		h.GetHistoryByOrderID(recEmpty, reqEmpty)
		require.Equal(t, http.StatusOK, recEmpty.Code)
		var emptyResp dto.LedgerListResponse
		require.NoError(t, json.NewDecoder(recEmpty.Body).Decode(&emptyResp))
		assert.Empty(t, emptyResp.Ledgers)
		assert.Equal(t, 0, emptyResp.TotalCount)

		req200 := httptest.NewRequest(http.MethodGet, "/api/orders/ORD-HIST/ledgers", nil)
		req200 = req200.WithContext(setChiURLParam(req200.Context(), "orderID", "ORD-HIST"))
		rec200 := httptest.NewRecorder()
		h.GetHistoryByOrderID(rec200, req200)
		require.Equal(t, http.StatusOK, rec200.Code)
		var histResp dto.LedgerListResponse
		require.NoError(t, json.NewDecoder(rec200.Body).Decode(&histResp))
		assert.Equal(t, 2, histResp.TotalCount)
		assert.Len(t, histResp.Ledgers, 2)

		errH := handlers.NewLedgersHandler(&stubLedgerRepo{Repository: mockRepo, historyErr: errors.New("db error")})
		rec500 := httptest.NewRecorder()
		errH.GetHistoryByOrderID(rec500, req200)
		assert.Equal(t, http.StatusInternalServerError, rec500.Code)
	})
}
