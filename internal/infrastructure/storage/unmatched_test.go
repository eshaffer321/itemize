package storage

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func runUnmatchedRepositorySuite(t *testing.T, newRepo func(t *testing.T) Repository) {
	t.Helper()

	t.Run("insert, increment attempts, preserve first_seen_at", func(t *testing.T) {
		repo := newRepo(t)
		t1 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
		t2 := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
		orderDate := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)

		missing, err := repo.GetUnmatchedOrder("ORD-MISSING")
		require.NoError(t, err)
		assert.Nil(t, missing)

		err = repo.RecordUnmatchedOrder(&UnmatchedOrder{
			OrderID:              "ORD-100",
			Provider:             "Walmart",
			Account:              "",
			OrderDate:            orderDate,
			OrderTotal:           84.19,
			ExpectedAmount:       84.19,
			ItemCount:            4,
			ItemsSummary:         "Milk, Eggs (+2 more)",
			Reason:               "no matching transaction found",
			MatchDiagnosticsJSON: `{"candidate_count":0}`,
			FirstSeenAt:          t1,
			LastSeenAt:           t1,
		})
		require.NoError(t, err)

		got, err := repo.GetUnmatchedOrder("ORD-100")
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "walmart", got.Provider, "provider should normalize to lowercase")
		assert.Equal(t, UnmatchedStateOpen, got.State)
		assert.Equal(t, 1, got.AttemptCount)
		assert.True(t, got.FirstSeenAt.Equal(t1))
		assert.True(t, got.LastSeenAt.Equal(t1))
		assert.Equal(t, "Milk, Eggs (+2 more)", got.ItemsSummary)

		// Second observation increments attempt_count, updates last_seen_at + reason, keeps first_seen_at.
		err = repo.RecordUnmatchedOrder(&UnmatchedOrder{
			OrderID:              "ORD-100",
			Provider:             "walmart",
			OrderDate:            orderDate,
			OrderTotal:           84.19,
			ExpectedAmount:       74.19,
			ItemCount:            4,
			ItemsSummary:         "Milk, Eggs (+2 more)",
			Reason:               "no matching transaction found for ledger amount",
			MatchDiagnosticsJSON: `{"candidate_count":1}`,
			FirstSeenAt:          t2,
			LastSeenAt:           t2,
		})
		require.NoError(t, err)

		got2, err := repo.GetUnmatchedOrder("ORD-100")
		require.NoError(t, err)
		require.NotNil(t, got2)
		assert.Equal(t, 2, got2.AttemptCount)
		assert.True(t, got2.FirstSeenAt.Equal(t1), "first_seen_at must not be overwritten")
		assert.True(t, got2.LastSeenAt.Equal(t2))
		assert.Equal(t, "no matching transaction found for ledger amount", got2.Reason)
		assert.Equal(t, `{"candidate_count":1}`, got2.MatchDiagnosticsJSON)
		assert.InDelta(t, 74.19, got2.ExpectedAmount, 0.001)

		// Re-recording with the same reason and empty diagnostics preserves diagnostics.
		t3 := t2.Add(time.Hour)
		require.NoError(t, repo.RecordUnmatchedOrder(&UnmatchedOrder{
			OrderID:        "ORD-100",
			Provider:       "walmart",
			OrderDate:      orderDate,
			OrderTotal:     84.19,
			ExpectedAmount: 74.19,
			ItemCount:      4,
			ItemsSummary:   "Milk, Eggs (+2 more)",
			Reason:         "no matching transaction found for ledger amount",
			FirstSeenAt:    t3,
			LastSeenAt:     t3,
		}))
		got3, err := repo.GetUnmatchedOrder("ORD-100")
		require.NoError(t, err)
		assert.Equal(t, `{"candidate_count":1}`, got3.MatchDiagnosticsJSON)

		// Switching to a different reason without diagnostics clears obsolete diagnostics.
		t4 := t3.Add(time.Hour)
		require.NoError(t, repo.RecordUnmatchedOrder(&UnmatchedOrder{
			OrderID:        "ORD-100",
			Provider:       "walmart",
			OrderDate:      orderDate,
			OrderTotal:     84.19,
			ExpectedAmount: 74.19,
			ItemCount:      4,
			ItemsSummary:   "Milk, Eggs (+2 more)",
			Reason:         "waiting for all charges to post before merging",
			FirstSeenAt:    t4,
			LastSeenAt:     t4,
		}))
		got4, err := repo.GetUnmatchedOrder("ORD-100")
		require.NoError(t, err)
		assert.Equal(t, "waiting for all charges to post before merging", got4.Reason)
		assert.Empty(t, got4.MatchDiagnosticsJSON, "obsolete diagnostics must clear when reason changes")
	})

	t.Run("dismissed state preserved on re-record unless ResetDismissed", func(t *testing.T) {
		repo := newRepo(t)
		now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
		orderDate := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)

		require.NoError(t, repo.RecordUnmatchedOrder(&UnmatchedOrder{
			OrderID:     "ORD-DISMISS",
			Provider:    "amazon",
			Account:     "wife",
			OrderDate:   orderDate,
			OrderTotal:  31.40,
			Reason:      "no matching transaction found",
			FirstSeenAt: now,
			LastSeenAt:  now,
		}))

		updated, err := repo.DismissUnmatchedOrder("ORD-DISMISS", "paid on unlinked card", now.Add(time.Hour))
		require.NoError(t, err)
		assert.True(t, updated)

		notFound, err := repo.DismissUnmatchedOrder("NO-SUCH-ORDER", "reason", now)
		require.NoError(t, err)
		assert.False(t, notFound)

		// Regular sync sees the order again: must stay dismissed!
		require.NoError(t, repo.RecordUnmatchedOrder(&UnmatchedOrder{
			OrderID:     "ORD-DISMISS",
			Provider:    "amazon",
			Account:     "wife",
			OrderDate:   orderDate,
			OrderTotal:  31.40,
			Reason:      "no matching transaction found",
			FirstSeenAt: now.Add(2 * time.Hour),
			LastSeenAt:  now.Add(2 * time.Hour),
		}))

		got, err := repo.GetUnmatchedOrder("ORD-DISMISS")
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, UnmatchedStateDismissed, got.State)
		assert.Equal(t, "paid on unlinked card", got.DismissedReason)

		// Force sync (-force) sets ResetDismissed: re-opens entry!
		require.NoError(t, repo.RecordUnmatchedOrder(&UnmatchedOrder{
			OrderID:        "ORD-DISMISS",
			Provider:       "amazon",
			Account:        "wife",
			OrderDate:      orderDate,
			OrderTotal:     31.40,
			Reason:         "no matching transaction found",
			FirstSeenAt:    now.Add(3 * time.Hour),
			LastSeenAt:     now.Add(3 * time.Hour),
			ResetDismissed: true,
		}))

		reopened, err := repo.GetUnmatchedOrder("ORD-DISMISS")
		require.NoError(t, err)
		require.NotNil(t, reopened)
		assert.Equal(t, UnmatchedStateOpen, reopened.State)
		assert.Empty(t, reopened.DismissedReason)
	})

	t.Run("resolve marks entry resolved and blocks accidental re-open", func(t *testing.T) {
		repo := newRepo(t)
		now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)

		// Resolving an order never seen as unmatched is a safe no-op.
		require.NoError(t, repo.ResolveUnmatchedOrder("NEVER-UNMATCHED", "tx-1", now))

		require.NoError(t, repo.RecordUnmatchedOrder(&UnmatchedOrder{
			OrderID:     "ORD-RESOLVE",
			Provider:    "costco",
			OrderDate:   now.AddDate(0, 0, -3),
			OrderTotal:  142.50,
			Reason:      "no matching transaction found",
			FirstSeenAt: now,
			LastSeenAt:  now,
		}))

		resolvedAt := now.Add(24 * time.Hour)
		require.NoError(t, repo.ResolveUnmatchedOrder("ORD-RESOLVE", "tx-999", resolvedAt))

		got, err := repo.GetUnmatchedOrder("ORD-RESOLVE")
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, UnmatchedStateResolved, got.State)
		assert.Equal(t, "tx-999", got.ResolvedTransactionID)
		require.NotNil(t, got.ResolvedAt)
		assert.True(t, got.ResolvedAt.Equal(resolvedAt))

		// Accidental non-force RecordUnmatchedOrder must not clobber resolved state.
		require.NoError(t, repo.RecordUnmatchedOrder(&UnmatchedOrder{
			OrderID:     "ORD-RESOLVE",
			Provider:    "costco",
			OrderDate:   now.AddDate(0, 0, -3),
			OrderTotal:  142.50,
			Reason:      "no matching transaction found",
			FirstSeenAt: resolvedAt.Add(time.Hour),
			LastSeenAt:  resolvedAt.Add(time.Hour),
		}))
		stillResolved, err := repo.GetUnmatchedOrder("ORD-RESOLVE")
		require.NoError(t, err)
		assert.Equal(t, UnmatchedStateResolved, stillResolved.State)
	})

	t.Run("list filters and bulk dismiss", func(t *testing.T) {
		repo := newRepo(t)
		now := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)

		entries := []*UnmatchedOrder{
			{
				OrderID:     "OLD-WALMART",
				Provider:    "walmart",
				OrderDate:   now.AddDate(0, 0, -20),
				OrderTotal:  80.00,
				Reason:      "no matching transaction found",
				FirstSeenAt: now,
				LastSeenAt:  now,
			},
			{
				OrderID:     "STALE-AMZ-WIFE",
				Provider:    "amazon",
				Account:     "wife",
				OrderDate:   now.AddDate(0, 0, -8),
				OrderTotal:  35.00,
				Reason:      "no matching transaction found",
				FirstSeenAt: now,
				LastSeenAt:  now,
			},
			{
				OrderID:     "STALE-AMZ-MAIN",
				Provider:    "amazon",
				Account:     "personal",
				OrderDate:   now.AddDate(0, 0, -7),
				OrderTotal:  50.00,
				Reason:      "no matching transaction found",
				FirstSeenAt: now,
				LastSeenAt:  now,
			},
			{
				OrderID:     "FRESH-COSTCO",
				Provider:    "costco",
				OrderDate:   now.AddDate(0, 0, -2),
				OrderTotal:  120.00,
				Reason:      "payment pending",
				FirstSeenAt: now,
				LastSeenAt:  now,
			},
		}
		for _, e := range entries {
			require.NoError(t, repo.RecordUnmatchedOrder(e))
		}

		// Stale (>5d old) open orders, ordered oldest first.
		staleCutoff := now.AddDate(0, 0, -5)
		stale, err := repo.ListUnmatchedOrders(UnmatchedFilter{
			State:     UnmatchedStateOpen,
			OlderThan: staleCutoff,
		})
		require.NoError(t, err)
		require.Len(t, stale, 3)
		assert.Equal(t, "OLD-WALMART", stale[0].OrderID)
		assert.Equal(t, "STALE-AMZ-WIFE", stale[1].OrderID)
		assert.Equal(t, "STALE-AMZ-MAIN", stale[2].OrderID)

		// Filter by provider + exact account.
		amzWife, err := repo.ListUnmatchedOrders(UnmatchedFilter{
			State:      UnmatchedStateOpen,
			Provider:   "amazon",
			Account:    "wife",
			HasAccount: true,
		})
		require.NoError(t, err)
		require.Len(t, amzWife, 1)
		assert.Equal(t, "STALE-AMZ-WIFE", amzWife[0].OrderID)

		// Bulk dismiss older than 15 days.
		dismissedCount, err := repo.DismissUnmatchedOrders(UnmatchedFilter{
			OlderThan: now.AddDate(0, 0, -15),
		}, "aged out", now)
		require.NoError(t, err)
		assert.Equal(t, int64(1), dismissedCount)

		remainingOpen, err := repo.ListUnmatchedOrders(UnmatchedFilter{State: UnmatchedStateOpen})
		require.NoError(t, err)
		assert.Len(t, remainingOpen, 3)
	})

	t.Run("age-based filters exclude zero OrderDate while unrestricted clear includes it", func(t *testing.T) {
		repo := newRepo(t)
		now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)

		require.NoError(t, repo.RecordUnmatchedOrder(&UnmatchedOrder{
			OrderID:    "HD-ZERO-DATE",
			Provider:   "homedepot",
			OrderTotal: 29.99,
			Reason:     "no match",
		}))
		require.NoError(t, repo.RecordUnmatchedOrder(&UnmatchedOrder{
			OrderID:    "WMT-OLD",
			Provider:   "walmart",
			OrderDate:  now.AddDate(0, 0, -10),
			OrderTotal: 19.99,
			Reason:     "no match",
		}))

		older, err := repo.ListUnmatchedOrders(UnmatchedFilter{
			State:     UnmatchedStateOpen,
			OlderThan: now.AddDate(0, 0, -5),
		})
		require.NoError(t, err)
		require.Len(t, older, 1)
		assert.Equal(t, "WMT-OLD", older[0].OrderID)

		dismissed, err := repo.DismissUnmatchedOrders(UnmatchedFilter{
			OlderThan: now.AddDate(0, 0, -5),
		}, "stale", now)
		require.NoError(t, err)
		assert.Equal(t, int64(1), dismissed)

		stillOpen, err := repo.ListUnmatchedOrders(UnmatchedFilter{State: UnmatchedStateOpen})
		require.NoError(t, err)
		require.Len(t, stillOpen, 1)
		assert.Equal(t, "HD-ZERO-DATE", stillOpen[0].OrderID)

		// Unrestricted bulk dismiss (zero OlderThan) still clears zero-date orders.
		clearedAll, err := repo.DismissUnmatchedOrders(UnmatchedFilter{}, "clear all", now)
		require.NoError(t, err)
		assert.Equal(t, int64(1), clearedAll)
	})
}

func TestUnmatchedOrders_SQLite(t *testing.T) {
	runUnmatchedRepositorySuite(t, func(t *testing.T) Repository {
		tmpDB := createTempDB(t)
		t.Cleanup(func() { _ = os.Remove(tmpDB) })
		store, err := NewStorage(tmpDB)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		return store
	})
}

func TestUnmatchedOrders_MockRepository(t *testing.T) {
	runUnmatchedRepositorySuite(t, func(t *testing.T) Repository {
		return NewMockRepository()
	})
}
