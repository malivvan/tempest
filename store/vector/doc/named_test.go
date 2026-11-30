package doc

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/malivvan/tempest/internal/testify/require"
	"github.com/malivvan/tempest/store/vector"
	bolt "go.etcd.io/bbolt"
)

// docTestIndex opens a document index over a temporary vector store.
func docTestIndex(t *testing.T) *Index {
	t.Helper()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "doc.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bdb.Close() })
	store, err := vector.Open(context.Background(), bdb, vector.Config{})
	require.NoError(t, err)
	idx, err := Open(store, "docs")
	require.NoError(t, err)
	return idx
}

// TestNamedVectorsThroughDocument pins the facade: a document carries named
// vectors, reads them back, and searches them by name (dense and sparse).
func TestNamedVectorsThroughDocument(t *testing.T) {
	idx := docTestIndex(t)

	require.NoError(t, idx.Upsert(&Document{
		ID:        "a",
		Content:   "first",
		Embedding: []float32{1, 0, 0},
		Vectors: map[string]vector.Vector{
			"title": {Dense: []float32{0, 1, 0}},
			"terms": {Sparse: map[uint32]float32{3: 2, 7: 1}},
		},
	}))
	require.NoError(t, idx.Upsert(&Document{
		ID:        "b",
		Content:   "second",
		Embedding: []float32{0, 1, 0},
		Vectors: map[string]vector.Vector{
			"title": {Dense: []float32{1, 0, 0}},
			"terms": {Sparse: map[uint32]float32{3: 1}},
		},
	}))

	// The named vectors survive a read.
	got, ok, err := idx.Get("a")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []float32{0, 1, 0}, got.Vectors["title"].Dense)
	require.Equal(t, float32(2), got.Vectors["terms"].Sparse[3])

	// A dense named search ranks by the title vector.
	hits, err := idx.SearchNamed("title", vector.Vector{Dense: []float32{0, 1, 0}}, 2)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	require.Equal(t, "a", hits[0].ID)

	// A sparse named search ranks by the sparse part.
	sparse, err := idx.SearchNamed("terms", vector.Vector{Sparse: map[uint32]float32{7: 1}}, 2)
	require.NoError(t, err)
	require.Len(t, sparse, 2)
	require.Equal(t, "a", sparse[0].ID, "the document that has index 7 scores above zero")

	// Listing carries the named vectors too.
	list, err := idx.All()
	require.NoError(t, err)
	require.Len(t, list, 2)
	for _, d := range list {
		require.NotEmpty(t, d.Vectors)
	}
}
