package cli

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	amazongo "github.com/eshaffer321/amazon-go"
	costcogo "github.com/eshaffer321/costco-go/pkg/costco"
	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/adapters/providers/costco"
	homedepotprovider "github.com/eshaffer321/itemize/internal/adapters/providers/homedepot"
	"github.com/eshaffer321/itemize/internal/adapters/providers/walmart"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/logging"
	walmartclient "github.com/eshaffer321/walmart-client-go/v2"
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
	savedConfig, err := costcogo.LoadConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to load Costco config: %w", err)
	}
	tokens, err := costcogo.LoadTokens()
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
	if savedConfig == nil && email == "" && !hasSavedTokens {
		return nil, fmt.Errorf("costco: %w (~/.costco/config.json and ~/.costco/tokens.json not found)", ErrProviderNotConfigured)
	}

	costcoLogger := logging.WithSystem(base, "costco")

	costcoConfig := costcogo.Config{
		Email:           email,
		WarehouseNumber: warehouse,
		Logger:          costcoLogger,
	}

	costcoClient := costcogo.NewClient(costcoConfig)
	return costco.NewProvider(costcoClient, costcoLogger), nil
}

// NewWalmartProvider creates a new Walmart provider with a CLI-scoped logger.
func NewWalmartProvider(cfg *config.Config, verbose bool) (providers.OrderProvider, error) {
	base := logging.NewLoggerWithOptions(logging.CLIOptions(cfg.Observability.Logging, verbose))
	return NewWalmartProviderWithLogger(cfg, base)
}

// NewWalmartProviderWithLogger creates a Walmart provider deriving its logger from base.
func NewWalmartProviderWithLogger(_ *config.Config, base *slog.Logger) (providers.OrderProvider, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get home directory: %w", err)
	}

	walmartLogger := logging.WithSystem(base, "walmart")

	walmartConfig := walmartclient.ClientConfig{
		RateLimit:       2 * time.Second,  // General rate limit for orders
		LedgerRateLimit: 30 * time.Second, // Stricter limit for ledger API (v1.0.6)
		MaxRetries:      3,                // Auto-retry on 429 with exponential backoff (v1.0.6)
		AutoSave:        true,
		CookieDir:       filepath.Join(homeDir, ".walmart-api"),
		CookieFile:      filepath.Join(homeDir, ".walmart-api", "cookies.json"),
		Logger:          walmartLogger,
	}

	walmartClient, err := walmartclient.NewWalmartClient(walmartConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create Walmart client: %w", err)
	}

	return walmart.NewProvider(walmartClient, walmartLogger), nil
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
	profile := ""
	if cfg != nil {
		profile = cfg.Providers.Amazon.AccountName
	}
	if account != "" {
		profile = account
	}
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
	if account == "" && cfg != nil && strings.TrimSpace(cfg.Providers.Amazon.CookieFile) != "" {
		expanded, err := connectadapter.ExpandUserPath(strings.TrimSpace(cfg.Providers.Amazon.CookieFile))
		if err != nil {
			return nil, fmt.Errorf("failed to expand Amazon cookie file path: %w", err)
		}
		cookieFile = expanded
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
	if cfg != nil {
		return cfg.Providers.Amazon.AccountName, nil
	}
	return "", nil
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
func ListAmazonAccounts(cfg *config.Config) ([]string, error) {
	cookieDir, err := resolveAmazonCookieDir()
	if err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(cookieDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read Amazon cookie directory: %w", err)
	}

	var accounts []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, "cookies-") && strings.HasSuffix(name, ".json") {
			account := strings.TrimSuffix(strings.TrimPrefix(name, "cookies-"), ".json")
			if account != "" && targets.IsValidAccountName(account) {
				accounts = append(accounts, account)
			}
		}
	}
	sort.Strings(accounts)
	return accounts, nil
}

func resolveAmazonCookieDir() (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get home directory: %w", err)
	}
	return filepath.Join(homeDir, ".amazon-go"), nil
}

// ListAllAmazonAccounts returns all discovered Amazon accounts on disk:
// "" if the default ~/.amazon-go/cookies.json (or configured CookieFile) exists
// and is non-empty, plus sorted named accounts from cookies-<account>.json.
func ListAllAmazonAccounts(cfg *config.Config) ([]string, error) {
	named, err := ListAmazonAccounts(cfg)
	if err != nil {
		return nil, err
	}

	var accounts []string
	if cfg != nil && strings.TrimSpace(cfg.Providers.Amazon.CookieFile) != "" {
		expanded, expErr := connectadapter.ExpandUserPath(strings.TrimSpace(cfg.Providers.Amazon.CookieFile))
		if expErr != nil {
			return nil, fmt.Errorf("failed to expand Amazon cookie file path: %w", expErr)
		}
		if ok, _ := checkNonEmptyCredentialFile(expanded); ok {
			accounts = append(accounts, "")
		}
	} else if defaultPath, err := amazongo.DefaultCookiePath(); err == nil {
		if ok, _ := checkNonEmptyCredentialFile(defaultPath); ok {
			accounts = append(accounts, "")
		}
	}

	accounts = append(accounts, named...)
	return accounts, nil
}

// HasCostcoCredentials reports whether Costco credentials or saved tokens exist,
// along with a diagnostic detail string when unconfigured.
func HasCostcoCredentials(cfg *config.Config) (bool, string) {
	savedConfig, err := costcogo.LoadConfig()
	if err != nil {
		return true, fmt.Sprintf("invalid Costco config: %v", err)
	}
	tokens, err := costcogo.LoadTokens()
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
	return false, "~/.costco/tokens.json not found"
}

// InspectCostcoConfig loads saved Costco configuration from disk without modifying it.
func InspectCostcoConfig() (*costcogo.StoredConfig, error) {
	return costcogo.LoadConfig()
}

// InspectCostcoTokens loads saved Costco tokens from disk without refreshing them.
func InspectCostcoTokens() (*costcogo.StoredTokens, error) {
	return costcogo.LoadTokens()
}

// HasWalmartCredentials reports whether ~/.walmart-api/cookies.json exists and is non-empty.
func HasWalmartCredentials() (bool, string) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return false, fmt.Sprintf("failed to get home directory: %v", err)
	}
	cookiePath := filepath.Join(homeDir, ".walmart-api", "cookies.json")
	return checkNonEmptyCredentialFile(cookiePath)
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
	if !targets.IsValidAccountName(account) {
		return "", fmt.Errorf("invalid Amazon account name %q: use only letters, numbers, dashes, and underscores", account)
	}
	if cfg != nil && strings.TrimSpace(cfg.Providers.Amazon.CookieFile) != "" && account == "" {
		expanded, err := connectadapter.ExpandUserPath(strings.TrimSpace(cfg.Providers.Amazon.CookieFile))
		if err != nil {
			return "", fmt.Errorf("failed to expand Amazon cookie file path: %w", err)
		}
		return expanded, nil
	}
	if account != "" {
		return amazongo.CookiePathForAccount(account)
	}
	return amazongo.DefaultCookiePath()
}

func checkNonEmptyCredentialFile(path string) (bool, string) {
	display := shortenHomePath(path)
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

func shortenHomePath(path string) string {
	homeDir, err := os.UserHomeDir()
	if err != nil || homeDir == "" {
		return path
	}
	if path == homeDir {
		return "~"
	}
	prefix := homeDir + string(filepath.Separator)
	if strings.HasPrefix(path, prefix) {
		return "~" + string(filepath.Separator) + strings.TrimPrefix(path, prefix)
	}
	return path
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

// providerCookieFile returns the configured cookie file for provider's fix
// hints: Home Depot has its own cookie_file; every other hint uses Amazon's.
func providerCookieFile(cfg *config.Config, provider string) string {
	if cfg == nil {
		return ""
	}
	if provider == targets.ProviderHomeDepot {
		return cfg.Providers.HomeDepot.CookieFile
	}
	return cfg.Providers.Amazon.CookieFile
}
