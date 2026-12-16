package owners

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// MappingStatus constants describe the resolution state of a configured owner.
const (
	StatusUnset   = "unset"
	StatusOK      = "ok"
	StatusInvalid = "invalid"
)

// TargetSpec identifies a normalized provider or provider:account owner target.
type TargetSpec struct {
	Provider    string
	Account     string
	Target      string
	DisplayName string
}

// TargetMapping describes one target's effective configured owner and (when
// resolved against a Monarch household) its validation status.
type TargetMapping struct {
	Provider        string
	Account         string
	Target          string
	DisplayName     string
	ConfiguredOwner string
	ResolvedLabel   string
	ResolvedUserID  string
	IsShared        bool
	Status          string
	Error           string
}

// SetResult describes a persisted owner assignment in owners.yaml.
type SetResult struct {
	Target          string
	Provider        string
	Account         string
	ConfiguredOwner string
	ResolvedLabel   string
	ResolvedUserID  string
	IsShared        bool
}

// ClearResult describes clearing a target from owners.yaml, including any
// effective fallback owner still provided by base config.yaml.
type ClearResult struct {
	Target         string
	Provider       string
	Account        string
	Cleared        bool
	EffectiveOwner string
}

// Service manages household owner mappings backed by an immutable base
// config.yaml snapshot and a mutable owners.yaml overlay. All reads and writes
// are safe for concurrent use across HTTP handlers and running sync goroutines;
// base *config.Config maps are never mutated in place.
type Service struct {
	mu         sync.RWMutex
	base       *config.Config
	ownersPath string
	discover   func(*config.Config) (targets.Discovery, error)
	effective  *config.Config
}

// NewService constructs a thread-safe owners Service from baseCfg (snapshotting
// pre-overlay base owners so clearing owners.yaml reveals config.yaml
// fallbacks), overlays ownersPath if present on disk, and stores discover for
// listing retail targets.
func NewService(
	baseCfg *config.Config,
	ownersPath string,
	discover func(*config.Config) (targets.Discovery, error),
) (*Service, error) {
	base := baseCfg.CloneBaseOwners()
	eff, err := buildEffectiveConfig(base, ownersPath)
	if err != nil {
		return nil, err
	}
	return &Service{
		base:       base,
		ownersPath: ownersPath,
		discover:   discover,
		effective:  eff,
	}, nil
}

func buildEffectiveConfig(base *config.Config, ownersPath string) (*config.Config, error) {
	eff := base.CloneBaseOwners()
	if strings.TrimSpace(ownersPath) != "" {
		if err := config.MergeOwnersFromFile(eff, ownersPath); err != nil {
			return nil, err
		}
	}
	return eff, nil
}

// ParseTarget validates and normalizes a single owner target spec such as
// "costco", "walmart", "homedepot", "amazon:wife", "target:default", or the
// provider-level fallbacks "amazon" / "target".
func ParseTarget(specStr string) (TargetSpec, error) {
	if strings.Contains(specStr, ",") {
		return TargetSpec{}, fmt.Errorf("%w: expected a single target (e.g. costco, walmart, amazon:wife, target:default), got %q", ErrInvalidTarget, specStr)
	}
	specs, err := targets.ParseSpecs(specStr, false)
	if err != nil {
		return TargetSpec{}, fmt.Errorf("%w: %w", ErrInvalidTarget, err)
	}
	if len(specs) != 1 {
		return TargetSpec{}, fmt.Errorf("%w: expected a single target (e.g. costco, walmart, amazon:wife, target:default), got %q", ErrInvalidTarget, specStr)
	}
	spec := specs[0]
	account := ""
	key := spec.Name
	if spec.HasAccount {
		account = spec.Account
		key = spec.Name + ":" + spec.Account
	}
	return TargetSpec{
		Provider:    spec.Name,
		Account:     account,
		Target:      key,
		DisplayName: targetDisplayName(spec.Name, account),
	}, nil
}

func targetDisplayName(provider, account string) string {
	if account != "" {
		return targets.FormatDisplayName(provider, account)
	}
	title := targets.ProviderTitle(provider)
	if provider == targets.ProviderAmazon || provider == targets.ProviderTarget {
		return title + " (default fallback)"
	}
	return title
}

func (s *Service) effectiveSnapshot() *config.Config {
	s.mu.RLock()
	eff := s.effective
	s.mu.RUnlock()
	return eff
}

// EffectiveConfig returns the current immutable effective config snapshot
// (base config.yaml overlaid with owners.yaml) under RLock so read-only
// consumers such as GET /api/doctor reflect live /api/owners mutations.
func (s *Service) EffectiveConfig() *config.Config {
	if s == nil {
		return nil
	}
	return s.effectiveSnapshot()
}

// ResolveOwner resolves the effective configured household owner for a provider
// and optional account under RLock without mutating any shared *config.Config.
func (s *Service) ResolveOwner(provider, account string) string {
	if s == nil {
		return ""
	}
	return s.effectiveSnapshot().ResolveOwner(provider, account)
}

// LookupTarget validates targetSpec and returns its current effective mapping
// (without resolving against a live Monarch household).
func (s *Service) LookupTarget(targetSpec string) (TargetMapping, error) {
	spec, err := ParseTarget(targetSpec)
	if err != nil {
		return TargetMapping{}, err
	}
	eff := s.effectiveSnapshot()
	configured := effectiveTargetOwner(eff, spec)
	status := StatusUnset
	if configured != "" {
		status = StatusOK
	}
	return TargetMapping{
		Provider:        spec.Provider,
		Account:         spec.Account,
		Target:          spec.Target,
		DisplayName:     spec.DisplayName,
		ConfiguredOwner: configured,
		Status:          status,
	}, nil
}

// Targets returns all discovered runnable targets plus any extra configured
// owner entries in deterministic order, without resolving against Monarch.
func (s *Service) Targets() ([]TargetMapping, error) {
	eff := s.effectiveSnapshot()
	var disc targets.Discovery
	if s.discover != nil {
		var err error
		disc, err = s.discover(eff)
		if err != nil {
			return nil, fmt.Errorf("discover providers: %w", err)
		}
	}
	runnable, _, err := targets.Resolve(eff, disc, targets.Filter{}, nil, nil)
	if err != nil {
		return nil, err
	}

	var rows []TargetMapping
	seen := make(map[string]bool)

	for _, t := range runnable {
		cfgAcct := config.ResolveDefaultAccount(eff, t.Provider, t.Account)
		if cfgAcct == "" {
			cfgAcct = t.DisplayAccount()
		}
		key := t.Provider
		if cfgAcct != "" {
			key = t.Provider + ":" + cfgAcct
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		rows = append(rows, TargetMapping{
			Provider:        t.Provider,
			Account:         cfgAcct,
			Target:          key,
			DisplayName:     targets.FormatDisplayName(t.Provider, cfgAcct),
			ConfiguredOwner: eff.ResolveOwner(t.Provider, cfgAcct),
			Status:          StatusUnset,
		})
	}

	var extraKeys []string
	extraByKey := make(map[string]TargetMapping)
	for _, entry := range eff.ConfiguredOwners() {
		key := entry.Provider
		if entry.Account != "" {
			key = entry.Provider + ":" + entry.Account
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		extraKeys = append(extraKeys, key)
		extraByKey[key] = TargetMapping{
			Provider:        entry.Provider,
			Account:         entry.Account,
			Target:          key,
			DisplayName:     targetDisplayName(entry.Provider, entry.Account),
			ConfiguredOwner: entry.Owner,
			Status:          StatusUnset,
		}
	}
	sort.Strings(extraKeys)
	for _, k := range extraKeys {
		rows = append(rows, extraByKey[k])
	}
	return rows, nil
}

// List collects all targets and resolves every configured owner against hh.
func (s *Service) List(hh *monarch.Household) ([]TargetMapping, error) {
	rows, err := s.Targets()
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].ConfiguredOwner == "" {
			rows[i].Status = StatusUnset
			continue
		}
		resolved, rErr := Resolve(rows[i].ConfiguredOwner, hh)
		if rErr != nil {
			rows[i].Status = StatusInvalid
			rows[i].Error = rErr.Error()
			continue
		}
		rows[i].Status = StatusOK
		rows[i].ResolvedLabel = resolved.Label
		rows[i].ResolvedUserID = resolved.UserID
		rows[i].IsShared = resolved.IsShared
	}
	return rows, nil
}

// Set validates targetSpec and ownerInput against hh (or "Shared" without a
// household lookup), persists the canonical config value to owners.yaml, and
// atomically refreshes the in-memory overlay under Lock.
func (s *Service) Set(targetSpec, ownerInput string, hh *monarch.Household) (SetResult, error) {
	return s.SetWithHousehold(context.Background(), targetSpec, ownerInput, func(context.Context) (*monarch.Household, error) {
		return hh, nil
	})
}

// SetWithHousehold validates targetSpec and ownerInput upfront, lazily invokes
// fetchHousehold only for non-"Shared" values, persists the canonical value to
// owners.yaml, and refreshes the in-memory overlay under Lock.
func (s *Service) SetWithHousehold(
	ctx context.Context,
	targetSpec, ownerInput string,
	fetchHousehold func(context.Context) (*monarch.Household, error),
) (SetResult, error) {
	spec, err := ParseTarget(targetSpec)
	if err != nil {
		return SetResult{}, err
	}
	trimmedOwner := strings.TrimSpace(ownerInput)
	if trimmedOwner == "" {
		return SetResult{}, ErrEmptyOwner
	}

	var hh *monarch.Household
	if !strings.EqualFold(trimmedOwner, SharedOwnerValue) && fetchHousehold != nil {
		hh, err = fetchHousehold(ctx)
		if err != nil {
			return SetResult{}, err
		}
	}

	resolved, err := Resolve(trimmedOwner, hh)
	if err != nil {
		return SetResult{}, err
	}
	canonical := CanonicalConfigValue(resolved, hh)

	if err := s.ApplyUpdates([]config.OwnerUpdate{{
		Provider: spec.Provider,
		Account:  spec.Account,
		Owner:    canonical,
	}}); err != nil {
		return SetResult{}, err
	}

	return SetResult{
		Target:          spec.Target,
		Provider:        spec.Provider,
		Account:         spec.Account,
		ConfiguredOwner: canonical,
		ResolvedLabel:   resolved.Label,
		ResolvedUserID:  resolved.UserID,
		IsShared:        resolved.IsShared,
	}, nil
}

// Clear removes targetSpec from owners.yaml and atomically refreshes the
// in-memory overlay under Lock, reporting any fallback owner still provided by
// base config.yaml.
func (s *Service) Clear(targetSpec string) (ClearResult, error) {
	spec, err := ParseTarget(targetSpec)
	if err != nil {
		return ClearResult{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.applyUpdatesLocked([]config.OwnerUpdate{{
		Provider: spec.Provider,
		Account:  spec.Account,
		Owner:    "",
	}}); err != nil {
		return ClearResult{}, err
	}

	return ClearResult{
		Target:         spec.Target,
		Provider:       spec.Provider,
		Account:        spec.Account,
		Cleared:        true,
		EffectiveOwner: effectiveTargetOwner(s.effective, spec),
	}, nil
}

// ApplyUpdates persists a batch of owner updates to owners.yaml and reloads the
// in-memory effective snapshot under Lock.
func (s *Service) ApplyUpdates(updates []config.OwnerUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applyUpdatesLocked(updates)
}

func (s *Service) applyUpdatesLocked(updates []config.OwnerUpdate) error {
	next, err := config.UpdateAndMergeOwnersInFile(s.base, s.ownersPath, updates)
	if err != nil {
		return err
	}
	s.effective = next
	return nil
}

func effectiveTargetOwner(cfg *config.Config, spec TargetSpec) string {
	if cfg == nil {
		return ""
	}
	if spec.Account == "" {
		switch spec.Provider {
		case targets.ProviderAmazon:
			return strings.TrimSpace(cfg.Providers.Amazon.Owner)
		case targets.ProviderTarget:
			return strings.TrimSpace(cfg.Providers.Target.Owner)
		}
	}
	return cfg.ResolveOwner(spec.Provider, spec.Account)
}
