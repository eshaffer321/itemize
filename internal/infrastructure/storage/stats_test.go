package storage

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertStatsInvariants(t *testing.T, s *Stats) {
	t.Helper()
	require.NotNil(t, s)
	require.NotNil(t, s.ProviderStats)

	// 1. Mutually exclusive status buckets sum to TotalProcessed.
	bucketSum := s.SuccessCount + s.ProvisionalCount + s.FailedCount +
		s.PendingCount + s.RevertedCount + s.SkippedCount + s.OtherCount
	assert.Equal(t, s.TotalProcessed, bucketSum, "status buckets must sum to TotalProcessed")

	// 2-4. ProviderStats sums match top-level totals.
	var provCount, provSuccess, provProvisional int
	var provAmount float64
	for _, ps := range s.ProviderStats {
		provCount += ps.Count
		provSuccess += ps.SuccessCount
		provProvisional += ps.ProvisionalCount
		provAmount += ps.TotalAmount
	}
	assert.Equal(t, s.TotalProcessed, provCount, "sum(provider.Count) must equal TotalProcessed")
	assert.Equal(t, s.SuccessCount, provSuccess, "sum(provider.SuccessCount) must equal SuccessCount")
	assert.Equal(t, s.ProvisionalCount, provProvisional, "sum(provider.ProvisionalCount) must equal ProvisionalCount")
	assert.InDelta(t, s.TotalAmount, provAmount, 1e-6, "sum(provider.TotalAmount) must equal TotalAmount")

	// 5. AverageOrderAmount uses qualifyingCount = SuccessCount + ProvisionalCount.
	qualifying := s.SuccessCount + s.ProvisionalCount
	if qualifying == 0 {
		assert.Equal(t, 0.0, s.AverageOrderAmount)
	} else {
		assert.InDelta(t, s.TotalAmount/float64(qualifying), s.AverageOrderAmount, 1e-6)
	}
}

func TestGetStats_Parity(t *testing.T) {
	now := time.Now().UTC()

	for _, tc := range []struct {
		name string
		new  func(t *testing.T) Repository
	}{
		{"sqlite", func(t *testing.T) Repository { return newLearnTestStore(t) }},
		{"mock", func(t *testing.T) Repository { return NewMockRepository() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("empty repository", func(t *testing.T) {
				repo := tc.new(t)

				stats30, err := repo.GetStats(30)
				require.NoError(t, err)
				assert.Equal(t, 30, stats30.WindowDays)
				assert.Equal(t, 0, stats30.TotalProcessed)
				assert.Equal(t, 0.0, stats30.AverageOrderAmount)
				assert.Empty(t, stats30.ProviderStats)
				assertStatsInvariants(t, stats30)

				statsAll, err := repo.GetStats(0)
				require.NoError(t, err)
				assert.Equal(t, 0, statsAll.WindowDays)
				assertStatsInvariants(t, statsAll)

				statsNeg, err := repo.GetStats(-5)
				require.NoError(t, err)
				assert.Equal(t, 0, statsNeg.WindowDays)
			})

			t.Run("mixed time windows statuses dry_run and provider casing", func(t *testing.T) {
				repo := tc.new(t)

				records := []*ProcessingRecord{
					// 45-day-old Amazon success (excluded by daysBack=30, included by daysBack=0)
					{
						OrderID: "old-amz", Provider: "Amazon", TransactionID: "tx-1",
						Status: "success", DryRun: false, OrderTotal: 100.00, SplitCount: 2,
						OrderDate: now.AddDate(0, 0, -45), ProcessedAt: now.AddDate(0, 0, -45),
					},
					// Recent mixed-case Amazon success
					{
						OrderID: "new-amz", Provider: "amazon", TransactionID: "tx-2",
						Status: "success", DryRun: false, OrderTotal: 50.00, SplitCount: 3,
						OrderDate: now.AddDate(0, 0, -2), ProcessedAt: now.AddDate(0, 0, -2),
					},
					// Recent Costco provisional (counts in TotalAmount, TotalSplits, AverageOrderAmount)
					{
						OrderID: "new-costco-prov", Provider: "Costco", TransactionID: "tx-3",
						Status: "provisional", DryRun: false, OrderTotal: 80.00, SplitCount: 4,
						OrderDate: now.AddDate(0, 0, -3), ProcessedAt: now.AddDate(0, 0, -3),
					},
					// Recent Target failed (excluded from dollars & splits)
					{
						OrderID: "new-target-fail", Provider: "Target", TransactionID: "tx-4",
						Status: "failed", DryRun: false, OrderTotal: 99.00, SplitCount: 5,
						OrderDate: now.AddDate(0, 0, -4), ProcessedAt: now.AddDate(0, 0, -4),
					},
					// Recent walmart pending (excluded from dollars & splits)
					{
						OrderID: "new-walmart-pend", Provider: "walmart", TransactionID: "tx-5",
						Status: "pending", DryRun: false, OrderTotal: 25.00, SplitCount: 1,
						OrderDate: now.AddDate(0, 0, -5), ProcessedAt: now.AddDate(0, 0, -5),
					},
					// Recent Walmart reverted (excluded from dollars & splits)
					{
						OrderID: "new-walmart-rev", Provider: "Walmart", TransactionID: "tx-6",
						Status: "reverted", DryRun: false, OrderTotal: 60.00, SplitCount: 2,
						OrderDate: now.AddDate(0, 0, -6), ProcessedAt: now.AddDate(0, 0, -6),
					},
					// Recent homedepot skipped
					{
						OrderID: "new-hd-skip", Provider: "homedepot", TransactionID: "tx-7",
						Status: "skipped", DryRun: false, OrderTotal: 15.00, SplitCount: 1,
						OrderDate: now.AddDate(0, 0, -7), ProcessedAt: now.AddDate(0, 0, -7),
					},
					// Recent unknown status & empty provider
					{
						OrderID: "new-other", Provider: "  ", TransactionID: "tx-8",
						Status: "mystery", DryRun: false, OrderTotal: 40.00, SplitCount: 2,
						OrderDate: now.AddDate(0, 0, -8), ProcessedAt: now.AddDate(0, 0, -8),
					},
					// Dry-run with status='success' -> ONLY DryRunCount
					{
						OrderID: "dry-run-success", Provider: "Amazon", TransactionID: "tx-9",
						Status: "success", DryRun: true, OrderTotal: 500.00, SplitCount: 10,
						OrderDate: now.AddDate(0, 0, -1), ProcessedAt: now.AddDate(0, 0, -1),
					},
				}
				for _, r := range records {
					require.NoError(t, repo.SaveRecord(r))
				}

				// 30-day window: excludes old-amz; dry-run counted only in DryRunCount
				s30, err := repo.GetStats(30)
				require.NoError(t, err)
				assert.Equal(t, 30, s30.WindowDays)
				assert.Equal(t, 7, s30.TotalProcessed)
				assert.Equal(t, 1, s30.SuccessCount)
				assert.Equal(t, 1, s30.ProvisionalCount)
				assert.Equal(t, 1, s30.FailedCount)
				assert.Equal(t, 1, s30.PendingCount)
				assert.Equal(t, 1, s30.RevertedCount)
				assert.Equal(t, 1, s30.SkippedCount)
				assert.Equal(t, 1, s30.OtherCount)
				assert.Equal(t, 1, s30.DryRunCount)
				assert.InDelta(t, 130.00, s30.TotalAmount, 1e-6)
				assert.InDelta(t, 65.00, s30.AverageOrderAmount, 1e-6)
				assert.Equal(t, 7, s30.TotalSplits)
				assert.Equal(t, ProviderStats{Count: 1, SuccessCount: 1, TotalAmount: 50.00}, s30.ProviderStats["amazon"])
				assert.Equal(t, ProviderStats{Count: 1, ProvisionalCount: 1, TotalAmount: 80.00}, s30.ProviderStats["costco"])
				assert.Equal(t, ProviderStats{Count: 2}, s30.ProviderStats["walmart"])
				assert.Equal(t, ProviderStats{Count: 1}, s30.ProviderStats["target"])
				assert.Equal(t, ProviderStats{Count: 1}, s30.ProviderStats["homedepot"])
				assert.Equal(t, ProviderStats{Count: 1}, s30.ProviderStats["unknown"])
				assertStatsInvariants(t, s30)

				// All-time window: includes old-amz in both top-level and provider_stats
				sAll, err := repo.GetStats(0)
				require.NoError(t, err)
				assert.Equal(t, 0, sAll.WindowDays)
				assert.Equal(t, 8, sAll.TotalProcessed)
				assert.Equal(t, 2, sAll.SuccessCount)
				assert.Equal(t, 1, sAll.ProvisionalCount)
				assert.Equal(t, 1, sAll.DryRunCount)
				assert.InDelta(t, 230.00, sAll.TotalAmount, 1e-6)
				assert.InDelta(t, 230.00/3.0, sAll.AverageOrderAmount, 1e-6)
				assert.Equal(t, 9, sAll.TotalSplits)
				assert.Equal(t, ProviderStats{Count: 2, SuccessCount: 2, TotalAmount: 150.00}, sAll.ProviderStats["amazon"])
				assertStatsInvariants(t, sAll)

				// Huge daysBack must not overflow AddDate into a future cutoff
				for _, huge := range []int{1_000_000_000, math.MaxInt} {
					sHuge, err := repo.GetStats(huge)
					require.NoError(t, err)
					assert.Equal(t, huge, sHuge.WindowDays)
					assert.Equal(t, 8, sHuge.TotalProcessed)
					assert.InDelta(t, 230.00, sHuge.TotalAmount, 1e-6)
					assertStatsInvariants(t, sHuge)
				}
			})
		})
	}
}

func TestGetStats_MockErrorInjection(t *testing.T) {
	m := NewMockRepository()
	m.GetStatsErr = errors.New("boom")
	_, err := m.GetStats(30)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")
}

func TestStorage_GetStats_ClosedDBReturnsError(t *testing.T) {
	s := newLearnTestStore(t)
	require.NoError(t, s.Close())
	_, err := s.GetStats(30)
	require.Error(t, err)
}

func TestStorage_GetStats_MixedTimestampsAndDST(t *testing.T) {
	s := newLearnTestStore(t)
	now := time.Now().UTC()
	cutoff := now.AddDate(0, 0, -30)

	mst := time.FixedZone("MST", -7*3600)
	mdt := time.FixedZone("MDT", -6*3600)

	// 1. _time_format=sqlite (-07:00 MST and -06:00 MDT) right around cutoff
	inMST := cutoff.Add(2 * time.Hour).In(mst).Format("2006-01-02 15:04:05-07:00")
	outMST := cutoff.Add(-2 * time.Hour).In(mst).Format("2006-01-02 15:04:05-07:00")
	inMDT := cutoff.Add(3 * time.Hour).In(mdt).Format("2006-01-02 15:04:05-07:00")

	// 2. RFC3339 (Z and +02:00)
	inRFCZ := cutoff.Add(1 * time.Hour).UTC().Format(time.RFC3339)
	plus2 := time.FixedZone("CEST", 2*3600)
	outRFCPlus2 := cutoff.Add(-1 * time.Hour).In(plus2).Format(time.RFC3339)

	// 3. Legacy Go named-zone string with monotonic clock suffix
	inLegacyNamed := cutoff.Add(4*time.Hour).In(mst).Format("2006-01-02 15:04:05.999999 -0700 MST") + " m=+1.0"
	outLegacyNamed := cutoff.Add(-4*time.Hour).In(mst).Format("2006-01-02 15:04:05.999999 -0700 MST") + " m=+1.0"

	rows := []struct {
		id  string
		ts  string
		amt float64
	}{
		{"in-mst", inMST, 10},
		{"out-mst", outMST, 100},
		{"in-mdt", inMDT, 20},
		{"in-rfcz", inRFCZ, 30},
		{"out-rfc2", outRFCPlus2, 100},
		{"in-legacy", inLegacyNamed, 40},
		{"out-legacy", outLegacyNamed, 100},
	}
	for _, r := range rows {
		_, err := s.db.Exec(
			`INSERT INTO processing_records (order_id, provider, processed_at, status, dry_run, order_total, split_count) VALUES (?, 'amazon', ?, 'success', 0, ?, 1)`,
			r.id, r.ts, r.amt,
		)
		require.NoError(t, err, r.id)
	}
	// 4. SQLite datetime('now')
	_, err := s.db.Exec(
		`INSERT INTO processing_records (order_id, provider, processed_at, status, dry_run, order_total, split_count) VALUES ('in-sqlite-now', 'amazon', datetime('now'), 'success', 0, 50, 1)`,
	)
	require.NoError(t, err)

	s30, err := s.GetStats(30)
	require.NoError(t, err)
	assert.Equal(t, 5, s30.TotalProcessed)
	assert.Equal(t, 5, s30.SuccessCount)
	assert.InDelta(t, 150.0, s30.TotalAmount, 1e-6)
	assertStatsInvariants(t, s30)

	sAll, err := s.GetStats(0)
	require.NoError(t, err)
	assert.Equal(t, 8, sAll.TotalProcessed)
	assert.InDelta(t, 450.0, sAll.TotalAmount, 1e-6)
	assertStatsInvariants(t, sAll)
}

func TestStorage_GetStats_LegacyNullColumns(t *testing.T) {
	s := newLearnTestStore(t)
	_, err := s.db.Exec(`INSERT INTO processing_records (order_id, provider, processed_at, status, dry_run, order_total, split_count) VALUES ('legacy-null', NULL, NULL, 'unknown', NULL, NULL, NULL)`)
	require.NoError(t, err)

	sAll, err := s.GetStats(0)
	require.NoError(t, err)
	assert.Equal(t, 1, sAll.TotalProcessed)
	assert.Equal(t, 1, sAll.OtherCount)
	assert.Equal(t, 0, sAll.DryRunCount)
	assert.Equal(t, ProviderStats{Count: 1}, sAll.ProviderStats["unknown"])
	assertStatsInvariants(t, sAll)

	s30, err := s.GetStats(30)
	require.NoError(t, err)
	assert.Equal(t, 0, s30.TotalProcessed)
	assert.Empty(t, s30.ProviderStats)
	assertStatsInvariants(t, s30)
}

func TestStorage_GetStats_RevertedOrderExcludesDollarsAndSplits(t *testing.T) {
	s := newLearnTestStore(t)
	now := time.Now().UTC()

	require.NoError(t, s.SaveRecord(&ProcessingRecord{
		OrderID:       "rev-1",
		Provider:      "walmart",
		TransactionID: "tx-rev-1",
		Status:        "success",
		DryRun:        false,
		OrderTotal:    120.00,
		SplitCount:    3,
		OrderDate:     now,
		ProcessedAt:   now,
	}))
	require.NoError(t, s.MarkOrderReverted("rev-1", "test"))

	stats, err := s.GetStats(30)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.TotalProcessed)
	assert.Equal(t, 1, stats.RevertedCount)
	assert.Equal(t, 0, stats.SuccessCount)
	assert.Equal(t, 0.0, stats.TotalAmount)
	assert.Equal(t, 0.0, stats.AverageOrderAmount)
	assert.Equal(t, 0, stats.TotalSplits)
	assert.True(t, math.Abs(stats.ProviderStats["walmart"].TotalAmount) < 1e-9)
	assertStatsInvariants(t, stats)
}
