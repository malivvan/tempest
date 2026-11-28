package tempest

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/malivvan/tempest/store/system"
)

// ErrRotateInTransaction reports Rotate called while a cross-store transaction
// is in flight, including from inside one. A password change rewrites the
// account records, so it cannot interleave with an open transaction.
var ErrRotateInTransaction = errors.New("tempest: rotate cannot run while a transaction is open")

// RotateOptions supplies the passwords for Store.Rotate.
type RotateOptions struct {
	// CurrentPassword is the password the store is open with. It proves the
	// caller may change the account.
	CurrentPassword string

	// NewPassword is the password the account uses once the change completes.
	NewPassword string

	// Verify runs VerifyAll on every opened sub-store before the account is
	// rewritten, so a store that no longer decrypts is reported instead of
	// being kept behind a new credential.
	Verify bool
}

// Rotate changes the password of the account this store is open as.
//
// The account identity key is derived from the password, so a new password
// means a new identity. When the account is the administrator, Rotate re-signs
// every grant record with the new identity and updates the header's
// administrator key in one transaction. A non-administrator cannot be rotated
// through this API: its grant record names its identity, and re-signing it needs
// the administrator key.
//
// The master key and every schema seed do not change, so no value is
// re-encrypted and every schema stays readable. Rotating the data keys
// themselves is a separate operation (see Store.RotateSchema).
func (s *Store) Rotate(ctx context.Context, opts RotateOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if opts.CurrentPassword == "" || opts.NewPassword == "" {
		return fmt.Errorf("%w: current and new passwords are required", ErrInvalidOptions)
	}
	if s == nil {
		return ErrClosed
	}
	// Refuse (instead of blocking) while a transaction is open.
	if !s.txMu.TryLock() {
		return ErrRotateInTransaction
	}
	defer s.txMu.Unlock()

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return ErrClosed
	}
	if s.session == nil || !bytes.Equal(s.session.Identity(), s.adminKey) {
		return fmt.Errorf("%w: only the administrator account can change its password", ErrInvalidOptions)
	}
	if err := system.VerifyAccountPassword(s.bs, s.username, opts.CurrentPassword); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidPassword, err)
	}
	if opts.Verify {
		if err := s.verifyEncrypted(ctx, s.flags); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := system.RotateAccount(s.bs, s.username, opts.CurrentPassword, opts.NewPassword); err != nil {
		return err
	}

	session, err := system.OpenSession(s.bs, s.username, opts.NewPassword)
	if err != nil {
		return err
	}
	account, found, err := system.LoadAccount(s.bs, s.username)
	if err != nil || !found {
		session.Close()
		return fmt.Errorf("tempest: rotate: reload account: %w", err)
	}
	s.session.Close()
	s.session = session
	s.adminKey = session.Identity()
	s.accountSalt = append(s.accountSalt[:0], account.Salt...)
	s.accountKDF = system.KDFParams{Time: account.KDFTime, Memory: account.KDFMemory, Threads: account.KDFThreads}
	return nil
}

// verifyRotator is the subset used by RotateOptions.Verify.
type verifyRotator interface {
	VerifyAll(ctx context.Context) error
}

// verifyEncrypted runs VerifyAll on every opened sub-store.
func (s *Store) verifyEncrypted(ctx context.Context, flags uint16) error {
	for name, st := range s.stores {
		if st == nil {
			continue
		}
		targets := []struct {
			store string
			flag  uint16
			v     verifyRotator
		}{
			{"record", EncryptRecord, st.record},
			{"fstree", EncryptFSTree, st.fstree},
			{"series", EncryptSeries, st.series},
			{"vector", EncryptVector, st.vector},
			{"search", EncryptRecordValues, st.search},
			{"graphs", EncryptGraph, st.graphs},
			{"object", EncryptObject, st.object},
			{"events", EncryptEvents, st.events},
			{"queues", EncryptQueues, st.queues},
		}
		for _, target := range targets {
			if !system.HasFlag(flags, target.flag) || target.v == nil {
				continue
			}
			if err := target.v.VerifyAll(ctx); err != nil {
				return fmt.Errorf("tempest: rotate: verify %s/%s: %w", name, target.store, err)
			}
		}
	}
	return nil
}
