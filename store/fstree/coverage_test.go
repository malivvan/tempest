package fstree

import (
	"bytes"
	"context"
	"errors"
	"github.com/malivvan/tempest/internal"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCopyFileDirectoryAndSymlink(t *testing.T) {
	fsys := openTestFS(t)
	require.NoError(t, fsys.Mkdir("/src", 0755))
	require.NoError(t, fsys.Mkdir("/src/sub", 0755))
	writeTestFile(t, fsys, "/src/a.txt", "A")
	writeTestFile(t, fsys, "/src/sub/b.txt", "B")
	writeTestFile(t, fsys, "/target", "T")
	require.NoError(t, fsys.Symlink("/target", "/src/link"))

	// File copy, then mutate the copy: the source must be independent.
	require.NoError(t, fsys.Copy("/src/a.txt", "/a-copy.txt"))
	data, err := fsys.ReadFile("/a-copy.txt")
	require.NoError(t, err)
	require.Equal(t, "A", string(data))

	f, err := fsys.OpenFile("/a-copy.txt", os.O_RDWR, 0)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte("Z"), 0)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	orig, err := fsys.ReadFile("/src/a.txt")
	require.NoError(t, err)
	require.Equal(t, "A", string(orig))

	// Directory copy is recursive and copies symlinks as symlinks.
	require.NoError(t, fsys.Copy("/src", "/src-copy"))
	data, err = fsys.ReadFile("/src-copy/sub/b.txt")
	require.NoError(t, err)
	require.Equal(t, "B", string(data))
	info, err := fsys.Lstat("/src-copy/link")
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink)
	link, err := fsys.Readlink("/src-copy/link")
	require.NoError(t, err)
	require.Equal(t, "/target", link)
	data, err = fsys.ReadFile("/src-copy/link")
	require.NoError(t, err)
	require.Equal(t, "T", string(data))

	// Copying a symlink itself preserves its target.
	require.NoError(t, fsys.Copy("/src/link", "/link-copy"))
	info, err = fsys.Lstat("/link-copy")
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink)
	link, err = fsys.Readlink("/link-copy")
	require.NoError(t, err)
	require.Equal(t, "/target", link)

	// Copying an empty directory works.
	require.NoError(t, fsys.Mkdir("/empty", 0755))
	require.NoError(t, fsys.Copy("/empty", "/empty-copy"))
	entries, err := fsys.ReadDir("/empty-copy")
	require.NoError(t, err)
	require.Empty(t, entries)

	// Error branches.
	require.Error(t, fsys.Copy("/", "/x"))
	require.ErrorIs(t, fsys.Copy("/missing", "/x"), os.ErrNotExist)
	require.ErrorIs(t, fsys.Copy("/src/a.txt", "/missing/x"), os.ErrNotExist)
	require.ErrorIs(t, fsys.Copy("/src/a.txt", "/src/a.txt"), os.ErrExist)
	require.Error(t, fsys.Copy("/src", "/src/sub/inside"))
	require.Error(t, fsys.Copy("/src", "/src-copy"))
}

func TestCopyWithContentFS(t *testing.T) {
	fsys := openTestFS(t)
	fsys.SetContentFS(newContentStorageFS(t).AsContentFS())
	writeTestFile(t, fsys, "/external.txt", "external")
	require.NoError(t, fsys.Mkdir("/dir", 0755))
	writeTestFile(t, fsys, "/dir/child", "child")

	require.NoError(t, fsys.Copy("/external.txt", "/copy.txt"))
	data, err := fsys.ReadFile("/copy.txt")
	require.NoError(t, err)
	require.Equal(t, "external", string(data))

	require.NoError(t, fsys.Copy("/dir", "/dir-copy"))
	data, err = fsys.ReadFile("/dir-copy/child")
	require.NoError(t, err)
	require.Equal(t, "child", string(data))

	// Removing content-backed files removes the external objects too.
	require.NoError(t, fsys.Remove("/copy.txt"))
	_, err = fsys.ReadFile("/copy.txt")
	require.Error(t, err)
	require.NoError(t, fsys.RemoveAll("/dir-copy"))
}

func TestRenameEdges(t *testing.T) {
	fsys := openTestFS(t)
	require.NoError(t, fsys.Mkdir("/dir", 0755))
	require.NoError(t, fsys.Mkdir("/dir/sub", 0755))
	writeTestFile(t, fsys, "/file", "one")
	writeTestFile(t, fsys, "/other", "two")
	writeTestFile(t, fsys, "/dir/inner", "inner")

	// Error branches.
	require.Error(t, fsys.Rename("/", "/x"))
	require.ErrorIs(t, fsys.Rename("/missing", "/x"), os.ErrNotExist)
	require.ErrorIs(t, fsys.Rename("/missing/file", "/x"), os.ErrNotExist)
	require.ErrorIs(t, fsys.Rename("/file", "/missing/x"), os.ErrNotExist)
	require.True(t, errors.Is(fsys.Rename("/file", "/file"), syscall.EINVAL))
	require.True(t, errors.Is(fsys.Rename("/dir", "/dir/sub"), syscall.EINVAL))
	require.True(t, errors.Is(fsys.Rename("/dir", "/dir"), syscall.EINVAL))

	// File over file replaces the destination.
	require.NoError(t, fsys.Rename("/file", "/other"))
	data, err := fsys.ReadFile("/other")
	require.NoError(t, err)
	require.Equal(t, "one", string(data))
	_, err = fsys.Stat("/file")
	require.Error(t, err)

	// File over directory and directory over file are rejected.
	writeTestFile(t, fsys, "/file2", "x")
	require.True(t, errors.Is(fsys.Rename("/file2", "/dir"), syscall.EISDIR))
	require.True(t, errors.Is(fsys.Rename("/dir", "/other"), syscall.EEXIST))

	// Cross-directory move.
	require.NoError(t, fsys.Rename("/other", "/dir/moved"))
	data, err = fsys.ReadFile("/dir/moved")
	require.NoError(t, err)
	require.Equal(t, "one", string(data))

	// Same-directory rename.
	require.NoError(t, fsys.Rename("/dir/inner", "/dir/renamed"))
	data, err = fsys.ReadFile("/dir/renamed")
	require.NoError(t, err)
	require.Equal(t, "inner", string(data))

	// Renaming a symlink moves the link, not its target.
	writeTestFile(t, fsys, "/target", "target")
	require.NoError(t, fsys.Symlink("/target", "/link"))
	require.NoError(t, fsys.Rename("/link", "/link2"))
	link, err := fsys.Readlink("/link2")
	require.NoError(t, err)
	require.Equal(t, "/target", link)
	data, err = fsys.ReadFile("/target")
	require.NoError(t, err)
	require.Equal(t, "target", string(data))
}

func TestSaveParentChildReplacement(t *testing.T) {
	fsys := openTestFS(t)
	writeTestFile(t, fsys, "/a.txt", "old")

	parent, old := fsys.loadParentChild("/", "a.txt")
	require.NotNil(t, parent)
	require.NotNil(t, old)
	oldIno := old.Ino

	// Replacing a singly-linked child deletes the old inode.
	replacement := newInode(0644)
	require.NoError(t, fsys.saveParentChild(parent, "a.txt", replacement))

	_, err := fsys.loadInode(oldIno)
	require.Error(t, err)
	data, err := fsys.ReadFile("/a.txt")
	require.NoError(t, err)
	require.Empty(t, data)

	// A multiply-linked child survives with its link count decremented.
	writeTestFile(t, fsys, "/b.txt", "linked")
	parent, old = fsys.loadParentChild("/", "b.txt")
	require.NotNil(t, old)
	old.Nlink = 2
	_, err = fsys.saveInode(old)
	require.NoError(t, err)

	require.NoError(t, fsys.saveParentChild(parent, "b.txt", newInode(0644)))
	survivor, err := fsys.loadInode(old.Ino)
	require.NoError(t, err)
	require.Equal(t, uint64(1), survivor.Nlink)
}

func TestSnapshotReadAtBranches(t *testing.T) {
	fsys := openTestFS(t)
	writeTestFile(t, fsys, "/f", "0123456789")

	snap, err := fsys.CreateSnapshot("s")
	require.NoError(t, err)
	defer snap.Release()

	f, err := snap.Open("/f")
	require.NoError(t, err)
	sf := f.(*snapshotFile)

	buf := make([]byte, 4)
	n, err := sf.ReadAt(buf, 0)
	require.NoError(t, err)
	require.Equal(t, 4, n)
	require.Equal(t, "0123", string(buf))

	n, err = sf.ReadAt(buf, 8)
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, 2, n)
	require.Equal(t, "89", string(buf[:2]))

	_, err = sf.ReadAt(buf, -1)
	require.Error(t, err)
	_, err = sf.ReadAt(buf, 100)
	require.ErrorIs(t, err, io.EOF)

	// Read after EOF and with a zero-length buffer.
	_, err = sf.Seek(0, io.SeekEnd)
	require.NoError(t, err)
	_, err = sf.Read(buf)
	require.ErrorIs(t, err, io.EOF)

	// Readlink/ReadDir error branches.
	_, err = snap.Readlink("/f")
	require.Error(t, err)
	_, err = snap.Readlink("/missing")
	require.Error(t, err)
	_, err = snap.ReadDir("/f")
	require.Error(t, err)
	_, err = snap.ReadDir("/missing")
	require.Error(t, err)
}

func TestSnapshotChunkedReadAt(t *testing.T) {
	store, _ := chunkedStore(t, []byte(internal.SERIES), 63, 8)
	fsys, err := store.Open("fs")
	require.NoError(t, err)
	writeTestFile(t, fsys, "/f", "0123456789abcdefghij")

	snap, err := fsys.CreateSnapshot("s")
	require.NoError(t, err)
	defer snap.Release()

	f, err := snap.Open("/f")
	require.NoError(t, err)
	sf := f.(*snapshotFile)

	// Crosses the 8-byte chunk boundary.
	buf := make([]byte, 6)
	n, err := sf.ReadAt(buf, 6)
	require.NoError(t, err)
	require.Equal(t, 6, n)
	require.Equal(t, "6789ab", string(buf))

	// Partial read at the end.
	buf = make([]byte, 6)
	n, err = sf.ReadAt(buf, 17)
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, 3, n)
	require.Equal(t, "hij", string(buf[:3]))

	n, err = sf.Read(buf)
	require.NoError(t, err)
	require.Equal(t, 6, n)
}

func TestInodeEncodingErrorsAndStateHelpers(t *testing.T) {
	fsys := openTestFS(t)
	writeTestFile(t, fsys, "/f", "data")

	require.NoError(t, fsys.db.View(func(tx *bolt.Tx) error {
		b, err := fsys.openFsBucket(tx)
		require.NoError(t, err)

		_, err = b.GetInode(nilIno)
		require.ErrorIs(t, err, errInvalidIno)
		_, err = b.GetInode(9999)
		require.Error(t, err)
		require.ErrorIs(t, b.decodeNode(9999, new(iNode)), os.ErrNotExist)
		require.ErrorIs(t, b.decodeNode(1, nil), errNilNode)
		require.ErrorIs(t, b.encodeNode(1, nil), errNilNode)
		require.ErrorIs(t, b.Symlink(0, ""), errNilNode)
		require.Empty(t, b.Readlink(0))
		_, err = b.Get("missing")
		require.ErrorIs(t, err, os.ErrNotExist)
		return nil
	}))

	_, err := fsys.loadInode(0)
	require.ErrorIs(t, err, errNilIno)

	// State helpers and cache accessors.
	require.NoError(t, fsys.db.Update(func(tx *bolt.Tx) error {
		b, err := fsys.openFsBucket(tx)
		if err != nil {
			return err
		}
		require.NoError(t, b.Put("k", []byte("v")))
		got, err := b.Get("k")
		require.NoError(t, err)
		require.Equal(t, []byte("v"), got)
		return nil
	}))

	require.Equal(t, "/tmp", (&FS{}).TempDir())
	require.Equal(t, os.FileMode(0022), (&FS{}).Umask())
	require.Equal(t, CacheStats{}, (&FS{}).CacheStats())
	(&FS{}).FlushCache()
	(&FS{}).SetCacheSize(10)
}

func TestSaveInodeAndDataHelpers(t *testing.T) {
	fsys := openTestFS(t)
	node := newInode(0644)
	ino, err := fsys.saveInodeAndData(node, []byte("payload"))
	require.NoError(t, err)
	require.NotZero(t, ino)

	data, err := fsys.loadData(ino)
	require.NoError(t, err)
	require.Equal(t, "payload", string(data))

	// Zero-size truncation deletes the data key.
	node.Size = 0
	require.NoError(t, fsys.deleteDataAndSaveInode(node))
	data, err = fsys.loadData(ino)
	require.NoError(t, err)
	require.Empty(t, data)
}

func TestIsDescendantPath(t *testing.T) {
	require.True(t, isDescendantPath("/a", "/a"))
	require.True(t, isDescendantPath("/a", "/a/b"))
	require.False(t, isDescendantPath("/a", "/ab"))
	require.True(t, isDescendantPath("/", "/anything"))
	require.False(t, isDescendantPath("/a/b", "/a"))
}

func TestDirectoryListingBoundaries(t *testing.T) {
	fsys := openTestFS(t)
	require.NoError(t, fsys.Mkdir("/d", 0755))
	for _, name := range []string{"a", "b", "c"} {
		writeTestFile(t, fsys, "/d/"+name, name)
	}

	f, err := fsys.OpenFile("/d", os.O_RDONLY, 0)
	require.NoError(t, err)
	infos, err := f.Readdir(5)
	require.NoError(t, err)
	require.Len(t, infos, 3)
	infos, err = f.Readdir(1)
	require.ErrorIs(t, err, io.EOF)
	require.Empty(t, infos)
	require.NoError(t, f.Close())

	f, err = fsys.OpenFile("/d", os.O_RDONLY, 0)
	require.NoError(t, err)
	names, err := f.Readdirnames(2)
	require.NoError(t, err)
	require.Len(t, names, 2)
	names, err = f.Readdirnames(2)
	require.NoError(t, err)
	require.Len(t, names, 1)
	_, err = f.Readdirnames(2)
	require.ErrorIs(t, err, io.EOF)
	require.NoError(t, f.Close())

	f, err = fsys.OpenFile("/d", os.O_RDONLY, 0)
	require.NoError(t, err)
	entries, err := f.ReadDir(2)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	entries, err = f.ReadDir(-1)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	_, err = f.ReadDir(2)
	require.ErrorIs(t, err, io.EOF)
	require.NoError(t, f.Close())

	// Reading a directory and changing times through the file handle.
	f, err = fsys.OpenFile("/d", os.O_RDONLY, 0)
	require.NoError(t, err)
	_, err = f.Read(make([]byte, 1))
	require.Error(t, err)
	require.NoError(t, f.Close())
}

func TestFilesystemTimeAndTempdir(t *testing.T) {
	fsys := openTestFS(t)
	require.Equal(t, "/tmp", fsys.TempDir())
	fsys.SetTempdir("/custom")
	require.Equal(t, "/custom", fsys.TempDir())
	fsys.SetTempdir("/")

	fsys.SetUmask(0077)
	require.Equal(t, os.FileMode(0077), fsys.Umask())
	fsys.SetUmask(0)
	require.Equal(t, os.FileMode(0022), fsys.Umask())

	fsys.SetContentFS(nil)
	_ = time.Now()
}

func TestChunkedWriteAndTruncateTransactions(t *testing.T) {
	store, _ := chunkedStore(t, []byte(internal.SERIES), 64, 8)
	fsys, err := store.Open("fs")
	require.NoError(t, err)
	writeTestFile(t, fsys, "/f", "0123456789")

	node, err := fsys.resolve("/f")
	require.NoError(t, err)

	require.NoError(t, fsys.writeRangeAndInode(node.Ino, 0, []byte("AB"), node))
	data, err := fsys.readRange(node.Ino, 0, 4)
	require.NoError(t, err)
	require.Equal(t, "AB23", string(data))

	node.Size = 2
	require.NoError(t, fsys.truncateRangeAndInode(node.Ino, 2, node))
	data, err = fsys.loadChunkedData(node.Ino)
	require.NoError(t, err)
	require.Equal(t, []byte("AB"), data)
}

// merged from coverage_store_remove_test.go

func TestRemoveBranches(t *testing.T) {
	fsys := openTestFS(t)
	require.NoError(t, fsys.Mkdir("/dir", 0755))
	writeTestFile(t, fsys, "/dir/child", "c")
	writeTestFile(t, fsys, "/file", "f")

	require.True(t, errors.Is(fsys.Remove("/"), syscall.EBUSY))
	require.ErrorIs(t, fsys.Remove("/missing"), os.ErrNotExist)
	require.True(t, errors.Is(fsys.Remove("/dir"), syscall.ENOTEMPTY))
	require.NoError(t, fsys.Remove("/dir/child"))
	require.NoError(t, fsys.Remove("/dir"))

	// A multiply-linked inode survives with a decremented count.
	writeTestFile(t, fsys, "/linked", "x")
	node, err := fsys.resolve("/linked")
	require.NoError(t, err)
	node.Nlink = 2
	_, err = fsys.saveInode(node)
	require.NoError(t, err)
	require.NoError(t, fsys.Remove("/linked"))
	survivor, err := fsys.loadInode(node.Ino)
	require.NoError(t, err)
	require.Equal(t, uint64(1), survivor.Nlink)

	// Missing parent directory.
	require.ErrorIs(t, fsys.Remove("/missing/file"), os.ErrNotExist)

	// Symlinks are removed as links.
	writeTestFile(t, fsys, "/target", "t")
	require.NoError(t, fsys.Symlink("/target", "/link"))
	require.NoError(t, fsys.Remove("/link"))
	_, err = fsys.ReadFile("/target")
	require.NoError(t, err)
}

func TestMkdirBranches(t *testing.T) {
	fsys := openTestFS(t)
	require.ErrorIs(t, fsys.Mkdir("/missing/sub", 0755), os.ErrNotExist)
	writeTestFile(t, fsys, "/file", "f")
	require.ErrorIs(t, fsys.Mkdir("/file", 0755), os.ErrExist)
	require.NoError(t, fsys.Mkdir("/dir", 0755))
	require.ErrorIs(t, fsys.Mkdir("/dir", 0755), os.ErrExist)
	require.NoError(t, fsys.Mkdir("/dir/sub", 0755))
}

func TestSymlinkBranches(t *testing.T) {
	fsys := openTestFS(t)
	writeTestFile(t, fsys, "/target", "t")
	require.NoError(t, fsys.Symlink("/target", "/link"))

	// Existing destination.
	require.ErrorIs(t, fsys.Symlink("/target", "/link"), os.ErrExist)
	// Missing parent.
	require.ErrorIs(t, fsys.Symlink("/target", "/missing/link"), os.ErrNotExist)

	// A missing target creates a dangling link.
	require.NoError(t, fsys.Symlink("/missing", "/dangling"))
	target, err := fsys.Readlink("/dangling")
	require.NoError(t, err)
	require.Equal(t, "/missing", target)
	_, err = fsys.ReadFile("/dangling")
	require.Error(t, err)

	// Relative targets resolve against the link's directory.
	require.NoError(t, fsys.Mkdir("/dir", 0755))
	writeTestFile(t, fsys, "/dir/rel-target", "rel")
	require.NoError(t, fsys.Symlink("rel-target", "/dir/rel-link"))
	data, err := fsys.ReadFile("/dir/rel-link")
	require.NoError(t, err)
	require.Equal(t, "rel", string(data))
}

func TestChownBranches(t *testing.T) {
	fsys := openTestFS(t)
	require.ErrorIs(t, fsys.Chown("/missing", 0, 0), os.ErrNotExist)

	writeTestFile(t, fsys, "/target", "t")
	require.NoError(t, fsys.Symlink("/target", "/link"))
	require.NoError(t, fsys.Chown("/link", os.Getuid(), os.Getgid()))

	require.NoError(t, fsys.Mkdir("/dir", 0755))
	writeTestFile(t, fsys, "/dir/rel", "x")
	require.NoError(t, fsys.Symlink("rel", "/dir/rel-link"))
	require.NoError(t, fsys.Chown("/dir/rel-link", os.Getuid(), os.Getgid()))

	// Chowning a dangling symlink fails; Lchown still updates the link.
	require.NoError(t, fsys.Symlink("/missing", "/broken"))
	require.Error(t, fsys.Chown("/broken", 0, 0))
	require.NoError(t, fsys.Lchown("/broken", 0, 0))
}

func TestSaveDataBranches(t *testing.T) {
	fsys := openTestFS(t)
	err := fsys.saveData(0, []byte("x"))
	require.ErrorIs(t, err, errNilIno)
	_, err = fsys.loadData(0)
	require.ErrorIs(t, err, errNilIno)

	node := newInode(0644)
	ino, err := fsys.saveInode(node)
	require.NoError(t, err)
	require.NoError(t, fsys.saveData(ino, []byte("bbolt")))
	data, err := fsys.loadData(ino)
	require.NoError(t, err)
	require.Equal(t, "bbolt", string(data))

	// Missing data decodes to an empty file.
	node2 := newInode(0644)
	ino2, err := fsys.saveInode(node2)
	require.NoError(t, err)
	data, err = fsys.loadData(ino2)
	require.NoError(t, err)
	require.Empty(t, data)

	// Content filesystem storage.
	content := newContentStorageFS(t)
	fsys.SetContentFS(content.AsContentFS())
	require.NoError(t, fsys.saveData(ino, []byte("external")))
	data, err = fsys.loadData(ino)
	require.NoError(t, err)
	require.Equal(t, "external", string(data))

	// Chunked storage.
	chunked, _ := chunkedStore(t, []byte(internal.SERIES), 66, 8)
	chunkedFS, err := chunked.Open("fs")
	require.NoError(t, err)
	cnode := newInode(0644)
	cino, err := chunkedFS.saveInode(cnode)
	require.NoError(t, err)
	require.NoError(t, chunkedFS.saveData(cino, []byte("chunked-data")))
	cnode.Size = int64(len("chunked-data"))
	_, err = chunkedFS.saveInode(cnode)
	require.NoError(t, err)
	data, err = chunkedFS.loadData(cino)
	require.NoError(t, err)
	require.Equal(t, "chunked-data", string(data))
}

func TestCreateSnapshotError(t *testing.T) {
	store, db := openEncStore(t, []byte(internal.SERIES), Config{})
	fsys, err := store.Open("fs")
	require.NoError(t, err)
	require.NoError(t, db.Close())

	_, err = fsys.CreateSnapshot("s")
	require.Error(t, err)
}

func TestStoreHelpers(t *testing.T) {
	store, _ := openEncStore(t, []byte("root"), Config{})
	require.Equal(t, [][]byte{[]byte("root")}, store.Root())

	root := store.Root()
	root[0][0] = 'X'
	require.Equal(t, byte('r'), store.Root()[0][0])

	var nilStore *Store
	require.Nil(t, nilStore.Root())
	require.ErrorIs(t, nilStore.Close(), ErrNilParam)
	_, err := nilStore.Open("x")
	require.ErrorIs(t, err, ErrNilParam)
	_, err = nilStore.OpenWithContentFS("x", nil)
	require.ErrorIs(t, err, ErrNilParam)
	require.ErrorIs(t, nilStore.DeleteFS("x"), ErrNilParam)

	_, err = store.Open("a/b")
	require.ErrorIs(t, err, ErrNilParam)

	fsys, err := store.OpenWithContentFS("actual", newContentStorageFS(t).AsContentFS())
	require.NoError(t, err)
	require.NotNil(t, fsys)

	names, err := store.FileSystems()
	require.NoError(t, err)
	require.Contains(t, names, "actual")

	// A plaintext filesystem has no user data until it holds a file.
	require.NoError(t, store.checkMode("actual"))
	has, err := store.hasUserData(store.bucketPath("actual"))
	require.NoError(t, err)
	require.False(t, has)

	f, err := fsys.OpenFile("/file", os.O_CREATE|os.O_WRONLY, 0644)
	require.NoError(t, err)
	_, err = f.Write([]byte("data"))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	has, err = store.hasUserData(store.bucketPath("actual"))
	require.NoError(t, err)
	require.True(t, has)

	require.ErrorIs(t, store.DeleteFS(""), ErrNilParam)
	require.ErrorIs(t, store.DeleteFS("missing"), os.ErrNotExist)
	require.NoError(t, store.DeleteFS("actual"))

	// DeleteFS on a store whose root bucket disappeared.
	emptyStore, _ := openEncStore(t, []byte("ghost"), Config{})
	require.ErrorIs(t, emptyStore.DeleteFS("x"), os.ErrNotExist)
}

func TestVerifyAll(t *testing.T) {
	ctx := context.Background()

	// Plaintext filesystems verify successfully.
	plain, _ := openEncStore(t, []byte(internal.SERIES), Config{})
	plainFS, err := plain.Open("fs")
	require.NoError(t, err)
	writeTestFile(t, plainFS, "/f", "data")
	require.NoError(t, plain.VerifyAll(ctx))

	// A corrupted encrypted inode fails verification.
	enc, encDB := openEncStore(t, []byte(internal.SERIES), Config{Secret: testEncKey(82), EncryptMetadata: true, EncryptContent: true})
	encFS, err := enc.Open("fs")
	require.NoError(t, err)
	writeTestFile(t, encFS, "/f", "data")
	require.NoError(t, enc.VerifyAll(ctx))

	require.NoError(t, encDB.Update(func(tx *bolt.Tx) error {
		bb, err := openBucket(tx, encFS.bucket)
		if err != nil {
			return err
		}
		b := newFsBucket(bb)
		c := b.inodes.Cursor()
		key, value := c.First()
		for key != nil && len(key) != 8 {
			key, value = c.Next()
		}
		require.NotNil(t, key)
		corrupt := append([]byte(nil), value...)
		corrupt[len(corrupt)-1] ^= 0xff
		return b.inodes.Put(key, corrupt)
	}))
	require.Error(t, enc.VerifyAll(ctx))
}

func TestSnapshotReleaseIdempotent(t *testing.T) {
	fsys := openTestFS(t)
	snap, err := fsys.CreateSnapshot("s")
	require.NoError(t, err)
	require.NoError(t, snap.Release())
	require.NoError(t, snap.Release())

	_, err = snap.Open("/f")
	require.ErrorIs(t, err, os.ErrClosed)
	_, err = snap.ReadFile("/f")
	require.ErrorIs(t, err, os.ErrClosed)
	_, err = snap.Stat("/f")
	require.ErrorIs(t, err, os.ErrClosed)
	_, err = snap.ReadDir("/")
	require.ErrorIs(t, err, os.ErrClosed)
	_, err = snap.Sub("/")
	require.ErrorIs(t, err, os.ErrClosed)
	_, err = snap.Readlink("/")
	require.ErrorIs(t, err, os.ErrClosed)
}

func TestNewFSRejectsCorruptRootInode(t *testing.T) {
	store, db := openEncStore(t, []byte(internal.SERIES), Config{})
	fsys, err := store.Open("fs")
	require.NoError(t, err)
	writeTestFile(t, fsys, "/f", "data")

	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		bb, err := openBucket(tx, fsys.bucket)
		if err != nil {
			return err
		}
		b := newFsBucket(bb)
		return b.inodes.Put(i2b(fsys.rootIno), []byte("garbage"))
	}))

	_, err = store.Open("fs")
	require.Error(t, err)
}

func TestHasUserDataKinds(t *testing.T) {
	store, _ := openEncStore(t, []byte(internal.SERIES), Config{})
	fsys, err := store.Open("fs")
	require.NoError(t, err)
	path := store.bucketPath("fs")

	has, err := store.hasUserData(path)
	require.NoError(t, err)
	require.False(t, has)

	// A symlink alone counts as user data.
	require.NoError(t, fsys.Symlink("/target", "/link"))
	has, err = store.hasUserData(path)
	require.NoError(t, err)
	require.True(t, has)

	// Content in chunks counts as user data.
	chunkStore, _ := chunkedStore(t, []byte(internal.SERIES), 67, 8)
	chunkFS, err := chunkStore.Open("fs")
	require.NoError(t, err)
	writeTestFile(t, chunkFS, "/f", "0123456789")
	has, err = chunkStore.hasUserData(chunkStore.bucketPath("fs"))
	require.NoError(t, err)
	require.True(t, has)

	// Content in the data bucket counts as user data.
	dataStore, _ := openEncStore(t, []byte(internal.SERIES), Config{})
	dataFS, err := dataStore.Open("fs")
	require.NoError(t, err)
	writeTestFile(t, dataFS, "/f", "data")
	has, err = dataStore.hasUserData(dataStore.bucketPath("fs"))
	require.NoError(t, err)
	require.True(t, has)

	_, err = store.OpenWithContentFS("a/b", nil)
	require.ErrorIs(t, err, ErrNilParam)
}

func TestSnapshotListingBoundaries(t *testing.T) {
	fsys := openTestFS(t)
	require.NoError(t, fsys.Mkdir("/dir", 0755))
	writeTestFile(t, fsys, "/dir/a", "a")
	writeTestFile(t, fsys, "/dir/b", "b")
	require.NoError(t, fsys.Mkdir("/empty", 0755))

	snap, err := fsys.CreateSnapshot("s")
	require.NoError(t, err)
	defer snap.Release()

	entries, err := snap.ReadDir("/dir")
	require.NoError(t, err)
	require.Len(t, entries, 2)

	entries, err = snap.ReadDir("/empty")
	require.NoError(t, err)
	require.Empty(t, entries)

	f, err := snap.Open("/dir")
	require.NoError(t, err)
	sf := f.(*snapshotFile)
	infos, err := sf.Readdir(2)
	require.NoError(t, err)
	require.Len(t, infos, 2)
	names, err := sf.Readdirnames(-1)
	require.NoError(t, err)
	require.Empty(t, names)

	f, err = snap.Open("/empty")
	require.NoError(t, err)
	empty := f.(*snapshotFile)
	infos, err = empty.Readdir(-1)
	require.NoError(t, err)
	require.Empty(t, infos)
	_, err = empty.Readdir(1)
	require.ErrorIs(t, err, io.EOF)
}

func openTestFS(t *testing.T) *FS {
	t.Helper()
	store, _ := openEncStore(t, []byte(internal.SERIES), Config{})
	fsys, err := store.Open("fs")
	require.NoError(t, err)
	return fsys
}

func TestSubFSWrappers(t *testing.T) {
	fsys := openTestFS(t)
	require.NoError(t, fsys.Mkdir("/dir", 0755))
	writeTestFile(t, fsys, "/dir/a.txt", "hello")

	sub := &subFS{fs: fsys, dir: "/dir"}
	require.Equal(t, "/dir/a.txt", sub.fullPath("a.txt"))
	require.Equal(t, "/dir/a.txt", sub.fullPath("/../a.txt"), "fullPath must stay inside the subtree")

	fi, err := sub.Stat("a.txt")
	require.NoError(t, err)
	require.Equal(t, "a.txt", fi.Name())

	data, err := sub.ReadFile("a.txt")
	require.NoError(t, err)
	require.Equal(t, "hello", string(data))

	entries, err := sub.ReadDir("/")
	require.NoError(t, err)
	require.Len(t, entries, 1)

	require.NoError(t, sub.Mkdir("d2", 0755))
	require.NoError(t, sub.Rename("a.txt", "b.txt"))
	require.NoError(t, sub.Chmod("b.txt", 0600))
	now := time.Now()
	require.NoError(t, sub.Chtimes("b.txt", now, now))
	require.NoError(t, sub.Chown("b.txt", os.Getuid(), os.Getgid()))

	f, err := sub.OpenFile("b.txt", os.O_RDWR, 0600)
	require.NoError(t, err)
	_, err = f.WriteString("-more")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	nested, err := sub.Sub("d2")
	require.NoError(t, err)
	require.NotNil(t, nested)
	subEntries, err := sub.ReadDir("d2")
	require.NoError(t, err)
	require.Empty(t, subEntries)

	_, err = sub.Sub("missing")
	require.Error(t, err)
	writeTestFile(t, fsys, "/dir/plain", "x")
	_, err = sub.Sub("plain")
	require.Error(t, err)

	require.NoError(t, sub.Remove("b.txt"))
	require.NoError(t, sub.Remove("plain"))
}

func TestFileInfoAndDirEntryHelpers(t *testing.T) {
	fsys := openTestFS(t)
	require.NoError(t, fsys.Mkdir("/dir", 0755))
	writeTestFile(t, fsys, "/dir/f", "abc")

	fi, err := fsys.Stat("/dir/f")
	require.NoError(t, err)
	require.False(t, fi.IsDir())
	require.Equal(t, int64(3), fi.Size())
	require.NotNil(t, fi.Sys())
	_, ok := fi.Sys().(*iNode)
	require.True(t, ok)

	dirInfo, err := fsys.Stat("/dir")
	require.NoError(t, err)
	require.True(t, dirInfo.IsDir())

	openFile, err := fsys.Open("/dir/f")
	require.NoError(t, err)
	fileInfo, err := openFile.Stat()
	require.NoError(t, err)
	require.False(t, fileInfo.(*fileinfo).IsDir())
	require.NotNil(t, fileInfo.(*fileinfo).Sys())
	require.NoError(t, openFile.Close())

	// fakeDirEntry is used by FastWalk callbacks.
	d := &fakeDirEntry{name: "x", isDir: true}
	require.Equal(t, "x", d.Name())
	require.True(t, d.IsDir())
	require.Equal(t, fs.ModeDir, d.Type())
	_, err = d.Info()
	require.Error(t, err)

	stub := &fakeDirEntry{name: "y", info: fi}
	info, err := stub.Info()
	require.NoError(t, err)
	require.Equal(t, "f", info.Name())
	require.Equal(t, os.FileMode(0), stub.Type())
}

func TestInodeStringAndSortHelpers(t *testing.T) {
	e1 := &entry{Name: "b", Ino: 2}
	e2 := &entry{Name: "a", Ino: 1}
	require.Equal(t, `"b":2`, e1.String())

	list := entries{e1, e2}
	require.Equal(t, `entries["b":2,"a":1]`, list.String())
	require.Equal(t, 2, list.Len())
	require.False(t, list.Less(0, 1))
	list.Swap(0, 1)
	require.True(t, list.Less(0, 1))

	names := nameSorter([]os.FileInfo{
		&fileinfo{name: "b", node: newInode(0)},
		&fileinfo{name: "a", node: newInode(0)},
	})
	require.Equal(t, 2, names.Len())
	require.False(t, names.Less(0, 1))
	names.Swap(0, 1)
	require.True(t, names.Less(0, 1))
}

func TestFastWalkHelpers(t *testing.T) {
	require.False(t, isPermissionError(nil))
	require.True(t, isPermissionError(os.ErrPermission))
	require.True(t, isPermissionError(errors.New("access is denied")))
	require.False(t, isPermissionError(errors.New("boom")))
}

func TestAEADEnabledHelper(t *testing.T) {
	var e *encState
	require.False(t, e.enabled())
	e = &encState{}
	require.True(t, e.enabled())
}

func TestChunkFullFileHelpers(t *testing.T) {
	store, _ := chunkedStore(t, []byte(internal.SERIES), 61, 8)
	fsys, err := store.Open("fs")
	require.NoError(t, err)
	writeTestFile(t, fsys, "/file", "0123456789abc")

	node, err := fsys.resolve("/file")
	require.NoError(t, err)

	require.NoError(t, fsys.db.View(func(tx *bolt.Tx) error {
		b, err := fsys.openFsBucket(tx)
		require.NoError(t, err)
		data, err := b.readAllChunks(node.Ino)
		require.NoError(t, err)
		require.Equal(t, "0123456789abc", string(data))
		return nil
	}))

	require.NoError(t, fsys.db.Update(func(tx *bolt.Tx) error {
		b, err := fsys.openFsBucketForWrite(tx)
		require.NoError(t, err)
		return b.writeAllChunks(node.Ino, []byte("abcdefghij"), 8)
	}))

	require.NoError(t, fsys.db.View(func(tx *bolt.Tx) error {
		b, err := fsys.openFsBucket(tx)
		require.NoError(t, err)
		data, err := b.readAllChunks(node.Ino)
		require.NoError(t, err)
		require.Equal(t, "abcdefghij", string(data))
		return nil
	}))

	// Partial range write and truncation through the FS wrappers.
	require.NoError(t, fsys.writeRange(node.Ino, 2, []byte("XY")))
	got, err := fsys.readRange(node.Ino, 0, 4)
	require.NoError(t, err)
	require.Equal(t, "abXY", string(got))

	require.NoError(t, fsys.truncateRange(node.Ino, 5))
	got, err = fsys.readRange(node.Ino, 0, 8)
	require.NoError(t, err)
	require.Equal(t, "abXYe\x00\x00\x00", string(got))

	// Whole-file helpers.
	require.NoError(t, fsys.saveChunkedData(node.Ino, []byte("zzzz")))
	got, err = fsys.loadChunkedData(node.Ino)
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(got, []byte("zzzz")))

	var nilBucket *fsBucket
	data, err := nilBucket.readAllChunks(1)
	require.NoError(t, err)
	require.Nil(t, data)
	require.ErrorIs(t, nilBucket.writeAllChunks(1, nil, 8), os.ErrInvalid)
	require.ErrorIs(t, nilBucket.writeChunk(1, 0, []byte("x")), os.ErrInvalid)
	got, err = nilBucket.readChunk(1, 0)
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestSnapshotFSWrappers(t *testing.T) {
	fsys := openTestFS(t)
	require.NoError(t, fsys.Mkdir("/dir", 0755))
	writeTestFile(t, fsys, "/dir/f.txt", "snapshot")

	snap, err := fsys.CreateSnapshot("s")
	require.NoError(t, err)
	defer snap.Release()

	require.ErrorIs(t, snap.Chdir("/dir"), os.ErrPermission)
	wd, err := snap.Getwd()
	require.NoError(t, err)
	require.Equal(t, "/", wd)
	require.NotEmpty(t, snap.TempDir())

	_, err = snap.Create("/x")
	require.ErrorIs(t, err, os.ErrPermission)
	err = snap.Mkdir("/x", 0755)
	require.ErrorIs(t, err, os.ErrPermission)
	require.ErrorIs(t, snap.MkdirAll("/x", 0755), os.ErrPermission)
	require.ErrorIs(t, snap.Remove("/x"), os.ErrPermission)
	require.ErrorIs(t, snap.RemoveAll("/x"), os.ErrPermission)
	require.ErrorIs(t, snap.Truncate("/x", 0), os.ErrPermission)
	require.ErrorIs(t, snap.Chmod("/x", 0600), os.ErrPermission)
	require.ErrorIs(t, snap.Chown("/x", 0, 0), os.ErrPermission)
	require.ErrorIs(t, snap.Chtimes("/x", time.Now(), time.Now()), os.ErrPermission)
	require.ErrorIs(t, snap.Rename("/x", "/y"), os.ErrPermission)

	f, err := snap.OpenFile("/dir/f.txt", os.O_RDONLY, 0)
	require.NoError(t, err)
	require.Equal(t, "snapshot", string(mustReadAll(t, f)))
	require.NoError(t, f.Close())

	_, err = snap.OpenFile("/dir/f.txt", os.O_WRONLY, 0)
	require.ErrorIs(t, err, os.ErrPermission)

	sub, err := snap.Sub("/dir")
	require.NoError(t, err)
	entries, err := fs.ReadDir(sub, ".")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	data, err := fs.ReadFile(sub, "f.txt")
	require.NoError(t, err)
	require.Equal(t, "snapshot", string(data))

	_, err = snap.Sub("/dir/f.txt")
	require.Error(t, err)

	// snapshotSubFS wrappers.
	ss := &snapshotSubFS{snapshot: snap, dir: "/dir"}
	require.Equal(t, "/dir/f.txt", ss.fullPath("f.txt"))
	_, err = ss.OpenFile("f.txt", os.O_RDONLY, 0)
	require.NoError(t, err)
	require.ErrorIs(t, ss.Mkdir("x", 0755), os.ErrPermission)
	require.ErrorIs(t, ss.Remove("x"), os.ErrPermission)
	require.ErrorIs(t, ss.Rename("x", "y"), os.ErrPermission)
	require.ErrorIs(t, ss.Chmod("x", 0600), os.ErrPermission)
	require.ErrorIs(t, ss.Chtimes("x", time.Now(), time.Now()), os.ErrPermission)
	require.ErrorIs(t, ss.Chown("x", 0, 0), os.ErrPermission)
	_, err = ss.Stat("f.txt")
	require.NoError(t, err)
	_, err = ss.ReadDir("/")
	require.NoError(t, err)
	_, err = ss.ReadFile("f.txt")
	require.NoError(t, err)
	_, err = ss.Sub("missing")
	require.Error(t, err)
	_, err = ss.Sub("f.txt")
	require.Error(t, err)
}

func mustReadAll(t *testing.T, f interface{ Read([]byte) (int, error) }) []byte {
	t.Helper()
	var out []byte
	buf := make([]byte, 4)
	for {
		n, err := f.Read(buf)
		out = append(out, buf[:n]...)
		if err == io.EOF {
			return out
		}
		require.NoError(t, err)
	}
}

func TestSnapshotFileMethods(t *testing.T) {
	fsys := openTestFS(t)
	require.NoError(t, fsys.Mkdir("/dir", 0755))
	writeTestFile(t, fsys, "/dir/f.txt", "0123456789")
	writeTestFile(t, fsys, "/dir/g.txt", "g")

	snap, err := fsys.CreateSnapshot("s")
	require.NoError(t, err)
	defer snap.Release()

	fi, err := snap.Open("/dir/f.txt")
	require.NoError(t, err)
	f := fi.(*snapshotFile)
	require.Equal(t, "/dir/f.txt", f.Name())

	buf := make([]byte, 4)
	n, err := f.ReadAt(buf, 2)
	require.NoError(t, err)
	require.Equal(t, 4, n)
	require.Equal(t, "2345", string(buf))

	n, err = f.ReadAt(buf, 9)
	require.Equal(t, io.EOF, err)
	require.Equal(t, 1, n)

	_, err = f.ReadAt(buf, -1)
	require.Error(t, err)

	for _, tc := range []struct {
		off, want int64
		err       bool
	}{
		{0, 0, false},
		{2, 2, false},
		{0, 10, false},
	} {
		if tc.off == 0 && tc.want == 10 {
			got, err := f.Seek(0, io.SeekEnd)
			require.NoError(t, err)
			require.Equal(t, int64(10), got)
			continue
		}
		got, err := f.Seek(tc.off, io.SeekStart)
		require.Equal(t, tc.err, err != nil)
		require.Equal(t, tc.want, got)
	}
	_, err = f.Seek(0, 99)
	require.Error(t, err)
	_, err = f.Seek(-100, io.SeekStart)
	require.Error(t, err)

	require.ErrorIs(t, f.Truncate(0), os.ErrPermission)
	_, err = f.Write([]byte("x"))
	require.ErrorIs(t, err, os.ErrPermission)
	_, err = f.WriteAt([]byte("x"), 0)
	require.ErrorIs(t, err, os.ErrPermission)
	_, err = f.WriteString("x")
	require.ErrorIs(t, err, os.ErrPermission)
	require.NoError(t, f.Sync())
	_, err = f.Stat()
	require.NoError(t, err)
	require.NoError(t, f.Close())

	// Directory files expose Readdir/ReadDir/Readdirnames.
	di, err := snap.Open("/dir")
	require.NoError(t, err)
	dir := di.(*snapshotFile)
	_, err = dir.Read(buf)
	require.True(t, errors.Is(err, syscall.EISDIR))
	infos, err := dir.Readdir(1)
	require.NoError(t, err)
	require.Len(t, infos, 1)
	infos, err = dir.Readdir(-1)
	require.NoError(t, err)
	require.Len(t, infos, 1)
	_, err = dir.Readdir(1)
	require.Equal(t, io.EOF, err)

	dir2, err := snap.Open("/dir")
	require.NoError(t, err)
	d := dir2.(*snapshotFile)
	entries, err := d.ReadDir(1)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	_, err = d.ReadDir(1)
	require.NoError(t, err)
	_, err = d.ReadDir(1)
	require.Equal(t, io.EOF, err)

	dir3, err := snap.Open("/dir")
	require.NoError(t, err)
	d3 := dir3.(*snapshotFile)
	names, err := d3.Readdirnames(-1)
	require.NoError(t, err)
	require.Len(t, names, 2)

	// A released snapshot closes its files.
	rel, err := fsys.CreateSnapshot("r")
	require.NoError(t, err)
	rf, err := rel.Open("/dir/f.txt")
	require.NoError(t, err)
	require.NoError(t, rel.Release())
	_, err = rf.Read(buf)
	require.ErrorIs(t, err, os.ErrClosed)
	_, err = rf.ReadAt(buf, 0)
	require.ErrorIs(t, err, os.ErrClosed)
	_, err = rf.Seek(0, io.SeekStart)
	require.ErrorIs(t, err, os.ErrClosed)
	_, err = rf.Stat()
	require.ErrorIs(t, err, os.ErrClosed)
	_, err = rf.Readdir(-1)
	require.ErrorIs(t, err, os.ErrClosed)
	_, err = rf.ReadDir(-1)
	require.ErrorIs(t, err, os.ErrClosed)
	_, err = rf.Readdirnames(-1)
	require.ErrorIs(t, err, os.ErrClosed)
	require.ErrorIs(t, rel.Chdir("/"), os.ErrPermission)
	_, err = rel.Getwd()
	require.NoError(t, err)
	_, err = rel.Open("/x")
	require.Error(t, err)
}

func TestSnapshotCopyAndManager(t *testing.T) {
	// Copying out of a snapshot writes to the same database while the
	// snapshot's read transaction is open. Pre-size the mmap so the write
	// never needs to remap (which bbolt would block on until the snapshot
	// closes).
	db, err := bolt.Open(filepath.Join(t.TempDir(), "copy.db"), 0600, &bolt.Options{
		Timeout:         time.Second,
		InitialMmapSize: 64 << 20,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	store, err := Open(context.Background(), db, Config{Root: [][]byte{[]byte(internal.SERIES)}})
	require.NoError(t, err)
	fsys, err := store.Open("fs")
	require.NoError(t, err)
	require.NoError(t, fsys.Mkdir("/src", 0755))
	writeTestFile(t, fsys, "/src/a.txt", "A")
	writeTestFile(t, fsys, "/src/b.txt", "B")

	snap, err := fsys.CreateSnapshot("s")
	require.NoError(t, err)
	defer snap.Release()

	require.NoError(t, snap.CopyToFS("/src/a.txt", "/copied.txt"))
	data, err := fsys.ReadFile("/copied.txt")
	require.NoError(t, err)
	require.Equal(t, "A", string(data))

	require.NoError(t, snap.CopyToFS("/src", "/copied-dir"))
	data, err = fsys.ReadFile("/copied-dir/b.txt")
	require.NoError(t, err)
	require.Equal(t, "B", string(data))

	dirInfo, err := fsys.Stat("/copied-dir")
	require.NoError(t, err)
	require.True(t, dirInfo.IsDir())

	// CopyToFS on a released snapshot.
	rel, err := fsys.CreateSnapshot("rel")
	require.NoError(t, err)
	require.NoError(t, rel.Release())
	require.ErrorIs(t, rel.CopyToFS("/src/a.txt", "/x"), os.ErrClosed)

	mgr := fsys.NewSnapshotManager()
	s1, err := mgr.Create("one")
	require.NoError(t, err)
	_, err = mgr.Create("one")
	require.ErrorIs(t, err, os.ErrExist)
	got, ok := mgr.Get("one")
	require.True(t, ok)
	require.Same(t, s1, got)
	require.Equal(t, []string{"one"}, mgr.List())
	require.NoError(t, mgr.Delete("one"))
	require.ErrorIs(t, mgr.Delete("one"), os.ErrNotExist)
}

func TestSymlinkAndLchown(t *testing.T) {
	fsys := openTestFS(t)
	writeTestFile(t, fsys, "/target.txt", "target")

	require.NoError(t, fsys.Symlink("/target.txt", "/link"))
	link, err := fsys.Readlink("/link")
	require.NoError(t, err)
	require.Equal(t, "/target.txt", link)

	// Following the link works.
	data, err := fsys.ReadFile("/link")
	require.NoError(t, err)
	require.Equal(t, "target", string(data))

	// Lstat does not follow it.
	info, err := fsys.Lstat("/link")
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink)

	require.NoError(t, fsys.Lchown("/link", os.Getuid(), os.Getgid()))
	require.Error(t, fsys.Lchown("/missing", 0, 0))
	require.NoError(t, fsys.Lchown("/target.txt", os.Getuid(), os.Getgid()))

	_, err = fsys.Readlink("/target.txt")
	require.Error(t, err)
	_, err = fsys.Readlink("/missing")
	require.Error(t, err)

	// A symlink cycle is rejected by the depth bound.
	require.NoError(t, fsys.Symlink("/loop2", "/loop1"))
	require.NoError(t, fsys.Symlink("/loop1", "/loop2"))
	_, err = fsys.ReadFile("/loop1")
	require.Error(t, err)
}

func TestFileErrorBranches(t *testing.T) {
	fsys := openTestFS(t)
	writeTestFile(t, fsys, "/f", "data")

	f, err := fsys.OpenFile("/f", os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.Read(make([]byte, 1))
	require.Error(t, err)
	require.NoError(t, f.Close())
	_, err = f.Read(make([]byte, 1))
	require.ErrorIs(t, err, os.ErrClosed)

	r, err := fsys.OpenFile("/f", os.O_RDONLY, 0)
	require.NoError(t, err)
	_, err = r.Write([]byte("x"))
	require.Error(t, err)
	require.NoError(t, r.Close())

	dir, err := fsys.OpenFile("/", os.O_RDONLY, 0)
	require.NoError(t, err)
	_, err = dir.Read(make([]byte, 1))
	require.Error(t, err)
	_, err = dir.Seek(0, 99)
	require.Error(t, err)
	require.NoError(t, dir.Close())

	require.NoError(t, fsys.Chmod("/f", 0444))
	_, err = fsys.OpenFile("/f", os.O_WRONLY, 0)
	require.Error(t, err)
	require.NoError(t, fsys.Chmod("/f", 0644))

	// WriteAt bounds.
	wr, err := fsys.OpenFile("/f", os.O_RDWR, 0)
	require.NoError(t, err)
	_, err = wr.WriteAt(make([]byte, 4), -1)
	require.Error(t, err)
	_, err = wr.WriteAt(make([]byte, 4), maxFileSize)
	require.Error(t, err)
	require.NoError(t, wr.Close())

	// Readdir on a regular file.
	rf, err := fsys.Open("/f")
	require.NoError(t, err)
	_, err = rf.Readdir(-1)
	require.Error(t, err)
	_, err = rf.ReadDir(-1)
	require.Error(t, err)
	_, err = rf.Readdirnames(-1)
	require.Error(t, err)
	require.NoError(t, rf.Close())

	// Empty and partial directory listings.
	dirFile, err := fsys.Open("/")
	require.NoError(t, err)
	infos, err := dirFile.Readdir(0)
	require.NoError(t, err)
	require.NotEmpty(t, infos)
	names, err := dirFile.Readdirnames(0)
	require.NoError(t, err)
	require.Empty(t, names)
	require.NoError(t, dirFile.Close())
}

func TestInoToPath(t *testing.T) {
	require.Equal(t, "/00/0000000000000001", path.Clean(inoToPath(1)))
	require.Equal(t, "/ff/ffffffffffffffff", path.Clean(inoToPath(^uint64(0))))
}

func TestInodeBinaryRoundTrip(t *testing.T) {
	n := newInode(os.ModeDir | 0755)
	n.Ino = 7
	n.Nlink = 2
	n.Size = 42
	n.Uid = 1
	n.Gid = 2
	n.SetMtime(time.Unix(100, 0))
	n.Children = entries{{Name: "a", Ino: 1}}

	raw, err := encodeInode(n)
	require.NoError(t, err)
	var out iNode
	require.NoError(t, decodeInode(raw, &out))
	require.Equal(t, uint64(7), out.Ino)
	require.Equal(t, uint64(2), out.Nlink)
	require.Equal(t, int64(42), out.Size)
	require.Len(t, out.Children, 1)
}

func TestFSEncStateAccessor(t *testing.T) {
	plain := openTestFS(t)
	require.Nil(t, plain.encState())

	store, _ := openEncStore(t, []byte(internal.SERIES), Config{Secret: testEncKey(81), EncryptContent: true, Root: [][]byte{[]byte(internal.SERIES)}})
	encrypted, err := store.Open("fs")
	require.NoError(t, err)
	require.NotNil(t, encrypted.encState())
}

func testFSKey() []byte {
	key := make([]byte, KeySize)
	for i := range key {
		key[i] = byte(i + 1)
	}
	return key
}

// openEncryptedFSForTest opens a filesystem whose content is encrypted in the
// bbolt data bucket.
func openEncryptedFSForTest(t *testing.T) *FS {
	t.Helper()

	db, err := bolt.Open(filepath.Join(t.TempDir(), "enc.db"), 0644, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	store, err := Open(context.Background(), db, Config{Secret: testFSKey(), EncryptContent: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	filesystem, err := store.Open("")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	return filesystem
}

func openEncryptedFSWithContentForTest(t *testing.T, contentFS ContentFS) *FS {
	t.Helper()

	db, err := bolt.Open(filepath.Join(t.TempDir(), "enc-content.db"), 0644, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	store, err := Open(context.Background(), db, Config{Secret: testFSKey(), EncryptContent: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	filesystem, err := store.OpenWithContentFS("", contentFS)
	if err != nil {
		t.Fatalf("OpenWithContentFS: %v", err)
	}
	return filesystem
}

// TestRenameDirectoryIntoOwnSubtree guards F1: the subtree must stay reachable.
func TestRenameDirectoryIntoOwnSubtree(t *testing.T) {
	fsys, err := openFSForTest(t, filepath.Join(t.TempDir(), "rename.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.Mkdir("/a", 0755); err != nil {
		t.Fatal(err)
	}
	writeStoreFile(t, fsys, "/a/f.txt", "keep")

	for _, dst := range []string{"/a/c", "/a/c/d", "/a"} {
		if err := fsys.Rename("/a", dst); err == nil {
			t.Fatalf("Rename(/a, %q) succeeded, want an error", dst)
		}
	}

	data, err := fsys.ReadFile("/a/f.txt")
	if err != nil || string(data) != "keep" {
		t.Fatalf("source was damaged: content %q, err %v", data, err)
	}
}

// TestCopyDirectoryIntoOwnSubtree guards F1 for Copy.
func TestCopyDirectoryIntoOwnSubtree(t *testing.T) {
	fsys, err := openFSForTest(t, filepath.Join(t.TempDir(), "copy.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.Mkdir("/a", 0755); err != nil {
		t.Fatal(err)
	}
	writeStoreFile(t, fsys, "/a/f.txt", "keep")

	if err := fsys.Copy("/a", "/a/c"); err == nil {
		t.Fatal("Copy(/a, /a/c) succeeded, want an error")
	}
	data, err := fsys.ReadFile("/a/f.txt")
	if err != nil || string(data) != "keep" {
		t.Fatalf("source was damaged: content %q, err %v", data, err)
	}
}

// TestEncryptContentWithExternalContentFS guards F2: the external store must
// never hold the plaintext.
func TestEncryptContentWithExternalContentFS(t *testing.T) {
	content := newContentStorageFS(t)
	fsys := openEncryptedFSWithContentForTest(t, content.AsContentFS())

	const secret = "top-secret-payload"
	writeStoreFile(t, fsys, "/secret.txt", secret)

	info, err := fsys.Stat("/secret.txt")
	if err != nil {
		t.Fatal(err)
	}
	ino := info.Sys().(*iNode).Ino
	raw, err := content.ReadFile(inoToPath(ino))
	if err != nil {
		t.Fatalf("read external content: %v", err)
	}
	if bytes.Contains(raw, []byte(secret)) || string(raw) == secret {
		t.Fatalf("external content leaks the plaintext: %q", raw)
	}

	data, err := fsys.ReadFile("/secret.txt")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != secret {
		t.Fatalf("content = %q, want %q", data, secret)
	}
}

// TestUmaskAppliedToCreatedEntries guards F4.
func TestUmaskAppliedToCreatedEntries(t *testing.T) {
	fsys, err := openFSForTest(t, filepath.Join(t.TempDir(), "umask.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	fsys.SetUmask(0077)

	f, err := fsys.Create("/private.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := fsys.Stat("/private.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0700 {
		t.Fatalf("file perm = %o, want 0700", got)
	}

	if err := fsys.Mkdir("/private", 0777); err != nil {
		t.Fatal(err)
	}
	info, err = fsys.Stat("/private")
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0700 {
		t.Fatalf("dir perm = %o, want 0700", got)
	}
}

// TestRemoveRootIsBusy guards F15.
func TestRemoveRootIsBusy(t *testing.T) {
	fsys, err := openFSForTest(t, filepath.Join(t.TempDir(), "root.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	err = fsys.Remove("/")
	if !errors.Is(err, syscall.EBUSY) {
		t.Fatalf("Remove(/) = %v, want EBUSY", err)
	}
}

// TestRenameReplacesExistingFile guards F9.
func TestRenameReplacesExistingFile(t *testing.T) {
	fsys, err := openFSForTest(t, filepath.Join(t.TempDir(), "replace.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	writeStoreFile(t, fsys, "/src.txt", "source")
	writeStoreFile(t, fsys, "/dst.txt", "destination")

	if err := fsys.Rename("/src.txt", "/dst.txt"); err != nil {
		t.Fatalf("Rename over existing file: %v", err)
	}
	data, err := fsys.ReadFile("/dst.txt")
	if err != nil || string(data) != "source" {
		t.Fatalf("dst content = %q, %v; want source", data, err)
	}
	if _, err := fsys.Stat("/src.txt"); !os.IsNotExist(err) {
		t.Fatalf("source still exists after rename: %v", err)
	}
}

// TestRenameAcrossDirectoriesIsConsistent guards F10.
func TestRenameAcrossDirectoriesIsConsistent(t *testing.T) {
	fsys, err := openFSForTest(t, filepath.Join(t.TempDir(), "cross.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.MkdirAll("/d1", 0755); err != nil {
		t.Fatal(err)
	}
	if err := fsys.MkdirAll("/d2", 0755); err != nil {
		t.Fatal(err)
	}
	writeStoreFile(t, fsys, "/d1/f.txt", "moved")

	if err := fsys.Rename("/d1/f.txt", "/d2/f.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if _, err := fsys.Stat("/d1/f.txt"); !os.IsNotExist(err) {
		t.Fatalf("old name still resolves: %v", err)
	}
	data, err := fsys.ReadFile("/d2/f.txt")
	if err != nil || string(data) != "moved" {
		t.Fatalf("new name content = %q, %v", data, err)
	}
}

// TestSnapshotSurvivesReadError guards F12: one corrupt file must not end the
// snapshot's shared transaction.
func TestSnapshotSurvivesReadError(t *testing.T) {
	fsys := openEncryptedFSForTest(t)

	writeStoreFile(t, fsys, "/good.txt", "good")
	writeStoreFile(t, fsys, "/bad.txt", "bad")

	info, err := fsys.Stat("/bad.txt")
	if err != nil {
		t.Fatal(err)
	}
	ino := info.Sys().(*iNode).Ino
	if err := fsys.db.Update(func(tx *bolt.Tx) error {
		b, err := fsys.openFsBucket(tx)
		if err != nil {
			return err
		}
		raw := b.data.Get(i2b(ino))
		if len(raw) == 0 {
			return errors.New("no data for inode")
		}
		corrupt := append([]byte(nil), raw...)
		corrupt[len(corrupt)-1] ^= 0xFF
		return b.data.Put(i2b(ino), corrupt)
	}); err != nil {
		t.Fatalf("corrupt data: %v", err)
	}

	snap, err := fsys.CreateSnapshot("s")
	if err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	defer snap.Release()

	if _, err := snap.ReadFile("/bad.txt"); err == nil {
		t.Fatal("corrupt file was readable")
	}
	data, err := snap.ReadFile("/good.txt")
	if err != nil {
		t.Fatalf("good file unreadable after a bad read: %v", err)
	}
	if string(data) != "good" {
		t.Fatalf("good file content = %q", data)
	}

	// Release must not double-rollback or panic.
	if err := snap.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

// TestRootPathValidation guards F19.
func TestRootPathValidation(t *testing.T) {
	db, err := bolt.Open(filepath.Join(t.TempDir(), "root.db"), 0644, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	for _, root := range [][][]byte{
		{[]byte("a/b")},
		{[]byte("..")},
		{[]byte(".")},
	} {
		if _, err := Open(context.Background(), db, Config{Root: root}); err == nil {
			t.Fatalf("Open with root %q succeeded, want an error", root)
		}
	}

	store, err := Open(context.Background(), db, Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a/b", "..", "."} {
		if _, err := store.Open(name); err == nil {
			t.Fatalf("store.Open(%q) succeeded, want an error", name)
		}
	}
}

// TestWalkAndReadmeSignatures ensures the documented helpers still compose.
func TestWalkAndReadmeSignatures(t *testing.T) {
	fsys, err := openFSForTest(t, filepath.Join(t.TempDir(), "walk.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	writeStoreFile(t, fsys, "/a.txt", "x")

	var names []string
	if err := Walk(fsys, "/", func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		names = append(names, path.Clean(p))
		return nil
	}); err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if !strings.Contains(strings.Join(names, ","), "/a.txt") {
		t.Fatalf("Walk did not visit the file: %v", names)
	}
}
