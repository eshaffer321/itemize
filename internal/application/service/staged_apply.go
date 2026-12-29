package service

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	appsync "github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
)

// DefaultProposalTTL is how long a staged dry-run proposal stays eligible for
// POST /api/sync/{jobId}/apply before expiring.
const DefaultProposalTTL = 30 * time.Minute

// ProposalStatus describes the lifecycle state of a staged dry-run proposal.
type ProposalStatus string

const (
	ProposalStatusReady    ProposalStatus = "ready"
	ProposalStatusApplying ProposalStatus = "applying"
	ProposalStatusApplied  ProposalStatus = "applied"
	ProposalStatusExpired  ProposalStatus = "expired"
	ProposalStatusFailed   ProposalStatus = "failed"
)

var (
	// ErrInvalidApplyRequest indicates malformed or unconfirmed apply inputs
	// (confirm != true, missing proposal_hash, or invalid overrides).
	ErrInvalidApplyRequest = errors.New("invalid apply request")
	// ErrProposalNotStaged indicates the job is not a completed dry-run with
	// actionable staged orders.
	ErrProposalNotStaged = errors.New("sync job does not have an applicable staged proposal")
	// ErrProposalExpired indicates the staged dry-run proposal exceeded its TTL.
	ErrProposalExpired = errors.New("staged dry-run proposal has expired; run a new dry-run")
	// ErrProposalAlreadyApplied indicates the staged proposal is currently being
	// applied or was already applied.
	ErrProposalAlreadyApplied = errors.New("staged dry-run proposal was already applied")
	// ErrProposalStale indicates the proposal hash does not match, a prior apply
	// failed, or a staged order was already processed in SQLite since staging.
	ErrProposalStale = errors.New("staged dry-run proposal is stale; run a new dry-run")
)

// StagedProposalSummary is the immutable snapshot of a job's staged dry-run
// proposal metadata exposed to callers and API handlers.
type StagedProposalSummary struct {
	ProposalHash     string
	Status           ProposalStatus
	ApplicableOrders int
	StagedAt         time.Time
	ExpiresAt        time.Time
	AppliedJobID     string
	AppliedAt        *time.Time
}

type stagedProposalState struct {
	hash             string
	status           ProposalStatus
	applicableOrders int
	stagedAt         time.Time
	expiresAt        time.Time
	appliedJobID     string
	appliedAt        *time.Time
	targets          []appsync.StagedTargetData
}

func (p *stagedProposalState) snapshot(now time.Time) *StagedProposalSummary {
	if p == nil {
		return nil
	}
	status := p.status
	if status == ProposalStatusReady && now.After(p.expiresAt) {
		status = ProposalStatusExpired
	}
	out := &StagedProposalSummary{
		ProposalHash:     p.hash,
		Status:           status,
		ApplicableOrders: p.applicableOrders,
		StagedAt:         p.stagedAt,
		ExpiresAt:        p.expiresAt,
		AppliedJobID:     p.appliedJobID,
	}
	if p.appliedAt != nil {
		t := *p.appliedAt
		out.AppliedAt = &t
	}
	return out
}

// ApplyProposalRequest describes a caller request to commit a staged dry-run
// sync proposal to Monarch with optional per-item category overrides.
type ApplyProposalRequest struct {
	ProposalHash  string
	Confirm       bool
	SaveOverrides bool
	Overrides     []appsync.ItemOverrideInput
}

// ApplyProposalResult describes the live apply sync job started from a staged
// dry-run proposal.
type ApplyProposalResult struct {
	JobID        string
	SourceJobID  string
	Provider     string
	Account      string
	Status       SyncStatus
	ProposalHash string
}

// WithProposalTTL overrides the TTL for staged dry-run proposals (primarily for
// tests). Non-positive values keep DefaultProposalTTL.
func WithProposalTTL(ttl time.Duration) SyncServiceOption {
	return func(s *SyncService) {
		if ttl > 0 {
			s.proposalTTL = ttl
		}
	}
}

// WithNow overrides the wall clock used for job timestamps and proposal TTL
// checks (primarily for deterministic tests).
func WithNow(now func() time.Time) SyncServiceOption {
	return func(s *SyncService) {
		if now != nil {
			s.now = now
		}
	}
}

func (s *SyncService) nowTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *SyncService) effectiveProposalTTL() time.Duration {
	if s.proposalTTL > 0 {
		return s.proposalTTL
	}
	return DefaultProposalTTL
}

// ApplyStagedProposal validates the staged dry-run proposal, checks TTL, hash,
// overrides, and upfront Layer 1 SQLite dedup, acquires provider and
// cross-process locks, and launches a live sync job that replays only the
// staged orders with exact overrides through Orchestrator.Run.
func (s *SyncService) ApplyStagedProposal(ctx context.Context, sourceJobID string, req ApplyProposalRequest) (*ApplyProposalResult, error) {
	if !req.Confirm {
		return nil, fmt.Errorf("%w: confirm must be true to apply staged splits to Monarch", ErrInvalidApplyRequest)
	}
	proposalHash := strings.TrimSpace(req.ProposalHash)
	if proposalHash == "" {
		return nil, fmt.Errorf("%w: proposal_hash is required", ErrInvalidApplyRequest)
	}

	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	now := s.nowTime()

	var (
		stagedTargets     []appsync.StagedTargetData
		resolvedOverrides []appsync.ResolvedOverride
		sourceProvider    string
		sourceAccount     string
		isMulti           bool
		noCache           bool
		verbose           bool
		force             bool
		failFast          bool
		canonicalHash     string
	)

	s.jobsMutex.Lock()
	if s.shuttingDown {
		s.jobsMutex.Unlock()
		return nil, ErrServiceShuttingDown
	}
	sourceJob, exists := s.jobs[sourceJobID]
	if !exists {
		s.jobsMutex.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrJobNotFound, sourceJobID)
	}
	if !sourceJob.Request.DryRun || sourceJob.Status != StatusCompleted || sourceJob.staged == nil || sourceJob.staged.applicableOrders == 0 {
		s.jobsMutex.Unlock()
		return nil, ErrProposalNotStaged
	}
	switch sourceJob.staged.status {
	case ProposalStatusApplying, ProposalStatusApplied:
		s.jobsMutex.Unlock()
		return nil, ErrProposalAlreadyApplied
	case ProposalStatusFailed:
		s.jobsMutex.Unlock()
		return nil, fmt.Errorf("%w: previous apply attempt did not complete", ErrProposalStale)
	case ProposalStatusExpired:
		s.jobsMutex.Unlock()
		return nil, ErrProposalExpired
	}
	if now.After(sourceJob.staged.expiresAt) {
		sourceJob.staged.status = ProposalStatusExpired
		sourceJob.staged.targets = nil
		s.jobsMutex.Unlock()
		return nil, ErrProposalExpired
	}
	if subtle.ConstantTimeCompare([]byte(proposalHash), []byte(sourceJob.staged.hash)) != 1 {
		s.jobsMutex.Unlock()
		return nil, fmt.Errorf("%w: proposal_hash does not match staged dry-run", ErrProposalStale)
	}
	var err error
	resolvedOverrides, err = appsync.ValidateOverrides(sourceJob.staged.targets, req.Overrides)
	if err != nil {
		s.jobsMutex.Unlock()
		return nil, fmt.Errorf("%w: %w", ErrInvalidApplyRequest, err)
	}

	// Reserve exclusive apply state under jobsMutex so concurrent apply requests
	// fail fast with ErrProposalAlreadyApplied. Rolled back if pre-launch checks
	// or lock acquisition fail before the worker starts.
	sourceJob.staged.status = ProposalStatusApplying
	stagedTargets = slices.Clone(sourceJob.staged.targets)
	sourceProvider = sourceJob.Provider
	sourceAccount = sourceJob.Account
	isMulti = sourceJob.MultiRequest != nil
	noCache = sourceJob.Request.NoCache
	verbose = sourceJob.Request.Verbose
	force = sourceJob.Request.Force
	if sourceJob.MultiRequest != nil {
		failFast = sourceJob.MultiRequest.FailFast
	}
	canonicalHash = sourceJob.staged.hash
	s.jobsMutex.Unlock()

	rollbackReservation := func() {
		s.jobsMutex.Lock()
		if j, ok := s.jobs[sourceJobID]; ok && j.staged != nil && j.staged.status == ProposalStatusApplying && j.staged.appliedJobID == "" {
			j.staged.status = ProposalStatusReady
		}
		s.jobsMutex.Unlock()
	}

	// Upfront Layer 1 dedup check: if another CLI/UI sync already committed one
	// of the staged orders (or refund-group returns) since dry-run, reject
	// cleanly with 409 proposal_stale before starting a live job.
	if err := s.checkStagedOrdersUnprocessed(stagedTargets); err != nil {
		rollbackReservation()
		return nil, err
	}

	jobClients, err := s.resolveJobClients(noCache)
	if err != nil {
		rollbackReservation()
		return nil, err
	}

	lockProviders := uniqueStagedProviders(stagedTargets)
	if conflict, ok := s.tryLockProviders(lockProviders); !ok {
		rollbackReservation()
		return nil, fmt.Errorf("%w for provider: %s", ErrSyncAlreadyRunning, conflict)
	}

	op := "serve:apply:" + sourceProvider
	if sourceAccount != "" {
		op += ":" + sourceAccount
	}
	procLock, err := s.acquireLiveProcLock(false, op)
	if err != nil {
		s.unlockProviders(lockProviders)
		rollbackReservation()
		return nil, err
	}

	// Re-check Layer 1 dedup while holding both live locks so a concurrent sync
	// that finished between the upfront check and lock acquisition still fails
	// with 409 proposal_stale before a live worker is launched.
	if err := s.checkStagedOrdersUnprocessed(stagedTargets); err != nil {
		procLock.Release()
		s.unlockProviders(lockProviders)
		rollbackReservation()
		return nil, err
	}

	jobCtx, cancel := context.WithCancel(context.Background())
	startedAt := s.nowTime()
	applyJob := &SyncJob{
		Provider:    sourceProvider,
		Account:     sourceAccount,
		SourceJobID: sourceJobID,
		Status:      StatusPending,
		Request: SyncRequest{
			Provider: sourceProvider,
			Account:  sourceAccount,
			DryRun:   false,
			Force:    force,
			NoCache:  noCache,
			Verbose:  verbose,
		},
		StartedAt:  startedAt,
		cancelFunc: cancel,
		Progress: SyncProgress{
			CurrentPhase: "pending",
			LastUpdate:   startedAt,
		},
		workerRunning: true,
	}
	if isMulti {
		applyJob.MultiRequest = &MultiSyncRequest{
			DryRun:   false,
			Force:    force,
			NoCache:  noCache,
			FailFast: failFast,
			Verbose:  verbose,
		}
		applyJob.Progress.TargetsTotal = len(stagedTargets)
	} else if len(stagedTargets) == 1 {
		applyJob.target = stagedTargets[0].Target
		applyJob.Request.LookbackDays = stagedTargets[0].Target.LookbackDays
		applyJob.Request.MaxOrders = stagedTargets[0].Target.MaxOrders
		applyJob.Request.OrderID = stagedTargets[0].OrderID
	}

	applyJobID, err := s.registerApplyJob(ctx, sourceJobID, sourceProvider, applyJob, func() {
		cancel()
		procLock.Release()
		s.unlockProviders(lockProviders)
		rollbackReservation()
	})
	if err != nil {
		return nil, err
	}

	if isMulti {
		go s.runStagedMultiApplyJob(jobCtx, applyJob, stagedTargets, resolvedOverrides, req.SaveOverrides, failFast, jobClients, lockProviders, procLock)
	} else {
		go s.runStagedSingleApplyJob(jobCtx, applyJob, stagedTargets[0], resolvedOverrides, req.SaveOverrides, jobClients, lockProviders, procLock)
	}

	s.log().Info("staged dry-run apply job started",
		"job_id", applyJobID,
		"source_job_id", sourceJobID,
		"provider", sourceProvider,
		"account", sourceAccount,
		"overrides", len(resolvedOverrides),
		"save_overrides", req.SaveOverrides,
	)

	return &ApplyProposalResult{
		JobID:        applyJobID,
		SourceJobID:  sourceJobID,
		Provider:     sourceProvider,
		Account:      sourceAccount,
		Status:       StatusPending,
		ProposalHash: canonicalHash,
	}, nil
}

func (s *SyncService) registerApplyJob(
	ctx context.Context,
	sourceJobID string,
	prefix string,
	job *SyncJob,
	onReject func(),
) (string, error) {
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
	if src, ok := s.jobs[sourceJobID]; ok && src.staged != nil {
		src.staged.appliedJobID = jobID
	}
	s.workersWG.Add(1)
	s.jobsMutex.Unlock()
	return jobID, nil
}

func (s *SyncService) attachStagedProposalLocked(job *SyncJob, now time.Time, stagedTargets []appsync.StagedTargetData) {
	if job == nil || !job.Request.DryRun {
		return
	}
	applicable := appsync.CountStagedOrders(stagedTargets)
	if applicable == 0 {
		return
	}
	hash := appsync.ComputeProposalHash(
		job.ID,
		job.Provider,
		job.Account,
		job.Request.Force,
		job.Request.NoCache,
		stagedTargets,
	)
	job.staged = &stagedProposalState{
		hash:             hash,
		status:           ProposalStatusReady,
		applicableOrders: applicable,
		stagedAt:         now,
		expiresAt:        now.Add(s.effectiveProposalTTL()),
		targets:          stagedTargets,
	}
}

func (s *SyncService) finalizeSourceProposalLocked(sourceJobID string, status ProposalStatus, now time.Time) {
	if sourceJobID == "" {
		return
	}
	src, ok := s.jobs[sourceJobID]
	if !ok || src.staged == nil {
		return
	}
	src.staged.status = status
	if status == ProposalStatusApplied {
		t := now
		src.staged.appliedAt = &t
	}
	src.staged.targets = nil
}

func (s *SyncService) runStagedSingleApplyJob(
	ctx context.Context,
	job *SyncJob,
	staged appsync.StagedTargetData,
	resolvedOverrides []appsync.ResolvedOverride,
	saveOverrides bool,
	jobClients *clients.Clients,
	lockProviders []string,
	procLock *procguard.Guard,
) {
	defer s.workersWG.Done()
	defer s.markWorkerExited(job.ID)
	defer s.unlockProviders(lockProviders)
	defer procLock.Release()

	if ctx.Err() != nil {
		return
	}

	s.markJobRunning(job.ID, SyncProgress{
		CurrentPhase: "initializing",
		LastUpdate:   s.nowTime(),
	})

	replay := appsync.BuildStagedReplay(staged, 0, resolvedOverrides, saveOverrides)

	result, err := appsync.RunTargetOrchestration(ctx, staged.Target, nil, appsync.TargetRunConfig{
		Config:        s.cfg,
		OwnerResolver: s.ownerResolver,
		Clients:       jobClients,
		Categorizer:   replay.Categorizer,
		Storage:       s.storage,
		Logger:        s.jobSyncLogger(job.Request.Verbose),
		Account:       job.Request.Account,
		DryRun:        false,
		Force:         staged.Force,
		Verbose:       job.Request.Verbose,
		CreateProvider: func(_ context.Context, _ targets.Target, _ string) (providers.OrderProvider, error) {
			return replay.Provider, nil
		},
		BeforeRun: func(_ providers.OrderProvider, _ string) {
			s.markJobRunning(job.ID, SyncProgress{
				CurrentPhase: "processing_orders",
				LastUpdate:   s.nowTime(),
			})
		},
		ConfigureOpts: func(opts *appsync.Options) {
			opts.OrderID = staged.OrderID
			opts.Reviewer = replay.Reviewer
			opts.ProgressCallback = func(update appsync.ProgressUpdate) {
				s.updateJobProgress(job.ID, update)
			}
		},
	})
	if err != nil {
		if ctx.Err() == context.Canceled {
			return
		}
		s.failJob(job.ID, err)
		return
	}

	s.completeJobWithStage(job.ID, result, nil, replay.AllEntriesApplied())
}

func (s *SyncService) runStagedMultiApplyJob(
	ctx context.Context,
	job *SyncJob,
	stagedTargets []appsync.StagedTargetData,
	resolvedOverrides []appsync.ResolvedOverride,
	saveOverrides bool,
	failFast bool,
	jobClients *clients.Clients,
	lockProviders []string,
	procLock *procguard.Guard,
) {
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

	syncLogger := s.jobSyncLogger(job.Request.Verbose)
	preflightFn := func(pctx context.Context) (appsync.PreflightSummary, error) {
		return appsync.MonarchPreflight(pctx, jobClients)
	}

	runnable := make([]targets.Target, len(stagedTargets))
	for i, st := range stagedTargets {
		t := st.Target
		t.Configured = true
		runnable[i] = t
	}

	var completedFetchedOrders int
	var currentTargetTotal int
	targetIndex := 0
	targetReplays := make([]appsync.StagedReplay, 0, len(stagedTargets))

	runTargetFn := func(tctx context.Context, target targets.Target, claims *appsync.TransactionClaims) (*appsync.Result, error) {
		idx := targetIndex
		targetIndex++
		st := stagedTargets[idx]
		replay := appsync.BuildStagedReplay(st, idx, resolvedOverrides, saveOverrides)
		targetReplays = append(targetReplays, replay)

		var targetProcessed, targetSkipped, targetErrored int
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

		return appsync.RunTargetOrchestration(tctx, st.Target, claims, appsync.TargetRunConfig{
			Config:        s.cfg,
			OwnerResolver: s.ownerResolver,
			Clients:       jobClients,
			Categorizer:   replay.Categorizer,
			Storage:       s.storage,
			Logger:        syncLogger,
			Account:       st.Target.SyncAccount(),
			DryRun:        false,
			Force:         st.Force,
			Verbose:       job.Request.Verbose,
			CreateProvider: func(_ context.Context, _ targets.Target, _ string) (providers.OrderProvider, error) {
				return replay.Provider, nil
			},
			BeforeRun: func(_ providers.OrderProvider, _ string) {
				s.mutateJob(job.ID, func(j *SyncJob) {
					j.Status = StatusRunning
					j.Progress.CurrentPhase = "processing_orders"
					j.Progress.CurrentTarget = target.DisplayName
					j.Progress.LastUpdate = s.nowTime()
				})
			},
			ConfigureOpts: func(opts *appsync.Options) {
				opts.OrderID = st.OrderID
				opts.Reviewer = replay.Reviewer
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
	}

	var amazonCookieFile, homeDepotCookieFile string
	if s.cfg != nil {
		amazonCookieFile = s.cfg.Providers.Amazon.CookieFile
		homeDepotCookieFile = s.cfg.Providers.HomeDepot.CookieFile
	}

	multiOpts := appsync.MultiRunOptions{
		DryRun:              false,
		Force:               job.Request.Force,
		Verbose:             job.Request.Verbose,
		FailFast:            failFast,
		CookieFile:          amazonCookieFile,
		HomeDepotCookieFile: homeDepotCookieFile,
		FixHintForError:     s.fixHintForError,
		OnPreflight: func(pf appsync.PreflightSummary) {
			s.mutateJob(job.ID, func(j *SyncJob) {
				j.MultiResult = &appsync.MultiRunResult{
					Preflight: pf,
					Targets:   make([]appsync.TargetRunResult, 0, len(runnable)),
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

	_, err := appsync.RunMulti(ctx, runnable, nil, preflightFn, runTargetFn, multiOpts)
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

	allApplied := len(targetReplays) == len(stagedTargets)
	for _, replay := range targetReplays {
		if !replay.AllEntriesApplied() {
			allApplied = false
			break
		}
	}
	s.completeMultiJobWithStage(job.ID, completedFetchedOrders, nil, allApplied)
}

func (s *SyncService) checkStagedOrdersUnprocessed(stagedTargets []appsync.StagedTargetData) error {
	if s.storage == nil {
		return nil
	}
	for _, st := range stagedTargets {
		if st.Force {
			continue
		}
		checked := make(map[string]bool)
		checkID := func(orderID string) error {
			if orderID == "" || checked[orderID] {
				return nil
			}
			checked[orderID] = true
			processed, err := s.storage.IsProcessed(orderID)
			if err != nil {
				return fmt.Errorf("check staged order %s status: %w", orderID, err)
			}
			if processed {
				return fmt.Errorf("%w: order %s was already processed since dry-run", ErrProposalStale, orderID)
			}
			return nil
		}
		for _, entry := range st.Entries {
			if strings.HasPrefix(entry.OrderID, "refund-group-") {
				continue
			}
			// Walmart inline/refund-only entries carry "#refund" at the review
			// gate, while SQLite processing_records keys them by parent order ID.
			if err := checkID(strings.TrimSuffix(entry.OrderID, "#refund")); err != nil {
				return err
			}
		}
		// Amazon refund-group entries persist each constituent return under
		// "amazon-refund:<RMAID>"; check every staged return individually.
		for _, rec := range st.AmazonReturns {
			if err := checkID(amazonprovider.NewRefundOrder(rec).GetID()); err != nil {
				return err
			}
		}
	}
	return nil
}

func uniqueStagedProviders(stagedTargets []appsync.StagedTargetData) []string {
	runnable := make([]targets.Target, len(stagedTargets))
	for i, st := range stagedTargets {
		t := st.Target
		t.Configured = true
		runnable[i] = t
	}
	return uniqueCanonicalProviders(runnable)
}
