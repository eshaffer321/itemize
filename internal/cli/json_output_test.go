package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	amazongo "github.com/eshaffer321/amazon-go"
	costcogo "github.com/eshaffer321/costco-go/pkg/costco"
	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildProviderSyncJSONOutput(t *testing.T) {
	now := time.Date(2026, 12, 4, 17, 0, 0, 0, time.UTC)
	repo := storage.NewMockRepository()
	require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
		OrderID:              "WMT-STALE-1",
		Provider:             "walmart",
		OrderDate:            now.AddDate(0, 0, -20),
		OrderTotal:           44.50,
		Reason:               "no matching transaction found",
		MatchDiagnosticsJSON: `{"order_id":"WMT-STALE-1","expected_amount":44.5,"candidate_count":1,"candidates":[{"id":"tx9","date":"2026-11-15","amount":-45.5,"amount_diff":1.0,"date_diff_days":1,"reason":"amount_mismatch"}]}`,
		FirstSeenAt:          now.AddDate(0, 0, -19),
		LastSeenAt:           now.AddDate(0, 0, -1),
	}))

	res := &sync.Result{
		RunID:           42,
		ProcessedCount:  1,
		SkippedCount:    2,
		UnmatchedCount:  1,
		ReviewThreshold: 0.75,
		FetchSummary: sync.FetchSummary{
			OrdersFetched:      3,
			TransactionsCount:  5,
			TotalCategories:    20,
			EligibleCategories: 15,
			Owner:              "Erick",
		},
		Sources: sync.SourceCounts{
			Rules:         1,
			Cache:         1,
			LLM:           1,
			LowConfidence: 2,
		},
		OrderReports: []sync.OrderReport{
			{
				OrderID:                 "WMT-1",
				OrderDate:               now.AddDate(0, 0, -1),
				OrderTotal:              25.00,
				Outcome:                 sync.OutcomeProcessed,
				TransactionID:           "txn-1",
				TransactionAmount:       -25.00,
				MatchedTransactionCount: 1,
				Splits: []sync.SplitReport{
					{
						CategoryID:   "cat-groc",
						CategoryName: "Groceries",
						Amount:       -10.00,
						Items: []sync.ItemReport{
							{Name: "Milk", Price: 10.00, Quantity: 1, Source: categorizer.SourceRule},
						},
					},
					{
						CategoryID:   "cat-home",
						CategoryName: "Household",
						Amount:       -15.00,
						Items: []sync.ItemReport{
							{Name: "Mystery Gadget", Price: 10.00, Quantity: 1, Source: categorizer.SourceLLM, Confidence: 0.50},
							{Name: "Cached Guess", Price: 5.00, Quantity: 1, Source: categorizer.SourceCache, CacheSource: categorizer.SourceLLM, Confidence: 0.40},
						},
					},
				},
			},
			{
				OrderID:    "WMT-2",
				OrderDate:  now.AddDate(0, 0, -8),
				OrderTotal: 30.00,
				Outcome:    sync.OutcomeUnmatched,
				Reason:     "no matching transaction found (8d old)",
			},
			{
				OrderID:    "WMT-0",
				OrderDate:  now.AddDate(0, 0, -3),
				OrderTotal: 12.00,
				Outcome:    sync.OutcomeSkippedProcessed,
				Reason:     "already processed",
			},
		},
	}

	flags := SyncFlags{DryRun: true, LookbackDays: 14, MaxOrders: 10, JSON: true}
	out, err := buildProviderSyncJSONOutput(targets.Target{Provider: "walmart"}, "", flags, res, repo, now, 1250*time.Millisecond)
	require.NoError(t, err)

	assert.True(t, out.OK)
	assert.Equal(t, "walmart", out.Command)
	assert.Equal(t, "walmart", out.Provider)
	assert.Equal(t, "Erick", out.Owner)
	assert.Equal(t, int64(42), out.RunID)
	assert.Equal(t, int64(1250), out.DurationMs)
	assert.Equal(t, 0.75, out.ReviewThreshold)
	assert.Equal(t, SyncCountsJSON{
		Fetched:   3,
		Matched:   1,
		Split:     1,
		Processed: 1,
		Skipped:   1,
		Unmatched: 1,
	}, out.Summary)
	assert.Equal(t, sync.SourceCounts{
		Rules:         1,
		Cache:         1,
		LLM:           1,
		LowConfidence: 2,
	}, out.Categorization)
	require.Len(t, out.Orders, 3)
	assert.Empty(t, out.Errors)
	assert.Empty(t, out.ActionRequired.AuthErrors)
	require.Len(t, out.ActionRequired.ReviewItems, 2)
	assert.Equal(t, "Mystery Gadget", out.ActionRequired.ReviewItems[0].ItemName)
	assert.True(t, out.ActionRequired.ReviewItems[0].NeedsReview)
	assert.Equal(t, "Cached Guess", out.ActionRequired.ReviewItems[1].ItemName)
	assert.True(t, out.ActionRequired.ReviewItems[1].NeedsReview)
	require.Len(t, out.ActionRequired.Unmatched, 1)
	assert.Equal(t, "WMT-2", out.ActionRequired.Unmatched[0].OrderID)
	require.Len(t, out.ActionRequired.StaleUnmatched, 1)
	assert.Equal(t, "WMT-STALE-1", out.ActionRequired.StaleUnmatched[0].OrderID)
	assert.Equal(t, "Walmart", out.ActionRequired.StaleUnmatched[0].Target)
	assert.Equal(t, now.AddDate(0, 0, -20).UTC().Format("2006-01-02"), out.ActionRequired.StaleUnmatched[0].OrderDate)
	assert.Equal(t, "closest -$45.50 on 2026-11-15 (off by $1.00)", out.ActionRequired.StaleUnmatched[0].Detail)
	assert.True(t, out.ActionRequired.StaleUnmatched[0].OutsideLookback)
	assert.Contains(t, out.ActionRequired.StaleUnmatched[0].RetryCommand, "itemize walmart -days")
}

func TestBuildMultiSyncJSONOutput_AndExitCodes(t *testing.T) {
	now := time.Date(2026, 12, 4, 17, 0, 0, 0, time.UTC)
	cfg := &config.Config{}

	t.Run("partial target auth failure yields ExitCodeAuth and populates auth_errors", func(t *testing.T) {
		multi := &sync.MultiRunResult{
			Preflight: sync.PreflightSummary{TotalCategories: 40, EligibleCategories: 35},
			Targets: []sync.TargetRunResult{
				{
					Target: targets.Target{Provider: "costco", DisplayName: "Costco", Configured: true, LookbackDays: 14},
					Result: &sync.Result{
						RunID:          10,
						ProcessedCount: 1,
						FetchSummary:   sync.FetchSummary{OrdersFetched: 1},
						OrderReports: []sync.OrderReport{
							{
								OrderID:       "C-1",
								OrderDate:     now,
								OrderTotal:    50,
								Outcome:       sync.OutcomeProcessed,
								TransactionID: "tx-c1",
							},
						},
					},
					Duration: 200 * time.Millisecond,
				},
				{
					Target: targets.Target{
						Provider:           "amazon",
						Account:            "missing",
						DisplayName:        "Amazon (missing)",
						Configured:         false,
						UnconfiguredDetail: "no Amazon credentials found",
						LookbackDays:       14,
					},
					Err:     errors.New("no Amazon credentials found"),
					FixHint: "itemize amazon setup -account missing",
				},
			},
			Skipped: []targets.SkippedTarget{
				{Provider: "walmart", DisplayName: "Walmart", Reason: targets.SkipDisabled},
			},
			TotalProcessed: 1,
			FailedTargets:  1,
		}

		assert.Equal(t, ExitCodeAuth, exitCodeForMultiSync(multi))

		out, err := buildMultiSyncJSONOutput(cfg, MultiSyncFlags{DryRun: true, JSON: true}, multi, nil, now, time.Second)
		require.NoError(t, err)
		assert.False(t, out.OK)
		assert.Equal(t, 2, out.Summary.TargetsRun)
		assert.Equal(t, 1, out.Summary.TargetsFailed)
		assert.Equal(t, 1, out.Summary.TargetsSkipped)
		assert.Equal(t, 1, out.Summary.Fetched)
		assert.Equal(t, 1, out.Summary.Matched)
		require.Len(t, out.ActionRequired.AuthErrors, 1)
		assert.Equal(t, "provider_auth", out.ActionRequired.AuthErrors[0].Kind)
		assert.Equal(t, "itemize amazon setup -account missing", out.ActionRequired.AuthErrors[0].Fix)
		assert.Equal(t, "amazon", out.ActionRequired.AuthErrors[0].Provider)
		assert.Equal(t, "missing", out.ActionRequired.AuthErrors[0].Account)
	})

	t.Run("non-auth order error yields ExitCodeError", func(t *testing.T) {
		res := &sync.Result{
			ErrorCount: 1,
			Errors:     []error{errors.New("order 123: unexpected parse failure")},
		}
		assert.Equal(t, ExitCodeError, exitCodeForProviderSync(res, "walmart"))
	})

	t.Run("Walmart refund MonarchAdapter HTTP 401 yields ExitCodeAuth and monarch_auth JSON alert", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"error":"expired"}`, http.StatusUnauthorized)
		}))
		defer srv.Close()

		mClient, err := monarch.NewClient(&monarch.ClientOptions{
			BaseURL:    srv.URL,
			HTTPClient: srv.Client(),
			Cookie:     "sessionid=expired; csrftoken=csrf",
		})
		require.NoError(t, err)

		adapter := clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{})
		notes := "Refund"
		writeErr := adapter.UpdateTransaction(context.Background(), "txn-ref", &monarch.UpdateTransactionParams{Notes: &notes})
		require.Error(t, writeErr)

		orderErr := fmt.Errorf("order WM-REF (2026-12-10, $15.00): refund update transaction error: %w", writeErr)
		res := &sync.Result{
			ErrorCount: 1,
			Errors:     []error{orderErr},
		}
		assert.Equal(t, ExitCodeAuth, exitCodeForProviderSync(res, "walmart"))

		out, err := buildProviderSyncJSONOutput(targets.Target{Provider: "walmart"}, "", SyncFlags{JSON: true}, res, nil, now, 0)
		require.NoError(t, err)
		assert.False(t, out.OK)
		require.Len(t, out.ActionRequired.AuthErrors, 1)
		assert.Equal(t, "monarch_auth", out.ActionRequired.AuthErrors[0].Kind)
	})

	t.Run("Amazon ErrSignInRequired vs ErrBlocked exit codes and JSON auth_errors", func(t *testing.T) {
		signInErr := fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrSignInRequired)
		blockedErr := fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrBlocked)

		assert.Equal(t, ExitCodeAuth, exitCodeForError(signInErr, "amazon"))
		assert.Equal(t, ExitCodeError, exitCodeForError(blockedErr, "amazon"))

		signInSE := classifyCLIError(signInErr, "amazon", "wife", "", "sync")
		require.NotNil(t, signInSE)
		assert.Equal(t, "provider_auth", signInSE.Kind)
		assert.Equal(t, "itemize amazon setup -account wife", signInSE.Fix)

		blockedSE := classifyCLIError(blockedErr, "amazon", "wife", "", "sync")
		require.NotNil(t, blockedSE)
		assert.Equal(t, "provider_blocked", blockedSE.Kind)
		assert.Empty(t, blockedSE.Fix)

		blockedMulti := &sync.MultiRunResult{
			Targets: []sync.TargetRunResult{
				{
					Target: targets.Target{Provider: "amazon", Account: "wife", DisplayName: "Amazon (wife)", Configured: true},
					Err:    blockedErr,
				},
			},
			FailedTargets: 1,
		}
		assert.Equal(t, ExitCodeError, exitCodeForMultiSync(blockedMulti))
		blockedOut, err := buildMultiSyncJSONOutput(cfg, MultiSyncFlags{DryRun: true, JSON: true}, blockedMulti, nil, now, time.Second)
		require.NoError(t, err)
		assert.Empty(t, blockedOut.ActionRequired.AuthErrors)
		require.Len(t, blockedOut.Targets, 1)
		require.NotNil(t, blockedOut.Targets[0].Error)
		assert.Equal(t, "provider_blocked", blockedOut.Targets[0].Error.Kind)
		assert.Empty(t, blockedOut.Targets[0].Error.Fix)

		signInMulti := &sync.MultiRunResult{
			Targets: []sync.TargetRunResult{
				{
					Target:  targets.Target{Provider: "amazon", Account: "wife", DisplayName: "Amazon (wife)", Configured: true},
					Err:     signInErr,
					FixHint: "itemize amazon setup -account wife",
				},
			},
			FailedTargets: 1,
		}
		assert.Equal(t, ExitCodeAuth, exitCodeForMultiSync(signInMulti))
		signInOut, err := buildMultiSyncJSONOutput(cfg, MultiSyncFlags{DryRun: true, JSON: true}, signInMulti, nil, now, time.Second)
		require.NoError(t, err)
		require.Len(t, signInOut.ActionRequired.AuthErrors, 1)
		assert.Equal(t, "provider_auth", signInOut.ActionRequired.AuthErrors[0].Kind)
		assert.Equal(t, "itemize amazon setup -account wife", signInOut.ActionRequired.AuthErrors[0].Fix)
	})

	t.Run("provider error containing monarch auth yields ExitCodeAuth", func(t *testing.T) {
		authErr := errors.Join(sync.ErrMonarchAuth, errors.New("401"))
		res := &sync.Result{
			ErrorCount:     1,
			Errors:         []error{authErr},
			NonOrderErrors: []error{authErr},
		}
		assert.Equal(t, ExitCodeAuth, exitCodeForProviderSync(res, "walmart"))

		out, err := buildProviderSyncJSONOutput(targets.Target{Provider: "walmart"}, "", SyncFlags{JSON: true}, res, nil, now, 0)
		require.NoError(t, err)
		assert.False(t, out.OK)
		require.Len(t, out.ActionRequired.AuthErrors, 1)
		assert.Equal(t, "monarch_auth", out.ActionRequired.AuthErrors[0].Kind)

		multi := &sync.MultiRunResult{
			Targets: []sync.TargetRunResult{
				{
					Target: targets.Target{Provider: "walmart", DisplayName: "Walmart", Configured: true},
					Result: res,
				},
			},
			TotalOrderErrors: 1,
		}
		assert.Equal(t, ExitCodeAuth, exitCodeForMultiSync(multi))
		multiOut, err := buildMultiSyncJSONOutput(cfg, MultiSyncFlags{JSON: true}, multi, nil, now, 0)
		require.NoError(t, err)
		assert.False(t, multiOut.OK)
		require.Len(t, multiOut.ActionRequired.AuthErrors, 1)
		assert.Equal(t, "monarch_auth", multiOut.ActionRequired.AuthErrors[0].Kind)
	})

	t.Run("distinct Amazon account_key preserves cookies.json vs cookies-default.json identity", func(t *testing.T) {
		multi := &sync.MultiRunResult{
			Targets: []sync.TargetRunResult{
				{
					Target: targets.Target{Provider: "amazon", Account: "", DisplayName: "Amazon (default)", Configured: true},
					Result: &sync.Result{
						ReviewThreshold: 0.75,
						OrderReports: []sync.OrderReport{
							{
								OrderID:    "AMZ-LEGACY",
								OrderDate:  now,
								OrderTotal: 10,
								Outcome:    sync.OutcomeUnmatched,
								Reason:     "no match",
							},
						},
					},
				},
				{
					Target: targets.Target{Provider: "amazon", Account: "default", DisplayName: "Amazon (default)", Configured: true},
					Result: &sync.Result{
						ReviewThreshold: 0.75,
						OrderReports: []sync.OrderReport{
							{
								OrderID:       "AMZ-NAMED",
								OrderDate:     now,
								OrderTotal:    20,
								Outcome:       sync.OutcomeProcessed,
								TransactionID: "tx-named",
								Splits: []sync.SplitReport{{
									CategoryName: "Shopping",
									Amount:       -20,
									Items:        []sync.ItemReport{{Name: "Cable", Price: 20, Quantity: 1, Source: categorizer.SourceLLM, Confidence: 0.3}},
								}},
							},
						},
					},
				},
			},
		}

		out, err := buildMultiSyncJSONOutput(cfg, MultiSyncFlags{DryRun: true, JSON: true}, multi, nil, now, 0)
		require.NoError(t, err)
		require.Len(t, out.Targets, 2)
		assert.Equal(t, "default", out.Targets[0].Account)
		assert.Equal(t, "", out.Targets[0].AccountKey)
		assert.Equal(t, "default", out.Targets[1].Account)
		assert.Equal(t, "default", out.Targets[1].AccountKey)
		require.Len(t, out.ActionRequired.Unmatched, 1)
		assert.Equal(t, "", out.ActionRequired.Unmatched[0].AccountKey)
		require.Len(t, out.ActionRequired.ReviewItems, 1)
		assert.Equal(t, "default", out.ActionRequired.ReviewItems[0].AccountKey)
	})

	t.Run("HasJSONFlag detects json flag forms", func(t *testing.T) {
		assert.True(t, HasJSONFlag([]string{"-days", "7", "-json"}))
		assert.True(t, HasJSONFlag([]string{"--json=true"}))
		assert.False(t, HasJSONFlag([]string{"-days", "7"}))
	})

	t.Run("stale unmatched query error propagates into JSON outputs", func(t *testing.T) {
		errRepo := failingUnmatchedRepo{MockRepository: storage.NewMockRepository(), err: errors.New("sqlite disk i/o error")}
		provOut, provErr := buildProviderSyncJSONOutput(targets.Target{Provider: "walmart"}, "", SyncFlags{LookbackDays: 14, JSON: true}, &sync.Result{ProcessedCount: 1}, errRepo, now, 0)
		require.Error(t, provErr)
		assert.False(t, provOut.OK)
		require.NotNil(t, provOut.Error)
		assert.Equal(t, "stale_unmatched", provOut.Error.Stage)
		assert.Contains(t, provOut.Error.Message, "sqlite disk i/o error")
		assert.NotEmpty(t, provOut.Errors)

		multi := &sync.MultiRunResult{
			Targets: []sync.TargetRunResult{{
				Target: targets.Target{Provider: "walmart", DisplayName: "Walmart", Configured: true, LookbackDays: 14},
				Result: &sync.Result{ProcessedCount: 1},
			}},
		}
		multiOut, multiErr := buildMultiSyncJSONOutput(cfg, MultiSyncFlags{JSON: true}, multi, errRepo, now, 0)
		require.Error(t, multiErr)
		assert.False(t, multiOut.OK)
		require.NotNil(t, multiOut.Error)
		assert.Equal(t, "stale_unmatched", multiOut.Error.Stage)
		assert.Contains(t, multiOut.Error.Message, "sqlite disk i/o error")
	})

	t.Run("partial stale unmatched error preserves healthy targets alerts", func(t *testing.T) {
		seedRepo := storage.NewMockRepository()
		require.NoError(t, seedRepo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "COSTCO-STALE-OK",
			Provider:   "costco",
			OrderDate:  now.AddDate(0, 0, -20),
			OrderTotal: 99.00,
			Reason:     "no matching transaction found",
		}))
		partialRepo := selectiveFailingUnmatchedRepo{
			MockRepository: seedRepo,
			failProvider:   "walmart",
			err:            errors.New("walmart query failed"),
		}

		items, err := collectStaleUnmatched(partialRepo, []StaleTargetScope{
			{Provider: "walmart", LookbackDays: 14},
			{Provider: "costco", LookbackDays: 14},
		}, now)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "walmart query failed")
		require.Len(t, items, 1)
		assert.Equal(t, "COSTCO-STALE-OK", items[0].order.OrderID)

		multi := &sync.MultiRunResult{
			Targets: []sync.TargetRunResult{
				{
					Target: targets.Target{Provider: "walmart", DisplayName: "Walmart", Configured: true, LookbackDays: 14},
					Result: &sync.Result{ProcessedCount: 1},
				},
				{
					Target: targets.Target{Provider: "costco", DisplayName: "Costco", Configured: true, LookbackDays: 14},
					Result: &sync.Result{ProcessedCount: 1},
				},
			},
		}
		multiOut, multiErr := buildMultiSyncJSONOutput(cfg, MultiSyncFlags{JSON: true}, multi, partialRepo, now, 0)
		require.Error(t, multiErr)
		assert.False(t, multiOut.OK)
		require.NotNil(t, multiOut.Error)
		assert.Equal(t, "stale_unmatched", multiOut.Error.Stage)
		require.Len(t, multiOut.ActionRequired.StaleUnmatched, 1)
		assert.Equal(t, "COSTCO-STALE-OK", multiOut.ActionRequired.StaleUnmatched[0].OrderID)
	})

	t.Run("amazon stale unmatched includes legacy blank and default accounts without leaking named accounts", func(t *testing.T) {
		amzRepo := storage.NewMockRepository()
		require.NoError(t, amzRepo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "AMZ-LEGACY-BLANK",
			Provider:   "amazon",
			Account:    "",
			OrderDate:  now.AddDate(0, 0, -20),
			OrderTotal: 15.00,
			Reason:     "no match",
		}))
		require.NoError(t, amzRepo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "AMZ-DEFAULT",
			Provider:   "amazon",
			Account:    "default",
			OrderDate:  now.AddDate(0, 0, -10),
			OrderTotal: 25.00,
			Reason:     "no match",
		}))
		require.NoError(t, amzRepo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "AMZ-WIFE",
			Provider:   "amazon",
			Account:    "wife",
			OrderDate:  now.AddDate(0, 0, -20),
			OrderTotal: 35.00,
			Reason:     "no match",
		}))

		provOut, provErr := buildProviderSyncJSONOutput(targets.Target{Provider: "amazon"}, "", SyncFlags{LookbackDays: 14, JSON: true}, &sync.Result{ProcessedCount: 1}, amzRepo, now, 0)
		require.NoError(t, provErr)
		require.Len(t, provOut.ActionRequired.StaleUnmatched, 2)
		assert.Equal(t, "AMZ-LEGACY-BLANK", provOut.ActionRequired.StaleUnmatched[0].OrderID)
		assert.Equal(t, "AMZ-DEFAULT", provOut.ActionRequired.StaleUnmatched[1].OrderID)

		wifeOut, wifeErr := buildProviderSyncJSONOutput(targets.Target{Provider: "amazon", Account: "wife"}, "", SyncFlags{LookbackDays: 14, JSON: true}, &sync.Result{ProcessedCount: 1}, amzRepo, now, 0)
		require.NoError(t, wifeErr)
		require.Len(t, wifeOut.ActionRequired.StaleUnmatched, 1)
		assert.Equal(t, "AMZ-WIFE", wifeOut.ActionRequired.StaleUnmatched[0].OrderID)

		multiAnonOnly := &sync.MultiRunResult{
			Targets: []sync.TargetRunResult{{
				Target: targets.Target{Provider: "amazon", Account: "", DisplayName: "Amazon (default)", Configured: true, LookbackDays: 14},
				Result: &sync.Result{ProcessedCount: 1},
			}},
		}
		multiOut, multiErr := buildMultiSyncJSONOutput(cfg, MultiSyncFlags{JSON: true}, multiAnonOnly, amzRepo, now, 0)
		require.NoError(t, multiErr)
		require.Len(t, multiOut.ActionRequired.StaleUnmatched, 2)
		assert.Equal(t, "AMZ-LEGACY-BLANK", multiOut.ActionRequired.StaleUnmatched[0].OrderID)
		assert.Equal(t, "AMZ-DEFAULT", multiOut.ActionRequired.StaleUnmatched[1].OrderID)

		multiWithExplicitDefault := &sync.MultiRunResult{
			Targets: []sync.TargetRunResult{
				{
					Target: targets.Target{Provider: "amazon", Account: "", DisplayName: "Amazon (default)", Configured: true, LookbackDays: 7},
					Result: &sync.Result{ProcessedCount: 1},
				},
				{
					Target: targets.Target{Provider: "amazon", Account: "default", DisplayName: "Amazon (default)", Configured: true, LookbackDays: 14},
					Result: &sync.Result{ProcessedCount: 1},
				},
			},
		}
		splitOut, splitErr := buildMultiSyncJSONOutput(cfg, MultiSyncFlags{JSON: true}, multiWithExplicitDefault, amzRepo, now, 0)
		require.NoError(t, splitErr)
		require.Len(t, splitOut.ActionRequired.StaleUnmatched, 2)
		assert.Equal(t, "AMZ-LEGACY-BLANK", splitOut.ActionRequired.StaleUnmatched[0].OrderID)
		assert.True(t, splitOut.ActionRequired.StaleUnmatched[0].OutsideLookback)
		assert.Equal(t, "AMZ-DEFAULT", splitOut.ActionRequired.StaleUnmatched[1].OrderID)
		assert.False(t, splitOut.ActionRequired.StaleUnmatched[1].OutsideLookback)

		multiWithCapitalDefault := &sync.MultiRunResult{
			Targets: []sync.TargetRunResult{
				{
					Target: targets.Target{Provider: "amazon", Account: "", DisplayName: "Amazon (default)", Configured: true, LookbackDays: 14},
					Result: &sync.Result{ProcessedCount: 1},
				},
				{
					Target: targets.Target{Provider: "amazon", Account: "Default", DisplayName: "Amazon (Default)", Configured: true, LookbackDays: 14},
					Result: &sync.Result{ProcessedCount: 1},
				},
			},
		}
		capOut, capErr := buildMultiSyncJSONOutput(cfg, MultiSyncFlags{JSON: true}, multiWithCapitalDefault, amzRepo, now, 0)
		require.NoError(t, capErr)
		require.Len(t, capOut.ActionRequired.StaleUnmatched, 2)
		assert.Equal(t, "AMZ-LEGACY-BLANK", capOut.ActionRequired.StaleUnmatched[0].OrderID)
		assert.Equal(t, "AMZ-DEFAULT", capOut.ActionRequired.StaleUnmatched[1].OrderID)
	})
}

type failingUnmatchedRepo struct {
	*storage.MockRepository
	err error
}

func (f failingUnmatchedRepo) ListUnmatchedOrders(_ storage.UnmatchedFilter) ([]storage.UnmatchedOrder, error) {
	return nil, f.err
}

type selectiveFailingUnmatchedRepo struct {
	*storage.MockRepository
	failProvider string
	err          error
}

func (s selectiveFailingUnmatchedRepo) ListUnmatchedOrders(filter storage.UnmatchedFilter) ([]storage.UnmatchedOrder, error) {
	if filter.Provider == s.failProvider {
		return nil, s.err
	}
	return s.MockRepository.ListUnmatchedOrders(filter)
}

// Issue #275: when both Costco lookups fail, Provider.FetchOrders joins the two
// errors and the orchestrator wraps them as a failed fetch. An expired login must
// then surface as ExitCodeAuth, not a clean zero-order exit.
func TestExitCodeForError_CostcoBothLookupsFail(t *testing.T) {
	fetchFailure := func(online, receipts error) error {
		joined := errors.Join(
			fmt.Errorf("failed to get online orders: %w", online),
			fmt.Errorf("failed to get receipts: %w", receipts),
		)
		return fmt.Errorf("failed to fetch orders: %w", joined)
	}

	t.Run("auth errors from both lookups exit 3", func(t *testing.T) {
		authErr := &costcogo.AuthError{StatusCode: 401, Description: "token expired"}
		err := fetchFailure(authErr, authErr)
		require.ErrorIs(t, err, costcogo.ErrAuth)
		assert.Equal(t, ExitCodeAuth, exitCodeForError(err, "costco"))
	})

	t.Run("non-auth failures from both lookups exit 1", func(t *testing.T) {
		err := fetchFailure(errors.New("connection reset by peer"), errors.New("connection reset by peer"))
		assert.Equal(t, ExitCodeError, exitCodeForError(err, "costco"))
	})
}

func TestExitCodeForError_CostcoFailFastAndMissingToken(t *testing.T) {
	t.Run("single fail-fast auth error exits 3", func(t *testing.T) {
		err := fmt.Errorf("failed to fetch orders: %w",
			fmt.Errorf("failed to get online orders: %w", &costcogo.AuthError{StatusCode: 401, Description: "token expired"}),
		)
		assert.Equal(t, ExitCodeAuth, exitCodeForError(err, "costco"))
	})

	t.Run("missing-token AuthError with config-like wording still exits 3", func(t *testing.T) {
		err := fmt.Errorf("failed to fetch orders: %w",
			fmt.Errorf("failed to get online orders: %w", &costcogo.AuthError{StatusCode: 0, Description: "refresh token not set"}),
		)
		assert.Equal(t, ExitCodeAuth, exitCodeForError(err, "costco"))
	})

	t.Run("joined timeout and 401 classifies as canceled and exits 1", func(t *testing.T) {
		err := errors.Join(
			fmt.Errorf("failed to get online orders: %w", context.DeadlineExceeded),
			fmt.Errorf("failed to get receipts: %w", &costcogo.AuthError{StatusCode: 401, Description: "token expired"}),
		)
		assert.Equal(t, ExitCodeError, exitCodeForError(err, "costco"))
	})
}

// Issue #283: when only one Costco lookup fails, the orchestrator records the
// provider's partial error on the Result. The run must still exit non-zero and
// the failure must be visible in JSON output and multi-target exit codes.
func TestPartialFetchFailure_CostcoExitCodeAndJSON(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	partialResult := func(cause error) *sync.Result {
		partial := fmt.Errorf("failed to get receipts: %w", cause)
		return &sync.Result{
			ErrorCount:     1,
			Errors:         []error{partial},
			NonOrderErrors: []error{partial},
			FetchSummary:   sync.FetchSummary{OrdersFetched: 0},
		}
	}

	t.Run("non-auth partial failure exits 1 and is not OK", func(t *testing.T) {
		res := partialResult(errors.New("decode receipts: unexpected shape"))
		assert.Equal(t, ExitCodeError, exitCodeForProviderSync(res, "costco"))

		out, err := buildProviderSyncJSONOutput(targets.Target{Provider: "costco"}, "", SyncFlags{JSON: true}, res, nil, now, 0)
		require.NoError(t, err)
		assert.False(t, out.OK, "a zero-order run with a partial failure must not look clean")
		require.Len(t, out.Errors, 1)
		assert.Contains(t, out.Errors[0], "failed to get receipts")
		assert.Empty(t, out.ActionRequired.AuthErrors)

		multi := &sync.MultiRunResult{
			Targets: []sync.TargetRunResult{{
				Target: targets.Target{Provider: "costco", DisplayName: "Costco", Configured: true},
				Result: res,
			}},
			TotalOrderErrors: res.ErrorCount,
		}
		assert.Equal(t, ExitCodeError, exitCodeForMultiSync(multi))
	})

	t.Run("auth partial failure exits 3 and lists the auth error", func(t *testing.T) {
		res := partialResult(&costcogo.AuthError{StatusCode: 401, Description: "token expired"})
		require.ErrorIs(t, res.Errors[0], costcogo.ErrAuth)
		assert.Equal(t, ExitCodeAuth, exitCodeForProviderSync(res, "costco"))

		out, err := buildProviderSyncJSONOutput(targets.Target{Provider: "costco"}, "", SyncFlags{JSON: true}, res, nil, now, 0)
		require.NoError(t, err)
		assert.False(t, out.OK)
		require.Len(t, out.ActionRequired.AuthErrors, 1)

		multi := &sync.MultiRunResult{
			Targets: []sync.TargetRunResult{{
				Target: targets.Target{Provider: "costco", DisplayName: "Costco", Configured: true},
				Result: res,
			}},
			TotalOrderErrors: res.ErrorCount,
		}
		assert.Equal(t, ExitCodeAuth, exitCodeForMultiSync(multi))
	})

	t.Run("summary shows the failure instead of a clean empty run", func(t *testing.T) {
		res := partialResult(errors.New("decode receipts: unexpected shape"))
		var buf bytes.Buffer
		FprintSyncSummary(&buf, res, nil, false, false)
		assert.Contains(t, buf.String(), "Errors=1")
		assert.Contains(t, buf.String(), "failed to get receipts")
	})
}
