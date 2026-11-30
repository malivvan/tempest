raft [![Build Status](https://github.com/malivvan/tempest/internal/raft/workflows/ci/badge.svg)](https://github.com/malivvan/tempest/internal/raft/actions)
[![Go Reference](https://pkg.go.dev/badge/github.com/malivvan/tempest/internal/raft.svg)](https://pkg.go.dev/github.com/malivvan/tempest/internal/raft)
[![Go Report Card](https://goreportcard.com/badge/github.com/malivvan/tempest/internal/raft)](https://goreportcard.com/report/github.com/malivvan/tempest/internal/raft)
[![License: MPL 2.0](https://img.shields.io/badge/License-MPL%202.0-brightgreen.svg)](https://opensource.org/licenses/MPL-2.0)
[![Build Status](https://github.com/malivvan/tempest/internal/raft/actions/workflows/ci.yml/badge.svg)](https://github.com/malivvan/tempest/internal/raft/actions)
[![Release](https://img.shields.io/github/v/release/hashicorp/raft)](https://github.com/malivvan/tempest/internal/raft/releases)
[![Issues](https://img.shields.io/github/issues/hashicorp/raft)](https://github.com/malivvan/tempest/internal/raft/issues)
[![Pull Requests](https://img.shields.io/github/issues-pr/hashicorp/raft)](https://github.com/malivvan/tempest/internal/raft/pulls)
====

raft is a [Go](http://www.golang.org) library that manages a replicated
log and can be used with an FSM to manage replicated state machines. It
is a library for providing [consensus](http://en.wikipedia.org/wiki/Consensus_(computer_science)).

The use cases for such a library are far-reaching, such as replicated state
machines which are a key component of many distributed systems. They enable
building Consistent, Partition Tolerant (CP) systems, with limited
fault tolerance as well.

## Building

If you wish to build raft you'll need Go version 1.16+ installed.

Please check your installation with:

```
go version
```

## Documentation

For complete documentation, see the associated [Godoc](http://godoc.org/github.com/malivvan/tempest/internal/raft).

To prevent complications with cgo, the primary backend `MDBStore` is in a separate repository,
called [raft-mdb](https://github.com/hashicorp/raft-mdb). That is the recommended implementation
for the `LogStore` and `StableStore`.

A pure Go backend using [Bbolt](https://github.com/etcd-io/bbolt) is also available called
[raft-boltdb](https://github.com/hashicorp/raft-boltdb). It can also be used as a `LogStore`
and `StableStore`.

Benchmark helpers for a backend live in this package: `FirstIndex`, `LastIndex`, `GetLog`,
`StoreLog`, `StoreLogs`, `DeleteRange`, `Set`, `Get`, `SetUint64` and `GetUint64` each take a
`*testing.B` and a `LogStore` or `StableStore`, so a backend compares itself against the others
by running the same functions.

## Community Contributed Examples 
- [Raft gRPC Example](https://github.com/Jille/raft-grpc-example) - Utilizing the Raft repository with gRPC
- [Raft-based KV-store Example](https://github.com/otoolep/hraftd) - Uses Hashicorp Raft to build a distributed key-value store


## Tagged Releases

As of September 2017, HashiCorp will start using tags for this library to clearly indicate
major version updates. We recommend you vendor your application's dependency on this library.

* v0.1.0 is the original stable version of the library that was in main and has been maintained
with no breaking API changes. This was in use by Consul prior to version 0.7.0.

* v1.0.0 takes the changes that were staged in the library-v2-stage-one branch. This version
manages server identities using a UUID, so introduces some breaking API changes. It also versions
the Raft protocol, and requires some special steps when interoperating with Raft servers running
older versions of the library (see the detailed comment in config.go about version compatibility).
You can reference https://github.com/hashicorp/consul/pull/2222 for an idea of what was required
to port Consul to these new interfaces.

    This version includes some new features as well, including non voting servers, a new address
    provider abstraction in the transport layer, and more resilient snapshots.

## Protocol

raft is based on ["Raft: In Search of an Understandable Consensus Algorithm"](https://raft.github.io/raft.pdf)

A high level overview of the Raft protocol is described below, but for details please read the full
[Raft paper](https://raft.github.io/raft.pdf)
followed by the raft source. Any questions about the raft protocol should be sent to the
[raft-dev mailing list](https://groups.google.com/forum/#!forum/raft-dev).

### Protocol Description

Raft nodes are always in one of three states: follower, candidate or leader. All
nodes initially start out as a follower. In this state, nodes can accept log entries
from a leader and cast votes. If no entries are received for some time, nodes
self-promote to the candidate state. In the candidate state nodes request votes from
their peers. If a candidate receives a quorum of votes, then it is promoted to a leader.
The leader must accept new log entries and replicate to all the other followers.
In addition, if stale reads are not acceptable, all queries must also be performed on
the leader.

Once a cluster has a leader, it is able to accept new log entries. A client can
request that a leader append a new log entry, which is an opaque binary blob to
Raft. The leader then writes the entry to durable storage and attempts to replicate
to a quorum of followers. Once the log entry is considered *committed*, it can be
*applied* to a finite state machine. The finite state machine is application specific,
and is implemented using an interface.

An obvious question relates to the unbounded nature of a replicated log. Raft provides
a mechanism by which the current state is snapshotted, and the log is compacted. Because
of the FSM abstraction, restoring the state of the FSM must result in the same state
as a replay of old logs. This allows Raft to capture the FSM state at a point in time,
and then remove all the logs that were used to reach that state. This is performed automatically
without user intervention, and prevents unbounded disk usage as well as minimizing
time spent replaying logs.

Lastly, there is the issue of updating the peer set when new servers are joining
or existing servers are leaving. As long as a quorum of nodes is available, this
is not an issue as Raft provides mechanisms to dynamically update the peer set.
If a quorum of nodes is unavailable, then this becomes a very challenging issue.
For example, suppose there are only 2 peers, A and B. The quorum size is also
2, meaning both nodes must agree to commit a log entry. If either A or B fails,
it is now impossible to reach quorum. This means the cluster is unable to add,
or remove a node, or commit any additional log entries. This results in *unavailability*.
At this point, manual intervention would be required to remove either A or B,
and to restart the remaining node in bootstrap mode.

A Raft cluster of 3 nodes can tolerate a single node failure, while a cluster
of 5 can tolerate 2 node failures. The recommended configuration is to either
run 3 or 5 raft servers. This maximizes availability without
greatly sacrificing performance.

In terms of performance, Raft is comparable to Paxos. Assuming stable leadership,
committing a log entry requires a single round trip to half of the cluster.
Thus performance is bound by disk I/O and network latency.

### Wire format

The network transport and the payloads raft persists are encoded with binco
serializers generated from `//binco:` directives in `binco.gen.go`; there is no
msgpack dependency. One RPC frame is

```text
request  : [ rpcType: 1 byte ] [ payloadLen: 4 bytes big-endian ] [ payload ]
response : [ payloadLen: 4 bytes big-endian ] [ payload ]
```

The request type byte comes first because the server reads it before the payload,
to label metrics and pick a decoder. A request payload is the generated
serializer output of the message itself, except `AppendEntriesRequest`, which
travels as `WireAppendEntriesRequest` so that a log entry's `AppendedAt` can be
carried as Unix nanoseconds with `0` meaning the zero time — the generated time
codec encodes an instant and cannot round-trip `time.Time{}`. A response payload
is a `WireResponse` envelope: the error text plus the response value, marshalled
with its own serializer and tagged present or absent.

Some properties are part of the contract:

* A frame is rejected before allocation when it claims more than 512 MiB
  (`maxRPCFrameBytes`); an `InstallSnapshot` body is not part of the frame and
  follows it unframed, which is why the header frame ends exactly where the body
  starts.
* binco encodes a nil slice and an empty one identically, so a decoded message
  carries an empty non-nil slice where the sender had nil. Everything in raft
  compares lengths, so this is invisible to the library.
* The layout is part of the protocol. Changing a directed field, its order or its
  codec changes the bytes, so it needs a `ProtocolVersion` bump — protocol version
  4 is where the binco format starts, and a version 3 peer cannot interoperate
  with it.

The serializers are generated per package, and `internal/raft` is internal, so
the CLI's scratch generator has to live inside the module:

```sh
# regenerate
mkdir -p .binco-tmp
TMPDIR=$PWD/.binco-tmp go run github.com/malivvan/binco/cmd@v1.2.0 ./internal/raft
rm -rf .binco-tmp

# CI staleness gate
scratch="$(mktemp -d ./.binco-check.XXXXXX)"
TMPDIR="$PWD/$scratch" go run github.com/malivvan/binco/cmd@v1.2.0 -check ./internal/raft
rm -rf "$scratch"
```

The generator registers types in file-name then declaration order, so a directed
type must sort after the types its fields use: `config.go` and `configuration.go`
and `log.go` define the small types, `messages.go` the RPC messages, and
`wire.go` the wire mirror types.

## Metrics Emission

This library emits metrics through tempest's series store. It imports
`github.com/malivvan/tempest/store/series` directly; there are no build tags
and no separate metrics package.

`series.NewSeriesSink(series.SeriesSinkConfig{Store: ts})` buffers metric
updates and writes them as points to the series store, and
`series.NewGlobalMetrics(series.DefaultMetricsConfig("raft"), sink)` installs
that sink as the process-wide backend. Without a configured global instance,
the package-level metric calls are no-ops.

Gauges and samples are appended as points; counter updates are appended as
deltas. Labels become part of the series name, and the prefix/hostname/service
filters mirror the historical metrics configuration.

## Logging

The package carries its own key/value logger in `hclog*.go` (the `go-hclog`
implementation that used to live in `internal/raft/hclog`). It provides logging levels that
reduce output as the level rises, unlike the standard library `log` package, `Printf` style
formatting through `Fmt`, a human readable output mode for development and a JSON mode for
production. `Logger` is the interface `Config.Logger` asks for, and the package accepts any
implementation of it.

### Use the global logger

```go
DefaultLogger().Info("hello world")
```

```text
2017-07-05T16:15:55.167-0700 [INFO ] hello world
```

The value behind `DefaultLogger` can be changed with `SetDefaultLogger`, or by editing
`DefaultOptions` before the default logger is first built.

### Create a new logger

```go
appLogger := NewLogger(&LoggerOptions{
	Name:  "my-app",
	Level: LevelFromString("DEBUG"),
})
```

### Emit an Info level message with 2 key/value pairs

```go
input := "5.5"
_, err := strconv.ParseInt(input, 10, 32)
if err != nil {
	appLogger.Info("Invalid input for ParseInt", "input", input, "error", err)
}
```

```text
... [INFO ] my-app: Invalid input for ParseInt: input=5.5 error="strconv.ParseInt: parsing "5.5": invalid syntax"
```

### Create a new Logger for a major subsystem

```go
subsystemLogger := appLogger.Named("transport")
subsystemLogger.Info("we are transporting something")
```

```text
... [INFO ] my-app.transport: we are transporting something
```

Notice that logs emitted by `subsystemLogger` contain `my-app.transport`, reflecting both the
application and subsystem names.

### Create a new Logger with fixed key/value pairs

Using `With()` will include a specific key-value pair in all messages emitted by that logger.

```go
requestID := "5fb446b6-6eba-821d-df1b-cd7501b6a363"
requestLogger := subsystemLogger.With("request", requestID)
requestLogger.Info("we are transporting a request")
```

```text
... [INFO ] my-app.transport: we are transporting a request: request=5fb446b6-6eba-821d-df1b-cd7501b6a363
```

This allows sub loggers to be context specific without having to thread that into all the
callers.

### Using `Fmt()`

```go
totalBandwidth := 200
appLogger.Info("total bandwidth exceeded", "bandwidth", Fmt("%d GB/s", totalBandwidth))
```

```text
... [INFO ] my-app: total bandwidth exceeded: bandwidth="200 GB/s"
```

### Use this with code that uses the standard library logger

If you want to use the standard library's `log.Logger` interface you can wrap a `Logger` by
calling the `StandardLogger()` method. This allows you to use it with the familiar `Println()`,
`Printf()`, etc. For example:

```go
stdLogger := appLogger.StandardLogger(&StandardLoggerOptions{
	InferLevels: true,
})
// Printf() is provided by stdlib log.Logger interface, not by the Logger interface
stdLogger.Printf("[DEBUG] %+v", stdLogger)
```

```text
... [DEBUG] my-app: &{mu:{state:0 sema:0} prefix: flag:0 out:0xc42000a0a0 buf:[]}
```

Alternatively, you may configure the system-wide logger:

```go
// log the standard logger from 'import "log"'
log.SetOutput(appLogger.StandardWriter(&StandardLoggerOptions{InferLevels: true}))
log.SetPrefix("")
log.SetFlags(0)

log.Printf("[DEBUG] %d", 42)
```

```text
... [DEBUG] my-app: 42
```

Notice that if `appLogger` is initialized with the `INFO` log level, _and_ you specify
`InferLevels: true`, you will not see any output here. You must change `appLogger` to `DEBUG` to
see output. See the docs for more information.

If the log lines start with a timestamp you can use the `InferLevelsWithTimestamp` option to try
and ignore them. Please note that in order for `InferLevelsWithTimestamp` to be relevant,
`InferLevels` must be set to `true`.

### Other pieces

`NewNullLogger` returns a logger that discards everything, which is what a caller who wants no
output from raft should pass. `NewInterceptLogger` returns a logger that forwards every message
to a set of registered sinks while still logging itself, which is what `cluster` uses to attach
its own handler. `FromStandardLogger` adapts a `*log.Logger` the other way, `WithContext`/
`FromContext` carry a logger on a `context.Context` (`FromContext` falls back to the default
logger), `NewLeveledWriter`/`NewSinkAdapter` connect a `Logger` to an `io.Writer` or a sink, and
`ExcludeByMessage`, `ExcludeByPrefix` and `ExcludeByRegexp` filter messages before they reach the
output. `Stacktrace` and `CapturedStacktrace` format the current stack for an error path.

## Developer documentation

This documentation provides a high level introduction to the raft implementation in
this package. The intended audience is anyone interested in understanding or
contributing to the code.

1. [Terminology](#terminology)
2. [Operations](#operations)
   1. [Apply](#apply)
3. [Threads](#threads)
4. [Divergence from the Raft paper](#divergence-from-the-raft-paper)
5. [Membership changes](#membership-changes)
6. [Fuzzy testing framework](#fuzzy-testing-framework)

## Terminology

This documentation uses the following terms as defined.

* **Cluster** - the set of peers in the raft configuration
* **Peer** - a node that participates in the consensus protocol using this raft
  package. A peer may be in one of the following states: **follower**, **candidate**,
  or **leader**.
* **Log** - the full set of log entries.
* **Log Entry** - an entry in the log. Each entry has an index that is used to order it
  relative to other log entries.
  * **Committed** -  A log entry is considered committed if it is safe for that entry to be
    applied to state machines. A log entry is committed once the leader that created the
    entry has replicated it on a majority of the peers. A peer has successfully
    replicated the entry once it is persisted.
  * **Applied** - log entry applied to the state machine (FSM)
* **Term** - raft divides time into terms of arbitrary length. Terms are numbered with
  consecutive integers. Each term begins with an election, in which one or more candidates
  attempt to become leader. If a candidate wins the election, then it serves as leader for
  the rest of the term. If the election ends with a split vote, the term will end with no
  leader.
* **FSM** - finite state machine, stores the cluster state
* **Client** - the application that uses this raft library

## Operations

### Leader Write

Most write operations must be performed on the leader.

* RequestConfigChange - update the raft peer list configuration
* Apply - apply a log entry to the log on a majority of peers, and the FSM. See [Apply](#apply) for more details.
* Barrier - a special Apply that does not modify the FSM, used to wait for previous logs to be applied
* LeadershipTransfer - stop accepting client requests, and tell a different peer to start a leadership election
* Restore (Snapshot) - overwrite the cluster state with the contents of the snapshot (excluding cluster configuration)
* VerifyLeader - send a heartbeat to all voters to confirm the peer is still the leader

### Follower Write

* BootstrapCluster - store the cluster configuration in the local log store


### Read

Read operations can be performed on a peer in any state.

* AppliedIndex - get the index of the last log entry applied to the FSM
* GetConfiguration - return the latest cluster configuration
* LastContact - get the last time this peer made contact with the leader
* LastIndex - get the index of the latest stored log entry
* Leader - get the address of the peer that is currently the leader
* Snapshot - snapshot the current state of the FSM into a file
* State - return the state of the peer
* Stats - return some stats about the peer and the cluster

### Apply

Apply is the primary operation provided by raft. A client calls `Raft.Apply` to apply
a command to the FSM. A command will first be committed, i.e., durably stored on a
quorum of raft nodes. Then, the committed command is applied to fsm.

This sequence diagram shows the steps involved in a `Raft.Apply` operation. Each box
across the top is a separate thread. The name in the box identifies the state of the peer
(leader or follower) and the thread (`<peer state>:<thread name>`). When there are
multiple copies of the thread, it is indicated with `(each peer)`.

```mermaid
sequenceDiagram
   autonumber
 
   participant client
   participant leadermain as leader:main
   participant leaderfsm as leader:fsm
   participant leaderreplicate as leader:replicate (each peer)
   participant followermain as follower:main (each peer)
   participant followerfsm as follower:fsm (each peer)
 
   client-)leadermain: applyCh to dispatchLogs
   leadermain->>leadermain: store logs to disk
 
   leadermain-)leaderreplicate: triggerCh
   leaderreplicate-->>followermain: Transport.AppendEntries RPC
 
   followermain->>followermain: store logs to disk
 
   opt leader commit index is ahead of peer commit index
       followermain-)followerfsm: fsmMutateCh <br>apply committed logs
       followerfsm->>followerfsm: fsm.Apply
   end
 
   followermain-->>leaderreplicate: respond success=true
   leaderreplicate->>leaderreplicate: update commitment
 
   opt quorum commit index has increased
       leaderreplicate-)leadermain: commitCh
       leadermain-)leaderfsm: fsmMutateCh
       leaderfsm->>leaderfsm: fsm.Apply
       leaderfsm-)client: future.respond
   end

```

Following is the description of each step as shown in the above diagram

1. The raft node handles the `Raft.Apply` call by creating a new log entry and send the entry
to the `applyCh` channel.

2. If the node is not a leader, the method will return an error of `ErrNotLeader`. Otherwise,
the main loop of the leader node calls `raft.dispatchLogs` to write the log entry locally.

3. `raft.dispatchLogs` also sends a notification to the `f.triggerCh` of each follower (`map[ServerID]*followerReplication`) to start replicating log entries to the followers.

4. For each follower, the leader has started a long running routine (`replicate`) to
replicates log entries. On receiving a log entry to the `triggerCh`, the `replicate`
routine makes the `Transport.AppendEntries` RPC call to do the replication. The log entries
to be replicated are from the follower's nextIndex to min(nextIndex + maxAppendEntries, 
leader's lastIndex). Another parameter to AppendEntries is the LeaderCommitIndex. Following
is some examples:

```
AppendEntries(Log: 1..5, LeaderCommitIndex: 0)   // Replicating log entries 1..5, 
                                                 // the leader hasn't committed any log entry;
AppendEntries(Log: 6..8, LeaderCommitIndex: 4)   // Replicating log entries 6..8,
                                                 // log 0..4 are committed after the leader receives
                                                 // a quorum of responses
AppendEntries(Log: 9, LeaderCommitIndex: 8)      // Replicating log entry 9,
                                                 // log 5..8 are committed.
AppendEntries(Log: , LeaderCommitIndex: 9)       // no new log, bumping the commit index
                                                 // to let the follower stay up to date of the
                                                 // latest committed entries
```

5. The follower which receives the `appendEntries` RPC calls invokes `raft.appendEntries` to handle
the request. It appends any new entries to the local log store.

6. In the same method on the follower as step 5, if the LeaderCommitIndex > this follower's
commitIndex, the follower updates it's commitIndex to min(LeaderCommitIndex, index of its last
log entries). In the first `AppendEntries` call of the above example, the follower won't
update it's commitIndex, because LeaderCommitIndex is 0. The last RPC call doesn't contain
any new log, whereas the follower will update its commitIndex to 9.

Further, the follower start `processLogs` to send all the committed entries that haven't been
applied to fsm (`fsmMutateCh <- batch`). Otherwise (i.e., `commitIndex <= lastApplied`),
the appendEntries RPC call returns success.

Therefore, it's possible that a very small window of time exists when all followers have
committed the log to disk, the write has been realized in the FSM of the leader but the
followers have not yet applied the log to their FSM.

7. The peer applies the committed entries to the FSM.

8. If all went well, the follower responds success (`resp.Success = true`) to the 
`appendEntries` RPC call.

9. On receiving the successful response from `Transport.AppendEntries`, the leader needs to
update the fsm based on the replicated log entries. Specifically, the leader finds the
highest log entry index that has been replicated to a quorum of the servers (
`if quorumMatchIndex > c.commitIndex`), update `commitIndex` to that index, and
notify through the `commitCh` channel.

10. The leader receives the notification on the  `r.leaderState.commitCh` channel and starts
grouping the entries that can be applied to the fsm.

11. `processLogs` applies all the committed entries that haven't been applied by batching the log entries and forwarding them through the `fsmMutateCh` channel to fsm.

12. The actual place applying the committed log entries is in the main loop of `runFSM()`.

13. After the log entries that contains the client req are applied to the fsm, the fsm
module will set the responses to the client request (`req.future.respond(nil)`). From the
client's point of view, the future returned by `Raft.Apply` should now be unblocked and
calls to `Error()` or `Response()` should return the data at this point.

## Threads

Raft uses the following threads to handle operations. The name of the thread is in bold,
and a short description of the operation handled by the thread follows. The main thread is
responsible for handling many operations.

* **run** (main thread) - different behaviour based on peer state
   * follower
      * processRPC (from rpcCh)
         * AppendEntries
         * RequestVote
         * InstallSnapshot
         * TimeoutNow
      * liveBootstrap (from bootstrapCh)
      * periodic heartbeatTimer (HeartbeatTimeout)
   * candidate - starts an election for itself when called
      * processRPC (from rpcCh) - same as follower
      * acceptVote (from askPeerForVote)
   * leader - first starts replication to all peers, and applies a Noop log to ensure the new leader has committed up to the commit index
      * processRPC (from rpcCh) - same as follower, however we don’t actually expect to receive any RPCs other than a RequestVote
      * leadershipTransfer (from leadershipTransferCh) - 
      * commit (from commitCh) -
      * verifyLeader (from verifyCh) -
      * user restore snapshot (from userRestoreCh) -
      * changeConfig (from configurationChangeCh) -
      * dispatchLogs (from applyCh) - handle client Raft.Apply requests by persisting logs to disk, and notifying replication goroutines to replicate the new logs
      * checkLease (periodically LeaseTimeout) -
* **runFSM** - has exclusive access to the FSM, all reads and writes must send a message to this thread. Commands:
   * apply logs to the FSM, from the fsmMutateCh, from processLogs, from leaderLoop (leader) or appendEntries RPC (follower/candidate)
   * restore a snapshot to the FSM, from the fsmMutateCh, from restoreUserSnapshot (leader) or installSnapshot RPC (follower/candidate)
   * capture snapshot, from fsmSnapshotCh, from takeSnapshot (runSnapshot thread)
* **runSnapshot** - handles the slower part of taking a snapshot. From a pointer captured by the FSM.Snapshot operation, this thread persists the snapshot by calling FSMSnapshot.Persist. Also calls compactLogs to delete old logs.
   * periodically (SnapshotInterval) takeSnapshot for log compaction
   * user snapshot, from userSnapshotCh, takeSnapshot to return to the user
* **askPeerForVote (candidate only)** - short lived goroutine that synchronously sends a RequestVote RPC to all voting peers, and waits for the response. One goroutine per voting peer.
* **replicate (leader only)** - long running goroutine that synchronously sends log entry AppendEntry RPCs to all peers. Also starts the heartbeat thread, and possibly the pipelineDecode thread. Runs sendLatestSnapshot when AppendEntry fails.
   * **heartbeat (leader only)** - long running goroutine that synchronously sends heartbeat AppendEntry RPCs to all peers.
   * **pipelineDecode (leader only)**

## Divergence from the Raft paper

In 2013 HashiCorp created its own Raft implementation based on the just
released [Raft paper by Diego Ongaro and John Ousterhout][paper]. This was
before [Diego's subsequent Raft dissertation][diss] in 2014, and long before
third party analyses such as Heidi Howard and Ittai Abraham's [Raft does not
Guarantee Liveness in the face of Network Faults ][live]
in 2020.[^1]

HashiCorp's Raft library usage grew rapidly through its use in [Consul][consul]
and [Nomad][nomad], and [later Vault][vault], in parallel with rapidly
expanding use in [etcd][etcd] and other implementations.

The explosion in activity between live systems and research led to a wide
divergence between not only implementations, but implementations and the
original paper and dissertation.

This document attempts to explain where this implementation either meaningfully
diverges from the original Raft paper, or makes an implementation choice not
explicitly outlined in the paper.

This is **not** expected to be a comprehensive list. Additions and edits are
welcome!

### Asynchronous Heartbeats

The Raft paper defines heartbeats as empty AppendEntries RPCs which are sent by
the leader to each server after elections and during idle periods to prevent
election timeouts.

This implementation performs [heartbeating concurrently][async-heart] with other
AppendEntries RPCs to avoid having to set the election timeout high enough to
account for the max acceptable disk operation. This allows the heartbeat
timeout to detect network partitions much more quickly without risking causing
an election during periodic but ephemeral spikes in disk io latency.

### Rejecting votes when there's already a leader

The [Raft does not Guarantee liveness][live] paper describes how certain
partitions can prevent Raft clusters from making progress by causing continual
elections.

This implementation implements the second of the suggested fixes from Howard's
paper: rejecting vote request RPCs when there is already an established leader.
The paper defines this more precisely as:

> ...ignore RequestVote RPCs if they have received an AppendEntries RPC from
> the leader within the election timeout. 

This approach is actually mentioned in the Cluster membership changes section
of the original Raft paper, but explicitly excludes its use during "normal"
elections:

> To prevent this problem, servers disregard RequestVote RPCs when they believe
> a current leader exists. Specifically, if a server receives a RequestVote RPC
> within the minimum election timeout of hearing from a current leader, it does
> not update its term or grant its vote.  This does not affect normal
> elections...

So this implementation follows the later paper's suggestion and ignores the
original paper's exclusion of this logic during normal operation.

### Pre-Vote

This implementation implements the Pre-Vote extension defined in the
[Raft dissertation][diss] (§9.6). Pre-Vote is an optimization where a candidate
discovers whether its index is up to date and therefore able to win an election
before incrementing its term and causing an election.

The Pre-Vote extension is enabled by default but may be disabled in using the
[Config.PreVoteDisabled][prevote-config] flag.

### Leadership Transfer

This implementation implements the Leadership Transfer extension
as defined in the [Raft dissertation][diss] (§3.10). Leadership transfer is an
optimization that allows the current leader to hand off leadership to a
follower to avoid waiting for the election timeout during regular operations
such as restarts and upgrades.

While leadership transfer in defined in the Raft dissertation, this
implementation extends the specification slightly because of _another_
divergence: [rejecting votes when there's already a
leader](#rejecting-votes-when-theres-already-a-leader). Since other followers
would reject the intended new-leader's request for a vote, an extra
[`LeadershipTransfer` flag][transleader-flag] is added to override that
behavior in the case of leadership transfers.

All Raft members should support leadership transfers before a transfer is
attempted. The feature is **not** enabled by default and requires explicitly
triggering at the application level. Consul was the first to implement this via
mechanisms in their [API/CLI][transleader-cli] and [graceful agent
shutdown][transleader-shutdown].

[^1]: See https://raft.github.io/ for a comprehensive list of papers and
    resources.

[paper]: https://raft.github.io/raft.pdf
[diss]: https://github.com/ongardie/dissertation#readme
[live]: https://decentralizedthoughts.github.io/2020-12-12-raft-liveness-full-omission/
[consul]: https://github.com/hashicorp/consul
[nomad]: https://github.com/hashicorp/nomad
[vault]: https://github.com/hashicorp/vault
[etcd]: https://etcd.io/
[async-heart]: https://github.com/malivvan/tempest/internal/raft/blob/v1.7.3/replication.go#L385-L387
[prevote-config]: https://pkg.go.dev/github.com/malivvan/tempest/internal/raft#Config.PreVoteDisabled
[transleader-flag]: https://pkg.go.dev/github.com/malivvan/tempest/internal/raft#RequestVoteRequest.LeadershipTransfer
[transleader-cli]: https://github.com/hashicorp/consul/issues/5405
[transleader-shutdown]: https://github.com/hashicorp/consul/issues/5406

## Membership changes

This is the design note behind the configuration API: what a configuration is,
which operations change it, and what that implies for the code. It is the reason
the package tracks two configurations and writes every change through the log,
instead of keeping a peer list in a separate file whose content could drift from
the log and the snapshot.

### Goals

- Bring the implementation in line with the description in the Raft
  dissertation.
- Catch new servers up before granting them a vote, and allow permanent
  non-voting members.
- Eliminate the `peers.json` file, to avoid issues of consistency between it and
  the log and snapshot.

### Data model

A *configuration* is a set of servers, where each server has an address and a
mode that is either:

- **Voter**: a server whose vote is counted in elections and whose match index is
  used in advancing the leader's commit index.
- **Nonvoter**: a server that receives log entries but is not considered for
  elections or commitment purposes.
- **Staging**: a server that acts like a nonvoter with one exception: once a
  staging server receives enough log entries to catch up sufficiently to the
  leader's log, the leader invokes a membership change to change the staging
  server to a voter.

All changes to the configuration are done by writing a new configuration to the
log. The new configuration takes effect as soon as it is appended to the log, not
when it is committed like a normal state-machine command. Per the dissertation,
there can be at most one uncommitted configuration at a time: the next
configuration may not be created until the prior one has been committed. It is
not strictly necessary to follow those rules for nonvoter and staging servers,
but treating all changes uniformly is simpler.

Each server tracks two configurations:

1. its *committed configuration*: the latest configuration in the log or snapshot
   that has been committed, along with its index;
2. its *latest configuration*: the latest configuration in the log or snapshot
   (committed or not), along with its index.

When no membership change is happening, the two are the same. The latest
configuration is almost always the one used, except:

- when followers truncate the suffix of their logs, where they may need to fall
  back to the committed configuration;
- when snapshotting, where the committed configuration is written to correspond
  with the committed log prefix that is being snapshotted.

### Application API

- `AddVoter`: the server becomes staging unless it is already a voter.
- `AddNonvoter`: the server becomes nonvoter unless it is staging or a voter.
- `DemoteVoter`: the server becomes nonvoter unless it is absent.
- `RemovePeer`: the server is removed from the configuration.
- `GetConfiguration`: waits for the latest configuration to commit and returns
  the committed one.

The operations are not quite symmetric, but they capture the possible intent of
the caller. For example, if the intent is to make sure a server does not have a
vote, but the server is not part of the configuration at all, it probably should
not be added as a nonvoting server.

Each application-level operation is interpreted by the leader and, if it has an
effect, causes the leader to write a new configuration entry to its log. Which
particular application-level operation caused the entry need not be part of the
log entry.

This diagram shows the possible transitions:

```text
+-----------------------------------------------------------------------------+
|                                                                             |
|                      Start ->  +--------+                                   |
|            ,------<------------|        |                                   |
|           /                    | absent |                                   |
|          /       RemovePeer--> |        | <---RemovePeer                    |
|         /            |         +--------+               \                   |
|        /             |            |                      \                  |
|   AddNonvoter        |         AddVoter                   \                 |
|       |       ,->---' `--<-.      |                        \                |
|       v      /              \     v                         \               |
|  +----------+                +----------+                    +----------+   |
|  |          | ---AddVoter--> |          | -log caught up --> |          |   |
|  | nonvoter |                | staging  |                    |  voter   |   |
|  |          | <-DemoteVoter- |          |                 ,- |          |   |
|  +----------+         \      +----------+                /   +----------+   |
|                        \                                /                   |
|                         `--------------<---------------'                    |
|                                                                             |
+-----------------------------------------------------------------------------+
```

### Code implications

- There is no peer store to keep in sync: a `peers.json` file introduces the
  possibility of getting out of sync with the log and the snapshot, and it is
  hard to maintain atomically as the log changes. It is also not clear whether it
  is meant to track the committed or the latest configuration.
- Servers search their snapshot and log to find the committed configuration and
  the latest configuration on startup.
- Bootstrap initializes the log or snapshot with an application-provided
  configuration entry rather than reading a peer list.
- Snapshots store the index of their configuration along with the configuration
  itself, which is useful in debug log messages.
- Configuration change requests come in through their own channel, and one may
  not proceed until the last has been committed.
- Deciding when a log is sufficiently caught up can be refined later; an easy and
  decent placeholder is to promote a staging server once it has reached 95% of
  the leader's commit index.

### Open questions

The note ends with the questions it was circulated for, and they are still the
right ones to ask of a change here:

- Is this the direction the package should keep taking?
- Is there anything here that should be left out?
- Is there anything else that is forgotten?
- What needs to be considered in terms of backwards compatibility?
- What implication does it have on the current tests?
- How should the small changes sprinkled all over the library be tested?

## Fuzzy testing framework

Inspired by http://colin-scott.github.io/blog/2015/10/07/fuzzing-raft-for-fun-and-profit/ the
`fuzzy_*.go` files in this package are a framework and a set of test scenarios for testing the
behavior and correctness of the raft library under various conditions.

### Framework

The framework allows you to construct multiple node raft clusters, connected by an instrumented
transport that allows a test to inject various transport level behaviors to simulate various
scenarios (e.g. you can have your hook fail all transport calls to a particular node to simulate
it being partitioned off the network). There are helpers to create and Apply well known sequences
of test data, and to examine the final state of the cluster, the nodes FSMs and the raft log.
The test nodes use in-memory Raft log and stable stores; the framework does not
test persistence across restarts. Snapshots use file storage.

The framework is unexported test code (`fuzzy_cluster_test.go`, `fuzzy_transport_test.go`,
`fuzzy_node_test.go`, …) that compiles into the package's test binary alongside the ordinary
tests.

### Running

The tests run with the standard go test framework, but they are slow and timing sensitive, so —
like the integration tests, which need `INTEG_TESTS` — every scenario calls `checkFuzzy` and skips
unless `FUZZ_TESTS` is set. Run `make fuzz` from this directory, which sets `FUZZ_TESTS=yes` and
runs the scenarios listed in the `Makefile`'s `FUZZ_SCENARIOS`; from the repository root the same
run is

```
FUZZ_TESTS=yes go test ./internal/raft/ -run '$(FUZZ_SCENARIOS)' -timeout=20m
```

A plain `go test ./internal/raft/` therefore stays fast and skips them. As these tests are looking
for timing and other edge cases, a pass from a single run isn't enough, the tests needs running
repeatedly to build up confidence.

### Test Scenarios

The follow test scenario's are currently implemented. Each test concludes with a standard set of validations

 * Each node raft log contains the same set of entries (term/index/data).
 * The raft log contains data matching the client request for each call to `Raft.Apply()` that reported success.
 * Each node's FSM saw the same sequence of Apply(*Log) calls.
 * A verifier at the transport level verifies a number of transport level invariants.

Most tests run with a background workload that is constantly apply()ing new entries to the log. [when there's a leader]

#### TestRaft_LeaderPartitions

This creates a 5 node cluster and then repeated partitions multiple nodes off (including the current leader), 
then heals the partition and repeats. At the end all partitions are removed. [clearly inspired by Jepson]

#### TestRaft_NoIssueSanity

Is a basic 5 node cluster test, it starts a 5 node cluster applies some data, then does the verifications

#### TestRaft_SlowSendVote

Tests what happens when RequestVote requests are delaying being sent to other nodes

#### TestRaft_SlowRecvVote

Tests what happens when RequestVote responses are delaying being received by the sender.

#### TestRaft_AddMembership

Starts a 3 node cluster, and then adds 2 new members to the cluster.

#### TestRaft_AddRemoveNodesNotLeader

Starts a 5 node cluster, and then then removes 2 follower nodes from the cluster.

#### TestRaft_FuzzyRemoveLeader

Starts a 5 node cluster, and then removes the node that is the leader.

#### TestRaft_RemovePartitionedNode

Starts a 5 node cluster, partitions one of the follower nodes off the network, and then tells the leader to remove that node, then heals the partition.
