package fstree

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// FileVersion is one recorded version of a path, as a snapshot saw it.
type FileVersion struct {
	// SnapshotID is the snapshot that recorded this version.
	SnapshotID string
	// Name is the snapshot's label, if any.
	Name string
	// CreatedAt is when that snapshot was taken.
	CreatedAt time.Time
	// Ino is the inode the path resolved to in the snapshot.
	Ino uint64
	// Size is the file size in bytes.
	Size int64
	// Mode is the recorded file mode.
	Mode os.FileMode
	// Mtime is the recorded modification time.
	Mtime time.Time
	// Hash identifies the content: the SHA-256 of the ordered chunk hashes, so two
	// versions with the same bytes share a hash and an empty file has the hash of
	// no chunks.
	Hash [32]byte
}

// FileHistory reports the versions of one path across the durable snapshots of the
// filesystem, newest snapshot first. limit caps the result; a non-positive limit
// returns every version.
//
// A path that a snapshot does not contain is skipped rather than reported as
// missing, so a rename shows up as history for each name it had. The history is
// per snapshot, not per write: versions are only recorded when a snapshot is
// taken.
func (fs *FS) FileHistory(ctx context.Context, name string, limit int) ([]FileVersion, error) {
	if ctx == nil {
		return nil, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fs == nil || fs.db == nil {
		return nil, ErrNilParam
	}
	clean, err := cleanPath(name)
	if err != nil {
		return nil, err
	}

	var out []FileVersion
	run := func(tx *bolt.Tx) error {
		b, err := fs.openFsBucket(tx)
		if err != nil {
			return err
		}
		if b == nil {
			return os.ErrNotExist
		}
		snaps, err := b.snapshotList()
		if err != nil {
			return err
		}
		for i := len(snaps) - 1; i >= 0; i-- {
			if err := ctx.Err(); err != nil {
				return err
			}
			info := snaps[i]
			snap, err := b.snapshotBucket(info.ID)
			if err != nil {
				continue
			}
			version, found, err := snapshotVersion(b, snap, info, fs.rootIno, clean)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			out = append(out, version)
			if limit > 0 && len(out) == limit {
				break
			}
		}
		return nil
	}
	if fs.tx != nil {
		err = run(fs.tx)
	} else {
		err = fs.db.View(run)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// cleanPath validates and cleans a filesystem path for a history lookup.
func cleanPath(name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("%w: empty path", os.ErrInvalid)
	}
	if strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("%w: path contains a NUL byte", os.ErrInvalid)
	}
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	clean := path.Clean(name)
	if strings.Contains(clean, "..") {
		return "", fmt.Errorf("%w: path escapes the filesystem root", os.ErrInvalid)
	}
	return clean, nil
}

// snapshotVersion resolves one path inside a snapshot and reads its metadata.
func snapshotVersion(b *fsBucket, snap *bolt.Bucket, info SnapshotInfo, rootIno uint64, name string) (FileVersion, bool, error) {
	version := FileVersion{SnapshotID: info.ID, Name: info.Name, CreatedAt: info.CreatedAt}
	if name == "/" {
		return version, false, nil
	}

	inodesB := snap.Bucket([]byte(snapshotInodesBucket))
	if inodesB == nil {
		return version, false, nil
	}
	direntsB := snap.Bucket([]byte(snapshotDirentsBucket))

	ino := rootIno
	for _, part := range strings.Split(strings.TrimPrefix(name, "/"), "/") {
		if part == "" {
			continue
		}
		if direntsB == nil {
			return version, false, nil
		}
		child := direntsB.Get(dirKey(ino, part))
		if child == nil {
			return version, false, nil
		}
		ino = b2i(child)
	}

	raw := inodesB.Get(i2b(ino))
	if raw == nil {
		return version, false, nil
	}
	plain, err := b.enc.openMetadata(raw)
	if err != nil {
		return version, false, err
	}
	node := &iNode{}
	if err := decodeInode(plain, node); err != nil {
		return version, false, fmt.Errorf("fstree: decode snapshot inode %d: %w", ino, err)
	}

	hashes, err := b.snapshotChunkHashes(snap, ino)
	if err != nil {
		return version, false, err
	}
	sum := sha256.New()
	var count [8]byte
	putU64(count[:], uint64(len(hashes)))
	_, _ = sum.Write(count[:])
	for _, hash := range hashes {
		_, _ = sum.Write(hash[:])
	}
	copy(version.Hash[:], sum.Sum(nil))

	version.Ino = ino
	version.Size = node.Size
	version.Mode = node.Mode
	version.Mtime = node.mtime
	return version, true, nil
}

// putU64 writes a big-endian uint64 into dst.
func putU64(dst []byte, v uint64) {
	for i := 0; i < 8; i++ {
		dst[i] = byte(v >> (8 * (7 - i)))
	}
}

// PruneSnapshots removes the snapshots of one filesystem whose expiry instant is
// at or before now, and reports how many it dropped. Dropping a snapshot releases
// the chunk references it pinned; a chunk the live files or another snapshot still
// uses survives, so pruning never damages current data or a retained snapshot.
//
// The pruned snapshot ids are returned so a caller can log or ledger them.
func (s *Store) PruneSnapshots(ctx context.Context, fsName string, now time.Time) ([]string, error) {
	if ctx == nil {
		return nil, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil || s.db == nil {
		return nil, ErrNilParam
	}
	if err := validateBucketName(fsName); err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = time.Now()
	}

	var dropped []string
	if err := s.update(func(tx *bolt.Tx) error {
		b, err := s.fsBucketFor(tx, fsName)
		if err != nil {
			return err
		}
		snaps, err := b.snapshotList()
		if err != nil {
			return err
		}
		for _, info := range snaps {
			if err := ctx.Err(); err != nil {
				return err
			}
			if info.ExpiresAt.IsZero() || info.ExpiresAt.After(now) {
				continue
			}
			if err := b.dropSnapshot(info.ID); err != nil {
				return err
			}
			dropped = append(dropped, info.ID)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return dropped, nil
}

// DeleteSnapshot drops one snapshot of a filesystem explicitly, releasing the
// chunk references it held. The live filesystem and other snapshots are not
// affected.
func (s *Store) DeleteSnapshot(ctx context.Context, fsName, snapID string) error {
	if ctx == nil {
		return ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || s.db == nil {
		return ErrNilParam
	}
	if err := validateBucketName(fsName); err != nil {
		return err
	}
	if snapID == "" {
		return fmt.Errorf("%w: empty snapshot id", ErrNilParam)
	}
	return s.update(func(tx *bolt.Tx) error {
		b, err := s.fsBucketFor(tx, fsName)
		if err != nil {
			return err
		}
		if _, found, err := b.snapshotManifestByID(snapID); err != nil {
			return err
		} else if !found {
			return fmt.Errorf("%w: snapshot %q", os.ErrNotExist, snapID)
		}
		return b.dropSnapshot(snapID)
	})
}
