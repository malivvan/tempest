package record

import (
	"errors"
	"fmt"
	"reflect"
	"sync"

	"github.com/malivvan/binco"
)

// ErrNoSerializer reports a value whose type has no registered serializer and
// which the dynamic fallback cannot encode (for example a channel or func).
var ErrNoSerializer = errors.New("record: no serializer registered for the type")

// serializerEntry is the type-erased form of a registered binco serializer.
type serializerEntry struct {
	fingerprint string
	marshal     func(any) ([]byte, error)
	unmarshal   func([]byte, any) error
}

// SerializerSet is the set of binco serializers a store uses for its record
// types. A caller registers the generated serializer for each mapped type; a
// type without one is encoded by the deterministic reflection fallback, which
// keeps the public API usable for unmigrated callers.
//
// A SerializerSet is safe for concurrent use. Registration is expected before
// the first operation on a type.
type SerializerSet struct {
	mu      sync.RWMutex
	entries map[reflect.Type]serializerEntry
	// hook, when non-nil, replaces the whole encoding. It exists for tests that
	// need to inject a failing or context-aware codec; production code never
	// sets it.
	hook serializerHook
}

// serializerHook is the test seam that lets a test replace the encoding of a
// store. It is not part of the public API.
type serializerHook interface {
	Marshal(any) ([]byte, error)
	Unmarshal([]byte, any) error
}

// NewSerializerSet returns an empty set.
func NewSerializerSet() *SerializerSet {
	return &SerializerSet{entries: make(map[reflect.Type]serializerEntry)}
}

// Register adds the serializer for T. Registering the same type twice replaces
// the previous entry. The returned set is the receiver, so registrations can be
// chained.
func (s *SerializerSet) Register[T any](ser binco.Serializer[T]) *SerializerSet {
	if s == nil {
		return nil
	}
	if ser == nil {
		panic("record: Register with a nil serializer")
	}
	t := reflect.TypeFor[T]()
	entry := serializerEntry{
		fingerprint: typeFingerprint(t),
		marshal: func(v any) ([]byte, error) {
			return marshalRegistered(ser, v)
		},
		unmarshal: func(b []byte, dst any) error {
			return unmarshalRegistered(ser, b, dst)
		},
	}
	s.mu.Lock()
	if s.entries == nil {
		s.entries = make(map[reflect.Type]serializerEntry)
	}
	s.entries[t] = entry
	s.mu.Unlock()
	return s
}

// Lookup reports the registered entry for t, dereferencing one pointer.
func (s *SerializerSet) lookup(t reflect.Type) (serializerEntry, bool) {
	if s == nil || t == nil {
		return serializerEntry{}, false
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	s.mu.RLock()
	entry, ok := s.entries[t]
	s.mu.RUnlock()
	return entry, ok
}

// Fingerprint returns the schema fingerprint a type is stored under. It is the
// registered fingerprint when the type has a serializer, and the fallback
// layout fingerprint otherwise.
func (s *SerializerSet) Fingerprint(t reflect.Type) string {
	if entry, ok := s.lookup(t); ok {
		return entry.fingerprint
	}
	return typeFingerprint(t)
}

// Marshal encodes v with its registered serializer, or with the deterministic
// fallback when none is registered.
func (s *SerializerSet) Marshal(v any) ([]byte, error) {
	if s != nil && s.hook != nil {
		return s.hook.Marshal(v)
	}
	if s != nil {
		if entry, ok := s.lookup(reflect.TypeOf(v)); ok {
			return entry.marshal(v)
		}
	}
	return s.fallbackMarshal(v)
}

// Unmarshal decodes b into v. v must be a non-nil pointer; *T and **T are
// supported, matching the historical codec contract.
func (s *SerializerSet) Unmarshal(b []byte, v any) error {
	if s != nil && s.hook != nil {
		return s.hook.Unmarshal(b, v)
	}
	t := destinationType(reflect.TypeOf(v))
	if s != nil {
		if entry, ok := s.lookup(t); ok {
			return entry.unmarshal(b, v)
		}
	}
	return s.fallbackUnmarshal(b, v)
}

// destinationType peels the pointer layers added by the read paths.
func destinationType(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

// marshalRegistered adapts a generated Serializer[T] to the any-based store.
func marshalRegistered[T any](ser binco.Serializer[T], v any) ([]byte, error) {
	switch value := v.(type) {
	case T:
		return bincoEncode(ser, value)
	case *T:
		if value == nil {
			return nil, fmt.Errorf("%w: nil %T", ErrNoSerializer, value)
		}
		return bincoEncode(ser, *value)
	default:
		return nil, fmt.Errorf("%w: serializer for %s cannot encode %T", ErrNoSerializer, reflect.TypeFor[T](), v)
	}
}

// unmarshalRegistered adapts a generated Serializer[T] to *T and **T
// destinations.
func unmarshalRegistered[T any](ser binco.Serializer[T], b []byte, dst any) error {
	switch dest := dst.(type) {
	case *T:
		return bincoDecodeInto(ser, b, dest)
	case **T:
		var value T
		if err := bincoDecodeInto(ser, b, &value); err != nil {
			return err
		}
		*dest = &value
		return nil
	default:
		return fmt.Errorf("%w: serializer for %s cannot decode into %T", ErrNoSerializer, reflect.TypeFor[T](), dst)
	}
}

// bincoEncode and bincoDecodeInto are small indirections so the registry does
// not depend on the internal helper package in its public surface.
func bincoEncode[T any](ser binco.Serializer[T], v T) ([]byte, error) {
	bs := make([]byte, ser.Size(v))
	n := ser.Marshal(v, bs)
	if n != len(bs) {
		return nil, fmt.Errorf("record: serializer wrote %d of %d bytes", n, len(bs))
	}
	return bs, nil
}

func bincoDecodeInto[T any](ser binco.Serializer[T], b []byte, dst *T) error {
	v, n, err := ser.Unmarshal(b)
	if err != nil {
		return err
	}
	if n != len(b) {
		return fmt.Errorf("record: decode left %d trailing bytes", len(b)-n)
	}
	*dst = v
	return nil
}

// Register adds the generated serializer for T to the configuration and
// returns it for chaining.
func (c *Config) Register[T any](ser binco.Serializer[T]) *Config {
	if c.Serializers == nil {
		c.Serializers = NewSerializerSet()
	}
	c.Serializers.Register(ser)
	return c
}

// MarshalDynamic encodes v with the deterministic fallback codec, without a
// registered serializer. Replication and export use it for payloads that have
// no generated serializer of their own.
func MarshalDynamic(v any) ([]byte, error) {
	var set *SerializerSet
	return set.fallbackMarshal(v)
}

// UnmarshalDynamic decodes b into v with the deterministic fallback codec.
func UnmarshalDynamic(b []byte, v any) error {
	var set *SerializerSet
	return set.fallbackUnmarshal(b, v)
}

// DynamicFingerprint returns the fallback layout fingerprint of t.
func DynamicFingerprint(t reflect.Type) string { return typeFingerprint(t) }
