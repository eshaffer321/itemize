package sync

import (
	"context"
	"errors"
	"fmt"
	"net/url"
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
	returns       []amazonprovider.ReturnRecord
	returnErr     error
	onFetchReturn func()
}

func (p *stubReturnAmazonProvider) FetchReturns(_ context.Context) ([]amazonprovider.ReturnRecord, error) {
	if p.onFetchReturn != nil {
		p.onFetchReturn()
	}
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

func TestOrchestrator_Run_AbortsOnFatalAmazonReturnErrorAndDegradesNonFatal(t *testing.T) {
	ctx := context.Background()
	orderDate := time.Now().UTC().AddDate(0, 0, -2).Truncate(24 * time.Hour)

	newEnv := func(t *testing.T, returnErr error) *Orchestrator {
		t.Helper()
		store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		fakeClient := &fakeAmazonSyncClient{
			orders: []*amazongo.Order{
				{
					ID:    "114-3333333-3333333",
					Date:  orderDate,
					Total: 15.00,
					Items: []*amazongo.OrderItem{{Name: "Notebook", Price: 15.00, Quantity: 1}},
				},
			},
		}
		provider := &stubReturnAmazonProvider{
			Provider:  amazonprovider.NewProviderWithClient(reconciliationTestLogger(), &amazonprovider.ProviderConfig{Profile: "personal"}, fakeClient),
			returnErr: returnErr,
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
		return NewOrchestrator(provider, &clients.Clients{Monarch: mClient, Categorizer: cat}, store, reconciliationTestLogger())
	}

	t.Run("ErrSignInRequired aborts run", func(t *testing.T) {
		orch := newEnv(t, fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrSignInRequired))
		res, err := orch.Run(ctx, Options{DryRun: false, LookbackDays: 14, Account: "personal"})
		require.Error(t, err)
		assert.Nil(t, res)
		assert.True(t, amazonprovider.IsSignInRequiredError(err))
		assert.True(t, IsProviderAuthFailure(err))
		assert.False(t, IsProviderBlockedFailure(err))

		unmatched, getErr := orch.storage.GetUnmatchedOrder("114-3333333-3333333")
		require.NoError(t, getErr)
		assert.Nil(t, unmatched, "aborted run must not process fetched orders")
	})

	t.Run("ErrBlocked aborts run", func(t *testing.T) {
		orch := newEnv(t, fmt.Errorf("failed to fetch transactions: %w", amazongo.ErrBlocked))
		res, err := orch.Run(ctx, Options{DryRun: false, LookbackDays: 14, Account: "personal"})
		require.Error(t, err)
		assert.Nil(t, res)
		assert.True(t, amazonprovider.IsBlockedError(err))
		assert.True(t, IsProviderBlockedFailure(err))
		assert.False(t, IsProviderAuthFailure(err))

		unmatched, getErr := orch.storage.GetUnmatchedOrder("114-3333333-3333333")
		require.NoError(t, getErr)
		assert.Nil(t, unmatched, "aborted run must not process fetched orders")
	})

	t.Run("non-fatal Return Center error degrades in NonOrderErrors and continues order sync", func(t *testing.T) {
		orch := newEnv(t, errors.New("amazon return-history request failed: returned status 503"))
		res, err := orch.Run(ctx, Options{DryRun: false, LookbackDays: 14, Account: "personal"})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, 1, res.ErrorCount)
		require.Len(t, res.NonOrderErrors, 1)
		assert.Contains(t, res.NonOrderErrors[0].Error(), "return-history request failed")
		assert.Equal(t, 1, res.PendingCount, "order sync should still have run after non-fatal return error")
	})

	t.Run("per-request Return Center HTTP timeout with live ctx degrades instead of aborting sync", func(t *testing.T) {
		timeoutErr := fmt.Errorf("amazon return-history request failed: %w", &url.Error{
			Op:  "Get",
			URL: "https://www.amazon.com/spr/returns/history",
			Err: context.DeadlineExceeded,
		})
		orch := newEnv(t, timeoutErr)
		res, err := orch.Run(ctx, Options{DryRun: false, LookbackDays: 14, Account: "personal"})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, 1, res.ErrorCount)
		require.Len(t, res.NonOrderErrors, 1)
		assert.ErrorIs(t, res.NonOrderErrors[0], context.DeadlineExceeded)
		assert.Equal(t, 1, res.PendingCount, "order sync must continue when only Return Center HTTP request timed out")
	})

	t.Run("context.Canceled from FetchReturns aborts run", func(t *testing.T) {
		orch := newEnv(t, fmt.Errorf("amazon return-history request failed: %w", context.Canceled))
		res, err := orch.Run(ctx, Options{DryRun: false, LookbackDays: 14, Account: "personal"})
		require.Error(t, err)
		assert.Nil(t, res)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("expired caller ctx during FetchReturns aborts run", func(t *testing.T) {
		runCtx := &toggleDeadlineCtx{Context: context.Background()}
		orch := newEnv(t, fmt.Errorf("amazon return-history request failed: %w", context.DeadlineExceeded))
		orch.provider.(*stubReturnAmazonProvider).onFetchReturn = func() {
			runCtx.expired = true
		}
		res, err := orch.Run(runCtx, Options{DryRun: false, LookbackDays: 14, Account: "personal"})
		require.Error(t, err)
		assert.Nil(t, res)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

type toggleDeadlineCtx struct {
	context.Context
	expired bool
}

func (c *toggleDeadlineCtx) Err() error {
	if c.expired {
		return context.DeadlineExceeded
	}
	return c.Context.Err()
}
