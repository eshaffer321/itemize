// Package rules provides a thread-safe live categorization-rules service backed
// by immutable *config.Config snapshots and comment-preserving YAML writes.
package rules

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/clients/httpsec"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

// Match type labels returned by List and Accept.
const (
	MatchTypeExact    = "exact"
	MatchTypeContains = "contains"
	MatchTypeRegex    = "regex"
)

var (
	// ErrInvalidRule indicates malformed or unsupported rule input from a caller.
	ErrInvalidRule = config.ErrInvalidRuleInput
	// ErrDuplicateRule indicates an active rule with the same normalized
	// (match_type, pattern, provider) already exists.
	ErrDuplicateRule = config.ErrDuplicateRule
	// ErrInvalidConfig indicates the target config.yaml file could not be parsed
	// or has an invalid categorizer.rules structure.
	ErrInvalidConfig = config.ErrInvalidRuleConfig
)

// RuleItem describes one configured categorization rule in 1-based evaluation order.
type RuleItem struct {
	Index     int
	MatchType string
	Pattern   string
	Provider  string
	Category  string
}

// Counts summarizes configured categorization rules by match type.
type Counts struct {
	Total    int
	Exact    int
	Contains int
	Regex    int
}

// ListResult is the snapshot returned by Service.List.
type ListResult struct {
	Rules  []RuleItem
	Counts Counts
	Valid  bool
	Error  string
}

// AcceptInput describes a deterministic exact/contains rule accepted from UI or API.
type AcceptInput struct {
	Exact    string
	Contains string
	Provider string
	Category string
}

// AcceptResult describes the newly persisted rule and updated counts.
type AcceptResult struct {
	Rule   RuleItem
	Counts Counts
}

// Service manages live categorization rules backed by an immutable
// *config.Config snapshot and atomic yaml.Node writes to config.yaml.
// Blocking file-lock waits occur under writeMu so concurrent readers under mu
// never stall on disk lock contention.
type Service struct {
	mu         sync.RWMutex
	writeMu    sync.Mutex
	base       *config.Config
	configPath string
	effective  *config.Config
}

// NewService constructs a thread-safe rules Service from baseCfg and optional
// explicit configPath. When configPath is empty, it resolves via
// config.ResolveRulesConfigPath(baseCfg) (loaded file path or
// ~/.itemize/config.yaml for env-only setups).
func NewService(baseCfg *config.Config, configPath string) (*Service, error) {
	base := baseCfg.Clone()
	targetPath := strings.TrimSpace(configPath)
	if targetPath == "" {
		resolved, err := config.ResolveRulesConfigPath(base)
		if err != nil {
			return nil, err
		}
		targetPath = resolved
	} else {
		targetPath = filepath.Clean(targetPath)
	}
	return &Service{
		base:       base,
		configPath: targetPath,
		effective:  base,
	}, nil
}

func (s *Service) effectiveSnapshot() *config.Config {
	s.mu.RLock()
	eff := s.effective
	s.mu.RUnlock()
	return eff
}

// EffectiveConfig returns the current immutable *config.Config snapshot with
// live Categorizer.Rules under RLock.
func (s *Service) EffectiveConfig() *config.Config {
	if s == nil {
		return nil
	}
	return s.effectiveSnapshot()
}

// ApplyToConfig returns an isolated copy of cfg with Categorizer.Rules replaced
// by this service's current immutable rule snapshot.
func (s *Service) ApplyToConfig(cfg *config.Config) *config.Config {
	if s == nil {
		return cfg
	}
	eff := s.effectiveSnapshot()
	if cfg == nil {
		return eff
	}
	return cfg.WithCategorizerRules(eff.Categorizer.Rules)
}

// List returns the active categorization rules in evaluation order, rule counts
// by match type, and whether the active rules compile cleanly. Invalid user
// config syntax returns Valid=false with a sanitized Error instead of failing.
func (s *Service) List() ListResult {
	eff := s.effectiveSnapshot()
	items, counts := projectRules(eff.Categorizer.Rules)

	res := ListResult{
		Rules:  items,
		Counts: counts,
		Valid:  true,
	}
	if eff.LoadError != nil {
		res.Valid = false
		res.Error = sanitizeStartupLoadError(eff.LoadError)
		return res
	}
	if _, err := clients.CompileCategorizerRules(eff.Categorizer.Rules); err != nil {
		res.Valid = false
		res.Error = httpsec.SanitizeDiagnosticText(err.Error())
	}
	return res
}

// Accept validates an exact/contains rule, appends it atomically to config.yaml
// under writeMu + advisory file lock, and publishes an updated immutable
// *config.Config snapshot immediately.
func (s *Service) Accept(in AcceptInput) (AcceptResult, error) {
	if httpsec.HasControlChars(in.Exact) ||
		httpsec.HasControlChars(in.Contains) ||
		httpsec.HasControlChars(in.Provider) ||
		httpsec.HasControlChars(in.Category) {
		return AcceptResult{}, fmt.Errorf("%w: rule fields must not contain control or newline characters", ErrInvalidRule)
	}
	if config.ContainsEnvPlaceholder(in.Exact) ||
		config.ContainsEnvPlaceholder(in.Contains) ||
		config.ContainsEnvPlaceholder(in.Provider) ||
		config.ContainsEnvPlaceholder(in.Category) {
		return AcceptResult{}, fmt.Errorf("%w: rule fields must not contain environment variable placeholders ($VAR or ${VAR})", ErrInvalidRule)
	}

	exact := strings.TrimSpace(in.Exact)
	contains := strings.TrimSpace(in.Contains)
	provider := strings.ToLower(strings.TrimSpace(in.Provider))
	category := strings.TrimSpace(in.Category)

	switch {
	case exact == "" && contains == "":
		return AcceptResult{}, fmt.Errorf("%w: must specify either exact or contains", ErrInvalidRule)
	case exact != "" && contains != "":
		return AcceptResult{}, fmt.Errorf("%w: specify only one of exact or contains", ErrInvalidRule)
	case category == "":
		return AcceptResult{}, fmt.Errorf("%w: category is required", ErrInvalidRule)
	}
	if provider != "" && !slices.Contains(targets.AllProviders, provider) {
		return AcceptResult{}, fmt.Errorf(
			"%w: unknown provider %q (valid: %s)",
			ErrInvalidRule,
			strings.TrimSpace(in.Provider),
			strings.Join(targets.AllProviders, ", "),
		)
	}

	if _, err := categorizer.CompileRules([]categorizer.RuleSpec{{
		Exact:    exact,
		Contains: contains,
		Provider: provider,
		Category: category,
	}}); err != nil {
		return AcceptResult{}, fmt.Errorf("%w: %w", ErrInvalidRule, err)
	}

	newRule := config.CategorizationRule{
		Exact:    exact,
		Contains: contains,
		Provider: provider,
		Category: category,
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	updatedRules, err := config.AppendRuleInFile(s.configPath, newRule)
	if err != nil {
		if errors.Is(err, ErrDuplicateRule) && len(updatedRules) > 0 {
			// Refresh in-memory snapshot so external config.yaml edits become
			// visible immediately when callers refresh after a 409 Conflict.
			next := s.base.WithCategorizerRules(updatedRules)
			next.LoadError = nil
			s.mu.Lock()
			s.effective = next
			s.mu.Unlock()
		}
		return AcceptResult{}, err
	}

	next := s.base.WithCategorizerRules(updatedRules)
	next.LoadError = nil
	s.mu.Lock()
	s.effective = next
	s.mu.Unlock()

	items, counts := projectRules(updatedRules)
	return AcceptResult{
		Rule:   items[len(items)-1],
		Counts: counts,
	}, nil
}

func projectRules(cfgRules []config.CategorizationRule) ([]RuleItem, Counts) {
	items := make([]RuleItem, 0, len(cfgRules))
	counts := Counts{Total: len(cfgRules)}

	for i, r := range cfgRules {
		matchType, pattern := classifyRule(r)
		switch matchType {
		case MatchTypeExact:
			counts.Exact++
		case MatchTypeContains:
			counts.Contains++
		case MatchTypeRegex:
			counts.Regex++
		}
		items = append(items, RuleItem{
			Index:     i + 1,
			MatchType: matchType,
			Pattern:   pattern,
			Provider:  strings.ToLower(strings.TrimSpace(r.Provider)),
			Category:  strings.TrimSpace(r.Category),
		})
	}
	return items, counts
}

func sanitizeStartupLoadError(err error) string {
	if err == nil {
		return ""
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && pathErr.Err != nil {
		return fmt.Sprintf("failed to load config.yaml: %s", httpsec.SanitizeDiagnosticText(pathErr.Err.Error()))
	}
	if inner := errors.Unwrap(err); inner != nil {
		return fmt.Sprintf("failed to parse config.yaml: %s", httpsec.SanitizeDiagnosticText(inner.Error()))
	}
	return "failed to load config.yaml"
}

func classifyRule(r config.CategorizationRule) (matchType, pattern string) {
	exact := strings.TrimSpace(r.Exact)
	contains := strings.TrimSpace(r.Contains)
	regexPattern := strings.TrimSpace(r.Regex)

	count := 0
	if exact != "" {
		count++
		matchType = MatchTypeExact
		pattern = exact
	}
	if contains != "" {
		count++
		matchType = MatchTypeContains
		pattern = contains
	}
	if regexPattern != "" {
		count++
		matchType = MatchTypeRegex
		pattern = regexPattern
	}
	if count != 1 {
		return "", ""
	}
	return matchType, pattern
}
