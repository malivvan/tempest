// Package internal contains bbolt helpers shared by the db, ts, fs and vec
// stores. It is not part of the public API.
package internal

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	bolt "go.etcd.io/bbolt"
)

const (
	SYSTEM string = "system" // SYSTEM identifies the store header and key derivation.
	LEDGER string = "ledger" // LEDGER identifies the tamper-evident ledger log.
	SEARCH string = "search" // SEARCH identifies the full-text store.
	RECORD string = "record" // RECORD identifies the record store.
	SERIES string = "series" // SERIES identifies the time-series store.
	VECTOR string = "vector" // VECTOR identifies the vector store.
	GRAPHS string = "graphs" // GRAPHS identifies the property-graph store.
	FSTREE string = "fstree" // FSTREE identifies the file-system store.
	OBJECT string = "object" // OBJECT identifies the flat object store.
	EVENTS string = "events" // EVENTS identifies the append-only event-stream store.
	QUEUES string = "queues" // QUEUES identifies the durable job and lease registry.

)

// AppID identifies this module in persisted metadata.
const AppID = "com.github.malivvan.tempest"

// Cursor that can be reversed
type Cursor struct {
	C       *bolt.Cursor
	Reverse bool
}

// First element
func (c *Cursor) First() ([]byte, []byte) {
	if c.Reverse {
		return c.C.Last()
	}

	return c.C.First()
}

// Next element
func (c *Cursor) Next() ([]byte, []byte) {
	if c.Reverse {
		return c.C.Prev()
	}

	return c.C.Next()
}

// RangeCursor that can be reversed
type RangeCursor struct {
	C         *bolt.Cursor
	Reverse   bool
	Min       []byte
	Max       []byte
	CompareFn func([]byte, []byte) int

	// SeekMin and SeekMax, when non-nil, are the physical keys used to
	// position the cursor. They let an index whose on-disk key encoding is not
	// the logical value (for example the escaped list-index keys) seek to the
	// right place while CompareFn still compares logical values.
	SeekMin []byte
	SeekMax []byte
}

func (c *RangeCursor) seekMin() []byte {
	if c.SeekMin != nil {
		return c.SeekMin
	}
	return c.Min
}

func (c *RangeCursor) seekMax() []byte {
	if c.SeekMax != nil {
		return c.SeekMax
	}
	return c.Max
}

// First element
func (c *RangeCursor) First() ([]byte, []byte) {
	if c.Reverse {
		if len(c.Max) == 0 {
			return c.C.Last()
		}
		k, v := c.C.Seek(c.seekMax())

		// Seek returns nil when max sorts above every key: fall back to the
		// last key so "everything up to max" still works in reverse.
		if k == nil {
			return c.C.Last()
		}

		// If Seek lands beyond the upper bound, step back so values whose
		// prefix merely starts with max (e.g. "abcd" for max "abc") are not
		// included.
		if c.CompareFn(k, c.Max) > 0 {
			k, v = c.C.Prev()
		}

		return k, v
	}

	return c.C.Seek(c.seekMin())
}

// Next element
func (c *RangeCursor) Next() ([]byte, []byte) {
	if c.Reverse {
		return c.C.Prev()
	}

	return c.C.Next()
}

// Continue tells if the loop needs to continue
func (c *RangeCursor) Continue(val []byte) bool {
	if c.Reverse {
		if len(c.Min) == 0 {
			return val != nil
		}
		return val != nil && c.CompareFn(val, c.Min) >= 0
	}

	if len(c.Max) == 0 {
		return val != nil
	}
	return val != nil && c.CompareFn(val, c.Max) <= 0
}

// PrefixCursor that can be reversed
type PrefixCursor struct {
	C       *bolt.Cursor
	Reverse bool
	Prefix  []byte
}

// First element
func (c *PrefixCursor) First() ([]byte, []byte) {
	var k, v []byte

	for k, v = c.C.First(); k != nil && !bytes.HasPrefix(k, c.Prefix); k, v = c.C.Next() {
	}

	if k == nil {
		return nil, nil
	}

	if c.Reverse {
		kc, vc := k, v
		for ; kc != nil && bytes.HasPrefix(kc, c.Prefix); kc, vc = c.C.Next() {
			k, v = kc, vc
		}
		if kc != nil {
			k, v = c.C.Prev()
		}
	}

	return k, v
}

// Next element
func (c *PrefixCursor) Next() ([]byte, []byte) {
	if c.Reverse {
		return c.C.Prev()
	}

	return c.C.Next()
}

// Continue tells if the loop needs to continue
func (c *PrefixCursor) Continue(val []byte) bool {
	return val != nil && bytes.HasPrefix(val, c.Prefix)
}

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
