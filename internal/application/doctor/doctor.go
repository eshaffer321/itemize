// Package doctor orchestrates concurrent health, configuration, and credential
// checks across Itemize's core dependencies and retail providers.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/application/owners"
	appsync "github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// Status represents the outcome of a single diagnostic check.
type Status string

const (
	StatusOK   Status = "ok"
	StatusWarn Status = "warn"
	StatusSkip Status = "skip"
	StatusFail Status = "fail"

	GroupCore      = "core"
	GroupProviders = "providers"

	DefaultTimeout = 15 * time.Second
)

// Options configures a doctor run.
type Options struct {
	Filter  targets.Filter
	Offline bool
	Timeout time.Duration
}

// CheckResult is a single ordered diagnostic result in a doctor report.
type CheckResult struct {
	Group      string `json:"group"`
	Key        string `json:"key"`
	Name       string `json:"name"`
	Status     Status `json:"status"`
	Detail     string `json:"detail"`
	Fix        string `json:"fix,omitempty"`
	DurationMs int64  `json:"duration_ms"`
}

// Summary tallies check results by status.
type Summary struct {
	OK      int `json:"ok"`
	Warn    int `json:"warn"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
}

// Report is the full structured result of `itemize doctor`.
type Report struct {
	Offline bool          `json:"offline"`
	Timeout string        `json:"timeout"`
	Checks  []CheckResult `json:"checks"`
	Summary Summary       `json:"summary"`
}

// HasFailures reports whether at least one check failed.
func (r Report) HasFailures() bool {
	return r.Summary.Failed > 0
}

// StorageStatus summarizes local SQLite storage health.
type StorageStatus struct {
	DatabasePath     string
	CachedItems      int
	CacheEnabled     bool
	PendingUnmatched int
	StaleUnmatched   int
	OldestStaleDays  int
}

// CheckStorageRepo inspects an already-open storage.Repository for category
// cache and unmatched-order health without reopening SQLite or re-running
// migrations.
func CheckStorageRepo(repo storage.Repository, cfg *config.Config) (StorageStatus, error) {
	if repo == nil {
		return StorageStatus{}, errors.New("storage repository not configured")
	}
	if cfg == nil {
		cfg = &config.Config{}
	}
	entries, err := repo.ListAllCachedCategories()
	if err != nil {
		return StorageStatus{}, err
	}
	unmatchedSummary, err := appsync.SummarizeOpenUnmatched(repo, "", time.Now().UTC())
	if err != nil {
		return StorageStatus{}, err
	}
	return StorageStatus{
		DatabasePath:     cfg.Storage.DatabasePath,
		CachedItems:      len(entries),
		CacheEnabled:     cfg.Categorizer.IsCacheEnabled(),
		PendingUnmatched: unmatchedSummary.Pending,
		StaleUnmatched:   unmatchedSummary.Stale,
		OldestStaleDays:  unmatchedSummary.OldestStaleDays,
	}, nil
}

// MonarchStatus summarizes Monarch connectivity, credential provenance, and category eligibility.
type MonarchStatus struct {
	TotalCategories        int
	EligibleCategories     []categorizer.Category
	Household              *monarch.Household
	CredentialSource       string
	CredentialStoreBackend string
	CredentialStorePath    string
	ExpiresAt              time.Time
	ShadowWarning          string
	FixHint                string
}

// LLMStatus summarizes LLM provider selection and health.
type LLMStatus struct {
	Provider               string
	Model                  string
	Endpoint               string
	OfflineDetail          string
	OnlineDetail           string
	FixHint                string
	Warnings               []string
	CredentialSource       string
	CredentialStoreBackend string
	CredentialStorePath    string
}

// ProviderOutcome is returned by a concrete provider health check.
type ProviderOutcome struct {
	Status Status
	Detail string
	Fix    string
}

// Deps supplies external check implementations so Runner remains testable without I/O.
type Deps struct {
	CheckStorage  func(ctx context.Context, cfg *config.Config) (StorageStatus, error)
	CheckMonarch  func(ctx context.Context, cfg *config.Config, offline bool) (MonarchStatus, error)
	CheckLLM      func(ctx context.Context, cfg *config.Config, offline bool) (LLMStatus, error)
	Discover      func(cfg *config.Config) (targets.Discovery, error)
	CheckProvider func(ctx context.Context, cfg *config.Config, target targets.Target, offline bool) ProviderOutcome
}

// Run executes all selected core and provider checks concurrently with per-check
// timeouts and assembles a deterministically ordered Report.
func Run(ctx context.Context, cfg *config.Config, deps Deps, opts Options) (Report, error) {
	if cfg == nil {
		cfg = config.LoadFromEnv()
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	var disc targets.Discovery
	if opts.Filter.IncludesAnyProvider() && deps.Discover != nil {
		var err error
		disc, err = deps.Discover(cfg)
		if err != nil {
			return Report{}, fmt.Errorf("discover providers: %w", err)
		}
	}

	runnable, skipped, err := targets.Resolve(cfg, disc, opts.Filter, nil, nil)
	if err != nil {
		return Report{}, err
	}

	// Shared once-memoized Monarch loader so Monarch and Categorizer rule
	// validation never call Monarch's categories API twice in the same run.
	var (
		monarchOnce   sync.Once
		monarchStatus MonarchStatus
		monarchErr    error
		monarchDur    time.Duration
	)
	loadMonarch := func() (MonarchStatus, time.Duration, error) {
		monarchOnce.Do(func() {
			started := time.Now()
			if deps.CheckMonarch == nil {
				monarchErr = fmt.Errorf("monarch checker not configured")
				monarchDur = time.Since(started)
				return
			}
			monarchStatus, monarchErr = runBounded(ctx, timeout, func(cctx context.Context) (MonarchStatus, error) {
				return deps.CheckMonarch(cctx, cfg, opts.Offline)
			})
			monarchDur = time.Since(started)
		})
		return monarchStatus, monarchDur, monarchErr
	}

	type scheduledCheck struct {
		run func() CheckResult
	}
	var tasks []scheduledCheck

	if cfg.LoadWarning != "" && len(opts.Filter.Include) == 0 {
		warnMsg := cfg.LoadWarning
		tasks = append(tasks, scheduledCheck{
			run: func() CheckResult {
				return CheckResult{
					Group:  GroupCore,
					Key:    "config",
					Name:   "Config",
					Status: StatusFail,
					Detail: warnMsg,
					Fix:    "fix YAML syntax in config.yaml",
				}
			},
		})
	}

	if opts.Filter.IncludesCore(targets.CoreStorage) {
		tasks = append(tasks, scheduledCheck{
			run: func() CheckResult {
				return runStorageCheck(ctx, cfg, deps, timeout)
			},
		})
	}

	if opts.Filter.IncludesCore(targets.CoreMonarch) {
		tasks = append(tasks, scheduledCheck{
			run: func() CheckResult {
				return runMonarchCheck(cfg, opts.Offline, timeout, loadMonarch)
			},
		})
	}

	if opts.Filter.IncludesCore(targets.CoreCategorizer) {
		tasks = append(tasks, scheduledCheck{
			run: func() CheckResult {
				return runCategorizerCheck(ctx, cfg, deps, opts.Offline, timeout, loadMonarch)
			},
		})
	}

	// Build provider slots in deterministic provider order (Costco, Walmart, Amazon, Target)
	// interleaving runnable targets and skipped providers in canonical provider order.
	hasAmazonShadowDefault := hasDuplicateAmazonDefault(cfg, runnable)
	for _, provider := range targets.AllProviders {
		for _, target := range runnable {
			if target.Provider != provider {
				continue
			}
			t := target
			tasks = append(tasks, scheduledCheck{
				run: func() CheckResult {
					res := runProviderCheck(ctx, cfg, deps, t, opts.Offline, timeout)
					if hasAmazonShadowDefault && t.Provider == targets.ProviderAmazon && t.Account == "" {
						annotateAmazonShadowDefault(&res)
					}
					return res
				},
			})
		}
		for _, sk := range skipped {
			if sk.Provider != provider {
				continue
			}
			s := sk
			tasks = append(tasks, scheduledCheck{
				run: func() CheckResult {
					detail := string(s.Reason)
					if s.Detail != "" {
						detail = fmt.Sprintf("%s (%s)", s.Reason, s.Detail)
					}
					return CheckResult{
						Group:  GroupProviders,
						Key:    targets.TargetKey(s.Provider, s.Account),
						Name:   s.DisplayName,
						Status: StatusSkip,
						Detail: detail,
					}
				},
			})
		}
	}

	results := make([]CheckResult, len(tasks))
	var wg sync.WaitGroup
	wg.Add(len(tasks))
	for i := range tasks {
		idx := i
		go func() {
			defer wg.Done()
			results[idx] = tasks[idx].run()
		}()
	}
	wg.Wait()

	report := Report{
		Offline: opts.Offline,
		Timeout: timeout.String(),
		Checks:  results,
		Summary: tallySummary(results),
	}
	return report, nil
}

func runStorageCheck(ctx context.Context, cfg *config.Config, deps Deps, timeout time.Duration) CheckResult {
	started := time.Now()
	res := CheckResult{
		Group: GroupCore,
		Key:   targets.CoreStorage,
		Name:  "Storage",
	}
	if deps.CheckStorage == nil {
		res.Status = StatusFail
		res.Detail = "storage checker not configured"
		return res
	}
	st, err := runBounded(ctx, timeout, func(cctx context.Context) (StorageStatus, error) {
		return deps.CheckStorage(cctx, cfg)
	})
	res.DurationMs = time.Since(started).Milliseconds()
	if err != nil {
		res.Status = StatusFail
		res.Detail = conciseErr(err, timeout)
		res.Fix = fmt.Sprintf("check storage.database_path (%q) permissions and disk space", cfg.Storage.DatabasePath)
		return res
	}

	res.Status = StatusOK
	dbPath := st.DatabasePath
	if dbPath == "" {
		dbPath = cfg.Storage.DatabasePath
	}
	var detail string
	if !st.CacheEnabled {
		detail = fmt.Sprintf("%s · cache disabled", dbPath)
	} else if st.CachedItems == 1 {
		detail = fmt.Sprintf("%s · 1 cached item", dbPath)
	} else {
		detail = fmt.Sprintf("%s · %d cached items", dbPath, st.CachedItems)
	}

	if st.StaleUnmatched > 0 {
		res.Status = StatusWarn
		orderWord := "orders"
		if st.StaleUnmatched == 1 {
			orderWord = "order"
		}
		if st.OldestStaleDays > 0 {
			detail += fmt.Sprintf(" · %d stale unmatched %s (oldest %dd)", st.StaleUnmatched, orderWord, st.OldestStaleDays)
		} else {
			detail += fmt.Sprintf(" · %d stale unmatched %s", st.StaleUnmatched, orderWord)
		}
		res.Fix = "run 'itemize unmatched' to inspect, retry, or dismiss"
	} else if st.PendingUnmatched > 0 {
		detail += fmt.Sprintf(" · %d awaiting bank feed", st.PendingUnmatched)
	}
	res.Detail = detail
	return res
}

func runMonarchCheck(
	cfg *config.Config,
	offline bool,
	timeout time.Duration,
	loadMonarch func() (MonarchStatus, time.Duration, error),
) CheckResult {
	res := CheckResult{
		Group: GroupCore,
		Key:   targets.CoreMonarch,
		Name:  "Monarch",
	}
	st, dur, err := loadMonarch()
	res.DurationMs = dur.Milliseconds()
	if err != nil {
		res.Status = StatusFail
		res.Detail = conciseErr(err, timeout)
		if shadow := strings.TrimSpace(st.ShadowWarning); shadow != "" {
			res.Detail += " · " + shadow
		}
		fix := strings.TrimSpace(st.FixHint)
		if fix == "" {
			lower := strings.ToLower(err.Error())
			if st.CredentialSource == "" && (strings.Contains(lower, "not set") || strings.Contains(lower, "missing")) {
				fix = clients.MonarchCookieSetHint
			} else {
				fix = clients.MonarchCookieFixHint
			}
		}
		res.Fix = fix
		return res
	}

	sourceSuffix := formatMonarchSourceSuffix(st)
	res.Status = StatusOK
	if offline {
		detail := "cookie configured (offline)"
		if st.CredentialSource == clients.CredentialSourceAuthStore && !st.ExpiresAt.IsZero() && !st.ExpiresAt.After(time.Now().UTC()) {
			res.Status = StatusWarn
			detail = "saved session expired (offline)"
			res.Fix = clients.MonarchSavedSessionFixHint
		}
		if sourceSuffix != "" {
			detail += " · " + sourceSuffix
		}
		if shadow := strings.TrimSpace(st.ShadowWarning); shadow != "" {
			res.Status = StatusWarn
			detail += " · " + shadow
			if fix := strings.TrimSpace(st.FixHint); fix != "" {
				res.Fix = fix
			}
		}
		res.Detail = detail
		return res
	}
	if len(st.EligibleCategories) == 0 {
		res.Status = StatusFail
		res.Detail = fmt.Sprintf("%d categories (0 eligible after exclusions)", st.TotalCategories)
		if sourceSuffix != "" {
			res.Detail += " · " + sourceSuffix
		}
		res.Fix = "check categorizer.exclude_categories in config.yaml"
		return res
	}
	detail := fmt.Sprintf("%d categories (%d eligible)", st.TotalCategories, len(st.EligibleCategories))
	if sourceSuffix != "" {
		detail += " · " + sourceSuffix
	}
	configuredOwners := cfg.ConfiguredOwners()
	if len(configuredOwners) > 0 && st.Household != nil {
		var invalidOwners []string
		for _, entry := range configuredOwners {
			if _, err := owners.Resolve(entry.Owner, st.Household); err != nil {
				key := targets.TargetKey(entry.Provider, entry.Account)
				invalidOwners = append(invalidOwners, fmt.Sprintf("%s=%q", key, entry.Owner))
			}
		}
		if len(invalidOwners) > 0 {
			res.Status = StatusWarn
			res.Detail = fmt.Sprintf("%s · invalid owner(s): %s", detail, strings.Join(invalidOwners, ", "))
			if shadow := strings.TrimSpace(st.ShadowWarning); shadow != "" {
				res.Detail += " · " + shadow
			}
			res.Fix = "run 'itemize owners set' to assign valid Monarch household owners"
			return res
		}
		ownerWord := "owners"
		if len(configuredOwners) == 1 {
			ownerWord = "owner"
		}
		detail += fmt.Sprintf(" · %d %s valid", len(configuredOwners), ownerWord)
	}
	if shadow := strings.TrimSpace(st.ShadowWarning); shadow != "" {
		res.Status = StatusWarn
		detail += " · " + shadow
		if fix := strings.TrimSpace(st.FixHint); fix != "" {
			res.Fix = fix
		}
	}
	res.Detail = detail
	return res
}

func formatCredentialStoreBackend(backend, path string) string {
	b := strings.TrimSpace(backend)
	if b == credentials.BackendFile {
		if p := strings.TrimSpace(path); p != "" {
			return fmt.Sprintf("file (%s)", p)
		}
		return credentials.BackendFile
	}
	return b
}

func formatMonarchSourceSuffix(st MonarchStatus) string {
	src := strings.TrimSpace(st.CredentialSource)
	if src == "" {
		return ""
	}
	if src == clients.CredentialSourceAuthStore {
		if store := formatCredentialStoreBackend(st.CredentialStoreBackend, st.CredentialStorePath); store != "" {
			return "source: " + store
		}
		return "source: auth_store"
	}
	return "source: " + src
}

func runCategorizerCheck(
	ctx context.Context,
	cfg *config.Config,
	deps Deps,
	offline bool,
	timeout time.Duration,
	loadMonarch func() (MonarchStatus, time.Duration, error),
) CheckResult {
	started := time.Now()
	res := CheckResult{
		Group: GroupCore,
		Key:   targets.CoreCategorizer,
		Name:  "Categorizer",
	}

	// 1. Validate categorization rules syntax first (pure, offline-capable).
	if _, err := clients.CompileCategorizerRules(cfg.Categorizer.Rules); err != nil {
		res.Status = StatusFail
		res.Detail = fmt.Sprintf("invalid categorizer rules: %v", err)
		res.Fix = "fix categorizer.rules syntax in config.yaml"
		res.DurationMs = time.Since(started).Milliseconds()
		return res
	}

	// 2. Validate LLM configuration (and API key health when online).
	if deps.CheckLLM == nil {
		res.Status = StatusFail
		res.Detail = "LLM checker not configured"
		return res
	}
	llmStatus, err := runBounded(ctx, timeout, func(cctx context.Context) (LLMStatus, error) {
		return deps.CheckLLM(cctx, cfg, offline)
	})
	if err != nil {
		res.Status = StatusFail
		res.Detail = conciseErr(err, timeout)
		fix := strings.TrimSpace(llmStatus.FixHint)
		if fix == "" {
			fix = clients.CategorizerFixHint(cfg)
		}
		res.Fix = fix
		res.DurationMs = time.Since(started).Milliseconds()
		return res
	}

	// 3. Validate rule provider names & (when online and Monarch succeeded) rule category names.
	ruleWarnings := validateRuleSemantics(cfg.Categorizer.Rules, offline, loadMonarch)
	allWarnings := append([]string(nil), llmStatus.Warnings...)
	allWarnings = append(allWarnings, ruleWarnings...)

	base := llmStatus.Provider
	if model := strings.TrimSpace(llmStatus.Model); model != "" {
		base = fmt.Sprintf("%s (%s)", llmStatus.Provider, model)
	}
	if endpoint := strings.TrimSpace(llmStatus.Endpoint); endpoint != "" {
		base += " · " + endpoint
	}
	if offline {
		offlineDetail := strings.TrimSpace(llmStatus.OfflineDetail)
		if offlineDetail == "" {
			offlineDetail = "key configured (offline)"
		}
		base += " · " + offlineDetail
	} else if onlineDetail := strings.TrimSpace(llmStatus.OnlineDetail); onlineDetail != "" {
		base += " · " + onlineDetail
	}
	if strings.TrimSpace(llmStatus.CredentialStoreBackend) == credentials.BackendFile {
		base += " · auth store: " + formatCredentialStoreBackend(llmStatus.CredentialStoreBackend, llmStatus.CredentialStorePath)
	}
	if len(cfg.Categorizer.Rules) > 0 && len(ruleWarnings) == 0 {
		if len(cfg.Categorizer.Rules) == 1 {
			base += " · 1 rule valid"
		} else {
			base += fmt.Sprintf(" · %d rules valid", len(cfg.Categorizer.Rules))
		}
	}

	res.DurationMs = time.Since(started).Milliseconds()
	if len(allWarnings) > 0 {
		res.Status = StatusWarn
		res.Detail = base + " · " + strings.Join(allWarnings, "; ")
		if len(ruleWarnings) > 0 {
			res.Fix = "check categorizer.rules in config.yaml against your active Monarch expense categories"
		}
		return res
	}

	res.Status = StatusOK
	res.Detail = base
	return res
}

func validateRuleSemantics(
	rules []config.CategorizationRule,
	offline bool,
	loadMonarch func() (MonarchStatus, time.Duration, error),
) []string {
	if len(rules) == 0 {
		return nil
	}
	var warnings []string
	validProviders := map[string]bool{
		targets.ProviderCostco:    true,
		targets.ProviderWalmart:   true,
		targets.ProviderAmazon:    true,
		targets.ProviderTarget:    true,
		targets.ProviderHomeDepot: true,
	}
	for i, r := range rules {
		p := strings.ToLower(strings.TrimSpace(r.Provider))
		if p != "" && !validProviders[p] {
			warnings = append(warnings, fmt.Sprintf("rule %d unknown provider %q", i+1, r.Provider))
		}
	}

	if offline || loadMonarch == nil {
		return warnings
	}
	mStatus, _, mErr := loadMonarch()
	if mErr != nil || len(mStatus.EligibleCategories) == 0 {
		return warnings
	}

	eligible := make(map[string]bool, len(mStatus.EligibleCategories))
	for _, cat := range mStatus.EligibleCategories {
		eligible[strings.ToLower(strings.TrimSpace(cat.Name))] = true
	}
	for i, r := range rules {
		key := strings.ToLower(strings.TrimSpace(r.Category))
		if !eligible[key] {
			warnings = append(warnings, fmt.Sprintf("rule %d category %q not in eligible Monarch categories", i+1, strings.TrimSpace(r.Category)))
		}
	}
	return warnings
}

func runProviderCheck(
	ctx context.Context,
	cfg *config.Config,
	deps Deps,
	target targets.Target,
	offline bool,
	timeout time.Duration,
) CheckResult {
	started := time.Now()
	res := CheckResult{
		Group: GroupProviders,
		Key:   targets.TargetKey(target.Provider, target.Account),
		Name:  target.DisplayName,
	}

	if !target.Configured {
		res.Status = StatusFail
		res.Detail = target.UnconfiguredDetail
		if res.Detail == "" {
			res.Detail = "credentials not found"
		}
		res.Fix = targets.FixCommand(target.Provider, target.Account, targets.FixCookieFile(cfg, target.Provider))
		res.DurationMs = time.Since(started).Milliseconds()
		return res
	}

	if deps.CheckProvider == nil {
		res.Status = StatusFail
		res.Detail = "provider checker not configured"
		return res
	}

	outcome, err := runBounded(ctx, timeout, func(cctx context.Context) (ProviderOutcome, error) {
		return deps.CheckProvider(cctx, cfg, target, offline), nil
	})
	if err != nil {
		outcome = ProviderOutcome{
			Status: StatusFail,
			Detail: conciseErr(err, timeout),
		}
	}
	res.Status = outcome.Status
	res.Detail = outcome.Detail
	res.Fix = outcome.Fix
	if res.Status == StatusFail && res.Fix == "" {
		res.Fix = targets.FixCommand(target.Provider, target.Account, targets.FixCookieFile(cfg, target.Provider))
	}
	res.DurationMs = time.Since(started).Milliseconds()
	return res
}

func hasDuplicateAmazonDefault(cfg *config.Config, runnable []targets.Target) bool {
	if cfg != nil && strings.TrimSpace(cfg.Providers.Amazon.CookieFile) != "" {
		return false
	}
	var hasLegacy, hasNamedDefault bool
	for _, t := range runnable {
		if t.Provider != targets.ProviderAmazon || !t.Configured {
			continue
		}
		switch t.Account {
		case "":
			hasLegacy = true
		case "default":
			hasNamedDefault = true
		}
	}
	return hasLegacy && hasNamedDefault
}

func annotateAmazonShadowDefault(res *CheckResult) {
	const dupNote = "legacy ~/.amazon-go/cookies.json duplicates cookies-default.json"
	if res.Detail == "" {
		res.Detail = dupNote
	} else {
		res.Detail += " · " + dupNote
	}
	if res.Status == StatusOK {
		res.Status = StatusWarn
	}
	res.Fix = "remove stale ~/.amazon-go/cookies.json"
}

const cancelGrace = 50 * time.Millisecond

// runBounded runs fn with a timeout-scoped child context. When the context
// expires, it grants cooperative callers a short grace window to return
// structured diagnostics (such as FixHint) before abandoning a genuinely
// blocking call and returning cctx.Err().
func runBounded[T any](ctx context.Context, timeout time.Duration, fn func(context.Context) (T, error)) (T, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type result struct {
		val T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := fn(cctx)
		ch <- result{val: v, err: err}
	}()

	select {
	case out := <-ch:
		return out.val, out.err
	case <-cctx.Done():
		timer := time.NewTimer(cancelGrace)
		defer timer.Stop()
		select {
		case out := <-ch:
			return out.val, out.err
		case <-timer.C:
			var zero T
			return zero, cctx.Err()
		}
	}
}

func conciseErr(err error, timeout time.Duration) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		return fmt.Sprintf("timed out after %s", timeout)
	}
	return err.Error()
}

func tallySummary(checks []CheckResult) Summary {
	var s Summary
	for _, c := range checks {
		switch c.Status {
		case StatusOK:
			s.OK++
		case StatusWarn:
			s.Warn++
		case StatusFail:
			s.Failed++
		case StatusSkip:
			s.Skipped++
		}
	}
	return s
}
