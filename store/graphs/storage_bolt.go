package graphs

import (
	"context"
	"fmt"

	"github.com/malivvan/tempest/store/ledger"
	bolt "go.etcd.io/bbolt"

	binco "github.com/malivvan/tempest/internal/binco"
)

const (
	nodesBucket        = "nodes"
	nodeVersionsBucket = "node_versions"
	edgesBucket        = "edges"
	edgeVersionsBucket = "edge_versions"
	schemaBucket       = "__schema__"
)

// graphStorage adapts one named graph to Storage.
type graphStorage struct {
	store *Store
	name  string
}

func (g *graphStorage) Read(ctx context.Context, fn func(Reader) error) error {
	return g.store.view(ctx, func(tx *bolt.Tx) error {
		b, err := g.buckets(tx, false)
		if err != nil {
			return err
		}
		return fn(&reader{store: g.store, b: b, ctx: ctx})
	})
}

func (g *graphStorage) Write(ctx context.Context, fn func(Writer) error) error {
	var entries []ledger.Entry
	err := g.store.update(ctx, func(tx *bolt.Tx) error {
		b, err := g.buckets(tx, true)
		if err != nil {
			return err
		}
		w := &writer{
			reader:  reader{store: g.store, b: b, ctx: ctx},
			entries: &entries,
			graph:   g.name,
		}
		return fn(w)
	})
	if err != nil {
		return err
	}
	if g.store.ledger != nil {
		for _, entry := range entries {
			if err := g.store.ledger.Record(entry); err != nil {
				return err
			}
		}
	}
	return nil
}

type buckets struct {
	nodes        *bolt.Bucket
	nodeVersions *bolt.Bucket
	edges        *bolt.Bucket
	edgeVersions *bolt.Bucket
	schema       *bolt.Bucket

	// Property-index containers. They stay nil until CreatePropertyIndex runs,
	// so a graph without indexes keeps its original layout.
	propIndexes *bolt.Bucket
	propEntries *bolt.Bucket
	propByID    *bolt.Bucket
}

func (g *graphStorage) buckets(tx *bolt.Tx, create bool) (*buckets, error) {
	root := g.store.rootBucket(tx)
	if root == nil {
		if create {
			var err error
			root, err = g.store.createRootBucket(tx)
			if err != nil {
				return nil, err
			}
		} else {
			return &buckets{}, nil
		}
	}
	var gb *bolt.Bucket
	if create {
		var err error
		gb, err = root.CreateBucketIfNotExists([]byte(g.name))
		if err != nil {
			return nil, err
		}
	} else {
		gb = root.Bucket([]byte(g.name))
	}
	if gb == nil {
		return &buckets{}, nil
	}
	get := func(name string) *bolt.Bucket {
		if create {
			return nil
		}
		return gb.Bucket([]byte(name))
	}
	if create {
		out := &buckets{}
		for name, dst := range map[string]**bolt.Bucket{
			nodesBucket:        &out.nodes,
			nodeVersionsBucket: &out.nodeVersions,
			edgesBucket:        &out.edges,
			edgeVersionsBucket: &out.edgeVersions,
			schemaBucket:       &out.schema,
		} {
			b, err := gb.CreateBucketIfNotExists([]byte(name))
			if err != nil {
				return nil, err
			}
			*dst = b
		}
		out.propIndexes = gb.Bucket([]byte(propIndexBucket))
		out.propEntries = gb.Bucket([]byte(propEntriesBucket))
		out.propByID = gb.Bucket([]byte(propByIDBucket))
		return out, nil
	}
	return &buckets{
		nodes:        get(nodesBucket),
		nodeVersions: get(nodeVersionsBucket),
		edges:        get(edgesBucket),
		edgeVersions: get(edgeVersionsBucket),
		schema:       get(schemaBucket),
		propIndexes:  get(propIndexBucket),
		propEntries:  get(propEntriesBucket),
		propByID:     get(propByIDBucket),
	}, nil
}

type reader struct {
	store *Store
	b     *buckets
	ctx   context.Context
}

func (r *reader) Node(ctx context.Context, id string) (*NodeRecord, error) {
	var rec NodeRecord
	if err := r.get(r.b.nodes, id, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (r *reader) Nodes(ctx context.Context) ([]*NodeRecord, error) {
	var out []*NodeRecord
	err := r.list(r.b.nodes, func(raw []byte) error {
		var rec NodeRecord
		if err := r.decode(raw, &rec); err != nil {
			return err
		}
		out = append(out, &rec)
		return nil
	})
	return out, err
}

func (r *reader) NodeVersions(ctx context.Context) ([]*NodeVersion, error) {
	var out []*NodeVersion
	err := r.list(r.b.nodeVersions, func(raw []byte) error {
		var version NodeVersion
		if err := r.decode(raw, &version); err != nil {
			return err
		}
		out = append(out, &version)
		return nil
	})
	return out, err
}

func (r *reader) NodeVersionsByNode(ctx context.Context, nodeID string) ([]*NodeVersion, error) {
	var out []*NodeVersion
	err := r.list(r.b.nodeVersions, func(raw []byte) error {
		var version NodeVersion
		if err := r.decode(raw, &version); err != nil {
			return err
		}
		if version.NodeID == nodeID {
			out = append(out, &version)
		}
		return nil
	})
	return out, err
}

func (r *reader) Edge(ctx context.Context, id string) (*EdgeRecord, error) {
	var rec EdgeRecord
	if err := r.get(r.b.edges, id, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (r *reader) Edges(ctx context.Context) ([]*EdgeRecord, error) {
	var out []*EdgeRecord
	err := r.list(r.b.edges, func(raw []byte) error {
		var rec EdgeRecord
		if err := r.decode(raw, &rec); err != nil {
			return err
		}
		out = append(out, &rec)
		return nil
	})
	return out, err
}

func (r *reader) EdgeVersions(ctx context.Context) ([]*EdgeVersion, error) {
	var out []*EdgeVersion
	err := r.list(r.b.edgeVersions, func(raw []byte) error {
		var version EdgeVersion
		if err := r.decode(raw, &version); err != nil {
			return err
		}
		out = append(out, &version)
		return nil
	})
	return out, err
}

func (r *reader) EdgeVersionsByEdge(ctx context.Context, edgeID string) ([]*EdgeVersion, error) {
	var out []*EdgeVersion
	err := r.list(r.b.edgeVersions, func(raw []byte) error {
		var version EdgeVersion
		if err := r.decode(raw, &version); err != nil {
			return err
		}
		if version.EdgeID == edgeID {
			out = append(out, &version)
		}
		return nil
	})
	return out, err
}

func (r *reader) EdgesTouching(ctx context.Context, nodeID string) ([]*EdgeRecord, error) {
	var out []*EdgeRecord
	err := r.list(r.b.edges, func(raw []byte) error {
		var rec EdgeRecord
		if err := r.decode(raw, &rec); err != nil {
			return err
		}
		if rec.FromNodeID == nodeID || rec.ToNodeID == nodeID {
			out = append(out, &rec)
		}
		return nil
	})
	return out, err
}

func (r *reader) EdgeVersionsTouching(ctx context.Context, nodeID string) ([]*EdgeVersion, error) {
	var out []*EdgeVersion
	err := r.list(r.b.edgeVersions, func(raw []byte) error {
		var version EdgeVersion
		if err := r.decode(raw, &version); err != nil {
			return err
		}
		if version.FromNodeID == nodeID || version.ToNodeID == nodeID {
			out = append(out, &version)
		}
		return nil
	})
	return out, err
}

func (r *reader) get(b *bolt.Bucket, key string, dest any) error {
	if b == nil {
		return ErrRecordNotFound
	}
	raw := b.Get([]byte(key))
	if raw == nil {
		return ErrRecordNotFound
	}
	return r.decode(raw, dest)
}

func (r *reader) list(b *bolt.Bucket, fn func([]byte) error) error {
	if b == nil {
		return nil
	}
	i := 0
	return b.ForEach(func(k, v []byte) error {
		if v == nil {
			return nil
		}
		if i%256 == 0 {
			if err := r.ctx.Err(); err != nil {
				return err
			}
		}
		i++
		return fn(v)
	})
}

func (r *reader) decode(raw []byte, dest any) error {
	plain, err := r.store.openValue(raw)
	if err != nil {
		return err
	}
	if err := decodeRecord(plain, dest); err != nil {
		return fmt.Errorf("%w: decode record: %v", ErrIncompatibleVersion, err)
	}
	return nil
}

// encodeRecord encodes one persisted graph record with its generated serializer.
func encodeRecord(value any) ([]byte, error) {
	switch v := value.(type) {
	case *NodeRecord:
		return binco.Encode(NodeRecordBinco, *v)
	case *NodeVersion:
		return binco.Encode(NodeVersionBinco, *v)
	case *EdgeRecord:
		return binco.Encode(EdgeRecordBinco, *v)
	case *EdgeVersion:
		return binco.Encode(EdgeVersionBinco, *v)
	default:
		return nil, fmt.Errorf("graphs: unsupported record type %T", value)
	}
}

// decodeRecord decodes one persisted graph record into its concrete type.
func decodeRecord(plain []byte, dest any) error {
	switch d := dest.(type) {
	case *NodeRecord:
		return binco.DecodeInto(NodeRecordBinco, plain, d)
	case *NodeVersion:
		return binco.DecodeInto(NodeVersionBinco, plain, d)
	case *EdgeRecord:
		return binco.DecodeInto(EdgeRecordBinco, plain, d)
	case *EdgeVersion:
		return binco.DecodeInto(EdgeVersionBinco, plain, d)
	default:
		return fmt.Errorf("graphs: unsupported record destination %T", dest)
	}
}

type writer struct {
	reader
	entries *[]ledger.Entry
	graph   string
}

func (w *writer) PutNode(ctx context.Context, rec *NodeRecord) error {
	if err := w.put(w.b.nodes, rec.ID, rec, "upsert_node"); err != nil {
		return err
	}
	// The index is maintained in the same transaction as the record, so a
	// declared index never disagrees with the data.
	return w.syncPropertyIndexes(IndexNode, rec.ID, rec.Properties)
}

func (w *writer) DeleteNode(ctx context.Context, id string) error {
	if err := w.del(w.b.nodes, id, "delete_node"); err != nil {
		return err
	}
	return w.dropPropertyIndexEntries(IndexNode, id)
}

func (w *writer) PutNodeVersion(ctx context.Context, version *NodeVersion) error {
	return w.put(w.b.nodeVersions, version.VersionID, version, "upsert_node_version")
}

func (w *writer) DeleteNodeVersion(ctx context.Context, versionID string) error {
	return w.del(w.b.nodeVersions, versionID, "delete_node_version")
}

func (w *writer) PutEdge(ctx context.Context, rec *EdgeRecord) error {
	if err := w.put(w.b.edges, rec.ID, rec, "upsert_edge"); err != nil {
		return err
	}
	return w.syncPropertyIndexes(IndexEdge, rec.ID, rec.Properties)
}

func (w *writer) DeleteEdge(ctx context.Context, id string) error {
	if err := w.del(w.b.edges, id, "delete_edge"); err != nil {
		return err
	}
	return w.dropPropertyIndexEntries(IndexEdge, id)
}

func (w *writer) PutEdgeVersion(ctx context.Context, version *EdgeVersion) error {
	return w.put(w.b.edgeVersions, version.VersionID, version, "upsert_edge_version")
}

func (w *writer) DeleteEdgeVersion(ctx context.Context, versionID string) error {
	return w.del(w.b.edgeVersions, versionID, "delete_edge_version")
}

func (w *writer) put(b *bolt.Bucket, key string, value any, op string) error {
	if b == nil {
		return ErrRecordNotFound
	}
	plain, err := encodeRecord(value)
	if err != nil {
		return err
	}
	sealed, err := w.store.seal(plain)
	if err != nil {
		return err
	}
	if err := b.Put([]byte(key), sealed); err != nil {
		return err
	}
	if w.entries != nil {
		*w.entries = append(*w.entries, ledger.Entry{
			Store:  ledger.StoreGraphs,
			Op:     op,
			Entity: w.graph + ":" + key,
			Digest: digestOf(plain),
		})
	}
	return nil
}

func (w *writer) del(b *bolt.Bucket, key, op string) error {
	if b == nil {
		return ErrRecordNotFound
	}
	if b.Get([]byte(key)) == nil {
		return ErrRecordNotFound
	}
	if err := b.Delete([]byte(key)); err != nil {
		return err
	}
	if w.entries != nil {
		*w.entries = append(*w.entries, ledger.Entry{
			Store:  ledger.StoreGraphs,
			Op:     op,
			Entity: w.graph + ":" + key,
		})
	}
	return nil
}

// ensure Storage is implemented.
var _ Storage = (*graphStorage)(nil)
