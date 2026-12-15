package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/targets"
	domainlearn "github.com/eshaffer321/itemize/internal/domain/learn"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

// =============================================================================
// API Integration Tests
// =============================================================================
// These tests use real SQLite databases to test the full stack:
// HTTP request → Router → Handlers → Storage → SQLite
//
// This catches issues that mock-based tests miss, like:
// - SQL NULL handling errors (the bug we fixed!)
// - JSON serialization through the full pipeline
// - Router configuration and middleware

func createTestServer(t *testing.T) (*httptest.Server, *storage.Storage, func()) {
	t.Helper()

	// Create temp database
	tmpFile, err := os.CreateTemp("", "api_integration_*.db")
	require.NoError(t, err)
	tmpFile.Close()

	// Create real storage
	store, err := storage.NewStorage(tmpFile.Name())
	require.NoError(t, err)

	// Create real server with real storage
	cfg := api.DefaultConfig()
	server := api.NewServer(cfg, store, nil, nil, nil) // nil syncService, nil monarchClient, nil logger = use defaults

	// Create test server
	ts := httptest.NewServer(server.Router())

	cleanup := func() {
		ts.Close()
		store.Close()
		os.Remove(tmpFile.Name())
	}

	return ts, store, cleanup
}

func TestAPI_Integration_HealthCheck(t *testing.T) {
	ts, _, cleanup := createTestServer(t)
	defer cleanup()

	resp, err := http.Get(ts.URL + "/health")
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	var health dto.HealthResponse
	err = json.NewDecoder(resp.Body).Decode(&health)
	require.NoError(t, err)

	assert.Equal(t, "ok", health.Status)
}

func TestAPI_Integration_ListOrders_Empty(t *testing.T) {
	ts, _, cleanup := createTestServer(t)
	defer cleanup()

	resp, err := http.Get(ts.URL + "/api/orders")
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	var result dto.OrderListResponse
	err = json.NewDecoder(resp.Body).Decode(&result)
	require.NoError(t, err)

	assert.Equal(t, 0, result.TotalCount)
	assert.Empty(t, result.Orders)
}

func TestAPI_Integration_ListOrders_WithData(t *testing.T) {
	ts, store, cleanup := createTestServer(t)
	defer cleanup()

	// Insert test data
	now := time.Now()
	records := []*storage.ProcessingRecord{
		{
			OrderID:     "ORDER-1",
			Provider:    "walmart",
			Status:      "success",
			OrderTotal:  100.00,
			OrderDate:   now,
			ProcessedAt: now,
			Items: []storage.OrderItem{
				{Name: "Milk", Quantity: 1, UnitPrice: 3.99, TotalPrice: 3.99, Category: "Groceries"},
			},
		},
		{
			OrderID:     "ORDER-2",
			Provider:    "costco",
			Status:      "failed",
			OrderTotal:  200.00,
			OrderDate:   now,
			ProcessedAt: now,
		},
	}

	for _, r := range records {
		err := store.SaveRecord(r)
		require.NoError(t, err)
	}

	t.Run("list all orders", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/orders")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)

		var result dto.OrderListResponse
		err = json.NewDecoder(resp.Body).Decode(&result)
		require.NoError(t, err)

		assert.Equal(t, 2, result.TotalCount)
		assert.Len(t, result.Orders, 2)
	})

	t.Run("filter by provider", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/orders?provider=walmart")
		require.NoError(t, err)
		defer resp.Body.Close()

		var result dto.OrderListResponse
		err = json.NewDecoder(resp.Body).Decode(&result)
		require.NoError(t, err)

		assert.Equal(t, 1, result.TotalCount)
		assert.Equal(t, "walmart", result.Orders[0].Provider)
	})

	t.Run("filter by status", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/orders?status=failed")
		require.NoError(t, err)
		defer resp.Body.Close()

		var result dto.OrderListResponse
		err = json.NewDecoder(resp.Body).Decode(&result)
		require.NoError(t, err)

		assert.Equal(t, 1, result.TotalCount)
		assert.Equal(t, "failed", result.Orders[0].Status)
	})

	t.Run("pagination", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/orders?limit=1&offset=0")
		require.NoError(t, err)
		defer resp.Body.Close()

		var result dto.OrderListResponse
		err = json.NewDecoder(resp.Body).Decode(&result)
		require.NoError(t, err)

		assert.Equal(t, 2, result.TotalCount)
		assert.Len(t, result.Orders, 1)
		assert.Equal(t, 1, result.Limit)
		assert.Equal(t, 0, result.Offset)
	})
}

func TestAPI_Integration_GetOrder(t *testing.T) {
	ts, store, cleanup := createTestServer(t)
	defer cleanup()

	// Insert test record
	now := time.Now()
	record := &storage.ProcessingRecord{
		OrderID:     "ORDER-GET-TEST",
		Provider:    "walmart",
		Status:      "success",
		OrderTotal:  99.99,
		OrderDate:   now,
		ProcessedAt: now,
		Items: []storage.OrderItem{
			{Name: "Test Item", Quantity: 2, UnitPrice: 10.00, TotalPrice: 20.00, Category: "Test"},
		},
		Splits: []storage.SplitDetail{
			{CategoryID: "cat-1", CategoryName: "Test", Amount: 20.00},
		},
	}
	err := store.SaveRecord(record)
	require.NoError(t, err)

	t.Run("get existing order", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/orders/ORDER-GET-TEST")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)

		var order dto.OrderResponse
		err = json.NewDecoder(resp.Body).Decode(&order)
		require.NoError(t, err)

		assert.Equal(t, "ORDER-GET-TEST", order.OrderID)
		assert.Equal(t, "walmart", order.Provider)
		assert.Equal(t, 99.99, order.OrderTotal)
		assert.Len(t, order.Items, 1)
		assert.Equal(t, "Test Item", order.Items[0].Name)
		assert.Len(t, order.Splits, 1)
	})

	t.Run("get non-existent order returns 404", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/orders/DOES-NOT-EXIST")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusNotFound, resp.StatusCode)

		var apiErr dto.APIError
		err = json.NewDecoder(resp.Body).Decode(&apiErr)
		require.NoError(t, err)

		assert.Equal(t, dto.ErrCodeNotFound, apiErr.Code)
	})
}

// TestAPI_Integration_NullHandling verifies that records with NULL database values
// are handled correctly through the full API stack. This tests the exact bug we fixed.
func TestAPI_Integration_NullHandling(t *testing.T) {
	ts, store, cleanup := createTestServer(t)
	defer cleanup()

	// Insert a record with NULL values directly via SQL (simulating legacy data)
	_, err := store.DB().Exec(`
		INSERT INTO processing_records (
			order_id, provider, transaction_id, order_date, processed_at,
			order_total, order_subtotal, order_tax, order_tip, transaction_amount,
			split_count, status, error_message, item_count, match_confidence,
			dry_run, items_json, splits_json, multi_delivery_data
		) VALUES (
			'ORDER-NULL-API', 'walmart', NULL, datetime('now'), datetime('now'),
			100.00, 90.00, 10.00, 0, -100.00,
			0, 'success', NULL, 0, 0.0,
			0, NULL, NULL, NULL
		)
	`)
	require.NoError(t, err)

	t.Run("list orders with NULL values works", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/orders")
		require.NoError(t, err)
		defer resp.Body.Close()

		// This would have returned 500 before the NULL fix
		assert.Equal(t, http.StatusOK, resp.StatusCode)

		var result dto.OrderListResponse
		err = json.NewDecoder(resp.Body).Decode(&result)
		require.NoError(t, err)

		assert.Equal(t, 1, result.TotalCount)
		order := result.Orders[0]
		assert.Equal(t, "ORDER-NULL-API", order.OrderID)
		assert.Equal(t, "", order.TransactionID) // NULL → empty string
		assert.Equal(t, "", order.ErrorMessage)  // NULL → empty string
		assert.Empty(t, order.Items)             // NULL → empty slice
	})

	t.Run("get single order with NULL values works", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/orders/ORDER-NULL-API")
		require.NoError(t, err)
		defer resp.Body.Close()

		// This would have returned 500 before the NULL fix
		assert.Equal(t, http.StatusOK, resp.StatusCode)

		var order dto.OrderResponse
		err = json.NewDecoder(resp.Body).Decode(&order)
		require.NoError(t, err)

		assert.Equal(t, "ORDER-NULL-API", order.OrderID)
		assert.Equal(t, "", order.TransactionID)
		assert.Equal(t, "", order.ErrorMessage)
	})
}

func TestAPI_Integration_SearchItems(t *testing.T) {
	ts, store, cleanup := createTestServer(t)
	defer cleanup()

	// Insert test records with items
	now := time.Now()
	record := &storage.ProcessingRecord{
		OrderID:     "ORDER-SEARCH",
		Provider:    "walmart",
		Status:      "success",
		OrderDate:   now,
		ProcessedAt: now,
		Items: []storage.OrderItem{
			{Name: "Organic Milk", TotalPrice: 5.99, Category: "Groceries"},
			{Name: "Whole Wheat Bread", TotalPrice: 3.49, Category: "Groceries"},
		},
	}
	err := store.SaveRecord(record)
	require.NoError(t, err)

	t.Run("search finds items", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/items/search?q=milk")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)

		var result dto.ItemSearchResponse
		err = json.NewDecoder(resp.Body).Decode(&result)
		require.NoError(t, err)

		assert.Equal(t, "milk", result.Query)
		assert.Equal(t, 1, result.Count)
		assert.Equal(t, "Organic Milk", result.Items[0].ItemName)
	})

	t.Run("search without query returns 400", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/items/search")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("search with no matches returns empty", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/items/search?q=nonexistent")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)

		var result dto.ItemSearchResponse
		err = json.NewDecoder(resp.Body).Decode(&result)
		require.NoError(t, err)

		assert.Equal(t, 0, result.Count)
		assert.Empty(t, result.Items)
	})
}

func TestAPI_Integration_SearchItems_AdversarialAndWildcards(t *testing.T) {
	ts, store, cleanup := createTestServer(t)
	defer cleanup()

	adversarialRows := []struct {
		orderID   string
		itemsJSON any
	}{
		{"ADV-NULL", nil},
		{"ADV-EMPTY", ""},
		{"ADV-SPACES", "   "},
		{"ADV-JSON-NULL", "null"},
		{"ADV-CORRUPT", "{corrupt"},
		{"ADV-OBJECT", `{"name":"NotAnArray"}`},
		{"ADV-SCALAR", `"scalar"`},
		{"ADV-EMPTY-ARRAY", `[]`},
		{"ADV-MIXED-ARRAY", `[null, 123, "str", {"name":"No Price Milk"}]`},
		{"ADV-WILDCARDS", `[{"name":"2% Milk","total_price":4.50},{"name":"Juice_Box\\Pack","total_price":6.00},{"name":"Plain Bread","total_price":2.50}]`},
	}

	for _, row := range adversarialRows {
		_, err := store.DB().Exec(`
			INSERT INTO processing_records (order_id, provider, order_date, status, items_json)
			VALUES (?, 'walmart', '2026-12-13', 'success', ?)
		`, row.orderID, row.itemsJSON)
		require.NoError(t, err)
	}

	t.Run("GET /api/items/search?q=milk survives adversarial rows", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/items/search?q=milk")
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		var result dto.ItemSearchResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
		assert.Equal(t, 2, result.Count)

		byName := make(map[string]dto.ItemSearchResultResponse, len(result.Items))
		for _, item := range result.Items {
			byName[item.ItemName] = item
		}
		assert.Contains(t, byName, "2% Milk")
		assert.Contains(t, byName, "No Price Milk")
		assert.Equal(t, 0.0, byName["No Price Milk"].ItemPrice)
	})

	t.Run("LIKE metacharacters match literally", func(t *testing.T) {
		cases := []struct {
			rawQuery string
			wantName string
		}{
			{"%25", "2% Milk"},
			{"_", `Juice_Box\Pack`},
			{"%5C", `Juice_Box\Pack`},
		}
		for _, tc := range cases {
			resp, err := http.Get(ts.URL + "/api/items/search?q=" + tc.rawQuery)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var result dto.ItemSearchResponse
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
			resp.Body.Close()
			require.Len(t, result.Items, 1, "query %s", tc.rawQuery)
			assert.Equal(t, tc.wantName, result.Items[0].ItemName)
		}
	})

	t.Run("whitespace-only queries return 400 and padded query trims", func(t *testing.T) {
		for _, rawQ := range []string{"%20%20%20", "%09%0A"} {
			resp, err := http.Get(ts.URL + "/api/items/search?q=" + rawQ)
			require.NoError(t, err)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&apiErr))
			resp.Body.Close()
			assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code)
		}

		resp, err := http.Get(ts.URL + "/api/items/search?q=%20milk%20")
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var result dto.ItemSearchResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
		assert.Equal(t, "milk", result.Query)
		assert.Equal(t, 2, result.Count)
	})
}

func TestAPI_Integration_SyncRuns(t *testing.T) {
	ts, store, cleanup := createTestServer(t)
	defer cleanup()

	// Create some sync runs
	runID1, err := store.StartSyncRun("walmart", 14, false)
	require.NoError(t, err)
	err = store.CompleteSyncRun(runID1, 10, 8, 1, 1)
	require.NoError(t, err)

	_, err = store.StartSyncRun("costco", 7, true)
	require.NoError(t, err)
	// Leave second run as "running" (not completed)

	t.Run("list sync runs", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/runs")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)

		var result dto.SyncRunListResponse
		err = json.NewDecoder(resp.Body).Decode(&result)
		require.NoError(t, err)

		assert.Equal(t, 2, result.Count)
	})

	t.Run("get single run", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/runs/1")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)

		var run dto.SyncRunResponse
		err = json.NewDecoder(resp.Body).Decode(&run)
		require.NoError(t, err)

		assert.Equal(t, int64(1), run.ID)
		assert.Equal(t, "walmart", run.Provider)
		assert.Equal(t, 14, run.LookbackDays)
		// Status is "completed_with_errors" because we have 1 error (ordersErrored=1)
		assert.Equal(t, "completed_with_errors", run.Status)
	})

	t.Run("get non-existent run returns 404", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/runs/9999")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	})

	t.Run("invalid run ID returns 400", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/runs/not-a-number")
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})
}

func TestAPI_Integration_CORS(t *testing.T) {
	ts, _, cleanup := createTestServer(t)
	defer cleanup()

	// Test preflight request
	req, err := http.NewRequest(http.MethodOptions, ts.URL+"/api/orders", nil)
	require.NoError(t, err)
	req.Header.Set("Origin", "http://localhost:3000")
	req.Header.Set("Access-Control-Request-Method", "GET")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	assert.Equal(t, "http://localhost:3000", resp.Header.Get("Access-Control-Allow-Origin"))
}

func TestAPI_Integration_UTCTimestamps(t *testing.T) {
	ts, store, cleanup := createTestServer(t)
	defer cleanup()

	mst := time.FixedZone("MST", -7*3600)
	processedAt := time.Date(2026, 12, 13, 21, 16, 19, 0, mst)
	fetchedAt := time.Date(2026, 12, 13, 13, 16, 19, 0, mst)

	err := store.SaveRecord(&storage.ProcessingRecord{
		OrderID:     "ORDER-TZ-1",
		Provider:    "walmart",
		OrderDate:   time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC),
		ProcessedAt: processedAt,
		OrderTotal:  42.50,
		Status:      "success",
	})
	require.NoError(t, err)

	err = store.SaveLedger(&storage.OrderLedger{
		OrderID:       "ORDER-TZ-1",
		Provider:      "walmart",
		FetchedAt:     fetchedAt,
		LedgerState:   storage.LedgerStateCharged,
		LedgerVersion: 1,
		TotalCharged:  42.50,
		ChargeCount:   1,
		IsValid:       true,
		Charges: []storage.LedgerCharge{
			{
				ChargeSequence: 1,
				ChargeAmount:   42.50,
				ChargeType:     "CHARGE",
				ChargedAt:      fetchedAt,
			},
		},
	})
	require.NoError(t, err)

	_, err = store.DB().Exec(`UPDATE order_ledgers SET fetched_at = ? WHERE order_id = ?`, "2026-12-13 13:16:19-07:00", "ORDER-TZ-1")
	require.NoError(t, err)

	t.Run("GET /api/orders/{id} and GET /api/orders return UTC processed_at", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/orders/ORDER-TZ-1")
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		var order dto.OrderResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&order))
		assert.Equal(t, "2026-12-13", order.OrderDate)
		assert.Equal(t, "2026-12-14T04:16:19Z", order.ProcessedAt)

		listResp, err := http.Get(ts.URL + "/api/orders")
		require.NoError(t, err)
		defer listResp.Body.Close()
		require.Equal(t, http.StatusOK, listResp.StatusCode)

		var list dto.OrderListResponse
		require.NoError(t, json.NewDecoder(listResp.Body).Decode(&list))
		require.Len(t, list.Orders, 1)
		assert.Equal(t, "2026-12-14T04:16:19Z", list.Orders[0].ProcessedAt)
	})

	t.Run("ledger endpoints return UTC fetched_at", func(t *testing.T) {
		endpoints := []string{
			"/api/orders/ORDER-TZ-1/ledger",
			"/api/ledgers/1",
		}
		for _, ep := range endpoints {
			resp, err := http.Get(ts.URL + ep)
			require.NoError(t, err)
			var ledger dto.LedgerResponse
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&ledger))
			resp.Body.Close()
			assert.Equal(t, "2026-12-13T20:16:19Z", ledger.FetchedAt, "endpoint %s", ep)
		}

		listEndpoints := []string{
			"/api/orders/ORDER-TZ-1/ledgers",
			"/api/ledgers",
		}
		for _, ep := range listEndpoints {
			resp, err := http.Get(ts.URL + ep)
			require.NoError(t, err)
			var list dto.LedgerListResponse
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&list))
			resp.Body.Close()
			require.Len(t, list.Ledgers, 1, "endpoint %s", ep)
			assert.Equal(t, "2026-12-13T20:16:19Z", list.Ledgers[0].FetchedAt, "endpoint %s", ep)
		}
	})
}

func TestAPI_Integration_ListLedgers_CaseInsensitiveProvider(t *testing.T) {
	ts, store, cleanup := createTestServer(t)
	defer cleanup()

	for _, data := range []struct {
		orderID  string
		provider string
	}{
		{"ORDER-CASE-1", "walmart"},
		{"ORDER-CASE-2", "Walmart"},
		{"ORDER-CASE-3", "costco"},
	} {
		err := store.SaveLedger(&storage.OrderLedger{
			OrderID:     data.orderID,
			Provider:    data.provider,
			FetchedAt:   time.Now(),
			LedgerState: storage.LedgerStateCharged,
		})
		require.NoError(t, err)
	}

	for _, provider := range []string{"walmart", "Walmart", "WALMART"} {
		resp, err := http.Get(ts.URL + "/api/ledgers?provider=" + provider)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)

		var list dto.LedgerListResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&list))
		resp.Body.Close()

		assert.Equal(t, 2, list.TotalCount, "provider=%s", provider)
		assert.Len(t, list.Ledgers, 2, "provider=%s", provider)
	}
}

func TestAPI_Integration_ValidationAndJSONErrors(t *testing.T) {
	ts, store, cleanup := createTestServer(t)
	defer cleanup()

	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:    "SQLITE-LOW",
		Provider:   "walmart",
		OrderDate:  time.Now().UTC(),
		OrderTotal: 12.34,
		Status:     "success",
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:    "SQLITE-HIGH",
		Provider:   "walmart",
		OrderDate:  time.Now().UTC(),
		OrderTotal: 99.99,
		Status:     "success",
	}))
	require.NoError(t, store.SaveLedger(&storage.OrderLedger{
		OrderID:     "SQLITE-HIGH",
		Provider:    "walmart",
		FetchedAt:   time.Now().UTC(),
		LedgerState: storage.LedgerStateCharged,
	}))

	t.Run("real SQLite clamps negative offset/limit and preserves DESC on invalid order_desc", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/orders?limit=-5&offset=-5")
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var ordersResp dto.OrderListResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&ordersResp))
		assert.Equal(t, 0, ordersResp.Offset)
		assert.Equal(t, 50, ordersResp.Limit)
		assert.Len(t, ordersResp.Orders, 2)

		respSort, err := http.Get(ts.URL + "/api/orders?order_by=total&order_desc=garbage")
		require.NoError(t, err)
		defer respSort.Body.Close()
		require.Equal(t, http.StatusOK, respSort.StatusCode)
		var sortedResp dto.OrderListResponse
		require.NoError(t, json.NewDecoder(respSort.Body).Decode(&sortedResp))
		require.Len(t, sortedResp.Orders, 2)
		assert.Equal(t, "SQLITE-HIGH", sortedResp.Orders[0].OrderID)
		assert.Equal(t, "SQLITE-LOW", sortedResp.Orders[1].OrderID)

		respLedgers, err := http.Get(ts.URL + "/api/ledgers?limit=-1&offset=-5")
		require.NoError(t, err)
		defer respLedgers.Body.Close()
		require.Equal(t, http.StatusOK, respLedgers.StatusCode)
		var ledgersResp dto.LedgerListResponse
		require.NoError(t, json.NewDecoder(respLedgers.Body).Decode(&ledgersResp))
		assert.Equal(t, 0, ledgersResp.Offset)
		assert.Equal(t, 50, ledgersResp.Limit)
		assert.Len(t, ledgersResp.Ledgers, 1)
	})

	t.Run("unknown routes and disallowed methods return JSON APIError", func(t *testing.T) {
		resp404, err := http.Get(ts.URL + "/api/does-not-exist")
		require.NoError(t, err)
		defer resp404.Body.Close()
		assert.Equal(t, http.StatusNotFound, resp404.StatusCode)
		assert.Equal(t, "application/json", resp404.Header.Get("Content-Type"))
		var err404 dto.APIError
		require.NoError(t, json.NewDecoder(resp404.Body).Decode(&err404))
		assert.Equal(t, dto.ErrCodeNotFound, err404.Code)

		resp405, err := http.Post(ts.URL+"/api/orders", "application/json", nil)
		require.NoError(t, err)
		defer resp405.Body.Close()
		assert.Equal(t, http.StatusMethodNotAllowed, resp405.StatusCode)
		assert.Equal(t, "application/json", resp405.Header.Get("Content-Type"))
		var err405 dto.APIError
		require.NoError(t, json.NewDecoder(resp405.Body).Decode(&err405))
		assert.Equal(t, dto.ErrCodeMethodNotAllowed, err405.Code)
	})
}

func TestAPI_Integration_Stats(t *testing.T) {
	ts, store, cleanup := createTestServer(t)
	defer cleanup()

	now := time.Now().UTC()
	records := []*storage.ProcessingRecord{
		{
			OrderID: "old-amz", Provider: "Amazon", TransactionID: "tx-1",
			Status: "success", DryRun: false, OrderTotal: 100.00, SplitCount: 2,
			OrderDate: now.AddDate(0, 0, -45), ProcessedAt: now.AddDate(0, 0, -45),
		},
		{
			OrderID: "new-amz", Provider: "amazon", TransactionID: "tx-2",
			Status: "success", DryRun: false, OrderTotal: 50.00, SplitCount: 3,
			OrderDate: now.AddDate(0, 0, -2), ProcessedAt: now.AddDate(0, 0, -2),
		},
		{
			OrderID: "new-costco", Provider: "Costco", TransactionID: "tx-3",
			Status: "provisional", DryRun: false, OrderTotal: 80.00, SplitCount: 4,
			OrderDate: now.AddDate(0, 0, -3), ProcessedAt: now.AddDate(0, 0, -3),
		},
		{
			OrderID: "new-target", Provider: "Target", TransactionID: "tx-4",
			Status: "failed", DryRun: false, OrderTotal: 99.00, SplitCount: 5,
			OrderDate: now.AddDate(0, 0, -4), ProcessedAt: now.AddDate(0, 0, -4),
		},
		{
			OrderID: "new-walmart-1", Provider: "walmart", TransactionID: "tx-5",
			Status: "pending", DryRun: false, OrderTotal: 25.00, SplitCount: 1,
			OrderDate: now.AddDate(0, 0, -5), ProcessedAt: now.AddDate(0, 0, -5),
		},
		{
			OrderID: "new-walmart-2", Provider: "Walmart", TransactionID: "tx-6",
			Status: "reverted", DryRun: false, OrderTotal: 60.00, SplitCount: 2,
			OrderDate: now.AddDate(0, 0, -6), ProcessedAt: now.AddDate(0, 0, -6),
		},
		{
			OrderID: "new-hd", Provider: "homedepot", TransactionID: "tx-7",
			Status: "skipped", DryRun: false, OrderTotal: 15.00, SplitCount: 1,
			OrderDate: now.AddDate(0, 0, -7), ProcessedAt: now.AddDate(0, 0, -7),
		},
		{
			OrderID: "dry-1", Provider: "Amazon", TransactionID: "tx-8",
			Status: "success", DryRun: true, OrderTotal: 500.00, SplitCount: 9,
			OrderDate: now.AddDate(0, 0, -1), ProcessedAt: now.AddDate(0, 0, -1),
		},
	}
	for _, r := range records {
		require.NoError(t, store.SaveRecord(r))
	}

	// Default 30-day window: 25 consecutive calls produce byte-identical JSON
	var firstBody []byte
	for i := 0; i < 25; i++ {
		resp, err := http.Get(ts.URL + "/api/stats")
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		if i == 0 {
			firstBody = body
		} else {
			assert.Equal(t, firstBody, body, "call %d differed", i)
		}
	}

	var stats30 dto.StatsResponse
	require.NoError(t, json.Unmarshal(firstBody, &stats30))
	assert.Equal(t, 30, stats30.WindowDays)
	assert.Equal(t, 6, stats30.TotalProcessed)
	assert.Equal(t, 1, stats30.SuccessCount)
	assert.Equal(t, 1, stats30.ProvisionalCount)
	assert.Equal(t, 1, stats30.FailedCount)
	assert.Equal(t, 1, stats30.PendingCount)
	assert.Equal(t, 1, stats30.RevertedCount)
	assert.Equal(t, 1, stats30.SkippedCount)
	assert.Equal(t, 1, stats30.DryRunCount)
	assert.InDelta(t, 130.0, stats30.TotalAmount, 1e-6)
	assert.InDelta(t, 65.0, stats30.AverageOrderAmount, 1e-6)
	assert.Equal(t, 7, stats30.TotalSplits)
	require.Len(t, stats30.ProviderStats, 5)
	assert.Equal(t, []string{"amazon", "costco", "homedepot", "target", "walmart"}, []string{
		stats30.ProviderStats[0].Provider,
		stats30.ProviderStats[1].Provider,
		stats30.ProviderStats[2].Provider,
		stats30.ProviderStats[3].Provider,
		stats30.ProviderStats[4].Provider,
	})

	// All-time via ?days_back=0
	respAll, err := http.Get(ts.URL + "/api/stats?days_back=0")
	require.NoError(t, err)
	defer respAll.Body.Close()
	require.Equal(t, http.StatusOK, respAll.StatusCode)
	var statsAll dto.StatsResponse
	require.NoError(t, json.NewDecoder(respAll.Body).Decode(&statsAll))
	assert.Equal(t, 0, statsAll.WindowDays)
	assert.Equal(t, 7, statsAll.TotalProcessed)
	assert.Equal(t, 2, statsAll.SuccessCount)
	assert.InDelta(t, 230.0, statsAll.TotalAmount, 1e-6)

	// Invalid days_back -> 400
	for _, q := range []string{"-1", "abc"} {
		badResp, err := http.Get(ts.URL + "/api/stats?days_back=" + q)
		require.NoError(t, err)
		_ = badResp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, badResp.StatusCode, q)
	}
}

func TestAPI_Integration_StatusDoctorProvidersCategories(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)

	dbPath := filepath.Join(fakeHome, "monarch_sync.db")
	store, err := storage.NewStorage(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	now := time.Now().UTC().Truncate(time.Second)
	runID, err := store.StartSyncRun("Home Depot", 14, false)
	require.NoError(t, err)
	require.NoError(t, store.CompleteSyncRun(runID, 2, 1, 0, 1))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:      "HD-INT-1",
		Provider:     "homedepot",
		OrderDate:    now.AddDate(0, 0, -1),
		ProcessedAt:  now,
		OrderTotal:   42.00,
		Status:       "failed",
		ErrorMessage: "no match",
	}))
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:    "HD-UNM-1",
		Provider:   "homedepot",
		OrderDate:  now.AddDate(0, 0, -8),
		OrderTotal: 42.00,
		Reason:     "no match",
	}))
	require.NoError(t, store.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey:     "nails",
		ItemName:     "Nails",
		CategoryID:   "cat-1",
		CategoryName: "Home Improvement",
		Source:       "user",
	}))

	// Mock upstream Monarch server: returns categories normally, or 401 when X-Expire header toggled.
	expireMonarch := false
	monarchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if expireMonarch {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":"Authentication credentials were not provided."}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"categories":[
			{"id":"cat-1","name":"Home Improvement","isDisabled":false,"group":{"id":"g1","name":"Home","type":"expense"}},
			{"id":"cat-2","name":"Paychecks","isDisabled":false,"group":{"id":"g2","name":"Income","type":"income"}},
			{"id":"cat-3","name":"Legacy","isDisabled":true,"group":{"id":"g1","name":"Home","type":"expense"}}
		]}}`))
	}))
	t.Cleanup(monarchSrv.Close)

	mClient, err := monarch.NewClient(&monarch.ClientOptions{
		BaseURL: monarchSrv.URL,
		Cookie:  "session_id=test",
	})
	require.NoError(t, err)

	appCfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
		Providers: config.ProvidersConfig{
			Costco: config.CostcoConfig{Owner: "Shared"},
		},
	}
	discover := func(*config.Config) (targets.Discovery, error) {
		return targets.Discovery{
			HasCostco:    true,
			CostcoDetail: filepath.Join(fakeHome, ".costco", "tokens.json"),
		}, nil
	}
	docDeps := doctor.Deps{
		CheckStorage: func(_ context.Context, c *config.Config) (doctor.StorageStatus, error) {
			return doctor.CheckStorageRepo(store, c)
		},
		CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (doctor.MonarchStatus, error) {
			return doctor.MonarchStatus{}, nil
		},
		CheckLLM: func(_ context.Context, _ *config.Config, _ bool) (doctor.LLMStatus, error) {
			return doctor.LLMStatus{Provider: "openai", Model: "gpt-6-luna"}, nil
		},
		Discover: discover,
		CheckProvider: func(_ context.Context, _ *config.Config, _ targets.Target, _ bool) doctor.ProviderOutcome {
			return doctor.ProviderOutcome{Status: doctor.StatusOK, Detail: "tokens present (offline)"}
		},
	}

	server := api.NewServer(
		api.DefaultConfig(),
		store,
		nil,
		nil,
		nil,
		api.WithAppConfig(appCfg),
		api.WithDoctorDeps(docDeps),
		api.WithTargetDiscovery(discover),
		api.WithMonarchProvider(func() (*monarch.Client, error) { return mClient, nil }),
	)
	ts := httptest.NewServer(server.Router())
	t.Cleanup(ts.Close)

	// 1. GET /api/status against real SQLite
	stResp, err := http.Get(ts.URL + "/api/status?provider=Home+Depot&days=30")
	require.NoError(t, err)
	defer stResp.Body.Close()
	require.Equal(t, http.StatusOK, stResp.StatusCode)
	var stBody dto.StatusResponse
	require.NoError(t, json.NewDecoder(stResp.Body).Decode(&stBody))
	assert.Equal(t, 1, stBody.Counts.Failed)
	assert.Equal(t, 1, stBody.Counts.UnmatchedOpen)
	assert.Equal(t, 1, stBody.Counts.UnmatchedStale)
	assert.True(t, stBody.Subsystems.StorageOK)
	assert.True(t, stBody.Subsystems.MonarchConfigured)
	assert.True(t, stBody.Subsystems.LLMConfigured)
	assert.False(t, stBody.Subsystems.SyncAvailable)

	// 2. GET /api/doctor reuses open SQLite repo via CheckStorageRepo and redacts HOME path
	docResp, err := http.Get(ts.URL + "/api/doctor")
	require.NoError(t, err)
	defer docResp.Body.Close()
	require.Equal(t, http.StatusOK, docResp.StatusCode)
	var docBody dto.DoctorResponse
	require.NoError(t, json.NewDecoder(docResp.Body).Decode(&docBody))
	assert.True(t, docBody.Offline)
	assert.True(t, docBody.Healthy)
	var storageDetail string
	for _, c := range docBody.Checks {
		assert.NotContains(t, c.Detail, fakeHome, "doctor check %q leaked HOME in detail", c.Key)
		assert.NotContains(t, c.Fix, fakeHome, "doctor check %q leaked HOME in fix", c.Key)
		if c.Key == "storage" {
			storageDetail = c.Detail
		}
	}
	assert.Contains(t, storageDetail, "1 cached item")
	assert.Contains(t, storageDetail, "1 stale unmatched order")
	assert.True(t, strings.HasPrefix(storageDetail, "~/monarch_sync.db"), "expected tilde-redacted DB path, got %q", storageDetail)

	// 3. GET /api/providers returns all 5 canonical providers with no HOME leaks
	provResp, err := http.Get(ts.URL + "/api/providers")
	require.NoError(t, err)
	defer provResp.Body.Close()
	require.Equal(t, http.StatusOK, provResp.StatusCode)
	var provBody dto.ProvidersResponse
	require.NoError(t, json.NewDecoder(provResp.Body).Decode(&provBody))
	require.Equal(t, 5, provBody.Count)
	for _, p := range provBody.Providers {
		assert.NotContains(t, p.Detail, fakeHome, "provider %q leaked HOME in detail", p.Provider)
		assert.NotContains(t, p.FixHint, fakeHome, "provider %q leaked HOME in fix_hint", p.Provider)
	}
	assert.Equal(t, "costco", provBody.Providers[0].Provider)
	assert.Equal(t, "Shared", provBody.Providers[0].Owner)
	assert.Equal(t, "configured", provBody.Providers[0].Status)

	// 4. GET /api/categories returns eligible + total counts, and maps expired cookie to 502 monarch_auth_failed
	catResp, err := http.Get(ts.URL + "/api/categories?eligible=true")
	require.NoError(t, err)
	defer catResp.Body.Close()
	require.Equal(t, http.StatusOK, catResp.StatusCode)
	var catBody dto.CategoryListResponse
	require.NoError(t, json.NewDecoder(catResp.Body).Decode(&catBody))
	assert.Equal(t, 3, catBody.TotalCount)
	assert.Equal(t, 1, catBody.EligibleCount)
	require.Len(t, catBody.Categories, 1)
	assert.Equal(t, "cat-1", catBody.Categories[0].ID)

	expireMonarch = true
	expResp, err := http.Get(ts.URL + "/api/categories")
	require.NoError(t, err)
	defer expResp.Body.Close()
	assert.Equal(t, http.StatusBadGateway, expResp.StatusCode)
	var expErr dto.APIError
	require.NoError(t, json.NewDecoder(expResp.Body).Decode(&expErr))
	assert.Equal(t, dto.ErrCodeMonarchAuthFailed, expErr.Code)
}

func TestAPI_Integration_UnmatchedQueue(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "unmatched_api.db")
	store, err := storage.NewStorage(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	now := time.Now().UTC().Truncate(time.Second)

	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:              "WMT-STALE-10",
		Provider:             "walmart",
		OrderDate:            now.AddDate(0, 0, -10),
		OrderTotal:           84.19,
		ItemsSummary:         "Milk, Bread",
		Reason:               "no matching transaction found",
		MatchDiagnosticsJSON: `{"order_id":"WMT-STALE-10","expected_amount":84.19,"candidate_count":1,"candidates":[{"id":"tx1","date":"2026-12-05","amount":-86.19,"amount_diff":2.00,"date_diff_days":1,"reason":"amount_mismatch"}]}`,
	}))
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:      "AMZ-WIFE-8",
		Provider:     "amazon",
		Account:      "wife",
		OrderDate:    now.AddDate(0, 0, -8),
		OrderTotal:   31.40,
		ItemsSummary: "Kindle Case",
		Reason:       "no matching transaction found",
	}))
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:      "AMZ-PERSONAL-9",
		Provider:     "amazon",
		Account:      "personal",
		OrderDate:    now.AddDate(0, 0, -9),
		OrderTotal:   44.00,
		ItemsSummary: "USB Cable",
		Reason:       "no matching transaction found",
	}))
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:      "TGT-PENDING-2",
		Provider:     "target",
		Account:      "default",
		OrderDate:    now.AddDate(0, 0, -2),
		OrderTotal:   19.99,
		ItemsSummary: "Dish Soap",
		Reason:       "payment pending",
	}))
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:      "WMT-TODAY-0",
		Provider:     "walmart",
		OrderDate:    now,
		OrderTotal:   12.00,
		ItemsSummary: "Apples",
		Reason:       "payment pending",
	}))
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:    "CST-RESOLVED",
		Provider:   "costco",
		OrderDate:  now.AddDate(0, 0, -12),
		OrderTotal: 110.00,
		Reason:     "no match",
	}))
	require.NoError(t, store.ResolveUnmatchedOrder("CST-RESOLVED", "txn-costco-1", now))
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:    "homedepot-refund:WN123456",
		Provider:   "homedepot",
		OrderDate:  now.AddDate(0, 0, -7),
		OrderTotal: 38.50,
		Reason:     "no matching transaction found",
	}))
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:    "ORD%201",
		Provider:   "walmart",
		OrderDate:  now.AddDate(0, 0, -7),
		OrderTotal: 9.99,
		Reason:     "no matching transaction found",
	}))
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:    "HD-UNKNOWN-DATE",
		Provider:   "homedepot",
		OrderTotal: 27.50,
		Reason:     "no matching transaction found",
	}))

	server := api.NewServer(api.DefaultConfig(), store, nil, nil, nil)
	ts := httptest.NewServer(server.Router())
	t.Cleanup(ts.Close)

	postJSON := func(path, contentType, body string) *http.Response {
		t.Helper()
		req, reqErr := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(body))
		require.NoError(t, reqErr)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, doErr := http.DefaultClient.Do(req)
		require.NoError(t, doErr)
		return resp
	}

	// 1. GET /api/unmatched?provider=amazon:wife scopes to exact account and returns structured suggested_retries.
	wifeResp, err := http.Get(ts.URL + "/api/unmatched?provider=amazon:wife")
	require.NoError(t, err)
	defer wifeResp.Body.Close()
	require.Equal(t, http.StatusOK, wifeResp.StatusCode)
	var wifeBody dto.UnmatchedListResponse
	require.NoError(t, json.NewDecoder(wifeResp.Body).Decode(&wifeBody))
	assert.Equal(t, "amazon:wife", wifeBody.Provider)
	assert.Equal(t, dto.UnmatchedSummaryResponse{Total: 1, Open: 1, Stale: 1}, wifeBody.Summary)
	require.Len(t, wifeBody.Orders, 1)
	assert.Equal(t, "AMZ-WIFE-8", wifeBody.Orders[0].OrderID)
	require.Len(t, wifeBody.SuggestedRetries, 1)
	assert.Equal(t, "amazon", wifeBody.SuggestedRetries[0].Provider)
	assert.Equal(t, "wife", wifeBody.SuggestedRetries[0].Account)
	assert.Equal(t, 10, wifeBody.SuggestedRetries[0].LookbackDays)
	assert.Equal(t, "itemize amazon -account wife -days 10", wifeBody.SuggestedRetries[0].Command)

	// Stale listing excludes zero-date orders (HD-UNKNOWN-DATE) and pending orders.
	staleResp, err := http.Get(ts.URL + "/api/unmatched?stale=true")
	require.NoError(t, err)
	defer staleResp.Body.Close()
	require.Equal(t, http.StatusOK, staleResp.StatusCode)
	var staleBody dto.UnmatchedListResponse
	require.NoError(t, json.NewDecoder(staleResp.Body).Decode(&staleBody))
	for _, o := range staleBody.Orders {
		assert.NotEqual(t, "HD-UNKNOWN-DATE", o.OrderID)
		assert.True(t, o.Stale)
	}

	// Invalid provider, multi-target provider, state, stale+non-open state, or limit -> 400.
	for _, query := range []string{
		"provider=invalid",
		"provider=walmart,costco",
		"state=bogus",
		"stale=true&all=true",
		"stale=true&all=true&state=open",
		"stale=true&state=dismissed",
		"limit=0",
		"limit=abc",
	} {
		badResp, getErr := http.Get(ts.URL + "/api/unmatched?" + query)
		require.NoError(t, getErr)
		_ = badResp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, badResp.StatusCode, "query=%s", query)
	}

	// 2. POST /api/unmatched/{orderId}/dismiss: non-JSON -> 415, open -> 200, already dismissed/resolved -> 409, missing -> 404.
	nonJSONResp := postJSON("/api/unmatched/AMZ-WIFE-8/dismiss", "text/plain", `{"reason":"x"}`)
	_ = nonJSONResp.Body.Close()
	assert.Equal(t, http.StatusUnsupportedMediaType, nonJSONResp.StatusCode)

	dismResp := postJSON("/api/unmatched/AMZ-WIFE-8/dismiss", "application/json", `{"reason":"Apple Card"}`)
	defer dismResp.Body.Close()
	require.Equal(t, http.StatusOK, dismResp.StatusCode)
	var dismBody dto.DismissUnmatchedResponse
	require.NoError(t, json.NewDecoder(dismResp.Body).Decode(&dismBody))
	assert.Equal(t, dto.DismissUnmatchedResponse{
		OrderID:   "AMZ-WIFE-8",
		Reason:    "Apple Card",
		Dismissed: true,
	}, dismBody)

	// Verify persisted in SQLite.
	storedDism, err := store.GetUnmatchedOrder("AMZ-WIFE-8")
	require.NoError(t, err)
	require.NotNil(t, storedDism)
	assert.Equal(t, storage.UnmatchedStateDismissed, storedDism.State)
	assert.Equal(t, "Apple Card", storedDism.DismissedReason)

	// Re-dismiss already-dismissed -> 409 unmatched_not_open.
	dismAgainResp := postJSON("/api/unmatched/AMZ-WIFE-8/dismiss", "application/json", `{}`)
	defer dismAgainResp.Body.Close()
	assert.Equal(t, http.StatusConflict, dismAgainResp.StatusCode)
	var dismAgainErr dto.APIError
	require.NoError(t, json.NewDecoder(dismAgainResp.Body).Decode(&dismAgainErr))
	assert.Equal(t, dto.ErrCodeUnmatchedNotOpen, dismAgainErr.Code)

	// Dismiss already-resolved -> 409 unmatched_not_open.
	dismResResp := postJSON("/api/unmatched/CST-RESOLVED/dismiss", "application/json", `{}`)
	defer dismResResp.Body.Close()
	assert.Equal(t, http.StatusConflict, dismResResp.StatusCode)
	var dismResErr dto.APIError
	require.NoError(t, json.NewDecoder(dismResResp.Body).Decode(&dismResErr))
	assert.Equal(t, dto.ErrCodeUnmatchedNotOpen, dismResErr.Code)

	// Dismiss nonexistent -> 404.
	dismMissResp := postJSON("/api/unmatched/NO-SUCH-ORDER/dismiss", "application/json", `{}`)
	defer dismMissResp.Body.Close()
	assert.Equal(t, http.StatusNotFound, dismMissResp.StatusCode)
	var dismMissErr dto.APIError
	require.NoError(t, json.NewDecoder(dismMissResp.Body).Decode(&dismMissErr))
	assert.Equal(t, dto.ErrCodeNotFound, dismMissErr.Code)

	// Dismiss percent-encoded Home Depot refund ID (encodeURIComponent -> RawPath != "") -> 200.
	hdResp := postJSON("/api/unmatched/homedepot-refund%3AWN123456/dismiss", "application/json", `{"reason":"store credit"}`)
	defer hdResp.Body.Close()
	require.Equal(t, http.StatusOK, hdResp.StatusCode)
	var hdBody dto.DismissUnmatchedResponse
	require.NoError(t, json.NewDecoder(hdResp.Body).Decode(&hdBody))
	assert.Equal(t, "homedepot-refund:WN123456", hdBody.OrderID)
	storedHD, err := store.GetUnmatchedOrder("homedepot-refund:WN123456")
	require.NoError(t, err)
	require.NotNil(t, storedHD)
	assert.Equal(t, storage.UnmatchedStateDismissed, storedHD.State)

	// Dismiss ID containing literal "%20" sent as "%2520" -> 200 without double-unescaping.
	pctResp := postJSON("/api/unmatched/ORD%25201/dismiss", "application/json", `{}`)
	defer pctResp.Body.Close()
	require.Equal(t, http.StatusOK, pctResp.StatusCode)
	var pctBody dto.DismissUnmatchedResponse
	require.NoError(t, json.NewDecoder(pctResp.Body).Decode(&pctBody))
	assert.Equal(t, "ORD%201", pctBody.OrderID)
	storedPct, err := store.GetUnmatchedOrder("ORD%201")
	require.NoError(t, err)
	require.NotNil(t, storedPct)
	assert.Equal(t, storage.UnmatchedStateDismissed, storedPct.State)

	// Lowercase whitespace escape -> 400 (not 404).
	wsResp := postJSON("/api/unmatched/%09%0a/dismiss", "application/json", `{}`)
	_ = wsResp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, wsResp.StatusCode)

	// 3. POST /api/unmatched/clear:
	//    - older_than_days: -1 -> 400
	negResp := postJSON("/api/unmatched/clear", "application/json", `{"older_than_days":-1}`)
	_ = negResp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, negResp.StatusCode)

	//    - omitted older_than_days -> defaults to 5d, dismisses WMT-STALE-10 + AMZ-PERSONAL-9, preserves TGT-PENDING-2 + WMT-TODAY-0 + HD-UNKNOWN-DATE.
	clearDefaultResp := postJSON("/api/unmatched/clear", "application/json", `{}`)
	defer clearDefaultResp.Body.Close()
	require.Equal(t, http.StatusOK, clearDefaultResp.StatusCode)
	var clearDefaultBody dto.ClearUnmatchedResponse
	require.NoError(t, json.NewDecoder(clearDefaultResp.Body).Decode(&clearDefaultBody))
	assert.Equal(t, dto.ClearUnmatchedResponse{
		OlderThanDays:  5,
		Reason:         "cleared via API",
		DismissedCount: 2,
	}, clearDefaultBody)

	openMid, err := store.ListUnmatchedOrders(storage.UnmatchedFilter{State: storage.UnmatchedStateOpen})
	require.NoError(t, err)
	require.Len(t, openMid, 3)

	//    - explicit older_than_days: 0 -> dismisses all remaining open orders (TGT-PENDING-2 + WMT-TODAY-0 + HD-UNKNOWN-DATE).
	clearAllResp := postJSON("/api/unmatched/clear", "application/json", `{"older_than_days":0,"reason":"clear everything"}`)
	defer clearAllResp.Body.Close()
	require.Equal(t, http.StatusOK, clearAllResp.StatusCode)
	var clearAllBody dto.ClearUnmatchedResponse
	require.NoError(t, json.NewDecoder(clearAllResp.Body).Decode(&clearAllBody))
	assert.Equal(t, dto.ClearUnmatchedResponse{
		OlderThanDays:  0,
		Reason:         "clear everything",
		DismissedCount: 3,
	}, clearAllBody)

	openEnd, err := store.ListUnmatchedOrders(storage.UnmatchedFilter{State: storage.UnmatchedStateOpen})
	require.NoError(t, err)
	assert.Empty(t, openEnd)
}

type integMonarchCatSvc struct {
	monarch.TransactionCategoryService
	cats []*monarch.TransactionCategory
}

func (s *integMonarchCatSvc) List(context.Context) ([]*monarch.TransactionCategory, error) {
	return s.cats, nil
}

type integMonarchQueryBuilder struct {
	monarch.TransactionQueryBuilder
	txns []*monarch.Transaction
}

func (b *integMonarchQueryBuilder) Between(time.Time, time.Time) monarch.TransactionQueryBuilder {
	return b
}
func (b *integMonarchQueryBuilder) Limit(int) monarch.TransactionQueryBuilder  { return b }
func (b *integMonarchQueryBuilder) Offset(int) monarch.TransactionQueryBuilder { return b }
func (b *integMonarchQueryBuilder) Execute(context.Context) (*monarch.TransactionList, error) {
	return &monarch.TransactionList{Transactions: b.txns, TotalCount: len(b.txns)}, nil
}

type integMonarchTxSvc struct {
	monarch.TransactionService
	cats   []*monarch.TransactionCategory
	txns   map[string]*monarch.Transaction
	splits map[string][]*monarch.TransactionSplit
}

func (s *integMonarchTxSvc) Categories() monarch.TransactionCategoryService {
	return &integMonarchCatSvc{cats: s.cats}
}

func (s *integMonarchTxSvc) Query() monarch.TransactionQueryBuilder {
	out := make([]*monarch.Transaction, 0, len(s.txns))
	for _, tx := range s.txns {
		out = append(out, tx)
	}
	return &integMonarchQueryBuilder{txns: out}
}

func (s *integMonarchTxSvc) Get(_ context.Context, id string) (*monarch.TransactionDetails, error) {
	tx, ok := s.txns[id]
	if !ok {
		return nil, monarch.ErrNotFound
	}
	cp := *tx
	return &monarch.TransactionDetails{Transaction: &cp}, nil
}

func (s *integMonarchTxSvc) GetSplits(_ context.Context, id string) ([]*monarch.TransactionSplit, error) {
	return append([]*monarch.TransactionSplit(nil), s.splits[id]...), nil
}

func (s *integMonarchTxSvc) Update(_ context.Context, id string, params *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
	tx, ok := s.txns[id]
	if !ok {
		return nil, monarch.ErrNotFound
	}
	if params.CategoryID != nil {
		tx.Category = &monarch.TransactionCategory{ID: *params.CategoryID}
	}
	if params.Notes != nil {
		tx.Notes = *params.Notes
	}
	if params.NeedsReview != nil {
		tx.NeedsReview = *params.NeedsReview
	}
	return tx, nil
}

func (s *integMonarchTxSvc) UpdateSplits(_ context.Context, id string, splits []*monarch.TransactionSplit) error {
	s.splits[id] = splits
	return nil
}

type integMonarchTagSvc struct {
	monarch.TagService
	txns map[string]*monarch.Transaction
}

func (s *integMonarchTagSvc) SetTransactionTags(_ context.Context, id string, tagIDs ...string) error {
	tx, ok := s.txns[id]
	if !ok {
		return monarch.ErrNotFound
	}
	tx.Tags = nil
	for _, tid := range tagIDs {
		tx.Tags = append(tx.Tags, &monarch.Tag{ID: tid, Name: tid})
	}
	return nil
}

func TestIntegration_UndoAndLearnEndpoints(t *testing.T) {
	testenv.Isolate(t)
	dbPath := filepath.Join(t.TempDir(), "undo_learn.db")
	store, err := storage.NewStorage(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	now := time.Now().UTC().Truncate(time.Second)

	// 1. Seed a normal Costco split order with a pre-mutation snapshot.
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:       "ORD-COSTCO-1",
		Provider:      "costco",
		TransactionID: "TXN-C1",
		OrderDate:     now.AddDate(0, 0, -2),
		ProcessedAt:   now.Add(-2 * time.Hour),
		OrderTotal:    72.50,
		Status:        "success",
		CategoryID:    "cat-groc",
		CategoryName:  "Groceries",
		Items:         []storage.OrderItem{{Name: "Organic Milk"}},
	}))
	require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
		OrderID:              "ORD-COSTCO-1",
		TransactionID:        "TXN-C1",
		Role:                 storage.SnapshotRoleMatched,
		WasSplit:             true,
		OriginalAmount:       -72.50,
		OriginalDate:         now.AddDate(0, 0, -2).Format("2006-01-02"),
		OriginalMerchantName: "COSTCO",
		OriginalCategoryID:   "cat-uncat",
		OriginalCategoryName: "Uncategorized",
		OriginalNotes:        "orig note",
		OriginalNeedsReview:  true,
		OriginalTagIDs:       []string{"tag-orig"},
		CapturedAt:           now.Add(-2 * time.Hour),
	}))

	// 2. Seed an Amazon refund-group member order whose snapshot lives under refund_group_id.
	const groupID = "amazon-refund-group:114-A+114-B"
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:              "114-A",
		Provider:             "amazon",
		TransactionID:        "TXN-REF-1",
		OrderDate:            now.AddDate(0, 0, -3),
		ProcessedAt:          now.Add(-3 * time.Hour),
		OrderTotal:           19.99,
		Status:               "success",
		MatchDiagnosticsJSON: `{"refund_group_id":"amazon-refund-group:114-A+114-B","member_order_ids":["114-A","114-B"]}`,
	}))
	require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
		OrderID:              groupID,
		TransactionID:        "TXN-REF-1",
		Role:                 storage.SnapshotRoleRefund,
		OriginalAmount:       19.99,
		OriginalDate:         now.AddDate(0, 0, -3).Format("2006-01-02"),
		OriginalMerchantName: "Amazon",
		OriginalCategoryID:   "cat-shop",
		OriginalCategoryName: "Shopping",
		OriginalTagIDs:       []string{},
		CapturedAt:           now.Add(-3 * time.Hour),
	}))

	// 3. Seed Walmart orders for POST /api/learn (one learnable, one protected by user override).
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:       "ORD-WMT-LEARN",
		Provider:      "walmart",
		TransactionID: "TXN-W1",
		OrderDate:     now.AddDate(0, 0, -1),
		ProcessedAt:   now.Add(-time.Hour),
		OrderTotal:    18.00,
		Status:        "success",
		CategoryID:    "cat-groc",
		CategoryName:  "Groceries",
		Items:         []storage.OrderItem{{Name: "Dog Treats"}},
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:       "ORD-WMT-USER",
		Provider:      "walmart",
		TransactionID: "TXN-W2",
		OrderDate:     now.AddDate(0, 0, -1),
		ProcessedAt:   now.Add(-90 * time.Minute),
		OrderTotal:    12.00,
		Status:        "success",
		CategoryID:    "cat-groc",
		CategoryName:  "Groceries",
		Items:         []storage.OrderItem{{Name: "Dish Soap"}},
	}))
	require.NoError(t, store.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey:     domainlearn.NormalizeKey("Dish Soap"),
		ItemName:     "Dish Soap",
		CategoryID:   "cat-home",
		CategoryName: "Household",
		Source:       storage.CacheSourceUser,
	}))

	txns := map[string]*monarch.Transaction{
		"TXN-C1": {
			ID:          "TXN-C1",
			Amount:      -72.50,
			Date:        monarch.Date{Time: now.AddDate(0, 0, -2)},
			Merchant:    &monarch.Merchant{Name: "COSTCO"},
			Category:    &monarch.TransactionCategory{ID: "cat-groc", Name: "Groceries"},
			Notes:       "split by itemize",
			NeedsReview: false,
			Tags:        []*monarch.Tag{{ID: "tag-orig", Name: "Orig"}, {ID: "sync-tag", Name: "itemize"}},
		},
		"TXN-W1": {
			ID:       "TXN-W1",
			Amount:   -18.00,
			Date:     monarch.Date{Time: now.AddDate(0, 0, -1)},
			Category: &monarch.TransactionCategory{ID: "cat-pets", Name: "Pets"},
		},
		"TXN-W2": {
			ID:       "TXN-W2",
			Amount:   -12.00,
			Date:     monarch.Date{Time: now.AddDate(0, 0, -1)},
			Category: &monarch.TransactionCategory{ID: "cat-pets", Name: "Pets"},
		},
	}
	txSvc := &integMonarchTxSvc{
		cats: []*monarch.TransactionCategory{
			{ID: "cat-uncat", Name: "Uncategorized", Group: &monarch.CategoryGroup{Type: "expense"}},
			{ID: "cat-groc", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense"}},
			{ID: "cat-pets", Name: "Pets", Group: &monarch.CategoryGroup{Type: "expense"}},
			{ID: "cat-home", Name: "Household", Group: &monarch.CategoryGroup{Type: "expense"}},
		},
		txns: txns,
		splits: map[string][]*monarch.TransactionSplit{
			"TXN-C1": {{ID: "sp-1", Amount: -50.00}, {ID: "sp-2", Amount: -22.50}},
		},
	}
	mClient := &monarch.Client{
		Transactions: txSvc,
		Tags:         &integMonarchTagSvc{txns: txns},
	}

	appCfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
	}
	server := api.NewServer(
		api.DefaultConfig(),
		store,
		nil,
		nil,
		nil,
		api.WithAppConfig(appCfg),
		api.WithMonarchProvider(func() (*monarch.Client, error) { return mClient, nil }),
	)
	ts := httptest.NewServer(server.Router())
	t.Cleanup(ts.Close)

	postJSON := func(path, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		return resp
	}

	// A. Amazon refund-group snapshot inspection resolves group snapshots from real SQLite.
	snapResp, err := http.Get(ts.URL + "/api/undo/snapshots/114-A")
	require.NoError(t, err)
	defer snapResp.Body.Close()
	require.Equal(t, http.StatusOK, snapResp.StatusCode)
	var snapBody dto.UndoSnapshotsResponse
	require.NoError(t, json.NewDecoder(snapResp.Body).Decode(&snapBody))
	assert.Equal(t, "114-A", snapBody.OrderID)
	assert.Equal(t, groupID, snapBody.SnapshotOrderID)
	assert.Equal(t, []string{"114-A", "114-B"}, snapBody.RelatedOrderIDs)
	assert.True(t, snapBody.HasSnapshots)
	require.Len(t, snapBody.Snapshots, 1)
	assert.Equal(t, "TXN-REF-1", snapBody.Snapshots[0].TransactionID)

	// B. Cross-process procguard lock contention: hold "walmart" lock and test plan, dry_run, and live apply.
	extLock, err := procguard.TryAcquire(dbPath, "walmart")
	require.NoError(t, err)
	defer extLock.Release()

	// Live POST /api/undo -> 409 undo_conflict naming "walmart".
	lockResp := postJSON("/api/undo", `{"order_id":"ORD-COSTCO-1"}`)
	defer lockResp.Body.Close()
	require.Equal(t, http.StatusConflict, lockResp.StatusCode)
	var lockErr dto.APIError
	require.NoError(t, json.NewDecoder(lockResp.Body).Decode(&lockErr))
	assert.Equal(t, dto.ErrCodeUndoConflict, lockErr.Code)
	assert.Contains(t, lockErr.Message, "walmart")

	// GET /api/undo/plan succeeds 200 while locked and leaks no UpdateParams or cookies.
	planResp, err := http.Get(ts.URL + "/api/undo/plan?order_id=ORD-COSTCO-1")
	require.NoError(t, err)
	defer planResp.Body.Close()
	require.Equal(t, http.StatusOK, planResp.StatusCode)
	planRaw, err := io.ReadAll(planResp.Body)
	require.NoError(t, err)
	assert.NotContains(t, string(planRaw), "UpdateParams")
	assert.NotContains(t, string(planRaw), "session_id=")
	var planBody dto.UndoPlanResponse
	require.NoError(t, json.Unmarshal(planRaw, &planBody))
	assert.Equal(t, "ORD-COSTCO-1", planBody.OrderID)
	require.Len(t, planBody.Actions, 1)
	assert.True(t, planBody.Actions[0].NeedUnsplit)

	// POST /api/undo with dry_run: true succeeds 200 while locked.
	dryUndoResp := postJSON("/api/undo", `{"order_id":"ORD-COSTCO-1","dry_run":true}`)
	defer dryUndoResp.Body.Close()
	require.Equal(t, http.StatusOK, dryUndoResp.StatusCode)
	var dryUndoBody dto.UndoResponse
	require.NoError(t, json.NewDecoder(dryUndoResp.Body).Decode(&dryUndoBody))
	assert.True(t, dryUndoBody.DryRun)
	assert.Equal(t, "ORD-COSTCO-1", dryUndoBody.OrderID)
	assert.False(t, dryUndoBody.LocalStateReset)

	// Release lock -> live POST /api/undo succeeds 200 and updates real SQLite to reverted.
	extLock.Release()
	applyUndoResp := postJSON("/api/undo", `{"order_id":"ORD-COSTCO-1"}`)
	defer applyUndoResp.Body.Close()
	require.Equal(t, http.StatusOK, applyUndoResp.StatusCode)
	var applyUndoBody dto.UndoResponse
	require.NoError(t, json.NewDecoder(applyUndoResp.Body).Decode(&applyUndoBody))
	assert.False(t, applyUndoBody.DryRun)
	assert.Equal(t, 1, applyUndoBody.TransactionsRestored)
	assert.Equal(t, 1, applyUndoBody.TransactionsUnsplit)
	assert.True(t, applyUndoBody.LocalStateReset)
	assert.Empty(t, txSvc.splits["TXN-C1"])
	assert.Equal(t, "cat-uncat", txns["TXN-C1"].Category.ID)

	recAfter, err := store.GetRecord("ORD-COSTCO-1")
	require.NoError(t, err)
	require.NotNil(t, recAfter)
	assert.Equal(t, "reverted", recAfter.Status)

	// C. POST /api/learn dry-run leaves cache empty; live run persists "learned" and preserves "user".
	dryLearnResp := postJSON("/api/learn", `{"days":7,"provider":"walmart","dry_run":true}`)
	defer dryLearnResp.Body.Close()
	require.Equal(t, http.StatusOK, dryLearnResp.StatusCode)
	var dryLearnBody dto.LearnResponse
	require.NoError(t, json.NewDecoder(dryLearnResp.Body).Decode(&dryLearnBody))
	assert.True(t, dryLearnBody.DryRun)
	assert.Equal(t, 1, dryLearnBody.Summary.Proposals)
	assert.Equal(t, 0, dryLearnBody.Summary.Applied)
	assert.Equal(t, 1, dryLearnBody.Summary.SkipCounts[string(domainlearn.SkipManualOverride)])

	cachedBefore, err := store.PeekCachedCategory(domainlearn.NormalizeKey("Dog Treats"))
	require.NoError(t, err)
	assert.Nil(t, cachedBefore)

	liveLearnResp := postJSON("/api/learn", `{"days":7,"provider":"walmart"}`)
	defer liveLearnResp.Body.Close()
	require.Equal(t, http.StatusOK, liveLearnResp.StatusCode)
	var liveLearnBody dto.LearnResponse
	require.NoError(t, json.NewDecoder(liveLearnResp.Body).Decode(&liveLearnBody))
	assert.False(t, liveLearnBody.DryRun)
	assert.Equal(t, 1, liveLearnBody.Summary.Applied)

	learnedEntry, err := store.PeekCachedCategory(domainlearn.NormalizeKey("Dog Treats"))
	require.NoError(t, err)
	require.NotNil(t, learnedEntry)
	assert.Equal(t, "cat-pets", learnedEntry.CategoryID)
	assert.Equal(t, storage.CacheSourceLearned, learnedEntry.Source)

	userEntry, err := store.PeekCachedCategory(domainlearn.NormalizeKey("Dish Soap"))
	require.NoError(t, err)
	require.NotNil(t, userEntry)
	assert.Equal(t, "cat-home", userEntry.CategoryID)
	assert.Equal(t, storage.CacheSourceUser, userEntry.Source)
}
