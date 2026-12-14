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
	Provider string
	Days     int
	Now      time.Time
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

// ProviderKey normalizes a provider's display name or key to its canonical
// lookup key: sync runs are stored as "Home Depot" while orders/unmatched rows
// use "homedepot", and filters accept either. An empty name stays empty.
func ProviderKey(name string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(name), " ", ""))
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
	key := ProviderKey(provider)
	now := opts.Now.UTC()
	if opts.Now.IsZero() {
		now = time.Now().UTC()
	}

	runs, err := repo.ListSyncRuns(DefaultRunsLookback)
	if err != nil {
		return Report{}, fmt.Errorf("list sync runs: %w", err)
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

	openUnmatched, err := repo.ListUnmatchedOrders(storage.UnmatchedFilter{
		State:    storage.UnmatchedStateOpen,
		Provider: key,
	})
	if err != nil {
		return Report{}, fmt.Errorf("list unmatched orders: %w", err)
	}
	staleUnmatched := 0
	for _, u := range openUnmatched {
		if appsync.IsOrderStale(u.OrderDate, now) {
			staleUnmatched++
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
			UnmatchedOpen:  len(openUnmatched),
			UnmatchedStale: staleUnmatched,
		},
	}, nil
}

// LatestRunsByProvider returns the most recent sync run per provider in
// deterministic alphabetical order, optionally filtered by providerFilter.
func LatestRunsByProvider(runs []storage.SyncRun, providerFilter string) []ProviderRunStatus {
	filterKey := ProviderKey(providerFilter)
	latest := make(map[string]storage.SyncRun)
	for _, run := range runs {
		key := ProviderKey(run.Provider)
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
