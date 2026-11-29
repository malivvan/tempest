package vector

import "fmt"

// ValueKind identifies the active field in a Value.
type ValueKind uint8

const (
	// KindNone represents a nil or unset value.
	KindNone ValueKind = iota
	// KindString stores a string.
	KindString
	// KindInt stores an int64.
	KindInt
	// KindDouble stores a float64.
	KindDouble
	// KindBool stores a bool.
	KindBool
	// KindBytes stores a raw byte slice.
	KindBytes
	// KindDynamic stores a binco dynamic document (maps, slices and other
	// complex payload values).
	KindDynamic
)

// Value is a payload value. Only the field selected by Kind is meaningful.
type Value struct {
	Kind        ValueKind
	StringValue string
	IntValue    int64
	DoubleValue float64
	BoolValue   bool
	BytesValue  []byte
}

// GetStringValue returns the string value when Kind is KindString.
func (v *Value) GetStringValue() string {
	if v == nil || v.Kind != KindString {
		return ""
	}
	return v.StringValue
}

// GetIntValue returns the integer value when Kind is KindInt.
func (v *Value) GetIntValue() int64 {
	if v == nil || v.Kind != KindInt {
		return 0
	}
	return v.IntValue
}

// GetDoubleValue returns the float value when Kind is KindDouble.
func (v *Value) GetDoubleValue() float64 {
	if v == nil || v.Kind != KindDouble {
		return 0
	}
	return v.DoubleValue
}

// GetBoolValue returns the bool value when Kind is KindBool.
func (v *Value) GetBoolValue() bool {
	if v == nil || v.Kind != KindBool {
		return false
	}
	return v.BoolValue
}

// GetBytesValue returns the bytes value when Kind is KindBytes.
func (v *Value) GetBytesValue() []byte {
	if v == nil || v.Kind != KindBytes {
		return nil
	}
	return v.BytesValue
}

// KindJSON is the former name of KindDynamic, kept for source compatibility.
const KindJSON = KindDynamic

// GetJSONValue returns the dynamic document when Kind is KindDynamic.
func (v *Value) GetJSONValue() []byte {
	if v == nil || v.Kind != KindDynamic {
		return nil
	}
	return v.BytesValue
}

// StoredPoint is the persisted representation of a vector point.
type StoredPoint struct {
	ID      string
	Vector  []float32
	Payload map[string]*Value
	Version uint64
	// Named holds the additional named vectors of the point, sorted by name when
	// encoded. It is empty for a point that only has the default vector, whose
	// encoding is exactly the pre-existing layout.
	Named map[string]Vector
}

// defaultVectorName is the name the default vector is searched under. A caller
// may set Vectors["default"] instead of Vector; both describe the same vector.
const defaultVectorName = "default"

// defaultVector returns the point's default embedding, which may be set as
// Vector or as Vectors[defaultVectorName].
func (p *PointStruct) defaultVector() []float32 {
	if len(p.Vector) > 0 {
		return p.Vector
	}
	if def, ok := p.Vectors[defaultVectorName]; ok {
		return def.Dense
	}
	return p.Vector
}

// namedVectors returns the additional vectors of the point. It never modifies the
// point: the default vector lives in Vector (or Vectors["default"]) and a
// conflicting duplicate of it is rejected.
func (p *PointStruct) namedVectors() (map[string]Vector, error) {
	if len(p.Vectors) == 0 {
		return nil, nil
	}
	out := make(map[string]Vector, len(p.Vectors))
	for name, v := range p.Vectors {
		if name == defaultVectorName {
			if len(p.Vector) > 0 && len(v.Dense) > 0 && !sameDense(p.Vector, v.Dense) {
				return nil, fmt.Errorf("%w: point %s sets both Vector and Vectors[%q]", ErrInvalidConfig, p.ID, defaultVectorName)
			}
			if len(v.Sparse) > 0 {
				return nil, fmt.Errorf("%w: point %s stores the default vector as sparse", ErrInvalidConfig, p.ID)
			}
			continue
		}
		if name == "" {
			return nil, fmt.Errorf("%w: point %s has a vector with an empty name", ErrInvalidConfig, p.ID)
		}
		if reservedVectorName(name) {
			return nil, fmt.Errorf("%w: point %s uses the reserved vector name %q", ErrInvalidConfig, p.ID, name)
		}
		if len(v.Dense) == 0 && len(v.Sparse) == 0 {
			return nil, fmt.Errorf("%w: point %s has an empty vector %q", ErrInvalidConfig, p.ID, name)
		}
		if len(v.Dense) > 0 && len(v.Sparse) > 0 {
			return nil, fmt.Errorf("%w: point %s vector %q is both dense and sparse", ErrInvalidConfig, p.ID, name)
		}
		out[name] = v
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// reservedVectorName reports a name this package keeps for itself.
func reservedVectorName(name string) bool {
	return len(name) > 1 && name[0] == '_' && name[1] == '_'
}

// sameDense reports whether two dense vectors hold the same values.
func sameDense(a, b []float32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// clonePoint returns a copy of p that shares nothing mutable with it: the
// vector slice and the payload (including nested maps and slices) are deep
// duplicated so callers mutating a returned point cannot corrupt the index.
func clonePoint(p *PointStruct) PointStruct {
	cp := *p

	if p.Vector != nil {
		cp.Vector = make([]float32, len(p.Vector))
		copy(cp.Vector, p.Vector)
	}
	if p.Vectors != nil {
		cp.Vectors = make(map[string]Vector, len(p.Vectors))
		for name, v := range p.Vectors {
			cp.Vectors[name] = cloneVector(v)
		}
	}

	cp.Payload = clonePayload(p.Payload)
	return cp
}

// clonePayload deep-copies a payload map.
func clonePayload(p Payload) Payload {
	if p == nil {
		return nil
	}
	out := make(Payload, len(p))
	for k, v := range p {
		out[k] = deepCopyValue(v)
	}
	return out
}

// deepCopyValue copies the mutable container types a payload can hold. Scalar
// values are returned as-is.
func deepCopyValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, item := range t {
			out[k] = deepCopyValue(item)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = deepCopyValue(item)
		}
		return out
	case []string:
		return append([]string(nil), t...)
	case []int:
		return append([]int(nil), t...)
	case []int64:
		return append([]int64(nil), t...)
	case []float32:
		return append([]float32(nil), t...)
	case []float64:
		return append([]float64(nil), t...)
	case []byte:
		return append([]byte(nil), t...)
	default:
		return v
	}
}
