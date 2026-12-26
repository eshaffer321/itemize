package cli

import (
	"errors"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLedgerSaveFailure_ExitCodeAndJSON(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	saveErr := errors.New("monarch updated, but save processing record: disk full")
	res := &sync.Result{
		ProcessedCount: 0,
		ErrorCount:     1,
		Errors:         []error{saveErr},
		OrderReports: []sync.OrderReport{
			{
				OrderID:                 "ORD-1",
				OrderDate:               now,
				OrderTotal:              50.00,
				Outcome:                 sync.OutcomeError,
				Reason:                  saveErr.Error(),
				TransactionID:           "TXN-1",
				TransactionAmount:       -50.00,
				MatchedTransactionCount: 1,
				Splits: []sync.SplitReport{
					{CategoryID: "groc", CategoryName: "Groceries", Amount: -30.00},
					{CategoryID: "home", CategoryName: "Home", Amount: -20.00},
				},
			},
		},
	}

	assert.Equal(t, ExitCodeError, exitCodeForProviderSync(res, "amazon"))

	out, err := buildProviderSyncJSONOutput(targets.Target{Provider: "amazon"}, "", SyncFlags{JSON: true}, res, nil, now, 0)
	require.NoError(t, err)
	assert.False(t, out.OK)
	assert.Equal(t, 0, out.Summary.Processed)
	assert.Equal(t, 1, out.Summary.Failed)
	assert.Equal(t, 1, out.Summary.Matched)
	assert.Equal(t, 1, out.Summary.Split)
	require.Len(t, out.Orders, 1)
	assert.Equal(t, string(sync.OutcomeError), out.Orders[0].Outcome)
	assert.Equal(t, "TXN-1", out.Orders[0].TransactionID)
	require.Len(t, out.Errors, 1)
	assert.Contains(t, out.Errors[0], "disk full")
}
