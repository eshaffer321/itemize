package storage

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newLearnTestStore(t *testing.T) *Storage {
	t.Helper()
	tmp := createTempDB(t)
	t.Cleanup(func() { _ = os.Remove(tmp) })
	s, err := NewStorage(tmp)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestListRecentRecords(t *testing.T) {
	s := newLearnTestStore(t)
	now := time.Now().UTC()
	save := func(id, provider, status string, dry bool, ago time.Duration) {
		require.NoError(t, s.SaveRecord(&ProcessingRecord{
			OrderID: id, Provider: provider, TransactionID: "tx-" + id, Status: status, DryRun: dry,
			ProcessedAt: now.Add(-ago), OrderDate: now.Add(-ago), CategoryID: "cat",
			Items: []OrderItem{{Name: "item-" + id}},
		}))
	}
	save("new", "walmart", "success", false, time.Hour)
	save("older", "Costco", "success", false, 48*time.Hour)
	save("ancient", "walmart", "success", false, 90*24*time.Hour)
	save("failed", "walmart", "failed", false, time.Hour)
	save("dry", "walmart", "success", true, time.Hour)

	recs, err := s.ListRecentRecords(now.Add(-7*24*time.Hour), "")
	require.NoError(t, err)
	require.Len(t, recs, 2, "failed, dry-run and out-of-window records excluded")
	assert.Equal(t, "new", recs[0].OrderID, "newest first")
	assert.Equal(t, "older", recs[1].OrderID)
	assert.Equal(t, "tx-new", recs[0].TransactionID)
	require.Len(t, recs[0].Items, 1)
	assert.Equal(t, "item-new", recs[0].Items[0].Name)

	recs, err = s.ListRecentRecords(now.Add(-7*24*time.Hour), "COSTCO")
	require.NoError(t, err)
	require.Len(t, recs, 1, "provider filter is case-insensitive")
	assert.Equal(t, "older", recs[0].OrderID)

	recs, err = s.ListRecentRecords(now.Add(-7*24*time.Hour), "target")
	require.NoError(t, err)
	assert.Empty(t, recs)
}

func TestSourceRank(t *testing.T) {
	assert.Greater(t, SourceRank(CacheSourceUser), SourceRank(CacheSourceLearned))
	assert.Greater(t, SourceRank(CacheSourceLearned), SourceRank(CacheSourceLLM))
	assert.Equal(t, SourceRank(CacheSourceLLM), SourceRank(""))
	assert.Equal(t, SourceRank(CacheSourceLLM), SourceRank("weird"))
}

func TestUpsertCachedCategoryPreserving_Precedence(t *testing.T) {
	s := newLearnTestStore(t)
	put := func(source, cat string) bool {
		ok, err := s.UpsertCachedCategoryPreserving(&CategoryCacheEntry{
			CacheKey: "  Dog Food ", ItemName: "Dog Food", CategoryID: cat, CategoryName: cat, Source: source,
		})
		require.NoError(t, err)
		return ok
	}
	peek := func() *CategoryCacheEntry {
		e, err := s.PeekCachedCategory("dog food")
		require.NoError(t, err)
		require.NotNil(t, e)
		return e
	}

	assert.True(t, put(CacheSourceLLM, "a"), "insert")
	assert.True(t, put(CacheSourceLLM, "b"), "llm may replace llm")
	assert.Equal(t, "b", peek().CategoryID)
	assert.True(t, put(CacheSourceLearned, "c"), "learned replaces llm")
	assert.False(t, put(CacheSourceLLM, "d"), "llm never replaces learned")
	assert.Equal(t, "c", peek().CategoryID)
	assert.True(t, put(CacheSourceLearned, "e"), "learned replaces learned")
	assert.True(t, put(CacheSourceUser, "f"), "user replaces learned")
	assert.False(t, put(CacheSourceLearned, "g"), "learned never replaces user")
	assert.False(t, put(CacheSourceLLM, "h"), "llm never replaces user")
	e := peek()
	assert.Equal(t, "f", e.CategoryID)
	assert.Equal(t, CacheSourceUser, e.Source)
	assert.True(t, put(CacheSourceUser, "i"), "user replaces user")
	assert.Equal(t, "i", peek().CategoryID)

	// empty source defaults to llm and so cannot displace user
	ok, err := s.UpsertCachedCategoryPreserving(&CategoryCacheEntry{CacheKey: "dog food", CategoryID: "z"})
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestUpsertCachedCategoryPreserving_Validation(t *testing.T) {
	s := newLearnTestStore(t)
	_, err := s.UpsertCachedCategoryPreserving(nil)
	assert.Error(t, err)
	_, err = s.UpsertCachedCategoryPreserving(&CategoryCacheEntry{CategoryID: "x"})
	assert.Error(t, err, "cache key required")
	_, err = s.UpsertCachedCategoryPreserving(&CategoryCacheEntry{CacheKey: "k"})
	assert.Error(t, err, "category required")

	// key falls back to item name; default source llm; item name falls back to key
	ok, err := s.UpsertCachedCategoryPreserving(&CategoryCacheEntry{ItemName: "Only Name", CategoryID: "x"})
	require.NoError(t, err)
	assert.True(t, ok)
	e, err := s.PeekCachedCategory("only name")
	require.NoError(t, err)
	require.NotNil(t, e)
	assert.Equal(t, CacheSourceLLM, e.Source)
	ok, err = s.UpsertCachedCategoryPreserving(&CategoryCacheEntry{CacheKey: "bare", CategoryID: "x"})
	require.NoError(t, err)
	assert.True(t, ok)
	e, _ = s.PeekCachedCategory("bare")
	assert.Equal(t, "bare", e.ItemName)
}

func TestPeekCachedCategory_DoesNotTouchHitCount(t *testing.T) {
	s := newLearnTestStore(t)
	e, err := s.PeekCachedCategory("missing")
	require.NoError(t, err)
	assert.Nil(t, e)
	e, err = s.PeekCachedCategory("   ")
	require.NoError(t, err)
	assert.Nil(t, e)

	require.NoError(t, s.UpsertCachedCategory(&CategoryCacheEntry{CacheKey: "milk", CategoryID: "g", Source: "llm"}))
	for i := 0; i < 3; i++ {
		e, err = s.PeekCachedCategory("MILK")
		require.NoError(t, err)
		require.NotNil(t, e)
		assert.Equal(t, 0, e.HitCount)
	}
	hit, err := s.GetCachedCategory("milk")
	require.NoError(t, err)
	assert.Equal(t, 1, hit.HitCount, "Get still counts hits")
}

func TestDeleteCachedCategoryIfSource(t *testing.T) {
	s := newLearnTestStore(t)
	require.NoError(t, s.UpsertCachedCategory(&CategoryCacheEntry{CacheKey: "milk", CategoryID: "g", Source: CacheSourceLearned}))

	ok, err := s.DeleteCachedCategoryIfSource("milk", CacheSourceUser)
	require.NoError(t, err)
	assert.False(t, ok, "wrong source keeps row")
	e, _ := s.PeekCachedCategory("milk")
	assert.NotNil(t, e)

	ok, err = s.DeleteCachedCategoryIfSource(" MILK ", CacheSourceLearned)
	require.NoError(t, err)
	assert.True(t, ok)
	e, _ = s.PeekCachedCategory("milk")
	assert.Nil(t, e)

	ok, err = s.DeleteCachedCategoryIfSource("milk", CacheSourceLearned)
	require.NoError(t, err)
	assert.False(t, ok, "already gone")
	ok, err = s.DeleteCachedCategoryIfSource("  ", CacheSourceLearned)
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestMockRepository_LearnMethodsMirrorStorage(t *testing.T) {
	m := NewMockRepository()
	ok, err := m.UpsertCachedCategoryPreserving(nil)
	assert.Error(t, err)
	assert.False(t, ok)
	ok, err = m.UpsertCachedCategoryPreserving(&CategoryCacheEntry{CacheKey: "k", CategoryID: "a", Source: CacheSourceUser})
	require.NoError(t, err)
	assert.True(t, ok)
	ok, _ = m.UpsertCachedCategoryPreserving(&CategoryCacheEntry{CacheKey: "k", CategoryID: "b", Source: CacheSourceLearned})
	assert.False(t, ok)
	e, _ := m.PeekCachedCategory("K")
	assert.Equal(t, "a", e.CategoryID)
	del, _ := m.DeleteCachedCategoryIfSource("k", CacheSourceLearned)
	assert.False(t, del)
	del, _ = m.DeleteCachedCategoryIfSource("k", CacheSourceUser)
	assert.True(t, del)
	e, _ = m.PeekCachedCategory("k")
	assert.Nil(t, e)

	now := time.Now()
	require.NoError(t, m.SaveRecord(&ProcessingRecord{OrderID: "1", Provider: "Walmart", Status: "success", ProcessedAt: now.Add(-time.Hour)}))
	require.NoError(t, m.SaveRecord(&ProcessingRecord{OrderID: "2", Provider: "walmart", Status: "success", ProcessedAt: now}))
	require.NoError(t, m.SaveRecord(&ProcessingRecord{OrderID: "3", Provider: "walmart", Status: "success", DryRun: true, ProcessedAt: now}))
	require.NoError(t, m.SaveRecord(&ProcessingRecord{OrderID: "4", Provider: "costco", Status: "success", ProcessedAt: now}))
	recs, err := m.ListRecentRecords(now.Add(-2*time.Hour), "WALMART")
	require.NoError(t, err)
	require.Len(t, recs, 2)
	assert.Equal(t, "2", recs[0].OrderID)
}

func TestListRecentRecords_MixedTimezonesAndDST(t *testing.T) {
	s := newLearnTestStore(t)
	mst := time.FixedZone("MST", -7*3600)
	mdt := time.FixedZone("MDT", -6*3600)

	// 2026-11-30 18:00:00-07:00 == 2026-12-01 01:00:00Z (5h AFTER since=20:00Z,
	// even though "18" < "20" lexicographically!).
	sinceUTC := time.Date(2026, 11, 30, 20, 0, 0, 0, time.UTC)
	afterInMST := time.Date(2026, 11, 30, 18, 0, 0, 0, mst)  // 01:00Z next day
	newerInMDT := time.Date(2026, 11, 30, 19, 30, 0, 0, mdt) // 01:30Z next day
	beforeInMST := time.Date(2026, 11, 30, 12, 0, 0, 0, mst) // 19:00Z (1h before sinceUTC)

	require.NoError(t, s.SaveRecord(&ProcessingRecord{
		OrderID: "mst-after", Provider: "walmart", TransactionID: "t1", Status: "success",
		ProcessedAt: afterInMST, OrderDate: afterInMST, CategoryID: "g",
	}))
	require.NoError(t, s.SaveRecord(&ProcessingRecord{
		OrderID: "mdt-newer", Provider: "walmart", TransactionID: "t2", Status: "success",
		ProcessedAt: newerInMDT, OrderDate: newerInMDT, CategoryID: "g",
	}))
	require.NoError(t, s.SaveRecord(&ProcessingRecord{
		OrderID: "mst-before", Provider: "walmart", TransactionID: "t3", Status: "success",
		ProcessedAt: beforeInMST, OrderDate: beforeInMST, CategoryID: "g",
	}))

	recs, err := s.ListRecentRecords(sinceUTC, "")
	require.NoError(t, err)
	require.Len(t, recs, 2)
	assert.Equal(t, "mdt-newer", recs[0].OrderID, "01:30Z must sort ahead of 01:00Z")
	assert.Equal(t, "mst-after", recs[1].OrderID)
}

func TestSaveRecord_DoesNotClobberProvisionalWithDryRunOrFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		repo Repository
	}{
		{"sqlite", newLearnTestStore(t)},
		{"mock", NewMockRepository()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			require.NoError(t, tc.repo.SaveRecord(&ProcessingRecord{
				OrderID: "ORD-PROV", Provider: "Costco", TransactionID: "pending-1",
				Status: "provisional", DryRun: false, ProcessedAt: now, OrderDate: now,
				CategoryID: "elec", CategoryName: "Electronics",
			}))

			// A subsequent -dry-run -force or transient failure must NOT wipe out the provisional state.
			require.NoError(t, tc.repo.SaveRecord(&ProcessingRecord{
				OrderID: "ORD-PROV", Provider: "Costco", TransactionID: "pending-1",
				Status: "dry-run", DryRun: true, ProcessedAt: now.Add(time.Minute), OrderDate: now,
				CategoryID: "groc", CategoryName: "Groceries",
			}))
			require.NoError(t, tc.repo.SaveRecord(&ProcessingRecord{
				OrderID: "ORD-PROV", Provider: "Costco", Status: "failed", DryRun: false,
				ProcessedAt: now.Add(2 * time.Minute), OrderDate: now, ErrorMessage: "network timeout",
			}))

			got, err := tc.repo.GetRecord("ORD-PROV")
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, "provisional", got.Status)
			assert.False(t, got.DryRun)
			assert.Equal(t, "elec", got.CategoryID)
		})
	}
}
