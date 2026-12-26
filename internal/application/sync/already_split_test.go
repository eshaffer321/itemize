package sync

import (
	"context"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An already-split skip from any handler must reserve the transaction for
// split recovery, write nothing and leave the order unrecorded. These drive the
// real handler dispatch. (A Walmart provider order can't be built outside its
// package without a live ledger client; its dispatch line is the same.)
func TestProcessOrder_AlreadySplit_ReservesForRecoveryAndWritesNothing(t *testing.T) {
	orderDate := time.Now().UTC().Truncate(24 * time.Hour)
	tests := []struct {
		name     string
		order    providers.Order
		merchant string
	}{
		{
			name: "amazon handler",
			order: amazonprovider.NewOrder(&amazonprovider.ParsedOrder{
				ID: "112-ALREADY-SPLIT", Date: orderDate, Total: 50, Subtotal: 50,
				Items:        []*amazonprovider.ParsedOrderItem{{Name: "Organic Milk", Price: 50, Quantity: 1}},
				Transactions: []*amazonprovider.ParsedTransaction{{Date: orderDate, Amount: 50, Type: "charge", Last4: "1234"}},
			}, nil),
			merchant: "Amazon",
		},
		{
			name: "simple handler",
			order: &mockSimpleOrder{
				id: "COSTCO-ALREADY-SPLIT", date: orderDate, total: 50, subtotal: 50, providerName: "Costco",
				items: []providers.OrderItem{&mockOrderItem{name: "Organic Milk", price: 50, quantity: 1}},
			},
			merchant: "Costco",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := storage.NewMockRepository()
			hm := &stubHandlerMonarch{}
			orch := newReviewTestOrchestrator(store, &stubLLMChat{}, hm, nil)
			txns := []*monarch.Transaction{{ID: "txn-split", Amount: -50, Date: monarch.Date{Time: orderDate}, HasSplits: true, Merchant: &monarch.Merchant{Name: tt.merchant}}}
			used := map[string]bool{}

			processed, skipped, rep, err := orch.processOrderWithReport(context.Background(), tt.order, txns, used, reviewTestCatList, reviewTestMonarchCats, Options{})

			require.NoError(t, err)
			assert.False(t, processed)
			assert.True(t, skipped)
			assert.Equal(t, OutcomeSkipped, rep.Outcome)
			assert.Equal(t, handlers.SkipReasonAlreadySplit, rep.Reason)
			assert.True(t, used["txn-split"])
			assert.True(t, orch.skippedSplits["txn-split"], "a later order that made these splits must still be able to recover them")
			assert.Empty(t, hm.updatedTxnID, "must not write to the split transaction")
			isProcessed, procErr := store.IsProcessed(tt.order.GetID())
			require.NoError(t, procErr)
			assert.False(t, isProcessed)
		})
	}
}
