package tempest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"

	"github.com/malivvan/tempest/store/ledger"
	"github.com/malivvan/tempest/store/system"
)

// ErrRotateInTransaction reports Rotate called while a cross-store transaction
// is in flight, including from inside one. Rotation rewrites every sub-store, so
// it cannot interleave with an open transaction.
var ErrRotateInTransaction = errors.New("tempest: rotate cannot run while a transaction is open")

// ErrRotationIncomplete reports a rotation that stopped part way. The store is
// left with a pending rotation record: reopen it with the new password to finish
// the rotation, which runs automatically.
var ErrRotationIncomplete = errors.New("tempest: rotation incomplete")

// RotateOptions supplies the passwords for Store.Rotate.
type RotateOptions struct {
	// CurrentPassword is the password the store is open with. It proves the
	// caller may re-key the data, and it is what lets an interrupted rotation be
	// finished by either password afterwards.
	CurrentPassword string

	// NewPassword is the password the store is reopened with once the rotation
	// completes. It may equal CurrentPassword, in which case the salt is
	// regenerated and every value is re-sealed under the new keys.
	NewPassword string

	// Verify runs VerifyAll on every encrypted store before any value is
	// rewritten, so a store that no longer decrypts is reported instead of
	// being re-encrypted on top of the damage.
	Verify bool
}

// Rotate re-keys every encrypted sub-store, the trace log and the store header
// in one operation: the password in force afterwards is RotateOptions.NewPassword
// and the old one stops opening the store.
//
// The header is the switch. Rotate writes a pending rotation record, rewrites
// every sub-store under the new keys, re-signs the retained trace events, then
// commits the new salt, KDF parameters and canary and drops the record in one
// transaction. A crash before that commit leaves the old header and a pending
// record; reopening with either password finishes the rotation, so the store is
// never left unreadable.
//
// Rotation needs exclusive access: it refuses while a transaction is open and
// blocks new ones for its duration. It is a maintenance operation, so run it on
// a quiesced store.
func (s *Store) Rotate(ctx context.Context, opts RotateOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if opts.CurrentPassword == "" || opts.NewPassword == "" {
		return fmt.Errorf("%w: current and new passwords are required", ErrInvalidOptions)
	}
	if s == nil {
		return ErrClosed
	}
	// Refuse (instead of blocking) while a transaction is open: a rotation from
	// inside a transaction would wait on itself.
	if !s.txMu.TryLock() {
		return ErrRotateInTransaction
	}
	defer s.txMu.Unlock()

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.bs == nil {
		return ErrClosed
	}

	md, creating, err := system.ReadMetadata(s.bs)
	if err != nil {
		return err
	}
	if creating {
		return fmt.Errorf("%w: store has no metadata record", ErrCorruptStore)
	}
	if md.Flags == 0 {
		return fmt.Errorf("%w: store is plaintext, there is no key to rotate", ErrInvalidOptions)
	}

	current, err := system.Derive(opts.CurrentPassword, md.Salt, md.Time, md.Memory, md.Threads)
	if err != nil {
		return err
	}
	defer current.Wipe()
	if err := system.VerifyCanary(current.Canary, md.Canary, md.Flags); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidPassword, err)
	}

	next, nextMD, err := prepareRotation(opts.NewPassword, md)
	if err != nil {
		return err
	}
	defer next.Wipe()

	if opts.Verify {
		if err := s.verifyEncrypted(ctx, md.Flags); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	raw, err := system.EncodeRotation(system.Rotation{Metadata: nextMD, Keys: next, Previous: current}, next.Canary, current.Canary)
	if err != nil {
		return err
	}
	if err := system.WriteRotation(s.bs, raw); err != nil {
		return err
	}
	if err := s.rotateDataStores(ctx, md.Flags, next); err != nil {
		return fmt.Errorf("%w: %w; reopen with the new password to finish", ErrRotationIncomplete, err)
	}
	if err := s.resignTrace(next, s.traceFlags); err != nil {
		return fmt.Errorf("%w: %w; reopen with the new password to finish", ErrRotationIncomplete, err)
	}
	if err := system.CommitRotation(s.bs, nextMD); err != nil {
		return fmt.Errorf("%w: %w; reopen with the new password to finish", ErrRotationIncomplete, err)
	}
	s.adoptKeys(next)
	return nil
}

// prepareRotation derives the keys for password under a fresh salt, keeping the
// persisted Argon2id costs and every encryption flag.
func prepareRotation(password string, md system.Metadata) (*system.Keys, system.Metadata, error) {
	salt, err := system.NewSalt()
	if err != nil {
		return nil, system.Metadata{}, err
	}
	keys, err := system.Derive(password, salt, md.Time, md.Memory, md.Threads)
	if err != nil {
		return nil, system.Metadata{}, err
	}
	canary, err := system.SealCanary(keys.Canary, md.Flags)
	if err != nil {
		keys.Wipe()
		return nil, system.Metadata{}, err
	}
	return keys, system.Metadata{
		Salt:    salt,
		Time:    md.Time,
		Memory:  md.Memory,
		Threads: md.Threads,
		Flags:   md.Flags,
		Canary:  canary,
	}, nil
}

// rotator is the per-store rotation surface every sub-store implements.
type rotator interface {
	RotateAll(ctx context.Context, newKey []byte) error
}

// verifyRotator is the subset used by RotateOptions.Verify.
type verifyRotator interface {
	VerifyAll(ctx context.Context) error
}

// rotateTargets returns the encrypted stores that take part in a rotation.
func (s *Store) rotateTargets(flags uint16) []struct {
	name  string
	store rotator
} {
	var out []struct {
		name  string
		store rotator
	}
	add := func(name string, flag uint16, store any) {
		if !system.HasFlag(flags, flag) {
			return
		}
		r, ok := store.(rotator)
		if !ok || r == nil {
			return
		}
		out = append(out, struct {
			name  string
			store rotator
		}{name, r})
	}
	if s.record != nil {
		add("record", EncryptRecord, s.record)
	}
	if s.fstree != nil {
		add("fstree", EncryptFSTreeContent, s.fstree)
	}
	if s.series != nil {
		add("series", EncryptSeries, s.series)
	}
	if s.vector != nil {
		add("vector", EncryptVector, s.vector)
	}
	if s.search != nil {
		add("search", EncryptRecordValues, s.search)
	}
	if s.graphs != nil {
		add("graphs", EncryptGraph, s.graphs)
	}
	if s.object != nil {
		add("object", EncryptObject, s.object)
	}
	if s.events != nil {
		add("events", EncryptEventsValues, s.events)
	}
	if s.queues != nil {
		add("queues", EncryptQueuesValues, s.queues)
	}
	return out
}

// verifyEncrypted runs VerifyAll on every encrypted store.
func (s *Store) verifyEncrypted(ctx context.Context, flags uint16) error {
	for _, target := range s.rotateTargets(flags) {
		v, ok := target.store.(verifyRotator)
		if !ok {
			continue
		}
		if err := v.VerifyAll(ctx); err != nil {
			return fmt.Errorf("tempest: rotate: verify %s: %w", target.name, err)
		}
	}
	return nil
}

// rotateDataStores rewrites every encrypted store under keys.
func (s *Store) rotateDataStores(ctx context.Context, flags uint16, keys *system.Keys) error {
	for _, target := range s.rotateTargets(flags) {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := storeKey(keys, target.name)
		if key == nil {
			continue
		}
		if err := target.store.RotateAll(ctx, key); err != nil {
			return fmt.Errorf("tempest: rotate %s: %w", target.name, err)
		}
	}
	return nil
}

// storeKey selects the derived key for a named store.
func storeKey(keys *system.Keys, name string) []byte {
	switch name {
	case "record":
		return keys.Record
	case "fstree":
		return keys.FSTree
	case "series":
		return keys.Series
	case "vector":
		return keys.Vector
	case "search":
		return keys.Search
	case "graphs":
		return keys.Graphs
	case "object":
		return keys.Object
	case "events":
		return keys.Events
	case "queues":
		return keys.Queues
	}
	return nil
}

// traceKeys maps each enabled store to its signing key.
func traceKeys(keys *system.Keys, flags uint16) map[string]ed25519.PrivateKey {
	out := make(map[string]ed25519.PrivateKey, 7)
	if system.HasFlag(flags, TraceRecord) {
		out[ledger.StoreRecord] = append(ed25519.PrivateKey(nil), keys.TraceRecord...)
	}
	if system.HasFlag(flags, TraceFSTree) {
		out[ledger.StoreFSTree] = append(ed25519.PrivateKey(nil), keys.TraceFSTree...)
	}
	if system.HasFlag(flags, TraceSeries) {
		out[ledger.StoreSeries] = append(ed25519.PrivateKey(nil), keys.TraceSeries...)
	}
	if system.HasFlag(flags, TraceVector) {
		out[ledger.StoreVector] = append(ed25519.PrivateKey(nil), keys.TraceVector...)
	}
	if system.HasFlag(flags, TraceGraphs) {
		out[ledger.StoreGraphs] = append(ed25519.PrivateKey(nil), keys.TraceGraphs...)
	}
	if system.HasFlag(flags, TraceObject) {
		out[ledger.StoreObject] = append(ed25519.PrivateKey(nil), keys.TraceObject...)
	}
	if system.HasFlag(flags, TraceSearch) {
		out[ledger.StoreSearch] = append(ed25519.PrivateKey(nil), keys.TraceSearch...)
	}
	return out
}

// resignTrace rewrites the retained trace signatures under the new keys. The
// signed bytes and therefore the chain tip do not change.
func (s *Store) resignTrace(keys *system.Keys, flags uint16) error {
	if s.trace == nil {
		return nil
	}
	signers := traceKeys(keys, flags)
	if len(signers) == 0 {
		return nil
	}
	return ledger.ReSign(s.bs, signers)
}

// adoptKeys installs the rotated keys in the running store: the trace recorder
// signs with the new keys and VerifyTrace checks them.
func (s *Store) adoptKeys(keys *system.Keys) {
	if s.trace != nil {
		if signers := traceKeys(keys, s.traceFlags); len(signers) > 0 {
			s.trace = ledger.NewRecorder(s.bs, signers)
		}
	}
	if s.traceFlags != 0 {
		s.tracePubs = tracePublicKeys{
			traceRecord: publicOf(keys.TraceRecord),
			traceFSTree: publicOf(keys.TraceFSTree),
			traceSeries: publicOf(keys.TraceSeries),
			traceVector: publicOf(keys.TraceVector),
			traceGraphs: publicOf(keys.TraceGraphs),
			traceObject: publicOf(keys.TraceObject),
			traceSearch: publicOf(keys.TraceSearch),
		}
	}
}

// openSubStore opens a sub-store with the key in force. While a rotation is
// pending it falls back to the other side's key, because an interrupted
// rotation can leave a store on either one, and it reports the key the store
// ended up on.
func openSubStore[T any](name string, current []byte, rotation *system.Rotation, open func(key []byte) (T, error)) (store T, used []byte, err error) {
	store, err = open(current)
	if err == nil || rotation == nil {
		return store, current, err
	}
	for _, candidate := range rotationCandidates(rotation, name, current) {
		if retried, retryErr := open(candidate); retryErr == nil {
			return retried, candidate, nil
		}
	}
	var zero T
	return zero, nil, err
}

// rotationCandidates lists the keys a pending rotation may have left a store
// under, skipping the one already tried.
func rotationCandidates(rotation *system.Rotation, name string, current []byte) [][]byte {
	var out [][]byte
	for _, key := range [][]byte{storeKey(rotation.Keys, name), rotation.PreviousKey(name)} {
		if key == nil || bytes.Equal(key, current) {
			continue
		}
		out = append(out, key)
	}
	return out
}

// completePendingRotation finishes an interrupted rotation: every store still
// on the previous key is re-keyed, the trace log is re-signed and the new
// header is committed with the pending record dropped.
func (s *Store) completePendingRotation(ctx context.Context, rotation *system.Rotation, traceFlags uint16, used map[string][]byte) error {
	for _, target := range s.rotateTargets(rotation.Metadata.Flags) {
		want := storeKey(rotation.Keys, target.name)
		if want == nil || bytes.Equal(used[target.name], want) {
			continue
		}
		if err := target.store.RotateAll(ctx, want); err != nil {
			return fmt.Errorf("%w: finish rotation: %s: %w", ErrRotationIncomplete, target.name, err)
		}
	}
	if traceFlags != 0 {
		if err := ledger.ReSign(s.bs, traceKeys(rotation.Keys, traceFlags)); err != nil {
			return fmt.Errorf("%w: finish rotation: trace: %w", ErrRotationIncomplete, err)
		}
	}
	if err := system.CommitRotation(s.bs, rotation.Metadata); err != nil {
		return fmt.Errorf("%w: finish rotation: %w", ErrRotationIncomplete, err)
	}
	return nil
}
