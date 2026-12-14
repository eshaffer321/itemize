package storage

import (
	"database/sql"
	"strings"
	"time"
)

// statsAccumulator aggregates processing_records rows into Stats identically
// for SQLite Storage and MockRepository.
type statsAccumulator struct {
	stats           *Stats
	hasCutoff       bool
	cutoff          time.Time
	qualifyingCount int
}

func newStatsAccumulator(daysBack int, now time.Time) *statsAccumulator {
	windowDays := 0
	var cutoff time.Time
	hasCutoff := daysBack > 0
	if hasCutoff {
		windowDays = daysBack
		if daysBack > 365000 {
			// Avoid int64 overflow in AddDate for huge daysBack values while
			// preserving hasCutoff so NULL/zero timestamps remain excluded.
			cutoff = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
		} else {
			cutoff = now.UTC().AddDate(0, 0, -daysBack)
		}
	}
	return &statsAccumulator{
		stats: &Stats{
			WindowDays:    windowDays,
			ProviderStats: make(map[string]ProviderStats),
		},
		hasCutoff: hasCutoff,
		cutoff:    cutoff,
	}
}

func (a *statsAccumulator) add(provider, status string, dryRun bool, orderTotal float64, splitCount int, processedAt sql.NullTime) {
	if a.hasCutoff {
		if !processedAt.Valid || processedAt.Time.IsZero() || processedAt.Time.Before(a.cutoff) {
			return
		}
	}

	if dryRun {
		a.stats.DryRunCount++
		return
	}

	normProvider := strings.ToLower(strings.TrimSpace(provider))
	if normProvider == "" {
		normProvider = "unknown"
	}
	normStatus := strings.ToLower(strings.TrimSpace(status))

	a.stats.TotalProcessed++
	ps := a.stats.ProviderStats[normProvider]
	ps.Count++

	switch normStatus {
	case "success":
		a.stats.SuccessCount++
		ps.SuccessCount++
		a.stats.TotalAmount += orderTotal
		ps.TotalAmount += orderTotal
		a.stats.TotalSplits += splitCount
		a.qualifyingCount++
	case "provisional":
		a.stats.ProvisionalCount++
		ps.ProvisionalCount++
		a.stats.TotalAmount += orderTotal
		ps.TotalAmount += orderTotal
		a.stats.TotalSplits += splitCount
		a.qualifyingCount++
	case "failed":
		a.stats.FailedCount++
	case "pending":
		a.stats.PendingCount++
	case "reverted":
		a.stats.RevertedCount++
	case "skipped":
		a.stats.SkippedCount++
	default:
		a.stats.OtherCount++
	}

	a.stats.ProviderStats[normProvider] = ps
}

func (a *statsAccumulator) finish() *Stats {
	if a.qualifyingCount > 0 {
		a.stats.AverageOrderAmount = a.stats.TotalAmount / float64(a.qualifyingCount)
	}
	return a.stats
}
