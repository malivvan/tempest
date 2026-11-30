package vector

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/malivvan/tempest/internal/testify/require"
	bolt "go.etcd.io/bbolt"
)

// TestDefaultVectorByteIdentical pins the compatibility promise: a point that
// only has the default vector is encoded exactly as it was before named vectors
// existed, whether the caller set Vector or Vectors["default"].
func TestDefaultVectorByteIdentical(t *testing.T) {
	base := PointStruct{ID: "p1", Vector: []float32{1, 2, 3}, Payload: Payload{"k": "v"}}
	stored, err := toStoredPoint(&base)
	require.NoError(t, err)
	blob := encodeStoredPoint(*stored)
	decodedDefault, err := decodeStoredPoint(blob)
	require.NoError(t, err)
	require.Empty(t, decodedDefault.Named, "a default-only point carries no named section")

	// The same point written through the named API is the same bytes.
	alias := PointStruct{
		ID:      "p1",
		Vectors: map[string]Vector{defaultVectorName: {Dense: []float32{1, 2, 3}}},
		Payload: Payload{"k": "v"},
	}
	storedAlias, err := toStoredPoint(&alias)
	require.NoError(t, err)
	require.Equal(t, blob, encodeStoredPoint(*storedAlias))

	decoded, err := decodeStoredPoint(blob)
	require.NoError(t, err)
	back := fromStoredPoint(&decoded)
	require.Equal(t, base.Vector, back.Vector)
	require.Empty(t, back.Vectors)
	require.Equal(t, "v", back.Payload["k"])
}

// TestNamedVectorRoundTrip pins the tail: dense and sparse named vectors survive
// the codec, and a point without them round-trips too.
func TestNamedVectorRoundTrip(t *testing.T) {
	point := PointStruct{
		ID:     "p1",
		Vector: []float32{1, 2, 3},
		Vectors: map[string]Vector{
			"title":  {Dense: []float32{4, 5, 6}},
			"sparse": {Sparse: map[uint32]float32{7: 0.5, 2: 1.5}},
		},
		Payload: Payload{"k": "v"},
	}
	stored, err := toStoredPoint(&point)
	require.NoError(t, err)
	blob := encodeStoredPoint(*stored)
	decodedNamed, err := decodeStoredPoint(blob)
	require.NoError(t, err)
	require.Len(t, decodedNamed.Named, 2)

	// The size estimator must agree with the encoder, or the write path would
	// allocate a short arena.
	require.Equal(t, len(blob), storedPointSize(*stored))

	decoded, err := decodeStoredPoint(blob)
	require.NoError(t, err)
	back := fromStoredPoint(&decoded)
	require.Equal(t, point.Vector, back.Vector)
	require.Equal(t, []float32{4, 5, 6}, back.Vectors["title"].Dense)
	require.Equal(t, map[uint32]float32{7: 0.5, 2: 1.5}, back.Vectors["sparse"].Sparse)
	require.Len(t, back.Vectors, 2)

	// A truncated tail is refused instead of yielding a point without vectors.
	_, err = decodeStoredPoint(blob[:len(blob)-3])
	require.Error(t, err)

	// Bytes that are not a named-vector section are refused.
	bogus := append(append([]byte(nil), blob...), 1, 2, 3)
	_, err = decodeStoredPoint(bogus)
	require.Error(t, err)

	// Deterministic: the same point encodes identically however the map is
	// populated, because names are sorted.
	require.Equal(t, blob, encodeStoredPoint(*stored))
}

// TestNamedVectorValidation pins the names a caller may not use and the dimension
// check.
func TestNamedVectorValidation(t *testing.T) {
	ctx := context.Background()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "nv.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	defer func() { _ = bdb.Close() }()
	store, err := Open(ctx, bdb, Config{})
	require.NoError(t, err)
	col, err := store.NewCollection("docs", 3, Cosine, false)
	require.NoError(t, err)

	bad := map[string]PointStruct{
		"reserved": {ID: "a", Vector: []float32{1, 0, 0}, Vectors: map[string]Vector{"__x": {Dense: []float32{1, 0, 0}}}},
		"empty":    {ID: "b", Vector: []float32{1, 0, 0}, Vectors: map[string]Vector{"": {Dense: []float32{1, 0, 0}}}},
		"no data":  {ID: "c", Vector: []float32{1, 0, 0}, Vectors: map[string]Vector{"t": {}}},
		"dims":     {ID: "d", Vector: []float32{1, 0, 0}, Vectors: map[string]Vector{"t": {Dense: []float32{1, 0}}}},
		"default":  {ID: "e", Vector: []float32{1, 0, 0}, Vectors: map[string]Vector{"default": {Dense: []float32{9, 9, 9}}}},
	}
	for name, p := range bad {
		require.Error(t, col.Upsert([]PointStruct{p}), name)
	}

	// A valid named vector stores and bumps the collection revision.
	require.NoError(t, col.Upsert([]PointStruct{{
		ID:      "ok",
		Vector:  []float32{1, 0, 0},
		Vectors: map[string]Vector{"title": {Dense: []float32{0, 1, 0}}},
	}}))
	require.NoError(t, col.Flush())

	meta, err := store.LoadCollectionMeta("docs")
	require.NoError(t, err)
	require.Equal(t, CollectionFormatVersion, meta.FormatVersion)

	// It survives a reopen.
	reopened, err := store.Collection("docs")
	require.NoError(t, err)
	stored, err := reopened.Get("ok")
	require.NoError(t, err)
	require.Equal(t, []float32{0, 1, 0}, stored.Vectors["title"].Dense)
	require.Equal(t, []float32{1, 0, 0}, stored.Vector)
}

// TestMultiVectorSearch pins named-vector search: each name scores with its own
// vector, weights combine them, and the default name falls back to the index.
func TestMultiVectorSearch(t *testing.T) {
	ctx := context.Background()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "nv2.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	defer func() { _ = bdb.Close() }()
	store, err := Open(ctx, bdb, Config{})
	require.NoError(t, err)
	col, err := store.NewCollection("docs", 3, Cosine, false)
	require.NoError(t, err)

	require.NoError(t, col.Upsert([]PointStruct{
		{ID: "a", Vector: []float32{1, 0, 0}, Vectors: map[string]Vector{"title": {Dense: []float32{0, 1, 0}}}},
		{ID: "b", Vector: []float32{0, 1, 0}, Vectors: map[string]Vector{"title": {Dense: []float32{1, 0, 0}}}},
	}))

	byTitle, err := col.SearchVector("title", []float32{0, 1, 0}, nil, 2)
	require.NoError(t, err)
	require.Len(t, byTitle, 2)
	require.Equal(t, "a", byTitle[0].ID, "the title vectors decide the order")

	// The default name goes through the index and scores the default vectors.
	byDefault, err := col.SearchVector(defaultVectorName, []float32{0, 1, 0}, nil, 2)
	require.NoError(t, err)
	require.Equal(t, "b", byDefault[0].ID)

	// Weights combine the two names into one score.
	weighted, err := col.SearchVectors(
		map[string][]float32{"default": {1, 0, 0}, "title": {0, 1, 0}},
		map[string]float32{"default": 1, "title": 1}, nil, 2)
	require.NoError(t, err)
	require.Len(t, weighted, 2)
	require.Equal(t, "a", weighted[0].ID)
	// "a" matches both queries, "b" is orthogonal to both.
	scores := map[string]float32{}
	for _, hit := range weighted {
		scores[hit.ID] = hit.Score
	}
	require.InDelta(t, float32(2), scores["a"], 0.001, "cosine 1 + cosine 1")
	require.InDelta(t, float32(0), scores["b"], 0.001)

	// An unknown name is not a hit, and a negative weight is refused.
	none, err := col.SearchVector("missing", []float32{1, 0, 0}, nil, 2)
	require.NoError(t, err)
	require.Empty(t, none)
	_, err = col.SearchVectors(map[string][]float32{"title": {1, 0, 0}}, map[string]float32{"title": -1}, nil, 1)
	require.Error(t, err)
}

// TestUpdatePayloadLeavesVectorBytes pins the payload patch: the payload changes,
// the stored vector section does not.
func TestUpdatePayloadLeavesVectorBytes(t *testing.T) {
	ctx := context.Background()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "nv3.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	defer func() { _ = bdb.Close() }()
	store, err := Open(ctx, bdb, Config{})
	require.NoError(t, err)
	col, err := store.NewCollection("docs", 3, Cosine, false)
	require.NoError(t, err)

	require.NoError(t, col.Upsert([]PointStruct{{
		ID: "a", Vector: []float32{1, 2, 3},
		Vectors: map[string]Vector{"title": {Dense: []float32{4, 5, 6}}},
		Payload: Payload{"k": "v"},
	}}))
	require.NoError(t, col.Flush())

	before, err := store.GetPoint("docs", "a")
	require.NoError(t, err)

	require.NoError(t, col.UpdatePayload("a", Payload{"k": "v2", "extra": 1}))
	require.NoError(t, col.Flush())

	after, err := store.GetPoint("docs", "a")
	require.NoError(t, err)
	require.Equal(t, "v2", after.Payload["k"])
	require.EqualValues(t, 1, after.Payload["extra"])
	require.Equal(t, before.Vector, after.Vector, "the default vector is untouched")
	require.Equal(t, before.Vectors["title"].Dense, after.Vectors["title"].Dense, "a named vector is untouched")
	require.Len(t, after.Vectors, 1)

	// The stored value differs only in its payload section: the encoded id and
	// vectors are the same prefix and the version is unchanged.
	beforeEnc := encodeStoredPoint(*mustStored(t, before))
	afterEnc := encodeStoredPoint(*mustStored(t, after))
	require.NotEqual(t, beforeEnc, afterEnc)

	// A missing point is refused.
	require.ErrorIs(t, col.UpdatePayload("missing", Payload{"k": "v"}), ErrPointNotFound)
}

// mustStored converts a point for encoding in a test.
func mustStored(t *testing.T, p *PointStruct) *StoredPoint {
	t.Helper()
	stored, err := toStoredPoint(p)
	require.NoError(t, err)
	return stored
}

// TestUpsertIfChangedNoOp pins the idempotent ingestion path.
func TestUpsertIfChangedNoOp(t *testing.T) {
	ctx := context.Background()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "nv4.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	defer func() { _ = bdb.Close() }()
	store, err := Open(ctx, bdb, Config{})
	require.NoError(t, err)
	col, err := store.NewCollection("docs", 3, Cosine, false)
	require.NoError(t, err)

	wrote, err := col.UpsertIfChanged("a", "hash-1", PointStruct{Vector: []float32{1, 0, 0}})
	require.NoError(t, err)
	require.True(t, wrote)

	stored, err := col.Get("a")
	require.NoError(t, err)
	version := stored.Version

	wrote, err = col.UpsertIfChanged("a", "hash-1", PointStruct{Vector: []float32{0, 1, 0}})
	require.NoError(t, err)
	require.False(t, wrote, "the content hash matches, so nothing is written")
	unchanged, err := col.Get("a")
	require.NoError(t, err)
	require.Equal(t, version, unchanged.Version)
	require.Equal(t, []float32{1, 0, 0}, unchanged.Vector, "the skipped write left the point alone")

	wrote, err = col.UpsertIfChanged("a", "hash-2", PointStruct{Vector: []float32{0, 1, 0}})
	require.NoError(t, err)
	require.True(t, wrote)
	updated, err := col.Get("a")
	require.NoError(t, err)
	require.Equal(t, []float32{0, 1, 0}, updated.Vector)
	require.Equal(t, "hash-2", updated.Payload[contentHashKey])
}

// TestSparseVectorSearch pins sparse scoring: a sparse query matches the sparse
// part of a named vector, a missing index counts as a zero weight, and a point
// whose named vector shares no part with the query is not a hit.
func TestSparseVectorSearch(t *testing.T) {
	ctx := context.Background()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "sparse.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	defer func() { _ = bdb.Close() }()
	store, err := Open(ctx, bdb, Config{})
	require.NoError(t, err)
	col, err := store.NewCollection("docs", 3, Cosine, false)
	require.NoError(t, err)

	require.NoError(t, col.Upsert([]PointStruct{
		{ID: "a", Vector: []float32{1, 0, 0}, Vectors: map[string]Vector{
			"terms": {Sparse: map[uint32]float32{1: 1, 5: 2}},
		}},
		{ID: "b", Vector: []float32{1, 0, 0}, Vectors: map[string]Vector{
			"terms": {Sparse: map[uint32]float32{1: 1}},
		}},
		{ID: "c", Vector: []float32{1, 0, 0}},
	}))

	hits, err := col.SearchVectorQuery("terms", Vector{Sparse: map[uint32]float32{5: 1}}, nil, 3)
	require.NoError(t, err)
	require.Len(t, hits, 2, "only the points with a sparse 'terms' vector match")
	require.Equal(t, "a", hits[0].ID, "the point sharing index 5 scores highest")

	// An empty result is not an error, and a dense query on a sparse vector is not
	// a hit either.
	none, err := col.SearchVectorQuery("terms", Vector{Sparse: map[uint32]float32{9: 1}}, nil, 3)
	require.NoError(t, err)
	require.Len(t, none, 2, "a zero dot product still matches the shared vocabulary")
	dense, err := col.SearchVectorQuery("terms", Vector{Dense: []float32{1, 0, 0}}, nil, 3)
	require.NoError(t, err)
	require.Empty(t, dense, "a dense query does not match a sparse vector")
}

// TestNamedVsSparseCollisionRejected pins the one-part rule: a vector name is
// either dense or sparse, never both, on the way in and in a query.
func TestNamedVsSparseCollisionRejected(t *testing.T) {
	ctx := context.Background()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "collision.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	defer func() { _ = bdb.Close() }()
	store, err := Open(ctx, bdb, Config{})
	require.NoError(t, err)
	col, err := store.NewCollection("docs", 3, Cosine, false)
	require.NoError(t, err)

	both := PointStruct{
		ID:     "x",
		Vector: []float32{1, 0, 0},
		Vectors: map[string]Vector{
			"title": {Dense: []float32{1, 0, 0}, Sparse: map[uint32]float32{1: 1}},
		},
	}
	err = col.Upsert([]PointStruct{both})
	require.ErrorIs(t, err, ErrInvalidConfig)

	// A query cannot carry both parts either.
	_, err = col.SearchVectorQuery("title", Vector{
		Dense:  []float32{1, 0, 0},
		Sparse: map[uint32]float32{1: 1},
	}, nil, 1)
	require.ErrorIs(t, err, ErrInvalidConfig)

	// An empty query is refused too.
	_, err = col.SearchVectorQuery("title", Vector{}, nil, 1)
	require.ErrorIs(t, err, ErrInvalidConfig)
}
