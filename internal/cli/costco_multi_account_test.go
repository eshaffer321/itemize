package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	costcogo "github.com/eshaffer321/costco-go/pkg/costco"
	"github.com/eshaffer321/itemize/internal/adapters/clients"
	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/doctor"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeCostcoTestJWT(t *testing.T, exp time.Time, sub string) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	payloadBytes, err := json.Marshal(map[string]any{
		"sub": sub,
		"exp": exp.Unix(),
	})
	require.NoError(t, err)
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return header + "." + payload + ".sig"
}

type redirectTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (rt *redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = rt.target.Scheme
	cloned.URL.Host = rt.target.Host
	cloned.Host = rt.target.Host
	return rt.base.RoundTrip(cloned)
}

type stubCostcoSyncOrder struct {
	id    string
	date  time.Time
	total float64
	items []providers.OrderItem
}

func (o *stubCostcoSyncOrder) GetID() string                   { return o.id }
func (o *stubCostcoSyncOrder) GetDate() time.Time              { return o.date }
func (o *stubCostcoSyncOrder) GetTotal() float64               { return o.total }
func (o *stubCostcoSyncOrder) GetSubtotal() float64            { return o.total }
func (o *stubCostcoSyncOrder) GetTax() float64                 { return 0 }
func (o *stubCostcoSyncOrder) GetTip() float64                 { return 0 }
func (o *stubCostcoSyncOrder) GetFees() float64                { return 0 }
func (o *stubCostcoSyncOrder) GetItems() []providers.OrderItem { return o.items }
func (o *stubCostcoSyncOrder) GetProviderName() string         { return "Costco" }
func (o *stubCostcoSyncOrder) GetRawData() interface{}         { return o }

type stubCostcoSyncItem struct {
	name  string
	price float64
}

func (i stubCostcoSyncItem) GetName() string        { return i.name }
func (i stubCostcoSyncItem) GetPrice() float64      { return i.price }
func (i stubCostcoSyncItem) GetQuantity() float64   { return 1 }
func (i stubCostcoSyncItem) GetUnitPrice() float64  { return i.price }
func (i stubCostcoSyncItem) GetDescription() string { return i.name }
func (i stubCostcoSyncItem) GetSKU() string         { return "SKU-1" }
func (i stubCostcoSyncItem) GetCategory() string    { return "" }

type stubCostcoOrderProvider struct {
	orders []providers.Order
}

func (p *stubCostcoOrderProvider) Name() string        { return "costco" }
func (p *stubCostcoOrderProvider) DisplayName() string { return "Costco" }
func (p *stubCostcoOrderProvider) FetchOrders(_ context.Context, _ providers.FetchOptions) (providers.FetchResult, error) {
	return providers.FetchResult{Orders: p.orders}, nil
}
func (p *stubCostcoOrderProvider) GetOrderDetails(_ context.Context, _ string) (providers.Order, error) {
	return nil, nil
}
func (p *stubCostcoOrderProvider) SupportsDeliveryTips() bool        { return false }
func (p *stubCostcoOrderProvider) SupportsRefunds() bool             { return false }
func (p *stubCostcoOrderProvider) SupportsBulkFetch() bool           { return true }
func (p *stubCostcoOrderProvider) GetRateLimit() time.Duration       { return 0 }
func (p *stubCostcoOrderProvider) HealthCheck(context.Context) error { return nil }

type stubCostcoCatBackend struct{}

func (b *stubCostcoCatBackend) Info() categorizer.BackendInfo {
	return categorizer.BackendInfo{Provider: "stub", Model: "stub-model"}
}

func (b *stubCostcoCatBackend) Classify(_ context.Context, req categorizer.ClassifyRequest) (*categorizer.ClassifyResponse, error) {
	decisions := make([]categorizer.ItemDecision, len(req.Items))
	for i := range req.Items {
		decisions[i] = categorizer.ItemDecision{
			CategoryID:   "cat-groceries",
			CategoryName: "Groceries",
			Confidence:   0.95,
		}
	}
	return &categorizer.ClassifyResponse{Decisions: decisions}, nil
}

// TestCostcoMultiAccount_ParallelDoctorTokenRefreshIsolation verifies the #313
// concurrency proof: parallel `itemize doctor` across two Costco accounts (one
// with an expired access token + valid refresh token, one with a valid token)
// refreshes and writes tokens exclusively to the expired account's directory
// without touching the sibling account or legacy ~/.costco/tokens.json.
func TestCostcoMultiAccount_ParallelDoctorTokenRefreshIsolation(t *testing.T) {
	home := testenv.Isolate(t)
	costcoBase := filepath.Join(home, ".costco")
	primaryDir := filepath.Join(costcoBase, "accounts", "primary")
	partnerDir := filepath.Join(costcoBase, "accounts", "partner")
	require.NoError(t, os.MkdirAll(primaryDir, 0o700))
	require.NoError(t, os.MkdirAll(partnerDir, 0o700))

	expiredJWT := makeCostcoTestJWT(t, time.Now().Add(-2*time.Hour), "primary-old")
	refreshedJWT := makeCostcoTestJWT(t, time.Now().Add(2*time.Hour), "primary-new")
	partnerJWT := makeCostcoTestJWT(t, time.Now().Add(2*time.Hour), "partner-valid")

	primaryTokPath := filepath.Join(primaryDir, "tokens.json")
	partnerTokPath := filepath.Join(partnerDir, "tokens.json")

	require.NoError(t, costcogo.SaveTokensToDir(primaryDir, &costcogo.StoredTokens{
		IDToken:      expiredJWT,
		RefreshToken: "rt-primary-old",
		TokenExpiry:  time.Now().Add(-2 * time.Hour).UTC(),
	}))
	require.NoError(t, costcogo.SaveTokensToDir(partnerDir, &costcogo.StoredTokens{
		IDToken:      partnerJWT,
		RefreshToken: "rt-partner-keep",
		TokenExpiry:  time.Now().Add(2 * time.Hour).UTC(),
	}))
	partnerBefore, err := os.ReadFile(partnerTokPath)
	require.NoError(t, err)

	var refreshCalls atomic.Int32
	var graphqlCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "oauth2/v2.0/token") {
			require.NoError(t, r.ParseForm())
			assert.Equal(t, "rt-primary-old", r.Form.Get("refresh_token"))
			refreshCalls.Add(1)
			_ = json.NewEncoder(w).Encode(costcogo.TokenResponse{
				IDToken:               refreshedJWT,
				TokenType:             "Bearer",
				RefreshToken:          "rt-primary-new",
				RefreshTokenExpiresIn: 7776000,
			})
			return
		}
		if strings.Contains(r.URL.Path, "graphql") {
			authHdr := r.Header.Get(costcogo.HeaderAuthorization)
			if authHdr != "Bearer "+refreshedJWT && authHdr != "Bearer "+partnerJWT {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			graphqlCalls.Add(1)
			_, _ = io.WriteString(w, `{"data":{"getOnlineOrders":[{"pageNumber":1,"pageSize":1,"totalNumberOfRecords":0,"bcOrders":[]}]}}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	srvURL, err := url.Parse(srv.URL)
	require.NoError(t, err)
	origTransport := http.DefaultTransport
	http.DefaultTransport = &redirectTransport{target: srvURL, base: origTransport}
	t.Cleanup(func() { http.DefaultTransport = origTransport })

	filter, err := targets.ParseFilter("costco", "", true)
	require.NoError(t, err)

	report, err := doctor.Run(
		context.Background(),
		&config.Config{},
		DefaultDoctorDeps(slog.New(slog.DiscardHandler)),
		doctor.Options{
			Offline: false,
			Timeout: 5 * time.Second,
			Filter:  filter,
		},
	)
	require.NoError(t, err)
	require.Len(t, report.Checks, 2)

	// Canonical sorted account order: partner, primary.
	assert.Equal(t, "Costco (partner)", report.Checks[0].Name)
	assert.Equal(t, doctor.StatusOK, report.Checks[0].Status, "partner check detail: %s", report.Checks[0].Detail)
	assert.Equal(t, "Costco (primary)", report.Checks[1].Name)
	assert.Equal(t, doctor.StatusOK, report.Checks[1].Status, "primary check detail: %s", report.Checks[1].Detail)

	assert.Equal(t, int32(1), refreshCalls.Load(), "only expired primary account should refresh")
	assert.Equal(t, int32(2), graphqlCalls.Load(), "both accounts should run live HealthCheck")

	// Primary tokens.json updated in place; partner tokens.json untouched; legacy ~/.costco/tokens.json never created.
	primaryAfter, err := InspectCostcoTokens("primary")
	require.NoError(t, err)
	require.NotNil(t, primaryAfter)
	assert.Equal(t, "rt-primary-new", primaryAfter.RefreshToken)
	assert.Equal(t, refreshedJWT, primaryAfter.IDToken)

	partnerAfterBytes, err := os.ReadFile(partnerTokPath)
	require.NoError(t, err)
	assert.Equal(t, string(partnerBefore), string(partnerAfterBytes), "partner tokens.json must be completely untouched")
	assert.FileExists(t, primaryTokPath)
	assert.NoFileExists(t, filepath.Join(costcoBase, "tokens.json"), "legacy ~/.costco/tokens.json must not be created")
}

// TestCostcoMultiAccount_SyncSharesClaimsAndResolvesIndependentOwners verifies
// deterministic multi-account Costco sync resolution, shared TransactionClaims
// preventing account B from claiming account A's matched Monarch transaction,
// and independent per-account owner resolution.
func TestCostcoMultiAccount_SyncSharesClaimsAndResolvesIndependentOwners(t *testing.T) {
	testenv.Isolate(t)
	orderDate := time.Now().UTC().Truncate(24 * time.Hour)
	dateStr := orderDate.Format("2006-01-02")

	monarchStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		q := string(body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(q, "allTransactions"):
			// One single $50.00 Costco charge on orderDate: account A should match it,
			// and shared TransactionClaims must block account B from claiming the same txn.
			_, _ = fmt.Fprintf(w, `{"data":{"allTransactions":{"totalCount":1,"results":[{"id":"txn-costco-1","amount":-50.00,"date":%q,"merchant":{"id":"m-1","name":"Costco Wholesale"},"category":{"id":"cat-groceries","name":"Groceries"},"account":{"id":"acc-1","displayName":"Visa"},"hasSplits":false,"pending":false}]}}}`, dateStr)
		case strings.Contains(q, "categories"):
			_, _ = io.WriteString(w, `{"data":{"categories":[{"id":"cat-groceries","name":"Groceries","isDisabled":false,"group":{"id":"g1","name":"Food","type":"expense"}}]}}`)
		default:
			_, _ = io.WriteString(w, `{"data":{"myHousehold":{"id":"hh-1","name":"Home","users":[{"id":"u-1","name":"Erick","displayName":"Erick","email":"erick@example.com"},{"id":"u-2","name":"Jane","displayName":"Jane","email":"jane@example.com"}]}}}`)
		}
	}))
	defer monarchStub.Close()

	mClient, err := monarch.NewClient(&monarch.ClientOptions{
		BaseURL: monarchStub.URL,
		Cookie:  "session_id=test",
	})
	require.NoError(t, err)

	serviceClients := &clients.Clients{
		Monarch:     mClient,
		Categorizer: categorizer.NewCategorizerWithBackend(&stubCostcoCatBackend{}, nil),
	}

	cfg := &config.Config{
		Providers: config.ProvidersConfig{
			Costco: config.CostcoConfig{
				Owner: "Shared",
				AccountOwners: map[string]string{
					"default": "Erick",
					"partner": "Jane",
				},
			},
		},
	}

	orderA := &stubCostcoSyncOrder{
		id:    "COSTCO-A-1",
		date:  orderDate,
		total: 50.00,
		items: []providers.OrderItem{stubCostcoSyncItem{name: "Organic Milk", price: 50.00}},
	}
	orderB := &stubCostcoSyncOrder{
		id:    "COSTCO-B-1",
		date:  orderDate,
		total: 50.00,
		items: []providers.OrderItem{stubCostcoSyncItem{name: "Rotisserie Chicken", price: 50.00}},
	}

	store := storage.NewMockRepository()
	logger := slog.New(slog.DiscardHandler)
	var gotOwners []string

	flags, err := ParseMultiSyncFlags([]string{"-dry-run", "-providers", "costco"}, nil)
	require.NoError(t, err)

	res, err := RunMultiSyncWithDeps(context.Background(), cfg, flags, store, MultiSyncDeps{
		Discover: func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{CostcoAccounts: []string{"", "partner"}}, nil
		},
		Preflight: func(pctx context.Context) (sync.PreflightSummary, error) {
			return sync.MonarchPreflight(pctx, serviceClients)
		},
		RunTarget: func(tctx context.Context, target targets.Target, claims *sync.TransactionClaims) (*sync.Result, error) {
			return sync.RunTargetOrchestration(tctx, target, claims, sync.TargetRunConfig{
				Config:  cfg,
				Clients: serviceClients,
				Storage: store,
				Logger:  logger,
				Account: target.SyncAccount(),
				DryRun:  true,
				CreateProvider: func(_ context.Context, _ targets.Target, acct string) (providers.OrderProvider, error) {
					if acct == "" {
						return &stubCostcoOrderProvider{orders: []providers.Order{orderA}}, nil
					}
					return &stubCostcoOrderProvider{orders: []providers.Order{orderB}}, nil
				},
				BeforeRun: func(_ providers.OrderProvider, configuredOwner string) {
					gotOwners = append(gotOwners, configuredOwner)
				},
			})
		},
	}, io.Discard)
	require.NoError(t, err)
	require.Len(t, res.Targets, 2)

	// Deterministic order: legacy "" (Costco (default)) then "partner" (Costco (partner)).
	assert.Equal(t, "Costco (default)", res.Targets[0].Target.DisplayName)
	assert.Equal(t, "Costco (partner)", res.Targets[1].Target.DisplayName)
	assert.Equal(t, []string{"Erick", "Jane"}, gotOwners, "each Costco account must resolve its own owner")

	// Account A matched and processed txn-costco-1; Account B saw txn-costco-1 already claimed!
	require.NoError(t, res.Targets[0].Err)
	require.NoError(t, res.Targets[1].Err)
	assert.Equal(t, 1, res.Targets[0].Result.ProcessedCount)
	require.Len(t, res.Targets[0].Result.OrderReports, 1)
	assert.Equal(t, "txn-costco-1", res.Targets[0].Result.OrderReports[0].TransactionID)
	assert.Equal(t, 0, res.Targets[1].Result.ProcessedCount, "shared TransactionClaims must prevent account B from claiming account A's transaction")
	assert.Equal(t, 1, res.Targets[1].Result.SkippedCount)
	assert.Equal(t, 1, res.Targets[1].Result.PendingCount)
	require.Len(t, res.Targets[1].Result.OrderReports, 1)
	assert.Empty(t, res.Targets[1].Result.OrderReports[0].TransactionID)
	assert.Equal(t, sync.OutcomePending, res.Targets[1].Result.OrderReports[0].Outcome)
	assert.Contains(t, res.Targets[1].Result.OrderReports[0].Reason, "awaiting Monarch transaction")

	// Single-account filter -providers costco:partner selects only partner.
	partnerFlags, err := ParseMultiSyncFlags([]string{"-dry-run", "-providers", "costco:partner"}, nil)
	require.NoError(t, err)
	var ranAccounts []string
	partnerRes, err := RunMultiSyncWithDeps(context.Background(), cfg, partnerFlags, store, MultiSyncDeps{
		Discover: func(*config.Config) (targets.Discovery, error) {
			return targets.Discovery{CostcoAccounts: []string{"", "partner"}}, nil
		},
		Preflight: func(pctx context.Context) (sync.PreflightSummary, error) {
			return sync.MonarchPreflight(pctx, serviceClients)
		},
		RunTarget: func(_ context.Context, target targets.Target, _ *sync.TransactionClaims) (*sync.Result, error) {
			ranAccounts = append(ranAccounts, target.Account)
			return &sync.Result{}, nil
		},
	}, io.Discard)
	require.NoError(t, err)
	require.Len(t, partnerRes.Targets, 1)
	assert.Equal(t, []string{"partner"}, ranAccounts)
}

// TestCostcoMultiAccount_EdgeCasesAndListAccounts verifies all three #313 edge
// cases plus `itemize costco -list-accounts` (text & JSON) and `-account`.
func TestCostcoMultiAccount_EdgeCasesAndListAccounts(t *testing.T) {
	t.Run("edge case 1: legacy and named default coexist in DiscoverTargets and targets.Resolve", func(t *testing.T) {
		home := testenv.Isolate(t)
		legacyDir := filepath.Join(home, ".costco")
		namedDefaultDir := filepath.Join(legacyDir, "accounts", "default")
		partnerDir := filepath.Join(legacyDir, "accounts", "partner")
		for _, d := range []string{legacyDir, namedDefaultDir, partnerDir} {
			require.NoError(t, os.MkdirAll(d, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(d, "tokens.json"), []byte(`{"id_token":"id","refresh_token":"rt"}`), 0o600))
		}

		disc, err := DiscoverTargets(&config.Config{})
		require.NoError(t, err)
		assert.Equal(t, []string{"", "default", "partner"}, disc.CostcoAccounts)

		runnable, _, err := targets.Resolve(&config.Config{}, disc, targets.Filter{}, nil, nil)
		require.NoError(t, err)
		require.Len(t, runnable, 3)
		assert.Equal(t, "Costco (~/.costco)", runnable[0].DisplayName)
		assert.Equal(t, "Costco (default)", runnable[1].DisplayName)
		assert.Equal(t, "Costco (partner)", runnable[2].DisplayName)

		dir, err := connectadapter.CostcoDirForAccount("partner")
		require.NoError(t, err)
		assert.Equal(t, partnerDir, dir)
		namedList, err := connectadapter.ListCostcoAccounts()
		require.NoError(t, err)
		assert.Equal(t, []string{"default", "partner"}, namedList)
	})

	t.Run("edge case 2: global COSTCO_EMAIL does not mark unconfigured named account as configured", func(t *testing.T) {
		testenv.Isolate(t)
		t.Setenv("COSTCO_EMAIL", "global@example.com")
		cfg := &config.Config{
			Providers: config.ProvidersConfig{
				Costco: config.CostcoConfig{
					Email:    "global@example.com",
					Accounts: []string{"partner"},
				},
			},
		}

		hasCreds, detail := HasCostcoCredentials(cfg, "partner")
		assert.False(t, hasCreds)
		assert.Contains(t, detail, "not found")

		disc, err := DiscoverTargets(cfg)
		require.NoError(t, err)
		assert.Empty(t, disc.CostcoAccounts)

		runnable, _, err := targets.Resolve(cfg, disc, targets.Filter{}, nil, nil)
		require.NoError(t, err)
		require.Len(t, runnable, 1)
		assert.Equal(t, "partner", runnable[0].Account)
		assert.False(t, runnable[0].Configured)

		outcome := checkCostcoDoctor(context.Background(), cfg, runnable[0], true, nil)
		assert.Equal(t, doctor.StatusFail, outcome.Status)
		assert.Equal(t, "itemize connect costco -account partner", outcome.Fix)

		_, provErr := NewCostcoProviderWithLogger(cfg, nil, "partner")
		require.ErrorIs(t, provErr, ErrProviderNotConfigured)
		assert.Contains(t, provErr.Error(), "itemize connect costco -account partner")
	})

	t.Run("edge case 3: broken named account JSON fails loudly in DiscoverTargets, doctor, and provider creation", func(t *testing.T) {
		home := testenv.Isolate(t)
		partnerDir := filepath.Join(home, ".costco", "accounts", "partner")
		require.NoError(t, os.MkdirAll(partnerDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(partnerDir, "tokens.json"), []byte(`{corrupt-json`), 0o600))

		hasCreds, detail := HasCostcoCredentials(&config.Config{}, "partner")
		assert.True(t, hasCreds, "broken named account must stay discoverable so doctor/sync fail loudly")
		assert.Contains(t, detail, "invalid Costco tokens")

		disc, err := DiscoverTargets(&config.Config{})
		require.NoError(t, err)
		assert.Equal(t, []string{"partner"}, disc.CostcoAccounts)

		filter, err := targets.ParseFilter("costco", "", true)
		require.NoError(t, err)
		report, err := doctor.Run(context.Background(), &config.Config{}, DefaultDoctorDeps(slog.New(slog.DiscardHandler)), doctor.Options{
			Offline: true,
			Filter:  filter,
		})
		require.NoError(t, err)
		require.Len(t, report.Checks, 1)
		assert.Equal(t, "Costco (partner)", report.Checks[0].Name)
		assert.Equal(t, doctor.StatusFail, report.Checks[0].Status)
		assert.Contains(t, report.Checks[0].Detail, "failed to read Costco tokens")
		assert.Equal(t, "itemize connect costco -account partner", report.Checks[0].Fix)

		_, provErr := NewCostcoProviderWithLogger(&config.Config{}, nil, "partner")
		require.Error(t, provErr)
		assert.Contains(t, provErr.Error(), "failed to load Costco tokens")
	})

	t.Run("CLI itemize costco -list-accounts, -list-accounts -json, and -account routing", func(t *testing.T) {
		testenv.Isolate(t)
		cfg := &config.Config{
			Providers: config.ProvidersConfig{
				Costco: config.CostcoConfig{
					AccountName: "partner",
					Owner:       "Shared",
					AccountOwners: map[string]string{
						"default": "Erick",
						"partner": "Jane",
					},
				},
			},
		}

		// Empty state.
		rEmpty := newTestRouter(t, RouterDeps{
			LoadConfig:         func() *config.Config { return &config.Config{} },
			ListCostcoAccounts: func() ([]string, bool, error) { return nil, false, nil },
		})
		code, stdout, stderr := runTestCLI(t, rEmpty, []string{"costco", "-list-accounts"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Empty(t, stderr)
		assert.Contains(t, stdout, "No saved Costco accounts found.")
		assert.Contains(t, stdout, "itemize connect costco -account <name>")

		// Legacy + named accounts (text + JSON).
		var syncedTarget targets.Target
		rPop := newTestRouter(t, RouterDeps{
			LoadConfig:         func() *config.Config { return cfg },
			ListCostcoAccounts: func() ([]string, bool, error) { return []string{"", "partner"}, false, nil },
			RunProviderSync: func(_ context.Context, _ *config.Config, _ *slog.Logger, target targets.Target, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
				assert.Equal(t, "costco", target.Provider)
				syncedTarget = target
				return &sync.Result{}, nil
			},
		})
		code, stdout, stderr = runTestCLI(t, rPop, []string{"costco", "-list-accounts"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Empty(t, stderr)
		assert.Contains(t, stdout, "Saved Costco accounts:")
		assert.Contains(t, stdout, "default (legacy ~/.costco)  (owner: Erick)")
		assert.Contains(t, stdout, "partner  (owner: Jane)")

		code, stdout, stderr = runTestCLI(t, rPop, []string{"costco", "-list-accounts", "-json"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Empty(t, stderr)
		var payload ProviderListAccountsJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
		assert.True(t, payload.OK)
		assert.Equal(t, "costco", payload.Command)
		assert.Equal(t, "list_accounts", payload.Action)
		require.Len(t, payload.Accounts, 2)
		assert.Equal(t, "default", payload.Accounts[0].Account)
		assert.True(t, payload.Accounts[0].Legacy)
		assert.Equal(t, "Erick", payload.Accounts[0].Owner)
		assert.Equal(t, "partner", payload.Accounts[1].Account)
		assert.False(t, payload.Accounts[1].Legacy)
		assert.Equal(t, "Jane", payload.Accounts[1].Owner)

		// Disconnected config-only named default (hasNamedDefault=true) keeps legacy owner on Costco.Owner.
		coexistCfg := &config.Config{
			Providers: config.ProvidersConfig{
				Costco: config.CostcoConfig{
					Owner:         "LegacyOwner",
					AccountOwners: map[string]string{"default": "NamedDefaultOwner"},
				},
			},
		}
		rDisconnectedNamed := newTestRouter(t, RouterDeps{
			LoadConfig:         func() *config.Config { return coexistCfg },
			ListCostcoAccounts: func() ([]string, bool, error) { return []string{""}, true, nil },
		})
		code, stdout, stderr = runTestCLI(t, rDisconnectedNamed, []string{"costco", "-list-accounts"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Empty(t, stderr)
		assert.Contains(t, stdout, "default (legacy ~/.costco)  (owner: LegacyOwner)")
		code, stdout, stderr = runTestCLI(t, rDisconnectedNamed, []string{"costco", "-list-accounts", "-json"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Empty(t, stderr)
		var coexistPayload ProviderListAccountsJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &coexistPayload))
		require.Len(t, coexistPayload.Accounts, 1)
		assert.Equal(t, "LegacyOwner", coexistPayload.Accounts[0].Owner)

		// -account flag forwards explicit account; omitting falls back to AccountName;
		// -account default aliases to legacy "" before dispatch when legacy-only.
		code, _, stderr = runTestCLI(t, rPop, []string{"costco", "-account", "other", "-dry-run"}, "")
		assert.Equal(t, ExitCodeOK, code, "stderr=%s", stderr)
		assert.Equal(t, "other", syncedTarget.Account)

		code, _, stderr = runTestCLI(t, rPop, []string{"costco", "-dry-run"}, "")
		assert.Equal(t, ExitCodeOK, code, "stderr=%s", stderr)
		assert.Equal(t, "partner", syncedTarget.Account)

		code, _, stderr = runTestCLI(t, rPop, []string{"costco", "-account", "default", "-dry-run"}, "")
		assert.Equal(t, ExitCodeOK, code, "stderr=%s", stderr)
		assert.Equal(t, "", syncedTarget.Account)
		assert.False(t, syncedTarget.DistinctLegacy)

		// Symlink error on legacy ~/.costco/tokens.json hit via -account default reports legacy path and fix hint.
		rSymErr := newTestRouter(t, RouterDeps{
			LoadConfig:         func() *config.Config { return &config.Config{} },
			ListCostcoAccounts: func() ([]string, bool, error) { return []string{""}, false, nil },
			RunProviderSync: func(_ context.Context, _ *config.Config, _ *slog.Logger, target targets.Target, _ SyncFlags, _ io.Reader, _ io.Writer) (*sync.Result, error) {
				assert.Equal(t, "", target.Account, "default must alias to legacy before dispatch")
				return nil, &stagedError{stage: "provider_create", err: fmt.Errorf("failed to create provider: %w", connectadapter.ErrCostcoTokenSymlink)}
			},
		})
		code, _, stderr = runTestCLI(t, rSymErr, []string{"costco", "-account", "default", "-dry-run"}, "")
		assert.Equal(t, ExitCodeAuth, code)
		assert.Contains(t, stderr, "~/.costco/tokens.json")
		assert.Contains(t, stderr, "itemize connect costco'")
		assert.NotContains(t, stderr, "accounts/default")

		code, stdout, _ = runTestCLI(t, rSymErr, []string{"costco", "-account", "default", "-dry-run", "-json"}, "")
		assert.Equal(t, ExitCodeAuth, code)
		var symJSON ProviderSyncJSONOutput
		require.NoError(t, json.Unmarshal([]byte(stdout), &symJSON))
		assert.Equal(t, "", symJSON.Account)
		require.NotNil(t, symJSON.Error)
		assert.Contains(t, symJSON.Error.Fix, "~/.costco/tokens.json")
		assert.Contains(t, symJSON.Error.Fix, "itemize connect costco")
		assert.NotContains(t, symJSON.Error.Fix, "accounts/default")

		// List error surfaces exit 1.
		rErr := newTestRouter(t, RouterDeps{
			LoadConfig:         func() *config.Config { return &config.Config{} },
			ListCostcoAccounts: func() ([]string, bool, error) { return nil, false, os.ErrPermission },
		})
		code, _, stderr = runTestCLI(t, rErr, []string{"costco", "-list-accounts"}, "")
		assert.Equal(t, ExitCodeError, code)
		assert.Contains(t, stderr, "Failed to list Costco accounts")
	})

	t.Run("strict verbatim account opening and AccountName isolation in provider creation", func(t *testing.T) {
		home := testenv.Isolate(t)
		baseDir := filepath.Join(home, ".costco")
		partnerDir := filepath.Join(baseDir, "accounts", "partner")
		require.NoError(t, os.MkdirAll(baseDir, 0o700))
		require.NoError(t, os.MkdirAll(partnerDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(baseDir, "tokens.json"), []byte(`{"id_token":"leg","refresh_token":"rt-leg"}`), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(partnerDir, "tokens.json"), []byte(`{"id_token":"part","refresh_token":"rt-part"}`), 0o600))

		cfg := &config.Config{
			Providers: config.ProvidersConfig{
				Costco: config.CostcoConfig{
					AccountName: "partner",
				},
			},
		}

		// NewCostcoProviderWithLogger opens account strictly verbatim (no late
		// "default" -> "" aliasing) so a queued named "default" job fails loudly
		// if accounts/default/ disappears instead of silently syncing legacy ~/.costco/.
		_, err := NewCostcoProviderWithLogger(cfg, nil, "default")
		require.ErrorIs(t, err, ErrProviderNotConfigured)
		assert.Contains(t, err.Error(), "accounts/default/tokens.json")

		// Explicit "" in multi-sync (newProviderForAccount) stays on legacy ~/.costco/
		// even when AccountName="partner" is configured (verified by removing partner tokens).
		require.NoError(t, os.Remove(filepath.Join(partnerDir, "tokens.json")))
		pLegacy, err := newProviderForAccount(context.Background(), cfg, nil, targets.ProviderCostco, "")
		require.NoError(t, err, "empty target account must use legacy ~/.costco/, not AccountName=partner")
		require.NotNil(t, pLegacy)

		_, err = newProviderForAccount(context.Background(), cfg, nil, targets.ProviderCostco, "partner")
		require.ErrorIs(t, err, ErrProviderNotConfigured)

		// Broken ~/.costco/accounts/default/ also fails loudly with token parse error.
		namedDefDir := filepath.Join(baseDir, "accounts", "default")
		require.NoError(t, os.MkdirAll(namedDefDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(namedDefDir, "tokens.json"), []byte(`{corrupt`), 0o600))
		_, err = NewCostcoProviderWithLogger(cfg, nil, "default")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to load Costco tokens")
	})

	t.Run("coexisting legacy and named default preserve distinct unmatched accounts and stale scopes", func(t *testing.T) {
		testenv.Isolate(t)

		// Pure staleScopesForProvider honors caller-resolved account and includeDefaultAlias (!DistinctLegacy).
		legacyOnlyScopes := staleScopesForProvider("costco", "", 14, true)
		require.Len(t, legacyOnlyScopes, 2)
		assert.Equal(t, "", legacyOnlyScopes[0].Account)
		assert.Equal(t, "default", legacyOnlyScopes[1].Account)

		namedOnlyScopes := staleScopesForProvider("costco", "default", 14, true)
		require.Len(t, namedOnlyScopes, 1)
		assert.Equal(t, "default", namedOnlyScopes[0].Account)

		legacyIsolatedScopes := staleScopesForProvider("costco", "", 14, false)
		require.Len(t, legacyIsolatedScopes, 1)
		assert.Equal(t, "", legacyIsolatedScopes[0].Account)

		// Failed named "default" target in multi-sync must NOT cause legacy target to query "default".
		mixedTargetScopes := staleScopesForTargets([]sync.TargetRunResult{
			{Target: targets.Target{Provider: targets.ProviderCostco, Account: "", LookbackDays: 14}, Err: nil},
			{Target: targets.Target{Provider: targets.ProviderCostco, Account: "default", LookbackDays: 30}, Err: os.ErrPermission},
		})
		require.Len(t, mixedTargetScopes, 1)
		assert.Equal(t, "", mixedTargetScopes[0].Account)
		assert.Equal(t, 14, mixedTargetScopes[0].LookbackDays)

		// Live (DryRun: false) multi-sync with real SQLite persists raw "" for legacy and "default"
		// for named default so retry commands target the right account.
		store, err := storage.NewStorage(filepath.Join(t.TempDir(), "coexist_unmatched.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		today := time.Now().UTC().Truncate(24 * time.Hour)
		monarchStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			q := string(body)
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.Contains(q, "allTransactions"):
				_, _ = io.WriteString(w, `{"data":{"allTransactions":{"totalCount":0,"results":[]}}}`)
			case strings.Contains(q, "categories"):
				_, _ = io.WriteString(w, `{"data":{"categories":[{"id":"cat-groceries","name":"Groceries","isDisabled":false,"group":{"id":"g1","name":"Food","type":"expense"}}]}}`)
			default:
				_, _ = io.WriteString(w, `{"data":{"myHousehold":{"id":"hh-1","name":"Home","users":[]}}}`)
			}
		}))
		defer monarchStub.Close()

		mClient, err := monarch.NewClient(&monarch.ClientOptions{
			BaseURL: monarchStub.URL,
			Cookie:  "session_id=test",
		})
		require.NoError(t, err)
		serviceClients := &clients.Clients{
			Monarch:     mClient,
			Categorizer: categorizer.NewCategorizerWithBackend(&stubCostcoCatBackend{}, clients.NewStorageCache(store, slog.New(slog.DiscardHandler))),
		}

		cfg := &config.Config{
			Providers: config.ProvidersConfig{
				Costco: config.CostcoConfig{
					LookbackDays: 14,
					Owner:        "Shared",
				},
			},
		}
		orderLegacy := &stubCostcoSyncOrder{
			id: "CST-LEG-UNMATCHED", date: today, total: 55.00,
			items: []providers.OrderItem{stubCostcoSyncItem{name: "Coffee", price: 55.00}},
		}
		orderNamedDef := &stubCostcoSyncOrder{
			id: "CST-DEF-UNMATCHED", date: today, total: 66.00,
			items: []providers.OrderItem{stubCostcoSyncItem{name: "Olive Oil", price: 66.00}},
		}
		flags, err := ParseMultiSyncFlags(nil, nil) // DryRun: false
		require.NoError(t, err)

		res, err := RunMultiSyncWithDeps(context.Background(), cfg, flags, store, MultiSyncDeps{
			Discover: func(*config.Config) (targets.Discovery, error) {
				return targets.Discovery{CostcoAccounts: []string{"", "default"}}, nil
			},
			Preflight: func(pctx context.Context) (sync.PreflightSummary, error) {
				return sync.MonarchPreflight(pctx, serviceClients)
			},
			RunTarget: func(tctx context.Context, target targets.Target, claims *sync.TransactionClaims) (*sync.Result, error) {
				return sync.RunTargetOrchestration(tctx, target, claims, sync.TargetRunConfig{
					Config:  cfg,
					Clients: serviceClients,
					Storage: store,
					Logger:  slog.New(slog.DiscardHandler),
					Account: target.SyncAccount(),
					DryRun:  false,
					CreateProvider: func(_ context.Context, _ targets.Target, acct string) (providers.OrderProvider, error) {
						if acct == "" {
							return &stubCostcoOrderProvider{orders: []providers.Order{orderLegacy}}, nil
						}
						return &stubCostcoOrderProvider{orders: []providers.Order{orderNamedDef}}, nil
					},
				})
			},
		}, io.Discard)
		require.NoError(t, err)
		require.Len(t, res.Targets, 2)

		unmatchedRows, err := store.ListUnmatchedOrders(storage.UnmatchedFilter{})
		require.NoError(t, err)
		byOrder := make(map[string]storage.UnmatchedOrder, len(unmatchedRows))
		for _, u := range unmatchedRows {
			byOrder[u.OrderID] = u
		}
		require.Contains(t, byOrder, "CST-LEG-UNMATCHED")
		require.Contains(t, byOrder, "CST-DEF-UNMATCHED")
		assert.Equal(t, "", byOrder["CST-LEG-UNMATCHED"].Account, "legacy Costco unmatched row must persist empty account")
		assert.Equal(t, "default", byOrder["CST-DEF-UNMATCHED"].Account, "named default Costco unmatched row must persist 'default'")
		assert.Equal(t, "itemize costco -days 14", sync.FormatRetryCommand("costco", byOrder["CST-LEG-UNMATCHED"].Account, 14))
		assert.Equal(t, "itemize costco -account default -days 14", sync.FormatRetryCommand("costco", byOrder["CST-DEF-UNMATCHED"].Account, 14))
	})
}
