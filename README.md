# tempest

[![Go Reference](https://pkg.go.dev/badge/github.com/malivvan/tempest.svg)](https://pkg.go.dev/github.com/malivvan/tempest)
[![CI](https://github.com/malivvan/tempest/actions/workflows/ci.yml/badge.svg)](https://github.com/malivvan/tempest/actions/workflows/ci.yml)
[![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg)](https://codecov.io/gh/malivvan/tempest)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

tempest is a self-contained, encrypted storage toolkit built on
[bbolt](https://github.com/etcd-io/bbolt). One database file, one optional
password, and stores you can use together or on their own:

- **`record`** — a structured record store with indexes, unique constraints, a
  matcher-based query API, and callback-managed transactions.
- **`fstree`** — a complete in-database file system with symbolic links,
  snapshots, an inode cache, and chunked content.
- **`series`** — a time-series store with ordered range scans, aggregation,
  labels, and retention policies.
- **`vector`** — a vector store with Flat and HNSW indexes, payload filters, SQ8
  quantization, and buffered writes.
- **`search`** — a full-text index with BM25 ranking and word/CJK tokenizers.
- **`graphs`** — an independent bitemporal property-graph store.
- **`object`** — an independent flat object store with buckets and atomic puts.
- **`events`** — an append-only, sequenced event-stream store with replay and
  subscriptions.
- **`queues`** — a durable job and lease registry for periodic work.

The root `tempest` package opens a single bbolt file behind one optional
password, holds the store seed, and exposes the stores through `Record()`,
`Fstree()`, `Series()`, `Vector()`, `Search()`, `Graphs()`, `Objects()`,
`Events()` and `Queues()`. Passing path segments to an accessor selects a
rooted view of the same store instead of its conventional root. Every store can
also be used directly with its own `*bolt.DB`.

## Table of contents

- [Features](#features)
- [Coverage](#coverage)
- [Installation](#installation)
- [Quick start](#quick-start)
- [Opening a store](#opening-a-store)
- [Records with `record`](#records-with-record)
- [Files with `fstree`](#files-with-fstree)
- [Time series with `series`](#time-series-with-series)
- [Vectors with `vector`](#vectors-with-vector)
- [Full-text search with `search`](#full-text-search-with-search)
- [Object storage: `object` and `backup`](#object-storage-object-and-backup)
- [Utilities](#utilities)
- [Clustering](#clustering)
- [Encryption](#encryption)
- [Ledger](#ledger)
- [Cross-store transactions](#cross-store-transactions)
- [Database lifecycle](#database-lifecycle)
- [Error handling](#error-handling)
- [Contexts and cancellation](#contexts-and-cancellation)
- [Performance notes](#performance-notes)
- [Documentation](#documentation)
- [Status](#status)
- [License](#license)
- [Credits](#credits)

## Features

- **One file, one optional password.** Argon2id stretches the password and the
  result is mixed into the store seed, which derives an independent key per
  store. A passwordless store derives from the header's public secret, and
  `Store.Rotate` adds, changes or removes the password later. The zero value of
  `Options.Encrypt`/`Options.Ledger` means "all", and their `*None` values are
  the maximum `uint16`.
- **Optional TPM factor.** A store seed can additionally depend on a 32-byte
  secret sealed to the local platform TPM, shown once as a 24-word recovery
  phrase and reproduced from that phrase when the TPM is gone. It combines with
  the password: either factor alone, both, or neither.
- **Encryption is built in, not bolted on.** XChaCha20-Poly1305 seals records,
  files, points and documents; deterministic AES-SIV keeps exact lookups working
  when keys themselves must be hidden.
- **Tamper-evident ledger log.** Optionally record every write as an Ed25519
  signed, hash-linked event, so the history cannot be forged, altered or
  reordered without the store key.
- **Context-aware.** Database operations accept `context.Context` and honor
  cancellation at operation boundaries and loop checkpoints.
- **Transactional.** Managed read/write transactions, plus `Attach` for mixing
  tempest operations with raw bbolt writes in one atomic transaction.
- **Concurrency-tested.** The suite runs with `-race`, and CI also benchmarks
  the hot paths on every pull request.
- **No C dependencies and no external database.** tempest is pure Go, builds
  with `CGO_ENABLED=0`, and needs only one bbolt file.

## Coverage

Coverage is reported for the whole repository and for each store, codec and
service package through [Codecov flags](codecov.yml). The overall badge covers
every file; a component badge uses a flag scoped to that component's path.

[![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg)](https://codecov.io/gh/malivvan/tempest)

### Stores

| Store | Coverage |
|-------|----------|
| `record` | [![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg?flag=store-record)](https://codecov.io/gh/malivvan/tempest?flag=store-record) |
| `fstree` | [![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg?flag=store-fstree)](https://codecov.io/gh/malivvan/tempest?flag=store-fstree) |
| `series` | [![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg?flag=store-series)](https://codecov.io/gh/malivvan/tempest?flag=store-series) |
| `vector` | [![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg?flag=store-vector)](https://codecov.io/gh/malivvan/tempest?flag=store-vector) |
| `search` | [![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg?flag=store-search)](https://codecov.io/gh/malivvan/tempest?flag=store-search) |
| `graphs` | [![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg?flag=store-graphs)](https://codecov.io/gh/malivvan/tempest?flag=store-graphs) |
| `object` | [![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg?flag=store-object)](https://codecov.io/gh/malivvan/tempest?flag=store-object) |
| `events` | [![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg?flag=store-events)](https://codecov.io/gh/malivvan/tempest?flag=store-events) |
| `queues` | [![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg?flag=store-queues)](https://codecov.io/gh/malivvan/tempest?flag=store-queues) |
| `system` | [![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg?flag=store-system)](https://codecov.io/gh/malivvan/tempest?flag=store-system) |
| `ledger` | [![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg?flag=store-ledger)](https://codecov.io/gh/malivvan/tempest?flag=store-ledger) |

### Codecs

| Codec | Coverage |
|-------|----------|
| `msgp` | [![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg?flag=codec-msgp)](https://codecov.io/gh/malivvan/tempest?flag=codec-msgp) |
| `json` | [![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg?flag=codec-json)](https://codecov.io/gh/malivvan/tempest?flag=codec-json) |

### Services

| Package | Coverage |
|---------|----------|
| `backup` | [![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg?flag=backup)](https://codecov.io/gh/malivvan/tempest?flag=backup) |
| `cluster` | [![codecov](https://codecov.io/gh/malivvan/tempest/branch/master/graph/badge.svg?flag=cluster)](https://codecov.io/gh/malivvan/tempest?flag=cluster) |

The `codec-json` flag is wired in advance; its badge shows data once the
`codec/json` package lands.

## Installation

tempest requires Go 1.27.4 or later and a writable path for the database file.
It is pure Go and builds and tests with `CGO_ENABLED=0`.

```sh
go get github.com/malivvan/tempest
```

The module contains the root `tempest` package and the store packages under
`store/`:

| Package | Import path | Guide |
|---------|-------------|-------|
| `tempest` | `github.com/malivvan/tempest` | this file |
| `record` | `github.com/malivvan/tempest/store/record` | [store/record/README.md](store/record/README.md) |
| `fstree` | `github.com/malivvan/tempest/store/fstree` | [store/fstree/README.md](store/fstree/README.md) |
| `series` | `github.com/malivvan/tempest/store/series` | [store/series/README.md](store/series/README.md) |
| `vector` | `github.com/malivvan/tempest/store/vector` | [store/vector/README.md](store/vector/README.md) |
| `search` | `github.com/malivvan/tempest/store/search` | [store/search/README.md](store/search/README.md) |
| `graphs` | `github.com/malivvan/tempest/store/graphs` | [store/graphs/README.md](store/graphs/README.md) |
| `object` | `github.com/malivvan/tempest/store/object` | [store/object/README.md](store/object/README.md) |
| `system` | `github.com/malivvan/tempest/store/system` | [store/system/README.md](store/system/README.md) |

API reference: [pkg.go.dev/github.com/malivvan/tempest](https://pkg.go.dev/github.com/malivvan/tempest).

### Migrating from Harbor

The project was renamed from Harbor to tempest, and the persisted identifiers
moved with it: the key-derivation labels are now `tempest/...` (so every derived
key changed), and the schema bucket, index sentinel and prefix, legacy graph
bucket names, vector payload key and default file names use `tempest` too. A
store written by Harbor v0.3.0 or earlier therefore cannot be opened by this
build, and `Import` accepts the `tempest-export` container rather than the old
`harbor-export` one, so old exports do not import directly either. Keep a
v0.3.0 checkout if you still need to read data written by it.

## Quick start

```go
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/malivvan/tempest"
	"github.com/malivvan/tempest/store/series"
)

type User struct {
	ID    int    `tempest:"id,increment"`
	Name  string `tempest:"index"`
	Email string `tempest:"unique"`
}

func main() {
	ctx := context.Background()

	store, err := tempest.Open(ctx, "app.db", 0o600, &tempest.Options{
		Password: "correct horse battery staple",
	})
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			log.Println("close:", err)
		}
	}()

	// Structured records and indexes.
	user := User{Name: "alice", Email: "alice@example.com"}
	if err := store.Record(nil).Save(ctx, &user); err != nil {
		log.Fatal(err)
	}

	var found User
	if err := store.Record(nil).One(ctx, "Email", "alice@example.com", &found); err != nil {
		log.Fatal(err)
	}
	fmt.Println("saved user:", found.ID, found.Name)

	// Time-series points.
	cpuSeries := store.Series(nil).Series("cpu")
	if err := cpuSeries.Insert(ctx, series.Point{
		Timestamp: time.Now().UnixNano(),
		Value:     0.42,
	}); err != nil {
		log.Fatal(err)
	}

	// A file system inside the same database.
	vfs, err := store.Fstree(nil).Open("documents")
	if err != nil {
		log.Fatal(err)
	}
	f, err := vfs.Create("/notes.txt")
	if err != nil {
		log.Fatal(err)
	}
	if _, err := f.Write([]byte("hello from tempest")); err != nil {
		log.Fatal(err)
	}
	if err := f.Close(); err != nil {
		log.Fatal(err)
	}

	// `store.Close` flushes buffered vector writes and closes the database.
}
```

`tempest.Open` takes ownership of the bbolt handle it opens: `Store.Close` flushes
pending vector writes and closes it. The sub-store packages (`record.Open`, `fstree.Open`,
`series.Open`, `vector.Open`) borrow a caller-owned `*bolt.DB` instead and never close
it. See [Database lifecycle](#database-lifecycle).

## Opening a store

`tempest.Open` opens or creates the database and returns `*tempest.Store`:

```go
store, err := tempest.Open(ctx, "app.db", 0o600, &tempest.Options{
	Password: "correct horse battery staple",

	// Optional: tune Argon2id for a new store. These are the defaults.
	KDFTime:    3,
	KDFMemory:  64 * tempest.MiB, // KiB
	KDFThreads: 4,
})
if err != nil {
	log.Fatal(err)
}
defer func() {
	if err := store.Close(); err != nil {
		log.Println("close:", err)
	}
}()
```

`tempest.Open` builds the underlying bbolt handle from
`tempest.DefaultBoltOptions`, so a default store is already crash-safe:

- `NoSync`, `NoGrowSync` and `NoFreelistSync` stay `false`. Each commit
  fdatasyncs its data pages and then its meta page, file growth is truncated and
  synced before pages are written into it, and the free-page list is durable.
  After a crash the database reopens from the newest valid meta page and loses
  at most the transaction that had not committed.
- `FreelistType` is `bolt.FreelistMapType`, which keeps allocation fast once a
  long-lived store fragments instead of degrading to a linear scan.
- `Timeout` is two seconds, so a lock held by another process fails the open
  instead of hanging it forever.

Every other bbolt field is set explicitly too — `MmapFlags`, `InitialMmapSize`,
`PageSize` and `MaxSize` to `0`, `OpenFile` and `Logger` to `nil`,
`NoStatistics` to `false`, `PreLoadFreelist` to `true` — so a bbolt release
cannot change the store's behaviour quietly. Each field carries a comment in
`tempest.DefaultBoltOptions` explaining the choice.

`tempest.Options` passes through the settings a caller may reasonably need —
`Timeout`, `InitialMmapSize`, `MaxSize`, `Mlock`, `NoSync` and `Logger` — and
every other bbolt setting stays at the default. Their zero values select the
default, so `&tempest.Options{Password: "..."}` is complete. To start from a
custom bbolt configuration, set `Options.BoltOptions`; the passthrough fields
are then applied on top of it, and a zero `Timeout` still falls back to the
two-second lock timeout. `NoSync: true`
trades durability for write speed, while `Mlock` and `InitialMmapSize` tune
memory rather than consistency. `DefaultBoltOptions` is a variable: copy it
before changing a field when you open a bbolt handle yourself (for example to
pass the same database to `record.Open`), and do not mutate it in place, because
it is the default for every store in the process.

A nil `options` value is accepted and selects every default, including a
passwordless store.

Important properties:

- A database with no header is **bootstrapped**: a random 32-byte secret is
  written to the unencrypted header, the store seed is derived from it (mixed
  with the Argon2id-derived password key when `Password` is set), and the sealed
  canary is stored beside them. An existing database re-derives the seed from
  its header and verifies the canary, so a wrong password fails with
  `ErrInvalidPassword`.
- The password is optional and there is exactly one, with no username. Without
  one, the seed derives from the header's public secret: that is obfuscation,
  not confidentiality. `Store.Rotate` adds, changes or removes the password
  later. `KDFTime`, `KDFMemory` and `KDFThreads` apply when a password is set;
  an existing password always uses its stored Argon2id costs.
- `Encrypt` and `Ledger` are per-open choices, not persisted. Their zero value
  (`EncryptAll`, `LedgerAll`) selects everything, `EncryptNone` and `LedgerNone`
  are the maximum `uint16` and select nothing, and any other value selects the
  bits that are set. `Store.Flags()` and `Store.LedgerFlags()` report the
  selection in that same vocabulary.
- `Store.Close` flushes buffered vector writes and closes the database that
  `Open` created. It is safe to call twice, and the sub-store accessors return
  `nil` afterwards.
- The accessors are `Record`, `Fstree`, `Series`, `Vector`, `Search`, `Graphs`,
  `Objects`, `Events` and `Queues`. Passing path segments roots the same store
  under another bucket, which is how two isolates share one file without
  sharing data.

`Options.Validate()` performs the checks `Open` applies — complete and bounded
Argon2id parameters, and valid encryption and ledger selections — without
touching the file. The sub-store configs expose the same `Validate()`/
`Normalize()` pair, and their `Open` functions use it.

Select encryption with `Options.Encrypt`: `EncryptNone` for an unencrypted
store, or explicit bits for a subset. See [Encryption](#encryption) for the
flags, rotation rules and threat model.

## Records with `record`

A record store can also apply a per-field policy, for regulated data that must be
sealed, redacted or kept out of the indexes:

```go
store, err := tempest.Open(ctx, "app.db", 0o600, &tempest.Options{
	Password: "correct horse battery staple",
})
// On a sub-store opened directly:
cfg := record.Config{Secret: key}.WithFieldPolicy("Email", record.FieldPolicy{Sealed: true})
```

A sealed field is ciphertext at rest even when the store keeps its other values in
plaintext, and looking up a sealed or non-indexable field returns
`record.ErrFieldNotQueryable` instead of a wrong answer. See
[store/record/README.md](store/record/README.md#field-policies).


Map Go structs to buckets, declare indexes with struct tags, and query with
`One`, `Find`, `All`, `Range`, `Prefix`, or the matcher API.

Declare a struct and describe indexes with the `db` struct-tag namespace:

```go
type User struct {
	ID        int       `tempest:"id,increment"`
	Name      string    `tempest:"index"`
	Email     string    `tempest:"unique"`
	Team      string    `tempest:"index"`
	CreatedAt time.Time `tempest:"index"`
}
```

Supported tags are:

| Tag | Meaning |
|-----|---------|
| `id` | Primary key. A field named `ID` is used when no tag is present. |
| `increment` | Auto-increments integer fields. `increment=100` sets the start. |
| `index` | Creates a list index for the field. |
| `unique` | Creates a unique index for the field. |
| `inline` | Flattens an embedded struct into the parent. |

Implement `record.BucketNamer` (`TempestBucketName() string`) for a custom bucket
name. Runtime-created structs can use `records.From("bucket")` to provide an
explicit bucket.

### Save and fetch

```go
users := store.Record(nil)

u := User{Name: "alice", Email: "alice@example.com", Team: "core"}
if err := users.Save(ctx, &u); err != nil {
	return err // duplicate unique values match record.ErrAlreadyExists
}

var found User
if err := users.One(ctx, "Email", "alice@example.com", &found); err != nil {
	return err // no match matches record.ErrNotFound
}
```

`Save` creates the bucket and indexes on first use, assigns auto-increment
values, and enforces unique constraints. `Update` updates non-zero fields;
`UpdateField` updates one field, including zero values. The primary key cannot
be updated (`record.ErrImmutableID`).

### Find, range, prefix

```go
var team []User
err := users.Find(ctx, "Team", "core", &team, record.Limit(20), record.Skip(0))

var all []User
err = users.All(ctx, &all)
err = users.AllByIndex(ctx, "CreatedAt", &all, record.Reverse())

var recent []User
err = users.Range(ctx, "CreatedAt", since, time.Now(), &recent)

var prefixed []User
err = users.Prefix(ctx, "Name", "al", &prefixed)
```

`Find`, `Range` and `Prefix` return `record.ErrNotFound` when nothing matches; use
`All` if you want an empty slice contract. Pagination and ordering are
`FindOption` values: `record.Limit`, `record.Skip` and `record.Reverse`.

### Multi-get by key

`GetMany` reads a batch of records by primary key in one transaction, in request
order, returning the missing IDs separately:

```go
var users []User
missing, err := store.Record(nil).GetMany(ctx, []any{"u1", "u2"}, &users)
```

### Projection

`Project` limits decoding to the fields you need:

```go
var docs []Doc
err := store.Record(nil).Select().Project("ID", "Metadata").Find(ctx, &docs)
```

The JSON codec decodes only the requested top-level fields; a custom codec
without projected decoding falls back to a full decode and zeroes the rest.
Matchers and ordering cannot be combined with a projection. See
[store/record/README.md](store/record/README.md#projection).

### References

A `ref` tag ties a record to another bucket's primary key:

```go
type Chunk struct {
	ID    string `tempest:"id"`
	DocID string `tempest:"index,ref=Doc,ondelete=cascade"`
}
```

Saving a chunk requires the referenced `Doc` to exist. Deleting or dropping a
`Doc` is blocked by default (`ErrReferenceViolation`) or cascades to the
referencing records when `ondelete=cascade` is set; `ValidateSchema` catches a
misspelled target at startup. See
[store/record/README.md](store/record/README.md#references-and-cascades).

### Aggregation

`Aggregate` groups records and computes measures without materializing them:

```go
res, err := store.Record(nil).From("Sale").Aggregate(ctx, record.AggregateSpec{
	GroupBy:  []string{"Kind"},
	Measures: []record.Measure{{Alias: "total", Type: record.MeasureSum, Field: "Amount"}},
	Having:   []record.Having{{Alias: "total", Op: record.HavingGTE, Value: 100}},
	OrderBy:  "total",
	Desc:     true,
})
```

Measures include count, sum, average, min/max, median, percentile, and sample
or population standard deviation. `TimeBucket` groups a timestamp by second,
minute, hour, day or week; `Missing` and `NonNumeric` choose how unusable values
are treated. See [store/record/README.md](store/record/README.md#aggregation).

### Matcher queries

```go
import "github.com/malivvan/tempest/store/record/q"

var admins []User
err := users.Select(q.In("Team", []string{"core", "admin"})).
	OrderBy("CreatedAt").
	Limit(50).
	Find(ctx, &admins)

count, err := users.Select(q.Lt("CreatedAt", cutoff)).Count(ctx, &User{})
err = users.Select(q.Eq("Team", "blocked")).Delete(ctx, &User{})
```

Matchers include `Eq`, `StrictEq`, `Gt`, `Gte`, `Lt`, `Lte`, `In`, `Re`,
`EqF`, `GtF`, `LtF`, and the combinators `And`, `Or`, `Not`.

### Revisions, conditional writes and expiry

`Save`, `Update`, `UpdateField` and `UpdateIf` bump a per-record revision.
`UpdateIf` and `DeleteIf` take a `record.Precondition`, so a stale writer gets
`record.ErrConflict` instead of overwriting a newer value.

With `Options.Expiry`, `SetExpiry` attaches a TTL to a record without rewriting
it. Reads hide expired records, `record.WithExpired(ctx)` includes them for
ledger, and `SweepExpired` removes them in bounded batches per type. Expiry is a
per-open option: open every store that writes or reads expiring records with
`Expiry: true`.

```go
rev, err := users.Revision(ctx, &u)
next, err := users.UpdateIf(ctx, &u, record.Precondition{Revision: rev})
err = users.SetExpiry(ctx, &u, time.Now().Add(7*24*time.Hour))
expired, err := users.SweepExpired(ctx, &User{}, time.Now(), 100)
```

With `Options.Tombstone`, `DeleteStructWith(..., record.DeleteOptions{Soft: true})`
hides a record without removing its bytes; `Restore` brings it back,
`record.WithDeleted(ctx)` includes it for ledger, and `PurgeDeleted` hard-deletes
old tombstones. A normal `Save` or `Update` resurrects a soft-deleted record.

With `Options.History`, every create, update and hard delete records a
revision; `History`, `AsOf`, `Diff` and `TrimHistory` read and prune them
without changing the live record.

`Options.RecordSchemas` registers typed validation and migration plans:
defaults, required fields, enums, and contiguous `TypeStep` chains applied by
`MigrateTypes` in one transaction with a per-type version.

The same TTL shape exists on the other stores: `Collection.SetExpiry` on
vectors and `Index.UpsertWithExpiry` on full-text documents hide expired entries
from reads and expose a bounded sweep. Both upgrade the store to format 2 on
first use, which an older build refuses.

### Transactions

tempest exposes callback-managed transactions only:

```go
err := users.WriteTransaction(ctx, func(tx record.Node) error {
	if err := tx.Save(ctx, &from); err != nil {
		return err
	}
	return tx.Save(ctx, &to)
})
```

A returned error rolls back. If the context is cancelled before commit, the
transaction is rolled back and `ctx.Err()` is returned. Panics propagate after
bbolt unwinds the transaction. Read-only work uses `ReadTransaction`.

To mix tempest operations with raw bbolt writes, attach tempest to a transaction
you own:

```go
tx, err := brecord.Begin(true)
if err != nil {
	return err
}
defer tx.Rollback()

txn, err := users.Attach(tx)
if err != nil {
	return err
}
if err := txn.Save(ctx, &record); err != nil {
	return err
}
if _, err := tx.CreateBucketIfNotExists([]byte("ledger")); err != nil {
	return err
}
return tx.Commit()
```

tempest never commits or rolls back an attached transaction.

### Nested buckets and key/value access

```go
notes := users.From("notes")       // nested bucket
private := notes.From("private")   // deeper still

err := users.Set(ctx, "sessions", sessionID, &session)
var session Session
err = users.Get(ctx, "sessions", sessionID, &session)

raw, err := users.GetBytes(ctx, "cache", "key")
err = users.SetBytes(ctx, "cache", "key", []byte("value"))
exists, err := users.KeyExists(ctx, "sessions", sessionID)
err = users.Delete(ctx, "sessions", sessionID)
```

Full reference: [store/record/README.md](store/record/README.md).

## Files with `fstree`

An `absfs`-compatible file system stored in the same bbolt file. File systems
are named, so one store can hold many independent roots.

```go
vfs, err := store.Fstree(nil).Open("documents")
if err != nil {
	return err
}

if err := vfs.MkdirAll("/reports/2026", 0o755); err != nil {
	return err
}

f, err := vfs.Create("/reports/2026/q1.txt")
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
```

Common operations:

```go
err = vfs.Rename("/reports/2026/q1.txt", "/reports/2026/q1-final.txt")
err = vfs.Truncate("/reports/2026/q1-final.txt", 0)
err = vfs.Symlink("/reports/2026/q1-final.txt", "/latest.txt")

names, err := vfs.ReadDir("/reports")
info, err := vfs.Stat("/latest.txt")
link, err := vfs.Readlink("/latest.txt")
```

`fstree` supports symbolic links, `filepath.Walk`-style traversal, concurrent
`FastWalk`, read-only snapshots, an inode cache, external content back ends, and
chunked encrypted content.

### Application files and sessions

A named file system is a good home for application state that is naturally a
file: JSON sessions, uploaded documents, generated reports. Keep the meaning of
those files in the application; tempest only stores them.

```go
app, err := store.Fstree(nil).Open("app")
err = app.MkdirAll("/sessions", 0o755)

f, err := app.Create("/sessions/alice.json")
_, err = f.Write(sessionJSON)
err = f.Close()

// Later, or after reopening the store:
body, err := app.ReadFile("/sessions/alice.json")
```

The files live in the same encrypted database, participate in cross-store
transactions, and are included in `Backup`/`Export` and fstree snapshots. A session
file is not a security boundary: anything holding the password can read it, so
do not put a bearer token there that the application would not otherwise trust.

### Walk

`file.Walk` has the shape of `filepath.Walk`:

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

For large trees, `file.FastWalk` traverses concurrently and passes an
`io/fs.DirEntry` instead of a full `FileInfo`:

```go
err := file.FastWalk(vfs, "/", func(path string, d iofs.DirEntry, err error) error {
	if err != nil {
		return err
	}
	fmt.Println(path)
	return nil
})
```

### Snapshots

```go
snap, err := vfs.CreateSnapshot("before-import")
if err != nil {
	return err
}
defer snap.Release()

data, err := snap.ReadFile("/reports/2026/q1-final.txt")
err = snap.CopyToFS("/reports/2026/q1-final.txt", "/restored.txt")
```

Snapshots are read-only and materialized in memory when created. They do not
pin the bbolt read transaction, so they do not block writers or grow the
database file.

### Encryption and content storage

`fstree.Config` enables encryption per store; `Config.ChunkSize` stores encrypted
content as independently sealed chunks. When using the root package, encryption
is selected at `tempest.Open` time instead:

```go
store, err := tempest.Open(ctx, "encrypted.db", 0o600, &tempest.Options{
	Password: password,
	Encrypt:  tempest.EncryptFSTree,
})
```

Opening `fstree` directly with a caller-owned `*bolt.DB` gives full control over
the key and chunk size:

```go
fsStore, err := fstree.Open(ctx, bdb, fstree.Config{
	Root:            [][]byte{[]byte("fstree")},
	Secret:          key, // 32 bytes
	EncryptMetadata: true,
	EncryptContent:  true,
	ChunkSize:       64 * 1024,
})

vfs, err := fsStore.Open("vault")
```

### The `absfs` interface and paths

`fstree` implements the module's internal `absfs` interfaces (`Filer`,
`FileSystem` and `SymlinkFileSystem`). The in-tree `fstree.S3FS` adapter implements
the `Filer` subset, and the interfaces make file systems work with standard
`io/fs` functions. The interface package itself is internal and cannot be
imported by other modules.

All tempest file systems use Unix-style `/` paths on every platform. On
Windows, drives are `/c/`, `/d/`, etc., and UNC paths are `//server/share`.
Use `path.Join` for virtual paths (`filepath.Join` can introduce backslashes);
convert to native paths only when calling OS APIs. `ReadDir`, `ReadFile` and
`Sub` follow `io/fs` conventions, and `Sub` returns a read-only view.

As with upstream absfs, a `FileSystem` wrapper keeps per-instance working
directory state. Avoid sharing one wrapper across goroutines that use `Chdir`
or relative paths; prefer absolute paths, one wrapper per goroutine, or
external synchronization. Individual `File` values should be used by a single
goroutine. See [AGENTS.md](AGENTS.md#internalabsfs) for the interface contracts
and implementer guidance.

Full reference: [store/fstree/README.md](store/fstree/README.md).

## Time series with `series`

Points are keyed by their timestamp, so no secondary index is needed for range
scans. Series carry labels and an optional retention policy.

```go
series := store.Series(nil).Series("requests")
now := time.Now().UnixNano()

if err := series.Insert(ctx, series.Point{Timestamp: now, Value: 148}); err != nil {
	return err
}

if err := series.InsertMany(ctx, []series.Point{
	{Timestamp: now - int64(time.Minute), Value: 120},
	{Timestamp: now - 2*int64(time.Minute), Value: 133},
}); err != nil {
	return err
}

points, err := series.Range(ctx, now-int64(time.Hour), now)
first, err := series.First(ctx)
last, err := series.Last(ctx)
count, err := series.Count(ctx)
```

Timestamps are Unix nanoseconds and ranges are inclusive on both ends. Points
are stored in chronological key order, so `Range` and `RangeEach` stream in
time order without an index. `Insert` replaces a point with the same timestamp;
`InsertMany` accepts out-of-order timestamps and the last value wins.

### Multi-get by key

`GetMany` reads a batch of records by primary key in one transaction, in request
order, returning the missing IDs separately:

```go
var users []User
missing, err := store.Record(nil).GetMany(ctx, []any{"u1", "u2"}, &users)
```

### Projection

`Project` limits decoding to the fields you need:

```go
var docs []Doc
err := store.Record(nil).Select().Project("ID", "Metadata").Find(ctx, &docs)
```

The JSON codec decodes only the requested top-level fields; a custom codec
without projected decoding falls back to a full decode and zeroes the rest.
Matchers and ordering cannot be combined with a projection. See
[store/record/README.md](store/record/README.md#projection).

### References

A `ref` tag ties a record to another bucket's primary key:

```go
type Chunk struct {
	ID    string `tempest:"id"`
	DocID string `tempest:"index,ref=Doc,ondelete=cascade"`
}
```

Saving a chunk requires the referenced `Doc` to exist. Deleting or dropping a
`Doc` is blocked by default (`ErrReferenceViolation`) or cascades to the
referencing records when `ondelete=cascade` is set; `ValidateSchema` catches a
misspelled target at startup. See
[store/record/README.md](store/record/README.md#references-and-cascades).

### Aggregation

```go
samples, err := series.Aggregate(ctx, start, end, int64(time.Minute), series.AggAvg)
```

Aggregations are `AggMin`, `AggMax`, `AggAvg`, `AggSum`, `AggCount`,
`AggFirst` and `AggLast`. Each returned sample timestamp is the aligned start
of its window.

### Rollups

`CreateRollup` materializes an aggregate from a source series into a target at
fixed windows; `OnInsert` keeps the current window current, and
`RunRollups` backfills a range. `SeriesMatching` selects series by labels.
See [store/series/README.md](store/series/README.md#rollups).

### Labels and retention

```go
err = series.SetLabels(ctx, map[string]string{"host": "web-1"})
labels, err := series.Labels(ctx)

err = series.SetRetention(ctx, series.Retention{
	MaxAge:    24 * time.Hour,
	MaxPoints: 100_000,
})
removed, err := series.EnforceRetention(ctx, time.Now().UnixNano())
```

Retention policies are persisted with the series and enforced automatically by
`Insert`/`InsertMany`. `Store.EnforceRetention` applies every persisted policy.
`Store.SetNow` injects a clock for deterministic tests. Full reference:
[store/series/README.md](store/series/README.md).

## Vectors with `vector`

Collections store fixed-dimension vectors with payload filters. Choose HNSW for
large collections or `FlatIndex` for exact search.

```go
docs, err := store.Vector(nil).NewCollection("docs", 3, vector.Cosine, true)
if err != nil {
	return err
}

err = docs.Upsert([]vector.PointStruct{
	{
		ID:      "doc-1",
		Vector:  []float32{1, 0, 0},
		Payload: vector.Payload{"lang": "en", "year": 2026},
	},
	{
		ID:      "doc-2",
		Vector:  []float32{0, 1, 0},
		Payload: vector.Payload{"lang": "de", "year": 2025},
	},
})
if err != nil {
	return err
}

hits, err := docs.Search([]float32{1, 0, 0}, nil, 5)
```

Distance metrics are `vector.Cosine`, `vector.Euclid` and `vector.Dot`. Pass `true` as
the last `NewCollection` argument for HNSW; pass `false` for exact flat search.
Results are ordered by relevance: descending for Cosine/Dot, ascending for
Euclid.

An HNSW collection can keep an index snapshot so a reopen loads the graph
instead of rebuilding it:

```go
docs, err := store.Vector(nil).NewCollectionWithOptions(vector.CollectionOptions{
	Name:      "docs",
	VectorLen: 3,
	Metric:    vector.Cosine,
	UseHNSW:   true,
	Index:     vector.IndexOptions{Persist: true},
})
stats := docs.IndexStats() // Points, Layers, Bytes, Stale, Kind, Persisted
```

The snapshot records a digest of the point set it was built from, so a stale,
corrupt or foreign snapshot is ignored and the index is rebuilt rather than
serving a graph that hides a newer point. `Collection.CompactIndex` writes it on
demand and `Collection.RebuildIndex` rebuilds the index from the stored points;
flat collections keep no snapshot, because loading one is a copy rather than a
graph construction.

### Filters

```go
filter := &vector.Filter{
	Must: []vector.Condition{
		{Key: "lang", Type: vector.MatchTypeExact, Match: vector.MatchValue{Value: "en"}},
		{Key: "year", Type: vector.MatchTypeRange, Range: &vector.RangeValue{GTE: 2020}},
	},
	MustNot: []vector.Condition{
		{Key: "status", Match: vector.MatchValue{Value: "deleted"}},
	},
}

hits, err := docs.Search(query, filter, 10)
_, err = docs.Delete(nil, filter) // delete every match
```

`Must` conditions all have to match; no `MustNot` condition may match. Condition
types are `MatchTypeExact`, `MatchTypeRange`, `MatchTypePrefix`,
`MatchTypeContains` and `MatchTypeRegex`. Numbers compare numerically across
Go types, so a filter built with `5` keeps matching after a round-trip that
returns `int64`.

### Radius search

`RangeSearch` returns every point within a distance rather than a fixed top-K:

```go
hits, err := docs.RangeSearch(query, 0.25, nil)
capped, err := docs.RangeSearchN(query, 0.25, nil, 100)
```

The radius is a distance in the collection's metric space (Euclidean distance,
`1 - cosine similarity`, or `-dot`), the score is the same value `Search`
reports, and the scan is exact for both Flat and HNSW collections.

`FacetCounts` counts string payload values over the points a filter selects:

```go
facets, err := docs.FacetCounts(vector.FacetRequest{
	Fields:    []string{"kind", "lang"},
	MaxValues: 10, // 0 keeps every value
})
```

Values are ordered by count then value, `MaxValues` keeps the most frequent,
and `Total` reports the matching points before truncation. Counts cover the
filtered collection, not a previous search result.

### Buffering and lifecycle

`Upsert` updates the in-memory index immediately and buffers points for bbolt.
The buffer is flushed when `vector.DefaultFlushThreshold` points accumulate, or
when you call `docs.Flush()` / `store.Close()`. The root `Store.Close` flushes
the vector store before closing the shared handle.

If you open `vector` directly with your own bbolt handle, call `vecStore.Flush()`
before closing that handle, or use `SetOwnsDB(false)` when the handle is shared.

### Quantization

Enable scalar quantization to reduce stored vector size:

```go
vstore, err := vector.Open(ctx, bdb, vector.Config{
	Root:     [][]byte{[]byte("vector")},
	UseQuant: true, // nil Quantizer selects SQ8
})
```

`bdb` here is a caller-owned `*bolt.DB` opened with `bolt.Open`. The root
package exposes the same setting as `tempest.Options{UseQuant: true}`.

The quantization mode is persisted in collection metadata: reopening a
quantized collection without quantization, or a plaintext collection with
quantization, is rejected. The quantizer implementation itself is not recorded;
use the same one for every process that opens the collection.

Full reference: [store/vector/README.md](store/vector/README.md).

## Ownership scope

Every store that carries tenant data can enforce ownership from the context.
Scoping is opt-in per store and off by default, so an unscoped store keeps its
on-disk layout and behaviour byte for byte.

```go
store, err := tempest.Open(ctx, "tempest.db", 0o600, &tempest.Options{
	Password: "...",
	Scope: tempest.ScopeOptions{
		Record: record.ScopeFields{Tenant: "Tenant", Subject: "Subject", Visible: "Visible"},
		Search: true,
		Object: true,
		Vector: true, // default for every collection the store creates
	},
})

alice := record.WithScope(ctx, record.Scope{Tenant: "acme", Subject: "alice"})
err = store.Record(nil).Save(alice, &Todo{Title: "buy milk"}) // stamps tenant/subject
var mine []Todo
err = store.Record(nil).All(bobCtx, &mine) // only what bob may read
```

- Visibility: `VisibilityPrivate` (the writing subject only, the default),
  `VisibilityShared` (every subject of the tenant) and `VisibilityTenant` (every
  reader of the tenant, including a service credential that declares no
  subject). A tenant never matches another tenant.
- The predicate is one type in `internal/scope`, re-exported by `record`, so a
  single context drives a record write, a search upsert and an object put alike,
  and `WriteTransaction` needs no extra plumbing: the callback's context carries
  the scope.
- A scoped store without a context scope fails closed, a foreign record reads as
  not-found (never as forbidden), and a write that targets another scope's row
  is refused. `vector` uses context-aware methods
  (`UpsertContext`/`SearchContext`/...) because its API had no context before.
- Scoping is a per-open option: `record` uses `ScopeFields`, `search` and
  `object` use their `Scope` flag, and `vector` records `CollectionMeta.Scope`
  per collection. Open a scoped store without the option and reads are not
  filtered, so keep the option on every open that stores scoped data.

## Full-text search with `search`

`search` indexes documents by id and ranks matches with BM25. It lives in the same
database and participates in cross-store transactions.

```go
idx, err := store.Search(nil).Open("articles", search.Config{})
if err != nil {
	return err
}

err = idx.Upsert(ctx, "article-42", "tempest keeps records, files, series and vectors")
hits, err := idx.Search(ctx, "vectors", 10) // []search.Hit, best first
```

Two tokenizers are built in: `search.Words()` (the default) splits on Unicode
letters and digits and lowercases; `search.WordsWithCJK()` adds overlapping
trigrams for Han, Hiragana, Katakana and Hangul so CJK text matches substrings
without a dictionary segmenter. The analyzer, tokenizer and BM25 parameters
(`K1` 1.2, `B` 0.75 by default) are fixed when an index is created and checked
on reopen.

Wrap a tokenizer in an `Analyzer` to add stopword, stemmer or synonym filters;
the chain runs on both the indexed text and the query:

```go
idx, err := store.Search(nil).Open("articles", search.Config{
	Analyzer:  search.NewAnalyzer(search.Words(), search.Stopwords("en"), search.Stemmer("en")),
	StoreText: true, // keep the text so Reindex can rebuild the index later
})
```

Changing the analyzer of an existing index fails with
`search.ErrInvalidConfig`. Open it with `AllowAnalyzerChange` and call
`Index.Reindex` to rebuild every posting list from the retained text; without
`StoreText` the text is not kept and `Reindex` returns
`search.ErrTextUnavailable`.

`Index.SearchQuery` takes a structured query when one string is not enough:
explicit terms, prefixes, phrases, fuzzy terms, per-term boosts, AND semantics
with `Require`, and snippets that are byte ranges of the indexed text so a caller
can highlight the original document. Phrases need `Config.Positions`; snippets
need `Config.StoreText`. A query the index cannot answer faithfully — a prefix or
fuzzy term on an index with encrypted term keys, a phrase without positions —
returns a typed error instead of a broader result set.
`Index.SearchQueryPage` pages such a query with a shape-checked cursor. See
[store/search/README.md](store/search/README.md#structured-queries) for the
details.

Values are sealed when value encryption is enabled, following the
`EncryptRecordValues` flag. Term keys are plaintext unless `Config.EncryptTokens` is
set; encrypting them hides the vocabulary but still leaks equality and result
sizes. See [store/search/README.md](store/search/README.md) for the layout, errors and limits.

### Hybrid retrieval

`Store.HybridSearch` runs the lexical arm (BM25) and the dense arm (vector) and
fuses them in one call. Both arms share an ID namespace; a payload filter is
evaluated against the vector collection and also removes lexical hits that have
no matching point. RRF is the default fusion; weighted fusion normalizes each
arm first. A cursor makes the fused list pageable.

```go
hits, next, err := store.HybridSearch(ctx, tempest.HybridRequest{
	Text:      "quiet evenings",
	TextIndex: "memories",
	Vector:    queryEmbedding,
	VectorCol: "memories",
	Filter:    &vector.Filter{ /* ... */ },
	TopK:      10,
})
```

Each hit reports its lexical and dense contributions and a `Why` list, so the
caller can explain or rerank without running the arms again. Ranking policy
(decay, importance, prompt budgeting) stays in the caller.

The root package supplies the ingest half too: `Split` cuts text at sentence,
paragraph or rune boundaries with byte offsets and SHA-256 digests;
`WithProvenance` stamps the chunk's document id, index and offsets into a vector
payload, and `WindowFilter` fetches a chunk's neighbours. They are helpers rather
than a store, so they live beside the rank fusion (`Fuse`, `RRF`, `Weighted`) in
`tempest` itself, and `ChunkOptions` configures a split.

`Store.SetRetrievalSink` receives a `RetrievalEvent` after each successful
hybrid call: the query, the returned IDs, the latency and the stages that
contributed. `search.Index.SearchExplain` and
`vector.Collection.SearchExplain` return the same hits with their score
breakdown, so a caller can explain a result without re-running the arms.

## Object storage: `object` and `backup`

tempest has an independent flat object store and a `backup` package built on it:

- **`store/object`** owns a dedicated root bucket, so it works without the file
  store. A bucket is a namespace and a key is a slash-separated name inside it.
  Keys containing a `..` segment are rejected, so a key can never address a
  sibling bucket. `Put` consumes the whole reader before writing, so a failed
  reader leaves the previous content unchanged.
- **`backup`** takes content-addressed, incremental point-in-time
  snapshots of the objects under a prefix and restores them. Uploads dedupe by
  content hash, each snapshot carries a complete gzipped manifest, and restore
  verifies the manifest hash before writing anything.

```go
import (
	"github.com/malivvan/tempest/backup"
	"github.com/malivvan/tempest/backup/blobstore"
)

objects := store.Objects(nil)
_, err := objects.Put(ctx, "tenant-a", "reports/q3.pdf", reader, 0, "application/pdf")

snap := backup.New(blobstore.New(objects, "os"), backup.Config{DataPrefix: "os/"})
idx, err := snap.Create(ctx, backup.KindManual, "") // capture
err = snap.Restore(ctx, idx.ID)                      // roll back
```

Data written by the previous file-backed blob implementation is not abandoned:
it remains in the fstree store, and `object.Store.MigrateFromFile` copies a bucket
into the independent store explicitly. See
[store/object/README.md](store/object/README.md) and
[backup/README.md](backup/README.md).

## Utilities

Small packages shared by applications and by tempest itself:

- **`metrics`** defines the dependency-free `Observer` interface the stores
  report counters, histograms, gauges and spans to. A nil observer disables
  instrumentation, and `tempest.Options{Observer: ...}` installs one.
- **`ranking`** combines ranked lists with reciprocal rank fusion, the usual
  way to merge full-text and vector results whose scores are not comparable.
  Ranking policy and list selection stay in the caller.
- **`vec/doc`** is a document-oriented facade over `vector`: id, content,
  embedding and string metadata, with the collection dimension taken from the
  first upsert instead of being known up front. See
  [store/vector/doc/README.md](store/vector/doc/README.md).

## Clustering

tempest ships a `cluster` package that replicates a whole store across a
cluster of processes using the [Raft](https://github.com/hashicorp/raft)
consensus algorithm. Each node keeps its own tempest store; writes are
proposed through raft on the leader and applied, in log order, to the same
logical state on every node. Reads are served from the local replica.

```go
node, err := cluster.Open(ctx, cluster.Config{
    NodeID:     "node-1",
    BindAddr:   "127.0.0.1:7001",
    Dir:        "./data/node-1",
    Bootstrap:  true, // first node forms the cluster
    StorePath:  "./data/node-1/tempest.db",
    StoreOpts:  &tempest.Options{Password: "shared-secret"},
})

// Writes go through the replicated facades (leader only).
err = node.Record().Save(ctx, &User{ID: "u1", Name: "alice"})
err = node.Series().Insert(ctx, "cpu", series.Point{Timestamp: now, Value: 42})
err = node.Search().Upsert("docs", "d1", "alpha beta")
err = node.Objects().Put("tenant", "a/b.txt", data)
err = node.Graphs().UpsertNode("social", &graphs.Node{ID: "a", Type: "person"})

// Reads hit the local store directly.
var u User
_ = node.Store().Record(nil).One(ctx, "ID", "u1", &u)
```

Every node in a cluster must use the same password. A second node opens with
`Bootstrap: false` and joins the leader with `Join`; nodes leave with `Leave`.
Off-leader writes return `cluster.ErrNotLeader`, and `Leader` reports the
current leader's address for client-side redirect. See
[cluster/README.md](cluster/README.md) for the full API, the consistency
model and deployment notes.

## Encryption

Values are sealed with XChaCha20-Poly1305 by default. The store seed derives
from the header's random secret plus, optionally, an Argon2id-stretched
password and a TPM-sealed platform secret; it derives an independent key per
store. The password is never stored, and the platform secret is stored only
sealed to the TPM. A wrong password derives a different seed, so opening the sealed header
canary fails with `ErrAuthFailed`, and a store's own marker catches an
encryption-mode mismatch, so neither returns garbage.

```go
store, err := tempest.Open(ctx, "app.db", 0o600, &tempest.Options{
	Password: "correct horse battery staple",
	Encrypt:  tempest.EncryptRecord | tempest.EncryptSeries,
})
```

Use `EncryptNone` to create an unencrypted store, or choose individual flags:

| Flag | Protects |
|------|----------|
| `EncryptRecordKeys` | db primary keys, index values, key/value keys |
| `EncryptRecordValues` | db record and key/value values |
| `EncryptRecordMetadata` | db auto-increment counters |
| `EncryptFSTreeContent` | fstree content and symlink targets |
| `EncryptFSTreeMetadata` | fstree inode blobs (names, modes, sizes, times) |
| `EncryptSeriesValues` | ts point values and series metadata |
| `EncryptSeriesNames` | ts series and metadata names |
| `EncryptVectorPointIDs` | vec point IDs; also the stored point value |
| `EncryptVectorCollectionNames` | vec collection names |
| `EncryptVectorPoints` | vec point blobs and collection metadata |
| `EncryptGraphValues` | graph records |
| `EncryptObjectValues` | object records |

Aggregates (`EncryptRecord`, `EncryptFSTree`, `EncryptSeries`, `EncryptVector`,
`EncryptGraph`, `EncryptObject`, `EncryptEvents`, `EncryptQueues`) combine these
bits. `EncryptAll` is the zero value and selects every component, `EncryptNone`
is the maximum `uint16` and selects none, and any other value selects the
components whose bits are set. `Store.Flags()` reports the selection in the same
vocabulary, so it can be passed straight back into `Options.Encrypt`. The
selection is per open and must match the stored data, because it is not
persisted.

### Platform factor (TPM)

A store can make its seed depend on the machine as well as on a password. The
platform factor is a random 32-byte secret sealed to the local TPM; the header
keeps only the sealed blob, so the secret itself is never written in the clear.

| Password | `Platform.Enabled` | Seed inputs |
|---|---|---|
| no | no | header secret |
| yes | no | header secret + password key |
| no | yes | header secret + platform secret |
| yes | yes | header secret + platform secret + password key |

```go
store, err := tempest.Open(ctx, "app.db", 0o600, &tempest.Options{
	Password: "correct horse battery staple",
	Platform: &tempest.PlatformOptions{
		Enabled: true,
		PCRs:    []int{0, 7}, // optional: bind the seal to measured boot
		// The phrase is shown exactly once, here.
		Mnemonic: func(phrase string) error {
			return yourUI.ShowOnce(phrase)
		},
	},
})
```

- **The phrase is the only recovery.** It is a 24-word BIP39 mnemonic that maps
  back to the exact 32-byte secret, so losing it means losing everything the
  TPM holds. It cannot be read back from the store: `Mnemonic` fires once, when
  the secret is generated.
- **Opening without the TPM** uses `Platform.Recovery` (the phrase) or
  `Platform.RecoverySecret` (the raw 32 bytes). A store that needs its factor
  and cannot get it fails with `ErrPlatformUnavailable`, never with a wrong-seed
  error, so the caller knows to ask for the phrase.
- **`Store.EnablePlatform`** adds the factor to an existing store and returns the
  phrase; **`Store.ReSealPlatform`** re-seals the secret after a TPM is
  replaced, cleared or re-provisioned, without touching the seed or the data.
  `Store.Rotate` can add or remove the factor as part of a rotation, and a
  rotation that only moves the PCR binding does not re-key anything.
- **PCR binding is opt-in tamper evidence.** With `PCRs` the secret unseals only
  while those registers hold the values they had at seal time; a firmware or
  kernel update changes them, so the phrase is required and a re-seal restores
  the TPM path. Without `PCRs` the TPM is a key store, not a boot measurement.
- **No elevated privileges.** The client is pure Go and talks to the kernel
  device directly, preferring `/dev/tpmrm0` (the resource manager) and falling
  back to `/dev/tpm0`; `Platform.Device` overrides both. Access to the node is
  an OS policy decision — typically the `tss` group or a udev rule — and a
  missing or unreadable device is reported, never a panic.
- **The sealed blob is TPM-bound.** It will not unseal on another machine, which
  is the point: the factor is possession of that machine, and the phrase is the
  way to move or recover.

### Opening modes

- Opening an encrypted store with a plaintext config or a different mode fails
  with `ErrWrongMode`.
- Opening an encrypted store with the wrong key fails with `ErrAuthFailed`.
- Asking for encryption on a store that already holds plaintext data fails with
  `ErrWrongMode`.
- `ErrInvalidKey` reports a missing or malformed key; a key must be exactly 32
  bytes.
- `ErrInvalidConfig` reports an internally inconsistent configuration.
- The root package reports an empty or wrong password as `ErrInvalidPassword`
  and malformed metadata as `ErrCorruptStore`.

Migration from plaintext to encrypted storage is not supported. Export the data
and import it into a new encrypted store.

### Rooted views

Passing path segments to an accessor roots the same store under another bucket,
which is how two isolates share one database file without sharing data:

```go
// The conventional root and a rooted view hold separate records.
err := store.Record("tenant-a").Save(ctx, &Order{ID: "o-1", Total: 42})
```

- `Store.Record("tenant-a")`, `Fstree`, `Series`, `Vector`, `Search`, `Graphs`
  and `Objects` all take the same variadic path.
- Every view decrypts with the same per-store key, so a rooted view is a
  namespace, not a separate key domain. Two callers that must not read each
  other's data belong in separate database files with different passwords.
- A store that never uses a path keeps its exact previous layout.

There is no schema registry, no per-schema seed and no crypto-shredding call: a
value is unreadable once the seed that sealed it is gone, which means losing the
password, and nothing in the API deletes a key separately from its data.

### Rotation

`Store.Rotate` adds, changes or removes the store's one password:

```go
err := store.Rotate(ctx, tempest.RotateOptions{
	CurrentPassword: "old-password",
	NewPassword:     "new-password",
	Verify:          true, // VerifyAll every encrypted store first
})
```

- The store seed derives from the secret and the password, so a password change
  re-derives the seed and re-keys every encrypted sub-store. The header secret
  itself does not change.
- `CurrentPassword` may be empty to add a password to a passwordless store, and
  `NewPassword` may be empty to remove it. `KDFTime`, `KDFMemory` and
  `KDFThreads` select the costs for a new password.
- `RotateOptions.Platform` moves the platform factor the same way: `Enabled`
  adds it (generating a secret and handing the phrase to `Mnemonic`) or removes
  it, and `PCRs` re-seals under a new binding. Only a change that alters the seed
  re-keys; a seal-only change, and a rotation that repeats the current password,
  write the header and leave the data alone.
- The rewrite is restartable: a checkpoint is written first, each store is
  re-keyed, and only then is the new header committed. A crash in between
  leaves `ErrRotationIncomplete`, and reopening with either password finishes
  the work.
- The ledger identity derives from the seed, so rotation re-signs with a new
  key. Events signed earlier stay verifiable through the header's
  `PreviousIdentities`.
- Rotation refuses to run while a transaction is open
  (`ErrRotateInTransaction`) and blocks new transactions for its duration.

Sub-store rotation, for callers that manage their own keys, uses the whole-store
methods:

Full rotation uses the whole-store methods:

| Store | Method |
|-------|--------|
| `record` | `ReEncrypt` or `RotateAll` (aliases) |
| `fstree` | `RotateAll` |
| `series` | `RotateAll` |
| `vector` | `RotateAll` |
| `search` | `RotateAll` |
| `graphs` | `RotateAll` |
| `object` | `RotateAll` |

A full rotation is atomic within its store and adopts the new key when it
completes. Run it with **exclusive access** to the store; do not write from
other goroutines while it runs. `VerifyAll` re-reads every value and confirms
it decrypts with the configured keys.

The per-entity methods (`file.ReEncryptFS`, `series.ReEncryptSeries`,
`vector.ReEncryptCollection`, `search.ReEncryptIndex`,
`graphs.ReEncryptGraph`, `object.ReEncryptBucket`) are **partial** migrations.
The marker stays under the current key and the previous key remains available in
the running process, so entities that have not been rewritten keep working.
Rewrite every entity, call `RotateAll`, and only then close the store or reopen
it from a fresh process. Closing a store between a partial rotation and
`RotateAll` is unsupported.

Partial rotation cannot run when deterministic names are encrypted: `series` with
`EncryptSeriesNames`, `vector` with `EncryptPointIDs` or
`EncryptVectorCollectionNames`, or `search` with `EncryptTokens`. In those modes
the physical names are derived from the store key, so the remaining entities
could neither be found nor decrypted after the new key is installed. The methods
return `ErrInvalidConfig`; use `RotateAll`.

`VerifyAll` is available on every store, including `search`, `graphs` and
`object`, and reports any value that fails authentication.

### Ordered queries under encryption

When `EncryptRecordKeys` is enabled, primary keys and index values are AES-SIV
ciphertext. Exact lookups still work, but ciphertext order is meaningless, so
`OrderBy`, `Range` and `Prefix` return `record.ErrEncryptedOrdering` rather than
wrong results. There are three honest options:

1. **Plaintext index for non-secret ordering fields.** Fast, but deliberately
   leaks the order of that field.
2. **An in-memory ordered index built at open.** No on-disk format change and
   the same order leak, bounded by the number of distinct indexed values;
   writes must update it.
3. **Order-preserving encryption.** Research only; it needs a security review
   and is not promised here.

tempest keeps the current fail-closed behaviour for this release. Option 2 is
the planned path when a consumer needs ordering, because it needs no format
change and can be enabled per index.

### Threat model

tempest's encryption protects **data at rest** against someone who obtains the
database file without the password or key.

It does **not** protect against:

- a compromised running process, memory disclosure, or debugger access to keys,
- an attacker who can call the application's API with valid credentials,
- traffic analysis of metadata that is intentionally left readable,
- rollback or deletion of whole database pages (values are authenticated, but
  bbolt's page structure is not a globally authenticated log),
- weak passwords. Use a high-entropy password and consider `StrongKDF*` for
  high-value data,
- deduplication under encryption, which leaks **plaintext equality**: identical
  chunks or objects share one stored value, so an observer who can count entries
  learns which content repeats. Dedup is opt-in for this reason.

Metadata that remains visible includes the salt, KDF parameters, encryption
flags, the sealed canary, bucket structure, record counts, and the sizes and
timestamps of encrypted values. Use the per-component flags above to reduce
what is exposed. Database file permissions (for example `0600`) are still your
responsibility.

### Operational checklist

- Create the database with restrictive permissions; the lock timeout is part of
  `DefaultBoltOptions` and can be overridden with `Options.Timeout`.
- Keep the password out of logs, crash reports, and command-line arguments.
- Back up the database file and the password/key separately.
- Test restores and run `VerifyAll` after moving data between environments.
- Do not copy a database out of a running rotation or partial migration.

For the key-derivation pipeline, canary design, ciphertext format and
store-specific encryption internals, see
[AGENTS.md](AGENTS.md#encryption-internals).

## Compression and deduplication

Every sub-store can compress the values it writes with **Zstandard**. The
option is write-time only: compressed values carry a self-describing envelope,
and reads always detect and decode it, so a store written with compression on
stays readable with compression off (and the reverse).

```go
store, err := tempest.Open(ctx, "app.db", 0o600, &tempest.Options{
	Password: "correct horse battery staple",
	Compression: tempest.Compression{
		Enable:  true,
		Level:   3,   // Zstandard level; 0 selects the default
		MinSize: 512, // skip tiny values (CPU bound only)
	},
	Dedup: tempest.Dedup{FSTree: true, Objects: true},
})
```

- **What is compressed:** record values and key/value values, file content and
  symlink targets, series points/block payloads/metadata, vector point blobs and
  collection metadata, search documents/posting lists/metadata, graph records,
  and object records. Keys, deterministic SIV names, auto-increment counters and
  encryption markers/canaries are never compressed.
- **No growth:** a value is only stored compressed when the envelope is strictly
  smaller; small or incompressible values stay raw byte-for-byte.
- **Order:** compression happens on the plaintext side of encryption
  (`marshal → compress → seal`), so rotation, `VerifyAll`, canaries and backup
  verification are unaffected.
- Each sub-store opened directly exposes `Config.Compress`,
  `Config.CompressLevel` and `Config.MinCompress`.

**Deduplication** is opt-in and content-addressed (SHA-256 of the plaintext):

- `Dedup.FSTree` stores file chunks once by content hash and reference-counts
  them, so identical chunks within a file, across files and across file systems
  share storage. It implies chunked content (default 64 KiB) and therefore
  content encryption; it is recorded in the filesystem marker.
- `Dedup.Objects` stores object content once by hash across keys and buckets,
  with a reference count; it is recorded in the object store's mode byte.
- Dedup changes the key layout, so a dedup store must be reopened with the same
  `Dedup` settings. A mismatch fails closed (`ErrWrongMode`) instead of
  misreading the layout. Plaintext stores cannot use file dedup
  (`ErrInvalidOptions`).
- There is no dedup for records, series, vectors, search or graphs: their values
  are small and heterogeneous, and reference counting would cost more than it
  saves.

## Ledger

tempest can record every mutating operation as a **tamper-evident, append-only
ledger**. Each event names its store, operation and entity, is signed with the
store's Ed25519 ledger identity, and is linked to its predecessor by a hash
chain, so the history cannot be forged, altered, reordered or spliced without
the identity key.

The ledger is enabled per open with `Options.Ledger`:

```go
store, err := tempest.Open(ctx, "app.db", 0o600, &tempest.Options{
	Password: "correct horse battery staple",
	Ledger:    tempest.LedgerAll, // or LedgerRecord | LedgerSeries, …
})
if err != nil {
	log.Fatal(err)
}

// … writes through the sub-stores are recorded automatically …

res, err := store.VerifyLedger()
if err != nil {
	log.Fatal(err) // forged signature, broken link, or no trail
}
log.Printf("ledger: %d events, tip %x", res.Count, res.Tip)
```

`store.Ledger()` returns the recorder. `ledger.QueryEvents`, `Recorder.Export`,
`Recorder.Prune` and `Recorder.ApplyRetention` query and bound the log; a prune
writes an anchor so verification continues from the retained tail.

| Flag | Records |
|------|---------|
| `LedgerNone` | nothing (the maximum `uint16`) |
| `LedgerRecord` | `record` writes |
| `LedgerFSTree` | `fstree` writes |
| `LedgerSeries` | `series` writes |
| `LedgerVector` | `vector` writes |
| `LedgerGraphs` | `graphs` writes |
| `LedgerObject` | `object` writes |
| `LedgerSearch` | `search` writes (index create/drop, upsert, delete) |
| `LedgerAll` | every store |

Ledger flags are **not persisted**: they are a per-open runtime choice, so
enabling or disabling ledger never changes the on-disk format. The zero value
selects `LedgerAll`, `LedgerNone` disables the ledger, and any other value
selects the stores whose bits are set. The trail lives in a `ledger/`
bucket in the same file, so it travels with snapshots and backups.

The trail detects interior tampering but **cannot by itself detect tail
truncation** — deleting the last N events leaves a self-consistent prefix.
Anchor `store.Ledger().Head()` out of band on a schedule to detect that. A
verifier checks each event against the identities the store accepts: the current
one plus the ones a previous password kept in `PreviousIdentities`. The trail
proves integrity against an attacker *without* the identity key, the same trust
boundary as the encryption itself.

See [store/ledger/README.md](store/ledger/README.md) for the event model, the recorded
operations, the full threat model and how to use the `ledger` package directly.

## Cross-store transactions

`WriteTransaction` runs a callback in one bbolt transaction bound to every
sub-store, so a record, a file, a time-series point, a vector upsert, a graph
write and an object write commit or roll back together:

```go
err := store.WriteTransaction(ctx, func(tx *tempest.Tx) error {
	if err := tx.Record().Save(ctx, &doc); err != nil {
		return err
	}

	fsys, err := tx.Fstree().Open("app")
	if err != nil {
		return err
	}
	f, err := fsys.Create("/doc.json")
	if err != nil {
		return err
	}
	if _, err := f.Write(payload); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}

	col, err := tx.Vector().NewCollection("documents", len(embedding), vector.Cosine, false)
	if err != nil {
		return err
	}
	if err := col.Upsert([]vector.PointStruct{{ID: doc.ID, Vector: embedding}}); err != nil {
		return err
	}

	if _, err := tx.Objects().Put(ctx, "app-data", "doc.json", payloadReader, 0, "application/json"); err != nil {
		return err
	}

	g, err := tx.Graphs().Open("documents")
	if err != nil {
		return err
	}
	if err := g.UpsertNode(ctx, &graphs.Node{ID: doc.ID}); err != nil {
		return err
	}

	return tx.Series().Series("writes").Insert(ctx, series.Point{Timestamp: now, Value: 1})
})
```

Returning `nil` commits every change; returning an error (or canceling the
context) rolls all of them back. `ReadTransaction` runs the same views against
a consistent read-only snapshot.

Behaviour worth knowing:

- **One fsync.** All writes share one bbolt transaction instead of one
  transaction per store.
- **Vector staging.** Points upserted through `tx.Vector()` are visible to searches
  through the same view immediately. The live collection indexes adopt them when
  the transaction commits, so searches outside the transaction do not see them
  early. Points still buffered from earlier calls are flushed before the
  transaction starts.
- **Ledger after commit.** Ledger events for transaction writes are collected and
  appended to the trail once the transaction commits, never from inside it.
- **Single writer.** Write transactions are serialized. Do not start a
  transaction from inside another transaction's callback; pass `tx` down
  instead. A read transaction blocks while a write transaction is open, as
  bbolt's single-writer model requires.

## Forgetting an entity

`RegisterLink` describes how one entity id maps into a store (a record type, a
vector collection, a search index, a graph, an object bucket or an fstree).
`Forget` deletes every linked row for that id in one `WriteTransaction`:
records and their history, the vector point, the search document, graph nodes
and edges including closed versions, object chunks, and the fstree path.
Missing rows are reported, not treated as errors.

```go
store.RegisterLink(ctx, tempest.LinkSpec{Store: "record", Type: &Memory{}})
store.RegisterLink(ctx, tempest.LinkSpec{Store: "vector", Name: "memories"})
report, err := store.Forget(ctx, "mem-42", tempest.ForgetOptions{})
```

`Orphans` lists secondary rows whose id has no live record; pass
`OrphansOptions{Remove: true}` to delete them. Link metadata is persisted without
the record sample `Type`, so record links must be registered again after a
reopen; fstree is not scanned by `Orphans`.

## Database lifecycle

The two entry points differ in who owns the bbolt handle:

- `tempest.Open` opens the file itself; `Store.Close` flushes buffered vector
  writes and closes the database. It is safe to call more than once, and the
  sub-store accessors return `nil` afterwards.
- `record.Open`, `fstree.Open`, `series.Open` and `vector.Open` wrap an already-open
  `*bolt.DB`. Their `Close` methods release the wrapper only; the caller keeps
  ownership of the database. If several stores share one handle, close the
  handle after all wrappers are closed.

When embedding `vector` on a shared handle, set `vector.Config.SharedDB` (or call
`SetOwnsDB(false)`): `vector.Store.Close` then flushes buffered points without
closing the handle. Use `Store.Vector(nil).Flush()` to drain explicitly and
`Store.Vector(nil).Closed()` to check the state. Per collection, `Pending()` reports
buffered points and `Close()` flushes and retires that handle. The root store
does this automatically: `tempest.Store.Close` and `tempest.Store.Backup` flush
the vector buffer before touching the database.

A `nil` context is rejected by context-aware operations with `ErrNilContext`
(or the store's equivalent sentinel); `Close` is a lifecycle exception and
takes no context. `tempest.Open` is the one exception: it treats a nil context
as `context.Background()`.

### Append-only event streams

`store/events` is a durable, sequenced event stream: an outbox, write-ahead
record or session log with replay and subscriptions.

```go
stream := store.Events(nil).Stream("orders")

seq, err := stream.Append(ctx, payload, events.AppendOptions{Kind: "created", Key: "invoice-42"})
entries, err := stream.Read(ctx, 0, 100)       // from the beginning, at most 100
head, err := stream.Head(ctx)                  // the next sequence number

sub, err := stream.Subscribe(ctx, seq+1, events.Filter{Kind: "created"})
for entry := range sub {                       // closes when ctx is cancelled
	log.Printf("%d %s", entry.Seq, entry.Key)
}
```

- Sequence numbers are gap-free and allocated inside the write transaction, so
  concurrent appends are ordered and a rolled-back transaction leaves neither an
  entry nor a hole. `WithTransaction(tx)` binds the stream to a caller-owned
  transaction, which is the outbox pattern: the entry commits with the data.
- Frames carry a CRC, timestamp, kind, key and payload, and are compressed and
  sealed like any other tempest value. A wrong password or encryption mode fails
  the open instead of returning undecryptable frames.
- `Trim` drops a prefix and moves the watermark; reading below it returns
  `events.ErrTrimmed`. `Subscribe` resumes from an acknowledged sequence, so a
  consumer that restarts replays exactly what it missed.
- The root wires the store behind `Options` like the others: `EncryptAll` covers
  it, and `Store.Rotate` re-keys it with everything else.

### Durable job registry (`queues`)

`store/queues` persists named periodic jobs and an exclusive lease, so a
scheduled task runs once even when several processes share the database. The
store holds state only; the running process binds a handler.

```go
jobs := store.Queues(nil)
err = jobs.Register(ctx, queues.JobSpec{
	Name:     "cleanup",
	Interval: time.Hour,
	Handler:  cleanup,
})

// Drive due jobs from your own loop, or let backup.Scheduler do it.
results, err := jobs.RunDue(ctx, time.Now())
```

- `Register` persists the schedule (`Interval`, last run, next due) and binds
  the handler; a reopened registry has the schedule but no handler until one is
  registered again.
- `RunDue` checks the due instant and claims the lease in **one** write
  transaction, so exactly one worker runs a due job even under a race. A failed
  handler still clears the lease and increments the failure counter, so the job
  is retried.
- A missed interval yields one run, not a catch-up burst: the next due instant is
  recomputed from the run time.
- `Names`/`State` report the persisted schedule, `Lease` takes an explicit lease,
  and `VerifyAll`/`RotateAll` cover the registry like any other store.
- `backup.Scheduler` uses the registry when `Scheduler.Queue` is set, so a backup
  schedule survives a restart and runs each interval once.

### Store stats and quotas

`Store.Stats` reports the database file size, free pages and per-root-bucket
keys, child buckets and in-use bytes. `Quota{MaxBytes: map[string]int64}` and
`Store.CheckQuota` compare a named store's measured bytes with a limit and
return `ErrQuotaExceeded`.

A quota is reported only unless `Quota.Enforce` is set. With it set, every
`Store.WriteTransaction` is measured against the limit before it commits, so the
transaction that would cross it rolls back whole with `ErrQuotaExceeded` instead
of growing the store. Writes made straight through a sub-store handle (for
example `store.Record(nil).Save`) are not intercepted; check them with
`CheckQuota` at your own boundary, or route them through `WriteTransaction`.

```go
stats, err := store.Stats(ctx)
log.Printf("record: %d keys, %d bytes", stats.Stores["record"].Keys, stats.Stores["record"].Bytes)
store.SetQuota(tempest.Quota{
	MaxBytes: map[string]int64{"record": 64 << 20},
	Enforce:  true, // roll back the write that would cross the limit
})
err = store.CheckQuota(ctx)
```

### Backup

`Backup` writes a consistent, point-in-time snapshot of the whole database to
an `io.Writer`; `BackupTo` writes the same snapshot to a file atomically, and
`BackupFile` also reports its size and SHA-256:

```go
var buf bytes.Buffer
err := store.Backup(ctx, &buf)

err = store.BackupTo(ctx, "/backups/tempest-2026-11-23.db")

info, err := store.BackupFile(ctx, "/backups/tempest-2026-11-24.db", tempest.BackupOptions{
	Manifest: true, // also write <path>.manifest.json
})
fmt.Println(info.Size, info.SHA256, info.Flags)
```

- Buffered vector points are flushed first, so the snapshot includes every
  upsert the store has accepted.
- The snapshot comes from one bbolt read transaction: concurrent writers are
  not blocked and do not appear in it. The store lock is held for the
  duration, so `Close` waits for a running backup and a backup after `Close`
  returns `ErrClosed`.
- The bytes are the on-disk representation. An encrypted store produces an
  encrypted backup that is opened with the same password; nothing is exported
  in plaintext.
- `Backup` is only complete when it returns `nil`. `BackupTo` writes to a
  temporary sibling, syncs, and renames it into place, so a failed or canceled
  backup never corrupts an existing file and leaves no partial output.

To restore, open the snapshot file with `tempest.Open` and the same password.
`RestoreBackup` verifies the source and then atomically copies it to a
destination: the bytes go to a temporary file, are synced and closed, and only
then replace the destination by rename. The destination must not be a store that
is currently open, because bbolt holds the file lock. A backup is the encrypted
on-disk image, so restoring with the same password is byte-identical; use
Export/Import to change encryption modes.

```go
info, err := tempest.RestoreBackup(ctx, backupPath, "/var/lib/app/tempest.db",
	password, nil, tempest.RestoreOptions{Overwrite: true})
```

`View` remains available for lower-level raw bbolt snapshots.

`VerifyBackup` validates a copy before restoring it. It opens the file
read-only, derives the seed from the copy's header and verifies its canary (so a
wrong password is
`ErrInvalidPassword`), opens the default schema and checks every sub-store
marker and format version, and the sidecar manifest when one exists. A truncated or corrupted copy fails; the
verification never writes to the file.

```go
info, err := tempest.VerifyBackup(ctx, "/backups/tempest-2026-11-24.db", password, nil)
```

`BackupFile` writes `<path>.manifest.json` with the checksum, creation time,
encryption flags and format versions. `BackupOptions.Overwrite` controls whether
an existing destination is replaced (`BackupTo` always replaces).

### Schema migrations

`Migrate` applies application schema steps in one cross-store transaction:

```go
err := store.Migrate(ctx, tempest.MigrationSchema{
	Version: 2,
	Steps: []tempest.Step{
		{From: 0, To: 1, Apply: func(ctx context.Context, tx *tempest.Tx) error {
			return tx.Record().Save(ctx, &Backfill{})
		}},
		{From: 1, To: 2, Apply: migrateDocuments},
	},
})
```

The version lives in its own `tempest.schema` bucket, so existing stores open
unchanged. A failing step rolls back the whole migration; a store written by a
newer build is refused with `ErrSchemaTooNew` instead of being downgraded; an
up-to-date store is a no-op. Steps must be deterministic and idempotent.
`SchemaVersion` reports the current version.

### Export, import and compaction

`Backup` copies the database file; `Export` writes a versioned, checksummed
*logical* snapshot that `Import` applies to another store. That is the migration
path between encryption modes and formats:

```go
var buf bytes.Buffer
summary, err := tempest.Export(ctx, store, &buf, tempest.ExportOptions{
	RecordTypes: []any{(*User)(nil)}, // db record types to include
	Progress:    func(p tempest.Progress) { log.Printf("%s: %d", p.Section, p.Records) },
})

restored, err := tempest.Open(ctx, "encrypted.db", 0o600, &tempest.Options{Password: "new"})
err = tempest.Import(ctx, restored, bytes.NewReader(buf.Bytes()), tempest.ImportOptions{
	RecordTypes: []any{(*User)(nil)},
})
```

- The container is newline-delimited JSON, version 1: a header, then one framed
  section per store (`section.begin` … `section.end`, each end carrying the
  section's record count and its own SHA-256), one record per line, and a footer
  with the total record count, the payload checksum and the section manifest.
  `Import` rejects an unknown format, version or record kind
  (`ErrExportFormat`/`ErrExportVersion`), a truncated stream
  (`ErrExportTruncated`), a section or payload checksum mismatch
  (`ErrExportChecksum`) and framing abuse such as a footer inside a section.
  Version 1 containers still import; they simply have no section framing.
- `ExportFile(ctx, store, path, opts)` writes the container to a file
  atomically (a synced temporary sibling renamed into place). With
  `ExportOptions.Resume` it continues the container already at `path`: the
  sections the manifest marks complete are copied verbatim and skipped, a
  partially written section is discarded and exported again, and a tampered
  section fails with `ErrExportChecksum` instead of being trusted. A finished
  container is returned unchanged, so a resumed export is idempotent.
- `ExportOptions.Selector(kind, id)` filters individual records by kind and a
  stable per-kind id (record type, file path, series or collection name,
  document id, object key, event entity). `Export` stays byte-deterministic, so
  two exports with the same options produce the same bytes.
- Exported: db records of the listed types, every named file system's tree,
  every time series (points, labels, retention), every vector collection
  (metadata and points; buffered points are flushed first), every full-text
  index, every graph, every object bucket and every event stream (its retained
  entries, replayed in sequence order on import).
- `ExportOptions.Stores` limits the export to named stores (`record`, `fstree`,
  `series`, `vector`, `search`, `graphs`, `object`, `events`); empty exports all.
- `ExportOptions.IncludeLedger` adds the retained ledger events as
  `ledger.event` records. Importing them requires ledger enabled on the
  destination; the events are re-signed there, so the ledger content is
  preserved but the chain is not byte-for-byte identical.
- Full-text export is **postings-level**: documents (id, length, term
  frequencies), posting lists, corpus statistics and the analyzer name. The
  document text is included only when the index was created with
  `search.Config.StoreText`, so a reindexable index stays reindexable across the
  round trip; otherwise it was never stored and cannot be recovered. A custom
  analyzer or tokenizer cannot be reconstructed from its name; import such an
  index with `ImportOptions.SearchTokenizer`, or it fails with
  `ErrInvalidConfig`.
- Graph export is **live-only**: nodes and edges are carried, not the closed
  bitemporal version history. In-process history migration between layouts stays
  available through `graphs.Copy` and `Store.MigrateFromRecord`.
- `ImportOptions.DryRun` validates the whole stream without writing, and accepts
  a nil destination. Because the checksum is verified at the footer, run a dry
  run first on untrusted input: earlier records can be applied before a later
  mismatch is detected.
- File ownership is not exported (the portable `FileInfo` has no owner), and db
  records are encoded with `encoding/json`.

`Store.CompactTo(ctx, path, mode)` rewrites the live pages into a new file and
drops free space. The result is the same on-disk representation as `Backup`
(encryption is preserved), an existing destination is refused, and buffered
vector points are flushed first. Compaction cannot be interrupted part-way.

## Error handling

Classify errors with `errors.Is`, never by comparing strings:

```go
var user User
err := store.Record(nil).One(ctx, "Email", "missing@example.com", &user)
switch {
case errors.Is(err, record.ErrNotFound):
	// Record does not exist.
case errors.Is(err, context.Canceled):
	// The request was cancelled.
}
```

Errors are wrapped as `tempest <operation>: <cause>` while preserving the
original cause, context errors, bbolt errors and callback errors in the chain.
The package guides list each store's sentinels; use `errors.Is` with those
values rather than parsing messages.

## Contexts and cancellation

CRUD, query, scan, key/value and managed-transaction operations accept a
context. Cancellation is cooperative: tempest checks at operation boundaries and
loop checkpoints, but cannot interrupt a bbolt lock wait, a syscall, codec code,
or a callback that has not returned. No background goroutines are used to
simulate cancellation, and successfully committed writes or published read
results are not retroactively changed to cancellation errors.

## Performance notes

The defaults favor portability and safety. For throughput-sensitive workloads:

- Pass a faster `record.Codec` than JSON for decode-heavy scans.
- Batch writes with `record.WriteTransaction`, `series.Series.InsertMany`, or
  `vector.Collection.Upsert` instead of writing one record per loop; every bbolt
  commit is an fsync.
- For encrypted time series, set `series.Config.BlockDuration` so blocks are sealed
  and opened once instead of once per point.
- Use `fstree.Config.ChunkSize` for large files so writes and truncations touch only
  the affected chunks, and `Compression` to shrink repetitive content at the
  cost of CPU on write and read. Compression is skipped for values below
  `MinSize`; `Dedup` trades some hashing on write for much smaller storage when
  content repeats.

The repository ships benchmarks for the hot paths:

```sh
go test -run '^$' -bench . -benchmem ./vec ./ts
```

## Documentation

- [CRYPTO.md](CRYPTO.md) — primitives, key hierarchy, the secret and password, signing, rotation,
  field policies and the threat model.
- [store/record/README.md](store/record/README.md) — models, tags, CRUD, queries, transactions,
  key/value access, and codecs.
- [store/fstree/README.md](store/fstree/README.md) — file systems, snapshots, external content, and
  encryption.
- [store/series/README.md](store/series/README.md) — series, aggregation, retention, and encrypted
  blocks.
- [store/vector/README.md](store/vector/README.md) — collections, indexes, filters, quantization,
  and buffering.
- [store/search/README.md](store/search/README.md) — full-text indexes, tokenizers, BM25 and
  encryption.
- [store/graphs/README.md](store/graphs/README.md) — the property-graph store and its
  bitemporal graph core.
- [store/system/README.md](store/system/README.md) — the store header, KDF settings,
  flags and key derivation.
- [store/ledger/README.md](store/ledger/README.md) — the tamper-evident ledger log:
  event model, recorded operations, threat model, and direct package use.
- [store/README.md](store/README.md) — the process-wide database
  manager, directory layout, and password file.
- [store/object/README.md](store/object/README.md) — the flat object store, containment,
  and grants.
- [backup/README.md](backup/README.md) — content-addressed
  incremental snapshots, restore, retention, and scheduling.
- [store/vector/doc/README.md](store/vector/doc/README.md) — the document-oriented vector
  facade.
- [AGENTS.md](AGENTS.md) — architecture, on-disk layout, encryption internals,
  development workflow, and repository conventions for contributors and coding
  agents.

Generated API documentation is published on pkg.go.dev:

- [github.com/malivvan/tempest](https://pkg.go.dev/github.com/malivvan/tempest)
- [github.com/malivvan/tempest/store/record](https://pkg.go.dev/github.com/malivvan/tempest/store/record)
- [github.com/malivvan/tempest/store/fstree](https://pkg.go.dev/github.com/malivvan/tempest/store/fstree)
- [github.com/malivvan/tempest/store/series](https://pkg.go.dev/github.com/malivvan/tempest/store/series)
- [github.com/malivvan/tempest/store/vector](https://pkg.go.dev/github.com/malivvan/tempest/store/vector)
- [github.com/malivvan/tempest/store/search](https://pkg.go.dev/github.com/malivvan/tempest/store/search)
- [github.com/malivvan/tempest/store/ledger](https://pkg.go.dev/github.com/malivvan/tempest/store/ledger)
- [github.com/malivvan/tempest/store/object](https://pkg.go.dev/github.com/malivvan/tempest/store/object)
- [github.com/malivvan/tempest/store/graphs](https://pkg.go.dev/github.com/malivvan/tempest/store/graphs)
- [github.com/malivvan/tempest/store/system](https://pkg.go.dev/github.com/malivvan/tempest/store/system)
- [github.com/malivvan/tempest/cluster](https://pkg.go.dev/github.com/malivvan/tempest/cluster)
- [github.com/malivvan/tempest/metrics](https://pkg.go.dev/github.com/malivvan/tempest/metrics)
- [github.com/malivvan/tempest/backup](https://pkg.go.dev/github.com/malivvan/tempest/backup)
- [github.com/malivvan/tempest/backup/blobstore](https://pkg.go.dev/github.com/malivvan/tempest/backup/blobstore)
- [github.com/malivvan/tempest/store](https://pkg.go.dev/github.com/malivvan/tempest/store)
- [github.com/malivvan/tempest/store/vector/doc](https://pkg.go.dev/github.com/malivvan/tempest/store/vector/doc)

Where to start:

- **New to tempest:** [Quick start](#quick-start), then the guide sections for
  the stores you need.
- **Records, indexes and transactions:** [store/record/README.md](store/record/README.md).
- **Full-text search:** [Full-text search with `search`](#full-text-search-with-search)
  and [store/search/README.md](store/search/README.md).
- **Files, snapshots or external content:** [store/fstree/README.md](store/fstree/README.md).
- **Metrics and time series:** [store/series/README.md](store/series/README.md).
- **Embeddings and similarity search:** [store/vector/README.md](store/vector/README.md).
- **Process-wide database, blobs or object snapshots:**
  [store/README.md](store/README.md),
  [store/object/README.md](store/object/README.md) and
  [backup/README.md](backup/README.md).
- **IDs, metrics or a document vector facade:**
  [Utilities](#utilities) and [store/vector/doc/README.md](store/vector/doc/README.md).
- **Security review or operations:** [Encryption](#encryption) and
  [AGENTS.md](AGENTS.md#architecture).

Every public package has a package-level overview in its doc comment, and every
exported identifier is documented. Compile-checked examples live next to the
code where they are most useful (for the `record` package, see
`store/record/examples_test.go`).

## Status

tempest is preparing its first public release (`v0.1.x`). The on-disk formats
are versioned and refuse data from an incompatible build instead of misreading
it. Every persisted format is version 1 (`record.Version`, `file.FormatVersion`,
`series.FormatVersion`, `vector.CollectionFormatVersion`, `ledger.FormatVersion`);
there is no v2 or dual-version compatibility path. Pin a module version, and
treat pre-1.0 API changes as potentially breaking.

## License

MIT — see [LICENSE](LICENSE).

tempest is a fork of [asdine/storm](https://github.com/asdine/storm) and keeps
the original MIT copyright notices. It also vendors code derived from the Go
project (Argon2, BLAKE2b, CPU feature detection), the `absfs` interfaces, and
[`coder/hnsw`](https://github.com/coder/hnsw); their licenses are preserved next
to the code.

## Credits

- [Asdine El Hrychy](https://github.com/asdine)
- [Anderson Bargas](https://github.com/andersonbargas)
- [Bjørn Erik Pedersen](https://github.com/bep)
