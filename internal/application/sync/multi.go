package sync

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	costcoprovider "github.com/eshaffer321/itemize/internal/adapters/providers/costco"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// PreflightSummary captures upfront Monarch validation results before running targets.
type PreflightSummary struct {
	TotalCategories    int `json:"total_categories"`
	EligibleCategories int `json:"eligible_categories"`
}

// HasData reports whether Monarch preflight populated category counts.
func (p PreflightSummary) HasData() bool {
	return p.TotalCategories > 0 || p.EligibleCategories > 0
}

// MultiRunOptions configures sequential execution of multiple sync targets.
type MultiRunOptions struct {
	DryRun     bool
	Force      bool
	Verbose    bool
	FailFast   bool
	CookieFile string // Amazon cookie file, used in Amazon fix hints
	// HomeDepotCookieFile is the configured Home Depot cookie file, used in
	// Home Depot fix hints.
	HomeDepotCookieFile string
	// FixHintForError optionally customizes the remediation hint for a failed
	// provider auth/credential error before falling back to targets.FixCommand.
	FixHintForError func(target targets.Target, err error) string
	OnPreflight     func(PreflightSummary)
	OnTargetStart   func(index, total int, target targets.Target)
	OnTargetDone    func(index, total int, res TargetRunResult)
}

// TargetRunResult records the outcome of running one sync target.
type TargetRunResult struct {
	Target   targets.Target
	Result   *Result
	Err      error
	FixHint  string
	Duration time.Duration
}

// OK reports whether this target finished without a target error or per-order errors.
func (r TargetRunResult) OK() bool {
	return r.Err == nil && (r.Result == nil || r.Result.ErrorCount == 0)
}

// MultiRunResult aggregates outcomes across all targets in `itemize sync`.
type MultiRunResult struct {
	Preflight            PreflightSummary
	Targets              []TargetRunResult
	Skipped              []targets.SkippedTarget
	TotalProcessed       int
	TotalPending         int
	TotalUnmatched       int
	TotalSkipped         int // Non-pending, non-unmatched skipped orders
	TotalOrderErrors     int
	TotalRefundProcessed int
	TotalRefundSkipped   int
	FailedTargets        int
	Sources              SourceCounts
	ReviewThreshold      float64
	Quit                 bool
}

// HasTargetFailures reports whether any runnable target failed to initialize or execute.
func (r *MultiRunResult) HasTargetFailures() bool {
	return r != nil && r.FailedTargets > 0
}

// TotalAllSkipped returns total skipped orders across all targets, including
// pending and unmatched orders (matching single-provider Result.SkippedCount).
func (r *MultiRunResult) TotalAllSkipped() int {
	if r == nil {
		return 0
	}
	return r.TotalSkipped + r.TotalPending + r.TotalUnmatched
}

// AddTargetResult appends tr to r.Targets and folds its counts and source
// tallies into r's aggregate totals.
func (r *MultiRunResult) AddTargetResult(tr TargetRunResult) {
	if r == nil {
		return
	}
	if tr.Err != nil {
		r.FailedTargets++
	}
	if res := tr.Result; res != nil {
		nonPendingSkipped := res.SkippedCount - res.PendingCount - res.UnmatchedCount
		if nonPendingSkipped < 0 {
			nonPendingSkipped = 0
		}
		r.TotalProcessed += res.ProcessedCount
		r.TotalPending += res.PendingCount
		r.TotalUnmatched += res.UnmatchedCount
		r.TotalSkipped += nonPendingSkipped
		r.TotalOrderErrors += res.ErrorCount
		r.TotalRefundProcessed += res.RefundProcessedCount
		r.TotalRefundSkipped += res.RefundSkippedCount
		r.Sources.LLM += res.Sources.LLM
		r.Sources.Cache += res.Sources.Cache
		r.Sources.Rules += res.Sources.Rules
		r.Sources.User += res.Sources.User
		r.Sources.Unassigned += res.Sources.Unassigned
		r.Sources.LowConfidence += res.Sources.LowConfidence
		if r.ReviewThreshold <= 0 && res.ReviewThreshold > 0 {
			r.ReviewThreshold = res.ReviewThreshold
		}
		if res.Quit {
			r.Quit = true
		}
	}
	r.Targets = append(r.Targets, tr)
}

// MonarchPreflight validates Monarch connectivity and returns total vs eligible
// expense category counts before executing multi-target sync runs.
func MonarchPreflight(ctx context.Context, serviceClients *clients.Clients) (PreflightSummary, error) {
	if serviceClients == nil || serviceClients.Monarch == nil || serviceClients.Monarch.Transactions == nil {
		return PreflightSummary{}, fmt.Errorf("monarch client is not initialized")
	}
	cats, err := serviceClients.Monarch.Transactions.Categories().List(ctx)
	if err != nil {
		return PreflightSummary{}, err
	}
	eligible := clients.EligibleCategories(cats, serviceClients.ExcludeCategories)
	return PreflightSummary{
		TotalCategories:    len(cats),
		EligibleCategories: len(eligible),
	}, nil
}

// TargetRunConfig supplies the shared dependencies and flags needed to execute
// one resolved sync target through Orchestrator.Run.
type TargetRunConfig struct {
	Config         *config.Config
	OwnerResolver  func(provider, account string, distinctLegacy bool) string // Optional; falls back to Config.ResolveTargetOwner when nil
	Clients        *clients.Clients
	Storage        storage.Repository
	Logger         *slog.Logger
	Account        string // Account label passed to Options.Account
	DryRun         bool
	Force          bool
	Verbose        bool
	CreateProvider func(ctx context.Context, target targets.Target, account string) (providers.OrderProvider, error)
	BeforeRun      func(provider providers.OrderProvider, owner string)
	ConfigureOpts  func(opts *Options)
}

// RunTargetOrchestration instantiates the target's provider, resolves its
// household owner, wires Orchestrator Options with optional shared claims,
// and runs Orchestrator.Run. `itemize sync`, `POST /api/sync`, and
// `POST /api/sync/all` all delegate target execution here so owner resolution
// and Options wiring stay in one place.
func RunTargetOrchestration(
	ctx context.Context,
	target targets.Target,
	claims *TransactionClaims,
	rc TargetRunConfig,
) (*Result, error) {
	if rc.CreateProvider == nil {
		return nil, fmt.Errorf("provider factory is not configured")
	}
	provider, err := rc.CreateProvider(ctx, target, target.Account)
	if err != nil {
		return nil, err
	}

	ownerAcct := target.OwnerAccount()
	var owner string
	if rc.OwnerResolver != nil {
		owner = rc.OwnerResolver(target.Provider, ownerAcct, target.DistinctLegacy)
	} else if rc.Config != nil {
		owner = rc.Config.ResolveTargetOwner(target.Provider, ownerAcct, target.DistinctLegacy)
	}
	if rc.BeforeRun != nil {
		rc.BeforeRun(provider, owner)
	}

	opts := Options{
		DryRun:       rc.DryRun,
		LookbackDays: target.LookbackDays,
		MaxOrders:    target.MaxOrders,
		Force:        rc.Force,
		Verbose:      rc.Verbose,
		Owner:        owner,
		Account:      rc.Account,
		Claims:       claims,
	}
	if rc.ConfigureOpts != nil {
		rc.ConfigureOpts(&opts)
	}

	orchestrator := NewOrchestrator(provider, rc.Clients, rc.Storage, rc.Logger)
	return orchestrator.Run(ctx, opts)
}

// RunMulti validates Monarch once via preflightFn, then runs each target sequentially
// via runTargetFn with shared per-provider TransactionClaims, aggregating totals
// and honoring opts.FailFast.
func RunMulti(
	ctx context.Context,
	runnable []targets.Target,
	skipped []targets.SkippedTarget,
	preflightFn func(context.Context) (PreflightSummary, error),
	runTargetFn func(context.Context, targets.Target, *TransactionClaims) (*Result, error),
	opts MultiRunOptions,
) (*MultiRunResult, error) {
	if len(runnable) == 0 {
		return nil, fmt.Errorf("no runnable sync targets found (configure a provider or check -providers/-exclude; run 'itemize doctor' for details)")
	}

	var preflight PreflightSummary
	if preflightFn != nil {
		var err error
		preflight, err = preflightFn(ctx)
		if err != nil {
			if clients.IsRawMonarchAuthError(err) && !clients.IsMonarchAuthError(err) {
				return nil, fmt.Errorf("monarch preflight failed: %w: %w", ErrMonarchAuth, err)
			}
			return nil, fmt.Errorf("monarch preflight failed: %w", err)
		}
		if preflight.EligibleCategories == 0 {
			return nil, fmt.Errorf("monarch preflight failed: 0 eligible expense categories found (check categorizer.exclude_categories)")
		}
		if opts.OnPreflight != nil {
			opts.OnPreflight(preflight)
		}
	}

	multi := &MultiRunResult{
		Preflight: preflight,
		Targets:   make([]TargetRunResult, 0, len(runnable)),
		Skipped:   append([]targets.SkippedTarget(nil), skipped...),
	}

	// Accounts of one provider share their claims on Monarch transactions so
	// two accounts cannot claim the same transaction in one run (including
	// during dry-run, which commits no SQLite records).
	claimsByProvider := make(map[string]*TransactionClaims)

	for i, target := range runnable {
		if err := ctx.Err(); err != nil {
			return multi, err
		}

		if opts.OnTargetStart != nil {
			opts.OnTargetStart(i, len(runnable), target)
		}

		started := time.Now()
		var tr TargetRunResult
		tr.Target = target

		if !target.Configured {
			detail := target.UnconfiguredDetail
			if detail == "" {
				detail = "provider credentials not found"
			}
			tr.Err = fmt.Errorf("%s", detail)
			tr.FixHint = targets.FixCommand(target.Provider, target.Account, opts.cookieFileFor(target.Provider))
			tr.Duration = time.Since(started)
		} else {
			claims := claimsByProvider[target.Provider]
			if claims == nil {
				claims = NewTransactionClaims()
				claimsByProvider[target.Provider] = claims
			}
			res, err := runTargetFn(ctx, target, claims)
			tr.Duration = time.Since(started)
			tr.Result = res
			if err != nil {
				tr.Err = err
				if isProviderAuthFailure(err) {
					if opts.FixHintForError != nil {
						tr.FixHint = opts.FixHintForError(target, err)
					}
					if tr.FixHint == "" {
						tr.FixHint = targets.FixCommand(target.Provider, target.Account, opts.cookieFileFor(target.Provider))
					}
				}
			}
		}

		multi.AddTargetResult(tr)
		if opts.OnTargetDone != nil {
			opts.OnTargetDone(i, len(runnable), tr)
		}

		if multi.Quit {
			break
		}
		if tr.Err != nil && opts.FailFast {
			break
		}
	}

	return multi, nil
}

// IsProviderBlockedFailure reports whether err indicates a retail provider
// throttled or blocked requests (for example, a robot-check/captcha page or
// HTTP 503) where waiting and retrying, not re-authenticating, is the fix.
func IsProviderBlockedFailure(err error) bool {
	return amazonprovider.IsBlockedError(err)
}

// IsTypedProviderAuthFailure reports whether err carries a typed retail
// provider authentication sentinel (such as amazon-go's ErrSignInRequired or
// costco-go's ErrAuth), excluding Monarch and provider-blocked errors.
func IsTypedProviderAuthFailure(err error) bool {
	if err == nil || IsMonarchAuthError(err) || amazonprovider.IsBlockedError(err) {
		return false
	}
	return amazonprovider.IsSignInRequiredError(err) || costcoprovider.IsAuthError(err)
}

// IsProviderAuthFailure reports whether err looks like a retail provider
// authentication or missing-credential error (never Monarch or cancellation).
func IsProviderAuthFailure(err error) bool {
	return isProviderAuthFailure(err)
}

func isProviderAuthFailure(err error) bool {
	if err == nil || IsMonarchAuthError(err) {
		return false
	}
	// Check typed provider sentinels before string heuristics: amazon-go wraps
	// transaction errors with "failed to fetch transactions: %w", which would
	// otherwise collide with the Monarch exclusion substring below.
	if amazonprovider.IsBlockedError(err) {
		return false
	}
	if IsTypedProviderAuthFailure(err) {
		return true
	}
	lower := strings.ToLower(err.Error())
	// Do not suggest provider re-auth when Monarch itself or context cancellation failed.
	if strings.Contains(lower, "monarch") ||
		strings.Contains(lower, "failed to fetch transactions") ||
		strings.Contains(lower, "failed to load categories") ||
		strings.Contains(lower, "context canceled") ||
		strings.Contains(lower, "context deadline exceeded") {
		return false
	}
	authTerms := []string{
		"auth",
		"login",
		"sign-in",
		"signin",
		"cookie",
		"session",
		"token",
		"expired",
		"not configured",
		"not authenticated",
		"rejected",
	}
	for _, term := range authTerms {
		if strings.Contains(lower, term) {
			return true
		}
	}
	return authStatusPattern.MatchString(lower)
}

// authStatusPattern matches auth-related HTTP status codes on their own, not
// as digits inside an order ID such as WD00000401 or 114-4561234-4010403.
var authStatusPattern = regexp.MustCompile(`(?:^|[^a-z0-9\-]|http)(?:401|403|456)(?:[^a-z0-9\-]|$)`)

// cookieFileFor returns the cookie file setting that provider's fix hint uses.
func (o MultiRunOptions) cookieFileFor(provider string) string {
	if provider == targets.ProviderHomeDepot {
		return o.HomeDepotCookieFile
	}
	return o.CookieFile
}
