package migrations

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/pressly/goose/v3"
)

func init() {
	goose.AddMigrationContext(upSupersededOrderTransactions, downSupersededOrderTransactions)
}

// supersedeStatements mark the rows that no longer describe what an order owns.
// Earlier versions only ever added rows. Each statement skips rows that an
// earlier one marked.
var supersedeStatements = []string{
	// Orders that are not synced (undone, failed) and rows from dry runs.
	`UPDATE order_transactions SET superseded_at = CURRENT_TIMESTAMP
	 WHERE NOT EXISTS (
	         SELECT 1 FROM processing_records pr
	         WHERE pr.order_id = order_transactions.order_id
	           AND pr.dry_run = 0 AND pr.status IN ('success', 'provisional'))
	    OR EXISTS (
	         SELECT 1 FROM sync_runs sr
	         WHERE sr.id = order_transactions.run_id AND sr.dry_run = 1)`,

	// Rows written before the order's latest undo.
	`UPDATE order_transactions SET superseded_at = CURRENT_TIMESTAMP
	 WHERE superseded_at IS NULL AND EXISTS (
	         SELECT 1 FROM processing_attempts pa
	         WHERE pa.order_id = order_transactions.order_id AND pa.status = 'reverted'
	           AND julianday(pa.created_at) >= julianday(order_transactions.observed_at)
	           AND EXISTS (
	                 SELECT 1 FROM order_transactions later
	                 WHERE later.order_id = order_transactions.order_id
	                   AND later.id > order_transactions.id
	                   AND later.role != 'posted_replacement'
	                   AND (order_transactions.run_id IS NULL
	                        OR COALESCE(later.run_id, 0) != order_transactions.run_id)))`,

	// Rows from a match that a later one (-force) replaced. A later match
	// without refunds leaves the earlier refund credits with the order. If the
	// record still names an earlier transaction, the later match was not saved.
	`UPDATE order_transactions SET superseded_at = CURRENT_TIMESTAMP
	 WHERE superseded_at IS NULL AND EXISTS (
	         SELECT 1 FROM order_transactions later
	         WHERE later.order_id = order_transactions.order_id
	           AND later.superseded_at IS NULL
	           AND later.id > order_transactions.id
	           AND COALESCE(later.run_id, 0) != COALESCE(order_transactions.run_id, 0)
	           AND later.role != 'posted_replacement'
	           AND (order_transactions.role != 'refund' OR later.role = 'refund')
	           AND NOT EXISTS (
	                 SELECT 1 FROM processing_records pr
	                 WHERE pr.order_id = later.order_id
	                   AND EXISTS (
	                         SELECT 1 FROM order_transactions named
	                         WHERE named.order_id = pr.order_id AND named.transaction_id = pr.transaction_id)
	                   AND NOT EXISTS (
	                         SELECT 1 FROM order_transactions named
	                         WHERE named.order_id = pr.order_id AND named.transaction_id = pr.transaction_id
	                           AND (named.id >= later.id OR COALESCE(named.run_id, 0) = COALESCE(later.run_id, 0)))))`,

	// Pending transactions that posted under a new ID: the main row of a match
	// (its first) and earlier replacements, when the record names another one.
	`UPDATE order_transactions SET superseded_at = CURRENT_TIMESTAMP
	 WHERE superseded_at IS NULL
	   AND role != 'refund'
	   AND transaction_id != (
	         SELECT COALESCE(pr.transaction_id, '') FROM processing_records pr
	         WHERE pr.order_id = order_transactions.order_id)
	   AND EXISTS (
	         SELECT 1 FROM order_transactions later
	         WHERE later.order_id = order_transactions.order_id
	           AND later.id > order_transactions.id
	           AND later.role = 'posted_replacement')
	   AND (role = 'posted_replacement' OR NOT EXISTS (
	         SELECT 1 FROM order_transactions earlier
	         WHERE earlier.order_id = order_transactions.order_id
	           AND COALESCE(earlier.run_id, 0) = COALESCE(order_transactions.run_id, 0)
	           AND earlier.id < order_transactions.id))`,
}

func upSupersededOrderTransactions(ctx context.Context, tx *sql.Tx) error {
	exists, err := hasSupersededAt(ctx, tx)
	if err != nil || exists {
		return err
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE order_transactions ADD COLUMN superseded_at TIMESTAMP`); err != nil {
		return err
	}
	for i, stmt := range supersedeStatements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("mark out-of-date order transactions (step %d): %w", i+1, err)
		}
	}
	// Undo used to leave an order's unmatched entry resolved, so the order could not
	// be listed or dismissed as unmatched again.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM unmatched_orders
		WHERE state = 'resolved'
		  AND NOT EXISTS (
			SELECT 1 FROM processing_records pr
			WHERE pr.order_id = unmatched_orders.order_id
			  AND pr.dry_run = 0 AND pr.status IN ('success', 'provisional'))
		  AND (EXISTS (
			SELECT 1 FROM processing_records pr
			WHERE pr.order_id = unmatched_orders.order_id AND pr.status = 'reverted')
		   OR EXISTS (
			SELECT 1 FROM processing_attempts pa
			WHERE pa.order_id = unmatched_orders.order_id AND pa.status = 'reverted'))`); err != nil {
		return fmt.Errorf("remove resolved unmatched entries of undone orders: %w", err)
	}
	return nil
}

func downSupersededOrderTransactions(ctx context.Context, tx *sql.Tx) error {
	exists, err := hasSupersededAt(ctx, tx)
	if err != nil || !exists {
		return err
	}
	_, err = tx.ExecContext(ctx, `ALTER TABLE order_transactions DROP COLUMN superseded_at`)
	return err
}

func hasSupersededAt(ctx context.Context, tx *sql.Tx) (bool, error) {
	var count int
	err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM pragma_table_info('order_transactions') WHERE name = 'superseded_at'
	`).Scan(&count)
	return count > 0, err
}
