# cluster

Raft-backed cluster replication for a tempest store. Each node owns its own
`*tempest.Store`; writes are proposed through
[`hashicorp/raft`](https://github.com/malivvan/tempest/internal/raft) on the leader and applied,
in raft-log order, to the same logical state on every node. Reads are served
directly from the local replica.

## Model

```text
write ──▶ leader encodes command ──▶ raft.Apply ──▶ committed to quorum
                                                       │
                 every node's FSM applies the command  ▼
                 to its own *tempest.Store (every sub-store)

read  ──▶ local *tempest.Store  (no raft round-trip)
```

- The **leader is the only writer**. A write facade encodes the operation into
  a `Command` and calls `raft.Apply`; the FSM dispatches the command to the
  *same* store method the caller would have used, so replicated behavior cannot
  drift from direct behavior.
- **Reads** hit the local store. Leader reads are linearizable; follower reads
  are eventually consistent and can be made read-your-writes-safe with
  `Barrier` (see [Consistency](#consistency)).
- **Encryption is per-node at rest.** Commands carry logical plaintext; each
  node seals it with its own derived keys. The salt is generated per store and
  is carried inside snapshots, so the only cross-node requirement is a shared
  password.

## Setup

```go
ctx := context.Background()

node, err := cluster.Open(ctx, cluster.Config{
    NodeID:    "node-1",
    BindAddr:  "127.0.0.1:7001",          // raft transport address
    Dir:       "./data/node-1",           // raft log/stable/snapshot store
    Bootstrap: true,                      // first node forms the cluster
    StorePath: "./data/node-1/tempest.db",
    StoreMode: 0o600,
    StoreOpts: &tempest.Options{Password: "shared-secret"},
})
if err != nil { /* ... */ }
defer node.Close()
```

A second node opens with `Bootstrap: false` and joins the cluster through the
leader:

```go
// on node-2
n2, _ := cluster.Open(ctx, cluster.Config{ /* NodeID node-2, no Bootstrap */ })

// on the leader
leader.Join("node-2", "127.0.0.1:7002")
```

## Persistence

A node keeps two files under `Dir`: `raft.db` for the raft log and stable store,
and `snapshots/` for snapshots. The tempest replica lives at `StorePath`.

`raft.db` is written by a bolt-backed store defined in this package
(`raftstore.go`) rather than by `hashicorp/raft-boltdb`, so the module carries no
extra serialization dependency. The `logs` bucket is keyed by the 8-byte
big-endian raft index and each entry is a binco-encoded `raft.Log`; the `conf`
bucket holds the stable key/value pairs. A `raft.db` written by raft-boltdb is
not readable: re-create the node or restore from a snapshot.

The raft log also holds configuration entries, whose payload is encoded by the
raft package itself. A build with raft protocol version 4 (the binco wire
format) changed that encoding, so a `raft.db` written by an older build of this
module cannot be replayed either: delete it and let the node re-join or
re-bootstrap.

## Replicated writes

Each store has a write facade; the local store remains available for reads via
`Node.Store()`. Off-leader writes return `cluster.ErrNotLeader`.

```go
// db (records) — register the record type so followers can apply it.
cluster.Register((*User)(nil)) // call on every node
err := node.Record().Save(ctx, &User{ID: "u1", Name: "alice"})
err = node.Record().From("actor").Save(ctx, &Actor{ID: 1})
err = node.Record().UpdateField(ctx, &User{ID: "u1"}, "Name", "alicia")
err = node.Record().DeleteStruct(ctx, &User{ID: "u1"})

// db (raw key/value)
err = node.Record().Set(ctx, "settings", "theme", "dark")  // value encoded on the leader
err = node.Record().SetBytes(ctx, "blobs", "raw", raw)     // caller-encoded bytes
err = node.Record().Delete(ctx, "settings", "theme")

// ts (time series)
err = node.Series().Insert(ctx, "cpu", series.Point{Timestamp: now, Value: 42.0})
err = node.Series().InsertMany(ctx, "cpu", pts)
n, err := node.Series().DeleteRange(ctx, "cpu", start, end) // returns removed count
err = node.Series().SetLabels(ctx, "cpu", map[string]string{"host": "a"})
err = node.Series().SetRetention(ctx, "cpu", series.Retention{MaxPoints: 1000})

// vec (vectors)
err = node.Vector().CreateCollection("colors", 2, vector.Dot, false)
err = node.Vector().CreateCollectionWithOptions(ctx, opts)
err = node.Vector().EnsureCollection(ctx, "colors")
err = node.Vector().Upsert("colors", points)
err = node.Vector().Delete("colors", []string{"red"})
err = node.Vector().Flush(ctx) // drain every replica's write buffer

// fts (full-text indexes)
err = node.Search().Create("docs", search.Config{}) // built-in tokenizers only
err = node.Search().Upsert("docs", "d1", "alpha beta")
err = node.Search().Delete("docs", "d1")
err = node.Search().Drop("docs")

// graphs (property graphs)
err = node.Graphs().Create("social")
err = node.Graphs().UpsertNode("social", &graphs.Node{ID: "a", Type: "person"})
err = node.Graphs().UpsertEdge("social", &graphs.Edge{ID: "e1", From: "a", To: "b", Type: "knows"})
err = node.Graphs().DeleteEdge("social", "e1")
err = node.Graphs().DeleteNode("social", "a")
err = node.Graphs().Drop("social")

// object (flat objects)
err = node.Objects().Put("tenant-a", "docs/q3.pdf", data)
err = node.Objects().Move("tenant-a", "docs/q3.pdf", "reports/q3.pdf")
err = node.Objects().Delete("tenant-a", "reports/q3.pdf")
err = node.Objects().DropBucket("tenant-a")

// fstree (files)
fsys := node.Fstree().Open("data")
err = fsys.Mkdir(ctx, "/docs", 0o755)
err = fsys.MkdirAll(ctx, "/docs/2026/q1", 0o755)
err = fsys.WriteFile(ctx, "/docs/readme.txt", []byte("hello"), 0o644)
err = fsys.Rename(ctx, "/docs/readme.txt", "/docs/README.txt")
err = fsys.Truncate(ctx, "/docs/README.txt", 0)
err = fsys.Chmod(ctx, "/docs/README.txt", 0o600)
err = fsys.Chtimes(ctx, "/docs/README.txt", atime, mtime)
err = fsys.Chown(ctx, "/docs/README.txt", uid, gid)
err = fsys.Symlink(ctx, "/docs/README.txt", "/docs/latest")
```

Streaming writes buffer in memory and are replicated once, on `Close`, so a
partial file never enters the raft log:

```go
f, err := fsys.Create(ctx, "/docs/report.txt", 0o644)
if err != nil {
	return err
}
if _, err := io.Copy(f, source); err != nil { // many Write calls
	return err
}
err = f.Close() // one command with the complete content
```

`OpenWriter` opens the leader's current content for appending; `WriteAt` and
`Truncate` edit the buffer before `Close` publishes it. Writes made elsewhere
between `OpenWriter` and `Close` are not observed: the buffer replaces the
content.

Records and raw key/value writes are encoded on the leader and applied
verbatim, so all nodes must register the same record serializers. Keys use the same
type-sensitive encoding as direct access, so an int key and a string key never
collide. Directory times are pinned into `Mkdir`/`MkdirAll` commands, and
snapshots drain the vector buffer first, so buffered points survive a restore.

A replicated vector write goes through the live `Collection`, exactly like a
direct store write: the in-memory Flat/HNSW index on every replica reflects the
change immediately, and the points are buffered until `Vector().Flush`, the
flush threshold or close. `Vector().Upsert` therefore returns once the point is
searchable, not once it is durable; callers that need durability call
`Vector().Flush`.

A full-text index created through `Search().Create` must use a built-in
tokenizer. A custom tokenizer is code, not data, so a command cannot carry it;
`Create` rejects it with `cluster.ErrInvalidConfig` instead of silently
substituting the default on the replicas.

## Reading

```go
var u User
err := node.Store().Record(nil).One(ctx, "ID", "u1", &u)

p, err := node.Store().Series(nil).Series("cpu").Get(ctx, ts)

fsys, _ := node.Store().Fstree(nil).Open("data")
b, err := fsys.ReadFile("/docs/README.txt")
```

## Cluster management

```go
addr, id := node.Leader()          // current leader address and ID
state := node.State()              // raft.Leader / Follower / Candidate / Shutdown
stats := node.Stats()              // raft statistics
err := node.Barrier(10*time.Second) // block until prior entries are applied here
err := node.Snapshot()             // force an immediate raft snapshot
err := leader.Join(id, addr)       // add a voter (leader only)
err := leader.Leave(id)            // remove a voter (leader only)
```

## Consistency

- Writes are linearizable at the leader: `raft.Apply` returns only after the
  entry is committed to a quorum and applied.
- Leader reads are linearizable; follower reads are eventually consistent.
  To read your own write from a follower, wait for its applied index to reach
  the leader's, or call `Barrier` on the leader first.
- `cluster.ErrNotLeader` carries no redirect; callers fetch the leader with
  `Leader` and retry there. Auto-forwarding is deliberately not provided.

## Deployment notes

- Every node must use the **same password** in `StoreOpts`. Encryption flags
  matter only when a store is first created.
- The raft transport is **unauthenticated TCP**: run the cluster on a private
  network/VPN.
- `NodeID` must be stable across restarts. `Dir` (raft state) and `StorePath`
  (tempest data) must be local to each node and not shared.
- The raft log carries plaintext commands; treat `Dir` with the same care as
  the raft log of any raft deployment.
- A node that is far behind catches up from a snapshot automatically: the FSM
  serializes the tempest store with `bbolt.Tx.WriteTo` and a joining node
  reopens over the restored bytes.

## Append-only event streams

`Node.Events()` replicates the append-only event-stream store:

```go
seq, err := leader.Events().Append("orders", payload, events.AppendOptions{Kind: "created", Key: "invoice-42"})
removed, err := leader.Events().Trim("orders", seq+1)
```

- `Append` returns the sequence number the leader assigned. Every replica stores
  the same frame because the sequence is fixed by the replicated order and the
  timestamp travels in the command rather than being read again on each node;
  a follower rejects the call with `ErrNotLeader`.
- `Trim` replicates the watermark, so every replica starts returning
  `events.ErrTrimmed` for reads below it at the same point.
- Subscriptions are local: each node reads its own replica with
  `Events().Stream(name)`, which is why the stream is the durable queue the
  subscription drains.

## Read consistency and `Query`

Reads are served from the local replica by default. That is fast and it is what
a follower can always do, but a follower's view may lag the leader's committed
writes. `ReadBarrier` and the `Query` facade make the stronger levels explicit:

```go
// ReadLocal (the default): serve from this replica, no coordination.
err := node.ReadBarrier(ctx, cluster.ReadLocal)

// ReadIndex / ReadLeader: require the leader, confirm leadership with a quorum
// round-trip, and wait until every entry committed before the read is applied.
err = node.ReadBarrier(ctx, cluster.ReadIndex)
if errors.Is(err, cluster.ErrNotLeader) {
    addr, _ := node.Leader() // redirect the caller
}

store, err := node.Query().WithConsistency(cluster.ReadIndex).Store(ctx)
if err == nil {
    err = store.Record(nil).One(ctx, "ID", "u1", &got) // read through the barrier
}
```

- `ReadLocal` never contacts the leader and never fails for a follower.
- `ReadIndex`/`ReadLeader` return `ErrNotLeader` on a follower rather than
  serving a stale read, and bound the wait by the context deadline, so a
  partitioned leader reports the timeout instead of blocking forever.
- `Query` is the read-only facade: it never proposes a write, and it hands out
  the store only after the barrier succeeds. The write path stays on the node's
  per-store facades (`Record()`, `Series()`, `Vector()`, …).

Replicated writes also carry the leader's instant (`Command.At`), and the FSM
pins the ledger clock to it while applying the command. Both replicas therefore
sign the same ledger event and end with the same chain head, instead of each
stamping its own clock; `TestLedgerHeadsIdentical` pins that.

## Limitations (v1)

- fs directory mtimes set by `Remove`/`Rename` use each node's wall clock; file
  content, names and explicit `Chtimes` converge. Full determinism needs a
  `SetNow` clock in fs, which the filesystem does not have yet.
- Large file writes are single raft entries; a chunked command is a follow-up.
- Streaming `OpenFile`+`Write` and `db` raw key/value (`Set`/`SetBytes`) writes
  are not yet covered by the facades; use the path-level and record-level
  facades above.
- TTL sweeps and queue leases are leader-local: they are not replicated, so run
  them through the leader (a follower that runs one mutates only its own
  replica). Replicating them is a follow-up.
