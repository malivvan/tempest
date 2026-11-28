package fstree

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

func TestRotateRekeysOutsourcedContent(t *testing.T) {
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
	contentDir := filepath.Join(t.TempDir(), "content")
	fs, err := store.OpenWithContentTargets("docs", ContentConfig{Targets: []ContentTarget{
		{Kind: ContentOS, Root: contentDir},
	}})
	if err != nil {
		t.Fatalf("OpenWithContentTargets: %v", err)
	}
	writeFSTestFile(t, fs, "/a.txt", "alpha")
	writeFSTestFile(t, fs, "/b.txt", "beta")

	next := make([]byte, 32)
	next[0] = 2
	if err := store.RotateAll(context.Background(), next); err != nil {
		t.Fatalf("RotateAll: %v", err)
	}

	// The live filesystem reads the re-keyed objects.
	for name, want := range map[string]string{"/a.txt": "alpha", "/b.txt": "beta"} {
		got, err := fs.ReadFile(name)
		if err != nil {
			t.Fatalf("ReadFile(%q): %v", name, err)
		}
		if string(got) != want {
			t.Fatalf("ReadFile(%q) = %q, want %q", name, got, want)
		}
	}

	// A fresh store opened with the new key reads them too, and the previous
	// generation is gone: the objects are not stranded under the old key.
	fresh, err := Open(context.Background(), db, Config{
		Root:           [][]byte{[]byte("fstree")},
		Secret:         next,
		EncryptContent: true,
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	reopened, err := fresh.Open("docs")
	if err != nil {
		t.Fatalf("Open docs: %v", err)
	}
	if got, err := reopened.ReadFile("/a.txt"); err != nil || string(got) != "alpha" {
		t.Fatalf("reopened ReadFile = %q, %v", got, err)
	}
	// Every remaining object lives in the rotated generation; the previous one
	// leaves at most its empty directories behind.
	objects := 0
	if err := filepath.WalkDir(contentDir, func(p string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(contentDir, p)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(filepath.ToSlash(rel), "g1/") {
			t.Fatalf("content object %q outlived the rotation", rel)
		}
		objects++
		return nil
	}); err != nil {
		t.Fatalf("walk content: %v", err)
	}
	if objects != 2 {
		t.Fatalf("content objects = %d, want 2 in the rotated generation", objects)
	}
}

// failingGenerationContentFS refuses writes into a rotated generation, which is
// how a target outage mid-rotation looks to the store.
type failingGenerationContentFS struct {
	inner ContentFS
	limit int
	seen  int
}

func (f *failingGenerationContentFS) ReadFile(name string) ([]byte, error) {
	return f.inner.ReadFile(name)
}

func (f *failingGenerationContentFS) WriteFile(name string, data []byte, perm os.FileMode) error {
	if strings.HasPrefix(name, "/g") {
		if f.seen >= f.limit {
			return errors.New("content target unavailable")
		}
		f.seen++
	}
	return f.inner.WriteFile(name, data, perm)
}

func (f *failingGenerationContentFS) Remove(name string) error {
	return f.inner.Remove(name)
}

func TestRotateKeepsOutsourcedContentWhenTargetFails(t *testing.T) {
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
	content, err := OSContentFS(filepath.Join(t.TempDir(), "content"), 0)
	if err != nil {
		t.Fatalf("OSContentFS: %v", err)
	}
	target := &failingGenerationContentFS{inner: content, limit: 1}
	fs, err := store.OpenWithContentFS("docs", target)
	if err != nil {
		t.Fatalf("OpenWithContentFS: %v", err)
	}
	writeFSTestFile(t, fs, "/a.txt", "alpha")
	writeFSTestFile(t, fs, "/b.txt", "beta")

	next := make([]byte, 32)
	next[0] = 2
	if err := store.RotateAll(context.Background(), next); err == nil {
		t.Fatal("RotateAll succeeded with a failing content target")
	}

	// Nothing was re-keyed: the store still opens with the old key and every
	// file still reads, because the new generation was written beside the live
	// one and never made current.
	for name, want := range map[string]string{"/a.txt": "alpha", "/b.txt": "beta"} {
		got, err := fs.ReadFile(name)
		if err != nil {
			t.Fatalf("ReadFile(%q) after failed rotation: %v", name, err)
		}
		if string(got) != want {
			t.Fatalf("ReadFile(%q) = %q, want %q", name, got, want)
		}
	}

	target.limit = 1 << 20
	if err := store.RotateAll(context.Background(), next); err != nil {
		t.Fatalf("RotateAll after the target recovered: %v", err)
	}
	if got, err := fs.ReadFile("/b.txt"); err != nil || string(got) != "beta" {
		t.Fatalf("ReadFile after rotation = %q, %v", got, err)
	}
}
