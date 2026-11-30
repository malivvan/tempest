// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

package raft

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	binco "github.com/malivvan/tempest/internal/binco"
)

// This file is the RPC wire format. Everything that crosses a NetworkTransport
// connection is a length-prefixed frame around a binco payload, encoded by the
// serializers generated in binco.gen.go from the //binco: directives:
//
//	request  : [ rpcType: 1 byte ] [ payloadLen: 4 bytes big-endian ] [ payload ]
//	response : [ payloadLen: 4 bytes big-endian ] [ payload ]
//
// The request type byte comes first because handleCommand reads it before the
// payload, to label metrics and to pick a decoder. A response payload is a
// WireResponse envelope: the error text and an optional, already marshalled
// response value.
//
// An InstallSnapshot body is not part of the frame. The frame ends, the raw
// snapshot bytes follow, and the handler reads them through an io.LimitReader,
// which is why the header frame must be exactly the payload and nothing more.
//
// The layout is part of the protocol: changing a directed field, its order or
// its codec changes the bytes that go on the wire, so it needs a ProtocolVersion
// bump and a matching change here.

const (
	// rpcFrameLenBytes is the width of the length prefix of one frame.
	rpcFrameLenBytes = 4

	// maxRPCFrameBytes bounds one encoded RPC payload. A snapshot body is not
	// part of the frame, so a header that claims more than this is a
	// desynchronised or hostile peer rather than a large request.
	maxRPCFrameBytes = 512 << 20
)

var (
	// errRPCFrameTooLarge reports a frame length beyond maxRPCFrameBytes.
	errRPCFrameTooLarge = errors.New("raft: rpc frame too large")

	// errRPCUnknownType reports a request byte outside the rpc* constants.
	errRPCUnknownType = errors.New("raft: unknown rpc type")

	// errRPCTypeMismatch reports a payload that does not match its rpc type.
	errRPCTypeMismatch = errors.New("raft: rpc payload does not match its rpc type")
)

// One property of the format is worth stating up front: binco encodes a nil slice
// and an empty one identically, so a decoded message carries an empty, non-nil
// slice where the sender had nil. Every consumer compares lengths, so this is
// invisible to raft; tests that compare messages must ignore the difference.

// WireLogEntry is the on-the-wire form of a log entry. AppendedAt travels as
// nanoseconds since the Unix epoch with 0 standing for the zero time, because
// the generated time codec encodes an instant and cannot round-trip time.Time{}.
//
// binco:
type WireLogEntry struct {
	Index           uint64
	Term            uint64
	Type            LogType
	Data            []byte
	Extensions      []byte
	AppendedAtNanos int64
}

// WireAppendEntriesRequest is the on-the-wire form of AppendEntriesRequest. It
// mirrors the public type field for field, except that entries use the zero-safe
// WireLogEntry.
//
// binco:
type WireAppendEntriesRequest struct {
	RPCHeader
	Term              uint64
	Leader            []byte
	PrevLogEntry      uint64
	PrevLogTerm       uint64
	Entries           []WireLogEntry
	LeaderCommitIndex uint64
}

// WireResponse is the envelope of an RPC response: the error text and an
// optional response value already marshalled with its own serializer. Present is
// false when the response carries no value, which is how a nil RPCResponse
// response travels.
//
// binco:
type WireResponse struct {
	Error   string
	Present bool
	Payload []byte
}

// wireCodec reads and writes length-prefixed frames on one connection. It is not
// safe for concurrent use: a connection belongs to one reader and one writer.
type wireCodec struct {
	r   *bufio.Reader
	w   *bufio.Writer
	buf []byte // reusable frame buffer for the read path
}

// newWireCodec returns a codec that frames messages on the given reader and
// writer. The caller owns flushing the writer.
func newWireCodec(r *bufio.Reader, w *bufio.Writer) *wireCodec {
	return &wireCodec{r: r, w: w}
}

// readFrame reads one frame and returns its payload. The returned slice is only
// valid until the next read on this codec.
func (c *wireCodec) readFrame() ([]byte, error) {
	var hdr [rpcFrameLenBytes]byte
	if _, err := io.ReadFull(c.r, hdr[:]); err != nil {
		return nil, err
	}

	// Compare before narrowing: maxRPCFrameBytes fits a uint32 and an int32, so
	// the conversion below cannot overflow on a 32-bit host.
	n := binary.BigEndian.Uint32(hdr[:])
	if n > maxRPCFrameBytes {
		return nil, fmt.Errorf("%w: %d bytes", errRPCFrameTooLarge, n)
	}
	size := int(n)

	if cap(c.buf) < size {
		c.buf = make([]byte, size)
	}
	frame := c.buf[:size]
	if _, err := io.ReadFull(c.r, frame); err != nil {
		return nil, err
	}
	return frame, nil
}

// writeFrame writes payload with its length prefix. The caller flushes.
func (c *wireCodec) writeFrame(payload []byte) error {
	if len(payload) > maxRPCFrameBytes {
		return fmt.Errorf("%w: %d bytes", errRPCFrameTooLarge, len(payload))
	}

	var hdr [rpcFrameLenBytes]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	if _, err := c.w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := c.w.Write(payload)
	return err
}

// writeRequest writes the rpc type byte and the encoded request.
func (c *wireCodec) writeRequest(rpcType uint8, args any) error {
	payload, err := marshalRPCRequestPayload(rpcType, args)
	if err != nil {
		return err
	}

	// The type byte precedes the frame, matching handleCommand's read order.
	if err := c.w.WriteByte(rpcType); err != nil {
		return err
	}
	return c.writeFrame(payload)
}

// readRequestPayload reads the frame that follows the rpc type byte and decodes
// it into the request type that byte selects.
func (c *wireCodec) readRequestPayload(rpcType uint8) (any, error) {
	frame, err := c.readFrame()
	if err != nil {
		return nil, err
	}
	return unmarshalRPCRequestPayload(rpcType, frame)
}

// writeResponse writes a response frame, error text first.
func (c *wireCodec) writeResponse(resp RPCResponse) error {
	payload, present, err := marshalRPCResponseValue(resp.Response)
	if err != nil {
		return err
	}

	env := WireResponse{Present: present, Payload: payload}
	if resp.Error != nil {
		env.Error = resp.Error.Error()
	}
	frame, err := binco.Encode(WireResponseByteCodec, env)
	if err != nil {
		return err
	}
	return c.writeFrame(frame)
}

// readResponseValue reads a response frame and decodes its value into out. It
// returns the error text the peer sent, which the caller turns into an error.
func (c *wireCodec) readResponseValue(out any) (string, error) {
	frame, err := c.readFrame()
	if err != nil {
		return "", err
	}
	env, err := binco.Decode(WireResponseByteCodec, frame)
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

// marshalRPCRequestPayload encodes args for the given rpc type. It is the client
// side of the request frame, and it rejects a type/payload mismatch instead of
// letting a peer fail to decode.
func marshalRPCRequestPayload(rpcType uint8, args any) ([]byte, error) {
	switch req := args.(type) {
	case *AppendEntriesRequest:
		if rpcType != rpcAppendEntries {
			return nil, fmt.Errorf("%w: %T sent as rpc type %d", errRPCTypeMismatch, args, rpcType)
		}
		w := toWireAppendEntriesRequest(req)
		return binco.Encode(WireAppendEntriesRequestByteCodec, w)
	case *RequestVoteRequest:
		if rpcType != rpcRequestVote {
			return nil, fmt.Errorf("%w: %T sent as rpc type %d", errRPCTypeMismatch, args, rpcType)
		}
		return binco.Encode(RequestVoteRequestByteCodec, *req)
	case *RequestPreVoteRequest:
		if rpcType != rpcRequestPreVote {
			return nil, fmt.Errorf("%w: %T sent as rpc type %d", errRPCTypeMismatch, args, rpcType)
		}
		return binco.Encode(RequestPreVoteRequestByteCodec, *req)
	case *InstallSnapshotRequest:
		if rpcType != rpcInstallSnapshot {
			return nil, fmt.Errorf("%w: %T sent as rpc type %d", errRPCTypeMismatch, args, rpcType)
		}
		return binco.Encode(InstallSnapshotRequestByteCodec, *req)
	case *TimeoutNowRequest:
		if rpcType != rpcTimeoutNow {
			return nil, fmt.Errorf("%w: %T sent as rpc type %d", errRPCTypeMismatch, args, rpcType)
		}
		return binco.Encode(TimeoutNowRequestByteCodec, *req)
	default:
		return nil, fmt.Errorf("%w: %T", errRPCTypeMismatch, args)
	}
}

// unmarshalRPCRequestPayload decodes a request frame into the concrete request
// type that rpcType selects.
func unmarshalRPCRequestPayload(rpcType uint8, payload []byte) (any, error) {
	switch rpcType {
	case rpcAppendEntries:
		w, err := binco.Decode(WireAppendEntriesRequestByteCodec, payload)
		if err != nil {
			return nil, err
		}
		return fromWireAppendEntriesRequest(&w), nil
	case rpcRequestVote:
		req, err := binco.Decode(RequestVoteRequestByteCodec, payload)
		if err != nil {
			return nil, err
		}
		return &req, nil
	case rpcRequestPreVote:
		req, err := binco.Decode(RequestPreVoteRequestByteCodec, payload)
		if err != nil {
			return nil, err
		}
		return &req, nil
	case rpcInstallSnapshot:
		req, err := binco.Decode(InstallSnapshotRequestByteCodec, payload)
		if err != nil {
			return nil, err
		}
		return &req, nil
	case rpcTimeoutNow:
		req, err := binco.Decode(TimeoutNowRequestByteCodec, payload)
		if err != nil {
			return nil, err
		}
		return &req, nil
	default:
		return nil, fmt.Errorf("%w: %d", errRPCUnknownType, rpcType)
	}
}

// marshalRPCResponseValue encodes a response value. present is false when resp is
// nil, which is how a response without a value travels. Both a response value and
// a pointer to one are accepted, because a handler may pass either to RPC.Respond.
func marshalRPCResponseValue(resp any) (payload []byte, present bool, err error) {
	switch r := resp.(type) {
	case nil:
		return nil, false, nil
	case AppendEntriesResponse:
		payload, err = binco.Encode(AppendEntriesResponseByteCodec, r)
	case *AppendEntriesResponse:
		if r == nil {
			return nil, false, nil
		}
		payload, err = binco.Encode(AppendEntriesResponseByteCodec, *r)
	case RequestVoteResponse:
		payload, err = binco.Encode(RequestVoteResponseByteCodec, r)
	case *RequestVoteResponse:
		if r == nil {
			return nil, false, nil
		}
		payload, err = binco.Encode(RequestVoteResponseByteCodec, *r)
	case RequestPreVoteResponse:
		payload, err = binco.Encode(RequestPreVoteResponseByteCodec, r)
	case *RequestPreVoteResponse:
		if r == nil {
			return nil, false, nil
		}
		payload, err = binco.Encode(RequestPreVoteResponseByteCodec, *r)
	case InstallSnapshotResponse:
		payload, err = binco.Encode(InstallSnapshotResponseByteCodec, r)
	case *InstallSnapshotResponse:
		if r == nil {
			return nil, false, nil
		}
		payload, err = binco.Encode(InstallSnapshotResponseByteCodec, *r)
	case TimeoutNowResponse:
		payload, err = binco.Encode(TimeoutNowResponseByteCodec, r)
	case *TimeoutNowResponse:
		if r == nil {
			return nil, false, nil
		}
		payload, err = binco.Encode(TimeoutNowResponseByteCodec, *r)
	default:
		return nil, false, fmt.Errorf("%w: response %T", errRPCTypeMismatch, resp)
	}
	if err != nil {
		return nil, false, err
	}
	return payload, true, nil
}

// unmarshalRPCResponseValue decodes a response payload into out, which must be a
// pointer to one of the response types.
func unmarshalRPCResponseValue(payload []byte, out any) error {
	switch resp := out.(type) {
	case *AppendEntriesResponse:
		v, err := binco.Decode(AppendEntriesResponseByteCodec, payload)
		if err != nil {
			return err
		}
		*resp = v
	case *RequestVoteResponse:
		v, err := binco.Decode(RequestVoteResponseByteCodec, payload)
		if err != nil {
			return err
		}
		*resp = v
	case *RequestPreVoteResponse:
		v, err := binco.Decode(RequestPreVoteResponseByteCodec, payload)
		if err != nil {
			return err
		}
		*resp = v
	case *InstallSnapshotResponse:
		v, err := binco.Decode(InstallSnapshotResponseByteCodec, payload)
		if err != nil {
			return err
		}
		*resp = v
	case *TimeoutNowResponse:
		v, err := binco.Decode(TimeoutNowResponseByteCodec, payload)
		if err != nil {
			return err
		}
		*resp = v
	default:
		return fmt.Errorf("%w: response %T", errRPCTypeMismatch, out)
	}
	return nil
}

// toWireAppendEntriesRequest converts a request into its on-the-wire form.
func toWireAppendEntriesRequest(req *AppendEntriesRequest) WireAppendEntriesRequest {
	return WireAppendEntriesRequest{
		RPCHeader:         req.RPCHeader,
		Term:              req.Term,
		Leader:            req.Leader,
		PrevLogEntry:      req.PrevLogEntry,
		PrevLogTerm:       req.PrevLogTerm,
		Entries:           toWireLogEntries(req.Entries),
		LeaderCommitIndex: req.LeaderCommitIndex,
	}
}

// fromWireAppendEntriesRequest converts the on-the-wire form back into a request.
func fromWireAppendEntriesRequest(w *WireAppendEntriesRequest) *AppendEntriesRequest {
	return &AppendEntriesRequest{
		RPCHeader:         w.RPCHeader,
		Term:              w.Term,
		Leader:            w.Leader,
		PrevLogEntry:      w.PrevLogEntry,
		PrevLogTerm:       w.PrevLogTerm,
		Entries:           fromWireLogEntries(w.Entries),
		LeaderCommitIndex: w.LeaderCommitIndex,
	}
}

// toWireLogEntries converts log entries for the wire, preserving nil.
func toWireLogEntries(logs []*Log) []WireLogEntry {
	if logs == nil {
		return nil
	}
	entries := make([]WireLogEntry, len(logs))
	for i, l := range logs {
		entries[i] = WireLogEntry{
			Index:           l.Index,
			Term:            l.Term,
			Type:            l.Type,
			Data:            l.Data,
			Extensions:      l.Extensions,
			AppendedAtNanos: appendedAtNanos(l.AppendedAt),
		}
	}
	return entries
}

// fromWireLogEntries converts wire entries back into log entries, preserving nil.
func fromWireLogEntries(entries []WireLogEntry) []*Log {
	if entries == nil {
		return nil
	}
	logs := make([]*Log, len(entries))
	for i, e := range entries {
		logs[i] = &Log{
			Index:      e.Index,
			Term:       e.Term,
			Type:       e.Type,
			Data:       e.Data,
			Extensions: e.Extensions,
			AppendedAt: appendedAt(e.AppendedAtNanos),
		}
	}
	return logs
}

// appendedAtNanos reports t in Unix nanoseconds, and 0 for the zero time, which
// the generated time codec cannot represent.
func appendedAtNanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// appendedAt rebuilds a log entry's time, mapping the 0 sentinel back to the
// zero value.
func appendedAt(nanos int64) time.Time {
	if nanos == 0 {
		return time.Time{}
	}
	return time.Unix(0, nanos).UTC()
}
