package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"

	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadOrEnv_RecordsConfigPath(t *testing.T) {
	t.Run("env-only startup leaves ConfigPath empty and resolves to DefaultConfigPath", func(t *testing.T) {
		testenv.Isolate(t)

		cfg := LoadOrEnv()
		assert.False(t, cfg.FromConfigFile)
		assert.Empty(t, cfg.ConfigPath)

		target, err := ResolveRulesConfigPath(cfg)
		require.NoError(t, err)
		defPath, err := DefaultConfigPath()
		require.NoError(t, err)
		assert.Equal(t, defPath, target)
	})

	t.Run("cwd config.yaml records absolute ConfigPath", func(t *testing.T) {
		testenv.Isolate(t)
		wd, err := os.Getwd()
		require.NoError(t, err)

		cwdCfg := filepath.Join(wd, "config.yaml")
		require.NoError(t, os.WriteFile(cwdCfg, []byte("categorizer:\n  provider: openai\n"), 0600))

		cfg := LoadOrEnv()
		assert.True(t, cfg.FromConfigFile)
		assert.Equal(t, cwdCfg, cfg.ConfigPath)

		target, err := ResolveRulesConfigPath(cfg)
		require.NoError(t, err)
		assert.Equal(t, cwdCfg, target)
	})

	t.Run("global ~/.itemize/config.yaml records ConfigPath", func(t *testing.T) {
		testenv.Isolate(t)
		homeCfg, err := DefaultConfigPath()
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(homeCfg), 0755))
		require.NoError(t, os.WriteFile(homeCfg, []byte("categorizer:\n  provider: anthropic\n"), 0600))

		cfg := LoadOrEnv()
		assert.True(t, cfg.FromConfigFile)
		assert.Equal(t, homeCfg, cfg.ConfigPath)

		target, err := ResolveRulesConfigPath(cfg)
		require.NoError(t, err)
		assert.Equal(t, homeCfg, target)
	})

	t.Run("ResolveRulesConfigPath with nil config falls back to DefaultConfigPath", func(t *testing.T) {
		testenv.Isolate(t)
		target, err := ResolveRulesConfigPath(nil)
		require.NoError(t, err)
		defPath, err := DefaultConfigPath()
		require.NoError(t, err)
		assert.Equal(t, defPath, target)
	})
}

func TestCloneConfig_DeepCopiesCategorizerRules(t *testing.T) {
	orig := &Config{
		ConfigPath: "/tmp/example/config.yaml",
		Categorizer: CategorizerConfig{
			ExcludeCategories: []string{"Transfer"},
			PromptHints:       []string{"Prefer Groceries"},
			Rules: []CategorizationRule{
				{Exact: "milk", Category: "Groceries"},
			},
		},
		Server: ServerConfig{
			AllowedOrigins: []string{"http://localhost:5173"},
		},
	}

	cloned := orig.Clone()
	cloned.Categorizer.Rules[0].Category = "Mutated"
	cloned.Categorizer.ExcludeCategories[0] = "Mutated"
	cloned.Categorizer.PromptHints[0] = "Mutated"
	cloned.Server.AllowedOrigins[0] = "https://mutated.example"

	assert.Equal(t, "Groceries", orig.Categorizer.Rules[0].Category)
	assert.Equal(t, "Transfer", orig.Categorizer.ExcludeCategories[0])
	assert.Equal(t, "Prefer Groceries", orig.Categorizer.PromptHints[0])
	assert.Equal(t, "http://localhost:5173", orig.Server.AllowedOrigins[0])
	assert.Equal(t, orig.ConfigPath, cloned.ConfigPath)

	nextRules := []CategorizationRule{
		{Exact: "milk", Category: "Groceries"},
		{Contains: "coffee", Provider: "costco", Category: "Beverages"},
	}
	withRules := orig.WithCategorizerRules(nextRules)
	nextRules[1].Category = "MutatedAfterCall"
	assert.Len(t, orig.Categorizer.Rules, 1)
	require.Len(t, withRules.Categorizer.Rules, 2)
	assert.Equal(t, "Beverages", withRules.Categorizer.Rules[1].Category)
}

func TestAppendRuleInFile_PreservesCommentsAndEnvPlaceholders(t *testing.T) {
	testenv.Isolate(t)
	t.Setenv("MONARCH_COOKIE", `session_id="abc:123"; csrftoken=xyz#9`)
	t.Setenv("OPENAI_API_KEY", "sk-test-secret-do-not-write")

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	original := `# Top header comment for itemize
monarch:
  cookie: "${MONARCH_COOKIE}" # inline cookie comment
openai:
  api_key: "${OPENAI_API_KEY}"
categorizer:
  # Rules evaluated top to bottom
  rules:
    - exact: "rotisserie chicken" # inline rule comment
      category: "Groceries"
# Footer comment
`
	require.NoError(t, os.WriteFile(path, []byte(original), 0600))

	updatedRules, err := AppendRuleInFile(path, CategorizationRule{
		Contains: "sparkling water",
		Provider: "Costco",
		Category: "Beverages",
	})
	require.NoError(t, err)
	require.Len(t, updatedRules, 2)
	assert.Equal(t, "rotisserie chicken", updatedRules[0].Exact)
	assert.Equal(t, "Groceries", updatedRules[0].Category)
	assert.Equal(t, "sparkling water", updatedRules[1].Contains)
	assert.Equal(t, "costco", updatedRules[1].Provider)
	assert.Equal(t, "Beverages", updatedRules[1].Category)

	rawBytes, err := os.ReadFile(path)
	require.NoError(t, err)
	raw := string(rawBytes)

	assert.Contains(t, raw, "# Top header comment for itemize")
	assert.Contains(t, raw, "# inline cookie comment")
	assert.Contains(t, raw, "# Rules evaluated top to bottom")
	assert.Contains(t, raw, "# inline rule comment")
	assert.Contains(t, raw, "# Footer comment")
	assert.Contains(t, raw, `"${MONARCH_COOKIE}"`)
	assert.Contains(t, raw, `"${OPENAI_API_KEY}"`)
	assert.NotContains(t, raw, "sk-test-secret-do-not-write")
	assert.NotContains(t, raw, `session_id="abc:123"`)

	reloaded := LoadOrEnv_WithPath(path)
	require.NoError(t, reloaded.LoadError)
	assert.Equal(t, `session_id="abc:123"; csrftoken=xyz#9`, reloaded.Monarch.Cookie)
	assert.Equal(t, "sk-test-secret-do-not-write", reloaded.OpenAI.APIKey)
	require.Len(t, reloaded.Categorizer.Rules, 2)
	assert.Equal(t, updatedRules, reloaded.Categorizer.Rules)

	compiled, err := CompileCategorizerRules(reloaded.Categorizer.Rules)
	require.NoError(t, err)
	assert.Len(t, compiled, 2)
}

func TestAppendRuleInFile_CreatesDefaultConfigOnEnvOnlyStartup(t *testing.T) {
	testenv.Isolate(t)

	cfg := LoadOrEnv()
	assert.Empty(t, cfg.ConfigPath)

	targetPath, err := ResolveRulesConfigPath(cfg)
	require.NoError(t, err)

	// Confirm target is under $HOME/.itemize/config.yaml and does not exist yet.
	_, statErr := os.Stat(targetPath)
	require.ErrorIs(t, statErr, os.ErrNotExist)

	rules, err := AppendRuleInFile(targetPath, CategorizationRule{
		Exact:    "kirkland milk",
		Category: "Groceries",
	})
	require.NoError(t, err)
	require.Len(t, rules, 1)
	assert.Equal(t, "kirkland milk", rules[0].Exact)
	assert.Equal(t, "Groceries", rules[0].Category)

	// Never create ./config.yaml in working directory.
	_, cwdStatErr := os.Stat("config.yaml")
	assert.ErrorIs(t, cwdStatErr, os.ErrNotExist)

	info, err := os.Stat(targetPath)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
	}

	reloaded := LoadOrEnv()
	assert.True(t, reloaded.FromConfigFile)
	assert.Equal(t, targetPath, reloaded.ConfigPath)
	require.Len(t, reloaded.Categorizer.Rules, 1)
	assert.Equal(t, "kirkland milk", reloaded.Categorizer.Rules[0].Exact)
}

func TestAppendRuleInFile_SpecialYAMLCharactersRoundTrip(t *testing.T) {
	testenv.Isolate(t)
	path := filepath.Join(t.TempDir(), "config.yaml")

	cases := []CategorizationRule{
		{Exact: `joe's "best": milk #1`, Category: "Groceries: Dairy & Eggs"},
		{Contains: `- leading dash: "quoted" # hash`, Category: `- special: #cat`},
		{Exact: "true", Category: "null"},
		{Contains: `path\with\backslashes`, Provider: "amazon", Category: "Household"},
	}

	for _, tc := range cases {
		_, err := AppendRuleInFile(path, tc)
		require.NoError(t, err, "append failed for %+v", tc)
	}

	reloaded := LoadOrEnv_WithPath(path)
	require.NoError(t, reloaded.LoadError)
	assert.Equal(t, cases, reloaded.Categorizer.Rules)

	compiled, err := CompileCategorizerRules(reloaded.Categorizer.Rules)
	require.NoError(t, err)
	assert.Len(t, compiled, len(cases))
}

func TestAppendRuleInFile_DuplicateDetection(t *testing.T) {
	testenv.Isolate(t)
	path := filepath.Join(t.TempDir(), "config.yaml")

	initial := `categorizer:
  rules:
    - exact: "  Kirkland Milk  "
      provider: "Costco"
      category: "Groceries"
`
	require.NoError(t, os.WriteFile(path, []byte(initial), 0600))

	// Case-insensitive match on (match_type, pattern, provider) returns ErrDuplicateRule and leaves disk untouched.
	_, err := AppendRuleInFile(path, CategorizationRule{
		Exact:    "kirkland milk",
		Provider: "costco",
		Category: "Dairy",
	})
	require.ErrorIs(t, err, ErrDuplicateRule)

	afterDup, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, initial, string(afterDup))

	// Same pattern with different provider (empty = all providers) is distinct.
	rules, err := AppendRuleInFile(path, CategorizationRule{
		Exact:    "kirkland milk",
		Category: "Groceries",
	})
	require.NoError(t, err)
	require.Len(t, rules, 2)

	// Same pattern with different match_type (contains vs exact) is distinct.
	rules, err = AppendRuleInFile(path, CategorizationRule{
		Contains: "kirkland milk",
		Provider: "costco",
		Category: "Groceries",
	})
	require.NoError(t, err)
	require.Len(t, rules, 3)
}

func TestAppendRuleInFile_MalformedFilesUntouched(t *testing.T) {
	testenv.Isolate(t)

	cases := []struct {
		name    string
		content string
	}{
		{
			name:    "invalid YAML syntax",
			content: "categorizer:\n  rules: [unclosed\n",
		},
		{
			name:    "non-mapping root document",
			content: "- just\n- a\n- list\n",
		},
		{
			name:    "categorizer scalar instead of mapping",
			content: "categorizer: \"bad\"\n",
		},
		{
			name:    "categorizer.rules scalar instead of list",
			content: "categorizer:\n  rules: \"not-a-list\"\n",
		},
		{
			name:    "categorizer.rules mapping instead of list",
			content: "categorizer:\n  rules:\n    exact: milk\n",
		},
		{
			name:    "existing broken regex rule fails validation",
			content: "categorizer:\n  rules:\n    - regex: \"[unclosed\"\n      category: \"Groceries\"\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0600))

			_, err := AppendRuleInFile(path, CategorizationRule{
				Exact:    "milk",
				Category: "Groceries",
			})
			require.ErrorIs(t, err, ErrInvalidRuleConfig)
			assert.NotContains(t, err.Error(), dir, "validation error must not leak host paths")

			after, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			assert.Equal(t, tc.content, string(after), "malformed file must not be modified or truncated")
		})
	}
}

func TestAppendRuleInFile_NullAndEmptySequenceAndValidationEdgeCases(t *testing.T) {
	testenv.Isolate(t)

	for _, tc := range []struct {
		name    string
		initial string
	}{
		{"empty file", ""},
		{"null categorizer", "categorizer: null\n"},
		{"null rules", "categorizer:\n  rules: null\n"},
		{"empty flow rules", "categorizer:\n  rules: []\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.initial), 0600))

			rules, err := AppendRuleInFile(path, CategorizationRule{
				Contains: "coffee",
				Category: "Groceries",
			})
			require.NoError(t, err)
			require.Len(t, rules, 1)
			assert.Equal(t, "coffee", rules[0].Contains)

			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(raw), "- contains: coffee")
		})
	}

	t.Run("invalid paths and rule specs fail", func(t *testing.T) {
		dir := t.TempDir()
		_, err := AppendRuleInFile("", CategorizationRule{Exact: "milk", Category: "Groceries"})
		require.Error(t, err)

		_, err = AppendRuleInFile(filepath.Join(dir, "config.json"), CategorizationRule{Exact: "milk", Category: "Groceries"})
		require.Error(t, err)

		dirAsFile := filepath.Join(dir, "dir.yaml")
		require.NoError(t, os.MkdirAll(dirAsFile, 0755))
		_, err = AppendRuleInFile(dirAsFile, CategorizationRule{Exact: "milk", Category: "Groceries"})
		require.Error(t, err)

		validPath := filepath.Join(dir, "valid.yaml")
		_, err = AppendRuleInFile(validPath, CategorizationRule{Exact: "milk", Contains: "milk", Category: "Groceries"})
		require.Error(t, err)
		_, err = AppendRuleInFile(validPath, CategorizationRule{Exact: "milk"})
		require.Error(t, err)
	})
}

func TestAppendRuleInFile_ConcurrentAppendsPreserved(t *testing.T) {
	testenv.Isolate(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("monarch:\n  cookie: \"${MONARCH_COOKIE}\"\n"), 0600))

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := AppendRuleInFile(path, CategorizationRule{
				Exact:    "item-" + strconv.Itoa(idx),
				Category: "Groceries",
			})
			if err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	reloaded := LoadOrEnv_WithPath(path)
	require.NoError(t, reloaded.LoadError)
	assert.Len(t, reloaded.Categorizer.Rules, workers)
}
