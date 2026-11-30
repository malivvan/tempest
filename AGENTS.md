# AGENTS.md

This file is for contributors, reviewers and coding agents working on tempest.
User-facing documentation lives in [README.md](README.md); per-package guides
live next to their code (`store/record/README.md`, `store/fstree/README.md`, `store/series/README.md`,
`store/vector/README.md`). Keep it that way: do not recreate a
separate `docs/` tree.

## Repository map

| Package | Responsibility |
|---------|----------------|
| `github.com/malivvan/tempest` | Opens one bbolt file behind one optional password and the header secret, holds the store seed, and exposes `Record(path…)`, `Fstree(path…)`, `Series(path…)`, `Vector(path…)`, `Search(path…)`, `Graphs(path…)`, `Objects(path…)`, `Events()`, `Queues()`, `Flags()`, `LedgerFlags()` and `Meta()`. Extra path segments select a rooted view of an already-open store. `Rotate` adds, changes or removes the password. `HybridSearch` fuses the full-text and vector arms; `RegisterLink`/`Forget`/`Orphans` erase an entity across linked stores; `Stats`/`CheckQuota` report usage and check an opt-in byte quota. It also carries the retrieval helpers that are not a store: the rank fusion (`Fusion`, `Fuse`, `RRF`, `Weighted`) and the text splitter (`Split`, `WithProvenance`, `WindowFilter`, `ChunkOptions`). |
| `.../store/record` | Struct-to-bucket mapping, indexes, matchers, managed transactions, key/value access, and the registered binco serializers (with a deterministic fallback for unregistered types). |
| `.../store/fstree` | Named file systems implementing the `absfs` interfaces, with symlinks, snapshots, inode cache and chunked content. It also carries the content backends: `OSFS` (local disk), `HTTPFS` (serve over HTTP) and `S3FS` (S3-compatible object storage), all in-package. |
| `.../store/series` | Named time series with ordered scans, aggregation, labels and retention, plus the series-backed metrics sink used by `internal/raft`. |
| `.../store/vector` | Vector collections with Flat/HNSW indexes, payload filters and quantization. |
| `.../store/search` | Full-text indexes: BM25 ranking, word and CJK tokenizers, posting lists and corpus statistics. |
| `.../store/graphs` | Bitemporal property-graph store and the reusable graph core: `Store` keeps node/edge records and closed versions in its own root bucket, while `Graph` provides adjacency, traversal, counts, history/as-of/diff/purge, schema validation, PPR/community/degree/weighted-path analytics and the binco document interchange. |
| `.../store/system` | The plaintext header (store secret, optional Argon2id settings, canary, previous ledger identities), the rotation checkpoint, the per-store flag vocabulary and the derivation of every per-store key from the store seed. |
| `.../store` | Process-wide database manager: resolves a directory, reads or creates the password file (published atomically by link, `O_EXCL` fallback, mode 0600, never logged), and opens one handle. It sits next to the sub-store packages it opens. |
| `.../store/vector/hnsw` | The vendored HNSW graph implementation used by `vector`. |
| `.../store/vector/hnsw/heap` | The heap used on the HNSW search hot path. |
| `.../store/vector/doc` | Document-oriented facade over `vector`: id, content, embedding and string metadata; the collection dimension is taken from the first upsert. |
| `.../metrics` | Dependency-free observer interface and nil-safe metric helpers used by every store; a nil observer means no instrumentation. |
| `.../store/ledger` | Tamper-evident, append-only ledger log: signed, hash-linked events for every store write (record, file, series, vector, graphs, object, search), encoded with the package's deterministic positional event encoder. |
| `.../cluster` | Raft-backed cluster replication of a whole store: replicated command facades, snapshots, and the bolt-backed raft log/stable store it persists with (no raft-boltdb dependency). Reads default to the local replica; `ReadBarrier`/`Query` add `ReadIndex`/`ReadLeader`, which require the leader, confirm leadership with a quorum round-trip and wait for the entries committed before the read to be applied. |
| `.../store/events` | Append-only, sequenced event-stream store: named streams of framed entries with gap-free sequence numbers, replay from an acknowledged position, trimming, polling subscriptions, a sealed canary and rotation. |
| `.../store/queues` | Durable job and lease registry: named periodic jobs whose schedule, last run and next due instant persist, and an exclusive lease so exactly one worker runs a due job. The store holds state only; handlers are bound per process by `Register`. |
| `.../store/object` | Independent flat object store with buckets, path containment and atomic `Put`; works without the fstree store and migrates file-backed blobs explicitly. |
| `.../backup` | Content-addressed incremental snapshots, restore, retention and scheduling over an `ObjectStore`; manifests are hashed and verified before restore, and snapshot ids are time-sortable ULIDs generated in the package. The scheduler can be queue-backed (`Scheduler.Queue`), which makes the schedule durable and lets several processes run each interval exactly once. |
| `.../internal/compress` | The Zstandard value codec: pooled encoder/decoder and the self-describing `ZCMP` envelope. Not public API. |
| `.../fsutil` | The whole-object file-system abstraction behind fstree, its snapshots/walk helpers and the remote content targets, including the optional-capability interfaces a backend may implement. Public on purpose, so a caller implementing a content backend builds against the same types. |
| `.../internal/...` | The module-private core: the root bucket registry, the ownership scope, the Zstandard codec (`zstd`), shared bbolt helpers, AEAD primitives, Argon2id/BLAKE2b, the SLIP-0010/0021 derivations and CPU feature detection. Not public API. |

The stores are independent. The root package is a convenience composition,
not a required layer: each store can be opened directly with a caller-owned
`*bolt.DB` and its own 32-byte key.

`store/` holds only packages that implement a store: one that owns buckets and
is opened over the shared handle. Any other package goes flat at the repository
root when it is part of the public API (`fsutil`
for the file-system abstraction), or under `internal/` when it is not
(`internal`, `internal/compress`, `internal/tpm` and `internal/crypto` with its
`slip10`, `slip21`, `bip39` and `blake2b` sub-packages). Do not nest a helper
inside `store/` again.

## Architecture

### One file, one bucket per store

The root package creates one bbolt database with this top-level shape:

```text
system/                    header and rotation checkpoint
record/                    record store root bucket
fstree/                    fstree store root bucket
series/                    series store root bucket
vector/                    vector store root bucket
search/                    full-text store root bucket
graphs/                    property-graph store root bucket
object/                    flat object store root bucket
events/                    append-only event-stream store root bucket
queues/                    durable job and lease registry root bucket
ledger/                    ledger log (created only when ledger is enabled)
```

The names come from the `internal` registry (`internal.RECORD`,
`internal.FSTREE`, `internal.SERIES`, `internal.VECTOR`, `internal.SEARCH`, `internal.GRAPHS`,
`internal.OBJECT`, `internal.EVENTS`, `internal.QUEUES`, `internal.SYSTEM`, `internal.LEDGER`).
They are the persisted bucket names, so they are part of the on-disk format and do not change; the registry is
internal, but the strings are documented here for tools that read a database
directly. The store packages own no root name of their own. The no-argument
accessors use these buckets; passing explicit path segments selects a different
root.

`system/header` is the only record that must be read before any key exists: the
unencrypted secret, the optional Argon2id settings and the sealed canary, all in
one plaintext record. `system/pending_rotation` appears only while a password
change is in flight. See [Encryption internals](#encryption-internals) for the
key pipeline.

Each sub-store is opened under its own root bucket, so names cannot collide
with application buckets. A store used directly can choose any root path, or
the database root for backward compatibility with Storm-style layouts.

### record layout

Inside the configured root:

```text
User/                          one bucket per mapped struct
  <primary key>                encoded record value
  __metadata/
    schema                     type-layout fingerprint
    <field>                    auto-increment counters
    revision:<key>             8-byte per-record revision
    expiry:<key>               8-byte per-record expiry (UnixNano, sealed)
    deleted:<key>              8-byte soft-delete tombstone (UnixNano, sealed)
    schema_version             typed-migration version (8-byte, sealed)
  __tempest_index_<Field>/       list or unique index bucket
  __tempest_history__/<id>/<seq> recorded revisions (sealed)
__tempest_expiry_/             expiry index: expiry + type + key
__database/
  version                      "1.0.0"
  \x00__db_enc__                optional encryption marker (DENC)
```

- Records are keyed by their encoded primary key and stored with the registered
  `binco.Serializer[T]` output (or the deterministic fallback for a type without
  a registration).
- `__metadata` is created per mapped bucket and records the type-layout
  fingerprint. Opening a bucket with a different layout returns
  `ErrSchemaMismatch`; the positional encoding makes field order part of the
  format.
- Index buckets use the reserved `__tempest_index_` prefix. List indexes map
  value → primary keys; unique indexes enforce uniqueness.
- Field policies (`Config.Fields`, `Config.WithFieldPolicy`) are applied at the
  serializer seam: `node.marshal` redacts and seals on a copy of the struct, so `Save`
  never mutates the caller's value, and `node.unmarshal` unseals after decoding.
  A sealed field is stored as `"\x00tempest:sealed:v1:" + base64(AEAD)` under a key
  derived from the store secret (`tempest/db/field/v1`), independent of the
  store's value encryption, so a plaintext store can seal one field without
  becoming an encrypted store. Only `string` fields can be sealed or redacted;
  `Sealed && Indexable` and a sealed field without a secret are `ErrInvalidConfig`.
- `save` skips index maintenance for a field the policy keeps out of the indexes,
  and `Find` refuses such a field (and a sealed one) with
  `ErrFieldNotQueryable` rather than scanning a value the store cannot interpret.
- The policy digest lives in `__database/field_policy`; opening with a different
  policy set returns `ErrPolicyConflict` (there is no in-place re-policy). The
  ledger digest is computed from the policy-applied form — redacted values as
  stored, sealed fields as a stable marker — so a sealed plaintext never reaches
  the ledger. A store without policies keeps its byte-identical layout.

- `__database` holds the on-disk version and, when encryption is enabled, the
  `DENC` marker with its canary. Unknown versions return
  `ErrIncompatibleVersion`.
- Bucket names and the layout fingerprint remain readable even when record keys
  and values are encrypted.

`Attach` binds the same operations to a caller-owned transaction. It resolves
the store's root bucket in that transaction and never commits or rolls back.

### Ownership scope

`record.Config.ScopeFields` names the three string fields (tenant, subject,
visibility) that carry ownership on every mapped type. The other stores carry the
same ownership in the keys they own: `search` in the document record (`IndexMeta.Scope`),
`object` in the object record (`Config.Scope`) and `vector` in the reserved payload keys
`__tenant__`/`__subject__`/`__visibility__` with `CollectionMeta.Scope`
recording the mode. `vector` had no context in its API, so scoping uses the
context-aware entry points (`UpsertContext`, `SearchContext`, `GetContext`,
`GetPointsByFilterContext`) and its context-less methods fail closed with
`ErrScopeRequired`. The root wires all four through `Options.Scope`. Nothing new is stored:
the scope lives in the caller's own fields, so a store without `ScopeFields`
keeps its byte-identical layout. The enforcement points are `node.save` (stamp
from the context scope, preserve the owner on update, refuse to overwrite a
foreign record with `ErrScopeDenied`) and one read gate — `sorter.filter` — plus
`node.one`, `allByIndex`, `GetMany`, `Iterator.match`, typed `Get` and the
`Raw`/`RawEach` sample requirement. The predicate itself is `internal.Values`,
shared with the other stores; a scoped store forces a decode
so a key-only sink cannot skip it. Scoping is a per-open option: opening a
scoped store without `ScopeFields` (or `Config.Scope` for search/object) serves
unfiltered rows, so keep the option on every open. Invisible records read as `ErrNotFound`, never as
forbidden, so a scoped store cannot be used to probe another scope's IDs. Search
and object do the same (`ErrNotFound`/`os.ErrNotExist`). The predicate is shared
by every store, so one `scope.With` context drives a cross-store write.

### Header, secret, password and platform

A database has one unencrypted header and no credential records. Every
per-store key derives from one 32-byte store seed, and the seed derives from
the header secret plus two optional factors: the Argon2id-derived password key
and a platform secret sealed to the local TPM.

```text
system/header              plaintext: magic TEMP | version | flags | secret(32)
                           | salt + KDF costs (when a password is set)
                           | PCR list + sealed platform blob (when the platform
                             factor is set)
                           | sealed canary | previous ledger identities
system/pending_rotation    only while a factor rotation is in flight
```

- `tempest.Open` creates the header when the database has none: it generates a
  random secret, stores the Argon2id settings when `Options.Password` is set,
  seals the canary with the derived seed and writes the record. An existing
  database derives the seed from its header and verifies the canary, so a wrong
  password fails with `ErrInvalidPassword`.
- There is no username and no account record. A store has exactly one password,
  and it is optional: without one the seed derives from the public secret alone,
  which is obfuscation rather than confidentiality. A password can be added,
  changed or removed later with `Store.Rotate`.
- The platform factor is the second optional input: `Store.EnablePlatform`
  generates a 32-byte secret, shows it once as a 24-word BIP39 phrase and seals
  it to the TPM (`internal/tpm`). The header keeps only the sealed blob and the
  PCR binding, so the secret is never at rest in the clear. An open resolves it
  by unsealing, or from `Options.Platform.Recovery`/`RecoverySecret` when the TPM
  is gone, and a store that needs it and cannot get it fails with
  `ErrPlatformUnavailable`. `Store.ReSealPlatform` re-seals after a TPM change
  without touching the seed.
- Every sub-store still receives its own derived key, so a compromised store key
  does not open another store. `Store.Flags()` reports the encryption selection
  in the `EncryptAll`/`EncryptNone` vocabulary `Options.Encrypt` accepts.

### fstree layout

Each named file system is a bucket containing:

```text
state/        format version, the inode record format and the FENC marker
inodes/       encoded inode records (directory children, modes, sizes, times)
data/         file content (whole blobs, or symlink-free content when not chunked)
symlinks/     symlink targets
dirents/      optional per-entry directory keys
chunks/       optional independently sealed content chunks
```

- The root inode is inode 1. Directory inodes contain their children, so
  creating, removing or renaming an entry rewrites that directory's inode.
- File content lives in `data` unless chunked, in which case sealed chunks live
  in `chunks`. `Config.ChunkSize` selects chunking and implies content
  encryption.
- `state` records format version 1 and the `FENC` marker when the file system
  is encrypted. A mismatched marker or version fails the open instead of
  guessing.
- An inode record is a versioned binco encoding (`inodeRecordVersion = 2`):
  version byte, ino, mode, nlink, size, three timestamps, uid, gid, child count,
  then `name | ino` per child (`encodeInode`/`decodeInode` in
  `store/fstree/inode.go`). Directory inodes carry no children in the blob
  because entries live in `dirents`. An inode record with another version byte
  is refused with `ErrIncompatibleVersion` rather than being decoded with the
  wrong format. The inode layout is an independent axis from
  `fstree.FormatVersion`, the same way `state/contentTargets` and
  `state/contentGen` are.
- `state/contentTargets` holds the credential-free content layout when a
  filesystem outsources its content (`OpenWithContentTargets`). The layout is
  part of v1; `Store.Open` restores the backend, and a different layout is
  refused.
- `state/contentGen` names the live generation of the external content tree
  (`g1`, `g2`, …): the target-side name of a file is `/<gen>/<XX>/<inode hex>`.
  The record is absent for a filesystem that was never rotated, which keeps the
  original `/XX/<inode hex>` layout byte-identical. Content is sealed before it
  reaches the target, so `RotateAll` re-keys it instead of stranding it: every
  object is written into the next generation first, then the generation, the
  markers and all database values flip in one transaction, and only then is the
  previous generation dropped (best effort — a leftover object is unreferenced
  garbage and the next rotation overwrites the same paths). A failure or a crash
  before that commit leaves every object and the database on the current key, so
  the filesystem stays readable.
- Each `FS` maintains an inode cache (default 1000 entries, LRU eviction) for
  reads. The cache is not part of the persisted format.
- An in-memory `Snapshot` materializes inodes and content and releases the bbolt
  read transaction immediately, so it never pins the database mmap. Durable
  snapshots are a different thing: `Store.CreateSnapshot` persists one bucket per
  snapshot under `snapshots/` (inodes, the `dirents` directory index, symlink
  targets, the ordered content hashes per inode, and a sealed manifest), pins the
  chunks it references with `bumpChunkRef`. They need `Config.Dedup`
  (content-addressed chunks) and return `ErrSnapshotUnsupported` otherwise.
  `RestoreSnapshot` releases the live chunk references, restores the snapshot's
  state and takes its references again; `FileHistory` walks each snapshot's own
  directory index to report per-path versions; `PruneSnapshots` drops snapshots
  past their TTL and reclaims only the chunks nothing else uses. A directory inode
  carries no children, so a snapshot without the `dirents` copy would restore an
  unreadable tree — that is why the index is captured.

### series layout

Inside the configured root:

```text
__ts_meta__/                  series metadata, keyed by series name
  __rollups__/<target>        persisted rollup specifications
<series>/                     one bucket per series (name may be AES-SIV encrypted)
  <timestamp key>             point value
```

- Plain point keys are 8-byte big-endian `uint64(timestamp) ^ (1<<63)`, which
  sorts int64 timestamps chronologically. Values are the 8-byte IEEE-754 bits
  of the `float64`, or a sealed value when `EncryptValues` is enabled.
- With `BlockDuration`, points are grouped into blocks keyed by the block start
  timestamp. Each block is a binco summary followed by a binco point list, and
  the whole block is sealed once. Reads of a single point locate and open its
  block.
- `__ts_meta__` stores labels, retention policy and a live point count. The
  count lets `Count` and satisfied retention policies avoid decoding data.
- `EncryptSeriesNames` derives the physical bucket and metadata names with
  AES-SIV. The logical name is recovered when listing.
- A `TENC` marker and a version record live in `__ts_meta__`.

### vector layout

Inside the configured root:

```text
__collections_meta__/         collection metadata records
<collection>/                 one bucket per collection (name may be encrypted)
  <point ID>                  encoded StoredPoint (payload may hold __expires_at__)
  __index__/                  optional persisted index snapshot
    meta                      sealed description (format, kind, metric, dims,
                              HNSW parameters, points, layers, digest)
    graph                     sealed HNSW topology and vectors
```

- Point values use the binco-based positional format in
  `store/vector/binary.go` (fixed-width floats, sorted payload/named-vector
  maps). Payload keys are sorted so the encoding is deterministic.
- Each point carries a store-managed `Version`; caller-provided versions are
  not trusted.
- `CollectionMeta` persists the vector dimension, metric, index type, HNSW
  parameters, quantization mode, format version and schema fingerprints. A
  reordered or incompatible binary schema is rejected on load instead of
  silently reinterpreting old blobs.
- Point expiry lives in the reserved payload key `__expires_at__`. It is part of
  the single collection format, so a collection with expired points and one
  without share the same layout.
- `CollectionMeta.Model` and `AllowMixedModels` record embedding provenance; a
  re-embedded point carries `payload["__model__"]`. A collection with mixed
  model stamps refuses search unless it allows them.
- Search indexes (Flat or HNSW) live in memory. Opening a collection loads the
  persisted snapshot when it describes the stored points exactly, and otherwise
  rebuilds the index from them. The HNSW snapshot is a binco graph record with
  nodes and neighbors sorted by their encoded keys, so the same graph exports to
  the same bytes.
- An index snapshot is opt-in (`CollectionOptions.Index.Persist`, persisted as
  `CollectionMeta.IndexPersist`) and HNSW-only: a flat index is a copy of the
  points, so a snapshot would cost bytes and save no work. The snapshot names
  `IndexFormatVersion`; a mismatch, a corrupt `graph` or a digest that does not
  match the stored (id, version) pairs makes opening drop the snapshot and
  rebuild, so a stale graph can never hide a point written after it. `meta` and
  `graph` are written in one transaction, so a crash leaves one snapshot or the
  other. `Close`, `CompactIndex` and `RebuildAfter` write it; `RotateAll` drops
  it because re-sealing the graph costs more than rebuilding it. The reserved
  sub-bucket name is refused as a point id.
- `Upsert` updates the in-memory index immediately and appends to a buffer.
  When the buffer reaches `DefaultFlushThreshold` (64 points), the batch is
  written in one transaction; `Flush` forces the same path.
- A point may carry named vectors (`PointStruct.Vectors`). They are encoded as
  an optional, presence-tagged tail (sorted names, then a dense or sparse
  vector), so a default-only point carries no named section and
  `Vectors["default"]` folds into `Vector`; `StoredPoint.Named` carries them in
  memory. `SearchVector`/`SearchVectors` score by name and weight: the
  default name uses the index, every other name is an exact scan over the
  filtered points (the Flat and HNSW indexes cover the default vector only).
  Sparse vectors round-trip but only the dense part is scored.
- A `VENC` marker and canary live in the metadata bucket.

### search layout

Inside the configured root:

```text
<index>/
  __version__                8-byte format revision (1)
  __mode__                   plaintext encryption-mode bits
  __meta__                   document count, total length, K1/B, tokenizer,
                             analyzer name, text-retention and position flags
  docs/<id>                  document length and term frequencies, plus term
                             positions with Config.Positions and the text with
                             Config.StoreText
  terms/<term>               posting list (term keys may be deterministically encrypted)
__expiry__/at/<time><id>   expiry sweep index
__expiry__/byid/<id>       per-document expiry lookup
```

- Values (documents, posting lists and metadata) are sealed when value
  encryption is enabled; the root store follows `EncryptRecordValues`.
- Term keys are plaintext by default. `Config.EncryptTokens` encrypts them with
  AES-SIV, which hides the vocabulary but leaks term equality and result sizes.
- The tokenizer, the `Config.Analyzer` chain and the BM25 parameters are
  persisted and checked on reopen; a mismatch is `ErrInvalidConfig`. Only a
  non-default analyzer name is written, so a default index keeps its format 1
  metadata byte for byte.
- Expiry metadata, the analyzer name, retained document text, ownership scope and
  term positions are all part of the single index format. The persisted revision
  is `1`: an index written by another revision is refused with
  `ErrIncompatibleVersion`, so a build never serves expired documents unfiltered,
  scores terms a different analyzer produced, or answers a phrase query it cannot
  locate.
- `Index.Reindex` re-analyzes the retained text and rewrites every posting list
  in one transaction; it is the migration path after `AllowAnalyzerChange` and
  returns `ErrTextUnavailable` for an index created without `Config.StoreText`.
- `Upsert` removes the previous postings before adding the new ones and adjusts
  the document count and total length in one transaction.
- `Index.SearchQuery` runs a structured query: `Text` (analysed), `Terms`,
  `Prefixes`, `Phrases`, `Fuzzy`, `Boost`, `Require` and `Snippets`. The default
  is OR; `Require` makes it AND, so a document must satisfy every term, prefix,
  phrase and fuzzy constraint, and a constraint counts once per document however
  many terms it expanded to. A prefix expands against the terms bucket, so an
  index with `EncryptTokens` refuses it with `ErrPrefixUnavailable`; fuzzy
  expansion scans the same vocabulary and refuses with `ErrFuzzyUnavailable`. An
  empty query, an empty term, prefix or phrase, a negative boost or a fuzzy
  distance above 3 is `ErrQuerySyntax` rather than a silently broader search.
  The query path applies the same expiry and ownership gates as `Search`.
- Phrase matching reads the term positions a document stores when the index was
  created with `Config.Positions`: the doc record then carries the token ordinal
  of every occurrence (`pos`), and a phrase matches only where its terms are
  consecutive and in order. Without positions the query fails with
  `ErrPositionsUnavailable` instead of matching on terms alone; enabling
  `Positions` later covers documents written afterwards and `Reindex` (which
  needs `StoreText`) backfills the rest.
- Snippets are byte ranges of the indexed text (`text[Start:End] == Text`), so a
  caller highlights the original document. They need `Config.StoreText`
  (`ErrTextUnavailable`) and a tokenizer that reports byte offsets through the
  optional `SpanTokenizer` interface (`ErrSnippetsUnavailable`); both built-in
  tokenizers do.
- `SearchQueryPage` pages a structured query with a cursor that carries the last
  `(score, id)` pair and a fingerprint of the query, so a page never duplicates
  or skips a document and a cursor from another query is refused with
  `ErrCursorMismatch`.
- Every feature marker only ever raises the persisted revision (`raiseVersion`),
  so a later feature cannot lower the revision an earlier one wrote. Marker
  writes belong in the same transaction as the data that needs them.

### graphs layout

Inside the configured root, one bucket per graph:

```text
<graph>/
  nodes/<id>                    live node record
  node_versions/<version id>    closed node version
  edges/<id>                    live edge record
  edge_versions/<version id>    closed edge version
  __schema__/schema             optional schema contract (sealed)
  __prop_index__/<kind>/<key>                 declared property index
  __prop_index_entries__/<kind>/<key>/<value>/<id>   index entries
  __prop_index_by_id__/<kind>/<id>/<key>      per-record index bookkeeping
```

- Records are positionally encoded and sealed when value encryption is enabled; keys stay
  readable.
- The store keeps its own format version, mode marker and canary under the root
  bucket. Unknown versions fail closed.
- Property indexes are opt-in (`CreatePropertyIndex`). The declaration, the
  backfill from the live records and the format revision land in one
  transaction, and every later `PutNode`/`PutEdge`/`DeleteNode`/`DeleteEdge`
  maintains the entries inside its own transaction, so an index never disagrees
  with the data. A lookup without a declaration falls back to a scan and returns
  the same nodes.
- Index keys are the encoded scalar: booleans, strings, numbers as one ordered
  `float64` domain and instants as UnixNano, all tagged so the byte order is the
  natural order. That is what makes `RangeNodesByProperty` an index seek rather
  than a filter. Values without an order (maps, slices) are not indexable.
- Property indexes are part of the single graph-store v1. An encrypted graph
  refuses index creation with `ErrIndexEncrypted`: index keys would hold
  property values in the clear, which the sealed records deliberately hide.

### events layout

Inside the configured root (`internal.EVENTS`), one bucket per named stream:

```text
<stream>/
  \x00version                 8-byte format revision (2, plaintext)
  \x00mode                    encryption-mode bits (1 byte, plaintext)
  \x00canary                  sealed canary (encrypted stores only)
  \x00next                    8-byte next sequence
  \x00trimmed                 8-byte trimmed watermark
  \x01<8-byte seq>            entry frame: crc(4) | binco(at, kind, key, payload)
```

- Every metadata key starts with a NUL byte and every entry key with `0x01`, so a
  cursor never confuses them: the earlier `__mode__`/`\x00trimmed` names were
  eight bytes and collided with sequence keys.
- `Append` allocates the sequence inside the write transaction, so concurrent
  appends are gap-free and a rollback leaves neither an entry nor a hole.
  `WithTransaction` binds the store to a caller-owned transaction (outbox).
- A frame is compressed then sealed like any other value; the CRC is computed on
  the plaintext payload, so a plaintext store still detects a torn frame.
  `VerifyAll` re-reads every frame and `RotateAll` re-keys frames and canary.
- `Read`/`Range` return `ErrTrimmed` below the watermark; `Trim` drops a prefix;
  `Subscribe` polls the stream and forwards matches from an acknowledged
  sequence.

### queues layout

Inside the configured root, one record per job:

```text
\x00version                 8-byte format revision (1, plaintext)
\x00mode                    encryption-mode bits (1 byte, plaintext)
\x00canary                  sealed canary (encrypted registries only)
\x02<name>                  sealed job record: interval, last run, next due,
                            lease owner and expiry, run and failure counters
```

- Metadata keys start with a NUL byte and job records with `0x02`, so a job name
  can never collide with metadata.
- The record holds state only. `Register` persists the schedule and binds a
  handler in the running process; a reopened registry has the schedule but no
  handler until one is registered again.
- `RunDue` checks the due instant and claims the lease in **one** write
  transaction. That is what makes an exactly-once claim hold under a race: a
  worker that read "due" before another worker completed cannot claim the lease
  afterwards, because the completing worker already advanced the next due
  instant and cleared the lease.
- A missed interval results in one run, not a catch-up burst: the next due
  instant is recomputed from the run time. A failed handler still clears the
  lease and increments the failure counter, so the job can be retried.
- Records and the canary are sealed when `EncryptValues` is set; `VerifyAll`
  re-reads them and `RotateAll` re-keys them. The registry records its own
  format revision and mode byte, and refuses a mismatched mode or version.
- The root `Store` opens the registry as `Store.Queues(nil)` under the `queues`
  root bucket, with its own derived key (`tempest/queues/v1`) and encryption flag
  `EncryptQueuesValues`. It takes part in `Store.Rotate`, and the pending-rotation
  record carries its key like every other sub-store, so an interrupted rotation
  re-keys it too.
- `Export`/`Import` excludes the registry on purpose: the state is transient
  scheduling data, not application content.
- `backup.Scheduler` uses the registry when `Scheduler.Queue` is set: `Start`
  registers `RunOnce` as a job named `backup.snapshot` and drives `RunDue`, so
  the schedule survives a restart and two backup processes sharing the database
  run each interval once. Without a queue it keeps the plain in-process ticker.

### object layout

Inside the configured root, one bucket per logical object bucket:

```text
<bucket>/
  <key>                         sealed object record (content/metadata, size, SHA-256)
__chunks__/<sha256>             sealed chunk content for PutStream objects
__chunk_refs__/<sha256>         8-byte chunk reference count (plaintext)
```

- `Put` reads the complete reader before writing, so a failing reader leaves the
  previous content unchanged. `PutStream` chunks a reader in 1 MiB pieces and
  commits the object record last, so a failed stream also leaves the previous
  object. Keys are flat slash-separated names and a `..` segment is rejected.
- Chunked and whole-object content share the single object-store format, so a
  reader never mistakes a chunked object for an empty one.
- Records are sealed when value encryption is enabled; keys stay readable.
- Outsourced content is sealed before it reaches a target, in a self-describing
  envelope `CENC | version(1) | nonce || ciphertext || tag`. Like `ZCMP`, the
  marker is read per value, so content written before the store sealed its
  content still reads as the bytes the target received and a rotation seals it.
  An unknown envelope version fails with `ErrWrongMode`, and sealed content
  opened by a store without a key fails the same way. A plaintext store (no key)
  writes content verbatim.
- `Config.Content` outsources object bytes to **N targets** (`os`, `s3`, `http`),
  implemented in `store/object/targets.go` (`os` writes files, `http` speaks
  `PUT`/`GET`/`DELETE`, `s3` reuses `fstree.NewS3FS`). Placement is a stable
  FNV-1a hash of `bucket/key` modulo the target count, so appending a target
  never moves existing content. The record keeps the metadata in bbolt; only the
  bytes move, and the target-side key is stored in `record.Content`.
- The credential-free target list is persisted under `__content_targets__` in the
  object root and replayed on open. A store with outsourced content fails closed
  without it (`ErrContentTargetsRequired`) or with a different layout
  (`ErrInvalidConfig`). The outsourced layout is part of v1. Credentials are
  never persisted.
- `__content_gen__` names the live generation of the outsourced content tree.
  `RotateAll` re-keys it: each object is read from the target, opened, sealed
  with the next key and written under the next generation, then the records, the
  canary and the generation flip in one transaction and the previous generation
  is dropped best effort. A failure or a crash before that commit leaves the
  records, the content and the keys consistent on the old key.
- `PutStream` needs the bytes locally, so it returns `ErrContentOutsourced` on an
  outsourced store; `Put`, `Get`, `GetRange` and `Delete` all work against the
  targets. Outsourcing is rejected together with dedup, and with ownership scope
  for now.
- The store keeps its own format version, mode marker and canary. File-backed
  blobs live in `fstree`; moving one into the object store is a copy the caller
  performs with `Put`.

### Content targets (fstree and object)

Both content-carrying stores let a caller plug in an additional backend, and that
is a standing design requirement, not an implementation detail:

- `fstree.ContentFS` (`ReadFile`/`WriteFile`/`Remove`) is the file-system store's
  seam; `object.ContentSource` (`Put`/`Get`/`Delete`) is the object store's
  counterpart. Both are whole-object contracts over slash-separated keys, so one
  implementation can serve either store.
- Tempest ships `os`, `s3` and `http` targets for both. For `fstree` they are
  `OSContentFS(root, perm)`, `HTTPContentFS(baseURL, client)` and
  `FilerContentFS(filer)` (which adapts the in-package `*fstree.S3FS` and
  `*fstree.OSFS`); for `object` they are the `ContentTarget` kinds. A caller that
  needs another backend implements the interface and passes it in; it does not
  need a new release of this module, and `store/` gains no new package for it.
- Placement and the layout rule are shared: an outsourced store records its
  target layout in its own bucket, assigns content by a stable hash so appending
  a target never moves existing content, and refuses to open without the matching
  layout instead of serving empty content.
- A caller-supplied target cannot be serialised. Its *kind* is recorded, so the
  store still fails closed on a reopen, but the implementation must be supplied
  again on every open.
- Both stores seal content with their own key before it reaches a target, and
  re-key it on `RotateAll` by writing a new generation beside the live one. The
  generation is persisted (`state/contentGen` for `fstree`, `__content_gen__`
  for `object`), so a rotation can never overwrite the generation the live
  records still point at, and one commit is the single moment the new one
  becomes current.

### Encoding and codecs

Every persisted value is encoded with a **binco** serializer
(`github.com/malivvan/binco` v1.1.0). The generated files (`binco.gen.go`) are
committed; `binco.gen.go` is produced from `//binco:` directives with

```sh
go run github.com/malivvan/binco/cmd@v1.1.0 ./store/series   # and the other directed packages
```

- The encoding is positional and schema-driven: a payload carries values only,
  so field order is part of the on-disk format. Reordering a field is a format
  change and must bump the store's revision.
- Determinism is required for ledger digests, exports and byte comparisons.
  Generated serializers do not sort maps, so map-valued records are persisted
  as key-sorted slices or with a sorted-map serializer. `record`'s fallback
  encoder sorts map keys and uses positional struct fields.
- The record store is the one dynamic surface: `record.Config.Register[T]`
  installs the generated `binco.Serializer[T]` for a mapped type. A type
  without a registration is encoded by the deterministic fallback, which uses
  reflection but never JSON or MessagePack. Registered types take a
  reflection-free encode/decode path.
- Numbers that must stay exact use the dynamic union
  (`internal/binco.Any`), which keeps integral and floating values distinct.
- `time.Time` values that may be the zero value are persisted through a
  zero-preserving sentinel in the hand-written record/graph/object/queue
  codecs; the generated time codecs encode a Unix count and are used only where
  the zero time cannot occur.

The codec subpackages live under `github.com/malivvan/binco/pkg/` since
v1.1.0 (`pkg/values`, `pkg/varint`, `pkg/scalar`); generated code imports those
paths. The root `github.com/malivvan/binco` package keeps `Serializer`, the
error values and the encode/decode helpers.

`internal/raft` follows the same scheme for its RPC wire types: the directives
live in `config.go`, `log.go`, `configuration.go`, `messages.go` and `wire.go`,
the framing in `wire.go`, and the generated `binco.gen.go` is checked with the
module-internal `TMPDIR` recipe in the development workflow. The generator
registers types in file-name then declaration order, so a directed type must sort
after the types its fields use.

The non-record stores still encode their persisted values with the generated
serializers listed above; the graphs document interchange is binco too. JSON is
not used as a persistence format anywhere. The only remaining JSON-shaped
surfaces are caller data: an application can store arbitrary JSON in fstree or
object content, and the session examples do.

The following binary layouts stay hand-written on purpose; they are not value
serialization opportunities:

- **Keys and counters.** Record revisions, expiry and tombstone keys, event
  sequence keys and metadata counters, series point keys, search expiry keys,
  property-index keys, chunk-reference counters, inode numbers in `dirents`, and
  the 8-byte raft index/stable-store values. Their byte order is the lookup or
  range contract, so replacing them with a schema codec would break ordering.
- **Security framing.** `store/system/header.go`, the `DENC`/`FENC`/`TENC`/
  `VENC` markers, the `CENC` content envelope and the `ZCMP` compression
  envelope. These are versioned, authenticated layouts where every byte is
  checked by an existing invariant.
- **Single fixed-width values.** A non-block series point is exactly one
  big-endian float64 under an ordered timestamp key; the fixed width is what
  makes the point value indistinguishable from a torn record and keeps the hot
  path allocation-free.
- **Container framing.** Export frame lengths/checksums, event CRC prefixes and
  raft log keys are framing around a binco payload, not payload serialization.

Bucket and index keys are *not* encoded by the value serializer. `toBytes` gives
integers, unsigned integers and floats a fixed-width big-endian encoding whose
byte order matches their numeric order, and encodes `time.Time` as UnixNano, so
`Range` keeps working whatever serializer a caller registers. A typed nil
pointer encodes as an absent key.

### Compression and deduplication

Every sub-store can compress the values it writes. The codec lives in
`internal/compress` and is shared by all stores.

- **Envelope.** A compressed value is `ZCMP` magic, version 1, mode `0x01` (zstd),
  two reserved bytes, the big-endian original length and a zstd frame, in a
  16-byte header. Values that do not shrink are stored raw. `compress.Decode`
  passes a value through unless the magic is present, so the read path never
  depends on the reader's configuration. An unsupported version/mode or decoded
  length mismatch fails with `compress.ErrUnsupportedVersion`/`ErrCorrupt`.
- **Order.** Writers run `marshal → compress → seal`; readers run
  `open → decompress → unmarshal`. Never compress ciphertext. Keys, index
  values, deterministic SIV names, auto-increment counters, metadata markers and
  the canaries are never compressed.
- **Where the codec lives.** Each store's `encState` carries an immutable
  `*compress.Codec` (nil when compression is off). A state may exist for
  compression alone, so every `seal`/`open` helper checks `e.encrypted()`
  (`kc != nil`) rather than `e != nil`; marker/canary logic uses the same
  predicate. Rotation copies the codec into the next state.
- **Config.** `Config.Compress`, `Config.CompressLevel` and `Config.MinCompress`
  in every store; the root exposes `Options.Compression{Enable, Level, MinSize}`.
  Compression is write-time only and may be toggled between opens.

Deduplication is opt-in, content-addressed (SHA-256 of the plaintext) and gated
by the store's marker:

- `fstree` (`Config.Dedup`, root `Options.Dedup.FSTree`) implies chunked content
  and content encryption. Layout:

  ```text
  chunks/<sha256>       sealed chunk content
  chunkmap/<inode>      ordered hash list, 8-byte count + 32-byte hashes
                        (sealed when EncryptMetadata; zero hash = empty slot)
  chunkrefs/<sha256>    8-byte big-endian reference count (plaintext)
  ```

  A missing chunk-map entry or a truncated list means zero-fill, preserving the
  existing sparse-file semantics. Acquire/release and the inode update share one
  bbolt transaction. The layout is recorded in the `FENC` marker (dedup bit);
  a mismatch fails closed.
- `object` (`Config.Dedup`, root `Options.Dedup.Objects`) stores content under
  `__blobs__/<sha256>` with counts in `__blobs_refs__/<sha256>`; the record
  keeps only `{SHA256, Size}`. The mode byte records the layout.
- Records, series, vectors, search and graphs get compression only: their values
  are small and heterogeneous, and refcounting would cost more than it saves.

### Transactions and concurrency

bbolt provides one writer and many readers, and tempest follows that model:

- A `record.Store` is safe for concurrent use. CRUD operations use short
  transactions; `ReadTransaction` and `WriteTransaction` provide explicit
  callback boundaries.
- `Attach` lets a caller own the bbolt transaction and mix tempest operations
  with raw bucket writes. tempest never opens a nested managed transaction for
  an attached handle.
- `record.TransactionManager`, `fstree.Walk`, `series.Store`, and `vector.Collection` all use
  the same bbolt handle and therefore share the single-writer constraint.
- `Store.WriteTransaction`/`ReadTransaction` bind every sub-store to one
  caller-owned bbolt transaction. `fstree`, `series`, `vector` and `search` carry an
  optional `tx` field: when set, their `view`/`update` helpers execute against it instead of
  opening a managed transaction, and `WithTransaction` builds the bound view
  without tracking it in the parent. Rotation is rejected on a bound store
  (`ErrInTransaction`). Ledger events cannot be recorded inside the transaction
  (the recorder opens its own write transaction), so bound views receive a
  collecting sink and the root replays it after commit; `record.AttachWithLedger`
  provides the same for the record store. `vector` stages writes in its bound
  view and calls `AdoptTransaction` after commit to install the updated
  in-memory indexes, so no point is re-read. Write transactions are serialized
  by `Store.txMu`; nesting is unsupported.
- The root `Store` guards close against in-flight access with a read/write
  mutex. After `Close`, the sub-store accessors return `nil`.
- Vector writes are buffered; `Store.Close` flushes the vector store before
  closing the shared handle. When embedding `vector` with a shared handle, call
  `Flush` instead of `Close`, or call `SetOwnsDB(false)`.
- Contexts are checked at operation boundaries and loop checkpoints.
  Cancellation never interrupts a bbolt lock wait, a syscall, codec code, or
  an unreturned callback, and it never rewrites a committed write or a
  published read result.

### Buffering and fsync

Every bbolt commit is an fsync. tempest batches where it can:

- `record.WriteTransaction` groups entity operations into one write transaction.
- `series.Series.InsertMany` writes a batch in one transaction.
- `vector.Collection.Upsert` buffers points and flushes in batches.
- `fstree` merges the inode and content writes of a single `Write` into one
  transaction, and chunking avoids rewriting unaffected content.

### Durability and crash consistency

`tempest.Open` builds the handle's `bolt.Options` from
`tempest.DefaultBoltOptions`. This is what makes a default store safe to lose
power in; it is not a per-store setting and is not persisted.

| Field | Default | Reason |
|-------|---------|--------|
| `NoSync` | `false` | Each commit fdatasyncs the data pages, writes the meta page, then fdatasyncs again. After a crash the newest valid meta page wins and at most the uncommitted transaction is lost. |
| `NoGrowSync` | `false` | The file extension is truncated and synced before pages are written into it, so a crash cannot leave a mapped-but-unwritten tail (zero pages, SIGBUS). |
| `NoFreelistSync` | `false` | The freelist is written with the transaction that frees the pages. Reopen reads it instead of scanning the whole file, and freed pages are never reused without a durable record. |
| `PreLoadFreelist` | `true` | bbolt loads the freelist at open for a writable database regardless; stating it keeps the struct complete and the one-time open read explicit. |
| `FreelistType` | `bolt.FreelistMapType` | The array freelist degrades to a linear scan once a long-lived, frequently updated store fragments. The hashmap freelist keeps commits fast and does not change the durable format. |
| `Timeout` | `2s` | bbolt's zero value waits forever for the file lock; a stale second process must fail the open instead of hanging the caller. |
| `ReadOnly`, `Mlock` | `false` | The store must be writable, and pinning a growing database in memory is the caller's decision. |

`DefaultBoltOptions` sets every field explicitly, including the ones that stay
at bbolt's zero value, so a bbolt release cannot change tempest's behaviour
quietly:

| Field | Default | Reason |
|-------|---------|--------|
| `MmapFlags` | `0` | The OS default mapping is portable; `MAP_POPULATE` is Linux-only and only moves page faults to open time. |
| `InitialMmapSize` | `0` | The mapping grows on demand. Pre-sizing avoids read/write remap contention, but on Windows it resizes the file to that size immediately, so a default would impose an arbitrary size on every store. |
| `PageSize` | `0` | The OS page size, which bbolt also records in the file header. Overriding it changes the on-disk layout. |
| `MaxSize` | `0` | No cap: a cap turns "disk full" into an opaque write error and can leave a store that cannot grow. |
| `OpenFile` | `nil` | Selects `os.OpenFile`, so the mode passed to `Open` applies; callers can still inject their own file for tests. |
| `Logger` | `nil` | Selects bbolt's discard logger: tempest must not emit paths, keys or contents by default. |
| `NoStatistics` | `false` | Keeps `Stats` available; the cost is small next to sealing and fsync, and it is what makes write-latency regressions diagnosable. |

`DefaultBoltOptions` is a package-level `var`, not a function, so a caller that
opens a bbolt handle itself — to hand the same database to `record.Open`,
`fstree.Open`, `series.Open` or `vector.Open` — can reuse the same settings. It
is shared by every store in the process: treat it as read-only and copy it
before changing a field.

`tempest.Options` does not embed `bolt.Options`. `Options.BoltOptions`, when
set, is the base configuration (a zero `Timeout` still falls back to the
two-second lock timeout); otherwise `DefaultBoltOptions` is the base. It passes
through only `Timeout`, `InitialMmapSize`, `MaxSize`, `Mlock`, `NoSync` and
`Logger`; the zero value of each selects the base value, and
`Options.boltOptions` copies the base before applying them, so a shared or reused `Options` is
never mutated and a nil `Options` selects them all (the password still has to
come from somewhere, so nil fails with `ErrInvalidPassword`). A non-positive
`Timeout` falls back to the default, so bbolt's wait-forever is unreachable
through `tempest.Options`. Every other field — `NoGrowSync`, `NoFreelistSync`,
`FreelistType`, `PreLoadFreelist`, `MmapFlags`, `PageSize`, `OpenFile`,
`ReadOnly`, `NoStatistics` — always comes from `DefaultBoltOptions`; a caller
that needs to change one opens the handle itself. Setting `NoSync` (or, on a
hand-built handle, `NoGrowSync`/`NoFreelistSync`) to `true` deliberately weakens
the guarantees documented above.

Three caveats sit above the bbolt layer and are not fixed by these options:

- `vector.Collection.Upsert` acknowledges points that are still buffered in
  memory. They are durable after `Flush`, the flush threshold, or `Close`, not
  before. Callers that must not lose an acknowledged point flush explicitly.
- Ledger events are written in their own transaction after the data commit, so a
  crash can leave a committed write without its ledger event.
- bbolt does not fsync the parent directory when it creates a new database file.
  A crash immediately after the very first `Open` can lose the directory entry
  (and with it a store that was only just created).

### Compatibility and versioning

- The module requires Go 1.27.4 or later.
- The serialization migration is a clean break: every store that persisted a
  JSON or MessagePack value now writes revision 2. The exported constants are
  `record.Version` (`"2.0.0"`), `fstree.FormatVersion`, `series.FormatVersion`,
  `vector.CollectionFormatVersion`, `search.FormatVersion`,
  `graphs.FormatVersion`, `object.FormatVersion`, `queues.FormatVersion` and
  `ledger.FormatVersion`; `fstree.FormatVersion` and `series.FormatVersion`
  moved to 3 when their last hand-written value formats became binco, the
  others are 2, and `record.Version` is a string.
- `record.Version` is stored in `__database`. Opening a different version returns
  `ErrIncompatibleVersion`; file, series and vector likewise check their persisted
  revision on open and fail closed.
- Key derivation labels, canary domains and SIV name prefixes are also `/v1`,
  so keys and formats advance together. A future format change bumps the
  relevant constant and ships a compatibility path; unknown versions are never
  reinterpreted.
- The project was renamed twice: Harbor → eidos-db → tempest (current). This
  build is tempest, module `github.com/malivvan/tempest`, root package
  `tempest`, and the persisted identifiers follow it: derivation labels are
  `tempest/...`, and the schema bucket (`tempest.schema`), index sentinel
  (`tempest__ids`), index prefix (`__tempest_index_`), legacy graph buckets
  (`tempestNodeRecord`, …), vector payload key
  (now the binco dynamic payload key), export container (`tempest-export`) and the
  `tempest.db`/`tempest.key` defaults carry the new name too. Because a
  derivation label determines the keys it derives, a store written by eidos-db
  (or by the older Harbor) cannot be opened by this build, and its exports do
  not import directly. This is a deliberate break; do not reintroduce the old
  strings.
- Encryption markers are versioned (`DENC`, `FENC`, `TENC`, `VENC`), and the
  sealed canary binds the mode flags. Compression is self-describing and does
  **not** bump any format or marker; dedup appends a flag to the existing
  `FENC` marker and the object mode byte and must fail closed on mismatch.
- Vector schema fingerprints detect a reordered or otherwise incompatible
  point codec.
- There is no plaintext ↔ encrypted in-place migration; use `Export`/`Import`
  or rotate through sub-stores opened with caller-managed keys.

## fsutil

`fsutil` is the vendored abstraction layer behind `fstree`,
`fstree.Snapshot`, and `fstree.Walk`/`FastWalk`. It is internal: other modules cannot
import it. The external-content hook is not part of it: `fstree.ContentFS` is an
exported whole-object interface using standard library types only. The old
per-package absfs Markdown documents were consolidated into this section and
the user-facing path/thread notes in
[README.md](README.md#the-absfs-interface-and-paths); keep both in sync when
changing the interfaces.

### Interfaces

`absfs` defines four file-system interfaces and a small file hierarchy.

```go
type Filer interface {
	OpenFile(name string, flag int, perm os.FileMode) (File, error)
	Mkdir(name string, perm os.FileMode) error
	Remove(name string) error
	Rename(oldpath, newpath string) error
	Stat(name string) (os.FileInfo, error)
	Chmod(name string, mode os.FileMode) error
	Chtimes(name string, atime, mtime time.Time) error
	Chown(name string, uid, gid int) error

	// io/fs compatibility
	ReadDir(name string) ([]fs.DirEntry, error)
	ReadFile(name string) ([]byte, error)
	Sub(dir string) (fs.FS, error)
}

type FileSystem interface {
	Filer
	Chdir(dir string) error
	Getwd() (dir string, err error)
	TempDir() string
	Open(name string) (File, error)
	Create(name string) (File, error)
	MkdirAll(name string, perm os.FileMode) error
	RemoveAll(path string) error
	Truncate(name string, size int64) error
}

type SymLinker interface {
	Lstat(name string) (os.FileInfo, error)
	Lchown(name string, uid, gid int) error
	Readlink(name string) (string, error)
	Symlink(oldname, newname string) error
}

type SymlinkFileSystem interface {
	FileSystem
	SymLinker
}
```

`ReadOnlyFiler` and `WriteOnlyFiler` are the minimal one-file interfaces used
by wrappers. `Separator` is always `/` and `ListSeparator` is always `:`,
regardless of the host OS.

### File hierarchy

- `UnSeekable`: `Read`, `Write`, `Close`, `Stat`, `Readdir`, `Sync`, `Name`.
- `Seekable`: `UnSeekable` plus `Seek`.
- `File`: `Seekable` plus `ReadAt`, `WriteAt`, `WriteString`, `Truncate`,
  `Readdirnames`, `ReadDir`, and the other convenience methods.
- `ExtendSeekable(Seekable) File` adds the higher-level methods by composing
  `Seek`, `Read`/`Write`, and `Readdir`; use it when a backend can only provide
  the minimal seekable file.

### ExtendFiler and optional interfaces

`ExtendFiler(Filer) FileSystem` wraps a minimal `Filer`, keeps a per-instance
current working directory, and supplies:

- `TempDir()` → `/tmp` for virtual file systems.
- `Chdir`/`Getwd` backed by the wrapper's `cwd`.
- `Open` (`O_RDONLY`), `Create` (`O_RDWR|O_CREATE|O_TRUNC`, `0666`).
- `MkdirAll`, `RemoveAll`, `Truncate`.

Relative paths are converted to absolute paths with the wrapper's `cwd` before
they reach the `Filer`, unless the `Filer` implements `dirnavigator` and
handles relative paths itself. `Filer` implementations therefore only need to
accept absolute paths.

A `Filer` can override any default by implementing one of the optional
interfaces: `opener`, `creator`, `mkaller`, `remover`, `dirReader`,
`fileReader`, `subber`, `dirnavigator`, `temper`, `truncater`, or
`symlinker`. `ExtendFiler` uses type assertions once per call; a missing
interface gets the default implementation. `FilerToFS` builds a read-only
`fs.FS` view rooted at a directory.

### Implementer contracts

- **OpenFile**: support `O_RDONLY`, `O_WRONLY`, `O_RDWR`, `O_CREATE`,
  `O_APPEND`, `O_TRUNC`, `O_EXCL`, `O_SYNC`. Return `os.ErrExist` for
  `O_CREATE|O_EXCL` on an existing file, `os.ErrNotExist` when the file is
  missing and `O_CREATE` is unset, and apply `perm` when creating.
- **Mkdir**: create only the final component; return `os.ErrNotExist` when the
  parent is missing, `os.ErrExist` when the entry exists, and fail if the entry
  is a file.
- **Remove**: remove a file or an empty directory; return an error for a
  non-empty directory and `os.ErrNotExist` for a missing path. Recursive
  removal belongs to `RemoveAll`.
- **Rename**: rename or move files and directories within the file system;
  return `os.ErrNotExist` for a missing source or parent, and document the
  platform-specific replace behavior.
- **Stat**: return an `os.FileInfo` with name, size, type/mode bits, mod time
  and `IsDir`; follow symlinks; return `os.ErrNotExist` when absent.
- **Chmod**: change permission bits; return `os.ErrNotExist` when absent.
  Permission support is advisory for virtual/cloud backends.
- **Chtimes**: update access and modification times; return `os.ErrNotExist`
  when absent. A backend may support only modification time.
- **Chown**: change uid/gid; `-1` leaves that value unchanged; return
  `os.ErrNotExist` when absent. Virtual backends may no-op or return an error.
- **ReadDir**: return entries sorted by filename; return `os.ErrNotExist` when
  absent and an error when the path is not a directory. Entries implement
  `Name`, `IsDir`, `Type` and `Info`.
- **ReadFile**: read the entire file; return `os.ErrNotExist` when absent and
  an error for a directory.
- **Sub**: return a read-only `fs.FS` rooted at an existing directory;
  relative names use `fs.ValidPath`; return `os.ErrNotExist` or a
  not-a-directory error when appropriate.

Use standard `os` errors (`ErrNotExist`, `ErrExist`, `ErrPermission`,
`ErrInvalid`, `ErrNotSupported`) and wrap backend-specific failures with
`%w`. Be consistent: `Stat`, `Remove`, `Rename`, `Chmod`, `Chtimes` and
`Chown` return `os.ErrNotExist`; `OpenFile` distinguishes missing files from
`O_CREATE`; `Mkdir` distinguishes existing directories from missing parents.

### Path rules

- Every absfs path is Unix-style and slash-separated, on every platform.
- Windows drives use `/c/`, `/d/`, etc.; UNC paths use
  `//server/share/path`. Upstream `osfs` converts these to native paths.
- A path starting with `/` (or `\`) is virtual-absolute and portable.
- Use `path.Join`/`path.Clean` for virtual paths. Use `filepath` only when
  bridging to a native OS API, because `filepath.Join` may introduce `\`.
- `Filer` methods receive absolute, ideally cleaned paths. Still validate and
  clean defensively before touching storage.
- `Sub` and `FilerToFS` must enforce `fs.ValidPath` and must not allow `..` or
  absolute names to escape the subtree.
- Upstream `osfs` provides the conversion helpers `ToNative`/`FromNative`,
  drive helpers (`GetDrive`, `SplitDrive`, `SetDrive`, `JoinDrive`), UNC
  helpers (`IsUNC`, `SplitUNC`, `JoinUNC`) and validation helpers
  (`ValidatePath`, `IsReservedName`). They are external osfs utilities, not
  part of this module.
- The historical `WindowsDriveMapper` build-tag pattern is obsolete: upstream
  `osfs` now handles `/c/...` internally. Do not reintroduce that wrapper in
  this module; use the `/c/...` convention directly.

Platform summary:

| Operation | Unix | Windows |
|-----------|------|---------|
| `Separator` / `ListSeparator` | `/` / `:` | `/` / `:` |
| `Getwd()` | `/home/user` | `/c/Users/user` |
| `TempDir()` | `/tmp` | `/c/Users/user/AppData/Local/Temp` |
| `Open("/foo")` | `/foo` | current drive, `C:\foo` |
| `Open("/c/foo")` | `/c/foo` | `C:\foo` |

### Security

- Reject empty paths, NUL bytes and traversal that escapes the configured root.
  Callers may pass a root-relative path; a `Filer` must not let `..` climb above
  its logical root.
- Permissions are advisory: enforcement depends on the backend. Do not rely on
  `Chmod` for isolation.
- The abstraction layer does not encrypt data and does not ledger operations.
  Encryption belongs to the tempest stores (`record`, `fstree`, `series`, `vector`); the
  `fsutil` layer must remain a transparent pass-through.
- Apply resource limits where untrusted paths or sizes are accepted; do not log
  file contents, credentials or keys.
- Permission constants are security-relevant. `OS_ALL_RWX` must be `0777`; a
  historical bug produced `0776` and is covered by tests. Keep such constants
  covered.
- Only the latest release is supported. Security fixes are released as new
  tags; report issues privately to the maintainers with the affected path,
  reproduction steps and impact. Do not open a public issue first.

### Thread safety

The generic `ExtendFiler` wrapper is **not** goroutine-safe: it mutates a
per-instance `cwd`. Safe patterns:

1. One wrapper per goroutine.
2. Use absolute paths only on a shared wrapper.
3. Guard `Chdir` plus relative-path operations with a mutex.

The concrete `*fstree.FS` serializes its own cwd and inode mutations, but callers
should still prefer absolute paths for shared instances. Individual `File`
values should be used by a single goroutine unless the implementation
explicitly documents otherwise.

### Composition and testing

- absfs is designed for layering: base/root constraints, copy-on-write
  overlays, read-only wrappers and cache-on-read wrappers all implement
  `Filer`/`FileSystem` and delegate to the layer below.
- Upstream implementations (`osfs`, `memfs`, `basefs`, `rofs`, `cowfs`,
  `corfs`, `s3fs`, `sftpfs`) are external projects and are not dependencies of
  this module. In this repository the concrete implementations are `*fstree.FS`,
  `*fstree.Snapshot`, and the in-package `*fstree.OSFS`, `*fstree.HTTPFS` and `*fstree.S3FS` backends.
- Test implementations through the interfaces: basic file/directory
  operations, error conditions (`ErrNotExist`, `ErrExist`, `ErrPermission`),
  `ExtendFiler` defaults, `Sub`/`io/fs` views, and concurrent access. Use
  `testing/fstest` for `io/fs` conformance where applicable.
- Keep compile-time assertions for the interfaces a type claims to implement
  (for example `var _ absfs.FileSystem = (*Snapshot)(nil)`).
- Performance guidance: batch directory reads, cache stable stat results with
  invalidation, and pool large temporary buffers; keep the wrapper pass-through
  paths allocation-light.

### User-facing practices

- Accept `absfs.FileSystem`/`Filer` interfaces in APIs rather than concrete
  types.
- Always close files; check errors; use `MkdirAll` before creating nested
  files; call `Sync` for data that must be durable.
- For an atomic write, write a temporary sibling, `Sync`, close it, then
  `Rename` it into place.
- Copy files with `io.Copy` between `Open` and `Create`; walk trees with
  `fstree.Walk`/`FastWalk` for `Filer` values, or `fs.WalkDir` for read-only
  `io/fs` views.
- `ReadDir`, `ReadFile` and `Sub` follow `io/fs`; `Sub` is read-only.

## Encryption internals

The user-facing flag table, opening-mode errors, rotation guide and threat
model live in [README.md](README.md#encryption). This section documents the
implementation contracts that must not drift.

### Key derivation

A tempest password never reaches the database, and a store without one derives
everything from the public header secret. The hierarchy is:

```text
optional password                      optional platform secret
   │  Argon2id(header salt, costs)        │  TPM-sealed blob, or the BIP39
   ▼                                      │  phrase that reproduces it
password key (or empty)                   │  platform secret (32 B)
   └──────────────┬───────────────────────┘
                  ▼
header secret (random 32 B, plaintext, once per database)
   │  HKDF-SHA256(secret, salt = mode byte || present factors)
   ▼
store seed (32 B)
   └── system.DeriveFromSeed
        ├── SLIP-0021 tempest/<store>/v1 → per-store AEAD key
        └── SLIP-10  m/0'                → the ledger identity
```

- `system.DeriveStoreSeed` is the only place the inputs meet. The HKDF salt
  starts with a mode byte (`0x01` password, `0x02` platform, `0x03` both)
  followed by each present factor, so the four combinations derive four
  different seeds. It is the only derivation that changes when a factor changes,
  which is why a rotation re-derives every store key.
- The header's salt and cost parameters are public: they are needed before the
  password key exists. They are stored only when the store has a password.
- A wrong password yields a different seed, so opening the sealed canary fails
  with `crypto.ErrAuthFailed`, which surfaces as `ErrInvalidPassword`:
  authentication and decryption are one operation. A passwordless store
  verifies the canary with the seed derived from the secret alone, so a store
  that expects a password cannot be opened without one.
- Deterministic AES-SIV domains bind the store and the sub-domain:
  `tempest/<store>/siv/<domain>/v1`.
- Temporary byte slices are wiped after use. The password is a Go string and
  cannot be reliably wiped from memory; keep it out of long-lived state.

### KDF parameter sets

| Set | Time | Memory | Threads | Use |
|-----|------|--------|---------|-----|
| `FastKDF*` | 1 | 64 MiB | 1 | Tests and short-lived development data only |
| `DefaultKDF*` | 3 | 64 MiB | 4 | New stores |
| `StrongKDF*` | 4 | 256 MiB | 8 | High-value secrets on capable hardware |

Partial KDF settings are rejected. The reader validates the persisted
parameters before deriving a key, and caps them at `t=100`, `m=1 GiB`,
`p=64`, with `m >= 8*p`, so a tampered header cannot force an unbounded
Argon2id allocation.

### Authentication and the canary

There is no credential registry. The header carries one canary sealed with a
key derived from the store seed, and its plaintext records whether the store
expects a password:

- `system.SealStoreCanary` seals `tempest/store/v1/0x00`, `/0x01` (password),
  `/0x02` (platform) or `/0x03` (both), so a canary cannot be replayed under a
  different combination of factors, and a store that requires the platform
  factor cannot be opened by leaving it out.
- Opening the canary proves the supplied password (or its absence) derives the
  expected seed; a failure is `crypto.ErrAuthFailed` and the open returns
  `ErrInvalidPassword`.
- A plaintext store is still protected by its password when it has one: the
  password gates the seed, and the seed keys the sub-stores. A passwordless
  store's seed is derivable from the file, which the header documents as
  obfuscation rather than confidentiality.

### Ciphertext format

- Each sealed value is `nonce || ciphertext || tag`, where the nonce is 12
  random bytes and the tag is 16 bytes. The nonce is generated per write.
- Empty plaintext is still sealed. An empty payload at rest is rejected rather
  than treated as an empty plaintext, so truncating a value to zero bytes
  cannot bypass authentication.
- Deterministic AES-SIV is used where a value must be looked up or listed by a
  hidden name: encrypted index keys, primary keys, series names, collection
  names, point IDs, and key/value keys.
- Every store writes an unencrypted marker that records its encryption mode.
  Encryption is a per-open choice, not a persisted store flag; the sub-stores
  write their own versioned markers (`DENC`, `FENC`, `TENC`, `VENC`) and a
  mismatch fails the open.

### Store-specific implementation behavior

#### record

`EncryptRecordKeys` makes exact lookups work over ciphertext but destroys meaningful
ordering. Ordered and prefix lookups return `record.ErrEncryptedOrdering` instead of
returning wrong results. The three options — a plaintext order index, an
open-time in-memory ordered map, or order-preserving encryption — are weighed in
[README.md](README.md#ordered-queries-under-encryption). This release keeps the
fail-closed behaviour; option 2 is the planned path because it needs no format
change. Do not add OPE without a security review. `EncryptRecordValues` seals record and key/value values;
`EncryptRecordMetadata` seals auto-increment counters. Bucket names and the
layout fingerprint stay readable.

#### fstree

`Config.ChunkSize` enables chunked content encryption and implies
`EncryptContent`. A positive chunk size splits content into independently
sealed chunks of that many plaintext bytes, so a write or truncation only
rewrites the affected chunks. Without chunking, the whole file is one sealed
blob and every write re-seals all of it. `EncryptMetadata` seals inode blobs,
hiding names, modes, sizes and times.

#### series

`Config.BlockDuration` groups points into sealed blocks. It enables encryption
on its own (so `Config.Secret` is required) and is strongly recommended for
high-volume encrypted series: a block is sealed and opened once instead of once
per point. `EncryptSeriesNames` encrypts physical bucket and metadata names with
AES-SIV while listing still returns logical names.

#### vector

`EncryptPointIDs` encrypts point IDs and the stored point value (which contains
the ID). `EncryptCollectionNames` encrypts collection bucket and metadata names.
`EncryptPoints` seals point blobs and collection metadata. Quantized vectors are
sealed like any other point data.

### Rotation internals

Key rotation rewrites existing data under a new raw 32-byte key. The store's
`Keychain` writes with the primary key and tries fallback keys in order when
decrypting; `Config.SecretFallbacks` on every store exposes that so a partition
rotation can read a store that is mid-switch. Fallbacks cover *values* only: SIV
names (`openKey`/`sealKey`) are derived from the primary key alone. Per-entity rotation installs the new key while keeping the previous
keys as fallbacks and deliberately leaves the marker under the current key;
the store is only self-consistent for a fresh process after `RotateAll`.

Full rotation (`record.ReEncrypt`/`RotateAll`, `fstree.RotateAll`, `series.RotateAll`,
`vector.RotateAll`, `search.RotateAll`, `graphs.RotateAll`, `object.RotateAll`)
rewrites data atomically within the store, adopts the new key, and drops the old
one. It requires exclusive access. `VerifyAll` re-reads every
value and fails with the authentication sentinel if any value does not decrypt.

Partial rotation (`fstree.ReEncryptFS`, `series.ReEncryptSeries`,
`vector.ReEncryptCollection`, `search.ReEncryptIndex`, `graphs.ReEncryptGraph`,
`object.ReEncryptBucket`) must be followed by `RotateAll` before close. It cannot
run when deterministic names are encrypted (`series.EncryptSeriesNames`,
`vector.EncryptPointIDs`, `vector.EncryptCollectionNames`, `search.EncryptTokens`),
because the physical names are derived from the store key; those paths return
`ErrInvalidConfig` rather than leaving the database unrecoverable. `VerifyAll`
exists on every store and reports `crypto.ErrAuthFailed` for a value that does
not decrypt.

There is no plaintext ↔ encrypted in-place migration. Export and re-import.

### Security invariants

- The header secret, salt, KDF parameters, PCR list and sealed platform blob are
  public; the seed they derive is the only secret, and a store with neither
  factor has no secret at all.
- The platform secret is never written in the clear. It exists as the TPM-sealed
  blob and as the one-time BIP39 phrase, which is the same 256 bits: treat the
  phrase as the key it is, and never store it.
- A sealed blob without PCR binding unseals on any boot of that machine, so its
  factor is possession of the machine, not measured-boot integrity. Do not
  document PCR binding as protection a blob does not have.
- The sealed header canary is the authentication primitive. Never weaken it
  without versioning the on-disk format, and keep the factor bits bound into the
  canary plaintext.
- A sealed empty value is distinguishable from an empty payload at rest.
- Deterministic encryption is only used for values that must be looked up by
  ciphertext; never use it for free-form data with low entropy unless the
  leakage is acceptable.
- Metadata leakage (bucket structure, counts, sizes, timestamps) is documented
  in [README.md](README.md#threat-model). Do not add stronger claims to docs.
- The root package derives keys from the secret and the two optional factors and
  rotates them with `Store.Rotate` (see "Factor rotation" below); raw-key
  rotation stays a sub-store operation because the root can only reopen what a
  factor change re-derives.

### Factor rotation

`Store.Rotate(ctx, RotateOptions{CurrentPassword, NewPassword, KDFTime, KDFMemory, KDFThreads, Platform, PlatformSecret, Verify})`
adds, changes or removes the store's password and its platform factor. It takes
`txMu` with `TryLock` (refusing inside a transaction with
`ErrRotateInTransaction`), proves the current factors against the header canary,
and — with `Verify` — runs `VerifyAll` on every encrypted sub-store before
anything is rewritten.

A factor change re-derives the store seed, so every encrypted sub-store is
re-keyed; the header secret itself does not change. `RotateOptions.Platform`
adds the factor (generating and sealing a secret, and handing the phrase to
`Mnemonic`) or removes it, and `PCRs` re-seals under a new binding. Two cases
skip the re-key because the seed does not move: a seal-only change (the same
secret under a new PCR binding, or a recovered secret), and a rotation that
repeats the current password, which keeps its salt and costs.

1. `system.WritePendingRotation` stores the next header plus both seeds, each
   sealed under the other seed's canary key.
2. `rekeyAllStores` rewrites every encrypted sub-store from the old key set to
   the new one. Each store is probed by opening it with the new key and
   verifying every value, so a resumed rotation leaves an already-rewritten
   store alone; `fstree` and `search` keep no store-level canary, which is why
   the probe verifies instead of trusting the open.
3. The new header is written, the checkpoint is deleted, and the process
   re-derives the key set and reopens its sub-stores.

A failure after step 1 leaves `ErrRotationIncomplete`: reopening the database
with either the old or the new factors finds the checkpoint, finishes the
re-key and commits the pending header, so no factor combination is ever
stranded. The
ledger identity derives from the seed, so a rotation re-signs with a new key;
the header's `PreviousIdentities` keeps earlier events verifiable.

### Quotas and export containers

`Quota.Enforce` makes `Store.WriteTransaction` measure the transaction's own
per-bucket usage (`checkQuotaTx`, shared with `Store.Stats`) after the callback
and the staged vector flush, so the write that would cross a limit rolls back
with `ErrQuotaExceeded`. Direct sub-store writes are not intercepted.

The export container is version 1 (`exportVersion`, not a store format): a
header, one framed section per store (`section.begin`/`section.end` with a
per-section record count and SHA-256), and a footer with the payload checksum
and the section manifest. `ExportFile` writes it atomically and, with
`ExportOptions.Resume`, copies the completed prefix verbatim
(`readResumeState` verifies each completed section), drops a partial section
and exports the rest under the same export id. `Export` (writer-based) omits the
export id so it stays byte-deterministic. Import accepts version 1 and 2 and
verifies every section before applying its records.

### Application schema migrations

`Store.Migrate` applies a `MigrationSchema` of ordered `Step`s inside one
`WriteTransaction`; the application version lives in its own top-level
`tempest.schema` bucket (8-byte big-endian), not in the system header, so
existing stores keep opening. Steps must be contiguous, end at
`MigrationSchema.Version`
and be deterministic/idempotent. A newer stored version fails with
`ErrSchemaTooNew`; malformed plans fail with `ErrInvalidSchema`. The version is
re-read inside the transaction, so concurrent `Migrate` calls apply each step
once.

### Backup and verification

`Store.Backup`/`BackupTo`/`BackupFile` copy the on-disk database under one bbolt
read transaction after flushing vec buffers. `BackupFile` hashes the stream,
returns `BackupInfo` and can write a binco sidecar
(`<path>.manifest.json`). `VerifyBackup` reopens the copy with
`bolt.Options{ReadOnly: true}`, derives the store seed from the copy's header,
the supplied password and the platform factor `opts.resolvePlatformSecret`
resolves (the TPM, or the recovery phrase in `Options.Platform`), verifies the
canary and validates each sub-store's
marker and version through the normal
`record.Open`/`fstree.Open`/`series.Open`/`vector.Open` paths. The manifest
records the encryption selection `Store.Flags()` reports, and verification
compares it in that same vocabulary. Those paths therefore must not write when the data is intact:
`series.ensureFormatVersion` reads before it writes, `fstree.OpenReadOnly` and
`search.OpenReadOnly` exist for read-only traversal, and fstree filesystems are opened
with `OpenReadOnly` per name. The manifest is a sidecar, so the backup bytes are
unchanged. Verification never mutates the copy.

`BackupFileWithKey(ctx, path, currentPassword, backupKey, opts)` writes a backup
that opens with `BackupPassword(backupKey)` instead of the store's password: the
image is copied, then the copy is re-keyed through the same crash-safe rotation
path, so the result is a normal encrypted store under a different password. The
manifest records `KeyID`, a digest of the key (never the key itself), and the
live password is not accepted afterwards. The store deliberately does not retain
its password, which is why this call takes `currentPassword` for that one
operation.

`RestoreAt(ctx, dir, dst, password, at, opts, RestoreOptions)` is point-in-time
recovery over a directory of backups: it restores the newest backup whose
manifest is at or before `at` (a zero instant selects the newest), ignores files
without a sidecar rather than guessing from their modification time, and returns
`ErrNoBackup` when nothing qualifies. `BackupOptions.ParentSHA256` records the
backup a new one follows, so the chain a restore walks is explicit.

`RestoreBackup(ctx, src, dst, password, opts, RestoreOptions)` verifies `src`
with `VerifyBackup` and then restores it atomically: the bytes are copied to a
temporary file in `dst`'s directory through a context-aware writer, hashed,
synced, closed and renamed into place. The destination must not be a store that
is currently open (bbolt holds the lock), and a backup is the encrypted on-disk
image, so restoring it keeps the same password and flags; cross-mode migration
belongs to Export/Import. `RestoreOptions.Overwrite` controls whether an existing
`dst` is replaced.

## Development workflow

```sh
# Formatting, vet and build
test -z "$(gofmt -l .)"
go vet ./...
go build ./...

# Tests (CGO is not required)
go test -count=1 -timeout 300s ./...
CGO_ENABLED=0 go test -count=1 -timeout 300s ./...
go test -race -count=1 -timeout 600s ./...

# Full test matrices (also enabled in CI)
TEMPEST_EXTENDED_TESTS=1 go test -count=1 -timeout 300s ./...

# 32-bit: run the suite and the alignment vet on a 32-bit word size
CGO_ENABLED=0 GOARCH=386 go vet ./...
CGO_ENABLED=0 GOARCH=386 go test -count=1 -timeout 600s ./...

# Generated binco serializers are current (run per directed package)
for pkg in ./store/series ./store/vector ./store/search ./store/graphs \
           ./store/fstree ./store/system ./cluster; do
  go run github.com/malivvan/binco/cmd@v1.1.0 -check "$pkg"
done
# internal/raft is an internal package: the CLI renders its generator in a
# scratch directory, and that directory has to sit inside the module for the
# internal import rule to allow the package.
scratch="$(mktemp -d ./.binco-check.XXXXXX)"
TMPDIR="$PWD/$scratch" go run github.com/malivvan/binco/cmd@v1.1.0 -check ./internal/raft
rm -rf "$scratch"

# Static analysis
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...

# Coverage (cross-package, the number CI gates on and uploads to codecov)
go test -count=1 -timeout 600s -coverpkg=./... -covermode=atomic -coverprofile=coverage.out ./...
go tool cover -func=coverage.out

# Benchmarks (distance kernels, encrypted overhead, filtered search, FS I/O,
# FastWalk, TS aggregates/retention, db queries and S3 multipart)
go test -run '^$' -bench . -benchmem -benchtime=100ms ./store/vector ./store/series ./store/fstree ./store/record

# Retrieval quality gate (deterministic corpus, HNSW recall@10 floor)
go test -run TestHNSWRecallFloor ./store/vector
```

CI runs formatting, vet, build, tests, race tests, coverage, staticcheck,
`govulncheck` and `go mod tidy -diff` on every push to `master` and every pull
request. Everything is built and tested with `CGO_ENABLED=0`; the race detector
is the single cgo step and runs on linux/amd64 only.

32-bit is a first-class target, not an afterthought:

- `test-386` runs the whole suite natively as linux/386 (the ubuntu runner
  executes 386 binaries) and runs `go vet` under `GOARCH=386`, which is what
  flags an unaligned 64-bit atomic — a hard fault on 386 and arm.
- `test-qemu` runs the suite under qemu-user for linux/arm (GOARM=7), arm64,
  ppc64le, riscv64 and s390x.
- `compat` cross-builds with `CGO_ENABLED=0` for 17 targets, including
  linux/386, linux/arm v5 and v7, linux/mips, linux/mipsle, windows/386,
  freebsd/386, freebsd/arm, netbsd/386, netbsd/arm, openbsd/386 and
  openbsd/arm. (`windows/arm` is not a supported Go pair and must not be
  added.)

The coverage job measures cross-package coverage with `-coverpkg=./...` and
uploads one report to codecov (`CODECOV_TOKEN`, set as a repository secret).
There are no per-store flags or `codecov.yml`: the single badge covers the whole
repository. Coverage is reported, not gated. The benchmark job posts a pinned `benchstat`
comparison against the base commit for pull requests.
See [.github/workflows/ci.yml](.github/workflows/ci.yml).

## Documentation conventions

- [README.md](README.md) is the user-facing entry point: install, quick start,
  usage for every store, encryption behavior, lifecycle and performance.
- `AGENTS.md` (this file) is developer/agent-facing: architecture, on-disk
  layouts, encryption internals, invariants, development workflow.
- [CRYPTO.md](CRYPTO.md) is the cryptography reference: primitives, the key
  hierarchy, the secret and the optional password, signing, rotation, field
  policies and the threat model.
- Per-package guides live in `store/record/README.md`, `store/fstree/README.md`, `store/series/README.md`,
  `store/vector/README.md`, `store/ledger/README.md`,
  `cluster/README.md`, `store/README.md`, `store/object/README.md`,
  `store/graphs/README.md`, `store/system/README.md` and
  `backup/README.md`. Package doc comments are the source of truth for
  behavior; package guides are the source of truth for usage.
- Every public package has a package-level doc comment, and every exported
  identifier is documented. Keep comments in English.
- Code examples must compile against the current public API. The `record` package
  has compile-checked examples in `store/record/examples_test.go`; add examples there
  when behavior is easier to demonstrate than to describe.
- When behavior changes, update the affected package guide and user-facing
  README section in the same change. Do not add a `docs/` directory again;
  documentation lives in these files and next to the packages.
- Encryption claims are scoped: "protects data at rest" is not the same as
  "protects a running process". Link to the threat model rather than restating
  a stronger claim.

## Agent guidelines

- Keep the public API and on-disk formats stable. A format change requires a
  version bump and a compatibility path; unknown versions must fail closed.
- Preserve ownership contracts: `tempest.Store.Close` closes the handle it
  opened; `record.Open`, `fstree.Open`, `series.Open` and `vector.Open` borrow a caller-owned
  `*bolt.DB` and must never close it.
- Preserve context semantics: check at boundaries and loop checkpoints, do not
  spawn goroutines to fake cancellation, and never rewrite committed writes or
  published read results to cancellation errors.
- Preserve encryption invariants above. Do not weaken the header canary or the
  seed derivation, add unauthenticated plaintext fields, or change marker
  framing without a version bump.
- Add focused regression tests for bug fixes and run the race detector for
  concurrency changes. Keep benchmarks for hot paths.
- Run `gofmt`, `go vet`, `go build`, the test suite and `staticcheck` before
  declaring work done. Scale verification to the change.
- Keep scratch programs, generated output, `coverage.out` and database files
  out of the repository. Use the session scratch directory instead.
- When changing documentation, verify relative links and that code snippets
  still compile against the public API.

## Package guides and API reference

- [store/record/README.md](store/record/README.md)
- [store/fstree/README.md](store/fstree/README.md)
- [store/series/README.md](store/series/README.md)
- [store/vector/README.md](store/vector/README.md)
- [store/search/README.md](store/search/README.md)
- [store/graphs/README.md](store/graphs/README.md)
- [store/vector/doc/README.md](store/vector/doc/README.md)
- [store/ledger/README.md](store/ledger/README.md)
- [store/object/README.md](store/object/README.md)
- [cluster/README.md](cluster/README.md)
- [store/README.md](store/README.md)
- [backup/README.md](backup/README.md)
- [store/system/README.md](store/system/README.md)

Generated API documentation:

- [github.com/malivvan/tempest](https://pkg.go.dev/github.com/malivvan/tempest)
- [github.com/malivvan/tempest/store/record](https://pkg.go.dev/github.com/malivvan/tempest/store/record)
- [github.com/malivvan/tempest/store/fstree](https://pkg.go.dev/github.com/malivvan/tempest/store/fstree)
- [github.com/malivvan/tempest/store/series](https://pkg.go.dev/github.com/malivvan/tempest/store/series)
- [github.com/malivvan/tempest/store/vector](https://pkg.go.dev/github.com/malivvan/tempest/store/vector)
- [github.com/malivvan/tempest/store/search](https://pkg.go.dev/github.com/malivvan/tempest/store/search)
- [github.com/malivvan/tempest/store/ledger](https://pkg.go.dev/github.com/malivvan/tempest/store/ledger)
- [github.com/malivvan/tempest/store/object](https://pkg.go.dev/github.com/malivvan/tempest/store/object)
- [github.com/malivvan/tempest/store/events](https://pkg.go.dev/github.com/malivvan/tempest/store/events)
- [github.com/malivvan/tempest/store/graphs](https://pkg.go.dev/github.com/malivvan/tempest/store/graphs)
- [github.com/malivvan/tempest/store/system](https://pkg.go.dev/github.com/malivvan/tempest/store/system)
- [github.com/malivvan/tempest/cluster](https://pkg.go.dev/github.com/malivvan/tempest/cluster)
- [github.com/malivvan/tempest/metrics](https://pkg.go.dev/github.com/malivvan/tempest/metrics)
- [github.com/malivvan/tempest/backup](https://pkg.go.dev/github.com/malivvan/tempest/backup)
- [github.com/malivvan/tempest/store](https://pkg.go.dev/github.com/malivvan/tempest/store)

## Pre-release checklist

- Run the full development workflow above on a clean tree.
- Check that documented snippets still compile and relative links resolve.
- Confirm on-disk versions and encryption markers are unchanged, or bump them
  with a compatibility plan.
- Update README/AGENTS/package guides for any behavior change.
- Tag the release from a commit whose CI is green.
