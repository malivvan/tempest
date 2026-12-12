package graphs

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

// countingStorage wraps a graph storage and counts the transactions a read
// takes. It is how the batch tests prove "one read" rather than "one read per
// id" without reaching into the store's internals, and how the bounded-read
// test counts the edge records a page decodes.
type countingStorage struct {
	Storage
	reads       int
	writes      int
	edgeDecodes int
	nodeDecodes int
}

func (c *countingStorage) Read(ctx context.Context, fn func(Reader) error) error {
	c.reads++
	return c.Storage.Read(ctx, func(r Reader) error {
		return fn(&countingReader{Reader: r, owner: c})
	})
}

func (c *countingStorage) Write(ctx context.Context, fn func(Writer) error) error {
	c.writes++
	return c.Storage.Write(ctx, fn)
}

// EdgeIDsTouching forwards the optional adjacency capability, so a counted
// graph answers the bounded read exactly as the wrapped storage does.
func (c *countingStorage) EdgeIDsTouching(ctx context.Context, nodeID, direction string) ([]string, error) {
	if ix, ok := c.Storage.(adjacencyIndexer); ok {
		return ix.EdgeIDsTouching(ctx, nodeID, direction)
	}
	return nil, errEdgeIndexAbsent
}

// The property-index capability is forwarded too, so the counted graph reads
// through the index exactly as the wrapped storage does.

func (c *countingStorage) CreatePropertyIndex(ctx context.Context, spec PropertyIndex) error {
	if ix, ok := c.Storage.(propertyIndexer); ok {
		return ix.CreatePropertyIndex(ctx, spec)
	}
	return ErrIndexUnsupported
}

func (c *countingStorage) DropPropertyIndex(ctx context.Context, kind, key string) error {
	if ix, ok := c.Storage.(propertyIndexer); ok {
		return ix.DropPropertyIndex(ctx, kind, key)
	}
	return ErrIndexUnsupported
}

func (c *countingStorage) PropertyIndexes(ctx context.Context) ([]PropertyIndex, error) {
	if ix, ok := c.Storage.(propertyIndexer); ok {
		return ix.PropertyIndexes(ctx)
	}
	return nil, ErrIndexUnsupported
}

func (c *countingStorage) LookupPropertyIndex(ctx context.Context, kind, key string, from, to []byte, limit int) ([]string, error) {
	if ix, ok := c.Storage.(propertyIndexer); ok {
		return ix.LookupPropertyIndex(ctx, kind, key, from, to, limit)
	}
	return nil, ErrIndexUnsupported
}

func (c *countingStorage) HasPropertyIndex(ctx context.Context, kind, key string) (bool, error) {
	if ix, ok := c.Storage.(propertyIndexer); ok {
		return ix.HasPropertyIndex(ctx, kind, key)
	}
	return false, ErrIndexUnsupported
}

// countingReader counts the single-edge decodes a read performs.
type countingReader struct {
	Reader
	owner *countingStorage
}

func (r *countingReader) Edge(ctx context.Context, id string) (*EdgeRecord, error) {
	r.owner.edgeDecodes++
	return r.Reader.Edge(ctx, id)
}

func (r *countingReader) Node(ctx context.Context, id string) (*NodeRecord, error) {
	r.owner.nodeDecodes++
	return r.Reader.Node(ctx, id)
}

// countedGraph opens a second graph over the same storage so reads go through
// the counter while writes keep going through the fixture graph.
func countedGraph(t *testing.T) (*Graph, *Graph, *countingStorage) {
	t.Helper()
	writer, _ := newTestGraph(t)
	counter := &countingStorage{Storage: writer.Storage()}
	return writer, NewStorage(counter), counter
}

func TestGetNodesBatchIsOneRead(t *testing.T) {
	ctx := context.Background()
	writer, reader, counter := countedGraph(t)
	for _, id := range []string{"a", "b", "c"} {
		n := node(id, "person")
		n.Properties = map[string]any{"name": "name of " + id}
		if err := writer.UpsertNode(ctx, n); err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
	}

	ids := []string{"c", "missing", "a"}
	got, err := reader.GetNodesBatch(ctx, ids)
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	if counter.reads != 1 {
		t.Fatalf("batch took %d reads, want 1", counter.reads)
	}

	// Rows identical to the per-id loop, in caller order, missing id skipped.
	var want []*Node
	for _, id := range ids {
		n, err := writer.GetNode(ctx, id)
		if errors.Is(err, ErrNodeNotFound) {
			continue
		}
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		want = append(want, n)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("batch rows differ from the per-id loop:\n got %+v\nwant %+v", got, want)
	}
	if len(got) != 2 || got[0].ID != "c" || got[1].ID != "a" {
		t.Fatalf("caller order not preserved: %+v", got)
	}
	if got[0].Properties["name"] != "name of c" {
		t.Fatalf("properties lost: %+v", got[0].Properties)
	}
}

func TestGetEdgesBatchIsOneRead(t *testing.T) {
	ctx := context.Background()
	writer, reader, counter := countedGraph(t)
	for _, id := range []string{"a", "b", "c"} {
		if err := writer.UpsertNode(ctx, node(id, "person")); err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
	}
	for _, id := range []string{"e2", "e1"} {
		e := edge(id, "a", "b", "knows")
		e.Properties = map[string]any{"weight": "of " + id}
		if err := writer.UpsertEdge(ctx, e); err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
	}

	got, err := reader.GetEdgesBatch(ctx, []string{"e2", "missing", "e1"})
	if err != nil {
		t.Fatalf("batch: %v", err)
	}
	if counter.reads != 1 {
		t.Fatalf("batch took %d reads, want 1", counter.reads)
	}
	if len(got) != 2 || got[0].ID != "e1" || got[1].ID != "e2" {
		t.Fatalf("edge batch order: %+v", got)
	}
	if got[0].Properties["weight"] != "of e1" {
		t.Fatalf("properties lost: %+v", got[0].Properties)
	}
}

func TestBatchEmptyIsNil(t *testing.T) {
	ctx := context.Background()
	writer, reader, counter := countedGraph(t)
	if err := writer.UpsertNode(ctx, node("a", "person")); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	nodes, err := reader.GetNodesBatch(ctx, nil)
	if err != nil || nodes != nil {
		t.Fatalf("empty node batch = %v, %v; want nil, nil", nodes, err)
	}
	edges, err := reader.GetEdgesBatch(ctx, nil)
	if err != nil || edges != nil {
		t.Fatalf("empty edge batch = %v, %v; want nil, nil", edges, err)
	}
	if counter.reads != 0 {
		t.Fatalf("empty batch took %d reads, want 0", counter.reads)
	}
}

func TestBatchHonoursCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	writer, reader, _ := countedGraph(t)
	if err := writer.UpsertNode(context.Background(), node("a", "person")); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if _, err := reader.GetNodesBatch(ctx, []string{"a", "b"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled node batch error = %v, want context.Canceled", err)
	}
	if _, err := reader.GetEdgesBatch(ctx, []string{"e"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled edge batch error = %v, want context.Canceled", err)
	}
}
