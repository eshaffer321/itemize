package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/clients/oauth"
	openaiclient "github.com/eshaffer321/itemize/internal/adapters/clients/openai"
	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/api"
	authsvc "github.com/eshaffer321/itemize/internal/application/auth"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/owners"
	apprules "github.com/eshaffer321/itemize/internal/application/rules"
	"github.com/eshaffer321/itemize/internal/application/service"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/logging"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/infrastructure/telemetry"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// ServeFlags holds the CLI flags for the serve and ui commands.
type ServeFlags struct {
	Host    string
	Port    int
	Open    bool
	Verbose bool
	// AllowedOrigins is the parsed -allowed-origins list; it applies only when
	// AllowedOriginsSet (an explicit -allowed-origins="" disables CORS origins).
	AllowedOrigins      []string
	AllowInsecureRemote bool
	// *Set record flags given explicitly on the command line so their defaults
	// never clobber config.yaml server: settings.
	HostSet           bool
	PortSet           bool
	AllowedOriginsSet bool
}

// ParseServeFlags parses CLI flags for the serve command using an isolated FlagSet.
func ParseServeFlags(args []string, errOut io.Writer) (*ServeFlags, error) {
	return parseServeFlags("serve", false, args, errOut)
}

// ParseUIFlags parses CLI flags for the ui command (same flags as serve, with
// -open defaulting to true).
func ParseUIFlags(args []string, errOut io.Writer) (*ServeFlags, error) {
	return parseServeFlags("ui", true, args, errOut)
}

func parseServeFlags(cmdName string, defaultOpen bool, args []string, errOut io.Writer) (*ServeFlags, error) {
	flags := &ServeFlags{}
	fs := flag.NewFlagSet(cmdName, flag.ContinueOnError)
	if errOut == nil {
		errOut = io.Discard
	}
	fs.SetOutput(errOut)
	var allowedOrigins string
	fs.StringVar(&flags.Host, "host", api.DefaultHost, "Host address to bind to (overrides server.host)")
	fs.IntVar(&flags.Port, "port", 8080, "Port to listen on (overrides server.port)")
	fs.BoolVar(&flags.Open, "open", defaultOpen, "Open the local Web UI in the default browser once listening (loopback interactive sessions only)")
	fs.StringVar(&allowedOrigins, "allowed-origins", "", "Comma-separated CORS origins; replaces defaults, empty disables (overrides ITEMIZE_API_ALLOWED_ORIGINS and server.allowed_origins)")
	fs.BoolVar(&flags.AllowInsecureRemote, "allow-insecure-remote", false, "Allow a non-loopback -host without ITEMIZE_API_TOKEN (unauthenticated; not recommended)")
	fs.BoolVar(&flags.Verbose, "verbose", false, "Verbose output")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "host":
			flags.HostSet = true
		case "port":
			flags.PortSet = true
		case "allowed-origins":
			flags.AllowedOriginsSet = true
			flags.AllowedOrigins = config.SplitCommaList(allowedOrigins)
		}
	})
	return flags, nil
}

// resolveServeAPIConfig merges serve settings with precedence
// CLI flag > env (already merged into cfg by the config loader) > config.yaml
// server: > built-in defaults, then validates the result.
func resolveServeAPIConfig(cfg *config.Config, flags *ServeFlags) (api.Config, error) {
	// Refuse to start with optional authentication if config.yaml existed on
	// disk but failed to parse (e.g. a syntax error would otherwise silently
	// drop a configured server.api_token on loopback binds). Missing-file
	// fallback leaves LoadError nil and remains allowed.
	if cfg != nil && cfg.LoadError != nil {
		return api.Config{}, fmt.Errorf("%w: %w", api.ErrInvalidConfig, cfg.LoadError)
	}

	apiCfg := api.DefaultConfig()

	apiCfg.Host = flags.Host
	if !flags.HostSet && strings.TrimSpace(cfg.Server.Host) != "" {
		apiCfg.Host = strings.TrimSpace(cfg.Server.Host)
	}
	apiCfg.Port = flags.Port
	if !flags.PortSet && cfg.Server.Port != 0 {
		apiCfg.Port = cfg.Server.Port
	}

	switch {
	case flags.AllowedOriginsSet:
		apiCfg.AllowedOrigins = append([]string{}, flags.AllowedOrigins...)
	case cfg.Server.AllowedOrigins != nil:
		apiCfg.AllowedOrigins = append([]string{}, cfg.Server.AllowedOrigins...)
	}

	apiCfg.BearerToken = cfg.Server.APIToken
	apiCfg.AllowInsecureRemote = flags.AllowInsecureRemote

	if err := apiCfg.Validate(); err != nil {
		return api.Config{}, err
	}
	return apiCfg, nil
}

const (
	defaultServeShutdownTimeout = 30 * time.Second
	browserOpenTimeout          = 5 * time.Second
)

type serveDeps struct {
	openStorage       func(dbPath string) (storage.Repository, error)
	newCredStore      func(logger *slog.Logger) credentials.Store
	newConnectService func(cfg *config.Config, store credentials.Store, logger *slog.Logger) *appconnect.Service
	initClients       func(cfg *config.Config, opts clients.ClientOptions) (*clients.Clients, error)
	newMonarch        func(cfg *config.Config, logger *slog.Logger) (*monarch.Client, error)
	doctorDeps        func(store storage.Repository, logger *slog.Logger) doctor.Deps
	discoverTargets   func(cfg *config.Config) (targets.Discovery, error)
	discoverCostco    func() ([]string, bool, error)
	ownersPath        func() (string, error)
	rulesPath         func(cfg *config.Config) (string, error)
	providerFactory   func(jobBaseLogger func(*config.Config, bool) *slog.Logger) map[string]service.ProviderFactory
	openBrowser       func(ctx context.Context, targetURL string) error
	isInteractive     func() bool
	out               io.Writer
	shutdownTimeout   time.Duration
}

func defaultServeDeps() serveDeps {
	return serveDeps{
		openStorage: func(dbPath string) (storage.Repository, error) {
			return storage.NewStorage(dbPath)
		},
		newCredStore:      credentials.DefaultStore,
		newConnectService: newDefaultConnectService,
		initClients:       clients.NewClientsWithOptions,
		newMonarch:        clients.NewMonarchClient,
		doctorDeps: func(store storage.Repository, logger *slog.Logger) doctor.Deps {
			d := DefaultDoctorDeps(logger)
			// Reuse the server's already-open SQLite handle instead of calling
			// storage.NewStorage (and re-running goose migrations) per request.
			d.CheckStorage = func(_ context.Context, c *config.Config) (doctor.StorageStatus, error) {
				return doctor.CheckStorageRepo(store, c)
			}
			return d
		},
		discoverTargets: DiscoverTargets,
		discoverCostco:  connectadapter.DiscoverCostcoState,
		ownersPath:      config.DefaultOwnersPath,
		rulesPath:       config.ResolveRulesConfigPath,
		providerFactory: newServeProviderFactory,
		openBrowser:     oauth.OpenBrowser,
		isInteractive:   defaultBrowserInteractiveEnv,
		out:             os.Stdout,
		shutdownTimeout: defaultServeShutdownTimeout,
	}
}

func defaultBrowserInteractiveEnv() bool {
	if strings.TrimSpace(os.Getenv("CI")) != "" {
		return false
	}
	if !isReaderTerminal(os.Stdin) && !isReaderTerminal(os.Stdout) {
		return false
	}
	if runtime.GOOS == "linux" &&
		strings.TrimSpace(os.Getenv("DISPLAY")) == "" &&
		strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) == "" {
		return false
	}
	return true
}

// RunServe runs the API server.
func RunServe(cfg *config.Config, flags *ServeFlags) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return runServe(ctx, cfg, flags, defaultServeDeps())
}

func runServe(ctx context.Context, cfg *config.Config, flags *ServeFlags, deps serveDeps) error {
	// Set up unified root logger before storage/clients so all subsystems share
	// one configuration and one file sink.
	rootLogger := logging.NewLoggerWithOptions(logging.ServeOptions(cfg.Observability.Logging, flags.Verbose))
	defer logging.CloseLogFile()
	slog.SetDefault(rootLogger)
	logger := logging.WithSystem(rootLogger, "api")

	// Resolve and validate API settings before opening storage or clients so a
	// misconfigured bind (e.g. non-loopback without ITEMIZE_API_TOKEN) fails fast.
	apiCfg, err := resolveServeAPIConfig(cfg, flags)
	if err != nil {
		return err
	}

	// Initialize storage
	store, err := deps.openStorage(cfg.Storage.DatabasePath)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	// Initialize thread-safe household owners service independently of LLM client
	// initialization so /api/owners works with MONARCH_COOKIE alone and SyncService
	// sees live owner updates without restarting.
	var ownersSvc *owners.Service
	if deps.ownersPath != nil {
		if ownersPath, pathErr := deps.ownersPath(); pathErr != nil {
			logger.Warn("failed to resolve owners path, owners endpoints will be disabled", slog.Any("error", pathErr))
		} else if svc, svcErr := owners.NewService(cfg, ownersPath, deps.discoverTargets); svcErr != nil {
			logger.Warn("failed to initialize owners service, owners endpoints will be disabled", slog.Any("error", svcErr))
		} else {
			ownersSvc = svc
		}
	}

	// Initialize thread-safe categorization rules service so /api/rules mutations
	// persist to config.yaml and take effect across sync, cache suggestions,
	// doctor, status, and learn without restarting `itemize serve`.
	var rulesSvc *apprules.Service
	if deps.rulesPath != nil {
		if rulesPath, pathErr := deps.rulesPath(cfg); pathErr != nil {
			logger.Warn("failed to resolve rules config path, rules endpoints will be disabled", slog.Any("error", pathErr))
		} else if svc, svcErr := apprules.NewService(cfg, rulesPath); svcErr != nil {
			logger.Warn("failed to initialize rules service, rules endpoints will be disabled", slog.Any("error", svcErr))
		} else {
			rulesSvc = svc
		}
	}

	effectiveSyncConfig := func() *config.Config {
		cur := cfg
		if ownersSvc != nil {
			if eff := ownersSvc.EffectiveConfig(); eff != nil {
				cur = eff
			}
		}
		if rulesSvc != nil {
			return rulesSvc.ApplyToConfig(cur)
		}
		return cur
	}

	// Initialize credential store, shared AI auth service, and connect service
	// before Monarch/LLM setup so /api/auth/* and /api/connect/* are always
	// mounted even without configured credentials.
	var credStore credentials.Store
	var authService *authsvc.Service
	if deps.newCredStore != nil {
		credStore = deps.newCredStore(rootLogger)
		if credStore != nil {
			authService = newDefaultAuthService(credStore, rootLogger)
		}
	}
	var connectService *appconnect.Service
	if deps.newConnectService != nil {
		connectService = deps.newConnectService(cfg, credStore, rootLogger)
	}

	// Always mount sync service with a per-job client factory so credentials
	// saved or removed via /api/auth/* (or `itemize auth`) take effect on the
	// next sync without restarting `itemize serve`.
	var syncService *service.SyncService
	if deps.initClients != nil {
		var catCache categorizer.Cache
		if cfg.Categorizer.IsCacheEnabled() {
			catCache = clients.NewStorageCache(store, logger)
		}
		jobBaseLogger := func(c *config.Config, verbose bool) *slog.Logger {
			if verbose && !flags.Verbose {
				return logging.NewLoggerWithOptions(logging.ServeOptions(c.Observability.Logging, true))
			}
			return rootLogger
		}

		var providerFactory map[string]service.ProviderFactory
		if deps.providerFactory != nil {
			providerFactory = deps.providerFactory(jobBaseLogger)
		}

		siwcRefresh := &openaiclient.SIWCRefreshState{}
		syncOpts := []service.SyncServiceOption{
			service.WithFixHintForError(targetFixHintForError(cfg)),
			service.WithClientFactory(func() (*clients.Clients, error) {
				return deps.initClients(effectiveSyncConfig(), clients.ClientOptions{
					Cache:       catCache,
					Logger:      rootLogger,
					Store:       credStore,
					SIWCRefresh: siwcRefresh,
				})
			}),
		}
		if deps.discoverTargets != nil {
			syncOpts = append(syncOpts, service.WithTargetDiscoverer(deps.discoverTargets))
		}
		if deps.discoverCostco != nil {
			syncOpts = append(syncOpts, service.WithCostcoDiscoverer(deps.discoverCostco))
		}
		if ownersSvc != nil {
			syncOpts = append(syncOpts, service.WithOwnerResolver(ownersSvc.ResolveTargetOwner))
		}
		syncService = service.NewSyncService(cfg, nil, store, rootLogger, providerFactory, syncOpts...)

		// Start background cleanup for stale jobs (checks every 5 minutes)
		syncService.StartBackgroundCleanup(5 * time.Minute)

		logger.Info("sync service initialized", "providers", []string{"walmart", "costco", "amazon", "target", "homedepot"})
	}

	// Create API config
	apiCfg.OnFirstAPIRequest = func(routeGroup string) {
		telemetry.CaptureCommand("serve_api", telemetry.CommandMeta{
			Tags: map[string]string{"route_group": routeGroup},
		})
	}

	// Build optional server dependencies so status, doctor, providers,
	// categories, transactions, undo, learn, auth, and connect stay mounted and
	// resolve Monarch lazily without restarting `itemize serve`.
	serverOpts := []api.ServerOption{
		api.WithAppConfig(cfg),
	}
	if authService != nil {
		serverOpts = append(serverOpts, api.WithAuthService(authService))
	}
	if connectService != nil {
		serverOpts = append(serverOpts, api.WithConnectService(connectService))
	}
	if deps.doctorDeps != nil {
		serverOpts = append(serverOpts, api.WithDoctorDeps(deps.doctorDeps(store, rootLogger)))
	}
	if deps.discoverTargets != nil {
		serverOpts = append(serverOpts, api.WithTargetDiscovery(deps.discoverTargets))
	}
	if ownersSvc != nil {
		serverOpts = append(serverOpts, api.WithOwnersService(ownersSvc))
	}
	if rulesSvc != nil {
		serverOpts = append(serverOpts, api.WithRulesService(rulesSvc))
	}
	if deps.newMonarch != nil {
		// Resolve Monarch lazily on demand for /api/transactions, /api/categories,
		// /api/undo/*, /api/learn, and /api/owners so newly saved credentials take
		// effect without restarting `itemize serve`.
		serverOpts = append(serverOpts, api.WithMonarchProvider(func() (*monarch.Client, error) {
			return deps.newMonarch(cfg, rootLogger)
		}))
	}

	out := deps.out
	if out == nil {
		out = os.Stdout
	}
	var outMu sync.Mutex
	printfOut := func(format string, args ...any) {
		outMu.Lock()
		_, _ = fmt.Fprintf(out, format, args...)
		outMu.Unlock()
	}

	var server *api.Server
	var browserWG sync.WaitGroup
	serverOpts = append(serverOpts, api.WithOnListening(func(boundAddr string) {
		// Use server.SameOrigin() as the single source of truth for loopback UI
		// URLs so binds like "-host localhost" open http://localhost:<port>,
		// matching the server's CORS same-origin policy instead of 127.0.0.1.
		uiURL := ""
		if server != nil {
			uiURL = server.SameOrigin()
		}
		isLoopbackURL := uiURL != ""
		displayURL := uiURL
		if displayURL == "" {
			displayURL = "http://" + boundAddr
		}
		printfOut("Web UI available at %s\n", displayURL)
		if syncService != nil {
			printfOut("Sync API available at %s/api/sync\n", displayURL)
		} else {
			printfOut("Sync API disabled (client initialization failed)\n")
		}
		if !flags.Open {
			return
		}
		if !api.IsLoopbackHost(apiCfg.Host) || !isLoopbackURL {
			logger.Info("skipping automatic browser launch for non-loopback bind", "addr", boundAddr)
			printfOut("Skipping automatic browser launch for non-loopback bind; open %s manually\n", displayURL)
			return
		}
		if deps.isInteractive != nil && !deps.isInteractive() {
			logger.Info("skipping automatic browser launch in non-interactive environment", "url", uiURL)
			printfOut("Skipping automatic browser launch in non-interactive environment; open %s manually\n", uiURL)
			return
		}
		openBrowser := deps.openBrowser
		if openBrowser == nil {
			openBrowser = oauth.OpenBrowser
		}
		browserWG.Add(1)
		go func() {
			defer browserWG.Done()
			openCtx, openCancel := context.WithTimeout(ctx, browserOpenTimeout)
			defer openCancel()
			if openErr := openBrowser(openCtx, uiURL); openErr != nil {
				if errors.Is(openErr, oauth.ErrBrowserLaunchUnconfirmed) {
					logger.Debug("browser launcher stayed running past startup grace period", "url", uiURL)
					return
				}
				if errors.Is(openErr, context.Canceled) {
					return
				}
				logger.Warn("could not open browser automatically", "url", uiURL, "error", openErr)
				printfOut("Could not open browser automatically (%v); open %s manually\n", openErr, uiURL)
				return
			}
			logger.Info("opened Web UI in browser", "url", uiURL)
		}()
	}))

	// Create and start server
	server = api.NewServer(apiCfg, store, syncService, logger, serverOpts...)

	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- server.Start()
	}()

	select {
	case err := <-startErrCh:
		shutdownCtx, cancel := context.WithTimeout(context.Background(), serveShutdownTimeout(deps.shutdownTimeout))
		defer cancel()
		srvShutdownErr, syncShutdownErr := drainServe(shutdownCtx, server, syncService, logger)
		browserWG.Wait()
		return errors.Join(err, srvShutdownErr, syncShutdownErr)
	case <-ctx.Done():
		logger.Info("received shutdown signal")

		shutdownCtx, cancel := context.WithTimeout(context.Background(), serveShutdownTimeout(deps.shutdownTimeout))
		defer cancel()

		srvShutdownErr, syncShutdownErr := drainServe(shutdownCtx, server, syncService, logger)

		startErr := <-startErrCh
		browserWG.Wait()
		if shutdownErr := errors.Join(startErr, srvShutdownErr, syncShutdownErr); shutdownErr != nil {
			return shutdownErr
		}
		logger.Info("server stopped")
		return nil
	}
}

func serveShutdownTimeout(configured time.Duration) time.Duration {
	if configured <= 0 {
		return defaultServeShutdownTimeout
	}
	return configured
}

// drainServe shuts down HTTP intake/auth wait goroutines and sync workers
// concurrently under shutdownCtx so a slow HTTP handler cannot delay worker cancellation.
func drainServe(shutdownCtx context.Context, server *api.Server, syncService *service.SyncService, logger *slog.Logger) (error, error) {
	srvShutdownErrCh := make(chan error, 1)
	go func() {
		srvShutdownErrCh <- server.Shutdown(shutdownCtx)
	}()

	var syncShutdownErr error
	if syncService != nil {
		syncShutdownErr = syncService.Shutdown(shutdownCtx)
		if syncShutdownErr != nil {
			logger.Error("sync service shutdown error", slog.Any("error", syncShutdownErr))
		}
	}

	srvShutdownErr := <-srvShutdownErrCh
	if srvShutdownErr != nil {
		logger.Error("server shutdown error", slog.Any("error", srvShutdownErr))
	}
	return srvShutdownErr, syncShutdownErr
}

// newServeProviderFactory returns the providers POST /api/sync and
// POST /api/sync/all accept, delegating construction to newProviderForAccount.
// jobBaseLogger picks the base logger for a job; nil uses the default logger.
func newServeProviderFactory(jobBaseLogger func(*config.Config, bool) *slog.Logger) map[string]service.ProviderFactory {
	if jobBaseLogger == nil {
		jobBaseLogger = func(*config.Config, bool) *slog.Logger { return slog.Default() }
	}
	factories := make(map[string]service.ProviderFactory, len(targets.AllProviders))
	for _, name := range targets.AllProviders {
		factories[name] = func(jobCtx context.Context, c *config.Config, account string, verbose bool) (providers.OrderProvider, error) {
			return newProviderForAccount(jobCtx, c, jobBaseLogger(c, verbose), name, account)
		}
	}
	return factories
}
