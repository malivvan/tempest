// Package scope carries the ownership scope used by the tempest stores to stamp
// writes and filter reads.
//
// It is internal: the record store re-exports these types as its public API, and
// the other stores use them internally so a single context scope applies to
// every store without making the stores depend on each other.
package internal

import (
	"context"
	"errors"
	"fmt"
)

// Errors shared by every scoped store.
var (
	// ErrMissing is returned when a scoped store is used without a context
	// scope. It is the fail-closed default: an unscoped read would return every
	// tenant's rows.
	ErrMissing = errors.New("scope: missing scope in context")

	// ErrInvalid is returned for an unusable visibility or an empty tenant.
	ErrInvalid = errors.New("scope: invalid scope")

	// ErrDenied is returned when a write targets a record that belongs to
	// another scope.
	ErrDenied = errors.New("scope: record belongs to another scope")
)

// Visibility controls who may read a scoped record.
type Visibility int

const (
	// Private is readable only by the subject that wrote it, in the same
	// tenant. It is the zero value and the default.
	Private Visibility = iota

	// Shared is readable by every subject of the same tenant.
	Shared

	// Tenant is readable by every reader of the same tenant, including one that
	// declares a tenant but no subject. It is never readable across tenants.
	Tenant
)

// String returns the persisted form of v.
func (v Visibility) String() string {
	switch v {
	case Shared:
		return "shared"
	case Tenant:
		return "tenant"
	default:
		return "private"
	}
}

// Parse reads the persisted form of a visibility. An empty value is Private,
// matching the zero value.
func Parse(s string) (Visibility, error) {
	switch s {
	case "", "private":
		return Private, nil
	case "shared":
		return Shared, nil
	case "tenant":
		return Tenant, nil
	default:
		return Private, fmt.Errorf("%w: unknown visibility %q", ErrInvalid, s)
	}
}

// Scope is the ownership carried by a context. Tenant is required; Subject
// identifies the writing or reading principal and may be empty for a
// tenant-level reader.
type Scope struct {
	Tenant  string
	Subject string
	Visible Visibility
}

// Validate reports whether the scope can be used for a read or a write.
func (s Scope) Validate() error {
	if s.Tenant == "" {
		return fmt.Errorf("%w: scope tenant is required", ErrMissing)
	}
	if _, err := Parse(s.Visible.String()); err != nil {
		return err
	}
	return nil
}

// Values is the persisted ownership of one record.
type Values struct {
	Tenant  string
	Subject string
	Visible string
}

// Values stamps the scope onto a record.
func (s Scope) Values() Values {
	return Values{Tenant: s.Tenant, Subject: s.Subject, Visible: s.Visible.String()}
}

// Readable reports whether a reader with reader can see the record.
//
// A reader that declares only a tenant (no subject) sees "tenant" records; a
// reader with a subject sees "shared" and "tenant" records plus its own
// "private" ones. A different tenant never matches.
func (v Values) Readable(reader Scope) bool {
	if reader.Tenant == "" || reader.Tenant != v.Tenant {
		return false
	}
	visible, err := Parse(v.Visible)
	if err != nil {
		visible = Private
	}
	switch visible {
	case Shared:
		return reader.Subject != ""
	case Tenant:
		return true
	default:
		return reader.Subject != "" && reader.Subject == v.Subject
	}
}

type contextKey struct{}

// With returns a context carrying s.
func With(ctx context.Context, s Scope) context.Context {
	if ctx == nil {
		return nil
	}
	return context.WithValue(ctx, contextKey{}, s)
}

// From recovers the scope carried by ctx.
func From(ctx context.Context) (Scope, bool) {
	if ctx == nil {
		return Scope{}, false
	}
	s, ok := ctx.Value(contextKey{}).(Scope)
	return s, ok
}

// Require returns the validated scope carried by ctx, or ErrMissing.
func Require(ctx context.Context) (Scope, error) {
	s, ok := From(ctx)
	if !ok {
		return Scope{}, fmt.Errorf("%w: store is scoped; use WithScope", ErrMissing)
	}
	if err := s.Validate(); err != nil {
		return Scope{}, err
	}
	return s, nil
}
