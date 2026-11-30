package tempest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/malivvan/tempest/internal"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/malivvan/tempest/store/fstree"
	"github.com/malivvan/tempest/store/graphs"
	"github.com/malivvan/tempest/store/object"
	"github.com/malivvan/tempest/store/record"
	"github.com/malivvan/tempest/store/search"
	"github.com/malivvan/tempest/store/series"
	"github.com/malivvan/tempest/store/system"
	"github.com/malivvan/tempest/store/vector"
	bolt "go.etcd.io/bbolt"
)

// ErrBackupManifest reports a backup whose bytes or metadata do not match the
// manifest written next to it.
var ErrBackupManifest = errors.New("tempest: backup manifest does not match the fstree")

// ErrInvalidBackup reports a fstree that is not a readable tempest database.
var ErrInvalidBackup = errors.New("tempest: invalid backup")

// BackupInfo describes one backup fstree.
type BackupInfo struct {
	// Path is the backup fstree.
	Path string `json:"path"`
	// Size is the fstree length in bytes.
	Size int64 `json:"size"`
	// SHA256 is the lowercase hex SHA-256 of the whole fstree.
	SHA256 string `json:"sha256"`
	// CreatedAt is when the backup was written.
	CreatedAt time.Time `json:"created_at"`
	// Flags is the encryption selection of the source store.
	Flags uint16 `json:"flags"`
	// Version is the db store format version.
	Version string `json:"version"`
	// KeyID identifies what the backup opens with: "live" for the store's own
	// password, or the digest of the backup key for a re-keyed backup.
	KeyID string `json:"key_id,omitempty"`
	// ParentSHA256 links this backup to the one it follows in a chain.
	ParentSHA256 string `json:"parent_sha256,omitempty"`
}

// BackupOptions tunes BackupFile.
type BackupOptions struct {
	// Manifest writes a JSON sidecar next to the backup describing its size,
	// checksum, flags and format versions.
	Manifest bool
	// Overwrite replaces an existing fstree at the destination. When false, an
	// existing destination fails with os.ErrExist.
	Overwrite bool
	// ParentSHA256 records the checksum of the backup this one follows, so a
	// caller can reconstruct the chain a point-in-time restore walks.
	ParentSHA256 string
}

// backupManifest is the sidecar record written next to a backup.
type backupManifest struct {
	// ManifestVersion identifies the sidecar encoding.
	ManifestVersion int
	BackupInfo
	Formats map[string]string
}

// backupManifestVersion is the sidecar revision this build writes.
const backupManifestVersion = 1

// manifestPath returns the sidecar path for a backup.
func manifestPath(path string) string { return path + ".manifest.json" }

// BackupFile writes a consistent snapshot of the whole database to path and
// returns its size and SHA-256.
//
// The bytes go to a temporary fstree in the same directory, are synced and
// closed, and only then replace path, so a failed or canceled backup never
// truncates an existing fstree. With BackupOptions.Manifest, a JSON sidecar
// records the checksum, creation time, encryption flags and format versions.
//
// The backup is the on-disk representation of an encrypted store, so it is
// encrypted with the same password and flags. Verify it with VerifyBackup
// before restoring.
func (s *Store) BackupFile(ctx context.Context, path string, opts BackupOptions) (BackupInfo, error) {
	var info BackupInfo
	if path == "" {
		return info, fmt.Errorf("tempest: backup: %w: path is required", ErrInvalidOptions)
	}
	if !opts.Overwrite {
		if _, err := os.Stat(path); err == nil {
			return info, fmt.Errorf("tempest: backup: %w: %s already exists", os.ErrExist, path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return info, fmt.Errorf("tempest: backup: %w", err)
		}
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".tempest-backup-*")
	if err != nil {
		return info, fmt.Errorf("tempest: backup to %q: %w", path, err)
	}
	tmpPath := tmp.Name()
	discard := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	hasher := sha256.New()
	counter := &countingWriter{w: io.MultiWriter(tmp, hasher)}
	if err := s.Backup(ctx, counter); err != nil {
		discard()
		return info, err
	}
	if err := tmp.Sync(); err != nil {
		discard()
		return info, fmt.Errorf("tempest: backup to %q: sync: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return info, fmt.Errorf("tempest: backup to %q: close: %w", path, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return info, fmt.Errorf("tempest: backup to %q: %w", path, err)
	}

	info = BackupInfo{
		Path:         path,
		Size:         counter.n,
		SHA256:       hex.EncodeToString(hasher.Sum(nil)),
		CreatedAt:    time.Now().UTC(),
		Flags:        s.Flags(),
		Version:      record.Version,
		KeyID:        "live",
		ParentSHA256: opts.ParentSHA256,
	}
	if opts.Manifest {
		if err := writeBackupManifest(path, info); err != nil {
			return info, err
		}
	}
	return info, nil
}

// backupPasswordPrefix namespaces a derived backup password, so a caller can
// tell it apart from a password they chose.
const backupPasswordPrefix = "tempest-backup-v1:"

// ErrNoBackup reports a point-in-time restore with no backup at or before the
// requested instant.
var ErrNoBackup = errors.New("tempest: no backup at or before the requested instant")

// BackupPassword derives the password a keyed backup opens with. The derivation
// is fixed and documented, so the backup key alone is enough to restore and the
// live password is not needed (or accepted).
func BackupPassword(key []byte) string {
	return backupPasswordPrefix + hex.EncodeToString(key)
}

// BackupKeyID returns the identifier a keyed backup records: a digest of the
// key, never the key itself.
func BackupKeyID(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])
}

// BackupFileWithKey writes a backup that opens with BackupPassword(backupKey)
// instead of the store's own password.
//
// The image is copied first, then the copy is re-keyed through the crash-safe
// rotation path, so the produced file is a normal encrypted store under a
// different password. The store deliberately does not retain its password, which
// is why the caller supplies currentPassword for this one call.
func (s *Store) BackupFileWithKey(ctx context.Context, path, currentPassword string, backupKey []byte, opts BackupOptions) (BackupInfo, error) {
	var info BackupInfo
	if path == "" {
		return info, fmt.Errorf("tempest: backup: %w: path is required", ErrInvalidOptions)
	}
	if currentPassword == "" {
		return info, fmt.Errorf("tempest: backup key: %w", ErrInvalidPassword)
	}
	if len(backupKey) != KeySize {
		return info, fmt.Errorf("tempest: backup key: %w: key must be %d bytes, got %d", ErrInvalidOptions, KeySize, len(backupKey))
	}

	// The manifest is rewritten below, once the key is known and the file has
	// been re-keyed.
	copyOpts := opts
	copyOpts.Manifest = false
	info, err := s.BackupFile(ctx, path, copyOpts)
	if err != nil {
		return info, err
	}

	copied, err := Open(ctx, path, 0o600, &Options{Password: currentPassword})
	if err != nil {
		return info, fmt.Errorf("tempest: backup key: open copy: %w", err)
	}
	rotateErr := copied.Rotate(ctx, RotateOptions{
		CurrentPassword: currentPassword,
		NewPassword:     BackupPassword(backupKey),
	})
	closeErr := copied.Close()
	if rotateErr != nil {
		return info, fmt.Errorf("tempest: backup key: re-key copy: %w", rotateErr)
	}
	if closeErr != nil {
		return info, fmt.Errorf("tempest: backup key: close copy: %w", closeErr)
	}

	size, sum, err := hashBackupFile(path)
	if err != nil {
		return info, err
	}
	info.Size, info.SHA256 = size, sum
	info.KeyID = BackupKeyID(backupKey)
	if opts.Manifest {
		if err := writeBackupManifest(path, info); err != nil {
			return info, err
		}
	}
	return info, nil
}

// hashBackupFile returns the length and SHA-256 of a written backup.
func hashBackupFile(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", fmt.Errorf("tempest: hash backup: %w", err)
	}
	defer func() { _ = f.Close() }()
	hasher := sha256.New()
	n, err := io.Copy(hasher, f)
	if err != nil {
		return 0, "", fmt.Errorf("tempest: hash backup: %w", err)
	}
	return n, hex.EncodeToString(hasher.Sum(nil)), nil
}

// RestoreAt restores the newest backup in dir whose manifest is at or before at,
// which is point-in-time recovery over a directory of backups. The manifests
// written by BackupFile are what make this exact: a file without a sidecar is
// ignored rather than guessed at from its modification time. A zero instant
// selects the newest backup.
func RestoreAt(ctx context.Context, dir, dst, password string, at time.Time, opts *Options, rest RestoreOptions) (BackupInfo, error) {
	var info BackupInfo
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return info, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return info, fmt.Errorf("tempest: restore at: %w", err)
	}

	const suffix = ".manifest.json"
	var (
		bestPath string
		bestAt   time.Time
	)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), suffix) {
			continue
		}
		path := filepath.Join(dir, strings.TrimSuffix(entry.Name(), suffix))
		manifest, ok, err := readBackupManifest(path)
		if err != nil {
			return info, err
		}
		if !ok {
			continue
		}
		if !at.IsZero() && manifest.CreatedAt.After(at) {
			continue
		}
		if bestPath == "" || manifest.CreatedAt.After(bestAt) {
			bestPath, bestAt = path, manifest.CreatedAt
		}
	}
	if bestPath == "" {
		return info, fmt.Errorf("tempest: restore at %s: %w", at.UTC().Format(time.RFC3339), ErrNoBackup)
	}
	return RestoreBackup(ctx, bestPath, dst, password, opts, rest)
}

// writeBackupManifest writes the sidecar atomically.
func writeBackupManifest(path string, info BackupInfo) error {
	m := backupManifest{
		ManifestVersion: backupManifestVersion,
		BackupInfo:      info,
		Formats: map[string]string{
			internal.RECORD: record.Version,
			internal.FSTREE: fmt.Sprint(fstree.FormatVersion),
			internal.SERIES: fmt.Sprint(series.FormatVersion),
			internal.VECTOR: fmt.Sprint(vector.CollectionFormatVersion),
			internal.SEARCH: fmt.Sprint(search.FormatVersion),
			internal.GRAPHS: fmt.Sprint(graphs.FormatVersion),
			internal.OBJECT: fmt.Sprint(object.FormatVersion),
		},
	}
	raw, err := record.MarshalDynamic(m)
	if err != nil {
		return fmt.Errorf("tempest: encode backup manifest: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tempest-manifest-*")
	if err != nil {
		return fmt.Errorf("tempest: write manifest: %w", err)
	}
	tmpPath := tmp.Name()
	remove := func() { _ = os.Remove(tmpPath) }
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		remove()
		return fmt.Errorf("tempest: write manifest: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		remove()
		return fmt.Errorf("tempest: write manifest: %w", err)
	}
	if err := tmp.Close(); err != nil {
		remove()
		return fmt.Errorf("tempest: write manifest: %w", err)
	}
	if err := os.Rename(tmpPath, manifestPath(path)); err != nil {
		remove()
		return fmt.Errorf("tempest: write manifest: %w", err)
	}
	return nil
}

// readBackupManifest reads the sidecar, if present.
func readBackupManifest(path string) (backupManifest, bool, error) {
	raw, err := os.ReadFile(manifestPath(path))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return backupManifest{}, false, nil
		}
		return backupManifest{}, false, fmt.Errorf("tempest: read backup manifest: %w", err)
	}
	var m backupManifest
	if err := record.UnmarshalDynamic(raw, &m); err != nil {
		return backupManifest{}, false, fmt.Errorf("tempest: decode backup manifest: %w", err)
	}
	if m.ManifestVersion != backupManifestVersion {
		return backupManifest{}, false, fmt.Errorf("%w: manifest version %d", ErrBackupManifest, m.ManifestVersion)
	}
	return m, true, nil
}

// VerifyBackup opens a backup read-only and validates it end to end: the
// metadata canary proves the password and the persisted flags, and every
// sub-store marker and format version is checked. The sidecar manifest, when
// present, must match the fstree's size and checksum.
//
// It never writes to the backup. opts may supply the record codec and bolt
// options; the stored Argon2id parameters and encryption flags always win.
func VerifyBackup(ctx context.Context, path, password string, opts *Options) (BackupInfo, error) {
	var info BackupInfo
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return info, err
	}
	if path == "" {
		return info, fmt.Errorf("tempest: verify backup: %w: path is required", ErrInvalidOptions)
	}
	if password == "" {
		return info, fmt.Errorf("tempest: verify backup: %w: password is required", ErrInvalidPassword)
	}

	fi, err := os.Stat(path)
	if err != nil {
		return info, fmt.Errorf("tempest: verify backup: %w", err)
	}
	sum, err := hashBackup(ctx, path)
	if err != nil {
		return info, err
	}
	info = BackupInfo{
		Path:      path,
		Size:      fi.Size(),
		SHA256:    sum,
		CreatedAt: fi.ModTime().UTC(),
		Version:   record.Version,
	}

	manifest, hasManifest, err := readBackupManifest(path)
	if err != nil {
		return info, err
	}
	if hasManifest {
		if manifest.Size != info.Size || manifest.SHA256 != info.SHA256 {
			return info, fmt.Errorf("%w: size or checksum differs", ErrBackupManifest)
		}
		if manifest.Version != "" && manifest.Version != record.Version {
			return info, fmt.Errorf("%w: manifest version %q, this build supports %q", ErrBackupManifest, manifest.Version, record.Version)
		}
		info.CreatedAt = manifest.CreatedAt
		info.Flags = manifest.Flags
		info.KeyID = manifest.KeyID
		info.ParentSHA256 = manifest.ParentSHA256
	}

	bopts := opts.boltOptions()
	bopts.ReadOnly = true
	if bopts.Timeout <= 0 {
		bopts.Timeout = time.Second
	}
	var serializers *record.SerializerSet
	if opts != nil {
		serializers = opts.RecordSerializers
	}
	bdb, err := bolt.Open(path, 0o600, &bopts)
	if err != nil {
		return info, fmt.Errorf("%w: %w", ErrInvalidBackup, err)
	}
	defer func() { _ = bdb.Close() }()

	header, found, err := system.ReadHeader(bdb)
	if err != nil {
		return info, fmt.Errorf("%w: %w", ErrInvalidBackup, err)
	}
	if !found {
		return info, fmt.Errorf("%w: %s holds no tempest header", ErrInvalidBackup, path)
	}
	platformSecret, err := opts.resolvePlatformSecret(header)
	if err != nil {
		return info, fmt.Errorf("tempest: verify backup: %w", err)
	}
	defer wipeSecret(platformSecret)
	seed, err := system.DeriveStoreSeed(header.Secret[:], password, header.Salt, header.KDFTime, header.KDFMemory, header.KDFThreads, platformSecret)
	if err != nil {
		return info, fmt.Errorf("%w: %w", ErrInvalidPassword, err)
	}
	if err := system.VerifyStoreCanary(seed, header.Password, header.Platform, header.Canary); err != nil {
		return info, fmt.Errorf("%w: %w", ErrInvalidPassword, err)
	}
	keys, err := system.DeriveFromSeed(seed)
	if err != nil {
		return info, err
	}
	defer keys.Wipe()

	// The manifest records the selection Flags reports, so the comparison stays
	// in that vocabulary while the sub-stores open with the concrete mask.
	selection := opts.encryptionFlags()
	flags := system.EncryptionMask(selection)
	if reported := system.EncryptionSelection(flags); hasManifest && manifest.Flags != reported {
		return info, fmt.Errorf("%w: manifest flags %#x, verify flags %#x", ErrBackupManifest, manifest.Flags, reported)
	}
	info.Flags = system.EncryptionSelection(flags)

	// Validate every sub-store through its normal open path. A complete backup
	// needs no writes, so a read-only handle succeeds; an incomplete one fails
	// instead of being "repaired" during verification.
	if _, err := record.Open(ctx, bdb, record.Config{
		Root:            namedRoot(internal.RECORD),
		Serializers:     serializers,
		Secret:          keys.Record,
		EncryptKeys:     system.HasFlag(flags, EncryptRecordKeys),
		EncryptValues:   system.HasFlag(flags, EncryptRecordValues),
		EncryptMetadata: system.HasFlag(flags, EncryptRecordMetadata),
	}); err != nil {
		return info, fmt.Errorf("tempest: verify backup: record: %w", err)
	}

	fsStore, err := fstree.Open(ctx, bdb, fstree.Config{
		Root:            namedRoot(internal.FSTREE),
		Secret:          keys.FSTree,
		EncryptMetadata: system.HasFlag(flags, EncryptFSTreeMetadata),
		EncryptContent:  system.HasFlag(flags, EncryptFSTreeContent),
	})
	if err != nil {
		return info, fmt.Errorf("tempest: verify backup: fstree: %w", err)
	}
	names, err := fsStore.FileSystems()
	if err != nil {
		return info, fmt.Errorf("tempest: verify backup: fstree: %w", err)
	}
	for _, name := range names {
		if _, err := fsStore.OpenReadOnly(name); err != nil {
			return info, fmt.Errorf("tempest: verify backup: fstree %q: %w", name, err)
		}
	}

	if _, err := series.Open(ctx, bdb, series.Config{
		Root:               namedRoot(internal.SERIES),
		Secret:             keys.Series,
		EncryptValues:      system.HasFlag(flags, EncryptSeriesValues),
		EncryptSeriesNames: system.HasFlag(flags, EncryptSeriesNames),
	}); err != nil {
		return info, fmt.Errorf("tempest: verify backup: series: %w", err)
	}

	vecStore, err := vector.Open(ctx, bdb, vector.Config{
		Root:                   namedRoot(internal.VECTOR),
		Secret:                 keys.Vector,
		EncryptPoints:          system.HasFlag(flags, EncryptVectorPoints),
		EncryptPointIDs:        system.HasFlag(flags, EncryptVectorPointIDs),
		EncryptCollectionNames: system.HasFlag(flags, EncryptVectorCollectionNames),
		SharedDB:               true,
	})
	if err != nil {
		return info, fmt.Errorf("tempest: verify backup: vector: %w", err)
	}
	collections, err := vecStore.ListCollections()
	if err != nil {
		return info, fmt.Errorf("tempest: verify backup: vector: %w", err)
	}
	for _, name := range collections {
		if _, err := vecStore.LoadCollectionMeta(name); err != nil && !errors.Is(err, vector.ErrMetadataNotFound) {
			return info, fmt.Errorf("tempest: verify backup: vector %q: %w", name, err)
		}
	}

	ftsStore, err := search.OpenReadOnly(ctx, bdb, search.Config{
		Root:          namedRoot(internal.SEARCH),
		Secret:        keys.Search,
		EncryptValues: system.HasFlag(flags, EncryptRecordValues),
	})
	if err != nil {
		return info, fmt.Errorf("tempest: verify backup: search: %w", err)
	}
	indexes, err := ftsStore.Indexes(ctx)
	if err != nil {
		return info, fmt.Errorf("tempest: verify backup: search: %w", err)
	}
	for _, name := range indexes {
		if _, err := ftsStore.Open(name, search.Config{}); err != nil {
			return info, fmt.Errorf("tempest: verify backup: search %q: %w", name, err)
		}
	}

	if bucketExists(bdb, internal.GRAPHS) {
		graphStore, err := graphs.OpenReadOnly(ctx, bdb, graphs.Config{
			Root:          namedRoot(internal.GRAPHS),
			Secret:        keys.Graphs,
			EncryptValues: system.HasFlag(flags, EncryptGraphValues) || system.HasFlag(flags, EncryptRecordValues),
		})
		if err != nil {
			return info, fmt.Errorf("tempest: verify backup: graphs: %w", err)
		}
		graphNames, err := graphStore.Names(ctx)
		if err != nil {
			return info, fmt.Errorf("tempest: verify backup: graphs: %w", err)
		}
		for _, name := range graphNames {
			if _, err := graphStore.Open(name); err != nil {
				return info, fmt.Errorf("tempest: verify backup: graph %q: %w", name, err)
			}
		}
	}

	if bucketExists(bdb, internal.OBJECT) {
		if _, err := object.OpenReadOnly(ctx, bdb, object.Config{
			Root:          namedRoot(internal.OBJECT),
			Secret:        keys.Object,
			EncryptValues: system.HasFlag(flags, EncryptObjectValues) || system.HasFlag(flags, EncryptRecordValues),
		}); err != nil {
			return info, fmt.Errorf("tempest: verify backup: object: %w", err)
		}
	}

	return info, nil
}

// hashBackup streams the fstree through SHA-256, checking the context between
// reads.
func hashBackup(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("tempest: verify backup: %w", err)
	}
	defer f.Close()

	h := sha256.New()
	buf := make([]byte, 64*1024)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			if _, werr := h.Write(buf[:n]); werr != nil {
				return "", fmt.Errorf("tempest: verify backup: %w", werr)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", fmt.Errorf("tempest: verify backup: %w", rerr)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// bucketExists reports whether a top-level bucket exists in bdb.
func bucketExists(bdb *bolt.DB, name string) bool {
	found := false
	_ = bdb.View(func(tx *bolt.Tx) error {
		found = tx.Bucket([]byte(name)) != nil
		return nil
	})
	return found
}

// RestoreOptions tunes RestoreBackup.
type RestoreOptions struct {
	// Overwrite replaces an existing file at the destination. When false, an
	// existing destination fails with os.ErrExist.
	Overwrite bool
}

// RestoreBackup verifies src (a backup written by BackupFile or BackupTo) with
// VerifyBackup and atomically restores it to dst: the bytes go to a temporary
// file in dst's directory, are synced and closed, and only then replace dst by
// rename. A failed or canceled restore therefore never truncates an existing
// destination.
//
// dst must not be the path of a store that is currently open: bbolt holds the
// file lock, and a backup is only restorable while nothing else owns dst.
// Restoring between encryption modes is not possible through a backup — that is
// Export/Import's job, because the backup is the encrypted on-disk image.
func RestoreBackup(ctx context.Context, src, dst, password string, opts *Options, rest RestoreOptions) (BackupInfo, error) {
	var info BackupInfo
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return info, err
	}
	if src == "" {
		return info, fmt.Errorf("tempest: restore backup: %w: src is required", ErrInvalidOptions)
	}
	if dst == "" {
		return info, fmt.Errorf("tempest: restore backup: %w: dst is required", ErrInvalidOptions)
	}
	if password == "" {
		return info, fmt.Errorf("tempest: restore backup: %w: password is required", ErrInvalidPassword)
	}

	// Prove the password, flags, every sub-store marker and the manifest
	// checksum before dst is touched.
	verified, err := VerifyBackup(ctx, src, password, opts)
	if err != nil {
		return info, fmt.Errorf("tempest: restore backup: %w", err)
	}

	if !rest.Overwrite {
		if _, err := os.Stat(dst); err == nil {
			return info, fmt.Errorf("tempest: restore backup: %w: %s already exists", os.ErrExist, dst)
		} else if !errors.Is(err, os.ErrNotExist) {
			return info, fmt.Errorf("tempest: restore backup: %w", err)
		}
	}

	in, err := os.Open(src)
	if err != nil {
		return info, fmt.Errorf("tempest: restore backup: %w", err)
	}
	defer func() { _ = in.Close() }()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tempest-restore-*")
	if err != nil {
		return info, fmt.Errorf("tempest: restore to %q: %w", dst, err)
	}
	tmpPath := tmp.Name()
	discard := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	hasher := sha256.New()
	counter := &countingWriter{w: io.MultiWriter(tmp, hasher)}
	if _, err := io.Copy(counter, ctxReader{ctx: ctx, r: in}); err != nil {
		discard()
		return info, fmt.Errorf("tempest: restore to %q: %w", dst, err)
	}
	sum := hex.EncodeToString(hasher.Sum(nil))
	if counter.n != verified.Size || sum != verified.SHA256 {
		discard()
		return info, fmt.Errorf("tempest: restore to %q: %w: source changed during the restore", dst, ErrInvalidBackup)
	}
	if err := tmp.Sync(); err != nil {
		discard()
		return info, fmt.Errorf("tempest: restore to %q: sync: %w", dst, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return info, fmt.Errorf("tempest: restore to %q: close: %w", dst, err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(tmpPath)
		return info, fmt.Errorf("tempest: restore to %q: %w", dst, err)
	}

	return BackupInfo{
		Path:      dst,
		Size:      counter.n,
		SHA256:    sum,
		CreatedAt: time.Now().UTC(),
		Flags:     verified.Flags,
		Version:   record.Version,
	}, nil
}

// ctxReader aborts a copy when the context is cancelled.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (cr ctxReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	return cr.r.Read(p)
}
