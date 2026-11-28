package fstree

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"time"

	bolt "go.etcd.io/bbolt"
)

// SnapshotOptions configures CreateSnapshot.
type SnapshotOptions struct {
	// Name is a caller label for the snapshot.
	Name string
	// TTL, when positive, records an expiry instant that PruneSnapshots may
	// reclaim. A zero TTL keeps the snapshot until it is dropped explicitly.
	TTL time.Duration
	// From names the snapshot this one continues, for lineage. Content is shared
	// by hash across the whole filesystem, so a snapshot never depends on its
	// predecessor to be readable.
	From string
}

// RestoreOptions configures RestoreSnapshot.
type RestoreOptions struct {
	// SnapshotCurrent takes a snapshot of the live state before restoring, so the
	// restore can be undone.
	SnapshotCurrent bool
}

// fsBucketFor returns the bucket of one named filesystem in tx, with the store's
// content layout attached: the content-addressed chunks (and therefore snapshots)
// live in that state.
func (s *Store) fsBucketFor(tx *bolt.Tx, fsName string) (*fsBucket, error) {
	parts := make([]string, 0, len(s.root)+1)
	for _, part := range s.root {
		parts = append(parts, string(part))
	}
	if fsName != "" {
		parts = append(parts, fsName)
	}
	bb, err := openBucketParts(tx, parts)
	if err != nil {
		return nil, err
	}
	b := newFsBucket(bb)
	if b == nil {
		return nil, os.ErrNotExist
	}
	b.enc = s.encState()
	return b, nil
}

// newSnapshotID returns a snapshot id that sorts by creation time: the big-endian
// Unix nanosecond followed by four random bytes.
func newSnapshotID(now time.Time) (string, error) {
	var buf [12]byte
	binary.BigEndian.PutUint64(buf[:8], uint64(now.UnixNano()))
	if _, err := rand.Read(buf[8:]); err != nil {
		return "", fmt.Errorf("fstree: generate snapshot id: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

// CreateSnapshot takes a durable snapshot of one named filesystem. The snapshot
// copies the inode records, the symlink targets and the ordered content hashes of
// every entry and pins the chunks they reference, so it keeps reading after the
// live files change. It survives a restart and costs a hash list per file, not a
// copy of the content.
//
// With opts.From set the lineage is recorded; because content is addressed by
// hash, a snapshot shares every chunk it has in common with the filesystem and
// with its predecessors.
func (s *Store) CreateSnapshot(ctx context.Context, fsName string, opts SnapshotOptions) (SnapshotInfo, error) {
	if ctx == nil {
		return SnapshotInfo{}, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return SnapshotInfo{}, err
	}
	if s == nil || s.db == nil {
		return SnapshotInfo{}, ErrNilParam
	}
	if err := validateBucketName(fsName); err != nil {
		return SnapshotInfo{}, err
	}

	now := time.Now()
	id, err := newSnapshotID(now)
	if err != nil {
		return SnapshotInfo{}, err
	}
	m := snapshotManifest{Name: opts.Name, From: opts.From, CreatedAt: now.UnixNano()}
	if opts.TTL > 0 {
		m.ExpiresAt = now.Add(opts.TTL).UnixNano()
	}

	var written snapshotManifest
	if err := s.update(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		b, err := s.fsBucketFor(tx, fsName)
		if err != nil {
			return err
		}
		if opts.From != "" {
			if _, found, err := b.snapshotManifestByID(opts.From); err != nil {
				return err
			} else if !found {
				return fmt.Errorf("%w: snapshot %q", os.ErrNotExist, opts.From)
			}
		}
		written, err = b.writeSnapshot(id, m)
		return err
	}); err != nil {
		return SnapshotInfo{}, err
	}
	return written.info(), nil
}

// Snapshots lists the durable snapshots of one filesystem, oldest first.
func (s *Store) Snapshots(ctx context.Context, fsName string) ([]SnapshotInfo, error) {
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
	var out []SnapshotInfo
	if err := s.view(func(tx *bolt.Tx) error {
		b, err := s.fsBucketFor(tx, fsName)
		if err != nil {
			return err
		}
		out, err = b.snapshotList()
		return err
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// RestoreSnapshot puts a filesystem back into the state of one snapshot: the inode
// records, the symlink targets, the directory index and the content the snapshot
// pinned. The live filesystem's chunk references are released and the snapshot's
// are taken again, so the counts stay exact, and no other filesystem is touched.
//
// A restore rewrites the live tree, so run it on a quiesced filesystem (no
// concurrent writers). With opts.SnapshotCurrent the live state is snapshotted
// first, which makes the restore undoable.
func (s *Store) RestoreSnapshot(ctx context.Context, fsName, snapID string, opts RestoreOptions) error {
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

	restored := map[uint64]struct{}{}
	err := s.update(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		b, err := s.fsBucketFor(tx, fsName)
		if err != nil {
			return err
		}
		snap, err := b.snapshotBucket(snapID)
		if err != nil {
			return err
		}
		if opts.SnapshotCurrent {
			now := time.Now()
			preID, err := newSnapshotID(now)
			if err != nil {
				return err
			}
			if _, err := b.writeSnapshot(preID, snapshotManifest{
				Name:      "pre-restore",
				From:      snapID,
				CreatedAt: now.UnixNano(),
			}); err != nil {
				return err
			}
		}
		return restoreFromSnapshot(b, snap, restored)
	})
	if err != nil {
		return err
	}

	// A filesystem handle the store still tracks caches inodes; drop the restored
	// ones so the next read sees the restored tree.
	if fs := s.trackedFS(fsName); fs != nil && fs.cache != nil {
		for ino := range restored {
			fs.cache.Invalidate(ino)
		}
		fs.cache.Invalidate(fs.rootIno)
	}
	return nil
}

// snapshotBucket returns the bucket of one snapshot, or os.ErrNotExist.
func (b *fsBucket) snapshotBucket(id string) (*bolt.Bucket, error) {
	sb, err := b.snapshotsBucket(false)
	if err != nil {
		return nil, err
	}
	if sb == nil {
		return nil, fmt.Errorf("%w: snapshot %q", os.ErrNotExist, id)
	}
	snap := sb.Bucket([]byte(id))
	if snap == nil {
		return nil, fmt.Errorf("%w: snapshot %q", os.ErrNotExist, id)
	}
	return snap, nil
}

// restoreFromSnapshot replaces the live inode, symlink, content-hash and directory
// index state with the snapshot's, keeping the chunk reference counts exact.
func restoreFromSnapshot(b *fsBucket, snap *bolt.Bucket, restored map[uint64]struct{}) error {
	// 1. Release the live references: a chunk the snapshot also pins keeps the
	// snapshot's reference.
	if err := releaseLiveChunks(b); err != nil {
		return err
	}

	// 2. Clear the live tree. The inodes, symlinks, whole-blob content, directory
	// index and content hashes are rebuilt from the snapshot below.
	for _, target := range []*bolt.Bucket{b.inodes, b.symlinks, b.data, b.dirents, b.chunkmap} {
		if target == nil {
			continue
		}
		if err := clearBucket(target); err != nil {
			return err
		}
	}

	// 3. Copy the inode records back. The stored bytes are exactly what the
	// filesystem had, so a restore is byte-preserving; only the inode numbers are
	// collected, to drop any cached copy of them.
	if inodesB := snap.Bucket([]byte(snapshotInodesBucket)); inodesB != nil {
		cursor := inodesB.Cursor()
		for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
			if v == nil {
				continue
			}
			if err := b.inodes.Put(append([]byte(nil), k...), append([]byte(nil), v...)); err != nil {
				return err
			}
			restored[b2i(k)] = struct{}{}
		}
	}

	// 3b. Copy the directory index back: a directory inode keeps no children of its
	// own, so without it the restored tree has no listings.
	if direntsB := snap.Bucket([]byte(snapshotDirentsBucket)); direntsB != nil && b.dirents != nil {
		cursor := direntsB.Cursor()
		for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
			if v == nil {
				continue
			}
			if err := b.dirents.Put(append([]byte(nil), k...), append([]byte(nil), v...)); err != nil {
				return err
			}
		}
	}

	// 4. Restore the symlink targets.
	if symlinksB := snap.Bucket([]byte(snapshotSymlinksBucket)); symlinksB != nil && b.symlinks != nil {
		cursor := symlinksB.Cursor()
		for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
			if v == nil {
				continue
			}
			if err := b.symlinks.Put(append([]byte(nil), k...), append([]byte(nil), v...)); err != nil {
				return err
			}
		}
	}

	// 5. Restore the content hash lists and take a live reference on every chunk the
	// restored files use.
	if b.chunkmap == nil {
		return nil
	}
	chunksB := snap.Bucket([]byte(snapshotChunksBucket))
	if chunksB == nil {
		return nil
	}
	cursor := chunksB.Cursor()
	for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
		if v == nil {
			continue
		}
		if err := b.chunkmap.Put(append([]byte(nil), k...), append([]byte(nil), v...)); err != nil {
			return err
		}
		hashes, err := b.snapshotChunkHashes(snap, b2i(k))
		if err != nil {
			return err
		}
		for _, hash := range hashes {
			if hash == ([32]byte{}) {
				continue
			}
			if err := b.bumpChunkRef(hash, 1); err != nil {
				return err
			}
		}
	}
	return nil
}

// releaseLiveChunks drops the filesystem's own reference to every chunk its live
// files use. Snapshot references are untouched, so a chunk is only removed when
// nothing else needs it.
func releaseLiveChunks(b *fsBucket) error {
	if b.chunkmap == nil {
		return nil
	}
	cursor := b.chunkmap.Cursor()
	for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
		if v == nil {
			continue
		}
		plain, err := b.enc.openMetadata(v)
		if err != nil {
			return err
		}
		hashes, err := decodeChunkHashes(plain)
		if err != nil {
			return err
		}
		for _, hash := range hashes {
			if hash == ([32]byte{}) {
				continue
			}
			if err := b.bumpChunkRef(hash, -1); err != nil {
				return err
			}
		}
	}
	return nil
}

// clearBucket deletes every entry of a bucket, leaving the bucket itself.
func clearBucket(b *bolt.Bucket) error {
	var keys [][]byte
	cursor := b.Cursor()
	for k, _ := cursor.First(); k != nil; k, _ = cursor.Next() {
		keys = append(keys, append([]byte(nil), k...))
	}
	for _, k := range keys {
		if b.Bucket(k) != nil {
			if err := b.DeleteBucket(k); err != nil {
				return err
			}
			continue
		}
		if err := b.Delete(k); err != nil {
			return err
		}
	}
	return nil
}
