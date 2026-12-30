package rules

import (
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestService_ListAndValidDiagnostics(t *testing.T) {
	testenv.Isolate(t)

	t.Run("lists rules in evaluation order with match-type counts", func(t *testing.T) {
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				Rules: []config.CategorizationRule{
					{Exact: "Rotisserie Chicken", Category: "Groceries"},
					{Contains: "sparkling water", Provider: "Costco", Category: "Beverages"},
					{Regex: "(?i)cat\\s+litter", Provider: "amazon", Category: "Pets"},
				},
			},
		}
		svc, err := NewService(cfg, filepath.Join(t.TempDir(), "config.yaml"))
		require.NoError(t, err)

		res := svc.List()
		assert.True(t, res.Valid)
		assert.Empty(t, res.Error)
		assert.Equal(t, Counts{Total: 3, Exact: 1, Contains: 1, Regex: 1}, res.Counts)
		require.Len(t, res.Rules, 3)

		assert.Equal(t, RuleItem{Index: 1, MatchType: MatchTypeExact, Pattern: "Rotisserie Chicken", Category: "Groceries"}, res.Rules[0])
		assert.Equal(t, RuleItem{Index: 2, MatchType: MatchTypeContains, Pattern: "sparkling water", Provider: "costco", Category: "Beverages"}, res.Rules[1])
		assert.Equal(t, RuleItem{Index: 3, MatchType: MatchTypeRegex, Pattern: `(?i)cat\s+litter`, Provider: "amazon", Category: "Pets"}, res.Rules[2])
	})

	t.Run("invalid existing rule reports valid=false with sanitized error instead of failing", func(t *testing.T) {
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				Rules: []config.CategorizationRule{
					{Regex: "[unclosed", Category: "Pets"},
					{Category: "MissingPattern"},
					{Exact: "milk", Contains: "oat", Category: "Groceries"},
				},
			},
		}
		svc, err := NewService(cfg, filepath.Join(t.TempDir(), "config.yaml"))
		require.NoError(t, err)

		res := svc.List()
		assert.False(t, res.Valid)
		assert.Contains(t, res.Error, "invalid regex")
		assert.Equal(t, Counts{Total: 3, Regex: 1}, res.Counts)
		require.Len(t, res.Rules, 3)
		assert.Equal(t, "", res.Rules[1].MatchType)
		assert.Equal(t, "", res.Rules[2].MatchType, "multi-matcher malformed rule must not be misclassified as exact")
		assert.Equal(t, "", res.Rules[2].Pattern)
	})

	t.Run("startup LoadError reports valid=false and clears after repaired Accept", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte("categorizer:\n  rules: [unclosed\n"), 0600))

		loaded := config.LoadOrEnv_WithPath(cfgPath)
		require.Error(t, loaded.LoadError)

		svc, err := NewService(loaded, "")
		require.NoError(t, err)

		before := svc.List()
		assert.False(t, before.Valid)
		assert.NotEmpty(t, before.Error)
		assert.NotContains(t, before.Error, dir)

		// Once the user repairs config.yaml on disk, a valid Accept clears LoadError.
		require.NoError(t, os.WriteFile(cfgPath, []byte("categorizer:\n  rules: []\n"), 0600))
		_, err = svc.Accept(AcceptInput{Exact: "milk", Category: "Groceries"})
		require.NoError(t, err)

		after := svc.List()
		assert.True(t, after.Valid)
		assert.Empty(t, after.Error)
		require.Len(t, after.Rules, 1)
	})

	t.Run("nil receiver helpers degrade safely", func(t *testing.T) {
		var nilSvc *Service
		assert.Nil(t, nilSvc.EffectiveConfig())
		orig := &config.Config{}
		assert.Same(t, orig, nilSvc.ApplyToConfig(orig))
	})
}

func TestService_AcceptValidationPersistenceAndSnapshots(t *testing.T) {
	testenv.Isolate(t)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	initial := `# User config
monarch:
  cookie: "${MONARCH_COOKIE}"
categorizer:
  rules:
    - exact: "rotisserie chicken"
      category: "Groceries"
`
	require.NoError(t, os.WriteFile(cfgPath, []byte(initial), 0600))

	baseCfg := config.LoadOrEnv_WithPath(cfgPath)
	svc, err := NewService(baseCfg, "")
	require.NoError(t, err)

	// Invalid inputs fail with ErrInvalidRule without touching disk.
	invalidCases := []struct {
		name string
		in   AcceptInput
	}{
		{"neither exact nor contains", AcceptInput{Category: "Groceries"}},
		{"both exact and contains", AcceptInput{Exact: "milk", Contains: "milk", Category: "Groceries"}},
		{"blank category", AcceptInput{Exact: "milk", Category: "   "}},
		{"unknown provider", AcceptInput{Exact: "milk", Provider: "bestbuy", Category: "Groceries"}},
		{"newline in exact", AcceptInput{Exact: "milk\nfoo", Category: "Groceries"}},
		{"carriage return in contains", AcceptInput{Contains: "water\r", Category: "Beverages"}},
		{"null byte in category", AcceptInput{Exact: "milk", Category: "Groceries\x00"}},
		{"control char in provider", AcceptInput{Exact: "milk", Provider: "costco\t", Category: "Groceries"}},
		{"env placeholder braces in exact", AcceptInput{Exact: "${OPENAI_API_KEY}", Category: "Groceries"}},
		{"env placeholder dollar var in contains", AcceptInput{Contains: "$HOME milk", Category: "Groceries"}},
		{"env placeholder in category", AcceptInput{Exact: "milk", Category: "$MONARCH_COOKIE"}},
	}
	for _, tc := range invalidCases {
		t.Run("rejects_"+tc.name, func(t *testing.T) {
			_, err := svc.Accept(tc.in)
			require.ErrorIs(t, err, ErrInvalidRule)
		})
	}

	// Capture pre-accept snapshot to prove it is never mutated in place.
	beforeSnap := svc.EffectiveConfig()
	require.Len(t, beforeSnap.Categorizer.Rules, 1)

	// Accept a valid rule.
	res, err := svc.Accept(AcceptInput{
		Contains: "  sparkling water  ",
		Provider: "Costco",
		Category: "  Beverages ",
	})
	require.NoError(t, err)
	assert.Equal(t, RuleItem{
		Index:     2,
		MatchType: MatchTypeContains,
		Pattern:   "sparkling water",
		Provider:  "costco",
		Category:  "Beverages",
	}, res.Rule)
	assert.Equal(t, Counts{Total: 2, Exact: 1, Contains: 1}, res.Counts)

	// Previous snapshot and caller's baseCfg are untouched; new snapshot has 2 rules.
	assert.Len(t, beforeSnap.Categorizer.Rules, 1)
	assert.Len(t, baseCfg.Categorizer.Rules, 1)
	afterSnap := svc.EffectiveConfig()
	require.Len(t, afterSnap.Categorizer.Rules, 2)
	assert.Equal(t, "sparkling water", afterSnap.Categorizer.Rules[1].Contains)

	// ApplyToConfig overlays live rules onto an owners-overlaid config without mutating it.
	ownersCfg := &config.Config{
		Providers: config.ProvidersConfig{Walmart: config.WalmartConfig{Owner: "Jane"}},
	}
	combined := svc.ApplyToConfig(ownersCfg)
	assert.Empty(t, ownersCfg.Categorizer.Rules)
	assert.Equal(t, "Jane", combined.Providers.Walmart.Owner)
	require.Len(t, combined.Categorizer.Rules, 2)
	assert.Equal(t, afterSnap, svc.ApplyToConfig(nil))

	// Duplicate accept returns ErrDuplicateRule without mutating snapshot or disk.
	_, err = svc.Accept(AcceptInput{
		Contains: "SPARKLING WATER",
		Provider: "costco",
		Category: "Other",
	})
	require.ErrorIs(t, err, ErrDuplicateRule)
	assert.Len(t, svc.EffectiveConfig().Categorizer.Rules, 2)

	// External edit to config.yaml followed by duplicate Accept refreshes s.effective.
	extYAML := `categorizer:
  rules:
    - exact: "rotisserie chicken"
      category: "Groceries"
    - contains: "sparkling water"
      provider: "costco"
      category: "Beverages"
    - exact: "external oat milk"
      category: "Groceries"
`
	require.NoError(t, os.WriteFile(cfgPath, []byte(extYAML), 0600))
	_, err = svc.Accept(AcceptInput{
		Exact:    "External Oat Milk",
		Category: "Groceries",
	})
	require.ErrorIs(t, err, ErrDuplicateRule)
	listed := svc.List()
	require.Len(t, listed.Rules, 3)
	assert.Equal(t, "external oat milk", listed.Rules[2].Pattern)

	// External edit that breaks another rule must return ErrInvalidConfig and retain valid snapshot.
	brokenExtYAML := `categorizer:
  rules:
    - exact: "rotisserie chicken"
      category: "Groceries"
    - regex: "[unclosed"
      category: "Pets"
`
	require.NoError(t, os.WriteFile(cfgPath, []byte(brokenExtYAML), 0600))
	_, err = svc.Accept(AcceptInput{
		Exact:    "rotisserie chicken",
		Category: "Groceries",
	})
	require.ErrorIs(t, err, ErrInvalidConfig)
	stillValid := svc.List()
	assert.True(t, stillValid.Valid, "broken external edit must not replace valid live snapshot")
	assert.Len(t, stillValid.Rules, 3)
}

func TestService_EnvOnlyStartupCreatesDefaultConfig(t *testing.T) {
	testenv.Isolate(t)

	cfg := config.LoadOrEnv()
	assert.Empty(t, cfg.ConfigPath)

	svc, err := NewService(cfg, "")
	require.NoError(t, err)
	assert.Empty(t, svc.List().Rules)

	res, err := svc.Accept(AcceptInput{Exact: "oat milk", Category: "Groceries"})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Rule.Index)
	assert.Equal(t, Counts{Total: 1, Exact: 1}, res.Counts)

	defPath, err := config.DefaultConfigPath()
	require.NoError(t, err)
	assert.FileExists(t, defPath)
	assert.NoFileExists(t, "config.yaml")
}

func TestService_ConcurrentAcceptAndReadsRaceSafe(t *testing.T) {
	testenv.Isolate(t)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("categorizer:\n  rules: []\n"), 0600))

	svc, err := NewService(config.LoadOrEnv_WithPath(cfgPath), cfgPath)
	require.NoError(t, err)

	const writers = 6
	var wg sync.WaitGroup
	errCh := make(chan error, writers)

	for i := range writers {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			_, acceptErr := svc.Accept(AcceptInput{
				Exact:    "concurrent-item-" + strconv.Itoa(idx),
				Category: "Groceries",
			})
			if acceptErr != nil {
				errCh <- acceptErr
			}
		}(i)
		go func() {
			defer wg.Done()
			for range 10 {
				_ = svc.List()
				_ = svc.EffectiveConfig()
				_ = svc.ApplyToConfig(&config.Config{})
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	listed := svc.List()
	assert.True(t, listed.Valid)
	assert.Equal(t, writers, listed.Counts.Total)
	assert.Len(t, listed.Rules, writers)
}
