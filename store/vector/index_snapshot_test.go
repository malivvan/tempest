package vector

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/malivvan/tempest/internal/testify/require"
	"go.etcd.io/bbolt"
)

// snapshotStore opens a vector store on a temporary database file.
func snapshotStore(t *testing.T, path string, cfg Config) (*Store, *bbolt.DB) {
	t.Helper()
	bdb, err := bbolt.Open(path, 0o600, &bbolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	store, err := Open(context.Background(), bdb, cfg)
	require.NoError(t, err)
	return store, bdb
}

// snapshotPoints returns n distinct points in a 4-dimensional space.
func snapshotPoints(n int) []PointStruct {
	points := make([]PointStruct, 0, n)
	for i := 0; i < n; i++ {
		v := float32(i+1) / float32(n+1)
		points = append(points, PointStruct{
			ID:      string(rune('a' + i)),
			Vector:  []float32{v, 1 - v, v / 2, 1},
			Payload: Payload{"n": float64(i)},
		})
	}
	return points
}

// TestIndexSnapshotRoundTrip pins the snapshot contract: a collection that keeps
// an index snapshot writes it on Close, and reopening loads it instead of
// rebuilding the graph (a rebuild leaves the index dirty).
func TestIndexSnapshotRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vec.db")
	const dim = 4

	store, bdb := snapshotStore(t, path, Config{})
	col, err := store.NewCollectionWithOptions(CollectionOptions{
		Name:      "docs",
		VectorLen: dim,
		Metric:    Cosine,
		UseHNSW:   true,
		Index:     IndexOptions{Persist: true},
	})
	require.NoError(t, err)
	require.NoError(t, col.Upsert(snapshotPoints(8)))

	before, err := col.Search([]float32{1, 0, 0.5, 1}, nil, 3)
	require.NoError(t, err)
	require.Len(t, before, 3)

	stats := col.IndexStats()
	require.Equal(t, "hnsw", stats.Kind)
	require.True(t, stats.Persisted)
	require.True(t, stats.Stale, "the snapshot is stale while writes are buffered")
	require.Equal(t, 8, stats.Points)

	require.NoError(t, col.Close())

	// The snapshot is on disk and describes the stored point set.
	meta, graph, found, err := store.loadIndexSnapshot("docs")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, IndexFormatVersion, meta.FormatVersion)
	require.Equal(t, "hnsw", meta.Kind)
	require.Equal(t, 8, meta.Points)
	require.Positive(t, meta.Layers)
	require.Equal(t, int64(len(graph)), meta.Bytes)
	require.Len(t, graph, int(meta.Bytes))

	stored, err := store.LoadCollection("docs")
	require.NoError(t, err)
	require.Equal(t, pointSetDigest(stored), meta.Digest)
	require.NoError(t, bdb.Close())

	// Reopening loads the snapshot: the index is neither stale nor rebuilt.
	store2, bdb2 := snapshotStore(t, path, Config{})
	defer func() { _ = bdb2.Close() }()
	col2, err := store2.NewCollectionWithOptions(CollectionOptions{
		Name:      "docs",
		VectorLen: dim,
		Metric:    Cosine,
		UseHNSW:   true,
	})
	require.NoError(t, err)
	stats = col2.IndexStats()
	require.False(t, stats.Stale, "a loaded snapshot is current, a rebuilt index is not")
	require.True(t, stats.Persisted)
	require.Equal(t, 8, stats.Points)
	require.Positive(t, stats.Bytes)
	require.GreaterOrEqual(t, stats.Layers, 1)

	after, err := col2.Search([]float32{1, 0, 0.5, 1}, nil, 3)
	require.NoError(t, err)
	require.Equal(t, before, after, "a snapshot must answer exactly like the index it was taken from")
	require.NoError(t, col2.Close())

	// A write through the loaded collection marks the snapshot stale again.
	col3, err := store2.Collection("docs")
	require.NoError(t, err)
	require.NoError(t, col3.Upsert([]PointStruct{{ID: "z", Vector: []float32{0.1, 0.2, 0.3, 0.4}}}))
	require.True(t, col3.IndexStats().Stale)
}

// TestIndexSnapshotDigestMismatchRebuilds pins the fail-safe path: a snapshot
// that does not describe the stored points is ignored, so a stale graph can never
// hide a point that was written after it.
func TestIndexSnapshotDigestMismatchRebuilds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vec.db")
	const dim = 4

	store, bdb := snapshotStore(t, path, Config{})
	col, err := store.NewCollectionWithOptions(CollectionOptions{
		Name:      "docs",
		VectorLen: dim,
		Metric:    Cosine,
		UseHNSW:   true,
		Index:     IndexOptions{Persist: true},
	})
	require.NoError(t, err)
	require.NoError(t, col.Upsert(snapshotPoints(4)))
	require.NoError(t, col.Close())

	// Write a point behind the collection's back: the stored point set no longer
	// matches the snapshot's digest.
	require.NoError(t, store.UpsertPoints("docs", []PointStruct{
		{ID: "late", Vector: []float32{0.5, 0.5, 0.5, 0.5}},
	}))

	reopened, err := store.Collection("docs")
	require.NoError(t, err)
	stats := reopened.IndexStats()
	require.True(t, stats.Stale, "a snapshot from before the last write must not be loaded")
	if _, err := reopened.Get("late"); err != nil {
		t.Fatalf("Get: %v", err)
	}
	require.Equal(t, 5, stats.Points)

	// It was also dropped, so the next open does not pay for reading it again.
	_, _, found, err := store.loadIndexSnapshot("docs")
	require.NoError(t, err)
	require.False(t, found)
	require.NoError(t, bdb.Close())
}

// TestCorruptSnapshotFallsBack pins the recovery path: a snapshot whose bytes do
// not decode is dropped and the index is rebuilt from the points.
func TestCorruptSnapshotFallsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vec.db")
	const dim = 4

	store, bdb := snapshotStore(t, path, Config{})
	col, err := store.NewCollectionWithOptions(CollectionOptions{
		Name:      "docs",
		VectorLen: dim,
		Metric:    Cosine,
		UseHNSW:   true,
		Index:     IndexOptions{Persist: true},
	})
	require.NoError(t, err)
	require.NoError(t, col.Upsert(snapshotPoints(6)))
	require.NoError(t, col.Close())

	// Replace the graph with bytes that decode to nothing.
	colBucket, err := store.bucketKey("docs")
	require.NoError(t, err)
	require.NoError(t, store.update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(colBucket)
		require.NotNil(t, b)
		sb := b.Bucket([]byte(indexSnapshotBucket))
		require.NotNil(t, sb)
		sealed, err := store.sealBytes([]byte{1, 2, 3, 4, 5})
		require.NoError(t, err)
		return sb.Put([]byte(indexSnapshotGraphKey), sealed)
	}))

	reopened, err := store.Collection("docs")
	require.NoError(t, err)
	stats := reopened.IndexStats()
	require.True(t, stats.Stale)
	require.Equal(t, 6, stats.Points)
	hits, err := reopened.Search([]float32{1, 0, 0.5, 1}, nil, 2)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	require.NoError(t, bdb.Close())
}

// TestFlatPersistenceDecision pins the documented decision: a flat index keeps no
// snapshot, because loading one is a copy of the points rather than a graph
// construction, so there is nothing to save.
func TestFlatPersistenceDecision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vec.db")
	const dim = 4

	store, bdb := snapshotStore(t, path, Config{})
	col, err := store.NewCollectionWithOptions(CollectionOptions{
		Name:      "docs",
		VectorLen: dim,
		Metric:    Cosine,
		Index:     IndexOptions{Persist: true, RebuildAfter: 1},
	})
	require.NoError(t, err)
	require.NoError(t, col.Upsert(snapshotPoints(3)))
	require.NoError(t, col.CompactIndex(context.Background()))
	require.NoError(t, col.Close())

	_, _, found, err := store.loadIndexSnapshot("docs")
	require.NoError(t, err)
	require.False(t, found, "a flat collection writes no snapshot")

	reopened, err := store.Collection("docs")
	require.NoError(t, err)
	stats := reopened.IndexStats()
	require.Equal(t, "flat", stats.Kind)
	require.False(t, stats.Persisted)
	require.Zero(t, stats.Bytes)
	require.Equal(t, 3, stats.Points)
	require.NoError(t, reopened.Close())
	require.NoError(t, bdb.Close())
}

// TestReservedPointID pins that a point can never be stored where the index
// snapshot lives.
func TestReservedPointID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vec.db")

	store, bdb := snapshotStore(t, path, Config{})
	defer func() { _ = bdb.Close() }()
	col, err := store.NewCollectionWithOptions(CollectionOptions{
		Name:      "docs",
		VectorLen: 2,
		Metric:    Cosine,
		UseHNSW:   true,
	})
	require.NoError(t, err)
	err = col.Upsert([]PointStruct{{ID: indexSnapshotBucket, Vector: []float32{1, 0}}})
	require.ErrorIs(t, err, ErrInvalidConfig)
}
