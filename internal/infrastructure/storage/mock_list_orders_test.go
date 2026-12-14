package storage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMockRepository_ListOrders_FiltersAndSorting(t *testing.T) {
	repo := NewMockRepository()
	now := time.Now().UTC().Truncate(time.Second)

	records := []*ProcessingRecord{
		{
			OrderID:     "ORD-A",
			Provider:    "Walmart",
			Status:      "success",
			OrderDate:   now.AddDate(0, 0, -2),
			ProcessedAt: now.Add(-2 * time.Hour),
			OrderTotal:  50.00,
		},
		{
			OrderID:     "ORD-B",
			Provider:    "walmart",
			Status:      "failed",
			OrderDate:   now.AddDate(0, 0, -2), // same date as ORD-A to exercise tie-breaker
			ProcessedAt: now.Add(-2 * time.Hour),
			OrderTotal:  50.00, // same total as ORD-A to exercise tie-breaker
		},
		{
			OrderID:     "ORD-C",
			Provider:    "Target",
			Status:      "pending",
			OrderDate:   now.AddDate(0, 0, -1),
			ProcessedAt: now.Add(-1 * time.Hour),
			OrderTotal:  25.00,
		},
		{
			OrderID:     "ORD-OLD",
			Provider:    "Costco",
			Status:      "success",
			OrderDate:   now.AddDate(0, 0, -30),
			ProcessedAt: now.AddDate(0, 0, -29),
			OrderTotal:  100.00,
		},
	}
	for _, r := range records {
		require.NoError(t, repo.SaveRecord(r))
	}

	// Case-insensitive provider + status
	res, err := repo.ListOrders(OrderFilters{Provider: "walmart", Status: "SUCCESS"})
	require.NoError(t, err)
	assert.Equal(t, 1, res.TotalCount)
	require.Len(t, res.Orders, 1)
	assert.Equal(t, "ORD-A", res.Orders[0].OrderID)

	// DaysBack excludes ORD-OLD
	res, err = repo.ListOrders(OrderFilters{DaysBack: 7, OrderBy: "date", OrderDesc: false})
	require.NoError(t, err)
	assert.Equal(t, 3, res.TotalCount)
	assert.Equal(t, "ORD-A", res.Orders[0].OrderID)
	assert.Equal(t, "ORD-B", res.Orders[1].OrderID)
	assert.Equal(t, "ORD-C", res.Orders[2].OrderID)

	// Sort by total ascending and descending
	resAsc, err := repo.ListOrders(OrderFilters{OrderBy: "total", OrderDesc: false})
	require.NoError(t, err)
	require.Len(t, resAsc.Orders, 4)
	assert.Equal(t, "ORD-C", resAsc.Orders[0].OrderID)
	assert.Equal(t, "ORD-OLD", resAsc.Orders[3].OrderID)

	resDesc, err := repo.ListOrders(OrderFilters{OrderBy: "total", OrderDesc: true})
	require.NoError(t, err)
	assert.Equal(t, "ORD-OLD", resDesc.Orders[0].OrderID)

	// Sort by processed_at descending with limit clamping and offset
	resLimit, err := repo.ListOrders(OrderFilters{OrderBy: "processed_at", OrderDesc: true, Limit: 1000})
	require.NoError(t, err)
	assert.Equal(t, 500, resLimit.Limit)
	assert.Equal(t, "ORD-C", resLimit.Orders[0].OrderID)

	resOffset, err := repo.ListOrders(OrderFilters{Offset: 100, Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, resOffset.Orders)
	assert.Equal(t, 4, resOffset.TotalCount)

	// Search substring
	resSearch, err := repo.ListOrders(OrderFilters{Search: "old"})
	require.NoError(t, err)
	require.Len(t, resSearch.Orders, 1)
	assert.Equal(t, "ORD-OLD", resSearch.Orders[0].OrderID)
}

func TestEscapeLikePattern(t *testing.T) {
	assert.Equal(t, `plain`, escapeLikePattern(`plain`))
	assert.Equal(t, `a\_b\%c\\d`, escapeLikePattern(`a_b%c\d`))
}

func TestMockRepository_NegativeOffsetAndLedgerLimitClamping(t *testing.T) {
	repo := NewMockRepository()
	require.NoError(t, repo.SaveRecord(&ProcessingRecord{
		OrderID:  "ORD-1",
		Provider: "walmart",
		Status:   "success",
	}))
	err := repo.SaveLedger(&OrderLedger{
		OrderID:     "ORD-1",
		Provider:    "walmart",
		LedgerState: LedgerStateCharged,
	})
	require.NoError(t, err)

	ordRes, err := repo.ListOrders(OrderFilters{Limit: -5, Offset: -5})
	require.NoError(t, err)
	assert.Equal(t, 50, ordRes.Limit)
	assert.Equal(t, 0, ordRes.Offset)
	assert.Len(t, ordRes.Orders, 1)

	ledRes, err := repo.ListLedgers(LedgerFilters{Limit: -1, Offset: -5})
	require.NoError(t, err)
	assert.Equal(t, 50, ledRes.Limit)
	assert.Equal(t, 0, ledRes.Offset)
	assert.Len(t, ledRes.Ledgers, 1)

	ledMax, err := repo.ListLedgers(LedgerFilters{Limit: 1000})
	require.NoError(t, err)
	assert.Equal(t, 500, ledMax.Limit)

	for i := 0; i < 501; i++ {
		require.NoError(t, repo.SaveLedger(&OrderLedger{
			OrderID:     "ORD-BULK",
			Provider:    "walmart",
			LedgerState: LedgerStateCharged,
		}))
	}
	ledCapped, err := repo.ListLedgers(LedgerFilters{Limit: 1000})
	require.NoError(t, err)
	assert.Equal(t, 500, ledCapped.Limit)
	assert.Len(t, ledCapped.Ledgers, 500)
	assert.Equal(t, 502, ledCapped.TotalCount)
}
