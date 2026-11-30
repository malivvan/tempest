package vector

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/malivvan/tempest/internal/testify/require"
	"go.etcd.io/bbolt"
)

// TestIndexStatsTransitions pins what IndexStats reports and when: a collection
// that keeps no snapshot starts stale, compacting makes it current, and a later
// write makes it stale again.
func TestIndexStatsTransitions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vec.db")
	store, bdb := snapshotStore(t, path, Config{})
	defer func() { _ = bdb.Close() }()

	col, err := store.NewCollectionWithOptions(CollectionOptions{
		Name:      "docs",
		VectorLen: 4,
		Metric:    Cosine,
		UseHNSW:   true,
	})
	require.NoError(t, err)
	require.NoError(t, col.Upsert(snapshotPoints(5)))

	stats := col.IndexStats()
	require.Equal(t, "hnsw", stats.Kind)
	require.False(t, stats.Persisted, "persistence was not requested")
	require.True(t, stats.Stale)
	require.Equal(t, 5, stats.Points)
	require.Zero(t, stats.Bytes)

	require.NoError(t, col.CompactIndex(context.Background()))
	stats = col.IndexStats()
	require.True(t, stats.Persisted, "CompactIndex turns persistence on")
	require.False(t, stats.Stale, "the snapshot describes the flushed points")
	require.Positive(t, stats.Bytes)
	require.GreaterOrEqual(t, stats.Layers, 1)
	require.Equal(t, 5, stats.Points)

	require.NoError(t, col.Upsert([]PointStruct{{ID: "z", Vector: []float32{0.2, 0.4, 0.6, 0.8}}}))
	require.True(t, col.IndexStats().Stale, "a write invalidates the snapshot")
	require.Equal(t, 6, col.IndexStats().Points)
}

// TestRebuildIndexPersists pins the explicit rebuild: it re-reads the stored
// points, replaces the index and, when asked, writes a snapshot the next open
// loads.
func TestRebuildIndexPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vec.db")
	store, bdb := snapshotStore(t, path, Config{})
	col, err := store.NewCollectionWithOptions(CollectionOptions{
		Name:      "docs",
		VectorLen: 4,
		Metric:    Cosine,
		UseHNSW:   true,
	})
	require.NoError(t, err)
	require.NoError(t, col.Upsert(snapshotPoints(6)))

	require.NoError(t, col.RebuildIndex(context.Background(), RebuildOptions{Persist: true}))
	stats := col.IndexStats()
	require.True(t, stats.Persisted)
	require.False(t, stats.Stale)
	require.Equal(t, 6, stats.Points)

	require.NoError(t, col.Close())
	require.NoError(t, bdb.Close())

	store2, bdb2 := snapshotStore(t, path, Config{})
	defer func() { _ = bdb2.Close() }()
	reopened, err := store2.Collection("docs")
	require.NoError(t, err)
	require.False(t, reopened.IndexStats().Stale, "the rebuilt snapshot is loadable")
	hits, err := reopened.Search([]float32{1, 0, 0.5, 1}, nil, 2)
	require.NoError(t, err)
	require.Len(t, hits, 2)
}

// TestRebuildIndexCrashSafe pins that a failed rebuild leaves the collection
// serving the index it had: an unreadable stored point must not take search down
// with it.
func TestRebuildIndexCrashSafe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vec.db")
	store, bdb := snapshotStore(t, path, Config{})
	defer func() { _ = bdb.Close() }()

	col, err := store.NewCollectionWithOptions(CollectionOptions{
		Name:      "docs",
		VectorLen: 4,
		Metric:    Cosine,
		UseHNSW:   true,
	})
	require.NoError(t, err)
	require.NoError(t, col.Upsert(snapshotPoints(5)))
	require.NoError(t, col.Flush())

	before, err := col.Search([]float32{1, 0, 0.5, 1}, nil, 3)
	require.NoError(t, err)
	require.Len(t, before, 3)

	// Make one stored point unreadable, which is what an interrupted write or a
	// wrong key looks like to the loader.
	colKey, err := store.bucketKey("docs")
	require.NoError(t, err)
	pointKey, err := store.keyBytes("a")
	require.NoError(t, err)
	require.NoError(t, store.update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(colKey)
		require.NotNil(t, b)
		return b.Put(pointKey, []byte{0xff, 0x00, 0x01})
	}))

	err = col.RebuildIndex(context.Background(), RebuildOptions{})
	require.Error(t, err, "a rebuild over unreadable points must fail")

	after, err := col.Search([]float32{1, 0, 0.5, 1}, nil, 3)
	require.NoError(t, err)
	require.Equal(t, before, after, "the index the collection had still answers")
	require.Equal(t, 5, col.IndexStats().Points)
}

// TestRebuildAfterRewritesSnapshot pins RebuildAfter: a collection that writes
// continuously rewrites its snapshot once the write budget is reached, without
// waiting for Close.
func TestRebuildAfterRewritesSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vec.db")
	store, bdb := snapshotStore(t, path, Config{})
	defer func() { _ = bdb.Close() }()

	col, err := store.NewCollectionWithOptions(CollectionOptions{
		Name:           "docs",
		VectorLen:      4,
		Metric:         Cosine,
		UseHNSW:        true,
		FlushThreshold: 2,
		Index:          IndexOptions{Persist: true, RebuildAfter: 2},
	})
	require.NoError(t, err)
	require.NoError(t, col.CompactIndex(context.Background()))
	require.False(t, col.IndexStats().Stale)

	// One flush of two points reaches the budget and rewrites the snapshot.
	require.NoError(t, col.Upsert(snapshotPoints(2)))
	require.NoError(t, col.Flush())
	stats := col.IndexStats()
	require.False(t, stats.Stale, "the write budget rewrote the snapshot")
	require.Equal(t, 2, stats.Points)

	_, _, found, err := store.loadIndexSnapshot("docs")
	require.NoError(t, err)
	require.True(t, found)
}

// TestCompactIndexFlushesFirst pins that a snapshot never describes points that
// are still buffered: compacting flushes them into the same state.
func TestCompactIndexFlushesFirst(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vec.db")
	store, bdb := snapshotStore(t, path, Config{})
	defer func() { _ = bdb.Close() }()

	col, err := store.NewCollectionWithOptions(CollectionOptions{
		Name:      "docs",
		VectorLen: 4,
		Metric:    Cosine,
		UseHNSW:   true,
	})
	require.NoError(t, err)
	require.NoError(t, col.Upsert(snapshotPoints(4)))
	require.Equal(t, 4, col.Pending())

	require.NoError(t, col.CompactIndex(context.Background()))
	require.Zero(t, col.Pending())

	stored, err := store.LoadCollection("docs")
	require.NoError(t, err)
	meta, _, found, err := store.loadIndexSnapshot("docs")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, pointSetDigest(stored), meta.Digest)
}
