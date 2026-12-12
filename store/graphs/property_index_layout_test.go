package graphs

import (
	"context"
	"encoding/binary"
	"testing"

	bolt "go.etcd.io/bbolt"
)

// TestPropertyIndexLayoutChangeRebuilds pins the migration path for the index
// entries themselves. The records are the source of truth; an index written
// under another entry layout is unreadable, so it must report itself unbuilt and
// be rebuilt from the records by the next declaration — never answer from a
// layout it does not understand.
func TestPropertyIndexLayoutChangeRebuilds(t *testing.T) {
	ctx := context.Background()
	store, _ := newTestStore(t)
	g, err := store.Open("layout")
	if err != nil {
		t.Fatalf("open graph: %v", err)
	}
	for _, n := range []*Node{
		{ID: "a", Type: "person", Properties: map[string]any{"city": "berlin"}},
		{ID: "b", Type: "person", Properties: map[string]any{"city": "paris"}},
	} {
		if err := g.UpsertNode(ctx, n); err != nil {
			t.Fatalf("upsert %s: %v", n.ID, err)
		}
	}
	if err := g.CreatePropertyIndex(ctx, PropertyIndex{Key: "city", Kind: IndexNode}); err != nil {
		t.Fatalf("create index: %v", err)
	}
	found, err := g.FindNodesByProperty(ctx, "city", "berlin", FindOptions{})
	if err != nil || len(found) != 1 || found[0].ID != "a" {
		t.Fatalf("indexed lookup = %v, err %v; want a", ids(found), err)
	}

	// Simulate an index written before the layout marker: the declaration is
	// there, the entries are from a layout this build cannot read.
	gs := g.storage.(*graphStorage)
	if err := store.update(ctx, func(tx *bolt.Tx) error {
		b, err := gs.buckets(tx, false)
		if err != nil {
			return err
		}
		var old [8]byte
		binary.BigEndian.PutUint64(old[:], 1)
		return b.propIndexes.Put([]byte(propIndexFormatKey), old[:])
	}); err != nil {
		t.Fatalf("write old layout marker: %v", err)
	}

	has, err := gs.HasPropertyIndex(ctx, IndexNode, "city")
	if err != nil {
		t.Fatalf("has index: %v", err)
	}
	if has {
		t.Fatal("an index under another layout must report unbuilt")
	}

	// Declaring it again clears the foreign entries and backfills this layout.
	if err := g.CreatePropertyIndex(ctx, PropertyIndex{Key: "city", Kind: IndexNode}); err != nil {
		t.Fatalf("recreate index: %v", err)
	}
	found, err = g.FindNodesByProperty(ctx, "city", "berlin", FindOptions{})
	if err != nil || len(found) != 1 || found[0].ID != "a" {
		t.Fatalf("rebuilt lookup = %v, err %v; want a", ids(found), err)
	}
}

// ids renders node ids for a failure message.
func ids(nodes []*Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.ID)
	}
	return out
}
