# vector — vector storage and similarity search

[![Go Reference](https://pkg.go.dev/badge/github.com/malivvan/tempest/store/vector.svg)](https://pkg.go.dev/github.com/malivvan/tempest/store/vector)

`vector` stores float32 vectors with JSON-like payloads in bbolt and searches them
with either an exact Flat index or an approximate HNSW graph. It supports
payload filters, scalar quantization, buffered writes and optional encryption.

```go
// Through the root package.
docs, err := store.Vector().NewCollection("docs", 3, vector.Cosine, true)

// Or directly, with a caller-owned bbolt handle.
vstore, err := vector.Open(ctx, bdb, vector.Config{
	Root: [][]byte{[]byte("vec")},
})
defer vstore.Close()
docs, err := vstore.NewCollection("docs", 3, vector.Cosine, true)
```

`vector.Open` borrows the database and rejects a nil handle with
`vector.ErrInvalidConfig`. By default `Store.Close` flushes buffered points and
closes the handle. An embedding store that shares the handle sets
`Config.SharedDB` (or calls `SetOwnsDB(false)`); `Close` then only flushes and
releases the wrapper, and the caller closes the handle. `Store.Closed()`
reports the state.

`vector.Config` exposes `Validate()` and `Normalize()` with the same checks as
`vector.Open`: encryption needs a 32-byte `Secret`, `UseQuant` fills in the default
quantizer, and empty `Root` elements are dropped. `CollectionOptions.Validate()`
checks a collection's name, dimension and metric before creation, and
`HNSWParams.Normalize()` previews the effective index parameters.

## Collections

A collection has a fixed vector dimension, a distance metric, and an index
strategy:

```go
col, err := vstore.NewCollection(
	"documents", // name
	1536,        // vector dimension
	vector.Cosine,  // metric
	true,        // use HNSW; false selects the exact Flat index
)
```

Metrics:

| Metric | Meaning | Better scores |
|--------|---------|---------------|
| `vector.Cosine` | Cosine similarity (normalized by magnitude) | higher |
| `vector.Euclid` | Euclidean distance | lower |
| `vector.Dot` | Dot product | higher |

Existing collections keep their configuration. Reopening a collection with a
different dimension, metric, index type, quantization mode or HNSW parameters
returns `vector.ErrInvalidConfig` instead of reinterpreting old vectors.

To tune HNSW:

```go
col, err := vstore.NewCollectionWithParams("documents", 1536, vector.Cosine, true, vector.HNSWParams{
	M:              16,  // neighbors per node
	EfConstruction: 200, // candidate list while inserting
	EfSearch:       64,  // candidate list while searching
	K:              10,  // advisory default top-k
})
```

`vector.DefaultHNSWParams()` returns the defaults shown above. `K` is advisory:
`Search` always returns the number of results requested by its `topK` argument.

## Points

```go
type PointStruct struct {
	ID      string
	Version uint64    // store-managed; caller values are not trusted
	Vector  []float32
	Payload Payload   // map[string]any
}
```

Payload values support:

| Go type | Stored as | Returned as |
|---------|-----------|-------------|
| `string` | string | `string` |
| `int`, `int64` | integer | `int64` |
| `float32`, `float64` | double | `float64` |
| `bool` | bool | `bool` |
| `[]byte` | bytes | `[]byte` |
| maps, slices, other complex values | JSON | decoded Go values (integral numbers stay `int64`) |

The payload key `__quantized_vector` is reserved and rejected.

### Upsert and buffering

```go
err := col.Upsert([]vector.PointStruct{
	{
		ID:      "doc-1",
		Vector:  []float32{0.1, 0.2, 0.3},
		Payload: vector.Payload{"lang": "en", "year": 2026},
	},
})
```

`Upsert` validates dimensions, deep-copies the points, assigns a store-managed
version, updates the in-memory index immediately (so searches see the writes),
and buffers them for bbolt. Buffered points are flushed when
`vector.DefaultFlushThreshold` (64) accumulate. Force a flush with:

```go
err := col.Flush()
err = vstore.Flush() // every collection created by this Store
```

A failed flush re-buffers the batch, while preventing points deleted in the
meantime from being resurrected. `Collection.Pending()` reports how many
points are buffered and not yet durable.

`Collection.Close` flushes the collection, retires the handle, and deliberately
does not close the shared bbolt handle. After Close, `Closed()` is true and
later calls on the collection return `vector.ErrClosed`; Close is idempotent, and
`Store.Flush`/`Store.Close` skip retired collections. `Store.Close` flushes
every remaining collection and closes the handle only when it owns it (the
default; `Config.SharedDB` or `SetOwnsDB(false)` for embeddings). Use
`Store.Closed()` to check the store state.

## Named vectors

One point can carry more than one embedding: a `title` vector and a `body`
vector, say. The default vector stays in `Vector`; the rest live in `Vectors`:

```go
err := col.Upsert([]vector.PointStruct{{
	ID:     "doc-1",
	Vector: []float32{0.1, 0.2, 0.3},                       // "default"
	Vectors: map[string]vector.Vector{
		"title":  {Dense: []float32{0.4, 0.5, 0.6}},
		"sparse": {Sparse: map[uint32]float32{7: 0.5, 2: 1.5}},
	},
	Payload: vector.Payload{"lang": "en"},
}})

hits, err := col.SearchVector("title", []float32{0.4, 0.5, 0.6}, nil, 10)
```

- `SearchVector` scores one dense name. `SearchVectorQuery` takes a whole
  `Vector`, so a query can be sparse (`{Sparse: map[uint32]float32{…}}`); sparse
  scoring is a dot product, a cosine similarity or a Euclidean distance over the
  union of indices, with a missing index counting as zero. `SearchVectors` and
  `SearchVectorQueries` take several queries with per-name weights and score a
  point with their weighted sum.
- A name is either dense or sparse: a stored named vector or a query that carries
  both parts is refused with `vector.ErrInvalidConfig`.
- The default name (`""` or `"default"`) uses the in-memory Flat/HNSW index; any
  other name scans the points the filter matches, so it is exact and costs one
  pass over them. The index covers the default vector only — indexing a named
  vector is not part of this API.
- Ordering follows the metric: descending for Cosine and Dot, ascending for
  Euclid, whose score is a distance. A point that has none of the queried vectors
  is not a hit.
- A point with named vectors is encoded with an optional tail after the classic
  layout, so a point that only has the default vector is byte-identical to a
  point written before named vectors existed, and `Vectors["default"]` is
  accepted as a synonym for `Vector`. The first named-vector write raises the
  collection to `CollectionFormatVersionNamed` (3); an older build refuses that
  revision instead of dropping the vectors it cannot decode.
- Names must be non-empty and may not start with `__` (reserved), and a dense
  named vector must match the collection dimension.
- `UpdatePayload` merges a payload patch without touching the vectors (a nil
  value removes the key), and `UpsertIfChanged` writes only when the stored
  `__content_hash__` differs from the one passed in — the idempotent ingestion
  path for a re-sync.
- Sparse vectors are stored and returned, but only the dense part is searched;
  `store/vector/doc` does not expose named vectors yet.

## Search

```go
hits, err := col.Search([]float32{0.1, 0.2, 0.3}, nil, 5)
for _, hit := range hits {
	fmt.Println(hit.ID, hit.Score, hit.Payload)
}
```

- `queryVector` must match the collection dimension.
- `topK` must be greater than zero.
- Results are ordered by relevance: descending for Cosine/Dot, ascending for
  Euclid.
- `ScoredPoint` carries `ID`, `Version`, `Score` and `Payload`.

HNSW search uses post-filtering: it over-fetches candidates, applies the
payload filter, then returns up to `topK` matches. The Flat index is exhaustive
and exact.

### Range search

`RangeSearch` returns every point within a distance instead of a fixed top-K:

```go
hits, err := col.RangeSearch(query, 0.25, filter)
capped, err := col.RangeSearchN(query, 0.25, filter, 100)
```

- `radius` is a distance in the collection's metric space: Euclidean distance,
  `1 - cosine similarity`, or `-dot` product. A negative radius is
  `ErrInvalidOptions`.
- `Score` is the same public score `Search` reports (cosine similarity, dot
  product, or Euclidean distance), and results are ordered the same way.
- The scan is exact for both index types: it evaluates the filter against every
  indexed point instead of walking the HNSW graph. That bounds the result set
  correctly for an open radius.
- A non-positive limit (`RangeSearchN`) returns every match; ties order by id.

### Vectors and custom scoring

`SearchWith` adds per-call options to `Search`:

```go
hits, err := col.SearchWith(query, filter, 10,
	vector.WithVectors(),
	vector.WithScorer(func(query, vector []float32) float64 {
		return customScore(query, vector)
	}),
)
```

- `WithVectors` populates `ScoredPoint.Vector` with a copy of the stored
  embedding. Without it the field stays nil, so a normal search allocates
  nothing extra.
- `WithScorer` replaces the final score (and the ordering) using
  `fn(query, vector)`; a higher score is better regardless of the metric.
- Candidate selection still uses the collection's index and metric, so filters
  and HNSW recall are unchanged.

### Facet counts

`FacetCounts` counts the string values of payload fields over the points that
match a filter:

```go
facets, err := col.FacetCounts(vector.FacetRequest{
	Fields:    []string{"kind", "lang"},
	Filter:    filter, // optional
	MaxValues: 10,     // 0 keeps every value
})
for _, f := range facets {
	fmt.Println(f.Field, f.Total, f.Values)
}
```

- Only string values are counted; missing keys and numeric values are skipped.
- Values are ordered by count descending then value, and `MaxValues` keeps the
  most frequent. `Total` is the number of matching points before truncation.
- Counts cover the filtered collection, not a previous search result. To facet
  a result set, pass a filter that selects it or count the result ids yourself.

## Explain

`Collection.SearchExplain` returns the same points as `Search` with the
collection metric and its score convention (`similarity` for Cosine and Dot,
`distance` for Euclid). A vector score is one metric value rather than a
per-term sum, so the explanation is the metric, not a term breakdown.

```go
points, err := col.SearchExplain(query, filter, 10)
for _, point := range points {
	log.Printf("%s: %s %.4f", point.ID, point.Formula, point.Score)
}
```

## Pagination

`ListPointsPage` returns points in ascending ID order with an opaque cursor.
The cursor carries the last ID and a fingerprint of the filter, so a cursor
from another filter is refused with `ErrCursorMismatch` and inserts or deletes
between pages do not duplicate or skip an ID.

```go
page, cursor, err := col.ListPointsPage(filter, 100, nil)
page, cursor, err = col.ListPointsPage(filter, 100, cursor)
```

## Filters

```go
filter := &vector.Filter{
	Must: []vector.Condition{
		{Key: "lang", Type: vector.MatchTypeExact, Match: vector.MatchValue{Value: "en"}},
		{Key: "year", Type: vector.MatchTypeRange, Range: &vector.RangeValue{GTE: 2020}},
	},
	MustNot: []vector.Condition{
		{Key: "status", Type: vector.MatchTypeExact, Match: vector.MatchValue{Value: "deleted"}},
	},
}

hits, err := col.Search(query, filter, 10)

matching, err := col.GetPointsByFilter(filter)
deleted, err := col.Delete(nil, filter)
```

Semantics:

- `Must`: every condition must match.
- `MustNot`: no condition may match.
- A missing payload key never matches.
- Numeric comparisons are type-agnostic: `int`, `int64`, `float32`, `float64`
  and unsigned integers compare numerically, so a filter built with `5` keeps
  matching after a round-trip that returns `int64`.

Condition types:

| Type | Uses | Behavior |
|------|------|----------|
| `vector.MatchTypeExact` | `Match.Value` | Equality (numeric types compared numerically) |
| `vector.MatchTypeRange` | `Range` | `GT`/`GTE`/`LT`/`LTE` numeric bounds |
| `vector.MatchTypePrefix` | `Match.Value` | String or byte prefix |
| `vector.MatchTypeContains` | `Match.Value` | Array/string containment |
| `vector.MatchTypeRegex` | `Match.Value` | Regex over strings or bytes |

An empty `Type` behaves like `MatchTypeExact`.

### Delete

```go
removed, err := col.Delete([]string{"doc-1", "doc-2"}, nil) // by ID
removed, err = col.Delete(nil, filter)                      // by filter
```

A non-empty `points` slice takes precedence; otherwise `filter` is used. If
both are empty, `Delete` returns an error. Storage is updated first, then the
in-memory index, keeping both consistent.

## Ownership scope

`CollectionOptions.Scope` (or `Config.Scope` as the default for every collection
the store creates) opts a collection into store-enforced ownership:

```go
col, err := store.NewCollectionWithOptions(vector.CollectionOptions{
    Name: "chunks", VectorLen: 768, Metric: vector.Cosine, Scope: true,
})

alice := vectorCtx // context carrying scope.Scope{Tenant: "acme", Subject: "alice"}
err = col.UpsertContext(alice, points)

hits, err := col.SearchContext(bob, query, nil, 10) // only what bob may read
```

- The ownership lives in the reserved payload keys `__tenant__`, `__subject__`
  and `__visibility__`. They are owned by the store: a caller payload that uses
  them is rejected, and the write path accepts only the values it stamped.
- `UpsertContext` stamps the ownership, keeping an existing point's owner and
  refusing to take over a point that belongs to another scope
  (`scope.ErrDenied`). `SearchContext`, `GetContext` and
  `GetPointsByFilterContext` return only the points the reading scope may see.
- Scoping is per call, so the context-less methods (`Upsert`, `Search`, `Get`,
  `GetPointsByFilter`) fail closed with `ErrScopeRequired` on a scoped
  collection. A scoped call without a context scope fails with
  `scope.ErrMissing`.
- `CollectionMeta.Scope` records the mode: reopening with the other mode fails
  with `ErrInvalidConfig`.
- The zero value leaves the collection byte-identical: no reserved payload keys
  and no metadata change.

## Expiry

`Collection.SetExpiry` writes a TTL into the reserved payload key
`__expires_at__`; `Expiry` reads it and `SweepExpired` deletes expired points.
`Search`, `SearchWith`, `RangeSearch`, `Get`, `GetPointsByFilter` and
`ListPoints` exclude expired points; `ForEachPoint` is the maintenance view and
still sees them. `Count`, facets and the index statistics include expired
points until a sweep.

The first expiry write upgrades the collection to format 2, which an older
build refuses to open. The expiry travels in the payload, so it survives
backup, export and reopen.

```go
err := col.SetExpiry("point-1", time.Now().Add(24*time.Hour))
removed, err := col.SweepExpired(time.Now(), 100)
```

## The live collection

`Store.Collection(name)` returns the live, in-memory collection for a name,
loading it from its persisted metadata and points when the store has not tracked
it yet. The result is the same `*Collection` the store keeps for searches and
flushes, so a write through it updates the index every reader sees instead of a
detached copy. Cluster replication uses it for exactly that reason.

## Store-level APIs

The `Collection` API is the usual entry point. The `Store` also exposes the
lower-level storage surface:

```go
err := vstore.EnsureCollection("documents")
names, err := vstore.ListCollections()
metas, err := vstore.ListCollectionMetas()
meta, err := vstore.LoadCollectionMeta("documents")

points, err := vstore.LoadCollection("documents") // map[string]*PointStruct
err = vstore.UpsertPoints("documents", points2)
err = vstore.DeletePoints("documents", []string{"doc-1"})
err = vstore.DropCollection("documents")
```

`ListCollections` excludes the internal metadata bucket. `LoadCollection`
returns an empty map for a missing collection. `DeletePoints` silently skips
IDs that do not exist and succeeds when the collection itself is missing;
`DropCollection` also succeeds when the collection is already gone.

## Compression

`Config.Compress` Zstd-compresses point blobs (including quantized payloads) and
collection metadata before sealing; `CompressLevel` and `MinCompress` tune it.
Point IDs and collection names are deterministic SIV names and are never
compressed. Reads auto-detect the envelope, so the compression setting can
change between opens, and rotation carries the codec.

## Quantization

Scalar quantization shrinks stored vectors from 32-bit floats to 8-bit
integers:

```go
vstore, err := vector.Open(ctx, bdb, vector.Config{
	Root:     [][]byte{[]byte("vec")},
	UseQuant: true, // nil Quantizer selects SQ8
})
```

`vector.NewSQ8Quantizer()` creates the default quantizer explicitly. The
quantization *mode* is persisted in collection metadata: reopening a quantized
collection without quantization, or a plaintext collection with quantization,
is rejected so vectors are never silently returned as `nil`. The quantizer
implementation itself is not recorded; use the same one for every process that
opens the collection.

SQ8 scales each vector to `[0, 255]` using its own min/max. Non-finite
components (`NaN`, `±Inf`) are stored as the vector minimum, so dequantizing
always yields finite values.

## Embedding model provenance

`CollectionMeta.Model` records the model id, dimensions, metric, normalization
and optional revision that produced the vectors. `SetModel` validates those
against the collection and saves them; `StalePoints` returns points whose
per-point stamp (`payload["__model__"]`) or inherited collection model differs
from a target. `Reembed` walks the stale points, writes the new vectors with the
target stamp, flushes in batches, and is resumable: a canceled pass leaves the
completed points current, so the next call skips them.

A collection opened with points from more than one model refuses `Search` and
`RangeSearch` with `ErrMixedModels` unless it was created or opened with
`CollectionOptions.AllowMixedModels` (persisted in the metadata). This makes a
half-finished re-embedding visible instead of silently ranking incomparable
vectors.

```go
model := vector.EmbeddingModel{ID: "openai:text-embedding-3-small", Dimensions: 1536, Metric: vector.Cosine}
report, err := col.Reembed(ctx, func(id string, old []float32) ([]float32, error) {
	return embedder.Embed(ctx, loadText(id))
}, vector.ReembedOptions{Model: model.ID, BatchSize: 64})
```

## Encryption

```go
vstore, err := vector.Open(ctx, bdb, vector.Config{
	Root:                   [][]byte{[]byte("vec")},
	Secret:                 key, // 32 bytes
	EncryptPoints:          true,
	EncryptPointIDs:        true,
	EncryptCollectionNames: true,
})
```

- `EncryptPoints` seals point blobs and collection metadata.
- `EncryptPointIDs` deterministically encrypts point IDs with AES-SIV. It also
  encrypts the stored point value, because that value contains the ID.
- `EncryptCollectionNames` deterministically encrypts collection bucket and
  metadata names. Listing still returns the logical names.
- Wrong mode returns `vector.ErrWrongMode`; a wrong key returns
  `vector.ErrAuthFailed`; a malformed key returns `vector.ErrInvalidKey`.
- `RotateAll` re-encrypts every collection and the marker, then adopts the new
  key. Run it with exclusive access, and call `VerifyAll` to confirm every
  point and metadata entry decrypts.

`ReEncryptCollection` is a partial rotation. It keeps the old key available in
the process and must be followed by `RotateAll` before closing the store. It
cannot run when `EncryptPointIDs` or `EncryptCollectionNames` is enabled,
because those physical names are derived from the master key; in that case it
returns `vector.ErrInvalidConfig`. Plaintext stores cannot be migrated in place.

See [Encryption](../../README.md#encryption) and [AGENTS.md](../../AGENTS.md#encryption-internals).

## Index persistence and rebuild

Opening an HNSW collection builds the graph one node at a time, which is the
expensive part of a reopen. A collection can keep an index snapshot instead, so
the topology and vectors are read back in one decode and the stored points are
attached without inserting a single node:

```go
col, err := vstore.NewCollectionWithOptions(vector.CollectionOptions{
	Name:      "docs",
	VectorLen: 768,
	Metric:    vector.Cosine,
	UseHNSW:   true,
	Index:     vector.IndexOptions{Persist: true, RebuildAfter: 10_000},
})
```

- `IndexOptions.Persist` keeps a snapshot. It is written by `Collection.Close`,
  by `Collection.CompactIndex` and by `RebuildIndex` with
  `RebuildOptions.Persist`. The setting is saved with the collection, so a
  reopen keeps it.
- `IndexOptions.RebuildAfter` rewrites the snapshot once that many index writes
  have been flushed, which is what a collection that writes continuously needs.
  Zero leaves the snapshot until the next `CompactIndex` or `Close`.
- The snapshot records a digest of the point set it was built from (the sorted
  id/version pairs). A snapshot that does not describe the stored points is
  stale, and opening ignores and deletes it instead of loading a graph that
  hides a newer point. A corrupt snapshot, or one written by another
  `vector.IndexFormatVersion`, is treated the same way: the index is rebuilt.
- `Collection.IndexStats` reports the index and the snapshot:

  ```go
  stats := col.IndexStats()
  // stats.Kind      "hnsw" or "flat"
  // stats.Points    points in the index
  // stats.Layers    depth of the HNSW graph
  // stats.Bytes     size of the persisted snapshot
  // stats.Stale     a write landed since the snapshot, or none exists
  // stats.Persisted the collection keeps a snapshot
  ```

- `Collection.CompactIndex` flushes the buffered writes and then writes the
  snapshot, so the two never disagree.
- `Collection.RebuildIndex` discards the index and rebuilds it from the stored
  points — the recovery path after a corrupt snapshot or a long run of deletes.
  It builds a fresh index and installs it only once it is complete, so a
  cancelled or failed rebuild leaves the collection serving the index it had.
- A flat collection keeps no snapshot: loading a flat index copies the points
  rather than constructing a graph, so a snapshot would cost bytes and save no
  work. `IndexStats` reports `Persisted: false` for it and `CompactIndex` is a
  no-op. `RebuildIndex` still re-reads the points.
- The snapshot lives in a reserved `__index__` sub-bucket of the collection
  bucket and is sealed like a point value. A point id may not be `__index__`;
  such an upsert fails with `vector.ErrInvalidConfig`. `RotateAll` drops the
  snapshot rather than re-sealing the graph: the next open rebuilds it.

## Persistence format

- Point values use the hand-written positional format in `store/vector/binary.go`.
  Payload keys are sorted, so identical points encode identically.
- Collection metadata stores the format version and schema fingerprints.
  Reopening detects a reordered or incompatible codec instead of misreading old
  blobs.
- Collections are buckets; each point is keyed by its ID.
- Search indexes live in memory. On open a collection loads the persisted
  snapshot when it describes the stored points, and otherwise rebuilds the index
  from them (see [Index persistence and rebuild](#index-persistence-and-rebuild)).
- The reserved `__index__` sub-bucket of a collection bucket holds the snapshot:
  `meta` describes it (format version, kind, metric, dimensions, HNSW parameters,
  point count, layers, digest) and `graph` is the encoded HNSW topology. Both are
  written in one transaction, so a crash leaves the previous snapshot or the new
  one, never a mixture. `docs/`-style point keys never collide with it.

## Errors

| Sentinel | Meaning |
|----------|---------|
| `vector.ErrClosed` | Operation on a closed store. |
| `vector.ErrStorageNotOpen` | Store has no underlying database. |
| `vector.ErrNilContext` | Nil context. |
| `vector.ErrInvalidConfig` | Invalid or inconsistent configuration. |
| `vector.ErrCollectionNotFound` | Collection bucket is missing. |
| `vector.ErrMetadataNotFound` | Collection metadata is missing. |
| `vector.ErrAuthFailed` | Ciphertext failed authentication. |
| `vector.ErrInvalidKey` | Missing or malformed key. |
| `vector.ErrWrongMode` | Store mode does not match the marker. |

## Performance

- Use HNSW for large collections; Flat search is exact but O(n) per query.
- Batch points in `Upsert`; the store merges writes up to the flush threshold
  into one transaction.
- Call `Flush` (or `Store.Close` with `Config.SharedDB`) before closing your own
  bbolt handle.
- Quantization trades recall for storage size; validate the trade-off on your
  data.
- Payload filters are applied after candidate retrieval in HNSW mode, so very
  selective filters may need a larger over-fetch or a Flat index.

## Related packages

- `vec/hnsw` — the vendored HNSW graph used by the HNSW index.
- `vec/hnsw/heap` — the heap used on the search hot path.

## License

MIT — see [../LICENSE](../../LICENSE). Start the whole-module tour at
[../README.md](../../README.md).
