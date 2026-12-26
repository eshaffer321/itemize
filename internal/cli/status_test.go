package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestSQLiteStorage(t *testing.T) *storage.Storage {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	store, err := storage.NewStorage(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestParseStatusFlags(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		flags, err := ParseStatusFlags(nil, nil)
		require.NoError(t, err)
		assert.Equal(t, "", flags.Provider)
		assert.Equal(t, 30, flags.Days)
		assert.False(t, flags.JSON)
		assert.Equal(t, "", flags.OrderID)
	})

	t.Run("flags before and after order ID", func(t *testing.T) {
		f1, err := ParseStatusFlags([]string{"-provider", "walmart", "-days", "7", "-json", "ORD-123"}, nil)
		require.NoError(t, err)
		assert.Equal(t, "walmart", f1.Provider)
		assert.Equal(t, 7, f1.Days)
		assert.True(t, f1.JSON)
		assert.Equal(t, "ORD-123", f1.OrderID)

		f2, err := ParseStatusFlags([]string{"ORD-123", "-json"}, nil)
		require.NoError(t, err)
		assert.True(t, f2.JSON)
		assert.Equal(t, "ORD-123", f2.OrderID)
	})

	t.Run("validation errors", func(t *testing.T) {
		_, err := ParseStatusFlags([]string{"-days", "-1"}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "-days")

		_, err = ParseStatusFlags([]string{"ORD-1", "ORD-2"}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "at most 1 order ID")

		var errOut bytes.Buffer
		_, err = ParseStatusFlags([]string{"-h"}, &errOut)
		require.ErrorIs(t, err, flag.ErrHelp)
		assert.Contains(t, errOut.String(), "itemize status")
	})
}

func TestParseHistoryFlags(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		flags, err := ParseHistoryFlags(nil, nil)
		require.NoError(t, err)
		assert.Equal(t, 0, flags.Days)
		assert.Equal(t, 50, flags.Limit)
		assert.False(t, flags.JSON)
	})

	t.Run("all flags and trailing/leading order ID", func(t *testing.T) {
		f1, err := ParseHistoryFlags([]string{
			"-provider", "costco",
			"-status", "failed",
			"-days", "14",
			"-limit", "25",
			"-search", "123",
			"-json",
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, "costco", f1.Provider)
		assert.Equal(t, "failed", f1.Status)
		assert.Equal(t, 14, f1.Days)
		assert.Equal(t, 25, f1.Limit)
		assert.Equal(t, "123", f1.Search)
		assert.True(t, f1.JSON)

		f2, err := ParseHistoryFlags([]string{"ORD-999", "-json"}, nil)
		require.NoError(t, err)
		assert.Equal(t, "ORD-999", f2.OrderID)
		assert.True(t, f2.JSON)
	})

	t.Run("validation errors", func(t *testing.T) {
		_, err := ParseHistoryFlags([]string{"-days", "-5"}, nil)
		require.Error(t, err)

		_, err = ParseHistoryFlags([]string{"-limit", "0"}, nil)
		require.Error(t, err)

		_, err = ParseHistoryFlags([]string{"-limit", "501"}, nil)
		require.Error(t, err)

		_, err = ParseHistoryFlags([]string{"ORD-1", "ORD-2"}, nil)
		require.Error(t, err)

		var errOut bytes.Buffer
		_, err = ParseHistoryFlags([]string{"-h"}, &errOut)
		require.ErrorIs(t, err, flag.ErrHelp)
		assert.Contains(t, errOut.String(), "itemize history")
	})
}

func TestRunStatusCommand_EmptyDB(t *testing.T) {
	store := newTestSQLiteStorage(t)

	// Formatted output
	var out bytes.Buffer
	require.NoError(t, RunStatusCommand(store, StatusFlags{Days: 30}, &out))
	assert.Contains(t, out.String(), "No sync runs recorded.")
	assert.Contains(t, out.String(), "Pending / Provisional Orders (last 30 days)")
	assert.Contains(t, out.String(), "Failed Orders (last 30 days)")

	// JSON output
	out.Reset()
	require.NoError(t, RunStatusCommand(store, StatusFlags{Days: 30, JSON: true}, &out))
	var report StatusReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	assert.Empty(t, report.LastRuns)
	assert.Empty(t, report.PendingOrders)
	assert.Empty(t, report.ProvisionalOrders)
	assert.Empty(t, report.FailedOrders)
	assert.Equal(t, StatusCounts{}, report.Counts)
}

func TestRunStatusCommand_PopulatedAndFiltered(t *testing.T) {
	store := newTestSQLiteStorage(t)
	now := time.Now().UTC().Truncate(time.Second)

	// Record two runs for Walmart (older + newer) and one for Target.
	run1, err := store.StartSyncRun("walmart", 14, false)
	require.NoError(t, err)
	require.NoError(t, store.CompleteSyncRun(run1, 3, 2, 1, 0))

	run2, err := store.StartSyncRun("walmart", 14, false)
	require.NoError(t, err)
	require.NoError(t, store.CompleteSyncRun(run2, 5, 3, 1, 1))

	run3, err := store.StartSyncRun("Target", 7, true)
	require.NoError(t, err)
	require.NoError(t, store.CompleteSyncRun(run3, 2, 2, 0, 0))

	// Save orders across statuses and dates.
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:      "WM-PENDING-1",
		Provider:     "walmart",
		OrderDate:    now.AddDate(0, 0, -1),
		ProcessedAt:  now.Add(-2 * time.Hour),
		OrderTotal:   45.50,
		Status:       "pending",
		ErrorMessage: "order not yet charged",
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:       "TG-PROV-1",
		Provider:      "Target",
		OrderDate:     now.AddDate(0, 0, -2),
		ProcessedAt:   now.Add(-time.Hour),
		OrderTotal:    62.10,
		Status:        "provisional",
		TransactionID: "txn-pending-1",
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:      "WM-FAIL-RECENT",
		Provider:     "walmart",
		OrderDate:    now.AddDate(0, 0, -3),
		ProcessedAt:  now.Add(-30 * time.Minute),
		OrderTotal:   88.99,
		Status:       "failed",
		ErrorMessage: "no matching transaction found",
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:      "WM-FAIL-OLD",
		Provider:     "walmart",
		OrderDate:    now.AddDate(0, 0, -45),
		ProcessedAt:  now.AddDate(0, 0, -44),
		OrderTotal:   19.99,
		Status:       "failed",
		ErrorMessage: "old failure",
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:     "WM-OK-1",
		Provider:    "walmart",
		OrderDate:   now.AddDate(0, 0, -1),
		ProcessedAt: now,
		OrderTotal:  120.00,
		Status:      "success",
		SplitCount:  3,
	}))

	// Unfiltered formatted status (default 30 days excludes WM-FAIL-OLD)
	var out bytes.Buffer
	require.NoError(t, RunStatusCommand(store, StatusFlags{Days: 30}, &out))
	got := out.String()
	assert.Contains(t, got, "Target")
	assert.Contains(t, got, "walmart")
	assert.Contains(t, got, "completed (dry-run)")
	assert.Contains(t, got, "completed_with_errors")
	assert.Contains(t, got, "WM-PENDING-1")
	assert.Contains(t, got, "order not yet charged")
	assert.Contains(t, got, "TG-PROV-1")
	assert.Contains(t, got, "awaiting Monarch transaction settlement")
	assert.Contains(t, got, "WM-FAIL-RECENT")
	assert.Contains(t, got, "no matching transaction found")
	assert.NotContains(t, got, "WM-FAIL-OLD")
	assert.NotContains(t, got, "WM-OK-1")

	// JSON output with case-insensitive provider filter ("target" matches "Target")
	out.Reset()
	require.NoError(t, RunStatusCommand(store, StatusFlags{Provider: "target", Days: 30, JSON: true}, &out))
	var report StatusReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	require.Len(t, report.LastRuns, 1)
	assert.Equal(t, "Target", report.LastRuns[0].Provider)
	assert.True(t, report.LastRuns[0].DryRun)
	assert.Empty(t, report.PendingOrders)
	require.Len(t, report.ProvisionalOrders, 1)
	assert.Equal(t, "TG-PROV-1", report.ProvisionalOrders[0].OrderID)
	assert.Equal(t, "awaiting Monarch transaction settlement", report.ProvisionalOrders[0].Reason)
	assert.Empty(t, report.FailedOrders)
	assert.Equal(t, StatusCounts{Pending: 0, Provisional: 1, Failed: 0}, report.Counts)

	// Days=0 includes old failure
	out.Reset()
	require.NoError(t, RunStatusCommand(store, StatusFlags{Provider: "walmart", Days: 0, JSON: true}, &out))
	var allTime StatusReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &allTime))
	assert.Equal(t, run2, allTime.LastRuns[0].RunID)
	assert.Equal(t, 2, allTime.Counts.Failed)
}

func TestRunHistoryCommand_EmptyFilteredAndJSON(t *testing.T) {
	store := newTestSQLiteStorage(t)

	// Empty DB
	var out bytes.Buffer
	require.NoError(t, RunHistoryCommand(store, HistoryFlags{Limit: 50}, &out))
	assert.Contains(t, out.String(), "No orders found.")

	// Empty with filter
	out.Reset()
	require.NoError(t, RunHistoryCommand(store, HistoryFlags{Provider: "walmart", Limit: 50}, &out))
	assert.Contains(t, out.String(), "No orders matching filters.")

	now := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:     "AMZ-111-222",
		Provider:    "Amazon",
		OrderDate:   now.AddDate(0, 0, -2),
		ProcessedAt: now.Add(-1 * time.Hour),
		OrderTotal:  54.25,
		Status:      "success",
		SplitCount:  2,
		ItemCount:   3,
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:      "AMZ-333-444",
		Provider:     "Amazon",
		OrderDate:    now.AddDate(0, 0, -1),
		ProcessedAt:  now,
		OrderTotal:   19.99,
		Status:       "failed",
		ErrorMessage: "unmatched",
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:     "COSTCO-999",
		Provider:    "costco",
		OrderDate:   now.AddDate(0, 0, -20),
		ProcessedAt: now.AddDate(0, 0, -19),
		OrderTotal:  210.00,
		Status:      "success",
		SplitCount:  4,
		DryRun:      true,
	}))

	// Formatted table
	out.Reset()
	require.NoError(t, RunHistoryCommand(store, HistoryFlags{Limit: 50}, &out))
	table := out.String()
	assert.Contains(t, table, "ORDER ID")
	assert.Contains(t, table, "AMZ-111-222")
	assert.Contains(t, table, "AMZ-333-444")
	assert.Contains(t, table, "COSTCO-999")
	assert.Contains(t, table, "success (dry-run)")
	assert.Contains(t, table, "Showing 3 of 3 order(s).")

	// Filtered by provider (case-insensitive) + status + search + JSON
	out.Reset()
	require.NoError(t, RunHistoryCommand(store, HistoryFlags{
		Provider: "amazon",
		Status:   "success",
		Search:   "111",
		Limit:    10,
		JSON:     true,
	}, &out))
	var report HistoryReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	assert.Equal(t, 1, report.TotalCount)
	require.Len(t, report.Orders, 1)
	assert.Equal(t, "AMZ-111-222", report.Orders[0].OrderID)
	assert.Equal(t, 2, report.Orders[0].SplitCount)

	// Days filter excludes 20-day-old Costco order
	out.Reset()
	require.NoError(t, RunHistoryCommand(store, HistoryFlags{Days: 7, Limit: 50, JSON: true}, &out))
	var recent HistoryReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &recent))
	assert.Equal(t, 2, recent.TotalCount)
}

func TestOrderDetailView_StatusAndHistory(t *testing.T) {
	store := newTestSQLiteStorage(t)
	now := time.Now().UTC().Truncate(time.Second)

	// First failed attempt, then successful attempt.
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:      "WM-DETAIL-1",
		Provider:     "walmart",
		OrderDate:    now.AddDate(0, 0, -2),
		ProcessedAt:  now.Add(-24 * time.Hour),
		OrderTotal:   42.50,
		Status:       "failed",
		ErrorMessage: "transaction not posted yet",
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:           "WM-DETAIL-1",
		Provider:          "walmart",
		TransactionID:     "txn-100",
		OrderDate:         now.AddDate(0, 0, -2),
		ProcessedAt:       now,
		OrderTotal:        42.50,
		OrderSubtotal:     38.50,
		OrderTax:          3.00,
		OrderTip:          1.00,
		TransactionAmount: -42.50,
		SplitCount:        2,
		ItemCount:         2,
		MatchConfidence:   0.98, // stale value from an older row: nothing computes one now
		Status:            "success",
		MonarchNotes:      "Walmart order WM-DETAIL-1",
		Items: []storage.OrderItem{
			{Name: "Whole Milk", SKU: "WM-MILK-001", Quantity: 1, TotalPrice: 4.50, Category: "Groceries", Source: "cache"},
			{Name: "Paper Towels", Quantity: 2, TotalPrice: 34.00, Category: "Household", Source: "llm"},
		},
		Splits: []storage.SplitDetail{
			{CategoryID: "cat_groc", CategoryName: "Groceries", Amount: -5.00, Items: []storage.OrderItem{{Name: "Whole Milk", SKU: "WM-MILK-001"}}, Notes: "Whole Milk"},
			{CategoryID: "cat_home", CategoryName: "Household", Amount: -37.50, Items: []storage.OrderItem{{Name: "Paper Towels"}}, Notes: "Paper Towels"},
		},
	}))
	require.NoError(t, store.ReplaceOrderTransactions("WM-DETAIL-1", []storage.OrderTransaction{
		{
			OrderID:       "WM-DETAIL-1",
			TransactionID: "txn-100",
			Role:          "matched",
			Amount:        -42.50,
			CategoryName:  "Split",
		},
	}))

	// Formatted detail via status <order-id>
	var out bytes.Buffer
	require.NoError(t, RunStatusCommand(store, StatusFlags{OrderID: "WM-DETAIL-1"}, &out))
	got := out.String()
	assert.Contains(t, got, "Order WM-DETAIL-1")
	assert.Contains(t, got, "subtotal $38.50, tax $3.00, tip $1.00")
	assert.NotContains(t, got, "Confidence")
	assert.NotContains(t, got, "98%")
	assert.Contains(t, got, "txn-100")
	assert.Contains(t, got, "Groceries")
	assert.Contains(t, got, "Household")
	assert.Contains(t, got, "Whole Milk")
	assert.Contains(t, got, "Attempt History")
	assert.Contains(t, got, "transaction not posted yet")

	// JSON detail via history <order-id> -json and status <order-id> -json
	for _, runJSON := range []func(*bytes.Buffer) error{
		func(buf *bytes.Buffer) error {
			return RunHistoryCommand(store, HistoryFlags{OrderID: "WM-DETAIL-1", JSON: true}, buf)
		},
		func(buf *bytes.Buffer) error {
			return RunStatusCommand(store, StatusFlags{OrderID: "WM-DETAIL-1", JSON: true}, buf)
		},
	} {
		out.Reset()
		require.NoError(t, runJSON(&out))
		var detail OrderDetailReport
		require.NoError(t, json.Unmarshal(out.Bytes(), &detail))
		require.NotNil(t, detail.Order)
		assert.Equal(t, "WM-DETAIL-1", detail.Order.OrderID)
		require.Len(t, detail.Order.Items, 2)
		assert.Equal(t, "WM-MILK-001", detail.Order.Items[0].SKU)
		assert.Empty(t, detail.Order.Items[1].SKU)
		require.Len(t, detail.Order.Splits, 2)
		require.Len(t, detail.Order.Splits[0].Items, 1)
		assert.Equal(t, "WM-MILK-001", detail.Order.Splits[0].Items[0].SKU)
		require.Len(t, detail.Transactions, 1)
		assert.Equal(t, "txn-100", detail.Transactions[0].TransactionID)
		require.Len(t, detail.Attempts, 2)
		assert.Equal(t, "failed", detail.Attempts[0].Status)
		assert.Equal(t, "success", detail.Attempts[1].Status)
	}

	// Not found returns error
	err := RunHistoryCommand(store, HistoryFlags{OrderID: "DOES-NOT-EXIST"}, &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestRouter_StatusAndHistory_Offline(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "offline.db")
	// Config deliberately has NO Monarch cookie and NO LLM API keys.
	cfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
	}

	router := NewRouter(RouterDeps{
		LoadConfig: func() *config.Config { return cfg },
		NewLogger: func(_ *config.Config, _ bool) (*slog.Logger, func()) {
			return slog.New(slog.NewTextHandler(io.Discard, nil)), func() {}
		},
	})

	var stdout, stderr bytes.Buffer
	code := router.Run(context.Background(), []string{"status", "-json"}, nil, &stdout, &stderr)
	assert.Equal(t, 0, code, stderr.String())
	var statusRep StatusReport
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &statusRep))

	stdout.Reset()
	stderr.Reset()
	code = router.Run(context.Background(), []string{"history", "-json"}, nil, &stdout, &stderr)
	assert.Equal(t, 0, code, stderr.String())
	var histRep HistoryReport
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &histRep))

	// Alias `orders` routes to history
	stdout.Reset()
	stderr.Reset()
	code = router.Run(context.Background(), []string{"orders", "-limit", "5"}, nil, &stdout, &stderr)
	assert.Equal(t, 0, code, stderr.String())
	assert.Contains(t, stdout.String(), "No orders found.")

	// Help exits 0
	stdout.Reset()
	stderr.Reset()
	assert.Equal(t, 0, router.Run(context.Background(), []string{"status", "-h"}, nil, &stdout, &stderr))
	assert.Equal(t, 0, router.Run(context.Background(), []string{"history", "-h"}, nil, &stdout, &stderr))

	// Bad flags exit 2 (ExitCodeUsage)
	stdout.Reset()
	stderr.Reset()
	assert.Equal(t, ExitCodeUsage, router.Run(context.Background(), []string{"status", "-days", "-1"}, nil, &stdout, &stderr))
	assert.Equal(t, ExitCodeUsage, router.Run(context.Background(), []string{"history", "-limit", "0"}, nil, &stdout, &stderr))
}

func TestHistorySearch_LiteralWildcards(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	seed := func(t *testing.T, repo StatusRepository) {
		t.Helper()
		for _, id := range []string{"ORD-1", "ORD-2", "ORD_SPECIAL", "ORD%50"} {
			require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
				OrderID:     id,
				Provider:    "walmart",
				OrderDate:   now,
				ProcessedAt: now,
				OrderTotal:  10.00,
				Status:      "success",
			}))
		}
	}

	repos := []struct {
		name string
		make func(t *testing.T) StatusRepository
	}{
		{"sqlite", func(t *testing.T) StatusRepository { return newTestSQLiteStorage(t) }},
		{"mock", func(t *testing.T) StatusRepository { return storage.NewMockRepository() }},
	}

	for _, tc := range repos {
		t.Run(tc.name, func(t *testing.T) {
			repo := tc.make(t)
			seed(t, repo)

			var out bytes.Buffer
			require.NoError(t, RunHistoryCommand(repo, HistoryFlags{Search: "_", Limit: 50, JSON: true}, &out))
			var underscoreRep HistoryReport
			require.NoError(t, json.Unmarshal(out.Bytes(), &underscoreRep))
			require.Len(t, underscoreRep.Orders, 1)
			assert.Equal(t, "ORD_SPECIAL", underscoreRep.Orders[0].OrderID)

			out.Reset()
			require.NoError(t, RunHistoryCommand(repo, HistoryFlags{Search: "%", Limit: 50, JSON: true}, &out))
			var percentRep HistoryReport
			require.NoError(t, json.Unmarshal(out.Bytes(), &percentRep))
			require.Len(t, percentRep.Orders, 1)
			assert.Equal(t, "ORD%50", percentRep.Orders[0].OrderID)

			// Ensure searching for literal "_" when no order contains "_" returns zero rows.
			emptyRepo := tc.make(t)
			require.NoError(t, emptyRepo.SaveRecord(&storage.ProcessingRecord{
				OrderID:     "ORD-1",
				Provider:    "walmart",
				OrderDate:   now,
				ProcessedAt: now,
				Status:      "success",
			}))
			out.Reset()
			require.NoError(t, RunHistoryCommand(emptyRepo, HistoryFlags{Search: "_", Limit: 50, JSON: true}, &out))
			var noneRep HistoryReport
			require.NoError(t, json.Unmarshal(out.Bytes(), &noneRep))
			assert.Empty(t, noneRep.Orders)
		})
	}
}

type failingWriter struct {
	err error
}

func (f failingWriter) Write(_ []byte) (int, error) {
	return 0, f.err
}

func TestStatusAndHistory_PropagateWriteErrors(t *testing.T) {
	store := newTestSQLiteStorage(t)
	writeErr := errors.New("disk full")
	w := failingWriter{err: writeErr}

	// Empty DB paths (no tables flushed)
	err := RunStatusCommand(store, StatusFlags{Days: 30}, w)
	require.ErrorIs(t, err, writeErr)

	err = RunHistoryCommand(store, HistoryFlags{Limit: 50}, w)
	require.ErrorIs(t, err, writeErr)

	// Detail path with no transactions/splits/items/attempts
	now := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:     "ORD-ERR-1",
		Provider:    "walmart",
		OrderDate:   now,
		ProcessedAt: now,
		OrderTotal:  12.34,
		Status:      "pending",
	}))
	err = RunStatusCommand(store, StatusFlags{OrderID: "ORD-ERR-1"}, w)
	require.ErrorIs(t, err, writeErr)
}

func TestRouter_StatusAndHistory_JSONError(t *testing.T) {
	cfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: filepath.Join(t.TempDir(), "status-err.db")},
	}

	router := NewRouter(RouterDeps{
		LoadConfig: func() *config.Config { return cfg },
		NewLogger: func(_ *config.Config, _ bool) (*slog.Logger, func()) {
			return slog.New(slog.NewTextHandler(io.Discard, nil)), func() {}
		},
	})

	for _, cmd := range []string{"status", "history"} {
		var stdout, stderr bytes.Buffer
		code := router.Run(context.Background(), []string{cmd, "MISSING-ORD", "-json"}, nil, &stdout, &stderr)
		assert.Equal(t, ExitCodeError, code)
		assert.Empty(t, stderr.String())

		var payload CommandErrorJSONOutput
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &payload))
		assert.False(t, payload.OK)
		assert.Equal(t, cmd, payload.Command)
		require.NotNil(t, payload.Error)
		assert.Contains(t, payload.Error.Message, "MISSING-ORD")
	}
}

// Runs are stored under the provider's display name ("Home Depot"), while
// -provider takes the key ("homedepot").
func TestRunStatusCommand_HomeDepotFilterFindsRun(t *testing.T) {
	store := newTestSQLiteStorage(t)
	run, err := store.StartSyncRun("Home Depot", 14, true)
	require.NoError(t, err)
	require.NoError(t, store.CompleteSyncRun(run, 1, 1, 0, 0))

	for _, filter := range []string{"homedepot", "Home Depot"} {
		var out bytes.Buffer
		require.NoError(t, RunStatusCommand(store, StatusFlags{Provider: filter, Days: 30, JSON: true}, &out))
		var report StatusReport
		require.NoError(t, json.Unmarshal(out.Bytes(), &report))
		require.Len(t, report.LastRuns, 1, filter)
	}
}

// Runs are stored as "Home Depot" but orders as "homedepot"; either spelling of
// the filter must find both.
func TestProviderFilter_HomeDepotDisplayNameFindsOrders(t *testing.T) {
	store := newTestSQLiteStorage(t)
	now := time.Now()
	for _, status := range []string{"pending", "provisional", "failed"} {
		require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
			OrderID: "HD-" + status, Provider: "homedepot", OrderDate: now, ProcessedAt: now, Status: status,
		}))
	}
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "WM-failed", Provider: "walmart", OrderDate: now, ProcessedAt: now, Status: "failed",
	}))

	for filter, want := range map[string]struct{ failed, history int }{
		"homedepot":  {failed: 1, history: 3},
		"Home Depot": {failed: 1, history: 3},
		"":           {failed: 2, history: 4},
	} {
		t.Run("filter="+filter, func(t *testing.T) {
			var out bytes.Buffer
			require.NoError(t, RunStatusCommand(store, StatusFlags{Provider: filter, Days: 30, JSON: true}, &out))
			var status StatusReport
			require.NoError(t, json.Unmarshal(out.Bytes(), &status))
			assert.Equal(t, StatusCounts{Pending: 1, Provisional: 1, Failed: want.failed}, status.Counts)

			out.Reset()
			require.NoError(t, RunHistoryCommand(store, HistoryFlags{Provider: filter, Limit: 10, JSON: true}, &out))
			var history HistoryReport
			require.NoError(t, json.Unmarshal(out.Bytes(), &history))
			assert.Len(t, history.Orders, want.history)
		})
	}
}
