package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/logging"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// MultiSyncFlags holds parsed CLI flags for `itemize sync`.
type MultiSyncFlags struct {
	DryRun       bool
	DaysOverride *int
	MaxOverride  *int
	Providers    string
	Exclude      string
	Force        bool
	NoCache      bool
	Interactive  bool
	ReviewLow    bool
	Verbose      bool
	FailFast     bool
	JSON         bool
	jsonHint     bool
}

// ParseMultiSyncFlags parses CLI arguments for `itemize sync`.
func ParseMultiSyncFlags(args []string, errOut io.Writer) (MultiSyncFlags, error) {
	var flags MultiSyncFlags
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	if errOut == nil {
		errOut = io.Discard
	}
	fs.SetOutput(errOut)

	daysVal := targets.DefaultLookbackDays
	maxVal := 0
	orderID := ""

	fs.BoolVar(&flags.DryRun, "dry-run", false, "Preview all targets without making Monarch changes")
	fs.IntVar(&daysVal, "days", targets.DefaultLookbackDays, "Override lookback days across all targets (defaults to per-provider config)")
	fs.IntVar(&maxVal, "max", 0, "Override maximum orders per target (defaults to per-provider config)")
	fs.StringVar(&flags.Providers, "providers", "", "Comma-separated targets to run (e.g. costco,amazon:wife,target:default)")
	fs.StringVar(&flags.Exclude, "exclude", "", "Comma-separated targets to skip (e.g. walmart,amazon:old)")
	fs.BoolVar(&flags.Force, "force", false, "Reprocess already-processed orders")
	fs.BoolVar(&flags.NoCache, "no-cache", false, "Bypass persistent item categorization cache for this run")
	fs.BoolVar(&flags.Interactive, "interactive", false, "Review each categorization interactively (approve/edit/skip/quit)")
	fs.BoolVar(&flags.ReviewLow, "review-low", false, "Like -interactive, but only prompt for orders with a low-confidence LLM item")
	fs.BoolVar(&flags.Verbose, "verbose", false, "Enable debug diagnostics on stderr")
	fs.BoolVar(&flags.FailFast, "fail-fast", false, "Stop on first target error instead of continuing remaining targets")
	fs.Var(preservingBoolFlag{value: &flags.JSON}, "json", "Emit structured JSON output on stdout")
	fs.StringVar(&orderID, "order-id", "", "Not supported on itemize sync; use single-provider command")

	fs.Usage = func() {
		_, _ = fmt.Fprint(errOut, `Usage:
  itemize sync [flags]

Syncs all enabled and configured providers & saved accounts sequentially with
upfront Monarch preflight and a combined summary table.

Flags:
  -dry-run            Preview all targets without making Monarch changes
  -days int           Override lookback days across all targets (default: per-provider config, or 14)
  -max int            Override max orders per target (default: per-provider config, or 0 = all)
  -providers string   Run only matching targets (e.g. costco,amazon or amazon:wife,target:default)
  -exclude string     Skip matching targets (e.g. walmart or amazon:old)
  -force              Reprocess previously processed orders
  -no-cache           Bypass persistent item categorization cache
  -interactive        Review each categorization before writing (approve/edit/skip/quit)
  -review-low         Only review orders with a low-confidence LLM item
  -fail-fast          Stop on first target failure (default: continue remaining targets)
  -json               Emit structured JSON output on stdout
  -verbose            Show debug diagnostics on stderr

Examples:
  itemize sync -dry-run
  itemize sync -days 14
  itemize sync -dry-run -providers costco,amazon:wife
  itemize sync -exclude walmart
`)
	}

	err := fs.Parse(args)
	flags.jsonHint = resolveFlagJSON(fs, args, flags.JSON, err)
	if err != nil {
		return flags, err
	}
	if fs.NArg() > 0 {
		return flags, fmt.Errorf("unexpected positional arguments (%s); use -providers <list> to filter targets", strings.Join(fs.Args(), " "))
	}
	if strings.TrimSpace(orderID) != "" {
		return flags, fmt.Errorf("-order-id is only supported on single-provider commands (run 'itemize <provider> -order-id %s')", orderID)
	}

	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "days":
			v := daysVal
			flags.DaysOverride = &v
		case "max":
			v := maxVal
			flags.MaxOverride = &v
		}
	})

	if flags.DaysOverride != nil && *flags.DaysOverride <= 0 {
		return flags, fmt.Errorf("-days must be greater than 0 (got %d)", *flags.DaysOverride)
	}
	if flags.MaxOverride != nil && *flags.MaxOverride < 0 {
		return flags, fmt.Errorf("-max cannot be negative (got %d)", *flags.MaxOverride)
	}

	return flags, nil
}

// MultiSyncDeps allows tests to inject discovery, preflight, and per-target execution
// without live external HTTP calls.
type MultiSyncDeps struct {
	Discover  func(cfg *config.Config) (targets.Discovery, error)
	Preflight func(ctx context.Context) (sync.PreflightSummary, error)
	RunTarget func(ctx context.Context, target targets.Target, claims *sync.TransactionClaims) (*sync.Result, error)
}

// RunMultiSyncCommand resolves targets, runs upfront Monarch preflight, executes
// each target sequentially with live per-order rendering, and prints the combined summary.
func RunMultiSyncCommand(
	ctx context.Context,
	cfg *config.Config,
	flags MultiSyncFlags,
	serviceClients *clients.Clients,
	store storage.Repository,
	rootLogger *slog.Logger,
	out io.Writer,
) (*sync.MultiRunResult, error) {
	syncLogger := logging.WithSystem(rootLogger, "sync")

	deps := MultiSyncDeps{
		Discover: DiscoverTargets,
		Preflight: func(pctx context.Context) (sync.PreflightSummary, error) {
			cats, err := serviceClients.Monarch.Transactions.Categories().List(pctx)
			if err != nil {
				return sync.PreflightSummary{}, err
			}
			eligible := clients.EligibleCategories(cats, serviceClients.ExcludeCategories)
			return sync.PreflightSummary{
				TotalCategories:    len(cats),
				EligibleCategories: len(eligible),
			}, nil
		},
		RunTarget: func(tctx context.Context, target targets.Target, claims *sync.TransactionClaims) (*sync.Result, error) {
			provider, err := createProviderForTarget(tctx, cfg, rootLogger, target)
			if err != nil {
				return nil, err
			}

			configuredOwner := cfg.ResolveOwner(target.Provider, target.Account)

			if !flags.JSON {
				FprintStartupBannerWithOwner(
					out,
					provider.DisplayName(),
					flags.DryRun,
					target.LookbackDays,
					target.MaxOrders,
					flags.Force,
					flags.NoCache,
					target.DisplayAccount(),
					"",
					configuredOwner,
				)
			}

			opts := sync.Options{
				DryRun:       flags.DryRun,
				LookbackDays: target.LookbackDays,
				MaxOrders:    target.MaxOrders,
				Force:        flags.Force,
				Verbose:      flags.Verbose,
				Owner:        configuredOwner,
				Account:      target.DisplayAccount(),
				Claims:       claims,
			}
			if !flags.JSON {
				opts.FetchCallback = func(summary sync.FetchSummary) {
					FprintFetchSummary(out, summary)
				}
				opts.OrderCallback = func(report sync.OrderReport) {
					RenderOrderReport(out, report, flags.DryRun, flags.Verbose)
				}
				ConfigureReviewFromConfig(&opts, SyncFlags{Interactive: flags.Interactive, ReviewLow: flags.ReviewLow, DryRun: flags.DryRun}, cfg.Categorizer.Rules, os.Stdin, out, syncLogger)
			}

			orchestrator := sync.NewOrchestrator(provider, serviceClients, store, syncLogger)
			res, err := orchestrator.Run(tctx, opts)
			if err != nil {
				return res, err
			}
			if !flags.JSON && res != nil && len(res.NonOrderErrors) > 0 {
				st := newOutputStyler(out)
				for _, nonOrderErr := range res.NonOrderErrors {
					_, _ = fmt.Fprintf(out, "  %s\n", st.wrap(ansiRed, fmt.Sprintf("error: %v", nonOrderErr)))
				}
			}
			return res, nil
		},
	}

	return RunMultiSyncWithDeps(ctx, cfg, flags, store, deps, out)
}

// RunMultiSyncWithDeps executes multi-target sync using injected dependencies.
func RunMultiSyncWithDeps(
	ctx context.Context,
	cfg *config.Config,
	flags MultiSyncFlags,
	store storage.Repository,
	deps MultiSyncDeps,
	out io.Writer,
) (*sync.MultiRunResult, error) {
	filter, err := targets.ParseFilter(flags.Providers, flags.Exclude, false)
	if err != nil {
		return nil, err
	}

	var disc targets.Discovery
	if deps.Discover != nil {
		disc, err = deps.Discover(cfg)
		if err != nil {
			return nil, err
		}
	}

	runnable, skipped, err := targets.Resolve(cfg, disc, filter, flags.DaysOverride, flags.MaxOverride)
	if err != nil {
		return nil, err
	}
	if len(runnable) == 0 {
		return nil, fmt.Errorf("no runnable sync targets found (configure a provider or check -providers/-exclude; run 'itemize doctor' for details)")
	}

	started := time.Now()
	if !flags.JSON {
		FprintMultiSyncHeader(out, flags.DryRun, runnable)
	}

	// Accounts of one provider share their claims on Monarch transactions, so two
	// of them cannot match the same one in one run (including during -dry-run,
	// which commits no SQLite records).
	claimsByProvider := make(map[string]*sync.TransactionClaims)
	runTargetFn := func(tctx context.Context, target targets.Target) (*sync.Result, error) {
		if claimsByProvider[target.Provider] == nil {
			claimsByProvider[target.Provider] = sync.NewTransactionClaims()
		}
		return deps.RunTarget(tctx, target, claimsByProvider[target.Provider])
	}

	var cookieFile string
	if cfg != nil {
		cookieFile = cfg.Providers.Amazon.CookieFile
	}
	multiOpts := sync.MultiRunOptions{
		DryRun:     flags.DryRun,
		Force:      flags.Force,
		Verbose:    flags.Verbose,
		FailFast:   flags.FailFast,
		CookieFile: cookieFile,
		HomeDepotCookieFile: func() string {
			if cfg == nil {
				return ""
			}
			return cfg.Providers.HomeDepot.CookieFile
		}(),
	}
	multiOpts.FixHintForError = func(target targets.Target, err error) string {
		cf := cookieFile
		if target.Provider == targets.ProviderHomeDepot {
			cf = multiOpts.HomeDepotCookieFile
		}
		return providerFixHintForError(target.Provider, target.Account, cf, err)
	}
	if !flags.JSON {
		multiOpts.OnPreflight = func(pf sync.PreflightSummary) {
			FprintMultiPreflight(out, pf)
		}
		multiOpts.OnTargetStart = func(_, _ int, target targets.Target) {
			FprintTargetSectionDivider(out, target.DisplayName)
		}
		multiOpts.OnTargetDone = func(_, _ int, tr sync.TargetRunResult) {
			if tr.Err != nil {
				st := newOutputStyler(out)
				_, _ = fmt.Fprintf(out, "%s\n", st.wrap(ansiRed, fmt.Sprintf("✗ %s failed: %s", tr.Target.DisplayName, cleanProviderError(tr.Target.Provider, tr.Err))))
			}
		}
	}

	multiRes, err := sync.RunMulti(ctx, runnable, skipped, deps.Preflight, runTargetFn, multiOpts)
	if err != nil {
		if flags.JSON && multiRes != nil && len(multiRes.Targets) > 0 {
			payload, staleErr := buildMultiSyncJSONOutput(cfg, flags, multiRes, store, time.Now(), time.Since(started))
			payload.OK = false
			payload.Error = classifyCLIError(err, "", "", cookieFile, "sync")
			if payload.Error != nil && isAuthErrorKind(payload.Error.Kind) {
				appendUniqueAuthError(&payload.ActionRequired.AuthErrors, *payload.Error)
			}
			if writeErr := writeJSON(out, payload); writeErr != nil {
				return multiRes, writeErr
			}
			code := exitCodeForMultiSync(multiRes)
			if code == ExitCodeOK {
				code = exitCodeForError(err, "")
			} else if code != ExitCodeAuth && isAuthError(err, "") {
				code = ExitCodeAuth
			}
			if staleErr != nil && code == ExitCodeOK {
				code = ExitCodeError
			}
			return multiRes, &jsonWrittenError{err: err, exitCode: code}
		}
		return nil, err
	}

	if flags.JSON {
		payload, staleErr := buildMultiSyncJSONOutput(cfg, flags, multiRes, store, time.Now(), time.Since(started))
		if err := writeJSON(out, payload); err != nil {
			return multiRes, err
		}
		if staleErr != nil {
			code := exitCodeForMultiSync(multiRes)
			if code == ExitCodeOK {
				code = ExitCodeError
			}
			return multiRes, &jsonWrittenError{err: staleErr, exitCode: code}
		}
		return multiRes, nil
	}

	FprintCombinedSyncSummary(out, multiRes, store, flags.DryRun)
	return multiRes, nil
}

func createProviderForTarget(ctx context.Context, cfg *config.Config, rootLogger *slog.Logger, target targets.Target) (providers.OrderProvider, error) {
	switch target.Provider {
	case targets.ProviderCostco:
		return NewCostcoProviderWithLogger(cfg, rootLogger)
	case targets.ProviderWalmart:
		return NewWalmartProviderWithLogger(cfg, rootLogger)
	case targets.ProviderHomeDepot:
		return NewHomeDepotProviderWithLogger(cfg, rootLogger)
	case targets.ProviderAmazon:
		return NewAmazonProviderExact(cfg, rootLogger, target.Account)
	case targets.ProviderTarget:
		acct := target.Account
		if acct == "" {
			acct = "default"
		}
		return NewTargetProviderWithContext(ctx, cfg, rootLogger, acct)
	default:
		return nil, fmt.Errorf("unknown provider %q", target.Provider)
	}
}

// FprintMultiSyncHeader prints the top-level banner for `itemize sync`.
func FprintMultiSyncHeader(w io.Writer, dryRun bool, runnable []targets.Target) {
	st := newOutputStyler(w)
	mode := "LIVE"
	modeColor := ansiGreen
	if dryRun {
		mode = "DRY-RUN"
		modeColor = ansiCyan
	}

	names := make([]string, len(runnable))
	for i, t := range runnable {
		names[i] = t.DisplayName
	}
	_, _ = fmt.Fprintf(w, "%s (%s) · %d %s: %s\n",
		st.wrap(ansiBold, "itemize sync"),
		st.wrap(modeColor, mode),
		len(runnable),
		pluralize(len(runnable), "target", "targets"),
		strings.Join(names, ", "),
	)
}

// FprintMultiPreflight prints the upfront Monarch preflight confirmation line.
func FprintMultiPreflight(w io.Writer, pf sync.PreflightSummary) {
	st := newOutputStyler(w)
	line := fmt.Sprintf("Preflight: Monarch OK (%d/%d categories eligible)", pf.EligibleCategories, pf.TotalCategories)
	_, _ = fmt.Fprintln(w, st.wrap(ansiDim, line))
}

// FprintTargetSectionDivider prints a clear visual divider before each target's sync output.
func FprintTargetSectionDivider(w io.Writer, displayName string) {
	st := newOutputStyler(w)
	prefix := fmt.Sprintf("── %s ", displayName)
	rem := 60 - len([]rune(prefix))
	if rem < 4 {
		rem = 4
	}
	line := prefix + strings.Repeat("─", rem)
	_, _ = fmt.Fprintf(w, "\n%s\n", st.wrap(ansiBold, line))
}

// FprintCombinedSyncSummary renders the aligned multi-target summary table,
// aggregate totals, categorization breakdown, recovery hints, and all-time stats.
func FprintCombinedSyncSummary(w io.Writer, res *sync.MultiRunResult, store storage.Repository, dryRun bool) {
	fprintCombinedSyncSummaryAt(w, res, store, dryRun, time.Now())
}

func fprintCombinedSyncSummaryAt(w io.Writer, res *sync.MultiRunResult, store storage.Repository, dryRun bool, now time.Time) {
	st := newOutputStyler(w)
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, st.wrap(ansiDim, strings.Repeat("=", 60)))

	title := "Combined Sync Summary"
	if dryRun {
		title += " (DRY-RUN)"
	}
	_, _ = fmt.Fprintln(w, st.wrap(ansiBold, title))

	targetWidth := 18
	for _, tr := range res.Targets {
		if len(tr.Target.DisplayName) > targetWidth {
			targetWidth = len(tr.Target.DisplayName)
		}
	}
	for _, sk := range res.Skipped {
		if len(sk.DisplayName) > targetWidth {
			targetWidth = len(sk.DisplayName)
		}
	}

	totalUnmatched := res.TotalUnmatched
	if totalUnmatched == 0 {
		for _, tr := range res.Targets {
			if tr.Result != nil {
				totalUnmatched += tr.Result.UnmatchedCount
			}
		}
	}
	showUnmatched := totalUnmatched > 0

	if showUnmatched {
		_, _ = fmt.Fprintf(w, "  %-*s  %9s  %7s  %9s  %7s  %6s  %s\n",
			targetWidth, "TARGET", "PROCESSED", "PENDING", "UNMATCHED", "SKIPPED", "ERRORS", "STATUS")
	} else {
		_, _ = fmt.Fprintf(w, "  %-*s  %9s  %7s  %7s  %6s  %s\n",
			targetWidth, "TARGET", "PROCESSED", "PENDING", "SKIPPED", "ERRORS", "STATUS")
	}

	for _, tr := range res.Targets {
		processed := 0
		pending := 0
		unmatched := 0
		skipped := 0
		errCount := 0
		if tr.Result != nil {
			processed = tr.Result.ProcessedCount
			pending = tr.Result.PendingCount
			unmatched = tr.Result.UnmatchedCount
			skipped = tr.Result.SkippedCount - tr.Result.PendingCount - tr.Result.UnmatchedCount
			if skipped < 0 {
				skipped = 0
			}
			errCount = tr.Result.ErrorCount
		}

		statusText := st.wrap(ansiGreen, "ok")
		if tr.Err != nil {
			short := summarizeTargetError(tr.Target.Provider, tr.Err)
			statusText = st.wrap(ansiRed, "error: "+short)
		} else if errCount > 0 {
			statusText = st.wrap(ansiYellow, fmt.Sprintf("%d order %s", errCount, pluralize(errCount, "error", "errors")))
		}

		if showUnmatched {
			_, _ = fmt.Fprintf(w, "  %-*s  %9d  %7d  %9d  %7d  %6d  %s\n",
				targetWidth, tr.Target.DisplayName, processed, pending, unmatched, skipped, errCount, statusText)
		} else {
			_, _ = fmt.Fprintf(w, "  %-*s  %9d  %7d  %7d  %6d  %s\n",
				targetWidth, tr.Target.DisplayName, processed, pending, skipped, errCount, statusText)
		}
	}

	for _, sk := range res.Skipped {
		status := fmt.Sprintf("skipped (%s)", sk.Reason)
		if showUnmatched {
			_, _ = fmt.Fprintf(w, "  %-*s  %9s  %7s  %9s  %7s  %6s  %s\n",
				targetWidth, sk.DisplayName, "-", "-", "-", "-", "-", st.wrap(ansiDim, status))
		} else {
			_, _ = fmt.Fprintf(w, "  %-*s  %9s  %7s  %7s  %6s  %s\n",
				targetWidth, sk.DisplayName, "-", "-", "-", "-", st.wrap(ansiDim, status))
		}
	}

	totalsParts := []string{
		fmt.Sprintf("Processed=%d", res.TotalProcessed),
		fmt.Sprintf("Pending=%d", res.TotalPending),
	}
	if showUnmatched {
		totalsParts = append(totalsParts, fmt.Sprintf("Unmatched=%d", totalUnmatched))
	}
	totalsParts = append(totalsParts,
		fmt.Sprintf("Skipped=%d", res.TotalSkipped),
		fmt.Sprintf("Errors=%d", res.TotalOrderErrors),
	)
	totalsLine := "\nTotals: " + strings.Join(totalsParts, " ")
	if res.FailedTargets > 0 {
		totalsLine += " " + st.wrap(ansiRed, fmt.Sprintf("(%d %s failed)", res.FailedTargets, pluralize(res.FailedTargets, "target", "targets")))
	}
	_, _ = fmt.Fprintln(w, totalsLine)

	if catLine, ok := formatCategorizationSummaryLine(res.Sources, res.ReviewThreshold, st); ok {
		_, _ = fmt.Fprintln(w, catLine)
	}

	if res.TotalRefundProcessed > 0 || res.TotalRefundSkipped > 0 {
		_, _ = fmt.Fprintf(w, "Amazon refunds: Categorized=%d Left untouched=%d\n",
			res.TotalRefundProcessed, res.TotalRefundSkipped)
	}

	if res.FailedTargets > 0 {
		_, _ = fmt.Fprintln(w, "\nFailed targets:")
		for _, tr := range res.Targets {
			if tr.Err == nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "  - %s: %s\n", tr.Target.DisplayName, cleanProviderError(tr.Target.Provider, tr.Err))
			if tr.FixHint != "" {
				_, _ = fmt.Fprintf(w, "    %s %s\n", st.wrap(ansiBold, "Fix:"), tr.FixHint)
			}
		}
	}

	if store != nil {
		FprintStaleUnmatchedSummary(w, store, staleScopesForTargets(res.Targets), now)

		stats, _ := store.GetStats()
		if stats != nil && stats.TotalProcessed > 0 {
			successRate := float64(stats.SuccessCount) / float64(stats.TotalProcessed) * 100
			_, _ = fmt.Fprintf(w, "\nAll-Time Stats: Orders=%d Splits=%d Amount=$%.2f Success=%.1f%%\n",
				stats.TotalProcessed,
				stats.TotalSplits,
				stats.TotalAmount,
				successRate)
		}
	}
}

func summarizeTargetError(provider string, err error) string {
	msg := cleanProviderError(provider, err)
	if idx := strings.IndexByte(msg, '\n'); idx >= 0 {
		msg = msg[:idx]
	}
	if len(msg) > 48 {
		msg = msg[:45] + "..."
	}
	return msg
}
