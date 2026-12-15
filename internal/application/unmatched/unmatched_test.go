package unmatched

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

type errUnmatchedRepo struct {
	storage.UnmatchedOrderRepository
	listErr    error
	dismissErr error
	getErr     error
	clearErr   error
}

func (r *errUnmatchedRepo) ListUnmatchedOrders(filter storage.UnmatchedFilter) ([]storage.UnmatchedOrder, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	return r.UnmatchedOrderRepository.ListUnmatchedOrders(filter)
}

func (r *errUnmatchedRepo) DismissUnmatchedOrder(orderID, reason string, dismissedAt time.Time) (bool, error) {
	if r.dismissErr != nil {
		return false, r.dismissErr
	}
	return r.UnmatchedOrderRepository.DismissUnmatchedOrder(orderID, reason, dismissedAt)
}

func (r *errUnmatchedRepo) GetUnmatchedOrder(orderID string) (*storage.UnmatchedOrder, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	return r.UnmatchedOrderRepository.GetUnmatchedOrder(orderID)
}

func (r *errUnmatchedRepo) DismissUnmatchedOrders(filter storage.UnmatchedFilter, reason string, dismissedAt time.Time) (int64, error) {
	if r.clearErr != nil {
		return 0, r.clearErr
	}
	return r.UnmatchedOrderRepository.DismissUnmatchedOrders(filter, reason, dismissedAt)
}

func TestParseTargetSpec(t *testing.T) {
	spec, err := ParseTargetSpec("")
	require.NoError(t, err)
	assert.Empty(t, spec.Name)

	spec, err = ParseTargetSpec("  WALMART ")
	require.NoError(t, err)
	assert.Equal(t, "walmart", spec.Name)
	assert.False(t, spec.HasAccount)

	spec, err = ParseTargetSpec("amazon:wife")
	require.NoError(t, err)
	assert.Equal(t, "amazon", spec.Name)
	assert.Equal(t, "wife", spec.Account)
	assert.True(t, spec.HasAccount)

	for _, bad := range []string{
		"unknown",
		"monarch",
		"walmart,costco",
		"walmart,",
		",",
		"walmart:wife",
		"amazon:",
		"amazon:../bad",
	} {
		_, err := ParseTargetSpec(bad)
		require.Error(t, err, "input=%q", bad)
		assert.ErrorIs(t, err, ErrInvalidFilter, "input=%q", bad)
	}
}

func TestList_ProjectionSummaryRetriesAndFilters(t *testing.T) {
	repo := storage.NewMockRepository()
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)

	require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:              "WMT-20",
		Provider:             "walmart",
		OrderDate:            now.AddDate(0, 0, -20),
		OrderTotal:           84.19,
		ExpectedAmount:       84.19,
		ItemCount:            4,
		ItemsSummary:         "Milk, Bread (+2 more)",
		Reason:               "no matching transaction found",
		MatchDiagnosticsJSON: `{"order_id":"WMT-20","expected_amount":84.19,"candidate_count":1,"candidates":[{"id":"tx1","date":"2026-11-25","amount":-86.19,"amount_diff":2.00,"date_diff_days":1,"reason":"amount_mismatch"}]}`,
		FirstSeenAt:          now.AddDate(0, 0, -18),
		LastSeenAt:           now.AddDate(0, 0, -6),
	}))
	// Second older stale Walmart order should raise the aggregated Walmart retry window.
	require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:              "WMT-10",
		Provider:             "walmart",
		OrderDate:            now.AddDate(0, 0, -10),
		OrderTotal:           12.50,
		Reason:               "no matching transaction found",
		MatchDiagnosticsJSON: "not-valid-json",
		FirstSeenAt:          now.AddDate(0, 0, -9),
		LastSeenAt:           now.AddDate(0, 0, -2),
	}))
	require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:      "AMZ-WIFE-8",
		Provider:     "amazon",
		Account:      "wife",
		OrderDate:    now.AddDate(0, 0, -8),
		OrderTotal:   31.40,
		ItemsSummary: "Kindle Case",
		Reason:       "no matching transaction found",
		FirstSeenAt:  now.AddDate(0, 0, -7),
		LastSeenAt:   now,
	}))
	require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:     "TGT-FRESH-2",
		Provider:    "target",
		Account:     "default",
		OrderDate:   now.AddDate(0, 0, -2),
		OrderTotal:  19.99,
		Reason:      "payment pending",
		FirstSeenAt: now,
		LastSeenAt:  now,
	}))
	require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:      "AMZ-DISMISSED",
		Provider:     "amazon",
		Account:      "wife",
		OrderDate:    now.AddDate(0, 0, -12),
		OrderTotal:   50.00,
		ItemsSummary: "Lamp",
		Reason:       "no match",
		FirstSeenAt:  now.AddDate(0, 0, -11),
		LastSeenAt:   now.AddDate(0, 0, -10),
	}))
	_, err := repo.DismissUnmatchedOrder("AMZ-DISMISSED", "paid on unlinked card", now.Add(-time.Hour))
	require.NoError(t, err)

	require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:      "CST-RESOLVED",
		Provider:     "costco",
		OrderDate:    now.AddDate(0, 0, -15),
		OrderTotal:   120.00,
		ItemsSummary: "Coffee",
		Reason:       "no match",
		FirstSeenAt:  now.AddDate(0, 0, -14),
		LastSeenAt:   now.AddDate(0, 0, -13),
	}))
	require.NoError(t, repo.ResolveUnmatchedOrder("CST-RESOLVED", "txn-999", now.Add(-2*time.Hour)))

	// Default open list
	res, err := List(repo, ListOptions{Now: now})
	require.NoError(t, err)
	assert.False(t, res.StaleOnly)
	assert.False(t, res.IncludeAll)
	assert.Empty(t, res.Provider)
	assert.Equal(t, Summary{Total: 4, Open: 4, Pending: 1, Stale: 3}, res.Summary)
	require.Len(t, res.Orders, 4)

	// Oldest order first: WMT-20
	assert.Equal(t, "WMT-20", res.Orders[0].OrderID)
	assert.Equal(t, "stale", res.Orders[0].Status)
	assert.True(t, res.Orders[0].Stale)
	assert.Equal(t, 20, res.Orders[0].AgeDays)
	assert.Equal(t, "Walmart", res.Orders[0].Target)
	assert.Equal(t, "2026-11-24", res.Orders[0].OrderDate)
	assert.Contains(t, res.Orders[0].Detail, "off by $2.00")
	assert.Contains(t, res.Orders[0].Detail, "[Milk, Bread (+2 more)]")
	assert.NotEmpty(t, res.Orders[0].Diagnostics)
	assert.Equal(t, "itemize walmart -days 22", res.Orders[0].RetryCommand)

	// Invalid diagnostics JSON is omitted cleanly.
	assert.Equal(t, "WMT-10", res.Orders[1].OrderID)
	assert.Empty(t, res.Orders[1].Diagnostics)

	// Suggested retries deduplicate Walmart to max age (20 -> 22d) and preserve target order.
	require.Equal(t, []SuggestedRetry{
		{Provider: "walmart", LookbackDays: 22, Command: "itemize walmart -days 22"},
		{Provider: "amazon", Account: "wife", LookbackDays: 10, Command: "itemize amazon -account wife -days 10"},
	}, res.SuggestedRetries)

	// IncludeAll / state=all includes dismissed + resolved with full metadata.
	allRes, err := List(repo, ListOptions{State: "all", Now: now})
	require.NoError(t, err)
	assert.True(t, allRes.IncludeAll)
	assert.Equal(t, Summary{Total: 6, Open: 4, Pending: 1, Stale: 3, Dismissed: 1, Resolved: 1}, allRes.Summary)

	// State-specific filters
	dismissedRes, err := List(repo, ListOptions{State: "dismissed", Now: now})
	require.NoError(t, err)
	assert.False(t, dismissedRes.IncludeAll)
	require.Len(t, dismissedRes.Orders, 1)
	assert.Equal(t, "AMZ-DISMISSED", dismissedRes.Orders[0].OrderID)
	assert.Equal(t, "dismissed", dismissedRes.Orders[0].Status)
	assert.Equal(t, "paid on unlinked card · [Lamp]", dismissedRes.Orders[0].Detail)
	assert.NotEmpty(t, dismissedRes.Orders[0].ResolvedAt)
	assert.Empty(t, dismissedRes.SuggestedRetries)

	resolvedRes, err := List(repo, ListOptions{State: "resolved", Now: now})
	require.NoError(t, err)
	require.Len(t, resolvedRes.Orders, 1)
	assert.Equal(t, "CST-RESOLVED", resolvedRes.Orders[0].OrderID)
	assert.Equal(t, "resolved", resolvedRes.Orders[0].Status)
	assert.Equal(t, "matched txn txn-999 · [Coffee]", resolvedRes.Orders[0].Detail)
	assert.Equal(t, "txn-999", resolvedRes.Orders[0].ResolvedTransactionID)

	// Provider:account scoping + stale filter (with explicit open state)
	wifeRes, err := List(repo, ListOptions{Provider: "amazon:wife", State: "open", StaleOnly: true, Limit: 999, Now: now})
	require.NoError(t, err)
	assert.Equal(t, "amazon:wife", wifeRes.Provider)
	assert.True(t, wifeRes.StaleOnly)
	require.Len(t, wifeRes.Orders, 1)
	assert.Equal(t, "AMZ-WIFE-8", wifeRes.Orders[0].OrderID)

	// Explicit Limit caps results
	limRes, err := List(repo, ListOptions{Limit: 1, Now: now})
	require.NoError(t, err)
	require.Len(t, limRes.Orders, 1)
	assert.Equal(t, 1, limRes.Summary.Total)

	// Validation & error paths
	_, err = List(nil, ListOptions{})
	assert.ErrorIs(t, err, ErrNilRepository)

	_, err = List(repo, ListOptions{Limit: -1})
	assert.ErrorIs(t, err, ErrInvalidFilter)

	_, err = List(repo, ListOptions{State: "bogus"})
	assert.ErrorIs(t, err, ErrInvalidFilter)

	for _, invalidStale := range []ListOptions{
		{StaleOnly: true, IncludeAll: true, Now: now},
		{StaleOnly: true, IncludeAll: true, State: "open", Now: now},
		{StaleOnly: true, State: "all", Now: now},
		{StaleOnly: true, State: "dismissed", Now: now},
		{StaleOnly: true, State: "resolved", Now: now},
	} {
		_, err = List(repo, invalidStale)
		assert.ErrorIs(t, err, ErrInvalidFilter, "opts=%+v", invalidStale)
	}

	_, err = List(repo, ListOptions{Provider: "walmart,costco"})
	assert.ErrorIs(t, err, ErrInvalidFilter)

	_, err = List(&errUnmatchedRepo{UnmatchedOrderRepository: repo, listErr: errors.New("db fail")}, ListOptions{})
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrInvalidFilter))
}

func TestList_RetryMaxAgeUpdatesWhenLaterEntryIsOlder(t *testing.T) {
	// Exercise the age > rb.maxAge branch with a custom stub returning unsorted rows.
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	stub := &unsortedListRepo{
		entries: []storage.UnmatchedOrder{
			{OrderID: "WMT-8", Provider: "walmart", OrderDate: now.AddDate(0, 0, -8), State: storage.UnmatchedStateOpen},
			{OrderID: "WMT-20", Provider: "walmart", OrderDate: now.AddDate(0, 0, -20), State: storage.UnmatchedStateOpen},
		},
	}
	res, err := List(stub, ListOptions{Now: now})
	require.NoError(t, err)
	require.Len(t, res.SuggestedRetries, 1)
	assert.Equal(t, 22, res.SuggestedRetries[0].LookbackDays)
	assert.Equal(t, "itemize walmart -days 22", res.SuggestedRetries[0].Command)
}

type unsortedListRepo struct {
	storage.UnmatchedOrderRepository
	entries []storage.UnmatchedOrder
}

func (u *unsortedListRepo) ListUnmatchedOrders(storage.UnmatchedFilter) ([]storage.UnmatchedOrder, error) {
	return u.entries, nil
}

func TestDismiss_StatesAndErrors(t *testing.T) {
	repo := storage.NewMockRepository()
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)

	require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:    "ORD-OPEN",
		Provider:   "walmart",
		OrderDate:  now.AddDate(0, 0, -6),
		OrderTotal: 25.00,
		Reason:     "no match",
	}))
	require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:    "ORD-RESOLVED",
		Provider:   "costco",
		OrderDate:  now.AddDate(0, 0, -7),
		OrderTotal: 55.00,
		Reason:     "no match",
	}))
	require.NoError(t, repo.ResolveUnmatchedOrder("ORD-RESOLVED", "txn-1", now))

	// Dismiss open order -> succeeds and trims reason.
	res, err := Dismiss(repo, " ORD-OPEN ", "  gift card  ", now)
	require.NoError(t, err)
	assert.Equal(t, DismissResult{OrderID: "ORD-OPEN", Reason: "gift card", Dismissed: true}, res)

	// Re-dismissing dismissed order -> ErrOrderNotOpen.
	_, err = Dismiss(repo, "ORD-OPEN", "again", now)
	assert.ErrorIs(t, err, ErrOrderNotOpen)

	// Dismissing resolved order -> ErrOrderNotOpen.
	_, err = Dismiss(repo, "ORD-RESOLVED", "nope", now)
	assert.ErrorIs(t, err, ErrOrderNotOpen)

	// Missing order -> ErrOrderNotFound.
	_, err = Dismiss(repo, "DOES-NOT-EXIST", "", now)
	assert.ErrorIs(t, err, ErrOrderNotFound)

	// Validation & storage failures.
	_, err = Dismiss(nil, "ORD-OPEN", "", now)
	assert.ErrorIs(t, err, ErrNilRepository)

	_, err = Dismiss(repo, "   ", "", now)
	assert.ErrorIs(t, err, ErrInvalidFilter)

	_, err = Dismiss(&errUnmatchedRepo{UnmatchedOrderRepository: repo, dismissErr: errors.New("write err")}, "ORD-OPEN", "", now)
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrOrderNotOpen))

	_, err = Dismiss(&errUnmatchedRepo{UnmatchedOrderRepository: repo, getErr: errors.New("read err")}, "DOES-NOT-EXIST", "", now)
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrOrderNotFound))
}

func TestClear_DefaultZeroAndProviderAgainstSQLite(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "unmatched.db")
	store, err := storage.NewStorage(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)

	seed := func(id, provider, account string, daysAgo int) {
		t.Helper()
		require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    id,
			Provider:   provider,
			Account:    account,
			OrderDate:  now.AddDate(0, 0, -daysAgo),
			OrderTotal: 20.00,
			Reason:     "no match",
		}))
	}

	seed("WMT-STALE-6", "walmart", "", 6)
	seed("WMT-BOUNDARY-5", "walmart", "", 5)
	seed("AMZ-WIFE-STALE-8", "amazon", "wife", 8)
	seed("AMZ-WIFE-TODAY-0", "amazon", "wife", 0)
	seed("TGT-FRESH-2", "target", "default", 2)
	// Home Depot orders can preserve a zero OrderDate when missing from upstream payloads.
	require.NoError(t, store.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:    "HD-UNKNOWN-DATE",
		Provider:   "homedepot",
		OrderTotal: 35.00,
		Reason:     "no match",
	}))

	// Stale listing must exclude zero-date orders (consistent with IsOrderStale).
	staleList, err := List(store, ListOptions{StaleOnly: true, Now: now})
	require.NoError(t, err)
	require.Len(t, staleList.Orders, 2)
	for _, o := range staleList.Orders {
		assert.NotEqual(t, "HD-UNKNOWN-DATE", o.OrderID)
		assert.True(t, o.Stale)
	}

	// Normal open listing includes the zero-date order as pending with empty order_date.
	openList, err := List(store, ListOptions{Provider: "homedepot", Now: now})
	require.NoError(t, err)
	require.Len(t, openList.Orders, 1)
	assert.Equal(t, "HD-UNKNOWN-DATE", openList.Orders[0].OrderID)
	assert.False(t, openList.Orders[0].Stale)
	assert.Equal(t, "pending", openList.Orders[0].Status)
	assert.Equal(t, 0, openList.Orders[0].AgeDays)
	assert.Empty(t, openList.Orders[0].OrderDate)

	// 1. Omitted OlderThanDays (nil) defaults to 5d, scoped to amazon:wife -> only AMZ-WIFE-STALE-8 dismissed.
	res1, err := Clear(store, ClearOptions{
		Provider: "amazon:wife",
		Reason:   "cleared via API",
		Now:      now,
	})
	require.NoError(t, err)
	assert.Equal(t, ClearResult{
		OlderThanDays:  5,
		Provider:       "amazon:wife",
		Reason:         "cleared via API",
		DismissedCount: 1,
	}, res1)

	// 2. Omitted OlderThanDays (nil) across all providers -> dismisses WMT-STALE-6 only (preserves 5d boundary, 2d fresh, 0d today, and zero-date).
	res2, err := Clear(store, ClearOptions{
		Reason: "stale cleanup",
		Now:    now,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), res2.DismissedCount)
	assert.Equal(t, 5, res2.OlderThanDays)

	openAfterDefault, err := store.ListUnmatchedOrders(storage.UnmatchedFilter{State: storage.UnmatchedStateOpen})
	require.NoError(t, err)
	require.Len(t, openAfterDefault, 4)

	// 3. Explicit OlderThanDays = 0 clears ALL remaining open orders, including OrderDate == now and zero OrderDate!
	zero := 0
	res3, err := Clear(store, ClearOptions{
		OlderThanDays: &zero,
		Reason:        "clear all",
		Now:           now,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, res3.OlderThanDays)
	assert.Equal(t, int64(4), res3.DismissedCount)

	openAfterZero, err := store.ListUnmatchedOrders(storage.UnmatchedFilter{State: storage.UnmatchedStateOpen})
	require.NoError(t, err)
	assert.Empty(t, openAfterZero)

	// Exact upper boundary (MaxOlderThanDays) is accepted.
	maxDays := MaxOlderThanDays
	resMax, err := Clear(store, ClearOptions{OlderThanDays: &maxDays, Now: now})
	require.NoError(t, err)
	assert.Equal(t, MaxOlderThanDays, resMax.OlderThanDays)
	assert.Equal(t, int64(0), resMax.DismissedCount)

	// Validation & error paths
	neg := -1
	_, err = Clear(store, ClearOptions{OlderThanDays: &neg, Now: now})
	assert.ErrorIs(t, err, ErrInvalidFilter)

	tooLarge := MaxOlderThanDays + 1
	_, err = Clear(store, ClearOptions{OlderThanDays: &tooLarge, Now: now})
	assert.ErrorIs(t, err, ErrInvalidFilter)

	_, err = Clear(store, ClearOptions{Provider: "bad-provider", Now: now})
	assert.ErrorIs(t, err, ErrInvalidFilter)

	_, err = Clear(nil, ClearOptions{Now: now})
	assert.ErrorIs(t, err, ErrNilRepository)

	_, err = Clear(&errUnmatchedRepo{UnmatchedOrderRepository: store, clearErr: errors.New("db fail")}, ClearOptions{Now: now})
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrInvalidFilter))
}

func TestFormatDetail_DismissedFallbackWithoutReason(t *testing.T) {
	assert.Equal(t, "original reason · [Soap]", FormatDetail(storage.UnmatchedOrder{
		State:        storage.UnmatchedStateDismissed,
		Reason:       "original reason",
		ItemsSummary: "Soap",
	}))
	assert.Equal(t, "[Soap]", FormatDetail(storage.UnmatchedOrder{
		State:        storage.UnmatchedStateDismissed,
		ItemsSummary: "Soap",
	}))
}

func TestList_LimitZeroIsUnlimitedAndRespectsLimitsAboveMaxLimit(t *testing.T) {
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	entries := make([]storage.UnmatchedOrder, 505)
	for i := range entries {
		entries[i] = storage.UnmatchedOrder{
			OrderID:   "ORD",
			Provider:  "walmart",
			OrderDate: now.AddDate(0, 0, -1),
			State:     storage.UnmatchedStateOpen,
		}
	}
	var gotLimits []int
	stub := &limitRecordingRepo{
		entries: entries,
		onList: func(f storage.UnmatchedFilter) {
			gotLimits = append(gotLimits, f.Limit)
		},
	}

	resZero, err := List(stub, ListOptions{Limit: 0, Now: now})
	require.NoError(t, err)
	assert.Len(t, resZero.Orders, 505)

	resLarge, err := List(stub, ListOptions{Limit: 600, Now: now})
	require.NoError(t, err)
	assert.Len(t, resLarge.Orders, 505)

	assert.Equal(t, []int{0, 600}, gotLimits)
}

type limitRecordingRepo struct {
	storage.UnmatchedOrderRepository
	entries []storage.UnmatchedOrder
	onList  func(storage.UnmatchedFilter)
}

func (l *limitRecordingRepo) ListUnmatchedOrders(f storage.UnmatchedFilter) ([]storage.UnmatchedOrder, error) {
	if l.onList != nil {
		l.onList(f)
	}
	if f.Limit > 0 && len(l.entries) > f.Limit {
		return l.entries[:f.Limit], nil
	}
	return l.entries, nil
}
