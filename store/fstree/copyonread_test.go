package fstree

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/malivvan/tempest/internal/testify/require"
	bolt "go.etcd.io/bbolt"

	"github.com/malivvan/tempest/internal"
)

// openCopyOnReadTiers returns a copy-on-read file system whose primary and cache
// are two named file systems in one bbolt database, so both tiers are real
// fstree file systems rather than OS paths.
func openCopyOnReadTiers(t *testing.T) *CopyOnReadFS {
	t.Helper()
	db, err := bolt.Open(filepath.Join(t.TempDir(), "cor.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	store, err := Open(context.Background(), db, Config{Root: [][]byte{[]byte(internal.FSTREE)}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	primary, err := store.Open("primary")
	require.NoError(t, err)
	cache, err := store.Open("cache")
	require.NoError(t, err)
	return NewCopyOnReadFS(primary, cache)
}

// TestCopyOnReadCachesWholeFile pins the contract: the primary serves the read,
// the cache receives a copy, and a later read can be served from the cache.
func TestCopyOnReadCachesWholeFile(t *testing.T) {
	ctx := context.Background()
	fsys := openCopyOnReadTiers(t)
	primary := fsys.primary.(*FS)
	cache := fsys.cache.(*FS)

	require.NoError(t, primary.Mkdir("/docs", 0o755))
	f, err := primary.Create("/docs/doc.txt")
	require.NoError(t, err)
	_, err = f.Write([]byte("hello"))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	got, err := fsys.ReadFile("/docs/doc.txt")
	require.NoError(t, err)
	require.Equal(t, "hello", string(got))

	// The read populated the cache.
	cached, err := cache.ReadFile("/docs/doc.txt")
	require.NoError(t, err)
	require.Equal(t, "hello", string(cached))

	// With the primary copy gone, the cache still answers.
	require.NoError(t, primary.Remove("/docs/doc.txt"))
	got, err = fsys.ReadFile("/docs/doc.txt")
	require.NoError(t, err)
	require.Equal(t, "hello", string(got))
	require.NoError(t, ctx.Err())
}

// TestCopyOnReadWritesBothTiers pins that a write reaches the primary and the
// cache, so the tiers do not diverge on the write path.
func TestCopyOnReadWritesBothTiers(t *testing.T) {
	fsys := openCopyOnReadTiers(t)
	primary := fsys.primary.(*FS)
	cache := fsys.cache.(*FS)

	f, err := fsys.OpenFile("/new.txt", os.O_CREATE|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.Write([]byte("written"))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	for name, tier := range map[string]*FS{"primary": primary, "cache": cache} {
		data, err := tier.ReadFile("/new.txt")
		require.NoError(t, err, "%s did not receive the write", name)
		require.Equal(t, "written", string(data), name)
	}
}

// TestCopyOnReadStatFallsBack pins that a cache hit is still visible when the
// primary cannot stat the name.
func TestCopyOnReadStatFallsBack(t *testing.T) {
	fsys := openCopyOnReadTiers(t)
	cache := fsys.cache.(*FS)

	f, err := cache.Create("/only-cached.txt")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	info, err := fsys.Stat("/only-cached.txt")
	require.NoError(t, err)
	require.Equal(t, "only-cached.txt", info.Name())
}
