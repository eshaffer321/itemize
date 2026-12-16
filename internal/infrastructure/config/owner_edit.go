package config

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"gopkg.in/yaml.v3"
)

var ownerFileLocks sync.Map

func ownerFileMutex(cleanPath string) *sync.Mutex {
	if existing, ok := ownerFileLocks.Load(cleanPath); ok {
		return existing.(*sync.Mutex)
	}
	mu := &sync.Mutex{}
	actual, _ := ownerFileLocks.LoadOrStore(cleanPath, mu)
	return actual.(*sync.Mutex)
}

func lockOwnersFile(cleanPath string) (func(), error) {
	mu := ownerFileMutex(cleanPath)
	mu.Lock()

	lockPath := cleanPath + ".lock"
	dir := filepath.Dir(lockPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		mu.Unlock()
		return nil, fmt.Errorf("create config directory %s: %w", dir, err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		mu.Unlock()
		return nil, fmt.Errorf("open owners lock %s: %w", lockPath, err)
	}
	if err := procguard.LockFile(f); err != nil {
		_ = f.Close()
		mu.Unlock()
		return nil, fmt.Errorf("lock owners file %s: %w", lockPath, err)
	}
	return func() {
		_ = procguard.UnlockFile(f)
		_ = f.Close()
		mu.Unlock()
	}, nil
}

// OwnerUpdate represents a single owner assignment or removal in config.yaml.
// An empty Owner removes the corresponding mapping key.
type OwnerUpdate struct {
	Provider string
	Account  string
	Owner    string
}

func cloneConfig(c *Config) *Config {
	if c == nil {
		return &Config{}
	}
	cp := *c
	cp.baseOwners = nil
	cp.Providers.Amazon.Accounts = slices.Clone(c.Providers.Amazon.Accounts)
	cp.Providers.Target.Accounts = slices.Clone(c.Providers.Target.Accounts)
	cp.Providers.Amazon.AccountOwners = maps.Clone(c.Providers.Amazon.AccountOwners)
	cp.Providers.Target.AccountOwners = maps.Clone(c.Providers.Target.AccountOwners)
	return &cp
}

// CloneBaseOwners returns an isolated copy of c suitable for read-only target
// discovery and owners.yaml overlay merging. When c was loaded via LoadOrEnv,
// provider fields are restored to their pre-overlay config.yaml values so
// clearing an entry from owners.yaml exposes any base config.yaml fallback.
// Owner maps and account slices are deep-copied so callers never race with or
// mutate c.
func (c *Config) CloneBaseOwners() *Config {
	cp := cloneConfig(c)
	if c != nil && c.baseOwners != nil {
		cp.Providers = cloneConfig(c.baseOwners).Providers
	}
	return cp
}

// DefaultOwnersPath returns the path to the user's local owners mapping file
// (~/.itemize/owners.yaml by default, or ITEMIZE_OWNERS_FILE if set).
func DefaultOwnersPath() (string, error) {
	if override := strings.TrimSpace(os.Getenv("ITEMIZE_OWNERS_FILE")); override != "" {
		return filepath.Clean(override), nil
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home directory: %w", err)
	}
	return filepath.Join(homeDir, ".itemize", "owners.yaml"), nil
}

// MergeOwnersFromFile overlays provider and account owner mappings from path
// onto cfg. A missing file is treated as a no-op.
func MergeOwnersFromFile(cfg *Config, path string) error {
	if cfg == nil || strings.TrimSpace(path) == "" {
		return nil
	}
	cleanPath := filepath.Clean(path)
	data, err := os.ReadFile(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read owners file %s: %w", cleanPath, err)
	}
	overlay, err := parseOwnersOverlayBytes(cleanPath, data)
	if err != nil {
		return err
	}
	applyOwnersOverlay(cfg, overlay)
	return nil
}

func parseOwnersOverlayBytes(cleanPath string, data []byte) (*Config, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse owners file %s: %w", cleanPath, err)
	}
	expandYAMLNodeEnv(&doc)

	var overlay Config
	if err := doc.Decode(&overlay); err != nil {
		return nil, fmt.Errorf("decode owners file %s: %w", cleanPath, err)
	}
	return &overlay, nil
}

func applyOwnersOverlay(cfg, overlay *Config) {
	if cfg == nil || overlay == nil {
		return
	}
	if v := strings.TrimSpace(overlay.Providers.Walmart.Owner); v != "" {
		cfg.Providers.Walmart.Owner = v
	}
	if v := strings.TrimSpace(overlay.Providers.Costco.Owner); v != "" {
		cfg.Providers.Costco.Owner = v
	}
	if v := strings.TrimSpace(overlay.Providers.Amazon.Owner); v != "" {
		cfg.Providers.Amazon.Owner = v
	}
	if v := strings.TrimSpace(overlay.Providers.Target.Owner); v != "" {
		cfg.Providers.Target.Owner = v
	}
	if v := strings.TrimSpace(overlay.Providers.HomeDepot.Owner); v != "" {
		cfg.Providers.HomeDepot.Owner = v
	}
	cfg.Providers.Amazon.AccountOwners = mergeOwnerMap(cfg.Providers.Amazon.AccountOwners, overlay.Providers.Amazon.AccountOwners)
	cfg.Providers.Target.AccountOwners = mergeOwnerMap(cfg.Providers.Target.AccountOwners, overlay.Providers.Target.AccountOwners)
}

func mergeOwnerMap(dst, src map[string]string) map[string]string {
	if len(src) == 0 {
		return dst
	}
	for k, v := range src {
		trimmedVal := strings.TrimSpace(v)
		if trimmedVal == "" {
			continue
		}
		if dst == nil {
			dst = make(map[string]string, len(src))
		}
		dst[strings.TrimSpace(k)] = trimmedVal
	}
	return dst
}

// UpdateOwnersInFile updates provider and per-account Monarch owner mappings in
// a YAML config file while preserving existing comments, formatting, key order,
// and unexpanded ${ENV_VAR} placeholders. The edited YAML is validated against
// the env-expanding overlay decoder before atomically replacing path.
func UpdateOwnersInFile(path string, updates []OwnerUpdate) error {
	_, err := updateOwnersInFile(path, updates)
	return err
}

// UpdateAndMergeOwnersInFile atomically updates path under its advisory file
// lock, validates the edited YAML before renaming, and returns an isolated copy
// of base with the newly persisted overlay applied.
func UpdateAndMergeOwnersInFile(base *Config, path string, updates []OwnerUpdate) (*Config, error) {
	overlay, err := updateOwnersInFile(path, updates)
	if err != nil {
		return nil, err
	}
	next := base.CloneBaseOwners()
	if overlay != nil {
		applyOwnersOverlay(next, overlay)
	} else if strings.TrimSpace(path) != "" {
		if err := MergeOwnersFromFile(next, path); err != nil {
			return nil, err
		}
	}
	return next, nil
}

func updateOwnersInFile(path string, updates []OwnerUpdate) (*Config, error) {
	if len(updates) == 0 {
		return nil, nil
	}
	cleanPath, err := validateEditableConfigPath(path)
	if err != nil {
		return nil, err
	}
	if info, statErr := os.Stat(cleanPath); statErr == nil && info.IsDir() {
		return nil, fmt.Errorf("config path must be a file")
	}

	unlock, err := lockOwnersFile(cleanPath)
	if err != nil {
		return nil, err
	}
	defer unlock()

	perm := os.FileMode(0600)
	var doc yaml.Node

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
			return nil, fmt.Errorf("read config %s: %w", cleanPath, readErr)
		}
		if len(bytes.TrimSpace(data)) > 0 {
			if err := yaml.Unmarshal(data, &doc); err != nil {
				return nil, fmt.Errorf("parse config %s: %w", cleanPath, err)
			}
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("stat config %s: %w", cleanPath, statErr)
	}

	root := ensureDocumentMapping(&doc)
	for _, u := range updates {
		if err := applyOwnerUpdate(root, u); err != nil {
			return nil, err
		}
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, fmt.Errorf("encode config %s: %w", cleanPath, err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("finalize config %s: %w", cleanPath, err)
	}

	// Validate the edited document through the same env-expanding decoder used
	// on load before atomically replacing the file on disk.
	overlay, err := parseOwnersOverlayBytes(cleanPath, buf.Bytes())
	if err != nil {
		return nil, err
	}

	if err := writeFileAtomic(cleanPath, buf.Bytes(), perm); err != nil {
		return nil, err
	}
	return overlay, nil
}

func validateEditableConfigPath(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("config path cannot be empty")
	}
	cleanPath := filepath.Clean(path)
	ext := strings.ToLower(filepath.Ext(cleanPath))
	if ext != ".yaml" && ext != ".yml" {
		return "", fmt.Errorf("config path must point to a YAML file")
	}
	return cleanPath, nil
}

func ensureDocumentMapping(doc *yaml.Node) *yaml.Node {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		doc.Kind = yaml.DocumentNode
		doc.Content = []*yaml.Node{{
			Kind: yaml.MappingNode,
			Tag:  "!!map",
		}}
	}
	return doc.Content[0]
}

func applyOwnerUpdate(root *yaml.Node, u OwnerUpdate) error {
	prov := strings.ToLower(strings.TrimSpace(u.Provider))
	acct := strings.TrimSpace(u.Account)
	owner := strings.TrimSpace(u.Owner)

	switch prov {
	case "costco", "walmart", "homedepot":
		if acct != "" {
			return fmt.Errorf("provider %q does not support per-account owners (%q)", prov, acct)
		}
	case "amazon", "target":
	default:
		return fmt.Errorf("unknown provider %q", u.Provider)
	}

	providersMap, err := ensureMappingChild(root, "providers")
	if err != nil {
		return err
	}
	provMap, err := ensureMappingChild(providersMap, prov)
	if err != nil {
		return err
	}

	if prov == "costco" || prov == "walmart" || prov == "homedepot" || acct == "" {
		if owner == "" {
			deleteMappingKey(provMap, "owner")
		} else {
			setMappingScalar(provMap, "owner", owner)
		}
		return nil
	}

	if owner == "" {
		acctMap := findMappingChild(provMap, "account_owners")
		if acctMap == nil {
			return nil
		}
		deleteMappingKey(acctMap, acct)
		if len(acctMap.Content) == 0 {
			deleteMappingKey(provMap, "account_owners")
		}
		return nil
	}

	acctMap, err := ensureMappingChild(provMap, "account_owners")
	if err != nil {
		return err
	}
	setMappingScalar(acctMap, acct, owner)
	return nil
}

func findMappingChild(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			if m.Content[i+1].Kind == yaml.MappingNode {
				return m.Content[i+1]
			}
			return nil
		}
	}
	return nil
}

func ensureMappingChild(m *yaml.Node, key string) (*yaml.Node, error) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			val := m.Content[i+1]
			if val.Kind == yaml.MappingNode {
				return val, nil
			}
			if val.Kind == yaml.ScalarNode && val.Tag == "!!null" {
				val.Kind = yaml.MappingNode
				val.Tag = "!!map"
				val.Value = ""
				return val, nil
			}
			return nil, fmt.Errorf("YAML key %q is not a mapping", key)
		}
	}
	keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	valNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	m.Content = append(m.Content, keyNode, valNode)
	return valNode, nil
}

func setMappingScalar(m *yaml.Node, key, value string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1].Kind = yaml.ScalarNode
			m.Content[i+1].Tag = "!!str"
			m.Content[i+1].Value = value
			return
		}
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value},
	)
}

func deleteMappingKey(m *yaml.Node, key string) {
	if m == nil || m.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
	}
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create config directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".itemize-config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp config file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp config file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace config file %s: %w", path, err)
	}
	cleanup = false
	return nil
}
