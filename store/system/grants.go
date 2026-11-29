package system

import (
	"bytes"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/json"
	"fmt"

	"github.com/malivvan/tempest/internal/crypto"
	bolt "go.etcd.io/bbolt"
)

// Grants are signed by the database administrator (the owner account whose
// identity key sits in the header). A grant record is stored per account and
// sealed with the master key, so only an authenticated account can list grants;
// its signature makes the list tamper-evident, so an attacker who edits the
// stored record cannot forge a write permission.
const (
	// grantsBucket is the sub-bucket of the system bucket that holds one grant
	// record per account.
	grantsBucket = "grants"
)

// Grant is one schema permission.
type Grant struct {
	Schema string `json:"schema"`
	Read   bool   `json:"read,omitempty"`
	Write  bool   `json:"write,omitempty"`
}

// GrantRecord is the grant set of one account.
type GrantRecord struct {
	Identity ed25519.PublicKey `json:"identity"`
	Grants   []Grant           `json:"grants,omitempty"`
}

// GrantFor returns the grant for schema, if any.
func (r GrantRecord) GrantFor(schema string) (Grant, bool) {
	for _, g := range r.Grants {
		if g.Schema == schema {
			return g, true
		}
	}
	return Grant{}, false
}

// validate checks an account-supplied grant set.
func (r GrantRecord) validate() error {
	if len(r.Identity) != ed25519.PublicKeySize {
		return fmt.Errorf("%w: grant identity must be %d bytes", ErrInvalidAccount, ed25519.PublicKeySize)
	}
	seen := make(map[string]struct{}, len(r.Grants))
	for _, g := range r.Grants {
		if err := ValidateSchemaName(g.Schema); err != nil {
			return err
		}
		if _, dup := seen[g.Schema]; dup {
			return fmt.Errorf("%w: duplicate grant for %q", ErrInvalidAccount, g.Schema)
		}
		seen[g.Schema] = struct{}{}
	}
	return nil
}

// storedGrants is the persisted form.
type storedGrants struct {
	Identity  ed25519.PublicKey `json:"identity"`
	Grants    []Grant           `json:"grants,omitempty"`
	Signature []byte            `json:"signature"`
}

// grantSigningBytes is a deterministic encoding of a grant set. It is binary
// rather than JSON so the signature never depends on encoder details.
func grantSigningBytes(r GrantRecord) []byte {
	buf := make([]byte, 0, 2+len(r.Identity)+2+len(r.Grants)*16)
	var n [2]byte
	binary.BigEndian.PutUint16(n[:], uint16(len(r.Identity)))
	buf = append(buf, n[:]...)
	buf = append(buf, r.Identity...)
	binary.BigEndian.PutUint16(n[:], uint16(len(r.Grants)))
	buf = append(buf, n[:]...)
	for _, g := range r.Grants {
		binary.BigEndian.PutUint16(n[:], uint16(len(g.Schema)))
		buf = append(buf, n[:]...)
		buf = append(buf, g.Schema...)
		var flags byte
		if g.Read {
			flags |= 1
		}
		if g.Write {
			flags |= 2
		}
		buf = append(buf, flags)
	}
	return buf
}

// SetGrants signs rec with the administrator identity key and stores it for
// username. rec.Identity must name the account's own identity key; when it is
// empty the stored account identity is used.
//
// Only the key whose public half is the header's administrator key can sign:
// any other key is refused before a record is written.
func SetGrants(bdb *bolt.DB, master []byte, admin ed25519.PrivateKey, username string, rec GrantRecord) error {
	if len(master) != masterKeySize {
		return fmt.Errorf("%w: master key must be %d bytes, got %d", crypto.ErrInvalidKey, masterKeySize, len(master))
	}
	if err := ValidateUsername(username); err != nil {
		return err
	}
	if len(admin) != ed25519.PrivateKeySize {
		return fmt.Errorf("%w: administrator key is required", ErrInvalidAccount)
	}
	header, err := ReadHeader(bdb)
	if err != nil {
		return err
	}
	adminPub, ok := admin.Public().(ed25519.PublicKey)
	if !ok || !bytes.Equal(adminPub, header.Admin) {
		return fmt.Errorf("%w: signer is not the administrator", ErrGrantTampered)
	}

	account, found, err := LoadAccount(bdb, username)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: %s", ErrAccountNotFound, username)
	}
	if len(rec.Identity) == 0 {
		rec.Identity = account.Identity
	}
	if !bytes.Equal(rec.Identity, account.Identity) {
		return fmt.Errorf("%w: grant identity does not match the account", ErrInvalidAccount)
	}
	if err := rec.validate(); err != nil {
		return err
	}

	signature := ed25519.Sign(admin, grantSigningBytes(rec))
	raw, err := json.Marshal(storedGrants{
		Identity:  rec.Identity,
		Grants:    rec.Grants,
		Signature: signature,
	})
	if err != nil {
		return fmt.Errorf("tempest: encode grants: %w", err)
	}
	keychain, err := crypto.NewKeychain([][]byte{master})
	if err != nil {
		return err
	}
	sealed, err := keychain.Seal(raw)
	if err != nil {
		return fmt.Errorf("tempest: seal grants: %w", err)
	}
	return bdb.Update(func(tx *bolt.Tx) error {
		b, err := grantsBucketFor(tx, true)
		if err != nil || b == nil {
			return err
		}
		return b.Put([]byte(username), sealed)
	})
}

// LoadGrants reads and verifies one account's grant record. found is false when
// the account has no recorded grants. A record whose signature does not verify
// reports ErrGrantTampered.
func LoadGrants(bdb *bolt.DB, master []byte, username string) (GrantRecord, bool, error) {
	if err := ValidateUsername(username); err != nil {
		return GrantRecord{}, false, err
	}
	var (
		raw []byte
	)
	err := bdb.View(func(tx *bolt.Tx) error {
		b, err := grantsBucketFor(tx, false)
		if err != nil || b == nil {
			return err
		}
		raw = append(raw, b.Get([]byte(username))...)
		return nil
	})
	if err != nil {
		return GrantRecord{}, false, err
	}
	if raw == nil {
		return GrantRecord{}, false, nil
	}

	keychain, err := crypto.NewKeychain([][]byte{master})
	if err != nil {
		return GrantRecord{}, false, err
	}
	plain, err := keychain.Open(raw)
	if err != nil {
		return GrantRecord{}, false, fmt.Errorf("tempest: open grants for %q: %w", username, err)
	}
	var stored storedGrants
	if err := json.Unmarshal(plain, &stored); err != nil {
		return GrantRecord{}, false, fmt.Errorf("tempest: decode grants for %q: %v", username, err)
	}
	rec := GrantRecord{Identity: stored.Identity, Grants: stored.Grants}
	if err := rec.validate(); err != nil {
		return GrantRecord{}, false, err
	}
	header, err := ReadHeader(bdb)
	if err != nil {
		return GrantRecord{}, false, err
	}
	if !ed25519.Verify(header.Admin, grantSigningBytes(rec), stored.Signature) {
		return GrantRecord{}, false, fmt.Errorf("%w: %s", ErrGrantTampered, username)
	}

	account, found, err := LoadAccount(bdb, username)
	if err != nil {
		return GrantRecord{}, false, err
	}
	if !found {
		return GrantRecord{}, false, fmt.Errorf("%w: %s", ErrAccountNotFound, username)
	}
	if !bytes.Equal(rec.Identity, account.Identity) {
		return GrantRecord{}, false, fmt.Errorf("%w: grant identity does not match %s", ErrGrantTampered, username)
	}
	return rec, true, nil
}

// grantsBucketFor returns the grant registry bucket, creating it when asked.
func grantsBucketFor(tx *bolt.Tx, create bool) (*bolt.Bucket, error) {
	sys := tx.Bucket(metadataBucket)
	if sys == nil {
		if !create {
			return nil, nil
		}
		var err error
		sys, err = tx.CreateBucketIfNotExists(metadataBucket)
		if err != nil {
			return nil, err
		}
	}
	if !create {
		return sys.Bucket([]byte(grantsBucket)), nil
	}
	return sys.CreateBucketIfNotExists([]byte(grantsBucket))
}
