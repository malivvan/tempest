package graphs

import (
	"context"
	"errors"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

// seedIndexEdges writes a small graph with a self-loop and a dangling direction,
// so out/in/both all have something to disagree about.
func seedIndexEdges(t *testing.T, g *Graph) context.Context {
	t.Helper()
	ctx := context.Background()
	for _, id := range []string{"a", "b", "c", "d"} {
		if err := g.UpsertNode(ctx, node(id, "city")); err != nil {
			t.Fatalf("upsert node %s: %v", id, err)
		}
	}
	for _, e := range []*Edge{
		{ID: "e1", From: "a", To: "b", Type: "road"},
		{ID: "e2", From: "b", To: "c", Type: "road"},
		{ID: "e3", From: "c", To: "a", Type: "road"},
		{ID: "e4", From: "d", To: "d", Type: "loop"},
	} {
		if err := g.UpsertEdge(ctx, e); err != nil {
			t.Fatalf("upsert edge %s: %v", e.ID, err)
		}
	}
	return ctx
}

// edgeIDSet renders ids as an ordered slice, the reader's contract.
func edgeIDs(edges []*Edge) []string {
	out := make([]string, 0, len(edges))
	for _, e := range edges {
		out = append(out, e.ID)
	}
	return out
}

func sameIDs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func recordIDs(recs []*EdgeRecord) []string {
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.ID)
	}
	return out
}

// TestEdgeEndpointIndexMatchesScan is the parity contract: the indexed adjacency
// answers exactly what the full scan answered, for every node and direction.
func TestEdgeEndpointIndexMatchesScan(t *testing.T) {
	g, _ := newTestGraph(t)
	ctx := seedIndexEdges(t, g)

	gs, ok := g.storage.(*graphStorage)
	if !ok {
		t.Fatalf("storage is %T, want *graphStorage", g.storage)
	}
	if err := gs.store.view(ctx, func(tx *bolt.Tx) error {
		b, err := gs.buckets(tx, false)
		if err != nil {
			return err
		}
		if !edgeIndexReady(b) {
			t.Error("the index was not built by the writes")
		}
		r := &reader{store: gs.store, b: b, ctx: ctx}
		for _, nodeID := range []string{"a", "b", "c", "d", "missing"} {
			indexed, err := r.EdgesTouching(ctx, nodeID)
			if err != nil {
				t.Fatalf("indexed adjacency for %s: %v", nodeID, err)
			}
			scanned, err := r.edgesTouchingScan(nodeID)
			if err != nil {
				t.Fatalf("scanned adjacency for %s: %v", nodeID, err)
			}
			if got, want := recordIDs(indexed), recordIDs(scanned); !sameIDs(got, want) {
				t.Errorf("%s: indexed = %v, scan = %v", nodeID, got, want)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("view: %v", err)
	}

	// Direction semantics on top of the parity above.
	cases := []struct {
		nodeID, direction string
		want              []string
	}{
		{"a", "out", []string{"e1"}},
		{"a", "in", []string{"e3"}},
		{"a", "both", []string{"e1", "e3"}},
		{"d", "both", []string{"e4"}}, // a self-loop is one edge, not two
		{"d", "out", []string{"e4"}},
		{"b", "in", []string{"e1"}},
		{"missing", "both", nil},
	}
	for _, tc := range cases {
		edges, err := g.GetEdges(ctx, tc.nodeID, tc.direction)
		if err != nil {
			t.Fatalf("GetEdges(%s,%s): %v", tc.nodeID, tc.direction, err)
		}
		if got := edgeIDs(edges); !sameIDs(got, tc.want) {
			t.Errorf("GetEdges(%s,%s) = %v, want %v", tc.nodeID, tc.direction, got, tc.want)
		}
	}
}

// TestEdgeEndpointIndexMaintainedUnderMutation: upsert, an endpoint move, an
// edge delete and a node delete all leave the index agreeing with the records.
func TestEdgeEndpointIndexMaintainedUnderMutation(t *testing.T) {
	g, _ := newTestGraph(t)
	ctx := seedIndexEdges(t, g)

	both := func(nodeID string) []string {
		edges, err := g.GetEdges(ctx, nodeID, "both")
		if err != nil {
			t.Fatalf("GetEdges(%s): %v", nodeID, err)
		}
		return edgeIDs(edges)
	}

	// An endpoint move: e1 was a->b, now a->d.
	if err := g.UpsertEdge(ctx, &Edge{ID: "e1", From: "a", To: "d", Type: "road"}); err != nil {
		t.Fatalf("re-upsert e1: %v", err)
	}
	if got := both("b"); sameIDs(got, []string{"e1", "e2"}) {
		t.Errorf("b still lists the moved edge: %v", got)
	}
	if got := both("d"); !sameIDs(got, []string{"e1", "e4"}) {
		t.Errorf("d = %v, want e1 and e4", got)
	}

	// Deleting the edge removes both endpoints' entries.
	if err := g.DeleteEdge(ctx, "e1"); err != nil {
		t.Fatalf("delete e1: %v", err)
	}
	for _, nodeID := range []string{"a", "d"} {
		for _, id := range both(nodeID) {
			if id == "e1" {
				t.Errorf("%s still lists the deleted edge", nodeID)
			}
		}
	}

	// Deleting a node retracts its edges and the index follows.
	if err := g.DeleteNode(ctx, "b"); err != nil {
		t.Fatalf("delete node b: %v", err)
	}
	edges, err := g.GetEdges(ctx, "c", "both")
	if err != nil {
		t.Fatalf("GetEdges(c): %v", err)
	}
	for _, id := range edgeIDs(edges) {
		if id == "e2" {
			t.Error("c still lists the edge of a deleted node")
		}
	}
}

// TestEdgeEndpointIndexBackfillsOnReopen proves an existing graph without the
// index still reads correctly and is repaired on the next write, without a
// migration.
func TestEdgeEndpointIndexBackfillsOnReopen(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	g, err := store.Open("test")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	seedIndexEdges(t, g)

	// Simulate a file written before the index existed: drop the buckets and the
	// marker.
	if err := store.update(ctx, func(tx *bolt.Tx) error {
		root := store.rootBucket(tx)
		gb := root.Bucket([]byte("test"))
		if gb == nil {
			t.Fatal("graph bucket missing")
		}
		for _, name := range []string{edgeFromBucket, edgeToBucket} {
			if err := gb.DeleteBucket([]byte(name)); err != nil {
				return err
			}
		}
		schema := gb.Bucket([]byte(schemaBucket))
		return schema.Delete([]byte(edgeIndexMarkerKey))
	}); err != nil {
		t.Fatalf("strip index: %v", err)
	}

	// A read before any write falls back to the scan and still answers.
	edges, err := g.GetEdges(ctx, "a", "both")
	if err != nil {
		t.Fatalf("GetEdges before backfill: %v", err)
	}
	if got := edgeIDs(edges); !sameIDs(got, []string{"e1", "e3"}) {
		t.Fatalf("pre-backfill adjacency = %v, want e1 and e3", got)
	}

	// The next write rebuilds the index once, behind the marker.
	if err := g.UpsertNode(ctx, node("e", "city")); err != nil {
		t.Fatalf("write after strip: %v", err)
	}
	gs := g.storage.(*graphStorage)
	if err := gs.store.view(ctx, func(tx *bolt.Tx) error {
		b, err := gs.buckets(tx, false)
		if err != nil {
			return err
		}
		if !edgeIndexReady(b) {
			t.Error("the backfill did not record its marker")
		}
		r := &reader{store: gs.store, b: b, ctx: ctx}
		indexed, err := r.EdgesTouching(ctx, "a")
		if err != nil {
			return err
		}
		if got := recordIDs(indexed); !sameIDs(got, []string{"e1", "e3"}) {
			t.Errorf("post-backfill index = %v, want e1 and e3", got)
		}
		return nil
	}); err != nil {
		t.Fatalf("view after backfill: %v", err)
	}
}

// TestEdgeEndpointIndexAsOfStillScans: the historical read keeps its own path
// and still answers what was in force then, not what the live index holds.
func TestEdgeEndpointIndexAsOfStillScans(t *testing.T) {
	g, c := newTestGraph(t)
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		if err := g.UpsertNode(ctx, node(id, "city")); err != nil {
			t.Fatalf("node %s: %v", id, err)
		}
	}
	writtenAt := c.Now()
	if err := g.UpsertEdge(ctx, &Edge{ID: "e1", From: "a", To: "b", Type: "road"}); err != nil {
		t.Fatalf("edge: %v", err)
	}
	c.Advance(time.Hour)
	if err := g.DeleteEdge(ctx, "e1"); err != nil {
		t.Fatalf("delete: %v", err)
	}

	live, err := g.GetEdges(ctx, "a", "both")
	if err != nil {
		t.Fatalf("live: %v", err)
	}
	if len(live) != 0 {
		t.Errorf("live adjacency = %d edges, want none", len(live))
	}
	past, err := g.GetEdges(AsOf(ctx, writtenAt.Add(time.Minute)), "a", "both")
	if err != nil {
		t.Fatalf("as-of: %v", err)
	}
	if got := edgeIDs(past); !sameIDs(got, []string{"e1"}) {
		t.Errorf("as-of adjacency = %v, want e1", got)
	}
}

// TestListRespondsToCancellation pins PERF F4: a cancelled walk stops on the
// first record instead of draining the table.
func TestListRespondsToCancellation(t *testing.T) {
	g, _ := newTestGraph(t)
	ctx := seedIndexEdges(t, g)

	gs := g.storage.(*graphStorage)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan error, 1)
	go func() {
		done <- gs.store.view(ctx, func(tx *bolt.Tx) error {
			b, err := gs.buckets(tx, false)
			if err != nil {
				return err
			}
			// The walk's own context is the cancelled one: view already passed,
			// so what is measured here is the per-record check.
			r := &reader{store: gs.store, b: b, ctx: cancelled}
			_, err = r.EdgesTouching(context.Background(), "a")
			return err
		})
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a cancelled walk returned no error")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("walk error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled walk did not return promptly")
	}
}
