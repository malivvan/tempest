// Package ledger provides a tamper-evident, append-only ledger log for tempest.
//
// A Recorder appends signed, hash-linked events to a bbolt database: each event
// carries the account, its identity, the schema and store, the operation, the
// entity and a SHA-256 digest of the written payload. It is signed with the
// account's Ed25519 identity key and links to its predecessor with a hash
// chain. Verify replays the chain, checks every signature against the identity
// it names and asks an authorizer whether that identity may write the event's
// schema, so write permission is a cryptographic check.
//
// Events are serialised with the deterministic JSON encoder in this package:
// object keys sorted at every depth, no insignificant whitespace, numbers
// preserved verbatim. The signed and chained bytes therefore do not depend on
// struct field order, and a later map field cannot produce two encodings for
// one logical event.
package ledger

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/malivvan/tempest/internal"

	"github.com/malivvan/tempest/internal/crypto/slip10"
	bolt "go.etcd.io/bbolt"
)

// Reserved bucket and record names under the database root. The ledger log
// lives in its own top-level bucket, named by the internal/bucket registry.
const (
	ledgerBucket = internal.LEDGER
	eventsBucket = "events"
	headKey      = "head"
	anchorKey    = "anchor"

	// FormatVersion is the on-disk ledger format. Unknown versions fail closed.
	FormatVersion = 1

	// genesisDomain anchors the start of every chain.
	genesisDomain = "tempest/ledger/v1/genesis"
)

// Store names used by the sub-stores. They are the root bucket names from the
// internal/bucket registry and are persisted in event records, so existing values are
// never renamed.
const (
	StoreRecord = internal.RECORD
	StoreFSTree = internal.FSTREE
	StoreSeries = internal.SERIES
	StoreVector = internal.VECTOR
	StoreGraphs = internal.GRAPHS
	StoreObject = internal.OBJECT
	StoreSearch = internal.SEARCH
)

var (
	// ErrNoLog is returned when verification finds no ledger log.
	ErrNoLog = errors.New("ledger: no ledger log")
	// ErrNilContext reports a nil context passed to a context-aware operation.
	ErrNilContext = errors.New("ledger: nil context")
)

// Entry is what a store reports after a committed write. It is the unsigned
// raw material that Record turns into a signed Event.
type Entry struct {
	Store  string
	Op     string
	Entity string
	Digest []byte // SHA-256 of the written payload; nil for deletes
	At     time.Time
}

// Sink receives committed write entries. The four stores accept an optional
// Sink and call it after each committed write.
type Sink interface {
	Record(Entry) error
}

// SinkFunc adapts a function to Sink.
type SinkFunc func(Entry) error

// Record implements Sink.
func (f SinkFunc) Record(e Entry) error { return f(e) }

// Event is the signed, hash-linked unit persisted to disk.
type Event struct {
	Seq      uint64            `json:"seq"`
	Account  string            `json:"account"`
	Identity ed25519.PublicKey `json:"identity"`
	Schema   string            `json:"schema"`
	Store    string            `json:"store"`
	Op       string            `json:"op"`
	Entity   string            `json:"entity"`
	Digest   []byte            `json:"digest,omitempty"`
	At       int64             `json:"at"`
	PrevHash []byte            `json:"prev"`
}

// Authorizer decides whether an identity may write a schema. Verify calls it
// for every event before it checks the signature, so a grant revoked on disk
// makes the trail unverifiable for that identity.
type Authorizer func(identity ed25519.PublicKey, schema string) bool

// Result reports the outcome of a verification.
type Result struct {
	// Count is the number of events in the chain.
	Count uint64
	// Tip is the SHA-256 of the last event, or the genesis hash when empty.
	Tip []byte
}

// Recorder appends signed, hash-linked events to a bbolt database.
type Recorder struct {
	b        *bolt.DB
	identity ed25519.PrivateKey
	account  string
	schema   string
	now      func() time.Time
	// nowMu guards now: a replicated FSM pins it while applying a command, and
	// Record may run concurrently from other goroutines.
	nowMu sync.RWMutex
}

// NewRecorder returns a Recorder writing to b, signing every event with the
// account identity key and stamping the account and schema. It is safe for
// concurrent use.
func NewRecorder(b *bolt.DB, identity ed25519.PrivateKey, account, schema string) *Recorder {
	return &Recorder{b: b, identity: append(ed25519.PrivateKey(nil), identity...), account: account, schema: schema, now: time.Now}
}

// Record appends one signed event to the log.
func (r *Recorder) Record(entry Entry) error {
	if len(r.identity) != ed25519.PrivateKeySize {
		return fmt.Errorf("ledger: recorder has no identity key")
	}
	return r.b.Update(func(tx *bolt.Tx) error {
		return r.recordTx(tx, entry)
	})
}

// Head returns the current event count and chain tip, or the genesis hash when
// the log is empty. Operators use it to anchor the tip externally.
func (r *Recorder) Head() (count uint64, tip []byte, err error) {
	err = r.b.View(func(tx *bolt.Tx) error {
		root := tx.Bucket([]byte(ledgerBucket))
		if root == nil {
			count, tip = 0, genesisHash()
			return nil
		}
		count, tip, err = readHead(root)
		return err
	})
	return count, tip, err
}

// SetNow replaces the clock used when an entry carries no instant of its own.
// A replicated FSM pins it to the leader's instant while applying a command, so
// every replica signs the same event. Passing nil restores the wall clock.
func (r *Recorder) SetNow(fn func() time.Time) {
	if r == nil {
		return
	}
	if fn == nil {
		fn = time.Now
	}
	r.nowMu.Lock()
	defer r.nowMu.Unlock()
	r.now = fn
}

// clock reads the current clock under the lock.
func (r *Recorder) clock() time.Time {
	r.nowMu.RLock()
	defer r.nowMu.RUnlock()
	return r.now()
}

func (r *Recorder) recordTx(tx *bolt.Tx, entry Entry) error {
	root, err := tx.CreateBucketIfNotExists([]byte(ledgerBucket))
	if err != nil {
		return err
	}

	count, tip, err := readHead(root)
	if err != nil {
		return err
	}

	at := entry.At
	if at.IsZero() {
		at = r.clock()
	}

	identityPub, ok := r.identity.Public().(ed25519.PublicKey)
	if !ok {
		return fmt.Errorf("ledger: recorder identity has no public key")
	}
	ev := Event{
		Seq:      count,
		Account:  r.account,
		Identity: identityPub,
		Schema:   r.schema,
		Store:    entry.Store,
		Op:       entry.Op,
		Entity:   entry.Entity,
		Digest:   entry.Digest,
		At:       at.UnixNano(),
		PrevHash: tip,
	}
	if len(ev.Digest) != 0 && len(ev.Digest) != sha256.Size {
		return fmt.Errorf("ledger: digest must be %d bytes, got %d", sha256.Size, len(ev.Digest))
	}

	// Sign the canonical encoding, not encoding/json's struct order: an event
	// that later grows a map field must still produce one signature for one
	// logical value. The bytes stored are the bytes signed.
	encoded, err := canonicalBytes(ev)
	if err != nil {
		return fmt.Errorf("ledger: encode event: %w", err)
	}
	sig := ed25519.Sign(r.identity, encoded)

	events, err := root.CreateBucketIfNotExists([]byte(eventsBucket))
	if err != nil {
		return err
	}
	if err := events.Put(seqKey(ev.Seq), append(encoded, sig...)); err != nil {
		return err
	}

	sum := sha256.Sum256(encoded)
	return writeHead(root, ev.Seq+1, sum)
}

// Verify replays the ledger log in b and checks that every event has a valid
// signature from the identity it names, that the identity may write the event's
// schema, and that the event links to its predecessor. It returns the event
// count and tip.
func Verify(b *bolt.DB, authorize Authorizer) (Result, error) {
	var res Result
	err := b.View(func(tx *bolt.Tx) error {
		root := tx.Bucket([]byte(ledgerBucket))
		if root == nil {
			return ErrNoLog
		}
		anchorSeq, anchorHash, hasAnchor, err := readAnchor(root)
		if err != nil {
			return err
		}
		prev := genesisHash()
		var count uint64
		if hasAnchor {
			prev = anchorHash
			count = anchorSeq
		}

		events := root.Bucket([]byte(eventsBucket))
		if events == nil {
			res.Count = count
			res.Tip = prev
			return nil
		}

		err = events.ForEach(func(_, v []byte) error {
			if len(v) < ed25519.SignatureSize {
				return fmt.Errorf("ledger: event %d: truncated record", count)
			}
			encoded := v[:len(v)-ed25519.SignatureSize]
			sig := v[len(v)-ed25519.SignatureSize:]

			var ev Event
			if err := json.Unmarshal(encoded, &ev); err != nil {
				return fmt.Errorf("ledger: decode event %d: %w", count, err)
			}
			if ev.Seq != count {
				return fmt.Errorf("ledger: non-monotonic sequence: got %d want %d", ev.Seq, count)
			}
			if len(ev.Identity) != ed25519.PublicKeySize {
				return fmt.Errorf("ledger: event %d names no identity", ev.Seq)
			}
			if authorize == nil || !authorize(ev.Identity, ev.Schema) {
				return fmt.Errorf("ledger: identity is not authorized for schema %q", ev.Schema)
			}
			if !ed25519.Verify(ev.Identity, encoded, sig) {
				return fmt.Errorf("ledger: bad signature on event %d", ev.Seq)
			}
			if !bytes.Equal(ev.PrevHash, prev) {
				return fmt.Errorf("ledger: broken chain at event %d", ev.Seq)
			}
			sum := sha256.Sum256(encoded)
			prev = sum[:]
			count++
			return nil
		})
		if err != nil {
			return err
		}
		res.Count = count
		res.Tip = prev
		return nil
	})
	return res, err
}

// DeriveKey derives an Ed25519 key pair from the Argon2id seed at a hardened
// SLIP-0010 path (for example "m/0'"), mirroring the datastore sub-key
// derivation.
func DeriveKey(seed []byte, path string) (ed25519.PublicKey, ed25519.PrivateKey, error) {
	node, err := slip10.DeriveForPath(path, seed)
	if err != nil {
		return nil, nil, fmt.Errorf("ledger: derive %s: %w", path, err)
	}
	defer slip10.Destroy(node)
	pub, priv := node.KeyPair()
	return pub, priv, nil
}

func seqKey(seq uint64) []byte {
	var k [8]byte
	binary.BigEndian.PutUint64(k[:], seq)
	return k[:]
}

func genesisHash() []byte {
	sum := sha256.Sum256([]byte(genesisDomain))
	return sum[:]
}

// readHead returns the event count and chain tip, or the genesis state when no
// head has been written yet.
func readHead(root *bolt.Bucket) (count uint64, tip []byte, err error) {
	raw := root.Get([]byte(headKey))
	if raw == nil {
		return 0, genesisHash(), nil
	}
	if len(raw) != 1+8+sha256.Size {
		return 0, nil, fmt.Errorf("ledger: corrupt head record")
	}
	if raw[0] != FormatVersion {
		return 0, nil, fmt.Errorf("ledger: unsupported ledger format %d", raw[0])
	}
	count = binary.BigEndian.Uint64(raw[1 : 1+8])
	tip = append([]byte(nil), raw[1+8:]...)
	return count, tip, nil
}

func writeHead(root *bolt.Bucket, count uint64, tip [32]byte) error {
	raw := make([]byte, 1+8+sha256.Size)
	raw[0] = FormatVersion
	binary.BigEndian.PutUint64(raw[1:1+8], count)
	copy(raw[1+8:], tip[:])
	return root.Put([]byte(headKey), raw)
}
