package graphs

// The edge endpoint index (PERF F1).
//
// Every adjacency read used to decode every live edge to find the few touching
// one node, so `graph_neighbors`, `decision_chain`, graph-arm recall and PPR all
// paid O(E) per visited node — an m-node walk was O(m·E). The index turns that
// into one prefix scan per direction.
//
// It is derived data: the edge records stay the source of truth, and a graph
// whose index is missing or disagrees is repaired by the marker-gated rebuild
// below. The index is live-only, because the `edges` bucket is live-only; the
// as-of path keeps reading `edge_versions`.

import (
	"bytes"
	"context"
	"errors"
	"sort"

	bolt "go.etcd.io/bbolt"
)

// edgeEndpointKey is the index key for one edge endpoint: the node id, a NUL
// separator, and the edge id. The NUL keeps ids that share a prefix apart, and
// the edge id last makes a prefix scan over `node\x00` yield exactly one node's
// edges.
func edgeEndpointKey(nodeID, edgeID string) []byte {
	return []byte(nodeID + "\x00" + edgeID)
}

// edgeIndexValue is the (non-nil) plaintext an index entry carries. bbolt treats
// a nil value as a nested bucket, and the read helpers skip those, so an entry
// needs a real byte.
var edgeIndexValue = []byte{1}

// sealedIndexValue seals the entry value the way every other value in the store
// is sealed: the rotation and verification passes walk every bucket and decrypt
// what they find, so an unsealed index entry reads as corruption there.
func (w *writer) sealedIndexValue() ([]byte, error) {
	return w.store.seal(edgeIndexValue)
}

// indexEdge writes one edge's two endpoint entries.
func (w *writer) indexEdge(rec *EdgeRecord) error {
	if rec == nil || w.b.edgeFrom == nil || w.b.edgeTo == nil {
		return nil
	}
	value, err := w.sealedIndexValue()
	if err != nil {
		return err
	}
	if err := w.b.edgeFrom.Put(edgeEndpointKey(rec.FromNodeID, rec.ID), value); err != nil {
		return err
	}
	return w.b.edgeTo.Put(edgeEndpointKey(rec.ToNodeID, rec.ID), value)
}

// unindexEdge removes one edge's two endpoint entries. The endpoints must be the
// record's current ones: an edit that moves an edge drops the old pair first.
func (w *writer) unindexEdge(from, to, edgeID string) error {
	if w.b.edgeFrom == nil || w.b.edgeTo == nil {
		return nil
	}
	if err := w.b.edgeFrom.Delete(edgeEndpointKey(from, edgeID)); err != nil {
		return err
	}
	return w.b.edgeTo.Delete(edgeEndpointKey(to, edgeID))
}

// existingEdge reads one live edge record, for -1 entries that must be dropped
// before a write replaces or removes them.
func (w *writer) existingEdge(id string) (*EdgeRecord, error) {
	var rec EdgeRecord
	if err := w.get(w.b.edges, id, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// edgeIndexReady reports whether the index has been built for this graph. Until
// it has, readers must scan: an old file with no index yet would otherwise
// answer "no edges".
func edgeIndexReady(b *buckets) bool {
	if b == nil || b.edgeFrom == nil || b.edgeTo == nil || b.schema == nil {
		return false
	}
	return b.schema.Get([]byte(edgeIndexMarkerKey)) != nil
}

// edgeIDsTouching lists the live edge ids incident to nodeID, through the index.
func (r *reader) edgeIDsTouching(nodeID string) ([]string, error) {
	ids := make([]string, 0, 8)
	seen := make(map[string]struct{})
	for _, side := range []string{"out", "in"} {
		sideIDs, indexed, err := r.edgeIDsTouchingSide(nodeID, side)
		if err != nil {
			return nil, err
		}
		if !indexed {
			return nil, nil
		}
		for _, id := range sideIDs {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	// A self-loop is one edge in two buckets; the set above already removed it.
	// Sorting keeps the reader's contract: edges come back in id order.
	sort.Strings(ids)
	return ids, nil
}

// edgeIDsTouchingSide lists the live edge ids on one side of nodeID, through the
// index, in id order. indexed is false when the endpoint index has not been
// built, which is the caller's signal to answer from the records instead.
// Cancellation is checked per index entry, the same cadence as every other
// record walk (PERF F4).
func (r *reader) edgeIDsTouchingSide(nodeID, side string) (ids []string, indexed bool, err error) {
	if !edgeIndexReady(r.b) {
		return nil, false, nil
	}
	bucket := r.b.edgeFrom
	if side == "in" {
		bucket = r.b.edgeTo
	}
	if bucket == nil {
		return nil, false, nil
	}
	prefix := []byte(nodeID + "\x00")
	c := bucket.Cursor()
	for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
		if err := r.ctx.Err(); err != nil {
			return nil, true, err
		}
		ids = append(ids, string(k[len(prefix):]))
	}
	sort.Strings(ids)
	return ids, true, nil
}

// errEdgeIndexAbsent says the endpoint index is not built, so a bounded
// adjacency read must answer from the records.
var errEdgeIndexAbsent = errors.New("graphs: the edge endpoint index is not built")

// adjacencyIndexer is the optional Storage capability that lists a node's
// incident edge ids without decoding the records. A bounded adjacency read
// needs it to cost the bound rather than the degree; a storage without it (or a
// graph whose index is not built) answers by reading the adjacency and
// truncating.
type adjacencyIndexer interface {
	EdgeIDsTouching(ctx context.Context, nodeID, direction string) ([]string, error)
}

// EdgeIDsTouching lists the live edge ids incident to nodeID for direction, in
// id order, without decoding an edge record. It reports errEdgeIndexAbsent when
// the endpoint index has not been built. It runs in one read transaction and
// checks the caller's context per index entry, like every other record walk.
func (g *graphStorage) EdgeIDsTouching(ctx context.Context, nodeID, direction string) ([]string, error) {
	var out []string
	seen := make(map[string]struct{})
	err := g.store.view(ctx, func(tx *bolt.Tx) error {
		b, err := g.buckets(tx, false)
		if err != nil {
			return err
		}
		r := &reader{store: g.store, b: b, ctx: ctx}
		for _, side := range edgeSides(direction) {
			ids, indexed, err := r.edgeIDsTouchingSide(nodeID, side)
			if err != nil {
				return err
			}
			if !indexed {
				return errEdgeIndexAbsent
			}
			for _, id := range ids {
				if _, dup := seen[id]; dup {
					continue
				}
				seen[id] = struct{}{}
				out = append(out, id)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// ensureEdgeEndpointIndex builds the index once, when the graph has live edges
// and no marker says it was built. The marker is binding: without it, a graph
// that is genuinely empty would re-scan on every boot forever.
func ensureEdgeEndpointIndex(ctx context.Context, store *Store, b *buckets) error {
	if b == nil || b.edgeFrom == nil || b.edgeTo == nil || b.schema == nil {
		return nil
	}
	if b.schema.Get([]byte(edgeIndexMarkerKey)) != nil {
		return nil
	}
	r := &reader{store: store, b: b, ctx: ctx}
	var edges []*EdgeRecord
	if err := r.list(b.edges, func(raw []byte) error {
		var rec EdgeRecord
		if err := r.decode(raw, &rec); err != nil {
			return err
		}
		edges = append(edges, &rec)
		return nil
	}); err != nil {
		return err
	}
	w := &writer{reader: *r}
	for _, rec := range edges {
		if err := w.indexEdge(rec); err != nil {
			return err
		}
	}
	marker, err := store.seal(edgeIndexValue)
	if err != nil {
		return err
	}
	return b.schema.Put([]byte(edgeIndexMarkerKey), marker)
}
