package ledger

import (
	"github.com/malivvan/binco"
	"github.com/malivvan/binco/pkg/byte/values"
	"github.com/malivvan/binco/pkg/byte/varint"

	binco2 "github.com/malivvan/tempest/internal/binco"
)

// EventBinco serializes a signed ledger event. The codec is hand-written because
// Identity is ed25519.PublicKey, a defined byte slice in another package that the
// generator would try to name as its own serializer.
//
// Field order is part of the format: the bytes are signed and hash-chained, so
// reordering a field invalidates every earlier signature.
var EventBinco binco.Serializer[Event] = eventCodec{}

type eventCodec struct{}

func (eventCodec) Size(v Event) int {
	return varint.Uint64.Size(v.Seq) + values.ByteSlice.Size(v.Identity) + values.String.Size(v.Store) +
		values.String.Size(v.Op) + values.String.Size(v.Entity) + values.ByteSlice.Size(v.Digest) +
		varint.Int64.Size(v.At) + values.ByteSlice.Size(v.PrevHash)
}

func (eventCodec) Marshal(v Event, bs []byte) int {
	n := varint.Uint64.Marshal(v.Seq, bs)
	n += values.ByteSlice.Marshal(v.Identity, bs[n:])
	n += values.String.Marshal(v.Store, bs[n:])
	n += values.String.Marshal(v.Op, bs[n:])
	n += values.String.Marshal(v.Entity, bs[n:])
	n += values.ByteSlice.Marshal(v.Digest, bs[n:])
	n += varint.Int64.Marshal(v.At, bs[n:])
	n += values.ByteSlice.Marshal(v.PrevHash, bs[n:])
	return n
}

func (eventCodec) Unmarshal(bs []byte) (v Event, n int, err error) {
	var n1 int
	if v.Seq, n1, err = varint.Uint64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	var identity []byte
	if identity, n1, err = values.ByteSlice.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	v.Identity = identity
	if v.Store, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Op, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Entity, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Digest, n1, err = values.ByteSlice.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.At, n1, err = varint.Int64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.PrevHash, n1, err = values.ByteSlice.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	return v, n, nil
}

func (c eventCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// canonicalBytes serializes an event to the deterministic binco bytes that are
// signed and hash-chained.
func canonicalBytes(v any) ([]byte, error) {
	ev, ok := v.(Event)
	if !ok {
		return nil, ErrCanonicalType
	}
	return binco2.Encode(EventBinco, ev)
}

// decodeEvent decodes the encoded event that precedes a stored signature.
func decodeEvent(raw []byte) (Event, error) {
	return binco2.Decode(EventBinco, raw)
}
