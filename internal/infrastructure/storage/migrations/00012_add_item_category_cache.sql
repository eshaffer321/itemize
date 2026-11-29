-- +goose Up
-- Persistent item-to-category cache so recurring items skip repeat LLM calls.

-- +goose StatementBegin
CREATE TABLE IF NOT EXISTS item_category_cache (
    cache_key TEXT PRIMARY KEY,
    item_name TEXT NOT NULL,
    category_id TEXT NOT NULL,
    category_name TEXT NOT NULL DEFAULT '',
    source TEXT NOT NULL DEFAULT 'llm',
    model TEXT NOT NULL DEFAULT '',
    hit_count INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_used_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX IF NOT EXISTS idx_item_category_cache_category_id
    ON item_category_cache(category_id);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX IF NOT EXISTS idx_item_category_cache_last_used_at
    ON item_category_cache(last_used_at DESC);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS item_category_cache;
-- +goose StatementEnd
