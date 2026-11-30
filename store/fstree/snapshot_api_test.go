package fstree

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/malivvan/tempest/internal/testify/require"
	bolt "go.etcd.io/bbolt"
)

// snapshotTestStore opens a dedup-enabled store, which is what durable snapshots
// need.
func snapshotTestStore(t *testing.T) (*Store, *bolt.DB) {
	t.Helper()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "snap.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bdb.Close() })
	s, err := Open(context.Background(), bdb, Config{Secret: bytes.Repeat([]byte{7}, 32), Dedup: true})
	require.NoError(t, err)
	return s, bdb
}

// writeSnapshotFile writes content to a path in a filesystem.
func writeSnapshotFile(t *testing.T, fs *FS, path, content string) {
	t.Helper()
	f, err := fs.Create(path)
	require.NoError(t, err)
	_, err = f.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

// TestSnapshotSurvivesReopenAndRestores pins the durable snapshot contract: a
// snapshot outlives the writes that follow it, survives a restart and a restore
// brings the old state back.
func TestSnapshotSurvivesReopenAndRestores(t *testing.T) {
	ctx := context.Background()
	s, bdb := snapshotTestStore(t)

	fs, err := s.Open("docs")
	require.NoError(t, err)
	writeSnapshotFile(t, fs, "/note.txt", "v1")

	info, err := s.CreateSnapshot(ctx, "docs", SnapshotOptions{Name: "first"})
	require.NoError(t, err)
	require.NotEmpty(t, info.ID)
	require.Equal(t, "first", info.Name)
	require.False(t, info.CreatedAt.IsZero())
	require.Positive(t, info.Inodes)
	require.Positive(t, info.Chunks)

	fs, err = s.Open("docs")
	require.NoError(t, err)
	writeSnapshotFile(t, fs, "/note.txt", "v2")
	content, err := fs.ReadFile("/note.txt")
	require.NoError(t, err)
	require.Equal(t, "v2", string(content))

	// The snapshot list survives a reopen: close the handle, open it again.
	dbPath := bdb.Path()
	require.NoError(t, bdb.Close())
	reopened, err := bolt.Open(dbPath, 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()
	s, err = Open(ctx, reopened, Config{Secret: bytes.Repeat([]byte{7}, 32), Dedup: true})
	require.NoError(t, err)

	listed, err := s.Snapshots(ctx, "docs")
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, info.ID, listed[0].ID)

	require.NoError(t, s.RestoreSnapshot(ctx, "docs", info.ID, RestoreOptions{}))

	restored, err := s.Open("docs")
	require.NoError(t, err)
	content, err = restored.ReadFile("/note.txt")
	require.NoError(t, err)
	require.Equal(t, "v1", string(content), "the restore brings the snapshotted content back")
}

// TestIncrementalStoresNoDuplicateChunks pins chunk sharing: two snapshots of the
// same content reference one chunk, so a second snapshot costs hashes, not content.
func TestIncrementalStoresNoDuplicateChunks(t *testing.T) {
	ctx := context.Background()
	s, bdb := snapshotTestStore(t)

	fs, err := s.Open("docs")
	require.NoError(t, err)
	writeSnapshotFile(t, fs, "/a.txt", "same-content")

	first, err := s.CreateSnapshot(ctx, "docs", SnapshotOptions{Name: "one"})
	require.NoError(t, err)
	second, err := s.CreateSnapshot(ctx, "docs", SnapshotOptions{Name: "two", From: first.ID})
	require.NoError(t, err)
	require.Equal(t, first.ID, second.From)

	// One content chunk, referenced by the live file and both snapshots.
	var chunks int
	var totalRefs uint64
	require.NoError(t, bdb.View(func(tx *bolt.Tx) error {
		fsB := tx.Bucket([]byte("docs"))
		require.NotNil(t, fsB)
		if b := fsB.Bucket([]byte("chunks")); b != nil {
			chunks = b.Stats().KeyN
		}
		return fsB.Bucket([]byte("chunkrefs")).ForEach(func(_, v []byte) error {
			if len(v) == 8 {
				totalRefs += uint64(v[7])
			}
			return nil
		})
	}))
	require.Equal(t, 1, chunks, "the content is stored once")
	require.GreaterOrEqual(t, totalRefs, uint64(3), "the live file and both snapshots reference it")
}

// TestRestoreDoesNotDisturbOtherFS pins the blast radius: restoring one filesystem
// leaves the other alone, and a pre-restore snapshot makes the restore undoable.
func TestRestoreDoesNotDisturbOtherFS(t *testing.T) {
	ctx := context.Background()
	s, _ := snapshotTestStore(t)

	docs, err := s.Open("docs")
	require.NoError(t, err)
	writeSnapshotFile(t, docs, "/doc.txt", "docs-v1")
	media, err := s.Open("media")
	require.NoError(t, err)
	writeSnapshotFile(t, media, "/pic.bin", "media-v1")

	info, err := s.CreateSnapshot(ctx, "docs", SnapshotOptions{})
	require.NoError(t, err)
	docs, err = s.Open("docs")
	require.NoError(t, err)
	writeSnapshotFile(t, docs, "/doc.txt", "docs-v2")

	require.NoError(t, s.RestoreSnapshot(ctx, "docs", info.ID, RestoreOptions{SnapshotCurrent: true}))

	restored, err := s.Open("docs")
	require.NoError(t, err)
	content, err := restored.ReadFile("/doc.txt")
	require.NoError(t, err)
	require.Equal(t, "docs-v1", string(content))

	untouched, err := s.Open("media")
	require.NoError(t, err)
	content, err = untouched.ReadFile("/pic.bin")
	require.NoError(t, err)
	require.Equal(t, "media-v1", string(content))

	listed, err := s.Snapshots(ctx, "docs")
	require.NoError(t, err)
	require.Len(t, listed, 2, "the pre-restore snapshot was taken")
}

// TestSnapshotRejectsUnsupportedLayout pins the fail-closed path: a filesystem
// without content-addressed chunks cannot take a snapshot.
func TestSnapshotRejectsUnsupportedLayout(t *testing.T) {
	ctx := context.Background()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "plain.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	defer func() { _ = bdb.Close() }()
	s, err := Open(ctx, bdb, Config{})
	require.NoError(t, err)
	_, err = s.Open("docs")
	require.NoError(t, err)

	_, err = s.CreateSnapshot(ctx, "docs", SnapshotOptions{})
	require.ErrorIs(t, err, ErrSnapshotUnsupported)
}

// TestFileHistoryOrder pins the history: one version per snapshot that contained
// the path, newest first, each identified by its content.
func TestFileHistoryOrder(t *testing.T) {
	ctx := context.Background()
	s, _ := snapshotTestStore(t)

	fs, err := s.Open("docs")
	require.NoError(t, err)
	writeSnapshotFile(t, fs, "/f.txt", "v1")
	first, err := s.CreateSnapshot(ctx, "docs", SnapshotOptions{Name: "one"})
	require.NoError(t, err)

	fs, err = s.Open("docs")
	require.NoError(t, err)
	writeSnapshotFile(t, fs, "/f.txt", "v2-longer")
	second, err := s.CreateSnapshot(ctx, "docs", SnapshotOptions{Name: "two"})
	require.NoError(t, err)

	fs, err = s.Open("docs")
	require.NoError(t, err)
	// A path that only the last state has is not history for the older snapshots.
	writeSnapshotFile(t, fs, "/later.txt", "only-later")

	history, err := fs.FileHistory(ctx, "/f.txt", 0)
	require.NoError(t, err)
	require.Len(t, history, 2, "one version per snapshot that has the path")
	require.Equal(t, second.ID, history[0].SnapshotID, "newest first")
	require.Equal(t, first.ID, history[1].SnapshotID)
	require.Equal(t, int64(len("v2-longer")), history[0].Size)
	require.Equal(t, int64(len("v1")), history[1].Size)
	require.NotEqual(t, history[0].Hash, history[1].Hash, "the content changed")

	// The limit is honoured, and a missing path has no history.
	limited, err := fs.FileHistory(ctx, "/f.txt", 1)
	require.NoError(t, err)
	require.Len(t, limited, 1)
	missing, err := fs.FileHistory(ctx, "/nope.txt", 0)
	require.NoError(t, err)
	require.Empty(t, missing)
	later, err := fs.FileHistory(ctx, "/later.txt", 0)
	require.NoError(t, err)
	require.Empty(t, later, "the path predates no snapshot")
}

// TestSnapshotTTLReclaimsOnlyUnreferenced pins pruning: an expired snapshot is
// dropped, the chunks only it referenced are reclaimed, and the live file plus a
// retained snapshot keep theirs.
func TestSnapshotTTLReclaimsOnlyUnreferenced(t *testing.T) {
	ctx := context.Background()
	s, bdb := snapshotTestStore(t)

	fs, err := s.Open("docs")
	require.NoError(t, err)
	writeSnapshotFile(t, fs, "/old.txt", "retired-content")
	expiring, err := s.CreateSnapshot(ctx, "docs", SnapshotOptions{Name: "short", TTL: time.Minute})
	require.NoError(t, err)
	require.False(t, expiring.ExpiresAt.IsZero())

	// Replace the content, so the retired chunk is only referenced by the snapshot,
	// and keep a second snapshot that must survive pruning.
	fs, err = s.Open("docs")
	require.NoError(t, err)
	writeSnapshotFile(t, fs, "/old.txt", "current-content")
	retained, err := s.CreateSnapshot(ctx, "docs", SnapshotOptions{Name: "keep"})
	require.NoError(t, err)

	// Two chunks: the retired content (pinned only by the expiring snapshot) and the
	// current one (pinned by the live file and the retained snapshot).
	chunksBefore := chunkCount(t, bdb, "docs")
	require.Equal(t, 2, chunksBefore, "retired and current content")

	// Prune with a clock past the expiring snapshot's deadline.
	dropped, err := s.PruneSnapshots(ctx, "docs", time.Now().Add(2*time.Minute))
	require.NoError(t, err)
	require.Equal(t, []string{expiring.ID}, dropped)

	listed, err := s.Snapshots(ctx, "docs")
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, retained.ID, listed[0].ID)

	// The retired chunk is gone, the current content still reads.
	chunksAfter := chunkCount(t, bdb, "docs")
	require.Equal(t, 1, chunksAfter, "only the chunk the live file and the retained snapshot need survives")
	current, err := s.Open("docs")
	require.NoError(t, err)
	content, err := current.ReadFile("/old.txt")
	require.NoError(t, err)
	require.Equal(t, "current-content", string(content))
}

// chunkCount returns how many content chunks a filesystem stores.
func chunkCount(t *testing.T, bdb *bolt.DB, fsName string) int {
	t.Helper()
	count := 0
	require.NoError(t, bdb.View(func(tx *bolt.Tx) error {
		fsB := tx.Bucket([]byte(fsName))
		require.NotNil(t, fsB)
		if b := fsB.Bucket([]byte("chunks")); b != nil {
			count = b.Stats().KeyN
		}
		return nil
	}))
	return count
}
