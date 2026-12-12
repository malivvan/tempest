package graphs

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	bolt "go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"

	"github.com/malivvan/tempest/internal"
)

// BenchmarkEdgeIndexBackfill measures the one-time pass a graph that predates
// the endpoint index pays on its first write: every live edge is read and
// indexed once, and the marker then keeps it from ever repeating.
//
// The fixture is the graph the index was added for — 200k edges over 1k nodes.
// The measured operation is one write, because that is what triggers the
// rebuild; the edges themselves are written once, outside the timer.
func BenchmarkEdgeIndexBackfill(b *testing.B) {
	const (
		nodeCount = 1_000
		edgeCount = 200_000
		batchSize = 5_000
	)
	ctx := context.Background()
	bdb, err := bolt.Open(filepath.Join(b.TempDir(), "backfill.db"), 0o600, nil)
	if err != nil {
		b.Fatalf("open database: %v", err)
	}
	defer func() { _ = bdb.Close() }()
	store, err := Open(ctx, bdb, Config{Root: [][]byte{[]byte(internal.GRAPHS)}})
	if err != nil {
		b.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()
	g, err := store.Open("bench")
	if err != nil {
		b.Fatalf("open graph: %v", err)
	}

	nodes := make([]*Node, 0, nodeCount)
	for i := 0; i < nodeCount; i++ {
		nodes = append(nodes, &Node{ID: fmt.Sprintf("n%d", i), Type: "person"})
	}
	if _, err := g.UpsertNodesBatch(ctx, nodes); err != nil {
		b.Fatalf("seed nodes: %v", err)
	}
	for from := 0; from < edgeCount; from += batchSize {
		batch := make([]*Edge, 0, batchSize)
		for i := from; i < from+batchSize && i < edgeCount; i++ {
			batch = append(batch, &Edge{
				ID:   fmt.Sprintf("e%d", i),
				From: fmt.Sprintf("n%d", i%nodeCount),
				To:   fmt.Sprintf("n%d", (i*7+1)%nodeCount),
				Type: "knows",
			})
		}
		if _, err := g.UpsertEdgesBatch(ctx, batch); err != nil {
			b.Fatalf("seed edges: %v", err)
		}
	}

	gs := g.storage.(*graphStorage)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if err := resetEdgeEndpointIndex(ctx, store, gs); err != nil {
			b.Fatalf("reset index: %v", err)
		}
		b.StartTimer()
		// The first write over an unbuilt index is what rebuilds it.
		if err := g.UpsertNode(ctx, &Node{ID: "trigger", Type: "person"}); err != nil {
			b.Fatalf("trigger write: %v", err)
		}
	}
}

// resetEdgeEndpointIndex empties the endpoint index and clears its marker, so
// the next write rebuilds it — the state of a graph written before it existed.
func resetEdgeEndpointIndex(ctx context.Context, store *Store, gs *graphStorage) error {
	return store.update(ctx, func(tx *bolt.Tx) error {
		gb, err := gs.graphBucket(tx, true)
		if err != nil {
			return err
		}
		for _, name := range []string{edgeFromBucket, edgeToBucket} {
			if err := gb.DeleteBucket([]byte(name)); err != nil && !errors.Is(err, bolterrors.ErrBucketNotFound) {
				return err
			}
			if _, err := gb.CreateBucketIfNotExists([]byte(name)); err != nil {
				return err
			}
		}
		b, err := gs.buckets(tx, true)
		if err != nil {
			return err
		}
		return b.schema.Delete([]byte(edgeIndexMarkerKey))
	})
}
