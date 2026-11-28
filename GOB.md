# Changelog: replacing gob with a hand-written inode encoding

## Why

The fstree inode record was encoded with `encoding/gob`. That had three costs:

- **Size.** A gob stream carries its type definitions with the first value of each
  stream. Every inode record was therefore hundreds of bytes of type descriptor
  plus the actual fields, and an inode blob is written on every file and
  directory change.
- **Opacity.** The bytes were only meaningful to a Go program using the same
  struct definitions, which rules out reading a tempest database from another
  language or with a small tool.
- **Coupling.** The persisted layout followed Go's reflection rules: renaming a
  field, reordering one, or changing its type silently changed the on-disk
  format.

The inode record is the hottest and most numerous persisted value in the
filesystem store, so it now uses a fixed, versioned, hand-written binary layout —
the same approach the rest of the store already takes for point encodings,
event frames and object records.

## What changed

| Before | After |
|--------|-------|
| `iNode.GobEncode` / `iNode.GobDecode` | `encodeInode` / `decodeInode` (`store/fstree/inode.go`) |
| `gobInode` mirror struct with exported fields | no mirror struct: the encoder reads `iNode` directly |
| `fsBucket.encodeNode` wrote a `gob.Encoder` stream | writes `encodeInode` output, then seals it |
| `fsBucket.decodeNode` / `decodeRawNode` ran a `gob.Decoder` | run `decodeInode`, which validates every length |
| `encoding/gob` imported by `store/fstree` | the import is gone from the package and its tests |
| `TestInodeGobRoundTrip` | `TestInodeBinaryRoundTrip` |
| `dirents_test.go` encoded/decoded nodes with gob | uses `encodeInode` / `decodeInode` |

`store/vector/hnsw/graph.go` only mentioned gob in a comment (`nodes is exported
for interop with encoding/gob`); the comment now says what it means and no code
there changed.

## The layout (version 1)

All integers are big-endian. Times are a signed 64-bit Unix second count plus an
unsigned 32-bit nanosecond count, which keeps times before 1678 and after 2262
exact — `UnixNano` would overflow there.

```text
offset  size  field
     0     1  version        0x01
     1     8  ino            uint64
     9     4  mode           uint32 (os.FileMode bits)
    13     8  nlink          uint64
    21     8  size           int64
    29    12  ctime          int64 seconds | uint32 nanoseconds
    41    12  atime          int64 seconds | uint32 nanoseconds
    53    12  mtime          int64 seconds | uint32 nanoseconds
    65     4  uid            uint32
    69     4  gid            uint32
    73     4  childCount     uint32
    77     …  children       nameLen uint32 | name bytes | ino uint64
```

- The fixed part is 77 bytes; each child adds `12 + len(name)`.
- Directory inodes are still stored with `childCount = 0`, because directory
  entries live in the `dirents` bucket; the encoder clears `Children` for a
  directory exactly as before, so the persisted shape of a directory is unchanged
  apart from the encoding itself.
- The decoder checks the version, that the record is at least the fixed size, that
  `childCount` can fit in the remaining bytes, that every child name fits, that
  the nanosecond fields are inside a second, and that no trailing bytes remain. A
  truncated or corrupt record returns an error instead of panicking or
  allocating what a length field claims.

## Compatibility

This is a **persisted format change**, so it is versioned rather than guessed:

- A filesystem now records `state/inode_format = "bin1"` when it is created.
- Opening a filesystem that has a format version but **no** `inode_format`
  record fails with `ErrIncompatibleVersion` and the message *"was written with
  gob inode records, this build reads bin1"*. An unknown marker value is refused
  the same way.
- No gob decoder remains in the tree. A database written by an earlier build
  cannot be read by this one; migrate it by exporting from a build that still
  reads gob (the release before this change) and importing into a store opened
  by this build. `Export`/`Import` is the documented migration path for every
  cross-format move in this project.
- Filesystems written by this build keep `fstree.FormatVersion` (1, or
  `FormatVersionOutsourced` (2) when content is outsourced): the inode record
  layout is an independent axis with its own marker, the same way
  `state/contentTargets` and `state/contentGen` are. A future change to the
  layout bumps `inodeRecordVersion` and the marker, and older builds fail closed
  on the version byte at offset 0.

## Verification

- `store/fstree` builds, vets and passes its suite (`go test ./store/fstree`),
  including the round-trip test and the directory-index tests that used to encode
  nodes with gob.
- The full repository suite is run before the change is committed.

## Follow-up

GAP-26 (durable snapshots and file history) was paused while this landed: its
restore path needs to decode inode records, and it previously tried to decode the
gob bytes directly and failed. It can now use `decodeInode`.
