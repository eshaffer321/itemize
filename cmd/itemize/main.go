package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/cli"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/logging"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/infrastructure/telemetry"
	"github.com/eshaffer321/itemize/internal/version"
)

func main() {
	os.Exit(run())
}

func run() int {
	if len(os.Args) < 2 {
		printUsage()
		return 1
	}

	command := os.Args[1]

	// Handle version reporting separately, both as a subcommand
	// (`itemize version`) and as a flag (`itemize -version`/`--version`),
	// so a stale local binary is obvious without a git log spelunk.
	if command == "version" || command == "-version" || command == "--version" {
		fmt.Println(version.String())
		return 0
	}

	// Handle serve command separately
	if command == "serve" {
		os.Args = append([]string{os.Args[0]}, os.Args[2:]...)
		cfg := config.LoadOrEnv()
		flags := cli.ParseServeFlags()
		if err := cli.RunServe(cfg, flags); err != nil {
			telemetry.CaptureError(err, "serve", "serve")
			return errorf("Server error: %v", err)
		}
		return 0
	}

	// Handle cache management commands separately (no Monarch or LLM keys required)
	if command == "cache" {
		cfg := config.LoadOrEnv()
		rootLogger := logging.NewLoggerWithOptions(logging.CLIOptions(cfg.Observability.Logging, false))
		defer logging.CloseLogFile()
		slog.SetDefault(rootLogger)

		store, err := storage.NewStorage(cfg.Storage.DatabasePath)
		if err != nil {
			return errorf("Failed to initialize storage: %v", err)
		}
		defer func() { _ = store.Close() }()

		if err := cli.RunCacheCommand(store, os.Args[2:], os.Stdout); err != nil {
			return errorf("%v", err)
		}
		return 0
	}

	// Handle doctor command separately (reports missing credentials itself instead of hard-failing upfront)
	if command == "doctor" {
		flags, err := cli.ParseDoctorFlags(os.Args[2:], os.Stderr)
		if err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return errorf("%v", err)
		}
		cfg := config.LoadOrEnv()
		rootLogger := logging.NewLoggerWithOptions(logging.CLIOptions(cfg.Observability.Logging, flags.Verbose))
		defer logging.CloseLogFile()
		slog.SetDefault(rootLogger)

		report, err := cli.RunDoctorCommand(context.Background(), cfg, flags, rootLogger, os.Stdout)
		if err != nil {
			return errorf("%v", err)
		}
		if report.HasFailures() {
			return 1
		}
		return 0
	}

	// Handle multi-provider sync command (`itemize sync`)
	if command == "sync" {
		flags, err := cli.ParseMultiSyncFlags(os.Args[2:], os.Stderr)
		if err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return errorf("%v", err)
		}
		if err := cli.ValidateReviewFlags(cli.SyncFlags{Interactive: flags.Interactive, ReviewLow: flags.ReviewLow, DryRun: flags.DryRun}, cli.StdinIsTerminal()); err != nil {
			return errorf("%v", err)
		}

		flush := telemetry.Init()
		defer flush()

		cfg := config.LoadOrEnv()
		rootLogger := logging.NewLoggerWithOptions(logging.CLIOptions(cfg.Observability.Logging, flags.Verbose))
		defer logging.CloseLogFile()
		slog.SetDefault(rootLogger)

		store, err := storage.NewStorage(cfg.Storage.DatabasePath)
		if err != nil {
			telemetry.CaptureError(err, "sync", "init")
			return errorf("Failed to initialize storage: %v", err)
		}
		defer func() { _ = store.Close() }()

		syncLogger := logging.WithSystem(rootLogger, "sync")
		var catCache categorizer.Cache
		if cfg.Categorizer.IsCacheEnabled() && !flags.NoCache {
			catCache = clients.NewStorageCache(store, syncLogger)
		}
		serviceClients, err := clients.NewClientsWithOptions(cfg, clients.ClientOptions{
			Cache:  catCache,
			Logger: rootLogger,
		})
		if err != nil {
			telemetry.CaptureError(err, "sync", "init")
			return errorf("Failed to initialize clients: %v", err)
		}

		multiRes, err := cli.RunMultiSyncCommand(
			context.Background(),
			cfg,
			flags,
			serviceClients,
			store,
			rootLogger,
			os.Stdout,
		)
		if err != nil {
			telemetry.CaptureError(err, "sync", "sync")
			return errorf("%v", err)
		}

		for _, tr := range multiRes.Targets {
			if tr.Err != nil {
				telemetry.CaptureError(tr.Err, tr.Target.Provider, "sync")
				continue
			}
			if tr.Result != nil {
				telemetry.CaptureSync(tr.Target.Provider, cli.SyncFlags{
					DryRun:       flags.DryRun,
					LookbackDays: tr.Target.LookbackDays,
					MaxOrders:    tr.Target.MaxOrders,
					Force:        flags.Force,
					Verbose:      flags.Verbose,
					NoCache:      flags.NoCache,
					Account:      tr.Target.Account,
				}, tr.Result)
			}
		}

		if multiRes.Quit {
			fmt.Println("Review ended early; remaining targets/orders were not processed.")
		}
		if multiRes.HasTargetFailures() {
			return 1
		}
		return 0
	}

	// Learn from manual Monarch category corrections (Monarch cookie only; no LLM key).
	if command == "learn" {
		cfg := config.LoadOrEnv()
		rootLogger := logging.NewLoggerWithOptions(logging.CLIOptions(cfg.Observability.Logging, cli.HasVerboseFlag(os.Args[2:])))
		defer logging.CloseLogFile()
		slog.SetDefault(rootLogger)
		if err := cli.RunLearnWithConfig(context.Background(), cfg, rootLogger, os.Args[2:], os.Stdin, os.Stdout); err != nil {
			return errorf("%v", err)
		}
		return 0
	}

	flush := telemetry.Init()
	defer flush()

	// Provider sync commands
	providerName := command
	amazonSetup := providerName == "amazon" && len(os.Args) > 2 && os.Args[2] == "setup"
	amazonReturns := providerName == "amazon" && len(os.Args) > 2 && os.Args[2] == "returns"
	targetSubcommand := ""
	if providerName == "target" && len(os.Args) > 2 && (os.Args[2] == "set-session" || os.Args[2] == "orders" || os.Args[2] == "refresh") {
		targetSubcommand = os.Args[2]
	}
	// Shift args for flag parsing
	if amazonSetup || amazonReturns || targetSubcommand != "" {
		os.Args = append([]string{os.Args[0]}, os.Args[3:]...)
	} else if providerName == "amazon" && len(os.Args) > 2 && !strings.HasPrefix(os.Args[2], "-") {
		os.Args = append([]string{os.Args[0], "-account", os.Args[2]}, os.Args[3:]...)
	} else {
		os.Args = append([]string{os.Args[0]}, os.Args[2:]...)
	}

	// Parse common flags
	flags := cli.ParseSyncFlags(providerName)

	if err := cli.ValidateReviewFlags(flags, cli.StdinIsTerminal()); err != nil {
		return errorf("%v", err)
	}

	// Load config and initialize unified CLI root logger (logs to stderr + optional file).
	cfg := config.LoadOrEnv()
	if flags.CookieFile != "" {
		cfg.Providers.Amazon.CookieFile = flags.CookieFile
	}
	rootLogger := logging.NewLoggerWithOptions(logging.CLIOptions(cfg.Observability.Logging, flags.Verbose))
	defer logging.CloseLogFile()
	slog.SetDefault(rootLogger)

	var err error
	if providerName != "amazon" && len(flags.ExtraArgs) > 0 {
		return errorf("Unexpected positional arguments are only supported for the amazon provider")
	}

	amazonAccount := ""
	if providerName == "amazon" {
		if amazonSetup {
			amazonAccount, err = cli.ResolveAmazonSetupAccount(flags.Account, flags.ExtraArgs)
		} else {
			amazonAccount, err = cli.ResolveAmazonAccount(cfg, flags.Account, flags.ExtraArgs)
		}
		if err != nil {
			return errorf("Invalid Amazon account arguments: %v", err)
		}
		if !targets.IsValidAccountName(amazonAccount) {
			return errorf("Invalid Amazon account name %q: use only letters, numbers, dashes, and underscores", amazonAccount)
		}
	}
	targetAccount := cli.ResolveTargetAccount(cfg, flags.Account)
	if providerName == "target" && !targets.IsValidAccountName(targetAccount) {
		return errorf("Invalid Target account name %q: use only letters, numbers, dashes, and underscores", targetAccount)
	}
	if providerName != "amazon" && providerName != "target" && flags.Account != "" {
		return errorf("-account is only supported for the amazon and target providers")
	}

	switch targetSubcommand {
	case "refresh":
		if err := cli.RunTargetRefresh(context.Background(), cfg, flags.Verbose, targetAccount, os.Stdout); err != nil {
			return errorf("Target login for %s: %v", targetAccount, err)
		}
		return 0
	case "set-session":
		if err := cli.RunTargetSetSession(context.Background(), targetAccount, os.Stdin, os.Stdout); err != nil {
			return errorf("Target session for %s: %v", targetAccount, err)
		}
		return 0
	case "orders":
		provider, createErr := cli.NewTargetProviderWithLogger(cfg, rootLogger, targetAccount)
		if createErr != nil {
			return errorf("Failed to create Target provider: %v", createErr)
		}
		var orders []providers.Order
		var fetchErr error
		if flags.OrderID != "" {
			orders, fetchErr = provider.FetchOrder(context.Background(), flags.OrderID)
		} else {
			end := time.Now()
			orders, fetchErr = provider.FetchOrders(context.Background(), providers.FetchOptions{
				StartDate:      end.AddDate(0, 0, -flags.LookbackDays),
				EndDate:        end,
				MaxOrders:      flags.MaxOrders,
				IncludeDetails: true,
			})
		}
		if fetchErr != nil {
			return errorf("Failed to fetch Target orders: %v", fetchErr)
		}
		if printErr := cli.PrintTargetOrders(os.Stdout, orders); printErr != nil {
			return errorf("Failed to print Target orders: %v", printErr)
		}
		return 0
	}

	if flags.ListAccounts {
		if providerName != "amazon" {
			fmt.Printf("-list-accounts is only supported for the amazon provider\n")
			return 1
		}
		if len(flags.ExtraArgs) > 0 {
			return errorf("-list-accounts does not accept account arguments; use -account when syncing")
		}
		accounts, err := cli.ListAmazonAccounts(cfg)
		if err != nil {
			return errorf("Failed to list Amazon accounts: %v", err)
		}
		if len(accounts) == 0 {
			fmt.Println("No saved Amazon accounts found.")
			fmt.Println("Run 'itemize amazon setup -account <name>' to create one.")
			return 0
		}
		fmt.Println("Saved Amazon accounts:")
		for _, account := range accounts {
			fmt.Printf("  %s\n", account)
		}
		fmt.Println()
		fmt.Println("Use with: itemize amazon -account <name>")
		return 0
	}

	if amazonSetup {
		if flags.ImportBrowserProfile != "" {
			return errorf("amazon setup creates its own browser profile; omit -import-browser-profile")
		}
		if err := cli.RunAmazonSetup(cfg, cli.AmazonImportOptions{
			Account:        amazonAccount,
			CookieFile:     cfg.Providers.Amazon.CookieFile,
			PlaywrightRoot: flags.PlaywrightRoot,
			Headless:       flags.Headless,
			SkipAuthCheck:  flags.SkipAuthCheck,
		}); err != nil {
			return errorf("Amazon setup failed: %v", err)
		}
		return 0
	}

	if amazonReturns {
		provider, createErr := cli.NewAmazonProviderWithLogger(cfg, rootLogger, amazonAccount)
		if createErr != nil {
			return errorf("Failed to create Amazon provider: %v", createErr)
		}
		returns, fetchErr := provider.FetchReturns(context.Background())
		if fetchErr != nil {
			return errorf("Failed to fetch Amazon returns: %v", fetchErr)
		}
		if printErr := cli.PrintAmazonReturns(os.Stdout, returns); printErr != nil {
			return errorf("Failed to print Amazon returns: %v", printErr)
		}
		return 0
	}

	if flags.ImportBrowserProfile != "" {
		if providerName != "amazon" {
			fmt.Printf("-import-browser-profile is only supported for the amazon provider\n")
			return 1
		}
		if err := cli.RunAmazonBrowserProfileImport(cfg, cli.AmazonImportOptions{
			ProfileDir:     flags.ImportBrowserProfile,
			Account:        amazonAccount,
			CookieFile:     cfg.Providers.Amazon.CookieFile,
			PlaywrightRoot: flags.PlaywrightRoot,
			Headless:       flags.Headless,
			SkipAuthCheck:  flags.SkipAuthCheck,
		}); err != nil {
			// Auth import failures can include local browser profile paths.
			// Keep them on the user's terminal instead of sending telemetry.
			return errorf("Amazon authentication failed: %v", err)
		}
		return 0
	}

	// Initialize shared dependencies (storage first so persistent categorization cache can use it)
	store, err := storage.NewStorage(cfg.Storage.DatabasePath)
	if err != nil {
		telemetry.CaptureError(err, providerName, "init")
		return errorf("Failed to initialize storage: %v", err)
	}
	defer func() { _ = store.Close() }()

	syncLogger := logging.WithSystem(rootLogger, "sync")

	var catCache categorizer.Cache
	if cfg.Categorizer.IsCacheEnabled() && !flags.NoCache {
		catCache = clients.NewStorageCache(store, syncLogger)
	}
	serviceClients, err := clients.NewClientsWithOptions(cfg, clients.ClientOptions{
		Cache:  catCache,
		Logger: rootLogger,
	})
	if err != nil {
		telemetry.CaptureError(err, providerName, "init")
		return errorf("Failed to initialize clients: %v", err)
	}

	ctx := context.Background()

	// Create provider based on subcommand
	var provider providers.OrderProvider
	switch providerName {
	case "costco":
		provider, err = cli.NewCostcoProviderWithLogger(cfg, rootLogger)
	case "walmart":
		provider, err = cli.NewWalmartProviderWithLogger(cfg, rootLogger)
	case "amazon":
		provider, err = cli.NewAmazonProviderWithLogger(cfg, rootLogger, amazonAccount)
	case "target":
		provider, err = cli.NewTargetProviderWithContext(ctx, cfg, rootLogger, targetAccount)
	default:
		fmt.Printf("Unknown provider: %s\n", providerName)
		printUsage()
		return 1
	}

	if err != nil {
		telemetry.CaptureError(err, providerName, "provider_create")
		return errorf("Failed to create provider: %v", err)
	}

	// Print compact startup banner immediately before external fetches begin.
	resolvedAccount := ""
	if providerName == "amazon" {
		resolvedAccount = amazonAccount
		if resolvedAccount == "" {
			resolvedAccount = "default"
		}
	}
	if providerName == "target" {
		resolvedAccount = targetAccount
	}
	cli.FprintStartupBanner(
		os.Stdout,
		provider.DisplayName(),
		flags.DryRun,
		flags.LookbackDays,
		flags.MaxOrders,
		flags.Force,
		flags.NoCache,
		resolvedAccount,
		flags.OrderID,
	)

	// Create orchestrator with sync-scoped logger and live CLI callbacks.
	opts := flags.ToSyncOptions()
	opts.FetchCallback = func(summary sync.FetchSummary) {
		cli.FprintFetchSummary(os.Stdout, summary)
	}
	opts.OrderCallback = func(report sync.OrderReport) {
		cli.RenderOrderReport(os.Stdout, report, flags.DryRun, flags.Verbose)
	}
	cli.ConfigureReviewFromConfig(&opts, flags, cfg.Categorizer.Rules, os.Stdin, os.Stdout, syncLogger)
	orchestrator := sync.NewOrchestrator(provider, serviceClients, store, syncLogger)
	result, err := orchestrator.Run(ctx, opts)

	if err != nil {
		telemetry.CaptureError(err, providerName, "sync")
		return errorf("Sync failed: %v", err)
	}

	// Print results (per-order errors were already rendered inline via OrderCallback)
	cli.FprintSyncSummary(os.Stdout, result, store, flags.DryRun, true)
	if result.Quit {
		fmt.Println("Review ended early; remaining orders were not processed.")
	}
	telemetry.CaptureSync(providerName, flags, result)
	return 0
}

// errorf prints an error directly to stderr and returns exit code 1 so deferred
// cleanup (telemetry flush, SQLite Close, log file Close) runs cleanly.
func errorf(format string, args ...any) int {
	_, _ = fmt.Fprintf(os.Stderr, "Error: "+format+"\n", args...)
	return 1
}

func printUsage() {
	fmt.Println("Usage: itemize <command> [flags]")
	fmt.Println()
	fmt.Println("Commands:")
	fmt.Println("  sync        Sync all enabled and configured providers & accounts")
	fmt.Println("  doctor      Check storage, Monarch, LLM categorizer, rules, and provider logins")
	fmt.Println("  serve       Start the API server")
	fmt.Println("  amazon      Sync Amazon orders")
	fmt.Println("  amazon setup -account <name>")
	fmt.Println("              Create an Amazon account and open Chromium for sign-in")
	fmt.Println("  amazon returns -account <name>")
	fmt.Println("              Read Amazon's return/refund ledger as JSON")
	fmt.Println("  costco      Sync Costco orders")
	fmt.Println("  walmart     Sync Walmart orders")
	fmt.Println("  target      Sync Target in-store and online orders")
	fmt.Println("  target set-session -account <name>")
	fmt.Println("              Save a target.com login from a DevTools 'Copy as cURL' read on stdin")
	fmt.Println("  target refresh -account <name>")
	fmt.Println("              Renew the saved Target login now (syncs renew it automatically)")
	fmt.Println("  target orders -account <name> [-days N | -order-id ID]")
	fmt.Println("              Print Target orders as itemize reads them (JSON); does not touch Monarch")
	fmt.Println("  cache list [filter]")
	fmt.Println("              List cached item-to-category mappings")
	fmt.Println("  cache delete <pattern>")
	fmt.Println("              Delete cached item mappings matching pattern")
	fmt.Println("  cache clear Clear all cached item mappings")
	fmt.Println("  learn [-days N] [-dry-run] [-provider P] [-yes] [-include-multi-item]")
	fmt.Println("              Learn categories you corrected in Monarch into the cache")
	fmt.Println("  version     Print version, commit, and build date (also: -version, --version)")
	fmt.Println()
	fmt.Println("Doctor Flags:")
	fmt.Println("  -offline         Skip network calls; inspect config, SQLite, rules, and local credentials")
	fmt.Println("  -json            Emit structured JSON report on stdout")
	fmt.Println("  -timeout dur     Per-check timeout (default 15s)")
	fmt.Println("  -providers list  Filter checks (e.g. monarch,costco,amazon:wife)")
	fmt.Println("  -exclude list    Skip checks (e.g. walmart,amazon:old)")
	fmt.Println()
	fmt.Println("Serve Flags:")
	fmt.Println("  -port int        Port to listen on (default 8080)")
	fmt.Println("  -verbose         Verbose output")
	fmt.Println()
	fmt.Println("Sync Flags:")
	fmt.Println("  -dry-run         Run without making changes")
	fmt.Println("  -days int        Number of days to look back (default 14, or per-provider config on 'sync')")
	fmt.Println("  -max int         Maximum orders to process (default 0 = all)")
	fmt.Println("  -force           Force reprocess already processed orders")
	fmt.Println("  -no-cache        Bypass persistent item categorization cache for this run")
	fmt.Println("  -interactive     Review each categorization before it is written (approve/edit/skip/quit)")
	fmt.Println("  -review-low      Only review orders with a low-confidence LLM item (implies -interactive)")
	fmt.Println("  -verbose         Verbose output")
	fmt.Println("  -providers list  Filter targets on 'itemize sync' (e.g. costco,amazon:wife)")
	fmt.Println("  -exclude list    Skip targets on 'itemize sync' (e.g. walmart)")
	fmt.Println("  -fail-fast       Stop 'itemize sync' on first target error")
	fmt.Println("  -order-id string Process only this specific order ID (single-provider commands only)")
	fmt.Println("  -account string  Account name (amazon and target)")
	fmt.Println("  -cookie-file string")
	fmt.Println("                  Explicit Amazon cookie file (amazon only)")
	fmt.Println("  -list-accounts   List saved Amazon cookie accounts and exit (amazon only)")
	fmt.Println()
	fmt.Println("Advanced Amazon Authentication:")
	fmt.Println("  -import-browser-profile string")
	fmt.Println("                  Import Amazon cookies from a Chromium/Playwright profile and exit (amazon only)")
	fmt.Println("  -playwright-root string")
	fmt.Println("                  Directory containing node_modules/playwright for Amazon cookie import")
	fmt.Println("  -headless        Run Amazon browser profile import headlessly")
	fmt.Println("  -skip-auth-check Skip Amazon auth validation after importing cookies")
	fmt.Println()
	fmt.Println("Environment Variables:")
	fmt.Println("  MONARCH_COOKIE             Monarch browser session cookie (required)")
	fmt.Println("  OPENAI_API_KEY             OpenAI API key")
	fmt.Println("  ANTHROPIC_API_KEY          Anthropic Claude API key")
	fmt.Println("  CATEGORIZER_PROVIDER       Force backend: 'openai' or 'anthropic'")
	fmt.Println("  ITEMIZE_NO_TELEMETRY       Set to 1 to disable anonymous usage telemetry")
	fmt.Println()
	fmt.Println("Provider-Specific Environment Variables:")
	fmt.Println("  AMAZON_ACCOUNT_NAME        Amazon cookie account name (optional)")
	fmt.Println("                             Run 'itemize amazon setup -account <name>' first")
	fmt.Println("  AMAZON_COOKIE_FILE         Explicit amazon-go cookie file (optional)")
	fmt.Println("  TARGET_ACCOUNT_NAME        Target session account name (optional, default 'default')")
	fmt.Println("  ITEMIZE_TARGET_DIR         Where Target sessions are saved (default ~/.itemize/target)")
	fmt.Println("  ITEMIZE_TARGET_DUMP_DIR    Save every Target API response here (for debugging)")
}
