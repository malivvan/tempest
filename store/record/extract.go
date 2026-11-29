package record

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"github.com/malivvan/tempest/store/record/index"
	bolt "go.etcd.io/bbolt"
)

// DB tags
const (
	tagID        = "id"
	tagIdx       = "index"
	tagUniqueIdx = "unique"
	tagInline    = "inline"
	tagIncrement = "increment"
	indexPrefix  = "__tempest_index_"
)

type fieldConfig struct {
	Name           string
	Index          string
	IsZero         bool
	IsID           bool
	Increment      bool
	IncrementStart int64
	IsInteger      bool
	Value          *reflect.Value
	ForceUpdate    bool

	// Ref names the bucket whose record this field references, and OnDelete
	// selects what happens when that record is deleted: "restrict" (the
	// default) or "cascade". See references.go.
	Ref      string
	OnDelete string
}

// structConfig is a structure gathering all the relevant informations about a model
type structConfig struct {
	Name        string
	Fingerprint string
	Fields      map[string]*fieldConfig
	ID          *fieldConfig
}

// bucketName resolves the bucket name for a data value.
// If the value implements BucketNamer, that name is returned.
// Otherwise the type's static name is used.
func bucketName(data interface{}) string {
	v := reflect.ValueOf(data)
	if v.IsValid() {
		if bn, ok := data.(BucketNamer); ok {
			return bn.TempestBucketName()
		}
		if v.Kind() == reflect.Pointer && !v.IsNil() {
			return bucketNameFromValue(&v)
		}
	}
	return reflect.Indirect(v).Type().Name()
}

// bucketNameFromValue resolves the bucket name from a reflect.Value.
func bucketNameFromValue(v *reflect.Value) string {
	if v.Kind() == reflect.Pointer {
		if !v.IsNil() && v.CanInterface() {
			if bn, ok := v.Interface().(BucketNamer); ok {
				return bn.TempestBucketName()
			}
		}
		e := v.Elem()
		v = &e
	}
	if v.CanInterface() {
		if bn, ok := v.Interface().(BucketNamer); ok {
			return bn.TempestBucketName()
		}
	}
	if v.CanAddr() {
		if bn, ok := v.Addr().Interface().(BucketNamer); ok {
			return bn.TempestBucketName()
		}
	}
	return v.Type().Name()
}

// structMeta is the static, per-type part of a structConfig. It is cached so
// tags are parsed once per type instead of once per operation.
type structMeta struct {
	fields map[string]*fieldMeta
	id     *fieldMeta
}

type fieldMeta struct {
	name           string
	index          string
	isID           bool
	increment      bool
	incrementStart int64
	isInteger      bool
	ref            string
	onDelete       string
	// path locates the field inside the struct (supporting promoted fields).
	path []int
}

// structMetaCache maps reflect.Type to *structMeta.
var structMetaCache sync.Map

func extract(s *reflect.Value, mi ...*structConfig) (*structConfig, error) {
	nameSrc := *s
	if s.Kind() == reflect.Pointer {
		e := s.Elem()
		s = &e
	}
	if s.Kind() != reflect.Struct {
		return nil, ErrBadType
	}

	typ := s.Type()

	if len(mi) > 0 {
		// Inline recursion: merge the nested fields into the parent config.
		if err := extractFields(s, mi[0], true); err != nil {
			return nil, err
		}
		return mi[0], nil
	}

	if cached, ok := structMetaCache.Load(typ); ok {
		if m, ok := cached.(*structMeta); ok && m != nil {
			return m.bind(s, &nameSrc), nil
		}
	}

	m := &structConfig{Fields: make(map[string]*fieldConfig)}
	m.Name = bucketNameFromValue(&nameSrc)
	m.Fingerprint = typeFingerprint(typ)
	if err := extractFields(s, m, false); err != nil {
		return nil, err
	}

	if m.ID == nil {
		return nil, ErrNoID
	}

	if cacheableType(typ) {
		if meta := makeStructMeta(typ, m); meta != nil {
			structMetaCache.Store(typ, meta)
		}
	}

	return m, nil
}

// extractFields walks the exported fields of s and merges them into m.
func extractFields(s *reflect.Value, m *structConfig, isChild bool) error {
	typ := s.Type()
	numFields := s.NumField()
	for i := 0; i < numFields; i++ {
		field := typ.Field(i)
		value := s.Field(i)

		if field.PkgPath != "" {
			continue
		}

		if err := extractField(&value, &field, m, isChild); err != nil {
			return err
		}
	}
	return nil
}

// bind builds a per-call structConfig from cached metadata, binding every
// field to the corresponding value of s and refreshing the dynamic parts.
func (m *structMeta) bind(s *reflect.Value, nameSrc *reflect.Value) *structConfig {
	cfg := &structConfig{
		Name:        bucketNameFromValue(nameSrc),
		Fingerprint: typeFingerprint(s.Type()),
		Fields:      make(map[string]*fieldConfig, len(m.fields)),
	}

	for name, fm := range m.fields {
		v := s.FieldByIndex(fm.path)
		fc := &fieldConfig{
			Name:           fm.name,
			Index:          fm.index,
			IsID:           fm.isID,
			Increment:      fm.increment,
			IncrementStart: fm.incrementStart,
			IsInteger:      fm.isInteger,
			Ref:            fm.ref,
			OnDelete:       fm.onDelete,
			Value:          &v,
		}
		fc.IsZero = v.IsZero()
		cfg.Fields[name] = fc
		if fm == m.id {
			cfg.ID = fc
		}
	}

	return cfg
}

// makeStructMeta converts a freshly extracted config into static metadata.
// It returns nil when a field cannot be addressed by an index path, in which
// case the config stays on the uncached path.
func makeStructMeta(typ reflect.Type, cfg *structConfig) *structMeta {
	meta := &structMeta{fields: make(map[string]*fieldMeta, len(cfg.Fields))}

	for name, fc := range cfg.Fields {
		sf, ok := typ.FieldByName(name)
		if !ok || len(sf.Index) == 0 {
			return nil
		}
		meta.fields[name] = &fieldMeta{
			name:           fc.Name,
			index:          fc.Index,
			isID:           fc.IsID,
			increment:      fc.Increment,
			incrementStart: fc.IncrementStart,
			isInteger:      fc.IsInteger,
			ref:            fc.Ref,
			onDelete:       fc.OnDelete,
			path:           sf.Index,
		}
	}

	if cfg.ID != nil {
		meta.id = meta.fields[cfg.ID.Name]
		if meta.id == nil {
			return nil
		}
	}

	return meta
}

// cacheableType reports whether the static field set of typ is independent of
// the concrete value. Inline pointer fields are skipped when nil by the
// dynamic extractor, so types containing them are not cached.
func cacheableType(typ reflect.Type) bool {
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if !strings.Contains(f.Tag.Get("tempest"), tagInline) {
			continue
		}
		if f.Type.Kind() == reflect.Pointer {
			return false
		}
		if f.Type.Kind() == reflect.Struct && !cacheableType(f.Type) {
			return false
		}
	}
	return true
}

func extractField(value *reflect.Value, field *reflect.StructField, m *structConfig, isChild bool) error {
	var f *fieldConfig
	var err error

	tag := field.Tag.Get("tempest")
	if tag != "" {
		f = &fieldConfig{
			Name:           field.Name,
			IsZero:         isZero(value),
			IsInteger:      isInteger(value),
			Value:          value,
			IncrementStart: 1,
		}

		tags := strings.Split(tag, ",")

		for _, tag := range tags {
			switch tag {
			case tagID:
				f.IsID = true
				fallthrough
			case tagUniqueIdx, tagIdx:
				f.Index = tag
			case tagInline:
				if value.Kind() == reflect.Pointer {
					e := value.Elem()
					value = &e
				}
				if value.Kind() == reflect.Struct {
					a := value.Addr()
					_, err := extract(&a, m)
					if err != nil {
						return err
					}
				}
				// we don't need to save this field
				return nil
			default:
				switch {
				case strings.HasPrefix(tag, "ref="):
					target := strings.TrimPrefix(tag, "ref=")
					if target == "" {
						return ErrUnknownTag
					}
					f.Ref = target
					if f.Index == "" {
						// Referencing fields are looked up during cascades, so
						// index them automatically.
						f.Index = tagIdx
					}
				case strings.HasPrefix(tag, "ondelete="):
					switch strings.TrimPrefix(tag, "ondelete=") {
					case "cascade", "restrict":
						f.OnDelete = strings.TrimPrefix(tag, "ondelete=")
					default:
						return ErrUnknownTag
					}
				case strings.HasPrefix(tag, tagIncrement):
					f.Increment = true
					parts := strings.Split(tag, "=")
					if parts[0] != tagIncrement {
						return ErrUnknownTag
					}
					if len(parts) > 1 {
						f.IncrementStart, err = strconv.ParseInt(parts[1], 0, 64)
						if err != nil {
							return err
						}
					}
				default:
					return ErrUnknownTag
				}
			}
		}

		if f.OnDelete != "" && f.Ref == "" {
			return ErrUnknownTag
		}

		if _, ok := m.Fields[f.Name]; !ok || !isChild {
			m.Fields[f.Name] = f
		}
	}

	if m.ID == nil && f != nil && f.IsID {
		m.ID = f
	}

	// the field is named ID and no ID field has been detected before
	if m.ID == nil && field.Name == "ID" {
		if f == nil {
			f = &fieldConfig{
				Index:          tagID,
				Name:           field.Name,
				IsZero:         isZero(value),
				IsInteger:      isInteger(value),
				IsID:           true,
				Value:          value,
				IncrementStart: 1,
			}
			m.Fields[field.Name] = f
		} else {
			// A tagged ID (for example `tempest:"increment"`) is still the
			// primary key: make it addressable by the direct key path.
			f.IsID = true
			f.Index = tagID
		}
		m.ID = f
	}

	return nil
}

// refresh recomputes the dynamic (value-dependent) part of a config whose
// Value pointers alias a record that was decoded in place.
func (m *structConfig) refresh() {
	for _, f := range m.Fields {
		if f.Value != nil && f.Value.IsValid() {
			f.IsZero = isZero(f.Value)
		}
	}
}

func extractSingleField(ref *reflect.Value, fieldName string) (*structConfig, error) {
	cfg := &structConfig{Fields: make(map[string]*fieldConfig)}

	if f, ok := ref.Type().FieldByName(fieldName); ok && f.PkgPath == "" {
		v := ref.FieldByName(fieldName)
		if err := extractField(&v, &f, cfg, false); err != nil {
			return nil, err
		}
		return cfg, nil
	}

	// Promoted fields of a named inline struct are not reachable through
	// reflect.Type.FieldByName; resolve them through the flattened field set.
	full := &structConfig{Fields: make(map[string]*fieldConfig)}
	if err := extractFields(ref, full, false); err != nil {
		return nil, err
	}
	fc, ok := full.Fields[fieldName]
	if !ok {
		return nil, fmt.Errorf("field %s not found", fieldName)
	}
	cfg.Fields[fieldName] = fc
	return cfg, nil
}

func getIndex(bucket *bolt.Bucket, idxKind string, fieldName string) (index.Index, error) {
	var idx index.Index
	var err error

	name := []byte(indexPrefix + fieldName)

	switch idxKind {
	case tagID:
		idx, err = index.NewIDIndex(bucket, name)
	case tagUniqueIdx:
		idx, err = index.NewUniqueIndex(bucket, name)
	case tagIdx:
		if bucket.Writable() {
			idx, err = index.NewListIndex(bucket, name)
		} else {
			// Read paths only need the value bucket; defer the IDs bucket.
			idx, err = index.NewListIndexRead(bucket, name)
		}
	default:
		err = ErrIdxNotFound
	}

	return idx, err
}

// resolveIndexes opens every index handle a config needs, once, so callers
// that touch several indexed fields (or several records) do not re-open the
// same buckets per field and per record.
func resolveIndexes(bucket *bolt.Bucket, cfg *structConfig) (map[string]index.Index, error) {
	indexes := make(map[string]index.Index, len(cfg.Fields))
	for fieldName, fieldCfg := range cfg.Fields {
		if fieldCfg.Index == "" {
			continue
		}
		idx, err := getIndex(bucket, fieldCfg.Index, fieldName)
		if err != nil {
			return nil, err
		}
		indexes[fieldName] = idx
	}
	return indexes, nil
}

func isZero(v *reflect.Value) bool {
	if v == nil || !v.IsValid() {
		return true
	}
	return v.IsZero()
}

func isInteger(v *reflect.Value) bool {
	return v != nil && v.Kind() >= reflect.Int && v.Kind() <= reflect.Uint64
}
