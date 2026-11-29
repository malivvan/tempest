package system

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"fmt"

	"github.com/malivvan/tempest/internal/crypto"
	bolt "go.etcd.io/bbolt"
)

// VerifyAccountPassword proves password opens username's record. It derives the
// KEK and unwraps the master key, so a wrong password reports ErrAuthFailed.
// Unlike Authenticate it does not apply the origin filter: a password change is
// a local administrative action, not a login.
func VerifyAccountPassword(bdb *bolt.DB, username, password string) error {
	account, found, err := LoadAccount(bdb, username)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: %s", ErrAccountNotFound, username)
	}
	kek, _, err := DeriveAccountKeys(password, account.Salt, account.KDFTime, account.KDFMemory, account.KDFThreads)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAuthFailed, err)
	}
	defer wipe(kek)
	master, err := UnwrapMaster(account.Wrapped, kek)
	if err != nil {
		return ErrAuthFailed
	}
	wipe(master)
	return nil
}

// OpenSession unlocks username with password, skipping the origin filter. It is
// what the root store uses to rebuild its in-memory session after a password
// change.
func OpenSession(bdb *bolt.DB, username, password string) (*Session, error) {
	account, found, err := LoadAccount(bdb, username)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, username)
	}
	kek, identity, err := DeriveAccountKeys(password, account.Salt, account.KDFTime, account.KDFMemory, account.KDFThreads)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAuthFailed, err)
	}
	defer wipe(kek)
	master, err := UnwrapMaster(account.Wrapped, kek)
	if err != nil {
		return nil, ErrAuthFailed
	}
	grants, _, err := LoadGrants(bdb, master, username)
	if err != nil {
		wipe(master)
		return nil, err
	}
	return &Session{
		username:    username,
		identity:    append(ed25519.PublicKey(nil), account.Identity...),
		identityKey: append(ed25519.PrivateKey(nil), identity...),
		master:      master,
		grants:      grants,
	}, nil
}

// RotateAccount changes one account's password. The account identity is derived
// from the password, so a new password means a new identity.
//
// When the account is the administrator, every grant record is re-signed with
// the new identity and the header's administrator key is updated in the same
// transaction. A non-administrator cannot be rotated here: its grant record
// names its identity, and re-signing it needs the administrator key.
//
// The master key and every schema seed do not change, so no stored value is
// re-encrypted and every schema stays readable.
func RotateAccount(bdb *bolt.DB, username, currentPassword, newPassword string) error {
	if newPassword == "" {
		return fmt.Errorf("%w: new password is required", ErrInvalidAccount)
	}
	account, found, err := LoadAccount(bdb, username)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: %s", ErrAccountNotFound, username)
	}

	// Prove the current password and recover the master key.
	kek, _, err := DeriveAccountKeys(currentPassword, account.Salt, account.KDFTime, account.KDFMemory, account.KDFThreads)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAuthFailed, err)
	}
	defer wipe(kek)
	master, err := UnwrapMaster(account.Wrapped, kek)
	if err != nil {
		return ErrAuthFailed
	}
	defer wipe(master)

	header, err := ReadHeader(bdb)
	if err != nil {
		return err
	}
	admin := bytes.Equal(header.Admin, account.Identity)
	if !admin {
		return fmt.Errorf("%w: only the administrator account can change its password", ErrInvalidAccount)
	}

	// Derive the next record outside the write transaction.
	salt, err := NewSalt()
	if err != nil {
		return err
	}
	nextKEK, nextIdentity, err := DeriveAccountKeys(newPassword, salt, account.KDFTime, account.KDFMemory, account.KDFThreads)
	if err != nil {
		return err
	}
	defer wipe(nextKEK)
	nextIdentityPub, ok := nextIdentity.Public().(ed25519.PublicKey)
	if !ok {
		return fmt.Errorf("%w: derive new identity", ErrInvalidAccount)
	}
	wrapped, err := WrapMaster(master, nextKEK)
	if err != nil {
		return err
	}
	previous := append([][]byte(nil), account.PreviousIdentities...)
	already := false
	for _, id := range previous {
		if bytes.Equal(id, account.Identity) {
			already = true
		}
	}
	if !already {
		previous = append(previous, append([]byte(nil), account.Identity...))
	}
	next := Account{
		Username:           username,
		Salt:               salt,
		KDFTime:            account.KDFTime,
		KDFMemory:          account.KDFMemory,
		KDFThreads:         account.KDFThreads,
		Identity:           nextIdentityPub,
		Origins:            account.Origins,
		Wrapped:            wrapped,
		PreviousIdentities: previous,
	}

	return bdb.Update(func(tx *bolt.Tx) error {
		ab, err := accountsBucketFor(tx, true)
		if err != nil || ab == nil {
			return err
		}
		if err := putAccountRecord(ab, next); err != nil {
			return err
		}

		hb, err := headerBucket(tx, true)
		if err != nil || hb == nil {
			return err
		}
		raw, err := encodeHeader(Header{DefaultSchema: header.DefaultSchema, Admin: nextIdentityPub})
		if err != nil {
			return err
		}
		if err := hb.Put([]byte(headerKey), raw); err != nil {
			return err
		}

		gb, err := grantsBucketFor(tx, true)
		if err != nil {
			return err
		}
		keychain, err := crypto.NewKeychain([][]byte{master})
		if err != nil {
			return err
		}
		return gb.ForEach(func(k, v []byte) error {
			if v == nil {
				return nil
			}
			plain, err := keychain.Open(v)
			if err != nil {
				return fmt.Errorf("tempest: open grants for %q: %w", k, err)
			}
			var stored storedGrants
			if err := json.Unmarshal(plain, &stored); err != nil {
				return fmt.Errorf("tempest: decode grants for %q: %v", k, err)
			}
			rec := GrantRecord{Identity: stored.Identity, Grants: stored.Grants}
			if bytes.Equal(rec.Identity, account.Identity) {
				rec.Identity = nextIdentityPub
			}
			if err := rec.validate(); err != nil {
				return err
			}
			resigned, err := json.Marshal(storedGrants{
				Identity:  rec.Identity,
				Grants:    rec.Grants,
				Signature: ed25519.Sign(nextIdentity, grantSigningBytes(rec)),
			})
			if err != nil {
				return err
			}
			sealed, err := keychain.Seal(resigned)
			if err != nil {
				return err
			}
			return gb.Put(k, sealed)
		})
	})
}
