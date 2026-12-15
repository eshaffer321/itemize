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
	ErrInvalidSyncRequest  = errors.New("invalid sync request")
	ErrSyncAlreadyRunning  = errors.New("sync already running")
	ErrJobNotFound         = errors.New("job not found")
	ErrJobNotCancellable   = errors.New("job cannot be cancelled")
	ErrServiceShuttingDown = errors.New("sync service is shutting down")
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
	Account      string // Optional account name ("amazon" and "target")
	DryRun       bool
	LookbackDays int
	MaxOrders    int
	Force        bool
	NoCache      bool
	Verbose      bool
	OrderID      string // If set, only process this specific order
}

// SyncProgress holds real-time progress information.
type SyncProgress struct {
	CurrentPhase    string // "pending", "initializing", "fetching_orders", "processing_orders", "completed", "failed"
	TotalOrders     int
	ProcessedOrders int
	SkippedOrders   int
	ErroredOrders   int
	LastUpdate      time.Time
}

// SyncJob represents a running or completed sync job.
type SyncJob struct {
	ID          string
	Provider    string
	Account     string
	Status      SyncStatus
	Request     SyncRequest
	StartedAt   time.Time
	CompletedAt *time.Time
	Progress    SyncProgress
	Result      *appsync.Result
	Error       error
	cancelFunc  context.CancelFunc

	// workerRunning stays true until runSyncJob returns, which can be after the
	// job was cancelled or marked stale. Guarded by jobsMutex.
	workerRunning bool
}

// ProviderFactory creates providers from config and an optional account name.
type ProviderFactory func(ctx context.Context, cfg *config.Config, account string, verbose bool) (providers.OrderProvider, error)

// SyncService manages sync operations.
type SyncService struct {
	cfg             *config.Config
	clients         *clients.Clients
	storage         storage.Repository
	logger          *slog.Logger
	providerFactory map[string]ProviderFactory

	// Job management
	jobs         map[string]*SyncJob
	jobsMutex    sync.RWMutex
	shuttingDown bool
	workersWG    sync.WaitGroup

	// Provider-level locking (only one sync per provider at a time)
	providerLocks map[string]*sync.Mutex
	locksMutex    sync.Mutex

	// Background cleanup
	cleanupMu   sync.Mutex
	cleanupStop chan struct{}
	cleanupDone chan struct{}
}

// NewSyncService creates a new sync service.
func NewSyncService(
	cfg *config.Config,
	clients *clients.Clients,
	store storage.Repository,
	logger *slog.Logger,
	providerFactory map[string]ProviderFactory,
) *SyncService {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &SyncService{
		cfg:             cfg,
		clients:         clients,
		storage:         store,
		logger:          logger,
		providerFactory: providerFactory,
		jobs:            make(map[string]*SyncJob),
		providerLocks:   make(map[string]*sync.Mutex),
	}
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
// Note: The passed context is NOT used as the parent for the background job.
// Background sync jobs use context.Background() to avoid being cancelled when
// the HTTP request completes. Use CancelSync() to cancel a running job.
func (s *SyncService) StartSync(_ context.Context, req SyncRequest) (string, error) {
	req.Provider = NormalizeProvider(req.Provider)
	req.Account = strings.TrimSpace(req.Account)

	if !s.isValidProvider(req.Provider) {
		return "", fmt.Errorf("%w: invalid provider: %s", ErrInvalidSyncRequest, req.Provider)
	}
	if req.Account != "" && req.Provider != "amazon" && req.Provider != "target" {
		return "", fmt.Errorf("%w: provider %s does not support account selection", ErrInvalidSyncRequest, req.Provider)
	}
	req.Account = config.ResolveDefaultAccount(s.cfg, req.Provider, req.Account)
	if !targets.IsValidAccountName(req.Account) {
		return "", fmt.Errorf("%w: invalid account name %q: use only letters, numbers, dashes, and underscores", ErrInvalidSyncRequest, req.Account)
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

	// Lock per-provider so two accounts of the same retailer cannot race on
	// Monarch transactions.
	if !s.tryLockProvider(req.Provider) {
		return "", fmt.Errorf("%w for provider: %s", ErrSyncAlreadyRunning, req.Provider)
	}

	// Live syncs also hold the cross-process database lock so CLI/cron runs,
	// `itemize undo`, and other `itemize serve` jobs cannot mutate Monarch or
	// SQLite concurrently.
	var procLock *procguard.Guard
	if !req.DryRun && s.cfg != nil {
		op := "serve:" + req.Provider
		if req.Account != "" {
			op += ":" + req.Account
		}
		var err error
		procLock, err = procguard.TryAcquire(s.cfg.Storage.DatabasePath, op)
		if err != nil {
			s.unlockProvider(req.Provider)
			if errors.Is(err, procguard.ErrLocked) {
				return "", fmt.Errorf("%w: %w", ErrSyncAlreadyRunning, err)
			}
			return "", fmt.Errorf("acquire sync lock: %w", err)
		}
	}

	// Create job ID
	jobID := s.generateJobID(req.Provider)

	// Create cancellable context from Background - NOT from the request context.
	// This prevents the job from being cancelled when the HTTP request completes.
	jobCtx, cancel := context.WithCancel(context.Background())

	// Create job
	job := &SyncJob{
		ID:         jobID,
		Provider:   req.Provider,
		Account:    req.Account,
		Status:     StatusPending,
		Request:    req,
		StartedAt:  time.Now(),
		cancelFunc: cancel,
		Progress:   SyncProgress{CurrentPhase: "pending", LastUpdate: time.Now()},

		workerRunning: true,
	}

	// Store job and register worker under jobsMutex so Shutdown cannot
	// race with WaitGroup.Add or miss a newly accepted job.
	s.jobsMutex.Lock()
	if s.shuttingDown {
		s.jobsMutex.Unlock()
		procLock.Release()
		s.unlockProvider(req.Provider)
		return "", ErrServiceShuttingDown
	}
	s.jobs[jobID] = job
	s.workersWG.Add(1)
	s.jobsMutex.Unlock()

	// Start background goroutine
	go s.runSyncJob(jobCtx, job, procLock)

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

// GetSyncJob retrieves a snapshot of a sync job by ID.
func (s *SyncService) GetSyncJob(jobID string) (*SyncJob, error) {
	s.jobsMutex.RLock()
	defer s.jobsMutex.RUnlock()

	job, exists := s.jobs[jobID]
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrJobNotFound, jobID)
	}

	return cloneSyncJob(job), nil
}

// ListActiveSyncJobs returns snapshots of all running or pending jobs.
func (s *SyncService) ListActiveSyncJobs() []*SyncJob {
	s.jobsMutex.RLock()
	defer s.jobsMutex.RUnlock()

	var active []*SyncJob
	for _, job := range s.jobs {
		if job.Status == StatusPending || job.Status == StatusRunning {
			active = append(active, cloneSyncJob(job))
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
		jobs = append(jobs, cloneSyncJob(job))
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

func cloneSyncJob(job *SyncJob) *SyncJob {
	if job == nil {
		return nil
	}
	cp := *job
	cp.cancelFunc = nil
	cp.workerRunning = false // internal bookkeeping, not part of the snapshot
	if job.CompletedAt != nil {
		t := *job.CompletedAt
		cp.CompletedAt = &t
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

	s.cancelJobLocked(job, time.Now())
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
	now := time.Now()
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
func (s *SyncService) runSyncJob(ctx context.Context, job *SyncJob, procLock *procguard.Guard) {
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
	s.updateJobStatus(job.ID, StatusRunning, SyncProgress{
		CurrentPhase: "initializing",
		LastUpdate:   time.Now(),
	})

	// Create provider
	factory, ok := s.providerFactory[job.Request.Provider]
	if !ok {
		s.failJob(job.ID, fmt.Errorf("no factory for provider: %s", job.Request.Provider))
		return
	}

	provider, err := factory(ctx, s.cfg, job.Request.Account, job.Request.Verbose)
	if err != nil {
		if ctx.Err() == context.Canceled {
			return
		}
		s.failJob(job.ID, fmt.Errorf("failed to create provider: %w", err))
		return
	}

	// Derive sync-scoped logger from the server logger (or a debug serve logger for verbose jobs).
	var syncLogger *slog.Logger
	if job.Request.Verbose && s.cfg != nil {
		syncLogger = logging.WithSystem(logging.NewLoggerWithOptions(logging.ServeOptions(s.cfg.Observability.Logging, true)), "sync")
	} else {
		syncLogger = logging.WithSystem(s.log(), "sync")
	}

	// Create orchestrator (using a job-local in-memory cache when NoCache is set
	// so shared s.clients is never mutated and concurrent jobs cannot race).
	jobClients := s.clients
	if job.Request.NoCache {
		jobClients = s.clients.WithoutPersistentCache()
	}
	orchestrator := appsync.NewOrchestrator(provider, jobClients, s.storage, syncLogger)

	// Update progress to fetching
	s.updateJobStatus(job.ID, StatusRunning, SyncProgress{
		CurrentPhase: "fetching_orders",
		LastUpdate:   time.Now(),
	})

	// Convert request to options with progress callback
	var owner string
	if s.cfg != nil {
		owner = s.cfg.ResolveOwner(job.Request.Provider, job.Request.Account)
	}
	opts := appsync.Options{
		DryRun:       job.Request.DryRun,
		LookbackDays: job.Request.LookbackDays,
		MaxOrders:    job.Request.MaxOrders,
		Force:        job.Request.Force,
		Verbose:      job.Request.Verbose,
		OrderID:      job.Request.OrderID,
		Owner:        owner,
		Account:      job.Request.Account,
		ProgressCallback: func(update appsync.ProgressUpdate) {
			s.updateJobProgress(job.ID, update)
		},
	}

	// Run sync
	result, err := orchestrator.Run(ctx, opts)

	if err != nil {
		if ctx.Err() == context.Canceled {
			// Already marked by CancelSync or MarkStaleJobsAsFailed
			return
		}
		s.failJob(job.ID, err)
		return
	}

	// Mark as completed
	s.completeJob(job.ID, result)
}

// updateJobStatus updates a job's status and progress.
func (s *SyncService) updateJobStatus(jobID string, status SyncStatus, progress SyncProgress) {
	s.jobsMutex.Lock()
	defer s.jobsMutex.Unlock()

	if job, exists := s.jobs[jobID]; exists && !job.Status.isTerminal() {
		job.Status = status
		job.Progress = progress
	}
}

// updateJobProgress updates job progress from orchestrator callback.
func (s *SyncService) updateJobProgress(jobID string, update appsync.ProgressUpdate) {
	s.jobsMutex.Lock()
	defer s.jobsMutex.Unlock()

	if job, exists := s.jobs[jobID]; exists && !job.Status.isTerminal() {
		job.Progress.CurrentPhase = update.Phase
		job.Progress.TotalOrders = update.TotalOrders
		job.Progress.ProcessedOrders = update.ProcessedOrders
		job.Progress.SkippedOrders = update.SkippedOrders
		job.Progress.ErroredOrders = update.ErroredOrders
		job.Progress.LastUpdate = time.Now()
	}
}

// completeJob marks a job as completed with results.
func (s *SyncService) completeJob(jobID string, result *appsync.Result) {
	s.jobsMutex.Lock()
	defer s.jobsMutex.Unlock()

	if job, exists := s.jobs[jobID]; exists && !job.Status.isTerminal() {
		now := time.Now()
		job.Status = StatusCompleted
		job.CompletedAt = &now
		job.Result = result
		// Preserve TotalOrders from the existing progress while updating other fields
		job.Progress.CurrentPhase = "completed"
		job.Progress.ProcessedOrders = result.ProcessedCount
		job.Progress.SkippedOrders = result.SkippedCount
		job.Progress.ErroredOrders = result.ErrorCount
		job.Progress.LastUpdate = now
		s.log().Info("sync job completed",
			"job_id", jobID,
			"provider", job.Provider,
			"account", job.Account,
			"total", job.Progress.TotalOrders,
			"processed", result.ProcessedCount,
			"skipped", result.SkippedCount,
			"errors", result.ErrorCount,
		)
	}
}

// failJob marks a job as failed with an error.
func (s *SyncService) failJob(jobID string, err error) {
	s.jobsMutex.Lock()
	defer s.jobsMutex.Unlock()

	if job, exists := s.jobs[jobID]; exists && !job.Status.isTerminal() {
		now := time.Now()
		job.Status = StatusFailed
		job.CompletedAt = &now
		job.Error = err
		job.Progress = SyncProgress{
			CurrentPhase: "failed",
			LastUpdate:   now,
		}
		s.log().Error("sync job failed", "job_id", jobID, "provider", job.Provider, "account", job.Account, "error", err)
	}
}

// tryLockProvider attempts to acquire the lock for a provider.
func (s *SyncService) tryLockProvider(provider string) bool {
	s.locksMutex.Lock()
	defer s.locksMutex.Unlock()

	if _, exists := s.providerLocks[provider]; !exists {
		s.providerLocks[provider] = &sync.Mutex{}
	}

	return s.providerLocks[provider].TryLock()
}

// unlockProvider releases the lock for a provider. Only the holder may call it:
// unlocking an unlocked mutex is a fatal error, and unlocking on behalf of
// another job would let two syncs run for the same provider.
func (s *SyncService) unlockProvider(provider string) {
	s.locksMutex.Lock()
	defer s.locksMutex.Unlock()

	if lock, exists := s.providerLocks[provider]; exists {
		lock.Unlock()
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

// generateJobID creates a unique job ID.
func (s *SyncService) generateJobID(provider string) string {
	return fmt.Sprintf("%s-%d", provider, time.Now().UnixNano())
}

// CleanupOldJobs removes ended jobs older than the specified duration. A job
// whose worker is still running is kept, because it still holds the provider
// lock and is the reason new syncs are rejected.
func (s *SyncService) CleanupOldJobs(maxAge time.Duration) int {
	s.jobsMutex.Lock()
	defer s.jobsMutex.Unlock()

	cutoff := time.Now().Add(-maxAge)
	removed := 0

	for id, job := range s.jobs {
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

	now := time.Now()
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

// IsJobStale checks if a specific job is considered stale.
func (s *SyncService) IsJobStale(jobID string, staleThreshold, maxDuration time.Duration) bool {
	s.jobsMutex.RLock()
	defer s.jobsMutex.RUnlock()

	job, exists := s.jobs[jobID]
	if !exists {
		return false
	}

	if job.Status != StatusRunning && job.Status != StatusPending {
		return false
	}

	now := time.Now()
	return now.Sub(job.StartedAt) > maxDuration || now.Sub(job.Progress.LastUpdate) > staleThreshold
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
