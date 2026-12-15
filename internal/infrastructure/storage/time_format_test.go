package storage

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/testutil/testenv"
)

// A time parsed from an offset that isn't the local zone's (e.g. a Walmart
// "2026-10-31T19:11:53-07:00" read on a machine in MDT) carries an unnamed
// fixed zone. time.Time.String renders that as "-0700 -0700", which the
// SQLite driver can't parse back, so GetRecord failed with a Scan error.
func TestStorage_SaveRecord_UnnamedFixedZoneRoundTrips(t *testing.T) {
	tmpDB := createTempDB(t)
	defer os.Remove(tmpDB)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	orderDate := time.Date(2026, 10, 31, 19, 11, 53, 0, time.FixedZone("", -7*3600))
	record := &ProcessingRecord{
		OrderID:     "02796073446817290005",
		Provider:    "walmart",
		OrderDate:   orderDate,
		ProcessedAt: time.Now().Truncate(time.Second),
		Status:      "success",
	}
	require.NoError(t, store.SaveRecord(record))

	got, err := store.GetRecord(record.OrderID)
	require.NoError(t, err)
	assert.True(t, got.OrderDate.Equal(orderDate), "got %v, want %v", got.OrderDate, orderDate)

	attempts, err := store.GetAttemptsByOrderID(record.OrderID)
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	assert.True(t, attempts[0].OrderDate.Equal(orderDate))
}

// Rows already written in the unparseable "-0700 -0700" form must be
// repaired by a migration so they can be loaded again.
func TestMigrations_RepairUnnamedZoneTimestamps(t *testing.T) {
	tmpDB := createTempDB(t)
	defer os.Remove(tmpDB)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)

	_, err = store.db.Exec(`INSERT INTO processing_records (order_id, provider, order_date, processed_at, status, items_json, splits_json,
		 order_total, order_subtotal, order_tax, order_tip, transaction_amount, split_count, item_count, match_confidence)
		VALUES ('legacy', 'walmart', '2026-10-31 19:11:53 -0700 -0700', '2026-11-03 20:24:55.856105 -0700 -0700 m=+92.443189668', 'success', '[]', '[]',
		 5.90, 5.50, 0.40, 0, -5.90, 1, 1, 1)`)
	require.NoError(t, err)
	// Re-run migration 00011 (and any later migrations) against the legacy row on the next open.
	_, err = store.db.Exec(`DELETE FROM goose_db_version WHERE version_id >= 11`)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	store, err = NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	got, err := store.GetRecord("legacy")
	require.NoError(t, err)
	want := time.Date(2026, 10, 31, 19, 11, 53, 0, time.FixedZone("", -7*3600))
	assert.True(t, got.OrderDate.Equal(want), "got %v, want %v", got.OrderDate, want)
	wantProcessed := time.Date(2026, 11, 3, 20, 24, 55, 856105000, time.FixedZone("", -7*3600))
	assert.True(t, got.ProcessedAt.Equal(wantProcessed), "got %v, want %v", got.ProcessedAt, wantProcessed)
}

func TestWithTimeFormat(t *testing.T) {
	tests := []struct{ in, want string }{
		{"monarch_sync.db", "monarch_sync.db?_time_format=sqlite"},
		{"file:monarch_sync.db?cache=shared", "file:monarch_sync.db?cache=shared&_time_format=sqlite"},
		{"monarch_sync.db?_time_format=datetime", "monarch_sync.db?_time_format=datetime"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, withTimeFormat(tt.in), tt.in)
	}
}

func TestNewStorage_SetsBusyTimeoutAndForeignKeysOnPooledConnections(t *testing.T) {
	testenv.Isolate(t)
	tmpDB := createTempDB(t)
	defer os.Remove(tmpDB)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Hold two connections open simultaneously so the pool opens a second
	// connection and both must have busy_timeout and foreign_keys configured.
	ctx := context.Background()
	c1, err := store.db.Conn(ctx)
	require.NoError(t, err)
	defer c1.Close()

	c2, err := store.db.Conn(ctx)
	require.NoError(t, err)
	defer c2.Close()

	for i, c := range []*struct {
		queryRow func(string, ...any) interface{ Scan(...any) error }
	}{
		{queryRow: func(q string, args ...any) interface{ Scan(...any) error } {
			return c1.QueryRowContext(ctx, q, args...)
		}},
		{queryRow: func(q string, args ...any) interface{ Scan(...any) error } {
			return c2.QueryRowContext(ctx, q, args...)
		}},
	} {
		var timeoutMs int
		require.NoError(t, c.queryRow("PRAGMA busy_timeout").Scan(&timeoutMs), "conn %d", i)
		assert.Equal(t, 5000, timeoutMs, "conn %d", i)

		var fk int
		require.NoError(t, c.queryRow("PRAGMA foreign_keys").Scan(&fk), "conn %d", i)
		assert.Equal(t, 1, fk, "conn %d", i)
	}

	// Preserves caller-supplied busy_timeout overrides while normalizing
	// conflicting foreign_keys settings back to ON (1).
	assert.Equal(t,
		"test.db?_pragma=busy_timeout(1000)&_pragma=foreign_keys(1)",
		withSQLitePragmas("test.db?_pragma=busy_timeout(1000)"),
	)
	assert.Equal(t,
		"test.db?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)",
		withSQLitePragmas("test.db"),
	)
	assert.Equal(t,
		"test.db?_pragma=busy_timeout(1000)&_pragma=foreign_keys(1)",
		withSQLitePragmas("test.db?_pragma=foreign_keys(0)&_pragma=busy_timeout(1000)"),
	)
	assert.Equal(t,
		"test.db?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)",
		withSQLitePragmas("test.db?_pragma=FOREIGN_KEYS(OFF)"),
	)
	assert.Equal(t,
		"test.db?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)",
		withSQLitePragmas("test.db?_pragma=foreign_keys%280%29"),
	)
	assert.Equal(t,
		"test.db?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)",
		withSQLitePragmas("test.db?_pragma=main.foreign_keys(0)"),
	)

	// Opening NewStorage with a conflicting foreign_keys(0) DSN still enforces
	// foreign keys on pooled connections while honoring a custom busy_timeout.
	overrideDB := createTempDB(t)
	defer os.Remove(overrideDB)
	overrideStore, err := NewStorage(overrideDB + "?_pragma=foreign_keys(0)&_pragma=busy_timeout(1234)")
	require.NoError(t, err)
	defer overrideStore.Close()

	var customTimeout, enforcedFK int
	require.NoError(t, overrideStore.db.QueryRow("PRAGMA busy_timeout").Scan(&customTimeout))
	assert.Equal(t, 1234, customTimeout)
	require.NoError(t, overrideStore.db.QueryRow("PRAGMA foreign_keys").Scan(&enforcedFK))
	assert.Equal(t, 1, enforcedFK)

	// A nonexistent nonzero RunID must be rejected by the foreign key constraint.
	err = overrideStore.LogAPICall(&APICall{
		RunID:         999999,
		OrderID:       "ORD-ORPHAN-RUN",
		TransactionID: "tx-orphan",
		Phase:         "intent",
		Method:        "Transactions.Update",
		RequestJSON:   `{}`,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "FOREIGN KEY constraint failed")
}

func TestStorage_LogAPICallZeroRunIDPreservesSnapshotUnderForeignKeys(t *testing.T) {
	testenv.Isolate(t)
	tmpDB := createTempDB(t)
	defer os.Remove(tmpDB)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// When StartSyncRun fails and runID is 0, LogAPICall must store NULL run_id
	// rather than violating FOREIGN KEY (run_id) REFERENCES sync_runs(id), and
	// SaveTransactionSnapshot must preserve the original undo baseline on retry.
	require.NoError(t, store.SaveTransactionSnapshot(&TransactionSnapshot{
		RunID:                0,
		OrderID:              "ORD-ZERO-RUN",
		TransactionID:        "tx-zero-run",
		Role:                 SnapshotRoleMatched,
		OriginalAmount:       -25.00,
		OriginalCategoryID:   "cat-orig",
		OriginalCategoryName: "Original Category",
		OriginalNotes:        "original notes",
	}))
	require.NoError(t, store.LogAPICall(&APICall{
		RunID:         0,
		OrderID:       "ORD-ZERO-RUN",
		TransactionID: "tx-zero-run",
		Phase:         "intent",
		Method:        "Transactions.Update",
		RequestJSON:   `{"category":"cat-new"}`,
		DryRun:        false,
	}))

	calls, err := store.GetAPICallsByOrderID("ORD-ZERO-RUN")
	require.NoError(t, err)
	require.Len(t, calls, 1)
	assert.Equal(t, int64(0), calls[0].RunID)
	assert.Equal(t, "intent", calls[0].Phase)

	// A later retry seeing mutated Monarch state must NOT overwrite OriginalCategoryID/OriginalNotes.
	retryRunID, err := store.StartSyncRun("walmart", 14, false)
	require.NoError(t, err)
	require.NoError(t, store.SaveTransactionSnapshot(&TransactionSnapshot{
		RunID:                retryRunID,
		OrderID:              "ORD-ZERO-RUN",
		TransactionID:        "tx-zero-run",
		Role:                 SnapshotRoleMatched,
		OriginalAmount:       -25.00,
		OriginalCategoryID:   "cat-mutated",
		OriginalCategoryName: "Mutated Category",
		OriginalNotes:        "mutated notes",
	}))

	snaps, err := store.GetTransactionSnapshots("ORD-ZERO-RUN")
	require.NoError(t, err)
	require.Len(t, snaps, 1)
	assert.Equal(t, "cat-orig", snaps[0].OriginalCategoryID)
	assert.Equal(t, "original notes", snaps[0].OriginalNotes)
}
