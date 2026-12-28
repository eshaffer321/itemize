package sync

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/validator"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// StaleUnmatchedDays is the grace window (in days) before an unmatched order is
// flagged as stale. It aligns with matcher.Matcher's ±5-day posting window.
const StaleUnmatchedDays = 5

// StaleCutoff returns the order_date cutoff before which an unmatched order is
// considered stale relative to now.
func StaleCutoff(now time.Time) time.Time {
	return now.UTC().AddDate(0, 0, -StaleUnmatchedDays)
}

// OrderAgeDays returns the non-negative whole-day age of orderDate relative to now.
func OrderAgeDays(orderDate, now time.Time) int {
	if orderDate.IsZero() || now.IsZero() {
		return 0
	}
	diff := now.UTC().Sub(orderDate.UTC()).Hours() / 24
	if diff <= 0 {
		return 0
	}
	return int(math.Floor(diff))
}

// IsOrderStale reports whether orderDate is older than StaleUnmatchedDays relative to now.
func IsOrderStale(orderDate, now time.Time) bool {
	if orderDate.IsZero() || now.IsZero() {
		return false
	}
	return orderDate.UTC().Before(StaleCutoff(now))
}

// OpenUnmatchedSummary aggregates open unmatched orders into pending (within
// the bank-feed grace window) and stale counts plus the oldest stale age.
type OpenUnmatchedSummary struct {
	Open            int
	Pending         int
	Stale           int
	OldestStaleDays int
}

// UnmatchedCounts summarizes unmatched orders across all states (open/pending/
// stale/dismissed/resolved) plus the oldest stale age in days.
type UnmatchedCounts struct {
	Total           int
	Open            int
	Pending         int
	Stale           int
	Dismissed       int
	Resolved        int
	OldestStaleDays int
}

// SummarizeUnmatchedEntries classifies entries by state and staleness relative
// to now so status, doctor, CLI unmatched, and /api/unmatched share one
// counting implementation.
func SummarizeUnmatchedEntries(entries []storage.UnmatchedOrder, now time.Time) UnmatchedCounts {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	counts := UnmatchedCounts{Total: len(entries)}
	for _, u := range entries {
		switch u.State {
		case storage.UnmatchedStateDismissed:
			counts.Dismissed++
		case storage.UnmatchedStateResolved:
			counts.Resolved++
		default:
			counts.Open++
			if IsOrderStale(u.OrderDate, now) {
				counts.Stale++
				if age := OrderAgeDays(u.OrderDate, now); age > counts.OldestStaleDays {
					counts.OldestStaleDays = age
				}
			} else {
				counts.Pending++
			}
		}
	}
	return counts
}

// SummarizeOpenUnmatched lists open unmatched orders (optionally filtered by
// canonical provider key) and classifies each order via SummarizeUnmatchedEntries
// so status and doctor checks share one counting implementation.
func SummarizeOpenUnmatched(repo storage.UnmatchedOrderRepository, provider string, now time.Time) (OpenUnmatchedSummary, error) {
	openUnmatched, err := repo.ListUnmatchedOrders(storage.UnmatchedFilter{
		State:    storage.UnmatchedStateOpen,
		Provider: provider,
	})
	if err != nil {
		return OpenUnmatchedSummary{}, err
	}
	counts := SummarizeUnmatchedEntries(openUnmatched, now)
	return OpenUnmatchedSummary{
		Open:            counts.Open,
		Pending:         counts.Pending,
		Stale:           counts.Stale,
		OldestStaleDays: counts.OldestStaleDays,
	}, nil
}

// RetryDaysForAge computes a safe -days lookback window to cover an order of ageDays.
func RetryDaysForAge(ageDays int) int {
	days := ageDays + 2
	if days < StaleUnmatchedDays+2 {
		days = StaleUnmatchedDays + 2
	}
	return days
}

// FormatRetryCommand builds the CLI command to re-fetch orders back to days for a target.
func FormatRetryCommand(provider, account string, days int) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	acct := strings.TrimSpace(account)
	if acct != "" && targets.SupportsAccounts(p) {
		return fmt.Sprintf("itemize %s -account %s -days %d", p, acct, days)
	}
	return fmt.Sprintf("itemize %s -days %d", p, days)
}

// IsPermanentSkipReason reports whether a handler SkipReason means no Monarch
// bank transaction should ever be matched (e.g. 100% gift card/points).
func IsPermanentSkipReason(reason string) bool {
	switch strings.TrimSpace(reason) {
	case handlers.SkipReasonAlreadySplit,
		handlers.SkipReasonGiftCardOnly:
		return true
	default:
		return false
	}
}

// IsUnmatchedSkipReason reports whether a handler SkipReason indicates an order
// whose bank charge(s) have not yet matched in Monarch.
func IsUnmatchedSkipReason(reason string) bool {
	r := strings.TrimSpace(reason)
	switch {
	case r == handlers.SkipReasonNotCharged || r == handlers.SkipReasonAwaitingPosting ||
		r == handlers.SkipReasonRefundNotPosted ||
		r == "payment pending" || r == "waiting for pending charges to post":
		return true
	case handlers.IsPartialChargesSkipReason(r):
		return true
	case r == "no matching transaction found":
		return true
	case r == "no matching transaction found for ledger amount":
		return true
	case strings.HasPrefix(r, "could not find all transactions:"):
		return true
	case validator.IsUnderchargeReason(r):
		return true
	default:
		return false
	}
}

// SummarizeOrderItems produces a compact item preview for CLI display.
func SummarizeOrderItems(items []providers.OrderItem) string {
	if len(items) == 0 {
		return ""
	}
	const maxNames = 2
	const maxNameRunes = 32
	names := make([]string, 0, maxNames)
	for _, it := range items {
		if it == nil {
			continue
		}
		name := strings.TrimSpace(it.GetName())
		if name == "" {
			continue
		}
		runes := []rune(name)
		if len(runes) > maxNameRunes {
			name = string(runes[:maxNameRunes-1]) + "…"
		}
		names = append(names, name)
		if len(names) == maxNames {
			break
		}
	}
	if len(names) == 0 {
		return ""
	}
	out := strings.Join(names, ", ")
	if extra := len(items) - len(names); extra > 0 {
		out += fmt.Sprintf(" (+%d more)", extra)
	}
	return out
}

func (o *Orchestrator) nowTime() time.Time {
	if o != nil && o.now != nil {
		return o.now()
	}
	return time.Now()
}

func (o *Orchestrator) canonicalProvider(order providers.Order) string {
	if o != nil && o.provider != nil {
		if p := strings.ToLower(strings.TrimSpace(o.provider.Name())); p != "" {
			return p
		}
	}
	if order != nil {
		return strings.ToLower(strings.TrimSpace(order.GetProviderName()))
	}
	return ""
}

func (o *Orchestrator) isDismissedUnmatched(orderID string, force bool) bool {
	if force || o == nil || o.storage == nil {
		return false
	}
	existing, err := o.storage.GetUnmatchedOrder(orderID)
	if err != nil || existing == nil {
		return false
	}
	return existing.State == storage.UnmatchedStateDismissed
}

func (o *Orchestrator) recordUnmatched(
	order providers.Order,
	account string,
	force bool,
	res *handlers.ProcessResult,
	now time.Time,
) {
	if o == nil || o.storage == nil || order == nil {
		return
	}
	expected := order.GetTotal()
	reason := ""
	diag := ""
	if res != nil {
		reason = res.SkipReason
		diag = res.MatchDiagnosticsJSON
		if res.ExpectedAmount != 0 {
			expected = res.ExpectedAmount
		}
	}
	entry := &storage.UnmatchedOrder{
		OrderID:              order.GetID(),
		Provider:             o.canonicalProvider(order),
		Account:              strings.TrimSpace(account),
		OrderDate:            order.GetDate(),
		OrderTotal:           order.GetTotal(),
		ExpectedAmount:       expected,
		ItemCount:            len(order.GetItems()),
		ItemsSummary:         SummarizeOrderItems(order.GetItems()),
		Reason:               reason,
		MatchDiagnosticsJSON: diag,
		FirstSeenAt:          now,
		LastSeenAt:           now,
		ResetDismissed:       force,
	}
	if err := o.storage.RecordUnmatchedOrder(entry); err != nil {
		o.logger.Warn("Failed to record unmatched order", "order_id", order.GetID(), "error", err)
	}
}

func (o *Orchestrator) resolveUnmatched(orderID, transactionID string, now time.Time) {
	if o == nil || o.storage == nil || strings.TrimSpace(orderID) == "" {
		return
	}
	if err := o.storage.ResolveUnmatchedOrder(orderID, transactionID, now); err != nil {
		o.logger.Warn("Failed to resolve unmatched order", "order_id", orderID, "error", err)
	}
}

func (o *Orchestrator) dismissUnmatched(orderID, reason string, now time.Time) error {
	if o == nil || o.storage == nil || strings.TrimSpace(orderID) == "" {
		return nil
	}
	if _, err := o.storage.DismissUnmatchedOrder(orderID, reason, now); err != nil {
		o.logger.Warn("Failed to dismiss unmatched order", "order_id", orderID, "error", err)
		return err
	}
	return nil
}
