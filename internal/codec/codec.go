// Package codec is tempest's default value encoding.
//
// It wraps the vendored reflection encoder in internal/msgp with the profile
// tempest requires: MessagePack bytes, map keys in sorted order so a value
// encodes deterministically, and the JSON struct tag used as a fallback for
// field names (a `msgp` tag wins when present), so a type only needs one set of
// tags.
//
// The package is an implementation detail. Stores that expose a codec seam
// (see record.Config.Codec) keep it: this encoding is only the default a store
// uses when the caller does not supply one.
package codec

import (
	"bytes"
	"io"
	"sync"

	"github.com/malivvan/tempest/internal/msgp"
)

// Name is the stable identifier this encoding records in store metadata. It
// must not change: databases written by earlier versions record it.
const Name = "msgp"

// RawMessage is an encoded value kept as bytes until it is decoded.
type RawMessage = msgp.RawMessage

// Marshaler and Unmarshaler are re-exported so a store can document the
// interfaces its values satisfy without importing internal/msgp.
type (
	// Marshaler is implemented by a value that encodes itself.
	Marshaler = msgp.Marshaler
	// Unmarshaler is implemented by a value that decodes itself.
	Unmarshaler = msgp.Unmarshaler
)

var (
	encPool = sync.Pool{New: func() any { return NewEncoder(nil) }}
	decPool = sync.Pool{New: func() any { return NewDecoder(nil) }}
)

// NewEncoder returns an encoder with tempest's deterministic profile.
func NewEncoder(w io.Writer) *msgp.Encoder {
	enc := msgp.NewEncoder(w)
	applyEncoderProfile(enc)
	return enc
}

// NewDecoder returns a decoder that reads the profile NewEncoder writes.
func NewDecoder(r io.Reader) *msgp.Decoder {
	dec := msgp.NewDecoder(r)
	applyDecoderProfile(dec)
	return dec
}

// applyEncoderProfile pins the profile on an encoder. It must run after every
// Reset: a reset clears the flags and the struct tag.
func applyEncoderProfile(enc *msgp.Encoder) {
	enc.SetSortMapKeys(true)
	enc.SetCustomStructTag("json")
}

// applyDecoderProfile pins the profile on a decoder, for the same reason.
func applyDecoderProfile(dec *msgp.Decoder) {
	dec.SetCustomStructTag("json")
}

// Marshal encodes v with the deterministic profile.
func Marshal(v any) ([]byte, error) {
	enc := encPool.Get().(*msgp.Encoder)
	defer encPool.Put(enc)

	var buf bytes.Buffer
	enc.Reset(&buf)
	applyEncoderProfile(enc)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	// The buffer is owned by the caller, so the bytes are copied out before the
	// encoder is reused.
	return append([]byte(nil), buf.Bytes()...), nil
}

// Unmarshal decodes a value produced by Marshal into v.
func Unmarshal(data []byte, v any) error {
	dec := decPool.Get().(*msgp.Decoder)
	defer decPool.Put(dec)

	dec.Reset(bytes.NewReader(data))
	applyDecoderProfile(dec)
	return dec.Decode(v)
}

// RegisterExt registers an extension type with the underlying encoder. Extension
// ids are shared process-wide, so a caller that registers one must use an id
// that cannot collide with the ids this package registers for time values.
func RegisterExt(extID int8, value msgp.MarshalerUnmarshaler) {
	msgp.RegisterExt(extID, value)
}
