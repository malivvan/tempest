package record

import (
	"reflect"
)

// The old reflection Codec seam is gone from the public API. These test-only
// declarations keep the cancellation and error-injection tests able to replace
// the encoding of a store with a delegate that can fail or inspect ctx.

// Codec is the test-only shape of the removed codec seam.
type Codec interface {
	Marshal(v any) ([]byte, error)
	Unmarshal(b []byte, v any) error
	Name() string
}

// MsgpCodec is the test delegate: it uses the store's deterministic fallback.
var MsgpCodec Codec = fallbackCodec{}

// JSONCodec is kept as a name for tests that compared the plaintext layout.
var JSONCodec Codec = fallbackCodec{}

type fallbackCodec struct{}

func (fallbackCodec) Marshal(v any) ([]byte, error) {
	return (*SerializerSet)(nil).Marshal(v)
}

func (fallbackCodec) Unmarshal(b []byte, v any) error {
	return (*SerializerSet)(nil).Unmarshal(b, v)
}

func (fallbackCodec) Name() string { return "fallback" }

// WithCodec returns a node that encodes every value with c.
func (n node) WithCodec(c Codec) Node {
	n.ser = serializerSetWithHook(c)
	return &n
}

// WithCodec returns a store whose root node encodes every value with c.
func (s *Store) WithCodec(c Codec) Node {
	if s == nil {
		return nil
	}
	root := cloneNode(s.Node)
	root.ser = serializerSetWithHook(c)
	return root
}

// Codec returns the hook in effect, or the fallback codec.
func (s *Store) Codec() Codec {
	if s == nil || s.ser == nil || s.ser.hook == nil {
		return MsgpCodec
	}
	if c, ok := s.ser.hook.(Codec); ok {
		return c
	}
	return hookCodec{s.ser.hook}
}

// cloneNode copies the root node so a test hook does not leak into the store.
func cloneNode(n Node) *node {
	if n == nil {
		return &node{}
	}
	if nn, ok := n.(*node); ok {
		copied := *nn
		return &copied
	}
	return &node{}
}

func serializerSetWithHook(c Codec) *SerializerSet {
	set := NewSerializerSet()
	if c != nil {
		set.hook = c
	}
	return set
}

type hookCodec struct{ hook serializerHook }

func (h hookCodec) Marshal(v any) ([]byte, error)   { return h.hook.Marshal(v) }
func (h hookCodec) Unmarshal(b []byte, v any) error { return h.hook.Unmarshal(b, v) }
func (hookCodec) Name() string                      { return "hook" }

// altCodec is a codec other than the fallback, used to provoke a schema
// mismatch and to check serializer inheritance.
var altCodec Codec = altFallbackCodec{}

type altFallbackCodec struct{}

func (altFallbackCodec) Marshal(v any) ([]byte, error)   { return fallbackCodec{}.Marshal(v) }
func (altFallbackCodec) Unmarshal(b []byte, v any) error { return fallbackCodec{}.Unmarshal(b, v) }
func (altFallbackCodec) Name() string                    { return "alt" }

var _ = reflect.TypeFor[int]

// withCodec applies a test codec to a node or a store.
func withCodec(n Node, c Codec) Node {
	switch v := n.(type) {
	case *node:
		return v.WithCodec(c)
	case *Store:
		return v.WithCodec(c)
	default:
		return n
	}
}

// codecOf returns the test codec in effect for a node.
func codecOf(n Node) Codec {
	if nn, ok := n.(*node); ok {
		return (&Store{ser: nn.ser}).Codec()
	}
	if s, ok := n.(*Store); ok {
		return s.Codec()
	}
	return MsgpCodec
}
