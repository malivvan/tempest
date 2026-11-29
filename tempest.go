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
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/malivvan/tempest/internal"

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

	// ErrSchemaDenied reports a schema the authenticated account has no grant
	// for.
	ErrSchemaDenied = errors.New("tempest: schema access denied")
)

// ErrCorruptStore reports missing or malformed store Metadata.
var ErrCorruptStore = system.ErrCorruptStore

// Schema is a database namespace: a bucket path and the cryptographic keys
// derived for it. Every store accessor takes one; a nil schema selects the
// default schema created at bootstrap.
type Schema = system.Schema

// Encryption, trace and KDF identifiers are re-exported from store/system.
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
	TraceNone                    = system.TraceNone
	TraceRecord                  = system.TraceRecord
	TraceFSTree                  = system.TraceFSTree
	TraceSeries                  = system.TraceSeries
	TraceVector                  = system.TraceVector
	TraceGraphs                  = system.TraceGraphs
	TraceObject                  = system.TraceObject
	TraceSearch                  = system.TraceSearch
	TraceAll                     = system.TraceAll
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
// A database has one default schema and may derive more at runtime. Every
// sub-store is opened under a schema's derived key, so two schemas share one
// file without sharing key material.
type Store struct {
	mu sync.RWMutex
	// txMu serializes explicit cross-store write transactions.
	txMu sync.Mutex
	bs   *bolt.DB

	// The default schema's sub-stores. They back the bulk of the API and the
	// cross-store transactions.
	record *record.Store
	fstree *fstree.Store
	series *series.Store
	vector *vector.Store
	search *search.Store
	graphs *graphs.Store
	object *object.Store
	events *eventstore.Store
	queues *queuestore.Store

	// master is the unwrapped database key; every schema seed is sealed with
	// it. session is the authenticated account and its verified grants.
	master  []byte
	session *system.Session
	// username names the authenticated account, and adminKey is the header's
	// administrator key (the owner identity).
	username string
	adminKey ed25519.PublicKey
	// flags is the per-open encryption selection. Encryption is a runtime
	// choice: every schema always carries keys, and a store's marker catches a
	// mismatch on open.
	flags uint16
	// accountSalt and accountKDF are the account parameters Meta reports.
	accountSalt []byte
	accountKDF  system.KDFParams
	// defaultSchema is the schema created at bootstrap. schemas and stores
	// cache every schema and sub-store this process has opened.
	defaultSchema *Schema
	schemas       map[string]*Schema
	stores        map[string]*schemaStores
	storeMu       sync.Mutex

	// trace records events for the enabled stores, or nil when disabled.
	trace *ledger.Recorder
	// traceFlags remembers which stores are enabled, for verification.
	traceFlags uint16
	// tracePubs holds the public keys matching the recorder's private keys, so
	// VerifyTrace can check the chain without re-deriving from the seed.
	tracePubs tracePublicKeys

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

// schemaStores is one schema's opened sub-stores.
type schemaStores struct {
	record *record.Store
	fstree *fstree.Store
	series *series.Store
	vector *vector.Store
	search *search.Store
	graphs *graphs.Store
	object *object.Store
	events *eventstore.Store
	queues *queuestore.Store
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
	// Codec encodes entities for the record sub-store. A nil Codec selects the
	// default JSON codec.
	Codec record.Codec

	// Username names the account this store is opened as. An empty username
	// selects "default". Opening a database that has no header yet creates it
	// and bootstraps this account as the owner; opening an existing database
	// authenticates the account.
	Username string

	// Password is the account password. It is required.
	//
	// Go strings are immutable, so the password cannot be reliably wiped from
	// memory; only the temporary []byte copy used for key derivation is
	// zeroed. Callers that need stronger erasure should keep the password out
	// of long-lived process memory themselves.
	Password string

	// Origin is the opaque origin label presented to the account's origin
	// filter at login. It is used only when authenticating, not at bootstrap.
	Origin string

	// Origins configures the origin filter of the account created by a
	// bootstrap. It is ignored when opening an existing database.
	Origins []system.OriginRule

	// KDFTime, KDFMemory (KiB) and KDFThreads select the Argon2id cost
	// parameters for a new store. All zero selects the DefaultKDF* values; a
	// partial set is rejected. They are ignored when opening an existing
	// store, whose stored parameters always win.
	KDFTime    uint32
	KDFMemory  uint32
	KDFThreads uint8

	// Encrypt selects which components are encrypted. The zero value selects
	// EncryptAll, which is the common configuration; a caller that needs a
	// subset sets the bits explicitly, and Plaintext creates an unencrypted
	// store. The selection is per open: an existing store's markers catch a
	// mismatch instead of the choice being stored anywhere.
	Encrypt uint16

	// Plaintext opens the store without encryption. It conflicts with a
	// non-zero Encrypt and is the one way to select EncryptNone, because the
	// zero-value Encrypt means "everything".
	Plaintext bool

	// Trace selects which sub-stores record a tamper-evident trace log. The
	// zero value selects TraceAll, which is the common configuration. Set
	// NoTrace to disable tracing, or set explicit bits for a subset. The
	// selection is a per-open runtime choice, not persisted; see the Trace*
	// flag constants in the package docs.
	Trace uint16

	// NoTrace disables the trace log. It exists because the zero-value Trace
	// means "trace everything", so there is no zero bit left to mean "none".
	NoTrace bool

	// UseQuant enables vector quantization in the vector sub-store.
	UseQuant bool

	// Quantizer compresses vectors when UseQuant is enabled. A nil Quantizer
	// selects the default SQ8 quantizer.
	Quantizer vector.Quantizer

	// Metrics, when non-nil, receives operation counters, latency histograms
	// and tracing spans from every sub-store. A nil Observer disables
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
// the Argon2id parameter set, the encryption selection and the trace flags.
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
	if o.Password == "" {
		return fmt.Errorf("%w: password is required", ErrInvalidPassword)
	}
	if o.Plaintext && o.Encrypt != 0 {
		return fmt.Errorf("%w: Plaintext conflicts with encryption flags", ErrInvalidOptions)
	}
	if unknown := o.Encrypt &^ EncryptAll; unknown != 0 {
		return fmt.Errorf("%w: unknown encryption flags %#x", ErrInvalidOptions, unknown)
	}
	switch {
	case o.KDFTime == 0 && o.KDFMemory == 0 && o.KDFThreads == 0:
	case o.KDFTime == 0 || o.KDFMemory == 0 || o.KDFThreads == 0:
		return fmt.Errorf("%w: incomplete KDF parameters", ErrInvalidOptions)
	default:
		if err := system.ValidateKDFParams(o.KDFTime, o.KDFMemory, o.KDFThreads, 0, ErrInvalidOptions); err != nil {
			return err
		}
	}
	return o.validateTraceFlags()
}

// encryptionFlags resolves the per-open encryption selection.
func (o *Options) encryptionFlags() uint16 {
	if o == nil {
		return EncryptAll
	}
	if o.Plaintext {
		return EncryptNone
	}
	if o.Encrypt != 0 {
		return o.Encrypt
	}
	return EncryptAll
}

// validateTraceFlags rejects trace bits that do not name a sub-store. Open
// applies the same check, because trace flags are a per-open runtime choice
// even for an existing store.
func (o *Options) validateTraceFlags() error {
	if unknown := o.Trace &^ TraceAll; unknown != 0 {
		return fmt.Errorf("%w: unknown trace flags %#x", ErrInvalidOptions, unknown)
	}
	return nil
}

// traceFlags resolves the trace selection: NoTrace disables, the zero value
// selects every store, and an explicit bit set is used as given.
func (o *Options) traceFlags() uint16 {
	if o == nil {
		return TraceAll
	}
	if o.NoTrace {
		return TraceNone
	}
	if o.Trace == 0 {
		return TraceAll
	}
	return o.Trace
}

// traceForwarder sends a sub-store's trace entries to the recorder the root
// store currently holds. Rotation replaces that recorder, so the sink has to
// read it per call instead of capturing it at open time.
type traceForwarder struct {
	store *Store
}

// Record implements ledger.Sink.
func (f traceForwarder) Record(entry ledger.Entry) error {
	if f.store == nil {
		return nil
	}
	f.store.mu.RLock()
	recorder := f.store.trace
	f.store.mu.RUnlock()
	if recorder == nil {
		return nil
	}
	return recorder.Record(entry)
}

// tracePublicKeys holds the per-store Ed25519 public keys used to verify the
// trace log.
type tracePublicKeys struct {
	traceRecord ed25519.PublicKey
	traceFSTree ed25519.PublicKey
	traceSeries ed25519.PublicKey
	traceVector ed25519.PublicKey
	traceGraphs ed25519.PublicKey
	traceObject ed25519.PublicKey
	traceSearch ed25519.PublicKey
}

// Open opens (or creates) a Store at path.
//
// A database with no header is bootstrapped: the username (Username, or
// "default" when empty), password and origin rules become the owner account,
// the default schema is created, and the header records the owner identity as
// the administrator key. An existing database authenticates the account and
// unwraps the master key from its record; a wrong password fails with
// ErrInvalidPassword, and a denied origin with ErrOriginDenied.
//
// A nil options value is accepted and selects the defaults: the crash-safe
// bbolt.Options from DefaultBoltOptions and the DefaultKDF* costs. The password
// has no default, so a nil options value still fails with ErrInvalidPassword.
// The caller's Options is never mutated; the bbolt handle is configured from a
// copy.
func Open(ctx context.Context, path string, mode os.FileMode, options *Options) (*Store, error) {
	// Copy so a shared or reused Options keeps its configured values across
	// calls.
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

	username := options.Username
	if username == "" {
		username = "default"
	}

	header, err := system.ReadHeader(bdb)
	initialized := true
	if errors.Is(err, system.ErrNotInitialized) {
		initialized = false
		err = nil
	}
	if err != nil {
		return nil, err
	}
	var session *system.Session
	if !initialized {
		session, err = system.Bootstrap(bdb, system.BootstrapOptions{
			Username: username,
			Password: options.Password,
			KDF: system.KDFParams{
				Time:    options.KDFTime,
				Memory:  options.KDFMemory,
				Threads: options.KDFThreads,
			},
			Origins: options.Origins,
		})
		if err != nil {
			return nil, err
		}
		header, err = system.ReadHeader(bdb)
		if err != nil {
			session.Close()
			return nil, err
		}
	} else {
		session, err = system.Authenticate(bdb, username, options.Password, options.Origin)
		if err != nil {
			if errors.Is(err, system.ErrAuthFailed) {
				return nil, fmt.Errorf("%w: %w", ErrInvalidPassword, err)
			}
			return nil, err
		}
	}
	master := session.Master()

	account, found, err := system.LoadAccount(bdb, username)
	if err != nil {
		session.Close()
		return nil, err
	}
	if !found {
		session.Close()
		return nil, fmt.Errorf("%w: %s", system.ErrAccountNotFound, username)
	}
	defaultSchema, err := system.OpenSchema(bdb, master, header.DefaultSchema)
	if err != nil {
		session.Close()
		return nil, err
	}

	flags := options.encryptionFlags()
	// FSTree dedup stores chunks content-addressed under the fstree store's
	// marker, which implies content encryption. A store opened without encrypted
	// file content cannot host it; fail closed instead of creating an encrypted
	// filesystem inside a plaintext store.
	if options.Dedup.FSTree && !system.HasFlag(flags, EncryptFSTreeContent) {
		session.Close()
		return nil, fmt.Errorf("%w: file dedup requires encrypted file content", ErrInvalidOptions)
	}

	s := &Store{
		bs:            bdb,
		quota:         options.Quota,
		opts:          *options,
		master:        master,
		session:       session,
		username:      username,
		adminKey:      append(ed25519.PublicKey(nil), header.Admin...),
		flags:         flags,
		accountSalt:   append([]byte(nil), account.Salt...),
		accountKDF:    system.KDFParams{Time: account.KDFTime, Memory: account.KDFMemory, Threads: account.KDFThreads},
		defaultSchema: defaultSchema,
		schemas:       map[string]*Schema{defaultSchema.Name: defaultSchema},
		stores:        map[string]*schemaStores{},
	}
	s.initTrace(options, defaultSchema)

	stores, err := s.openSchemaStores(ctx, defaultSchema)
	if err != nil {
		session.Close()
		return nil, err
	}
	s.setDefaultStores(stores)

	opened = true
	return s, nil
}

// validateForOpen checks the options an open actually uses. KDF costs apply
// only when the database is bootstrapped, so a partial set is reported then,
// not on every reopen.
func (o *Options) validateForOpen() error {
	if o.Password == "" {
		return fmt.Errorf("%w: password is required", ErrInvalidPassword)
	}
	if o.Plaintext && o.Encrypt != 0 {
		return fmt.Errorf("%w: Plaintext conflicts with encryption flags", ErrInvalidOptions)
	}
	if unknown := o.Encrypt &^ EncryptAll; unknown != 0 {
		return fmt.Errorf("%w: unknown encryption flags %#x", ErrInvalidOptions, unknown)
	}
	if o.KDFTime != 0 || o.KDFMemory != 0 || o.KDFThreads != 0 {
		if o.KDFTime == 0 || o.KDFMemory == 0 || o.KDFThreads == 0 {
			return fmt.Errorf("%w: incomplete KDF parameters", ErrInvalidOptions)
		}
		if err := system.ValidateKDFParams(o.KDFTime, o.KDFMemory, o.KDFThreads, 0, ErrInvalidOptions); err != nil {
			return err
		}
	}
	return o.validateTraceFlags()
}

// initTrace builds the trace recorder from the schema's per-store signing keys.
func (s *Store) initTrace(options *Options, schema *Schema) {
	flags := options.traceFlags()
	if flags == TraceNone {
		return
	}
	recKeys := make(map[string]ed25519.PrivateKey, 7)
	add := func(flag uint16, ledgerStore, storeName string) {
		if system.HasFlag(flags, flag) {
			recKeys[ledgerStore] = schema.SigningKey(storeName)
		}
	}
	add(TraceRecord, ledger.StoreRecord, internal.RECORD)
	add(TraceFSTree, ledger.StoreFSTree, internal.FSTREE)
	add(TraceSeries, ledger.StoreSeries, internal.SERIES)
	add(TraceVector, ledger.StoreVector, internal.VECTOR)
	add(TraceGraphs, ledger.StoreGraphs, internal.GRAPHS)
	add(TraceObject, ledger.StoreObject, internal.OBJECT)
	add(TraceSearch, ledger.StoreSearch, internal.SEARCH)
	s.trace = ledger.NewRecorder(s.bs, recKeys)
	s.traceFlags = flags
	s.tracePubs = tracePublicKeys{
		traceRecord: publicOf(schema.SigningKey(internal.RECORD)),
		traceFSTree: publicOf(schema.SigningKey(internal.FSTREE)),
		traceSeries: publicOf(schema.SigningKey(internal.SERIES)),
		traceVector: publicOf(schema.SigningKey(internal.VECTOR)),
		traceGraphs: publicOf(schema.SigningKey(internal.GRAPHS)),
		traceObject: publicOf(schema.SigningKey(internal.OBJECT)),
		traceSearch: publicOf(schema.SigningKey(internal.SEARCH)),
	}
}

// traceSink is a forwarder, not a snapshot: a rotation may swap s.trace for a
// recorder that signs with new keys, and the sub-stores must follow it.
func (s *Store) traceSink() func(uint16) ledger.Sink {
	flags := s.traceFlags
	return func(flag uint16) ledger.Sink {
		if !system.HasFlag(flags, flag) {
			return nil
		}
		return traceForwarder{store: s}
	}
}

// setDefaultStores installs the default schema's sub-stores.
func (s *Store) setDefaultStores(st *schemaStores) {
	s.record = st.record
	s.fstree = st.fstree
	s.series = st.series
	s.vector = st.vector
	s.search = st.search
	s.graphs = st.graphs
	s.object = st.object
	s.events = st.events
	s.queues = st.queues
	s.stores[s.defaultSchema.Name] = st
}

// schemaRoot returns the bucket path one sub-store of schema is opened under.
func schemaRoot(schema *Schema, name string) [][]byte {
	path := schema.Path()
	if len(path) == 0 {
		return namedRoot(name)
	}
	return append(path, []byte(name))
}

// openSchemaStores binds every sub-store of schema to its derived key and its
// bucket root.
func (s *Store) openSchemaStores(ctx context.Context, schema *Schema) (*schemaStores, error) {
	flags := s.flags
	traceSink := s.traceSink()
	out := &schemaStores{}
	var err error

	if out.record, err = record.Open(ctx, s.bs, record.Config{
		Root:            schemaRoot(schema, internal.RECORD),
		SchemaName:      schema.Name,
		Codec:           s.opts.Codec,
		Secret:          schema.Secret(internal.RECORD),
		EncryptKeys:     system.HasFlag(flags, EncryptRecordKeys),
		EncryptValues:   system.HasFlag(flags, EncryptRecordValues),
		EncryptMetadata: system.HasFlag(flags, EncryptRecordMetadata),
		Compress:        s.opts.Compression.Enable,
		CompressLevel:   s.opts.Compression.Level,
		MinCompress:     s.opts.Compression.MinSize,
		Expiry:          s.opts.Expiry,
		Tombstone:       s.opts.Tombstone,
		History:         s.opts.History,
		ScopeFields:     s.opts.Scope.Record,
		Schemas:         s.opts.RecordSchemas,
		Trace:           traceSink(TraceRecord),
		Metrics:         s.opts.Metrics,
	}); err != nil {
		return nil, fmt.Errorf("tempest: open record store: %w", err)
	}

	if out.fstree, err = fstree.Open(ctx, s.bs, fstree.Config{
		Root:            schemaRoot(schema, internal.FSTREE),
		Secret:          schema.Secret(internal.FSTREE),
		EncryptMetadata: system.HasFlag(flags, EncryptFSTreeMetadata),
		EncryptContent:  system.HasFlag(flags, EncryptFSTreeContent),
		Dedup:           s.opts.Dedup.FSTree,
		Compress:        s.opts.Compression.Enable,
		CompressLevel:   s.opts.Compression.Level,
		MinCompress:     s.opts.Compression.MinSize,
		Trace:           traceSink(TraceFSTree),
		Metrics:         s.opts.Metrics,
	}); err != nil {
		return nil, fmt.Errorf("tempest: open fstree store: %w", err)
	}

	if out.series, err = series.Open(ctx, s.bs, series.Config{
		Root:               schemaRoot(schema, internal.SERIES),
		SchemaName:         schema.Name,
		Secret:             schema.Secret(internal.SERIES),
		EncryptValues:      system.HasFlag(flags, EncryptSeriesValues),
		EncryptSeriesNames: system.HasFlag(flags, EncryptSeriesNames),
		Compress:           s.opts.Compression.Enable,
		CompressLevel:      s.opts.Compression.Level,
		MinCompress:        s.opts.Compression.MinSize,
		Trace:              traceSink(TraceSeries),
		Metrics:            s.opts.Metrics,
	}); err != nil {
		return nil, fmt.Errorf("tempest: open series store: %w", err)
	}

	if out.search, err = search.Open(ctx, s.bs, search.Config{
		Root:          schemaRoot(schema, internal.SEARCH),
		SchemaName:    schema.Name,
		Scope:         s.opts.Scope.Search,
		Secret:        schema.Secret(internal.SEARCH),
		EncryptValues: system.HasFlag(flags, EncryptRecordValues),
		Compress:      s.opts.Compression.Enable,
		CompressLevel: s.opts.Compression.Level,
		MinCompress:   s.opts.Compression.MinSize,
		Trace:         traceSink(TraceSearch),
		Metrics:       s.opts.Metrics,
	}); err != nil {
		return nil, fmt.Errorf("tempest: open search store: %w", err)
	}

	if out.graphs, err = graphs.Open(ctx, s.bs, graphs.Config{
		Root:          schemaRoot(schema, internal.GRAPHS),
		Secret:        schema.Secret(internal.GRAPHS),
		EncryptValues: system.HasFlag(flags, EncryptGraphValues),
		Compress:      s.opts.Compression.Enable,
		CompressLevel: s.opts.Compression.Level,
		MinCompress:   s.opts.Compression.MinSize,
		Trace:         traceSink(TraceGraphs),
		Metrics:       s.opts.Metrics,
	}); err != nil {
		return nil, fmt.Errorf("tempest: open graphs store: %w", err)
	}

	if out.object, err = object.Open(ctx, s.bs, object.Config{
		Root:          schemaRoot(schema, internal.OBJECT),
		Scope:         s.opts.Scope.Object,
		Secret:        schema.Secret(internal.OBJECT),
		EncryptValues: system.HasFlag(flags, EncryptObjectValues),
		Dedup:         s.opts.Dedup.Objects,
		Compress:      s.opts.Compression.Enable,
		CompressLevel: s.opts.Compression.Level,
		MinCompress:   s.opts.Compression.MinSize,
		Trace:         traceSink(TraceObject),
		Metrics:       s.opts.Metrics,
	}); err != nil {
		return nil, fmt.Errorf("tempest: open object store: %w", err)
	}

	if out.vector, err = vector.Open(ctx, s.bs, vector.Config{
		Root:                   schemaRoot(schema, internal.VECTOR),
		SchemaName:             schema.Name,
		Scope:                  s.opts.Scope.Vector,
		Secret:                 schema.Secret(internal.VECTOR),
		UseQuant:               s.opts.UseQuant,
		Quantizer:              s.opts.Quantizer,
		EncryptPoints:          system.HasFlag(flags, EncryptVectorPoints),
		EncryptPointIDs:        system.HasFlag(flags, EncryptVectorPointIDs),
		EncryptCollectionNames: system.HasFlag(flags, EncryptVectorCollectionNames),
		Compress:               s.opts.Compression.Enable,
		CompressLevel:          s.opts.Compression.Level,
		MinCompress:            s.opts.Compression.MinSize,
		Trace:                  traceSink(TraceVector),
		Metrics:                s.opts.Metrics,
		// The vector store shares this handle; Close must only flush its
		// buffers and never close the handle.
		SharedDB: true,
	}); err != nil {
		return nil, fmt.Errorf("tempest: open vector store: %w", err)
	}

	if out.events, err = eventstore.Open(ctx, s.bs, eventstore.Config{
		Root:          schemaRoot(schema, internal.EVENTS),
		Secret:        schema.Secret(internal.EVENTS),
		EncryptValues: system.HasFlag(flags, EncryptEventsValues),
		Compress:      s.opts.Compression.Enable,
		CompressLevel: s.opts.Compression.Level,
		MinCompress:   s.opts.Compression.MinSize,
		Metrics:       s.opts.Metrics,
	}); err != nil {
		return nil, fmt.Errorf("tempest: open events store: %w", err)
	}

	if out.queues, err = queuestore.Open(ctx, s.bs, queuestore.Config{
		Root:          schemaRoot(schema, internal.QUEUES),
		Secret:        schema.Secret(internal.QUEUES),
		EncryptValues: system.HasFlag(flags, EncryptQueuesValues),
		Compress:      s.opts.Compression.Enable,
		CompressLevel: s.opts.Compression.Level,
		MinCompress:   s.opts.Compression.MinSize,
		Metrics:       s.opts.Metrics,
	}); err != nil {
		return nil, fmt.Errorf("tempest: open queues store: %w", err)
	}

	return out, nil
}

// publicOf returns the Ed25519 public key matching priv. A nil private key
// yields a nil public key, so a disabled store contributes nothing to verify.
func publicOf(priv ed25519.PrivateKey) ed25519.PublicKey {
	if len(priv) != ed25519.PrivateKeySize {
		return nil
	}
	return append(ed25519.PublicKey(nil), priv.Public().(ed25519.PublicKey)...)
}

// DefaultSchema returns the schema created at bootstrap. A closed store
// returns nil.
func (s *Store) DefaultSchema() *Schema {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return nil
	}
	return s.defaultSchema
}

// Schema returns a granted schema by name, unwrapping its seed with the
// master key. The default schema is created at bootstrap; others are made with
// CreateSchema.
func (s *Store) Schema(name string) (*Schema, error) {
	if s == nil {
		return nil, ErrClosed
	}
	s.mu.RLock()
	bs, master, session, cached := s.bs, s.master, s.session, s.schemas[name]
	s.mu.RUnlock()
	if bs == nil {
		return nil, ErrClosed
	}
	if session == nil || (!session.CanRead(name) && !session.CanWrite(name)) {
		return nil, fmt.Errorf("%w: %s", ErrSchemaDenied, name)
	}
	if cached != nil {
		return cached, nil
	}
	schema, err := system.OpenSchema(bs, master, name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.schemas == nil {
		s.schemas = make(map[string]*Schema)
	}
	s.schemas[name] = schema
	s.mu.Unlock()
	return schema, nil
}

// Schemas lists the schema names this account may use, sorted.
func (s *Store) Schemas() ([]string, error) {
	if s == nil {
		return nil, ErrClosed
	}
	s.mu.RLock()
	bs, master, session := s.bs, s.master, s.session
	s.mu.RUnlock()
	if bs == nil {
		return nil, ErrClosed
	}
	names, err := system.ListSchemas(bs, master)
	if err != nil {
		return nil, err
	}
	out := names[:0]
	for _, name := range names {
		if session != nil && (session.CanRead(name) || session.CanWrite(name)) {
			out = append(out, name)
		}
	}
	return out, nil
}

// CreateSchema creates a new schema and grants the authenticated account
// read+write on it. Only the administrator account may create schemas. The
// optional path segments place the schema's stores under that bucket path
// instead of the conventional roots.
func (s *Store) CreateSchema(name string, path ...string) (*Schema, error) {
	if s == nil {
		return nil, ErrClosed
	}
	s.mu.RLock()
	bs, master, session, adminKey := s.bs, s.master, s.session, s.adminKey
	s.mu.RUnlock()
	if bs == nil {
		return nil, ErrClosed
	}
	if session == nil || len(adminKey) == 0 || !bytes.Equal(session.Identity(), adminKey) {
		return nil, fmt.Errorf("%w: only the administrator may create schemas", ErrSchemaDenied)
	}
	segments := make([][]byte, len(path))
	for i, part := range path {
		segments[i] = []byte(part)
	}
	if _, err := system.CreateSchema(bs, master, name, segments...); err != nil {
		return nil, err
	}
	grants := GrantRecordFor(session)
	grants.Grants = append(grants.Grants, system.Grant{Schema: name, Read: true, Write: true})
	if err := system.SetGrants(bs, master, session.IdentityKey(), s.username, grants); err != nil {
		return nil, err
	}
	session.SetGrants(grants)

	schema, err := system.OpenSchema(bs, master, name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.schemas[name] = schema
	s.mu.Unlock()
	return schema, nil
}

// GrantRecordFor returns the verified grant record of a session. It is exported
// so a caller can build a new grant set before calling store/system.SetGrants.
func GrantRecordFor(session *system.Session) system.GrantRecord {
	return system.GrantRecord{Identity: session.Identity(), Grants: session.Grants()}
}

// storesFor resolves a schema and returns its opened sub-stores, opening them
// on first use. A nil schema selects the default. A schema the session has no
// grant for yields nil.
func (s *Store) storesFor(schema *Schema) *schemaStores {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	bs := s.bs
	if bs == nil {
		s.mu.RUnlock()
		return nil
	}
	if schema == nil {
		schema = s.defaultSchema
	}
	name := schema.Name
	if st, ok := s.stores[name]; ok {
		s.mu.RUnlock()
		return st
	}
	session := s.session
	s.mu.RUnlock()
	if session == nil || (!session.CanRead(name) && !session.CanWrite(name)) {
		return nil
	}

	s.storeMu.Lock()
	defer s.storeMu.Unlock()
	s.mu.RLock()
	if st, ok := s.stores[name]; ok {
		s.mu.RUnlock()
		return st
	}
	s.mu.RUnlock()
	st, err := s.openSchemaStores(context.Background(), schema)
	if err != nil {
		return nil
	}
	s.mu.Lock()
	if s.stores == nil {
		s.stores = make(map[string]*schemaStores)
	}
	s.stores[name] = st
	s.mu.Unlock()
	return st
}

// Record returns the record sub-store for schema; nil selects the default.
func (s *Store) Record(schema *Schema) *record.Store {
	if st := s.storesFor(schema); st != nil {
		return st.record
	}
	return nil
}

// Fstree returns the file-system sub-store for schema; nil selects the default.
func (s *Store) Fstree(schema *Schema) *fstree.Store {
	if st := s.storesFor(schema); st != nil {
		return st.fstree
	}
	return nil
}

// Series returns the time-series sub-store for schema; nil selects the default.
func (s *Store) Series(schema *Schema) *series.Store {
	if st := s.storesFor(schema); st != nil {
		return st.series
	}
	return nil
}

// Vector returns the vector sub-store for schema; nil selects the default.
func (s *Store) Vector(schema *Schema) *vector.Store {
	if st := s.storesFor(schema); st != nil {
		return st.vector
	}
	return nil
}

// Objects returns the flat object sub-store for schema; nil selects the
// default.
func (s *Store) Objects(schema *Schema) *object.Store {
	if st := s.storesFor(schema); st != nil {
		return st.object
	}
	return nil
}

// Events returns the append-only event-stream sub-store for schema; nil
// selects the default.
func (s *Store) Events(schema *Schema) *eventstore.Store {
	if st := s.storesFor(schema); st != nil {
		return st.events
	}
	return nil
}

// Queues returns the durable job registry for schema; nil selects the default.
func (s *Store) Queues(schema *Schema) *queuestore.Store {
	if st := s.storesFor(schema); st != nil {
		return st.queues
	}
	return nil
}

// Graphs returns the property-graph sub-store for schema; nil selects the
// default.
func (s *Store) Graphs(schema *Schema) *graphs.Store {
	if st := s.storesFor(schema); st != nil {
		return st.graphs
	}
	return nil
}

// Search returns the full-text sub-store for schema; nil selects the default.
func (s *Store) Search(schema *Schema) *search.Store {
	if st := s.storesFor(schema); st != nil {
		return st.search
	}
	return nil
}

// Meta returns the authenticated account's salt, its Argon2id cost parameters
// and the encryption flags this open uses. A closed store returns ErrClosed.
func (s *Store) Meta() (salt []byte, time, memory uint32, threads uint8, flags uint16, err error) {
	if s == nil {
		return nil, 0, 0, 0, 0, ErrClosed
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return nil, 0, 0, 0, 0, ErrClosed
	}
	return append([]byte(nil), s.accountSalt...), s.accountKDF.Time, s.accountKDF.Memory, s.accountKDF.Threads, s.flags, nil
}

// Flags returns the encryption flags persisted by the store. A closed store
// returns EncryptNone.
func (s *Store) Flags() uint16 {
	_, _, _, _, flags, err := s.Meta()
	if err != nil {
		return EncryptNone
	}
	return flags
}

// TraceFlags returns the trace flags the store was opened with. They are a
// per-open runtime choice and are not persisted, so a closed store returns
// TraceNone.
func (s *Store) TraceFlags() uint16 {
	if s == nil {
		return TraceNone
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return TraceNone
	}
	return s.traceFlags
}

// Trace returns the recorder backing the trace log, or nil when the store
// was opened with TraceNone. Callers use it to record out-of-band events and
// to anchor the chain tip with Head.
func (s *Store) Trace() *ledger.Recorder {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.trace
}

// VerifyTrace replays the trace log and checks every signature and chain
// link. It returns the event count and chain tip. Keys are derived from the
// store password, so a store opened with a different password fails
// verification. It returns trace.ErrNoLog when no trail exists.
func (s *Store) VerifyTrace() (ledger.Result, error) {
	if s == nil {
		return ledger.Result{}, ErrClosed
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return ledger.Result{}, ErrClosed
	}
	keys := make(map[string]ed25519.PublicKey, 4)
	if system.HasFlag(s.traceFlags, TraceRecord) {
		keys[ledger.StoreRecord] = s.tracePubs.traceRecord
	}
	if system.HasFlag(s.traceFlags, TraceFSTree) {
		keys[ledger.StoreFSTree] = s.tracePubs.traceFSTree
	}
	if system.HasFlag(s.traceFlags, TraceSeries) {
		keys[ledger.StoreSeries] = s.tracePubs.traceSeries
	}
	if system.HasFlag(s.traceFlags, TraceVector) {
		keys[ledger.StoreVector] = s.tracePubs.traceVector
	}
	if system.HasFlag(s.traceFlags, TraceGraphs) {
		keys[ledger.StoreGraphs] = s.tracePubs.traceGraphs
	}
	if system.HasFlag(s.traceFlags, TraceObject) {
		keys[ledger.StoreObject] = s.tracePubs.traceObject
	}
	if system.HasFlag(s.traceFlags, TraceSearch) {
		keys[ledger.StoreSearch] = s.tracePubs.traceSearch
	}
	return ledger.Verify(s.bs, keys)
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
	// Every schema's vector store buffers points in memory; drain them before
	// taking the write lock and closing the handle. A flush writes a trace
	// entry, and the trace forwarder takes the read lock, so flushing under the
	// write lock would deadlock. A flush failure must not keep the bbolt handle
	// open forever: close it anyway and return the flush error.
	s.mu.RLock()
	if s.bs == nil {
		s.mu.RUnlock()
		return nil
	}
	opened := make([]*schemaStores, 0, len(s.stores))
	for _, st := range s.stores {
		opened = append(opened, st)
	}
	s.mu.RUnlock()
	var flushErr error
	for _, st := range opened {
		if st == nil || st.vector == nil {
			continue
		}
		if err := st.vector.Flush(); err != nil && !errors.Is(err, vector.ErrClosed) && flushErr == nil {
			flushErr = fmt.Errorf("tempest: flush vector store: %w", err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bs == nil {
		return nil
	}
	closeErr := s.bs.Close()
	wipeSecret(s.master)
	s.master = nil
	if s.session != nil {
		s.session.Close()
		s.session = nil
	}
	wipeSecret(s.accountSalt)
	s.accountSalt = nil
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
	s.stores = nil
	s.schemas = nil
	s.defaultSchema = nil
	if flushErr != nil && closeErr != nil {
		return errors.Join(flushErr, closeErr)
	}
	if flushErr != nil {
		return flushErr
	}
	return closeErr
}
