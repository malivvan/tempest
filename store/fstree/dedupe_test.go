package fstree

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"github.com/malivvan/tempest/internal"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

const dedupeChunk = 1024

func dedupeContent() string {
	// Four distinct full chunks, so every chunk has its own content address.
	var b strings.Builder
	for i := 0; i < 4; i++ {
		b.WriteString(strings.Repeat(string(rune('A'+i)), dedupeChunk))
	}
	return b.String()
}

// dedupeInspect returns the number of stored chunks, the number of refcount
// records and the sum of the reference counts.
func dedupeInspect(t *testing.T, db *bolt.DB, root []byte, name string) (chunks, refs int, total uint64) {
	t.Helper()
	require.NoError(t, db.View(func(tx *bolt.Tx) error {
		bb, err := openBucket(tx, fsPath(root, name))
		if err != nil {
			return nil
		}
		b := newFsBucket(bb)
		if b == nil {
			return nil
		}
		if b.chunks != nil {
			_ = b.chunks.ForEach(func(_, v []byte) error {
				if v != nil {
					chunks++
				}
				return nil
			})
		}
		if b.chunkrefs != nil {
			_ = b.chunkrefs.ForEach(func(_, v []byte) error {
				if len(v) == 8 {
					refs++
					total += binary.BigEndian.Uint64(v)
				}
				return nil
			})
		}
		return nil
	}))
	return chunks, refs, total
}

func openDedupeStore(t *testing.T, root []byte, cfg Config) (*Store, *bolt.DB) {
	t.Helper()
	if cfg.ChunkSize == 0 {
		cfg.ChunkSize = dedupeChunk
	}
	return openEncStore(t, root, cfg)
}

func TestDedupeAcrossFiles(t *testing.T) {
	root := []byte(internal.FSTREE)
	store, db := openDedupeStore(t, root, Config{Secret: testEncKey(11), Dedupe: true})
	fsys, err := store.Open("data")
	require.NoError(t, err)

	require.NoError(t, fsys.Mkdir("/d", 0o755))
	writeTestFile(t, fsys, "/d/a.txt", dedupeContent())
	writeTestFile(t, fsys, "/d/b.txt", dedupeContent())

	for _, name := range []string{"/d/a.txt", "/d/b.txt"} {
		got, err := fsys.ReadFile(name)
		require.NoError(t, err)
		require.Equal(t, dedupeContent(), string(got))
	}

	chunks, refs, total := dedupeInspect(t, db, root, "data")
	require.Equal(t, 4, chunks, "identical chunks must be stored once")
	require.Equal(t, 4, refs)
	require.Equal(t, uint64(8), total, "each unique chunk is referenced by both files")
}

func TestDedupeRefcountOverwrite(t *testing.T) {
	root := []byte(internal.FSTREE)
	store, db := openDedupeStore(t, root, Config{Secret: testEncKey(12), Dedupe: true})
	fsys, err := store.Open("data")
	require.NoError(t, err)

	writeTestFile(t, fsys, "/a.txt", dedupeContent())
	writeTestFile(t, fsys, "/b.txt", dedupeContent())

	// Overwrite the second chunk of b with different content of the same size.
	f, err := fsys.OpenFile("/b.txt", 0|2, 0) // O_RDWR
	require.NoError(t, err)
	_, err = f.WriteAt([]byte(strings.Repeat("Z", dedupeChunk)), int64(dedupeChunk))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	got, err := fsys.ReadFile("/b.txt")
	require.NoError(t, err)
	require.Contains(t, string(got), strings.Repeat("Z", dedupeChunk))
	require.Equal(t, len(dedupeContent()), len(got))

	chunks, _, total := dedupeInspect(t, db, root, "data")
	require.Equal(t, 5, chunks, "the replaced chunk is kept only for the other file")
	// a: 4 refs, b: 3 shared + 1 new.
	require.Equal(t, uint64(8), total)
}

func TestDedupeRefcountTruncateAndRemove(t *testing.T) {
	root := []byte(internal.FSTREE)
	store, db := openDedupeStore(t, root, Config{Secret: testEncKey(13), Dedupe: true})
	fsys, err := store.Open("data")
	require.NoError(t, err)

	writeTestFile(t, fsys, "/a.txt", dedupeContent())
	writeTestFile(t, fsys, "/b.txt", dedupeContent())

	require.NoError(t, fsys.Truncate("/b.txt", 0))
	got, err := fsys.ReadFile("/b.txt")
	require.NoError(t, err)
	require.Empty(t, got)

	chunks, _, total := dedupeInspect(t, db, root, "data")
	require.Equal(t, 4, chunks, "truncating one file keeps the shared chunks")
	require.Equal(t, uint64(4), total)

	require.NoError(t, fsys.Remove("/a.txt"))
	chunks, refs, total := dedupeInspect(t, db, root, "data")
	require.Zero(t, chunks, "removing the last reference deletes the chunk")
	require.Zero(t, refs)
	require.Zero(t, total)
}

func TestDedupeMarkerFailsClosed(t *testing.T) {
	root := []byte(internal.FSTREE)
	key := testEncKey(14)
	dbPath := filepath.Join(t.TempDir(), "dedupe.db")

	store, db, err := openEncStoreAt(t, dbPath, root, Config{Secret: key, ChunkSize: dedupeChunk, Dedupe: true})
	require.NoError(t, err)
	fsys, err := store.Open("data")
	require.NoError(t, err)
	writeTestFile(t, fsys, "/a.txt", dedupeContent())
	require.NoError(t, db.Close())

	// Mismatched dedupe settings fail closed when the filesystem is opened.
	for _, cfg := range []Config{
		{Secret: key, EncryptContent: true},
		{Secret: key, ChunkSize: dedupeChunk, EncryptContent: true},
	} {
		mismatched, mdb, err := openEncStoreAt(t, dbPath, root, cfg)
		require.NoError(t, err)
		_, err = mismatched.Open("data")
		require.ErrorIs(t, err, ErrWrongMode)
		require.NoError(t, mdb.Close())
	}

	// The matching configuration opens and reads the data.
	again, db2, err := openEncStoreAt(t, dbPath, root, Config{Secret: key, ChunkSize: dedupeChunk, Dedupe: true})
	require.NoError(t, err)
	defer func() { _ = db2.Close() }()
	fsys2, err := again.Open("data")
	require.NoError(t, err)
	got, err := fsys2.ReadFile("/a.txt")
	require.NoError(t, err)
	require.Equal(t, dedupeContent(), string(got))
}

func TestDedupeRotateAllAndSnapshot(t *testing.T) {
	ctx := context.Background()
	root := []byte(internal.FSTREE)
	oldKey, newKey := testEncKey(15), testEncKey(16)
	dbPath := filepath.Join(t.TempDir(), "dedupe.db")

	store, db, err := openEncStoreAt(t, dbPath, root, Config{Secret: oldKey, ChunkSize: dedupeChunk, Dedupe: true})
	require.NoError(t, err)
	fsys, err := store.Open("data")
	require.NoError(t, err)
	writeTestFile(t, fsys, "/a.txt", dedupeContent())

	snap, err := fsys.CreateSnapshot("first")
	require.NoError(t, err)
	defer func() { _ = snap.Release() }()
	got, err := snap.ReadFile("/a.txt")
	require.NoError(t, err)
	require.Equal(t, dedupeContent(), string(got))

	require.NoError(t, store.RotateAll(ctx, newKey))
	require.NoError(t, store.VerifyAll(ctx))
	require.NoError(t, db.Close())

	again, db2, err := openEncStoreAt(t, dbPath, root, Config{Secret: newKey, ChunkSize: dedupeChunk, Dedupe: true})
	require.NoError(t, err)
	defer func() { _ = db2.Close() }()
	fsys2, err := again.Open("data")
	require.NoError(t, err)
	got, err = fsys2.ReadFile("/a.txt")
	require.NoError(t, err)
	require.Equal(t, dedupeContent(), string(got))

	// Truncate still releases references after rotation.
	require.NoError(t, fsys2.Truncate("/a.txt", 0))
	_, _, total := dedupeInspect(t, db2, root, "data")
	require.Zero(t, total)
}

var _ = bytes.Equal
var _ = errors.Is
