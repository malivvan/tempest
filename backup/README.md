# backup

`backup` takes point-in-time, content-addressed, incremental snapshots of a set of
objects and restores them.

The core is written against a narrow `ObjectStore` interface (List/Get/Put/Delete/
Stat over prefix-keyed objects), so it has no opinion about where bytes live. The
`blobstore` subpackage adapts it to [`object`](../../store/object).

```go
import (
    "github.com/malivvan/tempest/backup"
    "github.com/malivvan/tempest/backup/blobstore"
)

st := blobstore.New(store.Objects(nil), "app-data")
snap := backup.New(st, backup.Config{DataPrefix: "os/"})

idx, err := snap.Create(ctx, backup.KindManual, "")   // capture
err      = snap.Restore(ctx, idx.ID)                    // roll back
```

## How it works

- **Capture** walks every live object under `DataPrefix`, hashes the content, and
  uploads only blobs that are not already present — so a snapshot is incremental
  and deduplicated, and unchanged objects cost no bytes. Each snapshot gets a
  time-sortable ULID id, so the index lists in creation order.
- Artifacts live under `DataPrefix + "_snapshots/"`, which is **excluded from
  capture**, so snapshots never snapshot themselves.
- Each snapshot carries a complete, gzip-compressed manifest of its objects, so it
  is independently restorable even though blob *data* is shared across snapshots.
- The manifest is hashed into the index; **restore verifies the hash before doing
  anything**, and refuses (fail-closed) on a mismatch.
- Manifest keys are validated segment by segment, so a crafted manifest cannot
  write outside the data prefix or into the reserved artifact area.
- `Restore` takes a `pre-restore` snapshot first, so a bad restore is reversible.

## Snapshot kinds

| Constant | Meaning |
|---|---|
| `KindManual` | taken on request |
| `KindScheduled` | taken by the `Scheduler` |
| `KindPreRestore` | taken automatically before a restore |

## Retention

`Prune(ctx, policy)` applies `Policy` (daily/weekly retention). `DefaultPolicy` is
used by `NewScheduler` when the policy is zero.

## Metering

Metering is an interface with **no implementation here**, because what "bytes
stored" means for billing is the application's business:

```go
type Meterer interface {
    MeterSnapshotBytes(ctx context.Context, accountID string, bytes int64)
}
```

Wire one with `Snapshotter.WithMeter`; a standalone deployment wires none and
nothing is reported. `StorageUsage` reports the bytes held, broken down by kind.

## Testing

`objectstore.go` is the whole contract, so the suite ships an in-memory
implementation (`memstore_test.go`) and never needs a database.

## Scheduling

`NewScheduler(snap, interval, policy)` drives snapshots plus retention. `Start`
runs it until the context is cancelled; `RunOnce` takes one snapshot and prunes,
and is exported so a caller can trigger it manually.

A scheduler can be queue-backed instead of purely in-process:

```go
sc := backup.NewScheduler(snap, 24*time.Hour, backup.DefaultPolicy)
sc.Queue = st.Queues(nil) // the root store's durable job registry
sc.Start(ctx)
```

With `Queue` set, `Start` registers `RunOnce` as the job `backup.snapshot` on the
queue and drives `RunDue`. The schedule is then durable (a restart resumes it
instead of forgetting it), and exactly one of several processes sharing the
database runs each interval, because the queue's lease decides the winner. A nil
`Queue` keeps the plain ticker, which fires on its own interval and knows nothing
about other processes.
