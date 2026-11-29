package vector

import (
	"fmt"
	"sort"

	"github.com/malivvan/binco"
	"github.com/malivvan/binco/scalar"
	"github.com/malivvan/binco/values"
	"github.com/malivvan/binco/varint"
)

// The persisted vector format uses binco codecs for every value component. It
// stays positional and deterministic:
//
//	StoredPoint: string(ID) | vector | payload | uvarint(Version) | named
//	vector:      kind[1] | (dense floats | sorted sparse pairs)
//	payload:     uvarint(count) | (string(key) | 0x00 | 0x01 Value)...
//	named:       0x00 for none, 0x01 | uvarint(count) |
//	             (string(name) | vector)...
//	Value:       kind[1] | the field selected by kind
//
// Floats use the fixed-width little-endian codecs, map keys are sorted, and
// decoding requires the input to be consumed exactly.

var errCorruptPoint = fmt.Errorf("vector: corrupt stored point")

// ValueSchemaFingerprint identifies the wire layout of Value. The format is
// positional, so a layout change must change this value.
const ValueSchemaFingerprint = "6d1c8f5a2e9b7c4d3a0f1e2d3c4b5a69788796a5b4c3d2e1f00112233445566"

// StoredPointSchemaFingerprint identifies the wire layout of StoredPoint.
const StoredPointSchemaFingerprint = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f9"

// valueBinco serializes one payload value.
var valueBinco binco.Serializer[Value] = valueCodec{}

type valueCodec struct{}

func (valueCodec) Size(v Value) int {
	size := 1 // kind
	switch v.Kind {
	case KindNone:
		return size
	case KindString:
		return size + values.String.Size(v.StringValue)
	case KindInt:
		return size + varint.Int64.Size(v.IntValue)
	case KindDouble:
		return size + scalar.Float64.Size(v.DoubleValue)
	case KindBool:
		return size + 1
	case KindBytes, KindDynamic:
		return size + values.ByteSlice.Size(v.BytesValue)
	default:
		return size
	}
}

func (valueCodec) Marshal(v Value, bs []byte) int {
	bs[0] = byte(v.Kind)
	n := 1
	switch v.Kind {
	case KindNone:
		return n
	case KindString:
		return n + values.String.Marshal(v.StringValue, bs[n:])
	case KindInt:
		return n + varint.Int64.Marshal(v.IntValue, bs[n:])
	case KindDouble:
		return n + scalar.Float64.Marshal(v.DoubleValue, bs[n:])
	case KindBool:
		if v.BoolValue {
			bs[n] = 1
		} else {
			bs[n] = 0
		}
		return n + 1
	case KindBytes, KindDynamic:
		return n + values.ByteSlice.Marshal(v.BytesValue, bs[n:])
	default:
		return n
	}
}

func (valueCodec) Unmarshal(bs []byte) (v Value, n int, err error) {
	if len(bs) == 0 {
		return v, 0, fmt.Errorf("%w: truncated value", errCorruptPoint)
	}
	v.Kind = ValueKind(bs[0])
	n = 1
	var n1 int
	switch v.Kind {
	case KindNone:
		return v, n, nil
	case KindString:
		v.StringValue, n1, err = values.String.Unmarshal(bs[n:])
	case KindInt:
		v.IntValue, n1, err = varint.Int64.Unmarshal(bs[n:])
	case KindDouble:
		v.DoubleValue, n1, err = scalar.Float64.Unmarshal(bs[n:])
	case KindBool:
		if n >= len(bs) {
			return v, 0, fmt.Errorf("%w: truncated bool", errCorruptPoint)
		}
		switch bs[n] {
		case 0:
			v.BoolValue = false
		case 1:
			v.BoolValue = true
		default:
			return v, 0, fmt.Errorf("%w: invalid bool %d", errCorruptPoint, bs[n])
		}
		n1 = 1
	case KindBytes, KindDynamic:
		v.BytesValue, n1, err = values.ByteSlice.Unmarshal(bs[n:])
	default:
		return v, 0, fmt.Errorf("%w: unknown value kind %d", errCorruptPoint, v.Kind)
	}
	if err != nil {
		return v, 0, fmt.Errorf("%w: %v", errCorruptPoint, err)
	}
	return v, n + n1, nil
}

func (c valueCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// vectorBinco serializes one dense or sparse vector.
var vectorBinco binco.Serializer[Vector] = vectorCodec{}

type vectorCodec struct{}

const (
	vectorDense  byte = 0
	vectorSparse byte = 1
)

func sortedSparseKeys(v map[uint32]float32) []uint32 {
	keys := make([]uint32, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	return keys
}

func (vectorCodec) Size(v Vector) int {
	if len(v.Sparse) > 0 {
		size := 1 + varint.Uint64.Size(uint64(len(v.Sparse)))
		for _, k := range sortedSparseKeys(v.Sparse) {
			size += varint.Uint64.Size(uint64(k)) + scalar.Float32.Size(0)
		}
		return size
	}
	return 1 + varint.Uint64.Size(uint64(len(v.Dense))) + len(v.Dense)*scalar.Float32.Size(0)
}

func (vectorCodec) Marshal(v Vector, bs []byte) int {
	if len(v.Sparse) > 0 {
		bs[0] = vectorSparse
		n := 1
		n += varint.Uint64.Marshal(uint64(len(v.Sparse)), bs[n:])
		for _, k := range sortedSparseKeys(v.Sparse) {
			n += varint.Uint64.Marshal(uint64(k), bs[n:])
			n += scalar.Float32.Marshal(v.Sparse[k], bs[n:])
		}
		return n
	}
	bs[0] = vectorDense
	n := 1
	n += varint.Uint64.Marshal(uint64(len(v.Dense)), bs[n:])
	for _, x := range v.Dense {
		n += scalar.Float32.Marshal(x, bs[n:])
	}
	return n
}

func (vectorCodec) Unmarshal(bs []byte) (v Vector, n int, err error) {
	if len(bs) == 0 {
		return v, 0, fmt.Errorf("%w: truncated vector", errCorruptPoint)
	}
	kind := bs[0]
	n = 1
	switch kind {
	case vectorDense:
		count, n1, err := varint.Uint64.Unmarshal(bs[n:])
		if err != nil {
			return v, 0, fmt.Errorf("%w: %v", errCorruptPoint, err)
		}
		n += n1
		if count > uint64(len(bs)-n)/uint64(scalar.Float32.Size(0)) {
			return v, 0, fmt.Errorf("%w: vector count %d exceeds input", errCorruptPoint, count)
		}
		if count > 0 {
			v.Dense = make([]float32, count)
			for i := range v.Dense {
				v.Dense[i], n1, err = scalar.Float32.Unmarshal(bs[n:])
				if err != nil {
					return v, 0, fmt.Errorf("%w: %v", errCorruptPoint, err)
				}
				n += n1
			}
		}
		return v, n, nil
	case vectorSparse:
		count, n1, err := varint.Uint64.Unmarshal(bs[n:])
		if err != nil {
			return v, 0, fmt.Errorf("%w: %v", errCorruptPoint, err)
		}
		n += n1
		if count > uint64(len(bs)-n)/(uint64(varint.Uint64.Size(0))+uint64(scalar.Float32.Size(0))) {
			return v, 0, fmt.Errorf("%w: sparse count %d exceeds input", errCorruptPoint, count)
		}
		if count > 0 {
			v.Sparse = make(map[uint32]float32, count)
			for i := uint64(0); i < count; i++ {
				idx, n1, err := varint.Uint64.Unmarshal(bs[n:])
				if err != nil {
					return v, 0, fmt.Errorf("%w: %v", errCorruptPoint, err)
				}
				n += n1
				weight, n1, err := scalar.Float32.Unmarshal(bs[n:])
				if err != nil {
					return v, 0, fmt.Errorf("%w: %v", errCorruptPoint, err)
				}
				n += n1
				v.Sparse[uint32(idx)] = weight
			}
		}
		return v, n, nil
	default:
		return v, 0, fmt.Errorf("%w: unknown vector kind %d", errCorruptPoint, kind)
	}
}

func (c vectorCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// storedPointBinco serializes one persisted point.
var storedPointBinco binco.Serializer[StoredPoint] = storedPointCodec{}

type storedPointCodec struct{}

func sortedPayloadKeys(v map[string]*Value) []string {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedNamedKeys(v map[string]Vector) []string {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (storedPointCodec) Size(v StoredPoint) int {
	size := values.String.Size(v.ID)
	size += varint.Uint64.Size(uint64(len(v.Vector))) + len(v.Vector)*scalar.Float32.Size(0)
	size += varint.Uint64.Size(uint64(len(v.Payload)))
	for _, k := range sortedPayloadKeys(v.Payload) {
		size += values.String.Size(k) + 1
		if val := v.Payload[k]; val != nil {
			size += valueBinco.Size(*val)
		}
	}
	size += varint.Uint64.Size(v.Version)
	if len(v.Named) == 0 {
		return size + 1
	}
	size += 1 + varint.Uint64.Size(uint64(len(v.Named)))
	for _, name := range sortedNamedKeys(v.Named) {
		size += values.String.Size(name) + vectorBinco.Size(v.Named[name])
	}
	return size
}

func (storedPointCodec) Marshal(v StoredPoint, bs []byte) int {
	n := values.String.Marshal(v.ID, bs)
	n += varint.Uint64.Marshal(uint64(len(v.Vector)), bs[n:])
	for _, x := range v.Vector {
		n += scalar.Float32.Marshal(x, bs[n:])
	}
	keys := sortedPayloadKeys(v.Payload)
	n += varint.Uint64.Marshal(uint64(len(keys)), bs[n:])
	for _, k := range keys {
		n += values.String.Marshal(k, bs[n:])
		if val := v.Payload[k]; val != nil {
			bs[n] = 1
			n++
			n += valueBinco.Marshal(*val, bs[n:])
			continue
		}
		bs[n] = 0
		n++
	}
	n += varint.Uint64.Marshal(v.Version, bs[n:])
	if len(v.Named) == 0 {
		bs[n] = 0
		return n + 1
	}
	bs[n] = 1
	n++
	names := sortedNamedKeys(v.Named)
	n += varint.Uint64.Marshal(uint64(len(names)), bs[n:])
	for _, name := range names {
		n += values.String.Marshal(name, bs[n:])
		n += vectorBinco.Marshal(v.Named[name], bs[n:])
	}
	return n
}

func (storedPointCodec) Unmarshal(bs []byte) (v StoredPoint, n int, err error) {
	if v.ID, n, err = values.String.Unmarshal(bs); err != nil {
		return v, 0, fmt.Errorf("%w: %v", errCorruptPoint, err)
	}
	count, n1, err := varint.Uint64.Unmarshal(bs[n:])
	if err != nil {
		return v, 0, fmt.Errorf("%w: %v", errCorruptPoint, err)
	}
	n += n1
	if count > uint64(len(bs)-n)/uint64(scalar.Float32.Size(0)) {
		return v, 0, fmt.Errorf("%w: vector count %d exceeds input", errCorruptPoint, count)
	}
	if count > 0 {
		v.Vector = make([]float32, count)
		for i := range v.Vector {
			v.Vector[i], n1, err = scalar.Float32.Unmarshal(bs[n:])
			if err != nil {
				return v, 0, fmt.Errorf("%w: %v", errCorruptPoint, err)
			}
			n += n1
		}
	}
	pcount, n1, err := varint.Uint64.Unmarshal(bs[n:])
	if err != nil {
		return v, 0, fmt.Errorf("%w: %v", errCorruptPoint, err)
	}
	n += n1
	if pcount > uint64(len(bs)-n) {
		return v, 0, fmt.Errorf("%w: payload count %d exceeds input", errCorruptPoint, pcount)
	}
	if pcount > 0 {
		v.Payload = make(map[string]*Value, pcount)
		for i := uint64(0); i < pcount; i++ {
			key, n1, err := values.String.Unmarshal(bs[n:])
			if err != nil {
				return v, 0, fmt.Errorf("%w: %v", errCorruptPoint, err)
			}
			n += n1
			if n >= len(bs) {
				return v, 0, fmt.Errorf("%w: truncated payload marker", errCorruptPoint)
			}
			present := bs[n]
			n++
			switch present {
			case 0:
				v.Payload[key] = nil
			case 1:
				val, n1, err := valueBinco.Unmarshal(bs[n:])
				if err != nil {
					return v, 0, err
				}
				n += n1
				v.Payload[key] = &val
			default:
				return v, 0, fmt.Errorf("%w: invalid payload marker %d", errCorruptPoint, present)
			}
		}
	}
	if v.Version, n1, err = varint.Uint64.Unmarshal(bs[n:]); err != nil {
		return v, 0, fmt.Errorf("%w: %v", errCorruptPoint, err)
	}
	n += n1
	if n >= len(bs) {
		return v, 0, fmt.Errorf("%w: missing named-vector marker", errCorruptPoint)
	}
	present := bs[n]
	n++
	switch present {
	case 0:
		return v, n, nil
	case 1:
	default:
		return v, 0, fmt.Errorf("%w: invalid named-vector marker %d", errCorruptPoint, present)
	}
	ncount, n1, err := varint.Uint64.Unmarshal(bs[n:])
	if err != nil {
		return v, 0, fmt.Errorf("%w: %v", errCorruptPoint, err)
	}
	n += n1
	if ncount > uint64(len(bs)-n) {
		return v, 0, fmt.Errorf("%w: named vector count %d exceeds input", errCorruptPoint, ncount)
	}
	if ncount > 0 {
		v.Named = make(map[string]Vector, ncount)
		for i := uint64(0); i < ncount; i++ {
			name, n1, err := values.String.Unmarshal(bs[n:])
			if err != nil {
				return v, 0, fmt.Errorf("%w: %v", errCorruptPoint, err)
			}
			n += n1
			vec, n1, err := vectorBinco.Unmarshal(bs[n:])
			if err != nil {
				return v, 0, err
			}
			n += n1
			v.Named[name] = vec
		}
	}
	return v, n, nil
}

func (c storedPointCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

func valueSize(v *Value) int {
	if v == nil {
		return 1
	}
	return valueBinco.Size(*v)
}

func appendValue(dst []byte, v Value) []byte {
	return append(dst, binco.Encode(valueBinco, v)...)
}

func decodeValue(data []byte) (Value, int, error) {
	return valueBinco.Unmarshal(data)
}

func storedPointSize(p StoredPoint) int {
	return storedPointBinco.Size(p)
}

func appendStoredPoint(dst []byte, p StoredPoint) []byte {
	return append(dst, encodeStoredPoint(p)...)
}

func encodeStoredPoint(p StoredPoint) []byte {
	return binco.Encode(storedPointBinco, p)
}

func encodePointsDigest(points []PointStruct) []byte {
	sorted := make([]PointStruct, len(points))
	copy(sorted, points)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })

	out := make([]byte, 0, len(sorted)*16)
	for i := range sorted {
		stored, err := toStoredPoint(&sorted[i])
		if err != nil {
			continue
		}
		out = appendStoredPoint(out, *stored)
	}
	return out
}

func decodeStoredPoint(data []byte) (StoredPoint, error) {
	p, err := binco.DecodeExact(storedPointBinco, data)
	if err != nil {
		return StoredPoint{}, fmt.Errorf("%w: %v", errCorruptPoint, err)
	}
	return p, nil
}
