package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
)

func TestProvidersHandler_List(t *testing.T) {
	t.Run("returns 503 when discovery or config is nil", func(t *testing.T) {
		for _, h := range []*ProvidersHandler{
			NewProvidersHandler(nil, nil, nil),
			NewProvidersHandler(&config.Config{}, nil, nil),
			NewProvidersHandler(nil, func(*config.Config) (targets.Discovery, error) { return targets.Discovery{}, nil }, nil),
		} {
			rec := httptest.NewRecorder()
			h.List(rec, httptest.NewRequest(http.MethodGet, "/api/providers", nil))
			assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code)
		}
	})

	t.Run("returns 500 on discovery error or invalid configured account", func(t *testing.T) {
		hErr := NewProvidersHandler(&config.Config{}, func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{}, errors.New("fs error")
		}, nil)
		rec := httptest.NewRecorder()
		hErr.List(rec, httptest.NewRequest(http.MethodGet, "/api/providers", nil))
		assert.Equal(t, http.StatusInternalServerError, rec.Code)

		badCfg := &config.Config{
			Providers: config.ProvidersConfig{
				Amazon: config.AmazonConfig{Accounts: []string{"../evil"}},
			},
		}
		hBad := NewProvidersHandler(badCfg, func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{}, nil
		}, nil)
		recBad := httptest.NewRecorder()
		hBad.List(recBad, httptest.NewRequest(http.MethodGet, "/api/providers", nil))
		assert.Equal(t, http.StatusInternalServerError, recBad.Code)
	})

	t.Run("lists providers in canonical order with accounts, owners, limits, and statuses", func(t *testing.T) {
		disabled := false
		cfg := &config.Config{
			Providers: config.ProvidersConfig{
				Costco: config.CostcoConfig{
					LookbackDays: 21,
					MaxOrders:    5,
					Owner:        "Shared",
				},
				Walmart: config.WalmartConfig{
					Enabled:      &disabled,
					LookbackDays: 10,
				},
				Amazon: config.AmazonConfig{
					Accounts:     []string{"default", "wife"},
					LookbackDays: 30,
					Owner:        "Alice",
					AccountOwners: map[string]string{
						"wife": "Bob",
					},
				},
				Target: config.TargetConfig{
					LookbackDays: 7,
					Owner:        "Alice",
				},
			},
		}

		disc := targets.Discovery{
			CostcoAccounts: []string{""},
			HasWalmart:     true, // creds exist on disk even though disabled in config
			AmazonAccounts: []string{"default"},
			AmazonAccountHas: func(acct string) (bool, string) {
				if acct == "default" {
					return true, "~/.amazon-go/cookies-default.json"
				}
				return false, "~/.amazon-go/cookies-wife.json not found"
			},
			TargetAccounts: []string{"default"},
			HasHomeDepot:   false,
		}

		h := NewProvidersHandler(cfg, func(*config.Config) (targets.Discovery, error) { return disc, nil }, nil)
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/providers", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.ProvidersResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		require.Equal(t, 6, resp.Count)
		require.Len(t, resp.Providers, 6)

		// Canonical targets.AllProviders order: costco, walmart, amazon (2 accounts), target, homedepot.
		assert.Equal(t, "costco", resp.Providers[0].Provider)
		assert.Equal(t, "costco", resp.Providers[0].Target)
		assert.True(t, resp.Providers[0].SupportsAccounts)
		assert.True(t, resp.Providers[0].Enabled)
		assert.True(t, resp.Providers[0].Configured)
		assert.Equal(t, "configured", resp.Providers[0].Status)
		assert.Equal(t, 21, resp.Providers[0].LookbackDays)
		assert.Equal(t, 5, resp.Providers[0].MaxOrders)
		assert.Equal(t, "Shared", resp.Providers[0].Owner)
		assert.Empty(t, resp.Providers[0].FixHint)

		assert.Equal(t, "walmart", resp.Providers[1].Provider)
		assert.False(t, resp.Providers[1].Enabled)
		assert.True(t, resp.Providers[1].Configured)
		assert.Equal(t, "disabled", resp.Providers[1].Status)
		assert.Equal(t, 10, resp.Providers[1].LookbackDays)
		assert.Equal(t, "disabled in config", resp.Providers[1].Detail)
		assert.Empty(t, resp.Providers[1].FixHint)

		assert.Equal(t, "amazon", resp.Providers[2].Provider)
		assert.Equal(t, "default", resp.Providers[2].Account)
		assert.Equal(t, "amazon:default", resp.Providers[2].Target)
		assert.True(t, resp.Providers[2].SupportsAccounts)
		assert.True(t, resp.Providers[2].Configured)
		assert.Equal(t, "configured", resp.Providers[2].Status)
		assert.Equal(t, "Alice", resp.Providers[2].Owner)

		assert.Equal(t, "amazon", resp.Providers[3].Provider)
		assert.Equal(t, "wife", resp.Providers[3].Account)
		assert.Equal(t, "amazon:wife", resp.Providers[3].Target)
		assert.False(t, resp.Providers[3].Configured)
		assert.Equal(t, "not_configured", resp.Providers[3].Status)
		assert.Equal(t, "Bob", resp.Providers[3].Owner)
		assert.Contains(t, resp.Providers[3].FixHint, "itemize amazon setup -account wife")

		assert.Equal(t, "target", resp.Providers[4].Provider)
		assert.Equal(t, "default", resp.Providers[4].Account)
		assert.Equal(t, "target:default", resp.Providers[4].Target)
		assert.True(t, resp.Providers[4].SupportsAccounts)
		assert.True(t, resp.Providers[4].Configured)
		assert.Equal(t, "configured", resp.Providers[4].Status)

		assert.Equal(t, "homedepot", resp.Providers[5].Provider)
		assert.Equal(t, "homedepot", resp.Providers[5].Target)
		assert.True(t, resp.Providers[5].Enabled)
		assert.False(t, resp.Providers[5].Configured)
		assert.Equal(t, "not_configured", resp.Providers[5].Status)
		assert.Equal(t, targets.DefaultLookbackDays, resp.Providers[5].LookbackDays)
		assert.NotEmpty(t, resp.Providers[5].FixHint)
	})

	t.Run("redacts absolute home-directory paths and secrets from detail and fix_hint", func(t *testing.T) {
		fakeHome := filepath.Join(t.TempDir(), "home-user")
		t.Setenv("HOME", fakeHome)
		t.Setenv("USERPROFILE", fakeHome)

		amzCookie := filepath.Join(fakeHome, ".amazon-go", "cookies.json")
		cfg := &config.Config{
			Providers: config.ProvidersConfig{
				Costco: config.CostcoConfig{Accounts: []string{"partner"}},
				Amazon: config.AmazonConfig{CookieFile: amzCookie},
			},
		}
		disc := targets.Discovery{
			CostcoAccountHas: func(string) (bool, string) {
				return false, filepath.Join(fakeHome, ".costco", "accounts", "partner", "tokens.json") + " unreadable: refresh_token=rt_secret123"
			},
			WalmartDetail: filepath.Join(fakeHome, ".walmart-api", "cookies.json") + " missing session_id=wmsecret456",
			AmazonAccountHas: func(string) (bool, string) {
				return false, amzCookie + " not found"
			},
		}

		h := NewProvidersHandler(cfg, func(*config.Config) (targets.Discovery, error) { return disc, nil }, nil)
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/providers", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		var resp dto.ProvidersResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		require.Len(t, resp.Providers, 5)

		var foundAmazonPath bool
		wantAmazonPath := "~/" + filepath.Join(".amazon-go", "cookies.json")
		for _, p := range resp.Providers {
			for _, field := range []string{p.Detail, p.FixHint} {
				assert.NotContains(t, field, fakeHome, "provider=%s leaked HOME", p.Provider)
				assert.NotContains(t, field, "rt_secret123", "provider=%s leaked refresh token", p.Provider)
				assert.NotContains(t, field, "wmsecret456", "provider=%s leaked session cookie", p.Provider)
			}
			if p.Provider == targets.ProviderAmazon && strings.Contains(p.Detail, wantAmazonPath) {
				foundAmazonPath = true
			}
		}
		assert.True(t, foundAmazonPath, "expected decoded Amazon detail to contain %q", wantAmazonPath)
	})

	t.Run("disabled providers validate discovered credentials and reject empty named files", func(t *testing.T) {
		disabled := false
		cfg := &config.Config{
			Providers: config.ProvidersConfig{
				Costco:    config.CostcoConfig{Enabled: &disabled},
				Walmart:   config.WalmartConfig{Enabled: &disabled},
				Amazon:    config.AmazonConfig{Enabled: &disabled},
				Target:    config.TargetConfig{Enabled: &disabled},
				HomeDepot: config.HomeDepotConfig{Enabled: &disabled},
			},
		}
		disc := targets.Discovery{
			CostcoAccounts: []string{""},
			HasWalmart:     false,
			AmazonAccounts: []string{"wife"},
			AmazonAccountHas: func(string) (bool, string) {
				return false, "~/.amazon-go/cookies-wife.json is empty"
			},
			TargetAccounts: []string{"personal"},
			TargetAccountHas: func(string) (bool, string) {
				return false, "~/.itemize/target/session-personal.json is empty"
			},
			HasHomeDepot: true,
		}
		h := NewProvidersHandler(cfg, func(*config.Config) (targets.Discovery, error) { return disc, nil }, nil)
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/providers", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var resp dto.ProvidersResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		require.Len(t, resp.Providers, 5)
		wantConfigured := []bool{true, false, false, false, true}
		for i, want := range wantConfigured {
			assert.Equal(t, "disabled", resp.Providers[i].Status)
			assert.False(t, resp.Providers[i].Enabled)
			assert.Equal(t, want, resp.Providers[i].Configured, "provider=%s", resp.Providers[i].Provider)
		}
	})

	t.Run("disabled multi-account provider resolves owner using configured default account_name", func(t *testing.T) {
		disabled := false
		cfg := &config.Config{
			Providers: config.ProvidersConfig{
				Amazon: config.AmazonConfig{
					Enabled:       &disabled,
					AccountName:   "wife",
					AccountOwners: map[string]string{"default": "Erick", "wife": "Jane"},
				},
			},
		}
		h := NewProvidersHandler(cfg, func(*config.Config) (targets.Discovery, error) { return targets.Discovery{}, nil }, nil)
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/providers", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var resp dto.ProvidersResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		var amazonEntry *dto.ProviderTargetResponse
		for i := range resp.Providers {
			if resp.Providers[i].Provider == targets.ProviderAmazon {
				amazonEntry = &resp.Providers[i]
				break
			}
		}
		require.NotNil(t, amazonEntry)
		assert.Equal(t, "disabled", amazonEntry.Status)
		assert.Equal(t, "Jane", amazonEntry.Owner)
	})

	t.Run("effectiveCfg overrides static config owners", func(t *testing.T) {
		cfg := &config.Config{
			Providers: config.ProvidersConfig{
				Walmart: config.WalmartConfig{Owner: "OldOwner"},
			},
		}
		liveCfg := &config.Config{
			Providers: config.ProvidersConfig{
				Walmart: config.WalmartConfig{Owner: "LiveOwner"},
			},
		}
		disc := targets.Discovery{HasWalmart: true}
		h := NewProvidersHandler(cfg, func(*config.Config) (targets.Discovery, error) { return disc, nil }, func() *config.Config {
			return liveCfg
		})
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/providers", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var resp dto.ProvidersResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		var walmartOwner string
		for _, p := range resp.Providers {
			if p.Provider == targets.ProviderWalmart {
				walmartOwner = p.Owner
			}
		}
		assert.Equal(t, "LiveOwner", walmartOwner)
	})

	t.Run("nil live effectiveCfg falls back to static config", func(t *testing.T) {
		cfg := &config.Config{
			Providers: config.ProvidersConfig{
				Walmart: config.WalmartConfig{Owner: "StaticOwner"},
			},
		}
		disc := targets.Discovery{HasWalmart: true}
		h := NewProvidersHandler(cfg, func(*config.Config) (targets.Discovery, error) { return disc, nil }, func() *config.Config {
			return nil
		})
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/providers", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var resp dto.ProvidersResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		var walmartOwner string
		for _, p := range resp.Providers {
			if p.Provider == targets.ProviderWalmart {
				walmartOwner = p.Owner
			}
		}
		assert.Equal(t, "StaticOwner", walmartOwner)
	})

	t.Run("legacy unnamed Costco target resolves default owner even when AccountName is set", func(t *testing.T) {
		cfg := &config.Config{
			Providers: config.ProvidersConfig{
				Costco: config.CostcoConfig{
					AccountName: "partner",
					Accounts:    []string{"default", "partner"},
					AccountOwners: map[string]string{
						"default": "Erick",
						"partner": "Jane",
					},
				},
			},
		}
		disc := targets.Discovery{CostcoAccounts: []string{"", "partner"}}
		h := NewProvidersHandler(cfg, func(*config.Config) (targets.Discovery, error) { return disc, nil }, nil)
		rec := httptest.NewRecorder()
		h.List(rec, httptest.NewRequest(http.MethodGet, "/api/providers", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var resp dto.ProvidersResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		costcoOwners := make(map[string]string)
		for _, p := range resp.Providers {
			if p.Provider == targets.ProviderCostco {
				costcoOwners[p.DisplayName] = p.Owner
			}
		}
		assert.Equal(t, "Erick", costcoOwners["Costco (default)"])
		assert.Equal(t, "Jane", costcoOwners["Costco (partner)"])
	})
}
