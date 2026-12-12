package graphs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"

	bolt "go.etcd.io/bbolt"

	binco "github.com/malivvan/tempest/internal/binco"
	bolterrors "go.etcd.io/bbolt/errors"
)

// Property-index buckets, created lazily by CreatePropertyIndex so a graph
// without indexes keeps its original layout.
const (
	propIndexBucket   = "__prop_index__"
	propEntriesBucket = "__prop_index_entries__"
	propByIDBucket    = "__prop_index_by_id__"

	// propIndexFormatKey records the entry layout inside propIndexBucket.
	propIndexFormatKey = "__format__"
	// propertyIndexFormat is the entry layout this build writes. It is bumped
	// when the bookkeeping changes — layout 2 indexes each scalar element of a
	// list value and keys the per-id bookkeeping by (property, value) — and an
	// index recorded under another layout is treated as unbuilt, then rebuilt by
	// the next CreatePropertyIndex. The entries are derived data; the records
	// they describe are the source of truth.
	propertyIndexFormat uint64 = 2
)

// errIndexLimit stops an index walk once the caller's limit is reached.
var errIndexLimit = errors.New("graphs: index limit reached")

// ensurePropertyIndexBuckets creates the index containers for one graph.
func ensurePropertyIndexBuckets(gb *bolt.Bucket) error {
	for _, name := range []string{propIndexBucket, propEntriesBucket, propByIDBucket} {
		if _, err := gb.CreateBucketIfNotExists([]byte(name)); err != nil {
			return err
		}
	}
	return nil
}

// graphBucket opens one graph's bucket, optionally creating it.
func (g *graphStorage) graphBucket(tx *bolt.Tx, create bool) (*bolt.Bucket, error) {
	root := g.store.rootBucket(tx)
	if root == nil {
		if !create {
			return nil, nil
		}
		var err error
		root, err = g.store.createRootBucket(tx)
		if err != nil {
			return nil, err
		}
	}
	if create {
		return root.CreateBucketIfNotExists([]byte(g.name))
	}
	return root.Bucket([]byte(g.name)), nil
}

// CreatePropertyIndex declares the index, backfills it from the live records and
// records the indexed format revision, all in one transaction.
func (g *graphStorage) CreatePropertyIndex(ctx context.Context, spec PropertyIndex) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if g.store.encState().encrypted() {
		return ErrIndexEncrypted
	}
	return g.store.update(ctx, func(tx *bolt.Tx) error {
		gb, err := g.graphBucket(tx, true)
		if err != nil {
			return err
		}
		if err := ensurePropertyIndexBuckets(gb); err != nil {
			return err
		}
		b, err := g.buckets(tx, true)
		if err != nil {
			return err
		}
		if propertyIndexFormatOf(b.propIndexes) != propertyIndexFormat {
			if err := resetPropertyIndexEntries(gb, b); err != nil {
				return err
			}
			var format [8]byte
			binary.BigEndian.PutUint64(format[:], propertyIndexFormat)
			if err := b.propIndexes.Put([]byte(propIndexFormatKey), format[:]); err != nil {
				return err
			}
		}
		kindB, err := b.propIndexes.CreateBucketIfNotExists([]byte(spec.Kind))
		if err != nil {
			return err
		}
		raw, err := binco.Encode(PropertyIndexByteCodec, spec)
		if err != nil {
			return err
		}
		if err := kindB.Put([]byte(spec.Key), raw); err != nil {
			return err
		}
		w := &writer{reader: reader{store: g.store, b: b, ctx: ctx}}
		return w.backfill(spec.Kind)
	})
}

// DropPropertyIndex removes the declaration, its entries and the per-id
// bookkeeping.
func (g *graphStorage) DropPropertyIndex(ctx context.Context, kind, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return g.store.update(ctx, func(tx *bolt.Tx) error {
		b, err := g.buckets(tx, false)
		if err != nil || b.propIndexes == nil {
			return err
		}
		if kindB := b.propIndexes.Bucket([]byte(kind)); kindB != nil {
			if err := kindB.Delete([]byte(key)); err != nil {
				return err
			}
		}
		if propertyIndexFormatOf(b.propIndexes) != propertyIndexFormat {
			gb, err := g.graphBucket(tx, false)
			if err != nil || gb == nil {
				return err
			}
			return resetPropertyIndexEntries(gb, b)
		}
		if b.propEntries != nil {
			if kindB := b.propEntries.Bucket([]byte(kind)); kindB != nil {
				if err := kindB.DeleteBucket([]byte(key)); err != nil && !errors.Is(err, bolterrors.ErrBucketNotFound) {
					return err
				}
			}
		}
		if b.propByID == nil {
			return nil
		}
		kindB := b.propByID.Bucket([]byte(kind))
		if kindB == nil {
			return nil
		}
		var ids []string
		if err := kindB.ForEach(func(k, v []byte) error {
			if v == nil {
				ids = append(ids, string(k))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, id := range ids {
			idB := kindB.Bucket([]byte(id))
			if idB == nil {
				continue
			}
			if err := idB.Delete([]byte(key)); err != nil {
				return err
			}
		}
		return nil
	})
}

// PropertyIndexes lists the declared indexes in a stable order.
func (g *graphStorage) PropertyIndexes(ctx context.Context) ([]PropertyIndex, error) {
	var out []PropertyIndex
	err := g.store.view(ctx, func(tx *bolt.Tx) error {
		b, err := g.buckets(tx, false)
		if err != nil || b.propIndexes == nil {
			return err
		}
		for _, kind := range []string{IndexNode, IndexEdge} {
			kindB := b.propIndexes.Bucket([]byte(kind))
			if kindB == nil {
				continue
			}
			if err := kindB.ForEach(func(k, v []byte) error {
				if v == nil {
					return nil
				}
				var spec PropertyIndex
				if err := binco.DecodeInto(PropertyIndexByteCodec, v, &spec); err != nil {
					return fmt.Errorf("%w: decode property index: %v", ErrIncompatibleVersion, err)
				}
				out = append(out, spec)
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind == IndexNode
		}
		return out[i].Key < out[j].Key
	})
	return out, nil
}

// HasPropertyIndex reports whether an index is declared for the property.
func (g *graphStorage) HasPropertyIndex(ctx context.Context, kind, key string) (bool, error) {
	found := false
	err := g.store.view(ctx, func(tx *bolt.Tx) error {
		b, err := g.buckets(tx, false)
		if err != nil || b.propIndexes == nil {
			return err
		}
		if propertyIndexFormatOf(b.propIndexes) != propertyIndexFormat {
			return nil
		}
		kindB := b.propIndexes.Bucket([]byte(kind))
		if kindB == nil {
			return nil
		}
		found = kindB.Get([]byte(key)) != nil
		return nil
	})
	return found, err
}

// LookupPropertyIndex returns the ids whose indexed value lies between from and
// to, both inclusive. The values are the encoded form, so the byte order is the
// natural order.
func (g *graphStorage) LookupPropertyIndex(ctx context.Context, kind, key string, from, to []byte, limit int) ([]string, error) {
	var ids []string
	// A record may carry several indexed values under one key (a list property
	// indexes each element), so the same id can be reached through more than one
	// value bucket. The answer is the set of matching records, not one row per
	// match.
	seen := make(map[string]struct{})
	err := g.store.view(ctx, func(tx *bolt.Tx) error {
		b, err := g.buckets(tx, false)
		if err != nil || b.propEntries == nil {
			return err
		}
		kindB := b.propEntries.Bucket([]byte(kind))
		if kindB == nil {
			return nil
		}
		keyB := kindB.Bucket([]byte(key))
		if keyB == nil {
			return nil
		}
		err = keyB.ForEachBucket(func(value []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if bytes.Compare(value, from) < 0 || bytes.Compare(value, to) > 0 {
				return nil
			}
			valueB := keyB.Bucket(value)
			if valueB == nil {
				return nil
			}
			return valueB.ForEach(func(id, _ []byte) error {
				if limit > 0 && len(ids) >= limit {
					return errIndexLimit
				}
				if _, dup := seen[string(id)]; dup {
					return nil
				}
				seen[string(id)] = struct{}{}
				ids = append(ids, string(id))
				return nil
			})
		})
		if errors.Is(err, errIndexLimit) {
			return nil
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}
	return ids, nil
}

// backfill indexes every live record of the kind, which is how a declaration
// covers data written before it existed.
func (w *writer) backfill(kind string) error {
	switch kind {
	case IndexNode:
		return w.list(w.b.nodes, func(raw []byte) error {
			var rec NodeRecord
			if err := w.decode(raw, &rec); err != nil {
				return err
			}
			return w.syncPropertyIndexes(IndexNode, rec.ID, rec.Properties)
		})
	case IndexEdge:
		return w.list(w.b.edges, func(raw []byte) error {
			var rec EdgeRecord
			if err := w.decode(raw, &rec); err != nil {
				return err
			}
			return w.syncPropertyIndexes(IndexEdge, rec.ID, rec.Properties)
		})
	}
	return nil
}

// syncPropertyIndexes replaces the index entries of one record: the previous
// entries are dropped and the current property values added.
func (w *writer) syncPropertyIndexes(kind, id string, properties []byte) error {
	if w.b == nil || w.b.propIndexes == nil || w.b.propEntries == nil || w.b.propByID == nil {
		return nil
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	specs := w.b.propIndexes.Bucket([]byte(kind))
	if specs == nil {
		return nil
	}
	if err := w.dropPropertyIndexEntries(kind, id); err != nil {
		return err
	}
	if len(properties) == 0 {
		return nil
	}
	codec := w.b.values
	if codec == nil {
		codec = BincoValues{}
	}
	props, err := codec.Decode(properties)
	if err != nil {
		return fmt.Errorf("graphs: property index: %w", err)
	}
	entries, err := w.b.propEntries.CreateBucketIfNotExists([]byte(kind))
	if err != nil {
		return err
	}
	byIDs, err := w.b.propByID.CreateBucketIfNotExists([]byte(kind))
	if err != nil {
		return err
	}
	return specs.ForEach(func(k, v []byte) error {
		if v == nil {
			return nil
		}
		value, ok := props[string(k)]
		if !ok {
			return nil
		}
		values := encodeIndexValues(value)
		if len(values) == 0 {
			return nil
		}
		keyB, err := entries.CreateBucketIfNotExists(k)
		if err != nil {
			return err
		}
		idB, err := byIDs.CreateBucketIfNotExists([]byte(id))
		if err != nil {
			return err
		}
		for _, encoded := range values {
			valueB, err := keyB.CreateBucketIfNotExists(encoded)
			if err != nil {
				return err
			}
			if err := valueB.Put([]byte(id), nil); err != nil {
				return err
			}
			if err := idB.Put(indexEntryKey(k, encoded), nil); err != nil {
				return err
			}
		}
		return nil
	})
}

// dropPropertyIndexEntries removes every index entry recorded for one record.
func (w *writer) dropPropertyIndexEntries(kind, id string) error {
	if w.b == nil || w.b.propByID == nil || w.b.propEntries == nil {
		return nil
	}
	byIDs := w.b.propByID.Bucket([]byte(kind))
	if byIDs == nil {
		return nil
	}
	idB := byIDs.Bucket([]byte(id))
	if idB == nil {
		return nil
	}
	entries := w.b.propEntries.Bucket([]byte(kind))
	var pairs [][2]string
	if err := idB.ForEach(func(entryKey, _ []byte) error {
		property, encoded, ok := splitIndexEntryKey(entryKey)
		if !ok {
			return nil
		}
		pairs = append(pairs, [2]string{property, encoded})
		return nil
	}); err != nil {
		return err
	}
	for _, pair := range pairs {
		if entries != nil {
			if keyB := entries.Bucket([]byte(pair[0])); keyB != nil {
				if valueB := keyB.Bucket([]byte(pair[1])); valueB != nil {
					if err := valueB.Delete([]byte(id)); err != nil {
						return err
					}
				}
			}
		}
		if err := idB.Delete(indexEntryKey([]byte(pair[0]), []byte(pair[1]))); err != nil {
			return err
		}
	}
	if err := byIDs.DeleteBucket([]byte(id)); err != nil && !errors.Is(err, bolterrors.ErrBucketNotFound) {
		return err
	}
	return nil
}

// propertyIndexFormatOf reads the entry layout recorded for a graph's indexes.
// Zero means no layout was recorded: an index written before the marker existed.
func propertyIndexFormatOf(b *bolt.Bucket) uint64 {
	if b == nil {
		return 0
	}
	raw := b.Get([]byte(propIndexFormatKey))
	if len(raw) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(raw)
}

// resetPropertyIndexEntries drops every entry and the per-id bookkeeping, which
// is what a layout change costs: the entries are derived from the records, and
// the backfill that follows rebuilds them.
func resetPropertyIndexEntries(gb *bolt.Bucket, b *buckets) error {
	for _, name := range []string{propEntriesBucket, propByIDBucket} {
		if err := gb.DeleteBucket([]byte(name)); err != nil && !errors.Is(err, bolterrors.ErrBucketNotFound) {
			return err
		}
	}
	entries, err := gb.CreateBucketIfNotExists([]byte(propEntriesBucket))
	if err != nil {
		return err
	}
	byID, err := gb.CreateBucketIfNotExists([]byte(propByIDBucket))
	if err != nil {
		return err
	}
	b.propEntries, b.propByID = entries, byID
	return nil
}

// indexEntryKey names one (property, value) entry in the per-id bookkeeping. The
// property is length-prefixed, because a property key may hold any byte and the
// value follows it verbatim.
func indexEntryKey(property, encoded []byte) []byte {
	out := make([]byte, 4+len(property)+len(encoded))
	binary.BigEndian.PutUint32(out[:4], uint32(len(property)))
	copy(out[4:], property)
	copy(out[4+len(property):], encoded)
	return out
}

// splitIndexEntryKey is indexEntryKey's inverse.
func splitIndexEntryKey(raw []byte) (property string, encoded string, ok bool) {
	if len(raw) < 4 {
		return "", "", false
	}
	n := int(binary.BigEndian.Uint32(raw[:4]))
	if n < 0 || 4+n > len(raw) {
		return "", "", false
	}
	return string(raw[4 : 4+n]), string(raw[4+n:]), true
}
