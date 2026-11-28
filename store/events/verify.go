package events

import (
	"context"
	"fmt"

	"github.com/malivvan/tempest/internal/crypto"
	bolt "go.etcd.io/bbolt"
)

// VerifyAll re-reads every frame of every stream and fails with the first frame
// that does not decrypt or does not match its checksum.
func (s *Store) VerifyAll(ctx context.Context) error {
	if s == nil || s.db == nil {
		return ErrClosed
	}
	if ctx == nil {
		return ErrNilContext
	}
	return s.view(ctx, func(tx *bolt.Tx) error {
		root := s.rootBucket(tx)
		if root == nil {
			return nil
		}
		return root.ForEach(func(name []byte, v []byte) error {
			if v != nil {
				return nil
			}
			b := root.Bucket(name)
			if err := s.checkMeta(b, true); err != nil {
				return fmt.Errorf("events: verify %q: %w", name, err)
			}
			c := b.Cursor()
			for k, value := c.First(); k != nil; k, value = c.Next() {
				if !isEntryKey(k) || value == nil {
					continue
				}
				if _, err := s.decodeEntry(b2u(k), value); err != nil {
					return fmt.Errorf("events: verify %q: %w", name, err)
				}
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			return nil
		})
	})
}

// RotateAll re-encrypts every frame and the canary under newKey, then adopts the
// key. It refuses on a store bound to a caller-owned transaction, and on a
// plaintext store there is nothing to rotate.
func (s *Store) RotateAll(ctx context.Context, newKey []byte) error {
	if s == nil || s.db == nil {
		return ErrClosed
	}
	if ctx == nil {
		return ErrNilContext
	}
	if s.tx != nil {
		return ErrInTransaction
	}
	if !s.enc.encrypted() {
		return fmt.Errorf("%w: event store is not encrypted", ErrInvalidConfig)
	}
	keychain, err := crypto.NewKeychain([][]byte{newKey})
	if err != nil {
		return err
	}
	next := &encState{kc: keychain, comp: s.enc.comp}

	if err := s.update(ctx, func(tx *bolt.Tx) error {
		root := s.rootBucket(tx)
		if root == nil {
			return nil
		}
		return root.ForEach(func(name []byte, v []byte) error {
			if v != nil {
				return nil
			}
			b := root.Bucket(name)
			rewrite := func(key, value []byte) error {
				plain, err := s.open(value)
				if err != nil {
					return fmt.Errorf("events: rotate %q: %w", name, err)
				}
				sealed, err := next.seal(plain)
				if err != nil {
					return err
				}
				return b.Put(key, sealed)
			}
			// Collect first: rewriting values while the cursor walks the bucket
			// would move it.
			var keys [][]byte
			c := b.Cursor()
			for k, value := c.First(); k != nil; k, value = c.Next() {
				if value == nil || !isEntryKey(k) {
					continue
				}
				keys = append(keys, append([]byte(nil), k...))
			}
			for _, k := range keys {
				if err := rewrite(k, b.Get(k)); err != nil {
					return err
				}
			}
			if canary := b.Get([]byte(canaryKey)); canary != nil {
				return rewrite([]byte(canaryKey), canary)
			}
			return nil
		})
	}); err != nil {
		return err
	}
	s.enc = next
	return nil
}

// b2u decodes a bucket key as a sequence number.
func b2u(k []byte) uint64 {
	var seq uint64
	for i := 0; i < len(k) && i < 8; i++ {
		seq = seq<<8 | uint64(k[i])
	}
	return seq
}
