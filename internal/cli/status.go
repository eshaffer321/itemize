package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

const (
	defaultStatusDays   = 30
	defaultHistoryLimit = 50
	maxHistoryLimit     = 500
	defaultRunsLookback = 100
)

// StatusRepository is the subset of storage.Repository used by `itemize status`
// and `itemize history`. Both commands run completely offline against SQLite.
type StatusRepository interface {
	storage.OrderRepository
	storage.SyncRunRepository
}

// StatusFlags holds parsed CLI flags for `itemize status`.
type StatusFlags struct {
	Provider string
	Days     int
	JSON     bool
	OrderID  string
	jsonHint bool
}

// HistoryFlags holds parsed CLI flags for `itemize history`.
type HistoryFlags struct {
	Provider string
	Status   string
	Days     int
	Limit    int
	Search   string
	JSON     bool
	OrderID  string
	jsonHint bool
}

// StatusReport is the structured payload for `itemize status -json`.
type StatusReport struct {
	Provider          string               `json:"provider,omitempty"`
	Days              int                  `json:"days"`
	LastRuns          []ProviderRunStatus  `json:"last_runs"`
	PendingOrders     []StatusOrderSummary `json:"pending_orders"`
	ProvisionalOrders []StatusOrderSummary `json:"provisional_orders"`
	FailedOrders      []StatusOrderSummary `json:"failed_orders"`
	Counts            StatusCounts         `json:"counts"`
}

// StatusCounts summarizes attention-needed order counts for automation/cron checks.
type StatusCounts struct {
	Pending     int `json:"pending"`
	Provisional int `json:"provisional"`
	Failed      int `json:"failed"`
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

// StatusOrderSummary is a concise order row for `itemize status`.
type StatusOrderSummary struct {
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

// HistoryReport is the structured payload for `itemize history -json`.
type HistoryReport struct {
	Provider   string                `json:"provider,omitempty"`
	Status     string                `json:"status,omitempty"`
	Days       int                   `json:"days,omitempty"`
	Search     string                `json:"search,omitempty"`
	Limit      int                   `json:"limit"`
	TotalCount int                   `json:"total_count"`
	Orders     []HistoryOrderSummary `json:"orders"`
}

// HistoryOrderSummary is a concise order row for `itemize history`.
type HistoryOrderSummary struct {
	OrderID       string  `json:"order_id"`
	Provider      string  `json:"provider"`
	OrderDate     string  `json:"order_date"`
	ProcessedAt   string  `json:"processed_at"`
	OrderTotal    float64 `json:"order_total"`
	Status        string  `json:"status"`
	SplitCount    int     `json:"split_count"`
	ItemCount     int     `json:"item_count"`
	TransactionID string  `json:"transaction_id,omitempty"`
	ErrorMessage  string  `json:"error_message,omitempty"`
	DryRun        bool    `json:"dry_run,omitempty"`
}

// OrderDetailReport is the structured payload for `itemize status <order-id> -json`
// and `itemize history <order-id> -json`.
type OrderDetailReport struct {
	Order        *storage.ProcessingRecord   `json:"order"`
	Transactions []storage.OrderTransaction  `json:"transactions"`
	Attempts     []storage.ProcessingAttempt `json:"attempts"`
}

// ParseStatusFlags parses flags passed to `itemize status [flags] [order-id]`.
func ParseStatusFlags(args []string, errOut io.Writer) (StatusFlags, error) {
	var flags StatusFlags
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	if errOut == nil {
		errOut = io.Discard
	}
	fs.SetOutput(errOut)
	fs.StringVar(&flags.Provider, "provider", "", "Filter by provider (e.g. walmart, costco, amazon, target, homedepot)")
	fs.IntVar(&flags.Days, "days", defaultStatusDays, "Lookback window in days for orders (0 = all time)")
	fs.Var(preservingBoolFlag{value: &flags.JSON}, "json", "Emit structured JSON output on stdout")

	fs.Usage = func() {
		_, _ = fmt.Fprint(errOut, `Usage:
  itemize status [flags] [order-id]

Shows recent sync runs per provider, pending/provisional orders awaiting
settlement, and recent failed orders from the local SQLite database.
Pass an order ID to inspect its matched Monarch transactions, splits, and
attempt history. Runs completely offline.

Flags:
`)
		fs.PrintDefaults()
	}

	ordered := reorderLeadingPositional(args)
	err := fs.Parse(ordered)
	flags.jsonHint = resolveFlagJSON(fs, ordered, flags.JSON, err)
	if err != nil {
		return flags, err
	}
	if flags.Days < 0 {
		return flags, fmt.Errorf("status: -days must be >= 0")
	}
	if fs.NArg() > 1 {
		return flags, fmt.Errorf("status: expected at most 1 order ID, got %d (%s)", fs.NArg(), strings.Join(fs.Args(), " "))
	}
	if fs.NArg() == 1 {
		flags.OrderID = strings.TrimSpace(fs.Arg(0))
	}
	flags.Provider = strings.TrimSpace(flags.Provider)
	return flags, nil
}

// ParseHistoryFlags parses flags passed to `itemize history [flags] [order-id]`.
func ParseHistoryFlags(args []string, errOut io.Writer) (HistoryFlags, error) {
	var flags HistoryFlags
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	if errOut == nil {
		errOut = io.Discard
	}
	fs.SetOutput(errOut)
	fs.StringVar(&flags.Provider, "provider", "", "Filter by provider (e.g. walmart, costco, amazon, target, homedepot)")
	fs.StringVar(&flags.Status, "status", "", "Filter by status (e.g. success, pending, provisional, failed, skipped)")
	fs.IntVar(&flags.Days, "days", 0, "Lookback window in days (0 = all time)")
	fs.IntVar(&flags.Limit, "limit", defaultHistoryLimit, "Maximum number of orders to display (1-500)")
	fs.StringVar(&flags.Search, "search", "", "Filter by order ID substring")
	fs.Var(preservingBoolFlag{value: &flags.JSON}, "json", "Emit structured JSON output on stdout")

	fs.Usage = func() {
		_, _ = fmt.Fprint(errOut, `Usage:
  itemize history [flags] [order-id]

Lists stored orders from the local SQLite database, or shows full details
for a specific order ID (matched Monarch transactions, splits, items, and
attempt history). Runs completely offline.

Flags:
`)
		fs.PrintDefaults()
	}

	ordered := reorderLeadingPositional(args)
	err := fs.Parse(ordered)
	flags.jsonHint = resolveFlagJSON(fs, ordered, flags.JSON, err)
	if err != nil {
		return flags, err
	}
	if flags.Days < 0 {
		return flags, fmt.Errorf("history: -days must be >= 0")
	}
	if flags.Limit <= 0 || flags.Limit > maxHistoryLimit {
		return flags, fmt.Errorf("history: -limit must be between 1 and %d", maxHistoryLimit)
	}
	if fs.NArg() > 1 {
		return flags, fmt.Errorf("history: expected at most 1 order ID, got %d (%s)", fs.NArg(), strings.Join(fs.Args(), " "))
	}
	if fs.NArg() == 1 {
		flags.OrderID = strings.TrimSpace(fs.Arg(0))
	}
	flags.Provider = strings.TrimSpace(flags.Provider)
	flags.Status = strings.TrimSpace(flags.Status)
	flags.Search = strings.TrimSpace(flags.Search)
	return flags, nil
}

// reorderLeadingPositional lets users pass `<order-id>` either before or after
// flags (e.g. `itemize status ORD-123 -json` and `itemize status -json ORD-123`).
func reorderLeadingPositional(args []string) []string {
	if len(args) > 1 && !strings.HasPrefix(args[0], "-") {
		reordered := make([]string, 0, len(args))
		reordered = append(reordered, args[1:]...)
		reordered = append(reordered, args[0])
		return reordered
	}
	return args
}

// RunStatusCommand executes `itemize status` against repo and writes output to out.
func RunStatusCommand(repo StatusRepository, flags StatusFlags, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	if flags.OrderID != "" {
		return renderOrderDetail(repo, flags.OrderID, flags.JSON, out)
	}

	runs, err := repo.ListSyncRuns(defaultRunsLookback)
	if err != nil {
		return fmt.Errorf("list sync runs: %w", err)
	}

	pendingRes, err := repo.ListOrders(storage.OrderFilters{
		Provider:  providerKey(flags.Provider),
		Status:    "pending",
		DaysBack:  flags.Days,
		Limit:     maxHistoryLimit,
		OrderBy:   "date",
		OrderDesc: true,
	})
	if err != nil {
		return fmt.Errorf("list pending orders: %w", err)
	}

	provisionalRes, err := repo.ListOrders(storage.OrderFilters{
		Provider:  providerKey(flags.Provider),
		Status:    "provisional",
		DaysBack:  flags.Days,
		Limit:     maxHistoryLimit,
		OrderBy:   "date",
		OrderDesc: true,
	})
	if err != nil {
		return fmt.Errorf("list provisional orders: %w", err)
	}

	failedRes, err := repo.ListOrders(storage.OrderFilters{
		Provider:  providerKey(flags.Provider),
		Status:    "failed",
		DaysBack:  flags.Days,
		Limit:     maxHistoryLimit,
		OrderBy:   "processed_at",
		OrderDesc: true,
	})
	if err != nil {
		return fmt.Errorf("list failed orders: %w", err)
	}

	report := StatusReport{
		Provider:          flags.Provider,
		Days:              flags.Days,
		LastRuns:          latestRunsByProvider(runs, flags.Provider),
		PendingOrders:     toStatusOrderSummaries(pendingRes.Orders),
		ProvisionalOrders: toStatusOrderSummaries(provisionalRes.Orders),
		FailedOrders:      toStatusOrderSummaries(failedRes.Orders),
		Counts: StatusCounts{
			Pending:     pendingRes.TotalCount,
			Provisional: provisionalRes.TotalCount,
			Failed:      failedRes.TotalCount,
		},
	}

	if flags.JSON {
		return writeJSON(out, report)
	}

	return renderStatusReport(out, report)
}

// RunHistoryCommand executes `itemize history` against repo and writes output to out.
func RunHistoryCommand(repo StatusRepository, flags HistoryFlags, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	if flags.OrderID != "" {
		return renderOrderDetail(repo, flags.OrderID, flags.JSON, out)
	}

	res, err := repo.ListOrders(storage.OrderFilters{
		Provider:  providerKey(flags.Provider),
		Status:    flags.Status,
		Search:    flags.Search,
		DaysBack:  flags.Days,
		Limit:     flags.Limit,
		OrderBy:   "processed_at",
		OrderDesc: true,
	})
	if err != nil {
		return fmt.Errorf("list orders: %w", err)
	}

	orders := make([]HistoryOrderSummary, 0, len(res.Orders))
	for _, r := range res.Orders {
		orders = append(orders, HistoryOrderSummary{
			OrderID:       r.OrderID,
			Provider:      r.Provider,
			OrderDate:     formatDate(r.OrderDate),
			ProcessedAt:   formatTimestamp(r.ProcessedAt),
			OrderTotal:    r.OrderTotal,
			Status:        r.Status,
			SplitCount:    r.SplitCount,
			ItemCount:     r.ItemCount,
			TransactionID: r.TransactionID,
			ErrorMessage:  r.ErrorMessage,
			DryRun:        r.DryRun,
		})
	}

	report := HistoryReport{
		Provider:   flags.Provider,
		Status:     flags.Status,
		Days:       flags.Days,
		Search:     flags.Search,
		Limit:      flags.Limit,
		TotalCount: res.TotalCount,
		Orders:     orders,
	}

	if flags.JSON {
		return writeJSON(out, report)
	}

	return renderHistoryReport(out, report)
}

func renderOrderDetail(repo StatusRepository, orderID string, asJSON bool, out io.Writer) error {
	record, err := repo.GetRecord(orderID)
	if err != nil {
		return fmt.Errorf("get order %q: %w", orderID, err)
	}
	if record == nil {
		return fmt.Errorf("order %q not found", orderID)
	}

	txns, err := repo.GetOrderTransactions(orderID)
	if err != nil {
		return fmt.Errorf("get order transactions for %q: %w", orderID, err)
	}
	if txns == nil {
		txns = []storage.OrderTransaction{}
	}

	attempts, err := repo.GetAttemptsByOrderID(orderID)
	if err != nil {
		return fmt.Errorf("get attempts for %q: %w", orderID, err)
	}
	if attempts == nil {
		attempts = []storage.ProcessingAttempt{}
	}

	detail := OrderDetailReport{
		Order:        record,
		Transactions: txns,
		Attempts:     attempts,
	}

	if asJSON {
		return writeJSON(out, detail)
	}

	return formatOrderDetail(out, detail)
}

// providerKey reduces a provider's display name or key to its key: runs are
// stored as "Home Depot", orders as "homedepot", and -provider accepts either.
// An empty name stays empty, which means no filter.
func providerKey(name string) string {
	return strings.ToLower(strings.ReplaceAll(name, " ", ""))
}

func latestRunsByProvider(runs []storage.SyncRun, providerFilter string) []ProviderRunStatus {
	latest := make(map[string]storage.SyncRun)
	for _, run := range runs {
		if providerFilter != "" && providerKey(run.Provider) != providerKey(providerFilter) {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(run.Provider))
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

func toStatusOrderSummaries(records []*storage.ProcessingRecord) []StatusOrderSummary {
	out := make([]StatusOrderSummary, 0, len(records))
	for _, r := range records {
		reason := strings.TrimSpace(r.ErrorMessage)
		if reason == "" && strings.EqualFold(r.Status, "provisional") {
			reason = "awaiting Monarch transaction settlement"
		}
		out = append(out, StatusOrderSummary{
			OrderID:       r.OrderID,
			Provider:      r.Provider,
			OrderDate:     formatDate(r.OrderDate),
			ProcessedAt:   formatTimestamp(r.ProcessedAt),
			OrderTotal:    r.OrderTotal,
			Status:        r.Status,
			Reason:        reason,
			TransactionID: r.TransactionID,
			DryRun:        r.DryRun,
		})
	}
	return out
}

// errWriter records the first write error so multi-line renderers propagate
// output failures cleanly without noisy per-line checks.
type errWriter struct {
	w   io.Writer
	err error
}

func (ew *errWriter) Write(p []byte) (int, error) {
	if ew.err != nil {
		return 0, ew.err
	}
	n, err := ew.w.Write(p)
	if err != nil {
		ew.err = err
	}
	return n, err
}

func renderStatusReport(out io.Writer, report StatusReport) error {
	ew := &errWriter{w: out}
	_, _ = fmt.Fprintln(ew, "Last Sync Runs")
	if len(report.LastRuns) == 0 {
		_, _ = fmt.Fprintln(ew, "  No sync runs recorded.")
	} else {
		tw := tabwriter.NewWriter(ew, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  PROVIDER\tLAST RUN\tSTATUS\tFOUND\tPROCESSED\tSKIPPED\tERRORS")
		for _, run := range report.LastRuns {
			status := run.Status
			if run.DryRun {
				status += " (dry-run)"
			}
			ts := run.CompletedAt
			if ts == "" {
				ts = run.StartedAt
			}
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%d\t%d\t%d\t%d\n",
				run.Provider,
				formatRunTimestamp(ts),
				status,
				run.OrdersFound,
				run.OrdersProcessed,
				run.OrdersSkipped,
				run.OrdersErrored,
			)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	windowLabel := "all time"
	if report.Days > 0 {
		windowLabel = fmt.Sprintf("last %d days", report.Days)
	}

	_, _ = fmt.Fprintf(ew, "\nPending / Provisional Orders (%s)\n", windowLabel)
	pendingAndProv := make([]StatusOrderSummary, 0, len(report.PendingOrders)+len(report.ProvisionalOrders))
	pendingAndProv = append(pendingAndProv, report.PendingOrders...)
	pendingAndProv = append(pendingAndProv, report.ProvisionalOrders...)
	if len(pendingAndProv) == 0 {
		_, _ = fmt.Fprintln(ew, "  None.")
	} else {
		tw := tabwriter.NewWriter(ew, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  ORDER ID\tPROVIDER\tDATE\tTOTAL\tSTATUS\tREASON")
		for _, o := range pendingAndProv {
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t$%.2f\t%s\t%s\n",
				o.OrderID,
				o.Provider,
				o.OrderDate,
				o.OrderTotal,
				o.Status,
				o.Reason,
			)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	_, _ = fmt.Fprintf(ew, "\nFailed Orders (%s)\n", windowLabel)
	if len(report.FailedOrders) == 0 {
		_, _ = fmt.Fprintln(ew, "  None.")
	} else {
		tw := tabwriter.NewWriter(ew, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  ORDER ID\tPROVIDER\tDATE\tTOTAL\tREASON")
		for _, o := range report.FailedOrders {
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t$%.2f\t%s\n",
				o.OrderID,
				o.Provider,
				o.OrderDate,
				o.OrderTotal,
				o.Reason,
			)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	return ew.err
}

func renderHistoryReport(out io.Writer, report HistoryReport) error {
	ew := &errWriter{w: out}
	if len(report.Orders) == 0 {
		if report.Provider != "" || report.Status != "" || report.Search != "" || report.Days > 0 {
			_, _ = fmt.Fprintln(ew, "No orders matching filters.")
		} else {
			_, _ = fmt.Fprintln(ew, "No orders found.")
		}
		return ew.err
	}

	tw := tabwriter.NewWriter(ew, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ORDER ID\tPROVIDER\tDATE\tTOTAL\tSTATUS\tSPLITS\tPROCESSED")
	for _, o := range report.Orders {
		status := o.Status
		if o.DryRun && status != "dry-run" {
			status += " (dry-run)"
		}
		splits := fmt.Sprintf("%d", o.SplitCount)
		if o.SplitCount == 0 {
			splits = "-"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t$%.2f\t%s\t%s\t%s\n",
			o.OrderID,
			o.Provider,
			o.OrderDate,
			o.OrderTotal,
			status,
			splits,
			o.ProcessedAt,
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(ew, "\nShowing %d of %d order(s).\n", len(report.Orders), report.TotalCount)
	return ew.err
}

func formatOrderDetail(out io.Writer, detail OrderDetailReport) error {
	ew := &errWriter{w: out}
	r := detail.Order
	status := r.Status
	if r.DryRun && status != "dry-run" {
		status += " (dry-run)"
	}

	_, _ = fmt.Fprintf(ew, "Order %s\n", r.OrderID)
	_, _ = fmt.Fprintf(ew, "  Provider:     %s\n", r.Provider)
	_, _ = fmt.Fprintf(ew, "  Status:       %s\n", status)
	if !r.OrderDate.IsZero() {
		_, _ = fmt.Fprintf(ew, "  Order Date:   %s\n", formatDate(r.OrderDate))
	}
	if !r.ProcessedAt.IsZero() {
		_, _ = fmt.Fprintf(ew, "  Processed At: %s\n", formatTimestamp(r.ProcessedAt))
	}
	_, _ = fmt.Fprintf(ew, "  Total:        $%.2f", r.OrderTotal)
	if r.OrderSubtotal != 0 || r.OrderTax != 0 || r.OrderTip != 0 {
		_, _ = fmt.Fprintf(ew, " (subtotal $%.2f, tax $%.2f", r.OrderSubtotal, r.OrderTax)
		if r.OrderTip != 0 {
			_, _ = fmt.Fprintf(ew, ", tip $%.2f", r.OrderTip)
		}
		_, _ = fmt.Fprint(ew, ")")
	}
	_, _ = fmt.Fprintln(ew)
	if r.MatchConfidence > 0 {
		_, _ = fmt.Fprintf(ew, "  Confidence:   %.0f%%\n", r.MatchConfidence*100)
	}
	if r.ErrorMessage != "" {
		_, _ = fmt.Fprintf(ew, "  Reason:       %s\n", r.ErrorMessage)
	}
	if r.MonarchNotes != "" {
		_, _ = fmt.Fprintf(ew, "  Notes:        %s\n", r.MonarchNotes)
	}

	_, _ = fmt.Fprintln(ew, "\nMatched Monarch Transactions")
	switch {
	case len(detail.Transactions) > 0:
		tw := tabwriter.NewWriter(ew, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  TRANSACTION ID\tROLE\tAMOUNT\tCATEGORY\tOBSERVED")
		for _, txn := range detail.Transactions {
			cat := txn.CategoryName
			if cat == "" {
				cat = txn.CategoryID
			}
			role := txn.Role
			if txn.SupersededAt != "" {
				role += " (superseded)"
			}
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t$%.2f\t%s\t%s\n",
				txn.TransactionID,
				role,
				txn.Amount,
				cat,
				formatRunTimestamp(txn.ObservedAt),
			)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	case r.TransactionID != "":
		cat := r.CategoryName
		if cat == "" {
			cat = r.CategoryID
		}
		tw := tabwriter.NewWriter(ew, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  TRANSACTION ID\tAMOUNT\tCATEGORY")
		_, _ = fmt.Fprintf(tw, "  %s\t$%.2f\t%s\n", r.TransactionID, r.TransactionAmount, cat)
		if err := tw.Flush(); err != nil {
			return err
		}
	default:
		_, _ = fmt.Fprintln(ew, "  None.")
	}

	if len(r.Splits) > 0 {
		_, _ = fmt.Fprintln(ew, "\nSplits")
		tw := tabwriter.NewWriter(ew, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  CATEGORY\tAMOUNT\tITEMS\tNOTES")
		for _, s := range r.Splits {
			cat := s.CategoryName
			if cat == "" {
				cat = s.CategoryID
			}
			_, _ = fmt.Fprintf(tw, "  %s\t$%.2f\t%d\t%s\n", cat, s.Amount, len(s.Items), s.Notes)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	} else if r.CategoryName != "" {
		_, _ = fmt.Fprintf(ew, "\nCategory: %s\n", r.CategoryName)
	}

	if len(r.Items) > 0 {
		_, _ = fmt.Fprintln(ew, "\nItems")
		tw := tabwriter.NewWriter(ew, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  ITEM\tQTY\tPRICE\tCATEGORY\tSOURCE")
		for _, item := range r.Items {
			_, _ = fmt.Fprintf(tw, "  %s\t%g\t$%.2f\t%s\t%s\n",
				item.Name,
				item.Quantity,
				item.TotalPrice,
				item.Category,
				item.Source,
			)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(detail.Attempts) > 0 {
		_, _ = fmt.Fprintln(ew, "\nAttempt History")
		tw := tabwriter.NewWriter(ew, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  #\tTIME\tSTATUS\tTRANSACTION\tSPLITS\tREASON")
		for i, a := range detail.Attempts {
			ts := a.CreatedAt
			if ts == "" {
				ts = formatTimestamp(a.ProcessedAt)
			} else {
				ts = formatRunTimestamp(ts)
			}
			aStatus := a.Status
			if a.DryRun && aStatus != "dry-run" {
				aStatus += " (dry-run)"
			}
			_, _ = fmt.Fprintf(tw, "  %d\t%s\t%s\t%s\t%d\t%s\n",
				i+1,
				ts,
				aStatus,
				a.TransactionID,
				a.SplitCount,
				a.ErrorMessage,
			)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	return ew.err
}

func writeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func formatDate(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("2006-01-02")
}

func formatTimestamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format("2006-01-02 15:04")
}

func formatRunTimestamp(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05",
	} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.Local().Format("2006-01-02 15:04")
		}
	}
	return raw
}
