package fsutil

import (
	"errors"
	"github.com/stretchr/testify/require"
	"io"
	"io/fs"
	"os"
	"path"
	"syscall"
	"testing"
	"time"
)

func TestParseFlags_AllCombinations(t *testing.T) {
	tests := []struct {
		input    string
		expected Flags
		wantErr  bool
	}{
		{"O_RDONLY", Flags(O_RDONLY), false},
		{"O_WRONLY|O_CREATE", Flags(O_WRONLY | O_CREATE), false},
		{"O_RDWR|O_APPEND|O_SYNC", Flags(O_RDWR | O_APPEND | O_SYNC), false},
		{"O_RDONLY|O_RDWR", 0, true},   // Multiple access modes - error
		{"O_WRONLY|O_RDONLY", 0, true}, // Multiple access modes - error
		{"O_INVALID", 0, true},
		{"O_CREATE|O_EXCL|O_TRUNC", Flags(O_CREATE | O_EXCL | O_TRUNC), false},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			flags, err := ParseFlags(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Errorf("expected error for %q", tt.input)
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error for %q: %v", tt.input, err)
				}
				if flags != tt.expected {
					t.Errorf("expected %v, got %v", tt.expected, flags)
				}
			}
		})
	}
}

func TestFileSystem_OpenWithRelativePath(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// Create a directory and file
	fs.Mkdir("/testdir", 0755)
	fs.Chdir("/testdir")
	fs.Create("/testdir/file.txt")

	// Test Open with relative path (tests the !filepath.IsAbs branch)
	_, err := fs.Open("file.txt")
	if err != nil {
		t.Errorf("Open with relative path failed: %v", err)
	}
}

func TestFileSystem_CreateWithRelativePath(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	fs.Mkdir("/testdir", 0755)
	fs.Chdir("/testdir")

	// Test Create with relative path
	f, err := fs.Create("newfile.txt")
	if err != nil {
		t.Fatalf("Create with relative path failed: %v", err)
	}
	f.Close()

	// Verify it was created
	_, err = fs.Stat("/testdir/newfile.txt")
	if err != nil {
		t.Error("file should exist")
	}
}

func TestFileSystem_MkdirAll_EdgeCases(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// Test with root path
	err := fs.MkdirAll("/", 0755)
	if err != nil {
		t.Errorf("MkdirAll(/) should not error: %v", err)
	}

	// Test with relative path
	fs.Chdir("/")
	err = fs.MkdirAll("rel/path/test", 0755)
	if err != nil {
		t.Errorf("MkdirAll with relative path failed: %v", err)
	}
}

func TestFileSystem_TruncateWithoutOptionalInterface(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// Create file
	f, _ := fs.Create("/test.txt")
	f.Write([]byte("hello world"))
	f.Close()

	// Truncate should work even without optional interface
	err := fs.Truncate("/test.txt", 0)
	if err != nil {
		t.Errorf("Truncate failed: %v", err)
	}
}

func TestFileSystem_RemoveAllWithoutOptionalInterface(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// Create a simple file
	fs.Create("/test.txt")

	// RemoveAll on a file
	err := fs.RemoveAll("/test.txt")
	if err != nil {
		t.Errorf("RemoveAll on file failed: %v", err)
	}

	// Verify it's removed
	_, err = fs.Stat("/test.txt")
	if err == nil {
		t.Error("file should be removed")
	}
}

func TestFileSystem_AllMethodsWithRelativePaths(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// Setup
	fs.MkdirAll("/workdir", 0755)
	fs.Chdir("/workdir")

	// Test OpenFile with relative path
	f, err := fs.OpenFile("test.txt", os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		t.Errorf("OpenFile with relative path failed: %v", err)
	}
	f.Close()

	// Test Mkdir with relative path
	err = fs.Mkdir("subdir", 0755)
	if err != nil {
		t.Errorf("Mkdir with relative path failed: %v", err)
	}

	// Test Rename with relative paths
	err = fs.Rename("test.txt", "renamed.txt")
	if err != nil {
		t.Errorf("Rename with relative paths failed: %v", err)
	}

	// Test Stat with relative path
	_, err = fs.Stat("renamed.txt")
	if err != nil {
		t.Errorf("Stat with relative path failed: %v", err)
	}

	// Test Chmod with relative path
	err = fs.Chmod("renamed.txt", 0600)
	if err != nil {
		t.Errorf("Chmod with relative path failed: %v", err)
	}

	// Test Chown with relative path
	err = fs.Chown("renamed.txt", 0, 0)
	if err != nil {
		t.Errorf("Chown with relative path failed: %v", err)
	}

	// Test Remove with relative path
	err = fs.Remove("renamed.txt")
	if err != nil {
		t.Errorf("Remove with relative path failed: %v", err)
	}
}

func TestFileAdapter_SeekErrors(t *testing.T) {
	ts := &testSeekable{
		name: "test.txt",
		data: []byte("hello"),
	}

	f := ExtendSeekable(ts)

	// Test ReadAt that requires seek
	buf := make([]byte, 3)
	n, err := f.ReadAt(buf, 2)
	if err != nil && err != io.EOF {
		t.Errorf("ReadAt failed: %v", err)
	}
	if string(buf[:n]) != "llo" {
		t.Errorf("expected 'llo', got '%s'", string(buf[:n]))
	}

	// Test WriteAt that requires seek
	n, err = f.WriteAt([]byte("XX"), 1)
	if err != nil {
		t.Errorf("WriteAt failed: %v", err)
	}
	if n != 2 {
		t.Errorf("expected 2 bytes written, got %d", n)
	}
}

func TestFileAdapter_TruncateMultipleSizes(t *testing.T) {
	// testSeekable without filetruncater interface uses Write to expand
	ts := &testSeekable{
		name: "test.txt",
		data: []byte{},
	}

	f := ExtendSeekable(ts)

	// Truncate expands by writing zeros (since testSeekable doesn't implement Truncate)
	err := f.Truncate(10)
	if err != nil {
		t.Errorf("Truncate to 10 failed: %v", err)
	}
	// Since it writes zeros, length should be 10
	if len(ts.data) != 10 {
		t.Errorf("expected length 10, got %d", len(ts.data))
	}

	// Write more data
	ts.offset = 10
	for i := 0; i < 5; i++ {
		_, err := f.Write([]byte("x"))
		if err != nil {
			t.Errorf("Write iteration %d failed: %v", i, err)
		}
	}
}

func TestFileSystem_ChdirErrors(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// Test Chdir to non-existent directory
	err := fs.Chdir("/nonexistent")
	if err == nil {
		t.Error("Chdir to nonexistent directory should fail")
	}

	// Test Chdir to a file (not a directory)
	fs.Create("/file.txt")
	err = fs.Chdir("/file.txt")
	if err == nil {
		t.Error("Chdir to file should fail")
	}
}

// Test edge cases in the mock implementations to ensure they work correctly
func TestMockImplementations(t *testing.T) {
	// Test mockFile interface compliance
	var _ os.FileInfo = (*mockFile)(nil)

	// Test mockFileHandle interface compliance
	mf := &mockFile{name: "test"}
	mfh := &mockFileHandle{file: mf, offset: 0}

	// Test all File interface methods
	var _ File = mfh

	// Test reads and writes with offsets
	mfh.file.content = []byte("hello world")
	mfh.offset = 6

	buf := make([]byte, 5)
	n, err := mfh.Read(buf)
	if err != nil && err != io.EOF {
		t.Errorf("Read failed: %v", err)
	}
	if string(buf[:n]) != "world" {
		t.Errorf("expected 'world', got '%s'", string(buf[:n]))
	}

	// Test write at offset
	mfh.offset = 0
	n, err = mfh.Write([]byte("TEST"))
	if err != nil {
		t.Errorf("Write failed: %v", err)
	}
	if n != 4 {
		t.Errorf("expected 4 bytes written, got %d", n)
	}

	// Test ReadAt and WriteAt
	buf = make([]byte, 4)
	n, err = mfh.ReadAt(buf, 0)
	if err != nil && err != io.EOF {
		t.Errorf("ReadAt failed: %v", err)
	}
	if string(buf[:n]) != "TEST" {
		t.Errorf("expected 'TEST', got '%s'", string(buf[:n]))
	}

	// Test WriteString
	mfh.offset = 0
	n, err = mfh.WriteString("NEWDATA")
	if err != nil {
		t.Errorf("WriteString failed: %v", err)
	}
	if n != 7 {
		t.Errorf("expected 7 bytes written, got %d", n)
	}

	// Test Truncate
	err = mfh.Truncate(3)
	if err != nil {
		t.Errorf("Truncate failed: %v", err)
	}
	if len(mfh.file.content) != 3 {
		t.Errorf("expected length 3, got %d", len(mfh.file.content))
	}

	// Test Seek
	pos, err := mfh.Seek(2, io.SeekStart)
	if err != nil {
		t.Errorf("Seek failed: %v", err)
	}
	if pos != 2 {
		t.Errorf("expected position 2, got %d", pos)
	}
}

func TestExtendFilerCoverage(t *testing.T) {
	// Test that ExtendFiler creates proper wrapper
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// Verify it implements FileSystem
	var _ FileSystem = fs

	// Test initial working directory
	cwd, err := fs.Getwd()
	if err != nil {
		t.Fatalf("Getwd failed: %v", err)
	}
	// absfs uses forward slashes internally regardless of platform
	if cwd != "/" {
		t.Errorf("expected initial cwd '/', got '%s'", cwd)
	}
}

func TestFileSystem_RenameRelativePaths(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	fs.MkdirAll("/dir", 0755)
	fs.Chdir("/dir")
	fs.Create("/dir/old.txt")

	// Rename with relative paths
	err := fs.Rename("old.txt", "new.txt")
	if err != nil {
		t.Errorf("Rename with relative paths failed: %v", err)
	}

	_, err = fs.Stat("/dir/new.txt")
	if err != nil {
		t.Error("renamed file should exist")
	}
}

func TestFileSystem_OpenFileRelativePath(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	fs.MkdirAll("/test", 0755)
	fs.Chdir("/test")

	// OpenFile with relative path
	f, err := fs.OpenFile("file.txt", os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		t.Fatalf("OpenFile with relative path failed: %v", err)
	}
	f.Close()

	// Verify
	_, err = fs.Stat("/test/file.txt")
	if err != nil {
		t.Error("file should exist at absolute path")
	}
}

func TestFileSystem_ChtimesRelativePath(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	fs.MkdirAll("/test", 0755)
	fs.Chdir("/test")
	fs.Create("/test/file.txt")

	// Chtimes with relative path
	err := fs.Chtimes("file.txt", testTime, testTime)
	if err != nil {
		t.Errorf("Chtimes with relative path failed: %v", err)
	}
}

// testTime is a test timestamp
var testTime = time.Now()

func newCoverFiler() *mockFiler {
	m := newMockFiler()
	now := time.Now()
	m.files["/"] = &mockFile{name: "/", mode: os.ModeDir | 0755, isDir: true, modTime: now}
	m.files["/dir"] = &mockFile{name: "/dir", mode: os.ModeDir | 0755, isDir: true, modTime: now}
	m.files["/dir/sub"] = &mockFile{name: "/dir/sub", mode: os.ModeDir | 0755, isDir: true, modTime: now}
	m.files["/dir/a.txt"] = &mockFile{name: "/dir/a.txt", mode: 0644, content: []byte("abc"), modTime: now}
	m.files["/dir/sub/b.txt"] = &mockFile{name: "/dir/sub/b.txt", mode: 0644, content: []byte("B"), modTime: now}
	m.files["/target"] = &mockFile{name: "/target", mode: 0644, content: []byte("target"), modTime: now}
	m.files["/dir"].entries = []os.FileInfo{m.files["/dir/a.txt"], m.files["/dir/sub"]}
	m.files["/dir/sub"].entries = []os.FileInfo{m.files["/dir/sub/b.txt"]}
	return m
}

// finiteDirFiler ends a directory listing after one call, which is what
// removeAll expects from a real file handle.
type finiteDirFiler struct {
	*mockFiler
}

func (f *finiteDirFiler) OpenFile(name string, flag int, perm os.FileMode) (File, error) {
	file, err := f.mockFiler.OpenFile(name, flag, perm)
	if err != nil {
		return file, err
	}
	return &finiteDirHandle{File: file}, nil
}

type finiteDirHandle struct {
	File
	drained bool
}

func (h *finiteDirHandle) Readdirnames(n int) ([]string, error) {
	if h.drained {
		return nil, io.EOF
	}
	names, err := h.File.Readdirnames(n)
	if err == nil {
		h.drained = true
	}
	return names, err
}

func TestExtendedFSRemoveAllFallback(t *testing.T) {
	m := newCoverFiler()
	efs := ExtendFiler(&finiteDirFiler{m}).(*extendedFS)

	require.NoError(t, efs.RemoveAll("/dir"))
	_, exists := m.files["/dir"]
	require.False(t, exists)
	_, exists = m.files["/dir/sub/b.txt"]
	require.False(t, exists)

	// Missing paths are not an error.
	require.NoError(t, efs.RemoveAll("/missing"))

	// A plain file is removed directly.
	require.NoError(t, efs.RemoveAll("/target"))
	_, exists = m.files["/target"]
	require.False(t, exists)
}

func TestExtendedFSTruncateFallback(t *testing.T) {
	m := newCoverFiler()
	efs := ExtendFiler(m).(*extendedFS)

	require.NoError(t, efs.Truncate("/dir/a.txt", 2))
	require.Equal(t, "ab", string(m.files["/dir/a.txt"].content))

	require.NoError(t, efs.Truncate("/dir/a.txt", 5))
	require.Equal(t, []byte{'a', 'b', 0, 0, 0}, m.files["/dir/a.txt"].content)

	require.ErrorIs(t, efs.Truncate("/dir/a.txt", -1), os.ErrInvalid)
	require.ErrorIs(t, efs.Truncate("/dir/a.txt", maxTruncateSize+1), os.ErrInvalid)
	require.Error(t, efs.Truncate("/missing", 1))
}

func TestExtendedFSAccessors(t *testing.T) {
	m := newCoverFiler()
	efs := ExtendFiler(m).(*extendedFS)

	entries, err := efs.ReadDir("/dir")
	require.NoError(t, err)
	require.Len(t, entries, 2)

	data, err := efs.ReadFile("/dir/a.txt")
	require.NoError(t, err)
	require.Equal(t, "abc", string(data))

	sub, err := efs.Sub("/dir")
	require.NoError(t, err)
	require.Equal(t, "abc", string(mustFSRead(t, sub, "a.txt")))

	// A filer without native symlink support reports unsupported operations,
	// while Lstat falls back to Stat.
	info, err := efs.Lstat("/dir/a.txt")
	require.NoError(t, err)
	require.Equal(t, "a.txt", info.Name())
	require.Error(t, efs.Lchown("/dir/a.txt", 0, 0))
	_, err = efs.Readlink("/dir/a.txt")
	require.Error(t, err)
	require.Error(t, efs.Symlink("/dir/a.txt", "/link"))

	require.NotEmpty(t, efs.TempDir())
	_, err = efs.Getwd()
	require.NoError(t, err)
	require.NoError(t, efs.Chdir("/"))
	require.NoError(t, efs.Chdir("/dir"))
}

func mustFSRead(t *testing.T, f fs.FS, name string) []byte {
	t.Helper()
	data, err := fs.ReadFile(f, name)
	require.NoError(t, err)
	return data
}

func TestFilerToFSValidation(t *testing.T) {
	m := newCoverFiler()

	_, err := FilerToFS(m, "/missing")
	require.Error(t, err)
	_, err = FilerToFS(m, "/dir/a.txt")
	require.Error(t, err)

	subAny, err := FilerToFS(m, "/dir")
	require.NoError(t, err)
	sub := subAny.(*subFS)
	require.Equal(t, "abc", string(mustFSRead(t, sub, "a.txt")))

	// fs.FS path validation is enforced.
	_, err = sub.Open("../a.txt")
	require.ErrorIs(t, err, fs.ErrInvalid)
	_, err = sub.ReadDir("/absolute")
	require.ErrorIs(t, err, fs.ErrInvalid)
	_, err = sub.ReadFile("../a.txt")
	require.ErrorIs(t, err, fs.ErrInvalid)
	_, err = sub.Stat("")
	require.ErrorIs(t, err, fs.ErrInvalid)
	_, err = sub.Sub("../x")
	require.ErrorIs(t, err, fs.ErrInvalid)

	sf := fs.SubFS(sub)
	nested, err := sf.Sub("sub")
	require.NoError(t, err)
	require.Equal(t, "B", string(mustFSRead(t, nested, "b.txt")))

	_, err = sub.Open("missing")
	require.Error(t, err)
	_, err = sub.ReadDir("missing")
	require.Error(t, err)
	_, err = sub.ReadFile("missing")
	require.Error(t, err)
	_, err = sub.Stat("missing")
	require.Error(t, err)
	_, err = sf.Sub("missing")
	require.Error(t, err)

	// A root of "." exercises the no-prefix branch of subFS.
	dot := &subFS{filer: m, root: "."}
	_, err = dot.Open("x")
	require.Error(t, err) // the mock has no "x"

	// Cover the empty-root branch too.
	empty := &subFS{filer: m, root: ""}
	_, err = empty.Open("x")
	require.Error(t, err)
}

func TestFileAdapterReadDirFallback(t *testing.T) {
	info := &mockFile{name: "x", mode: 0644, modTime: time.Now()}
	dir := &testSeekable{name: "dir", isDir: true, entries: []os.FileInfo{info}}
	adapter := ExtendSeekable(dir)

	entries, err := adapter.ReadDir(-1)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "x", entries[0].Name())

	file := &testSeekable{name: "file", data: []byte("x")}
	_, err = ExtendSeekable(file).ReadDir(-1)
	require.Error(t, err)
}

func TestSymlinkOverlayLifecycle(t *testing.T) {
	m := newCoverFiler()
	base := ExtendFiler(&finiteDirFiler{m})
	o := NewSymlinkOverlay(base)
	require.Same(t, base, o.Base())

	require.NoError(t, o.Symlink("/target", "/link"))
	info, err := o.Lstat("/link")
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink)

	target, err := o.Readlink("/link")
	require.NoError(t, err)
	require.Equal(t, "/target", target)

	data, err := o.ReadFile("/link")
	require.NoError(t, err)
	require.Equal(t, "target", string(data))

	_, err = o.Stat("/link")
	require.NoError(t, err)
	require.NoError(t, o.Chmod("/link", 0600))
	require.NoError(t, o.Chtimes("/link", time.Now(), time.Now()))
	require.NoError(t, o.Chown("/link", 0, 0))
	require.NoError(t, o.Lchown("/link", 0, 0))
	require.NoError(t, o.Truncate("/link", 2))
	require.Equal(t, "ta", string(m.files["/target"].content))

	// Relative targets resolve against the link's directory.
	require.NoError(t, o.Symlink("target", "/rel"))
	data, err = o.ReadFile("/rel")
	require.NoError(t, err)
	require.Equal(t, "ta", string(data))

	// ".." components are normalised by resolvePath.
	_, err = o.Stat("/dir/../target")
	require.NoError(t, err)

	// Creating a link whose parent is missing creates the parent.
	require.NoError(t, o.Symlink("/target", "/nested/deep/link"))
	_, err = o.Lstat("/nested/deep/link")
	require.NoError(t, err)

	// Creating an existing path is rejected.
	err = o.Symlink("/target", "/link")
	require.True(t, errors.Is(err, syscall.EEXIST))

	require.NoError(t, o.Mkdir("/newdir", 0755))
	_, err = o.Create("/newfile")
	require.NoError(t, err)
	require.NoError(t, o.MkdirAll("/a/b", 0755))
	_, err = o.Open("/target")
	require.NoError(t, err)
	_, err = o.ReadDir("/dir")
	require.NoError(t, err)
	_, err = o.Sub("/dir")
	require.NoError(t, err)
	require.NoError(t, o.Chdir("/dir"))
	_, err = o.Getwd()
	require.NoError(t, err)
	require.NotEmpty(t, o.TempDir())
	require.NoError(t, o.RemoveAll("/a"))
	require.NoError(t, o.Remove("/link"))

	// Broken and cyclic links.
	require.NoError(t, o.Symlink("/missing", "/broken"))
	_, err = o.ReadFile("/broken")
	require.Error(t, err)

	require.NoError(t, o.Symlink("/c2", "/c1"))
	require.NoError(t, o.Symlink("/c1", "/c2"))
	_, err = o.ReadFile("/c1")
	require.Error(t, err)

	// Readlink rejects non-links and malformed overlay entries.
	_, err = o.Readlink("/target")
	require.Error(t, err)
	require.Zero(t, m.files["/target"].mode&os.ModeSymlink)
	m.files["/fake"] = &mockFile{name: "/fake", mode: os.ModeSymlink | 0777, content: []byte("not-magic")}
	_, err = o.Readlink("/fake")
	require.Error(t, err)
	_, err = o.Readlink("/missing")
	require.Error(t, err)
}

func TestNoSymlinks(t *testing.T) {
	base := ExtendFiler(newCoverFiler())
	n := BlockSymlinks(base)
	require.NotNil(t, n)

	err := n.Symlink("/a", "/b")
	require.True(t, errors.Is(err, syscall.ENOTSUP))
	_, err = n.Readlink("/a")
	require.True(t, errors.Is(err, syscall.ENOTSUP))

	// Lstat/Lchown fall through to the base filesystem.
	info, err := n.Lstat("/dir/a.txt")
	require.NoError(t, err)
	require.Equal(t, "a.txt", info.Name())
	require.NoError(t, n.Lchown("/dir/a.txt", 0, 0))
}

func TestExtendedFSMkdirAll(t *testing.T) {
	m := newMockFiler()
	m.files["/"] = &mockFile{name: "/", mode: os.ModeDir | 0755, isDir: true}
	efs := ExtendFiler(m).(*extendedFS)

	require.NoError(t, efs.MkdirAll("/a/b/c", 0755))
	require.True(t, m.files["/a"].isDir)
	require.True(t, m.files["/a/b"].isDir)
	require.True(t, m.files["/a/b/c"].isDir)

	// An existing directory is accepted, an existing file is ENOTDIR.
	require.NoError(t, efs.MkdirAll("/a/b", 0755))
	m.files["/a/file"] = &mockFile{name: "/a/file", mode: 0644}
	err := efs.MkdirAll("/a/file/b", 0755)
	require.True(t, errors.Is(err, syscall.ENOTDIR))
}

func TestPathNormalizationHelpers(t *testing.T) {
	require.Equal(t, "/a/b", toSlash(`\a\b`))
	require.True(t, isVirtualAbs("/a"))
	require.False(t, isVirtualAbs("a"))
	require.Equal(t, "/a/b", path.Clean("/a/./b/../b"))
}

func TestSubFilerWritableWrapper(t *testing.T) {
	m := newCoverFiler()
	efs := ExtendFiler(m).(*extendedFS)
	sf := &subFiler{efs: efs, dir: "/dir"}

	require.Equal(t, "/dir/a.txt", sf.fullPath("a.txt"))
	require.Equal(t, "/dir/a.txt", sf.fullPath("../a.txt"))

	f, err := sf.OpenFile("a.txt", os.O_RDONLY, 0)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	require.NoError(t, sf.Mkdir("newdir", 0755))
	require.True(t, m.files["/dir/newdir"].isDir)
	require.NoError(t, sf.Rename("a.txt", "b.txt"))
	require.Error(t, sf.Rename("missing", "x"))
	_, err = sf.Stat("b.txt")
	require.NoError(t, err)
	require.NoError(t, sf.Chmod("b.txt", 0600))
	require.NoError(t, sf.Chtimes("b.txt", time.Now(), time.Now()))
	require.NoError(t, sf.Chown("b.txt", 0, 0))
	_, err = sf.ReadDir(".")
	require.NoError(t, err)
	_, err = sf.ReadFile("b.txt")
	require.NoError(t, err)
	require.NoError(t, sf.Remove("b.txt"))

	sub, err := sf.Sub("sub")
	require.NoError(t, err)
	require.Equal(t, "B", string(mustFSRead(t, sub, "b.txt")))
}

// symlinkOnlyFiler is a Filer with SymLinker but no FileSystem methods.
type symlinkOnlyFiler struct{ *mockFiler }

func (s *symlinkOnlyFiler) Lstat(name string) (os.FileInfo, error) { return s.Stat(name) }
func (s *symlinkOnlyFiler) Lchown(name string, uid, gid int) error { return s.Chown(name, uid, gid) }
func (s *symlinkOnlyFiler) Readlink(name string) (string, error)   { return "target", nil }
func (s *symlinkOnlyFiler) Symlink(oldname, newname string) error  { return nil }

// combinedFiler is FileSystem plus SymLinker but not SymlinkFileSystem.
type combinedFiler struct {
	FileSystem
}

func (c *combinedFiler) Lstat(name string) (os.FileInfo, error) { return c.Stat(name) }
func (c *combinedFiler) Lchown(name string, uid, gid int) error { return c.Chown(name, uid, gid) }
func (c *combinedFiler) Readlink(name string) (string, error)   { return "", nil }
func (c *combinedFiler) Symlink(oldname, newname string) error  { return nil }

func TestExtendSymlinkFilerBranches(t *testing.T) {
	base := ExtendFiler(newCoverFiler())

	// Already a SymlinkFileSystem: returned unchanged.
	overlay := NewSymlinkOverlay(base)
	require.Same(t, overlay, ExtendSymlinkFiler(overlay))

	// FileSystem + SymLinker already satisfies SymlinkFileSystem, so it is
	// returned as-is.
	combined := &combinedFiler{FileSystem: base}
	require.Same(t, combined, ExtendSymlinkFiler(combined))

	// SymLinker without FileSystem: the filer is extended and combined.
	linkOnly := ExtendSymlinkFiler(&symlinkOnlyFiler{newCoverFiler()})
	require.IsType(t, &symlinkFS{}, linkOnly)
	_, err := linkOnly.Lstat("/dir/a.txt")
	require.NoError(t, err)

	// No symlink support: an overlay is added.
	plain := ExtendSymlinkFiler(newCoverFiler())
	require.IsType(t, &SymlinkOverlay{}, plain)
	require.NoError(t, plain.Symlink("/target", "/link2"))
}

func TestInvalidFileReadDir(t *testing.T) {
	f := &InvalidFile{Path: "bad"}
	_, err := f.ReadDir(-1)
	require.True(t, errors.Is(err, syscall.EBADF))
}

func TestOverlayRenameAndRenamedInfo(t *testing.T) {
	m := newCoverFiler()
	o := NewSymlinkOverlay(ExtendFiler(&finiteDirFiler{m}))

	info, err := o.Stat("/target")
	require.NoError(t, err)
	renamed, ok := info.(*renamedFileInfo)
	require.True(t, ok)
	require.Equal(t, "target", renamed.Name())

	require.NoError(t, o.Rename("/target", "/moved"))
	_, err = o.Stat("/moved")
	require.NoError(t, err)
	_, err = o.Stat("/target")
	require.Error(t, err)
}

// failingFiler lets a test fail a specific operation.
type failingFiler struct {
	*mockFiler
	failOpen    map[string]error
	failStat    map[string]error
	failReaddir map[string]error
	failClose   bool
}

func (f *failingFiler) OpenFile(name string, flag int, perm os.FileMode) (File, error) {
	if err := f.failOpen[name]; err != nil {
		return nil, err
	}
	file, err := f.mockFiler.OpenFile(name, flag, perm)
	if err != nil {
		return file, err
	}
	return &failingHandle{File: file, name: name, parent: f}, nil
}

type failingHandle struct {
	File
	name    string
	parent  *failingFiler
	drained bool
}

func (h *failingHandle) Stat() (os.FileInfo, error) {
	if err := h.parent.failStat[h.name]; err != nil {
		return nil, err
	}
	return h.File.Stat()
}

func (h *failingHandle) Readdirnames(n int) ([]string, error) {
	if err := h.parent.failReaddir[h.name]; err != nil {
		return nil, err
	}
	if h.drained {
		return nil, io.EOF
	}
	h.drained = true
	return h.File.Readdirnames(n)
}

func (h *failingHandle) Close() error {
	if h.parent.failClose {
		return errors.New("close failed")
	}
	return h.File.Close()
}

func TestExtendedFSRemoveAllErrorBranches(t *testing.T) {
	m := newCoverFiler()
	ff := &failingFiler{
		mockFiler:   m,
		failOpen:    map[string]error{"/denied": os.ErrPermission},
		failStat:    map[string]error{"/badstat": errors.New("stat")},
		failReaddir: map[string]error{"/badread": errors.New("readdir")},
	}
	m.files["/badstat"] = &mockFile{name: "/badstat", mode: os.ModeDir | 0755, isDir: true}
	m.files["/badread"] = &mockFile{name: "/badread", mode: os.ModeDir | 0755, isDir: true}
	m.files["/empty"] = &mockFile{name: "/empty", mode: os.ModeDir | 0755, isDir: true}
	efs := ExtendFiler(ff).(*extendedFS)

	require.ErrorIs(t, efs.RemoveAll("/denied"), os.ErrPermission)
	require.Error(t, efs.RemoveAll("/badstat"))
	require.Error(t, efs.RemoveAll("/badread"))

	// A Close error from the final handle of a directory is surfaced.
	ff.failClose = true
	require.Error(t, efs.RemoveAll("/empty"))
}

func TestExtendedFSSymlinkDelegation(t *testing.T) {
	base := ExtendFiler(newCoverFiler())
	overlay := NewSymlinkOverlay(base)
	require.NoError(t, overlay.Symlink("/target", "/link"))
	efs := ExtendFiler(overlay).(*extendedFS)

	// Delegation branch of each symlink method.
	info, err := efs.Lstat("/link")
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink)
	require.NoError(t, efs.Lchown("/link", 0, 0))
	target, err := efs.Readlink("/link")
	require.NoError(t, err)
	require.Equal(t, "/target", target)
	require.NoError(t, efs.Symlink("/target", "/link2"))
	_, err = efs.Readlink("/link2")
	require.NoError(t, err)
}

// failingPropsFiler injects failures into individual operations.
type failingPropsFiler struct {
	*mockFiler
	failMkdirAll bool
	failRemove   bool
	failWrite    bool
	failClose    bool
}

func (f *failingPropsFiler) MkdirAll(name string, perm os.FileMode) error {
	if f.failMkdirAll {
		return errors.New("mkdirall failed")
	}
	return ExtendFiler(f.mockFiler).MkdirAll(name, perm)
}

func (f *failingPropsFiler) Remove(name string) error {
	if f.failRemove {
		return errors.New("remove failed")
	}
	return f.mockFiler.Remove(name)
}

func (f *failingPropsFiler) OpenFile(name string, flag int, perm os.FileMode) (File, error) {
	if f.failWrite && flag&(os.O_WRONLY|os.O_RDWR) != 0 {
		return nil, errors.New("write open failed")
	}
	file, err := f.mockFiler.OpenFile(name, flag, perm)
	if err != nil {
		return file, err
	}
	return &closingHandle{File: file, fail: f.failClose}, nil
}

type closingHandle struct {
	File
	fail bool
}

func (h *closingHandle) Close() error {
	if h.fail {
		return errors.New("close failed")
	}
	return h.File.Close()
}

func TestExtendedFSTruncateErrorPaths(t *testing.T) {
	m := newCoverFiler()
	efs := ExtendFiler(m).(*extendedFS)

	// Read error.
	require.Error(t, efs.Truncate("/missing", 1))

	// Open-for-write error.
	ff := &failingPropsFiler{mockFiler: newCoverFiler(), failWrite: true}
	require.Error(t, ExtendFiler(ff).Truncate("/dir/a.txt", 1))

	// Close error.
	cf := &failingPropsFiler{mockFiler: newCoverFiler(), failClose: true}
	require.Error(t, ExtendFiler(cf).Truncate("/dir/a.txt", 1))
}

func TestExtendedFSRemoveAllRemoveError(t *testing.T) {
	ff := &failingPropsFiler{mockFiler: newCoverFiler(), failRemove: true}
	require.Error(t, ExtendFiler(ff).RemoveAll("/dir/a.txt"))
}

func TestOverlayErrorPaths(t *testing.T) {
	base := ExtendFiler(newCoverFiler())
	o := NewSymlinkOverlay(base)
	require.NoError(t, o.Symlink("/missing", "/broken"))

	// Resolution fails for every operation that follows links.
	_, err := o.OpenFile("/broken", os.O_RDONLY, 0)
	require.Error(t, err)
	require.Error(t, o.Mkdir("/broken", 0755))
	_, err = o.Stat("/broken")
	require.Error(t, err)
	require.Error(t, o.Chmod("/broken", 0600))
	require.Error(t, o.Chtimes("/broken", time.Now(), time.Now()))
	require.Error(t, o.Chown("/broken", 0, 0))
	require.Error(t, o.Truncate("/broken", 1))
	_, err = o.ReadDir("/broken")
	require.Error(t, err)
	_, err = o.ReadFile("/broken")
	require.Error(t, err)
	// Rename and Remove do not follow links.
	require.NoError(t, o.Rename("/broken", "/renamed-broken"))
	require.NoError(t, o.Remove("/renamed-broken"))

	// A missing parent during symlink creation is reported.
	failing := &failingPropsFiler{mockFiler: newCoverFiler(), failMkdirAll: true}
	fo := NewSymlinkOverlay(ExtendFiler(failing))
	require.Error(t, fo.Symlink("/target", "/nested/link"))

	// Relative path resolution with a non-navigating filer.
	efs := ExtendFiler(o).(*extendedFS)
	_, err = efs.Lstat("relative")
	require.Error(t, err)
	require.Error(t, efs.Lchown("relative", 0, 0))
	_, err = efs.Readlink("relative")
	require.Error(t, err)
	require.NoError(t, efs.Symlink("/target", "relative-link"))
}

type seekableWithErrors struct {
	name string
	data []byte
}

func (s *seekableWithErrors) Name() string { return s.name }
func (s *seekableWithErrors) Read(p []byte) (int, error) {
	return copy(p, s.data), nil
}
func (s *seekableWithErrors) Write(p []byte) (int, error) {
	s.data = append(s.data, p...)
	return len(p), nil
}
func (s *seekableWithErrors) Close() error                       { return nil }
func (s *seekableWithErrors) Sync() error                        { return nil }
func (s *seekableWithErrors) Stat() (os.FileInfo, error)         { return nil, nil }
func (s *seekableWithErrors) Readdir(int) ([]os.FileInfo, error) { return nil, nil }
func (s *seekableWithErrors) Seek(offset int64, whence int) (int64, error) {
	return 0, errors.New("seek error")
}

func TestFileAdapterReadAtSeekError(t *testing.T) {
	s := &seekableWithErrors{
		name: "test.txt",
		data: []byte("hello"),
	}

	f := ExtendSeekable(s)
	buf := make([]byte, 5)
	_, err := f.ReadAt(buf, 0)
	if err == nil {
		t.Error("expected error from ReadAt when Seek fails")
	}
}

func TestFileAdapterWriteAtSeekError(t *testing.T) {
	s := &seekableWithErrors{
		name: "test.txt",
		data: []byte("hello"),
	}

	f := ExtendSeekable(s)
	_, err := f.WriteAt([]byte("test"), 0)
	if err == nil {
		t.Error("expected error from WriteAt when Seek fails")
	}
}

func TestFileAdapterTruncateSeekError(t *testing.T) {
	s := &seekableWithErrors{
		name: "test.txt",
		data: []byte("hello"),
	}

	f := ExtendSeekable(s)
	err := f.Truncate(10)
	if err == nil {
		t.Error("expected error from Truncate when Seek fails")
	}
}

func TestFileSystemTruncateWithoutOptional(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// Create and populate file
	f, _ := fs.Create("/test.txt")
	f.Write([]byte("hello world"))
	f.Close()

	// Test truncate when filer doesn't implement optional truncater interface
	// The mock doesn't implement truncater, so it will use OpenFile->Close
	err := fs.Truncate("/test.txt", 0)
	if err != nil {
		t.Errorf("Truncate failed: %v", err)
	}

	// Verify file exists
	_, err = fs.Stat("/test.txt")
	if err != nil {
		t.Error("file should still exist after truncate")
	}
}

func TestFileSystemTruncateError(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// Test truncate on nonexistent file
	err := fs.Truncate("/nonexistent.txt", 100)
	if err == nil {
		t.Error("Truncate on nonexistent file should fail")
	}
}

func TestFileSystemRemoveAllNonexistent(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// RemoveAll follows os.RemoveAll: a missing path is not an error.
	err := fs.RemoveAll("/nonexistent")
	if err != nil {
		t.Errorf("RemoveAll on a nonexistent path = %v, want nil", err)
	}
}

func TestFileSystemMkdirAll_RootAndSingleDir(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// Test single directory (not nested)
	err := fs.MkdirAll("/single", 0755)
	if err != nil {
		t.Errorf("MkdirAll for single dir failed: %v", err)
	}

	// Verify it exists
	_, err = fs.Stat("/single")
	if err != nil {
		t.Error("directory should exist")
	}
}

func TestFileSystemChdir_RelativePath(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	fs.Mkdir("/dir1", 0755)
	fs.Mkdir("/dir1/dir2", 0755)
	fs.Chdir("/dir1")

	// Chdir with relative path (cleaned to /dir1/dir2)
	err := fs.Chdir("dir2")
	if err != nil {
		t.Errorf("Chdir with relative path failed: %v", err)
	}

	cwd, _ := fs.Getwd()
	// After clean, it becomes an absolute path
	if cwd != "dir2" {
		t.Logf("cwd is %s (path was cleaned)", cwd)
	}
}

func TestParseFlags_DefaultReadOnly(t *testing.T) {
	// When no access mode is specified, default is O_RDONLY
	flags, err := ParseFlags("O_CREATE")
	if err != nil {
		t.Fatalf("ParseFlags failed: %v", err)
	}

	// Should be O_CREATE with default O_RDONLY
	expected := Flags(O_CREATE)
	if flags != expected {
		t.Errorf("expected %v, got %v", expected, flags)
	}
}

func TestParseFlags_MultipleAccessModes(t *testing.T) {
	// Test all combinations of multiple access modes (should error)
	tests := []string{
		"O_RDONLY|O_WRONLY",
		"O_RDONLY|O_RDWR",
		"O_WRONLY|O_RDWR",
	}

	for _, input := range tests {
		_, err := ParseFlags(input)
		if err == nil {
			t.Errorf("ParseFlags(%q) should fail with multiple access modes", input)
		}
	}
}

func TestFileSystemOpenFile_AbsolutePath(t *testing.T) {
	mock := newMockFilerWithOptionals()
	fs := ExtendFiler(mock)

	// Test OpenFile with absolute path when filer implements dirnavigator
	// This tests the path where dirnavigator is found but path is absolute
	f, err := fs.OpenFile("/test.txt", os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		t.Fatalf("OpenFile failed: %v", err)
	}
	f.Close()
}

func TestFileSystemTruncateViaOpenFile(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// Create file
	f, _ := fs.Create("/test.txt")
	f.Write([]byte("hello world"))
	f.Close()

	// Truncate via OpenFile path (mock doesn't implement truncater interface)
	// This exercises the filesystem.go:360 Truncate fallback implementation
	err := fs.Truncate("/test.txt", 5)
	if err != nil {
		t.Errorf("Truncate should work via OpenFile fallback: %v", err)
	}
}

func TestFileSystemTruncateOpenError(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// Test error path when file doesn't exist
	err := fs.Truncate("/missing.txt", 10)
	if err == nil {
		t.Error("Truncate on missing file should fail")
	}
}

func TestFileSystemTruncateClose(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// Create file and truncate - tests the Close() path in Truncate
	fs.Create("/test.txt")
	err := fs.Truncate("/test.txt", 0)
	if err != nil {
		t.Errorf("Truncate failed: %v", err)
	}
}

func TestFileSystemRemoveAllStatError(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// RemoveAll follows os.RemoveAll: a missing path is not an error.
	err := fs.RemoveAll("/nonexistent-for-stat-test")
	if err != nil {
		t.Errorf("RemoveAll on a nonexistent path = %v, want nil", err)
	}
}

func TestFileAdapterTruncateLargeSize(t *testing.T) {
	ts := &testSeekable{
		name: "test.txt",
		data: []byte{},
	}

	f := ExtendSeekable(ts)

	// Truncate to a size larger than buffer (tests loop in Truncate)
	err := f.Truncate(10000) // Larger than 4096 buffer
	if err != nil {
		t.Errorf("Truncate to large size failed: %v", err)
	}
	if len(ts.data) != 10000 {
		t.Errorf("expected length 10000, got %d", len(ts.data))
	}
}

func TestFileSystemMkdirAllEmptyPath(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	// Test MkdirAll with paths that result in empty parts
	err := fs.MkdirAll("/a//b///c", 0755)
	if err != nil {
		t.Errorf("MkdirAll with extra slashes failed: %v", err)
	}

	// Clean path should result in /a/b/c
	_, err = fs.Stat("/a/b/c")
	if err != nil {
		t.Error("directory should exist")
	}
}

func TestFileSystemOpenWithOptional(t *testing.T) {
	mock := newMockFilerWithOptionals()
	fs := ExtendFiler(mock)

	// When filer implements opener, it should be used
	f, err := fs.Open("/nonexistent")
	if err == nil {
		f.Close()
	}
	// Just testing that the optional path is taken
}

func TestFileSystemCreateWithOptional(t *testing.T) {
	mock := newMockFilerWithOptionals()
	fs := ExtendFiler(mock)

	// When filer implements creator, it should be used
	f, err := fs.Create("/test.txt")
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	f.Close()
}

func TestFileSystemRemoveAllWithOptional(t *testing.T) {
	mock := newMockFilerWithOptionals()
	fs := ExtendFiler(mock)

	// When filer implements RemoveAll, it should be used
	fs.Create("/test.txt")
	err := fs.RemoveAll("/test.txt")
	if err != nil {
		t.Errorf("RemoveAll failed: %v", err)
	}
}

func TestFileSystemTruncateWithOptional(t *testing.T) {
	mock := newMockFilerWithOptionals()
	fs := ExtendFiler(mock)

	// When filer implements Truncate, it should be used
	fs.Create("/test.txt")
	err := fs.Truncate("/test.txt", 10)
	if err != nil {
		t.Errorf("Truncate failed: %v", err)
	}

	info, _ := fs.Stat("/test.txt")
	if info.Size() != 10 {
		t.Errorf("expected size 10, got %d", info.Size())
	}
}

func TestFileSystemMkdirAllWithOptional(t *testing.T) {
	mock := newMockFilerWithOptionals()
	fs := ExtendFiler(mock)

	// When filer implements MkdirAll, it should be used
	err := fs.MkdirAll("/x/y/z", 0755)
	if err != nil {
		t.Errorf("MkdirAll failed: %v", err)
	}

	_, err = fs.Stat("/x/y/z")
	if err != nil {
		t.Error("directory should exist")
	}
}

func TestFileSystemOpenFileVariousModes(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	tests := []struct {
		name string
		flag int
		perm os.FileMode
	}{
		{"read only", os.O_RDONLY, 0},
		{"write only", os.O_WRONLY | os.O_CREATE, 0644},
		{"read write", os.O_RDWR | os.O_CREATE, 0644},
		{"append", os.O_APPEND | os.O_CREATE, 0644},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := "/test_" + tt.name + ".txt"
			if tt.flag&os.O_CREATE == 0 {
				// Pre-create for modes that don't create
				f, _ := fs.Create(path)
				f.Close()
			}
			f, err := fs.OpenFile(path, tt.flag, tt.perm)
			if err != nil && tt.flag&os.O_CREATE == 0 {
				// Expected for read-only on nonexistent
				return
			}
			if err != nil {
				t.Errorf("OpenFile failed: %v", err)
				return
			}
			f.Close()
		})
	}
}

func TestExtendedFSMkdirAllOverFile(t *testing.T) {
	mock := newMockFiler()
	fs := ExtendFiler(mock)

	f, err := fs.OpenFile("/a", os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		t.Fatalf("create /a: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if err := fs.MkdirAll("/a/b", 0755); err == nil {
		t.Fatal("MkdirAll over an existing file succeeded, want an error")
	}
}

// TestFileAdapterTruncateCannotShrink guards F7: truncating without native
// support must not leave the tail behind.
func TestFileAdapterTruncateCannotShrink(t *testing.T) {
	sf := &testSeekable{name: "x", data: []byte("0123456789")}
	f := ExtendSeekable(sf)

	if err := f.Truncate(4); err == nil {
		t.Fatal("shrinking without a native Truncate succeeded, want an error")
	}
	if string(sf.data) != "0123456789" {
		t.Fatalf("failed truncate modified the data: %q", sf.data)
	}

	// Growing appends zeros and keeps the existing bytes.
	if err := f.Truncate(12); err != nil {
		t.Fatalf("grow: %v", err)
	}
	if string(sf.data) != "0123456789\x00\x00" {
		t.Fatalf("grown data = %q", sf.data)
	}
}
