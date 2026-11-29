# fstree — a file system inside bbolt

[![Go Reference](https://pkg.go.dev/badge/github.com/malivvan/tempest/store/fstree.svg)](https://pkg.go.dev/github.com/malivvan/tempest/store/fstree)
[![CI](https://github.com/malivvan/tempest/actions/workflows/ci.yml/badge.svg)](https://github.com/malivvan/tempest/actions/workflows/ci.yml)

`fstree` implements a complete file system on top of bbolt. It supports
directories, regular files, symbolic links, POSIX-like metadata,
`filepath.Walk`-style and concurrent walking, read-only snapshots, an inode
cache, external content back ends, and optional chunked encryption.

A `Store` manages any number of named file systems under one root bucket:

```go
// Through the root package.
vfs, err := store.Fstree(nil).Open("documents")

// Or directly, with a caller-owned bbolt handle.
fsStore, err := fstree.Open(ctx, bdb, fstree.Config{
	Root: [][]byte{[]byte("fstree")},
})
defer fsStore.Close() // does not close bdb

vfs, err := fsStore.Open("documents")
defer vfs.Close() // does not close bdb
```

`Store.Close` and `FS.Close` release wrappers only. The caller owns the bbolt
handle and must keep it open while the file systems are in use.

`fstree.Config` exposes `Validate()` and `Normalize()`. They check the same
invariants as `fstree.Open`: `ChunkSize` must be non-negative, and any encryption
mode requires a 32-byte `Secret`.

A store can list and remove the file systems it manages:

```go
names, err := fsStore.FileSystems()
err = fsStore.DeleteFS("documents")
root := fsStore.Root() // copy of the root bucket path
```

## File systems and files

An empty name (`fsStore.Open("")`) uses the store's root bucket itself.

```go
if err := vfs.MkdirAll("/reports/2026", 0o755); err != nil {
	return err
}

f, err := vfs.Create("/reports/2026/q1.txt") // create or truncate
if err != nil {
	return err
}
if _, err := f.Write([]byte("hello")); err != nil {
	return err
}
if err := f.Close(); err != nil {
	return err
}

data, err := vfs.ReadFile("/reports/2026/q1.txt")

info, err := vfs.Stat("/reports/2026/q1.txt")
entries, err := vfs.ReadDir("/reports")
```

`OpenFile` accepts the `file.O_*` flags (`O_RDONLY`, `O_WRONLY`, `O_RDWR`,
`O_APPEND`, `O_CREATE`, `O_EXCL`, `O_SYNC`, `O_TRUNC`):

```go
f, err := vfs.OpenFile("/reports/2026/q1.txt", file.O_CREATE|file.O_WRONLY, 0o644)
```

The returned `absfs.File` supports `Read`, `Write`, `ReadAt`, `WriteAt`, `Seek`,
`Stat`, `Truncate`, `Sync`, `ReadDir`, `Readdir`, `Readdirnames`, `Name` and
`Close`. `Sync` is a no-op because `Write` commits before returning.

Other operations:

```go
err = vfs.Rename("/reports/2026/q1.txt", "/reports/2026/q1-final.txt")
err = vfs.Copy("/reports/2026/q1-final.txt", "/reports/q1-copy.txt")
err = vfs.Truncate("/reports/q1-copy.txt", 0)
err = vfs.Remove("/reports/q1-copy.txt")
err = vfs.RemoveAll("/reports")

err = vfs.Chmod("/reports/2026/q1-final.txt", 0o600)
err = vfs.Chtimes("/reports/2026/q1-final.txt", atime, mtime)
err = vfs.Chown("/reports/2026/q1-final.txt", uid, gid)

mode := vfs.Umask()
vfs.SetUmask(0o022)
```

`Copy` fails when the destination exists. `CopyWithOptions` and `CopyContext`
add overwrite, metadata and symlink control, progress and cancellation:

```go
ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
defer cancel()

err := vfs.CopyContext(ctx, "/reports", "/archive/reports", fs.CopyOptions{
	Overwrite:    true,  // replace a file or an empty directory
	SkipSymlinks: true,  // omit links instead of recreating them
	SkipMetadata: true,  // default permissions, no owner, fresh times
	Progress: func(copied int64) {
		log.Printf("copied %d content bytes", copied)
	},
})
```

The copy is built under a new inode and published only after it succeeds: a
cancelled or failed copy removes its partial output and leaves an existing
destination untouched. Overwriting a non-empty directory returns
`ENOTEMPTY` (clear it first), and replacing a file with a directory (or the
reverse) fails like `Rename`. `Progress` is called with cumulative content
bytes while the file system is locked, so it must not call back into the same
`FS`.

### Links

```go
err := vfs.Symlink("/reports/2026/q1-final.txt", "/latest.txt")

target, err := vfs.Readlink("/latest.txt")
info, err := vfs.Lstat("/latest.txt") // does not follow the link
info, err = vfs.Stat("/latest.txt")   // follows the link
```

There is no public hard-link API; inode-level linking is an implementation
detail used by copy and rename. Renaming and removing entries update the parent
directory's inode and the affected indexes.

### Walking

`file.Walk` has the shape of `filepath.Walk` and accepts any `absfs.Filer`,
including an `FS` or a `Snapshot`:

```go
err := file.Walk(vfs, "/", func(path string, info os.FileInfo, err error) error {
	if err != nil {
		return err
	}
	if info.IsDir() && info.Name() == ".trash" {
		return filepath.SkipDir
	}
	fmt.Println(path)
	return nil
})
```

`file.FastWalk` traverses directories concurrently and passes an `io/fs.DirEntry`
to avoid unnecessary `Stat` calls. The callback may run from several
goroutines, so it must be safe for concurrent use. Returning `filepath.SkipDir`
skips a directory; returning `file.ErrTraverseLink` makes a symlink be traversed
as a directory (callers are responsible for cycle detection).

```go
err := file.FastWalk(vfs, "/", func(path string, d iofs.DirEntry, err error) error {
	if err != nil {
		return err
	}
	fmt.Println(path)
	return nil
})
```

Use `file.FastWalkWithConfig` to control worker count and symlink following:

```go
err := file.FastWalkWithConfig(vfs, "/", &file.FastWalkConfig{
	NumWorkers:     8,
	FollowSymlinks: false,
}, fn)
```

## Application files and sessions

Named file systems are a natural fit for application state that is already
file-shaped: session JSON, documents, generated reports.

```go
vfs, err := store.Fstree(nil).Open("app")
err = vfs.MkdirAll("/sessions", 0o755)
err = writeFile(vfs, "/sessions/alice.json", sessionJSON)
```

The files share the encrypted database, are covered by backups, exports and fs
snapshots, and take part in cross-store transactions through `tx.Fstree()`. Keep
session semantics (expiry, invalidation, which fields are secret) in the
application: a session file is only as protected as the store password.

## Snapshots

```go
snap, err := vfs.CreateSnapshot("before-import")
if err != nil {
	return err
}
defer snap.Release()

data, err := snap.ReadFile("/reports/2026/q1-final.txt")
entries, err := snap.ReadDir("/reports")
info, err := snap.Stat("/reports/2026/q1-final.txt")

err = snap.CopyToFS("/reports/2026/q1-final.txt", "/restored.txt")
```

Snapshots are read-only. Their metadata and content are materialized into
memory when created, and the bbolt read transaction is released immediately.
This avoids pinning the database mmap or blocking writers, at the cost of
memory proportional to the file system size. Snapshots are not durable.

Write operations on a snapshot return `os.ErrPermission`, and `OpenFile`
permits only read-only access.

A `SnapshotManager` groups snapshots by name:

```go
sm := vfs.NewSnapshotManager()

snap, err := sm.Create("daily")
snap, ok := sm.Get("daily")
names := sm.List()
err = sm.Delete("daily")
err = sm.ReleaseAll()
```

### Durable snapshots

`Store.CreateSnapshot` takes a point-in-time snapshot that survives a restart:

```go
info, err := store.CreateSnapshot(ctx, "docs", fstree.SnapshotOptions{
	Name: "before-import",           // optional label
	TTL:  24 * time.Hour,            // optional: PruneSnapshots may reclaim it later
	From: previousID,                // optional: record lineage
})

list, err := store.Snapshots(ctx, "docs")
err = store.RestoreSnapshot(ctx, "docs", info.ID, fstree.RestoreOptions{SnapshotCurrent: true})
versions, err := fs.FileHistory(ctx, "/reports/2026/q1.txt", 10)
pruned, err := store.PruneSnapshots(ctx, "docs", time.Now())
err = store.DeleteSnapshot(ctx, "docs", info.ID)
```

- A snapshot copies the inode records, the directory index, the symlink targets
  and the ordered content hashes of every file, and pins those chunks, so it keeps
  reading after the live files change. Content is shared by hash with the live
  filesystem and with the other snapshots, so a snapshot costs hash lists rather
  than a copy of the content.
- Snapshots are persisted in a `snapshots/` bucket inside the filesystem and are
  still listed after a reopen. They need the content-addressed layout
  (`Config.Dedup`); any other layout returns `ErrSnapshotUnsupported`.
- Snapshots are part of the single filesystem v1: no revision is raised. A build
  that does not know the `snapshots/` bucket still opens the filesystem; it
  simply does not list or restore its snapshots.
- `RestoreSnapshot` replaces the live tree with the snapshot's, releases the live
  chunk references and takes the snapshot's again, so reference counts stay
  exact. Run it on a quiesced filesystem; `SnapshotCurrent` snapshots the live
  state first so the restore can be undone.
- `FileHistory` reports one version per snapshot that contained a path, newest
  first: inode, size, mode, mtime and a content hash over its chunk list. A
  version is recorded only when a snapshot is taken.
- `PruneSnapshots` drops the snapshots whose `TTL` has passed and releases the
  chunks only they referenced — a chunk the live files or another snapshot still
  uses survives. `DeleteSnapshot` drops one snapshot explicitly.

## Inode cache

Each file system keeps a thread-safe LRU cache of inodes (1000 entries by
default). Reads consult the cache; mutations invalidate affected entries.

```go
stats := vfs.CacheStats()
fmt.Printf("hit rate: %.2f%%\n", stats.HitRate())

vfs.SetCacheSize(5000) // 0 or negative disables the cache
vfs.FlushCache()
```

## External content

Content can live in another backend while metadata stays in the database. The
backend implements the exported `ContentFS` interface, which uses only standard
library types and stores whole objects:

```go
type ContentFS interface {
	ReadFile(name string) ([]byte, error)
	WriteFile(name string, data []byte, perm os.FileMode) error
	Remove(name string) error
}
```

`ReadFile` must return an error satisfying `os.IsNotExist` for a missing
object; the FS treats that as an empty file. Neither `ReadFile` nor
`WriteFile` is partial: the FS never seeks or appends. This maps directly onto
an object store (`GET`/`PUT`/`DELETE`) and needs no module-internal types.

An in-module `*file.FS` can be adapted with `AsContentFS`:

```go
content, err := fsStore.Open("content") // a plain fstree.FS in another bucket
if err != nil {
	return err
}

vfs, err := fsStore.OpenWithContentFS("documents", content.AsContentFstree())
if err != nil {
	return err
}
```

The same method works on snapshots and on an S3-backed `*fstree.FS`. The S3
backend is `fstree.NewS3FS`, an `absfs.Filer` in this package; implement
`ContentFS` directly over your object store, or mount S3 through it, when
content should go to S3.
`EncryptContent` seals content before it reaches the backend, so the backend
never holds plaintext in that mode. External content is stored as one sealed
blob per file; chunking applies only to the bbolt `data`/`chunks` buckets.

## Compression and deduplication

`Config.Compress` Zstd-compresses file content and symlink targets before
sealing, in whole-blob and chunked modes alike; `CompressLevel` and `MinCompress`
tune it. Inode metadata is not compressed. Reads auto-detect the envelope, so
compression can be toggled between opens, and `RotateAll` re-seals content
without losing it.

`Config.Dedup` stores chunks by the SHA-256 of their plaintext and
reference-counts them, so identical chunks (within a file, across files, across
file systems) are stored once. It implies `ChunkSize` (default 64 KiB) and
content encryption. The filesystem marker records the dedup bit: reopening with
a different `Dedup`/`ChunkSize`/encryption combination fails closed with
`ErrWrongMode`. The layout adds `chunkmap` (ordered content hashes per inode) and
`chunkrefs` (counts); read, partial write, truncate, whole-file replace and
delete all maintain the counts in the same transaction as the inode.

## Encryption

Encryption is opt-in and per file system. A plaintext file system keeps the
existing on-disk format.

```go
fsStore, err := fstree.Open(ctx, bdb, fstree.Config{
	Root:            [][]byte{[]byte("fs")},
	Secret:          key, // exactly 32 bytes
	EncryptMetadata: true,
	EncryptContent:  true,
	ChunkSize:       64 * 1024,
})

vfs, err := fsStore.Open("vault")
```

| Field | Effect |
|-------|--------|
| `EncryptMetadata` | Seals inode blobs, hiding names, modes, sizes and times. |
| `EncryptContent` | Seals file content and symlink targets. |
| `ChunkSize` | Stores content as independently sealed chunks of this many plaintext bytes. A positive value implies content encryption. |

`file.DefaultChunkSize` is 64 KiB. Chunking matters for large files: without it,
the whole file is one sealed blob and every write re-seals all content. With
chunking, a write or truncation touches only the affected chunks.

A per-file-system `FENC` marker records the mode, and a sealed canary verifies
the key at open time:

- opening an encrypted file system without a key returns `file.ErrWrongMode`,
- a wrong key returns `file.ErrAuthFailed`,
- changing the mode returns `file.ErrWrongMode`,
- asking for encryption on a file system that already holds plaintext data
  returns `file.ErrWrongMode`.

`Store.RotateAll` re-encrypts every file system and the marker under a new key;
`Store.VerifyAll` checks that everything decrypts. `Store.ReEncryptFS` is a
partial rotation for one file system: finish with `RotateAll` before closing
the store. Rotation requires an already encrypted store; there is no in-place
plaintext migration.

See [Encryption](../../README.md#encryption) and [AGENTS.md](../../AGENTS.md#encryption-internals).

## On-disk layout and limits

Each file system bucket contains `state`, `inodes`, `data`, `symlinks`, and
optional `chunks`/`dirents` buckets. A directory's children live in the
`dirents` bucket when it exists, so creating, removing or renaming an entry
touches that index plus the directory inode; a very wide directory is still
expensive to mutate, though reads and lookups remain indexed.

An inode record has a fixed, hand-written binary layout (`encodeInode` /
`decodeInode` in `inode.go`): a version byte, the inode number, mode, link count,
size, three `(seconds, nanoseconds)` timestamps, uid, gid, and the child count
followed by `name length | name | inode` per child. It is big-endian and exactly
77 bytes plus the children, and the decoder checks every length against the input
before using it. A new filesystem records `state/inode_format = "bin1"`; a
filesystem written before that marker existed used `gob` records and is refused
with `ErrIncompatibleVersion` rather than decoded with the wrong codec — see
[GOB.md](../../GOB.md) for the change and the migration path.

Snapshots are memory-resident, not durable. Use `CopyToFS` to materialize the
files you need.

## Errors

| Sentinel | Meaning |
|----------|---------|
| `file.ErrNilParam` | Nil required argument. |
| `file.ErrNilContext` | Nil context. |
| `file.ErrIncompatibleVersion` | Unsupported on-disk format. |
| `file.ErrWrongMode` | Encryption mode does not match the marker. |
| `file.ErrAuthFailed` | Ciphertext failed authentication. |
| `file.ErrInvalidKey` | Missing or malformed key. |
| `file.ErrInvalidConfig` | Inconsistent encryption config. |
| `file.ErrTraverseLink` | `FastWalk` sentinel: traverse this symlink as a directory. |

Standard file errors (`os.ErrNotExist`, `os.ErrPermission`, `os.ErrExist`) are
returned through `*os.PathError`/`*os.LinkError` where applicable.

## Performance

- Use `Config.ChunkSize` for large files and random writes.
- Reuse one `FS` value; each has its own inode cache.
- Increase the cache for read-heavy, many-inode workloads, or disable it to
  bound memory.
- `FastWalk` is significantly faster than `Walk` on large trees because it
  traverses concurrently and avoids `Stat` when only type information is
  needed.
- A single `Write` merges its inode and content changes into one transaction.

## License

MIT — see [../LICENSE](../../LICENSE). Start the whole-module tour at
[../README.md](../../README.md).

## Content targets

`ContentFS` is the seam for keeping file content outside the bbolt database.
The package ships the backends, so a caller does not have to write one:

```go
content, err := fstree.OSContentFS("/var/lib/tempest-content", 0o600)
docs, err := store.OpenWithContentFS("docs", content)

// S3, through the in-package backend:
s3, err := fstree.NewS3FS(&fstree.S3Config{Bucket: "content"})
docs, err := store.OpenWithContentFS("docs", fstree.FilerContentFS(s3))

// A plain HTTP server that answers GET/PUT/DELETE:
content := fstree.HTTPContentFS("https://content.example", nil)
```

- `OSContentFS` writes files below its root and rejects `..` segments instead of
  cleaning them away, so a content key cannot escape the directory.
- `HTTPContentFS` speaks `GET`, `PUT` and `DELETE` for `<base>/<key>` and treats
  a `404` as missing content (the "empty file" contract the store relies on).
- `FilerContentFS` adapts any `absfs.Filer`, including `NewOSFS()` and
  `NewS3FS(...)`, creating missing parent directories on write.
- `OpenWithContentFS` sets a caller-supplied backend for that open only: an
  interface cannot be reconstructed, so the caller passes it again.
- `OpenWithContentTargets(name, cfg)` stores the layout instead. The
  credential-free record lives in the filesystem's own `state` bucket
  (`contentTargets`), the filesystem's format revision becomes 2, and a plain
  `Open` restores the backend — so a reopen finds its content. Opening an
  already-outsourced filesystem with a different layout fails with
  `ErrInvalidConfig`; a build that does not know revision 2 refuses the
  filesystem rather than reading every file as empty.
- Content is sealed before it reaches a target, so `RotateAll` re-keys it as
  part of the rotation. Each object is written into a **new content generation**
  first (`state/contentGen`, so a file lives at `/g1/<XX>/<inode hex>`), then the
  generation, the `FENC` markers and every database value flip in one
  transaction, and only after that is the previous generation removed. A failure
  or a crash before the commit leaves the database and every object on the
  current key, so the filesystem still opens and reads; the half-written
  generation is garbage the next rotation overwrites. The record is absent until
  a filesystem is rotated, so an outsourced filesystem keeps its original
  `/XX/<inode hex>` layout until then.
