package cli

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	costcogo "github.com/eshaffer321/costco-go/pkg/costco"
	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/adapters/providers/costco"
	homedepotprovider "github.com/eshaffer321/itemize/internal/adapters/providers/homedepot"
	"github.com/eshaffer321/itemize/internal/adapters/providers/walmart"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/logging"
	hdgo "github.com/keithah/homedepot-go"
)

// ErrProviderNotConfigured indicates that a provider has no local session or
// configured credentials available yet.
var ErrProviderNotConfigured = errors.New("provider not configured")

// NewCostcoProviderWithLogger creates a Costco provider deriving its logger from
// base and using account verbatim ("" selects legacy ~/.costco/ without falling
// back to cfg.Providers.Costco.AccountName; callers wanting default resolution
// should call config.ResolveDefaultAccount first). When account is "default"
// and ~/.costco/accounts/default/ has no on-disk state while legacy ~/.costco/
// does, "default" aliases to legacy ~/.costco/ to match targets.Resolve.
func NewCostcoProviderWithLogger(cfg *config.Config, base *slog.Logger, account string) (providers.OrderProvider, error) {
	acct := strings.TrimSpace(account)
	if !targets.IsValidAccountName(acct) {
		return nil, fmt.Errorf("invalid Costco account name %q: use only letters, numbers, dashes, and underscores", acct)
	}
	acct = connectadapter.ResolveCostcoAccountAlias(acct)
	if st := inspectCostcoTokenPath(acct); st.broken {
		return nil, st.err
	}
	if st := inspectCostcoConfigPath(acct); st.broken {
		return nil, st.err
	}
	_, err := InspectCostcoConfig(acct)
	if err != nil {
		return nil, fmt.Errorf("failed to load Costco config: %w", err)
	}
	tokens, err := InspectCostcoTokens(acct)
	if err != nil {
		return nil, fmt.Errorf("failed to load Costco tokens: %w", err)
	}

	costcoLogger := logging.WithSystem(base, "costco")
	hasSavedTokens := tokens != nil && (tokens.IDToken != "" || tokens.RefreshToken != "")
	if !hasSavedTokens {
		displayPath := "~/.costco/tokens.json"
		if p, pathErr := connectadapter.CostcoTokenPathForAccount(acct); pathErr == nil {
			displayPath = httpsec.ShortenHomePath(p)
		}
		fixCmd := targets.FixCommand(targets.ProviderCostco, acct, "")
		return nil, fmt.Errorf("costco: %w (%s not found; run '%s')", ErrProviderNotConfigured, displayPath, fixCmd)
	}

	return costco.NewProvider(cfg, acct, costcoLogger), nil
}

// NewWalmartProviderWithLogger creates a Walmart provider deriving its logger from base.
func NewWalmartProviderWithLogger(_ *config.Config, base *slog.Logger) (providers.OrderProvider, error) {
	cookiePath, err := connectadapter.DefaultWalmartCookiePath()
	if err != nil {
		return nil, err
	}

	walmartLogger := logging.WithSystem(base, "walmart")
	return walmart.NewProviderFromCookieFile(cookiePath, walmartLogger), nil
}

// NewHomeDepotProviderWithLogger creates a Home Depot provider. Auth is cookie
// replay from ~/.homedepot-api/cookies.json (or providers.homedepot.cookie_file
// / HOMEDEPOT_COOKIE_FILE); homedepot-go decodes the THD_CUSTOMER cookie for
// the API token.
//
// Construction errors are sanitized: homedepot-go file errors embed the
// cookie path (which can include a username), and provider-creation failures
// are sent to telemetry.
func NewHomeDepotProviderWithLogger(cfg *config.Config, base *slog.Logger) (providers.OrderProvider, error) {
	rateLimit, err := cfg.Providers.HomeDepot.RateLimitDuration()
	if err != nil {
		return nil, err
	}
	hdLogger := logging.WithSystem(base, "homedepot")
	client, err := hdgo.NewClient(hdgo.Config{
		CookieFile: strings.TrimSpace(cfg.Providers.HomeDepot.CookieFile),
		Logger:     hdLogger,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create Home Depot client: %w", homedepotprovider.SanitizeError(err))
	}
	return homedepotprovider.NewProvider(client, hdLogger, rateLimit), nil
}

// HasHomeDepotCredentials reports whether the configured (or default
// ~/.homedepot-api/cookies.json) Home Depot cookie file exists and is non-empty.
func HasHomeDepotCredentials(cfg *config.Config) (bool, string) {
	path := ""
	if cfg != nil {
		path = strings.TrimSpace(cfg.Providers.HomeDepot.CookieFile)
	}
	if path == "" {
		p, err := hdgo.DefaultCookiePath()
		if err != nil {
			return false, "could not resolve ~/.homedepot-api/cookies.json"
		}
		path = p
	}
	return checkNonEmptyCredentialFile(path)
}

// NewAmazonProviderWithLogger creates an Amazon provider deriving its logger from base.
// When account is empty, cfg.Providers.Amazon.AccountName is used as a fallback.
func NewAmazonProviderWithLogger(cfg *config.Config, base *slog.Logger, account string) (*amazonprovider.Provider, error) {
	profile := config.ResolveDefaultAccount(cfg, targets.ProviderAmazon, account)
	return NewAmazonProviderExact(cfg, base, profile)
}

// NewAmazonProviderExact creates an Amazon provider using account verbatim ("" selects
// the unnamed default cookie file or cfg.Providers.Amazon.CookieFile without falling
// back to cfg.Providers.Amazon.AccountName).
func NewAmazonProviderExact(cfg *config.Config, base *slog.Logger, account string) (*amazonprovider.Provider, error) {
	if !targets.IsValidAccountName(account) {
		return nil, fmt.Errorf("invalid Amazon account name %q: use only letters, numbers, dashes, and underscores", account)
	}
	amazonLogger := logging.WithSystem(base, "amazon")

	cookieFile := ""
	if account == "" {
		resolved, isCustom, err := connectadapter.ResolveAmazonCookieFile(cfg, "", "")
		if err != nil {
			return nil, err
		}
		if isCustom {
			cookieFile = resolved
		}
	}

	providerCfg := &amazonprovider.ProviderConfig{
		Profile:    account,
		CookieFile: cookieFile,
	}

	return amazonprovider.NewProvider(amazonLogger, providerCfg), nil
}

// ResolveAmazonAccount returns the explicit Amazon cookie account for this run.
// A single positional account is accepted for the common `itemize amazon wife`
// shape, but ambiguous mixes are rejected so arguments are never ignored.
func ResolveAmazonAccount(cfg *config.Config, flagAccount string, extraArgs []string) (string, error) {
	if len(extraArgs) > 1 {
		return "", fmt.Errorf("unexpected arguments: %s; use -account %s", strings.Join(extraArgs, " "), extraArgs[0])
	}
	if len(extraArgs) == 1 {
		if flagAccount != "" {
			return "", fmt.Errorf("use either -account or a positional account, not both")
		}
		return extraArgs[0], nil
	}
	if flagAccount != "" {
		return flagAccount, nil
	}
	return config.ResolveDefaultAccount(cfg, targets.ProviderAmazon, ""), nil
}

// ResolveAmazonSetupAccount requires the account being created to be explicit.
// Setup must not silently reuse an environment or config default because doing
// so could overwrite a different account's persistent browser profile.
func ResolveAmazonSetupAccount(flagAccount string, extraArgs []string) (string, error) {
	if len(extraArgs) > 1 {
		return "", fmt.Errorf("unexpected arguments: %s; use -account %s", strings.Join(extraArgs, " "), extraArgs[0])
	}
	if len(extraArgs) == 1 {
		if flagAccount != "" {
			return "", fmt.Errorf("use either -account or a positional account, not both")
		}
		return extraArgs[0], nil
	}
	if flagAccount == "" {
		return "", fmt.Errorf("amazon setup requires -account <name>")
	}
	return flagAccount, nil
}

// ListAmazonAccounts returns the names of saved amazon-go cookie accounts found
// under ~/.amazon-go (files named cookies-<account>.json).
func ListAmazonAccounts(_ *config.Config) ([]string, error) {
	return connectadapter.ListAmazonAccounts()
}

// ListAllAmazonAccounts returns all discovered Amazon accounts on disk:
// "" if the default ~/.amazon-go/cookies.json (or configured CookieFile) exists
// and is non-empty, plus sorted named accounts from cookies-<account>.json.
func ListAllAmazonAccounts(cfg *config.Config) ([]string, error) {
	return connectadapter.ListAllAmazonAccounts(cfg)
}

type snapshotFileState struct {
	valid      bool
	configured bool
	broken     bool
	empty      bool
	detail     string
	fix        string
	err        error
}

type snapshotPathSpec struct {
	provider    string
	account     string
	pathFn      func() (string, error)
	inspectFn   func(string) (os.FileInfo, error)
	errNotFound error
	errEmpty    error
	errSymlink  error
	errNonReg   error
	errTooLarge error
}

func inspectSnapshotPath(spec snapshotPathSpec) snapshotFileState {
	path, err := spec.pathFn()
	if err != nil {
		return snapshotFileState{
			detail: err.Error(),
			fix:    targets.FixCommand(spec.provider, spec.account, ""),
		}
	}
	display := httpsec.ShortenHomePath(path)
	if _, err := spec.inspectFn(path); err != nil {
		fix := snapshotFileFixHint(spec.provider, spec.account, display, err, spec.errSymlink, spec.errNonReg, spec.errTooLarge)
		switch {
		case errors.Is(err, spec.errNotFound):
			return snapshotFileState{detail: fmt.Sprintf("%s not found", display), fix: fix}
		case errors.Is(err, spec.errEmpty):
			return snapshotFileState{empty: true, detail: fmt.Sprintf("%s is empty", display), fix: fix}
		case errors.Is(err, spec.errSymlink):
			return snapshotFileState{configured: true, broken: true, detail: fmt.Sprintf("%s is a symlink", display), fix: fix, err: err}
		case errors.Is(err, spec.errNonReg):
			return snapshotFileState{configured: true, broken: true, detail: fmt.Sprintf("%s is not a regular file", display), fix: fix, err: err}
		case errors.Is(err, spec.errTooLarge):
			return snapshotFileState{configured: true, broken: true, detail: fmt.Sprintf("%s exceeds maximum size", display), fix: fix, err: err}
		default:
			return snapshotFileState{configured: true, broken: true, detail: fmt.Sprintf("%s unreadable: %v", display, err), fix: fix, err: err}
		}
	}
	return snapshotFileState{valid: true, configured: true, detail: display}
}

func inspectCostcoTokenPath(account string) snapshotFileState {
	acct := strings.TrimSpace(account)
	return inspectSnapshotPath(snapshotPathSpec{
		provider:    targets.ProviderCostco,
		account:     acct,
		pathFn:      func() (string, error) { return connectadapter.CostcoTokenPathForAccount(acct) },
		inspectFn:   connectadapter.InspectCostcoTokenFile,
		errNotFound: connectadapter.ErrCostcoTokenNotFound,
		errEmpty:    connectadapter.ErrCostcoTokenEmpty,
		errSymlink:  connectadapter.ErrCostcoTokenSymlink,
		errNonReg:   connectadapter.ErrCostcoTokenNonRegular,
		errTooLarge: connectadapter.ErrCostcoTokenTooLarge,
	})
}

func inspectCostcoConfigPath(account string) snapshotFileState {
	acct := strings.TrimSpace(account)
	return inspectSnapshotPath(snapshotPathSpec{
		provider:    targets.ProviderCostco,
		account:     acct,
		pathFn:      func() (string, error) { return connectadapter.CostcoConfigPathForAccount(acct) },
		inspectFn:   connectadapter.InspectCostcoConfigFile,
		errNotFound: connectadapter.ErrCostcoConfigNotFound,
		errEmpty:    connectadapter.ErrCostcoConfigEmpty,
		errSymlink:  connectadapter.ErrCostcoConfigSymlink,
		errNonReg:   connectadapter.ErrCostcoConfigNonRegular,
		errTooLarge: connectadapter.ErrCostcoConfigTooLarge,
	})
}

// HasCostcoCredentials reports whether Costco saved tokens exist for account
// ("" for legacy ~/.costco/, or a named account under ~/.costco/accounts/<name>/),
// along with a diagnostic detail string when unconfigured. Broken token/config
// paths (symlinks, non-regular entries, >4 MiB files, malformed JSON)
// intentionally return true so doctor and sync fail loudly with actionable
// remediation. Global COSTCO_EMAIL / providers.costco.email never marks a
// missing account as configured.
func HasCostcoCredentials(_ *config.Config, account string) (bool, string) {
	acct := strings.TrimSpace(account)
	if !targets.IsValidAccountName(acct) {
		return false, fmt.Sprintf("invalid Costco account name %q", acct)
	}
	tokState := inspectCostcoTokenPath(acct)
	if tokState.broken {
		return true, tokState.detail
	}
	if cfgState := inspectCostcoConfigPath(acct); cfgState.broken {
		return true, cfgState.detail
	}
	_, err := InspectCostcoConfig(acct)
	if err != nil {
		return true, fmt.Sprintf("invalid Costco config: %v", err)
	}
	tokens, err := InspectCostcoTokens(acct)
	if err != nil {
		return true, fmt.Sprintf("invalid Costco tokens: %v", err)
	}

	displayPath := "~/.costco/tokens.json"
	if acct != "" {
		displayPath = fmt.Sprintf("~/.costco/accounts/%s/tokens.json", acct)
	}
	if p, pathErr := connectadapter.CostcoTokenPathForAccount(acct); pathErr == nil {
		displayPath = httpsec.ShortenHomePath(p)
	}
	if tokens != nil && (tokens.IDToken != "" || tokens.RefreshToken != "") {
		return true, displayPath
	}
	if tokState.empty {
		return false, tokState.detail
	}
	return false, displayPath + " not found"
}

// InspectCostcoConfig loads saved Costco configuration for account from disk
// without following symlinks or reading unbounded files.
func InspectCostcoConfig(account string) (*connectadapter.CostcoStoredConfig, error) {
	path, err := connectadapter.CostcoConfigPathForAccount(account)
	if err != nil {
		return nil, err
	}
	return connectadapter.LoadCostcoConfig(path)
}

// InspectCostcoTokens loads saved Costco tokens for account from disk without
// refreshing them, following symlinks, or reading unbounded files.
func InspectCostcoTokens(account string) (*costcogo.StoredTokens, error) {
	path, err := connectadapter.CostcoTokenPathForAccount(account)
	if err != nil {
		return nil, err
	}
	return connectadapter.LoadCostcoTokens(path)
}

// HasWalmartCredentials reports whether Walmart has local credential state on
// disk (~/.walmart-api/cookies.json). Broken on-disk paths (symlinks,
// directories, >4 MiB files, unreadable entries) intentionally return true so
// `itemize doctor` and `itemize sync` run the Walmart check and fail loudly
// with actionable remediation instead of silently skipping Walmart as unconfigured
// (matching HasCostcoCredentials).
func HasWalmartCredentials() (bool, string) {
	st := inspectWalmartCredentials()
	return st.configured, st.detail
}

func snapshotFileFixHint(provider, account, display string, err, errSymlink, errNonReg, errTooLarge error) string {
	fixCmd := targets.FixCommand(provider, account, "")
	switch {
	case errors.Is(err, errSymlink), errors.Is(err, errNonReg):
		return fmt.Sprintf("remove or move %s aside, then run '%s'", display, fixCmd)
	case errors.Is(err, errTooLarge):
		return fmt.Sprintf("remove %s, then run '%s'", display, fixCmd)
	default:
		return fixCmd
	}
}

func walmartFixHintForError(display string, err error) string {
	return snapshotFileFixHint(
		targets.ProviderWalmart,
		"",
		display,
		err,
		connectadapter.ErrWalmartCookieSymlink,
		connectadapter.ErrWalmartCookieNonRegular,
		connectadapter.ErrWalmartCookieTooLarge,
	)
}

func costcoFixHintForError(account string, err error) string {
	acct := strings.TrimSpace(account)
	if errors.Is(err, connectadapter.ErrCostcoConfigSymlink) ||
		errors.Is(err, connectadapter.ErrCostcoConfigNonRegular) ||
		errors.Is(err, connectadapter.ErrCostcoConfigTooLarge) {
		display := "~/.costco/config.json"
		if acct != "" {
			display = fmt.Sprintf("~/.costco/accounts/%s/config.json", acct)
		}
		if p, pathErr := connectadapter.CostcoConfigPathForAccount(acct); pathErr == nil {
			display = httpsec.ShortenHomePath(p)
		}
		return snapshotFileFixHint(
			targets.ProviderCostco,
			acct,
			display,
			err,
			connectadapter.ErrCostcoConfigSymlink,
			connectadapter.ErrCostcoConfigNonRegular,
			connectadapter.ErrCostcoConfigTooLarge,
		)
	}
	display := "~/.costco/tokens.json"
	if acct != "" {
		display = fmt.Sprintf("~/.costco/accounts/%s/tokens.json", acct)
	}
	if p, pathErr := connectadapter.CostcoTokenPathForAccount(acct); pathErr == nil {
		display = httpsec.ShortenHomePath(p)
	}
	return snapshotFileFixHint(
		targets.ProviderCostco,
		acct,
		display,
		err,
		connectadapter.ErrCostcoTokenSymlink,
		connectadapter.ErrCostcoTokenNonRegular,
		connectadapter.ErrCostcoTokenTooLarge,
	)
}

func providerFixHintForError(provider, account, cookieFile string, err error) string {
	switch config.NormalizeProviderKey(provider) {
	case targets.ProviderWalmart:
		display := "~/.walmart-api/cookies.json"
		if p, pathErr := connectadapter.DefaultWalmartCookiePath(); pathErr == nil {
			display = httpsec.ShortenHomePath(p)
		}
		return walmartFixHintForError(display, err)
	case targets.ProviderCostco:
		return costcoFixHintForError(account, err)
	default:
		return targets.FixCommand(provider, account, cookieFile)
	}
}

// targetFixHintForError returns a FixHintForError classifier bound to cfg's
// cookie-file overrides so `itemize sync` and `itemize serve` emit identical
// remediation hints for the same provider auth or credential error.
func targetFixHintForError(cfg *config.Config) func(targets.Target, error) string {
	return func(target targets.Target, err error) string {
		return providerFixHintForError(target.Provider, target.Account, targets.FixCookieFile(cfg, target.Provider), err)
	}
}

func inspectWalmartCredentials() snapshotFileState {
	return inspectSnapshotPath(snapshotPathSpec{
		provider:    targets.ProviderWalmart,
		pathFn:      connectadapter.DefaultWalmartCookiePath,
		inspectFn:   connectadapter.InspectWalmartCookieFile,
		errNotFound: connectadapter.ErrWalmartCookieNotFound,
		errEmpty:    connectadapter.ErrWalmartCookieEmpty,
		errSymlink:  connectadapter.ErrWalmartCookieSymlink,
		errNonReg:   connectadapter.ErrWalmartCookieNonRegular,
		errTooLarge: connectadapter.ErrWalmartCookieTooLarge,
	})
}

// HasAmazonCredentials reports whether the resolved Amazon cookie file for account exists and is non-empty.
func HasAmazonCredentials(cfg *config.Config, account string) (bool, string) {
	path, err := ResolveAmazonCookiePath(cfg, account)
	if err != nil {
		return false, err.Error()
	}
	return checkNonEmptyCredentialFile(path)
}

// ResolveAmazonCookiePath returns the cookie file path that would be used for account.
func ResolveAmazonCookiePath(cfg *config.Config, account string) (string, error) {
	path, _, err := connectadapter.ResolveAmazonCookieFile(cfg, "", account)
	return path, err
}

func checkNonEmptyCredentialFile(path string) (bool, string) {
	display := httpsec.ShortenHomePath(path)
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, fmt.Sprintf("%s not found", display)
		}
		return false, fmt.Sprintf("%s unreadable: %v", display, err)
	}
	if info.IsDir() || info.Size() == 0 {
		return false, fmt.Sprintf("%s is empty", display)
	}
	return true, display
}

// DiscoverTargets inspects local credential files and saved accounts across all
// retail providers so targets.Resolve can determine runnable and skipped targets.
func DiscoverTargets(cfg *config.Config) (targets.Discovery, error) {
	costcoAccounts, err := connectadapter.ListAllCostcoAccounts()
	if err != nil {
		return targets.Discovery{}, err
	}
	hasWalmart, walmartDetail := HasWalmartCredentials()
	hasHomeDepot, homeDepotDetail := HasHomeDepotCredentials(cfg)
	amazonAccounts, err := ListAllAmazonAccounts(cfg)
	if err != nil {
		return targets.Discovery{}, err
	}
	targetAccounts, err := ListTargetAccounts()
	if err != nil {
		return targets.Discovery{}, err
	}
	return targets.Discovery{
		CostcoAccounts: costcoAccounts,
		CostcoAccountHas: func(account string) (bool, string) {
			return HasCostcoCredentials(cfg, account)
		},
		HasWalmart:      hasWalmart,
		HasHomeDepot:    hasHomeDepot,
		HomeDepotDetail: homeDepotDetail,
		WalmartDetail:   walmartDetail,
		AmazonAccounts:  amazonAccounts,
		AmazonAccountHas: func(account string) (bool, string) {
			return HasAmazonCredentials(cfg, account)
		},
		TargetAccounts: targetAccounts,
		TargetAccountHas: func(account string) (bool, string) {
			return HasTargetCredentials(account)
		},
	}, nil
}
