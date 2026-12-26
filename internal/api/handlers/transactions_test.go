package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/api/dto"
)

func staticMonarch(c *monarch.Client) MonarchProvider {
	return func() (*monarch.Client, error) { return c, nil }
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func newTestMonarchClient(t *testing.T, fn func(*http.Request) (*http.Response, error)) *monarch.Client {
	t.Helper()
	client, err := monarch.NewClient(&monarch.ClientOptions{
		BaseURL:    "https://monarch.test",
		HTTPClient: &http.Client{Transport: roundTripFunc(fn)},
		Cookie:     "session_id=test",
	})
	require.NoError(t, err)
	return client
}

func jsonResponse(status int, payload any) *http.Response {
	body, _ := json.Marshal(payload)
	hdr := make(http.Header)
	hdr.Set("Content-Type", "application/json")
	return &http.Response{
		StatusCode: status,
		Header:     hdr,
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
}

func withIDParam(req *http.Request, id string) *http.Request {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", id)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

type stubTransactionService struct {
	monarch.TransactionService
	getFn func(ctx context.Context, id string) (*monarch.TransactionDetails, error)
}

func (s *stubTransactionService) Get(ctx context.Context, id string) (*monarch.TransactionDetails, error) {
	return s.getFn(ctx, id)
}

func TestTransactionsHandler_List_ClampsQueryParams(t *testing.T) {
	type capturedVars struct {
		Limit   int `json:"limit"`
		Offset  int `json:"offset"`
		Filters struct {
			StartDate string `json:"startDate"`
			EndDate   string `json:"endDate"`
			Search    string `json:"search"`
		} `json:"filters"`
	}

	tests := []struct {
		name         string
		query        string
		wantLimit    int
		wantOffset   int
		wantDaysBack int
		wantSearch   string
	}{
		{
			name:         "defaults when omitted",
			query:        "",
			wantLimit:    50,
			wantOffset:   0,
			wantDaysBack: 30,
		},
		{
			name:         "clamps negative and zero values to safe bounds",
			query:        "?limit=-5&offset=-10&days_back=-15",
			wantLimit:    50,
			wantOffset:   0,
			wantDaysBack: 30,
		},
		{
			name:         "clamps zero limit and days_back to defaults",
			query:        "?limit=0&offset=0&days_back=0",
			wantLimit:    50,
			wantOffset:   0,
			wantDaysBack: 30,
		},
		{
			name:         "clamps excessively large limit and days_back to upper bounds",
			query:        "?limit=9999&offset=25&days_back=5000",
			wantLimit:    500,
			wantOffset:   25,
			wantDaysBack: 365,
		},
		{
			name:         "preserves valid in-range params and search",
			query:        "?limit=100&offset=10&days_back=7&search=walmart",
			wantLimit:    100,
			wantOffset:   10,
			wantDaysBack: 7,
			wantSearch:   "walmart",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got capturedVars
			mClient := newTestMonarchClient(t, func(r *http.Request) (*http.Response, error) {
				var req struct {
					Variables capturedVars `json:"variables"`
				}
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(body, &req))
				got = req.Variables

				return jsonResponse(http.StatusOK, map[string]any{
					"data": map[string]any{
						"allTransactions": map[string]any{
							"totalCount": 0,
							"results":    []any{},
						},
					},
				}), nil
			})

			h := NewTransactionsHandler(staticMonarch(mClient))
			req := httptest.NewRequest(http.MethodGet, "/api/transactions"+tc.query, nil)
			rec := httptest.NewRecorder()

			h.List(rec, req)

			require.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, tc.wantLimit, got.Limit)
			assert.Equal(t, tc.wantOffset, got.Offset)
			assert.Equal(t, tc.wantSearch, got.Filters.Search)

			startDate, err := time.Parse("2006-01-02", got.Filters.StartDate)
			require.NoError(t, err)
			endDate, err := time.Parse("2006-01-02", got.Filters.EndDate)
			require.NoError(t, err)
			assert.Equal(t, tc.wantDaysBack, int(endDate.Sub(startDate).Hours()/24))

			var resp dto.TransactionListResponse
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
			assert.Equal(t, tc.wantLimit, resp.Limit)
			assert.Equal(t, tc.wantOffset, resp.Offset)
		})
	}
}

func TestTransactionsHandler_List_FilteringMappingAndErrors(t *testing.T) {
	t.Run("maps transaction fields and filters pending when requested", func(t *testing.T) {
		mClient := newTestMonarchClient(t, func(r *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, map[string]any{
				"data": map[string]any{
					"allTransactions": map[string]any{
						"totalCount": 2,
						"results": []map[string]any{
							{
								"id":          "txn-pending",
								"date":        "2026-12-01",
								"amount":      -42.50,
								"pending":     true,
								"plaidName":   "WALMART",
								"notes":       "groceries",
								"merchant":    map[string]any{"id": "m1", "name": "Walmart"},
								"account":     map[string]any{"id": "a1", "displayName": "Chase Visa", "mask": "1234"},
								"category":    map[string]any{"id": "c1", "name": "Groceries", "group": map[string]any{"id": "g1", "name": "Food", "type": "expense"}},
								"tags":        []map[string]any{{"id": "t1", "name": "itemize", "color": "#00ff00"}},
								"createdAt":   "2026-12-01T10:00:00Z",
								"updatedAt":   "2026-12-01T11:00:00Z",
								"needsReview": true,
							},
							{
								"id":      "txn-posted",
								"date":    "2026-12-02",
								"amount":  -19.99,
								"pending": false,
							},
						},
					},
				},
			}), nil
		})

		h := NewTransactionsHandler(staticMonarch(mClient))
		req := httptest.NewRequest(http.MethodGet, "/api/transactions?pending=true", nil)
		rec := httptest.NewRecorder()

		h.List(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		var resp dto.TransactionListResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		require.Len(t, resp.Transactions, 1)
		txn := resp.Transactions[0]
		assert.Equal(t, "txn-pending", txn.ID)
		assert.Equal(t, -42.50, txn.Amount)
		assert.True(t, txn.Pending)
		require.NotNil(t, txn.Merchant)
		assert.Equal(t, "Walmart", txn.Merchant.Name)
		require.NotNil(t, txn.Account)
		assert.Equal(t, "Chase Visa", txn.Account.DisplayName)
		require.NotNil(t, txn.Category)
		require.NotNil(t, txn.Category.Group)
		assert.Equal(t, "Food", txn.Category.Group.Name)
		require.Len(t, txn.Tags, 1)
		assert.Equal(t, "itemize", txn.Tags[0].Name)
	})

	t.Run("returns 500 Internal Server Error on Monarch query failure", func(t *testing.T) {
		mClient := newTestMonarchClient(t, func(r *http.Request) (*http.Response, error) {
			return nil, errors.New("upstream unavailable")
		})

		h := NewTransactionsHandler(staticMonarch(mClient))
		req := httptest.NewRequest(http.MethodGet, "/api/transactions", nil)
		rec := httptest.NewRecorder()

		h.List(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeInternalError, apiErr.Code)
	})
}

func TestTransactionsHandler_Get(t *testing.T) {
	t.Run("returns 400 on malformed percent-encoded transaction ID", func(t *testing.T) {
		h := NewTransactionsHandler(staticMonarch(&monarch.Client{}))
		req := withIDParam(httptest.NewRequest(http.MethodGet, "/api/transactions/txn-1", nil), "%ZZ")
		req.URL.RawPath = "/api/transactions/%ZZ"
		rec := httptest.NewRecorder()

		h.Get(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code)
		assert.Equal(t, "invalid transaction ID encoding", apiErr.Message)
	})

	t.Run("returns 400 when transaction ID is missing", func(t *testing.T) {
		h := NewTransactionsHandler(staticMonarch(&monarch.Client{}))
		req := httptest.NewRequest(http.MethodGet, "/api/transactions/", nil)
		rec := httptest.NewRecorder()

		h.Get(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code)
	})

	t.Run("returns 404 when Monarch returns wrapped ErrNotFound", func(t *testing.T) {
		mClient := &monarch.Client{
			Transactions: &stubTransactionService{
				getFn: func(_ context.Context, _ string) (*monarch.TransactionDetails, error) {
					return nil, fmt.Errorf("failed to get transaction: %w", monarch.ErrNotFound)
				},
			},
		}

		h := NewTransactionsHandler(staticMonarch(mClient))
		req := withIDParam(httptest.NewRequest(http.MethodGet, "/api/transactions/txn-missing", nil), "txn-missing")
		rec := httptest.NewRecorder()

		h.Get(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeNotFound, apiErr.Code)
	})

	t.Run("returns 404 when Monarch returns null transaction", func(t *testing.T) {
		mClient := newTestMonarchClient(t, func(r *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, map[string]any{
				"data": map[string]any{"getTransaction": nil},
			}), nil
		})

		h := NewTransactionsHandler(staticMonarch(mClient))
		req := withIDParam(httptest.NewRequest(http.MethodGet, "/api/transactions/txn-null", nil), "txn-null")
		rec := httptest.NewRecorder()

		h.Get(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeNotFound, apiErr.Code)
	})

	t.Run("returns 500 on unexpected Monarch error", func(t *testing.T) {
		mClient := &monarch.Client{
			Transactions: &stubTransactionService{
				getFn: func(_ context.Context, _ string) (*monarch.TransactionDetails, error) {
					return nil, errors.New("connection reset")
				},
			},
		}

		h := NewTransactionsHandler(staticMonarch(mClient))
		req := withIDParam(httptest.NewRequest(http.MethodGet, "/api/transactions/txn-err", nil), "txn-err")
		rec := httptest.NewRecorder()

		h.Get(rec, req)

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeInternalError, apiErr.Code)
	})

	t.Run("returns 200 with full transaction detail payload", func(t *testing.T) {
		reviewed := monarch.Date{Time: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)}
		mClient := &monarch.Client{
			Transactions: &stubTransactionService{
				getFn: func(_ context.Context, id string) (*monarch.TransactionDetails, error) {
					assert.Equal(t, "txn-123", id)
					return &monarch.TransactionDetails{
						Transaction: &monarch.Transaction{
							ID:         "txn-123",
							Date:       monarch.Date{Time: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
							Amount:     -55.00,
							HasSplits:  true,
							ReviewedAt: &reviewed,
							Merchant:   &monarch.Merchant{ID: "m1", Name: "Walmart"},
						},
						OriginalMerchant: "WAL-MART #123",
						OriginalCategory: &monarch.TransactionCategory{ID: "c0", Name: "Shopping"},
						Splits: []*monarch.TransactionSplit{
							{
								ID:       "s1",
								Amount:   -30.00,
								Notes:    "Milk",
								Merchant: &monarch.Merchant{ID: "m1", Name: "Walmart"},
								Category: &monarch.TransactionCategory{ID: "c1", Name: "Groceries"},
							},
						},
					}, nil
				},
			},
		}

		h := NewTransactionsHandler(staticMonarch(mClient))
		req := withIDParam(httptest.NewRequest(http.MethodGet, "/api/transactions/txn-123", nil), "txn-123")
		rec := httptest.NewRecorder()

		h.Get(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.TransactionDetailResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, "txn-123", resp.ID)
		assert.Equal(t, "2026-12-03", resp.ReviewedAt)
		assert.Equal(t, "WAL-MART #123", resp.OriginalMerchant)
		require.NotNil(t, resp.OriginalCategory)
		assert.Equal(t, "Shopping", resp.OriginalCategory.Name)
		require.Len(t, resp.Splits, 1)
		assert.Equal(t, "s1", resp.Splits[0].ID)
		assert.Equal(t, -30.00, resp.Splits[0].Amount)
		require.NotNil(t, resp.Splits[0].Category)
		assert.Equal(t, "Groceries", resp.Splits[0].Category.Name)
	})
	t.Run("decodes percent-encoded ID when RawPath is set and rejects invalid encoding", func(t *testing.T) {
		var gotID string
		mClient := &monarch.Client{
			Transactions: &stubTransactionService{
				getFn: func(_ context.Context, id string) (*monarch.TransactionDetails, error) {
					gotID = id
					return &monarch.TransactionDetails{
						Transaction: &monarch.Transaction{
							ID:     id,
							Date:   monarch.Date{Time: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)},
							Amount: -12.34,
						},
					}, nil
				},
			},
		}
		h := NewTransactionsHandler(staticMonarch(mClient))

		reqEncoded := withIDParam(httptest.NewRequest(http.MethodGet, "/api/transactions/txn/1:a", nil), "txn%2F1%3Aa")
		reqEncoded.URL.RawPath = "/api/transactions/txn%2F1%3Aa"
		recEncoded := httptest.NewRecorder()
		h.Get(recEncoded, reqEncoded)
		require.Equal(t, http.StatusOK, recEncoded.Code)
		assert.Equal(t, "txn/1:a", gotID)

		// Without RawPath, chi already decoded the path, so literal '%' is preserved.
		gotID = ""
		reqLiteral := withIDParam(httptest.NewRequest(http.MethodGet, "/api/transactions/txn%25id", nil), "txn%25id")
		reqLiteral.URL.RawPath = ""
		recLiteral := httptest.NewRecorder()
		h.Get(recLiteral, reqLiteral)
		require.Equal(t, http.StatusOK, recLiteral.Code)
		assert.Equal(t, "txn%25id", gotID)

		reqBad := withIDParam(httptest.NewRequest(http.MethodGet, "/api/transactions/bad%25ZZ", nil), "bad%ZZ")
		reqBad.URL.RawPath = "/api/transactions/bad%ZZ"
		recBad := httptest.NewRecorder()
		h.Get(recBad, reqBad)
		require.Equal(t, http.StatusBadRequest, recBad.Code)
	})
}

func TestTransactionsHandler_UTCTimestampSerialization(t *testing.T) {
	mst := time.FixedZone("MST", -7*3600)
	ist := time.FixedZone("IST", 5*3600+30*60)

	createdMST := time.Date(2026, 12, 13, 21, 16, 19, 0, mst)
	updatedIST := time.Date(2026, 12, 14, 1, 15, 30, 0, ist)
	reviewedMST := monarch.Date{Time: time.Date(2026, 12, 13, 21, 16, 19, 0, mst)}

	mClient := &monarch.Client{
		Transactions: &stubTransactionService{
			getFn: func(_ context.Context, id string) (*monarch.TransactionDetails, error) {
				return &monarch.TransactionDetails{
					Transaction: &monarch.Transaction{
						ID:         id,
						Date:       monarch.Date{Time: time.Date(2026, 12, 13, 21, 16, 19, 0, mst)},
						Amount:     -42.00,
						CreatedAt:  monarch.Date{Time: createdMST},
						UpdatedAt:  monarch.Date{Time: updatedIST},
						ReviewedAt: &reviewedMST,
					},
				}, nil
			},
		},
	}

	h := NewTransactionsHandler(staticMonarch(mClient))
	req := withIDParam(httptest.NewRequest(http.MethodGet, "/api/transactions/txn-tz", nil), "txn-tz")
	rec := httptest.NewRecorder()
	h.Get(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var resp dto.TransactionDetailResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))

	assert.Equal(t, "2026-12-13", resp.Date)
	assert.Equal(t, "2026-12-13", resp.ReviewedAt)
	assert.Equal(t, "2026-12-14T04:16:19Z", resp.CreatedAt)
	assert.Equal(t, "2026-12-13T19:45:30Z", resp.UpdatedAt)

	parsedCreated, err := time.Parse(time.RFC3339, resp.CreatedAt)
	require.NoError(t, err)
	assert.True(t, parsedCreated.Equal(createdMST.Truncate(time.Second)))

	parsedUpdated, err := time.Parse(time.RFC3339, resp.UpdatedAt)
	require.NoError(t, err)
	assert.True(t, parsedUpdated.Equal(updatedIST.Truncate(time.Second)))
}

func TestTransactionsHandler_LazyProviderAndMonarchErrors(t *testing.T) {
	t.Run("returns 503 when provider is nil or unconfigured", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			provider MonarchProvider
		}{
			{"nil provider", nil},
			{"ErrMonarchNotConfigured", func() (*monarch.Client, error) { return nil, clients.ErrMonarchNotConfigured }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := NewTransactionsHandler(tc.provider)
				recList := httptest.NewRecorder()
				h.List(recList, httptest.NewRequest(http.MethodGet, "/api/transactions", nil))
				assert.Equal(t, http.StatusServiceUnavailable, recList.Code)

				recGet := httptest.NewRecorder()
				h.Get(recGet, withIDParam(httptest.NewRequest(http.MethodGet, "/api/transactions/txn-1", nil), "txn-1"))
				assert.Equal(t, http.StatusServiceUnavailable, recGet.Code)
			})
		}
	})

	t.Run("returns 502 monarch_auth_failed on Monarch auth rejection", func(t *testing.T) {
		mClient := newTestMonarchClient(t, func(*http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusUnauthorized, map[string]any{"detail": "Unauthorized"}), nil
		})
		h := NewTransactionsHandler(staticMonarch(mClient))

		recList := httptest.NewRecorder()
		h.List(recList, httptest.NewRequest(http.MethodGet, "/api/transactions", nil))
		assert.Equal(t, http.StatusBadGateway, recList.Code)
		var listErr dto.APIError
		require.NoError(t, json.NewDecoder(recList.Body).Decode(&listErr))
		assert.Equal(t, dto.ErrCodeMonarchAuthFailed, listErr.Code)

		recGet := httptest.NewRecorder()
		h.Get(recGet, withIDParam(httptest.NewRequest(http.MethodGet, "/api/transactions/txn-1", nil), "txn-1"))
		assert.Equal(t, http.StatusBadGateway, recGet.Code)
		var getErr dto.APIError
		require.NoError(t, json.NewDecoder(recGet.Body).Decode(&getErr))
		assert.Equal(t, dto.ErrCodeMonarchAuthFailed, getErr.Code)
	})
}
