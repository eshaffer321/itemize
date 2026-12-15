package storage

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"

	// Import migrations package to register Go migrations
	_ "github.com/eshaffer321/itemize/internal/infrastructure/storage/migrations"
)

//go:embed migrations/*.sql
var embedMigrations embed.FS

// Storage provides SQLite database access for processing records.
// It implements the Repository interface.
type Storage struct {
	db *sql.DB
}

// Compile-time check that Storage implements Repository
var _ Repository = (*Storage)(nil)

// NewStorage creates a new storage instance with SQLite database
func NewStorage(dbPath string) (*Storage, error) {
	db, err := sql.Open("sqlite", withSQLitePragmas(withTimeFormat(dbPath)))
	if err != nil {
		return nil, err
	}

	s := &Storage{db: db}

	// Run all pending migrations using goose
	if err := s.runMigrations(); err != nil {
		_ = db.Close()
		return nil, err
	}

	return s, nil
}

// withTimeFormat makes the driver write time.Time values as
// "2006-01-02 15:04:05.999999999-07:00". Its default, time.Time.String,
// renders an unnamed fixed zone as "-0700 -0700", which the driver cannot
// parse back into a time.Time, so such rows failed to load.
func withTimeFormat(dbPath string) string {
	if strings.Contains(dbPath, "_time_format=") {
		return dbPath
	}
	sep := "?"
	if strings.Contains(dbPath, "?") {
		sep = "&"
	}
	return dbPath + sep + "_time_format=sqlite"
}

// withSQLitePragmas configures per-connection SQLite pragmas on the DSN so
// every pooled connection enforces foreign keys and waits through transient
// write lock contention (e.g., concurrent dry-run sync jobs in `itemize serve`).
// Caller-supplied busy_timeout overrides are preserved, while foreign_keys is
// always normalized to ON (1) to preserve referential integrity.
func withSQLitePragmas(dsn string) string {
	base, rawQuery, _ := strings.Cut(dsn, "?")
	var kept []string
	hasBusyTimeout := false
	if rawQuery != "" {
		for _, part := range strings.Split(rawQuery, "&") {
			if part == "" {
				continue
			}
			switch pragmaName(part) {
			case "foreign_keys":
				continue // always enforced below
			case "busy_timeout":
				hasBusyTimeout = true
			}
			kept = append(kept, part)
		}
	}
	if !hasBusyTimeout {
		kept = append(kept, "_pragma=busy_timeout(5000)")
	}
	kept = append(kept, "_pragma=foreign_keys(1)")
	return base + "?" + strings.Join(kept, "&")
}

func pragmaName(queryPart string) string {
	k, v, ok := strings.Cut(queryPart, "=")
	if !ok || !strings.EqualFold(k, "_pragma") {
		return ""
	}
	if unescaped, err := url.QueryUnescape(v); err == nil {
		v = unescaped
	}
	v = strings.TrimSpace(v)
	if idx := strings.IndexAny(v, "(= \t"); idx >= 0 {
		v = v[:idx]
	}
	if _, after, hasDot := strings.Cut(v, "."); hasDot {
		v = after
	}
	return strings.ToLower(strings.TrimSpace(v))
}

// runMigrations uses goose to run all pending migrations
func (s *Storage) runMigrations() error {
	// Check if we're migrating from the old custom migration system
	if err := s.migrateFromLegacyMigrations(); err != nil {
		return fmt.Errorf("failed to migrate from legacy migrations: %w", err)
	}

	// Set goose to use our embedded migrations
	goose.SetBaseFS(embedMigrations)

	if err := goose.SetDialect("sqlite3"); err != nil {
		return fmt.Errorf("failed to set goose dialect: %w", err)
	}

	// Disable verbose logging (goose logs each migration by default)
	goose.SetLogger(goose.NopLogger())

	// Run all pending migrations
	if err := goose.Up(s.db, "migrations"); err != nil {
		return fmt.Errorf("failed to run migrations: %w", err)
	}

	slog.Default().With("system", "storage").Debug("Database migrations complete")
	return nil
}

// migrateFromLegacyMigrations checks if the old schema_migrations table exists
// and if so, creates the goose_db_version table with the existing versions
// marked as applied. This prevents goose from re-running already applied migrations.
func (s *Storage) migrateFromLegacyMigrations() error {
	// Check if schema_migrations table exists (old system)
	var exists int
	err := s.db.QueryRow(`
		SELECT COUNT(*) FROM sqlite_master
		WHERE type='table' AND name='schema_migrations'
	`).Scan(&exists)
	if err != nil {
		return err
	}

	if exists == 0 {
		// No legacy migrations - goose will handle everything
		return nil
	}

	// Check if goose_db_version already exists
	err = s.db.QueryRow(`
		SELECT COUNT(*) FROM sqlite_master
		WHERE type='table' AND name='goose_db_version'
	`).Scan(&exists)
	if err != nil {
		return err
	}

	if exists > 0 {
		// Already migrated to goose
		return nil
	}

	slog.Default().With("system", "storage").Info("Migrating from legacy migration system to goose")

	// Create goose_db_version table manually
	_, err = s.db.Exec(`
		CREATE TABLE goose_db_version (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			version_id INTEGER NOT NULL,
			is_applied INTEGER NOT NULL DEFAULT 1,
			tstamp TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)
	`)
	if err != nil {
		return fmt.Errorf("failed to create goose_db_version table: %w", err)
	}

	// Insert initial version 0 (goose convention)
	_, err = s.db.Exec(`INSERT INTO goose_db_version (version_id, is_applied) VALUES (0, 1)`)
	if err != nil {
		return fmt.Errorf("failed to insert goose version 0: %w", err)
	}

	// Copy existing migration versions from schema_migrations
	// Read all versions first, then insert (SQLite doesn't like concurrent read/write)
	type migrationVersion struct {
		version   int
		appliedAt sql.NullTime
	}
	var versions []migrationVersion

	rows, err := s.db.Query(`SELECT version, applied_at FROM schema_migrations ORDER BY version`)
	if err != nil {
		return fmt.Errorf("failed to query schema_migrations: %w", err)
	}

	for rows.Next() {
		var v migrationVersion
		if err := rows.Scan(&v.version, &v.appliedAt); err != nil {
			_ = rows.Close()
			return err
		}
		versions = append(versions, v)
	}
	_ = rows.Close()

	if err := rows.Err(); err != nil {
		return err
	}

	// Now insert all versions
	for _, v := range versions {
		if v.appliedAt.Valid {
			_, err = s.db.Exec(`
				INSERT INTO goose_db_version (version_id, is_applied, tstamp)
				VALUES (?, 1, ?)
			`, v.version, v.appliedAt.Time)
		} else {
			_, err = s.db.Exec(`
				INSERT INTO goose_db_version (version_id, is_applied)
				VALUES (?, 1)
			`, v.version)
		}
		if err != nil {
			return fmt.Errorf("failed to insert goose version %d: %w", v.version, err)
		}
	}

	slog.Default().With("system", "storage").Info("Successfully migrated legacy migrations to goose")
	return nil
}

// Close closes the database connection
func (s *Storage) Close() error {
	return s.db.Close()
}

// DB returns the underlying database connection for advanced queries.
// Use with caution - prefer using the Repository interface methods.
func (s *Storage) DB() *sql.DB {
	return s.db
}

// SaveRecord saves an enhanced processing record
func (s *Storage) SaveRecord(record *ProcessingRecord) error {
	itemsJSON, _ := json.Marshal(record.Items)
	splitsJSON, _ := json.Marshal(record.Splits)

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	attemptQuery := `
	INSERT INTO processing_attempts
	(run_id, order_id, provider, transaction_id, order_date, processed_at,
	 order_total, order_subtotal, order_tax, order_tip, transaction_amount,
	 split_count, status, error_message, item_count, match_confidence,
	 dry_run, items_json, splits_json, multi_delivery_data,
	 monarch_notes, category_id, category_name, order_fees_json, raw_order_json,
	 match_diagnostics_json)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

	if _, err := tx.Exec(attemptQuery,
		nullInt64(record.RunID),
		record.OrderID,
		record.Provider,
		nullString(record.TransactionID),
		record.OrderDate,
		record.ProcessedAt,
		record.OrderTotal,
		record.OrderSubtotal,
		record.OrderTax,
		record.OrderTip,
		record.TransactionAmount,
		record.SplitCount,
		record.Status,
		nullString(record.ErrorMessage),
		record.ItemCount,
		record.MatchConfidence,
		record.DryRun,
		string(itemsJSON),
		string(splitsJSON),
		nullString(record.MultiDeliveryData),
		nullString(record.MonarchNotes),
		nullString(record.CategoryID),
		nullString(record.CategoryName),
		nullString(record.OrderFeesJSON),
		nullString(record.RawOrderJSON),
		nullString(record.MatchDiagnosticsJSON),
	); err != nil {
		return err
	}

	query := `
	INSERT INTO processing_records
	(order_id, provider, transaction_id, order_date, processed_at,
	 order_total, order_subtotal, order_tax, order_tip, transaction_amount,
	 split_count, status, error_message, item_count, match_confidence,
	 dry_run, items_json, splits_json, multi_delivery_data,
	 monarch_notes, category_id, category_name, order_fees_json, raw_order_json,
	 match_diagnostics_json)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(order_id) DO UPDATE SET
	 provider = excluded.provider,
	 transaction_id = excluded.transaction_id,
	 order_date = excluded.order_date,
	 processed_at = excluded.processed_at,
	 order_total = excluded.order_total,
	 order_subtotal = excluded.order_subtotal,
	 order_tax = excluded.order_tax,
	 order_tip = excluded.order_tip,
	 transaction_amount = excluded.transaction_amount,
	 split_count = excluded.split_count,
	 status = excluded.status,
	 error_message = excluded.error_message,
	 item_count = excluded.item_count,
	 match_confidence = excluded.match_confidence,
	 dry_run = excluded.dry_run,
	 items_json = excluded.items_json,
	 splits_json = excluded.splits_json,
	 multi_delivery_data = excluded.multi_delivery_data,
	 monarch_notes = excluded.monarch_notes,
	 category_id = excluded.category_id,
	 category_name = excluded.category_name,
	 order_fees_json = excluded.order_fees_json,
	 raw_order_json = excluded.raw_order_json,
	 match_diagnostics_json = excluded.match_diagnostics_json
	WHERE NOT (
		processing_records.status IN ('success', 'provisional')
		AND processing_records.dry_run = 0
		AND NOT ? -- replacesSuccess
	)
	`

	// Read under the write lock the attempt insert took, so no other run can
	// save the order between this read and the upsert.
	multiDelivery := record.MultiDeliveryData
	var storedMultiDelivery sql.NullString
	switch err := tx.QueryRow(`SELECT multi_delivery_data FROM processing_records WHERE order_id = ?`, record.OrderID).Scan(&storedMultiDelivery); {
	case err == nil:
		multiDelivery = keptMultiDeliveryData(record, storedMultiDelivery.String)
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}

	if _, err := tx.Exec(query,
		record.OrderID,
		record.Provider,
		nullString(record.TransactionID),
		record.OrderDate,
		record.ProcessedAt,
		record.OrderTotal,
		record.OrderSubtotal,
		record.OrderTax,
		record.OrderTip,
		record.TransactionAmount,
		record.SplitCount,
		record.Status,
		record.ErrorMessage,
		record.ItemCount,
		record.MatchConfidence,
		record.DryRun,
		string(itemsJSON),
		string(splitsJSON),
		multiDelivery,
		nullString(record.MonarchNotes),
		nullString(record.CategoryID),
		nullString(record.CategoryName),
		nullString(record.OrderFeesJSON),
		nullString(record.RawOrderJSON),
		nullString(record.MatchDiagnosticsJSON),
		replacesSuccess(record),
	); err != nil {
		return err
	}

	return tx.Commit()
}

// GetRecord retrieves an enhanced record by order ID
func (s *Storage) GetRecord(orderID string) (*ProcessingRecord, error) {
	query := `
	SELECT id, order_id, provider, transaction_id, order_date, processed_at,
	       order_total, order_subtotal, order_tax, order_tip, transaction_amount,
	       split_count, status, error_message, item_count, match_confidence,
	       dry_run, items_json, splits_json, multi_delivery_data,
	       monarch_notes, category_id, category_name, order_fees_json, raw_order_json,
	       match_diagnostics_json
	FROM processing_records WHERE order_id = ?
	`

	record := &ProcessingRecord{}
	var (
		transactionID     sql.NullString
		errorMessage      sql.NullString
		itemsJSON         sql.NullString
		splitsJSON        sql.NullString
		multiDeliveryData sql.NullString
		monarchNotes      sql.NullString
		categoryID        sql.NullString
		categoryName      sql.NullString
		orderFeesJSON     sql.NullString
		rawOrderJSON      sql.NullString
		matchDiagnostics  sql.NullString
	)
	err := s.db.QueryRow(query, orderID).Scan(
		&record.ID,
		&record.OrderID,
		&record.Provider,
		&transactionID,
		&record.OrderDate,
		&record.ProcessedAt,
		&record.OrderTotal,
		&record.OrderSubtotal,
		&record.OrderTax,
		&record.OrderTip,
		&record.TransactionAmount,
		&record.SplitCount,
		&record.Status,
		&errorMessage,
		&record.ItemCount,
		&record.MatchConfidence,
		&record.DryRun,
		&itemsJSON,
		&splitsJSON,
		&multiDeliveryData,
		&monarchNotes,
		&categoryID,
		&categoryName,
		&orderFeesJSON,
		&rawOrderJSON,
		&matchDiagnostics,
	)

	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}

	// Handle nullable string fields
	if transactionID.Valid {
		record.TransactionID = transactionID.String
	}
	if errorMessage.Valid {
		record.ErrorMessage = errorMessage.String
	}
	if itemsJSON.Valid {
		record.ItemsJSON = itemsJSON.String
	}
	if splitsJSON.Valid {
		record.SplitsJSON = splitsJSON.String
	}
	if multiDeliveryData.Valid {
		record.MultiDeliveryData = multiDeliveryData.String
	}
	if monarchNotes.Valid {
		record.MonarchNotes = monarchNotes.String
	}
	if categoryID.Valid {
		record.CategoryID = categoryID.String
	}
	if categoryName.Valid {
		record.CategoryName = categoryName.String
	}
	if orderFeesJSON.Valid {
		record.OrderFeesJSON = orderFeesJSON.String
	}
	if rawOrderJSON.Valid {
		record.RawOrderJSON = rawOrderJSON.String
	}
	if matchDiagnostics.Valid {
		record.MatchDiagnosticsJSON = matchDiagnostics.String
	}

	// Unmarshal JSON fields (errors ignored as these are optional enrichment fields)
	if record.ItemsJSON != "" {
		_ = json.Unmarshal([]byte(record.ItemsJSON), &record.Items)
	}
	if record.SplitsJSON != "" {
		_ = json.Unmarshal([]byte(record.SplitsJSON), &record.Splits)
	}

	return record, nil
}

// GetAttemptsByOrderID retrieves append-only attempts for an order.
func (s *Storage) GetAttemptsByOrderID(orderID string) ([]ProcessingAttempt, error) {
	query := `
	SELECT id, COALESCE(run_id, 0), order_id, provider, transaction_id, order_date, processed_at,
	       order_total, order_subtotal, order_tax, order_tip, transaction_amount,
	       split_count, status, error_message, item_count, match_confidence,
	       dry_run, items_json, splits_json, multi_delivery_data,
	       monarch_notes, category_id, category_name, order_fees_json, raw_order_json,
	       match_diagnostics_json, created_at
	FROM processing_attempts
	WHERE order_id = ?
	ORDER BY id ASC
	`

	rows, err := s.db.Query(query, orderID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var attempts []ProcessingAttempt
	for rows.Next() {
		var attempt ProcessingAttempt
		var (
			transactionID     sql.NullString
			errorMessage      sql.NullString
			itemsJSON         sql.NullString
			splitsJSON        sql.NullString
			multiDeliveryData sql.NullString
			monarchNotes      sql.NullString
			categoryID        sql.NullString
			categoryName      sql.NullString
			orderFeesJSON     sql.NullString
			rawOrderJSON      sql.NullString
			matchDiagnostics  sql.NullString
		)

		if err := rows.Scan(
			&attempt.ID,
			&attempt.RunID,
			&attempt.OrderID,
			&attempt.Provider,
			&transactionID,
			&attempt.OrderDate,
			&attempt.ProcessedAt,
			&attempt.OrderTotal,
			&attempt.OrderSubtotal,
			&attempt.OrderTax,
			&attempt.OrderTip,
			&attempt.TransactionAmount,
			&attempt.SplitCount,
			&attempt.Status,
			&errorMessage,
			&attempt.ItemCount,
			&attempt.MatchConfidence,
			&attempt.DryRun,
			&itemsJSON,
			&splitsJSON,
			&multiDeliveryData,
			&monarchNotes,
			&categoryID,
			&categoryName,
			&orderFeesJSON,
			&rawOrderJSON,
			&matchDiagnostics,
			&attempt.CreatedAt,
		); err != nil {
			return nil, err
		}

		if transactionID.Valid {
			attempt.TransactionID = transactionID.String
		}
		if errorMessage.Valid {
			attempt.ErrorMessage = errorMessage.String
		}
		if itemsJSON.Valid {
			attempt.ItemsJSON = itemsJSON.String
			_ = json.Unmarshal([]byte(attempt.ItemsJSON), &attempt.Items)
		}
		if splitsJSON.Valid {
			attempt.SplitsJSON = splitsJSON.String
			_ = json.Unmarshal([]byte(attempt.SplitsJSON), &attempt.Splits)
		}
		if multiDeliveryData.Valid {
			attempt.MultiDeliveryData = multiDeliveryData.String
		}
		if monarchNotes.Valid {
			attempt.MonarchNotes = monarchNotes.String
		}
		if categoryID.Valid {
			attempt.CategoryID = categoryID.String
		}
		if categoryName.Valid {
			attempt.CategoryName = categoryName.String
		}
		if orderFeesJSON.Valid {
			attempt.OrderFeesJSON = orderFeesJSON.String
		}
		if rawOrderJSON.Valid {
			attempt.RawOrderJSON = rawOrderJSON.String
		}
		if matchDiagnostics.Valid {
			attempt.MatchDiagnosticsJSON = matchDiagnostics.String
		}

		attempts = append(attempts, attempt)
	}

	return attempts, rows.Err()
}

// supersedeOrderTransactions marks an order's current associations as out of date.
const supersedeOrderTransactions = `
	UPDATE order_transactions SET superseded_at = CURRENT_TIMESTAMP
	WHERE order_id = ? AND superseded_at IS NULL`

type sqlExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func insertOrderTransaction(db sqlExecer, txn *OrderTransaction) error {
	_, err := db.Exec(`
		INSERT INTO order_transactions
		(run_id, order_id, transaction_id, role, amount, category_id, category_name, notes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`,
		nullInt64(txn.RunID),
		txn.OrderID,
		txn.TransactionID,
		txn.Role,
		txn.Amount,
		nullString(txn.CategoryID),
		nullString(txn.CategoryName),
		nullString(txn.Notes),
	)
	return err
}

// SaveOrderTransaction records a Monarch transaction associated with an order.
func (s *Storage) SaveOrderTransaction(txn *OrderTransaction) error {
	if txn == nil {
		return nil
	}
	return insertOrderTransaction(s.db, txn)
}

// ReplaceOrderTransactions records what an order owns after it was matched
// (again) and marks its earlier associations as superseded. Earlier refund
// credits are kept when txns has none.
func (s *Storage) ReplaceOrderTransactions(orderID string, txns []OrderTransaction) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	query, args := supersedeOrderTransactions, []any{orderID}
	if !hasRefund(txns) {
		query += ` AND role != ?`
		args = append(args, OrderTransactionRoleRefund)
	}
	if _, err := tx.Exec(query, args...); err != nil {
		return err
	}
	for i := range txns {
		txn := txns[i]
		txn.OrderID = orderID
		if err := insertOrderTransaction(tx, &txn); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RetargetOrderTransaction records txn in place of oldTxnID, which Monarch
// replaced, and leaves the order's other associations as they are.
func (s *Storage) RetargetOrderTransaction(oldTxnID string, txn *OrderTransaction) error {
	if txn == nil {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(supersedeOrderTransactions+` AND transaction_id IN (?, ?)`,
		txn.OrderID, oldTxnID, txn.TransactionID); err != nil {
		return err
	}
	if err := insertOrderTransaction(tx, txn); err != nil {
		return err
	}
	return tx.Commit()
}

func hasRefund(txns []OrderTransaction) bool {
	for _, txn := range txns {
		if txn.Role == OrderTransactionRoleRefund {
			return true
		}
	}
	return false
}

// GetOrderTransactions retrieves Monarch transaction associations for an order,
// including superseded ones.
func (s *Storage) GetOrderTransactions(orderID string) ([]OrderTransaction, error) {
	query := `
		SELECT id, COALESCE(run_id, 0), order_id, transaction_id, role, amount,
		       category_id, category_name, notes, observed_at, superseded_at
		FROM order_transactions
		WHERE order_id = ?
		ORDER BY id ASC
	`
	rows, err := s.db.Query(query, orderID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var txns []OrderTransaction
	for rows.Next() {
		var txn OrderTransaction
		var categoryID, categoryName, notes, supersededAt sql.NullString
		if err := rows.Scan(
			&txn.ID,
			&txn.RunID,
			&txn.OrderID,
			&txn.TransactionID,
			&txn.Role,
			&txn.Amount,
			&categoryID,
			&categoryName,
			&notes,
			&txn.ObservedAt,
			&supersededAt,
		); err != nil {
			return nil, err
		}
		if categoryID.Valid {
			txn.CategoryID = categoryID.String
		}
		if categoryName.Valid {
			txn.CategoryName = categoryName.String
		}
		if notes.Valid {
			txn.Notes = notes.String
		}
		txn.SupersededAt = supersededAt.String
		txns = append(txns, txn)
	}
	return txns, rows.Err()
}

// GetStats returns aggregate statistics. daysBack <= 0 returns all-time
// statistics; daysBack > 0 restricts to records processed within the last N days.
func (s *Storage) GetStats(daysBack int) (*Stats, error) {
	acc := newStatsAccumulator(daysBack, time.Now())

	query := `
	SELECT
		COALESCE(provider, ''),
		COALESCE(status, ''),
		COALESCE(dry_run, 0),
		COALESCE(order_total, 0),
		COALESCE(split_count, 0),
		processed_at
	FROM processing_records`
	var args []any
	if acc.hasCutoff {
		query += ` WHERE processed_at IS NOT NULL AND COALESCE(julianday(processed_at) >= julianday(?), 1)`
		args = append(args, acc.cutoff.UTC().Format(time.RFC3339Nano))
	}

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			provider    string
			status      string
			dryRun      bool
			orderTotal  float64
			splitCount  int
			processedAt sql.NullTime
		)
		if err := rows.Scan(&provider, &status, &dryRun, &orderTotal, &splitCount, &processedAt); err != nil {
			return nil, err
		}
		acc.add(provider, status, dryRun, orderTotal, splitCount, processedAt)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return acc.finish(), nil
}

// UnfinishedMergeOrderIDs returns the orders whose record keeps an unfinished
// merge of their charges, ordered by order ID.
func (s *Storage) UnfinishedMergeOrderIDs() ([]string, error) {
	rows, err := s.db.Query(`
		SELECT order_id FROM processing_records
		WHERE COALESCE(CASE WHEN json_valid(multi_delivery_data)
			THEN json_extract(multi_delivery_data, '$.unfinished_merge') END, 0) = 1
		ORDER BY order_id
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ClearUnfinishedMerge forgets the unfinished merge into mergedID that the
// order's record keeps.
func (s *Storage) ClearUnfinishedMerge(orderID, mergedID string) error {
	_, err := s.db.Exec(`
		UPDATE processing_records
		SET multi_delivery_data = json_remove(multi_delivery_data, '$.unfinished_merge')
		WHERE order_id = ? AND json_valid(multi_delivery_data)
			AND json_extract(multi_delivery_data, '$.consolidated_transaction_id') = ?
	`, orderID, mergedID)
	return err
}

// IsProcessed checks if an order has already been successfully processed (non-dry-run)
func (s *Storage) IsProcessed(orderID string) bool {
	var count int
	query := `SELECT COUNT(*) FROM processing_records WHERE order_id = ? AND dry_run = 0 AND status = 'success'`
	err := s.db.QueryRow(query, orderID).Scan(&count)
	return err == nil && count > 0
}

// TransactionClaims returns every Monarch transaction that a synced order
// currently owns: the one its record names plus its other current associations
// (refund credits, already-split rows).
func (s *Storage) TransactionClaims() ([]TransactionClaim, error) {
	rows, err := s.db.Query(`
		SELECT order_id, COALESCE(provider, ''), status, transaction_id, ''
		FROM processing_records
		WHERE dry_run = 0 AND status IN ('success', 'provisional')
		  AND COALESCE(transaction_id, '') != ''
		UNION
		SELECT pr.order_id, COALESCE(pr.provider, ''), pr.status, ot.transaction_id, ot.role
		FROM order_transactions ot
		JOIN processing_records pr ON pr.order_id = ot.order_id
		LEFT JOIN sync_runs sr ON sr.id = ot.run_id
		WHERE pr.dry_run = 0 AND pr.status IN ('success', 'provisional')
		  AND ot.superseded_at IS NULL AND COALESCE(sr.dry_run, 0) = 0
		  AND ot.transaction_id NOT IN ('', COALESCE(pr.transaction_id, ''))
		  AND (COALESCE(pr.transaction_id, '') = '' OR ot.role NOT IN ('matched', 'posted_replacement'))
		ORDER BY 1, 5, 4
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var claims []TransactionClaim
	for rows.Next() {
		var c TransactionClaim
		if err := rows.Scan(&c.OrderID, &c.Provider, &c.Status, &c.TransactionID, &c.Role); err != nil {
			return nil, err
		}
		claims = append(claims, c)
	}
	return claims, rows.Err()
}

// StartSyncRun records the start of a sync run
func (s *Storage) StartSyncRun(provider string, lookbackDays int, dryRun bool) (int64, error) {
	query := `
		INSERT INTO sync_runs (provider, lookback_days, dry_run, status)
		VALUES (?, ?, ?, 'running')
	`

	result, err := s.db.Exec(query, provider, lookbackDays, dryRun)
	if err != nil {
		return 0, err
	}

	return result.LastInsertId()
}

// CompleteSyncRun records the completion of a sync run
func (s *Storage) CompleteSyncRun(runID int64, ordersFound, processed, skipped, errors int) error {
	query := `
		UPDATE sync_runs
		SET completed_at = CURRENT_TIMESTAMP,
		    orders_found = ?,
		    orders_processed = ?,
		    orders_skipped = ?,
		    orders_errored = ?,
		    status = CASE WHEN ? > 0 THEN 'completed_with_errors' ELSE 'completed' END
		WHERE id = ?
	`

	_, err := s.db.Exec(query, ordersFound, processed, skipped, errors, errors, runID)
	return err
}

// LogAPICall logs an API call to the database
func (s *Storage) LogAPICall(call *APICall) error {
	query := `
		INSERT INTO api_calls
		(run_id, order_id, method, request_json, response_json, error, duration_ms, transaction_id, dry_run, phase)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

	phase := call.Phase
	if phase == "" {
		phase = "completed"
	}

	_, err := s.db.Exec(query,
		nullInt64(call.RunID),
		call.OrderID,
		call.Method,
		call.RequestJSON,
		call.ResponseJSON,
		call.Error,
		call.DurationMs,
		nullString(call.TransactionID),
		call.DryRun,
		phase,
	)

	return err
}

// GetAPICallsByOrderID retrieves all API calls for a specific order
func (s *Storage) GetAPICallsByOrderID(orderID string) ([]APICall, error) {
	query := `
		SELECT COALESCE(run_id, 0), order_id, method, request_json, response_json, error, duration_ms, timestamp,
		       transaction_id, dry_run, phase
		FROM api_calls
		WHERE order_id = ?
		ORDER BY timestamp ASC
	`

	rows, err := s.db.Query(query, orderID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var calls []APICall
	for rows.Next() {
		var call APICall
		var timestamp string
		var transactionID sql.NullString
		err := rows.Scan(
			&call.RunID,
			&call.OrderID,
			&call.Method,
			&call.RequestJSON,
			&call.ResponseJSON,
			&call.Error,
			&call.DurationMs,
			&timestamp,
			&transactionID,
			&call.DryRun,
			&call.Phase,
		)
		if err != nil {
			return nil, err
		}
		if transactionID.Valid {
			call.TransactionID = transactionID.String
		}
		calls = append(calls, call)
	}

	return calls, rows.Err()
}

// GetAPICallsByRunID retrieves all API calls for a specific sync run
func (s *Storage) GetAPICallsByRunID(runID int64) ([]APICall, error) {
	query := `
		SELECT COALESCE(run_id, 0), order_id, method, request_json, response_json, error, duration_ms, timestamp,
		       transaction_id, dry_run, phase
		FROM api_calls
		WHERE run_id = ?
		ORDER BY timestamp ASC
	`

	rows, err := s.db.Query(query, runID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var calls []APICall
	for rows.Next() {
		var call APICall
		var timestamp string
		var transactionID sql.NullString
		err := rows.Scan(
			&call.RunID,
			&call.OrderID,
			&call.Method,
			&call.RequestJSON,
			&call.ResponseJSON,
			&call.Error,
			&call.DurationMs,
			&timestamp,
			&transactionID,
			&call.DryRun,
			&call.Phase,
		)
		if err != nil {
			return nil, err
		}
		if transactionID.Valid {
			call.TransactionID = transactionID.String
		}
		calls = append(calls, call)
	}

	return calls, rows.Err()
}

// LogProviderFetch logs an external provider/Monarch fetch snapshot.
func (s *Storage) LogProviderFetch(fetch *ProviderFetchLog) error {
	if fetch == nil {
		return nil
	}
	query := `
		INSERT INTO provider_fetches
		(run_id, provider, fetch_type, request_json, response_json, error, duration_ms, order_count, transaction_count)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`
	_, err := s.db.Exec(query,
		nullInt64(fetch.RunID),
		fetch.Provider,
		fetch.FetchType,
		nullString(fetch.RequestJSON),
		nullString(fetch.ResponseJSON),
		nullString(fetch.Error),
		fetch.DurationMs,
		fetch.OrderCount,
		fetch.TransactionCount,
	)
	return err
}

// GetProviderFetchesByRunID retrieves provider fetch logs for a sync run.
func (s *Storage) GetProviderFetchesByRunID(runID int64) ([]ProviderFetchLog, error) {
	query := `
		SELECT id, COALESCE(run_id, 0), provider, fetch_type, request_json, response_json,
		       error, duration_ms, order_count, transaction_count, created_at
		FROM provider_fetches
		WHERE run_id = ?
		ORDER BY id ASC
	`
	rows, err := s.db.Query(query, runID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var fetches []ProviderFetchLog
	for rows.Next() {
		var fetch ProviderFetchLog
		var requestJSON, responseJSON, errorText sql.NullString
		if err := rows.Scan(
			&fetch.ID,
			&fetch.RunID,
			&fetch.Provider,
			&fetch.FetchType,
			&requestJSON,
			&responseJSON,
			&errorText,
			&fetch.DurationMs,
			&fetch.OrderCount,
			&fetch.TransactionCount,
			&fetch.CreatedAt,
		); err != nil {
			return nil, err
		}
		if requestJSON.Valid {
			fetch.RequestJSON = requestJSON.String
		}
		if responseJSON.Valid {
			fetch.ResponseJSON = responseJSON.String
		}
		if errorText.Valid {
			fetch.Error = errorText.String
		}
		fetches = append(fetches, fetch)
	}
	return fetches, rows.Err()
}

// ListOrders returns orders matching the given filters with pagination
func (s *Storage) ListOrders(filters OrderFilters) (*OrderListResult, error) {
	// Set defaults
	if filters.Limit <= 0 {
		filters.Limit = 50
	}
	if filters.Limit > 500 {
		filters.Limit = 500
	}
	if filters.Offset < 0 {
		filters.Offset = 0
	}
	if filters.OrderBy == "" {
		filters.OrderBy = "processed_at"
	}

	// Build WHERE clause
	where := "WHERE 1=1"
	args := []interface{}{}

	if filters.Provider != "" {
		where += " AND LOWER(provider) = LOWER(?)"
		args = append(args, filters.Provider)
	}
	if filters.Status != "" {
		where += " AND LOWER(status) = LOWER(?)"
		args = append(args, filters.Status)
	}
	if filters.DaysBack > 0 {
		where += " AND order_date > datetime('now', ?)"
		args = append(args, fmt.Sprintf("-%d days", filters.DaysBack))
	}
	if filters.Search != "" {
		where += ` AND order_id LIKE ? ESCAPE '\'`
		args = append(args, "%"+escapeLikePattern(filters.Search)+"%")
	}

	// Validate and set ORDER BY
	orderBy := "processed_at"
	switch filters.OrderBy {
	case "date":
		orderBy = "order_date"
	case "total":
		orderBy = "order_total"
	case "processed_at":
		orderBy = "processed_at"
	}
	direction := "DESC"
	if !filters.OrderDesc {
		direction = "ASC"
	}

	// Get total count
	countQuery := fmt.Sprintf("SELECT COUNT(*) FROM processing_records %s", where)
	var totalCount int
	if err := s.db.QueryRow(countQuery, args...).Scan(&totalCount); err != nil {
		return nil, err
	}

	// Get paginated results
	query := fmt.Sprintf(`
		SELECT id, order_id, provider, transaction_id, order_date, processed_at,
		       order_total, order_subtotal, order_tax, order_tip, transaction_amount,
		       split_count, status, error_message, item_count, match_confidence,
		       dry_run, items_json, splits_json, multi_delivery_data,
		       monarch_notes, category_id, category_name, order_fees_json, raw_order_json,
		       match_diagnostics_json
		FROM processing_records
		%s
		ORDER BY %s %s
		LIMIT ? OFFSET ?
	`, where, orderBy, direction)

	args = append(args, filters.Limit, filters.Offset)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var orders []*ProcessingRecord
	for rows.Next() {
		record := &ProcessingRecord{}
		var (
			transactionID     sql.NullString
			errorMessage      sql.NullString
			itemsJSON         sql.NullString
			splitsJSON        sql.NullString
			multiDeliveryData sql.NullString
			monarchNotes      sql.NullString
			categoryID        sql.NullString
			categoryName      sql.NullString
			orderFeesJSON     sql.NullString
			rawOrderJSON      sql.NullString
			matchDiagnostics  sql.NullString
		)
		err := rows.Scan(
			&record.ID,
			&record.OrderID,
			&record.Provider,
			&transactionID,
			&record.OrderDate,
			&record.ProcessedAt,
			&record.OrderTotal,
			&record.OrderSubtotal,
			&record.OrderTax,
			&record.OrderTip,
			&record.TransactionAmount,
			&record.SplitCount,
			&record.Status,
			&errorMessage,
			&record.ItemCount,
			&record.MatchConfidence,
			&record.DryRun,
			&itemsJSON,
			&splitsJSON,
			&multiDeliveryData,
			&monarchNotes,
			&categoryID,
			&categoryName,
			&orderFeesJSON,
			&rawOrderJSON,
			&matchDiagnostics,
		)
		if err != nil {
			return nil, err
		}

		// Handle nullable string fields
		if transactionID.Valid {
			record.TransactionID = transactionID.String
		}
		if errorMessage.Valid {
			record.ErrorMessage = errorMessage.String
		}
		if itemsJSON.Valid {
			record.ItemsJSON = itemsJSON.String
		}
		if splitsJSON.Valid {
			record.SplitsJSON = splitsJSON.String
		}
		if multiDeliveryData.Valid {
			record.MultiDeliveryData = multiDeliveryData.String
		}
		if monarchNotes.Valid {
			record.MonarchNotes = monarchNotes.String
		}
		if categoryID.Valid {
			record.CategoryID = categoryID.String
		}
		if categoryName.Valid {
			record.CategoryName = categoryName.String
		}
		if orderFeesJSON.Valid {
			record.OrderFeesJSON = orderFeesJSON.String
		}
		if rawOrderJSON.Valid {
			record.RawOrderJSON = rawOrderJSON.String
		}
		if matchDiagnostics.Valid {
			record.MatchDiagnosticsJSON = matchDiagnostics.String
		}

		// Unmarshal JSON fields
		if record.ItemsJSON != "" {
			_ = json.Unmarshal([]byte(record.ItemsJSON), &record.Items)
		}
		if record.SplitsJSON != "" {
			_ = json.Unmarshal([]byte(record.SplitsJSON), &record.Splits)
		}

		orders = append(orders, record)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &OrderListResult{
		Orders:     orders,
		TotalCount: totalCount,
		Limit:      filters.Limit,
		Offset:     filters.Offset,
	}, nil
}

// escapeLikePattern escapes SQLite LIKE wildcards ('%' and '_') and the escape
// character ('\') so user search terms match literally with ESCAPE '\'.
func escapeLikePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// SearchItems searches for items across all orders using SQLite JSON functions
func (s *Storage) SearchItems(query string, limit int) ([]ItemSearchResult, error) {
	if strings.TrimSpace(query) == "" {
		return []ItemSearchResult{}, nil
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	// Use SQLite's json_each to expand items array and search.
	// Guard json_each with json_valid + json_type='array' so invalid or non-array
	// items_json values never raise "malformed JSON" regardless of planner order.
	sqlQuery := `
		SELECT
			p.order_id,
			p.provider,
			COALESCE(date(p.order_date), '') as order_date,
			json_extract(item.value, '$.name') as item_name,
			COALESCE(json_extract(item.value, '$.total_price'), 0) as item_price,
			json_extract(item.value, '$.category') as category
		FROM processing_records p,
		     json_each(CASE
		         WHEN json_valid(p.items_json) THEN
		             CASE WHEN json_type(p.items_json) = 'array' THEN p.items_json ELSE '[]' END
		         ELSE '[]'
		     END) as item
		WHERE p.items_json IS NOT NULL
		  AND p.items_json != ''
		  AND p.items_json != 'null'
		  AND item.type = 'object'
		  AND json_extract(item.value, '$.name') LIKE ? ESCAPE '\'
		ORDER BY p.order_date DESC
		LIMIT ?
	`

	searchPattern := "%" + escapeLikePattern(query) + "%"
	rows, err := s.db.Query(sqlQuery, searchPattern, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var results []ItemSearchResult
	for rows.Next() {
		var r ItemSearchResult
		var category sql.NullString
		err := rows.Scan(
			&r.OrderID,
			&r.Provider,
			&r.OrderDate,
			&r.ItemName,
			&r.ItemPrice,
			&category,
		)
		if err != nil {
			return nil, err
		}
		if category.Valid {
			r.Category = category.String
		}
		results = append(results, r)
	}

	return results, rows.Err()
}

// ListSyncRuns returns sync runs matching filters with pagination, ordered
// deterministically by started_at DESC, id DESC.
func (s *Storage) ListSyncRuns(filters SyncRunFilters) (*SyncRunListResult, error) {
	if filters.Limit <= 0 {
		filters.Limit = 20
	}
	if filters.Limit > 100 {
		filters.Limit = 100
	}
	if filters.Offset < 0 {
		filters.Offset = 0
	}

	where := "WHERE 1=1"
	var args []any

	if provider := strings.TrimSpace(filters.Provider); provider != "" {
		where += " AND LOWER(REPLACE(provider, ' ', '')) = LOWER(REPLACE(?, ' ', ''))"
		args = append(args, provider)
	}
	if filters.DryRun != nil {
		where += " AND dry_run = ?"
		args = append(args, *filters.DryRun)
	}

	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	countQuery := fmt.Sprintf("SELECT COUNT(*) FROM sync_runs %s", where)
	var totalCount int
	if err := tx.QueryRow(countQuery, args...).Scan(&totalCount); err != nil {
		return nil, err
	}

	query := fmt.Sprintf(`
		SELECT id, provider, started_at, completed_at, lookback_days, dry_run,
		       orders_found, orders_processed, orders_skipped, orders_errored, status
		FROM sync_runs
		%s
		ORDER BY started_at DESC, id DESC
		LIMIT ? OFFSET ?
	`, where)

	queryArgs := append(append([]any(nil), args...), filters.Limit, filters.Offset)
	rows, err := tx.Query(query, queryArgs...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	runs := make([]SyncRun, 0)
	for rows.Next() {
		var r SyncRun
		var completedAt sql.NullString
		err := rows.Scan(
			&r.ID,
			&r.Provider,
			&r.StartedAt,
			&completedAt,
			&r.LookbackDays,
			&r.DryRun,
			&r.OrdersFound,
			&r.OrdersProcessed,
			&r.OrdersSkipped,
			&r.OrdersErrored,
			&r.Status,
		)
		if err != nil {
			return nil, err
		}
		if completedAt.Valid {
			r.CompletedAt = completedAt.String
		}
		runs = append(runs, r)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &SyncRunListResult{
		Runs:       runs,
		TotalCount: totalCount,
		Limit:      filters.Limit,
		Offset:     filters.Offset,
	}, nil
}

// GetSyncRun retrieves a sync run by ID
func (s *Storage) GetSyncRun(runID int64) (*SyncRun, error) {
	query := `
		SELECT id, provider, started_at, completed_at, lookback_days, dry_run,
		       orders_found, orders_processed, orders_skipped, orders_errored, status
		FROM sync_runs
		WHERE id = ?
	`

	var r SyncRun
	var completedAt sql.NullString
	err := s.db.QueryRow(query, runID).Scan(
		&r.ID,
		&r.Provider,
		&r.StartedAt,
		&completedAt,
		&r.LookbackDays,
		&r.DryRun,
		&r.OrdersFound,
		&r.OrdersProcessed,
		&r.OrdersSkipped,
		&r.OrdersErrored,
		&r.Status,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if completedAt.Valid {
		r.CompletedAt = completedAt.String
	}

	return &r, nil
}

// ================================================================
// LEDGER REPOSITORY IMPLEMENTATION
// ================================================================

// SaveLedger saves a ledger snapshot with its charges in a transaction
func (s *Storage) SaveLedger(ledger *OrderLedger) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Determine the next ledger version for this order
	var currentVersion int
	err = tx.QueryRow(`
		SELECT COALESCE(MAX(ledger_version), 0)
		FROM order_ledgers
		WHERE order_id = ? AND provider = ?
	`, ledger.OrderID, ledger.Provider).Scan(&currentVersion)
	if err != nil {
		return fmt.Errorf("failed to get current version: %w", err)
	}
	ledger.LedgerVersion = currentVersion + 1

	// Insert the ledger
	result, err := tx.Exec(`
		INSERT INTO order_ledgers
		(order_id, sync_run_id, provider, ledger_state, ledger_version,
		 ledger_json, total_charged, charge_count, payment_method_types,
		 has_refunds, is_valid, validation_notes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		ledger.OrderID,
		nullInt64(ledger.SyncRunID),
		ledger.Provider,
		ledger.LedgerState,
		ledger.LedgerVersion,
		ledger.LedgerJSON,
		ledger.TotalCharged,
		ledger.ChargeCount,
		ledger.PaymentMethodTypes,
		ledger.HasRefunds,
		ledger.IsValid,
		ledger.ValidationNotes,
	)
	if err != nil {
		return fmt.Errorf("failed to insert ledger: %w", err)
	}

	ledgerID, err := result.LastInsertId()
	if err != nil {
		return fmt.Errorf("failed to get ledger ID: %w", err)
	}
	ledger.ID = ledgerID

	// Insert charges
	for i := range ledger.Charges {
		charge := &ledger.Charges[i]
		charge.OrderLedgerID = ledgerID
		charge.OrderID = ledger.OrderID
		charge.SyncRunID = ledger.SyncRunID

		result, err := tx.Exec(`
			INSERT INTO ledger_charges
			(order_ledger_id, order_id, sync_run_id, charge_sequence,
			 charge_amount, charge_type, payment_method, card_type, card_last_four,
			 charged_at, monarch_transaction_id, is_matched, match_confidence, matched_at, split_count)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			charge.OrderLedgerID,
			charge.OrderID,
			nullInt64(charge.SyncRunID),
			charge.ChargeSequence,
			charge.ChargeAmount,
			charge.ChargeType,
			charge.PaymentMethod,
			charge.CardType,
			charge.CardLastFour,
			nullTime(charge.ChargedAt),
			nullString(charge.MonarchTransactionID),
			charge.IsMatched,
			charge.MatchConfidence,
			nullTime(charge.MatchedAt),
			charge.SplitCount,
		)
		if err != nil {
			return fmt.Errorf("failed to insert charge: %w", err)
		}

		chargeID, _ := result.LastInsertId()
		charge.ID = chargeID
	}

	return tx.Commit()
}

// GetLatestLedger retrieves the most recent ledger for an order
func (s *Storage) GetLatestLedger(orderID string) (*OrderLedger, error) {
	query := `
		SELECT id, order_id, sync_run_id, provider, fetched_at, ledger_state,
		       ledger_version, ledger_json, total_charged, charge_count,
		       payment_method_types, has_refunds, is_valid, validation_notes
		FROM order_ledgers
		WHERE order_id = ?
		ORDER BY ledger_version DESC
		LIMIT 1
	`

	ledger := &OrderLedger{}
	var syncRunID sql.NullInt64
	var validationNotes sql.NullString

	err := s.db.QueryRow(query, orderID).Scan(
		&ledger.ID,
		&ledger.OrderID,
		&syncRunID,
		&ledger.Provider,
		&ledger.FetchedAt,
		&ledger.LedgerState,
		&ledger.LedgerVersion,
		&ledger.LedgerJSON,
		&ledger.TotalCharged,
		&ledger.ChargeCount,
		&ledger.PaymentMethodTypes,
		&ledger.HasRefunds,
		&ledger.IsValid,
		&validationNotes,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}

	if syncRunID.Valid {
		ledger.SyncRunID = syncRunID.Int64
	}
	if validationNotes.Valid {
		ledger.ValidationNotes = validationNotes.String
	}

	// Load charges
	charges, err := s.getChargesForLedger(ledger.ID)
	if err != nil {
		return nil, err
	}
	ledger.Charges = charges

	return ledger, nil
}

// GetLedgerHistory retrieves all ledger snapshots for an order (newest first)
func (s *Storage) GetLedgerHistory(orderID string) ([]*OrderLedger, error) {
	query := `
		SELECT id, order_id, sync_run_id, provider, fetched_at, ledger_state,
		       ledger_version, ledger_json, total_charged, charge_count,
		       payment_method_types, has_refunds, is_valid, validation_notes
		FROM order_ledgers
		WHERE order_id = ?
		ORDER BY ledger_version DESC
	`

	rows, err := s.db.Query(query, orderID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var ledgers []*OrderLedger
	for rows.Next() {
		ledger := &OrderLedger{}
		var syncRunID sql.NullInt64
		var validationNotes sql.NullString

		err := rows.Scan(
			&ledger.ID,
			&ledger.OrderID,
			&syncRunID,
			&ledger.Provider,
			&ledger.FetchedAt,
			&ledger.LedgerState,
			&ledger.LedgerVersion,
			&ledger.LedgerJSON,
			&ledger.TotalCharged,
			&ledger.ChargeCount,
			&ledger.PaymentMethodTypes,
			&ledger.HasRefunds,
			&ledger.IsValid,
			&validationNotes,
		)
		if err != nil {
			return nil, err
		}

		if syncRunID.Valid {
			ledger.SyncRunID = syncRunID.Int64
		}
		if validationNotes.Valid {
			ledger.ValidationNotes = validationNotes.String
		}

		// Load charges for each ledger
		charges, err := s.getChargesForLedger(ledger.ID)
		if err != nil {
			return nil, err
		}
		ledger.Charges = charges

		ledgers = append(ledgers, ledger)
	}

	return ledgers, rows.Err()
}

// GetLedgerByID retrieves a specific ledger by ID
func (s *Storage) GetLedgerByID(id int64) (*OrderLedger, error) {
	query := `
		SELECT id, order_id, sync_run_id, provider, fetched_at, ledger_state,
		       ledger_version, ledger_json, total_charged, charge_count,
		       payment_method_types, has_refunds, is_valid, validation_notes
		FROM order_ledgers
		WHERE id = ?
	`

	ledger := &OrderLedger{}
	var syncRunID sql.NullInt64
	var validationNotes sql.NullString

	err := s.db.QueryRow(query, id).Scan(
		&ledger.ID,
		&ledger.OrderID,
		&syncRunID,
		&ledger.Provider,
		&ledger.FetchedAt,
		&ledger.LedgerState,
		&ledger.LedgerVersion,
		&ledger.LedgerJSON,
		&ledger.TotalCharged,
		&ledger.ChargeCount,
		&ledger.PaymentMethodTypes,
		&ledger.HasRefunds,
		&ledger.IsValid,
		&validationNotes,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}

	if syncRunID.Valid {
		ledger.SyncRunID = syncRunID.Int64
	}
	if validationNotes.Valid {
		ledger.ValidationNotes = validationNotes.String
	}

	// Load charges
	charges, err := s.getChargesForLedger(ledger.ID)
	if err != nil {
		return nil, err
	}
	ledger.Charges = charges

	return ledger, nil
}

// ListLedgers returns ledgers matching the given filters with pagination
func (s *Storage) ListLedgers(filters LedgerFilters) (*LedgerListResult, error) {
	// Set defaults
	if filters.Limit <= 0 {
		filters.Limit = 50
	}
	if filters.Limit > 500 {
		filters.Limit = 500
	}
	if filters.Offset < 0 {
		filters.Offset = 0
	}

	// Build WHERE clause
	where := "WHERE 1=1"
	args := []interface{}{}

	if filters.OrderID != "" {
		where += " AND order_id = ?"
		args = append(args, filters.OrderID)
	}
	if filters.Provider != "" {
		where += " AND LOWER(provider) = LOWER(?)"
		args = append(args, filters.Provider)
	}
	if filters.State != "" {
		where += " AND ledger_state = ?"
		args = append(args, filters.State)
	}

	// Get total count
	countQuery := fmt.Sprintf("SELECT COUNT(*) FROM order_ledgers %s", where)
	var totalCount int
	if err := s.db.QueryRow(countQuery, args...).Scan(&totalCount); err != nil {
		return nil, err
	}

	// Get paginated results
	query := fmt.Sprintf(`
		SELECT id, order_id, sync_run_id, provider, fetched_at, ledger_state,
		       ledger_version, ledger_json, total_charged, charge_count,
		       payment_method_types, has_refunds, is_valid, validation_notes
		FROM order_ledgers
		%s
		ORDER BY fetched_at DESC
		LIMIT ? OFFSET ?
	`, where)

	args = append(args, filters.Limit, filters.Offset)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var ledgers []*OrderLedger
	for rows.Next() {
		ledger := &OrderLedger{}
		var syncRunID sql.NullInt64
		var validationNotes sql.NullString

		err := rows.Scan(
			&ledger.ID,
			&ledger.OrderID,
			&syncRunID,
			&ledger.Provider,
			&ledger.FetchedAt,
			&ledger.LedgerState,
			&ledger.LedgerVersion,
			&ledger.LedgerJSON,
			&ledger.TotalCharged,
			&ledger.ChargeCount,
			&ledger.PaymentMethodTypes,
			&ledger.HasRefunds,
			&ledger.IsValid,
			&validationNotes,
		)
		if err != nil {
			return nil, err
		}

		if syncRunID.Valid {
			ledger.SyncRunID = syncRunID.Int64
		}
		if validationNotes.Valid {
			ledger.ValidationNotes = validationNotes.String
		}

		ledgers = append(ledgers, ledger)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &LedgerListResult{
		Ledgers:    ledgers,
		TotalCount: totalCount,
		Limit:      filters.Limit,
		Offset:     filters.Offset,
	}, nil
}

// UpdateChargeMatch updates a ledger charge's match status
func (s *Storage) UpdateChargeMatch(chargeID int64, transactionID string, confidence float64, splitCount int) error {
	query := `
		UPDATE ledger_charges
		SET monarch_transaction_id = ?,
		    is_matched = 1,
		    match_confidence = ?,
		    matched_at = CURRENT_TIMESTAMP,
		    split_count = ?
		WHERE id = ?
	`

	_, err := s.db.Exec(query, transactionID, confidence, splitCount, chargeID)
	return err
}

// GetUnmatchedCharges returns charges that haven't been matched to Monarch transactions
func (s *Storage) GetUnmatchedCharges(provider string, limit int) ([]LedgerCharge, error) {
	if limit <= 0 {
		limit = 100
	}

	var query string
	var args []interface{}

	if provider != "" {
		query = `
			SELECT c.id, c.order_ledger_id, c.order_id, c.sync_run_id, c.charge_sequence,
			       c.charge_amount, c.charge_type, c.payment_method, c.card_type, c.card_last_four,
			       c.monarch_transaction_id, c.is_matched, c.match_confidence, c.matched_at, c.split_count
			FROM ledger_charges c
			JOIN order_ledgers l ON c.order_ledger_id = l.id
			WHERE c.is_matched = 0
			  AND c.charge_type = 'payment'
			  AND l.provider = ?
			ORDER BY l.fetched_at DESC
			LIMIT ?
		`
		args = []interface{}{provider, limit}
	} else {
		query = `
			SELECT c.id, c.order_ledger_id, c.order_id, c.sync_run_id, c.charge_sequence,
			       c.charge_amount, c.charge_type, c.payment_method, c.card_type, c.card_last_four,
			       c.monarch_transaction_id, c.is_matched, c.match_confidence, c.matched_at, c.split_count
			FROM ledger_charges c
			JOIN order_ledgers l ON c.order_ledger_id = l.id
			WHERE c.is_matched = 0
			  AND c.charge_type = 'payment'
			ORDER BY l.fetched_at DESC
			LIMIT ?
		`
		args = []interface{}{limit}
	}

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var charges []LedgerCharge
	for rows.Next() {
		var charge LedgerCharge
		var syncRunID sql.NullInt64
		var txID sql.NullString
		var cardType, cardLastFour sql.NullString
		var matchedAt sql.NullTime

		err := rows.Scan(
			&charge.ID,
			&charge.OrderLedgerID,
			&charge.OrderID,
			&syncRunID,
			&charge.ChargeSequence,
			&charge.ChargeAmount,
			&charge.ChargeType,
			&charge.PaymentMethod,
			&cardType,
			&cardLastFour,
			&txID,
			&charge.IsMatched,
			&charge.MatchConfidence,
			&matchedAt,
			&charge.SplitCount,
		)
		if err != nil {
			return nil, err
		}

		if syncRunID.Valid {
			charge.SyncRunID = syncRunID.Int64
		}
		if txID.Valid {
			charge.MonarchTransactionID = txID.String
		}
		if cardType.Valid {
			charge.CardType = cardType.String
		}
		if cardLastFour.Valid {
			charge.CardLastFour = cardLastFour.String
		}
		if matchedAt.Valid {
			charge.MatchedAt = matchedAt.Time
		}

		charges = append(charges, charge)
	}

	return charges, rows.Err()
}

// getChargesForLedger retrieves all charges for a ledger
func (s *Storage) getChargesForLedger(ledgerID int64) ([]LedgerCharge, error) {
	query := `
		SELECT id, order_ledger_id, order_id, sync_run_id, charge_sequence,
		       charge_amount, charge_type, payment_method, card_type, card_last_four,
		       charged_at, monarch_transaction_id, is_matched, match_confidence, matched_at, split_count
		FROM ledger_charges
		WHERE order_ledger_id = ?
		ORDER BY charge_sequence
	`

	rows, err := s.db.Query(query, ledgerID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var charges []LedgerCharge
	for rows.Next() {
		var charge LedgerCharge
		var syncRunID sql.NullInt64
		var txID sql.NullString
		var cardType, cardLastFour sql.NullString
		var chargedAt, matchedAt sql.NullTime

		err := rows.Scan(
			&charge.ID,
			&charge.OrderLedgerID,
			&charge.OrderID,
			&syncRunID,
			&charge.ChargeSequence,
			&charge.ChargeAmount,
			&charge.ChargeType,
			&charge.PaymentMethod,
			&cardType,
			&cardLastFour,
			&chargedAt,
			&txID,
			&charge.IsMatched,
			&charge.MatchConfidence,
			&matchedAt,
			&charge.SplitCount,
		)
		if err != nil {
			return nil, err
		}

		if syncRunID.Valid {
			charge.SyncRunID = syncRunID.Int64
		}
		if txID.Valid {
			charge.MonarchTransactionID = txID.String
		}
		if cardType.Valid {
			charge.CardType = cardType.String
		}
		if cardLastFour.Valid {
			charge.CardLastFour = cardLastFour.String
		}
		if chargedAt.Valid {
			charge.ChargedAt = chargedAt.Time
		}
		if matchedAt.Valid {
			charge.MatchedAt = matchedAt.Time
		}

		charges = append(charges, charge)
	}

	return charges, rows.Err()
}

// Helper functions for nullable values
func nullInt64(v int64) interface{} {
	if v == 0 {
		return nil
	}
	return v
}

func nullString(v string) interface{} {
	if v == "" {
		return nil
	}
	return v
}

func nullTime(t time.Time) interface{} {
	if t.IsZero() {
		return nil
	}
	return t
}

// ListRecentRecords returns successful, non-dry-run processing records whose
// processed_at is at or after since, newest first. provider filters
// case-insensitively when non-empty. Provisional records are excluded.
func (s *Storage) ListRecentRecords(since time.Time, provider string) ([]ProcessingRecord, error) {
	// Compare by Julian day so rows stored with mixed UTC / local / DST offsets
	// are filtered by instant rather than raw string order; COALESCE(..., 1) lets
	// any legacy non-ISO timestamp pass through to Go-side time comparison below.
	query := `SELECT order_id FROM processing_records
		WHERE status = 'success' AND dry_run = 0
		AND COALESCE(julianday(processed_at) >= julianday(?), 1)`
	args := []any{since.UTC().Format(time.RFC3339Nano)}
	if p := strings.TrimSpace(provider); p != "" {
		query += ` AND LOWER(provider) = LOWER(?)`
		args = append(args, p)
	}

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	records := make([]ProcessingRecord, 0, len(ids))
	for _, id := range ids {
		rec, err := s.GetRecord(id)
		if err != nil {
			return nil, err
		}
		if rec == nil || rec.ProcessedAt.Before(since) {
			continue
		}
		records = append(records, *rec)
	}
	sort.SliceStable(records, func(i, j int) bool {
		return records[i].ProcessedAt.After(records[j].ProcessedAt)
	})
	return records, nil
}
