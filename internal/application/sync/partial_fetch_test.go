package sync

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Issue #283: a partial provider fetch failure (one source failed, another
// returned orders) must surface in the run result while the fetched orders are
// still processed.
func TestOrchestrator_Run_PartialFetchErrors(t *testing.T) {
	ctx := context.Background()
	orderDate := time.Now().AddDate(0, 0, -2).Truncate(24 * time.Hour)
	errReceipts := errors.New("failed to get receipts: decode: unexpected shape")

	newRun := func(t *testing.T, orders []providers.Order, partial []error) *Orchestrator {
		t.Helper()
		store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		txSvc := &integTxService{
			categories: []*monarch.TransactionCategory{
				{ID: "cat-groc", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense"}},
			},
			splits: map[string][]*monarch.TransactionSplit{},
			txns: map[string]*monarch.Transaction{
				"TXN-1": {
					ID:       "TXN-1",
					Date:     monarch.Date{Time: orderDate},
					Amount:   -25.00,
					Merchant: &monarch.Merchant{Name: "COSTCO"},
					Category: &monarch.TransactionCategory{ID: "cat-groc", Name: "Groceries"},
				},
			},
		}
		mClient := &monarch.Client{
			Transactions: txSvc,
			Tags:         &integTagService{txns: txSvc.txns, calls: &txSvc.calls},
			Household:    &integHouseholdService{hh: &monarch.Household{}},
		}
		llm := &stubLLMChat{
			response: `{"categorizations":[{"item_name":"Organic Milk","category_id":"cat-groc","category_name":"Groceries","confidence":0.95}]}`,
		}
		cat := categorizer.NewCategorizer(llm, nil, "test-model")
		prov := &integProvider{name: "costco", display: "Costco", orders: orders, partialErrors: partial}
		return NewOrchestrator(prov, &clients.Clients{Monarch: mClient, Categorizer: cat}, store, reconciliationTestLogger())
	}

	t.Run("partial error is counted and orders are still processed", func(t *testing.T) {
		orch := newRun(t, []providers.Order{
			&mockSimpleOrder{
				id:           "ORD-PARTIAL-1",
				date:         orderDate,
				total:        25.00,
				subtotal:     25.00,
				providerName: "Costco",
				items:        []providers.OrderItem{&mockOrderItem{name: "Organic Milk", price: 25.00, quantity: 1}},
			},
		}, []error{errReceipts})

		res, err := orch.Run(ctx, Options{DryRun: true, LookbackDays: 7})
		require.NoError(t, err)
		assert.Equal(t, 1, res.ErrorCount)
		assert.Equal(t, 1, res.ProcessedCount, "fetched orders must still be processed")
		require.Len(t, res.Errors, 1)
		assert.ErrorIs(t, res.Errors[0], errReceipts)
		require.Len(t, res.NonOrderErrors, 1)
		assert.ErrorIs(t, res.NonOrderErrors[0], errReceipts)
	})

	t.Run("partial error with zero orders is not a clean empty run", func(t *testing.T) {
		orch := newRun(t, nil, []error{errReceipts})

		res, err := orch.Run(ctx, Options{DryRun: true, LookbackDays: 7})
		require.NoError(t, err)
		assert.Equal(t, 1, res.ErrorCount)
		assert.Equal(t, 0, res.ProcessedCount)
		assert.Equal(t, 0, res.FetchSummary.OrdersFetched)
		require.Len(t, res.NonOrderErrors, 1)
	})

	t.Run("no partial errors leaves the run clean", func(t *testing.T) {
		orch := newRun(t, nil, nil)

		res, err := orch.Run(ctx, Options{DryRun: true, LookbackDays: 7})
		require.NoError(t, err)
		assert.Zero(t, res.ErrorCount)
		assert.Empty(t, res.NonOrderErrors)
	})
}
