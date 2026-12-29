package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	appsync "github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/logging"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// Sentinel errors for SyncService operations so callers (such as HTTP handlers)
// can classify validation, not-found, and conflict failures via errors.Is.
var (
	ErrInvalidSyncRequest           = errors.New("invalid sync request")
	ErrSyncAlreadyRunning           = errors.New("sync already running")
	ErrJobNotFound                  = errors.New("job not found")
	ErrJobNotCancellable            = errors.New("job cannot be cancelled")
	ErrServiceShuttingDown          = errors.New("sync service is shutting down")
	ErrTargetDiscoveryNotConfigured = errors.New("target discovery is not configured")
	ErrSyncNotConfigured            = errors.New("sync is not configured")
)

// SyncStatus represents the current state of a sync job.
type SyncStatus string

const (
	StatusPending   SyncStatus = "pending"
	StatusRunning   SyncStatus = "running"
	StatusCompleted SyncStatus = "completed"
	StatusFailed    SyncStatus = "failed"
	StatusCancelled SyncStatus = "cancelled"
)

// isTerminal reports whether a job has ended. Updates from a worker that outlives
// CancelSync or MarkStaleJobsAsFailed must not change a terminal job.
func (s SyncStatus) isTerminal() bool {
	return s == StatusCompleted || s == StatusFailed || s == StatusCancelled
}

// Job staleness thresholds
const (
	// DefaultJobStaleThreshold is how long a job can go without progress updates
	// before being considered stale. Jobs that don't update progress for this
	// duration are assumed to be hung or crashed.
	DefaultJobStaleThreshold = 30 * time.Minute

	// DefaultJobMaxDuration is the maximum time a job can run before being
	// forcefully marked as failed. This prevents runaway jobs.
	DefaultJobMaxDuration = 2 * time.Hour
)

// SyncRequest holds parameters for starting a sync.
type SyncRequest struct {
	Provider     string // "walmart", "costco", "amazon", "target", "homedepot"
	Account      string // Optional account name ("costco", "amazon", and "target")
	DryRun       bool
	LookbackDays int
	MaxOrders    int
	Force        bool
	NoCache      bool
	Verbose      bool
	OrderID      string // If set, only process this specific order
}

// MultiSyncRequest holds parameters for starting a multi-provider/multi-account sync.
type MultiSyncRequest struct {
	Providers    []string // Optional target specs (e.g. "costco", "amazon:wife")
	Exclude      []string // Optional target specs to exclude
	DryRun       bool
	LookbackDays *int // Optional override (1..365); nil preserves per-provider config default
	MaxOrders    *int // Optional override (0..1000); nil preserves per-provider config default
	Force        bool
	NoCache      bool
	FailFast     bool
	Verbose      bool
}

// SyncProgress holds real-time progress information.
type SyncProgress struct {
	CurrentPhase     string // "pending", "initializing", "preflight", "fetching_orders", "processing_orders", "completed", "failed", "cancelled"
	TotalOrders      int
	ProcessedOrders  int
	SkippedOrders    int
	ErroredOrders    int
	TargetsTotal     int
	TargetsCompleted int
	CurrentTarget    string
	LastUpdate       time.Time
}

// SyncJob represents a running or completed sync job.
type SyncJob struct {
	ID             string
	Provider       string
	Account        string
	SourceJobID    string
	Status         SyncStatus
	Request        SyncRequest
	MultiRequest   *MultiSyncRequest
	StartedAt      time.Time
	CompletedAt    *time.Time
	Progress       SyncProgress
	Result         *appsync.Result
	MultiResult    *appsync.MultiRunResult
	StagedProposal *StagedProposalSummary
	Error          error
	target         targets.Target
	cancelFunc     context.CancelFunc
	staged         *stagedProposalState

	// workerRunning stays true until the worker goroutine returns, which can be
	// after the job was cancelled or marked stale. Guarded by jobsMutex.
	workerRunning bool
}

// ProviderFactory creates providers from config and an optional account name.
type ProviderFactory func(ctx context.Context, cfg *config.Config, account string, verbose bool) (providers.OrderProvider, error)

// TargetDiscoverer inspects local retailer credentials so multi-provider sync
// can resolve runnable and skipped targets without importing internal/cli.
type TargetDiscoverer func(cfg *config.Config) (targets.Discovery, error)

// CostcoDiscoverer inspects local ~/.costco/ accounts and whether a distinct
// named "default" directory has on-disk state, without reading unrelated
// Amazon or Target credentials.
type CostcoDiscoverer func() (accounts []string, hasNamedDefault bool, err error)

// FixHintResolver customizes the actionable remediation hint returned for a
// failed multi-sync target before appsync.RunMulti falls back to targets.FixCommand.
type FixHintResolver func(target targets.Target, err error) string

// OwnerResolver resolves the effective configured household owner for a
// resolved target without reading mutable *config.Config maps directly.
type OwnerResolver func(provider, account string, distinctLegacy bool) string

// ClientFactory resolves fresh Monarch and categorizer clients for a sync job
// so credential updates take effect without restarting `itemize serve`.
type ClientFactory func() (*clients.Clients, error)

// SyncServiceOption configures optional dependencies on SyncService.
type SyncServiceOption func(*SyncService)

// WithClientFactory injects a per-job client factory. When set, StartSync and
// StartMultiSync resolve clients synchronously before launching the worker
// instead of reusing the static *clients.Clients passed to NewSyncService.
func WithClientFactory(factory ClientFactory) SyncServiceOption {
	return func(s *SyncService) {
		s.clientFactory = factory
	}
}

// WithTargetDiscoverer injects local retailer credential discovery for
// multi-provider/multi-account sync operations.
func WithTargetDiscoverer(discover TargetDiscoverer) SyncServiceOption {
	return func(s *SyncService) {
		s.discoverTargets = discover
	}
}

// WithCostcoDiscoverer injects Costco-only credential discovery so single-provider
// POST /api/sync resolves Costco "default" aliasing and DistinctLegacy upfront
// without depending on unrelated Amazon or Target discovery.
func WithCostcoDiscoverer(discover CostcoDiscoverer) SyncServiceOption {
	return func(s *SyncService) {
		s.discoverCostco = discover
	}
}

// WithFixHintForError injects a provider-specific remediation hint classifier
// so multi-sync jobs emit the same fix hints as `itemize sync`.
func WithFixHintForError(resolver FixHintResolver) SyncServiceOption {
	return func(s *SyncService) {
		s.fixHintForError = resolver
	}
}

// WithOwnerResolver injects a thread-safe household owner resolver (typically
// owners.Service.ResolveTargetOwner) so live /api/owners mutations take effect on the
// next sync without restarting `itemize serve`. When nil, SyncService falls back
// to cfg.ResolveTargetOwner.
func WithOwnerResolver(resolver OwnerResolver) SyncServiceOption {
	return func(s *SyncService) {
		s.ownerResolver = resolver
	}
}

// SyncService manages sync operations.
type SyncService struct {
	cfg             *config.Config
	clients         *clients.Clients
	clientFactory   ClientFactory
	storage         storage.Repository
	logger          *slog.Logger
	providerFactory map[string]ProviderFactory
	discoverTargets TargetDiscoverer
	discoverCostco  CostcoDiscoverer
	fixHintForError FixHintResolver
	ownerResolver   OwnerResolver

	// Job management
	jobs          map[string]*SyncJob
	jobsMutex     sync.RWMutex
	lastJobIDNano int64
	shuttingDown  bool
	workersWG     sync.WaitGroup

	// Provider-level locking (only one sync per provider at a time)
	providerLocks map[string]*sync.Mutex
	locksMutex    sync.Mutex

	// Background cleanup
	cleanupMu   sync.Mutex
	cleanupStop chan struct{}
	cleanupDone chan struct{}

	// Staged dry-run proposal settings
	proposalTTL time.Duration
	now         func() time.Time
}

// NewSyncService creates a new sync service.
func NewSyncService(
	cfg *config.Config,
	clients *clients.Clients,
	store storage.Repository,
	logger *slog.Logger,
	providerFactory map[string]ProviderFactory,
	opts ...SyncServiceOption,
) *SyncService {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	s := &SyncService{
		cfg:             cfg,
		clients:         clients,
		storage:         store,
		logger:          logger,
		providerFactory: providerFactory,
		jobs:            make(map[string]*SyncJob),
		providerLocks:   make(map[string]*sync.Mutex),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// HasClientFactory reports whether the service resolves Monarch and LLM clients
// dynamically per job rather than reusing a static *clients.Clients instance.
func (s *SyncService) HasClientFactory() bool {
	return s.clientFactory != nil
}

// NormalizeProvider returns the canonical lowercase provider identifier.
func NormalizeProvider(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}

func (s *SyncService) log() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return slog.New(slog.DiscardHandler)
}

// StartSync starts a new sync job asynchronously.
// Note: The passed context is checked before job registration (so a cancelled
// caller does not leak an orphaned job) and is NOT used as the parent for the
// background worker; background sync jobs use context.Background() so they
// outlive the HTTP request. Use CancelSync() to cancel a running job.
func (s *SyncService) StartSync(ctx context.Context, req SyncRequest) (string, error) {
	req.Provider = NormalizeProvider(req.Provider)
	req.Account = strings.TrimSpace(req.Account)
	rawOrderID := req.OrderID
	req.OrderID = strings.TrimSpace(req.OrderID)

	if !s.isValidProvider(req.Provider) {
		return "", fmt.Errorf("%w: invalid provider: %s", ErrInvalidSyncRequest, req.Provider)
	}
	if req.Provider == targets.ProviderWalmart && rawOrderID != "" {
		return "", fmt.Errorf("%w: order_id is not supported for the walmart provider", ErrInvalidSyncRequest)
	}
	if rawOrderID != "" && req.OrderID == "" {
		return "", fmt.Errorf("%w: order_id must not be whitespace-only", ErrInvalidSyncRequest)
	}
	if req.Account != "" && !targets.SupportsAccounts(req.Provider) {
		return "", fmt.Errorf("%w: provider %s does not support account selection", ErrInvalidSyncRequest, req.Provider)
	}
	// Resolve the default account upfront so account-name validation,
	// StartSyncResponse.Account, and the procguard op name use the effective
	// account before launching the worker.
	req.Account = config.ResolveDefaultAccount(s.cfg, req.Provider, req.Account)
	if err := targets.ValidateAccountName(req.Provider, req.Account); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidSyncRequest, err)
	}
	if req.LookbackDays == 0 {
		req.LookbackDays = targets.DefaultLookbackDays
	} else if req.LookbackDays < 0 || req.LookbackDays > 365 {
		return "", fmt.Errorf("%w: lookback_days must be between 1 and 365", ErrInvalidSyncRequest)
	}
	if req.MaxOrders < 0 || req.MaxOrders > 1000 {
		return "", fmt.Errorf("%w: max_orders must be between 0 and 1000", ErrInvalidSyncRequest)
	}

	s.jobsMutex.RLock()
	shuttingDown := s.shuttingDown
	s.jobsMutex.RUnlock()
	if shuttingDown {
		return "", ErrServiceShuttingDown
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}

	var singleDisc targets.Discovery
	if req.Provider == targets.ProviderCostco && (req.Account == "" || req.Account == "default") && s.discoverCostco != nil {
		costcoAccounts, hasNamedDefault, discErr := s.discoverCostco()
		if discErr != nil {
			return "", fmt.Errorf("failed to discover Costco accounts: %w", discErr)
		}
		singleDisc.CostcoAccounts = costcoAccounts
		singleDisc.CostcoHasNamedDefault = hasNamedDefault
	}
	resolvedTarget, err := targets.ResolveSingleTarget(s.cfg, singleDisc, req.Provider, req.Account)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidSyncRequest, err)
	}
	resolvedTarget.LookbackDays = req.LookbackDays
	resolvedTarget.MaxOrders = req.MaxOrders
	req.Account = resolvedTarget.Account

	jobClients, err := s.resolveJobClients(req.NoCache)
	if err != nil {
		return "", err
	}

	// Lock per-provider so two accounts of the same retailer cannot race on
	// Monarch transactions.
	if !s.tryLockProvider(req.Provider) {
		return "", fmt.Errorf("%w for provider: %s", ErrSyncAlreadyRunning, req.Provider)
	}

	// Live syncs also hold the cross-process database lock so CLI/cron runs,
	// `itemize undo`, and other `itemize serve` jobs cannot mutate Monarch or
	// SQLite concurrently.
	op := "serve:" + req.Provider
	if req.Account != "" {
		op += ":" + req.Account
	}
	procLock, err := s.acquireLiveProcLock(req.DryRun, op)
	if err != nil {
		s.unlockProvider(req.Provider)
		return "", err
	}

	// Create cancellable context from Background - NOT from the request context.
	// This prevents the job from being cancelled when the HTTP request completes.
	jobCtx, cancel := context.WithCancel(context.Background())
	now := s.nowTime()

	// Create job (ID is allocated atomically under jobsMutex below).
	job := &SyncJob{
		Provider:   req.Provider,
		Account:    req.Account,
		Status:     StatusPending,
		Request:    req,
		StartedAt:  now,
		target:     resolvedTarget,
		cancelFunc: cancel,
		Progress:   SyncProgress{CurrentPhase: "pending", LastUpdate: now},

		workerRunning: true,
	}

	jobID, err := s.registerJob(ctx, req.Provider, job, func() {
		cancel()
		procLock.Release()
		s.unlockProvider(req.Provider)
	})
	if err != nil {
		return "", err
	}

	// Start background goroutine
	go s.runSyncJob(jobCtx, job, jobClients, procLock)

	s.log().Info("sync job started",
		"job_id", jobID,
		"provider", req.Provider,
		"account", req.Account,
		"dry_run", req.DryRun,
		"no_cache", req.NoCache,
		"lookback_days", req.LookbackDays,
	)

	return jobID, nil
}

// StartMultiSync validates target filters and bounds, discovers and resolves
// runnable targets, atomically acquires deduplicated canonical-order provider
// locks (plus a single cross-process procguard lock for live runs), and starts
// an asynchronous multi-provider/multi-account sync job tracked under Provider "all".
func (s *SyncService) StartMultiSync(ctx context.Context, req MultiSyncRequest) (string, error) {
	if req.LookbackDays != nil && (*req.LookbackDays <= 0 || *req.LookbackDays > 365) {
		return "", fmt.Errorf("%w: lookback_days must be between 1 and 365", ErrInvalidSyncRequest)
	}
	if req.MaxOrders != nil && (*req.MaxOrders < 0 || *req.MaxOrders > 1000) {
		return "", fmt.Errorf("%w: max_orders must be between 0 and 1000", ErrInvalidSyncRequest)
	}
	filter, err := targets.ParseFilterList(req.Providers, req.Exclude, false)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidSyncRequest, err)
	}

	s.jobsMutex.RLock()
	shuttingDown := s.shuttingDown
	s.jobsMutex.RUnlock()
	if shuttingDown {
		return "", ErrServiceShuttingDown
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}

	jobClients, err := s.resolveJobClients(req.NoCache)
	if err != nil {
		return "", err
	}

	if s.discoverTargets == nil {
		return "", ErrTargetDiscoveryNotConfigured
	}
	disc, err := s.discoverTargets(s.cfg)
	if err != nil {
		return "", fmt.Errorf("discover sync targets: %w", err)
	}

	runnable, skipped, err := targets.Resolve(s.cfg, disc, filter, req.LookbackDays, req.MaxOrders)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidSyncRequest, err)
	}
	if len(runnable) == 0 {
		return "", fmt.Errorf("%w: no runnable sync targets found", ErrInvalidSyncRequest)
	}

	lockProviders := uniqueCanonicalProviders(runnable)
	if conflict, ok := s.tryLockProviders(lockProviders); !ok {
		return "", fmt.Errorf("%w for provider: %s", ErrSyncAlreadyRunning, conflict)
	}

	procLock, err := s.acquireLiveProcLock(req.DryRun, "serve:sync")
	if err != nil {
		s.unlockProviders(lockProviders)
		return "", err
	}

	jobCtx, cancel := context.WithCancel(context.Background())
	now := s.nowTime()
	clonedReq := cloneMultiSyncRequest(&req)

	job := &SyncJob{
		Provider: "all",
		Status:   StatusPending,
		Request: SyncRequest{
			Provider: "all",
			DryRun:   req.DryRun,
			Force:    req.Force,
			NoCache:  req.NoCache,
			Verbose:  req.Verbose,
		},
		MultiRequest: clonedReq,
		StartedAt:    now,
		cancelFunc:   cancel,
		Progress: SyncProgress{
			CurrentPhase: "pending",
			TargetsTotal: len(runnable),
			LastUpdate:   now,
		},
		workerRunning: true,
	}

	jobID, err := s.registerJob(ctx, "all", job, func() {
		cancel()
		procLock.Release()
		s.unlockProviders(lockProviders)
	})
	if err != nil {
		return "", err
	}

	go s.runMultiSyncJob(jobCtx, job, *clonedReq, runnable, skipped, jobClients, lockProviders, procLock)

	s.log().Info("multi-sync job started",
		"job_id", jobID,
		"targets", len(runnable),
		"providers", lockProviders,
		"dry_run", req.DryRun,
		"no_cache", req.NoCache,
		"fail_fast", req.FailFast,
	)

	return jobID, nil
}

func (s *SyncService) acquireLiveProcLock(dryRun bool, op string) (*procguard.Guard, error) {
	if dryRun || s.cfg == nil {
		return nil, nil
	}
	procLock, err := procguard.TryAcquire(s.cfg.Storage.DatabasePath, op)
	if err != nil {
		if errors.Is(err, procguard.ErrLocked) {
			return nil, fmt.Errorf("%w: %w", ErrSyncAlreadyRunning, err)
		}
		return nil, fmt.Errorf("acquire sync lock: %w", err)
	}
	return procLock, nil
}

// registerJob atomically verifies shutdown and request cancellation under
// jobsMutex, assigns a monotonic job ID, stores job, and adds the worker to
// workersWG so Shutdown cannot miss an accepted job. On rejection it invokes
// onReject to release acquired locks and the job context before returning.
func (s *SyncService) registerJob(ctx context.Context, prefix string, job *SyncJob, onReject func()) (string, error) {
	s.jobsMutex.Lock()
	if s.shuttingDown {
		s.jobsMutex.Unlock()
		onReject()
		return "", ErrServiceShuttingDown
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			s.jobsMutex.Unlock()
			onReject()
			return "", err
		}
	}
	jobID := s.allocateJobIDLocked(prefix)
	job.ID = jobID
	s.jobs[jobID] = job
	s.workersWG.Add(1)
	s.jobsMutex.Unlock()
	return jobID, nil
}

// GetSyncJob retrieves a snapshot of a sync job by ID.
func (s *SyncService) GetSyncJob(jobID string) (*SyncJob, error) {
	s.jobsMutex.RLock()
	defer s.jobsMutex.RUnlock()

	job, exists := s.jobs[jobID]
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrJobNotFound, jobID)
	}

	return s.cloneSyncJob(job), nil
}

// ListActiveSyncJobs returns snapshots of all running or pending jobs.
func (s *SyncService) ListActiveSyncJobs() []*SyncJob {
	s.jobsMutex.RLock()
	defer s.jobsMutex.RUnlock()

	var active []*SyncJob
	for _, job := range s.jobs {
		if job.Status == StatusPending || job.Status == StatusRunning {
			active = append(active, s.cloneSyncJob(job))
		}
	}
	sortSyncJobs(active)
	return active
}

// ListAllSyncJobs returns snapshots of all jobs (for debugging/monitoring).
func (s *SyncService) ListAllSyncJobs() []*SyncJob {
	s.jobsMutex.RLock()
	defer s.jobsMutex.RUnlock()

	jobs := make([]*SyncJob, 0, len(s.jobs))
	for _, job := range s.jobs {
		jobs = append(jobs, s.cloneSyncJob(job))
	}
	sortSyncJobs(jobs)
	return jobs
}

func sortSyncJobs(jobs []*SyncJob) {
	slices.SortFunc(jobs, func(a, b *SyncJob) int {
		if c := b.StartedAt.Compare(a.StartedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

func (s *SyncService) cloneSyncJob(job *SyncJob) *SyncJob {
	return cloneSyncJobAt(job, s.nowTime())
}

func cloneSyncJobAt(job *SyncJob, now time.Time) *SyncJob {
	if job == nil {
		return nil
	}
	cp := *job
	cp.cancelFunc = nil
	cp.staged = nil
	cp.workerRunning = false // internal bookkeeping, not part of the snapshot
	if job.CompletedAt != nil {
		t := *job.CompletedAt
		cp.CompletedAt = &t
	}
	cp.MultiRequest = cloneMultiSyncRequest(job.MultiRequest)
	cp.Result = cloneSyncResult(job.Result)
	cp.MultiResult = cloneMultiRunResult(job.MultiResult)
	cp.StagedProposal = job.staged.snapshot(now)
	return &cp
}

func cloneMultiSyncRequest(req *MultiSyncRequest) *MultiSyncRequest {
	if req == nil {
		return nil
	}
	cp := *req
	cp.Providers = slices.Clone(req.Providers)
	cp.Exclude = slices.Clone(req.Exclude)
	if req.LookbackDays != nil {
		v := *req.LookbackDays
		cp.LookbackDays = &v
	}
	if req.MaxOrders != nil {
		v := *req.MaxOrders
		cp.MaxOrders = &v
	}
	return &cp
}

func cloneSyncResult(res *appsync.Result) *appsync.Result {
	if res == nil {
		return nil
	}
	cp := *res
	cp.Errors = slices.Clone(res.Errors)
	cp.NonOrderErrors = slices.Clone(res.NonOrderErrors)
	if res.OrderReports != nil {
		cp.OrderReports = make([]appsync.OrderReport, len(res.OrderReports))
		for i, rep := range res.OrderReports {
			cp.OrderReports[i] = cloneOrderReport(rep)
		}
	}
	return &cp
}

func cloneOrderReport(r appsync.OrderReport) appsync.OrderReport {
	cp := r
	if r.Splits != nil {
		cp.Splits = make([]appsync.SplitReport, len(r.Splits))
		for i, sp := range r.Splits {
			sp.Items = slices.Clone(sp.Items)
			cp.Splits[i] = sp
		}
	}
	if r.Refunds != nil {
		cp.Refunds = make([]appsync.OrderReport, len(r.Refunds))
		for i, rf := range r.Refunds {
			cp.Refunds[i] = cloneOrderReport(rf)
		}
	}
	cp.GroupItems = slices.Clone(r.GroupItems)
	return cp
}

func cloneMultiRunResult(res *appsync.MultiRunResult) *appsync.MultiRunResult {
	if res == nil {
		return nil
	}
	cp := *res
	cp.Skipped = slices.Clone(res.Skipped)
	if res.Targets != nil {
		cp.Targets = make([]appsync.TargetRunResult, len(res.Targets))
		for i, tr := range res.Targets {
			tr.Result = cloneSyncResult(tr.Result)
			cp.Targets[i] = tr
		}
	}
	return &cp
}

// CancelSync cancels a running sync job.
func (s *SyncService) CancelSync(jobID string) error {
	s.jobsMutex.Lock()
	defer s.jobsMutex.Unlock()

	job, exists := s.jobs[jobID]
	if !exists {
		return fmt.Errorf("%w: %s", ErrJobNotFound, jobID)
	}

	if job.Status != StatusPending && job.Status != StatusRunning {
		return fmt.Errorf("%w: status=%s", ErrJobNotCancellable, job.Status)
	}

	s.cancelJobLocked(job, s.nowTime())
	return nil
}

func (s *SyncService) cancelJobLocked(job *SyncJob, now time.Time) {
	if job.cancelFunc != nil {
		job.cancelFunc()
	}
	job.Status = StatusCancelled
	job.CompletedAt = &now
	job.Progress.CurrentPhase = "cancelled"
	job.Progress.LastUpdate = now
	s.finalizeSourceProposalLocked(job.SourceJobID, ProposalStatusFailed, now)
	s.log().Info("sync job cancelled", "job_id", job.ID)
}

// Shutdown marks the service as shutting down, cancels all active sync jobs,
// stops background cleanup, and waits for active workers to finish draining
// until ctx expires. It is safe to call multiple times.
func (s *SyncService) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.jobsMutex.Lock()
	now := s.nowTime()
	s.shuttingDown = true
	for _, job := range s.jobs {
		if !job.Status.isTerminal() {
			s.cancelJobLocked(job, now)
		} else if job.workerRunning && job.cancelFunc != nil {
			job.cancelFunc()
		}
	}
	s.jobsMutex.Unlock()

	s.StopBackgroundCleanup()

	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		s.workersWG.Wait()
	}()

	select {
	case <-waitDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// runSyncJob executes the sync job in a background goroutine. It owns the
// provider and cross-process locks taken by StartSync and is the only place
// that releases them.
func (s *SyncService) runSyncJob(ctx context.Context, job *SyncJob, jobClients *clients.Clients, procLock *procguard.Guard) {
	// Deferred calls run in reverse: release the cross-process lock before the
	// in-process provider mutex, before marking the worker exited, and before
	// signaling Shutdown's WaitGroup.
	defer s.workersWG.Done()
	defer s.markWorkerExited(job.ID)
	defer s.unlockProvider(job.Provider)
	defer procLock.Release()

	if ctx.Err() != nil {
		return
	}

	// Update status to running
	s.markJobRunning(job.ID, SyncProgress{
		CurrentPhase: "initializing",
		LastUpdate:   s.nowTime(),
	})

	var recorder *appsync.StageRecorder
	if job.Request.DryRun {
		recorder = appsync.NewStageRecorder(job.target, job.Request.Force, job.Request.NoCache, job.Request.OrderID)
	}

	result, err := appsync.RunTargetOrchestration(ctx, job.target, nil, appsync.TargetRunConfig{
		Config:         s.cfg,
		OwnerResolver:  s.ownerResolver,
		Clients:        jobClients,
		Storage:        s.storage,
		Logger:         s.jobSyncLogger(job.Request.Verbose),
		Account:        job.Request.Account,
		DryRun:         job.Request.DryRun,
		Force:          job.Request.Force,
		Verbose:        job.Request.Verbose,
		CreateProvider: s.targetProviderFactory(job.Request.Verbose),
		BeforeRun: func(p providers.OrderProvider, _ string) {
			if recorder != nil {
				recorder.SetProvider(p)
			}
			s.markJobRunning(job.ID, SyncProgress{
				CurrentPhase: "fetching_orders",
				LastUpdate:   s.nowTime(),
			})
		},
		ConfigureOpts: func(opts *appsync.Options) {
			opts.OrderID = job.Request.OrderID
			if recorder != nil {
				opts.OnOrdersFetched = recorder.OnOrdersFetched
				opts.Reviewer = recorder.ReviewFunc
			}
			opts.ProgressCallback = func(update appsync.ProgressUpdate) {
				s.updateJobProgress(job.ID, update)
			}
		},
	})
	if err != nil {
		if ctx.Err() == context.Canceled {
			// Already marked by CancelSync or MarkStaleJobsAsFailed
			return
		}
		s.failJob(job.ID, err)
		return
	}

	var stagedTargets []appsync.StagedTargetData
	if recorder != nil {
		if st := recorder.Finalize(result); st != nil {
			stagedTargets = []appsync.StagedTargetData{*st}
		}
	}

	// Mark as completed
	s.completeJobWithStage(job.ID, result, stagedTargets, true)
}

func (s *SyncService) jobSyncLogger(verbose bool) *slog.Logger {
	if verbose && s.cfg != nil {
		return logging.WithSystem(logging.NewLoggerWithOptions(logging.ServeOptions(s.cfg.Observability.Logging, true)), "sync")
	}
	return logging.WithSystem(s.log(), "sync")
}

func (s *SyncService) targetProviderFactory(verbose bool) func(context.Context, targets.Target, string) (providers.OrderProvider, error) {
	return func(ctx context.Context, t targets.Target, account string) (providers.OrderProvider, error) {
		factory, ok := s.providerFactory[t.Provider]
		if !ok {
			return nil, fmt.Errorf("no factory for provider: %s", t.Provider)
		}
		p, err := factory(ctx, s.cfg, account, verbose)
		if err != nil {
			return nil, fmt.Errorf("failed to create provider: %w", err)
		}
		return p, nil
	}
}

func (s *SyncService) resolveJobClients(noCache bool) (*clients.Clients, error) {
	resolved := s.clients
	if s.clientFactory != nil {
		var err error
		resolved, err = s.clientFactory()
		if err != nil {
			if errors.Is(err, ErrSyncNotConfigured) {
				return nil, err
			}
			if clients.IsNotConfiguredError(err) {
				return nil, fmt.Errorf("%w: %w", ErrSyncNotConfigured, err)
			}
			s.log().Error("failed to initialize sync clients", "error", httpsec.SanitizeDiagnosticText(err.Error()))
			return nil, fmt.Errorf("initialize sync clients: %w", err)
		}
		if resolved == nil {
			return nil, ErrSyncNotConfigured
		}
	}
	if noCache {
		return resolved.WithoutPersistentCache(), nil
	}
	return resolved, nil
}

// runMultiSyncJob executes a multi-target sync job in a background goroutine.
// It owns the provider mutexes and optional cross-process lock acquired by
// StartMultiSync and releases them in reverse order on exit.
func (s *SyncService) runMultiSyncJob(
	ctx context.Context,
	job *SyncJob,
	req MultiSyncRequest,
	runnable []targets.Target,
	skipped []targets.SkippedTarget,
	jobClients *clients.Clients,
	lockProviders []string,
	procLock *procguard.Guard,
) {
	// Deferred calls run in reverse: release the cross-process lock before the
	// in-process provider mutexes, before marking the worker exited, and before
	// signaling Shutdown's WaitGroup.
	defer s.workersWG.Done()
	defer s.markWorkerExited(job.ID)
	defer s.unlockProviders(lockProviders)
	defer procLock.Release()

	if ctx.Err() != nil {
		return
	}

	s.mutateJob(job.ID, func(j *SyncJob) {
		j.Status = StatusRunning
		j.Progress.CurrentPhase = "preflight"
		j.Progress.CurrentTarget = ""
		j.Progress.LastUpdate = s.nowTime()
	})

	syncLogger := s.jobSyncLogger(req.Verbose)

	preflightFn := func(pctx context.Context) (appsync.PreflightSummary, error) {
		return appsync.MonarchPreflight(pctx, jobClients)
	}

	// MultiRunResult (maintained incrementally via recordMultiTargetOutcome) is
	// the single accumulator for processed/skipped/errored counts across
	// finished targets; completedFetchedOrders tracks only OrdersFetched, which
	// MultiRunResult does not store.
	var completedFetchedOrders int
	var currentTargetTotal int
	var stagedTargets []appsync.StagedTargetData

	runTargetFn := func(tctx context.Context, target targets.Target, claims *appsync.TransactionClaims) (*appsync.Result, error) {
		var targetProcessed, targetSkipped, targetErrored int
		var recorder *appsync.StageRecorder
		if req.DryRun {
			recorder = appsync.NewStageRecorder(target, req.Force, req.NoCache, "")
		}
		reportProgress := func() {
			s.mutateJob(job.ID, func(j *SyncJob) {
				var doneProcessed, doneSkipped, doneErrored int
				if j.MultiResult != nil {
					doneProcessed = j.MultiResult.TotalProcessed
					doneSkipped = j.MultiResult.TotalAllSkipped()
					doneErrored = j.MultiResult.TotalOrderErrors
				}
				j.Progress.CurrentPhase = "processing_orders"
				j.Progress.CurrentTarget = target.DisplayName
				j.Progress.TotalOrders = completedFetchedOrders + currentTargetTotal
				j.Progress.ProcessedOrders = doneProcessed + targetProcessed
				j.Progress.SkippedOrders = doneSkipped + targetSkipped
				j.Progress.ErroredOrders = doneErrored + targetErrored
				j.Progress.LastUpdate = s.nowTime()
			})
		}

		res, runErr := appsync.RunTargetOrchestration(tctx, target, claims, appsync.TargetRunConfig{
			Config:         s.cfg,
			OwnerResolver:  s.ownerResolver,
			Clients:        jobClients,
			Storage:        s.storage,
			Logger:         syncLogger,
			Account:        target.SyncAccount(),
			DryRun:         req.DryRun,
			Force:          req.Force,
			Verbose:        req.Verbose,
			CreateProvider: s.targetProviderFactory(req.Verbose),
			BeforeRun: func(p providers.OrderProvider, _ string) {
				if recorder != nil {
					recorder.SetProvider(p)
				}
				s.mutateJob(job.ID, func(j *SyncJob) {
					j.Status = StatusRunning
					j.Progress.CurrentPhase = "fetching_orders"
					j.Progress.CurrentTarget = target.DisplayName
					j.Progress.LastUpdate = s.nowTime()
				})
			},
			ConfigureOpts: func(opts *appsync.Options) {
				if recorder != nil {
					opts.OnOrdersFetched = recorder.OnOrdersFetched
					opts.Reviewer = recorder.ReviewFunc
				}
				opts.FetchCallback = func(summary appsync.FetchSummary) {
					currentTargetTotal = summary.OrdersFetched
					reportProgress()
				}
				opts.OrderCallback = func(report appsync.OrderReport) {
					switch report.Outcome {
					case appsync.OutcomeProcessed, appsync.OutcomeReconciled:
						targetProcessed++
					case appsync.OutcomeError:
						targetErrored++
					case appsync.OutcomePending, appsync.OutcomeUnmatched, appsync.OutcomeSkipped, appsync.OutcomeSkippedProcessed, appsync.OutcomeSkippedByUser:
						targetSkipped++
					}
					reportProgress()
				}
			},
		})
		if runErr == nil && recorder != nil {
			if st := recorder.Finalize(res); st != nil {
				stagedTargets = append(stagedTargets, *st)
			}
		}
		return res, runErr
	}

	var amazonCookieFile, homeDepotCookieFile string
	if s.cfg != nil {
		amazonCookieFile = s.cfg.Providers.Amazon.CookieFile
		homeDepotCookieFile = s.cfg.Providers.HomeDepot.CookieFile
	}

	multiOpts := appsync.MultiRunOptions{
		DryRun:              req.DryRun,
		Force:               req.Force,
		Verbose:             req.Verbose,
		FailFast:            req.FailFast,
		CookieFile:          amazonCookieFile,
		HomeDepotCookieFile: homeDepotCookieFile,
		FixHintForError:     s.fixHintForError,
		OnPreflight: func(pf appsync.PreflightSummary) {
			s.mutateJob(job.ID, func(j *SyncJob) {
				j.MultiResult = &appsync.MultiRunResult{
					Preflight: pf,
					Targets:   make([]appsync.TargetRunResult, 0, len(runnable)),
					Skipped:   append([]targets.SkippedTarget(nil), skipped...),
				}
				j.Progress.LastUpdate = s.nowTime()
			})
		},
		OnTargetStart: func(index, total int, target targets.Target) {
			currentTargetTotal = 0
			s.mutateJob(job.ID, func(j *SyncJob) {
				j.Status = StatusRunning
				j.Progress.CurrentPhase = "initializing"
				j.Progress.CurrentTarget = target.DisplayName
				j.Progress.TargetsTotal = total
				j.Progress.TargetsCompleted = index
				j.Progress.LastUpdate = s.nowTime()
			})
		},
		OnTargetDone: func(index, _ int, tr appsync.TargetRunResult) {
			targetTotal := currentTargetTotal
			if tr.Result != nil && tr.Result.FetchSummary.OrdersFetched > targetTotal {
				targetTotal = tr.Result.FetchSummary.OrdersFetched
			}
			completedFetchedOrders += targetTotal
			s.recordMultiTargetOutcome(job.ID, index+1, tr, completedFetchedOrders)
		},
	}

	_, err := appsync.RunMulti(ctx, runnable, skipped, preflightFn, runTargetFn, multiOpts)
	if err != nil {
		if ctx.Err() == context.Canceled {
			return
		}
		s.failJob(job.ID, err)
		return
	}
	if ctx.Err() == context.Canceled {
		return
	}

	s.completeMultiJobWithStage(job.ID, completedFetchedOrders, stagedTargets, true)
}

// mutateJob runs fn on jobID under jobsMutex if the job exists and is not yet
// in a terminal state.
func (s *SyncService) mutateJob(jobID string, fn func(*SyncJob)) {
	s.jobsMutex.Lock()
	defer s.jobsMutex.Unlock()

	job, exists := s.jobs[jobID]
	if !exists || job.Status.isTerminal() {
		return
	}
	fn(job)
}

// recordMultiTargetOutcome is the sole writer of job.MultiResult target entries
// during a multi-sync run. It records tr even if the job transitioned to
// cancelled or stale while the in-flight target was committing writes to
// Monarch/SQLite, while keeping terminal status, CompletedAt, Error, and
// Progress frozen once terminal.
func (s *SyncService) recordMultiTargetOutcome(jobID string, completed int, tr appsync.TargetRunResult, totalFetched int) {
	s.jobsMutex.Lock()
	defer s.jobsMutex.Unlock()

	job, exists := s.jobs[jobID]
	if !exists {
		return
	}
	if job.MultiResult == nil {
		job.MultiResult = &appsync.MultiRunResult{}
	}
	job.MultiResult.AddTargetResult(tr)
	if !job.Status.isTerminal() {
		job.Progress.TargetsCompleted = completed
		job.Progress.TotalOrders = totalFetched
		job.Progress.ProcessedOrders = job.MultiResult.TotalProcessed
		job.Progress.SkippedOrders = job.MultiResult.TotalAllSkipped()
		job.Progress.ErroredOrders = job.MultiResult.TotalOrderErrors
		job.Progress.LastUpdate = s.nowTime()
	}
}

func markJobCompletedLocked(job *SyncJob, now time.Time, processed, skipped, errored int) {
	job.Status = StatusCompleted
	job.CompletedAt = &now
	job.Progress.CurrentPhase = "completed"
	job.Progress.ProcessedOrders = processed
	job.Progress.SkippedOrders = skipped
	job.Progress.ErroredOrders = errored
	job.Progress.LastUpdate = now
}

func (s *SyncService) completeMultiJobWithStage(jobID string, totalFetched int, stagedTargets []appsync.StagedTargetData, allStagedApplied bool) {
	s.mutateJob(jobID, func(job *SyncJob) {
		now := s.nowTime()
		var processed, refundProcessed, skipped, errored, failedTargets int
		if job.MultiResult != nil {
			processed = job.MultiResult.TotalProcessed
			refundProcessed = job.MultiResult.TotalRefundProcessed
			skipped = job.MultiResult.TotalAllSkipped()
			errored = job.MultiResult.TotalOrderErrors
			failedTargets = job.MultiResult.FailedTargets
			job.Progress.TargetsCompleted = len(job.MultiResult.Targets)
		}
		markJobCompletedLocked(job, now, processed, skipped, errored)
		job.Progress.CurrentTarget = ""
		job.Progress.TotalOrders = totalFetched
		s.attachStagedProposalLocked(job, now, stagedTargets)
		sourceStatus := ProposalStatusApplied
		if !allStagedApplied || failedTargets > 0 || errored > 0 || (processed == 0 && refundProcessed == 0) {
			sourceStatus = ProposalStatusFailed
		}
		s.finalizeSourceProposalLocked(job.SourceJobID, sourceStatus, now)
		s.log().Info("multi-sync job completed",
			"job_id", jobID,
			"targets_completed", job.Progress.TargetsCompleted,
			"failed_targets", failedTargets,
			"processed", processed,
			"skipped", skipped,
			"errors", errored,
		)
	})
}

// markJobRunning transitions a job to StatusRunning with the supplied progress.
func (s *SyncService) markJobRunning(jobID string, progress SyncProgress) {
	s.mutateJob(jobID, func(job *SyncJob) {
		job.Status = StatusRunning
		job.Progress = progress
	})
}

// updateJobProgress updates job progress from orchestrator callback.
func (s *SyncService) updateJobProgress(jobID string, update appsync.ProgressUpdate) {
	s.mutateJob(jobID, func(job *SyncJob) {
		job.Progress.CurrentPhase = update.Phase
		job.Progress.TotalOrders = update.TotalOrders
		job.Progress.ProcessedOrders = update.ProcessedOrders
		job.Progress.SkippedOrders = update.SkippedOrders
		job.Progress.ErroredOrders = update.ErroredOrders
		job.Progress.LastUpdate = s.nowTime()
	})
}

// completeJobWithStage marks a job as completed with results and optional staged proposal.
func (s *SyncService) completeJobWithStage(jobID string, result *appsync.Result, stagedTargets []appsync.StagedTargetData, allStagedApplied bool) {
	s.mutateJob(jobID, func(job *SyncJob) {
		now := s.nowTime()
		// Preserve TotalOrders from existing progress while finalizing counters.
		markJobCompletedLocked(job, now, result.ProcessedCount, result.SkippedCount, result.ErrorCount)
		job.Result = result
		s.attachStagedProposalLocked(job, now, stagedTargets)
		sourceStatus := ProposalStatusApplied
		if !allStagedApplied || result == nil || result.ErrorCount > 0 || len(result.NonOrderErrors) > 0 || (result.ProcessedCount == 0 && result.RefundProcessedCount == 0) {
			sourceStatus = ProposalStatusFailed
		}
		s.finalizeSourceProposalLocked(job.SourceJobID, sourceStatus, now)
		s.log().Info("sync job completed",
			"job_id", jobID,
			"provider", job.Provider,
			"account", job.Account,
			"total", job.Progress.TotalOrders,
			"processed", result.ProcessedCount,
			"skipped", result.SkippedCount,
			"errors", result.ErrorCount,
		)
	})
}

// failJob marks a job as failed with an error.
func (s *SyncService) failJob(jobID string, err error) {
	s.mutateJob(jobID, func(job *SyncJob) {
		now := s.nowTime()
		job.Status = StatusFailed
		job.CompletedAt = &now
		job.Error = err
		job.Progress = SyncProgress{
			CurrentPhase: "failed",
			TargetsTotal: job.Progress.TargetsTotal,
			LastUpdate:   now,
		}
		s.finalizeSourceProposalLocked(job.SourceJobID, ProposalStatusFailed, now)
		s.log().Error("sync job failed", "job_id", jobID, "provider", job.Provider, "account", job.Account, "error", err)
	})
}

// tryLockProvider attempts to acquire the lock for a single provider.
func (s *SyncService) tryLockProvider(provider string) bool {
	_, ok := s.tryLockProviders([]string{provider})
	return ok
}

// unlockProvider releases the lock for a single provider. Only the holder may call it.
func (s *SyncService) unlockProvider(provider string) {
	s.unlockProviders([]string{provider})
}

// uniqueCanonicalProviders deduplicates providers across configured runnable
// targets and orders them canonically by targets.AllProviders (plus sorted
// fallback for any non-standard provider name) to prevent multi-account
// self-conflicts and AB/BA lock-order deadlocks. Unconfigured targets are
// omitted because appsync.RunMulti records an immediate credential error for
// them without invoking any provider factory or touching Monarch.
func uniqueCanonicalProviders(runnable []targets.Target) []string {
	needed := make(map[string]struct{}, len(runnable))
	for _, t := range runnable {
		if !t.Configured {
			continue
		}
		p := NormalizeProvider(t.Provider)
		if p != "" {
			needed[p] = struct{}{}
		}
	}
	ordered := make([]string, 0, len(needed))
	for _, p := range targets.AllProviders {
		if _, ok := needed[p]; ok {
			ordered = append(ordered, p)
			delete(needed, p)
		}
	}
	if len(needed) > 0 {
		extra := make([]string, 0, len(needed))
		for p := range needed {
			extra = append(extra, p)
		}
		slices.Sort(extra)
		ordered = append(ordered, extra...)
	}
	return ordered
}

// tryLockProviders atomically acquires mutexes for all providers in order. If
// any provider is already locked, every previously acquired lock is immediately
// rolled back and the conflicting provider name is returned.
func (s *SyncService) tryLockProviders(providers []string) (string, bool) {
	s.locksMutex.Lock()
	defer s.locksMutex.Unlock()

	acquired := make([]*sync.Mutex, 0, len(providers))
	for _, provider := range providers {
		lock, exists := s.providerLocks[provider]
		if !exists {
			lock = &sync.Mutex{}
			s.providerLocks[provider] = lock
		}
		if !lock.TryLock() {
			for i := len(acquired) - 1; i >= 0; i-- {
				acquired[i].Unlock()
			}
			return provider, false
		}
		acquired = append(acquired, lock)
	}
	return "", true
}

// unlockProviders releases provider locks in reverse acquisition order. Only
// the holder may call it.
func (s *SyncService) unlockProviders(providers []string) {
	s.locksMutex.Lock()
	defer s.locksMutex.Unlock()

	for i := len(providers) - 1; i >= 0; i-- {
		if lock, exists := s.providerLocks[providers[i]]; exists {
			lock.Unlock()
		}
	}
}

// markWorkerExited records that a job's worker returned, so CleanupOldJobs may
// remove the job.
func (s *SyncService) markWorkerExited(jobID string) {
	s.jobsMutex.Lock()
	defer s.jobsMutex.Unlock()

	if job, exists := s.jobs[jobID]; exists {
		job.workerRunning = false
	}
}

// isValidProvider checks if a provider is valid.
func (s *SyncService) isValidProvider(provider string) bool {
	_, exists := s.providerFactory[provider]
	return exists
}

// allocateJobIDLocked returns a strictly monotonic, collision-free job ID
// while s.jobsMutex is held so concurrent disjoint multi-sync runs sharing the
// "all" prefix (or same-tick calls on coarse clocks) never overwrite one another.
func (s *SyncService) allocateJobIDLocked(provider string) string {
	n := time.Now().UnixNano()
	if n <= s.lastJobIDNano {
		n = s.lastJobIDNano + 1
	}
	s.lastJobIDNano = n
	return fmt.Sprintf("%s-%d", provider, n)
}

// CleanupOldJobs removes ended jobs older than the specified duration. A job
// whose worker is still running is kept, because it still holds the provider
// lock and is the reason new syncs are rejected.
func (s *SyncService) CleanupOldJobs(maxAge time.Duration) int {
	s.jobsMutex.Lock()
	defer s.jobsMutex.Unlock()

	now := s.nowTime()
	cutoff := now.Add(-maxAge)
	removed := 0

	for id, job := range s.jobs {
		if job.staged != nil && job.staged.status == ProposalStatusReady && now.After(job.staged.expiresAt) {
			job.staged.status = ProposalStatusExpired
			job.staged.targets = nil
		}
		if job.Status.isTerminal() && !job.workerRunning {
			if job.CompletedAt != nil && job.CompletedAt.Before(cutoff) {
				delete(s.jobs, id)
				removed++
			}
		}
	}

	if removed > 0 {
		s.log().Debug("cleaned up old sync jobs", "removed", removed)
	}

	return removed
}

// MarkStaleJobsAsFailed finds jobs that appear to be stuck and marks them as failed.
// A job is considered stale if:
// 1. It has been running longer than maxDuration, OR
// 2. Its Progress.LastUpdate is older than staleThreshold
//
// This handles cases where:
// - The goroutine panicked and never updated the job status
// - The job is genuinely stuck (infinite loop, deadlock, etc.)
// - The server restarted and orphaned in-memory job state
//
// The provider lock is not released here. The worker may still be writing to
// Monarch, so only runSyncJob releases it, when the worker exits. A worker that
// never returns keeps its provider locked until the server restarts.
func (s *SyncService) MarkStaleJobsAsFailed(staleThreshold, maxDuration time.Duration) int {
	s.jobsMutex.Lock()
	defer s.jobsMutex.Unlock()

	now := s.nowTime()
	marked := 0

	for id, job := range s.jobs {
		// Only check running or pending jobs
		if job.Status != StatusRunning && job.Status != StatusPending {
			continue
		}

		isStale := false
		reason := ""

		// Check if job has exceeded max duration
		if now.Sub(job.StartedAt) > maxDuration {
			isStale = true
			reason = fmt.Sprintf("exceeded max duration of %v (started %v ago)", maxDuration, now.Sub(job.StartedAt).Round(time.Second))
		}

		// Check if progress hasn't been updated recently
		if !isStale && now.Sub(job.Progress.LastUpdate) > staleThreshold {
			isStale = true
			reason = fmt.Sprintf("no progress update for %v (threshold: %v)", now.Sub(job.Progress.LastUpdate).Round(time.Second), staleThreshold)
		}

		if isStale {
			// Cancel the context if it exists (in case goroutine is still running)
			if job.cancelFunc != nil {
				job.cancelFunc()
			}

			// Mark as failed
			job.Status = StatusFailed
			job.CompletedAt = &now
			job.Error = fmt.Errorf("job marked as stale: %s", reason)
			job.Progress.CurrentPhase = "failed"
			job.Progress.LastUpdate = now
			s.finalizeSourceProposalLocked(job.SourceJobID, ProposalStatusFailed, now)

			s.log().Warn("marked stale job as failed",
				"job_id", id,
				"provider", job.Provider,
				"reason", reason,
				"started_at", job.StartedAt,
				"last_update", job.Progress.LastUpdate,
			)

			marked++
		}
	}

	return marked
}

// StartBackgroundCleanup starts a background goroutine that periodically:
// 1. Marks stale jobs as failed
// 2. Cleans up old completed jobs
//
// The cleanup runs every checkInterval. Call StopBackgroundCleanup to stop it.
func (s *SyncService) StartBackgroundCleanup(checkInterval time.Duration) {
	if checkInterval <= 0 {
		return
	}

	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()

	s.jobsMutex.RLock()
	shuttingDown := s.shuttingDown
	s.jobsMutex.RUnlock()
	if shuttingDown || s.cleanupStop != nil {
		return
	}

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	s.cleanupStop = stopCh
	s.cleanupDone = doneCh

	go func() {
		defer close(doneCh)

		ticker := time.NewTicker(checkInterval)
		defer ticker.Stop()

		s.log().Info("background job cleanup started",
			"check_interval", checkInterval,
			"stale_threshold", DefaultJobStaleThreshold,
			"max_duration", DefaultJobMaxDuration,
		)

		for {
			select {
			case <-stopCh:
				s.log().Info("background job cleanup stopped")
				return
			case <-ticker.C:
				// Mark stale jobs as failed
				staleMarked := s.MarkStaleJobsAsFailed(DefaultJobStaleThreshold, DefaultJobMaxDuration)
				if staleMarked > 0 {
					s.log().Info("marked stale jobs as failed", "count", staleMarked)
				}

				// Clean up old completed jobs (keep for 24 hours)
				cleaned := s.CleanupOldJobs(24 * time.Hour)
				if cleaned > 0 {
					s.log().Debug("cleaned up old jobs", "count", cleaned)
				}
			}
		}
	}()
}

// StopBackgroundCleanup stops the background cleanup goroutine.
// This method blocks until the cleanup goroutine has fully stopped.
func (s *SyncService) StopBackgroundCleanup() {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()

	if s.cleanupStop == nil {
		return
	}

	close(s.cleanupStop)
	<-s.cleanupDone
	s.cleanupStop = nil
	s.cleanupDone = nil
}
