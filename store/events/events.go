// Package events is an append-only, sequenced event stream: a durable outbox,
// write-ahead record or session log with gap-free sequence numbers, replay from
// an acknowledged position, trimming and durable subscriptions.
//
// Every stream is its own bucket under the store's root. Entries are keyed by an
// 8-byte big-endian sequence number, so a cursor walks them in append order, and
// each value is a framed record (a CRC over a binco entry record carrying the
// timestamp, kind, key and payload) that is compressed and sealed like any
// other tempest value when encryption is on.
package events

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"sort"
	"sync"
	"time"

	"github.com/malivvan/tempest/internal/compress"
	"github.com/malivvan/tempest/internal/crypto"
	"github.com/malivvan/tempest/metrics"
	bolt "go.etcd.io/bbolt"
)

// FormatVersion is the on-disk event-store format this build writes and accepts.
const FormatVersion uint64 = 2

// Reserved keys inside one stream. Every metadata key starts with a NUL byte and
// every entry key with entryPrefix, so a cursor can tell them apart without
// relying on lengths: "__mode__" and "\x00trimmed" are eight bytes too.
const (
	versionKey = "\x00version"
	modeKey    = "\x00mode"
	canaryKey  = "\x00canary"
	nextKey    = "\x00next"
	trimmedKey = "\x00trimmed"

	// entryPrefix starts an entry key: prefix | 8-byte big-endian sequence.
	entryPrefix byte = 0x01

	// modeEncrypted marks a log whose frames are sealed.
	modeEncrypted byte = 1 << 0

	// frameCRCSize is the CRC prefix of every entry frame. The rest of the
	// frame is one binco-encoded entry record.
	frameCRCSize = 4
)

// Errors returned by the package.
var (
	// ErrClosed reports an operation on a closed store.
	ErrClosed = errors.New("events: store is closed")

	// ErrNilContext reports a nil context.
	ErrNilContext = errors.New("events: nil context")

	// ErrNilParam reports a missing required parameter.
	ErrNilParam = errors.New("events: nil parameter")

	// ErrInvalidName reports an empty or reserved log name.
	ErrInvalidName = errors.New("events: invalid stream name")

	// ErrInvalidConfig reports an unusable configuration.
	ErrInvalidConfig = errors.New("events: invalid configuration")

	// ErrInvalidKey reports a missing or malformed encryption key.
	ErrInvalidKey = crypto.ErrInvalidKey

	// ErrWrongMode reports a log opened with the wrong encryption mode.
	ErrWrongMode = errors.New("events: encryption mode does not match")

	// ErrIncompatibleVersion reports a log written by another format.
	ErrIncompatibleVersion = errors.New("events: incompatible on-disk format version")

	// ErrTrimmed reports a read that starts before the trimmed watermark.
	ErrTrimmed = errors.New("events: entries were trimmed")

	// ErrCorrupt reports a frame that does not match its checksum.
	ErrCorrupt = errors.New("events: corrupt entry frame")

	// ErrInTransaction reports an operation that cannot run on a store bound to
	// a caller-owned transaction (rotation).
	ErrInTransaction = errors.New("events: operation is not available inside an explicit transaction")
)

// Config configures a Store.
type Config struct {
	// Root is the bucket path holding every log; empty means the database root.
	Root [][]byte

	// Secret is the 32-byte key used when EncryptValues is enabled.
	Secret []byte
	// SecretFallbacks are additional keys the store decrypts values with, tried
	// in order when Secret does not authenticate one. Writes always use Secret.
	// A key rotation uses one so a store that has already been re-keyed and one
	// that has not are both readable while it runs.
	SecretFallbacks [][]byte

	// EncryptValues seals entry frames and the canary.
	EncryptValues bool

	// Compress Zstd-compresses frames on the plaintext side of encryption.
	Compress      bool
	CompressLevel int
	MinCompress   int

	// Ledger, when non-nil, receives one sink entry per appended frame.
	Ledger LedgerSink

	// Metrics, when non-nil, receives operation counters.
	Metrics metrics.Observer
}

// LedgerSink receives a digest for every appended entry. It matches the root
// package's ledger sink without making this package depend on it.
type LedgerSink interface {
	Record(logName string, seq uint64, digest uint32)
}

type encState struct {
	kc   *crypto.Keychain
	comp *compress.Codec
}

func (e *encState) encrypted() bool { return e != nil && e.kc != nil }

// Store owns the event-stream buckets of one database.
type Store struct {
	db     *bolt.DB
	tx     *bolt.Tx
	root   [][]byte
	enc    *encState
	ledger LedgerSink
	obs    metrics.Observer

	mu     sync.RWMutex
	closed bool
}

// Open opens the event store over an already-open bbolt database. The caller owns
// db and must not close it while the store is in use.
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
	for _, part := range cfg.Root {
		if err := validateName(string(part)); err != nil {
			return nil, err
		}
	}
	enc, err := resolveEnc(cfg)
	if err != nil {
		return nil, err
	}
	return &Store{
		db:     db,
		root:   cloneRoot(cfg.Root),
		enc:    enc,
		ledger: cfg.Ledger,
		obs:    cfg.Metrics,
	}, nil
}

// resolveEnc builds the encryption and compression state.
func resolveEnc(cfg Config) (*encState, error) {
	if !cfg.EncryptValues && !cfg.Compress {
		return nil, nil
	}
	state := &encState{}
	if cfg.Compress {
		codec, err := compress.NewCodec(compress.Config{Level: cfg.CompressLevel, MinSize: cfg.MinCompress})
		if err != nil {
			return nil, err
		}
		state.comp = codec
	}
	if cfg.EncryptValues {
		keychain, err := crypto.NewKeychain(append([][]byte{cfg.Secret}, cfg.SecretFallbacks...))
		if err != nil {
			return nil, err
		}
		state.kc = keychain
	}
	return state, nil
}

// WithTransaction binds the store to a caller-owned transaction, so an Append
// commits with the caller's data: the outbox pattern. The caller commits or
// rolls back; the store never does.
func (s *Store) WithTransaction(tx *bolt.Tx) *Store {
	if s == nil || tx == nil {
		return nil
	}
	return &Store{
		db:     s.db,
		tx:     tx,
		root:   cloneRoot(s.root),
		enc:    s.enc,
		ledger: s.ledger,
		obs:    s.obs,
	}
}

// Close marks the store closed. It never closes the borrowed database.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

// Stream returns the named stream handle.
func (s *Store) Stream(name string) *Stream {
	if s == nil {
		return nil
	}
	return &Stream{store: s, name: name}
}

// Streams lists the stream names in the store, sorted.
func (s *Store) Streams(ctx context.Context) ([]string, error) {
	if s == nil {
		return nil, ErrClosed
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	var out []string
	err := s.view(ctx, func(tx *bolt.Tx) error {
		root := s.rootBucket(tx)
		if root == nil {
			return nil
		}
		return root.ForEach(func(k, v []byte) error {
			if v == nil {
				out = append(out, string(k))
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// update runs fn in a write transaction, or in the bound one.
func (s *Store) update(ctx context.Context, fn func(tx *bolt.Tx) error) error {
	if s.tx != nil {
		return fn(s.tx)
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fn(tx)
	})
}

// view runs fn in a read transaction, or in the bound one.
func (s *Store) view(ctx context.Context, fn func(tx *bolt.Tx) error) error {
	if s.tx != nil {
		return fn(s.tx)
	}
	return s.db.View(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fn(tx)
	})
}

// rootBucket returns the store's root bucket, if it exists.
func (s *Store) rootBucket(tx *bolt.Tx) *bolt.Bucket {
	if tx == nil {
		return nil
	}
	if len(s.root) == 0 {
		return nil
	}
	b := tx.Bucket(s.root[0])
	for _, part := range s.root[1:] {
		if b == nil {
			return nil
		}
		b = b.Bucket(part)
	}
	return b
}

// createRootBucket returns the root bucket, creating it when create is set.
func (s *Store) createRootBucket(tx *bolt.Tx, create bool) (*bolt.Bucket, error) {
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

// seal compresses and encrypts a frame with the store's current state.
func (s *Store) seal(plain []byte) ([]byte, error) { return s.enc.seal(plain) }

// open decrypts and decompresses a frame with the store's current state.
func (s *Store) open(raw []byte) ([]byte, error) { return s.enc.open(raw) }

// seal compresses then encrypts with this state's codec and keychain.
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

// open decrypts then decompresses with this state's keychain and codec.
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

// Stream is one named append-only event stream.
type Stream struct {
	store *Store
	name  string
}

// Name returns the stream's name.
func (l *Stream) Name() string {
	if l == nil {
		return ""
	}
	return l.name
}

// Entry is one appended record.
type Entry struct {
	// Seq is the gap-free sequence number; the first entry is 0.
	Seq uint64
	// At is the append time.
	At time.Time
	// Kind and Key are caller labels, used by filters.
	Kind string
	Key  string
	// Payload is the appended bytes.
	Payload []byte
}

// AppendOptions labels an entry.
type AppendOptions struct {
	// Kind and Key label the entry for filters. Both are optional.
	Kind string
	Key  string
	// At overrides the append time; zero selects the clock.
	At time.Time
}

// Filter selects entries for a subscription. Empty fields match anything.
type Filter struct {
	Kind string
	Key  string
}

// Matches reports whether e passes f.
func (f Filter) Matches(e Entry) bool {
	if f.Kind != "" && f.Kind != e.Kind {
		return false
	}
	if f.Key != "" && f.Key != e.Key {
		return false
	}
	return true
}

// Append adds one entry to the stream and returns its sequence number. The sequence is
// allocated inside the write transaction, so concurrent appends are gap-free
// and ordered, and a rolled-back transaction leaves no entry and no gap.
func (l *Stream) Append(ctx context.Context, payload []byte, opts AppendOptions) (uint64, error) {
	if l == nil || l.store == nil {
		return 0, ErrClosed
	}
	s := l.store
	if ctx == nil {
		return 0, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	at := opts.At
	if at.IsZero() {
		at = time.Now()
	}
	var seq uint64
	err := s.update(ctx, func(tx *bolt.Tx) error {
		b, err := s.ensureStream(tx, l.name, true)
		if err != nil {
			return err
		}
		next, err := readUint(b, nextKey)
		if err != nil {
			return err
		}
		seq = next
		frame := encodeFrame(at, opts.Kind, opts.Key, payload)
		sealed, err := s.seal(frame)
		if err != nil {
			return err
		}
		if err := b.Put(seqKey(seq), sealed); err != nil {
			return err
		}
		return writeUint(b, nextKey, seq+1)
	})
	if err != nil {
		return 0, err
	}
	if s.ledger != nil {
		s.ledger.Record(l.name, seq, crc32.ChecksumIEEE(payload))
	}
	return seq, nil
}

// Read returns up to limit entries starting at seq from. It reports a position
// that has already been trimmed with ErrTrimmed.
func (l *Stream) Read(ctx context.Context, from uint64, limit int) ([]Entry, error) {
	if l == nil || l.store == nil {
		return nil, ErrClosed
	}
	s := l.store
	if ctx == nil {
		return nil, ErrNilContext
	}
	var out []Entry
	err := s.view(ctx, func(tx *bolt.Tx) error {
		b, err := s.ensureStream(tx, l.name, false)
		if err != nil || b == nil {
			if err == nil && from > 0 {
				return fmt.Errorf("%w: stream %q does not exist", ErrTrimmed, l.name)
			}
			return err
		}
		trimmed, err := readUint(b, trimmedKey)
		if err != nil {
			return err
		}
		if from < trimmed {
			return fmt.Errorf("%w: from %d, trimmed before %d", ErrTrimmed, from, trimmed)
		}
		c := b.Cursor()
		for k, v := c.Seek(seqKey(from)); k != nil && v != nil; k, v = c.Next() {
			if !isEntryKey(k) {
				continue
			}
			if limit > 0 && len(out) >= limit {
				break
			}
			seq := binary.BigEndian.Uint64(k[1:])
			entry, err := s.decodeEntry(seq, v)
			if err != nil {
				return err
			}
			out = append(out, entry)
			if limit > 0 && len(out) >= limit {
				break
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Range returns entries with from <= seq < to. A non-positive to means "to the
// end".
func (l *Stream) Range(ctx context.Context, from, to uint64) ([]Entry, error) {
	entries, err := l.Read(ctx, from, 0)
	if err != nil {
		return nil, err
	}
	if to == 0 {
		return entries, nil
	}
	kept := entries[:0]
	for _, entry := range entries {
		if entry.Seq >= to {
			break
		}
		kept = append(kept, entry)
	}
	return kept, nil
}

// Head returns the sequence number the next Append will use.
func (l *Stream) Head(ctx context.Context) (uint64, error) {
	if l == nil || l.store == nil {
		return 0, ErrClosed
	}
	s := l.store
	if ctx == nil {
		return 0, ErrNilContext
	}
	var next uint64
	err := s.view(ctx, func(tx *bolt.Tx) error {
		b, err := s.ensureStream(tx, l.name, false)
		if err != nil || b == nil {
			return err
		}
		next, err = readUint(b, nextKey)
		return err
	})
	return next, err
}

// Subscribe streams matching entries from seq from onward until ctx is
// cancelled, then closes the channel. The caller resumes after a restart by
// passing the last sequence it acknowledged.
func (l *Stream) Subscribe(ctx context.Context, from uint64, filter Filter) (<-chan Entry, error) {
	if l == nil || l.store == nil {
		return nil, ErrClosed
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make(chan Entry)
	go l.pump(ctx, from, filter, out)
	return out, nil
}

// pump polls the stream and forwards matches. Polling keeps the primitive small
// and needs no in-process broker: the stream itself is the durable queue.
func (l *Stream) pump(ctx context.Context, from uint64, filter Filter, out chan<- Entry) {
	defer close(out)
	const interval = 20 * time.Millisecond
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return
		}
		entries, err := l.Read(ctx, from, 0)
		if err != nil && !errors.Is(err, ErrTrimmed) {
			return
		}
		if errors.Is(err, ErrTrimmed) {
			// Skip forward to the trimmed watermark instead of stopping.
			if head, herr := l.Head(ctx); herr == nil && head > from {
				from = head
			}
		}
		for _, entry := range entries {
			if !filter.Matches(entry) {
				from = entry.Seq + 1
				continue
			}
			select {
			case <-ctx.Done():
				return
			case out <- entry:
				from = entry.Seq + 1
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Trim deletes entries below before and returns how many it removed. Reads that
// start below the new watermark return ErrTrimmed.
func (l *Stream) Trim(ctx context.Context, before uint64) (int, error) {
	if l == nil || l.store == nil {
		return 0, ErrClosed
	}
	s := l.store
	if ctx == nil {
		return 0, ErrNilContext
	}
	removed := 0
	err := s.update(ctx, func(tx *bolt.Tx) error {
		b, err := s.ensureStream(tx, l.name, false)
		if err != nil || b == nil {
			return err
		}
		trimmed, err := readUint(b, trimmedKey)
		if err != nil {
			return err
		}
		if before <= trimmed {
			return nil
		}
		c := b.Cursor()
		for k, v := c.First(); k != nil && v != nil; k, v = c.Next() {
			if !isEntryKey(k) {
				continue
			}
			if binary.BigEndian.Uint64(k[1:]) >= before {
				break
			}
			if err := b.Delete(k); err != nil {
				return err
			}
			removed++
		}
		return writeUint(b, trimmedKey, before)
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// ensureStream returns the named stream bucket. A missing stream is a nil bucket,
// never an error; creation writes the version, mode and canary so a reopened store fails
// closed on a mode mismatch.
func (s *Store) ensureStream(tx *bolt.Tx, name string, create bool) (*bolt.Bucket, error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	root, err := s.createRootBucket(tx, create)
	if err != nil {
		return nil, err
	}
	if root == nil {
		return nil, nil
	}
	var b *bolt.Bucket
	if create {
		if b, err = root.CreateBucketIfNotExists([]byte(name)); err != nil {
			return nil, err
		}
	} else if b = root.Bucket([]byte(name)); b == nil {
		return nil, nil
	}
	if err := s.checkMeta(b, !create); err != nil {
		return nil, err
	}
	return b, nil
}
