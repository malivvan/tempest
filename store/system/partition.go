package system

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	bolt "go.etcd.io/bbolt"
)

// The partition registry is what makes crypto-shredding possible: a partition
// owns a random data-encryption key (DEK) that is sealed with the store's canary
// key, and every key the partition's sub-stores use is derived from that DEK.
// Dropping the sealed DEK therefore makes the partition's values permanently
// unreadable while their bytes stay on disk.
const (
	// partitionsBucket is the sub-bucket of the system bucket that holds the
	// registry, one record per partition.
	partitionsBucket = "Partitions"

	// partitionRecordVersion is the persisted record revision. An unknown
	// revision is refused instead of reinterpreted, so the record layout can
	// change without a store-format bump.
	partitionRecordVersion = 1

	// maxPartitionIDLength bounds a partition id. The id is a bucket name in
	// the system registry and a path segment of the partition's data, so it is
	// kept short and free of separators that would change that path.
	maxPartitionIDLength = 128
)

// Errors reported by the partition registry.
var (
	// ErrPartitionNotFound reports a partition that was never created.
	ErrPartitionNotFound = errors.New("tempest: partition not found")

	// ErrPartitionShredded reports a partition whose key was destroyed. Its data
	// is unreadable and it cannot be reopened or written.
	ErrPartitionShredded = errors.New("tempest: partition was shredded")

	// ErrPartitionExists reports Create on a partition that already exists.
	ErrPartitionExists = errors.New("tempest: partition already exists")

	// ErrInvalidPartition reports an unusable partition id.
	ErrInvalidPartition = errors.New("tempest: invalid partition id")
)

// PartitionRecord is one persisted registry entry.
type PartitionRecord struct {
	// ID is the logical partition name.
	ID string `json:"id"`
	// Version is the record revision.
	Version int `json:"version"`
	// KeyID identifies the data key without revealing it. It is a digest of the
	// DEK, recorded so a rotated key can be told apart from the previous one in
	// a backup or an audit without handling key material.
	KeyID string `json:"key_id"`
	// Shredded marks a tombstone: the key was destroyed and the data is
	// unreadable. The record stays so the id cannot be reused silently.
	Shredded bool `json:"shredded,omitempty"`
	// CreatedAt is the creation instant in Unix nanoseconds.
	CreatedAt int64 `json:"created_at,omitempty"`
	// DEK is the data-encryption key. It is present only on a live record and
	// only inside the sealed registry value, never in plaintext on disk.
	DEK []byte `json:"dek,omitempty"`
	// NextDEK and NextKeyID carry a staged rotation key. They are set while a
	// partition is being re-keyed and promoted to DEK/KeyID by
	// CommitPartitionKey, so a crash mid-rotation is finished at the next open
	// instead of leaving the registry and the data on different keys.
	NextDEK   []byte `json:"next_dek,omitempty"`
	NextKeyID string `json:"next_key_id,omitempty"`
	// RotateStep is how many of the partition's sub-stores the staged key has
	// already been written to, in the rotation order. It is what makes an
	// interrupted rotation resumable: the stores before the step are on the new
	// key, the rest are still on the old one, and no detection is needed.
	RotateStep int `json:"rotate_step,omitempty"`
}

// Pending reports a staged rotation key that has not been committed.
func (r PartitionRecord) Pending() bool { return len(r.NextDEK) > 0 }

// ValidatePartitionID checks that id can name a partition.
func ValidatePartitionID(id string) error {
	if id == "" {
		return fmt.Errorf("%w: empty", ErrInvalidPartition)
	}
	if len(id) > maxPartitionIDLength {
		return fmt.Errorf("%w: longer than %d bytes", ErrInvalidPartition, maxPartitionIDLength)
	}
	for i := 0; i < len(id); i++ {
		switch c := id[i]; {
		case c == 0:
			return fmt.Errorf("%w: contains a NUL byte", ErrInvalidPartition)
		case c == '/':
			return fmt.Errorf("%w: contains a path separator", ErrInvalidPartition)
		}
	}
	return nil
}

// partitionKeyID returns the recorded identifier for a DEK.
func partitionKeyID(dek []byte) string {
	sum := sha256.Sum256(dek)
	return hex.EncodeToString(sum[:16])
}

// newPartitionKey returns a fresh random data-encryption key.
func newPartitionKey() ([]byte, error) {
	dek := make([]byte, KeySize)
	if _, err := rand.Read(dek); err != nil {
		return nil, fmt.Errorf("tempest: generate partition key: %w", err)
	}
	return dek, nil
}

// CreatePartition registers a new partition with a fresh data key. It fails with
// ErrPartitionExists when the id is taken, including by a tombstones record: a
// shredded partition id may not be reused, because the old bytes are still on
// disk under it.
func CreatePartition(bdb *bolt.DB, canaryKey []byte, id string) (PartitionRecord, error) {
	if err := ValidatePartitionID(id); err != nil {
		return PartitionRecord{}, err
	}
	dek, err := newPartitionKey()
	if err != nil {
		return PartitionRecord{}, err
	}
	defer wipe(dek)

	rec := PartitionRecord{
		ID:        id,
		Version:   partitionRecordVersion,
		KeyID:     partitionKeyID(dek),
		CreatedAt: time.Now().UnixNano(),
		DEK:       append([]byte(nil), dek...),
	}
	err = bdb.Update(func(tx *bolt.Tx) error {
		b, err := partitionsBucketFor(tx, true)
		if err != nil || b == nil {
			return err
		}
		if raw := b.Get([]byte(id)); raw != nil {
			existing, derr := decodePartitionRecord(canaryKey, id, raw)
			if derr != nil {
				return derr
			}
			if existing.Shredded {
				return fmt.Errorf("%w: %s was shredded", ErrPartitionExists, id)
			}
			return fmt.Errorf("%w: %s", ErrPartitionExists, id)
		}
		return putPartitionRecord(b, canaryKey, rec)
	})
	if err != nil {
		return PartitionRecord{}, err
	}
	return rec, nil
}

// LoadPartition reads one registry entry. found is false when the partition was
// never created.
func LoadPartition(bdb *bolt.DB, canaryKey []byte, id string) (PartitionRecord, bool, error) {
	if err := ValidatePartitionID(id); err != nil {
		return PartitionRecord{}, false, err
	}
	var (
		rec   PartitionRecord
		found bool
	)
	err := bdb.View(func(tx *bolt.Tx) error {
		b, err := partitionsBucketFor(tx, false)
		if err != nil || b == nil {
			return err
		}
		raw := b.Get([]byte(id))
		if raw == nil {
			return nil
		}
		decoded, err := decodePartitionRecord(canaryKey, id, raw)
		if err != nil {
			return err
		}
		rec, found = decoded, true
		return nil
	})
	if err != nil {
		return PartitionRecord{}, false, err
	}
	return rec, found, nil
}

// ListPartitions returns every registry entry, sorted by id.
func ListPartitions(bdb *bolt.DB, canaryKey []byte) ([]PartitionRecord, error) {
	var out []PartitionRecord
	err := bdb.View(func(tx *bolt.Tx) error {
		b, err := partitionsBucketFor(tx, false)
		if err != nil || b == nil {
			return err
		}
		return b.ForEach(func(k, v []byte) error {
			if v == nil {
				return nil
			}
			rec, err := decodePartitionRecord(canaryKey, string(k), v)
			if err != nil {
				return err
			}
			out = append(out, rec)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ShredPartition destroys a partition's key. The record becomes a tombstone that
// keeps the id and the key id but no key material, so every value written under
// the partition is permanently unreadable while its bytes remain.
func ShredPartition(bdb *bolt.DB, canaryKey []byte, id string) error {
	if err := ValidatePartitionID(id); err != nil {
		return err
	}
	return bdb.Update(func(tx *bolt.Tx) error {
		b, err := partitionsBucketFor(tx, false)
		if err != nil || b == nil {
			return fmt.Errorf("%w: %s", ErrPartitionNotFound, id)
		}
		raw := b.Get([]byte(id))
		if raw == nil {
			return fmt.Errorf("%w: %s", ErrPartitionNotFound, id)
		}
		rec, err := decodePartitionRecord(canaryKey, id, raw)
		if err != nil {
			return err
		}
		if rec.Shredded {
			return nil
		}
		wiped := PartitionRecord{
			ID:        rec.ID,
			Version:   partitionRecordVersion,
			KeyID:     rec.KeyID,
			Shredded:  true,
			CreatedAt: rec.CreatedAt,
		}
		return putPartitionRecord(b, canaryKey, wiped)
	})
}

// RemovePartition deletes a registry entry entirely. It is what a verified
// physical delete uses once the partition's data is gone; ShredPartition is the
// crypto-shredding path and keeps the tombstone.
func RemovePartition(bdb *bolt.DB, canaryKey []byte, id string) error {
	if err := ValidatePartitionID(id); err != nil {
		return err
	}
	return bdb.Update(func(tx *bolt.Tx) error {
		b, err := partitionsBucketFor(tx, false)
		if err != nil || b == nil {
			return nil
		}
		return b.Delete([]byte(id))
	})
}

// RotatePartitionKey replaces a live partition's data key. It is a two-phase
// operation so a crash cannot leave the registry and the data on different keys:
// the record carries the next key and key id until the caller commits with
// CommitPartitionKey, and a live record with a pending key is finished by
// PendingPartitionKey at open time.
func StagePartitionKey(bdb *bolt.DB, canaryKey []byte, id string) (PartitionRecord, error) {
	if err := ValidatePartitionID(id); err != nil {
		return PartitionRecord{}, err
	}
	dek, err := newPartitionKey()
	if err != nil {
		return PartitionRecord{}, err
	}
	defer wipe(dek)

	var staged PartitionRecord
	err = bdb.Update(func(tx *bolt.Tx) error {
		b, err := partitionsBucketFor(tx, false)
		if err != nil || b == nil {
			return fmt.Errorf("%w: %s", ErrPartitionNotFound, id)
		}
		raw := b.Get([]byte(id))
		if raw == nil {
			return fmt.Errorf("%w: %s", ErrPartitionNotFound, id)
		}
		rec, err := decodePartitionRecord(canaryKey, id, raw)
		if err != nil {
			return err
		}
		if rec.Shredded {
			return fmt.Errorf("%w: %s", ErrPartitionShredded, id)
		}
		rec.NextDEK = append([]byte(nil), dek...)
		rec.NextKeyID = partitionKeyID(dek)
		rec.RotateStep = 0
		staged = rec
		return putPartitionRecord(b, canaryKey, rec)
	})
	if err != nil {
		return PartitionRecord{}, err
	}
	return staged, nil
}

// SetPartitionRotateStep records how many sub-stores the staged key has already
// been written to. It is called after each store is re-keyed, so a crash resumes
// at the next one instead of re-keying a store twice or skipping one.
func SetPartitionRotateStep(bdb *bolt.DB, canaryKey []byte, id string, step int) error {
	if err := ValidatePartitionID(id); err != nil {
		return err
	}
	if step < 0 {
		return fmt.Errorf("%w: negative rotation step", ErrInvalidPartition)
	}
	return bdb.Update(func(tx *bolt.Tx) error {
		b, err := partitionsBucketFor(tx, false)
		if err != nil || b == nil {
			return fmt.Errorf("%w: %s", ErrPartitionNotFound, id)
		}
		raw := b.Get([]byte(id))
		if raw == nil {
			return fmt.Errorf("%w: %s", ErrPartitionNotFound, id)
		}
		rec, err := decodePartitionRecord(canaryKey, id, raw)
		if err != nil {
			return err
		}
		if rec.Shredded {
			return fmt.Errorf("%w: %s", ErrPartitionShredded, id)
		}
		if !rec.Pending() {
			return fmt.Errorf("%w: %s has no staged key", ErrPartitionNotFound, id)
		}
		rec.RotateStep = step
		return putPartitionRecord(b, canaryKey, rec)
	})
}

// CommitPartitionKey promotes a staged key to the live one.
func CommitPartitionKey(bdb *bolt.DB, canaryKey []byte, id string) error {
	if err := ValidatePartitionID(id); err != nil {
		return err
	}
	return bdb.Update(func(tx *bolt.Tx) error {
		b, err := partitionsBucketFor(tx, false)
		if err != nil || b == nil {
			return fmt.Errorf("%w: %s", ErrPartitionNotFound, id)
		}
		raw := b.Get([]byte(id))
		if raw == nil {
			return fmt.Errorf("%w: %s", ErrPartitionNotFound, id)
		}
		rec, err := decodePartitionRecord(canaryKey, id, raw)
		if err != nil {
			return err
		}
		if len(rec.NextDEK) == 0 {
			return nil
		}
		rec.DEK = rec.NextDEK
		rec.KeyID = rec.NextKeyID
		rec.NextDEK = nil
		rec.NextKeyID = ""
		rec.RotateStep = 0
		return putPartitionRecord(b, canaryKey, rec)
	})
}

// putPartitionRecord seals and writes one record.
func putPartitionRecord(b *bolt.Bucket, canaryKey []byte, rec PartitionRecord) error {
	if err := ValidatePartitionID(rec.ID); err != nil {
		return err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("tempest: encode partition record: %w", err)
	}
	keychain, err := canaryKeychain(canaryKey)
	if err != nil {
		return err
	}
	sealed, err := keychain.Seal(raw)
	if err != nil {
		return fmt.Errorf("tempest: seal partition record: %w", err)
	}
	return b.Put([]byte(rec.ID), sealed)
}

// decodePartitionRecord opens and validates one record.
func decodePartitionRecord(canaryKey []byte, id string, raw []byte) (PartitionRecord, error) {
	keychain, err := canaryKeychain(canaryKey)
	if err != nil {
		return PartitionRecord{}, err
	}
	plain, err := keychain.Open(raw)
	if err != nil {
		return PartitionRecord{}, fmt.Errorf("tempest: open partition record %q: %w", id, err)
	}
	var rec PartitionRecord
	if err := json.Unmarshal(plain, &rec); err != nil {
		return PartitionRecord{}, fmt.Errorf("tempest: decode partition record %q: %w", id, err)
	}
	if rec.Version != partitionRecordVersion {
		return PartitionRecord{}, fmt.Errorf("%w: partition %q has record version %d, this build reads %d",
			ErrCorruptStore, id, rec.Version, partitionRecordVersion)
	}
	if rec.ID != id {
		return PartitionRecord{}, fmt.Errorf("%w: partition record %q names %q", ErrCorruptStore, id, rec.ID)
	}
	if !rec.Shredded && len(rec.DEK) != KeySize {
		return PartitionRecord{}, fmt.Errorf("%w: partition %q has no usable key", ErrCorruptStore, id)
	}
	return rec, nil
}

// partitionsBucketFor returns the registry bucket, creating it when asked.
func partitionsBucketFor(tx *bolt.Tx, create bool) (*bolt.Bucket, error) {
	sys := tx.Bucket(metadataBucket)
	if sys == nil {
		if !create {
			return nil, nil
		}
		var err error
		sys, err = tx.CreateBucketIfNotExists(metadataBucket)
		if err != nil {
			return nil, err
		}
	}
	if !create {
		return sys.Bucket([]byte(partitionsBucket)), nil
	}
	return sys.CreateBucketIfNotExists([]byte(partitionsBucket))
}
