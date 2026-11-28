package object

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func openRotateStore(t *testing.T, key []byte, cfg ContentConfig) (*Store, *bolt.DB) {
	t.Helper()
	db, err := bolt.Open(filepath.Join(t.TempDir(), "rot.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := openTargets(t, db, Config{
		Secret:        key,
		EncryptValues: true,
		Content:       cfg,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return store, db
}

// getObject reads one object through the streaming API.
func getObject(ctx context.Context, store *Store, bucket, key string) (string, error) {
	rc, _, err := store.Get(ctx, bucket, key)
	if err != nil {
		return "", err
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(rc)
	return string(data), err
}

func TestRotateRekeysOutsourcedContent(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, 32)
	key[0] = 1
	contentDir := filepath.Join(t.TempDir(), "content")
	cfg := ContentConfig{Targets: []ContentTarget{{Kind: ContentOS, OS: &OSTarget{Root: contentDir}}}}
	store, db := openRotateStore(t, key, cfg)

	for name, body := range map[string]string{"a.txt": "alpha", "b.txt": "beta"} {
		if _, err := store.Put(ctx, "docs", name, bytes.NewReader([]byte(body)), int64(len(body)), "text/plain"); err != nil {
			t.Fatalf("Put(%q): %v", name, err)
		}
	}

	next := make([]byte, 32)
	next[0] = 2
	if err := store.RotateAll(ctx, next); err != nil {
		t.Fatalf("RotateAll: %v", err)
	}
	for name, want := range map[string]string{"a.txt": "alpha", "b.txt": "beta"} {
		got, err := getObject(ctx, store, "docs", name)
		if err != nil {
			t.Fatalf("Get(%q) after rotation: %v", name, err)
		}
		if got != want {
			t.Fatalf("Get(%q) = %q, want %q", name, got, want)
		}
	}

	// A fresh store opened with the new key reads the re-keyed objects, and the
	// previous generation is gone: nothing is stranded under the old key.
	fresh, err := openTargets(t, db, Config{
		Secret:        next,
		EncryptValues: true,
		Content:       cfg,
	})
	if err != nil {
		t.Fatalf("reopen with the new key: %v", err)
	}
	if got, err := getObject(ctx, fresh, "docs", "a.txt"); err != nil || got != "alpha" {
		t.Fatalf("reopened Get = %q, %v", got, err)
	}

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

// failingContentSource refuses writes into a rotated generation, which is how a
// target outage during a rotation looks to the store.
type failingContentSource struct {
	inner *osTarget
	limit int
	seen  int
}

func (f *failingContentSource) Put(key string, data []byte) error {
	if first, _, _ := strings.Cut(key, "/"); isContentGen(first) {
		if f.seen >= f.limit {
			return errors.New("content target unavailable")
		}
		f.seen++
	}
	return f.inner.put(key, data)
}

func (f *failingContentSource) Get(key string) ([]byte, error) { return f.inner.get(key) }
func (f *failingContentSource) Delete(key string) error        { return f.inner.delete(key) }

func TestRotateKeepsOutsourcedContentWhenTargetFails(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, 32)
	key[0] = 1
	target := &failingContentSource{
		inner: &osTarget{root: filepath.Join(t.TempDir(), "content"), perm: 0o600},
		limit: 1,
	}
	store, _ := openRotateStore(t, key, ContentConfig{Targets: []ContentTarget{
		{Kind: ContentCustom, Custom: target},
	}})

	for name, body := range map[string]string{"a.txt": "alpha", "b.txt": "beta"} {
		if _, err := store.Put(ctx, "docs", name, bytes.NewReader([]byte(body)), int64(len(body)), "text/plain"); err != nil {
			t.Fatalf("Put(%q): %v", name, err)
		}
	}

	next := make([]byte, 32)
	next[0] = 2
	if err := store.RotateAll(ctx, next); err == nil {
		t.Fatal("RotateAll succeeded with a failing content target")
	}

	// The records still point at the live generation and the store still uses
	// the old key, so every object still reads.
	for name, want := range map[string]string{"a.txt": "alpha", "b.txt": "beta"} {
		got, err := getObject(ctx, store, "docs", name)
		if err != nil {
			t.Fatalf("Get(%q) after failed rotation: %v", name, err)
		}
		if got != want {
			t.Fatalf("Get(%q) = %q, want %q", name, got, want)
		}
	}

	target.limit = 1 << 20
	if err := store.RotateAll(ctx, next); err != nil {
		t.Fatalf("RotateAll after the target recovered: %v", err)
	}
	if got, err := getObject(ctx, store, "docs", "b.txt"); err != nil || got != "beta" {
		t.Fatalf("Get after rotation = %q, %v", got, err)
	}
}
