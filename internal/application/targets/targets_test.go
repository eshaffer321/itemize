package targets

import (
	"testing"

	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func boolPtr(v bool) *bool { return &v }
func intPtr(v int) *int    { return &v }

func TestParseFilter_Validation(t *testing.T) {
	t.Run("rejects unknown provider", func(t *testing.T) {
		_, err := ParseFilter("costc", "", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `unknown target "costc"`)
		assert.Contains(t, err.Error(), "costco, walmart, amazon, target, homedepot")
	})

	t.Run("rejects core name when allowCore is false", func(t *testing.T) {
		_, err := ParseFilter("monarch", "", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `unknown target "monarch"`)
	})

	t.Run("accepts core name when allowCore is true", func(t *testing.T) {
		f, err := ParseFilter("monarch,costco,amazon:wife", "walmart", true)
		require.NoError(t, err)
		assert.True(t, f.IncludesCore(CoreMonarch))
		assert.False(t, f.IncludesCore(CoreStorage))
		assert.False(t, f.IncludesCore(CoreCategorizer))
		assert.True(t, f.IncludesAnyProvider())
	})

	t.Run("rejects account on single-account provider or core check", func(t *testing.T) {
		_, err := ParseFilter("costco:main", "", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not support named accounts")

		_, err = ParseFilter("monarch:main", "", true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not accept an account")

		_, err = ParseFilter("amazon:", "", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot be empty")

		_, err = ParseFilter("amazon:../bad", "", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid account name")
	})
}

func TestResolve_ZeroConfigDiscoveryAndSkips(t *testing.T) {
	cfg := &config.Config{}
	cfg.Providers.Costco.LookbackDays = 7
	cfg.Providers.Amazon.LookbackDays = 21
	cfg.Providers.Walmart.Enabled = boolPtr(false)

	disc := Discovery{
		HasCostco:      true,
		HasWalmart:     false,
		WalmartDetail:  "~/.walmart-api/cookies.json not found",
		AmazonAccounts: []string{"personal", "wife"},
		TargetAccounts: nil,
	}

	runnable, skipped, err := Resolve(cfg, disc, Filter{}, nil, nil)
	require.NoError(t, err)

	require.Len(t, runnable, 3)
	assert.Equal(t, "Costco", runnable[0].DisplayName)
	assert.Equal(t, 7, runnable[0].LookbackDays)
	assert.True(t, runnable[0].Configured)

	assert.Equal(t, "Amazon (personal)", runnable[1].DisplayName)
	assert.Equal(t, "personal", runnable[1].Account)
	assert.Equal(t, 21, runnable[1].LookbackDays)

	assert.Equal(t, "Amazon (wife)", runnable[2].DisplayName)
	assert.Equal(t, "wife", runnable[2].Account)

	require.Len(t, skipped, 3)
	assert.Equal(t, ProviderWalmart, skipped[0].Provider)
	assert.Equal(t, SkipDisabled, skipped[0].Reason)
	assert.Equal(t, ProviderTarget, skipped[1].Provider)
	assert.Equal(t, SkipNotConfigured, skipped[1].Reason)
	assert.Equal(t, ProviderHomeDepot, skipped[2].Provider)
	assert.Equal(t, SkipNotConfigured, skipped[2].Reason)
}

func TestResolve_ExplicitTargetsAndConfigPrecedence(t *testing.T) {
	cfg := &config.Config{}
	cfg.Providers.Amazon.Accounts = []string{"personal", "missing-acct"}
	cfg.Providers.Amazon.AccountName = "ignored-when-accounts-set"

	disc := Discovery{
		HasCostco:      false,
		AmazonAccounts: []string{"personal"},
		TargetAccounts: []string{"default"},
	}

	// Config Accounts list is explicit: missing-acct stays in runnable with Configured=false
	runnable, skipped, err := Resolve(cfg, disc, Filter{}, intPtr(30), intPtr(5))
	require.NoError(t, err)

	require.Len(t, runnable, 3)
	assert.Equal(t, "Amazon (personal)", runnable[0].DisplayName)
	assert.True(t, runnable[0].Configured)
	assert.True(t, runnable[0].Explicit)
	assert.Equal(t, 30, runnable[0].LookbackDays)
	assert.Equal(t, 5, runnable[0].MaxOrders)

	assert.Equal(t, "Amazon (missing-acct)", runnable[1].DisplayName)
	assert.False(t, runnable[1].Configured)
	assert.True(t, runnable[1].Explicit)
	assert.Contains(t, runnable[1].UnconfiguredDetail, "cookies-missing-acct.json not found")

	assert.Equal(t, "Target (default)", runnable[2].DisplayName)
	assert.True(t, runnable[2].Configured)

	// Costco, Walmart, and Home Depot were unconfigured and not explicit -> skipped
	require.Len(t, skipped, 3)
	assert.Equal(t, ProviderCostco, skipped[0].Provider)
	assert.Equal(t, SkipNotConfigured, skipped[0].Reason)
}

func TestResolve_IncludeAndExcludeFilters(t *testing.T) {
	cfg := &config.Config{}
	disc := Discovery{
		HasCostco:      false,
		AmazonAccounts: []string{"", "personal", "wife"},
		TargetAccounts: []string{"default"},
	}

	// Explicit -providers costco,amazon:default,amazon:wife with -exclude amazon:wife
	filter, err := ParseFilter("costco,amazon:default,amazon:wife", "amazon:wife", false)
	require.NoError(t, err)

	runnable, _, err := Resolve(cfg, disc, filter, nil, nil)
	require.NoError(t, err)

	require.Len(t, runnable, 2)
	// Explicit costco without credentials stays in runnable (Explicit=true, Configured=false) so caller surfaces error!
	assert.Equal(t, ProviderCostco, runnable[0].Provider)
	assert.True(t, runnable[0].Explicit)
	assert.False(t, runnable[0].Configured)

	// amazon:default maps to "" when default cookies.json exists on disk
	assert.Equal(t, ProviderAmazon, runnable[1].Provider)
	assert.Equal(t, "", runnable[1].Account)
	assert.Equal(t, "Amazon (default)", runnable[1].DisplayName)
	assert.True(t, runnable[1].Configured)
}

func TestFixCommand(t *testing.T) {
	assert.Equal(t, "itemize amazon setup -account wife", FixCommand("amazon", "wife", ""))
	assert.Contains(t, FixCommand("amazon", "", ""), "itemize amazon setup -account <name>")
	assert.Contains(t, FixCommand("amazon", "", ""), "cookies.json")
	assert.Equal(t, `itemize amazon setup -account default -cookie-file "/tmp/amz.json"`, FixCommand("amazon", "", "/tmp/amz.json"))
	assert.Equal(t, "itemize target set-session -account default", FixCommand("target", "", ""))
	assert.Equal(t, "itemize target set-session -account partner", FixCommand("target", "partner", ""))
	assert.Equal(t, "itemize connect costco", FixCommand("costco", "", ""))
	assert.Equal(t, "itemize connect walmart", FixCommand("walmart", "", ""))
}

func TestResolve_CookieFileAndAccountNameAndDisplayAccount(t *testing.T) {
	cfg := &config.Config{}
	cfg.Providers.Amazon.CookieFile = "/tmp/custom-cookies.json"
	cfg.Providers.Target.AccountName = "partner"

	disc := Discovery{
		HasWalmart: true,
		AmazonAccountHas: func(account string) (bool, string) {
			return account == "", ""
		},
		TargetAccountHas: func(account string) (bool, string) {
			return account == "partner", ""
		},
	}

	runnable, skipped, err := Resolve(cfg, disc, Filter{}, nil, nil)
	require.NoError(t, err)
	require.Len(t, runnable, 3)
	assert.Equal(t, "Walmart", runnable[0].DisplayName)
	assert.Equal(t, "", runnable[0].DisplayAccount())
	assert.Equal(t, "Amazon (default)", runnable[1].DisplayName)
	assert.Equal(t, "default", runnable[1].DisplayAccount())
	assert.Equal(t, "Target (partner)", runnable[2].DisplayName)
	assert.Equal(t, "partner", runnable[2].DisplayAccount())
	require.Len(t, skipped, 2)
	assert.Equal(t, ProviderCostco, skipped[0].Provider)
	assert.Equal(t, ProviderHomeDepot, skipped[1].Provider)

	// Invalid account name in config.yaml returns error
	badCfg := &config.Config{}
	badCfg.Providers.Amazon.Accounts = []string{"wife.bak"}
	_, _, err = Resolve(badCfg, Discovery{}, Filter{}, nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid amazon account name")
}

func TestResolve_HomeDepot(t *testing.T) {
	t.Run("runnable when cookies present, honoring config limits", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Providers.HomeDepot.LookbackDays = 21
		cfg.Providers.HomeDepot.MaxOrders = 3
		runnable, _, err := Resolve(cfg, Discovery{HasHomeDepot: true}, Filter{}, nil, nil)
		require.NoError(t, err)
		var hd *Target
		for i := range runnable {
			if runnable[i].Provider == ProviderHomeDepot {
				hd = &runnable[i]
			}
		}
		require.NotNil(t, hd)
		assert.Equal(t, "Home Depot", hd.DisplayName)
		assert.Equal(t, 21, hd.LookbackDays)
		assert.Equal(t, 3, hd.MaxOrders)
	})

	t.Run("skipped when disabled", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Providers.HomeDepot.Enabled = boolPtr(false)
		_, skipped, err := Resolve(cfg, Discovery{HasHomeDepot: true}, Filter{}, nil, nil)
		require.NoError(t, err)
		assert.Contains(t, skipped, SkippedTarget{Provider: ProviderHomeDepot, DisplayName: "Home Depot", Reason: SkipDisabled})
	})

	t.Run("skipped when cookies missing", func(t *testing.T) {
		_, skipped, err := Resolve(&config.Config{}, Discovery{}, Filter{}, nil, nil)
		require.NoError(t, err)
		found := false
		for _, s := range skipped {
			if s.Provider == ProviderHomeDepot {
				found = true
				assert.Equal(t, SkipNotConfigured, s.Reason)
				assert.Contains(t, s.Detail, "homedepot-api")
			}
		}
		assert.True(t, found)
	})

	t.Run("filter accepts homedepot but no accounts", func(t *testing.T) {
		_, err := ParseFilter("homedepot", "", false)
		require.NoError(t, err)
		_, err = ParseFilter("homedepot:main", "", false)
		require.Error(t, err)
	})
}

func TestResolve_AmazonDuplicateDefaultLabel(t *testing.T) {
	t.Run("disambiguates legacy cookies.json when cookies-default.json also exists", func(t *testing.T) {
		runnable, _, err := Resolve(&config.Config{}, Discovery{
			AmazonAccounts: []string{"", "default", "wife"},
		}, Filter{}, nil, nil)
		require.NoError(t, err)
		require.Len(t, runnable, 3)

		assert.Equal(t, "", runnable[0].Account)
		assert.Equal(t, "Amazon (cookies.json)", runnable[0].DisplayName)
		assert.Equal(t, "default", runnable[1].Account)
		assert.Equal(t, "Amazon (default)", runnable[1].DisplayName)
		assert.Equal(t, "wife", runnable[2].Account)
		assert.Equal(t, "Amazon (wife)", runnable[2].DisplayName)
	})

	t.Run("keeps Amazon (default) when only one default file exists", func(t *testing.T) {
		for _, accts := range [][]string{{""}, {"default"}} {
			runnable, _, err := Resolve(&config.Config{}, Discovery{
				AmazonAccounts: accts,
			}, Filter{}, nil, nil)
			require.NoError(t, err)
			require.Len(t, runnable, 1)
			assert.Equal(t, "Amazon (default)", runnable[0].DisplayName)
		}
	})
}

func TestResolveDefaultAccount(t *testing.T) {
	t.Run("amazon", func(t *testing.T) {
		cfgWithName := &config.Config{}
		cfgWithName.Providers.Amazon.AccountName = " wife "

		assert.Equal(t, "personal", config.ResolveDefaultAccount(cfgWithName, ProviderAmazon, " personal "))
		assert.Equal(t, "wife", config.ResolveDefaultAccount(cfgWithName, ProviderAmazon, ""))
		assert.Equal(t, "", config.ResolveDefaultAccount(&config.Config{}, ProviderAmazon, ""))
		assert.Equal(t, "", config.ResolveDefaultAccount(nil, ProviderAmazon, ""))
	})

	t.Run("target", func(t *testing.T) {
		cfgWithName := &config.Config{}
		cfgWithName.Providers.Target.AccountName = " wife "

		assert.Equal(t, "personal", config.ResolveDefaultAccount(cfgWithName, ProviderTarget, " personal "))
		assert.Equal(t, "wife", config.ResolveDefaultAccount(cfgWithName, ProviderTarget, ""))
		assert.Equal(t, "default", config.ResolveDefaultAccount(&config.Config{}, ProviderTarget, ""))
		assert.Equal(t, "default", config.ResolveDefaultAccount(nil, ProviderTarget, ""))
	})

	t.Run("other providers return trimmed account verbatim", func(t *testing.T) {
		assert.Equal(t, "", config.ResolveDefaultAccount(&config.Config{}, ProviderWalmart, "  "))
		assert.Equal(t, "extra", config.ResolveDefaultAccount(&config.Config{}, ProviderCostco, " extra "))
	})
}

func TestProviderHelpers(t *testing.T) {
	assert.True(t, SupportsAccounts(ProviderAmazon))
	assert.True(t, SupportsAccounts(ProviderTarget))
	assert.False(t, SupportsAccounts(ProviderCostco))
	assert.False(t, SupportsAccounts(ProviderWalmart))
	assert.False(t, SupportsAccounts(ProviderHomeDepot))

	assert.Equal(t, "costco", TargetKey(ProviderCostco, ""))
	assert.Equal(t, "amazon:wife", TargetKey(ProviderAmazon, "wife"))

	cfg := &config.Config{}
	cfg.Providers.Amazon.CookieFile = "/amz.json"
	cfg.Providers.HomeDepot.CookieFile = "/hd.json"
	assert.Equal(t, "/hd.json", FixCookieFile(cfg, ProviderHomeDepot))
	assert.Equal(t, "/amz.json", FixCookieFile(cfg, ProviderAmazon))
	assert.Equal(t, "", FixCookieFile(nil, ProviderAmazon))

	disabled := false
	cfg.Providers.Walmart.Enabled = &disabled
	assert.False(t, IsProviderEnabled(cfg, ProviderWalmart))
	assert.True(t, IsProviderEnabled(cfg, ProviderCostco))
	assert.False(t, IsProviderEnabled(nil, ProviderCostco))
	assert.False(t, IsProviderEnabled(cfg, "unknown"))

	cfg.Providers.Costco.LookbackDays = 21
	cfg.Providers.Costco.MaxOrders = 5
	days, maxOrders := ResolveLimits(cfg, ProviderCostco, nil, nil)
	assert.Equal(t, 21, days)
	assert.Equal(t, 5, maxOrders)

	defDays, defMax := ResolveLimits(nil, ProviderWalmart, nil, nil)
	assert.Equal(t, DefaultLookbackDays, defDays)
	assert.Equal(t, 0, defMax)

	discValid := Discovery{
		HasCostco:      true,
		HasWalmart:     false,
		HasHomeDepot:   true,
		AmazonAccounts: []string{"default"},
		TargetAccounts: []string{"personal"},
	}
	assert.True(t, discValid.HasCredentials(ProviderCostco))
	assert.False(t, discValid.HasCredentials(ProviderWalmart))
	assert.True(t, discValid.HasCredentials(ProviderHomeDepot))
	assert.True(t, discValid.HasCredentials(ProviderAmazon))
	assert.True(t, discValid.HasCredentials(ProviderTarget))
	assert.False(t, discValid.HasCredentials("unknown"))

	discEmptyNamed := Discovery{
		AmazonAccounts:   []string{"wife"},
		AmazonAccountHas: func(string) (bool, string) { return false, "empty" },
		TargetAccounts:   []string{"personal"},
		TargetAccountHas: func(string) (bool, string) { return false, "empty" },
	}
	assert.False(t, discEmptyNamed.HasCredentials(ProviderAmazon))
	assert.False(t, discEmptyNamed.HasCredentials(ProviderTarget))

	assert.True(t, IsProviderEnabled(cfg, "Home Depot"))
	assert.Equal(t, "/hd.json", FixCookieFile(cfg, "Home Depot"))
	assert.True(t, discValid.HasCredentials("Home Depot"))
}

func TestParseFilterList(t *testing.T) {
	t.Run("empty slices return empty filter", func(t *testing.T) {
		f, err := ParseFilterList(nil, nil, false)
		require.NoError(t, err)
		assert.Empty(t, f.Include)
		assert.Empty(t, f.Exclude)
	})

	t.Run("parses trimmed valid specs across include and exclude", func(t *testing.T) {
		f, err := ParseFilterList([]string{" Costco ", "amazon:wife"}, []string{"walmart"}, false)
		require.NoError(t, err)
		assert.Equal(t, []Spec{
			{Name: ProviderCostco},
			{Name: ProviderAmazon, Account: "wife", HasAccount: true},
		}, f.Include)
		assert.Equal(t, []Spec{{Name: ProviderWalmart}}, f.Exclude)
	})

	t.Run("honors allowCore flag", func(t *testing.T) {
		f, err := ParseFilterList([]string{"storage"}, nil, true)
		require.NoError(t, err)
		assert.Equal(t, []Spec{{Name: CoreStorage}}, f.Include)

		_, err = ParseFilterList([]string{"storage"}, nil, false)
		require.Error(t, err)
	})

	t.Run("rejects empty, comma-containing, and invalid specs", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			include []string
			exclude []string
		}{
			{"empty include entry", []string{"costco", "  "}, nil},
			{"comma-only include entry", []string{","}, nil},
			{"embedded comma include entry", []string{"costco,walmart"}, nil},
			{"unknown include target", []string{"unknown"}, nil},
			{"empty exclude entry", nil, []string{""}},
			{"comma-only exclude entry", nil, []string{" , "}},
			{"embedded comma exclude entry", nil, []string{"costco,walmart"}},
			{"unknown exclude target", nil, []string{"unknown"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ParseFilterList(tc.include, tc.exclude, false)
				require.Error(t, err)
			})
		}
	})
}

func TestParseSingleSpec(t *testing.T) {
	t.Run("accepts single provider, account, and optional core targets", func(t *testing.T) {
		spec, err := ParseSingleSpec("  WALMART ", false)
		require.NoError(t, err)
		assert.Equal(t, Spec{Name: ProviderWalmart}, spec)

		spec, err = ParseSingleSpec("amazon:wife", false)
		require.NoError(t, err)
		assert.Equal(t, Spec{Name: ProviderAmazon, Account: "wife", HasAccount: true}, spec)

		spec, err = ParseSingleSpec("monarch", true)
		require.NoError(t, err)
		assert.Equal(t, Spec{Name: CoreMonarch}, spec)
	})

	t.Run("rejects empty, multi-target, unknown, or disallowed core inputs", func(t *testing.T) {
		for _, bad := range []string{
			"",
			"   ",
			"walmart,costco",
			"walmart,",
			",walmart",
			"monarch",
			"unknown",
			"amazon:",
			"costco:main",
		} {
			_, err := ParseSingleSpec(bad, false)
			require.Error(t, err, "input=%q", bad)
		}
	})
}
