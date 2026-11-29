package system

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"

	"golang.org/x/crypto/hkdf"

	"github.com/malivvan/tempest/internal/crypto"
	bolt "go.etcd.io/bbolt"
)

// The header is the small unencrypted record that identifies a database and
// holds the random secret every derivation is based on. The secret is public:
// when a password is set, the Argon2id-derived key is mixed into the seed, so
// encryption protects the data. Without a password the seed is derivable from
// the file itself, which is obfuscation rather than confidentiality.
const (
	// headerKey is the record name inside the system bucket.
	headerKey = "header"

	// headerMagic identifies a tempest header.
	headerMagic = "TEMP"

	// headerVersion is the on-disk header revision.
	headerVersion = byte(1)

	// headerFlagPassword is set when the store has a password.
	headerFlagPassword = byte(1 << 0)

	// headerFixedSize is magic(4) | version(1) | flags(1) | secret(32) |
	// salt length(1) | time(4) | memory(4) | threads(1) | canary length(2).
	headerFixedSize = 4 + 1 + 1 + KeySize + 1 + 4 + 4 + 1 + 2

	// seedLabel domain-separates the store seed derivation.
	seedLabel = "tempest/store/seed/v1"

	// canaryPlaintextPrefix is the fixed canary plaintext base.
	canaryPlaintextPrefix = "tempest/store/v1"
)

// Header is the persisted, unencrypted store header.
type Header struct {
	// Secret is the random baseline mixed into every derivation.
	Secret [KeySize]byte `json:"secret"`

	// Password reports whether an Argon2id password is required.
	Password bool `json:"password,omitempty"`

	// Salt and the KDF costs are present only when Password is true.
	Salt       []byte `json:"salt,omitempty"`
	KDFTime    uint32 `json:"kdf_time,omitempty"`
	KDFMemory  uint32 `json:"kdf_memory,omitempty"`
	KDFThreads uint8  `json:"kdf_threads,omitempty"`

	// Canary is sealed with a key derived from the store seed. Opening it
	// proves the supplied password (or its absence) derives the expected seed.
	Canary []byte `json:"canary,omitempty"`

	// PreviousIdentities holds the ledger identities used before password
	// changes, so events signed before a rotation stay verifiable.
	PreviousIdentities [][]byte `json:"previous_identities,omitempty"`
}

// Validate checks that the header is internally consistent.
func (h Header) Validate() error {
	var zero [KeySize]byte
	if h.Secret == zero {
		return fmt.Errorf("%w: empty store secret", ErrInvalidOptions)
	}
	if h.Password {
		if len(h.Salt) < SaltSize {
			return fmt.Errorf("%w: password salt must be at least %d bytes", ErrInvalidOptions, SaltSize)
		}
		if err := ValidateKDFParams(h.KDFTime, h.KDFMemory, h.KDFThreads, ErrInvalidOptions); err != nil {
			return err
		}
	} else if len(h.Salt) != 0 || h.KDFTime != 0 || h.KDFMemory != 0 || h.KDFThreads != 0 {
		return fmt.Errorf("%w: passwordless header carries KDF settings", ErrInvalidOptions)
	}
	if len(h.Canary) == 0 {
		return fmt.Errorf("%w: missing canary", ErrInvalidOptions)
	}
	for _, id := range h.PreviousIdentities {
		if len(id) != 32 {
			return fmt.Errorf("%w: previous identity must be 32 bytes, got %d", ErrInvalidOptions, len(id))
		}
	}
	return nil
}

// ReadHeader reads the header. found is false when the database has none.
func ReadHeader(bdb *bolt.DB) (Header, bool, error) {
	var raw []byte
	err := bdb.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(metadataBucket)
		if b == nil {
			return nil
		}
		raw = append(raw, b.Get([]byte(headerKey))...)
		return nil
	})
	if err != nil {
		return Header{}, false, err
	}
	if raw == nil {
		return Header{}, false, nil
	}
	h, err := decodeHeader(raw)
	if err != nil {
		return Header{}, false, err
	}
	return h, true, nil
}

// CreateHeader writes the first header. A second bootstrap is refused.
func CreateHeader(bdb *bolt.DB, h Header) error {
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

// WriteHeader overwrites the header. Password rotation is the only writer.
func WriteHeader(bdb *bolt.DB, h Header) error {
	raw, err := encodeHeader(h)
	if err != nil {
		return err
	}
	return bdb.Update(func(tx *bolt.Tx) error {
		b, err := headerBucket(tx, true)
		if err != nil {
			return err
		}
		return b.Put([]byte(headerKey), raw)
	})
}

// DeriveStoreSeed combines the unencrypted secret with an optional
// Argon2id-derived password key. With no password only the secret is used.
func DeriveStoreSeed(secret []byte, password string, salt []byte, time, memory uint32, threads uint8) ([]byte, error) {
	if len(secret) != KeySize {
		return nil, fmt.Errorf("%w: store secret must be %d bytes, got %d", crypto.ErrInvalidKey, KeySize, len(secret))
	}

	var passwordKey []byte
	if password != "" {
		if len(salt) < SaltSize {
			return nil, fmt.Errorf("%w: password salt must be at least %d bytes", ErrInvalidOptions, SaltSize)
		}
		if err := ValidateKDFParams(time, memory, threads, ErrInvalidOptions); err != nil {
			return nil, err
		}
		passwordBytes := []byte(password)
		defer wipe(passwordBytes)
		passwordKey = KDFKey(passwordBytes, salt, time, memory, threads)
		defer wipe(passwordKey)
	}

	reader := hkdf.New(sha256.New, secret, passwordKey, []byte(seedLabel))
	seed := make([]byte, KeySize)
	if _, err := io.ReadFull(reader, seed); err != nil {
		return nil, fmt.Errorf("tempest: derive store seed: %w", err)
	}
	return seed, nil
}

// CanaryPlaintext binds the canary to whether a password is required.
func CanaryPlaintext(password bool) string {
	flag := byte(0)
	if password {
		flag = headerFlagPassword
	}
	return fmt.Sprintf("%s/0x%02x", canaryPlaintextPrefix, flag)
}

// SealWithSeed seals plain with a key derived from seed. It is used for the
// store canary and for the pending rotation record.
func SealWithSeed(seed, plain []byte) ([]byte, error) {
	keychain, err := seedKeychain(seed)
	if err != nil {
		return nil, err
	}
	return keychain.Seal(plain)
}

// OpenWithSeed opens sealed with a key derived from seed.
func OpenWithSeed(seed, sealed []byte) ([]byte, error) {
	keychain, err := seedKeychain(seed)
	if err != nil {
		return nil, err
	}
	return keychain.Open(sealed)
}

// SealStoreCanary seals the password-bound canary with the store seed.
func SealStoreCanary(seed []byte, password bool) ([]byte, error) {
	return SealWithSeed(seed, []byte(CanaryPlaintext(password)))
}

// VerifyStoreCanary proves that seed (and therefore the supplied password)
// opens the store.
func VerifyStoreCanary(seed []byte, password bool, sealed []byte) error {
	plain, err := OpenWithSeed(seed, sealed)
	if err != nil {
		return err
	}
	if !bytes.Equal(plain, []byte(CanaryPlaintext(password))) {
		return crypto.ErrAuthFailed
	}
	return nil
}

func seedKeychain(seed []byte) (*crypto.Keychain, error) {
	keys, err := DeriveFromSeed(seed)
	if err != nil {
		return nil, err
	}
	canary := append([]byte(nil), keys.Canary...)
	keys.Wipe()
	return crypto.NewKeychain([][]byte{canary})
}

func encodeHeader(h Header) ([]byte, error) {
	if err := h.Validate(); err != nil {
		return nil, err
	}
	flags := byte(0)
	if h.Password {
		flags |= headerFlagPassword
	}
	if len(h.Salt) > 255 {
		return nil, fmt.Errorf("%w: salt too long", ErrInvalidOptions)
	}
	if len(h.Canary) > 0xffff {
		return nil, fmt.Errorf("%w: canary too long", ErrInvalidOptions)
	}
	if len(h.PreviousIdentities) > 0xffff {
		return nil, fmt.Errorf("%w: too many previous identities", ErrInvalidOptions)
	}

	buf := make([]byte, 0, headerFixedSize+len(h.Salt)+len(h.Canary)+len(h.PreviousIdentities)*32)
	buf = append(buf, headerMagic...)
	buf = append(buf, headerVersion, flags)
	buf = append(buf, h.Secret[:]...)
	buf = append(buf, byte(len(h.Salt)))
	buf = append(buf, h.Salt...)
	var word [4]byte
	binary.BigEndian.PutUint32(word[:], h.KDFTime)
	buf = append(buf, word[:]...)
	binary.BigEndian.PutUint32(word[:], h.KDFMemory)
	buf = append(buf, word[:]...)
	buf = append(buf, h.KDFThreads)
	var half [2]byte
	binary.BigEndian.PutUint16(half[:], uint16(len(h.Canary)))
	buf = append(buf, half[:]...)
	buf = append(buf, h.Canary...)
	binary.BigEndian.PutUint16(half[:], uint16(len(h.PreviousIdentities)))
	buf = append(buf, half[:]...)
	for _, id := range h.PreviousIdentities {
		buf = append(buf, id...)
	}
	return buf, nil
}

func decodeHeader(raw []byte) (Header, error) {
	if len(raw) < headerFixedSize || string(raw[:4]) != headerMagic {
		return Header{}, fmt.Errorf("%w: bad magic", ErrCorruptHeader)
	}
	if raw[4] != headerVersion {
		return Header{}, fmt.Errorf("%w: header version %d", ErrCorruptHeader, raw[4])
	}
	if unknown := raw[5] &^ headerFlagPassword; unknown != 0 {
		return Header{}, fmt.Errorf("%w: unknown header flags %#x", ErrCorruptHeader, unknown)
	}
	off := 6
	var h Header
	copy(h.Secret[:], raw[off:off+KeySize])
	off += KeySize
	saltLen := int(raw[off])
	off++
	if off+saltLen > len(raw) {
		return Header{}, fmt.Errorf("%w: truncated salt", ErrCorruptHeader)
	}
	h.Salt = append([]byte(nil), raw[off:off+saltLen]...)
	off += saltLen
	if off+4+4+1+2 > len(raw) {
		return Header{}, fmt.Errorf("%w: truncated KDF or canary length", ErrCorruptHeader)
	}
	h.KDFTime = binary.BigEndian.Uint32(raw[off:])
	off += 4
	h.KDFMemory = binary.BigEndian.Uint32(raw[off:])
	off += 4
	h.KDFThreads = raw[off]
	off++
	canaryLen := int(binary.BigEndian.Uint16(raw[off:]))
	off += 2
	if off+canaryLen > len(raw) {
		return Header{}, fmt.Errorf("%w: truncated canary", ErrCorruptHeader)
	}
	h.Canary = append([]byte(nil), raw[off:off+canaryLen]...)
	off += canaryLen
	if off+2 > len(raw) {
		return Header{}, fmt.Errorf("%w: truncated identity count", ErrCorruptHeader)
	}
	count := int(binary.BigEndian.Uint16(raw[off:]))
	off += 2
	if off+count*32 != len(raw) {
		return Header{}, fmt.Errorf("%w: malformed identity list", ErrCorruptHeader)
	}
	h.PreviousIdentities = make([][]byte, count)
	for i := range h.PreviousIdentities {
		h.PreviousIdentities[i] = append([]byte(nil), raw[off:off+32]...)
		off += 32
	}
	h.Password = raw[5]&headerFlagPassword != 0
	if err := h.Validate(); err != nil {
		return Header{}, fmt.Errorf("%w: %v", ErrCorruptHeader, err)
	}
	return h, nil
}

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
