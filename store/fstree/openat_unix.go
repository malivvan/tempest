// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

//go:build go1.25 && unix && !darwin && !ios && !solaris && !illumos && !aix && !hurd

package fstree

import (
	"syscall"
	"unsafe"
)

// openat opens name relative to dirfd with the given flags and mode.
//
// It is the one syscall this package needs beyond the standard library's
// os/file API: OSRootFS opens the parent directory through os.Root and then the
// final component with O_NOFOLLOW, so a symlink cannot be swapped in between the
// two steps. The call goes through syscall.Syscall6 because syscall does not
// export Openat on every Unix; EINTR is retried here rather than by a loop at
// the call site.
func openat(dirfd int, _ string, name string, flags int, mode uint32) (int, error) {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return -1, err
	}
	for {
		fd, _, errno := syscall.Syscall6(syscall.SYS_OPENAT,
			uintptr(dirfd), uintptr(unsafe.Pointer(p)), uintptr(flags), uintptr(mode), 0, 0)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return -1, errno
		}
		return int(fd), nil
	}
}
