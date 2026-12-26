package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseMultiSyncFlags_OverridesAndValidation(t *testing.T) {
	t.Run("defaults leave DaysOverride and MaxOverride nil", func(t *testing.T) {
		flags, err := ParseMultiSyncFlags([]string{"-dry-run"}, nil)
		require.NoError(t, err)
		assert.True(t, flags.DryRun)
		assert.Nil(t, flags.DaysOverride)
		assert.Nil(t, flags.MaxOverride)
	})

	t.Run("explicit -days and -max populate pointers", func(t *testing.T) {
		flags, err := ParseMultiSyncFlags([]string{"-days", "7", "-max", "3", "-providers", "costco,amazon:wife", "-fail-fast"}, nil)
		require.NoError(t, err)
		require.NotNil(t, flags.DaysOverride)
		assert.Equal(t, 7, *flags.DaysOverride)
		require.NotNil(t, flags.MaxOverride)
		assert.Equal(t, 3, *flags.MaxOverride)
		assert.Equal(t, "costco,amazon:wife", flags.Providers)
		assert.True(t, flags.FailFast)
	})

	t.Run("rejects -order-id with clear guidance", func(t *testing.T) {
		_, err := ParseMultiSyncFlags([]string{"-order-id", "112-1234567-1234567"}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "amazon, target, homedepot, and costco")
	})

	t.Run("rejects positional arguments and invalid days", func(t *testing.T) {
		_, err := ParseMultiSyncFlags([]string{"costco"}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected positional arguments")

		_, err = ParseMultiSyncFlags([]string{"-days", "0"}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "-days must be greater than 0")
	})
}

func TestCombinedSyncSummaryAndBanners_Output(t *testing.T) {
	var buf bytes.Buffer

	runnable := []targets.Target{
		{Provider: "costco", DisplayName: "Costco"},
		{Provider: "amazon", Account: "personal", DisplayName: "Amazon (personal)"},
		{Provider: "target", Account: "default", DisplayName: "Target (default)"},
	}
	FprintMultiSyncHeader(&buf, true, runnable)
	FprintMultiPreflight(&buf, sync.PreflightSummary{TotalCategories: 46, EligibleCategories: 33})
	FprintTargetSectionDivider(&buf, "Costco")

	multiRes := &sync.MultiRunResult{
		Targets: []sync.TargetRunResult{
			{
				Target: runnable[0],
				Result: &sync.Result{ProcessedCount: 3},
			},
			{
				Target: runnable[1],
				Result: &sync.Result{ProcessedCount: 2, PendingCount: 1, SkippedCount: 5},
			},
			{
				Target:  runnable[2],
				Err:     errors.New("login expired"),
				FixHint: "itemize target set-session -account default",
			},
		},
		Skipped: []targets.SkippedTarget{
			{Provider: "walmart", DisplayName: "Walmart", Reason: targets.SkipNotConfigured},
		},
		TotalProcessed: 5,
		TotalPending:   1,
		TotalSkipped:   4,
		FailedTargets:  1,
		Sources:        sync.SourceCounts{LLM: 4, Cache: 47, Rules: 2},
	}

	FprintCombinedSyncSummary(&buf, multiRes, nil, true)
	got := buf.String()

	assert.Contains(t, got, "itemize sync (DRY-RUN) · 3 targets: Costco, Amazon (personal), Target (default)")
	assert.Contains(t, got, "Preflight: Monarch OK (33/46 categories eligible)")
	assert.Contains(t, got, "── Costco ──")
	assert.Contains(t, got, "Combined Sync Summary (DRY-RUN)")
	assert.Contains(t, got, "Costco")
	assert.Contains(t, got, "Amazon (personal)")
	assert.Contains(t, got, "error: login expired")
	assert.Contains(t, got, "skipped (not configured)")
	assert.Contains(t, got, "Totals: Processed=5 Pending=1 Skipped=4 Errors=0 (1 target failed)")
	assert.Contains(t, got, "Categorization: 4 llm · 47 cache · 2 rules")
	assert.Contains(t, got, "Fix: itemize target set-session -account default")
	assert.NotContains(t, got, "\033[")

	// Combined summary with unassigned items and custom ReviewThreshold
	buf.Reset()
	multiRes.ReviewThreshold = 0.46
	multiRes.Sources = sync.SourceCounts{Unassigned: 3, LowConfidence: 1}
	FprintCombinedSyncSummary(&buf, multiRes, nil, true)
	assert.Contains(t, buf.String(), "Categorization: 0 llm · 0 cache · 0 rules · 3 unassigned (1 for review / <0.46)")
}

func TestRunMultiSyncWithDeps_SharesUsedTransactionsPerProviderAndAggregates(t *testing.T) {
	cfg := &config.Config{}
	var buf bytes.Buffer

	var costcoClaims, personalClaims, wifeClaims *sync.TransactionClaims

	res, err := RunMultiSyncWithDeps(
		context.Background(),
		cfg,
		MultiSyncFlags{DryRun: true},
		nil,
		MultiSyncDeps{
			Discover: func(_ *config.Config) (targets.Discovery, error) {
				return targets.Discovery{
					CostcoAccounts: []string{""},
					AmazonAccounts: []string{"personal", "wife"},
				}, nil
			},
			Preflight: func(_ context.Context) (sync.PreflightSummary, error) {
				return sync.PreflightSummary{TotalCategories: 40, EligibleCategories: 30}, nil
			},
			RunTarget: func(_ context.Context, target targets.Target, claims *sync.TransactionClaims) (*sync.Result, error) {
				switch target.DisplayName {
				case "Costco (default)":
					costcoClaims = claims
					return &sync.Result{ProcessedCount: 1}, nil
				case "Amazon (personal)":
					personalClaims = claims
					return &sync.Result{ProcessedCount: 2}, nil
				case "Amazon (wife)":
					wifeClaims = claims
					return &sync.Result{ProcessedCount: 1}, nil
				default:
					return nil, errors.New("unexpected target")
				}
			},
		},
		&buf,
	)

	require.NoError(t, err)
	require.NotNil(t, personalClaims)
	assert.Same(t, personalClaims, wifeClaims, "accounts of one provider must share their claims")
	assert.NotSame(t, personalClaims, costcoClaims, "different providers keep independent claims")
	assert.Equal(t, 4, res.TotalProcessed)
	assert.Contains(t, buf.String(), "Combined Sync Summary (DRY-RUN)")
}

func TestRunMultiSyncWithDeps_JSONOutput(t *testing.T) {
	now := time.Now().UTC()

	t.Run("clean success suppresses human output and emits valid JSON", func(t *testing.T) {
		var buf bytes.Buffer
		flags, err := ParseMultiSyncFlags([]string{"-dry-run", "-json"}, nil)
		require.NoError(t, err)
		assert.True(t, flags.JSON)

		res, err := RunMultiSyncWithDeps(
			context.Background(),
			&config.Config{},
			flags,
			nil,
			MultiSyncDeps{
				Discover: func(_ *config.Config) (targets.Discovery, error) {
					return targets.Discovery{CostcoAccounts: []string{""}}, nil
				},
				Preflight: func(_ context.Context) (sync.PreflightSummary, error) {
					return sync.PreflightSummary{TotalCategories: 25, EligibleCategories: 20}, nil
				},
				RunTarget: func(_ context.Context, _ targets.Target, _ *sync.TransactionClaims) (*sync.Result, error) {
					return &sync.Result{
						RunID:          7,
						ProcessedCount: 1,
						FetchSummary:   sync.FetchSummary{OrdersFetched: 1, Owner: "Erick"},
						Sources:        sync.SourceCounts{Rules: 1},
						OrderReports: []sync.OrderReport{
							{
								OrderID:       "C-100",
								OrderDate:     now,
								OrderTotal:    42.50,
								Outcome:       sync.OutcomeProcessed,
								TransactionID: "tx-100",
								Splits: []sync.SplitReport{
									{CategoryID: "cat-1", CategoryName: "Groceries", Amount: -42.50},
								},
							},
						},
					}, nil
				},
			},
			&buf,
		)
		require.NoError(t, err)
		require.NotNil(t, res)

		var payload MultiSyncJSONOutput
		require.NoError(t, json.Unmarshal(buf.Bytes(), &payload), "stdout must be strictly valid JSON: %s", buf.String())
		assert.True(t, payload.OK)
		assert.Equal(t, "sync", payload.Command)
		assert.True(t, payload.DryRun)
		require.NotNil(t, payload.Preflight)
		assert.Equal(t, 20, payload.Preflight.EligibleCategories)
		assert.Equal(t, 1, payload.Summary.TargetsRun)
		assert.Equal(t, 0, payload.Summary.TargetsFailed)
		assert.Equal(t, 1, payload.Summary.Processed)
		require.Len(t, payload.Targets, 1)
		assert.Equal(t, "Erick", payload.Targets[0].Owner)
		assert.Equal(t, int64(7), payload.Targets[0].RunID)
		assert.Empty(t, payload.ActionRequired.AuthErrors)
		assert.Empty(t, payload.ActionRequired.ReviewItems)
		assert.Empty(t, payload.ActionRequired.Unmatched)
		assert.Empty(t, payload.ActionRequired.StaleUnmatched)
	})

	t.Run("partial target auth failure, low-confidence items, unmatched, and stale unmatched", func(t *testing.T) {
		repo := storage.NewMockRepository()
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:     "COSTCO-STALE-1",
			Provider:    "costco",
			OrderDate:   now.AddDate(0, 0, -25),
			OrderTotal:  99.00,
			Reason:      "no matching transaction found",
			FirstSeenAt: now.AddDate(0, 0, -24),
			LastSeenAt:  now.AddDate(0, 0, -2),
		}))

		var buf bytes.Buffer
		flags := MultiSyncFlags{DryRun: true, JSON: true}
		res, err := RunMultiSyncWithDeps(
			context.Background(),
			&config.Config{},
			flags,
			repo,
			MultiSyncDeps{
				Discover: func(_ *config.Config) (targets.Discovery, error) {
					return targets.Discovery{CostcoAccounts: []string{""}, HasWalmart: true}, nil
				},
				Preflight: func(_ context.Context) (sync.PreflightSummary, error) {
					return sync.PreflightSummary{TotalCategories: 25, EligibleCategories: 20}, nil
				},
				RunTarget: func(_ context.Context, target targets.Target, _ *sync.TransactionClaims) (*sync.Result, error) {
					if target.Provider == "walmart" {
						return nil, errors.New("walmart session cookie expired")
					}
					return &sync.Result{
						RunID:           8,
						ProcessedCount:  1,
						SkippedCount:    1,
						UnmatchedCount:  1,
						ReviewThreshold: 0.75,
						FetchSummary:    sync.FetchSummary{OrdersFetched: 2},
						Sources:         sync.SourceCounts{LLM: 1, LowConfidence: 1},
						OrderReports: []sync.OrderReport{
							{
								OrderID:       "C-200",
								OrderDate:     now.AddDate(0, 0, -1),
								OrderTotal:    19.99,
								Outcome:       sync.OutcomeProcessed,
								TransactionID: "tx-200",
								Splits: []sync.SplitReport{
									{
										CategoryID:   "cat-home",
										CategoryName: "Household",
										Amount:       -19.99,
										Items: []sync.ItemReport{
											{Name: "Unknown Item", Price: 19.99, Quantity: 1, Source: categorizer.SourceLLM, Confidence: 0.40},
										},
									},
								},
							},
							{
								OrderID:    "C-201",
								OrderDate:  now.AddDate(0, 0, -7),
								OrderTotal: 15.00,
								Outcome:    sync.OutcomeUnmatched,
								Reason:     "no matching transaction found (7d old)",
							},
						},
					}, nil
				},
			},
			&buf,
		)
		require.NoError(t, err)
		assert.Equal(t, ExitCodeAuth, exitCodeForMultiSync(res))

		var payload MultiSyncJSONOutput
		require.NoError(t, json.Unmarshal(buf.Bytes(), &payload), "stdout must be strictly valid JSON: %s", buf.String())
		assert.False(t, payload.OK)
		assert.Equal(t, 2, payload.Summary.TargetsRun)
		assert.Equal(t, 1, payload.Summary.TargetsFailed)
		assert.Equal(t, 1, payload.Summary.Unmatched)
		require.Len(t, payload.ActionRequired.AuthErrors, 1)
		assert.Equal(t, "provider_auth", payload.ActionRequired.AuthErrors[0].Kind)
		assert.Equal(t, "walmart", payload.ActionRequired.AuthErrors[0].Provider)
		require.Len(t, payload.ActionRequired.ReviewItems, 1)
		assert.Equal(t, "Unknown Item", payload.ActionRequired.ReviewItems[0].ItemName)
		require.Len(t, payload.ActionRequired.Unmatched, 1)
		assert.Equal(t, "C-201", payload.ActionRequired.Unmatched[0].OrderID)
		require.Len(t, payload.ActionRequired.StaleUnmatched, 1)
		assert.Equal(t, "COSTCO-STALE-1", payload.ActionRequired.StaleUnmatched[0].OrderID)
		assert.True(t, payload.ActionRequired.StaleUnmatched[0].OutsideLookback)
	})

	t.Run("mid-run cancellation preserves completed target results in single JSON payload", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var buf bytes.Buffer
		res, err := RunMultiSyncWithDeps(
			ctx,
			&config.Config{},
			MultiSyncFlags{DryRun: true, JSON: true},
			nil,
			MultiSyncDeps{
				Discover: func(_ *config.Config) (targets.Discovery, error) {
					return targets.Discovery{CostcoAccounts: []string{""}, HasWalmart: true}, nil
				},
				Preflight: func(_ context.Context) (sync.PreflightSummary, error) {
					return sync.PreflightSummary{TotalCategories: 25, EligibleCategories: 20}, nil
				},
				RunTarget: func(_ context.Context, target targets.Target, _ *sync.TransactionClaims) (*sync.Result, error) {
					cancel()
					return &sync.Result{
						RunID:          11,
						ProcessedCount: 1,
						FetchSummary:   sync.FetchSummary{OrdersFetched: 1},
					}, nil
				},
			},
			&buf,
		)
		require.Error(t, err)
		var jwe *jsonWrittenError
		require.ErrorAs(t, err, &jwe)
		assert.Equal(t, ExitCodeError, jwe.exitCode)
		require.NotNil(t, res)
		require.Len(t, res.Targets, 1)

		var payload MultiSyncJSONOutput
		require.NoError(t, json.Unmarshal(buf.Bytes(), &payload))
		assert.False(t, payload.OK)
		assert.Equal(t, 1, payload.Summary.TargetsRun)
		assert.Equal(t, 1, payload.Summary.Processed)
		require.Len(t, payload.Targets, 1)
		assert.Equal(t, "costco", payload.Targets[0].Provider)
		require.NotNil(t, payload.Error)
		assert.Equal(t, "canceled", payload.Error.Kind)
	})

	t.Run("stale unmatched query error marks JSON failed and returns jsonWrittenError", func(t *testing.T) {
		errRepo := failingUnmatchedRepo{MockRepository: storage.NewMockRepository(), err: errors.New("db locked")}
		var buf bytes.Buffer
		res, err := RunMultiSyncWithDeps(
			context.Background(),
			&config.Config{},
			MultiSyncFlags{DryRun: true, JSON: true},
			errRepo,
			MultiSyncDeps{
				Discover: func(_ *config.Config) (targets.Discovery, error) {
					return targets.Discovery{CostcoAccounts: []string{""}}, nil
				},
				Preflight: func(_ context.Context) (sync.PreflightSummary, error) {
					return sync.PreflightSummary{TotalCategories: 10, EligibleCategories: 8}, nil
				},
				RunTarget: func(_ context.Context, _ targets.Target, _ *sync.TransactionClaims) (*sync.Result, error) {
					return &sync.Result{ProcessedCount: 1}, nil
				},
			},
			&buf,
		)
		require.Error(t, err)
		var jwe *jsonWrittenError
		require.ErrorAs(t, err, &jwe)
		assert.Equal(t, ExitCodeError, jwe.exitCode)
		require.NotNil(t, res)

		var payload MultiSyncJSONOutput
		require.NoError(t, json.Unmarshal(buf.Bytes(), &payload))
		assert.False(t, payload.OK)
		require.NotNil(t, payload.Error)
		assert.Equal(t, "stale_unmatched", payload.Error.Stage)
		assert.Contains(t, payload.Error.Message, "db locked")
	})
}

func TestFprintCombinedSyncSummary_ShowsUnmatchedColumnWhenPresent(t *testing.T) {
	t.Run("includes UNMATCHED column and 5-dash skipped rows when unmatched orders exist", func(t *testing.T) {
		var buf bytes.Buffer
		multiRes := &sync.MultiRunResult{
			Targets: []sync.TargetRunResult{
				{
					Target: targets.Target{Provider: "costco", DisplayName: "Costco"},
					Result: &sync.Result{ProcessedCount: 1, SkippedCount: 2},
				},
				{
					Target: targets.Target{Provider: "amazon", Account: "wife", DisplayName: "Amazon (wife)"},
					Result: &sync.Result{ProcessedCount: 0, PendingCount: 4, UnmatchedCount: 2, SkippedCount: 29},
				},
				{
					Target: targets.Target{Provider: "walmart", DisplayName: "Walmart"},
					Err:    errors.New("cookies expired"),
				},
			},
			Skipped: []targets.SkippedTarget{
				{Provider: "target", DisplayName: "Target", Reason: targets.SkipNotConfigured},
			},
			TotalProcessed: 1,
			TotalPending:   4,
			TotalUnmatched: 2,
			TotalSkipped:   25,
			FailedTargets:  1,
		}

		FprintCombinedSyncSummary(&buf, multiRes, nil, false)
		got := buf.String()

		assert.Contains(t, got, "TARGET              PROCESSED  PENDING  UNMATCHED  SKIPPED  ERRORS  STATUS")
		assert.Contains(t, got, "Amazon (wife)               0        4          2       23       0  ok")
		assert.Contains(t, got, "Walmart                     0        0          0        0       0  error: cookies expired")
		assert.Contains(t, got, "Target                      -        -          -        -       -  skipped (not configured)")
		assert.Contains(t, got, "Totals: Processed=1 Pending=4 Unmatched=2 Skipped=25 Errors=0 (1 target failed)")
	})

	t.Run("falls back to per-target UnmatchedCount when TotalUnmatched is unset", func(t *testing.T) {
		var buf bytes.Buffer
		multiRes := &sync.MultiRunResult{
			Targets: []sync.TargetRunResult{
				{
					Target: targets.Target{Provider: "amazon", Account: "wife", DisplayName: "Amazon (wife)"},
					Result: &sync.Result{PendingCount: 1, UnmatchedCount: 1, SkippedCount: 3},
				},
			},
			TotalPending: 1,
			TotalSkipped: 1,
		}

		FprintCombinedSyncSummary(&buf, multiRes, nil, false)
		got := buf.String()

		assert.Contains(t, got, "UNMATCHED")
		assert.Contains(t, got, "Amazon (wife)               0        1          1        1       0  ok")
		assert.Contains(t, got, "Totals: Processed=0 Pending=1 Unmatched=1 Skipped=1 Errors=0")
	})

	t.Run("omits UNMATCHED column when no target has unmatched orders", func(t *testing.T) {
		var buf bytes.Buffer
		multiRes := &sync.MultiRunResult{
			Targets: []sync.TargetRunResult{
				{
					Target: targets.Target{Provider: "costco", DisplayName: "Costco"},
					Result: &sync.Result{ProcessedCount: 1, SkippedCount: 2},
				},
			},
			Skipped: []targets.SkippedTarget{
				{Provider: "target", DisplayName: "Target", Reason: targets.SkipNotConfigured},
			},
			TotalProcessed: 1,
			TotalSkipped:   2,
		}

		FprintCombinedSyncSummary(&buf, multiRes, nil, false)
		got := buf.String()

		assert.NotContains(t, got, "UNMATCHED")
		assert.Contains(t, got, "TARGET              PROCESSED  PENDING  SKIPPED  ERRORS  STATUS")
		assert.Contains(t, got, "Target                      -        -        -       -  skipped (not configured)")
	})
}
