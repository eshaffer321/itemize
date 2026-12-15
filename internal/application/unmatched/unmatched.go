// Package unmatched provides shared list, summary, retry-suggestion, dismiss,
// and bulk-clear orchestration over the unmatched_orders queue for both the CLI
// and the local HTTP API.
package unmatched

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	appstatus "github.com/eshaffer321/itemize/internal/application/status"
	appsync "github.com/eshaffer321/itemize/internal/application/sync"
	synchandlers "github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

const (
	// DefaultLimit is the default maximum number of unmatched orders returned.
	DefaultLimit = 200
	// MaxLimit is the maximum page size accepted for unmatched order listings.
	MaxLimit = 500
	// MaxOlderThanDays caps Clear lookback windows so time.AddDate cannot wrap into the future.
	MaxOlderThanDays = 36500
)

var (
	// ErrNilRepository indicates no storage repository was provided.
	ErrNilRepository = errors.New("unmatched repository is nil")
	// ErrInvalidFilter indicates malformed filter, state, provider, limit, or ID input.
	ErrInvalidFilter = errors.New("invalid unmatched filter")
	// ErrOrderNotFound indicates no unmatched order exists with the given ID.
	ErrOrderNotFound = errors.New("unmatched order not found")
	// ErrOrderNotOpen indicates the unmatched order exists but is already dismissed or resolved.
	ErrOrderNotOpen = errors.New("unmatched order is not open")
)

// Order represents one projected unmatched order entry shared by CLI and HTTP API.
type Order struct {
	OrderID               string          `json:"order_id"`
	Provider              string          `json:"provider"`
	Account               string          `json:"account,omitempty"`
	Target                string          `json:"target"`
	State                 string          `json:"state"`
	Status                string          `json:"status"`
	Stale                 bool            `json:"stale"`
	AgeDays               int             `json:"age_days"`
	OrderDate             string          `json:"order_date,omitempty"`
	OrderTotal            float64         `json:"order_total"`
	ExpectedAmount        float64         `json:"expected_amount"`
	ItemCount             int             `json:"item_count"`
	ItemsSummary          string          `json:"items_summary,omitempty"`
	AttemptCount          int             `json:"attempt_count"`
	FirstSeenAt           string          `json:"first_seen_at,omitempty"`
	LastSeenAt            string          `json:"last_seen_at,omitempty"`
	Reason                string          `json:"reason,omitempty"`
	Detail                string          `json:"detail,omitempty"`
	Diagnostics           json.RawMessage `json:"diagnostics,omitempty"`
	DismissedReason       string          `json:"dismissed_reason,omitempty"`
	ResolvedAt            string          `json:"resolved_at,omitempty"`
	ResolvedTransactionID string          `json:"resolved_transaction_id,omitempty"`
	RetryCommand          string          `json:"retry_command,omitempty"`
}

// Summary summarizes unmatched order counts by state.
type Summary struct {
	Total     int `json:"total"`
	Open      int `json:"open"`
	Pending   int `json:"pending"`
	Stale     int `json:"stale"`
	Dismissed int `json:"dismissed"`
	Resolved  int `json:"resolved"`
}

// SuggestedRetry describes one aggregated retry lookback window for a stale target.
type SuggestedRetry struct {
	Provider     string `json:"provider"`
	Account      string `json:"account,omitempty"`
	LookbackDays int    `json:"lookback_days"`
	Command      string `json:"command"`
}

// ListOptions configures an unmatched order queue query.
type ListOptions struct {
	StaleOnly  bool
	IncludeAll bool
	State      string // "", "open", "dismissed", "resolved", or "all"
	Provider   string // Optional single provider/target spec (e.g. "walmart", "amazon:wife")
	Limit      int    // Max rows to return (0 = unlimited; callers enforce API defaults/caps)
	Now        time.Time
}

// ListResult holds the projected unmatched orders, state summary, and retry metadata.
type ListResult struct {
	StaleOnly        bool
	IncludeAll       bool
	Provider         string
	Summary          Summary
	Orders           []Order
	SuggestedRetries []SuggestedRetry
}

// DismissResult holds the outcome of dismissing a single open unmatched order.
type DismissResult struct {
	OrderID   string
	Reason    string
	Dismissed bool
}

// ClearOptions configures a bulk-dismiss operation over open unmatched orders.
// OlderThanDays uses *int so nil defaults to sync.StaleUnmatchedDays (5) while
// an explicit 0 clears all open unmatched orders.
type ClearOptions struct {
	OlderThanDays *int
	Provider      string
	Reason        string
	Now           time.Time
}

// ClearResult holds the outcome of a bulk-dismiss operation.
type ClearResult struct {
	OlderThanDays  int
	Provider       string
	Reason         string
	DismissedCount int64
}

// ParseTargetSpec validates a single provider or provider:account filter spec.
func ParseTargetSpec(raw string) (targets.Spec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return targets.Spec{}, nil
	}
	if strings.Contains(trimmed, ",") {
		return targets.Spec{}, fmt.Errorf("%w: expected a single provider or target (e.g. walmart or amazon:wife), got %q", ErrInvalidFilter, raw)
	}
	specs, err := targets.ParseSpecs(trimmed, false)
	if err != nil {
		return targets.Spec{}, fmt.Errorf("%w: %w", ErrInvalidFilter, err)
	}
	if len(specs) != 1 {
		return targets.Spec{}, fmt.Errorf("%w: expected a single provider or target (e.g. walmart or amazon:wife), got %q", ErrInvalidFilter, raw)
	}
	return specs[0], nil
}

// List queries unmatched orders matching opts and builds projected order rows,
// state counts, and per-target retry suggestions.
func List(repo storage.UnmatchedOrderRepository, opts ListOptions) (ListResult, error) {
	if repo == nil {
		return ListResult{}, ErrNilRepository
	}
	if opts.Limit < 0 {
		return ListResult{}, fmt.Errorf("%w: limit must be >= 0 (got %d)", ErrInvalidFilter, opts.Limit)
	}

	state, err := resolveState(opts.State, opts.IncludeAll)
	if err != nil {
		return ListResult{}, err
	}
	if opts.StaleOnly && (opts.IncludeAll || state != string(storage.UnmatchedStateOpen)) {
		return ListResult{}, fmt.Errorf("%w: stale filter requires open state without all=true", ErrInvalidFilter)
	}

	now := normalizeNow(opts.Now)
	filter := storage.UnmatchedFilter{
		State: storage.UnmatchedState(state),
		Limit: opts.Limit,
	}
	if opts.StaleOnly {
		filter.OlderThan = appsync.StaleCutoff(now)
	}

	providerLabel := ""
	if strings.TrimSpace(opts.Provider) != "" {
		spec, err := ParseTargetSpec(opts.Provider)
		if err != nil {
			return ListResult{}, err
		}
		filter.Provider = spec.Name
		filter.Account = spec.Account
		filter.HasAccount = spec.HasAccount
		providerLabel = targets.TargetKey(spec.Name, spec.Account)
	}

	entries, err := repo.ListUnmatchedOrders(filter)
	if err != nil {
		return ListResult{}, fmt.Errorf("list unmatched orders: %w", err)
	}

	// Count directly over the already-fetched filtered slice across all states
	// (open/pending/stale/dismissed/resolved) rather than calling
	// appsync.SummarizeOpenUnmatched, which runs an open-only query without
	// account, older_than, or limit filters.
	summary := Summary{Total: len(entries)}
	orders := make([]Order, 0, len(entries))
	for _, e := range entries {
		item := ProjectOrder(e, now)
		switch e.State {
		case storage.UnmatchedStateDismissed:
			summary.Dismissed++
		case storage.UnmatchedStateResolved:
			summary.Resolved++
		default:
			summary.Open++
			if item.Stale {
				summary.Stale++
			} else {
				summary.Pending++
			}
		}
		orders = append(orders, item)
	}

	return ListResult{
		StaleOnly:        opts.StaleOnly,
		IncludeAll:       state == "all",
		Provider:         providerLabel,
		Summary:          summary,
		Orders:           orders,
		SuggestedRetries: SuggestRetries(orders),
	}, nil
}

// ProjectOrder converts a stored unmatched order row into the shared CLI/HTTP
// projection relative to now.
func ProjectOrder(e storage.UnmatchedOrder, now time.Time) Order {
	ts := normalizeNow(now)
	age := appsync.OrderAgeDays(e.OrderDate, ts)
	isStale := e.State == storage.UnmatchedStateOpen && appsync.IsOrderStale(e.OrderDate, ts)

	status := "pending"
	switch e.State {
	case storage.UnmatchedStateDismissed:
		status = "dismissed"
	case storage.UnmatchedStateResolved:
		status = "resolved"
	default:
		if isStale {
			status = "stale"
		}
	}

	item := Order{
		OrderID:               e.OrderID,
		Provider:              e.Provider,
		Account:               e.Account,
		Target:                targets.FormatDisplayName(e.Provider, e.Account),
		State:                 string(e.State),
		Status:                status,
		Stale:                 isStale,
		AgeDays:               age,
		OrderDate:             appstatus.FormatDate(e.OrderDate.UTC()),
		OrderTotal:            e.OrderTotal,
		ExpectedAmount:        e.ExpectedAmount,
		ItemCount:             e.ItemCount,
		ItemsSummary:          e.ItemsSummary,
		AttemptCount:          e.AttemptCount,
		FirstSeenAt:           appstatus.FormatRFC3339UTC(e.FirstSeenAt),
		LastSeenAt:            appstatus.FormatRFC3339UTC(e.LastSeenAt),
		Reason:                e.Reason,
		Detail:                FormatDetail(e),
		DismissedReason:       e.DismissedReason,
		ResolvedTransactionID: e.ResolvedTransactionID,
	}
	if e.ResolvedAt != nil {
		item.ResolvedAt = appstatus.FormatRFC3339UTC(*e.ResolvedAt)
	}
	if raw := strings.TrimSpace(e.MatchDiagnosticsJSON); raw != "" && json.Valid([]byte(raw)) {
		item.Diagnostics = json.RawMessage(raw)
	}
	if isStale {
		item.RetryCommand = appsync.FormatRetryCommand(e.Provider, e.Account, appsync.RetryDaysForAge(age))
	}
	return item
}

// SuggestRetries aggregates stale open orders by provider:account target into
// deterministic retry suggestions ordered by first appearance, sizing each
// target's lookback window to cover its oldest stale order.
func SuggestRetries(orders []Order) []SuggestedRetry {
	type retryBucket struct {
		provider string
		account  string
		maxAge   int
	}
	var retryKeys []string
	retries := make(map[string]*retryBucket)

	for _, o := range orders {
		if !o.Stale {
			continue
		}
		key := o.Provider + ":" + o.Account
		rb, ok := retries[key]
		if !ok {
			rb = &retryBucket{provider: o.Provider, account: o.Account, maxAge: o.AgeDays}
			retries[key] = rb
			retryKeys = append(retryKeys, key)
		} else if o.AgeDays > rb.maxAge {
			rb.maxAge = o.AgeDays
		}
	}

	out := make([]SuggestedRetry, 0, len(retryKeys))
	for _, k := range retryKeys {
		rb := retries[k]
		lookback := appsync.RetryDaysForAge(rb.maxAge)
		out = append(out, SuggestedRetry{
			Provider:     rb.provider,
			Account:      rb.account,
			LookbackDays: lookback,
			Command:      appsync.FormatRetryCommand(rb.provider, rb.account, lookback),
		})
	}
	return out
}

// Dismiss marks an open unmatched order as dismissed, distinguishing missing
// orders (ErrOrderNotFound) from already dismissed or resolved orders
// (ErrOrderNotOpen).
func Dismiss(repo storage.UnmatchedOrderRepository, orderID, reason string, now time.Time) (DismissResult, error) {
	if repo == nil {
		return DismissResult{}, ErrNilRepository
	}
	id := strings.TrimSpace(orderID)
	if id == "" {
		return DismissResult{}, fmt.Errorf("%w: order_id is required", ErrInvalidFilter)
	}
	trimmedReason := strings.TrimSpace(reason)
	ts := normalizeNow(now)

	updated, err := repo.DismissUnmatchedOrder(id, trimmedReason, ts)
	if err != nil {
		return DismissResult{}, fmt.Errorf("dismiss unmatched order: %w", err)
	}
	if !updated {
		existing, getErr := repo.GetUnmatchedOrder(id)
		if getErr != nil {
			return DismissResult{}, fmt.Errorf("lookup unmatched order: %w", getErr)
		}
		if existing == nil {
			return DismissResult{}, fmt.Errorf("%w: %q", ErrOrderNotFound, id)
		}
		return DismissResult{}, fmt.Errorf("%w: order %q is already %s", ErrOrderNotOpen, id, existing.State)
	}

	return DismissResult{
		OrderID:   id,
		Reason:    trimmedReason,
		Dismissed: true,
	}, nil
}

// Clear bulk-dismisses open unmatched orders matching opts.
// When opts.OlderThanDays is nil, orders older than sync.StaleUnmatchedDays (5)
// are dismissed. When *opts.OlderThanDays == 0, all matching open unmatched
// orders are dismissed regardless of age.
func Clear(repo storage.UnmatchedOrderRepository, opts ClearOptions) (ClearResult, error) {
	if repo == nil {
		return ClearResult{}, ErrNilRepository
	}

	days := appsync.StaleUnmatchedDays
	if opts.OlderThanDays != nil {
		days = *opts.OlderThanDays
	}
	if days < 0 || days > MaxOlderThanDays {
		return ClearResult{}, fmt.Errorf("%w: older_than_days must be between 0 and %d (got %d)", ErrInvalidFilter, MaxOlderThanDays, days)
	}

	now := normalizeNow(opts.Now)
	filter := storage.UnmatchedFilter{
		State: storage.UnmatchedStateOpen,
	}
	// Leave OlderThan zero when days == 0 so orders placed today (including
	// OrderDate == now) are also cleared.
	if days > 0 {
		filter.OlderThan = now.AddDate(0, 0, -days)
	}

	providerLabel := ""
	if strings.TrimSpace(opts.Provider) != "" {
		spec, err := ParseTargetSpec(opts.Provider)
		if err != nil {
			return ClearResult{}, err
		}
		filter.Provider = spec.Name
		filter.Account = spec.Account
		filter.HasAccount = spec.HasAccount
		providerLabel = targets.TargetKey(spec.Name, spec.Account)
	}

	reason := strings.TrimSpace(opts.Reason)
	count, err := repo.DismissUnmatchedOrders(filter, reason, now)
	if err != nil {
		return ClearResult{}, fmt.Errorf("clear unmatched orders: %w", err)
	}

	return ClearResult{
		OlderThanDays:  days,
		Provider:       providerLabel,
		Reason:         reason,
		DismissedCount: count,
	}, nil
}

// FormatDetail builds a concise human-readable detail line for an unmatched
// order combining match diagnostics, reason, or resolution info with its item preview.
func FormatDetail(e storage.UnmatchedOrder) string {
	var parts []string
	switch e.State {
	case storage.UnmatchedStateDismissed:
		if e.DismissedReason != "" {
			parts = append(parts, e.DismissedReason)
		} else if e.Reason != "" {
			parts = append(parts, e.Reason)
		}
	case storage.UnmatchedStateResolved:
		if e.ResolvedTransactionID != "" {
			parts = append(parts, "matched txn "+e.ResolvedTransactionID)
		}
	default:
		if diag := synchandlers.SummarizeMatchDiagnostics(e.MatchDiagnosticsJSON); diag != "" {
			parts = append(parts, diag)
		} else if e.Reason != "" {
			parts = append(parts, e.Reason)
		}
	}
	if e.ItemsSummary != "" {
		parts = append(parts, "["+e.ItemsSummary+"]")
	}
	return strings.Join(parts, " · ")
}

func resolveState(raw string, includeAll bool) (string, error) {
	state := strings.ToLower(strings.TrimSpace(raw))
	if state == "" {
		if includeAll {
			return "all", nil
		}
		return string(storage.UnmatchedStateOpen), nil
	}
	switch state {
	case string(storage.UnmatchedStateOpen),
		string(storage.UnmatchedStateDismissed),
		string(storage.UnmatchedStateResolved),
		"all":
		return state, nil
	default:
		return "", fmt.Errorf("%w: invalid state %q (expected open, dismissed, resolved, or all)", ErrInvalidFilter, raw)
	}
}

func normalizeNow(now time.Time) time.Time {
	if now.IsZero() {
		return time.Now().UTC()
	}
	return now.UTC()
}
