package sync

import (
	"log/slog"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// NewOrchestrator builds the one matcher every handler shares. These cases pin
// the window it ships with (±$0.01, ±5 days, inclusive) so editing the wiring
// fails here, not only in the matcher package's own tests.
func TestNewOrchestrator_MatchesWithinDocumentedWindowOnly(t *testing.T) {
	orch := NewOrchestrator(nil, nil, nil, slog.New(slog.DiscardHandler))
	orderDate := time.Date(2025, 10, 10, 0, 0, 0, 0, time.UTC)
	order := &mockSimpleOrder{id: "ORDER-WINDOW", date: orderDate, total: 100.00, providerName: "Costco"}

	tests := []struct {
		name      string
		amount    float64
		date      time.Time
		wantMatch bool
	}{
		{"exact amount, same day", -100.00, orderDate, true},
		{"one cent off", -100.01, orderDate, true},
		{"two cents off", -100.02, orderDate, false},
		{"exactly 5 days later", -100.00, orderDate.AddDate(0, 0, 5), true},
		{"5 days and 1 minute later", -100.00, orderDate.AddDate(0, 0, 5).Add(time.Minute), false},
		{"exactly 5 days earlier", -100.00, orderDate.AddDate(0, 0, -5), true},
		{"6 days earlier", -100.00, orderDate.AddDate(0, 0, -6), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			txns := []*monarch.Transaction{{ID: "txn-1", Amount: tt.amount, Date: toMonarchDate(tt.date)}}
			result, err := orch.matcher.FindMatch(order, txns, map[string]bool{})
			require.NoError(t, err)
			assert.Equal(t, tt.wantMatch, result != nil)
		})
	}
}
