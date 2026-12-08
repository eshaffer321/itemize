package sync

import (
	"context"
	"testing"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Regression: an -order-id dry run for an order with an exchanged item matched
// the $34.42 charge that the exchange's replacement order had already
// itemized, because orders left out by -order-id never reserved their
// transactions. A real run would have overwritten that charge's notes.
func TestPrepareClaims_ReservesEveryOtherOrdersCharges(t *testing.T) {
	store := storage.NewMockRepository()
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "112-2222222-2222222", Status: "success", TransactionID: "replacement-charge",
	}))
	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "112-1111111-1111111", Status: "success", TransactionID: "own-charge",
	}))
	orch := &Orchestrator{storage: store, logger: reconciliationTestLogger()}
	ownOrder := new(MockOrder)
	ownOrder.On("GetID").Return("112-1111111-1111111")

	for _, opts := range []Options{{}, {OrderID: "112-1111111-1111111"}, {Force: true}} {
		claims, err := orch.prepareClaims(context.Background(), []providers.Order{ownOrder}, nil, opts)
		require.NoError(t, err)
		assert.Equal(t, map[string]bool{"replacement-charge": true}, claims.usedFor("112-1111111-1111111"))
		assert.Equal(t, map[string]bool{"replacement-charge": true, "own-charge": true}, claims.usedFor("new-order"))
	}
}
