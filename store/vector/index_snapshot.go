package vector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	bbolt "go.etcd.io/bbolt"
)

// IndexFormatVersion is the revision of the persisted index-snapshot layout. An
// index opened against a snapshot written by another revision ignores it and
// rebuilds, so a format change can never reinterpret old topology.
const IndexFormatVersion uint32 = 1

// Reserved names inside a collection bucket. The snapshot lives in its own
// sub-bucket so it rotates and drops with its collection, and a point can never
// be stored under it.
const (
	indexSnapshotBucket   = "__index__"
	indexSnapshotMetaKey  = "meta"
	indexSnapshotGraphKey = "graph"
)

// IndexOptions configures index persistence for one collection.
//
// Persisting an index snapshot is what lets a reopened HNSW collection skip the
// per-point graph construction; the topology and vectors are read back in one
// decode and the stored points are attached without inserting a node.
type IndexOptions struct {
	// Persist keeps an index snapshot. It is written by CompactIndex, by Close
	// when the index changed since the last snapshot, and by RebuildIndex with
	// RebuildOptions.Persist. A stale snapshot is never misread: the snapshot
	// records a digest of the point set it was built from, and a mismatch
	// rebuilds the graph instead of loading it.
	Persist bool

	// RebuildAfter rewrites the snapshot after this many index writes have been
	// flushed. Zero never rewrites automatically; the snapshot then lasts until
	// the next CompactIndex or Close. It is the knob for a collection that
	// writes continuously, where Close never happens.
	RebuildAfter int
}

// resolve validates the options.
func (o IndexOptions) resolve() (IndexOptions, error) {
	if o.RebuildAfter < 0 {
		return o, fmt.Errorf("%w: RebuildAfter must not be negative, got %d", ErrInvalidConfig, o.RebuildAfter)
	}
	return o, nil
}

// IndexStats reports the state of a collection's in-memory index and its
// persisted snapshot.
type IndexStats struct {
	// Points is the number of points the index holds.
	Points int
	// Layers is the depth of the HNSW graph; a flat index reports 0.
	Layers int
	// Bytes is the size of the persisted snapshot, or 0 when none is stored.
	Bytes int64
	// Stale reports whether the persisted snapshot no longer describes the
	// point set in memory (a write landed since it was taken, or none exists).
	Stale bool
	// Kind is the index engine: "hnsw" or "flat".
	Kind string
	// Persisted reports whether this collection keeps an index snapshot at all.
	// A flat index does not: loading one is a copy, not a graph construction.
	Persisted bool
}

// indexSnapshotMeta is the persisted description of an index snapshot. It is
// enough to decide whether the snapshot may be loaded, without decoding it.
type indexSnapshotMeta struct {
	FormatVersion uint32     `json:"format_version"`
	Kind          string     `json:"kind"`
	Metric        Distance   `json:"metric"`
	VectorLen     int        `json:"vector_len"`
	HNSWParams    HNSWParams `json:"hnsw_params"`
	Points        int        `json:"points"`
	Layers        int        `json:"layers"`
	Bytes         int64      `json:"bytes"`
	// Digest identifies the point set the snapshot was built from: the sorted
	// (id, version) pairs of every point. A point that was upserted or deleted
	// since changes it, so a stale snapshot can never be loaded by mistake.
	Digest string `json:"digest"`
	// SchemaFingerprint is the point-codec hash of the collection the snapshot
	// was built for.
	SchemaFingerprint string `json:"schema_fingerprint,omitempty"`
}

// pointSetDigest hashes the sorted (id, version) pairs of a point set. Versions
// are store-managed and change on every upsert, so the digest detects both a new
// point and a rewritten one.
func pointSetDigest(points map[string]*PointStruct) string {
	ids := make([]string, 0, len(points))
	for id := range points {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	h := sha256.New()
	var buf [8]byte
	for _, id := range ids {
		_, _ = h.Write([]byte(id))
		_, _ = h.Write([]byte{0})
		version := points[id].Version
		for i := 0; i < 8; i++ {
			buf[i] = byte(version >> (8 * i))
		}
		_, _ = h.Write(buf[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// saveIndexSnapshot writes the snapshot metadata and graph in one transaction, so
// a crash leaves either the previous snapshot or the new one, never a mixture.
func (s *Store) saveIndexSnapshot(colName string, meta indexSnapshotMeta, graph []byte) error {
	metaRaw, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("encode index snapshot metadata: %w", err)
	}
	sealedMeta, err := s.sealBytes(metaRaw)
	if err != nil {
		return err
	}
	sealedGraph, err := s.sealBytes(graph)
	if err != nil {
		return err
	}
	return s.update(func(tx *bbolt.Tx) error {
		b, err := s.collectionBucket(tx, colName)
		if err != nil {
			return err
		}
		if b == nil {
			return fmt.Errorf("%w: %s", ErrCollectionNotFound, colName)
		}
		sb, err := b.CreateBucketIfNotExists([]byte(indexSnapshotBucket))
		if err != nil {
			return err
		}
		if err := sb.Put([]byte(indexSnapshotMetaKey), sealedMeta); err != nil {
			return err
		}
		return sb.Put([]byte(indexSnapshotGraphKey), sealedGraph)
	})
}

// loadIndexSnapshot reads the persisted snapshot. found is false when the
// collection has none.
func (s *Store) loadIndexSnapshot(colName string) (indexSnapshotMeta, []byte, bool, error) {
	var (
		meta  indexSnapshotMeta
		graph []byte
		found bool
	)
	err := s.view(func(tx *bbolt.Tx) error {
		b, err := s.collectionBucket(tx, colName)
		if err != nil || b == nil {
			return err
		}
		sb := b.Bucket([]byte(indexSnapshotBucket))
		if sb == nil {
			return nil
		}
		rawMeta := sb.Get([]byte(indexSnapshotMetaKey))
		rawGraph := sb.Get([]byte(indexSnapshotGraphKey))
		if rawMeta == nil || rawGraph == nil {
			// A half-written snapshot cannot be trusted; the caller rebuilds.
			return nil
		}
		plainMeta, err := s.openBytes(rawMeta)
		if err != nil {
			return nil
		}
		if err := json.Unmarshal(plainMeta, &meta); err != nil {
			return nil
		}
		plainGraph, err := s.openBytes(rawGraph)
		if err != nil {
			return nil
		}
		graph = plainGraph
		found = true
		return nil
	})
	if err != nil {
		return indexSnapshotMeta{}, nil, false, err
	}
	return meta, graph, found, nil
}

// dropIndexSnapshot removes the snapshot sub-bucket of one collection bucket. It
// runs in the caller's transaction and is what key rotation uses: a snapshot is
// sealed with the store key, so re-keying it costs more than rebuilding it.
func dropIndexSnapshot(b *bbolt.Bucket) error {
	if b == nil {
		return nil
	}
	if b.Bucket([]byte(indexSnapshotBucket)) == nil {
		return nil
	}
	return b.DeleteBucket([]byte(indexSnapshotBucket))
}

// dropIndexSnapshot removes one collection's persisted snapshot, so the next open
// rebuilds the index instead of reading a snapshot known to be unusable.
func (s *Store) dropIndexSnapshot(colName string) error {
	if s.readOnly {
		return nil
	}
	return s.update(func(tx *bbolt.Tx) error {
		b, err := s.collectionBucket(tx, colName)
		if err != nil || b == nil {
			return err
		}
		return dropIndexSnapshot(b)
	})
}

// indexSnapshotReusable reports whether a persisted snapshot describes the point
// set exactly enough to load instead of rebuilding.
func (c *Collection) indexSnapshotReusable(meta indexSnapshotMeta, graph []byte, points map[string]*PointStruct) error {
	if meta.FormatVersion != IndexFormatVersion {
		return fmt.Errorf("%w: index snapshot format %d, this build writes %d",
			ErrInvalidConfig, meta.FormatVersion, IndexFormatVersion)
	}
	if meta.Kind != "hnsw" {
		return fmt.Errorf("%w: index snapshot is %q, not hnsw", ErrInvalidConfig, meta.Kind)
	}
	if meta.Metric != c.Metric || meta.VectorLen != c.VectorLen {
		return fmt.Errorf("%w: index snapshot was built for %s/%d", ErrInvalidConfig, meta.Metric, meta.VectorLen)
	}
	if meta.Digest != pointSetDigest(points) {
		return fmt.Errorf("%w: index snapshot does not describe the stored points", errIndexSnapshotStale)
	}
	if meta.Points != len(points) {
		return fmt.Errorf("%w: index snapshot holds %d points, the collection %d",
			ErrInvalidConfig, meta.Points, len(points))
	}
	if len(graph) == 0 {
		return fmt.Errorf("%w: empty index snapshot", ErrInvalidConfig)
	}
	return nil
}

// errIndexSnapshotStale reports a snapshot taken before the last write. Opening
// treats it as "rebuild", so it never reaches a caller.
var errIndexSnapshotStale = fmt.Errorf("vector: index snapshot is stale")

// reservedPointID reports whether a point id collides with a name this package
// reserves inside the collection bucket.
func reservedPointID(id string) bool {
	return id == indexSnapshotBucket
}

// persistIndexSnapshot writes the current in-memory index as the collection's
// snapshot. It is a no-op for a flat index, whose index is a copy of the points
// rather than a constructed graph.
func (c *Collection) persistIndexSnapshot() error {
	if c.storage == nil || c.storage.readOnly {
		return nil
	}
	c.mu.Lock()
	idx, ok := c.index.(*HNSWIndex)
	if !ok {
		c.mu.Unlock()
		return nil
	}
	if !c.indexDirty && c.snapshotPresent {
		c.mu.Unlock()
		return nil
	}
	graph, layers, err := idx.Snapshot()
	if err != nil {
		c.mu.Unlock()
		return err
	}
	digest := idx.pointDigest()
	count := idx.pointCount()
	meta := indexSnapshotMeta{
		FormatVersion:     IndexFormatVersion,
		Kind:              "hnsw",
		Metric:            c.Metric,
		VectorLen:         c.VectorLen,
		HNSWParams:        idx.params,
		Points:            count,
		Layers:            layers,
		Bytes:             int64(len(graph)),
		Digest:            digest,
		SchemaFingerprint: StoredPointSchemaFingerprint,
	}
	c.mu.Unlock()

	if err := c.storage.saveIndexSnapshot(c.Name, meta, graph); err != nil {
		return err
	}

	c.mu.Lock()
	c.indexDirty = false
	c.snapshotPresent = true
	c.snapshotBytes = meta.Bytes
	c.snapshotLayers = layers
	c.snapshotPoints = meta.Points
	c.snapshotDigest = meta.Digest
	c.indexWrites = 0
	c.mu.Unlock()
	return nil
}

// loadPersistedIndex installs the persisted index snapshot when it describes the
// loaded points exactly, and reports whether it did. A snapshot that is missing,
// stale, corrupt or built for another configuration is ignored: the caller
// rebuilds the index from the points instead, so a bad snapshot costs time and
// never correctness.
func (c *Collection) loadPersistedIndex(points map[string]*PointStruct) (bool, error) {
	if c.storage == nil {
		return false, nil
	}
	meta, graph, found, err := c.storage.loadIndexSnapshot(c.Name)
	if err != nil || !found {
		return false, err
	}
	if err := c.indexSnapshotReusable(meta, graph, points); err != nil {
		// An unusable snapshot is dropped so the next open does not pay for
		// reading it again.
		_ = c.storage.dropIndexSnapshot(c.Name)
		return false, nil
	}
	hnswIndex, ok := c.index.(*HNSWIndex)
	if !ok {
		return false, nil
	}
	batch := make([]PointStruct, 0, len(points))
	for _, p := range points {
		batch = append(batch, *p)
	}
	if err := hnswIndex.LoadSnapshot(graph, batch); err != nil {
		_ = c.storage.dropIndexSnapshot(c.Name)
		return false, nil
	}

	c.mu.Lock()
	c.indexDirty = false
	c.indexWrites = 0
	c.snapshotPresent = true
	c.snapshotBytes = meta.Bytes
	c.snapshotLayers = meta.Layers
	c.snapshotPoints = meta.Points
	c.snapshotDigest = meta.Digest
	c.mu.Unlock()
	return true, nil
}

// IndexStats reports the index's contents and the state of its persisted
// snapshot.
func (c *Collection) IndexStats() IndexStats {
	stats := IndexStats{Kind: "flat"}
	if c == nil {
		return stats
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	stats.Points = c.index.Count()
	stats.Bytes = c.snapshotBytes
	if hnswIndex, ok := c.index.(*HNSWIndex); ok {
		stats.Kind = "hnsw"
		stats.Layers = hnswIndex.layers()
		// Only an HNSW index has a snapshot to keep: a flat index is a copy of
		// the points, so persisting one would add bytes and save no work.
		stats.Persisted = c.indexOpts.Persist
		stats.Stale = c.indexDirty || !c.snapshotPresent
		return stats
	}
	stats.Stale = true
	return stats
}

// CompactIndex writes the index snapshot for the points that are already
// flushed, making the next open load the graph instead of rebuilding it. Writes
// that are still buffered are flushed first, so the snapshot and the stored
// points agree.
//
// A flat collection has nothing to compact: its index is a copy of the points, so
// this returns nil and IndexStats keeps reporting Persisted=false.
func (c *Collection) CompactIndex(ctx context.Context) error {
	if c == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := c.index.(*HNSWIndex); !ok {
		return nil
	}
	if err := c.Flush(); err != nil {
		return err
	}
	c.mu.Lock()
	c.indexOpts.Persist = true
	c.mu.Unlock()
	return c.persistIndexSnapshot()
}

// RebuildOptions configures RebuildIndex.
type RebuildOptions struct {
	// Persist writes a fresh snapshot once the index is rebuilt, so the next open
	// loads it. It turns the setting on for the collection as well.
	Persist bool
}

// RebuildIndex discards the in-memory index and rebuilds it from the stored
// points. It is the recovery path after a corrupt snapshot, after a large
// number of deletes left the graph sparse, and after a manual repair.
//
// The rebuild runs on a fresh index that replaces the old one only once it is
// complete, so a failure (a cancelled context, an unreadable point) leaves the
// collection serving the index it had.
func (c *Collection) RebuildIndex(ctx context.Context, opts RebuildOptions) error {
	if c == nil {
		return ErrInvalidConfig
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.storage == nil {
		return fmt.Errorf("%w: collection is not backed by a store", ErrInvalidConfig)
	}
	if err := c.Flush(); err != nil {
		return fmt.Errorf("flush before rebuild: %w", err)
	}

	loaded, err := c.storage.LoadCollection(c.Name)
	if err != nil {
		return fmt.Errorf("load points for rebuild: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	c.mu.Lock()
	useHNSW := false
	var params HNSWParams
	if hnswIndex, ok := c.index.(*HNSWIndex); ok {
		useHNSW = true
		params = hnswIndex.params
	}
	var index VectorIndex
	if useHNSW {
		rebuilt := NewHNSWIndexWithParams(c.Metric, params)
		rebuilt.obs = c.storage.obs
		index = rebuilt
	} else {
		index = NewFlatIndex(c.Metric)
	}
	batch := make([]PointStruct, 0, len(loaded))
	for _, p := range loaded {
		if len(p.Vector) != c.VectorLen {
			c.mu.Unlock()
			return fmt.Errorf("%w: point %s has dimension %d, the collection %d",
				ErrInvalidConfig, p.ID, len(p.Vector), c.VectorLen)
		}
		batch = append(batch, *p)
	}
	c.mu.Unlock()

	if len(batch) > 0 {
		if err := index.Upsert(batch); err != nil {
			return fmt.Errorf("rebuild index: %w", err)
		}
	}

	c.mu.Lock()
	c.index = index
	c.indexDirty = true
	c.mixed = false
	if opts.Persist {
		c.indexOpts.Persist = true
	}
	c.mu.Unlock()

	if opts.Persist {
		return c.persistIndexSnapshot()
	}
	return nil
}
