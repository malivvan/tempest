// Package tempest exposes a single bbolt-backed store that combines the record,
// fstree, series, vector and other sub-stores behind one password.
//
// The password is stretched with Argon2id using the salt and cost parameters
// kept in the unencrypted system header, then one key is derived per
// sub-store. The password itself is never stored. A sealed canary in the
// Metadata detects a wrong password even for stores created with encryption
// disabled.
//
// The sub-stores are reached through Record, File, Series, Vector, Search,
// Graphs and Objects. Flags reports the persisted encryption flags and Meta
// reports the KDF parameters. Use EncryptNone/Plaintext to create an
// unencrypted store.
package tempest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/malivvan/tempest/internal"
	"github.com/malivvan/tempest/internal/crypto/bip39"
	"github.com/malivvan/tempest/internal/tpm"

	"github.com/malivvan/tempest/metrics"
	eventstore "github.com/malivvan/tempest/store/events"
	"github.com/malivvan/tempest/store/fstree"
	"github.com/malivvan/tempest/store/graphs"
	"github.com/malivvan/tempest/store/ledger"
	"github.com/malivvan/tempest/store/object"
	queuestore "github.com/malivvan/tempest/store/queues"
	"github.com/malivvan/tempest/store/record"
	"github.com/malivvan/tempest/store/search"
	"github.com/malivvan/tempest/store/series"
	"github.com/malivvan/tempest/store/system"
	"github.com/malivvan/tempest/store/vector"
	bolt "go.etcd.io/bbolt"
)

// namedRoot returns the default one-element bucket path for a sub-store.
func namedRoot(name string) [][]byte {
	return [][]byte{[]byte(name)}
}

// Errors returned by the package.
var (
	// ErrClosed is returned by operations on a closed Store.
	ErrClosed = errors.New("tempest: store is closed")

	// ErrInvalidOptions reports a nil Options value or an unusable
	// configuration.
	ErrInvalidOptions = system.ErrInvalidOptions

	// ErrInvalidPassword reports an empty password or a password that does not
	// decrypt the store canary.
	ErrInvalidPassword = system.ErrInvalidPassword

	// ErrPlatformUnavailable reports that a store needs its platform secret and
	// the TPM could not supply it. The caller can retry with
	// Options.Platform.Recovery or RecoverySecret, which reproduce the secret
	// without the TPM that sealed it.
	ErrPlatformUnavailable = errors.New("tempest: platform (TPM) unavailable; supply the recovery phrase")
)

// PlatformOptions enables the platform factor and configures how it is sealed
// and recovered.
//
// The platform factor is a 32-byte secret generated when it is enabled, mixed
// into the store seed and sealed to the local TPM. The secret is never stored
// in the clear: the header keeps only the TPM-sealed blob, and the recovery
// phrase is shown once, at the moment the secret is generated.
//
// It combines with the password, so a store has exactly one of four modes:
// header secret alone, secret + password, secret + platform secret, or
// secret + platform secret + password.
type PlatformOptions struct {
	// Enabled asks for the platform factor. On a new store it generates and
	// seals a secret; on an existing store the header decides, and asking to
	// turn it on is Store.Rotate's job (this returns ErrInvalidOptions).
	Enabled bool

	// Device is the TPM device path. Empty selects /dev/tpmrm0 with a /dev/tpm0
	// fallback.
	Device string

	// PCRs binds the sealed secret to these platform configuration registers,
	// which is an opt-in tamper-evidence measure: a changed register stops the
	// secret from unsealing. Empty seals with no policy, so any boot unseals it.
	PCRs []int

	// Recovery is the BIP39 recovery phrase recorded when the factor was
	// enabled. It reproduces the platform secret without the TPM, so entering
	// it opens a store whose TPM is gone, cleared or re-provisioned. It is
	// mutually exclusive with RecoverySecret.
	Recovery string

	// RecoverySecret is the raw 32-byte platform secret, for callers that kept
	// it themselves instead of the phrase. It is mutually exclusive with
	// Recovery.
	RecoverySecret []byte

	// Mnemonic, when non-nil, receives the recovery phrase exactly once, at the
	// moment a new platform secret is generated. A store that already has the
	// factor never calls it: the phrase cannot be recovered from the store.
	Mnemonic func(string) error
}

// sealPlatform and unsealPlatform are the TPM seam. Production always talks to
// internal/tpm; the variables exist so tests can substitute an in-memory
// stand-in and exercise every factor mode, rotation and recovery path on a
// machine without a TPM.
var (
	sealPlatform   = tpm.Seal
	unsealPlatform = tpm.Unseal
)

// Mode reports which factors the open store requires.
type Mode struct {
	// Password reports whether an Argon2id password is part of the seed.
	Password bool
	// Platform reports whether a TPM-sealed platform secret is part of the seed.
	Platform bool
}

// Mode reports the factor mode of the open store.
func (s *Store) Mode() (Mode, error) {
	if s == nil {
		return Mode{}, ErrClosed
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return Mode{}, ErrClosed
	}
	return Mode{Password: s.header.Password, Platform: s.header.Platform}, nil
}

// validate checks the platform options on their own.
func (p *PlatformOptions) validate() error {
	if p == nil {
		return nil
	}
	if p.Recovery != "" && len(p.RecoverySecret) != 0 {
		return fmt.Errorf("%w: platform recovery and recovery secret are mutually exclusive", ErrInvalidOptions)
	}
	if len(p.RecoverySecret) != 0 && len(p.RecoverySecret) != system.KeySize {
		return fmt.Errorf("%w: platform recovery secret must be %d bytes", ErrInvalidOptions, system.KeySize)
	}
	seen := make(map[int]struct{}, len(p.PCRs))
	for _, pcr := range p.PCRs {
		if pcr < 0 || pcr > system.MaxPCR {
			return fmt.Errorf("%w: platform PCR %d out of range 0-%d", ErrInvalidOptions, pcr, system.MaxPCR)
		}
		if _, dup := seen[pcr]; dup {
			return fmt.Errorf("%w: duplicate platform PCR %d", ErrInvalidOptions, pcr)
		}
		seen[pcr] = struct{}{}
	}
	return nil
}

// resolvePlatformSecret returns the platform factor for an existing store.
// The header decides whether one is required: recovery inputs are only
// meaningful for a store that has the factor, and are refused otherwise.
func (o *Options) resolvePlatformSecret(header system.Header) ([]byte, error) {
	var platform *PlatformOptions
	if o != nil {
		platform = o.Platform
	}
	hasRecovery := platform != nil && (platform.Recovery != "" || len(platform.RecoverySecret) != 0)
	if !header.Platform {
		if hasRecovery {
			return nil, fmt.Errorf("%w: store has no platform factor", ErrInvalidOptions)
		}
		if platform != nil && platform.Enabled {
			return nil, fmt.Errorf("%w: store has no platform factor; use Store.Rotate to add it", ErrInvalidOptions)
		}
		return nil, nil
	}

	if platform != nil {
		if len(platform.RecoverySecret) != 0 {
			return append([]byte(nil), platform.RecoverySecret...), nil
		}
		if platform.Recovery != "" {
			secret, err := bip39.EntropyFromMnemonic(platform.Recovery)
			if err != nil {
				return nil, fmt.Errorf("%w: platform recovery phrase: %w", ErrInvalidPassword, err)
			}
			if len(secret) != system.KeySize {
				return nil, fmt.Errorf("%w: recovery phrase yields %d bytes, want %d", ErrInvalidOptions, len(secret), system.KeySize)
			}
			return secret, nil
		}
	}

	device := ""
	if platform != nil {
		device = platform.Device
	}
	secret, err := unsealPlatform(device, header.PlatformSealed)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPlatformUnavailable, err)
	}
	return secret, nil
}

// ErrCorruptStore reports missing or malformed store Metadata.
var ErrCorruptStore = system.ErrCorruptStore

// Encryption, ledger and KDF identifiers are re-exported from store/system.
const (
	EncryptNone                  = system.EncryptNone
	EncryptRecordKeys            = system.EncryptRecordKeys
	EncryptRecordValues          = system.EncryptRecordValues
	EncryptRecordMetadata        = system.EncryptRecordMetadata
	EncryptFSTreeContent         = system.EncryptFSTreeContent
	EncryptFSTreeMetadata        = system.EncryptFSTreeMetadata
	EncryptSeriesValues          = system.EncryptSeriesValues
	EncryptSeriesNames           = system.EncryptSeriesNames
	EncryptVectorPointIDs        = system.EncryptVectorPointIDs
	EncryptVectorCollectionNames = system.EncryptVectorCollectionNames
	EncryptVectorPoints          = system.EncryptVectorPoints
	EncryptGraphValues           = system.EncryptGraphValues
	EncryptObjectValues          = system.EncryptObjectValues
	EncryptEventsValues          = system.EncryptEventsValues
	EncryptQueuesValues          = system.EncryptQueuesValues
	EncryptRecord                = system.EncryptRecord
	EncryptFSTree                = system.EncryptFSTree
	EncryptSeries                = system.EncryptSeries
	EncryptVector                = system.EncryptVector
	EncryptGraph                 = system.EncryptGraph
	EncryptObject                = system.EncryptObject
	EncryptEvents                = system.EncryptEvents
	EncryptQueues                = system.EncryptQueues
	EncryptAll                   = system.EncryptAll
	LedgerNone                   = system.LedgerNone
	LedgerRecord                 = system.LedgerRecord
	LedgerFSTree                 = system.LedgerFSTree
	LedgerSeries                 = system.LedgerSeries
	LedgerVector                 = system.LedgerVector
	LedgerGraphs                 = system.LedgerGraphs
	LedgerObject                 = system.LedgerObject
	LedgerSearch                 = system.LedgerSearch
	LedgerAll                    = system.LedgerAll
	SaltSize                     = system.SaltSize
	KeySize                      = system.KeySize
	MiB                          = system.MiB
	FastKDFTime                  = system.FastKDFTime
	FastKDFMemory                = system.FastKDFMemory
	FastKDFThreads               = system.FastKDFThreads
	DefaultKDFTime               = system.DefaultKDFTime
	DefaultKDFMemory             = system.DefaultKDFMemory
	DefaultKDFThreads            = system.DefaultKDFThreads
	StrongKDFTime                = system.StrongKDFTime
	StrongKDFMemory              = system.StrongKDFMemory
	StrongKDFThreads             = system.StrongKDFThreads
)

// Store is a single bbolt database that hosts the record, fstree, series,
// vector, search, graphs and object stores.
//
// The store has one optional password and one unencrypted header secret. Every
// sub-store key is derived from the seed built from them.
type Store struct {
	mu sync.RWMutex
	// txMu serializes explicit cross-store write transactions.
	txMu sync.Mutex
	bs   *bolt.DB

	record *record.Store
	fstree *fstree.Store
	series *series.Store
	vector *vector.Store
	search *search.Store
	graphs *graphs.Store
	object *object.Store
	events *eventstore.Store
	queues *queuestore.Store

	// seed is derived from the header secret and the optional factors. Every
	// sub-store key is derived from it.
	seed []byte
	// platform is the resolved platform secret (the TPM-unsealed value or the
	// caller's recovery input), or nil when the store has no platform factor.
	platform []byte
	// header is the unencrypted header this store was opened with.
	header system.Header
	// flags is the concrete set of enabled encryption component bits.
	flags uint16

	// ledger records events for the enabled stores, or nil when disabled.
	ledger *ledger.Recorder
	// ledgerFlags is the concrete set of enabled ledger component bits.
	ledgerFlags uint16
	// ledgerIdentity is the key that signs new events; ledgerIdentities is the
	// set of accepted public keys (current plus previous rotations).
	ledgerIdentity   ed25519.PrivateKey
	ledgerIdentities []ed25519.PublicKey

	// retrievalMu guards the optional retrieval-event sink.
	retrievalMu   sync.RWMutex
	retrievalSink func(RetrievalEvent)

	// linksMu guards the in-memory entity-link registry used by Forget/Orphans.
	linksMu sync.RWMutex
	links   []LinkSpec

	// quotaMu guards the optional byte quota checked by CheckQuota.
	quotaMu sync.RWMutex
	quota   Quota

	// opts are what this store was opened with.
	opts Options
}

// wipeSecret overwrites derived key material this package still holds.
func wipeSecret(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// Compression selects Zstd compression across the sub-stores. It is a write-time
// preference: reads always auto-detect the envelope, so a store written
// compressed stays readable with compression disabled, and existing stores are
// unaffected. Compression is applied on the plaintext side of encryption.
type Compression struct {
	// Enable compresses new values in every sub-store.
	Enable bool
	// Level is the Zstandard level; 0 selects the default.
	Level int
	// MinSize skips values smaller than this many bytes. Zero tries every value.
	MinSize int
}

// Dedup selects content-addressed deduplication for the stores that support it.
type Dedup struct {
	// FSTree deduplicates fstree chunks by content hash. It implies chunked
	// content and therefore content encryption, so it requires a store whose
	// fstree content is encrypted.
	FSTree bool
	// Objects deduplicates object-store content by hash, across keys and
	// buckets.
	Objects bool
}

// ScopeOptions selects which sub-stores enforce the context ownership scope.
// Its zero value disables scoping everywhere, which keeps the on-disk layout of
// every store byte-identical to a build without scoping.
type ScopeOptions struct {
	// Record names the tenant, subject and visibility fields on every mapped
	// type. A zero value leaves the record store unscoped.
	Record record.ScopeFields
	// Search, Object and Vector enable scoping for those stores, which stamp
	// and filter the reserved keys they own. Vector scoping applies to every
	// collection created through the store.
	Search bool
	Object bool
	Vector bool
}

// Options configures Open.
//
// Password is required and is never stored: it is stretched with Argon2id and
// the result is used to derive one key per sub-store. The bbolt handle is
// configured from DefaultBoltOptions; the fields at the end of the struct
// override the settings a caller may reasonably need, and every other bbolt
// setting is taken from that variable unchanged.
type Options struct {
	// RecordSerializers holds the binco serializers for the record types the
	// application maps. A nil set uses the record store's deterministic
	// fallback encoder.
	RecordSerializers *record.SerializerSet

	// Password is optional. When set, Argon2id stretches it and the result is
	// mixed into the store seed; when empty the store is passwordless and its
	// keys derive from the header secret alone. Store.Rotate can set, change or
	// remove the password later, re-keying the data.
	//
	// Go strings are immutable, so the password cannot be reliably wiped from
	// memory; only the temporary []byte copy used for derivation is zeroed.
	// Callers that need stronger erasure should keep the password out of
	// long-lived process memory themselves.
	Password string

	// KDFTime, KDFMemory (KiB) and KDFThreads select the Argon2id cost
	// parameters for a new store. All zero selects the DefaultKDF* values; a
	// partial set is rejected. They are ignored when opening an existing
	// store, whose stored parameters always win.
	KDFTime    uint32
	KDFMemory  uint32
	KDFThreads uint8

	// Platform adds the local TPM as a third seed factor. A nil value leaves
	// it out; Enabled asks for it on a new store. See PlatformOptions.
	Platform *PlatformOptions

	// Encrypt selects which components are encrypted. The zero value selects
	// EncryptAll (every component); EncryptNone disables encryption entirely;
	// any other value selects the components whose bits are set. The selection
	// is per open: an existing store's markers catch a mismatch instead of the
	// choice being stored anywhere.
	Encrypt uint16

	// Ledger selects which sub-stores record the tamper-evident ledger. The
	// zero value selects LedgerAll (every store); LedgerNone disables the
	// ledger; any other value selects the stores whose bits are set. The
	// selection is a per-open runtime choice, not persisted.
	Ledger uint16

	// UseQuant enables vector quantization in the vector sub-store.
	UseQuant bool

	// Quantizer compresses vectors when UseQuant is enabled. A nil Quantizer
	// selects the default SQ8 quantizer.
	Quantizer vector.Quantizer

	// Metrics, when non-nil, receives operation counters, latency histograms
	// and ledger spans from every sub-store. A nil Observer disables
	// instrumentation and costs only a nil check per operation.
	//
	// tempest does not depend on a metrics library: implement
	// metrics.Observer to forward to Prometheus, OpenTelemetry or anything
	// else. See the metrics package for the metric names and labels.
	Metrics metrics.Observer

	// Scope opts each sub-store into store-enforced ownership. The record store
	// names the struct fields that carry the scope; the other stores stamp and
	// filter the reserved keys they own. A scoped store fails closed without a
	// context scope (see record.WithScope).
	Scope ScopeOptions

	// Compression selects Zstd compression for the sub-stores' values. Zero
	// disables it.
	Compression Compression

	// Dedup selects content-addressed deduplication for the file and object
	// stores. Zero disables it. A dedup store records its layout and must be
	// reopened with the same settings.
	Dedup Dedup

	// Expiry enables per-record expiry metadata and read-time exclusion of
	// expired records. It is a write-time preference stored with the record
	// store's capability bits, so reopening without it still excludes expired
	// records.
	Expiry bool

	// Tombstone enables soft delete for the record store. It is a write-time
	// preference stored with the capability bits, so reopening without it still
	// hides soft-deleted records.
	Tombstone bool

	// History records a revision for every record create, update and hard
	// delete. It is stored with the record store's capability bits, so
	// reopening without it keeps recording history.
	History bool

	// RecordSchemas registers typed validation and migration plans for the
	// record store. A type without an entry keeps the permissive default.
	RecordSchemas []record.TypeSchema

	// Quota caps the measured bytes of named stores for CheckQuota. It is not
	// enforced inside every write path; call CheckQuota at your write boundary.
	Quota Quota

	// Timeout bounds how long Open waits for bbolt's exclusive file lock before
	// failing. A zero Timeout selects DefaultBoltOptions.Timeout (two seconds),
	// not bbolt's wait-forever. A negative value is ignored for the same
	// reason: waiting forever is never a supported mode.
	Timeout time.Duration

	// InitialMmapSize pre-sizes the database mapping in bytes. Zero selects
	// DefaultBoltOptions.InitialMmapSize (grow on demand). Raising it avoids
	// remapping while long read transactions are open, but on Windows bbolt
	// resizes the file to that size immediately.
	InitialMmapSize int

	// MaxSize caps the database file size in bytes. Zero selects
	// DefaultBoltOptions.MaxSize (no cap).
	MaxSize int

	// Mlock pins the database mapping in memory. The default is false, which
	// keeps the mapping reclaimable; locking a growing store can exhaust RAM.
	Mlock bool

	// NoSync disables the fdatasync of each committed transaction. The default
	// is false. Setting it true trades crash durability for write throughput;
	// use it only for data that can be rebuilt after a power loss.
	NoSync bool

	// Logger receives bbolt's internal diagnostics. A nil Logger selects
	// bbolt's discard logger, so tempest emits no database paths, keys or
	// contents by default.
	Logger bolt.Logger

	// BoltOptions, when non-nil, is the base bbolt configuration for the
	// handle Open creates. Fields left at their zero value keep bbolt's own zero
	// value, except that a zero Timeout still falls back to the documented
	// two-second lock timeout. When nil, DefaultBoltOptions is used unchanged.
	//
	// The passthrough fields above (Timeout, InitialMmapSize, MaxSize, Mlock,
	// NoSync, Logger) are applied on top of whichever base is selected. Treat
	// the value as read-only: Open copies it before applying those fields.
	BoltOptions *bolt.Options
}

// defaultBoltLockTimeout bounds how long Open waits for the exclusive file
// lock. bbolt treats a zero Timeout as "wait forever"; a stale lock would then
// hang the opening process instead of reporting a second instance.
const defaultBoltLockTimeout = 2 * time.Second

// DefaultBoltOptions is the complete bbolt.Options tempest applies when it
// opens the database handle.
//
// Every field is set explicitly, including the ones that keep bbolt's zero
// value, so the defaults do not drift when bbolt changes its own defaults and
// the reason for each value is visible next to it. Crash consistency comes
// first: an acknowledged write must survive a power loss, and a crash mid-write
// must reopen as the last committed transaction. Throughput is the second
// consideration, mostly through the freelist type and by not adding tuning that
// costs memory, file size or portability.
//
// It is a variable so a caller that opens a bbolt handle itself — for example
// to pass the same database to record.Open or fstree.Open — can reuse the
// settings. Treat it as read-only: take a copy before changing a field.
//
//	opts := tempest.DefaultBoltOptions
//	opts.Timeout = time.Minute
//	bdb, err := bolt.Open(path, 0o600, &opts)
//
// Open builds its handle from a copy of this value and applies the corresponding
// tempest.Options fields on top. Fields without such a passthrough (NoGrowSync,
// NoFreelistSync, FreelistType, PreLoadFreelist, MmapFlags, PageSize, OpenFile,
// ReadOnly, NoStatistics) always come from here.
var DefaultBoltOptions = bolt.Options{
	// Timeout: bbolt's zero value waits forever for the exclusive file
	// lock. Two seconds lets another process finish a clean shutdown and
	// still fails a stale or hung lock instead of blocking the agent that
	// owns the memories.
	Timeout: defaultBoltLockTimeout,

	// NoGrowSync: false truncates and fsyncs the file extension before any
	// page is written into it, so a crash cannot leave a mapping over a
	// tail that was never persisted (zero-filled pages, SIGBUS on the next
	// access). It costs one extra sync per growth, not per commit.
	NoGrowSync: false,

	// NoFreelistSync: false writes the free-page list in the same
	// transaction that frees the pages. Reopen then reads one page instead
	// of scanning the whole file to rebuild the list, and a freed page is
	// never reused without a durable record of the free.
	NoFreelistSync: false,

	// PreLoadFreelist: bbolt loads the freelist at open for a writable
	// database regardless. Setting it keeps the struct complete and makes
	// the one-time read at open explicit instead of implied.
	PreLoadFreelist: true,

	// FreelistType: the array freelist scans free spans linearly once a
	// long-lived, frequently updated store fragments, which is the normal
	// shape of an agent's memory store. The hashmap freelist keeps
	// allocation fast, persists the same on-disk format and therefore
	// changes nothing about crash safety.
	FreelistType: bolt.FreelistMapType,

	// ReadOnly: tempest has to create and migrate its system header, so the
	// handle is always writable. A read-only handle fails once
	// LoadOrCreate needs to write and is not a supported Open mode.
	ReadOnly: false,

	// MmapFlags: zero keeps the OS default mapping. MAP_POPULATE is
	// Linux-only and only moves page faults to open time; a wrong or
	// non-portable flag makes the mapping fail or behave differently per
	// platform.
	MmapFlags: 0,

	// InitialMmapSize: zero grows the mapping on demand. Pre-sizing makes
	// read transactions less likely to block writers, but on Windows it
	// resizes the file to that size immediately, so a default would impose
	// an arbitrary file size on every store. Callers holding long read
	// transactions open can raise it themselves.
	InitialMmapSize: 0,

	// PageSize: zero uses the OS page size, which bbolt also records in the
	// file header. Overriding it changes the on-disk layout and makes the
	// store unreadable on a host with a different page size.
	PageSize: 0,

	// MaxSize: zero means no cap. A cap turns "the disk is full" into an
	// opaque write error and can leave a store that cannot grow; disk
	// quotas and monitoring belong outside the database.
	MaxSize: 0,

	// NoSync: false fdatasyncs the data pages, writes the meta page, then
	// fdatasyncs again. That order is what makes a crash leave either the
	// old or the new transaction; NoSync true acknowledges writes that a
	// power loss can still discard.
	NoSync: false,

	// OpenFile: nil selects os.OpenFile, so the mode passed to Open applies
	// and callers can still inject a custom file (test hooks, in-memory or
	// filesystem-level encryption) themselves.
	OpenFile: nil,

	// Mlock: false keeps the mapping reclaimable. Locking a growing
	// multi-gigabyte memory store can exhaust RAM and get the process
	// killed; callers that can afford the RSS opt in.
	Mlock: false,

	// Logger: nil selects bbolt's discard logger. tempest must not emit
	// database paths, keys or contents by default; a caller that wants
	// bbolt's internal diagnostics injects a logger explicitly.
	Logger: nil,

	// NoStatistics: false keeps bbolt's per-transaction and freelist
	// statistics available through Stats. The cost is small next to sealing
	// and fsync, and without them a write-latency regression is hard to
	// explain.
	NoStatistics: false,
}

// boltOptions builds the bbolt.Options for Open from a copy of
// DefaultBoltOptions with the passthrough fields of Options applied.
//
// Overrides are applied only when they ask for something other than the
// default, so the zero value of Options selects DefaultBoltOptions unchanged
// and an explicit choice always wins. The caller's Options is never mutated.
func (o *Options) boltOptions() bolt.Options {
	opts := DefaultBoltOptions
	if o == nil {
		return opts
	}
	if o.BoltOptions != nil {
		opts = *o.BoltOptions
		if opts.Timeout <= 0 {
			opts.Timeout = defaultBoltLockTimeout
		}
	}
	if o.Timeout > 0 {
		opts.Timeout = o.Timeout
	}
	if o.InitialMmapSize > 0 {
		opts.InitialMmapSize = o.InitialMmapSize
	}
	if o.MaxSize > 0 {
		opts.MaxSize = o.MaxSize
	}
	if o.Mlock {
		opts.Mlock = true
	}
	if o.NoSync {
		opts.NoSync = true
	}
	if o.Logger != nil {
		opts.Logger = o.Logger
	}
	return opts
}

// Validate checks the options that apply when a store is created: the password,
// the Argon2id parameter set, the encryption selection and the ledger flags.
// Open ignores the KDF costs and the encryption selection for an existing
// store; this method validates them as they would apply to a new store, so
// callers can check their configuration before creating one.
//
// A nil receiver reports ErrInvalidOptions: there is nothing to validate. Open
// treats a nil Options as all-defaults instead, and then fails on the missing
// password with ErrInvalidPassword.
func (o *Options) Validate() error {
	if o == nil {
		return fmt.Errorf("%w: options are required", ErrInvalidOptions)
	}
	if !system.ValidEncryption(o.Encrypt) {
		return fmt.Errorf("%w: unknown encryption selection %#x", ErrInvalidOptions, o.Encrypt)
	}
	if !system.ValidLedger(o.Ledger) {
		return fmt.Errorf("%w: unknown ledger selection %#x", ErrInvalidOptions, o.Ledger)
	}
	switch {
	case o.KDFTime == 0 && o.KDFMemory == 0 && o.KDFThreads == 0:
	case o.KDFTime == 0 || o.KDFMemory == 0 || o.KDFThreads == 0:
		return fmt.Errorf("%w: incomplete KDF parameters", ErrInvalidOptions)
	default:
		if err := system.ValidateKDFParams(o.KDFTime, o.KDFMemory, o.KDFThreads, ErrInvalidOptions); err != nil {
			return err
		}
	}
	return nil
}

// encryptionFlags returns the per-open encryption selection. Zero means every
// component and EncryptNone means none.
func (o *Options) encryptionFlags() uint16 {
	if o == nil {
		return EncryptAll
	}
	return o.Encrypt
}

// ledgerFlags returns the per-open ledger selection. Zero means every store and
// LedgerNone means none.
func (o *Options) ledgerFlags() uint16 {
	if o == nil {
		return LedgerAll
	}
	return o.Ledger
}

// ledgerForwarder sends a sub-store's ledger entries to the recorder the root
// store currently holds. Rotation replaces that recorder, so the sink has to
// read it per call instead of capturing it at open time.
type ledgerForwarder struct {
	store *Store
}

// Record implements ledger.Sink.
func (f ledgerForwarder) Record(entry ledger.Entry) error {
	if f.store == nil {
		return nil
	}
	f.store.mu.RLock()
	recorder := f.store.ledger
	f.store.mu.RUnlock()
	if recorder == nil {
		return nil
	}
	return recorder.Record(entry)
}

// Open opens (or creates) a Store at path.
//
// A database with no header is created: a random 32-byte secret is written to
// the unencrypted header, the optional password determines the Argon2id
// settings, and the store seed is derived from them. An existing database
// loads the header and derives the same seed; a missing or wrong password
// fails with ErrInvalidPassword. An interrupted password rotation is finished
// before the store is served.
//
// A nil options value is accepted and selects the defaults. The caller's
// Options is never mutated; the bbolt handle is configured from a copy.
func Open(ctx context.Context, path string, mode os.FileMode, options *Options) (*Store, error) {
	effective := Options{}
	if options != nil {
		effective = *options
	}
	options = &effective

	if err := options.validateForOpen(); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	bboltOpts := options.boltOptions()
	bdb, err := bolt.Open(path, mode, &bboltOpts)
	if err != nil {
		return nil, err
	}
	opened := false
	defer func() {
		if !opened {
			_ = bdb.Close()
		}
	}()

	flags := system.EncryptionMask(options.encryptionFlags())
	if options.Dedup.FSTree && !system.HasFlag(flags, EncryptFSTreeContent) {
		return nil, fmt.Errorf("%w: file dedup requires encrypted file content", ErrInvalidOptions)
	}

	header, found, err := system.ReadHeader(bdb)
	if err != nil {
		return nil, err
	}
	var seed, platformSecret []byte
	if !found {
		seed, platformSecret, header, err = createStoreHeader(bdb, options)
		if err != nil {
			return nil, err
		}
	} else {
		platformSecret, err = options.resolvePlatformSecret(header)
		if err != nil {
			return nil, err
		}
		seed, err = system.DeriveStoreSeed(header.Secret[:], options.Password, header.Salt, header.KDFTime, header.KDFMemory, header.KDFThreads, platformSecret)
		if err != nil {
			wipeSecret(platformSecret)
			return nil, err
		}
		if err := system.VerifyStoreCanary(seed, header.Password, header.Platform, header.Canary); err != nil {
			wipeSecret(seed)
			return nil, fmt.Errorf("%w: %w", ErrInvalidPassword, err)
		}
	}

	pending, hasPending, err := system.ReadPendingRotation(bdb)
	if err != nil {
		return nil, err
	}
	if hasPending {
		seed, header, err = finishPendingRotation(ctx, bdb, options, flags, seed, header, pending, platformSecret)
		if err != nil {
			return nil, err
		}
	}

	keys, err := system.DeriveFromSeed(seed)
	if err != nil {
		wipeSecret(seed)
		return nil, err
	}
	s := &Store{
		bs:          bdb,
		quota:       options.Quota,
		opts:        *options,
		seed:        seed,
		platform:    platformSecret,
		header:      header,
		flags:       flags,
		ledgerFlags: system.LedgerMask(options.ledgerFlags()),
	}
	if err := s.initLedger(); err != nil {
		keys.Wipe()
		wipeSecret(seed)
		return nil, err
	}
	if err := s.openSubStores(ctx, keys); err != nil {
		keys.Wipe()
		wipeSecret(seed)
		return nil, err
	}
	keys.Wipe()
	opened = true
	return s, nil
}

// createStoreHeader generates the secret and optional password metadata for a
// new database, derives the seed and writes the header.
func createStoreHeader(bdb *bolt.DB, options *Options) (seed, platformSecret []byte, header system.Header, err error) {
	secret, err := system.NewSecret()
	if err != nil {
		return nil, nil, system.Header{}, err
	}
	var secretArr [system.KeySize]byte
	copy(secretArr[:], secret)

	var salt []byte
	kdf := system.KDFParams{}
	if options.Password != "" {
		if salt, err = system.NewSalt(); err != nil {
			return nil, nil, system.Header{}, err
		}
		if kdf, err = resolveKDF(options); err != nil {
			return nil, nil, system.Header{}, err
		}
	}

	var sealed []byte
	var pcrs []int
	if options.Platform != nil && options.Platform.Enabled {
		platformSecret, sealed, err = options.Platform.create()
		if err != nil {
			return nil, nil, system.Header{}, err
		}
		pcrs = append([]int(nil), options.Platform.PCRs...)
	}

	seed, err = system.DeriveStoreSeed(secret, options.Password, salt, kdf.Time, kdf.Memory, kdf.Threads, platformSecret)
	if err != nil {
		wipeSecret(platformSecret)
		return nil, nil, system.Header{}, err
	}
	canary, err := system.SealStoreCanary(seed, options.Password != "", len(sealed) != 0)
	if err != nil {
		wipeSecret(seed)
		wipeSecret(platformSecret)
		return nil, nil, system.Header{}, err
	}
	h := system.Header{
		Secret:         secretArr,
		Password:       options.Password != "",
		Salt:           salt,
		KDFTime:        kdf.Time,
		KDFMemory:      kdf.Memory,
		KDFThreads:     kdf.Threads,
		Platform:       len(sealed) != 0,
		PlatformSealed: sealed,
		PlatformPCRs:   pcrs,
		Canary:         canary,
	}
	if err := system.CreateHeader(bdb, h); err != nil {
		wipeSecret(seed)
		wipeSecret(platformSecret)
		return nil, nil, system.Header{}, err
	}
	return seed, platformSecret, h, nil
}

// create generates a platform secret, records its recovery phrase exactly once
// and seals it to the TPM.
func (p *PlatformOptions) create() (secret, sealed []byte, err error) {
	if p.Recovery != "" || len(p.RecoverySecret) != 0 {
		return nil, nil, fmt.Errorf("%w: a new store generates its own platform secret", ErrInvalidOptions)
	}
	secret, err = newPlatformSecret()
	if err != nil {
		return nil, nil, err
	}
	mnemonic, err := bip39.NewMnemonic(secret)
	if err != nil {
		wipeSecret(secret)
		return nil, nil, fmt.Errorf("tempest: encode platform recovery phrase: %w", err)
	}
	if p.Mnemonic != nil {
		if err := p.Mnemonic(mnemonic); err != nil {
			wipeSecret(secret)
			return nil, nil, fmt.Errorf("tempest: platform recovery phrase callback: %w", err)
		}
	}
	sealed, err = sealPlatform(p.Device, secret, p.PCRs)
	if err != nil {
		wipeSecret(secret)
		return nil, nil, fmt.Errorf("%w: %w", ErrPlatformUnavailable, err)
	}
	return secret, sealed, nil
}

// newPlatformSecret returns a fresh random platform secret.
func newPlatformSecret() ([]byte, error) {
	secret := make([]byte, system.KeySize)
	if _, err := rand.Read(secret); err != nil {
		return nil, fmt.Errorf("tempest: generate platform secret: %w", err)
	}
	return secret, nil
}

func resolveKDF(options *Options) (system.KDFParams, error) {
	switch {
	case options.KDFTime == 0 && options.KDFMemory == 0 && options.KDFThreads == 0:
		return system.DefaultKDFParams(), nil
	case options.KDFTime == 0 || options.KDFMemory == 0 || options.KDFThreads == 0:
		return system.KDFParams{}, fmt.Errorf("%w: incomplete KDF parameters", ErrInvalidOptions)
	}
	if err := system.ValidateKDFParams(options.KDFTime, options.KDFMemory, options.KDFThreads, ErrInvalidOptions); err != nil {
		return system.KDFParams{}, err
	}
	return system.KDFParams{Time: options.KDFTime, Memory: options.KDFMemory, Threads: options.KDFThreads}, nil
}

// validateForOpen checks the options an open actually uses.
func (o *Options) validateForOpen() error {
	if !system.ValidEncryption(o.Encrypt) {
		return fmt.Errorf("%w: unknown encryption selection %#x", ErrInvalidOptions, o.Encrypt)
	}
	if !system.ValidLedger(o.Ledger) {
		return fmt.Errorf("%w: unknown ledger selection %#x", ErrInvalidOptions, o.Ledger)
	}
	if o.KDFTime != 0 || o.KDFMemory != 0 || o.KDFThreads != 0 {
		if o.KDFTime == 0 || o.KDFMemory == 0 || o.KDFThreads == 0 {
			return fmt.Errorf("%w: incomplete KDF parameters", ErrInvalidOptions)
		}
		if err := system.ValidateKDFParams(o.KDFTime, o.KDFMemory, o.KDFThreads, ErrInvalidOptions); err != nil {
			return err
		}
	}
	return o.Platform.validate()
}

// initLedger derives the single store identity and builds the recorder.
func (s *Store) initLedger() error {
	if s.ledgerFlags == 0 {
		return nil
	}
	pub, priv, err := ledger.DeriveKey(s.seed, system.StoreIdentityPath)
	if err != nil {
		return fmt.Errorf("tempest: derive ledger identity: %w", err)
	}
	s.ledgerIdentity = priv
	s.ledgerIdentities = s.ledgerIdentities[:0]
	s.ledgerIdentities = append(s.ledgerIdentities, pub)
	for _, id := range s.header.PreviousIdentities {
		s.ledgerIdentities = append(s.ledgerIdentities, append(ed25519.PublicKey(nil), id...))
	}
	s.ledger = ledger.NewRecorder(s.bs, priv)
	return nil
}

// ledgerSink is a forwarder, not a snapshot: a rotation may swap s.ledger for a
// recorder that signs with new keys, and the sub-stores must follow it.
func (s *Store) ledgerSink() func(uint16) ledger.Sink {
	flags := s.ledgerFlags
	return func(flag uint16) ledger.Sink {
		if !system.HasFlag(flags, flag) {
			return nil
		}
		return ledgerForwarder{store: s}
	}
}

// openSubStores binds every sub-store to its derived key and conventional root.
func (s *Store) openSubStores(ctx context.Context, keys *system.Keys) error {
	var err error
	if s.record, err = s.openRecord(ctx, keys.Record); err != nil {
		return fmt.Errorf("tempest: open record store: %w", err)
	}
	if s.fstree, err = s.openFstree(ctx, keys.FSTree); err != nil {
		return fmt.Errorf("tempest: open fstree store: %w", err)
	}
	if s.series, err = s.openSeries(ctx, keys.Series); err != nil {
		return fmt.Errorf("tempest: open series store: %w", err)
	}
	if s.search, err = s.openSearch(ctx, keys.Search); err != nil {
		return fmt.Errorf("tempest: open search store: %w", err)
	}
	if s.graphs, err = s.openGraphs(ctx, keys.Graphs); err != nil {
		return fmt.Errorf("tempest: open graphs store: %w", err)
	}
	if s.object, err = s.openObject(ctx, keys.Object); err != nil {
		return fmt.Errorf("tempest: open object store: %w", err)
	}
	if s.vector, err = s.openVector(ctx, keys.Vector); err != nil {
		return fmt.Errorf("tempest: open vector store: %w", err)
	}
	if s.events, err = s.openEvents(ctx, keys.Events); err != nil {
		return fmt.Errorf("tempest: open events store: %w", err)
	}
	if s.queues, err = s.openQueues(ctx, keys.Queues); err != nil {
		return fmt.Errorf("tempest: open queues store: %w", err)
	}
	return nil
}

func (s *Store) openRecord(ctx context.Context, key []byte) (*record.Store, error) {
	return record.Open(ctx, s.bs, record.Config{
		Root:            namedRoot(internal.RECORD),
		Serializers:     s.opts.RecordSerializers,
		Secret:          key,
		EncryptKeys:     system.HasFlag(s.flags, EncryptRecordKeys),
		EncryptValues:   system.HasFlag(s.flags, EncryptRecordValues),
		EncryptMetadata: system.HasFlag(s.flags, EncryptRecordMetadata),
		Compress:        s.opts.Compression.Enable,
		CompressLevel:   s.opts.Compression.Level,
		MinCompress:     s.opts.Compression.MinSize,
		Expiry:          s.opts.Expiry,
		Tombstone:       s.opts.Tombstone,
		History:         s.opts.History,
		ScopeFields:     s.opts.Scope.Record,
		Schemas:         s.opts.RecordSchemas,
		Ledger:          s.ledgerSink()(LedgerRecord),
		Metrics:         s.opts.Metrics,
	})
}

func (s *Store) openFstree(ctx context.Context, key []byte) (*fstree.Store, error) {
	return fstree.Open(ctx, s.bs, fstree.Config{
		Root:            namedRoot(internal.FSTREE),
		Secret:          key,
		EncryptMetadata: system.HasFlag(s.flags, EncryptFSTreeMetadata),
		EncryptContent:  system.HasFlag(s.flags, EncryptFSTreeContent),
		Dedup:           s.opts.Dedup.FSTree,
		Compress:        s.opts.Compression.Enable,
		CompressLevel:   s.opts.Compression.Level,
		MinCompress:     s.opts.Compression.MinSize,
		Ledger:          s.ledgerSink()(LedgerFSTree),
		Metrics:         s.opts.Metrics,
	})
}

func (s *Store) openSeries(ctx context.Context, key []byte) (*series.Store, error) {
	return series.Open(ctx, s.bs, series.Config{
		Root:               namedRoot(internal.SERIES),
		Secret:             key,
		EncryptValues:      system.HasFlag(s.flags, EncryptSeriesValues),
		EncryptSeriesNames: system.HasFlag(s.flags, EncryptSeriesNames),
		Compress:           s.opts.Compression.Enable,
		CompressLevel:      s.opts.Compression.Level,
		MinCompress:        s.opts.Compression.MinSize,
		Ledger:             s.ledgerSink()(LedgerSeries),
		Metrics:            s.opts.Metrics,
	})
}

func (s *Store) openSearch(ctx context.Context, key []byte) (*search.Store, error) {
	return search.Open(ctx, s.bs, search.Config{
		Root:          namedRoot(internal.SEARCH),
		Scope:         s.opts.Scope.Search,
		Secret:        key,
		EncryptValues: system.HasFlag(s.flags, EncryptRecordValues),
		Compress:      s.opts.Compression.Enable,
		CompressLevel: s.opts.Compression.Level,
		MinCompress:   s.opts.Compression.MinSize,
		Ledger:        s.ledgerSink()(LedgerSearch),
		Metrics:       s.opts.Metrics,
	})
}

func (s *Store) openGraphs(ctx context.Context, key []byte) (*graphs.Store, error) {
	return graphs.Open(ctx, s.bs, graphs.Config{
		Root:          namedRoot(internal.GRAPHS),
		Secret:        key,
		EncryptValues: system.HasFlag(s.flags, EncryptGraphValues),
		Compress:      s.opts.Compression.Enable,
		CompressLevel: s.opts.Compression.Level,
		MinCompress:   s.opts.Compression.MinSize,
		Ledger:        s.ledgerSink()(LedgerGraphs),
		Metrics:       s.opts.Metrics,
	})
}

func (s *Store) openObject(ctx context.Context, key []byte) (*object.Store, error) {
	return object.Open(ctx, s.bs, object.Config{
		Root:          namedRoot(internal.OBJECT),
		Scope:         s.opts.Scope.Object,
		Secret:        key,
		EncryptValues: system.HasFlag(s.flags, EncryptObjectValues),
		Dedup:         s.opts.Dedup.Objects,
		Compress:      s.opts.Compression.Enable,
		CompressLevel: s.opts.Compression.Level,
		MinCompress:   s.opts.Compression.MinSize,
		Ledger:        s.ledgerSink()(LedgerObject),
		Metrics:       s.opts.Metrics,
	})
}

func (s *Store) openVector(ctx context.Context, key []byte) (*vector.Store, error) {
	return vector.Open(ctx, s.bs, vector.Config{
		Root:                   namedRoot(internal.VECTOR),
		Scope:                  s.opts.Scope.Vector,
		Secret:                 key,
		UseQuant:               s.opts.UseQuant,
		Quantizer:              s.opts.Quantizer,
		EncryptPoints:          system.HasFlag(s.flags, EncryptVectorPoints),
		EncryptPointIDs:        system.HasFlag(s.flags, EncryptVectorPointIDs),
		EncryptCollectionNames: system.HasFlag(s.flags, EncryptVectorCollectionNames),
		Compress:               s.opts.Compression.Enable,
		CompressLevel:          s.opts.Compression.Level,
		MinCompress:            s.opts.Compression.MinSize,
		Ledger:                 s.ledgerSink()(LedgerVector),
		Metrics:                s.opts.Metrics,
		SharedDB:               true,
	})
}

func (s *Store) openEvents(ctx context.Context, key []byte) (*eventstore.Store, error) {
	return eventstore.Open(ctx, s.bs, eventstore.Config{
		Root:          namedRoot(internal.EVENTS),
		Secret:        key,
		EncryptValues: system.HasFlag(s.flags, EncryptEventsValues),
		Compress:      s.opts.Compression.Enable,
		CompressLevel: s.opts.Compression.Level,
		MinCompress:   s.opts.Compression.MinSize,
		Metrics:       s.opts.Metrics,
	})
}

func (s *Store) openQueues(ctx context.Context, key []byte) (*queuestore.Store, error) {
	return queuestore.Open(ctx, s.bs, queuestore.Config{
		Root:          namedRoot(internal.QUEUES),
		Secret:        key,
		EncryptValues: system.HasFlag(s.flags, EncryptQueuesValues),
		Compress:      s.opts.Compression.Enable,
		CompressLevel: s.opts.Compression.Level,
		MinCompress:   s.opts.Compression.MinSize,
		Metrics:       s.opts.Metrics,
	})
}

// Record returns the record sub-store. Extra path segments select a rooted view
// of the same store instead of the conventional root (internal.RECORD).
func (s *Store) Record(path ...string) *record.Store {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil || s.record == nil {
		return nil
	}
	if len(path) == 0 {
		return s.record
	}
	return s.record.WithRoot(path...)
}

// Fstree returns the file-system sub-store. Extra path segments select a rooted
// view.
func (s *Store) Fstree(path ...string) *fstree.Store {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil || s.fstree == nil {
		return nil
	}
	if len(path) == 0 {
		return s.fstree
	}
	return s.fstree.WithRoot(path...)
}

// Series returns the time-series sub-store. Extra path segments select a rooted
// view.
func (s *Store) Series(path ...string) *series.Store {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil || s.series == nil {
		return nil
	}
	if len(path) == 0 {
		return s.series
	}
	return s.series.WithRoot(path...)
}

// Vector returns the vector sub-store. Extra path segments select a rooted view.
func (s *Store) Vector(path ...string) *vector.Store {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil || s.vector == nil {
		return nil
	}
	if len(path) == 0 {
		return s.vector
	}
	return s.vector.WithRoot(path...)
}

// Objects returns the flat object sub-store. Extra path segments select a
// rooted view.
func (s *Store) Objects(path ...string) *object.Store {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil || s.object == nil {
		return nil
	}
	if len(path) == 0 {
		return s.object
	}
	return s.object.WithRoot(path...)
}

// Events returns the append-only event-stream sub-store.
func (s *Store) Events() *eventstore.Store {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return nil
	}
	return s.events
}

// Queues returns the durable job and lease registry.
func (s *Store) Queues() *queuestore.Store {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return nil
	}
	return s.queues
}

// Graphs returns the property-graph sub-store. Extra path segments select a
// rooted view.
func (s *Store) Graphs(path ...string) *graphs.Store {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil || s.graphs == nil {
		return nil
	}
	if len(path) == 0 {
		return s.graphs
	}
	return s.graphs.WithRoot(path...)
}

// Search returns the full-text sub-store. Extra path segments select a rooted
// view.
func (s *Store) Search(path ...string) *search.Store {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil || s.search == nil {
		return nil
	}
	if len(path) == 0 {
		return s.search
	}
	return s.search.WithRoot(path...)
}

// Meta returns the header's salt and Argon2id costs (zero when the store is
// passwordless) and the concrete encryption flags in force. A closed store
// returns ErrClosed.
func (s *Store) Meta() (salt []byte, time, memory uint32, threads uint8, flags uint16, err error) {
	if s == nil {
		return nil, 0, 0, 0, 0, ErrClosed
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return nil, 0, 0, 0, 0, ErrClosed
	}
	return append([]byte(nil), s.header.Salt...), s.header.KDFTime, s.header.KDFMemory, s.header.KDFThreads, system.EncryptionSelection(s.flags), nil
}

// Flags returns the encryption selection in force, in the same vocabulary as
// Options.Encrypt: EncryptAll when every component is encrypted, EncryptNone
// when none is, and the component bits otherwise. The report can be fed back
// into Options.Encrypt on a reopen. A nil or closed store returns EncryptNone.
func (s *Store) Flags() uint16 {
	if s == nil {
		return EncryptNone
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return EncryptNone
	}
	return system.EncryptionSelection(s.flags)
}

// LedgerFlags returns the ledger selection in force, in the same vocabulary as
// Options.Ledger: LedgerAll when every store is recorded, LedgerNone when the
// ledger is off, and the component bits otherwise. A nil or closed store
// returns LedgerNone.
func (s *Store) LedgerFlags() uint16 {
	if s == nil {
		return LedgerNone
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return LedgerNone
	}
	return system.LedgerSelection(s.ledgerFlags)
}

// Ledger returns the recorder backing the ledger, or nil when it is disabled.
func (s *Store) Ledger() *ledger.Recorder {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ledger
}

// VerifyLedger replays the ledger and checks every signature and chain link.
// Events may be signed by the current store identity or by an identity kept
// from before a password rotation.
func (s *Store) VerifyLedger() (ledger.Result, error) {
	if s == nil {
		return ledger.Result{}, ErrClosed
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return ledger.Result{}, ErrClosed
	}
	return ledger.Verify(s.bs, s.ledgerIdentities...)
}

// withDB runs fn with the open database while holding the read lock. The lock
// makes Close wait for in-flight operations and turns calls after Close into
// ErrClosed.
func (s *Store) withDB(fn func(*bolt.DB) error) error {
	if s == nil {
		return ErrClosed
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return ErrClosed
	}
	return fn(s.bs)
}

// View runs fn against a consistent read-only snapshot of the underlying
// database. It is used by the consensus layer to serialize the store for raft
// snapshots and by callers that need a raw bbolt view (for example, a backup).
// fn must not write to the database.
func (s *Store) View(fn func(*bolt.Tx) error) error {
	return s.withDB(func(b *bolt.DB) error { return b.View(fn) })
}

// Backup writes a consistent, point-in-time snapshot of the whole database to
// w.
//
// Buffered vector points are flushed first, so the snapshot contains every
// upsert the store has accepted, including points still waiting for the
// collection flush threshold. The snapshot is taken inside one bbolt read
// transaction: concurrent writers are not blocked and do not appear in it.
// The store lock is held for the duration, so Close waits for a running
// backup and a backup started after Close returns ErrClosed.
//
// The bytes are the on-disk representation of the database. An encrypted store
// produces an encrypted backup: it contains the same markers and ciphertext and
// is opened with the same password. Nothing is decrypted or exported in
// plaintext, so a backup is safe to store next to the original.
//
// The snapshot is complete only when Backup returns nil. A writer failure or a
// canceled context leaves w holding a partial copy; use BackupTo for an atomic
// fstree destination.
func (s *Store) Backup(ctx context.Context, w io.Writer) error {
	if w == nil {
		return fmt.Errorf("tempest: backup: %w: writer is required", ErrInvalidOptions)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil {
		return ErrClosed
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return ErrClosed
	}

	// The vector store buffers points in memory; drain them so the snapshot is
	// consistent with what the store has accepted.
	if s.vector != nil {
		if err := s.vector.Flush(); err != nil && !errors.Is(err, vector.ErrClosed) {
			return fmt.Errorf("tempest: backup: flush vec store: %w", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	err := s.bs.View(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := tx.WriteTo(ctxWriter{ctx: ctx, w: w}); err != nil {
			return fmt.Errorf("tempest: backup: %w", err)
		}
		return nil
	})
	if err != nil {
		// bbolt wraps its write errors with %s, which breaks the cause chain;
		// report cancellation directly so callers can match it with errors.Is.
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return err
	}
	return nil
}

// BackupTo writes the snapshot produced by Backup to path atomically: the
// bytes go to a temporary fstree in the same directory, are synced and closed,
// and only then replace path by rename. A failed or canceled backup therefore
// never truncates or corrupts an existing backup at path, and no partial fstree
// is left behind.
func (s *Store) BackupTo(ctx context.Context, path string) error {
	_, err := s.BackupFile(ctx, path, BackupOptions{Overwrite: true})
	return err
}

// ctxWriter aborts a long write (such as a bbolt snapshot) when the context is
// canceled, so a backup cannot outlive its deadline.
type ctxWriter struct {
	ctx context.Context
	w   io.Writer
}

func (cw ctxWriter) Write(p []byte) (int, error) {
	if err := cw.ctx.Err(); err != nil {
		return 0, err
	}
	return cw.w.Write(p)
}

// compactTxMaxSize bounds each rewrite transaction during compaction. Committing
// periodically keeps memory bounded for large stores.
const compactTxMaxSize = 64 << 10

// CompactTo writes a compacted copy of the database to path.
//
// bbolt appends pages and only reuses the ones it has freed, so a store that
// grows and shrinks keeps a fstree larger than its live data needs. CompactTo
// rewrites the live pages into a fresh fstree, dropping free space.
//
// Buffered vector points are flushed first. path must not exist; it is created
// with mode (0600 when mode is zero) and removed again if compaction fails.
// Writers may continue during the copy because bbolt compacts from a read
// transaction; Close waits for the copy to finish.
//
// The result is the on-disk representation, not a logical export: an encrypted
// store yields an encrypted compacted fstree that opens with the same password.
// bbolt.Compact cannot be interrupted once started, so ctx is checked before the
// copy only.
func (s *Store) CompactTo(ctx context.Context, path string, mode os.FileMode) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if path == "" {
		return fmt.Errorf("tempest: compact: %w: path is required", ErrInvalidOptions)
	}
	if s == nil {
		return ErrClosed
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return ErrClosed
	}

	// Buffered vector points are not in the database yet; drain them so the
	// copy is complete.
	if s.vector != nil {
		if err := s.vector.Flush(); err != nil && !errors.Is(err, vector.ErrClosed) {
			return fmt.Errorf("tempest: compact: flush vec store: %w", err)
		}
	}

	if _, err := os.Stat(path); err == nil {
		return &os.PathError{Op: "compact", Path: path, Err: os.ErrExist}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("tempest: compact: %w", err)
	}

	if mode == 0 {
		mode = 0o600
	}
	dst, err := bolt.Open(path, mode, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return fmt.Errorf("tempest: compact: %w", err)
	}
	compactErr := bolt.Compact(dst, s.bs, compactTxMaxSize)
	closeErr := dst.Close()
	if compactErr == nil {
		compactErr = closeErr
	}
	if compactErr != nil {
		_ = os.Remove(path)
		return fmt.Errorf("tempest: compact: %w", compactErr)
	}
	return nil
}

// Close closes the underlying database. It is safe to call more than once, and
// the sub-store accessors return nil afterwards.
//
// The sub-stores borrow this single bbolt handle, so closing it is enough; the
// references are cleared to make accidental use after Close fail predictably.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	// Flush buffered vector points before taking the write lock: a flush writes
	// a ledger entry and the forwarder takes the read lock.
	s.mu.RLock()
	if s.bs == nil {
		s.mu.RUnlock()
		return nil
	}
	vec := s.vector
	s.mu.RUnlock()
	var flushErr error
	if vec != nil {
		if err := vec.Flush(); err != nil && !errors.Is(err, vector.ErrClosed) {
			flushErr = fmt.Errorf("tempest: flush vector store: %w", err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bs == nil {
		return nil
	}
	closeErr := s.bs.Close()
	wipeSecret(s.seed)
	s.seed = nil
	wipeSecret(s.platform)
	s.platform = nil
	wipeSecret(s.ledgerIdentity)
	s.ledgerIdentity = nil
	s.ledger = nil
	s.ledgerIdentities = nil
	s.header = system.Header{}
	s.bs = nil
	s.record = nil
	s.fstree = nil
	s.series = nil
	s.vector = nil
	s.search = nil
	s.graphs = nil
	s.object = nil
	s.events = nil
	s.queues = nil
	s.opts = Options{}
	if flushErr != nil && closeErr != nil {
		return errors.Join(flushErr, closeErr)
	}
	if flushErr != nil {
		return flushErr
	}
	return closeErr
}
