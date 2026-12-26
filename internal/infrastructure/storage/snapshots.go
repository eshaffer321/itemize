package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// SaveTransactionSnapshot stores a pre-mutation Monarch transaction snapshot.
// If an active (non-reverted) snapshot already exists for (order_id, transaction_id)
// from the same sync run or for an already-processed (success/provisional) order,
// original metadata is preserved while was_split and owner_modified are OR-merged,
// and a consolidation sets role and was_consolidated.
// The same applies if the run that took the snapshot started a Monarch write: the
// write may have succeeded even though the order was not recorded, so the current
// values may be itemize's own. Other active snapshots left behind by failed runs
// are refreshed.
func (s *Storage) SaveTransactionSnapshot(snapshot *TransactionSnapshot) error {
	if snapshot == nil {
		return nil
	}
	if strings.TrimSpace(snapshot.OrderID) == "" {
		return fmt.Errorf("snapshot order_id is required")
	}
	if strings.TrimSpace(snapshot.TransactionID) == "" {
		return fmt.Errorf("snapshot transaction_id is required")
	}

	role := strings.TrimSpace(snapshot.Role)
	if role == "" {
		role = SnapshotRoleMatched
	}

	tagIDs := snapshot.OriginalTagIDs
	if tagIDs == nil {
		tagIDs = []string{}
	}
	tagIDsJSON, err := json.Marshal(tagIDs)
	if err != nil {
		return fmt.Errorf("marshal original_tag_ids: %w", err)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		existingID    int64
		existingRunID int64
	)
	err = tx.QueryRow(`
		SELECT id, COALESCE(run_id, 0) FROM transaction_snapshots
		WHERE order_id = ? AND transaction_id = ? AND reverted_at IS NULL
		ORDER BY id ASC
		LIMIT 1
	`, snapshot.OrderID, snapshot.TransactionID).Scan(&existingID, &existingRunID)
	if err != nil && err != sql.ErrNoRows {
		return err
	}

	capturedAt := snapshot.CapturedAt
	if capturedAt.IsZero() {
		capturedAt = time.Now()
	}

	if err == nil {
		preserve := snapshot.RunID != 0 && existingRunID == snapshot.RunID
		if !preserve {
			if err := tx.QueryRow(`
				SELECT EXISTS (
					SELECT 1 FROM processing_records
					WHERE order_id = ? AND dry_run = 0 AND status IN ('success', 'provisional')
				) OR EXISTS (
					SELECT 1 FROM api_calls
					WHERE order_id = ? AND transaction_id = ? AND COALESCE(run_id, 0) = ? AND dry_run = 0
					  AND phase = 'intent' AND method IN ('Transactions.Update', 'Transactions.UpdateSplits')
				)
			`, snapshot.OrderID, snapshot.OrderID, snapshot.TransactionID, existingRunID).Scan(&preserve); err != nil {
				return err
			}
		}

		if preserve {
			if _, err := tx.Exec(`
				UPDATE transaction_snapshots
				SET was_split = CASE WHEN was_split = 1 OR ? = 1 THEN 1 ELSE 0 END,
				    owner_modified = CASE WHEN owner_modified = 1 OR ? = 1 THEN 1 ELSE 0 END,
				    role = CASE WHEN ? = 1 THEN ? ELSE role END,
				    was_consolidated = CASE WHEN was_consolidated = 1 OR ? = 1 THEN 1 ELSE 0 END
				WHERE id = ?
			`, boolToInt(snapshot.WasSplit), boolToInt(snapshot.OwnerModified),
				boolToInt(snapshot.WasConsolidated), role, boolToInt(snapshot.WasConsolidated), existingID); err != nil {
				return err
			}
			return tx.Commit()
		}

		// Stale snapshot from a prior attempt that wrote nothing: refresh in place.
		if _, err := tx.Exec(`
			UPDATE transaction_snapshots
			SET run_id = ?, role = ?, was_split = ?, was_consolidated = ?,
			    original_amount = ?, original_date = ?, original_account_id = ?, original_merchant_name = ?,
			    original_category_id = ?, original_category_name = ?, original_notes = ?,
			    original_needs_review = ?, original_tag_ids_json = ?, original_owner_user_id = ?,
			    owner_modified = ?, captured_at = ?
			WHERE id = ?
		`,
			nullInt64(snapshot.RunID),
			role,
			snapshot.WasSplit,
			snapshot.WasConsolidated,
			snapshot.OriginalAmount,
			nullString(snapshot.OriginalDate),
			nullString(snapshot.OriginalAccountID),
			nullString(snapshot.OriginalMerchantName),
			nullString(snapshot.OriginalCategoryID),
			nullString(snapshot.OriginalCategoryName),
			snapshot.OriginalNotes,
			snapshot.OriginalNeedsReview,
			string(tagIDsJSON),
			nullString(snapshot.OriginalOwnerUserID),
			snapshot.OwnerModified,
			capturedAt,
			existingID,
		); err != nil {
			return err
		}
		return tx.Commit()
	}

	if _, err := tx.Exec(`
		INSERT INTO transaction_snapshots (
			run_id, order_id, transaction_id, role,
			was_split, was_consolidated,
			original_amount, original_date, original_account_id, original_merchant_name,
			original_category_id, original_category_name, original_notes,
			original_needs_review, original_tag_ids_json, original_owner_user_id,
			owner_modified, captured_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		nullInt64(snapshot.RunID),
		snapshot.OrderID,
		snapshot.TransactionID,
		role,
		snapshot.WasSplit,
		snapshot.WasConsolidated,
		snapshot.OriginalAmount,
		nullString(snapshot.OriginalDate),
		nullString(snapshot.OriginalAccountID),
		nullString(snapshot.OriginalMerchantName),
		nullString(snapshot.OriginalCategoryID),
		nullString(snapshot.OriginalCategoryName),
		snapshot.OriginalNotes,
		snapshot.OriginalNeedsReview,
		string(tagIDsJSON),
		nullString(snapshot.OriginalOwnerUserID),
		snapshot.OwnerModified,
		capturedAt,
	); err != nil {
		return err
	}

	return tx.Commit()
}

// GetTransactionSnapshots returns active (non-reverted) snapshots for orderID in capture order.
func (s *Storage) GetTransactionSnapshots(orderID string) ([]TransactionSnapshot, error) {
	rows, err := s.db.Query(`
		SELECT id, COALESCE(run_id, 0), order_id, transaction_id, role,
		       was_split, was_consolidated,
		       original_amount, original_date, original_account_id, original_merchant_name,
		       original_category_id, original_category_name, original_notes,
		       original_needs_review, original_tag_ids_json, original_owner_user_id,
		       owner_modified, captured_at, reverted_at
		FROM transaction_snapshots
		WHERE order_id = ? AND reverted_at IS NULL
		ORDER BY id ASC
	`, orderID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var snapshots []TransactionSnapshot
	for rows.Next() {
		var snap TransactionSnapshot
		var (
			origDate, origAcct, origMerch   sql.NullString
			origCatID, origCatName          sql.NullString
			origNotes, tagIDsJSON, origUser sql.NullString
			capturedAt, revertedAt          sql.NullTime
		)
		if err := rows.Scan(
			&snap.ID,
			&snap.RunID,
			&snap.OrderID,
			&snap.TransactionID,
			&snap.Role,
			&snap.WasSplit,
			&snap.WasConsolidated,
			&snap.OriginalAmount,
			&origDate,
			&origAcct,
			&origMerch,
			&origCatID,
			&origCatName,
			&origNotes,
			&snap.OriginalNeedsReview,
			&tagIDsJSON,
			&origUser,
			&snap.OwnerModified,
			&capturedAt,
			&revertedAt,
		); err != nil {
			return nil, err
		}
		if origDate.Valid {
			snap.OriginalDate = origDate.String
		}
		if origAcct.Valid {
			snap.OriginalAccountID = origAcct.String
		}
		if origMerch.Valid {
			snap.OriginalMerchantName = origMerch.String
		}
		if origCatID.Valid {
			snap.OriginalCategoryID = origCatID.String
		}
		if origCatName.Valid {
			snap.OriginalCategoryName = origCatName.String
		}
		if origNotes.Valid {
			snap.OriginalNotes = origNotes.String
		}
		if origUser.Valid {
			snap.OriginalOwnerUserID = origUser.String
		}
		snap.OriginalTagIDs = []string{}
		if tagIDsJSON.Valid && strings.TrimSpace(tagIDsJSON.String) != "" {
			if err := json.Unmarshal([]byte(tagIDsJSON.String), &snap.OriginalTagIDs); err != nil {
				return nil, fmt.Errorf("unmarshal original_tag_ids_json for snapshot %d: %w", snap.ID, err)
			}
			if snap.OriginalTagIDs == nil {
				snap.OriginalTagIDs = []string{}
			}
		}
		if capturedAt.Valid {
			snap.CapturedAt = capturedAt.Time
		}
		if revertedAt.Valid {
			t := revertedAt.Time
			snap.RevertedAt = &t
		}
		snapshots = append(snapshots, snap)
	}
	return snapshots, rows.Err()
}

// RetargetTransactionSnapshot moves or updates an active snapshot when a pending
// transaction posts under a replacement ID (or records owner_modified on the same ID).
func (s *Storage) RetargetTransactionSnapshot(orderID, oldTxnID, newTxnID string, ownerModified bool) error {
	orderID = strings.TrimSpace(orderID)
	oldTxnID = strings.TrimSpace(oldTxnID)
	newTxnID = strings.TrimSpace(newTxnID)
	if orderID == "" || oldTxnID == "" || newTxnID == "" {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		oldID           int64
		runID           sql.NullInt64
		wasSplit        bool
		wasConsolidated bool
		origAmount      float64
		origDate        sql.NullString
		origAcct        sql.NullString
		origMerch       sql.NullString
		origCatID       sql.NullString
		origCatName     sql.NullString
		origNotes       sql.NullString
		origNeedsReview bool
		tagIDsJSON      sql.NullString
		origOwnerID     sql.NullString
		oldOwnerMod     bool
	)
	err = tx.QueryRow(`
		SELECT id, run_id, was_split, was_consolidated,
		       original_amount, original_date, original_account_id, original_merchant_name,
		       original_category_id, original_category_name, original_notes,
		       original_needs_review, original_tag_ids_json, original_owner_user_id,
		       owner_modified
		FROM transaction_snapshots
		WHERE order_id = ? AND transaction_id = ? AND reverted_at IS NULL
		ORDER BY id ASC
		LIMIT 1
	`, orderID, oldTxnID).Scan(
		&oldID,
		&runID,
		&wasSplit,
		&wasConsolidated,
		&origAmount,
		&origDate,
		&origAcct,
		&origMerch,
		&origCatID,
		&origCatName,
		&origNotes,
		&origNeedsReview,
		&tagIDsJSON,
		&origOwnerID,
		&oldOwnerMod,
	)
	if err == sql.ErrNoRows {
		// Legacy record without a pre-sync snapshot: do not synthesize one.
		return nil
	}
	if err != nil {
		return err
	}

	mergedOwnerMod := oldOwnerMod || ownerModified
	if oldTxnID == newTxnID {
		if ownerModified && !oldOwnerMod {
			if _, err := tx.Exec(`UPDATE transaction_snapshots SET owner_modified = 1 WHERE id = ?`, oldID); err != nil {
				return err
			}
		}
		return tx.Commit()
	}

	now := time.Now()
	var existingNewID int64
	err = tx.QueryRow(`
		SELECT id FROM transaction_snapshots
		WHERE order_id = ? AND transaction_id = ? AND reverted_at IS NULL
		ORDER BY id ASC
		LIMIT 1
	`, orderID, newTxnID).Scan(&existingNewID)
	if err != nil && err != sql.ErrNoRows {
		return err
	}

	if err == nil {
		if mergedOwnerMod || wasSplit || wasConsolidated {
			if _, err := tx.Exec(`
				UPDATE transaction_snapshots
				SET owner_modified = CASE WHEN owner_modified = 1 OR ? = 1 THEN 1 ELSE 0 END,
				    was_split = CASE WHEN was_split = 1 OR ? = 1 THEN 1 ELSE 0 END,
				    was_consolidated = CASE WHEN was_consolidated = 1 OR ? = 1 THEN 1 ELSE 0 END
				WHERE id = ?
			`, boolToInt(mergedOwnerMod), boolToInt(wasSplit), boolToInt(wasConsolidated), existingNewID); err != nil {
				return err
			}
		}
	} else {
		tags := "[]"
		if tagIDsJSON.Valid && strings.TrimSpace(tagIDsJSON.String) != "" {
			tags = tagIDsJSON.String
		}
		if _, err := tx.Exec(`
			INSERT INTO transaction_snapshots (
				run_id, order_id, transaction_id, role,
				was_split, was_consolidated,
				original_amount, original_date, original_account_id, original_merchant_name,
				original_category_id, original_category_name, original_notes,
				original_needs_review, original_tag_ids_json, original_owner_user_id,
				owner_modified, captured_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			runID,
			orderID,
			newTxnID,
			SnapshotRolePostedReplacement,
			wasSplit,
			wasConsolidated,
			origAmount,
			origDate,
			origAcct,
			origMerch,
			origCatID,
			origCatName,
			origNotes,
			origNeedsReview,
			tags,
			origOwnerID,
			mergedOwnerMod,
			now,
		); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(`
		UPDATE transaction_snapshots
		SET reverted_at = ?
		WHERE id = ?
	`, now, oldID); err != nil {
		return err
	}

	return tx.Commit()
}

// MarkSnapshotsReverted marks all active snapshots for orderID as reverted.
func (s *Storage) MarkSnapshotsReverted(orderID string) error {
	if strings.TrimSpace(orderID) == "" {
		return nil
	}
	_, err := s.db.Exec(`
		UPDATE transaction_snapshots
		SET reverted_at = ?
		WHERE order_id = ? AND reverted_at IS NULL
	`, time.Now(), orderID)
	return err
}

// MarkOrderReverted marks an order's processing record as 'reverted', appends an
// audit entry to processing_attempts, and marks active snapshots as reverted and
// transaction associations as superseded. It removes a resolved unmatched entry, so
// that the order can be listed as unmatched again.
func (s *Storage) MarkOrderReverted(orderID, note string) error {
	return s.MarkOrderRevertedPreservingSnapshots(orderID, note, nil)
}

// MarkOrderRevertedPreservingSnapshots marks an order as reverted like
// MarkOrderReverted while leaving active snapshots for keepTxnIDs un-reverted.
func (s *Storage) MarkOrderRevertedPreservingSnapshots(orderID, note string, keepTxnIDs []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		provider          string
		transactionID     sql.NullString
		orderDate         sql.NullTime
		orderTotal        float64
		orderSubtotal     float64
		orderTax          float64
		orderTip          float64
		transactionAmount float64
		splitCount        int
		itemCount         int
		matchConfidence   float64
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
	err = tx.QueryRow(`
		SELECT COALESCE(provider, ''), transaction_id, order_date,
		       COALESCE(order_total, 0), COALESCE(order_subtotal, 0), COALESCE(order_tax, 0),
		       COALESCE(order_tip, 0), COALESCE(transaction_amount, 0),
		       COALESCE(split_count, 0), COALESCE(item_count, 0), COALESCE(match_confidence, 0),
		       items_json, splits_json, multi_delivery_data,
		       monarch_notes, category_id, category_name, order_fees_json, raw_order_json,
		       match_diagnostics_json
		FROM processing_records
		WHERE order_id = ?
	`, orderID).Scan(
		&provider,
		&transactionID,
		&orderDate,
		&orderTotal,
		&orderSubtotal,
		&orderTax,
		&orderTip,
		&transactionAmount,
		&splitCount,
		&itemCount,
		&matchConfidence,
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
			return fmt.Errorf("order %q not found", orderID)
		}
		return err
	}

	now := time.Now()
	if _, err := tx.Exec(`
		INSERT INTO processing_attempts
		(run_id, order_id, provider, transaction_id, order_date, processed_at,
		 order_total, order_subtotal, order_tax, order_tip, transaction_amount,
		 split_count, status, error_message, item_count, match_confidence,
		 dry_run, items_json, splits_json, multi_delivery_data,
		 monarch_notes, category_id, category_name, order_fees_json, raw_order_json,
		 match_diagnostics_json)
		VALUES (NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'reverted', ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		orderID,
		provider,
		transactionID,
		orderDate,
		now,
		orderTotal,
		orderSubtotal,
		orderTax,
		orderTip,
		transactionAmount,
		splitCount,
		nullString(note),
		itemCount,
		matchConfidence,
		itemsJSON,
		splitsJSON,
		multiDeliveryData,
		monarchNotes,
		categoryID,
		categoryName,
		orderFeesJSON,
		rawOrderJSON,
		matchDiagnostics,
	); err != nil {
		return err
	}

	if _, err := tx.Exec(`
		UPDATE processing_records
		SET status = 'reverted',
		    error_message = ?,
		    processed_at = ?
		WHERE order_id = ?
	`, nullString(note), now, orderID); err != nil {
		return err
	}

	var keep []string
	seen := make(map[string]bool, len(keepTxnIDs))
	for _, raw := range keepTxnIDs {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		keep = append(keep, id)
	}
	if len(keep) == 0 {
		if _, err := tx.Exec(`
			UPDATE transaction_snapshots
			SET reverted_at = ?
			WHERE order_id = ? AND reverted_at IS NULL
		`, now, orderID); err != nil {
			return err
		}
	} else {
		placeholders := make([]string, len(keep))
		args := make([]any, 0, 2+len(keep))
		args = append(args, now, orderID)
		for i, id := range keep {
			placeholders[i] = "?"
			args = append(args, id)
		}
		query := fmt.Sprintf(`
			UPDATE transaction_snapshots
			SET reverted_at = ?
			WHERE order_id = ? AND reverted_at IS NULL AND transaction_id NOT IN (%s)
		`, strings.Join(placeholders, ", "))
		if _, err := tx.Exec(query, args...); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(supersedeOrderTransactions, orderID); err != nil {
		return err
	}

	if _, err := tx.Exec(`DELETE FROM unmatched_orders WHERE order_id = ? AND state = ?`, orderID, UnmatchedStateResolved); err != nil {
		return err
	}

	return tx.Commit()
}

// GetLatestProcessedRecord returns the most recent non-dry-run record with status
// 'success' or 'provisional', optionally filtered case-insensitively by provider.
func (s *Storage) GetLatestProcessedRecord(provider string) (*ProcessingRecord, error) {
	query := `
		SELECT order_id
		FROM processing_records
		WHERE dry_run = 0 AND status IN ('success', 'provisional')
	`
	var args []any
	if p := strings.TrimSpace(provider); p != "" {
		query += ` AND LOWER(provider) = LOWER(?)`
		args = append(args, p)
	}
	query += ` ORDER BY COALESCE(julianday(processed_at), 0) DESC, id DESC LIMIT 1`

	var orderID string
	err := s.db.QueryRow(query, args...).Scan(&orderID)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return s.GetRecord(orderID)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
