package doctor

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/credentials"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRun_FullDeterministicOrderSummaryAndSharedMonarchCall(t *testing.T) {
	cfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: "monarch_sync.db"},
		Categorizer: config.CategorizerConfig{
			Rules: []config.CategorizationRule{
				{Contains: "dog food", Category: "Pets"},
				{Exact: "KS BATH TISSUE", Provider: "costco", Category: "Home & Garden"},
			},
		},
	}

	var monarchCalls atomic.Int32
	deps := Deps{
		CheckStorage: func(_ context.Context, _ *config.Config) (StorageStatus, error) {
			return StorageStatus{DatabasePath: "monarch_sync.db", CachedItems: 39, CacheEnabled: true}, nil
		},
		CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (MonarchStatus, error) {
			monarchCalls.Add(1)
			return MonarchStatus{
				TotalCategories: 46,
				EligibleCategories: []categorizer.Category{
					{ID: "1", Name: "Pets"},
					{ID: "2", Name: "Home & Garden"},
				},
			}, nil
		},
		CheckLLM: func(_ context.Context, _ *config.Config, _ bool) (LLMStatus, error) {
			return LLMStatus{Provider: "openai", Model: "gpt-6-luna"}, nil
		},
		Discover: func(_ *config.Config) (targets.Discovery, error) {
			return targets.Discovery{
				CostcoAccounts: []string{""},
				HasWalmart:     false,
				WalmartDetail:  "~/.walmart-api/cookies.json not found",
				AmazonAccounts: []string{"personal", "wife"},
				TargetAccounts: []string{"default"},
			}, nil
		},
		CheckProvider: func(_ context.Context, _ *config.Config, target targets.Target, _ bool) ProviderOutcome {
			switch target.DisplayName {
			case "Costco (default)":
				return ProviderOutcome{Status: StatusOK, Detail: "valid · token expires in 59m"}
			case "Amazon (personal)":
				return ProviderOutcome{Status: StatusOK, Detail: "valid"}
			case "Amazon (wife)":
				return ProviderOutcome{
					Status: StatusFail,
					Detail: "cookies expired or sign-in page returned",
					Fix:    "itemize amazon setup -account wife",
				}
			case "Target (default)":
				return ProviderOutcome{
					Status: StatusWarn,
					Detail: "access token expired 2h ago",
					Fix:    "itemize target refresh -account default",
				}
			default:
				return ProviderOutcome{Status: StatusFail, Detail: "unexpected target"}
			}
		},
	}

	report, err := Run(context.Background(), cfg, deps, Options{Timeout: 5 * time.Second})
	require.NoError(t, err)
	assert.Equal(t, int32(1), monarchCalls.Load(), "Monarch categories must be fetched only once across Monarch + Categorizer checks")

	require.Len(t, report.Checks, 9)
	names := make([]string, len(report.Checks))
	for i, c := range report.Checks {
		names[i] = c.Name
	}
	assert.Equal(t, []string{
		"Storage",
		"Monarch",
		"Categorizer",
		"Costco (default)",
		"Walmart",
		"Amazon (personal)",
		"Amazon (wife)",
		"Target (default)",
		"Home Depot",
	}, names)

	assert.Equal(t, "openai (gpt-6-luna) · 2 rules valid", report.Checks[2].Detail)
	assert.Equal(t, StatusSkip, report.Checks[4].Status)
	assert.Contains(t, report.Checks[4].Detail, "not configured")
	assert.Equal(t, StatusFail, report.Checks[6].Status)
	assert.Equal(t, "itemize amazon setup -account wife", report.Checks[6].Fix)
	assert.Equal(t, StatusWarn, report.Checks[7].Status)
	assert.Equal(t, "itemize target refresh -account default", report.Checks[7].Fix)

	assert.Equal(t, StatusSkip, report.Checks[8].Status)

	assert.Equal(t, Summary{OK: 5, Warn: 1, Failed: 1, Skipped: 2}, report.Summary)
	assert.True(t, report.HasFailures())
}

func TestRun_InvalidRuleCategoryWarnsAndSyntaxErrorFails(t *testing.T) {
	t.Run("unknown rule category emits warning", func(t *testing.T) {
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				Rules: []config.CategorizationRule{
					{Contains: "litter", Category: "TypoCategory"},
				},
			},
		}
		filter, err := targets.ParseFilter("categorizer", "", true)
		require.NoError(t, err)

		report, err := Run(context.Background(), cfg, Deps{
			CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (MonarchStatus, error) {
				return MonarchStatus{
					TotalCategories:    2,
					EligibleCategories: []categorizer.Category{{ID: "1", Name: "Pets"}},
				}, nil
			},
			CheckLLM: func(_ context.Context, _ *config.Config, _ bool) (LLMStatus, error) {
				return LLMStatus{Provider: "anthropic", Model: "claude-haiku-4-5"}, nil
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusWarn, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Detail, `rule 1 category "TypoCategory" not in eligible Monarch categories`)
		assert.False(t, report.HasFailures(), "warnings alone must not mark report failed")
	})

	t.Run("bad regex in rule fails check", func(t *testing.T) {
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				Rules: []config.CategorizationRule{
					{Regex: "[unclosed", Category: "Pets"},
				},
			},
		}
		filter, err := targets.ParseFilter("categorizer", "", true)
		require.NoError(t, err)

		report, err := Run(context.Background(), cfg, Deps{}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusFail, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Detail, "invalid categorizer rules")
		assert.True(t, report.HasFailures())
	})
}

func TestRun_TimeoutAndExplicitUnconfiguredProviderFail(t *testing.T) {
	filter, err := targets.ParseFilter("storage,walmart", "", true)
	require.NoError(t, err)

	report, err := Run(context.Background(), &config.Config{}, Deps{
		CheckStorage: func(ctx context.Context, _ *config.Config) (StorageStatus, error) {
			<-ctx.Done()
			return StorageStatus{}, ctx.Err()
		},
		Discover: func(_ *config.Config) (targets.Discovery, error) {
			return targets.Discovery{HasWalmart: false, WalmartDetail: "~/.walmart-api/cookies.json not found"}, nil
		},
		CheckProvider: func(_ context.Context, _ *config.Config, _ targets.Target, _ bool) ProviderOutcome {
			return ProviderOutcome{Status: StatusOK}
		},
	}, Options{Filter: filter, Timeout: 20 * time.Millisecond})

	require.NoError(t, err)
	require.Len(t, report.Checks, 2)
	assert.Equal(t, StatusFail, report.Checks[0].Status)
	assert.Contains(t, report.Checks[0].Detail, "timed out after 20ms")

	// Explicit -providers walmart without credentials fails instead of skipping!
	assert.Equal(t, StatusFail, report.Checks[1].Status)
	assert.Contains(t, report.Checks[1].Detail, "cookies.json not found")
	assert.Equal(t, "itemize connect walmart", report.Checks[1].Fix)
	assert.Equal(t, 2, report.Summary.Failed)

	// Synchronous provider check that ignores ctx still times out promptly
	blockingFilter, err := targets.ParseFilter("costco", "", true)
	require.NoError(t, err)
	blockCh := make(chan struct{})
	defer close(blockCh)
	started := time.Now()
	blockingReport, err := Run(context.Background(), &config.Config{}, Deps{
		Discover: func(_ *config.Config) (targets.Discovery, error) {
			return targets.Discovery{CostcoAccounts: []string{""}}, nil
		},
		CheckProvider: func(_ context.Context, _ *config.Config, _ targets.Target, _ bool) ProviderOutcome {
			<-blockCh // ignores ctx
			return ProviderOutcome{Status: StatusOK}
		},
	}, Options{Filter: blockingFilter, Timeout: 25 * time.Millisecond})
	require.NoError(t, err)
	assert.Less(t, time.Since(started), 500*time.Millisecond)
	assert.Equal(t, StatusFail, blockingReport.Checks[0].Status)
	assert.Contains(t, blockingReport.Checks[0].Detail, "timed out after 25ms")

	// Broken config.yaml LoadWarning surfaces as a failed Core Config check
	brokenCfg := &config.Config{LoadWarning: "failed to parse config.yaml: yaml: line 4: did not find expected key"}
	brokenReport, err := Run(context.Background(), brokenCfg, Deps{
		CheckStorage: func(_ context.Context, _ *config.Config) (StorageStatus, error) { return StorageStatus{}, nil },
		CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (MonarchStatus, error) {
			return MonarchStatus{TotalCategories: 1, EligibleCategories: []categorizer.Category{{ID: "1", Name: "Pets"}}}, nil
		},
		CheckLLM: func(_ context.Context, _ *config.Config, _ bool) (LLMStatus, error) {
			return LLMStatus{Provider: "openai", Model: "gpt-6-luna"}, nil
		},
	}, Options{Offline: true})
	require.NoError(t, err)
	assert.Equal(t, "Config", brokenReport.Checks[0].Name)
	assert.Equal(t, StatusFail, brokenReport.Checks[0].Status)
}

func TestRun_OfflineMode(t *testing.T) {
	cfg := &config.Config{Monarch: config.MonarchConfig{Cookie: "sessionid=abc"}}
	filter, err := targets.ParseFilter("monarch,categorizer", "", true)
	require.NoError(t, err)

	report, err := Run(context.Background(), cfg, Deps{
		CheckMonarch: func(_ context.Context, _ *config.Config, offline bool) (MonarchStatus, error) {
			assert.True(t, offline)
			return MonarchStatus{}, nil
		},
		CheckLLM: func(_ context.Context, _ *config.Config, offline bool) (LLMStatus, error) {
			assert.True(t, offline)
			return LLMStatus{Provider: "openai", Model: "gpt-6-luna"}, nil
		},
	}, Options{Filter: filter, Offline: true})

	require.NoError(t, err)
	assert.True(t, report.Offline)
	require.Len(t, report.Checks, 2)
	assert.Equal(t, "cookie configured (offline)", report.Checks[0].Detail)
	assert.Contains(t, report.Checks[1].Detail, "key configured (offline)")
	assert.False(t, report.HasFailures())

	// Also verify missing Monarch cookie fails in offline mode
	reportFail, err := Run(context.Background(), &config.Config{}, Deps{
		CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (MonarchStatus, error) {
			return MonarchStatus{}, errors.New("MONARCH_COOKIE not set")
		},
	}, Options{Filter: targets.Filter{Include: []targets.Spec{{Name: targets.CoreMonarch}}}, Offline: true})
	require.NoError(t, err)
	assert.True(t, reportFail.HasFailures())
	assert.Contains(t, reportFail.Checks[0].Fix, "MONARCH_COOKIE")
}

func TestRun_MonarchOwnerValidation(t *testing.T) {
	hh := &monarch.Household{
		ID:   "hh-1",
		Name: "Home",
		Users: []*monarch.HouseholdUser{
			{ID: "u-1", DisplayName: "Erick", Email: "erick@example.com"},
			{ID: "u-2", DisplayName: "Jane", Email: "jane@example.com"},
		},
	}
	filter, err := targets.ParseFilter("monarch", "", true)
	require.NoError(t, err)

	t.Run("valid configured owners report count and OK", func(t *testing.T) {
		cfg := &config.Config{
			Providers: config.ProvidersConfig{
				Costco: config.CostcoConfig{Owner: "Shared"},
				Amazon: config.AmazonConfig{
					AccountOwners: map[string]string{
						"personal": "Erick",
						"wife":     "jane@example.com",
					},
				},
			},
		}
		report, err := Run(context.Background(), cfg, Deps{
			CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (MonarchStatus, error) {
				return MonarchStatus{
					TotalCategories:    46,
					EligibleCategories: []categorizer.Category{{ID: "1", Name: "Pets"}},
					Household:          hh,
				}, nil
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusOK, report.Checks[0].Status)
		assert.Equal(t, "46 categories (1 eligible) · 3 owners valid", report.Checks[0].Detail)
	})

	t.Run("invalid configured owner warns with fix hint", func(t *testing.T) {
		cfg := &config.Config{
			Providers: config.ProvidersConfig{
				Amazon: config.AmazonConfig{
					AccountOwners: map[string]string{
						"wife": "TypoName",
					},
				},
			},
		}
		report, err := Run(context.Background(), cfg, Deps{
			CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (MonarchStatus, error) {
				return MonarchStatus{
					TotalCategories:    46,
					EligibleCategories: []categorizer.Category{{ID: "1", Name: "Pets"}},
					Household:          hh,
				}, nil
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusWarn, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Detail, `invalid owner(s): amazon:wife="TypoName"`)
		assert.Contains(t, report.Checks[0].Fix, "itemize owners set")
		assert.False(t, report.HasFailures())
	})
}

func TestRun_StorageCheckReportsPendingAndWarnsOnStaleUnmatched(t *testing.T) {
	filter, err := targets.ParseFilter("storage", "", true)
	require.NoError(t, err)
	cfg := &config.Config{Storage: config.StorageConfig{DatabasePath: "monarch_sync.db"}}

	t.Run("fresh awaiting bank feed stays OK", func(t *testing.T) {
		report, err := Run(context.Background(), cfg, Deps{
			CheckStorage: func(_ context.Context, _ *config.Config) (StorageStatus, error) {
				return StorageStatus{
					DatabasePath:     "monarch_sync.db",
					CachedItems:      12,
					CacheEnabled:     true,
					PendingUnmatched: 2,
				}, nil
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusOK, report.Checks[0].Status)
		assert.Equal(t, "monarch_sync.db · 12 cached items · 2 awaiting bank feed", report.Checks[0].Detail)
		assert.Empty(t, report.Checks[0].Fix)
	})

	t.Run("stale unmatched orders emit WARN without failing doctor", func(t *testing.T) {
		report, err := Run(context.Background(), cfg, Deps{
			CheckStorage: func(_ context.Context, _ *config.Config) (StorageStatus, error) {
				return StorageStatus{
					DatabasePath:     "monarch_sync.db",
					CachedItems:      12,
					CacheEnabled:     true,
					PendingUnmatched: 1,
					StaleUnmatched:   2,
					OldestStaleDays:  20,
				}, nil
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusWarn, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Detail, "2 stale unmatched orders (oldest 20d)")
		assert.Contains(t, report.Checks[0].Fix, "itemize unmatched")
		assert.False(t, report.HasFailures())
		assert.Equal(t, 1, report.Summary.Warn)
	})
}

func TestRun_ZeroAPIKeyLLMDisplayAndFixHints(t *testing.T) {
	testenv.Isolate(t)
	filter, err := targets.ParseFilter("categorizer", "", true)
	require.NoError(t, err)

	t.Run("custom endpoint and offline detail render cleanly", func(t *testing.T) {
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{BaseURL: "http://localhost:11434/v1", Model: "llama3.2"},
		}
		report, err := Run(context.Background(), cfg, Deps{
			CheckLLM: func(_ context.Context, _ *config.Config, offline bool) (LLMStatus, error) {
				assert.True(t, offline)
				return LLMStatus{
					Provider:      "openai",
					Model:         "llama3.2",
					Endpoint:      "http://localhost:11434/v1",
					OfflineDetail: "custom endpoint configured (offline)",
				}, nil
			},
		}, Options{Filter: filter, Offline: true})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusOK, report.Checks[0].Status)
		assert.Equal(t, "openai (llama3.2) · http://localhost:11434/v1 · custom endpoint configured (offline)", report.Checks[0].Detail)
	})

	t.Run("claude-cli failure emits actionable claude auth login fix hint", func(t *testing.T) {
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{Provider: "claude-cli"},
		}
		report, err := Run(context.Background(), cfg, Deps{
			CheckLLM: func(_ context.Context, _ *config.Config, _ bool) (LLMStatus, error) {
				return LLMStatus{}, errors.New("claude CLI is not signed in")
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusFail, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Fix, "claude auth login")
	})

	t.Run("custom OPENAI_BASE_URL failure emits endpoint fix hint", func(t *testing.T) {
		cfg := &config.Config{
			OpenAI: config.OpenAIConfig{BaseURL: "http://localhost:11434/v1"},
		}
		report, err := Run(context.Background(), cfg, Deps{
			CheckLLM: func(_ context.Context, _ *config.Config, _ bool) (LLMStatus, error) {
				return LLMStatus{}, errors.New("connection refused")
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusFail, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Fix, "OPENAI_BASE_URL")
	})

	t.Run("invalid OPENAI_BASE_URL emits URL config fix hint even when openai provider is set", func(t *testing.T) {
		cfg := &config.Config{
			OpenAI:      config.OpenAIConfig{APIKey: "sk-valid", BaseURL: "localhost:11434/v1"},
			Categorizer: config.CategorizerConfig{Provider: "openai"},
		}
		report, err := Run(context.Background(), cfg, Deps{
			CheckLLM: func(_ context.Context, _ *config.Config, _ bool) (LLMStatus, error) {
				return LLMStatus{}, errors.New("invalid OPENAI_BASE_URL")
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusFail, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Fix, "valid http:// or https:// URL")
	})

	t.Run("online detail renders in categorizer check when non-offline", func(t *testing.T) {
		report, err := Run(context.Background(), &config.Config{}, Deps{
			CheckLLM: func(_ context.Context, _ *config.Config, offline bool) (LLMStatus, error) {
				assert.False(t, offline)
				return LLMStatus{
					Provider:     "openrouter",
					Model:        "openrouter/free",
					OnlineDetail: "free tier (49/50 free reqs left today; paid models require credits)",
				}, nil
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusOK, report.Checks[0].Status)
		assert.Equal(t, "openrouter (openrouter/free) · free tier (49/50 free reqs left today; paid models require credits)", report.Checks[0].Detail)
	})

	t.Run("model-less backend renders provider without trailing parens and uses FixHint from status", func(t *testing.T) {
		reportOnline, err := Run(context.Background(), &config.Config{}, Deps{
			CheckLLM: func(_ context.Context, _ *config.Config, _ bool) (LLMStatus, error) {
				return LLMStatus{Provider: "rules-only", Model: "   "}, nil
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, reportOnline.Checks, 1)
		assert.Equal(t, StatusOK, reportOnline.Checks[0].Status)
		assert.Equal(t, "rules-only", reportOnline.Checks[0].Detail)

		reportOffline, err := Run(context.Background(), &config.Config{}, Deps{
			CheckLLM: func(_ context.Context, _ *config.Config, _ bool) (LLMStatus, error) {
				return LLMStatus{
					Provider:      "rules-only",
					Model:         "",
					OfflineDetail: "rules-only mode (no model required)",
				}, nil
			},
		}, Options{Filter: filter, Offline: true})
		require.NoError(t, err)
		require.Len(t, reportOffline.Checks, 1)
		assert.Equal(t, "rules-only · rules-only mode (no model required)", reportOffline.Checks[0].Detail)

		reportFixHint, err := Run(context.Background(), &config.Config{}, Deps{
			CheckLLM: func(_ context.Context, _ *config.Config, _ bool) (LLMStatus, error) {
				return LLMStatus{FixHint: "custom backend hint"}, errors.New("backend boom")
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, reportFixHint.Checks, 1)
		assert.Equal(t, StatusFail, reportFixHint.Checks[0].Status)
		assert.Equal(t, "custom backend hint", reportFixHint.Checks[0].Fix)
	})

	t.Run("mentions file credential store and path when file store is in use", func(t *testing.T) {
		report, err := Run(context.Background(), &config.Config{}, Deps{
			CheckLLM: func(_ context.Context, _ *config.Config, _ bool) (LLMStatus, error) {
				return LLMStatus{
					Provider:               "openai",
					Model:                  "gpt-6-luna",
					OfflineDetail:          "key configured (offline, source: auth_store)",
					CredentialSource:       "auth_store",
					CredentialStoreBackend: "file",
					CredentialStorePath:    "/tmp/custom/credentials.json",
				}, nil
			},
		}, Options{Filter: filter, Offline: true})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusOK, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Detail, "auth store: file (/tmp/custom/credentials.json)")
	})
}

func TestRun_AmazonLegacyCookiesShadowsDefault(t *testing.T) {
	filter, err := targets.ParseFilter("amazon", "", true)
	require.NoError(t, err)

	t.Run("warns on legacy cookies.json when cookies-default.json also exists", func(t *testing.T) {
		report, err := Run(context.Background(), &config.Config{}, Deps{
			Discover: func(_ *config.Config) (targets.Discovery, error) {
				return targets.Discovery{
					AmazonAccounts: []string{"", "default"},
				}, nil
			},
			CheckProvider: func(_ context.Context, _ *config.Config, target targets.Target, _ bool) ProviderOutcome {
				if target.Account == "" {
					return ProviderOutcome{Status: StatusOK, Detail: "cookies file present (~/.amazon-go/cookies.json, offline)"}
				}
				return ProviderOutcome{Status: StatusOK, Detail: "cookies file present (~/.amazon-go/cookies-default.json, offline)"}
			},
		}, Options{Filter: filter, Offline: true})
		require.NoError(t, err)
		require.Len(t, report.Checks, 2)

		assert.Equal(t, "Amazon (cookies.json)", report.Checks[0].Name)
		assert.Equal(t, StatusWarn, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Detail, "duplicates cookies-default.json")
		assert.Contains(t, report.Checks[0].Fix, "~/.amazon-go/cookies.json")
		assert.False(t, report.HasFailures())

		assert.Equal(t, "Amazon (default)", report.Checks[1].Name)
		assert.Equal(t, StatusOK, report.Checks[1].Status)
		assert.Empty(t, report.Checks[1].Fix)
	})

	t.Run("keeps failure status and clarifies fix when legacy cookies.json fails auth", func(t *testing.T) {
		report, err := Run(context.Background(), &config.Config{}, Deps{
			Discover: func(_ *config.Config) (targets.Discovery, error) {
				return targets.Discovery{
					AmazonAccounts: []string{"", "default"},
				}, nil
			},
			CheckProvider: func(_ context.Context, _ *config.Config, target targets.Target, _ bool) ProviderOutcome {
				if target.Account == "" {
					return ProviderOutcome{
						Status: StatusFail,
						Detail: "Amazon rejected the saved cookies or opened a sign-in page",
						Fix:    targets.FixCommand(targets.ProviderAmazon, "", ""),
					}
				}
				return ProviderOutcome{Status: StatusOK, Detail: "valid"}
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 2)

		assert.Equal(t, "Amazon (cookies.json)", report.Checks[0].Name)
		assert.Equal(t, StatusFail, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Detail, "Amazon rejected the saved cookies")
		assert.Contains(t, report.Checks[0].Detail, "duplicates cookies-default.json")
		assert.Equal(t, "remove stale ~/.amazon-go/cookies.json", report.Checks[0].Fix)
		assert.True(t, report.HasFailures())

		assert.Equal(t, "Amazon (default)", report.Checks[1].Name)
		assert.Equal(t, StatusOK, report.Checks[1].Status)
	})

	t.Run("does not warn when only legacy cookies.json exists", func(t *testing.T) {
		report, err := Run(context.Background(), &config.Config{}, Deps{
			Discover: func(_ *config.Config) (targets.Discovery, error) {
				return targets.Discovery{
					AmazonAccounts: []string{""},
				}, nil
			},
			CheckProvider: func(_ context.Context, _ *config.Config, _ targets.Target, _ bool) ProviderOutcome {
				return ProviderOutcome{Status: StatusOK, Detail: "valid"}
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)

		assert.Equal(t, "Amazon (default)", report.Checks[0].Name)
		assert.Equal(t, StatusOK, report.Checks[0].Status)
		assert.NotContains(t, report.Checks[0].Detail, "duplicates")
		assert.Empty(t, report.Checks[0].Fix)
	})
}

func TestRun_MonarchCredentialProvenanceShadowWarningAndFixHints(t *testing.T) {
	filter, err := targets.ParseFilter("monarch", "", true)
	require.NoError(t, err)

	t.Run("keyring source appears in detail", func(t *testing.T) {
		report, err := Run(context.Background(), &config.Config{}, Deps{
			CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (MonarchStatus, error) {
				return MonarchStatus{
					TotalCategories:        46,
					EligibleCategories:     []categorizer.Category{{ID: "1", Name: "Groceries"}},
					CredentialSource:       clients.CredentialSourceAuthStore,
					CredentialStoreBackend: credentials.BackendKeyring,
				}, nil
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusOK, report.Checks[0].Status)
		assert.Equal(t, "46 categories (1 eligible) · source: keyring", report.Checks[0].Detail)
	})

	t.Run("expired keyring session surfaces reconnect FixHint even on error", func(t *testing.T) {
		report, err := Run(context.Background(), &config.Config{}, Deps{
			CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (MonarchStatus, error) {
				return MonarchStatus{
					CredentialSource:       clients.CredentialSourceAuthStore,
					CredentialStoreBackend: credentials.BackendKeyring,
					FixHint:                "run 'itemize connect monarch' to refresh your saved Monarch session",
				}, errors.New("monarch API rejected session or failed: 401 unauthorized")
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusFail, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Fix, "itemize connect monarch")
	})

	t.Run("expired MONARCH_COOKIE env var shadowing saved store surfaces unset MONARCH_COOKIE even on error", func(t *testing.T) {
		report, err := Run(context.Background(), &config.Config{}, Deps{
			CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (MonarchStatus, error) {
				return MonarchStatus{
					CredentialSource: clients.CredentialSourceEnv,
					ShadowWarning:    "MONARCH_COOKIE env var overrides the saved credential store session; run 'unset MONARCH_COOKIE' to use the saved session",
					FixHint:          "run 'unset MONARCH_COOKIE' to use the saved credential store session, or run 'itemize connect monarch'",
				}, errors.New("monarch API rejected session or failed: 401 unauthorized")
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusFail, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Detail, "unset MONARCH_COOKIE")
		assert.Contains(t, report.Checks[0].Fix, "unset MONARCH_COOKIE")
	})

	t.Run("valid MONARCH_COOKIE env var shadowing saved store warns with unset hint", func(t *testing.T) {
		report, err := Run(context.Background(), &config.Config{}, Deps{
			CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (MonarchStatus, error) {
				return MonarchStatus{
					TotalCategories:    46,
					EligibleCategories: []categorizer.Category{{ID: "1", Name: "Groceries"}},
					CredentialSource:   clients.CredentialSourceEnv,
					ShadowWarning:      "MONARCH_COOKIE env var overrides the saved credential store session; run 'unset MONARCH_COOKIE' to use the saved session",
					FixHint:            "run 'unset MONARCH_COOKIE' to use the saved Monarch session",
				}, nil
			},
		}, Options{Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusWarn, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Detail, "source: env")
		assert.Contains(t, report.Checks[0].Detail, "unset MONARCH_COOKIE")
		assert.Contains(t, report.Checks[0].Fix, "unset MONARCH_COOKIE")
	})

	t.Run("offline check warns when saved Monarch store session ExpiresAt is in the past", func(t *testing.T) {
		report, err := Run(context.Background(), &config.Config{}, Deps{
			CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (MonarchStatus, error) {
				return MonarchStatus{
					CredentialSource:       clients.CredentialSourceAuthStore,
					CredentialStoreBackend: credentials.BackendKeyring,
					ExpiresAt:              time.Now().UTC().Add(-time.Hour),
				}, nil
			},
		}, Options{Offline: true, Filter: filter})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, StatusWarn, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Detail, "saved session expired (offline)")
		assert.Contains(t, report.Checks[0].Detail, "source: keyring")
		assert.Contains(t, report.Checks[0].Fix, "itemize connect monarch")
	})
}

func TestCheckStorageRepo(t *testing.T) {
	t.Run("rejects nil repository", func(t *testing.T) {
		_, err := CheckStorageRepo(nil, &config.Config{})
		require.Error(t, err)
	})

	t.Run("counts cached items, pending unmatched, and stale unmatched without reopening SQLite", func(t *testing.T) {
		repo := storage.NewMockRepository()
		now := time.Now().UTC()

		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey:     "organic milk",
			ItemName:     "Organic Milk",
			CategoryID:   "cat-1",
			CategoryName: "Groceries",
			Source:       "user",
		}))
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "RECENT-1",
			Provider:   "walmart",
			OrderDate:  now.AddDate(0, 0, -2),
			OrderTotal: 25.00,
			Reason:     "bank feed lag",
		}))
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "STALE-1",
			Provider:   "costco",
			OrderDate:  now.AddDate(0, 0, -10),
			OrderTotal: 80.00,
			Reason:     "no match",
		}))
		require.NoError(t, repo.RecordUnmatchedOrder(&storage.UnmatchedOrder{
			OrderID:    "DISMISSED-1",
			Provider:   "costco",
			OrderDate:  now.AddDate(0, 0, -20),
			OrderTotal: 40.00,
			Reason:     "no match",
		}))
		_, err := repo.DismissUnmatchedOrder("DISMISSED-1", "cash", now)
		require.NoError(t, err)

		cacheDisabled := false
		cfg := &config.Config{
			Storage:     config.StorageConfig{DatabasePath: "monarch_sync.db"},
			Categorizer: config.CategorizerConfig{CacheEnabled: &cacheDisabled},
		}

		st, err := CheckStorageRepo(repo, cfg)
		require.NoError(t, err)
		assert.Equal(t, "monarch_sync.db", st.DatabasePath)
		assert.Equal(t, 1, st.CachedItems)
		assert.False(t, st.CacheEnabled)
		assert.Equal(t, 1, st.PendingUnmatched)
		assert.Equal(t, 1, st.StaleUnmatched)
		assert.GreaterOrEqual(t, st.OldestStaleDays, 9)

		// Nil config defaults cleanly (cache enabled by default).
		stNilCfg, err := CheckStorageRepo(repo, nil)
		require.NoError(t, err)
		assert.True(t, stNilCfg.CacheEnabled)
		assert.Equal(t, 1, stNilCfg.CachedItems)
	})

	t.Run("counts more than 200 cached items in real SQLite without truncation", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "cache-count.db")
		store, err := storage.NewStorage(dbPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		const totalItems = 205
		for i := range totalItems {
			require.NoError(t, store.UpsertCachedCategory(&storage.CategoryCacheEntry{
				CacheKey:     fmt.Sprintf("item-%03d", i),
				ItemName:     fmt.Sprintf("Item %03d", i),
				CategoryID:   "cat-1",
				CategoryName: "Groceries",
				Source:       "llm",
			}))
		}

		st, err := CheckStorageRepo(store, &config.Config{
			Storage: config.StorageConfig{DatabasePath: dbPath},
		})
		require.NoError(t, err)
		assert.Equal(t, totalItems, st.CachedItems)
	})
}

func TestRun_BoundsNonCooperativeMonarchAndLLMChecks(t *testing.T) {
	filter, err := targets.ParseFilter("monarch,categorizer", "", true)
	require.NoError(t, err)

	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })

	start := time.Now()
	report, err := Run(context.Background(), &config.Config{}, Deps{
		CheckMonarch: func(_ context.Context, _ *config.Config, _ bool) (MonarchStatus, error) {
			<-unblock
			return MonarchStatus{}, nil
		},
		CheckLLM: func(_ context.Context, _ *config.Config, _ bool) (LLMStatus, error) {
			<-unblock
			return LLMStatus{}, nil
		},
	}, Options{
		Filter:  filter,
		Timeout: 40 * time.Millisecond,
	})
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Less(t, elapsed, time.Second, "doctor.Run must bound non-cooperative Monarch/LLM checks to Timeout")
	require.Len(t, report.Checks, 2)
	assert.Equal(t, "Monarch", report.Checks[0].Name)
	assert.Equal(t, StatusFail, report.Checks[0].Status)
	assert.Contains(t, report.Checks[0].Detail, "timed out after")
	assert.Equal(t, "Categorizer", report.Checks[1].Name)
	assert.Equal(t, StatusFail, report.Checks[1].Status)
	assert.Contains(t, report.Checks[1].Detail, "timed out after")
}
