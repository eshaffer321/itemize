package api

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/api/handlers"
	"github.com/eshaffer321/itemize/internal/api/middleware"
	authsvc "github.com/eshaffer321/itemize/internal/application/auth"
	appconnect "github.com/eshaffer321/itemize/internal/application/connect"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/owners"
	apprules "github.com/eshaffer321/itemize/internal/application/rules"
	"github.com/eshaffer321/itemize/internal/application/service"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/webui"
	"github.com/eshaffer321/itemize/web"
)

// DefaultHost is the default loopback address used by the API server.
const DefaultHost = "127.0.0.1"

// MinBearerTokenLength is the minimum accepted API bearer token length.
const MinBearerTokenLength = 16

// Per-route connection deadlines for ordinary (non-streaming) routes. The
// http.Server runs without ReadTimeout/WriteTimeout so streaming routes are not
// cut off; these are applied per route via middleware.Deadlines instead.
const (
	defaultRouteReadTimeout       = 15 * time.Second
	defaultRouteWriteTimeout      = 30 * time.Second
	transactionsRouteWriteTimeout = 60 * time.Second
)

var (
	// ErrInsecureNonLoopbackBind is returned when the server would bind a
	// non-loopback address without a bearer token. The message contains
	// "not set" so telemetry classifies it as a config error.
	ErrInsecureNonLoopbackBind = errors.New("refusing to bind API server to a non-loopback address without authentication: ITEMIZE_API_TOKEN is not set (set it, or pass -allow-insecure-remote)")
	// ErrInvalidConfig is returned for invalid allowed origins or a malformed
	// bearer token. Wrapped messages never include the token.
	ErrInvalidConfig = errors.New("invalid API server config")
)

// Config holds API server configuration.
type Config struct {
	Host           string
	Port           int
	AllowedOrigins []string
	// BearerToken, when non-blank, requires "Authorization: Bearer <token>" on
	// every /api/* route. It must never be logged.
	BearerToken string
	// AllowInsecureRemote permits a non-loopback bind without BearerToken.
	AllowInsecureRemote bool
	OnFirstAPIRequest   func(routeGroup string)
}

// DefaultConfig returns sensible defaults for the API server.
func DefaultConfig() Config {
	return Config{
		Host:           DefaultHost,
		Port:           8080,
		AllowedOrigins: middleware.DefaultAllowedOrigins(),
	}
}

// bearerToken returns the configured token, treating whitespace-only as unset.
func (c Config) bearerToken() string {
	if strings.TrimSpace(c.BearerToken) == "" {
		return ""
	}
	return c.BearerToken
}

// Validate checks allowed origins, the bearer token, and the fail-closed
// non-loopback bind rule. Errors wrap ErrInvalidConfig or
// ErrInsecureNonLoopbackBind.
func (c Config) Validate() error {
	if _, err := middleware.NormalizeAllowedOrigins(c.AllowedOrigins); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	if tok := c.bearerToken(); tok != "" {
		if len(tok) < MinBearerTokenLength {
			return fmt.Errorf("%w: API token must be at least %d characters", ErrInvalidConfig, MinBearerTokenLength)
		}
		for i := 0; i < len(tok); i++ {
			if tok[i] <= 0x20 || tok[i] >= 0x7f {
				return fmt.Errorf("%w: API token must contain only printable ASCII characters without whitespace", ErrInvalidConfig)
			}
		}
	} else if !IsLoopbackHost(c.Host) && !c.AllowInsecureRemote {
		return ErrInsecureNonLoopbackBind
	}
	return nil
}

func normalizeHost(host string) string {
	h, ok := httpsec.UnwrapIPv6Brackets(host)
	if !ok {
		return strings.TrimSpace(host)
	}
	if h == "" {
		return DefaultHost
	}
	return h
}

// ListenAddr returns the normalized host:port bind address, using net.JoinHostPort
// so IPv4, IPv6, and hostnames are formatted cleanly.
func (c Config) ListenAddr() string {
	return net.JoinHostPort(normalizeHost(c.Host), strconv.Itoa(c.Port))
}

// IsLoopbackHost reports whether host resolves syntactically to a loopback target.
// An empty/blank host defaults to DefaultHost (127.0.0.1).
func IsLoopbackHost(host string) bool {
	if strings.TrimSpace(host) == "" {
		return true
	}
	return httpsec.IsLoopbackHost(host)
}

// routeTimeouts holds the connection I/O deadlines applied by middleware.
// The http.Server runs without ReadTimeout/WriteTimeout so intentional streams
// (SSE) can clear their write deadline via http.ResponseController.
type routeTimeouts struct {
	read              time.Duration
	write             time.Duration
	transactionsWrite time.Duration
}

func defaultRouteTimeouts() routeTimeouts {
	return routeTimeouts{
		read:              defaultRouteReadTimeout,
		write:             defaultRouteWriteTimeout,
		transactionsWrite: transactionsRouteWriteTimeout,
	}
}

// MonarchProvider lazily resolves a Monarch client for the current request.
type MonarchProvider = handlers.MonarchProvider

// AuthDeps overrides I/O helpers used by /api/auth/* handlers (primarily for
// tests). Nil fields default to production helpers.
type AuthDeps = handlers.AuthDeps

// ConnectDeps overrides configuration used by /api/connect/* handlers
// (primarily for tests). Zero values default to production settings.
type ConnectDeps = handlers.ConnectDeps

// ServerOption configures optional dependencies on Server without breaking
// existing NewServer callers.
type ServerOption func(*Server)

// WithAppConfig injects the application configuration used by status, doctor,
// providers, categories, and cache endpoints.
func WithAppConfig(cfg *config.Config) ServerOption {
	return func(s *Server) {
		s.appConfig = cfg
	}
}

// WithDoctorDeps injects diagnostic check dependencies for GET /api/doctor and
// offline subsystem readiness checks in GET /api/status.
func WithDoctorDeps(deps doctor.Deps) ServerOption {
	return func(s *Server) {
		d := deps
		s.doctorDeps = &d
	}
}

// WithTargetDiscovery injects local retailer credential discovery for
// GET /api/providers.
func WithTargetDiscovery(discover func(*config.Config) (targets.Discovery, error)) ServerOption {
	return func(s *Server) {
		s.discoverTargets = discover
	}
}

// WithMonarchProvider injects a lazy Monarch client resolver for
// /api/transactions, /api/categories, /api/undo/*, /api/learn, and /api/owners.
func WithMonarchProvider(provider MonarchProvider) ServerOption {
	return func(s *Server) {
		s.monarchProvider = provider
	}
}

// WithOwnersService injects the thread-safe household owners service used by
// /api/owners* endpoints and live owner lookups in GET /api/providers.
func WithOwnersService(svc *owners.Service) ServerOption {
	return func(s *Server) {
		s.ownersService = svc
	}
}

// WithRulesService injects the thread-safe live categorization-rules service
// used by loopback-only /api/rules endpoints and live rule snapshots across
// cache suggestions, doctor, status, and learn handlers.
func WithRulesService(svc *apprules.Service) ServerOption {
	return func(s *Server) {
		s.rulesService = svc
	}
}

// WithAuthService injects the shared AI auth service and mounts /api/auth/*
// (strictly restricted to loopback binds and loopback clients).
func WithAuthService(svc *authsvc.Service) ServerOption {
	return func(s *Server) {
		s.authService = svc
	}
}

// WithAuthDeps overrides the default I/O helpers used by /api/auth/* handlers.
func WithAuthDeps(deps AuthDeps) ServerOption {
	return func(s *Server) {
		s.authDeps = deps
	}
}

// WithConnectService injects the shared connect service and mounts
// /api/connect/* (strictly restricted to loopback binds and loopback clients).
func WithConnectService(svc *appconnect.Service) ServerOption {
	return func(s *Server) {
		s.connectService = svc
	}
}

// WithConnectDeps overrides default settings used by /api/connect/* handlers.
func WithConnectDeps(deps ConnectDeps) ServerOption {
	return func(s *Server) {
		s.connectDeps = deps
	}
}

// WithUIAssets overrides the embedded frontend served outside /api (tests, or a
// future wrapper). The default is the build embedded from package web.
func WithUIAssets(assets fs.FS) ServerOption {
	return func(s *Server) {
		s.uiAssets = assets
	}
}

// WithOnListening registers a callback invoked once the server's TCP listener
// has bound and is ready to accept connections, receiving the actual bound
// host:port address (useful for ephemeral -port 0 and launching a browser).
func WithOnListening(fn func(boundAddr string)) ServerOption {
	return func(s *Server) {
		s.onListening = fn
	}
}

// Server is the HTTP API server.
type Server struct {
	config          Config
	timeouts        routeTimeouts
	router          chi.Router
	mu              sync.Mutex
	closed          bool
	httpServer      *http.Server
	boundAddr       string
	listen          func(network, address string) (net.Listener, error)
	logger          *slog.Logger
	repo            storage.Repository
	syncService     *service.SyncService
	appConfig       *config.Config
	doctorDeps      *doctor.Deps
	discoverTargets func(*config.Config) (targets.Discovery, error)
	monarchProvider MonarchProvider
	ownersService   *owners.Service
	rulesService    *apprules.Service
	allowedOrigins  []string
	authService     *authsvc.Service
	authDeps        handlers.AuthDeps
	authHandler     *handlers.AuthHandler
	connectService  *appconnect.Service
	connectDeps     handlers.ConnectDeps
	connectHandler  *handlers.ConnectHandler
	uiAssets        fs.FS
	onListening     func(boundAddr string)
	// configErr records Validate failures found at construction so Start fails
	// closed; the router meanwhile admits no cross-origin access.
	configErr error
}

// NewServer creates a new API server.
// If syncService is nil, sync endpoints will not be available.
// Optional dependencies (including lazy Monarch via WithMonarchProvider) are
// supplied via ServerOption functions; those routes are always mounted and
// return 503 when unconfigured.
func NewServer(cfg Config, repo storage.Repository, syncService *service.SyncService, logger *slog.Logger, opts ...ServerOption) *Server {
	return newServerWithTimeouts(cfg, repo, syncService, logger, defaultRouteTimeouts(), opts...)
}

func newServerWithTimeouts(cfg Config, repo storage.Repository, syncService *service.SyncService, logger *slog.Logger, timeouts routeTimeouts, opts ...ServerOption) *Server {
	if logger == nil {
		logger = slog.Default()
	}

	s := &Server{
		config:      cfg,
		timeouts:    timeouts,
		router:      chi.NewRouter(),
		listen:      net.Listen,
		logger:      logger,
		repo:        repo,
		syncService: syncService,
		uiAssets:    web.Dist(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}

	s.configErr = cfg.Validate()

	s.setupMiddleware()
	s.setupRoutes()

	return s
}

func (s *Server) monarchResolver() MonarchProvider {
	return s.monarchProvider
}

// setupMiddleware configures global middleware. Order matters: Logging sees the
// final status of every request; Deadlines bounds body reads and default writes
// ahead of every middleware that can return early; LoopbackHost (loopback binds
// only) rejects DNS-rebound Host headers before CORS/routing; CORS runs before
// /api BearerAuth so preflights need no token and 401s carry CORS headers.
func (s *Server) setupMiddleware() {
	s.router.Use(middleware.Logging(s.logger))
	s.router.Use(middleware.Recoverer(s.logger))
	// Bound request-body reads and non-streaming writes globally, ahead of every
	// middleware or router handler that can answer early (LoopbackHost 403, CORS
	// 403/204, BearerAuth 401, 404/405). Intentional streaming (SSE) routes lift
	// the write deadline via http.NewResponseController(w).SetWriteDeadline(time.Time{}).
	s.router.Use(middleware.Deadlines(s.timeouts.read, s.timeouts.write))

	if IsLoopbackHost(s.config.Host) {
		s.router.Use(middleware.LoopbackHost())
	}

	origins, err := middleware.NormalizeAllowedOrigins(s.config.AllowedOrigins)
	if err != nil {
		origins = nil // fail closed; Start reports s.configErr
	}
	s.allowedOrigins = origins
	corsConfig := middleware.CORSConfig{
		AllowedOrigins:        origins,
		AllowedMethods:        []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:        []string{"Accept", "Authorization", "Content-Type"},
		SameOrigin:            s.sameOrigin,
		RouteExists:           s.routeExists,
		RequireSameSiteOrigin: requiresSameSiteAdmission,
	}
	s.router.Use(middleware.CORS(corsConfig))
}

// requiresSameSiteAdmission reports whether a safe-method request requires the
// same Origin / Fetch Metadata admission as state-changing HTTP methods — either
// because it targets /api/auth/*, /api/connect/*, or /api/rules (all non-OPTIONS
// methods, blocking cross-site reads and local discovery probes) or triggers live
// authenticated upstream calls (GET /api/doctor?offline=false,
// GET /api/categories, GET /api/undo/plan, GET /api/owners,
// GET /api/transactions, or GET /api/transactions/{id}).
func requiresSameSiteAdmission(r *http.Request) bool {
	if isAuthRoute(r.URL.Path) || isConnectRoute(r.URL.Path) || isRulesRoute(r.URL.Path) {
		return r.Method != http.MethodOptions
	}
	if r.Method != http.MethodGet {
		return false
	}
	switch r.URL.Path {
	case "/api/categories", "/api/undo/plan", "/api/owners", "/api/transactions":
		return true
	case "/api/doctor":
		offline, err := handlers.ParseStrictBoolParam(r, "offline", true)
		return err == nil && !offline
	default:
		return strings.HasPrefix(r.URL.Path, "/api/transactions/")
	}
}

func isAuthRoute(path string) bool {
	return path == "/api/auth" || strings.HasPrefix(path, "/api/auth/")
}

func isConnectRoute(path string) bool {
	return path == "/api/connect" || strings.HasPrefix(path, "/api/connect/")
}

func isRulesRoute(path string) bool {
	return path == "/api/rules" || strings.HasPrefix(path, "/api/rules/")
}

// routeMatchMethods are the non-OPTIONS methods a preflight may target.
var routeMatchMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
}

// routeExists reports whether any non-OPTIONS route matches the request path.
// Each probe uses a fresh chi.RouteContext because Match mutates it; reusing
// the request's context would corrupt URL params and routing downstream.
func (s *Server) routeExists(r *http.Request) bool {
	path := r.URL.RawPath
	if path == "" {
		path = r.URL.Path
	}
	if path == "" {
		path = "/"
	}
	for _, method := range routeMatchMethods {
		if s.router.Match(chi.NewRouteContext(), method, path) {
			return true
		}
	}
	return false
}

// SameOrigin returns the canonical HTTP origin trusted by the server's
// same-origin CORS guard for loopback binds, or empty for non-loopback binds
// (or before an ephemeral port binds).
func (s *Server) SameOrigin() string {
	return s.sameOrigin()
}

// sameOrigin returns the canonical HTTP origin for the server's bound loopback
// address, or empty when binding non-loopback or before an ephemeral port binds.
// Unbound loopback aliases (such as [::1] or localhost when bound to 127.0.0.1)
// are never derived because a separate local process can bind them.
func (s *Server) sameOrigin() string {
	if !IsLoopbackHost(s.config.Host) {
		return ""
	}
	if s.config.Port > 0 {
		return httpsec.CanonicalOrigin("http", normalizeHost(s.config.Host), s.config.Port, true)
	}
	addr := s.BoundAddr()
	if addr == "" {
		return ""
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	port, ok := httpsec.ParsePort(portStr)
	if !ok {
		return ""
	}
	return httpsec.CanonicalOrigin("http", normalizeHost(host), port, true)
}

// setupRoutes configures all API routes.
func (s *Server) setupRoutes() {
	jsonNotFound := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		dto.WriteError(w, http.StatusNotFound, dto.NotFoundError("route"))
	})
	// The UI is the NotFound fallback (not a "/*" route) so it never counts as a
	// matched route in routeExists, which gates CORS preflights.
	s.router.NotFound(webui.Handler(s.uiAssets, jsonNotFound).ServeHTTP)
	s.router.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		dto.WriteError(w, http.StatusMethodNotAllowed, dto.MethodNotAllowedError("method not allowed"))
	})

	// Health check (no /api prefix - for load balancers; never requires a token)
	healthHandler := handlers.NewHealthHandler()
	s.router.Get("/health", healthHandler.ServeHTTP)

	// API routes
	s.router.Route("/api", func(api chi.Router) {
		if tok := s.config.bearerToken(); tok != "" {
			api.Use(middleware.BearerAuth(tok))
		}
		// Telemetry runs after BearerAuth so unauthenticated probes never fire it.
		if cb := s.config.OnFirstAPIRequest; cb != nil {
			var once sync.Once
			api.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.Method != http.MethodOptions {
						once.Do(func() {
							cb(apiRouteGroup(req.URL.Path))
						})
					}
					next.ServeHTTP(w, req)
				})
			})
		}

		s.setupStandardAPIRoutes(api)

		// Transactions (Monarch) — always mounted with lazy client resolution;
		// slow upstream queries get a longer write deadline.
		api.Group(func(r chi.Router) {
			r.Use(middleware.Deadlines(0, s.timeouts.transactionsWrite))
			transactionsHandler := handlers.NewTransactionsHandler(s.monarchResolver())
			r.Get("/transactions", transactionsHandler.List)
			r.Get("/transactions/{id}", transactionsHandler.Get)
		})
	})
}

// setupStandardAPIRoutes registers the non-streaming /api routes that share the
// default per-route deadlines.
func (s *Server) setupStandardAPIRoutes(r chi.Router) {
	// Orders
	ordersHandler := handlers.NewOrdersHandler(s.repo, s.appConfig)
	r.Get("/orders", ordersHandler.List)
	r.Get("/orders/{id}", ordersHandler.Get)

	// Items
	itemsHandler := handlers.NewItemsHandler(s.repo)
	r.Get("/items/search", itemsHandler.Search)

	// Sync runs (historical)
	runsHandler := handlers.NewRunsHandler(s.repo)
	r.Get("/runs", runsHandler.List)
	r.Get("/runs/{id}", runsHandler.Get)

	// Stats
	statsHandler := handlers.NewStatsHandler(s.repo)
	r.Get("/stats", statsHandler.Get)

	monarchResolver := s.monarchResolver()
	effectiveConfig := s.effectiveConfigFunc()

	// Status (offline SQLite + subsystem readiness; always mounted)
	syncLazy := s.syncService != nil && s.syncService.HasClientFactory()
	statusHandler := handlers.NewStatusHandler(s.repo, s.appConfig, s.doctorDeps, monarchResolver, s.syncService != nil, syncLazy, effectiveConfig)
	r.Get("/status", statusHandler.Get)

	// Doctor diagnostics (always mounted; returns 503 when deps are unconfigured)
	doctorHandler := handlers.NewDoctorHandler(s.appConfig, s.doctorDeps, effectiveConfig)
	r.Get("/doctor", doctorHandler.Get)

	// Providers (always mounted; returns 503 when discovery/config are unconfigured)
	providersHandler := handlers.NewProvidersHandler(s.appConfig, s.discoverTargets, effectiveConfig)
	r.Get("/providers", providersHandler.List)

	// Categories (always mounted; returns 503 when Monarch is unconfigured)
	categoriesHandler := handlers.NewCategoriesHandler(s.appConfig, monarchResolver)
	r.Get("/categories", categoriesHandler.List)

	// Unmatched order queue (always mounted; returns 503 when repo is nil)
	unmatchedHandler := handlers.NewUnmatchedHandler(s.repo)
	r.Get("/unmatched", unmatchedHandler.List)
	r.Post("/unmatched/clear", unmatchedHandler.Clear)
	r.Post("/unmatched/{orderId}/dismiss", unmatchedHandler.Dismiss)

	// Undo (always mounted; snapshots are offline SQLite, plan/apply require Monarch)
	undoHandler := handlers.NewUndoHandler(s.repo, s.appConfig, monarchResolver, s.logger)
	r.Get("/undo/snapshots/{orderId}", undoHandler.Snapshots)
	r.Get("/undo/plan", undoHandler.Plan)
	r.Post("/undo", undoHandler.Apply)

	// Learn (always mounted; returns 503 when storage or Monarch is unconfigured)
	learnHandler := handlers.NewLearnHandler(s.repo, s.appConfig, monarchResolver, s.logger, effectiveConfig)
	r.Post("/learn", learnHandler.Run)

	// Category cache (always mounted; offline SQLite, returns 503 when repo is nil)
	cacheHandler := handlers.NewCacheHandler(s.repo, s.appConfig, effectiveConfig)
	r.Get("/cache", cacheHandler.List)
	r.Put("/cache", cacheHandler.Upsert)
	r.Delete("/cache", cacheHandler.Delete)
	r.Post("/cache/clear", cacheHandler.Clear)
	r.Get("/cache/suggest-rules", cacheHandler.SuggestRules)

	// Categorization rules inspection & accept (strictly loopback-only, even with a bearer token)
	rulesHandler := handlers.NewRulesHandler(s.rulesService, s.logger)
	r.Group(func(rulesRouter chi.Router) {
		rulesRouter.Use(middleware.AuthLoopback(middleware.AuthLoopbackConfig{
			LoopbackBind:   IsLoopbackHost(s.config.Host),
			AllowedOrigins: s.allowedOrigins,
			SameOrigin:     s.sameOrigin,
		}))
		rulesRouter.Get("/rules", rulesHandler.List)
		rulesRouter.Post("/rules", rulesHandler.Accept)
	})

	// Household owners (always mounted; returns 503 when unconfigured;
	// PUT/DELETE reject non-loopback binds with 403 Forbidden)
	ownersHandler := handlers.NewOwnersHandler(s.ownersService, monarchResolver, IsLoopbackHost(s.config.Host))
	r.Get("/owners", ownersHandler.List)
	r.Put("/owners/{target}", ownersHandler.Set)
	r.Delete("/owners/{target}", ownersHandler.Clear)

	// Ledgers
	ledgersHandler := handlers.NewLedgersHandler(s.repo)
	r.Get("/ledgers", ledgersHandler.List)
	r.Get("/ledgers/{id}", ledgersHandler.Get)
	r.Get("/orders/{orderID}/ledger", ledgersHandler.GetByOrderID)
	r.Get("/orders/{orderID}/ledgers", ledgersHandler.GetHistoryByOrderID)

	// AI provider auth and local discovery (strictly loopback-only, even with a bearer token)
	if s.authService != nil {
		authHandler := handlers.NewAuthHandler(s.authService, s.appConfig, s.logger, s.authDeps)
		s.authHandler = authHandler
		r.Route("/auth", func(authRouter chi.Router) {
			authRouter.Use(middleware.AuthLoopback(middleware.AuthLoopbackConfig{
				LoopbackBind:   IsLoopbackHost(s.config.Host),
				AllowedOrigins: s.allowedOrigins,
				SameOrigin:     s.sameOrigin,
			}))
			authRouter.Get("/status", authHandler.Status)
			authRouter.Post("/api-key", authHandler.SaveAPIKey)
			authRouter.Put("/active", authHandler.SetActive)
			authRouter.Get("/local/discover", authHandler.DiscoverLocal)
			authRouter.Post("/local/select", authHandler.SelectLocal)
			authRouter.Get("/flows/{flowId}", authHandler.FlowStatus)
			authRouter.Delete("/flows/{flowId}", authHandler.CancelFlow)
			authRouter.Post("/{provider}/start", authHandler.Start)
			authRouter.Delete("/{provider}", authHandler.Disconnect)
		})
	}

	// Guided browser/paste connect flows (strictly loopback-only, even with a bearer token)
	if s.connectService != nil {
		connectHandler := handlers.NewConnectHandler(s.connectService, s.logger, s.connectDeps)
		s.connectHandler = connectHandler
		r.Route("/connect", func(connectRouter chi.Router) {
			connectRouter.Use(middleware.AuthLoopback(middleware.AuthLoopbackConfig{
				LoopbackBind:   IsLoopbackHost(s.config.Host),
				AllowedOrigins: s.allowedOrigins,
				SameOrigin:     s.sameOrigin,
			}))
			connectRouter.Get("/targets", connectHandler.Targets)
			connectRouter.Get("/flows/{flowId}", connectHandler.FlowStatus)
			connectRouter.Delete("/flows/{flowId}", connectHandler.CancelFlow)
			connectRouter.Post("/{target}/start", connectHandler.Start)
			connectRouter.Delete("/{target}", connectHandler.Disconnect)
		})
	}

	// Sync operations (live sync jobs)
	if s.syncService != nil {
		syncHandler := handlers.NewSyncHandler(s.syncService)
		r.Post("/sync", syncHandler.StartSync)
		r.Post("/sync/all", syncHandler.StartMultiSync)
		r.Get("/sync", syncHandler.ListAllSyncs)
		r.Get("/sync/active", syncHandler.ListActiveSyncs)
		r.Get("/sync/{jobId}", syncHandler.GetSyncStatus)
		r.Post("/sync/{jobId}/apply", syncHandler.ApplySync)
		r.Delete("/sync/{jobId}", syncHandler.CancelSync)
	}
}

// Start starts the HTTP server.
func (s *Server) Start() error {
	host := normalizeHost(s.config.Host)
	addr := s.config.ListenAddr()

	if s.configErr != nil {
		return s.configErr
	}
	if !IsLoopbackHost(host) && s.config.bearerToken() == "" {
		s.logger.Warn("binding API server to non-loopback address without authentication",
			"host", host,
			"addr", addr,
		)
	}

	// No ReadTimeout/WriteTimeout: a server-wide ReadTimeout makes net/http's
	// background read cancel idle streaming (SSE) requests, and WriteTimeout cuts
	// off streams and slow Monarch queries. Global middleware bounds body reads
	// and non-streaming writes instead, and DisableGeneralOptionsHandler ensures
	// server-wide "OPTIONS *" requests also pass through that middleware rather
	// than net/http's un-timed globalOptionsHandler.
	httpSrv := &http.Server{
		Addr:                         addr,
		Handler:                      s.router,
		DisableGeneralOptionsHandler: true,
		ReadHeaderTimeout:            10 * time.Second,
		IdleTimeout:                  60 * time.Second,
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	listenFn := s.listen
	if listenFn == nil {
		listenFn = net.Listen
	}
	ln, err := listenFn("tcp", addr)
	if err != nil {
		return fmt.Errorf("server error: %w", err)
	}

	boundAddr := ln.Addr().String()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return nil
	}
	s.httpServer = httpSrv
	s.boundAddr = boundAddr
	onListening := s.onListening
	s.mu.Unlock()

	s.logger.Info("starting API server", "addr", boundAddr)
	if onListening != nil {
		onListening(boundAddr)
	}

	if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("server error: %w", err)
	}

	return nil
}

// BoundAddr returns the actual network address the server bound to, if started.
func (s *Server) BoundAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.boundAddr
}

// Shutdown gracefully shuts down the server and cancels any pending auth or connect flows.
func (s *Server) Shutdown(ctx context.Context) error {
	s.logger.Info("shutting down API server")

	s.mu.Lock()
	s.closed = true
	httpSrv := s.httpServer
	authHandler := s.authHandler
	connectHandler := s.connectHandler
	s.mu.Unlock()

	if authHandler != nil {
		authHandler.Cancel()
	}
	if connectHandler != nil {
		connectHandler.Cancel()
	}

	var httpErr error
	if httpSrv != nil {
		httpErr = httpSrv.Shutdown(ctx)
	}

	var (
		authErr    error
		connectErr error
		waitWG     sync.WaitGroup
	)
	if authHandler != nil {
		waitWG.Add(1)
		go func() {
			defer waitWG.Done()
			authErr = authHandler.Wait(ctx)
		}()
	}
	if connectHandler != nil {
		waitWG.Add(1)
		go func() {
			defer waitWG.Done()
			connectErr = connectHandler.Wait(ctx)
		}()
	}
	waitWG.Wait()

	return errors.Join(httpErr, authErr, connectErr)
}

// Router returns the chi router for testing.
func (s *Server) Router() chi.Router {
	return s.router
}

func (s *Server) effectiveConfigFunc() func() *config.Config {
	switch {
	case s.ownersService == nil && s.rulesService == nil:
		return nil
	case s.ownersService != nil && s.rulesService == nil:
		return s.ownersService.EffectiveConfig
	case s.ownersService == nil && s.rulesService != nil:
		return s.rulesService.EffectiveConfig
	default:
		return func() *config.Config {
			base := s.appConfig
			if eff := s.ownersService.EffectiveConfig(); eff != nil {
				base = eff
			}
			return s.rulesService.ApplyToConfig(base)
		}
	}
}

// apiRouteGroup maps an /api/* URL path to a safe, fixed allowlist label so
// telemetry never records raw path parameters, IDs, or query strings.
func apiRouteGroup(path string) string {
	trimmed := strings.TrimPrefix(path, "/api")
	trimmed = strings.TrimPrefix(trimmed, "/")
	segment, _, _ := strings.Cut(trimmed, "/")
	switch segment {
	case "orders", "items", "runs", "stats", "ledgers", "sync", "transactions",
		"status", "doctor", "providers", "categories", "unmatched", "undo", "learn", "cache", "rules", "owners", "auth", "connect":
		return segment
	default:
		return "other"
	}
}
