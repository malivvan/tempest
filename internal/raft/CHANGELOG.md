# Changelog

The raft port tracks the hashicorp/raft API this module vendors, but its
release history is not this project's. Only changes tempest makes to the port
are recorded here, newest first.

## Unreleased

### Changes

* The RPC wire format and the configuration payload no longer use
  `hashicorp/go-msgpack`; they are binco serializers generated from `//binco:`
  directives, framed with an explicit length prefix (see "Wire format" in
  README.md). The protocol version is 4, and it is the only one this build
  speaks: a peer on the old msgpack format cannot interoperate, and a log store
  written by an earlier build carries configuration entries in an encoding this
  build does not decode.
* `NetworkTransportConfig.MsgpackUseNewTimeFormat` is gone with the format it
  selected. A configuration that still sets it does not compile.

### Improvements

* The RPC types carry schema hashes (`AppendEntriesResponseHash`, …) that the
  wire tests assert against, so a field rename that leaves the bytes unchanged
  still shows up as a difference.
