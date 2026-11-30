package system

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"

	"github.com/malivvan/tempest/internal/crypto/hkdf"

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

	// headerFlagPlatform is set when the store seed also depends on a platform
	// secret sealed to the local TPM.
	headerFlagPlatform = byte(1 << 1)

	// headerFixedSize is magic(4) | version(1) | flags(1) | secret(32) |
	// salt length(1) | time(4) | memory(4) | threads(1) | PCR count(1) |
	// sealed length(2) | canary length(2).
	headerFixedSize = 4 + 1 + 1 + KeySize + 1 + 4 + 4 + 1 + 1 + 2 + 2

	// MaxPCR is the highest platform-configuration-register index a header may
	// bind to. TPM 2.0 exposes 24 PCRs, numbered 0 to 23.
	MaxPCR = 23

	// seedLabel domain-separates the store seed derivation.
	seedLabel = "tempest/store/seed/v1"

	// canaryPlaintextPrefix is the fixed canary plaintext base.
	canaryPlaintextPrefix = "tempest/store/v1"
)

// Header is the persisted, unencrypted store header.
// binco:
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

	// Platform reports whether the store seed also depends on a platform
	// secret held by the local TPM.
	Platform bool `json:"platform,omitempty"`

	// PlatformSealed is the TPM-sealed platform secret. Opening it needs the
	// TPM it was sealed to, or the recovery phrase that reproduces the secret.
	PlatformSealed []byte `json:"platform_sealed,omitempty"`

	// PlatformPCRs lists the PCRs the sealed secret is bound to, in the order
	// they were quoted. Empty seals with no PCR policy, so any boot unseals it.
	PlatformPCRs []int `json:"platform_pcrs,omitempty"`

	// Canary is sealed with a key derived from the store seed. Opening it
	// proves the supplied factors derive the expected seed.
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
	if err := h.validatePlatform(); err != nil {
		return err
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

// validatePlatform checks the platform factor fields against the flag.
func (h Header) validatePlatform() error {
	if !h.Platform {
		if len(h.PlatformSealed) != 0 || len(h.PlatformPCRs) != 0 {
			return fmt.Errorf("%w: platform fields without the platform flag", ErrInvalidOptions)
		}
		return nil
	}
	if len(h.PlatformSealed) == 0 {
		return fmt.Errorf("%w: platform header carries no sealed secret", ErrInvalidOptions)
	}
	seen := make(map[int]struct{}, len(h.PlatformPCRs))
	for _, pcr := range h.PlatformPCRs {
		if pcr < 0 || pcr > MaxPCR {
			return fmt.Errorf("%w: platform PCR %d out of range 0-%d", ErrInvalidOptions, pcr, MaxPCR)
		}
		if _, dup := seen[pcr]; dup {
			return fmt.Errorf("%w: duplicate platform PCR %d", ErrInvalidOptions, pcr)
		}
		seen[pcr] = struct{}{}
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

// DeriveStoreSeed combines the unencrypted secret with the optional factors:
// an Argon2id-derived password key and a platform secret held by the local TPM.
// Either factor may be absent; with neither, only the secret determines the
// seed.
func DeriveStoreSeed(secret []byte, password string, salt []byte, time, memory uint32, threads uint8, platform []byte) ([]byte, error) {
	if len(secret) != KeySize {
		return nil, fmt.Errorf("%w: store secret must be %d bytes, got %d", crypto.ErrInvalidKey, KeySize, len(secret))
	}
	if len(platform) != 0 && len(platform) != KeySize {
		return nil, fmt.Errorf("%w: platform secret must be %d bytes, got %d", crypto.ErrInvalidKey, KeySize, len(platform))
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

	reader := hkdf.New(sha256.New, secret, buildSeedSalt(passwordKey, platform), []byte(seedLabel))
	seed := make([]byte, KeySize)
	if _, err := io.ReadFull(reader, seed); err != nil {
		return nil, fmt.Errorf("tempest: derive store seed: %w", err)
	}
	return seed, nil
}

// buildSeedSalt returns the HKDF salt for the seed derivation: a mode byte
// followed by each present 32-byte factor. Every factor combination therefore
// derives a distinct seed and the order is never ambiguous.
func buildSeedSalt(passwordKey, platform []byte) []byte {
	salt := make([]byte, 0, 1+KeySize+KeySize)
	mode := byte(0)
	if len(passwordKey) == KeySize {
		mode |= headerFlagPassword
		salt = append(salt, passwordKey...)
	}
	if len(platform) == KeySize {
		mode |= headerFlagPlatform
		salt = append(salt, platform...)
	}
	return append([]byte{mode}, salt...)
}

// CanaryPlaintext binds the canary plaintext to the factor combination, so a
// canary cannot be replayed under a different set of factors.
func CanaryPlaintext(password, platform bool) string {
	flag := byte(0)
	if password {
		flag |= headerFlagPassword
	}
	if platform {
		flag |= headerFlagPlatform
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

// SealStoreCanary seals the factor-bound canary with the store seed.
func SealStoreCanary(seed []byte, password, platform bool) ([]byte, error) {
	return SealWithSeed(seed, []byte(CanaryPlaintext(password, platform)))
}

// VerifyStoreCanary proves that seed (and therefore the supplied factors) opens
// the store.
func VerifyStoreCanary(seed []byte, password, platform bool, sealed []byte) error {
	plain, err := OpenWithSeed(seed, sealed)
	if err != nil {
		return err
	}
	if !bytes.Equal(plain, []byte(CanaryPlaintext(password, platform))) {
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
	if h.Platform {
		flags |= headerFlagPlatform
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

	buf := make([]byte, 0, headerFixedSize+len(h.Salt)+len(h.PlatformSealed)+len(h.Canary)+len(h.PreviousIdentities)*32)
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
	if len(h.PlatformPCRs) > 255 {
		return nil, fmt.Errorf("%w: too many platform PCRs", ErrInvalidOptions)
	}
	buf = append(buf, byte(len(h.PlatformPCRs)))
	for _, pcr := range h.PlatformPCRs {
		buf = append(buf, byte(int8(pcr)))
	}
	if len(h.PlatformSealed) > 0xffff {
		return nil, fmt.Errorf("%w: platform sealed blob too long", ErrInvalidOptions)
	}
	var half [2]byte
	binary.BigEndian.PutUint16(half[:], uint16(len(h.PlatformSealed)))
	buf = append(buf, half[:]...)
	buf = append(buf, h.PlatformSealed...)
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
	if unknown := raw[5] &^ (headerFlagPassword | headerFlagPlatform); unknown != 0 {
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
	pcrCount := int(raw[off])
	off++
	if off+pcrCount > len(raw) {
		return Header{}, fmt.Errorf("%w: truncated platform PCR list", ErrCorruptHeader)
	}
	if pcrCount > 0 {
		h.PlatformPCRs = make([]int, pcrCount)
		for i := 0; i < pcrCount; i++ {
			h.PlatformPCRs[i] = int(int8(raw[off+i]))
		}
		off += pcrCount
	}
	if off+2 > len(raw) {
		return Header{}, fmt.Errorf("%w: truncated platform sealed length", ErrCorruptHeader)
	}
	sealedLen := int(binary.BigEndian.Uint16(raw[off:]))
	off += 2
	if off+sealedLen > len(raw) {
		return Header{}, fmt.Errorf("%w: truncated platform sealed blob", ErrCorruptHeader)
	}
	h.PlatformSealed = append([]byte(nil), raw[off:off+sealedLen]...)
	off += sealedLen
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
	h.Platform = raw[5]&headerFlagPlatform != 0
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
