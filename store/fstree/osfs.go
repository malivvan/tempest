package fstree

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"time"

	"github.com/malivvan/tempest/blobutil"
)

// ErrPathEscapes is wrapped by the error a OSRootFS returns for a name, or a
// symlink on the way to one, that leads outside its root.
var ErrPathEscapes = errors.New("path escapes from root")

// OSFS implements blobutil.SymlinkFileSystem using the host OS filesystem.
// All paths are Unix-style (forward slashes) for consistency with absfs conventions.
// On Windows, drive letters are represented as /c/, /d/, etc.
type OSFS struct {
	cwd string // Unix-style path, e.g., "/c/Users/foo" on Windows, "/home/user" on Unix
}

// NewOSFS creates a new OSFS rooted at the OS current working directory.
// The cwd is stored in Unix-style format.
func NewOSFS() (*OSFS, error) {
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}

	return &OSFS{OSFromNative(dir)}, nil
}

// isDir checks if a native path is a directory.
func (fs *OSFS) isDir(nativePath string) bool {
	info, err := os.Stat(nativePath)
	if err != nil {
		return false
	}
	return info.IsDir()
}

// toNativePath converts a Unix-style input path to a native OS path,
// resolving relative paths against the current working directory.
//
// For robustness, this function also detects unambiguous native paths
// (e.g., "C:\foo" on Windows) and handles them correctly. However,
// the recommended approach is to use OSFromNative() to convert native
// paths to Unix-style before passing them to osfs functions.
func (fs *OSFS) toNativePath(name string) string {
	// Handle empty path
	if name == "" {
		return OSToNative(fs.cwd)
	}

	// Safety check: detect if this is already a native path (e.g., C:\foo on Windows).
	// This handles the common case where callers pass os.TempDir() or os.MkdirTemp()
	// results directly without converting via OSFromNative() first.
	if isNativePath(name) {
		return name
	}

	// Check if path is absolute (starts with / or has drive letter)
	if !path.IsAbs(name) {
		// Relative path - join with cwd
		name = path.Join(fs.cwd, name)
	} else {
		// Absolute path - if it has no drive letter on Windows, use current drive
		if OSGetDrive(name) == "" && OSGetDrive(fs.cwd) != "" {
			// Path like "/foo" on Windows needs current drive
			name = OSSetDrive(name, OSGetDrive(fs.cwd))
		}
	}

	return OSToNative(name)
}

// Chdir changes the current working directory.
// The name can be a Unix-style path (e.g., "/c/Users" on Windows).
func (fs *OSFS) Chdir(name string) error {
	nativePath := fs.toNativePath(name)

	if !fs.isDir(nativePath) {
		return &os.PathError{Op: "chdir", Path: name, Err: errors.New("not a directory")}
	}

	// Store in Unix-style
	fs.cwd = OSFromNative(nativePath)
	return nil
}

// Getwd returns the current working directory in Unix-style format.
// On Windows, this includes the drive letter (e.g., "/c/Users/foo").
func (fs *OSFS) Getwd() (dir string, err error) {
	return fs.cwd, nil
}

// TempDir returns the OS temp directory in Unix-style format.
func (fs *OSFS) TempDir() string {
	return OSFromNative(os.TempDir())
}

// Open opens the named file for reading.
func (fs *OSFS) Open(name string) (blobutil.File, error) {
	nativePath := fs.toNativePath(name)
	f, err := os.Open(nativePath)
	if err != nil {
		return nil, err
	}
	return &OSFile{filer: fs, f: f}, nil
}

// Create creates or truncates the named file.
func (fs *OSFS) Create(name string) (blobutil.File, error) {
	nativePath := fs.toNativePath(name)
	f, err := os.Create(nativePath)
	if err != nil {
		return nil, err
	}
	return &OSFile{filer: fs, f: f}, nil
}

// Truncate changes the size of the named file.
func (fs *OSFS) Truncate(name string, size int64) error {
	return os.Truncate(fs.toNativePath(name), size)
}

// Mkdir creates a directory with the specified permissions.
func (fs *OSFS) Mkdir(name string, perm os.FileMode) error {
	return os.Mkdir(fs.toNativePath(name), perm)
}

// MkdirAll creates a directory and all necessary parents.
func (fs *OSFS) MkdirAll(name string, perm os.FileMode) error {
	return os.MkdirAll(fs.toNativePath(name), perm)
}

// OpenFile opens a file with the specified flags and permissions.
func (fs *OSFS) OpenFile(name string, flag int, perm os.FileMode) (blobutil.File, error) {
	nativePath := fs.toNativePath(name)
	f, err := os.OpenFile(nativePath, flag, perm)
	if err != nil {
		return nil, err
	}
	return &OSFile{filer: fs, f: f}, err
}

// Remove removes the named file or empty directory.
func (fs *OSFS) Remove(name string) error {
	return os.Remove(fs.toNativePath(name))
}

// Rename renames (moves) a file or directory.
func (fs *OSFS) Rename(oldpath, newpath string) error {
	return os.Rename(fs.toNativePath(oldpath), fs.toNativePath(newpath))
}

// RemoveAll removes a file or directory and any children.
func (fs *OSFS) RemoveAll(name string) error {
	return os.RemoveAll(fs.toNativePath(name))
}

// Stat returns file information for the named file.
func (fs *OSFS) Stat(name string) (os.FileInfo, error) {
	return os.Stat(fs.toNativePath(name))
}

// Chmod changes the mode of the named file.
func (fs *OSFS) Chmod(name string, mode os.FileMode) error {
	return os.Chmod(fs.toNativePath(name), mode)
}

// Chtimes changes the access and modification times of the named file.
func (fs *OSFS) Chtimes(name string, atime time.Time, mtime time.Time) error {
	return os.Chtimes(fs.toNativePath(name), atime, mtime)
}

// Chown changes the owner and group ids of the named file.
func (fs *OSFS) Chown(name string, uid, gid int) error {
	return os.Chown(fs.toNativePath(name), uid, gid)
}

// Lstat returns file information without following symlinks.
func (fs *OSFS) Lstat(name string) (os.FileInfo, error) {
	return os.Lstat(fs.toNativePath(name))
}

// Lchown changes the owner and group ids of a symlink.
func (fs *OSFS) Lchown(name string, uid, gid int) error {
	return os.Lchown(fs.toNativePath(name), uid, gid)
}

// Readlink returns the symlink target in Unix-style format.
func (fs *OSFS) Readlink(name string) (string, error) {
	target, err := os.Readlink(fs.toNativePath(name))
	if err != nil {
		return "", err
	}
	return OSFromNative(target), nil
}

// Symlink creates a symbolic link.
// The oldname (target) is stored exactly as given - it can be relative or absolute.
// Only the newname (link location) is converted to a native path.
func (fs *OSFS) Symlink(oldname, newname string) error {
	// Convert only the link location (newname) to native path.
	// The target (oldname) should be stored as-is to preserve relative paths.
	return os.Symlink(OSToNative(oldname), fs.toNativePath(newname))
}

// ReadDir reads the named directory and returns its entries sorted by name.
// Uses platform-specific optimizations for high-performance directory reading:
//   - Linux: syscall.Getdents with a 32KB buffer (vs default 8KB)
//   - macOS: os.ReadDir (uses getattrlistbulk internally)
//   - Windows: FindFirstFile/FindNextFile
//   - Other platforms: os.ReadDir
//
// Entries and errors are those os.ReadDir gives for the native path (an
// empty directory is a non-nil empty slice, and on Windows a bare "C:" is
// the current directory on C:), so errors.Is(err, fs.ErrNotExist) and the
// like answer the same way: a missing name or a dangling symlink is
// fs.ErrNotExist, as is a regular file on Windows (on Unix it is ENOTDIR).
// The error's Op and errno are os's too, and on Windows a symlink to a
// directory is listed as fs.ModeSymlink. Only the slice returned with an
// error may differ. On Linux a regular file fails as it does for os.ReadDir
// in the Go release the package is built with: "open" from Go 1.24,
// "readdirent" before. With Go 1.23 on Linux, ReadDir never opens a name
// that is not a directory, so a FIFO or a device whose open would fail gives
// "readdirent" with ENOTDIR, where os.ReadDir blocks on the FIFO or reports
// the device's open error. On Linux the directory is opened close-on-exec,
// as os.Open does, so a child process started meanwhile does not inherit it.
func (fs *OSFS) ReadDir(name string) ([]fs.DirEntry, error) {
	nativePath := fs.toNativePath(name)
	return readDirOptimized(nativePath)
}

// ReadFile reads the named file and returns its contents.
// Uses os.ReadFile for optimized file reading with proper size pre-allocation.
func (fs *OSFS) ReadFile(name string) ([]byte, error) {
	nativePath := fs.toNativePath(name)
	return os.ReadFile(nativePath)
}

// OpenRoot returns a filesystem confined to the directory dir by os.Root: a
// *OSRootFS, which takes the same names as osfs but never lets the host follow
// a symlink out of dir. dir is resolved like any other osfs name.
//
// The result holds dir open and implements io.Closer; close it when done:
//
//	if c, ok := sfs.(io.Closer); ok {
//		defer c.Close()
//	}
//
// OSRootFS requires Go 1.25 or later on a Unix system, and the OSRootFS type
// exists only in such builds. Elsewhere OpenRoot returns an *os.PathError
// wrapping errors.ErrUnsupported, so a caller can fall back to the
// unconfined OSFS knowingly.
func (fs *OSFS) OpenRoot(dir string) (blobutil.SymlinkFileSystem, error) {
	return openRoot(fs.toNativePath(dir))
}

// Sub returns an fs.FS corresponding to the subtree rooted at dir.
// The directory must exist and be a valid directory.
func (fs *OSFS) Sub(dir string) (fs.FS, error) {
	return blobutil.FilerToFS(fs, dir)
}
