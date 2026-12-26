package storage

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTimeFieldsOmitZeroInJSON(t *testing.T) {
	ts := time.Date(2026, 6, 15, 14, 30, 0, 0, time.UTC)

	t.Run("LedgerCharge.ChargedAt", func(t *testing.T) {
		rawZero, err := json.Marshal(LedgerCharge{OrderID: "ord-1"})
		require.NoError(t, err)
		var zeroMap map[string]any
		require.NoError(t, json.Unmarshal(rawZero, &zeroMap))
		assert.NotContains(t, zeroMap, "charged_at")

		rawSet, err := json.Marshal(LedgerCharge{OrderID: "ord-1", ChargedAt: ts})
		require.NoError(t, err)
		var setMap map[string]any
		require.NoError(t, json.Unmarshal(rawSet, &setMap))
		assert.Equal(t, "2026-06-15T14:30:00Z", setMap["charged_at"])
	})

	t.Run("TransactionSnapshot.CapturedAt", func(t *testing.T) {
		rawZero, err := json.Marshal(TransactionSnapshot{OrderID: "ord-1"})
		require.NoError(t, err)
		var zeroMap map[string]any
		require.NoError(t, json.Unmarshal(rawZero, &zeroMap))
		assert.NotContains(t, zeroMap, "captured_at")

		rawSet, err := json.Marshal(TransactionSnapshot{OrderID: "ord-1", CapturedAt: ts})
		require.NoError(t, err)
		var setMap map[string]any
		require.NoError(t, json.Unmarshal(rawSet, &setMap))
		assert.Equal(t, "2026-06-15T14:30:00Z", setMap["captured_at"])
	})
}
