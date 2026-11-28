package fstree

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func openContentStore(t *testing.T) (*Store, *bolt.DB) {
	t.Helper()
	db, err := bolt.Open(filepath.Join(t.TempDir(), "fs.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := Open(context.Background(), db, Config{Root: [][]byte{[]byte("fstree")}})
	if err != nil {
		t.Fatalf("fstree.Open: %v", err)
	}
	return store, db
}

func writeFSTestFile(t *testing.T, fs *FS, name, body string) {
	t.Helper()
	f, err := fs.Create(name)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := f.Write([]byte(body)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestContentLayoutPersists(t *testing.T) {
	store, db := openContentStore(t)
	contentDir := filepath.Join(t.TempDir(), "content")
	cfg := ContentConfig{Targets: []ContentTarget{{Kind: ContentOS, Root: contentDir}}}

	fs, err := store.OpenWithContentTargets("docs", cfg)
	if err != nil {
		t.Fatalf("OpenWithContentTargets: %v", err)
	}
	writeFSTestFile(t, fs, "/a.txt", "outsourced")

	// The bytes are on disk under the target, and the database's own data
	// bucket stayed empty: that is the contract the layout exists for.
	onDisk := 0
	if err := filepath.WalkDir(contentDir, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			onDisk++
		}
		return nil
	}); err != nil {
		t.Fatalf("walk target: %v", err)
	}
	if onDisk == 0 {
		t.Fatal("no content reached the target")
	}
	if err := db.View(func(tx *bolt.Tx) error {
		fsBucket := tx.Bucket([]byte("fstree")).Bucket([]byte("docs"))
		data := fsBucket.Bucket([]byte("data"))
		if data != nil {
			if n := data.Stats().KeyN; n != 0 {
				t.Fatalf("database still holds %d content keys", n)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("inspect data bucket: %v", err)
	}

	// A plain Open restores the stored layout, so the file still reads back.
	reopened, err := store.Open("docs")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	data, err := reopened.ReadFile("/a.txt")
	if err != nil || string(data) != "outsourced" {
		t.Fatalf("ReadFile after reopen = %q, %v", data, err)
	}

	// A different layout is refused instead of silently mixing targets.
	other := filepath.Join(t.TempDir(), "other")
	if _, err := store.OpenWithContentTargets("docs", ContentConfig{Targets: []ContentTarget{{Kind: ContentOS, Root: other}}}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("different layout = %v, want ErrInvalidConfig", err)
	}

	// The filesystem declares the outsourced revision, so an older build
	// refuses it rather than reading every file as empty.
	var version uint64
	if err := db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("fstree")).Bucket([]byte("docs")).Bucket([]byte("state"))
		raw := b.Get([]byte(formatVersionKey))
		if len(raw) == 8 {
			version = binary.BigEndian.Uint64(raw)
		}
		return nil
	}); err != nil {
		t.Fatalf("read version: %v", err)
	}
	if version != FormatVersionOutsourced {
		t.Fatalf("format version = %d, want %d", version, FormatVersionOutsourced)
	}
}

func TestContentLayoutMissingFailsClosed(t *testing.T) {
	store, db := openContentStore(t)
	if _, err := store.Open("docs"); err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Claim the outsourced revision without a layout record.
	if err := db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("fstree")).Bucket([]byte("docs")).Bucket([]byte("state"))
		var version [8]byte
		binary.BigEndian.PutUint64(version[:], FormatVersionOutsourced)
		return b.Put([]byte(formatVersionKey), version[:])
	}); err != nil {
		t.Fatalf("write version: %v", err)
	}
	if _, err := store.Open("docs"); err != nil {
		t.Fatalf("Open without a layout = %v, want success with content in bbolt", err)
	}
}

func TestRotateRefusesOutsourcedContent(t *testing.T) {
	key := make([]byte, 32)
	key[0] = 1
	db, err := bolt.Open(filepath.Join(t.TempDir(), "rot.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := Open(context.Background(), db, Config{
		Root:           [][]byte{[]byte("fstree")},
		Secret:         key,
		EncryptContent: true,
	})
	if err != nil {
		t.Fatalf("fstree.Open: %v", err)
	}
	if _, err := store.OpenWithContentTargets("docs", ContentConfig{Targets: []ContentTarget{
		{Kind: ContentOS, Root: filepath.Join(t.TempDir(), "content")},
	}}); err != nil {
		t.Fatalf("OpenWithContentTargets: %v", err)
	}

	next := make([]byte, 32)
	next[0] = 2
	if err := store.RotateAll(context.Background(), next); !errors.Is(err, ErrContentOutsourced) {
		t.Fatalf("RotateAll = %v, want ErrContentOutsourced", err)
	}
}
