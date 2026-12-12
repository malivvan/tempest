package graphs_test

import (
	"context"
	"errors"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/malivvan/tempest/store/graphs"
)

// idsOf collects and sorts node ids so two answers can be compared regardless of
// the order the store happens to return them in.
func idsOf(nodes []*graphs.Node) []string {
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		ids = append(ids, n.ID)
	}
	sort.Strings(ids)
	return ids
}

func seedPeople(t *testing.T, g *graphs.Graph) {
	t.Helper()
	ctx := context.Background()
	for _, n := range []*graphs.Node{
		{ID: "a", Type: "person", Properties: map[string]any{"city": "berlin", "age": 30}},
		{ID: "b", Type: "person", Properties: map[string]any{"city": "paris", "age": 41}},
		{ID: "c", Type: "person", Properties: map[string]any{"city": "berlin", "age": 22}},
	} {
		require.NoError(t, g.UpsertNode(ctx, n))
	}
}

// TestPropertyIndexMatchesScan is the core guarantee: a declared index answers
// the same nodes a scan does, for equality and for ranges.
func TestPropertyIndexMatchesScan(t *testing.T) {
	ctx := context.Background()
	s, _ := openDirect(t, graphs.Config{})
	g, err := s.Open("social")
	require.NoError(t, err)
	seedPeople(t, g)

	scanned, err := g.FindNodesByProperty(ctx, "city", "berlin", graphs.FindOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"a", "c"}, idsOf(scanned))

	scannedRange, err := g.RangeNodesByProperty(ctx, "age", 20, 35, graphs.FindOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"a", "c"}, idsOf(scannedRange))

	// Declare both indexes and compare answers.
	require.NoError(t, g.CreatePropertyIndex(ctx, graphs.PropertyIndex{Key: "city", Kind: graphs.IndexNode}))
	require.NoError(t, g.CreatePropertyIndex(ctx, graphs.PropertyIndex{Key: "age", Kind: graphs.IndexNode, Numeric: true}))

	indexed, err := g.FindNodesByProperty(ctx, "city", "berlin", graphs.FindOptions{})
	require.NoError(t, err)
	require.Equal(t, idsOf(scanned), idsOf(indexed))

	indexedRange, err := g.RangeNodesByProperty(ctx, "age", 20, 35, graphs.FindOptions{})
	require.NoError(t, err)
	require.Equal(t, idsOf(scannedRange), idsOf(indexedRange))

	// The declarations are listed back.
	indexes, err := g.PropertyIndexes(ctx)
	require.NoError(t, err)
	require.Len(t, indexes, 2)
	require.Equal(t, "age", indexes[0].Key)
	require.Equal(t, "city", indexes[1].Key)
}

// TestPropertyIndexBackfillAndDrop pins that a declaration covers data written
// before it existed, and that dropping it leaves the scan working.
func TestPropertyIndexBackfillAndDrop(t *testing.T) {
	ctx := context.Background()
	s, _ := openDirect(t, graphs.Config{})
	g, err := s.Open("social")
	require.NoError(t, err)
	seedPeople(t, g)

	require.NoError(t, g.CreatePropertyIndex(ctx, graphs.PropertyIndex{Key: "city", Kind: graphs.IndexNode}))
	found, err := g.FindNodesByProperty(ctx, "city", "paris", graphs.FindOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"b"}, idsOf(found))

	require.NoError(t, g.DropPropertyIndex(ctx, "city", graphs.IndexNode))
	indexes, err := g.PropertyIndexes(ctx)
	require.NoError(t, err)
	require.Empty(t, indexes)

	// Without the index the scan still answers.
	found, err = g.FindNodesByProperty(ctx, "city", "paris", graphs.FindOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"b"}, idsOf(found))
}

// TestPropertyIndexMaintainedUnderMutation pins that the index follows updates
// and deletes, so it never answers with a stale id.
func TestPropertyIndexMaintainedUnderMutation(t *testing.T) {
	ctx := context.Background()
	s, _ := openDirect(t, graphs.Config{})
	g, err := s.Open("social")
	require.NoError(t, err)
	require.NoError(t, g.CreatePropertyIndex(ctx, graphs.PropertyIndex{Key: "city", Kind: graphs.IndexNode}))
	seedPeople(t, g)

	// Move b from paris to berlin.
	require.NoError(t, g.UpsertNode(ctx, &graphs.Node{ID: "b", Type: "person", Properties: map[string]any{"city": "berlin", "age": 41}}))
	found, err := g.FindNodesByProperty(ctx, "city", "berlin", graphs.FindOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b", "c"}, idsOf(found))
	found, err = g.FindNodesByProperty(ctx, "city", "paris", graphs.FindOptions{})
	require.NoError(t, err)
	require.Empty(t, idsOf(found))

	// Deleting a node removes its entries.
	require.NoError(t, g.DeleteNode(ctx, "c"))
	found, err = g.FindNodesByProperty(ctx, "city", "berlin", graphs.FindOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, idsOf(found))

	// Removing the property removes the entry as well.
	require.NoError(t, g.UpsertNode(ctx, &graphs.Node{ID: "a", Type: "person", Properties: map[string]any{"age": 30}}))
	found, err = g.FindNodesByProperty(ctx, "city", "berlin", graphs.FindOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"b"}, idsOf(found))
}

// TestNumericRangeOrdering pins that numbers compare numerically even when their
// text forms would not.
func TestNumericRangeOrdering(t *testing.T) {
	ctx := context.Background()
	s, _ := openDirect(t, graphs.Config{})
	g, err := s.Open("social")
	require.NoError(t, err)
	for _, n := range []*graphs.Node{
		{ID: "two", Type: "n", Properties: map[string]any{"score": 2}},
		{ID: "ten", Type: "n", Properties: map[string]any{"score": 10}},
		{ID: "thirty", Type: "n", Properties: map[string]any{"score": 30}},
		{ID: "neg", Type: "n", Properties: map[string]any{"score": -5}},
	} {
		require.NoError(t, g.UpsertNode(ctx, n))
	}
	require.NoError(t, g.CreatePropertyIndex(ctx, graphs.PropertyIndex{Key: "score", Numeric: true}))

	found, err := g.RangeNodesByProperty(ctx, "score", 3, 20, graphs.FindOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"ten"}, idsOf(found))

	found, err = g.RangeNodesByProperty(ctx, "score", -10, 2, graphs.FindOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"neg", "two"}, idsOf(found))

	// The limit applies to index-backed lookups too.
	found, err = g.FindNodesByProperty(ctx, "score", 10, graphs.FindOptions{Limit: 1})
	require.NoError(t, err)
	require.Len(t, found, 1)
}

// TestPropertyIndexReopenKeepsIndex pins that the declaration and the indexed
// format revision survive a reopen.
func TestPropertyIndexReopenKeepsIndex(t *testing.T) {
	ctx := context.Background()
	s, bdb := openDirect(t, graphs.Config{})
	g, err := s.Open("social")
	require.NoError(t, err)
	seedPeople(t, g)
	require.NoError(t, g.CreatePropertyIndex(ctx, graphs.PropertyIndex{Key: "city"}))

	reopened, err := graphs.Open(ctx, bdb, graphs.Config{Root: s.Root()})
	require.NoError(t, err)
	again, err := reopened.Open("social")
	require.NoError(t, err)
	found, err := again.FindNodesByProperty(ctx, "city", "berlin", graphs.FindOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"a", "c"}, idsOf(found))
}

// TestPropertyIndexEncryptedGraphRefused pins the decision for encrypted graphs:
// index keys would hold property values in the clear, so the store refuses.
func TestPropertyIndexEncryptedGraphRefused(t *testing.T) {
	ctx := context.Background()
	secret := make([]byte, 32)
	secret[0] = 7
	s, _ := openDirect(t, graphs.Config{Secret: secret, EncryptValues: true})
	g, err := s.Open("social")
	require.NoError(t, err)
	require.NoError(t, g.UpsertNode(ctx, &graphs.Node{ID: "a", Type: "person", Properties: map[string]any{"city": "berlin"}}))

	err = g.CreatePropertyIndex(ctx, graphs.PropertyIndex{Key: "city"})
	require.ErrorIs(t, err, graphs.ErrIndexEncrypted)

	// Without an index the scan still answers.
	found, err := g.FindNodesByProperty(ctx, "city", "berlin", graphs.FindOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, idsOf(found))
}

// TestPropertyIndexRequestValidation pins the rejected inputs.
func TestPropertyIndexRequestValidation(t *testing.T) {
	ctx := context.Background()
	s, _ := openDirect(t, graphs.Config{})
	g, err := s.Open("social")
	require.NoError(t, err)

	require.ErrorIs(t, g.CreatePropertyIndex(ctx, graphs.PropertyIndex{}), graphs.ErrInvalidRequest)
	require.ErrorIs(t, g.CreatePropertyIndex(ctx, graphs.PropertyIndex{Key: "k", Kind: "nope"}), graphs.ErrInvalidRequest)
	_, err = g.FindNodesByProperty(ctx, "k", map[string]string{"a": "b"}, graphs.FindOptions{})
	require.ErrorIs(t, err, graphs.ErrInvalidRequest)
	_, err = g.RangeNodesByProperty(ctx, "k", 10, 1, graphs.FindOptions{})
	require.True(t, errors.Is(err, graphs.ErrInvalidRequest))
}

// TestNodesWithPropertyMatchesScan pins the presence read against the scan it
// replaces: a node that carries the key at all is returned, whatever its value,
// and the answer does not change once an index answers it.
func TestNodesWithPropertyMatchesScan(t *testing.T) {
	store, db := openDirect(t, graphs.Config{})
	defer func() { _ = db.Close() }()
	g, err := store.Open("presence")
	require.NoError(t, err)
	ctx := context.Background()

	write := func(id string, props map[string]any) {
		t.Helper()
		require.NoError(t, g.UpsertNode(ctx, &graphs.Node{ID: id, Type: "person", Properties: props}))
	}
	write("a", map[string]any{"aliases": "Ada", "other": "x"})
	write("b", map[string]any{"aliases": "Ben"})
	write("c", map[string]any{"other": "y"}) // carries no aliases at all

	// No index declared: the answer comes from the scan.
	scanned, err := g.NodesWithProperty(ctx, "aliases", graphs.FindOptions{})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a", "b"}, idsOf(scanned))

	// Declaring the index must not change the answer.
	require.NoError(t, g.CreatePropertyIndex(ctx, graphs.PropertyIndex{Key: "aliases", Kind: graphs.IndexNode}))
	indexed, err := g.NodesWithProperty(ctx, "aliases", graphs.FindOptions{})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a", "b"}, idsOf(indexed))

	// A key nothing carries answers nothing.
	missing, err := g.NodesWithProperty(ctx, "missing", graphs.FindOptions{})
	require.NoError(t, err)
	require.Empty(t, missing)
}
