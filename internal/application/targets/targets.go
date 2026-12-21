// Package targets resolves configured, discovered, and CLI-filtered sync/doctor
// provider targets in deterministic order without performing I/O.
package targets

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

// ErrInvalidAccountName indicates a provider account name contains disallowed characters.
var ErrInvalidAccountName = errors.New("invalid account name")

var validAccountNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// IsValidAccountName reports whether account is empty or consists solely of
// ASCII letters, digits, dashes, and underscores (safe for single-segment filenames).
func IsValidAccountName(account string) bool {
	if account == "" {
		return true
	}
	return validAccountNamePattern.MatchString(account)
}

// ValidateAccountName checks that account is empty or consists solely of ASCII
// letters, digits, dashes, and underscores, returning an error wrapping
// ErrInvalidAccountName with a consistent provider-scoped message when invalid.
func ValidateAccountName(provider, account string) error {
	if IsValidAccountName(account) {
		return nil
	}
	if title := ProviderTitle(provider); title != "" {
		return fmt.Errorf("invalid %s account name %q: %w (use only letters, numbers, dashes, and underscores)", title, account, ErrInvalidAccountName)
	}
	return fmt.Errorf("%w %q: use only letters, numbers, dashes, and underscores", ErrInvalidAccountName, account)
}

const (
	ProviderCostco  = "costco"
	ProviderWalmart = "walmart"
	ProviderAmazon  = "amazon"
	ProviderTarget  = "target"
	// ProviderHomeDepot is the Home Depot provider (single login, cookie replay).
	ProviderHomeDepot = "homedepot"

	CoreStorage     = "storage"
	CoreMonarch     = "monarch"
	CoreCategorizer = "categorizer"

	DefaultLookbackDays = 14
)

// AllProviders defines the deterministic execution and display order for providers.
var AllProviders = []string{
	ProviderCostco,
	ProviderWalmart,
	ProviderAmazon,
	ProviderTarget,
	ProviderHomeDepot,
}

// AllCoreChecks defines the deterministic display order for core doctor checks.
var AllCoreChecks = []string{
	CoreStorage,
	CoreMonarch,
	CoreCategorizer,
}

// SkipReason explains why a provider or account was skipped.
type SkipReason string

const (
	SkipDisabled      SkipReason = "disabled in config"
	SkipNotConfigured SkipReason = "not configured"
	SkipExcluded      SkipReason = "excluded"
)

// Spec is a parsed filter entry from -providers or -exclude (e.g., "amazon" or "amazon:wife").
type Spec struct {
	Name       string
	Account    string
	HasAccount bool
}

// Filter controls inclusion and exclusion of core checks and provider/account targets.
type Filter struct {
	Include []Spec
	Exclude []Spec
}

// IncludesCore reports whether a core check ("storage", "monarch", "categorizer")
// should run under this filter.
func (f Filter) IncludesCore(name string) bool {
	key := strings.ToLower(strings.TrimSpace(name))
	for _, ex := range f.Exclude {
		if ex.Name == key && !ex.HasAccount {
			return false
		}
	}
	if len(f.Include) == 0 {
		return true
	}
	for _, in := range f.Include {
		if in.Name == key && !in.HasAccount {
			return true
		}
	}
	return false
}

// HasProviderFilters reports whether any retail provider targets remain runnable
// or whether -providers selected exclusively core checks.
func (f Filter) IncludesAnyProvider() bool {
	if len(f.Include) == 0 {
		return true
	}
	for _, in := range f.Include {
		if isProvider(in.Name) {
			return true
		}
	}
	return false
}

// Discovery captures credential presence and saved multi-account names discovered
// on disk prior to pure target resolution.
type Discovery struct {
	CostcoAccounts        []string
	CostcoHasNamedDefault bool
	CostcoAccountHas      func(account string) (bool, string)
	HasWalmart            bool
	WalmartDetail         string
	AmazonAccounts        []string
	AmazonAccountHas      func(account string) (bool, string)
	TargetAccounts        []string
	TargetAccountHas      func(account string) (bool, string)
	HasHomeDepot          bool
	HomeDepotDetail       string
}

// HasCredentials reports whether local credentials were discovered for provider.
// For multi-account providers (Costco, Amazon, Target), each discovered account
// is validated via CostcoAccountHas / AmazonAccountHas / TargetAccountHas when
// present so empty or unreadable named credential files are not reported as
// configured.
func (d Discovery) HasCredentials(provider string) bool {
	switch config.NormalizeProviderKey(provider) {
	case ProviderCostco:
		for _, acct := range d.CostcoAccounts {
			if ok, _ := d.checkAccount(ProviderCostco, acct); ok {
				return true
			}
		}
		return false
	case ProviderWalmart:
		return d.HasWalmart
	case ProviderHomeDepot:
		return d.HasHomeDepot
	case ProviderAmazon:
		for _, acct := range d.AmazonAccounts {
			if ok, _ := d.checkAccount(ProviderAmazon, acct); ok {
				return true
			}
		}
		return false
	case ProviderTarget:
		for _, acct := range d.TargetAccounts {
			if ok, _ := d.checkAccount(ProviderTarget, acct); ok {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// Target represents one concrete provider (and optional account) to check or sync.
type Target struct {
	Provider           string
	Account            string
	DisplayName        string
	LookbackDays       int
	MaxOrders          int
	Explicit           bool
	Configured         bool
	DistinctLegacy     bool
	UnconfiguredDetail string
}

// DisplayAccount returns the human-facing account label ("default" when an
// unnamed default credential path is used for a multi-account provider, "" for
// single-account providers).
func (t Target) DisplayAccount() string {
	switch t.Provider {
	case ProviderCostco, ProviderAmazon, ProviderTarget:
		if t.Account == "" {
			return "default"
		}
		return t.Account
	default:
		return ""
	}
}

// OwnerAccount returns the account key used for household owner lookups and
// mappings. When a legacy unnamed account coexists with a distinct named
// "default" account (DistinctLegacy == true), it returns "" (the provider
// fallback key) so the legacy account stays separate from "default".
func (t Target) OwnerAccount() string {
	if t.DistinctLegacy {
		return ""
	}
	return t.DisplayAccount()
}

// SyncAccount returns the account identifier recorded in unmatched_orders and
// passed into sync options. Costco preserves raw "" for legacy ~/.costco/ so
// historical rows and coexisting named "default" accounts never collide.
func (t Target) SyncAccount() string {
	if t.Provider == ProviderCostco {
		return t.Account
	}
	return t.DisplayAccount()
}

// SkippedTarget represents a provider or account omitted from execution.
type SkippedTarget struct {
	Provider    string     `json:"provider"`
	Account     string     `json:"account,omitempty"`
	DisplayName string     `json:"display_name"`
	Reason      SkipReason `json:"reason"`
	Detail      string     `json:"detail,omitempty"`
}

// ParseSpecs parses a comma-separated list of target specs (such as "costco,amazon:wife").
// When allowCore is true, core doctor names ("storage", "monarch", "categorizer") are accepted.
func ParseSpecs(csv string, allowCore bool) ([]Spec, error) {
	if strings.TrimSpace(csv) == "" {
		return nil, nil
	}
	rawParts := strings.Split(csv, ",")
	specs := make([]Spec, 0, len(rawParts))
	for _, raw := range rawParts {
		token := strings.TrimSpace(raw)
		if token == "" {
			continue
		}
		spec, err := parseSpec(token, allowCore)
		if err != nil {
			return nil, err
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

// ParseSpecList parses a slice of individual target specs (such as JSON array
// entries ["costco", "amazon:wife"]), rejecting empty or comma-containing
// elements so malformed entries cannot silently widen a filter.
func ParseSpecList(entries []string, field string, allowCore bool) ([]Spec, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	specs := make([]Spec, 0, len(entries))
	for _, raw := range entries {
		token := strings.TrimSpace(raw)
		if token == "" {
			return nil, fmt.Errorf("%s filter contains an empty entry", field)
		}
		if strings.Contains(token, ",") {
			return nil, fmt.Errorf("invalid %s entry %q: specify one target per array element", field, raw)
		}
		spec, err := parseSpec(token, allowCore)
		if err != nil {
			return nil, err
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

// ParseSingleSpec validates and parses a single target spec (such as "costco"
// or "amazon:wife"), rejecting empty or comma-separated inputs.
func ParseSingleSpec(raw string, allowCore bool) (Spec, error) {
	token := strings.TrimSpace(raw)
	if token == "" || strings.Contains(token, ",") {
		return Spec{}, fmt.Errorf("expected a single target (e.g. costco, walmart, amazon:wife, target:default), got %q", raw)
	}
	return parseSpec(token, allowCore)
}

func parseSpec(token string, allowCore bool) (Spec, error) {
	namePart := token
	accountPart := ""
	hasAccount := false
	if idx := strings.IndexByte(token, ':'); idx >= 0 {
		namePart = strings.TrimSpace(token[:idx])
		accountPart = strings.TrimSpace(token[idx+1:])
		hasAccount = true
		if accountPart == "" {
			return Spec{}, fmt.Errorf("invalid target %q: account name after ':' cannot be empty", token)
		}
	}

	name := strings.ToLower(namePart)
	if allowCore && isCore(name) {
		if hasAccount {
			return Spec{}, fmt.Errorf("core check %q does not accept an account (%q)", name, token)
		}
		return Spec{Name: name}, nil
	}
	if !isProvider(name) {
		valid := strings.Join(AllProviders, ", ")
		if allowCore {
			valid = strings.Join(append(append([]string(nil), AllCoreChecks...), AllProviders...), ", ")
		}
		return Spec{}, fmt.Errorf("unknown target %q (valid: %s)", namePart, valid)
	}
	if hasAccount && !SupportsAccounts(name) {
		return Spec{}, fmt.Errorf("provider %q does not support named accounts (%q)", name, token)
	}
	if hasAccount {
		if err := ValidateAccountName(name, accountPart); err != nil {
			return Spec{}, fmt.Errorf("%w in %q", err, token)
		}
	}
	return Spec{
		Name:       name,
		Account:    accountPart,
		HasAccount: hasAccount,
	}, nil
}

// ParseFilter parses both -providers and -exclude CSV strings into a validated Filter.
func ParseFilter(includeCSV, excludeCSV string, allowCore bool) (Filter, error) {
	inc, err := ParseSpecs(includeCSV, allowCore)
	if err != nil {
		return Filter{}, err
	}
	exc, err := ParseSpecs(excludeCSV, allowCore)
	if err != nil {
		return Filter{}, err
	}
	return Filter{Include: inc, Exclude: exc}, nil
}

// ParseFilterList parses include and exclude target-spec slices into a validated Filter.
func ParseFilterList(include, exclude []string, allowCore bool) (Filter, error) {
	inc, err := ParseSpecList(include, "providers", allowCore)
	if err != nil {
		return Filter{}, err
	}
	exc, err := ParseSpecList(exclude, "exclude", allowCore)
	if err != nil {
		return Filter{}, err
	}
	return Filter{Include: inc, Exclude: exc}, nil
}

// Resolve computes the ordered list of runnable and skipped provider targets.
func Resolve(
	cfg *config.Config,
	disc Discovery,
	filter Filter,
	daysOverride *int,
	maxOverride *int,
) ([]Target, []SkippedTarget, error) {
	if cfg == nil {
		cfg = config.LoadFromEnv()
	}

	var runnable []Target
	var skipped []SkippedTarget

	for _, provider := range AllProviders {
		included, explicitProvider, explicitAccounts := filter.providerInclusion(provider)
		if !included {
			continue
		}
		if filter.excludesWholeProvider(provider) {
			if len(filter.Include) == 0 {
				skipped = append(skipped, SkippedTarget{
					Provider:    provider,
					DisplayName: ProviderTitle(provider),
					Reason:      SkipExcluded,
				})
			}
			continue
		}

		enabled := IsProviderEnabled(cfg, provider)
		if !enabled && !explicitProvider {
			skipped = append(skipped, SkippedTarget{
				Provider:    provider,
				DisplayName: ProviderTitle(provider),
				Reason:      SkipDisabled,
			})
			continue
		}

		lookbackDays, maxOrders := ResolveLimits(cfg, provider, daysOverride, maxOverride)

		switch provider {
		case ProviderCostco:
			accounts, accountsExplicit, err := resolveOptionalDefaultAccounts(
				cfg,
				ProviderCostco,
				cfg.Providers.Costco.Accounts,
				disc.CostcoAccounts,
				costcoAliasDiscovery(disc),
				false,
				explicitProvider,
				explicitAccounts,
			)
			if err != nil {
				return nil, nil, err
			}
			hasDuplicateDefault := containsString(accounts, "") && (containsString(accounts, "default") || disc.CostcoHasNamedDefault)
			runnable, skipped = appendMultiAccountTargets(runnable, skipped, disc, filter, multiAccountSpec{
				provider:            provider,
				accounts:            accounts,
				accountsExplicit:    accountsExplicit,
				emptyDetail:         "no saved Costco accounts in ~/.costco",
				hasDuplicateDefault: hasDuplicateDefault,
				legacyDisplayName:   "Costco (~/.costco)",
				markDistinctLegacy:  true,
				lookbackDays:        lookbackDays,
				maxOrders:           maxOrders,
			})

		case ProviderWalmart:
			detail := defaultDetail(disc.WalmartDetail, "~/.walmart-api/cookies.json not found")
			if !disc.HasWalmart && !explicitProvider {
				skipped = append(skipped, SkippedTarget{
					Provider:    provider,
					DisplayName: ProviderTitle(provider),
					Reason:      SkipNotConfigured,
					Detail:      detail,
				})
				continue
			}
			runnable = append(runnable, Target{
				Provider:           provider,
				DisplayName:        ProviderTitle(provider),
				LookbackDays:       lookbackDays,
				MaxOrders:          maxOrders,
				Explicit:           explicitProvider,
				Configured:         disc.HasWalmart,
				UnconfiguredDetail: detailIfFalse(disc.HasWalmart, detail),
			})

		case ProviderHomeDepot:
			detail := defaultDetail(disc.HomeDepotDetail, "~/.homedepot-api/cookies.json not found")
			if !disc.HasHomeDepot && !explicitProvider {
				skipped = append(skipped, SkippedTarget{
					Provider:    provider,
					DisplayName: ProviderTitle(provider),
					Reason:      SkipNotConfigured,
					Detail:      detail,
				})
				continue
			}
			runnable = append(runnable, Target{
				Provider:           provider,
				DisplayName:        ProviderTitle(provider),
				LookbackDays:       lookbackDays,
				MaxOrders:          maxOrders,
				Explicit:           explicitProvider,
				Configured:         disc.HasHomeDepot,
				UnconfiguredDetail: detailIfFalse(disc.HasHomeDepot, detail),
			})

		case ProviderAmazon:
			accounts, accountsExplicit, err := resolveOptionalDefaultAccounts(
				cfg,
				ProviderAmazon,
				cfg.Providers.Amazon.Accounts,
				disc.AmazonAccounts,
				disc.AmazonAccounts,
				strings.TrimSpace(cfg.Providers.Amazon.CookieFile) != "",
				explicitProvider,
				explicitAccounts,
			)
			if err != nil {
				return nil, nil, err
			}
			hasDuplicateDefault := strings.TrimSpace(cfg.Providers.Amazon.CookieFile) == "" &&
				containsString(accounts, "") && containsString(accounts, "default")
			runnable, skipped = appendMultiAccountTargets(runnable, skipped, disc, filter, multiAccountSpec{
				provider:            provider,
				accounts:            accounts,
				accountsExplicit:    accountsExplicit,
				emptyDetail:         "no saved Amazon accounts in ~/.amazon-go",
				hasDuplicateDefault: hasDuplicateDefault,
				legacyDisplayName:   "Amazon (cookies.json)",
				lookbackDays:        lookbackDays,
				maxOrders:           maxOrders,
			})

		case ProviderTarget:
			accounts, accountsExplicit, err := resolveTargetAccounts(cfg, disc, explicitProvider, explicitAccounts)
			if err != nil {
				return nil, nil, err
			}
			runnable, skipped = appendMultiAccountTargets(runnable, skipped, disc, filter, multiAccountSpec{
				provider:         provider,
				accounts:         accounts,
				accountsExplicit: accountsExplicit,
				emptyDetail:      "no saved Target sessions in ~/.itemize/target",
				lookbackDays:     lookbackDays,
				maxOrders:        maxOrders,
			})
		}
	}

	return runnable, skipped, nil
}

type multiAccountSpec struct {
	provider            string
	accounts            []string
	accountsExplicit    bool
	emptyDetail         string
	hasDuplicateDefault bool
	legacyDisplayName   string
	markDistinctLegacy  bool
	lookbackDays        int
	maxOrders           int
}

func appendMultiAccountTargets(
	runnable []Target,
	skipped []SkippedTarget,
	disc Discovery,
	filter Filter,
	spec multiAccountSpec,
) ([]Target, []SkippedTarget) {
	if len(spec.accounts) == 0 {
		return runnable, append(skipped, SkippedTarget{
			Provider:    spec.provider,
			DisplayName: ProviderTitle(spec.provider),
			Reason:      SkipNotConfigured,
			Detail:      spec.emptyDetail,
		})
	}
	for _, acct := range spec.accounts {
		displayName := FormatDisplayName(spec.provider, acct)
		if acct == "" && spec.hasDuplicateDefault && spec.legacyDisplayName != "" {
			displayName = spec.legacyDisplayName
		}
		if filter.excludesAccount(spec.provider, acct, spec.hasDuplicateDefault) {
			if len(filter.Include) == 0 {
				skipped = append(skipped, SkippedTarget{
					Provider:    spec.provider,
					Account:     acct,
					DisplayName: displayName,
					Reason:      SkipExcluded,
				})
			}
			continue
		}
		hasCreds, detail := disc.checkAccount(spec.provider, acct)
		runnable = append(runnable, Target{
			Provider:           spec.provider,
			Account:            acct,
			DisplayName:        displayName,
			LookbackDays:       spec.lookbackDays,
			MaxOrders:          spec.maxOrders,
			Explicit:           spec.accountsExplicit,
			Configured:         hasCreds,
			DistinctLegacy:     spec.markDistinctLegacy && acct == "" && spec.hasDuplicateDefault,
			UnconfiguredDetail: detailIfFalse(hasCreds, detail),
		})
	}
	return runnable, skipped
}

// ResolveSingleTarget resolves one single-provider invocation (CLI provider sync
// or POST /api/sync) using the same default-account fallback, Costco "default"
// aliasing, and DistinctLegacy rules as Resolve.
func ResolveSingleTarget(cfg *config.Config, disc Discovery, provider, rawAccount string) (Target, error) {
	p := config.NormalizeProviderKey(provider)
	acct := strings.TrimSpace(rawAccount)
	if acct != "" && !SupportsAccounts(p) {
		return Target{}, fmt.Errorf("provider %q does not support named accounts", p)
	}
	if SupportsAccounts(p) {
		acct = config.ResolveDefaultAccount(cfg, p, acct)
		if err := ValidateAccountName(p, acct); err != nil {
			return Target{}, err
		}
	}
	distinctLegacy := false
	if p == ProviderCostco {
		acct = NormalizeDefaultAccountAlias(acct, costcoAliasDiscovery(disc))
		distinctLegacy = acct == "" && (disc.CostcoHasNamedDefault || containsString(disc.CostcoAccounts, "default"))
	}
	displayName := FormatDisplayName(p, acct)
	if distinctLegacy {
		displayName = "Costco (~/.costco)"
	}
	lookbackDays, maxOrders := ResolveLimits(cfg, p, nil, nil)
	return Target{
		Provider:       p,
		Account:        acct,
		DisplayName:    displayName,
		LookbackDays:   lookbackDays,
		MaxOrders:      maxOrders,
		Explicit:       true,
		DistinctLegacy: distinctLegacy,
	}, nil
}

// NormalizeDefaultAccountAlias maps "default" to "" (legacy unnamed account)
// only when "default" is not present in discovered and "" is.
func NormalizeDefaultAccountAlias(acct string, discovered []string) string {
	if acct == "default" && !containsString(discovered, "default") && containsString(discovered, "") {
		return ""
	}
	return acct
}

func costcoAliasDiscovery(disc Discovery) []string {
	if disc.CostcoHasNamedDefault && !containsString(disc.CostcoAccounts, "default") {
		out := make([]string, 0, len(disc.CostcoAccounts)+1)
		out = append(out, disc.CostcoAccounts...)
		return append(out, "default")
	}
	return disc.CostcoAccounts
}

func costcoDefaultDisplayPath(account string) string {
	acct := strings.TrimSpace(account)
	if acct == "" {
		return "~/.costco/tokens.json"
	}
	return fmt.Sprintf("~/.costco/accounts/%s/tokens.json", acct)
}

func resolveOptionalDefaultAccounts(
	cfg *config.Config,
	provider string,
	configuredAccounts []string,
	discovered []string,
	aliasDiscovered []string,
	hasCustomCookieFile bool,
	explicitProvider bool,
	explicitAccounts []string,
) ([]string, bool, error) {
	if len(explicitAccounts) > 0 {
		return normalizeDefaultAliasList(explicitAccounts, aliasDiscovered), true, nil
	}
	if cfgAccounts := cleanNonEmptyList(configuredAccounts); len(cfgAccounts) > 0 {
		if err := validateConfiguredAccounts(provider, cfgAccounts); err != nil {
			return nil, false, err
		}
		return normalizeDefaultAliasList(cfgAccounts, aliasDiscovered), true, nil
	}
	if acct := config.ResolveDefaultAccount(cfg, provider, ""); acct != "" {
		if err := validateConfiguredAccounts(provider, []string{acct}); err != nil {
			return nil, false, err
		}
		return []string{NormalizeDefaultAccountAlias(acct, aliasDiscovered)}, true, nil
	}
	if hasCustomCookieFile {
		return []string{""}, true, nil
	}
	if len(discovered) > 0 {
		return dedupeStrings(discovered), explicitProvider, nil
	}
	if explicitProvider {
		return []string{""}, true, nil
	}
	return nil, false, nil
}

func normalizeDefaultAliasList(accounts, discovered []string) []string {
	resolved := make([]string, 0, len(accounts))
	for _, acct := range accounts {
		resolved = appendUnique(resolved, NormalizeDefaultAccountAlias(acct, discovered))
	}
	return resolved
}

func validateConfiguredAccounts(provider string, accounts []string) error {
	for _, acct := range accounts {
		if err := ValidateAccountName(provider, acct); err != nil {
			return fmt.Errorf("%w (in config)", err)
		}
	}
	return nil
}

func resolveTargetAccounts(cfg *config.Config, disc Discovery, explicitProvider bool, explicitAccounts []string) ([]string, bool, error) {
	if len(explicitAccounts) > 0 {
		return dedupeStrings(explicitAccounts), true, nil
	}
	if cfgAccounts := cleanNonEmptyList(cfg.Providers.Target.Accounts); len(cfgAccounts) > 0 {
		if err := validateConfiguredAccounts(ProviderTarget, cfgAccounts); err != nil {
			return nil, false, err
		}
		return cfgAccounts, true, nil
	}
	if acct := config.ConfiguredAccountName(cfg, ProviderTarget); acct != "" {
		if err := validateConfiguredAccounts(ProviderTarget, []string{acct}); err != nil {
			return nil, false, err
		}
		return []string{acct}, true, nil
	}
	if len(disc.TargetAccounts) > 0 {
		return dedupeStrings(disc.TargetAccounts), explicitProvider, nil
	}
	if explicitProvider {
		return []string{config.ResolveDefaultAccount(cfg, ProviderTarget, "")}, true, nil
	}
	return nil, false, nil
}

func (d Discovery) checkAccount(provider, account string) (bool, string) {
	switch provider {
	case ProviderCostco:
		return checkMultiAccount(account, d.CostcoAccounts, d.CostcoAccountHas, costcoDefaultDisplayPath)
	case ProviderAmazon:
		return checkMultiAccount(account, d.AmazonAccounts, d.AmazonAccountHas, amazonCookieDisplayPath)
	case ProviderTarget:
		return checkMultiAccount(account, d.TargetAccounts, d.TargetAccountHas, func(a string) string {
			if a == "" {
				a = "default"
			}
			return fmt.Sprintf("~/.itemize/target/session-%s.json", a)
		})
	default:
		return false, ""
	}
}

func checkMultiAccount(account string, discovered []string, accountHas func(string) (bool, string), displayPath func(string) string) (bool, string) {
	if accountHas != nil {
		return accountHas(account)
	}
	if containsString(discovered, account) {
		return true, ""
	}
	return false, displayPath(account) + " not found"
}

func amazonCookieDisplayPath(account string) string {
	if account == "" {
		return "~/.amazon-go/cookies.json"
	}
	return fmt.Sprintf("~/.amazon-go/cookies-%s.json", account)
}

func (f Filter) providerInclusion(provider string) (included bool, explicitProvider bool, explicitAccounts []string) {
	if len(f.Include) == 0 {
		return true, false, nil
	}
	wholeProvider := false
	for _, in := range f.Include {
		if in.Name != provider {
			continue
		}
		included = true
		explicitProvider = true
		if in.HasAccount {
			explicitAccounts = appendUnique(explicitAccounts, in.Account)
		} else {
			wholeProvider = true
		}
	}
	if wholeProvider {
		// e.g. `-providers amazon,amazon:wife` includes all discovered/configured Amazon accounts.
		explicitAccounts = nil
	}
	return included, explicitProvider, explicitAccounts
}

func (f Filter) excludesWholeProvider(provider string) bool {
	for _, ex := range f.Exclude {
		if ex.Name == provider && !ex.HasAccount {
			return true
		}
	}
	return false
}

func (f Filter) excludesAccount(provider, account string, hasDuplicateDefault bool) bool {
	for _, ex := range f.Exclude {
		if ex.Name != provider {
			continue
		}
		if !ex.HasAccount {
			return true
		}
		if ex.Account == account {
			return true
		}
		if !hasDuplicateDefault && (provider == ProviderAmazon || provider == ProviderCostco) && account == "" && ex.Account == "default" {
			return true
		}
	}
	return false
}

// SupportsAccounts reports whether provider supports multiple named accounts.
func SupportsAccounts(provider string) bool {
	switch config.NormalizeProviderKey(provider) {
	case ProviderCostco, ProviderAmazon, ProviderTarget:
		return true
	default:
		return false
	}
}

// TargetKey formats a canonical target identifier ("provider" or "provider:account").
func TargetKey(provider, account string) string {
	if account == "" {
		return provider
	}
	return provider + ":" + account
}

// FixCookieFile returns the configured cookie-file override relevant to a
// provider's setup/fix command (Home Depot has its own cookie_file; Amazon uses its own).
func FixCookieFile(cfg *config.Config, provider string) string {
	if cfg == nil {
		return ""
	}
	if config.NormalizeProviderKey(provider) == ProviderHomeDepot {
		return cfg.Providers.HomeDepot.CookieFile
	}
	return cfg.Providers.Amazon.CookieFile
}

// IsProviderEnabled reports whether provider is enabled in cfg.
func IsProviderEnabled(cfg *config.Config, provider string) bool {
	if cfg == nil {
		return false
	}
	switch config.NormalizeProviderKey(provider) {
	case ProviderCostco:
		return cfg.Providers.Costco.IsEnabled()
	case ProviderWalmart:
		return cfg.Providers.Walmart.IsEnabled()
	case ProviderAmazon:
		return cfg.Providers.Amazon.IsEnabled()
	case ProviderTarget:
		return cfg.Providers.Target.IsEnabled()
	case ProviderHomeDepot:
		return cfg.Providers.HomeDepot.IsEnabled()
	default:
		return false
	}
}

// ResolveLimits returns the effective lookback days and max orders for provider.
func ResolveLimits(cfg *config.Config, provider string, daysOverride, maxOverride *int) (int, int) {
	var days, maxOrders int
	if cfg != nil {
		switch config.NormalizeProviderKey(provider) {
		case ProviderCostco:
			days = cfg.Providers.Costco.LookbackDays
			maxOrders = cfg.Providers.Costco.MaxOrders
		case ProviderWalmart:
			days = cfg.Providers.Walmart.LookbackDays
			maxOrders = cfg.Providers.Walmart.MaxOrders
		case ProviderAmazon:
			days = cfg.Providers.Amazon.LookbackDays
			maxOrders = cfg.Providers.Amazon.MaxOrders
		case ProviderTarget:
			days = cfg.Providers.Target.LookbackDays
			maxOrders = cfg.Providers.Target.MaxOrders
		case ProviderHomeDepot:
			days = cfg.Providers.HomeDepot.LookbackDays
			maxOrders = cfg.Providers.HomeDepot.MaxOrders
		}
	}
	if days <= 0 {
		days = DefaultLookbackDays
	}
	if daysOverride != nil {
		days = *daysOverride
	}
	if maxOverride != nil {
		maxOrders = *maxOverride
	}
	return days, maxOrders
}

// ProviderTitle returns the capitalized display name of a provider.
func ProviderTitle(provider string) string {
	switch config.NormalizeProviderKey(provider) {
	case ProviderCostco:
		return "Costco"
	case ProviderWalmart:
		return "Walmart"
	case ProviderAmazon:
		return "Amazon"
	case ProviderTarget:
		return "Target"
	case ProviderHomeDepot:
		return "Home Depot"
	default:
		return provider
	}
}

// FormatDisplayName formats a provider + optional account for human tables and headers
// (e.g., "Costco (default)", "Amazon (personal)", "Target (default)").
func FormatDisplayName(provider, account string) string {
	title := ProviderTitle(provider)
	switch provider {
	case ProviderCostco, ProviderAmazon, ProviderTarget:
		acct := account
		if acct == "" {
			acct = "default"
		}
		return fmt.Sprintf("%s (%s)", title, acct)
	default:
		return title
	}
}

// FixCommand returns an actionable CLI command or instruction to fix auth/setup
// for a given provider and account.
func FixCommand(provider, account, cookieFile string) string {
	switch config.NormalizeProviderKey(provider) {
	case ProviderAmazon:
		if cookieFile != "" && account == "" {
			return fmt.Sprintf("itemize amazon setup -account default -cookie-file %q", cookieFile)
		}
		if account != "" {
			return fmt.Sprintf("itemize amazon setup -account %s", account)
		}
		return "itemize amazon setup -account <name> (or remove stale ~/.amazon-go/cookies.json)"
	case ProviderTarget:
		acct := account
		if acct == "" {
			acct = "default"
		}
		return fmt.Sprintf("itemize target set-session -account %s", acct)
	case ProviderCostco:
		if account != "" {
			return fmt.Sprintf("itemize connect costco -account %s", account)
		}
		return "itemize connect costco"
	case ProviderWalmart:
		return "itemize connect walmart"
	case ProviderHomeDepot:
		if cookieFile != "" {
			return "re-export Home Depot browser cookies to the configured cookie_file (see docs/homedepot-specifics.md)"
		}
		return "export Home Depot browser cookies to ~/.homedepot-api/cookies.json (see docs/homedepot-specifics.md)"
	default:
		return ""
	}
}

func isProvider(name string) bool {
	for _, p := range AllProviders {
		if p == name {
			return true
		}
	}
	return false
}

func isCore(name string) bool {
	for _, c := range AllCoreChecks {
		if c == name {
			return true
		}
	}
	return false
}

func cleanNonEmptyList(items []string) []string {
	var out []string
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed != "" {
			out = appendUnique(out, trimmed)
		}
	}
	return out
}

func dedupeStrings(items []string) []string {
	var out []string
	for _, item := range items {
		out = appendUnique(out, item)
	}
	return out
}

func appendUnique(slice []string, val string) []string {
	for _, existing := range slice {
		if existing == val {
			return slice
		}
	}
	return append(slice, val)
}

func containsString(slice []string, val string) bool {
	for _, existing := range slice {
		if existing == val {
			return true
		}
	}
	return false
}

func defaultDetail(detail, fallback string) string {
	if strings.TrimSpace(detail) != "" {
		return detail
	}
	return fallback
}

func detailIfFalse(ok bool, detail string) string {
	if ok {
		return ""
	}
	return detail
}
