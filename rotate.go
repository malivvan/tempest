package tempest

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/malivvan/tempest/internal/crypto/bip39"
	"github.com/malivvan/tempest/store/ledger"
	"github.com/malivvan/tempest/store/system"
	bolt "go.etcd.io/bbolt"
)

// ErrRotateInTransaction reports Rotate called while a cross-store transaction
// is in flight, including from inside one. A password change re-keys every
// store, so it cannot interleave with an open transaction.
var ErrRotateInTransaction = errors.New("tempest: rotate cannot run while a transaction is open")

// ErrRotationIncomplete reports a password rotation that stopped part way. The
// pending record is on disk; reopening with either the old or the new password
// finishes the re-key.
var ErrRotationIncomplete = system.ErrRotationIncomplete

// RotateOptions supplies the passwords for Store.Rotate. Both passwords may be
// empty: an empty current password opens a passwordless store, and an empty new
// password removes the password.
type RotateOptions struct {
	// CurrentPassword is the password the store is open with.
	CurrentPassword string

	// NewPassword is the password the store uses once the change completes.
	// Empty removes the password.
	NewPassword string

	// KDFTime, KDFMemory and KDFThreads select the Argon2id costs when a
	// password is added to a passwordless store or when NewPassword is set.
	// Zero selects DefaultKDF* for a passwordless store and keeps the existing
	// costs for a store that already has a password. A partial set is rejected.
	KDFTime    uint32
	KDFMemory  uint32
	KDFThreads uint8

	// Platform selects the platform factor after the rotation. A nil value
	// leaves it exactly as it is; Enabled adds it (generating and sealing a
	// secret when the store has none) or removes it.
	//
	// Adding or removing the factor changes the seed and re-keys every store. A
	// store that already has the factor keeps its secret unless PlatformSecret
	// or different PCRs ask for a fresh seal, so a password change on a store
	// opened through its recovery phrase never needs the TPM.
	Platform *PlatformOptions

	// PlatformSecret is an existing platform secret to keep and re-seal instead
	// of generating a new one, for callers recovering from a lost TPM. It must
	// be 32 bytes.
	PlatformSecret []byte

	// Verify runs VerifyAll on every encrypted sub-store before anything is
	// rewritten, so a store that no longer decrypts is reported first.
	Verify bool
}

// EnablePlatformOptions supplies the factor proof for EnablePlatform.
type EnablePlatformOptions struct {
	// CurrentPassword proves the caller may change the store. It is empty for a
	// passwordless store.
	CurrentPassword string

	// Platform configures the seal. Enabled is forced on.
	Platform PlatformOptions

	// Verify runs VerifyAll on every encrypted store first.
	Verify bool
}

// ReSealPlatformOptions supplies what ReSealPlatform seals.
type ReSealPlatformOptions struct {
	// Device is the TPM device path. Empty selects the default device.
	Device string

	// PCRs binds the sealed secret to these registers, replacing the current
	// binding. Empty seals with no policy.
	PCRs []int

	// Secret is the platform secret to seal. It must match the secret the open
	// store resolved, because the seed derives from it: a different secret would
	// leave a store whose header cannot be opened again. Empty uses the resolved
	// secret, which is the normal case after opening through the recovery phrase.
	Secret []byte
}

// ReSealPlatform re-seals the store's platform secret to the TPM, optionally
// under a new PCR binding, and rewrites the header. It is the recovery path
// after a TPM is replaced, cleared or re-provisioned: open the store with the
// recovery phrase, then re-seal so the next open works without it.
//
// The seed does not change, so no sub-store is re-keyed and no data is touched;
// only the sealed blob in the header is replaced.
func (s *Store) ReSealPlatform(ctx context.Context, opts ReSealPlatformOptions) error {
	if s == nil {
		return ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := (&PlatformOptions{PCRs: opts.PCRs}).validate(); err != nil {
		return err
	}

	// Same order as Rotate so a rotation and a re-seal never interleave.
	s.txMu.Lock()
	defer s.txMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bs == nil {
		return ErrClosed
	}
	if !s.header.Platform {
		return fmt.Errorf("%w: store has no platform factor", ErrInvalidOptions)
	}

	secret := append([]byte(nil), s.platform...)
	if len(opts.Secret) != 0 {
		if len(opts.Secret) != system.KeySize {
			return fmt.Errorf("%w: platform secret must be %d bytes", ErrInvalidOptions, system.KeySize)
		}
		if !bytes.Equal(opts.Secret, s.platform) {
			return fmt.Errorf("%w: platform secret does not match the open store", ErrInvalidPassword)
		}
	}

	sealed, err := sealPlatform(opts.Device, secret, opts.PCRs)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPlatformUnavailable, err)
	}

	h := s.header
	h.PlatformSealed = sealed
	h.PlatformPCRs = append([]int(nil), opts.PCRs...)
	if err := system.WriteHeader(s.bs, h); err != nil {
		return err
	}
	s.header = h
	return nil
}

// platformTarget is the resolved platform factor for a rotation: what the next
// header carries and which secret the next seed derives from.
type platformTarget struct {
	enabled bool
	secret  []byte
	sealed  []byte
	pcrs    []int
}

// EnablePlatform adds the platform factor to an existing store and returns its
// recovery phrase. The phrase is the only substitute for the TPM that sealed the
// secret, and it is returned exactly once: it cannot be read back from the store.
func (s *Store) EnablePlatform(ctx context.Context, opts EnablePlatformOptions) (string, error) {
	if s != nil {
		s.mu.RLock()
		hasPlatform := s.bs != nil && s.header.Platform
		s.mu.RUnlock()
		if hasPlatform {
			return "", fmt.Errorf("%w: store already has the platform factor", ErrInvalidOptions)
		}
	}

	var mnemonic string
	platform := opts.Platform
	platform.Enabled = true
	platform.Mnemonic = func(phrase string) error {
		mnemonic = phrase
		return nil
	}

	newPassword := ""
	if s != nil {
		s.mu.RLock()
		if s.header.Password {
			newPassword = opts.CurrentPassword
		}
		s.mu.RUnlock()
	}
	if err := s.Rotate(ctx, RotateOptions{
		CurrentPassword: opts.CurrentPassword,
		NewPassword:     newPassword,
		Platform:        &platform,
		Verify:          opts.Verify,
	}); err != nil {
		return "", err
	}
	return mnemonic, nil
}

// resolvePlatformTarget decides what the rotated header's platform factor is.
// The returned mnemonic is non-empty only when a new secret was generated.
func (s *Store) resolvePlatformTarget(opts RotateOptions) (platformTarget, string, error) {
	if len(opts.PlatformSecret) != 0 && len(opts.PlatformSecret) != system.KeySize {
		return platformTarget{}, "", fmt.Errorf("%w: platform secret must be %d bytes", ErrInvalidOptions, system.KeySize)
	}

	// No request at all: keep whatever the store has.
	if opts.Platform == nil && len(opts.PlatformSecret) == 0 {
		return platformTarget{
			enabled: s.header.Platform,
			secret:  append([]byte(nil), s.platform...),
			sealed:  s.header.PlatformSealed,
			pcrs:    append([]int(nil), s.header.PlatformPCRs...),
		}, "", nil
	}
	// Enabled false removes the factor.
	if opts.Platform != nil && !opts.Platform.Enabled {
		return platformTarget{}, "", nil
	}

	pcrs := append([]int(nil), s.header.PlatformPCRs...)
	device := ""
	var mnemonicFn func(string) error
	if opts.Platform != nil {
		pcrs = append([]int(nil), opts.Platform.PCRs...)
		device = opts.Platform.Device
		mnemonicFn = opts.Platform.Mnemonic
	}

	target := platformTarget{enabled: true}
	switch {
	case len(opts.PlatformSecret) != 0:
		target.secret = append([]byte(nil), opts.PlatformSecret...)
	case s.header.Platform:
		target.secret = append([]byte(nil), s.platform...)
	default:
		secret, err := newPlatformSecret()
		if err != nil {
			return platformTarget{}, "", err
		}
		target.secret = secret
	}
	target.pcrs = pcrs

	var mnemonic string
	if !s.header.Platform || len(opts.PlatformSecret) != 0 {
		// A secret the store did not hold yet must be recorded for its owner.
		phrase, err := bip39.NewMnemonic(target.secret)
		if err != nil {
			return platformTarget{}, "", fmt.Errorf("tempest: encode platform recovery phrase: %w", err)
		}
		mnemonic = phrase
		if mnemonicFn != nil {
			if err := mnemonicFn(phrase); err != nil {
				return platformTarget{}, "", fmt.Errorf("tempest: platform recovery phrase callback: %w", err)
			}
		}
	}

	// Re-seal only when the blob has to change: the store gains the factor, the
	// caller supplied the secret, or the PCR binding differs. A password change
	// on an existing platform store therefore never needs the TPM.
	if !s.header.Platform || len(opts.PlatformSecret) != 0 || !samePCRs(target.pcrs, s.header.PlatformPCRs) {
		sealed, err := sealPlatform(device, target.secret, target.pcrs)
		if err != nil {
			return platformTarget{}, "", fmt.Errorf("%w: %w", ErrPlatformUnavailable, err)
		}
		target.sealed = sealed
	} else {
		target.sealed = s.header.PlatformSealed
	}
	return target, mnemonic, nil
}

// samePCRs reports whether two PCR bindings are identical.
func samePCRs(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Rotate changes the store password, or adds/removes one. A new password means
// a new store seed, so every encrypted sub-store is re-keyed. The unencrypted
// header secret does not change.
//
// The rewrite cannot be atomic across sub-stores. Rotate writes a pending
// record (the new header and both seeds sealed under the opposite canary keys),
// re-keys every store, commits the new header and removes the record. Reopening
// with either password after a crash finishes the rewrite.
func (s *Store) Rotate(ctx context.Context, opts RotateOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil {
		return ErrClosed
	}
	if !s.txMu.TryLock() {
		return ErrRotateInTransaction
	}
	defer s.txMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bs == nil {
		return ErrClosed
	}

	oldSeed, err := system.DeriveStoreSeed(s.header.Secret[:], opts.CurrentPassword, s.header.Salt,
		s.header.KDFTime, s.header.KDFMemory, s.header.KDFThreads, s.platform)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidPassword, err)
	}
	if err := system.VerifyStoreCanary(oldSeed, s.header.Password, s.header.Platform, s.header.Canary); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidPassword, err)
	}
	if opts.Verify {
		if err := s.verifyEncrypted(ctx, s.flags); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// A buffered vector write would be lost when the store is reopened with the
	// new key.
	if s.vector != nil {
		if err := s.vector.Flush(); err != nil {
			return fmt.Errorf("tempest: rotate: flush vector store: %w", err)
		}
	}

	target, _, err := s.resolvePlatformTarget(opts)
	if err != nil {
		return err
	}
	newHeader, newSeed, err := prepareRotatedHeader(s.header, oldSeed, opts, target)
	if err != nil {
		wipeSecret(target.secret)
		return err
	}

	// A platform factor that only changes its seal (new PCR binding, or a
	// recovered secret) leaves the seed alone: one header write is the whole
	// rotation, and no store is re-keyed.
	if bytes.Equal(oldSeed, newSeed) {
		if err := system.WriteHeader(s.bs, newHeader); err != nil {
			wipeSecret(target.secret)
			wipeSecret(newSeed)
			return err
		}
		s.header = newHeader
		wipeSecret(s.platform)
		s.platform = target.secret
		wipeSecret(newSeed)
		return nil
	}

	if err := system.WritePendingRotation(s.bs, system.PendingRotation{Header: newHeader}, oldSeed, newSeed); err != nil {
		wipeSecret(target.secret)
		return err
	}
	if err := rekeyAllStores(ctx, s.bs, &s.opts, s.flags, oldSeed, newSeed); err != nil {
		return fmt.Errorf("%w: %w", ErrRotationIncomplete, err)
	}
	if err := system.WriteHeader(s.bs, newHeader); err != nil {
		return fmt.Errorf("%w: %w", ErrRotationIncomplete, err)
	}
	if err := system.DeletePendingRotation(s.bs); err != nil {
		return fmt.Errorf("%w: %w", ErrRotationIncomplete, err)
	}

	newKeys, err := system.DeriveFromSeed(newSeed)
	if err != nil {
		return err
	}
	wipeSecret(s.seed)
	s.seed = newSeed
	wipeSecret(s.platform)
	s.platform = target.secret
	s.header = newHeader
	if err := s.openSubStores(ctx, newKeys); err != nil {
		newKeys.Wipe()
		return err
	}
	newKeys.Wipe()

	wipeSecret(s.ledgerIdentity)
	s.ledgerIdentity = nil
	s.ledger = nil
	return s.initLedger()
}

// prepareRotatedHeader builds the next header and seed from the current header
// and the requested password.
func prepareRotatedHeader(old system.Header, oldSeed []byte, opts RotateOptions, platform platformTarget) (system.Header, []byte, error) {
	h := old
	h.Password = opts.NewPassword != ""
	switch {
	case !h.Password:
		h.Salt = nil
		h.KDFTime, h.KDFMemory, h.KDFThreads = 0, 0, 0
	case old.Password && opts.NewPassword == opts.CurrentPassword:
		// The password did not change, so its salt and costs stay: the seed then
		// only moves when a factor does.
		h.Salt = append([]byte(nil), old.Salt...)
		if opts.KDFTime != 0 || opts.KDFMemory != 0 || opts.KDFThreads != 0 {
			if err := system.ValidateKDFParams(opts.KDFTime, opts.KDFMemory, opts.KDFThreads, ErrInvalidOptions); err != nil {
				return system.Header{}, nil, err
			}
			h.KDFTime, h.KDFMemory, h.KDFThreads = opts.KDFTime, opts.KDFMemory, opts.KDFThreads
		}
	default:
		salt, err := system.NewSalt()
		if err != nil {
			return system.Header{}, nil, err
		}
		h.Salt = salt
		switch {
		case opts.KDFTime != 0 || opts.KDFMemory != 0 || opts.KDFThreads != 0:
			if opts.KDFTime == 0 || opts.KDFMemory == 0 || opts.KDFThreads == 0 {
				return system.Header{}, nil, fmt.Errorf("%w: incomplete KDF parameters", ErrInvalidOptions)
			}
			if err := system.ValidateKDFParams(opts.KDFTime, opts.KDFMemory, opts.KDFThreads, ErrInvalidOptions); err != nil {
				return system.Header{}, nil, err
			}
			h.KDFTime, h.KDFMemory, h.KDFThreads = opts.KDFTime, opts.KDFMemory, opts.KDFThreads
		case !old.Password:
			d := system.DefaultKDFParams()
			h.KDFTime, h.KDFMemory, h.KDFThreads = d.Time, d.Memory, d.Threads
		}
	}

	h.Platform = platform.enabled
	if platform.enabled {
		h.PlatformSealed = platform.sealed
		h.PlatformPCRs = append([]int(nil), platform.pcrs...)
	} else {
		h.PlatformSealed = nil
		h.PlatformPCRs = nil
	}

	seed, err := system.DeriveStoreSeed(h.Secret[:], opts.NewPassword, h.Salt, h.KDFTime, h.KDFMemory, h.KDFThreads, platform.secret)
	if err != nil {
		return system.Header{}, nil, err
	}
	canary, err := system.SealStoreCanary(seed, h.Password, h.Platform)
	if err != nil {
		wipeSecret(seed)
		return system.Header{}, nil, err
	}
	h.Canary = canary

	// A seal-only change leaves the seed alone, so the ledger identity stays the
	// same and there is nothing to keep.
	if bytes.Equal(seed, oldSeed) {
		return h, seed, nil
	}

	// Keep the previous ledger identity so events signed before the change stay
	// verifiable.
	pub, _, err := ledger.DeriveKey(oldSeed, system.StoreIdentityPath)
	if err != nil {
		wipeSecret(seed)
		return system.Header{}, nil, fmt.Errorf("tempest: derive previous ledger identity: %w", err)
	}
	found := false
	for _, id := range h.PreviousIdentities {
		if bytes.Equal(id, pub) {
			found = true
			break
		}
	}
	if !found {
		h.PreviousIdentities = append(h.PreviousIdentities, append([]byte(nil), pub...))
	}
	return h, seed, nil
}

// finishPendingRotation completes an interrupted password rotation. seed is the
// seed derived from the current header and password; the pending record carries
// the new header and both seeds sealed under the opposite canary keys.
func finishPendingRotation(ctx context.Context, bdb *bolt.DB, options *Options, flags uint16, seed []byte, header system.Header, pending system.PendingRotation, platform []byte) ([]byte, system.Header, error) {
	var oldSeed, newSeed []byte
	if sameHeader(header, pending.Header) {
		// The header is already new; any store still on the old key is caught by
		// the re-key below.
		newSeed = append([]byte(nil), seed...)
		if opened, err := system.OpenWithSeed(newSeed, pending.OldSeedSeal); err == nil {
			oldSeed = opened
		}
	} else if opened, err := system.OpenWithSeed(seed, pending.NewSeedSeal); err == nil {
		oldSeed = append([]byte(nil), seed...)
		newSeed = opened
	} else {
		candidate, err := system.DeriveStoreSeed(pending.Header.Secret[:], options.Password,
			pending.Header.Salt, pending.Header.KDFTime, pending.Header.KDFMemory, pending.Header.KDFThreads, platform)
		if err != nil {
			return nil, system.Header{}, fmt.Errorf("%w: %w", ErrRotationIncomplete, err)
		}
		if err := system.VerifyStoreCanary(candidate, pending.Header.Password, pending.Header.Platform, pending.Header.Canary); err != nil {
			return nil, system.Header{}, fmt.Errorf("%w: %w", ErrRotationIncomplete, err)
		}
		opened, err := system.OpenWithSeed(candidate, pending.OldSeedSeal)
		if err != nil {
			wipeSecret(candidate)
			return nil, system.Header{}, fmt.Errorf("%w: %w", ErrRotationIncomplete, err)
		}
		newSeed = candidate
		oldSeed = opened
	}
	if oldSeed == nil {
		oldSeed = append([]byte(nil), newSeed...)
	}

	if err := rekeyAllStores(ctx, bdb, options, flags, oldSeed, newSeed); err != nil {
		return nil, system.Header{}, fmt.Errorf("%w: %w", ErrRotationIncomplete, err)
	}
	if err := system.WriteHeader(bdb, pending.Header); err != nil {
		return nil, system.Header{}, fmt.Errorf("%w: %w", ErrRotationIncomplete, err)
	}
	if err := system.DeletePendingRotation(bdb); err != nil {
		return nil, system.Header{}, fmt.Errorf("%w: %w", ErrRotationIncomplete, err)
	}
	return newSeed, pending.Header, nil
}

// sameHeader reports whether two headers describe the same store state.
func sameHeader(a, b system.Header) bool {
	return a.Secret == b.Secret && a.Password == b.Password && bytes.Equal(a.Salt, b.Salt) &&
		a.KDFTime == b.KDFTime && a.KDFMemory == b.KDFMemory && a.KDFThreads == b.KDFThreads &&
		bytes.Equal(a.Canary, b.Canary)
}

// verifyRotator is the subset used by RotateOptions.Verify.
type verifyRotator interface {
	VerifyAll(ctx context.Context) error
}

// verifyEncrypted runs VerifyAll on every encrypted sub-store.
func (s *Store) verifyEncrypted(ctx context.Context, flags uint16) error {
	targets := []struct {
		name  string
		flag  uint16
		store verifyRotator
	}{
		{"record", EncryptRecord, s.record},
		{"fstree", EncryptFSTree, s.fstree},
		{"series", EncryptSeries, s.series},
		{"vector", EncryptVector, s.vector},
		{"search", EncryptRecordValues, s.search},
		{"graphs", EncryptGraph, s.graphs},
		{"object", EncryptObject, s.object},
		{"events", EncryptEvents, s.events},
		{"queues", EncryptQueues, s.queues},
	}
	for _, target := range targets {
		if !system.HasFlag(flags, target.flag) || target.store == nil {
			continue
		}
		if err := target.store.VerifyAll(ctx); err != nil {
			return fmt.Errorf("tempest: rotate: verify %s: %w", target.name, err)
		}
	}
	return nil
}

// rekeyAllStores rewrites every encrypted sub-store from the old key set to the
// new one. It is safe to run again: a store already on the new key opens with
// it and is left alone.
func rekeyAllStores(ctx context.Context, bdb *bolt.DB, options *Options, flags uint16, oldSeed, newSeed []byte) error {
	oldKeys, err := system.DeriveFromSeed(oldSeed)
	if err != nil {
		return err
	}
	defer oldKeys.Wipe()
	newKeys, err := system.DeriveFromSeed(newSeed)
	if err != nil {
		return err
	}
	defer newKeys.Wipe()

	probe := &Store{bs: bdb, flags: flags, opts: *options}
	type job struct {
		flag   uint16
		oldKey []byte
		newKey []byte
		rekey  func() error
	}
	jobs := []job{
		{EncryptRecord, oldKeys.Record, newKeys.Record, func() error {
			return probe.rekeyRecord(ctx, oldKeys.Record, newKeys.Record)
		}},
		{EncryptFSTree, oldKeys.FSTree, newKeys.FSTree, func() error {
			return probe.rekeyFstree(ctx, oldKeys.FSTree, newKeys.FSTree)
		}},
		{EncryptSeries, oldKeys.Series, newKeys.Series, func() error {
			return probe.rekeySeries(ctx, oldKeys.Series, newKeys.Series)
		}},
		{EncryptVector, oldKeys.Vector, newKeys.Vector, func() error {
			return probe.rekeyVector(ctx, oldKeys.Vector, newKeys.Vector)
		}},
		{EncryptRecordValues, oldKeys.Search, newKeys.Search, func() error {
			return probe.rekeySearch(ctx, oldKeys.Search, newKeys.Search)
		}},
		{EncryptGraph, oldKeys.Graphs, newKeys.Graphs, func() error {
			return probe.rekeyGraphs(ctx, oldKeys.Graphs, newKeys.Graphs)
		}},
		{EncryptObject, oldKeys.Object, newKeys.Object, func() error {
			return probe.rekeyObject(ctx, oldKeys.Object, newKeys.Object)
		}},
		{EncryptEvents, oldKeys.Events, newKeys.Events, func() error {
			return probe.rekeyEvents(ctx, oldKeys.Events, newKeys.Events)
		}},
		{EncryptQueues, oldKeys.Queues, newKeys.Queues, func() error {
			return probe.rekeyQueues(ctx, oldKeys.Queues, newKeys.Queues)
		}},
	}
	for _, j := range jobs {
		// A store's group flag is every bit that store owns. Any set bit means
		// the store holds data under a key, so a partial selection must rotate
		// too; only a completely unencrypted store is skipped.
		if flags&j.flag == 0 {
			continue
		}
		if err := j.rekey(); err != nil {
			return err
		}
	}
	return nil
}

// rekeyRecord rewrites one store from oldKey to newKey. The probe decides
// whether the store was already rotated: opening with the new key and verifying
// every value succeeds only when the store is fully on it, which keeps a
// resumed rotation from re-keying twice. fstree and search keep no store-level
// canary, so for them the verification pass is the only honest probe.
func (s *Store) rekeyRecord(ctx context.Context, oldKey, newKey []byte) error {
	if st, err := s.openRecord(ctx, newKey); err == nil && st.VerifyAll(ctx) == nil {
		return nil
	}
	st, err := s.openRecord(ctx, oldKey)
	if err != nil {
		return err
	}
	return st.RotateAll(ctx, newKey)
}

func (s *Store) rekeyFstree(ctx context.Context, oldKey, newKey []byte) error {
	if st, err := s.openFstree(ctx, newKey); err == nil && st.VerifyAll(ctx) == nil {
		return nil
	}
	st, err := s.openFstree(ctx, oldKey)
	if err != nil {
		return err
	}
	return st.RotateAll(ctx, newKey)
}

func (s *Store) rekeySeries(ctx context.Context, oldKey, newKey []byte) error {
	if st, err := s.openSeries(ctx, newKey); err == nil && st.VerifyAll(ctx) == nil {
		return nil
	}
	st, err := s.openSeries(ctx, oldKey)
	if err != nil {
		return err
	}
	return st.RotateAll(ctx, newKey)
}

func (s *Store) rekeyVector(ctx context.Context, oldKey, newKey []byte) error {
	if st, err := s.openVector(ctx, newKey); err == nil && st.VerifyAll(ctx) == nil {
		return nil
	}
	st, err := s.openVector(ctx, oldKey)
	if err != nil {
		return err
	}
	if err := st.RotateAll(ctx, newKey); err != nil {
		return err
	}
	return st.Flush()
}

func (s *Store) rekeySearch(ctx context.Context, oldKey, newKey []byte) error {
	if st, err := s.openSearch(ctx, newKey); err == nil && st.VerifyAll(ctx) == nil {
		return nil
	}
	st, err := s.openSearch(ctx, oldKey)
	if err != nil {
		return err
	}
	return st.RotateAll(ctx, newKey)
}

func (s *Store) rekeyGraphs(ctx context.Context, oldKey, newKey []byte) error {
	if st, err := s.openGraphs(ctx, newKey); err == nil && st.VerifyAll(ctx) == nil {
		return nil
	}
	st, err := s.openGraphs(ctx, oldKey)
	if err != nil {
		return err
	}
	return st.RotateAll(ctx, newKey)
}

func (s *Store) rekeyObject(ctx context.Context, oldKey, newKey []byte) error {
	if st, err := s.openObject(ctx, newKey); err == nil && st.VerifyAll(ctx) == nil {
		return nil
	}
	st, err := s.openObject(ctx, oldKey)
	if err != nil {
		return err
	}
	return st.RotateAll(ctx, newKey)
}

func (s *Store) rekeyEvents(ctx context.Context, oldKey, newKey []byte) error {
	if st, err := s.openEvents(ctx, newKey); err == nil && st.VerifyAll(ctx) == nil {
		return nil
	}
	st, err := s.openEvents(ctx, oldKey)
	if err != nil {
		return err
	}
	return st.RotateAll(ctx, newKey)
}

func (s *Store) rekeyQueues(ctx context.Context, oldKey, newKey []byte) error {
	if st, err := s.openQueues(ctx, newKey); err == nil && st.VerifyAll(ctx) == nil {
		return nil
	}
	st, err := s.openQueues(ctx, oldKey)
	if err != nil {
		return err
	}
	return st.RotateAll(ctx, newKey)
}
