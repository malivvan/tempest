package record

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"reflect"
	"sort"
	"time"

	"github.com/malivvan/binco"
	"github.com/malivvan/binco/pkg/byte/values"
	"github.com/malivvan/binco/pkg/byte/varint"

	binco2 "github.com/malivvan/tempest/internal/binco"
)

// The fallback codec is the deterministic schema-less encoding used for record
// types that do not have a registered binco serializer. It is not JSON and not
// MessagePack: values are positional, map keys are sorted, and the bytes depend
// only on the Go type and value, so two equal values encode identically.
//
// A type with a registered serializer never reaches the fallback: the registry
// is consulted at every nesting level, so a slice of registered records uses
// their generated serializers.

// fallbackVersion is folded into every fingerprint. Bump it when the fallback
// layout changes; a bucket written by an older layout then fails closed.
const fallbackVersion = "record-fallback-v1"

// maxFallbackDepth bounds recursion so a self-referencing value cannot exhaust
// the stack while encoding or decoding.
const maxFallbackDepth = 1000

// marshalFallback encodes v with the deterministic fallback layout.
func (s *SerializerSet) fallbackMarshal(v any) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	rv := reflect.ValueOf(v)
	// A top-level pointer is the value it points at, matching the codec
	// contract: Save passes *T while reads decode into *T. A nil pointer has no
	// encoded form.
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil, nil
		}
		rv = rv.Elem()
	}
	var buf bytes.Buffer
	if err := s.encodeValue(rv, &buf, 0); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// fallbackUnmarshal decodes b into the pointer v.
func (s *SerializerSet) fallbackUnmarshal(b []byte, v any) error {
	rv := reflect.ValueOf(v)
	if !rv.IsValid() || rv.Kind() != reflect.Pointer || rv.IsNil() {
		return ErrPtrNeeded
	}
	// An empty payload is the zero value, as the raw SetBytes path expects.
	if len(b) == 0 {
		rv.Elem().Set(reflect.Zero(rv.Elem().Type()))
		return nil
	}
	// Peel the destination's address chain: *T and **T both describe where the
	// value goes, not a pointer byte in the payload. Nested pointers still carry
	// a presence byte.
	elem := rv.Elem()
	for elem.Kind() == reflect.Pointer {
		if elem.IsNil() {
			elem.Set(reflect.New(elem.Type().Elem()))
		}
		elem = elem.Elem()
	}
	used, err := s.decodeValue(b, elem, 0)
	if err != nil {
		return err
	}
	if used != len(b) {
		return fmt.Errorf("record: decode left %d trailing bytes", len(b)-used)
	}
	return nil
}

// encodeValue appends the encoding of v to buf.
func (s *SerializerSet) encodeValue(v reflect.Value, buf *bytes.Buffer, depth int) error {
	if !v.IsValid() {
		return fmt.Errorf("%w: invalid value", ErrNoSerializer)
	}
	if depth > maxFallbackDepth {
		return fmt.Errorf("%w: value nested too deeply", ErrNoSerializer)
	}
	if entry, ok := s.lookup(v.Type()); ok && v.Kind() != reflect.Pointer {
		raw, err := entry.marshal(v.Interface())
		if err != nil {
			return err
		}
		buf.Write(raw)
		return nil
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			buf.WriteByte(0)
			return nil
		}
		buf.WriteByte(1)
		return s.encodeValue(v.Elem(), buf, depth+1)
	case reflect.Interface:
		if v.IsNil() {
			return writeAny(buf, binco2.AnyNull{})
		}
		dynamic, err := binco2.From(v.Interface())
		if err != nil {
			return fmt.Errorf("%w: %v", ErrNoSerializer, err)
		}
		return writeAny(buf, dynamic)
	case reflect.Bool:
		if v.Bool() {
			buf.WriteByte(1)
		} else {
			buf.WriteByte(0)
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		writeVarint(buf, int64(v.Int()))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		writeUvarint(buf, v.Uint())
	case reflect.Float32, reflect.Float64:
		var raw [8]byte
		binary.LittleEndian.PutUint64(raw[:], math.Float64bits(v.Convert(reflect.TypeFor[float64]()).Float()))
		buf.Write(raw[:])
	case reflect.Complex64, reflect.Complex128:
		c := v.Complex()
		var raw [16]byte
		binary.LittleEndian.PutUint64(raw[:8], math.Float64bits(real(c)))
		binary.LittleEndian.PutUint64(raw[8:], math.Float64bits(imag(c)))
		buf.Write(raw[:])
	case reflect.String:
		writeUvarint(buf, uint64(v.Len()))
		buf.WriteString(v.String())
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			writeUvarint(buf, uint64(v.Len()))
			buf.Write(v.Bytes())
			return nil
		}
		writeUvarint(buf, uint64(v.Len()))
		for i := 0; i < v.Len(); i++ {
			if err := s.encodeValue(v.Index(i), buf, depth+1); err != nil {
				return err
			}
		}
	case reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			buf.Write(v.Bytes())
			return nil
		}
		for i := 0; i < v.Len(); i++ {
			if err := s.encodeValue(v.Index(i), buf, depth+1); err != nil {
				return err
			}
		}
	case reflect.Map:
		return s.encodeMap(v, buf, depth)
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			t := v.Interface().(time.Time)
			writeVarint(buf, encodeFallbackTime(t))
			return nil
		}
		t := v.Type()
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if field.PkgPath != "" {
				continue
			}
			if err := s.encodeValue(v.Field(i), buf, depth+1); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%w: cannot encode %s", ErrNoSerializer, v.Type())
	}
	return nil
}

// encodeMap writes a map with its keys sorted by their encoded bytes.
func (s *SerializerSet) encodeMap(v reflect.Value, buf *bytes.Buffer, depth int) error {
	type pair struct {
		key []byte
		val reflect.Value
	}
	pairs := make([]pair, 0, v.Len())
	iter := v.MapRange()
	for iter.Next() {
		var kb bytes.Buffer
		if err := s.encodeValue(iter.Key(), &kb, depth+1); err != nil {
			return err
		}
		pairs = append(pairs, pair{key: kb.Bytes(), val: iter.Value()})
	}
	sort.Slice(pairs, func(i, j int) bool { return bytes.Compare(pairs[i].key, pairs[j].key) < 0 })
	writeUvarint(buf, uint64(len(pairs)))
	for _, p := range pairs {
		writeUvarint(buf, uint64(len(p.key)))
		buf.Write(p.key)
		if err := s.encodeValue(p.val, buf, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// decodeValue decodes the prefix of b into dst and reports the bytes consumed.
func (s *SerializerSet) decodeValue(b []byte, dst reflect.Value, depth int) (int, error) {
	if depth > maxFallbackDepth {
		return 0, fmt.Errorf("record: value nested too deeply")
	}
	if dst.Kind() == reflect.Pointer {
		if len(b) == 0 {
			return 0, errTruncated
		}
		if b[0] == 0 {
			dst.Set(reflect.Zero(dst.Type()))
			return 1, nil
		}
		if dst.IsNil() {
			dst.Set(reflect.New(dst.Type().Elem()))
		}
		n, err := s.decodeValue(b[1:], dst.Elem(), depth+1)
		return n + 1, err
	}
	if entry, ok := s.lookup(dst.Type()); ok {
		value := reflect.New(dst.Type())
		if err := entry.unmarshal(b, value.Interface()); err != nil {
			return 0, err
		}
		dst.Set(value.Elem())
		return len(b), nil
	}
	switch dst.Kind() {
	case reflect.Interface:
		dynamic, n, err := binco2.AnyBinco.Unmarshal(b)
		if err != nil {
			return 0, err
		}
		value := binco2.To(dynamic)
		if value == nil {
			dst.Set(reflect.Zero(dst.Type()))
			return n, nil
		}
		rv := reflect.ValueOf(value)
		if rv.Type().AssignableTo(dst.Type()) {
			dst.Set(rv)
		} else if dst.NumMethod() == 0 {
			dst.Set(rv)
		} else {
			return 0, fmt.Errorf("record: cannot decode %T into %s", value, dst.Type())
		}
		return n, nil
	case reflect.Bool:
		if len(b) < 1 {
			return 0, errTruncated
		}
		dst.SetBool(b[0] == 1)
		return 1, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v, n := binary.Varint(b)
		if n <= 0 {
			return 0, errTruncated
		}
		dst.SetInt(v)
		return n, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		v, n := binary.Uvarint(b)
		if n <= 0 {
			return 0, errTruncated
		}
		dst.SetUint(v)
		return n, nil
	case reflect.Float32, reflect.Float64:
		if len(b) < 8 {
			return 0, errTruncated
		}
		dst.SetFloat(math.Float64frombits(binary.LittleEndian.Uint64(b[:8])))
		return 8, nil
	case reflect.Complex64, reflect.Complex128:
		if len(b) < 16 {
			return 0, errTruncated
		}
		re := math.Float64frombits(binary.LittleEndian.Uint64(b[:8]))
		im := math.Float64frombits(binary.LittleEndian.Uint64(b[8:16]))
		dst.SetComplex(complex(re, im))
		return 16, nil
	case reflect.String:
		length, n := binary.Uvarint(b)
		if n <= 0 || length > uint64(len(b)-n) {
			return 0, errTruncated
		}
		dst.SetString(string(b[n : n+int(length)]))
		return n + int(length), nil
	case reflect.Slice:
		if dst.Type().Elem().Kind() == reflect.Uint8 {
			length, n := binary.Uvarint(b)
			if n <= 0 || length > uint64(len(b)-n) {
				return 0, errTruncated
			}
			out := make([]byte, int(length))
			copy(out, b[n:n+int(length)])
			dst.SetBytes(out)
			return n + int(length), nil
		}
		length, n := binary.Uvarint(b)
		if n <= 0 || length > uint64(len(b)-n)+1 {
			return 0, errTruncated
		}
		out := reflect.MakeSlice(dst.Type(), int(length), int(length))
		used := n
		for i := 0; i < int(length); i++ {
			step, err := s.decodeValue(b[used:], out.Index(i), depth+1)
			if err != nil {
				return 0, err
			}
			used += step
		}
		dst.Set(out)
		return used, nil
	case reflect.Array:
		if dst.Type().Elem().Kind() == reflect.Uint8 {
			if len(b) < dst.Len() {
				return 0, errTruncated
			}
			reflect.Copy(dst, reflect.ValueOf(b[:dst.Len()]))
			return dst.Len(), nil
		}
		used := 0
		for i := 0; i < dst.Len(); i++ {
			step, err := s.decodeValue(b[used:], dst.Index(i), depth+1)
			if err != nil {
				return 0, err
			}
			used += step
		}
		return used, nil
	case reflect.Map:
		return s.decodeMap(b, dst, depth)
	case reflect.Struct:
		if dst.Type() == reflect.TypeFor[time.Time]() {
			v, n := binary.Varint(b)
			if n <= 0 {
				return 0, errTruncated
			}
			dst.Set(reflect.ValueOf(decodeFallbackTime(v)))
			return n, nil
		}
		t := dst.Type()
		used := 0
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if field.PkgPath != "" {
				continue
			}
			step, err := s.decodeValue(b[used:], dst.Field(i), depth+1)
			if err != nil {
				return 0, err
			}
			used += step
		}
		return used, nil
	default:
		return 0, fmt.Errorf("%w: cannot decode %s", ErrNoSerializer, dst.Type())
	}
}

// decodeMap reads a sorted-key map and inserts its pairs.
func (s *SerializerSet) decodeMap(b []byte, dst reflect.Value, depth int) (int, error) {
	length, n := binary.Uvarint(b)
	if n <= 0 {
		return 0, errTruncated
	}
	out := reflect.MakeMapWithSize(dst.Type(), int(length))
	used := n
	for i := 0; i < int(length); i++ {
		keyLen, kn := binary.Uvarint(b[used:])
		if kn <= 0 || keyLen > uint64(len(b)-used-kn) {
			return 0, errTruncated
		}
		used += kn
		keyBytes := b[used : used+int(keyLen)]
		used += int(keyLen)
		key := reflect.New(dst.Type().Key()).Elem()
		if _, err := s.decodeValue(keyBytes, key, depth+1); err != nil {
			return 0, err
		}
		val := reflect.New(dst.Type().Elem()).Elem()
		step, err := s.decodeValue(b[used:], val, depth+1)
		if err != nil {
			return 0, err
		}
		used += step
		out.SetMapIndex(key, val)
	}
	dst.Set(out)
	return used, nil
}

var errTruncated = fmt.Errorf("%w: truncated value", ErrNoSerializer)

func writeUvarint(buf *bytes.Buffer, v uint64) {
	var raw [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(raw[:], v)
	buf.Write(raw[:n])
}

func writeVarint(buf *bytes.Buffer, v int64) {
	var raw [binary.MaxVarintLen64]byte
	n := binary.PutVarint(raw[:], v)
	buf.Write(raw[:n])
}

func writeAny(buf *bytes.Buffer, v binco2.Any) error {
	raw, err := binco2.Encode(binco2.AnyBinco, v)
	if err != nil {
		return err
	}
	buf.Write(raw)
	return nil
}

const fallbackZeroTime = math.MinInt64

func encodeFallbackTime(t time.Time) int64 {
	if t.IsZero() {
		return fallbackZeroTime
	}
	return t.UnixNano()
}

func decodeFallbackTime(n int64) time.Time {
	if n == fallbackZeroTime {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

// typeFingerprint hashes the layout the fallback codec depends on: field order,
// field names, and the recursive shape of every field. A reordered or widened
// struct changes it, so a bucket written by another layout fails closed.
func typeFingerprint(t reflect.Type) string {
	h := sha256.New()
	h.Write([]byte(fallbackVersion))
	writeTypeFingerprint(h, t, 0)
	return hex.EncodeToString(h.Sum(nil))
}

func writeTypeFingerprint(h interface{ Write([]byte) (int, error) }, t reflect.Type, depth int) {
	if t == nil || depth > 64 {
		h.Write([]byte("?"))
		return
	}
	// The Go type name is deliberately not part of the fingerprint: the layout
	// is positional, so two types with the same field shape are wire-compatible
	// even when they are declared with different names.
	h.Write([]byte{byte(t.Kind())})
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array:
		writeTypeFingerprint(h, t.Elem(), depth+1)
	case reflect.Map:
		writeTypeFingerprint(h, t.Key(), depth+1)
		writeTypeFingerprint(h, t.Elem(), depth+1)
	case reflect.Struct:
		if t == reflect.TypeFor[time.Time]() {
			h.Write([]byte("time"))
			return
		}
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if field.PkgPath != "" {
				continue
			}
			h.Write([]byte(field.Name))
			writeTypeFingerprint(h, field.Type, depth+1)
		}
	}
}

// compile-time assertions that the union codec keeps its interface.
var (
	_ binco.Serializer[binco2.Any] = binco2.AnyBinco
	_                              = values.String
	_                              = varint.Int
)
