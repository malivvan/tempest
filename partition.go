package tempest

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/malivvan/tempest/internal"
	"github.com/malivvan/tempest/store/ledger"
	"github.com/malivvan/tempest/store/system"
	bolt "go.etcd.io/bbolt"
)

// A partition is a key domain inside one database: its own random data key,
// its own per-store keys derived from it, and its own bucket subtree
// (partitions/<id>/…). Values written through a partition view cannot be read
// through the main store or another partition, and destroying the partition's
// data key makes every one of its values permanently unreadable while the bytes
// stay on disk — crypto-shredding.
//
// A partition view is a *Store like any other: Record(), Fstree(), Search() and
// the rest work unchanged, and every accessor can still take extra path
// segments. It shares the parent's bbolt handle and never closes it.

// Errors reported by the partition API.
var (
	// ErrPartitionNotFound reports a partition that was never created.
	ErrPartitionNotFound = system.ErrPartitionNotFound

	// ErrPartitionShredded reports a partition whose key was destroyed. Its data
	// is unreadable and it cannot be opened again.
	ErrPartitionShredded = system.ErrPartitionShredded

	// ErrPartitionExists reports Create on a partition id that is already taken.
	ErrPartitionExists = system.ErrPartitionExists

	// ErrInvalidPartition reports an unusable partition id.
	ErrInvalidPartition = system.ErrInvalidPartition

	// ErrPartitionRotationUnavailable reports Rotate on a build that cannot
	// re-key one partition's stores yet. Store.Rotate re-keys the whole
	// database, which remains the supported way to change a password or key.
	ErrPartitionRotationUnavailable = errors.New("tempest: partition rotation is not available")
)

// PartitionOptions configures Store.Partition.
type PartitionOptions struct {
	// Create registers the partition with a fresh data key when it does not
	// exist yet. Without it an unknown partition returns ErrPartitionNotFound.
	Create bool

	// Rotate replaces the partition's data key. It is not implemented yet: it
	// returns ErrPartitionRotationUnavailable, because rotating one partition
	// needs a pending-key record so a crash cannot leave half of its stores on
	// the previous key.
	Rotate bool
}

// PartitionInfo is the registry view of one partition.
type PartitionInfo struct {
	// ID is the partition name.
	ID string
	// KeyID identifies the data key without revealing it.
	KeyID string
	// Shredded reports a destroyed key: the partition's data is unreadable.
	Shredded bool
	// CreatedAt is when the partition was registered.
	CreatedAt time.Time
}

// Partition returns a store bound to the named partition's key domain and bucket
// subtree. The returned store shares the parent's database handle.
//
// A partition view is not closed by the parent: close it with its own Close,
// which flushes the partition's buffers and never closes the shared handle.
func (s *Store) Partition(id string, opts PartitionOptions) (*Store, error) {
	if s == nil {
		return nil, ErrClosed
	}
	if err := system.ValidatePartitionID(id); err != nil {
		return nil, err
	}

	s.mu.RLock()
	bdb, canaryKey, md, options := s.bs, s.canaryKey, s.md, s.opts
	s.mu.RUnlock()
	if bdb == nil {
		return nil, ErrClosed
	}
	if opts.Rotate {
		return nil, fmt.Errorf("%w: reopen the partition and call Store.Rotate instead", ErrPartitionRotationUnavailable)
	}

	rec, found, err := system.LoadPartition(bdb, canaryKey, id)
	if err != nil {
		return nil, err
	}
	if !found {
		if !opts.Create {
			return nil, fmt.Errorf("%w: %s", ErrPartitionNotFound, id)
		}
		rec, err = system.CreatePartition(bdb, canaryKey, id)
		if err != nil {
			return nil, err
		}
	}
	if rec.Shredded {
		return nil, fmt.Errorf("%w: %s", ErrPartitionShredded, id)
	}
	if rec.Pending() {
		// A staged key means an interrupted rotation; opening would silently pick
		// one of the two keys, so it fails closed instead.
		return nil, fmt.Errorf("%w: %s has an unfinished key rotation", ErrPartitionShredded, id)
	}

	keys, err := system.DeriveFromSeed(rec.DEK)
	if err != nil {
		return nil, err
	}
	defer keys.Wipe()

	view := &Store{
		bs:          bdb,
		quota:       s.quota,
		md:          md,
		opts:        options,
		canaryKey:   append([]byte(nil), canaryKey...),
		rootPrefix:  [][]byte{[]byte(internal.PARTITIONS), []byte(id)},
		partitionID: id,
	}
	// Partition writes are not traced: the trace log is sealed with the master
	// key and shared by the whole database, so a digest recorded there would
	// outlive a shred.
	noTrace := func(uint16) ledger.Sink { return nil }
	if err := view.openSubStores(context.Background(), bdb, md, keys, &view.opts, nil, noTrace); err != nil {
		wipeSecret(view.canaryKey)
		return nil, fmt.Errorf("tempest: open partition %q: %w", id, err)
	}
	return view, nil
}

// Partitions lists the partition registry, sorted by id. A shredded partition is
// reported with Shredded set, because its id remains taken.
func (s *Store) Partitions() ([]PartitionInfo, error) {
	if s == nil {
		return nil, ErrClosed
	}
	s.mu.RLock()
	bdb, canaryKey := s.bs, s.canaryKey
	s.mu.RUnlock()
	if bdb == nil {
		return nil, ErrClosed
	}

	recs, err := system.ListPartitions(bdb, canaryKey)
	if err != nil {
		return nil, err
	}
	out := make([]PartitionInfo, 0, len(recs))
	for _, rec := range recs {
		out = append(out, PartitionInfo{
			ID:        rec.ID,
			KeyID:     rec.KeyID,
			Shredded:  rec.Shredded,
			CreatedAt: time.Unix(0, rec.CreatedAt),
		})
	}
	return out, nil
}

// DropPartition removes a partition.
//
// With shred set it destroys the partition's data key: the values stay on disk
// but nothing can decrypt them again, and the registry keeps a tombstone so the
// id cannot be reused. Without shred it deletes the partition's bucket subtree
// and its registry entry, which physically removes the data — use it when the
// bytes must be gone, not merely unreadable.
//
// A live partition view the caller still holds keeps working from the key it
// already derived until it is closed; its writes are unreadable after the drop.
// Close the view first.
func (s *Store) DropPartition(ctx context.Context, id string, shred bool) error {
	if s == nil {
		return ErrClosed
	}
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidOptions)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := system.ValidatePartitionID(id); err != nil {
		return err
	}

	s.mu.RLock()
	bdb, canaryKey := s.bs, s.canaryKey
	s.mu.RUnlock()
	if bdb == nil {
		return ErrClosed
	}

	if shred {
		return system.ShredPartition(bdb, canaryKey, id)
	}

	err := bdb.Update(func(tx *bolt.Tx) error {
		root := tx.Bucket([]byte(internal.PARTITIONS))
		if root == nil {
			return nil
		}
		if root.Bucket([]byte(id)) == nil {
			return nil
		}
		return root.DeleteBucket([]byte(id))
	})
	if err != nil {
		return fmt.Errorf("tempest: drop partition %q: %w", id, err)
	}
	return system.RemovePartition(bdb, canaryKey, id)
}
