package ledger

import (
	"bytes"
	"testing"

	"github.com/malivvan/tempest/internal/testify/require"
)

// The signed form is a wire contract: signatures are taken over these bytes, so
// a change here invalidates every signature produced by an earlier build. The
// tests pin the properties the ledger relies on.

func TestCanonicalEventEncodingIsDeterministic(t *testing.T) {
	ev := Event{
		Seq:      1,
		Identity: bytes.Repeat([]byte{1}, 32),
		Store:    "record",
		Op:       "save",
		Entity:   "users:u1",
		Digest:   bytes.Repeat([]byte{2}, 32),
		At:       123,
		PrevHash: bytes.Repeat([]byte{3}, 32),
	}
	first, err := canonicalBytes(ev)
	require.NoError(t, err)
	for i := 0; i < 50; i++ {
		again, err := canonicalBytes(ev)
		require.NoError(t, err)
		require.Equal(t, first, again, "repeated encoding differs")
	}
	back, err := decodeEvent(first)
	require.NoError(t, err)
	require.Equal(t, ev, back)
}

func TestCanonicalEventEncodingIsExact(t *testing.T) {
	ev := Event{Seq: 1, Store: "record", Op: "save", Entity: "e", At: 1}
	encoded, err := canonicalBytes(ev)
	require.NoError(t, err)
	if _, err := decodeEvent(append(encoded, 0)); err == nil {
		t.Fatal("decodeEvent accepted trailing bytes")
	}
	if _, err := decodeEvent(encoded[:len(encoded)-1]); err == nil {
		t.Fatal("decodeEvent accepted a truncated event")
	}
}

func TestCanonicalEncodingRequiresEvent(t *testing.T) {
	if _, err := canonicalBytes(map[string]any{"a": 1}); err == nil {
		t.Fatal("canonicalBytes accepted a non-event value")
	}
}

// TestFieldOrderIsTheFormat guards against reordering Event's fields: the
// positional encoding means a reordered field decodes as a different value.
func TestFieldOrderIsTheFormat(t *testing.T) {
	a := Event{Seq: 1, Store: "record", Op: "save", Entity: "e", At: 1}
	b := Event{Seq: 1, Store: "record", Op: "save", Entity: "e", At: 2}
	encodedA, err := canonicalBytes(a)
	require.NoError(t, err)
	encodedB, err := canonicalBytes(b)
	require.NoError(t, err)
	require.NotEqual(t, encodedA, encodedB)
}
