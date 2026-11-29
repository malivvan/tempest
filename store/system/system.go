// Package system owns tempest's store header: the unencrypted secret, the
// optional Argon2id password settings, the encryption and ledger flag
// vocabulary, and the derivation of every per-store key from the store seed.
//
// The root tempest package uses it to open a store; the sub-stores only receive
// the derived keys through their Config values. Keeping the header in one place
// means the KDF, canary, key labels and flag bits cannot drift between stores.
package system

import (
	"crypto/rand"
	"errors"
	"fmt"
	"runtime"

	"github.com/malivvan/tempest/internal"
	"github.com/malivvan/tempest/internal/crypto"
	"github.com/malivvan/tempest/internal/crypto/slip21"
)

// Encryption selection. EncryptAll is the zero value and means every component;
// EncryptNone disables encryption entirely. Any other value selects the
// components whose bits are set.
const (
	// EncryptAll enables encryption for every component. It is the zero value,
	// so a store that does not set Options.Encrypt is fully encrypted.
	EncryptAll uint16 = 0

	// EncryptNone disables encryption for every component. It is the maximum
	// uint16, which is why a partial selection never needs to be all bits.
	EncryptNone uint16 = ^uint16(0)
)

const (
	// EncryptRecordKeys encrypts db primary keys, index values and key/value keys.
	EncryptRecordKeys uint16 = 1 << iota
	// EncryptRecordValues encrypts db record values and typed key/value values.
	EncryptRecordValues
	// EncryptRecordMetadata encrypts db auto-increment counters.
	EncryptRecordMetadata
	// EncryptFSTreeContent encrypts fstree content and symlink targets.
	EncryptFSTreeContent
	// EncryptFSTreeMetadata encrypts fstree inode blobs.
	EncryptFSTreeMetadata
	// EncryptSeriesValues encrypts ts point values and series metadata.
	EncryptSeriesValues
	// EncryptSeriesNames encrypts ts series bucket and metadata names.
	EncryptSeriesNames
	// EncryptVectorPointIDs encrypts vec point IDs.
	EncryptVectorPointIDs
	// EncryptVectorCollectionNames encrypts vec collection names.
	EncryptVectorCollectionNames
	// EncryptVectorPoints encrypts vec point blobs and collection metadata.
	EncryptVectorPoints
	// EncryptGraphValues encrypts graph records. New flags are appended so the
	// existing bit assignments stay stable.
	EncryptGraphValues
	// EncryptObjectValues encrypts object-store records.
	EncryptObjectValues
	// EncryptEventsValues seals event frames and the event-stream canary.
	EncryptEventsValues
	// EncryptQueuesValues seals job records and the job-registry canary.
	EncryptQueuesValues
	// EncryptRecord combines every db encryption flag.
	EncryptRecord = EncryptRecordKeys | EncryptRecordValues | EncryptRecordMetadata
	// EncryptFSTree combines every fs encryption flag.
	EncryptFSTree = EncryptFSTreeContent | EncryptFSTreeMetadata
	// EncryptSeries combines every ts encryption flag.
	EncryptSeries = EncryptSeriesValues | EncryptSeriesNames
	// EncryptVector combines every vec encryption flag.
	EncryptVector = EncryptVectorPointIDs | EncryptVectorCollectionNames | EncryptVectorPoints
	// EncryptGraph combines every graph encryption flag.
	EncryptGraph = EncryptGraphValues
	// EncryptObject combines every object-store encryption flag.
	EncryptObject = EncryptObjectValues
	// EncryptEvents combines every event-store encryption flag.
	EncryptEvents = EncryptEventsValues
	// EncryptQueues combines every job-registry encryption flag.
	EncryptQueues = EncryptQueuesValues
)

// allEncryption is every component bit. It is the concrete mask that
// EncryptAll resolves to; EncryptAll itself is the zero sentinel.
const allEncryption = EncryptRecord | EncryptFSTree | EncryptSeries | EncryptVector |
	EncryptGraph | EncryptObject | EncryptEvents | EncryptQueues

// ValidEncryption reports whether selection is EncryptAll, EncryptNone or a
// subset of the defined component bits.
func ValidEncryption(selection uint16) bool {
	if selection == EncryptNone {
		return true
	}
	return selection&^allEncryption == 0
}

// EncryptionMask resolves a selection to the concrete set of enabled component
// bits. EncryptAll resolves to every bit and EncryptNone to zero, so callers
// can use HasFlag on the result.
func EncryptionMask(selection uint16) uint16 {
	switch selection {
	case EncryptAll:
		return allEncryption
	case EncryptNone:
		return 0
	default:
		return selection & allEncryption
	}
}

// EncryptionSelection resolves a concrete component mask back to the selection
// vocabulary: EncryptAll when every component is enabled, EncryptNone when none
// is, and the mask itself otherwise. It is the inverse of EncryptionMask, so a
// caller can feed an accessor's report back into Options.Encrypt.
func EncryptionSelection(mask uint16) uint16 {
	switch mask & allEncryption {
	case allEncryption:
		return EncryptAll
	case 0:
		return EncryptNone
	default:
		return mask & allEncryption
	}
}

// Ledger selection. LedgerAll is the zero value and means every store;
// LedgerNone disables the ledger. Any other value selects the stores whose bits
// are set.
const (
	// LedgerAll records every store. It is the zero value.
	LedgerAll uint16 = 0

	// LedgerNone disables the ledger log. It is the maximum uint16.
	LedgerNone uint16 = ^uint16(0)
)

const (
	// LedgerRecord records db writes.
	LedgerRecord uint16 = 1 << iota
	// LedgerFSTree records fs writes.
	LedgerFSTree
	// LedgerSeries records ts writes.
	LedgerSeries
	// LedgerVector records vec writes.
	LedgerVector
	// LedgerGraphs records graph writes.
	LedgerGraphs
	// LedgerObject records object-store writes.
	LedgerObject
	// LedgerSearch records full-text writes.
	LedgerSearch
)

// allLedger is every ledger component bit.
const allLedger = LedgerRecord | LedgerFSTree | LedgerSeries | LedgerVector |
	LedgerGraphs | LedgerObject | LedgerSearch

// ValidLedger reports whether selection is LedgerAll, LedgerNone or a subset of
// the defined component bits.
func ValidLedger(selection uint16) bool {
	if selection == LedgerNone {
		return true
	}
	return selection&^allLedger == 0
}

// LedgerMask resolves a selection to the concrete set of enabled component
// bits.
func LedgerMask(selection uint16) uint16 {
	switch selection {
	case LedgerAll:
		return allLedger
	case LedgerNone:
		return 0
	default:
		return selection & allLedger
	}
}

// LedgerSelection resolves a concrete component mask back to the selection
// vocabulary: LedgerAll when every store is recorded, LedgerNone when none is,
// and the mask itself otherwise.
func LedgerSelection(mask uint16) uint16 {
	switch mask & allLedger {
	case allLedger:
		return LedgerAll
	case 0:
		return LedgerNone
	default:
		return mask & allLedger
	}
}

// HasFlag reports whether all bits in other are set in flags.
func HasFlag(flags, other uint16) bool {
	return flags&other == other
}

const (
	// SaltSize is the length in bytes of a generated KDF salt.
	SaltSize = 16
	// KeySize is the length in bytes of a key produced by the KDF.
	KeySize = 32
	// MiB is one mebibyte in KiB, the unit used by argon2 for Memory.
	MiB = 1024
)

// Named Argon2id parameter sets.
const (
	// FastKDF* is for tests and short-lived development data.
	FastKDFTime    uint32 = 1
	FastKDFMemory  uint32 = 64 * MiB
	FastKDFThreads uint8  = 1

	// DefaultKDF* follows RFC 9106's second recommended Argon2id setting.
	DefaultKDFTime    uint32 = 3
	DefaultKDFMemory  uint32 = 64 * MiB
	DefaultKDFThreads uint8  = 4

	// StrongKDF* is intended for high-value secrets on capable hardware.
	StrongKDFTime    uint32 = 4
	StrongKDFMemory  uint32 = 256 * MiB
	StrongKDFThreads uint8  = 8
)

const (
	// Maximum accepted Argon2id parameters. The salt and cost parameters are
	// stored unauthenticated, so out-of-range values must be rejected before
	// deriving.
	MaxKDFTime    uint32 = 100
	MaxKDFMemory  uint32 = 1 * 1024 * 1024 // KiB, 1 GiB
	MaxKDFThreads uint8  = 64
)

// Errors returned by the package.
var (
	// ErrCorruptStore reports missing or malformed store metadata.
	ErrCorruptStore = errors.New("tempest: corrupt store Metadata")
	// ErrInvalidPassword reports a missing or wrong password, or a failed canary.
	ErrInvalidPassword = errors.New("tempest: invalid password")
	// ErrInvalidOptions reports an unusable store configuration.
	ErrInvalidOptions = errors.New("tempest: invalid options")
	// ErrNotInitialized reports a database with no header yet.
	ErrNotInitialized = errors.New("tempest: database is not initialized")
	// ErrAlreadyInitialized reports a second bootstrap of a database.
	ErrAlreadyInitialized = errors.New("tempest: database is already initialized")
	// ErrCorruptHeader reports a malformed header record.
	ErrCorruptHeader = errors.New("tempest: corrupt header")
	// ErrRotationIncomplete reports an interrupted password rotation that could
	// not be finished from the supplied credentials.
	ErrRotationIncomplete = errors.New("tempest: rotation is incomplete")
)

// The system bucket holds the header and the pending rotation record. It is
// named by the internal/bucket registry.
var metadataBucket = []byte(internal.SYSTEM)

// ValidateKDFParams rejects parameters that would make Argon2id panic. The
// flags argument is kept for callers that validate a configuration before
// creation; encryption selection is validated separately by ValidEncryption.
func ValidateKDFParams(time, memory uint32, threads uint8, base error) error {
	if time == 0 || memory == 0 || threads == 0 {
		return fmt.Errorf("%w: KDF time, memory and threads must be positive", base)
	}
	if memory < 8*uint32(threads) {
		return fmt.Errorf("%w: KDF memory must be at least %d KiB", base, 8*uint32(threads))
	}
	if time > MaxKDFTime || memory > MaxKDFMemory || threads > MaxKDFThreads {
		return fmt.Errorf("%w: KDF parameters exceed the supported maximum", base)
	}
	return nil
}

// KDFParams groups the Argon2id cost settings of a store password.
type KDFParams struct {
	Time    uint32
	Memory  uint32
	Threads uint8
}

// DefaultKDFParams returns the default Argon2id costs for a new password.
func DefaultKDFParams() KDFParams {
	return KDFParams{Time: DefaultKDFTime, Memory: DefaultKDFMemory, Threads: DefaultKDFThreads}
}

// NewSalt returns a fresh random KDF salt.
func NewSalt() ([]byte, error) {
	salt := make([]byte, SaltSize)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("tempest: generate KDF salt: %w", err)
	}
	return salt, nil
}

// NewSecret returns a fresh random store secret, the unencrypted baseline mixed
// into every derivation.
func NewSecret() ([]byte, error) {
	secret := make([]byte, KeySize)
	if _, err := rand.Read(secret); err != nil {
		return nil, fmt.Errorf("tempest: generate store secret: %w", err)
	}
	return secret, nil
}

// KDFKey stretches password with Argon2id and returns a 32-byte key.
func KDFKey(password, salt []byte, time, memory uint32, threads uint8) []byte {
	return crypto.IDKey(password, salt, time, memory, threads, KeySize)
}

// Key labels. Each value is a fixed /v1 derivation domain that is persisted
// indirectly through the derived keys: changing one changes every key it
// derives.
const (
	LabelCanary = "tempest/canary/v1"
	LabelRecord = "tempest/db/v1"
	LabelFSTree = "tempest/fs/v1"
	LabelSeries = "tempest/ts/v1"
	LabelVector = "tempest/vec/v1"
	LabelSearch = "tempest/fts/v1"
	LabelGraphs = "tempest/graphs/v1"
	LabelObject = "tempest/object/v1"
	LabelEvents = "tempest/events/v1"
	LabelQueues = "tempest/queues/v1"
)

// StoreIdentityPath is the SLIP-10 hardened path of the single Ed25519 identity
// that signs the ledger. It is derived from the store seed, so a password
// change rotates the identity.
const StoreIdentityPath = "m/0'"

// Keys holds the per-component keys derived for one open call. Wipe it when the
// sub-stores have copied the key material.
type Keys struct {
	Canary []byte
	Record []byte
	FSTree []byte
	Series []byte
	Vector []byte
	Search []byte
	Graphs []byte
	Object []byte
	Events []byte
	Queues []byte
}

// Wipe overwrites the byte key material.
func (k *Keys) Wipe() {
	if k == nil {
		return
	}
	for _, b := range [][]byte{k.Canary, k.Record, k.FSTree, k.Series, k.Vector, k.Search,
		k.Graphs, k.Object, k.Events, k.Queues} {
		wipe(b)
	}
}

func wipe(b []byte) {
	for i := range b {
		b[i] = 0
	}
	runtime.KeepAlive(b)
}

// DeriveFromSeed derives every component key from a 32-byte store seed. The
// caller owns seed and must not wipe it while a returned key is still in use:
// the returned keys are copies. Two seeds share no key material.
func DeriveFromSeed(seed []byte) (*Keys, error) {
	if len(seed) != KeySize {
		return nil, fmt.Errorf("tempest: derive from a %d-byte seed, got %d", KeySize, len(seed))
	}

	master, err := slip21.New(seed)
	if err != nil {
		return nil, fmt.Errorf("tempest: derive master key: %w", err)
	}
	defer master.Destroy()

	derive := func(label string) ([]byte, error) {
		node, err := master.Derive([]byte(label))
		if err != nil {
			return nil, fmt.Errorf("tempest: derive %s key: %w", label, err)
		}
		defer node.Destroy()
		key := node.Key()
		if len(key) != KeySize {
			return nil, fmt.Errorf("tempest: derived %s key has %d bytes", label, len(key))
		}
		return key, nil
	}

	keys := &Keys{}
	labels := []struct {
		label string
		dst   *[]byte
	}{
		{LabelCanary, &keys.Canary},
		{LabelRecord, &keys.Record},
		{LabelFSTree, &keys.FSTree},
		{LabelSeries, &keys.Series},
		{LabelVector, &keys.Vector},
		{LabelSearch, &keys.Search},
		{LabelGraphs, &keys.Graphs},
		{LabelObject, &keys.Object},
		{LabelEvents, &keys.Events},
		{LabelQueues, &keys.Queues},
	}
	for _, item := range labels {
		*item.dst, err = derive(item.label)
		if err != nil {
			keys.Wipe()
			return nil, err
		}
	}
	return keys, nil
}
