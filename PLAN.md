# Plan: replace `github.com/hashicorp/go-msgpack/v2` with generated binco serializers

**Scope:** `github.com/malivvan/tempest`, package `internal/raft` (the only consumer of go-msgpack).
**Tool:** `github.com/malivvan/binco/cmd@v1.1.0` (the `binco` CLI) plus `//binco:` directives, i.e. the
`github.com/malivvan/binco/gen` generator the CLI drives.
**Outcome:** `github.com/hashicorp/go-msgpack/v2` disappears from `go.mod`/`go.sum`, the raft wire
format and the persisted configuration payload are binco, and every serializer involved is
generated from `//binco:` annotations.

This document is written to be executed by an autonomous agent (deepseek-flash) without further
research. It contains: verified facts with the commands that produced them, the design and the
reasons for it, the exact type/directive inventory, per-work-package instructions with code
sketches, the test plan, the verification matrix, risks, rollback and the commit layout.

**Ground rules for the executor**

1. Work through the work packages (WP) in order. Each WP ends with a **Gate**: do not start the
   next WP until the gate command passes.
2. Every claim under "Verified baseline" was confirmed in this repository at the commit that
   introduced this file. Re-run a command before relying on a fact that a later change may have
   invalidated (line numbers drift; function names do not).
3. Keep the repository clean: no probe files, no `binco.failed.gen.go`, no scratch generator left
   behind. Scratch goes in a temporary directory inside the module (see WP1.2) and is removed in
   the same step.
4. Do not "improve" unrelated code. Do not touch `cluster/raftstore.go` (its `raft.Log` codec is
   already binco), the store packages, or the in-memory transport (it does not encode anything).
5. Where a sketch below is marked *guidance*, the code must still compile, be gofmt-clean, and
   carry a doc comment on every exported identifier (repository rule from `AGENTS.md`).

---

## 1. Verified baseline

### 1.1 The only msgpack consumers are four files in `internal/raft`

```console
$ grep -rln 'hashicorp/go-msgpack' --include='*.go' .
./internal/raft/net_transport.go
./internal/raft/fuzzy_transport_test.go
./internal/raft/testing.go
./internal/raft/util.go
```

`go.mod` requires `github.com/hashicorp/go-msgpack/v2 v2.1.5`; nothing else in the module imports it.

### 1.2 Every call site

| File | Site | What it does today |
|------|------|--------------------|
| `internal/raft/util.go:108` | `decodeMsgPack(buf []byte, out interface{}) error` | msgpack-decode a byte slice into `out` |
| `internal/raft/util.go:116` | `encodeMsgPack(in interface{}) (*bytes.Buffer, error)` | msgpack-encode into a fresh buffer (`TimeNotBuiltin = true`) |
| `internal/raft/configuration.go:307` | `encodePeers` | encodes `[][]byte` of transport peer ids into the *legacy* peers payload |
| `internal/raft/configuration.go:329` | `decodePeers` | decodes that legacy payload |
| `internal/raft/configuration.go:352` | `EncodeConfiguration` | encoded `Configuration` → `[]byte` kept in a log entry |
| `internal/raft/configuration.go:362` | `DecodeConfiguration` | decodes it back (panics on error) |
| `internal/raft/net_transport.go:189` | `netConn.dec *codec.Decoder`, `.enc *codec.Encoder` | one codec pair per pooled connection |
| `internal/raft/net_transport.go:402` | `getConn` | builds `dec`/`enc` with `MsgpackHandle{}` (`TimeNotBuiltin = !msgpackUseNewTimeFormat`) |
| `internal/raft/net_transport.go:603` | `handleConn` | builds the server-side `dec`/`enc` the same way |
| `internal/raft/net_transport.go:635` | `handleCommand` | `dec.Decode(&req)` for `AppendEntries`, `RequestVote`, `RequestPreVote`, `InstallSnapshot`, `TimeoutNow`; encodes `respErr` then `resp.Response` (both `any`) |
| `internal/raft/net_transport.go:765` | `decodeResponse` | `dec.Decode(&rpcError)` then `dec.Decode(resp)` |
| `internal/raft/net_transport.go:790` | `sendRPC` | `w.WriteByte(rpcType)` then `enc.Encode(args)` then flush |
| `internal/raft/testing.go:94` | `MockFSM.Restore` | msgpack-decodes `[][]byte` (the mock log) from the snapshot stream |
| `internal/raft/testing.go:118` | `MockSnapshot.Persist` | msgpack-encodes `[][]byte` into the snapshot sink |
| `internal/raft/fuzzy_transport_test.go:20` | `var codecHandle codec.MsgpackHandle` | the fuzzy transport simulates a real network hop by encoding the request and decoding it into the concrete type (and the same for the response) |
| `internal/raft/util_test.go:15` | `TestMsgpackEncodeTimeDefaultFormat` | golden-bytes test freezing the msgpack time encoding |

Related facts used below:

* The request type byte is already framed outside msgpack: `rpcAppendEntries`, `rpcRequestVote`,
  `rpcRequestPreVote`, `rpcInstallSnapshot`, `rpcTimeoutNow` (constants in `net_transport.go`).
* An `InstallSnapshot` **body** is *not* part of the encoded message: `sendRPC` writes the header,
  then `InstallSnapshot` does `io.Copy(conn.w, data)`, and the server sets
  `rpc.Reader = io.LimitReader(r, req.Size)`. The framing in this plan must keep that property: the
  header frame must end exactly before the body.
* `NetworkTransportConfig.MsgpackUseNewTimeFormat` (`net_transport.go:164`) is copied into the
  private `NetworkTransport.msgpackUseNewTimeFormat` (`:111`, assigned `:236`) and used only for
  `TimeNotBuiltin`. Nothing outside `net_transport.go` reads either field:
  `grep -rn 'MsgpackUseNewTimeFormat' --include='*.go' .` returns only those three lines.
* `Configuration` bytes are **persisted**: `EncodeConfiguration` output is stored as the `Data` of a
  `LogConfiguration` entry (`raft.go`, `api.go`), and the legacy `encodePeers` output is stored in
  `fileSnapshotMeta.Peers` (`file_snapshot.go:189`) and in `Peers []byte` of the RPC messages.
  Replacing msgpack therefore changes an on-disk payload, not just the wire.
* `raft_test.go:3122` feeds `Peers: []byte("invalid msgpack")` to prove a decode failure is handled.
* Types on the wire: `RPCHeader` (embedded in every message), `AppendEntriesRequest/Response`,
  `RequestVoteRequest/Response`, `RequestPreVoteRequest/Response`, `InstallSnapshotRequest/Response`,
  `TimeoutNowRequest/Response`, each carrying `ProtocolVersion`, `SnapshotVersion`, `LogType`
  (inside `Log`), `ServerID`, `ServerAddress`, `ServerSuffrage` and `Configuration` reachable from
  `[]*Log` entries and the configuration payload.

### 1.3 The binco CLI cannot generate for `internal/...` unless its scratch directory is in the module

The CLI renders a temporary generator program into `os.MkdirTemp("", "binco-gen-*")` and runs
`go run <that file>` with the working directory set to the target package
(`cmd/program.go:runProgram`). That ephemeral file is outside the module, so it becomes package
`command-line-arguments` and the `internal` import rule refuses it. Verified:

```console
# directive temporarily added to commands.go, then reverted
$ go run github.com/malivvan/binco/cmd@v1.1.0 -dry-run ./internal/raft
...
ERR binco failed error="... generator failed ...:
package command-line-arguments
	/tmp/binco-gen-3117221930/main.go:15:2: use of internal package github.com/malivvan/tempest/internal/raft not allowed"
```

Pointing `TMPDIR` at a directory **inside the module** moves the scratch program into the module
tree, and the run gets past that check:

```console
$ mkdir -p .binco-probe
$ TMPDIR=$PWD/.binco-probe go run github.com/malivvan/binco/cmd@v1.1.0 -dry-run ./internal/raft
...
ERR binco failed error="... field ProtocolVersion of raft.RPCHeader: no serializer for type:
raft.ProtocolVersion; add it with AddStruct/AddDefinedType, or name an existing codec with WithSerializer"
```

Two conclusions, both load-bearing for this plan:

1. `TMPDIR` inside the module is the supported way to run the CLI on `internal/raft`
   (`.binco-probe` was removed afterwards). CI needs the same wrapper (WP9).
2. **Every** type reachable from a directed struct needs its own directive — the generator does not
   invent a codec for a named type. WP1.1 lists them exhaustively.

### 1.4 What the generator does with raft's exact shapes

A throw-away package with the same shapes (`embedded struct`, `[]*Entry`, `type U8 uint8`,
`time.Time //binco:time=nano`) was generated and inspected, then deleted. The output establishes:

* **Embedded structs work and nest**: `Req{Hdr; ...}` generates
  `n = HdrBinco.Marshal(v.Hdr, bs)` — the embedded field is encoded as one nested value, not
  inlined. `RPCHeader` in every message is therefore fine.
* **Pointer slices work**: `[]*Entry` generates
  `values.NewPtrSerializer[Entry](EntryBinco)` wrapped in `values.NewSliceSerializer[*Entry](...)`.
  `AppendEntriesRequest.Entries []*Log` would encode, but see the next two points.
* **Named types need their own directive**: `type U8 uint8` produced `U8Binco` only because it was
  directed. Undirected named types are a hard generator error (see 1.3).
* **`time.Time` needs a unit and is *not* zero-safe**: `//binco:time=nano` generates
  `scalar.TimeUnixNano`, which writes `UnixNano()` and reads back `time.Unix(0, n)`. The zero
  `time.Time{}` does **not** round-trip (it comes back as a 1754 instant). `Log.AppendedAt` is
  routinely the zero value in tests and in user-constructed `Log` values, so the wire must not use
  the generated time codec for it — see decision D3.
* Generated symbols: `var <Type>Binco` implementing `binco.Serializer[<Type>]` with
  `Marshal/Unmarshal/Size/Skip`, an unexported `<type>Binco` struct, and a
  `<Type>SchemaFingerprint` constant. Files start with
  `// Code generated by binco/gen. DO NOT EDIT.`
* CLI surface: `-o <file>` (default `binco.gen.go`), `-check` (stale/missing → exit non-zero, writes
  nothing, resolves with `-mod=readonly`), `-dry-run`, `-scan` (reports MessagePack imports),
  `-debug`, `-verbose`, `-version`.
* Directive syntax: a line comment `// binco:...` attached to the declaration immediately below it
  (type scope) or as a trailing comment on a field line (field scope); `;`-separated keys;
  `time=nano|sec|milli|micro`(+`utc`), `ignore`, `num=`, `serializer=`, `validator=`, etc.
  Package mode flags (`stream`, `unsafe`, `hybrid`) are package-wide and mutually exclusive.

---

## 2. Goal and non-goals

### Goal

1. No `github.com/hashicorp/go-msgpack` anywhere: not in `go.mod`/`go.sum`, not in one line of Go.
2. Every value that leaves the process over the raft transport, or is persisted as a raft payload,
   is encoded by a **generated** binco serializer (`binco.gen.go` next to the types, produced from
   `//binco:` directives).
3. The wire format is explicit, documented and tested: framing, size limits, decode errors.
4. The change is honest about compatibility: the protocol version is bumped and the (already
   documented) "old raft store is not readable" break is extended to cover configuration entries.

### Non-goals

* No change to `cluster/raftstore.go`, its `raft.Log` codec, or any store format.
* No change to `InmemTransport`/`InmemStore` (in-process, no encoding).
* No new public API beyond what the transport already exposes. `EncodePeer`/`DecodePeer` keep their
  signatures (they are base64/identity of the address, not msgpack).
* No `stream`-mode binco codecs (see D1).
* No attempt to read msgpack bytes in the new build. Mixed-version clusters and raft stores written
  by the old build are unsupported, deliberately and loudly (D5).

---

## 3. Decisions

| # | Decision | Why (and what was rejected) |
|---|----------|-----------------------------|
| **D1** | Use **buffer** codecs (`Marshal`/`Unmarshal`/`Size`/`Skip`) plus an **explicit length-prefixed frame**, not binco `stream` codecs. | `Stream: true` is a *package-wide* generator mode that emits stream twins *instead of* the buffer codecs (`gen` README). `internal/raft` also needs buffer codecs for the **persisted** configuration payload, so stream mode would leave nothing for `EncodeConfiguration`. Buffer mode is also what every other package in this repository uses, so the generated file looks like its neighbours. A struct is not self-delimiting at the top level — only strings, byte slices and containers carry an internal length — hence the explicit frame. |
| **D2** | Framing lives in a new hand-written `internal/raft/wire.go`; **payloads** come from generated serializers. | The generator owns value layouts; it should not own sockets, framing or type dispatch. This keeps regeneration safe: `binco.gen.go` can always be rebuilt from the directives, while the framing is reviewed code. |
| **D3** | `AppendEntriesRequest` travels as a **wire mirror** (`wireAppendEntriesRequest` with `Entries []wireLogEntry`), whose `AppendedAtNanos int64` is `0` for the zero time. `Log` and `AppendEntriesRequest` themselves are **not** directed. | `scalar.TimeUnixNano` cannot represent the zero time (1.4), and `Log.AppendedAt` is zero in tests and for caller-built logs, so a generated time codec would silently corrupt it. `//binco:ignore` on the field was rejected: it would silently drop data the leader sets for operational visibility ("Followers will observe the leader's time"). A mirror keeps the public type untouched, keeps the zero/non-zero distinction, and avoids running the generator over a type (`Log`) whose persisted form belongs to `cluster`. |
| **D4** | No `interface{}` on the wire: typed `marshalRPCRequest`/`unmarshalRPCRequest`/`marshalRPCResponseValue`/`unmarshalRPCResponseValue` switches replace `enc.Encode(args any)` / `dec.Decode(resp any)`. | binco is schema-driven: it needs a concrete type. Today the server encodes `resp.Response (any)` and the client decodes into `resp (any)`; both become a typed switch, which also turns a wrong-type bug into a returned error (`errRPCTypeMismatch`) instead of a peer-side decode failure. |
| **D5** | Bump `ProtocolVersionMax` from `3` to `4`, and document that a pre-change peer cannot interoperate and that raft stores written by the old build must be re-created. | The wire bytes change, and so does the persisted `EncodeConfiguration` payload (1.2). Bumping is the repository rule for a format change (`AGENTS.md`: "a format change requires a version bump and a compatibility path; unknown versions must fail closed"). Failing closed is automatic: the new build cannot decode msgpack bytes, and it returns a decode error rather than misreading them. This mirrors the documented precedent in `cluster/raftstore.go` ("a raft.db written by raft-boltdb is not readable and must be re-created"). |
| **D6** | Keep `NetworkTransportConfig.MsgpackUseNewTimeFormat` as a **deprecated, ignored** field; delete the private `msgpackUseNewTimeFormat`. | Removing a field from a struct literal is a compile break for callers that set it, and the field is harmless once nothing reads it. Marking it `Deprecated:` in the doc comment keeps `go vet`/godoc honest. |
| **D7** | Bound every frame with `maxRPCFrameBytes = 512 << 20` and return `errRPCFrameTooLarge` before allocating. | A desynchronised or hostile peer must not be able to make the follower allocate an arbitrary buffer. 512 MiB is far above any real header frame (the snapshot body is outside the frame) and stays below `max int` on 32-bit hosts, which CI covers (`GOARCH=386`). Inner values are already bounded by `binco`'s length checks against the bytes that arrived. |
| **D8** | Response frames carry a generated envelope `wireResponse{Error string; Present bool; Payload []byte}`. | The current response is "error string, then a value that may be nil" (`resp.Response` is `any`). A generated envelope makes that self-describing, keeps `binco.DecodeExact`'s trailing-byte check meaningful, and removes the need to thread `rpcType` through the client's decode path. |
| **D9** | Reuse `github.com/malivvan/tempest/internal/binco` (`Encode`/`Decode`/`DecodeInto`) for the persisted configuration payload. | Those helpers are the repository's binco pipeline (`binco.Encode` + `DecodeExact`), so raft's payload gets the same exactness guarantees as the stores instead of a bespoke call. |
| **D10** | Add the generated file as `internal/raft/binco.gen.go`, produced with the CLI and a module-internal `TMPDIR`; wire the same invocation into CI and the developer docs. | 1.3: the CLI works for `internal/...` only when its scratch program lands inside the module. `-check` is the CI-friendly staleness gate, `-scan` proves the msgpack import is gone. |

---

## 4. Wire format specification

### 4.1 Frames

```text
request   : [ rpcType: 1 byte ] [ payloadLen: 4 bytes big-endian ] [ payload ]
response  : [ payloadLen: 4 bytes big-endian ] [ payload ]
```

* `rpcType` is one of the existing constants (`rpcAppendEntries`, `rpcRequestVote`,
  `rpcRequestPreVote`, `rpcInstallSnapshot`, `rpcTimeoutNow`). It stays a single raw byte so the
  server can label metrics before decoding anything, and so the heartbeat fast path keeps working.
* `payloadLen` is the exact number of bytes of `payload`; `0 <= payloadLen <= maxRPCFrameBytes`.
* **request payload** = generated serializer output of the concrete message:
  `AppendEntriesRequest` → `wireAppendEntriesRequest`, the other four → the public types.
* **response payload** = generated serializer output of
  `wireResponse{Error string; Present bool; Payload []byte}`, where `Payload` is the generated
  serializer output of the concrete response value, and `Present == false` means "no response
  value" (a nil `resp.Response`).
* `InstallSnapshot` keeps its body **outside** the frame: the frame ends, then the raw snapshot
  bytes follow, and the server does `io.LimitReader(r, req.Size)` exactly as today.
* One request/response pair per connection is framed independently, so pipelining
  (`netPipeline`) simply concatenates request frames on the write side and reads one response frame
  per in-flight request on the read side.

### 4.2 Invariants

1. A frame that claims more than `maxRPCFrameBytes` is rejected with `errRPCFrameTooLarge` **before**
   any allocation.
2. A truncated frame surfaces the `io` error (`io.ErrUnexpectedEOF` from `io.ReadFull`); it never
   panics.
3. An unknown request byte returns `errRPCUnknownType`; a payload that does not decode returns the
   binco error wrapped with context.
4. Trailing bytes inside a frame are an error (`binco.DecodeExact`), which is how a desynchronised
   stream is detected.
5. The frames of a given build are frozen: any change to a directed field list, order or codec is a
   wire format change and requires a protocol version bump.
6. Decoding msgpack from an old peer fails with an error, never with a misread message.

### 4.3 API added by `wire.go`

```go
// framing
const (
	rpcFrameLenBytes = 4
	maxRPCFrameBytes = 512 << 20
)
var (
	errRPCFrameTooLarge = errors.New("raft: rpc frame too large")
	errRPCUnknownType   = errors.New("raft: unknown rpc type")
	errRPCTypeMismatch  = errors.New("raft: rpc payload does not match its rpc type")
)

type wireCodec struct {
	r   *bufio.Reader
	w   *bufio.Writer
	buf []byte // per-connection reusable frame buffer
}

func newWireCodec(r *bufio.Reader, w *bufio.Writer) *wireCodec
func (c *wireCodec) readFrame() ([]byte, error)
func (c *wireCodec) writeFrame(payload []byte) error
func (c *wireCodec) writeRequest(rpcType uint8, args any) error
func (c *wireCodec) readRequestPayload(rpcType uint8) (any, error)
func (c *wireCodec) writeResponse(rpcType uint8, resp RPCResponse) error
func (c *wireCodec) readResponseValue(out any) (rpcErr string, err error)

// payload marshal/unmarshal, usable without a socket (tests, fuzzy transport)
func marshalRPCRequestPayload(rpcType uint8, args any) ([]byte, error)
func unmarshalRPCRequestPayload(rpcType uint8, payload []byte) (any, error)
func marshalRPCResponseValue(resp any) (payload []byte, present bool, err error)
func unmarshalRPCResponseValue(payload []byte, out any) error

// zero-safe log entry conversion
func toWireLogEntries(logs []*Log) []wireLogEntry
func fromWireLogEntries(entries []wireLogEntry) []*Log
func toWireAppendEntriesRequest(req *AppendEntriesRequest) wireAppendEntriesRequest
func fromWireAppendEntriesRequest(w *wireAppendEntriesRequest) *AppendEntriesRequest
```

---

## 5. Type inventory and directive map

Add exactly these `// binco:` directives. The comment must sit immediately above the `type`
declaration, with no blank line in between. `// binco:` and `//binco:` are both accepted.

### 5.1 Types whose *public* form is the wire form

| Type | File | Directive | Generated |
|------|------|-----------|-----------|
| `ProtocolVersion` | `config.go` (`type ProtocolVersion int`) | `// binco:` | `ProtocolVersionBinco` |
| `LogType` | `log.go` (`type LogType uint8`) | `// binco:` | `LogTypeBinco` |
| `SnapshotVersion` | `config.go` (`type SnapshotVersion int`) | `// binco:` | `SnapshotVersionBinco` |
| `RPCHeader` | `commands.go` | `// binco:` | `RPCHeaderBinco` |
| `AppendEntriesResponse` | `commands.go` | `// binco:` | `AppendEntriesResponseBinco` |
| `RequestVoteRequest` | `commands.go` | `// binco:` | `RequestVoteRequestBinco` |
| `RequestVoteResponse` | `commands.go` | `// binco:` | `RequestVoteResponseBinco` |
| `RequestPreVoteRequest` | `commands.go` | `// binco:` | `RequestPreVoteRequestBinco` |
| `RequestPreVoteResponse` | `commands.go` | `// binco:` | `RequestPreVoteResponseBinco` |
| `InstallSnapshotRequest` | `commands.go` | `// binco:` | `InstallSnapshotRequestBinco` |
| `InstallSnapshotResponse` | `commands.go` | `// binco:` | `InstallSnapshotResponseBinco` |
| `TimeoutNowRequest` | `commands.go` | `// binco:` | `TimeoutNowRequestBinco` |
| `TimeoutNowResponse` | `commands.go` | `// binco:` | `TimeoutNowResponseBinco` |
| `ServerSuffrage` | `configuration.go` | `// binco:` | `ServerSuffrageBinco` |
| `ServerID` | `configuration.go` | `// binco:` | `ServerIDBinco` |
| `ServerAddress` | `configuration.go` | `// binco:` | `ServerAddressBinco` |
| `Server` | `configuration.go` | `// binco:` | `ServerBinco` |
| `Configuration` | `configuration.go` | `// binco:` | `ConfigurationBinco` |

### 5.2 New wire types (declared in `wire.go`, directed)

```go
// wireLogEntry is the on-the-wire form of a log entry. AppendedAt is carried as
// nanoseconds since the Unix epoch with 0 standing for the zero time, because a
// generated time codec cannot round-trip time.Time{}.
// binco:
type wireLogEntry struct {
	Index           uint64
	Term            uint64
	Type            LogType
	Data            []byte
	Extensions      []byte
	AppendedAtNanos int64
}

// wireAppendEntriesRequest is the on-the-wire form of AppendEntriesRequest; it
// mirrors the public type except that entries use wireLogEntry.
// binco:
type wireAppendEntriesRequest struct {
	RPCHeader
	Term              uint64
	Leader            []byte
	PrevLogEntry      uint64
	PrevLogTerm       uint64
	Entries           []wireLogEntry
	LeaderCommitIndex uint64
}

// wireResponse is the envelope of an RPC response: the error text and an
// optional response value already marshalled with its own serializer.
// binco:
type wireResponse struct {
	Error   string
	Present bool
	Payload []byte
}
```

> Note the field **order** must match the public type's order so the mirror is an obvious
> transcription (`RPCHeader`, `Term`, `Leader`, `PrevLogEntry`, `PrevLogTerm`, `Entries`,
> `LeaderCommitIndex`).

### 5.3 Deliberately **not** directed

| Type | Why |
|------|-----|
| `Log` | its `AppendedAt time.Time` cannot round-trip the zero value through the generated time codec; it travels as `wireLogEntry`. Its persisted form belongs to `cluster/raftstore.go` (already binco, untouched). |
| `AppendEntriesRequest` | travels as `wireAppendEntriesRequest`, so the public type stays free of generated code and of the time hazard. |
| `RPC`, `RPCResponse`, `ConfigurationStore`, transports | contain `any`, channels, `io.Reader` or interfaces; never encoded as a whole. |
| `[][]byte` (legacy peers payload) | a container, not a struct: hand-wired in `configuration.go` as `values.NewSliceSerializer(values.ByteSlice, &values.SliceConfig[[]byte]{})` next to the generated code (decision D2). |

---

## 6. Work packages

### WP0 — Baseline

```console
$ git log --oneline -1
$ go build ./...
$ go test ./internal/raft/ -count=1 -timeout 600s
$ go test ./cluster/ -count=1 -timeout 300s
```

Record the output of the last command; the migration must leave it green. Also run

```console
$ go run github.com/malivvan/binco/cmd@v1.1.0 -scan ./internal/raft
```

and keep its MessagePack section (it reports the four files from 1.1). It must report **zero**
MessagePack imports at the end (WP9).

**Gate:** build and both test commands pass before any edit.

### WP1 — Directives, generation, generated file

**WP1.1 Add the directives.** Apply table 5.1 plus the three types from 5.2 (the 5.2 types are
created in WP2, so the first generation run covers 5.1 only; regenerate in WP2).
The directive goes on the line directly above `type X ...`:

```go
// ProtocolVersion is the version of the protocol ...
//
// binco:
type ProtocolVersion int
```

and in `commands.go`, on every message type, e.g.

```go
// AppendEntriesResponse is the response returned from an
// AppendEntriesRequest.
// binco:
type AppendEntriesResponse struct {
```

**WP1.2 Generate.** The CLI's scratch program must live inside the module (1.3):

```console
$ mkdir -p .binco-tmp
$ TMPDIR=$PWD/.binco-tmp go run github.com/malivvan/binco/cmd@v1.1.0 -dry-run ./internal/raft
# iterate until the dry run succeeds; the error names the exact missing type/codec
$ TMPDIR=$PWD/.binco-tmp go run github.com/malivvan/binco/cmd@v1.1.0 ./internal/raft
$ rm -rf .binco-tmp
```

Expected: `binco.gen.go` written (a few KB), `gofmt -l internal/raft` clean.
If the generator reports a missing serializer for a named type, add that type's directive — do not
hand-write a codec, and do not add a `serializer=` override.

**WP1.3 Commit-readiness checks.**

```console
$ head -3 internal/raft/binco.gen.go            # "// Code generated by binco/gen. DO NOT EDIT."
$ grep -c 'Binco = ' internal/raft/binco.gen.go  # 18+ serializers
$ go build ./internal/raft/
```

**Gate:** `binco.gen.go` exists, builds, is gofmt-clean, and `gofmt -l internal/raft` is empty.
(Some generated serializers are still unused at this point; that is expected and temporary — Go
allows unused package-level vars.)

### WP2 — `internal/raft/wire.go`

Create `wire.go` with:

1. The three directed wire types from 5.2 exactly as written (they are new, so add the directive
   immediately and regenerate at the end of this WP).
2. Framing (`wireCodec`, `readFrame`, `writeFrame`) per 4.1/4.2. Implementation notes:
   * `readFrame`: `io.ReadFull` the 4-byte header, decode with
     `binary.BigEndian.Uint32`, compare against `maxRPCFrameBytes` **as a `uint32`** before
     converting (`size := int(n)` is safe afterwards on 32-bit, since 512 MiB < `max int32`),
     then `io.ReadFull` the payload into the reused buffer.
   * `writeFrame`: reject oversize payloads, write the header, then the payload. The caller owns the
     flush, exactly as `sendRPC` does today.
   * The buffer is per connection: `cap(c.buf) < size` → `make([]byte, size)`; then `c.buf[:size]`.
3. Payload marshal/unmarshal (decision D4):

```go
func marshalRPCRequestPayload(rpcType uint8, args any) ([]byte, error) {
	switch req := args.(type) {
	case *AppendEntriesRequest:
		if rpcType != rpcAppendEntries {
			return nil, fmt.Errorf("%w: %T sent as %d", errRPCTypeMismatch, args, rpcType)
		}
		w := toWireAppendEntriesRequest(req)
		return binco.Encode(wireAppendEntriesRequestBinco, w)
	case *RequestVoteRequest:
		if rpcType != rpcRequestVote { ... }
		return binco.Encode(RequestVoteRequestBinco, *req)
	// ... RequestPreVoteRequest, InstallSnapshotRequest, TimeoutNowRequest
	default:
		return nil, fmt.Errorf("%w: %T", errRPCTypeMismatch, args)
	}
}
```

`unmarshalRPCRequestPayload` mirrors it and returns the concrete `*XxxRequest` as `any`;
`marshalRPCResponseValue`/`unmarshalRPCResponseValue` do the same for the five response types
(`Present` is `false` and `payload` empty for a nil `resp`).

4. Zero-safe entry conversion:

```go
func toWireLogEntries(logs []*Log) []wireLogEntry {
	if logs == nil {
		return nil
	}
	out := make([]wireLogEntry, len(logs))
	for i, l := range logs {
		out[i] = wireLogEntry{Index: l.Index, Term: l.Term, Type: l.Type, Data: l.Data,
			Extensions: l.Extensions, AppendedAtNanos: appendedAtNanos(l.AppendedAt)}
	}
	return out
}

// appendedAtNanos reports t in Unix nanoseconds, and 0 for the zero time.
func appendedAtNanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// appendedAt rebuilds the time, mapping the 0 sentinel back to the zero value.
func appendedAt(nanos int64) time.Time {
	if nanos == 0 {
		return time.Time{}
	}
	return time.Unix(0, nanos).UTC()
}
```

*(guidance: keep `Data []byte` assignments as-is; a `nil` slice stays `nil` through
`values.ByteSlice`, an empty one stays empty — assert that in the tests.)*

5. `wireCodec` methods in terms of the above:

```go
func (c *wireCodec) writeRequest(rpcType uint8, args any) error {
	payload, err := marshalRPCRequestPayload(rpcType, args)
	if err != nil {
		return err
	}
	// The type byte comes first so the server can read it with r.ReadByte()
	// before it reads the frame, exactly as the msgpack version did.
	if err := c.w.WriteByte(rpcType); err != nil {
		return err
	}
	return c.writeFrame(payload)
}
```

> **Order matters.** The type byte is written **before** the frame (the msgpack version did the same
> with `WriteByte` + `enc.Encode`), because `handleCommand` reads that byte first to label metrics
> and choose the decode path, and only then reads the payload. The order is part of the wire
> format, so it is stated both here and at the top of `wire.go`.

```go
func (c *wireCodec) readRequestPayload(rpcType uint8) (any, error) {
	frame, err := c.readFrame()
	if err != nil {
		return nil, err
	}
	return unmarshalRPCRequestPayload(rpcType, frame)
}

func (c *wireCodec) writeResponse(rpcType uint8, resp RPCResponse) error {
	payload, present, err := marshalRPCResponseValue(resp.Response)
	if err != nil {
		return err
	}
	env := wireResponse{Present: present, Payload: payload}
	if resp.Error != nil {
		env.Error = resp.Error.Error()
	}
	frame, err := binco.Encode(wireResponseBinco, env)
	if err != nil {
		return err
	}
	return c.writeFrame(frame)
}

func (c *wireCodec) readResponseValue(out any) (string, error) {
	frame, err := c.readFrame()
	if err != nil {
		return "", err
	}
	env, err := binco.Decode(wireResponseBinco, frame)
	if err != nil {
		return "", err
	}
	if env.Present {
		if err := unmarshalRPCResponseValue(env.Payload, out); err != nil {
			return "", err
		}
	}
	return env.Error, nil
}
```

6. Regenerate (WP1.2 commands) so `wireLogEntryBinco`, `wireAppendEntriesRequestBinco` and
   `wireResponseBinco` exist.

**Gate:**

```console
$ go build ./internal/raft/
$ gofmt -l internal/raft
$ TMPDIR=$PWD/.binco-tmp go run github.com/malivvan/binco/cmd@v1.1.0 -check ./internal/raft   # (create/remove .binco-tmp around it)
```

### WP3 — `internal/raft/net_transport.go`

Remove the codec entirely and route everything through `wireCodec`.

1. Delete the import `"github.com/hashicorp/go-msgpack/v2/codec"`.
2. `netConn`:

```go
type netConn struct {
	target ServerAddress
	conn   net.Conn
	w      *bufio.Writer
	wire   *wireCodec
}
```

3. `getConn` (`:402`): build `r := bufio.NewReaderSize(conn, connReceiveBufferSize)`,
   `w := bufio.NewWriterSize(conn, connSendBufferSize)`, `wire: newWireCodec(r, w)`; delete the
   `codec.MsgpackHandle` block and the `msgpackUseNewTimeFormat` use.
4. `handleConn` (`:603`): `wc := newWireCodec(bufio.NewReaderSize(conn, connReceiveBufferSize),
   bufio.NewWriter(conn))`, call `n.handleCommand(r, wc)`, keep the `w.Flush()` loop exactly as it
   is (the flush must stay *after* the response frame is written).
5. `handleCommand(r *bufio.Reader, wc *wireCodec) error`: keep `r.ReadByte()` for the type and the
   metrics, then replace each `dec.Decode(&req)` with
   `cmd, err := wc.readRequestPayload(rpcType)` plus a type switch that fills `rpc.Command` and the
   metric labels. Behaviour that must survive:
   * heartbeat detection (`req.Term != 0 && leaderAddr != nil && req.PrevLogEntry == 0 && ...`),
   * `rpc.Reader = io.LimitReader(r, req.Size)` for `InstallSnapshot`,
   * the `default: return fmt.Errorf("unknown rpc type %d", rpcType)` path — use
     `fmt.Errorf("%w: %d", errRPCUnknownType, rpcType)` instead so it is testable,
   * the response write: `wc.writeResponse(rpcType, resp)` (this replaces the two `enc.Encode`
     calls and keeps sending the error before the value).
6. `decodeResponse` (`:765`):

```go
func decodeResponse(conn *netConn, resp any) (bool, error) {
	rpcErr, err := conn.wire.readResponseValue(resp)
	if err != nil {
		_ = conn.Release()
		return false, err
	}
	if rpcErr != "" {
		return true, errors.New(rpcErr)
	}
	return true, nil
}
```

7. `sendRPC` (`:790`): `if err := conn.wire.writeRequest(rpcType, args); err != nil { _ = conn.Release(); return err }`
   followed by the existing `conn.w.Flush()`.
8. `InstallSnapshot` (`:506`): unchanged except that `sendRPC` now frames the header; the
   `io.Copy(conn.w, data)` + `Flush` + `decodeResponse` sequence stays, which is what keeps the
   snapshot body outside the frame.
9. Doc comments: `:72`/`:75` say "MsgPack encoded request" / "both are encoded using MsgPack" — update
   to state the new framing and point at `wire.go`.
10. `NetworkTransportConfig.MsgpackUseNewTimeFormat` (`:164`): keep the field, rewrite the doc
    comment as `// Deprecated: the transport no longer uses msgpack; time values travel as
    nanoseconds since the Unix epoch and this field is ignored.` Delete the private
    `msgpackUseNewTimeFormat` field (`:111`) and its assignment (`:236`).
11. `genericRPC` (`:480`) keeps its signature (`args`, `resp` are `any` now); no other logic change.

**Gate:**

```console
$ go build ./...
$ go vet ./internal/raft/
$ go test ./internal/raft/ -count=1 -timeout 600s -run 'TestNetworkTransport' -v
```

All transport tests (including the pipelining and `InstallSnapshot` tests) must pass.

### WP4 — `internal/raft/configuration.go`

1. `encodePeers`/`decodePeers`: replace `encodeMsgPack(encPeers)` / `decodeMsgPack(buf, &encPeers)`
   with a package-level
   `var encPeersBinco = values.NewSliceSerializer(values.ByteSlice, &values.SliceConfig[[]byte]{})`
   and `binco.Encode`/`binco.Decode` (decision D9). Keep the `panic` in `encodePeers` and the
   wrapped error in `decodePeers`.
2. `EncodeConfiguration`/`DecodeConfiguration`: use `ConfigurationBinco` with
   `binco.Encode`/`binco.Decode`; keep the `panic` behaviour and update the doc comments
   ("serializes a Configuration using binco"). `DecodeConfiguration` may now fail with the binco
   error wrapped: `panic(fmt.Errorf("failed to decode configuration: %w", err))`.
3. Keep the legacy-compatibility comments, but say plainly that bytes written by a msgpack build
   cannot be decoded and that the protocol version was bumped (D5).
4. Imports: `"github.com/malivvan/binco/pkg/values"` and
   `binco "github.com/malivvan/tempest/internal/binco"`.

**Gate:** `go test ./internal/raft/ -run 'TestConfiguration|TestRaft_Configuration|TestRaft_AddMembership|TestRaft_RemoveServer' -count=1` passes.

### WP5 — `internal/raft/util.go` and `util_test.go`

1. Delete `encodeMsgPack` and `decodeMsgPack` (and the now-unused `bytes` and `codec` imports if
   nothing else needs them — check with `go build`).
2. `util_test.go`: delete `TestMsgpackEncodeTimeDefaultFormat` (its subject no longer exists). Its
   replacement lives in `wire_test.go` (WP7): the zero/non-zero `AppendedAt` round-trip and a
   golden frame. Keep the rest of `util_test.go` untouched.
3. `raft_test.go:3122`: change `Peers: []byte("invalid msgpack")` to
   `Peers: []byte("invalid binco")` so the test data does not name a format the build cannot read;
   the assertion (`InstallSnapshot` rejects an undecodable legacy peers payload) must still hold.

**Gate:** `grep -rn 'msgpack\|MsgPack\|msgpack' internal/raft/*.go` returns nothing.

### WP6 — `internal/raft/testing.go` (mock FSM and snapshot)

The mock FSM's snapshot format is test-only; keep it simple and binco:

```go
var mockLogsBinco = values.NewSliceSerializer(values.ByteSlice, &values.SliceConfig[[]byte]{})
```

* `MockSnapshot.Persist`: `bs, err := binco.Encode(mockLogsBinco, m.logs[:m.maxIndex])`, then
  `sink.Write(bs)`, then `sink.Close()` (cancel on error), mirroring today's ordering.
* `MockFSM.Restore`: `bs, err := io.ReadAll(inp)`, then
  `m.logs, err = binco.Decode(mockLogsBinco, bs)` and assign under the existing lock, keeping the
  `defer inp.Close()`.

**Gate:** `go test ./internal/raft/ -run 'TestRaft_Snapshot|TestRaft_SnapshotRestore|TestRaft_.*Mock' -count=1` passes.

### WP7 — New `internal/raft/wire_test.go`

Write the tests listed in section 7 (table rows 1–9). Use the payload-level helpers directly, so no
socket is needed. Include at least one golden-bytes test whose comment states that the bytes may only
change with a protocol version bump, and assert the generated `…SchemaFingerprint` constants are
non-empty (a cheap tripwire when a field is added without thinking).

**Gate:** `go test ./internal/raft/ -run 'TestWire' -count=1 -v` passes, including the
`-race` run in WP10.

### WP8 — `internal/raft/fuzzy_transport_test.go`

The fuzzy transport deliberately crosses an encode/decode boundary; keep that, but through the new
wire layer so it exercises the real format.

1. Remove `var codecHandle codec.MsgpackHandle` and the `codec` import.
2. In `sendRPC`, replace the encode + `switch req.(type)` + decode dance with:

```go
rpcType, payload, err := wireRPCType(req)      // helper: returns the rpcType of a *XxxRequest
if err != nil {
	return err
}
cmd, err := unmarshalRPCRequestPayload(rpcType, payload)
if err != nil {
	return err
}
rpc := RPC{RespChan: rc, Command: cmd}
```

   *(guidance: `wireRPCType` can be a tiny switch in `wire_test`-only code or an exported-in-package
   helper in `wire.go`; prefer a small unexported helper in the fuzzy file so production code gains
   no API.)* Then keep the existing hook handling, which needs the concrete types: type-assert
   `cmd` back into `*AppendEntriesRequest`/`*RequestVoteRequest`/etc. for the
   `PreRPC`/`PreRequestVote`/`PreAppendEntries` hooks.
3. Replace the response round-trip with
   `payload, present, err := marshalRPCResponseValue(result.Response)` followed by
   `unmarshalRPCResponseValue(payload, resp)` (skip when `!present`).

**Gate:** `FUZZ_TESTS=yes go test ./internal/raft/ -run 'TestTransportRequestPreVote|TestRaft_NoIssueSanity' -count=1` passes.

### WP9 — Documentation, protocol bump, CI

1. `config.go`: `ProtocolVersionMax = 4` (it is `int`, so `= 4` stays valid), and extend the
   version-history comment block (`:13`–`:40`) with a row for 4:
   "4 — the RPC wire format and the configuration payload are encoded with binco serializers
   (length-prefixed frames); a version 3 peer cannot interoperate and a raft store written by a
   version 3 build cannot be replayed."
   Then `grep -rn 'ProtocolVersionMax\|ProtocolVersion:' internal/raft cluster --include='*.go'` and
   update every doc/assertion that hardcodes the old maximum.
2. `internal/raft/README.md`: add a `### Wire format` subsection under `## Protocol` (after
   `### Protocol Description`) with the frame diagram, the directed type list, the
   `maxRPCFrameBytes` bound, the zero-`AppendedAt` rule, the "changed bytes ⇒ protocol bump" rule,
   and the generation command including the `TMPDIR` note. Add one paragraph under
   `## Developer documentation` explaining that `binco.gen.go` is generated from the directives and
   how to regenerate/check it.
3. `internal/raft/CHANGELOG.md`: add an entry under the top heading:
   "The network transport and the configuration payload no longer use `go-msgpack`; they are
   generated binco serializers with explicit length framing. The protocol version is now 4 and the
   `MsgpackUseNewTimeFormat` knob is deprecated and ignored."
4. `cluster/README.md`: extend the raft store paragraph — a `raft.db` written by a build older than
   this change cannot be replayed (log entries carry configuration payloads in the old encoding);
   delete the file and let the node re-join or re-bootstrap.
5. `AGENTS.md`: in "Development workflow", extend the generated-serializers loop with the
   `internal/raft` special case:

```sh
# internal/raft is an internal package: the CLI's scratch generator must live
# inside the module for the internal import rule to allow it.
scratch="$(mktemp -d ./.binco-check.XXXXXX)"
TMPDIR="$PWD/$scratch" go run github.com/malivvan/binco/cmd@v1.1.0 -check ./internal/raft
rm -rf "$scratch"
```

   and add a sentence to the "Encoding and codecs" section: the raft wire types are directed in
   `internal/raft/commands.go`, `configuration.go` and `internal/raft/wire.go`.
6. `.github/workflows/ci.yml`, step "generated serializers are current": append the same
   `mktemp -d ./.binco-check.XXXXXX` + `TMPDIR=…` + `-check ./internal/raft` + `rm -rf` recipe
   (guard it so the directory is removed even on failure: `trap 'rm -rf "$scratch"' EXIT`).

**Gate:** `grep -rn 'msgpack\|MsgPack' --include='*.md' internal/raft/README.md AGENTS.md` returns
nothing that describes the current behaviour (CHANGELOG history is allowed to mention msgpack).

### WP10 — Drop the dependency and verify

1. `go mod tidy` (this removes `github.com/hashicorp/go-msgpack/v2` from `go.mod` and `go.sum`).
   Then `go mod tidy -diff` must be empty.
2. `grep -rn 'go-msgpack' . --include='*.go' --include='go.mod' --include='go.sum'` → nothing.
3. `go run github.com/malivvan/binco/cmd@v1.1.0 -scan ./internal/raft` → MessagePack section with
   0 imports.
4. Run the full matrix in section 8.

---

## 7. Test plan

| # | Test (new/changed) | Assertion |
|---|--------------------|-----------|
| 1 | `TestWireRequestRoundTrip` | every request type (`AppendEntries`, `RequestVote`, `RequestPreVote`, `InstallSnapshot`, `TimeoutNow`) survives marshal→unmarshal with all fields equal, including a `nil` `Entries`, an empty `Entries`, and 1..3 entries |
| 2 | `TestWireResponseRoundTrip` | the five response types round-trip; `nil` `resp.Response` produces `Present == false` and leaves `out` untouched |
| 3 | `TestWireAppendedAtZero` | `Log{AppendedAt: time.Time{}}` decodes with `AppendedAt.IsZero()` |
| 4 | `TestWireAppendedAtNanos` | a non-zero `AppendedAt` round-trips to the exact nanosecond and is UTC |
| 5 | `TestWireNilAndEmptySlices` | `Data`/`Extensions`/`ID`/`Addr`/`Peers` distinguish `nil` from `[]byte{}` after decode (document whichever the codecs guarantee; if they normalise, assert the normalisation and state it in the doc comment) |
| 6 | `TestWireFrameTooLarge` | a header claiming `maxRPCFrameBytes+1` returns `errRPCFrameTooLarge` and allocates nothing (`readFrame` on a `bytes.Reader`) |
| 7 | `TestWireTruncatedFrame` | a short header and a short payload both return an `io` error and never panic |
| 8 | `TestWireTypeMismatch` | `marshalRPCRequestPayload(rpcAppendEntries, &TimeoutNowRequest{})` returns `errRPCTypeMismatch`; an unknown byte in `unmarshalRPCRequestPayload` returns `errRPCUnknownType` |
| 9 | `TestWireRejectsLegacyMsgpack` | feeding msgpack bytes (`0x82 0xa4 'T' 'e' 'r' 'm' …`) into `unmarshalRPCRequestPayload(rpcAppendEntries, …)` returns an error (fail closed, D5) |
| 10 | `TestWireFrameGolden` | golden bytes for one fixed `AppendEntriesRequest`; comment: changing them requires a protocol bump |
| 11 | `TestConfigurationEncodingStable` (in `configuration_test.go`) | golden bytes for `EncodeConfiguration` plus `DecodeConfiguration(EncodeConfiguration(c)) == c`; same protocol-bump comment |
| 12 | `TestConfiguration_encodeDecodePeers` (existing) | still passes unchanged (round-trip through the new `encPeersBinco`) |
| 13 | `TestNetworkTransport_*` (existing, ~30 tests) | unchanged, must stay green: framing over real sockets, pipelining, `InstallSnapshot` body streaming, error strings, timeouts |
| 14 | `TestRaft_*` snapshot/restore tests | cover `MockFSM`/`MockSnapshot` with the new `[][]byte` codec |
| 15 | `TestTransportRequestPreVote`, `TestRaft_NoIssueSanity`, `TestRaft_AddMembership`, `TestRaft_FuzzyRemoveLeader`, `TestRaft_RemovePartitionedNode` | the fuzzy scenarios exercise the simulated transport boundary; run them with `FUZZ_TESTS=yes` |
| 16 | Optional `BenchmarkWireAppendEntries` | reports bytes/op for the frame; useful number for the commit message (`-bench BenchmarkWire -benchmem`) |

Keep every new test in `wire_test.go` except rows 11–12 (`configuration_test.go`).

---

## 8. Verification matrix (definition of done)

Run all of these from the repository root; every one must pass.

```sh
# formatting, vet, build
test -z "$(gofmt -l .)"
go vet ./...
go build ./...

# module hygiene
go mod tidy -diff

# generated serializers are current (both halves of the CI recipe)
for pkg in ./store/series ./store/vector ./store/search ./store/graphs \
           ./store/fstree ./store/system ./cluster; do
  go run github.com/malivvan/binco/cmd@v1.1.0 -check "$pkg"
done
scratch="$(mktemp -d ./.binco-check.XXXXXX)"
TMPDIR="$PWD/$scratch" go run github.com/malivvan/binco/cmd@v1.1.0 -check ./internal/raft
rm -rf "$scratch"

# no trace of msgpack
! grep -rn 'go-msgpack\|msgpack\|Msgpack' --include='*.go' --include='go.mod' --include='go.sum' .
go run github.com/malivvan/binco/cmd@v1.1.0 -scan ./internal/raft   # MessagePack: 0 imports

# tests
go test ./internal/raft/ -count=1 -timeout 900s
go test ./... -count=1 -timeout 900s
CGO_ENABLED=0 go test ./internal/raft/ -count=1 -timeout 900s

# race (the transport is concurrent code; this is not optional)
CGO_ENABLED=1 go test -race ./internal/raft/ -count=1 -timeout 900s

# 32-bit vet + tests (frame length arithmetic must be 32-bit safe)
CGO_ENABLED=0 GOARCH=386 go vet ./...
CGO_ENABLED=0 GOARCH=386 go test ./internal/raft/ -count=1 -timeout 900s

# fuzzy scenarios behind the simulated transport boundary (subset; full `make fuzz` is 20m)
FUZZ_TESTS=yes go test ./internal/raft/ -count=1 -timeout 1200s \
  -run 'TestTransportRequestPreVote|TestRaft_NoIssueSanity|TestRaft_AddMembership|TestRaft_FuzzyRemoveLeader|TestRaft_RemovePartitionedNode|TestRaft_SlowSendVote'

# cluster still builds and replicates over the new wire format
go test ./cluster/ -count=1 -timeout 600s
```

Acceptance checklist:

- [ ] `buildRPCFrame…`/`wireCodec` framing documented at the top of `wire.go` (order of type byte vs
      frame, size limit, reuse rule).
- [ ] `binco.gen.go` is committed, gofmt-clean, and `-check` is clean.
- [ ] No hand-written codec for a struct: only the framing, the typed dispatch and the zero-time
      helper are hand-written.
- [ ] `Log` and `AppendEntriesRequest` carry no `// binco:` directive; `wireLogEntry` does.
- [ ] `ProtocolVersionMax == 4`, with the comment row and the CHANGELOG entry.
- [ ] `MsgpackUseNewTimeFormat` still compiles for existing callers, documented as deprecated and
      ignored.
- [ ] `go.mod`/`go.sum` no longer mention go-msgpack; `-scan` reports 0 MessagePack imports.
- [ ] Every new exported identifier has a doc comment; new files carry the repository's copyright
      header (`// Copyright IBM Corp. 2013, 2025` + `// SPDX-License-Identifier: MPL-2.0`).
- [ ] CI's "generated serializers are current" step covers `./internal/raft`.
- [ ] AGENTS.md and the raft README describe the new format and the regeneration command.

---

## 9. Risks and mitigations

| Risk | Impact | Mitigation |
|------|--------|-----------|
| Mixed-version cluster (old build ↔ new build) | Peers cannot talk; each side logs a decode error | D5: bump the protocol version, document it, and fail closed (test 9). Deploy by stopping the cluster, upgrading every node, re-creating the raft store if it holds old configuration entries. |
| Old `raft.db` cannot be replayed | A node cannot restart against its old log | Already the documented stance for `cluster/raftstore.go`; WP9 adds the note to `cluster/README.md`. Recovery: delete `raft.db`, re-join/ re-bootstrap. |
| `time.Time{}` corruption | `AppendedAt` silently becomes a 1754 instant | D3: `wireLogEntry.AppendedAtNanos` with a 0 sentinel; tests 3–4. |
| Nil vs empty slices | `len()==0` checks keep working, but `reflect.DeepEqual` comparisons in tests could differ | Test 5 pins the behaviour; if a codec normalises, document it where `wireLogEntry` is declared. |
| Frame desynchronisation (bad length) | Follower blocks or allocates wildly | `maxRPCFrameBytes` before allocation (D7), `io.ReadFull` for exactness, `binco.DecodeExact` for trailing bytes; tests 6–7. |
| Pipelining regression | Requests/responses misalign under load | One frame per message and per-response frame ordering are preserved; the existing pipeline tests plus `TestRaft_NoIssueSanity` cover it; the `-race` run is mandatory. |
| 32-bit arithmetic | Negative/overflowing frame length on 386/arm | Compare the `uint32` before converting to `int` (WP2), and run the `GOARCH=386` vet+test from section 8. |
| Generator drift | `binco.gen.go` silently stale after a field change | CI `-check` for `./internal/raft` (WP9) + the golden/`SchemaFingerprint` tests (WP7). |
| `internal/raft` package path vs the CLI | Generation fails with "use of internal package … not allowed" | WP1.2/CI use a module-internal `TMPDIR`; the error is documented in WP9's README note. |
| Snapshot body accidentally framed | Memory blowup or protocol mismatch | The body stays outside the frame (WP3.8); `TestNetworkTransport_InstallSnapshot*` and the fuzzy partition/leadership scenarios must pass. |

---

## 10. Rollback

* Before merging: `git restore .` (the migration is a normal forward-only change).
* After merging: `git revert <commit>` restores msgpack. A raft store written by the new build will
  then be unreadable (mirror image of the forward break), so a revert also requires deleting
  `raft.db` on every replica — state this in the revert commit message.
* No user data outside the raft store is touched: log *entries'* `Data` payloads written by the
  application are opaque to raft, and the store packages, ledgers and snapshots are unaffected.

---

## 11. Commit layout (suggested)

One logical change per commit, each green on its own:

1. `feat(raft): generate binco serializers for the RPC and configuration types`
   — directives (WP1.1), `wire.go` types + framing + dispatch (WP2), `binco.gen.go`.
2. `refactor(raft): replace go-msgpack with binco in the network transport and mocks`
   — `net_transport.go` (WP3), `configuration.go` (WP4), `util.go` (WP5), `testing.go` (WP6),
   `fuzzy_transport_test.go` (WP8), `wire_test.go` + updated tests (WP7).
3. `docs(raft): document the binco wire format and bump the protocol version`
   — `config.go` (D5), README, CHANGELOG, `cluster/README.md`, `AGENTS.md`, CI (WP9).
4. `build: drop the go-msgpack dependency` — `go.mod`, `go.sum` (WP10).

If the executor prefers a single commit, use the subject
`refactor(raft): replace go-msgpack with generated binco serializers` and put the four bodies above
in one message; the verification matrix must still pass per commit if the commits are split.

---

## 12. Follow-ups (out of scope, worth recording in the commit message)

* `internal/binco` still carries a stale `//binco:interface` directive that `binco@v1.1.0` rejects
  (`unknown type flag "interface"`); its `Any` union is hand-written on purpose. Do not run the CLI
  over `./internal/binco` until that directive is cleaned up — out of scope here.
* A `stream`-mode variant of the wire codecs could drop the length prefix and the copy; measure with
  the optional benchmark before considering it (it would need a separate package, because stream
  mode is package-wide).
* `ProtocolVersion` version 1's legacy peers payload (`encodePeers`) has no live producer left in a
  modern cluster; a future change could delete that path together with the next protocol bump.

---

## Appendix A — Directive text to paste

`internal/raft/config.go`

```go
// binco:
type ProtocolVersion int
```

`internal/raft/log.go`

```go
// binco:
type LogType uint8
```

`internal/raft/config.go` — above `type SnapshotVersion int`:

```go
// binco:
type SnapshotVersion int
```

`internal/raft/commands.go` — above each of `RPCHeader`, `AppendEntriesResponse`,
`RequestVoteRequest`, `RequestVoteResponse`, `RequestPreVoteRequest`, `RequestPreVoteResponse`,
`InstallSnapshotRequest`, `InstallSnapshotResponse`, `TimeoutNowRequest`, `TimeoutNowResponse`:

```go
// binco:
type <Name> struct {
```

`internal/raft/configuration.go` — above `ServerSuffrage`, `ServerID`, `ServerAddress`, `Server`,
`Configuration`:

```go
// binco:
type <Name> …
```

`internal/raft/wire.go` — above `wireLogEntry`, `wireAppendEntriesRequest`, `wireResponse`:
the `// binco:` line shown in section 5.2.

## Appendix B — Generation and checking commands

```sh
# generate (internal package: scratch dir inside the module)
mkdir -p .binco-tmp
TMPDIR=$PWD/.binco-tmp go run github.com/malivvan/binco/cmd@v1.1.0 ./internal/raft
rm -rf .binco-tmp

# dry run / validate without writing
mkdir -p .binco-tmp
TMPDIR=$PWD/.binco-tmp go run github.com/malivvan/binco/cmd@v1.1.0 -dry-run ./internal/raft
rm -rf .binco-tmp

# CI staleness gate
scratch="$(mktemp -d ./.binco-check.XXXXXX)"
TMPDIR="$PWD/$scratch" go run github.com/malivvan/binco/cmd@v1.1.0 -check ./internal/raft
rm -rf "$scratch"

# audit for remaining msgpack (must print MessagePack: 0 imports at the end)
go run github.com/malivvan/binco/cmd@v1.1.0 -scan ./internal/raft

# the same CLI, non-internal packages (unchanged from today)
go run github.com/malivvan/binco/cmd@v1.1.0 -check ./cluster
```

## Appendix C — Evidence for the generator behaviour in 1.4

Reproduce in a throw-away package inside the module (delete it afterwards):

```go
package shapes

import "time"

// binco:
type U8 uint8

// binco:
type Hdr struct {
	ProtocolVersion U8
	ID              []byte
}

// binco:
type Entry struct {
	Index uint64
	Type  U8
	Data  []byte
	At    time.Time //binco:time=nano
}

// binco:
type Req struct {
	Hdr
	Term    uint64
	Entries []*Entry
	Granted bool
}
```

Observed in the generated file:

* `func (s reqBinco) Marshal(v Req, bs []byte) { n = HdrBinco.Marshal(v.Hdr, bs); … }` — embedded
  structs nest.
* `values.NewPtrSerializer[Entry](EntryBinco)` wrapped by
  `values.NewSliceSerializer[*Entry](…)` — pointer slices work.
* `scalar.TimeUnixNano.Marshal(v.At, bs[n:])` — time needs a unit and is not zero-safe.
* `type U8 uint8` produced `U8Binco` **only** because it was directed.

## Appendix D — Grep checklist (run before declaring done)

```sh
grep -rn 'go-msgpack' . --include='*.go' --include='go.mod' --include='go.sum'   # empty
grep -rn 'codec\.\|MsgpackHandle\|TimeNotBuiltin' internal/raft --include='*.go'  # empty
grep -rn 'encodeMsgPack\|decodeMsgPack' internal/raft --include='*.go'            # empty
grep -rn 'msgpackUseNewTimeFormat' internal/raft --include='*.go'                 # empty
grep -rn 'MsgpackUseNewTimeFormat' internal/raft --include='*.go'                 # one field, Deprecated:
grep -c '// binco:' internal/raft/*.go                                            # the 5.1 + 5.2 set
grep -rn 'ProtocolVersionMax' internal/raft/config.go                             # == 4
```

---

## Progress log

Execution notes, deviations from the text above, and where the work stands.

### WP0 — done

`go build ./...`, `go test ./internal/raft/` and `go test ./cluster/` were green before any
edit. Correction to WP0/WP10: `binco -scan` does **not** recognise
`github.com/hashicorp/go-msgpack/v2/codec` (it only knows the `tinylib`/`vmihailenco`
MessagePack packages), so the scan reports JSON and `encoding/binary` only. `grep` stays the
authoritative msgpack check; the `-scan` line is informational, not a gate.

### WP1 — done

18 directives landed exactly as listed in 5.1 (no `wire.go` types yet at that point).
**Two deviations from the plan, both forced by the tool:**

1. *The generator registers types in file-name then declaration order.* `RPCHeader` (in
   `commands.go`) could not see `ProtocolVersion`/`SnapshotVersion` (in `config.go`), and the
   first generation attempt failed with
   `field ProtocolVersion of raft.RPCHeader: no serializer for type: raft.ProtocolVersion`.
   Rather than move declarations out of `config.go`/`configuration.go`/`log.go`, the message
   types moved to **`internal/raft/messages.go`**: `log.go` < `messages.go` < `wire.go`
   alphabetically, so every field type is registered before the type that uses it. Any future
   directed type must respect that ordering.
2. *The generator's program is a different package*, so it can only name **exported** types.
   The wire mirror types are therefore `WireLogEntry`, `WireAppendEntriesRequest` and
   `WireResponse` (5.2 shows them unexported). They are still internal to the package's
   implementation; the generated vars are `WireLogEntryBinco`, `WireAppendEntriesRequestBinco`
   and `WireResponseBinco`.

Generation itself works with a module-internal `TMPDIR` exactly as 1.3 describes, and
`-check` is clean: 21 serializers, `internal/raft/binco.gen.go`, gofmt-clean.

Because the generator compiles the package, `wire.go` cannot reference a serializer that does
not exist yet. The workaround used, and worth reusing for any future directed type:
write the types first, generate, then add the code that calls the generated serializers.

### WP2 — done

`internal/raft/wire.go` carries the framing (`wireCodec`, `readFrame`, `writeFrame`), the typed
payload dispatch, the zero-safe `AppendedAt` conversion and the three wire types. `go build`
and `gofmt` are clean and `binco -check ./internal/raft` reports the generated file up to date.
