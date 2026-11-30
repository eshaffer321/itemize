package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/cli"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/logging"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/infrastructure/telemetry"
	"github.com/eshaffer321/itemize/internal/version"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	command := os.Args[1]

	// Handle version reporting separately, both as a subcommand
	// (`itemize version`) and as a flag (`itemize -version`/`--version`),
	// so a stale local binary is obvious without a git log spelunk.
	if command == "version" || command == "-version" || command == "--version" {
		fmt.Println(version.String())
		return
	}

	// Handle serve command separately
	if command == "serve" {
		os.Args = append([]string{os.Args[0]}, os.Args[2:]...)
		cfg := config.LoadOrEnv()
		flags := cli.ParseServeFlags()
		if err := cli.RunServe(cfg, flags); err != nil {
			telemetry.CaptureError(err, "serve", "serve")
			fatalf("Server error: %v", err)
		}
		return
	}

	// Handle cache management commands separately (no Monarch or LLM keys required)
	if command == "cache" {
		cfg := config.LoadOrEnv()
		rootLogger := logging.NewLoggerWithOptions(logging.CLIOptions(cfg.Observability.Logging, false))
		defer logging.CloseLogFile()
		slog.SetDefault(rootLogger)

		store, err := storage.NewStorage(cfg.Storage.DatabasePath)
		if err != nil {
			fatalf("Failed to initialize storage: %v", err)
		}
		defer func() { _ = store.Close() }()

		if err := cli.RunCacheCommand(store, os.Args[2:], os.Stdout); err != nil {
			fatalf("%v", err)
		}
		return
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
		fatalf("Unexpected positional arguments are only supported for the amazon provider")
	}

	amazonAccount := ""
	if providerName == "amazon" {
		if amazonSetup {
			amazonAccount, err = cli.ResolveAmazonSetupAccount(flags.Account, flags.ExtraArgs)
		} else {
			amazonAccount, err = cli.ResolveAmazonAccount(cfg, flags.Account, flags.ExtraArgs)
		}
		if err != nil {
			fatalf("Invalid Amazon account arguments: %v", err)
		}
	}
	targetAccount := flags.Account
	if targetAccount == "" {
		targetAccount = "default"
	}
	if providerName != "amazon" && providerName != "target" && flags.Account != "" {
		fatalf("-account is only supported for the amazon and target providers")
	}

	switch targetSubcommand {
	case "refresh":
		if err := cli.RunTargetRefresh(context.Background(), cfg, flags.Verbose, targetAccount, os.Stdout); err != nil {
			fatalf("Target login for %s: %v", targetAccount, err)
		}
		return
	case "set-session":
		if err := cli.RunTargetSetSession(context.Background(), targetAccount, os.Stdin, os.Stdout); err != nil {
			fatalf("Target session for %s: %v", targetAccount, err)
		}
		return
	case "orders":
		provider, createErr := cli.NewTargetProviderWithLogger(cfg, rootLogger, targetAccount)
		if createErr != nil {
			fatalf("Failed to create Target provider: %v", createErr)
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
			fatalf("Failed to fetch Target orders: %v", fetchErr)
		}
		if printErr := cli.PrintTargetOrders(os.Stdout, orders); printErr != nil {
			fatalf("Failed to print Target orders: %v", printErr)
		}
		return
	}

	if flags.ListAccounts {
		if providerName != "amazon" {
			fmt.Printf("-list-accounts is only supported for the amazon provider\n")
			os.Exit(1)
		}
		if len(flags.ExtraArgs) > 0 {
			fatalf("-list-accounts does not accept account arguments; use -account when syncing")
		}
		accounts, err := cli.ListAmazonAccounts(cfg)
		if err != nil {
			fatalf("Failed to list Amazon accounts: %v", err)
		}
		if len(accounts) == 0 {
			fmt.Println("No saved Amazon accounts found.")
			fmt.Println("Run 'itemize amazon setup -account <name>' to create one.")
			return
		}
		fmt.Println("Saved Amazon accounts:")
		for _, account := range accounts {
			fmt.Printf("  %s\n", account)
		}
		fmt.Println()
		fmt.Println("Use with: itemize amazon -account <name>")
		return
	}

	if amazonSetup {
		if flags.ImportBrowserProfile != "" {
			fatalf("amazon setup creates its own browser profile; omit -import-browser-profile")
		}
		if err := cli.RunAmazonSetup(cfg, cli.AmazonImportOptions{
			Account:        amazonAccount,
			CookieFile:     cfg.Providers.Amazon.CookieFile,
			PlaywrightRoot: flags.PlaywrightRoot,
			Headless:       flags.Headless,
			SkipAuthCheck:  flags.SkipAuthCheck,
		}); err != nil {
			fatalf("Amazon setup failed: %v", err)
		}
		return
	}

	if amazonReturns {
		provider, createErr := cli.NewAmazonProviderWithLogger(cfg, rootLogger, amazonAccount)
		if createErr != nil {
			fatalf("Failed to create Amazon provider: %v", createErr)
		}
		returns, fetchErr := provider.FetchReturns(context.Background())
		if fetchErr != nil {
			fatalf("Failed to fetch Amazon returns: %v", fetchErr)
		}
		if printErr := cli.PrintAmazonReturns(os.Stdout, returns); printErr != nil {
			fatalf("Failed to print Amazon returns: %v", printErr)
		}
		return
	}

	if flags.ImportBrowserProfile != "" {
		if providerName != "amazon" {
			fmt.Printf("-import-browser-profile is only supported for the amazon provider\n")
			os.Exit(1)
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
			fatalf("Amazon authentication failed: %v", err)
		}
		return
	}

	// Initialize shared dependencies (storage first so persistent categorization cache can use it)
	store, err := storage.NewStorage(cfg.Storage.DatabasePath)
	if err != nil {
		telemetry.CaptureError(err, providerName, "init")
		fatalf("Failed to initialize storage: %v", err)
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
		fatalf("Failed to initialize clients: %v", err)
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
		provider, err = cli.NewTargetProviderWithLogger(cfg, rootLogger, targetAccount)
	default:
		fmt.Printf("Unknown provider: %s\n", providerName)
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		telemetry.CaptureError(err, providerName, "provider_create")
		fatalf("Failed to create provider: %v", err)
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
	orchestrator := sync.NewOrchestrator(provider, serviceClients, store, syncLogger)
	result, err := orchestrator.Run(ctx, opts)

	if err != nil {
		telemetry.CaptureError(err, providerName, "sync")
		fatalf("Sync failed: %v", err)
	}

	// Print results (per-order errors were already rendered inline via OrderCallback)
	cli.FprintSyncSummary(os.Stdout, result, store, flags.DryRun, true)
	telemetry.CaptureSync(providerName, flags, result)
}

// fatalf prints an error directly to stderr, closes any open log file, and exits.
// Using stderr directly avoids slog.SetDefault routing stdlib log.Fatalf at INFO level
// (which would be hidden under the default WARN console threshold).
func fatalf(format string, args ...any) {
	_, _ = fmt.Fprintf(os.Stderr, "Error: "+format+"\n", args...)
	logging.CloseLogFile()
	os.Exit(1)
}

func printUsage() {
	fmt.Println("Usage: itemize <command> [flags]")
	fmt.Println()
	fmt.Println("Commands:")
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
	fmt.Println("  version     Print version, commit, and build date (also: -version, --version)")
	fmt.Println()
	fmt.Println("Serve Flags:")
	fmt.Println("  -port int        Port to listen on (default 8080)")
	fmt.Println("  -verbose         Verbose output")
	fmt.Println()
	fmt.Println("Sync Flags:")
	fmt.Println("  -dry-run         Run without making changes")
	fmt.Println("  -days int        Number of days to look back (default 14)")
	fmt.Println("  -max int         Maximum orders to process (default 0 = all)")
	fmt.Println("  -force           Force reprocess already processed orders")
	fmt.Println("  -no-cache        Bypass persistent item categorization cache for this run")
	fmt.Println("  -verbose         Verbose output")
	fmt.Println("  -order-id string Process only this specific order ID (limits blast radius)")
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
	fmt.Println("                             Run 'itemize amazon -import-browser-profile <profile-dir> -account <name>' first")
	fmt.Println("  AMAZON_COOKIE_FILE         Explicit amazon-go cookie file (optional)")
	fmt.Println("  ITEMIZE_TARGET_DIR         Where Target sessions are saved (default ~/.itemize/target)")
	fmt.Println("  ITEMIZE_TARGET_DUMP_DIR    Save every Target API response here (for debugging)")
}
