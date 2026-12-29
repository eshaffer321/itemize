package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	appsync "github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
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
				svc.markJobRunning(jobID, SyncProgress{CurrentPhase: "fetching_orders"})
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

// waitForProviderUnlock waits for the running worker to release the walmart provider.
func waitForProviderUnlock(t *testing.T, svc *SyncService) {
	t.Helper()
	waitForNamedProviderUnlock(t, svc, "walmart")
}

// waitForNamedProviderUnlock waits for the running worker to release provider.
func waitForNamedProviderUnlock(t *testing.T, svc *SyncService, provider string) {
	t.Helper()
	require.Eventually(t, func() bool {
		if !svc.tryLockProvider(provider) {
			return false
		}
		svc.unlockProvider(provider)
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
			"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				return nil, errors.New("unused")
			},
			"costco": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				return nil, errors.New("unused")
			},
			"amazon": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				return nil, errors.New("unused")
			},
		})
		_, err := svc.StartSync(context.Background(), SyncRequest{
			Provider: "walmart",
			Account:  "wife",
		})
		require.ErrorIs(t, err, ErrInvalidSyncRequest)
		assert.Contains(t, err.Error(), "does not support account selection")

		_, err = svc.StartSync(context.Background(), SyncRequest{
			Provider: "costco",
			Account:  "../evil",
		})
		require.ErrorIs(t, err, ErrInvalidSyncRequest)
		assert.Contains(t, err.Error(), "invalid account name")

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
		svc.runSyncJob(cancelledCtx, job, nil, nil)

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

type serviceTestRoundTripFunc func(*http.Request) (*http.Response, error)

func (f serviceTestRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func newServiceTestMonarchClient(t *testing.T, txns []map[string]any) *monarch.Client {
	t.Helper()
	httpClient := &http.Client{
		Transport: serviceTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			bodyBytes, _ := io.ReadAll(r.Body)
			body := string(bodyBytes)

			var payload map[string]any
			if strings.Contains(body, "categories") && !strings.Contains(body, "allTransactions") {
				payload = map[string]any{
					"data": map[string]any{
						"categories": []map[string]any{
							{
								"id":         "cat-cached",
								"name":       "Cached Category",
								"isDisabled": false,
								"group":      map[string]any{"id": "grp-exp", "name": "Living", "type": "expense"},
							},
							{
								"id":         "cat-llm",
								"name":       "Groceries",
								"isDisabled": false,
								"group":      map[string]any{"id": "grp-exp", "name": "Living", "type": "expense"},
							},
						},
					},
				}
			} else {
				payload = map[string]any{
					"data": map[string]any{
						"allTransactions": map[string]any{
							"totalCount": len(txns),
							"results":    txns,
						},
					},
				}
			}

			raw, err := json.Marshal(payload)
			if err != nil {
				return nil, err
			}
			hdr := make(http.Header)
			hdr.Set("Content-Type", "application/json")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}, nil
		}),
	}
	mClient, err := monarch.NewClient(&monarch.ClientOptions{
		BaseURL:    "https://monarch.test",
		HTTPClient: httpClient,
		Cookie:     "session_id=test",
	})
	require.NoError(t, err)
	return mClient
}

type syncTestItem struct {
	name  string
	price float64
}

func (i syncTestItem) GetName() string       { return i.name }
func (i syncTestItem) GetPrice() float64     { return i.price }
func (i syncTestItem) GetQuantity() float64  { return 1 }
func (i syncTestItem) GetUnitPrice() float64 { return i.price }
func (i syncTestItem) GetSKU() string        { return "" }
func (i syncTestItem) GetCategory() string   { return "" }

type syncTestOrder struct {
	id           string
	date         time.Time
	total        float64
	providerName string
	items        []providers.OrderItem
}

func (o syncTestOrder) GetID() string                   { return o.id }
func (o syncTestOrder) GetDate() time.Time              { return o.date }
func (o syncTestOrder) GetTotal() float64               { return o.total }
func (o syncTestOrder) GetSubtotal() float64            { return o.total }
func (o syncTestOrder) GetTax() float64                 { return 0 }
func (o syncTestOrder) GetTip() float64                 { return 0 }
func (o syncTestOrder) GetFees() float64                { return 0 }
func (o syncTestOrder) GetItems() []providers.OrderItem { return o.items }
func (o syncTestOrder) GetProviderName() string         { return o.providerName }
func (o syncTestOrder) GetRawData() interface{}         { return nil }

type syncTestProvider struct {
	name        string
	displayName string
	orders      []providers.Order
	onFetch     func(ctx context.Context)
}

func (p *syncTestProvider) Name() string        { return p.name }
func (p *syncTestProvider) DisplayName() string { return p.displayName }
func (p *syncTestProvider) FetchOrders(ctx context.Context, _ providers.FetchOptions) (providers.FetchResult, error) {
	if p.onFetch != nil {
		p.onFetch(ctx)
	}
	return providers.FetchResult{Orders: p.orders}, nil
}
func (p *syncTestProvider) GetOrderDetails(_ context.Context, _ string) (providers.Order, error) {
	return nil, nil
}
func (p *syncTestProvider) HealthCheck(context.Context) error { return nil }

type concurrentClassifyBackend struct {
	mu       sync.Mutex
	seenBy   []string
	onBefore func(items []categorizer.Item)
}

func (b *concurrentClassifyBackend) Info() categorizer.BackendInfo {
	return categorizer.BackendInfo{Provider: "stub", Model: "stub-llm"}
}

func (b *concurrentClassifyBackend) Classify(_ context.Context, req categorizer.ClassifyRequest) (*categorizer.ClassifyResponse, error) {
	if b.onBefore != nil {
		b.onBefore(req.Items)
	}
	b.mu.Lock()
	for _, it := range req.Items {
		b.seenBy = append(b.seenBy, it.Name)
	}
	b.mu.Unlock()

	decisions := make([]categorizer.ItemDecision, len(req.Items))
	for i := range req.Items {
		decisions[i] = categorizer.ItemDecision{
			CategoryID:   "cat-llm",
			CategoryName: "Groceries",
			Confidence:   0.90,
			Source:       categorizer.SourceLLM,
		}
	}
	return &categorizer.ClassifyResponse{Model: "stub-llm", Decisions: decisions}, nil
}

func (b *concurrentClassifyBackend) HealthCheck(context.Context) error { return nil }

func TestSyncService_NoCacheConcurrentWithCachedJob(t *testing.T) {
	testenv.Isolate(t)
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "sync_nocache.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Pre-populate SQLite category_cache with Organic Milk -> Cached Category.
	require.NoError(t, store.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey:     "organic milk",
		ItemName:     "Organic Milk",
		CategoryID:   "cat-cached",
		CategoryName: "Cached Category",
		Source:       storage.CacheSourceUser,
	}))

	orderDate := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	mClient := newServiceTestMonarchClient(t, []map[string]any{
		{
			"id":       "tx-costco-1",
			"amount":   -15.00,
			"date":     "2026-12-12",
			"merchant": map[string]any{"id": "m-costco", "name": "Costco"},
		},
		{
			"id":       "tx-hd-1",
			"amount":   -20.00,
			"date":     "2026-12-12",
			"merchant": map[string]any{"id": "m-hd", "name": "Home Depot"},
		},
	})

	// Synchronize both jobs inside Classify so no_cache=true and no_cache=false
	// execute concurrently under -race against the same SyncService.
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseAll)
	backend := &concurrentClassifyBackend{
		onBefore: func(_ []categorizer.Item) {
			arrived <- struct{}{}
			<-release
		},
	}

	storageCache := clients.NewStorageCache(store, testLogger())
	sharedClients := &clients.Clients{
		Monarch:         mClient,
		Categorizer:     categorizer.NewCategorizerWithBackend(backend, storageCache),
		ReviewThreshold: 0.75,
	}

	costcoOrders := []providers.Order{
		syncTestOrder{
			id:           "CST-NOCACHE-1",
			date:         orderDate,
			total:        15.00,
			providerName: "Costco",
			items: []providers.OrderItem{
				syncTestItem{name: "Organic Milk", price: 6.00},
				syncTestItem{name: "Fresh Bananas", price: 9.00},
			},
		},
	}
	hdOrders := []providers.Order{
		syncTestOrder{
			id:           "HD-CACHED-1",
			date:         orderDate,
			total:        20.00,
			providerName: "Home Depot",
			items: []providers.OrderItem{
				syncTestItem{name: "Organic Milk", price: 6.00},
				syncTestItem{name: "Paper Towels", price: 14.00},
			},
		},
	}

	svc := NewSyncService(&config.Config{}, sharedClients, store, testLogger(), map[string]ProviderFactory{
		"costco": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			return &syncTestProvider{name: "costco", displayName: "Costco", orders: costcoOrders}, nil
		},
		"homedepot": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			return &syncTestProvider{name: "homedepot", displayName: "Home Depot", orders: hdOrders}, nil
		},
	})
	// Registered after store.Close() so LIFO cleanup unblocks and drains all
	// background workers before closing SQLite even on early assertion failure.
	t.Cleanup(func() {
		releaseAll()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, svc.Shutdown(ctx))
	})

	noCacheJobID, err := svc.StartSync(context.Background(), SyncRequest{
		Provider:     "costco",
		DryRun:       true,
		NoCache:      true,
		LookbackDays: 14,
	})
	require.NoError(t, err)

	cachedJobID, err := svc.StartSync(context.Background(), SyncRequest{
		Provider:     "homedepot",
		DryRun:       true,
		NoCache:      false,
		LookbackDays: 14,
	})
	require.NoError(t, err)

	// Wait until both concurrent workers have reached Classify, then release together.
	for i := range 2 {
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			releaseAll()
			j1, _ := svc.GetSyncJob(noCacheJobID)
			j2, _ := svc.GetSyncJob(cachedJobID)
			t.Fatalf("timed out waiting for concurrent worker %d to reach Classify (noCache=%+v, cached=%+v)", i+1, j1, j2)
		}
	}
	releaseAll()

	waitDone := func(jobID string) *SyncJob {
		var job *SyncJob
		require.Eventually(t, func() bool {
			j, getErr := svc.GetSyncJob(jobID)
			if getErr != nil {
				return false
			}
			job = j
			return j.Status == StatusCompleted || j.Status == StatusFailed
		}, 5*time.Second, 10*time.Millisecond)
		require.Equal(t, StatusCompleted, job.Status, "job %s error=%v", jobID, job.Error)
		return job
	}

	noCacheJob := waitDone(noCacheJobID)
	cachedJob := waitDone(cachedJobID)

	// 1. no_cache=true job bypassed SQLite cache for Organic Milk (2 LLM items, 0 cache hits).
	require.NotNil(t, noCacheJob.Result)
	assert.Equal(t, 1, noCacheJob.Result.ProcessedCount)
	assert.Equal(t, 0, noCacheJob.Result.Sources.Cache)
	assert.Equal(t, 2, noCacheJob.Result.Sources.LLM)
	assert.Positive(t, noCacheJob.Result.RunID)

	// 2. no_cache=false job read Organic Milk from SQLite cache (1 cache hit, 1 LLM item).
	require.NotNil(t, cachedJob.Result)
	assert.Equal(t, 1, cachedJob.Result.ProcessedCount)
	assert.Equal(t, 1, cachedJob.Result.Sources.Cache)
	assert.Equal(t, 1, cachedJob.Result.Sources.LLM)
	assert.Positive(t, cachedJob.Result.RunID)

	// 3. Verify SQLite category_cache state:
	//    - Fresh Bananas (from no_cache=true) was NOT persisted.
	//    - Paper Towels (from no_cache=false) WAS persisted.
	//    - Organic Milk hit_count incremented exactly once (only from homedepot).
	bananas, err := store.PeekCachedCategory("fresh bananas")
	require.NoError(t, err)
	assert.Nil(t, bananas, "no_cache=true must not write new items to SQLite category_cache")

	towels, err := store.PeekCachedCategory("paper towels")
	require.NoError(t, err)
	require.NotNil(t, towels, "no_cache=false must persist LLM categorization to SQLite category_cache")
	assert.Equal(t, "cat-llm", towels.CategoryID)

	milk, err := store.PeekCachedCategory("organic milk")
	require.NoError(t, err)
	require.NotNil(t, milk)
	assert.Equal(t, 1, milk.HitCount, "only the cached job should increment SQLite hit_count")

	// 4. Shared clients remain unmutated: a subsequent no_cache=false run on costco hits SQLite cache.
	// Retry only ErrSyncAlreadyRunning with a bounded wait because completeJob sets StatusCompleted
	// before runSyncJob's deferred unlockProvider executes.
	backend.onBefore = nil
	var followUpID string
	require.Eventually(t, func() bool {
		id, startErr := svc.StartSync(context.Background(), SyncRequest{
			Provider:     "costco",
			DryRun:       true,
			NoCache:      false,
			LookbackDays: 14,
		})
		if errors.Is(startErr, ErrSyncAlreadyRunning) {
			return false
		}
		require.NoError(t, startErr)
		followUpID = id
		return true
	}, 2*time.Second, 10*time.Millisecond)
	followUp := waitDone(followUpID)
	require.NotNil(t, followUp.Result)
	assert.Equal(t, 1, followUp.Result.Sources.Cache, "shared s.clients must retain persistent SQLite cache")
	assert.Equal(t, 1, followUp.Result.Sources.LLM)
}

func TestUniqueCanonicalProviders(t *testing.T) {
	got := uniqueCanonicalProviders([]targets.Target{
		{Provider: "amazon", Account: "wife", Configured: true},
		{Provider: "Walmart", Configured: true},
		{Provider: "amazon", Account: "personal", Configured: true},
		{Provider: "costco", Configured: true},
		{Provider: "homedepot", Configured: true},
		{Provider: "target", Account: "default", Configured: true},
		{Provider: "target", Account: "wife", Configured: true},
		{Provider: "zebra", Configured: true},
		{Provider: "alpha", Configured: true},
		{Provider: "unconfigured", Configured: false},
		{Provider: "  ", Configured: true},
	})
	assert.Equal(t, []string{"costco", "walmart", "amazon", "target", "homedepot", "alpha", "zebra"}, got)

	assert.Empty(t, uniqueCanonicalProviders([]targets.Target{
		{Provider: "walmart", Explicit: true, Configured: false},
	}))
}

func TestSyncService_TryLockProviders_AtomicRollback(t *testing.T) {
	svc := NewSyncService(nil, nil, nil, nil, nil)

	// Hold walmart ahead of time.
	require.True(t, svc.tryLockProvider("walmart"))
	defer svc.unlockProvider("walmart")

	// Multi-lock [costco, walmart, amazon] must fail on walmart and immediately roll back costco.
	conflict, ok := svc.tryLockProviders([]string{"costco", "walmart", "amazon"})
	assert.False(t, ok)
	assert.Equal(t, "walmart", conflict)

	// costco and amazon must both be unlocked right away.
	require.True(t, svc.tryLockProvider("costco"), "costco must be rolled back on conflict")
	svc.unlockProvider("costco")
	require.True(t, svc.tryLockProvider("amazon"), "amazon must not remain locked on conflict")
	svc.unlockProvider("amazon")

	// Multi-lock [costco, amazon] succeeds and blocks individual locks until unlockProviders.
	conflict, ok = svc.tryLockProviders([]string{"costco", "amazon"})
	require.True(t, ok)
	assert.Empty(t, conflict)
	assert.False(t, svc.tryLockProvider("costco"))
	assert.False(t, svc.tryLockProvider("amazon"))

	svc.unlockProviders([]string{"costco", "amazon"})
	require.True(t, svc.tryLockProvider("costco"))
	svc.unlockProvider("costco")
	require.True(t, svc.tryLockProvider("amazon"))
	svc.unlockProvider("amazon")
}

func intPtr(v int) *int { return &v }

func TestSyncService_StartMultiSync_ValidationAndErrors(t *testing.T) {
	disc := func(_ *config.Config) (targets.Discovery, error) {
		return targets.Discovery{CostcoAccounts: []string{""}}, nil
	}
	svc := NewSyncService(&config.Config{}, nil, nil, testLogger(), map[string]ProviderFactory{
		"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			return nil, errors.New("unused")
		},
	}, WithTargetDiscoverer(disc))

	invalidCases := []struct {
		name string
		req  MultiSyncRequest
	}{
		{"zero lookback_days", MultiSyncRequest{LookbackDays: intPtr(0)}},
		{"negative lookback_days", MultiSyncRequest{LookbackDays: intPtr(-1)}},
		{"excessive lookback_days", MultiSyncRequest{LookbackDays: intPtr(366)}},
		{"negative max_orders", MultiSyncRequest{MaxOrders: intPtr(-1)}},
		{"excessive max_orders", MultiSyncRequest{MaxOrders: intPtr(1001)}},
		{"blank provider entry", MultiSyncRequest{Providers: []string{"costco", "  "}}},
		{"comma-only provider entry", MultiSyncRequest{Providers: []string{","}}},
		{"spaced comma provider entry", MultiSyncRequest{Providers: []string{" , "}}},
		{"embedded comma provider entry", MultiSyncRequest{Providers: []string{"costco,walmart"}}},
		{"trailing comma provider entry", MultiSyncRequest{Providers: []string{"costco,"}}},
		{"blank exclude entry", MultiSyncRequest{Exclude: []string{""}}},
		{"comma-only exclude entry", MultiSyncRequest{Exclude: []string{","}}},
		{"embedded comma exclude entry", MultiSyncRequest{Exclude: []string{"costco,walmart"}}},
		{"unknown provider", MultiSyncRequest{Providers: []string{"unknown"}}},
		{"core check disallowed", MultiSyncRequest{Providers: []string{"storage"}}},
		{"unsupported account provider", MultiSyncRequest{Providers: []string{"walmart:wife"}}},
		{"invalid costco account name", MultiSyncRequest{Providers: []string{"costco:../evil"}}},
		{"invalid account name", MultiSyncRequest{Providers: []string{"amazon:../bad"}}},
		{"all providers excluded -> zero runnable", MultiSyncRequest{Exclude: []string{"costco"}}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.StartMultiSync(context.Background(), tc.req)
			require.ErrorIs(t, err, ErrInvalidSyncRequest)
		})
	}

	t.Run("nil TargetDiscoverer returns ErrTargetDiscoveryNotConfigured", func(t *testing.T) {
		noDiscSvc := NewSyncService(&config.Config{}, nil, nil, testLogger(), nil)
		_, err := noDiscSvc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: true})
		require.ErrorIs(t, err, ErrTargetDiscoveryNotConfigured)
	})

	t.Run("discoverer error surfaces as non-validation error", func(t *testing.T) {
		errDiscSvc := NewSyncService(&config.Config{}, nil, nil, testLogger(), nil, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{}, errors.New("disk unreadable")
		}))
		_, err := errDiscSvc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: true})
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrInvalidSyncRequest))
		assert.Contains(t, err.Error(), "discover sync targets")
	})

	t.Run("invalid configured account in config returns ErrInvalidSyncRequest", func(t *testing.T) {
		badCfg := &config.Config{}
		badCfg.Providers.Amazon.Accounts = []string{"../evil"}
		badCfgSvc := NewSyncService(badCfg, nil, nil, testLogger(), nil, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{AmazonAccounts: []string{"personal"}}, nil
		}))
		_, err := badCfgSvc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: true})
		require.ErrorIs(t, err, ErrInvalidSyncRequest)
	})

	t.Run("rejects when service is shutting down", func(t *testing.T) {
		require.NoError(t, svc.Shutdown(context.Background()))
		_, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: true})
		require.ErrorIs(t, err, ErrServiceShuttingDown)
	})
}

func TestSyncService_StartMultiSync_MultiAccountAmazonDedupAndSharedDryRunClaims(t *testing.T) {
	testenv.Isolate(t)
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "multi_claims.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	today := time.Now().UTC().Truncate(24 * time.Hour)
	mClient := newServiceTestMonarchClient(t, []map[string]any{
		{
			"id":       "tx-costco-1",
			"amount":   -15.00,
			"date":     today.Format("2006-01-02"),
			"merchant": map[string]any{"id": "m-costco", "name": "Costco"},
		},
		// Only ONE Amazon transaction exists for $25.00. amazon:personal claims it;
		// amazon:wife must NOT double-match it during dry_run=true thanks to shared TransactionClaims.
		{
			"id":       "tx-amazon-shared",
			"amount":   -25.00,
			"date":     today.Format("2006-01-02"),
			"merchant": map[string]any{"id": "m-amz", "name": "Amazon"},
		},
	})

	sharedClients := &clients.Clients{
		Monarch:         mClient,
		Categorizer:     categorizer.NewCategorizerWithBackend(&concurrentClassifyBackend{}, clients.NewStorageCache(store, testLogger())),
		ReviewThreshold: 0.75,
	}

	var mu sync.Mutex
	var gotAmazonAccounts []string

	cfg := &config.Config{}
	cfg.Providers.Costco.LookbackDays = 9
	cfg.Providers.Amazon.LookbackDays = 21

	svc := NewSyncService(cfg, sharedClients, store, testLogger(), map[string]ProviderFactory{
		"costco": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			return &syncTestProvider{
				name:        "costco",
				displayName: "Costco",
				orders: []providers.Order{
					syncTestOrder{
						id:           "CST-1",
						date:         today,
						total:        15.00,
						providerName: "Costco",
						items:        []providers.OrderItem{syncTestItem{name: "Coffee", price: 15.00}},
					},
				},
			}, nil
		},
		"amazon": func(_ context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
			mu.Lock()
			gotAmazonAccounts = append(gotAmazonAccounts, account)
			mu.Unlock()
			return &syncTestProvider{
				name:        "amazon",
				displayName: "Amazon",
				orders: []providers.Order{
					syncTestOrder{
						id:           "AMZ-" + account,
						date:         today,
						total:        25.00,
						providerName: "Amazon",
						items:        []providers.OrderItem{syncTestItem{name: "Book " + account, price: 25.00}},
					},
				},
			}, nil
		},
	}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
		return targets.Discovery{
			CostcoAccounts: []string{""},
			AmazonAccounts: []string{"personal", "wife"},
		}, nil
	}))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, svc.Shutdown(ctx))
	})

	jobID, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{
		DryRun: true,
	})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(jobID, "all-"))

	var job *SyncJob
	require.Eventually(t, func() bool {
		j, getErr := svc.GetSyncJob(jobID)
		if getErr != nil {
			return false
		}
		job = j
		return j.Status == StatusCompleted || j.Status == StatusFailed
	}, 5*time.Second, 10*time.Millisecond)

	require.Equal(t, StatusCompleted, job.Status, "error=%v", job.Error)
	assert.Equal(t, "all", job.Provider)
	assert.True(t, job.Request.DryRun)
	assert.Equal(t, 3, job.Progress.TargetsTotal)
	assert.Equal(t, 3, job.Progress.TargetsCompleted)
	assert.Empty(t, job.Progress.CurrentTarget)

	mu.Lock()
	assert.Equal(t, []string{"personal", "wife"}, gotAmazonAccounts)
	mu.Unlock()

	require.NotNil(t, job.MultiResult)
	assert.Equal(t, 2, job.MultiResult.Preflight.EligibleCategories)
	assert.Equal(t, 2, job.MultiResult.TotalProcessed) // 1 Costco + 1 Amazon (personal)
	assert.Equal(t, 1, job.MultiResult.TotalPending)   // Amazon (wife) saw tx-amazon-shared already claimed
	assert.Equal(t, 0, job.MultiResult.FailedTargets)
	require.Len(t, job.MultiResult.Targets, 3)

	assert.Equal(t, "costco", job.MultiResult.Targets[0].Target.Provider)
	assert.Equal(t, 9, job.MultiResult.Targets[0].Target.LookbackDays)
	require.NotNil(t, job.MultiResult.Targets[0].Result)
	assert.Equal(t, 1, job.MultiResult.Targets[0].Result.ProcessedCount)

	assert.Equal(t, "amazon", job.MultiResult.Targets[1].Target.Provider)
	assert.Equal(t, "personal", job.MultiResult.Targets[1].Target.Account)
	assert.Equal(t, 21, job.MultiResult.Targets[1].Target.LookbackDays)
	require.NotNil(t, job.MultiResult.Targets[1].Result)
	assert.Equal(t, 1, job.MultiResult.Targets[1].Result.ProcessedCount)

	assert.Equal(t, "amazon", job.MultiResult.Targets[2].Target.Provider)
	assert.Equal(t, "wife", job.MultiResult.Targets[2].Target.Account)
	require.NotNil(t, job.MultiResult.Targets[2].Result)
	assert.Equal(t, 0, job.MultiResult.Targets[2].Result.ProcessedCount)
	assert.Equal(t, 1, job.MultiResult.Targets[2].Result.PendingCount)
}

func TestSyncService_StartMultiSync_PartialConflictRollback(t *testing.T) {
	walmartStarted := make(chan struct{}, 1)
	releaseWalmart := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseWalmart:
		default:
			close(releaseWalmart)
		}
	})

	costcoStarted := make(chan struct{}, 1)
	svc := NewSyncService(&config.Config{}, nil, nil, testLogger(), map[string]ProviderFactory{
		"walmart": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			walmartStarted <- struct{}{}
			select {
			case <-releaseWalmart:
			case <-ctx.Done():
			}
			return nil, errors.New("stop walmart")
		},
		"costco": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			costcoStarted <- struct{}{}
			return nil, errors.New("stop costco")
		},
	}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
		return targets.Discovery{CostcoAccounts: []string{""}, HasWalmart: true}, nil
	}))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, svc.Shutdown(ctx))
	})

	// Hold walmart lock via single-provider sync.
	walmartJobID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: true})
	require.NoError(t, err)
	waitSignalWithJob(t, svc, walmartJobID, walmartStarted, "walmart factory")

	// Multi-sync resolving [costco, walmart] must conflict on walmart and roll back costco.
	_, err = svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: true})
	require.ErrorIs(t, err, ErrSyncAlreadyRunning)
	assert.Contains(t, err.Error(), "walmart")

	// Immediately starting costco must succeed, proving costco was rolled back cleanly.
	costcoJobID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "costco", DryRun: true})
	require.NoError(t, err)
	waitSignalWithJob(t, svc, costcoJobID, costcoStarted, "costco factory")
	require.Eventually(t, func() bool {
		j, getErr := svc.GetSyncJob(costcoJobID)
		return getErr == nil && j.Status == StatusFailed
	}, 2*time.Second, 10*time.Millisecond)
}

func TestSyncService_StartMultiSync_LiveProcguardCancelAndShutdown(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "multi_live.db")
	mClient := newServiceTestMonarchClient(t, nil)
	sharedClients := &clients.Clients{Monarch: mClient}

	cfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
	}

	t.Run("external procguard conflict rolls back all provider locks", func(t *testing.T) {
		extLock, err := procguard.TryAcquire(dbPath, "walmart")
		require.NoError(t, err)
		defer extLock.Release()

		var factoryCalled atomic.Bool
		svc := NewSyncService(cfg, sharedClients, nil, testLogger(), map[string]ProviderFactory{
			"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
				factoryCalled.Store(true)
				return nil, errors.New("unexpected factory call")
			},
		}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{CostcoAccounts: []string{""}, HasWalmart: true}, nil
		}))

		_, err = svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: false})
		require.ErrorIs(t, err, ErrSyncAlreadyRunning)
		require.ErrorIs(t, err, procguard.ErrLocked)
		assert.False(t, factoryCalled.Load(), "factory must not run when procguard fails")

		// Provider locks must have been rolled back.
		require.True(t, svc.tryLockProvider("costco"))
		svc.unlockProvider("costco")
		require.True(t, svc.tryLockProvider("walmart"))
		svc.unlockProvider("walmart")
	})

	t.Run("procguard I/O failure rolls back provider locks and does not masquerade as conflict", func(t *testing.T) {
		blocker := filepath.Join(t.TempDir(), "not-a-dir")
		require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))
		var factoryCalled atomic.Bool
		svc := NewSyncService(&config.Config{
			Storage: config.StorageConfig{DatabasePath: filepath.Join(blocker, "monarch_sync.db")},
		}, sharedClients, nil, testLogger(), map[string]ProviderFactory{
			"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
				factoryCalled.Store(true)
				return nil, errors.New("unexpected factory call")
			},
		}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{CostcoAccounts: []string{""}, HasWalmart: true}, nil
		}))

		_, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: false})
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrSyncAlreadyRunning))
		assert.Contains(t, err.Error(), "acquire sync lock")
		assert.False(t, factoryCalled.Load(), "factory must not run when procguard fails")

		require.True(t, svc.tryLockProvider("costco"))
		svc.unlockProvider("costco")
		require.True(t, svc.tryLockProvider("walmart"))
		svc.unlockProvider("walmart")
	})

	t.Run("live multi-sync holds serve:sync procguard and releases all locks on CancelSync", func(t *testing.T) {
		started := make(chan struct{}, 1)
		var amazonFactoryCalled atomic.Bool
		svc := NewSyncService(cfg, sharedClients, nil, testLogger(), map[string]ProviderFactory{
			"costco": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				started <- struct{}{}
				<-ctx.Done()
				return nil, ctx.Err()
			},
			"amazon": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
				amazonFactoryCalled.Store(true)
				return nil, errors.New("unexpected amazon factory call")
			},
		}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{CostcoAccounts: []string{""}, HasWalmart: true}, nil
		}))
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = svc.Shutdown(ctx)
		})

		jobID, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: false})
		require.NoError(t, err)
		waitSignalWithJob(t, svc, jobID, started, "costco live factory")

		// External procguard sees "serve:sync" holder.
		_, lockErr := procguard.TryAcquire(dbPath, "sync")
		require.ErrorIs(t, lockErr, procguard.ErrLocked)
		var locked *procguard.LockedError
		require.ErrorAs(t, lockErr, &locked)
		assert.Equal(t, "serve:sync", locked.Holder.Operation)

		// Concurrent live sync for an unrelated provider (amazon is not in [costco, walmart])
		// must pass tryLockProvider("amazon") and be rejected specifically by procguard.
		_, conflictErr := svc.StartSync(context.Background(), SyncRequest{Provider: "amazon", DryRun: false})
		require.ErrorIs(t, conflictErr, ErrSyncAlreadyRunning)
		require.ErrorIs(t, conflictErr, procguard.ErrLocked)
		assert.Contains(t, conflictErr.Error(), "serve:sync")
		assert.False(t, amazonFactoryCalled.Load(), "unrelated provider factory must not run while procguard is held")

		// Cancel releases procguard and all provider locks.
		require.NoError(t, svc.CancelSync(jobID))
		job, err := svc.GetSyncJob(jobID)
		require.NoError(t, err)
		assert.Equal(t, StatusCancelled, job.Status)

		require.Eventually(t, func() bool {
			g, acqErr := procguard.TryAcquire(dbPath, "sync")
			if acqErr != nil {
				return false
			}
			g.Release()
			if !svc.tryLockProvider("costco") {
				return false
			}
			svc.unlockProvider("costco")
			if !svc.tryLockProvider("walmart") {
				return false
			}
			svc.unlockProvider("walmart")
			return true
		}, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("Shutdown drains active live multi-sync and releases procguard", func(t *testing.T) {
		started := make(chan struct{}, 1)
		svc := NewSyncService(cfg, sharedClients, nil, testLogger(), map[string]ProviderFactory{
			"costco": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				started <- struct{}{}
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{CostcoAccounts: []string{""}}, nil
		}))
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = svc.Shutdown(ctx)
		})

		jobID, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: false})
		require.NoError(t, err)
		waitSignalWithJob(t, svc, jobID, started, "costco live factory")

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))

		job, err := svc.GetSyncJob(jobID)
		require.NoError(t, err)
		assert.Equal(t, StatusCancelled, job.Status)

		g, err := procguard.TryAcquire(dbPath, "sync")
		require.NoError(t, err)
		g.Release()
	})
}

func TestSyncService_StartMultiSync_ConcurrentPollingUnderRaceAndPreflightVsPartialFailure(t *testing.T) {
	t.Run("concurrent polling under -race with mid-flight updates and snapshot isolation", func(t *testing.T) {
		testenv.Isolate(t)
		store, err := storage.NewStorage(filepath.Join(t.TempDir(), "race_poll.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		today := time.Now().UTC().Truncate(24 * time.Hour)
		mClient := newServiceTestMonarchClient(t, []map[string]any{
			{
				"id":       "tx-c1",
				"amount":   -10.00,
				"date":     today.Format("2006-01-02"),
				"merchant": map[string]any{"id": "m-c", "name": "Costco"},
			},
			{
				"id":       "tx-w1",
				"amount":   -12.00,
				"date":     today.Format("2006-01-02"),
				"merchant": map[string]any{"id": "m-w", "name": "Walmart"},
			},
		})
		sharedClients := &clients.Clients{
			Monarch:     mClient,
			Categorizer: categorizer.NewCategorizerWithBackend(&concurrentClassifyBackend{}, clients.NewStorageCache(store, testLogger())),
		}

		target2Started := make(chan struct{}, 1)
		releaseTarget2 := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releaseTarget2:
			default:
				close(releaseTarget2)
			}
		})

		svc := NewSyncService(&config.Config{}, sharedClients, store, testLogger(), map[string]ProviderFactory{
			"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
				return &syncTestProvider{
					name:        "costco",
					displayName: "Costco",
					orders: []providers.Order{
						syncTestOrder{
							id:           "CST-RACE-1",
							date:         today,
							total:        10.00,
							providerName: "Costco",
							items:        []providers.OrderItem{syncTestItem{name: "Eggs", price: 10.00}},
						},
					},
				}, nil
			},
			"walmart": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				target2Started <- struct{}{}
				select {
				case <-releaseTarget2:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return &syncTestProvider{
					name:        "walmart",
					displayName: "Walmart",
					orders: []providers.Order{
						syncTestOrder{
							id:           "WMT-RACE-1",
							date:         today,
							total:        12.00,
							providerName: "Walmart",
							items:        []providers.OrderItem{syncTestItem{name: "Milk", price: 12.00}},
						},
					},
				}, nil
			},
		}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{CostcoAccounts: []string{""}, HasWalmart: true}, nil
		}))
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			assert.NoError(t, svc.Shutdown(ctx))
		})

		jobID, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{
			DryRun:       true,
			NoCache:      true,
			Verbose:      true,
			LookbackDays: intPtr(7),
			MaxOrders:    intPtr(10),
		})
		require.NoError(t, err)

		// Poll aggressively from multiple goroutines while Target 2 is mid-flight.
		stopPolling := make(chan struct{})
		var pollWG sync.WaitGroup
		var stopPollOnce sync.Once
		stopAndJoinPollers := func() {
			stopPollOnce.Do(func() { close(stopPolling) })
			pollWG.Wait()
		}
		t.Cleanup(stopAndJoinPollers)
		for range 4 {
			pollWG.Add(1)
			go func() {
				defer pollWG.Done()
				for {
					select {
					case <-stopPolling:
						return
					default:
						snap, getErr := svc.GetSyncJob(jobID)
						if getErr == nil && snap != nil && snap.MultiResult != nil {
							// Mutate cloned slices to prove snapshot isolation under -race.
							if len(snap.MultiResult.Targets) > 0 {
								snap.MultiResult.Targets[0].FixHint = "mutated"
								if snap.MultiResult.Targets[0].Result != nil && len(snap.MultiResult.Targets[0].Result.OrderReports) > 0 {
									snap.MultiResult.Targets[0].Result.OrderReports[0].Reason = "mutated"
								}
							}
						}
						_ = svc.ListActiveSyncJobs()
						_ = svc.ListAllSyncJobs()
					}
				}
			}()
		}

		waitSignalWithJob(t, svc, jobID, target2Started, "walmart target 2")
		// Mid-flight snapshot should show 1 completed target and Target 2 running.
		mid, err := svc.GetSyncJob(jobID)
		require.NoError(t, err)
		assert.Equal(t, StatusRunning, mid.Status)
		assert.Equal(t, 2, mid.Progress.TargetsTotal)
		assert.Equal(t, 1, mid.Progress.TargetsCompleted)
		require.NotNil(t, mid.MultiResult)
		assert.Len(t, mid.MultiResult.Targets, 1)

		close(releaseTarget2)
		var final *SyncJob
		require.Eventually(t, func() bool {
			j, getErr := svc.GetSyncJob(jobID)
			if getErr != nil {
				return false
			}
			final = j
			return j.Status == StatusCompleted || j.Status == StatusFailed
		}, 5*time.Second, 10*time.Millisecond)

		stopAndJoinPollers()

		require.Equal(t, StatusCompleted, final.Status)
		require.NotNil(t, final.MultiResult)
		require.Len(t, final.MultiResult.Targets, 2)
		assert.Equal(t, 2, final.MultiResult.TotalProcessed)
		assert.Empty(t, final.MultiResult.Targets[0].FixHint, "caller mutations on cloned snapshot must not leak into stored job")
		// NoCache=true must not persist items to SQLite.
		cached, err := store.PeekCachedCategory("eggs")
		require.NoError(t, err)
		assert.Nil(t, cached)
	})

	t.Run("Monarch preflight failure marks StatusFailed without running targets", func(t *testing.T) {
		badMonarchHTTP := &http.Client{
			Transport: serviceTestRoundTripFunc(func(*http.Request) (*http.Response, error) {
				hdr := make(http.Header)
				hdr.Set("Content-Type", "application/json")
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     hdr,
					Body:       io.NopCloser(strings.NewReader(`{"errors":[{"message":"not authenticated"}]}`)),
				}, nil
			}),
		}
		badMonarch, err := monarch.NewClient(&monarch.ClientOptions{
			BaseURL:    "https://monarch.test",
			HTTPClient: badMonarchHTTP,
			Cookie:     "session_id=expired",
		})
		require.NoError(t, err)

		factoryCalled := false
		svc := NewSyncService(&config.Config{}, &clients.Clients{Monarch: badMonarch}, nil, testLogger(), map[string]ProviderFactory{
			"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
				factoryCalled = true
				return nil, nil
			},
		}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{CostcoAccounts: []string{""}}, nil
		}))

		jobID, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: true})
		require.NoError(t, err)

		var job *SyncJob
		require.Eventually(t, func() bool {
			j, getErr := svc.GetSyncJob(jobID)
			if getErr != nil {
				return false
			}
			job = j
			return j.Status == StatusFailed || j.Status == StatusCompleted
		}, 5*time.Second, 10*time.Millisecond)

		assert.Equal(t, StatusFailed, job.Status)
		require.ErrorIs(t, job.Error, appsync.ErrMonarchAuth)
		assert.Nil(t, job.MultiResult)
		assert.False(t, factoryCalled)
	})

	t.Run("partial target failure finishes StatusCompleted with FailedTargets=1 and honors FailFast", func(t *testing.T) {
		mClient := newServiceTestMonarchClient(t, nil)
		sharedClients := &clients.Clients{Monarch: mClient}

		walmartCalls := 0
		svc := NewSyncService(&config.Config{}, sharedClients, nil, testLogger(), map[string]ProviderFactory{
			"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
				return nil, errors.New("session expired (HTTP 401)")
			},
			"walmart": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
				walmartCalls++
				return &syncTestProvider{name: "walmart", displayName: "Walmart"}, nil
			},
		}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{CostcoAccounts: []string{""}, HasWalmart: true}, nil
		}))

		// Default (FailFast=false): both targets run; costco fails with FixHint, walmart succeeds -> StatusCompleted.
		jobID, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: true})
		require.NoError(t, err)

		var job *SyncJob
		require.Eventually(t, func() bool {
			j, getErr := svc.GetSyncJob(jobID)
			if getErr != nil {
				return false
			}
			job = j
			return j.Status == StatusCompleted || j.Status == StatusFailed
		}, 5*time.Second, 10*time.Millisecond)

		require.Equal(t, StatusCompleted, job.Status)
		require.NotNil(t, job.MultiResult)
		assert.Equal(t, 1, job.MultiResult.FailedTargets)
		require.Len(t, job.MultiResult.Targets, 2)
		require.Error(t, job.MultiResult.Targets[0].Err)
		assert.Equal(t, "itemize connect costco", job.MultiResult.Targets[0].FixHint)
		assert.NoError(t, job.MultiResult.Targets[1].Err)
		assert.Equal(t, 1, walmartCalls)

		// Wait for provider locks to release before next run.
		require.Eventually(t, func() bool {
			if !svc.tryLockProvider("costco") {
				return false
			}
			svc.unlockProvider("costco")
			return true
		}, 2*time.Second, 10*time.Millisecond)

		// FailFast=true: stops after costco error without invoking walmart.
		ffJobID, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: true, FailFast: true})
		require.NoError(t, err)

		var ffJob *SyncJob
		require.Eventually(t, func() bool {
			j, getErr := svc.GetSyncJob(ffJobID)
			if getErr != nil {
				return false
			}
			ffJob = j
			return j.Status == StatusCompleted || j.Status == StatusFailed
		}, 5*time.Second, 10*time.Millisecond)

		require.Equal(t, StatusCompleted, ffJob.Status)
		require.NotNil(t, ffJob.MultiResult)
		assert.Equal(t, 1, ffJob.MultiResult.FailedTargets)
		assert.Len(t, ffJob.MultiResult.Targets, 1)
		assert.Equal(t, 1, walmartCalls, "FailFast must not invoke walmart after costco fails")
	})
}

func TestCloneSyncJob_DeepCopiesNestedReportsAndMultiRequest(t *testing.T) {
	now := time.Now().UTC()
	orig := &SyncJob{
		ID:          "all-clone",
		Provider:    "all",
		Status:      StatusCompleted,
		StartedAt:   now,
		CompletedAt: &now,
		MultiRequest: &MultiSyncRequest{
			Providers:    []string{"costco"},
			Exclude:      []string{"walmart"},
			LookbackDays: intPtr(7),
			MaxOrders:    intPtr(5),
		},
		MultiResult: &appsync.MultiRunResult{
			Skipped: []targets.SkippedTarget{{Provider: "homedepot", Reason: targets.SkipNotConfigured}},
			Targets: []appsync.TargetRunResult{
				{
					Target: targets.Target{Provider: "amazon", Account: "wife"},
					Result: &appsync.Result{
						Errors:         []error{errors.New("e1")},
						NonOrderErrors: []error{errors.New("ne1")},
						OrderReports: []appsync.OrderReport{
							{
								OrderID:    "ORD-1",
								GroupItems: []string{"Item A"},
								Splits: []appsync.SplitReport{
									{
										CategoryName: "Groceries",
										Items:        []appsync.ItemReport{{Name: "Milk", Price: 5}},
									},
								},
								Refunds: []appsync.OrderReport{
									{
										OrderID:    "ORD-1-REF",
										GroupItems: []string{"Refund A"},
										Splits: []appsync.SplitReport{
											{
												CategoryName: "Groceries",
												Items:        []appsync.ItemReport{{Name: "Milk", Price: 5}},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	cp := cloneSyncJobAt(orig, time.Now())
	require.NotNil(t, cp)
	assert.Nil(t, cloneSyncJobAt(nil, time.Now()))

	// Mutate every cloned slice/pointer and verify original stays intact.
	cp.MultiRequest.Providers[0] = "mutated"
	cp.MultiRequest.Exclude[0] = "mutated"
	*cp.MultiRequest.LookbackDays = 99
	*cp.MultiRequest.MaxOrders = 99
	cp.MultiResult.Skipped[0].Provider = "mutated"
	cp.MultiResult.Targets[0].Result.Errors[0] = errors.New("mutated")
	cp.MultiResult.Targets[0].Result.NonOrderErrors[0] = errors.New("mutated")
	cp.MultiResult.Targets[0].Result.OrderReports[0].GroupItems[0] = "mutated"
	cp.MultiResult.Targets[0].Result.OrderReports[0].Splits[0].Items[0].Name = "mutated"
	cp.MultiResult.Targets[0].Result.OrderReports[0].Refunds[0].GroupItems[0] = "mutated"
	cp.MultiResult.Targets[0].Result.OrderReports[0].Refunds[0].Splits[0].Items[0].Name = "mutated"

	assert.Equal(t, "costco", orig.MultiRequest.Providers[0])
	assert.Equal(t, "walmart", orig.MultiRequest.Exclude[0])
	assert.Equal(t, 7, *orig.MultiRequest.LookbackDays)
	assert.Equal(t, 5, *orig.MultiRequest.MaxOrders)
	assert.Equal(t, "homedepot", orig.MultiResult.Skipped[0].Provider)
	assert.Equal(t, "e1", orig.MultiResult.Targets[0].Result.Errors[0].Error())
	assert.Equal(t, "ne1", orig.MultiResult.Targets[0].Result.NonOrderErrors[0].Error())
	assert.Equal(t, "Item A", orig.MultiResult.Targets[0].Result.OrderReports[0].GroupItems[0])
	assert.Equal(t, "Milk", orig.MultiResult.Targets[0].Result.OrderReports[0].Splits[0].Items[0].Name)
	assert.Equal(t, "Refund A", orig.MultiResult.Targets[0].Result.OrderReports[0].Refunds[0].GroupItems[0])
	assert.Equal(t, "Milk", orig.MultiResult.Targets[0].Result.OrderReports[0].Refunds[0].Splits[0].Items[0].Name)
}

func waitSignalWithJob(t *testing.T, svc *SyncService, jobID string, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		if svc != nil && jobID != "" {
			if j, err := svc.GetSyncJob(jobID); err == nil {
				t.Fatalf("timed out waiting for %s (job=%s status=%s err=%v)", label, jobID, j.Status, j.Error)
			}
		}
		t.Fatalf("timed out waiting for %s", label)
	}
}

func TestSyncService_AllocateJobIDMonotonicAndDisjointDryRunsNeverCollide(t *testing.T) {
	t.Run("allocateJobIDLocked stays strictly monotonic even if wall clock steps backwards", func(t *testing.T) {
		svc := NewSyncService(nil, nil, nil, nil, nil)
		future := time.Now().Add(time.Hour).UnixNano()

		svc.jobsMutex.Lock()
		svc.lastJobIDNano = future
		id1 := svc.allocateJobIDLocked("all")
		id2 := svc.allocateJobIDLocked("all")
		svc.jobsMutex.Unlock()

		assert.NotEqual(t, id1, id2)
		assert.Equal(t, future+2, svc.lastJobIDNano)
	})

	t.Run("concurrent disjoint dry-run multi-syncs get distinct job IDs and Shutdown drains both cleanly", func(t *testing.T) {
		mClient := newServiceTestMonarchClient(t, nil)
		costcoStarted := make(chan struct{}, 1)
		walmartStarted := make(chan struct{}, 1)

		svc := NewSyncService(&config.Config{}, &clients.Clients{Monarch: mClient}, nil, testLogger(), map[string]ProviderFactory{
			"costco": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				costcoStarted <- struct{}{}
				<-ctx.Done()
				return nil, ctx.Err()
			},
			"walmart": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				walmartStarted <- struct{}{}
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{CostcoAccounts: []string{""}, HasWalmart: true}, nil
		}))
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = svc.Shutdown(ctx)
		})

		// Force both calls onto the same synthetic wall-clock floor to prove monotonic separation.
		svc.jobsMutex.Lock()
		svc.lastJobIDNano = time.Now().Add(time.Hour).UnixNano()
		svc.jobsMutex.Unlock()

		var wg sync.WaitGroup
		ids := make([]string, 2)
		errs := make([]error, 2)
		providersList := [][]string{{"costco"}, {"walmart"}}
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				ids[idx], errs[idx] = svc.StartMultiSync(context.Background(), MultiSyncRequest{
					Providers: providersList[idx],
					DryRun:    true,
				})
			}(i)
		}
		wg.Wait()

		require.NoError(t, errs[0])
		require.NoError(t, errs[1])
		assert.NotEqual(t, ids[0], ids[1])

		waitSignalWithJob(t, svc, ids[0], costcoStarted, "costco dry-run")
		waitSignalWithJob(t, svc, ids[1], walmartStarted, "walmart dry-run")

		assert.Len(t, svc.ListActiveSyncJobs(), 2)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
}

type failingClaimsStorage struct {
	storage.Repository
}

func (s *failingClaimsStorage) ListUnmatchedOrders(storage.UnmatchedFilter) ([]storage.UnmatchedOrder, error) {
	return nil, errors.New("claims db read failed")
}

func TestSyncService_StartMultiSync_PreservesFetchedOrderCountOnPostFetchFailure(t *testing.T) {
	today := time.Now().UTC().Truncate(24 * time.Hour)
	mClient := newServiceTestMonarchClient(t, nil)
	sharedClients := &clients.Clients{Monarch: mClient}

	mockRepo := &failingClaimsStorage{Repository: storage.NewMockRepository()}
	svc := NewSyncService(&config.Config{}, sharedClients, mockRepo, testLogger(), map[string]ProviderFactory{
		"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			return &syncTestProvider{
				name:        "costco",
				displayName: "Costco",
				orders: []providers.Order{
					syncTestOrder{id: "O1", date: today, total: 10, providerName: "Costco"},
					syncTestOrder{id: "O2", date: today, total: 20, providerName: "Costco"},
				},
			}, nil
		},
	}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
		return targets.Discovery{CostcoAccounts: []string{""}}, nil
	}))

	jobID, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: true})
	require.NoError(t, err)

	var job *SyncJob
	require.Eventually(t, func() bool {
		j, getErr := svc.GetSyncJob(jobID)
		if getErr != nil {
			return false
		}
		job = j
		return j.Status == StatusCompleted || j.Status == StatusFailed
	}, 5*time.Second, 10*time.Millisecond)

	require.Equal(t, StatusCompleted, job.Status)
	require.NotNil(t, job.MultiResult)
	assert.Equal(t, 1, job.MultiResult.FailedTargets)
	require.Len(t, job.MultiResult.Targets, 1)
	assert.Nil(t, job.MultiResult.Targets[0].Result)
	assert.Equal(t, 2, job.Progress.TotalOrders, "fetched order count must be preserved when target fails after FetchCallback")
}

func TestSyncService_StartMultiSync_UnconfiguredTargetDoesNotConflictWithActiveProviderLock(t *testing.T) {
	mClient := newServiceTestMonarchClient(t, nil)
	walmartStarted := make(chan struct{}, 1)
	releaseWalmart := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseWalmart:
		default:
			close(releaseWalmart)
		}
	})

	svc := NewSyncService(&config.Config{}, &clients.Clients{Monarch: mClient}, nil, testLogger(), map[string]ProviderFactory{
		"walmart": func(ctx context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			walmartStarted <- struct{}{}
			select {
			case <-releaseWalmart:
			case <-ctx.Done():
			}
			return nil, errors.New("stop walmart")
		},
	}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
		return targets.Discovery{HasWalmart: false, WalmartDetail: "cookies missing"}, nil
	}))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, svc.Shutdown(ctx))
	})

	// Hold walmart lock via an active single-provider dry-run job.
	walmartJobID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: true})
	require.NoError(t, err)
	waitSignalWithJob(t, svc, walmartJobID, walmartStarted, "walmart dry-run")

	// Multi-sync explicitly targeting unconfigured walmart must not lock walmart
	// (no 409 conflict) because RunMulti fails it immediately without calling the factory.
	multiJobID, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{
		Providers: []string{"walmart"},
		DryRun:    true,
	})
	require.NoError(t, err)

	var job *SyncJob
	require.Eventually(t, func() bool {
		j, getErr := svc.GetSyncJob(multiJobID)
		if getErr != nil {
			return false
		}
		job = j
		return j.Status == StatusCompleted || j.Status == StatusFailed
	}, 5*time.Second, 10*time.Millisecond)

	require.Equal(t, StatusCompleted, job.Status)
	require.NotNil(t, job.MultiResult)
	assert.Equal(t, 1, job.MultiResult.FailedTargets)
	require.Len(t, job.MultiResult.Targets, 1)
	require.Error(t, job.MultiResult.Targets[0].Err)
	assert.Contains(t, job.MultiResult.Targets[0].Err.Error(), "cookies missing")
	assert.Equal(t, "itemize connect walmart", job.MultiResult.Targets[0].FixHint)
}

func TestSyncService_StartMultiSync_CancelledRequestContextRollsBackLocksAndRegistersNoJob(t *testing.T) {
	t.Run("pre-cancelled context returns immediately before discovery", func(t *testing.T) {
		var discoverCalled atomic.Bool
		svc := NewSyncService(&config.Config{}, nil, nil, testLogger(), nil, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			discoverCalled.Store(true)
			return targets.Discovery{CostcoAccounts: []string{""}}, nil
		}))

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := svc.StartMultiSync(ctx, MultiSyncRequest{DryRun: true})
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, discoverCalled.Load())
		assert.Empty(t, svc.ListAllSyncJobs())
	})

	t.Run("context cancelled during discovery rolls back provider and procguard locks", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "cancel_rollback.db")
		ctx, cancel := context.WithCancel(context.Background())

		svc := NewSyncService(&config.Config{
			Storage: config.StorageConfig{DatabasePath: dbPath},
		}, nil, nil, testLogger(), map[string]ProviderFactory{
			"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
				return nil, errors.New("should not run")
			},
		}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			cancel()
			return targets.Discovery{CostcoAccounts: []string{""}, HasWalmart: true}, nil
		}))

		_, err := svc.StartMultiSync(ctx, MultiSyncRequest{DryRun: false})
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, svc.ListAllSyncJobs())

		// Both provider locks and the cross-process lock must be released.
		require.True(t, svc.tryLockProvider("costco"))
		svc.unlockProvider("costco")
		require.True(t, svc.tryLockProvider("walmart"))
		svc.unlockProvider("walmart")

		g, lockErr := procguard.TryAcquire(dbPath, "sync")
		require.NoError(t, lockErr)
		g.Release()
	})
}

func TestSyncService_SingleAndMultiSyncResolveSameOwner(t *testing.T) {
	testenv.Isolate(t)

	for _, tc := range []struct {
		name            string
		provider        string
		cfg             func() *config.Config
		disc            targets.Discovery
		wantSingleOwner string
		wantMultiOwners map[string]string
	}{
		{
			name:     "configured Amazon AccountName and AccountOwners agree across single and multi sync",
			provider: "amazon",
			cfg: func() *config.Config {
				c := &config.Config{}
				c.Providers.Amazon.AccountName = "wife"
				c.Providers.Amazon.AccountOwners = map[string]string{
					"wife": "Shared",
				}
				return c
			},
			disc:            targets.Discovery{AmazonAccounts: []string{"", "wife"}},
			wantSingleOwner: "Shared",
			wantMultiOwners: map[string]string{"wife": "Shared"},
		},
		{
			name:     "legacy Amazon default owner agrees across single and multi sync",
			provider: "amazon",
			cfg: func() *config.Config {
				c := &config.Config{}
				c.Providers.Amazon.AccountOwners = map[string]string{
					"default": "Shared",
				}
				return c
			},
			disc:            targets.Discovery{AmazonAccounts: []string{""}},
			wantSingleOwner: "Shared",
			wantMultiOwners: map[string]string{"default": "Shared"},
		},
		{
			name:     "Costco legacy default is not hijacked by configured AccountName during multi sync",
			provider: "costco",
			cfg: func() *config.Config {
				c := &config.Config{}
				c.Providers.Costco.AccountName = "partner"
				c.Providers.Costco.Accounts = []string{"default", "partner"}
				c.Providers.Costco.AccountOwners = map[string]string{
					"default": "Shared",
				}
				return c
			},
			disc:            targets.Discovery{CostcoAccounts: []string{"", "partner"}},
			wantSingleOwner: "",
			wantMultiOwners: map[string]string{"default": "Shared", "partner": ""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := storage.NewStorage(filepath.Join(t.TempDir(), "owner_parity.db"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })

			mClient := newServiceTestMonarchClient(t, nil)
			sharedClients := &clients.Clients{
				Monarch:     mClient,
				Categorizer: categorizer.NewCategorizerWithBackend(&concurrentClassifyBackend{}, clients.NewStorageCache(store, testLogger())),
			}

			svc := NewSyncService(tc.cfg(), sharedClients, store, testLogger(), map[string]ProviderFactory{
				tc.provider: func(_ context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
					return &syncTestProvider{
						name:        tc.provider,
						displayName: tc.provider + " (" + account + ")",
					}, nil
				},
			}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
				return tc.disc, nil
			}))
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = svc.Shutdown(ctx)
			})

			// Single-provider POST /api/sync path.
			singleID, err := svc.StartSync(context.Background(), SyncRequest{Provider: tc.provider, DryRun: true})
			require.NoError(t, err)
			var singleJob *SyncJob
			require.Eventually(t, func() bool {
				j, getErr := svc.GetSyncJob(singleID)
				if getErr != nil {
					return false
				}
				singleJob = j
				return j.Status == StatusCompleted || j.Status == StatusFailed
			}, 5*time.Second, 10*time.Millisecond)
			require.Equal(t, StatusCompleted, singleJob.Status, "error=%v", singleJob.Error)
			require.NotNil(t, singleJob.Result)
			assert.Equal(t, tc.wantSingleOwner, singleJob.Result.FetchSummary.Owner)

			// Wait for provider lock release before starting multi-sync.
			require.Eventually(t, func() bool {
				if !svc.tryLockProvider(tc.provider) {
					return false
				}
				svc.unlockProvider(tc.provider)
				return true
			}, 2*time.Second, 10*time.Millisecond)

			// Multi-provider POST /api/sync/all path.
			multiID, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: true})
			require.NoError(t, err)
			var multiJob *SyncJob
			require.Eventually(t, func() bool {
				j, getErr := svc.GetSyncJob(multiID)
				if getErr != nil {
					return false
				}
				multiJob = j
				return j.Status == StatusCompleted || j.Status == StatusFailed
			}, 5*time.Second, 10*time.Millisecond)
			require.Equal(t, StatusCompleted, multiJob.Status, "error=%v", multiJob.Error)
			require.NotNil(t, multiJob.MultiResult)
			require.Len(t, multiJob.MultiResult.Targets, len(tc.wantMultiOwners))
			for _, tr := range multiJob.MultiResult.Targets {
				require.NotNil(t, tr.Result)
				acct := tr.Target.DisplayAccount()
				wantOwner, ok := tc.wantMultiOwners[acct]
				require.True(t, ok, "unexpected target account %q", acct)
				assert.Equal(t, wantOwner, tr.Result.FetchSummary.Owner,
					"target %s:%s owner mismatch", tr.Target.Provider, acct)
			}
		})
	}
}

type blockingCompleteRunStorage struct {
	storage.Repository
	entered chan struct{}
	release chan struct{}
}

func (s *blockingCompleteRunStorage) CompleteSyncRun(runID int64, ordersFound, processed, skipped, errCount int) error {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.release
	return s.Repository.CompleteSyncRun(runID, ordersFound, processed, skipped, errCount)
}

func TestSyncService_StartMultiSync_CancelPreservesCompletedInFlightTargetAccounting(t *testing.T) {
	testenv.Isolate(t)
	baseStore, err := storage.NewStorage(filepath.Join(t.TempDir(), "cancel_accounting.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = baseStore.Close() })

	enteredComplete := make(chan struct{}, 1)
	releaseComplete := make(chan struct{})
	var releaseOnce sync.Once
	releaseBarrier := func() {
		releaseOnce.Do(func() { close(releaseComplete) })
	}
	store := &blockingCompleteRunStorage{
		Repository: baseStore,
		entered:    enteredComplete,
		release:    releaseComplete,
	}

	today := time.Now().UTC().Truncate(24 * time.Hour)
	mClient := newServiceTestMonarchClient(t, []map[string]any{
		{
			"id":       "tx-costco-cancel",
			"amount":   -18.00,
			"date":     today.Format("2006-01-02"),
			"merchant": map[string]any{"id": "m-costco", "name": "Costco"},
		},
	})
	sharedClients := &clients.Clients{
		Monarch:     mClient,
		Categorizer: categorizer.NewCategorizerWithBackend(&concurrentClassifyBackend{}, clients.NewStorageCache(baseStore, testLogger())),
	}

	var walmartCalled atomic.Bool
	svc := NewSyncService(&config.Config{}, sharedClients, store, testLogger(), map[string]ProviderFactory{
		"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			return &syncTestProvider{
				name:        "costco",
				displayName: "Costco",
				orders: []providers.Order{
					syncTestOrder{
						id:           "CST-CANCEL-1",
						date:         today,
						total:        18.00,
						providerName: "Costco",
						items:        []providers.OrderItem{syncTestItem{name: "Coffee", price: 18.00}},
					},
				},
			}, nil
		},
		"walmart": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			walmartCalled.Store(true)
			return &syncTestProvider{name: "walmart", displayName: "Walmart"}, nil
		},
	}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
		return targets.Discovery{CostcoAccounts: []string{""}, HasWalmart: true}, nil
	}))
	// Registered after baseStore.Close() so LIFO cleanup releases the barrier and
	// drains the worker before SQLite closes even on early assertion failure.
	t.Cleanup(func() {
		releaseBarrier()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = svc.Shutdown(shutdownCtx)
	})

	jobID, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: true})
	require.NoError(t, err)

	// Wait until Costco has already processed its order and entered CompleteSyncRun,
	// then cancel the job while Costco's run is finishing.
	waitSignalWithJob(t, svc, jobID, enteredComplete, "costco CompleteSyncRun")
	require.NoError(t, svc.CancelSync(jobID))

	cancelledSnap, err := svc.GetSyncJob(jobID)
	require.NoError(t, err)
	assert.Equal(t, StatusCancelled, cancelledSnap.Status)
	assert.Equal(t, "cancelled", cancelledSnap.Progress.CurrentPhase)

	// Allow Costco's CompleteSyncRun to return and wait for the worker to drain.
	releaseBarrier()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, svc.Shutdown(ctx))

	final, err := svc.GetSyncJob(jobID)
	require.NoError(t, err)
	assert.Equal(t, StatusCancelled, final.Status, "terminal cancelled status must stay frozen")
	assert.Equal(t, "cancelled", final.Progress.CurrentPhase, "terminal cancelled phase must stay frozen")
	assert.Equal(t, cancelledSnap.CompletedAt, final.CompletedAt)

	require.NotNil(t, final.MultiResult)
	require.Len(t, final.MultiResult.Targets, 1, "completed in-flight target must still be recorded after cancel")
	assert.Equal(t, "costco", final.MultiResult.Targets[0].Target.Provider)
	require.NotNil(t, final.MultiResult.Targets[0].Result)
	assert.Positive(t, final.MultiResult.Targets[0].Result.RunID)
	assert.Equal(t, 1, final.MultiResult.Targets[0].Result.ProcessedCount)
	assert.Equal(t, 1, final.MultiResult.TotalProcessed)
	assert.False(t, walmartCalled.Load(), "subsequent target must not run after cancellation")
}

func TestSyncService_StartMultiSync_WithFixHintForErrorOverridesDefaultHint(t *testing.T) {
	mClient := newServiceTestMonarchClient(t, nil)
	svc := NewSyncService(&config.Config{}, &clients.Clients{Monarch: mClient}, nil, testLogger(), map[string]ProviderFactory{
		"walmart": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			return nil, errors.New("session expired (HTTP 401)")
		},
	},
		WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{HasWalmart: true}, nil
		}),
		WithFixHintForError(func(target targets.Target, err error) string {
			if target.Provider == targets.ProviderWalmart && strings.Contains(err.Error(), "401") {
				return "custom walmart remediation"
			}
			return ""
		}),
	)

	jobID, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: true})
	require.NoError(t, err)

	var job *SyncJob
	require.Eventually(t, func() bool {
		j, getErr := svc.GetSyncJob(jobID)
		if getErr != nil {
			return false
		}
		job = j
		return j.Status == StatusCompleted || j.Status == StatusFailed
	}, 5*time.Second, 10*time.Millisecond)

	require.Equal(t, StatusCompleted, job.Status)
	require.NotNil(t, job.MultiResult)
	require.Len(t, job.MultiResult.Targets, 1)
	assert.Equal(t, "custom walmart remediation", job.MultiResult.Targets[0].FixHint)
}

func TestSyncService_WithOwnerResolverAppliesLiveUpdates(t *testing.T) {
	var mu sync.RWMutex
	currentOwner := ""
	setOwner := func(v string) {
		mu.Lock()
		currentOwner = v
		mu.Unlock()
	}
	getOwner := func(provider, account string, _ bool) string {
		if provider != targets.ProviderWalmart {
			return ""
		}
		mu.RLock()
		defer mu.RUnlock()
		return currentOwner
	}

	mClient := newServiceTestMonarchClient(t, nil)
	staticCfg := &config.Config{
		Providers: config.ProvidersConfig{
			Walmart: config.WalmartConfig{Owner: "StaticStartupOwner"},
		},
	}
	svc := NewSyncService(staticCfg, &clients.Clients{Monarch: mClient}, storage.NewMockRepository(), testLogger(), map[string]ProviderFactory{
		"walmart": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			return &syncTestProvider{name: "walmart", displayName: "Walmart"}, nil
		},
	},
		WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{HasWalmart: true}, nil
		}),
		WithOwnerResolver(getOwner),
	)

	waitJob := func(jobID string) *SyncJob {
		var out *SyncJob
		require.Eventually(t, func() bool {
			j, err := svc.GetSyncJob(jobID)
			if err != nil {
				return false
			}
			out = j
			return j.Status == StatusCompleted || j.Status == StatusFailed
		}, 5*time.Second, 10*time.Millisecond)
		waitForProviderUnlock(t, svc)
		return out
	}

	// Single-provider sync before update sees empty owner.
	jobID1, err := svc.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: true})
	require.NoError(t, err)
	job1 := waitJob(jobID1)
	require.Equal(t, StatusCompleted, job1.Status)
	require.NotNil(t, job1.Result)
	assert.Equal(t, "", job1.Result.FetchSummary.Owner)

	// Live update takes effect immediately on the next single-provider and multi-provider sync.
	setOwner("Shared")

	jobID2, err := svc.StartSync(context.Background(), SyncRequest{Provider: "walmart", DryRun: true})
	require.NoError(t, err)
	job2 := waitJob(jobID2)
	require.Equal(t, StatusCompleted, job2.Status)
	require.NotNil(t, job2.Result)
	assert.Equal(t, "Shared", job2.Result.FetchSummary.Owner)

	multiID, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: true})
	require.NoError(t, err)
	multiJob := waitJob(multiID)
	require.Equal(t, StatusCompleted, multiJob.Status)
	require.NotNil(t, multiJob.MultiResult)
	require.Len(t, multiJob.MultiResult.Targets, 1)
	require.NotNil(t, multiJob.MultiResult.Targets[0].Result)
	assert.Equal(t, "Shared", multiJob.MultiResult.Targets[0].Result.FetchSummary.Owner)
}

func TestSyncService_WithClientFactory(t *testing.T) {
	repo := storage.NewMockRepository()
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, w: &logBuf}, &slog.HandlerOptions{Level: slog.LevelError}))

	var factoryErr error
	var factoryClients *clients.Clients
	var factoryCalls atomic.Int32
	var mu sync.Mutex
	var discovery targets.Discovery

	today := time.Now().UTC().Truncate(24 * time.Hour)
	newCountingMonarch := func(txnHits *atomic.Int32) *monarch.Client {
		mc, mErr := monarch.NewClient(&monarch.ClientOptions{
			BaseURL: "https://monarch.test",
			Cookie:  "session_id=test",
			HTTPClient: &http.Client{
				Transport: serviceTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					bodyBytes, _ := io.ReadAll(r.Body)
					var payload string
					if strings.Contains(string(bodyBytes), "categories") && !strings.Contains(string(bodyBytes), "allTransactions") {
						payload = `{"data":{"categories":[{"id":"cat-llm","name":"Groceries","isDisabled":false,"group":{"id":"grp-exp","name":"Living","type":"expense"}}]}}`
					} else {
						txnHits.Add(1)
						payload = fmt.Sprintf(`{"data":{"allTransactions":{"totalCount":1,"results":[{"id":"tx-fac-1","amount":-12.00,"date":%q,"merchant":{"id":"m-costco","name":"Costco"}}]}}}`, today.Format("2006-01-02"))
					}
					hdr := http.Header{"Content-Type": []string{"application/json"}}
					return &http.Response{StatusCode: http.StatusOK, Header: hdr, Body: io.NopCloser(strings.NewReader(payload))}, nil
				}),
			},
		})
		require.NoError(t, mErr)
		return mc
	}

	var staticTxnHits, factoryTxnHits atomic.Int32
	staticClients := &clients.Clients{
		Monarch:     newCountingMonarch(&staticTxnHits),
		Categorizer: categorizer.NewCategorizerWithBackend(&concurrentClassifyBackend{}, categorizer.NewMemoryCache()),
	}

	svc := NewSyncService(
		&config.Config{Storage: config.StorageConfig{DatabasePath: filepath.Join(t.TempDir(), "sync.db")}},
		staticClients,
		repo,
		logger,
		map[string]ProviderFactory{
			"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
				return &syncTestProvider{
					name:        "costco",
					displayName: "Costco",
					orders: []providers.Order{
						syncTestOrder{
							id:           "CST-FAC-1",
							date:         today,
							total:        12.00,
							providerName: "Costco",
							items:        []providers.OrderItem{syncTestItem{name: "Milk", price: 12.00}},
						},
					},
				}, nil
			},
		},
		WithClientFactory(func() (*clients.Clients, error) {
			factoryCalls.Add(1)
			mu.Lock()
			defer mu.Unlock()
			return factoryClients, factoryErr
		}),
		WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			mu.Lock()
			defer mu.Unlock()
			return discovery, nil
		}),
	)
	assert.True(t, svc.HasClientFactory())

	staticSvc := NewSyncService(&config.Config{}, nil, repo, logger, nil)
	assert.False(t, staticSvc.HasClientFactory())

	for _, tc := range []struct {
		name       string
		err        error
		wantNotCfg bool
	}{
		{"monarch missing", clients.ErrMissingMonarchCookie(), true},
		{"no llm", clients.ErrNoLLMConfigured, true},
		{"missing explicit llm key", clients.ErrMissingLLMKey, true},
		{"already sentinel", ErrSyncNotConfigured, true},
		{"nil clients", nil, true},
		{"unexpected store error", errors.New("disk I/O error OPENAI_API_KEY=sk-secret-1234567890"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			factoryClients = nil
			factoryErr = tc.err
			mu.Unlock()

			_, err := svc.StartSync(context.Background(), SyncRequest{Provider: "costco", DryRun: false})
			require.Error(t, err)
			assert.Equal(t, tc.wantNotCfg, errors.Is(err, ErrSyncNotConfigured))

			_, multiErr := svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: false})
			require.Error(t, multiErr)
			assert.Equal(t, tc.wantNotCfg, errors.Is(multiErr, ErrSyncNotConfigured))
		})
	}

	// Unexpected client-init error must be logged (sanitized) instead of silently dropped.
	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	assert.Contains(t, logs, "failed to initialize sync clients")
	assert.Contains(t, logs, "disk I/O error")
	assert.NotContains(t, logs, "sk-secret-1234567890")

	// Failed starts must not leave a job or provider lock behind, and canceled ctx skips factory.
	assert.Empty(t, svc.ListAllSyncJobs())
	callsBefore := factoryCalls.Load()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := svc.StartSync(canceledCtx, SyncRequest{Provider: "costco", DryRun: true})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, callsBefore, factoryCalls.Load())

	// Once credentials become available, both StartSync and StartMultiSync pass
	// the factory-returned clients (never the static s.clients) into orchestration.
	mu.Lock()
	factoryClients = &clients.Clients{
		Monarch:     newCountingMonarch(&factoryTxnHits),
		Categorizer: categorizer.NewCategorizerWithBackend(&concurrentClassifyBackend{}, categorizer.NewMemoryCache()),
	}
	factoryErr = nil
	discovery = targets.Discovery{CostcoAccounts: []string{""}}
	mu.Unlock()

	jobID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "costco", DryRun: true, NoCache: true})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		j, gErr := svc.GetSyncJob(jobID)
		return gErr == nil && j.Status == StatusCompleted
	}, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, callsBefore+1, factoryCalls.Load())
	hitsAfterSingle := factoryTxnHits.Load()
	assert.Greater(t, hitsAfterSingle, int32(0), "StartSync target orchestration must use factory-returned clients")
	assert.Zero(t, staticTxnHits.Load(), "StartSync must not use static s.clients when factory is configured")

	multiID, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{DryRun: true, NoCache: true})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		j, gErr := svc.GetSyncJob(multiID)
		return gErr == nil && j.Status == StatusCompleted
	}, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, callsBefore+2, factoryCalls.Load())
	assert.Greater(t, factoryTxnHits.Load(), hitsAfterSingle, "StartMultiSync target orchestration must use factory-returned clients")
	assert.Zero(t, staticTxnHits.Load(), "StartMultiSync must not use static s.clients when factory is configured")
}

type syncWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func TestSyncService_StartSync_CostcoDiscoveryAndIsolation(t *testing.T) {
	testenv.Isolate(t)

	cfg := &config.Config{
		Providers: config.ProvidersConfig{
			Costco: config.CostcoConfig{
				Owner:         "Erick",
				AccountOwners: map[string]string{"default": "Jane"},
			},
		},
	}

	newClients := func() *clients.Clients {
		httpClient := &http.Client{
			Transport: serviceTestRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				bodyBytes, _ := io.ReadAll(r.Body)
				body := string(bodyBytes)
				var raw string
				switch {
				case strings.Contains(body, "myHousehold"):
					raw = `{"data":{"myHousehold":{"id":"hh-1","name":"Test Household","users":[{"id":"u-1","name":"Erick","displayName":"Erick","email":"erick@example.com"},{"id":"u-2","name":"Jane","displayName":"Jane","email":"jane@example.com"}]}}}`
				case strings.Contains(body, "categories") && !strings.Contains(body, "allTransactions"):
					raw = `{"data":{"categories":[{"id":"cat-1","name":"Groceries","isDisabled":false,"group":{"id":"g-1","name":"Food","type":"expense"}}]}}`
				default:
					raw = `{"data":{"allTransactions":{"totalCount":0,"results":[]}}}`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(raw)),
				}, nil
			}),
		}
		mClient, err := monarch.NewClient(&monarch.ClientOptions{
			BaseURL:    "https://monarch.test",
			Cookie:     "session_id=test",
			HTTPClient: httpClient,
		})
		require.NoError(t, err)
		return &clients.Clients{
			Monarch:     mClient,
			Categorizer: categorizer.NewCategorizerWithBackend(&concurrentClassifyBackend{}, categorizer.NewMemoryCache()),
		}
	}

	t.Run("legacy-only aliases account default to empty at acceptance", func(t *testing.T) {
		var gotAccount string
		var gotOwner string
		svc := NewSyncService(cfg, newClients(), storage.NewMockRepository(), testLogger(), map[string]ProviderFactory{
			"costco": func(_ context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
				gotAccount = account
				return &syncTestProvider{name: "costco", displayName: "Costco"}, nil
			},
		}, WithCostcoDiscoverer(func() ([]string, bool, error) {
			return []string{""}, false, nil
		}), WithOwnerResolver(func(provider, account string, distinctLegacy bool) string {
			gotOwner = cfg.ResolveTargetOwner(provider, account, distinctLegacy)
			return gotOwner
		}))

		jobID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "costco", Account: "default", DryRun: true})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			j, gErr := svc.GetSyncJob(jobID)
			return gErr == nil && j.Status == StatusCompleted
		}, 2*time.Second, 10*time.Millisecond)

		job, err := svc.GetSyncJob(jobID)
		require.NoError(t, err)
		assert.Equal(t, "", job.Account)
		assert.Equal(t, "", gotAccount)
		assert.Equal(t, "Jane", gotOwner)
	})

	t.Run("disconnected named default isolates legacy owner and blocks default alias even if full target discovery fails", func(t *testing.T) {
		var gotAccounts []string
		var gotOwners []string
		svc := NewSyncService(cfg, newClients(), storage.NewMockRepository(), testLogger(), map[string]ProviderFactory{
			"costco": func(_ context.Context, _ *config.Config, account string, _ bool) (providers.OrderProvider, error) {
				gotAccounts = append(gotAccounts, account)
				return &syncTestProvider{name: "costco", displayName: "Costco"}, nil
			},
		}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{}, errors.New("unrelated amazon dir unreadable")
		}), WithCostcoDiscoverer(func() ([]string, bool, error) {
			return []string{""}, true, nil
		}), WithOwnerResolver(func(provider, account string, distinctLegacy bool) string {
			o := cfg.ResolveTargetOwner(provider, account, distinctLegacy)
			gotOwners = append(gotOwners, o)
			return o
		}))

		// Legacy "" runs with DistinctLegacy=true -> Costco.Owner ("Erick"), unaffected by failing TargetDiscoverer.
		jobID1, err := svc.StartSync(context.Background(), SyncRequest{Provider: "costco", Account: "", DryRun: true})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			j, gErr := svc.GetSyncJob(jobID1)
			return gErr == nil && j.Status == StatusCompleted
		}, 2*time.Second, 10*time.Millisecond)

		// Explicit "default" stays "default" (does not alias to legacy "") and resolves AccountOwners["default"].
		jobID2, err := svc.StartSync(context.Background(), SyncRequest{Provider: "costco", Account: "default", DryRun: true})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			j, gErr := svc.GetSyncJob(jobID2)
			return gErr == nil && j.Status == StatusCompleted
		}, 2*time.Second, 10*time.Millisecond)

		assert.Equal(t, []string{"", "default"}, gotAccounts)
		assert.Equal(t, []string{"Erick", "Jane"}, gotOwners)
	})

	t.Run("costco discovery error fails StartSync loudly instead of falling back", func(t *testing.T) {
		discErr := errors.New("costco dir permission denied")
		svc := NewSyncService(cfg, newClients(), storage.NewMockRepository(), testLogger(), map[string]ProviderFactory{
			"costco": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
				t.Fatalf("provider factory must not run when Costco discovery fails")
				return nil, nil
			},
		}, WithCostcoDiscoverer(func() ([]string, bool, error) {
			return nil, false, discErr
		}))

		_, err := svc.StartSync(context.Background(), SyncRequest{Provider: "costco", Account: "", DryRun: true})
		require.ErrorIs(t, err, discErr)
	})
}

func TestSyncService_StartSync_OrderIDValidationAndTrimming(t *testing.T) {
	testenv.Isolate(t)

	walmartCalled := atomic.Bool{}
	costcoCalled := atomic.Bool{}
	svc := NewSyncService(&config.Config{}, nil, nil, testLogger(), map[string]ProviderFactory{
		"walmart": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			walmartCalled.Store(true)
			return nil, errors.New("stop")
		},
		"costco": func(_ context.Context, _ *config.Config, _ string, _ bool) (providers.OrderProvider, error) {
			costcoCalled.Store(true)
			return nil, errors.New("stop")
		},
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = svc.Shutdown(ctx)
	})

	for _, tc := range []struct {
		name     string
		provider string
		orderID  string
		wantMsg  string
	}{
		{name: "walmart order_id", provider: "walmart", orderID: "ORD-1", wantMsg: "order_id is not supported for the walmart provider"},
		{name: "walmart padded order_id", provider: "  Walmart  ", orderID: "  ORD-1  ", wantMsg: "order_id is not supported for the walmart provider"},
		{name: "walmart whitespace-only order_id", provider: "walmart", orderID: "   ", wantMsg: "order_id is not supported for the walmart provider"},
		{name: "costco whitespace-only order_id", provider: "costco", orderID: "   ", wantMsg: "order_id must not be whitespace-only"},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			_, err := svc.StartSync(context.Background(), SyncRequest{
				Provider: tc.provider,
				OrderID:  tc.orderID,
				DryRun:   true,
			})
			require.ErrorIs(t, err, ErrInvalidSyncRequest)
			assert.Contains(t, err.Error(), tc.wantMsg)
		})
	}
	assert.False(t, walmartCalled.Load(), "walmart factory must not be invoked when order_id is provided")
	assert.False(t, costcoCalled.Load(), "costco factory must not be invoked when order_id is whitespace-only")

	t.Run("allows walmart with empty order_id", func(t *testing.T) {
		jobID, err := svc.StartSync(context.Background(), SyncRequest{
			Provider: "walmart",
			OrderID:  "",
			DryRun:   true,
		})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			j, getErr := svc.GetSyncJob(jobID)
			return getErr == nil && j.Status == StatusFailed
		}, 2*time.Second, 10*time.Millisecond)
		waitForNamedProviderUnlock(t, svc, "walmart")
	})

	for _, tc := range []struct {
		name        string
		rawOrderID  string
		wantOrderID string
	}{
		{name: "trims surrounding whitespace", rawOrderID: "  COSTCO-123  ", wantOrderID: "COSTCO-123"},
		{name: "allows empty order_id", rawOrderID: "", wantOrderID: ""},
	} {
		t.Run("costco "+tc.name, func(t *testing.T) {
			jobID, err := svc.StartSync(context.Background(), SyncRequest{
				Provider: "costco",
				OrderID:  tc.rawOrderID,
				DryRun:   true,
			})
			require.NoError(t, err)
			job, err := svc.GetSyncJob(jobID)
			require.NoError(t, err)
			assert.Equal(t, tc.wantOrderID, job.Request.OrderID)
			require.Eventually(t, func() bool {
				j, getErr := svc.GetSyncJob(jobID)
				return getErr == nil && j.Status == StatusFailed
			}, 2*time.Second, 10*time.Millisecond)
			waitForNamedProviderUnlock(t, svc, "costco")
		})
	}
}
