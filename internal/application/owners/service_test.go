package owners

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func staticHousehold(hh *monarch.Household) func(context.Context) (*monarch.Household, error) {
	return func(context.Context) (*monarch.Household, error) {
		return hh, nil
	}
}

func TestParseTarget(t *testing.T) {
	t.Run("valid single targets", func(t *testing.T) {
		cases := []struct {
			input       string
			provider    string
			account     string
			target      string
			displayName string
		}{
			{"costco", "costco", "", "costco", "Costco (default fallback)"},
			{"costco:partner", "costco", "partner", "costco:partner", "Costco (partner)"},
			{"WALMART", "walmart", "", "walmart", "Walmart"},
			{"homedepot", "homedepot", "", "homedepot", "Home Depot"},
			{"amazon", "amazon", "", "amazon", "Amazon (default fallback)"},
			{"target", "target", "", "target", "Target (default fallback)"},
			{"amazon:wife", "amazon", "wife", "amazon:wife", "Amazon (wife)"},
			{"target:default", "target", "default", "target:default", "Target (default)"},
		}
		for _, tc := range cases {
			spec, err := ParseTarget(tc.input)
			require.NoError(t, err, "input=%q", tc.input)
			assert.Equal(t, tc.provider, spec.Provider)
			assert.Equal(t, tc.account, spec.Account)
			assert.Equal(t, tc.target, spec.Target)
			assert.Equal(t, tc.displayName, spec.DisplayName)
		}
	})

	t.Run("invalid targets return ErrInvalidTarget", func(t *testing.T) {
		for _, bad := range []string{
			"",
			"   ",
			"unknown",
			"storage",
			"amazon:",
			"walmart:personal",
			"homedepot:main",
			"costco:bad/name",
			"walmart,costco",
			"walmart,",
			",walmart",
			"amazon:bad/name",
		} {
			_, err := ParseTarget(bad)
			require.Error(t, err, "input=%q", bad)
			assert.ErrorIs(t, err, ErrInvalidTarget, "input=%q", bad)
		}
	})
}

func TestService_ListSetClearAndFallback(t *testing.T) {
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
	_, err := config.UpdateAndMergeOwnersInFile(&config.Config{}, ownersPath, []config.OwnerUpdate{
		{Provider: "walmart", Owner: "jane@example.com"},
		{Provider: "amazon", Account: "wife", Owner: "TypoName"},
		{Provider: "amazon", Account: "default", Owner: "Erick"},
	})
	require.NoError(t, err)

	loaded := config.LoadOrEnv_WithPath(basePath)
	discover := func(*config.Config) (targets.Discovery, error) {
		return targets.Discovery{
			CostcoAccounts: []string{""},
			HasWalmart:     true,
			AmazonAccounts: []string{"", "default", "wife"},
		}, nil
	}

	svc, err := NewService(loaded, ownersPath, discover)
	require.NoError(t, err)

	hh := testHousehold()

	// List resolves discovered targets (deduplicating "" and "default") + extra configured fallback rows.
	rows, err := svc.List(hh)
	require.NoError(t, err)

	byTarget := make(map[string]TargetMapping, len(rows))
	for _, r := range rows {
		byTarget[r.Target] = r
	}
	require.Contains(t, byTarget, "costco:default")
	assert.Equal(t, StatusUnset, byTarget["costco:default"].Status)

	require.Contains(t, byTarget, "walmart")
	assert.Equal(t, StatusOK, byTarget["walmart"].Status)
	assert.Equal(t, "jane@example.com", byTarget["walmart"].ConfiguredOwner)
	assert.Equal(t, "u-2", byTarget["walmart"].ResolvedUserID)
	assert.False(t, byTarget["walmart"].IsShared)

	require.Contains(t, byTarget, "amazon:wife")
	assert.Equal(t, StatusInvalid, byTarget["amazon:wife"].Status)
	assert.Contains(t, byTarget["amazon:wife"].Error, `unknown Monarch owner "TypoName"`)

	require.Contains(t, byTarget, "amazon:default")
	assert.Equal(t, StatusOK, byTarget["amazon:default"].Status)
	assert.Equal(t, "u-1", byTarget["amazon:default"].ResolvedUserID)

	require.Contains(t, byTarget, "amazon")
	assert.Equal(t, "Amazon (default fallback)", byTarget["amazon"].DisplayName)
	assert.Equal(t, StatusOK, byTarget["amazon"].Status)
	assert.True(t, byTarget["amazon"].IsShared)
	assert.Equal(t, SharedOwnerValue, byTarget["amazon"].ResolvedLabel)

	// Set amazon:wife to Jane by email -> persists canonical value and updates ResolveTargetOwner immediately.
	setRes, err := svc.Set(t.Context(), "amazon:wife", "JANE@example.com", staticHousehold(hh))
	require.NoError(t, err)
	assert.Equal(t, SetResult{
		Target:          "amazon:wife",
		Provider:        "amazon",
		Account:         "wife",
		ConfiguredOwner: "jane@example.com",
		ResolvedLabel:   "jane@example.com",
		ResolvedUserID:  "u-2",
		IsShared:        false,
	}, setRes)
	assert.Equal(t, "jane@example.com", svc.ResolveTargetOwner("amazon", "wife", false))

	// Set costco to Shared works without Monarch household (fetchHousehold == nil).
	sharedRes, err := svc.Set(t.Context(), "costco", "shared", nil)
	require.NoError(t, err)
	assert.Equal(t, SetResult{
		Target:          "costco",
		Provider:        "costco",
		Account:         "",
		ConfiguredOwner: SharedOwnerValue,
		ResolvedLabel:   SharedOwnerValue,
		ResolvedUserID:  "",
		IsShared:        true,
	}, sharedRes)
	assert.Equal(t, SharedOwnerValue, svc.ResolveTargetOwner("costco", "", true))

	// Clear walmart removes owners.yaml override and exposes config.yaml fallback ("Erick").
	clearWalmart, err := svc.Clear("walmart")
	require.NoError(t, err)
	assert.Equal(t, ClearResult{
		Target:         "walmart",
		Provider:       "walmart",
		Account:        "",
		Cleared:        true,
		EffectiveOwner: "Erick",
	}, clearWalmart)
	assert.Equal(t, "Erick", svc.ResolveTargetOwner("walmart", "", false))

	// Clear amazon:wife exposes config.yaml account fallback ("Erick").
	clearWife, err := svc.Clear("amazon:wife")
	require.NoError(t, err)
	assert.Equal(t, "Erick", clearWife.EffectiveOwner)
	assert.Equal(t, "Erick", svc.ResolveTargetOwner("amazon", "wife", false))

	// Clear costco leaves no fallback owner.
	clearCostco, err := svc.Clear("costco")
	require.NoError(t, err)
	assert.Equal(t, "", clearCostco.EffectiveOwner)
	assert.Equal(t, "", svc.ResolveTargetOwner("costco", "", true))

	// Clear provider-level amazon fallback reports base amazon.owner ("Shared"), not amazon:default ("Erick").
	clearAmazonFallback, err := svc.Clear("amazon")
	require.NoError(t, err)
	assert.Equal(t, "Shared", clearAmazonFallback.EffectiveOwner)
}

func TestService_ValidationAndErrorPaths(t *testing.T) {
	dir := t.TempDir()
	ownersPath := filepath.Join(dir, "owners.yaml")

	// Corrupt owners file fails NewService cleanly.
	badPath := filepath.Join(dir, "bad.yaml")
	require.NoError(t, os.WriteFile(badPath, []byte("providers:\n  amazon: [unclosed\n"), 0600))
	_, err := NewService(nil, badPath, nil)
	require.Error(t, err)

	// Nil Service ResolveTargetOwner and EffectiveConfig are safe.
	var nilSvc *Service
	assert.Equal(t, "", nilSvc.ResolveTargetOwner("walmart", "", false))
	assert.Nil(t, nilSvc.EffectiveConfig())

	// Legacy single-provider AccountName fallback is preserved through EffectiveConfig,
	// while ResolveTargetOwner resolves already-resolved targets directly.
	legacyCfg := &config.Config{
		Providers: config.ProvidersConfig{
			Amazon: config.AmazonConfig{
				AccountName:   "wife",
				AccountOwners: map[string]string{"wife": SharedOwnerValue},
			},
		},
	}
	legacySvc, err := NewService(legacyCfg, filepath.Join(dir, "legacy-owners.yaml"), nil)
	require.NoError(t, err)
	assert.Equal(t, SharedOwnerValue, legacySvc.ResolveTargetOwner("amazon", "wife", false))
	eff := legacySvc.EffectiveConfig()
	assert.Equal(t, SharedOwnerValue, eff.ResolveTargetOwner("amazon", config.ResolveDefaultAccount(eff, "amazon", ""), false))

	// Discovery errors propagate from Targets/List.
	discErr := errors.New("disk unreadable")
	svcErrDisc, err := NewService(nil, ownersPath, func(*config.Config) (targets.Discovery, error) {
		return targets.Discovery{}, discErr
	})
	require.NoError(t, err)
	_, err = svcErrDisc.List(testHousehold())
	require.ErrorIs(t, err, discErr)

	svc, err := NewService(&config.Config{}, ownersPath, nil)
	require.NoError(t, err)

	// Empty owner -> ErrEmptyOwner.
	_, err = svc.Set(t.Context(), "walmart", "   ", staticHousehold(testHousehold()))
	require.ErrorIs(t, err, ErrEmptyOwner)

	// Invalid target -> ErrInvalidTarget.
	_, err = svc.Set(t.Context(), "badtarget", "Shared", staticHousehold(testHousehold()))
	require.ErrorIs(t, err, ErrInvalidTarget)
	_, err = svc.Clear("badtarget")
	require.ErrorIs(t, err, ErrInvalidTarget)
	_, err = svc.LookupTarget("badtarget")
	require.ErrorIs(t, err, ErrInvalidTarget)

	// LookupTarget on valid target reflects current state.
	row, err := svc.LookupTarget("target")
	require.NoError(t, err)
	assert.Equal(t, "Target (default fallback)", row.DisplayName)
	assert.Equal(t, StatusUnset, row.Status)

	// Unknown and ambiguous owners propagate sentinel errors without writing owners.yaml.
	_, err = svc.Set(t.Context(), "walmart", "Nobody", staticHousehold(testHousehold()))
	require.ErrorIs(t, err, ErrUnknownOwner)
	_, err = svc.Set(t.Context(), "walmart", "Erick", nil)
	require.ErrorIs(t, err, ErrHouseholdUnavailable)

	dupHH := &monarch.Household{
		Users: []*monarch.HouseholdUser{
			{ID: "u-a", DisplayName: "Alex", Email: "alex1@example.com"},
			{ID: "u-b", DisplayName: "Alex", Email: "alex2@example.com"},
		},
	}
	_, err = svc.Set(t.Context(), "walmart", "Alex", staticHousehold(dupHH))
	require.ErrorIs(t, err, ErrAmbiguousOwner)

	_, statErr := os.Stat(ownersPath)
	assert.True(t, os.IsNotExist(statErr), "failed Set calls must not create owners.yaml")

	// Empty ApplyUpdates is a clean no-op.
	require.NoError(t, svc.ApplyUpdates(nil))
}

func TestService_ConcurrentSetClearListResolve(t *testing.T) {
	dir := t.TempDir()
	ownersPath := filepath.Join(dir, "owners.yaml")

	baseCfg := &config.Config{
		Providers: config.ProvidersConfig{
			Walmart: config.WalmartConfig{Owner: "Erick"},
		},
	}
	svc, err := NewService(baseCfg, ownersPath, func(*config.Config) (targets.Discovery, error) {
		return targets.Discovery{HasWalmart: true, AmazonAccounts: []string{"wife", "personal"}}, nil
	})
	require.NoError(t, err)
	hh := testHousehold()

	// Seed a distinct key to verify concurrent mutations on other keys never lose it.
	_, err = svc.Set(t.Context(), "amazon:personal", "Erick", staticHousehold(hh))
	require.NoError(t, err)

	var wg sync.WaitGroup
	errs := make(chan error, 64)

	// Writers toggling amazon:wife and costco concurrently.
	for i := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := range 10 {
				if (worker+j)%2 == 0 {
					if _, setErr := svc.Set(context.Background(), "amazon:wife", "jane@example.com", staticHousehold(hh)); setErr != nil {
						errs <- setErr
						return
					}
				} else {
					if _, clearErr := svc.Clear("amazon:wife"); clearErr != nil {
						errs <- clearErr
						return
					}
				}
			}
		}(i)
	}

	// Readers hammering ResolveTargetOwner and List concurrently.
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				owner := svc.ResolveTargetOwner("amazon", "wife", false)
				if owner != "" && owner != "jane@example.com" {
					errs <- errors.New("unexpected owner value: " + owner)
					return
				}
				if svc.ResolveTargetOwner("amazon", "personal", false) != "Erick" {
					errs <- errors.New("lost amazon:personal owner during concurrent writes")
					return
				}
				if svc.ResolveTargetOwner("walmart", "", false) != "Erick" {
					errs <- errors.New("lost base walmart owner during concurrent writes")
					return
				}
				if _, listErr := svc.List(hh); listErr != nil {
					errs <- listErr
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errs)
	for e := range errs {
		require.NoError(t, e)
	}

	// Final YAML on disk must remain valid and preserve untouched amazon:personal.
	diskCfg := &config.Config{}
	require.NoError(t, config.MergeOwnersFromFile(diskCfg, ownersPath))
	assert.Equal(t, "Erick", diskCfg.ResolveTargetOwner("amazon", "personal", false))
}

func TestService_LegacyUnnamedAccountUsesDefaultKeyEvenWhenAccountNameSet(t *testing.T) {
	testenv.Isolate(t)
	dir := t.TempDir()
	ownersPath := filepath.Join(dir, "owners.yaml")

	baseCfg := &config.Config{
		Providers: config.ProvidersConfig{
			Amazon: config.AmazonConfig{
				AccountName:   "wife",
				Accounts:      []string{"default"},
				AccountOwners: map[string]string{"default": "Erick", "wife": "Jane"},
			},
			Costco: config.CostcoConfig{
				AccountName:   "partner",
				Accounts:      []string{"default", "partner"},
				AccountOwners: map[string]string{"default": "Erick", "partner": "Jane"},
			},
		},
	}
	// Legacy unnamed Amazon ("") and Costco ("") coexist with Costco "partner".
	svc, err := NewService(baseCfg, ownersPath, func(*config.Config) (targets.Discovery, error) {
		return targets.Discovery{
			AmazonAccounts: []string{""},
			CostcoAccounts: []string{"", "partner"},
		}, nil
	})
	require.NoError(t, err)

	rows, err := svc.List(testHousehold())
	require.NoError(t, err)
	byTarget := make(map[string]TargetMapping, len(rows))
	for _, r := range rows {
		byTarget[r.Target] = r
	}
	// Costco default must not be hijacked or deduplicated into costco:partner.
	require.Contains(t, byTarget, "costco:default")
	assert.Equal(t, "default", byTarget["costco:default"].Account)
	assert.Equal(t, "Erick", byTarget["costco:default"].ConfiguredOwner)
	require.Contains(t, byTarget, "costco:partner")
	assert.Equal(t, "partner", byTarget["costco:partner"].Account)
	assert.Equal(t, "Jane", byTarget["costco:partner"].ConfiguredOwner)
	require.Contains(t, byTarget, "amazon:default")
	assert.Equal(t, "default", byTarget["amazon:default"].Account)
	assert.Equal(t, "Erick", byTarget["amazon:default"].ConfiguredOwner)

	// Mutating costco:default updates only costco:default and leaves costco:partner untouched.
	_, err = svc.Set(t.Context(), "costco:default", SharedOwnerValue, nil)
	require.NoError(t, err)

	updated, err := svc.List(testHousehold())
	require.NoError(t, err)
	updatedByTarget := make(map[string]TargetMapping, len(updated))
	for _, r := range updated {
		updatedByTarget[r.Target] = r
	}
	assert.Equal(t, SharedOwnerValue, updatedByTarget["costco:default"].ConfiguredOwner)
	assert.Equal(t, "Jane", updatedByTarget["costco:partner"].ConfiguredOwner)
}

func TestService_CoexistingLegacyAndNamedDefaultCostcoStayDistinct(t *testing.T) {
	testenv.Isolate(t)
	dir := t.TempDir()
	ownersPath := filepath.Join(dir, "owners.yaml")

	baseCfg := &config.Config{
		Providers: config.ProvidersConfig{
			Costco: config.CostcoConfig{
				Owner:         "Erick",
				AccountOwners: map[string]string{"": "StaleBlank", "default": "Jane"},
			},
		},
	}
	svc, err := NewService(baseCfg, ownersPath, func(*config.Config) (targets.Discovery, error) {
		return targets.Discovery{CostcoAccounts: []string{"", "default"}}, nil
	})
	require.NoError(t, err)

	rows, err := svc.List(testHousehold())
	require.NoError(t, err)
	require.Len(t, rows, 2, "coexisting legacy and named default must both appear")
	assert.Equal(t, "costco", rows[0].Target)
	assert.Equal(t, "", rows[0].Account)
	assert.Equal(t, "Costco (~/.costco)", rows[0].DisplayName)
	assert.Equal(t, "Erick", rows[0].ConfiguredOwner, "legacy row reads Costco.Owner consistently with LookupTarget/Set/Clear")

	assert.Equal(t, "costco:default", rows[1].Target)
	assert.Equal(t, "default", rows[1].Account)
	assert.Equal(t, "Costco (default)", rows[1].DisplayName)
	assert.Equal(t, "Jane", rows[1].ConfiguredOwner)

	// LookupTarget, Set, and Clear on "costco" round-trip through Costco.Owner without leaking blank or default keys.
	lookedUp, err := svc.LookupTarget("costco")
	require.NoError(t, err)
	assert.Equal(t, "Erick", lookedUp.ConfiguredOwner)

	setRes, err := svc.Set(t.Context(), "costco", SharedOwnerValue, nil)
	require.NoError(t, err)
	assert.Equal(t, SharedOwnerValue, setRes.ConfiguredOwner)
	assert.Equal(t, SharedOwnerValue, svc.ResolveTargetOwner("costco", "", true))
	assert.Equal(t, "Jane", svc.ResolveTargetOwner("costco", "default", false))

	rowsAfterSet, err := svc.List(testHousehold())
	require.NoError(t, err)
	assert.Equal(t, SharedOwnerValue, rowsAfterSet[0].ConfiguredOwner)
	assert.Equal(t, "Jane", rowsAfterSet[1].ConfiguredOwner)

	clearRes, err := svc.Clear("costco")
	require.NoError(t, err)
	assert.Equal(t, "Erick", clearRes.EffectiveOwner)

	// Service.ResolveTargetOwner matches the distinct rows and handles nil safely.
	var nilSvc *Service
	assert.Equal(t, "", nilSvc.ResolveTargetOwner("costco", "", true))
	assert.Equal(t, "Erick", svc.ResolveTargetOwner("costco", "", true))
	assert.Equal(t, "Jane", svc.ResolveTargetOwner("costco", "default", false))
}

func TestService_UnnamedAmazonWithLegacyBlankAndDefaultAccountOwners(t *testing.T) {
	testenv.Isolate(t)
	dir := t.TempDir()
	ownersPath := filepath.Join(dir, "owners.yaml")

	require.NoError(t, os.WriteFile(ownersPath, []byte(`providers:
  amazon:
    account_owners:
      "": "Erick"
      default: "Shared"
`), 0600))

	baseCfg := &config.Config{
		Providers: config.ProvidersConfig{
			Amazon: config.AmazonConfig{
				CookieFile: filepath.Join(dir, "cookies.json"),
			},
		},
	}
	svc, err := NewService(baseCfg, ownersPath, nil)
	require.NoError(t, err)

	// Displayed row owner and sync resolution for the unnamed Amazon target must match.
	rows, err := svc.List(testHousehold())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "amazon:default", rows[0].Target)
	assert.Equal(t, SharedOwnerValue, rows[0].ConfiguredOwner)
	assert.Equal(t, SharedOwnerValue, svc.ResolveTargetOwner("amazon", "", false))

	// Updating amazon:default updates both the displayed row and sync resolution.
	_, err = svc.Set(t.Context(), rows[0].Target, "Erick", staticHousehold(testHousehold()))
	require.NoError(t, err)
	assert.Equal(t, "Erick", svc.ResolveTargetOwner("amazon", "", false))

	rowsAfterSet, err := svc.List(testHousehold())
	require.NoError(t, err)
	require.Len(t, rowsAfterSet, 1)
	assert.Equal(t, "Erick", rowsAfterSet[0].ConfiguredOwner)

	// Clearing amazon:default clears both default and legacy "" entries in owners.yaml.
	clearRes, err := svc.Clear(rows[0].Target)
	require.NoError(t, err)
	assert.Equal(t, "", clearRes.EffectiveOwner)
	assert.Equal(t, "", svc.ResolveTargetOwner("amazon", "", false))
}

func TestService_ReadersDoNotBlockOnExternalFileLock(t *testing.T) {
	testenv.Isolate(t)
	dir := t.TempDir()
	ownersPath := filepath.Join(dir, "owners.yaml")

	baseCfg := &config.Config{
		Providers: config.ProvidersConfig{
			Walmart: config.WalmartConfig{Owner: "Erick"},
		},
	}
	svc, err := NewService(baseCfg, ownersPath, nil)
	require.NoError(t, err)

	// Hold the sidecar file lock as an external process would.
	unlockExternal, err := procguard.LockSidecar(ownersPath, nil)
	require.NoError(t, err)
	released := false
	defer func() {
		if !released {
			unlockExternal()
		}
	}()

	// Wait until the writer goroutine holds PathMutex (proving it reached LockPath
	// and is now waiting inside LockSidecar on the external lock).
	waitForPathMutexContention := func() {
		t.Helper()
		mu := procguard.PathMutex(ownersPath)
		require.Eventually(t, func() bool {
			if mu.TryLock() {
				mu.Unlock()
				return false
			}
			return true
		}, 2*time.Second, 5*time.Millisecond, "writer did not reach LockPath")
	}

	// Launch a Set mutation that will block waiting on the external file lock.
	setDone := make(chan error, 1)
	go func() {
		_, setErr := svc.Set(context.Background(), "walmart", SharedOwnerValue, nil)
		setDone <- setErr
	}()

	waitForPathMutexContention()

	// Snapshot readers must return immediately without blocking on the file lock.
	readDone := make(chan string, 1)
	go func() {
		eff := svc.EffectiveConfig()
		readDone <- eff.ResolveTargetOwner("walmart", "", false)
	}()
	select {
	case got := <-readDone:
		assert.Equal(t, "Erick", got)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("EffectiveConfig/ResolveTargetOwner blocked while Set waited on external owners.yaml.lock")
	}

	// Verify Set is still waiting on the external lock before releasing it.
	select {
	case setErr := <-setDone:
		t.Fatalf("Set unexpectedly completed before external file lock was released (err=%v)", setErr)
	default:
	}

	unlockExternal()
	released = true

	select {
	case setErr := <-setDone:
		require.NoError(t, setErr)
	case <-time.After(2 * time.Second):
		t.Fatal("Set did not complete after external file lock release")
	}
	assert.Equal(t, SharedOwnerValue, svc.ResolveTargetOwner("walmart", "", false))

	// Verify Clear also keeps snapshot readers unblocked while waiting on external lock.
	unlockExternal2, err := procguard.LockSidecar(ownersPath, nil)
	require.NoError(t, err)
	released2 := false
	defer func() {
		if !released2 {
			unlockExternal2()
		}
	}()

	clearDone := make(chan error, 1)
	go func() {
		_, clearErr := svc.Clear("walmart")
		clearDone <- clearErr
	}()
	waitForPathMutexContention()

	readClearDone := make(chan string, 1)
	go func() {
		readClearDone <- svc.ResolveTargetOwner("walmart", "", false)
	}()
	select {
	case got := <-readClearDone:
		assert.Equal(t, SharedOwnerValue, got)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("ResolveTargetOwner blocked while Clear waited on external owners.yaml.lock")
	}

	unlockExternal2()
	released2 = true

	select {
	case clearErr := <-clearDone:
		require.NoError(t, clearErr)
	case <-time.After(2 * time.Second):
		t.Fatal("Clear did not complete after external file lock release")
	}
	assert.Equal(t, "Erick", svc.ResolveTargetOwner("walmart", "", false))
}

func TestService_SetRejectsEnvKeyCollisionWithoutCorruptingFile(t *testing.T) {
	testenv.Isolate(t)
	dir := t.TempDir()
	ownersPath := filepath.Join(dir, "owners.yaml")
	t.Setenv("OWNER_ACCOUNT", "wife")

	original := "providers:\n  amazon:\n    account_owners:\n      ${OWNER_ACCOUNT}: \"Erick\"\n"
	require.NoError(t, os.WriteFile(ownersPath, []byte(original), 0600))

	svc, err := NewService(&config.Config{}, ownersPath, nil)
	require.NoError(t, err)
	assert.Equal(t, "Erick", svc.ResolveTargetOwner("amazon", "wife", false))

	_, err = svc.Set(t.Context(), "amazon:wife", SharedOwnerValue, nil)
	require.Error(t, err)
	assert.Equal(t, "Erick", svc.ResolveTargetOwner("amazon", "wife", false), "live snapshot must stay unchanged on rejected update")

	after, readErr := os.ReadFile(ownersPath)
	require.NoError(t, readErr)
	assert.Equal(t, original, string(after), "owners.yaml must remain valid and unmodified")
}
