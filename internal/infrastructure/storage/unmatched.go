package storage

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// minKnownOrderDate excludes Go zero timestamps (0001-01-01 in any serialized
// UTC format) from age-based queries while preserving every real order date.
var minKnownOrderDate = time.Date(1, 1, 2, 0, 0, 0, 0, time.UTC)

// GetUnmatchedOrder retrieves an unmatched order entry by order ID (nil, nil when absent).
func (s *Storage) GetUnmatchedOrder(orderID string) (*UnmatchedOrder, error) {
	id := strings.TrimSpace(orderID)
	if id == "" {
		return nil, nil
	}

	row := s.db.QueryRow(`
		SELECT order_id, provider, account, order_date, order_total, expected_amount,
		       item_count, items_summary, reason, match_diagnostics_json, state,
		       attempt_count, first_seen_at, last_seen_at, resolved_at,
		       resolved_transaction_id, dismissed_reason
		FROM unmatched_orders
		WHERE order_id = ?
	`, id)

	entry, err := scanUnmatchedOrder(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return entry, nil
}

// RecordUnmatchedOrder inserts a new open unmatched order (attempt_count = 1)
// or increments attempt_count and updates last_seen_at / reason / diagnostics.
// Dismissed and resolved entries remain untouched unless ResetDismissed is true.
func (s *Storage) RecordUnmatchedOrder(entry *UnmatchedOrder) error {
	if entry == nil {
		return fmt.Errorf("unmatched order entry cannot be nil")
	}
	id := strings.TrimSpace(entry.OrderID)
	if id == "" {
		return fmt.Errorf("order_id is required")
	}
	provider := strings.ToLower(strings.TrimSpace(entry.Provider))
	if provider == "" {
		return fmt.Errorf("provider is required")
	}
	account := strings.TrimSpace(entry.Account)

	now := time.Now().UTC()
	firstSeen := entry.FirstSeenAt
	if firstSeen.IsZero() {
		firstSeen = now
	} else {
		firstSeen = firstSeen.UTC()
	}
	lastSeen := entry.LastSeenAt
	if lastSeen.IsZero() {
		lastSeen = firstSeen
	} else {
		lastSeen = lastSeen.UTC()
	}
	orderDate := entry.OrderDate.UTC()

	expected := entry.ExpectedAmount
	if expected == 0 {
		expected = entry.OrderTotal
	}

	if entry.ResetDismissed {
		_, err := s.db.Exec(`
			INSERT INTO unmatched_orders (
				order_id, provider, account, order_date, order_total, expected_amount,
				item_count, items_summary, reason, match_diagnostics_json, state,
				attempt_count, first_seen_at, last_seen_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'open', 1, ?, ?)
			ON CONFLICT(order_id) DO UPDATE SET
				provider = excluded.provider,
				account = CASE WHEN excluded.account != '' THEN excluded.account ELSE unmatched_orders.account END,
				order_date = excluded.order_date,
				order_total = excluded.order_total,
				expected_amount = excluded.expected_amount,
				item_count = excluded.item_count,
				items_summary = excluded.items_summary,
				reason = excluded.reason,
				match_diagnostics_json = excluded.match_diagnostics_json,
				state = 'open',
				attempt_count = unmatched_orders.attempt_count + 1,
				last_seen_at = excluded.last_seen_at,
				resolved_at = NULL,
				resolved_transaction_id = NULL,
				dismissed_reason = NULL
		`,
			id, provider, account, orderDate, entry.OrderTotal, expected,
			entry.ItemCount, entry.ItemsSummary, entry.Reason, nullString(entry.MatchDiagnosticsJSON),
			firstSeen, lastSeen,
		)
		return err
	}

	_, err := s.db.Exec(`
		INSERT INTO unmatched_orders (
			order_id, provider, account, order_date, order_total, expected_amount,
			item_count, items_summary, reason, match_diagnostics_json, state,
			attempt_count, first_seen_at, last_seen_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'open', 1, ?, ?)
		ON CONFLICT(order_id) DO UPDATE SET
			provider = excluded.provider,
			account = CASE WHEN excluded.account != '' THEN excluded.account ELSE unmatched_orders.account END,
			order_date = excluded.order_date,
			order_total = excluded.order_total,
			expected_amount = excluded.expected_amount,
			item_count = excluded.item_count,
			items_summary = excluded.items_summary,
			reason = excluded.reason,
			match_diagnostics_json = CASE
				WHEN excluded.match_diagnostics_json IS NOT NULL THEN excluded.match_diagnostics_json
				WHEN excluded.reason = unmatched_orders.reason THEN unmatched_orders.match_diagnostics_json
				ELSE NULL
			END,
			attempt_count = unmatched_orders.attempt_count + 1,
			last_seen_at = excluded.last_seen_at
		WHERE unmatched_orders.state = 'open'
	`,
		id, provider, account, orderDate, entry.OrderTotal, expected,
		entry.ItemCount, entry.ItemsSummary, entry.Reason, nullString(entry.MatchDiagnosticsJSON),
		firstSeen, lastSeen,
	)
	return err
}

// ResolveUnmatchedOrder marks an unmatched order resolved when it exists.
func (s *Storage) ResolveUnmatchedOrder(orderID, transactionID string, resolvedAt time.Time) error {
	id := strings.TrimSpace(orderID)
	if id == "" {
		return nil
	}
	ts := resolvedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	} else {
		ts = ts.UTC()
	}
	_, err := s.db.Exec(`
		UPDATE unmatched_orders
		SET state = 'resolved',
		    resolved_at = ?,
		    resolved_transaction_id = ?
		WHERE order_id = ? AND state != 'resolved'
	`, ts, nullString(strings.TrimSpace(transactionID)), id)
	return err
}

// DismissUnmatchedOrder marks an unmatched order dismissed and returns true if updated.
func (s *Storage) DismissUnmatchedOrder(orderID, reason string, dismissedAt time.Time) (bool, error) {
	id := strings.TrimSpace(orderID)
	if id == "" {
		return false, fmt.Errorf("order_id is required")
	}
	ts := dismissedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	} else {
		ts = ts.UTC()
	}
	res, err := s.db.Exec(`
		UPDATE unmatched_orders
		SET state = 'dismissed',
		    resolved_at = ?,
		    dismissed_reason = ?
		WHERE order_id = ? AND state = 'open'
	`, ts, nullString(strings.TrimSpace(reason)), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DismissUnmatchedOrders bulk-dismisses open unmatched orders matching filter.
func (s *Storage) DismissUnmatchedOrders(filter UnmatchedFilter, reason string, dismissedAt time.Time) (int64, error) {
	ts := dismissedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	} else {
		ts = ts.UTC()
	}

	clauses := []string{"state = 'open'"}
	args := []any{ts, nullString(strings.TrimSpace(reason))}

	if p := strings.ToLower(strings.TrimSpace(filter.Provider)); p != "" {
		clauses = append(clauses, "provider = ?")
		args = append(args, p)
	}
	if filter.HasAccount {
		clauses = append(clauses, "account = ?")
		args = append(args, strings.TrimSpace(filter.Account))
	} else if a := strings.TrimSpace(filter.Account); a != "" {
		clauses = append(clauses, "account = ?")
		args = append(args, a)
	}
	if !filter.OlderThan.IsZero() {
		clauses = append(clauses, "order_date >= ? AND order_date < ?")
		args = append(args, minKnownOrderDate, filter.OlderThan.UTC())
	}

	query := "UPDATE unmatched_orders SET state = 'dismissed', resolved_at = ?, dismissed_reason = ? WHERE " + strings.Join(clauses, " AND ")
	res, err := s.db.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListUnmatchedOrders lists unmatched orders matching filter, ordered oldest order_date first.
func (s *Storage) ListUnmatchedOrders(filter UnmatchedFilter) ([]UnmatchedOrder, error) {
	var clauses []string
	var args []any

	state := strings.ToLower(strings.TrimSpace(string(filter.State)))
	if state != "" && state != "all" {
		clauses = append(clauses, "state = ?")
		args = append(args, state)
	}
	if p := strings.ToLower(strings.TrimSpace(filter.Provider)); p != "" {
		clauses = append(clauses, "provider = ?")
		args = append(args, p)
	}
	if filter.HasAccount {
		clauses = append(clauses, "account = ?")
		args = append(args, strings.TrimSpace(filter.Account))
	} else if a := strings.TrimSpace(filter.Account); a != "" {
		clauses = append(clauses, "account = ?")
		args = append(args, a)
	}
	if !filter.OlderThan.IsZero() {
		clauses = append(clauses, "order_date >= ? AND order_date < ?")
		args = append(args, minKnownOrderDate, filter.OlderThan.UTC())
	}

	query := `
		SELECT order_id, provider, account, order_date, order_total, expected_amount,
		       item_count, items_summary, reason, match_diagnostics_json, state,
		       attempt_count, first_seen_at, last_seen_at, resolved_at,
		       resolved_transaction_id, dismissed_reason
		FROM unmatched_orders
	`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY order_date ASC, order_id ASC"
	if filter.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, filter.Limit)
	}

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]UnmatchedOrder, 0)
	for rows.Next() {
		entry, err := scanUnmatchedOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *entry)
	}
	return out, rows.Err()
}

type unmatchedScanner interface {
	Scan(dest ...any) error
}

func scanUnmatchedOrder(sc unmatchedScanner) (*UnmatchedOrder, error) {
	var (
		entry        UnmatchedOrder
		stateStr     string
		diagJSON     sql.NullString
		resolvedAt   sql.NullTime
		resolvedTxID sql.NullString
		dismissedWhy sql.NullString
	)
	err := sc.Scan(
		&entry.OrderID,
		&entry.Provider,
		&entry.Account,
		&entry.OrderDate,
		&entry.OrderTotal,
		&entry.ExpectedAmount,
		&entry.ItemCount,
		&entry.ItemsSummary,
		&entry.Reason,
		&diagJSON,
		&stateStr,
		&entry.AttemptCount,
		&entry.FirstSeenAt,
		&entry.LastSeenAt,
		&resolvedAt,
		&resolvedTxID,
		&dismissedWhy,
	)
	if err != nil {
		return nil, err
	}
	entry.State = UnmatchedState(stateStr)
	if diagJSON.Valid {
		entry.MatchDiagnosticsJSON = diagJSON.String
	}
	if resolvedAt.Valid {
		t := resolvedAt.Time
		entry.ResolvedAt = &t
	}
	if resolvedTxID.Valid {
		entry.ResolvedTransactionID = resolvedTxID.String
	}
	if dismissedWhy.Valid {
		entry.DismissedReason = dismissedWhy.String
	}
	return &entry, nil
}
