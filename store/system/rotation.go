package system

import (
	"crypto/ed25519"
	"encoding/binary"
	"fmt"

	"github.com/malivvan/tempest/internal/crypto"
	bolt "go.etcd.io/bbolt"
)

// rotationRecordKey is the system-bucket key that holds a pending root
// rotation. It lives next to the Metadata record, so the store header stays one
// bucket.
const rotationRecordKey = "Rotation"

// rotationHeaderSize is the sealed-header fixed part: metadata length, then the
// two key blocks (previous and next).
const rotationKeysSize = 10*KeySize + 7*ed25519.PrivateKeySize

// Rotation is a prepared rekey: the Metadata the store switches to, the keys
// that metadata derives, and the keys it replaces. It is sealed with the canary
// key of whichever metadata is current, so the password that opens the store
// today can finish the rotation, and the password that opens it after the
// switch can finish it too.
type Rotation struct {
	// Metadata is the header written when the rotation completes.
	Metadata Metadata
	// Keys are the keys derived from the new password.
	Keys *Keys
	// Previous are the keys the store currently uses. They are kept so a
	// rotation interrupted after the header switch can still open sub-stores
	// that have not been re-keyed yet.
	Previous *Keys
}

// EncodeRotation seals r twice, once under each canary key, so the password in
// force before the header switch and the one in force after it can both finish
// an interrupted rotation.
func EncodeRotation(r Rotation, nextCanary, currentCanary []byte) ([]byte, error) {
	if r.Keys == nil || r.Previous == nil {
		return nil, fmt.Errorf("%w: rotation keys are required", ErrInvalidOptions)
	}
	md := r.Metadata.Encode()
	plain := make([]byte, 4+len(md)+2*rotationKeysSize)
	binary.BigEndian.PutUint32(plain, uint32(len(md)))
	copy(plain[4:], md)
	encodeKeys(plain[4+len(md):], r.Previous)
	encodeKeys(plain[4+len(md)+rotationKeysSize:], r.Keys)

	next, err := sealWithCanary(nextCanary, plain)
	if err != nil {
		return nil, err
	}
	current, err := sealWithCanary(currentCanary, plain)
	if err != nil {
		return nil, err
	}
	raw := make([]byte, 4+len(next)+len(current))
	binary.BigEndian.PutUint32(raw, uint32(len(next)))
	copy(raw[4:], next)
	copy(raw[4+len(next):], current)
	return raw, nil
}

// DecodeRotation opens a record produced by EncodeRotation with canaryKey,
// whichever of the two copies that key seals.
func DecodeRotation(raw, canaryKey []byte) (Rotation, error) {
	if len(raw) < 4 {
		return Rotation{}, fmt.Errorf("%w: truncated rotation record", ErrCorruptStore)
	}
	body := raw[4:]
	firstLen := int(binary.BigEndian.Uint32(raw))
	if firstLen <= 0 || firstLen > len(body) {
		return Rotation{}, fmt.Errorf("%w: malformed rotation record", ErrCorruptStore)
	}
	var plain []byte
	for _, sealed := range [][]byte{body[:firstLen], body[firstLen:]} {
		if len(sealed) == 0 {
			continue
		}
		opened, err := openWithCanary(canaryKey, sealed)
		if err == nil {
			plain = opened
			break
		}
	}
	if plain == nil {
		return Rotation{}, fmt.Errorf("%w: open rotation record", ErrInvalidPassword)
	}
	if len(plain) < 4 {
		return Rotation{}, fmt.Errorf("%w: truncated rotation record", ErrCorruptStore)
	}
	mdLen := int(binary.BigEndian.Uint32(plain))
	if mdLen <= 0 || 4+mdLen+2*rotationKeysSize != len(plain) {
		return Rotation{}, fmt.Errorf("%w: malformed rotation record", ErrCorruptStore)
	}
	md, err := DecodeMetadata(plain[4 : 4+mdLen])
	if err != nil {
		return Rotation{}, err
	}
	return Rotation{
		Metadata: md,
		Previous: decodeKeys(plain[4+mdLen : 4+mdLen+rotationKeysSize]),
		Keys:     decodeKeys(plain[4+mdLen+rotationKeysSize:]),
	}, nil
}

// sealWithCanary seals plain with one canary key.
func sealWithCanary(canaryKey, plain []byte) ([]byte, error) {
	keychain, err := crypto.NewKeychain([][]byte{canaryKey})
	if err != nil {
		return nil, fmt.Errorf("tempest: initialize rotation key: %w", err)
	}
	sealed, err := keychain.Seal(plain)
	if err != nil {
		return nil, fmt.Errorf("tempest: seal rotation record: %w", err)
	}
	return sealed, nil
}

// openWithCanary opens a value sealed by sealWithCanary.
func openWithCanary(canaryKey, sealed []byte) ([]byte, error) {
	keychain, err := crypto.NewKeychain([][]byte{canaryKey})
	if err != nil {
		return nil, fmt.Errorf("tempest: initialize rotation key: %w", err)
	}
	plain, err := keychain.Open(sealed)
	if err != nil {
		return nil, fmt.Errorf("%w: open rotation record: %w", ErrInvalidPassword, err)
	}
	return plain, nil
}

// encodeKeys writes k into buf in a fixed order. Every slot advances by its full
// width even when the key is empty, so a nil key leaves a hole instead of
// shifting the keys that follow it.
func encodeKeys(buf []byte, k *Keys) {
	off := 0
	for _, b := range [][]byte{k.Canary, k.Record, k.FSTree, k.Series, k.Vector, k.Search, k.Graphs, k.Object, k.Events, k.Queues} {
		copy(buf[off:off+KeySize], b)
		off += KeySize
	}
	for _, key := range []ed25519.PrivateKey{k.TraceRecord, k.TraceFSTree, k.TraceSeries, k.TraceVector, k.TraceGraphs, k.TraceObject, k.TraceSearch} {
		off += copy(buf[off:], key)
	}
}

// decodeKeys reads a block written by encodeKeys. Truncated material yields
// empty keys, which fail the canary check of every store instead of opening one.
func decodeKeys(buf []byte) *Keys {
	k := &Keys{}
	if len(buf) != rotationKeysSize {
		return k
	}
	off := 0
	for _, dst := range []*[]byte{&k.Canary, &k.Record, &k.FSTree, &k.Series, &k.Vector, &k.Search, &k.Graphs, &k.Object, &k.Events, &k.Queues} {
		*dst = append([]byte(nil), buf[off:off+KeySize]...)
		off += KeySize
	}
	for _, dst := range []*ed25519.PrivateKey{&k.TraceRecord, &k.TraceFSTree, &k.TraceSeries, &k.TraceVector, &k.TraceGraphs, &k.TraceObject, &k.TraceSearch} {
		*dst = append(ed25519.PrivateKey(nil), buf[off:off+ed25519.PrivateKeySize]...)
		off += ed25519.PrivateKeySize
	}
	return k
}

// PreviousKey returns the key the named store used before the rotation, or nil
// for an unknown name. The names match the root package's store names.
func (r Rotation) PreviousKey(store string) []byte {
	if r.Previous == nil {
		return nil
	}
	switch store {
	case "canary":
		return r.Previous.Canary
	case "record":
		return r.Previous.Record
	case "fstree":
		return r.Previous.FSTree
	case "series":
		return r.Previous.Series
	case "vector":
		return r.Previous.Vector
	case "search":
		return r.Previous.Search
	case "graphs":
		return r.Previous.Graphs
	case "object":
		return r.Previous.Object
	case "events":
		return r.Previous.Events
	case "queues":
		return r.Previous.Queues
	}
	return nil
}

// ReadRotation returns the pending rotation record, if any.
func ReadRotation(bdb *bolt.DB) ([]byte, bool, error) {
	if bdb == nil {
		return nil, false, fmt.Errorf("%w: database is required", ErrInvalidOptions)
	}
	var raw []byte
	err := bdb.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(metadataBucket)
		if b == nil {
			return nil
		}
		if value := b.Get([]byte(rotationRecordKey)); value != nil {
			raw = append([]byte(nil), value...)
		}
		return nil
	})
	if err != nil {
		return nil, false, fmt.Errorf("tempest: read rotation record: %w", err)
	}
	return raw, raw != nil, nil
}

// WriteRotation stores a pending rotation record in one transaction.
func WriteRotation(bdb *bolt.DB, raw []byte) error {
	if len(raw) == 0 {
		return fmt.Errorf("%w: empty rotation record", ErrInvalidOptions)
	}
	if err := bdb.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(metadataBucket)
		if err != nil {
			return err
		}
		return b.Put([]byte(rotationRecordKey), raw)
	}); err != nil {
		return fmt.Errorf("tempest: write rotation record: %w", err)
	}
	return nil
}

// CommitRotation writes md and drops the pending rotation in the same
// transaction, so the header switch and the marker removal cannot be observed
// apart.
func CommitRotation(bdb *bolt.DB, md Metadata) error {
	if err := ValidateMetadata(md); err != nil {
		return err
	}
	raw := md.Encode()
	if err := bdb.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(metadataBucket)
		if err != nil {
			return err
		}
		if err := b.Put(metadataRecordKey, raw); err != nil {
			return err
		}
		return b.Delete([]byte(rotationRecordKey))
	}); err != nil {
		return fmt.Errorf("tempest: commit rotation: %w", err)
	}
	return nil
}
