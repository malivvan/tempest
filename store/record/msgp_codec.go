package record

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/malivvan/tempest/internal/codec"
)

// msgpCodecName is the stable identifier stored in bucket metadata. It must not
// change: databases written by earlier versions record it.
const msgpCodecName = "msgp"

// MsgpCodec encodes and decodes entities with tempest's default encoding:
// MessagePack through the reflection encoder in internal/msgp, with map keys in
// sorted order so a value encodes deterministically and the `json` struct tag
// used as a field-name fallback.
//
// It is the codec tempest uses when Config.Codec is nil, not a hard-wired one:
// Config.Codec, Config.WithCodec and Node.WithCodec accept any Codec
// implementation, and the identifier the chosen codec reports is what
// __metadata records, so a store written with a different codec fails closed
// with ErrDifferentCodec instead of being decoded by the wrong one.
var MsgpCodec Codec = msgpCodec{}

// msgpCodec implements Codec on top of the shared MessagePack profile.
type msgpCodec struct{}

// Marshal encodes v.
func (msgpCodec) Marshal(v interface{}) ([]byte, error) {
	return codec.Marshal(v)
}

// Unmarshal decodes b into v.
func (msgpCodec) Unmarshal(b []byte, v interface{}) error {
	return codec.Unmarshal(b, v)
}

// Name returns the codec identifier stored in tempest metadata.
func (msgpCodec) Name() string {
	return msgpCodecName
}

// UnmarshalProjected decodes only the requested top-level fields.
func (msgpCodec) UnmarshalProjected(b []byte, fields []string, v any) error {
	var raw map[string]codec.RawMessage
	if err := codec.Unmarshal(b, &raw); err != nil {
		return err
	}
	dest := reflect.ValueOf(v)
	if !dest.IsValid() || dest.Kind() != reflect.Pointer || dest.IsNil() || dest.Elem().Kind() != reflect.Struct {
		// The caller expects a struct; decode the whole value instead of
		// guessing at a projection.
		return codec.Unmarshal(b, v)
	}
	elem := dest.Elem()
	elem.Set(reflect.Zero(elem.Type()))
	typ := elem.Type()

	for _, requested := range fields {
		field, ok := projectedFieldByName(typ, requested, msgpFieldName)
		if !ok {
			return fmt.Errorf("record: projected field %q does not exist", requested)
		}
		rawValue, ok := raw[msgpFieldName(field)]
		if !ok {
			continue // absent fields stay zero
		}
		target := elem.FieldByIndex(field.Index)
		if !target.CanAddr() {
			return fmt.Errorf("record: projected field %q is not settable", requested)
		}
		if err := codec.Unmarshal(rawValue, target.Addr().Interface()); err != nil {
			return err
		}
	}
	return nil
}

// msgpFieldName returns the encoded key for a struct field: the msgpack tag
// first, then the json tag, then the Go field name.
func msgpFieldName(field reflect.StructField) string {
	for _, tagName := range []string{"msgpack", "json"} {
		tag := field.Tag.Get(tagName)
		if tag == "-" {
			return ""
		}
		name := strings.Split(tag, ",")[0]
		if name != "" {
			return name
		}
	}
	return field.Name
}

// projectedFieldByName resolves a requested name to an exported struct field, by
// Go name or by the encoded key.
func projectedFieldByName(typ reflect.Type, name string, fieldName func(reflect.StructField) string) (reflect.StructField, bool) {
	if name == "" || strings.Contains(name, ".") {
		return reflect.StructField{}, false
	}
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath != "" {
			continue
		}
		if field.Name == name || fieldName(field) == name {
			return field, true
		}
	}
	return reflect.StructField{}, false
}
