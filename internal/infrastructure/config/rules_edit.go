package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"gopkg.in/yaml.v3"
)

var (
	// ErrInvalidRuleInput indicates malformed or unsupported rule fields supplied
	// by a caller (such as env-var placeholder syntax or invalid match spec).
	ErrInvalidRuleInput = errors.New("invalid categorization rule")
	// ErrDuplicateRule indicates a categorization rule with the same normalized
	// (match_type, pattern, provider) already exists in config.yaml.
	ErrDuplicateRule = errors.New("categorization rule already exists")
	// ErrInvalidRuleConfig indicates the target config.yaml file could not be
	// parsed, has a non-mapping/non-sequence categorizer.rules structure, or
	// contains invalid categorization rules.
	ErrInvalidRuleConfig = errors.New("invalid config.yaml categorization rules")
)

// ResolveRulesConfigPath returns the config file path to edit when persisting
// categorization rules. When cfg was loaded from a file (./config.yaml or
// ~/.itemize/config.yaml), that exact path is returned; env-only startups
// target DefaultConfigPath() (~/.itemize/config.yaml) and never create
// ./config.yaml in an arbitrary working directory. If cfg recorded a startup
// LoadError without a retained ConfigPath, persistence is rejected so a failed
// config load is never silently treated as an env-only startup.
func ResolveRulesConfigPath(cfg *Config) (string, error) {
	if cfg != nil {
		if strings.TrimSpace(cfg.ConfigPath) != "" {
			return filepath.Clean(cfg.ConfigPath), nil
		}
		if cfg.LoadError != nil {
			return "", fmt.Errorf("%w: startup config.yaml failed to load", ErrInvalidRuleConfig)
		}
	}
	return DefaultConfigPath()
}

// CompileCategorizerRules validates and compiles config-level categorization rules.
func CompileCategorizerRules(cfgRules []CategorizationRule) ([]categorizer.Rule, error) {
	if len(cfgRules) == 0 {
		return nil, nil
	}
	specs := make([]categorizer.RuleSpec, len(cfgRules))
	for i, r := range cfgRules {
		specs[i] = categorizer.RuleSpec{
			Exact:    r.Exact,
			Contains: r.Contains,
			Regex:    r.Regex,
			Provider: r.Provider,
			Category: r.Category,
		}
	}
	return categorizer.CompileRules(specs)
}

// NormalizeRuleKey returns the normalized case-insensitive (matchType, pattern,
// provider) identity for a categorization rule, or empty matchType if the rule
// does not specify a single valid match field.
func NormalizeRuleKey(r CategorizationRule) (matchType, pattern, provider string) {
	exact := strings.TrimSpace(r.Exact)
	contains := strings.TrimSpace(r.Contains)
	regexPattern := strings.TrimSpace(r.Regex)

	count := 0
	if exact != "" {
		count++
		matchType = "exact"
		pattern = strings.ToLower(exact)
	}
	if contains != "" {
		count++
		matchType = "contains"
		pattern = strings.ToLower(contains)
	}
	if regexPattern != "" {
		count++
		matchType = "regex"
		pattern = regexPattern
	}
	if count != 1 {
		return "", "", ""
	}
	return matchType, pattern, strings.ToLower(strings.TrimSpace(r.Provider))
}

// AppendRuleInFile atomically appends rule to categorizer.rules in path under
// an advisory file lock, preserving YAML comments and ${ENV} placeholders by
// mutating the raw yaml.Node AST. Before replacing the file, it validates the
// encoded YAML through env-expanded decoding and CompileCategorizerRules.
// Returns the full decoded Categorizer.Rules slice on success.
func AppendRuleInFile(path string, rule CategorizationRule) ([]CategorizationRule, error) {
	cleanPath, err := validateEditableConfigPath(path)
	if err != nil {
		return nil, err
	}
	if info, statErr := os.Stat(cleanPath); statErr == nil && info.IsDir() {
		return nil, fmt.Errorf("config path must be a file")
	}

	cleanRule := CategorizationRule{
		Exact:    strings.TrimSpace(rule.Exact),
		Contains: strings.TrimSpace(rule.Contains),
		Regex:    strings.TrimSpace(rule.Regex),
		Provider: strings.ToLower(strings.TrimSpace(rule.Provider)),
		Category: strings.TrimSpace(rule.Category),
	}
	if ContainsEnvPlaceholder(cleanRule.Exact) ||
		ContainsEnvPlaceholder(cleanRule.Contains) ||
		ContainsEnvPlaceholder(cleanRule.Regex) ||
		ContainsEnvPlaceholder(cleanRule.Provider) ||
		ContainsEnvPlaceholder(cleanRule.Category) {
		return nil, fmt.Errorf("%w: rule fields must not contain environment variable placeholders ($VAR or ${VAR})", ErrInvalidRuleInput)
	}
	if _, err := CompileCategorizerRules([]CategorizationRule{cleanRule}); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRuleInput, err)
	}

	unlock, err := procguard.LockPath(cleanPath, nil)
	if err != nil {
		return nil, err
	}
	defer unlock()

	perm := os.FileMode(0600)
	var doc yaml.Node
	var existingRules []CategorizationRule

	info, statErr := os.Stat(cleanPath)
	if statErr == nil {
		if info.IsDir() {
			return nil, fmt.Errorf("config path must be a file")
		}
		perm = info.Mode().Perm()
		if perm == 0 {
			perm = 0600
		}
		data, readErr := os.ReadFile(cleanPath)
		if readErr != nil {
			return nil, fmt.Errorf("read config.yaml: %w", readErr)
		}
		if len(bytes.TrimSpace(data)) > 0 {
			if err := yaml.Unmarshal(data, &doc); err != nil {
				return nil, fmt.Errorf("%w: failed to parse config.yaml: %v", ErrInvalidRuleConfig, err)
			}
			if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
				rootNode := doc.Content[0]
				if rootNode.Kind != yaml.MappingNode && (rootNode.Kind != yaml.ScalarNode || rootNode.Tag != "!!null") {
					return nil, fmt.Errorf("%w: root YAML document must be a mapping", ErrInvalidRuleConfig)
				}
			}
			existing, decErr := decodeConfigBytes(data)
			if decErr != nil {
				return nil, fmt.Errorf("%w: %v", ErrInvalidRuleConfig, decErr)
			}
			existingRules = existing.Categorizer.Rules
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("stat config.yaml: %w", statErr)
	}

	// Validate existing rules and editable YAML structure before duplicate checks
	// so invalid external edits return ErrInvalidRuleConfig and never refresh a
	// valid live snapshot with broken rules.
	if _, err := CompileCategorizerRules(existingRules); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRuleConfig, err)
	}

	root := ensureDocumentMapping(&doc)
	if !hasMappingKey(root, "categorizer") && hasMergeKey(root) {
		return nil, fmt.Errorf("%w: cannot edit config.yaml that populates root keys via YAML merge key (<<)", ErrInvalidRuleConfig)
	}
	catMap, err := ensureMappingChild(root, "categorizer")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRuleConfig, err)
	}
	if !hasMappingKey(catMap, "rules") && hasMergeKey(catMap) {
		return nil, fmt.Errorf("%w: cannot edit config.yaml that populates categorizer keys via YAML merge key (<<)", ErrInvalidRuleConfig)
	}
	rulesSeq, err := ensureSequenceChild(catMap, "rules")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRuleConfig, err)
	}

	wantType, wantPattern, wantProvider := NormalizeRuleKey(cleanRule)
	for _, ex := range existingRules {
		exType, exPattern, exProvider := NormalizeRuleKey(ex)
		if exType != "" && exType == wantType && exPattern == wantPattern && exProvider == wantProvider {
			// Return the validated on-disk rules alongside ErrDuplicateRule so
			// in-memory services can refresh after valid external config.yaml edits.
			return existingRules, fmt.Errorf("%w: %s rule for %q already exists", ErrDuplicateRule, wantType, ruleDisplayPattern(cleanRule))
		}
	}

	rulesSeq.Content = append(rulesSeq.Content, buildRuleYAMLNode(cleanRule))

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, fmt.Errorf("encode config.yaml: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("finalize config.yaml: %w", err)
	}

	// Validate the encoded YAML through the same env-expanding decoder and rule
	// compiler used at runtime before atomically replacing the file on disk.
	decoded, err := decodeConfigBytes(buf.Bytes())
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRuleConfig, err)
	}
	if len(decoded.Categorizer.Rules) != len(existingRules)+1 {
		return nil, fmt.Errorf("%w: encoded categorizer.rules count changed unexpectedly", ErrInvalidRuleConfig)
	}
	if _, err := CompileCategorizerRules(decoded.Categorizer.Rules); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRuleConfig, err)
	}

	if err := writeFileAtomic(cleanPath, buf.Bytes(), perm); err != nil {
		return nil, err
	}
	return decoded.Categorizer.Rules, nil
}

func hasMappingKey(m *yaml.Node, key string) bool {
	if m == nil || m.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return true
		}
	}
	return false
}

func hasMergeKey(m *yaml.Node) bool {
	if m == nil || m.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		k := m.Content[i]
		if k.Tag == "!!merge" || k.Value == "<<" {
			return true
		}
	}
	return false
}

func decodeConfigBytes(data []byte) (*Config, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return &Config{}, nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse config.yaml: %w", err)
	}
	expandYAMLNodeEnv(&doc)

	var cfg Config
	if err := doc.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("decode config.yaml: %w", err)
	}
	return &cfg, nil
}

func ensureSequenceChild(m *yaml.Node, key string) (*yaml.Node, error) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			val := m.Content[i+1]
			if val.Kind == yaml.SequenceNode {
				if val.Style == yaml.FlowStyle && len(val.Content) == 0 {
					val.Style = 0
				}
				return val, nil
			}
			if val.Kind == yaml.ScalarNode && val.Tag == "!!null" {
				val.Kind = yaml.SequenceNode
				val.Tag = "!!seq"
				val.Value = ""
				val.Style = 0
				return val, nil
			}
			return nil, fmt.Errorf("YAML key %q is not a list", key)
		}
	}
	keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	valNode := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	m.Content = append(m.Content, keyNode, valNode)
	return valNode, nil
}

func buildRuleYAMLNode(r CategorizationRule) *yaml.Node {
	node := &yaml.Node{
		Kind: yaml.MappingNode,
		Tag:  "!!map",
	}
	switch {
	case r.Exact != "":
		node.Content = append(node.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "exact"},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: r.Exact},
		)
	case r.Contains != "":
		node.Content = append(node.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "contains"},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: r.Contains},
		)
	case r.Regex != "":
		node.Content = append(node.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "regex"},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: r.Regex},
		)
	}
	if r.Provider != "" {
		node.Content = append(node.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "provider"},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: r.Provider},
		)
	}
	node.Content = append(node.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "category"},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: r.Category},
	)
	return node
}

func ruleDisplayPattern(r CategorizationRule) string {
	switch {
	case r.Exact != "":
		return r.Exact
	case r.Contains != "":
		return r.Contains
	default:
		return r.Regex
	}
}
