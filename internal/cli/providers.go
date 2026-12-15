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

// NewCostcoProvider creates a new Costco provider with a CLI-scoped logger.
func NewCostcoProvider(cfg *config.Config, verbose bool) (providers.OrderProvider, error) {
	base := logging.NewLoggerWithOptions(logging.CLIOptions(cfg.Observability.Logging, verbose))
	return NewCostcoProviderWithLogger(cfg, base)
}

// NewCostcoProviderWithLogger creates a Costco provider deriving its logger from base.
func NewCostcoProviderWithLogger(cfg *config.Config, base *slog.Logger) (providers.OrderProvider, error) {
	if st := inspectCostcoTokenPath(); st.broken {
		return nil, st.err
	}
	if st := inspectCostcoConfigPath(); st.broken {
		return nil, st.err
	}
	savedConfig, err := InspectCostcoConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to load Costco config: %w", err)
	}
	tokens, err := InspectCostcoTokens()
	if err != nil {
		return nil, fmt.Errorf("failed to load Costco tokens: %w", err)
	}

	var email, warehouse string
	if savedConfig != nil {
		email = strings.TrimSpace(savedConfig.Email)
		warehouse = strings.TrimSpace(savedConfig.WarehouseNumber)
	}
	if cfg != nil {
		if email == "" {
			email = strings.TrimSpace(cfg.GetAPIKey(cfg.Providers.Costco.Email, "COSTCO_EMAIL"))
		}
		if warehouse == "" {
			warehouse = strings.TrimSpace(cfg.GetAPIKey(cfg.Providers.Costco.WarehouseNumber, "COSTCO_WAREHOUSE"))
		}
	}

	hasSavedTokens := tokens != nil && (tokens.IDToken != "" || tokens.RefreshToken != "")
	if email == "" && !hasSavedTokens {
		return nil, fmt.Errorf("costco: %w (~/.costco/tokens.json not found; run 'itemize connect costco')", ErrProviderNotConfigured)
	}

	tokenPath, err := connectadapter.DefaultCostcoTokenPath()
	if err != nil {
		return nil, err
	}

	costcoLogger := logging.WithSystem(base, "costco")
	costcoConfig := costcogo.Config{
		Email:           email,
		WarehouseNumber: warehouse,
		Logger:          costcoLogger,
	}

	return costco.NewProviderFromTokenFile(costcoConfig, tokenPath, costcoLogger), nil
}

// NewWalmartProvider creates a new Walmart provider with a CLI-scoped logger.
func NewWalmartProvider(cfg *config.Config, verbose bool) (providers.OrderProvider, error) {
	base := logging.NewLoggerWithOptions(logging.CLIOptions(cfg.Observability.Logging, verbose))
	return NewWalmartProviderWithLogger(cfg, base)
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

// NewAmazonProvider creates a new Amazon provider with a CLI-scoped logger.
// account, if non-empty, overrides cfg.Providers.Amazon.AccountName (and thus
// AMAZON_ACCOUNT_NAME) — it's the value of the -account flag.
func NewAmazonProvider(cfg *config.Config, verbose bool, account string) (*amazonprovider.Provider, error) {
	base := logging.NewLoggerWithOptions(logging.CLIOptions(cfg.Observability.Logging, verbose))
	return NewAmazonProviderWithLogger(cfg, base, account)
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

type costcoFilePathState struct {
	broken bool
	empty  bool
	detail string
	fix    string
	err    error
}

func inspectCostcoPath(
	pathFn func() (string, error),
	inspectFn func(string) (os.FileInfo, error),
	errNotFound, errEmpty, errSymlink, errNonReg, errTooLarge error,
) costcoFilePathState {
	path, err := pathFn()
	if err != nil {
		return costcoFilePathState{}
	}
	display := httpsec.ShortenHomePath(path)
	if _, err := inspectFn(path); err != nil {
		switch {
		case errors.Is(err, errNotFound):
			return costcoFilePathState{}
		case errors.Is(err, errEmpty):
			return costcoFilePathState{
				empty:  true,
				detail: fmt.Sprintf("%s is empty", display),
				fix:    targets.FixCommand(targets.ProviderCostco, "", ""),
			}
		case errors.Is(err, errSymlink):
			return costcoFilePathState{
				broken: true,
				detail: fmt.Sprintf("%s is a symlink", display),
				fix:    costcoFixHintForError(display, err),
				err:    err,
			}
		case errors.Is(err, errNonReg):
			return costcoFilePathState{
				broken: true,
				detail: fmt.Sprintf("%s is not a regular file", display),
				fix:    costcoFixHintForError(display, err),
				err:    err,
			}
		case errors.Is(err, errTooLarge):
			return costcoFilePathState{
				broken: true,
				detail: fmt.Sprintf("%s exceeds maximum size", display),
				fix:    costcoFixHintForError(display, err),
				err:    err,
			}
		default:
			return costcoFilePathState{
				broken: true,
				detail: fmt.Sprintf("%s unreadable: %v", display, err),
				fix:    costcoFixHintForError(display, err),
				err:    err,
			}
		}
	}
	return costcoFilePathState{}
}

func inspectCostcoTokenPath() costcoFilePathState {
	return inspectCostcoPath(
		connectadapter.DefaultCostcoTokenPath,
		connectadapter.InspectCostcoTokenFile,
		connectadapter.ErrCostcoTokenNotFound,
		connectadapter.ErrCostcoTokenEmpty,
		connectadapter.ErrCostcoTokenSymlink,
		connectadapter.ErrCostcoTokenNonRegular,
		connectadapter.ErrCostcoTokenTooLarge,
	)
}

func inspectCostcoConfigPath() costcoFilePathState {
	return inspectCostcoPath(
		connectadapter.DefaultCostcoConfigPath,
		connectadapter.InspectCostcoConfigFile,
		connectadapter.ErrCostcoConfigNotFound,
		connectadapter.ErrCostcoConfigEmpty,
		connectadapter.ErrCostcoConfigSymlink,
		connectadapter.ErrCostcoConfigNonRegular,
		connectadapter.ErrCostcoConfigTooLarge,
	)
}

// HasCostcoCredentials reports whether Costco credentials or saved tokens exist,
// along with a diagnostic detail string when unconfigured. Broken token/config
// paths (symlinks, non-regular entries, >4 MiB files) intentionally return true
// so doctor and sync fail loudly with actionable remediation.
func HasCostcoCredentials(cfg *config.Config) (bool, string) {
	tokState := inspectCostcoTokenPath()
	if tokState.broken {
		return true, tokState.detail
	}
	if cfgState := inspectCostcoConfigPath(); cfgState.broken {
		return true, cfgState.detail
	}
	savedConfig, err := InspectCostcoConfig()
	if err != nil {
		return true, fmt.Sprintf("invalid Costco config: %v", err)
	}
	tokens, err := InspectCostcoTokens()
	if err != nil {
		return true, fmt.Sprintf("invalid Costco tokens: %v", err)
	}

	if tokens != nil && (tokens.IDToken != "" || tokens.RefreshToken != "") {
		return true, "~/.costco/tokens.json"
	}
	if savedConfig != nil && strings.TrimSpace(savedConfig.Email) != "" {
		return true, "~/.costco/config.json"
	}
	if cfg != nil && strings.TrimSpace(cfg.GetAPIKey(cfg.Providers.Costco.Email, "COSTCO_EMAIL")) != "" {
		return true, "COSTCO_EMAIL"
	}
	if tokState.empty {
		return false, tokState.detail
	}
	return false, "~/.costco/tokens.json not found"
}

// InspectCostcoConfig loads saved Costco configuration from disk without
// following symlinks or reading unbounded files.
func InspectCostcoConfig() (*costcogo.StoredConfig, error) {
	path, err := connectadapter.DefaultCostcoConfigPath()
	if err != nil {
		return nil, err
	}
	return connectadapter.LoadCostcoConfig(path)
}

// InspectCostcoTokens loads saved Costco tokens from disk without refreshing
// them, following symlinks, or reading unbounded files.
func InspectCostcoTokens() (*costcogo.StoredTokens, error) {
	path, err := connectadapter.DefaultCostcoTokenPath()
	if err != nil {
		return nil, err
	}
	return connectadapter.LoadCostcoTokens(path)
}

type walmartCredentialState struct {
	valid      bool
	configured bool
	detail     string
	fix        string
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

func snapshotFileFixHint(provider, display string, err, errSymlink, errNonReg, errTooLarge error) string {
	fixCmd := targets.FixCommand(provider, "", "")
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
		display,
		err,
		connectadapter.ErrWalmartCookieSymlink,
		connectadapter.ErrWalmartCookieNonRegular,
		connectadapter.ErrWalmartCookieTooLarge,
	)
}

func costcoFixHintForError(display string, err error) string {
	switch {
	case errors.Is(err, connectadapter.ErrCostcoConfigSymlink),
		errors.Is(err, connectadapter.ErrCostcoConfigNonRegular):
		return fmt.Sprintf("remove or move %s aside, then run '%s'", display, targets.FixCommand(targets.ProviderCostco, "", ""))
	case errors.Is(err, connectadapter.ErrCostcoConfigTooLarge):
		return fmt.Sprintf("remove %s, then run '%s'", display, targets.FixCommand(targets.ProviderCostco, "", ""))
	}
	return snapshotFileFixHint(
		targets.ProviderCostco,
		display,
		err,
		connectadapter.ErrCostcoTokenSymlink,
		connectadapter.ErrCostcoTokenNonRegular,
		connectadapter.ErrCostcoTokenTooLarge,
	)
}

func providerFixHintForError(provider, account, cookieFile string, err error) string {
	switch targets.NormalizeProviderKey(provider) {
	case targets.ProviderWalmart:
		display := "~/.walmart-api/cookies.json"
		if p, pathErr := connectadapter.DefaultWalmartCookiePath(); pathErr == nil {
			display = httpsec.ShortenHomePath(p)
		}
		return walmartFixHintForError(display, err)
	case targets.ProviderCostco:
		if errors.Is(err, connectadapter.ErrCostcoConfigSymlink) ||
			errors.Is(err, connectadapter.ErrCostcoConfigNonRegular) ||
			errors.Is(err, connectadapter.ErrCostcoConfigTooLarge) {
			display := "~/.costco/config.json"
			if p, pathErr := connectadapter.DefaultCostcoConfigPath(); pathErr == nil {
				display = httpsec.ShortenHomePath(p)
			}
			return costcoFixHintForError(display, err)
		}
		display := "~/.costco/tokens.json"
		if p, pathErr := connectadapter.DefaultCostcoTokenPath(); pathErr == nil {
			display = httpsec.ShortenHomePath(p)
		}
		return costcoFixHintForError(display, err)
	default:
		return targets.FixCommand(provider, account, cookieFile)
	}
}

func inspectWalmartCredentials() walmartCredentialState {
	cookiePath, err := connectadapter.DefaultWalmartCookiePath()
	if err != nil {
		return walmartCredentialState{
			detail: err.Error(),
			fix:    targets.FixCommand(targets.ProviderWalmart, "", ""),
		}
	}
	display := httpsec.ShortenHomePath(cookiePath)
	if _, err := connectadapter.InspectWalmartCookieFile(cookiePath); err != nil {
		hint := walmartFixHintForError(display, err)
		switch {
		case errors.Is(err, connectadapter.ErrWalmartCookieNotFound):
			return walmartCredentialState{detail: fmt.Sprintf("%s not found", display), fix: hint}
		case errors.Is(err, connectadapter.ErrWalmartCookieEmpty):
			return walmartCredentialState{detail: fmt.Sprintf("%s is empty", display), fix: hint}
		case errors.Is(err, connectadapter.ErrWalmartCookieSymlink):
			return walmartCredentialState{configured: true, detail: fmt.Sprintf("%s is a symlink", display), fix: hint}
		case errors.Is(err, connectadapter.ErrWalmartCookieNonRegular):
			return walmartCredentialState{configured: true, detail: fmt.Sprintf("%s is not a regular file", display), fix: hint}
		case errors.Is(err, connectadapter.ErrWalmartCookieTooLarge):
			return walmartCredentialState{configured: true, detail: fmt.Sprintf("%s exceeds maximum size", display), fix: hint}
		default:
			return walmartCredentialState{configured: true, detail: fmt.Sprintf("%s unreadable: %v", display, err), fix: hint}
		}
	}
	return walmartCredentialState{valid: true, configured: true, detail: display}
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
	hasCostco, costcoDetail := HasCostcoCredentials(cfg)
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
		HasCostco:       hasCostco,
		CostcoDetail:    costcoDetail,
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
