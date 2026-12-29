package storage

import (
	"database/sql"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/domain/categorizer"
)

// GetCachedCategory returns the cached entry for cacheKey (nil, nil when absent)
// and increments hit_count + updates last_used_at on a hit.
func (s *Storage) GetCachedCategory(cacheKey string) (*CategoryCacheEntry, error) {
	key := strings.ToLower(strings.TrimSpace(cacheKey))
	if key == "" {
		return nil, nil
	}

	var entry CategoryCacheEntry
	var confidence sql.NullFloat64
	err := s.db.QueryRow(`
		SELECT cache_key, item_name, category_id, category_name, source, confidence, model,
		       hit_count, created_at, updated_at, last_used_at
		FROM item_category_cache
		WHERE cache_key = ?
	`, key).Scan(
		&entry.CacheKey,
		&entry.ItemName,
		&entry.CategoryID,
		&entry.CategoryName,
		&entry.Source,
		&confidence,
		&entry.Model,
		&entry.HitCount,
		&entry.CreatedAt,
		&entry.UpdatedAt,
		&entry.LastUsedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if confidence.Valid {
		v := confidence.Float64
		entry.Confidence = &v
	}

	now := time.Now().UTC()
	if _, updateErr := s.db.Exec(`
		UPDATE item_category_cache
		SET hit_count = hit_count + 1, last_used_at = ?
		WHERE cache_key = ?
	`, now, key); updateErr == nil {
		entry.HitCount++
		entry.LastUsedAt = now
	}

	return &entry, nil
}

// UpsertCachedCategory inserts or updates a cached item-to-category mapping.
func (s *Storage) UpsertCachedCategory(entry *CategoryCacheEntry) error {
	if entry == nil {
		return fmt.Errorf("cache entry cannot be nil")
	}
	key := strings.ToLower(strings.TrimSpace(entry.CacheKey))
	if key == "" {
		key = strings.ToLower(strings.TrimSpace(entry.ItemName))
	}
	if key == "" {
		return fmt.Errorf("cache_key is required")
	}
	if strings.TrimSpace(entry.CategoryID) == "" {
		return fmt.Errorf("category_id is required")
	}

	itemName := strings.TrimSpace(entry.ItemName)
	if itemName == "" {
		itemName = key
	}
	source := strings.TrimSpace(entry.Source)
	if source == "" {
		source = "llm"
	}

	now := time.Now().UTC()
	confVal := nullableConfidenceArg(source, entry.Confidence)
	_, err := s.db.Exec(`
		INSERT INTO item_category_cache (
			cache_key, item_name, category_id, category_name, source, confidence, model,
			hit_count, created_at, updated_at, last_used_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)
		ON CONFLICT(cache_key) DO UPDATE SET
			item_name = excluded.item_name,
			category_id = excluded.category_id,
			category_name = excluded.category_name,
			source = excluded.source,
			confidence = excluded.confidence,
			model = excluded.model,
			updated_at = excluded.updated_at,
			last_used_at = excluded.last_used_at
	`, key, itemName, entry.CategoryID, entry.CategoryName, source, confVal, entry.Model, now, now, now)
	return err
}

// ListCachedCategories lists cached mappings ordered by most recently used.
// When filter is non-empty, matches case-insensitively on item_name, cache_key,
// or category_name.
func (s *Storage) ListCachedCategories(filter string, limit int) ([]CategoryCacheEntry, error) {
	return s.ListCachedCategoriesFiltered(CategoryCacheFilter{
		Query: filter,
		Limit: limit,
	})
}

// ListCachedCategoriesFiltered lists cached mappings matching optional query,
// source, and needs_review filters, ordered by most recently used.
func (s *Storage) ListCachedCategoriesFiltered(filter CategoryCacheFilter) ([]CategoryCacheEntry, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 200
	}

	var (
		conds []string
		args  []any
	)

	const normalizedSourceExpr = `LOWER(COALESCE(NULLIF(TRIM(source), ''), 'llm'))`

	if trimmedQuery := strings.ToLower(strings.TrimSpace(filter.Query)); trimmedQuery != "" {
		like := "%" + escapeLikePattern(trimmedQuery) + "%"
		conds = append(conds, `(LOWER(item_name) LIKE ? ESCAPE '\' OR LOWER(cache_key) LIKE ? ESCAPE '\' OR LOWER(category_name) LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like)
	}
	if trimmedSource := strings.ToLower(strings.TrimSpace(filter.Source)); trimmedSource != "" {
		conds = append(conds, normalizedSourceExpr+` = ?`)
		args = append(args, trimmedSource)
	}
	if filter.NeedsReview != nil {
		threshold := categorizer.ResolveReviewThreshold(&filter.ReviewThreshold, nil)
		// SQLite stores ±Inf outside [-math.MaxFloat64, math.MaxFloat64]; treat
		// non-finite confidence as unknown (needs review) without misclassifying
		// finite values like math.MaxFloat64.
		needsReviewExpr := `(` + normalizedSourceExpr + ` NOT IN ('user', 'learned') AND (confidence IS NULL OR confidence > ? OR confidence < ? OR confidence < ?))`
		if *filter.NeedsReview {
			conds = append(conds, needsReviewExpr)
		} else {
			conds = append(conds, `NOT `+needsReviewExpr)
		}
		args = append(args, math.MaxFloat64, -math.MaxFloat64, threshold)
	}

	var b strings.Builder
	b.WriteString(`
		SELECT cache_key, item_name, category_id, category_name, source, confidence, model,
		       hit_count, created_at, updated_at, last_used_at
		FROM item_category_cache
	`)
	if len(conds) > 0 {
		b.WriteString(` WHERE `)
		b.WriteString(strings.Join(conds, ` AND `))
	}
	b.WriteString(`
		ORDER BY last_used_at DESC, cache_key ASC
		LIMIT ?
	`)
	args = append(args, limit)

	rows, err := s.db.Query(b.String(), args...)
	if err != nil {
		return nil, err
	}
	return scanCategoryCacheRows(rows)
}

// ListAllCachedCategories returns every row in item_category_cache without a row
// cap, ordered by last_used_at DESC, cache_key ASC.
func (s *Storage) ListAllCachedCategories() ([]CategoryCacheEntry, error) {
	rows, err := s.db.Query(`
		SELECT cache_key, item_name, category_id, category_name, source, confidence, model,
		       hit_count, created_at, updated_at, last_used_at
		FROM item_category_cache
		ORDER BY last_used_at DESC, cache_key ASC
	`)
	if err != nil {
		return nil, err
	}
	return scanCategoryCacheRows(rows)
}

// ListCachedCategoriesBySources lists cached mappings whose source is in
// sources (e.g., "user", "learned"), ordered by source priority
// (user > learned > llm), hit_count DESC, last_used_at DESC, cache_key ASC.
// When limit <= 0, all matching rows are returned.
func (s *Storage) ListCachedCategoriesBySources(sources []string, limit int) ([]CategoryCacheEntry, error) {
	seen := make(map[string]struct{}, len(sources))
	normalized := make([]string, 0, len(sources))
	for _, src := range sources {
		clean := strings.ToLower(strings.TrimSpace(src))
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		normalized = append(normalized, clean)
	}
	if len(normalized) == 0 {
		return []CategoryCacheEntry{}, nil
	}

	placeholders := make([]string, len(normalized))
	args := make([]any, 0, len(normalized)+1)
	for i, src := range normalized {
		placeholders[i] = "?"
		args = append(args, src)
	}

	var b strings.Builder
	b.WriteString(`SELECT cache_key, item_name, category_id, category_name, source, confidence, model,
			       hit_count, created_at, updated_at, last_used_at
			FROM item_category_cache
			WHERE LOWER(source) IN (`)
	b.WriteString(strings.Join(placeholders, ","))
	b.WriteString(`)
			ORDER BY `)
	_, _ = fmt.Fprintf(&b, sourceRankSQL, "LOWER(source)")
	b.WriteString(` DESC, hit_count DESC, last_used_at DESC, cache_key ASC`)
	if limit > 0 {
		b.WriteString(` LIMIT ?`)
		args = append(args, limit)
	}

	rows, err := s.db.Query(b.String(), args...)
	if err != nil {
		return nil, err
	}
	return scanCategoryCacheRows(rows)
}

func scanCategoryCacheRows(rows *sql.Rows) ([]CategoryCacheEntry, error) {
	defer func() { _ = rows.Close() }()

	entries := make([]CategoryCacheEntry, 0)
	for rows.Next() {
		var entry CategoryCacheEntry
		var confidence sql.NullFloat64
		if err := rows.Scan(
			&entry.CacheKey,
			&entry.ItemName,
			&entry.CategoryID,
			&entry.CategoryName,
			&entry.Source,
			&confidence,
			&entry.Model,
			&entry.HitCount,
			&entry.CreatedAt,
			&entry.UpdatedAt,
			&entry.LastUsedAt,
		); err != nil {
			return nil, err
		}
		if confidence.Valid {
			v := confidence.Float64
			entry.Confidence = &v
		}
		entries = append(entries, entry)
	}

	return entries, rows.Err()
}

// DeleteCachedCategory removes the entry matching cacheKey exactly (trimmed
// and lowercased) and returns true when a row was deleted.
func (s *Storage) DeleteCachedCategory(cacheKey string) (bool, error) {
	key := strings.ToLower(strings.TrimSpace(cacheKey))
	if key == "" {
		return false, nil
	}
	res, err := s.db.Exec(`DELETE FROM item_category_cache WHERE cache_key = ?`, key)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DeleteCachedCategories removes entries whose cache_key or item_name contains
// pattern (case-insensitive) and returns the number of deleted rows.
func (s *Storage) DeleteCachedCategories(pattern string) (int64, error) {
	trimmed := strings.ToLower(strings.TrimSpace(pattern))
	if trimmed == "" {
		return 0, fmt.Errorf("delete pattern cannot be empty")
	}

	like := "%" + escapeLikePattern(trimmed) + "%"
	res, err := s.db.Exec(`
		DELETE FROM item_category_cache
		WHERE LOWER(cache_key) LIKE ? ESCAPE '\' OR LOWER(item_name) LIKE ? ESCAPE '\'
	`, like, like)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ClearCategoryCache deletes all entries in item_category_cache.
func (s *Storage) ClearCategoryCache() (int64, error) {
	res, err := s.db.Exec(`DELETE FROM item_category_cache`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Cache entry sources, ordered by trust: user > learned > anything else (llm).
const (
	CacheSourceUser    = "user"
	CacheSourceLearned = "learned"
	CacheSourceLLM     = "llm"
)

// sourceRankSQL ranks a source column expression; higher wins on conflict.
const sourceRankSQL = `CASE %s WHEN 'user' THEN 3 WHEN 'learned' THEN 2 ELSE 1 END`

// SourceRank returns the precedence of a cache source (user > learned > llm).
func SourceRank(source string) int {
	switch strings.TrimSpace(source) {
	case CacheSourceUser:
		return 3
	case CacheSourceLearned:
		return 2
	default:
		return 1
	}
}

// UpsertCachedCategoryPreserving inserts or updates a mapping like
// UpsertCachedCategory, but never replaces an existing entry whose source
// outranks the new entry's source (user > learned > llm). It is a single SQL
// statement so concurrent writers cannot interleave a read-then-write. It
// returns true when the row was written.
func (s *Storage) UpsertCachedCategoryPreserving(entry *CategoryCacheEntry) (bool, error) {
	if entry == nil {
		return false, fmt.Errorf("cache entry cannot be nil")
	}
	key := strings.ToLower(strings.TrimSpace(entry.CacheKey))
	if key == "" {
		key = strings.ToLower(strings.TrimSpace(entry.ItemName))
	}
	if key == "" {
		return false, fmt.Errorf("cache_key is required")
	}
	if strings.TrimSpace(entry.CategoryID) == "" {
		return false, fmt.Errorf("category_id is required")
	}
	itemName := strings.TrimSpace(entry.ItemName)
	if itemName == "" {
		itemName = key
	}
	source := strings.TrimSpace(entry.Source)
	if source == "" {
		source = CacheSourceLLM
	}

	now := time.Now().UTC()
	confVal := nullableConfidenceArg(source, entry.Confidence)
	res, err := s.db.Exec(`
		INSERT INTO item_category_cache (
			cache_key, item_name, category_id, category_name, source, confidence, model,
			hit_count, created_at, updated_at, last_used_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)
		ON CONFLICT(cache_key) DO UPDATE SET
			item_name = excluded.item_name,
			category_id = excluded.category_id,
			category_name = excluded.category_name,
			source = excluded.source,
			confidence = excluded.confidence,
			model = excluded.model,
			updated_at = excluded.updated_at,
			last_used_at = excluded.last_used_at
		WHERE `+fmt.Sprintf(sourceRankSQL, "item_category_cache.source")+` <= `+fmt.Sprintf(sourceRankSQL, "excluded.source")+`
	`, key, itemName, entry.CategoryID, entry.CategoryName, source, confVal, entry.Model, now, now, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func nullableConfidenceArg(source string, conf *float64) sql.NullFloat64 {
	if conf != nil {
		return sql.NullFloat64{Float64: *conf, Valid: true}
	}
	if strings.EqualFold(source, CacheSourceUser) || strings.EqualFold(source, CacheSourceLearned) {
		return sql.NullFloat64{Float64: 1.0, Valid: true}
	}
	return sql.NullFloat64{}
}

// DeleteCachedCategoryIfSource removes the entry for cacheKey only when its
// source equals source. It returns true when a row was deleted.
func (s *Storage) DeleteCachedCategoryIfSource(cacheKey, source string) (bool, error) {
	key := strings.ToLower(strings.TrimSpace(cacheKey))
	if key == "" {
		return false, nil
	}
	res, err := s.db.Exec(`DELETE FROM item_category_cache WHERE cache_key = ? AND source = ?`, key, source)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// PeekCachedCategory returns the cached entry without touching hit_count or
// last_used_at (nil, nil when absent).
func (s *Storage) PeekCachedCategory(cacheKey string) (*CategoryCacheEntry, error) {
	key := strings.ToLower(strings.TrimSpace(cacheKey))
	if key == "" {
		return nil, nil
	}
	var entry CategoryCacheEntry
	var confidence sql.NullFloat64
	err := s.db.QueryRow(`
		SELECT cache_key, item_name, category_id, category_name, source, confidence, model,
		       hit_count, created_at, updated_at, last_used_at
		FROM item_category_cache WHERE cache_key = ?
	`, key).Scan(&entry.CacheKey, &entry.ItemName, &entry.CategoryID, &entry.CategoryName,
		&entry.Source, &confidence, &entry.Model, &entry.HitCount, &entry.CreatedAt, &entry.UpdatedAt, &entry.LastUsedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if confidence.Valid {
		v := confidence.Float64
		entry.Confidence = &v
	}
	return &entry, nil
}
