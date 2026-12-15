package status_test

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/application/status"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

func newTestSQLite(t *testing.T) *storage.Storage {
	t.Helper()
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "status.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

type failingRepo struct {
	storage.Repository
	listRunsErr      error
	listOrdersErrAt  int
	listOrdersCalls  int
	listUnmatchedErr error
}

func (f *failingRepo) ListSyncRuns(filters storage.SyncRunFilters) (*storage.SyncRunListResult, error) {
	if f.listRunsErr != nil {
		return nil, f.listRunsErr
	}
	return f.Repository.ListSyncRuns(filters)
}

func (f *failingRepo) ListOrders(filters storage.OrderFilters) (*storage.OrderListResult, error) {
	f.listOrdersCalls++
	if f.listOrdersErrAt > 0 && f.listOrdersCalls == f.listOrdersErrAt {
		return nil, errors.New("list orders boom")
	}
	return f.Repository.ListOrders(filters)
}

func (f *failingRepo) ListUnmatchedOrders(filter storage.UnmatchedFilter) ([]storage.UnmatchedOrder, error) {
	if f.listUnmatchedErr != nil {
		return nil, f.listUnmatchedErr
	}
	return f.Repository.ListUnmatchedOrders(filter)
}

func TestFormatDateAndOrderSummaries(t *testing.T) {
	assert.Equal(t, "", status.FormatDate(time.Time{}))
	assert.Equal(t, "", status.FormatRFC3339UTC(time.Time{}))
	d := time.Date(2026, 12, 10, 15, 30, 0, 0, time.UTC)
	assert.Equal(t, "2026-12-10", status.FormatDate(d))
	assert.Equal(t, "2026-12-10T15:30:00Z", status.FormatRFC3339UTC(d))

	out := status.FormatOrderSummaries(
		[]status.OrderSummary{
			{
				OrderID:     "ORD-1",
				Provider:    "walmart",
				OrderDate:   d,
				ProcessedAt: d,
				OrderTotal:  19.99,
				Status:      "failed",
				Reason:      "raw secret",
			},
			{
				OrderID:  "ORD-2",
				Provider: "costco",
			},
		},
		status.FormatRFC3339UTC,
		func(r string) string { return "clean:" + r },
	)
	require.Len(t, out, 2)
	assert.Equal(t, "2026-12-10", out[0].OrderDate)
	assert.Equal(t, "2026-12-10T15:30:00Z", out[0].ProcessedAt)
	assert.Equal(t, "clean:raw secret", out[0].Reason)
	assert.Equal(t, "", out[1].OrderDate)
	assert.Equal(t, "", out[1].ProcessedAt)
}

func TestBuild_ValidationAndErrors(t *testing.T) {
	_, err := status.Build(nil, status.Options{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nil")

	repo := storage.NewMockRepository()
	_, err = status.Build(repo, status.Options{Days: -1})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "days")

	t.Run("propagates ListSyncRuns error", func(t *testing.T) {
		r := &failingRepo{Repository: storage.NewMockRepository(), listRunsErr: errors.New("runs fail")}
		_, err := status.Build(r, status.Options{Days: 30})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "list sync runs")
	})

	for callIdx, wantSubstr := range map[int]string{
		1: "list pending orders",
		2: "list provisional orders",
		3: "list failed orders",
	} {
		t.Run("propagates ListOrders error for "+wantSubstr, func(t *testing.T) {
			r := &failingRepo{Repository: storage.NewMockRepository(), listOrdersErrAt: callIdx}
			_, err := status.Build(r, status.Options{Days: 30})
			require.Error(t, err)
			assert.Contains(t, err.Error(), wantSubstr)
		})
	}

	t.Run("propagates ListUnmatchedOrders error only when IncludeUnmatched is true", func(t *testing.T) {
		r := &failingRepo{Repository: storage.NewMockRepository(), listUnmatchedErr: errors.New("unmatched fail")}
		// CLI status omits unmatched counts and must not query unmatched_orders.
		_, err := status.Build(r, status.Options{Days: 30})
		require.NoError(t, err)

		_, err = status.Build(r, status.Options{Days: 30, IncludeUnmatched: true})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "list unmatched orders")
	})
}

func TestBuild_SQLiteAggregationAndHomeDepotNormalization(t *testing.T) {
	store := newTestSQLite(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	// Record sync runs under both "Home Depot" and "walmart" (two walmart runs to verify newest wins).
	r1, err := store.StartSyncRun("walmart", 14, false)
	require.NoError(t, err)
	require.NoError(t, store.CompleteSyncRun(r1, 2, 1, 1, 0))

	r2, err := store.StartSyncRun("walmart", 14, false)
	require.NoError(t, err)
	require.NoError(t, store.CompleteSyncRun(r2, 5, 4, 0, 1))

	rHD, err := store.StartSyncRun("Home Depot", 14, true)
	require.NoError(t, err)
	require.NoError(t, store.CompleteSyncRun(rHD, 3, 2, 1, 0))

	// Orders: Home Depot orders stored as "homedepot".
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:      "HD-PEND-1",
		Provider:     "homedepot",
		OrderDate:    now.AddDate(0, 0, -1),
		ProcessedAt:  now.Add(-2 * time.Hour),
		OrderTotal:   49.99,
		Status:       "pending",
		ErrorMessage: "awaiting charge",
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:       "HD-PROV-1",
		Provider:      "homedepot",
		OrderDate:     now.AddDate(0, 0, -2),
		ProcessedAt:   now.Add(-1 * time.Hour),
		OrderTotal:    75.00,
		Status:        "provisional",
		TransactionID: "txn-prov-1",
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:      "WM-FAIL-1",
		Provider:     "walmart",
		OrderDate:    now.AddDate(0, 0, -3),
		ProcessedAt:  now.Add(-30 * time.Minute),
		OrderTotal:   22.10,
		Status:       "failed",
		ErrorMessage: "no matching transaction found",
	}))

	// Unmatched orders: 1 recent (not stale) walmart, 1 stale homedepot (10 days old), 1 dismissed homedepot.
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:    "WM-UNM-RECENT",
		Provider:   "walmart",
		OrderDate:  now.AddDate(0, 0, -2),
		OrderTotal: 18.00,
		Reason:     "not posted yet",
	}))
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:    "HD-UNM-STALE",
		Provider:   "homedepot",
		OrderDate:  now.AddDate(0, 0, -10),
		OrderTotal: 99.00,
		Reason:     "no match",
	}))
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:    "HD-UNM-DISMISSED",
		Provider:   "homedepot",
		OrderDate:  now.AddDate(0, 0, -12),
		OrderTotal: 15.00,
		Reason:     "no match",
	}))
	_, err = store.DismissUnmatchedOrder("HD-UNM-DISMISSED", "paid cash", now)
	require.NoError(t, err)

	// Unfiltered report (with unmatched counts enabled, matching GET /api/status).
	all, err := status.Build(store, status.Options{Days: 0, Now: now, IncludeUnmatched: true})
	require.NoError(t, err)
	assert.Equal(t, "", all.Provider)
	assert.Equal(t, 0, all.Days)
	require.Len(t, all.LastRuns, 2)
	assert.Equal(t, "Home Depot", all.LastRuns[0].Provider)
	assert.Equal(t, rHD, all.LastRuns[0].RunID)
	assert.Equal(t, "walmart", all.LastRuns[1].Provider)
	assert.Equal(t, r2, all.LastRuns[1].RunID)

	assert.Equal(t, status.Counts{
		Pending:        1,
		Provisional:    1,
		Failed:         1,
		UnmatchedOpen:  2,
		UnmatchedStale: 1,
	}, all.Counts)
	require.Len(t, all.ProvisionalOrders, 1)
	assert.Equal(t, "awaiting Monarch transaction settlement", all.ProvisionalOrders[0].Reason)

	// Filter by display name "Home Depot" finds both "Home Depot" run and "homedepot" orders/unmatched.
	hd, err := status.Build(store, status.Options{Provider: "Home Depot", Days: 0, Now: now, IncludeUnmatched: true})
	require.NoError(t, err)
	assert.Equal(t, "Home Depot", hd.Provider)
	require.Len(t, hd.LastRuns, 1)
	assert.Equal(t, rHD, hd.LastRuns[0].RunID)
	assert.Equal(t, status.Counts{
		Pending:        1,
		Provisional:    1,
		Failed:         0,
		UnmatchedOpen:  1,
		UnmatchedStale: 1,
	}, hd.Counts)

	// Filter by canonical key "homedepot" also retains the "Home Depot" sync run in SQLite.
	hdKey, err := status.Build(store, status.Options{Provider: "homedepot", Days: 0, Now: now, IncludeUnmatched: true})
	require.NoError(t, err)
	require.Len(t, hdKey.LastRuns, 1)
	assert.Equal(t, rHD, hdKey.LastRuns[0].RunID)
}

func TestBuild_ProviderFilterPushdownSurvivesBeyondDefaultRunsLookback(t *testing.T) {
	testenv.Isolate(t)
	store := newTestSQLite(t)

	// Seed one older "Home Depot" run followed by > DefaultRunsLookback (100) newer
	// "Walmart" runs so an unfiltered top-100 scan would crowd out the Home Depot run.
	olderHD, err := store.StartSyncRun("Home Depot", 14, false)
	require.NoError(t, err)
	require.NoError(t, store.CompleteSyncRun(olderHD, 2, 2, 0, 0))
	_, err = store.DB().Exec(`UPDATE sync_runs SET started_at = '2026-01-01 00:00:00' WHERE id = ?`, olderHD)
	require.NoError(t, err)

	for i := range status.DefaultRunsLookback + 5 {
		id, startErr := store.StartSyncRun("Walmart", 14, false)
		require.NoError(t, startErr)
		ts := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Minute).Format("2006-01-02 15:04:05")
		_, execErr := store.DB().Exec(`UPDATE sync_runs SET started_at = ? WHERE id = ?`, ts, id)
		require.NoError(t, execErr)
	}

	got, err := status.Build(store, status.Options{
		Provider: "homedepot",
		Days:     0,
		Now:      time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	require.Len(t, got.LastRuns, 1)
	assert.Equal(t, olderHD, got.LastRuns[0].RunID)
	assert.Equal(t, "Home Depot", got.LastRuns[0].Provider)
}

func TestLatestRunsByProvider_TieBreaksByIDAndDeduplicatesAliases(t *testing.T) {
	runs := []storage.SyncRun{
		{ID: 1, Provider: "homedepot", StartedAt: "2026-12-10T10:00:00Z", Status: "completed"},
		{ID: 3, Provider: "Home Depot", StartedAt: "2026-12-10T10:00:00Z", Status: "completed"},
		{ID: 2, Provider: "Home Depot", StartedAt: "2026-12-10T10:00:00Z", Status: "failed"},
	}

	got := status.LatestRunsByProvider(runs, "")
	require.Len(t, got, 1)
	assert.Equal(t, int64(3), got[0].RunID)
	assert.Equal(t, "Home Depot", got[0].Provider)
}

func TestToOrderSummaries_SkipsNilAndPreservesExplicitReason(t *testing.T) {
	summaries := status.ToOrderSummaries([]*storage.ProcessingRecord{
		nil,
		{OrderID: "P1", Provider: "walmart", Status: "provisional", ErrorMessage: "custom note"},
		{OrderID: "P2", Provider: "walmart", Status: "provisional"},
	})
	require.Len(t, summaries, 2)
	assert.Equal(t, "custom note", summaries[0].Reason)
	assert.Equal(t, "awaiting Monarch transaction settlement", summaries[1].Reason)
}
