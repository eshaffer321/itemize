package storage

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// expectedMigrationCount is the number of migrations we expect to have
// Update this when adding new migrations
// Note: goose adds a version 0 entry when initializing, so total count is migrations + 1
const expectedMigrationCount = 16
const gooseVersionCount = expectedMigrationCount + 1 // includes goose's version 0 entry

// TestMigrations_FreshDatabase tests running migrations on a fresh database
func TestMigrations_FreshDatabase(t *testing.T) {
	// Create temp database
	tmpDB := createTempDB(t)
	defer os.Remove(tmpDB)

	// Create storage (this runs migrations)
	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Verify all migrations were applied using goose_db_version table
	// Note: goose adds a version 0 entry when initializing
	var count int
	err = store.db.QueryRow("SELECT COUNT(*) FROM goose_db_version WHERE is_applied = 1").Scan(&count)
	require.NoError(t, err)
	assert.Equal(t, gooseVersionCount, count, "Should have %d version entries (including goose init)", gooseVersionCount)
}

// TestMigrations_Idempotency tests that migrations can be run multiple times
func TestMigrations_Idempotency(t *testing.T) {
	// Create temp database
	tmpDB := createTempDB(t)
	defer os.Remove(tmpDB)

	// Run migrations first time
	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	store.Close()

	// Run migrations second time (should be idempotent)
	store, err = NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Verify still have exactly the expected number of migrations
	var count int
	err = store.db.QueryRow("SELECT COUNT(*) FROM goose_db_version WHERE is_applied = 1").Scan(&count)
	require.NoError(t, err)
	assert.Equal(t, gooseVersionCount, count, "Should still have exactly %d version entries", gooseVersionCount)
}

// TestMigrations_Schema tests that the correct schema is created
func TestMigrations_Schema(t *testing.T) {
	// Create temp database
	tmpDB := createTempDB(t)
	defer os.Remove(tmpDB)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Test processing_records table exists
	err = store.db.QueryRow("SELECT COUNT(*) FROM processing_records").Scan(new(int))
	assert.NoError(t, err, "processing_records table should exist")

	// Test sync_runs table exists
	err = store.db.QueryRow("SELECT COUNT(*) FROM sync_runs").Scan(new(int))
	assert.NoError(t, err, "sync_runs table should exist")

	// Test api_calls table exists
	err = store.db.QueryRow("SELECT COUNT(*) FROM api_calls").Scan(new(int))
	assert.NoError(t, err, "api_calls table should exist")

	// Test order_ledgers table exists (added in migration 5)
	err = store.db.QueryRow("SELECT COUNT(*) FROM order_ledgers").Scan(new(int))
	assert.NoError(t, err, "order_ledgers table should exist")

	// Test ledger_charges table exists (added in migration 5)
	err = store.db.QueryRow("SELECT COUNT(*) FROM ledger_charges").Scan(new(int))
	assert.NoError(t, err, "ledger_charges table should exist")

	// Test goose_db_version table exists (goose's migration tracking)
	err = store.db.QueryRow("SELECT COUNT(*) FROM goose_db_version").Scan(new(int))
	assert.NoError(t, err, "goose_db_version table should exist")

	// Test processing_attempts table exists (append-only audit trail)
	err = store.db.QueryRow("SELECT COUNT(*) FROM processing_attempts").Scan(new(int))
	assert.NoError(t, err, "processing_attempts table should exist")

	// Test order_transactions table exists (one order can touch multiple Monarch transactions)
	err = store.db.QueryRow("SELECT COUNT(*) FROM order_transactions").Scan(new(int))
	assert.NoError(t, err, "order_transactions table should exist")

	// Test diagnostic columns exist
	err = store.db.QueryRow("SELECT match_diagnostics_json FROM processing_records LIMIT 0").Scan()
	assert.True(t, err == nil || err == sql.ErrNoRows, "processing_records.match_diagnostics_json should exist")

	err = store.db.QueryRow("SELECT transaction_id, dry_run FROM api_calls LIMIT 0").Scan()
	assert.True(t, err == nil || err == sql.ErrNoRows, "api_calls mutation diagnostic columns should exist")

	err = store.db.QueryRow("SELECT phase FROM api_calls LIMIT 0").Scan()
	assert.True(t, err == nil || err == sql.ErrNoRows, "api_calls.phase should exist")

	err = store.db.QueryRow("SELECT COUNT(*) FROM provider_fetches").Scan(new(int))
	assert.NoError(t, err, "provider_fetches table should exist")

	err = store.db.QueryRow("SELECT COUNT(*) FROM item_category_cache").Scan(new(int))
	assert.NoError(t, err, "item_category_cache table should exist")

	err = store.db.QueryRow("SELECT COUNT(*) FROM transaction_snapshots").Scan(new(int))
	assert.NoError(t, err, "transaction_snapshots table should exist")

	err = store.db.QueryRow("SELECT COUNT(*) FROM unmatched_orders").Scan(new(int))
	assert.NoError(t, err, "unmatched_orders table should exist")
}

// TestMigrations_ForeignKeyConstraints tests that foreign keys are enforced
func TestMigrations_ForeignKeyConstraints(t *testing.T) {
	// Create temp database
	tmpDB := createTempDB(t)
	defer os.Remove(tmpDB)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Verify foreign keys are enabled
	var fkEnabled int
	err = store.db.QueryRow("PRAGMA foreign_keys").Scan(&fkEnabled)
	require.NoError(t, err)
	assert.Equal(t, 1, fkEnabled, "Foreign keys should be enabled")

	// Test foreign key constraint: try to insert api_call with non-existent run_id
	_, err = store.db.Exec(`
		INSERT INTO api_calls (run_id, order_id, method, request_json, response_json, error, duration_ms)
		VALUES (99999, 'test', 'TestMethod', '{}', '{}', '', 100)
	`)
	assert.Error(t, err, "Should fail to insert api_call with non-existent run_id")
	assert.Contains(t, err.Error(), "FOREIGN KEY constraint failed", "Error should mention foreign key constraint")
}

// TestMigrations_Sequential tests that migrations run in order
func TestMigrations_Sequential(t *testing.T) {
	// Create temp database
	tmpDB := createTempDB(t)
	defer os.Remove(tmpDB)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	assertSequentialGooseVersions(t, store.db)
}

func assertSequentialGooseVersions(t *testing.T, db *sql.DB) {
	t.Helper()

	rows, err := db.Query("SELECT version_id FROM goose_db_version WHERE is_applied = 1 ORDER BY version_id")
	require.NoError(t, err)
	defer rows.Close()

	var versions []int64
	for rows.Next() {
		var version int64
		err := rows.Scan(&version)
		require.NoError(t, err)
		versions = append(versions, version)
	}
	require.NoError(t, rows.Err())

	// Verify we have all expected migrations in order (including version 0)
	require.Len(t, versions, gooseVersionCount, "Should have all expected version entries")

	// Verify they are sequential (0, 1, 2, 3, ...)
	for i, v := range versions {
		assert.Equal(t, int64(i), v, "Version entry %d should have version %d", i, i)
	}
}

// TestMigrations_ChargedAtColumn tests the charged_at column added in migration 6
func TestMigrations_ChargedAtColumn(t *testing.T) {
	// Create temp database
	tmpDB := createTempDB(t)
	defer os.Remove(tmpDB)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Verify charged_at column exists in ledger_charges table
	// by trying to query it
	var count int
	err = store.db.QueryRow(`
		SELECT COUNT(*) FROM pragma_table_info('ledger_charges') WHERE name = 'charged_at'
	`).Scan(&count)
	require.NoError(t, err)
	assert.Equal(t, 1, count, "charged_at column should exist in ledger_charges")
}

// TestMigrations_APICallsSchema tests the api_calls table schema
func TestMigrations_APICallsSchema(t *testing.T) {
	// Create temp database
	tmpDB := createTempDB(t)
	defer os.Remove(tmpDB)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer store.Close()

	// Insert a sync run first (for foreign key)
	runID, err := store.StartSyncRun("test-provider", 30, false)
	require.NoError(t, err)

	// Test inserting an API call
	apiCall := &APICall{
		RunID:        runID,
		OrderID:      "test-order-123",
		Method:       "Transactions.Update",
		RequestJSON:  `{"amount": 100}`,
		ResponseJSON: `{"id": "txn-123"}`,
		Error:        "",
		DurationMs:   500,
	}

	err = store.LogAPICall(apiCall)
	require.NoError(t, err)

	// Query it back
	calls, err := store.GetAPICallsByOrderID("test-order-123")
	require.NoError(t, err)
	require.Len(t, calls, 1)

	// Verify fields
	assert.Equal(t, runID, calls[0].RunID)
	assert.Equal(t, "test-order-123", calls[0].OrderID)
	assert.Equal(t, "Transactions.Update", calls[0].Method)
	assert.Equal(t, `{"amount": 100}`, calls[0].RequestJSON)
	assert.Equal(t, `{"id": "txn-123"}`, calls[0].ResponseJSON)
	assert.Equal(t, "", calls[0].Error)
	assert.Equal(t, int64(500), calls[0].DurationMs)
}

// TestMigrations_LegacyMigrationUpgrade tests upgrading from the old schema_migrations
// system (versions 1..6) through the goose bridge and all subsequent migrations.
func TestMigrations_LegacyMigrationUpgrade(t *testing.T) {
	tmpDB := filepath.Join(t.TempDir(), "legacy.db")

	setupLegacyDB(t, tmpDB)

	store, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	assertSequentialGooseVersions(t, store.db)

	// Verify the old schema_migrations table still exists with its 6 original rows.
	var legacyCount int
	err = store.db.QueryRow("SELECT COUNT(*) FROM schema_migrations").Scan(&legacyCount)
	require.NoError(t, err)
	assert.Equal(t, 6, legacyCount, "Old schema_migrations should still have 6 entries")

	// Verify legacy row loads cleanly through GetRecord with non-nullable scans intact.
	rec, err := store.GetRecord("test-order")
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, "test-order", rec.OrderID)
	assert.Equal(t, "walmart", rec.Provider)
	assert.Equal(t, "txn-legacy-1", rec.TransactionID)
	assert.True(t, rec.OrderDate.Equal(time.Date(2025, 8, 15, 0, 0, 0, 0, time.UTC)))
	assert.True(t, rec.ProcessedAt.Equal(time.Date(2025, 8, 16, 12, 30, 0, 0, time.UTC)))
	assert.Equal(t, 42.50, rec.OrderTotal)
	assert.Equal(t, 39.00, rec.OrderSubtotal)
	assert.Equal(t, 3.50, rec.OrderTax)
	assert.Equal(t, 0.00, rec.OrderTip)
	assert.Equal(t, 42.50, rec.TransactionAmount)
	assert.Equal(t, 2, rec.SplitCount)
	assert.Equal(t, "success", rec.Status)
	assert.Equal(t, 3, rec.ItemCount)
	assert.Equal(t, 0.98, rec.MatchConfidence)
	assert.False(t, rec.DryRun)
	assert.Equal(t, `[{"name":"Milk"}]`, rec.ItemsJSON)
	assert.Equal(t, `[{"category":"Groceries","amount":42.5}]`, rec.SplitsJSON)

	// Verify post-goose tables and columns exist and are queryable.
	err = store.db.QueryRow("SELECT COUNT(*) FROM processing_attempts").Scan(new(int))
	assert.NoError(t, err)
	err = store.db.QueryRow("SELECT superseded_at FROM order_transactions LIMIT 0").Scan()
	assert.True(t, err == nil || err == sql.ErrNoRows, "order_transactions.superseded_at query failed: %v", err)
	err = store.db.QueryRow("SELECT confidence FROM item_category_cache LIMIT 0").Scan()
	assert.True(t, err == nil || err == sql.ErrNoRows, "item_category_cache.confidence query failed: %v", err)
	err = store.db.QueryRow("SELECT COUNT(*) FROM transaction_snapshots").Scan(new(int))
	assert.NoError(t, err)
	err = store.db.QueryRow("SELECT COUNT(*) FROM unmatched_orders").Scan(new(int))
	assert.NoError(t, err)
	var monarchNotes sql.NullString
	err = store.db.QueryRow("SELECT monarch_notes FROM processing_records WHERE order_id = 'test-order'").Scan(&monarchNotes)
	assert.NoError(t, err)

	require.NoError(t, store.Close())

	// Reopening via NewStorage must be idempotent.
	reopened, err := NewStorage(tmpDB)
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()

	assertSequentialGooseVersions(t, reopened.db)
	reopenedRec, err := reopened.GetRecord("test-order")
	require.NoError(t, err)
	require.NotNil(t, reopenedRec)
	assert.Equal(t, rec.OrderID, reopenedRec.OrderID)
	assert.Equal(t, rec.TransactionID, reopenedRec.TransactionID)
	assert.Equal(t, rec.OrderTotal, reopenedRec.OrderTotal)
}

// setupLegacyDB creates a database with the old migration system schema (versions 1..6)
// and realistic post-migration-4 non-null row data.
func setupLegacyDB(t *testing.T, dbPath string) {
	t.Helper()

	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	tx, err := db.Begin()
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()

	// schema_migrations table
	_, err = tx.Exec(`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP)`)
	require.NoError(t, err)
	for i := 1; i <= 6; i++ {
		_, err = tx.Exec(`INSERT INTO schema_migrations (version, name) VALUES (?, ?)`, i, fmt.Sprintf("migration_%d", i))
		require.NoError(t, err)
	}

	// processing_records
	_, err = tx.Exec(`CREATE TABLE processing_records (id INTEGER PRIMARY KEY AUTOINCREMENT, order_id TEXT UNIQUE NOT NULL, provider TEXT DEFAULT 'walmart', transaction_id TEXT, order_date TIMESTAMP, processed_at TIMESTAMP, order_total REAL, order_subtotal REAL, order_tax REAL, order_tip REAL, transaction_amount REAL, split_count INTEGER, status TEXT, error_message TEXT, item_count INTEGER, match_confidence REAL, dry_run BOOLEAN DEFAULT 0, items_json TEXT, splits_json TEXT, multi_delivery_data TEXT)`)
	require.NoError(t, err)

	// sync_runs
	_, err = tx.Exec(`CREATE TABLE sync_runs (id INTEGER PRIMARY KEY AUTOINCREMENT, provider TEXT NOT NULL, started_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP, completed_at TIMESTAMP, lookback_days INTEGER, dry_run BOOLEAN DEFAULT 0, orders_found INTEGER DEFAULT 0, orders_processed INTEGER DEFAULT 0, orders_skipped INTEGER DEFAULT 0, orders_errored INTEGER DEFAULT 0, status TEXT DEFAULT 'running')`)
	require.NoError(t, err)

	// api_calls
	_, err = tx.Exec(`CREATE TABLE api_calls (id INTEGER PRIMARY KEY AUTOINCREMENT, run_id INTEGER, order_id TEXT, timestamp TIMESTAMP DEFAULT CURRENT_TIMESTAMP, method TEXT NOT NULL, request_json TEXT, response_json TEXT, error TEXT, duration_ms INTEGER, FOREIGN KEY (run_id) REFERENCES sync_runs(id))`)
	require.NoError(t, err)

	// order_ledgers
	_, err = tx.Exec(`CREATE TABLE order_ledgers (id INTEGER PRIMARY KEY AUTOINCREMENT, order_id TEXT NOT NULL, sync_run_id INTEGER, provider TEXT NOT NULL, fetched_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP, ledger_state TEXT NOT NULL, ledger_version INTEGER DEFAULT 1, ledger_json TEXT NOT NULL, total_charged REAL, charge_count INTEGER, payment_method_types TEXT, has_refunds BOOLEAN DEFAULT 0, is_valid BOOLEAN DEFAULT 1, validation_notes TEXT, FOREIGN KEY (sync_run_id) REFERENCES sync_runs(id))`)
	require.NoError(t, err)

	// ledger_charges
	_, err = tx.Exec(`CREATE TABLE ledger_charges (id INTEGER PRIMARY KEY AUTOINCREMENT, order_ledger_id INTEGER NOT NULL, order_id TEXT NOT NULL, sync_run_id INTEGER, charge_sequence INTEGER NOT NULL, charge_amount REAL NOT NULL, charge_type TEXT, payment_method TEXT, card_type TEXT, card_last_four TEXT, monarch_transaction_id TEXT, is_matched BOOLEAN DEFAULT 0, match_confidence REAL, matched_at TIMESTAMP, split_count INTEGER, charged_at TIMESTAMP, FOREIGN KEY (order_ledger_id) REFERENCES order_ledgers(id), FOREIGN KEY (sync_run_id) REFERENCES sync_runs(id))`)
	require.NoError(t, err)

	// Seed realistic post-migration-4 non-null row so GetRecord's non-nullable scans succeed.
	_, err = tx.Exec(`
		INSERT INTO processing_records (
			order_id, provider, transaction_id, order_date, processed_at,
			order_total, order_subtotal, order_tax, order_tip, transaction_amount,
			split_count, status, item_count, match_confidence, dry_run,
			items_json, splits_json
		) VALUES (
			'test-order', 'walmart', 'txn-legacy-1', '2025-08-15 00:00:00+00:00', '2025-08-16 12:30:00+00:00',
			42.50, 39.00, 3.50, 0.00, 42.50,
			2, 'success', 3, 0.98, 0,
			'[{"name":"Milk"}]', '[{"category":"Groceries","amount":42.5}]'
		)`)
	require.NoError(t, err)

	err = tx.Commit()
	require.NoError(t, err)

	require.NoError(t, db.Close())
}

// createTempDB creates a temporary database file for testing
func createTempDB(t *testing.T) string {
	tmpFile, err := os.CreateTemp("", "test_*.db")
	require.NoError(t, err)
	tmpFile.Close()
	return tmpFile.Name()
}
