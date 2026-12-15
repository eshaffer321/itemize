// Package status builds offline dashboard and CLI status summaries from local
// SQLite sync runs, processing records, and unmatched orders.
package status

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	appsync "github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

const (
	// DefaultDays is the default lookback window for pending, provisional, and
	// failed orders when no lookback window is specified.
	DefaultDays = 30
	// MaxDays is the maximum lookback window accepted by HTTP status callers.
	MaxDays = 3650
	// DefaultRunsLookback is the number of recent sync runs scanned to find
	// each provider's latest run.
	DefaultRunsLookback = 100
	// DefaultOrderLimit caps each per-status order list returned in a report.
	DefaultOrderLimit = 500
)

// Repository is the offline storage subset needed to assemble status reports.
type Repository interface {
	storage.OrderRepository
	storage.SyncRunRepository
	storage.UnmatchedOrderRepository
}

// Options configures a status report query.
type Options struct {
	Provider         string
	Days             int
	Now              time.Time
	IncludeUnmatched bool
}

// Report aggregates recent sync runs, attention-needed orders, and summary
// counts from local SQLite storage.
type Report struct {
	Provider          string
	Days              int
	LastRuns          []ProviderRunStatus
	PendingOrders     []OrderSummary
	ProvisionalOrders []OrderSummary
	FailedOrders      []OrderSummary
	Counts            Counts
}

// Counts summarizes attention-needed order and unmatched queue totals.
type Counts struct {
	Pending        int
	Provisional    int
	Failed         int
	UnmatchedOpen  int
	UnmatchedStale int
}

// ProviderRunStatus captures the most recent sync run for a provider.
type ProviderRunStatus struct {
	Provider        string `json:"provider"`
	RunID           int64  `json:"run_id"`
	StartedAt       string `json:"started_at"`
	CompletedAt     string `json:"completed_at,omitempty"`
	Status          string `json:"status"`
	DryRun          bool   `json:"dry_run"`
	OrdersFound     int    `json:"orders_found"`
	OrdersProcessed int    `json:"orders_processed"`
	OrdersSkipped   int    `json:"orders_skipped"`
	OrdersErrored   int    `json:"orders_errored"`
}

// OrderSummary is a concise order row for CLI and HTTP status summaries.
type OrderSummary struct {
	OrderID       string
	Provider      string
	OrderDate     time.Time
	ProcessedAt   time.Time
	OrderTotal    float64
	Status        string
	Reason        string
	TransactionID string
	DryRun        bool
}

// FormattedOrderSummary is the serialized order row shared by CLI and HTTP
// status responses.
type FormattedOrderSummary struct {
	OrderID       string  `json:"order_id"`
	Provider      string  `json:"provider"`
	OrderDate     string  `json:"order_date"`
	ProcessedAt   string  `json:"processed_at"`
	OrderTotal    float64 `json:"order_total"`
	Status        string  `json:"status"`
	Reason        string  `json:"reason,omitempty"`
	TransactionID string  `json:"transaction_id,omitempty"`
	DryRun        bool    `json:"dry_run,omitempty"`
}

// FormatDate formats a non-zero time as YYYY-MM-DD, returning "" for zero values.
func FormatDate(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("2006-01-02")
}

// FormatRFC3339UTC formats a non-zero time as UTC RFC3339, returning "" for zero values.
func FormatRFC3339UTC(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// FormatOrderSummaries converts OrderSummary rows into their shared JSON wire
// representation, letting CLI and HTTP callers supply their own ProcessedAt
// timestamp layout and optional Reason transformation.
func FormatOrderSummaries(
	summaries []OrderSummary,
	formatProcessedAt func(time.Time) string,
	formatReason func(string) string,
) []FormattedOrderSummary {
	out := make([]FormattedOrderSummary, 0, len(summaries))
	for _, s := range summaries {
		processedAt := ""
		if formatProcessedAt != nil {
			processedAt = formatProcessedAt(s.ProcessedAt)
		}
		reason := s.Reason
		if formatReason != nil {
			reason = formatReason(reason)
		}
		out = append(out, FormattedOrderSummary{
			OrderID:       s.OrderID,
			Provider:      s.Provider,
			OrderDate:     FormatDate(s.OrderDate),
			ProcessedAt:   processedAt,
			OrderTotal:    s.OrderTotal,
			Status:        s.Status,
			Reason:        reason,
			TransactionID: s.TransactionID,
			DryRun:        s.DryRun,
		})
	}
	return out
}

// Build queries repo offline and assembles a Report for opts.
func Build(repo Repository, opts Options) (Report, error) {
	if repo == nil {
		return Report{}, errors.New("status repository is nil")
	}
	if opts.Days < 0 {
		return Report{}, fmt.Errorf("days must be >= 0 (got %d)", opts.Days)
	}

	provider := strings.TrimSpace(opts.Provider)
	key := targets.NormalizeProviderKey(provider)
	now := opts.Now.UTC()
	if opts.Now.IsZero() {
		now = time.Now().UTC()
	}

	runsRes, err := repo.ListSyncRuns(storage.SyncRunFilters{
		Provider: provider,
		Limit:    DefaultRunsLookback,
	})
	if err != nil {
		return Report{}, fmt.Errorf("list sync runs: %w", err)
	}
	var runs []storage.SyncRun
	if runsRes != nil {
		runs = runsRes.Runs
	}

	pendingRes, err := repo.ListOrders(storage.OrderFilters{
		Provider:  key,
		Status:    "pending",
		DaysBack:  opts.Days,
		Limit:     DefaultOrderLimit,
		OrderBy:   "date",
		OrderDesc: true,
	})
	if err != nil {
		return Report{}, fmt.Errorf("list pending orders: %w", err)
	}

	provisionalRes, err := repo.ListOrders(storage.OrderFilters{
		Provider:  key,
		Status:    "provisional",
		DaysBack:  opts.Days,
		Limit:     DefaultOrderLimit,
		OrderBy:   "date",
		OrderDesc: true,
	})
	if err != nil {
		return Report{}, fmt.Errorf("list provisional orders: %w", err)
	}

	failedRes, err := repo.ListOrders(storage.OrderFilters{
		Provider:  key,
		Status:    "failed",
		DaysBack:  opts.Days,
		Limit:     DefaultOrderLimit,
		OrderBy:   "processed_at",
		OrderDesc: true,
	})
	if err != nil {
		return Report{}, fmt.Errorf("list failed orders: %w", err)
	}

	var unmatchedSummary appsync.OpenUnmatchedSummary
	if opts.IncludeUnmatched {
		unmatchedSummary, err = appsync.SummarizeOpenUnmatched(repo, key, now)
		if err != nil {
			return Report{}, fmt.Errorf("list unmatched orders: %w", err)
		}
	}

	return Report{
		Provider:          provider,
		Days:              opts.Days,
		LastRuns:          LatestRunsByProvider(runs, provider),
		PendingOrders:     ToOrderSummaries(pendingRes.Orders),
		ProvisionalOrders: ToOrderSummaries(provisionalRes.Orders),
		FailedOrders:      ToOrderSummaries(failedRes.Orders),
		Counts: Counts{
			Pending:        pendingRes.TotalCount,
			Provisional:    provisionalRes.TotalCount,
			Failed:         failedRes.TotalCount,
			UnmatchedOpen:  unmatchedSummary.Open,
			UnmatchedStale: unmatchedSummary.Stale,
		},
	}, nil
}

// LatestRunsByProvider returns the most recent sync run per provider in
// deterministic alphabetical order, optionally filtered by providerFilter.
func LatestRunsByProvider(runs []storage.SyncRun, providerFilter string) []ProviderRunStatus {
	filterKey := targets.NormalizeProviderKey(providerFilter)
	latest := make(map[string]storage.SyncRun)
	for _, run := range runs {
		key := targets.NormalizeProviderKey(run.Provider)
		if filterKey != "" && key != filterKey {
			continue
		}
		if existing, ok := latest[key]; !ok || isNewerRun(run, existing) {
			latest[key] = run
		}
	}

	keys := make([]string, 0, len(latest))
	for k := range latest {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	result := make([]ProviderRunStatus, 0, len(keys))
	for _, k := range keys {
		r := latest[k]
		result = append(result, ProviderRunStatus{
			Provider:        r.Provider,
			RunID:           r.ID,
			StartedAt:       r.StartedAt,
			CompletedAt:     r.CompletedAt,
			Status:          r.Status,
			DryRun:          r.DryRun,
			OrdersFound:     r.OrdersFound,
			OrdersProcessed: r.OrdersProcessed,
			OrdersSkipped:   r.OrdersSkipped,
			OrdersErrored:   r.OrdersErrored,
		})
	}
	return result
}

func isNewerRun(candidate, existing storage.SyncRun) bool {
	if candidate.StartedAt != existing.StartedAt {
		return candidate.StartedAt > existing.StartedAt
	}
	return candidate.ID > existing.ID
}

// ToOrderSummaries converts storage records into concise status summaries,
// populating a default explanation for provisional orders without an error.
func ToOrderSummaries(records []*storage.ProcessingRecord) []OrderSummary {
	out := make([]OrderSummary, 0, len(records))
	for _, r := range records {
		if r == nil {
			continue
		}
		reason := strings.TrimSpace(r.ErrorMessage)
		if reason == "" && strings.EqualFold(r.Status, "provisional") {
			reason = "awaiting Monarch transaction settlement"
		}
		out = append(out, OrderSummary{
			OrderID:       r.OrderID,
			Provider:      r.Provider,
			OrderDate:     r.OrderDate,
			ProcessedAt:   r.ProcessedAt,
			OrderTotal:    r.OrderTotal,
			Status:        r.Status,
			Reason:        reason,
			TransactionID: r.TransactionID,
			DryRun:        r.DryRun,
		})
	}
	return out
}
