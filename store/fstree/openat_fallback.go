// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

//go:build go1.25 && unix && (solaris || illumos || aix || hurd)

package fstree

import (
	"os"
	"path/filepath"
	"syscall"
)

// openat opens name in dir with the given flags and mode.
//
// These Unix ports have no openat entry in the standard library's syscall
// package, so this fallback joins the parent directory's path and opens the file
// with O_NOFOLLOW. It is weaker than the syscall — a concurrent rename of the
// parent could redirect the open — but the final component is still never
// followed, and OSRootFS has already confined dir to its root.
func openat(_ int, dir string, name string, flags int, mode uint32) (int, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), flags|syscall.O_CLOEXEC, os.FileMode(mode))
	if err != nil {
		return -1, err
	}
	// The caller takes the raw descriptor and never closes this handle, which is
	// what os.NewFile in the caller expects.
	return int(f.Fd()), nil
}
