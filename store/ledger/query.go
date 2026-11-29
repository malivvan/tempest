package ledger

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	bolt "go.etcd.io/bbolt"

	binco "github.com/malivvan/tempest/internal/binco"
)

var errStop = errors.New("ledger: stop")

// EventFilter selects retained ledger events.
type EventFilter struct {
	Store  string
	Op     string
	Entity string
	Since  time.Time
	Until  time.Time
}

// Retention bounds a ledger log. MaxAge removes older events first; MaxCount
// then caps the retained sequence count.
type Retention struct {
	MaxAge   time.Duration
	MaxCount uint64
}

func readAnchor(root *bolt.Bucket) (seq uint64, hash []byte, ok bool, err error) {
	if root == nil {
		return 0, genesisHash(), false, nil
	}
	raw := root.Get([]byte(anchorKey))
	if raw == nil {
		return 0, genesisHash(), false, nil
	}
	if len(raw) != 1+8+sha256.Size {
		return 0, nil, false, fmt.Errorf("ledger: corrupt anchor record")
	}
	if raw[0] != FormatVersion {
		return 0, nil, false, fmt.Errorf("ledger: unsupported anchor format %d", raw[0])
	}
	seq = binary.BigEndian.Uint64(raw[1 : 1+8])
	hash = append([]byte(nil), raw[1+8:]...)
	return seq, hash, true, nil
}

func writeAnchor(root *bolt.Bucket, seq uint64, hash []byte) error {
	if len(hash) != sha256.Size {
		return fmt.Errorf("ledger: anchor hash must be %d bytes", sha256.Size)
	}
	raw := make([]byte, 1+8+sha256.Size)
	raw[0] = FormatVersion
	binary.BigEndian.PutUint64(raw[1:1+8], seq)
	copy(raw[1+8:], hash)
	return root.Put([]byte(anchorKey), raw)
}

// QueryEvents returns retained events matching filter, in sequence order.
func QueryEvents(ctx context.Context, b *bolt.DB, filter EventFilter, limit int) ([]Event, error) {
	if ctx == nil {
		return nil, ErrNilContext
	}
	var out []Event
	err := b.View(func(tx *bolt.Tx) error {
		root := tx.Bucket([]byte(ledgerBucket))
		if root == nil {
			return ErrNoLog
		}
		events := root.Bucket([]byte(eventsBucket))
		if events == nil {
			return nil
		}
		return events.ForEach(func(_, v []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			ev, err := decodeStoredEvent(v)
			if err != nil {
				return err
			}
			if !matchesFilter(ev, filter) {
				return nil
			}
			out = append(out, ev)
			if limit > 0 && len(out) >= limit {
				return errStop
			}
			return nil
		})
	})
	if err != nil && !errors.Is(err, errStop) {
		return nil, err
	}
	return out, nil
}

// Export writes retained events from seq onward as length-prefixed binco
// records: an 8-byte big-endian length followed by the encoded event.
func (r *Recorder) Export(ctx context.Context, w io.Writer, from uint64) (int, error) {
	if ctx == nil {
		return 0, ErrNilContext
	}
	if w == nil {
		return 0, fmt.Errorf("ledger: export writer is required")
	}
	written := 0
	err := r.b.View(func(tx *bolt.Tx) error {
		root := tx.Bucket([]byte(ledgerBucket))
		if root == nil {
			return ErrNoLog
		}
		events := root.Bucket([]byte(eventsBucket))
		if events == nil {
			return nil
		}
		return events.ForEach(func(k, v []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(k) != 8 || binary.BigEndian.Uint64(k) < from {
				return nil
			}
			ev, err := decodeStoredEvent(v)
			if err != nil {
				return err
			}
			raw, err := binco.Encode(EventBinco, ev)
			if err != nil {
				return err
			}
			var frame [8]byte
			binary.BigEndian.PutUint64(frame[:], uint64(len(raw)))
			if _, err := w.Write(frame[:]); err != nil {
				return err
			}
			if _, err := w.Write(raw); err != nil {
				return err
			}
			written++
			return nil
		})
	})
	return written, err
}

// Prune drops the contiguous prefix of events older than before and writes an
// anchor so Verify starts from the retained tail. It returns the number of
// events removed.
func (r *Recorder) Prune(ctx context.Context, before time.Time) (int, error) {
	if ctx == nil {
		return 0, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	cutoffNanos := before.UnixNano()
	var cutoff uint64
	var lastHash []byte
	err := r.b.View(func(tx *bolt.Tx) error {
		root := tx.Bucket([]byte(ledgerBucket))
		if root == nil {
			return nil
		}
		events := root.Bucket([]byte(eventsBucket))
		if events == nil {
			return nil
		}
		anchorSeq, _, _, err := readAnchor(root)
		if err != nil {
			return err
		}
		return events.ForEach(func(_, v []byte) error {
			ev, err := decodeStoredEvent(v)
			if err != nil {
				return err
			}
			if ev.Seq < anchorSeq {
				return nil
			}
			if ev.At >= cutoffNanos {
				return errStop
			}
			sum := sha256.Sum256(v[:len(v)-ed25519.SignatureSize])
			cutoff = ev.Seq + 1
			lastHash = sum[:]
			return nil
		})
	})
	if err != nil && !errors.Is(err, errStop) {
		return 0, err
	}
	if cutoff == 0 {
		return 0, nil
	}
	return r.pruneToSeq(ctx, cutoff, lastHash)
}

// ApplyRetention prunes by age and then by count.
func (r *Recorder) ApplyRetention(ctx context.Context, now time.Time, retention Retention) (int, error) {
	total := 0
	if retention.MaxAge > 0 {
		n, err := r.Prune(ctx, now.Add(-retention.MaxAge))
		if err != nil {
			return total, err
		}
		total += n
	}
	if retention.MaxCount > 0 {
		count, _, err := r.Head()
		if err != nil {
			return total, err
		}
		if count > retention.MaxCount {
			cutoff := count - retention.MaxCount
			var lastHash []byte
			err := r.b.View(func(tx *bolt.Tx) error {
				root := tx.Bucket([]byte(ledgerBucket))
				if root == nil {
					return nil
				}
				events := root.Bucket([]byte(eventsBucket))
				if events == nil {
					return nil
				}
				raw := events.Get(seqKey(cutoff - 1))
				if raw != nil && len(raw) > ed25519.SignatureSize {
					sum := sha256.Sum256(raw[:len(raw)-ed25519.SignatureSize])
					lastHash = sum[:]
				}
				return nil
			})
			if err != nil {
				return total, err
			}
			n, err := r.pruneToSeq(ctx, cutoff, lastHash)
			if err != nil {
				return total, err
			}
			total += n
		}
	}
	return total, nil
}

func (r *Recorder) pruneToSeq(ctx context.Context, cutoff uint64, lastHash []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	removed := 0
	err := r.b.Update(func(tx *bolt.Tx) error {
		root := tx.Bucket([]byte(ledgerBucket))
		if root == nil {
			return nil
		}
		events := root.Bucket([]byte(eventsBucket))
		if events == nil {
			return nil
		}
		anchorSeq, _, _, err := readAnchor(root)
		if err != nil {
			return err
		}
		if cutoff <= anchorSeq {
			return nil
		}
		var drop [][]byte
		if err := events.ForEach(func(k, _ []byte) error {
			if len(k) == 8 && binary.BigEndian.Uint64(k) < cutoff {
				drop = append(drop, append([]byte(nil), k...))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, key := range drop {
			if err := events.Delete(key); err != nil {
				return err
			}
			removed++
		}
		if lastHash == nil {
			count, tip, err := readHead(root)
			if err != nil {
				return err
			}
			if cutoff > count {
				cutoff = count
			}
			lastHash = tip
		}
		return writeAnchor(root, cutoff, lastHash)
	})
	return removed, err
}

func decodeStoredEvent(v []byte) (Event, error) {
	if len(v) < ed25519.SignatureSize {
		return Event{}, fmt.Errorf("ledger: truncated event")
	}
	encoded := v[:len(v)-ed25519.SignatureSize]
	return decodeEvent(encoded)
}

func matchesFilter(ev Event, filter EventFilter) bool {
	if filter.Store != "" && ev.Store != filter.Store {
		return false
	}
	if filter.Op != "" && ev.Op != filter.Op {
		return false
	}
	if filter.Entity != "" && ev.Entity != filter.Entity {
		return false
	}
	if !filter.Since.IsZero() && ev.At < filter.Since.UnixNano() {
		return false
	}
	if !filter.Until.IsZero() && ev.At > filter.Until.UnixNano() {
		return false
	}
	return true
}
