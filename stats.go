package tempest

import (
	"context"
	"errors"
	"fmt"

	bolt "go.etcd.io/bbolt"
)

// ErrQuotaExceeded reports a store whose measured usage exceeds its configured
// quota.
var ErrQuotaExceeded = errors.New("tempest: quota exceeded")

// StoreUsage is the live footprint of one root bucket.
type StoreUsage struct {
	Buckets int
	Keys    int64
	Bytes   int64
}

// StoreStats reports the database and per-store footprint. Bytes is the file
// size; Stores covers every top-level bucket, including the trace log.
type StoreStats struct {
	Path      string
	Bytes     int64
	FreeBytes int64
	Stores    map[string]StoreUsage
}

// Quota caps the measured bytes of named stores. An absent or non-positive
// entry is unlimited.
type Quota struct {
	MaxBytes map[string]int64
}

// SetQuota installs a quota used by CheckQuota. It does not wrap the stores'
// write paths; callers that need automatic enforcement should call CheckQuota
// at their own write boundary.
func (s *Store) SetQuota(quota Quota) {
	if s == nil {
		return
	}
	s.quotaMu.Lock()
	s.quota = quota
	s.quotaMu.Unlock()
}

// Stats walks the live bucket tree and reports per-store keys and bytes. The
// byte figure is the in-use leaf and branch space; it is an accounting value,
// not the file size. The walk is proportional to the number of pages.
func (s *Store) Stats(ctx context.Context) (*StoreStats, error) {
	if s == nil || s.bs == nil {
		return nil, ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := &StoreStats{Path: s.bs.Path(), Stores: map[string]StoreUsage{}}
	err := s.bs.View(func(tx *bolt.Tx) error {
		out.Bytes = tx.Size()
		info := tx.DB().Info()
		dbStats := tx.DB().Stats()
		out.FreeBytes = int64(dbStats.FreePageN) * int64(info.PageSize)
		return tx.ForEach(func(name []byte, b *bolt.Bucket) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			stats := b.Stats()
			usage := StoreUsage{
				Keys:  int64(stats.KeyN),
				Bytes: int64(stats.LeafInuse + stats.BranchInuse),
			}
			if err := b.ForEach(func(_, v []byte) error {
				if v == nil {
					usage.Buckets++
				}
				return nil
			}); err != nil {
				return err
			}
			out.Stores[string(name)] = usage
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// CheckQuota compares Stats with the installed quota and returns
// ErrQuotaExceeded on the first store over its limit.
func (s *Store) CheckQuota(ctx context.Context) error {
	if s == nil || s.bs == nil {
		return ErrClosed
	}
	s.quotaMu.RLock()
	quota := s.quota
	s.quotaMu.RUnlock()
	if len(quota.MaxBytes) == 0 {
		return nil
	}
	stats, err := s.Stats(ctx)
	if err != nil {
		return err
	}
	for store, max := range quota.MaxBytes {
		if max <= 0 {
			continue
		}
		usage := stats.Stores[store]
		if usage.Bytes > max {
			return fmt.Errorf("%w: %s uses %d bytes, limit %d", ErrQuotaExceeded, store, usage.Bytes, max)
		}
	}
	return nil
}
