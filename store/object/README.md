# object

`object` is tempest's independent flat object store. A bucket is a namespace and
a key is a slash-separated name inside it; the pair maps to exactly one record
in the object store's own root bucket (`object/`). It does not use the file
store, so it works without a file system and never touches file-store buckets.

```go
objects := store.Objects(nil)
_, err := objects.Put(ctx, "tenant-a", "reports/q3.pdf", reader, 0, "application/pdf")
body, err := objects.ReadAll(ctx, "tenant-a", "reports/q3.pdf")
infos, err := objects.List(ctx, "tenant-a", "reports/")
```

## Semantics

- `Put` consumes the whole reader before writing. A reader that fails midway
  leaves the previous content unchanged and publishes no partial object.
- A key containing a `..` segment is rejected (`ErrInvalidKey`), so a key can
  never address a sibling bucket. Bucket names cannot contain `/`, be empty, or
  use the reserved `__` prefix.
- `Get` returns an `io.ReadCloser`; `ReadAll` is the convenience form.
- `Delete` of a missing key is a no-op. `Move` of a missing source is a no-op.
- `Stat` reports size and a content SHA-256 ETag; a missing object is not an
  error. `List` is recursive, prefix-scoped and sorted by key.
- `Grant`/`Minter` are unchanged from the blob API: a grant records which
  object was authorized, for which method, and until when.

## Streaming, range reads and metadata

`PutStream` consumes a reader in `DefaultChunkSize` (1 MiB) chunks, so memory
is bounded by one chunk rather than the object size. Chunks are stored by
SHA-256 under `__chunks__` with reference counts in `__chunk_refs__`; replacing
or deleting an object releases its chunks. `GetRange` reads only the chunks
that overlap the requested byte range, and `Get` joins the chunks.

`ObjectMeta` carries a content type, user metadata and a creation time.
`SetMetadata` updates those without rewriting content, `Stat`/`List` return
them, and `ListWithOptions` filters by exact metadata pairs.

Chunked and whole-object content share the single object-store format, so a
reader never mistakes a chunked object for an empty one. There is no separate
version to enable: `PutStream` uses `__chunks__` and `Put` writes the record
directly.

```go
info, err := store.PutStream(ctx, "media", "clip.mp4", r, size, object.ObjectMeta{
	ContentType: "video/mp4",
	Metadata:    map[string]string{"owner": "alice"},
})
rc, err := store.GetRange(ctx, "media", "clip.mp4", offset, length)
```

## Lifecycle and integration

`object.Open` borrows a caller-owned `*bolt.DB` and never closes it. The root
`tempest.Store` opens the conventional store under `object/` and exposes it as
`Objects(schema)`; `nil` selects the default schema, and another schema is a
namespace with its own keys. A transaction-bound view is available as
`tx.Objects()`, so object writes join the same bbolt transaction as the other
stores.

- Values are sealed when `EncryptValues` is enabled. The root store enables it
  with `EncryptObjectValues` (or the db value flag on stores created before that
  flag existed).
- `Config.Ledger` receives one event per committed object write under the
  `object` store identifier.
- `VerifyBackup` validates the object store's version and mode;
  `BackupFile` records the format version in its manifest.
- The store writes its own format version, encryption-mode marker and canary.
  Unknown versions and wrong modes fail closed.
- `Buckets` lists the object bucket names (sorted) and `DropBucket` removes one
  bucket and all its keys; a missing bucket is a no-op and the removal is
  ledgerd.
- `RotateAll` re-seals every object record and the canary under a new key, and
  `VerifyAll` re-reads them, reporting `crypto.ErrAuthFailed` on a value that
  does not authenticate. `ReEncryptBucket` rotates one bucket and keeps the
  previous key as a fallback until `RotateAll`.
- Logical export (`tempest.Export`) writes one `object.put` record per object,
  across every bucket.

## Ownership scope

`Config.Scope` opts the store into store-enforced ownership:

```go
store, err := object.Open(ctx, bdb, object.Config{Scope: true})
_, err = store.Put(aliceCtx, "docs", "plan.txt", r, size, "text/plain")

_, _, err = store.Get(bobCtx, "docs", "plan.txt") // os.ErrNotExist
```

- `Put` and `PutStream` stamp the tenant, subject and visibility on the object
  record. An existing object keeps its owner, and a write over an object the
  caller cannot read fails with `scope.ErrDenied` instead of taking it over.
- `Get`, `GetRange`, `Stat`, `Exists` and both list variants report a foreign
  object exactly like a missing one (`os.ErrNotExist`), and `Delete` leaves it
  alone, so a scoped store cannot be used to probe keys.
- A scoped store used without a context scope fails closed with
  `scope.ErrMissing`. Scoping is a per-open option (`Config.Scope`), not a
  persisted format: open the store with the same mode on every use.
- Object ownership is re-stamped when objects are imported: the importer writes
  through `Put` with its own context, so a cross-tenant import cannot carry
  another tenant's ownership.
- The zero value leaves the store byte-identical: no scope fields are written
  and the format stays 1 (or 2 when chunking).

## Content targets

By default an object's bytes live in its record inside bbolt. `Config.Content`
outsources them to one or more targets, mirroring the file-system store's
content hook:

```go
store, err := object.Open(ctx, bdb, object.Config{
	Root: [][]byte{[]byte(bucket.OBJECT)},
	Content: object.ContentConfig{Targets: []object.ContentTarget{
		{Kind: object.ContentOS, OS: &object.OSTarget{Root: "/var/lib/objects"}},
		{Kind: object.ContentS3, S3: &object.S3Target{Bucket: "objects", Prefix: "content"}},
		{Kind: object.ContentHTTP, HTTP: &object.HTTPTarget{BaseURL: "https://objects.example"}},
	}},
})
```

- The record keeps the metadata in bbolt (size, SHA-256, content type, user
  metadata, ownership scope); only the bytes move.
- Targets are assigned by a stable hash of `bucket/key`, so an object always
  resolves to the same target and appending a target never moves existing
  content.
- The credential-free target list is recorded in the store
  (`__content_targets__`) and replayed on open. A store whose content is
  outsourced refuses to open without it (`ErrContentTargetsRequired`) or with a
  different layout (`ErrInvalidConfig`) instead of serving empty objects, and the
  outsourced layout writes format 4, which older builds refuse.
- `os` writes files below `Root` and rejects path traversal; `http` speaks
  `PUT`/`GET`/`DELETE` with an optional bearer token; `s3` uses `fstree.NewS3FS`.
- Content is sealed with the store key before it reaches a target, in a
  self-describing envelope (`CENC` magic, version 1, then the sealed bytes), so a
  plaintext store keeps writing verbatim and content written before sealing
  still reads as the bytes the target received. A rotation seals it.
- `RotateAll` re-keys outsourced content: every object is opened, sealed with the
  new key and written under a new content generation (`__content_gen__`), the
  records adopt the new `Content` key and the generation commits with the
  canary, and the previous generation is removed afterwards. If the target fails
  mid-rotation nothing is re-keyed, so the store keeps reading under the old key.
- Credentials are never persisted: supply them through `Config.Content` (or the
  environment) on every open.
- `ContentSource` is the extension seam for a backend tempest does not ship:

  ```go
  type ContentSource interface {
      Put(key string, data []byte) error
      Get(key string) ([]byte, error)
      Delete(key string) error
  }

  store, err := object.Open(ctx, bdb, object.Config{Content: object.ContentConfig{
      Targets: []object.ContentTarget{{Kind: object.ContentCustom, Custom: mySource}},
  }})
  ```

  It is the object-store counterpart of `fstree.ContentFS`: whole objects,
  slash-separated keys, `os.ErrNotExist` for a missing object. Only the target
  kind is persisted, so the implementation is supplied again on every open and
  the store still fails closed without it.
- `Put`, `Get`, `GetRange` and `Delete` work against the targets; `PutStream`
  returns `ErrContentOutsourced` because it needs the bytes locally.
  Outsourcing is rejected together with dedup and with ownership scope for now,
  and a rotation re-keys the objects with the records.

## Compression and deduplication

`Config.Compress` Zstd-compresses the whole object record (content plus its
size/ETag metadata) before sealing; `CompressLevel` and `MinCompress` tune it.
Reads auto-detect the envelope, so the setting may change between opens, and
rotation preserves the data.

`Config.Dedup` stores content once by SHA-256 and reference-counts it: blobs live
under `__blobs__`, counts under `__blobs_refs__`, and a record keeps only
`{SHA256, Size}`. `Put`, `Delete` and `Move` update the record and the count in
one transaction. The mode byte records dedup, so a store must be reopened with
the same setting or `Open` fails with `ErrWrongMode`.

## File-backed blobs

File-backed blobs live in a named `fstree` file system, and object-store buckets
live in the object store; there is no layout migration between them and no old
data is reinterpreted. To move a bucket, copy it:

```go
fsys, err := store.Fstree().Open("objects")
if err != nil {
    return err
}
data, err := fsys.ReadFile("/tenant-a/a.bin")
if err != nil {
    return err
}
_, err = store.Objects().Put(ctx, "tenant-a", "a.bin", bytes.NewReader(data), int64(len(data)), "")
```

The snapshot adapter (`backup/blobstore`) accepts the independent
`*object.Store`, so a snapshot taken over a file-backed bucket can be copied the
same way before it is used with the object store.
