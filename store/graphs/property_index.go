package graphs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"
)

// Property index kinds.
const (
	// IndexNode indexes node properties.
	IndexNode = "node"
	// IndexEdge indexes edge properties.
	IndexEdge = "edge"
)

// Errors reported by the property-index layer.
var (
	// ErrIndexUnsupported reports a storage backend that cannot hold indexes.
	ErrIndexUnsupported = errors.New("graphs: this graph layout does not support property indexes")
	// ErrIndexEncrypted reports an index requested on an encrypted graph. Index
	// keys would hold property values in the clear, which the sealed records
	// deliberately hide, so the store refuses instead of leaking them.
	ErrIndexEncrypted = errors.New("graphs: property indexes are not available on an encrypted graph")
)

// PropertyIndex declares an index over one node or edge property.
//
// Kind is IndexNode or IndexEdge. Type documents the expected Go type of the
// property ("string", "number", "bool", "time"); it is advisory, because a
// scalar of another type is simply encoded with its own type tag. Numeric
// indexes the numbers of that property as one ordered domain, so a range query
// compares them numerically rather than by their encoded form.
// binco:
type PropertyIndex struct {
	Key     string `json:"key"`
	Kind    string `json:"kind"`
	Type    string `json:"type,omitempty"`
	Numeric bool   `json:"numeric,omitempty"`
}

// FindOptions narrows an index-backed lookup.
type FindOptions struct {
	// Limit is the page size; zero means no limit.
	Limit int
	// Skip drops that many matches before Limit applies. It is a page offset,
	// not a filter: the matches are the same set, positioned later.
	Skip int
	// Reverse walks the matches descending, which is how a range read answers
	// "the newest N" from an ordered index. A descending walk cannot early-stop,
	// so it reads the range's ids and decodes only the requested page. The
	// presence reads (NodesWithProperty, EdgesWithProperty) ignore Skip and
	// Reverse.
	Reverse bool
}

// normalize validates an index declaration and fills the default kind.
func (idx PropertyIndex) normalize() (PropertyIndex, error) {
	if idx.Key == "" {
		return PropertyIndex{}, fmt.Errorf("%w: a property index needs a key", ErrInvalidRequest)
	}
	switch idx.Kind {
	case "":
		idx.Kind = IndexNode
	case IndexNode, IndexEdge:
	default:
		return PropertyIndex{}, fmt.Errorf("%w: unknown index kind %q", ErrInvalidRequest, idx.Kind)
	}
	return idx, nil
}

// CreatePropertyIndex declares an index and backfills it from the live records.
// The declaration, the backfill and the format revision that records it land in
// one transaction, so a reader never sees a declared index that is not built.
//
// A storage backend that cannot hold indexes returns ErrIndexUnsupported, and an
// encrypted graph returns ErrIndexEncrypted rather than writing property values
// in the clear.
func (g *Graph) CreatePropertyIndex(ctx context.Context, idx PropertyIndex) error {
	spec, err := idx.normalize()
	if err != nil {
		return err
	}
	ix, ok := g.storage.(propertyIndexer)
	if !ok {
		return ErrIndexUnsupported
	}
	return ix.CreatePropertyIndex(ctx, spec)
}

// DropPropertyIndex removes the declaration and every entry it holds.
func (g *Graph) DropPropertyIndex(ctx context.Context, key, kind string) error {
	spec, err := PropertyIndex{Key: key, Kind: kind}.normalize()
	if err != nil {
		return err
	}
	ix, ok := g.storage.(propertyIndexer)
	if !ok {
		return ErrIndexUnsupported
	}
	return ix.DropPropertyIndex(ctx, spec.Kind, spec.Key)
}

// PropertyIndexes lists the declared indexes, node indexes first, each group
// ordered by property key.
func (g *Graph) PropertyIndexes(ctx context.Context) ([]PropertyIndex, error) {
	ix, ok := g.storage.(propertyIndexer)
	if !ok {
		return nil, ErrIndexUnsupported
	}
	return ix.PropertyIndexes(ctx)
}

// FindNodesByProperty returns the live nodes whose property equals value. A
// declared index answers the query; without one the graph falls back to a scan,
// which returns the same nodes.
func (g *Graph) FindNodesByProperty(ctx context.Context, key string, value any, opts FindOptions) ([]*Node, error) {
	encoded, ok := encodeIndexValue(value)
	if !ok {
		return nil, fmt.Errorf("%w: %T is not an indexable property value", ErrInvalidRequest, value)
	}
	if ids, indexed, err := g.indexIDs(ctx, IndexNode, key, encoded, encoded, opts); err != nil {
		return nil, err
	} else if indexed {
		return g.nodesByID(ctx, ids)
	}
	return g.scanNodesByProperty(ctx, key, encoded, encoded, opts)
}

// RangeNodesByProperty returns the live nodes whose property lies between min
// and max, both inclusive. A declared index answers the query; without one the
// graph falls back to a scan.
func (g *Graph) RangeNodesByProperty(ctx context.Context, key string, min, max any, opts FindOptions) ([]*Node, error) {
	from, ok := encodeIndexValue(min)
	if !ok {
		return nil, fmt.Errorf("%w: %T is not an indexable property value", ErrInvalidRequest, min)
	}
	to, ok := encodeIndexValue(max)
	if !ok {
		return nil, fmt.Errorf("%w: %T is not an indexable property value", ErrInvalidRequest, max)
	}
	if bytes.Compare(from, to) > 0 {
		return nil, fmt.Errorf("%w: range minimum is greater than its maximum", ErrInvalidRequest)
	}
	if ids, indexed, err := g.indexIDs(ctx, IndexNode, key, from, to, opts); err != nil {
		return nil, err
	} else if indexed {
		return g.nodesByID(ctx, ids)
	}
	return g.scanNodesByProperty(ctx, key, from, to, opts)
}

// FindEdgesByProperty returns the live edges whose property equals value. A
// declared index answers the query; without one the graph falls back to a scan,
// which returns the same edges. It is the edge half of FindNodesByProperty: a
// query that asks which edges carry a marker or a source cannot answer by
// reading every edge once the index exists.
func (g *Graph) FindEdgesByProperty(ctx context.Context, key string, value any, opts FindOptions) ([]*Edge, error) {
	encoded, ok := encodeIndexValue(value)
	if !ok {
		return nil, fmt.Errorf("%w: %T is not an indexable property value", ErrInvalidRequest, value)
	}
	if ids, indexed, err := g.indexIDs(ctx, IndexEdge, key, encoded, encoded, opts); err != nil {
		return nil, err
	} else if indexed {
		return g.edgesByID(ctx, ids)
	}
	return g.scanEdgesByProperty(ctx, key, encoded, encoded, opts)
}

// RangeEdgesByProperty returns the live edges whose property lies between min
// and max, both inclusive. A declared index answers the query; without one the
// graph falls back to a scan.
func (g *Graph) RangeEdgesByProperty(ctx context.Context, key string, min, max any, opts FindOptions) ([]*Edge, error) {
	from, ok := encodeIndexValue(min)
	if !ok {
		return nil, fmt.Errorf("%w: %T is not an indexable property value", ErrInvalidRequest, min)
	}
	to, ok := encodeIndexValue(max)
	if !ok {
		return nil, fmt.Errorf("%w: %T is not an indexable property value", ErrInvalidRequest, max)
	}
	if bytes.Compare(from, to) > 0 {
		return nil, fmt.Errorf("%w: range minimum is greater than its maximum", ErrInvalidRequest)
	}
	if ids, indexed, err := g.indexIDs(ctx, IndexEdge, key, from, to, opts); err != nil {
		return nil, err
	} else if indexed {
		return g.edgesByID(ctx, ids)
	}
	return g.scanEdgesByProperty(ctx, key, from, to, opts)
}

// presenceUpper bounds an encoded property value from above. Index values are
// short byte strings, so an empty lower bound and an all-0xff upper bound cover
// every one of them; LookupPropertyIndex compares with bytes.Compare, so nil
// bounds would exclude everything instead of matching everything.
var presenceUpper = bytes.Repeat([]byte{0xff}, 64)

// NodesWithProperty returns the live nodes that carry key at all, whatever its
// value: the presence read behind a `Has` filter, and the reason the alias lookup
// no longer has to scan the graph. A declared index answers it; without one the
// graph falls back to a scan.
func (g *Graph) NodesWithProperty(ctx context.Context, key string, opts FindOptions) ([]*Node, error) {
	if key == "" {
		return nil, fmt.Errorf("%w: a property key is required", ErrInvalidRequest)
	}
	// Presence is "carries the key at all": Skip and Reverse are not part of
	// that question, so the read honours Limit only.
	if ids, indexed, err := g.indexIDs(ctx, IndexNode, key, []byte{}, presenceUpper, FindOptions{Limit: opts.Limit}); err != nil {
		return nil, err
	} else if indexed {
		return g.nodesByID(ctx, ids)
	}
	nodes, err := g.GetAllNodes(ctx, nil)
	if err != nil {
		return nil, err
	}
	out := make([]*Node, 0, len(nodes))
	for _, n := range nodes {
		if n == nil {
			continue
		}
		if _, ok := n.Properties[key]; !ok {
			continue
		}
		out = append(out, n)
		if opts.Limit > 0 && len(out) >= opts.Limit {
			break
		}
	}
	return out, nil
}

// EdgesWithProperty mirrors NodesWithProperty over edges.
func (g *Graph) EdgesWithProperty(ctx context.Context, key string, opts FindOptions) ([]*Edge, error) {
	if key == "" {
		return nil, fmt.Errorf("%w: a property key is required", ErrInvalidRequest)
	}
	if ids, indexed, err := g.indexIDs(ctx, IndexEdge, key, []byte{}, presenceUpper, FindOptions{Limit: opts.Limit}); err != nil {
		return nil, err
	} else if indexed {
		return g.edgesByID(ctx, ids)
	}
	edges, err := g.GetAllEdges(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*Edge, 0, len(edges))
	for _, e := range edges {
		if e == nil {
			continue
		}
		if _, ok := e.Properties[key]; !ok {
			continue
		}
		out = append(out, e)
		if opts.Limit > 0 && len(out) >= opts.Limit {
			break
		}
	}
	return out, nil
}

// edgesByID loads the live edges for ids, skipping ids that are gone.
func (g *Graph) edgesByID(ctx context.Context, ids []string) ([]*Edge, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out := make([]*Edge, 0, len(ids))
	err := g.read(ctx, func(r Reader) error {
		for _, id := range ids {
			rec, err := r.Edge(ctx, id)
			if errors.Is(err, ErrRecordNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			edge, err := g.edgeFromRecord(rec)
			if err != nil {
				return err
			}
			out = append(out, edge)
		}
		return nil
	})
	return out, err
}

// propertyIndexer is the optional Storage capability that holds property
// indexes. A storage without it reports ErrIndexUnsupported.
type propertyIndexer interface {
	CreatePropertyIndex(ctx context.Context, spec PropertyIndex) error
	DropPropertyIndex(ctx context.Context, kind, key string) error
	PropertyIndexes(ctx context.Context) ([]PropertyIndex, error)
	LookupPropertyIndex(ctx context.Context, kind, key string, from, to []byte, limit int) ([]string, error)
	HasPropertyIndex(ctx context.Context, kind, key string) (bool, error)
}

// indexIDs answers a lookup through the index. indexed reports whether a
// matching declaration exists; false means the caller must scan.
func (g *Graph) indexIDs(ctx context.Context, kind, key string, from, to []byte, opts FindOptions) (ids []string, indexed bool, err error) {
	ix, ok := g.storage.(propertyIndexer)
	if !ok {
		return nil, false, nil
	}
	declared, err := ix.HasPropertyIndex(ctx, kind, key)
	if err != nil || !declared {
		return nil, false, err
	}
	// The index walks ascending. An ascending page can stop at skip+limit; a
	// descending page is the range's tail, so it must see every id first.
	limit := opts.Limit
	if opts.Reverse {
		limit = 0
	} else if limit > 0 {
		limit += opts.Skip
	}
	ids, err = ix.LookupPropertyIndex(ctx, kind, key, from, to, limit)
	if err != nil {
		return nil, true, err
	}
	return pageSlice(ids, opts), true, nil
}

// pageSlice cuts an ascending result to the page FindOptions names: Reverse
// walks it from the end, then Skip and Limit apply to that walk. The slice is
// reversed in place because every caller owns the value handed in.
func pageSlice[T any](values []T, opts FindOptions) []T {
	if opts.Reverse {
		for i, j := 0, len(values)-1; i < j; i, j = i+1, j-1 {
			values[i], values[j] = values[j], values[i]
		}
	}
	if opts.Skip > 0 {
		if opts.Skip >= len(values) {
			return nil
		}
		values = values[opts.Skip:]
	}
	if opts.Limit > 0 && len(values) > opts.Limit {
		values = values[:opts.Limit]
	}
	return values
}

// nodesByID loads the live nodes for ids, skipping ids that are gone.
func (g *Graph) nodesByID(ctx context.Context, ids []string) ([]*Node, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out := make([]*Node, 0, len(ids))
	err := g.read(ctx, func(r Reader) error {
		for _, id := range ids {
			rec, err := r.Node(ctx, id)
			if errors.Is(err, ErrRecordNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			node, err := g.nodeFromRecord(rec)
			if err != nil {
				return err
			}
			out = append(out, node)
		}
		return nil
	})
	return out, err
}

// scanNodesByProperty is the fallback that keeps the answer identical when no
// index is declared.
func (g *Graph) scanNodesByProperty(ctx context.Context, key string, from, to []byte, opts FindOptions) ([]*Node, error) {
	// An ascending scan can stop once it has skip+limit matches; a descending
	// page is the range's tail, so it must see the whole range first.
	stopAt := 0
	if !opts.Reverse && opts.Limit > 0 {
		stopAt = opts.Limit + opts.Skip
	}
	var out []*Node
	err := g.read(ctx, func(r Reader) error {
		records, err := r.Nodes(ctx)
		if err != nil {
			return err
		}
		for _, rec := range records {
			if stopAt > 0 && len(out) >= stopAt {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			props, err := g.values.Decode(rec.Properties)
			if err != nil {
				return err
			}
			value, ok := props[key]
			if !ok {
				continue
			}
			encoded, ok := encodeIndexValue(value)
			if !ok {
				continue
			}
			if bytes.Compare(encoded, from) < 0 || bytes.Compare(encoded, to) > 0 {
				continue
			}
			node, err := g.nodeFromRecord(rec)
			if err != nil {
				return err
			}
			out = append(out, node)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return pageSlice(out, opts), nil
}

// encodeIndexValue renders a scalar property value as bytes whose lexicographic
// order matches the natural order of the value: booleans sort false before true,
// strings sort lexicographically, numbers sort numerically and instants
// chronologically. Values that do not have an order (maps, slices, structs) are
// not indexable.
func encodeIndexValue(v any) ([]byte, bool) {
	switch t := v.(type) {
	case nil:
		return []byte{'z'}, true
	case bool:
		if t {
			return []byte{'b', 1}, true
		}
		return []byte{'b', 0}, true
	case string:
		return append([]byte{'s'}, t...), true
	case time.Time:
		return append([]byte{'t'}, encodeOrderedInt64(t.UTC().UnixNano())...), true
	case float64:
		return encodeIndexNumber(t), true
	case float32:
		return encodeIndexNumber(float64(t)), true
	case int:
		return encodeIndexNumber(float64(t)), true
	case int8:
		return encodeIndexNumber(float64(t)), true
	case int16:
		return encodeIndexNumber(float64(t)), true
	case int32:
		return encodeIndexNumber(float64(t)), true
	case int64:
		return encodeIndexNumber(float64(t)), true
	case uint:
		return encodeIndexNumber(float64(t)), true
	case uint8:
		return encodeIndexNumber(float64(t)), true
	case uint16:
		return encodeIndexNumber(float64(t)), true
	case uint32:
		return encodeIndexNumber(float64(t)), true
	case uint64:
		return encodeIndexNumber(float64(t)), true
	}
	return nil, false
}

// encodeIndexNumber tags a number and orders it as a float64.
func encodeIndexNumber(v float64) []byte {
	out := make([]byte, 9)
	out[0] = 'n'
	binary.BigEndian.PutUint64(out[1:], orderedFloatBits(v))
	return out
}

// orderedFloatBits maps a float64 to bits whose byte order matches the numeric
// order.
func orderedFloatBits(v float64) uint64 {
	bits := math.Float64bits(v)
	if bits&(1<<63) != 0 {
		return ^bits
	}
	return bits | 1<<63
}

// encodeOrderedInt64 maps an int64 to big-endian bytes in numeric order.
func encodeOrderedInt64(v int64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(v)^(1<<63))
	return b[:]
}

// scanEdgesByProperty is the fallback that keeps the answer identical when no
// edge index is declared.
func (g *Graph) scanEdgesByProperty(ctx context.Context, key string, from, to []byte, opts FindOptions) ([]*Edge, error) {
	stopAt := 0
	if !opts.Reverse && opts.Limit > 0 {
		stopAt = opts.Limit + opts.Skip
	}
	var out []*Edge
	err := g.read(ctx, func(r Reader) error {
		records, err := r.Edges(ctx)
		if err != nil {
			return err
		}
		for _, rec := range records {
			if stopAt > 0 && len(out) >= stopAt {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			props, err := g.values.Decode(rec.Properties)
			if err != nil {
				return err
			}
			value, ok := props[key]
			if !ok {
				continue
			}
			encoded, ok := encodeIndexValue(value)
			if !ok {
				continue
			}
			if bytes.Compare(encoded, from) < 0 || bytes.Compare(encoded, to) > 0 {
				continue
			}
			edge, err := g.edgeFromRecord(rec)
			if err != nil {
				return err
			}
			out = append(out, edge)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return pageSlice(out, opts), nil
}

// encodeIndexValues renders a property value as the index values it
// contributes. A scalar contributes itself; a list contributes each scalar
// element, so a property holding a set of names ("aliases") is found by any one
// of them and counts as present whenever the list is not empty. Values with no
// order (maps, structs) contribute nothing, and a repeated element is indexed
// once.
func encodeIndexValues(v any) [][]byte {
	if encoded, ok := encodeIndexValue(v); ok {
		return [][]byte{encoded}
	}
	var items []any
	switch list := v.(type) {
	case []any:
		items = list
	case []string:
		items = make([]any, 0, len(list))
		for _, item := range list {
			items = append(items, item)
		}
	default:
		return nil
	}
	out := make([][]byte, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		encoded, ok := encodeIndexValue(item)
		if !ok {
			continue
		}
		if _, dup := seen[string(encoded)]; dup {
			continue
		}
		seen[string(encoded)] = struct{}{}
		out = append(out, encoded)
	}
	return out
}
