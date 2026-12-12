package graphs

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// starGraph writes one hub with outCount outgoing edges and inCount incoming
// ones, through the writer graph, and returns a counted reader over the same
// storage.
func starGraph(t *testing.T, outCount, inCount int) (*Graph, *Graph, *countingStorage, *clock) {
	t.Helper()
	writer, c := newTestGraph(t)
	ctx := context.Background()
	if err := writer.UpsertNode(ctx, node("hub", "person")); err != nil {
		t.Fatalf("hub: %v", err)
	}
	for i := 0; i < outCount; i++ {
		id := fmt.Sprintf("o%02d", i)
		if err := writer.UpsertNode(ctx, node(id, "person")); err != nil {
			t.Fatalf("node %s: %v", id, err)
		}
		if err := writer.UpsertEdge(ctx, edge(fmt.Sprintf("out-%02d", i), "hub", id, "knows")); err != nil {
			t.Fatalf("edge %s: %v", id, err)
		}
	}
	for i := 0; i < inCount; i++ {
		id := fmt.Sprintf("i%02d", i)
		if err := writer.UpsertNode(ctx, node(id, "person")); err != nil {
			t.Fatalf("node %s: %v", id, err)
		}
		if err := writer.UpsertEdge(ctx, edge(fmt.Sprintf("in-%02d", i), id, "hub", "knows")); err != nil {
			t.Fatalf("edge %s: %v", id, err)
		}
	}
	counter := &countingStorage{Storage: writer.Storage()}
	return writer, NewStorage(counter), counter, c
}

func TestGetEdgesLimitMatchesTheHead(t *testing.T) {
	ctx := context.Background()
	wantAll := map[string]int{"out": 12, "in": 5, "both": 17}
	for _, direction := range []string{"out", "in", "both"} {
		writer, reader, _, _ := starGraph(t, 12, 5)
		all, err := writer.GetEdges(ctx, "hub", direction)
		if err != nil {
			t.Fatalf("%s all: %v", direction, err)
		}
		if len(all) != wantAll[direction] {
			t.Fatalf("%s all = %d edges, want %d", direction, len(all), wantAll[direction])
		}
		for _, limit := range []int{1, 10, len(all)} {
			got, err := reader.GetEdgesLimit(ctx, "hub", direction, limit)
			if err != nil {
				t.Fatalf("%s limit %d: %v", direction, limit, err)
			}
			want := all
			if len(want) > limit {
				want = want[:limit]
			}
			if len(got) != len(want) {
				t.Fatalf("%s limit %d: %d edges, want %d", direction, limit, len(got), len(want))
			}
			for i := range want {
				if got[i].ID != want[i].ID {
					t.Fatalf("%s limit %d: edge %d = %q, want %q", direction, limit, i, got[i].ID, want[i].ID)
				}
			}
		}
		unnbounded, err := reader.GetEdgesLimit(ctx, "hub", direction, 0)
		if err != nil {
			t.Fatalf("%s zero limit: %v", direction, err)
		}
		if len(unnbounded) != wantAll[direction] {
			t.Fatalf("%s zero limit returned %d edges, want %d", direction, len(unnbounded), wantAll[direction])
		}
	}
}

func TestGetEdgesLimitDecodesOnlyThePage(t *testing.T) {
	ctx := context.Background()
	_, reader, counter, _ := starGraph(t, 40, 5)
	if _, err := reader.GetEdgesLimit(ctx, "hub", "out", 3); err != nil {
		t.Fatalf("limit: %v", err)
	}
	if counter.edgeDecodes != 3 {
		t.Fatalf("decoded %d edge records, want 3", counter.edgeDecodes)
	}
}

func TestGetEdgesLimitFallsBackOnAStaleEntry(t *testing.T) {
	ctx := context.Background()
	writerGraph, reader, _, _ := starGraph(t, 12, 0)
	// An index entry naming an edge the records do not hold: the page must
	// answer from the records, not error and not drop the edge.
	err := writerGraph.write(ctx, func(w Writer) error {
		return w.(*writer).b.edgeFrom.Put(edgeEndpointKey("hub", "a-ghost"), edgeIndexValue)
	})
	if err != nil {
		t.Fatalf("plant stale entry: %v", err)
	}
	all, err := writerGraph.GetEdges(ctx, "hub", "out")
	if err != nil {
		t.Fatalf("all: %v", err)
	}
	got, err := reader.GetEdgesLimit(ctx, "hub", "out", 4)
	if err != nil {
		t.Fatalf("limit: %v", err)
	}
	if len(got) != 4 || len(all) < 4 {
		t.Fatalf("stale fallback got %d edges (all %d)", len(got), len(all))
	}
	for i := range got {
		if got[i].ID != all[i].ID {
			t.Fatalf("stale fallback edge %d = %q, want %q", i, got[i].ID, all[i].ID)
		}
	}
}

func TestGetEdgesLimitAsOfAnswersFromHistory(t *testing.T) {
	ctx := context.Background()
	writer, reader, _, c := starGraph(t, 6, 0)
	at := c.Now()
	// Writes may not run under an as-of context; move the clock on, write, and
	// read back at the first edge's instant.
	c.Advance(time.Hour)
	if err := writer.UpsertEdge(context.Background(), edge("late", "hub", "o00", "knows")); err != nil {
		t.Fatalf("late edge: %v", err)
	}
	asOf := AsOf(ctx, at)
	all, err := writer.GetEdges(asOf, "hub", "out")
	if err != nil {
		t.Fatalf("all: %v", err)
	}
	got, err := reader.GetEdgesLimit(asOf, "hub", "out", 2)
	if err != nil {
		t.Fatalf("limit: %v", err)
	}
	if len(got) != 2 || len(all) < 2 {
		t.Fatalf("as-of got %d of %d", len(got), len(all))
	}
	for i := range got {
		if got[i].ID != all[i].ID {
			t.Fatalf("as-of edge %d = %q, want %q", i, got[i].ID, all[i].ID)
		}
	}
}

func TestGetEdgesLimitRefusesAnEmptyNode(t *testing.T) {
	g, _ := newTestGraph(t)
	if _, err := g.GetEdgesLimit(context.Background(), "", "out", 5); err == nil {
		t.Fatal("empty node id accepted")
	}
}
