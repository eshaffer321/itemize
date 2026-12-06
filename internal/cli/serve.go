package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/api"
	"github.com/eshaffer321/itemize/internal/application/service"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/logging"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/infrastructure/telemetry"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// ServeFlags holds the CLI flags for the serve command.
type ServeFlags struct {
	Host    string
	Port    int
	Verbose bool
}

// ParseServeFlags parses CLI flags for the serve command using an isolated FlagSet.
func ParseServeFlags(args []string, errOut io.Writer) (*ServeFlags, error) {
	flags := &ServeFlags{}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	if errOut == nil {
		errOut = io.Discard
	}
	fs.SetOutput(errOut)
	fs.StringVar(&flags.Host, "host", api.DefaultHost, "Host address to bind to")
	fs.IntVar(&flags.Port, "port", 8080, "Port to listen on")
	fs.BoolVar(&flags.Verbose, "verbose", false, "Verbose output")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	return flags, nil
}

// RunServe runs the API server.
func RunServe(cfg *config.Config, flags *ServeFlags) error {
	// Set up unified root logger before storage/clients so all subsystems share
	// one configuration and one file sink.
	rootLogger := logging.NewLoggerWithOptions(logging.ServeOptions(cfg.Observability.Logging, flags.Verbose))
	defer logging.CloseLogFile()
	slog.SetDefault(rootLogger)
	logger := logging.WithSystem(rootLogger, "api")

	// Initialize storage
	store, err := storage.NewStorage(cfg.Storage.DatabasePath)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	// Initialize clients for sync service
	var syncService *service.SyncService
	var catCache categorizer.Cache
	if cfg.Categorizer.IsCacheEnabled() {
		catCache = clients.NewStorageCache(store, logger)
	}
	serviceClients, err := clients.NewClientsWithOptions(cfg, clients.ClientOptions{
		Cache:  catCache,
		Logger: rootLogger,
	})
	if err != nil {
		logger.Warn("failed to initialize clients, sync endpoints will be disabled", slog.Any("error", err))
	} else {
		jobBaseLogger := func(c *config.Config, verbose bool) *slog.Logger {
			if verbose && !flags.Verbose {
				return logging.NewLoggerWithOptions(logging.ServeOptions(c.Observability.Logging, true))
			}
			return rootLogger
		}

		providerFactory := newServeProviderFactory(jobBaseLogger)

		// Create sync service
		syncService = service.NewSyncService(cfg, serviceClients, store, rootLogger, providerFactory)

		// Start background cleanup for stale jobs (checks every 5 minutes)
		syncService.StartBackgroundCleanup(5 * time.Minute)

		logger.Info("sync service initialized", "providers", []string{"walmart", "costco", "amazon", "target", "homedepot"})
	}

	// Create API config
	apiCfg := api.DefaultConfig()
	apiCfg.Host = flags.Host
	apiCfg.Port = flags.Port
	apiCfg.OnFirstAPIRequest = func(routeGroup string) {
		telemetry.CaptureCommand("serve_api", telemetry.CommandMeta{
			Tags: map[string]string{"route_group": routeGroup},
		})
	}

	// Get monarch client for transactions API (may be nil if client init failed)
	var monarchClient *monarch.Client
	if serviceClients != nil {
		monarchClient = serviceClients.Monarch
	}

	// Create and start server
	server := api.NewServer(apiCfg, store, syncService, monarchClient, logger)

	// Handle graceful shutdown
	done := make(chan bool, 1)
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-quit
		logger.Info("received shutdown signal")

		// Stop background cleanup if sync service is running
		if syncService != nil {
			syncService.StopBackgroundCleanup()
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		if err := server.Shutdown(ctx); err != nil {
			logger.Error("server shutdown error", slog.Any("error", err))
		}
		close(done)
	}()

	// Log server info
	if syncService != nil {
		fmt.Printf("Sync API available at http://%s/api/sync\n", apiCfg.ListenAddr())
	} else {
		fmt.Printf("Sync API disabled (client initialization failed)\n")
	}

	// Start server (blocks until shutdown)
	if err := server.Start(); err != nil {
		return err
	}

	<-done
	logger.Info("server stopped")
	return nil
}

// newServeProviderFactory returns the providers POST /api/sync accepts.
// jobBaseLogger picks the base logger for a job; nil uses the default logger.
func newServeProviderFactory(jobBaseLogger func(*config.Config, bool) *slog.Logger) map[string]service.ProviderFactory {
	if jobBaseLogger == nil {
		jobBaseLogger = func(*config.Config, bool) *slog.Logger { return slog.Default() }
	}
	return map[string]service.ProviderFactory{
		"walmart": func(_ context.Context, c *config.Config, _ string, verbose bool) (providers.OrderProvider, error) {
			return NewWalmartProviderWithLogger(c, jobBaseLogger(c, verbose))
		},
		"costco": func(_ context.Context, c *config.Config, _ string, verbose bool) (providers.OrderProvider, error) {
			return NewCostcoProviderWithLogger(c, jobBaseLogger(c, verbose))
		},
		"amazon": func(_ context.Context, c *config.Config, account string, verbose bool) (providers.OrderProvider, error) {
			return NewAmazonProviderWithLogger(c, jobBaseLogger(c, verbose), account)
		},
		"target": func(jobCtx context.Context, c *config.Config, account string, verbose bool) (providers.OrderProvider, error) {
			return NewTargetProviderWithContext(jobCtx, c, jobBaseLogger(c, verbose), ResolveTargetAccount(c, account))
		},
		"homedepot": func(_ context.Context, c *config.Config, _ string, verbose bool) (providers.OrderProvider, error) {
			return NewHomeDepotProviderWithLogger(c, jobBaseLogger(c, verbose))
		},
	}
}
