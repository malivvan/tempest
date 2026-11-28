package ledger

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"

	bolt "go.etcd.io/bbolt"
)

// ReSign rewrites every event's signature with the supplied private keys, one
// per store. The signed bytes are untouched, so the event count, every chain
// link and the tip stay exactly as they were: only the signature that proves
// who wrote the event changes. It is how a key rotation keeps an existing log
// verifiable under the new keys.
//
// The rewrite is one transaction: a crash leaves either every event re-signed or
// none. A log that is absent is not an error, and an event whose store has no
// key fails the whole re-sign instead of being left behind.
func ReSign(b *bolt.DB, keys map[string]ed25519.PrivateKey) error {
	if b == nil {
		return fmt.Errorf("trace: resign: database is required")
	}
	if len(keys) == 0 {
		return fmt.Errorf("trace: resign: no signing keys")
	}
	return b.Update(func(tx *bolt.Tx) error {
		root := tx.Bucket([]byte(traceBucket))
		if root == nil {
			return nil
		}
		events := root.Bucket([]byte(eventsBucket))
		if events == nil {
			return nil
		}

		// Collect before writing: rewriting values while the cursor walks the
		// same bucket would move it.
		type pending struct {
			key     []byte
			encoded []byte
			store   string
		}
		var work []pending
		if err := events.ForEach(func(k, v []byte) error {
			if len(v) < ed25519.SignatureSize {
				return fmt.Errorf("trace: event %x: truncated record", k)
			}
			encoded := v[:len(v)-ed25519.SignatureSize]
			var ev Event
			if err := json.Unmarshal(encoded, &ev); err != nil {
				return fmt.Errorf("trace: decode event for resign: %w", err)
			}
			work = append(work, pending{
				key:     append([]byte(nil), k...),
				encoded: append([]byte(nil), encoded...),
				store:   ev.Store,
			})
			return nil
		}); err != nil {
			return err
		}

		for _, item := range work {
			key, ok := keys[item.store]
			if !ok {
				return fmt.Errorf("trace: no key for store %q", item.store)
			}
			sig := ed25519.Sign(key, item.encoded)
			if err := events.Put(item.key, append(item.encoded, sig...)); err != nil {
				return err
			}
		}
		return nil
	})
}
