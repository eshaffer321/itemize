package config

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateOwnersInFile_CreatesNewFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "new_config.yaml")

	_, err := updateOwnersInFile(path, []OwnerUpdate{
		{Provider: "amazon", Account: "wife", Owner: "Jane"},
		{Provider: "costco", Owner: "Shared"},
	})
	require.NoError(t, err)

	cfg, err := loadRaw(path)
	require.NoError(t, err)
	assert.Equal(t, "Jane", cfg.ResolveTargetOwner("amazon", "wife", false))
	assert.Equal(t, "Shared", cfg.ResolveTargetOwner("costco", "", false))
}

func TestUpdateOwnersInFile_PreservesCommentsAndEnvPlaceholders(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	original := `# Top comment
providers:
  walmart:
    enabled: true
  amazon:
    enabled: true
    account_name: "${AMAZON_ACCOUNT_NAME}"
    account_owners:
      personal: "OldName"
monarch:
  cookie: "${MONARCH_COOKIE}" # inline comment
openai:
  api_key: "${OPENAI_API_KEY}"
`
	require.NoError(t, os.WriteFile(path, []byte(original), 0600))

	_, err := updateOwnersInFile(path, []OwnerUpdate{
		{Provider: "amazon", Account: "personal", Owner: "Erick"},
		{Provider: "amazon", Account: "wife", Owner: "Jane"},
		{Provider: "walmart", Owner: "Shared"},
	})
	require.NoError(t, err)

	updatedBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	updated := string(updatedBytes)

	assert.Contains(t, updated, "# Top comment")
	assert.Contains(t, updated, "# inline comment")
	assert.Contains(t, updated, `"${MONARCH_COOKIE}"`)
	assert.Contains(t, updated, `"${OPENAI_API_KEY}"`)
	assert.Contains(t, updated, `"${AMAZON_ACCOUNT_NAME}"`)

	cfg, err := loadRaw(path)
	require.NoError(t, err)
	assert.Equal(t, "Erick", cfg.ResolveTargetOwner("amazon", "personal", false))
	assert.Equal(t, "Jane", cfg.ResolveTargetOwner("amazon", "wife", false))
	assert.Equal(t, "Shared", cfg.ResolveTargetOwner("walmart", "", false))
}

func TestUpdateOwnersInFile_ClearsOwnersAndEmptyAccountOwnersMap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	original := `providers:
  costco:
    enabled: true
    owner: "Erick"
  amazon:
    enabled: true
    account_owners:
      wife: "Jane"
`
	require.NoError(t, os.WriteFile(path, []byte(original), 0600))

	_, err := updateOwnersInFile(path, []OwnerUpdate{
		{Provider: "costco", Owner: ""},
		{Provider: "amazon", Account: "wife", Owner: ""},
	})
	require.NoError(t, err)

	updatedBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(updatedBytes), "account_owners")
	assert.NotContains(t, string(updatedBytes), "owner:")

	cfg, err := loadRaw(path)
	require.NoError(t, err)
	assert.False(t, cfg.HasAnyOwnerConfigured())
}

func TestDefaultOwnersPath_AndMergeOverlay(t *testing.T) {
	dir := t.TempDir()
	customOwners := filepath.Join(dir, "custom-owners.yaml")
	t.Setenv("ITEMIZE_OWNERS_FILE", customOwners)

	gotPath, err := DefaultOwnersPath()
	require.NoError(t, err)
	assert.Equal(t, customOwners, gotPath)

	// Base config.yaml with one account owner and a costco owner
	basePath := filepath.Join(dir, "config.yaml")
	baseYAML := `providers:
  costco:
    owner: "Shared"
  amazon:
    account_owners:
      default: "OldOwner"
      other: "Erick"
`
	require.NoError(t, os.WriteFile(basePath, []byte(baseYAML), 0600))

	// Missing owners file is a clean no-op
	cfg := LoadOrEnv_WithPath(basePath)
	assert.Empty(t, cfg.LoadWarning)
	assert.Equal(t, "OldOwner", cfg.ResolveTargetOwner("amazon", "default", false))

	// Write overlay into customOwners via updateOwnersInFile
	_, err = updateOwnersInFile(customOwners, []OwnerUpdate{
		{Provider: "amazon", Account: "default", Owner: "Erick"},
		{Provider: "amazon", Account: "wife", Owner: "Jane"},
	})
	require.NoError(t, err)

	merged := LoadOrEnv_WithPath(basePath)
	assert.Empty(t, merged.LoadWarning)
	assert.Equal(t, "Shared", merged.ResolveTargetOwner("costco", "", false), "non-overridden costco owner preserved")
	assert.Equal(t, "Erick", merged.ResolveTargetOwner("amazon", "other", false), "non-overridden account owner preserved")
	assert.Equal(t, "Erick", merged.ResolveTargetOwner("amazon", "default", false), "overlay overrides matching account")
	assert.Equal(t, "Jane", merged.ResolveTargetOwner("amazon", "wife", false), "overlay adds new account owner")

	// Empty overlay file is a no-op
	emptyFile := filepath.Join(dir, "empty.yaml")
	require.NoError(t, os.WriteFile(emptyFile, []byte("   \n"), 0600))
	require.NoError(t, MergeOwnersFromFile(merged, emptyFile))
	require.NoError(t, MergeOwnersFromFile(nil, emptyFile))
	require.NoError(t, MergeOwnersFromFile(merged, ""))

	// Malformed overlay records LoadWarning in LoadOrEnv_WithPath
	badOwners := filepath.Join(dir, "bad-owners.yaml")
	require.NoError(t, os.WriteFile(badOwners, []byte("providers:\n  amazon: [unclosed\n"), 0600))
	t.Setenv("ITEMIZE_OWNERS_FILE", badOwners)
	badMerged := LoadOrEnv_WithPath(basePath)
	assert.Contains(t, badMerged.LoadWarning, "parse owners file")

	// DefaultOwnersPath without env override resolves under $HOME/.itemize/owners.yaml
	t.Setenv("ITEMIZE_OWNERS_FILE", "")
	t.Setenv("HOME", dir)
	defPath, err := DefaultOwnersPath()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, ".itemize", "owners.yaml"), defPath)
}

func TestUpdateOwnersInFile_EdgeCasesAndValidation(t *testing.T) {
	dir := t.TempDir()

	// No-op when updates slice is empty
	_, err := updateOwnersInFile("", nil)
	require.NoError(t, err)

	// Invalid paths
	_, err = updateOwnersInFile("", []OwnerUpdate{{Provider: "costco", Owner: "Erick"}})
	assert.Error(t, err)
	_, err = updateOwnersInFile(filepath.Join(dir, "owners.json"), []OwnerUpdate{{Provider: "costco", Owner: "Erick"}})
	assert.Error(t, err)

	subDir := filepath.Join(dir, "dir.yaml")
	require.NoError(t, os.MkdirAll(subDir, 0755))
	_, err = updateOwnersInFile(subDir, []OwnerUpdate{{Provider: "costco", Owner: "Erick"}})
	assert.Error(t, err)

	// Invalid providers/accounts
	validPath := filepath.Join(dir, "edge.yaml")
	require.NoError(t, os.WriteFile(validPath, []byte("providers:\n  amazon: null\n  target: null\n  costco: null\n"), 0600))
	_, err = updateOwnersInFile(validPath, []OwnerUpdate{{Provider: "walmart", Account: "personal", Owner: "Erick"}})
	assert.Error(t, err)
	_, err = updateOwnersInFile(validPath, []OwnerUpdate{{Provider: "unknown", Owner: "Erick"}})
	assert.Error(t, err)

	// Null mapping nodes expand cleanly and costco/target account_owners + clear missing key work
	_, err = updateOwnersInFile(validPath, []OwnerUpdate{
		{Provider: "amazon", Owner: "Shared"},
		{Provider: "costco", Owner: "Shared"},
		{Provider: "costco", Account: "partner", Owner: "Jane"},
		{Provider: "costco", Account: "missing", Owner: ""},
		{Provider: "target", Account: "default", Owner: "Erick"},
		{Provider: "target", Account: "missing", Owner: ""},
		{Provider: "amazon", Account: "missing", Owner: ""},
	})
	require.NoError(t, err)
	cfg, err := loadRaw(validPath)
	require.NoError(t, err)
	assert.Equal(t, "Shared", cfg.ResolveTargetOwner("amazon", "", false))
	assert.Equal(t, "Shared", cfg.ResolveTargetOwner("costco", "", false))
	assert.Equal(t, "Jane", cfg.ResolveTargetOwner("costco", "partner", false))
	assert.Equal(t, "Erick", cfg.ResolveTargetOwner("target", "default", false))

	// Overlay Walmart, Costco, Amazon.Owner, Target.Owner, and Target.AccountOwners
	overlayPath := filepath.Join(dir, "overlay.yaml")
	_, err = updateOwnersInFile(overlayPath, []OwnerUpdate{
		{Provider: "walmart", Owner: "Erick"},
		{Provider: "costco", Owner: "Shared"},
		{Provider: "amazon", Owner: "Shared"},
		{Provider: "target", Owner: "Erick"},
		{Provider: "target", Account: "partner", Owner: "Jane"},
	})
	require.NoError(t, err)
	baseCfg := &Config{}
	require.NoError(t, MergeOwnersFromFile(baseCfg, overlayPath))
	assert.Equal(t, "Erick", baseCfg.ResolveTargetOwner("walmart", "", false))
	assert.Equal(t, "Shared", baseCfg.ResolveTargetOwner("costco", "", false))
	assert.Equal(t, "Shared", baseCfg.ResolveTargetOwner("amazon", "", false))
	assert.Equal(t, "Erick", baseCfg.ResolveTargetOwner("target", "", false))
	assert.Equal(t, "Jane", baseCfg.ResolveTargetOwner("target", "partner", false))

	// Non-mapping YAML key returns error
	nonMapPath := filepath.Join(dir, "nonmap.yaml")
	require.NoError(t, os.WriteFile(nonMapPath, []byte("providers: not-a-map\n"), 0600))
	_, err = updateOwnersInFile(nonMapPath, []OwnerUpdate{{Provider: "costco", Owner: "Erick"}})
	assert.Error(t, err)
}

func TestCloneBaseOwners(t *testing.T) {
	t.Run("nil receiver returns empty Config", func(t *testing.T) {
		var nilCfg *Config
		cloned := nilCfg.CloneBaseOwners()
		require.NotNil(t, cloned)
		assert.False(t, cloned.HasAnyOwnerConfigured())
	})

	t.Run("manual config deep-copies maps and slices", func(t *testing.T) {
		orig := &Config{
			Providers: ProvidersConfig{
				Walmart: WalmartConfig{Owner: "Erick"},
				Amazon: AmazonConfig{
					Owner:         "Shared",
					Accounts:      []string{"personal", "wife"},
					AccountOwners: map[string]string{"wife": "Jane"},
				},
			},
		}
		cloned := orig.CloneBaseOwners()

		// Mutate original maps/slices after cloning to prove full isolation.
		orig.Providers.Walmart.Owner = "Mutated"
		orig.Providers.Amazon.AccountOwners["wife"] = "Mutated"
		orig.Providers.Amazon.Accounts[0] = "mutated"

		assert.Equal(t, "Erick", cloned.ResolveTargetOwner("walmart", "", false))
		assert.Equal(t, "Jane", cloned.ResolveTargetOwner("amazon", "wife", false))
		assert.Equal(t, "Shared", cloned.ResolveTargetOwner("amazon", "other", false))
		assert.Equal(t, []string{"personal", "wife"}, cloned.Providers.Amazon.Accounts)
	})

	t.Run("LoadOrEnv_WithPath preserves pre-overlay base owners separately from owners.yaml", func(t *testing.T) {
		testenv.Isolate(t)
		dir := t.TempDir()
		basePath := filepath.Join(dir, "config.yaml")
		ownersPath := filepath.Join(dir, "owners.yaml")
		t.Setenv("ITEMIZE_OWNERS_FILE", ownersPath)

		require.NoError(t, os.WriteFile(basePath, []byte(`providers:
  walmart:
    owner: "Erick"
  amazon:
    owner: "Shared"
    account_owners:
      wife: "Erick"
`), 0600))
		_, err := updateOwnersInFile(ownersPath, []OwnerUpdate{
			{Provider: "walmart", Owner: "Jane"},
			{Provider: "amazon", Account: "wife", Owner: "Jane"},
			{Provider: "costco", Owner: "Shared"},
		})
		require.NoError(t, err)

		loaded := LoadOrEnv_WithPath(basePath)
		assert.Equal(t, "Jane", loaded.ResolveTargetOwner("walmart", "", false))
		assert.Equal(t, "Jane", loaded.ResolveTargetOwner("amazon", "wife", false))
		assert.Equal(t, "Shared", loaded.ResolveTargetOwner("costco", "", false))

		base := loaded.CloneBaseOwners()
		assert.Equal(t, "Erick", base.ResolveTargetOwner("walmart", "", false))
		assert.Equal(t, "Erick", base.ResolveTargetOwner("amazon", "wife", false))
		assert.Equal(t, "Shared", base.ResolveTargetOwner("amazon", "other", false))
		assert.Equal(t, "", base.ResolveTargetOwner("costco", "", false))
	})
}

func TestUpdateOwnersInFile_ConcurrentDistinctKeysPreserved(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "owners.yaml")

	updates := []OwnerUpdate{
		{Provider: "walmart", Owner: "Erick"},
		{Provider: "costco", Owner: "Shared"},
		{Provider: "homedepot", Owner: "Erick"},
		{Provider: "amazon", Account: "wife", Owner: "Jane"},
		{Provider: "target", Account: "default", Owner: "Shared"},
	}

	var wg sync.WaitGroup
	errCh := make(chan error, len(updates))
	for _, u := range updates {
		wg.Add(1)
		go func(upd OwnerUpdate) {
			defer wg.Done()
			if _, err := updateOwnersInFile(path, []OwnerUpdate{upd}); err != nil {
				errCh <- err
			}
		}(u)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	loaded, err := loadRaw(path)
	require.NoError(t, err)
	assert.Equal(t, "Erick", loaded.ResolveTargetOwner("walmart", "", false))
	assert.Equal(t, "Shared", loaded.ResolveTargetOwner("costco", "", false))
	assert.Equal(t, "Erick", loaded.ResolveTargetOwner("homedepot", "", false))
	assert.Equal(t, "Jane", loaded.ResolveTargetOwner("amazon", "wife", false))
	assert.Equal(t, "Shared", loaded.ResolveTargetOwner("target", "default", false))
}

func TestUpdateOwnersInFile_ValidatesExpandedOverlayBeforeReplace(t *testing.T) {
	testenv.Isolate(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "owners.yaml")
	t.Setenv("OWNER_ACCOUNT", "wife")

	original := "providers:\n  amazon:\n    account_owners:\n      ${OWNER_ACCOUNT}: \"Erick\"\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0600))

	// Appending literal "wife" alongside "${OWNER_ACCOUNT}" (which expands to "wife")
	// fails YAML overlay decode; the existing valid file must remain untouched.
	_, err := UpdateAndMergeOwnersInFile(&Config{}, path, []OwnerUpdate{
		{Provider: "amazon", Account: "wife", Owner: "Shared"},
	})
	require.Error(t, err)

	after, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.Equal(t, original, string(after), "rejected update must not overwrite existing owners.yaml")
}

func TestUpdateOwnersInFile_ClearingDefaultAlsoRemovesLegacyBlankAccountKey(t *testing.T) {
	testenv.Isolate(t)
	path := filepath.Join(t.TempDir(), "owners.yaml")

	initial := "providers:\n  amazon:\n    account_owners:\n      \"\": \"MemberA\"\n      default: \"Shared\"\n  costco:\n    account_owners:\n      \"\": \"CostcoBlank\"\n      default: \"MemberB\"\n"
	require.NoError(t, os.WriteFile(path, []byte(initial), 0600))

	merged, err := UpdateAndMergeOwnersInFile(&Config{}, path, []OwnerUpdate{
		{Provider: "amazon", Account: "default", Owner: ""},
		{Provider: "costco", Account: "default", Owner: ""},
	})
	require.NoError(t, err)
	assert.Equal(t, "", merged.ResolveTargetOwner("amazon", "", false))
	assert.Equal(t, "", merged.ResolveTargetOwner("amazon", "default", false))
	assert.Equal(t, "", merged.ResolveTargetOwner("costco", "default", false))

	reloaded, err := loadRaw(path)
	require.NoError(t, err)
	assert.Empty(t, reloaded.Providers.Amazon.AccountOwners, "clearing amazon:default also removes legacy blank key")
	assert.Equal(t, map[string]string{"": "CostcoBlank"}, reloaded.Providers.Costco.AccountOwners, "clearing costco:default must not delete an unrelated blank Costco key")
}
