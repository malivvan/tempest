package object

import (
	"context"
	"os"

	"github.com/malivvan/tempest/internal"
)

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
