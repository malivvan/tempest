package record

import (
	"fmt"
	"reflect"
	"strings"
)

// unmarshalProjected decodes the full record and zeroes every top-level field
// the projection did not request. binco serializers are positional, so there is
// no projection-aware decode; the full decode plus zeroing is the correct
// fallback and keeps the values of the requested fields.
func (n *node) unmarshalProjected(b []byte, v any) error {
	if err := n.ser.Unmarshal(b, v); err != nil {
		return err
	}
	dest := reflect.ValueOf(v)
	if !dest.IsValid() || dest.Kind() != reflect.Pointer || dest.IsNil() || dest.Elem().Kind() != reflect.Struct {
		return nil
	}
	elem := dest.Elem()
	typ := elem.Type()
	keep := make(map[string]struct{}, len(n.project))
	for _, name := range n.project {
		field, ok := projectedField(typ, name)
		if !ok {
			return fmt.Errorf("record: projected field %q does not exist", name)
		}
		keep[field.Name] = struct{}{}
	}
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath != "" {
			continue
		}
		if _, ok := keep[field.Name]; ok {
			continue
		}
		elem.Field(i).Set(reflect.Zero(field.Type))
	}
	return nil
}

// projectedField resolves a requested name to an exported struct field, by Go
// name or JSON tag.
func projectedField(typ reflect.Type, name string) (reflect.StructField, bool) {
	if name == "" || strings.Contains(name, ".") {
		return reflect.StructField{}, false
	}
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath != "" {
			continue
		}
		if field.Name == name || projectedFieldName(field) == name {
			return field, true
		}
	}
	return reflect.StructField{}, false
}

// projectedFieldName returns the JSON key for a struct field.
func projectedFieldName(field reflect.StructField) string {
	tag := field.Tag.Get("json")
	if tag == "-" {
		return ""
	}
	name := strings.Split(tag, ",")[0]
	if name != "" {
		return name
	}
	return field.Name
}
