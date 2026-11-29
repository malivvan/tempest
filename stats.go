package tempest

import (
	"context"
	"errors"
	"fmt"
	"sort"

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
// size; Stores covers every top-level bucket, including the ledger log.
type StoreStats struct {
	Path      string
	Bytes     int64
	FreeBytes int64
	Stores    map[string]StoreUsage
}

// Quota caps the measured bytes of named stores. An absent or non-positive
// entry is unlimited.
type Quota struct {
	// MaxBytes maps a store's root bucket name (record, fstree, series, vector,
	// search, graphs, object, ledger) to its byte limit.
	MaxBytes map[string]int64

	// Enforce checks the quota before every root write transaction commits, so
	// the transaction that crosses a limit rolls back with ErrQuotaExceeded
	// instead of growing the store. It is off by default: with it unset the
	// quota is only reported by CheckQuota, which keeps today's behaviour.
	Enforce bool
}

// quotaSnapshot returns the installed quota.
func (s *Store) quotaSnapshot() Quota {
	if s == nil {
		return Quota{}
	}
	s.quotaMu.RLock()
	quota := s.quota
	s.quotaMu.RUnlock()
	return quota
}

// quotaStores returns the limited store names in a stable order, so the error
// names the same store on every run.
func (q Quota) quotaStores() []string {
	names := make([]string, 0, len(q.MaxBytes))
	for name := range q.MaxBytes {
		if q.MaxBytes[name] > 0 {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// bucketUsage measures one root bucket: its in-use leaf and branch space and
// the number of nested buckets.
func bucketUsage(b *bolt.Bucket) (StoreUsage, error) {
	var usage StoreUsage
	if b == nil {
		return usage, nil
	}
	stats := b.Stats()
	usage.Keys = int64(stats.KeyN)
	usage.Bytes = int64(stats.LeafInuse + stats.BranchInuse)
	if err := b.ForEach(func(_, v []byte) error {
		if v == nil {
			usage.Buckets++
		}
		return nil
	}); err != nil {
		return usage, err
	}
	return usage, nil
}

// checkQuotaTx enforces an enforcing quota inside tx, before the commit that
// would publish the write. A store over its limit rolls the transaction back.
func (s *Store) checkQuotaTx(ctx context.Context, tx *bolt.Tx) error {
	quota := s.quotaSnapshot()
	if !quota.Enforce || len(quota.MaxBytes) == 0 {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	for _, store := range quota.quotaStores() {
		max := quota.MaxBytes[store]
		usage, err := bucketUsage(tx.Bucket([]byte(store)))
		if err != nil {
			return err
		}
		if usage.Bytes > max {
			return fmt.Errorf("%w: %s uses %d bytes, limit %d", ErrQuotaExceeded, store, usage.Bytes, max)
		}
	}
	return nil
}

// SetQuota installs a quota. With Quota.Enforce set it is checked before every
// root write transaction commits, so a transaction that crosses a limit rolls
// back with ErrQuotaExceeded; without it the quota is only reported by
// CheckQuota.
func (s *Store) SetQuota(quota Quota) {
	if s == nil {
		return
	}
	s.quotaMu.Lock()
	s.quota = quota
	s.quotaMu.Unlock()
}

// Stats walks the live bucket tree and reports per-store keys and bytes. Keys
// counts every key in the store's bucket tree (nested buckets included) and
// Buckets counts the nested buckets; the byte figure is the in-use leaf and
// branch space, so it is an accounting value, not the file size. The walk is
// proportional to the number of pages.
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
			usage, err := bucketUsage(b)
			if err != nil {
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
	quota := s.quotaSnapshot()
	if len(quota.MaxBytes) == 0 {
		return nil
	}
	stats, err := s.Stats(ctx)
	if err != nil {
		return err
	}
	for _, store := range quota.quotaStores() {
		max := quota.MaxBytes[store]
		usage := stats.Stores[store]
		if usage.Bytes > max {
			return fmt.Errorf("%w: %s uses %d bytes, limit %d", ErrQuotaExceeded, store, usage.Bytes, max)
		}
	}
	return nil
}
