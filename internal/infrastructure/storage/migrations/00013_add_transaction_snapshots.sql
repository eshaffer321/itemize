-- +goose Up
-- Pre-mutation Monarch transaction snapshots for safe `itemize undo` rollback.

-- +goose StatementBegin
CREATE TABLE IF NOT EXISTS transaction_snapshots (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id INTEGER,
    order_id TEXT NOT NULL,
    transaction_id TEXT NOT NULL,
    role TEXT NOT NULL DEFAULT 'matched',
    was_split BOOLEAN NOT NULL DEFAULT 0,
    was_consolidated BOOLEAN NOT NULL DEFAULT 0,
    original_amount REAL NOT NULL DEFAULT 0,
    original_date TEXT,
    original_account_id TEXT,
    original_merchant_name TEXT,
    original_category_id TEXT,
    original_category_name TEXT,
    original_notes TEXT,
    original_needs_review BOOLEAN NOT NULL DEFAULT 0,
    original_tag_ids_json TEXT NOT NULL DEFAULT '[]',
    original_owner_user_id TEXT,
    owner_modified BOOLEAN NOT NULL DEFAULT 0,
    captured_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    reverted_at TIMESTAMP,
    FOREIGN KEY (run_id) REFERENCES sync_runs(id)
);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX IF NOT EXISTS idx_transaction_snapshots_order_id
    ON transaction_snapshots(order_id);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX IF NOT EXISTS idx_transaction_snapshots_transaction_id
    ON transaction_snapshots(transaction_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS transaction_snapshots;
-- +goose StatementEnd
