package cli

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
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
		assert.Contains(t, err.Error(), "single-provider commands")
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
	assert.Contains(t, buf.String(), "Categorization: 0 llm · 0 cache · 0 rules · 3 unassigned (1 low-confidence <0.46)")
}

func TestRunMultiSyncWithDeps_SharesUsedTransactionsPerProviderAndAggregates(t *testing.T) {
	cfg := &config.Config{}
	var buf bytes.Buffer

	var wifeSawPersonalTx bool
	var costcoSawAmazonTx bool

	res, err := RunMultiSyncWithDeps(
		context.Background(),
		cfg,
		MultiSyncFlags{DryRun: true},
		nil,
		MultiSyncDeps{
			Discover: func(_ *config.Config) (targets.Discovery, error) {
				return targets.Discovery{
					HasCostco:      true,
					AmazonAccounts: []string{"personal", "wife"},
				}, nil
			},
			Preflight: func(_ context.Context) (sync.PreflightSummary, error) {
				return sync.PreflightSummary{TotalCategories: 40, EligibleCategories: 30}, nil
			},
			RunTarget: func(_ context.Context, target targets.Target, sharedUsedTxIDs map[string]bool) (*sync.Result, error) {
				switch target.DisplayName {
				case "Costco":
					costcoSawAmazonTx = sharedUsedTxIDs["tx_amz_1"]
					sharedUsedTxIDs["tx_costco_1"] = true
					return &sync.Result{ProcessedCount: 1}, nil
				case "Amazon (personal)":
					sharedUsedTxIDs["tx_amz_1"] = true
					return &sync.Result{ProcessedCount: 2}, nil
				case "Amazon (wife)":
					wifeSawPersonalTx = sharedUsedTxIDs["tx_amz_1"]
					return &sync.Result{ProcessedCount: 1}, nil
				default:
					return nil, errors.New("unexpected target")
				}
			},
		},
		&buf,
	)

	require.NoError(t, err)
	assert.True(t, wifeSawPersonalTx, "second account of same provider must share usedTransactionIDs")
	assert.False(t, costcoSawAmazonTx, "different providers keep independent usedTransactionIDs maps")
	assert.Equal(t, 4, res.TotalProcessed)
	assert.Contains(t, buf.String(), "Combined Sync Summary (DRY-RUN)")
}
