package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/api"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/owners"
	"github.com/eshaffer321/itemize/internal/application/service"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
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

func TestAPI_Integration_LedgerChargesOmitLegacyMatchFields(t *testing.T) {
	ts, store, cleanup := createTestServer(t)
	defer cleanup()

	chargedAt := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)
	ledger := &storage.OrderLedger{
		OrderID:      "ORDER-LEDGER-250",
		Provider:     "walmart",
		LedgerState:  storage.LedgerStateCharged,
		LedgerJSON:   `{"orderId":"ORDER-LEDGER-250"}`,
		TotalCharged: 42.50,
		ChargeCount:  1,
		IsValid:      true,
		Charges: []storage.LedgerCharge{
			{
				ChargeSequence: 1,
				ChargeAmount:   42.50,
				ChargeType:     "payment",
				PaymentMethod:  "CREDITCARD",
				CardType:       "VISA",
				CardLastFour:   "1234",
				ChargedAt:      chargedAt,
			},
		},
	}
	require.NoError(t, store.SaveLedger(ledger))

	// Populate legacy columns on an existing SQLite row to verify they are
	// neither read nor serialized by the ledger endpoints.
	_, err := store.DB().Exec(
		`UPDATE ledger_charges
		 SET monarch_transaction_id = ?, is_matched = 1, match_confidence = ?, matched_at = ?, split_count = ?
		 WHERE order_id = ?`,
		"tx-legacy-250", 0.95, "2026-12-13 18:30:00", 2, "ORDER-LEDGER-250",
	)
	require.NoError(t, err)

	assertCharge := func(t *testing.T, rawLedger map[string]any) {
		t.Helper()
		charges, ok := rawLedger["charges"].([]any)
		require.True(t, ok)
		require.Len(t, charges, 1)
		charge, ok := charges[0].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, float64(1), charge["charge_sequence"])
		assert.Equal(t, 42.50, charge["charge_amount"])
		assert.Equal(t, "payment", charge["charge_type"])
		assert.Equal(t, "CREDITCARD", charge["payment_method"])
		assert.Equal(t, "VISA", charge["card_type"])
		assert.Equal(t, "1234", charge["card_last_four"])
		assert.Equal(t, "2026-12-13T18:00:00Z", charge["charged_at"])
		for _, forbidden := range []string{"is_matched", "match_confidence", "monarch_transaction_id", "matched_at", "split_count"} {
			assert.NotContains(t, charge, forbidden)
		}
	}

	for _, ep := range []string{
		"/api/ledgers/" + strconv.FormatInt(ledger.ID, 10),
		"/api/orders/ORDER-LEDGER-250/ledger",
	} {
		resp, err := http.Get(ts.URL + ep)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode, "endpoint %s", ep)
		var body map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		resp.Body.Close()
		assertCharge(t, body)
	}

	resp, err := http.Get(ts.URL + "/api/orders/ORDER-LEDGER-250/ledgers")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var history map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&history))
	resp.Body.Close()
	ledgers, ok := history["ledgers"].([]any)
	require.True(t, ok)
	require.Len(t, ledgers, 1)
	first, ok := ledgers[0].(map[string]any)
	require.True(t, ok)
	assertCharge(t, first)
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
			CostcoAccounts: []string{""},
			CostcoAccountHas: func(string) (bool, string) {
				return true, filepath.Join(fakeHome, ".costco", "tokens.json")
			},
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

func TestAPI_Integration_EnrichedOrdersAndDetail(t *testing.T) {
	testenv.Isolate(t)
	ts, store, cleanup := createTestServer(t)
	defer cleanup()

	runID1, err := store.StartSyncRun("Walmart", 14, false)
	require.NoError(t, err)
	runID2, err := store.StartSyncRun("Walmart", 14, false)
	require.NoError(t, err)

	now := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)

	// 1. Single-category order with category_id/category_name/monarch_notes and raw_order_json (must stay hidden).
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		RunID:        runID1,
		OrderID:      "ORD-SINGLE",
		Provider:     "walmart",
		OrderDate:    now,
		ProcessedAt:  now,
		OrderTotal:   19.99,
		Status:       "success",
		CategoryID:   "cat-groc",
		CategoryName: "Groceries",
		MonarchNotes: "Groceries: Organic Eggs",
		RawOrderJSON: `{"raw":"must-not-appear"}`,
	}))

	// 2. Multi-item order with item provenance, splits, multi-delivery, order_fees, two attempts, and active+superseded transactions.
	multiRec := &storage.ProcessingRecord{
		RunID:         runID1,
		OrderID:       "ORD-MULTI",
		Provider:      "walmart",
		TransactionID: "txn-pending",
		OrderDate:     now,
		ProcessedAt:   now,
		OrderTotal:    55.00,
		Status:        "provisional",
		OrderFeesJSON: `{"driver_tip":5.00,"delivery_fee":4.99}`,
		RawOrderJSON:  `{"raw":"secret-payload"}`,
		Items: []storage.OrderItem{
			{
				Name:        "Almond Milk",
				Quantity:    2,
				UnitPrice:   4.50,
				TotalPrice:  9.00,
				Category:    "Groceries",
				CategoryID:  "cat-groc",
				Source:      "cache",
				Confidence:  0.65,
				NeedsReview: true,
				CacheSource: "llm",
			},
			{
				Name:        "Mystery Gadget",
				Quantity:    1,
				UnitPrice:   41.00,
				TotalPrice:  41.00,
				Source:      "none",
				Unmapped:    true,
				NeedsReview: true,
			},
		},
		Splits: []storage.SplitDetail{
			{
				CategoryID:   "cat-groc",
				CategoryName: "Groceries",
				Amount:       -14.00,
				Notes:        "Groceries: Almond Milk",
				Items: []storage.OrderItem{
					{
						Name:        "Almond Milk",
						Quantity:    2,
						UnitPrice:   4.50,
						TotalPrice:  9.00,
						Category:    "Groceries",
						CategoryID:  "cat-groc",
						Source:      "cache",
						Confidence:  0.65,
						NeedsReview: true,
						CacheSource: "llm",
					},
				},
			},
		},
	}
	require.NoError(t, multiRec.SetMultiDeliveryInfo(&storage.MultiDeliveryInfo{
		IsMultiDelivery:           true,
		ChargeCount:               2,
		OriginalTransactionIDs:    []string{"txn-c1", "txn-c2"},
		ChargeAmounts:             []float64{-25.00, -30.00},
		ConsolidatedTransactionID: "txn-posted",
	}))
	require.NoError(t, store.SaveRecord(multiRec))

	// Second attempt on ORD-MULTI (replaces provisional with success) + transaction replacement (creates superseded + active).
	multiRec2 := *multiRec
	multiRec2.RunID = runID2
	multiRec2.TransactionID = "txn-posted"
	multiRec2.Status = "success"
	multiRec2.ProcessedAt = now.Add(time.Hour)
	require.NoError(t, store.SaveRecord(&multiRec2))

	require.NoError(t, store.ReplaceOrderTransactions("ORD-MULTI", []storage.OrderTransaction{
		{
			RunID:         runID1,
			OrderID:       "ORD-MULTI",
			TransactionID: "txn-pending",
			Role:          "matched",
			Amount:        -55.00,
		},
	}))
	require.NoError(t, store.RetargetOrderTransaction("txn-pending", &storage.OrderTransaction{
		RunID:         runID2,
		OrderID:       "ORD-MULTI",
		TransactionID: "txn-posted",
		Role:          "posted_replacement",
		Amount:        -55.00,
		CategoryID:    "cat-groc",
		CategoryName:  "Groceries",
		Notes:         "posted",
	}))

	// 3. Amazon refund-group match_diagnostics_json round-trip.
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		RunID:                runID2,
		OrderID:              "AMZ-REFUND-1",
		Provider:             "amazon",
		OrderDate:            now,
		ProcessedAt:          now,
		OrderTotal:           -12.50,
		Status:               "success",
		MatchDiagnosticsJSON: `{"refund_group_id":"amazon-refund-group:grp1","member_order_ids":["AMZ-1","AMZ-2"]}`,
	}))

	// 4. Legacy row with corrupt JSON in order_fees_json, match_diagnostics_json, and multi_delivery_data, and no attempts/transactions.
	_, err = store.DB().Exec(`
		INSERT INTO processing_records (
			order_id, provider, order_date, processed_at,
			order_total, order_subtotal, order_tax, order_tip, transaction_amount,
			split_count, status, item_count, match_confidence, dry_run,
			order_fees_json, match_diagnostics_json, multi_delivery_data, raw_order_json
		) VALUES (
			'ORD-CORRUPT-SQL', 'costco', '2026-12-12', '2026-12-12 18:00:00',
			30.00, 27.00, 3.00, 0, -30.00,
			0, 'success', 0, 1.0, 0,
			'{corrupt-fees', '{corrupt-diag', '{corrupt-md', '{"raw":"corrupt-secret"}'
		)
	`)
	require.NoError(t, err)

	t.Run("GET /api/orders returns enriched metadata without transactions, attempts, or raw_order_json", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/orders")
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.NotContains(t, string(body), "must-not-appear")
		assert.NotContains(t, string(body), "secret-payload")
		assert.NotContains(t, string(body), "corrupt-secret")
		assert.NotContains(t, string(body), `"raw_order_json"`)

		var rawList struct {
			Orders []map[string]any `json:"orders"`
		}
		require.NoError(t, json.Unmarshal(body, &rawList))
		for _, o := range rawList.Orders {
			assert.NotContains(t, o, "transactions")
			assert.NotContains(t, o, "attempts")
		}

		var list dto.OrderListResponse
		require.NoError(t, json.Unmarshal(body, &list))
		byID := make(map[string]dto.OrderResponse, len(list.Orders))
		for _, o := range list.Orders {
			byID[o.OrderID] = o
		}

		single := byID["ORD-SINGLE"]
		assert.Equal(t, "cat-groc", single.CategoryID)
		assert.Equal(t, "Groceries", single.CategoryName)
		assert.Equal(t, "Groceries: Organic Eggs", single.MonarchNotes)

		multi := byID["ORD-MULTI"]
		require.Len(t, multi.Items, 2)
		assert.Equal(t, "cat-groc", multi.Items[0].CategoryID)
		assert.Equal(t, "cache", multi.Items[0].Source)
		assert.Equal(t, 0.65, multi.Items[0].Confidence)
		assert.True(t, multi.Items[0].NeedsReview)
		assert.Equal(t, "llm", multi.Items[0].CacheSource)
		assert.True(t, multi.Items[1].Unmapped)
		require.Len(t, multi.Splits, 1)
		require.Len(t, multi.Splits[0].Items, 1)
		assert.Equal(t, "llm", multi.Splits[0].Items[0].CacheSource)
		assert.True(t, multi.Splits[0].Items[0].NeedsReview)
		assert.JSONEq(t, `{"driver_tip":5.00,"delivery_fee":4.99}`, string(multi.OrderFees))
		require.NotNil(t, multi.MultiDeliveryData)
		assert.Equal(t, "txn-posted", multi.MultiDeliveryData.ConsolidatedTransactionID)

		refund := byID["AMZ-REFUND-1"]
		assert.JSONEq(t, `{"refund_group_id":"amazon-refund-group:grp1","member_order_ids":["AMZ-1","AMZ-2"]}`, string(refund.MatchDiagnostics))

		corrupt := byID["ORD-CORRUPT-SQL"]
		assert.Empty(t, corrupt.OrderFees)
		assert.Empty(t, corrupt.MatchDiagnostics)
		assert.Nil(t, corrupt.MultiDeliveryData)
	})

	t.Run("GET /api/orders/{id} returns transactions (active + superseded) and attempts with run_id & created_at", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/orders/ORD-MULTI")
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.NotContains(t, string(body), "secret-payload")
		assert.NotContains(t, string(body), `"raw_order_json"`)

		var detail dto.OrderDetailResponse
		require.NoError(t, json.Unmarshal(body, &detail))
		assert.Equal(t, "ORD-MULTI", detail.OrderID)
		assert.Equal(t, "txn-posted", detail.TransactionID)
		require.Len(t, detail.Transactions, 2)
		assert.Equal(t, "txn-pending", detail.Transactions[0].TransactionID)
		assert.NotEmpty(t, detail.Transactions[0].SupersededAt)
		assert.Equal(t, "txn-posted", detail.Transactions[1].TransactionID)
		assert.Empty(t, detail.Transactions[1].SupersededAt)
		assert.Equal(t, "Groceries", detail.Transactions[1].CategoryName)

		require.Len(t, detail.Attempts, 2)
		assert.Equal(t, runID1, detail.Attempts[0].RunID)
		assert.Equal(t, "provisional", detail.Attempts[0].Status)
		assert.NotEmpty(t, detail.Attempts[0].CreatedAt)
		assert.Equal(t, runID2, detail.Attempts[1].RunID)
		assert.Equal(t, "success", detail.Attempts[1].Status)
		assert.NotEmpty(t, detail.Attempts[1].CreatedAt)
	})

	t.Run("GET /api/orders/{id} with corrupt legacy JSON and no transactions/attempts returns 200 with [] slices", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/api/orders/ORD-CORRUPT-SQL")
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Contains(t, string(body), `"transactions":[]`)
		assert.Contains(t, string(body), `"attempts":[]`)

		var raw map[string]any
		require.NoError(t, json.Unmarshal(body, &raw))
		assert.NotContains(t, raw, "order_fees")
		assert.NotContains(t, raw, "match_diagnostics")
		assert.NotContains(t, raw, "multi_delivery_data")
		assert.NotContains(t, raw, "raw_order_json")
	})
}

func TestAPI_Integration_SyncRunsFilteringAndPagination(t *testing.T) {
	testenv.Isolate(t)
	ts, store, cleanup := createTestServer(t)
	defer cleanup()

	hdLive1, err := store.StartSyncRun("Home Depot", 14, false)
	require.NoError(t, err)
	require.NoError(t, store.CompleteSyncRun(hdLive1, 3, 2, 1, 0))

	hdDry, err := store.StartSyncRun("Home Depot", 14, true)
	require.NoError(t, err)
	require.NoError(t, store.CompleteSyncRun(hdDry, 2, 2, 0, 0))

	walmartLive, err := store.StartSyncRun("Walmart", 7, false)
	require.NoError(t, err)
	require.NoError(t, store.CompleteSyncRun(walmartLive, 4, 4, 0, 0))

	hdLive2, err := store.StartSyncRun("Home Depot", 30, false)
	require.NoError(t, err)
	require.NoError(t, store.CompleteSyncRun(hdLive2, 5, 5, 0, 0))

	// Put all rows in the exact same second to verify deterministic id DESC tie-breaking.
	_, err = store.DB().Exec(`UPDATE sync_runs SET started_at = '2026-12-14 12:00:00'`)
	require.NoError(t, err)

	t.Run("paginates filtered Home Depot live runs deterministically with zero duplicates or skips", func(t *testing.T) {
		resp0, err := http.Get(ts.URL + "/api/runs?provider=homedepot&dry_run=false&limit=1&offset=0")
		require.NoError(t, err)
		defer resp0.Body.Close()
		require.Equal(t, http.StatusOK, resp0.StatusCode)

		var page0 dto.SyncRunListResponse
		require.NoError(t, json.NewDecoder(resp0.Body).Decode(&page0))
		assert.Equal(t, 2, page0.TotalCount)
		assert.Equal(t, 1, page0.Count)
		assert.Equal(t, 1, page0.Limit)
		assert.Equal(t, 0, page0.Offset)
		require.Len(t, page0.Runs, 1)
		assert.Equal(t, hdLive2, page0.Runs[0].ID)
		assert.Equal(t, "Home Depot", page0.Runs[0].Provider)
		assert.False(t, page0.Runs[0].DryRun)

		resp1, err := http.Get(ts.URL + "/api/runs?provider=homedepot&dry_run=false&limit=1&offset=1")
		require.NoError(t, err)
		defer resp1.Body.Close()
		require.Equal(t, http.StatusOK, resp1.StatusCode)

		var page1 dto.SyncRunListResponse
		require.NoError(t, json.NewDecoder(resp1.Body).Decode(&page1))
		assert.Equal(t, 2, page1.TotalCount)
		assert.Equal(t, 1, page1.Count)
		assert.Equal(t, 1, page1.Limit)
		assert.Equal(t, 1, page1.Offset)
		require.Len(t, page1.Runs, 1)
		assert.Equal(t, hdLive1, page1.Runs[0].ID)
		assert.NotEqual(t, page0.Runs[0].ID, page1.Runs[0].ID)

		// Past-end offset returns empty [] with accurate total_count.
		resp2, err := http.Get(ts.URL + "/api/runs?provider=homedepot&dry_run=false&limit=1&offset=2")
		require.NoError(t, err)
		defer resp2.Body.Close()
		require.Equal(t, http.StatusOK, resp2.StatusCode)
		body2, err := io.ReadAll(resp2.Body)
		require.NoError(t, err)
		assert.Contains(t, string(body2), `"runs":[]`)
		var page2 dto.SyncRunListResponse
		require.NoError(t, json.Unmarshal(body2, &page2))
		assert.Equal(t, 2, page2.TotalCount)
		assert.Equal(t, 0, page2.Count)
	})

	t.Run("dry_run=true returns only dry-run and invalid dry_run returns 400", func(t *testing.T) {
		respDry, err := http.Get(ts.URL + "/api/runs?provider=homedepot&dry_run=true")
		require.NoError(t, err)
		defer respDry.Body.Close()
		require.Equal(t, http.StatusOK, respDry.StatusCode)
		var dryList dto.SyncRunListResponse
		require.NoError(t, json.NewDecoder(respDry.Body).Decode(&dryList))
		assert.Equal(t, 1, dryList.TotalCount)
		require.Len(t, dryList.Runs, 1)
		assert.Equal(t, hdDry, dryList.Runs[0].ID)

		respBad, err := http.Get(ts.URL + "/api/runs?dry_run=invalid")
		require.NoError(t, err)
		defer respBad.Body.Close()
		assert.Equal(t, http.StatusBadRequest, respBad.StatusCode)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(respBad.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeBadRequest, apiErr.Code)
	})
}

type integrationRoundTripFunc func(*http.Request) (*http.Response, error)

func (f integrationRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type integrationOrderItem struct {
	name  string
	price float64
}

func (i integrationOrderItem) GetName() string        { return i.name }
func (i integrationOrderItem) GetPrice() float64      { return i.price }
func (i integrationOrderItem) GetQuantity() float64   { return 1 }
func (i integrationOrderItem) GetUnitPrice() float64  { return i.price }
func (i integrationOrderItem) GetDescription() string { return "" }
func (i integrationOrderItem) GetSKU() string         { return "" }
func (i integrationOrderItem) GetCategory() string    { return "" }

type integrationOrder struct {
	id    string
	date  time.Time
	total float64
	items []providers.OrderItem
}

func (o integrationOrder) GetID() string                   { return o.id }
func (o integrationOrder) GetDate() time.Time              { return o.date }
func (o integrationOrder) GetTotal() float64               { return o.total }
func (o integrationOrder) GetSubtotal() float64            { return o.total }
func (o integrationOrder) GetTax() float64                 { return 0 }
func (o integrationOrder) GetTip() float64                 { return 0 }
func (o integrationOrder) GetFees() float64                { return 0 }
func (o integrationOrder) GetItems() []providers.OrderItem { return o.items }
func (o integrationOrder) GetProviderName() string         { return "Costco" }
func (o integrationOrder) GetRawData() interface{}         { return nil }

type integrationProvider struct {
	orders []providers.Order
}

func (p *integrationProvider) Name() string        { return "costco" }
func (p *integrationProvider) DisplayName() string { return "Costco" }
func (p *integrationProvider) FetchOrders(context.Context, providers.FetchOptions) (providers.FetchResult, error) {
	return providers.FetchResult{Orders: p.orders}, nil
}
func (p *integrationProvider) GetOrderDetails(context.Context, string) (providers.Order, error) {
	return nil, nil
}
func (p *integrationProvider) SupportsDeliveryTips() bool        { return false }
func (p *integrationProvider) SupportsRefunds() bool             { return false }
func (p *integrationProvider) SupportsBulkFetch() bool           { return true }
func (p *integrationProvider) GetRateLimit() time.Duration       { return 0 }
func (p *integrationProvider) HealthCheck(context.Context) error { return nil }

type integrationStubBackend struct{}

func (b *integrationStubBackend) Info() categorizer.BackendInfo {
	return categorizer.BackendInfo{Provider: "stub", Model: "stub-model"}
}

func (b *integrationStubBackend) Classify(_ context.Context, req categorizer.ClassifyRequest) (*categorizer.ClassifyResponse, error) {
	decisions := make([]categorizer.ItemDecision, len(req.Items))
	for i := range req.Items {
		decisions[i] = categorizer.ItemDecision{
			CategoryID:   "cat-llm",
			CategoryName: "Groceries",
			Confidence:   0.88,
			Source:       categorizer.SourceLLM,
		}
	}
	return &categorizer.ClassifyResponse{Model: "stub-model", Decisions: decisions}, nil
}

func (b *integrationStubBackend) HealthCheck(context.Context) error { return nil }

func TestAPI_Integration_SyncNoCacheAndRunLinkage(t *testing.T) {
	testenv.Isolate(t)
	dbPath := filepath.Join(t.TempDir(), "sync_api.db")
	store, err := storage.NewStorage(dbPath)
	require.NoError(t, err)
	defer store.Close()

	require.NoError(t, store.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey:     "organic milk",
		ItemName:     "Organic Milk",
		CategoryID:   "cat-cached",
		CategoryName: "Cached Category",
		Source:       storage.CacheSourceUser,
	}))

	today := time.Now().UTC().Truncate(24 * time.Hour)
	mClient, err := monarch.NewClient(&monarch.ClientOptions{
		BaseURL: "https://monarch.test",
		Cookie:  "session_id=test",
		HTTPClient: &http.Client{
			Transport: integrationRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				bodyBytes, _ := io.ReadAll(r.Body)
				body := string(bodyBytes)
				var payload map[string]any
				if strings.Contains(body, "categories") && !strings.Contains(body, "allTransactions") {
					payload = map[string]any{
						"data": map[string]any{
							"categories": []map[string]any{
								{"id": "cat-cached", "name": "Cached Category", "isDisabled": false, "group": map[string]any{"id": "g1", "name": "Living", "type": "expense"}},
								{"id": "cat-llm", "name": "Groceries", "isDisabled": false, "group": map[string]any{"id": "g1", "name": "Living", "type": "expense"}},
							},
						},
					}
				} else {
					payload = map[string]any{
						"data": map[string]any{
							"allTransactions": map[string]any{
								"totalCount": 1,
								"results": []map[string]any{
									{
										"id":       "tx-int-1",
										"amount":   -18.00,
										"date":     today.Format("2006-01-02"),
										"merchant": map[string]any{"id": "m-costco", "name": "Costco"},
									},
								},
							},
						},
					}
				}
				raw, mErr := json.Marshal(payload)
				if mErr != nil {
					return nil, mErr
				}
				hdr := make(http.Header)
				hdr.Set("Content-Type", "application/json")
				return &http.Response{StatusCode: http.StatusOK, Header: hdr, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			}),
		},
	})
	require.NoError(t, err)

	sharedClients := &clients.Clients{
		Monarch:         mClient,
		Categorizer:     categorizer.NewCategorizerWithBackend(&integrationStubBackend{}, clients.NewStorageCache(store, nil)),
		ReviewThreshold: 0.75,
	}
	svc := service.NewSyncService(&config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
	}, sharedClients, store, nil, map[string]service.ProviderFactory{
		"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			return &integrationProvider{
				orders: []providers.Order{
					integrationOrder{
						id:    "CST-INT-1",
						date:  today,
						total: 18.00,
						items: []providers.OrderItem{
							integrationOrderItem{name: "Organic Milk", price: 18.00},
						},
					},
				},
			}, nil
		},
	})
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, svc.Shutdown(ctx))
	}()

	server := api.NewServer(api.DefaultConfig(), store, svc, mClient, nil)
	ts := httptest.NewServer(server.Router())
	defer ts.Close()

	postResp, err := http.Post(ts.URL+"/api/sync", "application/json", strings.NewReader(`{"provider":"costco","dry_run":true,"no_cache":true,"lookback_days":14}`))
	require.NoError(t, err)
	defer postResp.Body.Close()
	require.Equal(t, http.StatusAccepted, postResp.StatusCode)

	var startResp dto.StartSyncResponse
	require.NoError(t, json.NewDecoder(postResp.Body).Decode(&startResp))

	var jobResp dto.SyncJobResponse
	require.Eventually(t, func() bool {
		resp, getErr := http.Get(ts.URL + "/api/sync/" + startResp.JobID)
		if getErr != nil {
			return false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return false
		}
		if decErr := json.NewDecoder(resp.Body).Decode(&jobResp); decErr != nil {
			return false
		}
		return jobResp.Status == string(service.StatusCompleted) || jobResp.Status == string(service.StatusFailed)
	}, 5*time.Second, 10*time.Millisecond)

	require.Equal(t, string(service.StatusCompleted), jobResp.Status, "error=%v", jobResp.Error)
	require.NotNil(t, jobResp.Result)
	assert.Positive(t, jobResp.Result.RunID)
	assert.Equal(t, 1, jobResp.Result.ProcessedCount)
	assert.Equal(t, 0, jobResp.Result.Sources.Cache)
	assert.Equal(t, 1, jobResp.Result.Sources.LLM)
	require.NotNil(t, jobResp.Result.FetchSummary)
	assert.Equal(t, 1, jobResp.Result.FetchSummary.OrdersFetched)
	require.Len(t, jobResp.Result.OrderReports, 1)
	assert.Equal(t, "CST-INT-1", jobResp.Result.OrderReports[0].OrderID)

	// Confirm run_id links directly to GET /api/runs/{id}.
	runResp, err := http.Get(ts.URL + "/api/runs/" + strconv.FormatInt(jobResp.Result.RunID, 10))
	require.NoError(t, err)
	defer runResp.Body.Close()
	require.Equal(t, http.StatusOK, runResp.StatusCode)
	var run dto.SyncRunResponse
	require.NoError(t, json.NewDecoder(runResp.Body).Decode(&run))
	assert.Equal(t, jobResp.Result.RunID, run.ID)
	assert.Equal(t, "Costco", run.Provider)
	assert.True(t, run.DryRun)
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

type multiIntegrationProvider struct {
	name        string
	displayName string
	orders      []providers.Order
	onFetch     func(ctx context.Context) error
}

func (p *multiIntegrationProvider) Name() string        { return p.name }
func (p *multiIntegrationProvider) DisplayName() string { return p.displayName }
func (p *multiIntegrationProvider) FetchOrders(ctx context.Context, _ providers.FetchOptions) (providers.FetchResult, error) {
	if p.onFetch != nil {
		if err := p.onFetch(ctx); err != nil {
			return providers.FetchResult{}, err
		}
	}
	return providers.FetchResult{Orders: p.orders}, nil
}
func (p *multiIntegrationProvider) GetOrderDetails(context.Context, string) (providers.Order, error) {
	return nil, nil
}
func (p *multiIntegrationProvider) SupportsDeliveryTips() bool        { return false }
func (p *multiIntegrationProvider) SupportsRefunds() bool             { return false }
func (p *multiIntegrationProvider) SupportsBulkFetch() bool           { return true }
func (p *multiIntegrationProvider) GetRateLimit() time.Duration       { return 0 }
func (p *multiIntegrationProvider) HealthCheck(context.Context) error { return nil }

func TestIntegration_PostSyncAll_EndToEnd(t *testing.T) {
	testenv.Isolate(t)
	dbPath := filepath.Join(t.TempDir(), "multi_sync_int.db")
	store, err := storage.NewStorage(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	today := time.Now().UTC().Truncate(24 * time.Hour)
	txSvc := &integMonarchTxSvc{
		cats: []*monarch.TransactionCategory{
			{ID: "cat-llm", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense"}},
			{ID: "cat-inc", Name: "Paycheck", Group: &monarch.CategoryGroup{Type: "income"}},
		},
		txns: map[string]*monarch.Transaction{
			"TXN-COSTCO-1": {
				ID:       "TXN-COSTCO-1",
				Amount:   -18.00,
				Date:     monarch.Date{Time: today},
				Merchant: &monarch.Merchant{ID: "m-c", Name: "Costco"},
			},
			// Single shared Amazon transaction: amazon:personal claims it; amazon:wife must not double-match.
			"TXN-AMZ-1": {
				ID:       "TXN-AMZ-1",
				Amount:   -25.00,
				Date:     monarch.Date{Time: today},
				Merchant: &monarch.Merchant{ID: "m-a", Name: "Amazon"},
			},
		},
		splits: make(map[string][]*monarch.TransactionSplit),
	}
	mClient := &monarch.Client{
		Transactions: txSvc,
		Tags:         &integMonarchTagSvc{txns: txSvc.txns},
	}

	sharedClients := &clients.Clients{
		Monarch:         mClient,
		Categorizer:     categorizer.NewCategorizerWithBackend(&integrationStubBackend{}, clients.NewStorageCache(store, nil)),
		ReviewThreshold: 0.75,
	}

	var mu sync.Mutex
	var blockWalmart bool
	walmartStarted := make(chan struct{}, 2)
	releaseWalmart := make(chan struct{})
	var releaseWalmartOnce sync.Once
	unblockWalmart := func() { releaseWalmartOnce.Do(func() { close(releaseWalmart) }) }
	t.Cleanup(unblockWalmart)

	var blockCostcoLive bool
	costcoLiveStarted := make(chan struct{}, 2)

	var failCostcoAuth bool
	var holdAmazonWife chan struct{}
	amazonWifeEntered := make(chan struct{}, 2)

	svc := service.NewSyncService(&config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
	}, sharedClients, store, nil, map[string]service.ProviderFactory{
		"costco": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			mu.Lock()
			failAuth := failCostcoAuth
			blockLive := blockCostcoLive
			mu.Unlock()
			if failAuth {
				return nil, errors.New("costco token expired (HTTP 401)")
			}
			return &multiIntegrationProvider{
				name:        "costco",
				displayName: "Costco",
				onFetch: func(fctx context.Context) error {
					if blockLive {
						costcoLiveStarted <- struct{}{}
						<-fctx.Done()
						return fctx.Err()
					}
					return nil
				},
				orders: []providers.Order{
					integrationOrder{
						id:    "CST-MULTI-1",
						date:  today,
						total: 18.00,
						items: []providers.OrderItem{integrationOrderItem{name: "Organic Milk", price: 18.00}},
					},
				},
			}, nil
		},
		"walmart": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			mu.Lock()
			block := blockWalmart
			mu.Unlock()
			if block {
				walmartStarted <- struct{}{}
				select {
				case <-releaseWalmart:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return &multiIntegrationProvider{
				name:        "walmart",
				displayName: "Walmart",
			}, nil
		},
		"amazon": func(ctx context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
			return &multiIntegrationProvider{
				name:        "amazon",
				displayName: "Amazon",
				onFetch: func(fctx context.Context) error {
					mu.Lock()
					hold := holdAmazonWife
					mu.Unlock()
					if account == "wife" && hold != nil {
						amazonWifeEntered <- struct{}{}
						select {
						case <-hold:
						case <-fctx.Done():
							return fctx.Err()
						}
					}
					return nil
				},
				orders: []providers.Order{
					integrationOrder{
						id:    "AMZ-MULTI-" + account,
						date:  today,
						total: 25.00,
						items: []providers.OrderItem{integrationOrderItem{name: "Item " + account, price: 25.00}},
					},
				},
			}, nil
		},
	}, service.WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
		return targets.Discovery{
			CostcoAccounts: []string{""},
			HasWalmart:     true,
			AmazonAccounts: []string{"personal", "wife"},
		}, nil
	}))
	t.Cleanup(func() {
		unblockWalmart()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, svc.Shutdown(ctx))
	})

	server := api.NewServer(api.DefaultConfig(), store, svc, mClient, slog.New(slog.DiscardHandler))
	ts := httptest.NewServer(server.Router())
	t.Cleanup(ts.Close)

	postJSON := func(t *testing.T, path, body string) *http.Response {
		t.Helper()
		req, reqErr := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(body))
		require.NoError(t, reqErr)
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := http.DefaultClient.Do(req)
		require.NoError(t, doErr)
		return resp
	}

	// startSyncEventually handles the brief window between completeJob/CancelSync
	// recording terminal status and the worker's deferred unlock executing.
	startSyncEventually := func(t *testing.T, path, body string) dto.StartSyncResponse {
		t.Helper()
		var startResp dto.StartSyncResponse
		require.Eventually(t, func() bool {
			resp := postJSON(t, path, body)
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusConflict {
				return false
			}
			require.Equal(t, http.StatusAccepted, resp.StatusCode)
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&startResp))
			return true
		}, 2*time.Second, 10*time.Millisecond)
		return startResp
	}

	pollUntilDone := func(t *testing.T, jobID string) dto.SyncJobResponse {
		t.Helper()
		var jobResp dto.SyncJobResponse
		require.Eventually(t, func() bool {
			resp, getErr := http.Get(ts.URL + "/api/sync/" + jobID)
			if getErr != nil {
				return false
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return false
			}
			if decErr := json.NewDecoder(resp.Body).Decode(&jobResp); decErr != nil {
				return false
			}
			return jobResp.Status == string(service.StatusCompleted) ||
				jobResp.Status == string(service.StatusFailed) ||
				jobResp.Status == string(service.StatusCancelled)
		}, 5*time.Second, 10*time.Millisecond)
		return jobResp
	}

	waitSignal := func(t *testing.T, ch <-chan struct{}, label string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", label)
		}
	}

	// 0. Disallowed cross-site Origin is rejected by middleware.CORS with 403.
	t.Run("disallowed cross-site Origin rejected with 403", func(t *testing.T) {
		req, reqErr := http.NewRequest(http.MethodPost, ts.URL+"/api/sync/all", strings.NewReader(`{"dry_run":true}`))
		require.NoError(t, reqErr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://evil.example")
		resp, doErr := http.DefaultClient.Do(req)
		require.NoError(t, doErr)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	})

	// 1. Partial lock conflict rollback: hold walmart -> POST /api/sync/all [costco, walmart] returns 409 -> POST /api/sync costco succeeds 202.
	t.Run("partial lock conflict rolls back costco lock immediately", func(t *testing.T) {
		mu.Lock()
		blockWalmart = true
		mu.Unlock()

		wResp := postJSON(t, "/api/sync", `{"provider":"walmart","dry_run":true}`)
		defer wResp.Body.Close()
		require.Equal(t, http.StatusAccepted, wResp.StatusCode)
		var wStart dto.StartSyncResponse
		require.NoError(t, json.NewDecoder(wResp.Body).Decode(&wStart))
		waitSignal(t, walmartStarted, "walmart sync start")

		conflictResp := postJSON(t, "/api/sync/all", `{"providers":["costco","walmart"],"dry_run":true}`)
		defer conflictResp.Body.Close()
		require.Equal(t, http.StatusConflict, conflictResp.StatusCode)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(conflictResp.Body).Decode(&apiErr))
		assert.Equal(t, "sync_conflict", apiErr.Code)
		assert.Contains(t, apiErr.Message, "walmart")

		// Immediately verify costco is unlocked by starting a single-provider costco sync.
		cResp := postJSON(t, "/api/sync", `{"provider":"costco","dry_run":true}`)
		defer cResp.Body.Close()
		require.Equal(t, http.StatusAccepted, cResp.StatusCode)
		var cStart dto.StartSyncResponse
		require.NoError(t, json.NewDecoder(cResp.Body).Decode(&cStart))
		cFinal := pollUntilDone(t, cStart.JobID)
		assert.Equal(t, string(service.StatusCompleted), cFinal.Status)

		unblockWalmart()
		_ = pollUntilDone(t, wStart.JobID)
		mu.Lock()
		blockWalmart = false
		mu.Unlock()
	})

	// 2. Multi-account Amazon lock dedup + shared dry-run claims + concurrent GET polling under -race.
	t.Run("multi-account Amazon dedup, shared dry-run claims, concurrent polling, and run_id linkage", func(t *testing.T) {
		wifeGate := make(chan struct{})
		var closeGateOnce sync.Once
		releaseWifeGate := func() { closeGateOnce.Do(func() { close(wifeGate) }) }

		mu.Lock()
		holdAmazonWife = wifeGate
		mu.Unlock()

		var jobID string
		t.Cleanup(func() {
			mu.Lock()
			holdAmazonWife = nil
			mu.Unlock()
			releaseWifeGate()
			if jobID != "" {
				_ = pollUntilDone(t, jobID)
			}
		})

		startResp := startSyncEventually(t, "/api/sync/all", `{"providers":["costco","amazon"],"dry_run":true}`)
		jobID = startResp.JobID
		assert.Equal(t, "all", startResp.Provider)

		// Concurrently poll GET /api/sync/{jobId} and GET /api/sync/active under -race.
		stopPoll := make(chan struct{})
		var pollWG sync.WaitGroup
		var stopPollOnce sync.Once
		stopAndJoinPollers := func() {
			stopPollOnce.Do(func() { close(stopPoll) })
			pollWG.Wait()
		}
		t.Cleanup(stopAndJoinPollers)
		for range 3 {
			pollWG.Add(1)
			go func() {
				defer pollWG.Done()
				for {
					select {
					case <-stopPoll:
						return
					default:
						r, rErr := http.Get(ts.URL + "/api/sync/" + startResp.JobID)
						if rErr == nil {
							var tmp dto.SyncJobResponse
							_ = json.NewDecoder(r.Body).Decode(&tmp)
							_ = r.Body.Close()
						}
					}
				}
			}()
		}

		waitSignal(t, amazonWifeEntered, "amazon:wife fetch")
		// Confirm active list reports our multi-sync job mid-flight.
		actResp, actErr := http.Get(ts.URL + "/api/sync/active")
		require.NoError(t, actErr)
		var actBody dto.ActiveSyncsResponse
		require.NoError(t, json.NewDecoder(actResp.Body).Decode(&actBody))
		_ = actResp.Body.Close()
		require.Equal(t, 1, actBody.Count)
		assert.Equal(t, startResp.JobID, actBody.Jobs[0].JobID)
		assert.Equal(t, 3, actBody.Jobs[0].Progress.TargetsTotal)
		assert.Equal(t, 2, actBody.Jobs[0].Progress.TargetsCompleted)

		releaseWifeGate()
		final := pollUntilDone(t, startResp.JobID)
		stopAndJoinPollers()

		require.Equal(t, string(service.StatusCompleted), final.Status, "error=%v", final.Error)
		require.NotNil(t, final.MultiResult)
		require.NotNil(t, final.MultiResult.Preflight)
		assert.Equal(t, 2, final.MultiResult.Preflight.TotalCategories)
		assert.Equal(t, 1, final.MultiResult.Preflight.EligibleCategories)
		assert.Equal(t, 2, final.MultiResult.TotalProcessed) // Costco + Amazon (personal)
		assert.Equal(t, 1, final.MultiResult.TotalPending)   // Amazon (wife) blocked by shared TransactionClaims
		assert.Equal(t, 0, final.MultiResult.FailedTargets)
		require.Len(t, final.MultiResult.Targets, 3)

		// Verify target run_id links directly to GET /api/runs/{id}.
		costcoRunID := final.MultiResult.Targets[0].RunID
		require.Positive(t, costcoRunID)
		runResp, runErr := http.Get(ts.URL + "/api/runs/" + strconv.FormatInt(costcoRunID, 10))
		require.NoError(t, runErr)
		defer runResp.Body.Close()
		require.Equal(t, http.StatusOK, runResp.StatusCode)
		var runDTO dto.SyncRunResponse
		require.NoError(t, json.NewDecoder(runResp.Body).Decode(&runDTO))
		assert.Equal(t, costcoRunID, runDTO.ID)
	})

	// 3. Live procguard lock ("serve:sync") & DELETE /api/sync/{jobId} cancellation release.
	t.Run("live multi-sync holds serve:sync procguard and releases locks on DELETE cancel", func(t *testing.T) {
		mu.Lock()
		blockCostcoLive = true
		mu.Unlock()
		t.Cleanup(func() {
			mu.Lock()
			blockCostcoLive = false
			mu.Unlock()
		})

		liveStart := startSyncEventually(t, "/api/sync/all", `{"providers":["costco","walmart"],"dry_run":false}`)
		waitSignal(t, costcoLiveStarted, "costco live fetch")

		// Concurrent live sync for another provider is rejected with 409 sync_conflict (procguard).
		otherResp := postJSON(t, "/api/sync", `{"provider":"amazon","account":"personal","dry_run":false}`)
		defer otherResp.Body.Close()
		require.Equal(t, http.StatusConflict, otherResp.StatusCode)
		var lockErr dto.APIError
		require.NoError(t, json.NewDecoder(otherResp.Body).Decode(&lockErr))
		assert.Equal(t, "sync_conflict", lockErr.Code)
		assert.Contains(t, lockErr.Message, "serve:sync")

		// Cancel via DELETE /api/sync/{jobId}.
		delReq, delErr := http.NewRequest(http.MethodDelete, ts.URL+"/api/sync/"+liveStart.JobID, nil)
		require.NoError(t, delErr)
		delResp, delErr := http.DefaultClient.Do(delReq)
		require.NoError(t, delErr)
		_ = delResp.Body.Close()
		require.Equal(t, http.StatusOK, delResp.StatusCode)

		cancelled := pollUntilDone(t, liveStart.JobID)
		assert.Equal(t, string(service.StatusCancelled), cancelled.Status)

		// procguard lock must be released once worker unwinds.
		require.Eventually(t, func() bool {
			g, acqErr := procguard.TryAcquire(dbPath, "sync")
			if acqErr != nil {
				return false
			}
			g.Release()
			return true
		}, 2*time.Second, 10*time.Millisecond)
	})

	// 4. Partial target failure -> StatusCompleted with failed_targets=1 and fix_hint.
	t.Run("partial target failure completes with failed_targets=1 and fix_hint", func(t *testing.T) {
		mu.Lock()
		failCostcoAuth = true
		mu.Unlock()
		t.Cleanup(func() {
			mu.Lock()
			failCostcoAuth = false
			mu.Unlock()
		})

		startResp := startSyncEventually(t, "/api/sync/all", `{"providers":["costco","walmart"],"dry_run":true}`)

		final := pollUntilDone(t, startResp.JobID)
		require.Equal(t, string(service.StatusCompleted), final.Status)
		require.NotNil(t, final.MultiResult)
		assert.Equal(t, 1, final.MultiResult.FailedTargets)
		require.Len(t, final.MultiResult.Targets, 2)
		assert.False(t, final.MultiResult.Targets[0].OK)
		assert.Contains(t, final.MultiResult.Targets[0].Error, "costco token expired")
		assert.Equal(t, "itemize connect costco", final.MultiResult.Targets[0].FixHint)
		assert.True(t, final.MultiResult.Targets[1].OK)
	})

	// 5. Preflight failure -> StatusFailed with error and nil multi_result.
	t.Run("Monarch preflight failure marks job failed", func(t *testing.T) {
		origCats := txSvc.cats
		txSvc.cats = nil // 0 eligible categories -> preflight failure
		t.Cleanup(func() { txSvc.cats = origCats })

		startResp := startSyncEventually(t, "/api/sync/all", `{"providers":["walmart"],"dry_run":true}`)

		final := pollUntilDone(t, startResp.JobID)
		assert.Equal(t, string(service.StatusFailed), final.Status)
		assert.Nil(t, final.MultiResult)
		require.NotNil(t, final.Error)
		assert.Contains(t, *final.Error, "monarch preflight failed")
	})
}

func TestIntegration_CacheEndpoints(t *testing.T) {
	testenv.Isolate(t)

	setupCacheServer := func(t *testing.T) *httptest.Server {
		t.Helper()
		dbPath := filepath.Join(t.TempDir(), "cache-api.db")
		store, err := storage.NewStorage(dbPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		lowConf := 0.52
		highConf := 0.94
		require.NoError(t, store.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey:     "2% milk 1/2 gal",
			ItemName:     "2% Milk 1/2 Gal",
			CategoryID:   "cat_groc",
			CategoryName: "Groceries",
			Source:       storage.CacheSourceLLM,
			Confidence:   &highConf,
			Model:        "gpt-6-luna",
		}))
		require.NoError(t, store.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey:     "20% milk 1/2 gal",
			ItemName:     "20% Milk 1/2 Gal",
			CategoryID:   "cat_groc",
			CategoryName: "Groceries",
			Source:       storage.CacheSourceLLM,
			Confidence:   &lowConf,
			Model:        "gpt-6-luna",
		}))
		require.NoError(t, store.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey:     "whole milk",
			ItemName:     "Whole Milk",
			CategoryID:   "cat_groc",
			CategoryName: "Groceries",
			Source:       storage.CacheSourceLLM,
			Confidence:   nil, // legacy NULL confidence -> needs_review: true
		}))
		require.NoError(t, store.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey:     "kirkland dog food",
			ItemName:     "Kirkland Dog Food",
			CategoryID:   "cat_pets",
			CategoryName: "Pets",
			Source:       storage.CacheSourceUser,
		}))
		require.NoError(t, store.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey:     "blue buffalo dog food",
			ItemName:     "Blue Buffalo Dog Food",
			CategoryID:   "cat_pets",
			CategoryName: "Pets",
			Source:       storage.CacheSourceLearned,
		}))
		require.NoError(t, store.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey:     "tidy cats litter",
			ItemName:     "Tidy Cats Litter",
			CategoryID:   "cat_pets",
			CategoryName: "Pets",
			Source:       storage.CacheSourceUser,
		}))
		for range 3 {
			_, err = store.GetCachedCategory("tidy cats litter")
			require.NoError(t, err)
		}

		appCfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				Rules: []config.CategorizationRule{
					{Contains: "litter", Category: "Pets"},
				},
			},
		}
		server := api.NewServer(api.DefaultConfig(), store, nil, nil, slog.New(slog.DiscardHandler), api.WithAppConfig(appCfg))
		ts := httptest.NewServer(server.Router())
		t.Cleanup(ts.Close)
		return ts
	}

	// 1. GET /api/cache lists entries with confidence & needs_review metadata and treats q wildcards literally.
	t.Run("GET /api/cache returns enriched entries and supports literal q filtering", func(t *testing.T) {
		ts := setupCacheServer(t)

		resp, reqErr := http.Get(ts.URL + "/api/cache?q=milk")
		require.NoError(t, reqErr)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		var listResp dto.CacheListResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&listResp))
		assert.Equal(t, "milk", listResp.Query)
		assert.Equal(t, 3, listResp.Count)
		require.Len(t, listResp.Entries, 3)

		byKey := make(map[string]dto.CacheEntryResponse, len(listResp.Entries))
		for _, e := range listResp.Entries {
			byKey[e.CacheKey] = e
			assert.NotEmpty(t, e.CreatedAt)
			assert.NotEmpty(t, e.UpdatedAt)
			assert.NotEmpty(t, e.LastUsedAt)
		}

		require.NotNil(t, byKey["2% milk 1/2 gal"].Confidence)
		assert.InDelta(t, 0.94, *byKey["2% milk 1/2 gal"].Confidence, 1e-6)
		assert.False(t, byKey["2% milk 1/2 gal"].NeedsReview)
		assert.Equal(t, "gpt-6-luna", byKey["2% milk 1/2 gal"].Model)

		require.NotNil(t, byKey["20% milk 1/2 gal"].Confidence)
		assert.InDelta(t, 0.52, *byKey["20% milk 1/2 gal"].Confidence, 1e-6)
		assert.True(t, byKey["20% milk 1/2 gal"].NeedsReview)

		assert.Nil(t, byKey["whole milk"].Confidence)
		assert.True(t, byKey["whole milk"].NeedsReview)

		// Literal '%' in q matches "2% milk 1/2 gal" only (not "20% milk 1/2 gal").
		pctResp, pctErr := http.Get(ts.URL + "/api/cache?q=2%25")
		require.NoError(t, pctErr)
		defer pctResp.Body.Close()
		require.Equal(t, http.StatusOK, pctResp.StatusCode)
		var pctList dto.CacheListResponse
		require.NoError(t, json.NewDecoder(pctResp.Body).Decode(&pctList))
		require.Len(t, pctList.Entries, 1)
		assert.Equal(t, "2% milk 1/2 gal", pctList.Entries[0].CacheKey)
	})

	// 2. Slash & SQL-wildcard safety on exact DELETE /api/cache?key=...
	t.Run("DELETE /api/cache?key is exact and safe for slashes and SQL wildcards", func(t *testing.T) {
		ts := setupCacheServer(t)

		delReq, reqErr := http.NewRequest(http.MethodDelete, ts.URL+"/api/cache?key=2%25+milk+1%2F2+gal", nil)
		require.NoError(t, reqErr)
		delResp, doErr := http.DefaultClient.Do(delReq)
		require.NoError(t, doErr)
		defer delResp.Body.Close()
		require.Equal(t, http.StatusOK, delResp.StatusCode)

		var deleted dto.CacheDeleteResponse
		require.NoError(t, json.NewDecoder(delResp.Body).Decode(&deleted))
		assert.Equal(t, int64(1), deleted.Deleted)
		assert.Equal(t, "2% milk 1/2 gal", deleted.Key)

		// Repeating the exact delete returns 404.
		delReq2, reqErr := http.NewRequest(http.MethodDelete, ts.URL+"/api/cache?key=2%25+milk+1%2F2+gal", nil)
		require.NoError(t, reqErr)
		delResp2, doErr := http.DefaultClient.Do(delReq2)
		require.NoError(t, doErr)
		defer delResp2.Body.Close()
		assert.Equal(t, http.StatusNotFound, delResp2.StatusCode)

		// "20% milk 1/2 gal" and "whole milk" remain intact in SQLite.
		listHTTPResp, getErr := http.Get(ts.URL + "/api/cache?q=milk")
		require.NoError(t, getErr)
		defer listHTTPResp.Body.Close()
		require.Equal(t, http.StatusOK, listHTTPResp.StatusCode)
		var remaining dto.CacheListResponse
		require.NoError(t, json.NewDecoder(listHTTPResp.Body).Decode(&remaining))
		keys := make([]string, 0, len(remaining.Entries))
		for _, e := range remaining.Entries {
			keys = append(keys, e.CacheKey)
		}
		assert.ElementsMatch(t, []string{"20% milk 1/2 gal", "whole milk"}, keys)
	})

	// 3. Mutually exclusive key vs pattern validation.
	t.Run("DELETE /api/cache rejects missing, combined, blank, and malformed query parameters with 400", func(t *testing.T) {
		ts := setupCacheServer(t)

		for _, path := range []string{
			"/api/cache",
			"/api/cache?key=a&pattern=b",
			"/api/cache?key=%20%20",
			"/api/cache?pattern=%20%20",
			"/api/cache?pattern=milk&key=2%",
		} {
			req, reqErr := http.NewRequest(http.MethodDelete, ts.URL+path, nil)
			require.NoError(t, reqErr)
			resp, doErr := http.DefaultClient.Do(req)
			require.NoError(t, doErr)
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "path=%s", path)
		}
	})

	// 4. Substring DELETE /api/cache?pattern=... treats SQL wildcards literally and matches case-insensitively.
	t.Run("DELETE /api/cache?pattern deletes matching rows literally and case-insensitively", func(t *testing.T) {
		ts := setupCacheServer(t)

		// Literal "2%" deletes only "2% milk 1/2 gal", leaving "20% milk 1/2 gal" and "whole milk" intact.
		pctReq, reqErr := http.NewRequest(http.MethodDelete, ts.URL+"/api/cache?pattern=2%25", nil)
		require.NoError(t, reqErr)
		pctResp, doErr := http.DefaultClient.Do(pctReq)
		require.NoError(t, doErr)
		defer pctResp.Body.Close()
		require.Equal(t, http.StatusOK, pctResp.StatusCode)
		var pctDeleted dto.CacheDeleteResponse
		require.NoError(t, json.NewDecoder(pctResp.Body).Decode(&pctDeleted))
		assert.Equal(t, int64(1), pctDeleted.Deleted)
		assert.Equal(t, "2%", pctDeleted.Pattern)

		// Case-insensitive "MILK" deletes the remaining 2 milk rows.
		req, reqErr := http.NewRequest(http.MethodDelete, ts.URL+"/api/cache?pattern=MILK", nil)
		require.NoError(t, reqErr)
		resp, doErr := http.DefaultClient.Do(req)
		require.NoError(t, doErr)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		var deleted dto.CacheDeleteResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&deleted))
		assert.Equal(t, int64(2), deleted.Deleted)
		assert.Equal(t, "MILK", deleted.Pattern)
	})

	// 5. GET /api/cache/suggest-rules returns suggestions skipping existing rules.
	t.Run("GET /api/cache/suggest-rules returns deterministic suggestions against real SQLite", func(t *testing.T) {
		ts := setupCacheServer(t)

		resp, getErr := http.Get(ts.URL + "/api/cache/suggest-rules")
		require.NoError(t, getErr)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		var suggestResp dto.CacheSuggestRulesResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&suggestResp))
		assert.Equal(t, 2, suggestResp.MinHits)
		assert.Equal(t, 25, suggestResp.Limit)
		assert.Equal(t, 1, suggestResp.Count)
		require.Len(t, suggestResp.Suggestions, 1)
		assert.Equal(t, "dog food", suggestResp.Suggestions[0].Contains)
		assert.Equal(t, "Pets", suggestResp.Suggestions[0].Category)
		assert.Equal(t, 2, suggestResp.Suggestions[0].MatchCount)
		assert.Equal(t, []string{"user", "learned"}, suggestResp.Suggestions[0].Sources)

		badResp, badErr := http.Get(ts.URL + "/api/cache/suggest-rules?min_hits=0")
		require.NoError(t, badErr)
		_ = badResp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, badResp.StatusCode)
	})

	// 6. POST /api/cache/clear enforces Content-Type and clears all entries independently.
	t.Run("POST /api/cache/clear clears SQLite cache and enforces JSON contract", func(t *testing.T) {
		ts := setupCacheServer(t)

		badReq, reqErr := http.NewRequest(http.MethodPost, ts.URL+"/api/cache/clear", strings.NewReader(`{}`))
		require.NoError(t, reqErr)
		badResp, doErr := http.DefaultClient.Do(badReq)
		require.NoError(t, doErr)
		_ = badResp.Body.Close()
		assert.Equal(t, http.StatusUnsupportedMediaType, badResp.StatusCode)

		req, reqErr := http.NewRequest(http.MethodPost, ts.URL+"/api/cache/clear", strings.NewReader(`{}`))
		require.NoError(t, reqErr)
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := http.DefaultClient.Do(req)
		require.NoError(t, doErr)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		var clearResp dto.CacheClearResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&clearResp))
		assert.Equal(t, int64(6), clearResp.Cleared)

		emptyResp, getErr := http.Get(ts.URL + "/api/cache")
		require.NoError(t, getErr)
		defer emptyResp.Body.Close()
		require.Equal(t, http.StatusOK, emptyResp.StatusCode)
		var listResp dto.CacheListResponse
		require.NoError(t, json.NewDecoder(emptyResp.Body).Decode(&listResp))
		assert.Equal(t, 0, listResp.Count)
		assert.Empty(t, listResp.Entries)
	})
}

func TestIntegration_OwnersEndpointsAndLiveSyncService(t *testing.T) {
	testenv.Isolate(t)

	newMonarchClient := func(t *testing.T) *monarch.Client {
		t.Helper()
		monarchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(string(body), "categories") {
				_, _ = w.Write([]byte(`{"data":{"categories":[{"id":"cat-1","name":"Groceries","isDisabled":false,"group":{"id":"grp-1","name":"Food","type":"expense"}}]}}`))
				return
			}
			if strings.Contains(string(body), "allTransactions") {
				_, _ = w.Write([]byte(`{"data":{"allTransactions":{"totalCount":0,"results":[]}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"myHousehold":{"id":"hh-1","name":"Shaffer Household","users":[{"id":"u-1","name":"Erick Shaffer","displayName":"Erick","email":"erick@example.com"},{"id":"u-2","name":"jane@example.com","displayName":"jane@example.com","email":"jane@example.com"}]}}}`))
		}))
		t.Cleanup(monarchSrv.Close)

		mClient, err := monarch.NewClient(&monarch.ClientOptions{
			BaseURL: monarchSrv.URL,
			Cookie:  "session_id=test",
		})
		require.NoError(t, err)
		return mClient
	}

	t.Run("config.yaml fallback visibility after DELETE /api/owners/{target}", func(t *testing.T) {
		dir := t.TempDir()
		basePath := filepath.Join(dir, "config.yaml")
		ownersPath := filepath.Join(dir, "owners.yaml")
		t.Setenv("ITEMIZE_OWNERS_FILE", ownersPath)

		require.NoError(t, os.WriteFile(basePath, []byte(`providers:
  walmart:
    owner: "Erick"
`), 0600))
		require.NoError(t, config.UpdateOwnersInFile(ownersPath, []config.OwnerUpdate{
			{Provider: "walmart", Owner: "jane@example.com"},
		}))

		loadedCfg := config.LoadOrEnv_WithPath(basePath)
		discover := func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{HasWalmart: true}, nil
		}
		ownersSvc, err := owners.NewService(loadedCfg, ownersPath, discover)
		require.NoError(t, err)

		mClient := newMonarchClient(t)
		srv := api.NewServer(
			api.DefaultConfig(),
			storage.NewMockRepository(),
			nil,
			nil,
			slog.New(slog.DiscardHandler),
			api.WithAppConfig(loadedCfg),
			api.WithTargetDiscovery(discover),
			api.WithOwnersService(ownersSvc),
			api.WithMonarchProvider(func() (*monarch.Client, error) { return mClient, nil }),
		)
		ts := httptest.NewServer(srv.Router())
		t.Cleanup(ts.Close)

		// Before DELETE: GET /api/owners reflects owners.yaml override ("jane@example.com").
		getResp, err := http.Get(ts.URL + "/api/owners")
		require.NoError(t, err)
		defer getResp.Body.Close()
		require.Equal(t, http.StatusOK, getResp.StatusCode)
		var before dto.OwnersListResponse
		require.NoError(t, json.NewDecoder(getResp.Body).Decode(&before))
		require.Len(t, before.Mappings, 1)
		assert.Equal(t, "jane@example.com", before.Mappings[0].ConfiguredOwner)
		assert.Equal(t, "u-2", before.Mappings[0].ResolvedUserID)

		// DELETE /api/owners/walmart removes the owners.yaml override and exposes base config.yaml fallback ("Erick").
		delReq, err := http.NewRequest(http.MethodDelete, ts.URL+"/api/owners/walmart", nil)
		require.NoError(t, err)
		delResp, err := http.DefaultClient.Do(delReq)
		require.NoError(t, err)
		defer delResp.Body.Close()
		require.Equal(t, http.StatusOK, delResp.StatusCode)

		var cleared dto.OwnerClearResponse
		require.NoError(t, json.NewDecoder(delResp.Body).Decode(&cleared))
		assert.True(t, cleared.Cleared)
		assert.Equal(t, "walmart", cleared.Target)
		assert.Equal(t, "Erick", cleared.EffectiveOwner)

		// GET /api/providers immediately reflects the fallback owner ("Erick").
		provResp, err := http.Get(ts.URL + "/api/providers")
		require.NoError(t, err)
		defer provResp.Body.Close()
		require.Equal(t, http.StatusOK, provResp.StatusCode)
		var provs dto.ProvidersResponse
		require.NoError(t, json.NewDecoder(provResp.Body).Decode(&provs))
		var walmartOwner string
		for _, p := range provs.Providers {
			if p.Provider == targets.ProviderWalmart {
				walmartOwner = p.Owner
			}
		}
		assert.Equal(t, "Erick", walmartOwner)
	})

	t.Run("concurrent PUT/DELETE/GET and SyncService resolution under -race", func(t *testing.T) {
		dir := t.TempDir()
		ownersPath := filepath.Join(dir, "owners.yaml")
		dbPath := filepath.Join(dir, "owners_sync.db")
		store, err := storage.NewStorage(dbPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		baseCfg := &config.Config{
			Storage: config.StorageConfig{DatabasePath: dbPath},
		}
		discover := func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{
				CostcoAccounts: []string{""},
				AmazonAccounts: []string{"wife"},
			}, nil
		}
		ownersSvc, err := owners.NewService(baseCfg, ownersPath, discover)
		require.NoError(t, err)

		// Seed costco to verify concurrent amazon:wife mutations never lose sibling keys.
		_, err = ownersSvc.Set(t.Context(), "costco", "Shared", nil)
		require.NoError(t, err)

		mClient := newMonarchClient(t)
		sharedClients := &clients.Clients{
			Monarch:     mClient,
			Categorizer: categorizer.NewCategorizerWithBackend(&integrationStubBackend{}, nil),
		}
		syncSvc := service.NewSyncService(
			baseCfg,
			sharedClients,
			store,
			slog.New(slog.DiscardHandler),
			map[string]service.ProviderFactory{
				"amazon": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
					return &multiIntegrationProvider{name: "amazon", displayName: "Amazon"}, nil
				},
			},
			service.WithTargetDiscoverer(discover),
			service.WithOwnerResolver(ownersSvc.ResolveTargetOwner),
		)

		srv := api.NewServer(
			api.DefaultConfig(),
			store,
			syncSvc,
			nil,
			slog.New(slog.DiscardHandler),
			api.WithAppConfig(baseCfg),
			api.WithTargetDiscovery(discover),
			api.WithOwnersService(ownersSvc),
			api.WithMonarchProvider(func() (*monarch.Client, error) { return mClient, nil }),
		)
		ts := httptest.NewServer(srv.Router())
		t.Cleanup(ts.Close)

		// Hammer PUT, DELETE, GET /api/owners, and SyncService owner resolution concurrently.
		var wg sync.WaitGroup
		errCh := make(chan error, 64)

		for i := range 4 {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				client := &http.Client{Timeout: 5 * time.Second}
				for j := range 8 {
					var req *http.Request
					var reqErr error
					if (worker+j)%2 == 0 {
						req, reqErr = http.NewRequest(http.MethodPut, ts.URL+"/api/owners/amazon:wife", strings.NewReader(`{"owner":"jane@example.com"}`))
						if reqErr == nil {
							req.Header.Set("Content-Type", "application/json")
						}
					} else {
						req, reqErr = http.NewRequest(http.MethodDelete, ts.URL+"/api/owners/amazon:wife", nil)
					}
					if reqErr != nil {
						errCh <- reqErr
						return
					}
					resp, doErr := client.Do(req)
					if doErr != nil {
						errCh <- doErr
						return
					}
					_ = resp.Body.Close()
					if resp.StatusCode != http.StatusOK {
						errCh <- errors.New("unexpected mutation status: " + strconv.Itoa(resp.StatusCode))
						return
					}
				}
			}(i)
		}

		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				client := &http.Client{Timeout: 5 * time.Second}
				for range 8 {
					resp, getErr := client.Get(ts.URL + "/api/owners")
					if getErr != nil {
						errCh <- getErr
						return
					}
					_ = resp.Body.Close()
					if resp.StatusCode != http.StatusOK {
						errCh <- errors.New("unexpected GET /api/owners status: " + strconv.Itoa(resp.StatusCode))
						return
					}
					if ownersSvc.ResolveTargetOwner("costco", "", true) != "Shared" {
						errCh <- errors.New("lost costco owner during concurrent updates")
						return
					}
				}
			}()
		}

		wg.Wait()
		close(errCh)
		for e := range errCh {
			require.NoError(t, e)
		}

		// Set amazon:wife via HTTP and confirm the very next POST /api/sync immediately resolves it without server restart.
		putReq, err := http.NewRequest(http.MethodPut, ts.URL+"/api/owners/amazon:wife", strings.NewReader(`{"owner":"jane@example.com"}`))
		require.NoError(t, err)
		putReq.Header.Set("Content-Type", "application/json")
		putResp, err := http.DefaultClient.Do(putReq)
		require.NoError(t, err)
		defer putResp.Body.Close()
		require.Equal(t, http.StatusOK, putResp.StatusCode)

		syncResp, err := http.Post(ts.URL+"/api/sync", "application/json", strings.NewReader(`{"provider":"amazon","account":"wife","dry_run":true}`))
		require.NoError(t, err)
		defer syncResp.Body.Close()
		require.Equal(t, http.StatusAccepted, syncResp.StatusCode)

		var startResp dto.StartSyncResponse
		require.NoError(t, json.NewDecoder(syncResp.Body).Decode(&startResp))

		var finalJob *service.SyncJob
		require.Eventually(t, func() bool {
			j, jErr := syncSvc.GetSyncJob(startResp.JobID)
			if jErr != nil {
				return false
			}
			finalJob = j
			return j.Status == service.StatusCompleted || j.Status == service.StatusFailed
		}, 5*time.Second, 10*time.Millisecond)
		require.Equal(t, service.StatusCompleted, finalJob.Status)
		require.NotNil(t, finalJob.Result)
		assert.Equal(t, "jane@example.com", finalJob.Result.FetchSummary.Owner)

		// Untouched sibling key survived all concurrent YAML rewrites.
		diskCfg, err := config.Load(ownersPath)
		require.NoError(t, err)
		assert.Equal(t, "Shared", diskCfg.ResolveOwner("costco", ""))
		assert.Equal(t, "jane@example.com", diskCfg.ResolveOwner("amazon", "wife"))
	})

	t.Run("non-loopback 0.0.0.0 rejects PUT and DELETE with 403 without modifying owners.yaml", func(t *testing.T) {
		dir := t.TempDir()
		ownersPath := filepath.Join(dir, "owners.yaml")
		require.NoError(t, config.UpdateOwnersInFile(ownersPath, []config.OwnerUpdate{
			{Provider: "walmart", Owner: "Erick"},
		}))
		ownersSvc, err := owners.NewService(&config.Config{}, ownersPath, nil)
		require.NoError(t, err)

		remoteCfg := api.Config{
			Host:                "0.0.0.0",
			Port:                8080,
			AllowInsecureRemote: true,
		}
		srv := api.NewServer(
			remoteCfg,
			storage.NewMockRepository(),
			nil,
			nil,
			slog.New(slog.DiscardHandler),
			api.WithOwnersService(ownersSvc),
		)
		ts := httptest.NewServer(srv.Router())
		t.Cleanup(ts.Close)

		putReq, err := http.NewRequest(http.MethodPut, ts.URL+"/api/owners/walmart", strings.NewReader(`{"owner":"Shared"}`))
		require.NoError(t, err)
		putReq.Header.Set("Content-Type", "application/json")
		putResp, err := http.DefaultClient.Do(putReq)
		require.NoError(t, err)
		_ = putResp.Body.Close()
		assert.Equal(t, http.StatusForbidden, putResp.StatusCode)

		delReq, err := http.NewRequest(http.MethodDelete, ts.URL+"/api/owners/walmart", nil)
		require.NoError(t, err)
		delResp, err := http.DefaultClient.Do(delReq)
		require.NoError(t, err)
		_ = delResp.Body.Close()
		assert.Equal(t, http.StatusForbidden, delResp.StatusCode)

		diskCfg, err := config.Load(ownersPath)
		require.NoError(t, err)
		assert.Equal(t, "Erick", diskCfg.ResolveOwner("walmart", ""))
	})
}
