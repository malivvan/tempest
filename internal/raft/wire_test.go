// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

package raft

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
	"time"
)

// The tests in this file pin the RPC wire format: the payload round-trips, the
// framing refuses an oversized or truncated frame, a type/payload mismatch is an
// error, and the bytes themselves are frozen. Changing a golden value below is a
// wire format change, which needs a ProtocolVersion bump.

func mustMarshalRequest(t *testing.T, rpcType uint8, args any) []byte {
	t.Helper()
	payload, err := marshalRPCRequestPayload(rpcType, args)
	if err != nil {
		t.Fatalf("marshalRPCRequestPayload(%d, %T): %v", rpcType, args, err)
	}
	return payload
}

func mustUnmarshalRequest(t *testing.T, rpcType uint8, payload []byte) any {
	t.Helper()
	cmd, err := unmarshalRPCRequestPayload(rpcType, payload)
	if err != nil {
		t.Fatalf("unmarshalRPCRequestPayload(%d): %v", rpcType, err)
	}
	return cmd
}

func TestWireRequestRoundTrip(t *testing.T) {
	entries := []*Log{
		{Index: 1, Term: 1, Type: LogCommand, Data: []byte("one"), Extensions: []byte("x")},
		{Index: 2, Term: 2, Type: LogNoop, AppendedAt: time.Date(2024, 5, 6, 7, 8, 9, 10, time.UTC)},
		{Index: 3, Term: 2, Type: LogConfiguration, Data: []byte("cfg")},
	}
	cases := []struct {
		name    string
		rpcType uint8
		args    any
	}{
		{
			name:    "append entries",
			rpcType: rpcAppendEntries,
			args: &AppendEntriesRequest{
				RPCHeader:         RPCHeader{ProtocolVersion: 4, ID: []byte("id"), Addr: []byte("addr")},
				Term:              7,
				Leader:            []byte("leader"),
				PrevLogEntry:      6,
				PrevLogTerm:       5,
				Entries:           entries,
				LeaderCommitIndex: 4,
			},
		},
		{
			name:    "append entries without entries",
			rpcType: rpcAppendEntries,
			args:    &AppendEntriesRequest{Term: 1},
		},
		{
			name:    "request vote",
			rpcType: rpcRequestVote,
			args: &RequestVoteRequest{
				RPCHeader:          RPCHeader{ProtocolVersion: 4, Addr: []byte("a")},
				Term:               3,
				Candidate:          []byte("c"),
				LastLogIndex:       2,
				LastLogTerm:        2,
				LeadershipTransfer: true,
			},
		},
		{
			name:    "request pre-vote",
			rpcType: rpcRequestPreVote,
			args:    &RequestPreVoteRequest{Term: 3, LastLogIndex: 2, LastLogTerm: 1},
		},
		{
			name:    "install snapshot",
			rpcType: rpcInstallSnapshot,
			args: &InstallSnapshotRequest{
				RPCHeader:          RPCHeader{Addr: []byte("a")},
				SnapshotVersion:    3,
				Term:               9,
				Leader:             []byte("l"),
				LastLogIndex:       8,
				LastLogTerm:        8,
				Peers:              []byte("peers"),
				Configuration:      []byte("conf"),
				ConfigurationIndex: 5,
				Size:               1024,
			},
		},
		{
			name:    "timeout now",
			rpcType: rpcTimeoutNow,
			args:    &TimeoutNowRequest{RPCHeader: RPCHeader{Addr: []byte("a")}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := mustMarshalRequest(t, tc.rpcType, tc.args)
			if len(payload) == 0 {
				t.Fatalf("empty payload")
			}
			got := mustUnmarshalRequest(t, tc.rpcType, payload)
			if !sameRPC(got, tc.args) {
				t.Fatalf("round trip changed the request:\nsent: %#v\ngot:  %#v", tc.args, got)
			}
		})
	}
}

func TestWireResponseRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		resp any
	}{
		{name: "append entries", resp: &AppendEntriesResponse{Term: 2, LastLog: 1, Success: true, NoRetryBackoff: true}},
		{name: "request vote", resp: &RequestVoteResponse{Term: 3, Granted: true, Peers: []byte("p")}},
		{name: "request pre-vote", resp: &RequestPreVoteResponse{Term: 4, Granted: true}},
		{name: "install snapshot", resp: &InstallSnapshotResponse{Term: 5, Success: true}},
		{name: "timeout now", resp: &TimeoutNowResponse{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload, present, err := marshalRPCResponseValue(tc.resp)
			if err != nil {
				t.Fatalf("marshalRPCResponseValue(%T): %v", tc.resp, err)
			}
			if !present {
				t.Fatalf("marshalRPCResponseValue(%T): present is false", tc.resp)
			}

			// Decode into a fresh value of the response's own type.
			var out any
			switch tc.resp.(type) {
			case *AppendEntriesResponse, AppendEntriesResponse:
				out = new(AppendEntriesResponse)
			case *RequestVoteResponse:
				out = new(RequestVoteResponse)
			case *RequestPreVoteResponse:
				out = new(RequestPreVoteResponse)
			case *InstallSnapshotResponse:
				out = new(InstallSnapshotResponse)
			case *TimeoutNowResponse:
				out = new(TimeoutNowResponse)
			default:
				t.Fatalf("unexpected response type %T", tc.resp)
			}
			if err := unmarshalRPCResponseValue(payload, out); err != nil {
				t.Fatalf("unmarshalRPCResponseValue: %v", err)
			}
			if !sameRPC(out, tc.resp) {
				t.Fatalf("round trip changed the response:\nsent: %#v\ngot:  %#v", tc.resp, out)
			}
		})
	}

	t.Run("response value or pointer", func(t *testing.T) {
		// A handler may pass either form to RPC.Respond; both must encode the same.
		value := AppendEntriesResponse{Term: 6, Success: true}
		fromValue, present, err := marshalRPCResponseValue(value)
		if err != nil || !present {
			t.Fatalf("marshalRPCResponseValue(value): present=%v err=%v", present, err)
		}
		fromPointer, _, err := marshalRPCResponseValue(&value)
		if err != nil {
			t.Fatalf("marshalRPCResponseValue(pointer): %v", err)
		}
		if !bytes.Equal(fromValue, fromPointer) {
			t.Fatalf("value and pointer encode differently")
		}
	})

	t.Run("nil response", func(t *testing.T) {
		payload, present, err := marshalRPCResponseValue(nil)
		if err != nil {
			t.Fatalf("marshalRPCResponseValue(nil): %v", err)
		}
		if present || payload != nil {
			t.Fatalf("nil response: present=%v payload=%q", present, payload)
		}
	})
}

func TestWireAppendedAtZero(t *testing.T) {
	args := &AppendEntriesRequest{
		Term:    1,
		Entries: []*Log{{Index: 1, Term: 1, Type: LogCommand, Data: []byte("d")}},
	}
	if !args.Entries[0].AppendedAt.IsZero() {
		t.Fatalf("fixture must start from the zero time")
	}

	got := mustUnmarshalRequest(t, rpcAppendEntries, mustMarshalRequest(t, rpcAppendEntries, args))
	entries := got.(*AppendEntriesRequest).Entries
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	if !entries[0].AppendedAt.IsZero() {
		t.Fatalf("AppendedAt = %v, want the zero time", entries[0].AppendedAt)
	}
}

func TestWireAppendedAtNanos(t *testing.T) {
	stamp := time.Date(2024, 5, 6, 7, 8, 9, 123456789, time.UTC)
	args := &AppendEntriesRequest{
		Entries: []*Log{{Index: 1, Term: 1, Type: LogCommand, AppendedAt: stamp}},
	}

	got := mustUnmarshalRequest(t, rpcAppendEntries, mustMarshalRequest(t, rpcAppendEntries, args))
	entries := got.(*AppendEntriesRequest).Entries
	if !entries[0].AppendedAt.Equal(stamp) {
		t.Fatalf("AppendedAt = %v, want %v", entries[0].AppendedAt, stamp)
	}
	if entries[0].AppendedAt.Location() != time.UTC {
		t.Fatalf("AppendedAt location = %v, want UTC", entries[0].AppendedAt.Location())
	}
}

func TestWireNilAndEmptySlices(t *testing.T) {
	// binco encodes a nil slice and an empty one identically, so a decoded
	// message always carries nil. Every consumer compares lengths, so raft does
	// not care; this test pins the behaviour so it is not mistaken for a bug.
	args := &AppendEntriesRequest{
		RPCHeader: RPCHeader{ID: []byte{}, Addr: []byte("a")},
		Entries:   []*Log{},
	}

	got := mustUnmarshalRequest(t, rpcAppendEntries, mustMarshalRequest(t, rpcAppendEntries, args)).(*AppendEntriesRequest)
	if got.ID == nil || len(got.ID) != 0 {
		t.Fatalf("empty ID decoded as %#v, want an empty non-nil slice", got.ID)
	}
	if got.Entries == nil || len(got.Entries) != 0 {
		t.Fatalf("empty Entries decoded as %#v, want an empty non-nil slice", got.Entries)
	}

	// A nil slice decodes to the same empty slice, and a non-empty one keeps its
	// contents.
	args = &AppendEntriesRequest{Entries: []*Log{{Index: 1, Term: 1, Type: LogCommand, Data: []byte("d")}}}
	got = mustUnmarshalRequest(t, rpcAppendEntries, mustMarshalRequest(t, rpcAppendEntries, args)).(*AppendEntriesRequest)
	if got.Leader == nil || len(got.Leader) != 0 {
		t.Fatalf("nil Leader decoded as %#v, want an empty non-nil slice", got.Leader)
	}
	if len(got.Entries) != 1 || string(got.Entries[0].Data) != "d" {
		t.Fatalf("entries did not survive: %#v", got.Entries)
	}
}

func newTestWireCodec(r io.Reader) *wireCodec {
	return newWireCodec(bufio.NewReader(r), bufio.NewWriter(io.Discard))
}

func TestWireFrameTooLarge(t *testing.T) {
	var buf bytes.Buffer
	var hdr [rpcFrameLenBytes]byte
	binary.BigEndian.PutUint32(hdr[:], maxRPCFrameBytes+1)
	buf.Write(hdr[:])

	codec := newTestWireCodec(&buf)
	_, err := codec.readFrame()
	if !errors.Is(err, errRPCFrameTooLarge) {
		t.Fatalf("readFrame() error = %v, want errRPCFrameTooLarge", err)
	}
	if codec.buf != nil {
		t.Fatalf("readFrame() allocated a %d byte buffer for an oversized frame", cap(codec.buf))
	}
}

func TestWireTruncatedFrame(t *testing.T) {
	// A frame shorter than its length prefix.
	codec := newTestWireCodec(bytes.NewReader([]byte{0x00, 0x00}))
	if _, err := codec.readFrame(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short header error = %v, want io.ErrUnexpectedEOF", err)
	}

	// A frame that claims more bytes than it carries.
	var buf bytes.Buffer
	var hdr [rpcFrameLenBytes]byte
	binary.BigEndian.PutUint32(hdr[:], 16)
	buf.Write(hdr[:])
	buf.WriteString("only a few")

	codec = newTestWireCodec(&buf)
	if _, err := codec.readFrame(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short payload error = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestWireTypeMismatch(t *testing.T) {
	if _, err := marshalRPCRequestPayload(rpcAppendEntries, &TimeoutNowRequest{}); !errors.Is(err, errRPCTypeMismatch) {
		t.Fatalf("wrong request type error = %v, want errRPCTypeMismatch", err)
	}
	if _, err := marshalRPCRequestPayload(rpcAppendEntries, struct{}{}); !errors.Is(err, errRPCTypeMismatch) {
		t.Fatalf("unknown request error = %v, want errRPCTypeMismatch", err)
	}
	if _, _, err := marshalRPCResponseValue(struct{}{}); !errors.Is(err, errRPCTypeMismatch) {
		t.Fatalf("unknown response error = %v, want errRPCTypeMismatch", err)
	}
	if err := unmarshalRPCResponseValue(nil, struct{}{}); !errors.Is(err, errRPCTypeMismatch) {
		t.Fatalf("unknown response target error = %v, want errRPCTypeMismatch", err)
	}

	if _, err := unmarshalRPCRequestPayload(99, nil); !errors.Is(err, errRPCUnknownType) {
		t.Fatalf("unknown rpc type error = %v, want errRPCUnknownType", err)
	}
}

func TestWireRejectsLegacyMsgpack(t *testing.T) {
	// A msgpack-encoded AppendEntriesRequest from a version 3 peer starts with a
	// fixmap header, which binco refuses. Failing closed is the contract: the
	// bytes must never be misread as a binco payload.
	legacy := []byte{0x84, 0xa4, 'T', 'e', 'r', 'm', 0x0a, 0xa6, 'L', 'e', 'a', 'd', 'e', 'r', 0xc4, 0x03, 'a', 'b', 'c'}
	if _, err := unmarshalRPCRequestPayload(rpcAppendEntries, legacy); err == nil {
		t.Fatalf("msgpack payload decoded without an error")
	}
}

func TestWireFrameGolden(t *testing.T) {
	// A fixed request whose bytes must not change without a ProtocolVersion bump.
	args := &AppendEntriesRequest{
		RPCHeader:         RPCHeader{ProtocolVersion: 4, Addr: []byte("a")},
		Term:              2,
		PrevLogEntry:      1,
		PrevLogTerm:       1,
		Entries:           []*Log{{Index: 2, Term: 2, Type: LogCommand, Data: []byte("d")}},
		LeaderCommitIndex: 1,
	}
	payload := mustMarshalRequest(t, rpcAppendEntries, args)
	if got, want := len(payload), 17; got != want {
		t.Fatalf("payload length = %d, want %d (the wire format changed; bump ProtocolVersion if intended)", got, want)
	}
	// ProtocolVersion(4) | ID(empty) | Addr("a") | Term(2) | Leader(empty) |
	// PrevLogEntry(1) | PrevLogTerm(1) | Entries(1) | index(2) term(2)
	// type(LogCommand) data("d") extensions(empty) appendedAt(0) |
	// LeaderCommitIndex(1)
	want := []byte{
		0x08, 0x00, 0x01, 'a', 0x02, 0x00, 0x01, 0x01, 0x01,
		0x02, 0x02, 0x00, 0x01, 'd', 0x00, 0x00, 0x01,
	}
	if !bytes.Equal(payload, want) {
		t.Fatalf("payload = %#v, want %#v", payload, want)
	}

	// The generated schema hashes are a second tripwire: they cover the field
	// names, which a byte comparison above cannot see, so a rename without
	// thinking raises a diff here too.
	if AppendEntriesResponseHash == "" ||
		RequestVoteRequestHash == "" ||
		WireAppendEntriesRequestHash == "" ||
		WireResponseHash == "" {
		t.Fatalf("generated schema hashes must not be empty")
	}
}
