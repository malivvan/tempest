package fstree

import (
	"errors"
	"io/fs"
	"os"
)

type OSFile struct {
	filer *OSFS
	f     *os.File
	// append is set for a file opened with O_APPEND whose *os.File comes
	// from os.NewFile, which does not know of the flag.
	append bool
}

// errWriteAtInAppendMode is os's error for WriteAt on a file opened with
// O_APPEND.
var errWriteAtInAppendMode = errors.New("os: invalid use of WriteAt on file opened with O_APPEND")

// Name returns the file name in Unix-style format.
// On Windows, this includes the drive letter (e.g., "/c/Users/foo/file.txt").
func (f *OSFile) Name() string {
	return OSFromNative(f.f.Name())
}

func (f *OSFile) Read(p []byte) (int, error) {
	return f.f.Read(p)
}

func (f *OSFile) ReadAt(b []byte, off int64) (n int, err error) {
	return f.f.ReadAt(b, off)
}

func (f *OSFile) Write(p []byte) (int, error) {
	return f.f.Write(p)
}

func (f *OSFile) WriteAt(b []byte, off int64) (n int, err error) {
	if f.append {
		return 0, errWriteAtInAppendMode
	}
	return f.f.WriteAt(b, off)
}

func (f *OSFile) Close() error {
	return f.f.Close()
}

func (f *OSFile) Seek(offset int64, whence int) (ret int64, err error) {
	return f.f.Seek(offset, whence)
}

func (f *OSFile) Stat() (os.FileInfo, error) {
	return f.f.Stat()
}

func (f *OSFile) Sync() error {
	return f.f.Sync()
}

func (f *OSFile) Readdir(n int) ([]os.FileInfo, error) {
	return f.f.Readdir(n)
}

func (f *OSFile) Readdirnames(n int) ([]string, error) {
	return f.f.Readdirnames(n)
}

func (f *OSFile) Truncate(size int64) error {
	return f.f.Truncate(size)
}

func (f *OSFile) WriteString(s string) (n int, err error) {
	return f.f.WriteString(s)
}

// ReadDir reads the contents of the directory and returns a slice of up to n
// DirEntry values in directory order. This delegates to the underlying os.File.ReadDir
// which uses high-performance native OS directory reading APIs.
//
// If n > 0, ReadDir returns at most n entries. In this case, if ReadDir
// returns an empty slice, it will return a non-nil error explaining why.
// At the end of a directory, the error is io.EOF.
//
// If n <= 0, ReadDir returns all entries from the directory in a single slice.
// In this case, if ReadDir succeeds (reads all the way to the end of the
// directory), it returns the slice and a nil error.
func (f *OSFile) ReadDir(n int) ([]fs.DirEntry, error) {
	return f.f.ReadDir(n)
}
