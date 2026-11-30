package system

import (
	"fmt"

	bolt "go.etcd.io/bbolt"

	binco "github.com/malivvan/tempest/internal/binco"
)

// A password change derives a new store seed, which changes every per-store
// key. The rewrite cannot be atomic across the sub-stores, so Rotate first
// writes a pending record: the new header (public) and the old/new seeds sealed
// under the opposite canary keys. Reopening with either password can finish the
// rewrite; the header is committed last.
const pendingRotationKey = "pending_rotation"

// PendingRotation is the persisted rotation checkpoint.
// binco:
type PendingRotation struct {
	// Header is the new header to commit once every store is re-keyed.
	Header Header `json:"header"`

	// OldSeedSeal is the old seed sealed with the new seed's canary key, so the
	// new password can finish the rotation.
	OldSeedSeal []byte `json:"old_seed_seal"`

	// NewSeedSeal is the new seed sealed with the old seed's canary key, so the
	// old password can finish the rotation.
	NewSeedSeal []byte `json:"new_seed_seal"`
}

// WritePendingRotation persists p and seals both seeds. The header it carries
// must already be validated.
func WritePendingRotation(bdb *bolt.DB, p PendingRotation, oldSeed, newSeed []byte) error {
	if err := p.Header.Validate(); err != nil {
		return err
	}
	oldSeal, err := SealWithSeed(newSeed, oldSeed)
	if err != nil {
		return fmt.Errorf("tempest: seal old seed: %w", err)
	}
	newSeal, err := SealWithSeed(oldSeed, newSeed)
	if err != nil {
		return fmt.Errorf("tempest: seal new seed: %w", err)
	}
	p.OldSeedSeal = oldSeal
	p.NewSeedSeal = newSeal
	raw, err := binco.Encode(PendingRotationByteCodec, p)
	if err != nil {
		return fmt.Errorf("tempest: encode pending rotation: %w", err)
	}
	return bdb.Update(func(tx *bolt.Tx) error {
		b, err := headerBucket(tx, true)
		if err != nil {
			return err
		}
		return b.Put([]byte(pendingRotationKey), raw)
	})
}

// ReadPendingRotation reads the pending checkpoint. found is false when no
// rotation is pending.
func ReadPendingRotation(bdb *bolt.DB) (PendingRotation, bool, error) {
	var raw []byte
	err := bdb.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(metadataBucket)
		if b == nil {
			return nil
		}
		raw = append(raw, b.Get([]byte(pendingRotationKey))...)
		return nil
	})
	if err != nil {
		return PendingRotation{}, false, err
	}
	if raw == nil {
		return PendingRotation{}, false, nil
	}
	var p PendingRotation
	if err := binco.DecodeInto(PendingRotationByteCodec, raw, &p); err != nil {
		return PendingRotation{}, false, fmt.Errorf("%w: decode pending rotation: %v", ErrCorruptStore, err)
	}
	if err := p.Header.Validate(); err != nil {
		return PendingRotation{}, false, fmt.Errorf("%w: pending rotation: %v", ErrCorruptStore, err)
	}
	if len(p.OldSeedSeal) == 0 || len(p.NewSeedSeal) == 0 {
		return PendingRotation{}, false, fmt.Errorf("%w: pending rotation has no sealed seed", ErrCorruptStore)
	}
	return p, true, nil
}

// DeletePendingRotation removes the checkpoint. It is a no-op when none exists.
func DeletePendingRotation(bdb *bolt.DB) error {
	return bdb.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(metadataBucket)
		if b == nil {
			return nil
		}
		return b.Delete([]byte(pendingRotationKey))
	})
}
