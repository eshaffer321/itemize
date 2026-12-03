-- +goose Up
-- Persistent queue of retailer orders awaiting a matching Monarch transaction.

-- +goose StatementBegin
CREATE TABLE IF NOT EXISTS unmatched_orders (
    order_id TEXT PRIMARY KEY,
    provider TEXT NOT NULL,
    account TEXT NOT NULL DEFAULT '',
    order_date TIMESTAMP NOT NULL,
    order_total REAL NOT NULL DEFAULT 0,
    expected_amount REAL NOT NULL DEFAULT 0,
    item_count INTEGER NOT NULL DEFAULT 0,
    items_summary TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    match_diagnostics_json TEXT,
    state TEXT NOT NULL DEFAULT 'open',
    attempt_count INTEGER NOT NULL DEFAULT 1,
    first_seen_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_seen_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    resolved_at TIMESTAMP,
    resolved_transaction_id TEXT,
    dismissed_reason TEXT
);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX IF NOT EXISTS idx_unmatched_orders_state_date
    ON unmatched_orders(state, order_date ASC);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX IF NOT EXISTS idx_unmatched_orders_provider_account
    ON unmatched_orders(provider, account, state);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS unmatched_orders;
-- +goose StatementEnd
