package object

import (
	"context"
	"fmt"
	"github.com/malivvan/tempest/internal"
	"os"

	bolt "go.etcd.io/bbolt"
)

// stampScope fills the ownership fields of a record about to be written. The
// object store refuses a scoped write without a context scope, and a write over
// a record the caller cannot read.
func (s *Store) stampScope(ctx context.Context, rec *record, b *bolt.Bucket, key string) error {
	if s == nil || !s.scoped {
		return nil
	}
	sc, err := internal.Require(ctx)
	if err != nil {
		return err
	}
	if b != nil {
		if raw := b.Get([]byte(key)); raw != nil {
			var prev record
			if err := s.recordFromRaw(raw, &prev); err != nil {
				return err
			}
			if !recordScope(prev).Readable(sc) {
				return fmt.Errorf("%w: object belongs to another scope", internal.ErrDenied)
			}
			// An existing object keeps its owner.
			rec.Tenant, rec.Subject, rec.Visible = prev.Tenant, prev.Subject, prev.Visible
			return nil
		}
	}
	values := sc.Values()
	rec.Tenant, rec.Subject, rec.Visible = values.Tenant, values.Subject, values.Visible
	return nil
}

// recordScope is the ownership recorded on an object.
func recordScope(rec record) internal.Values {
	return internal.Values{Tenant: rec.Tenant, Subject: rec.Subject, Visible: rec.Visible}
}

// readable reports whether the caller may see the record. An invisible object
// is reported exactly like a missing one, so a scoped store cannot be probed.
func (s *Store) readable(ctx context.Context, rec record) (bool, error) {
	if s == nil || !s.scoped {
		return true, nil
	}
	sc, err := internal.Require(ctx)
	if err != nil {
		return false, err
	}
	return recordScope(rec).Readable(sc), nil
}

// requireVisible turns an invisible record into os.ErrNotExist.
func (s *Store) requireVisible(ctx context.Context, rec record) error {
	ok, err := s.readable(ctx, rec)
	if err != nil {
		return err
	}
	if !ok {
		return os.ErrNotExist
	}
	return nil
}
