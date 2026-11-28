package object

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/malivvan/tempest/internal/bucket"
	bolt "go.etcd.io/bbolt"
)

func openTargets(t *testing.T, db *bolt.DB, cfg Config) (*Store, error) {
	t.Helper()
	cfg.Root = [][]byte{[]byte(bucket.OBJECT)}
	return Open(context.Background(), db, cfg)
}

func openTargetsDB(t *testing.T) (*bolt.DB, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := bolt.Open(filepath.Join(dir, "objects.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, dir
}

func TestContentOSRoundTrip(t *testing.T) {
	ctx := context.Background()
	db, dir := openTargetsDB(t)
	contentDir := filepath.Join(dir, "content")

	store, err := openTargets(t, db, Config{Content: ContentConfig{Targets: []ContentTarget{{Kind: ContentOS, OS: &OSTarget{Root: contentDir}}}}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := store.Put(ctx, "docs", "a.txt", bytes.NewReader([]byte("hello")), 5, "text/plain"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	data, err := store.ReadAll(ctx, "docs", "a.txt")
	if err != nil || string(data) != "hello" {
		t.Fatalf("ReadAll = %q, %v", data, err)
	}
	// The bytes are on disk outside the database.
	onDisk, err := os.ReadFile(filepath.Join(contentDir, "docs", "a.txt"))
	if err != nil || string(onDisk) != "hello" {
		t.Fatalf("target file = %q, %v", onDisk, err)
	}

	// A reopen with the same layout still reads the object.
	reopened, err := openTargets(t, db, Config{Content: ContentConfig{Targets: []ContentTarget{{Kind: ContentOS, OS: &OSTarget{Root: contentDir}}}}})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if data, err = reopened.ReadAll(ctx, "docs", "a.txt"); err != nil || string(data) != "hello" {
		t.Fatalf("ReadAll after reopen = %q, %v", data, err)
	}

	// A delete removes the target file as well.
	if err := reopened.Delete(ctx, "docs", "a.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(contentDir, "docs", "a.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target file survived delete: %v", err)
	}
}

func TestContentLayoutFailsClosed(t *testing.T) {
	ctx := context.Background()
	db, dir := openTargetsDB(t)
	contentDir := filepath.Join(dir, "content")

	store, err := openTargets(t, db, Config{Content: ContentConfig{Targets: []ContentTarget{{Kind: ContentOS, OS: &OSTarget{Root: contentDir}}}}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := store.Put(ctx, "b", "k", bytes.NewReader([]byte("x")), 1, ""); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Without the layout the content is unreachable, so the open refuses.
	if _, err := openTargets(t, db, Config{}); !errors.Is(err, ErrContentTargetsRequired) {
		t.Fatalf("Open without targets = %v, want ErrContentTargetsRequired", err)
	}
	// A different layout is a configuration error, not a silent fallback.
	other := filepath.Join(dir, "other")
	if _, err := openTargets(t, db, Config{Content: ContentConfig{Targets: []ContentTarget{{Kind: ContentOS, OS: &OSTarget{Root: other}}}}}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Open with a different root = %v, want ErrInvalidConfig", err)
	}
}

func TestContentManyTargetsPlacement(t *testing.T) {
	ctx := context.Background()
	db, dir := openTargetsDB(t)
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")

	cfg := Config{Content: ContentConfig{Targets: []ContentTarget{
		{Kind: ContentOS, OS: &OSTarget{Root: a}},
		{Kind: ContentOS, OS: &OSTarget{Root: b}},
	}}}
	store, err := openTargets(t, db, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 0; i < 8; i++ {
		key := string(rune('a' + i))
		if _, err := store.Put(ctx, "b", key, bytes.NewReader([]byte(key)), 1, ""); err != nil {
			t.Fatalf("Put %s: %v", key, err)
		}
		if data, err := store.ReadAll(ctx, "b", key); err != nil || string(data) != key {
			t.Fatalf("ReadAll %s = %q, %v", key, data, err)
		}
	}

	// Every object lives in exactly one target, and both targets are used.
	inA, inB := 0, 0
	for i := 0; i < 8; i++ {
		key := string(rune('a' + i))
		_, errA := os.Stat(filepath.Join(a, "b", key))
		_, errB := os.Stat(filepath.Join(b, "b", key))
		switch {
		case errA == nil && errB == nil:
			t.Fatalf("%s was written to both targets", key)
		case errA == nil:
			inA++
		case errB == nil:
			inB++
		default:
			t.Fatalf("%s is in neither target", key)
		}
	}
	if inA == 0 || inB == 0 {
		t.Fatalf("placement used %d/%d targets", inA, inB)
	}
}

func TestContentHTTPTarget(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	files := map[string][]byte{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(r.Body)
			files[r.URL.Path] = buf.Bytes()
		case http.MethodGet:
			data, ok := files[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
		case http.MethodDelete:
			if _, ok := files[r.URL.Path]; !ok {
				http.NotFound(w, r)
				return
			}
			delete(files, r.URL.Path)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	db, _ := openTargetsDB(t)
	store, err := openTargets(t, db, Config{Content: ContentConfig{Targets: []ContentTarget{
		{Kind: ContentHTTP, HTTP: &HTTPTarget{BaseURL: server.URL}},
	}}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := store.Put(ctx, "b", "k.txt", bytes.NewReader([]byte("remote")), 6, ""); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if data, err := store.ReadAll(ctx, "b", "k.txt"); err != nil || string(data) != "remote" {
		t.Fatalf("ReadAll = %q, %v", data, err)
	}
	if err := store.Delete(ctx, "b", "k.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(files) != 0 {
		t.Fatalf("server still holds %d objects", len(files))
	}
}

func TestContentStreamingRejected(t *testing.T) {
	db, dir := openTargetsDB(t)
	store, err := openTargets(t, db, Config{Content: ContentConfig{Targets: []ContentTarget{
		{Kind: ContentOS, OS: &OSTarget{Root: filepath.Join(dir, "content")}},
	}}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := store.PutStream(context.Background(), "b", "k", bytes.NewReader([]byte("x")), 1, ObjectMeta{}); !errors.Is(err, ErrContentOutsourced) {
		t.Fatalf("PutStream = %v, want ErrContentOutsourced", err)
	}
}

func TestContentDefaultStaysInDatabase(t *testing.T) {
	ctx := context.Background()
	db, _ := openTargetsDB(t)
	store, err := openTargets(t, db, Config{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if store.content != nil {
		t.Fatal("content targets are active without configuration")
	}
	if _, err := store.Put(ctx, "b", "k", bytes.NewReader([]byte("local")), 5, ""); err != nil {
		t.Fatalf("Put: %v", err)
	}
	var version uint64
	if err := db.View(func(tx *bolt.Tx) error {
		root := tx.Bucket([]byte(bucket.OBJECT))
		raw := root.Get([]byte(versionKey))
		// The version record is little-endian, like every other store marker.
		for i := len(raw) - 1; i >= 0; i-- {
			version = version<<8 | uint64(raw[i])
		}
		return nil
	}); err != nil {
		t.Fatalf("read version: %v", err)
	}
	if version != FormatVersion {
		t.Fatalf("version = %d, want %d", version, FormatVersion)
	}
	if data, err := store.ReadAll(ctx, "b", "k"); err != nil || string(data) != "local" {
		t.Fatalf("ReadAll = %q, %v", data, err)
	}
}

// memSource is a caller-supplied ContentSource: the extension seam for backends
// tempest does not ship.
type memSource struct {
	mu    sync.Mutex
	files map[string][]byte
}

func (m *memSource) Put(key string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[key] = append([]byte(nil), data...)
	return nil
}

func (m *memSource) Get(key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.files[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return data, nil
}

func (m *memSource) Delete(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.files[key]; !ok {
		return os.ErrNotExist
	}
	delete(m.files, key)
	return nil
}

func TestContentCustomSource(t *testing.T) {
	ctx := context.Background()
	db, _ := openTargetsDB(t)
	src := &memSource{files: map[string][]byte{}}
	cfg := Config{Content: ContentConfig{Targets: []ContentTarget{{Kind: ContentCustom, Custom: src}}}}

	store, err := openTargets(t, db, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := store.Put(ctx, "b", "k", bytes.NewReader([]byte("custom")), 6, ""); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if data, err := store.ReadAll(ctx, "b", "k"); err != nil || string(data) != "custom" {
		t.Fatalf("ReadAll = %q, %v", data, err)
	}
	src.mu.Lock()
	_, stored := src.files["b/k"]
	src.mu.Unlock()
	if !stored {
		t.Fatal("content did not reach the caller-supplied source")
	}

	// The implementation cannot be serialised, so a reopen without it fails
	// closed instead of reading empty objects.
	if _, err := openTargets(t, db, Config{}); !errors.Is(err, ErrContentTargetsRequired) {
		t.Fatalf("Open without the source = %v, want ErrContentTargetsRequired", err)
	}
	// Supplying it again restores the layout.
	reopened, err := openTargets(t, db, cfg)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if data, err := reopened.ReadAll(ctx, "b", "k"); err != nil || string(data) != "custom" {
		t.Fatalf("ReadAll after reopen = %q, %v", data, err)
	}
	if err := reopened.Delete(ctx, "b", "k"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	src.mu.Lock()
	defer src.mu.Unlock()
	if _, stored := src.files["b/k"]; stored {
		t.Fatal("delete did not reach the caller-supplied source")
	}
}
