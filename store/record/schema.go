package record

import (
	"context"
	"errors"
	"fmt"
	"reflect"
)

// ErrSchemaInvalid reports a record that violates its registered TypeSchema.
var ErrSchemaInvalid = errors.New("record: schema violation")

// ErrInvalidTypeSchema reports a malformed TypeSchema at open.
var ErrInvalidTypeSchema = errors.New("record: invalid type schema")

// TypeSchema describes the shape and migration history of one mapped type.
type TypeSchema struct {
	// Type is a sample value or pointer of the mapped struct. Its bucket name
	// selects the schema.
	Type any
	// Required lists fields that must be non-zero.
	Required []string
	// Enums restricts fields to the listed string values.
	Enums map[string][]string
	// Defaults are applied to zero-valued fields before validation.
	Defaults map[string]any
}

// WithSchema returns a copy of the config with one TypeSchema registered.
func (c Config) WithSchema(schema TypeSchema) Config {
	next := c
	next.Schemas = append(append([]TypeSchema(nil), c.Schemas...), schema)
	return next
}

type compiledSchema struct {
	spec TypeSchema
	name string
	typ  reflect.Type
}

func compileSchema(schema TypeSchema) (*compiledSchema, error) {
	if schema.Type == nil {
		return nil, fmt.Errorf("%w: Type is required", ErrInvalidTypeSchema)
	}
	typ := reflect.TypeOf(schema.Type)
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct {
		return nil, fmt.Errorf("%w: Type must be a struct or pointer to struct", ErrInvalidTypeSchema)
	}
	name := bucketName(schema.Type)
	if name == "" {
		return nil, fmt.Errorf("%w: Type has no bucket name", ErrInvalidTypeSchema)
	}
	for _, field := range schema.Required {
		if _, ok := typ.FieldByName(field); !ok {
			return nil, fmt.Errorf("%w: %s has no field %q", ErrInvalidTypeSchema, name, field)
		}
	}
	for field := range schema.Enums {
		if _, ok := typ.FieldByName(field); !ok {
			return nil, fmt.Errorf("%w: %s has no field %q", ErrInvalidTypeSchema, name, field)
		}
	}
	for field, value := range schema.Defaults {
		sf, ok := typ.FieldByName(field)
		if !ok {
			return nil, fmt.Errorf("%w: %s has no field %q", ErrInvalidTypeSchema, name, field)
		}
		if value == nil {
			continue
		}
		if !reflect.TypeOf(value).AssignableTo(sf.Type) {
			return nil, fmt.Errorf("%w: default for %s.%s is %T, field is %s", ErrInvalidTypeSchema, name, field, value, sf.Type)
		}
	}
	return &compiledSchema{spec: schema, name: name, typ: typ}, nil
}

func (s *Store) compileSchemas() error {
	if len(s.schemas) > 0 {
		return nil
	}
	s.schemas = make(map[string]*compiledSchema, len(s.cfgSchemas))
	for _, schema := range s.cfgSchemas {
		compiled, err := compileSchema(schema)
		if err != nil {
			return err
		}
		s.schemas[compiled.name] = compiled
	}
	return nil
}

func (s *Store) schemaFor(name string) *compiledSchema {
	if s == nil || len(s.schemas) == 0 {
		return nil
	}
	return s.schemas[name]
}

// structValue resolves data to a settable struct value.
func structValue(data any) (reflect.Value, error) {
	v := reflect.ValueOf(data)
	if !v.IsValid() {
		return reflect.Value{}, ErrBadType
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}, ErrBadType
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return reflect.Value{}, ErrBadType
	}
	return v, nil
}

// applyDefaults fills zero-valued fields from the schema defaults.
func (c *compiledSchema) applyDefaults(data any) error {
	if len(c.spec.Defaults) == 0 {
		return nil
	}
	v, err := structValue(data)
	if err != nil {
		return err
	}
	for field, value := range c.spec.Defaults {
		fv := v.FieldByName(field)
		if !fv.IsValid() || !fv.CanSet() || !fv.IsZero() || value == nil {
			continue
		}
		rv := reflect.ValueOf(value)
		if !rv.Type().AssignableTo(fv.Type()) {
			return fmt.Errorf("%w: default for %s.%s is %T", ErrSchemaInvalid, c.name, field, value)
		}
		fv.Set(rv)
	}
	return nil
}

// validate checks required fields and enums directly on the struct.
func (c *compiledSchema) validate(data any) error {
	v, err := structValue(data)
	if err != nil {
		return err
	}
	for _, field := range c.spec.Required {
		fv := v.FieldByName(field)
		if !fv.IsValid() || fv.IsZero() {
			return fmt.Errorf("%w: %s.%s is required", ErrSchemaInvalid, c.name, field)
		}
	}
	for field, allowed := range c.spec.Enums {
		fv := v.FieldByName(field)
		if !fv.IsValid() || fv.IsZero() {
			continue
		}
		value := fmt.Sprint(fv.Interface())
		found := false
		for _, candidate := range allowed {
			if value == candidate {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%w: %s.%s is %q, allowed %v", ErrSchemaInvalid, c.name, field, value, allowed)
		}
	}
	return nil
}

// Validate checks data against its registered schema without writing.
func (n *node) Validate(ctx context.Context, data any) error {
	if err := checkContext(ctx); err != nil {
		return wrapError("validate", err)
	}
	if schema := n.s.schemaFor(bucketName(data)); schema != nil {
		if err := schema.validate(data); err != nil {
			return wrapError("validate", err)
		}
	}
	return nil
}
