package service

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	appsync "github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncService_StartSync_MissingProvider(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, nil, nil)

	_, err := svc.StartSync(nil, SyncRequest{
		Provider: "",
	})

	assert.ErrorIs(t, err, ErrInvalidSyncRequest)
	assert.Contains(t, err.Error(), "invalid provider")
}

func TestSyncService_StartSync_UnknownProvider(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, nil, map[string]ProviderFactory{
		"walmart": nil,
	})

	_, err := svc.StartSync(nil, SyncRequest{
		Provider: "unknown",
	})

	assert.ErrorIs(t, err, ErrInvalidSyncRequest)
	assert.Contains(t, err.Error(), "invalid provider")
}

func TestSyncService_GetSyncJob_NotFound(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, nil, nil)

	_, err := svc.GetSyncJob("non-existent")

	assert.ErrorIs(t, err, ErrJobNotFound)
	assert.Contains(t, err.Error(), "not found")
}

func TestSyncService_ListActiveSyncJobs_Empty(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, nil, nil)

	jobs := svc.ListActiveSyncJobs()

	assert.Empty(t, jobs)
}

func TestSyncService_ListAllSyncJobs_Empty(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, nil, nil)

	jobs := svc.ListAllSyncJobs()

	assert.Empty(t, jobs)
}

func TestSyncService_CancelSync_NotFound(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, nil, nil)

	err := svc.CancelSync("non-existent")

	assert.ErrorIs(t, err, ErrJobNotFound)
	assert.Contains(t, err.Error(), "not found")
}

func TestSyncStatus_String(t *testing.T) {
	assert.Equal(t, "pending", string(StatusPending))
	assert.Equal(t, "running", string(StatusRunning))
	assert.Equal(t, "completed", string(StatusCompleted))
	assert.Equal(t, "failed", string(StatusFailed))
	assert.Equal(t, "cancelled", string(StatusCancelled))
}

// Helper to create a test logger
func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

func TestSyncService_IsJobStale_NotFound(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, testLogger(), nil)

	isStale := svc.IsJobStale("non-existent", 30*time.Minute, 2*time.Hour)

	assert.False(t, isStale)
}

func TestSyncService_IsJobStale_CompletedJobNotStale(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, testLogger(), nil)

	// Manually add a completed job
	svc.jobsMutex.Lock()
	svc.jobs["completed-job"] = &SyncJob{
		ID:        "completed-job",
		Provider:  "walmart",
		Status:    StatusCompleted,
		StartedAt: time.Now().Add(-3 * time.Hour), // Old but completed
		Progress:  SyncProgress{LastUpdate: time.Now().Add(-2 * time.Hour)},
	}
	svc.jobsMutex.Unlock()

	// Completed jobs should never be considered stale
	isStale := svc.IsJobStale("completed-job", 30*time.Minute, 2*time.Hour)

	assert.False(t, isStale)
}

func TestSyncService_IsJobStale_RunningJob_StaleByProgress(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, testLogger(), nil)

	// Add a running job with old progress update
	svc.jobsMutex.Lock()
	svc.jobs["stale-job"] = &SyncJob{
		ID:        "stale-job",
		Provider:  "walmart",
		Status:    StatusRunning,
		StartedAt: time.Now().Add(-10 * time.Minute),                           // Started 10 min ago
		Progress:  SyncProgress{LastUpdate: time.Now().Add(-35 * time.Minute)}, // No update for 35 min
	}
	svc.jobsMutex.Unlock()

	// Should be stale because progress hasn't updated in 35 minutes (> 30 min threshold)
	isStale := svc.IsJobStale("stale-job", 30*time.Minute, 2*time.Hour)

	assert.True(t, isStale)
}

func TestSyncService_IsJobStale_RunningJob_StaleByDuration(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, testLogger(), nil)

	// Add a running job that's been running too long
	svc.jobsMutex.Lock()
	svc.jobs["long-job"] = &SyncJob{
		ID:        "long-job",
		Provider:  "walmart",
		Status:    StatusRunning,
		StartedAt: time.Now().Add(-3 * time.Hour),       // Started 3 hours ago
		Progress:  SyncProgress{LastUpdate: time.Now()}, // Recent progress
	}
	svc.jobsMutex.Unlock()

	// Should be stale because it's been running longer than 2 hours max
	isStale := svc.IsJobStale("long-job", 30*time.Minute, 2*time.Hour)

	assert.True(t, isStale)
}

func TestSyncService_IsJobStale_RunningJob_NotStale(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, testLogger(), nil)

	// Add a healthy running job
	svc.jobsMutex.Lock()
	svc.jobs["healthy-job"] = &SyncJob{
		ID:        "healthy-job",
		Provider:  "walmart",
		Status:    StatusRunning,
		StartedAt: time.Now().Add(-10 * time.Minute),                          // Started 10 min ago
		Progress:  SyncProgress{LastUpdate: time.Now().Add(-5 * time.Minute)}, // Updated 5 min ago
	}
	svc.jobsMutex.Unlock()

	// Should NOT be stale - running for short time, recently updated
	isStale := svc.IsJobStale("healthy-job", 30*time.Minute, 2*time.Hour)

	assert.False(t, isStale)
}

func TestSyncService_MarkStaleJobsAsFailed_MarksStaleJobs(t *testing.T) {
	svc, fetches := newBlockingSyncService()
	jobID, worker := startBlockedSync(t, svc, fetches)
	backdateJob(svc, jobID)

	// Mark stale jobs
	marked := svc.MarkStaleJobsAsFailed(30*time.Minute, 2*time.Hour)

	assert.Equal(t, 1, marked)

	// Verify job was marked as failed
	job, err := svc.GetSyncJob(jobID)
	require.NoError(t, err)
	assertStaleFailure(t, job)

	// Verify the worker's context was cancelled
	assert.ErrorIs(t, worker.ctx.Err(), context.Canceled)

	// A second pass must not mark the same job again
	assert.Equal(t, 0, svc.MarkStaleJobsAsFailed(30*time.Minute, 2*time.Hour))

	worker.finish <- context.Canceled
	waitForProviderUnlock(t, svc)
}

// A stale worker may still be writing to Monarch, so its provider stays locked
// until that worker exits, and its exit must release only its own lock.
func TestSyncService_MarkStaleJobsAsFailed_KeepsProviderLockedUntilWorkerExits(t *testing.T) {
	svc, fetches := newBlockingSyncService()
	staleID, staleWorker := startBlockedSync(t, svc, fetches)
	backdateJob(svc, staleID)
	require.Equal(t, 1, svc.MarkStaleJobsAsFailed(30*time.Minute, 2*time.Hour))

	_, err := svc.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: true})
	require.ErrorIs(t, err, ErrSyncAlreadyRunning, "replacement started while the stale worker was still running")
	assert.Contains(t, err.Error(), "sync already running for provider: walmart")

	// Once the stale worker exits, a replacement can start and holds the lock itself.
	staleWorker.finish <- context.Canceled
	waitForProviderUnlock(t, svc)
	_, replacement := startBlockedSync(t, svc, fetches)
	_, err = svc.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: true})
	require.Error(t, err, "replacement did not hold the provider lock")

	replacement.finish <- nil
	waitForProviderUnlock(t, svc)
}

// Unlocking twice is a fatal runtime error that kills the whole process, so on
// regression this test aborts the test binary instead of failing an assertion.
func TestSyncService_MarkStaleJobsAsFailed_WorkerExitDoesNotDoubleUnlock(t *testing.T) {
	svc, fetches := newBlockingSyncService()
	jobID, worker := startBlockedSync(t, svc, fetches)
	backdateJob(svc, jobID)
	require.Equal(t, 1, svc.MarkStaleJobsAsFailed(30*time.Minute, 2*time.Hour))

	// Give the worker time to exit before touching the lock from the test, which
	// could otherwise hide a second unlock.
	worker.finish <- context.Canceled
	time.Sleep(50 * time.Millisecond)
	waitForProviderUnlock(t, svc)
}

// A worker that outlives CancelSync or the stale check must not change the
// terminal state that was already reported.
func TestSyncService_LateWorkerUpdatesDoNotOverwriteTerminalStatus(t *testing.T) {
	terminate := map[string]func(*testing.T, *SyncService, string){
		"stale": func(t *testing.T, svc *SyncService, jobID string) {
			backdateJob(svc, jobID)
			require.Equal(t, 1, svc.MarkStaleJobsAsFailed(30*time.Minute, 2*time.Hour))
		},
		"cancelled": func(t *testing.T, svc *SyncService, jobID string) {
			require.NoError(t, svc.CancelSync(jobID))
		},
	}
	for name, end := range terminate {
		t.Run(name+"/worker completes successfully", func(t *testing.T) {
			svc, fetches := newBlockingSyncService()
			jobID, worker := startBlockedSync(t, svc, fetches)
			end(t, svc, jobID)
			want, err := svc.GetSyncJob(jobID)
			require.NoError(t, err)

			worker.finish <- nil
			waitForProviderUnlock(t, svc)

			got, err := svc.GetSyncJob(jobID)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})

		updates := map[string]func(*SyncService, string){
			"status": func(svc *SyncService, jobID string) {
				svc.updateJobStatus(jobID, StatusRunning, SyncProgress{CurrentPhase: "fetching_orders"})
			},
			"progress": func(svc *SyncService, jobID string) {
				svc.updateJobProgress(jobID, appsync.ProgressUpdate{Phase: "processing_orders", TotalOrders: 5})
			},
			"failure": func(svc *SyncService, jobID string) {
				svc.failJob(jobID, errors.New("late failure"))
			},
		}
		for updateName, update := range updates {
			t.Run(name+"/late "+updateName, func(t *testing.T) {
				svc, fetches := newBlockingSyncService()
				jobID, worker := startBlockedSync(t, svc, fetches)
				end(t, svc, jobID)
				want, err := svc.GetSyncJob(jobID)
				require.NoError(t, err)

				update(svc, jobID)

				got, err := svc.GetSyncJob(jobID)
				require.NoError(t, err)
				assert.Equal(t, want, got)

				worker.finish <- context.Canceled
				waitForProviderUnlock(t, svc)
			})
		}
	}
}

// blockedFetch is a sync worker parked inside FetchOrders. It ignores context
// cancellation, like a hung worker, until the test sends its result on finish.
type blockedFetch struct {
	ctx    context.Context
	finish chan error
}

type blockingProvider struct {
	providers.OrderProvider
	fetches chan blockedFetch
}

func (p *blockingProvider) Name() string        { return "walmart" }
func (p *blockingProvider) DisplayName() string { return "Walmart" }

func (p *blockingProvider) FetchOrders(ctx context.Context, _ providers.FetchOptions) (providers.FetchResult, error) {
	fetch := blockedFetch{ctx: ctx, finish: make(chan error, 1)}
	p.fetches <- fetch
	return providers.FetchResult{}, <-fetch.finish
}

func newBlockingSyncService() (*SyncService, chan blockedFetch) {
	fetches := make(chan blockedFetch, 2)
	svc := NewSyncService(&config.Config{}, nil, nil, testLogger(), map[string]ProviderFactory{
		"walmart": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			return &blockingProvider{fetches: fetches}, nil
		},
	})
	return svc, fetches
}

// startBlockedSync starts a sync and waits until its worker is inside FetchOrders.
func startBlockedSync(t *testing.T, svc *SyncService, fetches <-chan blockedFetch) (string, blockedFetch) {
	t.Helper()
	jobID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: true})
	require.NoError(t, err)
	select {
	case fetch := <-fetches:
		return jobID, fetch
	case <-time.After(5 * time.Second):
		t.Fatal("sync worker never reached FetchOrders")
		return "", blockedFetch{}
	}
}

func backdateJob(svc *SyncService, jobID string) {
	svc.jobsMutex.Lock()
	defer svc.jobsMutex.Unlock()
	svc.jobs[jobID].StartedAt = time.Now().Add(-3 * time.Hour)
	svc.jobs[jobID].Progress.LastUpdate = time.Now().Add(-35 * time.Minute)
}

func assertStaleFailure(t *testing.T, job *SyncJob) {
	t.Helper()
	assert.Equal(t, StatusFailed, job.Status)
	assert.Equal(t, "failed", job.Progress.CurrentPhase)
	assert.NotNil(t, job.CompletedAt)
	require.Error(t, job.Error)
	assert.Contains(t, job.Error.Error(), "stale")
}

// waitForProviderUnlock waits for the running worker to release the provider.
func waitForProviderUnlock(t *testing.T, svc *SyncService) {
	t.Helper()
	require.Eventually(t, func() bool {
		if !svc.tryLockProvider("walmart") {
			return false
		}
		svc.unlockProvider("walmart")
		return true
	}, 5*time.Second, 5*time.Millisecond)
}

func TestSyncService_MarkStaleJobsAsFailed_SkipsHealthyJobs(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, testLogger(), nil)

	// Add a healthy job
	svc.jobsMutex.Lock()
	svc.jobs["healthy-job"] = &SyncJob{
		ID:        "healthy-job",
		Provider:  "walmart",
		Status:    StatusRunning,
		StartedAt: time.Now().Add(-10 * time.Minute),
		Progress:  SyncProgress{LastUpdate: time.Now().Add(-5 * time.Minute)},
	}
	svc.jobsMutex.Unlock()

	// Try to mark stale jobs
	marked := svc.MarkStaleJobsAsFailed(30*time.Minute, 2*time.Hour)

	assert.Equal(t, 0, marked)

	// Verify job is still running
	job, err := svc.GetSyncJob("healthy-job")
	assert.NoError(t, err)
	assert.Equal(t, StatusRunning, job.Status)
}

func TestSyncService_MarkStaleJobsAsFailed_SkipsCompletedJobs(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, testLogger(), nil)

	// Add a completed job that would appear "stale" if we checked it
	completedTime := time.Now().Add(-1 * time.Hour)
	svc.jobsMutex.Lock()
	svc.jobs["completed-job"] = &SyncJob{
		ID:          "completed-job",
		Provider:    "walmart",
		Status:      StatusCompleted,
		StartedAt:   time.Now().Add(-3 * time.Hour),
		CompletedAt: &completedTime,
		Progress:    SyncProgress{LastUpdate: completedTime},
	}
	svc.jobsMutex.Unlock()

	// Try to mark stale jobs
	marked := svc.MarkStaleJobsAsFailed(30*time.Minute, 2*time.Hour)

	assert.Equal(t, 0, marked)

	// Verify job is still completed (not changed to failed)
	job, err := svc.GetSyncJob("completed-job")
	assert.NoError(t, err)
	assert.Equal(t, StatusCompleted, job.Status)
}

func TestSyncService_CleanupOldJobs_RemovesOldCompletedJobs(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, testLogger(), nil)

	// Add an old completed job
	oldTime := time.Now().Add(-25 * time.Hour)
	svc.jobsMutex.Lock()
	svc.jobs["old-job"] = &SyncJob{
		ID:          "old-job",
		Provider:    "walmart",
		Status:      StatusCompleted,
		CompletedAt: &oldTime,
	}
	svc.jobsMutex.Unlock()

	// Cleanup jobs older than 24 hours
	removed := svc.CleanupOldJobs(24 * time.Hour)

	assert.Equal(t, 1, removed)

	// Verify job was removed
	_, err := svc.GetSyncJob("old-job")
	assert.ErrorIs(t, err, ErrJobNotFound)
	assert.Contains(t, err.Error(), "not found")
}

func TestSyncService_CleanupOldJobs_KeepsRecentCompletedJobs(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, testLogger(), nil)

	// Add a recently completed job
	recentTime := time.Now().Add(-1 * time.Hour)
	svc.jobsMutex.Lock()
	svc.jobs["recent-job"] = &SyncJob{
		ID:          "recent-job",
		Provider:    "walmart",
		Status:      StatusCompleted,
		CompletedAt: &recentTime,
	}
	svc.jobsMutex.Unlock()

	// Cleanup jobs older than 24 hours
	removed := svc.CleanupOldJobs(24 * time.Hour)

	assert.Equal(t, 0, removed)

	// Verify job still exists
	_, err := svc.GetSyncJob("recent-job")
	assert.NoError(t, err)
}

func TestSyncService_CleanupOldJobs_KeepsRunningJobs(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, testLogger(), nil)

	// Add an old running job (shouldn't be removed by cleanup)
	svc.jobsMutex.Lock()
	svc.jobs["running-job"] = &SyncJob{
		ID:        "running-job",
		Provider:  "walmart",
		Status:    StatusRunning,
		StartedAt: time.Now().Add(-25 * time.Hour),
	}
	svc.jobsMutex.Unlock()

	// Cleanup old jobs
	removed := svc.CleanupOldJobs(24 * time.Hour)

	// Running jobs should NOT be removed
	assert.Equal(t, 0, removed)

	// Verify job still exists
	_, err := svc.GetSyncJob("running-job")
	assert.NoError(t, err)
}

// A stale or cancelled job whose worker is still running holds the provider
// lock, so its record must stay visible to explain why new syncs are rejected.
func TestSyncService_CleanupOldJobs_KeepsEndedJobUntilWorkerExits(t *testing.T) {
	ends := map[string]func(*testing.T, *SyncService, string){
		"stale": func(t *testing.T, svc *SyncService, jobID string) {
			backdateJob(svc, jobID)
			require.Equal(t, 1, svc.MarkStaleJobsAsFailed(30*time.Minute, 2*time.Hour))
		},
		"cancelled": func(t *testing.T, svc *SyncService, jobID string) {
			require.NoError(t, svc.CancelSync(jobID))
		},
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			svc, fetches := newBlockingSyncService()
			jobID, worker := startBlockedSync(t, svc, fetches)
			end(t, svc, jobID)

			oldTime := time.Now().Add(-25 * time.Hour)
			svc.jobsMutex.Lock()
			svc.jobs[jobID].CompletedAt = &oldTime
			svc.jobsMutex.Unlock()

			removed := svc.CleanupOldJobs(24 * time.Hour)
			_, err := svc.GetSyncJob(jobID)
			worker.finish <- context.Canceled

			assert.Equal(t, 0, removed)
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				return svc.CleanupOldJobs(24*time.Hour) == 1
			}, 5*time.Second, 5*time.Millisecond)
		})
	}
}

func TestSyncService_MultiAccountForwardingAndProviderLevelLock(t *testing.T) {
	t.Run("rejects account on single-account provider or invalid account characters", func(t *testing.T) {
		svc := NewSyncService(&config.Config{}, nil, nil, testLogger(), map[string]ProviderFactory{
			"costco": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				return nil, errors.New("unused")
			},
			"amazon": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				return nil, errors.New("unused")
			},
		})
		_, err := svc.StartSync(context.Background(), SyncRequest{
			Provider: "costco",
			Account:  "wife",
		})
		require.ErrorIs(t, err, ErrInvalidSyncRequest)
		assert.Contains(t, err.Error(), "does not support account selection")

		_, err = svc.StartSync(context.Background(), SyncRequest{
			Provider: "amazon",
			Account:  "../bad",
		})
		require.ErrorIs(t, err, ErrInvalidSyncRequest)
		assert.Contains(t, err.Error(), "invalid account name")
	})

	t.Run("forwards account to factory and locks across accounts of same provider", func(t *testing.T) {
		releaseFirst := make(chan struct{})
		factoryStarted := make(chan string, 2)
		var mu sync.Mutex
		var gotAccounts []string

		svc := NewSyncService(&config.Config{}, nil, nil, testLogger(), map[string]ProviderFactory{
			"amazon": func(_ context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
				mu.Lock()
				gotAccounts = append(gotAccounts, account)
				mu.Unlock()
				factoryStarted <- account
				if account == "personal" {
					<-releaseFirst
				}
				return nil, errors.New("stop after factory")
			},
		})

		jobID, err := svc.StartSync(context.Background(), SyncRequest{
			Provider: "amazon",
			Account:  "personal",
			DryRun:   true,
		})
		require.NoError(t, err)
		assert.Equal(t, "personal", <-factoryStarted)

		// While amazon:personal is running, amazon:wife must be blocked by the shared provider lock
		_, conflictErr := svc.StartSync(context.Background(), SyncRequest{
			Provider: "amazon",
			Account:  "wife",
			DryRun:   true,
		})
		require.ErrorIs(t, conflictErr, ErrSyncAlreadyRunning)
		assert.Contains(t, conflictErr.Error(), "sync already running for provider: amazon")

		job, err := svc.GetSyncJob(jobID)
		require.NoError(t, err)
		assert.Equal(t, "personal", job.Account)

		close(releaseFirst)
		var jobID2 string
		require.Eventually(t, func() bool {
			id, startErr := svc.StartSync(context.Background(), SyncRequest{
				Provider: "amazon",
				Account:  "wife",
				DryRun:   true,
			})
			if startErr != nil {
				return false
			}
			jobID2 = id
			return true
		}, time.Second, 10*time.Millisecond)

		assert.Equal(t, "wife", <-factoryStarted)
		require.Eventually(t, func() bool {
			j, _ := svc.GetSyncJob(jobID2)
			return j != nil && j.Status == StatusFailed
		}, time.Second, 10*time.Millisecond)

		mu.Lock()
		assert.Equal(t, []string{"personal", "wife"}, gotAccounts)
		mu.Unlock()
	})
}

func TestSyncService_CancelSync_SentinelErrorsAndNilLogger(t *testing.T) {
	started := make(chan struct{}, 1)
	svc := NewSyncService(&config.Config{}, nil, nil, nil, map[string]ProviderFactory{
		"walmart": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			started <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})

	require.ErrorIs(t, svc.CancelSync("missing-id"), ErrJobNotFound)

	jobID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: true})
	require.NoError(t, err)
	<-started

	require.NoError(t, svc.CancelSync(jobID))
	require.ErrorIs(t, svc.CancelSync(jobID), ErrJobNotCancellable)
	waitForProviderUnlock(t, svc)
}

func TestSyncService_StartSync_TrimsProviderWhitespace(t *testing.T) {
	done := make(chan struct{}, 1)
	svc := NewSyncService(&config.Config{}, nil, nil, testLogger(), map[string]ProviderFactory{
		"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			done <- struct{}{}
			return nil, errors.New("stop")
		},
	})

	jobID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "  walmart  ", DryRun: true})
	require.NoError(t, err)
	<-done

	job, err := svc.GetSyncJob(jobID)
	require.NoError(t, err)
	assert.Equal(t, "walmart", job.Provider)
	waitForProviderUnlock(t, svc)
}

func TestSyncService_CrossInstanceLiveLockExclusion(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "monarch_sync.db")
	cfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
	}

	startedA := make(chan struct{}, 1)
	releaseA := make(chan struct{})
	svcA := NewSyncService(cfg, nil, nil, testLogger(), map[string]ProviderFactory{
		"walmart": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			startedA <- struct{}{}
			select {
			case <-releaseA:
			case <-ctx.Done():
			}
			return nil, errors.New("stop A")
		},
	})

	startedB := make(chan string, 4)
	svcB := NewSyncService(cfg, nil, nil, testLogger(), map[string]ProviderFactory{
		"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			startedB <- "walmart"
			return nil, errors.New("stop B")
		},
		"costco": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			startedB <- "costco"
			return nil, errors.New("stop B")
		},
	})
	t.Cleanup(func() {
		select {
		case <-releaseA:
		default:
			close(releaseA)
		}
	})

	jobA, err := svcA.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: false})
	require.NoError(t, err)
	<-startedA

	// A separate SyncService targeting the same database must fail fast on live syncs.
	_, err = svcB.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: false})
	require.ErrorIs(t, err, ErrSyncAlreadyRunning)
	require.ErrorIs(t, err, procguard.ErrLocked)
	assert.Contains(t, err.Error(), "serve:walmart")

	_, err = svcB.StartSync(context.Background(), SyncRequest{Provider: "costco", DryRun: false})
	require.ErrorIs(t, err, ErrSyncAlreadyRunning)
	require.ErrorIs(t, err, procguard.ErrLocked)

	// Dry-run syncs must not be blocked by the live database lock.
	dryJob, err := svcB.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, "walmart", <-startedB)
	require.Eventually(t, func() bool {
		j, getErr := svcB.GetSyncJob(dryJob)
		return getErr == nil && j.Status == StatusFailed
	}, 2*time.Second, 10*time.Millisecond)
	waitForProviderUnlock(t, svcB)

	// Cancelling the active job releases the cross-process lock once its worker exits.
	require.NoError(t, svcA.CancelSync(jobA))
	waitForProviderUnlock(t, svcA)

	jobB, err := svcB.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: false})
	require.NoError(t, err)
	assert.Equal(t, "walmart", <-startedB)
	require.Eventually(t, func() bool {
		j, getErr := svcB.GetSyncJob(jobB)
		return getErr == nil && j.Status == StatusFailed
	}, 2*time.Second, 10*time.Millisecond)
	waitForProviderUnlock(t, svcB)
}

func TestSyncService_LiveLockMetadataWithAccountAndIOErrorReleasesProviderMutex(t *testing.T) {
	t.Run("records account in lock holder metadata", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "monarch_sync.db")
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		svc := NewSyncService(&config.Config{
			Storage: config.StorageConfig{DatabasePath: dbPath},
		}, nil, nil, testLogger(), map[string]ProviderFactory{
			"amazon": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				started <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil, errors.New("stop")
			},
		})
		t.Cleanup(func() { close(release) })

		jobID, err := svc.StartSync(context.Background(), SyncRequest{
			Provider: "amazon",
			Account:  "wife",
			DryRun:   false,
		})
		require.NoError(t, err)
		<-started

		_, lockErr := procguard.TryAcquire(dbPath, "sync")
		require.ErrorIs(t, lockErr, procguard.ErrLocked)
		var locked *procguard.LockedError
		require.ErrorAs(t, lockErr, &locked)
		assert.Equal(t, "serve:amazon:wife", locked.Holder.Operation)

		require.NoError(t, svc.CancelSync(jobID))
		require.Eventually(t, func() bool {
			g, err := procguard.TryAcquire(dbPath, "sync")
			if err != nil {
				return false
			}
			g.Release()
			return true
		}, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("lock open I/O failure unlocks provider mutex and does not masquerade as conflict", func(t *testing.T) {
		blocker := filepath.Join(t.TempDir(), "not-a-dir")
		require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))

		svc := NewSyncService(&config.Config{
			Storage: config.StorageConfig{DatabasePath: filepath.Join(blocker, "monarch_sync.db")},
		}, nil, nil, testLogger(), map[string]ProviderFactory{
			"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				return nil, errors.New("should not run")
			},
		})

		_, err := svc.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: false})
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrSyncAlreadyRunning))
		assert.Contains(t, err.Error(), "acquire sync lock")

		// Provider mutex must have been released on the error path.
		require.True(t, svc.tryLockProvider("walmart"))
		svc.unlockProvider("walmart")
	})
}

func TestSyncService_StartSync_ValidationAndNormalization(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	svc := NewSyncService(&config.Config{}, nil, nil, testLogger(), map[string]ProviderFactory{
		"walmart": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil, errors.New("stop")
		},
		"costco": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			return nil, errors.New("stop")
		},
	})
	t.Cleanup(func() { close(release) })

	for _, tc := range []struct {
		name string
		req  SyncRequest
	}{
		{"negative lookback_days", SyncRequest{Provider: "costco", LookbackDays: -1}},
		{"excessive lookback_days", SyncRequest{Provider: "costco", LookbackDays: 366}},
		{"negative max_orders", SyncRequest{Provider: "costco", MaxOrders: -5}},
		{"excessive max_orders", SyncRequest{Provider: "costco", MaxOrders: 1001}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.StartSync(context.Background(), tc.req)
			require.ErrorIs(t, err, ErrInvalidSyncRequest)
		})
	}

	t.Run("defaults LookbackDays=0 to 14 and normalizes provider case", func(t *testing.T) {
		jobID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "  Walmart  ", DryRun: true})
		require.NoError(t, err)
		<-started

		job, err := svc.GetSyncJob(jobID)
		require.NoError(t, err)
		assert.Equal(t, "walmart", job.Provider)
		assert.Equal(t, 14, job.Request.LookbackDays)
		assert.Equal(t, 0, job.Request.MaxOrders)

		_, err = svc.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: true})
		require.ErrorIs(t, err, ErrSyncAlreadyRunning)
	})

	t.Run("accepts inclusive upper bounds lookback_days=365 and max_orders=1000", func(t *testing.T) {
		jobID, err := svc.StartSync(context.Background(), SyncRequest{
			Provider:     "costco",
			DryRun:       true,
			LookbackDays: 365,
			MaxOrders:    1000,
		})
		require.NoError(t, err)
		job, err := svc.GetSyncJob(jobID)
		require.NoError(t, err)
		assert.Equal(t, 365, job.Request.LookbackDays)
		assert.Equal(t, 1000, job.Request.MaxOrders)
		require.Eventually(t, func() bool {
			j, getErr := svc.GetSyncJob(jobID)
			return getErr == nil && j.Status == StatusFailed
		}, time.Second, 10*time.Millisecond)
	})
}

func TestSyncService_NilLoggerAndIdempotentCleanup(t *testing.T) {
	t.Run("NewSyncService with nil logger does not panic in cleanup or stale checks", func(t *testing.T) {
		svc := NewSyncService(nil, nil, nil, nil, nil)
		now := time.Now()
		oldCompleted := now.Add(-48 * time.Hour)

		svc.jobsMutex.Lock()
		svc.jobs["old-completed"] = &SyncJob{
			ID:          "old-completed",
			Provider:    "walmart",
			Status:      StatusCompleted,
			StartedAt:   oldCompleted,
			CompletedAt: &oldCompleted,
			Progress:    SyncProgress{LastUpdate: oldCompleted},
		}
		svc.jobs["stale-running"] = &SyncJob{
			ID:        "stale-running",
			Provider:  "costco",
			Status:    StatusRunning,
			StartedAt: now.Add(-3 * time.Hour),
			Progress:  SyncProgress{LastUpdate: now.Add(-2 * time.Hour)},
		}
		svc.jobsMutex.Unlock()

		assert.Equal(t, 1, svc.CleanupOldJobs(24*time.Hour))
		assert.Equal(t, 1, svc.MarkStaleJobsAsFailed(30*time.Minute, 2*time.Hour))

		// Start and double-stop must not panic with nil logger; second Start is a no-op.
		svc.StartBackgroundCleanup(5 * time.Millisecond)
		firstStop := svc.cleanupStop
		firstDone := svc.cleanupDone
		require.NotNil(t, firstStop)
		svc.StartBackgroundCleanup(5 * time.Millisecond)
		assert.Equal(t, firstStop, svc.cleanupStop, "second StartBackgroundCleanup must keep existing stop channel")
		assert.Equal(t, firstDone, svc.cleanupDone, "second StartBackgroundCleanup must keep existing done channel")
		svc.StopBackgroundCleanup()
		svc.StopBackgroundCleanup() // idempotent
	})

	t.Run("zero-value SyncService is nil-safe for cleanup and stale checks", func(t *testing.T) {
		svc := &SyncService{}

		// Stop before Start is a safe no-op.
		svc.StopBackgroundCleanup()
		// Non-positive interval is a safe no-op.
		svc.StartBackgroundCleanup(0)
		svc.StartBackgroundCleanup(-time.Second)

		assert.Equal(t, 0, svc.CleanupOldJobs(time.Hour))
		assert.Equal(t, 0, svc.MarkStaleJobsAsFailed(time.Minute, time.Hour))

		svc.StartBackgroundCleanup(5 * time.Millisecond)
		svc.StopBackgroundCleanup()
		svc.StopBackgroundCleanup()
	})
}

func TestSyncService_DefaultAccountResolution(t *testing.T) {
	t.Run("amazon without AccountName preserves empty account", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "monarch_sync.db")
		gotAccount := make(chan string, 1)
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		svc := NewSyncService(&config.Config{
			Storage: config.StorageConfig{DatabasePath: dbPath},
		}, nil, nil, nil, map[string]ProviderFactory{
			"amazon": func(ctx context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
				gotAccount <- account
				started <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil, errors.New("stop")
			},
		})
		t.Cleanup(func() { close(release) })

		jobID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "amazon", DryRun: false})
		require.NoError(t, err)
		<-started

		assert.Equal(t, "", <-gotAccount)
		job, err := svc.GetSyncJob(jobID)
		require.NoError(t, err)
		assert.Equal(t, "", job.Account)
		assert.Equal(t, "", job.Request.Account)

		_, lockErr := procguard.TryAcquire(dbPath, "sync")
		require.ErrorIs(t, lockErr, procguard.ErrLocked)
		var locked *procguard.LockedError
		require.ErrorAs(t, lockErr, &locked)
		assert.Equal(t, "serve:amazon", locked.Holder.Operation)

		require.NoError(t, svc.CancelSync(jobID))
		require.Eventually(t, func() bool {
			return len(svc.ListActiveSyncJobs()) == 0
		}, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("amazon with configured AccountName resolves configured account everywhere", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "monarch_sync.db")
		gotAccount := make(chan string, 1)
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		cfg := &config.Config{
			Storage: config.StorageConfig{DatabasePath: dbPath},
		}
		cfg.Providers.Amazon.AccountName = "wife"

		svc := NewSyncService(cfg, nil, nil, nil, map[string]ProviderFactory{
			"amazon": func(ctx context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
				gotAccount <- account
				started <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil, errors.New("stop")
			},
		})
		t.Cleanup(func() { close(release) })

		jobID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "amazon", DryRun: false})
		require.NoError(t, err)
		<-started

		assert.Equal(t, "wife", <-gotAccount)
		job, err := svc.GetSyncJob(jobID)
		require.NoError(t, err)
		assert.Equal(t, "wife", job.Account)
		assert.Equal(t, "wife", job.Request.Account)

		_, lockErr := procguard.TryAcquire(dbPath, "sync")
		require.ErrorIs(t, lockErr, procguard.ErrLocked)
		var locked *procguard.LockedError
		require.ErrorAs(t, lockErr, &locked)
		assert.Equal(t, "serve:amazon:wife", locked.Holder.Operation)

		require.NoError(t, svc.CancelSync(jobID))
		require.Eventually(t, func() bool {
			return len(svc.ListActiveSyncJobs()) == 0
		}, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("target without AccountName resolves to default everywhere", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "monarch_sync.db")
		gotAccount := make(chan string, 1)
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		svc := NewSyncService(&config.Config{
			Storage: config.StorageConfig{DatabasePath: dbPath},
		}, nil, nil, nil, map[string]ProviderFactory{
			"target": func(ctx context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
				gotAccount <- account
				started <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil, errors.New("stop")
			},
		})
		t.Cleanup(func() { close(release) })

		jobID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "target", DryRun: false})
		require.NoError(t, err)
		<-started

		assert.Equal(t, "default", <-gotAccount)
		job, err := svc.GetSyncJob(jobID)
		require.NoError(t, err)
		assert.Equal(t, "default", job.Account)
		assert.Equal(t, "default", job.Request.Account)

		_, lockErr := procguard.TryAcquire(dbPath, "sync")
		require.ErrorIs(t, lockErr, procguard.ErrLocked)
		var locked *procguard.LockedError
		require.ErrorAs(t, lockErr, &locked)
		assert.Equal(t, "serve:target:default", locked.Holder.Operation)

		require.NoError(t, svc.CancelSync(jobID))
		require.Eventually(t, func() bool {
			return len(svc.ListActiveSyncJobs()) == 0
		}, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("target with configured AccountName resolves configured account", func(t *testing.T) {
		gotAccount := make(chan string, 1)
		cfg := &config.Config{}
		cfg.Providers.Target.AccountName = "wife"
		svc := NewSyncService(cfg, nil, nil, nil, map[string]ProviderFactory{
			"target": func(_ context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
				gotAccount <- account
				return nil, errors.New("stop")
			},
		})

		jobID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "target", DryRun: true})
		require.NoError(t, err)
		assert.Equal(t, "wife", <-gotAccount)

		job, err := svc.GetSyncJob(jobID)
		require.NoError(t, err)
		assert.Equal(t, "wife", job.Account)

		require.Eventually(t, func() bool {
			return len(svc.ListActiveSyncJobs()) == 0
		}, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("invalid configured AccountName fails fast with ErrInvalidSyncRequest", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Providers.Amazon.AccountName = "../bad"
		svc := NewSyncService(cfg, nil, nil, nil, map[string]ProviderFactory{
			"amazon": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				t.Fatal("factory must not be called for invalid configured account")
				return nil, nil
			},
		})

		_, err := svc.StartSync(context.Background(), SyncRequest{Provider: "amazon", DryRun: true})
		require.ErrorIs(t, err, ErrInvalidSyncRequest)
		assert.Contains(t, err.Error(), "invalid account name")
	})
}

func TestSyncService_Shutdown(t *testing.T) {
	t.Run("drains active worker, releases procguard, is idempotent, and rejects new jobs", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "monarch_sync.db")
		started := make(chan struct{}, 1)
		unwound := make(chan struct{}, 1)

		svc := NewSyncService(&config.Config{
			Storage: config.StorageConfig{DatabasePath: dbPath},
		}, nil, nil, nil, map[string]ProviderFactory{
			"walmart": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				started <- struct{}{}
				<-ctx.Done()
				time.Sleep(25 * time.Millisecond)
				close(unwound)
				return nil, ctx.Err()
			},
		})
		svc.StartBackgroundCleanup(10 * time.Millisecond)

		jobID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: false})
		require.NoError(t, err)
		<-started

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))

		select {
		case <-unwound:
		default:
			t.Fatal("Shutdown returned before worker finished unwinding")
		}

		job, err := svc.GetSyncJob(jobID)
		require.NoError(t, err)
		assert.Equal(t, StatusCancelled, job.Status)

		g, err := procguard.TryAcquire(dbPath, "sync")
		require.NoError(t, err)
		g.Release()

		// Idempotent second call (including nil context).
		require.NoError(t, svc.Shutdown(nil)) //nolint:staticcheck // intentionally testing nil context guard

		_, err = svc.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: true})
		require.ErrorIs(t, err, ErrServiceShuttingDown)

		// StartBackgroundCleanup after Shutdown must be a no-op without spawning a goroutine.
		svc.StartBackgroundCleanup(5 * time.Millisecond)
		svc.cleanupMu.Lock()
		assert.Nil(t, svc.cleanupStop)
		assert.Nil(t, svc.cleanupDone)
		svc.cleanupMu.Unlock()
	})

	t.Run("returns context.DeadlineExceeded when worker ignores cancellation", func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })

		svc := NewSyncService(&config.Config{}, nil, nil, nil, map[string]ProviderFactory{
			"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				started <- struct{}{}
				<-release
				return nil, errors.New("released")
			},
		})

		_, err := svc.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: true})
		require.NoError(t, err)
		<-started

		shortCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		err = svc.Shutdown(shortCtx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("pending job cancelled before worker enters factory skips factory", func(t *testing.T) {
		factoryCalled := false
		svc := NewSyncService(&config.Config{}, nil, nil, nil, map[string]ProviderFactory{
			"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				factoryCalled = true
				return nil, errors.New("should not run")
			},
		})

		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		job := &SyncJob{
			ID:            "pending-1",
			Provider:      "walmart",
			Status:        StatusPending,
			Request:       SyncRequest{Provider: "walmart", DryRun: true},
			cancelFunc:    cancel,
			workerRunning: true,
		}
		require.True(t, svc.tryLockProvider("walmart"))
		svc.jobsMutex.Lock()
		svc.jobs[job.ID] = job
		svc.workersWG.Add(1)
		svc.jobsMutex.Unlock()

		// Simulate Shutdown cancelling the pending job before runSyncJob runs.
		require.NoError(t, svc.CancelSync(job.ID))
		svc.runSyncJob(cancelledCtx, job, nil)

		assert.False(t, factoryCalled)
		got, err := svc.GetSyncJob(job.ID)
		require.NoError(t, err)
		assert.Equal(t, StatusCancelled, got.Status)
	})

	t.Run("rejects same provider with ErrServiceShuttingDown while worker is draining", func(t *testing.T) {
		started := make(chan struct{}, 1)
		sawCancel := make(chan struct{}, 1)
		release := make(chan struct{})

		svc := NewSyncService(&config.Config{}, nil, nil, nil, map[string]ProviderFactory{
			"walmart": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				started <- struct{}{}
				<-ctx.Done()
				close(sawCancel)
				<-release
				return nil, ctx.Err()
			},
		})

		_, err := svc.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: true})
		require.NoError(t, err)
		<-started

		shutdownDone := make(chan error, 1)
		go func() {
			shutdownDone <- svc.Shutdown(context.Background())
		}()

		<-sawCancel
		// Provider lock is still held by the unwinding worker, but Shutdown has
		// already started so StartSync must return ErrServiceShuttingDown, not ErrSyncAlreadyRunning.
		_, err = svc.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: true})
		require.ErrorIs(t, err, ErrServiceShuttingDown)

		// StartBackgroundCleanup after Shutdown must be a no-op without spawning a goroutine.
		svc.StartBackgroundCleanup(5 * time.Millisecond)
		svc.cleanupMu.Lock()
		assert.Nil(t, svc.cleanupStop)
		assert.Nil(t, svc.cleanupDone)
		svc.cleanupMu.Unlock()

		close(release)
		require.NoError(t, <-shutdownDone)
	})

	t.Run("concurrent StartSync racing with Shutdown has no races or leaked locks", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "monarch_sync.db")
		started := make(chan struct{})
		var startOnce sync.Once
		svc := NewSyncService(&config.Config{
			Storage: config.StorageConfig{DatabasePath: dbPath},
		}, nil, nil, nil, map[string]ProviderFactory{
			"walmart": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				startOnce.Do(func() { close(started) })
				<-ctx.Done()
				return nil, ctx.Err()
			},
			"costco": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				startOnce.Do(func() { close(started) })
				<-ctx.Done()
				return nil, ctx.Err()
			},
		})

		var wg sync.WaitGroup
		for i := range 10 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				prov := "walmart"
				if idx%2 == 1 {
					prov = "costco"
				}
				_, err := svc.StartSync(context.Background(), SyncRequest{Provider: prov, DryRun: false})
				if err != nil {
					assert.True(t, errors.Is(err, ErrSyncAlreadyRunning) || errors.Is(err, ErrServiceShuttingDown), "unexpected err: %v", err)
				}
			}(i)
		}

		<-started
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
		wg.Wait()

		g, err := procguard.TryAcquire(dbPath, "sync")
		require.NoError(t, err)
		g.Release()
	})
}

func TestSyncService_DeterministicJobOrdering(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, nil, nil)
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	svc.jobsMutex.Lock()
	svc.jobs["job-b"] = &SyncJob{ID: "job-b", Provider: "walmart", Status: StatusRunning, StartedAt: base}
	svc.jobs["job-a"] = &SyncJob{ID: "job-a", Provider: "costco", Status: StatusPending, StartedAt: base}
	svc.jobs["job-newest"] = &SyncJob{ID: "job-newest", Provider: "amazon", Status: StatusRunning, StartedAt: base.Add(time.Minute)}
	svc.jobs["job-oldest-done"] = &SyncJob{ID: "job-oldest-done", Provider: "target", Status: StatusCompleted, StartedAt: base.Add(-time.Minute)}
	svc.jobsMutex.Unlock()

	for range 20 {
		all := svc.ListAllSyncJobs()
		require.Len(t, all, 4)
		assert.Equal(t, []string{"job-newest", "job-a", "job-b", "job-oldest-done"}, []string{
			all[0].ID, all[1].ID, all[2].ID, all[3].ID,
		})

		active := svc.ListActiveSyncJobs()
		require.Len(t, active, 3)
		assert.Equal(t, []string{"job-newest", "job-a", "job-b"}, []string{
			active[0].ID, active[1].ID, active[2].ID,
		})
	}
}
