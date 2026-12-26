package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	targetgo "github.com/daslicious/target-go"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/adapters/providers/target"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTargetSessionPath(t *testing.T) {
	t.Setenv("ITEMIZE_TARGET_DIR", "/srv/itemize/target")
	path, err := TargetSessionPath("partner")
	require.NoError(t, err)
	assert.Equal(t, "/srv/itemize/target/session-partner.json", path)

	t.Setenv("ITEMIZE_TARGET_DIR", "")
	t.Setenv("HOME", "/home/someone")
	path, err = TargetSessionPath("")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join("/home/someone", ".itemize", "target", "session-default.json"), path)

	_, err = TargetSessionPath("a/b")
	assert.Error(t, err)
}

func TestPrintTargetOrdersEmpty(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, PrintTargetOrders(&buf, nil))
	var rows []TargetOrderJSON
	require.NoError(t, json.Unmarshal(buf.Bytes(), &rows))
	assert.Empty(t, rows)
	assert.Equal(t, "[]\n", buf.String())
}

func TestPrintTargetOrdersIncludesItemSKU(t *testing.T) {
	var buf bytes.Buffer
	orders := []providers.Order{
		&stubCostcoSyncOrder{
			id:    "TGT-1",
			date:  time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC),
			total: 12.99,
			items: []providers.OrderItem{
				stubCostcoSyncItem{name: "Paper Towels", price: 12.99},
			},
		},
	}
	require.NoError(t, PrintTargetOrders(&buf, orders))
	var rows []TargetOrderJSON
	require.NoError(t, json.Unmarshal(buf.Bytes(), &rows))
	require.Len(t, rows, 1)
	require.Len(t, rows[0].Items, 1)
	assert.Equal(t, "SKU-1", rows[0].Items[0].SKU)
}

func cliTestJWT(sub string, exp time.Time) string {
	payload := fmt.Sprintf(`{"sub":%q,"sut":"R","exp":%d}`, sub, exp.Unix())
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".c2ln"
}

// The renewal itself is tested in target-go (TestEnsureFresh); this checks the wiring and the
// error message ("target auth check failed") scripts can match on to tell an expired login apart.
func TestNewTargetProvider(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ITEMIZE_TARGET_DIR", dir)
	cfg := &config.Config{}

	_, err := NewTargetProviderWithContext(t.Context(), cfg, nil, "partner")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "target auth check failed")

	path := filepath.Join(dir, "session-partner.json")
	valid := &targetgo.Session{Cookie: "accessToken=" + cliTestJWT("1000", time.Now().Add(20*time.Hour)) + "; refreshToken=TGT.old"}
	require.NoError(t, targetgo.SaveSession(path, valid))
	provider, err := NewTargetProviderWithContext(t.Context(), cfg, nil, "partner")
	require.NoError(t, err, "a token good for the run is used without contacting Target")
	assert.Equal(t, "target", provider.Name())
}

func TestListTargetAccountsAndOpenTargetSession(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ITEMIZE_TARGET_DIR", dir)

	accounts, err := ListTargetAccounts()
	require.NoError(t, err)
	assert.Empty(t, accounts)

	hasCreds, detail := HasTargetCredentials("default")
	assert.False(t, hasCreds)
	assert.Contains(t, detail, "session-default.json not found")

	exp := time.Now().Add(-5 * time.Minute) // expired token must NOT sleep or call network in OpenTargetSession
	for _, name := range []string{"wife", "default"} {
		sess := &targetgo.Session{Cookie: "accessToken=" + cliTestJWT("1000", exp) + "; refreshToken=TGT.old"}
		require.NoError(t, targetgo.SaveSession(filepath.Join(dir, "session-"+name+".json"), sess))
	}

	accounts, err = ListTargetAccounts()
	require.NoError(t, err)
	assert.Equal(t, []string{"default", "wife"}, accounts)

	hasCreds, _ = HasTargetCredentials("default")
	assert.True(t, hasCreds)

	client, displayPath, err := OpenTargetSession("default", nil)
	require.NoError(t, err)
	assert.NotNil(t, client)
	assert.Contains(t, displayPath, "session-default.json")
	gotExp, ok := client.Session().AccessTokenExpiry()
	assert.True(t, ok)
	assert.WithinDuration(t, exp, gotExp, time.Second)
}

func TestResolveTargetAccount_ViaConfigHelper(t *testing.T) {
	cfg := &config.Config{}
	assert.Equal(t, "default", config.ResolveDefaultAccount(cfg, "target", ""))
	cfg.Providers.Target.AccountName = "partner"
	assert.Equal(t, "partner", config.ResolveDefaultAccount(cfg, "target", ""))
	assert.Equal(t, "override", config.ResolveDefaultAccount(cfg, "target", "override"))
}

type fakeCLITargetAPI struct {
	history   map[string][]*targetgo.OrderHistoryResponse
	store     map[string]*targetgo.StoreOrder
	online    map[string]*targetgo.OnlineOrder
	detailErr map[string]error
}

func (f *fakeCLITargetAPI) OrderHistory(_ context.Context, purchaseType string, page, _ int) (*targetgo.OrderHistoryResponse, error) {
	pages := f.history[purchaseType]
	if page > len(pages) {
		return &targetgo.OrderHistoryResponse{}, nil
	}
	return pages[page-1], nil
}

func (f *fakeCLITargetAPI) OnlineOrder(_ context.Context, id string) (*targetgo.OnlineOrder, error) {
	if err := f.detailErr[id]; err != nil {
		return nil, err
	}
	return f.online[id], nil
}

func (f *fakeCLITargetAPI) StoreOrder(_ context.Context, id string) (*targetgo.StoreOrder, error) {
	if err := f.detailErr[id]; err != nil {
		return nil, err
	}
	return f.store[id], nil
}

func (f *fakeCLITargetAPI) Invoices(_ context.Context, _ string) (*targetgo.InvoiceList, error) {
	return &targetgo.InvoiceList{}, nil
}

func (f *fakeCLITargetAPI) Invoice(_ context.Context, _, invoiceID string) (*targetgo.Invoice, error) {
	return nil, fmt.Errorf("unexpected invoice call: %s", invoiceID)
}

func TestTargetOrdersCLI(t *testing.T) {
	recentDate := time.Now().AddDate(0, 0, -1).Format(time.RFC3339)

	makeStoreDetail := func(id string) *targetgo.StoreOrder {
		return &targetgo.StoreOrder{
			StoreReceiptID:    id,
			OrderPurchaseDate: recentDate,
			GrandTotal:        15.50,
			Summary:           targetgo.Totals{GrandTotal: 15.50, TotalProductPrice: 14.00, TotalTaxes: 1.50},
			OrderLines: []targetgo.OrderLine{
				{Item: targetgo.Item{TCIN: "10001", Description: "Paper Towels", UnitPrice: 14.00}},
			},
			PaymentTransactions: []targetgo.PaymentTransaction{
				{PaymentType: "CREDIT_CARD", PaymentSubType: "VISA", Amount: 15.50},
			},
		}
	}

	makeOnlineDetail := func(id string) *targetgo.OnlineOrder {
		return &targetgo.OnlineOrder{
			OrderNumber: id,
			OrderDate:   recentDate,
			Summary:     targetgo.Totals{GrandTotal: 22.00, TotalProductPrice: 20.00, TotalTaxes: 2.00},
			Packages: []targetgo.Package{{
				OrderLines: []targetgo.OrderLine{
					{Item: targetgo.Item{TCIN: "20002", Description: "Dish Soap", UnitPrice: 20.00}},
				},
			}},
			Payments: []targetgo.PaymentTransaction{
				{PaymentType: "CREDIT_CARD", PaymentSubtype: "VISA", Amount: 22.00},
			},
		}
	}

	routerForAPI := func(t *testing.T, api target.API) *Router {
		t.Helper()
		return newTestRouter(t, RouterDeps{
			RunTargetOrders: func(ctx context.Context, _ *config.Config, logger *slog.Logger, _ string, flags SyncFlags, out io.Writer) error {
				return runTargetOrders(ctx, target.NewProvider(api, logger), flags, out)
			},
		})
	}

	t.Run("complete fetch exits 0 with valid JSON and empty stderr", func(t *testing.T) {
		api := &fakeCLITargetAPI{
			history: map[string][]*targetgo.OrderHistoryResponse{
				targetgo.PurchaseStore: {{
					TotalPages: 1,
					Orders: []targetgo.OrderSummary{{
						StoreReceiptID: "6000-0001-0001-0001",
						PlacedDate:     recentDate,
						OrderType:      "Sales",
						Summary:        targetgo.Totals{GrandTotal: 15.50},
					}},
				}},
			},
			store: map[string]*targetgo.StoreOrder{"6000-0001-0001-0001": makeStoreDetail("6000-0001-0001-0001")},
		}
		r := routerForAPI(t, api)

		code, stdout, stderr := runTestCLI(t, r, []string{"target", "orders", "-account", "personal", "-days", "7"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Empty(t, stderr)
		var rows []TargetOrderJSON
		require.NoError(t, json.Unmarshal([]byte(stdout), &rows))
		require.Len(t, rows, 1)
		assert.Equal(t, "6000-0001-0001-0001", rows[0].ID)
	})

	t.Run("partial detail failure exits 1 with valid JSON on stdout and error on stderr", func(t *testing.T) {
		api := &fakeCLITargetAPI{
			history: map[string][]*targetgo.OrderHistoryResponse{
				targetgo.PurchaseStore: {{
					TotalPages: 1,
					Orders: []targetgo.OrderSummary{{
						StoreReceiptID: "6000-0001-0001-0001",
						PlacedDate:     recentDate,
						OrderType:      "Sales",
						Summary:        targetgo.Totals{GrandTotal: 15.50},
					}},
				}},
				targetgo.PurchaseOnline: {{
					TotalPages: 1,
					Orders: []targetgo.OrderSummary{{
						OrderNumber: "910000000000001",
						PlacedDate:  recentDate,
						OrderType:   "Sales",
						Summary:     targetgo.Totals{GrandTotal: 22.00},
					}},
				}},
			},
			online:    map[string]*targetgo.OnlineOrder{"910000000000001": makeOnlineDetail("910000000000001")},
			detailErr: map[string]error{"6000-0001-0001-0001": errors.New("target: HTTP 500")},
		}
		r := routerForAPI(t, api)

		code, stdout, stderr := runTestCLI(t, r, []string{"target", "orders", "-account", "personal", "-days", "7"}, "")
		assert.Equal(t, ExitCodeError, code)
		assert.Contains(t, stderr, "target orders fetch incomplete (1 error)")
		assert.Contains(t, stderr, "6000-0001-0001-0001")
		var rows []TargetOrderJSON
		require.NoError(t, json.Unmarshal([]byte(stdout), &rows))
		require.Len(t, rows, 1)
		assert.Equal(t, "910000000000001", rows[0].ID)
	})

	incompleteStorePages := func() []*targetgo.OrderHistoryResponse {
		var pages []*targetgo.OrderHistoryResponse
		for p := 0; p < 10; p++ {
			orders := make([]targetgo.OrderSummary, 10)
			for i := range orders {
				if p == 0 && i == 0 {
					orders[i] = targetgo.OrderSummary{
						StoreReceiptID: "6000-0001-0001-0001",
						PlacedDate:     recentDate,
						OrderType:      "Sales",
						Summary:        targetgo.Totals{GrandTotal: 15.50},
					}
					continue
				}
				orders[i] = targetgo.OrderSummary{
					StoreReceiptID: fmt.Sprintf("6000-0001-%04d-%04d", p, i),
					PlacedDate:     recentDate,
					OrderType:      "Return",
					Summary:        targetgo.Totals{GrandTotal: 5.00},
				}
			}
			pages = append(pages, &targetgo.OrderHistoryResponse{TotalPages: 11, Orders: orders})
		}
		return pages
	}

	t.Run("incomplete history exits 1 with valid JSON on stdout and error on stderr", func(t *testing.T) {
		api := &fakeCLITargetAPI{
			history: map[string][]*targetgo.OrderHistoryResponse{
				targetgo.PurchaseStore: incompleteStorePages(),
			},
			store: map[string]*targetgo.StoreOrder{"6000-0001-0001-0001": makeStoreDetail("6000-0001-0001-0001")},
		}
		r := routerForAPI(t, api)

		code, stdout, stderr := runTestCLI(t, r, []string{"target", "orders", "-account", "personal", "-days", "7"}, "")
		assert.Equal(t, ExitCodeError, code)
		assert.Contains(t, stderr, "target orders fetch incomplete (1 error)")
		assert.Contains(t, stderr, target.ErrOrderHistoryIncomplete.Error())
		var rows []TargetOrderJSON
		require.NoError(t, json.Unmarshal([]byte(stdout), &rows))
		require.Len(t, rows, 1)
		assert.Equal(t, "6000-0001-0001-0001", rows[0].ID)
	})

	t.Run("runTargetOrders wraps ErrOrderHistoryIncomplete and pluralizes multiple errors", func(t *testing.T) {
		detailCause := errors.New("target: HTTP 502")
		api := &fakeCLITargetAPI{
			history: map[string][]*targetgo.OrderHistoryResponse{
				targetgo.PurchaseStore: incompleteStorePages(),
				targetgo.PurchaseOnline: {{
					TotalPages: 1,
					Orders: []targetgo.OrderSummary{{
						OrderNumber: "910000000000001",
						PlacedDate:  recentDate,
						OrderType:   "Sales",
						Summary:     targetgo.Totals{GrandTotal: 22.00},
					}},
				}},
			},
			store:     map[string]*targetgo.StoreOrder{"6000-0001-0001-0001": makeStoreDetail("6000-0001-0001-0001")},
			detailErr: map[string]error{"910000000000001": detailCause},
		}

		var buf bytes.Buffer
		err := runTargetOrders(t.Context(), target.NewProvider(api, nil), SyncFlags{LookbackDays: 7}, &buf)
		require.Error(t, err)
		assert.ErrorIs(t, err, target.ErrOrderHistoryIncomplete)
		assert.ErrorIs(t, err, detailCause)
		assert.ErrorContains(t, err, "target orders fetch incomplete (2 errors)")
		var rows []TargetOrderJSON
		require.NoError(t, json.Unmarshal(buf.Bytes(), &rows))
		require.Len(t, rows, 1)
		assert.Equal(t, "6000-0001-0001-0001", rows[0].ID)
	})

	t.Run("fatal fetch exits 1 with no JSON on stdout", func(t *testing.T) {
		api := &fakeCLITargetAPI{
			history: map[string][]*targetgo.OrderHistoryResponse{
				targetgo.PurchaseStore: {{
					TotalPages: 1,
					Orders: []targetgo.OrderSummary{{
						StoreReceiptID: "6000-0001-0001-0001",
						PlacedDate:     recentDate,
						OrderType:      "Sales",
						Summary:        targetgo.Totals{GrandTotal: 15.50},
					}},
				}},
			},
			detailErr: map[string]error{"6000-0001-0001-0001": errors.New("target: HTTP 500")},
		}
		r := routerForAPI(t, api)

		code, stdout, stderr := runTestCLI(t, r, []string{"target", "orders", "-account", "personal", "-days", "7"}, "")
		assert.Equal(t, ExitCodeError, code)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, "failed to fetch Target orders")
		assert.Contains(t, stderr, "target: HTTP 500")
	})

	t.Run("order-id path exits 0 with valid JSON and empty stderr", func(t *testing.T) {
		api := &fakeCLITargetAPI{
			online: map[string]*targetgo.OnlineOrder{"910000000000001": makeOnlineDetail("910000000000001")},
		}
		r := routerForAPI(t, api)

		code, stdout, stderr := runTestCLI(t, r, []string{"target", "orders", "-account", "personal", "-order-id", "910000000000001"}, "")
		assert.Equal(t, ExitCodeOK, code)
		assert.Empty(t, stderr)
		var rows []TargetOrderJSON
		require.NoError(t, json.Unmarshal([]byte(stdout), &rows))
		require.Len(t, rows, 1)
		assert.Equal(t, "910000000000001", rows[0].ID)
	})

	t.Run("order-id error exits 1 with empty stdout", func(t *testing.T) {
		cause := errors.New("target: HTTP 404")
		api := &fakeCLITargetAPI{
			detailErr: map[string]error{"910000000000001": cause},
		}
		r := routerForAPI(t, api)

		code, stdout, stderr := runTestCLI(t, r, []string{"target", "orders", "-account", "personal", "-order-id", "910000000000001"}, "")
		assert.Equal(t, ExitCodeError, code)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, "failed to fetch Target orders")
		assert.Contains(t, stderr, cause.Error())
	})

	t.Run("print error is returned immediately even when partial errors exist", func(t *testing.T) {
		writeErr := errors.New("broken pipe")
		api := &fakeCLITargetAPI{
			history: map[string][]*targetgo.OrderHistoryResponse{
				targetgo.PurchaseStore: {{
					TotalPages: 1,
					Orders: []targetgo.OrderSummary{{
						StoreReceiptID: "6000-0001-0001-0001",
						PlacedDate:     recentDate,
						OrderType:      "Sales",
						Summary:        targetgo.Totals{GrandTotal: 15.50},
					}},
				}},
				targetgo.PurchaseOnline: {{
					TotalPages: 1,
					Orders: []targetgo.OrderSummary{{
						OrderNumber: "910000000000001",
						PlacedDate:  recentDate,
						OrderType:   "Sales",
						Summary:     targetgo.Totals{GrandTotal: 22.00},
					}},
				}},
			},
			online:    map[string]*targetgo.OnlineOrder{"910000000000001": makeOnlineDetail("910000000000001")},
			detailErr: map[string]error{"6000-0001-0001-0001": errors.New("target: HTTP 500")},
		}

		err := runTargetOrders(t.Context(), target.NewProvider(api, nil), SyncFlags{LookbackDays: 7}, failingWriter{err: writeErr})
		require.Error(t, err)
		assert.ErrorIs(t, err, writeErr)
		assert.NotContains(t, err.Error(), "incomplete")
	})
}

func TestDefaultRunTargetOrdersRespectsContext(t *testing.T) {
	testenv.Isolate(t)
	dir := t.TempDir()
	t.Setenv("ITEMIZE_TARGET_DIR", dir)

	// Token expires within targetRenewWindow (15m), so EnsureFresh waits on ctx.Done().
	exp := time.Now().Add(5 * time.Minute)
	sess := &targetgo.Session{Cookie: "accessToken=" + cliTestJWT("1000", exp) + "; refreshToken=TGT.old"}
	require.NoError(t, targetgo.SaveSession(filepath.Join(dir, "session-partner.json"), sess))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	var buf bytes.Buffer
	err := defaultRunTargetOrders(ctx, &config.Config{}, nil, "partner", SyncFlags{LookbackDays: 7}, &buf)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, buf.String())
}
