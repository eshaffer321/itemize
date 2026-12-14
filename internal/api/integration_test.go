package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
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
