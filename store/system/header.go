package system

import (
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/malivvan/tempest/internal/crypto"
	bolt "go.etcd.io/bbolt"
)

// The header is the small plaintext record that identifies the database and
// names its administrator. It holds no secret: the master key lives only wrapped
// inside account records, and the schema seeds live only inside the schema
// registry. The administrator public key is what makes a grant record
// tamper-evident.
const (
	// headerKey is the record name inside the system bucket.
	headerKey = "header"

	// headerMagic identifies a tempest header. A foreign or malformed header is
	// refused instead of guessed at.
	headerMagic = "TEMP"

	// headerVersion is the on-disk header revision. This build reads and writes
	// exactly one.
	headerVersion = byte(1)

	// headerFixedSize is magic(4) | version(1) | schema name length(2).
	headerFixedSize = 4 + 1 + 2
)

// Errors reported by the header and account registry.
var (
	// ErrNotInitialized reports a database that has no header yet. Bootstrap is
	// the only operation that creates one.
	ErrNotInitialized = errors.New("tempest: database is not initialized")

	// ErrAlreadyInitialized reports Bootstrap on a database that already has a
	// header.
	ErrAlreadyInitialized = errors.New("tempest: database is already initialized")

	// ErrCorruptHeader reports a malformed header record.
	ErrCorruptHeader = errors.New("tempest: corrupt header")

	// ErrAccountNotFound reports an unknown username.
	ErrAccountNotFound = errors.New("tempest: account not found")

	// ErrAccountExists reports Create on a username that is already taken.
	ErrAccountExists = errors.New("tempest: account already exists")

	// ErrInvalidAccount reports an unusable account record.
	ErrInvalidAccount = errors.New("tempest: invalid account")

	// ErrAuthFailed reports a failed login. It deliberately does not distinguish
	// an unknown username from a wrong password, and it wraps the AEAD failure
	// so errors.Is(err, crypto.ErrAuthFailed) also matches.
	ErrAuthFailed = fmt.Errorf("tempest: authentication failed: %w", crypto.ErrAuthFailed)

	// ErrOriginDenied reports an origin label the account does not allow.
	ErrOriginDenied = errors.New("tempest: origin denied")

	// ErrGrantTampered reports a grant record whose signature does not verify.
	ErrGrantTampered = errors.New("tempest: grant record failed verification")
)

// Header is the persisted database header.
type Header struct {
	// DefaultSchema is the schema created at bootstrap.
	DefaultSchema string
	// Admin is the owner account's ed25519 public key. It verifies every grant
	// record.
	Admin ed25519.PublicKey
}

// WriteHeader stores h. It refuses to overwrite an existing header: bootstrap
// is the only writer, and a second bootstrap would orphan the accounts.
func WriteHeader(bdb *bolt.DB, h Header) error {
	if err := ValidateSchemaName(h.DefaultSchema); err != nil {
		return err
	}
	if len(h.Admin) != ed25519.PublicKeySize {
		return fmt.Errorf("%w: admin key must be %d bytes", ErrInvalidAccount, ed25519.PublicKeySize)
	}
	raw, err := encodeHeader(h)
	if err != nil {
		return err
	}
	return bdb.Update(func(tx *bolt.Tx) error {
		b, err := headerBucket(tx, true)
		if err != nil {
			return err
		}
		if b.Get([]byte(headerKey)) != nil {
			return ErrAlreadyInitialized
		}
		return b.Put([]byte(headerKey), raw)
	})
}

// ReadHeader reads the header. A missing header reports ErrNotInitialized.
func ReadHeader(bdb *bolt.DB) (Header, error) {
	var raw []byte
	err := bdb.View(func(tx *bolt.Tx) error {
		b, err := headerBucket(tx, false)
		if err != nil || b == nil {
			return err
		}
		raw = append(raw, b.Get([]byte(headerKey))...)
		return nil
	})
	if err != nil {
		return Header{}, err
	}
	if raw == nil {
		return Header{}, ErrNotInitialized
	}
	return decodeHeader(raw)
}

// openOrInit reports whether the database has a header yet.
func openOrInit(bdb *bolt.DB) (Header, bool, error) {
	h, err := ReadHeader(bdb)
	if errors.Is(err, ErrNotInitialized) {
		return Header{}, false, nil
	}
	if err != nil {
		return Header{}, false, err
	}
	return h, true, nil
}

func encodeHeader(h Header) ([]byte, error) {
	if len(h.DefaultSchema) > 0xffff {
		return nil, fmt.Errorf("%w: schema name too long", ErrCorruptHeader)
	}
	buf := make([]byte, 0, headerFixedSize+len(h.DefaultSchema)+len(h.Admin))
	buf = append(buf, headerMagic...)
	buf = append(buf, headerVersion)
	var n [2]byte
	binary.BigEndian.PutUint16(n[:], uint16(len(h.DefaultSchema)))
	buf = append(buf, n[:]...)
	buf = append(buf, h.DefaultSchema...)
	buf = append(buf, h.Admin...)
	return buf, nil
}

func decodeHeader(raw []byte) (Header, error) {
	if len(raw) < headerFixedSize || string(raw[:4]) != headerMagic {
		return Header{}, fmt.Errorf("%w: bad magic", ErrCorruptHeader)
	}
	if raw[4] != headerVersion {
		return Header{}, fmt.Errorf("%w: header version %d", ErrCorruptHeader, raw[4])
	}
	nameLen := int(binary.BigEndian.Uint16(raw[5:7]))
	if len(raw) != headerFixedSize+nameLen+ed25519.PublicKeySize {
		return Header{}, fmt.Errorf("%w: malformed record", ErrCorruptHeader)
	}
	off := headerFixedSize
	name := string(raw[off : off+nameLen])
	off += nameLen
	return Header{
		DefaultSchema: name,
		Admin:         append(ed25519.PublicKey(nil), raw[off:]...),
	}, nil
}

// headerBucket returns the system bucket. It is shared with the account and
// schema registries, so the first writer creates it.
func headerBucket(tx *bolt.Tx, create bool) (*bolt.Bucket, error) {
	b := tx.Bucket(metadataBucket)
	if b == nil && create {
		var err error
		b, err = tx.CreateBucketIfNotExists(metadataBucket)
		if err != nil {
			return nil, err
		}
	}
	return b, nil
}
