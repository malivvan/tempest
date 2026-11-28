package fstree

import (
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	"github.com/malivvan/tempest/blobutil"
)

// CopyOnReadFS is a two-tier file system: reads are served from the primary
// filer, and every successful read is copied into the cache filer so the next
// read can be served locally.
//
// It is the seam for putting a hot layer in front of a slow backend: the
// primary can be an `S3FS` or `HTTPFS` (see the in-package backends) and the
// cache a local `OSFS` or an `*FS` in bbolt. Writes go to the primary and, on a
// best-effort basis, to the cache; a cache that is missing a file is never a
// read error, because the primary is authoritative.
//
// It satisfies blobutil.Filer (and the write-only extras `Truncate` and
// `RemoveAll`); wrap it with blobutil.ExtendFiler for chdir-relative access.
type CopyOnReadFS struct {
	primary blobutil.Filer // authoritative file system
	cache   blobutil.Filer // best-effort read cache
}

// NewCopyOnReadFS returns a file system that reads from primary and caches
// successful reads in cache.
func NewCopyOnReadFS(primary, cache blobutil.Filer) *CopyOnReadFS {
	return &CopyOnReadFS{primary: primary, cache: cache}
}

// OpenFile opens a file, serving reads from the primary and caching them, or
// falling back to the cache when the primary cannot open the name.
func (fs *CopyOnReadFS) OpenFile(name string, flag int, perm os.FileMode) (blobutil.File, error) {
	primaryFile, primaryErr := fs.primary.OpenFile(name, flag, perm)

	// A write opens the file in both tiers so the cache stays consistent.
	if flag&(os.O_CREATE|os.O_WRONLY|os.O_RDWR) != 0 {
		if primaryErr != nil {
			return primaryFile, primaryErr
		}
		var cacheFile blobutil.File
		if fs.cache != nil {
			cacheFile, _ = fs.cache.OpenFile(name, flag, perm)
		}
		return &copyOnReadFile{primary: primaryFile, cache: cacheFile, name: name, fs: fs}, nil
	}

	if primaryErr != nil {
		// The cache can still answer when the primary is unreachable.
		if fs.cache != nil {
			if cacheFile, cacheErr := fs.cache.OpenFile(name, flag, perm); cacheErr == nil {
				return cacheFile, nil
			}
		}
		return nil, primaryErr
	}
	return &copyOnReadFile{primary: primaryFile, name: name, fs: fs}, nil
}

// Mkdir creates the directory in the primary and, best effort, in the cache.
func (fs *CopyOnReadFS) Mkdir(name string, perm os.FileMode) error {
	err := fs.primary.Mkdir(name, perm)
	if fs.cache != nil {
		_ = fs.cache.Mkdir(name, perm)
	}
	return err
}

// Remove removes the name from the primary and, best effort, from the cache.
func (fs *CopyOnReadFS) Remove(name string) error {
	err := fs.primary.Remove(name)
	if fs.cache != nil {
		_ = fs.cache.Remove(name)
	}
	return err
}

// Rename renames the path in the primary and, best effort, in the cache.
func (fs *CopyOnReadFS) Rename(oldpath, newpath string) error {
	err := fs.primary.Rename(oldpath, newpath)
	if fs.cache != nil {
		_ = fs.cache.Rename(oldpath, newpath)
	}
	return err
}

// Stat reports the primary's view and falls back to the cache.
func (fs *CopyOnReadFS) Stat(name string) (os.FileInfo, error) {
	info, err := fs.primary.Stat(name)
	if err != nil && fs.cache != nil {
		return fs.cache.Stat(name)
	}
	return info, err
}

// Chmod changes the mode in the primary and, best effort, in the cache.
func (fs *CopyOnReadFS) Chmod(name string, mode os.FileMode) error {
	err := fs.primary.Chmod(name, mode)
	if fs.cache != nil {
		_ = fs.cache.Chmod(name, mode)
	}
	return err
}

// Chtimes updates the times in the primary and, best effort, in the cache.
func (fs *CopyOnReadFS) Chtimes(name string, atime, mtime time.Time) error {
	err := fs.primary.Chtimes(name, atime, mtime)
	if fs.cache != nil {
		_ = fs.cache.Chtimes(name, atime, mtime)
	}
	return err
}

// Chown changes ownership in the primary and, best effort, in the cache.
func (fs *CopyOnReadFS) Chown(name string, uid, gid int) error {
	err := fs.primary.Chown(name, uid, gid)
	if fs.cache != nil {
		_ = fs.cache.Chown(name, uid, gid)
	}
	return err
}

// Truncate truncates the file through OpenFile, so both tiers see the change.
func (fs *CopyOnReadFS) Truncate(name string, size int64) error {
	f, err := fs.OpenFile(name, os.O_WRONLY, 0o666)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Truncate(size)
}

// RemoveAll removes the path and its children from both tiers.
func (fs *CopyOnReadFS) RemoveAll(path string) error {
	err := corRemoveAll(fs.primary, path)
	if fs.cache != nil {
		_ = corRemoveAll(fs.cache, path)
	}
	return err
}

// ReadDir reads the directory from the primary and falls back to the cache.
func (fs *CopyOnReadFS) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := fs.primary.ReadDir(name)
	if err != nil && fs.cache != nil {
		return fs.cache.ReadDir(name)
	}
	return entries, err
}

// ReadFile reads the whole file from the primary, caches it on success, and
// falls back to the cache when the primary cannot serve it.
func (fs *CopyOnReadFS) ReadFile(name string) ([]byte, error) {
	data, err := fs.primary.ReadFile(name)
	if err != nil {
		if fs.cache != nil {
			return fs.cache.ReadFile(name)
		}
		return nil, err
	}
	if len(data) > 0 && fs.cache != nil {
		_ = cacheWholeFile(fs.cache, name, data)
	}
	return data, nil
}

// Sub returns a read-only fs.FS rooted at dir.
func (fs *CopyOnReadFS) Sub(dir string) (fs.FS, error) {
	return blobutil.FilerToFS(fs, dir)
}

// corMkdirAll creates the missing ancestors of dir in filer. A minimal Filer only
// offers Mkdir, and the cache starts empty, so a cached path needs its
// directories before the file itself can be created.
func corMkdirAll(filer blobutil.Filer, dir string) {
	dir = path.Clean("/" + dir)
	if dir == "/" {
		return
	}
	cur := ""
	for _, part := range strings.Split(strings.TrimPrefix(dir, "/"), "/") {
		cur += "/" + part
		_ = filer.Mkdir(cur, 0o755)
	}
}

// cacheWholeFile writes data to the cache in one open, which is what keeps the
// cache coherent after a whole-file read.
func cacheWholeFile(cache blobutil.Filer, name string, data []byte) error {
	corMkdirAll(cache, path.Dir(name))
	f, err := cache.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// copyOnReadFile pairs the primary handle with the cache handle of the same
// name. Reads from the primary are mirrored into the cache.
type copyOnReadFile struct {
	primary blobutil.File
	cache   blobutil.File
	name    string
	fs      *CopyOnReadFS
}

// Name returns the file name.
func (f *copyOnReadFile) Name() string { return f.name }

// Read reads from the primary and mirrors the bytes into the cache.
func (f *copyOnReadFile) Read(b []byte) (int, error) {
	n, err := f.primary.Read(b)
	if n > 0 && f.fs != nil && f.fs.cache != nil {
		if f.cache == nil {
			// Open the cache lazily: a file that is never read is never cached.
			corMkdirAll(f.fs.cache, path.Dir(f.name))
			if cacheFile, cacheErr := f.fs.cache.OpenFile(f.name, os.O_CREATE|os.O_WRONLY, 0o644); cacheErr == nil {
				f.cache = cacheFile
			}
		}
		if f.cache != nil {
			_, _ = f.cache.Write(b[:n])
		}
	}
	return n, err
}

// ReadAt reads at an offset from the primary.
func (f *copyOnReadFile) ReadAt(b []byte, off int64) (int, error) { return f.primary.ReadAt(b, off) }

// Write writes to the primary and mirrors the bytes into the cache.
func (f *copyOnReadFile) Write(b []byte) (int, error) {
	n, err := f.primary.Write(b)
	if n > 0 && f.cache != nil {
		_, _ = f.cache.Write(b[:n])
	}
	return n, err
}

// WriteAt writes at an offset to the primary and mirrors it into the cache.
func (f *copyOnReadFile) WriteAt(b []byte, off int64) (int, error) {
	n, err := f.primary.WriteAt(b, off)
	if n > 0 && f.cache != nil {
		_, _ = f.cache.WriteAt(b[:n], off)
	}
	return n, err
}

// WriteString writes a string to the primary and mirrors it into the cache.
func (f *copyOnReadFile) WriteString(s string) (int, error) {
	n, err := f.primary.WriteString(s)
	if n > 0 && f.cache != nil {
		_, _ = f.cache.WriteString(s)
	}
	return n, err
}

// Close closes both handles and reports the primary's error.
func (f *copyOnReadFile) Close() error {
	err := f.primary.Close()
	if f.cache != nil {
		_ = f.cache.Close()
	}
	return err
}

// Seek seeks in both handles.
func (f *copyOnReadFile) Seek(offset int64, whence int) (int64, error) {
	ret, err := f.primary.Seek(offset, whence)
	if f.cache != nil {
		_, _ = f.cache.Seek(offset, whence)
	}
	return ret, err
}

// Stat reports the primary's file info.
func (f *copyOnReadFile) Stat() (os.FileInfo, error) { return f.primary.Stat() }

// Sync syncs both handles.
func (f *copyOnReadFile) Sync() error {
	err := f.primary.Sync()
	if f.cache != nil {
		_ = f.cache.Sync()
	}
	return err
}

// Truncate truncates both handles.
func (f *copyOnReadFile) Truncate(size int64) error {
	err := f.primary.Truncate(size)
	if f.cache != nil {
		_ = f.cache.Truncate(size)
	}
	return err
}

// Readdir reads directory entries from the primary, without "." and "..".
func (f *copyOnReadFile) Readdir(n int) ([]os.FileInfo, error) {
	entries, err := f.primary.Readdir(n)
	if err != nil {
		return entries, err
	}
	filtered := make([]os.FileInfo, 0, len(entries))
	for _, entry := range entries {
		if entry.Name() != "." && entry.Name() != ".." {
			filtered = append(filtered, entry)
		}
	}
	return filtered, nil
}

// Readdirnames reads directory entry names from the primary, without "." and
// "..".
func (f *copyOnReadFile) Readdirnames(n int) ([]string, error) {
	names, err := f.primary.Readdirnames(n)
	if err != nil {
		return names, err
	}
	filtered := make([]string, 0, len(names))
	for _, name := range names {
		if name != "." && name != ".." {
			filtered = append(filtered, name)
		}
	}
	return filtered, nil
}

// ReadDir reads directory entries from the primary.
func (f *copyOnReadFile) ReadDir(n int) ([]fs.DirEntry, error) { return f.primary.ReadDir(n) }

// corRemoveAll removes a path and its children from filer. It exists because a
// minimal Filer is not required to implement RemoveAll.
func corRemoveAll(filer blobutil.Filer, path string) error {
	f, err := filer.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return filer.Remove(path)
	}

	f, err = filer.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return err
	}
	for _, name := range names {
		if name == "." || name == ".." {
			continue
		}
		if err := corRemoveAll(filer, path+"/"+name); err != nil {
			return err
		}
	}
	if err := filer.Remove(path); err != nil {
		return err
	}
	return closeErr
}

// compile-time assertions: the wrapper is a Filer and a whole-tree remover.
var (
	_ blobutil.Filer = (*CopyOnReadFS)(nil)
	_ interface {
		Truncate(string, int64) error
		RemoveAll(string) error
	} = (*CopyOnReadFS)(nil)
	_ blobutil.File = (*copyOnReadFile)(nil)
)
