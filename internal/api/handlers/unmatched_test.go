package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

type failingUnmatchedRepo struct {
	storage.Repository
	listErr    error
	dismissErr error
	clearErr   error
	lastFilter *storage.UnmatchedFilter
}

func (f *failingUnmatchedRepo) ListUnmatchedOrders(filter storage.UnmatchedFilter) ([]storage.UnmatchedOrder, error) {
	cp := filter
	f.lastFilter = &cp
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.Repository.ListUnmatchedOrders(filter)
}

func (f *failingUnmatchedRepo) DismissUnmatchedOrder(orderID, reason string, dismissedAt time.Time) (bool, error) {
	if f.dismissErr != nil {
		return false, f.dismissErr
	}
	return f.Repository.DismissUnmatchedOrder(orderID, reason, dismissedAt)
}

func (f *failingUnmatchedRepo) DismissUnmatchedOrders(filter storage.UnmatchedFilter, reason string, dismissedAt time.Time) (int64, error) {
	if f.clearErr != nil {
		return 0, f.clearErr
	}
	return f.Repository.DismissUnmatchedOrders(filter, reason, dismissedAt)
}

func serveDismissRoute(h *UnmatchedHandler, rawPath, contentType, body string) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	r.Post("/api/unmatched/{orderId}/dismiss", h.Dismiss)

	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(http.MethodPost, rawPath, nil)
	} else {
		req = httptest.NewRequest(http.MethodPost, rawPath, strings.NewReader(body))
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestUnmatchedHandler_List(t *testing.T) {
	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		h := NewUnmatchedHandler(nil)
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/unmatched", nil))

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
	})

	t.Run("returns 200 with empty arrays and omitted provider when queue is empty", func(t *testing.T) {
		h := NewUnmatchedHandler(storage.NewMockRepository())
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/unmatched", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		var raw map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
		_, hasProvider := raw["provider"]
		assert.False(t, hasProvider, "empty provider should be omitted")
		assert.NotNil(t, raw["orders"])
		assert.NotNil(t, raw["suggested_retries"])

		var resp dto.UnmatchedListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.False(t, resp.StaleOnly)
		assert.False(t, resp.IncludeAll)
		assert.Empty(t, resp.Orders)
		assert.Empty(t, resp.SuggestedRetries)
		assert.Equal(t, dto.UnmatchedSummaryResponse{}, resp.Summary)
	})

	t.Run("rejects invalid query parameters with 400", func(t *testing.T) {
		h := NewUnmatchedHandler(storage.NewMockRepository())
		for _, query := range []string{
			"stale=nope",
			"all=maybe",
			"limit=0",
			"limit=-5",
			"limit=abc",
			"state=bogus",
			"stale=true&all=true",
			"stale=true&all=true&state=open",
			"stale=true&state=all",
			"stale=true&state=dismissed",
			"stale=true&state=resolved",
			"provider=unknown",
			"provider=walmart,costco",
			"provider=walmart:acct",
		} {
			rec := httptest.NewRecorder()
			h.List(rec, httptest.NewRequest(http.MethodGet, "/api/unmatched?"+query, nil))
			assert.Equal(t, http.StatusBadRequest, rec.Code, "query=%s", query)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code, "query=%s", query)
		}
	})

	t.Run("filters by state, stale, provider:account, clamps limit, and sanitizes diagnostics", func(t *testing.T) {
		now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
		repo := storage.NewMockRepository()
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:      "WMT-STALE",
			Provider:     "walmart",
			OrderDate:    now.AddDate(0, 0, -10),
			OrderTotal:   42.50,
			ItemsSummary: "Paper Towels",
			Reason:       "failed with session_id=supersecret at /Users/alice/cookies.json",
		}))
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "AMZ-WIFE-8",
			Provider:   "amazon",
			Account:    "wife",
			OrderDate:  now.AddDate(0, 0, -8),
			OrderTotal: 31.40,
			Reason:     "no matching transaction found",
		}))
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "TGT-FRESH-2",
			Provider:   "target",
			Account:    "default",
			OrderDate:  now.AddDate(0, 0, -2),
			OrderTotal: 19.99,
			Reason:     "payment pending",
		}))
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "CST-DISM",
			Provider:   "costco",
			OrderDate:  now.AddDate(0, 0, -12),
			OrderTotal: 99.00,
			Reason:     "no match",
		}))
		_, err := repo.DismissUnmatchedOrder("CST-DISM", "unlinked card", now)
		require.NoError(t, err)

		spyRepo := &failingUnmatchedRepo{Repository: repo}
		h := NewUnmatchedHandler(spyRepo)
		h.now = func() time.Time { return now }

		// Omitted limit defaults to 200.
		recDefault := httptest.NewRecorder()
		h.List(recDefault, httptest.NewRequest(http.MethodGet, "/api/unmatched", nil))
		require.Equal(t, http.StatusOK, recDefault.Code)
		require.NotNil(t, spyRepo.lastFilter)
		assert.Equal(t, 200, spyRepo.lastFilter.Limit)

		// Limit above 500 is clamped to 500.
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/unmatched?limit=999", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, 500, spyRepo.lastFilter.Limit)
		assert.NotContains(t, rec.Body.String(), "supersecret")
		assert.NotContains(t, rec.Body.String(), "/Users/alice/")

		var resp dto.UnmatchedListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, dto.UnmatchedSummaryResponse{Total: 3, Open: 3, Pending: 1, Stale: 2}, resp.Summary)
		require.Len(t, resp.SuggestedRetries, 2)
		assert.Equal(t, dto.SuggestedRetryResponse{
			Provider:     "walmart",
			LookbackDays: 12,
			Command:      "itemize walmart -days 12",
		}, resp.SuggestedRetries[0])
		assert.Equal(t, dto.SuggestedRetryResponse{
			Provider:     "amazon",
			Account:      "wife",
			LookbackDays: 10,
			Command:      "itemize amazon -account wife -days 10",
		}, resp.SuggestedRetries[1])

		// Provider:account + stale
		recWife := httptest.NewRecorder()
		h.List(recWife, httptest.NewRequest(http.MethodGet, "/api/unmatched?provider=amazon:wife&stale=true", nil))
		require.Equal(t, http.StatusOK, recWife.Code)
		var wifeResp dto.UnmatchedListResponse
		require.NoError(t, json.Unmarshal(recWife.Body.Bytes(), &wifeResp))
		assert.True(t, wifeResp.StaleOnly)
		assert.Equal(t, "amazon:wife", wifeResp.Provider)
		require.Len(t, wifeResp.Orders, 1)
		assert.Equal(t, "AMZ-WIFE-8", wifeResp.Orders[0].OrderID)

		// state=dismissed + all=true (all=true without state)
		recDism := httptest.NewRecorder()
		h.List(recDism, httptest.NewRequest(http.MethodGet, "/api/unmatched?state=dismissed", nil))
		require.Equal(t, http.StatusOK, recDism.Code)
		var dismResp dto.UnmatchedListResponse
		require.NoError(t, json.Unmarshal(recDism.Body.Bytes(), &dismResp))
		assert.False(t, dismResp.IncludeAll)
		assert.Equal(t, 1, dismResp.Summary.Dismissed)
		require.Len(t, dismResp.Orders, 1)
		assert.Equal(t, "CST-DISM", dismResp.Orders[0].OrderID)

		recAll := httptest.NewRecorder()
		h.List(recAll, httptest.NewRequest(http.MethodGet, "/api/unmatched?all=true", nil))
		require.Equal(t, http.StatusOK, recAll.Code)
		var allResp dto.UnmatchedListResponse
		require.NoError(t, json.Unmarshal(recAll.Body.Bytes(), &allResp))
		assert.True(t, allResp.IncludeAll)
		assert.Equal(t, 4, allResp.Summary.Total)
	})

	t.Run("returns 500 on storage failure", func(t *testing.T) {
		h := NewUnmatchedHandler(&failingUnmatchedRepo{
			Repository: storage.NewMockRepository(),
			listErr:    errors.New("sqlite busy"),
		})
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/unmatched", nil))

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeInternalError, apiErr.Code)
	})
}

func TestUnmatchedHandler_Dismiss(t *testing.T) {
	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		h := NewUnmatchedHandler(nil)
		rec := serveDismissRoute(h, "/api/unmatched/ORD-1/dismiss", "application/json", `{}`)

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
	})

	t.Run("enforces Content-Type, MaxBytesReader, path decoding, and strict JSON decoding", func(t *testing.T) {
		h := NewUnmatchedHandler(storage.NewMockRepository())

		// Missing / wrong Content-Type -> 415
		for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded"} {
			rec := serveDismissRoute(h, "/api/unmatched/ORD-1/dismiss", ct, `{}`)
			assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code, "ct=%q", ct)
		}

		// Oversized body (>64KiB) -> 413
		oversized := `{"reason":"` + strings.Repeat("a", maxUnmatchedRequestBytes+1024) + `"}`
		recTooBig := serveDismissRoute(h, "/api/unmatched/ORD-1/dismiss", "application/json", oversized)
		assert.Equal(t, http.StatusRequestEntityTooLarge, recTooBig.Code)
		var bigErr dto.APIError
		require.NoError(t, json.NewDecoder(recTooBig.Body).Decode(&bigErr))
		assert.Equal(t, dto.ErrCodePayloadTooLarge, bigErr.Code)

		// Malformed, unknown field, trailing JSON -> 400
		for _, body := range []string{`{invalid`, `{"unknown":1}`, `{}{}`} {
			rec := serveDismissRoute(h, "/api/unmatched/ORD-1/dismiss", "application/json", body)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", body)
		}

		// Percent-encoded whitespace orderId (both uppercase and lowercase RawPath hex) -> 400
		for _, path := range []string{"/api/unmatched/%20%20/dismiss", "/api/unmatched/%09%0a/dismiss"} {
			recBlank := serveDismissRoute(h, path, "application/json", `{}`)
			assert.Equal(t, http.StatusBadRequest, recBlank.Code, "path=%s", path)
		}

		// Malformed RawPath percent escape -> 400
		badReq := httptest.NewRequest(http.MethodPost, "/api/unmatched/ORD-1/dismiss", strings.NewReader(`{}`))
		badReq.URL.RawPath = "/api/unmatched/%ZZ/dismiss"
		badReq.Header.Set("Content-Type", "application/json")
		r := chi.NewRouter()
		r.Post("/api/unmatched/{orderId}/dismiss", h.Dismiss)
		badRec := httptest.NewRecorder()
		r.ServeHTTP(badRec, badReq)
		assert.Equal(t, http.StatusBadRequest, badRec.Code)
	})

	t.Run("dismisses open orders (including percent-encoded IDs) and maps 404, 409, and 500", func(t *testing.T) {
		now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
		repo := storage.NewMockRepository()
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "ORD-1",
			Provider:   "walmart",
			OrderDate:  now.AddDate(0, 0, -7),
			OrderTotal: 25.00,
		}))
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "ORD-2",
			Provider:   "walmart",
			OrderDate:  now.AddDate(0, 0, -7),
			OrderTotal: 15.00,
		}))
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "homedepot-refund:WN123456",
			Provider:   "homedepot",
			OrderDate:  now.AddDate(0, 0, -7),
			OrderTotal: 42.00,
		}))
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "ORD%201",
			Provider:   "walmart",
			OrderDate:  now.AddDate(0, 0, -7),
			OrderTotal: 11.00,
		}))
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "ORD-RESOLVED",
			Provider:   "costco",
			OrderDate:  now.AddDate(0, 0, -9),
			OrderTotal: 80.00,
		}))
		require.NoError(t, repo.ResolveUnmatchedOrder("ORD-RESOLVED", "txn-1", now))

		h := NewUnmatchedHandler(repo)
		h.now = func() time.Time { return now }

		// Dismiss with reason and charset parameter in Content-Type -> 200
		rec := serveDismissRoute(h, "/api/unmatched/ORD-1/dismiss", "application/json; charset=utf-8", `{"reason":"paid on unlinked card"}`)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.DismissUnmatchedResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, dto.DismissUnmatchedResponse{
			OrderID:   "ORD-1",
			Reason:    "paid on unlinked card",
			Dismissed: true,
		}, resp)

		// Dismiss with empty body (nil body) -> 200
		recEmpty := serveDismissRoute(h, "/api/unmatched/ORD-2/dismiss", "application/json", "")
		require.Equal(t, http.StatusOK, recEmpty.Code)
		var emptyResp dto.DismissUnmatchedResponse
		require.NoError(t, json.NewDecoder(recEmpty.Body).Decode(&emptyResp))
		assert.Equal(t, dto.DismissUnmatchedResponse{OrderID: "ORD-2", Dismissed: true}, emptyResp)

		// Dismiss Home Depot refund ID percent-encoded by UI encodeURIComponent (sets r.URL.RawPath) -> 200
		recHD := serveDismissRoute(h, "/api/unmatched/homedepot-refund%3AWN123456/dismiss", "application/json", `{"reason":"store credit"}`)
		require.Equal(t, http.StatusOK, recHD.Code)
		var hdResp dto.DismissUnmatchedResponse
		require.NoError(t, json.NewDecoder(recHD.Body).Decode(&hdResp))
		assert.Equal(t, dto.DismissUnmatchedResponse{
			OrderID:   "homedepot-refund:WN123456",
			Reason:    "store credit",
			Dismissed: true,
		}, hdResp)

		// Dismiss ID with literal "%20" sent as "%2520" (RawPath == "") -> 200 without double-unescaping
		recPct := serveDismissRoute(h, "/api/unmatched/ORD%25201/dismiss", "application/json", `{}`)
		require.Equal(t, http.StatusOK, recPct.Code)
		var pctResp dto.DismissUnmatchedResponse
		require.NoError(t, json.NewDecoder(recPct.Body).Decode(&pctResp))
		assert.Equal(t, dto.DismissUnmatchedResponse{OrderID: "ORD%201", Dismissed: true}, pctResp)

		// Re-dismiss already-dismissed -> 409 unmatched_not_open
		recDism := serveDismissRoute(h, "/api/unmatched/ORD-1/dismiss", "application/json", `{}`)
		assert.Equal(t, http.StatusConflict, recDism.Code)
		var dismErr dto.APIError
		require.NoError(t, json.NewDecoder(recDism.Body).Decode(&dismErr))
		assert.Equal(t, dto.ErrCodeUnmatchedNotOpen, dismErr.Code)

		// Dismiss already-resolved -> 409 unmatched_not_open
		recRes := serveDismissRoute(h, "/api/unmatched/ORD-RESOLVED/dismiss", "application/json", `{}`)
		assert.Equal(t, http.StatusConflict, recRes.Code)
		var resErr dto.APIError
		require.NoError(t, json.NewDecoder(recRes.Body).Decode(&resErr))
		assert.Equal(t, dto.ErrCodeUnmatchedNotOpen, resErr.Code)

		// Nonexistent -> 404 not_found
		recMissing := serveDismissRoute(h, "/api/unmatched/NO-SUCH-ORDER/dismiss", "application/json", `{}`)
		assert.Equal(t, http.StatusNotFound, recMissing.Code)
		var missErr dto.APIError
		require.NoError(t, json.NewDecoder(recMissing.Body).Decode(&missErr))
		assert.Equal(t, dto.ErrCodeNotFound, missErr.Code)

		// Storage failure -> 500
		hErr := NewUnmatchedHandler(&failingUnmatchedRepo{
			Repository: repo,
			dismissErr: errors.New("disk full"),
		})
		recErr := serveDismissRoute(hErr, "/api/unmatched/ORD-1/dismiss", "application/json", `{}`)
		assert.Equal(t, http.StatusInternalServerError, recErr.Code)
	})
}

func TestUnmatchedHandler_Clear(t *testing.T) {
	t.Run("returns 503 when repository is nil", func(t *testing.T) {
		h := NewUnmatchedHandler(nil)
		req := httptest.NewRequest(http.MethodPost, "/api/unmatched/clear", bytes.NewBufferString(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.Clear(rec, req)

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	t.Run("enforces Content-Type, MaxBytesReader, and JSON validation", func(t *testing.T) {
		h := NewUnmatchedHandler(storage.NewMockRepository())

		req415 := httptest.NewRequest(http.MethodPost, "/api/unmatched/clear", bytes.NewBufferString(`{}`))
		req415.Header.Set("Content-Type", "text/plain")
		rec415 := httptest.NewRecorder()
		h.Clear(rec415, req415)
		assert.Equal(t, http.StatusUnsupportedMediaType, rec415.Code)

		req413 := httptest.NewRequest(http.MethodPost, "/api/unmatched/clear", strings.NewReader(`{"reason":"`+strings.Repeat("x", maxUnmatchedRequestBytes+1024)+`"}`))
		req413.Header.Set("Content-Type", "application/json")
		rec413 := httptest.NewRecorder()
		h.Clear(rec413, req413)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec413.Code)

		for _, body := range []string{
			`{"older_than_days":-1}`,
			`{"older_than_days":36501}`,
			`{"provider":"bad"}`,
			`{"provider":"walmart,costco"}`,
			`{"unknown":true}`,
		} {
			req := httptest.NewRequest(http.MethodPost, "/api/unmatched/clear", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.Clear(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", body)
		}
	})

	t.Run("defaults older_than_days to 5 and reason to cleared via API; explicit 0 clears all", func(t *testing.T) {
		now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
		repo := storage.NewMockRepository()
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "STALE-6",
			Provider:   "walmart",
			OrderDate:  now.AddDate(0, 0, -6),
			OrderTotal: 30.00,
		}))
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "FRESH-3",
			Provider:   "walmart",
			OrderDate:  now.AddDate(0, 0, -3),
			OrderTotal: 12.00,
		}))
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "TODAY-0",
			Provider:   "amazon",
			Account:    "wife",
			OrderDate:  now,
			OrderTotal: 18.00,
		}))

		h := NewUnmatchedHandler(repo)
		h.now = func() time.Time { return now }

		// Omitted older_than_days -> defaults to 5, reason defaults to "cleared via API"
		req1 := httptest.NewRequest(http.MethodPost, "/api/unmatched/clear", strings.NewReader(`{}`))
		req1.Header.Set("Content-Type", "application/json")
		rec1 := httptest.NewRecorder()
		h.Clear(rec1, req1)
		require.Equal(t, http.StatusOK, rec1.Code)
		var resp1 dto.ClearUnmatchedResponse
		require.NoError(t, json.NewDecoder(rec1.Body).Decode(&resp1))
		assert.Equal(t, dto.ClearUnmatchedResponse{
			OlderThanDays:  5,
			Reason:         "cleared via API",
			DismissedCount: 1,
		}, resp1)

		// Explicit 0 scoped to amazon:wife clears TODAY-0 only (leaves FRESH-3 open)
		req2 := httptest.NewRequest(http.MethodPost, "/api/unmatched/clear", strings.NewReader(`{"older_than_days":0,"provider":"amazon:wife","reason":"reset"}`))
		req2.Header.Set("Content-Type", "application/json")
		rec2 := httptest.NewRecorder()
		h.Clear(rec2, req2)
		require.Equal(t, http.StatusOK, rec2.Code)
		var resp2 dto.ClearUnmatchedResponse
		require.NoError(t, json.NewDecoder(rec2.Body).Decode(&resp2))
		assert.Equal(t, dto.ClearUnmatchedResponse{
			OlderThanDays:  0,
			Provider:       "amazon:wife",
			Reason:         "reset",
			DismissedCount: 1,
		}, resp2)

		// Empty body with Content-Type: application/json also accepted (defaults to 5d -> 0 dismissed now)
		req3 := httptest.NewRequest(http.MethodPost, "/api/unmatched/clear", strings.NewReader(""))
		req3.Header.Set("Content-Type", "application/json")
		rec3 := httptest.NewRecorder()
		h.Clear(rec3, req3)
		require.Equal(t, http.StatusOK, rec3.Code)
		var resp3 dto.ClearUnmatchedResponse
		require.NoError(t, json.NewDecoder(rec3.Body).Decode(&resp3))
		assert.Equal(t, int64(0), resp3.DismissedCount)

		// Remaining FRESH-3 still open
		open, err := repo.ListUnmatchedOrders(storage.UnmatchedFilter{State: storage.UnmatchedStateOpen})
		require.NoError(t, err)
		require.Len(t, open, 1)
		assert.Equal(t, "FRESH-3", open[0].OrderID)
	})

	t.Run("returns 500 on storage failure", func(t *testing.T) {
		h := NewUnmatchedHandler(&failingUnmatchedRepo{
			Repository: storage.NewMockRepository(),
			clearErr:   errors.New("sqlite locked"),
		})
		req := httptest.NewRequest(http.MethodPost, "/api/unmatched/clear", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.Clear(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
	})
}
