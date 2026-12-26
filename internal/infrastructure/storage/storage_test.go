package storage

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

// =============================================================================
// Mock Repository Tests
// =============================================================================

func TestMockRepository_ImplementsInterface(t *testing.T) {
	// This test verifies the mock can be used anywhere Repository is expected
	var repo Repository = NewMockRepository()
	require.NotNil(t, repo)
}

func TestMockRepository_SaveAndGetRecord(t *testing.T) {
	mock := NewMockRepository()

	record := &ProcessingRecord{
		OrderID:   "ORDER-123",
		Provider:  "walmart",
		Status:    "success",
		ItemCount: 5,
		Items: []OrderItem{
			{Name: "Milk", TotalPrice: 3.99},
		},
	}

	err := mock.SaveRecord(record)
	require.NoError(t, err)
	assert.True(t, mock.SaveRecordCalled)
	assert.Equal(t, record, mock.LastSavedRecord)

	retrieved, err := mock.GetRecord("ORDER-123")
	require.NoError(t, err)
	assert.True(t, mock.GetRecordCalled)
	assert.Equal(t, "ORDER-123", retrieved.OrderID)
	assert.Len(t, retrieved.Items, 1)
}

func TestNewStorage_CreatesParentDirectory(t *testing.T) {
	testenv.Isolate(t)

	dbPath := filepath.Join(t.TempDir(), "nested", ".itemize", "monarch_sync.db")
	store, err := NewStorage(dbPath)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	info, err := os.Stat(filepath.Dir(dbPath))
	require.NoError(t, err)
	assert.True(t, info.IsDir())

	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))
	_, err = NewStorage(filepath.Join(blocker, "monarch_sync.db"))
	assert.Error(t, err)
}

func TestMockRepository_IsProcessed(t *testing.T) {
	mock := NewMockRepository()

	// Not processed initially
	processed, err := mock.IsProcessed("ORDER-1")
	require.NoError(t, err)
	assert.False(t, processed)

	// Add a dry-run record (should not count as processed)
	mock.AddRecord(&ProcessingRecord{
		OrderID: "ORDER-1",
		Status:  "success",
		DryRun:  true,
	})
	processed, err = mock.IsProcessed("ORDER-1")
	require.NoError(t, err)
	assert.False(t, processed)

	// Add a real success record
	mock.AddRecord(&ProcessingRecord{
		OrderID: "ORDER-2",
		Status:  "success",
		DryRun:  false,
	})
	processed, err = mock.IsProcessed("ORDER-2")
	require.NoError(t, err)
	assert.True(t, processed)

	// Injected error fails closed
	mock.IsProcessedErr = assert.AnError
	processed, err = mock.IsProcessed("ORDER-2")
	assert.ErrorIs(t, err, assert.AnError)
	assert.False(t, processed)
}

func TestMockRepository_SyncRuns(t *testing.T) {
	mock := NewMockRepository()

	runID, err := mock.StartSyncRun("costco", 14, false)
	require.NoError(t, err)
	assert.Equal(t, int64(1), runID)
	assert.True(t, mock.StartSyncRunCalled)

	err = mock.CompleteSyncRun(runID, 10, 8, 1, 1)
	require.NoError(t, err)

	run := mock.GetMockSyncRun(runID)
	require.NotNil(t, run)
	assert.True(t, run.completed)
	assert.Equal(t, 10, run.ordersFound)
	assert.Equal(t, 8, run.processed)
}

func TestMockRepository_ErrorInjection(t *testing.T) {
	mock := NewMockRepository()
	mock.SaveRecordErr = assert.AnError

	err := mock.SaveRecord(&ProcessingRecord{OrderID: "test"})
	assert.Error(t, err)
	assert.Equal(t, assert.AnError, err)
}

func TestMockRepository_Reset(t *testing.T) {
	mock := NewMockRepository()

	mock.AddRecord(&ProcessingRecord{OrderID: "ORDER-1"})
	mock.SaveRecordCalled = true
	mock.SaveRecordErr = assert.AnError
	mock.IsProcessedCalled = true
	mock.IsProcessedErr = assert.AnError

	mock.Reset()

	assert.Empty(t, mock.GetAllRecords())
	assert.False(t, mock.SaveRecordCalled)
	assert.Nil(t, mock.SaveRecordErr)
	assert.False(t, mock.IsProcessedCalled)
	assert.Nil(t, mock.IsProcessedErr)
}

// =============================================================================
// SQLite Storage Tests
// =============================================================================

func TestStorage_SaveAndGetRecord_WithItems(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Create a record with items
	record := &ProcessingRecord{
		OrderID:           "ORDER-123",
		Provider:          "walmart",
		TransactionID:     "txn-456",
		OrderDate:         time.Now().Truncate(time.Second),
		ProcessedAt:       time.Now().Truncate(time.Second),
		OrderTotal:        150.00,
		OrderSubtotal:     140.00,
		OrderTax:          10.00,
		TransactionAmount: -150.00,
		SplitCount:        2,
		Status:            "success",
		ItemCount:         3,
		MatchConfidence:   0.95,
		DryRun:            false,
		Items: []OrderItem{
			{Name: "Milk", Quantity: 2, UnitPrice: 3.99, TotalPrice: 7.98, Category: "Groceries"},
			{Name: "Bread", Quantity: 1, UnitPrice: 2.50, TotalPrice: 2.50, Category: "Groceries"},
			{Name: "Shampoo", Quantity: 1, UnitPrice: 8.99, TotalPrice: 8.99, Category: "Personal Care"},
		},
		Splits: []SplitDetail{
			{
				CategoryID:   "cat-groceries",
				CategoryName: "Groceries",
				Amount:       10.48,
				Notes:        "Milk, Bread",
				Items: []OrderItem{
					{Name: "Milk", Quantity: 2, UnitPrice: 3.99, TotalPrice: 7.98},
					{Name: "Bread", Quantity: 1, UnitPrice: 2.50, TotalPrice: 2.50},
				},
			},
			{
				CategoryID:   "cat-personal",
				CategoryName: "Personal Care",
				Amount:       8.99,
				Notes:        "Shampoo",
				Items: []OrderItem{
					{Name: "Shampoo", Quantity: 1, UnitPrice: 8.99, TotalPrice: 8.99},
				},
			},
		},
	}

	// Save the record
	err = store.SaveRecord(record)
	require.NoError(t, err)

	// Retrieve the record
	retrieved, err := store.GetRecord("ORDER-123")
	require.NoError(t, err)
	require.NotNil(t, retrieved)

	// Verify basic fields
	assert.Equal(t, "ORDER-123", retrieved.OrderID)
	assert.Equal(t, "walmart", retrieved.Provider)
	assert.Equal(t, 150.00, retrieved.OrderTotal)
	assert.Equal(t, "success", retrieved.Status)

	// Verify items were stored and retrieved
	require.Len(t, retrieved.Items, 3, "Should have 3 items")
	assert.Equal(t, "Milk", retrieved.Items[0].Name)
	assert.Equal(t, 2.0, retrieved.Items[0].Quantity)
	assert.Equal(t, 3.99, retrieved.Items[0].UnitPrice)
	assert.Equal(t, 7.98, retrieved.Items[0].TotalPrice)
	assert.Equal(t, "Groceries", retrieved.Items[0].Category)

	assert.Equal(t, "Bread", retrieved.Items[1].Name)
	assert.Equal(t, "Shampoo", retrieved.Items[2].Name)

	// Verify splits were stored and retrieved
	require.Len(t, retrieved.Splits, 2, "Should have 2 splits")
	assert.Equal(t, "cat-groceries", retrieved.Splits[0].CategoryID)
	assert.Equal(t, "Groceries", retrieved.Splits[0].CategoryName)
	assert.Equal(t, 10.48, retrieved.Splits[0].Amount)
	assert.Equal(t, "Milk, Bread", retrieved.Splits[0].Notes)
	require.Len(t, retrieved.Splits[0].Items, 2, "Groceries split should have 2 items")

	assert.Equal(t, "cat-personal", retrieved.Splits[1].CategoryID)
	assert.Equal(t, "Personal Care", retrieved.Splits[1].CategoryName)
	require.Len(t, retrieved.Splits[1].Items, 1, "Personal Care split should have 1 item")
}

func TestStorage_SaveRecord_EmptyItems(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Create a record without items (edge case)
	record := &ProcessingRecord{
		OrderID:   "ORDER-EMPTY",
		Provider:  "costco",
		OrderDate: time.Now(),
		Status:    "success",
		Items:     nil,
		Splits:    nil,
	}

	err = store.SaveRecord(record)
	require.NoError(t, err)

	retrieved, err := store.GetRecord("ORDER-EMPTY")
	require.NoError(t, err)
	require.NotNil(t, retrieved)

	// Empty slices should be handled gracefully
	assert.Empty(t, retrieved.Items)
	assert.Empty(t, retrieved.Splits)
}

func TestStorage_SaveRecord_UpdateExisting(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Save initial record without items
	record := &ProcessingRecord{
		OrderID:   "ORDER-UPDATE",
		Provider:  "walmart",
		OrderDate: time.Now(),
		Status:    "dry-run",
		Items:     nil,
	}

	err = store.SaveRecord(record)
	require.NoError(t, err)

	// Update with items (simulates re-processing with -force)
	record.Status = "success"
	record.Items = []OrderItem{
		{Name: "Updated Item", Quantity: 1, UnitPrice: 10.00, TotalPrice: 10.00},
	}

	err = store.SaveRecord(record)
	require.NoError(t, err)

	// Verify update
	retrieved, err := store.GetRecord("ORDER-UPDATE")
	require.NoError(t, err)

	assert.Equal(t, "success", retrieved.Status)
	require.Len(t, retrieved.Items, 1)
	assert.Equal(t, "Updated Item", retrieved.Items[0].Name)
}

func TestStorage_SaveRecord_DoesNotDowngradeSuccessWithFailure(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	success := &ProcessingRecord{
		OrderID:           "ORDER-SAFE",
		Provider:          "costco",
		TransactionID:     "txn-success",
		OrderDate:         time.Now().Truncate(time.Second),
		ProcessedAt:       time.Now().Truncate(time.Second),
		OrderTotal:        307.79,
		TransactionAmount: -307.79,
		SplitCount:        4,
		Status:            "success",
		RawOrderJSON:      `{"receipt":"full"}`,
		Splits: []SplitDetail{
			{CategoryID: "groceries", Amount: -127.64, Notes: "Groceries:\n- CANTALOUPE $6.99"},
		},
	}
	require.NoError(t, store.SaveRecord(success))

	failedRetry := &ProcessingRecord{
		OrderID:      "ORDER-SAFE",
		Provider:     "costco",
		OrderDate:    success.OrderDate,
		ProcessedAt:  success.ProcessedAt.Add(time.Minute),
		OrderTotal:   307.79,
		Status:       "failed",
		ErrorMessage: "no matching transaction found",
		Items:        []OrderItem{{Name: "CANTALOUPE", TotalPrice: 6.99}},
	}
	require.NoError(t, store.SaveRecord(failedRetry))

	retrieved, err := store.GetRecord("ORDER-SAFE")
	require.NoError(t, err)
	require.NotNil(t, retrieved)
	assert.Equal(t, "success", retrieved.Status)
	assert.Equal(t, "txn-success", retrieved.TransactionID)
	assert.Equal(t, -307.79, retrieved.TransactionAmount)
	assert.Equal(t, 4, retrieved.SplitCount)
	assert.Equal(t, `{"receipt":"full"}`, retrieved.RawOrderJSON)
	require.Len(t, retrieved.Splits, 1)
}

func TestStorage_SaveRecord_AppendsAttemptHistory(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	require.NoError(t, store.SaveRecord(&ProcessingRecord{
		OrderID:     "ORDER-HISTORY",
		Provider:    "costco",
		ProcessedAt: time.Now().Add(-time.Minute),
		Status:      "success",
		Splits:      []SplitDetail{{CategoryID: "groceries", Amount: -10.00}},
	}))
	require.NoError(t, store.SaveRecord(&ProcessingRecord{
		OrderID:              "ORDER-HISTORY",
		Provider:             "costco",
		ProcessedAt:          time.Now(),
		Status:               "failed",
		ErrorMessage:         "no matching transaction found",
		MatchDiagnosticsJSON: `{"closest":[{"id":"txn-1"}]}`,
	}))

	attempts, err := store.GetAttemptsByOrderID("ORDER-HISTORY")
	require.NoError(t, err)
	require.Len(t, attempts, 2)
	assert.Equal(t, "success", attempts[0].Status)
	assert.Equal(t, "failed", attempts[1].Status)
	assert.Equal(t, `{"closest":[{"id":"txn-1"}]}`, attempts[1].MatchDiagnosticsJSON)
}

func TestStorage_OrderTransactions_MultipleRowsPerOrder(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	require.NoError(t, store.ReplaceOrderTransactions("ORDER-TXNS", []OrderTransaction{
		{
			TransactionID: "txn-parent",
			Role:          "matched",
			Amount:        -307.79,
		},
		{
			TransactionID: "txn-child",
			Role:          "reconciled",
			Amount:        -127.64,
			Notes:         "Groceries:\n- CANTALOUPE $6.99",
		},
	}))

	txns, err := store.GetOrderTransactions("ORDER-TXNS")
	require.NoError(t, err)
	require.Len(t, txns, 2)
	assert.Equal(t, "txn-parent", txns[0].TransactionID)
	assert.Equal(t, "matched", txns[0].Role)
	assert.Equal(t, "txn-child", txns[1].TransactionID)
	assert.Equal(t, "reconciled", txns[1].Role)
	assert.Contains(t, txns[1].Notes, "CANTALOUPE")
}

func TestStorage_ProviderFetchLog_RoundTrip(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	runID, err := store.StartSyncRun("Costco", 14, false)
	require.NoError(t, err)

	fetch := &ProviderFetchLog{
		RunID:        runID,
		Provider:     "Costco",
		FetchType:    "orders",
		RequestJSON:  `{"lookback_days":14}`,
		ResponseJSON: `[{"id":"receipt-1"}]`,
		OrderCount:   1,
		DurationMs:   250,
	}
	require.NoError(t, store.LogProviderFetch(fetch))

	rows, err := store.db.Query(
		`SELECT provider, fetch_type, response_json, order_count, duration_ms
		 FROM provider_fetches WHERE run_id = ? ORDER BY id ASC`,
		runID,
	)
	require.NoError(t, err)
	defer rows.Close()

	var logs []ProviderFetchLog
	for rows.Next() {
		var entry ProviderFetchLog
		require.NoError(t, rows.Scan(&entry.Provider, &entry.FetchType, &entry.ResponseJSON, &entry.OrderCount, &entry.DurationMs))
		logs = append(logs, entry)
	}
	require.NoError(t, rows.Err())
	require.Len(t, logs, 1)
	assert.Equal(t, "Costco", logs[0].Provider)
	assert.Equal(t, "orders", logs[0].FetchType)
	assert.Equal(t, `[{"id":"receipt-1"}]`, logs[0].ResponseJSON)
	assert.Equal(t, 1, logs[0].OrderCount)
	assert.Equal(t, int64(250), logs[0].DurationMs)
}

func TestStorage_IsProcessed(t *testing.T) {
	testenv.Isolate(t)
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Not processed initially
	processed, err := store.IsProcessed("ORDER-NEW")
	require.NoError(t, err)
	assert.False(t, processed)

	// Save a dry-run record (should not count as processed)
	record := &ProcessingRecord{
		OrderID:   "ORDER-DRYRUN",
		Provider:  "walmart",
		OrderDate: time.Now(),
		Status:    "dry-run",
		DryRun:    true,
	}
	err = store.SaveRecord(record)
	require.NoError(t, err)

	processed, err = store.IsProcessed("ORDER-DRYRUN")
	require.NoError(t, err)
	assert.False(t, processed, "Dry-run should not count as processed")

	// Save a success record
	record = &ProcessingRecord{
		OrderID:   "ORDER-SUCCESS",
		Provider:  "walmart",
		OrderDate: time.Now(),
		Status:    "success",
		DryRun:    false,
	}
	err = store.SaveRecord(record)
	require.NoError(t, err)

	processed, err = store.IsProcessed("ORDER-SUCCESS")
	require.NoError(t, err)
	assert.True(t, processed, "Success should count as processed")

	// Closed database must surface the SQL error instead of returning (false, nil)
	require.NoError(t, store.Close())
	processed, err = store.IsProcessed("ORDER-SUCCESS")
	assert.Error(t, err, "closed DB must return error from IsProcessed")
	assert.False(t, processed)
}

func TestStorage_SaveRecord_AllowsSuccessToBecomeProvisional(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	require.NoError(t, store.SaveRecord(&ProcessingRecord{
		OrderID:       "ORDER-LEGACY-PENDING",
		Provider:      "amazon",
		TransactionID: "pending-txn",
		OrderDate:     time.Now(),
		ProcessedAt:   time.Now(),
		Status:        "success",
	}))
	processed, err := store.IsProcessed("ORDER-LEGACY-PENDING")
	require.NoError(t, err)
	require.True(t, processed)

	require.NoError(t, store.SaveRecord(&ProcessingRecord{
		OrderID:       "ORDER-LEGACY-PENDING",
		Provider:      "amazon",
		TransactionID: "pending-txn",
		OrderDate:     time.Now(),
		ProcessedAt:   time.Now(),
		Status:        "provisional",
	}))

	record, err := store.GetRecord("ORDER-LEGACY-PENDING")
	require.NoError(t, err)
	require.NotNil(t, record)
	assert.Equal(t, "provisional", record.Status)
	processed, err = store.IsProcessed("ORDER-LEGACY-PENDING")
	require.NoError(t, err)
	assert.False(t, processed)
}

// =============================================================================
// API Query Method Tests
// =============================================================================

func TestStorage_ListOrders(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Setup: Create several records
	now := time.Now()
	records := []*ProcessingRecord{
		{OrderID: "ORDER-1", Provider: "walmart", Status: "success", OrderTotal: 100.00, OrderDate: now.AddDate(0, 0, -1), ProcessedAt: now},
		{OrderID: "ORDER-2", Provider: "costco", Status: "success", OrderTotal: 200.00, OrderDate: now.AddDate(0, 0, -2), ProcessedAt: now.Add(-time.Hour)},
		{OrderID: "ORDER-3", Provider: "walmart", Status: "failed", OrderTotal: 50.00, OrderDate: now.AddDate(0, 0, -3), ProcessedAt: now.Add(-2 * time.Hour)},
		{OrderID: "ORDER-4", Provider: "amazon", Status: "success", OrderTotal: 75.00, OrderDate: now.AddDate(0, 0, -4), ProcessedAt: now.Add(-3 * time.Hour)},
	}

	for _, r := range records {
		err := store.SaveRecord(r)
		require.NoError(t, err)
	}

	t.Run("list all orders", func(t *testing.T) {
		result, err := store.ListOrders(OrderFilters{})
		require.NoError(t, err)
		assert.Equal(t, 4, result.TotalCount)
		assert.Len(t, result.Orders, 4)
	})

	t.Run("filter by provider", func(t *testing.T) {
		result, err := store.ListOrders(OrderFilters{Provider: "walmart"})
		require.NoError(t, err)
		assert.Equal(t, 2, result.TotalCount)
		for _, order := range result.Orders {
			assert.Equal(t, "walmart", order.Provider)
		}
	})

	t.Run("filter by status", func(t *testing.T) {
		result, err := store.ListOrders(OrderFilters{Status: "success"})
		require.NoError(t, err)
		assert.Equal(t, 3, result.TotalCount)
		for _, order := range result.Orders {
			assert.Equal(t, "success", order.Status)
		}
	})

	t.Run("pagination", func(t *testing.T) {
		result, err := store.ListOrders(OrderFilters{Limit: 2, Offset: 0})
		require.NoError(t, err)
		assert.Equal(t, 4, result.TotalCount)
		assert.Len(t, result.Orders, 2)
		assert.Equal(t, 2, result.Limit)
		assert.Equal(t, 0, result.Offset)

		// Get second page
		result2, err := store.ListOrders(OrderFilters{Limit: 2, Offset: 2})
		require.NoError(t, err)
		assert.Len(t, result2.Orders, 2)
		assert.Equal(t, 2, result2.Offset)
	})

	t.Run("combined filters", func(t *testing.T) {
		result, err := store.ListOrders(OrderFilters{
			Provider: "walmart",
			Status:   "success",
		})
		require.NoError(t, err)
		assert.Equal(t, 1, result.TotalCount)
		assert.Equal(t, "ORDER-1", result.Orders[0].OrderID)
	})

	t.Run("clamps negative offset", func(t *testing.T) {
		result, err := store.ListOrders(OrderFilters{Limit: -5, Offset: -5})
		require.NoError(t, err)
		assert.Equal(t, 50, result.Limit)
		assert.Equal(t, 0, result.Offset)
	})
}

func TestStorage_SearchItems(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Setup: Create records with items
	record1 := &ProcessingRecord{
		OrderID:   "ORDER-1",
		Provider:  "walmart",
		OrderDate: time.Now(),
		Status:    "success",
		Items: []OrderItem{
			{Name: "Organic Milk", TotalPrice: 5.99, Category: "Groceries"},
			{Name: "Whole Wheat Bread", TotalPrice: 3.49, Category: "Groceries"},
		},
	}
	record2 := &ProcessingRecord{
		OrderID:   "ORDER-2",
		Provider:  "costco",
		OrderDate: time.Now().AddDate(0, 0, -1),
		Status:    "success",
		Items: []OrderItem{
			{Name: "Almond Milk", TotalPrice: 4.99, Category: "Groceries"},
			{Name: "Shampoo", TotalPrice: 8.99, Category: "Personal Care"},
		},
	}

	err = store.SaveRecord(record1)
	require.NoError(t, err)
	err = store.SaveRecord(record2)
	require.NoError(t, err)

	t.Run("search for milk", func(t *testing.T) {
		results, err := store.SearchItems("milk", 10)
		require.NoError(t, err)
		assert.Len(t, results, 2)

		// Check that both milk items are found
		names := make([]string, len(results))
		for i, r := range results {
			names[i] = r.ItemName
		}
		assert.Contains(t, names, "Organic Milk")
		assert.Contains(t, names, "Almond Milk")
	})

	t.Run("case insensitive search", func(t *testing.T) {
		results, err := store.SearchItems("BREAD", 10)
		require.NoError(t, err)
		assert.Len(t, results, 1)
		assert.Equal(t, "Whole Wheat Bread", results[0].ItemName)
	})

	t.Run("search with limit", func(t *testing.T) {
		results, err := store.SearchItems("milk", 1)
		require.NoError(t, err)
		assert.Len(t, results, 1)
	})

	t.Run("no matches", func(t *testing.T) {
		results, err := store.SearchItems("nonexistent", 10)
		require.NoError(t, err)
		assert.Empty(t, results)
	})

	t.Run("result contains order info", func(t *testing.T) {
		results, err := store.SearchItems("shampoo", 10)
		require.NoError(t, err)
		require.Len(t, results, 1)

		result := results[0]
		assert.Equal(t, "ORDER-2", result.OrderID)
		assert.Equal(t, "costco", result.Provider)
		assert.Equal(t, "Shampoo", result.ItemName)
		assert.Equal(t, 8.99, result.ItemPrice)
		assert.Equal(t, "Personal Care", result.Category)
	})
}

func TestStorage_ListSyncRuns(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Create several sync runs
	runID1, err := store.StartSyncRun("walmart", 14, false)
	require.NoError(t, err)

	runID2, err := store.StartSyncRun("costco", 7, true)
	require.NoError(t, err)

	// Complete the first run (no errors = "completed" status)
	err = store.CompleteSyncRun(runID1, 10, 9, 1, 0)
	require.NoError(t, err)

	t.Run("list all runs", func(t *testing.T) {
		res, err := store.ListSyncRuns(SyncRunFilters{Limit: 10})
		require.NoError(t, err)
		assert.Equal(t, 2, res.TotalCount)
		assert.Equal(t, 10, res.Limit)
		assert.Equal(t, 0, res.Offset)
		assert.Len(t, res.Runs, 2)
	})

	t.Run("runs contain expected data", func(t *testing.T) {
		res, err := store.ListSyncRuns(SyncRunFilters{Limit: 10})
		require.NoError(t, err)

		// Find the completed walmart run
		var walmartRun *SyncRun
		for i := range res.Runs {
			if res.Runs[i].Provider == "walmart" {
				walmartRun = &res.Runs[i]
				break
			}
		}
		require.NotNil(t, walmartRun)
		assert.Equal(t, runID1, walmartRun.ID)
		assert.Equal(t, 14, walmartRun.LookbackDays)
		assert.False(t, walmartRun.DryRun)
		assert.Equal(t, "completed", walmartRun.Status) // No errors = "completed"
		assert.Equal(t, 10, walmartRun.OrdersFound)
		assert.Equal(t, 9, walmartRun.OrdersProcessed)
	})

	t.Run("list with limit and bounds clamping", func(t *testing.T) {
		res, err := store.ListSyncRuns(SyncRunFilters{Limit: 1})
		require.NoError(t, err)
		assert.Equal(t, 2, res.TotalCount)
		assert.Equal(t, 1, res.Limit)
		assert.Len(t, res.Runs, 1)

		resDefault, err := store.ListSyncRuns(SyncRunFilters{Limit: -5, Offset: -10})
		require.NoError(t, err)
		assert.Equal(t, 20, resDefault.Limit)
		assert.Equal(t, 0, resDefault.Offset)

		resClamped, err := store.ListSyncRuns(SyncRunFilters{Limit: 500})
		require.NoError(t, err)
		assert.Equal(t, 100, resClamped.Limit)
	})

	t.Run("running status for incomplete run", func(t *testing.T) {
		res, err := store.ListSyncRuns(SyncRunFilters{Limit: 10})
		require.NoError(t, err)

		var costcoRun *SyncRun
		for i := range res.Runs {
			if res.Runs[i].Provider == "costco" {
				costcoRun = &res.Runs[i]
				break
			}
		}
		require.NotNil(t, costcoRun)
		assert.Equal(t, runID2, costcoRun.ID)
		assert.Equal(t, "running", costcoRun.Status)
		assert.True(t, costcoRun.DryRun)
	})

	t.Run("filters by normalized provider and dry_run with deterministic same-second pagination", func(t *testing.T) {
		// Insert same-second rows across providers and dry_run states.
		hdLive1, err := store.StartSyncRun("Home Depot", 14, false)
		require.NoError(t, err)
		hdDry, err := store.StartSyncRun("Home Depot", 14, true)
		require.NoError(t, err)
		hdLive2, err := store.StartSyncRun("Home Depot", 7, false)
		require.NoError(t, err)

		sameTS := "2026-12-14 10:00:00"
		_, err = store.DB().Exec(`UPDATE sync_runs SET started_at = ? WHERE id IN (?, ?, ?)`, sameTS, hdLive1, hdDry, hdLive2)
		require.NoError(t, err)

		liveOnly := false
		page1, err := store.ListSyncRuns(SyncRunFilters{
			Provider: "homedepot",
			DryRun:   &liveOnly,
			Limit:    1,
			Offset:   0,
		})
		require.NoError(t, err)
		assert.Equal(t, 2, page1.TotalCount)
		require.Len(t, page1.Runs, 1)
		assert.Equal(t, hdLive2, page1.Runs[0].ID)

		page2, err := store.ListSyncRuns(SyncRunFilters{
			Provider: "  HOME DEPOT ",
			DryRun:   &liveOnly,
			Limit:    1,
			Offset:   1,
		})
		require.NoError(t, err)
		assert.Equal(t, 2, page2.TotalCount)
		require.Len(t, page2.Runs, 1)
		assert.Equal(t, hdLive1, page2.Runs[0].ID)

		dryOnly := true
		dryRes, err := store.ListSyncRuns(SyncRunFilters{
			Provider: "homedepot",
			DryRun:   &dryOnly,
			Limit:    10,
		})
		require.NoError(t, err)
		assert.Equal(t, 1, dryRes.TotalCount)
		require.Len(t, dryRes.Runs, 1)
		assert.Equal(t, hdDry, dryRes.Runs[0].ID)

		pastEnd, err := store.ListSyncRuns(SyncRunFilters{
			Provider: "homedepot",
			DryRun:   &liveOnly,
			Limit:    1,
			Offset:   5,
		})
		require.NoError(t, err)
		assert.Equal(t, 2, pastEnd.TotalCount)
		assert.Empty(t, pastEnd.Runs)
		assert.NotNil(t, pastEnd.Runs)
	})
}

func TestMockRepository_ListSyncRuns_Parity(t *testing.T) {
	repo := NewMockRepository()
	hd1, err := repo.StartSyncRun("Home Depot", 14, false)
	require.NoError(t, err)
	require.NoError(t, repo.CompleteSyncRun(hd1, 4, 3, 1, 0))

	hdDry, err := repo.StartSyncRun("Home Depot", 14, true)
	require.NoError(t, err)
	hd2, err := repo.StartSyncRun("Home Depot", 7, false)
	require.NoError(t, err)
	_, err = repo.StartSyncRun("Walmart", 14, false)
	require.NoError(t, err)

	// Force identical startedAt to test id DESC tie-breaking.
	for _, id := range []int64{hd1, hdDry, hd2} {
		repo.syncRuns[id].startedAt = "2026-12-14T10:00:00Z"
	}

	got1, err := repo.GetSyncRun(hd1)
	require.NoError(t, err)
	require.NotNil(t, got1)
	assert.Equal(t, "2026-12-14T10:00:00Z", got1.StartedAt)
	assert.NotEmpty(t, got1.CompletedAt)

	live := false
	p1, err := repo.ListSyncRuns(SyncRunFilters{Provider: "homedepot", DryRun: &live, Limit: 1, Offset: 0})
	require.NoError(t, err)
	assert.Equal(t, 2, p1.TotalCount)
	require.Len(t, p1.Runs, 1)
	assert.Equal(t, hd2, p1.Runs[0].ID)

	p2, err := repo.ListSyncRuns(SyncRunFilters{Provider: "homedepot", DryRun: &live, Limit: 1, Offset: 1})
	require.NoError(t, err)
	assert.Equal(t, 2, p2.TotalCount)
	require.Len(t, p2.Runs, 1)
	assert.Equal(t, hd1, p2.Runs[0].ID)

	clamped, err := repo.ListSyncRuns(SyncRunFilters{Limit: 999, Offset: -3})
	require.NoError(t, err)
	assert.Equal(t, 100, clamped.Limit)
	assert.Equal(t, 0, clamped.Offset)

	emptyPage, err := repo.ListSyncRuns(SyncRunFilters{Limit: 10, Offset: 50})
	require.NoError(t, err)
	assert.Equal(t, 4, emptyPage.TotalCount)
	assert.Empty(t, emptyPage.Runs)
	assert.NotNil(t, emptyPage.Runs)
}

func TestStorage_GetSyncRun(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Create a sync run
	runID, err := store.StartSyncRun("walmart", 14, false)
	require.NoError(t, err)
	err = store.CompleteSyncRun(runID, 5, 4, 1, 0)
	require.NoError(t, err)

	t.Run("get existing run", func(t *testing.T) {
		run, err := store.GetSyncRun(runID)
		require.NoError(t, err)
		require.NotNil(t, run)
		assert.Equal(t, runID, run.ID)
		assert.Equal(t, "walmart", run.Provider)
		assert.Equal(t, 14, run.LookbackDays)
		assert.Equal(t, 5, run.OrdersFound)
		assert.Equal(t, 4, run.OrdersProcessed)
		assert.Equal(t, 1, run.OrdersSkipped)
		assert.Equal(t, 0, run.OrdersErrored)
		assert.Equal(t, "completed", run.Status)
	})

	t.Run("get non-existent run returns nil", func(t *testing.T) {
		run, err := store.GetSyncRun(9999)
		require.NoError(t, err)
		assert.Nil(t, run)
	})
}

// =============================================================================
// Mock Repository API Query Tests
// =============================================================================

func TestMockRepository_ListOrders(t *testing.T) {
	mock := NewMockRepository()

	mock.AddRecord(&ProcessingRecord{OrderID: "ORDER-1", Provider: "walmart", Status: "success"})
	mock.AddRecord(&ProcessingRecord{OrderID: "ORDER-2", Provider: "costco", Status: "success"})
	mock.AddRecord(&ProcessingRecord{OrderID: "ORDER-3", Provider: "walmart", Status: "failed"})

	t.Run("list all", func(t *testing.T) {
		result, err := mock.ListOrders(OrderFilters{})
		require.NoError(t, err)
		assert.Equal(t, 3, result.TotalCount)
	})

	t.Run("filter by provider", func(t *testing.T) {
		result, err := mock.ListOrders(OrderFilters{Provider: "walmart"})
		require.NoError(t, err)
		assert.Equal(t, 2, result.TotalCount)
	})

	t.Run("filter by status", func(t *testing.T) {
		result, err := mock.ListOrders(OrderFilters{Status: "success"})
		require.NoError(t, err)
		assert.Equal(t, 2, result.TotalCount)
	})
}

func TestMockRepository_SearchItems(t *testing.T) {
	mock := NewMockRepository()

	mock.AddRecord(&ProcessingRecord{
		OrderID:   "ORDER-1",
		Provider:  "walmart",
		OrderDate: time.Now(),
		Items: []OrderItem{
			{Name: "Milk", TotalPrice: 5.99, Category: "Groceries"},
			{Name: "Bread", TotalPrice: 2.99, Category: "Groceries"},
		},
	})

	t.Run("find item", func(t *testing.T) {
		results, err := mock.SearchItems("Milk", 10)
		require.NoError(t, err)
		assert.Len(t, results, 1)
		assert.Equal(t, "Milk", results[0].ItemName)
	})

	t.Run("case insensitive", func(t *testing.T) {
		results, err := mock.SearchItems("milk", 10)
		require.NoError(t, err)
		assert.Len(t, results, 1)
	})
}

func TestMockRepository_GetSyncRun(t *testing.T) {
	mock := NewMockRepository()

	runID, err := mock.StartSyncRun("walmart", 14, false)
	require.NoError(t, err)

	err = mock.CompleteSyncRun(runID, 10, 8, 1, 1)
	require.NoError(t, err)

	run, err := mock.GetSyncRun(runID)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Equal(t, "walmart", run.Provider)
	assert.Equal(t, "completed", run.Status)
	assert.Equal(t, 10, run.OrdersFound)
}

// =============================================================================
// NULL Value Handling Tests
// =============================================================================
// These tests verify that records with NULL values in the database are handled
// correctly. This is critical because:
// 1. Legacy records may have NULL values from before we backfilled defaults
// 2. Some fields are intentionally nullable (error_message, transaction_id)
// 3. Go's sql.Scan fails if you scan NULL into a string without sql.NullString

func TestStorage_GetRecord_WithNullValues(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Insert a record with intentional NULL values directly via SQL
	// This simulates legacy data or records where fields are genuinely NULL
	_, err = store.db.Exec(`
		INSERT INTO processing_records (
			order_id, provider, transaction_id, order_date, processed_at,
			order_total, order_subtotal, order_tax, order_tip, transaction_amount,
			split_count, status, error_message, item_count, match_confidence,
			dry_run, items_json, splits_json, multi_delivery_data
		) VALUES (
			'ORDER-NULL-TEST', 'walmart', NULL, datetime('now'), datetime('now'),
			100.00, 90.00, 10.00, 0, -100.00,
			2, 'success', NULL, 5, 0.95,
			0, NULL, NULL, NULL
		)
	`)
	require.NoError(t, err)

	// GetRecord should handle NULLs gracefully
	record, err := store.GetRecord("ORDER-NULL-TEST")
	require.NoError(t, err)
	require.NotNil(t, record)

	assert.Equal(t, "ORDER-NULL-TEST", record.OrderID)
	assert.Equal(t, "walmart", record.Provider)
	assert.Equal(t, "", record.TransactionID, "NULL transaction_id should become empty string")
	assert.Equal(t, "", record.ErrorMessage, "NULL error_message should become empty string")
	assert.Empty(t, record.Items, "NULL items_json should result in empty slice")
	assert.Empty(t, record.Splits, "NULL splits_json should result in empty slice")
	assert.Equal(t, "", record.MultiDeliveryData, "NULL multi_delivery_data should become empty string")
}

func TestStorage_ListOrders_WithNullValues(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Insert records with various NULL combinations for intentionally nullable fields
	// Note: numeric fields must have values (migration backfills these in real data)
	// Only string fields like transaction_id, error_message, items_json can be NULL
	records := []struct {
		orderID       string
		transactionID interface{} // can be string or nil
		errorMessage  interface{}
		itemsJSON     interface{}
	}{
		{"ORDER-1", "txn-123", nil, `[{"name":"Item1","total_price":10.00}]`},
		{"ORDER-2", nil, "Some error", nil},
		{"ORDER-3", nil, nil, nil},
	}

	for _, r := range records {
		_, err := store.db.Exec(`
			INSERT INTO processing_records (
				order_id, provider, transaction_id, order_date, processed_at,
				order_total, order_subtotal, order_tax, order_tip, transaction_amount,
				split_count, status, error_message, item_count, match_confidence,
				dry_run, items_json, splits_json
			) VALUES (?, 'walmart', ?, datetime('now'), datetime('now'),
				50.00, 45.00, 5.00, 0, -50.00,
				0, 'success', ?, 0, 0.0,
				0, ?, '[]')
		`, r.orderID, r.transactionID, r.errorMessage, r.itemsJSON)
		require.NoError(t, err)
	}

	// ListOrders should handle all records without error
	result, err := store.ListOrders(OrderFilters{})
	require.NoError(t, err)
	assert.Equal(t, 3, result.TotalCount)

	// Find and verify each record
	orderMap := make(map[string]*ProcessingRecord)
	for _, order := range result.Orders {
		orderMap[order.OrderID] = order
	}

	// ORDER-1: has transaction_id and items, no error
	order1 := orderMap["ORDER-1"]
	require.NotNil(t, order1)
	assert.Equal(t, "txn-123", order1.TransactionID)
	assert.Equal(t, "", order1.ErrorMessage)
	assert.Len(t, order1.Items, 1)

	// ORDER-2: has error, no transaction_id or items
	order2 := orderMap["ORDER-2"]
	require.NotNil(t, order2)
	assert.Equal(t, "", order2.TransactionID)
	assert.Equal(t, "Some error", order2.ErrorMessage)
	assert.Empty(t, order2.Items)

	// ORDER-3: all nullable string fields are NULL
	order3 := orderMap["ORDER-3"]
	require.NotNil(t, order3)
	assert.Equal(t, "", order3.TransactionID)
	assert.Equal(t, "", order3.ErrorMessage)
	assert.Empty(t, order3.Items)
}

func TestStorage_SearchItems_WithNullItemsJSON(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Insert a record with NULL items_json
	_, err = store.db.Exec(`
		INSERT INTO processing_records (
			order_id, provider, order_date, status, items_json
		) VALUES ('ORDER-NULL-ITEMS', 'walmart', datetime('now'), 'success', NULL)
	`)
	require.NoError(t, err)

	// Insert a record with valid items
	_, err = store.db.Exec(`
		INSERT INTO processing_records (
			order_id, provider, order_date, status, items_json
		) VALUES ('ORDER-WITH-ITEMS', 'walmart', datetime('now'), 'success',
			'[{"name":"Searchable Item","total_price":10.00}]')
	`)
	require.NoError(t, err)

	// SearchItems should skip NULL items_json and not error
	results, err := store.SearchItems("Searchable", 10)
	require.NoError(t, err)
	assert.Len(t, results, 1)
	assert.Equal(t, "Searchable Item", results[0].ItemName)
}

func TestStorage_SearchItems_AdversarialJSONAndWildcards(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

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
		_, err = store.db.Exec(`
			INSERT INTO processing_records (order_id, provider, order_date, status, items_json)
			VALUES (?, 'walmart', '2026-12-13', 'success', ?)
		`, row.orderID, row.itemsJSON)
		require.NoError(t, err)
	}

	t.Run("survives adversarial items_json and defaults missing price to 0", func(t *testing.T) {
		results, err := store.SearchItems("milk", 10)
		require.NoError(t, err)
		require.Len(t, results, 2)

		byName := make(map[string]ItemSearchResult, len(results))
		for _, r := range results {
			byName[r.ItemName] = r
		}
		assert.Contains(t, byName, "2% Milk")
		assert.Contains(t, byName, "No Price Milk")
		assert.Equal(t, 0.0, byName["No Price Milk"].ItemPrice)
	})

	t.Run("escapes SQLite LIKE metacharacters", func(t *testing.T) {
		pct, err := store.SearchItems("%", 10)
		require.NoError(t, err)
		require.Len(t, pct, 1)
		assert.Equal(t, "2% Milk", pct[0].ItemName)

		underscore, err := store.SearchItems("_", 10)
		require.NoError(t, err)
		require.Len(t, underscore, 1)
		assert.Equal(t, `Juice_Box\Pack`, underscore[0].ItemName)

		backslash, err := store.SearchItems(`\`, 10)
		require.NoError(t, err)
		require.Len(t, backslash, 1)
		assert.Equal(t, `Juice_Box\Pack`, backslash[0].ItemName)
	})

	t.Run("whitespace query returns empty slice without error", func(t *testing.T) {
		results, err := store.SearchItems("   ", 10)
		require.NoError(t, err)
		assert.Empty(t, results)
	})

	t.Run("persists and searches item SKU alongside legacy rows without SKU", func(t *testing.T) {
		rec := &ProcessingRecord{
			OrderID:    "SKU-ORDER-1",
			Provider:   "amazon",
			OrderDate:  time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC),
			OrderTotal: 29.99,
			Status:     "success",
			Items: []OrderItem{
				{Name: "USB-C Cable", Quantity: 1, UnitPrice: 19.99, TotalPrice: 19.99, SKU: "B0EXAMPLE1", Category: "Electronics"},
				{Name: "Legacy Item", Quantity: 1, UnitPrice: 10.00, TotalPrice: 10.00, Category: "Household"},
			},
			Splits: []SplitDetail{
				{
					CategoryID:   "cat-elec",
					CategoryName: "Electronics",
					Amount:       -19.99,
					Items:        []OrderItem{{Name: "USB-C Cable", Quantity: 1, UnitPrice: 19.99, TotalPrice: 19.99, SKU: "B0EXAMPLE1"}},
				},
			},
		}
		require.NoError(t, store.SaveRecord(rec))

		loaded, err := store.GetRecord("SKU-ORDER-1")
		require.NoError(t, err)
		require.NotNil(t, loaded)
		require.Len(t, loaded.Items, 2)
		assert.Equal(t, "B0EXAMPLE1", loaded.Items[0].SKU)
		assert.Empty(t, loaded.Items[1].SKU)
		require.Len(t, loaded.Splits, 1)
		require.Len(t, loaded.Splits[0].Items, 1)
		assert.Equal(t, "B0EXAMPLE1", loaded.Splits[0].Items[0].SKU)

		bySKU, err := store.SearchItems("b0example1", 10)
		require.NoError(t, err)
		require.Len(t, bySKU, 1)
		assert.Equal(t, "SKU-ORDER-1", bySKU[0].OrderID)
		assert.Equal(t, "USB-C Cable", bySKU[0].ItemName)
		assert.Equal(t, "B0EXAMPLE1", bySKU[0].SKU)
	})
}

func TestMockRepository_SearchItems_WhitespaceQuery(t *testing.T) {
	mock := NewMockRepository()
	mock.AddRecord(&ProcessingRecord{
		OrderID: "ORDER-SPACE",
		Items: []OrderItem{
			{Name: "Item   With   Spaces", TotalPrice: 1.00},
		},
	})

	results, err := mock.SearchItems("   ", 10)
	require.NoError(t, err)
	assert.Empty(t, results)
}

func TestStorage_GetRecord_NonExistent(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Should return nil, nil for non-existent record
	record, err := store.GetRecord("DOES-NOT-EXIST")
	require.NoError(t, err)
	assert.Nil(t, record)
}

// =============================================================================
// Audit Trail Column Tests (Migration 8)
// =============================================================================
// These tests verify the audit trail columns added for debugging and reconstruction

func TestStorage_SaveRecord_AuditColumns(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Create a record with all audit trail fields populated
	record := &ProcessingRecord{
		OrderID:       "ORDER-AUDIT-TEST",
		Provider:      "walmart",
		OrderDate:     time.Now(),
		Status:        "success",
		MonarchNotes:  "Groceries:\n- Milk $5.99\n- Bread $3.49",
		CategoryID:    "cat-123-groceries",
		CategoryName:  "Groceries",
		OrderFeesJSON: `{"delivery_fee":5.99,"service_fee":2.00}`,
		RawOrderJSON:  `{"orderId":"walmart-123","total":50.00,"items":[{"name":"Milk"}]}`,
	}

	err = store.SaveRecord(record)
	require.NoError(t, err)

	// Retrieve and verify all audit fields are preserved
	retrieved, err := store.GetRecord("ORDER-AUDIT-TEST")
	require.NoError(t, err)
	require.NotNil(t, retrieved)

	assert.Equal(t, "Groceries:\n- Milk $5.99\n- Bread $3.49", retrieved.MonarchNotes)
	assert.Equal(t, "cat-123-groceries", retrieved.CategoryID)
	assert.Equal(t, "Groceries", retrieved.CategoryName)
	assert.Equal(t, `{"delivery_fee":5.99,"service_fee":2.00}`, retrieved.OrderFeesJSON)
	assert.Equal(t, `{"orderId":"walmart-123","total":50.00,"items":[{"name":"Milk"}]}`, retrieved.RawOrderJSON)
}

func TestStorage_SaveRecord_AuditColumns_NullableFields(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Create a record without audit trail fields (should allow NULL)
	record := &ProcessingRecord{
		OrderID:   "ORDER-NO-AUDIT",
		Provider:  "costco",
		OrderDate: time.Now(),
		Status:    "success",
		// All audit fields left empty/nil
	}

	err = store.SaveRecord(record)
	require.NoError(t, err)

	// Verify retrieval works with NULL audit fields
	retrieved, err := store.GetRecord("ORDER-NO-AUDIT")
	require.NoError(t, err)
	require.NotNil(t, retrieved)

	assert.Equal(t, "", retrieved.MonarchNotes)
	assert.Equal(t, "", retrieved.CategoryID)
	assert.Equal(t, "", retrieved.CategoryName)
	assert.Equal(t, "", retrieved.OrderFeesJSON)
	assert.Equal(t, "", retrieved.RawOrderJSON)
}

func TestStorage_ListOrders_AuditColumns(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Create records with different audit data
	records := []*ProcessingRecord{
		{
			OrderID:      "ORDER-1",
			Provider:     "walmart",
			OrderDate:    time.Now(),
			Status:       "success",
			CategoryID:   "cat-groceries",
			CategoryName: "Groceries",
			MonarchNotes: "Groceries: items",
		},
		{
			OrderID:      "ORDER-2",
			Provider:     "costco",
			OrderDate:    time.Now().AddDate(0, 0, -1),
			Status:       "success",
			CategoryID:   "cat-electronics",
			CategoryName: "Electronics",
			MonarchNotes: "Electronics: gadgets",
		},
	}

	for _, r := range records {
		err := store.SaveRecord(r)
		require.NoError(t, err)
	}

	// Verify ListOrders returns audit data
	result, err := store.ListOrders(OrderFilters{})
	require.NoError(t, err)
	assert.Equal(t, 2, result.TotalCount)

	// Create map for easy lookup
	orderMap := make(map[string]*ProcessingRecord)
	for _, order := range result.Orders {
		orderMap[order.OrderID] = order
	}

	// Verify audit fields are returned in list
	assert.Equal(t, "cat-groceries", orderMap["ORDER-1"].CategoryID)
	assert.Equal(t, "Groceries", orderMap["ORDER-1"].CategoryName)
	assert.Equal(t, "Groceries: items", orderMap["ORDER-1"].MonarchNotes)

	assert.Equal(t, "cat-electronics", orderMap["ORDER-2"].CategoryID)
	assert.Equal(t, "Electronics", orderMap["ORDER-2"].CategoryName)
}

func TestStorage_AuditColumns_UpdateExisting(t *testing.T) {
	tmpDB := createTempDB(t)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Save initial record without audit data (e.g., dry-run)
	record := &ProcessingRecord{
		OrderID:   "ORDER-UPDATE-AUDIT",
		Provider:  "walmart",
		OrderDate: time.Now(),
		Status:    "dry-run",
	}

	err = store.SaveRecord(record)
	require.NoError(t, err)

	// Update with audit data (e.g., real run)
	record.Status = "success"
	record.CategoryID = "cat-personal-care"
	record.CategoryName = "Personal Care"
	record.MonarchNotes = "Personal Care:\n- Shampoo $8.99"
	record.RawOrderJSON = `{"orderId":"walmart-456"}`

	err = store.SaveRecord(record)
	require.NoError(t, err)

	// Verify update preserved audit data
	retrieved, err := store.GetRecord("ORDER-UPDATE-AUDIT")
	require.NoError(t, err)

	assert.Equal(t, "success", retrieved.Status)
	assert.Equal(t, "cat-personal-care", retrieved.CategoryID)
	assert.Equal(t, "Personal Care", retrieved.CategoryName)
	assert.Equal(t, "Personal Care:\n- Shampoo $8.99", retrieved.MonarchNotes)
	assert.Equal(t, `{"orderId":"walmart-456"}`, retrieved.RawOrderJSON)
}
