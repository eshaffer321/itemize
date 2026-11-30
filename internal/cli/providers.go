package cli

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	costcogo "github.com/eshaffer321/costco-go/pkg/costco"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/adapters/providers/costco"
	"github.com/eshaffer321/itemize/internal/adapters/providers/walmart"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/logging"
	walmartclient "github.com/eshaffer321/walmart-client-go/v2"
)

// NewCostcoProvider creates a new Costco provider with a CLI-scoped logger.
func NewCostcoProvider(cfg *config.Config, verbose bool) (providers.OrderProvider, error) {
	base := logging.NewLoggerWithOptions(logging.CLIOptions(cfg.Observability.Logging, verbose))
	return NewCostcoProviderWithLogger(cfg, base)
}

// NewCostcoProviderWithLogger creates a Costco provider deriving its logger from base.
func NewCostcoProviderWithLogger(_ *config.Config, base *slog.Logger) (providers.OrderProvider, error) {
	// Load Costco config
	savedConfig, err := costcogo.LoadConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to load Costco config: %w", err)
	}

	costcoLogger := logging.WithSystem(base, "costco")

	costcoConfig := costcogo.Config{
		Email:           savedConfig.Email,
		WarehouseNumber: savedConfig.WarehouseNumber,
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

// NewAmazonProvider creates a new Amazon provider with a CLI-scoped logger.
// account, if non-empty, overrides cfg.Providers.Amazon.AccountName (and thus
// AMAZON_ACCOUNT_NAME) — it's the value of the -account flag.
func NewAmazonProvider(cfg *config.Config, verbose bool, account string) (*amazonprovider.Provider, error) {
	base := logging.NewLoggerWithOptions(logging.CLIOptions(cfg.Observability.Logging, verbose))
	return NewAmazonProviderWithLogger(cfg, base, account)
}

// NewAmazonProviderWithLogger creates an Amazon provider deriving its logger from base.
func NewAmazonProviderWithLogger(cfg *config.Config, base *slog.Logger, account string) (*amazonprovider.Provider, error) {
	amazonLogger := logging.WithSystem(base, "amazon")

	profile := cfg.Providers.Amazon.AccountName
	if account != "" {
		profile = account
	}

	// Build provider config
	providerCfg := &amazonprovider.ProviderConfig{
		Profile:    profile,
		CookieFile: cfg.Providers.Amazon.CookieFile,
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
			if account != "" {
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
