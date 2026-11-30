package cluster

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"time"

	"github.com/malivvan/binco/pkg/values"
	"github.com/malivvan/binco/pkg/varint"
	"github.com/malivvan/tempest/internal/raft"
	bolt "go.etcd.io/bbolt"

	binco "github.com/malivvan/tempest/internal/binco"
)

// The bolt-backed raft log store and stable store.
//
// A Raft node needs a durable log and a small key/value store; both live in one
// bbolt file next to the replica. This implementation replaces the
// github.com/malivvan/tempest/internal/raft-boltdb/v2 dependency: it keeps the same on-disk
// layout (the "logs" and "conf" buckets, log entries keyed by the 8-byte
// big-endian index), but log entries are encoded with binco. A raft.db written
// by raft-boltdb is not readable and must be re-created; it satisfies
// raft.LogStore and raft.StableStore.
const raftDBFileMode os.FileMode = 0o600

var (
	// raftLogsBucket holds the encoded raft log entries, keyed by index.
	raftLogsBucket = []byte("logs")

	// raftConfBucket holds the stable store key/value pairs (term, vote and
	// whatever else raft persists outside the log).
	raftConfBucket = []byte("conf")

	// errRaftKeyNotFound reports a stable-store key that was never written.
	// raft detects a missing key by comparing the error text to "not found"
	// (what raft-boltdb returned), so the message has to stay exactly that.
	errRaftKeyNotFound = errors.New("not found")
)

// boltStore is the raft log and stable store. It is opened once per node and
// closed with it; all methods are safe for concurrent use because bbolt
// serializes writers and allows concurrent readers.
type boltStore struct {
	conn *bolt.DB
	path string
}

// openBoltStore opens (creating it when necessary) the raft store at path.
func openBoltStore(path string) (*boltStore, error) {
	conn, err := bolt.Open(path, raftDBFileMode, nil)
	if err != nil {
		return nil, err
	}
	s := &boltStore{conn: conn, path: path}
	if err := s.initialize(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return s, nil
}

// initialize creates the buckets the store writes into.
func (s *boltStore) initialize() error {
	return s.conn.Update(func(tx *bolt.Tx) error {
		if _, err := tx.CreateBucketIfNotExists(raftLogsBucket); err != nil {
			return err
		}
		_, err := tx.CreateBucketIfNotExists(raftConfBucket)
		return err
	})
}

// Path returns the file the store was opened on.
func (s *boltStore) Path() string { return s.path }

// Close releases the database handle.
func (s *boltStore) Close() error {
	if s == nil || s.conn == nil {
		return nil
	}
	return s.conn.Close()
}

// Sync fsyncs the database file.
func (s *boltStore) Sync() error {
	if s == nil || s.conn == nil {
		return nil
	}
	return s.conn.Sync()
}

// FirstIndex returns the lowest log index on disk, or 0 for an empty log.
func (s *boltStore) FirstIndex() (uint64, error) {
	var first uint64
	err := s.conn.View(func(tx *bolt.Tx) error {
		k, _ := tx.Bucket(raftLogsBucket).Cursor().First()
		if k == nil {
			return nil
		}
		first = binary.BigEndian.Uint64(k)
		return nil
	})
	return first, err
}

// LastIndex returns the highest log index on disk, or 0 for an empty log.
func (s *boltStore) LastIndex() (uint64, error) {
	var last uint64
	err := s.conn.View(func(tx *bolt.Tx) error {
		k, _ := tx.Bucket(raftLogsBucket).Cursor().Last()
		if k == nil {
			return nil
		}
		last = binary.BigEndian.Uint64(k)
		return nil
	})
	return last, err
}

// GetLog reads the log entry at idx into log.
func (s *boltStore) GetLog(idx uint64, log *raft.Log) error {
	return s.conn.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(raftLogsBucket).Get(raftIndexKey(idx))
		if raw == nil {
			return raft.ErrLogNotFound
		}
		return decodeRaftLog(raw, log)
	})
}

// StoreLog writes one log entry.
func (s *boltStore) StoreLog(log *raft.Log) error {
	return s.StoreLogs([]*raft.Log{log})
}

// StoreLogs writes a batch of log entries in one transaction.
func (s *boltStore) StoreLogs(logs []*raft.Log) error {
	encoded := make([][]byte, len(logs))
	keys := make([][]byte, len(logs))
	for i, log := range logs {
		raw, err := encodeRaftLog(log)
		if err != nil {
			return err
		}
		encoded[i] = raw
		keys[i] = raftIndexKey(log.Index)
	}
	return s.conn.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(raftLogsBucket)
		for i := range keys {
			if err := bucket.Put(keys[i], encoded[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteRange removes every log entry in [min, max].
func (s *boltStore) DeleteRange(min, max uint64) error {
	return s.conn.Update(func(tx *bolt.Tx) error {
		cursor := tx.Bucket(raftLogsBucket).Cursor()
		for k, _ := cursor.Seek(raftIndexKey(min)); k != nil; k, _ = cursor.Next() {
			if binary.BigEndian.Uint64(k) > max {
				break
			}
			if err := cursor.Delete(); err != nil {
				return err
			}
		}
		return nil
	})
}

// Set stores a stable key/value pair.
func (s *boltStore) Set(k, v []byte) error {
	return s.conn.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(raftConfBucket).Put(k, v)
	})
}

// Get reads a stable key/value pair. A key that was never written reports
// errRaftKeyNotFound.
func (s *boltStore) Get(k []byte) ([]byte, error) {
	var out []byte
	err := s.conn.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(raftConfBucket).Get(k)
		if raw == nil {
			return errRaftKeyNotFound
		}
		out = append([]byte(nil), raw...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SetUint64 stores a uint64 value in the stable store.
func (s *boltStore) SetUint64(key []byte, val uint64) error {
	return s.Set(key, raftIndexKey(val))
}

// GetUint64 reads a uint64 value from the stable store.
func (s *boltStore) GetUint64(key []byte) (uint64, error) {
	raw, err := s.Get(key)
	if err != nil {
		return 0, err
	}
	if len(raw) != 8 {
		return 0, fmt.Errorf("cluster: raft key %q holds %d bytes, want 8", key, len(raw))
	}
	return binary.BigEndian.Uint64(raw), nil
}

// raftIndexKey encodes a log index as the big-endian key the store sorts by.
func raftIndexKey(u uint64) []byte {
	key := make([]byte, 8)
	binary.BigEndian.PutUint64(key, u)
	return key
}

// encodeRaftLog serializes a log entry for storage.
func encodeRaftLog(log *raft.Log) ([]byte, error) {
	return binco.Encode(raftLogBinco, *log)
}

// decodeRaftLog parses a stored log entry.
func decodeRaftLog(raw []byte, log *raft.Log) error {
	if log == nil {
		return fmt.Errorf("cluster: decode raft log: nil destination")
	}
	decoded, err := binco.Decode(raftLogBinco, raw)
	if err != nil {
		return fmt.Errorf("%w: decode raft log: %v", ErrRaftLogFormat, err)
	}
	*log = decoded
	return nil
}

// ErrRaftLogFormat reports a raft log entry that is not in this build's binco
// format. A raft.db written by an earlier (msgpack) build fails closed.
var ErrRaftLogFormat = errors.New("cluster: unsupported raft log format")

// raftLogBinco serializes a raft.Log. It is hand-written because raft.Log is a
// foreign type, and it preserves the zero AppendedAt that raft leaves unset.
var raftLogBinco = raftLogCodec{}

type raftLogCodec struct{}

// raftZeroTime is the sentinel for time.Time{} in a log entry.
const raftZeroTime = math.MinInt64

func encodeRaftTime(t time.Time) int64 {
	if t.IsZero() {
		return raftZeroTime
	}
	return t.UnixNano()
}

func decodeRaftTime(n int64) time.Time {
	if n == raftZeroTime {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

func (raftLogCodec) Size(v raft.Log) int {
	return varint.Uint64.Size(v.Index) + varint.Uint64.Size(v.Term) + varint.Byte.Size(byte(v.Type)) +
		values.ByteSlice.Size(v.Data) + values.ByteSlice.Size(v.Extensions) +
		varint.Int64.Size(encodeRaftTime(v.AppendedAt))
}

func (raftLogCodec) Marshal(v raft.Log, bs []byte) int {
	n := varint.Uint64.Marshal(v.Index, bs)
	n += varint.Uint64.Marshal(v.Term, bs[n:])
	n += varint.Byte.Marshal(byte(v.Type), bs[n:])
	n += values.ByteSlice.Marshal(v.Data, bs[n:])
	n += values.ByteSlice.Marshal(v.Extensions, bs[n:])
	n += varint.Int64.Marshal(encodeRaftTime(v.AppendedAt), bs[n:])
	return n
}

func (raftLogCodec) Unmarshal(bs []byte) (v raft.Log, n int, err error) {
	var n1 int
	if v.Index, n1, err = varint.Uint64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Term, n1, err = varint.Uint64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	var kind byte
	if kind, n1, err = varint.Byte.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	v.Type = raft.LogType(kind)
	if v.Data, n1, err = values.ByteSlice.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Extensions, n1, err = values.ByteSlice.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	var appended int64
	if appended, n1, err = varint.Int64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	v.AppendedAt = decodeRaftTime(appended)
	return v, n, nil
}

func (c raftLogCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// The store is handed to raft as both halves of its persistent state.
var (
	_ raft.LogStore    = (*boltStore)(nil)
	_ raft.StableStore = (*boltStore)(nil)
)
