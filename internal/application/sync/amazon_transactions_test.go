package sync

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	amazongo "github.com/eshaffer321/amazon-go"
	"github.com/eshaffer321/itemize/internal/adapters/clients"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeAmazonSyncClient struct {
	orders           []*amazongo.Order
	transactions     map[string][]*amazongo.Transaction
	transactionErrs  map[string]error
	fetchOrdersErr   error
	healthErr        error
	cookiesSaved     bool
	transactionCalls []string
}

func (f *fakeAmazonSyncClient) FetchOrders(_ context.Context, _ amazongo.FetchOptions) ([]*amazongo.Order, error) {
	return f.orders, f.fetchOrdersErr
}

func (f *fakeAmazonSyncClient) FetchOrder(_ context.Context, orderID string) (*amazongo.Order, error) {
	for _, o := range f.orders {
		if o != nil && o.ID == orderID {
			return o, nil
		}
	}
	return nil, nil
}

func (f *fakeAmazonSyncClient) FetchTransactions(_ context.Context, orderID string) ([]*amazongo.Transaction, error) {
	f.transactionCalls = append(f.transactionCalls, orderID)
	if err := f.transactionErrs[orderID]; err != nil {
		return nil, err
	}
	return f.transactions[orderID], nil
}

func (f *fakeAmazonSyncClient) HealthCheck() error { return f.healthErr }
func (f *fakeAmazonSyncClient) SaveCookies() error {
	f.cookiesSaved = true
	return nil
}

type stubReturnAmazonProvider struct {
	*amazonprovider.Provider
	returns   []amazonprovider.ReturnRecord
	returnErr error
}

func (p *stubReturnAmazonProvider) FetchReturns(_ context.Context) ([]amazonprovider.ReturnRecord, error) {
	return p.returns, p.returnErr
}

func TestOrchestrator_Run_AmazonTransactionsErrorVsEmptyPending(t *testing.T) {
	ctx := context.Background()
	orderDate := time.Now().UTC().AddDate(0, 0, -2).Truncate(24 * time.Hour)

	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	fakeClient := &fakeAmazonSyncClient{
		orders: []*amazongo.Order{
			{
				ID:    "114-1111111-1111111",
				Date:  orderDate,
				Total: 42.50,
				Items: []*amazongo.OrderItem{{Name: "Desk Lamp", Price: 42.50, Quantity: 1}},
			},
			{
				ID:    "114-2222222-2222222",
				Date:  orderDate,
				Total: 19.99,
				Items: []*amazongo.OrderItem{{Name: "Paperback", Price: 19.99, Quantity: 1}},
			},
		},
		transactionErrs: map[string]error{
			"114-1111111-1111111": errors.New("temporary HTML parse glitch"),
		},
	}

	provider := &stubReturnAmazonProvider{
		Provider: amazonprovider.NewProviderWithClient(reconciliationTestLogger(), &amazonprovider.ProviderConfig{Profile: "personal"}, fakeClient),
	}

	txSvc := &integTxService{
		categories: []*monarch.TransactionCategory{
			{ID: "cat-home", Name: "Home", Group: &monarch.CategoryGroup{Type: "expense"}},
		},
		splits: map[string][]*monarch.TransactionSplit{},
		txns:   map[string]*monarch.Transaction{},
	}
	mClient := &monarch.Client{
		Transactions: txSvc,
		Tags:         &integTagService{txns: txSvc.txns, calls: &txSvc.calls},
		Household:    &integHouseholdService{hh: &monarch.Household{}},
	}
	cat := categorizer.NewCategorizer(&stubLLMChat{response: `{"categorizations":[]}`}, nil, "test-model")
	orch := NewOrchestrator(provider, &clients.Clients{Monarch: mClient, Categorizer: cat}, store, reconciliationTestLogger())

	res, err := orch.Run(ctx, Options{
		DryRun:       false,
		LookbackDays: 14,
		Account:      "personal",
	})
	require.NoError(t, err)
	require.NotNil(t, res)

	assert.Equal(t, 1, res.ErrorCount)
	assert.Equal(t, 1, res.PendingCount)
	assert.Equal(t, 0, res.UnmatchedCount)

	byID := make(map[string]OrderReport, len(res.OrderReports))
	for _, r := range res.OrderReports {
		byID[r.OrderID] = r
	}

	// Order 1: transient FetchTransactions failure must be OutcomeError with
	// no unmatched_orders row and no pending processing record.
	errReport := byID["114-1111111-1111111"]
	assert.Equal(t, OutcomeError, errReport.Outcome)
	assert.Equal(t, handlers.SkipReasonTransactionsUnavailable, errReport.Reason)

	unmatched1, err := store.GetUnmatchedOrder("114-1111111-1111111")
	require.NoError(t, err)
	assert.Nil(t, unmatched1)

	rec1, err := store.GetRecord("114-1111111-1111111")
	require.NoError(t, err)
	require.NotNil(t, rec1)
	assert.Equal(t, "failed", rec1.Status)
	assert.NotEqual(t, "pending", rec1.Status)

	// Order 2: genuine empty transactions (nil, nil) still records pending + unmatched_orders.
	pendingReport := byID["114-2222222-2222222"]
	assert.Equal(t, OutcomePending, pendingReport.Outcome)
	assert.Contains(t, pendingReport.Reason, handlers.SkipReasonNotCharged)

	unmatched2, err := store.GetUnmatchedOrder("114-2222222-2222222")
	require.NoError(t, err)
	require.NotNil(t, unmatched2)
	assert.Equal(t, handlers.SkipReasonNotCharged, unmatched2.Reason)

	rec2, err := store.GetRecord("114-2222222-2222222")
	require.NoError(t, err)
	require.NotNil(t, rec2)
	assert.Equal(t, "pending", rec2.Status)
}
