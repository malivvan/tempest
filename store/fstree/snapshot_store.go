package fstree

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	bolt "go.etcd.io/bbolt"
)

// Durable snapshots are named point-in-time copies of a filesystem that survive a
// restart: one bucket per snapshot holding the inode records, the symlink targets
// and the ordered content hashes of every file, so the snapshot keeps reading
// after the live files move on. They share the filesystem's content-addressed
// chunk store, which is why a snapshot costs hashes rather than a copy of the
// content, and a chunk is dropped only once neither the live files nor any
// snapshot refers to it.
const (
	// snapshotsBucketName is the child bucket holding one sub-bucket per snapshot.
	// It is created on demand and is not part of the required bucket set, so a
	// filesystem without snapshots keeps its exact previous layout.
	snapshotsBucketName = "snapshots"

	// snapshotManifestVersion is the persisted manifest revision.
	snapshotManifestVersion = 1

	// snapshotMetaKey holds the encoded manifest inside a snapshot bucket.
	snapshotMetaKey = "meta"

	// snapshotInodesBucket holds the inode records of the snapshot.
	snapshotInodesBucket = "inodes"

	// snapshotChunksBucket holds the ordered content hashes per inode.
	snapshotChunksBucket = "chunks"

	// snapshotSymlinksBucket holds the symlink targets, which live outside the
	// inode records.
	snapshotSymlinksBucket = "symlinks"

	// snapshotDirentsBucket holds the directory index. A directory inode records
	// no children in its blob (they live in the dirents bucket), so a snapshot
	// without this bucket would restore an unreadable tree.
	snapshotDirentsBucket = "dirents"

	// FormatVersionSnapshots is written when a filesystem carries durable
	// snapshots. An older build refuses it instead of restoring an empty
	// filesystem.
	FormatVersionSnapshots uint64 = 3
)

// ErrSnapshotUnsupported reports a snapshot request on a filesystem whose content
// layout cannot support one. Snapshots pin content by hash, which needs the
// content-addressed layout (Config.Dedup).
var ErrSnapshotUnsupported = fmt.Errorf("fstree: durable snapshots need Config.Dedup")

// SnapshotInfo describes one durable snapshot of a filesystem.
type SnapshotInfo struct {
	// ID is the snapshot identifier; it sorts by creation time.
	ID string
	// Name is the caller's label, if any.
	Name string
	// From is the snapshot this one was taken from, if any. Content is shared by
	// hash across the whole filesystem, so From is lineage, not a dependency.
	From string
	// CreatedAt is when the snapshot was taken.
	CreatedAt time.Time
	// ExpiresAt is when the snapshot may be reclaimed; zero means never.
	ExpiresAt time.Time
	// Inodes is how many inode records the snapshot holds.
	Inodes int
	// Chunks is how many chunk references it pinned.
	Chunks int
}

// snapshotManifest is the persisted form of SnapshotInfo.
type snapshotManifest struct {
	Version   int    `json:"version"`
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	From      string `json:"from,omitempty"`
	CreatedAt int64  `json:"created_at"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	Inodes    int    `json:"inodes"`
	Chunks    int    `json:"chunks"`
}

// info converts a manifest to its public form.
func (m snapshotManifest) info() SnapshotInfo {
	info := SnapshotInfo{
		ID:        m.ID,
		Name:      m.Name,
		From:      m.From,
		Inodes:    m.Inodes,
		Chunks:    m.Chunks,
		CreatedAt: time.Unix(0, m.CreatedAt),
	}
	if m.ExpiresAt > 0 {
		info.ExpiresAt = time.Unix(0, m.ExpiresAt)
	}
	return info
}

// snapshotsBucket returns the snapshots bucket, creating it when asked.
func (b *fsBucket) snapshotsBucket(create bool) (*bolt.Bucket, error) {
	if b == nil || b.parent == nil {
		return nil, ErrSnapshotUnsupported
	}
	if !create {
		return b.parent.Bucket([]byte(snapshotsBucketName)), nil
	}
	return b.parent.CreateBucketIfNotExists([]byte(snapshotsBucketName))
}

// encodeChunkHashes packs an ordered content-hash list.
func encodeChunkHashes(hashes [][32]byte) []byte {
	out := make([]byte, 8+len(hashes)*32)
	binary.BigEndian.PutUint64(out[:8], uint64(len(hashes)))
	for i, h := range hashes {
		copy(out[8+i*32:8+(i+1)*32], h[:])
	}
	return out
}

// decodeChunkHashes unpacks an ordered content-hash list.
func decodeChunkHashes(plain []byte) ([][32]byte, error) {
	if len(plain) < 8 {
		return nil, fmt.Errorf("fstree: corrupt snapshot chunk list")
	}
	count := binary.BigEndian.Uint64(plain[:8])
	if uint64(len(plain)-8) != count*32 {
		return nil, fmt.Errorf("fstree: corrupt snapshot chunk list: %d hashes in %d bytes", count, len(plain)-8)
	}
	list := make([][32]byte, count)
	for i := range list {
		copy(list[i][:], plain[8+i*32:8+(i+1)*32])
	}
	return list, nil
}

// putSnapshotManifest writes the manifest of one snapshot.
func (b *fsBucket) putSnapshotManifest(snap *bolt.Bucket, m snapshotManifest) error {
	m.Version = snapshotManifestVersion
	raw, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("fstree: encode snapshot manifest: %w", err)
	}
	sealed, err := b.enc.sealMetadata(raw)
	if err != nil {
		return err
	}
	return snap.Put([]byte(snapshotMetaKey), sealed)
}

// readSnapshotManifest reads one snapshot's manifest.
func (b *fsBucket) readSnapshotManifest(snap *bolt.Bucket) (snapshotManifest, error) {
	var m snapshotManifest
	raw := snap.Get([]byte(snapshotMetaKey))
	if raw == nil {
		return m, fmt.Errorf("%w: snapshot without a manifest", ErrSnapshotUnsupported)
	}
	plain, err := b.enc.openMetadata(raw)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(plain, &m); err != nil {
		return m, fmt.Errorf("fstree: decode snapshot manifest: %w", err)
	}
	if m.Version != snapshotManifestVersion {
		return m, fmt.Errorf("%w: snapshot manifest version %d, this build reads %d",
			ErrIncompatibleVersion, m.Version, snapshotManifestVersion)
	}
	return m, nil
}

// ensureSnapshotFormat raises the filesystem revision the first time a snapshot is
// written, so a build without snapshot support refuses the filesystem instead of
// restoring an empty one.
func (b *fsBucket) ensureSnapshotFormat() error {
	if !b.state.Writable() {
		return nil
	}
	raw := b.state.Get([]byte(formatVersionKey))
	if len(raw) == 8 && binary.BigEndian.Uint64(raw) >= FormatVersionSnapshots {
		return nil
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], FormatVersionSnapshots)
	return b.state.Put([]byte(formatVersionKey), buf[:])
}

// writeSnapshot copies the live inodes, symlink targets and ordered content hashes
// into a new snapshot bucket and pins every chunk it references. The caller
// supplies the manifest fields it knows; the counts and version are filled in here.
func (b *fsBucket) writeSnapshot(id string, m snapshotManifest) (snapshotManifest, error) {
	if !b.dedupEnabled() {
		return m, ErrSnapshotUnsupported
	}
	if err := validateBucketName(id); err != nil {
		return m, err
	}
	sb, err := b.snapshotsBucket(true)
	if err != nil {
		return m, err
	}
	snap, err := sb.CreateBucketIfNotExists([]byte(id))
	if err != nil {
		return m, err
	}
	inodesB, err := snap.CreateBucketIfNotExists([]byte(snapshotInodesBucket))
	if err != nil {
		return m, err
	}
	chunksB, err := snap.CreateBucketIfNotExists([]byte(snapshotChunksBucket))
	if err != nil {
		return m, err
	}
	symlinksB, err := snap.CreateBucketIfNotExists([]byte(snapshotSymlinksBucket))
	if err != nil {
		return m, err
	}
	direntsB, err := snap.CreateBucketIfNotExists([]byte(snapshotDirentsBucket))
	if err != nil {
		return m, err
	}
	if b.dirents != nil {
		dirCursor := b.dirents.Cursor()
		for k, v := dirCursor.First(); k != nil; k, v = dirCursor.Next() {
			if v == nil {
				continue
			}
			if err := direntsB.Put(append([]byte(nil), k...), append([]byte(nil), v...)); err != nil {
				return m, err
			}
		}
	}

	var inodeCount, chunkCount int
	cursor := b.inodes.Cursor()
	for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
		if v == nil {
			continue
		}
		if err := inodesB.Put(append([]byte(nil), k...), append([]byte(nil), v...)); err != nil {
			return m, err
		}
		inodeCount++

		hashes, err := b.readChunkList(b2i(k))
		if err != nil {
			return m, err
		}
		if len(hashes) == 0 {
			continue
		}
		sealed, err := b.enc.sealMetadata(encodeChunkHashes(hashes))
		if err != nil {
			return m, err
		}
		if err := chunksB.Put(append([]byte(nil), k...), sealed); err != nil {
			return m, err
		}
		for _, hash := range hashes {
			if hash == ([32]byte{}) {
				continue
			}
			if err := b.bumpChunkRef(hash, 1); err != nil {
				return m, err
			}
			chunkCount++
		}
	}

	if b.symlinks != nil {
		symCursor := b.symlinks.Cursor()
		for k, v := symCursor.First(); k != nil; k, v = symCursor.Next() {
			if v == nil {
				continue
			}
			if err := symlinksB.Put(append([]byte(nil), k...), append([]byte(nil), v...)); err != nil {
				return m, err
			}
		}
	}

	m.ID = id
	m.Inodes = inodeCount
	m.Chunks = chunkCount
	if err := b.putSnapshotManifest(snap, m); err != nil {
		return m, err
	}
	if err := b.ensureSnapshotFormat(); err != nil {
		return m, err
	}
	return m, nil
}

// snapshotChunkHashes returns the content hashes a snapshot recorded for one inode.
func (b *fsBucket) snapshotChunkHashes(snap *bolt.Bucket, ino uint64) ([][32]byte, error) {
	chunksB := snap.Bucket([]byte(snapshotChunksBucket))
	if chunksB == nil {
		return nil, nil
	}
	raw := chunksB.Get(i2b(ino))
	if raw == nil {
		return nil, nil
	}
	plain, err := b.enc.openMetadata(raw)
	if err != nil {
		return nil, err
	}
	return decodeChunkHashes(plain)
}

// dropSnapshot releases the chunk references a snapshot pinned and deletes it. A
// chunk another snapshot or the live filesystem still references survives.
func (b *fsBucket) dropSnapshot(id string) error {
	sb, err := b.snapshotsBucket(false)
	if err != nil || sb == nil {
		return err
	}
	snap := sb.Bucket([]byte(id))
	if snap == nil {
		return nil
	}
	if chunksB := snap.Bucket([]byte(snapshotChunksBucket)); chunksB != nil {
		cursor := chunksB.Cursor()
		for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
			if v == nil {
				continue
			}
			hashes, err := b.snapshotChunkHashes(snap, b2i(k))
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
	}
	return sb.DeleteBucket([]byte(id))
}

// snapshotList returns every manifest, ordered by creation time and then id.
func (b *fsBucket) snapshotList() ([]SnapshotInfo, error) {
	sb, err := b.snapshotsBucket(false)
	if err != nil || sb == nil {
		return nil, err
	}
	var out []SnapshotInfo
	cursor := sb.Cursor()
	for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
		if v != nil {
			continue
		}
		snap := sb.Bucket(k)
		if snap == nil {
			continue
		}
		m, err := b.readSnapshotManifest(snap)
		if err != nil {
			return nil, err
		}
		out = append(out, m.info())
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// snapshotManifestByID reads one snapshot's manifest.
func (b *fsBucket) snapshotManifestByID(id string) (snapshotManifest, bool, error) {
	var m snapshotManifest
	sb, err := b.snapshotsBucket(false)
	if err != nil || sb == nil {
		return m, false, err
	}
	snap := sb.Bucket([]byte(id))
	if snap == nil {
		return m, false, nil
	}
	m, err = b.readSnapshotManifest(snap)
	if err != nil {
		return m, false, err
	}
	return m, true, nil
}
