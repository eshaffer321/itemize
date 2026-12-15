package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	appstatus "github.com/eshaffer321/itemize/internal/application/status"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// UnmatchedOrderJSON represents one unmatched order entry in `itemize unmatched -json`.
type UnmatchedOrderJSON struct {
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

// UnmatchedSummaryJSON summarizes unmatched order counts by state.
type UnmatchedSummaryJSON struct {
	Total     int `json:"total"`
	Open      int `json:"open"`
	Pending   int `json:"pending"`
	Stale     int `json:"stale"`
	Dismissed int `json:"dismissed"`
	Resolved  int `json:"resolved"`
}

// UnmatchedListJSONOutput is the structured payload for `itemize unmatched [list] -json`.
type UnmatchedListJSONOutput struct {
	OK                     bool                 `json:"ok"`
	Command                string               `json:"command"`
	Action                 string               `json:"action"`
	StaleOnly              bool                 `json:"stale_only"`
	IncludeAll             bool                 `json:"include_all"`
	Provider               string               `json:"provider,omitempty"`
	Summary                UnmatchedSummaryJSON `json:"summary"`
	Orders                 []UnmatchedOrderJSON `json:"orders"`
	SuggestedRetryCommands []string             `json:"suggested_retry_commands"`
}

// UnmatchedDismissJSONOutput is the structured payload for `itemize unmatched dismiss -json`.
type UnmatchedDismissJSONOutput struct {
	OK        bool   `json:"ok"`
	Command   string `json:"command"`
	Action    string `json:"action"`
	OrderID   string `json:"order_id"`
	Reason    string `json:"reason,omitempty"`
	Dismissed bool   `json:"dismissed"`
}

// UnmatchedClearJSONOutput is the structured payload for `itemize unmatched clear -json`.
type UnmatchedClearJSONOutput struct {
	OK             bool   `json:"ok"`
	Command        string `json:"command"`
	Action         string `json:"action"`
	OlderThanDays  int    `json:"older_than_days"`
	Provider       string `json:"provider,omitempty"`
	Reason         string `json:"reason,omitempty"`
	DismissedCount int64  `json:"dismissed_count"`
}

// RunUnmatchedCommand executes `itemize unmatched [list|dismiss|clear]` against repo.
func RunUnmatchedCommand(repo storage.UnmatchedOrderRepository, args []string, out io.Writer) error {
	return runUnmatchedCommandAt(repo, args, out, time.Now())
}

func runUnmatchedCommandAt(
	repo storage.UnmatchedOrderRepository,
	args []string,
	out io.Writer,
	now time.Time,
) error {
	return runUnmatchedWithOpener(func() (storage.UnmatchedOrderRepository, func(), error) {
		if repo == nil {
			return nil, nil, fmt.Errorf("unmatched: storage repository is not configured")
		}
		return repo, func() {}, nil
	}, args, out, now)
}

type unmatchedRepoOpener func() (storage.UnmatchedOrderRepository, func(), error)

func runUnmatchedWithOpener(
	openRepo unmatchedRepoOpener,
	args []string,
	out io.Writer,
	now time.Time,
) error {
	if out == nil {
		out = io.Discard
	}
	if now.IsZero() {
		now = time.Now()
	}

	sub := "list"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		rest = args[1:]
	} else if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		printUnmatchedUsage(out)
		return nil
	}

	switch sub {
	case "help":
		printUnmatchedUsage(out)
		return nil
	case "list":
		return runUnmatchedList(openRepo, rest, out, now)
	case "dismiss":
		return runUnmatchedDismiss(openRepo, rest, out, now)
	case "clear":
		return runUnmatchedClear(openRepo, rest, out, now)
	default:
		return asUsageError(fmt.Errorf("unmatched: unknown subcommand %q (expected list, dismiss, or clear)", sub))
	}
}

func runUnmatchedList(openRepo unmatchedRepoOpener, args []string, out io.Writer, now time.Time) (resultErr error) {
	fs := flag.NewFlagSet("unmatched list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	staleOnly := fs.Bool("stale", false, "Show only stale open orders (>5 days old)")
	showAll := fs.Bool("all", false, "Include dismissed and resolved orders")
	providerSpec := fs.String("provider", "", "Filter by provider or target (e.g. walmart, amazon:wife)")
	limit := fs.Int("limit", 200, "Maximum entries to display")
	var asJSON bool
	fs.Var(preservingBoolFlag{value: &asJSON}, "json", "Emit structured JSON output on stdout")

	jsonMode := false
	defer wrapJSONMode(&resultErr, &jsonMode)

	err := fs.Parse(args)
	jsonMode = resolveFlagJSON(fs, args, asJSON, err)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUnmatchedUsage(out)
			return nil
		}
		return asUsageError(fmt.Errorf("unmatched list: %w", err))
	}
	if fs.NArg() > 0 {
		return asUsageError(fmt.Errorf("unmatched list: unexpected arguments: %s", strings.Join(fs.Args(), " ")))
	}

	filter := storage.UnmatchedFilter{
		State: storage.UnmatchedStateOpen,
		Limit: *limit,
	}
	if *showAll {
		filter.State = "all"
	}
	if *staleOnly {
		filter.OlderThan = sync.StaleCutoff(now)
	}
	if strings.TrimSpace(*providerSpec) != "" {
		prov, acct, hasAcct, err := parseUnmatchedTargetSpec(*providerSpec)
		if err != nil {
			return asUsageError(fmt.Errorf("unmatched list: %w", err))
		}
		filter.Provider = prov
		filter.Account = acct
		filter.HasAccount = hasAcct
	}

	repo, closeRepo, err := openRepo()
	if err != nil {
		return err
	}
	defer closeRepo()

	entries, err := repo.ListUnmatchedOrders(filter)
	if err != nil {
		return fmt.Errorf("unmatched list: %w", err)
	}

	type retryBucket struct {
		provider string
		account  string
		maxAge   int
	}
	var retryKeys []string
	retries := make(map[string]*retryBucket)

	for _, e := range entries {
		age := sync.OrderAgeDays(e.OrderDate, now)
		if e.State == storage.UnmatchedStateOpen && sync.IsOrderStale(e.OrderDate, now) {
			key := e.Provider + ":" + e.Account
			rb, ok := retries[key]
			if !ok {
				rb = &retryBucket{provider: e.Provider, account: e.Account, maxAge: age}
				retries[key] = rb
				retryKeys = append(retryKeys, key)
			} else if age > rb.maxAge {
				rb.maxAge = age
			}
		}
	}

	if asJSON {
		summary := UnmatchedSummaryJSON{Total: len(entries)}
		orders := make([]UnmatchedOrderJSON, 0, len(entries))
		for _, e := range entries {
			age := sync.OrderAgeDays(e.OrderDate, now)
			isStale := e.State == storage.UnmatchedStateOpen && sync.IsOrderStale(e.OrderDate, now)
			status := "pending"
			switch e.State {
			case storage.UnmatchedStateDismissed:
				status = "dismissed"
				summary.Dismissed++
			case storage.UnmatchedStateResolved:
				status = "resolved"
				summary.Resolved++
			default:
				summary.Open++
				if isStale {
					status = "stale"
					summary.Stale++
				} else {
					summary.Pending++
				}
			}

			item := UnmatchedOrderJSON{
				OrderID:               e.OrderID,
				Provider:              e.Provider,
				Account:               e.Account,
				Target:                targets.FormatDisplayName(e.Provider, e.Account),
				State:                 string(e.State),
				Status:                status,
				Stale:                 isStale,
				AgeDays:               age,
				OrderDate:             appstatus.FormatDate(e.OrderDate),
				OrderTotal:            e.OrderTotal,
				ExpectedAmount:        e.ExpectedAmount,
				ItemCount:             e.ItemCount,
				ItemsSummary:          e.ItemsSummary,
				AttemptCount:          e.AttemptCount,
				FirstSeenAt:           formatUTCTimestamp(e.FirstSeenAt),
				LastSeenAt:            formatUTCTimestamp(e.LastSeenAt),
				Reason:                e.Reason,
				Detail:                formatUnmatchedDetail(e),
				DismissedReason:       e.DismissedReason,
				ResolvedTransactionID: e.ResolvedTransactionID,
			}
			if e.ResolvedAt != nil {
				item.ResolvedAt = formatUTCTimestamp(*e.ResolvedAt)
			}
			if raw := strings.TrimSpace(e.MatchDiagnosticsJSON); raw != "" && json.Valid([]byte(raw)) {
				item.Diagnostics = json.RawMessage(raw)
			}
			if isStale {
				item.RetryCommand = sync.FormatRetryCommand(e.Provider, e.Account, sync.RetryDaysForAge(age))
			}
			orders = append(orders, item)
		}

		retryCmds := make([]string, 0, len(retryKeys))
		for _, k := range retryKeys {
			rb := retries[k]
			retryCmds = append(retryCmds, sync.FormatRetryCommand(rb.provider, rb.account, sync.RetryDaysForAge(rb.maxAge)))
		}

		return writeJSON(out, UnmatchedListJSONOutput{
			OK:                     true,
			Command:                "unmatched",
			Action:                 "list",
			StaleOnly:              *staleOnly,
			IncludeAll:             *showAll,
			Provider:               strings.TrimSpace(*providerSpec),
			Summary:                summary,
			Orders:                 orders,
			SuggestedRetryCommands: retryCmds,
		})
	}

	if len(entries) == 0 {
		if *staleOnly {
			_, _ = fmt.Fprintln(out, "No stale unmatched orders found.")
		} else {
			_, _ = fmt.Fprintln(out, "No unmatched orders found.")
		}
		return nil
	}

	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "STATUS\tDATE\tTARGET\tORDER ID\tAMOUNT\tATTEMPTS\tDETAIL")
	for _, e := range entries {
		age := sync.OrderAgeDays(e.OrderDate, now)
		status := formatUnmatchedStatus(e, age, now)
		dateStr := ""
		if !e.OrderDate.IsZero() {
			dateStr = e.OrderDate.UTC().Format("2006-01-02")
		}
		target := targets.FormatDisplayName(e.Provider, e.Account)
		detail := formatUnmatchedDetail(e)
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n",
			status,
			dateStr,
			target,
			e.OrderID,
			formatOrderTotal(e.OrderTotal),
			e.AttemptCount,
			detail,
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	_, _ = fmt.Fprintf(out, "\nShowing %d unmatched order(s).\n", len(entries))
	if len(retryKeys) > 0 {
		_, _ = fmt.Fprintln(out, "Suggested retry commands:")
		for _, k := range retryKeys {
			rb := retries[k]
			_, _ = fmt.Fprintf(out, "  %s\n", sync.FormatRetryCommand(rb.provider, rb.account, sync.RetryDaysForAge(rb.maxAge)))
		}
		_, _ = fmt.Fprintln(out, "Dismiss orders that will never match (e.g. unlinked card): itemize unmatched dismiss <order-id>")
	}
	return nil
}

func runUnmatchedDismiss(openRepo unmatchedRepoOpener, args []string, out io.Writer, now time.Time) (resultErr error) {
	fs := flag.NewFlagSet("unmatched dismiss", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	reason := fs.String("reason", "", "Optional reason for dismissing this unmatched order")
	var asJSON bool
	fs.Var(preservingBoolFlag{value: &asJSON}, "json", "Emit structured JSON output on stdout")

	jsonMode := false
	defer wrapJSONMode(&resultErr, &jsonMode)

	posArgs, flagArgs, err := parseFlagsAndPositionals(fs, args)
	jsonMode = resolveFlagJSON(fs, flagArgs, asJSON, err)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUnmatchedUsage(out)
			return nil
		}
		return asUsageError(fmt.Errorf("unmatched dismiss: %w", err))
	}
	if len(posArgs) != 1 {
		return asUsageError(fmt.Errorf("unmatched dismiss requires exactly 1 <order-id> (e.g. 'itemize unmatched dismiss 114-3920192 -reason \"unlinked card\"')"))
	}

	orderID := strings.TrimSpace(posArgs[0])
	repo, closeRepo, err := openRepo()
	if err != nil {
		return err
	}
	defer closeRepo()

	updated, err := repo.DismissUnmatchedOrder(orderID, *reason, now)
	if err != nil {
		return fmt.Errorf("unmatched dismiss: %w", err)
	}
	if !updated {
		return fmt.Errorf("no open unmatched order found with ID %q", orderID)
	}
	if asJSON {
		return writeJSON(out, UnmatchedDismissJSONOutput{
			OK:        true,
			Command:   "unmatched",
			Action:    "dismiss",
			OrderID:   orderID,
			Reason:    *reason,
			Dismissed: true,
		})
	}
	_, _ = fmt.Fprintf(out, "Dismissed unmatched order %s.\n", orderID)
	return nil
}

func runUnmatchedClear(openRepo unmatchedRepoOpener, args []string, out io.Writer, now time.Time) (resultErr error) {
	fs := flag.NewFlagSet("unmatched clear", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	olderThan := fs.String("older-than", fmt.Sprintf("%dd", sync.StaleUnmatchedDays), "Dismiss open unmatched orders older than N days (e.g. 5d, 30d, or 30)")
	providerSpec := fs.String("provider", "", "Filter by provider or target (e.g. walmart, amazon:wife)")
	reason := fs.String("reason", "cleared via CLI", "Reason recorded on dismissed entries")
	var asJSON bool
	fs.Var(preservingBoolFlag{value: &asJSON}, "json", "Emit structured JSON output on stdout")

	jsonMode := false
	defer wrapJSONMode(&resultErr, &jsonMode)

	err := fs.Parse(args)
	jsonMode = resolveFlagJSON(fs, args, asJSON, err)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUnmatchedUsage(out)
			return nil
		}
		return asUsageError(fmt.Errorf("unmatched clear: %w", err))
	}
	if fs.NArg() > 0 {
		return asUsageError(fmt.Errorf("unmatched clear: unexpected arguments: %s", strings.Join(fs.Args(), " ")))
	}

	days, err := parseDaysSpec(*olderThan)
	if err != nil {
		return asUsageError(fmt.Errorf("unmatched clear: invalid -older-than %q: %w", *olderThan, err))
	}

	filter := storage.UnmatchedFilter{
		State:     storage.UnmatchedStateOpen,
		OlderThan: now.UTC().AddDate(0, 0, -days),
	}
	if strings.TrimSpace(*providerSpec) != "" {
		prov, acct, hasAcct, err := parseUnmatchedTargetSpec(*providerSpec)
		if err != nil {
			return asUsageError(fmt.Errorf("unmatched clear: %w", err))
		}
		filter.Provider = prov
		filter.Account = acct
		filter.HasAccount = hasAcct
	}

	repo, closeRepo, err := openRepo()
	if err != nil {
		return err
	}
	defer closeRepo()

	count, err := repo.DismissUnmatchedOrders(filter, *reason, now)
	if err != nil {
		return fmt.Errorf("unmatched clear: %w", err)
	}
	if asJSON {
		return writeJSON(out, UnmatchedClearJSONOutput{
			OK:             true,
			Command:        "unmatched",
			Action:         "clear",
			OlderThanDays:  days,
			Provider:       strings.TrimSpace(*providerSpec),
			Reason:         *reason,
			DismissedCount: count,
		})
	}
	_, _ = fmt.Fprintf(out, "Dismissed %d unmatched order(s) older than %dd.\n", count, days)
	return nil
}

func formatUTCTimestamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func parseUnmatchedTargetSpec(raw string) (provider, account string, hasAccount bool, err error) {
	specs, err := targets.ParseSpecs(raw, false)
	if err != nil {
		return "", "", false, err
	}
	if len(specs) != 1 {
		return "", "", false, fmt.Errorf("expected a single provider or target (e.g. walmart or amazon:wife), got %q", raw)
	}
	return specs[0].Name, specs[0].Account, specs[0].HasAccount, nil
}

func parseDaysSpec(raw string) (int, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return sync.StaleUnmatchedDays, nil
	}
	s = strings.TrimSuffix(s, "d")
	days, err := strconv.Atoi(s)
	if err != nil || days < 0 {
		return 0, fmt.Errorf("expected non-negative integer days (e.g. 5d or 30)")
	}
	return days, nil
}

func formatUnmatchedStatus(e storage.UnmatchedOrder, age int, now time.Time) string {
	switch e.State {
	case storage.UnmatchedStateDismissed:
		return "dismissed"
	case storage.UnmatchedStateResolved:
		return "resolved"
	default:
		if sync.IsOrderStale(e.OrderDate, now) {
			return fmt.Sprintf("stale (%dd)", age)
		}
		return fmt.Sprintf("pending (%dd)", age)
	}
}

func formatUnmatchedDetail(e storage.UnmatchedOrder) string {
	var parts []string
	switch e.State {
	case storage.UnmatchedStateDismissed:
		if e.DismissedReason != "" {
			parts = append(parts, e.DismissedReason)
		} else {
			parts = append(parts, e.Reason)
		}
	case storage.UnmatchedStateResolved:
		if e.ResolvedTransactionID != "" {
			parts = append(parts, "matched txn "+e.ResolvedTransactionID)
		}
	default:
		if diag := handlers.SummarizeMatchDiagnostics(e.MatchDiagnosticsJSON); diag != "" {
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

func printUnmatchedUsage(out io.Writer) {
	_, _ = fmt.Fprint(out, `Usage:
  itemize unmatched [list] [-stale] [-all] [-provider <target>] [-json]
  itemize unmatched dismiss <order-id> [-reason "..."] [-json]
  itemize unmatched clear [-older-than 5d] [-provider <target>] [-reason "..."] [-json]

Inspect, retry, or dismiss retailer orders awaiting a matching Monarch transaction.

Examples:
  itemize unmatched
  itemize unmatched list -stale -json
  itemize unmatched list -provider amazon:wife
  itemize unmatched dismiss 114-3920192 -reason "paid on unlinked card"
  itemize unmatched clear -older-than 30d
`)
}
