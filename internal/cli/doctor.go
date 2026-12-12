package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	targetgo "github.com/daslicious/target-go"
	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/clients/localprobe"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

// DoctorFlags holds parsed CLI flags for `itemize doctor`.
type DoctorFlags struct {
	Providers string
	Exclude   string
	Offline   bool
	Timeout   time.Duration
	JSON      bool
	jsonHint  bool
	Verbose   bool
}

// ParseDoctorFlags parses flags passed to `itemize doctor`.
func ParseDoctorFlags(args []string, errOut io.Writer) (DoctorFlags, error) {
	var flags DoctorFlags
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	if errOut == nil {
		errOut = io.Discard
	}
	fs.SetOutput(errOut)
	fs.StringVar(&flags.Providers, "providers", "", "Comma-separated checks to run (e.g. monarch,costco,amazon:wife)")
	fs.StringVar(&flags.Exclude, "exclude", "", "Comma-separated checks to skip (e.g. walmart,amazon:old)")
	fs.BoolVar(&flags.Offline, "offline", false, "Skip network calls; inspect config, SQLite, rules, and local credentials only")
	fs.DurationVar(&flags.Timeout, "timeout", doctor.DefaultTimeout, "Per-check timeout")
	fs.Var(preservingBoolFlag{value: &flags.JSON}, "json", "Emit structured JSON report on stdout")
	fs.BoolVar(&flags.Verbose, "verbose", false, "Enable debug diagnostics on stderr")

	fs.Usage = func() {
		_, _ = fmt.Fprint(errOut, `Usage:
  itemize doctor [flags]

Checks storage, Monarch session, LLM categorizer + rules, and all configured/saved
retailer providers & accounts. Exits 0 when zero checks fail; exits 1 otherwise.

Flags:
`)
		fs.PrintDefaults()
	}

	err := fs.Parse(args)
	flags.jsonHint = resolveFlagJSON(fs, args, flags.JSON, err)
	if err != nil {
		return flags, err
	}
	if fs.NArg() > 0 {
		return flags, asUsageError(fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " ")))
	}
	return flags, nil
}

// RunDoctorCommand executes `itemize doctor` and renders the report to out.
// Returns the report plus any execution/flag error so main can map failures to exit code 1.
func RunDoctorCommand(
	ctx context.Context,
	cfg *config.Config,
	flags DoctorFlags,
	baseLogger *slog.Logger,
	out io.Writer,
) (doctor.Report, error) {
	filter, err := targets.ParseFilter(flags.Providers, flags.Exclude, true)
	if err != nil {
		return doctor.Report{}, err
	}

	deps := DefaultDoctorDeps(baseLogger)
	report, err := doctor.Run(ctx, cfg, deps, doctor.Options{
		Filter:  filter,
		Offline: flags.Offline,
		Timeout: flags.Timeout,
	})
	if err != nil {
		return doctor.Report{}, err
	}

	if flags.JSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return report, err
		}
		return report, nil
	}

	RenderDoctorReport(out, report)
	return report, nil
}

// DefaultDoctorDeps constructs production Deps wired to SQLite, Monarch, LLM, and providers.
func DefaultDoctorDeps(baseLogger *slog.Logger) doctor.Deps {
	return doctorDepsWithLocalProbe(baseLogger, localprobe.Options{})
}

func doctorDepsWithLocalProbe(baseLogger *slog.Logger, probeOpts localprobe.Options) doctor.Deps {
	return doctor.Deps{
		CheckStorage: func(_ context.Context, cfg *config.Config) (doctor.StorageStatus, error) {
			store, err := storage.NewStorage(cfg.Storage.DatabasePath)
			if err != nil {
				return doctor.StorageStatus{}, err
			}
			defer func() { _ = store.Close() }()

			entries, err := store.ListCachedCategories("", 0)
			if err != nil {
				return doctor.StorageStatus{}, err
			}
			openUnmatched, err := store.ListUnmatchedOrders(storage.UnmatchedFilter{
				State: storage.UnmatchedStateOpen,
			})
			if err != nil {
				return doctor.StorageStatus{}, err
			}
			now := time.Now().UTC()
			pendingCount := 0
			staleCount := 0
			oldestStaleDays := 0
			for _, u := range openUnmatched {
				if sync.IsOrderStale(u.OrderDate, now) {
					staleCount++
					if age := sync.OrderAgeDays(u.OrderDate, now); age > oldestStaleDays {
						oldestStaleDays = age
					}
				} else {
					pendingCount++
				}
			}
			return doctor.StorageStatus{
				DatabasePath:     cfg.Storage.DatabasePath,
				CachedItems:      len(entries),
				CacheEnabled:     cfg.Categorizer.IsCacheEnabled(),
				PendingUnmatched: pendingCount,
				StaleUnmatched:   staleCount,
				OldestStaleDays:  oldestStaleDays,
			}, nil
		},
		CheckMonarch: func(ctx context.Context, cfg *config.Config, offline bool) (doctor.MonarchStatus, error) {
			return checkMonarchDoctorWithStore(ctx, cfg, credentials.DefaultStore(baseLogger), offline, baseLogger)
		},
		CheckLLM: func(ctx context.Context, cfg *config.Config, offline bool) (doctor.LLMStatus, error) {
			store := credentials.DefaultStore(baseLogger)
			res, err := clients.ResolveBackendWithStore(cfg, store, baseLogger)
			if err != nil {
				fixHint := res.FixHint
				if !offline && errors.Is(err, clients.ErrNoLLMConfigured) {
					servers := localprobe.Discover(ctx, probeOpts)
					if hint := formatDiscoveredLocalServersHint(servers); hint != "" {
						fixHint = hint
					}
				}
				return doctor.LLMStatus{FixHint: fixHint}, err
			}
			status := llmStatusFromResolution(res)
			storeInfo := store.Info(ctx)
			if storeInfo.Backend == credentials.BackendFile {
				creds, listErr := store.List(ctx)
				hasAICreds := false
				if listErr == nil {
					for _, c := range creds {
						if !credentials.IsNonAIProvider(c.Provider) && c.Kind != credentials.KindSessionCookie {
							hasAICreds = true
							break
						}
					}
				}
				if res.Source == clients.CredentialSourceAuthStore || hasAICreds {
					status.CredentialStoreBackend = storeInfo.Backend
					status.CredentialStorePath = storeInfo.Path
				}
			} else if res.Source == clients.CredentialSourceAuthStore {
				status.CredentialStoreBackend = storeInfo.Backend
			}
			if offline {
				detail, err := res.Backend.CheckOffline()
				if err != nil {
					return doctor.LLMStatus{FixHint: res.FixHint}, err
				}
				status.OfflineDetail = detail
				return status, nil
			}
			return checkOnlineLLMHealth(ctx, res, status, probeOpts, false)
		},
		Discover: DiscoverTargets,
		CheckProvider: func(ctx context.Context, cfg *config.Config, target targets.Target, offline bool) doctor.ProviderOutcome {
			return checkConcreteProvider(ctx, cfg, target, offline, baseLogger)
		},
	}
}

func checkMonarchDoctorWithStore(
	ctx context.Context,
	cfg *config.Config,
	store credentials.Store,
	offline bool,
	baseLogger *slog.Logger,
) (doctor.MonarchStatus, error) {
	res, err := clients.ResolveMonarchCookieWithStore(cfg, store)
	if err != nil {
		return doctor.MonarchStatus{FixHint: clients.MonarchCookieFixHint}, err
	}
	shadowWarning := clients.MonarchShadowWarning(ctx, res, store)
	status := doctor.MonarchStatus{
		CredentialSource:       res.Source,
		CredentialStoreBackend: res.StoreInfo.Backend,
		CredentialStorePath:    res.StoreInfo.Path,
		ExpiresAt:              res.ExpiresAt,
		ShadowWarning:          shadowWarning,
		FixHint:                monarchShadowFixHint(res, shadowWarning),
	}
	if res.Cookie == "" {
		status.FixHint = clients.MonarchCookieSetHint
		_, missingErr := clients.NewMonarchClientFromCookie("", baseLogger)
		return status, missingErr
	}
	mClient, err := clients.NewMonarchClientFromCookie(res.Cookie, baseLogger)
	if err != nil {
		status.FixHint = monarchAuthFailHint(res, shadowWarning)
		return status, err
	}
	if offline {
		return status, nil
	}
	cats, err := mClient.Transactions.Categories().List(ctx)
	if err != nil {
		status.FixHint = monarchAuthFailHint(res, shadowWarning)
		return status, fmt.Errorf("monarch API rejected session or failed: %w", err)
	}
	status.TotalCategories = len(cats)
	status.EligibleCategories = clients.EligibleCategories(cats, cfg.Categorizer.ExcludeCategories)
	if cfg.HasAnyOwnerConfigured() {
		hh, hhErr := mClient.Household.Get(ctx)
		if hhErr != nil {
			status.FixHint = monarchAuthFailHint(res, shadowWarning)
			return status, fmt.Errorf("failed to fetch Monarch household for configured owners: %w", hhErr)
		}
		status.Household = hh
	}
	return status, nil
}

func monarchShadowFixHint(res clients.MonarchCookieResolution, shadowWarning string) string {
	if shadowWarning == "" {
		return ""
	}
	switch res.Source {
	case clients.CredentialSourceEnv:
		if res.HasConfigOverride {
			return "run 'unset MONARCH_COOKIE' and remove monarch.cookie from config.yaml to use the saved Monarch session"
		}
		return "run 'unset MONARCH_COOKIE' to use the saved Monarch session"
	case clients.CredentialSourceConfig:
		return "remove monarch.cookie from config.yaml to use the saved Monarch session"
	default:
		return ""
	}
}

func monarchAuthFailHint(res clients.MonarchCookieResolution, shadowWarning string) string {
	if shadowWarning != "" {
		switch res.Source {
		case clients.CredentialSourceEnv:
			if res.HasConfigOverride {
				return "run 'unset MONARCH_COOKIE' and remove monarch.cookie from config.yaml to use the saved credential store session, or run 'itemize connect monarch'"
			}
			return "run 'unset MONARCH_COOKIE' to use the saved credential store session, or run 'itemize connect monarch'"
		case clients.CredentialSourceConfig:
			return "remove monarch.cookie from config.yaml to use the saved credential store session, or run 'itemize connect monarch'"
		}
	}
	if res.Source == clients.CredentialSourceAuthStore {
		return "run 'itemize connect monarch' to refresh your saved Monarch session"
	}
	return clients.MonarchCookieFixHint
}

func checkConcreteProvider(
	ctx context.Context,
	cfg *config.Config,
	target targets.Target,
	offline bool,
	baseLogger *slog.Logger,
) doctor.ProviderOutcome {
	switch target.Provider {
	case targets.ProviderCostco:
		return checkCostcoDoctor(ctx, cfg, offline, baseLogger)
	case targets.ProviderWalmart:
		return checkWalmartDoctor(ctx, cfg, offline, baseLogger)
	case targets.ProviderAmazon:
		return checkAmazonDoctor(ctx, cfg, target, offline, baseLogger)
	case targets.ProviderTarget:
		return checkTargetDoctor(ctx, target, offline, baseLogger)
	case targets.ProviderHomeDepot:
		return checkHomeDepotDoctor(ctx, cfg, offline, baseLogger)
	default:
		return doctor.ProviderOutcome{
			Status: doctor.StatusFail,
			Detail: fmt.Sprintf("unsupported provider %q", target.Provider),
		}
	}
}

func checkCostcoDoctor(ctx context.Context, cfg *config.Config, offline bool, baseLogger *slog.Logger) doctor.ProviderOutcome {
	if _, err := InspectCostcoConfig(); err != nil {
		return doctor.ProviderOutcome{
			Status: doctor.StatusFail,
			Detail: fmt.Sprintf("failed to read Costco config: %v", err),
			Fix:    targets.FixCommand(targets.ProviderCostco, "", ""),
		}
	}
	tokens, err := InspectCostcoTokens()
	if err != nil {
		return doctor.ProviderOutcome{
			Status: doctor.StatusFail,
			Detail: fmt.Sprintf("failed to read Costco tokens: %v", err),
			Fix:    targets.FixCommand(targets.ProviderCostco, "", ""),
		}
	}

	if offline {
		if tokens == nil || (tokens.IDToken == "" && tokens.RefreshToken == "") {
			return doctor.ProviderOutcome{
				Status: doctor.StatusFail,
				Detail: "~/.costco/tokens.json not found",
				Fix:    targets.FixCommand(targets.ProviderCostco, "", ""),
			}
		}
		if !tokens.TokenExpiry.IsZero() && time.Until(tokens.TokenExpiry) > 0 {
			return doctor.ProviderOutcome{
				Status: doctor.StatusOK,
				Detail: fmt.Sprintf("tokens present · expires in %s (offline)", formatFriendlyDuration(time.Until(tokens.TokenExpiry))),
			}
		}
		if tokens.RefreshToken != "" {
			return doctor.ProviderOutcome{
				Status: doctor.StatusOK,
				Detail: "refresh token present · access token will auto-renew (offline)",
			}
		}
		return doctor.ProviderOutcome{
			Status: doctor.StatusWarn,
			Detail: "access token expired and no refresh token saved",
			Fix:    targets.FixCommand(targets.ProviderCostco, "", ""),
		}
	}

	provider, err := NewCostcoProviderWithLogger(cfg, baseLogger)
	if err != nil {
		return doctor.ProviderOutcome{
			Status: doctor.StatusFail,
			Detail: cleanProviderError(targets.ProviderCostco, err),
			Fix:    targets.FixCommand(targets.ProviderCostco, "", ""),
		}
	}
	if err := provider.HealthCheck(ctx); err != nil {
		return doctor.ProviderOutcome{
			Status: doctor.StatusFail,
			Detail: cleanProviderError(targets.ProviderCostco, err),
			Fix:    targets.FixCommand(targets.ProviderCostco, "", ""),
		}
	}

	if refreshed, err := InspectCostcoTokens(); err == nil && refreshed != nil && !refreshed.TokenExpiry.IsZero() && time.Until(refreshed.TokenExpiry) > 0 {
		return doctor.ProviderOutcome{
			Status: doctor.StatusOK,
			Detail: fmt.Sprintf("valid · token expires in %s", formatFriendlyDuration(time.Until(refreshed.TokenExpiry))),
		}
	}
	return doctor.ProviderOutcome{Status: doctor.StatusOK, Detail: "valid"}
}

func checkWalmartDoctor(ctx context.Context, cfg *config.Config, offline bool, baseLogger *slog.Logger) doctor.ProviderOutcome {
	ok, detail := HasWalmartCredentials()
	if !ok {
		return doctor.ProviderOutcome{
			Status: doctor.StatusFail,
			Detail: detail,
			Fix:    targets.FixCommand(targets.ProviderWalmart, "", ""),
		}
	}
	if offline {
		return doctor.ProviderOutcome{
			Status: doctor.StatusOK,
			Detail: fmt.Sprintf("cookies file present (%s, offline)", detail),
		}
	}

	provider, err := NewWalmartProviderWithLogger(cfg, baseLogger)
	if err != nil {
		return doctor.ProviderOutcome{
			Status: doctor.StatusFail,
			Detail: cleanProviderError(targets.ProviderWalmart, err),
			Fix:    targets.FixCommand(targets.ProviderWalmart, "", ""),
		}
	}
	if err := provider.HealthCheck(ctx); err != nil {
		return doctor.ProviderOutcome{
			Status: doctor.StatusFail,
			Detail: cleanProviderError(targets.ProviderWalmart, err),
			Fix:    targets.FixCommand(targets.ProviderWalmart, "", ""),
		}
	}
	return doctor.ProviderOutcome{Status: doctor.StatusOK, Detail: "valid"}
}

func checkHomeDepotDoctor(ctx context.Context, cfg *config.Config, offline bool, baseLogger *slog.Logger) doctor.ProviderOutcome {
	cookieFile := strings.TrimSpace(cfg.Providers.HomeDepot.CookieFile)
	fix := targets.FixCommand(targets.ProviderHomeDepot, "", cookieFile)
	ok, detail := HasHomeDepotCredentials(cfg)
	if !ok {
		return doctor.ProviderOutcome{Status: doctor.StatusFail, Detail: detail, Fix: fix}
	}
	if offline {
		return doctor.ProviderOutcome{
			Status: doctor.StatusOK,
			Detail: fmt.Sprintf("cookies file present (%s, offline)", detail),
		}
	}
	provider, err := NewHomeDepotProviderWithLogger(cfg, baseLogger)
	if err != nil {
		return doctor.ProviderOutcome{Status: doctor.StatusFail, Detail: cleanProviderError(targets.ProviderHomeDepot, err), Fix: fix}
	}
	if err := provider.HealthCheck(ctx); err != nil {
		return doctor.ProviderOutcome{Status: doctor.StatusFail, Detail: cleanProviderError(targets.ProviderHomeDepot, err), Fix: fix}
	}
	return doctor.ProviderOutcome{Status: doctor.StatusOK, Detail: "valid"}
}

func checkAmazonDoctor(ctx context.Context, cfg *config.Config, target targets.Target, offline bool, baseLogger *slog.Logger) doctor.ProviderOutcome {
	ok, detail := HasAmazonCredentials(cfg, target.Account)
	if !ok {
		return doctor.ProviderOutcome{
			Status: doctor.StatusFail,
			Detail: detail,
			Fix:    targets.FixCommand(targets.ProviderAmazon, target.Account, cfg.Providers.Amazon.CookieFile),
		}
	}
	if offline {
		return doctor.ProviderOutcome{
			Status: doctor.StatusOK,
			Detail: fmt.Sprintf("cookies file present (%s, offline)", detail),
		}
	}

	provider, err := NewAmazonProviderExact(cfg, baseLogger, target.Account)
	if err != nil {
		return doctor.ProviderOutcome{
			Status: doctor.StatusFail,
			Detail: cleanProviderError(targets.ProviderAmazon, err),
			Fix:    targets.FixCommand(targets.ProviderAmazon, target.Account, cfg.Providers.Amazon.CookieFile),
		}
	}
	if err := provider.HealthCheck(ctx); err != nil {
		fix := targets.FixCommand(targets.ProviderAmazon, target.Account, cfg.Providers.Amazon.CookieFile)
		if sync.IsProviderBlockedFailure(err) {
			fix = "wait a few minutes and retry"
		}
		return doctor.ProviderOutcome{
			Status: doctor.StatusFail,
			Detail: cleanProviderError(targets.ProviderAmazon, err),
			Fix:    fix,
		}
	}
	return doctor.ProviderOutcome{Status: doctor.StatusOK, Detail: "valid"}
}

// checkTargetDoctor inspects the Target session without ever calling EnsureFresh
// or Refresh so doctor never sleeps 15 minutes or rotates Target's refresh token.
func checkTargetDoctor(ctx context.Context, target targets.Target, offline bool, baseLogger *slog.Logger) doctor.ProviderOutcome {
	acct := target.DisplayAccount()
	client, displayPath, err := OpenTargetSession(target.Account, baseLogger)
	if err != nil {
		return doctor.ProviderOutcome{
			Status: doctor.StatusFail,
			Detail: cleanProviderError(targets.ProviderTarget, err),
			Fix:    targets.FixCommand(targets.ProviderTarget, target.Account, ""),
		}
	}

	exp, hasExp := client.Session().AccessTokenExpiry()
	if hasExp && time.Until(exp) <= 0 {
		return doctor.ProviderOutcome{
			Status: doctor.StatusWarn,
			Detail: fmt.Sprintf("access token expired %s ago", formatFriendlyDuration(time.Since(exp))),
			Fix:    fmt.Sprintf("itemize target refresh -account %s", acct),
		}
	}

	if offline {
		if hasExp {
			left := time.Until(exp)
			if left < targetRenewWindow {
				return doctor.ProviderOutcome{
					Status: doctor.StatusWarn,
					Detail: fmt.Sprintf("session file present (%s) · access token expires soon (in %s; next sync will wait and auto-renew)", displayPath, formatFriendlyDuration(left)),
				}
			}
			return doctor.ProviderOutcome{
				Status: doctor.StatusOK,
				Detail: fmt.Sprintf("session file present (%s) · access token expires in %s (offline)", displayPath, formatFriendlyDuration(left)),
			}
		}
		return doctor.ProviderOutcome{
			Status: doctor.StatusOK,
			Detail: fmt.Sprintf("session file present (%s, offline)", displayPath),
		}
	}

	if _, err := client.OrderHistory(ctx, targetgo.PurchaseOnline, 1, 1); err != nil {
		return doctor.ProviderOutcome{
			Status: doctor.StatusFail,
			Detail: cleanProviderError(targets.ProviderTarget, err),
			Fix:    targets.FixCommand(targets.ProviderTarget, target.Account, ""),
		}
	}

	if hasExp {
		left := time.Until(exp)
		if left < targetRenewWindow {
			return doctor.ProviderOutcome{
				Status: doctor.StatusWarn,
				Detail: fmt.Sprintf("valid · access token expires soon (in %s; next sync will wait and auto-renew)", formatFriendlyDuration(left)),
			}
		}
		return doctor.ProviderOutcome{
			Status: doctor.StatusOK,
			Detail: fmt.Sprintf("valid · access token expires in %s", formatFriendlyDuration(left)),
		}
	}
	return doctor.ProviderOutcome{Status: doctor.StatusOK, Detail: "valid"}
}

func cleanProviderError(provider string, err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	// Strip redundant embedded "run 'itemize ...' to authenticate" suffix from amazon provider
	// because doctor prints its own aligned `Fix:` line.
	if provider == targets.ProviderAmazon {
		if idx := strings.Index(msg, ". run 'itemize amazon setup"); idx >= 0 {
			msg = msg[:idx]
		}
		msg = strings.TrimPrefix(msg, "amazon auth check failed: ")
	}
	msg = strings.TrimPrefix(msg, "health check failed: ")
	msg = strings.TrimPrefix(msg, "walmart health check failed: ")
	msg = strings.TrimPrefix(msg, "home depot health check failed: ")
	msg = strings.TrimPrefix(msg, "failed to create Home Depot client: ")
	return msg
}

func formatFriendlyDuration(d time.Duration) string {
	if d < 0 {
		d = -d
	}
	if d < time.Minute {
		secs := int(d.Round(time.Second).Seconds())
		if secs < 1 {
			secs = 1
		}
		return fmt.Sprintf("%ds", secs)
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Round(time.Minute).Minutes()))
	}
	hours := int(d / time.Hour)
	mins := int((d % time.Hour).Round(time.Minute).Minutes())
	if hours >= 24 {
		days := hours / 24
		remHours := hours % 24
		if remHours == 0 {
			return fmt.Sprintf("%dd", days)
		}
		return fmt.Sprintf("%dd %dh", days, remHours)
	}
	if mins == 0 || hours >= 6 {
		return fmt.Sprintf("%dh", int(d.Round(time.Hour).Hours()))
	}
	return fmt.Sprintf("%dh %dm", hours, mins)
}

// RenderDoctorReport prints a clean, TTY/NO_COLOR-aware human report to w.
func RenderDoctorReport(w io.Writer, report doctor.Report) {
	st := newOutputStyler(w)

	headerMeta := fmt.Sprintf("timeout: %s", report.Timeout)
	if report.Offline {
		headerMeta = "offline"
	}
	_, _ = fmt.Fprintf(w, "%s (%s)\n", st.wrap(ansiBold, "itemize doctor"), st.wrap(ansiDim, headerMeta))

	var coreChecks, providerChecks []doctor.CheckResult
	nameWidth := 16
	for _, c := range report.Checks {
		if len(c.Name) > nameWidth {
			nameWidth = len(c.Name)
		}
		if c.Group == doctor.GroupCore {
			coreChecks = append(coreChecks, c)
		} else {
			providerChecks = append(providerChecks, c)
		}
	}

	if len(coreChecks) > 0 {
		_, _ = fmt.Fprintf(w, "\n%s\n", st.wrap(ansiBold, "Core"))
		for _, c := range coreChecks {
			renderDoctorCheckLine(w, st, c, nameWidth)
		}
	}
	if len(providerChecks) > 0 {
		_, _ = fmt.Fprintf(w, "\n%s\n", st.wrap(ansiBold, "Providers"))
		for _, c := range providerChecks {
			renderDoctorCheckLine(w, st, c, nameWidth)
		}
	}

	_, _ = fmt.Fprintf(w, "\nSummary: %s · %s · %s · %s\n",
		st.wrap(ansiGreen, fmt.Sprintf("%d ok", report.Summary.OK)),
		colorIfNonZero(st, ansiYellow, report.Summary.Warn, fmt.Sprintf("%d warn", report.Summary.Warn)),
		colorIfNonZero(st, ansiRed, report.Summary.Failed, fmt.Sprintf("%d failed", report.Summary.Failed)),
		st.wrap(ansiDim, fmt.Sprintf("%d skipped", report.Summary.Skipped)),
	)
}

func renderDoctorCheckLine(w io.Writer, st outputStyler, c doctor.CheckResult, nameWidth int) {
	icon, detailStyle := doctorStatusIconAndColor(st, c.Status)
	detail := c.Detail
	if detailStyle != "" {
		detail = st.wrap(detailStyle, detail)
	}
	_, _ = fmt.Fprintf(w, "  %s %-*s  %s\n", icon, nameWidth, c.Name, detail)
	if c.Fix != "" {
		indent := strings.Repeat(" ", 4+nameWidth+2)
		_, _ = fmt.Fprintf(w, "%s%s %s\n", indent, st.wrap(ansiBold, "Fix:"), c.Fix)
	}
}

func doctorStatusIconAndColor(st outputStyler, status doctor.Status) (string, string) {
	switch status {
	case doctor.StatusOK:
		return st.wrap(ansiGreen, "✓"), ""
	case doctor.StatusWarn:
		return st.wrap(ansiYellow, "!"), ansiYellow
	case doctor.StatusFail:
		return st.wrap(ansiRed, "✗"), ansiRed
	default:
		return st.wrap(ansiDim, "-"), ansiDim
	}
}

func llmStatusFromResolution(res clients.BackendResolution) doctor.LLMStatus {
	info := res.Backend.Info()
	return doctor.LLMStatus{
		Provider:         info.Provider,
		Model:            info.Model,
		Endpoint:         res.Backend.Endpoint(),
		FixHint:          res.FixHint,
		Warnings:         res.Warnings,
		CredentialSource: res.Source,
	}
}

func checkLLMRecord(
	ctx context.Context,
	rec credentials.Record,
	logger *slog.Logger,
	probeOpts localprobe.Options,
) (doctor.LLMStatus, error) {
	res, err := clients.ResolveRecordBackend(rec, logger)
	if err != nil {
		return doctor.LLMStatus{FixHint: res.FixHint}, err
	}
	status := llmStatusFromResolution(res)
	return checkOnlineLLMHealth(ctx, res, status, probeOpts, true)
}

func checkOnlineLLMHealth(
	ctx context.Context,
	res clients.BackendResolution,
	status doctor.LLMStatus,
	probeOpts localprobe.Options,
	strictLocalModel bool,
) (doctor.LLMStatus, error) {
	kind, isLocal := detectLocalBackendKind(status.Provider, status.Endpoint)
	if !isLocal {
		if err := res.Backend.HealthCheck(ctx); err != nil {
			return doctor.LLMStatus{FixHint: res.FixHint}, err
		}
		return appendOnlineBackendMetadata(res.Backend, status), nil
	}

	targetEndpoint := strings.TrimSpace(res.ConnectionURL)
	if targetEndpoint == "" {
		targetEndpoint = status.Endpoint
	}
	spec, ok := localprobe.EndpointSpecForBaseURL(kind, targetEndpoint)
	if !ok {
		if err := res.Backend.HealthCheck(ctx); err != nil {
			return doctor.LLMStatus{FixHint: res.FixHint}, err
		}
		return appendOnlineBackendMetadata(res.Backend, status), nil
	}

	// Run backend health check (/v1/models) and native model-list probe concurrently
	// so a stalled check cannot exhaust ctx before the native probe starts.
	healthCh := make(chan error, 1)
	probeCh := make(chan localprobe.Server, 1)
	go func() {
		healthCh <- res.Backend.HealthCheck(ctx)
	}()
	go func() {
		probeCh <- localprobe.ProbeEndpoint(ctx, spec, probeOpts)
	}()

	healthErr := <-healthCh
	srv := <-probeCh
	compatModels, hasCompatModels := backendOnlineModels(res.Backend)

	if (srv.Reachable && len(srv.Models) == 0) || (strictLocalModel && healthErr == nil && hasCompatModels && len(compatModels) == 0) {
		switch kind {
		case localprobe.KindOllama:
			return doctor.LLMStatus{
				FixHint: "run 'ollama pull <model>' (e.g., ollama pull llama3.2)",
			}, fmt.Errorf("local Ollama running at %s but no models pulled", status.Endpoint)
		case localprobe.KindLMStudio:
			return doctor.LLMStatus{
				FixHint: "load a model and start the Local Server in LM Studio",
			}, fmt.Errorf("local LM Studio running at %s but no models loaded", status.Endpoint)
		}
	}
	if healthErr != nil {
		if srv.Reachable && len(srv.Models) > 0 {
			return doctor.LLMStatus{
				FixHint: fmt.Sprintf("check the OpenAI-compatible endpoint at %s", status.Endpoint),
			}, healthErr
		}
		return doctor.LLMStatus{FixHint: localUnreachableFixHint(kind, status.Endpoint)}, healthErr
	}
	status = appendOnlineBackendMetadata(res.Backend, status)

	if !strictLocalModel {
		if !srv.Reachable && srv.Err != nil &&
			(status.Provider == credentials.ProviderOllama || status.Provider == credentials.ProviderLMStudio || kind == localprobe.KindLMStudio) {
			status.Warnings = append(status.Warnings, fmt.Sprintf(
				"could not verify configured model on %s (probe failed: %v)",
				srv.Name, sanitizeHintText(srv.Err.Error()),
			))
		}
		if srv.Reachable && len(srv.Models) > 0 && !localprobe.HasModel(kind, srv.Models, status.Model) {
			safeModels := strings.Join(formatTerminalSafeList(srv.Models), ", ")
			status.Warnings = append(status.Warnings, fmt.Sprintf(
				"configured model %q not found on %s (available: %s)",
				status.Model, srv.Name, safeModels,
			))
		}
		return status, nil
	}

	if srv.Reachable && srv.IsKnownNonCompletionModel(status.Model) {
		selectable := srv.SelectableModels()
		hint := "run 'ollama pull llama3.2' to pull a chat model"
		if len(selectable) > 0 {
			hint = fmt.Sprintf("choose a chat model on %s (%s)", srv.Name, strings.Join(formatTerminalSafeList(selectable), ", "))
		}
		return doctor.LLMStatus{
			FixHint: hint,
		}, fmt.Errorf("model %q on %s does not support chat completion", formatTerminalSafe(status.Model), srv.Name)
	}
	if kind == localprobe.KindOllama && srv.Reachable && !srv.CapabilitiesKnown {
		if caps, capsOK := localprobe.ProbeOllamaModelCapabilities(ctx, targetEndpoint, status.Model, probeOpts); capsOK && !slices.Contains(caps, "completion") {
			return doctor.LLMStatus{
				FixHint: "choose a chat completion model or run 'ollama pull llama3.2'",
			}, fmt.Errorf("model %q on %s does not support chat completion", formatTerminalSafe(status.Model), srv.Name)
		}
	}

	if !hasCompatModels {
		errDetail := "model list missing on /models response"
		if srv.Err != nil {
			errDetail = sanitizeHintText(srv.Err.Error())
		}
		return doctor.LLMStatus{
			FixHint: fmt.Sprintf("verify %s exposes a model list at %s", srv.Name, status.Endpoint),
		}, fmt.Errorf("could not verify model %q on %s (%s)", formatTerminalSafe(status.Model), srv.Name, errDetail)
	}

	matchKind := localprobe.KindLMStudio
	if kind == localprobe.KindOllama && srv.Reachable {
		matchKind = localprobe.KindOllama
	}
	if !localprobe.HasModel(matchKind, compatModels, status.Model) {
		safeModels := strings.Join(formatTerminalSafeList(compatModels), ", ")
		return doctor.LLMStatus{
			FixHint: fmt.Sprintf("choose an available model on %s (%s)", srv.Name, safeModels),
		}, fmt.Errorf("model %q not found on %s (available: %s)", formatTerminalSafe(status.Model), srv.Name, safeModels)
	}
	return status, nil
}

func backendOnlineModels(backend clients.DiagnosticBackend) ([]string, bool) {
	type onlineModelsReporter interface {
		OnlineModels() ([]string, bool)
	}
	if r, ok := backend.(onlineModelsReporter); ok {
		return r.OnlineModels()
	}
	return nil, false
}

func appendOnlineBackendMetadata(backend clients.DiagnosticBackend, status doctor.LLMStatus) doctor.LLMStatus {
	type onlineDetailReporter interface {
		OnlineDetail() string
	}
	if r, ok := backend.(onlineDetailReporter); ok {
		status.OnlineDetail = r.OnlineDetail()
	}
	type onlineWarningsReporter interface {
		OnlineWarnings() []string
	}
	if r, ok := backend.(onlineWarningsReporter); ok {
		status.Warnings = append(status.Warnings, r.OnlineWarnings()...)
	}
	return status
}

func detectLocalBackendKind(provider, endpoint string) (localprobe.Kind, bool) {
	switch provider {
	case credentials.ProviderOllama:
		return localprobe.KindOllama, true
	case credentials.ProviderLMStudio:
		return localprobe.KindLMStudio, true
	default:
		return localprobe.DetectKindFromBaseURL(endpoint)
	}
}

func localUnreachableFixHint(kind localprobe.Kind, endpoint string) string {
	switch kind {
	case localprobe.KindOllama:
		return fmt.Sprintf("start Ollama (e.g. 'ollama serve') or verify %s is reachable", endpoint)
	case localprobe.KindLMStudio:
		return fmt.Sprintf("start the Local Server in LM Studio or verify %s is reachable", endpoint)
	default:
		return fmt.Sprintf("verify %s is reachable", endpoint)
	}
}

func formatDiscoveredLocalServersHint(servers []localprobe.Server) string {
	var hints []string
	for _, srv := range servers {
		if !srv.Reachable {
			continue
		}
		baseURLFlag := " OPENAI_BASE_URL=" + posixShellQuote(sanitizeHintText(srv.BaseURL))
		if len(srv.Models) > 0 {
			displayModels := formatTerminalSafeList(srv.Models)
			recommended := suggestedDiscoveryModel(srv)
			if recommended == "" || hasControlChars(recommended) {
				hints = append(hints, fmt.Sprintf(
					"detected local %s (%s) — set CATEGORIZER_PROVIDER=%s%s and OPENAI_MODEL=<model>",
					srv.Name, strings.Join(displayModels, ", "), srv.Kind, baseURLFlag,
				))
				continue
			}
			hints = append(hints, fmt.Sprintf(
				"detected local %s (%s) — set CATEGORIZER_PROVIDER=%s%s OPENAI_MODEL=%s",
				srv.Name, strings.Join(displayModels, ", "), srv.Kind, baseURLFlag, posixShellQuote(recommended),
			))
			continue
		}
		switch srv.Kind {
		case localprobe.KindOllama:
			hints = append(hints, fmt.Sprintf(
				"detected local Ollama at %s (no models pulled) — run 'ollama pull llama3.2' then set CATEGORIZER_PROVIDER=ollama%s OPENAI_MODEL=llama3.2",
				srv.BaseURL, baseURLFlag,
			))
		case localprobe.KindLMStudio:
			hints = append(hints, fmt.Sprintf(
				"detected local LM Studio at %s (no models loaded) — load a model in LM Studio then set CATEGORIZER_PROVIDER=lmstudio%s OPENAI_MODEL=<model>",
				srv.BaseURL, baseURLFlag,
			))
		default:
			hints = append(hints, fmt.Sprintf(
				"detected local %s at %s (no models available) — set CATEGORIZER_PROVIDER=%s%s OPENAI_MODEL=<model>",
				srv.Name, srv.BaseURL, srv.Kind, baseURLFlag,
			))
		}
	}
	return strings.Join(hints, "; ")
}

func suggestedDiscoveryModel(srv localprobe.Server) string {
	if rec := strings.TrimSpace(srv.RecommendedModel); rec != "" {
		return rec
	}
	if !srv.CapabilitiesKnown && len(srv.Models) > 0 {
		return srv.Models[0]
	}
	return ""
}

func hasControlChars(s string) bool {
	return strings.ContainsFunc(s, unicode.IsControl)
}

func formatTerminalSafe(s string) string {
	if hasControlChars(s) {
		return strconv.Quote(s)
	}
	return s
}

func formatTerminalSafeList(items []string) []string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = formatTerminalSafe(item)
	}
	return out
}

func sanitizeHintText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

func isSafeUnquotedShellToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if isAlphaNum {
			continue
		}
		switch c {
		case '.', '_', '-', ':', '/', '@', '+':
			continue
		default:
			return false
		}
	}
	return true
}

func posixShellQuote(s string) string {
	if isSafeUnquotedShellToken(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func colorIfNonZero(st outputStyler, color string, count int, text string) string {
	if count == 0 {
		return st.wrap(ansiDim, text)
	}
	return st.wrap(color, text)
}
