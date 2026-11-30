// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

//go:build go1.25 && (darwin || ios)

package fstree

import (
	"syscall"
	"unsafe"
)

// openatSyscall is the openat syscall number on Darwin. The standard library's
// syscall package does not export a SYS_OPENAT constant there, and the number is
// part of the stable Darwin syscall ABI (463 since Mac OS X 10.10, shared by
// amd64 and arm64; the same value golang.org/x/sys/unix uses).
const openatSyscall = 463

// openat opens name relative to dirfd with the given flags and mode. It is the
// one syscall this package needs beyond the standard library's os/file API:
// OSRootFS opens the parent directory through os.Root and then the final
// component with O_NOFOLLOW, so a symlink cannot be swapped in between the two
// steps. EINTR is retried here rather than by a loop at the call site.
func openat(dirfd int, _ string, name string, flags int, mode uint32) (int, error) {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return -1, err
	}
	for {
		fd, _, errno := syscall.Syscall6(openatSyscall,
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
