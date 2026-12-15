package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/eshaffer321/itemize/internal/application/sync"
	appunmatched "github.com/eshaffer321/itemize/internal/application/unmatched"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// UnmatchedOrderJSON represents one unmatched order entry in `itemize unmatched -json`.
type UnmatchedOrderJSON = appunmatched.Order

// UnmatchedSummaryJSON summarizes unmatched order counts by state.
type UnmatchedSummaryJSON = appunmatched.Summary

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
	limit := fs.Int("limit", appunmatched.DefaultLimit, "Maximum entries to display (0 = unlimited)")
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
	if *limit < 0 {
		return asUsageError(fmt.Errorf("unmatched list: -limit must be >= 0"))
	}
	if *staleOnly && *showAll {
		return asUsageError(fmt.Errorf("unmatched list: -stale cannot be combined with -all"))
	}
	if strings.TrimSpace(*providerSpec) != "" {
		if _, err := appunmatched.ParseTargetSpec(*providerSpec); err != nil {
			return asUsageError(fmt.Errorf("unmatched list: %w", err))
		}
	}

	repo, closeRepo, err := openRepo()
	if err != nil {
		return err
	}
	defer closeRepo()

	result, err := appunmatched.List(repo, appunmatched.ListOptions{
		StaleOnly:  *staleOnly,
		IncludeAll: *showAll,
		Provider:   *providerSpec,
		Limit:      *limit,
		Now:        now,
	})
	if err != nil {
		return fmt.Errorf("unmatched list: %w", err)
	}

	if asJSON {
		retryCmds := make([]string, 0, len(result.SuggestedRetries))
		for _, r := range result.SuggestedRetries {
			retryCmds = append(retryCmds, r.Command)
		}

		return writeJSON(out, UnmatchedListJSONOutput{
			OK:                     true,
			Command:                "unmatched",
			Action:                 "list",
			StaleOnly:              result.StaleOnly,
			IncludeAll:             result.IncludeAll,
			Provider:               result.Provider,
			Summary:                result.Summary,
			Orders:                 result.Orders,
			SuggestedRetryCommands: retryCmds,
		})
	}

	if len(result.Orders) == 0 {
		if result.StaleOnly {
			_, _ = fmt.Fprintln(out, "No stale unmatched orders found.")
		} else {
			_, _ = fmt.Fprintln(out, "No unmatched orders found.")
		}
		return nil
	}

	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "STATUS\tDATE\tTARGET\tORDER ID\tAMOUNT\tATTEMPTS\tDETAIL")
	for _, o := range result.Orders {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n",
			formatUnmatchedStatus(o),
			o.OrderDate,
			o.Target,
			o.OrderID,
			formatOrderTotal(o.OrderTotal),
			o.AttemptCount,
			o.Detail,
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	_, _ = fmt.Fprintf(out, "\nShowing %d unmatched order(s).\n", len(result.Orders))
	if len(result.SuggestedRetries) > 0 {
		_, _ = fmt.Fprintln(out, "Suggested retry commands:")
		for _, r := range result.SuggestedRetries {
			_, _ = fmt.Fprintf(out, "  %s\n", r.Command)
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

	res, err := appunmatched.Dismiss(repo, orderID, *reason, now)
	if err != nil {
		if errors.Is(err, appunmatched.ErrOrderNotFound) || errors.Is(err, appunmatched.ErrOrderNotOpen) {
			return fmt.Errorf("no open unmatched order found with ID %q", orderID)
		}
		return fmt.Errorf("unmatched dismiss: %w", err)
	}
	if asJSON {
		return writeJSON(out, UnmatchedDismissJSONOutput{
			OK:        true,
			Command:   "unmatched",
			Action:    "dismiss",
			OrderID:   res.OrderID,
			Reason:    res.Reason,
			Dismissed: res.Dismissed,
		})
	}
	_, _ = fmt.Fprintf(out, "Dismissed unmatched order %s.\n", res.OrderID)
	return nil
}

func runUnmatchedClear(openRepo unmatchedRepoOpener, args []string, out io.Writer, now time.Time) (resultErr error) {
	fs := flag.NewFlagSet("unmatched clear", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	olderThan := fs.String("older-than", fmt.Sprintf("%dd", sync.StaleUnmatchedDays), "Dismiss open unmatched orders older than N days (e.g. 5d, 30d, or 0 for all)")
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
	if strings.TrimSpace(*providerSpec) != "" {
		if _, err := appunmatched.ParseTargetSpec(*providerSpec); err != nil {
			return asUsageError(fmt.Errorf("unmatched clear: %w", err))
		}
	}

	repo, closeRepo, err := openRepo()
	if err != nil {
		return err
	}
	defer closeRepo()

	res, err := appunmatched.Clear(repo, appunmatched.ClearOptions{
		OlderThanDays: &days,
		Provider:      *providerSpec,
		Reason:        *reason,
		Now:           now,
	})
	if err != nil {
		return fmt.Errorf("unmatched clear: %w", err)
	}
	if asJSON {
		return writeJSON(out, UnmatchedClearJSONOutput{
			OK:             true,
			Command:        "unmatched",
			Action:         "clear",
			OlderThanDays:  res.OlderThanDays,
			Provider:       res.Provider,
			Reason:         res.Reason,
			DismissedCount: res.DismissedCount,
		})
	}
	if res.OlderThanDays == 0 {
		_, _ = fmt.Fprintf(out, "Dismissed %d open unmatched order(s).\n", res.DismissedCount)
		return nil
	}
	_, _ = fmt.Fprintf(out, "Dismissed %d unmatched order(s) older than %dd.\n", res.DismissedCount, res.OlderThanDays)
	return nil
}

func parseDaysSpec(raw string) (int, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return sync.StaleUnmatchedDays, nil
	}
	s = strings.TrimSuffix(s, "d")
	days, err := strconv.Atoi(s)
	if err != nil || days < 0 || days > appunmatched.MaxOlderThanDays {
		return 0, fmt.Errorf("expected integer days between 0 and %d (e.g. 5d or 30)", appunmatched.MaxOlderThanDays)
	}
	return days, nil
}

func formatUnmatchedStatus(o appunmatched.Order) string {
	switch o.Status {
	case "dismissed", "resolved":
		return o.Status
	case "stale":
		return fmt.Sprintf("stale (%dd)", o.AgeDays)
	default:
		return fmt.Sprintf("pending (%dd)", o.AgeDays)
	}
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
