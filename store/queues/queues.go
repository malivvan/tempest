// Package queues is a durable job and lease queue: named periodic jobs whose
// schedule survives a restart, and an exclusive lease so exactly one worker runs
// a due job even when several processes share the store.
//
// The registry keeps the schedule, the last run, the next due instant and the
// current lease owner in one record per job. A lease is claimed inside a single
// bbolt write transaction, so two callers cannot both win, and a worker that
// dies mid-run leaves a lease that expires instead of a job that never runs
// again.
//
// The package stores state only; it never holds a handler. Register binds a
// handler to a name in the running process, and RunDue executes the handlers
// that are due. A job that is due but not registered here is simply skipped, so
// the same store can be driven by one process that owns the work.
package queues

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/malivvan/tempest/codec/msgp"
	"github.com/malivvan/tempest/internal/compress"
	"github.com/malivvan/tempest/internal/crypto"
	"github.com/malivvan/tempest/metrics"
	bolt "go.etcd.io/bbolt"
)

// FormatVersion is the on-disk job-registry format this build writes and accepts.
const FormatVersion uint64 = 1

// Reserved keys. Metadata starts with a NUL byte and a job record with
// recordPrefix, so a name can never collide with metadata.
const (
	versionKey = "\x00version"
	modeKey    = "\x00mode"
	canaryKey  = "\x00canary"

	// recordPrefix starts a job record key: prefix | name.
	recordPrefix byte = 0x02

	// modeEncrypted marks a registry whose values are sealed.
	modeEncrypted byte = 1 << 0
)

// canaryPlaintext binds the encryption mode into the sealed canary.
const canaryPlaintext = "tempest/jobs/v1"

// Errors returned by the package.
var (
	// ErrClosed reports an operation on a closed store.
	ErrClosed = errors.New("queues: store is closed")

	// ErrNilContext reports a nil context.
	ErrNilContext = errors.New("queues: nil context")

	// ErrNilParam reports a missing required parameter.
	ErrNilParam = errors.New("queues: nil parameter")

	// ErrInvalidConfig reports an unusable configuration.
	ErrInvalidConfig = errors.New("queues: invalid configuration")

	// ErrInvalidName reports an empty or reserved job name.
	ErrInvalidName = errors.New("queues: invalid job name")

	// ErrInvalidInterval reports a non-positive schedule interval.
	ErrInvalidInterval = errors.New("queues: interval must be positive")

	// ErrNotFound reports an unknown job.
	ErrNotFound = errors.New("queues: job not found")

	// ErrLeaseHeld reports a lease owned by another worker that has not expired.
	ErrLeaseHeld = errors.New("queues: job is leased by another worker")

	// ErrInvalidKey reports a missing or malformed encryption key.
	ErrInvalidKey = crypto.ErrInvalidKey

	// ErrWrongMode reports a registry opened with the wrong encryption mode.
	ErrWrongMode = errors.New("queues: encryption mode does not match")

	// ErrIncompatibleVersion reports a registry written by another format.
	ErrIncompatibleVersion = errors.New("queues: incompatible on-disk format version")

	// ErrInTransaction reports rotation on a store bound to a caller transaction.
	ErrInTransaction = errors.New("queues: rotation is not available inside an explicit transaction")
)

// Config configures a job registry.
type Config struct {
	// Root is the bucket path holding the registry; empty means the database root.
	Root [][]byte

	// Secret is the 32-byte key used when EncryptValues is enabled.
	Secret []byte
	// SecretFallbacks are additional keys the store decrypts values with, tried
	// in order when Secret does not authenticate one. Writes always use Secret.
	// A key rotation uses one so a store that has already been re-keyed and one
	// that has not are both readable while it runs.
	SecretFallbacks [][]byte

	// EncryptValues seals the job records and the canary.
	EncryptValues bool

	// Compress Zstd-compresses records on the plaintext side of encryption.
	Compress      bool
	CompressLevel int
	MinCompress   int

	// Now overrides the clock; nil means time.Now.
	Now func() time.Time

	// Metrics, when non-nil, receives operation counters.
	Metrics metrics.Observer
}

// Store is a durable job registry over one bbolt database. The caller owns the
// handle; Close only releases the store.
type Store struct {
	db    *bolt.DB
	tx    *bolt.Tx
	root  [][]byte
	enc   *encState
	now   func() time.Time
	obs   metrics.Observer
	owner string

	mu       sync.RWMutex
	closed   bool
	handlers map[string]func(ctx context.Context) error
}

// JobSpec declares a periodic job.
type JobSpec struct {
	// Name identifies the job; it is persisted and must stay stable.
	Name string

	// Interval is the period between runs.
	Interval time.Duration

	// Handler runs the job. It is not persisted: Register binds it in the
	// running process, so a reopened registry has the schedule but no handler.
	Handler func(ctx context.Context) error
}

// State is the persisted state of one job.
type State struct {
	// Name identifies the job.
	Name string
	// Interval is the declared period in nanoseconds.
	Interval int64
	// LastRun is when the job last completed, or the zero time.
	LastRun time.Time
	// NextDue is when the job should next run.
	NextDue time.Time
	// LeaseOwner is the worker currently holding the lease, or empty.
	LeaseOwner string
	// LeaseUntil is when the current lease expires.
	LeaseUntil time.Time
	// Runs counts completed runs, successful or not.
	Runs uint64
	// Failures counts consecutive failed runs.
	Failures uint64
}

// Lease is an exclusive claim on a job.
type Lease struct {
	// Name is the leased job.
	Name string
	// Owner is the worker that holds it.
	Owner string
	// Until is when the lease expires unless it is released or refreshed.
	Until time.Time

	store *Store
}

// JobResult reports one job considered by RunDue.
type JobResult struct {
	// Name is the job name.
	Name string
	// Ran reports whether the handler executed.
	Ran bool
	// Skipped explains why a due job did not run ("not due", "leased", "no handler").
	Skipped string
	// Err is the handler error, if any.
	Err error
}

// encState is the immutable value codec and keychain of the registry.
type encState struct {
	kc   *crypto.Keychain
	comp *compress.Codec
}

// encrypted reports whether a real cipher is configured.
func (e *encState) encrypted() bool { return e != nil && e.kc != nil }

// seal compresses then encrypts a record.
func (e *encState) seal(plain []byte) ([]byte, error) {
	if e == nil {
		return plain, nil
	}
	if e.comp != nil {
		encoded, err := e.comp.Encode(nil, plain)
		if err != nil {
			return nil, err
		}
		plain = encoded
	}
	if e.kc != nil {
		return e.kc.Seal(plain)
	}
	return plain, nil
}

// open decrypts then decompresses a record.
func (e *encState) open(raw []byte) ([]byte, error) {
	if e == nil {
		return raw, nil
	}
	plain := raw
	if e.kc != nil {
		opened, err := e.kc.Open(raw)
		if err != nil {
			return nil, err
		}
		plain = opened
	}
	if e.comp != nil {
		decoded, err := e.comp.Decode(nil, plain)
		if err != nil {
			return nil, err
		}
		plain = decoded
	}
	return plain, nil
}

// Open creates a job registry over an already-open database. The caller owns the
// handle and must keep it open for the lifetime of the store.
func Open(ctx context.Context, db *bolt.DB, cfg Config) (*Store, error) {
	if ctx == nil {
		return nil, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if db == nil {
		return nil, ErrNilParam
	}
	enc, err := newEncState(cfg)
	if err != nil {
		return nil, err
	}
	s := &Store{
		db:       db,
		root:     cloneRoot(cfg.Root),
		enc:      enc,
		now:      cfg.Now,
		obs:      cfg.Metrics,
		handlers: make(map[string]func(ctx context.Context) error),
	}
	if s.now == nil {
		s.now = time.Now
	}
	s.owner, err = newOwner()
	if err != nil {
		return nil, err
	}
	if err := s.ensureMeta(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// newEncState resolves the keychain and codec from the configuration.
func newEncState(cfg Config) (*encState, error) {
	var kc *crypto.Keychain
	if cfg.EncryptValues {
		if len(cfg.Secret) != crypto.KeySize {
			return nil, fmt.Errorf("%w: key must be %d bytes, got %d", ErrInvalidKey, crypto.KeySize, len(cfg.Secret))
		}
		var err error
		kc, err = crypto.NewKeychain(append([][]byte{append([]byte(nil), cfg.Secret...)}, cfg.SecretFallbacks...))
		if err != nil {
			return nil, err
		}
	}
	var comp *compress.Codec
	if cfg.Compress {
		var err error
		comp, err = compress.NewCodec(compress.Config{
			Level:   cfg.CompressLevel,
			MinSize: cfg.MinCompress,
		})
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
	}
	if kc == nil && comp == nil {
		return nil, nil
	}
	return &encState{kc: kc, comp: comp}, nil
}

// newOwner returns a random worker identity so two stores in one process contend
// for a lease exactly like two processes do.
func newOwner() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// Close releases the store. The database handle stays open.
func (s *Store) Close() error {
	if s == nil {
		return ErrClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.handlers = nil
	return nil
}

// Owner reports this store's worker identity.
func (s *Store) Owner() string {
	if s == nil {
		return ""
	}
	return s.owner
}

// cloneRoot copies a bucket path.
func cloneRoot(root [][]byte) [][]byte {
	if root == nil {
		return nil
	}
	out := make([][]byte, len(root))
	for i, part := range root {
		out[i] = append([]byte(nil), part...)
	}
	return out
}

// validateName rejects a name that cannot be a record key.
func validateName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: empty", ErrInvalidName)
	}
	if len(name) > 255 {
		return fmt.Errorf("%w: %q is too long", ErrInvalidName, name)
	}
	for i := 0; i < len(name); i++ {
		if name[i] == 0 || name[i] == '/' {
			return fmt.Errorf("%w: %q contains a reserved character", ErrInvalidName, name)
		}
	}
	if name[0] == '_' {
		return fmt.Errorf("%w: %q is reserved", ErrInvalidName, name)
	}
	return nil
}

// recordKey renders the key of one job record.
func recordKey(name string) []byte {
	key := make([]byte, 1+len(name))
	key[0] = recordPrefix
	copy(key[1:], name)
	return key
}

// view runs fn against the bound transaction or a fresh read transaction.
func (s *Store) view(ctx context.Context, fn func(tx *bolt.Tx) error) error {
	if s == nil {
		return ErrClosed
	}
	if ctx == nil {
		return ErrNilContext
	}
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return ErrClosed
	}
	tx := s.tx
	s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if tx != nil {
		return fn(tx)
	}
	return s.db.View(fn)
}

// update runs fn against the bound transaction or a fresh write transaction.
func (s *Store) update(ctx context.Context, fn func(tx *bolt.Tx) error) error {
	if s == nil {
		return ErrClosed
	}
	if ctx == nil {
		return ErrNilContext
	}
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return ErrClosed
	}
	tx := s.tx
	s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if tx != nil {
		return fn(tx)
	}
	return s.db.Update(fn)
}

// rootBucket resolves the registry bucket, optionally creating it.
func (s *Store) rootBucket(tx *bolt.Tx, create bool) (*bolt.Bucket, error) {
	if len(s.root) == 0 {
		return nil, fmt.Errorf("%w: a root bucket path is required", ErrInvalidConfig)
	}
	var (
		b   *bolt.Bucket
		err error
	)
	if create {
		b, err = tx.CreateBucketIfNotExists(s.root[0])
	} else {
		b = tx.Bucket(s.root[0])
	}
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, nil
	}
	for _, part := range s.root[1:] {
		if create {
			if b, err = b.CreateBucketIfNotExists(part); err != nil {
				return nil, err
			}
			continue
		}
		if b = b.Bucket(part); b == nil {
			return nil, nil
		}
	}
	return b, nil
}

// ensureMeta validates or writes the version, mode and canary.
func (s *Store) ensureMeta(ctx context.Context) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		b, err := s.rootBucket(tx, true)
		if err != nil {
			return err
		}
		raw := b.Get([]byte(versionKey))
		if raw == nil {
			var buf [8]byte
			binary.BigEndian.PutUint64(buf[:], FormatVersion)
			if err := b.Put([]byte(versionKey), buf[:]); err != nil {
				return err
			}
		} else {
			if len(raw) != 8 {
				return fmt.Errorf("%w: malformed version record", ErrIncompatibleVersion)
			}
			if v := binary.BigEndian.Uint64(raw); v != FormatVersion {
				return fmt.Errorf("%w: registry format %d, this build supports %d", ErrIncompatibleVersion, v, FormatVersion)
			}
		}
		want := byte(0)
		if s.enc.encrypted() {
			want = modeEncrypted
		}
		mode := b.Get([]byte(modeKey))
		if mode == nil {
			if err := b.Put([]byte(modeKey), []byte{want}); err != nil {
				return err
			}
		} else if len(mode) != 1 || mode[0] != want {
			return ErrWrongMode
		}
		canary := b.Get([]byte(canaryKey))
		if s.enc.encrypted() {
			if canary == nil {
				sealed, err := s.enc.seal([]byte(canaryPlaintext))
				if err != nil {
					return err
				}
				return b.Put([]byte(canaryKey), sealed)
			}
			opened, err := s.enc.open(canary)
			if err != nil {
				return err
			}
			if string(opened) != canaryPlaintext {
				return ErrWrongMode
			}
		}
		return nil
	})
}

// Register persists a job's schedule and binds its handler in this process.
func (s *Store) Register(ctx context.Context, spec JobSpec) error {
	if err := validateName(spec.Name); err != nil {
		return err
	}
	if spec.Interval <= 0 {
		return fmt.Errorf("%w: %s", ErrInvalidInterval, spec.Name)
	}
	now := s.now()
	err := s.update(ctx, func(tx *bolt.Tx) error {
		st, err := s.loadState(tx, spec.Name)
		if errors.Is(err, ErrNotFound) {
			st = &State{Name: spec.Name, NextDue: now}
		} else if err != nil {
			return err
		}
		st.Interval = int64(spec.Interval)
		if st.NextDue.IsZero() {
			st.NextDue = now
		}
		return s.putState(tx, st)
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	if spec.Handler != nil {
		s.handlers[spec.Name] = spec.Handler
	}
	s.mu.Unlock()
	return nil
}

// Unregister removes a job's schedule and handler.
func (s *Store) Unregister(ctx context.Context, name string) error {
	if err := validateName(name); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.handlers, name)
	s.mu.Unlock()
	return s.update(ctx, func(tx *bolt.Tx) error {
		b, err := s.rootBucket(tx, false)
		if err != nil || b == nil {
			return err
		}
		return b.Delete(recordKey(name))
	})
}

// Names lists the registered job names in sorted order.
func (s *Store) Names(ctx context.Context) ([]string, error) {
	var names []string
	err := s.view(ctx, func(tx *bolt.Tx) error {
		b, err := s.rootBucket(tx, false)
		if err != nil || b == nil {
			return err
		}
		return b.ForEach(func(k, v []byte) error {
			if v == nil || len(k) == 0 || k[0] != recordPrefix {
				return nil
			}
			names = append(names, string(k[1:]))
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}

// State returns the persisted state of one job.
func (s *Store) State(ctx context.Context, name string) (State, error) {
	if err := validateName(name); err != nil {
		return State{}, err
	}
	var st *State
	err := s.view(ctx, func(tx *bolt.Tx) error {
		var err error
		st, err = s.loadState(tx, name)
		return err
	})
	if err != nil {
		return State{}, err
	}
	return *st, nil
}

// loadState reads one job record from tx.
func (s *Store) loadState(tx *bolt.Tx, name string) (*State, error) {
	b, err := s.rootBucket(tx, false)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	raw := b.Get(recordKey(name))
	if raw == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	plain, err := s.enc.open(raw)
	if err != nil {
		return nil, err
	}
	var st State
	if err := msgp.Unmarshal(plain, &st); err != nil {
		return nil, fmt.Errorf("queues: decode %q: %w", name, err)
	}
	return &st, nil
}

// putState writes one job record in tx.
func (s *Store) putState(tx *bolt.Tx, st *State) error {
	b, err := s.rootBucket(tx, true)
	if err != nil {
		return err
	}
	plain, err := msgp.Marshal(st)
	if err != nil {
		return err
	}
	sealed, err := s.enc.seal(plain)
	if err != nil {
		return err
	}
	return b.Put(recordKey(st.Name), sealed)
}

// leaseTTL is how long a claimed lease stays valid if the worker dies mid-run.
const leaseTTL = 2 * time.Minute

// Lease claims an exclusive lease on a job. A lease held by another worker that
// has not expired returns ErrLeaseHeld.
func (s *Store) Lease(ctx context.Context, name string, ttl time.Duration) (Lease, error) {
	if err := validateName(name); err != nil {
		return Lease{}, err
	}
	if ttl <= 0 {
		ttl = leaseTTL
	}
	now := s.now()
	var out Lease
	err := s.update(ctx, func(tx *bolt.Tx) error {
		st, err := s.loadState(tx, name)
		if err != nil {
			return err
		}
		if st.LeaseOwner != "" && st.LeaseOwner != s.owner && now.Before(st.LeaseUntil) {
			return fmt.Errorf("%w: %s", ErrLeaseHeld, name)
		}
		st.LeaseOwner = s.owner
		st.LeaseUntil = now.Add(ttl)
		if err := s.putState(tx, st); err != nil {
			return err
		}
		out = Lease{Name: name, Owner: s.owner, Until: st.LeaseUntil, store: s}
		return nil
	})
	if err != nil {
		return Lease{}, err
	}
	return out, nil
}

// Release drops the lease if this store still holds it.
func (l Lease) Release(ctx context.Context) error {
	if l.store == nil {
		return nil
	}
	return l.store.release(ctx, l.Name, l.Owner)
}

// release clears a lease owned by owner.
func (s *Store) release(ctx context.Context, name, owner string) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		st, err := s.loadState(tx, name)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if st.LeaseOwner != owner {
			return nil
		}
		st.LeaseOwner = ""
		st.LeaseUntil = time.Time{}
		return s.putState(tx, st)
	})
}

// RunDue runs every registered job whose next due instant has passed. A job that
// is already leased by another worker is skipped, and a missed interval results
// in one run, not a catch-up burst: the next due instant is recomputed from now.
func (s *Store) RunDue(ctx context.Context, at time.Time) ([]JobResult, error) {
	if ctx == nil {
		return nil, ErrNilContext
	}
	s.mu.RLock()
	names := make([]string, 0, len(s.handlers))
	for name := range s.handlers {
		names = append(names, name)
	}
	s.mu.RUnlock()
	sort.Strings(names)

	results := make([]JobResult, 0, len(names))
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		lease, outcome, err := s.claimDue(ctx, name, at, leaseTTL)
		if errors.Is(err, ErrNotFound) {
			results = append(results, JobResult{Name: name, Skipped: "not registered"})
			continue
		}
		if err != nil {
			return results, err
		}
		if outcome != "" {
			results = append(results, JobResult{Name: name, Skipped: outcome})
			continue
		}

		s.mu.RLock()
		handler := s.handlers[name]
		s.mu.RUnlock()
		if handler == nil {
			_ = lease.Release(ctx)
			results = append(results, JobResult{Name: name, Skipped: "no handler"})
			continue
		}

		runErr := handler(ctx)
		if err := s.complete(ctx, name, at, runErr); err != nil {
			return results, err
		}
		results = append(results, JobResult{Name: name, Ran: true, Err: runErr})
	}
	return results, nil
}

// claimDue leases a job only while it is still due, both checks inside one
// transaction. That is what makes RunDue exactly-once: a worker that read "due"
// before another worker completed cannot claim the lease afterwards, because the
// completing worker already advanced the next due instant and cleared the lease.
func (s *Store) claimDue(ctx context.Context, name string, at time.Time, ttl time.Duration) (Lease, string, error) {
	var (
		lease   Lease
		outcome string
	)
	err := s.update(ctx, func(tx *bolt.Tx) error {
		st, err := s.loadState(tx, name)
		if err != nil {
			return err
		}
		if !st.NextDue.IsZero() && at.Before(st.NextDue) {
			outcome = "not due"
			return nil
		}
		if st.LeaseOwner != "" && st.LeaseOwner != s.owner && at.Before(st.LeaseUntil) {
			outcome = "leased"
			return nil
		}
		st.LeaseOwner = s.owner
		st.LeaseUntil = at.Add(ttl)
		if err := s.putState(tx, st); err != nil {
			return err
		}
		lease = Lease{Name: name, Owner: s.owner, Until: st.LeaseUntil, store: s}
		return nil
	})
	if err != nil {
		return Lease{}, "", err
	}
	return lease, outcome, nil
}

// complete records a finished run: the failure counter, the last run and the next
// due instant, and it always clears the lease so a failed job can be retried.
func (s *Store) complete(ctx context.Context, name string, at time.Time, runErr error) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		st, err := s.loadState(tx, name)
		if err != nil {
			return err
		}
		st.LastRun = at
		st.Runs++
		if runErr != nil {
			st.Failures++
		} else {
			st.Failures = 0
		}
		if st.Interval > 0 {
			st.NextDue = at.Add(time.Duration(st.Interval))
		}
		st.LeaseOwner = ""
		st.LeaseUntil = time.Time{}
		return s.putState(tx, st)
	})
}

// VerifyAll re-reads the metadata and every job record to confirm they decode
// with the configured keys.
func (s *Store) VerifyAll(ctx context.Context) error {
	return s.view(ctx, func(tx *bolt.Tx) error {
		b, err := s.rootBucket(tx, false)
		if err != nil {
			return err
		}
		if b == nil {
			return fmt.Errorf("%w: missing root bucket", ErrWrongMode)
		}
		raw := b.Get([]byte(versionKey))
		if len(raw) != 8 || binary.BigEndian.Uint64(raw) != FormatVersion {
			return ErrIncompatibleVersion
		}
		if s.enc.encrypted() {
			canary := b.Get([]byte(canaryKey))
			if canary == nil {
				return ErrWrongMode
			}
			opened, err := s.enc.open(canary)
			if err != nil {
				return err
			}
			if string(opened) != canaryPlaintext {
				return ErrWrongMode
			}
		}
		return b.ForEach(func(k, v []byte) error {
			if v == nil || len(k) == 0 || k[0] != recordPrefix {
				return nil
			}
			plain, err := s.enc.open(v)
			if err != nil {
				return err
			}
			var st State
			return msgp.Unmarshal(plain, &st)
		})
	})
}

// RotateAll re-keys the canary and every job record under newKey, then adopts
// newKey. It is rejected on a store bound to a caller-owned transaction.
func (s *Store) RotateAll(ctx context.Context, newKey []byte) error {
	if s == nil {
		return ErrClosed
	}
	if s.tx != nil {
		return ErrInTransaction
	}
	if !s.enc.encrypted() {
		return fmt.Errorf("%w: store is not encrypted", ErrInvalidConfig)
	}
	if len(newKey) != crypto.KeySize {
		return fmt.Errorf("%w: key must be %d bytes, got %d", ErrInvalidKey, crypto.KeySize, len(newKey))
	}
	kc, err := crypto.NewKeychain([][]byte{append([]byte(nil), newKey...)})
	if err != nil {
		return err
	}
	next := &encState{kc: kc, comp: s.enc.comp}

	err = s.update(ctx, func(tx *bolt.Tx) error {
		b, err := s.rootBucket(tx, false)
		if err != nil {
			return err
		}
		if b == nil {
			return fmt.Errorf("%w: missing root bucket", ErrWrongMode)
		}
		canary := b.Get([]byte(canaryKey))
		if canary == nil {
			return ErrWrongMode
		}
		plain, err := s.enc.open(canary)
		if err != nil {
			return err
		}
		sealed, err := next.seal(plain)
		if err != nil {
			return err
		}
		if err := b.Put([]byte(canaryKey), sealed); err != nil {
			return err
		}
		var updates [][2][]byte
		if err := b.ForEach(func(k, v []byte) error {
			if v == nil || len(k) == 0 || k[0] != recordPrefix {
				return nil
			}
			plain, err := s.enc.open(v)
			if err != nil {
				return err
			}
			resealed, err := next.seal(plain)
			if err != nil {
				return err
			}
			updates = append(updates, [2][]byte{append([]byte(nil), k...), resealed})
			return nil
		}); err != nil {
			return err
		}
		for _, pair := range updates {
			if err := b.Put(pair[0], pair[1]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.enc = next
	return nil
}
