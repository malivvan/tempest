# record — structured records on BoltDB

[![Go Reference](https://pkg.go.dev/badge/github.com/malivvan/tempest/store/record.svg)](https://pkg.go.dev/github.com/malivvan/tempest/store/record)

`record` maps Go structs to bbolt buckets and adds indexes, unique constraints, a
matcher-based query API, managed transactions, and key/value access. It is the
record store used by the root `tempest` package.

It can be used in two ways:

```go
// 1. Through the root package (one file, one password, every store).
store, err := tempest.Open(ctx, "app.db", 0o600, &tempest.Options{Password: password})
records := store.Record()

// 2. Directly with a caller-owned bbolt handle.
bdb, err := bolt.Open("app.db", 0o600, &bolt.Options{Timeout: time.Second})
defer brecord.Close()

records, err := record.Open(ctx, bdb, record.Config{})
defer records.Close() // does not close bdb
```

`record.Open` borrows the database; the caller must keep it open for the lifetime of
the store and close it afterwards. `Store.Close` releases the wrapper only.

`record.Config` exposes `Validate()` and `Normalize()`. `record.Open` uses the
normalized configuration, so the same checks apply: a nil `Codec` selects the
default JSON codec, and any encryption flag requires a 32-byte `Secret`.

## Models

The struct name becomes the bucket name. The primary key is the field tagged
`id`, or a field named `ID` when no tag is present. It must be non-zero and
serializable by the configured codec.

```go
type User struct {
	ID        int       `db:"id,increment"`
	Team      string    `db:"index"`
	Email     string    `db:"unique"`
	Name      string
	Age       int       `db:"index"`
	CreatedAt time.Time `db:"index"`
}
```

### Tags

All tags use the `db` struct-tag namespace (the tag name is unchanged):

| Tag | Meaning |
|-----|---------|
| `id` | Marks the primary key. |
| `increment` | Auto-increments integer fields. `increment=100` starts at 100. |
| `index` | Creates a list index for the field. |
| `unique` | Creates a unique index for the field. |
| `inline` | Flattens an embedded struct into the parent. |

Auto-increment works for integer fields and is assigned by `Save` when the field
is zero:

```go
type Product struct {
	ID           int    `db:"id,increment"`
	Name         string
	Count        uint64 `db:"increment"`
	IndexedCount uint32 `db:"index,increment"`
	UniqueCount  int16  `db:"unique,increment=100"`
}

p := Product{Name: "Widget"}
err := records.Save(ctx, &p)
// p.ID == 1, p.Count == 1, p.IndexedCount == 1, p.UniqueCount == 100
```

### Embedded structs

```go
type Base struct {
	Ident string `db:"id"`
}

type User struct {
	Base      `db:"inline"`
	Team      string `db:"index"`
	Email     string `db:"unique"`
	CreatedAt time.Time `db:"index"`
}
```

### Custom bucket names

Implement `record.BucketNamer`:

```go
func (u User) TempestBucketName() string {
	return "customers"
}
```

The custom name is used consistently by every list and point operation.

Runtime-created types (`reflect.StructOf`) have no static name. Give them an
explicit bucket and reuse the same reconstructed type for later reads:

```go
dynType := reflect.StructOf([]reflect.StructField{
	{Name: "ID", Type: reflect.TypeOf(uint64(0)), Tag: `db:"id,increment"`},
	{Name: "Name", Type: reflect.TypeOf(""), Tag: `db:"index"`},
})

record := reflect.New(dynType)
record.Elem().FieldByName("Name").SetString("Dynamic Alice")

err := records.From("dynamic_users").Save(ctx, record.Interface())
```

## CRUD

### Save

```go
user := User{Team: "core", Email: "alice@example.com", Age: 30}
err := records.Save(ctx, &user)
```

`Save` creates the bucket and indexes if needed, enforces unique constraints,
and assigns auto-increment values. A duplicate unique value returns
`record.ErrAlreadyExists`.

### Fetch one record

```go
var user User

err = records.One(ctx, "Email", "alice@example.com", &user) // indexed field
err = records.One(ctx, "Name", "Alice", &user)               // full scan
err = records.One(ctx, "ID", 10, &user)                      // primary key
```

`One` uses an index when one exists and falls back to a scan otherwise.

### Fetch many records

```go
var users []User

err = records.Find(ctx, "Team", "core", &users)
err = records.All(ctx, &users)
err = records.AllByIndex(ctx, "CreatedAt", &users)
err = records.Range(ctx, "Age", 21, 30, &users)
err = records.Prefix(ctx, "Name", "Al", &users)
```

`Find`, `Range` and `Prefix` return `record.ErrNotFound` when nothing matches. `All`
returns an empty slice and no error.

Pagination and ordering are `FindOption` values:

```go
err = records.Find(ctx, "Team", "core", &users,
	record.Limit(10), record.Skip(5), record.Reverse())
err = records.All(ctx, &users,
	record.Limit(10), record.Skip(5), record.Reverse())
```

### Field policies

`Config.WithFieldPolicy` attaches a policy to one struct field. It applies by
field name to every mapped type that has that field:

```go
cfg := record.Config{Secret: key}.WithFieldPolicy("Email", record.FieldPolicy{
	Sealed:    true,                                  // ciphertext at rest, on its own
	Indexable: false,                                 // never written to an index
	Redact:    func(s string) string { return mask(s) }, // rewritten before storage
})
```

- `Sealed` stores the value as ciphertext under a key derived from the store
  secret, even when the store itself is plaintext: the rest of the record stays
  readable in a dump and the sealed field does not. It needs `Config.Secret` and
  a `string` field, and it cannot be combined with `Indexable` (ciphertext would
  leak equality or never match). A read restores the plaintext; the value a
  caller passed to `Save` is never modified.
- `Indexable: false` keeps a field out of every index. Looking it up with
  `Find` (or a policy-sealed field, or `Sealed` itself) returns
  `ErrFieldNotQueryable` instead of scanning values the store cannot interpret.
- `Redact` runs once per write, before sealing and before indexing. It is
  one-way: a read returns the redacted value, not the original.
- The policy set is part of how the stored bytes are read, so its digest is
  recorded in `__database/field_policy` (only the digest, never the field names).
  Opening a store with a different policy returns `ErrPolicyConflict`; there is
  no in-place re-policy, export and re-import under the new policy instead.
- The ledger digest covers what the store keeps: redacted values as stored and
  sealed fields as a stable marker, so a sealed plaintext is never hashed into
  the trace.
- A store without policies is byte-identical to one written before this existed.

## Query API

For richer predicates, use `Select` with matchers from `db/q`:

```go
import (
	"github.com/malivvan/tempest/store/record"
	"github.com/malivvan/tempest/store/record/q"
)

var users []User

err := records.Select(q.Gte("Age", 21), q.In("Team", []string{"core", "admin"})).
	OrderBy("Age").
	Limit(50).
	Skip(10).
	Reverse().
	Find(ctx, &users)

var one User
err = records.Select(q.Eq("Email", "alice@example.com")).First(ctx, &one)

count, err := records.Select(q.Lt("Age", 18)).Count(ctx, &User{})
err = records.Select(q.Eq("Team", "blocked")).Delete(ctx, &User{})
```

Builder methods (`Skip`, `Limit`, `OrderBy`, `Reverse` and `Bucket`) return a
new query and never modify the receiver, so one base query can be reused for
several variants:

```go
base := records.Select(q.Gte("Age", 18))

var firstPage []User
err := base.Limit(20).Find(ctx, &firstPage)   // base keeps no limit

var all []User
err = base.Find(ctx, &all)                    // still the full result set
```

`First` limits an internal copy for the same reason: a query used for `First`
can still `Find` every match afterwards.

Available matchers: `q.Eq`, `q.StrictEq`, `q.Gt`, `q.Gte`, `q.Lt`, `q.Lte`,
`q.In`, `q.Re`, `q.EqF`, `q.GtF`, `q.GteF`, `q.LtF`, `q.LteF`, `q.True`, plus
the combinators `q.And`, `q.Or` and `q.Not`.

Iterate without materializing a slice:

```go
err := records.Select(q.Gte("ID", 10)).Each(ctx, &User{}, func(record any) error {
	u := record.(*User)
	fmt.Println(u.Name)
	return nil
})
```

`Each` decodes every record. `Raw` and `RawEach` expose the stored bytes:

```go
values, err := records.Select(q.Eq("Team", "core")).Raw(ctx, &User{})

err = records.Select(q.Eq("Team", "core")).
	RawEach(ctx, &User{}, func(key, value []byte) error {
		fmt.Println(string(key), len(value))
		return nil
	})
```

A non-nil sample record (`&User{}`) is required when the query has matchers or
ordering, because those are evaluated against decoded records. Pass `nil` only
for a matcher-less, unordered dump; otherwise `Iter`, `Raw` and `RawEach` return
`record.ErrSampleRequired`.

Stream records one at a time when the result set is large or the consumer may
stop early:

```go
it, err := records.Select(q.Gte("Age", 21)).Iter(ctx, &User{})
if err != nil {
	return err
}
defer it.Close()

for it.Next() {
	var u User
	if err := it.Decode(&u); err != nil {
		return err
	}
	fmt.Println(u.Name)
}
if err := it.Err(); err != nil {
	return err
}
```

`Iter` keeps a read-only transaction (and the store's rotation guard) open
until `Close`, so always close it, including on an early break. `Key` and
`Value` expose the raw stored bytes of the current record. `Skip`, `Limit`,
`Reverse` and `Bucket` apply; `OrderBy` does not, because ordering requires
materializing the result set: an ordered query returns
`record.ErrStreamOrdered`. Cancellation is checked before every `Next` and reported
by `Err`. An iterator obtained from a `Store.Attach` transaction reads through
that transaction and never closes it.

`Query.Bucket(name)` targets a bucket explicitly, which is useful for
runtime-generated types.

### References and cascades

A field can declare a reference to a record in another bucket:

```go
type Doc struct {
	ID    string `db:"id"`
	Title string `db:"index"`
}

type Chunk struct {
	ID    string `db:"id"`
	DocID string `db:"index,ref=Doc,ondelete=cascade"`
	Body  string
}
```

- `ref=<bucket>` names the target bucket (the target type's bucket name), and
  `ondelete=cascade|restrict` selects the delete behaviour. `restrict` is the
  default: deleting a referenced record fails with `record.ErrReferenceViolation`.
  `cascade` deletes the referencing records in the same transaction, recursively.
- Referencing fields are indexed automatically, so `Find(ctx, "DocID", id, &out)`
  works without an explicit `index` tag.
- `Save` requires a non-zero reference to name an existing record: a missing
  target bucket returns `ErrReferenceTargetMissing`, a missing record
  `ErrDanglingReference`. A zero value (empty string, 0, nil) means "no
  reference" and is not validated.
- The same rules apply to `DeleteStruct`, `Select(...).Delete`, and `Drop`.
  `Drop` with `cascade` deletes the referencing records before dropping the
  bucket; with `restrict` it fails if any remain. Cascades are guarded against
  cycles and stop after 32 levels with `ErrReferenceCycle`.
- References are single scalar keys in v1; slices, maps and composite keys are
  not supported.
- `Node.ValidateSchema(ctx, &Doc{}, &Chunk{})` checks at startup that every
  reference names an existing bucket, catching a typo before the first save.
- The relation registry (`__tempest_refs__`) is metadata: it stores bucket and
  field names, not record values.

### Multi-get by key

`GetMany` reads a batch by primary key in one transaction:

```go
var users []User
missing, err := records.GetMany(ctx, []any{"u1", "u2", "absent"}, &users)
```

Results follow the request order, duplicates are returned once per occurrence,
and `missing` lists the absent IDs in request order. `to` must be a pointer to
a slice of structs or pointers to structs. A missing bucket reports every ID as
missing rather than failing.

### Projection

`Project` decodes only the named top-level fields of each record:

```go
var users []User
err := records.Select().Project("ID", "Metadata").Find(ctx, &users)
```

- Field names are Go field names or JSON tag names. Nested paths are not
  supported in v1.
- Unprojected fields are zero, unknown names are an error, and the JSON codec
  skips decoding the rest. A custom codec that does not implement
  `record.ProjectedCodec` falls back to a full decode followed by zeroing, which
  is correct but not an allocation win.
- Matchers and ordering need fields that may be projected away, so combining
  them with `Project` returns `record.ErrProjectionUnsupported`.
- `Find`, `First`, `Each` and `Iter`/`Decode` honor the projection; `Count`
  and `Raw` do not decode.

### Aggregation

`Aggregate` computes grouped measures over a bucket without materializing the
records:

```go
res, err := records.From("Sale").Aggregate(ctx, record.AggregateSpec{
	GroupBy: []string{"Kind"},
	Measures: []record.Measure{
		{Alias: "rows", Type: record.MeasureCount},
		{Alias: "total", Type: record.MeasureSum, Field: "Amount"},
		{Alias: "avg", Type: record.MeasureAvg, Field: "Amount"},
	},
	Having:  []record.Having{{Alias: "total", Op: record.HavingGTE, Value: 100}},
	OrderBy: "total",
	Desc:    true,
	Limit:   10,
})
for _, g := range res.Groups {
	fmt.Println(g.Keys, g.Count, g.Measures)
}
```

- Measures are `Count`, `Sum`, `Avg`, `Min`, `Max`, `Median`, `Percentile`
  (`P` in 0–100), `StdDev` (sample) and `StdDevPop`.
- Fields are the encoded (JSON) field names of the record; nested paths are not
  supported in v1.
- `TimeBucket{Field, Unit}` adds a bucketed timestamp to the group key
  (`second`, `minute`, `hour`, `day`, `week`). The field may hold a
  `time.Time`, an RFC 3339 string, or numeric Unix seconds; the result key is a
  `time.Time` in UTC.
- `Missing` controls a missing numeric field (`MissingExclude` by default,
  `MissingZero`), and `NonNumeric` controls a value that is not a number
  (`NonNumericError` by default, `NonNumericSkip`, `NonNumericZero`).
  `AggregateResult.Skipped` counts the values a measure ignored.
- `Having` filters on a measure alias, `count`, or a group key. `OrderBy`
  names a measure alias or group key; ties order by group key.
- Only median/percentile values are retained per group; the scan itself holds
  group accumulators, not the records.
- An empty bucket returns no groups. Invalid specs return `record.ErrInvalidAggregate`.

### Update

```go
err := records.Update(ctx, &User{ID: 10, Name: "Alice", Age: 31})
err = records.UpdateField(ctx, &User{ID: 10}, "Age", 0)
```

`Update` updates non-zero fields. `UpdateField` updates one field, including
zero values. The primary key is immutable: updating it returns
`record.ErrImmutableID`.

### Delete

```go
var user User
if err := records.One(ctx, "ID", 10, &user); err != nil {
	return err
}
err := records.DeleteStruct(ctx, &user)
```

### Count, Init, Drop, ReIndex

```go
count, err := records.Count(ctx, &User{})
err = records.Init(ctx, &User{})    // create buckets and indexes
err = records.Drop(ctx, &User{})    // or records.Drop(ctx, "User")
err = records.ReIndex(ctx, &User{}) // rebuild indexes
```

### Revisions and conditional writes

Every caller-visible write (`Save`, `Update`, `UpdateField`, `UpdateIf`) bumps a
per-record revision counter. The counter lives in the bucket's `__metadata`
child and is sealed when `EncryptMetadata` is enabled. `ReIndex` rebuilds
indexes without changing it.

```go
rev, err := records.Revision(ctx, &User{ID: 10})

// Create only: fails with ErrConflict if the key already exists.
next, err := records.UpdateIf(ctx, &User{ID: 11, Name: "Bob"}, record.Precondition{})

// Compare-and-swap: UpdateIf merges non-zero fields exactly like Update.
next, err = records.UpdateIf(ctx, &User{ID: 10, Name: "Alice"}, record.Precondition{Revision: rev})

// Delete only if the record is still at the revision the caller saw.
err = records.DeleteIf(ctx, &User{ID: 10}, record.Precondition{Revision: next})
```

A mismatch returns `record.ErrConflict`, wrapped with the current and expected
revisions. `DeleteIf` with a zero revision deletes regardless of revision; a
missing record returns `record.ErrNotFound`.

### Expiry

`Config.Expiry` (root `Options.Expiry`) enables per-record expiry metadata.
`SetExpiry` records an expiry without rewriting the record or its indexes,
`Expiry` reads it, and `SweepExpired` deletes expired records of one type,
bounded by a limit. Reads exclude expired records by default;
`record.WithExpired(ctx)` includes them for audit and maintenance.

The first `SetExpiry` writes a `capabilities` bit in `__database`, so reopening
the store without `Expiry` still filters expired records, and a build that does
not implement the bit refuses to open it instead of serving them.

```go
records, err := record.Open(ctx, bdb, record.Config{Expiry: true})
err = records.SetExpiry(ctx, &Session{ID: "s1"}, time.Now().Add(24*time.Hour))
expired, err := records.SweepExpired(ctx, &Session{}, time.Now(), 100)
```

`SweepExpired` is per type: call it once for each struct whose records can
expire. An expired record is still readable under `WithExpired` and can be
updated or resurrected by clearing its expiry.

### Soft delete

`Config.Tombstone` (root `Options.Tombstone`) enables soft delete.
`DeleteStructWith(ctx, data, DeleteOptions{Soft: true})` writes a tombstone
without removing the record or its indexes. Normal reads hide it;
`record.WithDeleted(ctx)` includes it for audit. `Restore` clears the tombstone,
`Deleted` lists tombstones, and `PurgeDeleted` hard-deletes them. A normal
`Save` or `Update` resurrects the record. The first soft delete writes the
`CapTombstone` capability bit, so reopening without the option still hides the
record.

```go
err = records.DeleteStructWith(ctx, &Todo{ID: "1"}, record.DeleteOptions{Soft: true})
err = records.Restore(ctx, &Todo{ID: "1"})
refs, err := records.Deleted(ctx, &Todo{}, 0)
purged, err := records.PurgeDeleted(ctx, &Todo{}, time.Now().Add(-30*24*time.Hour))
```

`DeleteOptions.Cascade` is reserved for the cross-store link registry and has
no effect on a soft delete.

### Pagination

`AllPage` streams records in primary-key order and returns an opaque key cursor.
Pass the cursor back to continue; a nil cursor means the page is the end. The
next page is selected by key, not by offset, so inserting or deleting records
between calls neither duplicates nor skips a record whose key sorts after the
cursor.

```go
var page []User
cursor, err := records.AllPage(ctx, &page, 100, nil)
for cursor != nil {
	// handle page
	cursor, err = records.AllPage(ctx, &page, 100, cursor)
}
```

### Revision history

`Config.History` (root `Options.History`) records a revision for every create,
update and hard delete in a per-record `__tempest_history__` bucket. `History`
returns them oldest first, `AsOf` reconstructs the value at an instant, `Diff`
returns the revisions around a range, and `TrimHistory` prunes older entries.
The first write sets the `CapHistory` capability bit, so reopening without the
option keeps recording; `ReIndex` does not append a revision.

```go
revs, err := records.History(ctx, &User{ID: 10})
old, err := records.AsOf(ctx, &User{ID: 10}, time.Now().Add(-24*time.Hour))
n, err := records.TrimHistory(ctx, &User{ID: 10}, time.Now().Add(-30*24*time.Hour))
```

History values are sealed and rotated with the record store. `Export`/`Import`
currently export the live records, not their history.

### Typed schemas and migrations

Register a `TypeSchema` with `Config.WithSchema` (root `Options.RecordSchemas`).
Saving a record applies zero-valued defaults, then rejects a missing required
field or a value outside an enum with `ErrSchemaInvalid`. `Validate` checks a
record without writing. `MigrateTypes` applies each type's contiguous
`TypeStep` chain inside one write transaction; the per-bucket
`__metadata/schema_version` record makes a second run a no-op and rolls the
version back with a failing step.

```go
cfg := record.Config{}.WithSchema(record.TypeSchema{
	Type:     &User{},
	Required: []string{"Name"},
	Enums:    map[string][]string{"Role": {"admin", "member"}},
	Defaults: map[string]any{"Role": "member"},
})
```

A type without a schema keeps the permissive default.

### Ownership scope

`Config.ScopeFields` opts into store-enforced ownership. It names three string
fields that every mapped type carries — tenant, subject and visibility — and the
store stamps them from the context scope on write and filters every read by the
reading scope.

```go
type Note struct {
    ID      string `db:"id"`
    Tenant  string          // ScopeFields.Tenant
    Subject string          // ScopeFields.Subject
    Visible string          // ScopeFields.Visible
    Title   string `db:"index"`
}

store, err := record.Open(ctx, bdb, record.Config{
    ScopeFields: record.ScopeFields{Tenant: "Tenant", Subject: "Subject", Visible: "Visible"},
})

scope := record.WithScope(ctx, record.Scope{Tenant: "acme", Subject: "alice"})
err = store.Save(scope, &Note{ID: "n1", Title: "shopping"})

bob := record.WithScope(ctx, record.Scope{Tenant: "acme", Subject: "bob"})
var notes []Note
err = store.Find(bob, "Title", "shopping", &notes) // record.ErrNotFound
```

- Visibility comes from `Scope.Visible`: `VisibilityPrivate` (the zero value, the
  writing subject only), `VisibilityShared` (every subject of the tenant) and
  `VisibilityTenant` (every reader of the tenant, including one that declares a
  tenant but no subject).
- A tenant never matches another tenant. A record the reader cannot see reads as
  `ErrNotFound` through every path — `One`, `Find`, `All`, `AllPage`, `Select`,
  `Range`, `Prefix`, `GetMany`, `Count`, `Iter`, `Each` and typed `Get` — so a
  scoped store cannot be used to probe another scope's IDs.
- Ownership is immutable after the first write: `Update` keeps the stored
  tenant, subject and visibility, and a `Save`/`Delete` that targets a record the
  caller cannot read fails with `ErrScopeDenied` (write) or `ErrNotFound`
  (update, delete).
- A scoped store without a context scope fails closed with `ErrNoScope`, and the
  first scoped write sets the `CapScope` bit in `__database/capabilities`, so a
  build that does not implement scoping refuses the store instead of serving
  every tenant's rows. Opening such a store without `ScopeFields` fails with
  `ErrScopeRequired`.
- `Raw`/`RawEach` need a sample type on a scoped store (`ErrSampleRequired`):
  without one there is no record to compare the scope against.
- A zero `ScopeFields` leaves the store byte-identical: no capability record, no
  extra bucket, no format change.

## Transactions

tempest exposes callback-managed transactions only; there is no
`Begin`/`Commit`/`Rollback` API.

```go
err := records.ReadTransaction(ctx, func(tx record.Node) error {
	var u User
	return tx.One(ctx, "ID", 1, &u)
})

err = records.WriteTransaction(ctx, func(tx record.Node) error {
	if err := tx.Save(ctx, &from); err != nil {
		return err
	}
	return tx.Save(ctx, &to)
})
```

Semantics:

- `WriteTransaction` uses `bbolt.Update`, so the callback runs exactly once;
  bbolt does not retry.
- Returning an error rolls the transaction back and returns that error.
- If the context is cancelled before commit, the transaction is rolled back and
  `ctx.Err()` is returned. A callback error takes precedence over a
  cancellation caused by the callback itself.
- A cancellation after a successful commit is not applied retroactively.
- Panics propagate unchanged after bbolt unwinds the transaction. tempest does
  not recover panics.

### Attach to a caller-owned transaction

Use `Attach` to mix tempest operations with raw bbolt writes atomically:

```go
tx, err := brecord.Begin(true)
if err != nil {
	return err
}
defer tx.Rollback()

txn, err := records.Attach(tx)
if err != nil {
	return err
}
if err := txn.Save(ctx, &account); err != nil {
	return err
}

trace, err := tx.CreateBucketIfNotExists([]byte("trace"))
if err != nil {
	return err
}
if err := trace.Put([]byte("event"), []byte("created")); err != nil {
	return err
}

return tx.Commit()
```

- tempest never commits, rolls back, closes, or replaces the supplied
  transaction, and never opens a managed transaction for a bound `Tx`.
- The full `Node` surface is available, including descendants from `From`,
  `WithCodec`, `PrefixScan` and `RangeScan`.
- Writable and read-only transactions are accepted. Writes through a read-only
  transaction fail with bbolt's `ErrTxNotWritable`.
- A transaction from another database returns `record.ErrTxFromDifferentDB`; a nil
  transaction or receiver returns `record.ErrNilParam`.
- A bound `Tx` is valid only for the lifetime of its transaction. Using it
  after commit or rollback is undefined behavior, exactly like using the bbolt
  transaction itself.

## Nested buckets and scanning

```go
notes := records.From("notes")
private := notes.From("private")
work := notes.From("work")

err := private.Save(ctx, &Note{ID: "p1", Text: "private"})
err = work.Save(ctx, &Note{ID: "w1", Text: "work"})

path := notes.Bucket() // []string{"notes"}
```

Each node supports the full API and can select its own codec:

```go
node := records.From("archive").WithCodec(record.JSONCodec)
```

`BucketScanner` discovers child nodes:

```go
children, err := records.PrefixScan(ctx, "notes/")
children, err = records.RangeScan(ctx, "notes/a", "notes/z")
```

## Key/value access

```go
err := records.Set(ctx, "sessions", sessionID, &session)

var session Session
err = records.Get(ctx, "sessions", sessionID, &session)

err = records.SetBytes(ctx, "cache", "key", []byte("value"))
raw, err := records.GetBytes(ctx, "cache", "key")

exists, err := records.KeyExists(ctx, "sessions", sessionID)
err = records.Delete(ctx, "sessions", sessionID)
```

A nil value stores a zero-length value; `Get` then yields the destination's
zero value.

## Codecs

A codec's `Marshal` receives the caller's entity pointer for `Save`, `Update`
and `UpdateField`; `Set` passes its value unchanged (a pointer, scalar or map).
`Unmarshal` receives:

| Read path | Destination |
|---|---|
| `One`, `Each` | `*T` |
| `Find`/`Range`/`Prefix`/`All` into `*[]T` | `*T` (element slot) |
| `Find`/`Range`/`Prefix`/`All` into `*[]*T` | `**T` (pointer slot) |
| `Iterator` internal decode | `*T` |
| `Iterator.Decode(&out)` | the caller's pointer |
| `Aggregate`, reference scans | `*map[string]any` |

The destination is zeroed before `Unmarshal`. A codec must therefore accept
the extra indirection for pointer-element slices; `codec_contract_test.go` runs
this matrix with a pointer-strict codec. Implement `record.ProjectedCodec` to make
`Query.Project` cheap.


The default codec is JSON (`record.JSONCodec`). Select another codec per store or
node:

```go
records, err := record.Open(ctx, bdb, record.Config{Codec: record.JSONCodec})
node := records.From("archive").WithCodec(myCodec)
```

A custom codec implements:

```go
type Codec interface {
	Marshal(v any) ([]byte, error)
	Unmarshal(b []byte, v any) error
	Name() string
}
```

The codec name is stored in each bucket's metadata. Opening a bucket with a
different codec returns `record.ErrDifferentCodec`. Read paths may instead surface
the underlying decode error, so keep a node bound to the codec it was written
with.

## Encryption

Enable encryption by passing a raw 32-byte key and one or more flags:

```go
records, err := record.Open(ctx, bdb, record.Config{
	Root:            [][]byte{[]byte("db")},
	Secret:          key,
	EncryptKeys:     true,
	EncryptValues:   true,
	EncryptMetadata: true,
})
```

- `EncryptKeys` deterministically encrypts primary keys, index values and
  key/value keys with AES-SIV, so exact lookups keep working.
- `EncryptValues` seals record and key/value values. Bucket names and the codec
  name stay readable.
- `EncryptMetadata` seals auto-increment counters.
- Ordered and prefix lookups depend on index ordering, which ciphertext does not
  preserve. They return `record.ErrEncryptedOrdering` when keys are encrypted.
- Opening an encrypted store without the key or with a different mode returns
  `record.ErrWrongMode`; a wrong key returns `record.ErrAuthFailed`.
- `ReEncrypt` / `RotateAll` rewrite the whole store under a new key atomically.
  Run them with exclusive access. `VerifyAll` checks every value decrypts.
- In-place migration from plaintext to encrypted storage is not supported.

See [Encryption](../../README.md#encryption) for the complete model, and [AGENTS.md](../../AGENTS.md#encryption-internals) for the implementation details.

## Compression

`Config.Compress` Zstd-compresses record values and key/value values on the
plaintext side of encryption; `Config.CompressLevel` selects the level and
`Config.MinCompress` skips small values. Keys, index values and auto-increment
counters are never compressed. Reads always detect the `ZCMP` envelope, so a
store written compressed stays readable with `Compress` disabled (and values
written without compression are readable with it enabled). Compression works
with or without encryption and survives `ReEncrypt`/`RotateAll`.

## Errors

Classify with `errors.Is`, not string comparison:

| Sentinel | Meaning |
|----------|---------|
| `ErrNotFound` | No record matches. |
| `ErrAlreadyExists` | Duplicate unique value. |
| `ErrNoID` | No `id` tag or `ID` field. |
| `ErrZeroID` | Primary key is zero. |
| `ErrImmutableID` | `UpdateField` targeted the primary key. |
| `ErrBadType` | Wrong value type. |
| `ErrUnknownTag` | Unrecognized struct tag. |
| `ErrIdxNotFound` | Index does not exist. |
| `ErrSlicePtrNeeded` | Expected a pointer to a slice. |
| `ErrStructPtrNeeded` | Expected a pointer to a struct. |
| `ErrPtrNeeded` | Expected a pointer. |
| `ErrNoName` | No struct name and no explicit bucket. |
| `ErrIncompatibleValue` | Value does not match the field type. |
| `ErrSampleRequired` | `Iter`/`Raw`/`RawEach` needs a sample for matchers/ordering. |
| `ErrStreamOrdered` | `Iter` cannot stream an `OrderBy` query. |
| `ErrDifferentCodec` | Bucket was written with another codec. |
| `ErrIncompatibleVersion` | Unsupported on-disk format version. |
| `ErrTxFromDifferentDB` | Attached transaction belongs to another database. |
| `ErrNilParam` | Nil required argument. |
| `ErrNilContext` | Nil context. |
| `ErrEncryptedOrdering` | Ordered/prefix query on encrypted keys. |
| `ErrAuthFailed` | Ciphertext failed authentication. |
| `ErrInvalidKey` | Missing or malformed key. |
| `ErrInvalidConfig` | Inconsistent encryption config. |
| `ErrWrongMode` | Store mode does not match the persisted marker. |

Errors are wrapped as `tempest <operation>: <cause>` while preserving the cause
in the chain.

## Contexts

Database open, CRUD, finder, query, scanner, key/value and transaction methods
accept a context. A nil context returns `ErrNilContext`. Cancellation is
cooperative: it is checked at operation boundaries and loop checkpoints, but
cannot interrupt a bbolt lock wait, codec code, or an unreturned callback.
Committed writes and published read results are not retroactively changed to
cancellation errors.

## Performance

- JSON decoding dominates unindexed scans, `Count`, and matcher-less `Delete`.
  For high-throughput workloads, use a faster codec.
- `Count` and matcher-less `Delete` skip decoding entirely.
- Every bbolt commit is an fsync. Batch writes with `WriteTransaction` instead
  of saving one record per loop.
- Index the fields you filter on. `One` falls back to a full scan when the field
  is not indexed.

## License and compatibility

`record.Version` (`"1.0.0"`) is written to new databases. Unknown versions are
rejected with `ErrIncompatibleVersion` instead of being misread. MIT licensed;
see [../LICENSE](../../LICENSE).

For a guided tour of the whole module, start at
[../README.md](../../README.md).
