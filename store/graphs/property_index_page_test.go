package graphs

import (
	"context"
	"fmt"
	"reflect"
	"testing"
)

// pageGraph writes count nodes and count-1 edges whose "at" property is
// t00..tNN, in the same order as their ids, so the index's value order and the
// records' id order agree (the scan fallback walks records in id order).
func pageGraph(t *testing.T, count int) (*Graph, *Graph, *countingStorage) {
	t.Helper()
	writer, _ := newTestGraph(t)
	counter := &countingStorage{Storage: writer.Storage()}
	reader := NewStorage(counter)
	ctx := context.Background()
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("n%02d", i)
		n := node(id, "item")
		n.Properties = map[string]any{"at": fmt.Sprintf("t%02d", i)}
		if err := writer.UpsertNode(ctx, n); err != nil {
			t.Fatalf("node %s: %v", id, err)
		}
		if i > 0 {
			e := edge(fmt.Sprintf("e%02d", i), fmt.Sprintf("n%02d", i-1), id, "next")
			e.Properties = map[string]any{"at": fmt.Sprintf("t%02d", i)}
			if err := writer.UpsertEdge(ctx, e); err != nil {
				t.Fatalf("edge %s: %v", id, err)
			}
		}
	}
	return writer, reader, counter
}

func pageNodeIDs(nodes []*Node) []string {
	out := make([]string, len(nodes))
	for i, n := range nodes {
		out[i] = n.ID
	}
	return out
}

func pageEdgeIDs(edges []*Edge) []string {
	out := make([]string, len(edges))
	for i, e := range edges {
		out[i] = e.ID
	}
	return out
}

var pageQueries = []FindOptions{
	{},
	{Limit: 5},
	{Skip: 3, Limit: 4},
	{Reverse: true},
	{Reverse: true, Limit: 5},
	{Reverse: true, Skip: 5, Limit: 5},
	{Limit: 100},
}

func TestNodePropertyPagesAgreeWithTheScanAndTheIndex(t *testing.T) {
	ctx := context.Background()
	writer, reader, _ := pageGraph(t, 20)

	scan := make([][]string, len(pageQueries))
	for i, opts := range pageQueries {
		nodes, err := reader.RangeNodesByProperty(ctx, "at", "", "zzz", opts)
		if err != nil {
			t.Fatalf("scan %+v: %v", opts, err)
		}
		scan[i] = pageNodeIDs(nodes)
	}

	if err := writer.CreatePropertyIndex(ctx, PropertyIndex{Key: "at"}); err != nil {
		t.Fatalf("create index: %v", err)
	}
	indexed := make([][]string, len(pageQueries))
	for i, opts := range pageQueries {
		nodes, err := reader.RangeNodesByProperty(ctx, "at", "", "zzz", opts)
		if err != nil {
			t.Fatalf("indexed %+v: %v", opts, err)
		}
		indexed[i] = pageNodeIDs(nodes)
		if !reflect.DeepEqual(scan[i], indexed[i]) {
			t.Fatalf("%+v: indexed %v, scan %v", opts, indexed[i], scan[i])
		}
	}

	// The reverse family is the ascending family walked from the end.
	ascending := scan[0]
	tailOf := func(skip, limit int) []string {
		from := len(ascending) - skip
		to := from - limit
		out := make([]string, 0, limit)
		for i := from - 1; i >= to; i-- {
			out = append(out, ascending[i])
		}
		return out
	}
	if got, want := indexed[3], tailOf(0, len(ascending)); !reflect.DeepEqual(got, want) {
		t.Fatalf("reverse all = %v, want %v", got, want)
	}
	if got, want := indexed[4], tailOf(0, 5); !reflect.DeepEqual(got, want) {
		t.Fatalf("reverse limit 5 = %v, want %v", got, want)
	}
	if got, want := indexed[5], tailOf(5, 5); !reflect.DeepEqual(got, want) {
		t.Fatalf("reverse skip 5 limit 5 = %v, want %v", got, want)
	}
}

func TestEdgePropertyPagesAgreeWithTheScanAndTheIndex(t *testing.T) {
	ctx := context.Background()
	writer, reader, _ := pageGraph(t, 20)

	scan, err := reader.RangeEdgesByProperty(ctx, "at", "", "zzz", FindOptions{Reverse: true, Limit: 4})
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if err := writer.CreatePropertyIndex(ctx, PropertyIndex{Key: "at", Kind: IndexEdge}); err != nil {
		t.Fatalf("create index: %v", err)
	}
	indexed, err := reader.RangeEdgesByProperty(ctx, "at", "", "zzz", FindOptions{Reverse: true, Limit: 4})
	if err != nil {
		t.Fatalf("indexed: %v", err)
	}
	if !reflect.DeepEqual(pageEdgeIDs(scan), pageEdgeIDs(indexed)) {
		t.Fatalf("edge page: indexed %v, scan %v", pageEdgeIDs(indexed), pageEdgeIDs(scan))
	}
	if got := pageEdgeIDs(indexed); len(got) != 4 || got[0] != "e19" || got[3] != "e16" {
		t.Fatalf("edge reverse page = %v", got)
	}
}

func TestReversePageDecodesThePageNotTheRange(t *testing.T) {
	ctx := context.Background()
	writer, reader, counter := pageGraph(t, 20)
	if err := writer.CreatePropertyIndex(ctx, PropertyIndex{Key: "at"}); err != nil {
		t.Fatalf("create index: %v", err)
	}
	counter.nodeDecodes = 0
	nodes, err := reader.RangeNodesByProperty(ctx, "at", "", "zzz", FindOptions{Reverse: true, Limit: 4})
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	if len(nodes) != 4 {
		t.Fatalf("page = %d nodes, want 4", len(nodes))
	}
	if counter.nodeDecodes != 4 {
		t.Fatalf("decoded %d node records, want 4", counter.nodeDecodes)
	}
}

func TestPresenceReadIgnoresReverseAndSkip(t *testing.T) {
	ctx := context.Background()
	writer, reader, _ := pageGraph(t, 20)
	if err := writer.CreatePropertyIndex(ctx, PropertyIndex{Key: "at"}); err != nil {
		t.Fatalf("create index: %v", err)
	}
	plain, err := reader.NodesWithProperty(ctx, "at", FindOptions{Limit: 4})
	if err != nil {
		t.Fatalf("presence: %v", err)
	}
	paged, err := reader.NodesWithProperty(ctx, "at", FindOptions{Limit: 4, Skip: 2, Reverse: true})
	if err != nil {
		t.Fatalf("presence paged: %v", err)
	}
	if !reflect.DeepEqual(pageNodeIDs(plain), pageNodeIDs(paged)) {
		t.Fatalf("presence honoured Skip/Reverse: %v vs %v", pageNodeIDs(paged), pageNodeIDs(plain))
	}
}
