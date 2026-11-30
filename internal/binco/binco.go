// Package binco holds tempest's shared binco helpers: the marshal/unmarshal
// steps of the store value pipeline and the dynamic-value union used wherever a
// store persists caller-supplied, free-form values.
//
// It is internal on purpose: the public API only accepts the generated
// serializers, never this package.
package binco

import (
	"fmt"
	"math"
	"sort"

	bin "github.com/malivvan/binco"
	"github.com/malivvan/binco/pkg/byte/values"
)

// Encode is the marshal step of the tempest value pipeline (before
// compression and sealing).
func Encode[T any](s bin.Serializer[T], v T) ([]byte, error) {
	return bin.Encode(s, v), nil
}

// Decode is the unmarshal step of the tempest value pipeline (after opening and
// decompression). It rejects trailing bytes.
func Decode[T any](s bin.Serializer[T], b []byte) (T, error) {
	return bin.DecodeExact(s, b)
}

// DecodePrefix decodes a value from the front of b and reports how many bytes
// were consumed, for callers that carry a payload behind the value.
func DecodePrefix[T any](s bin.Serializer[T], b []byte) (T, int, error) {
	return s.Unmarshal(b)
}

// DecodeInto decodes b into dst, replacing its value only on success.
func DecodeInto[T any](s bin.Serializer[T], b []byte, dst *T) error {
	v, err := bin.DecodeExact(s, b)
	if err != nil {
		return err
	}
	*dst = v
	return nil
}

// Any is the binco mirror of the dynamic data model tempest persists: vector
// point payloads, aggregate rows and key/value values. Numbers keep their
// integral/floating distinction so an encoded value round-trips to the same Go
// type it was written from.
//
// The union has no generated codec: binco v1.2 no longer accepts the
// interface;register;impls= directive this package used to carry, and the
// recursive shape would not be generated anyway. AnyBinco in any.go is the
// hand-written serializer for it.
type Any interface{ bincoAny() }

// AnyNull is the nil value.
type AnyNull struct{}

// AnyBool is a boolean value.
type AnyBool struct{ V bool }

// AnyInt is an integral value.
type AnyInt struct{ V int64 }

// AnyFloat is a floating-point value.
type AnyFloat struct{ V float64 }

// AnyString is a string value.
type AnyString struct{ V string }

// AnyBytes is an opaque byte slice.
type AnyBytes struct{ V []byte }

// AnyArray is an ordered list of values.
type AnyArray struct{ V []Any }

// AnyObject is a string-keyed map of values. Construct it with NewObject so the
// pairs stay sorted and the encoding stays deterministic.
type AnyObject struct{ V []AnyPair }

// AnyPair is one key/value entry of an AnyObject.
type AnyPair struct {
	Key   string
	Value Any
}

func (AnyNull) bincoAny()   {}
func (AnyBool) bincoAny()   {}
func (AnyInt) bincoAny()    {}
func (AnyFloat) bincoAny()  {}
func (AnyString) bincoAny() {}
func (AnyBytes) bincoAny()  {}
func (AnyArray) bincoAny()  {}
func (AnyObject) bincoAny() {}

// NewObject builds a deterministic AnyObject from a map.
func NewObject(m map[string]Any) AnyObject {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([]AnyPair, len(keys))
	for i, k := range keys {
		pairs[i] = AnyPair{Key: k, Value: m[k]}
	}
	return AnyObject{V: pairs}
}

// From converts a Go value into an Any. It is the boundary the stores use when
// a caller hands them a free-form value; the result is always deterministic.
func From(v any) (Any, error) {
	switch val := v.(type) {
	case nil:
		return AnyNull{}, nil
	case Any:
		return val, nil
	case bool:
		return AnyBool{V: val}, nil
	case string:
		return AnyString{V: val}, nil
	case []byte:
		return AnyBytes{V: val}, nil
	case int:
		return AnyInt{V: int64(val)}, nil
	case int8:
		return AnyInt{V: int64(val)}, nil
	case int16:
		return AnyInt{V: int64(val)}, nil
	case int32:
		return AnyInt{V: int64(val)}, nil
	case int64:
		return AnyInt{V: val}, nil
	case uint:
		return uintToAny(uint64(val))
	case uint8:
		return AnyInt{V: int64(val)}, nil
	case uint16:
		return AnyInt{V: int64(val)}, nil
	case uint32:
		return AnyInt{V: int64(val)}, nil
	case uint64:
		return uintToAny(val)
	case float32:
		return AnyFloat{V: float64(val)}, nil
	case float64:
		return AnyFloat{V: val}, nil
	case map[string]any:
		pairs := make([]AnyPair, 0, len(val))
		for k, item := range val {
			converted, err := From(item)
			if err != nil {
				return nil, fmt.Errorf("key %q: %w", k, err)
			}
			pairs = append(pairs, AnyPair{Key: k, Value: converted})
		}
		sort.Slice(pairs, func(i, j int) bool { return pairs[i].Key < pairs[j].Key })
		return AnyObject{V: pairs}, nil
	case []any:
		items := make([]Any, len(val))
		for i, item := range val {
			converted, err := From(item)
			if err != nil {
				return nil, fmt.Errorf("index %d: %w", i, err)
			}
			items[i] = converted
		}
		return AnyArray{V: items}, nil
	default:
		return nil, fmt.Errorf("binco: unsupported dynamic value %T", v)
	}
}

func uintToAny(v uint64) (Any, error) {
	if v > math.MaxInt64 {
		return nil, fmt.Errorf("binco: unsigned value %d overflows int64", v)
	}
	return AnyInt{V: int64(v)}, nil
}

// To converts an Any back into the Go value a store hands to its caller.
func To(v Any) any {
	switch val := v.(type) {
	case nil:
		return nil
	case AnyNull:
		return nil
	case AnyBool:
		return val.V
	case AnyInt:
		return val.V
	case AnyFloat:
		return val.V
	case AnyString:
		return val.V
	case AnyBytes:
		return val.V
	case AnyArray:
		out := make([]any, len(val.V))
		for i, item := range val.V {
			out[i] = To(item)
		}
		return out
	case AnyObject:
		out := make(map[string]any, len(val.V))
		for _, pair := range val.V {
			out[pair.Key] = To(pair.Value)
		}
		return out
	default:
		return nil
	}
}

// SortedMap returns a deterministic serializer for a map-like type. Keys are
// written in ascending order, so two equal maps encode to the same bytes, and
// an empty map decodes as a nil map so a zero value round-trips unchanged.
func SortedMap[M ~map[K]V, K comparable, V any](key bin.Serializer[K], value bin.Serializer[V]) bin.Serializer[M] {
	return mapCodec[M, K, V]{inner: values.NewSortedMapSerializer(key, value, nil)}
}

// SortedStringMap is SortedMap for a string-keyed map.
func SortedStringMap[V any](value bin.Serializer[V]) bin.Serializer[map[string]V] {
	return SortedMap[map[string]V](values.String, value)
}

type mapCodec[M ~map[K]V, K comparable, V any] struct {
	inner bin.Serializer[map[K]V]
}

func (c mapCodec[M, K, V]) Marshal(v M, bs []byte) (n int) {
	return c.inner.Marshal(map[K]V(v), bs)
}

func (c mapCodec[M, K, V]) Unmarshal(bs []byte) (v M, n int, err error) {
	decoded, n, err := c.inner.Unmarshal(bs)
	if err != nil {
		return v, n, err
	}
	if len(decoded) == 0 {
		return v, n, nil
	}
	return M(decoded), n, nil
}

func (c mapCodec[M, K, V]) Size(v M) (size int) {
	return c.inner.Size(map[K]V(v))
}

func (c mapCodec[M, K, V]) Skip(bs []byte) (n int, err error) {
	return c.inner.Skip(bs)
}

// NilEmptySlice returns a serializer that decodes an empty sequence as a nil
// slice, so a zero value round-trips unchanged.
func NilEmptySlice[S ~[]E, E any](s bin.Serializer[S]) bin.Serializer[S] {
	return sliceCodec[S, E]{inner: s}
}

type sliceCodec[S ~[]E, E any] struct {
	inner bin.Serializer[S]
}

func (c sliceCodec[S, E]) Marshal(v S, bs []byte) (n int) { return c.inner.Marshal(v, bs) }

func (c sliceCodec[S, E]) Unmarshal(bs []byte) (v S, n int, err error) {
	decoded, n, err := c.inner.Unmarshal(bs)
	if err != nil {
		return v, n, err
	}
	if len(decoded) == 0 {
		return v, n, nil
	}
	return decoded, n, nil
}

func (c sliceCodec[S, E]) Size(v S) int { return c.inner.Size(v) }

func (c sliceCodec[S, E]) Skip(bs []byte) (n int, err error) { return c.inner.Skip(bs) }
