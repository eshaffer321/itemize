package migrations

import (
	"context"
	"database/sql"

	"github.com/pressly/goose/v3"
)

func init() {
	goose.AddMigrationContext(upAddCacheConfidence, downAddCacheConfidence)
}

func upAddCacheConfidence(ctx context.Context, tx *sql.Tx) error {
	var count int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM pragma_table_info('item_category_cache') WHERE name = 'confidence'
	`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `ALTER TABLE item_category_cache ADD COLUMN confidence REAL`)
	return err
}

func downAddCacheConfidence(ctx context.Context, tx *sql.Tx) error {
	var count int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM pragma_table_info('item_category_cache') WHERE name = 'confidence'
	`).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `ALTER TABLE item_category_cache DROP COLUMN confidence`)
	return err
}
