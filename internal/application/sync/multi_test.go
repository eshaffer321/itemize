package sync

import (
	"context"
	"errors"
	"testing"

	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunMulti_PreflightSequentialAggregationAndContinueOnError(t *testing.T) {
	runnable := []targets.Target{
		{Provider: targets.ProviderCostco, DisplayName: "Costco", Configured: true, LookbackDays: 7},
		{Provider: targets.ProviderTarget, Account: "default", DisplayName: "Target (default)", Configured: true, LookbackDays: 14},
		{Provider: targets.ProviderAmazon, Account: "personal", DisplayName: "Amazon (personal)", Configured: true, LookbackDays: 14},
	}
	skipped := []targets.SkippedTarget{
		{Provider: targets.ProviderWalmart, DisplayName: "Walmart", Reason: targets.SkipNotConfigured},
	}

	var order []string
	res, err := RunMulti(
		context.Background(),
		runnable,
		skipped,
		func(_ context.Context) (PreflightSummary, error) {
			order = append(order, "preflight")
			return PreflightSummary{TotalCategories: 46, EligibleCategories: 33}, nil
		},
		func(_ context.Context, target targets.Target) (*Result, error) {
			order = append(order, target.DisplayName)
			switch target.Provider {
			case targets.ProviderCostco:
				return &Result{
					ProcessedCount:  3,
					SkippedCount:    1,
					ReviewThreshold: 0.46,
					Sources:         SourceCounts{LLM: 2, Cache: 10, Rules: 1, Unassigned: 1},
				}, nil
			case targets.ProviderTarget:
				return nil, errors.New("login expired")
			case targets.ProviderAmazon:
				return &Result{
					ProcessedCount:       2,
					SkippedCount:         5, // includes 1 pending
					PendingCount:         1,
					ErrorCount:           1,
					RefundProcessedCount: 1,
					ReviewThreshold:      0.46,
					Sources:              SourceCounts{LLM: 2, Cache: 37, Rules: 1, Unassigned: 2, LowConfidence: 1},
				}, nil
			default:
				return nil, errors.New("unexpected")
			}
		},
		MultiRunOptions{},
	)

	require.NoError(t, err)
	assert.Equal(t, []string{"preflight", "Costco", "Target (default)", "Amazon (personal)"}, order)
	assert.Equal(t, 5, res.TotalProcessed)
	assert.Equal(t, 1, res.TotalPending)
	assert.Equal(t, 5, res.TotalSkipped) // 1 from Costco + (5-1) from Amazon
	assert.Equal(t, 1, res.TotalOrderErrors)
	assert.Equal(t, 1, res.TotalRefundProcessed)
	assert.Equal(t, 1, res.FailedTargets)
	assert.True(t, res.HasTargetFailures())
	assert.Equal(t, SourceCounts{LLM: 4, Cache: 47, Rules: 2, Unassigned: 3, LowConfidence: 1}, res.Sources)
	assert.Equal(t, 0.46, res.ReviewThreshold)
	assert.Equal(t, "itemize target set-session -account default", res.Targets[1].FixHint)
}

func TestRunMulti_FailFastAndPreflightFailureAndEmptyTargets(t *testing.T) {
	t.Run("empty runnable targets errors immediately", func(t *testing.T) {
		_, err := RunMulti(context.Background(), nil, nil, nil, nil, MultiRunOptions{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no runnable sync targets")
	})

	t.Run("preflight failure aborts before any target runs", func(t *testing.T) {
		targetCalled := false
		_, err := RunMulti(
			context.Background(),
			[]targets.Target{{Provider: "costco", DisplayName: "Costco", Configured: true}},
			nil,
			func(_ context.Context) (PreflightSummary, error) {
				return PreflightSummary{}, errors.New("401 unauthorized")
			},
			func(_ context.Context, _ targets.Target) (*Result, error) {
				targetCalled = true
				return &Result{}, nil
			},
			MultiRunOptions{},
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "monarch preflight failed")
		assert.False(t, targetCalled)
	})

	t.Run("fail-fast stops after first target error", func(t *testing.T) {
		runnable := []targets.Target{
			{Provider: "amazon", Account: "missing", DisplayName: "Amazon (missing)", Configured: false, UnconfiguredDetail: "cookies-missing.json not found"},
			{Provider: "costco", DisplayName: "Costco", Configured: true},
		}
		secondCalled := false
		res, err := RunMulti(
			context.Background(),
			runnable,
			nil,
			nil,
			func(_ context.Context, _ targets.Target) (*Result, error) {
				secondCalled = true
				return &Result{}, nil
			},
			MultiRunOptions{FailFast: true},
		)
		require.NoError(t, err)
		assert.False(t, secondCalled)
		require.Len(t, res.Targets, 1)
		assert.Equal(t, 1, res.FailedTargets)
		assert.Equal(t, "itemize amazon setup -account missing", res.Targets[0].FixHint)
	})

	t.Run("non-auth Monarch error does not emit provider auth FixHint", func(t *testing.T) {
		res, err := RunMulti(
			context.Background(),
			[]targets.Target{{Provider: "amazon", Account: "wife", DisplayName: "Amazon (wife)", Configured: true}},
			nil,
			nil,
			func(_ context.Context, _ targets.Target) (*Result, error) {
				return nil, errors.New("failed to fetch transactions: monarch 502 bad gateway")
			},
			MultiRunOptions{},
		)
		require.NoError(t, err)
		require.Len(t, res.Targets, 1)
		assert.Empty(t, res.Targets[0].FixHint)
	})
}

// Each provider's fix hint must use its own cookie file setting: a custom
// Amazon cookie_file must not make the Home Depot hint claim a custom one.
func TestRunMulti_FixHintUsesPerProviderCookieFile(t *testing.T) {
	runnable := []targets.Target{
		{Provider: targets.ProviderHomeDepot, DisplayName: "Home Depot", Configured: false},
	}
	res, err := RunMulti(context.Background(), runnable, nil,
		func(_ context.Context) (PreflightSummary, error) {
			return PreflightSummary{TotalCategories: 1, EligibleCategories: 1}, nil
		},
		func(_ context.Context, _ targets.Target) (*Result, error) { return &Result{}, nil },
		MultiRunOptions{CookieFile: "/custom/amazon.json"},
	)
	require.NoError(t, err)
	require.Len(t, res.Targets, 1)
	assert.Equal(t, targets.FixCommand(targets.ProviderHomeDepot, "", ""), res.Targets[0].FixHint)

	res, err = RunMulti(context.Background(), runnable, nil,
		func(_ context.Context) (PreflightSummary, error) {
			return PreflightSummary{TotalCategories: 1, EligibleCategories: 1}, nil
		},
		func(_ context.Context, _ targets.Target) (*Result, error) { return &Result{}, nil },
		MultiRunOptions{HomeDepotCookieFile: "/custom/hd.json"},
	)
	require.NoError(t, err)
	assert.Equal(t, targets.FixCommand(targets.ProviderHomeDepot, "", "/custom/hd.json"), res.Targets[0].FixHint)
}

func TestIsProviderAuthFailure_StatusCodesMatchOnlyStandalone(t *testing.T) {
	for _, msg := range []string{
		"home depot order WD00000401 not found",
		"home depot order hd-instore-403-7-2026-02-03-401 not found",
		"failed to fetch order 114-4561234-4010403",
	} {
		assert.False(t, IsProviderAuthFailure(errors.New(msg)), msg)
	}
	for _, msg := range []string{"401", "HTTP 401", "status=403", "status: 456, retry", "(HTTP 401)", `{"code":403}`, "http_401", "HTTP401"} {
		assert.True(t, IsProviderAuthFailure(errors.New(msg)), msg)
	}
}
