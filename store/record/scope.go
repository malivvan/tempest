package record

import (
	"context"
	"errors"
	"fmt"
	"github.com/malivvan/tempest/internal"
	"reflect"

	bolt "go.etcd.io/bbolt"
)

// Visibility controls who may read a scoped record. It is the same type every
// tempest store uses, so one context scope applies to all of them.
type Visibility = internal.Visibility

// Visibility values: private (the default) for the writing subject only,
// shared for every subject of the tenant, tenant for every reader of the
// tenant.
const (
	VisibilityPrivate = internal.Private
	VisibilityShared  = internal.Shared
	VisibilityTenant  = internal.Tenant
)

// ParseVisibility reads the persisted form of a visibility.
func ParseVisibility(s string) (Visibility, error) { return internal.Parse(s) }

// Scope is the ownership carried by a context. Tenant is required; Subject
// identifies the writing or reading principal and may be empty for a
// tenant-level reader.
type Scope = internal.Scope

// WithScope returns a context carrying s. The record store stamps writes and
// filters reads with it; the root package binds the same scope to every
// sub-store so one write shares one scope.
func WithScope(ctx context.Context, s Scope) context.Context { return internal.With(ctx, s) }

// ScopeFrom recovers the scope carried by ctx.
func ScopeFrom(ctx context.Context) (Scope, bool) { return internal.From(ctx) }

// ScopeFields names the struct fields that carry the scope on every mapped
// type. A zero ScopeFields disables scoping and leaves the store
// byte-identical to a build without it.
//
// The fields must exist on every type stored through the scoped store, must be
// strings, and are filled from the context scope on write. Reads compare them
// against the reading scope before a record is ever returned.
type ScopeFields struct {
	Tenant  string
	Subject string
	Visible string
}

// Enabled reports whether the fields configure scoping.
func (f ScopeFields) Enabled() bool {
	return f.Tenant != "" || f.Subject != "" || f.Visible != ""
}

// Validate reports whether the field selection is usable: either all three
// names are set (and distinct) or none is.
func (f ScopeFields) Validate() error {
	if !f.Enabled() {
		return nil
	}
	if f.Tenant == "" || f.Subject == "" || f.Visible == "" {
		return fmt.Errorf("%w: scope fields need tenant, subject and visible names", ErrInvalidConfig)
	}
	if f.Tenant == f.Subject || f.Tenant == f.Visible || f.Subject == f.Visible {
		return fmt.Errorf("%w: scope field names must be distinct", ErrInvalidConfig)
	}
	return nil
}

// scopeFieldNames returns the configured field names in a stable order.
func (f ScopeFields) scopeFieldNames() [3]string {
	return [3]string{f.Tenant, f.Subject, f.Visible}
}

// checkScopeConfigured fails closed when the store persisted the scope
// capability but was opened without ScopeFields: without the field names the
// reads could not be filtered, so serving data would leak rows across tenants.
func (s *Store) checkScopeConfigured() error {
	if s == nil || s.scoped {
		return nil
	}
	if s.caps&CapScope != 0 {
		return fmt.Errorf("%w: store was written with scoping; set Config.ScopeFields", ErrScopeRequired)
	}
	return nil
}

// scopeGate returns the scope for a scoped operation. An opted-in store without
// a context scope fails closed instead of returning every tenant's rows.
func (n *node) scopeGate(ctx context.Context) (Scope, error) {
	if n == nil || n.s == nil || !n.s.scoped {
		return Scope{}, nil
	}
	return internal.Require(ctx)
}

// scopePaths resolves the configured scope fields on typ once and caches the
// result with the other struct-field paths.
func (f ScopeFields) scopePaths(typ reflect.Type) ([3][]int, error) {
	var out [3][]int
	for i, name := range f.scopeFieldNames() {
		path, ok := fieldPathFor(typ, name)
		if !ok {
			return out, fmt.Errorf("%w: scope field %q is not a field of %s", ErrScopeConfig, name, typ)
		}
		out[i] = path
	}
	return out, nil
}

// fieldString reads a string through a cached field path.
func fieldString(v reflect.Value, path []int) (string, error) {
	f, err := v.FieldByIndexErr(path)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrScopeConfig, err)
	}
	if f.Kind() != reflect.String {
		return "", fmt.Errorf("%w: scope field %s is %s, not a string", ErrScopeConfig, f.Type(), f.Kind())
	}
	return f.String(), nil
}

// scopeOf reads the persisted scope of a record value. A record whose type
// lacks the configured fields fails with ErrScopeConfig rather than being
// treated as unscoped, which would leak it.
func (n *node) scopeOf(v reflect.Value) (internal.Values, error) {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return internal.Values{}, fmt.Errorf("%w: nil record", ErrScopeConfig)
		}
		v = v.Elem()
	}
	paths, err := n.s.scopeFields.scopePaths(v.Type())
	if err != nil {
		return internal.Values{}, err
	}
	var out internal.Values
	if out.Tenant, err = fieldString(v, paths[0]); err != nil {
		return internal.Values{}, err
	}
	if out.Subject, err = fieldString(v, paths[1]); err != nil {
		return internal.Values{}, err
	}
	if out.Visible, err = fieldString(v, paths[2]); err != nil {
		return internal.Values{}, err
	}
	return out, nil
}

// visibleTo applies the scope predicate to a decoded record. It is the single
// read gate shared by every query path, so a new read path cannot forget it.
func (n *node) visibleTo(sc Scope, v reflect.Value) (bool, error) {
	stored, err := n.scopeOf(v)
	if err != nil {
		return false, err
	}
	return stored.Readable(sc), nil
}

// scopeExcluded is the sentinel sorter.filter and the direct read paths return
// when a record exists but belongs to another scope.
var errScopeExcluded = errors.New("record: excluded by scope")

// stampScope fills the configured scope fields on a record about to be written.
// Ownership is set from the writing scope on create and preserved on update, so
// a caller cannot move a record to another tenant or subject by supplying
// fields. A write over an existing record the caller cannot read is refused.
func (n *node) stampScope(ctx context.Context, bucket *bolt.Bucket, id []byte, data any) error {
	if n == nil || n.s == nil || !n.s.scoped {
		return nil
	}
	sc, err := n.scopeGate(ctx)
	if err != nil {
		return err
	}

	ref := reflect.ValueOf(data)
	if ref.Kind() == reflect.Pointer {
		if ref.IsNil() {
			return fmt.Errorf("%w: nil record", ErrScopeConfig)
		}
		ref = ref.Elem()
	}
	paths, err := n.s.scopeFields.scopePaths(ref.Type())
	if err != nil {
		return err
	}

	stored := sc.Values()
	if raw := bucket.Get(id); raw != nil {
		// An existing record keeps its owner: a write must not silently move a
		// row across tenants, and a caller that cannot read it must not
		// overwrite it.
		existing := reflect.New(ref.Type())
		if err := n.unmarshal(raw, existing.Interface()); err != nil {
			return err
		}
		prev, err := n.scopeOf(existing)
		if err != nil {
			return err
		}
		if !prev.Readable(sc) {
			return fmt.Errorf("%w: record belongs to another scope", ErrScopeDenied)
		}
		stored = prev
	}

	for i, name := range n.s.scopeFields.scopeFieldNames() {
		f := ref.FieldByIndex(paths[i])
		if f.Kind() != reflect.String {
			return fmt.Errorf("%w: scope field %s is %s, not a string", ErrScopeConfig, name, f.Kind())
		}
		f.SetString([3]string{stored.Tenant, stored.Subject, stored.Visible}[i])
	}
	return nil
}
