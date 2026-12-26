package sync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	amazongo "github.com/eshaffer321/amazon-go"
	costcogo "github.com/eshaffer321/costco-go/pkg/costco"
	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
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
		func(_ context.Context, target targets.Target, _ *TransactionClaims) (*Result, error) {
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
			func(_ context.Context, _ targets.Target, _ *TransactionClaims) (*Result, error) {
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
			func(_ context.Context, _ targets.Target, _ *TransactionClaims) (*Result, error) {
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
			func(_ context.Context, _ targets.Target, _ *TransactionClaims) (*Result, error) {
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
		func(_ context.Context, _ targets.Target, _ *TransactionClaims) (*Result, error) {
			return &Result{}, nil
		},
		MultiRunOptions{CookieFile: "/custom/amazon.json"},
	)
	require.NoError(t, err)
	require.Len(t, res.Targets, 1)
	assert.Equal(t, targets.FixCommand(targets.ProviderHomeDepot, "", ""), res.Targets[0].FixHint)

	res, err = RunMulti(context.Background(), runnable, nil,
		func(_ context.Context) (PreflightSummary, error) {
			return PreflightSummary{TotalCategories: 1, EligibleCategories: 1}, nil
		},
		func(_ context.Context, _ targets.Target, _ *TransactionClaims) (*Result, error) {
			return &Result{}, nil
		},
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

type opaqueCostcoAuthError struct{}

func (opaqueCostcoAuthError) Error() string { return "upstream lookup failed" }
func (opaqueCostcoAuthError) Unwrap() error { return costcogo.ErrAuth }

func TestIsProviderAuthFailure_CostcoSentinel(t *testing.T) {
	// Text contains no auth keywords; only typed costcogo.ErrAuth sentinel can classify it.
	assert.True(t, IsProviderAuthFailure(opaqueCostcoAuthError{}))
	assert.True(t, IsTypedProviderAuthFailure(opaqueCostcoAuthError{}))
	assert.True(t, IsProviderAuthFailure(&costcogo.AuthError{StatusCode: 0, Description: "refresh token not set"}))

	// Nil, Monarch auth, and Amazon blocked errors are never typed provider auth failures.
	assert.False(t, IsTypedProviderAuthFailure(nil))
	assert.False(t, IsTypedProviderAuthFailure(ErrMonarchAuth))
	assert.False(t, IsTypedProviderAuthFailure(amazongo.ErrBlocked))
}

func TestIsProviderAuthAndBlockedFailure_AmazonSentinelsOverrideSubstrings(t *testing.T) {
	// Exact amazon-go v0.6.0 error shape collides with the Monarch exclusion
	// substring "failed to fetch transactions"; the sentinel must win.
	signInErr := fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrSignInRequired)
	assert.True(t, IsProviderAuthFailure(signInErr))
	assert.False(t, IsProviderBlockedFailure(signInErr))

	// Blocked errors must never trigger provider re-auth, even if wrapped with
	// transaction-fetch text or auth-like keywords.
	blockedErr := fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrBlocked)
	assert.False(t, IsProviderAuthFailure(blockedErr))
	assert.True(t, IsProviderBlockedFailure(blockedErr))

	blockedWithAuthWord := fmt.Errorf("amazon auth rejected status 403: %w", amazongo.ErrBlocked)
	assert.False(t, IsProviderAuthFailure(blockedWithAuthWord))
	assert.True(t, IsProviderBlockedFailure(blockedWithAuthWord))

	// RunMulti continues to the next target on both, setting FixHint only for ErrSignInRequired.
	runnable := []targets.Target{
		{Provider: targets.ProviderAmazon, Account: "wife", DisplayName: "Amazon (wife)", Configured: true},
		{Provider: targets.ProviderWalmart, DisplayName: "Walmart", Configured: true},
	}
	preflight := func(_ context.Context) (PreflightSummary, error) {
		return PreflightSummary{TotalCategories: 10, EligibleCategories: 8}, nil
	}

	signInRes, err := RunMulti(context.Background(), runnable, nil, preflight,
		func(_ context.Context, target targets.Target, _ *TransactionClaims) (*Result, error) {
			if target.Provider == targets.ProviderAmazon {
				return nil, signInErr
			}
			return &Result{ProcessedCount: 1}, nil
		}, MultiRunOptions{})
	require.NoError(t, err)
	require.Len(t, signInRes.Targets, 2)
	assert.Equal(t, 1, signInRes.FailedTargets)
	assert.Equal(t, 1, signInRes.TotalProcessed)
	assert.Equal(t, "itemize amazon setup -account wife", signInRes.Targets[0].FixHint)

	blockedRes, err := RunMulti(context.Background(), runnable, nil, preflight,
		func(_ context.Context, target targets.Target, _ *TransactionClaims) (*Result, error) {
			if target.Provider == targets.ProviderAmazon {
				return nil, blockedErr
			}
			return &Result{ProcessedCount: 2}, nil
		}, MultiRunOptions{})
	require.NoError(t, err)
	require.Len(t, blockedRes.Targets, 2)
	assert.Equal(t, 1, blockedRes.FailedTargets)
	assert.Equal(t, 2, blockedRes.TotalProcessed)
	assert.Empty(t, blockedRes.Targets[0].FixHint)
}

type preflightCatSvc struct {
	monarch.TransactionCategoryService
	cats []*monarch.TransactionCategory
	err  error
}

func (s *preflightCatSvc) List(context.Context) ([]*monarch.TransactionCategory, error) {
	return s.cats, s.err
}

type preflightTxSvc struct {
	monarch.TransactionService
	cats monarch.TransactionCategoryService
}

func (s *preflightTxSvc) Categories() monarch.TransactionCategoryService {
	return s.cats
}

func TestMonarchPreflight(t *testing.T) {
	t.Run("nil clients or monarch returns error", func(t *testing.T) {
		_, err := MonarchPreflight(context.Background(), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not initialized")

		_, err = MonarchPreflight(context.Background(), &clients.Clients{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not initialized")
	})

	t.Run("filters disabled, income, transfer, and excluded categories", func(t *testing.T) {
		mClient := &monarch.Client{
			Transactions: &preflightTxSvc{
				cats: &preflightCatSvc{
					cats: []*monarch.TransactionCategory{
						{ID: "c1", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense"}},
						{ID: "c2", Name: "Household", Group: &monarch.CategoryGroup{Type: "expense"}},
						{ID: "c3", Name: "Excluded Cat", Group: &monarch.CategoryGroup{Type: "expense"}},
						{ID: "c4", Name: "Disabled Cat", IsDisabled: true, Group: &monarch.CategoryGroup{Type: "expense"}},
						{ID: "c5", Name: "Paycheck", Group: &monarch.CategoryGroup{Type: "income"}},
						{ID: "c6", Name: "Transfer", Group: &monarch.CategoryGroup{Type: "transfer"}},
					},
				},
			},
		}

		summary, err := MonarchPreflight(context.Background(), &clients.Clients{
			Monarch:           mClient,
			ExcludeCategories: []string{"Excluded Cat"},
		})
		require.NoError(t, err)
		assert.Equal(t, PreflightSummary{
			TotalCategories:    6,
			EligibleCategories: 2,
		}, summary)
	})

	t.Run("propagates Monarch auth errors for RunMulti wrapping", func(t *testing.T) {
		mClient := &monarch.Client{
			Transactions: &preflightTxSvc{
				cats: &preflightCatSvc{err: errors.New("session expired")},
			},
		}
		_, err := RunMulti(
			context.Background(),
			[]targets.Target{{Provider: targets.ProviderCostco, DisplayName: "Costco", Configured: true}},
			nil,
			func(ctx context.Context) (PreflightSummary, error) {
				return MonarchPreflight(ctx, &clients.Clients{Monarch: mClient})
			},
			func(_ context.Context, _ targets.Target, _ *TransactionClaims) (*Result, error) {
				t.Fatal("target must not run when preflight fails")
				return nil, nil
			},
			MultiRunOptions{},
		)
		require.ErrorIs(t, err, ErrMonarchAuth)
	})
}

func TestMultiRunResult_AddTargetResult(t *testing.T) {
	var nilRes *MultiRunResult
	nilRes.AddTargetResult(TargetRunResult{Err: errors.New("ignored")})

	res := &MultiRunResult{}
	res.AddTargetResult(TargetRunResult{
		Target: targets.Target{Provider: targets.ProviderCostco},
		Result: &Result{
			ProcessedCount:       2,
			SkippedCount:         1, // smaller than pending+unmatched to verify zero clamp
			PendingCount:         1,
			UnmatchedCount:       1,
			ErrorCount:           1,
			RefundProcessedCount: 1,
			RefundSkippedCount:   2,
			ReviewThreshold:      0.75,
			Sources:              SourceCounts{Rules: 1, Cache: 2, User: 3, LLM: 4, Unassigned: 5, LowConfidence: 1},
			Quit:                 true,
		},
	})
	res.AddTargetResult(TargetRunResult{
		Target: targets.Target{Provider: targets.ProviderWalmart},
		Err:    errors.New("boom"),
	})

	require.Len(t, res.Targets, 2)
	assert.Equal(t, 2, res.TotalProcessed)
	assert.Equal(t, 1, res.TotalPending)
	assert.Equal(t, 1, res.TotalUnmatched)
	assert.Equal(t, 0, res.TotalSkipped)
	assert.Equal(t, 1, res.TotalOrderErrors)
	assert.Equal(t, 1, res.TotalRefundProcessed)
	assert.Equal(t, 2, res.TotalRefundSkipped)
	assert.Equal(t, 1, res.FailedTargets)
	assert.Equal(t, 0.75, res.ReviewThreshold)
	assert.Equal(t, SourceCounts{Rules: 1, Cache: 2, User: 3, LLM: 4, Unassigned: 5, LowConfidence: 1}, res.Sources)
	assert.True(t, res.Quit)
}

func TestRunMulti_SharesTransactionClaimsPerProvider(t *testing.T) {
	runnable := []targets.Target{
		{Provider: targets.ProviderCostco, DisplayName: "Costco", Configured: true},
		{Provider: targets.ProviderAmazon, Account: "personal", DisplayName: "Amazon (personal)", Configured: true},
		{Provider: targets.ProviderAmazon, Account: "wife", DisplayName: "Amazon (wife)", Configured: true},
	}

	gotClaims := make(map[string]*TransactionClaims)
	res, err := RunMulti(
		context.Background(),
		runnable,
		nil,
		nil,
		func(_ context.Context, target targets.Target, claims *TransactionClaims) (*Result, error) {
			require.NotNil(t, claims)
			gotClaims[target.DisplayName] = claims
			return &Result{}, nil
		},
		MultiRunOptions{},
	)
	require.NoError(t, err)
	require.Len(t, res.Targets, 3)

	assert.Same(t, gotClaims["Amazon (personal)"], gotClaims["Amazon (wife)"], "accounts of the same provider must share one TransactionClaims instance")
	assert.NotSame(t, gotClaims["Costco"], gotClaims["Amazon (personal)"], "distinct providers must receive separate TransactionClaims instances")
}

func TestRunTargetOrchestration(t *testing.T) {
	t.Run("missing CreateProvider returns error", func(t *testing.T) {
		_, err := RunTargetOrchestration(context.Background(), targets.Target{Provider: targets.ProviderCostco}, NewTransactionClaims(), TargetRunConfig{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "provider factory is not configured")
	})

	t.Run("propagates CreateProvider error", func(t *testing.T) {
		wantErr := errors.New("boom")
		_, err := RunTargetOrchestration(context.Background(), targets.Target{Provider: targets.ProviderCostco}, NewTransactionClaims(), TargetRunConfig{
			CreateProvider: func(context.Context, targets.Target, string) (providers.OrderProvider, error) {
				return nil, wantErr
			},
		})
		require.ErrorIs(t, err, wantErr)
	})

	t.Run("resolves exact account and owner, invokes hooks, and wires shared Options", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Providers.Amazon.AccountName = "wife"
		cfg.Providers.Amazon.AccountOwners = map[string]string{"default": "Shared", "wife": "Jane"}
		cfg.Providers.Target.AccountName = "family"

		txCalls := 0
		pagedClient := newPagedMonarchClient(t, 0, &txCalls)
		monarchClient := &monarch.Client{
			Transactions: &preflightTxSvc{
				TransactionService: pagedClient.Transactions,
				cats: &preflightCatSvc{
					cats: []*monarch.TransactionCategory{
						{ID: "c1", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense"}},
					},
				},
			},
			Tags: &mockMonarchTagService{},
		}
		sharedClients := &clients.Clients{Monarch: monarchClient}
		claims := NewTransactionClaims()

		var gotCreateAccount, gotBeforeOwner string
		var gotOpts Options
		res, err := RunTargetOrchestration(
			context.Background(),
			targets.Target{
				Provider:     targets.ProviderAmazon,
				Account:      "",
				DisplayName:  "Amazon (default)",
				LookbackDays: 9,
				MaxOrders:    5,
				Configured:   true,
			},
			claims,
			TargetRunConfig{
				Config:  cfg,
				Clients: sharedClients,
				Storage: storage.NewMockRepository(),
				Logger:  slog.New(slog.DiscardHandler),
				Account: "default",
				DryRun:  true,
				Force:   true,
				Verbose: true,
				CreateProvider: func(_ context.Context, _ targets.Target, account string) (providers.OrderProvider, error) {
					gotCreateAccount = account
					return &integProvider{name: "amazon", display: "Amazon"}, nil
				},
				BeforeRun: func(_ providers.OrderProvider, owner string) {
					gotBeforeOwner = owner
				},
				ConfigureOpts: func(opts *Options) {
					gotOpts = *opts
				},
			},
		)
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, "", gotCreateAccount, "legacy Amazon account must stay empty")
		assert.Equal(t, "Shared", gotBeforeOwner, "legacy unnamed target must resolve default owner, not AccountName")
		assert.Equal(t, "Shared", res.FetchSummary.Owner)
		assert.True(t, gotOpts.DryRun)
		assert.True(t, gotOpts.Force)
		assert.True(t, gotOpts.Verbose)
		assert.Equal(t, 9, gotOpts.LookbackDays)
		assert.Equal(t, 5, gotOpts.MaxOrders)
		assert.Equal(t, "default", gotOpts.Account)
		assert.Same(t, claims, gotOpts.Claims)

		// Single-provider empty account passes through rc.Account verbatim without override.
		var singleOpts Options
		_, err = RunTargetOrchestration(
			context.Background(),
			targets.Target{Provider: targets.ProviderAmazon, Account: "", LookbackDays: 7, Configured: true},
			nil,
			TargetRunConfig{
				Config:  cfg,
				Clients: sharedClients,
				Storage: storage.NewMockRepository(),
				Logger:  slog.New(slog.DiscardHandler),
				Account: "",
				DryRun:  true,
				CreateProvider: func(_ context.Context, _ targets.Target, account string) (providers.OrderProvider, error) {
					assert.Equal(t, "", account)
					return &integProvider{name: "amazon", display: "Amazon"}, nil
				},
				ConfigureOpts: func(opts *Options) {
					singleOpts = *opts
				},
			},
		)
		require.NoError(t, err)
		assert.Equal(t, "", singleOpts.Account)

		// OwnerResolver overrides a distinct non-empty static cfg.ResolveTargetOwner when supplied,
		// including when the live resolver returns an empty owner.
		staticCfg := &config.Config{}
		staticCfg.Providers.Amazon.AccountOwners = map[string]string{"wife": "Erick"}

		var resolvedBeforeOwner string
		resOverride, err := RunTargetOrchestration(
			context.Background(),
			targets.Target{Provider: targets.ProviderAmazon, Account: "wife", LookbackDays: 7, Configured: true},
			nil,
			TargetRunConfig{
				Config: staticCfg,
				OwnerResolver: func(provider, account string, _ bool) string {
					if provider == targets.ProviderAmazon && account == "wife" {
						return "Shared"
					}
					return ""
				},
				Clients: sharedClients,
				Storage: storage.NewMockRepository(),
				Logger:  slog.New(slog.DiscardHandler),
				Account: "wife",
				DryRun:  true,
				CreateProvider: func(_ context.Context, _ targets.Target, _ string) (providers.OrderProvider, error) {
					return &integProvider{name: "amazon", display: "Amazon"}, nil
				},
				BeforeRun: func(_ providers.OrderProvider, owner string) {
					resolvedBeforeOwner = owner
				},
			},
		)
		require.NoError(t, err)
		assert.Equal(t, "Shared", resolvedBeforeOwner)
		assert.Equal(t, "Shared", resOverride.FetchSummary.Owner)

		var clearedBeforeOwner string
		resCleared, err := RunTargetOrchestration(
			context.Background(),
			targets.Target{Provider: targets.ProviderAmazon, Account: "wife", LookbackDays: 7, Configured: true},
			nil,
			TargetRunConfig{
				Config: staticCfg,
				OwnerResolver: func(string, string, bool) string {
					return ""
				},
				Clients: sharedClients,
				Storage: storage.NewMockRepository(),
				Logger:  slog.New(slog.DiscardHandler),
				Account: "wife",
				DryRun:  true,
				CreateProvider: func(_ context.Context, _ targets.Target, _ string) (providers.OrderProvider, error) {
					return &integProvider{name: "amazon", display: "Amazon"}, nil
				},
				BeforeRun: func(_ providers.OrderProvider, owner string) {
					clearedBeforeOwner = owner
				},
			},
		)
		require.NoError(t, err)
		assert.Equal(t, "", clearedBeforeOwner)
		assert.Equal(t, "", resCleared.FetchSummary.Owner)

		// Coexisting legacy Costco (DistinctLegacy: true) must resolve provider fallback
		// owner rather than inheriting AccountOwners["default"].
		coexistCfg := &config.Config{}
		coexistCfg.Providers.Costco.Owner = "Shared"
		coexistCfg.Providers.Costco.AccountOwners = map[string]string{"default": "Jane"}
		var legacyCoexistOwner string
		resLegacy, err := RunTargetOrchestration(
			context.Background(),
			targets.Target{
				Provider:       targets.ProviderCostco,
				Account:        "",
				DisplayName:    "Costco (~/.costco)",
				LookbackDays:   7,
				Configured:     true,
				DistinctLegacy: true,
			},
			nil,
			TargetRunConfig{
				Config:  coexistCfg,
				Clients: sharedClients,
				Storage: storage.NewMockRepository(),
				Logger:  slog.New(slog.DiscardHandler),
				DryRun:  true,
				CreateProvider: func(_ context.Context, _ targets.Target, _ string) (providers.OrderProvider, error) {
					return &integProvider{name: "costco", display: "Costco"}, nil
				},
				BeforeRun: func(_ providers.OrderProvider, owner string) {
					legacyCoexistOwner = owner
				},
			},
		)
		require.NoError(t, err)
		assert.Equal(t, "Shared", legacyCoexistOwner, "coexisting legacy Costco must not inherit named default owner")
		assert.Equal(t, "Shared", resLegacy.FetchSummary.Owner)
	})

	t.Run("PreflightSummary.HasData, TargetRunResult.OK, and MultiRunResult.TotalAllSkipped", func(t *testing.T) {
		assert.False(t, (PreflightSummary{}).HasData())
		assert.True(t, (PreflightSummary{TotalCategories: 1}).HasData())
		assert.True(t, (PreflightSummary{EligibleCategories: 1}).HasData())

		assert.True(t, (TargetRunResult{}).OK())
		assert.True(t, (TargetRunResult{Result: &Result{ProcessedCount: 2}}).OK())
		assert.False(t, (TargetRunResult{Err: errors.New("boom")}).OK())
		assert.False(t, (TargetRunResult{Result: &Result{ErrorCount: 1}}).OK())

		var nilMulti *MultiRunResult
		assert.Equal(t, 0, nilMulti.TotalAllSkipped())
		assert.Equal(t, 6, (&MultiRunResult{TotalSkipped: 3, TotalPending: 2, TotalUnmatched: 1}).TotalAllSkipped())
	})
}
