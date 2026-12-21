package handlers

import (
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildAndSummarizeMatchDiagnostics(t *testing.T) {
	orderDate := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)

	t.Run("zero retailer transactions", func(t *testing.T) {
		raw := BuildMatchDiagnostics("ORD-1", orderDate, 84.19, nil, nil)
		require.NotEmpty(t, raw)
		assert.Equal(t, "0 retailer txns in Monarch window", SummarizeMatchDiagnostics(raw))
	})

	t.Run("surfaces closest amount mismatch within date window", func(t *testing.T) {
		txns := []*monarch.Transaction{
			{ID: "tx-far", Amount: -150.00, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 12)}},
			{ID: "tx-close", Amount: -86.19, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}},
		}
		raw := BuildMatchDiagnostics("ORD-2", orderDate, 84.19, txns, map[string]bool{})
		summary := SummarizeMatchDiagnostics(raw)
		assert.Contains(t, summary, "-$86.19")
		assert.Contains(t, summary, "2026-11-21")
		assert.Contains(t, summary, "off by $2.00")
	})

	t.Run("surfaces closest date mismatch when amount matches", func(t *testing.T) {
		txns := []*monarch.Transaction{
			{ID: "tx-late", Amount: -84.19, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 8)}},
		}
		raw := BuildMatchDiagnostics("ORD-3", orderDate, 84.19, txns, map[string]bool{})
		summary := SummarizeMatchDiagnostics(raw)
		assert.Contains(t, summary, "-$84.19")
		assert.Contains(t, summary, "8d apart")
	})

	t.Run("negative expected refund classifies purchase debits as wrong_sign and surfaces out-of-window credit", func(t *testing.T) {
		txns := []*monarch.Transaction{
			{ID: "tx-debit-same-day", Amount: -15.00, Date: monarch.Date{Time: orderDate}},
			{ID: "tx-credit-late", Amount: 15.00, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 8)}},
		}
		raw := BuildMatchDiagnostics("WM-REF-1", orderDate, -15.00, txns, map[string]bool{})
		assert.Contains(t, raw, `"id":"tx-debit-same-day"`)
		assert.Contains(t, raw, `"reason":"wrong_sign"`)

		summary := SummarizeMatchDiagnostics(raw)
		assert.Contains(t, summary, "+$15.00")
		assert.Contains(t, summary, "8d apart")
		assert.NotContains(t, summary, "-$15.00")
	})
}
